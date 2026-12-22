# S-UI Custom 多节点（Multi-Node Fleet）项目规划与开发文档

- **目标仓库**：`s-ui-custom`
- **开发分支**：`feat/multi-node-fleet`（起点 `d97a1f3`，v1.10.7）
- **备份基线**：分支 `backup/before-multi-node-20261223-042233`、标签 `backup-before-multi-node-20261223-042233`、完整 bundle `../backups/s-ui-custom-before-multi-node-20261223-042233-d97a1f3/s-ui-custom.bundle`（已 `git bundle verify` 通过）
- **架构路线**：**方案 A（主控联邦 + 节点切换透明代理 + 内置轻量 Agent 反向长连）**
- **交付原则**：交付优先、主路径跑通、双库（SQLite + PostgreSQL）兼容、不破坏现有单机功能与 `.suibak` 备份恢复体系。不修改版本发布号、不推送远端、不触碰现场 2095 服务或真实数据。

---

## 一、目标与核心能力

通过一个主控 `s-ui-custom` 面板，实现：

1. **多服务器状态总览（Fleet Dashboard）**：
   - 一屏查看所有接入服务器的状态：在线/离线状态、节点名称、分组/标签、地区备注、**真实公网出口地址（IPv4 / IPv6）**、本机网卡 IP（悬停详情）、**CPU 使用率**、**内存（已用/总量/百分比）**、磁盘、**实时上/下行带宽速率**、累计总流量、**开机运行时长（Uptime）**、面板与 sing-box 版本及运行态、总客户数 / 在线客户数 / 出站数。
   - **轻量趋势图（零写库）**：主控内存为每台节点维护最近 60 分钟的环形缓冲（每 10 秒 1 点，最多 360 点），点开节点详情抽屉/弹窗可看近 1 小时 CPU、内存、实时上/下行带宽曲线。
2. **多模式零门槛接入（复用单二进制）**：
   - **Agent 反向长连模式（主力）**：目标机主动向主控建立 WebSocket + `yamux` 多路复用长连接，无需开放目标机管理端口，穿透 NAT/防火墙。主控新增节点后自动生成一键接入命令。
     - `panel`（面板联动模式）：目标机运行 `s-ui-custom` 面板时启用 Hub 配置（环境变量或面板设置），同一进程上报监控并打通反向管理隧道，无需额外进程、无需手工配置子节点 API Token。
     - `monitor`（纯探针模式）：目标机执行 `sui agent --hub ... --node-id ... --secret ... --monitor-only`，仅上报服务器状态，不启动数据库和 sing-box。
     - `relay`（独立代理模式，可选参数 `--local-api` + `--local-token`）：独立 `sui agent` 进程代理同机已有的 `s-ui` 面板。
   - **Pull 直连模式（兼容存量面板）**：在主控录入存量面板的 `API URL + API Token`，主控定时拉取 `/status` 并通过 HTTPS/HTTP 直连转发管理请求。
3. **一个面板管理多个面板（透明代理 + 节点切换）**：
   - 顶栏提供全局**「节点切换器」**（默认 `本机 / Local`），选中任意支持管理的在线节点后，顶栏展示醒目的远程管理提示条（防误操作）。
   - 前端请求自动携带 `X-SUI-Node-ID` 请求头；主控后端校验管理员权限后，将请求通过 Agent 反向隧道（或 Pull HTTP 客户端）透明转发至目标节点 `apiv2`，浏览器不接触子节点凭据、无 CORS 问题。
   - 现有 `Home`、`Clients`、`Inbounds`、`Outbounds`、`Rules`、`Endpoints`、`Services`、`TLS`、`Basics`、`DNS`、`Settings` 页面全部直接复用；大文件导入/备份下载/XLSX 导出流式转发；登录/登出/节点管理/主控管理员操作始终留在主控本地。

---

## 二、总体架构与通信协议

