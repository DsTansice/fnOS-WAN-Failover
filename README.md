# fnOS-WAN-Failover

**多出口优先级故障转移与智能路由守护套件**，面向飞牛 OS / fnOS。一个 Go 服务进程同时提供轻量 Web 管理页面、线路探测、默认路由调度和企业微信/飞书告警。前端 HTML 使用 Go `embed` 编译进单一二进制；服务依赖 Linux 的 `iproute2` 和 `ping`，无需额外 Nginx。

项目主页：[https://github.com/DsTansice/fnOS-WAN-Failover](https://github.com/DsTansice/fnOS-WAN-Failover)  
维护者：**DsTansice**

> **路由变更警告：**服务以 root 权限运行。首次启动会只读发现当前 IPv4 默认出口，不改动系统路由；请在网页核对线路后，再明确启用路由管理。启用后错误配置可能中断 NAS、Docker 出站网络和远程管理。首次测试时请保留本地控制台或带外访问。

## 多出口调度原理

- 配置 `wans` 列表，支持添加、移除、启用/禁用及调整线路顺序；每条线路包含名称、网卡、网关、唯一优先级、探测模式、协议和目标。优先级数值越小越优先；目前最多支持 32 条线路。
- 首次创建配置时，程序只读执行 `ip -j -4 route show default`，将当前已有网关的默认出口按路由 metric 排序并填入线路列表；线路名使用接口名生成，运营商名称需用户自行填写。没有默认网关的接口不会被猜测为 WAN。
- 首次配置默认为只读模式：守护进程可探测和显示线路状态，但不执行 `ip route`、`ip rule` 或 IPv6 路由修改，也不自动切换。确认接口、网关与优先级后，在网页勾选“启用自动故障转移并允许管理系统路由”并保存，才开始路由管理。
- 启用路由管理后，守护进程并行探测所有已启用线路，并按失败/恢复阈值维护健康状态。每个周期选择**健康且优先级最高**的出口，通过 `ip route replace default via <gateway> dev <interface>` 设置默认路由。当前出口故障后降级到下一条健康线路；更高优先级线路恢复后自动抢占。
- 探测与调度保留连续失败/成功防抖（默认 2 次），避免线路抖动时反复切换。手动探测也会更新健康状态并触发调度；手动切换可指定任一启用线路。
- 可选开启 `sync_ipv6`（默认关闭），IPv6 路由跟随 IPv4 当前出口和同一套健康判定，不进行独立 IPv6 探测。程序从 `ip -6 route show default` 动态读取目标接口的 RA 网关，并以 `metric 5` 添加/更新首选默认路由；不删除 `proto ra` 或其他现有路由。找不到该接口 IPv6 网关时仅记录警告并跳过，不影响 IPv4 切换。
- 启用路由管理后，策略规则继续使用路由表 100，UDP 源端口和/或目标 IP/CIDR 的 `ip rule` 会在启动和路由切换时补齐。该策略表默认指向**优先级数值最大（最低优先级）的已启用线路**。

启用 IPv6 跟随前，确认所有可能参与切换的 WAN 都具备可用的公网 IPv6。若目标网卡没有 IPv6 默认 RA 路由，程序不会清空或改写现有 IPv6 路由；IPv4 线路切换仍会正常完成。关闭该选项会停止后续同步，但不会删除此前添加的 metric 5 路由。

## 探测模式与协议

每条线路可单独设置探测模式：

| 模式 | 检查内容 | 用途 |
|---|---|---|
| `gateway` | 仅 ICMP 探测本线路网关 | 检查网卡、局域链路或无线中继 |
| `internet` | 仅探测外网目标 | 检查光猫、上级路由和互联网连通性 |
| `both` | 先探测网关，再探测外网；两项都成功才在线 | 默认推荐，兼顾本地链路和外网 |

`gateway` 检查使用 `ping -I <接口> <网关>`；外网协议可选：

- `tcp`（默认）：并行轮询 TCP 目标 `223.5.5.5:53`、`119.29.29.29:53`、`114.114.114.114:53`，任意一个连接成功即算外网可达。这避免依赖公共 DNS 的 ICMP 回包，降低 ICMP 限速引发的误判。
- `icmp`：使用绑定接口的 ICMP Ping 检查相同 IP 目标。

Linux TCP 探测通过 `SO_BINDTODEVICE` 将 socket 绑定到所选网卡；ICMP 使用 `ping -I <接口>`。目标仅接受 IP 地址，避免 DNS 解析走错出口。每条线路可独立编辑目标及 TCP 端口。

## 配置示例

仓库中的 [config.example.json](./config.example.json) 是可手动参考的示例，不会作为 NAS 的运行配置。新安装首次启动会从当前系统默认路由只读发现实际出口。已有 `${TRIM_PKGVAR}/config.json` 的线路和通知设置不会被覆盖；旧配置若没有 `routing_enabled` 字段，会安全地进入只读模式，但不会自动重新发现或替换线路。网页的“重新只读发现网络”按钮可显式替换线路列表并暂停路由管理；它只发现**当前实际默认出口**，不恢复历史路由，也无法获知运营商名称或推断没有已配置网关的网卡。

配置保存在 `${TRIM_PKGVAR}/config.json`；本地运行未设置 `TRIM_PKGVAR` 时，使用 `./data/config.json`。旧版本的双出口 JSON 会在首次启动时迁移为 `wans` 列表，并保留原探测阈值、Webhook 和 API Token。

## 本地开发与构建

需要 Go 1.22+ 和 Python 3（图标脚本只用标准库）。

```sh
go test ./...
go build -o wan-failover .
sh ./scripts/build-fpk.sh
```

开发时可以用 `WAN_FAILOVER_LISTEN=127.0.0.1:18088 ./wan-failover` 限制监听到本机。默认监听 `0.0.0.0:18088`；首次启动会生成随机 Bearer Token 并写入服务日志，配置文件权限为 `0600`。API 不会返回 Token。请勿将管理端口映射到公网，仅允许可信管理网段访问。

`scripts/build-fpk.sh` 使用 `CGO_ENABLED=0` 分别交叉构建 Linux amd64 和 arm64，并通过官方 `fnpack 1.3.3` 生成标准 FPK（包括 `platform=x86/arm`、`app.tgz` 和校验信息）。脚本会按当前构建机平台下载 fnpack 并验证 SHA-256；也可通过 `FNPACK_BIN` 指定已安装的官方工具。未提供开发者签名证书时，构建产物会标记为 `-unsigned.fpk`，仅供调试，fnOS 可能拒绝安装。

GitHub Actions 在 `main` push、`v*` 标签和手动触发时运行测试并构建两种架构。main 分支和手动构建使用 `1.0.<run_number>`；Release 标签（例如 `v1.0.2`）会去掉 `v`，并将 `1.0.2` 写入包内版本。只有推送 `v*` 标签时才创建 Release。配置了 `FNOS_DEV_KEY` 和 `FNOS_DEV_CERT`（PEM 内容，分别对应开发者私钥和证书）时，每个架构同时生成签名版和 `-unsigned.fpk` 调试版；未配置时只生成 unsigned 版。可在 GitHub 仓库 `Settings → Secrets and variables → Actions` 中添加 secrets。unsigned 包可能被 fnOS 拒绝安装，正式使用应优先使用签名版。

## 飞牛 OS 安装教程

1. 从项目主页的 Releases 下载适配架构的包：x86_64 使用 `wan-failover-amd64.fpk`，ARM64 使用 `wan-failover-arm64.fpk`。
2. 在飞牛应用中心打开本地/手动安装入口，选择 Release 中的已签名 `.fpk` 并确认安装。不要安装 Actions 中标记为 `unsigned` 的调试包；未签名包可能被 fnOS 拒绝。
3. 首次启动会只读读取系统 IPv4 默认路由，网页中显示发现的出口与网卡地址；不会修改现有路由。若未发现带网关的出口，请手动添加线路。若这是升级安装且线路仍是旧示例值，可使用“重新只读发现网络”按钮；它会替换已保存的 WAN 列表并关闭自动路由管理，但不会改动或恢复当前系统路由。如果旧版本此前切换过出口，重新发现会以当时的实际默认出口作为发现结果。
4. 首次 API Token 会写入服务日志。SSH 登录 NAS，在 NAS 终端执行 `grep 'Initial API token' /var/apps/wan-failover/var/app.log | tail -n 1` 查看，并在 `http://<NAS地址>:18088` 登录页面粘贴 Token。`/var/apps/wan-failover/var` 是 fnOS 应用数据目录入口（通常链接到实际数据卷）；若日志没有 Token 记录，可用 `grep -m1 '"auth_token"' /var/apps/wan-failover/var/config.json` 从配置中读取。Token 是管理凭据，只在 NAS 本机查看，切勿贴到聊天、工单或公开日志中。
5. 在 WAN 配置卡片中核对/编辑线路名称、接口、网关、优先级、探测模式和目标。名称不会自动识别运营商；可以添加线路并用上下箭头调整顺序。先执行手动探测确认状态，再勾选“启用自动故障转移并允许管理系统路由”并保存；页面会再弹出确认。启用后程序才会管理路由。
6. 启用后再验证切换。管理页面可手动切至指定启用线路；建议在本地控制台或可带外访问的环境进行。
7. 如果通过 SSH 修改配置，编辑 `${TRIM_PKGVAR}/config.json` 后重启应用。`deploy/fnos/cmd/main` 支持 `start`、`stop`、`status`；未运行时 `status` 返回码为 3。桌面入口在 `deploy/fnos/app/ui/config`。

Token 丢失或意外泄露时，应在飞牛软件中心停止服务，移除配置文件中的 `auth_token` 字段后重新启动，服务会生成新 Token 并写入日志。配置还包含 Webhook 密钥等敏感信息，编辑或备份时请妥善保管；泄露的 Token 应立即更换。

## 企业微信与飞书 Webhook

### 企业微信

在企业微信群中添加「群机器人」，进入机器人设置复制 Webhook 地址；在控制台启用企业微信并粘贴完整 HTTPS 地址。应用发送带状态、当前出口、切换原因/耗时、公网 IP 和时间戳的 Markdown 消息。

### 飞书

在飞书群中添加「自定义机器人」并复制 Webhook 地址；如机器人启用了签名校验，将对应 Secret 填入「飞书签名密钥」。应用按飞书的时间戳 + Secret HMAC-SHA256 规则计算签名并发送交互卡片。

通知卡片/消息底部附项目主页来源标识。测试按钮会立即向所有已启用的通知渠道发送测试消息。

## API

所有 API 需要 `Authorization: Bearer <token>`：

- `GET /api/state`：当前默认路由、所有 WAN 健康状态、探测和日志信息
- `GET /api/config`、`PUT /api/config`：读取/保存 N-WAN 配置（不返回 Token）
- `POST /api/discover`：只读重新发现当前 IPv4 默认出口，替换已保存的 WAN 列表并关闭路由管理；不会修改系统路由
- `POST /api/probe`：立即探测所有启用线路；只读模式下不调度或修改路由
- `POST /api/switch`，JSON `{"interface":"enp6s18"}`：手动切至指定启用网卡
- `POST /api/test-notify`：测试所有启用的通知通道

## 项目结构

```text
main.go                       Go 服务、N-WAN 调度与 API
bind_linux.go                 Linux SO_BINDTODEVICE socket 绑定
bind_other.go                 非 Linux 开发环境的显式不支持实现
web/index.html                内嵌式管理界面
config.example.json           多 WAN 配置示例
deploy/fnos/                  fnOS manifest、权限、服务脚本与桌面入口
scripts/generate-icons.py     生成 64/256 PNG 图标
scripts/build-fpk.sh          amd64/arm64 构建和归档
.github/workflows/build-fpk.yml
```
