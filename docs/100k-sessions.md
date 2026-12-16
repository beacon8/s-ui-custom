# 100k sessions 分支执行记录（分工 sessions：09 + 04 按页运行状态）

## 状态与边界

- 分支：`beacon8/sui100k-sessions`，工作树 `/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-sessions`
- 起点：`fedb52c376f671ff3b647cbc15a93b41f25d4f6b`
- 状态：代码与定向测试完成，本地提交，未合并、未推送、未发布；`service/stats.go`、API、前端、数据库与 `GetStats` 记账协议均未改动。
- 实现提交：`de75a8b feat(sessions): indexed per-user session and runtime queries with narrow dynamic rates`
- 文档提交：本文件所在提交（在实现提交之后）。

### 修改文件

- `core/tracker_session.go`：按用户会话索引、批量运行状态/连接/IP 查询、单用户有界分页与单会话关闭、窄速率更新。
- `core/main.go`：`Core.SetUserRateChanges`，把动态策略的窄更新同时写入 Core 缓存和运行中 tracker。
- `core/usersession/registry.go`：按用户维护 source 索引，`KickUserSessions` 只遍历目标用户。
- `service/dynamic_limit.go`：动态 tick 只查启用动态策略的账号，只重算并推送受影响账号。
- `service/session_index.go`（新增）：按页运行状态、按用户有界会话分页、单会话/整用户关闭的窄业务入口。
- `core/tracker_session_index_test.go`、`core/usersession/index_test.go`、`service/dynamic_limit_partial_test.go`、`service/session_index_test.go`（新增测试）。
- `docs/100k-sessions.md`（本文件）。

## 连接建销与限制语义核查

核对 `core/tracker_session.go` 与 `core/usersession/registry.go` 后的实际语义，保持原导出签名、窗口和统计口径：

- `newSession` 在 tracker 全局锁内检查并发连接上限与 IP 上限；超限直接返回 nil 并关闭底层连接，不占连接数/IP 计数。`dry-run` 只打日志并计数。IP 前缀按 IPv4 `/32`、IPv6 `/64`（可由 `SetIPPrefixes` 放宽）折叠；限流拒绝新 IP 不驱逐已有 IP。
- TCP/UDP 都经同一个 `Session`、`sessionConn`/`sessionPacketConn` 与原子计数器；关闭由 `sync.Once` 保证 `leave` 只执行一次。`GetStats` 仍是破坏性排空，`userTotals` 累积已排空字节，速率快照 = 已排空 + 实时计数，读取面板不消耗用量。
- 踢人分两层：`SessionTracker.CloseByUser` 关路由连接；`Core.KickUserSessions` 遍历各入站协议 `usersession.Closer.KickUserSessions`。`usersession.Registry` 对无 closer 的会话用 block 静默：移除最长 `blockTimeout`，踢人只静默 `kickMuteWindow`（30s），并且 `Allowed` 在窗口后自动解除，避免 QUIC 长会话被永久锁死。
- 失败/重复关闭：先摘除索引与计数，再在锁外调用 closer；closer 报错也会释放计数，重复关闭因会话已不在索引而返回 false/0，不会二次扣减或误踢他人。
- 隔离协议小样验证：本分支用本机 SOCKS 入站（两个账号、一个回显服务）验证了建销、按用户分页、单连接关闭、整用户关闭以及无关用户 bob 连接继续收发；未扩大为大规模真实连接。

## 新增接口

### `core`（`SessionTracker`）

保持既有导出方法不变：`Sessions()`、`UserSpeedSnapshot(users)`、`UserIPs(user)`、`UserIPSummary`、`ActiveConns`、`ActiveConnections`、`ActiveIPCounts`、`CloseByUser`、`CloseByInbound`、`CloseByInboundUsers`、`SetUserRates`、`SetUserLimits`、`SetUserIPLimits`、`SetIPPrefixes`、`GetStats`。

新增：

- `UserSessions(user string, beforeID uint64, limit int) UserSessionPage`
  - 按用户索引读取，不扫全体会话；最新在前（ID 降序），`limit<=0` 用 `DefaultSessionPageLimit=50`，上限 `MaxSessionPageLimit=200`。
  - 返回 `{user,total,sessions,nextCursor,sampledAt}`；`beforeID` 为上一页 `NextCursor`，游标会话已关闭时退回按 ID 过滤，不会重复或漏行。
  - 锁内只拷贝该用户命中页的 `*Session`，地址/字符串格式化与排序在锁外完成。
- `CloseSession(user string, id uint64) (bool, error)`
  - 只允许关闭属于 `user` 的会话；跨用户、重复关闭返回 `false,nil`；锁外 close，错误向上返回但计数已释放。
- `ActiveConnectionsFor(users []string) map[string]int`
- `ActiveIPCountsFor(users []string) map[string]int`
- `UserIPSummaries(users []string) map[string]UserIPSummary`（`UserIPs` 复用为单用户批形式）
- `UserRuntimeSnapshot(users []string) UserRuntimeSnapshot`
  - 同一把锁一次取一批用户的活动连接数、IP 数量/明细、累计上下行和 `instance/sampledAt`；只读不排空 `GetStats` 计数；空批次不读任何用户；请求顺序去重输出。
- `SetUserRateChanges(changes map[string]UserRate)` / `SetUserRate(user, caps)`
  - 只检查/替换被列用户的方向限速桶，未列用户的 limiter 指针和 token 不变；显式 `{0,0}` 变无限并关闭旧 `changed` 通道唤醒排队等待。`SetUserRates` 完整替换语义保持原样。
- 内部 `userSessions` 索引：每用户一个 `live` map + 双向链表（newest 在表头），`Session` 持有链表元素指针，删除 O(1)。会话建销、超限拒绝、`takeSessions`、`leave` 同步维护；测试断言清理后 `sessions/userSessions/userConns/userIPs` 均无残留。

### `core/usersession`（`Registry`）

- 新增内部 `byUser map[string]map[string]struct{}`，`Bind` 改绑、`Untrack`、空闲 `sweep`、`CloseUsers` 摘除/静默与 `KickUserSessions` 均同步维护。
- `KickUserSessions(user)` 只访问该用户索引下的 source，不再全量扫描 `sources`；无关用户不被扫描、不被静默、closer 不被调用。`CloseUsers(keep)` 仍需按 keep 集合全量判定（入站授权变更语义，不是单人查询）。

### `service.SessionIndexService`（新增窄入口）

- `UserRuntimeSnapshot(users []string) core.UserRuntimeSnapshot`
- `UserSessions(user, cursor string, limit int) (core.UserSessionPage, error)`（`cursor` 为空或 `"0"` 从最新开始，非法游标报错）
- `CloseSession(user, id string) (bool, error)`
- `CloseUserSessions(user string) (int, error)`（路由连接 + 协议会话，返回路由关闭数）
- Core 未运行时：快照 `Running=false`、会话分页返回空页；关闭操作返回明确错误。

### 动态限速窄更新（`service/dynamic_limit.go` + `Core.SetUserRateChanges`）

- 原导出签名 `SyncEffectiveUserRates`、`DynamicDownStatus`、`RunDynamicLimitTick`、`DynamicDownRule`、`MaxDynamicDownSeconds` 和原观察窗口/阈值/到期语义保持不变。
- 新增 `loadDynamicEnabledRows`：10 秒 tick 只查询 `dynamic_down_enabled = true` 的账号；固定限速账号不再每 tick 全量读取。
- `reconcileChangedLocked` / `sampleChangedLocked` 返回受影响用户名列表；原 `reconcileLocked` / `sampleLocked` 保留为布尔包装，旧测试继续可用。
- 变更只对受影响账号用 `loadDynamicRowsByNames`（400 名分块）重新读取最新行，后台 `applyChangedRates` 只调用 `Core.SetUserRateChanges`，只推变化用户；保存/禁用/删除与 tick 并发时不会被旧固定值覆盖，未受影响用户的限速桶不会被重建或补满 token。
- 动态触发、到期、禁用/删除恢复固定限速（或清空为无限）仍按原规则计算，`buildRatesLocked` 完整映射继续供启动和配置保存的 `SyncEffectiveUserRates` 使用。

## 后续接线（未在本分支修改）

### `service/stats.go`

本分支按要求未改 `service/stats.go`；以下是 04/06 集成时的最小接线差异：

1. `StatsService.GetSessions(resource, tag)`：当 `resource == "user" && tag != ""` 时改走 `SessionIndexService.UserSessions(tag, cursor, limit)`（04 API 增加 `cursor/limit` 参数并映射 `NextCursor`）；旧的 `inbound/outbound/endpoint` 过滤仍暂用 `Sessions()`，待后续按需加对应索引。旧无参数调用可保持全量返回以兼容旧客户端，但页面不得再拉全量。
2. `StatsService.GetConnections` / `GetActiveIPCounts`：`/api/load` 的全局概览可继续读汇总；04 客户页 50 人刷新应调用 `SessionIndexService.UserRuntimeSnapshot(pageUsers)`（或 `ActiveConnectionsFor`/`ActiveIPCountsFor`/`UserIPSummaries`），不再拉全体 map。
3. `StatsService.GetUserRates`：已只取请求用户且非破坏性；可保留给旧接口。04 新页直接使用 `UserRuntimeSnapshot` 时不要重复调用，以免出现两个采样时刻。
4. `StatsService.GetUserIPs`：单用户可改 `UserIPSummaries([]string{user})`，输出 `UserIPSummary` 字段不变。
5. `StatsService.CloseUserSessions`：现有 `CloseByUser` 已改为按用户索引关闭，`KickUserSessions` 已按用户索引定向；03A 单会话关闭动作改调 `SessionIndexService.CloseSession`，不要改成关闭整用户。

### 04 按页运行状态与 06 记账

- 04：快照字段已有 `running/instance/sampledAt/users[]{user,connections,ipCount,ips,up,down}`；速率仍由前端按两次快照的字节差 / 实际间隔计算，`instance` 变化时重置基线。分页会话字段复用原 `SessionInfo` 投影（`id` 为字符串，保留 `in/up/down/source/client/...`），`total` 与 `nextCursor` 支持服务端翻页。
- 06：`GetStats` 排空协议、`statsJob` 聚合和 `client_usage` 记账均未改；动态 tick 仍只读非破坏性快照，不消耗用量。data 分支把用量身份改到稳定客户 ID 后，动态限速仍按核心认证名订阅，跨改名/重建需由集成层把稳定 ID 用量映射到当前客户端名，本分支不假称端到端完成。

## 定向验证

### 命令与结果

- `go test ./core ./service ./core/usersession -count=1`：全部通过。
- `go test ./core -run 'TestSessionTracker|TestUserSpeedSnapshot|TestSetUserRateChanges|TestUserSessionPageAllocation|TestSetUserRates|TestSavingAnotherUser|TestIPKey' -count=1 -race -timeout 120s`：通过。
- `go test ./core/usersession -count=1 -race`：通过。
- `go test ./service -run 'TestSessionIndexService|TestDynamicLimit|TestValidateDynamicRule|TestApplyChangedRates|TestDynamicManager|TestDynamicReconcile|TestDynamicDBQueries|TestBulkEditPartial' -count=1 -race -timeout 120s`：通过。
- `go vet ./core ./core/usersession ./service`：无输出。
- `git diff --check`：无空白错误。

### 覆盖点

- 建销/清理：`TestSessionTrackerCountsAndForgets`、新增并发建销/读取/关闭测试及索引空表断言。
- 并发连接上限、IP 前缀 `/64` 与 `/24`、超限拒绝不占连接数、dry-run、同 IP 多连接：原测试回跑通过；新增批量 IP 汇总/IP 计数测试。
- 动态限速：原触发/阈值/下降重置/真实间隔/实例与断档回归/到期恢复/规则变更/改名重建测试全过；新增只报告变化账号、到期只报告目标、禁用/删除/改名 reconcile 列表、tick 只查动态账号、按名刷新恢复禁用账号固定限速/清理已删除账号状态测试。
- 失败/重复关闭：`TestSessionTrackerCloseFailureReleasesOnce`（closer 返回错误只释放一次，重复关闭不再调 closer，后续 `leave` 不二次扣减）、`TestSessionTrackerCloseSessionIsOwnedAndIdempotent`。
- 踢会话与无关用户不断线：`TestSessionIndexServiceRealSocksPageCloseAndKick`（隔离小规模 SOCKS，关闭/踢 alice 后 bob 继续回显）、`TestKickUserSessionsUsesOnlyThatUsersIndex`（50 个无关 source 不被关闭/静默）、`TestRegistryIndexFollowsRebindUntrackAndSweep`、`TestCloseUsersIndexCleanup`、并发 Bind/Kick race 测试。
- 读取不吃用量：`TestSessionTrackerBatchUserRuntimeAndForQueries` 与真实 SOCKS 测试在 `GetStats` 排空前后核对累计快照不变。
- 查询成本（合成会话样本，非真实在线容量）：`TestUserSessionPageAllocationIsBounded` 在 2,000 会话（40 用户 × 50）下测得单用户分页 77 allocs，全量 `Sessions()` 15,903 allocs，批量 runtime 179 allocs。

### 对照基准

环境：Apple M5 Pro，darwin/arm64，go1.27.3。夹具：2,000 用户 × 10 会话 = 20,000 个合成会话（每用户独立 IP），`go test ./core -run '^$' -bench 'BenchmarkUserSessionsPageVsFullSessions|BenchmarkBatchUserRuntimeVsFullMaps' -benchtime=200ms -benchmem -count=1`：

| 基准 | ns/op | B/op | allocs/op |
|---|---:|---:|---:|
| `all-sessions`（`Sessions()` 全量复制/格式化） | 7,481,369 | 5,702,273 | 159,903 |
| `single-user-page`（`UserSessions` limit=50，该用户 10 条） | 4,284 | 7,248 | 86 |
| `full-maps-and-speed`（全量连接+IP+速率三份 map） | 677,542 | 760,868 | 80 |
| `batch-50-users`（`UserRuntimeSnapshot` 50 人） | 12,632 | 22,456 | 219 |

说明：以上是单机合成微基准，不含网络与 SQL，不是 5 万/10 万规模 P95 结论；真实容量验收按总单在集成阶段统一进行。

## 未测项与遗留风险

- 未改 `service/stats.go`、`api/`、前端、数据库；04 的 API 契约/分页参数/缓存与 03A 单会话关闭动作待集成接线，旧 `/api/load` 仍会全量读取连接与 IP map。
- 未在 5 万/10 万真实并发连接上跑内存/RSS/GC/FD/锁等待分位数；本分支只验证了合成 2 万会话微基准与隔离小规模 SOCKS。每会话新增一个 `userSessionIndex.live` map 条目和一个 `list.Element`，100k 规模下的额外内存需在集成压测中测量。
- `usersession.CloseUsers(keep)` 仍为入站整体授权更新扫描全部 sources（按语义需要判断 keep 集合），未对大规模 QUIC source 做分片；单人踢除已走索引。
- 动态 tick 的 `name IN` 分块查询（每块 400）在目标数据库的执行计划/索引命中与 10 万动态账号下的 tick 耗时未实测；若全量账号都启用动态策略，仍会按启用数量线性扫描。
- 未修改 `GetStats` 记账与 06 稳定 ID 链路；06 集成时需按上文接线核对动态限速身份与 `client_usage` 的关系。

---

# 第二轮：09 × 06A 核心稳定身份采集与批次确认

## 起点、授权合并与提交

- 工作树/分支：`sui100k-sessions` / `beacon8/sui100k-sessions`，起点 `150d53026c10dd5c14839785edb6aa593507adfd`，干净状态。
- 按本轮授权执行 `git merge --no-ff --no-edit c0d4043f0b3b9938415568be188814c27b84b8d7`（无冲突，合并提交 `a44dea2`）；未合入 02B/C/D 或任何未验收 data 分支。
- 本轮独立提交：
  - `ab0ae69 feat(identity): bind stable client id into protocol auth principals`
  - `8a07ce0 feat(accounting): stable-id traffic batches with ack and legacy GetStats bridge`
  - 本文件所在文档提交。
- 仅改动 `core/` 身份/会话计数相关文件、专门测试与 `docs/100k-sessions.md`；未改 `service/stats.go`、`service/config.go`、数据库、API、cron、前端。

## 已实现接口

### 认证身份（`core/identity` + `Core`）

- `type Principal struct { ClientID uint64; Name string; Index int }`：`ClientID` 是结算键（0 = 非受管/未标识），`Name` 是认证时捕获的展示/历史名；`Managed()` 判断是否绑定客户行。
- `type Registry`：完整授权快照 `name -> client_id`，`Replace(map[string]uint64)` 整体替换（改名/删除旧名消失，同名重建得到新 ID），`Principal(name)` / `Lookup(name)` / `Snapshot()` / `Revision()`。
- `Core.SetClientIdentities(map[string]uint64)`（完整快照）与 `Core.ClientIdentities()`；`NewCore` 把 registry 挂到核心上下文，`NewBox` 在缺失时补空 registry，协议构造与热更新均从该 registry 取当前授权映射，不做每连接查库。
- 上下文工具：`ContextWithPrincipal` / `PrincipalFromContext`（认证成功后在连接/载体会话上下文固定身份）；`ContextWithRegistry` / `RegistryFromContext`。
- 已修改协议认证键，使 `ClientID+Name` 直接嵌入协议服务自己的认证表键中（认证成功返回的就是该键，路由代码不再查名称映射）：
  - VLESS、VMess、Trojan、TUIC、Hysteria、Hysteria2、Shadowsocks multi-user、Snell。
- `SessionTracker` 在建会话时从上下文一次性读取 `Principal`，写入 `Session.ClientID`、`Session.IdentityName`，并挂到该身份专属计数原子；之后改名、删除、同名重建都不影响已建会话。`SessionInfo` 新增可选 `clientId`（旧字段原样保留）。
- 多路复用：协议在认证回调把 `Principal` 放入 ctx 后再进入 mux/路由；mux stream ctx 继承载体认证值，流在载体之后打开仍用载体认证时的身份。隔离实测 VLESS smux：改名/同名重建更新认证表后，旧载体上新开的流仍记旧身份，新载体记新身份。
- TCP/UDP：`RoutedConnection` 与 `RoutedPacketConnection` 都使用同一 ctx 身份捕获路径；UDP 由合成计数测试覆盖。

### 稳定身份计数与批次确认（`core/tracker_usage.go` + `tracker_session.go`）

计数字段全部改为**单调累计**，不再用 `Swap(0)` 清零；读取不消耗，确认用逐键高水位推进。第三轮复审后契约收紧为“**单未确认批次 + 每项每方向只采样一次**”：

- `TrafficBatch { ID, Instance, SampledAt, Inbound []TagTraffic, Outbound []TagTraffic, Users []UserTrafficDelta, Unmanaged []TagTraffic }`
  - `UserTrafficDelta { ClientID, Name, Up, Down }`：按 `(ClientID, Name)` 记录认证时捕获名，结算按 `ClientID` 汇总；同一 ID 改名前后可同时出现不同 Name 的条目（旧会话旧名、新会话新名），总量都归同 ID。
  - `Unmanaged []TagTraffic`：有名字但无稳定 ID 的流量（仅名字协议、静态/非受管用户）以及兼容旧 `t.users` 计数器的直接写入；不得记进任何客户行。
  - 未标识（无用户）流量只进 inbound/outbound 与 session 自身计数。
  - `ID` 每 tracker 以纳秒起点单调递增，另带 `Instance`（跨进程/重启必须同时校验）；空批次也有 ID，可确认一次。
- `SessionTracker.ReadTrafficBatch() TrafficBatch`：每项每个方向只 `Load` 一次，`delta = sampled - acked` 与待确认快照上限来自**同一份采样值**（修复原双 Load 丢量）。返回不可变增量快照（排序在锁外完成），不重置计数。
  - **同一时刻只存在一个未确认批次**：已有 pending 时再次调用 `ReadTrafficBatch()` 原样返回同一 `(Instance, ID, SampledAt, payload)`；不会生成新的重叠 ID。期间新流量留在单调计数中，旧批确认后的下一次读取才以新 ID 只返回增量。
- `SessionTracker.PendingTrafficBatch() (TrafficBatch, bool)`：新增极小只读查询，供 06B 在响应丢失后核对当前待确认批次，不创建新批、不切换模式。
- `SessionTracker.AckTrafficBatch(batchID uint64) bool`：仅当 `batchID` 等于当前 pending 批次时推进其快照包含键的高水位并清空 pending：
  - 确认前失败可重读同一批，期间新量不丢；
  - 确认时新增流量：ack 只推进到旧快照，读后新量在下一批出现；
  - 重复确认、未知 ID、已被新批取代的迟到 ID 返回 `false` 且不改任何水位；
  - `MaxOutstandingTrafficBatches` 兼容常量为 1；已移除旧的 32 批快照驱逐与锁内 warning 日志。
