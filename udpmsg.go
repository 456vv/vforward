package vforward

import "net"

// datagramReader 是带 flags 的单报文读取适配器。
//
// 契约：truncated 为 true 时，n 返回 0 且 err 返回 nil —— 报文已被完整丢弃，
// 调用方不得转发其中任何字节，并且应当继续使用该连接。
type datagramReader interface {
	readMsg(p []byte) (n int, truncated bool, addr net.Addr, err error)
}

// newPacketDatagramReader 为监听侧 PacketConn 构造适配器；
// *net.UDPConn / *net.UnixConn 同时实现 net.Conn，可直接复用同一套适配。
func newPacketDatagramReader(pc net.PacketConn) datagramReader {
	if c, ok := pc.(net.Conn); ok {
		return newDatagramReader(c)
	}
	return nil
}
