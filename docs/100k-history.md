# 100k history 稳定客户身份归属（07）

## 写模型

- 受管客户端的历史流量以稳定 `ClientID` 为键，单写到既有 `stats` 表：`resource='client'`，`tag` 为规范十进制 ID（`statsClientTag`）。不新增表、不双写、不改备份布局（仍为 21 表 `s-ui-21`）。
- Inbound/Outbound 保持原 `resource`/`tag` 语义；Unmanaged 继续写 `resource='user'`、`tag=<显示标签>`，与被删除客户端的受管历史自然分离。
- 历史开关仍只由 `EnableTraffic` 控制；关闭时不影响 `client_usage` 计费。历史行仍按首采样时间分桶，仍带 `idx_stats_bucket` 唯一键的加法更新。

## 兼容与读取规则

- 旧 `resource='user'` 按名称历史保持原样：不回填、不改写、读取 `client` 历史时不按当前名称回查或合并旧 `user` 行。
- 新增有界读取入口：
  - `StatsService.GetStats("client", "<canonical-id>", limit, start, end)`
  - `StatsService.ClientHistoryStats(clientID, limit, start, end)`
- `client` 标签只接受正整数规范十进制形式：拒绝空串、前导零、正负号、空白、零以及超过 `database.MaxStableClientID`（`2^32-1`）的值。
- 既有 API `api/stats` 已原样转发 `resource`/`tag`/`limit`/`start`/`end`，路由仍由既有 `checkLogin`/`checkToken` 与数据库切换栅栏保护，因此无需改 API 或放宽读取权限；前端是否切换 `resource=client` 留给后续任务。
- 在线投影仍按原显示标签发布，不因历史键改为 ID 而改变语义。
- 已知边界：删除客户端会级联删除 `client_usage`，但其已写入的 `client/<id>` 历史行保留，按 ID 仍可读取；同名重建的新客户端不会继承旧 ID 历史。

## 变更与验证

- 实现提交：`f1593f4`（`service/stats_identity.go`、`service/stats_identity_test.go`、`service/stats.go`、`service/traffic_accounting.go`）。
- 断言同步提交：`f7c1b0c`（仅 8 个受影响的 `service/*_test.go`；原实现导致旧名称断言失败的原始记录保留在 `tmp/history-red.log`）。
- 双后端（SQLite + 私有 PG17）直接验证：`TestStatsIdentityStableClientHistoryBothBackends` 覆盖重命名、删除后同名重建、同名不同 ID、未知历史、迟到/重放批次、历史开关切换、规范 ID 校验、旧 `user` 行不回查、跨资源字节守恒、SQLite 备份包含新 `client` 行、在线标签投影。
- 既有回归定向通过（双后端）：`TestIntegrationV706BProductionTrackerSampleRenameSettle`、`TestTrafficAccountingCycle*`、`TestTrafficAccountingRealVlessEndToEndBothBackends`、`TestTrafficAccountingDurableReplayFailureAndACKLossBothBackends`、`TestTrafficAccountingResetBoundary*`、`TestTrafficAccountingHistoryPartialBucketAndRepeatedUpdateBothBackends`、`TestTrafficAccountingCapacityDeterministicBucketBoundaryBothBackends`、`TestTrafficAccountingLockWaitCancel*`、`TestTrafficAccountingScaleSyntheticBothBackends/n1000`。
- 容量/规模仅编译并跑小样本（`n=1000`），未启动重型压测；未改前端页面、生产消费者、cron、配额或旧历史拆分。

## 稳定客户分级汇总与保留（07 续，显式内部能力，尚未启用）

### 实现范围与边界

