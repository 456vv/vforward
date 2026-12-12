package vforward

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/456vv/vconnpool/v3"
)

// 本文件只放「四个转发实现共用」的未导出小工具，避免把碎片摊进既有文件。
const (
	// defaultDialBackoff 拨号失败后的最小退避间隔。
	// TryTime 为 0 时若不做退避，对端拒绝连接会变成满速拨号热循环。
	defaultDialBackoff = 200 * time.Millisecond

	// defaultUDPIdleTimeout UDP 会话空闲回收默认值（IdleTimeout 未设置时使用）。
	defaultUDPIdleTimeout = 5 * time.Second

	// 半关闭后给对端收尾的时间。不要随意改小：一侧已结束时另一侧可能仍在慢速传输。
	defaultHalfCloseGrace = 30 * time.Second

	// acceptPollInterval 是时间片长度：它只决定 StartContext 对 ctx 取消的响应延迟上限，
	// 不影响任何转发延迟。500ms 已经足够，嫌 CPU 有感可以放大到 1s。
	acceptPollInterval = 500 * time.Millisecond

	// maxUDPSessions 是 UDP 会话数的内部硬上限，不是 MaxConn<=0 时的默认目标。
	// 默认目标由 l2d.go 的 deriveUDPSessMax 按回复缓冲预算计算，再被本值夹住。
	maxUDPSessions = 4096
)

// deadlineListener 只表达"能整体设置超时"（net.Listener 仅具备该能力）。
type deadlineListener interface {
	SetDeadline(time.Time) error
}

// armAcceptDeadline 给 Accept/ReadFrom 套一个可打断的读超时。
// PacketConn 的 SetDeadline 会同时设置写超时，而 L2D 的 UDP 回写与 ReadFrom 共用同一个套接字，
// 必须只武装读超时；失败时再回退 SetDeadline，避免 Accept 永久堵死。
func armAcceptDeadline(c any, d time.Duration) bool {
	if c == nil {
		return false
	}
	dl := time.Now().Add(d)
	if pc, ok := c.(net.PacketConn); ok {
		if pc.SetReadDeadline(dl) == nil {
			return true
		}
	}
	s, ok := c.(deadlineListener)
	if !ok {
		return false
	}
	return s.SetDeadline(dl) == nil
}

// isTimeout 判断 Accept/ReadFrom 只是"时间片到"，不是真错误。
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// normalizeFlow 统一规范化三套转发共用的数值配置。
//
// maxConnRequired=true 表示 MaxConn 必须显式大于 0（拨号类：D2D/L2D）；
// 为 false 表示 0 合法且语义是「不限制」（监听配对类：L2L）。
// 负数一律拒绝；IdleConn 超过 MaxConn 时按 MaxConn 收敛；BufSize <= 0 取默认值。
func normalizeFlow(bufSize, maxConn, idleConn int, maxConnRequired bool) (int, int, int, error) {
	if maxConnRequired && maxConn <= 0 {
		return 0, 0, 0, errors.New("vforward: MaxConn 必须大于 0")
	}
	if maxConn < 0 {
		return 0, 0, 0, errors.New("vforward: MaxConn 不能为负数")
	}
	if idleConn < 0 {
		return 0, 0, 0, errors.New("vforward: IdleConn 不能为负数")
	}
	if maxConn > 0 && idleConn > maxConn {
		idleConn = maxConn
	}
	if bufSize <= 0 {
		bufSize = DefaultReadBufSize
	}
	return bufSize, maxConn, idleConn, nil
}

func normalizeIdleTimeout(d time.Duration) (time.Duration, error) {
	if d < 0 {
		return 0, errors.New("vforward: 超时时间不能为负数")
	}
	return d, nil
}

