package mq

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

// 需要真实 RabbitMQ：设置 RT_TEST_RABBITMQ_URL（如 amqp://rt:rt@127.0.0.1:5672/），未设置时跳过。
//
// 测试在客户端与 broker 之间放一个 TCP 代理：切断代理即模拟 broker 重启 / 网络中断
// （现有连接全部断开，新连接被拒），恢复代理即模拟 broker 重新可用。
func testURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("RT_TEST_RABBITMQ_URL")
	if u == "" {
		t.Skip("RT_TEST_RABBITMQ_URL not set")
	}
	return u
}

func TestReconnectAfterBrokerOutage(t *testing.T) {
	brokerURL := testURL(t)
	p := newFaultProxy(t, brokerURL)
	c, err := Dial(config.RabbitMQConfig{URL: p.url, ReconnectMin: 50 * time.Millisecond, ReconnectMax: 300 * time.Millisecond},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := c.Ping(ctx); err != nil {
		t.Fatalf("initial ping: %v", err)
	}

	// 消费者：每次（重新）建立 channel 都声明同一个队列并消费。
	queue := "rt-test-reconnect-" + time.Now().Format("150405.000000000")
	got := make(chan string, 16)
	var setups sync.WaitGroup
	setups.Add(2) // 首次 + 重连后一次
	var setupCount int
	var mu sync.Mutex
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		c.Consume(ctx, "test", func(ctx context.Context, ch *amqp.Channel) error {
			if _, err := ch.QueueDeclare(queue, false, true, false, false, nil); err != nil {
				return err
			}
			deliveries, err := ch.ConsumeWithContext(ctx, queue, "", true, false, false, false, nil)
			if err != nil {
				return err
			}
			mu.Lock()
			setupCount++
			if setupCount <= 2 {
				setups.Done()
			}
			mu.Unlock()
			for d := range deliveries {
				got <- string(d.Body)
			}
			return nil
		})
	}()

	publishUntilReceived(t, c, queue, "before", got)

	// 模拟 broker 宕机
	p.cut()
	waitFor(t, 5*time.Second, "ping fails while broker is down", func() bool { return c.Ping(ctx) != nil })
	if c.Connected() {
		t.Fatal("Connected should report false while broker is down")
	}
	if err := c.Publish(ctx, "", queue, amqp.Publishing{Body: []byte("x")}); err == nil {
		t.Fatal("publish should fail while disconnected")
	}
	time.Sleep(500 * time.Millisecond) // 让重连至少失败几次

	// broker 恢复：无需重启进程，Ping、消费者、发布都应恢复
	p.restore()
	waitFor(t, 10*time.Second, "ping recovers after broker is back", func() bool { return c.Ping(ctx) == nil })
	if !c.Connected() || c.Reconnects() < 1 {
		t.Fatalf("after reconnect: connected=%v reconnects=%d", c.Connected(), c.Reconnects())
	}
	waitGroupTimeout(t, &setups, 10*time.Second, "consumer re-subscribed")
	publishUntilReceived(t, c, queue, "after", got)

	// Close 后 Consume 退出、Ping 报错、不再重连
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-consumerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not stop after Close")
	}
	if err := c.Ping(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("ping after close: %v", err)
	}
}

func TestChannelWaitsForReconnect(t *testing.T) {
	brokerURL := testURL(t)
	p := newFaultProxy(t, brokerURL)
	c, err := Dial(config.RabbitMQConfig{URL: p.url, ReconnectMin: 50 * time.Millisecond, ReconnectMax: 200 * time.Millisecond},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	p.cut()
	waitFor(t, 5*time.Second, "ping fails", func() bool { return c.Ping(context.Background()) != nil })

	short, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Channel(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Channel while down: want deadline exceeded, got %v", err)
	}

	go func() { time.Sleep(300 * time.Millisecond); p.restore() }()
	ctx, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	ch, err := c.Channel(ctx)
	if err != nil {
		t.Fatalf("Channel after restore: %v", err)
	}
	_ = ch.Close()
}

func TestPublishConfirmAfterBrokerOutage(t *testing.T) {
	brokerURL := testURL(t)
	p := newFaultProxy(t, brokerURL)
	c, err := Dial(config.RabbitMQConfig{URL: p.url, ReconnectMin: 50 * time.Millisecond, ReconnectMax: 200 * time.Millisecond},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx := context.Background()
	queue := "rt-test-confirm-" + time.Now().Format("150405.000000000")
	ch, err := c.Channel(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ch.QueueDeclare(queue, false, true, false, false, nil); err != nil {
		t.Fatal(err)
	}
	_ = ch.Close()

	if err := c.PublishConfirm(ctx, "", queue, amqp.Publishing{Body: []byte("confirmed-1")}); err != nil {
		t.Fatalf("PublishConfirm initial: %v", err)
	}

	p.cut()
	waitFor(t, 5*time.Second, "ping fails while cut", func() bool { return c.Ping(ctx) != nil })
	if err := c.PublishConfirm(ctx, "", queue, amqp.Publishing{Body: []byte("should-fail")}); err == nil {
		t.Fatal("PublishConfirm should fail while broker is down")
	}

	p.restore()
	waitFor(t, 10*time.Second, "ping recovers", func() bool { return c.Ping(ctx) == nil })
	if err := c.PublishConfirm(ctx, "", queue, amqp.Publishing{Body: []byte("confirmed-2")}); err != nil {
		t.Fatalf("PublishConfirm after restore: %v", err)
	}
}

func publishUntilReceived(t *testing.T, c *Conn, queue, body string, got <-chan string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_ = c.Publish(context.Background(), "", queue, amqp.Publishing{Body: []byte(body)})
		select {
		case b := <-got:
			if b == body {
				return
			}
		case <-time.After(200 * time.Millisecond):
		}
	}
	t.Fatalf("message %q not received", body)
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}

func waitGroupTimeout(t *testing.T, wg *sync.WaitGroup, d time.Duration, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("timed out waiting: %s", what)
	}
}

// faultProxy 是可切断的 TCP 代理。
type faultProxy struct {
	url      string
	upstream string
	ln       net.Listener

	mu      sync.Mutex
	blocked bool
	conns   map[net.Conn]struct{}
}

func newFaultProxy(t *testing.T, brokerURL string) *faultProxy {
	t.Helper()
	u, err := url.Parse(brokerURL)
	if err != nil {
		t.Fatal(err)
	}
	upstream := u.Host
	if u.Port() == "" {
		upstream = net.JoinHostPort(u.Hostname(), "5672")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u.Host = ln.Addr().String()
	p := &faultProxy{url: u.String(), upstream: upstream, ln: ln, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() { _ = ln.Close(); p.cut() })
	return p
}

func (p *faultProxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		blocked := p.blocked
		p.mu.Unlock()
		if blocked {
			_ = in.Close()
			continue
		}
		out, err := net.DialTimeout("tcp", p.upstream, 5*time.Second)
		if err != nil {
			_ = in.Close()
			continue
		}
		p.mu.Lock()
		p.conns[in], p.conns[out] = struct{}{}, struct{}{}
		p.mu.Unlock()
		pipe := func(dst, src net.Conn) {
			_, _ = io.Copy(dst, src)
			_ = dst.Close()
			_ = src.Close()
		}
		go pipe(out, in)
		go pipe(in, out)
	}
}

// cut 断开所有现有连接并拒绝新连接。
func (p *faultProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = true
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *faultProxy) restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.blocked = false
}
