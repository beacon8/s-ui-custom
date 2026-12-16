# V1 集成测试记录（02A 有序关系 × 订阅批量投影）

## 范围与所有权

- 工作树/分支：`sui100k-integration` / `beacon8/sui100k-integration`，只在本树与本分支操作，未触碰 `main`、其他工作树、现场库、凭据、2095、系统服务、版本、远端。
- 新增文件：`sub/integration_02a_projection_test.go`（跨模块业务链用例）、本文件、`docs/100k-progress.md`。
- 生产代码：未修改 `database/`、`service/client_data.go`、`sub/` 现有生产逻辑；适配由 subs 负责人在其分支完成。

## 起点与合入

1. `git status -sb` 干净，`HEAD=fedb52c376f671ff3b647cbc15a93b41f25d4f6b`，`git worktree list` 确认位于独立集成工作树。
2. 核验父提交：`4e839a8dc1765589c38154cbaaea1badfbd585aa` 与 `958d43194250f3c78f74bae8cff87cdad2c0ea8f` 的单父均为 `fedb52c`。
3. `git merge --no-ff --no-edit 4e839a8...` → `5569088a2eb379bb5875870c0e5a976b9611a41f`。
4. `git merge --no-ff --no-edit 958d431...` → `005a3c0e4625521972fa36faac4f7445745f7897`（V1 基线）。
5. 祖先核验：02A/subs 均为 HEAD 祖先；`git merge-base --is-ancestor da5d104 HEAD` 为假（无 02B）；提交文件无 sessions/dbadmin。
6. `web/html` 缺失：仅复制主仓已有静态产物到本树被忽略的 `web/html`，未修改原文件。

## 隔离双库环境

- SQLite：每个子测试 `t.TempDir()` 独立 `SUI_DB_FOLDER`。
- PostgreSQL 17（Homebrew 17.10）：本树 `tmp/v1pg/data`，私有 Unix socket `tmp/v1pg/sock`，`listen_addresses=''` 禁 TCP，端口 55439；`lsof` 确认无 TCP 监听。每个子测试创建并清理独立 `sui_iv1_*` 库。
- `SUI_TEST_PG_DSN=postgres://yuzai@localhost:55439/postgres?host=<本树>/tmp/v1pg/sock&sslmode=disable`（pgx 以 query `host` 走 Unix socket）。

## 用例覆盖（`sub/integration_02a_projection_test.go`）

- **真实保存**：`ClientService.Save` 的 `new/edit/addbulk`；不手工写 `client_inbounds`、不写旧 JSON 双写。
- **旧库升级两次**：SQLite `migration.MigrateDb()+database.InitDB` 两轮；PG `database.InitDB` 两轮回读；核对关系 `[12,10,11]`、迁移 marker、无重复、旧 JSON 残留不复活。
- **业务链**：个人/组/短码/旧 `SubID+token`/旧名称 `/sub/<name>`；plain（无 relay）、JSON、Clash；外链保留且顺序不变、残留旧本地链接不被沿用。
- **顺序语义**：`[12,10,11]` 全启用保序；真实修改入站禁用 11 → `[12,10]` + 外链；重开恢复 `[12,10,11]`。
- **热缓存**：预热组/个人后，真实修改入站地址与 TLS `server_name`，下一请求立即反映，不手工清缓存；吊销/轮换/停用首个请求即生效。
- **备份恢复**：`.suibak` Build/Inspect/Restore 后关系顺序与订阅投影恢复、序列继续递增、新用户在恢复后仍走真实保存；另跑 database 复合键 >500 恢复用例。
- **SQL**：8 与 40 成员冷组渲染计数，断言不随成员线性增长且有上限。

## 基线结果（预期红灯，不得作为最终验收）

命令与完整输出保存在本树被忽略目录 `tmp/v1-evidence/baseline.log`、`baseline-supporting.log`（摘要见 `docs/100k-progress.md`）：

- 3 个 `TestV1Integration*` 用例在 SQLite 与 PG 上均 FAIL：
  - 新保存用户 plain `lines=2 want 5`（缺 3 条按序本地链接）；
  - 旧库升级后 plain `lines=3 want 5`（服务了残留旧本地链接，未按关系重建）；
  - 8/40 成员组 plain `lines=0 want 24`（未投影关系生成本地链接）。
- 数据层支撑用例 PASS（SQLite+PG）：`TestOldSampleUpgradeTwicePreservesMembershipAndOrder`、`TestBackupRestoreCompositeMembershipAcross500`、`TestClientInboundOccurrencesAreOrderedAndProjected`。

## V1 适配合入与绿灯结果

