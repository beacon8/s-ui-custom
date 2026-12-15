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

计数字段全部改为**单调累计**，不再用 `Swap(0)` 清零；读取不消耗，确认用逐键高水位推进：

- `TrafficBatch { ID, Instance, SampledAt, Inbound []TagTraffic, Outbound []TagTraffic, Users []UserTrafficDelta, Unmanaged []TagTraffic }`
  - `UserTrafficDelta { ClientID, Name, Up, Down }`：按 `(ClientID, Name)` 记录认证时捕获名，结算按 `ClientID` 汇总；同一 ID 改名前后可同时出现不同 Name 的条目（旧会话旧名、新会话新名），总量都归同 ID。
  - `Unmanaged []TagTraffic`：有名字但无稳定 ID 的流量（仅名字协议、静态/非受管用户）；不得记进任何客户行。
  - 未标识（无用户）流量只进 inbound/outbound 与 session 自身计数。
  - `ID` 每 tracker 以纳秒起点单调递增，另带 `Instance`（跨进程/重启必须同时校验）；空批次也有 ID，可确认一次。
- `SessionTracker.ReadTrafficBatch() TrafficBatch`：返回“自上次确认（或旧 GetStats 排空）以来”的不可变增量快照（按 Tag/ClientID 排序在锁外完成）；不再要求调用方清零；未确认时重复读取会包含同一批旧量与期间新量；读取时同时保存该批累计高水位快照。
- `SessionTracker.AckTrafficBatch(batchID uint64) bool`：仅把该批快照包含的键高水位推进到快照值（取 max）。确认只覆盖该批读到的字节：
  - 确认前失败可重读，旧量 + 新量都还在；
  - 确认交错新流量：ack 旧批只推进到旧快照，读后新到的字节保留；
  - 重复确认、未知 ID、已驱逐 ID 返回 `false` 且不改任何水位；
  - 新批先确认、旧批迟到确认不会回退水位；
  - 未确认批次快照最多保留 `MaxOutstandingTrafficBatches=32`；驱逐仅使旧 batchID 不可确认（记录 warning 日志），单调计数与未确认字节仍可由下一次读取完整重读，不丢量。
- `SessionTracker.TrafficBatchMode() bool`：是否已切到批次模式。

### 与现有 `GetStats` 的互斥和切换

- 旧 `GetStats() *[]model.Stats` 签名、返回结构、按资源/标签投影、只返回有增量方向、失败/第二次读为空的行为保持；内部从 Swap(0) 改为“单调计数 delta + ack 水位”，连续调用不会重复输出。
- 默认仍是旧路径（未启用新计费路径）：旧的 10 秒 `SaveStats` 继续调用 `GetStats`，不产生行为变化。
- 切换方式：首次调用 `ReadTrafficBatch()` 把该 tracker 置入一次性批次模式。此后 `GetStats()` 返回空切片且**不消耗**任何计数，避免旧 cron 与新 06B 成为双重消费方。旧 `GetStats` 若先运行，会同时推进 identity/unmanaged 水位，之后切换批次不会重复计旧量。
- 反向切换只能在核心/Box 重建后生效（新 tracker 默认旧模式）；服务 06B 接入批次后必须停止旧 `SaveStats` 的 `GetStats` 排空路径并使用批次 API。
- `UserSpeedSnapshot`、`UserRuntimeSnapshot`、`UserSessions` 等面板读取只读单调计数，不消费用量；`GetStats` 不再清零 live 计数，因此已关闭会话的字节仍计入累计速率快照。

## 认证到首次计数的竞态边界

