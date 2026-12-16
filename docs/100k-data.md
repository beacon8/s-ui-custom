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
- `service/outbounds.go`：显式删除仍被独占绑定的出站会在任何核心副作用之前拒绝并返回明确错误（先换绑或删除客户），避免仍可认证客户落到默认/final 出口；客户端删除后才允许清理无共享/手工引用出站。未绑定手工出站仍可删除；同 tag 重建得到新 ID，不继承旧绑定；`ReplaceServers` 保持 outbound ID/binding 不变。
- `service/outbound_address.go`：绑定客户按页批量从 `clients JOIN client_egress_bindings JOIN outbounds` 取地址（50 人 1 条 SQL，不构建完整配置、不扫描规则）；混合页仅未绑定用户走原 `GetConfig` + 规则分析，绝不给未确认对象打绑定标记。新增 `Reason="binding"`；前端已有字段不变，但前端详情文案对 `binding` 的本地化映射待集成（未改 frontend）。
- 手工规则决策保持一致（未绑定用户仍由原 `resolveOutboundAddresses` 解析）。

### 验证（SQLite + PG17 私有 socket）

- `database/egress_binding_test.go`：旧样本升级后 alice(1)->out-alice(20) 唯一绑定；stored config 移除已证自动规则、保留手工规则；有效配置规则顺序 leading 2 + managed 1 + manual 1；第二次升级/重启不重复；冲突样本覆盖改名按稳定 ID 绑定、hand‑book/条件分流/共享出口/删除后同名新建分别列出 `manual_route_preserved`、`conditional_or_priority_conflict`、`outbound_shared`、`client_missing_or_reused`，规则原样保留。
- `service/egress_binding_02b_test.go`：导入 dry-run 0 绑定；重放不增行；apply 失败只留一份 committed binding，reapply 完成不二次创建；独占冲突事务回滚、DB 唯一约束拒绝重复 outbound；改名、出站改 tag、ReplaceServers 换 IP、客户端删除（手工引用保留出站 vs 无引用删除出站）、显式删除出站后同 tag 重建不继承；50/60 绑定页查询 SQL 数 10 规则与 3000 规则相同且不查 inbounds/tls/services/endpoints；混合页未绑定用户不误标 binding。
- 未测：50k/100k 绑定规模耗时与内存、核心全量重载成本（留待规模与 11 综合）；前端 `binding` 文案待集成。

### 旧库字面 tag 修复：route.final 与规则 outbound 不再裁剪空白（独立提交）

- 根因：`database/egress_binding.go:readStoredRoute` 对 `route.final` 做了 `strings.TrimSpace`，`database/egress_rules.go:ruleOutbound` 对规则 `outbound` 也做了 `TrimSpace`；sing-box 匹配 tag 是字面字符串，` exit-A ` 与 `exit-A` 是两个不同出站。旧库无 02B marker 时，预检/回填会把带空白规则折叠成普通 tag，可能把历史批次误绑到错误的稳定 ID、剥离本该保留的带空白手工规则，或把 `route.final` 的字面占用误判为普通 tag 的占用（`outbound_shared`/`route_override` 互换）；已有 binding 补齐引导时还会误删同客户不同字面 tag 的手工规则。
- 红灯（先提交 `4eb6780`，真实旧 schema16 无 marker 双库夹具，`-race -count=1 -v`，日志 `backups/s-ui-custom-egress-literal-red-6fa5c89/red-dual.log` 与 `red-dual-full.log`）：旧预检把“批次普通 + 规则带空白”计划成 `client=1→outbound=21` 并 `remove=[2]`，真实启动后绑定 `1->21`、stored rules 只剩 `sniff/hijack`、marker `bindings=1;conflicts=0;removed_rules=1`；带空白 `final` 配普通候选被误报 `outbound_shared` 而拒绝绑定；带空白 `final` 配带空白候选只报 `route_override`；另一客户不同字面 tag 手工规则把候选误判共享而拒绝；已有 binding 补录把带空白规则 `remove=[2]` 并在真实启动后误删（`removed_rules=1`）；独立带空白合法对照旧代码报 `route_override` 不绑定；普通对照因后置嵌套规则引用带空白 sibling 也被旧折叠逻辑误判 `outbound_shared`。反向 case 与真正同字面共享 case 旧代码同样保留手工路由，作为不回归对照。
- 修复（`b0956bf`，仅两处最小改动）：`readStoredRoute` 保留 `route.final` 原始字符串，`ruleOutbound` 保留规则 `outbound` 原始字符串；`ruleAction` 仍按既有契约 trim action，`ExactManagedRulePair`/`RouteRuleSummary`/`BuildRouteIndex`/`Exclusive`/`RemoveIndices`/`ManagedRuleIndices`/`IsExactManagedRule` 复用既有字面比较逻辑，未改新输入规范化、用户名称、路由优先级、action 语义、schema/布局/标记、存量数据内容或恢复契约。
- 测试覆盖（`database/egress_literal_migration_test.go`）：九组双库场景在隔离旧库副本上先跑预检再在原始旧库真实启动（SQLite `MigrateDb`+`InitDB`，PG `InitDB`），每次启动后再真实重开两次，校验计划/绑定 ID/marker/`route.final` 与规则完整顺序：带空白规则 vs 普通批次、反向、带空白 final vs 普通候选、带空白 final vs 带空白候选、另一客户不同字面手工规则、另一客户同字面共享规则、已有 binding 保留不同字面规则、另一字面 tag 带空白合法对照、另一字面 tag 普通合法对照（只剥离生成签名，保留后置嵌套手工规则与顺序）。helper 单测断言带空白/普通 tag 的 `ExactManagedRulePair`、`RouteRuleSummary`、`IsExactManagedRule`、`RouteIndex` 行为互不折叠。绿灯日志 `backups/s-ui-custom-egress-literal-green/green-dual.log` 全 PASS；已有 `TestOldSampleEgressBindingMigration` 等 4 个 02B 双库定向测试 PASS（`database-existing-targeted.log`）；service 旧 tag 定向回归 `TestDeleteClientsLegacyExactWhitespaceTagMissingPaddedBothBackends`、`TestDeleteClientsLegacyExactWhitespaceTagDeletesOnlyExactBothBackends`、`TestClientRouteDomainExactManagedRuleStripDualBackend` 双库 `-race` PASS（`service-old-tag-regression.log`）。
- 去重证据：修复后 `database.ExactManagedRulePair` 与 `service/egress_bindings.go:exactManagedRulePair` 语义一致（action 可缺失/trim 后为空或 `route`、拒绝 logical/invert/多余 key、单用户字符串或单元素数组、字面 outbound 非空不 trim、JSON 非对象拒绝）；`database.RouteRuleSummary` 与 `service/egress_bindings.go:routeRuleSummaryForConstraints` 语义一致（均解析对象、action 存在且为字符串时 trim、outbound 存在且为字符串时保留原值、解析失败 ok=false）。`database` helper 单测与 service `TestClientRouteDomainExactManagedRuleStripDualBackend` 双库回归共同验证。service 内两函数当前仍未导出且调用点在手写保存/注入路径（`service/egress_bindings.go` 约 119/532 行等）；后续可由 service 责任方删除重复实现并改调用已导出 helper，本轮按写入范围不改 service。
- 边界：本轮只修旧库预检/启动回填的字面 tag 解析，不改 `service/egress_bindings.go`、`import_nodes.go`、新输入保存校验或真实核心；未执行全包/规模/真实面板测试，未改备份/恢复/布局/checkpoint/幂等逻辑。

### SQLite 02B 引用的 UPDATE 保护：拒绝新增孤儿、保留旧数据与合法改绑（独立提交）

- 起点 `fbfecc7c4b66f53d8678f9a23a7addaea5d81c12` 干净续作，无新合并。`database/data_migration.go:ensureDataSchema` 原有 02B 只有 INSERT 校验触发器与父表 DELETE 级联触发器，SQLite 的合法连接把父表/子表 UPDATE 留空；PG 已有 `fk_client_egress_bindings_client/outbound` 的 FK NO ACTION 保护。规划阶段在真实 CLI 初始化的私有 SQLite 已证实四类 UPDATE 可产生孤儿（`backups/s-ui-custom-route-incomplete-fdf4472/independent-sqlite-update.log`，未改原文件）；本轮红灯测试在真实 `database.InitDB` 初始化的隔离旧库夹具上再次复现同一四类 UPDATE（未改现场库/现场 CLI）。
- 红灯（先提交 `d8027c4` 新测试，双库 `-race -count=1 -v`，日志 `backups/s-ui-custom-egress-update-red-fbfecc7/red-dual.log`）：SQLite 下把 `client_egress_bindings.client_id/outbound_id` 改为不存在 ID、修改已绑定 `clients.id/outbounds.id` 均被接受并产生 `orphan_count=1`、`state_changed=true`；SQLite `rowid`、`_rowid_`、`oid` 三个整数主键别名分别对 clients/outbounds/client_egress_bindings 的更新同样可绕过覆盖并产生孤儿（均 red）；同轮 PG 四种基础 UPDATE 均由 `fk_client_egress_bindings_client/outbound` 的 SQLSTATE `23503` 拒绝，`orphan_count=0`、`state_unchanged=true`（PG 实证对照）；合法改绑、唯一冲突、无关字段、删除级联在双库旧代码均通过；SQLite `InitDB` 重开缺新触发器、旧孤儿补装与 EXPLAIN 短路检查均红灯。
- 修复（`5d9df84`，仅 `database/data_migration.go:ensureDataSchema` 的 SQLite 分支新增 4 条 `CREATE TRIGGER IF NOT EXISTS`，不改既有 FK/INSERT/DELETE 触发器/PG 分支/schema 表格式/备份布局/迁移标记）：
  1. `trg_client_egress_bindings_client_update`：`BEFORE UPDATE ON client_egress_bindings WHEN OLD.client_id IS NOT NEW.client_id AND NOT EXISTS (SELECT 1 FROM clients WHERE id = NEW.client_id)` → 拒绝不存在的新 client_id；因用 `BEFORE UPDATE ON` 而非 `UPDATE OF client_id`，`SET rowid/_rowid_/oid` 改变整数主键别名也被覆盖；合法改绑到已存在 client 放行。
  2. `trg_client_egress_bindings_outbound_update`：对称检查 `NEW.outbound_id` 存在；合法出口改绑由唯一索引/存在性校验决定。
  3. `trg_clients_update_client_egress_bindings`：`BEFORE UPDATE ON clients WHEN OLD.id IS NOT NEW.id AND EXISTS (SELECT 1 FROM client_egress_bindings WHERE client_id = OLD.id)` → 拒绝已绑定父客户改 id（含 rowid 别名），无绑定客户改 id 不阻拦；条件先判 id 变化，常规 remark/计数/`id=id` 更新不进入 EXISTS 查询。
  4. `trg_outbounds_update_client_egress_bindings`：对称拒绝已绑定父出站改 id（含 rowid 别名）。
  所有 RAISE(ABORT) 消息均为静态文本，不含 OLD/NEW 值或行数据。只安装触发器，不做启动全表自检、不自动修复/删除旧行、不重建表、不改全局 `PRAGMA foreign_keys` 或 SQLite REPLACE 语义；扫描生产 Go 代码未发现直接 `REPLACE INTO`/`INSERT OR REPLACE` 使用（既有 GORM `OnConflict` 为 upsert/do-nothing），因此不需就 REPLACE 风险 ask。
