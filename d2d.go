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

	"github.com/456vv/vconnpool/v3"
)

// D2DSwap 数据交换处理器
type D2DSwap struct {
	aOpt      *Option
	acp       *vconnpool.Pool
	bOpt      *Option
	bcp       *vconnpool.Pool
	dd        D2D
	conns     sync.Map // 代替 vmap，使用原生线程安全Map
	closed    atomic.Bool
	running   atomic.Bool
	connCount atomic.Int64 // 补充：用于统计活跃连接数
}

func (T *D2DSwap) ConnNum() int {
	return int(T.connCount.Load())
}

func (T *D2DSwap) keepAliveLoop(ctx context.Context, cp *vconnpool.Pool, opt *Option) {
	ctx = context.WithValue(ctx, vconnpool.PoolConnContextKey, false)
	// IdleConn==0 时原实现仍等待 idle<=0 再拨一条，与 IdleConn==1 相同。
	// 只合并判断，不改写传入连接池的 IdleConn。
	idleTarget := max(T.dd.IdleConn, 1)
	for {

		wait := <-cp.WaitConnNumLeq(ctx, opt.Remote, T.dd.MaxConn-1)
		if wait != vconnpool.WaitSatisfied {
			return
		}

		if wait := <-cp.WaitConnIdleLeq(ctx, opt.Remote, idleTarget-1); wait != vconnpool.WaitSatisfied {
			return
		}
		T.dialAndPut(ctx, cp, opt)
	}
}

// dialAndPut 拨号并放入连接池
func (T *D2DSwap) dialAndPut(ctx context.Context, cp *vconnpool.Pool, opt *Option) {
	dialWithBackoff(ctx, cp, opt.Remote.Network(), opt.Remote.String(), T.dd.TryTime, opt.Verify)
}

func (T *D2DSwap) pairConnections(ctx context.Context) error {
	for {
		var wg sync.WaitGroup
		var waitA, waitB vconnpool.WaitStatus
		wg.Go(func() {
			waitA = <-T.acp.WaitConnIdleGeq(ctx, T.aOpt.Remote, 1)
		})
		wg.Go(func() {
			waitB = <-T.bcp.WaitConnIdleGeq(ctx, T.bOpt.Remote, 1)
		})
		wg.Wait()

		if T.closed.Load() || ctx.Err() != nil || waitA == vconnpool.WaitPoolClosed || waitB == vconnpool.WaitPoolClosed {
			// 停机导致的状态跳出不是故障
			return nil
		}
		if waitA != vconnpool.WaitSatisfied || waitB != vconnpool.WaitSatisfied {
			return fmt.Errorf("vforward: 等待池连接失败 waitA=%v waitB=%v", waitA, waitB)
		}

		T.connCount.Add(1)
		conna, err := T.acp.DialContext(ctx, T.aOpt.Remote.Network(), T.aOpt.Remote.String())
		if err != nil {
			T.connCount.Add(-1)
			if T.closed.Load() || ctx.Err() != nil {
				return nil
			}
			continue
		}
		// 先校验再拨另一侧，避免校验失败的新连接经 Close 流回池。
		if err = rejectUnverified(conna, T.aOpt.Verify); err != nil {
			T.connCount.Add(-1)
			if T.closed.Load() || ctx.Err() != nil {
				return nil
			}
			continue
		}

		connb, err := T.bcp.DialContext(ctx, T.bOpt.Remote.Network(), T.bOpt.Remote.String())
		if err != nil {
			T.connCount.Add(-1)
			conna.Close() // 尚未 Discard：复用/已校验连接归还池
			if T.closed.Load() || ctx.Err() != nil {
				return nil
			}
			continue
		}
		if err = rejectUnverified(connb, T.bOpt.Verify); err != nil {
			T.connCount.Add(-1)
			conna.Close()
			if T.closed.Load() || ctx.Err() != nil {
				return nil
			}
			continue
		}

		if T.closed.Load() || ctx.Err() != nil {
			T.connCount.Add(-1)
			conna.Close()
			connb.Close()
			return nil
		}

		conna.Discard()
		connb.Discard()
		T.conns.Store(conna, connb)
		go T.dataCopy(ctx, conna, connb)
	}
}

