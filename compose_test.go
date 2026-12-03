package vforward

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ============================================================================
// compose_test.go —— 可导出方法相互组合调用 + 并发测试
//
// 设计约定：
//  1. 只通过 New / Start / StartContext / Close / ConnNum 组合场景，不复制内部实现；
//  2. 断言“对外可见语义”：数据完整、连接数回落、取消后可重启、Close 幂等；
//  3. 表驱动 + 内联子测试，重复的“拨号/等待/回显”抽成公共脚手架（合并重复用例）；
//  4. TestHalfCloseThroughL2D 是“探查型”用例，用来逼出半关被截断的潜在 bug。
// ============================================================================

// swapLifecycle 把三种交换器统一成一个可表驱动的生命周期接口。
type swapLifecycle interface {
	Start() error
	StartContext(context.Context) error
	Close() error
	ConnNum() int
}

var (
	_ swapLifecycle = (*L2DSwap)(nil)
	_ swapLifecycle = (*L2LSwap)(nil)
	_ swapLifecycle = (*D2DSwap)(nil)
)

// ---------------- 公共脚手架 ----------------

func tcpAny(p int) *net.TCPAddr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p} }
func udpAny(p int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p} }

// l2dListenAddr 返回 L2DSwap 真实监听的地址（Local 用 0 端口时用它取实际端口）。
func l2dListenAddr(t testing.TB, s *L2DSwap) net.Addr {
	t.Helper()
	switch lc := s.lc.(type) {
	case net.Listener:
		return lc.Addr()
	case net.PacketConn:
		return lc.LocalAddr()
	}
	t.Fatal("L2DSwap.lc 类型未知")
	return nil
}

func dialRetry(addr string, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			return c, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func mustDial(t testing.TB, addr string) net.Conn {
	t.Helper()
	c, err := dialRetry(addr, 15*time.Second)
	if err != nil {
		t.Fatalf("拨号 %s 失败: %v", addr, err)
	}
	return c
}

func waitConnNum(t testing.TB, name string, get func() int, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		got := get()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s ConnNum=%d, want %d（等待 %v 超时）", name, got, want, timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitConnAtLeast(t testing.TB, name string, get func() int, min int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if got := get(); got >= min {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s ConnNum=%d 未达到 %d（等待 %v 超时）", name, get(), min, timeout)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// mkPayload 生成确定性伪随机负载，便于跨组件比对。
func mkPayload(n int, seed int64) []byte {
	b := make([]byte, n)
	x := uint64(seed)*6364136223846793005 + 1442695040888963407
	for i := range b {
		x = x*6364136223846793005 + 1442695040888963407
		b[i] = byte(x >> 56)
	}
	return b
}

// echoOnce 全双工回环：边写边读，避免大包把中间链路写满造成假死。
func echoOnce(c net.Conn, payload []byte, timeout time.Duration) error {
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("设置超时: %w", err)
	}
	werr := make(chan error, 1)
	go func() {
		_, err := c.Write(payload)
		werr <- err
	}()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		return fmt.Errorf("读取回显失败(len=%d): %w", len(payload), err)
	}
	if err := <-werr; err != nil {
		return fmt.Errorf("写入失败: %w", err)
	}
	if !bytes.Equal(got, payload) {
		return fmt.Errorf("回显数据不一致: want len=%d seed=%d, got len=%d", len(payload), len(payload), len(got))
	}
	return nil
}

func duplexEcho(t testing.TB, c net.Conn, payload []byte, timeout time.Duration) {
	t.Helper()
	if err := echoOnce(c, payload, timeout); err != nil {
		t.Fatalf("回环失败(len=%d): %v", len(payload), err)
	}
}

func startEchoTCP(t testing.TB) *net.TCPAddr {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				io.Copy(c, c)
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr)
}

func startUDPEchoAddr(t testing.TB) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("udp echo listen: %v", err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			pc.WriteTo(buf[:n], addr)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// startSpeakerTCP：每个被拨通的连接先主动写 greeting，再读回同样长度的应答并上报。
func startSpeakerTCP(t testing.TB, greeting string) (*net.TCPAddr, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("speaker listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan string, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if _, err := c.Write([]byte(greeting)); err != nil {
					return
				}
				c.SetReadDeadline(time.Now().Add(20 * time.Second))
				buf := make([]byte, len(greeting))
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				select {
				case got <- string(buf):
				default:
				}
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr), got
}