- 实现提交：`b0c7c743cd9e32d2430ee839e6dc0be3cf5c975c`（`service/stats_retention.go`、`service/stats_retention_test.go`、`service/stats.go`），安全加固提交：`d5c2c3a9ad97cc92e2b537e1ea4168630a3a94f8`（`service/stats_retention.go`、`service/stats_retention_test.go`）。
- 复用既有 `stats` 表与唯一键 `idx_stats_bucket`，不扩表、不改备份布局（仍为 21 表 `s-ui-21`）、不改配置语义，不新增表/账本/HTTP 接口或开关。
- 新增内部服务方法（仅显式调用，cron/定时任务/API 均未接线）：
  - `StatsService.RetainClientHistory(ClientHistoryRetentionPolicy)`：只处理既有稳定客户行 `resource='client'` + 规范十进制 ID tag，按 UTC 整点/整日边界归并到 `resource='client_hour'` / `resource='client_day'`；每批有界事务先校验规范标签、非负整数流量，并在写入/删除前校验桶内、批次总计及跨批累计 int64 溢出（不会在删除后才发现溢出并返回虚假守恒结果），聚合写入并回读校验后，才带完整旧值条件删除被归并的原始行；批次失败整体回滚，已提交批次保留，可停止并重跑；迟到旧周期原始行在后续调用中按增量并入，不重复计数。
  - 清理顺序为先按 `RawBefore` 归并原始明细，再按 `HourlyBefore` 删除小时汇总（删除前校验受影响的每个 `(tag, UTC day, direction)` 在 `client_hour` 中全部相关小时行的总量，确认 `client_day` 覆盖且不少于该整日总量后才允许删除本批；覆盖不足时不部分先删），最后按 `DailyBefore` 删除日汇总；要求 `DailyBefore <= HourlyBefore <= RawBefore`，截止时间必须在过去。
  - 截止点位于 UTC 小时或 UTC 日中间时按桶结束时间保守判断：仅当桶区间结束时间 `<=` 截止时间才删除，跨截止点的桶保留在库中（不按桶起点误删仍在保留期内的部分）。
  - `deleteStatsRowsExact` 将精确条件删除拆成每块最多 100 行（600 参数、100 个 OR）在同一事务内执行，避免 SQLite 表达式深度 1000 与双库参数上限，同时任一块失败仍回滚整批；覆盖查询同样按 100 个 `(tag, day)` 对分块。
  - 单批大小有界（默认 200，上限 1000），读取仍走既有有界 `GetStats` 窗口。
- 读取仍复用既有受权限保护路径：
  - `StatsService.GetStats("client_hour"|"client_day", "<canonical-id>", ...)` 统一做规范 ID 标签校验；`StatsService.ClientHistoryTierStats(clientID, tier, ...)` 为内部便捷包装。
  - `api/stats` 既有转发与 `checkLogin`/`checkToken`/数据库切换栅栏不变，未新增公开 HTTP 端点，不绕过权限。
- 未接入/未启用：`DelOldStats`、`cronjob/delStatsJob.go`、cron `trafficAge` 逻辑保持原样；没有默认汇总写入、没有默认清理/保留期延长、没有新增配置项、没有前端改动，也没有改动旧 `user`/inbound/outbound 行。

### 定向验证

- 双后端（SQLite + 私有 socket PG17）通过：`TestStatsClientHistoryRetentionBothBackends`、`TestStatsClientHistoryRetentionConcurrentWriterBothBackends`、`TestStatsRetentionDefaultsUnchangedBothBackends`、`TestStatsRetentionPruneWholeDayCoverageBothBackends`、`TestStatsRetentionCutoffKeepsOverlappingBucketsBothBackends`、`TestStatsRetentionOverflowBeforeDeleteBothBackends`、`TestStatsRetentionBatchDeleteChunkBothBackends`（并回归 `TestStatsIdentityStableClientHistoryBothBackends`、`TestStatsWindow`），修复前红证据 `tmp/history80-red2.log`（双库覆盖不足误删成功、跨界桶被多删、溢出删除后仍成功、SQLite 1000 OR 深度报错），修复后证据 `tmp/history80-fix2.log`、`tmp/history80-targeted2.log`。
- 覆盖：UTC 跨日/整点分桶、按稳定 ID 隔离、小时/日分层双向字节守恒、注入批次失败回滚与重跑、重复运行无副作用、迟到旧周期补入、并发写入不丢失、旧 `user`/inbound 行不受影响、规范标签/未知 tier 拒绝、整日覆盖不足拒绝且不部分删除、UTC 日/小时中间截止点保留跨界桶、单批跨桶与跨批累计溢出在删除前拒绝、1000 行分块删除事务原子性、候选小时 30 天/日 365 天仅作为隔离合成样本参数验证（未覆盖 `trafficAge`）；默认 `trafficAge=30`、`DelOldStats` 仍会删所有资源旧行（不被新 tier 绕过）、`trafficAge=0` 仍清空全部 stats 均保持原行为。
- 未做：默认 cron 接线、默认启用长期保留、真实数据迁移/删除、重型容量压测。

### 后续显式启用/清理接线条件（需另行授权）

1. 先明确并测试外部保留策略（何时允许把原始明细折叠并删除、小时/日保留期与用户显式短保留期/关闭语义如何共存），不得默认延长任何用户现有保留期。
2. 在明确授权的配置/任务接线中，先于既有按天清理执行对应窗口的 `RetainClientHistory`，使用真实配置推导的 UTC 截止时间与有界批次；失败须保持可停止重跑且不影响 `trafficAge=0`/短保留期删除路径。
3. 读取方需明确只查单一层级或按不重叠时间拼接原始与汇总，禁止对同一时间窗同时累加原始和汇总行；前端/消费者切换不在本实现范围。
4. 保留期逻辑若需跨表元数据或备份布局变化，应按发布规则另行评审，不在本实现中隐式引入。