```text
  浏览器 (Vue 3 + Ant Design Vue)
    │  1) /app/api/nodes*           → 主控本地节点管理 & 状态总览 & 1h 趋势
    │  2) /app/api/* + X-SUI-Node-ID → 主控透明代理网关 (校验管理员 Session/Token)
    ▼
  主控 Hub (s-ui-custom)
    ├─ DB: managed_nodes (SQLite / PostgreSQL, 纳入 schema.go & .suibak)
    ├─ 内存: NodeRegistry (在线隧道、最新快照 Snapshot、360点 RingBuffer、离线检测)
    ├─ WS 接入点: <base_url>agent/ws  (绕过 gzip/SameOrigin/Session，HMAC-SHA256 鉴权)
    └─ Proxy 网关: Agent 模式走 yamux Stream; Pull 模式走受控 http.Client (防 SSRF)
          ▲                                      │
          │ WSS + yamux 多路复用                  │ HTTP/HTTPS + Token (Pull)
          │  · Stream 0 (控制流): NDJSON 心跳/指令  │
          │  · Stream N (代理流): HTTP/1.1 透传    ▼
  ┌───────┴───────────────────────────┐   ┌──────────────────────┐
  │ 节点机 (s-ui-custom 同一二进制)     │   │ 存量节点机 (Pull 模式) │
  │ · panel 模式: 进程内直调内部 Handler │   │ · 现有 apiv2 接口     │
  │ · monitor 模式: 仅采集上报状态       │   └──────────────────────┘
  └───────────────────────────────────┘
```

### 2.1 复用现有依赖（零新增重型三方库）

`go.mod` 已存在以下依赖（当前为 indirect，使用后 `go mod tidy` 升为 direct）：
- `github.com/coder/websocket`（v1.8.14）：WebSocket 服务端与客户端，原生支持 `websocket.NetConn(ctx, conn, websocket.MessageBinary)` 直接包装为 `net.Conn`！
- `github.com/hashicorp/yamux`（v0.1.2）：直接在 `websocket.NetConn` 上构建多路复用会话（Agent 作为 `yamux.Server` 接受主控发来的反向代理流，或主控作为 `yamux.Client` 打开代理流；首条控制流用于心跳和指令）。
- `github.com/shirou/gopsutil/v4`（v4.26.10）：系统资源采样。

> **关键工程注意事项（避坑清单）**：
> 1. **`web/web.go` 的 gzip 中间件**：目前 `engine.Use(gzip.Gzip(...))` 是全局挂载，会破坏 WebSocket `http.Hijacker`。必须改为 `gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{base_url + "agent/ws"}))`（或用 `WithExcludedPathsRegexs` / 前缀判断排除 `agent/ws`）。
> 2. **`http.Server` 读写超时**：`web.Server` 配了 `ReadTimeout: 5m`、`WriteTimeout: 5m`。升级 WebSocket 成功后，底层连接需由 `websocket` / `yamux` KeepAlive 保活，确保长连接不会在 5 分钟后被 `http.Server` 的初始 deadline 误杀（验证长连空闲不超时，并在 `Accept` 处检查 `http.NewResponseController(w).SetReadDeadline(time.Time{})` & `SetWriteDeadline(time.Time{})`）。
> 3. **双向流约定**：
>    - Agent 拨号建立 WSS 连接，完成握手鉴权后，在 `wsNetConn` 上：
>      - **Hub 侧**运行 `yamux.Client(wsNetConn, cfg)`（开启 `EnableKeepAlive: true`，`KeepAliveInterval: 15s`，`ConnectionWriteTimeout: 10s`）；
>      - **Agent 侧**运行 `yamux.Server(wsNetConn, cfg)`。
>    - 连接建立后，Hub 立刻打开一条专门的控制流，或者约定首帧先读控制消息：更清晰的做法是 **Agent 侧在 `yamux.Server` 启动后，由 Hub 打开 Stream 1 作为控制流（发送 `hello_ack` 并持续读取 Agent 上报的 NDJSON 心跳/事件，同时向 Agent 下发 `refresh_egress_ip` 等轻量控制指令）**；每当管理员操作远程节点时，Hub 为该 HTTP 请求通过 `session.OpenStream()` 打开一条独立 `yamux` Stream，直接作为 `http.Transport.DialContext` 复用标准库 `httputil.ReverseProxy`！
>    - **极其优雅**：标准库 `httputil.ReverseProxy` + 自定义 `Transport{DialContext: func(...) (net.Conn, error) { return session.OpenStream() }}` 自动支持 HTTP/1.1 keep-alive、流式上传下载（`.suibak` / XLSX）、请求取消传播、完整 Header/Status 透传，几乎零手写协议解析代码！

### 2.2 握手鉴权与防重放

