
# vforward

`vforward` 是一个 Go 语言实现的端口转发与反向连接工具，同时提供可嵌入的库 API。它将两条网络连接一对一桥接，支持 TCP 与 UDP（L2L 仅 TCP），适用于内网端口暴露、反向端口映射、两个内网客户端经公网汇合等场景。

vforward 不做多路复用：每条客户端连接对应一条独立的上游连接；连接数、缓冲区与内存占用由 `MaxConn`、`BufSize` 等参数控制。

## 功能特性

- 三种工作模式：D2D 双向拨号桥接、L2D 监听转发、L2L 双端口汇合。
- D2D、L2D 支持 TCP 与 UDP；L2L 仅支持 TCP。
- 连接池：可配置 `MaxConn`、`IdleConn`、`IdleTimeout`，支持空闲连接预热与连接数上限。
- 应用层校验：新连接建立后执行自定义握手，失败即关闭连接。
- 生命周期：`StartContext` 支持取消与恢复，`Close` 最终释放资源；CLI 响应 `SIGINT`/`SIGTERM`。
- 数据复制：双向复制，支持 TCP 半关闭，30 秒宽限后强制收尾。
- 库与 CLI 分离：核心逻辑在根包，`cmd/d2d`、`cmd/l2d`、`cmd/l2l` 是命令行封装。

## 三种模式

| 模式 | 监听端口 | 主动拨号 | 协议 | 典型场景 |
|---|---|---|---|---|
| D2D | 无 | D2D 同时拨 A、B 两端 | TCP/UDP | 内网服务主动外连，由 D2D 在中间配对 |
| L2D | 一个 | 每个客户端连接拨目标 | TCP/UDP | 常规端口转发、暴露内网端口 |
| L2L | 两个 TCP 端口 | 无 | TCP | 两个客户端都主动连公网，汇合后互通 |

### D2D：双向拨号桥接

```text
A 端服务  <------>  D2D  <------>  B 端服务
                  （D2D 主动拨号 A、B）
```

D2D 不开放监听端口，而是主动连接 A、B 两端，把 A 侧的一条连接和 B 侧的一条连接配对，之后在两者之间双向转发。

运行 D2D 的主机必须能访问 A、B 两端。它适合 A 在内网、B 在公网，或两端都不方便接受入站的场景。每建立一对配对，D2D 会占用 A 侧一条连接和 B 侧一条连接；`MaxConn` 限制每侧连接池上限，同时也是最大活跃配对数。

D2D 的 CLI 默认 `MaxConn=10`，启动后会逐步建立最多 10 对连接。对 A、B 两端的服务来说，这些就是真实的客户端连接，请根据对端承载能力设置。

### L2D：监听并转发

```text
客户端  ---->  L2D 监听  ---->  目标服务
        <----              <----
```

L2D 在本机监听 `-Listen`。每个 TCP 客户端连接都会触发一次到 `-ToRemote` 的拨号，然后双向复制数据；UDP 则按客户端源地址建立会话，把该地址的报文转发到目标，并把目标回包发回该客户端地址。

### L2L：双端口汇合

```text
A 客户端  ---->  L2L A 端口  ---+
                               +---> 双向桥接
B 客户端  ---->  L2L B 端口  ---+
```

L2L 在公网主机监听两个 TCP 端口。A 侧客户端连接 A 端口，B 侧客户端连接 B 端口；两边各有一条连接后，L2L 将它们配对并双向复制数据。

L2L 不主动拨号，也不支持 UDP。先连接的一侧会在连接池中等待，超过 `IdleTimeout` 可能被回收。

## 安装

需要 Go 1.25 或更高版本（代码使用 `sync.WaitGroup.Go`）。

```bash
go install github.com/456vv/vforward/v2/cmd/d2d@latest
go install github.com/456vv/vforward/v2/cmd/l2d@latest
go install github.com/456vv/vforward/v2/cmd/l2l@latest
```

或从源码构建：

```bash
git clone https://github.com/456vv/vforward.git
cd vforward

go build -o bin/d2d ./cmd/d2d
go build -o bin/l2d ./cmd/l2d
go build -o bin/l2l ./cmd/l2l
```

## 快速开始

### L2D：端口转发

把本机 `0.0.0.0:8443` 转发到 `22.23.24.25:234`：

```bash
l2d -Listen 0.0.0.0:8443 -ToRemote 22.23.24.25:234
```

