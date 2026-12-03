package vforward

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	publicAPIWaitShort = 5 * time.Second
	publicAPIWaitLong  = 20 * time.Second
	publicAPIPoll      = 10 * time.Millisecond
)

type publicAPILifecycle interface {
	Start() error
	StartContext(context.Context) error
	Close() error
	ConnNum() int
}

type publicAPILifecycleCase struct {
	name    string
	restart bool
	build   func(t testing.TB) (publicAPILifecycle, func(testing.TB))
}

func publicAPIIsNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

func publicAPILoopbackTCP(port int) *net.TCPAddr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
}

func publicAPIFreeTCPAddr(t testing.TB) *net.TCPAddr {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve tcp addr: %v", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("unexpected tcp addr type: %T", ln.Addr())
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("close tcp probe: %v", err)
	}
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port}
}

func publicAPIFreeUDPAddr(t testing.TB) *net.UDPAddr {
	t.Helper()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve udp addr: %v", err)
	}
	addr, ok := pc.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = pc.Close()
		t.Fatalf("unexpected udp addr type: %T", pc.LocalAddr())
	}
	if err := pc.Close(); err != nil {
		t.Fatalf("close udp probe: %v", err)
	}
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port}
}

func publicAPIStartTCPEcho(t testing.TB) *net.TCPAddr {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp echo listen: %v", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		t.Fatalf("unexpected tcp listener addr: %T", ln.Addr())
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()

	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port}
}

func publicAPIStartUDPEcho(t testing.TB) *net.UDPAddr {
	t.Helper()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("udp echo listen: %v", err)
	}
	addr, ok := pc.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = pc.Close()
		t.Fatalf("unexpected udp listener addr: %T", pc.LocalAddr())
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 4096)
		for {
			n, remote, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if _, err := pc.WriteTo(buf[:n], remote); err != nil {
				return
			}
		}
	}()

	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port}
}

func publicAPIDialTCPE(addr string, timeout time.Duration) (net.Conn, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error

	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			return c, nil
		}

		lastErr = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("dial %s: %w", addr, lastErr)
		}
		time.Sleep(publicAPIPoll)
	}
}

func publicAPIDialTCP(t testing.TB, addr string) net.Conn {
	t.Helper()

	c, err := publicAPIDialTCPE(addr, publicAPIWaitShort)
	if err != nil {
		t.Fatalf("dial tcp %s: %v", addr, err)
	}
	return c
}

func publicAPIEchoOnce(c net.Conn, payload []byte, timeout time.Duration) error {
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("set deadline: %w", err)
	}

	writeErr := make(chan error, 1)
	go func() {
		_, err := c.Write(payload)
		writeErr <- err
	}()

	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		return fmt.Errorf("read echo len=%d: %w", len(payload), err)
	}
	if err := <-writeErr; err != nil {
		return fmt.Errorf("write echo len=%d: %w", len(payload), err)
	}
	if !bytes.Equal(got, payload) {
		return fmt.Errorf("echo mismatch: want len=%d got len=%d", len(payload), len(got))
	}
	return nil
}

func publicAPIMustEcho(t testing.TB, c net.Conn, payload []byte, timeout time.Duration) {
	t.Helper()

	if err := publicAPIEchoOnce(c, payload, timeout); err != nil {
		t.Fatalf("echo failed len=%d: %v", len(payload), err)
	}
}

func publicAPIRoundTrip(t testing.TB, from, to net.Conn, payload []byte, timeout time.Duration) {
	t.Helper()

	if err := from.SetDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("set from deadline: %v", err)
	}
	if err := to.SetDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("set to deadline: %v", err)
	}

	writeErr := make(chan error, 1)
	go func() {
		_, err := from.Write(payload)
		writeErr <- err
	}()

	got := make([]byte, len(payload))
	if _, err := io.ReadFull(to, got); err != nil {
		t.Fatalf("read forwarded payload len=%d: %v", len(payload), err)
	}
	if err := <-writeErr; err != nil {
		t.Fatalf("write forwarded payload len=%d: %v", len(payload), err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("forwarded payload mismatch len=%d", len(payload))
	}
}

