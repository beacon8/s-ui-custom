# 100k apply 分支执行记录（05 核心应用）

## 状态与边界

- 分支：`beacon8/sui100k-apply`，工作树 `/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-apply`
- 起点：`2bbcff85dec2bc9e6fe3c7afa9fb2af445648760`（V3 02C/06A/09 联测 SHA；未合入其他分支或 SHA）
- 仅本地提交，未推送、未合 main、未发布、未改版本；未触碰现场库、2095、外部代理或真实凭据。
- 提交：
  - `14e35754eda7f80f6029fe15605933723ad8eabd` `feat(identity): immutable authorization snapshot views`
  - `3005f47b2c9646d5d54efc32eab8ae45f90081f8` `feat(core-apply): commit-ordered durable core apply with post-commit publish`
  - 本文件所在文档提交。
- 改动文件：`core/identity/identity.go`（Snapshot 视图）、`core/identity/snapshot_test.go`、`core/inbound_users.go`（提交前配置校验方法）、`service/core_apply.go`（新增）、`service/core_apply_test.go`（新增）、`service/config.go`、`service/inbounds.go`、`service/outbounds.go`、`service/endpoints.go`、`service/services.go`、`service/import_nodes.go`（仅 `LastUpdate` 原子写）、`service/setting.go`（仅 `ResetSettings` 保留内部状态行）、`service/client.go`（按补充授权仅原 3 处 `LastUpdate` 与必要 import）。未改 `stats.go`、`dynamic_limit.go`、`tracker*`、`client_resource*`、`client_page*`、协议、API、cron、前端、数据库结构/备份及原集成测试。

## 持久化位置与版本

- **没有新增或注册数据库表**。沿用已有 `settings` 表的 bookkeeping 行：`key = "coreApplyState"`（同 `migrated*` 旧模式）。
- 该 key 不在 `defaultValueMap`：`SettingService.GetAllSetting` 过滤未知 key，`SettingService.Save` 拒绝未知 key（`unknown setting`），不会通过设置接口泄露或被覆盖。
- 按补充授权，`service/setting.go` 的 `ResetSettings` 只额外保留 `coreApplyState`（与 `version` 同留），其他重置行为不变。
- 值为小 JSON：`{"version":N,"applied":M,"pending":[...],"outcomes":[...]}`：
  - `version` 每次业务提交递增；`applied` 为已确认生效版本；`pending` 为已提交未应用任务及重试次数/最近错误；`outcomes` 保留最近 128 个版本的 `noop|pending|applied|failed|superseded` 状态。
  - 版本顺序不是时间秒或 `Max(changes.id)`：`ConfigService.Save` 与 `RunCoreApplyTx` 在事务提交期间持有进程内 `coreCommitMu`；`RegisterCoreApplyTx` 在事务内最后一步对状态行做 `FOR UPDATE`（PG）或依赖 SQLite writer 锁递增并写回，因此版本递增顺序即提交顺序。
  - 支持 `CoreApplyRequest.ExpectedVersion` 乐观校验；冲突回滚调用方事务。
- 备份/恢复：`settings` 已随现有备份复制；旧备份/恢复缺少该行为空状态（版本从 0 开始，启动时由完整快照对齐）。`pending` 最多 32 条，超出时合并为最新版本的统一对账任务并把旧版本标为 `superseded`；自动重试上限 `maxCoreApplyTries=3`，`RetryCoreApply` 重置重试计数。

## 事务、提交后发布与状态机

- `ConfigService.Save` 已移除 defer 内吞错的 `tx.Commit()`：改为显式 `Commit` 并检查错误；提交失败（含测试注入）向调用者返回错误、回滚、不发布、不启动/重启、不置 `LastUpdate`。`LastUpdate` 保留 `int64` 与秒级语义，生产读写改为 `sync/atomic.LoadInt64/StoreInt64`（config.go、import_nodes.go、特批 client.go 三处；api 自有 touch 待联测）。
- `plan` 通过事务 `context` 注入（`WithContext`），不是 `tx.Set`：GORM `Set` 返回 clone=0 的新 DB，会破坏事务逐操作 statement 克隆（真实 Save 复现导致 `Table not set`/类型错误）；context 方案保持 clone=1，服务 Save 内可见，且不污染连接池 DB/下一事务（`TestCoreApplyPlanVisibleInRealSaveAndNotPollutingNextTx` 真实 Save 证明）。
- 同一事务内完成：各资源业务校验、`InboundService/OutboundService/EndpointService/ServicesService/TlsService.Save` 的业务变更、脱敏审计（`sanitizeAuditData` 递归掩码 password/secret/uuid/private_key/auth_str/userkey/pre_shared_key/psk）、期望版本、提交前 core 配置解码校验（`preValidateCoreApplyTx` + `Core.ValidateInboundConfig/EndpointConfig/ServiceConfig/ValidateOutbound/ValidateConfig`）、待应用记录写回。`GetConfig` 改为单一只读快照事务（PG repeatable-read read-only；SQLite 事务）组装 base config + 各类资源 + route + identities，不再多次读全局 DB 混配。
- 事务提交后 `PublishCoreApply(handle)` 按 committed snapshot 应用：normal 路径同步尝试应用；若 `lifecycleMu` 正被启动/重启/维护序列占用则 `TryLock` 返回，任务保持已持久化 `pending`，由下一次保存、`RetryCoreApply` 或 watchdog 的 `StartCore`（核心已运行时也会 drain pending）继续。没有 detached goroutine/sleep 可靠队列，没有无条件重启。
- 状态明确区分：`noop`（纯备注等无 core 影响，不替换 registry、不加载全量限速）、`pending`（未启动/维护模式/生命周期锁忙/等待重试）、`applied`、`failed`（已提交但应用失败，不把业务保存标为回滚；错误与尝试次数可查）、`superseded`（合并后旧任务）。
- 维护模式/未启动：保存只提交并留待办；`SetMaintenance(false)`/`StartCore`/`RestartCore` 从同一已提交快照加载 base config、inbounds/outbounds/endpoints/services/route、identities（`clients.enable=true` 的 name→id）、连接/IP/速率限制、IP 前缀/dry-run、PROXY policy；先 `SetClientIdentities` 再 `core.Start`，成功后把 ≤ 快照版本的待办标为 `applied`。启动失败不标记；重启（含模拟新 Core 进程）可对账。
- 失败与撤销优先：`applyInboundUsersLocked` 先尝试 in-place `UpdateInboundUsers`；协议不支持或失败时回退为去除监听并重建 inbound。若重建也失败，监听保持关闭、被撤销用户的踢下线先于移除执行，任务记为 `failed` 等重试；无关用户的已建立长连接不被误踢（`TestCoreApplyApplyFailureRevokesAndRetryRestores` 实测 bob 长连接存活、alice 断开、新连接被拒，清故障后 `RetryCoreApply` 恢复）。`inbound_users` 批量按 inbound ID 去重，同一批每入站至多调用一次（`TestCoreApplyConcurrentOrderingNoGapsAndPerInboundOnce` 实测每入站计数=1）；并发保存版本连续无缺口。
- 最小变化：纯备注 `noop`（仅比较受影响 client 指纹，不加载全量限速）；启停/关联按目标入站合并；限速只在限制/动态规则确实变化时重建完整集合（现有 `Core.setUser*` 接口不含单用户增量入口，动态 tick 的窄更新仍走 09 的 `SetUserRateChanges`，未改 tracker/dynamic_limit）；TLS 仅重建受影响 inbound/service；base config 修改或删除带路由/出站的 client 才整核重载。手工路由校验、默认出口保护、维护开关、watchdog、冷却、版本防倒退逻辑均保留。
- 旧导入/换出口返回兼容：`ImportService` 的 dry-run、幂等、已提交/重试状态与 `applyImportCore` seam 未改；导入后通过 `RestartCore` 的生产快照路径下发 identities 和有效配置（`TestCoreApplyImportWiresIdentities` 双库实测）。`OutboundService.ReplaceServers` 返回结构与 warning 语义未改；其提交后重启共用修复后的快照路径。`InboundService.UpdateInboundsUsers` 的直接生产调用（API 重置流量、cron 到期/耗尽）改为窄的版本化登记+提交后发布；在 `ConfigService.Save` 事务内只登记不触核。

## 供 03 / 06 调用的共享入口（已可编译可测）

```go
type CoreApplyRequest struct {
    InboundIDs        []uint   // 渲染用户列表变化的入站（客户新建/改名/凭据/启停/删除/关联）
    InboundUpsertIDs  []uint   // 入站自身新增/编辑
    InboundRemovals   []string // 旧 tag 移除（删除/改名/停用前的旧 tag）
    RestartInboundIDs []uint   // TLS 变化等需重建的入站
    OutboundUpsertIDs []uint
    OutboundRemovals  []string
    EndpointUpsertIDs []uint
    EndpointRemovals  []string
    ServiceUpsertIDs  []uint
    ServiceRemovals   []string
    RestartServiceIDs []uint
    SyncLimits        bool // 连接/IP/速率限制或 IP 前缀变化
    SyncProxyPolicies bool
    ReloadConfig      bool // base config 变更或需要整核重载的路由/出站删除
    IdentityChanged   bool // name->id 授权快照变化（客户名/启用状态/创建/删除）
    ExpectedVersion   *uint64
}

func RunCoreApplyTx(req CoreApplyRequest, fn func(tx *gorm.DB) error) (CoreApplyHandle, error)
func RegisterCoreApplyTx(tx *gorm.DB, req CoreApplyRequest) (CoreApplyHandle, error)
func PublishCoreApply(handle CoreApplyHandle) CoreApplyResult
func CoreApplyResultOf(version uint64) CoreApplyResult
func CoreApplyPending() (pending int, version, applied uint64, err error)
func RetryCoreApply() (CoreApplyResult, error)
```

- 03 客户资源/批量与 06 到期重置：在业务事务中调用 `RunCoreApplyTx(req, func(tx) error { ...业务写...; return nil })`（或自己在事务最后一步 `RegisterCoreApplyTx` 并自行提交）；**Commit 成功后才调用 `PublishCoreApply(handle)`**；失败/冲突不发布。结果用 `CoreApplyResultOf(handle.Version)` 查询，失败可用 `RetryCoreApply()`。批量操作按一次逻辑提交合并全部目标 inbound ID（可重复，内部去重），不要逐人登记。
- 待其他分支接线（尚未接通，不宣称端到端完成）：api 新客户资源/批量/到期路径接入上述调用；api 自有新 `touchClientResourceLastUpdate` 与 `LastUpdate` 原子读写联测；`ImportBatch` 状态与统一 coreApply 状态的映射由集成决定；03 单会话关闭仍用 09；06B 持久结算见下。

## 生产身份接线与协议隔离能力

- 启动/重启/导入/更新入站用户均来自同一已提交版本快照（见上）；`SetClientIdentities` 一定先于 `Start` 与 `UpdateInboundUsers`，失败不发布半套授权，撤销/重建失败保持监听关闭。旧会话/多路复用载体已在认证时把 `identity.Principal{ClientID,Name}` 嵌入协议认证表键，不按最新 name 反查结算；不修改用户外部凭据，不擅自禁用现有协议。
- 生产接线实测（双库 SQLite+PG）：VLESS TCP 与 smux 经真实 `ConfigService.Save/StartCore` 回环验证：认证→生效身份、凭据轮换同 ID（旧载体保留捕获身份、旧凭据新连接被拒）、改名（旧连接/载体切断，新连接新名同 ID）、删除+同名重建（新 ID、旧连接切断、旧凭据拒绝）、禁用/撤权（连接切断）、失败回退（bob 无关长连接存活）。未手工 `SetClientIdentities` 作为交付路径（仅 V3 原测试保留其 test seam）。
- 明确隔离边界：AnyTLS 及 sing-box 上游 SOCKS/HTTP/Mixed/Naive/ShadowTLS 等仅提供名字/无嵌入 Principal 的入口，认证结果保持 `Unmanaged`（ClientID=0），不冒充受管客户；跨入站同名非受管流量不会结算到受管 ID；同名重建旧会话不会认领新 ID（生产路径对删除/禁用/改名按 keep 集合切断旧连接，同名重建旧连接因旧凭据撤销而无法新建，旧会话若仍存在只保留旧 ID）。协议实现本身未修改。

## Tracker 需 sessions 接手的精确要求（本分支未改 tracker*）

`core/identity` 已提供不可变快照：`snap := registry.Acquire()`（`Snapshot.Lookup/ForEachName/Revision/Snapshot`，跨 `Replace` 有效，读不持锁）。现有 `core/tracker_session.go` 仍有跨版本混用风险，需 sessions 修改：

1. `fullUserTrafficLocked`（约 :1328-1350）：先 `registry.ForEachName(...)` 再在 unmanaged 循环里逐个 `registry.Lookup(name)`；两次调用之间可发生 `Replace`，旧快照名字可能被当作当前名后又按新快照判定为 unmanaged，导致同页混算/重复。要求在该函数开头只 `Acquire()` 一次，整个函数统一使用同一个 `Snapshot` 的 `ForEachName` 与 `Lookup`。
2. `userTrafficLocked`（约 :1306）与 `UserSpeedSnapshot`/`UserRuntimeSnapshot`（约 :1398/:1430）：当前对每个请求用户各自 Load registry/Lookup；同一页面/全量读取在并发 `Replace` 时可能不同用户看到不同授权版本。要求两个公开读取入口在循环前 `Acquire()` 一次并把同一 `*identity.Snapshot` 传遍所有查找（含 `MappedRenameHistory`/unmanaged 分支）。
3. `identityTrafficByIDLocked` 的 ID 桶读取仅依赖传入快照给出的 ID；若后续连接/IP/限速键要按稳定 ID，需另行设计（本轮仍按 name 索引，未越界修改）。

## 06B 停核前对接点（本分支不调用 ReadTrafficBatch/GetStats/Ack/不清计数）

- 本分支只做配置/授权应用，未改 tracker、未消费任何流量计数；`Core` 重建/停止会丢失未确认批次。
- 06B 接入时需在以下会停止/重建核心或移除入站的入口之前，先结清（按原 `(Instance, ID, payload)` 提交成功后 `AckTrafficBatch`）当前待确认批次或确认可恢复：`ConfigService.stopCoreLocked`（`StopCore`、`SetMaintenance(true)`、`RestartCore` stop 段）、`restartCoreWithConfig`、`core_apply.restartCoreFromPrepared`（base config/整核重载）、`Core.Stop` 本身，以及 clone/重建入站或重启进程前；批量到期/重置触发的 `UpdateInboundsUsers` 若导致 in-place 失败重建也应遵循同一停核前对账点。失败时保留 pending 任务与未确认批次，不静默丢弃。

## 验证与证据

- 证据目录（本分支临时输出，不提交）：`tmp/05-apply/`（日志）。
- 环境：Apple M5 Pro darwin/arm64 go1.27.3；测试使用专属临时 `SUI_DB_FOLDER`/`SUI_DB_ENV_FILE` 和临时 SQLite；PostgreSQL 17.10 私有 Unix socket（`-h ''` 禁 TCP）临时集群，`SUI_TEST_PG_DSN` 仅经 socket，每测试新建/清理临时库；未触碰现场库。
- `go test ./service ./core ./core/identity -count=1`（SQLite + 未设 PG DSN 时 PG skip）：通过。
- `SUI_TEST_PG_DSN=<私有 socket DSN> go test ./service -count=1`（全部 service 测试含 V2/V3、新 core apply 测试双库）：通过（日志 `tmp/05-apply/service_pg_full.log`；SQLite 日志 `tmp/05-apply/service_sqlite_full.log`）。
- 定向 `SUI_TEST_PG_DSN=... go test ./service -run 'TestCoreApply' -count=1 -v`：12 项（含导入）双库 PASS。
- 定向 `go test ./service -run 'TestCoreApply(CommitFailure|RemarkNoop|Maintenance|Concurrent|Expected|Settings|PlanVisible|RetryCap)' -count=1 -race`：PASS；`go test ./core/identity -count=1 -race`：PASS。
- 真实 VLESS TCP/smux 生产接线测试（非 `-race` 运行）：`TestCoreApplyVlessTCPProductionLifecycle`、`TestCoreApplyVlessSmuxProductionLifecycle`、`TestCoreApplyImportWiresIdentities` 双库 PASS。`-race` 下真实连接触发上游 `sing/sing-box CachedConn.Close/Read` 既有数据竞争（关闭会话与路由 copy 并发，路径为既有 `CloseByInboundUsers`，非本分支新增写路径），已单列；本分支逻辑/状态机测试的 `-race` 全通过。
- `go build ./...`、`go vet ./service ./core/...`、`git diff --check`：通过（最终复跑结果见交付）。
- 新测试覆盖：提交失败回滚/不发布/不置 LastUpdate/不发布身份/不启动、纯备注 noop 不替换 registry、维护模式待办+模拟新 Core 重启对账、VLESS TCP/smux 真实回环全生命周期、应用失败撤权+无关长连接+重试恢复、并发版本连续无缺口+每入站每批一次、ExpectedVersion 冲突回滚、按页/设置隔离与 ResetSettings 保留待办、真实 Save 中 plan 可见且不污染下一事务、重试上限与手工重试、导入后身份/有效配置。

## 未测项与遗留风险

- 仅在隔离小样/合成数据验证；未在 5 万/10 万真实用户/连接上测 P99、SQL、内存、锁等待；普通提交至确认目标 P99≤5 秒未实测，仅结构上同步应用（生命周期锁忙时转 pending 由 watchdog/下次操作 drain）。
- 未逐一真实握手 VMess/Trojan/Shadowsocks multi/Snell/Hysteria/Hysteria2/TUIC/AnyTLS；仅沿用 V3 协议替换与 VLESS TCP/smux 实跑。
- 跨进程并发写者未实测；同进程提交顺序由 `coreCommitMu` + 行锁保证，跨进程依赖 PG 行锁/SQLite 写锁及 ExpectedVersion 调用约定。
- 备份恢复若来自无 `coreApplyState` 的旧快照，版本/待办从空开始，启动全量快照对齐；待 02D 安全修复/备份集成验收确认旧备份兼容。
- 真实连接 `-race` 的上游 `CachedConn` 竞争需上游或 sessions/core 侧另行处理；本分支未改 tracker 关闭路径。
- 03/04/06 的 API、批量调用方、到期重置、06B 结算及前端尚未接线；`LastUpdate` 的 api 新 touch 与 service 原子读写待联测。

---

# 第二轮返修（05-apply-review 四项）

## 起点、提交与边界

- 起点：`8942f5545e274ffead3abbbbda1c8ee5950c77c6`（干净）。
- 代码提交：`ccb8380c72b5f43f25b3da4d098a9523ff2323c0` `fix(core-apply): serialize registration, harden partial revocation and unify import/replace`；本文件所在提交为文档提交。
- 仍只改 05 写区：`service/core_apply.go`、`service/core_apply_test.go`、新增 `service/core_apply_rework_test.go`、`service/config.go`、`service/import_nodes.go`、`service/outbounds.go`；未改 tracker、协议、identity 快照接口、client.go、API、cron、database/、前端、原集成用例、其他工作树或依赖缓存。
- 已知三项 VLESS `-race` 上游 `CachedConn.Close/Read` 红灯按规划保留原始用例和证据，不再重跑该已知红灯；本轮状态/并发测试定向 `-race` 通过（见验证）。

## 1. 注册并发有序、失败写回与审计/错误脱敏

- **首次无行并发注册**：`loadCoreApplyStateTx(tx, true)` 在 PostgreSQL 先执行 `pg_advisory_xact_lock(1414089025, 5)` 再 `SELECT ... FOR UPDATE`；advisory xact lock 持有到提交/回滚，因此无行可锁时两个已有事务也会串行，版本顺序严格等于提交顺序。SQLite 由 `_txlock=immediate` 写事务锁串行化。没有新增 schema/表，仍用 `settings.key=coreApplyState` 单行。
- `loadCoreApplyStateTx`/`saveCoreApplyStateTx` 用 `ORDER BY id ASC LIMIT 2` 检测并拒绝重复行；保存时按已确认的单行 id 更新（`RowsAffected != 1` 报错），创建前在锁内再确认 0 行，避免覆盖/重复插入。
- `RegisterCoreApplyTx` 现在对所有入口统一执行 `preValidateCoreApplyTx`（ConfigService.Save、直接 Register、RunCoreApplyTx 都经同一校验）；`RunCoreApplyTxWithRequest(func(tx) (CoreApplyRequest, error))` 可在事务内根据动态受影响的入站/资源 ID 计算请求后再登记，`RunCoreApplyTx` 作为静态请求包装，一次事务即可涵盖“业务写→动态查询受影响 ID→校验→版本/待办同事务→提交后发布”。
- 双库独立两连接测试 `TestCoreApplyRegisterConcurrentFirstRowAndOrdering`：首次无行两事务（不经过 `coreCommitMu`）一边登记后另一事务阻塞在注册，首提交后得到 v2，单行且两条待办齐全；首事务回滚时等待方得到 v1 且行数=1；已有行时 ExpectedVersion 冲突一方报错回滚不覆盖；`TestCoreApplyRunTxWithDynamicRequestAndSharedValidation` 验证动态请求与无效 outbound 校验回滚不登记。
- `recordCoreApplyFailure` 改为返回错误（不再静默丢弃 Begin/Load/Save/Commit 错误）：应用失败时记录安全摘要与尝试次数；写回自身失败时 `applyPendingCoreLocked` 返回 `"<summary>; failure state not persisted"`，日志/结果只含安全摘要，不再误报 applied，也不把业务提交标为回滚。新增进程内失败覆盖 `coreApplyMemFailures`（按 pending 版本剪枝，避免测试/切换库版本碰撞）：即使 DB 写回失败，`CoreApplyResultOf` 仍返回 `failed`、尝试次数和错误摘要，自动尝试受 `maxCoreApplyTries=3` 上限约束，不空转；`RetryCoreApply` 清内存计数与 DB 计数。失败写回只更新 `Version <= 失败批次快照` 的任务，较新待办不被覆盖（`TestCoreApplyFailureWritebackObservableNotOverwritingLater` 两阶段验证，含写回失败哨兵不泄漏、自动尝试不超 3 次、手工重试恢复）。
- **审计最小字段摘要**：`sanitizeAuditData` 从黑名单递归改为白名单字段摘要：只保留 id/ids/name/names/tag/tags/type/enable/group/desc/remark/count/startId/endId/idWidth/prefix/protocol/address/port/server/serverPort/volume/expiry/maxConns/ipLimit/upMbps/downMbps/inbounds 等安全字段；`config`/`links`/`uuid`/`password`/`token`/嵌套未知对象全部丢弃；字符串含 `://`/`data:` 等 URI 形态掩码为 `***`；非 JSON 载荷只存 `{redacted:true,bytes:N}`。真实 `ConfigService.Save`/`OutboundService.ReplaceServers` 审计行实测不含凭据/订阅 URI/原始配置（`TestCoreApplyAuditAndErrorSanitized`、`TestCoreApplyReplaceServersUnifiedTransaction`）。
- **错误脱敏**：`coreApplyErrorSummary` 仅按错误类别输出有限摘要（inbound/outbound/endpoint/service/config/limit/state/core apply failed），不持久化/不返回原始 `cause.Error()` 中的凭据、订阅 URI 或原始配置。校验错误改为通用拒绝消息（Import 保留旧 `route.final` 等非敏感业务校验文本）。负断言使用合成哨兵覆盖：审计、pending/outcomes `LastError`、`CoreApplyResultOf.Error`、Import 失败 `Core.Error`/batch.Error、ReplaceServers warning；均不含哨兵（`TestCoreApplyAuditAndErrorSanitized`、`TestCoreApplyImportUnifiedRecoveryAndRetry`、`TestCoreApplyReplaceServersUnifiedTransaction`）。

## 2. 真实故障路径：部分失败不阻断其他入口撤权

- `applyPreparedLocked` 重排为：先替换身份快照（若 `IdentityChanged`）→ 结构入站移除/重建 → **所有** `UsersOnly` 入站逐个更新（出错记录后继续下一个）→ 稳定 ID 会话关闭 → 出站/端点/服务逐项独立（出错继续）→ 限速/proxy 策略；所有独立错误用 `errors.Join` 聚合返回，任一错误都使任务保持 `failed`、绝不标 `applied`。不相关资源/入站继续完成，不会因前面失败留下未撤权入口。
- 失败回退保持监听关闭：`applyInboundUsersLocked` in-place 失败或协议不支持时，先踢撤销用户协议会话、移除入站（停监听）、按 `KeepNames` 只切被撤销用户的已建立连接（不误踢同入站无关用户），重建失败保持监听关闭并返回错误；故障清除后 `RetryCoreApply` 重建恢复。
- **旧 ID 同名重建合并轮**：根据替换前 registry 与提交后 identities 计算 `revokedIDs`（旧 ID 不在新 ID 集合）与 `reusedNames`（旧名字仍存在但 ID 已变）。即使仅靠 `KeepNames` 会保留同名旧连接，也会在用户更新后按捕获的稳定 `ClientID` 遍历 `SessionTracker.Sessions()` 并用现有 `CloseSession(user,id)` 精确切断旧 ID 路由会话；对复用名字的协议级载体调用 `KickUserSessions(name)` 兜底切断（会同时切断该同名旧/新载体，属保守撤权；协议层按稳定 ID 的精确断连接口由 sessions 独立实现，本分支未改 tracker/协议，列为待集成项，后续可替换该兜底而不改本事务语义）。
- 双库实测（本地回环 VLESS）：
  - `TestCoreApplyTwoInboundsRevocationFailureStillBlocksSecond`：同一被撤权客户绑定两个本地入站；第一个入站 in-place 与重建都失败时，第二个入站仍撤权；旧连接全部切断、旧凭据在两入口均被拒、无关 bob 两条长连接存活；清故障重试后第一个监听恢复、被撤销凭据仍拒。
  - `TestCoreApplyEarlierIndependentTaskFailureDoesNotBlockRevocation`：先提交的出站任务（版本更早）与后提交的客户撤权均不发布，清故障后同一轮应用；出站任务失败仍完成两入口撤权，`RetryCoreApply` 报错不误报成功，再清除后恢复。
  - `TestCoreApplySameNameRecreateMergedRoundCutsOldSession` 与 `TestCoreApplySameNameRecreateMergedCutsOldSmuxCarrier`：删除旧 ID + 同名新 ID 合并在同一轮，成功轮与失败轮都切断旧连接/旧 smux 载体、旧凭据新连接被拒、新凭据按新 ID 认证、无关 bob 长连接保留；失败轮保持 `failed` 不标 applied，重试后生效。原 VLESS TCP/smux 生产生命周期用例保持通过。

## 3. 导入与 ReplaceServers 纳入统一版本/待办

- `ImportService.Import`：在写 clients/outbounds/base config/订阅/batch/审计的同一事务内调用 `RegisterCoreApplyTx(CoreApplyRequest{ReloadConfig:true, IdentityChanged:true, SyncLimits:true})`，`ImportCoreStatus` 新增 `ApplyVersion` 并在提交前写入 batch.Result；提交后才发布。生产路径（`applyImportCore==nil`）按核心状态返回：核心未初始化/维护模式保留旧 `skipped` 语义且待办留待启动/看门狗应用；核心忙为 `pending`；`PublishCoreApply` 结果 `applied/noop` 才是 `applied`（batch applied）；`failed` 返回旧 `CORE_APPLY_FAILED` 与 batch `apply_failed`；未知结果不报 applied。旧 `applyImportCore` 测试 seam 与 `Reapply` 旧状态/错误语义保留；版本化批次的 `Reapply` 直接查询/发布已有版本，不重新登记、不重放业务写入，若统一任务已 applied 只补 batch 记账；失败时走统一 `RetryCoreApply` 重试且客户数不重复。提交失败（测试注入）回滚 clients/batch/审计/状态，不发布。
- `OutboundService.ReplaceServers`：改用 `RunCoreApplyTxWithRequest` 在单事务内完成校验/原地更新 options、写脱敏审计（Key=`outbounds`, Action=`replace`, Obj 仅 count/tags）、登记 `OutboundUpsertIDs` 后提交；提交后仅发布目标出站增量应用（不再直接 `RestartCore` 全量重启）。返回结构保持 `Saved/Applied/Warning/Outbounds`：核心不可用/维护/未运行/发布跳过时 `Applied=false` 且有 warning；应用失败 warning 含脱敏原因；成功应用才 `Applied=true`。手工/受管出口校验与优先级逻辑未改（V2/V3 原测通过）。
- `TestCoreApplyReplaceServersUnifiedTransaction` 双库覆盖：提交后跳过发布（状态 pending、审计已提交、数据库已更新、核心未应用）→ 看门狗同一路径 `StartCore`（`cronjob/checkCoreJob.go` 每 5s 调用的就是它）在核心运行时收敛 pending 且每个出站仅应用一次；再次 `StartCore`/`PublishCoreApply` 不重复应用；应用失败返回 warning 非 Applied=true、状态 failed 可查且不泄漏凭据/哨兵；`RetryCoreApply` 手工重试成功一次；提交失败回滚数据/审计/状态。`TestCoreApplyImportUnifiedRecoveryAndRetry` 双库覆盖：提交后跳过发布→看门狗 `StartCore` 收敛（reload 仅一次、身份/有效配置生效）、`Reapply` 不重复执行/不重复建客户；应用失败保持已提交数据并返回 `CORE_APPLY_FAILED`（状态 failed、无哨兵）、手工 `Reapply` 重试成功且再次重放不再执行；提交失败无残留；旧 `applyImportCore` seam 的原导入/重放测试全通过。
- 中断恢复：统一待办/版本与业务同事务持久化，提交后未发布由重启/看门狗 `StartCore` 快照对齐并在总版本下清除待办；`ImportBatch` 的旧 committed/apply_failed/applied 重放兼容未削弱。

## 4. 范围开销与 SQL 证据

- `loadPreparedCoreApply` 仅在 `IdentityChanged`（规范化为：任一 inbound IDs/upsert/restart 或 ReloadConfig）时加载全量 `clients.enable=true` 身份映射；单出站/端点/服务变更与纯限额变更不再加载身份全表。ReloadConfig 只构建完整配置+身份+限制/策略，不再重复渲染各资源；`preValidateCoreApplyTx` 在 ReloadConfig 时只校验完整配置，不再二次逐资源渲染/查询。
- 新增分块加载 `loadInboundsByIDsTx/loadOutboundsByIDsTx/loadEndpointsByIDsTx/loadServicesByIDsTx` 与 `loadClientFingerprints` 统一按 `coreApplyQueryChunk=400` 分块，避免 SQLite/PG 参数上限与无界 IN；`chunkUintIDs` 单测验证 805 IDs → 400/400/5。每入站仍为 2 条有界查询（渲染用户配置、enabled keep 名单），无全表身份扫描；提交前校验与提交后应用各一次（不同快照，必要）。
- `TestCoreApplySQLScopeEvidenceAndChunking` 双库记录三类 SQL（详细语句在日志 `tmp/05-apply/rework_sql_scope.log`）：
  - 只改一条出站（SQLite 20 条）：无 `SELECT id, name FROM clients WHERE enable = true`，只有单行 outbound 查询/校验、审计、状态及 apply 出站行；
  - 仅用户限额（SQLite 29 条）：无身份全表查询；只有 `SELECT name,max_conns`/速率列投影/`SELECT name,ip_limit` 及配置读取；
  - 认证变化（SQLite 35 条）：出现 `SELECT id, name FROM clients WHERE enable = true`、受影响 inbound 渲染与 keep 名单查询；后续 `1` 条入站配置/更新。PG 同用例通过（语句计数与占位符形式不同，结构一致）。
- **09 接口依赖交接（未宣称完成）**：当前 `Core.SetUserLimits`/`SetUserRates`/`SetUserIPLimits` 仅提供完整 map 替换；仅限额保存仍需加载全量限额投影并按现有能力整体替换。动态 tick 已使用 09 的 `SetUserRateChanges`；若要对连接/IP/固定速率做单用户定向更新，需要 09 提供窄入口，建议签名：`Core.SetUserLimitChanges(changes map[string]int)`、`Core.SetUserIPLimitChanges(changes map[string]int)`（固定速率已有 `SetUserRateChanges`，但需确认与动态规则合并语义）；service 侧已只在指纹变化时触发 `SyncLimits`，未越界修改 tracker。

## 第二轮验证与证据

- 环境与隔离：本树临时 `SUI_DB_FOLDER`/`SUI_DB_ENV_FILE`/临时 SQLite；PostgreSQL 17.10 私有 Unix socket 临时集群 `-h '' -c listen_addresses=''` 禁 TCP，每测试建/删临时库；未触碰现场库、2095、真实凭据。
- 日志（本分支 `tmp/05-apply/`，不提交）：
  - `rework_sqlite_full.log`、`rework_pg_full.log`（全 `./service` 双库回归）
  - `rework_core_apply_pg.log`（全部 `TestCoreApply*` 双库 PASS）
  - `rework_race.log`（定向状态/并发 `-race` PASS）
  - `rework_sql_scope.log`（三类 SQL 证据）
