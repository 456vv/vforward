// Package cli 收拢 cmd/d2d、cmd/l2d、cmd/l2l 三个入口共用的命令行设施：
// 参数解析与校验、应用层校验握手、监听/拨号地址解析、日志格式、退出码与生命周期。
//
// 设计取舍：这是 internal 包，只服务本仓库的 cmd/*，因此解析/校验失败一律
// 直接以退出码 1 结束进程（等价于 flag.ExitOnError 的语义），
// main 里不需要为每个参数重复写 if err != nil。
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
)

// SetupLog 统一日志格式：时间戳（含微秒）+ 短文件名，全部走 stderr。
func SetupLog() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds | log.Lshortfile)
}

// Fatalf 打印一条错误日志并以退出码 1 结束进程。
func Fatalf(format string, args ...any) {
	log.Fatalf("vforward: "+format, args...)
}

// Check 在 err 非空时打印错误并以退出码 1 结束进程；err 为 nil 时零开销。
func Check(err error, format string, args ...any) {
	if err == nil {
		return
	}
	Fatalf("%s：%v", fmt.Sprintf(format, args...), err)
}

// ParseFlags 负责三个入口共用的启动仪式：
// 安装带示例的 usage、解析参数、配置日志、拒绝位置参数。
// 返回 false 表示 main 应当直接返回（例如用户只想要帮助）。
func ParseFlags(example string) bool {
	flag.Usage = UsageWithExample(flag.CommandLine, example)
	flag.Parse()
	SetupLog()

	if flag.NFlag() == 0 && flag.NArg() == 0 {
		flag.Usage()
		return false
	}
	if flag.NArg() > 0 {
		flag.Usage()
		Fatalf("不支持位置参数：%v", flag.Args())
	}
	return true
}

// UsageWithExample 生成"示例 + 参数默认值"的 usage 函数。
func UsageWithExample(fs *flag.FlagSet, example string) func() {
	return func() {
		out := fs.Output()
		fmt.Fprintf(out, "用法示例：\n%s\n\n参数：\n", example)
		fs.PrintDefaults()
	}
}

// Run 用"收到 SIGINT/SIGTERM 即取消"的 context 运行一个长期服务。
// 正常取消（含 context.Canceled/DeadlineExceeded）折算成 nil：
// 只有真正的异常才需要调用方以非零码退出。
func Run(start func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := start(ctx)
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return nil
	}
	return err
}

// AddrString 把 net.Addr 渲染成日志友好的字符串；nil 表示交给内核选择。
func AddrString(a net.Addr) string {
	if a == nil {
		return "auto"
	}
	return a.String()
}