- `SessionTracker.TrafficBatchMode() bool`：是否已切到批次模式。

### 与现有 `GetStats` 的互斥、统一样本来源和面板读数

- 旧 `GetStats() *[]model.Stats` 签名、返回结构、按资源/标签投影、只返回有增量方向、第二次读为空的行为保持。
- **统一样本来源与确认边界**：路由会话的用户级计数不再各写一份旧 name 计数器和 identity/unmanaged 计数器；每个路由会话只把字节写入一个 canonical 用户桶（受管写 identity，非受管/无 ID 写 unmanaged）。旧 `t.users[name]` 只保留零值占位/兼容直接写入，不再挂到路由会话的计数切片。
  - `GetStats` 对 `identities`、`unmanaged`、旧 `t.users` 分别每项每方向只采样一次，按**原展示名**聚合输出 `user` 行，并用同一次采样值推进与 `ReadTrafficBatch/AckTrafficBatch` 完全相同的 ack 水位；因此跨 `GetStats → ReadTrafficBatch` 不会漏计或重计。
  - 默认仍是旧路径；首次 `ReadTrafficBatch()` 切到批次模式后 `GetStats()` 返回空且不消费，避免双重消费方；旧 `GetStats` 先运行会同时推进共享水位，之后切批次不重计。反向切换只能重建核心/Box/tracker。
- 面板只读与身份隔离：
  - `UserSpeedSnapshot` / `UserRuntimeSnapshot`（traffic 字段）/ `userTrafficLocked` 不再直接按 `t.users[name]` 混加。若当前授权 registry 能把 `name` 映射到稳定 `ClientID`，只累计该 ID 的会话（同一 ID 改名前后不同捕获名合并）；旧 42/alice 与新 99/alice 并存时新名字只算 99，旧 42 和同名 `Unmanaged` 流量不计入新客户速率采样。若 registry 存在但名字不是当前受管客户，只返回 unmanaged/legacy 流量；独立 tracker 无 registry 时回退为“该名字最近认证的受管 ID”，且只要存在受管映射就不把 unmanaged/同名旧量混入。无 ID 模式仍按名字展示旧兼容。
  - `Core.NewBox` 自动把核心的 identity registry 指针挂到 tracker（`SessionTracker.SetIdentityRegistry`）；05 需在启动/授权更新时调用 `Core.SetClientIdentities` 才会启用当前 ID 过滤（见接线）。
  - `UserSessions`/`UserRuntimeSnapshot` 的 connections/IP 计数仍按 09 的 name 索引；需要按稳定 ID 统计连接/IP 或限速键时由 05/03 后续接线，本轮只在流量采样与计费归属上隔离。

## 认证到首次计数的竞态边界

- 对上述 8 个协议：身份随用户授权表（协议服务内部的 auth map/slice）一起进入认证匹配；认证成功返回的 `Principal` 已在同一表条目中，随后立即写入 ctx，再延迟路由/多路复用开流/建立会话都不会重新按当前名字认领。实测覆盖：VLESS TCP 改名保持同 ID、同名重建新 ID、旧会话继续到达与关闭余量、VLESS smux 载体认证后改名/重建、合成认证后延迟路由与 UDP。
- 仍存在的边界：
  1. 上游协议服务的 `UpdateUsers` 直接替换普通 map，本身未与本项目锁同步；在极窄的“授权表替换瞬间与并发握手认证”窗口内，单条连接采用旧表还是新表由上游决定，但该表条目内的 `ClientID+Name` 始终成对，不会把旧凭据记到新 ID 或把新凭据记到旧 ID。05 接入时应按完整快照先更新 `Core.SetClientIdentities`，再对受影响入站调用 `Core.UpdateInboundUsers`（或全量重启），并避免对该进程内旧表做部分双写。
  2. 仅能提供名字的协议/入口：AnyTLS（外部模块认证只返回 name）、sing-box 外部 SOCKS/HTTP/Mixed/Naive/ShadowTLS、Shadowsocks Relay 目标模式、未认证/无用户流量，当前一律落 `Unmanaged`（ClientID=0），不会冒充已绑定客户 ID。若要把这些入口也计入 `client_usage`，需 05 配合替换/包装其认证表，使认证结果本身携带 `ClientID`（或上游模块支持），不能用路由时查当前名称替代。
  3. `Core.SetClientIdentities` 只更新授权快照源；正在运行的协议认证表要等 `UpdateInboundUsers`/重启才重建。只调用 Set 不应用入站时，现有连接与新认证仍沿用核心当前有效认证表，这是有意的“跟随有效授权”。

## 06B / 05 服务接线（本轮未改，待集成）

### 06B：`service/stats.go.SaveStats`（及单消费者恢复契约）

1. **服务端只允许一个结算消费者**（单 cron/单 worker），且同一 tracker 同一时刻只有一个 pending 批次。`SaveStats` 用 `batch, ok := st.ReadTrafficBatch()` 取代 `st.GetStats()`；用 `Instance + batch.ID` 作为批次身份，与用量增量/去重进度在**同一数据库事务**提交；提交成功后才调用 `st.AckTrafficBatch(batch.ID)`。
2. 未确认批次必须按**原 `(Instance, ID, payload)`** 重试，不能把再次 `ReadTrafficBatch()` 当作新的独立增量：在 pending 未 ack 时 `ReadTrafficBatch()` 总是返回同一份 payload/ID（`PendingTrafficBatch()` 可在响应丢失后核对）；必须先确认当前批，下一次读取才会以新 ID 只返回新流量。
3. 恢复边界契约（`TestTrafficBatchCommitAckLostRecoveryContract` 覆盖）：
   - 提交成功、确认丢失、新流量到达：用原 `PendingTrafficBatch()`/同 ID payload 重试；确认原 ID 成功后，下一批才出现新流量（不会用新 ID 重投重叠区间）。
   - 提交失败在确认前：不 ack；期间新流量保留，重读同一 pending，确认后下一批只含增量。
   - ack 晚于新流量到达：只推进到旧快照，不吞新量；重复/迟到 ack 返回 false，不影响当前 pending/新批。
4. `batch.Users` 按 `ClientID` 聚合（同名不同 ID 分开，改名前后不同 Name 归同 ID）写 `client_usage`；`Unmanaged` 不写 `client_usage`（如需历史统计可单独按 Tag 写 stats）；`Inbound/Outbound` 投影继续写资源统计。校验 `batch.Instance` 等于当前 tracker 实例，跨核心重启/进程重启不混用实例 ID。
5. 当前 `service/stats.go` 未在本分支修改，仍调用 `GetStats`；因此 06 全链路尚未启用，未宣称端到端完成。service 层既有 `GetUserRates`、`GetSessions`、`SessionIndexService` 面板读取已非破坏性，不受批次切换影响。

### 05：核心身份快照应用

- 在 `ConfigService.syncUserLimits`/核心启动前同步完整 `name -> client_id` 快照调用 `corePtr.SetClientIdentities(identities)`，再 `Start`；`Core.NewBox` 已自动把同一个 identity registry 挂到 tracker，初始协议认证键与面板 ID 过滤同时生效。
- 在 `InboundService.UpdateInboundsUsers` 更新允许列表前，用同一完整授权快照调用 `corePtr.SetClientIdentities`，随后对受影响入站调用现有 `corePtr.UpdateInboundUsers`，使协议认证表的键在同一业务提交流程内换成新 `ClientID/Name`；旧会话、旧载体继续持有旧认证键。
- 删除/禁用/改名由完整快照自动移除旧名；同名重建必须给出新 ID，不能复用旧 ID。删除后清理旧会话仍沿用 09 的 `CloseByInboundUsers`/`KickUserSessions` 按有效授权名集合执行；若要按稳定 ID 踢人或按 ID 统计连接/IP/限速键，需 05/03 后续把 keep 集与 identity 连接起来。
- 未接线前所有流量保持旧的 name 投影（`GetStats`）与 `Unmanaged`，不会错误归到某个客户 ID。

## 本轮复审修复证据（第三轮）

- 起点：`a3c3612eb3548c8051b34b107ceef5e936b1b70e`（干净，不合其他 SHA）。
- 独立提交：`74e1e43 fix(accounting): single-sample traffic reads and shared GetStats/batch boundary`、`4ecf240 test(accounting): synthetic 1k-100k scale micro measurements`、本文件所在文档提交。
- 本轮未改 `service/stats.go`、未启用 06B、未碰其他工作树/真实凭据/外联。

### 缺陷 1：ReadTrafficBatch 双 Load 导致丢量

- 根因：原实现对 inbound/outbound/identities/unmanaged 每项先 `Load` 算 delta，再 `Load` 写 snapshot；网络计数器原子写不持 `t.access`，两次 load 之间到达的字节未进批次却进入 ack 水位。
- 修复：每项每方向只 `Load` 一次，delta 与 snapshot 用同一份采样值；`GetStats` 同样单次采样并推进同一 ack 水位。新增 `TestTrafficBatchConcurrentWritersExactConservation`：并发写原子计数（上下行、identity、unmanaged、inbound、outbound），单消费者逐批累加再 ack，最后留余量，断言每项 `已确认增量 + 余量 == 输入`。
- 修复前复现（提交 `a3c3612` 旧代码，日志 `tmp/06a-fix/before.log`）：
  - `TestTrafficBatchConcurrentWritersExactConservation` FAIL：`inbound/in conserved 296065/297993, want 300000/300000`（上下行丢 3,935 / 2,007 字节）。
  - 旧测试 `TestTrafficBatchConcurrentReadAck` 仅查非空/不 panic，`-race` 无法发现该逻辑丢量；新测试按精确字节守恒。
- 修复后（提交 `74e1e43`，日志 `tmp/06a-fix/after-conservation.log`）：`TestTrafficBatchConcurrentWritersExactConservation` PASS，四项均精确 `300000/300000`，最终排空为空。

### 缺陷 2：GetStats → ReadTrafficBatch 边界与同名面板混算

- 根因：旧实现路由会话同时写 legacy `t.users[name]` 与 identity/unmanaged 两套计数，`GetStats` 先读 `t.users` 后分别读 identities/unmanaged 并推进第二套水位；中间到达的字节会漏计或重计。面板读数按 `t.users[name]` 累积，旧 ID/unmanaged 同名流量会算给新客户。
- 修复：路由会话只写一个 canonical 用户桶；`GetStats` 按原展示名聚合 identity/unmanaged/legacy 增量并共享同一采样边界；panel speed/runtime 用授权 registry 过滤当前稳定 ID（及无 registry 的最近认证 ID 回退），无 ID 模式保持旧展示兼容。
- 修复前复现（旧代码，日志 `tmp/06a-fix/before.log`）：`TestGetStatsToBatchBoundaryConservation` FAIL：`display/alice conserved 568305/576102, want 600000/600000`（旧实现 legacy `0/1727` + batch `568305/574375`，跨边界丢 31,695/23,898 字节）。
- 修复后：`TestGetStatsToBatchBoundaryConservation` PASS，`display/alice 600000/600000`，`inbound/in 800000/800000`、`outbound/direct 800000/800000`；新增 `TestRoutedSessionUsesSingleCanonicalUserBucket`、`TestPanelTrafficExcludesOldAndUnmanagedSameName`（42/alice 旧量、99/alice 新量、无 ID 同名并存时只给当前 99；改名同 ID 合并）、`TestPanelNoIdentityModeAndFallbackStillCompatible`。

### 缺陷 3：重叠批次与单消费者恢复契约

- 修复：`ReadTrafficBatch` 在 pending 未确认时返回同一不可变 `(Instance, ID, payload)`；`AckTrafficBatch` 只接受当前 pending ID；新增 `PendingTrafficBatch()` 查询。移除 32 批快照驱逐与锁内 warning 日志。
- 测试：`TestTrafficBatchReadRetryAndInterleavedAck`、`TestTrafficBatchCommitAckLostRecoveryContract`（提交成功/ack 丢失/新流量到达恢复边界）、`TestTrafficBatchAndLegacyGetStatsAreMutuallyExclusive`、`TestTrafficBatchPanelReadsDoNotConsume` 全部通过；迟到、重复、确认时新增、关闭余量、只读面板原断言保留并按新契约更新。

### 合成规模微测（非落库吞吐/非真实在线）

命令：`SUI_RUN_SCALE_MICRO=1 go test ./core -run TestTrafficAccountingScaleMicro -count=1 -v`（Apple M5 Pro darwin/arm64 go1.27.3；仅合成原子计数，无真实连接）。夹具：N 个受管 identity（active 时每项预置 10/20 字节）+ N/10 个 unmanaged + 10 个 inbound/outbound tag；idle 同规模全零。`items` 是活跃批次条目数，`retained_heap` 为 GC 后近似持有堆（含 map/字符串/计数器，约值）。

| 场景 | N | items | Read | Ack | retained_heap |
|---|---:|---:|---:|---:|---:|
| active | 1,000 | 1,120 | 310.5 µs | 119.1 µs | ~52 KB |
| active | 10,000 | 11,020 | 3.33 ms | 1.31 ms | ~1.23 MB |
| active | 50,000 | 55,020 | 15.39 ms | 4.78 ms | ~5.28 MB |
| active | 100,000 | 110,020 | 26.27 ms | 8.70 ms | ~10.57 MB |
| idle | 1,000 | 0 | 12.6 µs | 292 ns | ~140 KB |
| idle | 10,000 | 0 | 89.5 µs | 250 ns | ~1.22 MB |
| idle | 50,000 | 0 | 401.4 µs | 208 ns | ~5.27 MB |
| idle | 100,000 | 0 | 969.0 µs | 417 ns | ~10.54 MB |

日志：`tmp/06a-fix/scale-micro.log`。微测中 active 100k 的约 26 ms 是单核单次内存批次采样/排序并经 `Ack` 处理，不代表数据库落库吞吐，也不代表 10 万真实连接在线容量；active read 仅用于评估核心采集成本。

### 面板只读与限速采样回归

- `UserSpeedSnapshot`/`UserRuntimeSnapshot`/`UserSessions` 读取不消费计数；动态限速测试与 09 队列全部通过。旧 42/alice 与新 99/alice 并存时，当前名称指向 99 的 speed/runtime 只计入 99；unmanaged 同名流量不计入受管客户；无 ID 模式保持旧展示。
- 认证与真实协议回归：隔离本机 `TestStableIdentityRealVlessRenameRecreate`（TCP）与 `TestStableIdentityRealVlessMultiplexKeepsCarrierAuth`（smux）通过；`go test ./core/... ./service -count=1`、定向 `-race`、`go vet ./core/... ./service`、`git diff --check` 通过。

### 未标记安全回收条件与未测项

- identity/unmanaged/legacy 计数 map 当前不会自动回收，长期多改名/同名重建会增加条目。**可安全回收条件**（尚未实现自动清理）：该键没有仍存活会话（无 future 写入和未关闭路由连接持计数器指针）、当前累计值两方向均等于 ack 水位（无未确认增量）、当前 pending 批次快照不包含该键、且没有正在进行的 `GetStats`/`ReadTrafficBatch`/`Ack` 临界区；满足时可在 `t.access` 内同时删除计数器和对应 ack 水位（未来同键重新从 0 开始不会丢旧量/重复计旧量）。不得删除仍可写入、有未确认字节或仍在 pending snapshot 中的条目；旧 `t.users` 占位也仅在无存活会话且无未确认/历史含义时清理。
- 未持久化窗口不变：core 只提供内存单调计数与单 pending 批次；进程崩溃/核心重启会丢失尚未确认的字节，窗口 = 最后一次成功 ack 到进程丢失之间的未确认量；06B 需按 10 秒周期提交并确认、失败重试、核心重启前尽量结清。
- 其余未测/待下游：`service/stats.go` 06B 未接线；`service/config.go`/`inbounds.go` 05 身份快照同步未接线；VMess/Trojan/Shadowsocks multi/Snell/Hysteria/Hysteria2/TUIC 未逐一跑真实握手；连接/IP 计数仍按名字索引待 05/03；5 万/10 万微测只覆盖核心合成原子计数，不含 SQL/落库/真实网络。

---

# 第四轮：修复 06A 引入的 09 读性能回退

- 起点：`0331ee18e43807a7c898b0634e8e127a1da08c09`（干净，不合其他 SHA）。
- 独立提交：`a7cff64 perf(sessions): index panel traffic by stable id and bound page reads`、本文件所在文档提交。
- 未碰 `service/stats.go`、未接 06B、未改其他工作树/真实凭据/外联/连接/IP 键；单 pending、读写守恒、无 ID 兼容与 `0331ee1` 复审契约保持。

## 根因与有界修前复现

- 根因：`userTrafficLocked` 为每个受管名称遍历全部 `t.identities`；`UserSpeedSnapshot`（含空参数全量）和 `UserRuntimeSnapshot` 在同一个 `t.access` 临界区逐名调用。100k 受管 × 50 行 = 500 万次比较，全量可能 100 亿次，并长时间阻塞建连/关闭/计数。
- 修前小样（仅 `n=1000` 合成映射身份，未跑百亿扫描；日志 `tmp/06a-panel/before-small.log`）：
  - `speed50=493.417µs runtime50=539.458µs full=7.93375ms`（50 行仍逐名扫 1000 个 identity；全量为 100 万元素比较）。
- 修复后索引与路径：
  - `identityByID map[uint64]identityBuckets`：与 `loadOrCreateIdentityCounterLocked`/真实建桶同一路径维护；主桶内联存放，改名历史才追加 `extra` 小切片；复用同一对原子 Counter，不增加每字节锁/第二套记账。
  - `userTrafficLocked(user)`：`registry.Lookup(user)` 或独立 tracker `activeIdentity[user]` O(1) 得到当前稳定 ID，再只汇总该 ID 的改名历史桶；未管/旧名回退只读对应 `unmanaged`/legacy，不扫全体 identity。
  - 全量 `UserSpeedSnapshot(nil)`：`Registry.ForEachName` 访问当前授权名，O(1) 按 ID 汇总桶（O(当前授权数 + 桶数 + unmanaged/legacy)），不再按名二次扫描；改名旧名聚合到当前名且不重复；当前授权名尚无新连接时由 registry 名称与 ID 桶正确给出零或同 ID 旧存量；registry 切换后旧 ID/未管同名不归给新人。
  - 独立 tracker 无 registry：仅在无 registry 时维护 `activeIdentity`/`activeNameByID` 回退（真实 Core 有 registry 时保持空，避免额外常驻 map），同名重建替换旧 ID、改名同 ID 合并旧桶并删除旧名映射；旧无 ID 展示兼容。
  - 明确边界不变：connections/IP/限速键仍按 09 的 name 索引，本任务未扩大到连接/IP/限速键或 05 服务端接线。

## 防退化检查与规模微测

- `TestPanelTrafficMappedRenameHistoryAndRegistrySwitch`：改名同 ID 旧桶计入当前名不重复、授权名登记后尚无新连接时按名/全量正确、registry 切换 42→99 不把旧量算给新人、未管同名分离、批次 ID 归属。
- `TestPanelNoIdentityModeAndFallbackStillCompatible`：无 ID 旧兼容、独立 tracker 同名重建/改名回退。
- `TestRoutedSessionUsesSingleCanonicalUserBucket`、`TestTrafficBatchReadRetryAndInterleavedAck`、`TestTrafficBatchCommitAckLostRecoveryContract`、`TestGetStatsToBatchBoundaryConservation` 等前轮守恒/单 pending 测试全部保持通过。
- `TestPanelTrafficScaleMicro`（`SUI_RUN_SCALE_MICRO=1`，日志 `tmp/06a-panel/after-scale2.log`）：用 `loadOrCreateIdentityCounterLocked` 真实建桶路径 + registry 映射构建 1k/10k/50k/100k 受管身份（每 10 个含一条改名旧桶），另含 N/10 unmanaged 和 10 个 inbound/outbound tag；每次逐项断言 50 行 speed/runtime、全量 speed、批次条目数与 Ack 非空且值精确相等（active 值：主桶 10/20，改名旧桶额外 5/7，unmanaged 3/4）。结果如下（Apple M5 Pro darwin/arm64 go1.27.3；仅合成原子计数，不是真实连接/落库吞吐）：