UDP 转发：

```bash
l2d -Network udp -Listen 0.0.0.0:8443 -ToRemote 22.23.24.25:234
```

### D2D：反向桥接

假设 A 是内网服务 `10.0.0.10:5001`，B 是公网服务 `203.0.113.10:5002`，D2D 所在主机需同时能访问两者：

```bash
d2d \
  -ARemote 10.0.0.10:5001 \
  -BRemote 203.0.113.10:5002 \
  -MaxConn 10 \
  -IdleConn 2
```

`-MaxConn` 必须大于 0。

### L2L：双端汇合

公网主机：

```bash
l2l -ALocal 0.0.0.0:7001 -BLocal 0.0.0.0:7002
```

A 侧客户端连接 `7001`，B 侧客户端连接 `7002`，两端即可互通。

### 本机验证

L2D 转发 HTTP：

```bash
# 终端 1：目标服务
python3 -m http.server 8000

# 终端 2：转发
l2d -Listen 0.0.0.0:8080 -ToRemote 127.0.0.1:8000

# 终端 3：访问转发端口
curl http://127.0.0.1:8080/
```

L2L 用 `nc` 验证（不同发行版的 `nc` 参数可能不同）：

```bash
# 终端 1
l2l -ALocal 127.0.0.1:7001 -BLocal 127.0.0.1:7002

# 终端 2
nc 127.0.0.1 7001

# 终端 3
nc 127.0.0.1 7002
```

在任一终端输入文字，另一终端会收到。

## 命令行参数

### 地址格式

- `-Listen`、`-ToRemote`、`-ARemote`、`-BRemote` 接受 `host:port`；域名会在启动时解析一次，运行期间不会自动刷新。
- `-ALocal`、`-BLocal`、`-FromLocal` 只接受 IP 或 `IP:port`，不接受域名。
- 监听地址可以省略 IP，例如 `:8443`。
- IPv6 使用 `[::1]:8443` 形式。
- 同一实例的两端应使用相同网络类型。

### d2d

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-Network` | `tcp` | `tcp/tcp4/tcp6` 或 `udp/udp4/udp6` |
| `-ARemote` | 必填 | A 端远程地址，`host:port` |
| `-ALocal` | `0.0.0.0` | A 端拨号源地址，IP 或 `IP:port`；留空由内核选择 |
| `-AVerify` | 空 | A 端校验串，格式 `"发送\|期望"` |
| `-BRemote` | 必填 | B 端远程地址，`host:port` |
| `-BLocal` | `0.0.0.0` | B 端拨号源地址，IP 或 `IP:port`；留空由内核选择 |
| `-BVerify` | 空 | B 端校验串，格式 `"发送\|期望"` |
| `-TryTime` | `500ms` | 拨号失败后的重试间隔；`0` 使用默认 200ms |
| `-Timeout` | `5s` | 单次拨号超时 |
| `-VerifyTimeout` | `10s` | 应用层校验握手超时；`0` 或负数使用默认 10s |
| `-MaxConn` | `10` | 每侧连接池上限与最大活跃配对数，必须大于 0 |
| `-IdleConn` | `0` | 每侧期望维持的空闲连接数；`0` 仍以 1 条为空闲目标 |
| `-IdleTimeout` | `10s` | 空闲连接超时；`0` 表示不超时 |
| `-BufSize` | `0` | 交换缓冲区大小；`0` 使用默认 64KB |

### l2d

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-Network` | `tcp` | `tcp/tcp4/tcp6` 或 `udp/udp4/udp6` |
| `-Listen` | 必填 | 本地监听地址，`host:port` |
| `-AVerify` | 空 | 监听端校验串，格式 `"发送\|期望"`；仅 TCP 模式生效 |
| `-FromLocal` | `0.0.0.0` | 转发拨号使用的源地址，IP 或 `IP:port` |
| `-ToRemote` | 必填 | 转发目标地址，`host:port` |
| `-BVerify` | 空 | 转发端校验串，格式 `"发送\|期望"` |
| `-TryTime` | `500ms` | 池预热/保活拨号失败后的重试间隔；`0` 使用默认 200ms |
| `-Timeout` | `5s` | 单次拨号超时 |
| `-VerifyTimeout` | `10s` | 应用层校验握手超时；`0` 或负数使用默认 10s |
| `-MaxConn` | `0` | TCP 为活跃会话上限；UDP 为会话上限。`0` 时 TCP 不限，UDP 按 32MB 预算自动推导 |
| `-IdleConn` | `0` | 转发侧预热的空闲连接数；`0` 表示不预热 |
| `-IdleTimeout` | `10s` | 空闲超时；`0` 使用默认值（UDP 会话回退 5s） |
| `-BufSize` | `0` | 交换缓冲区大小；`0` 使用默认 64KB |

