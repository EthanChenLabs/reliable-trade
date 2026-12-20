package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/idempotency"
)

type client struct {
	http                         *http.Client
	base, sku, mockSecret, token string
}

func (c *client) login(ctx context.Context, tenant, email, password string) error {
	data, err := json.Marshal(map[string]string{"tenant_code": tenant, "email": email, "password": password})
	if err != nil {
		return err
	}
	var reply struct {
		Token string `json:"access_token"`
	}
	if err := c.request(ctx, nil, "login", "/v1/auth/login", data, nil, &reply); err != nil {
		return err
	}
	if reply.Token == "" {
		return fmt.Errorf("login returned an empty access token")
	}
	c.token = reply.Token
	return nil
}

func (c *client) execute(ctx context.Context, tr *trade) error {
	sku := tr.SKU
	if sku == "" {
		sku = c.sku
	}
	body, err := json.Marshal(map[string][]order.LineInput{"items": {{SKU: sku, Quantity: 1}}})
	if err != nil {
		return err
	}
	var created order.View
	if err := c.request(ctx, tr, "order", "/api/v1/orders", body, map[string]string{idempotency.Header: tr.Key}, &created); err != nil {
		return err
	}
	if created.OrderNo == "" {
		return fmt.Errorf("order response missing order_no")
	}
	tr.OrderNo = created.OrderNo
	path := "/api/v1/orders/" + url.PathEscape(tr.OrderNo)
	if tr.Want == order.StatusCancelled {
		var cancelled order.View
		if err := c.request(ctx, tr, "cancel", path+"/cancel", nil, nil, &cancelled); err != nil {
			return err
		}
		if cancelled.Status != order.StatusCancelled || cancelled.OrderNo != tr.OrderNo {
			return fmt.Errorf("cancel did not confirm the order")
		}
		return nil
	}

	var pay payment.View
	if err := c.request(ctx, tr, "payment", path+"/payments", nil, nil, &pay); err != nil {
		return err
	}
	if pay.PaymentNo == "" || pay.OrderNo != tr.OrderNo || pay.Amount != created.TotalAmount || pay.Currency != created.Currency {
		return fmt.Errorf("payment data does not match the order")
	}
	tr.PaymentNo = pay.PaymentNo
	callback, sig := mockchannel.Encode(c.mockSecret, mockchannel.PaymentNotification{
		PaymentNo: pay.PaymentNo, ChannelTxnID: tr.Key, Result: mockchannel.ResultSuccess,
		Amount: pay.Amount, Currency: pay.Currency,
	})
	var reply struct{ Result string }
	if err := c.request(ctx, tr, "callback", "/api/v1/payments/callbacks/mock", callback, map[string]string{mockchannel.SignatureHeader: sig}, &reply); err != nil {
		return err
	}
	if reply.Result != "APPLIED" && reply.Result != "DUPLICATE" {
		return fmt.Errorf("callback did not confirm payment")
	}
	return nil
}

func (c *client) request(ctx context.Context, tr *trade, op, path string, body []byte, headers map[string]string, out any) error {
	maxAttempts := 4
	if tr == nil {
		maxAttempts = 1 // Login is setup, outside the measured traffic.
	}
	for n := 1; n <= maxAttempts; n++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if op != "callback" && c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		for key, value := range headers {
			req.Header.Set(key, value)
		}

		start := time.Now()
		status := 0
		var data []byte
		resp, err := c.http.Do(req)
		if err == nil {
			data, err = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			if err == nil {
				status = resp.StatusCode
			}
		}
		if tr != nil {
			tr.Attempts = append(tr.Attempts, attempt{Operation: op, Status: status, Elapsed: time.Since(start)})
		}
		if status >= 200 && status < 300 {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("%s: invalid success response", op)
			}
			return nil
		}
		if n == maxAttempts || (status != 0 && status < 500) {
			return fmt.Errorf("%s: request failed (status=%d, attempts=%d)", op, status, n)
		}
		timer := time.NewTimer(time.Duration(n) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("%s: attempts exhausted", op)
}
