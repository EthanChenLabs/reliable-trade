package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/idempotency"
)

type demoClient struct {
	origin string
	secret string
	http   *http.Client
}

func newClient(origin, secret string) (*demoClient, error) {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("-api must be an HTTP(S) origin without credentials, path or query")
	}
	return &demoClient{
		origin: strings.TrimRight(origin, "/"),
		secret: secret,
		http: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *demoClient) registerAndLogin(ctx context.Context, code, email, password string) (string, error) {
	data, err := json.Marshal(map[string]string{
		"tenant_code": code, "email": email, "password": password,
	})
	if err != nil {
		return "", err
	}
	if err := c.request(ctx, http.MethodPost, "/v1/auth/register", "", data, nil, nil, http.StatusCreated); err != nil {
		return "", err
	}
	var reply struct {
		Token string `json:"access_token"`
	}
	if err := c.request(ctx, http.MethodPost, "/v1/auth/login", "", data, nil, &reply, http.StatusOK); err != nil {
		return "", err
	}
	if reply.Token == "" {
		return "", errors.New("login returned no token")
	}
	return reply.Token, nil
}

func (c *demoClient) trade(ctx context.Context, token, key, sku string, pay bool) (string, string, error) {
	body, err := json.Marshal(map[string][]order.LineInput{"items": {{SKU: sku, Quantity: 1}}})
	if err != nil {
		return "", "", err
	}
	var created order.View
	headers := map[string]string{idempotency.Header: key}
	if err := c.request(ctx, http.MethodPost, "/api/v1/orders", token, body, headers, &created, http.StatusCreated, http.StatusOK); err != nil {
		return "", "", err
	}
	if created.OrderNo == "" {
		return "", "", errors.New("order response missing order number")
	}
	path := "/api/v1/orders/" + url.PathEscape(created.OrderNo)
	want := order.StatusCancelled
	if pay {
		want = order.StatusPaid
		if err := c.pay(ctx, token, key, path, created); err != nil {
			return "", "", err
		}
	} else if err := c.request(ctx, http.MethodPost, path+"/cancel", token, nil, nil, nil, http.StatusOK); err != nil {
		return "", "", err
	}
	var latest order.View
	if err := c.request(ctx, http.MethodGet, path, token, nil, nil, &latest, http.StatusOK); err != nil {
		return "", "", err
	}
	if latest.OrderNo != created.OrderNo || latest.Status != want {
		return "", "", fmt.Errorf("order %s: expected %s, got %s", created.OrderNo, want, latest.Status)
	}
	return created.OrderNo, want, nil
}

func (c *demoClient) pay(ctx context.Context, token, key, path string, created order.View) error {
	var p payment.View
	if err := c.request(ctx, http.MethodPost, path+"/payments", token, nil, nil, &p, http.StatusCreated, http.StatusOK); err != nil {
		return err
	}
	if p.PaymentNo == "" || p.OrderNo != created.OrderNo || p.Amount != created.TotalAmount || p.Currency != created.Currency {
		return fmt.Errorf("payment does not match order %s", created.OrderNo)
	}
	body, sig := mockchannel.Encode(c.secret, mockchannel.PaymentNotification{
		PaymentNo: p.PaymentNo, ChannelTxnID: key, Result: mockchannel.ResultSuccess,
		Amount: p.Amount, Currency: p.Currency,
	})
	var response struct{ Result string }
	headers := map[string]string{mockchannel.SignatureHeader: sig}
	if err := c.request(ctx, http.MethodPost, "/api/v1/payments/callbacks/mock", "", body, headers, &response, http.StatusOK); err != nil {
		return err
	}
	if response.Result != "APPLIED" {
		return fmt.Errorf("callback for payment %s returned %s", p.PaymentNo, response.Result)
	}
	return nil
}

func (c *demoClient) request(ctx context.Context, method, path, token string, body []byte, headers map[string]string, out any, statuses ...int) error {
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if !slices.Contains(statuses, resp.StatusCode) {
		return fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
	}
	reader := io.LimitReader(resp.Body, 64<<10)
	if out == nil {
		_, err := io.Copy(io.Discard, reader)
		return err
	}
	if err := json.NewDecoder(reader).Decode(out); err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	return nil
}