| N | 50 行 speed | 50 行 runtime | 全量 speed | 批次 Read | 批次 Ack | 批次条目 | 持有堆~ |
|---:|---:|---:|---:|---:|---:|---:|---:|
| 1,000 | 30.1 µs | 15.0 µs | 130.8 µs | 205.1 µs | 95.5 µs | 1,220 | 444 KB |
| 10,000 | 12.7 µs | 12.4 µs | 1.41 ms | 2.39 ms | 711 µs | 12,020 | 4.06 MB |
| 50,000 | 17.2 µs | 17.9 µs | 10.65 ms | 12.54 ms | 4.07 ms | 60,020 | 19.86 MB |
| 100,000 | 20.8 µs | 16.7 µs | 31.23 ms | 27.54 ms | 10.11 ms | 120,020 | 39.33 MB |

  - 对比修前小样（n=1000）：50 行 speed 493 µs → 30 µs，runtime 539 µs → 15 µs，全量 7.93 ms → 0.13 ms；50 行随 N 基本持平（仅随 50 个目标及改名历史增长），全量线性增长。
  - 批次规模微测夹具也改为同一真实建桶路径 + registry 映射（此前未建 map），更新后 active/idle 100k：Read 24.9/1.85 ms、Ack 7.70 ms/500 ns、持有堆约 31.9/32.1 MB；旧微测 10.57 MB 不包含本次 fixture 的 registry 映射、identityByID 索引、t.users 占位与改名历史，不能直接相减当作单索引开销。
  - **锁影响口径**：`UserSpeedSnapshot`/`UserRuntimeSnapshot`/`fullUserTrafficLocked` 在 `t.access` 内完成，表中耗时即锁持有上限；全量 100k 约 31 ms 且同时持 registry 读锁（`Registry.Replace` 会等待），50 行约 12–30 µs；批次 Read 的耗时含锁外排序，锁内时间是其上限，Ack 约 95 µs–10 ms。每字节写入仍仅原子计数、不拿锁。
  - **新增内存口径**：`identityByID` 每受管 ID 一个 map 项（内联首桶 `identityBuckets`，改名额外切片才追加），不复制 Counter；registry 当前快照增加 O(当前授权名) 反向遍历能力但不新增 byID map；真实 Core 有 registry 时不再写 `activeIdentity` fallback map。上表持有堆含 tracker 全部计数/映射、registry 映射、t.users 占位、改名历史与 unmanaged 桶。

## 复核命令

- `go test ./core/... ./service -count=1 -timeout 240s`：通过。
- `go test ./core -run 'TestPanel|TestTrafficBatch|TestGetStatsToBatch|TestStableIdentity|TestSessionTracker|TestUserSpeedSnapshot|TestSetUserRates|TestIPKey|TestUserSessionPageAllocation' -count=1 -race -timeout 240s`：通过。
- `go test ./core -run 'TestStableIdentityRealVless' -count=1 -v`：真实本机 VLESS TCP 与 smux 多路复用通过。
- `go test ./service -run 'TestDynamicLimit|TestSessionIndexService' -count=1 -v`：动态限速与 09 真实 SOCKS 会话/踢人回归通过。
- `go vet ./core/... ./service`、`git diff --check`：通过。

## 剩余边界

- 本轮只修 09 面板读性能与稳定 ID 桶定位；连接/IP/限速键仍按 name 索引，全协议身份真实握手、05 身份快照服务端接线、06B 持久化批次落库仍未接（不宣称 06 全链路通过）。
- 全量 speed 在 100k 合成规模约 31 ms 线性扫描并持 tracker/registry 读锁，这是当前单锁设计代价；50 行页读已与总身份数脱钩。若后续全量快照在更大规模成为瓶颈，可评估分片/增量视图，但本任务不扩范围。
- 规模数据均为合成原子计数微测，不代表真实 10 万连接、落库吞吐或 SQL 性能；未跑真实大连接/外联。

---

# 第五轮：应用竞态修复、单快照读与稳定 ID 窄入口

## 起点、精确合并与提交

- 起点：`6998f0acaa006e916389bc0e4c1197e62f710aac`（工作树干净）。
- 父链/祖先核对：`git merge-base HEAD 8942f55` 为起点 `6998f0a`；`2bbcff85` 的二亲链路含 `6998f0a`，后续为 `2bbcff8 → 14e3575 → 3005f47 → 8942f55`；无其他合并。
- 按授权仅执行 `git merge --no-ff --no-edit 8942f5545e274ffead3abbbbda1c8ee5950c77c6`，合并提交 `d4b83f35045d6561bf0bfa3a00b8d1ee5295cd7e`（无冲突）。此合入仅用于 05/09 复现与适配，不是 05 放行。
- 本轮独立提交：
  - `9ef8d314935bdfe421a636c5b7015b09ba003c33` `fix(sessions): detach sniff buffers so close cannot race cached reads`
  - `ad12df28b385d226e364a0e5520cb4543802a8b7` `fix(sessions): acquire one immutable identity snapshot per panel read`
  - `17dc99b9da82a0726b45619ff758567c762e94e2` `feat(sessions): stable-client-id runtime, paging and isolated close entries`
  - `0d57c699fe52b3cc07f77a79970a23e2dae0e092` `fix(sessions): detach sniffed packet buffers before close`（同类 UDP 缓存连接兄弟路径补齐）
  - 本文件所在文档提交。
- 仅改 `core/tracker_session.go`、`core/tracker*` 专属新增测试、`service/session_index.go`、`service/session_index_stable_id_test.go`、`docs/100k-sessions.md`；未改 `core/identity`、`core/main.go`、`core/inbound_users.go`、`core/protocol`、`service/core_apply*`、`service/config.go`、`service/stats.go`、数据库/API/前端。

## 1. 会话关闭与缓存连接读取竞态修复

- 红灯复现（规划精确命令，日志 `tmp/06a-apply/before-race.log`）：
  ```bash
  go test -race ./service -run '^TestCoreApply(VlessTCPProductionLifecycle|VlessSmuxProductionLifecycle|ApplyFailureRevokesAndRetryRestores)$/^sqlite$' -count=1 -timeout 75s -v
  ```
  三例全部 FAIL，共 5 处 `WARNING: DATA RACE`；调用链 `applyInboundUsersLocked → CloseByInboundUsers → takeSessions → sessionConn.Close → CachedConn.Close` 与 `connectionCopy → rateConn.ReadBuffer → CachedConn.Read` 竞争 `CachedConn.buffer` 可变字段。
- 根因：路由嗅探后的初始字节由 `sing/common/bufio.CachedConn` 包装在连接链中；它的 `Read` 在首次读取时写 `buffer=nil`、`Close` 也写 `buffer=nil`，二者没有同步。`sessionConn.Close` 经计数器/限速包装向下调用 `CachedConn.Close`，与 copy goroutine 读并发；这不是依赖标记可忽略的问题，单会话关闭、`CloseByUser`、`CloseByUser`/整入站/停核应用等所有走 `sessionConn` 关闭的路径都会触发。
- 第一次修复后复测仍有 2 处 race（日志 `tmp/06a-apply/after-race-1.log`）：`absorbCachedStreamBuffers` 深入遍历到 `deadline.Conn` 之下的 PROXY 预处理器 `CachedConn`，与 sniff 超时遗留的 `deadline.reader.pipeRead` goroutine 并发 `Read`；确认边界后停止穿透 `*deadline.Conn`/`*deadline.SerialConn`（及 packet 对应类型）。第二次复测三例通过（`tmp/06a-apply/after-race-2.log`）。
- 最终会话层方案（`cachedStreamConn`/`cachedPacketConn`）：
  - 在 `RoutedConnection`/`RoutedPacketConnection` 建立 copy goroutine **之前**，沿上游包装链（含其他 trackers 的 `CounterConn`/`connTracker`）把路由初始 sniff 缓冲用 `ReadCached()`/`ReadCachedPacket()` 脱离 `CachedConn`，由会话专属包装接管并按原顺序回放；不改上游依赖、不 sleep、不屏蔽 race、不改断言/跳测试。
  - 包装内 mutex 只保护**有界内存拷贝**与缓冲所有权，绝不在阻塞的底层 `Read`/`Write`/`Close` 上持锁；关闭时先在锁内摘下待释放缓冲、锁外只释放一次，再关闭底层连接，因此能及时打断阻塞 I/O，不会死锁/重复释放/泄漏。
  - 保留 `ReadBuffer/WriteBuffer/WriteTo/ReadFrom/ReadCached/Upstream/ReaderReplaceable/WriterReplaceable/UpstreamReader/UpstreamWriter` 语义：缓存耗尽后可按原快路径替换为底层连接；多缓冲按原顺序拼接；写路径不受影响；逐字节守恒。
- 定向控制测试（`core/tracker_cached_conn_test.go`，均 `-race` 通过）：
  - `TestCachedConnAbsorbMultiBufferAndByteConservation`：嵌套两个 `CachedConn` + 外层模拟 tracker 包装，读 `abcd`+实时 `ef`，写 `123`，批次精确统计 up=6/down=3（unmanaged/inbound/outbound 一致）。
  - `TestCachedConnCloseInterruptsBlockedReadAndIsIdempotent`：可控同步点确保已阻塞在底层 `Read` 后才 `CloseSession`，关闭立即返回并打断读、重复关闭无害、会话/计数清理、关闭前缓存字节保留。
  - `TestCachedConnSiblingClosePathsDoNotKickUnrelatedUser`：`CloseSession`、`CloseByUser`、`CloseByInboundUsers`、`CloseByInbound` 四条路径都打断 alice，bob 的缓存前缀与实时长连接保持不断。
  - `TestCachedPacketConnAbsorbAndCloseDuringRead`：UDP 初始 sniff 包缓存与阻塞 `ReadPacket` 关闭打断。
- 双库真实 -race 复验（最终 HEAD，日志 `tmp/06a-apply/after-race-both.log`）：隔离 SQLite + 私有 Unix socket PG17（`listen_addresses=''` 禁 TCP，`LC_ALL=C`），`TestCoreApplyVlessTCPProductionLifecycle`、`ApplyFailureRevokesAndRetryRestores`、`VlessSmuxProductionLifecycle` 的 `sqlite`/`postgres` 六项全 PASS，0 DATA RACE；原日志见 `tmp/06a-apply/after-race-both.log`。证据目录：`/Users/yuzai/Tools/ip_api/backups/s-ui-custom-apply-review-8942f55/` 为规划侧修前记录。

## 2. 面板读取单次 immutable 身份快照

- 修前红灯（`TestPanelReadsUseSingleImmutableIdentitySnapshot`，日志 `tmp/06a-apply/snapshot-before.log`）：并发 `Registry.Replace` 下同一 50 行 speed 页出现 `{Up:20 Down:2}` 与 `{Up:10 Down:1}` 混算。
- 修复（`ad12df2`）：`UserSpeedSnapshot`/`UserRuntimeSnapshot` 在进入 `t.access` 后**只 Acquire 一份** `*identity.Snapshot`，把同一快照传遍 `userTrafficLocked`、`fullUserTrafficLocked`、`ForEachName` 与所有 `Lookup`；不再在循环中对活 registry 重复取锁，整个页面/全量读取属于同一授权版本。无 registry 的独立 tracker 仍走原 `activeIdentity` 回退，无 ID 兼容不变。
- 回归覆盖：
  - 快照测试同一页 speed/runtime 与全量 speed 500 轮并发切换全一致，无混算。
  - 既有 `TestPanelTrafficMappedRenameHistoryAndRegistrySwitch`（改名同 ID、当前名尚无新连接、42/99 同名切换、unmanaged 同名分离）、`TestPanelTrafficExcludesOldAndUnmanagedSameName`、`TestPanelNoIdentityModeAndFallbackStillCompatible` 全通过。
  - `SUI_RUN_SCALE_MICRO=1` 带真实建桶与 registry 映射的 1k/10k/50k/100k 微测（`tmp/06a-apply/after-scale.log`）继续逐项断言非空且精确：50 行 speed `29.6/13.5/21.0/22.7 µs`、50 行 runtime `17.9/12.7/12.6/11.7 µs`、全量 speed `0.16/1.37/12.56/33.37 ms`、批次 Read `0.20/2.55/13.39/29.45 ms`、Ack `0.09/0.78/4.42/13.62 ms`，持有堆约 `444KB/4.06MB/19.68MB/39.47MB`；与第四轮基线同量级，无性能回退（仍仅合成原子计数微测，不是落库/真实在线）。
  - 守恒测试 `TestTrafficBatchConcurrentWritersExactConservation`、`TestGetStatsToBatchBoundaryConservation` 与单 pending 重试契约继续通过，未消费计费批次。

## 3. 稳定 ID 窄入口（09 继续）

### 核心 `SessionTracker`

- `ClientRuntimeSnapshot(clientIDs []uint64) ClientRuntimeSnapshot`
  - 返回 `{Running, Instance, SampledAt, Clients []ClientRuntime}`；`ClientRuntime{ClientID, Connections, IPCount, IPs, Up, Down}`。
  - 按请求顺序去重返回非零 ID（`0` 为 unmanaged，不可按 ID 寻址，跳过）；未知 ID 返回零值项且 `IPs` 为空切片。
  - 连接数取 `clientSessions[ClientID]` 索引；IP 取 `clientIPs[ClientID]` 索引（与会话 name 索引独立，新增 per-ID IP 索引）；流量按 `identityByID[ClientID]` 汇总该 ID 改名前后所有捕获名桶，复用同一原子计数；只读不消费 batch/GetStats。
- `ClientSessions(clientID uint64, beforeID uint64, limit int) ClientSessionPage`
  - 返回 `{ClientID, Running, Total, Sessions, NextCursor, SampledAt}`；按稳定 ID 索引，最新的在前（ID 降序），`limit<=0` 默认 50，最大 200；`beforeID`/`NextCursor` 分页，游标会话已关闭时按 ID 回退过滤；`ClientID=0` 返回空可用页。
- `CloseClientSession(clientID uint64, sessionID uint64) (bool, error)`
  - 只在会话属于该稳定 ID 时移除并关闭（锁外 close）；跨 ID、旧凭据会话、同名新人、同名 unmanaged 返回 `false,nil`；重复关闭返回 false；closer 错误向上返回但计数已释放。
- `CloseClientSessions(clientID uint64) int`
  - 关闭该稳定 ID 所有捕获名下的路由会话，返回关闭数；不触碰其他 ID/同名 unmanaged。
- 兼容：原 `UserSpeedSnapshot`/`UserRuntimeSnapshot`/`UserSessions`/`CloseSession`/`CloseUserSessions`/`CloseByUser`/`GetStats`/`ReadTrafficBatch` 等签名与语义保持。

### 服务窄入口 `SessionIndexService`

- `ClientRuntimeSnapshot(clientIDs []uint64) core.ClientRuntimeSnapshot`
- `ClientSessions(clientID uint64, cursor string, limit int) (core.ClientSessionPage, error)`
- `CloseClientSession(clientID uint64, id string) (bool, error)`
- `CloseClientSessions(clientID uint64) (int, error)`

**sampledAt / 可用性约定**：core tracker 存在时 `Running=true`、`SampledAt` 为 Unix 毫秒、`Instance` 标识本次核心代次；core 未运行时 service 返回 `Running=false`、`SampledAt=0`、`Clients/Sessions` 为空，调用方不得把 0 当真实零用量。速率由调用方用同一 `Instance` 的连续两次 `Up/Down` 快照除以真实时间间隔计算。关闭/分页非法操作分别返回明确错误（非运行时 `core is not running`；`clientID=0` 的关闭动作/非法游标报错）。

调用样例：

```go
svc := &service.SessionIndexService{}
runtime := svc.ClientRuntimeSnapshot([]uint64{42, 99})
page, _ := svc.ClientSessions(42, "", 50)
next, _ := svc.ClientSessions(42, fmt.Sprint(page.NextCursor), 50)
closedOne, _ := svc.CloseClientSession(42, page.Sessions[0].ID)
closedAll, _ := svc.CloseClientSessions(42)
```

隔离与不消费验证（`core/tracker_client_index_test.go`、`service/session_index_stable_id_test.go`）：旧 42/alice、改名 42/alice2、同名新 99/alice、同名 unmanaged 五类并存时，42/99 runtime 的连接/IP/流量分开，ID42 合并改名历史，ID99 不含旧量；按 ID 分页/关闭不影响同名 99 或 unmanaged；`ClientRuntimeSnapshot`/`ClientSessions` 后读取批次仍包含完整 up/down，验证不消费计费批次；未具备能力明确待接线：协议级多路复用载体会话（`core/usersession` 仍按名字索引）未按 ID 踢，连接/IP/限速键仍按 name，API/前端 04 与 05 身份下发/06B 未接。

## 复核命令

- `go test ./core/... ./service -count=1 -timeout 240s`：通过（日志 `tmp/06a-apply/full-core-service.log`）。
- `go test ./core -run 'TestCachedConn|TestCachedPacketConn|TestPanel|TestTrafficBatch|TestGetStatsToBatch|TestStableIdentity|TestClientIndex|TestSessionTracker|TestUserSpeedSnapshot|TestSetUserRates|TestIPKey|TestUserSessionPageAllocation' -count=1 -race -timeout 240s`：通过（日志 `tmp/06a-apply/final-core-race.log`）。
- 双库 -race 三例（SQLite + PG17 私有 socket 禁 TCP）：六项全 PASS（`tmp/06a-apply/after-race-both.log`）。
- 真实本机 VLESS TCP/smux（`TestStableIdentityRealVless*`）、动态限速与服务 09 SOCKS 回归：通过。
- `go build ./...`、`go vet ./core/... ./service`、`git diff --check`：通过（`tmp/06a-apply/build.log`、`vet.log`）。

## 复核后剩余边界

- 05 分支未改 `service/core_apply*`，本轮只是适配其关闭路径并修复 tracker 侧竞态；05 自身生产语义/放行、06B 持久结算、04 API/前端仍未接线，不称 06 全链路通过。
- 协议级 mux 载体会话（VLESS/VMess/Trojan/Shadowsocks 多路复用载体、QUIC 等）仍在 `usersession` 按名字索引；稳定 ID 关闭目前只涵盖路由会话，按 ID 踢载体需 05/协议层接线。
- 连接/并发限制、IP 限制、限速键仍按 name；本轮仅把按稳定 ID 查询与关闭的窄入口做好，未扩大到限制键或全协议。
- PG17 仅跑三例双库 -race 与相关定向；5 万/10 万真实并发、持久化吞吐、其他协议真实握手未测；规模数字均来自合成原子计数微测。

---

# 第六轮：迟到连接撤权、缓存缓冲生命周期与非透明包装边界、摘要轻量路径

## 起点与提交

- 起点：`b95fd83dbd47c02942ad2d20ce1aa6456bc1ce61`（干净，未合其他 SHA；本轮无合并）。
- 独立提交：
  - `11d25d987e94eab1da058be48644327f6cee52f0` `fix(sessions): close late revoked connections before copy and attach closer under lock`
  - `acb3afe99d62380e14c05846a6a2c27c2672ffba` `fix(sessions): hold managed buffers through writes and absorb only transparent cache chains`
  - `b704f95ea085a1a916e25fbd9c8071e81503c04b` `perf(sessions): add stable-id runtime summary path without per-IP detail copy`
  - 本文件所在文档提交。
- 仅改 `core/tracker_session.go`、`core/tracker*` 新增专属测试、`service/session_index.go`、`service/session_index_stable_id_test.go`、`docs/100k-sessions.md`。

## 1. 迟到连接与并发撤权竞态

- 修前红灯（测试 `TestLateConnectionRevokedDuringAbsorbIsClosedBeforeReturn`、`TestLatePacketConnectionRevokedDuringAbsorbIsClosedBeforeReturn`，日志 `tmp/06a-apply/late-before.log`）：用可控 `pauseUpstreamConn`/`pausePacketUpstreamConn` 在 absorb 的 `Upstream()` 处暂停，session 已由 `newSessionWithContext` 在锁内发布但 `session.closer` 尚未赋值；并发撤权移除索引后，暂停释放的迟到连接仍可读出缓存字节（TCP `n=1`、UDP `"p"`）。撤权路径 `CloseByInboundUsers` 当时因 nil closer 的 `takeSessions` 计数为 0；存在幽灵连接与 `closer` 字段竞争风险。
- 修复：
  - 新增 `attachSessionCloser`：在 `t.access` 同一把锁内确认 `t.sessions[session.ID]` 仍是该 session 后才赋值 `session.closer`；若撤权已先移除会话则返回 false，`RoutedConnection`/`RoutedPacketConnection` 在交给 copy **之前** 调用 `tracked.Close()` 关闭底层连接并取消 rate context。
  - 不在全局锁内做 `absorb`、Upstream、Close 或阻塞 I/O；`newSessionWithContext` 仍先发布索引，使撤权能抢先发现并移除；迟到 attach 失败时自行关闭，无幽灵、无重复计费/计数泄漏；重复关闭仍幂等（`leave` 仅释放一次，已移除会话不二次扣减）。
  - `takeSessions` 改为返回实际移除的 session 数（同时锁外关闭已挂载 closer），因此撤权先于 attach 时 `CloseByInbound`/`CloseByInboundUsers` 计数为 1，与 `CloseByUser`/`CloseClientSessions` 语义一致；`CloseSession`/`CloseClientSession` 错误语义保持。
