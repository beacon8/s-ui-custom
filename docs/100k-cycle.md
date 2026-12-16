# 06 持久计费单一调度入口（隔离候选）

## 范围与结论

本线只把已有 `TrafficAccounting.RunTrafficCycle` 接到定时 `StatsJob.Run` 的可注入路径；不改 `service/traffic_accounting*.go`、`service/stats.go`、`core`、UDP/重置/扣减、`app` 或生产默认构造。默认 `NewCronJob` / `NewStatsJob` 仍只调用 `SaveStats`，未配置用户开关，生产启动路径未启用持久模式。本线只是隔离候选，未切换生产消费者，也不代表 UDP 尾量、重置或恢复对账已完成。

## 接口与生命周期契约

- `service.TrafficCycleJob`（`service/traffic_cycle_job.go`）：由隔离调用方显式传入已初始化的 `*TrafficAccounting`、实现 `TrafficCycleJobLifecycle` 的生命周期持有者和必填 `TrafficCycleJobReporter`。构造参数缺失返回 `ErrTrafficCycleJobInvalid`。
- 每个调度周期调用一次 `AcquireTrafficCycleTarget()` 取得显式当前 `Tracker`/`DB` 和可选 `Release` 屏障，只调用一次 `RunTrafficCycle(tracker, db, opts)`，并在结束时（含失败）调用 `Release`。不调用 `SaveStats`、`activeSessionTracker()`、`database.GetDB()` 或旧 `GetStats`，不使用全局开关，也不停止或伪造停止 core。
- 生命周期持有者的 `AcquireTrafficCycleTarget` 必须证明返回的是当前活跃 core 的同一 tracker 与当前数据库代际，并在 `Release` 前阻止停核/切代/恢复并行改写该捕获；停核/启动中、切代排空旧 tracker、数据库句柄失效或无法证明时，必须返回包裹 `ErrTrafficCycleLifecycleUnproven` 的错误，不得返回过期 tracker 或猜一个新 tracker。返回 nil tracker 或 nil DB 也按无法证明拒绝（不把 nil tracker 当作启动/停核对账消费）。
- `TrafficCycleJobReport` 每次尝试同步回调一次（成功、周期失败、生命周期拒绝均包含），保留原始 `error` 链与失败前已提交的进度；持有者必须处理失败，不得当作完成或靠重试掩盖阻断。`Succeeded` 仅在 `RunTrafficCycle` 完整成功时为 true。
- `cronjob.NewTrafficCycleStatsJob`（`cronjob/stats_job.go`）把真实历史开关与桶宽保存到 `StatsJob`；`Run` 仅调用 `TrafficCycleJob.Run` 并传入 `TrafficAccountingSampleOptions{EnableTraffic, BucketSeconds}`，失败分支绝不回退 `SaveStats`。同一 `StatsJob` 实例只有一个消费者，仍注册在原 `"@every 10s"/"stats job"` 位置并复用 `SkipIfStillRunning` 与 `Recover`。
- `cronjob.NewCronJobWithStatsJobFactory`：隔离调用方注入 stats job 工厂；`Start(loc, trafficAge, statsBucketSeconds)` 仍把真实 `trafficAge > 0` 和桶宽传给工厂并注册唯一 stats job。工厂出错或返回 nil job 时 `Start` 在启动调度前返回错误。常规 `NewCronJob()` 的工厂为 nil，行为不变。
- `service.ConfigTrafficCycleLifecycle`（`service/traffic_cycle_lifecycle.go`，由 `NewConfigTrafficCycleLifecycle(configService)` 构造）：绑定同一 `ConfigService` 实例与原 DB 句柄/目标身份；每次获取用 `lifecycleMu.TryLock()` 非阻塞取得现有生命周期锁，在锁内验证核心运行、当前 `Box.SessionTracker()` 有实例 ID、全局 DB 仍是绑定句柄且 `UsageBatchTargetIdentity` 未变化，然后交回显式 tracker/db，Release（幂等）释放锁。转换进行中、停机、无活动 tracker、DB 句柄替换/目标身份变化或断库都返回 `ErrTrafficCycleLifecycleUnproven` 拒绝采样。

## 生产接线点（尚未接线）

1. 候选适配器已按现有 `ConfigService`/`lifecycleMu` 实现（见上）；生产持有者仍需在 app 生命周期中显式构造并注入，且**恢复/导入准入的共享保护由另一线负责，尚未在本树集成**。真实切库/恢复路径必须接入同一保护/锁序后再验证；当前仅能做隔离上下文的生命周期互斥、切代与 DB 句柄失效验证，不能宣称真实恢复安全。当前 `activeSessionTracker` 只服务只读会话页面，不可用于调度消费。
2. 恢复/导入/维护切换前必须先关闭新周期准入并等待已进入周期退出（`CronJob.StopAndWait`/现有有界等待），再按 06C2 契约做旧 tracker seal + 真实 `Core.Stop` 成功 + `RunTrafficFinalSettlement` 对账；本线不实现这些步骤。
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

命令示例（本树 `tmp/` 日志；PG17 使用私有 socket 与 `listen_addresses=''`）：

```sh
GOPROXY=off go test ./service -run 'TestTrafficCycleJob' -race -count=1 -v
GOPROXY=off go test ./cronjob -run 'TestCronJob(DefaultStatsJobPathUnchanged|InvalidStatsJobFactoryRejectedBeforeSchedulerStart|PersistentStats)' -race -count=1 -v
```

## 未验证/边界

- 未接生产 `app`/`core` 启动与恢复入口，未改 UDP 尾量、自动/手动重置、恢复导入、容量矩阵、Linux 安装或发行构建；未启用生产持久消费者。恢复/导入共享保护尚未集成，真实切库未验证。
- `RunTrafficCycle` 仍是单周期入口，非新调度器；真实 `@every 10s` 长时吞吐、持续 10 万在线、强杀替换及跨主机恢复未在本线测；隔离测试以真实注册入口、真实 `WrappedJob`/`SkipIfStillRunning` 和 `StopAndWait` 为证据，杀进程/驱动不响应取消等边界沿用既有 06B/06C 记录。
- 计费守恒只在本线合成的稳定 client ID/内存 `net.Conn` 计数器 + 真实双库与真实 `RunTrafficCycle` 路径验证，不含真实公网连接、真实认证握手或独立出口。
