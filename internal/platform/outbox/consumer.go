package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/mq"
	"github.com/EthanChenLabs/reliable-trade/internal/platform/tenant"
)

// ConsumerSpec 定义一个 RabbitMQ 业务消费者的拓扑、版本兼容区间与重试策略。
type ConsumerSpec struct {
	Name           string
	RoutingKeys    []string
	MinVersion     int
	MaxVersion     int
	MaxRetries     int
	RetryBaseDelay time.Duration
	Prefetch       int
	// QueuePrefix 为空时使用 DefaultQueuePrefix（"rt.q."）；测试可覆写以隔离队列。
	QueuePrefix string
	// BeforeAck 仅用于故障演练与测试：在事务提交后、发送 AMQP ACK 前调用，返回错误时模拟进程崩溃不 ACK。
	BeforeAck func(Envelope) error
}

// TxHandler 在同一 MySQL 事务内执行业务副作用（去重记录已先写入同一 tx）。
type TxHandler func(ctx context.Context, tx *gorm.DB, env Envelope) error

// DirectHandler 用于需在事务外调用外部/模拟渠道的消费者（如退款执行），
// 由处理函数内部保证幂等并在完成后记录去重；返回 (duplicate, err)。
type DirectHandler func(ctx context.Context, env Envelope) (duplicate bool, err error)

// DeclareBaseExchanges 幂等声明业务消息所需的三张持久交换机。
func DeclareBaseExchanges(ch *amqp.Channel) error {
	for _, ex := range []struct {
		name string
		kind string
	}{
		{ExchangeEvents, "topic"},
		{ExchangeDirect, "direct"},
		{ExchangeDLX, "direct"},
	} {
		if err := ch.ExchangeDeclare(ex.name, ex.kind, true, false, false, false, nil); err != nil {
			return fmt.Errorf("declare exchange %s: %w", ex.name, err)
		}
	}
	return nil
}

// DeclareConsumerTopology 为消费者幂等声明主队列、延迟重试队列与死信队列及绑定关系。
func DeclareConsumerTopology(ch *amqp.Channel, spec ConsumerSpec) (mainQ, retryQ, dlqQ string, err error) {
	if err = DeclareBaseExchanges(ch); err != nil {
		return "", "", "", err
	}
	mainQ, retryQ, dlqQ = QueueNames(spec.QueuePrefix, spec.Name)

	if _, err = ch.QueueDeclare(mainQ, true, false, false, false, nil); err != nil {
		return "", "", "", fmt.Errorf("declare queue %s: %w", mainQ, err)
	}
	for _, rk := range spec.RoutingKeys {
		if err = ch.QueueBind(mainQ, rk, ExchangeEvents, false, nil); err != nil {
			return "", "", "", fmt.Errorf("bind %s to %s (%s): %w", mainQ, ExchangeEvents, rk, err)
		}
	}
	// 绑定到 direct 交换机，使延迟重试与 DLQ 重放只投递给当前消费者，不干扰同一 topic 的其他消费者。
	if err = ch.QueueBind(mainQ, mainQ, ExchangeDirect, false, nil); err != nil {
		return "", "", "", fmt.Errorf("bind %s to %s: %w", mainQ, ExchangeDirect, err)
	}

	// 重试队列：消息 TTL 到期后经 ExchangeDirect 精准回到本消费者的 mainQ。
	retryArgs := amqp.Table{
		"x-dead-letter-exchange":    ExchangeDirect,
		"x-dead-letter-routing-key": mainQ,
	}
	if _, err = ch.QueueDeclare(retryQ, true, false, false, false, retryArgs); err != nil {
		return "", "", "", fmt.Errorf("declare retry queue %s: %w", retryQ, err)
	}

	// 死信队列：存放不兼容版本、畸形报文与重试耗尽的消息，待排查或升级后重放。
	if _, err = ch.QueueDeclare(dlqQ, true, false, false, false, nil); err != nil {
		return "", "", "", fmt.Errorf("declare dlq %s: %w", dlqQ, err)
	}
	if err = ch.QueueBind(dlqQ, mainQ, ExchangeDLX, false, nil); err != nil {
		return "", "", "", fmt.Errorf("bind %s to %s: %w", dlqQ, ExchangeDLX, err)
	}
	return mainQ, retryQ, dlqQ, nil
}

// EnsureTopology 在启动阶段预声明所有消费者的拓扑，保证 Outbox 首次发布前队列已就绪。
func EnsureTopology(ctx context.Context, conn *mq.Conn, specs ...ConsumerSpec) error {
	ch, err := conn.Channel(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = ch.Close() }()
	if err := DeclareBaseExchanges(ch); err != nil {
		return err
	}
	for _, spec := range specs {
		if _, _, _, err := DeclareConsumerTopology(ch, spec); err != nil {
			return err
		}
	}
	return nil
}

