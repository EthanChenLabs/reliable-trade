// Package mq 管理 RabbitMQ 连接。
//
// Conn 在连接断开（broker 重启、网络中断、被管理端关闭）后会在后台按指数退避自动重连，
// 不需要重启进程；重连期间 Ping 返回错误，/readyz 显示 rabbitmq 不可用，连上后自动恢复。
//
// 交换机/队列声明、publisher confirm、重试与死信在 V0.4（Outbox）引入，见计划 §04。
// 在那之前本包提供两类构件，消费者与发布者都应通过它们使用连接，而不是自己持有 *amqp.Channel：
//   - Consume：在一个受监管的 channel 上运行 setup 函数（声明拓扑 + 消费），channel 或连接断开后自动重新执行；
//   - Publish：在一个复用的 channel 上发布，channel 失效时下次调用自动重新打开。
package mq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

// ErrClosed 表示 Conn 已被 Close。
var ErrClosed = errors.New("rabbitmq: connection closed by application")

// 默认值与 config.Default 保持一致；cfg 中未设置（零值）时使用。
const (
	defaultReconnectMin = 500 * time.Millisecond
	defaultReconnectMax = 30 * time.Second
	dialTimeout         = 10 * time.Second
)

// Conn 是一个会自动重连的 AMQP 连接。并发安全。
type Conn struct {
	url    string
	minGap time.Duration
	maxGap time.Duration
	log    *slog.Logger

	mu      sync.Mutex
	conn    *amqp.Connection
	ready   chan struct{} // 连接可用时为已关闭状态；断线时换成新的未关闭 channel
	lastErr error         // 最近一次断线或重连失败的原因
	pubCh   *amqp.Channel // Publish 复用的 channel

	confirmMu      sync.Mutex
	confirmCh      *amqp.Channel
	confirmNotify  <-chan amqp.Confirmation
	confirmClosing <-chan *amqp.Error

	reconnects atomic.Uint64 // 断线后重连成功的次数（指标用）

	closing   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// Dial 建立首个连接（失败直接返回错误，保持启动时快速失败），之后在后台监控并自动重连。
func Dial(cfg config.RabbitMQConfig, log *slog.Logger) (*Conn, error) {
	if log == nil {
		log = slog.Default()
	}
	c := &Conn{
		url:     cfg.URL,
		minGap:  cfg.ReconnectMin,
		maxGap:  cfg.ReconnectMax,
		log:     log.With("dependency", "rabbitmq"),
		ready:   make(chan struct{}),
		closing: make(chan struct{}),
	}
	if c.minGap <= 0 {
		c.minGap = defaultReconnectMin
	}
	if c.maxGap < c.minGap {
		c.maxGap = max(defaultReconnectMax, c.minGap)
	}
	conn, err := c.dial()
	if err != nil {
		return nil, fmt.Errorf("dial rabbitmq: %w", err)
	}
	c.setUp(conn)
	c.wg.Add(1)
	go c.supervise(conn)
	return c, nil
}

func (c *Conn) dial() (*amqp.Connection, error) {
	return amqp.DialConfig(c.url, amqp.Config{
		Properties: amqp.Table{"connection_name": "reliable-trade"},
		Dial:       amqp.DefaultDial(dialTimeout),
	})
}

// supervise 等待当前连接断开，然后按退避重连，直到 Close。
func (c *Conn) supervise(conn *amqp.Connection) {
	defer c.wg.Done()
	for {
		closed := conn.NotifyClose(make(chan *amqp.Error, 1))
		var reason error
		select {
		case <-c.closing:
			return
		case amqpErr, ok := <-closed:
			// ok == false：连接在注册前已关闭，或被正常关闭且没有错误。
			if ok && amqpErr != nil {
				reason = amqpErr
			} else {
				reason = errors.New("connection closed")
			}
		}
		select {
		case <-c.closing:
			return
		default:
		}
		c.setDown(reason)
		c.log.Warn("rabbitmq connection lost, reconnecting", "error", reason)

		conn = c.redial()
		if conn == nil {
			return // Close 被调用
		}
		c.reconnects.Add(1)
		c.setUp(conn)
	}
}

// redial 按指数退避重试，成功返回新连接；Close 时返回 nil。
func (c *Conn) redial() *amqp.Connection {
	start := time.Now()
	for attempt := 0; ; attempt++ {
		wait := backoff(attempt, c.minGap, c.maxGap)
		t := time.NewTimer(wait)
		select {
		case <-c.closing:
			t.Stop()
			return nil
		case <-t.C:
		}
		conn, err := c.dial()
		if err == nil {
			// 拨号期间可能已经 Close：丢弃新连接。
			select {
			case <-c.closing:
				_ = conn.Close()
				return nil
			default:
			}
			c.log.Info("rabbitmq reconnected", "attempts", attempt+1, "downtime", time.Since(start).Round(time.Millisecond).String())
			return conn
		}
		c.mu.Lock()
		c.lastErr = err
		c.mu.Unlock()
		c.log.Warn("rabbitmq reconnect failed", "attempt", attempt+1, "next_in", backoff(attempt+1, c.minGap, c.maxGap).String(), "error", err)
	}
}

// backoff 返回第 attempt 次（从 0 开始）重试前的等待时间：min·2^attempt，封顶 max，
// 再在 [d/2, d] 之间随机抖动，避免多个实例在 broker 恢复的同一时刻一起重连。
func backoff(attempt int, minGap, maxGap time.Duration) time.Duration {
	d := maxGap
	if attempt < 30 {
		if v := minGap << attempt; v > 0 && v < maxGap {
			d = v
		}
	}
	half := d / 2
	return half + rand.N(d-half+1)
}

func (c *Conn) setUp(conn *amqp.Connection) {
	c.mu.Lock()
	c.conn = conn
	c.lastErr = nil
	c.pubCh = nil
	close(c.ready)
	c.mu.Unlock()
	c.resetConfirmChannel()
}

func (c *Conn) setDown(reason error) {
	c.mu.Lock()
	c.conn = nil
	c.lastErr = reason
	c.pubCh = nil
	c.ready = make(chan struct{})
	c.mu.Unlock()
	c.resetConfirmChannel()
}

func (c *Conn) resetConfirmChannel() {
	c.confirmMu.Lock()
	ch := c.confirmCh
	c.confirmCh = nil
	c.confirmNotify = nil
	c.confirmClosing = nil
	c.confirmMu.Unlock()
	if ch != nil {
		_ = ch.Close()
	}
}

// current 返回当前可用连接；断线中返回带原因的错误。
func (c *Conn) current() (*amqp.Connection, error) {
	if c == nil {
		return nil, errors.New("rabbitmq not configured")
	}
	select {
	case <-c.closing:
		return nil, ErrClosed
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil || c.conn.IsClosed() {
		if c.lastErr != nil {
			return nil, fmt.Errorf("rabbitmq disconnected, reconnecting: %w", c.lastErr)
		}
		return nil, errors.New("rabbitmq disconnected, reconnecting")
	}
	return c.conn, nil
}

// Connected 报告当前连接是否可用（指标用，不做网络调用）。
func (c *Conn) Connected() bool {
	_, err := c.current()
	return err == nil
}

// Reconnects 返回断线后重连成功的次数。
func (c *Conn) Reconnects() uint64 {
	if c == nil {
		return 0
	}
	return c.reconnects.Load()
}

// Ping 检查连接是否可用（打开并关闭一个 channel）。断线重连期间返回错误，重连成功后自动恢复。
func (c *Conn) Ping(context.Context) error {
	conn, err := c.current()
	if err != nil {
		return err
	}
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	return ch.Close()
}

// Channel 打开一个新 channel。断线时等待重连，直到 ctx 结束或 Close。调用方负责关闭 channel。
func (c *Conn) Channel(ctx context.Context) (*amqp.Channel, error) {
	for {
		c.mu.Lock()
		ready := c.ready
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.closing:
			return nil, ErrClosed
		case <-ready:
		}
		conn, err := c.current()
		if errors.Is(err, ErrClosed) {
			return nil, err
		}
		if err != nil {
			// 刚就绪又断开，后台尚未标记为断线：稍等再看。
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		ch, err := conn.Channel()
		if err == nil {
			return ch, nil
		}
		if !conn.IsClosed() {
			return nil, err // 连接正常但开 channel 失败（如 channel_max），不是断线问题
		}
	}
}

// Consume 在受监管的 channel 上运行 setup，直到 ctx 结束或 Close。
//
// setup 负责声明拓扑并开始消费，处理到 deliveries 关闭为止；其 ctx 在 channel 关闭时取消。
// channel 或连接断开（或 setup 返回错误）后会按退避重新打开 channel 并再次调用 setup，
// 因此 setup 必须可重复执行（声明是幂等的；未 ack 的消息会被 broker 重新投递，消费端需幂等）。
func (c *Conn) Consume(ctx context.Context, name string, setup func(ctx context.Context, ch *amqp.Channel) error) {
	log := c.log.With("consumer", name)
	for attempt := 0; ; {
		ch, err := c.Channel(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, ErrClosed) {
				return
			}
			log.Warn("consumer open channel failed", "error", err)
		} else {
			started := time.Now()
			err = c.runOnChannel(ctx, ch, setup)
			if ctx.Err() != nil {
				return
			}
			if time.Since(started) > c.maxGap {
				attempt = 0 // 运行了足够久，视为恢复过，重置退避
			}
			log.Warn("consumer stopped, restarting", "error", err)
		}
		wait := backoff(attempt, c.minGap, c.maxGap)
		attempt++
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-c.closing:
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (c *Conn) runOnChannel(ctx context.Context, ch *amqp.Channel, setup func(context.Context, *amqp.Channel) error) error {
	defer func() { _ = ch.Close() }()
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	chClosed := ch.NotifyClose(make(chan *amqp.Error, 1))
	go func() {
		select {
		case e, ok := <-chClosed:
			if ok && e != nil {
				cancel(e)
			} else {
				cancel(errors.New("channel closed"))
			}
		case <-c.closing:
			cancel(ErrClosed)
		case <-runCtx.Done():
		}
	}()
	err := setup(runCtx, ch)
	if err == nil {
		err = context.Cause(runCtx)
	}
	if err == nil {
		err = errors.New("setup returned")
	}
	return err
}

// Publish 在复用的 channel 上发布一条消息。断线时立即返回错误（不阻塞业务请求），
// channel 失效后下次调用自动重新打开。可靠投递（confirm + Outbox 重试）在 V0.4 实现。
func (c *Conn) Publish(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	conn, err := c.current()
	if err != nil {
		return err
	}
	c.mu.Lock()
	ch := c.pubCh
	if ch == nil || ch.IsClosed() {
		ch, err = conn.Channel()
		if err != nil {
			c.mu.Unlock()
			return fmt.Errorf("open publish channel: %w", err)
		}
		c.pubCh = ch
	}
	c.mu.Unlock()
	if err := ch.PublishWithContext(ctx, exchange, key, false, false, msg); err != nil {
		c.mu.Lock()
		if c.pubCh == ch {
			c.pubCh = nil
		}
		c.mu.Unlock()
		_ = ch.Close()
		return fmt.Errorf("publish: %w", err)
	}
	return nil
}

// PublishConfirm 在开启 publisher confirm 的专用 channel 上发布消息，并等待 broker 确认。
// 任一发布失败、broker Nack、channel 关闭或超时都会返回错误并重置 confirm channel，
// 由调用方（如 Outbox Relay）按退避重试。
func (c *Conn) PublishConfirm(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	conn, err := c.current()
	if err != nil {
		return err
	}
	c.confirmMu.Lock()
	defer c.confirmMu.Unlock()

	if c.confirmCh == nil || c.confirmCh.IsClosed() {
		ch, err := conn.Channel()
		if err != nil {
			return fmt.Errorf("open confirm channel: %w", err)
		}
		if err := ch.Confirm(false); err != nil {
			_ = ch.Close()
			return fmt.Errorf("enable publisher confirm: %w", err)
		}
		c.confirmCh = ch
		c.confirmNotify = ch.NotifyPublish(make(chan amqp.Confirmation, 1))
		c.confirmClosing = ch.NotifyClose(make(chan *amqp.Error, 1))
	}

	dropCh := func() {
		if c.confirmCh != nil {
			_ = c.confirmCh.Close()
			c.confirmCh = nil
			c.confirmNotify = nil
			c.confirmClosing = nil
		}
	}

	if err := c.confirmCh.PublishWithContext(ctx, exchange, key, false, false, msg); err != nil {
		dropCh()
		return fmt.Errorf("publish confirm: %w", err)
	}
	select {
	case conf, ok := <-c.confirmNotify:
		if !ok {
			dropCh()
			return errors.New("publish confirm channel closed before confirmation")
		}
		if !conf.Ack {
			dropCh()
			return errors.New("publish nacked by broker")
		}
		return nil
	case amqpErr := <-c.confirmClosing:
		dropCh()
		if amqpErr != nil {
			return fmt.Errorf("publish confirm channel closed: %w", amqpErr)
		}
		return errors.New("publish confirm channel closed")
	case <-ctx.Done():
		dropCh()
		return fmt.Errorf("wait publish confirm: %w", ctx.Err())
	case <-c.closing:
		dropCh()
		return ErrClosed
	}
}

// Close 停止重连并关闭连接。可重复调用。
func (c *Conn) Close() error {
	if c == nil {
		return nil
	}
	var err error
	c.closeOnce.Do(func() {
		close(c.closing)
		c.mu.Lock()
		conn := c.conn
		c.conn = nil
		c.pubCh = nil
		c.mu.Unlock()
		if conn != nil && !conn.IsClosed() {
			err = conn.Close()
		}
		c.wg.Wait()
	})
	return err
}
