package vforward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/456vv/vconn/v2"
	"github.com/456vv/vconnpool/v3"
)

type L2LSwap struct {
	ll        L2L
	aOpt      *Option
	bOpt      *Option
	al        net.Listener
	bl        net.Listener
	cpA       *vconnpool.Pool
	cpB       *vconnpool.Pool
	running   atomic.Bool
	conns     sync.Map
	connCount atomic.Int64
	closed    atomic.Bool
	pendingA  atomic.Int64 // 已 Accept、尚未 Put 的 A 侧连接
	pendingB  atomic.Int64 // 已 Accept、尚未 Put 的 B 侧连接
}

func (T *L2LSwap) ConnNum() int {
	return int(T.connCount.Load())
}

func (T *L2LSwap) acceptLoop(ctx context.Context, l net.Listener, opt *Option, cp *vconnpool.Pool, pending *atomic.Int64) error {
	for {
		if ctx.Err() != nil {
			return nil // 会话结束：监听不关，下次 StartContext 继续用
		}
		armAcceptDeadline(l, acceptPollInterval)
		conn, err := l.Accept()
		if err != nil {
			// closed 要先看：部分监听实现关闭后返回的不是 net.ErrClosed。
			if T.closed.Load() || ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			if isTimeout(err) {
				continue
			}
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				if !sleepCtx(ctx, defaultDialBackoff) {
					return nil
				}
				continue
			}
			return fmt.Errorf("vforward: 接受连接失败 %v: %w", opt.Local, err)
		}
		if T.closed.Load() || ctx.Err() != nil {
			conn.Close()
			return nil
		}
		// 优化：为TCP连接设置KeepAlive，提高长连接稳定性
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			tcpConn.SetKeepAlive(true)
			tcpConn.SetKeepAlivePeriod(30 * time.Second)
			tcpConn.SetNoDelay(true)
		}

		// 快速拒绝：不为一条注定被拒的连接起协程
		if !T.reserveAccept(cp, opt.Local, pending) {
			conn.Close()
			continue
		}

		go func(c net.Conn) {
			defer pending.Add(-1)
			T.examineConn(cp, c, opt, false) // 进池后归对象所有，不看会话 ctx
		}(conn)
	}
}

// reserveAccept 预占该侧一个在途名额。MaxConn<=0 时只记账，便于 defer 成对释放。
func (T *L2LSwap) reserveAccept(cp *vconnpool.Pool, addr net.Addr, pending *atomic.Int64) bool {
	if T.ll.MaxConn <= 0 {
		pending.Add(1)
		return true
	}
	limit := int64(T.ll.MaxConn)
	for {
		p := pending.Load()
		// 单侧口径：已在用的配对（每对占本侧 1 条）+ 本侧空闲 + 本侧在途。
		if T.connCount.Load()+int64(cp.NumIdle(addr))+p >= limit {
			return false
		}
		if pending.CompareAndSwap(p, p+1) {
			return true
		}
	}
}

func (T *L2LSwap) examineConn(cp *vconnpool.Pool, conn net.Conn, opt *Option, skipVerify bool) {
	// 限额已在 acceptLoop 预占。这里再查会把 pairConnections 归还的健康连接关掉。
	if !skipVerify && opt.Verify != nil && !opt.Verify(conn) {
		conn.Close()
		return
	}

	if err := cp.Put(conn, opt.Local); err != nil {
		conn.Close()
	}
}

func (T *L2LSwap) pairConnections(ctx context.Context) error {
	for {
		if ctx.Err() != nil || T.closed.Load() {
			return nil
		}

		var wg sync.WaitGroup
		var waitA, waitB vconnpool.WaitStatus
		wg.Go(func() {
			waitA = <-T.cpA.WaitConnIdleGeq(ctx, T.aOpt.Local, 1)
		})
		wg.Go(func() {
			waitB = <-T.cpB.WaitConnIdleGeq(ctx, T.bOpt.Local, 1)
		})
		wg.Wait()

		if T.closed.Load() || ctx.Err() != nil || waitA == vconnpool.WaitPoolClosed || waitB == vconnpool.WaitPoolClosed {
			return nil
		}

		if waitA != vconnpool.WaitSatisfied {
			return fmt.Errorf("waitA error: %v", waitA.String())
		}
		if waitB != vconnpool.WaitSatisfied {
			return fmt.Errorf("waitB error: %v", waitB.String())
		}

		T.connCount.Add(1)
		conna, bufa, err := T.cpA.GetFull(T.aOpt.Local)
		if err != nil {
			T.connCount.Add(-1)
			continue
		}
		if bufa != nil {
			conna = vconn.NewData(conna, bufa)
		}

		connb, bufb, err := T.cpB.GetFull(T.bOpt.Local)
		if err != nil {
			T.connCount.Add(-1)
			// 检查并回收conna连接
			T.examineConn(T.cpA, conna, T.aOpt, true)
			continue
		}
		if bufb != nil {
			connb = vconn.NewData(connb, bufb)
		}

		T.conns.Store(conna, connb)

		// 登记与 Close 并发时必须回滚：否则 Close 的 Range 扫不到这一对，
		// 两个连接漏关、dataCopy 还会永久阻塞在 Read 上。
		if T.closed.Load() || ctx.Err() != nil {
			T.conns.Delete(conna)
			T.connCount.Add(-1)
			conna.Close()
			connb.Close()
			return nil
		}

		go T.dataCopy(conna, connb)
	}
}