- 绿灯与契约验证（双库真实 SQLite + 私有 socket PG17，`-race -count=1 -v`，日志目录 `backups/s-ui-custom-egress-update-green/`）：
  - 新测试 `green-dual.log` 全部 PASS：四种基础孤儿 UPDATE 与 3×3 SQLite rowid 别名更新均 `rejected=true orphan_count=0 state_unchanged=true`；PG 同四类仍由 FK 23503 拒绝；严格断言 PostgreSQL 约束名/唯一冲突 SQLSTATE 或 SQLite 触发器/唯一约束分类，不把其他错误误判为引用保护。合法 client_id/outbound_id 改绑、出站唯一冲突与 client 主键冲突、client remark/total_up 与 client_usage 计数/settings config/outbound tag 无关字段更新及各类 `id=id` 更新均成功且 binding 不变；删除 client/outbound 仍由既有触发器/FK 级联清理 binding；显式事务先成功后失败与多行单语句部分失败均整体回滚，状态不变。
  - `TestEgressBindingUpdateInitDBReopenAndAuthoritativeMarkers`：模拟旧库缺新触发器并写有 02A/02B/02C `authoritative_layout=s-ui-21` 与历史冲突数据，真实 `InitDB` 重开两次后旧触发器 SQL 原样保留、新 4 条触发器均安装且定义稳定、全部 settings/markers 与数据逐字段不变、无重复行长；PG 重开两次 binding FK 约束集合不变。`TestEgressBindingUpdateSQLiteLegacyOrphansSurviveInstallAndCanBeRepaired`：旧库已有两条缺失引用孤儿时补装触发器并重开两次不报错、不自动修复/删除、markers/数据不变、旧触发器定义不变，随后把孤儿 client_id/outbound_id 更新到已存在 ID 修复成功且 `orphan_count=0`。
  - `TestEgressBindingUpdateSQLitePlansAndEarlyShortCircuit`：`EXPLAIN QUERY PLAN` 证实 clients 查找 `WHERE id=?` 走 `INTEGER PRIMARY KEY`、outbounds 查找走唯一索引 `idx_client_egress_bindings_outbound`；`EXPLAIN` 字节码证实 clients remark 更新、clients/outbounds `id=id` 更新的触发器在打开 `client_egress_bindings` 前先有 id 是否变化的跳转保护（`OpenRead` 在 guard 之后），client_usage 计数与 settings config 更新字节码完全不访问 `client_egress_bindings`。
  - 既有定点 `database-existing-contracts.log`：`TestOldSampleEgressBindingMigration`、`TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes`、`TestEgressBindingPreflightRejectsSharedFinalAndEarlierReject`、`TestEgressBindingPreflightRejectsImplicitDefaultOutbound`、`TestOldSampleUpgradeTwicePreservesMembershipAndOrder`、`TestBackupCarriesEveryTable`、`TestRestoreBackupConfirmedBindsCurrentAndLegacyManifest`、`TestSchemaCompatOldSQLiteDatabaseUpgradeHasCurrentTables` 双库/定向 `-race` 全部 PASS，备份恢复/迁移/升级契约未变。
  - service 真实改绑/删除回归 `service-rebind-delete-regression.log`：`TestBindingRenameReplaceDeleteAndManualPreservation`、`TestClientSingleCreatePatchDeleteAndActions`、`TestClientResourceApplyRouteGuardMaintenanceAndStopped` 双库 `-race` 全部 PASS（导入/改名/出站替换/停止后绑定切换、正常删除绑定级联及运行态拒绝路径均未被触发器破坏）。
- 环境与脱敏：所有测试在隔离私有 SQLite 文件（目录 0700、`umask 077`）与临时 PG17 私有 Unix socket 集群（UTF8、`--locale=C`、socket-only、禁 TCP，`fsync=on`、`synchronous_commit=on`、`full_page_writes=on`）运行；日志只记录分类/布尔/计数，不记录 DSN、SQL 参数、凭据或数据库错误原文。
- 边界：本轮只处理直接 SQL UPDATE 的 SQLite 新增损坏防护；这不代表正常 API 可制造孤儿，`apply` 侧对残缺配置的读取拒绝仍由既有/集成代码负责，本轮未改其代码或夹具。未处理 sqlite3 REPLACE 删除/插入语义，未改现有 FK 配置、旧触发器、PG 约束、SQLite 全局开关、schema/表格式、备份布局/恢复/迁移/权威标记；未执行整包/容量/真实面板测试。

## 02C 配置与用量分离

状态：已实现并本地提交，SQLite 与 PG17 定向测试通过。

### 结构与迁移

- 新表 `client_usage(client_id PK, total_up, total_down, base_up, base_down, online_at, cycle)`：64 位生命周期累计 `Total`、周期基线 `Base`，当前周期 = `Total - Base`；`Cycle` 记录重置次数；`online_at` 保留原秒单位。
- 旧库回填 `InspectClientUsage`/`backfillClientUsage`（标记 `settings.migration_02c_client_usage`）：`TotalUp = old.total_up + old.up`、`BaseUp = old.total_up`（下行同理），保留 `online_at`；负数与 int64 溢出判为 preflight error（对象 ID/类型/数量），不写标记。重复迁移用 `ON CONFLICT DO NOTHING`，即使标记丢失也不会把历史再加一次。
- 旧 `clients.up/down/total_up/total_down/online_at` 不再作为在线写入源：客户端保存 `Omit` 这些列；统计只写 `client_usage`。

### 服务路径

- `service/stats.go:SaveStats`：在从核心 drain 之前抓取 `client_id/name` 快照；落库按稳定 client ID 通过 `database.ApplyClientUsageDelta` 原子 upsert/累加，改名后仍记到原 ID，删除后同名新建不会被旧快照计费。保留 `pendingStats` 失败保留/合并语义。测试 seam `afterStatsDrainHook` 用于模拟 drain→write 之间改名与删除重建。
- `service/client.go`：新建/导入/批量创建写 `client_usage` 零行；编辑表单不覆盖计数；识别旧前端显式重置按钮（`up=0/down=0` 且 `totalUp/totalDown` 高于基线）后由 DB 原子 `base=total, cycle+1`，保留并发新增流量；未传值/零值且无重置信号不会清流量。
- 到期/禁用 `DepleteClients` 改用 `client_usage` 当前周期判定；周期重置 `ResetClients` 用 `ResetClientUsage` 推进基线；全局重置 `ResetAllClientsTraffic` 原子推进全部基线并重新启用禁用客户/更新审计；延迟启动仅改期限字段，不改用量政策。
- 删除客户端/入站/订阅联动清理 `client_usage`；`ClientService.Get/GetAll`、汇总 `ServerService.GetDatabaseInfo`、`LoadSubscriptionClientProjection` 投影旧 API 字段：`up/down = 当期`，`total_up/total_down = 历史(基线)`，`online_at` 来自 usage；管理端/API 读取保持一致。
- 保留限额、到期、禁用、延迟启动政策不变；并发记账/重置原子性由数据库单条 UPDATE/UPSERT 保证。

### 验证（SQLite + PG17 私有 socket）

- `database/usage_migration_test.go`：旧样本两库回填 alice `up=30,down=40,total_up=70,total_down=80` → `Total=100/120, Base=70/80, online_at` 保留；旧 API 投影仍为当期 30/40、历史 70/80；首页汇总 100/120；重置后 `+7` 得累计 107/基线 100/投影当期 7；删除 02C 标记后重跑不重复加历史；负数/溢出 preflight 报 `negative_counter`/`counter_overflow` 且不写标记。
- `service/client_usage_02c_test.go`：零值/未传不误清、显式重置与重置后 +7；drain 快照后改名仍记原客户端、删除后同名新建零流量；4 并发 worker 记账+重置后累计精确等于总和、周期数正确、重启后读取一致；`DepleteClients` 按 usage 而非旧列判定；订阅批量投影携带相同用量字段。
- `service/client_reset_test.go`/`client_reset_all_test.go` 旧测试已更新为验证 `client_usage` 与投影。
- 未测/遗留：当前 `SaveStats` 每周期抓取全量 `id/name` 快照，10 万活跃规模需由阶段 06 的稳定 ID 采集/批量持久化替换（本阶段只保证 DB 端按 ID 入账与改名/同名复用安全）；异常退出窗口仍待 06 解决。SQLite 并发测试为小规模定向，不代表 10 万吞吐。

## 后续步骤

02D 跨库迁移见后续提交与下文更新。

### 02B 审核返修：受管出站删除安全（独立提交）

- 复现：旧实现先 `corePtr.RemoveOutbound(tag)` 再清理 binding/outbound；配置有 `route.final="direct"` 时，仍可认证的受管客户会回落到默认 direct，无阻断。`TestExplicitOutboundDeleteAndRecreateDoesNotInheritBinding` 已改为先断言拒绝：错误包含 `exclusively bound`、事务回滚后 outbound/binding/有效配置字节不变、地址快捷查询仍为该客户独占出口；再经删除客户的安全路径清理，随后同 tag 重建无绑定/无受管路由，未绑定手工出站仍可删除。双库通过。

### 02B 审核返修：配置保存校验与 route.final/共享出口（独立提交）

- 修复 `validateBindingsAgainstManualRules` 曾把整份 config 误当 `route.rules` 解码、且只检查 sniff/hijack 前缀导致永远无法命中 route/reject 的问题：现在解析 `config.route.rules` 与 `route.final`，在事务内拒绝以下变更并回滚：`route.final` 指向独占绑定出站、其他用户手工规则引用独占出站 tag、手工/逻辑规则显式点名独占客户、移动/修改/部分删除生成的受管规则块。拒绝时返回明确错误，stored 与有效配置保持原样。
- `stripManagedRouteRules` 要求受管规则块完整且紧接 sniff/hijack-dns 前缀，检测重复/缺失/被移动到手工规则之后；不再静默重排或丢弃操作者规则。合法全局手工规则（domain 等）与其他未绑定用户规则仍保留。
- 迁移预检 `ExclusiveRouteRule` 增加 `route.final` 检查（final 占用专属 tag 判 `outbound_shared`），保留受管前条件拒绝/优先级冲突 `route_override` / `conditional_or_priority_conflict`；测试 `TestEgressBindingPreflightRejectsSharedFinalAndEarlierReject` 与 `TestConfigSaveRejectsManagedRuleChangesAndSharedOutbound` 双库通过。客户端删除时若存在旧手工引用仍保守保留出站（测试改为直接构造历史配置行以覆盖该路径）。

### 02B 审核返修：规则索引与批量清理（独立提交）

- 预检先构建一次 `RouteIndex`：每条规则只解码/摘要一次，建立 `simpleByUID`、`simpleByTag`、`tagComplex`、全局/复杂规则索引；每个导入项查询为 O(1) 加少量复杂规则评估，不再对每条导入项重复遍历解码全规则。`Exclusive` 同时检查 `route.final` 共享、受管前条件/拒绝规则、多用户/条件规则共享出站；无法证明的保持手工并报告。
- `backfillEgressBindings` 删除规则改为预计算索引集合（O(R+B)），插入 binding 去重按稳定对排序；`injectManagedRouteRules`/`stripManagedRouteRules` 用 pair map 单次解析规则，`validateBindingsAgainstManualRules` 用 bound user/tag map + 一次 auth_user 提取，避免规则×绑定嵌套。
- `cleanupDeletedClientOutbounds` 改为按删除集合批量查询 outbounds、一次分组统计剩余 binding、一次解析 stored config 引用集合后批量删除，不再逐出站查询/解析配置。

### 合成规模实测（隔离临时 SQLite / 临时 PG17 私有 socket，禁 TCP）

样本为旧版 schema 直接造数：N 个客户端/等量独立 socks 出站/binding 候选、N 条简单自动路由 + 100 条全局手工规则、导入批次按 1000 条分组、每 100 个客户端多入站 `[2,1]`，配置字段为合成常量。命令：
`SUI_DATA_SCALE=<n> [SUI_DB_TYPE=postgres SUI_TEST_PG_DSN=...] go test ./database -run TestDataScaleSynthetic -v -count=1`。
环境：macOS arm64，Go 1.27.3，PostgreSQL 17.10（私有 socket），SQLite 本机库。计时为单次观测（不是 P95），未做真实外联。

| 后端 | N | 造数 | 旧库升级(含 02A/02B/02C) | GetConfig 构建 | 配置字节 | 50 人地址页 | 页 SQL 数 | 1000 节点导入 dry-run | 探针后 HeapAlloc |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| SQLite | 1,000 | 12ms | 22ms | 6ms | 0.38 MB | 0.18ms | 1 | 75ms | 21 MB |
| SQLite | 10,000 | 81ms | 128ms | 46ms | 3.68 MB | 0.24ms | 1 | 262ms | 76 MB |
| SQLite | 50,000 | 360ms | 1.16s | 212ms | 18.4 MB | 0.28ms | 1 | 1.13s | 255 MB |
| SQLite | 100,000 | 712ms | 3.70s | 425ms | 36.8 MB | 0.26ms | 1 | 2.17s | 515 MB |
| PG17 | 1,000 | 21ms | 89ms | 6ms | 0.38 MB | 0.36ms | 1 | 72ms | 17 MB |
| PG17 | 10,000 | 127ms | 303ms | 50ms | 3.68 MB | 0.91ms | 1 | 284ms | 58 MB |
| PG17 | 50,000 | 580ms | 2.06s | 240ms | 18.4 MB | 3.14ms | 1 | 1.21s | 253 MB |
| PG17 | 100,000 | 1.30s | 5.23s | 479ms | 36.8 MB | 6.08ms | 1 | 2.36s | 712 MB |

说明/未测：地址页 50 人查询恒为 1 条 SQL，不随规则数或绑定总数增长；config 构建仍为 O(绑定数+规则数) 且一次性输出 36MB 配置，10 万规模的核内配置加载/热重载未测；HeapAlloc 为探针结束后的 Go 堆快照，不等于进程 RSS 峰值；升级未覆盖真实 10 万用户原库的磁盘/WAL 与中断恢复；1000 节点 dry-run 含完整 sing-box 配置校验，2.36s 为合成配置校验成本，真实导入批量写仍需 03/06 优化。内部复杂逻辑/条件规则数量若很大时仍按候选-复杂规则评估，需在后续规模验证中监控。

