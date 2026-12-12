package cli

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
)

var (
	tcpNetworks = []string{"tcp", "tcp4", "tcp6"}
	udpNetworks = []string{"udp", "udp4", "udp6"}
)

// IsTCP 判断 network 是否属于 TCP 族（tcp/tcp4/tcp6）。
func IsTCP(network string) bool {
	return slices.Contains(tcpNetworks, network)
}

// IsUDP 判断 network 是否属于 UDP 族（udp/udp4/udp6）。
func IsUDP(network string) bool {
	return slices.Contains(udpNetworks, network)
}

// CheckNetwork 校验 -Network 的取值；allowUDP 为 false 时只接受 TCP 族。
func CheckNetwork(network string, allowUDP bool) error {
	if IsTCP(network) || (allowUDP && IsUDP(network)) {
		return nil
	}
	if allowUDP {
		return fmt.Errorf("网络地址类型 %q 是未知的，目前仅支持 tcp/tcp4/tcp6 或 udp/udp4/udp6", network)
	}
	return fmt.Errorf("网络地址类型 %q 是未知的，目前仅支持 tcp/tcp4/tcp6", network)
}

// ResolveAddr 解析"host:port"形式的对端地址（-ARemote/-BRemote/-ToRemote/-Listen）。
//
// 返回的 net.Addr 类型与 network 严格匹配：TCP 族给 *net.TCPAddr，UDP 族给 *net.UDPAddr。
// 这一点必须保证——net.Dialer 取 LocalAddr 时按远端类型做断言，
// udp 远端配 *net.TCPAddr 源地址会被当成"没设置"静默丢弃。
func ResolveAddr(network, addr string) (net.Addr, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, errors.New("地址不能为空")
	}
	switch {
	case IsTCP(network):
		return net.ResolveTCPAddr(network, addr)
	case IsUDP(network):
		return net.ResolveUDPAddr(network, addr)
	default:
		return nil, fmt.Errorf("网络地址类型 %q 是未知的", network)
	}
}

// ResolveLocalAddr 解析"拨号时使用的本地源地址"（-ALocal/-BLocal/-FromLocal）。
//
// 支持三种写法：
//
//	""                       交给内核选择源地址（返回 nil）；
//	"192.0.2.10"、"[::1]"    只指定源 IP，端口用临时端口；
//	"192.0.2.10:0"           同时指定源 IP 与源端口。
//
// 非空但不是合法 IP 的输入一律报错：旧版本 net.ParseIP 失败后拿到 nil，
// 等价于 0.0.0.0 静默放行，用户以为绑定了源地址其实没有。
func ResolveLocalAddr(network, addr string) (net.Addr, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return nil, nil
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		// 没写端口：按纯 IP 处理（同时容忍裸写的 "[::1]"）。
		host = strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]")
		port = "0"
	}
	if !isIPLiteral(host) {
		return nil, fmt.Errorf("本地地址 %q 不是合法的 IP 或 IP:port", addr)
	}
	if port == "" {
		port = "0"
	}
	return ResolveAddr(network, net.JoinHostPort(host, port))
}

// isIPLiteral 判断 host 是否是可带 zone 的 IP 字面量（如 "fe80::1%eth0"）。
func isIPLiteral(host string) bool {
	if i := strings.LastIndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	return net.ParseIP(host) != nil
}