- 上一轮基线提交：`57e616f3afb263ef0ddf63d28938c37213deb6bb`（跨模块用例与基线记录）、`24ec95cb17796a6bf55d2d6f79ec9b87f87ab322`、`ffd1dad61a084a43c048d3c7296328dba35ae087`（记录修订）。上一轮记录中“协调者在回答前停止且无在跑 worker”已过时且不准确：当时 subs 与 data 仍在开发；现按规划核验通过的唯一适配 SHA 继续。
- 适配核验：`857df74ba6199146e260674f5bf1d7302abe058d`，父 `26a7c4c74b1d45571df9a40d34571de5960eacb0`，父 tree `4cafa5334b96e9a4b9ecb4f92f8f387d1a91d4d8` 与 `005a3c0` 相同；差异仅订阅写区：`docs/100k-subs.md`、`service/subscription_batch.go`、`sub/disabled_inbound_test.go`、`sub/groupService.go`、`sub/jsonService.go`、`sub/relay_test.go`、`sub/subService.go`、`sub/subscription_02a_test.go`、`sub/subscription_batch.go`、`sub/subscription_batch_test.go`、`sub/view.go`、`sub/view_test.go`。
- 祖先核验：`4e839a8`、`958d431` 为 `857df74`/HEAD 祖先，`da5d104`（02B）非祖先；`git merge --no-ff --no-edit 857df74...` 无冲突，合并提交 `2c15dabf96a252d059a14abe15abb7421a31b3b7`。
- 双库复验（隔离 SQLite + 本树私有 Unix socket PG17 禁 TCP）：原 `57e616f` 的 `sub/integration_02a_projection_test.go` 未修改，`go test ./sub -run 'TestV1Integration' -count=1 -v` 全部 PASS（sqlite + postgres）；原三处失败修复前后：新保存 plain `2→5` 行；旧库两次升级 plain `3→5` 行（旧本地链接消失）；8/40 成员组 plain `0→24/120` 行、冷渲染 SQL `8/8`（两库一致）。
- 其余断言全部实际通过：顺序/禁用重开、个人+组/短码/旧 token/旧名称、plain/JSON/Clash、外链保留顺序、旧 JSON 残留与真实编辑 [10]、入站与 TLS 热缓存更新、轮换/吊销即时生效、`.suibak` 备份恢复与恢复后新保存/序列。
- 回归与构建：`go test ./sub -count=1`（订阅整包，双库）PASS；`go test -race ./sub -run 'TestV1Integration' -count=1` PASS；`database` 旧库升级/复合键 >500 恢复 PASS；`service` 02A 投影 PASS；`go build ./...` PASS；`go vet ./sub ./service ./database` PASS；`git diff --check` PASS。证据日志在 `tmp/v1-evidence/green_*.log`（忽略目录）。
- 未发现产品失败或夹具错误，未弱化断言、未改生产逻辑。V1 绿灯终点 bundle 保存于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v1-<最终短SHA>/`，包含以 `refs/heads/beacon8/sui100k-integration` 引用的完整分支 bundle 与 `git bundle verify`/SHA256 校验记录。
- 未测：真实协议流量、5 万/10 万规模、Linux 安装/升级链路、前端构建、真实公网出口、全仓 `go test ./...`（均超出本轮 V1 范围或需额外环境）；未合入 main、未推送/发布/打标签。

## V2/V3 联合候选首轮基线（8b89dd5）

- 合并：干净起点 `c0d4043` 上按精确链核验并 `git merge --no-ff --no-edit 77e5b11763854ed25597e1a11c6ccaaa302edfd2`，合并提交 `8b89dd5c5ad4ccb7e61ed6d5f7cd711435e688eb`；2A/订阅祖先保留，无 sessions/dbadmin/02D。候选仍为联合候选，已有已知规模缺陷退回 data，不标记最终通过。
- 新增：`service/integration_02b_egress_test.go`、`sub/integration_02c_usage_test.go`（独立于原单元测试；只使用回环自建 SOCKS/echo mock，不访问真实外部）。
- 两库环境同上（SQLite 临时库 + 本树私有 Unix socket PG17 禁 TCP `tmp/v1pg/sock:55439`）；原始日志：`tmp/v1-evidence/v2v3_service_baseline.log`、`v3_sub_baseline.log`、`v3_sub_full_baseline.log`、`v3_sub_v1_baseline.log` 与 `v2_page.log`。

### V2（02B 出口）结果

- 正向通过（两库）：真实 `ImportService.Import` 两个受管用户 + `ClientService.Save` 未受管用户；GetConfig 出站/首条有效规则/重复构建不重复；地址页 `binding` 与手工 `split`/`reject`/优先级候选；冲突保存回滚（final 指向绑定出口、他用户规则引用绑定出口、规则点名绑定用户）、导入冲突整批回滚、删除仍绑定出口拒绝；改名保绑定、删除后同名重建与同 tag 出站重建不继承；`ReplaceServers` 单用户改地址不影响他人。真实回环核心路由：受管 A/B 分别经 mock SOCKS 出口得到 `EXIT-A`/`EXIT-B`，未受管共享 final `direct` 经本地 echo 得到 `DIRECT-ECHO`，`reject` 无数据；替换 B 地址后第二次启动核心实测 A→`EXIT-A`、B→`EXIT-C`。50 受管页 SQL=1（10 人=1），混合页 SQL=8 且条件用户保持 `split` 候选。
- 独立复现红灯（两库，保留真实失败）：
  1. `new` 带既有客户 ID 被接受，原名称被覆盖为 `iv2-id-hijack`，原绑定与用量仍挂在原 ID（身份/出口/用量劫持）。
  2. `new` 带显式未用 ID `90001` 被接受并写入该主键。
  3. 无 `route.final` 时删除默认 `direct` 后，首个剩余出站为独占绑定 `out-IV2DEF-001`，未受管用户地址解析落到该独占出口（隐式默认共享）。
- 其余实测：`client.go` 与 `egress_binding_02b_test.go` 的已知 `-race` 由规划另交 data，本轮未重复排查、未改原断言。

### V3（02C 用量）结果

- 服务端两库通过：旧值 `30/40 + 70/80 → total 100/120 base 70/80`，旧列污染不覆盖，真实前端重置信号推进基线，`+7` 后当前 7/累计 107 历史 100；stats 提交失败错误传播、按稳定 ID 保留 pending，改名/同名重建失败重试后旧量不丢且不转给新 ID；`.suibak` 恢复（排除 stats 仍保留 `client_usage`）与绑定/序列恢复均通过。
- 订阅独立用例 `TestIntegrationV3SubscriptionUsageCoherence`：验证管理读取、组/个人服务投影一致，旧列污染不覆盖，视图 `/sub/view/c/<code>` 的 `online_at` 来自 `client_usage`，正文与 Header 维持原协议不含流量。**基线 8b89dd5 上该用例通过但基于旧行为（纯用量变化触发重渲染）**；按最新合同，待精确订阅适配合入后将两处断言修正为“只变用量时热请求 Hits 增加且 Renders 不增加，正文/Header 不变”，并保留渲染依赖变化/过期/撤权首请求生效的既有断言。
- 订阅整包基线：`go test ./sub -count=1` 仅旧断言 `TestSubscriptionBatchMatrixOnBothBackends` 双库 FAIL：组冷 SQL 10/100/1000 = `8/8/14`、个人 `7`，旧 `+5` 增长断言失败；原 V1 用例 `TestV1Integration*` 双库保持 PASS。旧测试未修改，等待授权合入精确订阅终点 53d9c7c 后复验。
- 未测：sessions 身份采集/持久重放、5 万/10 万规模、真实协议/公网出口、Linux 安装/升级、前端构建；未合 main/未推送/未发布/未打标签。

## 订阅 53d9c7c 合入复验（c9f2ba1）

- 基线提交：`eb93f8408d73dbd687270fb01ea9c0e5196ecb81`（8b89dd5 上的 V2/V3 独立用例与首轮基线，保留 V2 三红灯与 V3 旧行为日志）。精确 `git merge --no-ff --no-edit 53d9c7cf3febcd5f4db0a803dd0cdc36ea2022f9` 得 `c9f2ba16fa0c8b42df78c393595d38ffe6b75c07`；父链 `35b5fae → 8594aca → 91caf81 → 53d9c7c` 与范围已核验，未引入 `35ecba9`/sessions/dbadmin，文档与 V1 测试保留。
- 仅修订自己新增 `sub/integration_02c_usage_test.go` 的两处用量缓存契约：只变用量时 `Hits` 增加、`Renders` 不增加（两库实际 `0→2 / 2→2` 与 `2→4 / 4→4`），正文/Header 不变且不含流量；管理/组/个人投影与视图 `online_at` 实时更新；真实入站依赖变化触发首请求重渲染、撤权首请求失败仍保留。
- 双库（SQLite + 私有 Unix socket PG17 禁 TCP）结果：
  - `go test ./sub -count=1 -v`：**两库整包 PASS**，日志 `tmp/v1-evidence/v2v3_sub_full_after53d9c7c.log`；10/100/1000 组 SQL `8/8/14`、个人 `7`，有效期/续期/撤权/缓存/视图/V1/V3 全部通过。
  - 定向 `-race`（V1、V3 独立、订阅 02C 缓存/投影、有效期）：**PASS**，日志 `v2v3_sub_race_after53d9c7c.log`。
  - 服务端 V2/V3 独立套件：正向用例 PASS，三个 V2 缺陷复现仍 FAIL（两库实际值与上节一致），日志 `v2v3_service_after53d9c7c.log`；既有 02B/02C 服务与 database 定向用例双库 PASS。
- 结论：订阅侧 53d9c7c 复验通过；整体候选仍因 data 三项缺陷未通过，未放行；未测项同前（真实公网/协议外联、5 万/10 万规模、Linux 安装升级、前端构建、sessions 06A 采集/持久重放）。

## V2 三项返修候选 2a298d1 合入（联合候选终点，待决）

- 合入前 `HEAD=189ae2f3d002a90cb87d89b3cfcce897713e5187` 干净且为 `c9f2ba1` 后代（仅本树独立 V3 用例契约修正与文档增量）。精确 `git merge --no-ff --no-edit 2a298d1aa11cb2d8c21590817a15eaa1832be9d5`（合并提交 `c509cbb3d12eed79b612955939743bb4e6c4ea47`）。链 `77e5b11 → 35ecba9（02D 初版）→ 266d44d → a192adb → 2a5c28f → b981e2b → b0fec64 → 2a298d1` 逐父核验；仅授权范围，无 sessions/dbadmin/其他 data SHA。
- 三项 V2 红灯实际值对比（SQLite 与 PG 一致）：
  - `new` 带已有 id：旧实现接受并覆盖原客户名 `IV2ID-001`→`iv2-id-hijack`、保留原 binding outbound=2 与 usage total_up=50；现在拒绝携带非零 id，原客户/绑定/用量不变。
  - `new` 带未用 id=90001：旧实现落库 id=90001；现在拒绝且无行。
  - 无 final 删除 direct 隐式默认：旧实现使未受管 `iv2-loose` 落到独占绑定 `out-IV2DEF-001`（reason=final）；现在拒绝删除（隐式默认守卫），无泄漏。
- 复验（两库隔离）：V2/V3 独立 service 用例全部 PASS（含真实回环核心路由、ReplaceServers 后再次路由、50/10 绑定页 SQL=1、混合页 SQL=8 保留 split、排除 stats 恢复绑定/usage/序列）；订阅整包 `go test ./sub` 两库 PASS（V1 旧库回归、V3 契约修正后 hits 增加/renders 不变、02C/有效期/续期/撤权/缓存/视图均通过；SQL 8/8/14，个人 7）；service 三组 -race 定向 PASS 且无 maintenance SQL 干扰；相关既有 service 02B/02C 与 database 定向通过（除下项）。
- 新增失败证据：`database` 旧用例 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes` 在 SQLite/PG 均报 `only renamed alice should be bound, got []`（新预检在无 final 时把首个出站 out-alice 当隐式默认而抑制绑定）。属 data 待修补的缺省 final 首项顺序/预检语义；未改测试/生产代码，保留日志 `tmp/v1-evidence/v2_candidate_database_existing.log`。
- 02D 仅按新授权引入，隔离临时库复验既有迁移基础、双向 round-trip、排除 stats、损坏/中断回滚、01F 晚失败序列回滚全部 PASS（日志 `v2_candidate_02d_isolated.log`）；35ecba9 安全返修未完，不能宣称迁移验收通过；未接管理入口、未在非临时库迁移。
- 当前候选完整分支 bundle 位于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v2-candidate-<最终短SHA>/`（refs/heads/beacon8/sui100k-integration，`git bundle verify` + 克隆 + SHA256 见 `VERIFY.txt`）。
- 未测/遗留：缺省 final 首项顺序、无 route、干跑/实际一致性另待 data 修补；06A 未接入；sessions/dbadmin/02D 管理入口未接；真实公网/协议外联、5 万/10 万规模、Linux 安装升级、前端构建、全仓测试未做。候选不自动放行，未合 main/未推送/未发布/未打标签。

## V2 收口候选 dd4844e 合入与最终联测

- 起点 `2d0a741544932c08cb08d5b5d9d3ecae186cc080`；精确 `git merge --no-ff --no-edit dd4844e5e6708e6a3ea90913369424377fefb391`（直父 `2a298d1aa11cb2d8c21590817a15eaa1832be9d5`），合并提交 `b15802d9e5ceeefd08ea1a0ba1074675e9119bc2`；单提交范围已核验，无未授权分支/提交合并。
- 原失败与修正：合入 dd4844e 前后双库均复现 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes` 在 `egress_binding_test.go:191` 失败 `only renamed alice should be bound, got []`（`tmp/v1-evidence/v2_final_original_failure.log`、`v2_final_after_dd_failure.log`）。定位为夹具漏显式 `final=direct`，仅在该正例路由恢复 final，独立提交 `bafd666`，修正后双库 PASS（`v2_final_fixed_fixture.log`）；`TestEgressBindingPreflightRejectsImplicitDefaultOutbound` 反例及显式共享 final/前置拒绝保持 PASS，未改期望/生产。
- 新增验证 `TestIntegrationV2DeterministicDefaultAfterOutboundUpdate`（提交 `e0eb580`，仅追加于 `service/integration_02b_egress_test.go`）：双库验证真实编辑首项出站（PG 新 tuple）后最低 id 仍为首项，未受管默认、地址页与有效配置/端口一致，双库 PASS（`v2_final_order_update.log`）。
- 两库结果：`./database` 整包 PASS（仅门控 `TestDataScaleSynthetic` SKIP；含旧样本升级、复合键恢复、预检正反例、02D 隔离迁移基础/回滚/序列）；`./service` V1–V3 联测 + 02B/02C 定向 + dd4844e 默认出口/空 route/dry-run 一致/异常批次全部 PASS；`./sub` 整包 PASS（V1 旧库回归、V3 契约、订阅 02C/有效期/续期/授权/缓存/视图，SQL 8/8/14、个人 7）；`go build ./...`、`go vet`、`git diff --check` PASS。日志 `tmp/v1-evidence/v2_final_*.log`。
- 当前候选完整分支 bundle：`/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v2-final-<最终短SHA>/`（`s-ui-custom.bundle`、`VERIFY.txt`，分支引用/SHA256/verify/克隆核验）；工作区干净。
- 未测/不放行：06A 未接入；02D 安全（35ecba9）与 dbadmin 不放行；02D 仅隔离临时库基础复验，未接管理入口/未迁移真实库；真实公网/协议外联、5 万/10 万规模、Linux 安装升级、前端构建、全仓测试未做；未合 main/未推送/未发布/未打标签。