Agent 连接 `<hub_base_url>agent/ws` 时，在 HTTP Upgrade 请求头携带：
- `X-SUI-Node-Key`: 节点公开标识 `nodeKey`（如 `nd_<16位随机字符>`，唯一索引）
- `X-SUI-Agent-Ts`: Unix 秒时间戳（允许 ±120 秒时钟偏差）
- `X-SUI-Agent-Nonce`: 16 字节随机 hex
- `X-SUI-Agent-Sig`: `HMAC-SHA256(secret, nodeKey + "\n" + ts + "\n" + nonce + "\n" + capability)`（hex 编码，服务端使用 `subtle.ConstantTimeCompare` 校验）
- `X-SUI-Agent-Mode`: `panel` | `monitor` | `relay`

安全约束：
- `secret` 为 32 字节密码学随机字符串（Base64URL），**仅在创建节点或主动轮换密钥时返回明文一次**；数据库中存储加密/哈希值（因需要 HMAC 校验，建议用面板主密钥加密存储或直接存原始密钥字段但**所有对外 JSON 响应 `json:"-"` 永不回显**，且 `.suibak` 正常备份保留；若只做 Bearer 哈希校验 `SHA-256(secret)`，则数据库里甚至连明文都不存！**优先推荐方案：使用 `X-SUI-Agent-Auth: <secret>` 走 TLS/WSS + `SHA-256(secret)` 存库，或者 HMAC 场景下以 `SHA-256(secret)` 作为派生密钥 `key = SHA-256(secret)`——这样 DB 只存 `secret_hash = SHA-256(secret)`，Agent 拿着明文 `secret` 本地算 `k = SHA-256(secret)` 再做 `HMAC(k, ts|nonce|nodeKey|mode)`，既防数据库泄露明文又具备防重放 HMAC 签名！**）。
  - 验证逻辑：
    - DB 存 `secret_hash = hex(SHA-256(rawSecret))`。
    - Agent 本地计算 `derivedKey = hex(SHA-256(rawSecret))`，再用 `derivedKey` 对 `nodeKey + "\n" + ts + "\n" + nonce + "\n" + mode` 做 HMAC-SHA256。
    - Hub 从 DB 取出 `secret_hash` 直接做同一 HMAC 并常量时间比对，同时用有界 Nonce 缓存（5 分钟窗口）拦截重放。
- 同一 `nodeKey` 发起新连接时，平滑踢掉旧会话（避免僵尸连接占坑），并记录最新上线时间。

---

## 三、数据模型设计（双库 + `.suibak` 兼容）

### 3.1 新增表 `managed_nodes`（`database/model/nodes.go`）

> 注意：`database/suibak.go` 的列白名单仅支持 `uint / int / int64 / string / bool / json.RawMessage`，**禁止使用 `time.Time` 或 `float64`**。

```go
type ManagedNode struct {
    Id              uint   `json:"id" gorm:"primaryKey;autoIncrement"`
    NodeKey         string `json:"nodeKey" gorm:"uniqueIndex;size:64;not null"`
    Name            string `json:"name" gorm:"uniqueIndex;size:128;not null"`
    GroupName       string `json:"groupName" gorm:"index;size:64"`
    Region          string `json:"region" gorm:"size:64"`
    ConnectMode     string `json:"connectMode" gorm:"size:16;not null"` // "agent" | "pull"
    Capability      string `json:"capability" gorm:"size:16;not null"`  // "panel" | "monitor" | "relay"
    SecretHash      string `json:"-" gorm:"size:128"`                   // agent 模式: hex(sha256(rawSecret))
    ApiUrl          string `json:"apiUrl" gorm:"size:512"`              // pull 模式: 如 https://1.2.3.4:2095/app/apiv2
    ApiToken        string `json:"-" gorm:"size:256"`                   // pull 模式: 子面板 API Token（对外永不回显）
    SkipTlsVerify   bool   `json:"skipTlsVerify"`                       // pull 模式: 是否跳过自签证书校验
    DisplayEgressIp string `json:"displayEgressIp" gorm:"size:128"`     // 管理员手动覆盖展示的出口 IP（可空）
    Remark          string `json:"remark" gorm:"size:512"`
    SortOrder       int    `json:"sortOrder" gorm:"default:0"`
    Enabled         bool   `json:"enabled" gorm:"default:true"`
    CreatedAt       int64  `json:"createdAt"`
    UpdatedAt       int64  `json:"updatedAt"`
    LastSeenAt      int64  `json:"lastSeenAt"` // 仅在上线/离线边界或低频更新，避免高频写库
}
```