- 对上述 8 个协议：身份随用户授权表（协议服务内部的 auth map/slice）一起进入认证匹配；认证成功返回的 `Principal` 已在同一表条目中，随后立即写入 ctx，再延迟路由/多路复用开流/建立会话都不会重新按当前名字认领。实测覆盖：VLESS TCP 改名保持同 ID、同名重建新 ID、旧会话继续到达与关闭余量、VLESS smux 载体认证后改名/重建、合成认证后延迟路由与 UDP。
- 仍存在的边界：
  1. 上游协议服务的 `UpdateUsers` 直接替换普通 map，本身未与本项目锁同步；在极窄的“授权表替换瞬间与并发握手认证”窗口内，单条连接采用旧表还是新表由上游决定，但该表条目内的 `ClientID+Name` 始终成对，不会把旧凭据记到新 ID 或把新凭据记到旧 ID。05 接入时应按完整快照先更新 `Core.SetClientIdentities`，再对受影响入站调用 `Core.UpdateInboundUsers`（或全量重启），并避免对该进程内旧表做部分双写。
  2. 仅能提供名字的协议/入口：AnyTLS（外部模块认证只返回 name）、sing-box 外部 SOCKS/HTTP/Mixed/Naive/ShadowTLS、Shadowsocks Relay 目标模式、未认证/无用户流量，当前一律落 `Unmanaged`（ClientID=0），不会冒充已绑定客户 ID。若要把这些入口也计入 `client_usage`，需 05 配合替换/包装其认证表，使认证结果本身携带 `ClientID`（或上游模块支持），不能用路由时查当前名称替代。
  3. `Core.SetClientIdentities` 只更新授权快照源；正在运行的协议认证表要等 `UpdateInboundUsers`/重启才重建。只调用 Set 不应用入站时，现有连接与新认证仍沿用核心当前有效认证表，这是有意的“跟随有效授权”。

## 06B / 05 服务接线（本轮未改，待集成）

### 06B：`service/stats.go.SaveStats`（及不可变批次落库）

1. 在 `SaveStats` 中用 `batch, ok := st.ReadTrafficBatch()` 取代 `st.GetStats()`；保留 `Instance` 与 `batch.ID` 作为批次身份，与用量增量/去重进度在**同一数据库事务**提交；提交成功后才调用 `st.AckTrafficBatch(batch.ID)`。
2. 提交失败/进程中断前**不要确认**；下次读取会重新返回未确认旧量 + 期间新量，可重放。确认丢失时旧 batchID 在 `MaxOutstandingTrafficBatches` 内仍可确认；已驱逐时返回 false，按未确认重读即可（06B 用批次 ID/实例去重避免重复入账）。
3. `batch.Users` 按 `ClientID` 聚合（同名不同 ID 分开，改名前后不同 Name 归同 ID）写 `client_usage`；`Unmanaged` 不写 `client_usage`（如需历史统计可单独按 Tag 写 stats）；`Inbound/Outbound` 投影继续写资源统计。
4. 校验 `batch.Instance` 等于当前 tracker 实例，跨核心重启/进程重启不把旧实例批次 ID 与当前批次混同；旧 `pendingStats/pendingUsage` 的合并逻辑仅保留给未切换的旧路径，批次模式中不要再调用 `GetStats`（它在批次模式返回空，不会误吞，但也不提供数据）。
5. 当前 `service/stats.go` 未在本分支修改，仍调用 `GetStats`；因此 06 全链路尚未启用，未宣称端到端完成。service 层既有 `GetUserRates`、`GetSessions`、`SessionIndexService` 面板读取已非破坏性，不受批次切换影响。

### 05：核心身份快照应用

- 建议在 `ConfigService.syncUserLimits`/核心启动前同步一份完整 `name -> client_id` 快照调用 `corePtr.SetClientIdentities(identities)`，再 `Start`；这样初始协议认证键直接携带稳定 ID。
- 在 `InboundService.UpdateInboundsUsers` 更新允许列表前，用同一完整授权快照调用 `corePtr.SetClientIdentities`，随后对受影响入站调用现有 `corePtr.UpdateInboundUsers`，使协议认证表的键在同一业务提交流程内换成新 `ClientID/Name`；旧会话、旧载体继续持有旧认证键。
- 删除/禁用/改名由完整快照自动移除旧名；同名重建必须给出新 ID，不能复用旧 ID。删除后清理旧会话仍沿用 09 的 `CloseByInboundUsers`/`KickUserSessions` 按有效授权名集合执行；若要按稳定 ID 踢人，需 05/03 后续把入站 keep 集与 identity 连接起来。
- 未接线前所有流量保持旧的 name 投影（`GetStats`）与 `Unmanaged`，不会错误归到某个客户 ID。

## 本轮验证与证据

### 命令与结果

- `go test ./core/... -count=1 -timeout 240s`：通过（含 `core`、`core/usersession`、`core/quicgrace`，所有协议包编译通过）。
- `go test ./service -count=1 -timeout 240s`：通过（含 09 真实 SOCKS 会话/踢人、动态限速、双库/配置回归）。
- `go test ./core -run 'TestTrafficBatch|TestStableIdentity|TestIdentityRegistry|TestSessionTracker|TestUserSpeedSnapshot|TestSetUserRates|TestIPKey|TestUserSessionPageAllocation' -count=1 -race -timeout 180s`：通过。
- `go test ./core/protocol/... ./core/identity ./core/usersession -count=1 -race -timeout 180s`：通过。
- `go vet ./core/... ./service`：无输出；`git diff --check`：无空白错误。

