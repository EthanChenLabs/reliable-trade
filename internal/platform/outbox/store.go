package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/database"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/mq"
)

const (
	StatusPending   = "PENDING"
	StatusPublished = "PUBLISHED"
)

// Event 对应 outbox_events 表。
type Event struct {
	ID            uint64 `gorm:"primaryKey"`
	TenantID      uint64
	EventID       string
	EventType     string
	SchemaVersion int
	AggregateType string
	AggregateID   string
	Payload       string
	Status        string
	Attempts      int
	NextAttemptAt time.Time
	LastError     string
	PublishedAt   *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (Event) TableName() string { return "outbox_events" }

// ConsumedEvent 对应 mq_consumed_events 表，按 (consumer, event_id) 保证消费幂等。
type ConsumedEvent struct {
	ID            uint64 `gorm:"primaryKey"`
	TenantID      uint64
	Consumer      string
	EventID       string
	EventType     string
	SchemaVersion int
	AggregateID   string
	ProcessedAt   time.Time
}

func (ConsumedEvent) TableName() string { return "mq_consumed_events" }

// OrderNotification 对应 order_notifications 表（order.paid 消费者的业务副作用落表）。
type OrderNotification struct {
	ID            uint64 `gorm:"primaryKey"`
	TenantID      uint64
	EventID       string
	OrderNo       string
	PaymentNo     string
	Amount        int64
	Currency      string
	SchemaVersion int
	Note          string
	CreatedAt     time.Time
}

func (OrderNotification) TableName() string { return "order_notifications" }

// WriteInput 是业务事务写入 Outbox 的参数。
type WriteInput struct {
	TenantID      uint64
	EventID       string
	EventType     string
	SchemaVersion int
	AggregateType string
	AggregateID   string
	Payload       any
}

// Write 在调用方的 MySQL 事务 tx 内写入一条 Outbox 事件。
// 相同 event_id 重复写入会被唯一键幂等忽略，不覆盖原事件。
func Write(ctx context.Context, tx *gorm.DB, in WriteInput) error {
	if in.SchemaVersion <= 0 {
		in.SchemaVersion = SchemaV1
	}
	if in.TenantID == 0 || in.EventID == "" || in.EventType == "" {
		return fmt.Errorf("%w: tenant_id, event_id and event_type are required", ErrInvalidEnvelope)
	}
	raw, err := json.Marshal(in.Payload)
	if err != nil {
		return fmt.Errorf("marshal outbox payload: %w", err)
	}
	now := time.Now().UTC()
	row := Event{
		TenantID:      in.TenantID,
		EventID:       in.EventID,
		EventType:     in.EventType,
		SchemaVersion: in.SchemaVersion,
		AggregateType: in.AggregateType,
		AggregateID:   in.AggregateID,
		Payload:       string(raw),
		Status:        StatusPending,
		NextAttemptAt: now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	return tx.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
}

// RecordConsumed 在事务 tx 内写入消费者去重记录。
// 返回 already=true 表示该 (consumer, event_id) 已成功处理过，调用方应跳过业务副作用并直接 ACK。
func RecordConsumed(ctx context.Context, tx *gorm.DB, consumer string, env Envelope, now time.Time) (bool, error) {
	rec := ConsumedEvent{
		TenantID:      env.TenantID,
		Consumer:      consumer,
		EventID:       env.EventID,
		EventType:     env.EventType,
		SchemaVersion: env.SchemaVersion,
		AggregateID:   env.AggregateID,
		ProcessedAt:   now.UTC(),
	}
	if err := tx.WithContext(ctx).Create(&rec).Error; err != nil {
		if database.IsDuplicateKey(err) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// IsConsumed 检查 (consumer, event_id) 是否已记录消费完成。
func IsConsumed(ctx context.Context, db *gorm.DB, consumer, eventID string) (bool, error) {
	var id uint64
	err := db.WithContext(ctx).Model(&ConsumedEvent{}).
		Select("id").Where("consumer = ? AND event_id = ?", consumer, eventID).Take(&id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Relay 从 outbox_events 扫描待发布事件，并以 Publisher Confirm 投递到 RabbitMQ。
type Relay struct {
	db       *gorm.DB
	mq       *mq.Conn
	cfg      config.OutboxConfig
	producer string
	exchange string
	log      *slog.Logger
	now      func() time.Time
}

// NewRelay 创建 Outbox 中继。
func NewRelay(db *gorm.DB, conn *mq.Conn, cfg config.OutboxConfig, producer string, log *slog.Logger) *Relay {
	def := config.Default().Outbox
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = def.PollInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = def.BatchSize
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = def.LeaseDuration
	}
	if cfg.PublishTimeout <= 0 {
		cfg.PublishTimeout = def.PublishTimeout
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Relay{
		db:       db,
		mq:       conn,
		cfg:      cfg,
		producer: producer,
		exchange: ExchangeEvents,
		log:      log.With("component", "outbox-relay"),
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// CountPending 返回当前处于 PENDING 的事件总数。
func (r *Relay) CountPending(ctx context.Context) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&Event{}).Where("status = ?", StatusPending).Count(&n).Error
	return n, err
}

// RunOnce 执行一轮扫描与发布，返回本轮成功发布与失败的事件数。
func (r *Relay) RunOnce(ctx context.Context) (published, failed int, err error) {
	if n, cerr := r.CountPending(ctx); cerr == nil {
		metrics.OutboxPending.Set(float64(n))
	}
	var ids []uint64
	if err := r.db.WithContext(ctx).Model(&Event{}).
		Select("id").
		Where("status = ? AND next_attempt_at <= ?", StatusPending, r.now()).
		Order("next_attempt_at, id").
		Limit(r.cfg.BatchSize).
		Pluck("id", &ids).Error; err != nil {
		return 0, 0, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return published, failed, ctx.Err()
		}
		ok, perr := r.deliverOne(ctx, id)
		if perr != nil {
			failed++
			r.log.Warn("outbox publish failed", "outbox_id", id, "error", perr)
			continue
		}
		if ok {
			published++
		}
	}
	if n, cerr := r.CountPending(ctx); cerr == nil {
		metrics.OutboxPending.Set(float64(n))
	}
	return published, failed, nil
}

// Run 持续轮询发布待投递事件，收到 stop 信号后等待当前批次完成退出。
func (r *Relay) Run(stop, work context.Context) {
	for stop.Err() == nil {
		published, failed, err := r.RunOnce(work)
		if err != nil && !errors.Is(err, context.Canceled) {
			r.log.Error("outbox relay scan failed", "error", err)
		}
		if published > 0 || failed > 0 {
			r.log.Info("outbox relay batch finished", "published", published, "failed", failed)
		}
		// 满批时继续拉取下一批，减少积压延迟。
		if published >= r.cfg.BatchSize && failed == 0 && stop.Err() == nil {
			continue
		}
		t := time.NewTimer(r.cfg.PollInterval)
		select {
		case <-stop.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (r *Relay) deliverOne(ctx context.Context, id uint64) (bool, error) {
	var ev Event
	// 1. 短事务按 SKIP LOCKED 领取租约，避免跨网络发布期间长期持有行锁。
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := r.now()
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("id = ? AND status = ? AND next_attempt_at <= ?", id, StatusPending, now).
			Take(&ev).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		ev.Attempts++
		leaseUntil := now.Add(r.cfg.LeaseDuration)
		return tx.Model(&Event{}).Where("id = ? AND status = ?", ev.ID, StatusPending).
			Updates(map[string]any{
				"attempts":        ev.Attempts,
				"next_attempt_at": leaseUntil,
			}).Error
	})
	if err != nil || ev.ID == 0 {
		return false, err
	}

	env := Envelope{
		EventID:       ev.EventID,
		EventType:     ev.EventType,
		SchemaVersion: ev.SchemaVersion,
		TenantID:      ev.TenantID,
		AggregateType: ev.AggregateType,
		AggregateID:   ev.AggregateID,
		Producer:      r.producer,
		OccurredAt:    ev.CreatedAt.UTC(),
		Payload:       json.RawMessage(ev.Payload),
	}
	body, err := EncodeEnvelope(env)
	if err != nil {
		// 非法事件不可恢复，延长退避并记录错误等待人工排查。
		r.markFailed(ctx, ev.ID, ev.Attempts, err)
		metrics.OutboxPublished.WithLabelValues(ev.EventType, "error").Inc()
		return false, err
	}

	pubCtx, cancel := context.WithTimeout(ctx, r.cfg.PublishTimeout)
	defer cancel()
	msg := amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Persistent,
		MessageId:    ev.EventID,
		Type:         ev.EventType,
		Timestamp:    ev.CreatedAt.UTC(),
		Headers: amqp.Table{
			HeaderSchemaVersion: int32(ev.SchemaVersion),
			HeaderTenantID:      int64(ev.TenantID),
		},
		Body: body,
	}
	if err := r.mq.PublishConfirm(pubCtx, r.exchange, ev.EventType, msg); err != nil {
		r.markFailed(ctx, ev.ID, ev.Attempts, err)
		metrics.OutboxPublished.WithLabelValues(ev.EventType, "error").Inc()
		return false, err
	}

	now := r.now()
	if err := r.db.WithContext(ctx).Model(&Event{}).
		Where("id = ? AND status = ?", ev.ID, StatusPending).
		Updates(map[string]any{
			"status":       StatusPublished,
			"published_at": now,
			"last_error":   "",
		}).Error; err != nil {
		return false, err
	}
	metrics.OutboxPublished.WithLabelValues(ev.EventType, "ok").Inc()
	return true, nil
}

func (r *Relay) markFailed(ctx context.Context, id uint64, attempts int, pubErr error) {
	delay := relayBackoff(attempts)
	msg := truncateErr(pubErr, 250)
	_ = r.db.WithContext(ctx).Model(&Event{}).
		Where("id = ? AND status = ?", id, StatusPending).
		Updates(map[string]any{
			"next_attempt_at": r.now().Add(delay),
			"last_error":      msg,
		}).Error
}

func relayBackoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	shift := attempts - 1
	if shift > 6 {
		shift = 6
	}
	d := 500 * time.Millisecond << shift
	if d > 30*time.Second {
		return 30 * time.Second
	}
	return d
}

func truncateErr(err error, maxLen int) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
