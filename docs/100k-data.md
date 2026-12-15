# 阶段 02 数据模型与迁移执行记录（data）

本分支只写 data 写区：`database/`、`cmd/`、`service/` 中 data 业务文件与测试、`docs/100k-data.md`。未改 `sub/`、`core/`、`api/`、`cronjob/`、前端。未操作现场库、2095，未推送、发版或改版本号。

## 02A 入站关联与按需链接

状态：已实现并本地提交，SQLite 与临时 PG17 定向测试通过。

### 结构

- 新表 `client_inbounds(client_id, inbound_id, position)`：复合主键 `(client_id, inbound_id)` 唯一，反向索引 `idx_client_inbounds_inbound_client(inbound_id, client_id)`。
- PostgreSQL 在 `ensureDataSchema` 显式添加 `ON DELETE CASCADE` 外键（GORM 当前全局关闭了 PG 自动外键生成）。
- SQLite 用 `BEFORE INSERT/UPDATE` 触发器校验两端存在、`AFTER DELETE` 触发器清理关联，不启用全局 `foreign_keys`（旧 `tls_id=0` 行会受影响）。
- 升级回填在事务内读取旧 `clients.inbounds`，按数组顺序保留 `position`；`Invalid JSON`、孤儿入站引用判为 error 并中止，标记不写入；重复关联报告 warning 并保留首次位置。标记 `settings.migration_02a_client_inbounds` 与数据同事务写入，正常重启不重扫。
- 旧字段 `clients.inbounds` 不再作为在线写入源（`ClientService.Save` 使用 `Omit("inbounds")` 保留历史值，仅在内存投影）。
- 备份：`schema()` 注册 `client_inbounds`，`GetDb` 的 SQLite `.db` 回退使用完整复合键 `(client_id, inbound_id)` keyset 分页（500/批）；`.suibak` 恢复跳过无 `id` 列的复合键表，不再错误读写 `sqlite_sequence` / PG 序列。

### 服务路径

- `service/dialect.go`：`clientIDsByInbound`、`clientNamesByInbound` 改查 `client_inbounds`，不再使用 `json_each` / `jsonb_array_elements` / `convert_from(clients.inbounds)`。
- `service/inbounds.go:addUsers` 通过 `client_inbounds` 子查询取启用成员；`clientNamesByInbound` 供入站列表。
- `service/client.go`：客户端保存/批量保存/批量字段编辑维护有序关联差异；入站新增 `appendInboundToClients` 批量追加；入站删除只删关联；入站/TLS/备注修改时 `UpdateLinksByInboundChange` 不再逐用户 `Save`，`UPDATE clients` 数为 0。
- 列表/详情投影：`projectClientData` 批量读取关联、入站与 TLS，恢复旧 API 的 `inbounds` 数组顺序，按需在内存生成本地链接（含地址覆盖、TLS、中转 remark、停用字段由原 LinkGenerator 语义决定），外部链接保留在 `clients.links` 且始终排在本地链接之后；请求 Host 不再写入持久链接。
- 入站/TLS/备注变化后订阅和旧 API 通过读取投影得到最新本地链接。
- 删除客户端/入站会清理关联（应用事务 + DB 约束/触发器），无孤儿。

### 提供给 subs 的批量投影接口（真实签名）

- `service.LoadClientInboundProjection(db *gorm.DB, clientIDs []uint) (map[uint][]*model.Inbound, error)`：批量按客户 ID 返回启用入站（含 TLS，position 顺序），不逐客户查询。
- `service.LoadClientInboundIDsProjection(db *gorm.DB, clientIDs []uint) (map[uint][]uint, error)`：返回原始顺序的全部入站 ID。
- `service.LoadSubscriptionClientProjection(db *gorm.DB, clientIDs []uint) ([]SubscriptionClientProjection, error)`：保留成员输入顺序，过滤禁用/不存在客户，返回客户、启用入站切片与在内存中投影的 `Inbounds` JSON。待集成：`sub/` 的 `GetClientInbounds`/`GroupSubService` 尚未改接，当前分支 `sub` 仍读 `clients.inbounds` JSON；合并时需改接并补订阅内容对照测试。

### 验证（SQLite + 临时 PG17 私有 socket，禁 TCP）

- `go test ./database ./service ./cmd/... -count=1`（带 `SUI_TEST_PG_DSN`）通过；其中数据库测试保留 `TestOldSampleUpgradeTwicePreservesMembershipAndOrder`、`TestOldSamplePreflightReportsBadJSONAndOrphans`、`TestBackupRestoreCompositeMembershipAcross500`、`TestCopyClientInboundsPagesCompositeKey`；服务测试 `TestClientInboundOccurrencesAreOrderedAndProjected`。
- 旧样本由 `database/data_migration_02a_test.go` 用旧模型集合重建（无新表），覆盖无入站/单入站/多入站非 ID 顺序 `[12,10,11]`/停用入站/共享 TLS/外部链接/手工备注/中转/组与个人订阅；SQLite 走 `MigrateDb` 旧链内 hook，PG 走 `InitDB`；两次升级后关联逐项相同、计数 4、订阅成员与旧 links 保留。
- 损坏/孤儿样本：预检返回对象 ID 与 `invalid_json` / `orphan_inbound` 类型，迁移失败且不写成功标记；重复关联折叠并报告 warning。
- 同一客户 620 条关联跨 500 行边界：`.db` 拷贝和 `.suibak` 恢复后 620 条无漏无重、position 反向顺序一致；恢复后新客户 ID 序列继续为 2。
- 服务测试断言热路径 SQL 不含 `json_each` / `jsonb_array_elements` / `clients.inbounds`；入站编辑用 GORM SQL 记录器断言 `UPDATE clients` 为 0。
- 未测：真实 10 万全量规模下的投影耗时/内存与核心重载成本（留待 02 文档后续规模记录与 11 综合验证）；sub 端到端接线待集成。

## 后续步骤

02B 独占出口绑定、02C 用量、02D 跨库迁移见后续提交与下文更新。
