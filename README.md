# fnOS-WAN-Failover
**多出口优先级故障转移与智能路由守护套件**，面向飞牛 OS / fnOS。一个 Go 服务进程同时提供轻量 Web 管理页面、线路探测、默认路由调度和企业微信/飞书告警。前端 HTML 使用 Go `embed` 编译进单一二进制；服务依赖 Linux 的 `iproute2` 和 `ping`，无需额外 Nginx。