### l2l

| 参数 | 默认值 | 说明 |
|---|---|---|
| `-Network` | `tcp` | 仅支持 `tcp/tcp4/tcp6` |
| `-ALocal` | 必填 | A 端监听地址，`host:port` |
| `-AVerify` | 空 | A 端校验串，格式 `"发送\|期望"` |
| `-BLocal` | 必填 | B 端监听地址，`host:port` |
| `-BVerify` | 空 | B 端校验串，格式 `"发送\|期望"` |
| `-MaxConn` | `0` | 单侧上限：活跃配对 + 该侧空闲 + 该侧在途 Accept；A、B 两侧独立计数；`0` 不限 |
| `-IdleConn` | `0` | 连接池空闲目标数；`0` 表示不预热 |
| `-IdleTimeout` | `10s` | 空闲连接超时；`0` 表示不超时 |
| `-VerifyTimeout` | `10s` | 应用层校验握手超时；`0` 或负数使用默认 10s |
| `-BufSize` | `0` | 交换缓冲区大小；`0` 使用默认 64KB |

所有命令都支持 `-h` 查看用法。CLI 不接受位置参数；参数错误会打印用法并非零退出。

## Go 库使用

导入包：

```go
import "github.com/456vv/vforward/v2"
```

### Option

| 字段 | 类型 | 说明 |
|---|---|---|
| `Local` | `net.Addr` | 本地地址。L2D 的第一个 Option 表示监听地址；D2D/L2D 的拨号侧表示源地址；L2L 表示监听地址。`nil` 表示由内核选择源地址；监听场景不可为 `nil` |
| `Remote` | `net.Addr` | 拨号目标。D2D 两个 Option 都必填；L2D 第二个 Option 必填；L2L 不使用 |
| `Verify` | `func(net.Conn) bool` | 新连接建立后的校验回调。`nil` 表示不校验；返回 `false` 时连接会被关闭 |

### L2D 示例

```go
package main

import (
	"context"
	"log"
	"net"
	"os/signal"
	"syscall"
	"time"

	"github.com/456vv/vforward/v2"
)

func main() {
	listenAddr, err := net.ResolveTCPAddr("tcp", "0.0.0.0:8443")
	if err != nil {
		log.Fatal(err)
	}
	targetAddr, err := net.ResolveTCPAddr("tcp", "22.23.24.25:234")
	if err != nil {
		log.Fatal(err)
	}

	ld := vforward.L2D{
		BufSize:     64 << 10, // 0 也可，默认 64KB
		TryTime:     500 * time.Millisecond,
		DialTimeout: 5 * time.Second,
		MaxConn:     100, // 0 表示 TCP 不限
		IdleConn:    0,
		IdleTimeout: 10 * time.Second,
	}

	sw, err := ld.New(
		&vforward.Option{Local: listenAddr},
		&vforward.Option{Remote: targetAddr},
	)
	if err != nil {
		log.Fatal(err)
	}
	defer sw.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := sw.StartContext(ctx); err != nil {
		log.Printf("l2d stopped: %v", err)
	}
}
```

UDP 只需替换地址解析方式：

```go
listenAddr, _ := net.ResolveUDPAddr("udp", "0.0.0.0:8443")
targetAddr, _ := net.ResolveUDPAddr("udp", "22.23.24.25:234")
```

### D2D 示例

```go
aRemote, _ := net.ResolveTCPAddr("tcp", "10.0.0.10:5001")
bRemote, _ := net.ResolveTCPAddr("tcp", "203.0.113.10:5002")

dd := vforward.D2D{
	MaxConn:     10,
	IdleConn:    2,
	DialTimeout: 5 * time.Second,
	IdleTimeout: 10 * time.Second,
}

sw, err := dd.New(
	&vforward.Option{Remote: aRemote},
	&vforward.Option{Remote: bRemote},
)
if err != nil {
	log.Fatal(err)
}
defer sw.Close()

// 后续与 L2D 示例相同：sw.StartContext(ctx)
```

### L2L 示例

