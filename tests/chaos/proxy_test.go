package chaos

import (
	"io"
	"net"
	"testing"
	"time"
)

func TestProxyModes(t *testing.T) {
	// 启动简易回声服务端
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	p, err := NewProxy(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	roundTrip := func(timeout time.Duration) (string, time.Duration, error) {
		start := time.Now()
		c, err := net.DialTimeout("tcp", p.Addr(), timeout)
		if err != nil {
			return "", time.Since(start), err
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(timeout))
		if _, err := c.Write([]byte("ping")); err != nil {
			return "", time.Since(start), err
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(c, buf); err != nil {
			return "", time.Since(start), err
		}
		return string(buf), time.Since(start), nil
	}

	// 1. 正常模式
	got, _, err := roundTrip(time.Second)
	if err != nil || got != "ping" {
		t.Fatalf("healthy: got=%q err=%v", got, err)
	}

	// 2. 延迟注入模式
	p.Delay(40 * time.Millisecond)
	got, elapsed, err := roundTrip(time.Second)
	if err != nil || got != "ping" || elapsed < 35*time.Millisecond {
		t.Fatalf("delay: got=%q elapsed=%v err=%v", got, elapsed, err)
	}

	// 3. 切断模式（快速失败，读到 EOF / RST）
	p.Cut()
	if _, _, err := roundTrip(300 * time.Millisecond); err == nil {
		t.Fatal("cut mode should fail round-trip")
	}

	// 4. 黑洞模式（触发读超时）
	p.Blackhole()
	if _, elapsed, err := roundTrip(100 * time.Millisecond); err == nil || elapsed < 80*time.Millisecond {
		t.Fatalf("blackhole: expected timeout >=80ms, got elapsed=%v err=%v", elapsed, err)
	}

	// 5. 恢复正常
	p.Restore()
	got, _, err = roundTrip(time.Second)
	if err != nil || got != "ping" {
		t.Fatalf("restored: got=%q err=%v", got, err)
	}
}
