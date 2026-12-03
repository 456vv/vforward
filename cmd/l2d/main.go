package main

import (
	"flag"
	"log"

	"github.com/456vv/vforward/v2"
	"github.com/456vv/vforward/v2/cmd/internal/cli"
)

const usageExample = `  # 把本机 0.0.0.0:8443 转发到 22.23.24.25:234
  l2d -Listen 0.0.0.0:8443 -ToRemote 22.23.24.25:234

  # UDP 转发 + 校验 + 源地址绑定
  l2d -Network udp -Listen 0.0.0.0:8443 -ToRemote 22.23.24.25:234 \
      -FromLocal 192.0.2.10 -BVerify 'ping|pong'`

var (
	fNetwork = flag.String("Network", "tcp", "网络地址类型：tcp/tcp4/tcp6 或 udp/udp4/udp6")

	fListen  = flag.String("Listen", "", "本地监听地址，格式 host:port（必填）")
	fAVerify = flag.String("AVerify", "", `监听端的应用层校验串，格式 "发送|期望"（仅 TCP 模式生效）`)

	fFromLocal = flag.String("FromLocal", "0.0.0.0", "转发出去时使用的本地源地址，格式 IP 或 IP:port；留空交给内核选择")
	fToRemote  = flag.String("ToRemote", "", "转发目标地址，格式 host:port（必填）")
	fBVerify   = flag.String("BVerify", "", `转发端的应用层校验串，格式 "发送|期望"`)
)

var (
	fTryTime     = flag.String("TryTime", "500ms", "拨号失败后的重试间隔；0 表示使用默认 200ms")
	fTimeout     = flag.String("Timeout", "5s", "单次拨号（建立连接）超时")
	fVerifyTime  = flag.String("VerifyTimeout", "10s", "应用层校验握手超时；0 或负数使用默认 10s")
	fMaxConn     = flag.Int("MaxConn", 0, "连接上限：TCP 为活跃会话数，UDP 为会话数且与 BufSize 共同决定内存上界；0 表示 TCP 不限、UDP 按 32MB 预算自动推导")
	fIdleConn    = flag.Int("IdleConn", 0, "连接池预热的空闲连接数；0 表示不预热（预热连接在对端看来就是一条真实会话）")
	fIdleTimeout = flag.String("IdleTimeout", "10s", "空闲连接超时；0 表示使用默认值")
	fBufSize     = flag.Int("BufSize", 0, "交换数据缓冲区大小（字节）；0 表示使用库默认的 64KB")
)

func main() {
	if !cli.ParseFlags(usageExample) {
		return
	}
	run()
}

func run() {
	if *fListen == "" || *fToRemote == "" {
		cli.Fatalf("l2d: 地址未填，-Listen %q, -ToRemote %q", *fListen, *fToRemote)
	}
	cli.Check(cli.CheckNetwork(*fNetwork, true), "l2d: 网络类型不合法")
	if *fMaxConn < 0 {
		cli.Fatalf("l2d: -MaxConn 不能为负数（当前 %d）；0 表示不限", *fMaxConn)
	}
	if *fIdleConn < 0 {
		cli.Fatalf("l2d: -IdleConn 不能为负数（当前 %d）", *fIdleConn)
	}
	if cli.IsUDP(*fNetwork) && *fAVerify != "" {
		// 库里 UDP 分支不做 A 侧校验，别让用户以为它生效了。
		log.Printf("l2d: 注意 -AVerify 只在 TCP 模式下生效，当前 -Network %s 会忽略它", *fNetwork)
	}

	listenAddr, err := cli.ResolveAddr(*fNetwork, *fListen)
	cli.Check(err, "l2d: -Listen 解析失败")
	toRemote, err := cli.ResolveAddr(*fNetwork, *fToRemote)
	cli.Check(err, "l2d: -ToRemote 解析失败")
	fromLocal, err := cli.ResolveLocalAddr(*fNetwork, *fFromLocal)
	cli.Check(err, "l2d: -FromLocal 解析失败")

	verifyTimeout := cli.DurationNonNegative("VerifyTimeout", *fVerifyTime)

	ld := vforward.L2D{
		BufSize:     *fBufSize,
		TryTime:     cli.DurationNonNegative("TryTime", *fTryTime),
		DialTimeout: cli.DurationNonNegative("Timeout", *fTimeout),
		MaxConn:     *fMaxConn,
		IdleConn:    *fIdleConn,
		IdleTimeout: cli.DurationNonNegative("IdleTimeout", *fIdleTimeout),
	}

	opts := vforward.Option{
		Local:  listenAddr,
		Verify: cli.Verifier(*fAVerify, verifyTimeout),
	}
	optd := vforward.Option{
		Local:  fromLocal,
		Remote: toRemote,
		Verify: cli.Verifier(*fBVerify, verifyTimeout),
	}

	lds, err := ld.New(&opts, &optd)
	cli.Check(err, "l2d: 创建失败")
	defer func() { _ = lds.Close() }()

	log.Printf("l2d 已启动：%s 监听 %s -> 转发 %s（源地址 %s），MaxConn=%d IdleConn=%d IdleTimeout=%s",
		*fNetwork,
		cli.AddrString(listenAddr), cli.AddrString(toRemote), cli.AddrString(fromLocal),
		ld.MaxConn, ld.IdleConn, ld.IdleTimeout)

	if err := cli.Run(lds.StartContext); err != nil {
		cli.Fatalf("l2d: 异常退出：%v", err)
	}
	log.Println("l2d 已退出")
}