```go
aLocal, _ := net.ResolveTCPAddr("tcp", "0.0.0.0:7001")
bLocal, _ := net.ResolveTCPAddr("tcp", "0.0.0.0:7002")

ll := vforward.L2L{
	MaxConn:     100,
	IdleTimeout: 10 * time.Second,
}

sw, err := ll.New(
	&vforward.Option{Local: aLocal},
	&vforward.Option{Local: bLocal},
)
if err != nil {
	log.Fatal(err)
}
defer sw.Close()

// 后续与 L2D 示例相同：sw.StartContext(ctx)
```

### 应用层校验

`Verify` 回调在新建连接上执行。库层不提供内建超时，回调需要自行设置 deadline：

```go
func verifier(send, want []byte, timeout time.Duration) func(net.Conn) bool {
	return func(c net.Conn) bool {
		if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
			return false
		}
		defer func() { _ = c.SetDeadline(time.Time{}) }()

		if len(send) > 0 {
			if _, err := c.Write(send); err != nil {
				return false
			}
		}
		if len(want) == 0 {
			return true
		}

		got := make([]byte, len(want))
		if _, err := io.ReadFull(c, got); err != nil {
			return false
		}
		return bytes.Equal(got, want)
	}
}
```

使用：

```go
&vforward.Option{
	Remote: targetAddr,
	Verify: verifier([]byte("ping"), []byte("pong"), 10*time.Second),
}
```

CLI 的 `-AVerify`、`-BVerify` 使用相同语义：

- 格式为 `发送|期望`。
- 调用校验时，本端先发送 `|` 左侧字节（若有），再读取恰好 `|` 右侧长度的字节并比较（若有）。
- 只想发送、不校验回执：写 `ping` 或 `ping|`。
- 只想校验对方回执：写 `|pong`。
- 两端都启用校验时，应使用互补的校验串，例如一端 `ping|pong`，另一端 `pong|ping`。
- CLI 无法表达包含 `|` 的校验数据；如有需要，请使用库自定义 `Verify`。

## 导出 API 速查

### 常量

```go
const DefaultReadBufSize = 64 << 10
```

`BufSize <= 0` 时使用该值。

### 构造函数

| 类型 | 构造函数 |
|---|---|
| D2D | `func (T D2D) New(a, b *Option) (*D2DSwap, error)` |
| L2D | `func (T L2D) New(a, b *Option) (*L2DSwap, error)` |
| L2L | `func (T L2L) New(a, b *Option) (*L2LSwap, error)` |

`New` 只创建对象并完成配置校验，不启动转发。L2D 和 L2L 会在 `New` 阶段绑定监听端口；端口被占用或地址非法会在此返回错误。D2D 不监听端口，也不在 `New` 阶段拨号。

### 公共方法

| 方法 | 说明 |
|---|---|
| `Start() error` | 等价于 `StartContext(context.Background())` |
| `StartContext(parent context.Context) error` | 启动服务并阻塞，直到 ctx 取消、`Close` 或发生错误 |
| `Close() error` | 关闭监听、连接池和所有活跃连接；幂等 |
| `ConnNum() int` | 当前活跃会话/配对数；不包含空闲池连接 |

### D2D 配置字段

| 字段 | 类型 | 说明 |
|---|---|---|
| `BufSize` | `int` | 每个方向的交换缓冲区大小；`<=0` 使用 64KB |
| `TryTime` | `time.Duration` | 拨号失败后的重试间隔；`<=0` 使用 200ms |
| `DialTimeout` | `time.Duration` | 单次拨号超时；`0` 使用 30s，负数报错 |
| `MaxConn` | `int` | 必填且大于 0；每侧连接池上限，也是最大活跃配对数 |
| `IdleConn` | `int` | 每侧期望维持的空闲连接数；`0` 时仍以 1 条为空闲目标；大于 `MaxConn` 会被夹到 `MaxConn` |
| `IdleTimeout` | `time.Duration` | 池空闲连接超时；`0` 表示不超时，负数报错 |

### L2D 配置字段