- 注册到 `database/schema.go` 的 `schema()` 列表中：`{"managed_nodes", &model.ManagedNode{}, copyRows[model.ManagedNode]}`。
- 自动获得 SQLite / PostgreSQL `AutoMigrate`、`.suibak` 备份恢复与跨库迁移支持。

### 3.2 内存状态结构 `NodeMetricsSnapshot`（不落盘）

```go
type NodeMetricsSnapshot struct {
    Timestamp       int64    `json:"timestamp"`       // 采样 Unix 秒
    Hostname        string   `json:"hostname"`
    Os              string   `json:"os"`
    Arch            string   `json:"arch"`
    AppVersion      string   `json:"appVersion"`
    CoreVersion     string   `json:"coreVersion"`
    CoreRunning     bool     `json:"coreRunning"`
    CoreUptime      uint64   `json:"coreUptime"`
    BootTime        uint64   `json:"bootTime"`        // 系统开机 Unix 秒
    UptimeSeconds   uint64   `json:"uptimeSeconds"`   // 运行秒数
    CpuPercent      float64  `json:"cpuPercent"`      // 0~100
    CpuCores        int      `json:"cpuCores"`
    CpuModel        string   `json:"cpuModel"`
    MemUsed         uint64   `json:"memUsed"`
    MemTotal        uint64   `json:"memTotal"`
    DiskUsed        uint64   `json:"diskUsed"`
    DiskTotal       uint64   `json:"diskTotal"`
    NetUpBps        uint64   `json:"netUpBps"`        // 实时上行字节/秒 (Bytes/s)
    NetDownBps      uint64   `json:"netDownBps"`      // 实时下行字节/秒 (Bytes/s)
    NetSentTotal    uint64   `json:"netSentTotal"`    // 网卡累计发送字节
    NetRecvTotal    uint64   `json:"netRecvTotal"`    // 网卡累计接收字节
    EgressIpv4      string   `json:"egressIpv4"`      // 探测到的公网 IPv4
    EgressIpv6      string   `json:"egressIpv6"`      // 探测到的公网 IPv6
    EgressUpdatedAt int64    `json:"egressUpdatedAt"`
    LocalIpv4       []string `json:"localIpv4"`       // 本机非回环 IPv4
    LocalIpv6       []string `json:"localIpv6"`       // 本机非链路本地 IPv6
    ClientsTotal    int64    `json:"clientsTotal"`    // 面板模式有效
    ClientsOnline   int64    `json:"clientsOnline"`   // 面板模式有效
    InboundsTotal   int64    `json:"inboundsTotal"`
    OutboundsTotal  int64    `json:"outboundsTotal"`
    SessionsActive  int64    `json:"sessionsActive"`
}

// 内存环形缓冲（每节点 360 点，约 10s/点 = 60 分钟）
type NodeMetricPoint struct {
    Timestamp  int64   `json:"ts"`
    CpuPercent float64 `json:"cpu"`
    MemPercent float64 `json:"mem"`
    NetUpBps   uint64  `json:"upBps"`
    NetDownBps uint64  `json:"downBps"`
}
```

### 3.3 指标采集口径细节

1. **实时带宽过滤虚拟网卡**：使用 `net.IOCounters(true)` 遍历网卡，跳过前缀 `lo`、`docker`、`veth`、`br-`、`virbr`、`cni`、`flannel`、`calico`、`tun`、`tap`、`wg`、`tailscale`、`utun`、`awdl`、`llw`、`bridge`（若过滤后为空则回退 `IOCounters(false)`）；同时支持 `--net-iface <name>` / 环境变量指定网卡。按相邻两次采样时间差计算 `upBps / downBps`（处理计数器回退/重启时归零保护）。
2. **CPU 采样平滑**：在独立采样 goroutine 中周期采样（每 3 秒一次），禁止并发请求直接争抢 `cpu.Percent(0, false)`。
3. **公网出口 IP 探测**：
   - 独立低频探测器：启动立即探测一次，之后每 15 分钟探测一次，并响应主控下发的 `refresh_egress_ip` 指令（节流至少间隔 10 秒）。
   - 分别使用 `tcp4` / `tcp6` Dialer 请求轻量纯文本 IP 源（默认内置多个备选源如 `https://api4.ipify.org` / `https://ipv4.icanhazip.com`，`https://api6.ipify.org` / `https://ipv6.icanhazip.com`，超时 4 秒，校验 `netip.ParseAddr` 防止把 HTML 错当 IP），支持通过 `--egress-v4-url` / `--egress-v6-url` 或环境变量自定义/禁用（`disabled`）。
   - 离线/无外网测试环境探测失败时静默保留空值或上次有效值，**不影响心跳上报和面板启动**。

