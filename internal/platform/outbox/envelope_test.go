package outbox

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestEnvelopeEncodeDecodeAndCompatibility(t *testing.T) {
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)

	// 1. 旧版 v1 最小字段消息 -> 新版消费者（包含可选 Note 字段）正常解码并取零值。
	oldRaw := []byte(`{
		"event_id": "evt_order_paid_O1",
		"event_type": "order.paid",
		"schema_version": 1,
		"tenant_id": 10,
		"aggregate_type": "order",
		"aggregate_id": "O1",
		"occurred_at": "2026-12-20T08:00:00Z",
		"payload": {"order_no":"O1","payment_no":"P1","amount":1000,"currency":"CNY","paid_at":"2026-12-20T08:00:00Z"}
	}`)
	env, err := DecodeEnvelope(oldRaw)
	if err != nil {
		t.Fatalf("decode old v1: %v", err)
	}
	if err := CheckVersion(env.SchemaVersion, 1, 2); err != nil {
		t.Fatalf("v1 should be accepted by [1,2]: %v", err)
	}
	p, err := DecodePayload[OrderPaidPayload](env)
	if err != nil || p.OrderNo != "O1" || p.Note != "" {
		t.Fatalf("unexpected payload: %+v err=%v", p, err)
	}

	// 2. 新版兼容消息（信封和载荷都带未知新增字段，保持 schema_version=1）-> 旧版消费者忽略未知字段正常处理。
	compatRaw := []byte(`{
		"event_id": "evt_order_paid_O2",
		"event_type": "order.paid",
		"schema_version": 1,
		"tenant_id": 10,
		"aggregate_type": "order",
		"aggregate_id": "O2",
		"producer": "v0.4.1",
		"trace_source": "canary-extra-envelope-field",
		"occurred_at": "2026-12-20T08:00:00Z",
		"payload": {"order_no":"O2","payment_no":"P2","amount":2000,"currency":"CNY","paid_at":"2026-12-20T08:00:00Z","note":"vip","future_flag":true}
	}`)
	env2, err := DecodeEnvelope(compatRaw)
	if err != nil {
		t.Fatalf("decode compat v1: %v", err)
	}
	if err := CheckVersion(env2.SchemaVersion, 1, 1); err != nil {
		t.Fatalf("compat v1 should be accepted by [1,1]: %v", err)
	}
	// 模拟仅认识原始字段的旧版载荷结构
	type legacyOrderPaid struct {
		OrderNo   string `json:"order_no"`
		PaymentNo string `json:"payment_no"`
		Amount    int64  `json:"amount"`
		Currency  string `json:"currency"`
	}
	lp, err := DecodePayload[legacyOrderPaid](env2)
	if err != nil || lp.OrderNo != "O2" || lp.Amount != 2000 {
		t.Fatalf("legacy decode compat payload: %+v err=%v", lp, err)
	}

	// 3. 不兼容版本（schema_version=2）被 [1,1] 消费者拒绝，返回 ErrUnsupportedVersion。
	v2Env := Envelope{
		EventID:       "evt_order_paid_O3",
		EventType:     EventOrderPaid,
		SchemaVersion: 2,
		TenantID:      10,
		AggregateType: "order",
		AggregateID:   "O3",
		OccurredAt:    now,
		Payload:       json.RawMessage(`{"order_no":"O3"}`),
	}
	encoded, err := EncodeEnvelope(v2Env)
	if err != nil {
		t.Fatalf("encode v2: %v", err)
	}
	decoded, err := DecodeEnvelope(encoded)
	if err != nil {
		t.Fatalf("decode v2: %v", err)
	}
	if err := CheckVersion(decoded.SchemaVersion, 1, 1); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("expected ErrUnsupportedVersion, got %v", err)
	}
	if err := CheckVersion(decoded.SchemaVersion, 1, 2); err != nil {
		t.Fatalf("v2 should be accepted by [1,2]: %v", err)
	}
}

func TestInvalidEnvelopesRejected(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"malformed json", `{bad`},
		{"missing event_id", `{"event_type":"order.paid","schema_version":1,"tenant_id":1,"payload":{}}`},
		{"missing event_type", `{"event_id":"e1","schema_version":1,"tenant_id":1,"payload":{}}`},
		{"zero schema_version", `{"event_id":"e1","event_type":"order.paid","schema_version":0,"tenant_id":1,"payload":{}}`},
		{"zero tenant_id", `{"event_id":"e1","event_type":"order.paid","schema_version":1,"tenant_id":0,"payload":{}}`},
		{"missing payload", `{"event_id":"e1","event_type":"order.paid","schema_version":1,"tenant_id":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeEnvelope([]byte(tc.raw)); !errors.Is(err, ErrInvalidEnvelope) {
				t.Fatalf("want ErrInvalidEnvelope, got %v", err)
			}
		})
	}
}

func TestBackoffAndRetryDelays(t *testing.T) {
	if got := relayBackoff(1); got != 500*time.Millisecond {
		t.Fatalf("relayBackoff(1)=%v", got)
	}
	if got := relayBackoff(20); got != 30*time.Second {
		t.Fatalf("relayBackoff(20)=%v, want 30s cap", got)
	}
	if got := retryDelay(time.Second, 0); got != time.Second {
		t.Fatalf("retryDelay(0)=%v", got)
	}
	if got := retryDelay(time.Second, 2); got != 4*time.Second {
		t.Fatalf("retryDelay(2)=%v", got)
	}
	if got := retryDelay(10*time.Second, 5); got != 60*time.Second {
		t.Fatalf("retryDelay cap=%v, want 60s", got)
	}
}
