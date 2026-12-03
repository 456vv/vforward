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

// udpPending 是某客户端地址的会话建立占位：占位者负责拨号，
// 期间该地址的后续包按到达顺序排队，会话建立后一次性按序写出。
type udpPending struct {
	mu   sync.Mutex
	bufs [][]byte
	done bool // 已收尾，不再接收新包
}

const udpPendingMaxBufs = 64 // 单地址排队上限，内存上界 64×BufSize；超出按 UDP 语义丢弃

// push 入队；返回 false 表示已收尾或已满，调用方自行归还 buf
func (p *udpPending) push(buf []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done || len(p.bufs) >= udpPendingMaxBufs {
		return false
	}
	p.bufs = append(p.bufs, buf)
	return true
}

// close 停止接收并取走全部排队包，调用方负责归还；可重复调用，第二次返回 nil
func (p *udpPending) close() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = true
	bufs := p.bufs
	p.bufs = nil
	return bufs
}

type L2DSwap struct {
	ld   L2D
	aOpt *Option
	bOpt *Option

	cp *vconnpool.Pool

	connsTCP   sync.Map // lconn -> rconn
	connsUDP   sync.Map // laddrStr -> net.Conn
	dialingUDP sync.Map // laddrStr -> *udpPending：会话建立中的占位，保证每一刻只有一个拨号者

	running atomic.Bool
	closed  atomic.Bool

	// 性能优化：缓冲池。尺寸保持 BufSize，不因省内存缩小。
	bufPool sync.Pool

	// 连接计数和保护。本实例只会跑 TCP 或 UDP 其中一条路径。
	connCount atomic.Int32

	lc io.Closer
}

func (T *L2DSwap) ConnNum() int {
	return int(T.connCount.Load())
}

// 单个 L2DSwap 的 UDP 回复缓冲预算。MaxConn<=0 时：
// 会话上限 = min(maxUDPSessions, max(1, 预算/BufSize))。
// 默认 64KiB → 512 路，稳态约 32MiB。要更多路请显式设置 MaxConn，或把 BufSize 设为协议真实最大报文。
const udpBufMemBudget = 32 << 20

func (T *L2DSwap) acquireUDPSession() bool {
	limit := T.ld.MaxConn
	if limit <= 0 {
		// MaxConn 未设置：按 32MB 缓冲预算折算硬顶，避免 BufSize 大时内存失控
		limit = min(max(udpBufMemBudget/T.ld.BufSize, 1), maxUDPSessions)
	}
	return acquireSlot(&T.connCount, limit)
}

func (T *L2DSwap) releaseUDPSession() {
	T.connCount.Add(-1)
}

func (T *L2DSwap) keepAvailable(ctx context.Context) {
	targetIdle := T.ld.IdleConn
	if targetIdle == 0 {
		return // 用户没要求保活就不预热：预热连接在对端看起来就是一条真实会话
	}

	ctx = context.WithValue(ctx, vconnpool.PoolConnContextKey, false)
	for {
		wait := <-T.cp.WaitConnIdleLeq(ctx, T.bOpt.Remote, targetIdle-1)
		if T.closed.Load() || wait != vconnpool.WaitSatisfied {
			return
		}

		T.dialConn(ctx)
	}
}

func (T *L2DSwap) dialConn(ctx context.Context) {
	dialWithBackoff(ctx, T.cp, T.bOpt.Remote.Network(), T.bOpt.Remote.String(), T.ld.TryTime, T.bOpt.Verify)
}

func (T *L2DSwap) getConn(ctx context.Context) (vconnpool.Conn, error) {
	rconn, err := T.cp.DialContext(ctx, T.bOpt.Remote.Network(), T.bOpt.Remote.String())
	if err != nil {
		return nil, err
	}

	if err = rejectUnverified(rconn, T.bOpt.Verify); err != nil {
		return nil, err
	}

	rconn.Discard()
	return rconn, nil
}

func (T *L2DSwap) connRemoteTCP(ctx context.Context, lconn net.Conn) {
	defer lconn.Close()

	if T.closed.Load() || ctx.Err() != nil {
		return
	}

	if !acquireSlot(&T.connCount, T.ld.MaxConn) {
		return
	}
	defer T.connCount.Add(-1)

	rconn, err := T.getConn(ctx)
	if err != nil {
		return
	}

	defer rconn.Close()
	if T.closed.Load() || ctx.Err() != nil {
		return
	}

	T.connsTCP.Store(lconn, rconn)
	defer T.connsTCP.Delete(lconn)
	// 双向复制（半关闭 + 宽限期收尾）
	copyBoth(lconn, rconn, T.ld.BufSize)
}