// echoLoop 原样回写读到的字节，直到出错或收到停止信号。
func echoLoop(c net.Conn, stop <-chan struct{}) {
	buf := make([]byte, 4096)
	for {
		select {
		case <-stop:
			return
		default:
		}
		c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, err := c.Read(buf)
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil && !isTimeout(err) {
			return
		}
	}
}

// ============================================================================
// 组合测试 1：L2D → L2D → 回显后端（两跳串联）
// ============================================================================
func TestComposeL2DTwoHops(t *testing.T) {
	backend := startEchoTCP(t)

	sizes := []struct {
		name string
		size int
	}{
		{"1B", 1},
		{"64KiB", 64 << 10},
		{"1MiB", 1 << 20},
	}

	for _, sc := range sizes {
		t.Run(sc.name, func(t *testing.T) {
			hop2, err := L2D{
				BufSize: 32 << 10, MaxConn: 16, IdleConn: 1,
				DialTimeout: 3 * time.Second, TryTime: 20 * time.Millisecond,
			}.New(&Option{Local: tcpAny(0)}, &Option{Remote: backend})
			if err != nil {
				t.Fatalf("hop2 L2D.New: %v", err)
			}
			t.Cleanup(func() { hop2.Close() })
			go hop2.Start()

			hop1, err := L2D{
				BufSize: 32 << 10, MaxConn: 16, IdleConn: 1,
				DialTimeout: 3 * time.Second, TryTime: 20 * time.Millisecond,
			}.New(&Option{Local: tcpAny(0)}, &Option{Remote: l2dListenAddr(t, hop2)})
			if err != nil {
				t.Fatalf("hop1 L2D.New: %v", err)
			}
			t.Cleanup(func() { hop1.Close() })
			go hop1.Start()

			c := mustDial(t, l2dListenAddr(t, hop1).String())
			defer c.Close()

			duplexEcho(t, c, mkPayload(sc.size, int64(sc.size)), 30*time.Second)

			c.Close()
			waitConnNum(t, "hop1", hop1.ConnNum, 0, 15*time.Second)
		})
	}
}

// ============================================================================
// 组合测试 2：D2D ↔ L2D ↔ 回显后端
// A 侧服务端主动喊话 → D2D 拼接 → L2D 转发 → 回显 → 原路返回 A 侧
// ============================================================================
func TestComposeD2DWithL2D(t *testing.T) {
	const greeting = "HELLO-FROM-A"
	speakerAddr, got := startSpeakerTCP(t, greeting)
	echoAddr := startEchoTCP(t)

	ld, err := L2D{
		BufSize: 8 << 10, MaxConn: 8,
		DialTimeout: 3 * time.Second, TryTime: 20 * time.Millisecond,
	}.New(&Option{Local: tcpAny(0)}, &Option{Remote: echoAddr})
	if err != nil {
		t.Fatalf("L2D.New: %v", err)
	}
	t.Cleanup(func() { ld.Close() })
	go ld.Start()

	d2d, err := D2D{
		BufSize: 8 << 10, MaxConn: 4, IdleConn: 1,
		TryTime: 20 * time.Millisecond,
	}.New(&Option{Remote: speakerAddr}, &Option{Remote: l2dListenAddr(t, ld)})
	if err != nil {
		t.Fatalf("D2D.New: %v", err)
	}
	t.Cleanup(func() { d2d.Close() })
	go d2d.Start()

	deadline := time.After(25 * time.Second)
	for {
		select {
		case v := <-got:
			if v != greeting {
				t.Fatalf("A 侧收到 %q, want %q", v, greeting)
			}
			if d2d.ConnNum() < 1 && ld.ConnNum() < 1 {
				t.Logf("注意：数据已回环，但 ConnNum 未见配对（d2d=%d l2d=%d）", d2d.ConnNum(), ld.ConnNum())
			}
			return
		case <-deadline:
			t.Fatalf("超时：A 侧未收到经 L2D 回环的 %q（d2d ConnNum=%d, l2d ConnNum=%d）",
				greeting, d2d.ConnNum(), ld.ConnNum())
		}
	}
}

