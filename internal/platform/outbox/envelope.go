// Package outbox 实现基于 MySQL Outbox 表与 RabbitMQ 的可靠业务事件投递、
// 消费者事务内去重幂等、指数退避重试与死信隔离重放。
//
// 消息演进与兼容策略：
//   - 每条业务事件使用统一的 Envelope 信封，携带稳定且全局唯一的 event_id、event_type 与整数 schema_version；
//   - 向后/向前兼容的增量改动（新增可选字段）保持同一主版本号（如 schema_version=1），
//     消费端解析 JSON 时忽略未知字段、对缺失字段取安全零值，因此旧版消费者可处理新版兼容消息，
//     新版消费者也可处理旧版消息；
//   - 破坏性结构变更须提升 schema_version；消费者收到超出 [MinVersion, MaxVersion] 的消息时
//     直接返回 ErrUnsupportedVersion 并隔离到死信队列（不重试），升级消费者后通过重放工具恢复。
package outbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 业务事件类型（同时作为 RabbitMQ topic routing key）。
const (
	EventOrderPaid       = "order.paid"
	EventRefundRequested = "refund.requested"
)

// SchemaV1 是当前业务事件的默认主版本号。
const SchemaV1 = 1

// RabbitMQ 交换机与默认队列前缀。
const (
	ExchangeEvents     = "rt.events"
	ExchangeDirect     = "rt.events.direct"
	ExchangeDLX        = "rt.events.dlx"
	DefaultQueuePrefix = "rt.q."
)

// AMQP 诊断与路由 Header 键名。
const (
	HeaderSchemaVersion  = "x-schema-version"
	HeaderTenantID       = "x-tenant-id"
	HeaderRetryCount     = "x-retry-count"
	HeaderDLQReason      = "x-dlq-reason"
	HeaderLastError      = "x-last-error"
	HeaderConsumer       = "x-consumer"
	HeaderOriginalKey    = "x-original-routing-key"
	HeaderDeadLetteredAt = "x-dead-lettered-at"
	HeaderReplayedAt     = "x-replayed-at"
)

// DLQ 原因分类。
const (
	DLQReasonInvalidEnvelope    = "invalid_envelope"
	DLQReasonUnsupportedVersion = "unsupported_version"
	DLQReasonMaxRetriesExceeded = "max_retries_exceeded"
)

var (
	// ErrInvalidEnvelope 表示消息无法解析或缺少必填信封字段（不可重试，直接进入死信队列）。
	ErrInvalidEnvelope = errors.New("outbox: invalid envelope")
	// ErrUnsupportedVersion 表示消息 schema_version 超出当前消费者支持范围（不可重试，隔离到死信队列）。
	ErrUnsupportedVersion = errors.New("outbox: unsupported schema version")
)

// Envelope 是所有 RabbitMQ 业务消息的统一信封。
type Envelope struct {
	EventID       string          `json:"event_id"`
	EventType     string          `json:"event_type"`
	SchemaVersion int             `json:"schema_version"`
	TenantID      uint64          `json:"tenant_id"`
	AggregateType string          `json:"aggregate_type"`
	AggregateID   string          `json:"aggregate_id"`
	Producer      string          `json:"producer,omitempty"`
	OccurredAt    time.Time       `json:"occurred_at"`
	Payload       json.RawMessage `json:"payload"`
}

// OrderPaidPayload 是 order.paid（v1）事件的业务载荷。
// 兼容演进时可追加可选字段（如 Note），旧消费者自动忽略未知字段，新消费者对缺失字段取零值。
type OrderPaidPayload struct {
	OrderNo   string    `json:"order_no"`
	PaymentNo string    `json:"payment_no"`
	Amount    int64     `json:"amount"`
	Currency  string    `json:"currency"`
	PaidAt    time.Time `json:"paid_at"`
	Note      string    `json:"note,omitempty"`
}

// RefundRequestedPayload 是 refund.requested（v1）事件的业务载荷。
type RefundRequestedPayload struct {
	RefundID  uint64 `json:"refund_id"`
	RefundNo  string `json:"refund_no"`
	OrderID   uint64 `json:"order_id"`
	PaymentID uint64 `json:"payment_id"`
	Amount    int64  `json:"amount"`
	Reason    string `json:"reason"`
	Note      string `json:"note,omitempty"`
}

// QueueNames 返回消费者对应的主队列、重试队列和死信队列名称。
func QueueNames(prefix, consumer string) (mainQueue, retryQueue, dlqQueue string) {
	if prefix == "" {
		prefix = DefaultQueuePrefix
	}
	mainQueue = prefix + consumer
	return mainQueue, mainQueue + ".retry", mainQueue + ".dlq"
}

// EncodeEnvelope 将信封序列化为 JSON。
func EncodeEnvelope(env Envelope) ([]byte, error) {
	if err := validateEnvelope(env); err != nil {
		return nil, err
	}
	return json.Marshal(env)
}

// DecodeEnvelope 反序列化消息信封并做基础校验。
// 不开启 DisallowUnknownFields，以允许向前/向后兼容的新增可选字段。
func DecodeEnvelope(raw []byte) (Envelope, error) {
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return Envelope{}, fmt.Errorf("%w: %v", ErrInvalidEnvelope, err)
	}
	if err := validateEnvelope(env); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

func validateEnvelope(env Envelope) error {
	if strings.TrimSpace(env.EventID) == "" || len(env.EventID) > 64 {
		return fmt.Errorf("%w: event_id required (1-64 bytes)", ErrInvalidEnvelope)
	}
	if strings.TrimSpace(env.EventType) == "" || len(env.EventType) > 64 {
		return fmt.Errorf("%w: event_type required (1-64 bytes)", ErrInvalidEnvelope)
	}
	if env.SchemaVersion < 1 {
		return fmt.Errorf("%w: schema_version must be >= 1", ErrInvalidEnvelope)
	}
	if env.TenantID == 0 {
		return fmt.Errorf("%w: tenant_id required", ErrInvalidEnvelope)
	}
	if len(env.Payload) == 0 || !json.Valid(env.Payload) {
		return fmt.Errorf("%w: payload must be valid json", ErrInvalidEnvelope)
	}
	return nil
}

// CheckVersion 校验消息主版本是否在消费者支持区间 [minVer, maxVer] 内。
func CheckVersion(ver, minVer, maxVer int) error {
	if minVer <= 0 {
		minVer = SchemaV1
	}
	if maxVer < minVer {
		maxVer = minVer
	}
	if ver < minVer || ver > maxVer {
		return fmt.Errorf("%w: got v%d, supported [v%d, v%d]", ErrUnsupportedVersion, ver, minVer, maxVer)
	}
	return nil
}

// DecodePayload 解析业务载荷（同样忽略未知字段，保证兼容演化）。
func DecodePayload[T any](env Envelope) (T, error) {
	var out T
	if err := json.Unmarshal(env.Payload, &out); err != nil {
		return out, fmt.Errorf("%w: decode payload: %v", ErrInvalidEnvelope, err)
	}
	return out, nil
}