func publicAPIReadAll(c net.Conn, timeout time.Duration) ([]byte, error) {
	if err := c.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	return io.ReadAll(c)
}

func publicAPIMakePayload(n int, seed int64) []byte {
	b := make([]byte, n)
	x := uint64(seed)*6364136223846793005 + 1442695040888963407
	for i := range b {
		x = x*6364136223846793005 + 1442695040888963407
		b[i] = byte(x >> 56)
	}
	return b
}

func publicAPIWaitFor(t testing.TB, timeout time.Duration, description string, cond func() bool) {
	t.Helper()

	if cond() {
		return
	}

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(publicAPIPoll)
		if cond() {
			return
		}
	}
	t.Fatalf("%s: condition not met within %v", description, timeout)
}

func publicAPIWaitConnExact(t testing.TB, name string, get func() int, want int, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		got := get()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s ConnNum=%d, want %d, timeout=%v", name, got, want, timeout)
		}
		time.Sleep(publicAPIPoll)
	}
}

func publicAPIWaitConnAtLeast(t testing.TB, name string, get func() int, min int, timeout time.Duration) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for {
		got := get()
		if got >= min {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s ConnNum=%d, want >=%d, timeout=%v", name, got, min, timeout)
		}
		time.Sleep(publicAPIPoll)
	}
}

func publicAPIWaitDone(t testing.TB, ch <-chan error, timeout time.Duration, description string) error {
	t.Helper()

	select {
	case err := <-ch:
		return err
	case <-time.After(timeout):
		t.Fatalf("%s: wait result timeout %v", description, timeout)
	}
	return nil
}

// publicAPIConnAlive 断言连接仍由服务端持有：只读不写，撑过一次短读超时即为存活。
// 服务端一旦关闭该连接，Read 会立刻返回 EOF/RST，不会等到超时。
func publicAPIConnAlive(c net.Conn, timeout time.Duration) error {
	if err := c.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if _, err := c.Read(make([]byte, 1)); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return nil // 对端没有数据也没有关闭：连接仍被持有
		}
		return fmt.Errorf("connection was dropped by the server: %w", err)
	}
	return nil // 读到了数据，连接当然是活的
}

// publicAPIConnClosed 断言连接已被服务端关闭：在 timeout 内读到 EOF/RST。
func publicAPIConnClosed(c net.Conn, timeout time.Duration) error {
	if err := c.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	for {
		if _, err := c.Read(make([]byte, 1)); err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return fmt.Errorf("connection is still open after %v, want it rejected", timeout)
			}
			return nil // EOF / RST：确认已被关闭
		}
	}
}

type publicAPIConnMonitor struct {
	stop     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	peak     atomic.Int64
}

