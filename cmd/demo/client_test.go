package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EthanChenLabs/reliable-trade/internal/order"
	"github.com/EthanChenLabs/reliable-trade/internal/payment"
	"github.com/EthanChenLabs/reliable-trade/internal/payment/mockchannel"
)

func TestPayRequiresAppliedCallback(t *testing.T) {
	for _, result := range []string{"APPLIED", "REJECTED"} {
		t.Run(result, func(t *testing.T) {
			const secret = "synthetic-demo-callback-test-secret"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/api/v1/orders/O1/payments":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(payment.View{OrderNo: "O1", PaymentNo: "P1", Amount: 990, Currency: "CNY"})
				case "/api/v1/payments/callbacks/mock":
					body, err := io.ReadAll(req.Body)
					if err != nil || !mockchannel.Verify(secret, body, req.Header.Get(mockchannel.SignatureHeader)) {
						t.Error("invalid mock callback signature")
					}
					var note mockchannel.PaymentNotification
					if err := json.Unmarshal(body, &note); err != nil || note.ChannelTxnID != "demo-key-1" || note.PaymentNo != "P1" {
						t.Errorf("unexpected callback: %+v (%v)", note, err)
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"result": result})
				default:
					http.NotFound(w, req)
				}
			}))
			defer server.Close()

			client, err := newClient(server.URL, secret)
			if err != nil {
				t.Fatal(err)
			}
			defer client.http.CloseIdleConnections()
			err = client.pay(t.Context(), "sample-token", "demo-key-1", "/api/v1/orders/O1",
				order.View{OrderNo: "O1", TotalAmount: 990, Currency: "CNY"})
			if result == "APPLIED" && err != nil {
				t.Fatal(err)
			}
			if result == "REJECTED" && (err == nil || !strings.Contains(err.Error(), "REJECTED")) {
				t.Fatalf("rejected callback should fail the demo: %v", err)
			}
		})
	}
}