- 命令与结果：
  - `go test ./service ./core ./core/identity -count=1`（SQLite）：PASS。
  - `SUI_TEST_PG_DSN=<私有 socket> go test ./service -count=1`（含 V2/V3 原回归与全部新用例）：PASS。
  - `go test ./service -run 'TestCoreApply(RegisterConcurrent|ReplaceServersUnified|ImportUnified|AuditAndError|FailureWriteback|SQLScope|ConcurrentOrdering|Maintenance|Settings|PlanVisible|RetryCap)' -count=1 -race`：PASS。
  - `go build ./...`、`go vet ./service ./core/...`、`git diff --check`：通过（日志见 `tmp/05-apply/rework_*.log`）。
- 本轮新增测试覆盖：先无行并发注册/回滚/单行/ExpectedVersion；两入站首失败仍撤权、早任务失败不阻断撤权、失败不标 applied、无关长连接；同名重建合并成功/失败与 smux 载体切断；Import/Replace 提交后未发布、看门狗 `StartCore` 收敛、应用失败与手工重试、重复重放不二次执行、提交失败回滚、旧 seam 兼容；审计/错误哨兵负断言与真实 Save 审计；写回失败可观察、有界重试、不覆盖较新任务；SQL 范围与分块证据；动态请求 helper 与共享校验。

## 第二轮未测项与待集成

- 协议级按稳定 ID 断连接口：当前路由连接已按捕获 `ClientID` 精确关闭；协议载体在复用同名时仍用 `KickUserSessions(name)` 兜底（安全但可能同时踢同源同名新连接），待 sessions 提供按 `ClientID` 的协议会话关闭接口后替换兜底（本分支不改 tracker/协议，未宣称已接通）。
- 09 定向连接/IP/固定速率更新接口未提供，仍按完整 map 替换限额；见上文建议签名。
- 03/04/06 的 API/批量/到期调用方与 06B 停核前批次结清仍未接线；导入/Replace 的 API 审计 actor 目前为空（API 分支负责传入登录主体或后续窄方法），不影响文件/方法兼容。
- 真实连接 `-race` 上游 `CachedConn.Close/Read` 竞争仍存在（原规划已复现并派 sessions 修复）；本轮未重复运行已知红灯，真实连接用例均在双库非 `-race` 下通过。
- 规模 P99/10 万真实连接、旧备份无状态行迁移、跨进程并发应用（除注册行锁）仍未测。

---

# 第三轮返修（合并 sessions 稳定 ID 载体入口后的 05 接线）

## 起点、授权合并与提交

- 起点：`3e2a80ba337c14ae3182e557c2c77cc28b7f8838`（干净）。
- 按授权仅合并 `b35365c20385e3923bf56d93bf1a2b72f6a9fde7`：`git merge --no-ff --no-edit` 无冲突，合并提交 `f98596cd718e6133b3900bd0e77a75c796b7d753`，双亲为 `3e2a80ba337c14ae3182e557c2c77cc28b7f8838`（本线）与 `b35365c20385e3923bf56d93bf1a2b72f6a9fde7`（sessions）。已核对共同祖先 `8942f5545e274ffead3abbbbda1c8ee5950c77c6`；sessions `d4b83f35045d6561bf0bfa3a00b8d1ee5295cd7e` 双亲为 `6998f0acaa006e916389bc0e4c1197e62f710aac` 与 `8942f5545e274ffead3abbbbda1c8ee5950c77c6`，后继 `b95fd83→ffb1abd→2275e7e→9ed9fa1→b3ccef2→b35365c`；`8942f55..b35365c` 与本线 `8942f55..3e2a80b` 差异文件交集为空。未合其他 SHA。
- 本线代码提交：`e5a4c5aa60c7df67846ffea4039043c2a8682931` `fix(core-apply): wire stable-id revocation and harden merged failure recovery`；本文件所在提交为文档提交。仅改 `service/core_apply.go` 与本线新增测试 `service/core_apply_round3_test.go`、`service/core_apply_round3_boundary_test.go`、`docs/100k-apply.md`；未改 tracker、协议、session_index、identity、API、数据库、原集成或他人测试。
- 合并基线先跑（改动前）双库 `-race`（SQLite + 私有 PG17 Unix socket 禁 TCP）：`TestCoreApplyVlessTCPProductionLifecycle`、`TestCoreApplyVlessSmuxProductionLifecycle`、`TestCoreApplyApplyFailureRevokesAndRetryRestores` 原真实三例 + `TestCoreApplyTwoInboundsRevocationFailureStillBlocksSecond`、`TestCoreApplyEarlierIndependentTaskFailureDoesNotBlockRevocation` 新两入口 + `TestCoreApplySameNameRecreateMergedCutsOldSmuxCarrier`、`TestCoreApplySameNameRecreateMergedRoundCutsOldSession` 共 14 子项 PASS、0 DATA RACE，原始结果 `tmp/05-apply/round3_baseline_race.log`。

## 1. 稳定 ID 批量撤权接线（替换全量扫描与按名兜底）

- `closeRevokedClientSessions` 已移除 `tracker.Sessions()` 全量遍历与 `KickUserSessions(name)`；改为一次批量调用合并后的 `(&SessionIndexService{}).RevokeClientSessions(ids)`（永久撤权语义、按唯一稳定 `ClientID` 索引关闭路由连接并在单次 inbound 遍历中关闭 ID-indexed 协议载体；忽略 0/重复，不按最新名字反查）。hook `revoke_client_sessions` 仅作为可暂停/故障同步点，撤权调用始终执行。
- 仅在确有认证更新/删除/停用等身份范围变化时执行：`revokedIDs` 来自提交前旧 identity 快照与提交后快照的差集（旧 ID 不再存在）以及调用方显式 `CoreApplyRequest.RevokeClientIDs`（新增窄字段，供 03/06 显式登记凭据撤销类变更；当前 ConfigService 身份删除/停用/同名重建由快照差集产生）。手工主动踢下线仍走 `SessionIndexService.CloseClientSessions`（临时 kick 语义），apply 不调用；纯备注/限额/出站保存不触发撤权（`TestCoreApplyRevocationNotCalledForNonRevocationChanges` 断言撤权调用 0 次）。
- 同名新 ID / 非受管保护与可控交错：`TestCoreApplySameNameInterleavedNewCarrierSurvivesRevoke` 在 apply 完成 auth 表更新后、旧 ID 关闭前的 `revoke_client_sessions` 同步点暂停，先建立同名新 ID 的 smux 载体与多条流，再释放撤权：旧连接切断、旧凭据无法新开流/新载体，新 ID 复用载体继续开流、无关 bob 长连接持续；重复 `RetryCoreApply`/发布不再触发撤权/误关（revoke hook 计数=1）；用 `ClientRuntimeSnapshot` 精确核对旧 ID 撤权后无新增字节、新 ID 只含自身字节、计费不串 ID。原同名 TCP/smux 用例继续通过。
- 已知边界保持明确不伪报：AnyTLS 与外部仅名协议无稳定 ID 载体入口，不再用全局同名踢兜底；QUIC 无法定位载体按 sessions 的永久 block 语义；`TestCoreApplyCredentialRotationOldMuxBoundary` 实测并记录凭据轮换边界——同一稳定 ID/同名/不同凭据时，旧凭据不能新建载体，但**撤权前已认证的旧 mux 载体仍可按捕获 Principal 继续开流**。`usersession.ClientCloser` 只按捕获 `ClientID` 索引，没有凭据代际/指纹；要精确只关旧凭据载体而不误断同 ID 新凭据已建载体，最小依赖是 sessions 在认证时把凭据代际/指纹纳入 Principal/注册表并提供按 `(ClientID, generation)` 关闭入口；已按任务 ask 协调者裁决（不假称已解决，不按名字兜底）。

## 2. 合并待办与准备失败的真实故障路径

- 先红后绿（双库 SQLite + PG17）：
  - `TestCoreApplyMergedReloadConfigFailureStillRevokes`（修前失败日志 `tmp/05-apply/round3_req2_before.log`）：同一待办合并 `ReloadConfig` 与客户撤权，故意使 reload 失败；修前直接 return 导致旧凭据仍可用/旧连接不断。修后 `applyPreparedLocked` 先计算 `revokedIDs`；reload 失败且旧 core 仍在运行时，执行入站撤权/用户更新阶段（含 `RevokeClientSessions`），旧连接/凭据被撤而 bob 无关连接保留，任务保持 failed 不标 applied；清故障重试成功后整核重载生效（bob 重新建连，alice 仍拒）。
  - `TestCoreApplyMergedRestartInboundFailureStillRevokes` 与 `TestCoreApplyMergedRestartInboundTaskFailureStillRevokes`：同一入站同时有待更新的 `InboundIDs` 与 upsert/restart 结构任务，故意使结构任务失败；修前 `UsersOnly` 被跳过、旧凭据仍可认证。修后 `preparedInbound.NeedsUsers` 独立于 Upsert/Restart，结构失败未完成时仍对该入站执行 `applyInboundUsersLocked`（in-place 或回退重建/停监听撤权），其他入站继续；bob 长连接保留，失败不标 applied，清理故障重试成功。
  - `TestCoreApplyPrepareFailureBoundedByWatchdog`（修前失败日志 `tmp/05-apply/round3_req2_prepare_before.log`）：损坏入站 options 使 `loadPreparedCoreApply` 每次失败；修前 5 次 watchdog 调用均返回错误且 attempts 永远 0，无重试上限。修后 `loadPreparedCoreApply` 在已加载 state 后失败返回 `prepared+err`，由 apply 层按 state.Version 记录脱敏失败摘要/attempts；state 本身不可读时用内存 prepare 失败计数同样封顶 `maxCoreApplyTries=3`，达到上限后自动调用静默跳过（不再每 5s 空转查询），新版本登记/Run 事务或 `RetryCoreApply` 重置计数。修复数据后手动重试恢复 applied。
  - `TestCoreApplyPrepareFailureMaintenanceAndNewVersion`：旧失败任务 attempts=1 后开启维护模式并提交新版本，新任务 attempts=0/LastError 为空不被旧故障覆盖；修复数据后新 Core 启动完整快照对账清除全部 pending 并 applied，维护模式与后续版本不被旧故障阻塞。
- 原诊断脱敏/统一登记不退化：`loadPreparedCoreApply` 失败只写 `coreApplyErrorSummary` 安全类别；`recordCoreApplyFailure` 仍仅更新 `Version <= 失败快照版本` 的任务且保留写回失败可观察/内存封顶逻辑；`RegisterCoreApplyTx` 单行/advisory lock/统一提交前校验未改。

## 第三轮验证与证据

- 环境：本树临时 SQLite、`SUI_DB_ENV_FILE`、`SUI_DB_FOLDER`；私有 PG17 Unix socket 临时集群 `-h '' -c listen_addresses=''` 禁 TCP；应用仅本地回环 VLESS TCP/smux；未触碰现场库、2095、真实凭据、其他工作树、main 或发布。
- 日志（`tmp/05-apply/`，不提交）：`round3_baseline_race.log`（改动前基线双库 `-race`）、`round3_req2_before.log`/`round3_req2_prepare_before.log`（修前红灯）、`round3_sqlite_full.log`、`round3_pg_full.log`、`round3_race_dual.log`（修后全量/定向）、`round3_cred_rotation_boundary.log`、`round3_build.log`、`round3_vet.log`、`round3_gofmt.txt`、`round3_diff_check.txt`。
- 命令与结果：
  - `go test ./service ./core ./core/identity ./core/usersession -count=1`（SQLite）：PASS。
  - `SUI_TEST_PG_DSN=<私有 socket> go test ./service -count=1`（全部 service 含合并后的 sessions 测试、V2/V3、本线新旧用例）：PASS。
  - `SUI_TEST_PG_DSN=<私有 socket> go test ./service -run '<原真实三例+新两入口+同名smux+交错/故障/准备失败等>' -count=1 -race -timeout 240s -v`：双库全部 PASS、0 DATA RACE（`round3_race_dual.log`）。
  - `go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check`：通过。
- 新增测试覆盖：稳定 ID 批量撤权替换全量/按名；可控交错同名新 ID 载体存活、重复撤权不重发、计费精确归 ID；非撤权变更不调用撤权、手工踢不触发永久撤权；凭据轮换旧 mux 边界显式探针；合并 ReloadConfig/upsert/restart 失败仍撤权；prepare 失败状态级/内存级重试上限与维护/新版本/手动重试恢复。

## 第三轮未决问题（协调者裁决：选 B，阻塞保留）

- 凭据轮换（同 ID/同名/不同凭据）旧 mux 载体继续开流：协调者选择 **B**——不采用对该 ID 调 `RevokeClientSessions` 的 ID 范围全踢（会误伤同 ID 新凭据已建载体或仍授权入口）；按同一客户、对应入站、认证代际精确撤旧。
- **明确列为未解决阻塞，不计轮换生效**：保留本轮边界探针 `TestCoreApplyCredentialRotationOldMuxBoundary`、原始边界日志与原 `VlessSmuxProductionLifecycle` 既有断言；旧凭据无法新建载体，但撤权前已认证的旧 mux 载体仍能开新流属于未解决缺陷。待 sessions 先补认证代际/指纹及迟到登记判据后，再由协调者单独授权本线接线并修改旧契约为「拒绝旧载体、保留同时存活的新载体」。
- 06B 停核/批次结清、09 定向连接/IP/限速更新、QUIC 清理与 API 最终接线仍按总单另派。

---

# 第四轮：VLESS 原地认证表切换后的按代际精准撤旧（05 生产接线）

## 起点、授权合并与提交

- 起点：`9cf9e6d580b52462545b6f80da02f6b7a195fd07`（干净）。
- 按授权仅合并 `e9e4b81fdaf22c6488c05781d57ec0bf0c95ab40`：`git merge --no-ff --no-edit` 无冲突，合并提交 `4852abd3175c887a946a329c0ec67be71fa9a85e`，双亲为 `9cf9e6d580b52462545b6f80da02f6b7a195fd07`（本线）与 `e9e4b81fdaf22c6488c05781d57ec0bf0c95ab40`（sessions）。核对 `git merge-base --all HEAD e9e4b81` 唯一为 `b35365c20385e3923bf56d93bf1a2b72f6a9fde7`；对方链 `e441944→af5f5cb→767ac54→596cc60→a013176→f868d07→af31823→e9e4b81` 相对共同祖先仅 17 文件，与本线 `b35365c..9cf9e6d` 差异文件交集为空。未合其他 SHA。
- 已独立验证 e9e4b81 核心 20 项 race；本线保持失败恢复/原身份契约，不改 core、API、旧集成、其他模块；写区仅 `service/core_apply.go`、本线测试与 `docs/100k-apply.md`。
- 提交链（本线）：
  - `1ffb66de32b70c0b6a1eedef4133ff18d4ae5d7c` `test(core-apply): update credential-rotation assertions to generation-revoke contract`（仅按特批改两条旧契约断言，先证明不接线时失败；保留所有其他断言）
  - `967e1c21de7d7d30b74737cdebf2eb1eccce7ed5` `feat(core-apply): revoke invalid VLESS auth generations after in-place user switch`（生产接线与本轮新增测试）
  - 本文件所在文档提交。
- 原始证据保留：合并后未接线基线 `tmp/05-apply/round4_baseline_unwired.log`（原探针/真实生命周期双库 `-race` PASS、旧 mux 仍开新流）；改断言但未接线的红灯 `tmp/05-apply/round4_new_assert_unwired_red.log`（双库两例 FAIL：旧连接仍返回回显）；接线后绿日志见下。

## 1. 05 生产接线与最小调用顺序

- VLESS 原地用户表更新成功分支（`service/core_apply.go` `applyInboundUsersLocked`）在 `UpdateInboundUsers` 返回 `handled=true, err=nil` 后显式按顺序执行：
  ```go
  handled, err := corePtr.UpdateInboundUsers(item.Config)
  if err == nil && handled {
      // optional sync test hook (production nil)
      result, revokeErr := corePtr.RevokeInvalidInboundAuth(item.Tag)
      if revokeErr != nil { return fmt.Errorf("inbound %s auth generation revoke failed: %w", item.Tag, revokeErr) }
      closeStaleInboundUsers(item.Tag, item.KeepNames) // 保留真正改名/删除的既有按名 keep 语义
  }
  ```
  - `UpdateInboundUsers` 失败不调用 `RevokeInvalidInboundAuth`，仍沿用原有 in-place 失败→重建/停监听回退，不伪装按代际成功，也不以全局重启兜底。
  - `RevokeInvalidInboundAuth` 失败会返回安全摘要 `inbound auth revoke failed`，任务保持 `failed` 不标 `applied` 且保留待撤（VLESS `pendingStale` 在后续重发/覆盖中累积不丢），自动重试受 `maxCoreApplyTries=3` 上限、手动 `RetryCoreApply` 重置并成功撤旧；错误/审计继续仅输出脱敏摘要。
  - `Supported:false`（未接代际的协议、未命中入站）不视为按代际成功，也不回退为按名或 ClientID 全踢；仅保留既有按名 keep 行为与文档边界。
  - 真正整户删除/停用/同名重建仍由 identity 快照差集走 `SessionIndexService.RevokeClientSessions` 稳定 ID 永久撤权；同 ID 同名校验凭据轮换不再走 ClientID 全踢，仅按 VLESS 入站认证代际精准撤旧（`revoke_client_sessions` 调用 0 次）。手工踢下线仍走 `CloseClientSessions`（active-kick）未改。
- 多个入口同轮应用：每个入站独立更新并独立撤旧；一个入口的 `RevokeInvalidInboundAuth` 失败不会阻止其他入口撤旧；下一轮重试对已成功入口幂等（返回 0）并继续撤未完成入口。

## 2. 本轮验收用例（全部双库 SQLite + 私有 PG17 socket 禁 TCP、真实本机回环 VLESS TCP/smux、无 sleep）

- `TestCoreApplyAuthGenerationControlledInterleaveSameID`：`ConfigService.Save` 中在同 ID/同名凭据轮换的 `revoke_invalid_auth` 同步点暂停（认证表已切到新凭据，旧代际尚未退役）：验证旧连接/旧 mux 仍能发流同时新凭据已建立 smux 载体与多条流；释放撤旧后旧连接/旧 mux 新流全断、旧凭据无法新建、新凭据既有载体继续开流，无关 bob 长连接保留；重复 `RetryCoreApply`/发布不重复撤权；按稳定 ID 双向字节守恒精确。
- `TestCoreApplyAuthGenerationScopedUnchangedOtherInbound`：同一稳定 ID 绑定两个 VLESS smux 入口，仅入口 A 切换新凭据；`RevokeInvalidInboundAuth` 仅对 A 调用（结果钩子只记录 A），A 旧载体/连接断且旧凭据不可新建、A 新凭据工作；另一入口 B 同 ID 旧凭据未变，既有载体、新流与新载体全程保留，无关 bob 不掉，原双向流量精确守恒；整户撤权调用 0 次。
- `TestCoreApplyAuthGenerationSequenceResendAndAReturn`：A→B→A 连续轮换；A→B 撤旧 `Carriers>=1`；无变化重发（`RunCoreApplyTx` 重新下发同表）撤旧返回 `Supported=true, Carriers=0, Sessions=0`，当前载体不被滚动/断开；B→A 撤 B 旧代 `Carriers>=1`，首个已撤 A 代连接保持死亡不复活，新 A 凭据建立新载体并计同一稳定 ID；无关 bob 全程存活。
- `TestCoreApplyAuthGenerationRevokeFailureRetryPreservesNewCarrier`：注入 `revoke_invalid_auth` 失败：认证表已切换、旧代未退役时状态 failed/错误可观测（含 `auth` 摘要），失败未调用结果钩子；期间建立的新凭据载体存活、旧凭据无法新建；自动重试封顶 3 次（失败 hook 计数=3，之后 `applyPendingCore` 返回 nil 不空转）；清故障手动重试重发同表仍撤销保留的旧代：旧载体/旧连接断、新凭据既有载体存活并可开新流，重复重试不再撤；双向字节守恒。
- `TestCoreApplyAuthGenerationOverwriteKeepsPendingStale`：连续两轮失败覆盖（A→B 失败，B→C 新版本提交覆盖待办）期间旧 A/B 载体均存活且新 C 已可用；重试最新快照 C 时，重发同表仍把 A、B 两个历史待撤代次一并退役/关闭（结果 `Carriers>=2`），旧 A/B 连接/新流全断，C 载体存活，守恒；验证覆盖不会遗忘某入口的待撤。
- `TestCoreApplyAuthGenerationOtherInboundFailureDoesNotBlockRevoke`：同一客户绑定 A/B 两 smux 入口，注入入口 A 的 `revoke_invalid_auth` 失败；同轮 A 失败仍完成入口 B 的旧代撤旧（B 旧连接/载体断、B 新凭据正常，结果钩子 A=0/B=1），任务 failed；重试后 A 旧代补撤（A=1/B=2，B 幂等返回 0），A/B 新凭据载体、bob 长连接全程保留，双向守恒。
- `TestCoreApplyAuthGenerationUpdateFailureFallbackAndRetry`：注入 `inbound_users` 与回退重建均失败：任务 failed 不标 applied、不调用撤旧结果钩子、监听关闭，无关 bob 连接保留；清故障重试通过结构回退重建生效、新凭据可认证、旧凭据不能新建；**结构回退边界**：旧入站对象上已认证的旧载体在重试后仍可存活（日志 `oldCarrierStillAlive=true`），这是未接代际的结构重建路径，不伪装按代际撤旧。
- `TestCoreApplyAuthGenerationUnsupportedProtocolNotFaked`：VMess 入站原地更新成功但 `RevokeInvalidInboundAuth` 返回 `Supported=false, Carriers=0, Sessions=0`；任务仍按旧契约 applied、不调用整户 `RevokeClientSessions`、不以按名/ID 兜底；未命中 tag 返回 `Supported=false` 零值。
- `TestCoreApplyAuthGenerationStructuralRebuildDoesNotFakePerGeneration`：入站结构编辑（Remove/Add upsert）与 base config 全量重载/重启均不调用按代际撤旧结果（计数 0），不冒充代际成功。
- 原 05 真实三例、稳定 ID 同名交错（`TestCoreApplySameNameInterleavedNewCarrierSurvivesRevoke` 改用新的 `revoke_invalid_auth` 同步点，保留同名新 ID 载体交错与计费断言）及既有应用/恢复/维护/限速/导入测试全部通过；特批修改的两条断言已转为新安全语义，其余新旧凭据/改名/停用删除/计费断言未移除。

## 第三/四轮验证命令与证据

- 环境：本树临时 SQLite、`SUI_DB_ENV_FILE`、`SUI_DB_FOLDER`；私有 PG17 Unix socket 临时集群 `-h '' -c listen_addresses=''` 禁 TCP；真实协议仅本机回环 VLESS TCP/smux；无 sleep，全部用通道/钩子控制顺序。未触碰 2095、现场库、真实凭据、其他工作树、main 或发布。
- 日志（`tmp/05-apply/`，不提交）：
  - `round4_baseline_unwired.log`（未接线基线双库 `-race`，旧行为）
  - `round4_new_assert_unwired_red.log`（改断言未接线双库 FAIL，红）
  - `round4_sqlite_full.log`、`round4_pg_full.log`（含合并后 sessions 测试、本线新旧全部测试）
  - `round4_race_dual.log`（双库定向 `-race`：原真实三例 + 新两入口 + 同名交错 + 本轮 11 项，全 PASS/0 DATA RACE）
  - `round4_core_full.log`、`round4_core_unit_race.log`（core/identity/usersession/vless 全包与定向 race）
  - `round4_build.log`、`round4_vet.log`、`round4_gofmt.txt`、`round4_diff_check.txt`
- 结果：`go test ./service ./core ./core/identity ./core/usersession -count=1`（SQLite）PASS；`SUI_TEST_PG_DSN=<私有 socket> go test ./service -count=1` PASS；双库定向 `-race` PASS；`go test ./core/... -count=1` 及 `./core/identity ./core/usersession ./core/protocol/vless -count=1 -race` PASS；`go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check` PASS。

## 本轮范围、未接与依赖（不假称完成）

- **已接范围**：仅 VLESS **原地** `UpdateInboundUsers`（`handled=true, err=nil`）路径按入站退役失效认证代际并关闭旧载体/旧路由会话；其余协议/入口返回 `Supported:false`，保持原行为不冒充。
- **未接**：VMess/Trojan/Shadowsocks multi/TUIC/Hysteria/Hysteria2/AnyTLS/Snell 的协议级认证代际（上游仍按名或未接）；AnyTLS/外部仅名协议/QUIC 清理；VLESS 结构重建（upsert/restart）、`ReloadConfig` 全量替换/重启、及 `UpdateInboundUsers` 失败后的结构回退重建。结构路径中旧入站对象上的旧载体不会由代际入口关闭（实测 `oldCarrierStillAlive=true`），后续需要 core 在结构重建/回退时退役旧入站全部代际或提供结构代际交接，不能以全局重启/按名/ClientID 全踢兜底；本轮未改 core，不伪造成功。
- 06B 停核/批次结清、09 定向连接/IP/限速更新、API 最终接线与规模真实容量验收仍按总单另派；本轮只做回环小样与定向回归，无 5 万/10 万真实并发或落库吞吐结论。

---

# 第五轮：VLESS 结构交接/显式退役的 05 生产接线

## 起点、授权合并与提交链

- 起点：`7d16822e24becb8c9fa4fd99e7d9eb001a8321a4`（干净）。
- 按授权仅合并 `ec66f824220714e0c8a75623fa3d9c7745e5ff7a`：无冲突 `--no-ff` 合并提交 `182c73cd0b5df1588a9a9fd135b3425ffb1327e4`，双亲为 `7d16822e24becb8c9fa4fd99e7d9eb001a8321a4`（本线）与 `ec66f824220714e0c8a75623fa3d9c7745e5ff7a`（sessions）。核对 `git merge-base --all` 唯一为 `7d16822...`；`3fdea413819c5c295cf09f2b69633b3b676e0a80` 双亲 `e9e4b81+7d16822` 且树与 `7d16822` 一致；后继 `3f8ca27→1f2f1ec→4659bf8→7df6fd1→3ffe339→efb7505→ec66f82`；相对共同祖先 12 文件仅在 `core/{box,endpoint,inbound_users,main}.go`、`core/protocol/vless/`、新增 handover/rebuild 测试与 `docs/100k-sessions.md`。合后 HEAD tree 与 `ec66f82` 一致（`55a141a3a4a8d4761922057e12d69072dd2d1507`）；未合其他 SHA。
- 独立提交：
  - `a766ff484bda854d1f08224b4032bfc67a21d4b3` `test(core-apply): harden structural fallback assertions for old carrier revocation`（特批把原探针旧流/旧载体不可用改为硬断言，并增强结构测试实际流断言；未接线时双库红灯见 `tmp/05-apply/round5_new_assert_unwired_red.log`）
  - `498a610f8a02d9a93b0922520527363ea15aa853` `feat(core-apply): wire VLESS structural auth handover and explicit retire paths`（生产接线与本轮新增测试 `service/core_apply_round5_test.go`）
  - 本文件所在文档提交。
- 未接线基线（合并后、任何生产改动前）双库 `-race` 重跑 `TestCoreApplyAuthGenerationUpdateFailureFallbackAndRetry`：`tmp/05-apply/round5_baseline_unwired.log`，SQLite/PG 均复现 `oldAlive=true bobAlive=true`、重试后 `oldCarrierStillAlive=true`；接线后旧连接/旧载体/旧 mux 新流均为不可用硬断言，bob 原载体与长连接保留。

## 1. 05 生产接线与核心接口调用顺序

- **原地更新成功路径不变**：`UpdateInboundUsers(handled=true, err=nil)` → `Core.RevokeInvalidInboundAuth(tag)` → `closeStaleInboundUsers`；错误与重试上限/脱敏延续第四轮。
- **仍启用同 VLESS 入站兼容 upsert / 原地更新失败回退**：
  1. `prep, err := corePtr.PrepareInboundRebuild(item.Config)`（已提交目标配置+统一身份快照）。
  2. `err != nil`（busy/sealed/取消/准备失败等，不按英文错误字符串猜类型）→ 记录错误，不调用 `RemoveInbound`/`AddInbound`，任务保持 failed，待办由既有有界重试。
  3. `prep.Supported == true` → `RemoveInbound(tag)`（仅忽略既有 `os.ErrInvalid` 哨兵）→ `AddInbound(item.Config)`（自动采用 pending plan/共享注册表）；Add 失败错误返回、plan 保留，重试按最新已提交目标再 `PrepareInboundRebuild` 触发 Replan，旧对象可能已不在 manager 仍可恢复。成功后 `closeStaleInboundUsers` 保留真实改名语义。Prepare 时旧变更/删除凭据立即退役/断载体，未改凭据 bob 的旧载体/长连接保留；新目标变化时 Replan 精确撤中途又变化的用户（含旧 bob 登录）。
  4. `prep.Supported == false`（非 VLESS 目标/旧非 VLESS/未命中且无 pending plan）→ 先 `RetireInboundAuthGenerations(tag)`（对旧 VLESS→其他协议更换等退休旧代；错误不继续裸移除）→ 原语义 `CloseInboundUserSessions`/`RemoveInbound`/`CloseByInboundUsers`/`AddInbound` 回退，不冒充代际成功。
- **显式 restart（`RestartInboundIDs`）、删除、禁用、旧 tag 移除/改名、协议更换、取消 pending plan**：统一先 `RetireInboundAuthGenerations(tag)`（保证错误时不裸 Remove）→ `RemoveInbound(tag)` → 按原语义（必要时）`AddInbound(config)`。`AddInbound` 新实例使用全新代际；旧入站全部载体/路由会话（包括 bob）先退役关闭；其他入站/同 ID 另一入口不受影响。
- **删除后同 tag 新建显式意图**：`CoreApplyRequest` 增加最窄 `InboundDeleteTags []string`，`plan.addInboundDelete` 同时写入 `InboundRemovals` 与 `InboundDeleteTags`；`normalizeCoreApplyRequest` 保证 removals 包含 delete tags。`loadPreparedCoreApply` 还兼容旧 pending 任务：同一任务有 removals 且无 upsert/restart id 视为旧版删除意图；不按 tag 名称猜实体。显式删除走 removal 阶段 `RetireInboundAuthGenerations`→`RemoveInbound`→`CloseByInbound`；同 tag 的 replacement `AddInbound` 延迟到本轮回其他操作全部成功之后执行（fresh 无 plan、全新代际，不继承旧实体 carrier/token）。若本轮其他操作失败或 replacement Add 失败，旧实体已删且新实体尚未创建，重试不会误关新实例；成功后再重复 Retry/Publish 不重复关闭新实体。兼容旧 pending 的无标记形态有专门测试。
- **`ReloadConfig`/整核重启**：仍使用现有 `Core.Stop`→`Core.Start`（Stop 内退役旧 box 的 VLESS 代际/pending plan 与 carrier）；失败时旧核仍运行则沿用同轮撤权/结构阶段回退，不因单入口失败改为全核重启。
- **直接调用路径核对**：`InboundService.UpdateInboundsUsers(db, ids)`（cron/reset/API 重置流量）仍经 `RunCoreApplyTx`+`PublishCoreApply` 走原地 `UpdateInboundUsers`→`RevokeInvalidInboundAuth`，有新增双库真实回环测试；旧 `plan=nil` 直接 `InboundService.Save(tx,...)` 仍是 legacy 核心调用路径，不在 `ConfigService.Save` 生产事务路径上，未扩展结构交接（保持既有兼容，记录为未接路径）。
- 保持现有提交后执行、`lifecycleMu`、版本/有界失败回执、跨入口独立（错误继续其他入口）、同名不同 ID 隔离、整户停用/删除 `RevokeClientSessions`；未以按名/ClientID 全踢兜底，未修改 core/协议/DB/API/06B/原集成测试。

## 2. 本轮测试与双库证据（SQLite + 私有 PG17 Unix socket 禁 TCP、真实本机回环 VLESS TCP/smux、无 sleep）