- 测试覆盖（`-race` 通过，日志 `tmp/06a-apply/late-after.log`）：TCP 的 `CloseByUser`、`CloseByInboundUsers`、`CloseClientSessions`、`CloseClientSession` 四条并发撤权路径与 UDP `CloseClientSessions` 均在撤权先抢到时关闭迟到连接、返回后不可读、索引/计数清零、重复撤权不再发现幽灵。

## 2. WriteBuffer 托管缓冲生命周期与 absorb 边界收敛

- 修前红灯（测试 `TestCachedStreamWriteBufferHoldsBufferUntilWriteCompletes`、`TestCachedStreamWriteBufferShortWriteAndError`、`TestAbsorbSkipsNonTransparentUpstreamTransform`，日志 `tmp/06a-apply/adapter-before.log`）：
  - 非 `ExtendedWriter` 分支在 `Write` 前 `buffer.Release()` 令托管缓冲立即归零/回池：阻塞 Write 期间 `buffer.Len()==0`；短写（`n<len,nil`）返回 `nil` 而非 `io.ErrShortWrite`。
  - `absorbCachedStreamBuffers` 沿任意 `Upstream()` 穿透非透明大写入包装，把下层缓存直接提到上层，绕过上层转换（测试 `upperConn` 应输出 `ABC` 却得到原始 `abc`）。
- 修复：
  - `cachedStreamConn.WriteBuffer` 在非 `ExtendedWriter` 时复用 `bufio.ExtendedWriterWrapper`：缓冲持有到 `Write` 返回后由适配器 defer 释放一次；通过小型 `shortWriteGuard` 将 `n<len && err==nil` 转成 `io.ErrShortWrite`，错误路径只释放一次，空白/短写/错误语义有测试。
  - `ReadBuffer` 复用 `bufio.ExtendedReaderWrapper`（缓存路径包当前 cachedStreamConn、底层非扩展路径包底层 Conn），删除原来的手写读取循环；缓存耗尽后仍走底层 `N.ExtendedReader` 快路径。
  - absorb 不再沿任意 `Upstream` 穿透：只处理 route 创建的连续 `CachedConn`/`CachedPacketConn` 链及其上方的已知透明包装（`*bufio.CounterConn`/`*bufio.CounterPacketConn`、`trafficcontrol.Tracker`、同时声明 `ReaderReplaceable=true` + `WriterReplaceable=true` 的透明包装），遇到 `deadline.Conn`/`deadline.PacketConn` 或第一个非透明/非缓存包装即停止；不绕过解码/计数/限速/读语义，不触碰上游依赖缓存或协议。
  - 复核测试：`TestAbsorbSkipsNonTransparentUpstreamTransform`（非透明 `upperConn` 缓存输出 `ABC`）、`TestAbsorbThroughRealCounterWrapperAndReadBufferSemantics`（真实 `bufio.NewInt64CounterConn` 包装 + 双层缓存 `ab`/`cd` 顺序 + 2 字节小缓冲 `ReadBuffer` 得到 `efgh`）、原多段顺序/字节守恒/短读关闭/真实 VLESS TCP/smux 全部通过。

## 3. `ClientRuntimeSnapshot` IP 摘要轻量路径

- 新增核心 `SessionTracker.ClientRuntimeSummarySnapshot(clientIDs []uint64) ClientRuntimeSnapshot` 与服务 `SessionIndexService.ClientRuntimeSummarySnapshot(clientIDs []uint64) core.ClientRuntimeSnapshot`：
  - 与详情方法使用同一 stable-ID 样本（同 `Running/Instance/SampledAt/Connections/Up/Down`），锁内只 `len(t.clientIPs[id])` 取 `IPCount`，不复制/排序 IP 明细，`IPs` 固定为空切片；未知 ID 仍返回零值项，`ClientID=0` 忽略，core 停止时 `Running=false`、`SampledAt=0`、`Clients` 空，不消费计费批次。
  - 原 `ClientRuntimeSnapshot` 详情方法/字段/测试保持不变；调用边界：页面/客户列表每两秒轮询用 Summary，只有真正展示 IP 明细时才调用详情方法。摘要/详情共用一个内部实现按 `includeIPs` 分支，避免重复逻辑。
- 验证：
  - 功能对等：`TestClientRuntimeSummaryMatchesCountsAndSkipsIPDetails` 与 `service/session_index_stable_id_test.go` 校验与详情逐项相同（连接/IP 数/流量），摘要无 IP 明细、详情仍带 3/2/1 条 IP；旧 42/99/unmanaged 隔离与批次不消费断言保留。
  - 成本独立：`TestClientRuntimeSummaryCostIndependentOfIPDetailCount` 50 客户×20 IP 与 50×500 IP 摘要均 6 allocs/次，不变；同规模详情 500 IP 为 25,256 allocs/次。
  - `SUI_RUN_SCALE_MICRO=1` 微测（日志 `tmp/06a-apply/summary-scale.log`，Apple M5 Pro，仅合成 IP map）：50 客户每客户 200/1000/5000 IP 时摘要 alloc 恒 8,520B，耗时约 47.7µs（首次）/3.3µs/3.9µs；详情 1.34ms/5.06ms/26.5ms、分配 1.23MB/5.74MB/28.59MB，随 IP 明细线性增长。
  - 基准（`tmp/06a-apply/summary-bench.log`，50 客户×1000 IP）：summary 9.1µs/op、8,520 B/op、6 allocs/op；detail 6.26ms/op、5.73MB/op、50,258 allocs/op。均仅内存合成微测，不是数据库/真实在线数据。

## 复核命令与结果

- `go test ./core/... ./service -count=1 -timeout 240s`：通过（`tmp/06a-apply/full-core-service-round6.log`）。
- `go test ./core -run 'TestLateConnectionRevoked|TestLatePacketConnectionRevoked|TestCachedStreamWriteBuffer|TestAbsorbSkipsNonTransparent|TestAbsorbThroughRealCounter|TestCachedConn|TestCachedPacketConn|TestClientRuntimeSummary|TestClientIndexStableID|TestPanel|TestTrafficBatch|TestGetStatsToBatch|TestStableIdentity|TestSessionTracker|TestUserSpeedSnapshot|TestSetUserRates|TestIPKey|TestUserSessionPageAllocation' -count=1 -race -timeout 240s`：通过（`tmp/06a-apply/round6-core-race.log`）。
- 原三例 SQLite + 私有 Unix socket PG17（`listen_addresses=''` 禁 TCP）`-race` 六子项全 PASS、0 DATA RACE（`tmp/06a-apply/final-race-both.log`）。
- `TestStableIdentityRealVless*` 真实本机 VLESS TCP/smux、服务动态限速与 09 SOCKS 回归、`go build ./...`、`go vet ./core/... ./service`、`git diff --check`：通过。

## 仍未放行/待下游

- 05 未放行；06B/API/前端未接线；协议级 mux 载体会话与连接/IP/限速键仍按 name，需后续插件/05 接线。
- `absorb` 对未知非透明包装采取保守停止（不绕过变换），因此此类包装若自身与并发 Close 不安全不在缓存吸收范围；实际已登记透明链（Counter/Stats/route cache）由本轮和原真实 VLESS 路径覆盖。
- 其余协议真实握手与 5 万/10 万真实并发仍未测；本轮所有规模/成本结论为合成原子/内存微测，不代表落库吞吐或真实在线容量。

---

# 第七轮：嗅探缓存外层计数守恒、稳定 ID 协议载体关闭入口与真实 VLESS smux 验证

## 起点与提交

- 起点：`ffb1abdba1496bd9375694a0b2d5cbf92bbeeed9`（干净；未合并其他 SHA，未动 main/推送/发布/版本）。
- 独立提交：
  - `2275e7e068a394dc4a36d4d7ac816dd19c4f31e3` `fix(sessions): retarget sniff caches in place below outer counter wrappers`
  - `9ed9fa14a053dd946e49f889ca9ff5c3c333e833` `feat(sessions): close protocol carriers by captured stable client id`
  - `b3ccef2467b82dad03525df10d1174c2748d2bdf` `test(sessions): verify stable-id carrier isolation and service kick wiring`
  - 本文件所在文档提交。
- 本轮写区：`core/tracker_session.go`、会话/载体专属测试、`core/usersession/`、`core/inbound_users.go` 窄入口、授权八协议目录内的身份绑定/载体生命周期、`service/session_index*`、`docs/100k-sessions.md`。

## 1. 嗅探缓存吸收绕过外层计数器的根因修复

- 根因：`core/box.go` 的 `trafficManager` 与 v2ray stats 包装先于 `sessionTracker` 安装（`RoutedConnection`/`RoutedPacketConnection` 外层的 `trafficcontrol.Tracker`、`CounterConn`/`CounterPacketConn`）。原实现把 `CachedConn`/`CachedPacketConn` 内层缓存提取到最外层，导致已探测缓存字节落在原有外层计数器之外，外层只统计后续新读，内外层流量不守恒；若缓存留在外层计数之后又存在缓存变量被并发 Close/Read 改写的竞态。
- 修前红灯（`core/tracker_cached_counter_test.go` 新用例，先运行失败）：外层真实 `atomic.Int64` 计数器在读取双层缓存 `ab`+`cd` 后仍为 `0, want 4`；短读关闭时为 `0, want 1`；UDP 包/字节计数为 `0/0, want 3/1`。确认外层计数漏记缓存字节。
- 修复：不再把缓存搬到外层，而是沿透明包装链（连续 `CachedConn`/`CachedPacketConn`、`*bufio.CounterConn`/`*bufio.CounterPacketConn`、`trafficcontrol.Tracker`、双 Replaceable 已知透明包装）找到缓存点，用 `retargetCachedConnChain`/`retargetCachedPacketChain` **原地替换**缓存点内部嵌入的 `Conn`/`PacketConn` 为只服务已捕获缓冲的 `cachedStreamConn`/`cachedPacketConn`，再回退到原底层连接。缓存仍在原外层计数器/变换之内：每个缓存字节按读取顺序恰好被内外层各计一次，未读缓存不预记账，短读/关闭语义保留，且不再触碰可变的 `CachedConn.buffer`（原 Close/Read 竞态不回归）；遇 `deadline` 或非透明 `Upstream` 变换即停。
- 绿灯（`-race`，日志 `tmp/06a-carrier/counter-after.log`）：真实外层流计数器（`ab`+`cd`、1 字节短读、随后活流 `efgh`、写入 `123`）内外层精确一致；`unread-close`/`short-read-close` 不预记未读字节；真实外层 UDP 包/字节计数与关闭无泄漏；真实 `trafficcontrol.NewManager()` tracker 计数正确且关闭后 `ConnectionsLen()==0`；既有非透明变换跳过、真实 VLESS TCP/smux 守恒继续通过。

## 2. 稳定 ID 协议载体关闭入口（05 交接面）

### `core/usersession` 注册表与协议绑定

- 新增 `ClientCloser` 接口：
  ```go
  type ClientCloser interface {
      CloseClientSessions(clientIDs []uint64) int // 永久撤权，未定位到 closer 时静默到完整 blockTimeout
      KickClientSessions(clientID uint64) int     // 主动踢仍在授权用户，未定位时仅 kickMuteWindow
  }
  ```
- 注册表新增按捕获 `ClientID` 的 `byClient` 索引与代次 `token`：
  - `TrackIdentity(principal, source, closer) uint64`：认证成功后一步发布 `user + clientID + closer` 并清理旧同 source 屏蔽，取代 `Track`+`Bind` 两步窗口，返回代次 token；
  - `BindIdentity(principal, source)`：旧有无 closer 绑定兼容入口；
  - `Unregister(source, token)`：仅当 token 仍匹配当前代次才移除，迟到的旧载体回调不会删除或解除新注册的 source；且不清理 `blocked`，旧撤权回调不能解除新屏蔽；
  - `CloseClients(clientIDs []uint64) int` / `KickClient(clientID uint64) int`：只查 `byClient`，去重并忽略 `ClientID=0`，锁内挑出条目，closer 一律锁外执行；未定位 closer（含 `ErrNotClosed`）按永久 `blockTimeout` 或临时 `kickMuteWindow` 屏蔽，且仅当 source 仍属于同代次时才重新屏蔽；
  - 空闲清扫保留仍持有 closer 的活载体，不让清扫遗忘在途 mux/QUIC 载体；旧 `Bind`/`Track`/`Untrack`/`CloseUsers`/`KickUserSessions` 按名入口保持兼容。
- 协议接线（仅在认证后使用捕获 `identity.Principal`，不由最新用户名反推 ID）：
  - 多路复用载体会话：VLESS、VMess、Trojan、Shadowsocks multi 的 smux `Destination` 分支改为 `TrackIdentity(effective, source, conn)` + `defer Unregister(source, token)`；
  - QUIC 协议：TUIC、Hysteria、Hysteria2 的连接与数据报路径均改为 `TrackIdentity(principal, source, closer)`；
  - 以上协议均实现 `ClientCloser` 并由 `Core` 统一调用；`ClientID=0` 同名 unmanaged 永不按 ID 命中。
- **AnyTLS 明确暂不支持**：AnyTLS 认证只返回字符串用户名，当前上游未把稳定 `Principal` 嵌入其认证上下文，无法证明稳定 ID 能固定到凭据而不改变外部协议/旧用户名语义；本轮不伪造按名映射，保持 legacy 按名入口，留待 05 与 AnyTLS 认证层引入凭据级稳定 ID 后再接。外部 SOCKS/HTTP/Mixed/Naive/ShadowTLS/Relay 仍为 unmanaged（`ClientID=0`）；Relay 不在此轮范围。QUIC 若 `Closer(source)` 返回 `ErrNotClosed`（会话已迁移地址/无法定位）按上述永久或临时兜底屏蔽，无法承诺关闭已迁移地址上的载体。QUIC 路径无退出回调清理 source 条目（条目不参与清扫），会在后续载体生命周期轮次补显式过期/注销；此为已知边界。
- Core 入口 `core/inbound_users.go`：
  - `(*Core).CloseClientCarriers(clientIDs []uint64) int`：去重忽略 0，单次遍历 inbound 调各协议 `ClientCloser` 实现（接口见上；`CloseClientSessions` 批量）。
  - `(*Core).KickClientCarriers(clientID uint64) int`：主动踢单 ID，单次遍历 inbound。
- 服务入口 `service/session_index.go`：
  - 既有 `SessionIndexService.CloseClientSessions(clientID)` 现在同时关闭路由会话并调用 `core.KickClientCarriers(clientID)`，保持**主动踢**（临时）语义；
  - 新增 `SessionIndexService.RevokeClientSessions(clientIDs []uint64) (ClientSessionRevokeResult, error)`：
    ```go
    type ClientSessionRevokeResult struct {
        RoutedSessions  int
        CarrierSessions int
    }
    ```
    路由会话按唯一定位 ID 逐个关闭，协议载体一次 `CloseClientCarriers(ids)` 批处理；`0` 忽略，重复/不存在返回 0，核心未运行返回错误。
- 05 接线样例（业务授权更新仍由 apply owner 负责：永久撤权/凭据变更时先更新用户表再调用批量撤权；用户仍授权仅踢下线用 `CloseClientSessions`）：
  ```go
  ids := removedOrChangedStableIDs // []uint64，非 0 稳定 ID
  result, err := (&service.SessionIndexService{}).RevokeClientSessions(ids)
  // result.RoutedSessions / result.CarrierSessions 给出关闭范围
  ```
  本 API 只关闭会话与协议载体，不修改认证表/持久化用户；05 生产逻辑未改，仍由 apply owner 接线。

## 3. 测试与前/后验证

- 可控注册表红灯/绿灯（`core/usersession/client_identity_test.go`，`-race` 日志 `tmp/06a-carrier/usersession-race.log`）：撤权前旧 `42/alice`、旧 `42/alice-renamed`、新 `99/alice`、同名 unmanaged 载体均已注册存活；`CloseClients([0,42,42])` 只关闭旧 42 两个捕获名条目，99 与 unmanaged 保持可用且可继续使用；重复撤销返回 0；real rename 合并关闭；无 closer 与 `ErrNotClosed` 下永久 `blockTimeout` 与临时 `kickMuteWindow` 区分；source 复用旧 `Unregister` 无效、旧 `ErrNotClosed` 回调不屏蔽新注册；清扫保留带 closer 活载体；并发 Bind/Unregister/Close/Kick `-race` 无竞态且索引无残留。
- 真实环回 VLESS smux（`core/tracker_carrier_e2e_test.go`，日志 `tmp/06a-carrier/vless-smux-carrier.log`）：
  - `TestStableIDCarrierRevokeRealVlessSmuxIsolation`：执行撤销前同时存在活跃载体旧 42/alice（uuid1）、新 99/alice（uuid2）、同名 unmanaged（uuid3）；`CloseClientCarriers([0,42,42])` 只关旧 42；旧载体已有连接断开且无法再新开流；新 99 与 unmanaged 既有连接与新开流均正常；再次撤销 42 返回 0；精确断言 42/99/unmanaged 的 up/down 计费守恒且旧 42 字节不归到 99；随后 `KickClientCarriers(99)` 主动踢后仍授权客户端可立即重连并恢复计费。
  - `TestStableIDCarrierRevokeRealVlessSmuxRename`：同一 ID77 旧名与新名两个活跃载体在撤销前都存在，一次 `CloseClientCarriers([77])` 关闭 2 个已捕获名载体，路由会话清零，重复调用 0。
- 服务接线真实 VLESS 环回（`service/session_index_carrier_test.go`，日志 `tmp/06a-carrier/service-vless-carrier.log`）：`CloseClientSessions(42)` 同时关闭路由会话与协议载体并保持临时踢语义（同凭据立即重连成功）；`RevokeClientSessions([0,42,42])` 返回 routed/carrier 范围，重复调用 0。
- 服务批量隔离（`service/session_index_stable_id_test.go`，`-race` 日志 `tmp/06a-carrier/race-service.log`）：同名的 ID42、ID99、unmanaged 路由会话，批量撤权只关 42，99/unmanaged 保留，重复/空/0 行为正确，核心停止明确报错。
- 其他协议分类：`go test ./core/...` 编译全部协议包并运行共享注册表/核心包测试；VMess、Trojan、Shadowsocks multi、TUIC、Hysteria、Hysteria2 为**编译通过 + 共享注册表合成/可控用例覆盖（本验证未做各自真实握手/tun/QUIC 网络测试）**；VLESS 为真实环回 smux 测试；AnyTLS 不支持稳定 ID 载体关闭（原因见上）；无真实 5 万/10 万并发、无真实 06B 落库吞吐结论。
- 后端命令与结果：
  - `go test ./core/... ./service -count=1 -timeout 240s`：通过（`tmp/06a-carrier/full-core-service.log`）。
  - 定向 `-race`（`core/usersession` 全量 + core 载体/缓存/迟到撤权/面板/批次/身份/运行时摘要等）：通过（`tmp/06a-carrier/race-core.log`）。
  - 原 05 三例双库 `-race`（SQLite + PG17 私有 Unix socket `listen_addresses=''` 禁 TCP，端口 55439）：六子项全 PASS（`tmp/06a-carrier/pg17-race.log`）。
  - `go build ./...`、`go vet ./core/... ./service`、`git diff --check`：通过（`tmp/06a-carrier/build-vet-diff.log` 记录于最终核验）。

## 遗留边界

- 05 未改业务/放行接线；06B 持久结算、04 API/前端仍未接入。`RevokeClientSessions` 只关闭路由会话和 ID-indexed 协议载体，不修改认证表。
- AnyTLS 若需稳定 ID 撤权，需后续在认证层将凭据固定为 `Principal` 并嵌入上下文；当前只有 legacy 按名兼容。外部代理/Relay 仍为 unmanaged。
- 多路复用/QUIC 载体关闭仅关闭载体本身；连接/IP/限速键仍按 name；QUIC 无法定位地址与无退出清理边界、其余协议真实握手、大规模真实并发与落库吞吐均未在本轮覆盖。

---

# 第八轮：VLESS 入站认证代际、迟到登记同步判据与按入站精准撤旧

## 起点与提交

- 起点：`b35365c20385e3923bf56d93bf1a2b72f6a9fde7`（干净；未合并任何其他 SHA、未切树、未动 main/推送/发布/版本）。
- 独立分项提交：
  - `e4419442043d0de079310fff9fcc6fd3841edf81` `feat(identity): add opaque process-local auth generation token`
  - `af5f5cb551383d8184455b8ff8e0d6372d1ddc99` `feat(sessions): index carriers and routed sessions by auth generation`
  - `767ac54e003d5c5e0fc5dbfd9f24b37c19d99df1` `feat(vless): bind inbound auth generations and revoke stale credentials after switch`
  - 本文件所在文档提交。
