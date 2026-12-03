package vforward

import (
	"net"
	"runtime"
	"testing"
	"time"
)

// TestL2DUDPFlow 端到端验证 L2D 的 UDP 通路：
// 报文不丢、会话能按 IdleTimeout 回收、缓冲池不再每报文泄漏一整块。
func TestL2DUDPFlow(t *testing.T) {
	echo, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echo.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := echo.ReadFrom(buf)
			if err != nil {
				return
			}
			echo.WriteTo(buf[:n], addr)
		}
	}()

	// 取一个空闲 UDP 端口作为监听口
	probe, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	lAddr := probe.LocalAddr().(*net.UDPAddr)
	probe.Close()

	rAddr := echo.LocalAddr().(*net.UDPAddr)
	s, err := L2D{
		BufSize:     2048,
		MaxConn:     8,
		IdleConn:    1,
		IdleTimeout: 300 * time.Millisecond,
		TryTime:     20 * time.Millisecond,
	}.New(&Option{Local: lAddr}, &Option{Remote: rAddr})
	if err != nil {
		t.Fatalf("L2D.New: %v", err)
	}
	go s.Start()
	defer s.Close()

	waitListener(t, s)

	cli, err := net.Dial("udp", "127.0.0.1:"+portOf(t, s))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cli.Close()

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	const packets = 2000
	buf := make([]byte, 512)
	reply := make([]byte, 4096)

	for i := 0; i < packets; i++ {
		if _, err := cli.Write([]byte("udp-ping")); err != nil {
			t.Fatalf("write #%d: %v", i, err)
		}
		cli.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := cli.Read(reply); err != nil {
			t.Fatalf("read #%d: %v", i, err)
		}
	}
	_ = buf

	// 会话应在 IdleTimeout 后被回收
	deadline := time.Now().Add(5 * time.Second)
	for s.ConnNum() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := s.ConnNum(); got != 0 {
		t.Fatalf("UDP 会话未回收: ConnNum=%d", got)
	}

	runtime.GC()
	runtime.ReadMemStats(&after)
	// 旧实现每个报文泄漏一块 BufSize 缓冲：2000 * 2048 = 4MB 起步；
	// 新实现缓冲会被归还，增长应远低于该值。
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > 3<<20 {
		t.Fatalf("堆增长 %d 字节，疑似缓冲未归还", grown)
	} else {
		t.Logf("2000 个 UDP 报文的堆增长 = %d 字节（旧实现每报文泄漏一块 BufSize 缓冲）", grown)
	}
}