// acquireSlot 原子预占一个并发额度，返回 false 表示已达上限。
// max <= 0 表示不限制。原实现是「Load 比较 → Add」，突发并发可超限数倍。
func acquireSlot(cnt *atomic.Int32, max int) bool {
	for {
		cur := cnt.Load()
		if max > 0 && int64(cur) >= int64(max) {
			return false
		}
		if cnt.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// closeWriter 由支持半关闭的连接实现。
// 已核实：*net.TCPConn、vconnpool/v3 的 connSingle 与 *vconn.Conn 均实现该方法。
type closeWriter interface {
	CloseWrite() error
}

// discarder 由「关闭时会把连接还回池子」的包装连接实现。
type discarder interface {
	Discard()
}

// closeWriteHalf 只关闭写方向，让对端仍能收完反向数据（修数据截断）。
//
// 两个必须点：
//  1. 不支持半关闭的对象退回全关闭，保持旧语义不倒退；
//  2. 半关闭成功且对象是池包装连接时立即标记 Discard —— 写方向已 shut down 的
//     连接一旦被还回池子，下一个使用者写入就会直接失败，属于池污染。
func closeWriteHalf(c io.Closer) error {
	if c == nil {
		return nil
	}
	if d, ok := c.(discarder); ok {
		d.Discard()
	}
	h, ok := c.(closeWriter)
	if !ok {
		return c.Close()
	}
	return h.CloseWrite()
}

// copyBoth 双向复制 a<->b。
//
// 与「两个 copyData 直接 Wait」的区别：任一方向结束后，给对方留出
// defaultHalfCloseGrace 的收尾时间，超时则强制关闭两端。
// 这样既保留了半关闭带来的「反向数据不丢」，又不会因为对端永不关闭
// 而把一对半开连接永久挂在内存里。
func copyBoth(a, b net.Conn, bufSize int) {
	done := make(chan struct{}, 2)

	var wg sync.WaitGroup
	wg.Go(func() {
		copyData(b, a, bufSize) // 方向 A -> B
		done <- struct{}{}
	})
	wg.Go(func() {
		copyData(a, b, bufSize) // 方向 B -> A
		done <- struct{}{}
	})

	<-done // 任一方向结束

	t := time.NewTimer(defaultHalfCloseGrace)
	defer t.Stop()
	select {
	case <-done: // 另一方向也自然结束
	case <-t.C: // 宽限期到：强制收尾，打断滞留的半开连接
		forceCloseConn(a)
		forceCloseConn(b)
		<-done
	}
	wg.Wait()
}

// forceCloseConn 强制关闭：池包装连接先 Discard（禁止回池）再 Close。
// 只 Close 会把"半边已关闭 / 仍被对向协程读写"的连接还回池子，造成池污染。
func forceCloseConn(c net.Conn) {
	if c == nil {
		return
	}
	if d, ok := c.(discarder); ok {
		d.Discard()
	}
	c.Close()
}

// sleepCtx 是可被 ctx 立即打断的等待，替代裸 <-ticker.C / time.Sleep，
// 让 Close 不必等到下一个节拍。
// d <= 0 表示「立即返回」，不再偷换成默认退避 —— 退避必须由调用方显式给出。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// dialBackoff 统一拨号退避：显式配置优先，0 值回落到默认值。
// sleepCtx 对 d<=0 是立即返回（见其注释），所以退避必须由调用方显式给出。
func dialBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return defaultDialBackoff
	}
	return d
}

func dialWithBackoff(ctx context.Context, cp *vconnpool.Pool, network, address string, try time.Duration, verify func(net.Conn) bool) bool {
	conn, err := cp.DialContext(ctx, network, address)
	if err != nil {
		sleepCtx(ctx, dialBackoff(try))
		return false
	}
	defer conn.Close()
	if verify != nil && !verify(conn) {
		conn.Discard()
		sleepCtx(ctx, dialBackoff(try))
		return false
	}
	return true
}

// rejectUnverified 拒绝未通过 Verify 的新连接。
// 复用连接视为入池前已校验，不再重复执行 Verify（Verify 可能消耗握手字节）。
// 失败时已 Discard 并 Close，调用方不得再使用 c；成功时不改变池归属。
func rejectUnverified(c vconnpool.Conn, verify func(net.Conn) bool) error {
	if c.IsReuseConn() || verify == nil || verify(c) {
		return nil
	}
	c.Discard()
	c.Close()
	return errors.New("vforward: 连接校验失败")
}
