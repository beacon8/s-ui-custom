# 06 持久计费单一调度入口（隔离候选）

## 范围与结论

本线把已有 `TrafficAccounting.RunTrafficCycle` 接到定时 `StatsJob.Run` 的可注入路径，并提供显式停核结清候选 `ConfigTrafficCycleLifecycle.StopCoreAndSettle`；不改 `service/traffic_accounting*.go`、`service/stats.go`、`core`、UDP/重置/扣减、`app`、`config.go` 或生产默认构造。默认 `NewCronJob` / `NewStatsJob` 仍只调用 `SaveStats`，未配置用户开关，生产启动路径未启用持久模式或默认停核结清。本线只是隔离候选，未切换生产消费者，也不代表 UDP 尾量、重置或恢复准入/对账已完成。

## 接口与生命周期契约

- `service.TrafficCycleJob`（`service/traffic_cycle_job.go`）：由隔离调用方显式传入已初始化的 `*TrafficAccounting`、实现 `TrafficCycleJobLifecycle` 的生命周期持有者和必填 `TrafficCycleJobReporter`。构造参数缺失返回 `ErrTrafficCycleJobInvalid`。
- 每个调度周期调用一次 `AcquireTrafficCycleTarget()` 取得显式当前 `Tracker`/`DB` 和可选 `Release` 屏障，只调用一次 `RunTrafficCycle(tracker, db, opts)`，并在结束时（含失败）调用 `Release`。不调用 `SaveStats`、`activeSessionTracker()`、`database.GetDB()` 或旧 `GetStats`，不使用全局开关，也不停止或伪造停止 core。
- 生命周期持有者的 `AcquireTrafficCycleTarget` 必须证明返回的是当前活跃 core 的同一 tracker 与当前数据库代际，并在 `Release` 前阻止停核/切代/恢复并行改写该捕获；停核/启动中、切代排空旧 tracker、数据库句柄失效或无法证明时，必须返回包裹 `ErrTrafficCycleLifecycleUnproven` 的错误，不得返回过期 tracker 或猜一个新 tracker。返回 nil tracker 或 nil DB 也按无法证明拒绝（不把 nil tracker 当作启动/停核对账消费）。
- `TrafficCycleJobReport` 每次尝试同步回调一次（成功、周期失败、生命周期拒绝均包含），保留原始 `error` 链与失败前已提交的进度；持有者必须处理失败，不得当作完成或靠重试掩盖阻断。`Succeeded` 仅在 `RunTrafficCycle` 完整成功时为 true。
- `cronjob.NewTrafficCycleStatsJob`（`cronjob/stats_job.go`）把真实历史开关与桶宽保存到 `StatsJob`；`Run` 仅调用 `TrafficCycleJob.Run` 并传入 `TrafficAccountingSampleOptions{EnableTraffic, BucketSeconds}`，失败分支绝不回退 `SaveStats`。同一 `StatsJob` 实例只有一个消费者，仍注册在原 `"@every 10s"/"stats job"` 位置并复用 `SkipIfStillRunning` 与 `Recover`。
- `cronjob.NewCronJobWithStatsJobFactory`：隔离调用方注入 stats job 工厂；`Start(loc, trafficAge, statsBucketSeconds)` 仍把真实 `trafficAge > 0` 和桶宽传给工厂并注册唯一 stats job。工厂出错或返回 nil job 时 `Start` 在启动调度前返回错误。常规 `NewCronJob()` 的工厂为 nil，行为不变。
- `service.ConfigTrafficCycleLifecycle`（`service/traffic_cycle_lifecycle.go`，由 `NewConfigTrafficCycleLifecycle(configService)` 构造）：绑定同一 `ConfigService` 实例与原 DB 句柄/目标身份；每次获取用 `lifecycleMu.TryLock()` 非阻塞取得现有生命周期锁，在锁内验证核心运行、当前 `Box.SessionTracker()` 有实例 ID、全局 DB 仍是绑定句柄且 `UsageBatchTargetIdentity` 未变化，然后交回显式 tracker/db，Release（幂等）释放锁。转换进行中、停机、无活动 tracker、DB 句柄替换/目标身份变化或断库都返回 `ErrTrafficCycleLifecycleUnproven` 拒绝采样。