// ============================================================================
// 组合测试 3：L2L 并发配对回环（检测串线 / 丢连接）
// ============================================================================
func TestComposeL2LConcurrentPairingEcho(t *testing.T) {
	s, err := L2L{BufSize: 8 << 10, MaxConn: 128}.New(&Option{Local: tcpAny(1001)}, &Option{Local: tcpAny(0)})
	if err != nil {
		t.Fatalf("L2L.New: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	go s.Start()

	aStr, bStr := s.al.Addr().String(), s.bl.Addr().String()

	const n = 24

	// 先把 B 侧“回显端”铺满，避免客户端先到造成无人配对
	stop := make(chan struct{})
	var echoWG sync.WaitGroup
	echoes := make([]net.Conn, 0, n)
	for range n {
		c, err := dialRetry(bStr, 15*time.Second)
		if err != nil {
			t.Fatalf("B 侧拨号失败: %v", err)
		}
		echoes = append(echoes, c)
	}
	t.Cleanup(func() {
		for _, c := range echoes {
			c.Close()
		}
	})
	for _, c := range echoes {
		echoWG.Go(func() { echoLoop(c, stop) })
	}

	var clientWG sync.WaitGroup
	for i := 0; i < n; i++ {
		clientWG.Go(func() {
			c, err := dialRetry(aStr, 15*time.Second)
			if err != nil {
				t.Errorf("A 侧拨号失败: %v", err)
				return
			}
			defer c.Close()

			token := fmt.Sprintf("token-%03d", i)
			c.SetDeadline(time.Now().Add(20 * time.Second))
			if _, err := c.Write([]byte(token)); err != nil {
				t.Errorf("客户端 %d 写入失败: %v", i, err)
				return
			}
			buf := make([]byte, len(token))
			if _, err := io.ReadFull(c, buf); err != nil {
				t.Errorf("客户端 %d 读取回显失败: %v", i, err)
				return
			}
			if string(buf) != token {
				t.Errorf("客户端 %d 串线: got %q, want %q", i, buf, token)
			}
		})
	}
	clientWG.Wait()

	// 收尾：断开 B 侧，等回显协程退出，再确认连接数归零
	close(stop)
	for _, c := range echoes {
		c.Close()
	}
	echoWG.Wait()
	waitConnNum(t, "L2LSwap", s.ConnNum, 0, 15*time.Second)
}

// ============================================================================
// 并发测试 1：L2D 多客户端并发回环 + ConnNum 上界监视
// ============================================================================
func TestL2DConcurrentEcho(t *testing.T) {
	backend := startEchoTCP(t)

	const maxConn = 64
	const clients = 32

	s, err := L2D{
		BufSize: 16 << 10, MaxConn: maxConn,
		DialTimeout: 3 * time.Second, TryTime: 20 * time.Millisecond,
	}.New(&Option{Local: tcpAny(0)}, &Option{Remote: backend})
	if err != nil {
		t.Fatalf("L2D.New: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	go s.Start()

	front := l2dListenAddr(t, s).String()

	stopMonitor := make(chan struct{})
	var overflow atomic.Bool
	var monitorWG sync.WaitGroup
	monitorWG.Go(func() {
		for {
			select {
			case <-stopMonitor:
				return
			default:
			}
			if n := s.ConnNum(); n > maxConn {
				overflow.Store(true)
			}
			time.Sleep(time.Millisecond)
		}
	})

	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Go(func() {
			c, err := dialRetry(front, 15*time.Second)
			if err != nil {
				t.Errorf("客户端 %d 拨号失败: %v", i, err)
				return
			}
			defer c.Close()
			payload := mkPayload(2<<10+i*37, int64(i))
			if err := echoOnce(c, payload, 20*time.Second); err != nil {
				t.Errorf("客户端 %d 回环失败: %v", i, err)
			}
		})
	}
	wg.Wait()

	close(stopMonitor)
	monitorWG.Wait()

	if overflow.Load() {
		t.Errorf("准入控制失效：ConnNum 曾超过 MaxConn=%d", maxConn)
	}
	waitConnNum(t, "L2DSwap", s.ConnNum, 0, 15*time.Second)
}

// ============================================================================
// 并发测试 2：L2D UDP 多会话并发，检测串话与计数泄漏
// ============================================================================
func TestL2DUDPConcurrentNoCrosstalk(t *testing.T) {
	echoAddr := startUDPEchoAddr(t)

	s, err := L2D{
		BufSize: 2048, MaxConn: 64,
		IdleTimeout: 500 * time.Millisecond, TryTime: 20 * time.Millisecond,
	}.New(&Option{Local: udpAny(0)}, &Option{Remote: echoAddr})
	if err != nil {
		t.Fatalf("L2D.New(udp): %v", err)
	}
	t.Cleanup(func() { s.Close() })
	go s.Start()

	front := l2dListenAddr(t, s).String()

	const clients = 24
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Go(func() {
			c, err := net.Dial("udp", front)
			if err != nil {
				t.Errorf("UDP 客户端 %d 拨号失败: %v", i, err)
				return
			}
			defer c.Close()

			token := []byte(fmt.Sprintf("udp-token-%03d", i))
			c.SetDeadline(time.Now().Add(15 * time.Second))
			if _, err := c.Write(token); err != nil {
				t.Errorf("UDP 客户端 %d 写入失败: %v", i, err)
				return
			}
			buf := make([]byte, 256)
			n, err := c.Read(buf)
			if err != nil {
				t.Errorf("UDP 客户端 %d 读超时: %v", i, err)
				return
			}
			if !bytes.Equal(buf[:n], token) {
				t.Errorf("UDP 串话: got %q, want %q", buf[:n], token)
			}
		})
	}
	wg.Wait()

	waitConnNum(t, "L2DSwap(UDP)", s.ConnNum, 0, 20*time.Second)
}

// ============================================================================
// 并发测试 3：三种交换器并发 Start/Close 生命周期（表驱动，合并重复用例）
// ============================================================================
func TestConcurrentStartCloseLifecycle(t *testing.T) {
	backend1 := startEchoTCP(t)
	backend2 := startEchoTCP(t)

	cases := []struct {
		name  string
		build func(t *testing.T) swapLifecycle
	}{
		{
			name: "L2DSwap",
			build: func(t *testing.T) swapLifecycle {
				s, err := L2D{
					BufSize: 8 << 10, MaxConn: 8,
					DialTimeout: 3 * time.Second, TryTime: 20 * time.Millisecond,
				}.New(&Option{Local: tcpAny(0)}, &Option{Remote: backend1})
				if err != nil {
					t.Fatalf("L2D.New: %v", err)
				}
				return s
			},
		},
		{
			name: "L2LSwap",
			build: func(t *testing.T) swapLifecycle {
				s, err := L2L{BufSize: 8 << 10, MaxConn: 128}.
					New(&Option{Local: tcpAny(1001)}, &Option{Local: tcpAny(0)})
				if err != nil {
					t.Fatalf("L2L.New: %v", err)
				}
				return s
			},
		},
		{
			name: "D2DSwap",
			build: func(t *testing.T) swapLifecycle {
				s, err := D2D{
					BufSize: 8 << 10, MaxConn: 4, IdleConn: 1,
					TryTime: 20 * time.Millisecond,
				}.New(&Option{Remote: backend1}, &Option{Remote: backend2})
				if err != nil {
					t.Fatalf("D2D.New: %v", err)
				}
				return s
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.build(t)

			const workers = 16
			var nilStarts, errStarts atomic.Int64
			var wg sync.WaitGroup
			for range workers {
				wg.Go(func() {
					if err := s.Start(); err != nil {
						errStarts.Add(1)
					} else {
						nilStarts.Add(1)
					}
				})
			}

			// 让唯一的赢家真正跑起来，再并发关闭
			time.Sleep(150 * time.Millisecond)
			for range 5 {
				if err := s.Close(); err != nil {
					t.Errorf("%s Close 应幂等返回 nil，实际: %v", tc.name, err)
				}
			}
			wg.Wait()

			if n := nilStarts.Load(); n > 1 {
				t.Errorf("同一时刻只允许一个 Start 成功，实际成功 %d 次", n)
			}
			if n := errStarts.Load(); n != workers-1 {
				t.Logf("并发 Start 中 %d 个返回错误（预期 %d）", n, workers-1)
			}

			waitConnNum(t, tc.name, s.ConnNum, 0, 15*time.Second)

			if err := s.Start(); err == nil {
				t.Errorf("%s：Close 之后再 Start 必须失败，实际返回 nil", tc.name)
			}
			if err := s.Close(); err != nil {
				t.Errorf("%s：二次 Close 仍应返回 nil，实际: %v", tc.name, err)
			}
		})
	}
}

// ============================================================================
// 生命周期测试：StartContext 取消返回后可原样重启，监听端口不变
// ============================================================================
func TestRestartAfterContextCancel(t *testing.T) {
	backend := startEchoTCP(t)

	cases := []struct {
		name  string
		build func(t *testing.T) (swapLifecycle, func(t *testing.T))
	}{
		{
			name: "L2DSwap",
			build: func(t *testing.T) (swapLifecycle, func(t *testing.T)) {
				s, err := L2D{
					BufSize: 8 << 10, MaxConn: 8,
					DialTimeout: 3 * time.Second, TryTime: 20 * time.Millisecond,
				}.New(&Option{Local: tcpAny(0)}, &Option{Remote: backend})
				if err != nil {
					t.Fatalf("L2D.New: %v", err)
				}
				front := l2dListenAddr(t, s).String()
				return s, func(t *testing.T) {
					c := mustDial(t, front)
					defer c.Close()
					duplexEcho(t, c, []byte("restart-l2d"), 15*time.Second)
				}
			},
		},
		{
			name: "L2LSwap",
			build: func(t *testing.T) (swapLifecycle, func(t *testing.T)) {
				s, err := L2L{BufSize: 8 << 10, MaxConn: 128}.
					New(&Option{Local: tcpAny(1001)}, &Option{Local: tcpAny(0)})
				if err != nil {
					t.Fatalf("L2L.New: %v", err)
				}
				aStr, bStr := s.al.Addr().String(), s.bl.Addr().String()
				return s, func(t *testing.T) {
					ca := mustDial(t, aStr)
					defer ca.Close()
					cb := mustDial(t, bStr)
					defer cb.Close()

					ca.SetDeadline(time.Now().Add(15 * time.Second))
					cb.SetDeadline(time.Now().Add(15 * time.Second))
					if _, err := ca.Write([]byte("restart-l2l")); err != nil {
						t.Fatalf("A 侧写入失败: %v", err)
					}
					buf := make([]byte, 16)
					n, err := cb.Read(buf)
					if err != nil {
						t.Fatalf("B 侧读取失败: %v", err)
					}
					if got := string(buf[:n]); got != "restart-l2l" {
						t.Fatalf("B 侧收到 %q, want %q", got, "restart-l2l")
					}
				}
			},
		},
		{
			name: "D2DSwap",
			build: func(t *testing.T) (swapLifecycle, func(t *testing.T)) {
				s, err := D2D{
					BufSize: 8 << 10, MaxConn: 4, IdleConn: 1,
					TryTime: 20 * time.Millisecond,
				}.New(&Option{Remote: backend}, &Option{Remote: backend})
				if err != nil {
					t.Fatalf("D2D.New: %v", err)
				}
				return s, func(t *testing.T) {
					waitConnAtLeast(t, "D2DSwap", s.ConnNum, 1, 20*time.Second)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, smoke := tc.build(t)
			t.Cleanup(func() { s.Close() })

			for round := 1; round <= 2; round++ {
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- s.StartContext(ctx) }()

				time.Sleep(200 * time.Millisecond)
				smoke(t)

				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("%s 第 %d 轮：ctx 取消后 StartContext 应返回 nil，实际 %v", tc.name, round, err)
					}
				case <-time.After(20 * time.Second):
					t.Fatalf("%s 第 %d 轮：ctx 取消后 StartContext 未返回（死等）", tc.name, round)
				}
			}
		})
	}
}