// getBuf 从池获取缓冲
func (T *L2DSwap) getBuf() []byte {
	return T.bufPool.Get().([]byte)
}

// putBuf 归还缓冲；必须还原到完整容量，否则下次 ReadFrom 会拿到短切片截断报文。
// 超过 maxPooledBufSize 的不入池，与 putCopyBuf 同一闸门，避免大 BufSize 把内存钉死。
func (T *L2DSwap) putBuf(b []byte) {
	c := cap(b)
	if c == 0 || c > maxPooledBufSize {
		return
	}
	T.bufPool.Put(b[:c])
}

func (T *L2DSwap) putBufs(bufs [][]byte) {
	for _, b := range bufs {
		T.putBuf(b)
	}
}

// flushPending 按序写出排队包；任一写失败即停止，其余归还
func (T *L2DSwap) flushPending(conn net.Conn, bufs [][]byte) {
	for i, b := range bufs {
		if _, err := conn.Write(b); err != nil {
			T.putBufs(bufs[i:])
			return
		}
		T.putBuf(b)
	}
}

// readUDPDatagram 读一个数据报。
// dr 可用时走 MSG_TRUNC / WSAEMSGSIZE；否则 ReadFrom 无法区分「恰好放满」和「超长被截断」。
func readUDPDatagram(dr datagramReader, pc net.PacketConn, buf []byte) (n int, truncated bool, addr net.Addr, err error) {
	if dr != nil {
		return dr.readMsg(buf)
	}
	tmp := make([]byte, len(buf)+1)
	n, addr, err = pc.ReadFrom(tmp)
	if n > len(buf) {
		if err != nil {
			return 0, false, addr, err
		}
		return 0, true, addr, nil
	}
	if n > 0 {
		copy(buf, tmp[:n])
	}
	return n, false, addr, err
}