func (T *D2DSwap) Start() error {
	return T.StartContext(context.Background())
}

func (T *D2DSwap) StartContext(parent context.Context) error {
	if T.closed.Load() {
		return errors.New("vforward: 已经关闭，无法进行数据交换")
	}
	if T.running.Swap(true) {
		return errors.New("vforward: 交换服务已在运行")
	}
	defer T.running.Store(false)

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	if err := ctx.Err(); err != nil {
		return err
	}

	// 启动后台连接维持 goroutine
	var wg sync.WaitGroup
	wg.Go(func() { T.keepAliveLoop(ctx, T.acp, T.aOpt) })
	wg.Go(func() { T.keepAliveLoop(ctx, T.bcp, T.bOpt) })

	err := T.pairConnections(ctx) // 不吞掉退出原因

	cancel()  // 先关闸
	wg.Wait() // 再回收：返回即无残留拨号协程

	return err
}

func (T *D2DSwap) dataCopy(ctx context.Context, conna, connb net.Conn) {
	defer T.connCount.Add(-1)
	defer conna.Close()
	defer connb.Close()
	defer T.conns.Delete(conna)

	if T.closed.Load() || ctx.Err() != nil {
		return
	}

	// 双向复制（半关闭 + 宽限期收尾）
	copyBoth(conna, connb, T.dd.BufSize)
}

// Close 停止数据交换并关闭所有连接
func (T *D2DSwap) Close() error {
	if T.closed.Swap(true) {
		return nil
	}

	T.acp.Close()
	T.bcp.Close()

	// 遍历并关闭所有仍在 map 中的连接，作为双重保险
	T.conns.Range(func(k, v any) bool {
		if c, ok := k.(io.Closer); ok {
			c.Close()
		}
		if c, ok := v.(io.Closer); ok {
			c.Close()
		}
		return true
	})

	return nil
}

// D2D 主结构体
type D2D struct {
	BufSize int
	TryTime time.Duration

	DialTimeout time.Duration
	MaxConn     int // 每个方向的连接池上限；活跃配对最多 MaxConn 对
	IdleConn    int // 每个方向期望维持的空闲连接数；0 时保活循环仍维持 1 条，但池配置仍为 0
	IdleTimeout time.Duration
}

// New 创建一个新的 D2DSwap 实例
func (T D2D) New(a, b *Option) (*D2DSwap, error) {
	if a == nil || b == nil || a.Remote == nil || b.Remote == nil {
		return nil, errors.New("vforward: 选项或远程地址不能为零")
	}
	// 负数 BufSize 会让 copyData 的 buf[:bufSize] panic，配置统一在这里收敛
	bufSize, maxConn, idleConn, err := normalizeFlow(T.BufSize, T.MaxConn, T.IdleConn, true)
	if err != nil {
		return nil, err
	}
	T.BufSize, T.MaxConn, T.IdleConn = bufSize, maxConn, idleConn

	idleTimeout, err := normalizeIdleTimeout(T.IdleTimeout)
	if err != nil {
		return nil, err
	}
	T.IdleTimeout = idleTimeout

	if T.DialTimeout, err = normalizeIdleTimeout(T.DialTimeout); err != nil {
		return nil, err
	}

	d2ds := &D2DSwap{
		dd:   T,
		aOpt: a,
		bOpt: b,
		acp:  T.newConnPool(a),
		bcp:  T.newConnPool(b),
	}
	return d2ds, nil
}

// newConnPool 根据 Option 创建连接池
func (T D2D) newConnPool(a *Option) *vconnpool.Pool {
	dt := T.DialTimeout
	if dt == 0 {
		dt = 30 * time.Second
	}
	cp := vconnpool.New(vconnpool.Config{
		IdleConn:    T.IdleConn,
		IdleTimeout: T.IdleTimeout,
		MaxConn:     T.MaxConn,
		Dialer: &net.Dialer{
			LocalAddr: a.Local,
			Timeout:   dt,
			KeepAlive: 30 * time.Second,
		},
	})
	return cp
}
