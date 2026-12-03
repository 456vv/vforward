package cli

import (
	"net"
	"testing"
)

// TestResolveLocalAddrType 锁住"UDP 必须得到 *net.UDPAddr"：
// net.Dialer 按远端类型断言 LocalAddr，类型不对会被静默丢弃，
// 这正是旧 CLI 里 -ALocal / -FromLocal 在 UDP 下失效的原因。
func TestResolveLocalAddrType(t *testing.T) {
	addr, err := ResolveLocalAddr("udp", "0.0.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := addr.(*net.UDPAddr); !ok {
		t.Fatalf("udp 应返回 *net.UDPAddr，实得 %T", addr)
	}

	addr, err = ResolveLocalAddr("tcp", "127.0.0.1:1234")
	if err != nil {
		t.Fatal(err)
	}
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		t.Fatalf("tcp 应返回 *net.TCPAddr，实得 %T", addr)
	}
	if tcp.Port != 1234 || !tcp.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("解析结果不对：%v", tcp)
	}

	// 空串表示交给内核选择，必须是 nil interface（不能是 typed nil）。
	if addr, err := ResolveLocalAddr("tcp", ""); err != nil || addr != nil {
		t.Fatalf("空地址应返回 (nil, nil)，实得 (%v, %v)", addr, err)
	}

	// 写错的 IP 必须报错，而不是静默退化成 0.0.0.0。
	if _, err := ResolveLocalAddr("tcp", "192.0.2.300"); err == nil {
		t.Fatal("非法 IP 应当报错")
	}
}

func TestResolveAddrRejectsMissingPort(t *testing.T) {
	if _, err := ResolveAddr("tcp", "1.2.3.4"); err == nil {
		t.Fatal("缺少端口应当报错")
	}
	if _, err := ResolveAddr("udp", "1.2.3.4:53"); err != nil {
		t.Fatal(err)
	}
}

func TestCheckNetwork(t *testing.T) {
	for _, n := range []string{"tcp", "tcp4", "tcp6"} {
		if err := CheckNetwork(n, false); err != nil {
			t.Errorf("%q 应当被接受：%v", n, err)
		}
	}
	for _, n := range []string{"udp", "udp4", "udp6"} {
		if err := CheckNetwork(n, true); err != nil {
			t.Errorf("%q 应当被接受：%v", n, err)
		}
		if err := CheckNetwork(n, false); err == nil {
			t.Errorf("%q 在只允许 TCP 时应当被拒绝", n)
		}
	}
	for _, n := range []string{"", "upd", "unix", "tcpfoo"} {
		if err := CheckNetwork(n, true); err == nil {
			t.Errorf("%q 应当被拒绝", n)
		}
	}
}