### 02C 审核返修：重试保留首次稳定 ID 与提交错误传播（独立提交）

- `service/stats.go`：`SaveStats` 不再在 defer 中吞掉提交错误；拆出 `saveStatsDrained` 显式处理事务失败/提交失败并返回错误。待重试用量改为 `pendingUsage map[clientID]*pendingUserDelta`，首次排空时即按首次 identity 快照解析为稳定 ID；后续新排空按新快照解析，二者**按 client ID 分开合并**（只合并同一 ID 的改名用户，不按名称合并），历史统计行仍保留原排空名称。
- 任一写入或提交失败时回滚事务并恢复合并后的 `pendingStats`/`pendingUsage`；成功后才清空并更新 onlineResources。`statsCommit` 为测试 seam 模拟 commit 错误。
- 双库回归 `TestStatsRetryKeepsFirstStableIDAndPropagatesCommitError`：首次排空写入后 commit 失败错误返回调用方且用量落库为 0、pending 保留 alice(100)/bob(200)；改名 alice（同 ID）、删除 bob 后同名重建（新 ID）、新增 charlie，下一轮新排空含新 bob 7/charlie 11/alice-renamed 5；重试成功后 alice-renamed=105（旧量不丢）、新 bob 仅 7（旧 200 不转给新 ID）、charlie=11、旧 bob 用量不存在、pending 清空。
- 未变范围：认证时绑定 ID、去掉全表快照、持久重放批次仍由 sessions/阶段 06 承担；本分支未改 core/。

## 02D SQLite ↔ PostgreSQL 受控双向迁移

状态：已实现并本地提交，SQLite 与临时 PG17 定向测试通过；CLI 与业务入口共用同一实现。

### 真实业务调用签名（供 dbadmin 03D 接入）

- 预检：`database.PreflightMigration(opts database.MigrationOptions) (*database.MigrationPreflight, error)`
- 确认后执行：`database.RunMigration(opts database.MigrationOptions, confirmToken string) (*database.MigrationResult, error)`
- 选项：
  - `MigrationOptions.Source{Type: "auto"|"sqlite"|"backup"|"postgres", Path, DSN}`，DSN 不序列化/不打印；`Target{Type: "sqlite"|"postgres", Path, DSN}`。`Exclude` 受控迁移只允许 `stats`；`SafetyDir` 可选。
  - `MigrationPreflight` 返回来源/目标类型、目标是否已存在/是否覆盖、各表行数、数据冲突（对象 ID/类型/数量）、有效期和 `ConfirmToken`；`Valid=false` 时不得执行。
  - `MigrationResult` 返回 `Verified`、验证项（含脱敏汇总，不含凭据）、表行数、`TotalDurationMs`、`StopWriteDurationMs`、`PeakMemoryBytes`、`TempDiskBytes`、SQLite 覆盖前安全备份路径 `SafetyBackup`、回退提示。
- CLI：`sui dbmigrate preflight ...` 与 `sui dbmigrate run ... --confirm <token>`；DSN 只从 `SUI_MIGRATE_SOURCE_DSN` / `SUI_MIGRATE_TARGET_DSN`（可用 `--source-dsn-env`/`--target-dsn-env` 改名）读取，不出现在命令行或输出。

### 流程与复用

- 复用 01F 的 `.suibak` 受控格式、格式/结构版本校验、SHA256/大小/表列白名单/行数校验、安全备份、隔离暂存、原子切换和序列校准；未新建第二套备份格式。新增独立校验入口 `InspectBackupFile`、`BuildBackupFromDB`，并通用化 `restoreBackupInTransactionOnDB` 支持跨库目标、目标 schema 准备、提交前业务验证回调与测试中断 seam `MigrationCommitHook`。
- 旧 `.db`（或任意 SQLite 源）先复制到隔离临时目录（连同 `-wal`/`-shm`，源库只读不改），在副本上执行 `migration.UpgradeSQLitePath`：旧版本迁移链 + 02 表结构/hook + 数据标记全部在单事务；预检失败（非法 JSON/孤儿/负数/溢出等）返回冲突报告且不写成功标记。当前 `.suibak` / 当前 PG 源在隔离副本/临时库完成校验与统一当前 schema 投影后，统一导出受控 `.suibak` 再写入目标。
- 目标校验：拒绝源/目标同路径或当前配置的活动库；目标 PostgreSQL 只接受空库或 s-ui 库；目标 SQLite 必须完整、无活动 WAL；已有目标必须匹配预检 `TargetExists/Overwrite` 且确认 token 绑定源摘要、目标指纹、选项哈希与 30 分钟有效期，目标/源任一变化或重复使用均拒绝。
- 目标写入：SQLite 在目标目录写临时库、目标事务内恢复+校验后原子替换，已有目标保留 `*.pre-migrate-*` 安全备份；PostgreSQL 在单事务内 `AutoMigrate`+显式约束+锁表+DELETE/INSERT（保留原主键）+序列校准+提交前校验，失败整体回滚。排除 `stats` 时只跳过历史统计表，`client_usage` 始终保留并在新目标为空统计；已有目标保留原 excluded 表行。
- 校验（全部在目标切换提交前完成）：所有包含表逐行规范化内容摘要（计数 + 全列 SHA256 累积，跨 SQLite/PG 类型规范化）比对；`client_inbounds` 顺序、binding/usage 外键孤儿=0、clients 与 usage 行数一致；管理员与 API Token 行摘要；面板 secret 一致；订阅组/成员密文、SubID、短码、吊销状态逐行一致并用面板 secret 实际 AES-GCM 解密比对明文（不输出 token）；累计用量总和一致（即使排除 stats）；真实导入批结果随表迁移。
- 不复制生产连接密码、不自动切换服务后端；报告明确停写、切换与回退步骤：保持源库不动，停面板/停写→切换配置指向目标→启动校验；回退为恢复原配置指向未改动的源库或 SQLite 安全备份。

### 验证（SQLite + PG17 私有 socket，禁 TCP）

- `database/migration_transfer_test.go`：
  - 旧 `.db` → 新 SQLite、旧 `.db` → PG：保留管理员/secret/Token/订阅密文（解密=2）/导入幂等键/组顺序/TLS/入站顺序 `[12,10,11]`/绑定/旧外部链接/用量；目标重启 `InitDB` 不重扫；新增客户端 ID 序列 > 原最大 ID 且建关联；迁移后继续 `+7` 记账；保留的导入批按原 Idempotency-Key 重放返回 `Replayed` 且不新增行；源文件 SHA256 前后一致。
  - 新 SQLite → PG → SQLite 与 PG → SQLite → PG：每段验证重启、新建、继续统计、旧链接、重放，往返后客户端/用量（107/120）与新增记录一致。
  - 当前 `.suibak` → PG 且 `Exclude=stats`：验证 `stats_excluded_client_usage_preserved`，目标 stats=0 而累计用量/基线保留。
  - 损坏输入：截断 `.suibak` 与损坏 SQLite 均在预检拒绝且目标不变；目标替换事务内注入 `MigrationCommitHook` 失败后已有 SQLite/PG 目标文件/数据完全不变、源不变，清除故障后用同一 token 重试成功（SQLite 生成安全备份）；预检后篡改目标使旧 token 被拒绝；成功后再用旧 token 被拒绝。
  - `cmd/dbmigrate_test.go`：CLI `preflight` 输出有效 token，`run --confirm` 成功写入目标，重复 token 非零退出并提示目标已变化。
- 未测/遗留：真实大库（10 万行）迁移的磁盘峰值、空间不足精确注入、PG 原生 dump 路径（仅可信运维）、面板 03D UI 接线与真实面板停写切换/回退流程待集成；`Exclude` 目前只支持 `stats`（符合排除历史统计要求，其他表排除会明确拒绝）。

### 02BC 复审返修 1：预检手工规则收录去除平方扫描（独立提交）

- `database/egress_binding.go:PreflightEgressBindings` 手工规则清单原先对每条规则遍历 `plans` 找 `covered`（一一命中时为 O(规则数×绑定数)）；改为在已确定、排序后的 `plans` 上构建 `coveredClients` ID 集合并 O(1) 查询；冲突/歧义/未批准候选不进入集合，冲突报告、手工路由保留与移除顺序不变。原 `TestOldSampleEgressBindingMigration`、`TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes`、`TestEgressBindingPreflightRejectsSharedFinalAndEarlierReject` 双库通过。
- 复用 `TestDataScaleSynthetic`（先建空 `client_egress_bindings` 后单独计时 `PreflightEgressBindings`，再走完整升级）实测 1k/10k/50k/100k（同机同夹具，单次观测）：
  - SQLite：preflight 7ms / 45ms / 230ms / 470ms；完整升级 19ms / 103ms / 502ms / 1.08s。
  - PG17：preflight 6ms / 46ms / 248ms / 522ms；完整升级 89ms / 281ms / 1.31s / 2.57s。
- 规模增长近似线性（100k 预检约 0.47–0.52s）；未测真实生产分布中的大量复杂/条件规则比例。

### 02BC 复审返修 2：在线列表线性去重与单一记账链（独立提交）

- `service/stats.go:saveStatsDrained` 移除 `appendUnique` 的逐行线性扫描，改为 `aggregateOnlineFromStats` 每类一个 `seen` map，按首次出现顺序 O(n) 去重（inbound/outbound/user 各自独立，双向重复只保留一次）。
- 删除仅测试调用的重复记账逻辑 `persistUserTraffic`/`statsTraffic`；`TestStatsStableIDAcrossRenameAndSameNameReuse` 改为直接走实际 `saveStatsDrained` 链路（改名快照后落库、删除后同名重建不串账），保留 `TestStatsRetryKeepsFirstStableIDAndPropagatesCommitError` 的 ID 重试、commit 错误传播与回滚断言。
- 新增 `TestOnlineAggregationOrderAndBidirectionalDedup`（聚合顺序 + 实际 `GetOnlines` 顺序，双库）与门控 `TestOnlineAggregationScale` 单独量化在线列表聚合（不含落库）：`SUI_STATS_AGG_N=10000` 20k 行 1.64ms，`100000` 200k 行 11.73ms（线性）。
- 定向 race：`go test -race ./service -run '^(TestStatsStableIDAcrossRenameAndSameNameReuse|TestStatsRetryKeepsFirstStableIDAndPropagatesCommitError|TestOnlineAggregationOrderAndBidirectionalDedup|TestUsageConcurrentAccountingAndReset)$'`（SQLite+PG 私有 socket）通过。未测/遗留：完整 10 万活跃落库吞吐与持久批次仍由阶段 06 负责，本项不冒充实测。

### 02BC 复审返修 3：受管出口 edit/new 与隐式默认出口安全（独立提交）

- 复现三类风险并修复业务路径（不改 core、不改现场路由、不猜默认）：
  1. `OutboundService.Save` edit/new 原先在 core/DB 副作用前无校验：受管出口可被改成 `direct`/`block`，且 `new` 携带已有 `id` 会绕过 edit 直接覆盖受管行。现统一在核心/DB 修改前校验：拒绝 `new` 带非零 `id`；非空 type/tag；标签唯一；受管绑定出口禁止改成 direct/block；所有拒绝均无先行副作用。
  2. 受管出口改 tag：先在 stored config 的 route 规则/`route.final` 引用集合中检查旧 tag 与新 tag，任一被手工路由/final 引用即明确拒绝（旧手工路由保持可用）；无冲突改名/合法换地址仍可用，binding 按 outbound ID 保持。
  3. `route.final` 未设置时首个出站隐式成为默认：`OutboundService` 校验若受管出口当前为首个有效出站则拒绝修改，直到显式配置 `route.final`；`ConfigService.Save(config)`/`validateBindingsAgainstManualRules` 拒绝保存后首个出站为受管且 final 为空；`ImportService.prospectiveConfig` 导入整批校验拒绝并回滚，不留下 clients/outbounds/bindings；迁移预检 `PreflightEgressBindings` 同样把 final 为空且为首个出站的受管候选判 `outbound_shared` 并保留旧规则。
- 测试（SQLite+PG 双库）：`TestManagedOutboundEditAndNewSafety` 覆盖 direct/block 拒绝、new 带 id 拒绝、旧 tag 手工引用拒绝、新 tag 命中 route.final 拒绝、无冲突改名与合法换地址成功、隐式默认场景拒绝直到显式 final；`TestImportRejectedWhenImplicitDefaultWouldBeBound` 覆盖导入整批回滚；`TestEgressBindingPreflightRejectsImplicitDefaultOutbound` 覆盖迁移预检冲突与规则保留。合法手工未绑定出口编辑/删除仍保持原行为。

### 02B 复审返修：无运行核心时不再调度异步重启（独立提交）

