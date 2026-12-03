package vforward

import (
	"bytes"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// tcpPair 建一对已连通的 TCP 连接。
func tcpPair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := ln.Accept()
		ch <- res{c, err}
	}()

	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatalf("accept: %v", r.err)
	}
	return c1, r.c
}

// TestHalfCloseNoTruncation 复现 F-01：一端半关闭后，反向数据不得被截断。
// 旧实现 copyData 里的 defer dst.Close() 会在 A->B 读到 EOF 时全关 B，
// 导致服务端回写的 RESPONSE 全部丢失。
func TestHalfCloseNoTruncation(t *testing.T) {
	cli, proxyA := tcpPair(t) // 客户端 <-> 代理左侧
	proxyB, srv := tcpPair(t) // 代理右侧 <-> 服务端
	defer cli.Close()

	srvDone := make(chan error, 1)
	go func() {
		buf := make([]byte, 256)
		var got []byte
		for {
			n, err := srv.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				break
			}
		}
		if string(got) != "REQUEST" {
			srvDone <- io.ErrUnexpectedEOF
			return
		}
		if _, err := srv.Write([]byte("RESPONSE")); err != nil {
			srvDone <- err
			return
		}
		srv.Close()
		srvDone <- nil
	}()

	go copyBoth(proxyA, proxyB, 0)

	if _, err := cli.Write([]byte("REQUEST")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := cli.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	cli.SetReadDeadline(time.Now().Add(5 * time.Second))
	data, err := io.ReadAll(cli)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "RESPONSE" {
		t.Fatalf("反向数据被截断: got %q, want %q", data, "RESPONSE")
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("服务端: %v", err)
	}
}

// TestCopyDataNegativeBufSize 复现 F-02：负数 BufSize 不得 panic。
func TestCopyDataNegativeBufSize(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	go func() {
		io.Copy(io.Discard, b)
		b.Close()
	}()
	n, err := copyData(a, bytes.NewReader([]byte("x")), -1)
	if err != nil && err != io.ErrClosedPipe {
		t.Fatalf("copyData: %v", err)
	}
	if n != 1 {
		t.Fatalf("n=%d, want 1", n)
	}
}

// TestPutBufCapacityRestored 验证 L-01 修复的配套点：
// 归还 buf[:n] 后，下次取出的缓冲必须是完整容量，否则 UDP 报文会被截断。
func TestPutBufCapacityRestored(t *testing.T) {
	T := &L2DSwap{ld: L2D{BufSize: 1024}}
	T.bufPool.New = func() any { return make([]byte, 1024) }

	b := T.getBuf()
	T.putBuf(b[:7])

	b2 := T.getBuf()
	if len(b2) != 1024 || cap(b2) != 1024 {
		t.Fatalf("缓冲被截断: len=%d cap=%d, want 1024/1024", len(b2), cap(b2))
	}
}

// TestAcquireSlotRespectsMaxConn 复现 L-03：并发准入不得超过 MaxConn。
func TestAcquireSlotRespectsMaxConn(t *testing.T) {
	const maxConn = 8
	T := &L2DSwap{ld: L2D{MaxConn: maxConn}}

	var okCount atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 500; i++ {
		wg.Go(func() {
			if acquireSlot(&T.connCount, T.ld.MaxConn) {
				okCount.Add(1)
			}
		})
	}
	wg.Wait()

	if got := okCount.Load(); got != maxConn {
		t.Fatalf("准入数=%d, want %d", got, maxConn)
	}
	if got := T.connCount.Load(); got != maxConn {
		t.Fatalf("connCount=%d, want %d", got, maxConn)
	}
}

// freeAddr 取一个当前空闲的本地 TCP 地址（用于需要真实端口的监听类测试）。
func freeAddr(t *testing.T) *net.TCPAddr {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	ln.Close()
	return addr
}

// TestL2LCloseUnderLoad 压力下并发 Close：验证不 panic、不死锁、连接计数归零。
func TestL2LCloseUnderLoad(t *testing.T) {
	aAddr := freeAddr(t)
	bAddr := freeAddr(t)
	s, err := L2L{BufSize: 4096, MaxConn: 32}.New(&Option{Local: aAddr}, &Option{Local: bAddr})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	go s.Start()

	aAddrStr := s.al.Addr().String()
	bAddrStr := s.bl.Addr().String()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				c1, err := net.Dial("tcp", aAddrStr)
				if err != nil {
					return
				}
				c2, err := net.Dial("tcp", bAddrStr)
				if err != nil {
					c1.Close()
					return
				}
				c1.Write([]byte("x"))
				c1.Close()
				c2.Close()
			}
		})
	}

	time.Sleep(300 * time.Millisecond)
	s.Close()
	close(stop)
	wg.Wait()

	deadline := time.Now().Add(5 * time.Second)
	for s.ConnNum() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := s.ConnNum(); got != 0 {
		t.Fatalf("Close 后 ConnNum=%d, want 0", got)
	}
}

