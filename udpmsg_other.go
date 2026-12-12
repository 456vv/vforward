//go:build !unix && !windows

package vforward

import "net"

func newDatagramReader(net.Conn) datagramReader { return nil }