| 字段 | 类型 | 说明 |
|---|---|---|
| `BufSize` | `int` | 每个方向的交换缓冲区大小；`<=0` 使用 64KB |
| `TryTime` | `time.Duration` | 池预热/保活拨号失败后的重试间隔；`<=0` 使用 200ms |
| `DialTimeout` | `time.Duration` | 单次拨号超时；`0` 使用 30s，负数报错 |
| `MaxConn` | `int` | TCP 活跃会话上限；UDP 会话上限。`0` 时 TCP 不限，UDP 按 32MB 预算自动推导 |
| `IdleConn` | `int` | 转发侧空闲连接目标；`0` 表示不预热 |
| `IdleTimeout` | `time.Duration` | TCP 池空闲超时，或 UDP 会话读空闲超时；`0` 使用默认值（UDP 回退 5s），负数报错 |

L2D 的 UDP 会话上限自动推导公式为：

```text
limit = min(max(32MB / BufSize, 1), 4096)
```

`BufSize=64KB` 时约为 512 个会话；`BufSize` 越小，上限越高，但最多 4096。

### L2L 配置字段

| 字段 | 类型 | 说明 |
|---|---|---|
| `BufSize` | `int` | 每个方向的交换缓冲区大小；`<=0` 使用 64KB |
| `MaxConn` | `int` | 单侧上限：活跃配对 + 该侧空闲 + 该侧在途 Accept；A、B 两侧独立计数；`0` 不限 |
| `IdleConn` | `int` | 连接池空闲目标数；`0` 表示不预热；L2L 不主动拨号，通常无需调整 |
| `IdleTimeout` | `time.Duration` | 等待配对连接的空闲超时；`0` 表示不超时，负数报错 |

L2L 的 `Option.Remote` 不参与工作，只需要提供 `Local` 和可选的 `Verify`。

## 行为与语义

### 启动与停止

- `New` 完成配置校验；L2D/L2L 会立即绑定监听端口，D2D 不监听。
- `StartContext` 是阻塞调用，负责接受连接、配对连接或维持空闲连接。
- `StartContext` 的 ctx 取消是“暂停”：
  - L2D/L2L 的监听端口保持打开，已建立的转发连接继续运行。
  - 再次调用 `StartContext` 可以恢复接受和配对。
  - D2D 停止保活和配对，已有配对继续运行。
- `Close` 是最终关闭：关闭监听、连接池和所有活跃连接，之后不能再次启动，需要重新 `New`。
- `StartContext` 返回后，`ConnNum()` 可能仍大于 0，因为已有连接还在转发；`Close` 才会全部断开。
- 重复并发调用 `StartContext` 会返回错误。

### 连接数与限制

- `ConnNum()` 统计当前活跃的转发会话或配对数，不统计空闲池连接。
- D2D：统计活跃配对数，包含正在建立中的配对。
- L2D：统计活跃 TCP 转发会话和 UDP 会话。
- L2L：统计活跃配对数，不统计等待配对的空闲连接。
- L2D 的 TCP `MaxConn` 打满后，新客户端连接会被立即关闭。
- L2L 的某侧 `MaxConn` 打满后，该侧新连接会被立即关闭；A、B 两侧分别计算。
- L2D 的 UDP 会话数达到上限后，新客户端地址的报文会被丢弃。

### 空闲连接与超时

- `IdleConn` 用于预热或维持空闲连接。对目标服务来说，这些就是真实的连接。
- L2D 的 `IdleConn=0` 表示不预热，客户端连接到达时才拨号。
- D2D 的 `IdleConn=0` 仍会以 1 条空闲连接为目标，用于快速配对；因此 D2D 无法完全避免对端看到空闲连接。
- `IdleTimeout` 只作用于连接池中的空闲连接；已经建立的 TCP 转发会话不会因为长时间无数据而被断开。
- L2D 的 UDP 会话会在上游超过 `IdleTimeout` 没有回包时回收；客户端再次发包会重新建立会话。
- L2L 先连接的一侧会在池中等待；超过 `IdleTimeout` 仍未等到另一侧时可能被回收。
- L2D 的 `TryTime` 只用于池预热/保活拨号的重试；按需转发时如果拨号失败，本次客户端会话会直接结束，不会按 `TryTime` 重试。

### 应用层校验

- `Verify` 只在新建立连接时执行；连接池复用的连接不会重复校验。
- 校验失败时连接会被关闭：
  - D2D 的保活拨号会按 `TryTime` 重试。
  - L2D 的按需转发会结束本次客户端会话。
  - L2L 会关闭该客户端连接。
- `Verify` 可能被多个协程并发调用，回调需要并发安全。
- 校验只是明文握手，不是加密、身份认证或防重放机制。

### 数据复制与半关闭