## V3 02C×06A×09 跨层联测（合入 6998f0a）

- 父链/范围核验：起点 `4f0bd8d` 干净；目标 `6998f0a` 直父 `a7cff64`，链 `150d530 → a44dea2 → ab0ae69 → 8a07ce0 → a3c3612 → 74e1e43 → 4ecf240 → 0331ee1 → a7cff64 → 6998f0a`；相对 V1 仅 sessions 写区，无 V2 交集；`git merge --no-ff --no-edit 6998f0a` 得 `0ed3fd5`，无冲突/未合其他分支。
- 新增 `service/integration_06a_identity_test.go`（提交 `1df4aa5`，唯一新增文件；未改生产/原测试/不加队列）：使用真实 DB 稳定 ID 与 `GetConfig` 有效配置，测试内显式 `Core.SetClientIdentities`（legacy 故意不映射）交给本机真实 VLESS TCP 回环核心，配合非对称行回显（3/4 字节）验证认证身份、旧会话、改名、删除同名重建、只读查询不消费、旧名/未标识流量不按名补账；批次在真实事务内调用 `ApplyClientUsageDelta`（`SampledAt` ms→秒接缝换算），回滚不增且不 ACK、同 Instance/ID/payload 重读一致、提交后 ACK、新字节下一批、重复 ACK 不吞量、已删无孤儿/无同名转移；另用独立核心/tracker 验证旧 `SaveStats/GetStats` 与新模式不共吃窗口。
- 双库实测（临时 SQLite + 私有 Unix socket PG17 禁 TCP）：两个 V3 用例两库 PASS；定向 service（含 09/动态限速/02C/V2/V3 联测）、core（VLESS TCP/smux、06A 守恒/边界/恢复/面板隔离）与 `core/usersession`、`sub` 整包 PASS；三组定向 `-race` PASS 无 DATA RACE；`go build ./...`、`go vet`、`git diff --check` PASS。日志 `tmp/v1-evidence/v3_*.log`。
- 明确未接线/未测：05 身份快照生产同步、06B `SaveStats` 批次消费与持久 ACK 账本、09 按 ID 连接/IP/限速与 API 前端按页接线、持久队列/核心重启未确认窗口、其他协议逐一真实握手、真实外联/大规模型/Linux 安装升级/前端构建/全仓测试均未做；不放行 06A 生产启用、02D 安全或 dbadmin。完整分支 bundle 见 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v3-06a-<最终短SHA>/`（`VERIFY.txt` 记录 verify/list-heads/SHA256）。

## V4 02D×03D 实际接线联测（合入 73e5e85）

- 起点 `2bbcff8` 干净；目标 `73e5e85` 父 `702b006`，共同祖先 `dd4844e`，父链 `81b377a（两父 9da9b84 + 1517644）→ b3ad28a → 135a72e → 3e75789 → be9bd70 → a3e71e8 → 702b006 → 73e5e85`，两侧改动路径无交集；精确 `git merge --no-ff --no-edit 73e5e85` 得 `e3569c4`，合并后双亲正确且保留集成修复的 V2 预检正例夹具 `final=direct`。
- 仅新增 `service/integration_02d_migration_test.go`：真实业务样本 + `DatabaseAdminService` 预检/确认（SQLite→PG、PG→独立 SQLite，含/不含 stats 四分支），确认前验证空目标，预检后延迟源端新增客户/desc/usage/stats 不追平且活跃库不切换；目标通过原始表比对、显式 db 生产读取、以及独立子进程重开目标走生产全局读路径三路核验（ID/序列/凭据、TLS、secret、Token、客户 UUID/config、非排序关系 [12,10,11] 与旧 JSON [11]、禁用入站 11 排除、外链 ext1/ext2 与 import-ext 保留、独占绑定/final direct/手工规则/地址 split、usage 107/53 base100/50 online 1700000200、订阅短码/旧 token/组成员批量与链接、stats 包含/排除）；目标序列探测递增，workdir 清理，重复确认/取消拒绝。
- 隔离环境：临时 SQLite + 本树私有 Unix socket PG17（禁 TCP）、`SUI_DB_ENV_FILE` 不存在临时路径、umask 077。结果：`./database` 整包 PASS（V2 正例 sqlite/postgres 均 PASS，仅门控 TestDataScaleSynthetic SKIP）；`./service` 整包双库 PASS；`./api` 整包与定向 SQLite e2e PASS；`./cmd` 整包/定向、`./sub` 整包双库 PASS；`./cronjob` 无测试文件；V1–V3 原接缝定向 PASS；service/api 定向 `-race`、`go build ./...`、`go vet`、`git diff --check` PASS。日志 `tmp/v1-evidence/v4_*.log`。
- 未测/待办：PG Token HTTP 待下一轮（`LoadTokens` PG 比较与 `GetAll` 反引号问题由 api 树 `d735230` 处理，未合入且未注入内存 Token）；API 实测为 SQLite 夹具、service/database/sub 为双库实测；浏览器 Ego UI、Linux 系统服务安装/切换联调、10 万规模迁移实盘、前端构建未做；不宣称 PG Token、浏览器、全项目或 main 验收；未合 main/未推送/未发布。

## V5 03 Schema 兼容 × 幂等表联测（合入 d86e162）

- 起点 `80d21ee` 干净；目标 `d86e162`，`c003d9b` 两父 `1517644 + 486b2c7`（父 `4f0bd8d`），链 `0a1f6c0→8987fb4→577f429→8334b34→3d14626→d86e162`；`merge-base --all` 恰两最佳共同祖先，双方独有非合并提交写区零交集，V2 夹具 blob 均 `e63078f`；`git merge --no-ff --no-edit d86e162` 得 `5741155`，相对 V4 仅指定 10 文件且 blob 与 d86e162 完全一致。
- 夹具：规划 bundle 验证/校验通过，三份历史夹具 SHA256 与 VERIFY.txt 一致后复制到本树私有 `tmp/v5-fixtures`（SUI_SCHEMA_FIXTURE_DIR 指向副本，未提交）。先跑旧 database/api/cmd 相关用例全绿，原规划红灯证据保留在 backups。
- 新增 API HTTP 集成测试（`api/integration_03_schema_test.go`，`e5e0476`）：真实 SQLite + `/api/login` 真 cookie（无内存 Token 注入）上传 16 全量/16 排除 stats/19 历史夹具，经预览（展示原始 16/15/19 表无布局标识）→锁忙保留预览→锁内确认（一次性）→恢复后独立 DB/生产读取核对 42 客户关系 `[12,10,11]`/启用 `[12,10]`、用量 117/223 base100/200 online1700000001、手工规则保留无 binding、旧幂等清空、stats 包含/排除分支，确认前安全备份实际 20 表并解码含旧幂等行；歧义无标识 19+excluded client_idempotencies 真实 HTTP 预览被拒且目标旧幂等保留。API 仅 SQLite 实测，PG Token HTTP 待下一轮。
- 新增 service 幂等备份/迁移测试（`service/integration_03_schema_test.go`，`d5f8b20`）：复用 V4 样本+3 条真实主体幂等记录（含联合唯一与同 key 不同 actor），面板 `BackupNow(true/false)` 当前 20 表备份 payload 含幂等行且排除 stats；三种迁移分支（快照含/排除历史、受管备份排除历史）在 SQLite↔PG 双向空目标均验证幂等结果/联合唯一/幂等与客户序列、历史包含与排除、原 V4 业务内容全部通过。
- 复核现有风险用例（换包、锁忙、一次性、过期、定时备份/安全副本/轮换、同库恢复）全部通过；TOCTOU 已测仅内层 RestoreBackup 防替换（RestoreBeforeOpenHook）及 API/CLI 外层预览→确认校验；`api/restore.go:259`/`cmd/restore.go:107` 最后外层校验到内层首次 Inspect 之间无现成同步 hook，未用 sleep 碰运气、未加生产 hook，明确留作后续单独修复，不宣称全链路无窗口。
- 隔离全量验证（umask 077、临时 SQLite、PG17 私有 socket 禁 TCP、SUI_DB_ENV_FILE 不存在路径）：`./database` 整包 PASS（仅门控 TestDataScaleSynthetic SKIP，含 TestSchemaCompatPlannedFixtures），`./service ./sub` 双库整包 PASS，`./api` SQLite 整包 PASS，`./cmd/...` PASS，`./cronjob` 无测试；定向 race（database/api/service）、build/vet/diff PASS；日志 `tmp/v1-evidence/v5_*.log`。
- 未测/边界：API 仅 SQLite、PG Token HTTP、浏览器/前端、Linux 系统联调、10 万规模未做；外层 TOCTOU 窗口待修；V5 仅 schema 联测，非 API/05/06B/发行放行，未合 main/未推送/未发布/未改版本。

## V5.1 确认清单贯穿恢复执行（合入 58d65f5）

- 起点干净 `HEAD=8cbc94db02a09fec542667677f42e8f3c1c87ed8`；精确 `git merge --no-ff --no-edit 58d65f5c1ebd7d96649f049771f05a5915717583` 得合并提交 `9795aa3a6a5786c7bb45f964cd6eca3681186e2c`。合前核验：`merge-base --all` 仅为 HEAD；`31c8bd59...` 双亲 `73e5e85... + 8cbc94db...` 且树与 HEAD 均为 `b794ba86...`；链 `fe5c699→2def11f→871b2f0→2ed9fab→58d65f5` 逐父通过；相对 HEAD 恰好 8 文件（`api/restore.go`、`api/restore_confirmed_http_test.go`、`cmd/restore.go`、`cmd/restore_confirmed_cli_test.go`、`database/suibak.go`、`database/restore_confirmed_clone_internal_test.go`、`database/restore_confirmed_test.go`、`docs/100k-dbadmin.md`）。合后 HEAD 双亲 `8cbc94d + 58d65f5`、树 `cd504e050de4c54d1fc62c64c240ee116eeead8d` 与 58d65f5 完全一致。
- 修复内容：`RestoreBackupConfirmed(path, confirmed)` 绑定用户预览确认的不可变清单（legacy 16–19 表绑定原清单而非内部归一化后的 s-ui-20），克隆清单精确保留 nil/显式空切片，并在重整及唯一一次内层重开流校验/导入中继续绑定；API `RestoreConfirm` 与 CLI `restoreDb` 在锁内最后外层复核后传入 `&pending.manifest` / `manifest`，不再仅传路径。测试接缝 `afterRestorePreviewRevalidate` 仅在测试中注入、不读请求或环境。
- 现有测试核对与补充：现有 `database/restore_confirmed_test.go`、`api/restore_confirmed_http_test.go`、`cmd/restore_confirmed_cli_test.go` 已覆盖当前 20 表与 legacy16 的前/后阶段换包、锁忙保留预览、过期/取消/一次性、排除清单 nil/显式空/非空、CLI 取锁前无副作用及成功安全备份；额外仅新增 `api/integration_03_confirm_test.go`（复用真实 `/api/login` Cookie 上传/确认及现有测试钩子，无 sleep），针对 19 表真实夹具 `02d-19.suibak` 在锁内复验后、首次内层 Inspect 前替换为合法 16 表 `01f-16.suibak`：确认真实 HTTP 拒绝并含 `changed after confirmation`，目标业务/旧幂等/序列/安全备份快照精确不变，预览一次性已消费且再次确认被拒、目标仍不变。
- 隔离实测（临时 SQLite + 本树私有 Unix socket PG17 禁 TCP、`SUI_SCHEMA_FIXTURE_DIR` 指向校验后私有 `tmp/v5-fixtures`、umask 077）：`./database` 整包双库 PASS（仅门控 `TestDataScaleSynthetic` SKIP）；`./service ./sub` 双库整包 PASS（门控 `TestOnlineAggregationScale`/`TestScaleSeedAndQueries` SKIP）；`./api` SQLite 整包 PASS（含 V5 历史 HTTP 与新 19→16 替换用例）；`./cmd` SQLite 整包 PASS（含 CLI 取锁前无副作用/换包/成功备份）；定向 `-race` database（确认/TOCTOU/序列回滚，双库）、api、cmd 均 PASS；`go build ./...`、`go vet ./...`、`git diff --check` PASS。日志 `tmp/v1-evidence/v51_*.log`。
- 新夹具：用本树精确 CLI（合并树 `9795aa3`）从校验后的 `02d-19.suibak`（SHA256 `105aafe5...`）隔离恢复，写入合成 `client_idempotencies` 一行及合成 `stats` 标记一行后产出当前 `s-ui-20` 全量 20 表与排除 stats 19 表备份；已用实际 CLI 再恢复核对客户 42、关系 `[12,10,11]`、用量 117/223 base100/200 online1700000001、幂等、幂等/客户序列、5 行设置/迁移标记及 stats 包含/排除。仅保存到 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-schema-fixtures-v5/`（目录 0700/文件 0600，未提交、未动旧夹具或 schema）：`s-ui-20-full.suibak` SHA256 `dafb7b182aac2e3baf2bf5626464303a32d6c764014759d63082b82ab258b77a`，`s-ui-20-no-stats.suibak` SHA256 `870af73092d255d0b1e7241168101420bff8d9812fe5efefb799de94b7978932`；`VERIFY.txt` 仅两条 SHA256，说明与可核对值见 `README.md`。
- 未测/边界：本轮无新增红灯；原规划红灯日志保留。API 仅 SQLite，PG Token HTTP 仍未合入且未计入通过；浏览器/前端、Linux 系统服务联调、10 万规模未做；恢复选择/缓存/核心 reload 接线、05/06B/09/UI/发行或 main 验收未做；后续 checkpoint 表与 V5 测试布局变化另行安排；未合 main、未推送、未发布、未改版本。