- 特批硬断言 `TestCoreApplyAuthGenerationUpdateFailureFallbackAndRetry`：失败期间监听已停、旧 alice 流不可交换、旧 mux 不能开新流、旧凭据不能新建，bob 原长连接/载体/新流继续；重试成功后新 alice 可用、旧流/旧 mux/旧凭据仍全部拒绝、bob 原载体继续；随后再轮换 bob，旧 bob 所有遗留载体/连接被关闭、旧 bob mux 不能开新流，新 bob 凭据可用，alice 新载体不受影响；结构回退未伪造原地撤旧回执（`revokeResults` 0→bob 轮换后 1）。
- 增强 `TestCoreApplyAuthGenerationStructuralRebuildDoesNotFakePerGeneration`：同配置 VLESS 结构 upsert 二维码真实 TCP/smux 流、既有载体与新流在 alice/bob 上均存活且不产生原地 `RevokeInvalidInboundAuth` 回执；随后 `ReloadConfig` Stop→Start 关闭旧连接，新凭据/连接正常且仍不回执原地撤旧。
- `TestCoreApplyStructuralExplicitRestartDisableDeleteAndRename`：双入口同 ID 下显式 restart、禁用、重新启用、改名旧 tag 移除、删除；每步旧入口连接全断、禁用/删除监听关闭、新实例/新 tag 可用、另一入口 alice 原载体/新流存活、未伪造原地回执。
- `TestCoreApplyDeleteAndRecreateSameTagFreshEntity`：真实 `ConfigService.Save` 提交删旧入站+同 tag 新建（同名同凭据、新入站实体 ID）受控暂缓 publish；应用后旧实体连接先断、同 tag 新实体 alice/bob 工作、另一入口同 ID 保留、重复 Retry/Publish 不误关新实体。
- `TestCoreApplyDeleteAndRecreateSameTagRetryAfterAddFailure`：replacement Add 注入失败：旧连接已断、新监听未起/未标 applied；清故障重试后新实体 fresh 建立，重复 Retry 不误关。
- `TestCoreApplyDeleteRecreateSameTagLegacyPendingWithoutMarker`：剥离新 `InboundDeleteTags` 模拟旧 pending（removals-only 删除任务+新建任务），仍正确退役旧实体并建立新实体，重试安全。
- `TestCoreApplyStructuralHandoverTargetChangesDuringRetry`：第一次原地/回退重建失败留下 pending plan（alice 已切新代、bob 旧代保留）；期间 bob 再轮换提交新版本，重试对已有 plan Replan 撤掉中途变化 bob 旧载体/旧流、保留 alice 当前代、新目标 alice/bob 可用，旧 alice/bob 凭据均拒。
- `TestCoreApplyCancelPendingRebuildPlanOnDisable`：失败 pending plan 通过禁用入站取消，`RetireInboundAuthGenerations` 关闭计划中保留的旧 bob 载体、监听关闭；后续 Retry 不复活旧 plan。
- `TestCoreApplyProtocolChangeRetiresOldVlessGenerations`：VLESS→VMess 同 tag 编辑，旧 VLESS 载体/连接退役、旧 mux 不能开流，新协议监听正常启动。
- `TestCoreApplyDirectUpdateInboundsUsersStillRevokesVless`：直接 cron/reset 入口 `InboundService.UpdateInboundsUsers(db, ids)` 在低层 client 提交后仍通过版本化 apply 完成原地切换与代际撤旧，bob 保留、新 alice 可用。
- 原有真实三例、同名交错、稳定 ID、轮换失败/覆盖/跨入口、维护/恢复/导入/限额/设置等全部 05 回归与合并后 sessions/core 测试继续通过；未移除其他断言。

## 验证命令、日志与结果

- 日志（`tmp/05-apply/`，不提交）：
  - `round5_baseline_unwired.log`（合并后未接线旧行为双库：oldAlive/oldCarrierStillAlive=true）
  - `round5_new_assert_unwired_red.log`（硬断言未接线双库 FAIL 红）
  - `round5_sqlite_full.log`、`round5_pg_full.log`（全 `./service` + core/identity/usersession 双库）
  - `round5_race_dual.log`（22 项定向双库 `-race` 全 PASS、0 DATA RACE）
  - `round5_core_all.log`、`round5_core_race.log`（`./core/...` 与 core handover/rebuild/authgen 定向 `-race`）
  - `round5_build.log`、`round5_vet.log`、`round5_gofmt.txt`、`round5_diff_check.txt`
- 结果：`go test ./service ./core ./core/identity ./core/usersession -count=1`（SQLite）PASS；`SUI_TEST_PG_DSN=<私有 socket> go test ./service -count=1` PASS；双库定向 `-race` PASS；`go test ./core/... -count=1` 与 core 定向 `-race` PASS；`go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check` PASS。

## 本轮支持范围、未接与风险

- **支持**：VLESS 原地更新/撤销与 VLESS 结构重建（兼容 upsert、原地失败回退、失败重试/目标变化 Replan、显式 restart/disable/delete/oldTag 移除/协议更换/取消 pending、删除后同 tag 新建 fresh 实体、整核 ReloadConfig/Stop）；同协议一致身份/配置下仅撤变化代际，保留未改凭证 bob；旧 pending 无显式删除字段兼容。
- **未支持/保持原边界**：非 VLESS 协议（VMess/Trojan/Shadowsocks multi/TUIC/Hysteria/Hysteria2/AnyTLS/Snell/外部）代际撤旧仍 `Supported=false`，走原行为/不冒充；旧 `plan=nil` 直接 `InboundService.Save` 路径不接结构交接；06B 停核/批次结清、09 定向连接/IP/限速、API 最终接线与大规模真实容量未做。
- **残余风险（不虚报）**：显式删除+同 tag 新建的 fresh Add 已延后至本轮其他操作全部成功后，避免其他失败重试误关；若 Add 成功后紧随 `markCoreApplyApplied` 状态持久化失败（DB 写失败窗口），pending 仍保留删除意图，下一次重试可能对刚建立的新同 tag 实体执行 `RetireInboundAuthGenerations`。彻底消除该窗口需持久化子步骤完成标记或 core 暴露实体代际标识，本轮未修改 core/数据库，未在测试中模拟该状态写失败组合；其余异常（准备/移除/添加/禁用/重启/ReloadConfig）均已有失败回执与重试覆盖。
- 未测真实 UDP 回环、50k/100k 真实并发与落库吞吐；所有规模外的真实协议验证均为本机回环小样。

---

# 第六轮：同 tag 删除重建的重试安全、登记写回失败边界与完成凭证

## 起点、提交与原始红灯

- 起点：`fd5c0c11d93af3881f84173993935cf9ebd41980`（干净，未合并任何 SHA）。
- 规划已独立复验 15 项双库 `-race` 绿（`backups/s-ui-custom-apply-review-fd5c0c1/independent-race.log`），本轮只修同 tag 重建重试安全与登记失败边界；写区仅 `service/core_apply.go`、`service/config.go`（`startCoreLocked`/`restartCoreWithConfig` 成功启动写回接缝）、`service/core_apply_round6_test.go`、既有测试 hook 清理、`docs/100k-apply.md`。未改 core、数据库布局、已有断言/集成测试、API、计费或基础版本。
- 提交：
  - `255f07eb68f5243be0cff4642a8d4916cd141c27` `test(core-apply): add red coverage for partial replacement receipt and mark-applied failure`（新增最小 `coreApplyMarkAppliedHook` 测试接缝+红灯测试；仅测试/接缝，无修复）
  - `d6e974f58c8ea46af534e9d287d0d44cca1f4fdf` `fix(core-apply): bind replacement completion receipts to box and intent tokens`（修复与新增其余测试）
  - 本文件所在文档提交。
