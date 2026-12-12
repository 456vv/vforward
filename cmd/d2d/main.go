package main

import (
	"flag"
	"log"

	"github.com/456vv/vforward/v2"
	"github.com/456vv/vforward/v2/cmd/internal/cli"
)

const usageExample = `  # TCP 双向桥接：A 端 1.2.3.4:5001 与 B 端 5.6.7.8:5002 互相对接
  d2d -ARemote 1.2.3.4:5001 -BRemote 5.6.7.8:5002

  # UDP + 应用层校验，每个方向最多 20 对连接
  d2d -Network udp -ARemote 1.2.3.4:5001 -AVerify 'ping|pong' \
      -BRemote 5.6.7.8:5002 -BVerify 'ping|pong' -MaxConn 20`

var (
	fNetwork = flag.String("Network", "tcp", "网络地址类型：tcp/tcp4/tcp6 或 udp/udp4/udp6")

	fARemote = flag.String("ARemote", "", "A 端远程地址，格式 host:port（必填）")
	fALocal  = flag.String("ALocal", "0.0.0.0", "A 端发起连接用的本地源地址，格式 IP 或 IP:port；留空交给内核选择")
	fAVerify = flag.String("AVerify", "", `A 端应用层校验串，格式 "发送|期望"，两端需配对填写`)

	fBRemote = flag.String("BRemote", "", "B 端远程地址，格式 host:port（必填）")
	fBLocal  = flag.String("BLocal", "0.0.0.0", "B 端发起连接用的本地源地址，格式 IP 或 IP:port；留空交给内核选择")
	fBVerify = flag.String("BVerify", "", `B 端应用层校验串，格式 "发送|期望"，两端需配对填写`)
)

var (
	fTryTime     = flag.String("TryTime", "500ms", "拨号失败后的重试间隔；0 表示使用默认 200ms")
	fTimeout     = flag.String("Timeout", "5s", "单次拨号（建立连接）超时")
	fVerifyTime  = flag.String("VerifyTimeout", "10s", "应用层校验握手超时；0 或负数使用默认 10s")
	fMaxConn     = flag.Int("MaxConn", 10, "每个方向的连接池上限，活跃配对最多 MaxConn 对（必须大于 0）")
	fIdleConn    = flag.Int("IdleConn", 0, "每个方向期望维持的空闲连接数；0 时仍会保活 1 条用于快速配对")
	fIdleTimeout = flag.String("IdleTimeout", "10s", "空闲连接超时；0 表示不超时")
	fBufSize     = flag.Int("BufSize", 0, "交换数据缓冲区大小（字节）；0 表示使用库默认的 64KB")
)

func main() {
	if !cli.ParseFlags(usageExample) {
		return
	}
	run()
}

func run() {
	if *fARemote == "" || *fBRemote == "" {
		cli.Fatalf("d2d: 地址未填，-ARemote %q, -BRemote %q", *fARemote, *fBRemote)
	}
	cli.Check(cli.CheckNetwork(*fNetwork, true), "d2d: 网络类型不合法")
	if *fMaxConn <= 0 {
		cli.Fatalf("d2d: -MaxConn 必须大于 0（当前 %d）：它同时是每方向连接池上限和最活跃配对数", *fMaxConn)
	}
	if *fIdleConn < 0 {
		cli.Fatalf("d2d: -IdleConn 不能为负数（当前 %d）", *fIdleConn)
	}

	// 远程地址与源地址都必须按 -Network 生成同一族的类型：
	// net.Dialer 的 LocalAddr 按远端类型断言取值，类型不匹配会被静默丢弃。
	aRemote, err := cli.ResolveAddr(*fNetwork, *fARemote)
	cli.Check(err, "d2d: -ARemote 解析失败")
	aLocal, err := cli.ResolveLocalAddr(*fNetwork, *fALocal)
	cli.Check(err, "d2d: -ALocal 解析失败")
	bRemote, err := cli.ResolveAddr(*fNetwork, *fBRemote)
	cli.Check(err, "d2d: -BRemote 解析失败")
	bLocal, err := cli.ResolveLocalAddr(*fNetwork, *fBLocal)
	cli.Check(err, "d2d: -BLocal 解析失败")

	verifyTimeout := cli.DurationNonNegative("VerifyTimeout", *fVerifyTime)

	dd := vforward.D2D{
		BufSize:     *fBufSize,
		TryTime:     cli.DurationNonNegative("TryTime", *fTryTime),
		DialTimeout: cli.DurationNonNegative("Timeout", *fTimeout),
		MaxConn:     *fMaxConn,
		IdleConn:    *fIdleConn,
		IdleTimeout: cli.DurationNonNegative("IdleTimeout", *fIdleTimeout),
	}

	dds, err := dd.New(
		&vforward.Option{
			Local:  aLocal,
			Remote: aRemote,
			Verify: cli.Verifier(*fAVerify, verifyTimeout),
		},
		&vforward.Option{
			Local:  bLocal,
			Remote: bRemote,
			Verify: cli.Verifier(*fBVerify, verifyTimeout),
		},
	)
	cli.Check(err, "d2d: 创建失败")
	defer func() { _ = dds.Close() }()

	// dd 是按值传给 New 的，日志里的生效值需要自己折算。
	bufSize := dd.BufSize
	if bufSize <= 0 {
		bufSize = vforward.DefaultReadBufSize
	}
	idleConn := dd.IdleConn
	if dd.MaxConn > 0 && idleConn > dd.MaxConn {
		idleConn = dd.MaxConn // 库内部会把 IdleConn 夹到 MaxConn 以内，日志对齐真实值
	}
	log.Printf("d2d 已启动：%s %s -> %s | %s -> %s，MaxConn=%d IdleConn=%d IdleTimeout=%s BufSize=%d",
		*fNetwork,
		cli.AddrString(aLocal), cli.AddrString(aRemote),
		cli.AddrString(bLocal), cli.AddrString(bRemote),
		dd.MaxConn, idleConn, dd.IdleTimeout, bufSize)

	if err := cli.Run(dds.StartContext); err != nil {
		cli.Fatalf("d2d: 异常退出：%v", err)
	}
	log.Println("d2d 已退出")
}