## V6 客户接缝：API 路由/写入/导出与 UI 合并（合入 0cf238a、5c44f40）

- 合入 1（API）：`HEAD=516d8231...` 干净，`merge-base --all` 仅 `486b2c786da856fc5cb213190210371aa3d0234e`；链 `ea8d295→2e4802c→9c8758f→0c8a2ec→0cf238a` 逐父通过；目标自祖先恰好 28 文件；实际交集仅 `api/apiHandler.go`、`api/apiV2Handler.go`，`git merge --no-ff --no-edit 0cf238a7b21effed524d325f40f47447946d843a` 自动合并得 `326e890891ebb8cec6610db97c9e2377597d4517`（双亲 `516d823+0cf238a`）。两 handler 保留 V5.1 数据库管理 GET/POST 分支、精确登录豁免和 `registerClientResourceRoutes`，无额外改动；其余 26 文件 blob 与目标逐一相同。合后先实跑真实 Cookie/Token 路由与 V5.1 原测试（SQLite+PG17 私有 socket）全部 PASS：`tmp/v1-evidence/v6_pre_step2_api_routes_pg.log`。
- 合入 2（UI）：合入 1 无阻断后在 `326e890` 干净合并；`merge-base --all HEAD 5c44f40` 仅 `4f0bd8d28a59fc9ab2cebdd6e198f8b8db14b3b1`；链 `aecbd56→dd65de9→5531b59→37c7d4a→27c713a→5c44f40` 逐父通过；目标自祖先恰好 36 文件；交集仅 `frontend/src/locales/{en,zhcn,zhtw}.ts`；`git merge --no-ff --no-edit 5c44f4099210bce8c1531d7b701f82cb87b24328` 自动合并得 `b388bbb111b0c69dc7ad73fdfc5c72f4d1ab1909`（双亲 `326e890+5c44f40`）。三语 locale 同时保留 `ui.dbAdmin` 数据库管理与客户/导出词条，其余非 locale 文件 blob 与目标完全一致；未合 05/09/06B/21 表或其他 SHA。
- 新增 `api/integration_04_clients_test.go`（提交 `86839a2` 为三组双库接缝绿灯，`cb4aaa0` 单独记录恢复选集失效红灯）：复用临时 SQLite / 临时 PG 库与真实 `/api/login` Cookie、真实建库 Token→`ReloadTokens`（未注入内存 Token）。
  - 路由/鉴权：同一路由组实测旧 `/clients`、`/load` 与新 `bootstrap/options/page/runtime/:id`、`databaseAdmin`、同后端当前备份 `restorePreview`（SQLite 另测 16 表历史夹具 token 预览）；匿名与无效/过期/删除后重载 Token 均 401，`/clients/login` 不再绕过鉴权；客户端路由与 V5.1 数据库管理互不吞路由、不泄漏 config/链接/UUID/Token/DSN。
  - 写入/版本：真实创建/修改覆盖字段缺省保留与显式 `0/false/""/[]`，关系顺序 `[11,12,10]` 及批量 `add/removeInbounds` 保序；TOKEN/COOKIE 共用冻结筛选减排除、后加客户不进入；批量 `renew` 同键同载荷重放不重复执行、同键不同载荷 `IDEMPOTENCY_CONFLICT`；元数据 `apply.state=notRequired`、核心影响字段 `pending`（无假 `applied`）；`revision=r<max changes id>`，两库实测连续同秒 changes 仍递增；`state=online`、`kickSessions` 保持 `DEPENDENCY_UNAVAILABLE`。
  - 导出/UI 契约：真实 02A 关系（`[12,10,11]`）、02C `ApplyClientUsageDelta/ResetClientUsage`（累计 117/223、基线 100/200、online 1700000001）、真实 `EnsureClientSubscription` 与 `LoadSubscriptionClientProjection` 样本；跨页筛选冻结 6 人、后加客户与删除被排除客户不影响有效目标；`POST clients/export` limit=2 实测 3 页（1↔2 预览返回、空 cursor 新首屏、第 3 页末页重读与历史第 2 页重读、面板与 Token 路由混用），`total` 恒为 5、空链接客户返回 `links:[]`、动态 local 链接顺序/标签/片段正确、`Cache-Control: no-store`；越界排除、伪造 cursor、缺失选择、删除未排除成员均明确失败（`EXCLUDE_OUT_OF_RANGE`/`INVALID_CURSOR`/`SELECTION_NOT_FOUND`/`TARGET_MISSING`）；响应字段与前端 `types/clients.ts`、请求路径/查询参数/JSON 体对照一致。
  - 真实红灯（保留，不强行改绿）：`TestIntegrationV604RestoreFrozenSelectionInvalidation` 在隔离目标先冻结选择并取续页 cursor，经真实 HTTP `restorePreview+restoreConfirm` 同库成功恢复（SQLite 与 PG 均验证，恢复后 live 数据已回替代备份且新增客户被移除），随后原选择新建导出和原 cursor 续页仍均 HTTP 200 成功（选择 `total=3 ids=[1]`、cursor `total=3 ids=[2]`）。调用点交接：`api/restore.go:227 RestoreConfirm`（`RestoreBackupConfirmed` 在 271、`triggerRestart` 在 279）与 `cmd/restore.go:64 restoreDb`（`RestoreBackupConfirmed` 在 118）成功后均未调用 `service/client_resource_selection.go:69 InvalidateClientSelections()`；未手工清空全局选集冒充已接线，原始红灯日志 `tmp/v1-evidence/v6_red_restore_selection_gap.log`。