- `service/config.go:ConfigService.Save` 在提交后的 defer 中原本无条件 `go restartCoreWithConfig / go RestartCore`；无运行核心（如测试/CLI/已停核心）时仍会异步读取全局 `corePtr` 和 `settings.maintenance`，与用例恢复 `corePtr`/清理临时库交错产生 DATA RACE，并让 50 人地址页多出无意义的 maintenance 查询。现仅当 `corePtr != nil && corePtr.IsRunning()` 时才调度重启协程，并以拷贝后的 config 数据传入；无运行核心时保存完成后直接返回，停止的核心仍由 watchdog 负责启动。保留真实配置保存、拒绝/回滚断言与运行核心路径。
- 验证：`go test -race ./service -run '^(TestBindingRenameReplaceDeleteAndManualPreservation|TestConfigSaveRejectsManagedRuleChangesAndSharedOutbound)$/^sqlite$' -count=3` 通过；相邻双库 postgres 定向 race 通过。

### V2 双库复现实证返修 1：客户创建拒绝非零 ID/不 upsert 覆盖（独立提交）

- `service/client.go:ClientService.Save`：`new` 拒绝携带非零 `id`（原经 GORM `Save` 会覆盖既有客户并沿用旧绑定/用量，或占用未建 ID）；`edit` 要求非零 id 且不存在的 ID 仍走读取旧行报错，不会转成创建；`addbulk` 在写入前校验批内所有项，任意非零 id 立即整批报错并回滚，混合批不落任何行。合法 `ClientService` 创建（id 缺省/0）、编辑、`ImportService.writeBatch` 的 addbulk/重放与受控迁移/恢复（直接 DB 保留 ID）不经过该创建限制。
- 双库回归 `TestClientCreateRejectsNonZeroIDAndEditNeverCreates`：覆盖 new 带既有 ID/未使用 ID 拒绝、edit 缺失 ID 不创建、addbulk 混合异常整批回滚、原客户/关联/绑定/配置/用量不变、正常 addbulk 与 edit 仍成功；并复跑 `TestImportBindingsDryRunReplayAndApplyFailure`、`TestImportNodesCreatesNumberedBatch`、`TestImportDryRunWritesNothing` 双库通过。

### V2 双库复现实证返修 2：删除/编辑未绑定默认出口不得让受管出口成为隐式默认（独立提交）

- 新增 `validateNoBoundImplicitDefaultAfterChange` 并在 `OutboundService.Save` 的 `new`/`edit`/`del` 全部路径调用：当 stored config 的 `route.final` 未设置时，模拟变更后的有效出站顺序（与 `GetAllConfig` 同扫描顺序），若首个有效出站为独占绑定出口则明确拒绝（错误列出该 tag 与绑定客户，不猜默认、不自动改 `route.final`）。删除未绑定首个 `direct`、把未绑定/受管出口编辑成首个默认等路径都被拦截；显式设置 `route.final` 后删除安全，实际 `GetConfig` 与地址页展示/解析一致。
- 双库测试 `TestDeletingUnboundDefaultCannotMakeBoundOutboundImplicitDefault`：删首个 direct 被拒且 direct/受管出口/有效配置不变；删绑定出口仍被拒；显式 `route.final=manual-default` 后删除 direct 成功，绑定客户仍走 binding 出口、未绑定用户走 manual-default。

### 02B 同根因收口：默认首项确定性、删除保护复用与导入预检一致（独立提交）

- 默认首个出站（`route.final` 未设置时）统一按主键升序：`OutboundService.GetAllConfig`、`firstEffectiveOutbound`、删除/编辑后模拟首项、`database.PreflightEgressBindings` 均使用 `ORDER BY id ASC`，不再依赖 PG UPDATE 后无 ORDER BY 的物理顺序；有疑义/冲突继续保留手工规则并报告。
- 删除/编辑后模拟首项改为 `WHERE id <> removed ORDER BY id ASC LIMIT 1` 只取首行 id/tag + 绑定查询，不再加载十万出站完整 options；`validateBindingsAgainstManualRules` 即使 `route` 缺失或为 null 也不再跳过隐式默认检查，空路由/无 route/删除 direct 后受管首项均拒绝（不改变核心/数据）；合法手工默认出口与显式 final 保持可用。
- `ImportService.prospectiveConfig` 的 dry-run 传入本批新增出站 tag 集合，与写事务内已有 binding 一起判断首项，空出站/无 final 时 dry-run 与真实导入一致拒绝且不落行；`ClientService.Save` 的 `addbulk`/`editbulk` 对 null 元素返回业务错误并整批回滚，无 panic。
- 双库回归：`TestImportRejectedWhenImplicitDefaultWouldBeBound`（新增强制 dry-run 一致性）、`TestConfigSaveWithoutRouteStillRejectsImplicitDefault`、`TestClientCreateRejectsNonZeroIDAndEditNeverCreates`（新增 null 元素整批失败）、`TestDeletingUnboundDefaultCannotMakeBoundOutboundImplicitDefault`、`TestManagedOutboundEditAndNewSafety`、`TestEgressBindingPreflightRejectsImplicitDefaultOutbound` 全通过。

### 02D 复审返修 1：目标保护、DSN 脱敏与 CLI 错误传播（独立提交）

- `isConfiguredActiveTarget` 读取配置错误不再返回 false：`SUI_DB_ENV_FILE` 不可读等直接报错（`TestMigrationTargetProtectionAndRedaction/config-read-error-propagates`）。
- 源/目标同一性：SQLite 用 `Abs+Clean+EvalSymlinks` 与 `os.SameFile` 拒绝路径别名/同文件；PostgreSQL 用 `pg_control_system().system_identifier + pg_database.oid` 判定同库（不同连接参数也拒绝，不同实例同名库不误拒），无法查询身份时拒绝；两侧均要求 `current_schema()=public`，避免按 public 校验却写入其他 schema。
- SQLite 已有目标必须先证明是完整 s-ui 库（settings/clients/inbounds 同时存在）且所有用户表均在 schema 白名单，拒绝其他应用或含未知业务表的目标。
- PG 目标指纹从表行数升级为逐表规范化内容摘要（同数 UPDATE 也会变化）。`redactDSN` 仅保留 `scheme://host/path`，去除 userinfo/query/fragment；错误信息替换 URL 密码、查询参数值及 key=value 敏感值；合成哨兵 `SENTINEL_PW_123`/`SENTINEL_QUERY_456` 验证成功与失败路径均不回显。
- CLI `dbmigrate` 的 JSON Encode 错误不再忽略，返回非零并通过测试 `failingWriter` 验证。
- 新增 `TestMigrationSourceWALCopyConsistency` 覆盖源 WAL 中包含已提交行的迁移、预检后源变更 token 失效。双库迁移测试及 CLI 测试通过。

### 02D 复审返修 2：目标复验、持久安全备份、原子切换与稳定源副本（独立提交）

- PostgreSQL 目标：已有目标在覆盖前用 `BuildBackupFromDB` 生成持久 `.suibak` 安全备份（默认配置数据目录或 `SafetyDir`，0600，`InspectBackupFile` 校验，不放在结束删除的 workDir），备份后再次校验目标摘要；恢复事务新增 `preSwitchVerify`（任何 DDL 前）和 `afterLockVerify`（`LOCK TABLE ACCESS EXCLUSIVE` 后、切换前）在**同一写事务内**复验实际目标表集合与逐表内容摘要，等行数 UPDATE/并发写会在覆盖前中止并回滚，安全备份随失败清理。
- SQLite 目标：不再“旧库移走→新库改名”留无目标间隙；在原目标仍在时复制校验持久安全备份（哈希/`quick_check` 匹配预检指纹），再用 `os.Rename` 原子覆盖；切换前重新 `validateTarget` 并比对预检指纹（覆盖预检后新建/同路径变更），安全备份目录错误、切换失败（`MigrationBeforeTargetSwitchHook`）均不改动原目标且清理未生效备份；成功后 fsync 目录。新增 `MigrationBeforeApplyHook` 模拟并发写，SQLite/PG 均拒绝且不覆盖。
- 源 SQLite：复制主库时同时复制并哈希校验 `-wal`/`-shm`；非空 WAL 缺少非空 SHM 明确拒绝不完整副本；复制前后再次哈希主库/WAL/SHM，检测到复制期间变更即拒绝（`MigrationAfterSourceCopyHook` 测试）；哈希不一致或快速检查失败不产生目标。
- 新增 `TestMigrationTargetChangeDuringApplyAndSafetyBackups`（SQLite 切换失败/安全目录失败/并发写/源变更期间拒绝、PG 已有目标安全备份有效且含旧标记行、同数 UPDATE 后拒绝覆盖；旧目标在失败后仍为操作者最新内容而非被迁移覆盖）；原迁移/往返/中断测试继续通过。

### 02D 复审返修 3：一次性确认状态与源备份排除范围（独立提交）

- 移除公开常量摘要式 token；`PreflightMigration` 生成随机一次性确认（`id.secret`），在受限本地目录（`opts.StateDir` / `SUI_MIGRATE_STATE_DIR` / 配置数据目录下 `.migration-state`，目录 0700、文件 0600）保存仅含哈希与元数据的 JSON 状态（无 DSN/明文凭据、无敏感选项值）。状态绑定 `optionsHash`（含源/目标配置、排除项、SafetyDir/StateDir 哈希）、源摘要、目标摘要、签发/过期时间（默认 30 分钟）。
- `RunMigration` 用 `O_CREATE|O_EXCL` 锁文件保证跨 CLI 进程原子互斥：并发请求或已消费/中断中的 token 立即拒绝；校验 secret、pending 状态、过期、选项/源/目标摘要；在目标写入前将状态改为 `in_progress`；若失败且重新校验证明目标仍与预检状态一致（事务/临时库已回滚、未切换）才恢复 `pending` 允许重试，否则保留 `in_progress`（需重新预检）；成功后持久标记 `consumed`，即使目标内容与预检完全相同也拒绝同内容重放。CLI 新增 `--state-dir`；dbadmin 可将返回的不透明 token 绑定本进程管理员会话内部持有，无需改业务签名。
- `.suibak` 来源排除项：读取 manifest.Excluded，仅允许 `stats`；其他排除（如 `changes`）在预检明确拒绝；仅排除 stats 时自动并入本次有效排除集并在预检/结果 `Excluded` 展示，目标不把未包含的 stats 当空表清空已有统计，`client_usage` 始终保留并验证。
- 新测试 `TestMigrationConfirmationStateOneTimeAndBinding`（状态文件权限、选项变更拒绝、过期拒绝、同内容目标成功后重放拒绝、并发同 token 仅一次成功）、`TestMigrationSourceBackupExclusions`（源备份排除 stats 透传且用量保留、源备份排除 changes 预检拒绝）；双库通过。

### 02D 复审返修 4：订阅密文批量核验与耗时语义（独立提交）