// Consumer 封装单个 RabbitMQ 业务消费者的受监管消费循环。
type Consumer struct {
	db   *gorm.DB
	mq   *mq.Conn
	spec ConsumerSpec
	log  *slog.Logger
	now  func() time.Time
}

// NewConsumer 创建消费者。
func NewConsumer(db *gorm.DB, conn *mq.Conn, spec ConsumerSpec, log *slog.Logger) *Consumer {
	if spec.MinVersion <= 0 {
		spec.MinVersion = SchemaV1
	}
	if spec.MaxVersion < spec.MinVersion {
		spec.MaxVersion = spec.MinVersion
	}
	if spec.RetryBaseDelay <= 0 {
		spec.RetryBaseDelay = time.Second
	}
	if spec.Prefetch <= 0 {
		spec.Prefetch = 10
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Consumer{
		db:   db,
		mq:   conn,
		spec: spec,
		log:  log.With("component", "mq-consumer", "consumer", spec.Name),
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// RunTx 运行事务型消费者：在同一 MySQL 事务内写入去重记录和业务副作用，提交成功后手动 ACK。
func (c *Consumer) RunTx(stop, work context.Context, handler TxHandler) {
	c.runLoop(stop, work, func(ctx context.Context, env Envelope) (bool, error) {
		var already bool
		err := c.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			dup, err := RecordConsumed(ctx, tx, c.spec.Name, env, c.now())
			if err != nil {
				return err
			}
			if dup {
				already = true
				return nil
			}
			return handler(ctx, tx, env)
		})
		return already, err
	})
}

// RunDirect 运行自定义幂等消费者（用于包含外部渠道调用的场景，如退款执行）。
func (c *Consumer) RunDirect(stop, work context.Context, handler DirectHandler) {
	c.runLoop(stop, work, handler)
}

func (c *Consumer) runLoop(stop, work context.Context, exec DirectHandler) {
	c.mq.Consume(stop, c.spec.Name, func(chCtx context.Context, ch *amqp.Channel) error {
		mainQ, retryQ, _, err := DeclareConsumerTopology(ch, c.spec)
		if err != nil {
			return err
		}
		if err := ch.Qos(c.spec.Prefetch, 0, false); err != nil {
			return fmt.Errorf("set qos: %w", err)
		}
		deliveries, err := ch.Consume(mainQ, "", false, false, false, false, nil)
		if err != nil {
			return fmt.Errorf("consume %s: %w", mainQ, err)
		}
		for {
			select {
			case <-chCtx.Done():
				return chCtx.Err()
			case d, ok := <-deliveries:
				if !ok {
					return errors.New("deliveries closed")
				}
				if err := c.handleDelivery(work, mainQ, retryQ, d, exec); err != nil {
					return err
				}
			}
		}
	})
}

func (c *Consumer) handleDelivery(ctx context.Context, mainQ, retryQ string, d amqp.Delivery, exec DirectHandler) error {
	env, err := DecodeEnvelope(d.Body)
	if err != nil {
		return c.routeToDLQ(ctx, mainQ, d, "unknown", DLQReasonInvalidEnvelope, err)
	}
	if err := CheckVersion(env.SchemaVersion, c.spec.MinVersion, c.spec.MaxVersion); err != nil {
		return c.routeToDLQ(ctx, mainQ, d, env.EventType, DLQReasonUnsupportedVersion, err)
	}

	tctx := tenant.WithID(ctx, tenant.ID(env.TenantID))
	dup, err := exec(tctx, env)
	if err != nil {
		if errors.Is(err, ErrInvalidEnvelope) {
			return c.routeToDLQ(ctx, mainQ, d, env.EventType, DLQReasonInvalidEnvelope, err)
		}
		if errors.Is(err, ErrUnsupportedVersion) {
			return c.routeToDLQ(ctx, mainQ, d, env.EventType, DLQReasonUnsupportedVersion, err)
		}
		return c.handleFailure(ctx, mainQ, retryQ, d, env, err)
	}

	// 测试钩子：模拟数据库事务已提交但尚未发送 ACK 时进程退出/断连。
	if !dup && c.spec.BeforeAck != nil {
		if hookErr := c.spec.BeforeAck(env); hookErr != nil {
			c.log.Warn("simulated abort before ack", "event_id", env.EventID, "error", hookErr)
			return hookErr
		}
	}

	if err := d.Ack(false); err != nil {
		return fmt.Errorf("ack %s: %w", env.EventID, err)
	}
	if dup {
		metrics.MQConsumed.WithLabelValues(c.spec.Name, env.EventType, "duplicate").Inc()
		c.log.Info("duplicate event ignored", "event_id", env.EventID, "event_type", env.EventType)
	} else {
		metrics.MQConsumed.WithLabelValues(c.spec.Name, env.EventType, "applied").Inc()
		c.log.Info("event consumed", "event_id", env.EventID, "event_type", env.EventType, "schema_version", env.SchemaVersion)
	}
	return nil
}

func (c *Consumer) handleFailure(ctx context.Context, mainQ, retryQ string, d amqp.Delivery, env Envelope, handleErr error) error {
	retries := readRetryCount(d.Headers)
	if retries >= c.spec.MaxRetries {
		return c.routeToDLQ(ctx, mainQ, d, env.EventType, DLQReasonMaxRetriesExceeded, handleErr)
	}
	nextRetry := retries + 1
	delay := retryDelay(c.spec.RetryBaseDelay, retries)
	headers := cloneHeaders(d.Headers)
	headers[HeaderRetryCount] = int32(nextRetry)
	headers[HeaderLastError] = truncateErr(handleErr, 256)
	headers[HeaderConsumer] = c.spec.Name
	if _, ok := headers[HeaderOriginalKey]; !ok {
		headers[HeaderOriginalKey] = d.RoutingKey
	}

	pubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	msg := amqp.Publishing{
		ContentType:  d.ContentType,
		DeliveryMode: amqp.Persistent,
		MessageId:    d.MessageId,
		Type:         d.Type,
		Timestamp:    d.Timestamp,
		Expiration:   strconv.FormatInt(delay.Milliseconds(), 10),
		Headers:      headers,
		Body:         d.Body,
	}
	if err := c.mq.PublishConfirm(pubCtx, "", retryQ, msg); err != nil {
		// 投递重试队列失败时绝不 ACK，交给 broker 保留并重投。
		_ = d.Nack(false, true)
		return fmt.Errorf("publish retry for %s: %w", env.EventID, err)
	}
	if err := d.Ack(false); err != nil {
		return fmt.Errorf("ack after retry publish %s: %w", env.EventID, err)
	}
	metrics.MQConsumed.WithLabelValues(c.spec.Name, env.EventType, "retry").Inc()
	c.log.Warn("event scheduled for retry",
		"event_id", env.EventID, "event_type", env.EventType,
		"retry", nextRetry, "max_retries", c.spec.MaxRetries,
		"delay", delay.String(), "error", handleErr)
	return nil
}

func (c *Consumer) routeToDLQ(ctx context.Context, mainQ string, d amqp.Delivery, eventType, reason string, cause error) error {
	headers := cloneHeaders(d.Headers)
	headers[HeaderDLQReason] = reason
	headers[HeaderLastError] = truncateErr(cause, 256)
	headers[HeaderConsumer] = c.spec.Name
	headers[HeaderDeadLetteredAt] = c.now().Format(time.RFC3339Nano)
	if _, ok := headers[HeaderOriginalKey]; !ok {
		headers[HeaderOriginalKey] = d.RoutingKey
	}

	pubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	msg := amqp.Publishing{
		ContentType:  d.ContentType,
		DeliveryMode: amqp.Persistent,
		MessageId:    d.MessageId,
		Type:         d.Type,
		Timestamp:    d.Timestamp,
		Headers:      headers,
		Body:         d.Body,
	}
	if err := c.mq.PublishConfirm(pubCtx, ExchangeDLX, mainQ, msg); err != nil {
		_ = d.Nack(false, true)
		return fmt.Errorf("publish dlq for %s: %w", d.MessageId, err)
	}
	if err := d.Ack(false); err != nil {
		return fmt.Errorf("ack after dlq publish %s: %w", d.MessageId, err)
	}
	metrics.MQConsumed.WithLabelValues(c.spec.Name, eventType, "dlq").Inc()
	c.log.Warn("event routed to dead letter queue",
		"event_id", d.MessageId, "event_type", eventType, "reason", reason, "error", cause)
	return nil
}

// ReplayOptions 控制从死信队列重放消息到目标消费者主队列的行为。
type ReplayOptions struct {
	Consumer    string
	QueuePrefix string
	Reason      string // 可选：仅重放匹配 x-dlq-reason 的消息
	EventID     string // 可选：仅重放指定 event_id
	Limit       int    // 最多扫描/重放条数，默认 100
	DryRun      bool   // true 时只查看不消费，关闭 channel 后消息原样保留在 DLQ
}

// DLQEntry 是死信队列中一条消息的摘要信息。
type DLQEntry struct {
	EventID       string
	EventType     string
	SchemaVersion int
	Reason        string
	RetryCount    int
	LastError     string
	Replayed      bool
}

// ReplayReport 汇总一次 DLQ 查看或重放的结果。
type ReplayReport struct {
	Queue    string
	Scanned  int
	Replayed int
	Skipped  int
	Entries  []DLQEntry
}

// ReplayDLQ 从 <prefix><consumer>.dlq 查看或安全重放消息到对应消费者主队列（经 ExchangeDirect）。
// 仅对重放成功并拿到 Publisher Confirm 的消息执行 ACK；未匹配或 DryRun 的消息在关闭 channel 时原样退回 DLQ。
func ReplayDLQ(ctx context.Context, conn *mq.Conn, opts ReplayOptions) (ReplayReport, error) {
	if opts.Consumer == "" {
		return ReplayReport{}, errors.New("consumer is required")
	}
	if opts.Limit <= 0 {
		opts.Limit = 100
	}
	mainQ, _, dlqQ := QueueNames(opts.QueuePrefix, opts.Consumer)
	rep := ReplayReport{Queue: dlqQ}

	ch, err := conn.Channel(ctx)
	if err != nil {
		return rep, err
	}
	defer func() { _ = ch.Close() }()

	for rep.Scanned < opts.Limit {
		d, ok, err := ch.Get(dlqQ, false)
		if err != nil {
			return rep, fmt.Errorf("get from %s: %w", dlqQ, err)
		}
		if !ok {
			break
		}
		rep.Scanned++

		entry := DLQEntry{
			EventID:    d.MessageId,
			EventType:  d.Type,
			Reason:     headerString(d.Headers, HeaderDLQReason),
			RetryCount: readRetryCount(d.Headers),
			LastError:  headerString(d.Headers, HeaderLastError),
		}
		if env, derr := DecodeEnvelope(d.Body); derr == nil {
			if entry.EventID == "" {
				entry.EventID = env.EventID
			}
			if entry.EventType == "" {
				entry.EventType = env.EventType
			}
			entry.SchemaVersion = env.SchemaVersion
		}

		matched := (opts.Reason == "" || entry.Reason == opts.Reason) &&
			(opts.EventID == "" || entry.EventID == opts.EventID)
		if !matched || opts.DryRun {
			rep.Skipped++
			rep.Entries = append(rep.Entries, entry)
			// 保持未 ACK，等待函数返回关闭 channel 时由 broker 原样退回 DLQ，避免循环中重复读到同一条消息。
			continue
		}

		headers := cloneHeaders(d.Headers)
		headers[HeaderRetryCount] = int32(0)
		delete(headers, HeaderDLQReason)
		delete(headers, HeaderLastError)
		delete(headers, HeaderDeadLetteredAt)
		headers[HeaderReplayedAt] = time.Now().UTC().Format(time.RFC3339Nano)

		pubCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		pubErr := conn.PublishConfirm(pubCtx, ExchangeDirect, mainQ, amqp.Publishing{
			ContentType:  d.ContentType,
			DeliveryMode: amqp.Persistent,
			MessageId:    d.MessageId,
			Type:         d.Type,
			Timestamp:    d.Timestamp,
			Headers:      headers,
			Body:         d.Body,
		})
		cancel()
		if pubErr != nil {
			return rep, fmt.Errorf("replay %s to %s: %w", entry.EventID, mainQ, pubErr)
		}
		if err := d.Ack(false); err != nil {
			return rep, fmt.Errorf("ack replayed %s: %w", entry.EventID, err)
		}
		entry.Replayed = true
		rep.Replayed++
		rep.Entries = append(rep.Entries, entry)
	}
	return rep, nil
}

func retryDelay(base time.Duration, retries int) time.Duration {
	if retries < 0 {
		retries = 0
	}
	if retries > 5 {
		retries = 5
	}
	d := base << retries
	if d > 60*time.Second {
		return 60 * time.Second
	}
	return d
}

func readRetryCount(h amqp.Table) int {
	if h == nil {
		return 0
	}
	switch v := h[HeaderRetryCount].(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case uint32:
		return int(v)
	case uint64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	default:
		return 0
	}
}

func headerString(h amqp.Table, key string) string {
	if h == nil {
		return ""
	}
	s, _ := h[key].(string)
	return s
}

func cloneHeaders(h amqp.Table) amqp.Table {
	out := make(amqp.Table, len(h)+4)
	for k, v := range h {
		out[k] = v
	}
	return out
}