// udp
func (T *L2DSwap) connReadReply(laddr net.Addr, lconn net.PacketConn, rconn net.Conn) {
	size := T.ld.BufSize
	if size <= 0 {
		size = DefaultReadBufSize
	}
	// +1 只做截断探测，不提高转发上限：n == size 是完整包，n == size+1 才是超长。
	buf := make([]byte, size+1)

	idle := T.ld.IdleTimeout
	if idle <= 0 {
		idle = defaultUDPIdleTimeout
	}

	for {
		if err := rconn.SetReadDeadline(time.Now().Add(idle)); err != nil {
			return
		}
		n, err := rconn.Read(buf)
		if n > size {
			// 与接入侧 MSG_TRUNC 一致：超长丢弃，避免半包被当成完整数据报。
			if err != nil {
				return
			}
			continue
		}
		if n > 0 {
			if _, werr := lconn.WriteTo(buf[:n], laddr); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (T *L2DSwap) writeExistingUDP(key string, v any, buf []byte) {
	c, ok := v.(net.Conn)
	if !ok || c == nil {
		T.connsUDP.CompareAndDelete(key, v)
		return
	}
	if _, err := c.Write(buf); err != nil {
		// 立刻关闭，打断属主的 Read；getConn 已 Discard，不会把坏连接归还池。
		c.Close()
		T.connsUDP.CompareAndDelete(key, v)
	}
}

// sendUDP 只处理已有会话。
func (T *L2DSwap) sendUDP(ctx context.Context, key string, buf []byte) {
	defer T.putBuf(buf)

	if T.closed.Load() || ctx.Err() != nil {
		return
	}
	if v, ok := T.connsUDP.Load(key); ok {
		T.writeExistingUDP(key, v, buf)
	}
}

// newUDPConn 是 key 当前唯一的拨号者：占位已建、槽位已扣、buf 归本协程。
// 会话建立后先写首包、再按序写排队包，随后撤销占位，转入读循环。
func (T *L2DSwap) newUDPConn(ctx context.Context, key string, p *udpPending, buf []byte, laddr net.Addr, lconn net.PacketConn) {
	defer T.releaseUDPSession()
	defer func() {
		T.putBufs(p.close()) // 兜底：任何退出路径都不遗留排队包
		if buf != nil {
			T.putBuf(buf)
		}
	}()
	defer T.dialingUDP.CompareAndDelete(key, p) // 兜底：任何退出路径都撤销占位

	if T.closed.Load() || ctx.Err() != nil {
		return
	}

	// 包 Load 与占位 LoadOrStore 之间，上一任可能恰好建好会话（小窗口）：直接复用，不再拨号。
	// 有了这一步，下面的 Store 才能保证"占位独占 ⇒ 会话必不存在"，不会覆盖旧会话。
	if v, ok := T.connsUDP.Load(key); ok {
		// 不变量：connsUDP 只会由本函数 Store 进实现了 net.Conn 的非 nil 值，
		// 故此分支恒成立，仅作竞态兜底。
		if c, ok := v.(net.Conn); ok && c != nil {
			T.writeExistingUDP(key, v, buf)
			T.flushPending(c, p.close())
		}
		return
	}

	rconn, err := T.getConn(ctx)
	if err != nil {
		return // 排队包随 defer 归还；客户端重发时由新包重新发起
	}
	defer rconn.Close()

	if T.closed.Load() || ctx.Err() != nil {
		return
	}

	if _, werr := rconn.Write(buf); werr != nil {
		return
	}
	T.putBuf(buf)
	buf = nil

	// 先登记会话再 flush：登记后的新包走 sendUDP，不会出现无人接收的空窗
	T.connsUDP.Store(key, rconn)
	defer T.connsUDP.CompareAndDelete(key, rconn)

	T.flushPending(rconn, p.close())
	T.dialingUDP.CompareAndDelete(key, p) // 占位到此为止：之后的新包直接走 connsUDP/sendUDP

	T.connReadReply(laddr, lconn, rconn)
}

// 非临时错误不再静默返回，交由 StartContext 透出
func (T *L2DSwap) acceptConn(ctx context.Context) error {
	switch l := T.lc.(type) {
	case net.Listener:
		for {
			if ctx.Err() != nil {
				return nil // 会话结束：监听保持打开，下一次 StartContext 接着 Accept
			}
			armAcceptDeadline(l, acceptPollInterval)
			conn, err := l.Accept()
			if err != nil {
				if T.closed.Load() || ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return nil
				}
				if isTimeout(err) {
					continue // 时间片到，回头看一眼 ctx
				}
				if ne, ok := err.(net.Error); ok && ne.Temporary() {
					if !sleepCtx(ctx, defaultDialBackoff) {
						return nil
					}
					continue
				}
				return fmt.Errorf("vforward: 接受连接失败: %w", err)
			}
			if ctx.Err() != nil {
				conn.Close() // accept 与关闸撞车，这一条还没开始转发，退回去
				return nil
			}

			if tcpConn, ok := conn.(*net.TCPConn); ok {
				tcpConn.SetKeepAlive(true)
				tcpConn.SetKeepAlivePeriod(30 * time.Second)
				tcpConn.SetNoDelay(true)
			}
			go T.examineConnTCP(ctx, conn)
		}
	case net.PacketConn:
		dr := newPacketDatagramReader(l)
		for {
			if ctx.Err() != nil {
				return nil
			}
			armAcceptDeadline(l, acceptPollInterval)

			buf := T.getBuf()
			n, truncated, laddr, err := readUDPDatagram(dr, l, buf)
			if truncated || laddr == nil {
				T.putBuf(buf)
				continue
			}
			if err != nil {
				T.putBuf(buf)
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					continue
				}
				if errors.Is(err, net.ErrClosed) {
					return nil
				}
				return err
			}

			if T.closed.Load() || ctx.Err() != nil {
				T.putBuf(buf)
				return nil
			}

			key := laddr.String()
			if _, ok := T.connsUDP.Load(key); ok {
				go T.sendUDP(ctx, key, buf[:n])
				continue
			}

			// 无会话：占位成功者负责拨号并扣槽位；其余包只排队，不扣槽、不拨号
			p := &udpPending{}
			if v, loaded := T.dialingUDP.LoadOrStore(key, p); loaded {
				if !v.(*udpPending).push(buf[:n]) {
					T.putBuf(buf)
				}
				continue
			}

			if !T.acquireUDPSession() {
				T.putBuf(buf)
				T.putBufs(p.close()) // 撤销占位前可能已有包排入
				T.dialingUDP.CompareAndDelete(key, p)
				continue
			}
			go T.newUDPConn(ctx, key, p, buf[:n], laddr, l)

		}
	default:
		return errors.New("vforward: 监听对象既不是 Listener 也不是 PacketConn")
	}
}

func (T *L2DSwap) examineConnTCP(ctx context.Context, lconn net.Conn) {
	if T.aOpt.Verify != nil && !T.aOpt.Verify(lconn) {
		lconn.Close()
		return
	}
	T.connRemoteTCP(ctx, lconn)
}

func (T *L2DSwap) Start() error {
	return T.StartContext(context.Background())
}

func (T *L2DSwap) StartContext(parent context.Context) error {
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

	var wg sync.WaitGroup
	wg.Go(func() { T.keepAvailable(ctx) }) // 池预热属于会话：暂停就停，恢复再续

	err := T.acceptConn(ctx) // 唯一阻塞点，ctx 取消后 ≤acceptPollInterval 返回，监听不动

	cancel()  // acceptConn 也可能是被 Close() 弄退的，这里补一刀
	wg.Wait() // 返回即无残留协程；但已经在跑的那一对连接依然活着
	return err
}

func (T *L2DSwap) Close() error {
	if T.closed.Swap(true) {
		return nil
	}

	T.lc.Close()
	T.cp.Close()

	T.connsTCP.Range(func(k, v any) bool {
		if c, ok := k.(io.Closer); ok {
			c.Close()
		}
		if c, ok := v.(io.Closer); ok {
			c.Close()
		}
		return true
	})
	T.connsUDP.Range(func(k, v any) bool {
		if c, ok := v.(io.Closer); ok {
			c.Close()
		}
		return true
	})

	return nil
}

type L2D struct {
	// <=0 时为 DefaultReadBufSize（64KiB）。UDP 每个会话在回复读循环里全程持有一块此大小的缓冲。
	// 回复侧看不到截断标志，默认不缩小；协议最大报文已知时应显式设置，会话上限会随之变化。
	BufSize int
	TryTime time.Duration

	DialTimeout time.Duration
	// TCP 与 UDP 共享上限。0 表示 TCP 不限；UDP 仍按回复缓冲内存预算封顶，且不超过内部硬上限。
	// 需要超过预算推导值的 UDP 并发时必须显式设置。
	MaxConn     int
	IdleConn    int
	IdleTimeout time.Duration
}

func (T L2D) New(a, b *Option) (*L2DSwap, error) {
	if a == nil || b == nil || a.Local == nil || b.Remote == nil {
		return nil, errors.New("vforward: 选项或地址不能为零")
	}

	// MaxConn 保持原有语义：0 表示不限制；只拒绝负数
	bufSize, maxConn, idleConn, err := normalizeFlow(T.BufSize, T.MaxConn, T.IdleConn, false)
	if err != nil {
		return nil, err
	}
	T.BufSize, T.MaxConn, T.IdleConn = bufSize, maxConn, idleConn

	if T.IdleTimeout, err = normalizeIdleTimeout(T.IdleTimeout); err != nil {
		return nil, err
	}
	if T.DialTimeout, err = normalizeIdleTimeout(T.DialTimeout); err != nil {
		return nil, err
	}

	dt := T.DialTimeout
	if dt == 0 {
		dt = 30 * time.Second
	}

	listen, err := connectListen(a.Local)
	if err != nil {
		return nil, err
	}

	lc, ok := listen.(io.Closer)
	if !ok {
		return nil, errors.New("vforward: 监听对象不支持关闭")
	}

	if _, ok := listen.(deadlineListener); !ok {
		lc.Close()
		return nil, errors.New("vforward: 监听不支持 SetDeadline，无法在不关闭监听的前提下响应上下文取消")
	}

	// 监听对象必须是 Listener 或 PacketConn，否则 acceptConn 会空转
	switch listen.(type) {
	case net.Listener, net.PacketConn:
	default:
		lc.Close()
		return nil, errors.New("vforward: 监听对象既不是 Listener 也不是 PacketConn")
	}

	cp := vconnpool.New(vconnpool.Config{
		IdleConn:    T.IdleConn,
		IdleTimeout: T.IdleTimeout,
		MaxConn:     T.MaxConn,
		Dialer: &net.Dialer{
			Timeout:   dt,
			LocalAddr: b.Local,
			KeepAlive: 30 * time.Second,
		},
	})

	lds := &L2DSwap{
		ld:   T,
		cp:   cp,
		aOpt: a,
		bOpt: b,
		bufPool: sync.Pool{
			New: func() any {
				size := T.BufSize
				if size <= 0 {
					size = DefaultReadBufSize
				}
				return make([]byte, size)
			},
		},
		connCount: atomic.Int32{},
		lc:        lc,
	}

	return lds, nil
}