- `verifySubscriptionTokens` 改为按主键 keyset 每 500 行批量读取源/目标两侧订阅组与成员，不再逐成员 SELECT；对每个非空 `token_enc` 在源、目标两侧都用面板 secret 实际 AES-GCM 解密，任一侧解密失败明确报错，不再允许“两边都解密失败也算通过”，并比对 SubID/短码/吊销/密文与明文；空 `token_enc` 按合法旧语义处理。
- 新增内部测试 `TestVerifySubscriptionTokensBatchGrowthAndDecryptErrors`：1k/10k 订阅密文核对通过且 SQL 数有界线性（chunk 500，上限断言），目标密文损坏与非空非法密文双侧均报错。
- 清理 `RunMigration` 中 verify 回调尚未执行就检查 `verifyErr` 的无效代码；目标耗时字段区分：`StopWriteDurationMs`/`TargetSwitchDurationMs` 仅表示目标事务/切换窗口，新增 `SourceWriteStopMeasured=false` 与 `OfflineSwitchRequired=true`，Note 明确源停写未测量未强制、不得将目标写入耗时当作源停写证明，需离线停写/停面板后切换。
- 保留 01F 同库恢复回归：数据库包既有 `TestSuibakRoundTripBothBackends`、恢复边界/晚失败回滚/序列与预览清理测试继续通过；本轮新增/回归的 SQLite↔PG 双库、旧库、中断回退与 01F 恢复测试除已知交给 integration 的 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes` 夹具红灯（本人未改该文件）外均通过。

### 02D 切换复审返修 1：SQLite 最终切换锁/原子创建、源侧车与临时权限（独立提交）

- 已有 SQLite 目标不再 `validateTarget → 复制备份 → rename` 覆盖：改为打开真实目标连接（`_txlock=immediate&_busy_timeout=10000`）在**单一一致性写事务**内完成目标表/内容复验、`suibak.go` 锁内持久 `.suibak` 安全备份（校验和/行数验证 + fsync）、切换、序列/计数校验与提交；不再替换 inode，已打开的写句柄仍指向同一文件，提交前其他写连接被真实写锁阻止。安全备份由 01F 路径生成并已实际恢复到新 SQLite 证明旧标记数据可用；成功后 checkpoint/关闭并检查无热 sidecar。
- 预检时不存在的新 SQLite 目标：临时库先以 0600 创建再打开（消除明文权限窗口），最终用 `os.Link(temp, target)` 原子创建目标名，目标已出现（并发或 hook 新建）返回 EEXIST 拒绝覆盖，不 rename 覆盖；成功后清理临时文件并 fsync 目录；目标权限 0600。
- `MigrationBeforeTargetSwitchHook` 移到锁内实际切换前；新增测试在 hook 用独立连接提交目标 UPDATE（被写锁 BUSY 阻止）以及 hook 新建同路径目标（链接失败拒绝且新目标保留）。源库：显式检查/拒绝热 `-journal`、孤立 `-wal/-shm`、非普通文件/不可读旁文件、非空 WAL 缺 SHM；复制前记录主库与 sidecar 哈希/摘要并连同 sidecar 复制，验证工作副本哈希与确认快照一致；复制后再次检查主库与 sidecar（覆盖初始无 WAL、复制期间首次生成非空 WAL 的情形），变更即拒绝且不产生目标/不修改源。
- 测试新增/更新：`TestSQLiteLateTargetWriteAtSwitchHookAndNewTargetRace`、`TestSQLiteSourceSidecarsAndFirstWALDuringCopy`、`TestMigrationNewSQLiteTargetPermissions`、`TestMigrationTargetChangeDuringApplyAndSafetyBackups`（安全备份改为可校验 `.suibak` 并经 `RestoreBackup` 恢复旧标记行）；既有迁移/恢复/中断用例双库通过。

### 02D 切换复审返修 2：PostgreSQL 锁内同源备份/身份绑定与失败结果分类（独立提交）

- `applyPostgresMigration` 不再在业务事务外 `BuildBackupFromDB`；已有目标的安全备份在目标事务取得 `ACCESS EXCLUSIVE` 锁后、切换前由 `suibak.go` 既有的 `writeSafetyBackupWithTxDir` 从同一 tx 快照生成到持久安全目录（默认配置数据目录或 `SafetyDir`），落盘 `fsync` 并立即 `inspectBackupWithSpecs` 校验后再读取/暂存/切换，安全备份路径仅在成功结果或失败错误中给出；新目标失败依赖单事务回滚（DDL+数据）不残留表。
- 同一锁定边界顺序：事务内 `SET LOCAL search_path TO public` → 锁前核对身份/表集/内容摘要 → `AutoMigrate` + 显式约束 → 对包含表 `LOCK ACCESS EXCLUSIVE` → 锁后复核摘要 → 锁内备份+校验 → 可选 `MigrationBeforeTargetSwitchHook` 再核对状态/摘要（另一连接在锁内被阻塞）→ 切换/序列/校验/提交。`verifyTargetDigestsInTx` 同时校验 PostgreSQL `system_identifier + pg_database.oid`，同 DSN 删除重建后的空库/同内容库会使旧确认失效；目标 schema 严格 public，查询/校验/事务写入一致；PG 目标表校验要求 settings/clients/inbounds 全在、拒绝任何未知持久表（包括遗留 `sui_restore_*` 前缀）。
- 失败语义：`restoreBackupInTransactionOnDB` 提交错误包裹为 `migrationCommitUncertainError`；`migrationApplyError` 区分 `Retryable`（事务/校验/备份前失败且重新校验目标指纹仍等于预检状态才恢复 `pending`）与 `Uncertain`（提交结果未知/已切换后失败：保留唯一持久安全备份、状态留在 `in_progress`、不回退 token、错误与日志给出安全备份路径与不确定说明）。状态写失败不再被吞：in_progress 写失败在触碰目标前返回；consumed 写失败返回“已应用但状态未持久化”并附安全备份路径，磁盘保持 in_progress 拒绝重投。
- 双库/定向测试：`TestMigrationPGLockedSafetyAndUncertainOutcome`（锁内安全备份后并发 UPDATE 被 `ACCESS EXCLUSIVE` 阻塞；安全备份经迁移恢复到新 SQLite 找回旧标记；新 PG 目标注入失败回滚无表并可同 token 重试；模拟提交响应丢失后安全备份保留、目标已应用、token 不可重放）、`TestMigrationPGSchemaAndIdentityBinding`（部分同名表/未知表/`sui_restore_` 表拒绝；`search_path` 指向其他 schema 仍只读写 public；同 DSN 删除重建空库旧 token 拒绝）、既有 PG 中断用例检查失败后安全备份有效；`TestMigrationStateDirSecurityAndCleanup` 与 `TestMigrationStateWriteErrorsPropagate`（见下）；双库迁移/恢复/排除/序列回滚测试全通过。

### 02D 切换复审返修 3：确认状态目录私有化、异常文件拒绝、清理与切换前复查（独立提交）

- `resolveMigrationStateDir` 不再对已有目录 `os.Chmod`：显式/默认目录必须已是当前用户所有、真实目录（拒绝 symlink/文件）、权限恰为 0700；不存在时以 0700 创建并复核。已有 0755 运维目录只报错不修改权限。状态文件读取校验 `Lstat`（拒 symlink/非普通文件/非当前用户/权限非 0600/大小异常/JSON 异常/字段畸形/状态非法），用 `O_NOFOLLOW` 打开；写入用同目录 0600 临时文件 `fsync` + rename + 目录 `fsync`，并校验旧文件类型/权限/属主。
- `pruneMigrationStateDir` 仅清理命名匹配的过期 pending（过期且重写/修改时间超过 1 小时宽限）和已消费超过 24 小时的文件；不删除 in_progress、未过期 pending、锁文件、无关文件/目录；不修改异常条目（读取时拒绝）。`RunMigration` 在进入 apply 前写入 `in_progress` 后，通过 `switchGuard` 在每个实际目标写入/切换点（DDL 前、加锁后、备份后 hook 后、新 SQLite 链接前）重读状态并核对哈希/状态/**临近过期**；临近过期/状态被改动返回不可重试错误，不重开 token。
- 测试：状态目录 0755 不改权限、symlink/文件拒绝、状态文件权限/symlink/损坏拒绝且目标不被触碰、hook 在切换前把状态改成过期后拒绝且 source/target 不变、旧过期/旧 consumed 清理且 active/in_progress/无关文件保留、CLI 跨进程（子进程 `TestDBMigrateCLIHelperProcess`）preflight→run 成功且重复 token 被拒、in_progress/consumed 状态写失败错误传播；原 CLI 同进程过期/并发/重复/参数变更/同内容重放测试继续通过。

### 02D 切换复审最终状态与边界（提交 23c5a14、c8e051a）

- 失败注入真实状态：
  - 已有 SQLite 目标在锁内 hook 尝试独立连接 UPDATE 被写锁 BUSY 阻止；迁移成功，目标为源数据，持久 `.suibak` 安全备份可经 `RestoreBackup` 完整恢复旧标记行。新 SQLite 目标在 hook 被新建时硬链接返回 EEXIST，迁移拒绝、hook 目标保持原内容、源不变。
  - 新 PostgreSQL 目标在提交前注入失败后事务回滚，public 表数=0、无残留数据；同 token 因目标指纹仍等于预检状态而恢复 pending 并重试成功。已有 PG 目标切入失败后目标旧标记仍在、安全备份有效；并发写 hook 在 `ACCESS EXCLUSIVE` 锁内尝试 UPDATE 被 `lock_timeout` 阻塞；模拟提交响应丢失（实际已提交）时目标为新数据、状态留 in_progress、不重试该 token，错误与日志含持久 `.suibak` 安全备份路径且备份可校验恢复。
  - 状态文件损坏/symlink/权限异常、状态目录 0755/symlink/文件、临近切换过期、状态 in_progress/consumed 写失败均明确失败；目标未污染或已应用时磁盘保持 in_progress 拒绝重投。
- 边界/未测：真实 10 万行大库的磁盘空间不足与断电（kill -9）时间点仅由事务/链接/同步顺序和失败 hook 覆盖，未在真实电源故障下实测；跨平台 Windows 文件锁/硬链接语义未适配；源 SQLite 复制仍要求离线稳定快照（写入期间的复制被哈希/侧车检查拒绝而非使用 SQLite 在线 backup API）；面板外层跨进程互斥和 UI 路径由 dbadmin/集成负责，`MigrationResult` 业务签名未改。
- 已知红灯：`database/egress_binding_test.go` 的 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes` 正例夹具归 integration 修正，data 树未改该文件；除它之外的 `go test ./database ./cmd/...` 与全部 01F 同库恢复、02D 双向/旧备份/排除/序列回滚/中断用例通过。

## 03 幂等表与历史备份兼容（合并 486b2c7 后）

### 合并核对

- 起点干净 `1517644f5c00fe513cb89d891885ec3c22da0ae9`；授权合并 `486b2c786da856fc5cb213190210371aa3d0234e`（父 `4f0bd8d28a59fc9ab2cebdd6e198f8b8db14b3b1`），共同祖先 `dd4844e5e6708e6a3ea90913369424377fefb391`；相对祖先文件交集为空，`git merge --no-ff --no-edit` 无冲突生成 `c003d9b`。合入目标仅新增 `client_idempotencies` 模型、`schema.go` 注册行及测试，并承接已验 V1/V2/订阅/集成历史；未修改这些历史内容。合并后原 01F/02 严格恢复断言全部保留，仅补齐测试夹具中新增的 20 表象（`backup_test.go` 种子一行、`suibak_test.go` 列表一项）。

### 实现（提交 `0a1f6c0`，`database/schema_compat.go`、`suibak.go`、`migration_transfer.go`）

- 独立布局标识：新备份 manifest 写入 `schemaLayout: "s-ui-20"`（不随发行版本号变化）。显式标记为当前布局时必须恰好包含全部 20 表（含排除项也须在 20 表集合内），缺任一表报 `backup manifest is missing tables`，不会被解释成 19 表旧包；未知布局标识直接拒绝。
- 无布局标识旧包只接受确证历史集合：16 表（01F）、17（+client_inbounds）、18（+client_egress_bindings）、19（+client_usage），以及合并前现有完整 20 表（走原快速路径）。表集合不连续/缺表/多表、未知/重复/负数/重叠排除、未知列/类型错误仍按原严格校验拒绝；新生成包始终带布局标识。
- 无标识 20 表裁决：只有 `client_idempotencies` 与 `client_inbounds`/`client_egress_bindings`/`client_usage` 均实际包含在 `tables`（不是仅出现在 `excluded` 凑满 20 表集合）才按当前布局接受；例如 19 表旧包补 `excluded=["client_idempotencies"]` 会被明确拒绝（“indistinguishable from a legacy layout with a fabricated exclusion”），预览、`RestoreBackup` 与迁移预检一致拒绝，不触碰目标旧记录。
- 旧布局恢复/迁移统一先在隔离临时 SQLite 当前 schema 副本恢复旧 payload，再清除“旧布局中不存在的表”对应的 02A/02B/02C 数据迁移标记并执行既有 `runDataMigration`（`client_inbounds` 按旧 clients.inbounds 顺序回填、`client_usage` 由旧 up/down/total 折算、`client_egress_bindings` 只认已证导入+路由证据），最后导出带当前布局标识的 `.suibak` 走原当前布局恢复快速路径；源备份与源库只读不改。旧布局缺少 `client_idempotencies` 时规范化结果包含空表，因此恢复会清掉目标过期幂等行；不会把缺失关系/用量表当空表清掉目标旧数据。旧布局排除被重建输入表（clients/inbounds/outbounds/import_batches/settings）或派生新表（client_inbounds/client_egress_bindings/client_usage/client_idempotencies）时明确拒绝，避免保留目标行与恢复数据不一致；stats/changes 等历史合法排除保留目标行。跨库迁移源为旧包时同样先规范化为当前布局再进入现有 02D 流程。
- 同库恢复目标保护：`verifyRestoreTargetSchema` 在锁内、安全备份前要求目标已是当前 20 表且列完整、无未知表；旧目标结构明确要求先升级（不静默升级现役库）；旧包规范化只在隔离暂存副本运行。跨库迁移目标仍按 02D 的显式 `prepareSchema` 事务/lock/安全备份路径升级并保持回滚。
- 验证证据（SQLite 与临时 PG17 私有 socket 禁 TCP，`SUI_SCHEMA_FIXTURE_DIR` 指向只读原件、测试先校验 SHA256 再复制临时副本）：
  - 规划夹具 `01f-16.suibak`（`f4f5fca0…`）、`01f-16-no-stats.suibak`（`c2fbb317…`）、`02d-19.suibak`（`105aafe5…`）：SQLite 同库恢复均成功；客户 42 入站顺序 `[12,10,11]`（11 停用）、用量累计 117/223 基线 100/200 online_at 1700000001 cycle 0、手工 `auth_user→out-fixture` 保留且 binding=0、目标过期幂等行清空；no-stats 保留目标 stats；02d-19 保留原关系/用量并清幂等；重启 `InitDB` 数据稳定；01f-16-no-stats -> PG 跨库迁移验证通过且 stats/idempotencies 为空。原件 SHA256 前后一致，未提交夹具文件/二进制。
  - CLI 实测（本树临时构建，隔离 `SUI_DB_*`）：`restore -input 01f-16.suibak -yes` rc=0；`dbmigrate preflight --source-type backup --source 01f-16-no-stats.suibak --target-type sqlite` rc=0、`valid=true excluded=["stats"] tables=20`（规划 `*.before.log` 旧行为为 rc=1 missing tables）；把旧包 manifest 伪标 `schemaLayout=s-ui-20` 且缺表后 `restore` rc=1 `backup manifest is missing tables: client_egress_bindings, client_idempotencies, client_inbounds, client_usage`，未降级为旧布局。
  - 可复跑内部夹具：16/17/18/19 四布局同库恢复与可证绑定正例（import_batches+简单 auth_user→out-fixture 路由 → 唯一 binding 42->28、自动规则从 stored config 移除）、失败注入（`MigrationCommitHook` 拒绝后目标行/幂等/序列不回退，重试成功）、新布局缺表/未知标记/不连续旧集合拒绝、旧目标 SQLite/PG 结构拒绝、旧 `.db` 升级后存在四张新表且迁移正确、旧包对 SQLite/PG 跨库迁移（含排除 stats 保留目标统计、清幂等）全部通过。
  - 命令：`SUI_SCHEMA_FIXTURE_DIR=… SUI_TEST_PG_DSN=… go test ./database -count=1`、`go test ./cmd/... -count=1`、`go test -race ./database -run 'TestRestoreBlocksConcurrentWritesFromSafetyBackup|TestSchemaCompatLegacyLayoutRestoreAndNormalization|TestClientIdempotencySchemaUniqueRollbackAndBackup' -count=1`、`go vet ./database ./cmd/...`、`git diff --check` 均通过。