func publicAPIStartConnMonitor(get func() int) *publicAPIConnMonitor {
	m := &publicAPIConnMonitor{stop: make(chan struct{})}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for {
			select {
			case <-m.stop:
				return
			default:
			}

			n := int64(get())
			for {
				peak := m.peak.Load()
				if n <= peak {
					break
				}
				if m.peak.CompareAndSwap(peak, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return m
}

func (m *publicAPIConnMonitor) Stop() int {
	m.stopOnce.Do(func() { close(m.stop) })
	m.wg.Wait()
	return int(m.peak.Load())
}

func publicAPINewL2DTCP(
	t testing.TB,
	cfg L2D,
	remote net.Addr,
	verifyA func(net.Conn) bool,
	verifyB func(net.Conn) bool,
) (*L2DSwap, *net.TCPAddr) {
	t.Helper()

	var lastErr error
	for attempt := 0; attempt < 32; attempt++ {
		addr := publicAPIFreeTCPAddr(t)
		aOpt := &Option{Local: addr, Verify: verifyA}
		bOpt := &Option{Remote: remote, Verify: verifyB}

		s, err := cfg.New(aOpt, bOpt)
		if err == nil {
			return s, addr
		}
		lastErr = err
	}

	t.Fatalf("L2D.New with free TCP addr failed after retries: %v", lastErr)
	return nil, nil
}

func publicAPINewL2DUDP(
	t testing.TB,
	cfg L2D,
	remote net.Addr,
	verifyA func(net.Conn) bool,
	verifyB func(net.Conn) bool,
) (*L2DSwap, *net.UDPAddr) {
	t.Helper()

	var lastErr error
	for attempt := 0; attempt < 32; attempt++ {
		addr := publicAPIFreeUDPAddr(t)
		aOpt := &Option{Local: addr, Verify: verifyA}
		bOpt := &Option{Remote: remote, Verify: verifyB}

		s, err := cfg.New(aOpt, bOpt)
		if err == nil {
			return s, addr
		}
		lastErr = err
	}

	t.Fatalf("L2D.New with free UDP addr failed after retries: %v", lastErr)
	return nil, nil
}

func publicAPINewL2L(
	t testing.TB,
	cfg L2L,
	verifyA func(net.Conn) bool,
	verifyB func(net.Conn) bool,
) (*L2LSwap, *net.TCPAddr, *net.TCPAddr) {
	t.Helper()

	var lastErr error
	for attempt := 0; attempt < 32; attempt++ {
		a := publicAPIFreeTCPAddr(t)
		b := publicAPIFreeTCPAddr(t)
		if a.Port == b.Port {
			continue
		}

		s, err := cfg.New(
			&Option{Local: a, Verify: verifyA},
			&Option{Local: b, Verify: verifyB},
		)
		if err == nil {
			return s, a, b
		}
		lastErr = err
	}

	t.Fatalf("L2L.New with free TCP addrs failed after retries: %v", lastErr)
	return nil, nil, nil
}

func publicAPINewD2D(
	t testing.TB,
	cfg D2D,
	a net.Addr,
	b net.Addr,
	verifyA func(net.Conn) bool,
	verifyB func(net.Conn) bool,
) *D2DSwap {
	t.Helper()

	s, err := cfg.New(&Option{Remote: a, Verify: verifyA}, &Option{Remote: b, Verify: verifyB})
	if err != nil {
		t.Fatalf("D2D.New: %v", err)
	}
	return s
}

func publicAPILifecycleCases() []publicAPILifecycleCase {
	return []publicAPILifecycleCase{
		{
			name:    "L2D",
			restart: true,
			build: func(t testing.TB) (publicAPILifecycle, func(testing.TB)) {
				backend := publicAPIStartTCPEcho(t)
				s, local := publicAPINewL2DTCP(t, L2D{
					BufSize:     8 << 10,
					MaxConn:     8,
					DialTimeout: 2 * time.Second,
					TryTime:     10 * time.Millisecond,
				}, backend, nil, nil)

				return s, func(t testing.TB) {
					c := publicAPIDialTCP(t, local.String())
					defer c.Close()
					publicAPIMustEcho(t, c, []byte("lifecycle-l2d"), publicAPIWaitShort)
				}
			},
		},
		{
			name:    "L2L",
			restart: true,
			build: func(t testing.TB) (publicAPILifecycle, func(testing.TB)) {
				s, a, b := publicAPINewL2L(t, L2L{
					BufSize: 8 << 10,
					MaxConn: 64,
				}, nil, nil)

				return s, func(t testing.TB) {
					ca := publicAPIDialTCP(t, a.String())
					defer ca.Close()

					cb := publicAPIDialTCP(t, b.String())
					defer cb.Close()

					publicAPIRoundTrip(t, ca, cb, []byte("lifecycle-a2b"), publicAPIWaitShort)
					publicAPIRoundTrip(t, cb, ca, []byte("lifecycle-b2a"), publicAPIWaitShort)
				}
			},
		},
		{
			name:    "D2D",
			restart: false,
			build: func(t testing.TB) (publicAPILifecycle, func(testing.TB)) {
				a := publicAPIStartTCPEcho(t)
				b := publicAPIStartTCPEcho(t)
				s := publicAPINewD2D(t, D2D{
					BufSize:     8 << 10,
					MaxConn:     1,
					IdleConn:    1,
					DialTimeout: 2 * time.Second,
					TryTime:     10 * time.Millisecond,
				}, a, b, nil, nil)

				return s, func(t testing.TB) {
					publicAPIWaitConnAtLeast(t, "D2D", s.ConnNum, 1, publicAPIWaitShort)
				}
			},
		},
	}
}