- 本轮仅改：`core/identity/`（Principal 内部字段与代际辅助）、`core/usersession/`、`core/protocol/vless/`、`core/inbound_users.go`、`core/tracker_session.go` 必要窄入口、专属新增测试、`docs/100k-sessions.md`。未改 service/05、计费批次、依赖缓存/版本、其他协议或已有测试；旧低层认证更新测试和旧 05 行为保留到下一轮 05 显式调用新入口。

## 1. 不可伪造的进程内认证代际（`core/identity`）

- `Principal` 新增不可导出的 `authGen *AuthGeneration` 内部字段；`AuthGeneration` 字段全部不可导出，只能由协议认证表通过 `identity.NewAuthGeneration(inbound)` 分配，按**指针身份**做进程内比较，客户端不能从显示名、UUID、JSON 或协议报文构造/推导。
- 辅助签名：
  - `func NewAuthGeneration(inbound string) *AuthGeneration`
  - `func (g *AuthGeneration) Retire() bool`（CAS 首次有效→失效返回 true，重复 false）
  - `func (g *AuthGeneration) Retired() bool` / `Inbound() string`
  - `func (p Principal) WithAuthGeneration(gen *AuthGeneration) Principal`
  - `func (p Principal) AuthGeneration() *AuthGeneration` / `AuthInbound() string`
  - `func (p Principal) AuthValidForInbound(inbound string) bool`
  - `func (p Principal) String() string`
- 可见性与兼容：`Principal` 的 JSON 仅保留既有 `clientId/name`（`Index` 仍 `json:"-"`），代际字段不序列化、不进 `SessionInfo`/日志/面板/审计/数据库/计费键/事件；`String()` 只输出 `principal{id=...,name=...}`。无代际的旧 `Principal`（其他协议/原测试）仍 `AuthValidForInbound` 为 true，原稳定 ID 读写契约与计费键不变（`identity/auth_generation_test.go` 验证 JSON、格式化、retire 唯一性及旧 principal 兼容）。

## 2. VLESS 有效认证快照与代际滚动规则（`core/protocol/vless`）

- 上游 `sing-vmess/vless.Service` 的 `userMap/userFlow` 在 `UpdateUsers` 中无同步整体赋值，也不携带逐凭据代际；为满足并发更新/撤权与迟到登记同步判据且不改依赖缓存，本地 `core/protocol/vless/service.go` 用既有导出协议片段实现相同 VLESS 线协议行为（`ReadRequest`/`NewVisionConn`/`vmess.HandleMuxConnection`、同样的 `serverConn`/`serverPacketConn`、相同错误文案与 UDP/TCP/legacy mux/vision 流程），并把认证表改为**不可变快照 + 原子发布**：
  - `service.UpdateUsers(users []option.VLESSUser) error` 在内存中构建下一份有效表；`authenticated` 查表只做一次原子指针读取，网络 `ReadRequest`/路由/关闭都不持认证状态锁。
  - 有效认证内容按实际协议语义：
    - UUID 用与上游相同的 `uuid.FromString(user.UUID)`，解析失败回退 `uuid.NewV5(uuid.Nil, user.UUID)`；等价大小写规范化后同一 `[16]byte` 键视为同一凭据。
    - 重复 UUID 的 `userMap` 后项覆盖前项；`userFlow` 按 `Principal` 后项覆盖，再取 `userFlow[userMap[uuid]]` 作为该 UUID 的有效 flow（与上游逐行语义一致）。
    - 代际复用键为该有效 UUID 的 `(ClientID, flow)`；**显示名不是凭据**，不改 `(ClientID, flow)` 的重命名复用同一 token（旧载体保留捕获的旧名，新连接捕获新名，计费仍按同一稳定 ID）。UUID 变更/删除后重加、flow 变更、同 UUID 改绑不同 ClientID 均分配新 token 指针。
    - 相同实际认证内容重下发、列表重排、无关客户端更新、重试：未变化的 UUID 复用原 token；无关客户仅其变化条目分配新 token；不滚动全员。
    - A→B→A、删后重加：只有连续有效表中同一 UUID 且 `(ClientID, flow)` 相同且旧 token 未失效才复用；已撤 token 永不复活，重加必得新指针。
  - `retireInvalidGenerations() []*identity.AuthGeneration`：在状态锁内把 `known` 中不属于当前有效表任何条目的 token 永久 `Retire()`，仅首次失效返回；当前有效 token 永不 retire；重复调用为空。`UpdateUsers` 先完整构建/校验后一次替换 `active/known/snapshot`，失败/解码错误不会发布部分状态；旧低层测试只调用 `UpdateInboundUsers` 不调用显式撤权入口时旧 token 仍保持有效，维持旧 05 行为。
- 协议入口接线（`vless/inbound.go`、`vless/users.go`）：
  - 认证后的连接/数据报在 `newConnectionEx`/`newPacketConnectionEx` 首先检查 `principal.AuthValidForInbound(h.Tag())`，失效代际连接在其进入路由前关闭；mux 载体 `TrackIdentity` 返回 0（竞态退役）也立即关闭、不注册。
  - 实现 `usersession.AuthGenerationRevoker`：
    - `func (h *Inbound) RetireInvalidAuth() []*identity.AuthGeneration`
    - `func (h *Inbound) CloseRetiredAuthCarriers(generations []*identity.AuthGeneration) int`
  - `Inbound.UpdateUsers` 保持签名，直接调用本地 `service.UpdateUsers`；`NewInbound` 初始化同一服务。

## 3. 载体/路由会话代际索引与同步判据

- `core/usersession`：
  - 新增 `AuthGenerationRevoker` 接口；`Registry` 增加 `byAuthGen map[*identity.AuthGeneration]map[string]struct{}` 与 entry 的 `authGen` 字段，`setEntryIdentityLocked` 统一维护 user/client/authGen 索引，清理/复用/关闭按名按 ID 路径都同步清索引。
  - `TrackIdentity` 在 `r.access` 锁内检查 `principal.AuthValidForInbound(...)`，已失效代际返回 0 拒绝登记；`BindIdentity` 同样在锁内拒绝失效代际。
  - `func (r *Registry) CloseAuthGenerations(generations []*identity.AuthGeneration) int`：只按 `byAuthGen` 精确取失效代际的条目，锁内摘除、锁外执行 closer；当前代际（包括同一 ID 新凭据、另一入站、同名新 ID、unmanaged）不动；重复调用 0；`ErrNotClosed` 兜底沿用 token 保护，不封禁同 source 的新代际。
  - 同步判据：先 `Retire` token，再调用 `CloseAuthGenerations`；登记与关闭共用同一把 registry 锁，旧代际若抢在退役前登记会被随后关闭，若在退役后登记则检查返回 0；旧 closer 在锁外阻塞不阻止新代际登记（`core/usersession/auth_generation_test.go` 可控阻塞 closer 屏障验证，无 sleep）。
- `core/tracker_session.go`：
  - `Session` 增加不可导出 `authGen`，`SessionTracker` 增加 `authSessions map[*identity.AuthGeneration]map[uint64]*Session` 索引，`removeSessionLocked` 同步清理。
  - `newSessionWithContext` 在构造前和持 `t.access` 锁内都检查 `principal.AuthValidForInbound(metadata.Inbound)`；失效代际不创建会话/计数，`RoutedConnection`/`RoutedPacketConnection` 关闭底层连接，撤权后迟到 TCP/UDP 登记及迟到流量均不进入记账。
  - `func (t *SessionTracker) CloseByAuthGenerations(generations []*identity.AuthGeneration) int`：只按 `authSessions` 精确关闭指定失效代际的旧路由会话，锁内移除、锁外 closer；其他代际、其他入站、无关长连接、unmanaged 不动；重复调用 0；旧会话关闭余量按原稳定 ID 计数守恒（`core/tracker_auth_generation_test.go` 验证精确 42/77/unmanaged 守恒、迟到 TCP/UDP 拒绝、阻塞 closer 屏障下并发登记/关闭，无 sleep）。

## 4. 供 05 调用的窄入口与调用时序（`core/inbound_users.go`）

- 新增导出签名：
  ```go
  type InboundAuthRevokeResult struct {
      Supported bool
      Carriers  int
      Sessions  int
  }
  func (c *Core) RevokeInvalidInboundAuth(tag string) (InboundAuthRevokeResult, error)
  ```
- 行为：`c.running()` 失败返回错误；inbound 不存在或协议未实现 `usersession.AuthGenerationRevoker` 时返回 `Supported:false`、`nil`（不按名/ID 兜底误踢）；VLESS 支持时严格按顺序：`RetireInvalidAuth()` 退役失效 token → `box.SessionTracker().CloseByAuthGenerations(gens)` 关闭旧路由会话 → `CloseRetiredAuthCarriers(gens)` 关闭旧协议载体。token 退役先于两次关闭扫描且登记检查在锁内，迟到认证/登记无法穿透；关闭动作在锁外。重复调用返回 `Supported:true, Carriers:0, Sessions:0`。
- **05 调用时序**（下一轮 apply 显式接线；本轮 service/05 未改）：
  ```go
  handled, err := corePtr.UpdateInboundUsers(item.Config)
  if err == nil && handled {
      result, revokeErr := corePtr.RevokeInvalidInboundAuth(item.Tag)
      // result.Supported/Carriers/Sessions 用于诊断；revokeErr 仅核心未运行等
  }
  ```
  仅在 `UpdateInboundUsers` 成功（`handled=true, err=nil`）后调用对应入站 `tag`；更新失败不调用新入口且旧认证快照保持原状。本轮只打通 VLESS **原地用户表更新** (`UpdateInboundUsers`) 路径；VLESS 结构重建（`RemoveInbound`/`AddInbound`）、`ReloadConfig`、重启/停用、以及 VMess/Trojan/Shadowsocks multi/TUIC/Hysteria/Hysteria2/AnyTLS/外部协议尚未接代际，`Supported:false`，保留原 05 行为/已知边界，不能用按名或全 ClientID 踢替代，也不声称所有协议完成；05 这些路径的显式接线与精确撤旧另派下一轮。

## 5. 验证：先红后绿、真实回环、屏障与回归

- 修前红灯（临时测试 `TestAuthGenerationRedRotationBoundary`，日志 `tmp/06a-authgen/red-rotation.log`）：同一 ID 轮换凭据后旧 VLESS smux 载体仍能新开流并回显；本轮前行为如 `9cf9e6d` 复核所述。
- 真实本机回环 VLESS（日志 `tmp/06a-authgen/e2e-real.log`）：
  - `TestAuthGenerationRealVlessSameIDCredentialRotationKeepsNewCredential`：同一稳定 ID 42、同名 alice 的旧 UUID1 与新 UUID2 在撤旧前均真实建立 smux+TCP 连接；切换后旧凭据不能新建；`RevokeInvalidInboundAuth("vless-a")` 返回 `Carriers=1,Sessions=2`，旧 smux/TCP 连接断开且旧载体不能开新流，新凭据原连接与新流、同 ID 另一入站 `vless-b` 原连接与新流全部保留；重复调用 0；撤旧前后按 ID42 双向计数精确守恒（25/25、30/30、重复后 10/10）。
  - `TestAuthGenerationRealVlessSmuxAndTCPRotationRevokesOnlyOldCredential`：旧 ID42 旧凭据与同名新 ID99 新凭据、另一入站同 ID42、无关 `bob` ID77、未受管 `ghost` 在执行撤旧前均已有活跃连接；切换 A 用户表后只撤 A 的旧代际：旧 A smux/TCP 断开且不可新开流/旧凭据不可新建，新 A（新 ID99）、B（旧 ID42）、C（同名新 ID99）、bob、ghost 原连接/新流全部保留；重复撤权 0；撤旧前后 ID42/99/77/unmanaged 与双向流量精确守恒（15/15、15/15、5/5、5/5；撤后 30/30、10/10、10/10、10/10）。
- 可控屏障（无 sleep，阻塞 closer/通道同步，`-race`）：
  - `core/usersession/auth_generation_test.go`：退役代际只关旧 carrier；旧 closer 阻塞期间旧代际迟到登记返回 0，新代际可在同 source 立即登记且旧回调不干扰；重复关闭 0。
  - `core/protocol/vless/auth_generation_test.go`：认证完成捕获旧 Principal → 更新认证表（旧表语义仍保留到显式撤权）→ 退役旧 token → 旧 closer 阻塞期间迟到旧登记拒绝、新登记成功；另验证同内容重发/重排/无关更新、UUID 大小写规范化与非法 V5 回退、重复 UUID last-wins/shared-flow、flow/ClientID 变更轮换、A→B→A 与删后重加不复活、并发切换/查表/退役循环无 stale token 逃逸。
  - `core/tracker_auth_generation_test.go`：只关闭指定旧代际 TCP/UDP 会话；当前新代际、同 ID 另一入站、无关 ID、unmanaged 保留；迟到旧代际 TCP/UDP 不建会话不计量；阻塞旧 closer 期间迟到旧登记拒绝、新代际登记/计费正常；并发登记/退役最终收敛只余新代际；稳定 ID 双向计数守恒。
- 回归与静态检查：
  - 红灯/绿灯、`go test ./core/... -count=1`（`tmp/06a-authgen/full-core.log`）、`go test ./core/identity ./core/usersession ./core/protocol/vless -race`（`tmp/06a-authgen/unit-race.log`）、核心定向/全包 `-race`（`tmp/06a-authgen/core-authgen-race.log`、`tmp/06a-authgen/core-full-race.log`）、`go test ./service -count=1`（`tmp/06a-authgen/service-full.log`，含原 VLESS 生命周期/索引回归）均通过。
  - `go build ./...`、`go vet ./core/... ./service`、`git diff --check`：通过（`tmp/06a-authgen/build-vet-diff.log`）。
  - 真实回环范围：VLESS TCP + smux；VLESS UDP 数据报为合成 tracker/协议路径覆盖，未做真实 UDP 回环握手；其余协议仅编译回归，未接代际；无 5 万/10 万真实并发或落库吞吐结论。

## 未支持/待下一轮

- 仅 VLESS 原地 `UpdateInboundUsers` 垂直链支持按入站认证代际撤旧；其余协议、QUIC、AnyTLS、外部仅名协议、VLESS 结构重建/重启/`ReloadConfig` 未接；05 生产接线、业务落库和放行未改，下一轮由 apply 按上述签名与调用时序接线并另验。
- `RevokeInvalidInboundAuth` 的 `Supported:false` 明确暴露未接能力，禁止调用方回退为全局按名/ClientID 踢；旧 05 行为本轮原样保留。
- 认证代际为进程内指针，不跨进程重启；入站实例移除/重建时的旧实例载体与路由清理沿用现有 `RemoveInbound`/`CloseByInbound*` 行为，不在本轮代际入口范围。

---

# 第九轮：认证表单快照构造顺序、精简待撤代际、错误脱敏与保留实证

## 起点与提交

- 起点：`596cc607e30b173bda3f37ba397f0ca30a449234`（干净；未合并任何其他 SHA、未切树、未动 main/推送/发布/版本）。
- 独立分项提交：
  - `a0131767b96945d86cffe9c875d845157f6c1d07` `feat(identity): add immutable snapshot principal lookup`
  - `f868d07e685f5a6eeb7ed6ea77cb7f3e06b3e650` `fix(vless): serialize auth table capture and sanitize rejections`
  - `af318230be9c864e5731e2cd2973dc3356b4897d` `test(vless): prove auth snapshot release and measure synthetic scale`
  - 本文件所在文档提交。
- 本轮写区仅 `core/identity/` 快照辅助、`core/protocol/vless/` 必要生产与本轮测试、`docs/100k-sessions.md`；`Core.RevokeInvalidInboundAuth(tag)` 签名、显式调用契约、05 与其他协议均未改。

## 1. 单次 Acquire 构造与有序发布（`core/identity`、`vless/service.go`）

- 新增 `func (s *Snapshot) Principal(name string) Principal`（`core/identity/identity.go`）：语义与 `Registry.Principal` 一致但只读不可变快照；nil/空名/未知名返回 `ClientID=0` 的同名 Principal；不触发新的 Registry 锁/版本。
- `service.UpdateUsers` 完整在 `s.mu` 内执行：先 `identities := s.identities.Acquire()` 一次捕获整份不可变身份，再解析所有行；`Replace` 在构造中途发生也不会混用两版稳定 ID。并发 `UpdateUsers` 与 `retireInvalidGenerations` 从构造到发布共用同一更新顺序锁，先开始构造的旧表不可能在新表之后发布；锁内只有内存映射（`ReadRequest`、路由、handler、`Close` 都不持锁）。
- 为可测屏障保留未导出 `updateHooks`（生产 `UpdateUsers` 传 nil；仅测试用 `updateUsers` 注入，不绕过状态机）：
  - `TestUpdateUsersSingleAcquireBarrierAndOrderedPublishWithRevoke`：在第一条后暂停并 `Replace`，验证整表身份仍全部来自 Acquire 前那一代（不会首行旧 ID、次行新 ID）；随后一次更新捕获新快照并只替换变化的两个 token；另一子场景让 Update #1 暂停、Update #2 先进入调用等待，同时并发 revoke，验证最终发布的是较新的 Update #2、旧/中间 token 恰好各退役一次、当前 token 有效且重复 revoke 为空。全程通道屏障，无 sleep。
- 保留既有稳定身份、改名（显示名非凭据，同 UUID/ClientID/flow 复用 token）、同名重建、重复 UUID last-wins、共享 Principal 的 flow last-wins、大小写 UUID 规范化与非法 UUID 的 V5 回退语义；上一轮 `auth_generation_test.go` 全部断言未改并继续通过。

## 2. 精简映射与仅待撤代际（`vless/service.go`）

- 不再持久保存 `active`/`known`/`effective`/`nextActive`/`nextKnown`/`nextRecords` 多份全表：认证快照只保留一份 `authSnapshot.byUUID map[[16]byte]authRecord`（auth 查找与测试的唯一表）；一次构表临时只用 `nextRecords`（直接成为新快照）和 `flowByPrincipal`（复刻上游 flow last-wins 语义），Token 复用直接比较旧快照同 UUID 记录的 `(ClientID, flow)`。
- `pendingStale` 只收集本更新**确实替换/移除**的旧代际 token：
  - 同 UUID 的 ClientID/flow 变更，在遍历新表时直接收集旧 token；
  - 只有旧表 UUID 数多于新表匹配数（确有 UUID 被删除/换新 UUID）时，才遍历一次旧快照补收集被删 UUID 的 token；纯重发/重排/改名/无关客户更新不额外扫旧表、不产生 stale；
  - `retireInvalidGenerations()` 只取并清空 `pendingStale`，对每个 token 首次 `Retire()`，不扫描当前 active 用户，不重复扫描旧表；重复调用 nil。
- 保留本地 VLESS 线协议处理（`serverConn`/`serverPacketConn`、UDP、Vision、TCP、legacy mux），但明确复用上游导出片段与版本来源：`github.com/sagernet/sing-vmess v0.2.9-0.20261019223527-a0c58542bd9d/vless` 的 `ReadRequest`、`NewVisionConn`、`vmess.HandleMuxConnection`（不 fork、不改依赖缓存）。
- **上游 Service 快照保留对照与选型（证据见 `tmp/06a-authgen2/upstream-retention-evidence.log`、`tmp/06a-authgen2/retention.log`）**：
  - 新建且不再 `UpdateUsers` 的 `singvless.Service[identity.Principal]` 虽然在 mux 长载体阻塞时释放整表，但其 `NewConnection` 接收者在慢客户端阻塞于 `ReadRequest` 期间持有完整 `userMap`：连接未结束且被 `weak.Pointer` 观测时未匹配表项仍不可回收；因此不做直接上游对象替换，不用预读回放方案（避免 dual-table/每连接构造开销）。
  - 本地实现把 `snapshot.Load()` 放在 `ReadRequest` 完成之后，`lookupAuthRecord` 只返回值拷贝 `authRecord`，`NewConnection` 后续处理只持有 principal/flow 值；`TestAuthSnapshotRetentionUpstreamComparisonAndLocalRelease` 用 `weak.Make` + 正常垃圾控制对象（反复 GC 直到控制对象先被回收，非依赖 finalizer 等待时间）证明：上游慢 `ReadRequest` 保留旧表、上游 `HandleMuxConnection` 阻塞释放旧表；本地慢握手与本地 mux 长载体阻塞时旧 `*authSnapshot` 均可回收，连接结束/后续操作继续正常。

## 3. 旧凭据拒绝脱敏（`vless/service.go`）

- 新增包级固定哨兵 `var errVLESSAuthRejected = E.New("vless authentication rejected")`：
  - 未知 UUID、flow mismatch 不再构造包含请求 UUID、请求 flow 或预期 flow 的错误，统一返回该固定哨兵；
  - 认证成功后遇到配置的未知 flow 返回固定 `unsupported vless flow`，不回显 flow 字符串；
  - `ReadRequest` 的协议/读错误、Vision 初始化错误、未知 command 等非认证错误继续原样返回（不吞掉所有错误）。