- 限制/未测：无布局标识旧包仅按确证表集合识别，无法从 manifest 区分相同表集合的不同来源/生成程序（属历史格式固有限制）；旧布局排除部分历史表（重建输入或派生新表）被明确拒绝而要求源升级后重出当前备份，`stats`/`changes` 合法排除继续保留目标行；真实 10 万行旧包规范化内存/磁盘未单独压测；未改应用版本、UI/API 业务代码、cmd 或集成测试。

## 03 复审返修：历史包歧义、排除一致性与恢复 TOCTOU（独立提交）
- 歧义拒绝：无标识 20 表若把必需新表放进 `excluded` 凑表集，明确拒绝而非默认猜来源；`02d-19.suibak` 仅补 `excluded=["client_idempotencies"]` 的复现包在 CLI 预览/恢复均失败且目标 `actor_id=1,idem_key=check-stale` 保持，不再 rc=0 残留旧幂等结果；原 `backups/s-ui-custom-schema-review-8987fb4/cli-check.log` 红灯证据保留不改。
- 当前标识排除一致性：`client_idempotencies` 必须与关联状态表（`clients`、`users`、`settings`、`tokens`、`import_batches`、`subscription_groups`、`subscription_members`、`subscription_relay_bindings`、`client_inbounds`、`client_egress_bindings`、`client_usage`）在同侧——全部从备份恢复，或全部排除保留目标；混合两侧视为把客户/管理员状态与另一库幂等结果混用，明确拒绝。`stats`/`changes` 排除不受影响，仍保留目标行；写端 `BuildBackup`/`BuildBackupFromDB` 在写出前执行同一校验，不能生成恢复端会拒绝的包。
- 流式 manifest backend：删除整包 `os.ReadFile`/`bytes.Buffer` 重写 manifest 的 `setBackupManifestField`；规范化旧包时用 `buildBackupFromDBTypes(stagingDB, sqlite, originalDBType, ...)` 让快照事务方言与 manifest `dbType` 分离并在原流式生成时一次写对，且使用 `InspectBackupFile` 返回的精确 manifest；移除 `stagingDB` 二次关闭和 `migration_transfer.go` / `RestoreBackup` 无用 `restorePath`/`restoreManifest` 初始化。
- 恢复重开校验：`restoreBackupInTransactionOnDB` 在打开前再由测试 seam `RestoreBeforeOpenHook` 注入文件替换；重开后的 manifest 必须与确认的 manifest 完全一致，实际导入的 payload 流用计数 reader + SHA256 Tee 单遍累计，gzip 关闭后 drain 残余并核对 `PayloadBytes` 与 `PayloadSHA256`（复用 inspect 的摘要/长度语义），全部通过才切换目标；失败保留原安全备份并事务回滚数据/序列，不额外全库扫描。`TestSchemaCompatRestoreTOCTOUAfterValidation` 在双库覆盖现布局与旧包归一化的“合法同布局同行数包 B 替换”和“同 manifest 改写 payload”两种场景，目标 marker、旧幂等行和自增序列均不变。
- 交接限制（未改 dbadmin/API/CLI）：API `RestorePreview` 到 `RestoreConfirm` 仍由外层把已确认 manifest/临时文件路径交给 `RestoreBackup`；本次只封住 `RestoreBackup`/迁移源规范化从校验到重开进去的实际窗口。若预览确认后、调用 `RestoreBackup` 前临时备份文件本身被替换为另一份合法包，外层仍需比对预览 manifest/摘要或持有已打开 fd；CLI `restore` 的“预览→用户确认→RestoreBackup 再 inspect”同理，单独记录交接。
- 测试/证据：新增 `TestSchemaCompatExclusionPolicyAndWriteSide`（双库：旧 19 表伪排除拒绝并保留目标/迁移预检一致、无标识 20 表要求实际包含必需表、当前标识混用拒绝、写端同校验、合法 `stats`/`changes` 与耦合全排除正例、旧包排除 `changes` 保留目标行）、`TestSchemaCompatPlannedFixtures/02d-19-fabricated-excluded-idempotency-rejected`（真实 02d 夹具改 manifest 后拒绝且目标旧行保持、迁移预检拒绝）；原旧包排除 `clients` 保持拒绝。`suibak_test.go` 仅把测试夹具改为带当前布局标识且包含零行剩余表的合法结构（不改原断言/业务测试目的）。

## 04 06B traffic_checkpoints 生产注册与 s-ui-21 备份兼容

### 合并核对

- 起点 `d86e16242671717e8a1d4fe27c8d647d92969e85` 干净、分支 `beacon8/sui100k-data`。授权合并 1：`git merge --no-ff --no-edit 516d8231f7b6e7ee0e8d43028ba5837d3ce7b49e`，唯一共同祖先为原 HEAD，生成 `c50bc74fb327cf4d1317d3f5c798c75188f5a53b`，双亲 `d86e162 + 516d823`，树 `7df27a2dd2f19c8864114382e89f353ab7fe513b` 与 516d823 完全一致；已核 V5.1 链 `8cbc94d + 58d65f5 → 9795aa3`（树 `cd504e05…` 等于 58d65f5）`→ 516d823`。
- 授权合并 2：`git merge --no-ff --no-edit 43cdc6d2b1add83d46edb1b42935d180a9ca75ae`，合前唯一共同祖先 `8cbc94db02a09fec542667677f42e8f3c1c87ed8`，目标相对 V5 仅新增 `database/model/traffic_checkpoint.go` 与 `database/traffic_checkpoint_test.go`，与 V5.1 相对 V5 的文件交集为 0；生成 `3f45c15239dc9c0c29af4cc096143d4de3f83830`，双亲 `c50bc74 + 43cdc6d`，相对 merge 1 仅新增这两文件，blob 与目标一致（`9f9d73c4…`、`173b9545…`）。未合 accounting 后续 `a619205`/`2724b25` 或改模型，未追分支。

### 实现（`1c4e345`，`database/{schema.go,schema_compat.go,suibak.go,migration_transfer.go}` 与专属测试）

- 生产注册：`schema()` 末尾仅追加现有模型 `traffic_checkpoints`（`copyRows[model.TrafficCheckpoint]`），总数 21 表；`InitDB`/`OpenDB` 既有 AutoMigrate 自动创建/补齐该表，无逐行扫描、无重复补表、未改模型字段/约束/业务结算生产逻辑。空目标首次启动建表；当前库与仅缺该表的旧 20 表库重复启动两次均保留行、索引、约束与序列；旧库只补表，不改变已有 02 关系/标记。
- 布局与严格校验：`currentBackupLayout = "s-ui-21"`；显式 `s-ui-21` 必须恰好覆盖 21 表（含 `traffic_checkpoints`），漏任一表报 `missing tables` 且不降级；显式 `s-ui-20` 仅作为精确 20 表历史布局接受并在恢复/迁移时规范化为 `s-ui-21`；无标识只接受确证完整 16/17/18/19/20 表，无标识 21 表明确拒绝（`schemaLayout "s-ui-21"` required）；未知/伪造标识、重复/重叠/未知/负行、未知列、错误类型、损坏 payload 继续拒绝；旧 19 表补 `excluded=["client_idempotencies"]`、旧 20 表用 `excluded=["traffic_checkpoints"]` 伪造新表等歧义拒绝保留。
- 联动排除：现行 21 表中 `client_idempotencies`、`traffic_checkpoints` 必须与客户/管理员及关系/用量关键状态（`clients/users/settings/tokens/import_batches/subscription_groups/subscription_members/subscription_relay_bindings/client_inbounds/client_egress_bindings/client_usage`）同含同排；混合两侧明确 `refusing to mix`。`stats`/`changes` 排除独立保留目标行。写端 `BuildBackup`/`BuildBackupFromDB` 使用同一校验，不能生成自拒绝包；全耦合组一起排除合法且恢复保留目标客户状态与目标 checkpoint。旧 `s-ui-20` 保持旧 12 表联动规则（不引入 checkpoint 约束）；旧包排除 clients 等重建输入仍拒绝。
- 旧布局规范化：`s-ui-20` 与无标识 16–19 均进入隔离 SQLite 当前 schema 暂存；`s-ui-20` 已含全部 02 表，升级到 21 仅补空 checkpoint 表，**完全跳过 02 业务回填**（即使旧包无 02 marker），保留原幂等/usage/关联/手工路由；16–19 继续按缺失表清 marker 并执行既有回填。旧 `s-ui-20` 正常包含 `client_idempotencies` 时规范化结果含空 checkpoint，恢复/迁移覆盖业务会清掉目标旧水位；若 `s-ui-20` 合法整组排除 12 表关键状态（含幂等），规范化自动把 `traffic_checkpoints` 加入排除，恢复时一并保留目标 checkpoint。16–19 旧包升级也清目标旧 checkpoint（来自空表，不把旧目标进度当源）。
- 迁移/预检/安全副本同一规则：`prepareSource` 对备份源先按原始布局解析，20/21 布局暂存后不再补跑 02 回填（16–19 保留原路径）；`PreflightMigration`/`RunMigration` 源/目标表集合与排除规则随 `schema()` 升级，已有目标旧水位被源结果覆盖清空，安全副本为当前 `s-ui-21` 并包含 checkpoint 旧行且可复查/恢复；既有只允许迁移源排除 `stats` 的受控迁移策略未放宽（`s-ui-20` 整组排除的包可由同库恢复保留，但受控迁移预检仍按原规则拒绝非 stats 排除）。恢复确认包装、nil/[] 清单表示、锁内复核、实际流长度/SHA256 校验、失败回滚与 `RestoreBackupConfirmed` 外层绑定均保留。
- 测试与红灯分类：生产注册/兼容提交前原旧测试红灯已记录，全部为预期布局耦合：`TestBackupCarriesEveryTable` 因新表 `traffic_checkpoints` 无种子行（仅补种子一行）；`restore_confirmed_test`/`schema_compat_test`/`api` V5 HTTP/`cmd` CLI/`service` V5 中写死旧 `s-ui-20`/20 表（含排除 stats 19 表）的当前写/归一化结果/安全副本断言。原真实历史 16–20 预览、歧义、同布局正反例与确认窗口断言未改；特批纯测试布局提交 `85e33da` 仅改七个授权测试文件中当前布局行、crafted 当前夹具清单（补 `traffic_checkpoints` 与 `s-ui-21`）并显式断言 checkpoint 表存在。测试增强提交 `c8f9f4d` 补重复启动/原始 SQLite copyRows。
- 测试覆盖（SQLite + 私有 Unix socket PG17 禁 TCP；`SUI_SCHEMA_FIXTURE_DIR` 指向先核验 VERIFY 后复制的五份私有夹具）：
  - `TestTrafficCheckpointSchemaRegistrationAndStartup`：空目标建表、主键/唯一索引/check 约束、active/retired/零水位、大于 2^53 UnixNano 精确值、重复启动两次不丢行、旧 20 表库只补表且不重跑 02（关系/标记保持）。
  - `TestTrafficCheckpointCurrentBackupRestoreExclusionsAndRollback`：当前 21 表 manifest、精确 batchID/UpdatedAt、恢复/安全副本恢复、stats/changes 独立排除与 sentinel、checkpoint 混合排除读写拒绝、全耦合排除正例、注入提交失败水位/序列不变、无标识 21/伪造 checkpoint/漏表/重复/未知列/错类型拒绝。
  - `TestTrafficCheckpointLegacy20AndOldLayouts`：`s-ui-20` 缺失 02 marker 时不重跑并保留原 2 条关系/自定义 usage/幂等；无标识旧 20 接受且清目标 checkpoint；整组排除旧 20 保留目标 checkpoint；旧 16 升级清 checkpoint 并回填；规范化失败回滚水位/序列；旧 20 备份迁移目标不重跑 02。
  - `TestTrafficCheckpointLargeNonContiguousBackupRestore`：505 行非连续 ID、>500 分块恢复、序列推进、原始 SQLite `GetDb` copyRows 精确复制。
  - `TestTrafficCheckpointBackupMigrationBothDirectionsAndSafety`：SQLite↔PG 空目标双向、当前备份→空 SQLite/PG、已有目标旧水位覆盖 + stats sentinel、安全副本含旧 checkpoint；`PreflightMigration`/`RunMigration` 定向。
  - `TestTrafficCheckpointV5Fixtures`：真实 `s-ui-20-full.suibak` / `s-ui-20-no-stats.suibak` 同库恢复：客户 42、顺序 `[12,10,11]`、usage `117/223` 基线 `100/200`、手工路由、旧幂等 `v5-fixture-idem-001`、stats 两行/目标 sentinel 保留、目标旧 checkpoint 清空、序列归一到恢复内容；no-stats 迁移到已有 PG 目标保留 stats sentinel 且清旧 checkpoint。
  - CLI 实测（本树构建、隔离 `SUI_DB_*`）：真实 `backup` 产出 `s-ui-21`/21 表；`restore` 当前 21 包到含旧水位目标后精确恢复 3 行（含 `1800000000123456789`），序列 probe 得 20，安全副本含目标旧水位；V5 两包 CLI 恢复 SQL 断言全通过，no-stats 保留目标 sentinel 且 stats 总数 1，full 恢复 fixture+marker 两行且清 stale stats；`dbmigrate preflight/run` 迁移后 checkpoint 精确、安全副本含旧水位；旧 `s-ui-20` 整组排除 12 表 CLI 恢复保留目标 checkpoint。
  - 回归：`go test ./database -count=1`（双库整包）、`go test ./cmd/... -count=1`、`go test ./api -count=1`（SQLite）、service 双库受影响定向（V5.3 idempotency 备份/迁移与数据库管理备份/三条迁移路径）、定向 `-race`、`go vet ./...` 相关包、`git diff --check`、Linux amd64/386 根二进制及 database/cmd 测试二进制编译均通过。
