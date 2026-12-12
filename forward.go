package vforward

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync"

	"github.com/libp2p/go-reuseport"
)

const DefaultReadBufSize = 64 << 10 // 增加到64KB，提升大吞吐量性能

// 超过该大小的缓冲不再入池，防止大 BufSize 把内存钉死在池里。
const maxPooledBufSize = 4 << 20

// Option 封装地址信息
type Option struct {
	Local  net.Addr
	Remote net.Addr
	Verify func(net.Conn) bool
}

// 字节池，减少GC开销
var bufPool = sync.Pool{
	New: func() any {
		return make([]byte, DefaultReadBufSize)
	},
}

// getCopyBuf 按需取缓冲：池里的够大就复用，不够大就现分配。
func getCopyBuf(n int) []byte {
	if n <= 0 {
		n = DefaultReadBufSize
	}
	if b, ok := bufPool.Get().([]byte); ok {
		if cap(b) >= n {
			return b[:n]
		}
		bufPool.Put(b[:cap(b)]) // 不够大，先还回去
	}
	return make([]byte, n)
}

func putCopyBuf(b []byte) {
	if cap(b) == 0 || cap(b) > maxPooledBufSize {
		return
	}
	bufPool.Put(b[:cap(b)])
}

func copyData(dst io.WriteCloser, src io.Reader, bufSize int) (n int64, err error) {
	// bufSize <= 0（含负数）一律取默认值：负数会让 buf[:bufSize] 直接 panic
	if bufSize <= 0 {
		bufSize = DefaultReadBufSize
	}
	// 只关写方向，保留对向继续读（全关会截断反向数据）；关闭错误不再被吞
	defer func() {
		if cerr := closeWriteHalf(dst); err == nil && cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			err = cerr
		}
	}()

	buf := getCopyBuf(bufSize)
	defer putCopyBuf(buf)
	return io.CopyBuffer(dst, src, buf)
}

func connectListen(addr net.Addr) (any, error) {
	if addr == nil {
		return nil, errors.New("vforward: 监听地址不能为空")
	}
	switch addr.Network() {
	case "tcp", "tcp4", "tcp6", "unix", "unixpacket":
		return reuseport.Listen(addr.Network(), addr.String())
	case "udp", "udp4", "udp6", "ip", "ip4", "ip6", "unixgram":
		return reuseport.ListenPacket(addr.Network(), addr.String())
	default:
		// 兜底：形如 "ip4:icmp" 的带协议后缀的监听地址（前缀 ip 且长度 > 3）
		if strings.HasPrefix(addr.Network(), "ip") && len(addr.Network()) > 3 {
			return reuseport.ListenPacket(addr.Network(), addr.String())
		}
	}
	return nil, errors.New("vforward: 监听地址类型是未知的")
}
