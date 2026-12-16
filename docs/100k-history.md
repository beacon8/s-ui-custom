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
