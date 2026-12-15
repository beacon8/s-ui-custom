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
