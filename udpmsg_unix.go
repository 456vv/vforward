//go:build unix

package vforward

import (
	"net"
	"syscall"
)

const msgTruncFlag = syscall.MSG_TRUNC

type udpMsgReader struct{ c *net.UDPConn }

func (r udpMsgReader) readMsg(p []byte) (int, bool, net.Addr, error) {
	n, _, flags, addr, err := r.c.ReadMsgUDP(p, nil)
	var a net.Addr
	if addr != nil {
		a = addr
	}
	if err != nil {
		return n, false, a, err
	}
	if flags&msgTruncFlag != 0 {
		return 0, true, a, nil
	}
	return n, false, a, nil
}

type unixMsgReader struct{ c *net.UnixConn }

func (r unixMsgReader) readMsg(p []byte) (int, bool, net.Addr, error) {
	n, _, flags, addr, err := r.c.ReadMsgUnix(p, nil)
	var a net.Addr
	if addr != nil {
		a = addr
	}
	if err != nil {
		return n, false, a, err
	}
	if flags&msgTruncFlag != 0 {
		return 0, true, a, nil
	}
	return n, false, a, nil
}

func newDatagramReader(c net.Conn) datagramReader {
	switch v := c.(type) {
	case *net.UDPConn:
		return udpMsgReader{v}
	case *net.UnixConn:
		return unixMsgReader{v}
	}
	return nil
}