- 组合树明确未接线：恢复/切库前在途写隔离（批量已解析选集后跨恢复提交）、旧 `Save`/导入路径与 `LockClientName` 名称锁共享（旧路径仍未接入）、05 统一提交后核心应用（当前只返回 `pending`/`notRequired`，无 `applied` 证据）、09 稳定 ID 运行态/在线筛选/踢会话（保持 `runtime:null`/`DEPENDENCY_UNAVAILABLE`）、备份切换缓存与恢复后 client selection/核心 reload 失效，均不冒称完成；恢复 selection 失效为上述红灯阻塞项。
- 实测结果（umask 077、临时 SQLite、PG17 私有 Unix socket 禁 TCP、`SUI_SCHEMA_FIXTURE_DIR` 指向校验副本）：`./database` 整包双库 PASS（仅 `TestDataScaleSynthetic` SKIP）；`./service` 整包双库 PASS（仅 `TestClientPageScaleSynthetic`/`TestClientBatchScaleSynthetic`/`TestClientExportScaleRealRows`/`TestOnlineAggregationScale`/`TestScaleSeedAndQueries` 门控 SKIP）；`./sub` 整包双库 PASS；`./cmd/...` SQLite 整包 PASS；`./api -skip '^TestIntegrationV604RestoreFrozenSelectionInvalidation$'` SQLite+PG 定向通过（新增 3 组与 `client_resource_test.go` 4 组双库，其他 API 用例仍仅 SQLite 夹具，未宣称整个 API 双库验收）；红灯恢复用例两库 FAIL（见上）。定向 `-race`：api（新增 3 组 + 原客户资源 4 组，双库）、service（客户页/写入/批量/导出/生命周期，双库）、database（幂等/TOCTOU/确认恢复，双库）、sub（V1/V3/有效期，双库）均 PASS；`go build ./...`、`go vet ./...`、`git diff --check` PASS。日志 `tmp/v1-evidence/v6_*.log`。
- 前端：本次未改 package.json/package-lock.json；按锁执行一次 `npm ci --no-audit --no-fund`（312 packages，log `v6_npm_ci.log`），`npm test` PASS 39 files/364 tests（含 `src/locales/i18n.test.ts` 三语消息编译、`src/router/clientsPoll.test.ts` 路由仅 bootstrap/不拉 `api/load`、客户与导出组件测试，log `v6_npm_test_baseline.log`），`npm run build` PASS（log `v6_npm_build_baseline.log`），定向 5 files/32 tests PASS（log `v6_frontend_targeted.log`）。真实 Ego Lite 浏览器与下载落盘未运行。
- 本树双库本地启动/清理（供后续 Ego Lite；全程 loopback 高位端口，禁用 2095/2096，不在日志打印凭据）：`umask 077; mkdir -p tmp/v6-runtime && go build -o tmp/v6-runtime/s-ui .`。SQLite：设 `SUI_DB_FOLDER=$PWD/tmp/v6-runtime/sqlite`、`SUI_DB_TYPE=""`、`SUI_DB_DSN=""`、`SUI_DB_ENV_FILE=$PWD/tmp/v6-runtime/absent.env`；执行 `tmp/v6-runtime/s-ui setting -port 32095 -subPort 32096`，用 sqlite3 将隔离库 `settings` 的 `webListen/subListen` 设为 `127.0.0.1`；后台启动并记录 PID，清理时仅按记录的 PID 发送 TERM/等待退出后删除本树 `tmp/v6-runtime`。PG：复用本树私有 `tmp/v1pg` 集群（`LC_ALL=C /opt/homebrew/opt/postgresql@17/bin/pg_ctl -D "$PWD/tmp/v1pg/data" -l "$PWD/tmp/v1pg/pg.log" -o "-c listen_addresses='' -c unix_socket_directories=$PWD/tmp/v1pg/sock -c port=55439" start`），建临时库并设 `SUI_DB_TYPE=postgres`、`SUI_DB_DSN=postgres://yuzai@localhost:55439/<tempdb>?host=$PWD/tmp/v1pg/sock&sslmode=disable`、`SUI_DB_ENV_FILE=$PWD/tmp/v6-runtime/absent.env`、`SUI_DB_FOLDER=$PWD/tmp/v6-runtime/pgdata`，同样设 32095/32096 与 loopback 监听后启动；清理时仅停本树 PID、删除临时库、`pg_ctl stop -m fast`。
- 未测/范围：真实浏览器/Ego Lite、真实下载多卷保存、Linux 安装/升级/服务联调、10 万规模实盘未做；不宣称 API 整包双库、UI 浏览器、05/06B/09/发行或 main 验收；未合 main、未推送、未发布、未改版本。进度完整分支 bundle 见 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v6-<最终短SHA>/s-ui-custom.bundle`。

## V6.1 三层续作：V6-A 进程内屏障 × 21 表权威布局 × 07A 历史守恒

- 起点：干净 `7b45011dae583ecfb50c829d8d8583e2ff736960`；仅按精确 SHA 顺序合入三层，无其他 SHA/main/版本变更。

### 第 1 层 V6-A（9f5ccc7）

- 预核：`merge-base --all HEAD 9f5ccc7` 仅 `7b45011`；`9445e6b5ef6d1dc749a97c7cba9b1236912885f3` 双亲 `58d65f5+7b45011` 且树与起点同为 `42a3c7e1...`；目标树 `f4aa75908d0707a4321dd7ff11c82f04fa9ce19f`；双向 `git log --no-merges --format= --name-only` 文件交集为空；目标相对起点恰 9 文件（`api/apiHandler.go`、`api/apiService.go`、`api/apiV2Handler.go`、`api/restore.go`、`api/restore_fence.go`、`api/restore_fence_test.go`、`database/restore_uncertain.go`、`docs/100k-dbadmin.md`、`service/restore_fence_hooks.go`）；链 `9445e6b→31fe3f9→91bf8ea→9f5ccc7`。`git merge --no-ff --no-edit 9f5ccc7cf643bda55f9435c591657956089feb34` 得 `a84e4c2a3399e5648791bc914a89222615840ba4`（双亲 `7b45011+9f5ccc7`），树等于目标 `f4aa7590...`，与目标 diff 为空，9 文件 blob 一致，`git diff --check` 通过。
- 验证：原 `TestIntegrationV604RestoreFrozenSelectionInvalidation` 不改断言在 SQLite/PG17 两库均转绿，旧 selection 与原 cursor 被业务码拒绝（原测试触发/校验 `SELECTION_NOT_FOUND/EXPIRED` 或 `INVALID_CURSOR`，不是 401）；四组 V6、V5/V5.1 历史与确认、V6-A `TestRestoreFence*`/失效/原始 importdb/回滚/未知提交隔离/重启调度失败全部通过。日志 `tmp/v1-evidence/v61_l1_api_v6a.log`（66 PASS）、`v61_l1_v6a_faults.log`（9 PASS）。本轮仅验证进程内 API 屏障与结果分类，不是完整切库隔离；未合 B1 后续候选。

### 第 2 层 21 表与权威布局标记（5bf5912）

- 预核：`merge-base --all M1 5bf5912` 仅 `516d8231f7b6e7ee0e8d43028ba5837d3ce7b49e`；双向 no-merges 文件交集为空；目标自 `516d823` 恰 18 文件（database 模型/布局/备份/迁移/重开测试，api/cmd/service 布局测试及 `docs/100k-data.md`）。`git merge --no-ff --no-edit 5bf5912c38859410f0da162c86b5ee95cb79ae29` 得 `02855eed6a58e9864c3ca90330c6fcdaa9bb9794`（双亲 `a84e4c2+5bf5912`），仅变化 18 文件且每文件 blob 与目标一致，`git diff --check` 通过。
- 旧布局红灯与特批：合后先未调断言跑两份相关测试（fixtures 五包在各自目录 `shasum -a 256 -c VERIFY.txt` 均 OK 后复制到同一私有 `tmp/v61-fixtures`）保存真实失败 `tmp/v1-evidence/v61_l2_red_layout_assertions.log`：`TestIntegrationV604ClientAndDbAdminRoutesAuthDualBackend` 在 SQLite/PG 均于首个条件 `integration_04_clients_test.go:503/504` 因实际清单 `SchemaLayout:s-ui-21`、21 表（含 `traffic_checkpoints`）不符旧 `s-ui-20/20` 失败；`TestRestoreInvalidatesSelectionsContinuationsBatchAndPreviews` 两库均于 `restore_fence_test.go:544/545` 因确认清单 `s-ui-21` 不符旧断言失败；首个 Fatal 会遮挡后续同类检查，未声称每处都已被旧断言触发。随后独立测试提交 `34e83d7875b646dcefe5358e493d788d2ab8a0c7` 仅将 `api/integration_04_clients_test.go` 原 503、527 当前生成包/预览的 `s-ui-20/20` 改 `s-ui-21/21`，`api/restore_fence_test.go` 原 544 当前确认 `s-ui-20` 改 `s-ui-21`，其余条件、16/19/20 历史断言与实现常量未动。
- 验证：`TestTrafficCheckpointV5Fixtures`（SQLite 全量/排除 stats/目标保留、PG 既有目标迁移排除 stats）、`TestAuthoritativeMarkers*` 权威 marker 重开/缺失部分/全缺/空关系/排除 settings/双目标迁移/晚失败/部分升级回滚、双库旧包恢复/排除/歧义拒绝、真实 HTTP/CLI 布局、迁移与失败回滚/序列全部通过。日志 `v61_l2_database_targeted_pg.log`（251 PASS）、`v61_l2_api_full_pg.log`（139 PASS，无 SKIP/FAIL）、`v61_l2_cmd_full_sqlite.log`（73 PASS）、`v61_l2_service_v5.log`（双库 PASS）。

### 第 3 层 07A 统计历史守恒（43710b1）

- 预核：`merge-base --all M2 43710b1` 仅 `5bf5912`；双向 no-merges 文件交集为空；目标自 `5bf5912` 恰 5 文件（`database/db.go`、`database/stats_migration.go`、`database/stats_migration_followup_test.go`、`database/stats_migration_test.go`、`docs/100k-data.md`），链 `5bf5912→…→43710b1`。合并得 `10f228dc6e5fd02513351b5e6995334299da33ea`（双亲 `34e83d7+43710b1`），仅变化 5 文件且 blob 与目标一致，`git diff --check` 通过。
- 验证：正常 SQLite 启动仅在旧索引/迁移需要时扫描，有效索引与已迁移库后续启动不跑历史去重 SQL（`TestStatsStartupSkipsFullDedupAfterMigrationAndOnValidIndex`）；异常旧库（触发器 IGNORE/改值/增无关行、NOCASE/RTRIM 危险列、大小写/异名索引歧义、非 rowid/生成列、失败触发器/晚索引失败）首次拒绝且 schema/行/索引/序列回滚守恒并可移除异常重试；旧/新备份恢复后重开守恒；PG 启动不走 SQLite 迁移（`TestStatsStartupSkipsFullDedupAfterMigrationAndOnValidIndex` 与 `TestStatsStartupScaleMetrics` 门控说明）。门控 `TestStatsStartupScaleMetrics` 因未设 `SUI_STATS_SCALE_TEST=1` SKIP，未重复大容量矩阵。日志 `v61_final_database_pg.log`（362 PASS，另 `TestDataScaleSynthetic`/`TestStatsStartupScaleMetrics` SKIP）。

### 最终整包与竞态

- `./database` 双库整包 PASS 362 用例，SKIP `TestDataScaleSynthetic`、`TestStatsStartupScaleMetrics`（门控）；`./service` 双库整包 PASS 481 用例，SKIP `TestClientPageScaleSynthetic`/`TestClientBatchScaleSynthetic`/`TestClientExportScaleRealRows`/`TestOnlineAggregationScale`/`TestScaleSeedAndQueries`（门控）；`./sub` 双库整包 PASS 194 用例；`./api` 整包 PASS 139 用例（其中 V6/V6-A 双库，V5/V5.1 历史 HTTP 夹具与其余 API 用例仍 SQLite）；`./cmd/...` SQLite 整包 PASS 73 用例。V1–V6 关键回归（V1 投影/SQL、V2 出口、V3 用量与 06A、V4 迁移、V5/V5.1 schema/幂等/确认恢复、V6 客户接缝）均随整包/定向通过。
- 定向 `-race`：database（07A 统计迁移/触发器/索引/重开 + 21 表 V5 fixtures/权威 marker/TOCTOU，57 PASS）；api（V6 四组 + V6-A fence/失效/不确定/回滚/重启失败/importdb/失效 + V5.1，双库 52 PASS）；service/sub（V1/V2/V3/V503/06A/客户写与导出，双库 63 PASS）均无 DATA RACE。`go build ./...`、`go vet ./...`、`git diff --check` PASS（`v61_final_*`）。
- 未测/障碍与边界：本轮合并只证明 V6-A 进程内 API 屏障（非整机切库隔离）；dbadmin 最新 B1（`5b6c6b2...`）未合，恢复后的管理 Cookie/Token 缓存刷新、迁移预览失效、CLI 独立进程 offline 互斥与运行中面板 selection 失效、app/后台 cron/订阅/核心停启等仍留 V6-B/后续；21 表权威 marker 与 07A 统计守恒按合入范围验证，未重新跑前端/Ego Lite、10 万规模实盘、Linux 系统服务联调；05/09/06B 结算、其他 SHA、main、版本、推送发布均未碰。

## V7 05 核心应用与 09 已含状态合入（6c73c17）

- 预核：起点 `82cc0122cbf34139ee3b1d0ef6b7deecfa6cc172` 干净，起点树 `078b9638a3675509444a4e951131080b367a5e9d`；目标 `6c73c176fe432b897fc6ed57cc875e9e902b4531` 树 `c48b01e212d8649630c603c407c387bcc0a40e73`；`git merge-base --all` 唯一 `2bbcff85dec2bc9e6fe3c7afa9fb2af445648760`；双向 `git log --no-merges --format= --name-only` 非空文件集 integration 137、apply 67，交集只有 `service/client.go`。`git merge --no-ff --no-edit 6c73c176fe432b897fc6ed57cc875e9e902b4531` 无冲突得 `829d5a13048b4989636eb03b31038765a77a233e`（双亲 `82cc012+6c73c17`），相对 parent1 恰 67 文件；66 个 apply 单侧文件 blob 均与目标一致，136 个 integration 单侧文件 blob 均与 parent1 一致。`service/client.go` 相对 parent1 仅新增 `sync/atomic` import 与 `DepleteClients`、`ResetClients`、`ResetAllClientsTraffic` 三处 `atomic.StoreInt64(&LastUpdate, ...)`；相对 parent2 保留 V6.1 去除 `errors`、`GetAll` PG 可移植列清单、`applyLegacyBulkEditPartial` 集合更新；`git diff --check` 通过。
- 新增 `service/integration_05_apply_test.go`（测试提交 `87601cac9981e34ecfcf03e4b53c8817224db549`）：
  - `TestIntegrationV605LegacyEditBulkPartialApplyLifecycle` 双库真实生产核心/本地 VLESS TCP+smux：经真实 `ConfigService.Save("clients","editbulk",...)` 字段级集合分支，重复目标 ID 加显式 `enable:false`（同时写 `maxConns:0/ipLimit:9/upMbps:3`）停用、再仅 `enable:true` 启用；目标旧 smux 载体无法续开新流、旧两条流断、停用期间新 TCP 被拒，重新授权后新载体可连；无关 bob 原长流与同一原 mux 新流、carol TCP 长流均保留；确认 02A 关系顺序 `[apply-in-2, apply-in]`、未选用户、未写字段（desc/group/remark/volume/expiry/downMbps/config/uuid/links/createdAt）、凭据与 client_usage 未被覆盖；检查 audit `clients/editbulk` 行（actor/key/action 与脱敏 obj 含 ids/enable/ipLimit/maxConns）、`Changes` 行数+1、核心状态 version+1/applied/pending0、`CoreApplyPending` 0/version/applied、`LastUpdate` 从哨兵推进。完整 Save 路径 SQL 日志记录 `sqlite statements=31`、`postgres statements=33` 且均命中 `UPDATE clients SET`（未把旧 helper 的 2/2/10 当全 Save 路径成本）。缺失目标 `999999` 在写前失败且字段/usage/关系/状态/audit/LastUpdate/identities/授权全不变；注入 `coreApplyCommitHook` 提交失败整批回滚且旧状态/授权仍可用。未发现保存与核心不一致，未改生产/原测试/放宽判据。
  - `TestIntegrationV605LastUpdateRaceNewAndLegacyWrites` 双库（SQLite+PG，`-race` PASS）：先以 V6 `PatchClient` 验证新写成功，再 4 轮用 channel 屏障同时启动旧 `ConfigService.CheckChanges` 读循环、旧 `ConfigService.Save("clients","edit")` 写另一客户 remark、V6 `PatchClient` 写独立客户 desc（独立主体/不相交字段），每轮 20s 有界 select，无 sleep、无伪造原子访问；最终字段与 pending/applied 正确。
  - 复用已有证据：V6 四组与 V6-A 全量 API 定向双库 PASS；`TestLegacyBulkEditPartial*` 双库；05 round7/8、旧/新 editbulk、真实 TCP/smux 生命周期、提交失败/重试与 V306A 跨线用例均 PASS；新资源 `ClientApply` 仍为 `pending`/`notRequired`、`runtime:null`、未接动作拒绝按 V6 原契约实测，本轮未将 03/04 客户资源接到 05。
- 观察到的既有测试隔离问题（未改原测试/生产，仅报告）：全 `./service` 带 PG17 首次运行，我们在新测试入口曾遇到 `setupProductionApplyCore` "core did not start from production save"，红灯保存为 `tmp/v1-evidence/v7_service_full_pg_first_pollution_fail.log`。精确定位：`service/egress_binding_02b_test.go` 多个绑定用例设 `corePtr=core.NewCore()` 并在固定端口 21080 启动核心后仅恢复 `corePtr` 未 Stop；SQLite 子测遗留监听使 postgres 子测启动失败，`startCoreLocked` 的全局 `lastStartFailTime` 进入 watchdog cooldown，后续测试 `StartCore` 静默不启动。新测试中仅添加测试辅助 `v7ClearLeakedStartCooldown` 在入口清理该泄漏的测试全局冷却（不修改断言/生产），建议原负责人修复绑定夹具清理/改随机端口。
- 实测结果（umask 077、临时 SQLite、私有 PG17 Unix socket 禁 TCP、五份夹具各自 `shasum -a 256 -c VERIFY.txt` 后复制到同一私有 `tmp/v71-fixtures`）：`./service` 双库整包 PASS 691 用例，SKIP 5 项门控（`TestClientPageScaleSynthetic`/`TestClientBatchScaleSynthetic`/`TestClientExportScaleRealRows`/`TestOnlineAggregationScale`/`TestScaleSeedAndQueries`）；`./api` 整包 PASS 139 用例（V6/V6-A 双库，其余 API 仅 SQLite）；`./sub ./database` 整包 PASS 556 用例，SKIP `TestDataScaleSynthetic`、`TestStatsStartupScaleMetrics`；`./cmd/...` SQLite 整包 PASS 73；`./core/identity ./core/usersession ./core/protocol/vless` PASS 48 用例，SKIP `TestAuthGenerationScaleMicro`；`./core` 09/认证/回环定向 PASS 25。定向 `-race`：service 双库 70 PASS（新用例、LegacyBulk、round7/8、TCP/smux、V306A、09 session index）、api 双库 52 PASS（V6 四组+V6-A+V5.1）、core 定向 25 PASS、core 三子包 48 PASS/SKIP1，均无 DATA RACE；`go build ./...`、`go vet ./...`、`git diff --check` PASS。日志 `tmp/v1-evidence/v7_*.log`。
- 未测/风险：05 本轮只验证服务/本地回环/生产事务与提交后应用路径，未接 03/04 客户资源生产逻辑、未合 B1/其他 SHA；CLI 跨进程 offline、app 生命周期、后台 cron/订阅/旧流量/核心停启、06B 结算、QUIC/UDP/其他协议逐一握手、真实浏览器/Ego、Linux 系统服务、10 万规模实盘未做；未碰现场/2095/真实凭据/其他树/main/版本/推送发布；按任务备份由规划负责。

## V7.1 分层收紧与 06B/09 接缝联测

- 层 1（夹具）`3f09b2f2b6ecb3af77502e1eb10fa6b8a4588eb6`：起点 `48744c1d95c0488d020e3edbddcb26f3dde3ac6e`，唯一祖先=起点，0/1 文件仅 `service/egress_binding_02b_test.go`、无交集，目标树 `5d9c2eec74dc1e5a5bc8e5332aedadcdc1826e38` 与合并树一致；`git merge --no-ff --no-edit` 得 `5e329613d51df69000d08144788f5f2c1107cc69`（双亲 `48744c1+3f09b2f`）。独立测试提交 `c13b3342fb93a717d45f81d3ff5876853bff0f96` 仅改 `service/integration_05_apply_test.go`：删除 `v7ClearLeakedStartCooldown` 及调用；补注入提交失败前后真实 `client_usage` 逐项不变断言；并发屏障改为收齐3个结果后报告首错并用单次30s整体有界超时。复跑原单组合 `-race -count=2`（6项×两轮×双库）全 PASS、两项 V605 `-race -count=2` 双库真进入两轮、全 `./service` 无冷却辅助仍 PASS 798/10 SKIP。
- 层 2（B1 同进程授权一致性）`e4d9cd76518141ba04cd5790e3dffcee03c75859`：唯一祖先 `9f5ccc7cf643bda55f9435c591657956089feb34`，双向文件集 integration 95/B1 19，交集仅 `api/integration_04_clients_test.go` 与 `api/restore_fence_test.go`；合并提交 `c508b984c2f55cc8f112d2a8873932e5fc3d97b5`（双亲 `c13b334+e4d9cd7`）。合并树相对 B1 仅多 V6.1 三处 `s-ui-21/21` 断言（integration_04 两处条件、restore_fence 确认清单一处）；B1 其余 17 文件 blob 与目标一致、其余 integration 文件与 parent1 一致。全 API 212 PASS（0 FAIL/SKIP），含 V5/V5.1、V6 四组、V6-A、B1/Coherence 双库 HTTP/Token、旧 Token 拒绝与旧 router 重载、迁移预览、Cookie 重建/回滚与原始 importdb 阶段；`TestImportDBStageSignal` 定向双库 `-race` PASS；API B1/Coherence 定向 `-race` 137 PASS，双库真实进入。
- 层 3（06B）`b9014224bc785587726e75d9fb78cda822fdd7aa`：唯一祖先 `5bf5912c38859410f0da162c86b5ee95cb79ae29`，双向文件集 158/22 无交集；合并提交 `f12445716b74f6c15f83fc4a848a33c71861bf0f`（双亲 `c508b98+b901422`），22 新文件 blob 与目标一致。定向 `-race` 双库 PASS：`PGHistory` 四项锁交错/回滚重放 ACK、真实 VLESS Settle/ACK 丢失验证恢复、reset 入口 pending+尾量、失联/损坏隔离、真实备份恢复旧水位阻断、旧独立 tracker `TestIntegrationV306ALegacySaveStatsIndependentTracker`；`database/usage_batch_test.go` 五项双库 `-race` PASS；未改 SaveStats/GetStats/cron/重置调用方，未接生产消费者。
- 层 4（09 QUIC）`930d6e5c283fcb26d96e143fa52a3421a77d2a75`：唯一祖先 `ec66f824220714e0c8a75623fa3d9c7745e5ff7a`，双向文件集 180/10 无交集；合并提交 `8a714e7413355553bfc69420b1a4ba29160005b5`（双亲 `f124457+930d6e5`），10 文件 blob 与目标一致。`core/quicgrace`、`core/usersession`、`core/protocol/hysteria`、`core/protocol/vless` 非-race/`-race` 均 60 PASS/1 SKIP（`TestAuthGenerationScaleMicro`），core 既定载体接缝 `-race` 11 PASS；只有 Hysteria 的 TCP 新路径有实际回环握手证据，未宣称 UDP 或其他协议已验。
- 层 5（06B×05 接缝）单独新增 `service/integration_06b_apply_test.go`（提交 `12f9c4322fd0b795c7fd45810b9aed257b16fc60`）：复用 `setupProductionApplyCore`/`saveVLESSClientNew`/`iv306a` 真实非对称 TCP echo，不用测试 SetClientIdentities、不造 batch、不另 AutoMigrate；断言正式 InitDB 21 表含 `traffic_checkpoints`。用生产 Save 自动发布身份的 `box.SessionTracker()`，真实 3/4 字节计数→`Sample` 写入真实 spool（未 Settle 前 usage/历史为0）→同稳定 ID 原地改名（Box 指针未换，identities 仍同 ID）→`Settle`：batch1 归至同稳定 ID，历史保留采样时旧名 3/4，新名历史为0，checkpoint `LastBatchID/LastDigest` 正确。重连新名采样 batch2→注入提交后 ACK 丢失→已提交 usage 6/8/历史旧新各3/4/水位摘要正确且 pending/spool 保留→重放返回 `AlreadyCommitted/ACKed/RemovedEntry`、不双计、pending/spool 清空、重复 ACK 返回 false、客户仍为同 ID 新名。双库非-race/`-race` 均 PASS；此测试仅验证新单消费者接缝，旧消费者仍走独立 tracker。
- 最终全包（umask 077、临时 SQLite、私有 PG17 Unix socket 禁 TCP、五份夹具各自校验后复制到 `tmp/v711-fixtures`）：`./service` 双库整包 PASS 798（10 门控/子进程辅助 SKIP：`TestClientPageScaleSynthetic`/`TestClientBatchScaleSynthetic`/`TestClientExportScaleRealRows`/`TestOnlineAggregationScale`/`TestScaleSeedAndQueries`/`TestTrafficAccountingCapacityGated`/`TestTrafficAccountingSubprocessHelper`/`TestTrafficAccountingRound3QuarantineCrashHelper`/`TestTrafficAccountingRound4NonregularHelper`/`TestTrafficAccountingScaleSyntheticGated`）；`./api` 整包 PASS 212（V6/V6-A/B1 双库，其余 SQLite）；`./database` 双库整包 PASS 380（SKIP `TestDataScaleSynthetic`、`TestStatsStartupScaleMetrics`）；`./sub` 双库整包 PASS 194；`./cmd/...` SQLite PASS 73；受影响 core 子包/定向 PASS；最终跨模块 service 定向 `-race` 34 PASS，均无 DATA RACE；build/vet/diff PASS。日志 `tmp/v1-evidence/v71_*.log`。
- 未测/边界：B2a/后续 API/sessions 或其他 SHA 未合；接 03/04 客户资源生产逻辑、05 全生产消费者/CLI 跨进程/app 生命周期、QUIC 的 UDP 或 Hysteria 以外协议真实握手、06B 生产 cron/旧消费者切换、真实浏览器/Ego、Linux 系统服务、10 万规模实盘、前端均未做；未碰现场/2095/真实凭据/其他树/main/版本/推送发布。

## V7.2 两层小范围集成与真实 mux 采样同步

- 起点干净 `fb1fbfdbbbea9fc134c53bcaef2e356c19c76866`（树 `1934ac2e7a19137bd81164f704c01c64f5761d11`），仅依次合入两条授权完整 SHA，均先核工作树、唯一 `git merge-base --all`、双向非空去重文件集、无交集、`git merge --no-ff --no-edit`、双亲、单侧 blob 与无额外内容。
- 层 1（05 removal guards）`2154309df5536d3cdb7a5d2c36306d99f655399f`：唯一祖先 `6c73c176fe432b897fc6ed57cc875e9e902b4531`，目标独有 3 文件 / 集成侧 182 文件、无交集，仅 `service/core_apply.go`、`service/core_apply_round9_test.go`、`docs/100k-apply.md`；合并提交 `a8241bf5667dbee9aca1851c5e92f042b93c3bf0`（双亲 `fb1fbfd+2154309`，树 `8ed22a3a5e51856a0fc73d4ec64bfc89388bed6d`），3 个目标 blob 与目标一致、182 个集成侧 blob 与 parent1 一致。双库定向 `-race` 12 顶层/26 含子项 PASS（round9 四项、round8 snapshot/delete token 两项、round7 snapshot receipt 释放/清理、VLESS TCP/Smux 真实生命周期、V605 两项、V706B 真实 tracker；sqlite/postgres 按 `forEachBackend` 执行，0 FAIL/SKIP），日志 `v72_l1_targeted_race.log`。未重复分配基准；规划已验 64 档临时分配下降、落盘字节相同，不代表所有业务常量开销。
- 层 2（09 QUIC 证据）`b659e51efd6379697c880255bfd3b31e7d7df69d`：唯一祖先 `930d6e5c283fcb26d96e143fa52a3421a77d2a75`，目标独有 4 文件 / 集成侧 182 文件、无交集，仅 `core/quicgrace/quicgrace.go`（owner 局部 `cleanupConn`）、`core/protocol/tuic/carrier_e2e_test.go`、`core/protocol/hysteria2/carrier_e2e_test.go`、`docs/100k-sessions.md`，不是 AnyTLS 或后续 SHA；合并提交 `9c9fbff2703acbc0e11de0abab89e9c9f859d840`（双亲 `a8241bf+b659e51`），4 个目标 blob 与目标一致、182 个集成侧 blob 与 parent1 一致。`-race` 包级 PASS：`core/quicgrace`、`core/usersession`、`core/protocol/hysteria`、`core/protocol/tuic`、`core/protocol/hysteria2`、`core/protocol/vless` 49 顶层/62 含子项 PASS、1 SKIP（`TestAuthGenerationScaleMicro`）、0 FAIL，含 Hysteria/TUIC/Hysteria2 真实回环 TCP 握手测试；日志 `v72_l2_quic_packages_race.log`。只有 TCP 流握手证据，不宣称 UDP、首流前撤权或其他协议已验。
- 原红与原因定位：层 2 core 定向组首跑 `TestStableIdentityRealVlessMultiplexKeepsCarrierAuth` 红：`old carrier client 42 = 2/3, want 2/2 (b+d)`，原日志 `v72_l2_core_carrier_race.log` 与副本 `v72_l2_core_carrier_race_red.log` 保留（SHA256 `e02bd779...`）。私有归档 M2/V7.1 原样各一组 `-count=5` 均 5 PASS，只读诊断 `-count=5` 5 PASS（每轮首批 1/1、末批 2/2、末后 total=acked、tail 0/0、pending=false），未复现原红；这些累加绿未替代原分批断言。随后在私有 `tmp/v72-barrier/m2` 精确 M2 上，用同一写返回屏障（`tracker_session.go` 仅在 `RoutedConnection` 传给 `NewInt64CounterConn` 的底层连接外包测试钩子；严格桩作用目标 alice 首字节 `a`，转发 headroom/handshake 提示，不改计数/ACK/上游/客户端，不进入正式树）做确定性对照：pass 放行路径 `v72_barrier_pass_race.log`（PASS）首批 42/alice 1/1、末批 42/alice 2/2 + 99/alice2 2/2、双 ACK true、tail 0/0；pause 阻塞路径 `v72_barrier_pause_race.log`（预期按原断言失败）首批 1/0、末批 42/alice 2/3 + 99/alice2 2/2、双 ACK true，合并首批+末批仍为 42/alice 3/3 与 99/alice2 2/2、末后 tail 0/0、pending=false，原断言精确报 `old carrier client 42 = 2/3, want 2/2 (b+d)`。这证明现有 mux 测试缺少采样前服务端读写计数发布条件，未观察到实际丢量/重复/错归属；只记录原红可复现原因，不声称唯一成因，不外推 Stop 尾量安全。最小 diff、摘要在 `v72_barrier_minimal.diff`、`v72_barrier_summary.txt`（首次夹具包装漏转发 FrontHeadroom 导致 buffer overflow 的日志保留在 `v72_barrier_pass_harness_fail.log`）。
- 正式测试增强独立提交 `ff0b9691f277c18689c6c108f946cf9dec9e906a` 仅改 `core/identity_e2e_test.go`（+83/-1）：新增同文件局部 `clientRuntimeWant`/`waitClientRuntimeTotals`，仅用 `ClientRuntimeSummarySnapshot` 按稳定 ID 只读累计，3 秒有界并 `runtime.Gosched()` 让出调度，超过期望立即失败、超时打印实测快照；首批前等 42=1/1，首批经未改共享 `mustReadAndAckBatch` 后断言同实例、仅 42/alice 1/1、无 unmanaged、ACK 后无 pending；末批前等 42=3/3、99=2/2，末批保留原全部逐批/逐 ID/逐名称 2/2 断言，并排除额外归属与 unmanaged、核对同实例、两次不同批次 ACK 与无 pending。未改共享 helper、其他测试、生产代码；私有屏障/钩子/环境变量未进正式树。私有修正后对照 `v72_barrier_fixed_wait_race.log`（PASS）显示屏障命中 `WriteBuffer`，修正测试在阻塞期间已观察 1/0 且 `pending=false`、`nextBatchID` 未变、`no_batch_taken=true`，以显式 `release_cause=observed_1/0` 释放、`timed_out=false`（不依赖超时），随后真实首批 42/alice 1/1、末批 42/alice 2/2 + 99/alice2 2/2、PASS。
- 正式验证：目标用例 `-race -count=5` 5 PASS（`v72_fix_target_count5_race.log`）；原层二 core 定向组 `-race` 12 顶层/14 含子项 PASS、0 FAIL/SKIP（`v72_fix_l2_core_carrier_race.log`）。最终小范围联测（umask 077、临时 SQLite、私有 PG17 Unix socket 禁 TCP、五份历史夹具先 SHA256 校验后复制 `tmp/v72-fixtures`）：service 双库 `-race` 7 顶层/13 含子项 PASS（V605 两项、V706B、PGHistory 四项；`v72_final_service_small_race.log`）；api 双库 `-race` 6 顶层/18 含子项 PASS（B1 恢复后旧 Cookie/Token 双路由与 router 重建、两个 router Cookie/Token 代际切换、V6 恢复后旧 selection 拒绝、恢复清理 selection/continuation/batch/preview；`v72_final_api_small_race.log`）；build/vet/diff PASS（`v72_final_build.log`、`v72_final_vet.log`、`v72_final_diffcheck.log`）。未重复全包矩阵、容量、前端、安装或额外造测试；快照摘要与日志均在 `tmp/v1-evidence/v72_*`。
- 边界：本轮仅合两条授权 SHA，B2、API 名称、06C1、AnyTLS 及其他 SHA 均未合；三协议仅验证 TCP 新路径回环握手，不涵盖 UDP 包、特殊 listener 或首流前撤权；不声称原红唯一成因或 Stop 尾量安全，不接生产消费者、不改接口/启用状态；未碰现场/2095/真实凭据/其他树/main/版本/推送发布。