- 交接/限制：备份只含 DB 内 `traffic_checkpoints` 高水位/摘要/状态，不包含 06B 本地 spool、安装绑定或待重放批次授权；旧 spool 跨恢复/迁移的归属、实例、batchID/digest 与是否可重放必须由 06B/05 消费端校验，不能因恢复旧快照就盲目重放旧 spool（旧水位回退后的重复/迟到批次也需 06B 语义判定），本单未改结算生产逻辑、cron、spool、API/CLI/service 生产或应用版本。受控迁移源 PostgreSQL 仍按现有规则要求当前 schema（旧 V5 PG 20 表库应先经正常启动/升级补表再迁移）；未做 10 万行 checkpoint 压测；外层 API/CLI 预览→确认→`RestoreBackup` 交界的既有窗口与交接说明同 03 节，未改 dbadmin/API/CLI 生产代码。

## 05 权威布局恢复边界：缺失 02 marker 不重放旧 JSON/旧列

- 起点 `15599f6c0a2277bb3e2bd1d723962f8b0e903c7e` 干净续作，无新合并。红灯测试提交 `3fb8a00`（仅更新本轮新写的 `TestTrafficCheckpointLegacy20AndOldLayouts` 的缺标记数量断言并新增专属 `database/authoritative_layout_markers_test.go`）先复现：`s-ui-20` 包恢复时仅去掉 `migration_02a_client_inbounds` 并保留 2 条权威 `client_inbounds`（旧 `clients.inbounds` 仍为 `[12,10,11]`），恢复成功 SQL 为 `[12,10]`，但首次 `backup -output`/`InitDB` 触发 `runDataMigration` 后重新回填出 `[12,10,11]`，第二次仍错误；迁移目标与 current21 缺标记包同样在重开后出现回填。
- 根因：`database/db.go` 的 `InitDB`（SQLite/PG）始终调用 `runDataMigration`，后者只按 `settings` 中 02A/02B/02C marker 是否为非空决定是否回填；旧 20/21 已验包虽包含权威关系/绑定/用量表，若历史 marker 行缺失或为空，恢复只替换 payload 表中现有设置行，没有留下“此已验布局已含权威表”状态，随后重启会从旧 `clients.inbounds` JSON、旧用量列或手工路由重新授权/添加/覆盖权威数据。
- 修复（`database/data_migration.go` 新增 `ensureAuthoritativeLayoutMarkers`，`database/suibak.go:restoreBackupInTransactionOnDB` 调用）：仅在恢复事务内、manifest 布局经 `validateManifestTablesWithLayout` 验证为 20 或 21、且原始 payload 行数校验完成后，对 02A/02B/02C 中 `hasDataMarker` 为 false 的缺失/空 marker 写入最小明确状态 `authoritative_layout=s-ui-20` 或 `authoritative_layout=s-ui-21`（不写 `clients=`/`relations=`/`usage=` 等业务计数）；已有任意非空 marker 原值（包括真实 16–19 回填计数与 `migration_02b_conflicts`）原样保留。布局 16–19 不调用该逻辑，继续清除旧布局缺失表 marker 并执行既有回填。若 manifest 将 `settings` 整体排除（旧/现行合法整组排除），完全跳过 marker 写入，不覆盖目标设置。helper 在同一恢复事务提交前运行：清单与原始行数校验先完成，安全备份在切换前已生成，晚失败/提交失败随事务回滚（不残留 marker），marker 插入后 settings 自增序列继续可用。
- 规范化/迁移联动：旧 `s-ui-20` 在隔离 staging 恢复事务即补最小 marker，规范化导出携带该状态，目标 current21 恢复后重复 `InitDB` 不再回填；旧 16–19 规范化仍写入真实回填计数 marker。备份源迁移的 workDB staging 恢复同样补 marker，再导出到迁移目标，源/目标 settings 摘要与验证一致；SQLite/PG 双库目标迁移、独立重开两次均保持权威关系顺序 `[12,10]`/`[10,12]`、权威空关系、usage 周期/基线、绑定、幂等、checkpoint 水位、手工规则与历史 stats 排除 sentinel。受控迁移原有源仅支持排除 stats 规则及切换保护未变。
- 边界：只对“已验布局 20/21 包”的恢复/迁移事务生效，不按目标表是否存在猜测完成状态；原始旧库（含仅部分建表或上次回填失败的 raw DB）继续按原 `runDataMigration` 规则回填，不以建表存在性禁用旧回填。若恢复时 `settings` 被整组排除，目标设置必须原样保留，本机制不会向其补 marker；此时若目标设置本身缺少 marker，重开仍按旧库规则处理（无法在不修改被排除目标设置的前提下与旧半升级原始库区分），这是保留目标设置优先的明确边界。
- 验证与证据（SQLite + 私有 Unix socket PG17 禁 TCP、`umask 077`，夹具先验 SHA 再私有复制）：
  - 新测试 `TestAuthoritativeMarkersLegacy20RestoreAndReopen`（有/无标识 old20、缺 1 项/全缺、`[12,10]`/`[10,12]`/空关系、已有 marker/冲突保留、stats excluded sentinel、整组排除目标 settings/checkpoint 原样保留，重复 `InitDB` 两次）。
  - `TestAuthoritativeMarkersCurrent21RestoreAndExcludedSettings`（current21 全缺/缺 1、stats excluded 继续补 marker、checkpoint 精确恢复、整组排除目标设置与 checkpoint 保留、reopen 两次）。
  - `TestAuthoritativeMarkersMigrationReopenBothTargets`（old20 有/无标识/空关系与 current21 excluded stats 备份源，SQLite 与 PG 目标各迁移后独立重开两次均保持）。
  - `TestAuthoritativeMarkersLateFailureAndLegacyBackfillRegression`（current21/old20 提交切点失败不留 marker 且目标设置/序列可用、重试成功；真实 legacy16 仍回填 `clients=1;relations=3;duplicates=0` 真实 marker 且重开稳定）；`TestAuthoritativeMarkersPartialUpgradeAndFailedBackfillRetry`（部分表已存在且旧 JSON 损坏时 InitDB 仍报错不写 marker，修复后重试回填真实 marker）。
  - 真实 CLI 复跑故障样本：从 `s-ui-20-full.suibak` 私有副本仅删 `migration_02a_client_inbounds` 行与客户42关系 `(42,11,2)`，`restore -yes` 后两次 `backup -output` 触发 InitDB/重启，关系保持 `42:12:0|42:10:1`、usage `42:117:223:100:200:1700000001:0`、手工配置与幂等保持；补齐 02A 为 `authoritative_layout=s-ui-20`，已有 02B/02C/冲突值原样保留；全缺 old20 与全缺 current21 CLI 变体亦保持 `[12,10]` 并分别写 `authoritative_layout=s-ui-20`/`s-ui-21`；原夹具 SHA 未变。
  - 回归：`go test ./database -count=1`（双库整包）、`go test ./cmd/... -count=1`、`go test ./api -count=1`（SQLite）、service 双库受影响定向、定向 `-race`、`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 根/测试二进制编译全部通过；原始红绿日志与 CLI 证据归档见 worker_done。

## 06 07A SQLite 统计启动去重成本收敛

- 起点 `5bf5912c38859410f0da162c86b5ee95cb79ae29` 干净续作，无新合并。提交链：`be0ad1e` 将旧 `dedupStats` 原样移入 `database/stats_migration.go` 并加测试查询追踪 seam（行为未变）；`cbafd61` 先保存红灯测试（`database/stats_migration_test.go`：已升级/新库启动仍执行历史 GROUP BY、同名假索引被误放行并改写数据、旧库 NULL/额外列/错类型被静默合并）；`ce8241b` 修复启动迁移判定与安全边界；`67891fb` 增加 `SUI_STATS_SCALE_TEST=1` 门控的 10 万行双库启动指标测试。
- 问题与修复：SQLite `InitDB` 原先每次启动都先 `SELECT COUNT(*) ... FROM stats GROUP BY resource, tag, date_time, direction HAVING COUNT(*)>1`，即使模型已有唯一索引 `idx_stats_bucket`；备份等命令也会触发 InitDB。现在 `dedupStats` 仅用于 SQLite 统计升级：先只读 sqlite_master/PRAGMA 元数据检查统计表与索引真实语义，若存在完整生效的唯一约束（非部分、UNIQUE、普通列、精确四键 `resource/tag/date_time/direction` 集合、排序/列序不影响集合唯一性、全部 BINARY collation；规范名 `idx_stats_bucket` 或其他等价唯一索引均可）则直接返回，正常启动不再读取/扫描/重写任何历史 stats 行，也不做业务行类型自检。`idx_stats_bucket` 同名对象若是非 UNIQUE、部分索引、少/多/错列、表达式索引、非 BINARY collation 或同名对象在别的表/非索引对象，均在触碰 stats 前明确报错且不删除/修改用户结构；修复该结构后重试可迁移。PG `initPostgres` 保持原路径，不调用该 SQLite 去重/迁移逻辑，无新增统计扫描。
- 旧无索引路径仍保留必要迁移：校验 stats 表定义（必须精确 `id/resource/tag/date_time/direction/traffic` 六列且 `id` 为 INTEGER 主键；缺列/多列/非整型主键安全报错不丢列/数据），在任何改写前校验旧行（NULL、非 text/integer、非法 direction 不在 0/1 均安全报错、不静默改值或丢统计）；无重复时仅执行一次重复计数后由既有 AutoMigrate 创建唯一索引，不改写行；有重复时在单事务内 `MIN(id)` 保原最小 ID、`SUM(traffic)` 逐桶合并、删除原行并插回、清理 `temp.stats_dedup`，SQLite int64 SUM 溢出或用户 trigger 失败均整体回滚（不建索引、不改行/序列），修复后可重试。合并后由既有 AutoMigrate 创建唯一索引；后续插入受唯一约束保护，`sqlite_sequence` 不回退，usage/幂等/checkpoint/设置等其它表不变；未新增表/业务列/索引定义或全局配置，21 表与备份布局不变。
- 测试覆盖（双库临时实表，SQLite 与私有 Unix socket PG17 禁 TCP，`umask 077`）：`TestStatsStartupSkipsFullDedupAfterMigrationAndOnValidIndex`（旧无索引重复组按四键严格分桶、最小 id、总量、唯一约束、序列、受保护表不变；首次捕获迁移 SQL，后续真实重开两次仅元数据 SQL 无历史 GROUP BY/整表读取/重写）；`TestStatsMigrationOldNoIndexNoDuplicatesAndNewDB`（无重复旧库不重写、新库启动/重开零 stats 行扫描）；`TestStatsMigrationRejectsFakeOrMismatchedIndexWithoutMutation`（同名非唯一/部分/错列/非 BINARY collation/异表同名索引均不改数据不删结构、修复后重试；等价异名唯一索引跳过扫描）；`TestStatsMigrationRejectsNullCorruptOverflowAndRollsBack`（NULL、int64 溢出、额外列、错类型安全报错且不改行，失败后修复重试；trigger 注入失败回滚行/序列/索引后重试成功）。全量 `./database` 双库整包、`./cmd/...`、SQLite `./api`、service 双库受影响定向、定向 `-race`、build/vet/diff、Linux amd64/386 编译均通过。
- 10 万行启动指标（门控 `SUI_STATS_SCALE_TEST=1`，少量样本仅作定向观测，**不是 P99**，共享机器可能受并行 accounting 规模测试争用）：SQLite 有效索引 100,000 行 `db_bytes=7,741,440`（1890 pages×4096，freelist 0），冷/热1/热2 启动 `3/3/3 ms`，捕获 SQL 仅元数据且无历史行读取；历史去重查询计划为 `SCAN stats USING COVERING INDEX idx_stats_bucket`。SQLite 旧无索引 100,000 行/200 重复组：迁移前 `4,489,216 bytes`，计划 `SCAN stats + USE TEMP B-TREE FOR GROUP BY`，首次迁移合并为 99,800 行耗时 `184 ms`，之后两次重开无历史 SQL；迁移后计划使用 covering index。PG 有效索引 100,000 行 `pg_database_size=26,089,139 bytes`，冷/热1/热2 启动 `78/82/82 ms`，SQLite stats 迁移 SQL 调用为 0。
- 边界/遗留：旧无索引 stats 的 NULL/错类型/非法 direction/额外列/缺列/非整型主键属于损坏或不受支持结构，当前选择安全报错、要求人工修复后重试，不自动强转或删除；正常带有效唯一约束的库不做全表自检（因此既有唯一索引下的历史 NULL 数据不会在启动时扫描，保持原样）。本轮仅收敛启动去重成本，不扩展 07B 聚合/保留/清理策略，不改 06B、service/cron、API/UI 或其他原测试；未做持续压测或真实容量验收。

## 07 07A 复审修复：旧 stats 安全校验、SQLite 标识符语义与原子索引建立

- 起点 `767e3ba2e5bee66f49a16e119585a923e3da5bd4` 干净续作，无新合并。`52affdb` 先单独提交红灯测试（`database/stats_migration_test.go`：NOCASE/RTRIM on `tag`/`resource` 被按列排序规则合并、`IDX_STATS_BUCKET ON stats(tag)` 先改写后报同名索引已存在、大小写表名/异表同名冲突、`INT`/复合主键/生成列/WITHOUT ROWID 被误接收、去重提交后建索引失败未回滚）；`e179399` 修复 `database/stats_migration.go` 与 `database/db.go` 窄路径（将 `dedupStats` 提前到默认 outbound 初始化前，异常时不再新增任何表/结构）。
- 列 collation：旧无索引路径在同一写事务内先建临时非唯一 probe index（`__sui_stats_collation_probe`），读取真实 `PRAGMA index_xinfo` 元数据检查 `resource/tag/date_time/direction` 实际生效 collation；任何非 `BINARY`（NOCASE/RTRIM 等）在改写前报错回滚，临时 probe 随事务消失，原始行/序列/schema 原样保留。普通 BINARY 对照按四键合并 `Alice` 20+30=50 且保留独立 `alice` 40；新 canonical 索引四键 collation 均为 BINARY，后续 `ON CONFLICT(resource,tag,date_time,direction)` upsert 只更新对应大小写桶，不再误合。
- 标识符冲突：按 SQLite ASCII 标识符折叠语义（`sqliteFoldIdentifier`）扫描 sqlite_master 所有对象及 `PRAGMA index_list`/`index_xinfo`：表名大小写变体（如 `Stats`）在迁移前拒绝；规范名 `idx_stats_bucket` 必须是 stats 上精确小写的非部分唯一 BINARY 四列索引，同名对象按大小写不敏感判定，异表、非索引对象、大写假索引即使同时存在等价异名唯一索引也在写入前明确 `stats migration` 错误，不删除/改动用户结构；规范名无冲突时等价异名唯一索引仍可按元数据放行，正常有效约束路径保持零 stats 行扫描。
- 主键/隐藏列证明：改用 `PRAGMA table_xinfo` 检查全部列（生成列/虚拟/隐藏列 hidden!=0 明确拒绝），要求精确六个可见列、仅一个主键列 `id` 且声明类型精确为 `INTEGER`（不再 `contains(INT)`/`pk>0`），并通过 `SELECT rowid FROM stats LIMIT 0` 与无 `origin='pk'` 辅助索引证明单列 `INTEGER PRIMARY KEY` rowid alias；`INT PRIMARY KEY`、复合主键、`INTEGER PRIMARY KEY DESC`、`WITHOUT ROWID`、生成列均在改写前拒绝。
- 原子迁移：进入 `BEGIN IMMEDIATE` 事务后在写锁内重新检查索引/对象冲突，依次完成表结构、collation probe、行级 NULL/类型/direction 校验、重复计数、按 explicit `COLLATE BINARY` 分桶的 `MIN(id)+SUM(traffic)` 合并、创建规范 `idx_stats_bucket`、立即用 `inspectStatsBucketIndex` 核验真实索引语义后再提交。任何步骤失败（含去重插入 trigger 产生重复导致建索引失败）整体回滚行/序列/temp/probe/索引/schema；修复结构后重试成功；正常已有有效约束的库不改写/不全量扫描，PG 路径无变化，AutoMigrate 兼容且不新增额外永久索引。
- 验证（SQLite + 私有 Unix socket PG17 禁 TCP，`umask 077`，先验 SHA 复制五份夹具）：红灯日志 `red-stats2.log`，绿灯 `green-stats2.log`；新测试覆盖 NOCASE/RTRIM（tag/resource）、BINARY 对照与未来 upsert、大写假索引/异表冲突/等价异名索引+冲突、表名大小写、INT/复合主键/生成列/WITHOUT ROWID、去重后建索引 trigger 失败回滚重试；真实 CLI 复跑两处故障（NOCASE backup rc=1 保留三行且 schema 一致；大写假索引 backup rc=1 保留三行且 schema 一致；普通 BINARY 两次 backup/InitDB 保持 `1/Alice/50`、`3/alice/40`，upsert 后 `alice=47`、索引四列 collation 全 BINARY）。`go test ./database -count=1` 双库整包、`./cmd/...`、SQLite `./api`、service 双库受影响定向、`go test -race ./database -run '^TestStats'`、`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 根/测试二进制编译全部通过；按任务要求未重跑 10 万矩阵，上节 07A 10 万指标不视为本修复后新样本。
- 边界：非 BINARY 列 collation、大小写表名/规范索引名冲突、生成/隐藏列、非单列 INTEGER rowid 主键等危险旧结构选择首次启动即安全报错，要求人工修复结构/重建表后重试，不自动改列定义、不改写数据、不删除用户对象；带有效规范唯一约束的正常库保持只读元数据检查；未扩展 07B 聚合/保留/清理，不改 06B、service/cron/API/UI 或其它原测试。