// dataCopy 去掉 ctx 参数：它只由 Close() 结束。
func (T *L2LSwap) dataCopy(conna, connb net.Conn) {
	defer T.conns.Delete(conna)
	defer T.connCount.Add(-1)
	defer conna.Close()
	defer connb.Close()

	// 会话结束不打断：copyBoth 阻塞在 Read 上，连接被 Close() 关掉才会返回
	copyBoth(conna, connb, T.ll.BufSize)
}

func (T *L2LSwap) Start() error {
	return T.StartContext(context.Background())
}

func (T *L2LSwap) StartContext(parent context.Context) error {
	if T.closed.Load() {
		return errors.New("vforward: 已经关闭，无法进行数据交换")
	}
	if T.running.Swap(true) {
		return errors.New("vforward: 交换数据已经开启不需重复调用")
	}
	defer T.running.Store(false)

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return err
	}

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := T.acceptLoop(ctx, T.al, T.aOpt, T.cpA, &T.pendingA); err != nil {
			errCh <- err
			cancel()
		}
	})
	wg.Go(func() {
		if err := T.acceptLoop(ctx, T.bl, T.bOpt, T.cpB, &T.pendingB); err != nil {
			errCh <- err
			cancel()
		}
	})

	err := T.pairConnections(ctx) // 主循环：ctx 取消 / 池关闭 / 出错都返回

	// 先关闸，再等两个 accept 循环自己走完时间片退出。
	// 这里等的不是 fd，是协程——所以返回之后不会再有"没人管的孤儿"，
	// 也不会有一条被误关的监听。
	cancel()
	wg.Wait()
	if err != nil {
		return err
	}
	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

func (T *L2LSwap) Close() error {
	if T.closed.Swap(true) {
		return nil
	}

	T.al.Close()
	T.bl.Close()
	T.cpA.Close()
	T.cpB.Close()

	T.conns.Range(func(key any, value any) bool {
		if c, ok := key.(net.Conn); ok {
			c.Close()
		}
		if c, ok := value.(net.Conn); ok {
			c.Close()
		}
		return true
	})

	return nil
}

type L2L struct {
	BufSize int
	// MaxConn 是「单侧」上限：单侧 = 活跃配对 + 该侧空闲 + 该侧在途 Accept。
	// A、B 两侧各自独立计数，一侧用量不影响另一侧的额度；0 表示不限。
	MaxConn     int
	IdleConn    int
	IdleTimeout time.Duration
}

func (T L2L) New(a, b *Option) (*L2LSwap, error) {
	if a == nil || b == nil || a.Local == nil || b.Local == nil {
		return nil, errors.New("vforward: 选项或本地地址不能为零")
	}
	// 两侧监听同一个地址时，池里的同一条连接会被 A 侧和 B 侧各取一次，
	// 结果是把客户端和它自己配对（数据原地回声）。必须在这里挡住。
	if a.Local.Network() == b.Local.Network() && a.Local.String() == b.Local.String() {
		return nil, errors.New("vforward: a.Local 与 b.Local 不能是同一地址")
	}

	// MaxConn 保持原有语义：0 表示不限制；只拒绝负数与负数 BufSize/IdleConn。
	bufSize, maxConn, idleConn, err := normalizeFlow(T.BufSize, T.MaxConn, T.IdleConn, false)
	if err != nil {
		return nil, err
	}
	T.BufSize, T.MaxConn, T.IdleConn = bufSize, maxConn, idleConn

	if T.IdleTimeout, err = normalizeIdleTimeout(T.IdleTimeout); err != nil {
		return nil, err
	}
	alistenAny, err := connectListen(a.Local)
	if err != nil {
		return nil, err
	}
	alisten, ok := alistenAny.(net.Listener)
	if !ok {
		// 关闭可能的PacketConn
		if c, ok := alistenAny.(io.Closer); ok {
			c.Close()
		}
		return nil, errors.New("vforward: a.Local is not a Listener type")
	}
	if _, ok := alisten.(deadlineListener); !ok {
		alisten.Close()
		return nil, errors.New("vforward: a.Local 监听不支持 SetDeadline，无法响应上下文取消")
	}

	blistenAny, err := connectListen(b.Local)
	if err != nil {
		alisten.Close()
		return nil, err
	}
	blisten, ok := blistenAny.(net.Listener)
	if !ok {
		alisten.Close()
		if c, ok := blistenAny.(io.Closer); ok {
			c.Close()
		}
		return nil, errors.New("vforward: b.Local is not a Listener type")
	}
	if _, ok := blisten.(deadlineListener); !ok {
		alisten.Close()
		blisten.Close()
		return nil, errors.New("vforward: b.Local 监听不支持 SetDeadline，无法响应上下文取消")
	}

	lls := &L2LSwap{
		ll:   T,
		aOpt: &Option{Local: a.Local, Remote: a.Remote, Verify: a.Verify},
		bOpt: &Option{Local: b.Local, Remote: b.Remote, Verify: b.Verify},
		al:   alisten,
		bl:   blisten,
		cpA: vconnpool.New(vconnpool.Config{
			IdleTimeout: T.IdleTimeout,
			MaxConn:     T.MaxConn,
			IdleConn:    T.IdleConn,
		}),
		cpB: vconnpool.New(vconnpool.Config{
			IdleTimeout: T.IdleTimeout,
			MaxConn:     T.MaxConn,
			IdleConn:    T.IdleConn,
		}),
	}
	return lls, nil
}