---

## 四、API 契约（同时挂载于 v1 与 v2）

### 4.1 主控节点管理与监控接口（始终走主控本地，禁止被 `X-SUI-Node-ID` 代理）

| 方法与路径 | 说明 |
|---|---|
| `GET /nodes` | 返回所有 `managed_nodes` + 实时状态（`online`、最近快照 `snapshot`、本机摘要 `local`、脱敏后的连接元信息，不含密钥/Token） |
| `GET /nodes/:id/history` | 返回该节点最近 60 分钟内存环形缓冲趋势点 `[]NodeMetricPoint` |
| `POST /nodes` | 创建节点；Agent 模式自动生成 `nodeKey` 和一次性 `secret`，并在响应中返回 `secret` 与生成好的「一键接入命令」 |
| `PATCH /nodes/:id` | 修改节点名称、分组、地区、展示出口 IP、备注、排序、启停；Pull 模式可选更新 `apiUrl` / `apiToken`（未传 `apiToken` 保持原值） |
| `DELETE /nodes/:id` | 删除节点配置并主动断开内存中的活跃长连 |
| `POST /nodes/:id/rotateSecret` | 轮换 Agent 节点密钥，断开旧连接并返回一次性新 `secret` 与新接入命令 |
| `POST /nodes/:id/refreshEgress` | 通知在线 Agent 立即重新探测公网出口 IP（Pull 模式触发一次状态拉取） |
| `POST /nodes/:id/test` | 测试 Pull 模式节点连通性（不落库或按已存节点 ID 测试） |

### 4.2 透明代理网关（阶段 2）

- **触发方式**：当 `/app/api/*`（以及可选 `/app/apiv2/*`）请求携带有效 `X-SUI-Node-ID: <id>`（且 `<id>` 非空、非 `local`）时：
  1. 先校验**主控自身鉴权**（管理员 Session 或主控 API Token）。
  2. 检查路径白名单/黑名单：**以下本地管理路由严禁代理，直接走主控本地或拒绝**：`/login`、`/logout`、`/nodes`、`/nodes/*`、`/users`、`/addToken`、`/deleteToken`、`/changePass`（或明确只代理受控业务路径，避免误改主控登录态）。
  3. 查 `managed_nodes`：节点不存在 → `404`；节点已禁用 → `403`；纯探针节点（`capability == "monitor"`）→ `501`；Agent 离线 → `503`（返回明确 JSON 信封 `{"success":false,"msg":"node offline","obj":{"code":"NODE_OFFLINE"}}`）。
  4. **转发执行**：
     - **Agent 模式**：从 `NodeRegistry` 拿到对应 `yamux.Session`，通过 `httputil.ReverseProxy` 将请求发往节点本地隧道；请求路径将主控的 `<hub_base>api/...` 映射到子节点 `<node_apiv2_prefix>/...`（并携带操作者头 `X-SUI-Hub-User: <adminUser>` 供审计，剔除主控浏览器 `Cookie` 与 `X-SUI-Node-ID` 防泄露/防递归代理！）。
     - **Pull 模式**：按数据库登记的 `ApiUrl` 拼接相对路径并注入 `Token: <ApiToken>`，同样剔除 `Cookie` 与 `X-SUI-Node-ID`，防 SSRF（严禁前端传 URL）。
     - **防环路保护**：附加 `X-SUI-Proxy-Hop: 1`，若收到已带该头的代理请求直接拒绝 `400`，杜绝 A→B→A 死循环。

### 4.3 Agent 运行方式与 CLI

1. **独立命令**（`cmd/agent.go` 注册到 `cmd/cmd.go`）：
   ```bash
   sui agent \
     --hub https://hub.example.com:2095/app \
     --node-key nd_xxxx \
     --secret <secret> \
     [--monitor-only] \
     [--local-api http://127.0.0.1:2095/app/apiv2 --local-token <tok>] \
     [--insecure] \
     [--interval 5s] \
     [--net-iface eth0]
   ```