### 新增定向测试

- `core/tracker_usage_test.go`：
  - `TestTrafficBatchIdentityFixedAcrossRenameRecreateAndClose`：身份 42 改名（alice→alice2）保持同 ID；同名 alice 重建为 99 后旧会话继续到达/延迟关闭/关闭后余量全部留在 42，不进入 99；Session.ClientID 核对。
  - `TestTrafficBatchDelayedRoutingCapturesOldIdentity`：认证后授权快照从 42 改为 99，再路由建立会话仍记 42。
  - `TestTrafficBatchUnmanagedUnidentifiedAndUDP`：非受管有名用户名进 `Unmanaged`，空用户只进资源统计；UDP 路由连接按稳定 ID 计上下行。
  - `TestTrafficBatchUnmanagedSameNameIsNotChargedToClientID`：同名未受管流量不混入受管 ID。
  - `TestTrafficBatchReadRetryAndInterleavedAck`：首次读取不 ack 后重读合并旧量+新量；重复确认/未知确认 false；读后新流量不被旧 ack 吞掉；旧批迟到 ack 不回退水位。
  - `TestTrafficBatchOutstandingCapKeepsUnackedBytes`：超过 32 个未确认快照驱逐旧 batchID，但字节仍由下一次读取保留。
  - `TestTrafficBatchAndLegacyGetStatsAreMutuallyExclusive`：旧 GetStats 先排空后新批次不重计；切换批次后 GetStats 返回空且不消费。
  - `TestTrafficBatchPanelReadsDoNotConsume`：速率/会话页/运行时读数不消费批次流量，读后批次仍完整。
  - `TestTrafficBatchConcurrentReadAck`：并发收发+读取+确认+面板读取 race 测试。
- `core/identity_e2e_test.go`：
  - `TestStableIdentityRealVlessRenameRecreate`：隔离本机 VLESS 真实协议连接（经本机 socks 客户端核心到本机 echo），验证认证时绑定 42、改名同 ID、同名重建新 ID 99、旧 TCP 连接继续到达/关闭后余量仍归 42。
  - `TestStableIdentityRealVlessMultiplexKeepsCarrierAuth`：隔离本机 VLESS smux；更新认证表与身份快照后旧载体新开流仍归旧身份，新载体归新身份。
  - `TestIdentityRegistrySnapshotAndPrincipal`：快照替换、空/零 ID 过滤、删除/重建。
- 09 与限速回归：原 tracker/session/index/IP/rate 测试与 `service/session_index_test.go`、动态限速测试全部通过；未改限速/窗口语义。

### 真实协议覆盖与仅模拟部分

- 真实协议（隔离本机小样）：VLESS TCP 与 VLESS smux 多路复用，覆盖认证绑定、改名同 ID、同名重建新 ID、旧会话继续流量、关闭余量。
- 仅代码路径/合成计数验证：VMess、Trojan、Shadowsocks multi、Snell、Hysteria、Hysteria2、TUIC 使用同一 `identity.Principal` 认证键模式，已编译但未逐一跑真实协议握手；TCP/UDP 计数合成验证覆盖 UDP；未做大规模真实连接。

### 未持久化窗口与限制

- core 只提供内存单调计数与批次确认，不做持久队列/SQL/磁盘落库（按任务交给 06B）。未确认字节在进程存活期间不会丢：读取失败/重复读取/确认失败/确认交错新流量均可重读；**进程崩溃、核心销毁或重启时，尚未确认的字节只存在于内存中，会丢失**。窗口 = 上次成功确认到进程丢失之间的全部未确认量；06B 需要 10 秒周期及时排空、失败重试和核心重启前尽量结清，并明确记录启动/停机边界。
- 每会话除旧的 inbound/outbound/user 计数外，受管会话多挂一对 identity 原子计数，非受管有名会话多挂一对 unmanaged 原子计数；这是复用现有 `bufio.Int64CounterConn` 计数切片的代价，未在 5 万/10 万规模重测 CPU/RSS。
- 身份计数 map 按 `(ClientID, Name)` 与 unmanaged 名称保留到 tracker 生命周期，改名次数多时会有有限条目增长；未设上限清理，100k 规模内存待集成压测。
- 批次快照最多 32 个未确认；超过后旧 batchID ack 返回 false 并打 warning，字节不丢但需要 06B 按新读取批次重试。