## 08 07A 复审修复：重写守恒校验与等价异名索引下的规范索引事务建立

- 起点 `c04efb6b39417054efd14817ddbccf89fc45f4df` 干净续作，无新合并。`0d83911` 先单独提交红灯测试（新增 `database/stats_migration_followup_test.go`，未改既有断言）：`BEFORE INSERT ... RAISE(IGNORE)` 静默漏回填行、`AFTER INSERT` 修改值保持行数、`AFTER INSERT` 增加无关行均会被当前迁移接受；NOCASE 列 + 显式 BINARY 的 `aux_good` 异名唯一索引首次 backup 成功并把规范索引交给 AutoMigrate 误建为非 BINARY；规范有效索引与同四键非 BINARY 唯一索引并存时实际 upsert 会误合并大小写桶。`8477b52` 仅在 `database/stats_migration.go` 修复。
- 守恒校验：去重改写 `temp.stats_dedup → stats` 后、丢弃 temp 前，在同一事务内用双向 `EXCEPT` 逐行比较 temp 与 stats 的全部列值、`typeof` 类型和显式 `COLLATE BINARY` 文本键（id、resource、tag、date_time、direction、traffic）；任意漏行、值被触发器修改、类型变化或新增无关行均明确报错并回滚行/序列/temp/probe/索引/schema，原用户触发器保留；移除异常触发器后重试成功。事务顺序为 temp 准备 → 建规范唯一索引 → 核验规范索引语义 → 守恒校验 → 丢弃 temp → 提交，因此原 `RAISE(ABORT)` 传播和重复触发器导致建唯一索引失败的回滚路径继续保留，且守恒校验只在确有重复改写时执行，正常启动不新增扫描。
- 规范约束与等价异名索引：`inspectStatsBucketIndex` 区分 `canonical valid`（正常启动仅元数据、零 stats 行扫描）与 `equivalent only`（异名非部分唯一 BINARY 四键索引可证明无重复，不重复 GROUP BY，但仍进入写事务执行表结构/列 collation 校验并在事务内创建 `idx_stats_bucket` 后立即用实际 `index_xinfo` 验证，不能交给 AutoMigrate 事后处理）。表列 `COLLATE NOCASE` 但存在显式 BINARY `aux_good` 时，probe index 读取真实列 collation 在首次启动即拒绝，原始行/序列/表结构/`aux_good` 保留且不残留 `idx_stats_bucket`；普通 BINARY 等价索引正例成功在事务内安装规范 BINARY 索引并保留 `aux_good`，随后 upsert 保持大小写分桶独立、两次重开无历史 SQL。
- 歧义拒绝：已复现规范 `idx_stats_bucket`（BINARY）与另一同四键非 BINARY 唯一索引（如 `aux_nocase`）并存时，SQLite `ON CONFLICT(resource,tag,date_time,direction)` upsert 会把 `user/alice` 误合并到 `Alice`（20→27）。现在同一索引元数据检查会拒绝 stats 上任何“同四键且含非 BINARY collation 的唯一索引”歧义（包括 canonical 已有效时），在写入前报错且不改行/索引/schema，不扩展到任意无关 schema 审计。
- 验证（SQLite + 私有 Unix socket PG17 禁 TCP、`umask 077`，先核 SHA 复制五份夹具）：红灯 `red-followup.log`、绿灯 `green-stats2.log`、真实 CLI 复跑 `cli-followup.log`（silent trigger `backup` rc=1 保留原三行/schema/序列，删触发器后重试 `1/Alice/50`+`3/alice/40`；NOCASE+`aux_good` 两次 backup 均 rc=1 且 `aux_good`/数据不动、无 canonical；BINARY 等价索引 backup rc=0、规范与 aux 索引均在且四列 BINARY、upsert 分桶正确；canonical+`aux_nocase` 先演示真实 upsert 误合并到 `Alice/27`，再由 backup rc=1 拒绝且两索引与数据原样）。`go test ./database -count=1` 双库整包、`./cmd/...`、SQLite `./api`、service 双库受影响定向、`go test -race ./database -run '^TestStats'`、`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 根/测试二进制编译全部通过；按任务要求未重跑 10 万矩阵，原 `independent-cli.log` 未改。
- 边界：重塑 stats 行时用户自定义触发器若能保持 temp 与 stats 预期完全一致则视为等价写回；任何实际差异均回滚。NOCASE/RTRIM 危险列、同四键非 BINARY 唯一索引歧义、规范索引名冲突等继续首次安全报错，不自动改列/删索引；只修改 `database/stats_migration*.go` 与本文档，未改既有测试断言、布局、业务或其它文件。