2. **面板联动内嵌模式**（无需额外进程，在 `app/app.go` 启动和停止时联动）：
   - 通过环境变量（或 `settings` 配置）开启：
     - `SUI_HUB_URL`（如 `https://hub.example.com:2095/app`）
     - `SUI_HUB_NODE_KEY`
     - `SUI_HUB_SECRET`
     - `SUI_HUB_INSECURE=true`（可选，自签证书）
   - 面板启动时自动拉起内嵌 Agent 客户端，直接绑定本进程的内部 `apiv2` `http.Handler` 作为隧道目标（无需额外开端口、无需人工配置子节点 Token）；面板 `Stop`/`RestartApp` 时优雅关闭连接。

---

## 五、前端交互与文件改动范围

### 5.1 新增与修改页面（Ant Design Vue + Vue 3 + TypeScript）

1. **节点状态 Store**（`frontend/src/store/modules/nodes.ts`）：
   - 管理 `activeNodeId: string`（`'local'` 或节点 ID 字符串，持久化到 `sessionStorage`，刷新页面不丢当前管理节点，新开标签默认本机）。
   - 管理 `nodes` 列表、`activeNode` 元信息、切换节点方法 `selectNode(id)`：
     - 切换时清空业务 Store（`Data().$reset()`），使当前页面重新拉取目标节点数据，并停止/重启轮询。
     - 若处于远程节点时收到 `NODE_OFFLINE`（503），顶部弹出明确提示并提供「切回本机」按钮，不触发错误登出！
2. **HTTP 请求拦截器**（`frontend/src/plugins/api.ts` / `httputil.ts`）：
   - 当 `activeNodeId !== 'local'` 且请求路径不属于主控保留路径（`api/login`、`api/logout`、`api/nodes` 等）时，自动注入 `X-SUI-Node-ID: <activeNodeId>`。
   - **关键修正**：`httputil.ts` 里收到远程节点返回的 401/403（如 Pull 模式子节点 Token 失效）时，不能误把主控自身踢下线登出！需区分“主控会话过期”与“子节点凭据/离线错误”（后端代理返回特定 Header 如 `X-SUI-Proxy-Error: upstream_auth` 或映射为 `502` 明确报错）。
3. **新增「服务器总览」页**（`frontend/src/views/Nodes.vue`，侧边栏菜单 `Drawer.vue` 与路由 `router/index.ts` 新增 `/nodes`）：
   - 顶部汇总 KPI 条：总服务器数、在线数、离线数、聚合实时上/下行带宽、聚合在线客户数。
   - 分组筛选 + 搜索框 + 刷新控制（每 5 秒轮询 `GET /api/nodes`，页面隐藏时自动暂停，复用现有 visibility pause 机制）。
   - 表格/卡片视图（桌面表格 + 移动端响应式卡片，无横向滚动）：
     - 节点名 + 分组/地区标签 + 在线绿点/离线灰点 + 接入类型标签（`Agent 面板` / `纯探针` / `直连`）
     - **公网出口地址**：IPv4 / IPv6（优先显示覆盖地址，悬停显示原始探测 IP + 本机网卡 IP + 探测时间）
     - **CPU / 内存**：进度条 + 精确数值（如 `23.4%`、`1.8 / 4.0 GiB`）
     - **实时带宽 & 流量**：`↑ 12.4 MB/s  ↓ 48.2 MB/s` + 累计流量
     - **开机时间**：已运行时长（如 `12天 4小时`）+ sing-box 运行态徽标
     - **业务摘要**：客户数 / 在线数 / 出站数（纯探针显示 `—`）
     - **操作列**：`进入管理`（切入该节点并跳至 `/` 或保持业务页）、`趋势`（打开近 1 小时折线图抽屉/弹窗）、`接入命令`、`刷新 IP`、`编辑`、`删除`。
   - **新增/编辑节点弹窗**：支持选「Agent 接入」或「Pull 直连」，创建成功即刻展示一次性密钥与可复制的 Linux 一键接入命令（同时给出面板联动环境变量片段和纯探针命令）。
4. **顶部全局「节点切换器」与远程提示条**（`frontend/src/layouts/default/AppBar.vue` & `Default.vue`）：
   - `AppBar.vue` 增加紧凑节点下拉选择器（显示 `本机 (Local)` + 所有可管理节点及在线状态点）。
   - 处于远程节点时，顶栏下方渲染醒目的提示条：`当前正在管理远程节点：<节点名> (<出口 IP>)` + 右侧一键 `返回本机` 按钮。
5. **国际化**：补齐 `en`、`zhcn`、`zhtw`（及其他现有语言文件 fallback）全部新增文案。

---

## 六、分阶段实施步骤与验收标准