## 显式停核结清候选

- `service/traffic_cycle_stop.go` 的 `(*ConfigTrafficCycleLifecycle).StopCoreAndSettle(ctx, accounting, opts)` 使用已有同一生命周期持有者、同一 `*TrafficAccounting` 账本和 `ConfigService.stopCoreLocked`，只接显式调用路径，不改默认停核/重启/维护；不调用加锁的公开 `StopCore`，不递归取得 `lifecycleMu`。
- 调用者前提：必须先阻止新核心启动（关维护/停止 watchdog 或同等上层门）、停止调度（`CronJob.StopAndWait` 等有界等待）并持有切库独占；本候选只沿用现有 `lifecycleMu`（非阻塞 `TryLock`，忙时明确返回阻塞），不另造全局锁，不冒充恢复/导入准入。`ctx` 必须非 nil 且带 deadline，否则在 Seal/停核前拒绝。
- 首次调用先核对当前运行 core、Box/tracker 实例 ID、绑定 DB 句柄与 `UsageBatchTargetIdentity`，在停核前 `SealTrafficDrain`，再调真实 `stopCoreLocked`。仅当停核返回 nil 且 `corePtr` 已脱离旧实例时置 `Stopped=true`；随后才用同一有界 `ctx` 调 `RunTrafficFinalSettlement`，`Succeeded=true` 仅代表停核确认且最终结清成功。
- `stopCoreLocked` 报错或不脱离视为停核结果不明：不尝试最终结算、不报告成功，保留旧代凭据与 sealed tracker 并持续拒绝重试结算。停核成功后最终结算失败/超时会保留同一 sealed 旧 tracker、DB 句柄、目标身份与 ledger，供同一调用者对同一目标重试；重试若换了 `*TrafficAccounting` 账本、DB 句柄/目标身份，或存在活动的新 core 代际，都在结算前拒绝（不写新库、不 ACK 新 tracker、不覆盖在线投影）。成功后清掉待结凭据；再次调用不会重复入账。
- 不手动清计数、伪造 drain 或回退 SaveStats；unhanded/in-flight/unprovable closed/UDP packet 等沿用 `RunTrafficFinalSettlement` 拒绝并保留可重试状态。
- 在真正 Seal 前通过原子发布的同一核心生命周期未清标记（绑定当前 `corePtr` 实例、原持有者、旧 tracker/DB/目标身份与账本）持续阻止新代启动：`startCoreLocked`（覆盖 watchdog、import 冷启动、`StartCore`、`RestartCore`、`restartCoreWithConfig`、`SetMaintenance(false)`）、`restartCoreFromPrepared`、`applyPendingCore`/`applyPendingCoreLocked`/`applyPreparedLocked`、`PublishCoreApply` 与 `RetryCoreApply` 均在写状态/停启/应用前拒绝；`SetMaintenance(false)` 在写 maintenance=false 前拒绝。新周期 `AcquireTrafficCycleTarget` 和其他 `ConfigService`/新适配器接管同样被拒绝。只有原持有者经同目标同账本 `StopCoreAndSettle` 成功结清会原子清除该标记；无定时解锁、强制清除或跨代误用。未调用显式停核结清时标记为空，原启动/重启/维护/核心应用行为不变。

## 生产接线点（尚未接线）