// TestL2LEcho 端到端验证 L2L：双向数据完整、Close 后计数归零。
func TestL2LEcho(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("backend listen: %v", err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(c, c)
				c.Close()
			}()
		}
	}()

	aAddr := freeAddr(t)
	bAddr := freeAddr(t)
	s, err := L2L{BufSize: 4096, MaxConn: 64}.New(&Option{Local: aAddr}, &Option{Local: bAddr})
	if err != nil {
		t.Fatalf("L2L.New: %v", err)
	}
	go s.Start()
	defer s.Close()

	// 两侧各连一条，L2L 会把它们配对，形成 客户端 <-> 客户端 的双向通道
	c1, err := net.Dial("tcp", s.al.Addr().String())
	if err != nil {
		t.Fatalf("dial a: %v", err)
	}
	defer c1.Close()
	c2, err := net.Dial("tcp", s.bl.Addr().String())
	if err != nil {
		t.Fatalf("dial b: %v", err)
	}
	defer c2.Close()

	if _, err := c1.Write([]byte("hello-l2l")); err != nil {
		t.Fatalf("write: %v", err)
	}
	c2.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, err := c2.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:n]) != "hello-l2l" {
		t.Fatalf("got %q", buf[:n])
	}

	// 反向
	if _, err := c2.Write([]byte("back")); err != nil {
		t.Fatalf("write back: %v", err)
	}
	c1.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err = c1.Read(buf)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(buf[:n]) != "back" {
		t.Fatalf("got %q", buf[:n])
	}

	c1.Close()
	c2.Close()
	deadline := time.Now().Add(5 * time.Second)
	for s.ConnNum() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := s.ConnNum(); got != 0 {
		t.Fatalf("Close 后 ConnNum=%d, want 0", got)
	}
}

// TestD2DExchange 端到端验证 D2D：两个拨号目标之间互通。
func TestD2DExchange(t *testing.T) {
	pingSrv, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen A: %v", err)
	}
	defer pingSrv.Close()

	gotPong := make(chan string, 4)
	go func() {
		for {
			c, err := pingSrv.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				c.Write([]byte("PING"))
				buf := make([]byte, 64)
				c.SetReadDeadline(time.Now().Add(5 * time.Second))
				n, _ := c.Read(buf)
				gotPong <- string(buf[:n])
			}(c)
		}
	}()

	gotPing := make(chan string, 4)
	pongSrv, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen B: %v", err)
	}
	defer pongSrv.Close()
	go func() {
		for {
			c, err := pongSrv.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 64)
				c.SetReadDeadline(time.Now().Add(5 * time.Second))
				n, _ := c.Read(buf)
				gotPing <- string(buf[:n])
				c.Write([]byte("PONG"))
				c.Close()
			}(c)
		}
	}()

	aAddr, _ := net.ResolveTCPAddr("tcp", pingSrv.Addr().String())
	bAddr, _ := net.ResolveTCPAddr("tcp", pongSrv.Addr().String())
	s, err := D2D{BufSize: 4096, MaxConn: 4, IdleConn: 1, TryTime: 20 * time.Millisecond}.New(&Option{Remote: aAddr}, &Option{Remote: bAddr})
	if err != nil {
		t.Fatalf("D2D.New: %v", err)
	}
	go s.Start()
	defer s.Close()

	select {
	case v := <-gotPing:
		if v != "PING" {
			t.Fatalf("B 收到 %q, want PING", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("超时：B 未收到 PING")
	}
	select {
	case v := <-gotPong:
		if v != "PONG" {
			t.Fatalf("A 收到 %q, want PONG", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("超时：A 未收到 PONG")
	}
}

// TestL2DTCPSwap 端到端验证 L2D（TCP）：客户端 <-> 监听口 <-> 后端 echo。
func TestL2DTCPSwap(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("backend listen: %v", err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(c, c)
				c.Close()
			}()
		}
	}()

	lAddr, _ := net.ResolveTCPAddr("tcp", "127.0.0.1:0")
	rAddr, _ := net.ResolveTCPAddr("tcp", backend.Addr().String())
	s, err := L2D{BufSize: 4096, MaxConn: 32, IdleConn: 1, TryTime: 20 * time.Millisecond}.New(&Option{Local: lAddr}, &Option{Remote: rAddr})
	if err != nil {
		t.Fatalf("L2D.New: %v", err)
	}
	go s.Start()
	defer s.Close()

	// Swap 内部登记监听对象，等它就绪后取实际端口
	waitListener(t, s)

	c, err := net.Dial("tcp", "127.0.0.1:"+portOf(t, s))
	if err != nil {
		t.Fatalf("无法连接监听端口: %v", err)
	}
	defer c.Close()

	if _, err := c.Write([]byte("echo-l2d")); err != nil {
		t.Fatalf("write: %v", err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf[:n]) != "echo-l2d" {
		t.Fatalf("got %q", buf[:n])
	}
}

// waitListener 等 Swap 内部登记好监听对象。
func waitListener(t *testing.T, s *L2DSwap) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ready := s.lc != nil
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("监听对象未登记")
}

// portOf 从 L2DSwap 的监听对象上取实际端口。
func portOf(t *testing.T, s *L2DSwap) string {
	t.Helper()
	lc := s.lc
	if lc == nil {
		t.Fatal("监听对象尚未登记")
	}
	var name string
	if a, ok := lc.(interface{ Addr() net.Addr }); ok {
		name = a.Addr().String()
	} else if a, ok := lc.(interface{ LocalAddr() net.Addr }); ok {
		name = a.LocalAddr().String()
	} else {
		t.Fatal("监听对象没有 Addr()/LocalAddr()")
	}
	_, port, err := net.SplitHostPort(name)
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	return port
}