- `TestVLESSRejectedCredentialsSanitizeErrorsAndLogs` 用合成哨兵 UUID（`deadbeef-...`）与哨兵 flow（`SENTINEL_FLOW_AUTH_PAYLOAD...`）校验：未知 UUID/flow mismatch 返回固定哨兵且错误文本无哨兵值；未知 flow 不回显；畸形协议请求仍返回非哨兵错误；构造 `Inbound.NewConnection` 经记录型 `logger.ContextLogger` 验证实际错误日志包含脱敏类别但不含哨兵 UUID、UUID 十六进制、哨兵 flow 或已知 UUID。

## 4. 慢握手/撤销受控屏障与门控合成规模

- `TestSlowHandshakeAcrossSwitchAndRevokeRejectsOldCredential`（通道/字节屏障，无 sleep）：
  - 请求在切换前已到达但只读了部分字节并阻塞时，执行 `UpdateUsers` 轮换 + `retireInvalidGenerations`；释放剩余字节后旧凭据按新快照被 `errVLESSAuthRejected` 拒绝，handler 不被调用，旧 token 已退役；新凭据随后正常认证并得到同一稳定 ID/当前有效新 token。
  - 认证已完成并捕获旧代际、handler 阻塞时执行切换+撤权：捕获的旧 token 立即失效；释放 handler 后连接结束。
- `TestAuthGenerationScaleMicro`（仅 `SUI_RUN_SCALE_MICRO=1` 运行，纯内存建表、无海量连接；日志 `tmp/06a-authgen2/scale.log`）：

  | N | 操作 | 分配字节 | 耗时（本次单跑） | 未变 token | 实际撤旧 |
  |---|---|---|---|---|---|
  | 1,000 | initial | 319,144 B | 152.875 µs | 1,000/1,000 | 0 |
  | 1,000 | reissue | 295,144 B | 142.250 µs | 1,000/1,000 | 0 |
  | 1,000 | rotate-one | 295,184 B | 120.125 µs | 999/1,000 | 1 |
  | 50,000 | initial | 10,642,376 B | 9.971 ms | 50,000/50,000 | 0 |
  | 50,000 | reissue | 9,442,376 B | 11.518 ms | 50,000/50,000 | 0 |
  | 50,000 | rotate-one | 9,442,416 B | 14.487 ms | 49,999/50,000 | 1 |
  | 100,000 | initial | 21,284,936 B | 28.884 ms | 100,000/100,000 | 0 |
  | 100,000 | reissue | 18,884,936 B | 36.696 ms | 100,000/100,000 | 0 |
  | 100,000 | rotate-one | 18,884,976 B | 40.775 ms | 99,999/100,000 | 1 |

  - reissue 后 `pendingStale=0`、retire 返回 0（0 B / 83–167 ns）；rotate-one 后 `pendingStale=1`、retire 仅返回被替换的 1 个旧 token（8 B / 416 ns–1.417 µs），当前新 token 未退役，其余 N-1 token 指针全部不变。表中为隔离本机单次合成微测，不代表落库/真实在线容量。

## 5. 回归、静态检查与未测

- 日志：
  - `tmp/06a-authgen2/vless-identity-race.log`：`go test ./core/protocol/vless ./core/identity -count=1 -race -v` 全部通过（含必须保留的真实 VLESS TCP/smux 双路与守恒测试、重复 UUID/大小写/A→B→A/删后重加/同 ID 另一入口/重试/晚登记，及本轮 Acquire/屏障/慢握手/脱敏/保留测试；scale 未设环境变量时 skip）。
  - `tmp/06a-authgen2/retention.log`：保留对照子项全部通过。
  - `tmp/06a-authgen2/full-core.log`、`tmp/06a-authgen2/core-full-race.log`、`tmp/06a-authgen2/service-full.log`：core 全包/竞态与服务回归全部通过。
  - `tmp/06a-authgen2/scale.log`：上表门控微测通过。
  - `tmp/06a-authgen2/build-vet-diff.log`：`go build ./...`、`go vet ./core/... ./service`、`git diff --check` 通过。
- 未测/边界：仍只有 VLESS 原地 `UpdateInboundUsers` 路径按入站认证代际精准撤旧；其他协议、QUIC、AnyTLS、外部仅名协议、VLESS 结构重建/重启/`ReloadConfig` 未接，`Supported:false`，05 业务接线未改；真实 UDP 回环握手与 50k/100k 真实并发/落库吞吐未测；规模数据均为内存合成微测。

---

# 第十轮：VLESS 结构重建/整核 Stop 的认证代际交接与旧对象退役

## 起点、授权合并与提交

- 起点：`e9e4b81fdaf22c6488c05781d57ec0bf0c95ab40`（干净）。按授权仅 `git merge --no-ff --no-edit 7d16822e24becb8c9fa4fd99e7d9eb001a8321a4`：唯一 `merge-base --all` 为 `e9e4b81fdaf22c6488c05781d57ec0bf0c95ab40`，合并提交 `3fdea413819c5c295cf09f2b69633b3b676e0a80` 双亲为 `e9e4b81fdaf22c6488c05781d57ec0bf0c95ab40` 与 `7d16822e24becb8c9fa4fd99e7d9eb001a8321a4`，树 `9956c721da880974c25cd4d69566c44186c21e64` 与 `7d16822` 完全一致；未合其他 SHA。`7d16822` 相对起点只有 `service/` 与 `docs/100k-apply.md`，无 `core/`。
- 独立提交：
  - `3f8ca273ea76e71aa5871f82c29c8a0f16e4d228` `test(vless): avoid weak-pointer tiny-object batching in retention probe`
  - `1f2f1ecced1a2ba526ab64b8aefbae63e22a38e5` `feat(vless): add structural rebuild auth handover plan`
  - `4659bf8a7926199a1082b1bf766dd2b8bc176ad2` `feat(core): retire VLESS auth generations across rebuilds and stop`
  - 本文件所在文档提交。
- 本轮写区仅 `core/protocol/vless/`、`core/inbound_users.go`、`core/endpoint.go`、`core/main.go`（及本线新增测试）、`docs/100k-sessions.md`；未改 service/05、其他协议、原测试、core/usersession、tracker、06B/API/数据库/依赖缓存。

## 1. 问题与红灯

- 旧 05 结构回退/重启在失败时先按 keep 名字清理再 `RemoveInbound`；旧入站从 manager 消失后，旧对象上已认证的同名旧凭据 carrier 仍存活，新对象无法再找到它。受控红灯 `tmp/06a-rebuild/red-before.log`（旧调用序列 `CloseInboundUserSessions` + `RemoveInbound` + `CloseByInboundUsers` + `AddInbound`）复现旧 alice carrier/stream 仍可继续。
- 本轮不改 `service/core_apply*` 与原 05 故障探针（`service/core_apply_round4_test.go` 仍保留原输出，待 apply 下一轮显式接线改成硬断言）；新增 core 窄接口与真实回环测试证明结构性边界。

## 2. 交付的 Core 窄接口与签名

沿用 `InboundAuthRevokeResult{Supported bool; Carriers int; Sessions int}` 与既有认证代际令牌/`usersession.Registry`/`SessionTracker.authSessions` 索引：

```go
func (c *Core) PrepareInboundRebuild(config []byte) (InboundAuthRevokeResult, error)
func (c *Core) RetireInboundAuthGenerations(tag string) (InboundAuthRevokeResult, error)
```

- `PrepareInboundRebuild(config)`（对 VLESS 目标配置与可定位的旧 VLESS 入站，或已有 pending plan 重试）：
  1. 解析已提交目标 VLESS 入站配置，Core 只做一次 `identities.Acquire()` 捕获整份稳定身份；
  2. 用原 VLESS 有效认证语义（UUID 规范化/V5 回退、重复 UUID last-wins、Principal flow last-wins）对比旧入站当前表的 `(UUID, ClientID, flow)`：未变凭据复用旧 token，变更/移除及旧 `pendingStale` token 立即 `Retire()`；返回/关闭旧 carrier 与路由会话（`Carriers/Sessions` 为本次实际关闭数）；
  3. **不在旧监听器上发布目标新表**；旧服务认证快照清空，旧监听器在移除前也不接受任何凭据（包括只属于新配置的凭据），从而先阻止旧授权继续通过；
  4. 生成一个 `vless.RebuildPlan`（目标不可变 auth 快照 + 共享旧 `usersession.Registry` + 准备时身份快照），存为 `Core.authHandovers[tag]`；旧完整认证表已从旧对象清空，旧对象不被 Core map 引用；
  5. 若已有 pending plan（上次 Remove/Add 失败或 Remove 未完成），不从已清空的旧对象重算，而是对 pending plan 的当前目标快照 `Replan`：相同内容零撤旧，目标再变更（例如下一轮轮换/停用 bob）时只退役对应旧代并关闭共享注册表中的老 bob carrier；重复调用幂等。
  - 未支持协议/非 VLESS 旧入站/非 VLESS 目标配置/未命中入站且无 pending plan 返回 `Supported:false,0,0,nil` 且不改任何状态；目标 config 解码失败返回错误且不改状态。
- `RetireInboundAuthGenerations(tag)`（显式 restart / 禁用 / 删除 / 类型变更 / 取消失败重建）：
  - 找出该 tag 的 pending plan 与当前 VLESS 入站（可同时存在），先 `RetireAll()` 退役其全部当前/待撤/计划代际、清空计划并移出 pending map，再关闭对应路由会话与共享/当前注册表中的全部旧 carrier；删除 pending plan；重复调用幂等；不扫描其他入站；非 VLESS 且无 plan 返回 `Supported:false`。
- `AddInbound(config)`（已授权旧入口自动消费 pending plan）：解析 tag 后如存在 pending plan，先校验目标类型为 VLESS 且 Core 仍运行，通过一次性 context holder 传入 `vless.WithRebuildPlan`；`vless.NewInbound` 在构造监听器前验证目标 `options.Users` 与 plan 的有效映射（UUID/ClientID/Name/flow）完全一致，采用计划快照与**同一个共享 usersession.Registry** 后再启动新监听器；成功后 Core 删除 pending plan（新对象持有快照，plan 释放），失败/绑定失败保留 plan 以便重试；并发取消时 `completeInboundHandover` 失败会移除刚创建的新监听器并返回错误，不留下使用已撤计划的实例。
- `Core.Stop()`（整核 Stop / ReloadConfig 的现有 Stop→Start 顺序）：在 detach 后、`instance.Close()` 前，先清空 pending plans map，退役该旧 box 内全部 VLESS 入站的当前/待撤代际及 pending plan 目标代际，关闭对应路由会话与 carrier（含共享注册表中的旧 bob 遗留 carrier），再关闭 box；新 `Core.Start` 得到全新 box/令牌，不会继承旧 plan。并发 `PrepareInboundRebuild` 通过 `authHandoverMu` + `isCurrentBox` 重检避免 Stop 后写入孤儿 plan。
- 同步与锁：
  - `authHandoverMu` 仅保护 pending plan map/token 退役/清快照等纯内存步骤；网络关闭/会话关闭/carrier closer 均在锁外执行；`AddInbound` 创建/启动监听器不持 `authHandoverMu`；
  - 旧入站认证快照清空在 `service.mu` 内原子替换；旧慢握手（`ReadRequest` 完成前到达）在准备后按空快照被 `errVLESSAuthRejected` 拒绝；已捕获旧 token 的连接由 token `Retire` + `AuthValidForInbound`/`TrackIdentity`/`SessionTracker.newSessionWithContext` 同步判据阻挡；
  - 旧 bob 已捕获 token 复用并保存在共享注册表中，旧/新 carrier 共用同一 `usersession.Registry`，自然关闭沿用现有 lifecycle token 防止旧 `Unregister` 误删同 source 新登记；下一轮轮换/停用 bob 时新入站 `CloseAuthGenerations` 同时关闭旧、新 bob carrier；旧 router 会话按共享 token 被 `CloseByAuthGenerations` 关闭；
  - plan 状态由自身 mutex 保护，`adoptSnapshot`/`Replan`/`RetireAll`/`CloseRetiredAuthCarriers` 均可在并发下安全调用。

## 3. 下一轮 05 最小调用时序（本轮未改 service）

- **仍启用同 VLESS 入站兼容结构重建 / in-place 失败回退**：
  1. 旧入站仍可定位时：`prep, err := corePtr.PrepareInboundRebuild(item.Config)`；`Supported=true` 才使用代际交接（`Supported=false` 保持原行为/边界）。此时旧变更/删除凭据已阻止并关闭，未变 bob 保留；旧监听器已不接受任何新认证。
  2. `corePtr.RemoveInbound(item.Tag)`（`os.ErrInvalid` 可忽略，便于失败重试）；旧按名清理若保留可继续，但不应代替代际交接。
  3. `corePtr.AddInbound(item.Config)`：成功则原子采用计划快照+共享注册表（新监听器从启动第一刻即用计划表）；失败返回错误且 pending plan 保留，旧 bob carrier/session 继续，旧 alice 保持断开/不可新建。
  4. 重试：可再次调用 `PrepareInboundRebuild(最新 item.Config)`（对 pending plan 重算，同配置零撤旧；若目标又变更则精确撤对应旧代），重复 Remove 忽略 `os.ErrInvalid`，重试 `AddInbound`。
  5. 重建成功后若后续 in-place 轮换/停用 bob，仍按既有 `UpdateInboundUsers`→`RevokeInvalidInboundAuth(item.Tag)`，共享 token/注册表会自动撤掉遗留老 bob carrier/session。
- **显式 restart / 禁用 / 删除 / 类型变更 / 取消失败重建**：
  1. `corePtr.RetireInboundAuthGenerations(tag)`（旧 VLESS 入站或 pending plan 均支持）退役对应旧实例全部代际并关闭全部旧 carrier/session、丢弃 plan；
  2. `corePtr.RemoveInbound(tag)`（忽略 `os.ErrInvalid`）；
  3. 仅显式 restart/启用新配置时再 `AddInbound(config)`，无 pending plan 则分配全新代际；旧 carrier 不会复活，其他入口/新实例不受影响。
- **整核 Stop / ReloadConfig**：无需额外 core 调用，现有 `Core.Stop()` 自动退役旧 box 全部 VLESS 实例与 pending plans 的旧载体/代际，随后 `Core.Start` 新 box 使用全新令牌。

## 4. 支持/未支持边界

- **可证支持**：仅 VLESS 原地切换（既有）与同协议 VLESS 结构重建/失败重试/同 tag 删除重建后的显式重启/禁用/删除、pending plan 重算、整核 Stop；旧 VLESS 入站仍可定位时 `PrepareInboundRebuild` 用已提交目标配置与一致身份比较；`RetireInboundAuthGenerations` 支持旧 VLESS 入站与 pending plan；`Core.Stop` 清理旧 box 的 VLESS 入站与 pending plans。
- **明确未支持/`Supported=false`（不伪造成功、不按 tag/名字/ClientID 全局踢）**：其他协议（VMess/Trojan/Shadowsocks multi/TUIC/Hysteria/Hysteria2/AnyTLS/Snell/外部）、旧入站非 VLESS、`PrepareInboundRebuild` 目标配置非 VLESS、缺失入站且无 pending plan；旧 05 未调用新入口的 legacy `RemoveInbound` 路径（本轮 service/05 未改，旧故障探针仍保留原输出，待 apply 下一轮显式接线）；`Core.Start` 不经 `Stop` 直接覆盖运行中实例（沿现有 Stop/Start 契约）。
- **已知瞬态**：重建失败期间每个 tag 保留 1 份 target plan 快照与共享旧 bob carrier 注册表（旧完整认证表与旧对象本身不被持有）；`RetireInboundAuthGenerations` 或整核 Stop/后续成功 Add 会释放。

## 5. 验证证据

- 红灯：`tmp/06a-rebuild/red-before.log`（旧核心调用序列下旧 alice carrier 仍存活，测试失败）。
- 真实本机回环 VLESS TCP/smux（`-race`，无 sleep，日志 `tmp/06a-rebuild/rebuild-race.log`）：
  - `TestInboundRebuildHandoverFailurePreservesBobAndClosesObsoleteGenerations`：准备阶段只关闭旧 alice（`Carriers=1,Sessions=2`），旧 alice 流/载体断且不能开新流，旧监听器拒绝目标新凭据；bob 原 smux 载体/TCP 长连接继续且旧载体可开新流；B 另一入口同 ID 全程保留；强制目标端口被占用使 `AddInbound` 失败期间旧 alice 仍不可用、bob 原载体/TCP 继续；清障重试 `Prepare` 幂等 0/0、`AddInbound` 成功，新 alice 与 bob 新连接可用；再次轮换 bob 后 `RevokeInvalidInboundAuth` 关闭 2 个旧/共享 bob carrier 及全部遗留 bob 路由会话，新 bob 与当前 alice/B 保留；分段双向计数精确守恒（12/12、8/8 → 4/4、12/12 → 4/4、16/16 → 12/12、20/20 → 8/8、4/4 → 16/16、8/8 → 8/8、4/4）；重复撤权 0/0。
  - `TestRetireInboundAuthGenerationsExplicitRestartDisableAndSameTagRecreate`：非 VLESS/非 VLESS 目标/缺失 tag 均 `Supported=false` 不改状态；显式退役关闭 A 全部 alice+bob carrier/session，B 同稳定 ID 保留；重复调用 0/0；删除后 `Supported=false`；同 tag 重建全新凭据可用、旧凭据/旧对象回调不影响新实例，计数守恒。
  - `TestCoreStopRetiresVlessCarriersAndPendingHandover`：真实 `Core.Stop` 关闭旧 alice/bob carrier，已接受半握手迟到请求跨 Stop 不成功；`Core.Start` 新实例正常且旧连接不复用；pending handover plan 下旧 bob carrier 在 Stop 时也被退役关闭。
- 单元/屏障（`-race`，日志 `tmp/06a-rebuild/vless-plan-race.log`）：`TestPrepareRebuildPlanAdoptReplanAndRetireAll` 覆盖计划 adopt 匹配/unmatched tag/config 拒绝、共享 registry、replan 只轮换 bob 并关闭旧 bob carrier、retire all 幂等；`TestPrepareRebuildSlowHandshakeRejected` 用字节屏障证明慢旧握手跨 `PrepareRebuild` 被 `errVLESSAuthRejected` 拒绝且 handler 不触发、bob 计划 token 有效；`TestRebuildPlanConcurrentAdoptAndRetire` 并发 adopt/replan/retire 无竞态。
- 回归与静态：
  - `go test ./core/... -count=1`（`tmp/06a-rebuild/full-core.log`）、`go test ./core -count=1 -race`（`tmp/06a-rebuild/core-full-race.log`）、`go test ./core/protocol/vless ./core/identity ./core/usersession -count=1 -race`（`tmp/06a-rebuild/unit-race.log`）、`go test ./service -count=1`（`tmp/06a-rebuild/service-full.log`，SQLite 含既有 05 回归，未改服务测试）、build/vet/diff（`tmp/06a-rebuild/build-vet-diff.log`）均通过。
  - 无真实 UDP、无 50k/100k 真实并发/落库吞吐结论；未测其他协议结构重建（按 `Supported=false` 边界）。

---

# 第十一轮：结构交接并发时序约束与封存旧对象

## 起点与提交

- 起点：`7df6fd18dd1bd657a2e73aa40b4d22b8c73d254c`（干净；未合其他 SHA）。
- 独立提交：
  - `3ffe339a818943450e70812f0cb21ad10fd4b620` `fix(vless): seal structural old inbound against late user updates`
  - `efb750579c263c30b7d5735aaeb153635e67d378` `fix(core): scope handover state to box with busy claims and pointer capture`
  - 本文件所在文档提交。
- 写区保持 `core/protocol/vless/`、`core/inbound_users.go`、`core/endpoint.go`、`core/box.go`、`core/main.go`、专属新增测试、允许增强的 `rebuild_plan_test.go` / `tracker_auth_rebuild_test.go`、`docs/100k-sessions.md`；未改 service/05/06B/其他协议/其他原测试。
- 关于 `3f8ca27` 的复核：该提交仅调整上一轮新增的弱指针保留测试的 GC 控制对象（`gcProbe` 增大并强制堆逃逸，`weakPointerCollected` noinline 防止 `Value()` 临时强引用跨循环驻留），未改动“上游慢握手保留 / 上游 mux 释放 / 本地慢握手与 mux 旧快照释放”的业务断言。原始失败记录发生在非 race 全包运行（`--- FAIL: TestAuthSnapshotRetentionUpstreamComparisonAndLocalRelease`，子项 `upstream_mux_carrier_releases_old_table`、`local_slow_handshake_releases_old_snapshot`、`local_mux_carrier_releases_old_snapshot` 报 `GC control object was not collected`），原因是 Go `weak.Pointer` 文档所述极小无指针对象批处理与 `Value()` 返回值在调用循环帧中的临时存活，并非业务断言放松；修复后该测试非 race/race 连续运行均通过。本轮未再修改该原测试及任何其他原测试。

