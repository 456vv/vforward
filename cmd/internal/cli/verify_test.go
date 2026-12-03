package cli

import (
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func TestSplitVerifySpec(t *testing.T) {
	cases := []struct{ spec, send, want string }{
		{"", "", ""},
		{"ping", "ping", ""},
		{"ping|pong", "ping", "pong"},
		{"ping|", "ping", ""},
		{"|pong", "", "pong"},
		{"ping|po|ng", "ping", "po|ng"},
	}
	for _, c := range cases {
		send, want := SplitVerifySpec(c.spec)
		if string(send) != c.send || string(want) != c.want {
			t.Errorf("SplitVerifySpec(%q) = (%q, %q)，期望 (%q, %q)",
				c.spec, send, want, c.send, c.want)
		}
	}
}

// TestVerifyHalfPacket 复现旧实现的核心缺陷：
// 对端的回执被拆成两个 TCP 分段时，旧的"单次 Read + 比对"只能拿到前一段，
// 会把正常对端判成校验失败；io.ReadFull 版本必须通过。
func TestVerifyHalfPacket(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()

	peerErr := make(chan error, 1)
	go func() {
		// 吃掉客户端发来的 "PING"
		head := make([]byte, len("PING"))
		if _, err := io.ReadFull(peer, head); err != nil {
			peerErr <- err
			return
		}
		if string(head) != "PING" {
			peerErr <- fmt.Errorf("收到 %q，期望 \"PING\"", head)
			return
		}
		// net.Pipe 的 Write 会阻塞到数据被读走，所以这两次写一定对应
		// 客户端侧两次 Read —— "半包"是确定性的，不依赖 sleep。
		if _, err := peer.Write([]byte("PON")); err != nil {
			peerErr <- err
			return
		}
		_, err := peer.Write([]byte("G!"))
		peerErr <- err
	}()

	if ok := Verify(client, "PING|PONG!", 2*time.Second); !ok {
		t.Fatal("verify 失败：分两段到达的回执应当被判定通过（旧实现正是在这里挂掉）")
	}
	if err := <-peerErr; err != nil {
		t.Fatalf("对端协程出错：%v", err)
	}
}

// TestVerifyMismatch 回执内容不一致时必须失败。
func TestVerifyMismatch(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()

	go func() {
		head := make([]byte, len("PING"))
		_, _ = io.ReadFull(peer, head)
		_, _ = peer.Write([]byte("nope!"))
	}()

	if Verify(client, "PING|PONG!", 2*time.Second) {
		t.Fatal("回执不匹配时 verify 不应通过")
	}
}

// TestVerifyTimeout 对端连上却什么都不回时，兜底超时必须生效。
func TestVerifyTimeout(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()

	start := time.Now()
	if Verify(client, "|PONG!", 50*time.Millisecond) {
		t.Fatal("对端没有回执，verify 不应通过")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("兜底超时没有生效，耗时 %v", d)
	}
}

// TestVerifyEmptySpec 空 spec 是纯 no-op，连 conn 都不该碰。
func TestVerifyEmptySpec(t *testing.T) {
	if !Verify(nil, "", 0) {
		t.Fatal("spec 为空时应当直接通过，且不应触碰 conn")
	}
}

// TestVerifier spec 为空时返回 nil，让库走免校验路径。
func TestVerifier(t *testing.T) {
	if Verifier("", time.Second) != nil {
		t.Fatal("spec 为空时应当返回 nil")
	}
	if Verifier("ping", 0) == nil {
		t.Fatal("spec 非空时应当返回可用的校验函数")
	}
}
