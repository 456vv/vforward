package cli

import (
	"bytes"
	"io"
	"log"
	"net"
	"strings"
	"time"
)

// DefaultVerifyTimeout 是应用层校验握手的兜底超时：
// 对端连上却不发回执时必须有上限，否则校验会一直挂着并占住连接/配额。
const DefaultVerifyTimeout = 10 * time.Second

// SplitVerifySpec 把 "发送|期望" 形式的校验串拆成两段：
//
//	"ping"      → send="ping", want=nil（只发，不校验回执）
//	"ping|pong" → send="ping", want="pong"
//	"|pong"     → send=nil,    want="pong"（只听，不发送）
//	"ping|"     → send="ping", want=nil（等价于 "ping"）
//
// 只按第一个 "|" 切分，回执里可以继续包含 "|"。
func SplitVerifySpec(spec string) (send, want []byte) {
	before, after, found := strings.Cut(spec, "|")
	if len(before) > 0 {
		send = []byte(before)
	}
	if found && len(after) > 0 {
		want = []byte(after)
	}
	return send, want
}

// Verify 在 conn 上执行一次应用层握手，返回是否通过。
//
// 语义由 spec 决定（见 SplitVerifySpec）：先把 "|" 之前的数据写出去，
// 再把 "|" 之后的数据当成回执读满并逐字节比对。
//
// 与旧实现（三个 main.go 各抄一份的那个）的两点不同：
//  1. 回执用 io.ReadFull 读满，不再"读一次就比对"——TCP 上回执被拆成两段是常态，
//     旧实现会把正常的对端判成校验失败；
//  2. timeout<=0 时使用 DefaultVerifyTimeout，不会出现"无超时"的无限等待。
//
// 注意：UDP 模式下回执必须由对端放在同一个数据报里返回，
// io.ReadFull 不会跨数据报拼接。
func Verify(conn net.Conn, spec string, timeout time.Duration) bool {
	if spec == "" {
		return true
	}
	if conn == nil {
		return false
	}

	send, want := SplitVerifySpec(spec)
	if len(send) == 0 && len(want) == 0 {
		return true
	}

	if timeout <= 0 {
		timeout = DefaultVerifyTimeout
	}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		log.Printf("verify: %v 设置超时失败：%v", conn.RemoteAddr(), err)
		return false
	}
	defer func() {
		// 无论成败都清掉 deadline：这一条连接接下来要跑数据转发。
		if err := conn.SetDeadline(time.Time{}); err != nil {
			log.Printf("verify: %v 清除超时失败：%v", conn.RemoteAddr(), err)
		}
	}()

	if len(send) > 0 {
		if _, err := conn.Write(send); err != nil {
			log.Printf("verify: %v 发送校验头失败：%v", conn.RemoteAddr(), err)
			return false
		}
	}
	if len(want) == 0 {
		return true
	}

	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil {
		log.Printf("verify: %v 读取校验回执失败（期望 %d 字节）：%v", conn.RemoteAddr(), len(want), err)
		return false
	}
	if !bytes.Equal(got, want) {
		log.Printf("verify: %v 校验回执不匹配：期望 %q 实得 %q", conn.RemoteAddr(), want, got)
		return false
	}
	return true
}

// Verifier 把校验串与超时包装成 Option.Verify 需要的函数。
// spec 为空时返回 nil，让库走"不需要校验"的快速路径（多处都有 verify != nil 判断）。
func Verifier(spec string, timeout time.Duration) func(net.Conn) bool {
	if spec == "" {
		return nil
	}
	return func(conn net.Conn) bool {
		return Verify(conn, spec, timeout)
	}
}
