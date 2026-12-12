package httpserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

// startServer 在随机端口启动 Server，返回地址、停止函数和 Serve 的返回值通道。
func startServer(t *testing.T, h http.Handler, timeout time.Duration) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := New(config.HTTPConfig{ReadHeaderTimeout: time.Second}, h, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln, timeout) }()
	t.Cleanup(cancel)
	return "http://" + ln.Addr().String(), cancel, done
}

func get(url string) (int, error) {
	resp, err := http.Get(url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// 收到停止信号后：在途请求正常完成，新连接被拒绝，Serve 返回 nil。
func TestServeWaitsForInFlightRequests(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		if r.Context().Err() != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	url, stop, done := startServer(t, h, 5*time.Second)

	result := make(chan int, 1)
	go func() {
		code, err := get(url)
		if err != nil {
			t.Error(err)
		}
		result <- code
	}()
	<-entered
	stop()
	// 等监听关闭后再验证新请求被拒绝。
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := get(url); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("listener still accepting new requests after shutdown started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	if code := <-result; code != http.StatusNoContent {
		t.Fatalf("in-flight request status = %d, want 204", code)
	}
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v, want nil", err)
	}
}

// 超过关闭时限仍未完成的请求：其 context 被取消（事务据此回滚），Serve 返回超时错误。
func TestServeCancelsRequestsAfterTimeout(t *testing.T) {
	entered, canceled := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(canceled)
	})
	url, stop, done := startServer(t, h, 100*time.Millisecond)
	go func() { _, _ = get(url) }()
	<-entered
	stop()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("request context not canceled after shutdown timeout")
	}
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Serve returned %v, want deadline exceeded", err)
	}
}