### 阶段 1：数据层 + Agent 通信协议 + 状态采集 + 服务器总览页
- **后端文件规划**：
  - `database/model/nodes.go`、`database/schema.go`
  - `service/node_collector.go`（CPU/Mem/Disk/过滤虚拟网卡带宽/Uptime/低频公网出口 IP 探测/面板业务摘要）
  - `service/node_registry.go`（内存快照、360 点环形缓冲、在线会话管理、离线判定、Nonce 防重放）
  - `service/node_service.go`（`managed_nodes` CRUD、密钥生成与轮换、一键接入命令模板、Pull 定时拉取器）
  - `service/node_agent.go`（Agent 客户端：WSS 拨号、HMAC 握手、yamux Server、断线指数退避重连、心跳上报、指令处理）
  - `api/nodes.go`（节点管理 API + `agent/ws` 升级处理器，注册到 `web/web.go` 且跳过 gzip/SameOrigin）
  - `cmd/agent.go`、`cmd/cmd.go`、`app/app.go`（CLI `sui agent` 与面板内嵌 Hub 联动启停）
- **前端文件规划**：
  - `frontend/src/types/nodes.ts`、`frontend/src/store/modules/nodes.ts`
  - `frontend/src/views/Nodes.vue` 及弹窗/趋势抽屉组件
  - `frontend/src/router/index.ts`、`frontend/src/layouts/default/Drawer.vue`、`frontend/src/locales/*`

### 阶段 2：反向隧道透明代理 + 前端节点切换器
- **后端文件规划**：
  - `api/node_proxy.go`（`X-SUI-Node-ID` 中间件/网关：鉴权、保留路由保护、防环路、yamux Stream `ReverseProxy` 与 Pull `ReverseProxy`、流式透传、上游 401 转 502 避免主控误登出）
  - `web/web.go`、`api/apiHandler.go`、`api/apiV2Handler.go`（提供内部隧道 `http.Handler` 给本机 Agent 联动使用，并挂载代理中间件）
- **前端文件规划**：
  - `frontend/src/plugins/api.ts`、`frontend/src/plugins/httputil.ts`（自动带 `X-SUI-Node-ID`、处理 `NODE_OFFLINE` / `UPSTREAM_AUTH_FAILED`）
  - `frontend/src/layouts/default/AppBar.vue`、`frontend/src/layouts/default/Default.vue`（全局节点切换器 + 远程管理提示横条 + 切机清空 Store 与刷新当前路由）

### 必须通过的验收基线（不可跳过）
1. **Go 单元与集成测试（隔离测试库，不碰现场 2095）**：
   - `managed_nodes` 在 SQLite（以及如环境有测试 PG 则双库）的 CRUD、密钥哈希校验、`.suibak` 备份与恢复往返测试。
   - **真实回环端到端测试**：启动本地 Hub `httptest.Server` + 真实 Agent（`panel` 联动模式 & `monitor` 纯探针模式）+ 模拟 Pull 节点，验证：
     - HMAC 签名通过、错签名/过期时间戳/Nonce 重放被拒绝；
     - 心跳上报更新 `NodeRegistry` 与 1 小时环形缓冲，断线后自动离线、重连自动恢复；
     - 公网出口 IP 探测器（指向本地 mock 回显服务）正确解析 IPv4/IPv6 并忽略非法 HTML；
     - **核心端到端管理代理**：管理员登录 Hub，携带 `X-SUI-Node-ID` 经由 `WSS + yamux` 反向隧道对子节点执行真实读取与写操作（如读 `status`、创建/读取客户端、保留路由 `/nodes` 不被代理、纯探针节点返回 501、离线返回 503、上游 401 映射 502 不踢主控会话、防环路 `X-SUI-Proxy-Hop` 拒绝）。
   - `go test -race ./...`（至少对新增包与改动包跑 `-race`）与 `go test ./... -count=1`、`go vet ./...` 全部通过。
2. **前端测试与构建**：
   - 补齐节点 Store / 拦截器 / 页面逻辑单测。
   - `npm --prefix frontend test`、`npx --prefix frontend vue-tsc --noEmit`、`npm --prefix frontend run build` 全部通过，并同步构建产物到 `web/html/` 后验证 `go build ./...` 通过。
3. **隔离约束**：
   - 仅在 `feat/multi-node-fleet` 分支开发和本地提交，**禁止修改版本号、禁止 git push、禁止打标签、禁止操作现场 2095 实例或真实数据**。
   - 所有非阻塞边角问题记入文档「已知限制」，达到核心验收基线后立即收口回报。

