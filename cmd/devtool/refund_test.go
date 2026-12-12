package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
)

func TestMockRefund(t *testing.T) {
	const secret = "mock-refund-test-secret-at-least-32-bytes"
	t.Setenv("RT_PAYMENT_MOCK_SECRET", secret)
	deliveries := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !mockchannel.Verify(secret, body, r.Header.Get(mockchannel.SignatureHeader)) {
			t.Error("invalid signature")
		}
		var n mockchannel.RefundNotification
		if json.Unmarshal(body, &n) != nil || n.RefundNo != "R1" || n.Amount != 1990 || n.Attempt != 2 || n.Result != "FAILED" || n.Currency != "CNY" || n.ChannelTxnID == "" {
			t.Errorf("unexpected notification: %s", body)
		}
		deliveries <- string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	err := run([]string{"mockrefund", "-url", srv.URL, "-refund", "R1", "-amount", "1990", "-result", "FAILED", "-attempt", "2", "-repeat", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(deliveries) != 2 || <-deliveries != <-deliveries {
		t.Fatal("expected identical redelivery")
	}
}