1. 候选适配器已按现有 `ConfigService`/`lifecycleMu` 实现（见上）；生产持有者仍需在 app 生命周期中显式构造并注入，且**恢复/导入准入的共享保护由另一线负责，尚未在本树集成**。真实切库/恢复路径必须接入同一保护/锁序后再验证；当前仅能做隔离上下文的生命周期互斥、切代与 DB 句柄失效验证，不能宣称真实恢复安全。当前 `activeSessionTracker` 只服务只读会话页面，不可用于调度消费。
2. 显式停机/切库上层接线点可调用上述 `StopCoreAndSettle`，但必须先关闭新启动、停调度、持有切库独占并确认没有在途周期/重置；恢复/导入共享准入仍由另一线负责，未集成前不得启用生产停核结清或声称真实恢复安全。
3. 账本阻断（`ErrTrafficNeedsReconciliation`/隔离/目标或快照不符/提交不确定）只通过 `TrafficCycleJobReport.Err` 报告持有者；生产需由持有者决定维护阻断/告警/人工 `ClearTrafficReconciliation`，本线不自动清理或伪造停核。
4. 调度失败后的默认 `SaveStats` 不并行；切换前要求 UDP 尾量、重置、恢复/导入与新旧账对账均独立通过，再由上层接线。

## 定向验证

- 服务层（复用现有后台夹具，`forEachBackend` SQLite/PG17 UTF8 私有 Unix socket 禁 TCP）：
  - `TestTrafficCycleJobActiveHistoryFailureRetryAndACKLossBothBackends`：真实活跃周期、历史开关及 30/45 秒桶宽、失败回滚后 pending A+新 B 恰好一次、提交成功丢确认恢复、重复空周期不重计、守恒断言、每周期恰好一次报告与释放。
  - `TestTrafficCycleJobLifecycleRefusalSwitchAndBlockedLedgerBothBackends`：切代/生命周期无法证明、nil tracker/db、恢复阻断在采样前拒绝，旧/新 tracker 与 legacy 计数器未被消费（无 SaveStats 回退），错误和释放均报告。
  - `TestTrafficCycleJobDBUnavailableReportsNoFallbackBothBackends`：取消 DB context 与关闭 DB 句柄均报告失败、释放且无成功周期。
  - `TestTrafficCycleJobInvalidConfiguration`：缺失显式依赖拒绝。
- 调度层（真实 `CronJob.Start` 注册 stats job，`-race`）：
  - `TestCronJobDefaultStatsJobPathUnchanged`：默认构造仍为 legacy `StatsJob`（`cycleJob == nil`），真实开关/桶宽原样。
  - `TestCronJobInvalidStatsJobFactoryRejectedBeforeSchedulerStart`：坏工厂不启动调度。
  - `TestCronJobPersistentStatsRegisteredEntryBothBackends`：真实注册入口 + `Start` 传真实开关/桶宽（开启 30s / 关闭 15s）、只注册一个 stats job、经 `WrappedJob`（`SkipIfStillRunning`）运行、用量/历史守恒及释放。
  - `TestCronJobPersistentStatsSkipIfStillRunningAndStopAndWait`：并发触发只进入一次生命周期，`StopAndWait` 超时保留旧调度与完成态，释放后重试收齐。
  - `TestCronJobPersistentStatsFailureReportedNotFallback`：真实入口生命周期拒绝报告错误，未消费 tracker、无历史/用量写入。历史断言已同步稳定身份（`resource='client'`、规范十进制 ID），并断言无受管旧 `user` 行/重复桶行、usage 与在线投影不变。
