package main

import (
	"flag"
	"log"

	"github.com/456vv/vforward/v2"
	"github.com/456vv/vforward/v2/cmd/internal/cli"
)

const usageExample = `  # 把 12.13.14.15:123 与 22.23.24.25:234 两端的客户端两两对接
  l2l -ALocal 12.13.14.15:123 -BLocal 22.23.24.25:234 -AVerify 'ping|pong'`

var (
	fNetwork = flag.String("Network", "tcp", "网络地址类型，仅支持：tcp/tcp4/tcp6")

	fALocal  = flag.String("ALocal", "", "A 端本地监听地址，格式 host:port（必填）")
	fAVerify = flag.String("AVerify", "", `A 的验证字符串，桥接后客户端发来的验证数据头，格式 "发送|期望"`)
	fBLocal  = flag.String("BLocal", "", "B 端本地监听地址，格式 host:port（必填）")
	fBVerify = flag.String("BVerify", "", `B 的验证字符串，桥接后客户端发来的验证数据头，格式 "发送|期望"`)
)

var (
	fMaxConn     = flag.Int("MaxConn", 0, "单侧连接数量上限（活跃配对 + 该侧空闲 + 该侧在途 Accept）；A、B 两侧各自独立计数，0 表示不限")
	fIdleConn    = flag.Int("IdleConn", 0, "连接池预热的空闲连接数；0 表示不预热")
	fIdleTimeout = flag.String("IdleTimeout", "10s", "空闲连接超时；0 表示不超时")
	fVerifyTime  = flag.String("VerifyTimeout", "10s", "应用层校验握手超时；0 或负数使用默认 10s")
	fBufSize     = flag.Int("BufSize", 0, "交换数据缓冲区大小（字节）；0 表示使用库默认的 64KB")
)

func main() {
	if !cli.ParseFlags(usageExample) {
		return
	}
	run()
}

func run() {
	if *fALocal == "" || *fBLocal == "" {
		cli.Fatalf("l2l: 地址未填，-ALocal %q, -BLocal %q", *fALocal, *fBLocal)
	}
	cli.Check(cli.CheckNetwork(*fNetwork, false), "l2l: 网络类型不合法")
	if *fMaxConn < 0 {
		cli.Fatalf("l2l: -MaxConn 不能为负数（当前 %d）；0 表示不限", *fMaxConn)
	}
	if *fIdleConn < 0 {
		cli.Fatalf("l2l: -IdleConn 不能为负数（当前 %d）", *fIdleConn)
	}

	aAddr, err := cli.ResolveAddr(*fNetwork, *fALocal)
	cli.Check(err, "l2l: -ALocal 解析失败")
	bAddr, err := cli.ResolveAddr(*fNetwork, *fBLocal)
	cli.Check(err, "l2l: -BLocal 解析失败")

	verifyTimeout := cli.DurationNonNegative("VerifyTimeout", *fVerifyTime)

	ll := vforward.L2L{
		BufSize:     *fBufSize,
		MaxConn:     *fMaxConn,
		IdleConn:    *fIdleConn,
		IdleTimeout: cli.DurationNonNegative("IdleTimeout", *fIdleTimeout),
	}

	lls, err := ll.New(
		&vforward.Option{Local: aAddr, Verify: cli.Verifier(*fAVerify, verifyTimeout)},
		&vforward.Option{Local: bAddr, Verify: cli.Verifier(*fBVerify, verifyTimeout)},
	)
	cli.Check(err, "l2l: 创建失败")
	defer func() { _ = lls.Close() }()

	log.Printf("l2l 已启动：%s 监听 %s <-> %s，MaxConn=%d IdleConn=%d IdleTimeout=%s",
		*fNetwork, cli.AddrString(aAddr), cli.AddrString(bAddr),
		ll.MaxConn, ll.IdleConn, ll.IdleTimeout)

	if err := cli.Run(lls.StartContext); err != nil {
		cli.Fatalf("l2l: 异常退出：%v", err)
	}
	log.Println("l2l 已退出")
}