- 每条配对独立双向复制，不做多路复用。
- TCP 连接启用 KeepAlive（30 秒）和 `NoDelay`。
- 一侧关闭写方向后，另一方向最多保留 30 秒宽限期用于发送剩余数据，之后强制关闭两端。
- UDP 不保证可靠传输；缓冲区不足时，L2D 会丢弃超过 `BufSize` 的报文，D2D 下也建议将 `BufSize` 设置为不小于业务最大报文。

### 资源占用

- 每个活跃 TCP 会话/配对约占 2 个 `BufSize` 的复制缓冲区（两个方向）。
- L2D 的 UDP 会话还会缓存建立连接期间的在途报文；同一客户端地址在会话建立前最多排队 64 个报文，超出丢弃。
- L2D 的 UDP 32MB 预算用于估算会话缓冲上界，不包含 Go 运行时、连接对象和排队报文的全部开销。
- `MaxConn` 与 `BufSize` 共同决定内存上界；生产环境建议显式设置，不要长期使用 `MaxConn=0`。

## 注意事项

- D2D 的 `MaxConn` 必须大于 0；L2D/L2L 的 `MaxConn=0` 表示不限（L2D UDP 会自动推导），公网部署时建议设置明确上限。
- D2D 会主动建立并维持最多 `MaxConn` 对连接，对 A、B 两端服务表现为多条真实连接。若目标服务对连接数敏感，请调小 `MaxConn`。
- `IdleConn` 预热的连接会出现在目标服务的连接列表中，可能触发目标服务的空闲超时、认证或计费逻辑；不需要预热时保持 `0`。
- L2D 的 `-AVerify` 仅在 TCP 模式生效；UDP 模式下请使用 `-BVerify` 校验上游。
- `Verify` 是明文握手，不能替代 TLS、VPN 或访问控制。不要把无限制的 L2D/L2L 直接暴露在公网；至少配合防火墙白名单、`MaxConn` 和校验使用。
- L2L 仅支持 TCP，并且 A、B 两个监听地址不能相同。
- L2D 的 UDP 转发会丢弃超过 `BufSize` 的报文；请根据业务最大 UDP 报文设置 `BufSize`。
- `StartContext` 取消后监听端口仍然打开；要彻底停止监听和断开所有连接，请调用 `Close`。
- 域名地址在启动时解析一次；长时间运行不会自动感知 DNS 变化。
- `Verify` 回调必须自行设置超时；否则可能阻塞接受或配对流程。
- 同一实例的两端应使用相同网络类型；混用 TCP 与 UDP 没有实际意义。

## 常见问题

**L2L 两端都连接了，但没有数据？**

确认两端连接的是不同的监听端口，并且都保持在连接状态。先连接的一侧可能因为超过 `IdleTimeout` 被回收；可以调大 `IdleTimeout` 后重试。

**为什么 D2D 一启动，目标服务就看到多条连接？**

D2D 会维持最多 `MaxConn` 对连接，默认是 10。调小 `-MaxConn` 可以减少对端看到的连接数。

**为什么设置了 `IdleConn=0`，目标服务仍能看到空闲连接？**

D2D 为了保证快速配对，即使 `IdleConn=0` 也会以 1 条空闲连接为目标。L2D 在 `IdleConn=0` 时不会主动预热。

**UDP 大报文丢失怎么办？**

增大 `BufSize`，使其不小于业务最大 UDP 报文；同时检查 `MaxConn` 是否已打满，以及会话是否因空闲超时被回收。

**为什么 `StartContext` 返回后端口还在监听？**

ctx 取消表示暂停，不是关闭。调用 `Close` 才会释放监听端口并断开所有连接。

## 目录结构

```text
vforward/
├── cmd/
│   ├── d2d/              # D2D 命令行
│   ├── l2d/              # L2D 命令行
│   ├── l2l/              # L2L 命令行
│   └── internal/cli/     # 参数解析、地址解析、校验辅助
├── d2d.go                # D2D 实现
├── l2d.go                # L2D 实现
├── l2l.go                # L2L 实现
├── forward.go            # Option、缓冲区、监听
├── helper.go             # 通用复制、校验、连接池辅助
└── udpmsg_*.go           # 平台相关 UDP 截断检测
```

## 依赖

主要依赖：

- `github.com/456vv/vconnpool/v3`
- `github.com/456vv/vconn/v2`
- `github.com/libp2p/go-reuseport`

由 Go modules 自动管理。