// l2l_test.go
package vforward

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testListener(t *testing.T) *net.TCPAddr {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr)
}

func TestL2L_New(t *testing.T) {
	l2l := L2L{
		BufSize: 32 * 1024,
		MaxConn: 10,
	}

	optA := &Option{Local: testListener(t)}
	optB := &Option{Local: testListener(t)}

	swap, err := l2l.New(optA, optB)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if swap == nil {
		t.Fatal("swap nil")
	}
	defer swap.Close()

	if swap.ConnNum() != 0 {
		t.Error("initial conn num should be 0")
	}
}

func TestL2LSwap_Swap_Close(t *testing.T) {
	l2l := L2L{BufSize: 4096}

	optA := &Option{Local: testListener(t)}
	optB := &Option{Local: testListener(t)}

	swap, err := l2l.New(optA, optB)
	if err != nil {
		t.Fatal(err)
	}
	defer swap.Close()

	go swap.StartContext(t.Context())
	time.Sleep(100 * time.Millisecond)

	if err = swap.Start(); err == nil {
		t.Error("expected duplicate swap error")
	}

	// Close
	if err := swap.Close(); err != nil {
		t.Error(err)
	}
	if swap.ConnNum() != 0 {
		t.Error("conn num not zero after close")
	}
}

func TestL2LSwap_DataForward(t *testing.T) {
	l2l := L2L{
		BufSize: 16 * 1024,
		MaxConn: 100,
	}
	optA := &Option{Local: testListener(t)}
	optB := &Option{Local: testListener(t)}

	swap, err := l2l.New(optA, optB)
	if err != nil {
		t.Fatal(err)
	}
	defer swap.Close()
	go func() {
		if err := swap.StartContext(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	time.Sleep(time.Millisecond * 500)

	var wg sync.WaitGroup
	wg.Go(func() {
		connA, err := net.Dial("tcp", swap.al.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer connA.Close()

		msg := "Hello from A!"
		_, err = connA.Write([]byte(msg))
		if err != nil {
			t.Error(err)
			return
		}

		// Read response
		resp := make([]byte, 1024)
		n, err := connA.Read(resp)
		if err != nil {
			t.Error(err)
			return
		}
		if string(resp[:n]) != "Echo from B: "+msg {
			t.Errorf("unexpected response: %s", resp[:n])
		}
	})

	// Client to B side (simulates the forward target)
	wg.Go(func() {
		connB, err := net.Dial("tcp", swap.bl.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer connB.Close()

		// Read from forward
		p := make([]byte, 100)
		n, err := connB.Read(p)
		if err != nil {
			t.Error(err)
			return
		}

		// Echo back
		resp := "Echo from B: " + string(p[:n])
		_, err = connB.Write([]byte(resp))
		if err != nil {
			t.Error(err)
		}
	})

	wg.Wait()

	// Check conn count eventually goes to 0
	time.Sleep(100 * time.Millisecond)
	if swap.ConnNum() != 0 {
		t.Logf("Warning: conn num %d after test", swap.ConnNum())
	}
}

// slowRemote 模拟拨号很慢的远端：Verify 阻塞在 getConn 内，直到测试放行
type slowRemote struct {
	ln       net.Listener
	entered  chan struct{} // Verify 被调用（已进入拨号流程）
	release  chan struct{} // 放行
	accepted atomic.Int32
	data     chan []byte // 远端收到的字节流（按连接分块）
}

func newSlowRemote(t *testing.T) *slowRemote {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen remote: %v", err)
	}
	sr := &slowRemote{
		ln:      ln,
		entered: make(chan struct{}, 16),
		release: make(chan struct{}),
		data:    make(chan []byte, 64),
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			sr.accepted.Add(1)
			go func() {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					c.SetReadDeadline(time.Now().Add(5 * time.Second))
					n, err := c.Read(buf)
					if n > 0 {
						sr.data <- append([]byte(nil), buf[:n]...)
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return sr
}

func (sr *slowRemote) collect(t *testing.T, want int) string {
	t.Helper()
	var got []byte
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for len(got) < want {
		select {
		case b := <-sr.data:
			got = append(got, b...)
		case <-timer.C:
			t.Fatalf("远端只收到 %q，期望 %d 字节", got, want)
		}
	}
	return string(got)
}

func dialingLen(T *L2DSwap) int {
	n := 0
	T.dialingUDP.Range(func(_, _ any) bool { n++; return true })
	return n
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", desc)
}

func newTestL2D(t *testing.T, remote *slowRemote, verify func(net.Conn) bool) (*L2DSwap, net.Addr) {
	t.Helper()
	lds, err := L2D{BufSize: 1500, MaxConn: 8, IdleTimeout: 5 * time.Second}.New(
		&Option{Local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}},
		&Option{Remote: remote.ln.Addr(), Verify: verify},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lds.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = lds.StartContext(ctx) }()

	laddr := lds.lc.(net.PacketConn).LocalAddr() // 监听已在 New 中绑定，此处取实际端口
	return lds, laddr
}

func newTestClient(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func send(t *testing.T, c *net.UDPConn, dst net.Addr, pkts ...string) {
	t.Helper()
	for _, s := range pkts {
		if _, err := c.WriteTo([]byte(s), dst); err != nil {
			t.Fatal(err)
		}
	}
}

// 同一客户端突发多包且拨号很慢：远端只应收到 1 条连接，包序与发送序一致
func TestL2D_UDPFirstPacketStorm(t *testing.T) {
	remote := newSlowRemote(t)
	lds, laddr := newTestL2D(t, remote, func(net.Conn) bool {
		remote.entered <- struct{}{}
		<-remote.release
		return true
	})
	client := newTestClient(t)

	send(t, client, laddr, "1", "2", "3", "4", "5")
	<-remote.entered // owner 已卡在拨号中，此时 2~5 已在队列
	close(remote.release)

	if got := remote.collect(t, 5); got != "12345" {
		t.Fatalf("包序错乱: %q", got)
	}
	if n := remote.accepted.Load(); n != 1 {
		t.Fatalf("远端被拨号 %d 次，期望 1", n)
	}
	if n := lds.ConnNum(); n != 1 {
		t.Fatalf("ConnNum = %d，期望 1", n)
	}
	if n := dialingLen(lds); n != 0 {
		t.Fatalf("占位未释放: %d", n)
	}
}

// 拨号失败：排队包丢弃、占位与槽位归零；下一个包能重新建立会话
func TestL2D_UDPDialFailureDrainsQueue(t *testing.T) {
	remote := newSlowRemote(t)
	var fail atomic.Bool
	fail.Store(true)
	lds, laddr := newTestL2D(t, remote, func(net.Conn) bool {
		if fail.Load() {
			remote.entered <- struct{}{}
			<-remote.release
			return false
		}
		return true
	})
	client := newTestClient(t)

	send(t, client, laddr, "a", "b")
	<-remote.entered
	close(remote.release)

	waitFor(t, "失败后占位与槽位归零", func() bool { return dialingLen(lds) == 0 && lds.ConnNum() == 0 })

	fail.Store(false)
	send(t, client, laddr, "1", "2")
	if got := remote.collect(t, 2); got != "12" {
		t.Fatalf("重建会话后包序错乱: %q", got)
	}
	if n := lds.ConnNum(); n != 1 {
		t.Fatalf("ConnNum = %d，期望 1", n)
	}
}

// 拨号期间 Close：放行后 owner 必须退出并释放占位与槽位
func TestL2D_UDPCloseDuringDial(t *testing.T) {
	remote := newSlowRemote(t)
	lds, laddr := newTestL2D(t, remote, func(net.Conn) bool {
		remote.entered <- struct{}{}
		<-remote.release
		return true
	})
	client := newTestClient(t)

	send(t, client, laddr, "x")
	<-remote.entered
	lds.Close()
	close(remote.release)

	waitFor(t, "Close 后占位与槽位归零", func() bool { return dialingLen(lds) == 0 && lds.ConnNum() == 0 })
}
