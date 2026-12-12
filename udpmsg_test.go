package vforward

import (
	"net"
	"testing"
	"time"
)

func TestDatagramReaderTruncation(t *testing.T) {
	l, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	c, err := net.DialUDP("udp4", nil, l.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	dr := newDatagramReader(l)
	if dr == nil {
		t.Fatal("newDatagramReader 返回 nil，本平台无截断检测能力")
	}

	payload := make([]byte, 4096)
	buf := make([]byte, 1024)
	l.SetReadDeadline(time.Now().Add(2 * time.Second))

	// 1) 超长：必须是 truncated，而不是普通错误
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	n, truncated, _, err := dr.readMsg(buf)
	if err != nil {
		t.Fatalf("超长报文应以截断表达，不应返回错误: %v", err)
	}
	if !truncated || n != 0 {
		t.Fatalf("n=%d truncated=%v, want 0/true", n, truncated)
	}

	// 2) 边界：恰好填满缓冲，不得判为截断（守住“不按长度猜测”）
	if _, err := c.Write(payload[:len(buf)]); err != nil {
		t.Fatal(err)
	}
	n, truncated, _, err = dr.readMsg(buf)
	if err != nil || truncated || n != len(buf) {
		t.Fatalf("n=%d truncated=%v err=%v, want %d/false/nil", n, truncated, err, len(buf))
	}
}