// ============================================================================
// 表驱动单元测试：New 的参数校验矩阵（错误分支不泄露监听）
// ============================================================================
func TestNewValidationMatrix(t *testing.T) {
	cases := []struct {
		name    string
		build   func() (swapLifecycle, error)
		wantErr string // 空串表示期望成功
	}{
		{
			name:    "L2D/a 为 nil",
			build:   func() (swapLifecycle, error) { return L2D{}.New(nil, &Option{Remote: tcpAny(0)}) },
			wantErr: "选项或地址不能为零",
		},
		{
			name:    "L2D/Local 为 nil",
			build:   func() (swapLifecycle, error) { return L2D{}.New(&Option{}, &Option{Remote: tcpAny(0)}) },
			wantErr: "选项或地址不能为零",
		},
		{
			name:    "L2D/Remote 为 nil",
			build:   func() (swapLifecycle, error) { return L2D{}.New(&Option{Local: tcpAny(0)}, &Option{}) },
			wantErr: "选项或地址不能为零",
		},
		{
			name: "L2D/MaxConn 为负",
			build: func() (swapLifecycle, error) {
				return L2D{MaxConn: -1}.New(&Option{Local: tcpAny(0)}, &Option{Remote: tcpAny(0)})
			},
			wantErr: "MaxConn 不能为负数",
		},
		{
			name: "L2D/IdleConn 为负",
			build: func() (swapLifecycle, error) {
				return L2D{IdleConn: -1}.New(&Option{Local: tcpAny(0)}, &Option{Remote: tcpAny(0)})
			},
			wantErr: "IdleConn 不能为负数",
		},
		{
			name: "L2D/IdleTimeout 为负",
			build: func() (swapLifecycle, error) {
				return L2D{IdleTimeout: -time.Second}.New(&Option{Local: tcpAny(0)}, &Option{Remote: tcpAny(0)})
			},
			wantErr: "超时时间不能为负数",
		},
		{
			name:  "L2D/默认值可用",
			build: func() (swapLifecycle, error) { return L2D{}.New(&Option{Local: tcpAny(0)}, &Option{Remote: tcpAny(0)}) },
		},
		{
			name:    "L2L/a 为 nil",
			build:   func() (swapLifecycle, error) { return L2L{}.New(nil, &Option{Local: tcpAny(0)}) },
			wantErr: "选项或本地地址不能为零",
		},
		{
			name: "L2L/两侧同址",
			build: func() (swapLifecycle, error) {
				return L2L{}.New(&Option{Local: tcpAny(0)}, &Option{Local: tcpAny(0)})
			},
			wantErr: "不能是同一地址",
		},
		{
			name: "D2D/MaxConn 为 0",
			build: func() (swapLifecycle, error) {
				return D2D{}.New(&Option{Remote: tcpAny(0)}, &Option{Remote: tcpAny(0)})
			},
			wantErr: "MaxConn 必须大于 0",
		},
		{
			name:    "D2D/B.Remote 为 nil",
			build:   func() (swapLifecycle, error) { return D2D{MaxConn: 1}.New(&Option{Remote: tcpAny(0)}, &Option{}) },
			wantErr: "选项或远程地址不能为零",
		},
		{
			name: "D2D/默认值可用",
			build: func() (swapLifecycle, error) {
				return D2D{MaxConn: 1}.New(&Option{Remote: tcpAny(0)}, &Option{Remote: tcpAny(0)})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := tc.build()

			if tc.wantErr != "" {
				if err == nil {
					if s != nil {
						s.Close()
					}
					t.Fatalf("期望错误包含 %q，实际构造成功", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("错误信息 %q 不包含 %q", err.Error(), tc.wantErr)
				}
				return
			}

			if err != nil {
				t.Fatalf("期望成功，实际错误: %v", err)
			}
			if s == nil {
				t.Fatal("构造成功却返回 nil 交换器")
			}
			t.Cleanup(func() { s.Close() })
			if s.ConnNum() != 0 {
				t.Fatalf("新建交换器 ConnNum=%d, want 0", s.ConnNum())
			}
		})
	}
}

// ============================================================================
// 探查型测试：半关（CloseWrite）必须把反向数据完整带回来
//
// 若失败，说明 closeWriteHalf 在“连接池包装连接”上没有 CloseWrite，
// 退化成 Close()，把反向数据流一起关掉 —— 即半关被截断。
// ============================================================================
func TestHalfCloseThroughL2D(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("backend listen: %v", err)
	}
	t.Cleanup(func() { backend.Close() })
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				c.SetDeadline(time.Now().Add(20 * time.Second))
				req, err := io.ReadAll(c) // 读到客户端半关产生的 EOF
				if err != nil || string(req) != "REQUEST" {
					return
				}
				c.Write([]byte("RESPONSE"))
			}(c)
		}
	}()

	s, err := L2D{
		BufSize: 4096, MaxConn: 8,
		DialTimeout: 3 * time.Second, TryTime: 20 * time.Millisecond,
	}.New(&Option{Local: tcpAny(0)}, &Option{Remote: backend.Addr().(*net.TCPAddr)})
	if err != nil {
		t.Fatalf("L2D.New: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	go s.Start()

	c := mustDial(t, l2dListenAddr(t, s).String())
	defer c.Close()

	if _, err := c.Write([]byte("REQUEST")); err != nil {
		t.Fatalf("写入请求失败: %v", err)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	c.SetReadDeadline(time.Now().Add(20 * time.Second))
	data, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("半关后读取应答失败（应答被截断？）: %v", err)
	}
	if string(data) != "RESPONSE" {
		t.Fatalf("半关后应答被截断: got %q, want %q；"+
			"复查 closeWriteHalf：包装连接若不实现 CloseWrite，会退化为 Close 直接掐断反向流",
			data, "RESPONSE")
	}
}
