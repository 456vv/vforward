//go:build windows

package vforward

import (
	"errors"
	"net"
	"syscall"
)

const wsaemsgsize = syscall.Errno(10040)

type udpMsgReader struct{ c *net.UDPConn }

func (r udpMsgReader) readMsg(p []byte) (int, bool, net.Addr, error) {
	n, _, _, addr, err := r.c.ReadMsgUDP(p, nil)
	var a net.Addr
	if addr != nil {
		a = addr
	}
	if err == nil {
		return n, false, a, nil
	}
	if errors.Is(err, wsaemsgsize) {
		return 0, true, a, nil
	}
	return n, false, a, err
}

func newDatagramReader(c net.Conn) datagramReader {
	if v, ok := c.(*net.UDPConn); ok {
		return udpMsgReader{v}
	}
	return nil
}