- 生命周期适配器（真实核心 + 双库 `-race`）：
  - `TestConfigTrafficCycleLifecycleActiveFailureReleaseAndSwitchBothBackends`：实际运行 core/tracker/db 经适配器轨迹，Release 幂等且恢复空锁；失败后释放锁不双扣、pending 重试恰好一次；真实 `ConfigService.StopCore()` 在周期持锁时等待而非并发停核/死锁；停机后拒绝；`StartCore` 后只返回新 tracker 代际并正确守恒。
  - `TestConfigTrafficCycleLifecycleRefusesTransitionClosedAndReboundDBBothBackends`：生命周期转换占用时非阻塞拒绝、关闭 DB 拒绝、隔离 `InitDB` 换绑新 DB 句柄后旧绑定拒绝且每次均释放锁（仅隔离指针切换检测，不是恢复准入证明）。
  - `TestTrafficCycleStopSettlesResidualOnceAndRetriesAfterFailureBothBackends`：真实 VLESS TCP、周期 A 入账后残量 B 经显式真实停核结清恰好一次；最终结算注入失败后保留 pending、禁止新代回调触碰、换账本拒绝，同目标/同账本重试成功且不双扣、不更新在线哨兵、成功后重复调用不写入。
  - `TestTrafficCycleStopRefusesSwappedTargetAndDoesNotWriteBothBackends`：停核成功后结算失败，切换真实另一 21 表目标数据库后重试返回 `ErrTrafficTargetMismatch`，新库完全未写、旧 pending/spool 保留。
  - `TestTrafficCycleStopUnconfirmedStopFailureBlocksRetryBothBackends`：真实停核后注入停核返回错误，拒绝最终结算/成功，重试持续阻塞且无任何用量/历史/待处理写入。
  - `TestTrafficCycleStopRefusesUnhandedTimeoutAndUDPUnprovableBothBackends`：真实停核后 unhanded 未交接超时与 UDP packet 不可证明均拒绝成功、无消费且释放锁。
  - `TestTrafficCycleStopRejectsUnboundedContextBothBackends`：nil/无 deadline ctx 在 Seal/停核前拒绝。
  - `TestTrafficCycleStopOldCallbackRefusesSimulatedNewGenerationBothBackends`：隔离模拟已出现新代（绕开 ConfigService 直接启动新 Box/tracker）时旧回调拒绝、不停止/封存/消费新代、旧 pending 保留；原持有者同目标结清后释放并按正常路径可再启动。
  - `TestTrafficCycleStopBlocksStartRestartAndApplyEntriesBothBackends`：未清标记期间实际跨 `ConfigService` 的 `StartCore`/`startCoreLocked`（watchdog/import 路径）、`RestartCore`、`restartCoreWithConfig`、`restartCoreFromPrepared`、`applyPendingCore`、`PublishCoreApply`、`RetryCoreApply` 与 `SetMaintenance(false)` 全部拒绝；核心应用保持 pending/未 applied 且不写 attempts/outcome，maintenance=false 未落盘；同持有者结清后正常启动恢复。
  - `TestTrafficCycleStopDefaultStartPathsCompatibleBothBackends`：未使用停核结清标记时默认 Stop/Start/Restart/维护开关保持原行为。

命令示例（本树 `tmp/` 日志；PG17 使用私有 socket 与 `listen_addresses=''`）：

```sh
GOPROXY=off go test ./service -run 'TestTrafficCycleJob|TestConfigTrafficCycleLifecycle|TestTrafficCycleStop' -race -count=1 -v
GOPROXY=off go test ./cronjob -run 'TestCronJob(DefaultStatsJobPathUnchanged|InvalidStatsJobFactoryRejectedBeforeSchedulerStart|PersistentStats)' -race -count=1 -v
```

## 未验证/边界

- 未接生产 `app`/`core` 启动/停机与恢复入口，未改 UDP 尾量、自动/手动重置、恢复导入、容量矩阵、Linux 安装或发行构建；未启用生产持久消费者或默认停核结清。恢复/导入共享保护尚未集成，真实切库未验证；未清标记只覆盖当前进程同一 `corePtr` 生命周期，不替代上层切库独占、跨进程/重启恢复或崩溃后人工对账。
- `RunTrafficCycle` 仍是单周期入口，非新调度器；真实 `@every 10s` 长时吞吐、持续 10 万在线、强杀替换及跨主机恢复未在本线测；隔离测试以真实注册入口、真实 `WrappedJob`/`SkipIfStillRunning` 和 `StopAndWait` 为证据，杀进程/驱动不响应取消等边界沿用既有 06B/06C 记录。
- 计费守恒只在本线合成的稳定 client ID/内存 `net.Conn` 计数器 + 真实双库与真实 `RunTrafficCycle` 路径验证，不含真实公网连接、真实认证握手或独立出口。
