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