---

## 七、回退方法

如需回退到改动前状态：
```bash
git -C /Users/yuzai/orca/workspaces/主agent/s-ui-custom checkout 主agent
# 或从验证过的 bundle 恢复：
# ../backups/s-ui-custom-before-multi-node-20261223-042233-d97a1f3/s-ui-custom.bundle
```

---

## 八、实施记录与已知限制

### 实施摘要（分支 `feat/multi-node-fleet`）
- **数据层与备份兼容**：新增 `database/model/nodes.go`（`managed_nodes`，仅含 `uint/int/int64/string/bool` 列）并纳入 `database/schema.go`；`.suibak` 当前布局升级为 `s-ui-22`（22 表），同时保留对 `s-ui-21` 历史备份的严格兼容与自动升级（不重跑 02 期回填，保持 `managed_nodes` 为空）。
- **采集与注册表**：新增 `service/node_collector.go`（后台平滑 CPU/内存/磁盘/过滤虚拟网卡实时带宽/开机时长/低频双栈公网出口 IP 探测与 `netip.ParseAddr` 校验/面板业务摘要）与 `service/node_registry.go`（`SHA-256(secret)` 派生 HMAC-SHA256 握手校验、±120s 时间窗、有界 Nonce 防重放缓存、360 点 1h 内存环形缓冲、会话指针防误标离线）。
- **Agent 长连与 Pull 纳管**：新增 `service/node_service.go`（节点 CRUD、一次性密钥与轮换、一键接入命令模板、Pull 定时拉取器）与 `service/node_agent.go`（复用 `coder/websocket` + `hashicorp/yamux` 实现 `panel` 内嵌直调、`monitor` 纯探针、`relay` 独立代理三种模式与指数退避重连），新增 `cmd/agent.go` 并在 `app/app.go` 支持 `SUI_HUB_*` 环境变量联动启停。
- **管理接口与透明代理**：新增 `api/nodes.go` 与 `api/node_proxy.go`，`agent/ws` 绕过 gzip/SameOrigin/Session 并清除初始读写 deadline；`X-SUI-Node-ID` 透明代理支持 Agent `yamux` Stream（`FlushInterval: -1` 流式转发）与 Pull 受控 HTTP 客户端，保护 `/login` `/logout` `/nodes*` `/users` `/addToken` `/deleteToken` `/changePass` 不被代理，内置 `X-SUI-Proxy-Hop` 防环路、纯探针 501、离线 503、上游 401 映射为 502（不触发主控误登出）。
- **前端界面与切换器**：新增 `frontend/src/types/nodes.ts`、`store/modules/nodes.ts`、`views/Nodes.vue`（KPI 汇总、本地主控摘要、分组筛选、公网出口 IP/CPU/内存/实时带宽/开机时长/业务摘要、新增编辑与一键命令弹窗、1h Chart.js 趋势抽屉）、顶部 `AppBar.vue` 全局节点切换器与 `Default.vue` 远程管理提示横条；`plugins/api.ts` 自动注入 `X-SUI-Node-ID`，`plugins/httputil.ts` 区分代理错误不误登出；已补齐 `en`/`zhcn`/`zhtw` 全量文案及 `fa`/`ru`/`vi` 菜单标题。

### 已知限制
- 本地未配置 `SUI_TEST_PG_DSN`，PostgreSQL 双库用例在本次本地回归中跳过（schema 设计与列类型严格遵循 SQLite/PostgreSQL 双库规范，待接有 PG 的 CI 环境复跑）。
- 前端 `Nodes.vue` 的 `1h` 趋势数据与节点在线状态仅驻留主控内存（符合规划“零高频写库”目标），主控重启后趋势图需重新积累。
- `Pull` 模式仅支持子面板提供 `apiv2` `status`/`onlineSummary` 接口的存量实例，默认不主动探测远程公网出口 IP（可通过节点编辑页「覆盖展示出口 IP」手动标注）。
- 未在本机实测 Linux `systemd` 实机部署与公网跨境长连弱网抖动，仅通过本地回环 `httptest.Server` + 真实 WebSocket/`yamux` 完成端到端验证。
- `relay` 模式与 `panel` 模式的透明代理透传未单独覆盖非幂等 multipart 大文件上传断线续传边界，属于非阻塞后续增强项。
