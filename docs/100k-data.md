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

## 02B 受管客户与独占出口绑定

状态：已实现并本地提交，SQLite 与临时 PG17 定向测试通过。

### 结构与迁移

- 新表 `client_egress_bindings(client_id PK, outbound_id UNIQUE, created_at)`：两端均为稳定主键，不按名称/tag/地址猜测。PG 显式 FK `ON DELETE CASCADE`，SQLite 触发器校验两端存在并随父行删除。
- 旧库迁移 `PreflightEgressBindings` / `backfillEgressBindings`（标记 `settings.migration_02b_client_egress_bindings`）只认领同时满足以下证据的导入项：
  1. `import_batches.result` 中的稳定 `clientId` 与当前客户端 ID 存在（改名保留，删除后同名新建不继承）；
  2. 对应 outbound 仍存在且不是 direct/block，未被其他客户端绑定；
  3. 实际 stored config 规则中该用户的第一个路由/拒绝规则是简单 `auth_user == [当前用户名]` 且 `outbound` 指向该出站；该出站没有被其他用户/条件规则共享；
  4. 对同一出站的多条声明立即判为冲突。
- 手工、共享、条件分流、优先级冲突、证据不足、已删除后同名新建均保持旧路由不变，写入 `settings.migration_02b_conflicts` 与 `PreflightDataMigration` 报告（含对象 ID、关联 ID、冲突类型、数量），不猜绑定、不静默丢弃。
- 已确认绑定的旧自动规则从 stored config 移除；受管规则在 `GetConfig`/`prospectiveConfig` 构建时按 binding 重新插入到 leading `sniff`/`hijack-dns` 之后，保持原自动/手工相对优先级。管理端整份 config 保存时 `stripManagedRouteRules` 去除已有受管规则再存储，构建两次不重复生成。

### 服务路径

- `service/import_nodes.go`：dry-run 无写入；提交事务内 `CreateImportBindings` 与 clients/outbounds/ subscriptions/audit 同事务创建，失败整体回滚；重放/失败后 reapply 不二次创建绑定；`verifyBatchData` 改为核验 binding。
- `service/client.go`：改名不改变 binding（ID 稳定，生成规则自动采用新名）；删除客户端清理 binding，并只删除未被其他 binding、手工规则或 `route.final` 引用的独占出站；手工/共享出站保留。
- `service/outbounds.go`：显式删除出站清理其 binding；同 tag 重建得到新 ID，不继承旧绑定；`ReplaceServers` 保持 outbound ID/binding 不变。
- `service/outbound_address.go`：绑定客户按页批量从 `clients JOIN client_egress_bindings JOIN outbounds` 取地址（50 人 1 条 SQL，不构建完整配置、不扫描规则）；混合页仅未绑定用户走原 `GetConfig` + 规则分析，绝不给未确认对象打绑定标记。新增 `Reason="binding"`；前端已有字段不变，但前端详情文案对 `binding` 的本地化映射待集成（未改 frontend）。
- 手工规则决策保持一致（未绑定用户仍由原 `resolveOutboundAddresses` 解析）。

### 验证（SQLite + PG17 私有 socket）

- `database/egress_binding_test.go`：旧样本升级后 alice(1)->out-alice(20) 唯一绑定；stored config 移除已证自动规则、保留手工规则；有效配置规则顺序 leading 2 + managed 1 + manual 1；第二次升级/重启不重复；冲突样本覆盖改名按稳定 ID 绑定、hand‑book/条件分流/共享出口/删除后同名新建分别列出 `manual_route_preserved`、`conditional_or_priority_conflict`、`outbound_shared`、`client_missing_or_reused`，规则原样保留。
- `service/egress_binding_02b_test.go`：导入 dry-run 0 绑定；重放不增行；apply 失败只留一份 committed binding，reapply 完成不二次创建；独占冲突事务回滚、DB 唯一约束拒绝重复 outbound；改名、出站改 tag、ReplaceServers 换 IP、客户端删除（手工引用保留出站 vs 无引用删除出站）、显式删除出站后同 tag 重建不继承；50/60 绑定页查询 SQL 数 10 规则与 3000 规则相同且不查 inbounds/tls/services/endpoints；混合页未绑定用户不误标 binding。
- 未测：50k/100k 绑定规模耗时与内存、核心全量重载成本（留待规模与 11 综合）；前端 `binding` 文案待集成。

## 后续步骤

02C 用量、02D 跨库迁移见后续提交与下文更新。