## 1. 复审红灯与修复

红灯日志 `tmp/06a-handover/red-before.log`（同步通道屏障 + 3 秒有界超时，无 sleep）先复现：

1. `TestPrepareSealsOldInboundAgainstLateUpdate`：Prepare 成功后旧入站仍在 manager 时，`Core.UpdateInboundUsers` 及此前取得的旧 `*vless.Inbound` 指针调用 `UpdateUsers` 仍成功把认证表重新发布到旧监听器/旧对象，可绕过交接；修前报 `late UpdateInboundUsers after prepare = handled true err nil`。
2. `TestAddHandoverBusyRejectsInterleavedPrepareAndRetire`：AddInbound 在 `NewInbound` 采用 plan 后、`complete` 前被屏障停住时，Prepare 返回成功并原地 Replan 同一 plan，Retire 也能删 plan/撤对象；旧 Add 随后仍按同一指针删除较新计划；修前报 `PrepareInboundRebuild succeeded while AddInbound handover was in flight`。
3. `TestRetireHandoverCaptureDoesNotRetireLaterInstance`：Retire 先删 plan 解锁后再按 tag `Get` 之前暂停时，Remove/Add 可创建新同名实例并被恢复后的 Retire 误撤；修前报 `AddInbound succeeded while RetireInboundAuthGenerations was in flight`。
4. `TestOldBoxRetireCannotTakeNewBoxHandoverPlan`：旧 box 的 Retire 在拿到旧 box 后暂停；Stop→Start 新 box 并 Prepare 同 tag 新计划后释放旧 Retire，因全局 `Core.authHandovers` 按 tag 缓存，旧操作取到新 box 计划并撤掉新 box 的 bob 共享载体；修前报 `read echo: EOF`。

修复后绿灯（`tmp/06a-handover/core-handover-race.log`、`vless-race.log`）及实现：

- **VLESS 封存**（`core/protocol/vless/service.go`、`rebuild_plan.go`）：`service.sealed` 受 `service.mu` 保护；`prepareRebuild` 清空旧认证表并置 `sealed=true`；`retireAllGenerations` 同样置封存；`adoptSnapshot`（新 Inbound）恢复 `sealed=false`；封存后 `UpdateUsers` 返回固定错误 `vless inbound authentication table is sealed for structural handover`，不发布任何 token/pending；已封存对象再 `PrepareRebuild` 返回 nil，Core 返回错误且不写入 pending；`Core.UpdateInboundUsers`/旧指针 `Inbound.UpdateUsers` 均被拒绝。解析失败的 `PrepareInboundRebuild` 在进入锁/封存前返回错误，不封存、不污染 pending，后续 Remove/Replan/Add 可正常恢复。
- **计划归属具体 Box**（`core/box.go`、`core/inbound_users.go`）：`Box.handovers` 改为每 Box 独立的 `inboundHandoverState`（`plans`、`busy` 令牌、`nextToken`、`mu`）；Core 不再持有全局 `authHandovers`；`Core.Stop` 只 `takeAll()` 当前被 detach 的旧 box 计划。旧 box 上的 Prepare/Retire/Add 只访问旧 box 状态，不可能看到或撤掉新 box 同 tag 计划；新 box 的 pending plan/preserved bob carrier 完全独立。
- **同入口非阻塞 busy 认领 + 显式重试**：
  - VLESS `AddInbound` 入口在 box 状态短临界区内检查 busy、记录 `plans[tag]`、认领 busy token，然后在锁外创建/启动监听器（网络操作不在锁内）；创建失败释放 busy、保留 plan；成功时仅当 busy token 仍属本次、`plans[tag]` 仍为同一 plan 且 box 仍 current 才删除 plan 并释放 busy；否则只移除**本 box/本 tag** 的刚创建实例并返回取消错误（busy 阻止同 box 其他同 tag Add，新 box 有独立 manager；不按裸 tag 误删新 box 实例）。
  - busy 期间同 tag 的 `PrepareInboundRebuild`、`RetireInboundAuthGenerations`、`AddInbound` 立即返回 `inbound <tag> auth handover is in progress`（非阻塞显式拒绝错误，不做等待/不修改 plan）；调用方必须保留任务并在在途操作结束后按原顺序重试。
  - `PrepareInboundRebuild` 在 `box.handovers.mu` 内检查 current/busy、对已有 plan Replan 或对旧 VLESS 入站封存并写入新 plan；对已封存对象报错不写 pending。
  - `RetireInboundAuthGenerations` 在 `box.handovers.mu` 内同时捕获本次要撤的 plan 与当前 VLESS 入站指针并认领 busy，随后解锁、在锁外调用 `RetireAll`/关闭路由会话/关闭 carrier；busy 期间同 tag 的 Add/Prepare/Retire 显式拒绝；plan 在关闭完成前的 deferred 清理中保留于 map，因此并发 `Core.Stop` 的 `takeAll()` 仍能看到并退役它，Stop 不会被暂停的 Retire 漏掉旧 bob carrier；最终只撤捕获的旧对象，不会按 tag 重新 Get 到后来的新实例。
  - `TestAddFailureAfterStopDoesNotRemoveNewBoxInstance` 与 `TestStopRetiresPendingPlanWhileRetirePaused` 进一步验证：旧 box Add 在 Stop/新 box 同名实例出现后失败清理只作用于旧 box manager；Retire 暂停时 Stop 仍会先关闭 pending plan 的旧 bob carrier。
  - 所有 busy/map/plan 锁只保护纯内存状态，网络监听创建、carrier/session Close 均在锁外执行。
- 测试屏障使用未导出（生产 nil）的 `coreInboundHandoverAfterCreateHook`、`coreRetireInboundAuthAfterBoxLookupHook`、`coreRetireInboundAuthAfterCaptureHook` 与通道/3 秒超时；不依赖 sleep 或仅 `-race` 断言。

## 2. 生产调用约束（供 apply 下一轮接线）

- 保持既有顺序：仍启用同 VLESS 兼容重建：`PrepareInboundRebuild(config)` → `RemoveInbound(tag)` → `AddInbound(config)`；失败重试可再 `PrepareInboundRebuild(最新 config)` → `RemoveInbound`（忽略 `os.ErrInvalid`）→ `AddInbound`。显式 restart/禁用/删除/类型变更/取消：`RetireInboundAuthGenerations(tag)` → `RemoveInbound(tag)`（→ 可选 `AddInbound(新 config)`）。整核 Stop/ReloadConfig 沿用 `Core.Stop`→`Core.Start`，Stop 自动退役旧 box 的 VLESS 令牌/pending plans/carrier。
- **新增错误/重试契约**：任何 `PrepareInboundRebuild`/`RetireInboundAuthGenerations`/`AddInbound` 返回 busy/已封存/取消错误时，不得把该轮视为成功，不得继续对旧对象调用 `UpdateInboundUsers`/删除已被取消的新实例；保留任务待办，待在途 Add/Retire 完成后从相应步骤重试。并发 Prepare 新目标在 Add 进行中收到 busy 后，必须等 Add 成功结束再对新实例重试 Prepare（目标不会静默丢失）；旧对象被封存后迟到的 `UpdateInboundUsers` 返回 sealed 错误，同样保留待办重试交接/重建而非把错误当成功。
- 旧 `RevokeInvalidInboundAuth(tag)` 原地契约不变；其他协议与非 VLESS 目标仍 `Supported=false`；05/06B 生产未接线，旧 05 故障探针保持原输出待下一轮 apply 改为硬断言。

## 3. 验证与未测

- 红灯/绿灯：`tmp/06a-handover/red-before.log`、`core-handover-race.log`、`vless-race.log`、`core-full-race.log`、`full-core.log`、`service-full.log`、`build-vet-diff.log` 全部通过；包括上一轮全部真实 VLESS TCP/smux bob 保留/下一轮 bob 轮换/另一入口/同 tag 重建/迟到握手/Stop/双向计数守恒。
- `TestRebuildPlanConcurrentAdoptAndRetire` 已增强为真实并发：不同目标（T1/T2 bob 不同凭据）的 Replan 与旧目标 adopt 并发，验证线性化后 T1 bob token 退役、alice token 保持、新目标 adopt 干净；adopt 与 RetireAll 并发，验证返回快照的所有 token 在 RetireAll 后均退役、退役后 adopt 必失败，不再先 `wg.Wait` 后串行调用。
- 回归命令：`go test ./core/... ./core/identity ./core/usersession -count=1`（`full-core.log`）、`go test ./core -count=1 -race`（`core-full-race.log`）、`go test ./core/protocol/vless -count=1 -race`（`vless-race.log`）、`go test ./service -count=1`（`service-full.log`）、`go build ./...` / `go vet ./core/... ./service` / `git diff --check`（`build-vet-diff.log`）均通过。
- 未测边界：仍无真实 UDP、50k/100k 真实并发/落库；05 尚未接新错误重试契约和 `RetireInboundAuthGenerations` 显式路径；其他协议/非 VLESS 目标/旧 legacy RemoveInbound 路径保持原边界；`Core.Start` 不经 `Stop` 覆盖运行中实例仍沿用现有 Stop/Start 契约。

---

# 第十二轮：QUIC 精确载体身份、连接生命周期绑定与 source 复用隔离

## 起点与提交

- 起点：`ec66f824220714e0c8a75623fa3d9c7745e5ff7a`（干净；未合其他 SHA）。
- 独立提交：
  - `fc4edc4551d701972551e95ad95ba4a32d903ede` `feat(usersession): add exact carrier key registration and invalidation seam`
  - `43961c4e538a0db75c20031ec954d97968af3ef3` `feat(quicgrace): bind exact per-connection carrier tokens and lifecycle cleanup`
  - `a7fe0917cc315eb23dced2ef2f7515fa67193ef7` `feat(quic): track TCP stream carriers by exact connection token`
  - 本文件所在文档提交。
- 本轮仅改 `core/quicgrace/`、`core/usersession/`、`core/protocol/{tuic,hysteria,hysteria2}/` 窄接缝、新增测试与文档；未改 VLESS、其他协议、05/service、数据库、计费、API、依赖或原测试。

## 1. 上游关联能力调查与裁决范围（A）

审计上游 `sing-quic v0.7.2-0.20261020082049-7e0a5869a5f4`、`quic-go v0.61.0-sing-box-mod.12` 后确认：

- **TCP 流可精确关联**：TUIC/Hysteria/Hysteria2 的 `handleStream` 将 `owner/serverConn`（嵌入 `*quic.Stream`；TUIC 区块读取用 `*bufio.CachedConn` 包装）交给 `Handler.NewConnectionEx`，其 `Context()` 继承 `quic.Transport.ConnContext` 返回的上下文。`quicgrace.transport` 现在设置 `Transport.ConnContext` 为每个握手申请一个进程内递增、不可复用的 carrier token（`Carrier`），不编码凭据/名称/地址；流 handler 从 `conn.Context()` 或经有界透明 `Upstream()`（≤16 层）解包后取得同一 `*Carrier`，不按 source、名称或前缀推断。
- **UDP 数据报不可精确关联（明确未支持精确路径）**：三协议 `handleUDPMessage` 构造 `udpPacketConn`/`canceler.NewPacketConn` 时使用 `auth.ContextWithUser(s.ctx, s.authUser)`，其中 `s.ctx` 是共享 `ServiceOptions.Context`（inbound/box 上下文），不是 ConnContext；`NewPacketConnectionEx` 得到的 `N.PacketConn` 经 `Upstream()` 只能到未导出 `udpPacketConn`（无 `Context()`/`Upstream()`），其 `LocalAddr()` 又是共享 listener 地址，无法证明属于哪个 `*quic.Conn`。按裁决不使用唯一同地址/最新名称/IP 前缀冒充，UDP 包路径保留原 legacy source-based 行为继续可用。
- **不可注入 ConnContext 的 inner listener 不可精确关联**：当 `quicgrace.Wrap` 检测到内层 TLS 实现 `qtls.ServerConfig` 时走 `inner.Listen/ListenEarly`，无法设置 `quic.Transport.ConnContext`，流 `Context()` 无 carrier token；协议 handler 检测 `carrier == nil` 时保留 legacy 路径（普通使用不禁用），但明确不提供精确代际/连接撤权。当前三协议使用 `tls.NewServer` 返回的 `*STDServerConfig`（不实现 `qtls.ServerConfig`），走可注入的 transport 路径。
- **载体身份与认证代际区分**：carrier token 是连接生命周期身份，不兼容/替代 `identity.AuthGeneration`；QUIC 协议仍未接认证代际撤旧，`TrackCarrier` 只校验 Principal 自带的 auth generation 若存在。**首次流之前撤权不声称支持**：`usersession.Registry` 在第一条已认证 TCP 流到达时才把 principal 绑定到 carrier；在此之前用户/ClientID 撤权在 registry 中无条目可定位该连接（握手失败由 ConnContext 上下文取消清理；listener Close 关闭连接）。

## 2. 实现与生命周期语义

- `core/quicgrace/quicgrace.go`：
  - `Options.Sessions != nil` 时在 `transport.ConnContext` 中创建 `Carrier`（进程全局递增 token，key 形如 `\x00quic-carrier:<seq>`，永不复用），用 `context.AfterFunc(ctx, carrier.onContextDone)` 关联握手失败/未接收连接关闭（第十三轮起，Accept 成功时停止该预接收回调，由连接 watcher 作为唯一 context-exit 清理入口）；`listener.Accept` 在把 `*quic.Conn` 交给 sing-quic 之前 `bind` carrier，连接 watcher 等待 `conn.Context().Done()` 后清理 Sessions 连接/载体并注销 registry；`listener.Close` 发 `CONNECTION_CLOSE` 后等待 watcher 完成，保证关闭返回时 Sessions/registry 引用回收。
  - `CarrierFromConn(conn any) *Carrier`：有界解包 `Upstream()` 与 `Context()` 查找 ConnContext 携带的 `*Carrier`；对无 carrier 的 UDP/特殊 listener 返回 nil；不持任何全局锁。
  - `Carrier.EnsureTracked(registry, principal) (token uint64, ok bool)`：第一流派生唯一 key 调用 `Registry.TrackCarrier(..., valid)` 注册一次；后续同载体多流复用同一 token；carrier 已 `InvalidateExactCarrier/legacyClosing/closed` 时拒绝（迟到流不能复活）；实际连接退出时由 `onContextDone` 注销 registry，而不是子流关闭时注销。
  - `Carrier.InvalidateExactCarrier()`（`Carrier.Invalidate()` 为精确载体兼容别名）仅做原子失效；`Carrier.Close()`（实现 `io.Closer`）在锁外关闭精确绑定的 `*quic.Conn`（`CloseWithError(0, "")`）、注销自身条目并移除 Sessions 索引，幂等且返回 nil（不触发地址 block）；`Sessions.Closer(source)` 的 legacy 按地址 closer 与首次精确登记通过 carrier 互斥认领（见第十三轮），精确已登记则跳过，源地址迁移不影响 carrier token（连接迁移测试验证）。
  - 保留原有 `Sessions.Closer(source)` 对非精确连接的行为与全部既有测试；新增只读诊断 `Sessions.LiveConnections()` / `Sessions.LiveCarriers()` 供残留检查。
- `core/usersession/registry.go`：
  - 新增 `TrackCarrier(principal, key, closer, valid func() bool) uint64` 与 `UnregisterCarrier(key, token)`：精确条目以不可复用 carrier key 存在 `sources`，复用既有 `byUser`/`byClient`/`byAuthGen` 索引，不扫描全体；`valid` 在 registry 锁内校验，配合 `InvalidateExactCarrier` 与仅限 exact 条目的锁内显式失效回调保证撤销后迟到流无法重新登记；条目 `exact=true`，`CloseUsers`/`KickUserSessions`/`CloseClients`/`CloseAuthGenerations` 均可精确命中并按既有语义在锁外执行 closer；`ErrNotClosed` 对 exact 条目不写地址 block，避免旧回调污染复用地址。
  - legacy `TrackIdentity`/`Bind`/`Unregister`/`Allowed` 键与行为保持；显式 `UnregisterCarrier` 只删 exact key，与 legacy source 键（地址字符串）天然不冲突。
- 三协议 `core/protocol/{tuic,hysteria,hysteria2}/inbound.go`：
  - `NewConnectionEx`（TCP 流）先取 `carrier := quicgrace.CarrierFromConn(conn)`；有精确 carrier 时**跳过** legacy `Allowed(source)` 地址 block 检查，认证后调用 `carrier.EnsureTracked(h.sessions, principal)`，失败/被撤则 `usersession.Reject`；成功则由 carrier 统一注册/注销。
  - `carrier == nil`（UDP 包连接或不可注入 inner listener）保持原 `Allowed(source)` + `TrackIdentity(principal, source, h.quic.Closer(source))` 历史路径；`NewPacketConnectionEx` 未改，继续可用但明确不具精确关联。
  - 混合流/包同入口：legacy source 条目使用地址键，独立于 exact carrier key，不覆盖/不注销 exact carrier；legacy source closer 跳过 `ExactTracked` 连接，不会误关精确载体；精确新流忽略 legacy 地址 block，旧地址 block 不继承给新连接。

## 3. 支持表与剩余限制

| 场景 | 精确连接载体生命周期/撤权 | 验证 |
|---|---|---|
| Hysteria TCP 流（标准 `*STDServerConfig` transport 路径） | 支持 | 真实本机 QUIC+TLS+Hysteria 握手回环（多流同 token、子流关闭、自然退出、主动踢、禁用新连接、旧回调/源复用隔离、混合 legacy 包路径） |
| TUIC TCP 流（标准 transport） | 支持 | 真实本机 QUIC+TLS+TUIC 握手回环（第十四轮：认证、多流同载体、关闭子流、按 ID 踢、无关客户、同源重新拨号新载体、退出清理）；原共享 quicgrace 载体测试保留 |
| Hysteria2 TCP 流（标准 transport） | 支持 | 真实本机 QUIC+TLS+Hysteria2 HTTP/3 认证握手回环（第十四轮同项）；原共享 quicgrace 载体测试保留 |
| 三协议 UDP 包连接 | 否（legacy source 路径保持可用） | Hysteria 合成包 handler 验证 legacy 仍登记且不误关同 source 精确流；真实 UDP/迁移未测 |
| 不可注入 ConnContext 的 inner `qtls.ServerConfig` listener | 否（legacy 路径可用） | 代码路径确认；未测自定义 inner listener 协议握手 |
| 首次流前的用户/ID 撤权 | 否（未声称支持） | 仅 carrier 首流注册后进入 registry；后续需上游在认证时暴露连接身份/认证代际或协议级绑定 |
| 载体身份 vs 认证代际 | 分离 | carrier key 独立于 `identity.AuthGeneration`；三 QUIC 协议认证代际未接（后续工作） |

- 其他剩余边界：legacy UDP/特殊 listener 条目仍无连接退出回调（受上游无关联限制，后续需上游/协议认证链路补齐）；精确路径仅覆盖 TCP 流，不用地址/名称/ID 伪推；TUIC/Hysteria2 真实 TCP 握手见第十四轮，仍未做真实 UDP 回环、其他协议真实握手或 5 万/10 万真实并发/吞吐结论。

## 4. 验证与日志

- 红灯（`tmp/06a-quic/red-before.log`，修改前真实 QUIC 回环）：`TestQuicLegacyExitLeavesStaleRegistryEntryTmp` 复现真实 QUIC 连接退出后 registry 仍残留可踢条目（`kicked=1`）；`TestQuicSourceCloserOldClosesReusedSourceNewTmp` 复现旧 source closer 关闭同源复用后的新连接（`Application error 0x0 (remote)`）。
- 绿灯（新增测试文件，未改任何原测试）：
  - `core/quicgrace/carrier_lifecycle_test.go`（`-race`）：`TestCarrierTokenBindsSameConnectionMultipleStreams`（多流同 token、CachedConn 解包、子流关闭不注销）、`TestCarrierRevocationClosesExactConnAndReusedSourceIsolation`（撤销精确 conn、旧延迟 Close/Unregister/legacy source closer 不影响同源新载体、legacy bob 条目不被串改、同源新连接真实 QUIC 可用）、`TestCarrierHandshakeFailureAndListenerCloseReclaimIndexes`（错误 ALPN 握手失败 carrier 回收、listener Close 后 sessions/carrier/registry 归零）、`TestCarrierConcurrentRevokeCloseAndRepeatedLifecycleNoResidual`（并发 Close/Kick/重复 12 轮建销后零残留、并发撤销+迟到 Ensure 不复活）、`TestCarrierSurvivesClientPathSwitchWithoutSourceBinding`（真实客户端 QUIC path add/probe/switch 迁移后同 token、旧源 closer 不关闭、撤销仍精确）、`TestCarrierIdleBoundConnectionStillRevocable`（无活动子流的空闲连接仍可撤销）。
  - `core/usersession/carrier_test.go`（`-race`）：exact key 隔离/重复键/legacy 混用、AuthGen/CloseUsers/Kick 索引、锁内 Invalidate 后迟到注册拒绝、ErrNotClosed 不 block 地址、blocking closer 屏障验证。
  - `core/protocol/hysteria/carrier_e2e_test.go`（`-race`）：真实 Hysteria 协议握手 + 固定本地 UDP 源复用：同一连接多流共享 carrier token、子流关闭、混合 legacy 包 handler 对同 source Bob 的踢不误关精确 Alice 载体且新流忽略旧地址 block、主动踢关闭 carrier 并允许新认证/新客户端重连获得新 token。
