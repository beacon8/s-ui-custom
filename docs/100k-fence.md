# 100k｜03D 恢复/导入切库的订阅与定时任务保护

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-fence`
- 分支：`beacon8/sui100k-fence`
- 起点：`2144d27700f632eb154416bdbcc1b64d2803d6ce`；订阅/API 层提交 `714cc3e767332cad871b2a1140583ed6c64403a5`
- 范围：`api/restore_fence.go` 切库结果处理、`service/restore_fence.go`、`sub/subHandler.go` 仅订阅组路由准入、`cronjob/cronJob.go` 仅 Start 的 WithChain 与启动捕获、`restore_fence*` 专用测试、本文件。未改 cronjob 其他文件、StatsJob 工厂/字段/注册、app、核心、计费、schema、旧测试或其他工作树；未合并 22987b2。

## 实现

- 单一进程内读写准入 `service.DatabaseSwitchFence`（`TryEnterNormal/EndNormal`、`TryEnterSwitch/EndSwitch`、`Block`、`ResetForTest`、`CaptureGeneration`、`TryEnterNormalForGeneration`、`InvalidateGeneration`）位于 `service/restore_fence.go`。API、订阅和 cron 复用同一个互斥量与同一代际计数器，没有第二套独立锁。
- API 调用点：`api/restore_fence.go:databaseSwitchFenceMiddleware` 在 `/api`、`/apiv2` 路由组进入：`restoreConfirm`/`importdb` 取独占，其余请求取共享；失败/panic 通过 defer 释放。`invalidateAfterDatabaseSwitch` 在独占内先递增调度代际，再清理选择/预览；结果不确定或提交后失败继续 `Block` 隔离。
- 订阅调用点：`sub/subHandler.go:initRouter` 在订阅路由组（个人、组、成员、legacy、HEAD、view/成员详情）统一挂 `subscriptionFenceMiddleware`。请求在进入任何 handler（查库或渲染缓存）前取共享槽，结束时 defer 释放；panic 时同样归还计数。
- cron 调用点：`cronjob/cronJob.go:Start` 在创建调度器前用 `CaptureGeneration` 绑定当前数据库代际，并通过 `cron.WithChain(cron.Recover, cron.SkipIfStillRunning, fenceGate)` 让所有已注册任务（统计、动态限速、到期、全局重置、旧统计清理、核心 watchdog、WAL checkpoint、定时备份）在同一公共执行链先校验代际再取共享槽；任务真正返回、内部错误返回或 panic 时通过 defer 释放，Recover 仍按原顺序捕获 panic，SkipIfStillRunning 仍按原意跳过重叠 tick。`Start` 发布调度器前再次验证并短暂持有该代际共享槽，失败则不设置/启动调度器；`Stop`/`StopAndWait` 原有语义未改。
- 后续其他后台入口可复用最小形式：进入前调用 `CaptureGeneration`/`TryEnterNormalForGeneration`，成功则 `defer EndNormal`；切库任务使用 `TryEnterSwitch/EndSwitch`（非阻塞，busy 不排队）。
- 切库独占、结果不确定或隔离时：任务不进入执行体，`CronJob.Start` 拒绝启动；成功换库后即使独占已解除且 SIGHUP 异步重启尚未发生，旧代际 cron 与已排队 tick 也因代际不匹配拒绝，不查新库、不消耗流量；新 `Start` 仅在 fence 未隔离/未切库且新代稳定时接续。明确未换库的预写/预览校验失败与确定性回滚不递增代际，不误停旧调度。
- 订阅路由拒绝固定返回 `503 Service Unavailable`、`Cache-Control: no-store`、`Pragma: no-cache`、无 `Subscription-Userinfo`、非空纯文本，不泄露内部消息/库数据，也不被客户端视为 200 空订阅成功。
- API 原有业务/鉴权/JSON 失败语义与测试夹具保留；普通并发共享准入，在途请求期间切库立即非阻塞 busy，不消费待确认预览。恢复/导入成功后订阅首次请求仍先对当前库重新鉴权再查渲染缓存，跨库旧凭据不会因热缓存命中返回旧数据。

## 定向验证

环境：macOS arm64，Go 1.27.3，`GOPROXY=off`；SQLite 使用每用例临时目录；PostgreSQL 17.10 为本次私有临时集群（`/tmp/sui-fence-pg-*`，仅私有 Unix socket，`-h ''` 禁 TCP），随机回环 httptest，仅合成数据。

- cron 代际与执行链：`go test -race ./service ./cronjob -run 'TestDatabaseSwitchFence|TestCronJob' -count=1 -v` 通过（日志 `/tmp/sui-fence-cron-service-race.log`）。覆盖 8 类注册任务全部纳入公共链、切库/隔离时真实注册任务与 tick 零 DB 活动、已入任务阻止切库、panic/错误释放、SkipIfStillRunning、代际失效后的旧调度 tick 拒绝、成功 switch 后真实 `StopAndWait/Start` 接续，以及 Start 在独占/隔离下拒绝和原 StopAndWait 取消/重试语义。
- API 切库结果与双库：`go test -race ./api -run 'TestRestoreFence|TestImportDBSwitch|TestDatabaseSwitchFence|TestRestoreInvalidates|TestRestoreUncertain|TestRestoreDefinite|TestRestoreRestart' -count=1 -v` 通过（SQLite + PG，日志 `/tmp/sui-fence-api-cron-race.log`）。新增覆盖 cron 旧代际在途阻塞 restore/import busy 且预览保留、独占内 Start 拒绝、成功恢复/导入后旧代际拒绝与新 Start/StopAndWait 接续、预写失败代际不变、不确定/提交后失败持续隔离并拒绝新 Start；订阅互斥 5 项及原恢复/导入夹具回归通过。
- 订阅回归（复用上一提交结果）：`go test -race ./sub -run 'TestSubscription02A|TestSubscription02C|TestLegacyNamePath|TestLegacySubscriptionRoutes|TestCustomer(GroupView|MemberData|ClientView|Subscriptions)|TestGroupAndPersonalSubscriptionLinks|TestSubscriptionFence|TestSubscriptionAccessLog|TestSubscriptionExpiry'` SQLite + PG 通过。
- 与 `22987b2` 核对：该提交只改 `cronJob.go` 的 `CronJob` 字段与 stats job 构造/注册；本次只改 Start 的 WithChain/启动捕获，不触碰其字段、StatsJobFactory/构造与注册，不合并该提交；文本 hunk 无重叠。

## 未覆盖与回退

- 未覆盖：CLI 跨进程停服、真实核心停核与旧账结清、跨进程维护锁、app 重启的 SIGHUP 实测、前端/浏览器、真实外部网络、容量压测；未跑全仓整包、Linux 安装或前端构建。本线只证明进程内 cron 准入与代际拒绝，不声称已完成核心停核或真实旧账结清。
- 回退：撤销本分支本地提交即可；无数据库 schema/数据迁移改动。

## 06 受保护恢复路径（显式入口）

- 新增 `service/restore_traffic.go:RestoreTrafficProtectedBackupConfirmed`，在调用方已持有上层切库独占、停调度并停核结清后显式使用；未接入默认 API/importdb/生产者，不改变已有 `RestoreBackupConfirmed` 行为。
- 持有既有记账锁顺序 `trafficAccountingResetMu -> opMu -> spool flock`（与 Sample/Settle/reset 一致，不引入反向锁）期间，只读校验账本：拒绝缺失账本、未绑定目标、已隔离/待对账、待处理或不明 spool 文件；要求账本目标身份与实际数据库 `UsageBatchTargetIdentity` 一致，并逐受管实例核对水位/摘要/退役状态，缺失、倒退、摘要冲突、身份不符及无 pending 证据的超前水位均拒绝，不清账、不重放、不改变账本文件。
- 通过 `database.RestoreBackupConfirmedWithVerify` 复用 `restoreBackupInTransactionOnDB` 的 `PreSwitchVerify / AfterSafetyVerify / Verify` 回调：写入安全备份后再次核对当前库，恢复事务内替换表后、提交前核对恢复后的 checkpoint 集合与切换前快照及账本一致；任何校验失败回滚原库（含 PG 事务性序列重置），保留可检视的安全备份。默认 `RestoreBackup`/`RestoreBackupConfirmed` 调用回调为空，行为不变。
- 定向验证：`go test -race ./service -run 'TestTrafficProtectedRestore' -count=1 -v`（SQLite + PG17 私有 socket）通过，日志 `/tmp/sui-fence-protected-restore-race.log`。覆盖旧备份拒绝且原库/账本不变与序列回滚后可用、新鲜一致备份通过、残余 pending 拒绝且账本与 pending 文件不变、隔离/对账阻断、目标身份不符与未绑定账本、退役状态/摘要冲突、缺失账本不静默创建；默认恢复回归 `go test -race ./database -run 'TestRestoreBackupConfirmed|TestTrafficCheckpointCurrentBackupRestoreExclusionsAndRollback'` 与既有 traffic restore 测试在 SQLite + PG 通过（日志 `/tmp/sui-fence-default-restore-race.log`、`/tmp/sui-fence-existing-traffic-restore-race.log`）。
- 边界：原始 importdb、API 恢复接线、调用方真实停核/结清与跨进程停服不在本提交；PG 测试验证事务回滚后的序列与旧库可用，不代表跨进程崩溃恢复；未跑全仓整包、前端、Linux 安装或容量压测。回退撤销该本地提交即可，无 schema/账本格式/默认行为改动。

## 03D 显式计费模式下受保护恢复 API 闭环

- 合并固定点：本树从 `f73234fdd0775ef63bfb9b9baf147d3cb54a28f3` 以 `--no-ff --no-edit` 合入 `be1a8c4d788f430c2d7b903f1630a48993517301`，另一侧唯一祖先 `187d05c`；预测树 `e5effb588a93fcd8ce9e60d6a7a9f06ec4c4e4e6` 已核对。
- `web/web.go` 新增启动前 `Server.SetTrafficRestoreGuard(func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error))`，由同一持有者配置并原样传给 Cookie `/api` 与 Token `/apiv2` 两路；构造器以可选参数注入，默认/旧测试调用保持无 guard。
- `api/restore.go:RestoreConfirm` 仍先做既有管理员权限、预览指纹/manifest/兼容重验，并在既有切库独占内调用注入 guard；guard 不再次获取独占，不停止自身 HTTP 服务。guard 成功才走既有失效/鉴权刷新/重启与隔离流程；guard 失败映射为固定安全消息（不泄露 spool/账本路径或内部细节），迁移提交不确定仍沿用原 `IsMigrationCommitUncertain` 隔离分支。
- `api/apiService.go:ImportDb` 在显式 guard 启用时于任何鉴权查库/表单读取前拒绝原始导入（`raw database import is disabled while protected traffic accounting restore mode is enabled`），不触库；guard 为 nil 时旧行为不变。
- `service/restore_traffic.go:NewTrafficRestoreGuard` 提供持有者工厂：必须注入调度停止确认回调；每次先确认调度已停止，核心运行中调用真实 `ConfigTrafficCycleLifecycle.StopCoreAndSettle` 并要求 `Stopped && Succeeded` 且旧核脱离，随后在既有 `lifecycleMu` 下阻止新启动/重启/应用并复核数据库句柄/目标身份/无未清停核标记，再调用 `RestoreTrafficProtectedBackupConfirmed`；核心已停止时只有在同一 guard 已成功完成同目标、同账本停核结清后才继续，否则拒绝。
- 定向验证（SQLite + PG17 私有 socket 禁 TCP，`GOPROXY=off`，`-race -count=1 -v`）：日志 `/tmp/sui-fence-api-traffic-guard-race.log`。覆盖真实 `StopCoreAndSettle` 无流量空尾批推进 checkpoint 导致停核前旧备份被拒（打印 `TRAFFIC_RESTORE_EMPTY_TAIL_REJECTED before_batch/after_batch/core_stopped`，未跳过检查）、结清后新鲜备份经 Cookie 恢复成功、旧备份在 Token 路仍被拒、残余真实 pending 拒绝且 checkpoint 不变、另一未确认停核 guard 拒绝不降级、原始 importdb 拒绝且 DB 查询为 0、配置缺失与含路径错误的安全映射；既有无 guard 恢复/导入回归 `TestRestoreFenceExclusiveSectionRejectsOldAndNewAPI`、`TestImportDBSwitchInvalidatesSelectionsAndPreviews` 双库通过。
- 边界：仅完成持有者配置/API 回调闭环，未改 `app` 生产启动接线、默认生产行为、数据库/账本/结清算法、HTTP 协议或全局开关；无实际 APP 闭环证据，不能宣称生产已启用显式计费模式。未跑全仓整包、前端、Linux 安装或容量压测；回退撤销本提交（及合并提交）即可，无 schema/账本格式改动。

## 03D 停核成功但结清失败的同账本安全重试修复

- 修复 `service/restore_traffic.go:NewTrafficRestoreGuard` 的 stopped 分支：首次 `StopCoreAndSettle` 返回 `Stopped=true/Succeeded=false` 时旧核已脱离但待结标记保留，下一次 guard 不再被未清标记永久拒绝；只有待结标记确认 `stopConfirmed=true`、原 `ConfigTrafficCycleLifecycle` 持有者、同一 `*TrafficAccounting` 账本、同一数据库句柄与原目标身份，且核心已脱离时，才调用同一 `StopCoreAndSettle` 重试最终结清（沿用其不重复停核、不重复扣、无凭据/未确认停核/错代/错账本/未证 UDP 继续阻断的保证），成功后不自动清标记而是由原结清路径正常清除。
- 同时收紧已成功 `settled` 状态绑定：活跃新核心代际开始时先作废旧 settled 证明，成功结清绑定当前 `corePtr`/DB/目标/账本；核心已停止时必须匹配这些绑定且无待结标记，旧成功状态不能绕过新代核验。HTTP 内不重启核心/服务，错误仍映射为安全固定消息。
- 定向验证：`go test -race ./api -run 'TestTrafficRestoreAPIGuardRetriesConfirmedStopSettlementFailure|TestTrafficRestoreAPIExplicitGuardEmptyTailFreshBackupAndImportReject|TestRestoreFenceSubscriptionRoutesRejectDuringSwitchAndReauthAfterSuccess' -count=1 -v` SQLite + PG17 私有 socket 通过（日志 `/tmp/sui-fence-retry-race.log`）。新增用例用真实 `StopCoreAndSettle` + 临时 DB trigger 注入首次最终结清失败：确认停核并脱离、结清回滚且 checkpoint 不变、待结标记保留；移除故障后同 guard 同账本第二次请求完成结清重试并拒绝停核前旧备份（checkpoint `001→003`、无重复停核/重复扣、核心仍停止），随后结清后新鲜备份恢复成功且 checkpoint 不再推进。
- 旧备份被拒后的服务恢复方式：调度保持停止、核心保持脱离（guard 内部 lifecycleMu 阻断新启动/重启/应用，旧代标记与阻断未被清除）；运维按既有恢复流程重新创建包含最新 checkpoint 的新鲜备份或手动核对后再走受保护恢复；确认恢复成功后由现有面板 SIGHUP/重启流程启动服务，不在 HTTP 恢复请求内重启。仍不覆盖未确认停核、未证 UDP、跨进程或真实 APP 启动接线；无 schema/账本/生命周期/APP/web/cron 改动。
