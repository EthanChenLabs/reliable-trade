// Package chaos 提供面向真实中间件（MySQL / Redis / RabbitMQ）的故障注入代理与复合故障演练测试。
package chaos

import (
	"io"
	"net"
	"sync"
	"time"
)

// Mode 表示故障代理当前的网络行为模式。
type Mode int

const (
	ModeHealthy Mode = iota
	// ModeCut 断开所有现有连接并拒绝新连接（模拟进程崩溃 / TCP RST）。
	ModeCut
	// ModeBlackhole 接受连接但不转发也不关闭（模拟防火墙静默丢包 / 网络分区）。
	ModeBlackhole
	// ModeDelay 在每次转发写操作前注入固定延迟（模拟网络抖动或依赖变慢）。
	ModeDelay
)

// Proxy 是可动态切换故障模式的 TCP 代理，并发安全。
type Proxy struct {
	addr     string
	upstream string
	ln       net.Listener

	mu    sync.Mutex
	mode  Mode
	delay time.Duration
	conns map[net.Conn]struct{}
}

// NewProxy 启动监听本地随机端口并转发至 upstream 的故障代理。
func NewProxy(upstream string) (*Proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &Proxy{
		addr:     ln.Addr().String(),
		upstream: upstream,
		ln:       ln,
		mode:     ModeHealthy,
		conns:    make(map[net.Conn]struct{}),
	}
	go p.serve()
	return p, nil
}

// Addr 返回代理监听地址（host:port）。
func (p *Proxy) Addr() string { return p.addr }

// Close 关闭监听器并断开所有在途连接。
func (p *Proxy) Close() error {
	p.Cut()
	return p.ln.Close()
}

// Cut 切断所有现有连接并拒绝后续新连接。
func (p *Proxy) Cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = ModeCut
	p.delay = 0
	p.closeAllLocked()
}

// Blackhole 切断现有连接并进入静默黑洞模式。
func (p *Proxy) Blackhole() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = ModeBlackhole
	p.delay = 0
	p.closeAllLocked()
}

// Delay 切换为固定延迟注入模式。
func (p *Proxy) Delay(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = ModeDelay
	p.delay = d
}

// Restore 恢复正常转发，并清理遗留的黑洞连接。
func (p *Proxy) Restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	prev := p.mode
	p.mode = ModeHealthy
	p.delay = 0
	if prev == ModeBlackhole {
		p.closeAllLocked()
	}
}

func (p *Proxy) closeAllLocked() {
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *Proxy) serve() {
	for {
		in, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		mode := p.mode
		p.mu.Unlock()
		switch mode {
		case ModeCut:
			_ = in.Close()
			continue
		case ModeBlackhole:
			p.mu.Lock()
			p.conns[in] = struct{}{}
			p.mu.Unlock()
			continue
		}
		out, err := net.DialTimeout("tcp", p.upstream, 3*time.Second)
		if err != nil {
			_ = in.Close()
			continue
		}
		p.mu.Lock()
		if p.mode == ModeCut || p.mode == ModeBlackhole {
			p.mu.Unlock()
			_ = in.Close()
			_ = out.Close()
			continue
		}
		p.conns[in], p.conns[out] = struct{}{}, struct{}{}
		p.mu.Unlock()

		go p.pipe(out, in)
		go p.pipe(in, out)
	}
}

func (p *Proxy) pipe(dst, src net.Conn) {
	defer func() {
		p.mu.Lock()
		delete(p.conns, dst)
		delete(p.conns, src)
		p.mu.Unlock()
		_ = dst.Close()
		_ = src.Close()
	}()
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			p.mu.Lock()
			mode, d := p.mode, p.delay
			p.mu.Unlock()
			if mode == ModeDelay && d > 0 {
				time.Sleep(d)
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				return
			}
			return
		}
	}
}