- 回归与静态：`tmp/06a-quic/affected-race.log`、`core-all-race.log`、`full-core.log`、`core-race.log`、`service-full.log`（`go test ./service -count=1`）、`build-vet-diff.log`（`go build ./...`、`go vet ./core/... ./service`、`git diff --check`）全部通过；原 quicgrace/协议/核心/服务测试保持通过。


---

# 第十三轮：QUIC 精确登记与旧 source 关闭互斥、清理完成与 listener.Close 时序

## 起点与提交

- 起点：`4a19acf19da12aaf7ca8babdba8df33fbd66f8e1`（干净；未合其他 SHA）。
- 独立提交：
  - `1b1aea1` `fix(usersession): restrict exact carrier invalidation to exact entries`
  - `6e4a958` `fix(quicgrace): order legacy close against exact registration and cleanup`
  - 本文件所在文档提交。
- 本轮仅改 `core/quicgrace/`、`core/usersession/`、新增测试与文档；未改协议、service/05、数据库/API/前端、依赖或原有用例断言。

## 1. 窗口一：旧 source closer 与首次精确登记严格互斥

- 旧实现：`sessionCloser.Close` 在 `sessions.mu` 内读 `ExactTracked()` 并选连接，解锁后调用 `CloseWithError`；`EnsureTracked` 不持 `sessions.mu`，且 `registry.TrackCarrier` 发布条目后才 `exactTracked.Store(true)`。若旧 closer 已选中未登记的连接并暂停，另一用户同地址连接可完成 `EnsureTracked` 并开始服务，旧 closer 恢复后仍会关闭这个已精确登记的新载体；仅“解锁前再读一次 bool”不能封住该窗口。
- 修复：`sessionCloser.Close` 在 `sessions.mu` 内仅对同 source 连接调用 `carrier.claimLegacyClose()`；`claimLegacyClose` 在 `carrier.mu` 内原子判定：若已 `cleaned/invalidated/exactTracked/registry != nil` 返回 false（跳过后该连接保持存活，若最终无匹配返回 `ErrNotClosed`，不写地址 block）；否则置 `legacyClosing=true` 且 `invalidated` 原子为 true 并返回 true（旧关停取得不可逆处置权）。
- `EnsureTracked` 全程持 `carrier.mu`：先检查 `invalidated/cleaned/legacyClosing`，再调用 `registry.TrackCarrier`，仅成功后才在同一临界区写入 `registry/token` 并置 `exactTracked=true`。因此顺序严格二选一：
  - 精确登记先提交：`exactTracked/registry` 已可见，旧 source closer 的 `claimLegacyClose` 返回 false 并跳过，不关闭该连接。
  - 旧关停先认领：`legacyClosing/invalidated` 已置位，迟到 `EnsureTracked` 返回 `(0, false)` 且不会调用 `TrackCarrier`、不发布 registry 或 session 残留。
- `CloseWithError` 仍在 `sessions.mu` 释放后执行；所有判定/失效只涉及内存状态，不在锁内做网络关闭或慢 I/O。
- `usersession.Registry` 的锁内失效回调收敛为显式 `ExactCarrierInvalidator` 接口（方法 `InvalidateExactCarrier()`），仅对 `entry.exact` 条目调用，实现仅允许原子失效；legacy 条目的 closer 即使实现同名方法也绝不会在 registry 锁内被调用。`Carrier.Invalidate()` 保留为精确载体兼容别名，内部同样只做原子 store。

## 2. 窗口二：first-detach 暂停、并发清理与 listener.Close 完成语义

- 旧实现：各清理入口先在自己路径内置 `cleaned=true` 并返回 detach 结果，再在锁外注销/移除。若拥有首次 detach 的路径暂停在 detach 之后，另一条清理路径看到 `cleaned` 只做部分移除；`listener.Close` 只等待 accepted watcher，而 watcher 不等待首次 owner 真正注销 registry，导致 `listener.Close` 提前返回但 registry/session 索引仍有残留，只能靠后续调度最终一致。
- 修复：`Carrier.cleanup()` 使用 `sync.Once` 作为唯一索引清理入口：锁 `carrier.mu` 取出 `conn/registry/token` 并置 `cleaned/preAcceptStop=nil`，锁外执行 `Registry.UnregisterCarrier`、`Sessions.removeCarrier`、`Sessions.remove(conn)`，最后记录 `cleanupConn`；其他并发清理路径在 `sync.Once` 内等待首次 owner 完成真实索引释放后才返回。`Cleanup` 不调用 `CloseWithError`；`Carrier.Close()` 仅在自身为 cleanup owner 且 `cleanup` 已完成后于锁外关闭 `*quic.Conn`，context 回调从不做网络关闭也不等待 `Carrier.Close`，避免 `CloseWithError` 与 Context 回调互等。
- 减少重复清理入口：`ConnContext` 的 `context.AfterFunc` 仅负责未 Accept/握手失败连接；`listener.Accept` 在 `l.mu` 内 `bind` 成功后调用 `stopPreAcceptCleanup` 停止预接收回调（若回调已经启动则等待其 cleanup 并丢弃该连接），随后登记 accepted wg、加入 Sessions 并启动 watcher；accepted 连接仅由 watcher 在 `conn.Context().Done()` 时同步执行 `cleanup`（等待 owner 完成索引释放），再 `l.accepted.Done()`。`listener.Close` 等待 accepted watcher 完成后再关闭 acceptor/transport，因此其返回时对应的 registry/session/carrier 索引已经释放，不依赖超时等待最终一致。
- `listener.Close` 仍只对已 Accept 的连接负责；未 Accept 的握手失败连接继续由 ConnContext 的 AfterFunc 清理（与上一轮边界一致）；UDP 包与不可注入 inner listener 的 legacy 路径不受影响。

## 3. 测试与验证

- 红灯（`tmp/06a-quic2/red.log`，修改前的真实 QUIC 回环 + 测试屏障）：
  - `TestLegacySourceCloserSelectionAndExactRegistrationAreMutuallyExclusive/legacy-first...` 复现旧 closer 暂停后迟到精确登记仍成功并发布 registry 条目（`exact registration succeeded after legacy disposition: token=1 ok=true`）。
  - `TestCarrierCleanupOwnerWaitsBeforeListenerCloseReportsCleanup` 复现 `Carrier.Close` 首次 detach 暂停时 `listener.Close` 提前返回（`listener.Close returned before first cleanup finished: <nil>`）。
- 绿灯（全部启用 `-race`）：
  - `core/quicgrace/lifetime_race_test.go`：`TestLegacySourceCloserSelectionAndExactRegistrationAreMutuallyExclusive`（legacy-first 拒绝迟到精确登记且零残留；exact-first 存活并可由精确撤权关闭）、`TestCarrierCleanupOwnerWaitsBeforeListenerCloseReportsCleanup`（`Carrier.Close` owner 暂停，watcher/listener.Close 阻塞；释放后立即 sessions/carriers 归零且 `KickUserSessions` 为 0）、`TestCarrierCleanupFirstDetachByWatcherBlocksListenerClose`（客户端关闭后 watcher 拥有 first detach 并暂停，`listener.Close` 阻塞至释放，返回时索引已释放）。
  - `core/usersession/carrier_test.go`：新增 `TestLegacyEntryNeverCallsExactCarrierInvalidator` 验证 legacy 条目 closer 即使实现 `InvalidateExactCarrier` 也不会在锁内被调用，仅执行锁外 `Close`；原 exact key/AuthGen/Kick/blocking closer 用例保持通过。
  - 真实 QUIC 测试屏障通过测试专用 `atomic.Pointer` 测试钩子（生产 nil）与通道/3 秒有界等待实现；无 `sleep`，200ms 仅为断言“尚未返回”的有界 select 超时，不用于等待最终一致。
- 回归与静态：
  - `tmp/06a-quic2/targeted-race.log`：`go test ./core/quicgrace ./core/usersession -count=1 -race` 通过。
  - `tmp/06a-quic2/affected-race.log`：`go test ./core/protocol/hysteria ./core/protocol/tuic ./core/protocol/hysteria2 -count=1 -race` 通过（TUIC/Hysteria2 无测试文件，完成编译）。
  - `tmp/06a-quic2/build-vet-diff.log`：`go build ./...`、`go vet ./core/... ./service`、`git diff --check` 通过。
- 未测/边界：未新增真实 TUIC/Hysteria2 握手、真实 UDP 回环或 5 万/10 万并发/吞吐结论；首次认证流前撤权与 UDP 包精确关联仍不声称支持；模式仍不用名称/地址猜测，也不禁用 legacy UDP/inner listener；不修改协议行为与 05 接线。


---

# 第十四轮：TUIC/Hysteria2 真实握手载体证据与 cleanup owner 收尾

## 起点与提交

- 起点：`930d6e5c283fcb26d96e143fa52a3421a77d2a75`（干净；未合其他 SHA）。
- 独立提交：
  - `0f769a6` `refactor(quicgrace): keep cleanup conn local to owner closure`
  - `790ebd6` `test(tuic): exercise real handshake and exact carrier lifecycle`
  - `480ff59` `test(hysteria2): exercise real handshake and exact carrier lifecycle`
  - 本文件所在文档提交。
- 本轮仅改 `core/quicgrace/quicgrace.go` 窄收尾、新增 `core/protocol/{tuic,hysteria2}/carrier_e2e_test.go` 与文档；未改任何协议生产代码、原测试断言、Hysteria/QUIC/legacy 用例、05/数据库/依赖或版本。

## 1. cleanup owner 局部 conn 收尾

- `Carrier` 结构体移除 `cleanupConn *quic.Conn` 缓存字段；`Carrier.cleanup(closeConn bool)` 在 `sync.Once.Do` 闭包内使用该次调用局部变量 `conn` 完成 detach 与 `Sessions.remove` 清理，不再为每个已退役 carrier 强持有连接，也去掉 `sync.Once` 之后的二次 `c.mu` 取锁与公共缓存读取。
- `Carrier.Close()` 只以 `cleanup(true)` 调用：若本调用是 `Once` owner，则在 `sync.Once` 返回后于所有锁外调用 `conn.CloseWithError(0, "")`；非 owner 调用不持有/关闭 conn（若清理已由连接 context 退出完成，连接已由 context 关闭）。`onContextDone()` 调用 `cleanup(false)`，不进行网络关闭。并发清理仍在 `sync.Once` 内等待首次 owner 完成实际 `UnregisterCarrier`/Sessions 索引释放后才返回，保留上一轮“等待实际注销、网络关闭锁外、Context 回调与 Close 不互等”的全部语义。
- 回归：`tmp/06a-quic3/cleanup-refactor-race.log` 通过 `go test ./core/quicgrace ./core/usersession ./core/protocol/hysteria -count=1 -race`，覆盖真实 QUIC 清理/first-detach 与 watcher/listener.Close 交错、精确/legacy 互斥、Hysteria 真实回环及原断言。

## 2. TUIC 真实握手与精确载体证据

- `core/protocol/tuic/carrier_e2e_test.go` 真实启动生产入口 `NewInbound` + `Inbound.Start`（临时 ECDSA 证书、本机 `127.0.0.1` 临时 UDP 端口、TLS ALPN `h3`），使用上游真实 `sing-quic/tuic.Client.DialConn` 完成 TLS/QUIC 握手、UUID/password 认证与 TCP 流；身份注册表 `alice=42`、`bob=99` 经 `identity.ContextWithRegistry` 注入生产入站。
- 断言：
  - 路由回调收到的真实 TUIC 连接（可能经 `CachedConn` 包装）通过 `quicgrace.CarrierFromConn(conn)` 解析到非空 carrier，且与 `route1.carrier`/`EnsureTracked` token 一致；`inbound.quic.LiveConnections()==1 && LiveCarriers()==1`。
  - 同 `tuic.Client` 第二次 `DialConn` 复用原 QUIC 连接：`route2.carrier == route1.carrier`、同 token，连接/载体数保持 1。
  - 关闭第一个子流并等待路由端 `done` 后，第二条流仍可回显，第三条子流仍解析同一 carrier，连接/载体索引不丢；`bob` 使用独立凭据/独立 carrier 且长连接全程存活。
  - 无关 ID `CloseClientSessions([]uint64{999}) == 0`；`KickClientSessions(42) == 1`（按捕获的稳定 ClientID 只切断 alice 的旧 carrier/全部旧流），旧流读写失败、旧 carrier `EnsureTracked` 返回 false、live 连接/载体只剩 bob 的 1 个，bob 长连接继续回显。
  - 关闭旧客户端后以同一 alice 有效凭据、同一固定本地 UDP 源端口重新拨号（显式新客户端/新连接，不复用旧连接）获得与旧 carrier 指针/token 均不同的全新 carrier 并成功回显；证明不是按同地址/固定名称/固定端口推断，且旧 carrier 无法重开。
  - 关闭所有客户端后等待 `LiveConnections/LiveCarriers == 0`、`KickClientSessions(42/99) == 0`；显式 `scope.Close()` 后索引仍为 0。
- 首次真实握手用例运行即通过（生产代码已按上一轮接好精确 carrier，本轮只补真实验证，无伪造认证或绕过握手；未制造人为红灯）：`tmp/06a-quic3/tuic-first.log`、`protocol-race.log`、`protocol-race3.log`、`affected-race.log`。

## 3. Hysteria2 真实握手与精确载体证据

- `core/protocol/hysteria2/carrier_e2e_test.go` 真实启动生产入口 `NewInbound` + `Inbound.Start`（临时 ECDSA 证书、本机 `127.0.0.1` 临时 UDP 端口、ALPN `h3`），使用上游真实 `sing-quic/hysteria2.Client.DialConn` 完成 QUIC/TLS、HTTP/3 密码认证与 TCP 流；同样注入 `alice=42`、`bob=99` 稳定身份。
- 断言与 TUIC 对齐：
  - 路由真实 `*hysteria2.serverConn` 经 `CarrierFromConn` 解析非空 carrier，经 `EnsureTracked` 返回真实认证登记的 alice token；`LiveConnections/LiveCarriers == 1`。
  - 同客户端多流复用同一 carrier/token；关闭子流后其余流与第三条流仍工作且同一 carrier；bob 独立 carrier 长连接存活；无关 ID 关闭为 0。
  - `KickClientSessions(42) == 1` 关闭 alice 旧 carrier 及旧流，旧 carrier `EnsureTracked` false、旧流不可用，bob 长连接保持；关闭旧客户端后以同有效凭据、同固定本地 UDP 源端口重新拨号得到全新 carrier/token 且可用。
  - 自然退出后 `LiveConnections/LiveCarriers == 0`、ID 42/99 无残留；显式 `scope.Close()` 后索引为 0。
- 证据：`tmp/06a-quic3/hy2-first.log`、`protocol-race.log`、`protocol-race3.log`、`affected-race.log`。

## 4. 回归、静态检查与未测边界

- 受影响定向 race：`tmp/06a-quic3/affected-race.log` 通过 `go test ./core/quicgrace ./core/usersession ./core/protocol/hysteria ./core/protocol/tuic ./core/protocol/hysteria2 -count=1 -race`；`protocol-race3.log` 通过 TUIC/Hysteria2 真实握手用例 `-count=3 -race`；原 Hysteria 真实回环、原 QUIC 清理/交错/迁移/并发撤权及全部 legacy 断言未修改且通过。
- 静态：`tmp/06a-quic3/build-vet-diff.log` 记录 `go build ./...`、`go vet ./core/... ./service`、`git diff --check` 与最终 HEAD 干净状态。
- 未测/边界：本轮新增真实握手仅覆盖 TUIC/Hysteria2 TCP 流；UDP 包路径、特殊 inner listener 和首次认证流前撤权仍不宣称精确支持（legacy 路径保持可用）；未改协议认证代际/结构交接、05/service 接线、数据库/API/前端；无公网/现场/2095/其他工作树操作、无真实 UDP 回环或 5 万/10 万真实并发/吞吐结论。


---

# 第十五轮：TUIC/Hysteria2 路由身份与自动精确登记最终证据

## 起点与提交

- 起点：`bb04493e2c2c5a5c2db064f138b4e14a0b61183d`（干净；未合其他 SHA）。
- 独立提交：
  - `79b65e6` `test(quic): verify routed principal and exact tracking from production`
  - `17c332e` `test(quic): assert routed conn carrier identity per stream`
  - 本文件所在文档提交。
- 本轮只改 `core/protocol/tuic/carrier_e2e_test.go`、`core/protocol/hysteria2/carrier_e2e_test.go` 与文档；未改任何生产代码、原断言、依赖或版本。

## 1. 路由回调捕获与正向登记证明

- 两份测试的 router 回调现在直接从 `ctx` 读取 `identity.PrincipalFromContext`，并在首次路由回调时同时捕获：
  - 认证上下文中的 `identity.Principal`（稳定 ClientID 与认证时 Name）及是否成功取得；
  - 被路由真实 `conn` 解析出的 `quicgrace.Carrier` 及回调当时的 `carrier.ExactTracked()`；
  - 协议入站上报的真实 `metadata.Source`。
- 测试先断言 alice（42）、bob（99）、同载体第二/第三条流以及重连后的新 Alice 均已从生产路径自动得到正确 ID/Name、routed conn 精确解析到 carrier、回调时 `ExactTracked()` 为 true，然后才做后续检查；不再手工构造 `identity.Principal` 作为正向注册来源。若保留同 token 断言，只使用已核实的路由 principal，并在此前已证明生产自动精确登记之后调用 `EnsureTracked` 读取既有 token。
- 实际 source 也被核对：alice 第一条流及同载体后续流、重连后的全新 alice 连接均实际复用同一个固定本地 UDP source 端口，bob 使用另一个固定真实 source 端口；既证明同源复用不是按地址推断 carrier（新连接仍获得不同 carrier/token），也确认测试所声称的端口复用确实发生。

## 2. 旧载体退出证据与非 timeout 关闭检查

- `expectTUICClosed` / `expectHY2Closed` 改为只读旧流并显式拒绝本地 deadline/timeout：若旧流只等到本地读 deadline 或仍可读，测试直接失败；接受的是非 timeout 的关闭/EOF 错误，不把本地超时当作断开证明。
- `KickClientSessions(42)` 后同时验证：旧流非 timeout 关闭、旧路由服务端流在有限时间内结束时通知（`waitTUICClosedRoutes`/`waitHY2ClosedRoutes`）、旧 carrier `EnsureTracked` 为 false、`KickClientSessions(42)==0`（重连前旧精确条目已注销）、`LiveConnections/LiveCarriers` 只剩 bob 的 1 个载体、bob 长连接继续回显；之后有效凭据的全新 alice 客户端以同一真实 source 端口重新认证并获得新 carrier/token，最终自然退出与 `scope.Close()` 后索引归零。
- 负对照使用私有 `git archive` 副本（不改正式树、不复制上游、不改依赖）：在副本 `core/protocol/tuic/inbound.go` 临时绕过唯一的自动 `carrier.EnsureTracked` 调用后，TUIC 真实握手用例在首次回调断言即红：`routed alice carrier not exact-tracked by production before test assertion`；正式源未受影响，日志 `tmp/06a-quic4/negative-tuic-registration.log` 不含凭据。

## 3. 验证与边界

- `tmp/06a-quic4/tuic-strict-first.log`、`tmp/06a-quic4/hy2-strict-first.log`：两条真实协议握手用例 `-race` 单次详细通过；`tmp/06a-quic4/strict-race3.log`：TUIC/Hysteria2 `-count=3 -race` 通过。
- `tmp/06a-quic4/targeted-race.log`：最终两份协议测试 `go test ./core/protocol/tuic ./core/protocol/hysteria2 -count=1 -race` 通过；`tmp/06a-quic4/diff.log`：`git diff --check` 与最终干净 HEAD 记录。
- 本轮未改生产语义，不重跑大档或其他测试；UDP 包、特殊 listener、首次认证流前撤权仍不宣称精确支持，未改 AnyTLS 或其他协议实现。
