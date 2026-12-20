package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
)

func TestRetryUsesSameTradeAndSignedCallback(t *testing.T) {
	const key = "sample-000001"
	const secret = "test-mock-secret-for-release-load"
	var mu sync.Mutex
	var keys []string
	var callbacks [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/orders":
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			if len(keys) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"order_no":"O1","total_amount":1990,"currency":"CNY"}`)
		case "/api/v1/orders/O1/payments":
			io.WriteString(w, `{"order_no":"O1","payment_no":"P1","amount":1990,"currency":"CNY"}`)
		case "/api/v1/payments/callbacks/mock":
			body, _ := io.ReadAll(r.Body)
			if !mockchannel.Verify(secret, body, r.Header.Get(mockchannel.SignatureHeader)) {
				t.Error("bad callback signature")
			}
			var notification mockchannel.PaymentNotification
			if err := json.Unmarshal(body, &notification); err != nil || notification.ChannelTxnID != key ||
				notification.PaymentNo != "P1" || notification.Amount != 1990 {
				t.Errorf("bad notification: %+v, %v", notification, err)
			}
			callbacks = append(callbacks, body)
			if len(callbacks) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			io.WriteString(w, `{"result":"DUPLICATE"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	c := client{base: server.URL, sku: "TEST", mockSecret: secret, http: server.Client()}
	tr := trade{Key: key, Want: "PAID"}
	if err := c.execute(t.Context(), &tr); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] != key || keys[1] != key || len(callbacks) != 2 || string(callbacks[0]) != string(callbacks[1]) {
		t.Fatal("retry changed request identity or callback")
	}
	if tr.OrderNo != "O1" || tr.PaymentNo != "P1" || len(tr.Attempts) != 5 || tr.Attempts[3].Status != 503 {
		t.Fatalf("wrong trade journal: %+v", tr)
	}
}

func TestNearestRankP99(t *testing.T) {
	var s statistics
	for i := 1; i <= 100; i++ {
		s.add(i != 100, time.Duration(i)*time.Millisecond)
	}
	s.finish()
	if s.SuccessPct != 99 || s.P50MS != 50 || s.P95MS != 95 || s.P99MS != 99 || s.MaxMS != 100 {
		t.Fatalf("unexpected stats: %+v", s)
	}
}

func TestParseSKUs(t *testing.T) {
	got, err := parseSKUs("SKU-1, SKU-2 ,SKU-3")
	if err != nil || len(got) != 3 || got[1] != "SKU-2" {
		t.Fatalf("got=%v err=%v", got, err)
	}
	if _, err := parseSKUs("SKU-1,,SKU-2"); err == nil {
		t.Fatal("accepted empty sku element")
	}
}

func TestVerifyDetectsDuplicateAndMissingPayment(t *testing.T) {
	tr := trade{OrderNo: "O1", PaymentNo: "P1", Want: "PAID"}
	row := storedTrade{OrderNo: "O1", PaymentNo: "P1", Status: "PAID", Created: 1, Paid: 1, Payments: 1, MatchingPayments: 1, AppliedCallbacks: 1}
	if got := mismatches(tr, row); len(got) != 0 {
		t.Fatal(got)
	}
	row.Payments = 2
	if got := mismatches(tr, row); len(got) != 1 {
		t.Fatalf("duplicate payment: %v", got)
	}
	row.Payments = 1
	row.AppliedCallbacks = 0
	if got := mismatches(tr, row); len(got) != 1 {
		t.Fatalf("missing callback: %v", got)
	}
}