- 修前红灯日志记录更正（不改原始日志）：`tmp/05-apply/round6_red.log` 的 SQLite 三项是真实业务红灯，但其中三个 PostgreSQL 子项全部是原临时 socket `/tmp/sui100k-apply-pg5.2DiKWt/sock/.s.PGSQL.55447` 不存在，**不能作为 PG 业务失败证据**。规划侧另对精确 `255f07eb68f5243be0cff4642a8d4916cd141c27` 在独立私有 PG17 Unix socket 上复跑，真实 PG 三项失败（含 `new-a-after-retry` EOF、mark 自动尝试 6 次及结果未 failed、启动误报成功与连接 EOF）记录在 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-apply-review-b244b6c/independent-pg-before.log`：
  - A `TestCoreApplyPartialDeferredReplacementReceiptRetry`：两 tag 同轮删除重建、第二个 Add 失败；第一次失败后成功的新实体长连接建立，Retry 时仍按旧 delete intent 退休新实体，`new-a-after-retry` EOF（旧实体的旧 mux 也未复活）。
  - B `TestCoreApplyMarkAppliedFailureReceiptRetry`：重建成功但 `markCoreApplyApplied` 注入失败，DB pending 仍在；首次结果仍显示 `pending`/无错误、自动重试 6 次未封顶、继续重放删除意图导致新实体长连接 EOF。
  - C `TestCoreApplyStartSnapshotMarkFailureDoesNotReplayDelete`：Stop→Start 已用提交快照启动新实体但登记失败时，启动被报告成功，随后 watchdog StartCore 重放旧 delete 关闭新实体连接。
- 绿灯证据按实际文件：`tmp/05-apply/round6_sqlite_full.log`（service/core/identity/usersession）、`round6_pg_full.log`（service）、`round6_race_dual.log`（17 项顶层、16 项双库子测试 `-race` 全 PASS、0 DATA RACE）。旧稿引用的 `round6_green_sqlite.log` 从未存在/未见，不作为证据，也未为此重跑或伪造。

## 修复设计（最小、Box/实体/意图版本绑定、有界）

- **删除意图 token（`CoreApplyRequest.InboundDeleteIntentTokens map[string]uint64`）**：显式删除意图除 `InboundDeleteTags` 外绑定创建该意图的任务版本 token。`RegisterCoreApplyTx` 对本次新删除 tag 填 `token = next version`；`normalizeCoreApplyRequest` 保留/过滤 token 并确保删除 tag 在 `InboundDeleteTags`/`InboundRemovals`；`unionCoreApplyRequest` 按 tag 取最大 token；`compactPendingLocked` 通过 `normalizePendingTaskRequest` 合并 pending 时保留旧 token（旧格式无 token 的任务回落为该任务原始 Version，并把旧格式 removals-only 任务显式化为删除意图），从而压缩/合并不会把已消费的旧删除意图误当成新删除。旧 pending 兼容继续生效（`TestCoreApplyDeleteRecreateSameTagLegacyPendingWithoutMarker` 保持通过）。
- **Box 绑定的完成凭证（进程内、随 Box 变化重置）**：
  - 每个当前运行 `*core.Box` 维护有界 receipt 状态：`replacement[tag] = {entityID, version}` 与单个 `snapshotVersion`；Box 指针变化自动丢弃旧 box 凭证，记录完整快照凭证时清空 per-tag 凭证，因此不会跨重启/跨 Box 无限积累，也不会被全局版本缓存冒充。
  - `applyDeferredFreshInboundAddsLocked` 的每个 fresh replacement AddInbound 成功后立即记录 `replacement{tag, target DB 入站实体 ID, apply version}`；只有 Add 成功且对应真实新实体生效才有凭证。
  - 完整 `StartCore` 启动、`restartCoreWithConfig` 启动、以及 `applyPreparedLocked` 整轮成功（含 ReloadConfig）在调用 `markCoreApplyApplied` 之前记录 `snapshotVersion`；因此启动/重载已经用提交快照应用新实体但登记写回失败时，自动/手动重试只重试登记，不重放删除。
- **有效删除意图判定**：`effectiveDeleteInboundTags` 仅当存在更晚 token 的删除意图、目标实体 ID 与 receipt 不符、或 receipt 不存在时保留删除动作；被 receipt/snapshot 覆盖的旧删除意图不再退休/移除对应新实体，而是按原件类型处理（兼容 upsert 走 `PrepareInboundRebuild→Remove→Add` 保留未变 token/载体，用户更新走原地 `UpdateInboundUsers→RevokeInvalidInboundAuth`）。新提交的同 tag 再次删除重建 token 更新，仍会真实断开当前实体并安装最新实体；不会因旧 tag/存在监听而跳过真实删除。
- **登记写回失败可观察且有界**：
  - 新增 `markCoreApplyAppliedObserved(version)`：`markCoreApplyApplied` 失败时返回固定安全摘要 `core apply state write failed`（不猜底层错误类型），在内存失败表与 DB pending 中记 attempts/Error/outcome failed；DB 写也失败时保留内存 attempts/error（可见 failed，不报 applied）。`applyPendingCoreLocked` 在 snapshot receipt 覆盖 pending 时只重试该登记写回；受现有 `maxCoreApplyTries=3` + `coreApplyPendingCapped` 限制，连续失败达上限后自动 drain/watchdog 不再写/不再重放，需手动 `RetryCoreApply`（重置计数）或后续新版本恢复。
  - `startCoreLocked` 成功 Start 后先记录 snapshot receipt，再 observed mark；若登记持续失败（observed 报错且 drain 也报错）返回错误，不再把登记失败说成启动/登记成功；瞬时失败由随后 drain 重试成功则不报错。核心实际运行；DB pending 仍在、`CoreApplyResultOf` 为 failed/attempts 可见。`restartCoreWithConfig` 同样记录 snapshot receipt 并返回登记错误。
  - 首轮 apply 成功但 mark 失败时 `Prepare`/replacement 状态已在内存 receipt 中，后续 Retry/自动 drain 只做 record-only mark；DB pending 未提前清空，也未冒充 applied。
- **pending 不清空/不提前完成**：仅 `markCoreApplyApplied` 成功才从 DB pending 移除版本；per-tag receipt 只覆盖已成功 fresh Add 的 tag，未完成的其他 tag/操作保持 pending；所有原失败回执、跨入口继续、重试上限、脱敏、事务/版本逻辑保持不变。

## 新增/更新测试（双库 SQLite+私有 PG17 Unix socket 禁 TCP、本机回环 VLESS TCP/smux、无 sleep）

- `TestCoreApplyPartialDeferredReplacementReceiptRetry`：同轮两 tag 删除重建，Hook 仅使第二个 replacement `inbound_add` 失败；首次失败后第一新实体长连接/载体可用且旧两实体连接已断/旧 mux 不复活；清故障 Retry 后第二新实体建立、第一新实体原连接与新流/载体继续工作、重复 Retry 不误关，最终 applied/pending=0。
- `TestCoreApplyMarkAppliedFailureReceiptRetry`：新实体重建成功后注入 `markCoreApplyApplied` 写失败；首次结果 failed/非 applied、错误可观察、DB pending 保留；新实体真实长连接建立后持续失败自动 drain 严格封顶 3 次（mark 调用=3，之后不再调用/不再重放删除），新实体连接/新流存活；清故障手动 Retry 只补登记并 applied，新连接继续，旧凭据连接不复活。
- `TestCoreApplyStartSnapshotMarkFailureDoesNotReplayDelete`：Stop→Start 从提交快照启动新实体、登记持续失败时 SetMaintenance(false) 返回错误但核心运行；建立新实体连接后多次 watchdog `StartCore` 自动重试有界（mark 调用 ≤3）且不重放旧 delete；清故障 Retry 登记成功，新连接存活。
- `TestCoreApplyReloadSnapshotMarkFailureDoesNotReplayDelete`：同轮 `ReloadConfig`+删除重建，Stop→Start 重载成功但登记失败；首次 failed/非 applied、旧连接由 Stop 断开；新实体长连接在失败重试中保持；清故障 applied。
- `TestCoreApplyPartialReceiptThenNewDeleteIntentSameTag`：旧部分失败已有 receipt 后，新版本再次同 tag 删除重建（新 token/新实体 ID）；重试必须撤掉第一替换实体并安装最新实体，不被旧 receipt 跳过。
- `TestCoreApplyPartialReceiptThenCompatibleRotation`：部分失败 receipt 覆盖新实体后，同实体 bob 凭据轮换作为兼容更新执行：旧 bob 载体/连接撤旧、未变 alice 载体/连接保留；随后清另一入口故障重试，两个新实体/新 bob 正常且无重复误关。
- `TestCoreApplyPendingCompactionPreservesDeleteIntentTokens`：超过 `maxCoreApplyPending` 时 `compactPendingLocked` 保留旧删除意图 token、较新删除 token 取最大、旧格式 removals-only 任务推断原 Version token。
- 原有 round4/round5 全部双库/真实回环约束（含结构回退硬断言、删除重建成功/Add 失败/旧 pending、显式 restart/disable/delete/rename、失败中改目标、取消 plan、协议更换、直接 UpdateInboundsUsers、稳定 ID 同名交错、计费守恒）全部保持通过。

## 验证命令与结果

- 日志（`tmp/05-apply/`）：`round6_red.log`（SQLite 真实红灯；PG 子项为 socket 缺失，不作为 PG 业务证据，PG 真实红灯见上述 `independent-pg-before.log`）、`round6_sqlite_full.log`、`round6_pg_full.log`、`round6_race_dual.log`（17 项顶层、16 项双库子测试 `-race` 全 PASS、0 DATA RACE）、`round6_build.log`、`round6_vet.log`、`round6_gofmt.txt`、`round6_diff_check.txt`。
- 结果：`go test ./service ./core ./core/identity ./core/usersession -count=1`（SQLite）PASS；`SUI_TEST_PG_DSN=<私有 socket> go test ./service -count=1` PASS；双库定向 `-race` PASS；`go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check` PASS。

## 范围与遗留风险

- **支持**：VLESS 原地/结构重建、同 tag 删除重建的多 tag 部分成功重试、mark-applied 写失败、StartCore/ReloadConfig 已应用快照但登记失败的重试安全、新删除意图覆盖旧 receipt、兼容更新/轮换、pending 压缩/旧格式、原失败回执/重试上限/脱敏。
- **未接/未改**：其他协议代际仍 `Supported=false`；核心/数据库/API/06B/09 限制/计费/前端不改；规模真实容量未测；未使用 sleep。
- **残余说明**：完成凭证为当前运行 Box 的进程内状态，Box 变化即失效并由 StartCore 完整快照 receipt 接管；若绕过 `Core.Start`/`ConfigService` 直接启动核心或跨进程只恢复 DB 不经过启动快照路径，则不在凭证覆盖范围。登记写回持续失败达到重试上限后自动重试暂停（状态 failed 可见），需要手动 Retry 或新版本/恢复写回后继续，不无限空转。


---

# 第七轮：完成凭证防重放、真实 mark 回报丢失对账与弱引用释放

## 起点、提交与原始红灯

- 起点：`b244b6cdfdba7a8c501de7f69ee10c8c034f7995`（干净，未合并任何 SHA）。写区仅 `service/core_apply.go`、新增 `service/core_apply_round7_test.go`、`service/config.go`（Start/Stop/Restart 的凭证释放与状态返回接缝）、`docs/100k-apply.md`；未改既有测试、core、数据库布局、API 或 06B。
- 分项提交：
  - `3e1916291bcf00e6726bc3a7ae785f9e08ff415e` `test(core-apply): add red coverage for snapshot receipt replay and mark ack loss`（新增红灯测试 + 窄 `coreApplyAfterMarkCommitHook` 接缝与空接缝声明）
  - `4c074d60e696c2a4abad0ab928a087a129ff3ec6` `fix(core-apply): filter snapshot-covered pending intents and keep compact part versions`（第 1 项：旧 reload/restart 不重放、混合压缩保留版本段、新撤权可前进）
  - `28da509cf2f768d1e81dceed748cad218944d7a1` `fix(core-apply): reconcile lost mark acknowledgements and surface start registration failures`（第 2 项：真实 commit 成功后回报丢失按 DB 证据对账；startCore 登记失败可见）
  - `cd796e05ad54f2c6b52606db1c48f723511d125e` `fix(core-apply): release box receipts weakly and prune stale replacement entries`（第 3 项：弱引用 Box、停核/重启释放、按 pending 删除意图清理 replacement 凭证）
  - 本文件所在文档提交。
- 原始红灯 `tmp/05-apply/round7_red.log`（SQLite + 私有 PG17 Unix socket 禁 TCP，8 项 16 子项全部失败）：
  - reload/restart 等价场景：解除 mark 写回故障后只轮换 bob 的真实 Save，旧 `ReloadConfig`/`RestartInboundIDs` 被 union 重新带回，reload/restart 次数从 1 变 2 并再次重启整核/入口。
  - 阻断旧 mark 时新撤权场景：旧 reload 在新 Save 时重放（reloads=2）。
  - 并发压缩混合场景：pending 被压成无版本段的单/双任务，无法剔除已由当前 Box 应用的旧 reload 部分。
  - post-commit ack 丢失：真实 mark 事务已提交后接缝返回错误，`applyPendingCore`/观测 mark 仍返回 `core apply state write failed`。
  - startCore：mark 失败且 pending 到重试上限后 drain 返回 nil，`StartCore` 返回 nil，登记失败被当成成功。
  - 弱引用/清理：空接缝下 stale replacement receipt 仍保留，无法验证有界清理。

## 修复设计（最小、现有任务结构、Box 局部）

- **按当前 Box snapshot receipt 过滤已完成任务段**：`loadPreparedCoreApply` 只对版本号大于当前 Box snapshot receipt 的 pending 任务/段构造 union 请求与 delete intent 版本；仍保留 `prepared.State.Pending` 供可见性与有界登记重试。`RegisterCoreApplyTx` 在写新任务前把 snapshot receipt 覆盖的旧 pending 任务（及压缩任务中被覆盖的段）对账为 `applied` 并在同一事务保存，因此新版本/压缩不会混入已完成旧意图；`recordCoreApplyFailureWithReconcile` 在新 apply 失败时同样对账已覆盖旧段后只累加未覆盖失败，mark 登记失败路径仍保守保留 failed 可见。
- **压缩保留版本段（不新增动作日志）**：`coreApplyTask` 增加 `parts [{version, req}]`，仅 `compactPendingLocked` 合并超过上限时按原任务保存版本段；`expandPendingTasksForApply` 在装载/对账/压缩时展开，`unionPendingRequest` 继续使用既有请求结构与 delete token。旧格式无 `parts` 任务完全兼容。压缩/并发提交混合时，旧 reload/显式 restart 段被过滤，新撤销/更新段保留执行，不会丢整条压缩任务，也不会被旧 mark 失败无限阻止新撤权。
- **真实 mark commit 后回报丢失对账**：新增窄接缝 `coreApplyAfterMarkCommitHook(version)` 位于 `tx.Commit()` 成功之后才返回错误，区别于提交前保存失败的 `coreApplyMarkAppliedHook`。`markCoreApplyAppliedObserved` 收到 mark 错误后先按实际 DB 状态核对 `coreApplyVersionConfirmedApplied`：当 pending 已无 ≤version 任务且 `Applied >= version` 或 outcome 为 applied/noop，确认已提交则清理内存失败并返回成功，不回写 failed、不触碰更高版本 pending；未确认/读取失败则沿用保守 `core apply state write failed` failed 可见路径。`CoreApplyResultOf` 对无 pending 且 `version <= Applied` 的陈旧 pending outcome 归为 applied。
- **startCore 不把可见登记失败报成功**：`startCoreLocked` 只要 `drainErr != nil` 即返回错误；`coreApplyRegistrationFailureError` 只读核对当前 snapshot receipt 覆盖的 pending 任务是否仍带失败/attempt 记忆，若 mark 失败已到重试上限导致 drain 返回 nil 仍返回可见错误，不增加重试次数。运行中分支 `StartCore` 同样返回该可见错误，直到 `RetryCoreApply` 重置或新版本恢复。
- **完成凭证改为弱引用并及时清理**：`coreApplyReceiptBox` 改为 `weak.Pointer[core.Box]`，比较时临时取当前运行 Box，全局状态不再强引用退休 Box/tracker/路由/用户表；`startCoreLocked` 启动前、`stopCoreLocked`/`restartCoreWithConfig`/`restartCoreFromPrepared` 实际 Stop 后（无论 Stop 是否返回错误都已 detach）调用 `clearCoreApplyReceipts`；直接 `corePtr.Stop()` 绕过 lifecycle 时弱引用仍可被 GC 回收。版本 0 不记录 snapshot/replacement receipt。
- **replacement 表有界清理**：`pruneCoreApplyReplacementReceipts(needed)` 在 `loadPreparedCoreApply` 按当前未覆盖 pending delete intent tags 清理不在集合中的旧凭证，无 pending 时清空；只删除不再需要的 tag，不淘汰仍被 pending 删除意图引用的有用凭证。其规模上界为当前 pending 删除意图 tag 集合（并且 Box 变化/snapshot 完整凭证/停机清空），不是全局无限增长；未引入任意 LRU 淘汰，避免误踢仍有效的实体。

## 新增测试（双库 SQLite + 私有 PG17 Unix socket 禁 TCP、本机回环 TCP/smux、无 sleep）

- `TestCoreApplyRound7ReloadMarkFailureThenCompatibleNewSave`：真实 `ReloadConfig` 成功但 mark 失败后建立 alice/bob 新实体长连接；清除 mark 故障后用真实 Save 仅轮换 bob。验证 reload 次数保持 1、Box 指针不变、旧 pending 对账 applied、alice 原流和原载体新流存活、bob 旧代际断且旧 mux 不能开流、新 bob 凭据生效、pending/applied 正确推进。
- `TestCoreApplyRound7ExplicitRestartMarkFailureThenCompatibleNewSave`：显式 `RestartInboundIDs` 入口重复同样验证：restart 次数保持 1、Box 身份不变、alice 载体/流保留、bob 轮换撤旧且新凭据生效。
- `TestCoreApplyRound7PostCommitMarkAckLostReconciles`：`coreApplyAfterMarkCommitHook` 在真实 mark 提交后返回错误，验证从实际 DB 对账 applied、无 failed 覆盖/失败内存残留、旧代际断开、新凭据、重复 Retry 不破坏新连接。
- `TestCoreApplyRound7PostCommitMarkAckLostLeavesHigherPending`：pending 含 V 与更高 W 时 V 的 mark 已提交但回报丢失，验证 V 对账 applied、W 保持 pending/attempts=0/Error 空，不被失败回写；随后 W 正常 applied。
- `TestCoreApplyRound7StartCoreReportsCappedRegistrationFailure`：Stop→Start 后持续 mark 失败，验证 Start/StartCore 在可见登记失败和 attempts 封顶后均返回非 nil，mark 尝试严格 = `maxCoreApplyTries`，不额外重试；手动 Retry 后恢复 applied。
- `TestCoreApplyRound7ReceiptWeakReleaseAndPrune`：验证 replacement prune 只删 stale 保留有用、snapshot receipt 不被误删；版本 0 不记录；正常 StopCore 清理凭证并允许旧 Box GC（weak 收集）、新 Box 不继承旧凭证；配置无效导致 Restart 失败（Stop detach 后 Start 失败）清理并 GC；绕过 lifecycle 直接 `corePtr.Stop()` 旧 Box 也可被 GC。
- `TestCoreApplyRound7ReloadMarkFailureThenNewRevocationWhileMarkBlocked`：旧 reload pending 的 mark 写入持续失败并达到自动上限后，新 Save 轮换 bob 仍能提交并立即撤销旧 bob/安装新凭据、alice 保留、旧 reload 不重放；清故障 Retry 后 pending/applied 收敛。
- `TestCoreApplyRound7ConcurrentCompactMixedReloadAndRevocation`：reload apply 中用同步屏障并发提交 bob 轮换与超过 `maxCoreApplyPending` 的新任务触发压缩，使旧 reload 与新撤销混在同一压缩任务；验证压缩任务保留 parts、旧 reload 不重放、新 bob 撤权/轮换生效、alice 保留、pending 推进 applied。
- 原 round4/5/6 所有断言与测试保持未改并继续通过。

## 验证命令、日志与结果

- 日志（`tmp/05-apply/`，不提交，原始 red log 未改）：
  - `round7_red.log`（红树 SQLite + 私有 PG17 双库 8 项 16 子项真实失败）
  - `round7_sqlite_full.log`（SQLite：`go test ./service ./core ./core/identity ./core/usersession -count=1` PASS）
  - `round7_pg_full.log`（私有 PG17 Unix socket 禁 TCP：`SUI_TEST_PG_DSN=<private> go test ./service -count=1` PASS）
  - `round7_race_dual.log`（25 项定向双库 `-race`、48 子测试、24 个 postgres 子测试 PASS、0 DATA RACE）
  - `round7_build.log`、`round7_vet.log`、`round7_gofmt.txt`、`round7_diff_check.txt`
- 结果：SQLite 受影响整包 PASS；PG17 服务整包 PASS；定向双库 `-race` PASS 0 race；`go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check` PASS。验证前已确认私有 PG socket 存在且 `select 1` 成功，`-v` 日志显示 sqlite/postgres 子测试实际进入目标路径（真实回环 TCP/smux）。

## 本轮支持范围、未测与遗留

- **支持**：当前 Box 已完成的 snapshot/replacement 凭证防重放；旧 reload/restart 不因后续兼容 Save 重放；压缩/并发混合旧已完成段与新撤销段；真实 mark 提交成功但回报丢失按 DB 证据对账；启动/运行中可见 pending 登记失败不被报成功；弱引用与停核/重启清理；replacement 凭证按 pending 删除意图清理。
- **未测/未改边界**：非 VLESS 协议、06B 停核/结算、09 定向连接/IP/限速、API 最终接线与前轮未支持路径保持不变；未测真实 UDP 回环、大规模并发/P99。未模拟 mark 提交成功后同时 DB 不可读的未确认路径（代码保守回落 failed 可见，已有提交前失败测试覆盖保守可见，但无独立故障注入测试）。replacement 表上界是“当前 pending 删除意图 tag 数”，单次 pending 删除极多 tag 时仍按实际需要保留，不做可能误踢的任意淘汰。持续 mark 写失败到上限后仍需手动 `RetryCoreApply` 或新版本恢复，不无限重试。

---

# 第八轮：压缩后隐藏的无界 pending 段历史收敛

## 起点、提交与原始红灯

- 起点：`fd41ab3fb0a1b49f7382ac3bfc6957dbc9237e70`（干净，未合并任何 SHA）。写区仅 `service/core_apply.go`、新增 `service/core_apply_round8_test.go`、`docs/100k-apply.md`；未改既有 round7 测试、core、数据库布局、API 或 06B。
- 分项提交：
  - `15099ac2eed4dfffd85097dc49c6c875e671f997` `test(core-apply): add red coverage for unbounded compacted part history`（新增纯函数/真实 DB/真实 reload+restart 红灯测试；`parts` 结构/协议未改）
  - `48b1d68998a194c1707465b3d00478294501c1c8` `fix(core-apply): coalesce compacted pending intents to latest versions`（在现有 `coreApplyState`/`coreApplyTask.Parts` 内按原子意图最新必要版本归并；补旧多段/无 parts/delete token 兼容测试与绿灯断言校准）
  - `4c23a2bec22078218492a1b1605a3a0092ea15ad` `fix(core-apply): align compacted removal slot with delete intent token version`（删除意图 token 大于原 part 版本时对齐 removal 版本桶，避免产生无 delete tag 的孤立旧 removal 段）
  - 本文件所在文档提交。
- 原始红灯 `tmp/05-apply/round8_red.log`（SQLite + 私有 PG17 Unix socket 禁 TCP，双库真实进入业务）：
  - `TestCoreApplyRound8CompactionRepeatedIntentBounded`：同一 `IdentityChanged` 连续提交在不同压缩轮次留下 `pending=1` 但内部 `parts/intents` 分别为 33/65/97/129/161/257/513，`pendingBytes` 从 1566 增长到 24061，`stateBytes` 从 2792 增长到 28845（257 起已超过上限 16384）；同一 ID 反复 321 次留下 321 段；不同 ID/tag 循环 161 次留下 161 段而非按不同意图收敛。
  - `TestCoreApplyRound8CompactionRealDBBounded`：真实 SQLite 与 PG17 提交 33/65 次后，DB 外层 pending 均为 1，但内部 parts=33/65、pendingBytes=1567/3039、持久化 state 字节=2826/5450。
  - `TestCoreApplyRound8CompactionKeepsFreshReloadAndRestart`：真实新 reload 先压缩两轮后内部 parts=65（未通过上界检查）。
  - `TestCoreApplyRound8CompactionSnapshotBoundaries` 在红树只是边界过滤器通过，不能证明历史有界（绿灯保留该语义检查）。

## 修复设计（按原子意图最新必要版本归并，现有结构内）

- **原子意图模型（不新增持久化表/动作日志/依赖）**：`compactCoreApplyParts` 先把 `taskApplyParts` 展开（兼容无 `parts` 旧任务与上一版多段任务），对每段调用既有 `normalizePendingTaskRequest`（保留旧格式 removals-only 删除意图 token 推断），再按动作字段提取原子意图并只保留其**最新版本**：
  - 列表字段按 field+值（inbound/outbound/endpoint/service ID、removal/restart tag、client ID）聚合最新版本；同一 ID/tag 重复更新覆盖版本而不是追加历史段。
  - `InboundDeleteTags` 按 tag 保留最大 intent token 与最新段版本；旧 token 被新删除意图覆盖时按既有取最大语义保留最新有效 token。
  - `SyncLimits`、`SyncProxyPolicies`、`ReloadConfig`、`IdentityChanged` 各保留最新版本；同一动作在覆盖点前后均有请求时保留较新版本。
  - 重建 `Parts` 时按最新版本桶合并，字段列表由既有归一化排序去重；外层 `Req` 仍由 `unionPendingRequest` 从这些段合成，执行与快照 receipt 过滤语义保持既有约定。
- **旧 oldTag removal 兼容保护**：旧 `addInboundUpsert(id, oldTag)` 会同时带 `InboundUpsertIDs` 与 `InboundRemovals`（无 delete tag）；拆分后若其 upsert 最新版本前移，单独保留 removal 段会被旧格式规则误判为显式删除。新实现为每个非删除 removal tag 记录其最新出现段的 upsert/restart 配对 guard，并在该版本段内保留配对 ID；该 guard 仅是同一最新意图的重复字段，不会增加未覆盖 union 的动作种类或新版本段。旧无 `parts` removals-only 删除任务仍按原版本推断 token；旧多段任务同样先归一化再归并。
- **上界与不同实体/版本段关系**：压缩后的 `Parts` 数量不超过“各最新版本桶数”，而每个非空段至少含一个原子意图，因此 `parts <= 原子意图总数`。原子意图总数 = 12 个列表动作字段（inbound IDs/upsert/removal/restart、outbound、endpoint、service、client revoke）+ delete tag token 条目 + 4 个布尔标志所涉及的不同待办实体/tag 数量；同一意图重复提交 N 次仍为 1 个意图/1 个版本段，不同 ID/tag 则与必要待办实体数线性相关（这些实体本来就必须在 pending 中存在），与提交次数/压缩轮数无关。外层 `Pending` 仍由既有 `maxCoreApplyPending=32` 限制（压缩后 1 个合并任务 + 后续新任务），`Outcomes` 仍由既有 `maxCoreApplyResults=128` 限制；没有再引入任意截断或 LRU。
- **快照覆盖/新动作安全**：快照覆盖点以下的所有旧意图因最新版本 ≤ 覆盖版本被过滤；若同一动作（reload/restart/delete/ID 更新）在覆盖点后再次提交，其最新版本 > 覆盖版本，仍会执行一次；旧 reload/restart 不会因新兼容变更重放，新 reload/restart、新删除意图 token 不会丢失；删除后重建/deferred fresh Add、实际轮换/撤权仍走原有 apply 路径，未回退为整核全局重启。未在内存暂存状态或新锁上做文章，不改 `lifecycleMu`/事务等待顺序。

## 新增测试（双库 SQLite+PG17 私有 Unix socket 禁 TCP，真实回环 TCP/smux 沿用原 round7 断言）

- `TestCoreApplyRound8CompactionRepeatedIntentBounded`：纯函数多轮压缩到 33/65/97/129/161/257/513 次同一 `IdentityChanged`，记录并断言 `pending=1`、`parts=1`、`intents=1`、`pendingBytes` 常量（103/105）与完整 state 字节受既有 outcomes 上限约束（257/513 均 4889，不再随提交增长）；另覆盖同一 inbound ID 反复 321 次收敛为 1 段/1 意图、不同 3 ID+2 tag 循环 161 次仅 3 段/3 意图且每个 tag 删除 token 为最新版本。
- `TestCoreApplyRound8CompactionSnapshotBoundaries`：多轮压缩后按覆盖点过滤：旧 reload/旧 ID/旧 restart/旧 delete 被过滤，较新重复 identity 保留；同一 reload 在覆盖点前后均有请求时较新 reload 保留、全部覆盖后清空；旧 restart 与旧 delete 过滤而新 restart/新删除保留且 token 正确。
- `TestCoreApplyRound8CompactionPreservesOldMultipartAndDeleteTokens`：构造上一版无 `parts` 与应用旧多段 `Parts` 混合（含旧格式 removals-only 删除、旧 reload、oldTag removal 配对 upsert、旧/新显式删除 tag），跨 110 次压缩后仅 7 段/7 意图，所有 delete token（1/35/65/80）与 oldTag 非删除分类保持，覆盖点过滤正确且不误删新删除意图。
- `TestCoreApplyRound8CompactionRealDBBounded`：真实 SQLite 与 PG17 小样提交 33/65 次，停止/无 snapshot receipt 下记录外层 pending=1、parts=1、pendingBytes=103 恒定，持久化字节 1362/2514（增长仅来自既有有界 outcomes，pending 历史不增长）。
- `TestCoreApplyRound8CompactionKeepsFreshReloadAndRestart`：真实 `ConfigService.Save` reload 与真实 `RestartInboundIDs` 各自在 64 个 identity 提交触发两轮压缩后，先注入一次 apply 失败再手动 Retry；验证失败时 pending 仍收敛（reload/restart<=2 段、pendingBytes<=512）、恢复后成功 reload/restart 恰执行一次、Box 身份变化/保持符合语义、旧/新连接行为与原 round7 一致。
- 原有 round4/5/6/7 全部测试（包括真实 TCP/smux、同 tag 重建、mark 回报丢失、弱引用）未改断言并全部继续通过。

## 验证命令、日志、增长数据与结果

- 日志（`tmp/05-apply/`，原始日志未改）：
  - `round8_red.log`（红树 SQLite+PG17 双库真实失败，含增长数据；旧多段兼容测试属于修复提交新增）
  - `round8_green_growth.log`（双库 `TestCoreApplyRound8*` 绿与完整 metrics）
  - `round8_sqlite_full.log`（`go test ./service ./core ./core/identity ./core/usersession -count=1` PASS）
  - `round8_pg_full.log`（私有 PG17 Unix socket：`SUI_TEST_PG_DSN=<private> go test ./service -count=1` PASS）
  - `round8_race_dual.log`（30 项定向 `-race`、52 子测试、26 个 postgres 子测试 PASS、0 DATA RACE）
  - `round8_build.log`、`round8_vet.log`、`round8_gofmt.txt`、`round8_diff_check.txt`
- 同一 `IdentityChanged` 纯函数多轮（红 → 绿）：
  - 提交 33：red parts=33 pendingBytes=1566 stateBytes=2792 → green parts=1 pendingBytes=103 stateBytes=1329
  - 提交 65：red parts=65 pendingBytes=3038 stateBytes=5416 → green parts=1 pendingBytes=103 stateBytes=2481
  - 提交 97：red parts=97 pendingBytes=4510 stateBytes=8040 → green parts=1 pendingBytes=103 stateBytes=3633
  - 提交 129：red parts=129 pendingBytes=6013 stateBytes=10691 → green parts=1 pendingBytes=105 stateBytes=4783
  - 提交 161：red parts=161 pendingBytes=7517 stateBytes=12235 → green parts=1 pendingBytes=105 stateBytes=4823
  - 提交 257：red parts=257 pendingBytes=12029 stateBytes=16813 → green parts=1 pendingBytes=105 stateBytes=4889
  - 提交 513：red parts=513 pendingBytes=24061 stateBytes=28845 → green parts=1 pendingBytes=105 stateBytes=4889（outcomes 达既有 128 上限后整态字节平台）
- 真实 DB 小样（SQLite 与 PG17 数值一致）：
  - 提交 33：red pending=1 parts=33 pendingBytes=1567 persistedBytes=2826 → green pending=1 parts=1 pendingBytes=103 persistedBytes=1362
  - 提交 65：red pending=1 parts=65 pendingBytes=3039 persistedBytes=5450 → green pending=1 parts=1 pendingBytes=103 persistedBytes=2514
- 结果：SQLite 受影响整包 PASS；PG17 服务整包 PASS；双库定向 `-race` PASS 0 race；`go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check` PASS。验证前已确认私有 PG socket `select 1` 成功，日志包含 sqlite/postgres 子测试实际进入。

## 范围边界与未测

- **支持**：现有状态结构内重复意图、不同 ID/tag、旧无 `parts`/旧多段任务、删除 token、覆盖点前后同动作、混合失败、真实新 reload/restart 的多轮压缩有界化；原 round7 真实 TCP/smux 行为不回退。
- **上界性质**：不是常量上界；当一次或多次待办涉及大量不同实体 ID/tag 时，pending 段数/序列化大小仍随这些**必要待办实体/意图数**增长。相同意图重复提交不再增长 pending 段或 pending 字节；完整 state 字节还包含既有有界 `Outcomes`（最多 128 条）与最多 32 个后续未压缩任务。
- **未测/未改**：非 VLESS 协议、06B 停核/结算、09 定向连接/IP/限速、API 最终接线、真实 UDP 回环、50k/100k 持续并发/P99 不变；未做跨进程 long-running 内存/磁盘 P95 压测，所有规模外真实协议验证仍为本机回环小样。没有持久化新表、依赖或另一套动作日志。

---

# 第九轮：普通 oldTag 保护标记的去重共享与临时分配有界

## 起点、提交与证据顺序

- 起点：`6c73c176fe432b897fc6ed57cc875e9e902b4531`（干净，未合并任何 SHA，未追随 integration）。写区仅 `service/core_apply.go` 压缩窄区、新增 `service/core_apply_round9_test.go`、`docs/100k-apply.md`；未改第七/八轮或其他既有测试。
- 分项提交：
  - `16a11f9ff15ca969899e42f58e1a2ba75130bde9` `test(core-apply): measure legacy removal guard compaction allocations`（先提交语义/前缀/真实 DB 测试与基准、序列化大小测量；未改压缩实现）
  - `30bdfe20bd75ac36842b20ef4ba94a5e5f77860c` `fix(core-apply): share removal guards and attach once per version`（共享保护切片、按版本只附着一次，并补全 upsert/restart 前移后确实需要 guard 的覆盖）
  - 本文件所在文档提交。

## 可达性与测量结论

- **生产提交路径**：当前 `ConfigService.Save` 的 inbound 编辑每次只处理一个 inbound，例如 `addInboundUpsert(inbound.Id, oldTag)` 只产生 1 个 oldTag + 1 个 upsert ID；import 走 `ReloadConfig`，`UpdateInboundsUsers` 走 inbound IDs 而无 removals；普通单次生产 Save 不会形成大量 oldTag 与大量 upsert/restart 的大型单任务乘积。
- **旧布局/直接入口可达性**：但旧版（无 `Parts` 的合并 pending 任务）可因多轮历史保存合并成一个 `Req` 同时带多 oldTag 与多 upsert/restart ID；round7 旧多段持久态、round8 压缩后再压缩（含把 guard 完整列表重新作为 canonical 字段再压缩），以及直接 `RunCoreApplyTx`/批处理调用传入多列表 ID/tag，都让“同一 part 内 tags × upsert/restart IDs”真实可达。本轮按旧布局和直接入口也要安全有界处理，未以“生产单次 Save 碰不到”为由忽略。
- **修复前基准（`tmp/05-apply/round9_bench_before.log`，commit `6c73c17` 代码，`-benchmem -benchtime=100x`，小样递增三档）**：
  - tags8/upserts8/restarts8：`19,440 B/op`，`88 allocs/op`
  - tags32/upserts32/restarts32：`204,619 B/op`，`206 allocs/op`（规模 4 倍、B/op 约 10.5 倍 => 乘积临时分配）
  - tags64/upserts64/restarts64：`784,376 B/op`，`310 allocs/op`（规模再 2 倍、B/op 约 3.8 倍）
  - 对照落盘大小（`round9_tests_before.log`，持久化序列化仅含 pending 任务）：三档 `pendingBytes=724/1968/3632`、整态 `stateBytes=1950/3194/4858`；证明膨胀来自压缩过程中的每 tag 复制完整切片与 normalize 前逐 tag 追加完整 ID 列表，不是落盘协议本身。
- **修复后基准（`tmp/05-apply/round9_bench_after.log`，commit `30bdfe2`，同档小样 `-benchmem -benchtime=500x`）**：
  - tags8/upserts8/restarts8：`8,931 B/op`，`61 allocs/op`（约降 2.2×）
  - tags32/upserts32/restarts32：`49,080 B/op`，`131 allocs/op`（约降 4.2×）
  - tags64/upserts64/restarts64：`93,112 B/op`，`142 allocs/op`（约降 8.4×；32→64 呈约 1.9× 线性，不再随乘积平方增长）
  - 同档 `pendingBytes=724/1968/3632`、`stateBytes=1950/3194/4858` 保持相同线性落盘大小；综合测试中 `pendingBytes` 因不再保留已被新版本覆盖的旧 guard 重复 ID 而小幅下降（synthetic 1308→1288，real DB 754→750），语义字段不变。

## 最小修复设计

- **保护标记共享而非每 tag 复制**：`compactCoreApplyParts` 对同一 part 的普通 oldTag 不再 `append([]uint(nil), req.InboundUpsertIDs...)` 逐 tag 复制；guard 直接引用该 part 归一化后的 `req.InboundUpsertIDs`/`RestartInboundIDs` 切片，同 part 多 tag 共享同一底层数组（O(T) 个 map 头 + 既有 O(N) 字段，额外分配与 T×N 脱钩）。
- **按版本仅附着一次且不重复存储**：重建 parts 时先写入 canonical 最新 `InboundUpsertIDs` 与 `RestartInboundIDs`（将 restart 映射移到 removal 循环之前），再处理 removals；每 `removeVersion` 只检查/附着一次 guard，且仅当该 part 尚无任何真实 upsert/restart 标记时才附着 guard 的完整切片（保留全部真实 ID，不截断、不造假 ID），否则已有真实标记即可阻止旧格式归一化把普通 removal 误升级为显式删除。guard 仅防止 `normalizePendingTaskRequest` 误分类，实际意图始终由 canonical 映射承载；被新版本覆盖的旧 ID 不再因 guard 复制留在旧 part。
- **前缀过滤与重启安全**：guard 版本等于所属 removal 原版本；若旧 part 被 snapshot receipt 前缀覆盖则整段（含 guard）过滤，不会借 guard 重放已覆盖的 restart/upsert。若同一 restart/upsert 的真实最新版本在覆盖点之后，该版本另有 canonical part 保留，行为与原有“按最新必要版本执行一次”一致；普通 oldTag 不会升级为显式删除，显式交叉删除 token 保持最大意图 token。未改 `lifecycleMu`/锁顺序、未引入新表/依赖/另一套动作日志、未改旧任务兼容协议。

## 新增测试（SQLite 与私有 PG17 Unix socket 禁 TCP，真实注册/保存/重开）

- `TestCoreApplyRound9CompactionGuardSemantics`：旧无 `Parts` 大单任务（8 oldTag、8 upsert、4 restart）跨 65 次提交与两轮压缩，含 upsert/restart 子集前移到新版本、oldTag0 与显式 delete 交叉、旧显式 delete tag；验证所有 oldTag 保留在 removals 且普通 oldTag 不升级 delete、显式 token 正确、所有 upsert/restart 保留；快照前缀覆盖 v1/v42/v43/全量时旧动作不泄漏，guard 不重放已覆盖 restart，未被覆盖的新 upsert/restart/identity 保留；`pending=1, parts=6`，落盘有界。
- `TestCoreApplyRound9CompactionGuardAttachedWhenUpsertsMoveForward`：oldTag removals 与 upsert/restart 同处 v1，随后全部 upsert/restart 前移到 v2，v1 part 仅剩普通 removals => 确实触发 guard 附着；验证归一化后 oldTag 不被升级 delete、全部 ID 保留；覆盖 v1 时旧 removal/guard 整段过滤、v2 新意图保留；覆盖 v2 时均清空。
- `TestCoreApplyRound9CompactionSerializedBound`：tags/upserts/restarts 三档 8/32/64 记录 parts/pendingBytes/stateBytes（724/1968/3632、1950/3194/4858），确认落盘随不同意图线性而非乘积。
- `TestCoreApplyRound9GuardRealDBSaveReopen`：真实 SQLite 与 PG17 通过 `RunCoreApplyTx` 注册含多 oldTag、多 upsert/restart、交叉显式删除的首任务与后续子集前移，再提交 63 个 identity 触发两轮压缩；从 DB JSON 重新加载（重开状态）验证 pending=1、parts=3、所有语义字段与 token 保存前后一致；版本前缀过滤掉已覆盖 oldTag/delete、保留前移 upsert 子集与 restart 子集；证明普通 oldTag 未升级 delete。
- `BenchmarkCoreApplyRound9LegacyGuardCompaction`：三档递增基准测量 B/op 与 allocs/op。
- 原有 round7/round8 及其他既有测试未修改断言并保持通过。

## 验证命令、日志与结果

- 日志（`tmp/05-apply/`，不提交，原始日志保留）：
  - `round9_tests_before.log`（修前 SQLite 语义/落盘大小基线；修复前所有测试通过）
  - `round9_bench_before.log`、`round9_bench_after.log`（修前/修后三档基准 B/op、allocs/op）
  - `round9_tests_after.log`（修后 SQLite+私有 PG17 双库 round9 全通过）
  - `round9_race_dual.log`（定向 round7/round8/round9 + 既有 VLESS TCP/smux 生产 lifecycle 接缝双库 `-race`：19 项顶层 PASS、26 子测试 PASS、13 个 postgres 子测试 PASS、0 DATA RACE）
  - `round9_build.log`、`round9_vet.log`、`round9_gofmt.txt`、`round9_diff_check.txt`
- 结果：定向双库 `-race` PASS；`go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check` PASS。按任务要求只跑定向 round7/8/9 与受影响 TCP/smux 接缝，未跑全矩阵。验证用私有 PG17 Unix socket（077、禁 TCP）由本轮创建并在结束后停止；临时 SQLite 均在测试 TempDir。

## 范围边界与未测

- **上界**：guard 共享后压缩临时分配不再随 oldTag 数 × upsert/restart ID 数平方增长；仍随输入不同 oldTag 数、ID 数、版本桶数线性，持久化状态上界沿用轮次八“不同原子意图数/版本桶”结论。旧布局 part 在“全部配对 upsert/restart 已前移到新版本”时会在旧版本 part 保留一份共享 guard 的完整真实 ID 列表用于阻止误升级删除，这是原旧版本意图的线性留存而非每 tag 复制，且被前缀覆盖时整段过滤。
- **未测/未改**：未做大规模真实 100k 并发/P99 压测（基准仅小样 8/32/64 档有界测量）；非 VLESS 协议、06B/09/API、真实 UDP 与全仓集成不变；未改持久化 schema/DTO/依赖；未验证旧 state 文件跨操作系统二进制迁移，只按同 schema JSON 重启重开与旧多段/无 Parts 兼容路径验证。

---

# 第十轮：旧 Save 受管改名/删除路由写保护与 V7.3 名称锁合并

## 合并与提交

- 起点主干 `2154309df5536d3cdb7a5d2c36306d99f655399f` 合入精确 V7.3 第二层 `aa6f74a75654efa5fa9be4a17327518f6dc7a55d`：`git merge-base --all` 唯一为起点；`HEAD..aa6f74a` 文件名去重 203 个、`aa6f74a..HEAD` 0 个、交集为空；`git merge --no-ff --no-edit` 无冲突。合并提交 `d99745ca8ad910b40ac0ffa86099993e8c89196d` 双亲 `2154309... + aa6f74a...`，树为 `8e7855c447cf1c7b6cd2f2f0765948e257c2cafe`；未跟随 integration HEAD，未合其他 SHA。
- 分项提交：
  - `9242d50069297fefa71252384d48964c85129712` `test(core-apply): add red coverage for legacy managed route writes`（新增 `service/core_apply_route_guard_test.go` 红灯测试）
  - `50e07c86acdbca9c2e670df34a808fd545063ff3` `fix(core-apply): guard legacy managed route writes before commit`（仅 `service/config.go` 的 `ConfigService.Save` 内改动、新增 `service/core_route_guard.go`、补测试断言）
  - 本文件所在文档提交。
- 写区仅 `service/config.go` 的 `ConfigService.Save`、新增 `service/core_route_guard.go`、新增 `service/core_apply_route_guard_test.go`、`docs/100k-apply.md`；未改 API 新单客写文件、core、DB、其他写者、旧测试或 integration 文档。

## 修复设计（仅旧 Save clients 分支）

- **实际改名候选判定**：复用事务内已加载、已按稳定 ID 锁定的 `oldClientFP`/`newClientFP`（`clientCoreFingerprint.Name` 为实际存储名称）。`managedRenamedClientHasBinding` 仅收集 `oldRow.Name != newRow.Name` 的候选 ID，按既有分块 helper `GetBindingByClientIDs(tx, normalizeUintList(candidates))` 一次查询候选绑定；不逐行查库、不查全库、不解析全量有效 `route.rules`。普通未绑定改名、受管不改名的凭据/限额/备注/启停、未绑定删除无需 guard、不设 `ReloadConfig`、走原窄路径。
- **删除 changed 语义**：`DeleteClients` 的 `changed` 由 `removeClientRoutes` 与 `cleanupDeletedClientOutbounds` 组成；后者在 removed bindings 非空时即使最终保留 outbound 也总是返回 true，因此 `restartForClients` 已覆盖绑定/生成路由变化。本轮 `del`/`delbulk` 直接复用 `routeChanged = restartForClients`，无绑定/无路由变化不拦；有变化才要求停核 guard 并保留/设置 `ReloadConfig`。`edit` 受管改名有绑定候选时同样设置 `ReloadConfig=true`，并追加既有响应刷新提示 `outbounds`/`config`（与删除 changed 路径一致），使新名称与绑定从同一提交快照生效。
- **停核 guard (`service/core_route_guard.go`)**：新增包内窄 `coreRouteWriteGuard` 与 `tryAcquireCoreRouteWriteGuard()`（与 API 分支的 `clientTryAcquireRouteWriteGuard`/`clientRouteWriteGuard` 命名区分）。在提交前同事务调用：非阻塞 `lifecycleMu.TryLock()`，失败即拒绝；拿到锁后再核实际 `corePtr != nil && corePtr.IsRunning()`（不依赖 maintenance 标志），运行中则释放并拒绝，错误明确提示须停核维护；`nil`/已停核且生命周期稳定才放行。锁按现有顺序只覆盖事务到 commit/rollback，不阻塞等待 DB/coreCommitMu 外的生命周期锁；不持有到 `PublishCoreApply`/`StartCore`。
- **锁生命周期与收尾**：`ConfigService.Save` 在 `tx.Commit` 成功后立即 `routeGuard.release()`，再更新 `LastUpdate`、释放 `coreCommitMu`、Publish 与按既有约定 StartCore（维护不自启；非维护且 core 已停则提交后由原 Save 路径自动 StartCore，从已提交快照启动并 mark applied）。guard defer 注册在 rollback defer 之前：错误/panic 时先 `tx.Rollback()`，再释放 guard；预验失败、commit hook 失败、commit 失败、panic、名称冲突/校验失败均不遗留 lifecycleMu；保留原 RegisterCoreApplyTx 为最后一个 DB 操作及原锁序/名称冲突错误。
- **旧 Save 行为保持**：受管改名/删除路由变化在在线（core running）或 lifecycle 占用时整笔拒绝，不静默 pending 成功；事务回滚业务/绑定/订阅/用量/审计/LastUpdate/版本/pending。停核维护期间合法提交产生带 `ReloadConfig` 的 pending，StartCore 启动后新名称与绑定同快照生效。未修改 Import、ReplaceServers、OutboundService.Save/tag rename、手工 auth_user 规则及 API 新批量路径。

## 新增测试（SQLite + 私有 PG17 UTF8 Unix socket 禁 TCP、真实回环 VLESS TCP/smux）

- `TestCoreApplyRouteGuardOnlineManagedChangesRejected`：真实 Import 建 RG-001→EXIT-RG-A、RG-002→EXIT-RG-B、未绑定 Bob→DIRECT-ECHO 并确认初态；在线单改名/混合数组 `editbulk`（受管改名+未绑定改名）均被拒绝、错误含 core/maintenance、持久化客户端/绑定/订阅/用量/审计/LastUpdate/版本/pending 全量不变且 A/B/Bob 真实出口不变；未绑定在线改名、受管不改名凭据轮换+限额/备注、启停切换、未绑定在线删除均走窄路径成功（reload_config 调用数=0、apply pending=0、绑定/订阅/用量保持、旧凭据真实拒绝/新凭据与原出口生效）。
- `TestCoreApplyRouteGuardOnlineManagedDeletesRejected`：在线单删受管绑定客户与混合 `delbulk`（受管+未绑定）均整笔拒绝，状态与出口完全保持。
- `TestCoreApplyRouteGuardLifecycleBusyAndRollbackRelease`：真实持有 `lifecycleMu` 时受管改名与删除均拒绝且回滚；停核维护下注入 commit hook 失败、panic 两次均回滚且 guard 已释放（后继 `TryLock` 成功）；名称冲突保留原错误且不泄漏锁。
- `TestCoreApplyRouteGuardStoppedMaintenanceRenameDeleteRecreate`：维护停核下真实改名成功、响应含 outbounds/config、pending 请求带 `ReloadConfig`、审计/版本/LastUpdate 推进且绑定/订阅/用量保持；混合数组 `editbulk`（受管+未绑定改名）停核合法；维护关闭后 StartCore 从快照启动新名称仍走 EXIT-RG-A、B/Bob 正常；停核删除受管绑定客户产生带 `ReloadConfig` pending、绑定/outbound/订阅成员/用量清理，重启后旧 UUID 真实拒绝；在线同名重建新 UUID 不继承旧出口（走 DIRECT-ECHO）、旧 UUID 拒绝。
- `TestCoreApplyRouteGuardStoppedNonMaintenanceAutoStarts`：`StopCore()` 非维护场景受管改名被允许，提交后原 Save 自动 StartCore 从已提交快照启动，pending 清空 applied=version，新名称仍走 EXIT-RG-A、B/Bob 正常。
- `TestCoreRouteWriteGuardStableStoppedConditions`：直接验证 nil/未启动 core 且生命周期空闲可取得 guard、guard 实际持有 lifecycleMu 并在 release 后释放、lifecycle 被占时非阻塞拒绝。
- 原有协调/应用/路由测试未改断言并继续通过。

## 验证命令、日志与结果

- 日志（`tmp/05-apply/`，不提交，原始保留）：
  - `round10_red.log`：合并后修前 SQLite+PG17 双库 5 项 10 子项真实失败
  - `round10_green_route.log`：修后 SQLite+PG17 双库 6 项全通过（含 guard 条件单测）
  - `round10_race_dual.log`：定向双库 `-race` 18 项顶层（含新旧协调 8 项、V605 两生命周期、V706B、V2 绑定、route guard 6 项）PASS、0 DATA RACE
  - `round10_service_full_sqlite.log`（SQLite `go test ./service -count=1` PASS）
  - `round10_service_full_pg.log`（私有 PG17 UTF8 Unix socket 禁 TCP `SUI_TEST_PG_DSN=<private> go test ./service -count=1` PASS）
  - `round10_build.log`、`round10_vet.log`、`round10_gofmt.txt`、`round10_diff_check.txt`
- 结果：双库定向 `-race` PASS 0 race；service 整包 SQLite 与 PG17 均 PASS；`go build ./...`、`go vet ./service ./core/...`、`gofmt -l`、`git diff --check` PASS。验证使用本树创建临时 SQLite 与私有 PG17 UTF8 socket（077，禁 TCP），仅 127.0.0.1 随机端口回环 mock exit/echo，无外联与真实凭据；临时 PG17 用后停止。

## 未证边界与遗留风险（不宣称全部线路已安全）

- 本轮仅保护旧 `ConfigService.Save` 的 `clients` edit/editbulk 受管改名与 del/delbulk 路由/绑定变化；未改 Import/Reapply、ReplaceServers、OutboundService.Save（含绑定 outbound tag 改名）、手工 `auth_user` 规则、API 新批量/单客文件，后续需继续按路由安全审计处理。普通未绑定客户改名若被手工 `auth_user` 路由引用仍不在本轮 GetBindingByClientIDs 判定范围（未解析全量有效路由，以避免本轮禁止的全量解析与误拦）；停核/重建覆盖的同类残留规则与 06 尾量结清仍未完成。
- 测试使用真实 Import 建绑定、真实 Save/Start 与 VLESS TCP/smux 回环；未跑前端/浏览器、真实外网、其他协议握手与 50k/100k 压测；未改变 05 全核 reload 对旧连接关闭与 06 尾量的既有边界。

## 第十轮补证：拒绝探针、原长流与提交前持锁实证

- 追加提交（起点 `1391e6a811a5524f1d7447e06a18c59ba23c7e00`）：
  - `ae75ca94b62601b5ef025eca6e02d1e3287ec511` `test(core-apply): harden route rejection probes and guard evidence`
  - `c24cb6188527e41f9877f6a090f5d67814698544` `refactor(core-apply): remove redundant legacy route refresh branch`（独立提交；删除互斥 clients 分支间无用的 `routeRefreshAdded`，删除响应顺序与重复 `ReloadConfig` 赋值行为不变）
  - 本文件所在文档提交。
- **旧凭据拒绝探针不再用 `tryOpenSocks` 的任意错误当拒绝**：新增测试内 `routeGuardCheckRejected` 逐步骤校验：本地 SOCKS 监听必须真实 dial 成功并完成无认证 greeting（回包必须 `05 00`），再发目标 IPv4 CONNECT；本地 dial 失败、greeting 超时/协议错误、写入失败、尾部读取失败等全部作为测试错误失败，绝不当作“旧凭据拒绝”。只有 CONNECT 明确非零拒绝状态或目标连接后非超时 EOF/reset/broken pipe 才算拒绝；若 CONNECT 成功并写出有效流后读到任何字节立即判定旧凭据仍被接受而失败。
- **同端口同目标同轮成功对照**：`routeGuardAssertRejectedWithControls` 在每次旧凭据拒绝后，立即在同一 inbound 端口与同一 `echoPort` 目标用法定凭据探测并校验标记（`EXIT-RG-A`/`EXIT-RG-B`/`DIRECT-ECHO`）；同时保留原初始 A/B/Bob 探测与状态/审计/版本/pending/业务快照校验。双库 `-race` 真实日志显示旧凭据拒绝证据均为 `non-timeout stream close after target connect: EOF` 或 `connection reset by peer`（无 timeout 充当拒绝）；停核删除后旧 UUID 拒绝为 reset/EOF，重建后同名新 UUID 走 `DIRECT-ECHO`。
- **负对照**：`TestCoreApplyRouteGuardRejectionProbeNegativeControls` 用有界本地回环验证关闭端口 dial 失败、畸形 greeting 协议错误、以及仅 80ms deadline 的本地 SOCKS 超时均返回 probe error 而 `rejected=false`；日志明确记录 `timeoutErr=... i/o timeout`，证明本地超时不会被误判为旧凭据拒绝。
- **真实原 Box/长流观察**：改名为在拒绝前建立一条真实持续回环上行的未绑定 Bob 长流（`iv306aStartEcho` 多行回显，经本机 VLESS TCP/smux + DIRECT 路由），并在每次在线受管改名/混合 editbulk/删除/混合 delbulk/lifecycle 忙拒绝前后对同一连接做真实读写（`bob-long-*`），同时断言 `corePtr.GetInstance()` 原 Box 指针未变；改名/删除未重启 Box，Bob 原长流与 fresh Bob 均继续正常。既有 A/B 回环 mock 为单次应答后关闭，无法保持跨拒绝 A 长流；故按任务允许的边界只证明原 Box 未变、Bob 原长流保活及 A/B 法证新连接仍返回原 A/B 标记，不声称验证了 A/B 服务端长流复用。
- **提交前守卫持锁与 hook 清理**：受控 `coreApplyCommitHook`/panic hook 内直接调用 `lifecycleMu.TryLock()`，确认返回 false（守卫在提交前仍持有 lifecycleMu），并记录原始注入错误经 Save 返回调用者（`errors.Is` 命中）及 panic hook 命中位；失败/panic 后回滚并验证 `lifecycleMu.TryLock()` 可重新获得；`routeGuardSetup` 注册 cleanup 清理 `coreApplyCommitHook`/`coreApplyApplyHook`，即使测试失败也不遗留全局 hook。
- 验证日志（`tmp/05-apply/`）：`round10_supp_race_dual.log`（SQLite + 私有 PG17 UTF8 socket 禁 TCP `-race`：9 个顶层 PASS，含 7 项 route guard/负对照与 2 项原 V605 回归，0 DATA RACE；保留上述真实拒绝/对照/Bob 原长流/hook 持锁/负对照日志）；`round10_supp_build.log`、`round10_supp_vet.log`、`round10_supp_gofmt.txt`、`round10_supp_diff_check.txt` 均 PASS。临时 PG17 用后停止。未改其他文件或旧测试断言；未证边界仍为 Import/ReplaceServers/绑定 outbound tag、手工规则、新 API 批量与 06 尾量/其他协议，且 A/B 单次 mock 不支持原长流验证。

---

# 第十一轮：旧 Save 受管出站变更保护、精确配置无变化写入与夹具回归

## 起点与提交

- 起点：`2b531482af59151ac67ba6f02f07d2ded1110246`（干净，不合其他 SHA）。写区为 `service/outbounds.go`、`service/config.go` 的 `ConfigService.Save`、`service/core_route_guard.go`、`service/core_apply.go`（仅 `coreApplyPlan` 瞬态 `routeWrite` 标志/窄方法）、`service/egress_bindings.go`（仅复用单项绑定校验结果）、新增 `service/core_apply_route_outbound_test.go`、`docs/100k-apply.md`；另按协调者特批仅最小修改两项旧测试夹具（单独提交，见下）。
- 分项提交：
  - `827ddfc28ff487236eb1bf9640a0988f5396642b` `test(core-apply): add red coverage for managed outbound route changes`
  - `851c6b6453799358556bcbc52593fdc99fa1a4c9` `fix(core-apply): guard managed outbound edits and replacements`
  - `f66b69bdc5147af746f1b7cfeb76c0cd7bd6f208` `test(core-apply): reproduce exact integer outbound no-op precision loss`
  - `35e73601f4f3014804e5f75950821500821329ab` `fix(core-apply): preserve exact outbound options on no-op saves`
  - `6b59021fe1d0e9520ba851e6d2313b135315e291` `test(core-apply): align two binding fixtures with managed route guard`（特批旧夹具最小修正）
  - 本文件所在文档提交。

## 生产行为与修复设计

- **受管出站判定与无变化写入**：`OutboundService.Save` 通过 `validateManagedOutboundChangeStatus` 复用单项 `isBoundOutbound` 结果；`outboundEffectiveChanged` 按精确 options 语义比较类型/tag/options，键序、空白和嵌套对象顺序差异不视为变更；空 `username`/`password` 与缺省等价、`tls.enabled=false` 按既有 `MarshalJSON` 有效配置省略；有意义的零值与其它非拨号 metadata 完整保留。受管 edit 若无实际有效配置变化：不设置 `routeWrite`/不登记 outbound upsert/不触发 reload 或 guard，在线成功且不拆正在使用的出站/长流，同时保留原 `tx.Save`、审计、Saved/错误契约。
- **真实受管出站变化**：`ConfigService.Save("outbounds","edit")` 真正改变绑定 outbound 的 tag、类型或 options（影响拨号）时，`OutboundService.Save` 设置事务内瞬态 `plan.routeWrite`；`ConfigService.Save` 设置 `ReloadConfig=true`，在提交前调用 `tryAcquireCoreRouteWriteGuard`（并发/运行中整笔拒绝，错误明确要求停核维护），guard 覆盖 audit、RegisterCoreApplyTx、commit hook 与 commit/rollback，并在 commit 后、PublishCoreApply/StartCore 之前释放。普通未绑定 edit 仍走原在线窄路径（仅 outbound upsert，无 reload/guard）；现有禁止 bound 改 direct/block、manual 引用/default 校验、删除限制不变。
- **ReplaceServers 同 tag 变更**：callback 内按目标计算规范化后的精确 options，仅对实际发生变化的项执行 UPDATE 并收集 changedIDs；循环后用 `boundOutboundIDs` 对 changedIDs 做分块稳定 outbound ID 绑定查询（不为 N 个目标逐条查绑定）。任一 changed 目标为受管绑定时，在 audit/Register 之前取得 `tryAcquireCoreRouteWriteGuard`，请求 `ReloadConfig=true` 且仅保留 changedIDs 的 `OutboundUpsertIDs`；混合批含“受管无变化 + 未绑定实际变化”只 upsert 未绑定项且无需 guard/reload；全部相同/空凭据等价时无 core ops。外层 `defer` 在异常/panic 时保证释放，正常提交返回后先释放 guard 再执行原结果判断与 Publish；未复制事务或全局锁。`Saved=len(items)`、审计摘要（count/tags）、错误与 Warning/Applied 契约保留。
- **精确数值持久化（不改 model）**：发现 `database/model/outbounds.go` 的 `UnmarshalJSON` 使用 float64 map，导致即使比较为 no-op，后续 `tx.Save` 也会把 `9007199254740993` 落成 `9007199254740992`。在不改 model 的前提下，`OutboundService.Save` 从原始请求用 `map[string]json.RawMessage` 提取 exact options 并赋给持久化对象，使比较对象与最终落库完全一致；`OutboundService.ReplaceServers` 继续对 RawMessage 做精确替换。比较器改用 RawMessage/`UseNumber` 递归语义比较（不引入 math/big、不做指数展开或整棵通用 JSON 深拷贝；数值按原始词法精确比较，不把 1 与 1e0 强行等价），保留零值/非拨号 metadata。受管无变化大整数回写、混合 Replace、空凭据等价均有双库测试。
- **旧夹具契约冲突与最小修正**：原两项旧测试要求在线/持锁时成功改受管绑定 outbound，与新安全拒绝冲突，原双库证据保留在 `tmp/05-apply/round11_old_conflict.log`。按协调者裁决特批单独提交最小夹具修正：
  - `TestBindingRenameReplaceDeleteAndManualPreservation`：断言 owned core 已真实运行；用完全相同请求断言运行中被 `core maintenance` 错误拒绝；由测试所有者调用正常 `StopCore` 并检查无错误且已停；随后原参数重试并保留全部原成功/地址/手工规则断言；不清冷却、不置空 `corePtr`、不强设维护。
  - `TestIntegrationV2ManagedEgressLifecycle`：检查 `coreA.Stop` 无错误；保留持有 lifecycleMu 时同一请求明确 `lifecycle is busy` 拒绝并核 outbound 端口未变；仅在原合法 ReplaceServers 调用外套局部闭包临时 `lifecycleMu.Unlock()` 并立即 `defer lifecycleMu.Lock()`；不改 `iv2Setup`/其他测试；`coreB` 真实启动后 A/C 出口及原断言保留。
- **生产直接写者核对**：生产 `OutboundService.Save` 仅由 `ConfigService.Save` 带 plan 调用，`ReplaceServers` 走自身 `RunCoreApplyTxWithRequest`；未发现生产 `plan=nil` 直接写者；`plan=nil` 仅既有直接测试调用，保持兼容。Import/Reapply、手工 auth_user 规则及新 API 写者不在本轮写区。

## 新增测试与双库证据

- `TestCoreApplyRouteOutboundOnlineManagedTagRenameRejected`：真实回环持久 A/B/C 出口 + Import 绑定 + Bob 长流；在线改受管 tag 整笔拒绝、Box/状态/审计/LastUpdate/版本/pending/绑定不变，A/B/Bob 既有长流与 fresh 探测仍走原出口。
- `TestCoreApplyRouteOutboundOnlineManagedReplaceRejected`：在线混合批（受管 B 换 C + 未绑定 manual 实际变更）整笔拒绝，无部分写；B 与 Bob 原长流、fresh A/B/Bob 保持；错误明确。
- `TestCoreApplyRouteOutboundNoOpAndMixedUnboundOnline`：受管 edit 同有效配置（反序键+空白/嵌套键序）、受管同参数 Replace、未绑定缺省/空凭据 Replace 均成功且 0 core apply（不拆在用的 A 长流）；混合“受管相同 + 未绑定实际改”仅 upsert 未绑定项；未绑定实际 edit 在线窄路径成功；Bob 长流/A/B/Bob 出口与绑定/审计/版本保持。
- `TestCoreApplyRouteOutboundLifecycleBusyAndStoppedReplace`：在线 + 占锁忙时混合 Replace 拒绝且无部分写；停核维护下占锁 Replace/edit 均拒绝；合法停核维护混合 Replace 提交并带 `ReloadConfig`/准确 changed upserts/审计/版本/pending，维护关闭后 StartCore 从快照启动，B→EXIT-RG-C、A→A、Bob→DIRECT，旧长流关闭，新 Bob 长流正常，C 命中增长。
- `TestCoreApplyRouteOutboundStoppedManagedTagRename`：停核维护下受管 tag 改名成功，绑定/稳定 ID 保留，`ReloadConfig` + UpsertID + 旧 tag Removal 准确，effective config/审计/LastUpdate/版本/pending 正确；重启后新 tag 下 A→EXIT-RG-A、B/Bob 正常，旧长流关闭、旧 tag 不存在。
- `TestCoreApplyRouteOutboundExactNumericNoOpPreservesPersistedOptions`：受管目标预置精确大整数 `9007199254740993` 与非拨号 metadata，原始精确整数格式/键序变化回写在线 no-op 成功且无 guard/reload/upsert，持久 options 仍为 `9007199254740993` 且 metadata/审计/LastUpdate/绑定/A 长流保持。
- `TestCoreApplyRouteOutboundFailureRollbackAndRelease`：停核下 Replace/outbound edit 的 commit hook 失败与 panic 均在 hook 内验证 lifecycleMu 已持有、返回原错误或恢复 panic、整笔回滚且锁释放；既有 Replace validation 错误契约与无泄漏保持。
- **红灯证据**：
  - `tmp/05-apply/round11_red.log`（精确 `827ddfc` 归档，SQLite+PG17 UTF8 双库 6 项 12 子项失败）：在线受管 tag 改名成功导致 fresh A EOF（DB 已新 tag、旧 A 长流仍接旧出口），在线混合 Replace 成功导致 fresh B 改走 EXIT-RG-C（既有 B 流仍在 B），同有效配置仍触发 outbound_upsert，忙 Replace 提交 pending 且旧核仍 B（DB 已 C），停核 tag 改名 pending 缺 ReloadConfig，失败 hook 内锁未持有（lockFree=true）。
  - `tmp/05-apply/round11_precision_red.log`（精确 `f66b69b`，SQLite+PG17 双库）：大整数无变化回写后持久 options 从 `9007199254740993` 被舍入为 `9007199254740992`。
  - `tmp/05-apply/round11_old_conflict.log`（`851c6b6`，双库原始冲突）：两项旧夹具在运行/占锁下期望 ReplaceServers 成功而被新 guard 拒绝。
- **绿灯与回归**：
  - `tmp/05-apply/round11_green_new_dual.log`：新组 6 项 + 旧 route guard 7 项双库全通过（含真实长流/标记出口/凭证与状态断言）。
  - `tmp/05-apply/round11_race_dual_x2.log`：SQLite+私有 PG17 UTF8 socket 禁 TCP 同进程 `-race -count=2`，23 个顶层测试 ×2（含新组 7 项、旧 route guard 7 项、`TestCoreApplyReplaceServersUnifiedTransaction`、`TestBindingRenameReplaceDeleteAndManualPreservation`、`TestBindingSurvivesOutboundTagRename`、`TestIntegrationV2ManagedEgressLifecycle`、`TestCoreApplySQLScopeEvidenceAndChunking`、Replace/ManagedOutbound 旧回归）共 46 PASS、0 DATA RACE；跨两轮及组合验证无 lifecycleMu 泄漏，夹具修正后仅合法停核写改变数据。
  - `tmp/05-apply/round11_build.log`、`round11_vet.log`、`round11_gofmt.txt`、`round11_diff_check.txt` 均通过。临时 PG17 用后停止。

## 跨 API 并发次序、已证/未证与边界

- **实际次序记录**：
  - 旧 `ConfigService.Save("outbounds","edit")`：`coreCommitMu` → 开启事务 → 普通读取 outbound（无 `FOR UPDATE`）→ 校验并包含一次性绑定检查/有效配置比较 → 修改 outbound 行（取得行写锁）→ 若受管实际变化 `tryAcquireCoreRouteWriteGuard`（lifecycleMu.TryLock + 实际核运行判断）→ audit → `RegisterCoreApplyTx`/05 状态锁 → commit hook → commit → 释放 guard → Publish/Start。
  - `OutboundService.ReplaceServers`：`RunCoreApplyTxWithRequest` 取 `coreCommitMu` 开事务 → 逐目标普通读取并 UPDATE changed 行（先拿行锁）→ 循环后按 changed outbound 稳定 ID 批量查绑定 → 有受管变化才取 guard → audit → Register/05 状态锁 → commit hook → commit → 外层释放 guard → Publish。
- **已证**：顺序/在线/忙拒绝、停核合法提交与快照启动、回滚/panic/锁释放、无变化不拆出站、大整数精确落库、旧夹具修正后同进程双库 race 两轮无泄漏。
- **未证/未解决（不得宣称安全）**：跨 API 并发窗口尚未在本轮解决。当前合并树（`aa6f74a`）API 文件没有已验新分支的 route guard/05 停核绑定链；即使后续 API 使用 lifecycleMu，旧 Save 在绑定检查为未绑定时不会取得 guard，若 API 随后停核绑定并重启、旧事务才提交，旧事务可把新绑定的 outbound 当作未绑定走窄路径/无 ReloadConfig；另旧实现与未来 API 的行锁/名称锁顺序若不一致仍有窗口（Save 先检查绑定后 UPDATE；ReplaceServers 先 UPDATE 后查绑定，两者不等价）。需后续授权合精确 API 后按共同协议解决：客户端行/名称锁 → 实际出站稳定 ID 升序行锁 → 锁内复验绑定与目标 → 必要时 `lifecycleMu.TryLock` → 05 版本锁，且不得持 DB 锁阻塞等 lifecycleMu。本轮未单边改 API 或锁协议。
- 仍未改/待后续：Import/Reapply、手工 `auth_user` 规则、新 API 单客/批量写入；06B 停核尾量结清；非受管 outbound 的其它旧 SQL 范围回归仅跑既有 `TestCoreApplySQLScopeEvidenceAndChunking` 与本轮相关测试，未跑容量矩阵/真实外网/其他协议。

---

# 第十二轮：跨 API 未绑定出站并发取证与出站比较器收敛

## 合并与提交

- 起点 `42cd8f4c4a2523ea67159a042fc9c8abdb9b51d3`，精确合入 `a5ad125dabba5734d2e236c0337c2d20e97d2d91`（V7.3/API 应用接线）：`git merge-base --all` 唯一起点 `2b531482af59151ac67ba6f02f07d2ded1110246`；双边 `--no-merges --name-only` 去空去重为 5/9 文件且交集空；`git merge --no-ff --no-edit` 无冲突。合并提交 `529f66f39e3ee2d48f746bec7d885c4d823ca54c` 双亲为两个精确 SHA，树 `3b35df9adca0b51f6468ff86b3f04b139da2d735`；逐文件核对 API 单侧 5 blob 与 `a5ad125` 一致、apply 单侧 9 blob 与 `42cd8f4` 一致，无额外单侧改动。
- 合后验证：`tmp/05-apply/round12_postmerge_target.log`（双库 `-race` 14 项：7 项 `TestCoreApplyRouteOutbound*` + 7 项 `TestClientResourceApply*`，全 PASS 0 DATA RACE；无业务红灯）。
- 本轮提交：
  - `58ce70a2d8ac6af516321894ddc21d5e1fb8c418` `fix(core-apply): converge outbound option semantic comparison`（比较器收敛 + 扩展 `service/core_apply_route_outbound_test.go`）
  - `6dd28f5d57df2da6867c68874c964c0314daa55f` `refactor(core-apply): drop unused ReplaceServers updatedIDs placeholder`
  - 本文件所在文档提交。
- 正式树仅改 `service/core_route_guard.go` 比较器、`service/outbounds.go` Replace 比较传入 type 与删除 `updatedIDs` 占位、`service/core_apply_route_outbound_test.go`、`docs/100k-apply.md`；未改 API、全局锁或其他生产写者；合并与其它生产文件未动。

## 比较器收敛与精确落库

- **每侧一次 UseNumber 解码**：移除 `rawJSONSemanticEqual` 逐层 RawMessage 反序列化/重复遍历与 `math/big.Rat` 指数展开；`decodeOutboundOptionsObject` 两侧各用一次 `json.Decoder.UseNumber()` 解为对象并校验完整输入（拒绝 trailing JSON、非对象与非法 options；空/`null` options 安全归一为空对象，不 panic 写入）。归一后直接用 `reflect.DeepEqual` 比较嵌套对象与有序数组；数值按 `json.Number` 原词法精确比较（保留 `9007199254740993` 原值，数值变化可检出；不把 `1`/`1e0` 强当等价）。
- **按实际有效语义归一**：
  - 空 `username`/`password` 等价缺省仅用于 `socks`/`http`（与ReplaceServers 既有空认证删除契约一致）；其他协议空认证字段不归一，非空变化、false、0、数组顺序、嵌套对象变化均判真实变化。
  - TLS 与 `model.Outbound.MarshalJSON` 对齐：`tls` 为对象或 JSON null 时，只有 `enabled` 为布尔 true 才保留在有效配置；缺少 `enabled`、显式 false、null 均按有效配置省略比较；禁用/缺失 enabled 的 TLS 元数据仍按 raw options 精确落库且可编辑（不丢 metadata）。
- **原始精确 options 落库**：沿用 `outboundRequestExactOptionsJSON` 从原始请求 `map[string]json.RawMessage` 提取 exact options 赋给持久化对象（不改 `database/model`），比较对象与最终落库一致；`ReplaceServers` 保留 RawMessage 精确替换。
- **新增/扩展测试**（双库真实 Save/Replace 不止 helper）：
  - `TestCoreApplyRouteOutboundExactNumericNoOpPreservesPersistedOptions`：预置受管目标 `9007199254740993`、嵌套对象/有序数组/false/0/禁用 TLS 元数据；反序键/空白/嵌套键序同有效配置在线 no-op 成功且 0 core apply，持久 options 整数精确、metadata/TLS 保留；修改禁用 TLS 元数据仍在线 no-op 成功且落库；数值 `9007199254740992`、数组重排、false→true、0→0.0 四种真实变化均被在线拒绝且状态/DB 不变。
  - `TestCoreApplyRouteOutboundOnlineSameTagTargetAndAuthRejected`：相同 tag 的 Save 单独改目标、单独改认证，以及 ReplaceServers 单独改目标、单独改认证，在线双库全部明确维护拒绝、无部分写、长流 A/B/Bob 保留。
- 验证日志：`tmp/05-apply/round12_final_race_dual.log`（SQLite+私有 PG17 UTF8 socket 禁 TCP，`-race` 15 项新组+ClientResourceApply 全 PASS 0 DATA RACE）；`round12_build.log`、`round12_vet.log`、`round12_gofmt.txt`、`round12_diff_check.txt` 均通过；按任务未跑整包/02A 固定端口/容量矩阵，临时 PG17 用后停止。

## 跨 API 未绑定出站并发最小证明（私有归档 `tmp/05-apply/round12-proof/`）

- 证据文件：`commands.txt`、`proof.diff`（仅归档钩子/测试 diff，正式树无生产钩子）、`proof_run.log`（真实 PG 输出）、`conclusion.md`。精确归档起点 `529f66f`；私有 PG17 UTF8 socket 禁 TCP；屏障使用通道，无 sleep；四组归档屏障位于旧 Save 绑定检查后 UPDATE 前、旧 Replace UPDATE+未绑定查询后注册前、API 绑定目标校验后、公共 StartCore `corePtr.Start` 后。所有场景均先释放屏障并收齐 goroutine 再验证串行结果。
- **已证实窗口 1（旧 Save + API Create）**：旧 Save 暂停于 `outbounds.go` 绑定检查 unbound 之后、UPDATE 之前（PG pid 9685 `idle in transaction`，`pg_blocking_pids` 空，旧事务持 `coreCommitMu`）；DB binding=0。API `CreateClient`（pid 9686 active，blockers 空）在 core 正常 `StopCore` 停核状态下成功 Commit，Apply pending v6、binding=1，API 看到仍为旧 tag（旧事务未提交）。公共 `StartCore` 在旧事务未释放时成功 `corePtr.Start` 出新 Box，但调用未返回（不是 PG 锁，而是阻塞在 mark-applied 的 Go `coreCommitMu`，旧 Save 持有）。释放旧 Save 屏障后：旧 Save 提交 tag 改名 v7（无 guard），StartCore 获得 `coreCommitMu` 后 mark v6 并在同次 start drain 热应用 v7（`applyHookKinds=outbound_remove:1/outbound_upsert:2`，**无 reload_config**）；最终 DB v7/applied7/pending0、tag=new、binding=1。数据面：既有新客户长流保持 EXIT-RG-C、Bob 长流 DIRECT，但新客户 fresh 连接 EOF（旧路由 tag 被热移除），证实旧未绑定检查后可越过 guard 且无 ReloadConfig。
- **已证实窗口 2（旧 Replace + API Patch）**：旧 `ReplaceServers` 暂停于 UPDATE 完成（旧事务持 outbound 行写锁）且批量绑定查询为 unbound 后、05 注册前（pid 9689 `idle in transaction`，blockers 空；外部 committed 仍旧目标 A）。API `PatchClient`（pid 9690 active）在 core 停核下成功 Commit，Apply pending v7、binding=1，读到已提交旧 options A（MVCC 不阻塞旧未提交 UPDATE）。公共 `StartCore` 同样启动新 Box 后停等 `coreCommitMu`。释放后旧 Replace 提交端口 C/v8（无 ReloadConfig，`applyHookKinds=inbound_users:1/outbound_upsert:2/revoke_invalid_auth:1`），StartCore mark v7 后 drain 热应用 v8；最终 DB v8/applied8/pending0、port=C、binding=1。数据面：新连接走 EXIT-RG-C，之前建立的旧长流仍走 EXIT-RG-A，Bob 保持 DIRECT。证实 Replace 先 UPDATE 后查绑定与 Save 不同，但同样可被 API 绑定越过；不可将两者视为同一已证顺序。
- **已证实窗口 3（反向：API 预检后旧写改 direct）**：维护停核（避免旧 Save 提交后自动 StartCore 绕过 guard）下，API `PatchClient` 通过 `validateClientOutboundAssignment` 后暂停（pid 9693 idle in transaction，blockers 空，outbound unbound/socks）。旧未绑定 `ConfigService.Save("outbounds","edit")` 将同 outbound 类型改为 `direct` 并提交（无 guard/ReloadConfig；维护阻止自动启动）。API 恢复后仍写 binding 并仅按 ID/tag 读取，routeChanged 时稳定停核放行 guard，成功 Commit Apply pending v8、binding=1 指向 type=direct outbound（`PROVEN_REVERSE_ILLEGAL_BINDING`）——预检未在写锁内复验，反向窗口真实存在。
- **反向删除安全分支**：API 预检暂停后旧 Save 删除同一未绑定 outbound；API 恢复写 binding 失败（入口错误映射为 `outbound is already exclusively bound to another client`），事务回滚，最终 binding=0、无孤儿绑定（`SAFE_NO_ORPHAN_BINDING`）。只证明该路径失败安全，不能外推改类型/改目标也安全。
- **实际等待者/锁**：旧事务与 API 暂停事务均为应用屏障等待，`pg_blocking_pids` 为空；API Create/Patch 的 Commit 未被旧事务 PG 行锁阻塞；公共 StartCore 的未返回是 Go `coreCommitMu`（旧 Save/Replace 持锁到提交），不是 PG 锁，且释放旧屏障后所有 goroutine 均收齐并完成。旧 Create/Patch 成功提交不代表公共生命周期调用能在旧事务释放前完成；Box 可先启动，但 StartCore 的 mark/drain 需等 `coreCommitMu`。

## 最小共同锁序与可分配文件（本轮不改 API/全局锁）

- 当前已证顺序：API Create/Patch 先 client/name 锁后普通读 outbound 验证、写 binding，之后才 route guard；旧 Save 先普通读/绑定校验后 UPDATE 再可选 guard；旧 Replace 先 UPDATE 行锁后批量查绑定再可选 guard。旧 delete client/outbound、Batch、Import 等静态存在类似无共同出站行锁窗口，本轮未逐一动态证明。
- 建议后续独立轮次授权精确 API 后统一最小协议：客户端稳定行锁（升序）/名称锁 → 实际 outbound 稳定 ID 升序 `FOR UPDATE` 行锁（批量按 ID 去重排序一次获取）→ 行锁内重新读取并复验绑定/类型/tag/options/manual/default → 需要时非阻塞 `lifecycleMu.TryLock`（禁止持 DB 锁阻塞等 lifecycle）→ 05 状态/版本锁 → 审计/提交；释放逆序，失败回滚释放。覆盖 Create/Patch/Delete/ClientAction/ClientBatch、旧 outbound edit/Replace/旧删客户/旧删出站、Import/Reapply。
- 可分配文件（后续授权）：API 侧 `service/client_resource_write.go`、`service/client_resource_apply.go`、`service/client_resource_batch.go` 及 API 测试；05 侧 `service/outbounds.go`、`service/config.go`、`service/core_route_guard.go`（可放共用 outbound 行锁/复验 helper 或新增窄文件）；Import 侧 `service/import_nodes.go`（必要时共享 helper 在 `service/egress_bindings.go`）；集成/文档各自更新。
- 未解决前不得上线；本轮仅取证与比较器/夹具测试收敛，未改变 API、全局锁或任何生产写者的跨写者次序。SQLite 原生单写锁未绕过；证明仅覆盖 PG17 真实路径及私有归档屏障。

---

# 第十三轮：旧出站写者/删除路径统一稳定 ID 行锁

## 起点与提交

- 起点：`4b3790e7cd00e389f81be0b379f02de26bb8c5ac`（干净，不合其他 SHA）。
- 本轮提交：
  - `3b4a206ca3ffb48fed2a7d7509cd440a73ac1aab` `fix(core-apply): unify legacy outbound row locks and deletion paths`（实现与新增测试）
  - 本文件所在文档提交。
- 写区仅 `service/outbound_route_lock.go`（新增允许的窄助手）、`service/outbounds.go`、`service/egress_bindings.go`、`service/core_apply_route_outbound_lock_test.go`（允许的 `core_apply_route_outbound*_test.go`）、`docs/100k-apply.md`；未改旧测试断言、API 侧文件、05 应用协议、Import/model/core/其他模块或锁顺序常量。

## 实现设计

- **统一行锁助手（`service/outbound_route_lock.go`）**：
  - `lockOutboundRowsByIDsTx` 先 `normalizeUintList` 去重并全局升序，按既有 `chunkUintIDs` 分块；PostgreSQL 每块 `WHERE id IN ? ORDER BY id ASC FOR UPDATE`（并 `clause.Locking{Strength:"UPDATE"}`），SQLite 不加锁语句、沿用事务立即写/单写锁。
  - `lockOutboundByIDTx` / `lockOutboundByTagTx` 单行使用 `ORDER BY id ASC ... FOR UPDATE`（PostgreSQL）；`loadOutboundsByTagsTx` 分块按 tag 普通读取用于加锁前定位稳定 ID，`chunkStringIDs` 复用 `dataQueryChunk`。
  - 不引入全表锁、全局串行锁或新表；`coreCommitMu` 事务与提交边界、`lifecycleMu.TryLock` 仅真实受管变化仍 defer 至提交/回滚后释放、05 `RegisterCoreApplyTx` 仍为事务内最后 DB 操作。
- **`OutboundService.Save`**：
  - `edit`：先 `lockOutboundByIDTx` 取锁内最新行，再校验 tag 唯一冲突、受管类型/改名/绑定、隐式 default 与精确 options 差异；`oldTag`/绑定判定/写入均基于锁内行，后续错误/计划/审计保持原契约。
  - `del`：先 `lockOutboundByTagTx` 锁内定位；未找到直接 no-op 返回，不再在“查不到”后盲发 `DELETE WHERE tag=?`，也不登记删除计划；找到后锁内重核绑定/default，只为真实存在行设置 `existing.Tag` 删除计划、清理该 ID 绑定，再以 `WHERE id=? AND tag=?` 删除并校验 `RowsAffected == 1`，拒绝复活/误删同 tag 新行。受管绑定删除原错误文案保留。
- **`OutboundService.ReplaceServers`**：
  - 结构校验先扫描并保留原始输入顺序首个错误索引；汇总此前有效目标 tag 后一次 `loadOutboundsByTagsTx` 解析稳定 ID（不按每项 SELECT 查库），再对全部候选 ID 做全局去重升序分块 `FOR UPDATE` 行锁（含 `id IN (...) ORDER BY id ASC FOR UPDATE`）。
  - 锁后逐项按原输入顺序重核：锁内行必须存在且 `row.Tag == requestedTag`（等锁期间被删除、改名或删除后同名新 ID 均返回原 `record not found` 错误，不写任何行），再校验 socks/http 支持类型、options 解析与精确比较器 `outboundOptionsChanged`。
  - 所有验证/差异/批量 `boundOutboundIDs`/受管 route guard 均在写前完成；仅真正 changed 项按 `WHERE id=? AND tag=?` 更新并校验 `RowsAffected==1`；保留 `Saved=len(items)`、审计摘要、输入顺序错误、精确数值/凭据语义与 `ReloadConfig`/changed upsert 契约，且不再改写调用方 `items` 切片。
- **`deleteBindingsForClients`（旧客户删除/旧生成路由共用路径）**：
  - 在调用方已持客户行/名称锁下，分块加载目标客户绑定与姓名；`legacyClientRouteOutboundTagsTx` 镜像 `removeClientRoutes` 的安全规则判定（仅所有 `auth_user` 都在删除集合、非 logical/invert 的简单规则；排除仍被保留规则引用或 `route.final` 的 tag），收集绑定 outbound ID 与旧生成路由候选 outbound ID。
  - 合并去重升序加锁全部相关 outbound 行；锁后重读客户绑定集合，若等锁期间绑定变化则返回 `client egress bindings changed during client deletion` 并整笔回滚，不先删绑定；同时重新读取旧路由候选 tag/行并核对锁内 ID/tag，若等锁期间被改名、删除、同名新 ID 替换或候选规则变化则返回 `outbound ... changed during client deletion` 回滚，不按旧快照继续删。
  - 完成重核后才分块删除绑定；后续 `removeClientRoutes`/`cleanupDeletedClientOutbounds` 使用已持锁的旧路由/绑定 outbound 行并保持原共享/默认/引用保留与 `restartForClients` changed 语义。未改 `service/client.go`。

## 新增测试（私有 PG17 UTF8 Unix socket 禁 TCP + SQLite 定向回归）

- `TestOutboundRowLockWaitsAndSeesCommittedBinding`：独立 PG 事务真实 `FOR UPDATE` 持未绑定 outbound 行并取 `pg_backend_pid()`；真实 `ConfigService.Save outbounds edit/del` 与 `ReplaceServers` 在 `pg_stat_activity` 中等待，`pg_blocking_pids` 指向 holder PID，日志记录双方 PID、`wait_event_type=Lock`、SQL 含 `SELECT ... FROM "outbounds" ... ORDER BY id ASC ... FOR UPDATE`；holder 在持锁事务内插入独占绑定并提交后，edit/Replace 以受管维护拒绝、del 以独占绑定错误拒绝，无 outbound/tag/options/审计/版本/pending/Box 残留变化，绑定保留且无第二次写入。
- `TestOutboundRowLockReplaceSortedAndRevalidatesStaleTarget`：
  - `global-id-lock-order`：两个目标按反序传入，holder 锁低 ID 行；`ReplaceServers` 只阻塞在低 ID，`NOWAIT` 探查高 ID 与无关 outbound 均成功（证明未提前锁高 ID/未扩大无关锁），释放后两项均更新且审计/版本推进。
  - `renamed-while-waiting` / `deleted-and-recreated-same-tag`：等锁期间 holder 改名旧行或删除并插入同名新 ID 行，Replace 醒后返回 `record not found`，不写任何行、不改审计/版本/pending、不碰新行。
- `TestDeleteClientsLocksOutboundRowsInOrder`：真实 `ConfigService.Save clients delbulk`（反序客户 ID）在绑定客户行后等待 outbound 升序锁；holder 持低 ID 时高 ID 与无关行 `NOWAIT` 成功；holder 持高 ID 时删除已先持低 ID，`NOWAIT` 低 ID 返回且只返回 PostgreSQL `55P03`；等锁期间未提交前外部仍见绑定完整，释放后客户/绑定/未被引用绑定 outbound 清理、无关 outbound 保留、审计/版本/pending 推进。
- `TestOutboundSaveLocksRejectStaleDeleteAndEditAfterWait`：`del` 按旧 tag 等待期间 holder 改名或删后重插同名行，Save 醒后为 no-op 不删除新行；`edit` 按 ID 等待期间 holder 删除并重建同名新 ID，Save 返回 `not found` 不改新行/不复活旧 ID/不写审计版本。
- `TestDeleteClientsLocksLegacyRouteOutboundRows`：配置旧 `auth_user` 生成路由目标；删除等待其旧 outbound 行锁，无关 outbound `NOWAIT` 成功；未变化时客户/规则/outbound 删除；等锁期间被改名时整笔回滚并保留客户、旧 outbound 与新 tag。
- `TestDeleteClientsRechecksBindingsAfterOutboundLockWait`：等锁期间 holder 将客户绑定改到另一 outbound 后提交；删除醒后重核绑定变化返回 `bindings changed during client deletion` 并整笔回滚，客户/原 outbound/新目标/审计/版本/pending 均无残留。
- 双库回归复用原测试：`TestReplaceServers*`、`TestCoreApplyReplaceServersUnifiedTransaction`、`TestCoreApplyRouteOutbound*`、V2 受管生命周期、客户删除保护全套与 `TestClientResourceApplyDeleteBindingKeepsReferencedOutbound`。

## 验证日志与锁序实证

- 日志（`tmp/05-apply/`，不提交，原始保留）：
  - `round13-red/round13_red_base.log`：起点 `4b3790e` 隔离 `git archive`（`tmp/05-apply/round13-red/repo/`）仅复制新测试，PG17 实跑 6 个顶层 / 13 个子项全失败；红灯直接显示旧路径阻塞在 `UPDATE "outbounds" ...` / `DELETE FROM "outbounds" ...`，不是有序 `SELECT ... FOR UPDATE`。
  - `round13_target_race_dual.log`：SQLite + 私有 PG17 UTF8 socket 禁 TCP `-race -v -count=1` 定向：36 个顶层 PASS、49 个子测试 PASS、其中 18 个 postgres 子测试 PASS、0 DATA RACE、0 FAIL；含新增 6 项锁/复验与原有出站/路由/V2/删除保护/`ReplaceServers` 全部回归。
  - `round13_lock_initial.log`、`round13_target_race_dual_initial.log`、`round13_race_pre_filter_intermediate.log`（中间原始日志保留；其中一次中间断言因 `pg_stat_activity.wait_event_type` 瞬态为空误报，已在测试采集查询限定 `wait_event_type='Lock'` 后重跑；未改生产代码）。
  - `round13_build.log`、`round13_vet.log`、`round13_gofmt.txt`、`round13_diff_check.txt` 均通过。
- **锁序趋势（每写者事务内）**：
  - `Save edit`：`coreCommitMu` → tx → `SELECT * FROM "outbounds" WHERE id = $1 ORDER BY id ASC,"outbounds"."id" LIMIT $2 FOR UPDATE` → 锁内校验/差异 → 必要时 route guard（仅受管实际变化）→ audit/Register 05 最后 → commit → 释放 guard/Publish。
  - `Save del`：`coreCommitMu` → tx → `SELECT * FROM "outbounds" WHERE tag = $1 ORDER BY id ASC,"outbounds"."id" LIMIT $2 FOR UPDATE` → 锁内绑定/default 重核 → 绑定清理 + `DELETE ... WHERE id=? AND tag=?` → audit/Register 最后 → commit。
  - `ReplaceServers`：`RunCoreApplyTxWithRequest` 取 `coreCommitMu` → tx → 批量 tag→ID → `SELECT * FROM "outbounds" WHERE id IN ($1,$2) ORDER BY id ASC FOR UPDATE`（全局升序分块）→ 锁内逐项重核/差异/批量绑定 → 必要时 route guard → `UPDATE ... WHERE id=? AND tag=?` → audit/Register 最后 → commit → 释放 guard/Publish。
  - 旧客户删除：`coreCommitMu` → tx → 客户稳定 ID 升序行锁 → 绑定/姓名分块读取 → 旧路由 tag 候选（排除共享/final 引用）→ `SELECT * FROM "outbounds" WHERE id IN ($1,$2) ORDER BY id ASC FOR UPDATE` → 锁内绑定/旧路由行重核 → 分块删绑定 → `removeClientRoutes`/cleanup → audit/Register 最后 → commit。
  - 绿灯实测等待者 SQL 均为上述有序 `SELECT ... ORDER BY id ASC ... FOR UPDATE`；holder 为独立 PG 会话 `idle in transaction`，等待者 `wait=Lock/transactionid`、`blockers=[holderPID]`；对照组高/无关行 `NOWAIT` 成功，被持锁低行 `NOWAIT` 仅返回 `SQLSTATE 55P03`。
- **范围边界（不宣称已验证）**：
  - 本轮只验证 05 旧写者/客户删除一侧；未修改或联合验证 API Create/Patch/Batch、Import/Reapply、手工 `auth_user` 规则或其他新写者，测试的 holder/关联变更使用直接 DB 事务而非真实 API 入口，不宣称跨 API 集成安全或共同锁协议已完成；跨 API 交替仍需 integration 验证。
  - `service/client.go` 的 `removeClientRoutes` 最终仍按 tag 删除；本轮通过在删绑定前持旧路由 outbound 行锁并重核 tag/ID，阻止等锁期间已存在候选行被改名/删除后重建的旧快照删除；若某旧路由 tag 初始并不存在、在锁后重核完成至 `removeClientRoutes` 删除之间被另一未受行锁约束的新建路径插入，仍非索引级空洞保护，需后续统一客户路由/新出站写者协议收敛。
  - SQLite 无行级 `FOR UPDATE`，依赖事务立即写与单写锁；本轮 SQLite 只做正常语义双库回归，不证明 SQLite 并发行等待；PG 锁顺序只在私有 PG17 Unix socket 验证。
  - 未改 `coreCommitMu` 边界、05 版本状态协议、`lifecycleMu` 非阻塞守卫语义、Import/06B/09/其他协议；未跑固定端口 02A、全包/容量/P99/真实外网或真实 UDP 测试；临时 PG17 用后停止。

---

# 第十三轮补充：旧路由删除收敛到稳定 ID 计划、条件更新 config 与 ReplaceServers 坏 options 防护

## 起点与提交

- 起点：`28e3a5bf5523c950fecf0fe13cc264fa92014f36`（上轮文档收尾）。本轮保留原任务约束，仅额外开放 `service/client.go` 的 `DeleteClients`/`removeClientRoutes` 相关窄段；未合并、未改 API/Import/model/core/其他写者。
- 本轮提交：
  - `65b511b3482cdb9f35b045bc4d34f63b450f0a2f` `fix(core-apply): close legacy route deletion gaps and harden replace options`
  - 本文件所在文档提交。
- 写区：`service/client.go`（`DeleteClients` 调用改接统一资源清理并移除重复 `removeClientRoutes`）、`service/egress_bindings.go`、`service/outbounds.go`、新增 `service/core_apply_route_outbound_round14_test.go`、`docs/100k-apply.md`。

## 统一删除计划与配置条件更新

- **去掉两套解析**：删除 `legacyClientRouteOutboundTagsTx`、`sameStringSet`、`deleteBindingsForClients` 与 `client.go` 的 `removeClientRoutes`；改为 `planClientRouteRemoval` + `deleteClientResources`，直接复用 `DeleteClients` 已加载的 `names`，不再为姓名重查客户。手工 config 写者路径未改。
- **只按稳定 ID 删除**：
  - `planClientRouteRemoval` 一次解析存储 config，按原判定移除简单顶层 `auth_user` 全删除规则（logical/invert/含未删除用户规则保留）；保留规则的 outbound 引用和 `route.final` 通过 `collectOutboundTags` 递归计算（覆盖嵌套规则），先从候选 tag 中排除。
  - 加载绑定 outbound ID 与**当时已存在**的候选旧路由 outbound ID，去重后经既有 `lockOutboundRowsByIDsTx` 全局升序分块 `ORDER BY id ASC FOR UPDATE`（SQLite 不加锁子句）。
  - 锁后重核客户绑定集合一致；对每个初始已存在的旧路由候选核对锁内行仍为同一稳定 ID 且 tag 一致，否则 `outbound %q changed during client deletion` 整笔回滚。初始缺失的 tag 不进入删除计划：等锁期间新插入的同 tag 行不会被删除。绑定清理仅包含实际锁住的行 ID，防止重复清理同一出站。
  - 删除绑定后才写 config：`UPDATE settings SET value=? WHERE id=? AND key='config' AND value=<原值>`，要求 `RowsAffected == 1`，否则 `stored route config changed during client deletion` 整笔回滚，不覆盖并发写入内容。
  - 旧路由与绑定共用 `cleanupDeletedOutboundIDs`：按去重稳定 ID 分块读取行、一次分组统计剩余绑定、递归读取当前存储 config 引用、跳过 direct/block，然后按 ID 分块删除；不再按 tag 逐个 SELECT/DELETE。`changed` 保持 `removedRule || len(removedBindings)>0` 语义。
- **锁序**：`ConfigService.Save` 现有客户行锁 → `deleteClientResources` 全局升序出站行锁 → 必要 route guard（`tryAcquireCoreRouteWriteGuard`，提交后释放）→ 05 版本/audit 最后；配置条件更新在出站锁持有期间，无事务内阻塞等待 `lifecycleMu`/`coreCommitMu`。

## ReplaceServers 收敛

- **坏 options 安全拒绝**：新增严格 `outboundStoredOptionsMap`，空字节仍按旧空 options 处理（保留旧空字段语义），但空/纯空白 `null`/数组/字符串/数字/损坏 JSON/尾随内容均返回 `invalid options`，不会生成 nil map 后 panic，也不静默把 `null` 当 `{}`。校验在写入/审计/05 注册前完成，整批无残留。
- **保留合法行为**：合法 socks/http options 继续用 `json.RawMessage` map 精确处理，既有精度/布尔/嵌套 metadata 与空 `username`/`password` 删除语义保留。
- **移除 `structuralErr` map**：`ReplaceServers` 只在遍历时记录首个结构错误和其前有效前缀；先按原顺序锁并验证前缀目标（保留先前逐项错误优先级），前缀无非结构错误后再返回首个结构错误，行为与旧逐项顺序一致且无整张 map。

## 新增测试与红绿证据

- `TestDeleteClientsLegacyMissingTagInsertedWhileWaiting`（PG17）：独立事务锁住客户绑定 outbound，真实 `ConfigService.Save clients del` 等待在有序 `SELECT ... outbounds ... FOR UPDATE`；等锁期间独立连接插入被删旧规则目标同 tag 新行；释放后删除成功，客户/绑定/原 outbound/旧规则清理，新行 ID/options 原样保留，审计/版本/pending 推进。
- `TestDeleteClientsConfigChangeDuringRouteUpdateRolledBack`（PG17）：测试内 GORM `Before(gorm:update)` 回调在设置行更新前暂停（无生产 hook），独立 raw SQL 连接写入并发 config 改动并提交；释放后删除因条件更新 `RowsAffected!=1` 返回 `stored route config changed during client deletion` 整笔回滚，并发 config、客户、绑定、outbound、审计、coreApplyState 均保持。
- `TestDeleteClientsUnifiedLegacyCleanupBothBackends`（SQLite+PG17）：同一删除集合覆盖正常未绑定旧路由目标、绑定与旧规则重复目标（删除一次）、另一客户已绑定目标（保留且绑定不丢）、嵌套逻辑规则引用目标、route.final、direct/block、无变化的客户/绑定；验证配置仅移简单 alice 规则并保留嵌套/final。
- `TestReplaceServersRejectsNullAndCorruptStoredOptionsBothBackends`（SQLite+PG17）：真实入口批量中合法目标在前后、坏 options 目标为 `null`/数组/字符串/损坏 JSON/数字，全部安全拒绝且合法目标与坏行、审计、coreApplyState 不变；合法 metadata 与空认证字段删除语义仍通过。
- 日志（`tmp/05-apply/`，不提交）：
  - 红灯：`round14-red/round14_red_base.log`（`28e3a5b` 隔离归档仅复制新测试，PG17 实跑 4 个顶层 / 4 个子项失败：初始缺失 tag 被误报/未提交、并发 config 被覆盖、已绑定目标级联丢失 bob 绑定、null options panic）；另有 `round14_red_base.log` 中间原红。
  - 绿灯：`round14_target_race_dual.log`（SQLite+私有 PG17 UTF8 socket 禁 TCP `-race -v -count=1`：24 个顶层 PASS、21 个子测试 PASS、0 DATA RACE，覆盖本轮 4 项、上轮行锁/替换/删除全部与既有删除/替换契约）；`round14_green_new.log`、`round14_semantic_initial.log` 为中间绿灯；`round14_build.log`、`round14_vet.log`、`round14_gofmt.txt`、`round14_diff_check.txt` 通过。
- **边界**：本轮仅验证旧客户删除/旧路由清理与 ReplaceServers；未改或联合验证 API/Import 跨写者、06B/09/其他协议；SQLite 仅回归语义，行锁并发证据仅 PG17；未引入生产测试 hook（GORM 暂停回调仅测试内注册并清理）；未跑全包/容量/固定端口/外网。无删除规则时不写 config（不会覆盖并发 config 内容），cleanup 使用当时最新存储 config 引用集合，但未额外对无写 config 情况加 config 行锁；“初始缺失 tag 后插入”路径已验证新行保留，其他并发 config 最末瞬间竞争仍按后续统一协议处理。

---

# 第十三轮收口补充：旧路由精确标签、引用读取错误回滚与锁测试失败隔离

## 起点与提交

- 起点：`7f43209b1df3fdb1ae93b52deacc643826031085`（干净，不合其他 SHA）。写区严格限制为 `service/egress_bindings.go`、`service/outbound_route_lock.go`、`service/core_apply_route_outbound_lock_test.go`、`service/core_apply_route_outbound_round14_test.go`、`docs/100k-apply.md`；未改 `service/outbounds.go` 的 ReplaceServers 请求规范化或其它生产模块。
- 本轮提交：
  - `f306e72b42a77e0277fa4a123bc661b4a861a0e5` `fix(core-apply): preserve exact legacy tags and isolate lock test cleanup`
  - 本文件所在文档提交。

## 精确 legacy tag 与引用错误回滚

- **旧 tag 按原样匹配**：新增 `uniqueExactStrings`（只去重、排序，不 `TrimSpace`、不改变值）并用于 `planClientRouteRemoval` 的候选 tag 与 `loadOutboundsByTagsTx`；旧 `auth_user` 规则引用 `" exit-A "` 时不会把 `"exit-A"` 当候选锁定/删除，旧字面 tag 精确匹配与去重保持原值。`ReplaceServers` 的请求规范化仍在原入口，保持原契约。
- **引用读取错误不再静默**：`storedConfigReferencedOutboundTags` 两个 JSON 解析错误路径改为返回 `cannot read stored route config` / `cannot read route` 错误，删除清理在无法判断引用时整笔回滚，不再当无引用继续删。
- **删除兼容壳**：确认无 caller 的旧 `cleanupDeletedClientOutbounds` 兼容壳删除，未改其他生产模块。

## 锁测试共用清理与子进程硬隔离

- **共用清理**：11 处旧 `t.Log("cleanup timed out collecting ...")` 全部移除，统一用 `outboundLockCleanup`：
  - `finish` 先调用全部释放函数（释放 PG 行锁 holder、关闭 GORM update 回调屏障等），再以 5s 有界计时器等待真实任务 goroutine 的 `done` 通道；
  - 收齐实际任务后才返回，由 `t.Cleanup` 恢复回调/hook/fixture；若不能有界收齐，在隔离子进程内打印 `CLEANUP TIMEOUT` 并立即 `os.Exit(2)`，不执行任何 `t.Cleanup`（不卸载回调、不还原 hook/LastUpdate、不关库）。
- **同一 race 二进制子进程硬隔离**：`outboundLockIsolate` 用 `os.Args[0]`（同一 `-race` 测试二进制）启动隔离子进程执行真实测试体（`-test.run=^名称$ -test.v`），父进程 60s `CommandContext` 有界回收并设 5s `WaitDelay`；子进程成功或失败都通过父测试 `t.Log` 保留原始真实子项日志，超时/失败时把原始子进程输出并入失败信息。八项带并发清理的顶层测试均经该隔离执行。
- **PG 观察有界**：`outboundLockWaitBlockedBy`、`outboundLockActivity`、`tryOutboundRowNowait` 及 `rawCoreApplyState` 等观察查询带 `context.WithTimeout`；`outboundLockWaitResult` 用有界计时器，超时直接失败并保留原测试错误。
- **失败清理证据**：`TestOutboundLockCleanupFailureIsolation` 启动子进程 `TestOutboundLockCleanupFailureHelperProcess`，用真实 `ConfigService.Save outbounds del` 任务阻塞在外部 PG holder 上（释放钩子被调用但外部锁不释放），同时输出原始场景失败标记；子进程 5s 清理超时后 `os.Exit(2)` 不还原任何 fixture，父进程 30s 有界回收并断言原始错误标记、真实 PG 阻塞日志、释放钩子日志与 `CLEANUP TIMEOUT` 全部保留。非空 helper、不使用 `t.Errorf` 后继续还原。

## 新增/修改测试与证据

- `TestDeleteClientsLegacyExactWhitespaceTagMissingPaddedBothBackends`（SQLite+PG17 真实 `DeleteClients`）：config 规则引用初始缺失的 `" exit-A "`，库中仅有无空格 `"exit-A"`；删除后无空格行 ID/options 原样保留、规则移除、客户删除。
- `TestDeleteClientsLegacyExactWhitespaceTagDeletesOnlyExactBothBackends`（SQLite+PG17）：同时存在 `" exit-A "` 与 `"exit-A"` 两行；只删精确带空格行，不误删无空格行。
- `TestDeleteClientsMalformedStoredConfigReferenceRolledBack`（PG17 隔离）：真实 `ClientService.DeleteClients` 在等锁期间存储 config 被独立连接改为损坏 JSON；锁后引用读取返回错误并整笔回滚，不删客户/绑定/outbound，不改 coreApplyState。
- 原 8 项含 holder/barrier 清理的顶层测试改为隔离子进程执行，原有 PG 锁证据和子项断言不变；`TestDeleteClientsUnifiedLegacyCleanupBothBackends`、`TestReplaceServersRejectsNullAndCorruptStoredOptionsBothBackends` 及既有删除/Replace 契约继续覆盖。
- 日志（`tmp/05-apply/`，不提交）：
  - 红灯：`round15-red/round15_red_base.log`（`7f43209` 隔离归档仅复制新测试：精确 tag 双库两项失败于无空格行被删/带空格行未删；malformed config 子进程失败于 `DeleteClients` 返回 nil 并实际删除 outbound）。
  - 绿灯：`round15_target_race_dual.log`（SQLite+私有 PG17 UTF8 socket 禁 TCP `-race -count=1 -v -shuffle=557`：28 个顶层 PASS、12 个子测试 PASS、0 DATA RACE；含隔离失败清理证据 5.19s）；`round15_target_race_dual_pre_body_rename.log` 保留中间原始运行。
  - `round15_build.log`、`round15_vet.log`、`round15_gofmt.txt`、`round15_diff_check.txt` 通过。
- **边界**：只验证本轮受影响删除/标签/清理路径；未改 API/Import/其他生产模块，未跑整包/容量/固定端口/外网；SQLite 仅语义回归，PG 行锁/隔离证据来自私有 PG17（用后停止）；子进程失败路径使用测试内故障夹具模拟外部锁不释放，未改生产 hook。

---

# 第四十七批：Import 路由安全、原子版本与 Reapply 对账

## 起点与提交

- 起点：`7ef1a30e90ce9ebd28d3e35acc766ca36dbe2924`（干净，不合其他 SHA；联合集成另行冻结 `7ef1a30`）。
- 本轮提交：
  - `6196bb6ce2de960dd89b82c8ca88175c4c484204` `fix(core-apply): harden import route guard and atomic versioning`（`service/import_nodes.go`、新增 `service/core_apply_import_safety_test.go`）
  - `7d21eeb69134ce3b7563db240aee2b8ee9ed36d0` `test(core-apply): adapt import fixtures to stopped-core guard`（特批独立旧夹具提交：`core_apply_route_guard_test.go`、`core_apply_route_outbound_test.go`、`core_apply_test.go`、`core_apply_rework_test.go`、`integration_02b_egress_test.go`）
  - 本文件所在文档提交。
- 生产写区仅 `service/import_nodes.go`；未改 API、05 core_apply/守卫/全局锁、DB/schema、前端或其他模块。

## Import 路由守卫、基配置保护与原子版本

- **停核路由守卫**：真实创建受管绑定/路由的 `Import` 在写业务与订阅后、锁 05 版本前调用现有 `tryAcquireCoreRouteWriteGuard()`（仅 `TryLock`，不主动停核）。在线运行或 lifecycle 忙返回 `DEPENDENCY_UNAVAILABLE` 与明确“需先停核维护”提示并整笔回滚；停核稳定取得 guard 后持有覆盖版本锁、批记录/脱敏审计、最终 Register 与真实 commit/rollback，随后在 `LastUpdate`/`applyAndRecord`/`EnrichImportResult` 前释放；defer 在 rollback 后兜底释放。dry-run、同键已提交重放、校验失败无写查询均在 guard 前返回，不误拦；不改变 actor/权限、同键 actor+摘要、subscription、手工规则、默认和错误码契约。
- **基配置条件写入**：`prepare` 记录原 config 行 ID/原值/存在性；`saveImportBaseConfig` 若有原行且原值等于当前快照，且本次基配置与已存值完全一致，则不执行任何写入（保留原格式，不制造覆盖窗口）；必须写时使用 `id + key='config' + 原值` 条件 UPDATE 或缺失行条件创建并复核单行，变化返回 `stored base config changed during import` 整笔回滚。`writeBatch` 对客户端/出站/绑定/配置错误统一脱敏，不输出原始 DB 错误或凭据；独占出站仍按新行唯一插入，不更新同名既有出站。
- **事务内版本预测与最终登记**：业务写入后在事务内 `loadCoreApplyStateTx(tx,true)` 锁 current，检查 `Version == MaxUint64` 溢出拒绝，预测正版本 `current+1`，把预测 `ApplyVersion` 写入批结果；先写 `import_batches` 与脱敏 `changes` 审计，再用 `CoreApplyRequest{ReloadConfig:true, IdentityChanged:true, SyncLimits:true, ExpectedVersion:&current}` 作为提交前最后 DB 操作调用 `RegisterCoreApplyTx`，提交前仅在内存核对 `handle.Version == predicted` 且非 Noop，否则整笔回滚。
- **Commit 丢回报分类**：新增 `importCommit` 测试接缝。Commit 报错后先调用 `tx.Rollback()`；仅当 Rollback 明确成功时返回已回滚 `DB_ERROR`。Rollback 非 nil 时，只有按随机 `batch_id + actor + stored idem_key + request_hash + predicted ApplyVersion` 查到唯一批次行且 05 持久 `state.Version >= predicted` 的严格证据才确认提交并继续 post-commit 流程（若并发记录已 applied/apply_failed 按持久状态只读/错误返回）；无证据返回 `COMMIT_UNCERTAIN`，不假 Publish、不重创、不更新 LastUpdate、不覆盖。成功拿到证据/正常 commit 后才更新 `LastUpdate` 再 apply/Enrich；优先使用规范错误摘要，禁止暴露 sentinel 或凭据。
- **Reapply 对账**：
  - 不再写任何业务；升级 `verifyBatchData` 按稳定 `ClientID` 校验当前客户名称、出站 tag、绑定归属，重复 ID/tag 与 DB 错误脱敏，防止仅按名字/旧快照误认归属。
  - 校验存储结果 `BatchID`、归属和持久版本存在性；`CoreApplyResultOf` 区分 applied/noop/pending/failed/superseded：superseded 仅在 `AppliedVersion >= version` 时视为 applied，否则保持 pending，不因任意更高版本成功/失败谎报本版本；未知旧结果保持 pending/error 边界，不伪报 applied。
  - 已 applied 只读重放（批次行 applied 或 05 已证明 applied）不发 guard、不 Publish、不 reload、不换 Box；pending/failed 实际需要重建受管路由时先用现有 `tryAcquireCoreRouteWriteGuard`（TryLock）核稳定停核，在线/忙返回 `DEPENDENCY_UNAVAILABLE` 且不触发 `PublishCoreApply`/`RetryCoreApply`；成功 precondition 后调用现有受控 apply/retry，绝不借运行核无条件 reload。
  - 旧 `ApplyVersion==0`：非 applied 批次维持 `BATCH_CORRUPT` 兼容错误，明确历史缺版本、需人工核对且不要盲重试，不自动 reload、补版本、改批状态或冒认当前版本；旧已 applied 批次仅在归属核验且结果状态/批次状态 历史上自洽时只读返回（保留 `ApplyVersion=0` 与历史 `AppliedAt`，不伪造新版本或当前时间），不一致返回 `BATCH_CORRUPT`；同键只读重放、按权限读取保留且无副作用。

## 测试与夹具证据

- 新增 `service/core_apply_import_safety_test.go` 双库覆盖：
  - `TestImportGuardOnlineBusyDryAndStoppedRealCoreBothBackends`：真实运行核在线拒绝无残留、在线 dry-run 不误拦、持 `lifecycleMu` busy 拒绝无残留、停核导入 pending 正版本、真实 `StartCore`、真实 mock exit 与 Bob 直连回环、同键在线重放不重复/不换 Box/不改 LastUpdate、`Reapply` 在线只读补账及二次重放无副作用。
  - `TestImportConcurrentBaseConfigChangePG`：PG `importAfterNameCheckHook` 并发改 config 后条件写检测整笔回滚、并发 config 保留、错误脱敏。
  - `TestImportConfigConditionalUpdateWaitsAndRejectsPG`：真实 PG 独立事务持 config 行锁（记录 holder/waiter PID、`pg_blocking_pids`、settings.id 与 UPDATE SQL），Import 阻塞等待，释放后因条件值变化回滚且不覆盖。
  - `TestImportCommitFailureClassificationBothBackends`：rollback 证明回滚、真实 Commit 后丢回报严格证据确认、未知无证据 `COMMIT_UNCERTAIN`、`coreApplyCommitHook` 失败回滚与 guard 释放。
  - `TestImportReapplyOwnershipVersionAndOnlinePendingBothBackends`：改名+顶替同名归属拒绝、持久版本损坏拒绝、在线 pending Reapply 维护拒绝且不启动 hook/不改状态、superseded 对更高失败保持 pending / 更高 applied 才 applied、superseded 不 Publish/Retry。
  - `TestImportLegacyVersionZeroReapplyBothBackends`：正反例覆盖旧 applied version0 只读保留历史时间、不一致拒绝、旧非 applied version0 BATCH_CORRUPT、无发布/无状态/无批写/无 LastUpdate 副作用、同键重放与权限拒绝读取保留。
- 旧夹具提交按协调者裁决：`routeGuardSetup`、`routeOutboundSetup`、`caseCoreApplyImportWiresIdentities` 使用共享 `importStoppedCoreStartReapply`（StopCore→确认脱离→真实 Import pending 正版本→显式 StartCore→核运行/同版本 applied/无 pending→Reapply 仅补账）；V2 `iv2Import` 仅在 fixture 实际持 `lifecycleMu` 时围绕 Import 临时释放并 defer 原样收回，保持 nil core/skipped/SQL 预算与原竞争场景。未改实际锁/出口断言，未给生产 Import 加自动拉起。
- `TestCoreApplyImportUnifiedRecoveryAndRetry` 按裁决更新：冷启动及两次重放 reload_config 计数严格为 0，并断言真实新 Box 运行、身份/同版本水位覆盖、无残留 pending、Reapply 不换 Box 不重复业务；第二段用 `applyImportCore` 一次性失败接缝保留 `CORE_APPLY_FAILED`/脱敏/批状态/客户数/正版本/不重复错误契约，恢复 nil 后走真实停核 pending→真实 StartCore→Reapply 对账；`coreApplyMarkAppliedHook` 在真实冷启动登记阶段注错核命中、StartCore 报错不假报成功、业务/批保留、移除故障后原 Box 登记恢复并同版本重放无重复；commit 失败段证明命中 `coreApplyCommitHook` 且完整回滚。在线 reload 故障语义由未改动的非导入测试 `TestCoreApplyMergedReloadConfigFailureStillRevokes` 对照通过。
- 日志（`tmp/05-apply/`，不提交）：`round16_old_conflicts_red.log`（保留修复前旧夹具逐项红：30 FAIL/1 PASS）；`round16_rework_fixture_red.log`（停核后 reload 计数 0 want 1 原红）；`round16_new_race_dual.log`（新增实现测试初次双库 race）；`round16_fixture_check.log`（夹具检查中间日志）；`round16_target_race_dual_pre_implicit_default_fix.log`（修正 implicit-default 错误摘要前原日志）；`round16_reload_control.log`（非导入 reload 故障对照）；`round16_target_race_dual.log`（最终一次 SQLite+私有 PG17 UTF8 socket 禁 TCP `-race -count=1 -v`：80 顶层 PASS、89 子测试 PASS、1 helper SKIP、0 FAIL、0 DATA RACE，含原冲突集合/原绿/真实子进程隔离/新增测试）；`round16_build.log`、`round16_vet.log`、`round16_gofmt.txt`、`round16_diff_check.txt` 均通过。
- **边界**：无真实外联；私有 PG17 UTF8 Unix socket 禁 TCP、077 临时目录，临时 SQLite 与随机回环，未跑整包/容量/02A 固定端口/外网；SQLite 仅语义回归，PG 锁/PID/阻塞证据来自私有 PG17（已停止）。未修改 API/05 核心/全局锁/导入外模块；跨写者 Import 与 API 联合交错仍留 integration 验证；旧在线 reload 故障语义由现有非导入对照覆盖，不再通过在线真实导入触发。

---

# 第四十七批补强：Import Reapply 持久确认、显式冷启恢复与状态竞争

## 起点与提交

- 起点：`ab2d02047c23dec4ab1b149c15f1c21857b4048a`（干净，不合其他 SHA）。
- 实现提交：`c6dbb027edd5406922b12dd4a861ddd28b7cd4c2` `fix(core-apply): harden import reapply recovery and status reconciliation`（仅 `service/import_nodes.go`、`service/core_apply_import_safety_test.go`）。
- 本文件所在文档提交。

## 实现变更

- **Reapply 持久 applied 确认与历史证据**：
  - `CoreApplyResultOf` 的 applied/noop 或批次 `status=applied` 不再仅凭 `state.Version >= version` 或批次自身状态宣告成功；统一复用 `coreApplyVersionConfirmedApplied(state,version)`，pending/failed 版本即使批次结果自称 applied 也返回 `BATCH_CORRUPT`，无发布/启动/状态副作用。旧 `ApplyVersion==0` 裁决保持：非 applied 返回 `BATCH_CORRUPT` 人工核查；旧 applied 仅在归属与历史结果状态自洽时只读返回，保留 `ApplyVersion=0` 与历史 `AppliedAt`，不伪造版本或当前时间。
  - 新增 `validateImportStoredResultIdentity` 校验结果 `BatchID == batch.BatchId`、`Count == batch.Count == len(Items)`；空 BatchID、数量不符或非空批次被清空 `Items` 都拒绝，不再跳过校验。
  - 新 Import 在内部 `batch.Request` 保存按顺序对应的 `outboundIds` 稳定 ID（`outboundIds` 通过 `publicImportRequest` 在 `GetBatch` 中剔除，不改公开 JSON、schema 与幂等 hash，不引入凭据）；`verifyBatchData` 用分块 LEFT JOIN 一次取当前 client/name + binding + outbound_id/tag，删除单独 tag 存在性扫描。证据存在时必须匹配 outbound 稳定 ID（同客户换到同 tag 不同 ID 返回 `BATCH_DATA_MISSING`）；历史缺证据允许 tag 归属下的只读结果，但任何非 applied 处理明确返回需人工核查的 `BATCH_DATA_MISSING`。
- **Reapply 显式停核冷启恢复**：
  - pending/failed 不再“拿 guard 即释放后调用 `RetryCoreApply`/`PublishCoreApply`”；新增 `reapplyThroughStoppedColdStart`：获取稳定停核 `coreRouteWriteGuard` 后无外层事务重读并复核批次身份/归属/稳定出站 ID/持久版本；确认本批仍需处理后，在 guard 内直接调用 `ConfigService.startCoreLocked(false)` 从最新快照真实冷启动（不调用二次取锁的 `StartCore`、不重放旧配置、不绕冷却、不 reload 运行核），返回后释放 guard 再记录。
  - 维护/未初始化/冷却分别反馈 `skipped` 及真实原因（不启动、不改状态/重试预算）；`coreApplyPublishSkipped` 测试接缝仍返回 pending 不启动。启动或持久登记失败返回脱敏 `CORE_APPLY_FAILED`，按实际持久状态记录 failed/pending，不假成功；不调用 `RetryCoreApply`，不重置无关任务 Attempts/LastError；只有真实启动快照覆盖的前缀由原 05 `markCoreApplyApplied` 协议确认。已确认 applied 版本仍只读对账，superseded 不触发无关发布，重复 Reapply 不二次启动。
- **状态写入条件更新与擦除边界**：
  - `recordImportCoreStatus` 使用 `batch_id + actor + 原 status + 原 result` 条件更新并检查 `RowsAffected == 1`；0 行时只读重取，若持久行已 applied 则以其只读结果为准，不改写历史 `applied_at`/结果，精确匹配目标状态才确认，否则返回 `BATCH_STATUS_UNSAVED`，不循环重试。非 applied 写入不再重写 `applied_at`；写入前通过 `storedImportResultWithoutLinks` 清除 `GroupSubscription.Link` 与 `Items[].SubscriptionLink`，禁止把已 enrich 的明文链接写回批次。
  - `loadReplay` 使用显式 `importReplayRollback` 接缝检查回滚结果；回滚失败立即返回脱敏 `DB_ERROR`，不再继续查询全局池或返回成功。
  - `prepare`/`validateImportInbounds` 的 DB_ERROR 改为固定安全文案（不输出原始 SQL/凭据/sentinel），保留 `route.final is unset` 业务错误摘要。
- **测试**：新增双库正反例覆盖 applied 批次但版本 pending/failed、BatchID/Count/空 Items、同 tag 换不同稳定出站 ID、历史缺稳定 ID 的有副作用拒绝与只读兼容、公开 GetBatch 隐藏内部 ID、显式停核 Reapply 冷启 pending/failed、维护/未初始化/冷却/标记登记失败与无关失败预算保留、在线拒绝原 Box 与 Bob 长流保持、迟到 pending/failed 不降级 applied、`applied_at` 保持、enriched 链接不落盘、竞争非 applied 写返回未保存、回放回滚失败无全局查询、prepare/validate 注入 sentinel 的 dry-run/真实安全错误、旧 version0 与旧重放/冷启回归。

## 验证日志与边界

- 日志（`tmp/05-apply/`，不提交）：`round17_red_base.log`（修前新测试双库红灯）；`round17_new_initial.log`、`round17_new_green.log`（中间验证）；`round17_target_race_dual.log`（最终一次双库定向 `-race -count=1 -v`：32 顶层 PASS、43 子测试 PASS、0 FAIL、0 DATA RACE，覆盖 `TestImport*`、`TestCoreApplyImport*` 及非导入 reload 对照 `TestCoreApplyMergedReloadConfigFailureStillRevokes`）；`round17_build.log`、`round17_vet.log`、`round17_gofmt.txt`、`round17_diff_check.txt` 通过；此前 `round16_old_conflicts_red.log`、`round16_rework_fixture_red.log` 与子进程隔离日志保留未改。
- **边界**：仅改 `service/import_nodes.go`、`service/core_apply_import*_test.go`、`docs/100k-apply.md`；未改 API/05 主体、全局锁、schema、旧断言、依赖、前端或其他树；未跑全包/容量/02A 固定端口/外网，SQLite 为语义回归，PG 真实冷启与锁证据使用私有 PG17 UTF8 Unix socket 禁 TCP（已停止）；跨模块联合交错仍由后续 integration 验证。

---

# 第五轮补强：Import 确认竞争、真实冷却故障与 Reapply 收口

## 起点与提交

- 起点：`2ac3806eb98c9201999b5bbf5bbb6cef0500c436`（干净，不合其他 SHA）。
- 本轮逐项提交：
  - `ba46961c26abf894ddc37771729a124f78e38008` `fix(core-apply): verify raced and replayed import result identity`
  - `da05630efbb2d83d1615a2bd2ce79e9b065015de` `fix(core-apply): surface maintenance read errors and isolate cooldown test`
  - `ee518d43d95fe542d7584c137283c5488594e122` `refactor(core-apply): centralize import reapply recovery and result reads`
  - 本文件所在文档提交。
- 写区严格为 `service/import_nodes.go`、`service/core_apply_import_safety_test.go`、`service/core_apply.go` 纯函数提取与 `docs/100k-apply.md`；未改 API、配置/订阅/守卫/全局锁、旧断言、schema、其他模块或发布状态。

## 确认竞争与存储身份校验

- **`confirmImportStatusRace` 严格只读确认**：条件状态更新 0 行后重取的行必须与旧快照具有相同批身份：行 `Id`、`BatchId`、`Actor`、`IdemKey`、`RequestHash`、原始 `Request`、`Count`、`Group`、`CreatedAt`；同时校验当前结果非空 `BatchID`/Group/正 `Count`/Items 数、对应 `outboundIds` 证据合法、成功结果 `Core.Status/BatchStatus == applied` 且无错误/原因、当前版本非 0 并等于本次目标 `coreStatus.ApplyVersion`。只有持久 `coreApplyVersionConfirmedApplied(state,version)` 也确证时，才可只读接受已 applied 行，且不改写批行；否则返回 `BATCH_STATUS_UNSAVED`，无写、无循环。迟到 pending/failed 对已确证 applied 行的不可降级语义保持。
- **测试快照真正独立**：原 `TestImportRecordStatusRacesAndEnrichmentSafetyBothBackends` 在 applied 状态转换前独立加载三份旧批次/结果快照（applied 写入、迟到 pending、迟到 failed），不再复用可变或重新加载的同一对象；新增五类未确证 applied 行竞争（混批结果、错版本、空 items、核心状态未确证、请求身份被改）均拒绝且行保持原 applied 结果/哈希/状态。
- **空结果/证据边界**：`validateImportStoredResultIdentity` 现在拒绝 `Count <= 0`、空 `Items`、Group 不一致；`parseImportBatchOutboundEvidence` 拒绝存在但 `[]`/`null`/空或含 0 的 `outboundIds`，历史缺失该字段仍合法。`decodeImportReplay` 与 `GetBatch` 均校验存储结果身份与出站证据：换批/错 Count 返回 `BATCH_CORRUPT`，同时合法旧版无 `outboundIds` 的 applied version 0 重放/GetBatch 只读兼容保持。

## 维护读取故障与真实冷却子进程

- **返回错误的维护读取**：Reapply 冷启前改用可返回错误的 `(&SettingService{}).GetMaintenance()`；读取失败释放 guard、返回固定脱敏 `DB_ERROR`（`unable to read the core maintenance setting; the batch was not started`），不启动/不发布/不改批或状态、不回显原始值或解析错误。维护为真时仍保持 skipped 反馈且不启动。
- **移除旧测试直接写全局冷却变量**：删除迟滞测试对 `lastStartFailTime` 的直接赋值/恢复，改由 `TestImportReapplyColdStartCooldownSubprocessBothBackends` 启动同一测试二进制的有界子进程（SQLite 与私有 PG17 各一真实后端），在子进程内占用 `Core.Start` 的真实本地回环入站端口触发启动失败：
  - 首次 `Reapply` 返回脱敏 `CORE_APPLY_FAILED`，核心未运行、guard 已释放，持久 pending 的 Attempts/LastError 与无关失败任务的预算完全不变，批次不被误标 applied。
  - 立即释放占用端口后的下一次 `Reapply` 仍在真实冷却窗口内返回 skipped cooldown，不启动核心且不改写未关联重试预算。
  - 父进程有界回收子进程并断言 `IMPORT_COOLDOWN_BACKEND_MARKER=sqlite|postgres` 与子项 PASS 标记；维护、nil-core、在线长流原控制仍保留。

## Reapply 去重与状态读取区分

- **共享加载/验证/收敛**：新增 `loadImportBatchForReapply` 统一加载批、归属、结果身份与证据校验；新增 `recordReapplyAndEnrich` 统一记录后标记 Replayed/补链；新增 `reapplyAppliedBatchReadOnly` 统一已 applied 批次只读对账（含旧 version 0 兼容）。`Reapply` 与 `reapplyThroughStoppedColdStart` 复用这些函数，消除多条 `releaseGuard→record→Replayed→Enrich→return` 重复链与重复批次/状态读取。
- **guard 范围与错误语义**：停核 guard 只覆盖锁内加载/归属/版本/证据复验与真实 `startCoreLocked(false)`，在记录状态、Enrich、错误返回前释放；不再递归调用 `Reapply`（锁内发现已 applied 时释放 guard 后走只读对账）；所有错误返回不做无用补链。启动后状态读取失败明确返回 `DB_ERROR`（`unable to verify the core apply state after start`），与核心成功但未能确证该版本的 `CORE_APPLY_FAILED` 区分；锁内重新核验归属版本保持。
- **纯结果读取**：`service/core_apply.go` 仅把原 `CoreApplyResultOf` 已读取状态的纯计算提取为 `coreApplyResultFromState(state,version)`，既有 `CoreApplyResultOf` 全套行为不变；Reapply 用同一已读状态/纯函数推导启动前后结果，避免对同一版本再次读取状态。

## 验证日志与边界

- 红灯：`tmp/05-apply/round18_red_base.log`（基线 `2ac3806` 上确认竞争/重放换批/空结果/维护读取/真实冷却测试失败，证明修复前红灯）。
- 逐项验证：`round18_item1_tests.log`（确认竞争、换批与空结果、旧版兼容及状态竞争双库通过）；`round18_item2_tests.log`（维护读错误与 SQLite/PG17 真实端口冲突冷却子进程通过）。
- 最终定向双库 race：`round18_target_race_dual.log`（SQLite + 私有 PG17 UTF8 Unix socket 禁 TCP，`-race -count=1 -v`：37 顶层 PASS、54 子测试 PASS、1 helper 顶层 SKIP、0 FAIL、0 DATA RACE；覆盖 `TestImport*`、`TestCoreApplyImport*` 与 `TestCoreApplyMergedReloadConfigFailureStillRevokes`，含真实冷启、版本竞争、applied 状态竞争、重放、Commit 未知、维护/nil/long-stream 控制）。
- 检查：`round18_build.log`、`round18_vet.log`、`round18_gofmt.txt`、`round18_diff_check.txt` 通过；私有临时 PG17 已停止。
- **边界**：仅定向测试，未跑全包/容量/02A 固定端口/外网；SQLite 仅语义回归，PG17 提供真实锁/冷启与端口冲突证据；跨写者 API/Import 联合交错、06B 挂接、其他协议/手工 auth_user 及最终规模验证仍未覆盖，不能据此宣称可发布。

---

# 第八轮分支合并：Import 隐式默认原因、诊断脱敏与出站分块批插

## 合并核对与提交

- 起点：`007d92c6d975161aa16c0e6eac2f64ba96d22e41`（干净）。
- 唯一授权合并：`git merge --no-ff --no-edit b22e64b010b87eee0e9653bb5bd30499a298663e`，生成 `c18dffdd8679de1dbe3dabf2c9dc8e8d05b0b2ed`；双亲严格为 `007d92c6...` 与 `b22e64b0...`，合并树严格为 `38c6f3aad6e03eea7c6d2b644b2aa405cfadfe30`。
- 合并前核对：双方干净、唯一最佳祖先 `7ef1a30e90ce9ebd28d3e35acc766ca36dbe2924`；非合并提交去空去重后 `007d92c..b22e64b` 42 个文件、`b22e64b..007d92c` 9 个文件且无交集；两区间无 merge 提交；按 Go AST 检查两边同包（含 `_test.go`）顶层名称无新增冲突；合并后单侧改动 blob 与对应父提交完全一致。
- 本轮分项提交：
  - `f2c8c36d3ce6f9da4d531a5d17bc8f1d6dcf527a` `fix(core-apply): preserve implicit-default import rejection reason`
  - `b2eed1006cf408458b9655637d2e9785e88a529f` `test(core-apply): sanitize import failure diagnostics and helper output`
  - `4a8dca1f7248fcb3472ee4e53ef7866d6d6d3856` `perf(core-apply): batch inserted import outbounds with exact id verification`
  - 本文件所在文档提交。
- 写区：`service/import_nodes.go`、`service/core_apply_import_safety_test.go`、新增 `service/core_apply_import_batch_test.go`、`docs/100k-apply.md`；额外仅授权 `service/egress_bindings.go` 的 `routeFirstDefaultConflict` 可判定错误包装与共享构造点，保留原错误文本和路由行为；未改 API/05 主体/全局锁/schema/旧断言/其他模块。

## 隐式默认绑定原因保留

- 根因：`CreateImportBindings` 早于 `prospectiveConfig` 触发 route 约束冲突，原 `routeFirstDefaultConflictError` 返回普通错误；`writeBatch` 用字符串兜底吞成 `unable to create imported bindings`，正式 Import 丢失 `route.final` 原因，dry-run 仍正确。
- 修复：`routeFirstDefaultConflictError` 返回最小可识别 `*routeFirstDefaultConflict`（`Error()` 原样转发原消息文本，不改变其他路由校验/调用行为）；`writeBatch` 仅用 `errors.As` 识别该领域错误并返回固定安全原因 `route.final is unset and the first outbound would be exclusively bound; set route.final before saving`，保留 `DB_ERROR` 错误码与既有其余绑定错误（含已独占绑定）原路径，不返回底层任意 err/SQL、不新增字符串猜测。
- 新增 `TestImportImplicitDefaultConflictKeepsDomainReasonBothBackends`：双库 dry-run 与正式均拒绝且原因含 `route.final`、不含绑定包装/SQL；快照前后覆盖客户、出站、绑定、批次、订阅组/成员、`changes` 审计、`client_inbounds`、用途、配置、05 状态与 LastUpdate 全部无残留，guard 释放。既有 `TestImportRejectedWhenImplicitDefaultWouldBeBound`、`TestImportBindingConflictRollsBackWholeTransaction` 保持不改并通过。
- 首红：`round19_red_item1.log`（合并基线双库失败 `expected implicit-default rejection, got unable to create imported bindings`）；绿证：`round19_item1_green.log`。

## 失败诊断与子进程输出脱敏

- 复核 round18 新增与本次新增测试的失败输出：新增安全摘要 `importSafetySafeResultSummary`/`importSafetySafeErrorSummary`/`importSafetySafeBatchSummary`/`importSafetySafeViewSummary`/`importSafetySafeStateSummary`/`importSafetySnapshotDiff`，仅保留布尔、状态、计数、长度、attempts/是否有错误与安全 marker，不再打印 `res/batch/view/firstRes/secondRes/pending/state` 的 `%+v`、链接、订阅 ID/短码、请求/结果文本或原始 SQL。
- 冷却子进程：helper 失败信息与汇总均改安全摘要，输出安全阶段标记 `IMPORT_COOLDOWN_SAFE_FIRST_CONFLICT`、`IMPORT_COOLDOWN_SAFE_COOLDOWN`、`IMPORT_COOLDOWN_BACKEND_MARKER` 与 Go 测试 PASS；父进程不再把 `CombinedOutput` 原样打印或并入失败，只断言/记录首次端口冲突、两个真实后端业务标记、冷却阶段标记和子项 PASS 的布尔结果。首次真实端口冲突、guard 释放、持久预算/无关重试预算不变、释放端口后立即冷却不启动等断言保持。
- 绿证：`round19_item2_green.log`（SQLite+私有 PG17 真实子进程均输出 marker/firstConflict/cooldown/pass）；未改旧断言。

## 实际 Import 阶段 SQL 计数与出站分块批插

- 新增 `TestImportSQLPhaseCountsScaleBothBackends`：以真实 `ImportService.Import`（非手工 helper 调用）跑 1/100/1000 节点双库；GORM Trace 仅按语句头归类阶段并计数语句数与影响行数，测试前重置 logger、夹具准备查询不计入，失败仅输出阶段/计数安全摘要。逐项核对 DB 实际稳定 ID、精确 tag 映射、响应条目、客户端/绑定 JOIN、批次行、订阅组/成员、审计增量与单事务成功。
  - 修前首红：`round19_red_item3_sql.log`（SQLite+PG17 下 100/1000 节点 `insert.outbounds` 为 100/1000 条，均失败；1 节点通过）。
  - 修后阶段计数（双库完整日志保留在 `round19_target_race_dual.log`）：
    - 出站写入：SQLite 1/1/2 条、PG 1/1/2 条（row affected 分别 1/100/1000），不再随节点线性增长。
    - `select.outbounds`：SQLite 6/6/11、PG 6/6/11（含校验/绑定/精确 tag 回读）；总 SQL 语句：SQLite 56/353/3073、PG 61/358/3080。
    - 未改动的逐人路径仍按原规模增长并在日志中报告：`insert.subscription_members` 1/100/1000、`select.subscription_members` 2/200/2000（主导 1000 节点总数）；本轮不修改这些路径。
- 实现：`saveImportedOutbounds` 仅替换 `writeBatch` 中逐条 `tx.Create(outbound)`。使用既有 `copyDataBatch`（500）经 `tx.CreateInBatches(outbounds, copyDataBatch)` 分块批插；检查返回 `RowsAffected == len(outbounds)`；随后按稳定精确 tag 分块（500）有界 SELECT 回读 `id, tag`，校验每块行数、非零且唯一稳定 ID、精确 tag 映射与无重复，再将回读 ID 回填到 `prepared.outbounds` 顺序，供后续绑定与 v17 `outboundIds` 证据使用，不猜连续 ID/不依赖 GORM 返回顺序。保持同一事务、原有锁序、版本/批/审计与最后 05 登记、幂等、旧成功响应、外部 JSON 与事务边界；不返回底层 err/SQL。
- 新增 `TestImportOutboundBatchInsertCrossChunkFailureBothBackends`：501 节点触发第二块前由测试内 GORM create 回调注入失败，真实 Import 返回固定 `DB_ERROR`（不含注入/SQL），`outbounds` 仅尝试 2 次 create 后整笔回滚，快照确认无客户/出站/绑定/批次/订阅/审计/配置/状态残留且 guard 释放。
- 最终定向双库 `-race -count=1 -v`：`round19_target_race_dual.log`（40 顶层 PASS、60 子测试 PASS、1 helper SKIP、0 FAIL、0 DATA RACE；覆盖全部 `TestImport*`、`TestCoreApplyImport*`、非导入 reload 对照 `TestCoreApplyMergedReloadConfigFailureStillRevokes` 及新增测试）。

## 边界与未证明项

- 仅改授权文件；未修改 API、前端/真实面板、核心锁/全局协议、05 主体、schema 或旧测试断言；未启动真实面板，因此“面板 maintenance=true 与两个不同随机回环端口”前置条件在本轮 service 级测试中未触发，inbound 使用既有随机回环端口且 core 为 nil/禁用状态，未访问外部网络/2095/真实凭据。
- 只跑受影响定向导入测试及新增 1/100/1000 节点测试，未跑整包、5万/10万规模、容量/固定端口/正式 Release；SQLite 仅语义回归，PG17 证据来自私有 UTF8 Unix socket 禁 TCP 临时实例（已停止）。
- 跨写者 API 与 Import 联合交错、旧手工 auth_user/其他协议路径、06B 挂接及真实面板/最终规模验证仍未覆盖；出站回读引入有界精确 tag SELECT，其他逐人路径（如订阅成员查询）仍在日志中呈线性增长且按要求仅报告未改；不能据此宣称可发布。

---

# 第九轮收口：登记错误领域分类与配置读取混同边界

## 起点、范围与提交

- 起点：`7bf08e0895fb620552caec20bd1949b1ae113fdd`（干净，不合并其他提交；整合层 `165c497` 不在此树）。
- 本轮分项提交：
  - `0deec7da9742aa9e2696e91a78349986651706d8` `test(core-apply): cover registration error masquerade and last-SQL constraints`
  - `7394986aae77496ca9e5dd7d7344279f3b7ef5a8` `fix(core-apply): classify registration errors by domain type`
  - 本文件所在文档提交。
- 写区严格为 `service/core_apply.go`（仅 `RegisterCoreApplyTx` 版本冲突与 `preValidateCoreApplyTx` 既有 `configuration rejected`/`invalid ...` 错误构造及最小类型）、`service/client_resource_apply.go`（仅 `clientRegisterCoreApplyTx`）、`service/import_nodes.go`（仅 `importRegisterFailure`）、新增 `service/core_apply_registration_error_test.go`、`docs/100k-apply.md`；未改业务逻辑、路由、事务/锁序、重试、版本登记时机、API/响应格式、运行时诊断或旧测试。

## 登记错误改为产生点领域类型

- **最小领域错误**：`service/core_apply.go` 新增 `coreApplyVersionConflictError` 与 `coreApplyConfigRejectedError`，分别用原 `common.NewErrorf`/`common.NewError`/`common.NewErrorf` 构造并转发 `Error()`（含原有换行/标签文本）与 `Unwrap()`；未改动其他错误系统。
  - `RegisterCoreApplyTx` 的 `ExpectedVersion` 不符仅返回 `coreApplyVersionConflictError`，文本仍为 `core apply version conflict: expected %d, current %d`。
  - `preValidateCoreApplyTx` 仅在原有拒绝构造点包装：ReloadConfig 整配置拒绝 `configuration rejected: invalid core config`、`invalid inbound/outbound/endpoint/service %q: configuration rejected`（含 `renderInboundConfig` 错误与各 `Validate*` 失败），文本逐字保持。`load*ByIDsTx` 查询错误、`row.MarshalJSON()` 错误等仍原样返回未包装，不全面包装底层 DB 错误。
- **调用方精确分类**：
  - `clientRegisterCoreApplyTx` 删除英文子串判断，改用 `errors.As(err, *coreApplyConfigRejectedError)` 仅将真正配置拒绝映射为既有 `CONFIG_INVALID`（`the resulting configuration is invalid; no changes were committed`），其他统一走 `clientDBError` 固定脱敏 `DB_ERROR`（`database operation failed; no changes were committed`）。
  - `importRegisterFailure` 删除英文子串判断，`errors.As` 区分版本冲突（固定 `DB_ERROR` `core apply version conflict; the import was not committed`）与配置拒绝（固定 `CONFIG_INVALID` `the resulting configuration could not be registered for core apply`），其他统一固定 `DB_ERROR` `the import could not be registered for core apply`；不输出底层任意 err/SQL。
  - `ConfigService.Save`/`RunCoreApplyTx` 等外部调用者仍收到原错误文本；错误类型可穿过 `fmt.Errorf("...: %w", err)` 包装保留分类。

## 配置构造与 renderInboundConfig 既有混同证据（未跨写区修改）

- **已查清事实**：`preValidateCoreApplyTx` 的 ReloadConfig 分支调用 `ConfigService.getConfigFromDB`（`service/config.go`），其内部 `readBaseConfigFromDB`、各资源 `GetAllConfig`、`injectManagedRouteRules` 的存储读取错误都会被本函数转换成 `configuration rejected: invalid core config`；本轮仅按原有语义赋予类型，所以这类配置构造阶段的 DB 读取错误仍会归为 `coreApplyConfigRejectedError`（客户端/Import 得 `CONFIG_INVALID`）。探针日志 `tmp/05-apply/round20_conflation_probe.log`：双库对 `settings` 查询注入错误后走 `getConfigFromDB` 路径，`faultHits=1` 且客户端返回 `CONFIG_INVALID`。
- **已查清事实**：`preValidateCoreApplyTx` 的 per-inbound 分支调用 `InboundService.renderInboundConfig` → `addUsers` → `fetchUsers`（`service/inbounds.go` 的原始 SQL 存储读取）；其返回错误与 `ValidateInboundConfig` 失败一样被转换成 `invalid inbound %q: configuration rejected`，同样归为配置拒绝类型。
- **处理边界**：区分这两类存储读取错误需要改 `service/config.go`/`service/inbounds.go`（或改变旧错误契约/跨写区错误分类），不在本轮授权写区；未做跨写区修改、未宣称全部 DB 错误已区分。只有登记路径上未被上述旧构造混同的错误（如 `loadCoreApplyStateTx`/`saveCoreApplyStateTx`、`load*ByIDsTx`、`MarshalJSON` 等）保持未类型化并由调用方脱敏为 `DB_ERROR`；本轮测试注入的是这类设置状态登记写入错误。

## 定向测试与验证证据

- 新增 `service/core_apply_registration_error_test.go`（仅测试文件，无生产 hook）：
  - 客户端双库冷/热：冷空状态与既有 running-core/客户/version 状态下，在真实 `ClientResourceService.CreateClient` 登记读取 `settings` 路径注入含 `configuration rejected`/`invalid inbound`/`invalid outbound`/`version conflict` 全部英文伪装的 DB 错误；返回值均为固定脱敏 `DB_ERROR`，不误报 `CONFIG_INVALID`/版本冲突、不含 sentinel/SQL；客户/关系/用途/绑定/审计/state/version/pending/LastUpdate 快照全不变、Box 不变、guard 释放。
  - Import 双库冷/热：冷库 `saveCoreApplyStateTx` 插入与热库已有 state 行的更新真实路径分别注入同款伪装 DB 错误；均为固定默认 `DB_ERROR`，不误报配置无效/版本冲突，批次/客户/出站/绑定/订阅/审计/配置/state/LastUpdate 全无残留、guard 释放；另含原 `route.final` 隐式默认 Import 拒绝控制，行为与无残留保持。
  - 正例与包装分类：实际坏 outbound/坏 inbound 配置产生逐字原错误文本并映射 `CONFIG_INVALID`；实际 `ExpectedVersion` 不等产生逐字原版本冲突文本并映射客户端脱敏 `DB_ERROR` 与 Import 版本冲突契约；用 `fmt.Errorf("%w", err)` 包装坏配置/版本冲突/伪装 DB 错误后 `errors.As` 分类仍正确（伪装 DB 仍默认 `DB_ERROR`）；检查错误文本与无状态写入。
  - 既有路径控制：`ClientBatch` 批量缺 mixed 保持原 `CONFIG_INVALID`/文案且无业务、state、审计、幂等残留；Import 原有隐式默认失败保持；新增/既有单客测试覆盖。
  - 注册最后 SQL：通过测试内 GORM Trace（仅记录阶段）与提交 seam 在真实 `ClientResourceService.CreateClient`、`ClientBatch` 与 Import 冷/热路径的 commit 前瞬间捕获最后 SQL 阶段，均为 `insert.settings`/`update.settings`（coreApplyState 写入），确认登记仍为提交前最后数据库操作且版本/幂等正确。
- 红灯（修复前）：`tmp/05-apply/round20_red_registration.log`（SQLite+PG17 双库冷/热客户端伪装误报 `CONFIG_INVALID`、冷/热 Import 伪装误报版本冲突、包装伪装错误误分类；控制项通过）。
- 绿灯（修复后）：`tmp/05-apply/round20_green_registration.log` 本轮新增全部双库通过；最终定向双库 `-race -count=1 -v`：`tmp/05-apply/round20_target_race_dual.log`（13 顶层 PASS、28 子测试 PASS、0 FAIL、0 DATA RACE；覆盖本轮新增及 `TestCoreApplyExpectedVersionRejectsAndRollsBack`、`TestCoreApplyRunTxWithDynamicRequestAndSharedValidation`、`TestCoreApplyPlanVisibleInRealSaveAndNotPollutingNextTx`、`TestCoreApplyImportUnifiedRecoveryAndRetry`、`TestClientResourceApplyPrevalidationAndCommitFailureRollback`、`TestClientBatchCreateMissingMixedRejected`、`TestImportRejectedWhenImplicitDefaultWouldBeBound`、`TestImportBindingsDryRunReplayAndApplyFailure`）。
- 环境与检查：私有临时 SQLite（WAL/默认持久性、077 目录）与 PG17 UTF8 Unix socket 禁 TCP（目录 077，`fsync=on`、`synchronous_commit=on`、`full_page_writes=on`），未触碰现场/2095/真实凭据/公网/完整面板；`round20_build.log`、`round20_vet.log`、`round20_gofmt.txt`、`round20_diff_check.txt` 通过；临时 PG17 已停止。
- **未证明边界**：仅受影响定向导入/客户/登记测试，未跑整包、容量、5万/10万或真实面板；SQLite 仅语义回归，PG 证据来自私有 PG17；配置构造与 `renderInboundConfig` 的存储错误混同仍如上未区分（需跨写区授权），运行时重试/错误摘要、跨写者锁/路由协议、旧手动 auth_user/其他协议与最终规模验证未覆盖；不能据此宣称可发布。

---

# 第十轮收口：配置存储读取错误与内容拒绝分离

## 起点、裁决与提交

- 起点：`5a16d707ef392f8b80c0f72d8eb396ef64150814`（干净，不合并其他提交）。
- 协调者对 `fetchUsers` SQL 边界的裁决：收窄采纳方案 A——不改现有 SQL 投影与条件、不加额外查询或预处理；用 `sql.NullString` 接收 NULL，优先保留 GORM 单次 Scan；仅查询成功且明确 NULL（缺 mixed、协议显式 null）按配置拒绝；查询/遍历/扫描/关闭错误固定脱敏 DB_ERROR 且不返回部分用户；非 NULL 后续内容还原、协议构造、Validate 失败仍按原配置拒绝；SQL JSON 函数先于应用层报错的损坏存储 JSON 归查询失败 DB_ERROR（仅查询失败，不断言底层存储故障或可重试，不按英文/驱动类型/宽范围 SQLSTATE 猜，不为此拉全量 config）。
- 分项提交：
  - `4d2c4b1` `test(core-apply): cover config storage read and content contrast`
  - `7d150f8` `fix(core-apply): separate config storage reads from content rejection`
  - 本文件所在文档提交。
- 写区严格为 `service/core_apply.go`（登记预验/错误类型及状态读错误链）、`service/inbounds.go`（GetAllConfig/fetchUsers）、`service/{outbounds,services,endpoints}.go` GetAllConfig、`service/egress_bindings.go` injectManagedRouteRules 的 loadBindingRules 读取错误、必要时测试文件与本文档；`service/config.go`/`service/client_resource_apply.go` 现有传播与 errors.As 分类已足够，未改动；`service/import_nodes.go` 及其预处理/绑定分支未改。未改 SQL、事务、锁序、重试、运行时诊断、auth/路由或业务行为，也未改旧断言。

## 产生点错误链与分类

- **最小领域类型与错误链**：`core_apply.go` 的 `coreApplyVersionConflictError`/`coreApplyConfigRejectedError` 改为内嵌 `error` + `Unwrap`（明显压短上一轮包装并保持 Error()/原文本契约）；新增 `storageReadError{error}`（Error() 透传原错误文本、Unwrap 保留原因，其他调用者语义不变）与 `coreApplyStorageReadFailure{error}`（Error() 固定 `core apply database read failed`，Unwrap 保留底层链）。
- **确知存储读取产生点统一标记**：
  - `readBaseConfigFromDB` 读取 `settings.config` 的查询错误包裹 `storageReadError`。
  - `InboundService.GetAllConfig`、`OutboundService.GetAllConfig`、`ServicesService.GetAllConfig`（含 `Preload("Tls")` 的主查询错误）、`EndpointService.GetAllConfig` 的查询错误包裹 `storageReadError`；其后的 `MarshalJSON`、`addUsers` 等非存储内容/构造错误保持原样。
  - `injectManagedRouteRules` 仅在 `loadBindingRules` 读取失败处包裹 `storageReadError`；route/rules JSON 解析与后续构造错误保持原样。
  - `fetchUsers`：SQL 文本/条件/投影不改，`Scan` 目标改为 `[]sql.NullString`（两库均验证可正确接收 NULL）。`Scan` 返回的查询/遍历/扫描/关闭错误统一包裹 `storageReadError`（GORM 单次 Scan 已处理 rows.Err/rows.Close，错误时不返回部分用户）；成功结果中任一 `!Valid`（缺 mixed、协议显式 null）返回非存储内容错误（配置拒绝）；非 NULL 的 Shadowsocks 还原/JSON/协议构造错误仍原样返回（配置拒绝）。
  - `loadCoreApplyStateTx`/`saveCoreApplyStateTx` 的 GORM 读写错误同样包裹 `storageReadError`；`RegisterCoreApplyTx` 对 preValidate/状态读写的 `storageReadError` 统一返回固定安全错误。
- **preValidate 分流**：`ReloadConfig` 的 `getConfigFromDB` 错误与局部 `renderInboundConfig` 错误仅在 `errors.As(storageReadError)` 时返回固定安全 `coreApplyStorageReadFailure`，其余（坏 base/route JSON、配置构造、协议 Validate、显式 NULL 等）仍走原 `coreApplyConfigRejectedError` 固定拒绝文案；`loadInbounds/Outbounds/Endpoints/ServicesByIDsTx` 查询错误也映射固定安全失败。损坏 base JSON 仍 `CONFIG_INVALID`；缺 mixed/显式 null 仍 `CONFIG_INVALID`；损坏存储 client JSON 的 SQL JSON 函数查询错误归 `DB_ERROR`（裁决范围内的查询失败，不能据此判定底层存储坏或可重试）。
- **外层脱敏边界**：`clientRegisterCoreApplyTx` 仍仅把 `coreApplyConfigRejectedError` 映射 `CONFIG_INVALID`，其余返回固定 `clientDBError`；`ConfigService.Save` 直接返回的登记错误现在对 preValidate/状态存储错误为固定 `core apply database read failed`，不携带原始 DB 文本/SQL/DSN，且 `clientDBError` 日志也只见安全固定文本；`Unwrap` 仍可检查底层原因。Import 原有失败契约未改（既有默认固定 DB_ERROR 路径自然覆盖）。

## 双库正式对照与验证证据

- 保留探针：`tmp/05-apply/round21_mixed_probe.log`（原缺 mixed/坏存储 JSON/合法配置探针）、`tmp/05-apply/round20_conflation_probe.log`。
- 正式新增测试（`service/core_apply_registration_error_test.go`，双库）：
  - `TestCoreApplyRegistrationConfigReadFaultsBothBackends`：`full-config-resource-reads` 对 `settings`、`inbounds`、`tls`（Inbound Preload）、`outbounds`、`services`、`endpoints`、`client_egress_bindings` 的真实读取故障逐项双库命中，均返回固定 DB_ERROR、无写入、无故障后额外 SQL、无快照/state 残留；`local-render-fetch-users-read` 命中局部 `renderInboundConfig`→`fetchUsers` Raw 读取故障同样分类；`bad-base-config-json-control` 真坏 JSON 仍 CONFIG_INVALID；`config-service-save-direct-boundary` 验证旧 `ConfigService.Save` 直接返回固定安全错误、无原始注入、无 SQL 后续、无配置/审计/state 残留。
  - `TestCoreApplyRegistrationFetchUsersContentAndStorageContrastBothBackends`：正式双库对照 valid（成功 handle 版本 1、回滚无残留）、missing mixed（CONFIG_INVALID）、explicit null（CONFIG_INVALID）、corrupt stored JSON（查询错误 DB_ERROR、无原始细节）、真实 Raw 读取故障（DB_ERROR、无部分用户/残留）；每次登记事务回滚核对快照不变、guard 释放。
- 既有回归：真坏 inbound/配置 JSON、显式 ExpectedVersion 冲突、包装分类、单客/批量缺 mixed/Import 原有隐式默认失败、登记最后 SQL 约束全部保留并通过；凭据与 BLOB 回归 `TestAddUsersReadsJSONBLookalikeInbounds`、`TestEnabledClientNamesReadsJSONBLookalikeInbounds`、`TestRuntimeUsersDeriveShadowsocksKeysPerMethod`、`TestRuntimeUsersUseIndividualCredentials`、`TestRuntimeUsersKeepLegacyCredentialWithoutUUID`、`TestRuntimeUsersKeepCustomShadowsocks2022Key` 均通过。
- 日志（`tmp/05-apply/`，不提交）：红灯 `round21_red_conflation.log`（修复前全配置资源读/局部 render/ConfigService.Save/损坏 JSON/真实读错误报 CONFIG_INVALID 或返回配置拒绝）；中间绿 `round21_green_conflation.log`、`round21_registration_all_green.log`；最终定向双库 `-race -count=1 -v`：`round21_target_race_dual.log`（21 顶层 PASS、34 子测试 PASS、0 FAIL、0 DATA RACE，覆盖全部 `TestCoreApplyRegistration*` 及上述旧回归/凭据 BLOB 测试）；`round21_build.log`、`round21_vet.log`、`round21_gofmt.txt`、`round21_diff_check.txt` 通过。
- 环境：SQLite 077 临时目录 WAL/默认持久性；PG17 UTF8 私有 077 Unix socket 禁 TCP，`fsync=on`、`synchronous_commit=on`、`full_page_writes=on`；已停止临时 PG17。无现场/2095/真实凭据/公网/完整面板/其他树/新增智能体/版本/main/推送发布。
- **未覆盖边界**：`Import` 的 `prospectiveConfig` 等独立入口未修改（沿用原行为/文案，现有 Import 回归通过）；非注册直接调用 `GetConfig` 等仍保留原错误文本语义（`storageReadError` 透传）；损坏存储 JSON 在 SQL JSON 函数层的查询错误只表示查询失败，不能断言底层存储故障或可重试；仅受影响定向测试，未跑整包、容量、真实面板、5万/10万或外网；SQLite 仅语义回归，PG 证据来自私有 PG17；跨写者 API/Import 联合、其他协议/手工 auth_user 与最终规模验证仍未覆盖，不能据此宣称可发布。

---

# 第十一轮收口：PG 状态锁/写错误安全边界、Recorder 实证与 fetchUsers 精简

## 起点、提交与写区

- 起点：`84180804c095b3caccc624c5ed75707a2f64d1d5`（干净，不合并其他提交）。
- 分项提交：
  - `f69046c25a8d8daa2c2310cb09ecec6f2f5fa07e` `test(core-apply): cover PG state lock, state writes and real tx SQL evidence`
  - `c2a8e901dc9ef828f3dd507ef93351581c4814db` `fix(core-apply): sanitize state lock/write failures and trim fetchUsers copy`
  - 本文件所在文档提交。
- 生产写区仅 `service/core_apply.go`（登记/状态锁读写错误边界与类型）与 `service/inbounds.go:fetchUsers`；`service/client_resource_apply.go` 现有 `errors.As` 分类无需修改；未改 SQL、调用次数、锁序、事务、重试、运行时诊断、API、Import、其他模块或原业务断言。

## 状态锁/读/写错误边界与统一安全处理

- **遗漏根因与修复**：`lockCoreApplyStateTx` 的 PG `SELECT pg_advisory_xact_lock(1414089025, 5)` Exec 错误原先原样返回，经 `loadCoreApplyStateTx(lock=true)` → `RegisterCoreApplyTx` → `ConfigService.Save` 暴露到 API/日志；现 `lockCoreApplyStateTx` 在 Exec 出错时包裹 `storageOperationError`（Error() 透传原文供其他调用者，Unwrap 保留链），`RegisterCoreApplyTx` 通过单一 `coreApplyStorageFailureOf` 统一把 `storageReadError` 映射固定 `coreApplyStorageReadFailure`（`core apply database read failed`）、把 `storageOperationError` 映射固定中性 `coreApplyStorageOperationFailure`（`core apply database operation failed`）；两类均保留 `Unwrap` 使 `errors.Is` 可跟踪原始错误。
- **状态写语义区分**：`saveCoreApplyStateTx` 的初始状态读取查询仍为原有读错误链（保留现有读错测试固定文案）；Create/Update 写失败改用 `storageOperationError` → 中性“database operation failed”，不再误称 database read failed。`loadCoreApplyStateTx` 普通查询读取保持读错误链；锁失败走操作错误；锁后状态行内容错误（duplicate/invalid JSON）保持原内容错误不误报 DB。
- **登记处边界**：`RegisterCoreApplyTx` 对 preValidate、状态锁、状态读写统一安全处理；`ConfigService.Save` 直接返回固定安全错误（不携带原始 DB 文本/SQL/DSN/sentinel），`clientDBError` 日志仅见固定安全文案，客户端/Import 既有 `DB_ERROR`/`CONFIG_INVALID` 响应码与文案契约不变；非登记调用者（如直接 load/save 状态）仍收到原 Error 文本（仅类型包装可 Unwrap），版本/配置拒绝原有契约未改。登记预验其他直接 DB 读取（load*ByIDsTx、配置/资源/绑定/fetchUsers）继续沿用上一轮读取错误链。
- **PG 锁原红与绿证**：`TestCoreApplyRegistrationPGStateLockFault` 在真实旧 `ConfigService.Save` config edit 登记阶段用 GORM `Raw().Before("gorm:raw")` 只按精确 key5 SQL 命中注入伪装 sentinel（不保存/打印 SQL 或错误原文；其他 Raw 经计数确认未拦截，含路由锁），红线见 `round22_red_lock.log`（旧实现返回原始 sentinel 文本）；修复后返回固定 `core apply database operation failed`，`errors.Is(saveErr, sentinel)` 为真，快照/配置/审计/state/LastUpdate 回滚无残留且 guard 释放。
- **状态写错误文案测试**：`TestCoreApplyRegistrationStateWriteOperationMessageBothBackends` 双库覆盖 cold state Create（经 `ConfigService.Save`）与既有 state Update（直接 `RegisterCoreApplyTx`）注入伪装 sentinel，均验证固定中性安全文案、非 read 文案、`errors.Is` 保留、无残留/无后续写 SQL。

## Recorder/SQL 证据修正与 fetchUsers 去重

- **fetchUsers**：保留既有 SQL 投影与条件不变、使用 `[]sql.NullString` 单次 GORM Scan 接收 NULL；删除中间 `[]string` 整表切片，直接在原构造 `usersJson` 的循环中检查 `!raw.Valid`（返回内容拒绝错误）后取 `raw.String`；非 NULL 的 Shadowsocks 还原/协议构造错误仍原样走配置拒绝；空结果保持原 `var usersJson []json.RawMessage` nil 语义与协议行为。
- **Recorder 修正**：原测试在 `tx := db.Begin()` 后才替换 `db.Logger`，GORM Session 已复制 Config，导致 recorder 未真正看到 tx SQL、`writes==0/afterErr==0` 为空证；现所有相关测试在 Begin 前将 logger 装到将执行事务的 db/Session（Save 直接路径同样先装 logger），并新增分类阶段 `lock.advisory`（明确认知 PG advisory lock）与 `unknown` 计数。
- **故障注入与正证据**：查询/表扫描故障改在 `After("gorm:query"/"gorm:row")` 注入并关闭扫描行，使实际 SQL 构建/执行且 GORM Trace 记录命中错误；每条资源读取/局部 render/保存边界/对比故障均断言 `statements>0`、`errorTraces>0`（适用处）、`unknown==0`、`hits>0`、`writesAfterErr==0`，不再依赖零值或忽略未知分类；TLS 嵌套 preload 允许至多一个外层错误 Trace 且要求 `afterNormal==0`，明确不把该外层 Trace 当成额外 SQL 执行；回调/记录器只保存阶段分类与计数，不保存或打印原 SQL/错误/凭据。
- **双库对照**：正式测试继续覆盖合法配置、缺 mixed、显式 null、损坏存储 JSON（SQL JSON 函数查询错误 DB_ERROR）、真实 Raw 读错、全配置各资源读取、局部 render、ConfigService.Save 边界、真坏配置/版本冲突/登记最后 SQL 与 Import 回归；凭据/BLOB 回归（`TestAddUsersReadsJSONBLookalikeInbounds`、`TestEnabledClientNamesReadsJSONBLookalikeInbounds`、Shadowsocks/统一凭据相关 4 项）全部通过。

## 验证日志与环境边界

- 红灯：`tmp/05-apply/round22_red_lock.log`（PG key5 锁旧实现返回sentinel原文；状态 Create/Update 旧实现仍返回 read failed 文案；其余已修读错与对照测试通过）；`tmp/05-apply/round21_mixed_probe.log` 保留。
- 中间绿：`tmp/05-apply/round22_green_lock.log`（4 顶层/9 子测试 PASS）。
- 最终定向双库 `-race -count=1 -v`：`tmp/05-apply/round22_target_race_dual.log`（58 顶层 PASS、87 子测试 PASS、1 helper 顶层 SKIP、0 FAIL、0 DATA RACE；覆盖全部 `TestCoreApplyRegistration*`（含 PG 锁/状态写/recorder 正证据/读错/NULL/坏 JSON/最后 SQL）、全部 `TestImport*`、既有单客/批量/版本/计划控制及凭据 BLOB 测试）。
- 检查：`round22_build.log`、`round22_vet.log`、`round22_gofmt.txt`、`round22_diff_check.txt` 通过；SQLite 077 临时 WAL/默认持久性，PG17 UTF8 私有 077 Unix socket 禁用 TCP，`fsync=on`、`synchronous_commit=on`、`full_page_writes=on`，用后停止。无现场/2095/真实凭据/公网/完整面板/其他树/新增智能体/版本/main/推送发布。
- **边界**：只做定向测试，不跑整包/容量/5万/10万/真实面板/外网；SQLite 仅语义回归，PG 锁/记录证据来自私有 PG17；PG advisory lock 故障按登记读/写错误统一固定安全文案，底层错误仅经 Unwrap 保留；其他模块/直接非登记调用者仍保持原文语义；跨写者 API/Import 联合、手工 auth_user/其他协议与最终规模仍不在本轮验证范围，不能据此宣称可发布。

---

# 第十二轮收口：受管路由绑定关系完整性防御与缺失行证据

## 起点、写区与提交

- 起点：`458ee0b431958ede3fe829173b8cc71439275dc1`（干净，不合并；原 SHA 冻结供 integration）。
- 分项提交：
  - `bf443a31e7e424afae79a243be46982396c062ec` `test(core-apply): cover incomplete managed route relations and literal tags`
  - `f14f7c3c60a36a104bf6911f9631bc78967bae98` `fix(core-apply): fail closed on incomplete managed route bindings`
  - 本文件所在文档提交。
- 生产写区严格为 `service/egress_bindings.go` 的 `loadBindingRules`/`injectManagedRouteRules` 相关最小逻辑（`stripManagedRouteRules` 通过共同读取链自然获得分类）；新增 `service/core_apply_route_incomplete_test.go` 与本文档；未改其他生产文件、helper、SQL 文本/次数、锁序、事务、重试、路由优先级、API、Import 或原断言。

## 实际表关系、现有防线与缺失行成因核查

- **DELETE/INSERT 防线（更正：不等于阻断所有 UPDATE 造孤儿，见下一节）**：核对 `database/data_migration.go:143-146,164-167` 及两库实际 schema：
  - SQLite 建表本身无 FK 约束且 `PRAGMA foreign_keys=0`，但迁移创建了 `trg_client_egress_bindings_client_insert`/`trg_client_egress_bindings_outbound_insert` 阻止插入缺 client/outbound 的绑定，并创建 `trg_clients_delete_client_egress_bindings`/`trg_outbounds_delete_client_egress_bindings` 在删除客户/出站时级联删除绑定。
  - PG 创建 `fk_client_egress_bindings_client`/`fk_client_egress_bindings_outbound` 两个 `ON DELETE CASCADE` 外键，无触发器。
- **实证**：隔离测试库中对停核真实受管 VLESS + Bob 环境先验证正常冷启：受管 A/B 走自有 mock marker 出口，Bob 走合法默认 echo；随后直接 DB 删除某个权威绑定所指向的 outbound 行（未执行正常 API、未删除绑定行）：SQLite/PG 均自动级联删除该绑定（`bindingCount=0`），直接再插入同 client_id/outbound_id 的孤儿绑定均被触发器/FK 拒绝（`orphanInsertRejected=true`）；精确数据库/绑定/identity/出站快照前后一致，恢复原出站行与绑定后快照完全还原且冷启 A/B/Bob 回路线路正常。因此该 DELETE/INSERT 路径无法保留孤儿绑定；但这只证明删除父行级联与插入拒绝，不能推出 UPDATE 重新指向无法制造孤儿——下一节实测 SQLite UPDATE 可制造孤儿。本轮未禁用触发器/外键/强删绑定，不把该路由损坏状态伪称正常 API 可造，也不以任意拨号失败宣称保护；初始错误夹具尝试日志保留在 `round23_red_route_incomplete_initial_fixture.log`。

## 实证缺陷与最小修复

- **实际可造缺陷**：数据库并不阻止 client.name / outbound.tag 被直接改为空串（正常 API 有业务校验，但损坏/历史数据可在不破坏关系约束下存在空字段）。原 `loadBindingRules` 用 `INNER JOIN` 取行，`injectManagedRouteRules` 在生成循环中对 `row.ClientName == "" || row.OutboundTag == ""` 静默 `continue`：该绑定仍被权威表保留却丢失生成规则，客户可能落回默认出口；`stripManagedRouteRules` 也把空字段绑定当作正常规则集合参与校验，ConfigService.Save 的 config edit 分支可在不拒绝的情况下成功。
- **修复**：
  - `loadBindingRules` 保持单次按 `client_id ASC` 的有序读取与相同投影，改为 `LEFT JOIN clients/outbounds`，用 `sql.NullString` 接收可能缺失的 name/tag，保留每一条权威绑定；逐行校验两侧 join 结果存在且 name/tag 非空（`String == ""`，不 `TrimSpace`，带空白字面标签合法），任何缺失/空字段整批返回固定安全内容错误 `managed route bindings reference incomplete client or outbound data`（不包含 tag/名称/JSON/SQL/凭据）。真实查询错误包裹 `newStorageReadError(err)` 继续 05 存储错误链；关系/内容错误不冒充存储读错误。
  - `injectManagedRouteRules` 去掉对 `INNER JOIN`/空字段的静默跳过与二次 `newStorageReadError` 包装，直接传播 `loadBindingRules` 的分类结果；空字段/关系异常整次生成安全失败，不猜出口、不修库、不改默认、不禁用客户，也不丢手工规则。`stripManagedRouteRules` 经同一错误链在写入前整笔失败；既有手工规则/顺序/空白字面标签保留语义不变。
- **双库验证**：`empty-client-name`、`empty-outbound-tag` 在 SQLite/PG 使 inject/strip 均安全拒绝且 `storageRead=false`、错误无 tag/哨兵/SQL/JSON、绑定数不变；`valid-whitespace-literal-and-adjacent-manual-rules` 验证 `" exit-pad "` 字面 outbound 原样生成、前后相邻手工规则与顺序保留、strip 后移除受管规则且保留手工/顶层配置；`query-failure-stays-storage-read-error` 验证 `client_egress_bindings` 读取故障在 inject 与 strip 中均为 `storageReadError` 且 `errors.Is` 可追溯；`config-save-incomplete-binding-keeps-manual-rules` 验证真实 config edit 在空 tag 绑定存在时整笔拒绝、已存手工规则与绑定不变；`missing-relations-blocked-by-production-constraints` 双库验证缺 outbound/client 删除级联与孤儿插入拒绝。

## 验证日志与环境边界

- 红灯：`tmp/05-apply/round23_red_route_incomplete.log`（修复前 empty-client-name/empty-outbound-tag 的 inject 与 strip 均成功返回、strip 查询故障未标 storage、ConfigService.Save config edit 成功；DB 防线子项与空白字面控制通过）；初始夹具尝试日志 `round23_red_route_incomplete_initial_fixture.log` 保留。
- 中间绿：`tmp/05-apply/round23_green_route_incomplete.log`（2 顶层/8 子测试 PASS）。
- 最终定向双库 `-race -count=1 -v`：`tmp/05-apply/round23_target_race_dual.log`（17 顶层 PASS、38 子测试 PASS、0 FAIL、0 DATA RACE；覆盖新增双库关系/空字段/字面/查询故障/config save 测试、`TestCoreApplyRegistrationConfigReadFaultsBothBackends`、`TestBinding*`、`TestConfigSave*`、`TestClientRouteDomainExactManagedRuleStripDualBackend`、`TestClientRouteDomainExactTagCompiledDataPlanePG`、`TestClientRouteDomainRouteValidationGuardsDualBackend`、真实冷启接缝 `TestCoreApplyRouteGuardStoppedMaintenanceRenameDeleteRecreate`、`TestImportBindings*`/`TestImportBindingConflictRollsBackWholeTransaction`/`TestImportRejectedWhenImplicitDefaultWouldBeBound`、`TestCoreApplyImport*`）。
- 检查：`round23_build.log`、`round23_vet.log`、`round23_gofmt.txt`、`round23_diff_check.txt` 通过；SQLite 077 临时 WAL/默认持久性，PG17 UTF8 私有 077 Unix socket 禁用 TCP，`fsync=on`、`synchronous_commit=on`、`full_page_writes=on`，用后停止。未触碰现场/2095/公网/凭据/面板/VM/其他树/新增智能体/版本/main/推送发布。
- **边界**：仅定向测试，不跑整包/容量/5万/10万；SQLite 仅语义回归，PG/触发器证据来自私有 PG17；上轮仅验证 DELETE/INSERT 防线，UPDATE 重新指向可造孤儿的问题由下一节纠正；正常 API 不可制造该损坏状态，空字段损坏/历史数据路径已安全失败；不宣称其他数据库损坏/跨写者/最终规模可发布。


---

# 第十三轮收口：UPDATE 造孤儿实证、正式真启回归与 loadBindingRules 单投影

## 起点、提交与写区

- 起点：`fdf4472cf06737b5738143868ac3277914aeced9`（干净，不合并）。
- 分项提交：
  - `55919e02a063ecebdca796a35f0e24214bfbb4f3` `test(core-apply): add real null/empty and missing-side route binding regressions`
  - `41ddc73136b7bc0eb85e84a37b82eff0d05bee5d` `refactor(core-apply): project managed binding rules in one slice`
  - 本文件所在文档提交。
- 生产仅改 `service/egress_bindings.go` `loadBindingRules` 单投影最小优化（`injectManagedRouteRules`/`stripManagedRouteRules` 沿同一错误链）；测试仅改 `service/core_apply_route_incomplete_test.go`；未改 database/其他生产文件/helper/原断言；归档夹具仅在 ignored `tmp/`，不提交。

## UPDATE 重新指向造孤儿的旧/新候选实测（安全红绿）

- 在 ignored `tmp/05-apply/round24-archive/` 用 `git archive` 精确旧 `458ee0b431958ede3fe829173b8cc71439275dc1` 与候选 `fdf4472cf06737b5738143868ac3277914aeced9`，两侧复制同一私有最小测试差异 `private_test.go`（保留 `private-test.patch`、`bases.txt`，不提交），真实 SQLite `routeGuardSetup` 停核，将已有客户 A 权威绑定的 `outbound_id` 直接 SQL `UPDATE` 到确证不存在的正 ID（不改客户、原出口及路由，不删绑定行）：
  - **旧 458ee0b 红证（`round24_archive_old.log`）**：`UPDATE` `RowsAffected=1`、绑定仍为受损行、客户/原出站/绑定数/identity 均未改；真实 `GetConfig` 与 `StartCore` 均成功、核心运行并创建新 Box；真实数据面探针客户 A 返回合法默认 echo `DIRECT-ECHO`（应为自有 `EXIT-RG-A`），客户 B 仍 `EXIT-RG-B`、Bob 仍 `DIRECT-ECHO`；版本状态 `4/4/0` 未推进；原地恢复绑定后 A=`EXIT-RG-A`、B=`EXIT-RG-B`、Bob=`DIRECT-ECHO` 恢复。补测 `UPDATE binding.client_id` 到确证不存在正 ID 同样被旧候选接受并让客户 A 实测 `DIRECT-ECHO`。
  - **候选 fdf4472 绿证（`round24_archive_new.log`）**：相同 SQLite `UPDATE` 造成同样受损绑定后，真实 `GetConfig`、`StartCore` 均以固定安全内容错误拒绝（`storageRead=false`、`fixedContent=true`、无 sentinel/SQL/JSON/URI），不运行、无新 Box、无水位/状态推进、`GetConfig/StartCore` 后受损绑定与数据库/identity 原样保留；原地恢复原 `outbound_id` 后 exact 快照还原且真实冷启 A/B/Bob 标记全部正确；缺客户 `UPDATE client_id` 同样拒绝并安全返回。
  - **PG17**：两侧实测 `UPDATE client_egress_bindings SET outbound_id/client_id` 到不存在正 ID 均被现有 `ON DELETE CASCADE` 外键拒绝（`outboundUpdateRejected=true`、`clientUpdateRejected=true`、绑定未变）。
  - 结论纠正：第 12 轮“不能产生孤儿”仅适用于 DELETE 级联/INSERT 触发器，不适用于 SQLite UPDATE 重新指向（FK 关闭且触发器不覆盖 UPDATE）；该损坏是直接 SQL 故障注入，不能宣称正常 API 可制造；候选左连接+空/NULL 校验已安全失败，不依赖未来数据库 UPDATE 约束修复。

## 正式永久回归、安全日志与 loadBindingRules 单投影

- **真实 NULL/空字段 GetConfig/StartCore 回归**：`TestCoreApplyRouteIncompleteNullAndEmptyFieldsRealStartBothBackends` 双库复用真实受管 VLESS A/B + Bob 停核夹具，分别将客户 A 名或绑定出站 tag 直接改为 `NULL`/空串，真实 `GetConfig` 与 `StartCore` 均固定安全内容错误拒绝（`storageRead=false`、无原始名称/UUID/tag/SQL/JSON 泄露），核心不运行/无新 Box/无虚假 applied/版本状态与配置/绑定/身份/审计快照均不变；原地恢复原值后 exact 快照还原并真实冷启复核 A/B/Bob 出口标记。
- **历史表左右缺失夹具**：`TestManagedRouteBindingHistoricalFixtureMissingSides` 在独立私有 SQLite 历史最小表（无触发器/FK，不删除/禁用生产约束）验证 `missing-right-outbound`（binding 指向不存在 outbound）与 `missing-left-client`（binding 指向不存在 client）使 `loadBindingRules`/`injectManagedRouteRules`/`stripManagedRouteRules` 全部固定安全内容失败且非 `storageReadError`、无 tag/name/SQL/JSON 泄露；合法按 client_id 排序与空白字面 tag 保留通过。
- **PG FK UPDATE 正式对照**：`missing-relations-delete-insert-blocked` 中 PG 额外断言 `binding.outbound_id`/`client_id` UPDATE 到不存在正 ID 被 FK 拒绝且绑定不变；日志明确 `pgFkChecked` 与 `pgFkUpdateRejected`，SQLite 不伪报 PG 检查。
- **注释与安全错误输出纠正**：将第 12 轮过宽注释/日志改为仅声明 DELETE/INSERT 防线并指出 SQLite UPDATE 漏洞已归档复验；新文件所有 `t.Fatal(err)` 原错误回显改为 `routeIncompleteFatal(stage, err)` 安全阶段/分类摘要（仅错误长度/storageRead/字段布尔，不打印原 SQL/错误/凭据/JSON）；已有测试其余失败输出已审计为布尔/计数/安全 marker。
- **loadBindingRules 单投影**：核查全部调用（injectManagedRouteRules、stripManagedRouteRules、validateBindingsAgainstManualRules、ensureNoBoundImplicitDefault、bindingPairSet）只使用 name/tag，未使用绑定 ID；移除 `managedBindingRule` 的 `ClientId`/`OutboundId` 及 `scanned` 第二份全量切片，改为单次有序 `LEFT JOIN` 直接 `COALESCE(clients.name,'') AS client_name, COALESCE(outbounds.tag,'') AS outbound_tag` Scan 到 `[]managedBindingRule`（按 `client_id ASC`），空/NULL 都变成空串后归属内容拒绝（不 TrimSpace、空白字面合法、不让 NULL 成为存储错误）；真实查询错误仍包 `newStorageReadError(err)` 保留 05 存储错误链；不扩大修改其他 helper。

## 验证日志、环境与边界

- 归档红/绿：`tmp/05-apply/round24_archive_old.log`（旧 SQLite orphan UPDATE 实走默认出口 `DIRECT-ECHO` 红、PG/FK 子项通过）、`tmp/05-apply/round24_archive_new.log`（候选拒绝/恢复与 PG FK 全绿）；可复验 `tmp/05-apply/round24-archive/{private_test.go,private-test.patch,bases.txt,old,new}` 仅 ignored 不提交。
- 正式测试：`tmp/05-apply/round24_formal_preopt.log`（优化前新增正式回归通过）、`tmp/05-apply/round24_green_route_bindings.log`（优化后 4 顶层/13 子测试 PASS）；最终定向双库 `-race -count=1 -v`：`tmp/05-apply/round24_target_race_dual.log`（53 顶层 PASS、91 子测试 PASS、1 helper 顶层 SKIP、0 FAIL、0 DATA RACE；覆盖新增 NULL/空字段真启、历史表左右缺失、DELETE/INSERT 防线、PG FK UPDATE、字面/手工规则/查询故障/config save、现有登记读取故障、绑定/字面路线、真实冷启接缝及全部 `TestImport*`/`TestCoreApplyImport*`）。
- 检查：`round24_build.log`、`round24_vet.log`、`round24_gofmt.txt`、`round24_diff_check.txt` 通过；SQLite 私有 077 临时 WAL/默认持久性，PG17 UTF8 私有 077 Unix socket 禁 TCP，`fsync=on`、`synchronous_commit=on`、`full_page_writes=on`，用后停止。无现场/2095/真实凭据/公网/面板/VM/其他树/其他智能体/版本/main/推送发布。
- **边界**：仅新旧归档定点与相关定向测试，不跑整包/容量/5万/10万；SQLite 仅语义回归，PG/触发器/外键证据来自私有 PG17；UPDATE 孤儿为直接 SQL 故障注入，正常 API 不可制造；第 12 轮过宽结论已修正；数据库 constraints 未来修复不在本树；跨写者/其他损坏/最终规模仍不宣称可发布。

---

# 第十四轮同步与收口：集成合并、NUL 二元组键碰撞与解析复用

## 合并核对与基线

- 起点：`196ded95db63998daba0c02acbf9696a6f83e662`（干净）；唯一授权同步 `git merge --no-ff --no-edit ef45c27045b19f0ed8f263cb7b4ff05f048e9edd`。
- 核对：唯一最佳祖先 `196ded95db63998daba0c02acbf9696a6f83e662`；`196ded9..ef45c27` 非 merge 历史 42 文件、`ef45c27..196ded9` 0 文件、无交集、区间无 merge 提交；合并生成 `11d9711a6ca4c68f4654864c84022215b55552ba`，双亲严格为 `196ded9`/`ef45c27`，合并树 `831cc745424c7ffb97d3717ad7c7ee9b7ba39dbf` 与 `ef45c27` 后代树完全一致，`git diff --check` 通过；同包标识符/编译由合并树基线构建与测试验证（未见新增同包顶层冲突，既有构建标签变体除外）。
- 合并后先验基线：`TestClientRouteDomainExactManagedRuleStripDualBackend` 双库 `-race -count=1 -v` 通过（日志 `round25_baseline_strip.log`），随后才开发。
- 本轮提交：
  - `129a243d41a55ef12dfdad2b5cdefcda95884c46` `test(core-apply): cover NUL pair boundary and managed rule block behavior`
  - `0284b548e7a2e5bcf034b4230f1b8603a91726e4` `fix(core-apply): key managed route pairs without NUL concatenation`
  - `8c9ed9099770c7ac7afe2be734280be81b6ee942` `refactor(core-apply): reuse database route rule parsers`
  - 本文件所在文档提交。
- 写区仅 `service/egress_bindings.go`、新增 `service/core_apply_route_pair_test.go`、`docs/100k-apply.md`；等价性确认后按额外授权仅在 `service/client_resource_write.go` 与 `service/client_resource_batch.go` 各替换那一处 `routeRuleSummaryForConstraints` 调用；未改 database/协议/API/旧测试/其他逻辑。

## NUL 拼接键碰撞实证与双字符串键修复

- **边界成因**：原 `injectManagedRouteRules` 与 `stripManagedRouteRules` 用 `ClientName + "\x00" + OutboundTag` 作 map key；不同字面二元组 `(name="a\x00b", tag="c")` 与 `(name="a", tag="b\x00c")` 拼接同为 `"a\x00b\x00c"`。SQLite 本地夹具（私有临时 SQLite、直接测试库数据）构造绑定 `(a\x00b, c)` 与另一字面手工规则 `(a, b\x00c)`：
  - 原红 `round25_red_nul_pair.log`：`injectManagedRouteRules` 仅输出 2 条规则且丢弃后者手工规则（`manualPreserved=false`）；`stripManagedRouteRules` 对合法 canonical 规则（sniff + 生成规则 + 互异手工规则）返回错误拒绝。
  - 修复后 `round25_green_nul_pair.log`：`inject` 输出 3 条规则且手工/生成都保留；`strip` 接受并移除生成规则、保留 2 条规则且手工规则原样保留。
- **范围与证据区分**：该夹具证明内部配置处理的真实字符串碰撞影响；SQLite 普通写者/编译探针 `round25_nul_probe.log` 记录 SQLite 下 `ClientResourceService.CreateClient`/`OutboundService.Save` 可接受并原样保留 NUL 字面名称/tag、`validationCore().ValidateConfig` 可接受含 NUL 字面路由（仅编译校验，未跑真实核心数据面，不宣称生产已发生）；PG text 不支持 NUL，不能在 PG 复现该碰撞，也未把夹具当 PG 行为。
- **最小修复**：`injectManagedRouteRules`/`stripManagedRouteRules` 改用同一个可比较的双字符串键 `managedBindingRule{ClientName, OutboundTag}`（不再拼接 `\x00`），复用 `managedBindingRule`；删除无调用的 `bindingPairSet` 与只写未读的 `owner` map；保留手工规则顺序/动作、sniff/hijack-dns 插入规则与全部精确错误文案，不新增扫描、不改输入合法性。
- **行为回归**：`TestManagedRouteRuleBlockBehaviorBothBackends` 覆盖完整受管块注入/剥离、重复规则、移位（含尾部移位）、缺项、无受管块返回原配置等价、普通与异常字面手工规则（拒绝动作、附加字段、标量规则）、合法手工规则与顺序；既有 `TestManagedRouteBindingHistoricalFixtureMissingSides`/NULL 空字段真启回归继续覆盖冷启缺边不回退。

## 解析重复等价证明与复用

- 临时差分对照（不提交、不永久复制旧实现到测试）：42 组输入覆盖缺字段、`null`、错类型、空白字面 tag、top-level scalar/array、依据 logical/invert、单/多用户、额外字段、action 前后空格/大小写、非法/空/尾随 JSON；结果 `ROUND25_DIFF_EQUIV cases=42 pairMismatches=0 summaryMismatches=0`（`round25_diff_equiv.log`）。源码逐项确认 `service.exactManagedRulePair` 与 `database.ExactManagedRulePair`、`routeRuleSummaryForConstraints` 与 `database.RouteRuleSummary` 在 JSON 解析错误、字段缺失/null/类型错误忽略、action TrimSpace 规范化、outbound 原样保留（含前后空格字面）、auth_user 标量/单元素数组、多用户/空用户、logical/invert/额外字段拒收等分支严格同义。
- 复用删除重复：移除 service 两份解析函数，`inject`/`strip` 改用 `database.ExactManagedRulePair`；`routeRuleSummaryForConstraints` 三处调用（`service/egress_bindings.go` 内部、`service/client_resource_write.go`、`service/client_resource_batch.go` 各一处）全部改为 `database.RouteRuleSummary`；不改公共解析实现。行为回归与既有精确标签/配置保存/创建/Patch/批创约束回归验证无回退。

## 验证日志与环境边界

- 日志（`tmp/05-apply/`，不提交）：`round25_baseline_strip.log`（合并基线）；`round25_red_nul_pair.log`、`round25_green_nul_pair.log`、`round25_nul_probe.log`、`round25_diff_equiv.log`；`round25_green_parser_reuse.log`；最终定向双库 `-race -count=1 -v`：`round25_target_race_dual.log`（57 顶层 PASS、97 子测试 PASS、1 helper 顶层 SKIP、0 FAIL、0 DATA RACE；覆盖新增 NUL/块行为、缺失绑定/历史/真启 NULL 空字段、登记配置读取故障、精确标签与配置保存、创建/Patch/批创约束、真实 VLESS 字面出口对照、真实冷启接缝与全部 `TestImport*`/`TestCoreApplyImport*`）。
- 检查：`round25_build.log`、`round25_vet.log`、`round25_gofmt.txt`、`round25_diff_check.txt` 通过；SQLite 私有 077 临时 WAL/默认持久性；PG17 UTF8 C 私有 077 Unix socket 禁 TCP，`fsync=on`、`synchronous_commit=on`、`full_page_writes=on`，资源已停止清理。禁现场/2095/真实凭据/公网/面板/VM/其他树/其他智能体/整包/容量/main/版本/推送发布。
- **边界**：NUL 碰撞仅在 SQLite 内部配置/写入探针验证，PG 不支持 NUL；SQLite 正常写者接受 NUL 与核心编译校验仅为能力探针，未宣称生产样本或真实核心数据面已发生；解析复用基于 42 组差分与源码等价证明；仅定向测试，不跑整包/容量/真实面板/外网/最终规模，不宣称整体可发布。
