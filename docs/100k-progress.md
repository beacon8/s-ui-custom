# S-UI Custom 10 万用户项目进度（集成开发）

> 仅记录 `sui100k-integration` 工作树的 V1 联测进度；最终汇总由集成负责人维护本文件。

## V1 双库联测（02A + 订阅）

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-integration`，分支 `beacon8/sui100k-integration`。
- 起点：`fedb52c376f671ff3b647cbc15a93b41f25d4f6b`（工作区干净）。
- 按精确 SHA 用 `git merge --no-ff` 合入：
  - 02A `4e839a8dc1765589c38154cbaaea1badfbd585aa` → 合并提交 `5569088a2eb379bb5875870c0e5a976b9611a41f`
  - 订阅 `958d43194250f3c78f74bae8cff87cdad2c0ea8f` → 合并提交 `005a3c0e4625521972fa36faac4f7445745f7897`（V1 基线）
- 已核验两个原始提交的父提交均为 `fedb52c`，二者均为 HEAD 祖先；`da5d104`（02B）不是 HEAD 祖先；未引入 sessions/dbadmin。
- 状态：**V1 绿灯通过。** 已按规划核验通过的唯一精确 SHA `857df74ba6199146e260674f5bf1d7302abe058d` 用 `git merge --no-ff` 合入（合并提交 `2c15dabf96a252d059a14abe15abb7421a31b3b7`）；该提交父为 `26a7c4c74b1d45571df9a40d34571de5960eacb0`（其 tree 与 `005a3c0` 相同 `4cafa5334b96e9a4b9ecb4f92f8f387d1a91d4d8`），差异仅在订阅写区（`service/subscription_batch.go`、`sub/`、`docs/100k-subs.md`、订阅测试），未改其他模块，未代改生产逻辑。

### 基线验收命令与结果

私有 PG17：本树 `tmp/v1pg`（数据目录、Unix socket `tmp/v1pg/sock`，`listen_addresses=''`，端口 55439，无 TCP 监听）。`SUI_TEST_PG_DSN=postgres://yuzai@localhost:55439/postgres?host=<本树>/tmp/v1pg/sock&sslmode=disable`（query `host` 覆盖 URL host，实际仍走私有 Unix socket）。

新增跨模块用例：`sub/integration_02a_projection_test.go`（仅新增此文件，未改 subs/data 生产逻辑）。

```bash
SUI_TEST_PG_DSN="postgres://yuzai@localhost:55439/postgres?host=$PWD/tmp/v1pg/sock&sslmode=disable" \
  go test ./sub -run 'TestV1Integration' -count=1 -v
```

基线结果（**全部 red，未弱化断言**）：

| 用例 | 后端 | 结果 | 具体失败（摘要） |
|---|---|---|---|
| `TestV1IntegrationNewSaveProjectionChain` | sqlite / postgres | FAIL | 真实 `ClientService.Save` 新用户后，旧名称 plain 仅输出 2 条外链，`lines=2 want 5 (3 local + 2 external)`：订阅仍读旧 `clients.inbounds`/`clients.links` JSON，未使用 02A 有序关系投影 |
| `TestV1IntegrationOldDatabaseUpgradeTwice` | sqlite / postgres | FAIL | 旧库两次升级后关系 `[12,10,11]` 正确，但组 plain 输出 3 行（残留旧本地链接 + 2 外链），`lines=3 want 5`：未按关系重建本地链接，旧本地链接仍被当作权威 |
| `TestV1IntegrationGroupSQLAndProjection` | sqlite / postgres | FAIL | 真实 `addbulk` 保存 8/40 用户（无本地链接、仅关系表），冷组 plain `lines=0 want 24`：组渲染未生成按位置排序的本地链接 |

支撑的后端数据链路用例在相同双库环境通过（基线单独运行）：

```bash
go test ./database -run 'TestOldSampleUpgradeTwicePreservesMembershipAndOrder|TestBackupRestoreCompositeMembershipAcross500' -count=1 -v  # PASS (sqlite+postgres)
go test ./service -run TestClientInboundOccurrencesAreOrderedAndProjected -count=1 -v  # PASS (sqlite+postgres)
```

### V1 适配合入与绿灯复验（2026-12-16）

- 核对干净且 `HEAD=ffd1dad61a084a43c048d3c7296328dba35ae087`；`857df74` 存在且 `4e839a8`、`958d431` 均为其祖先，`da5d104`（02B）不是其祖先；其差异仅含订阅写区；`git merge --no-ff --no-edit 857df74...` 无冲突完成，合并提交 `2c15dabf96a252d059a14abe15abb7421a31b3b7`。
- 合入后再次核验 `4e839a8`、`958d431` 均为 HEAD 祖先且无 `da5d104`；仅 `sub/integration_02a_projection_test.go`、`docs/100k-progress.md`、`docs/100k-integration.md` 由集成树提交，未弱化断言、未改生产逻辑。
- 用原 `57e616f` 的测试文件在隔离 SQLite + 私有 Unix socket PG17（禁 TCP）上完整复验：

```bash
SUI_TEST_PG_DSN="postgres://yuzai@localhost:55439/postgres?host=$PWD/tmp/v1pg/sock&sslmode=disable" \
  go test ./sub -run 'TestV1Integration' -count=1 -v          # PASS: sqlite + postgres
SUI_TEST_PG_DSN=... go test ./sub -count=1 -v                  # PASS: 订阅整包（含新增 02A 适配用例、现有批量/缓存/旧名称/中转/视图测试）
SUI_TEST_PG_DSN=... go test -race ./sub -run 'TestV1Integration' -count=1  # PASS
SUI_TEST_PG_DSN=... go test ./database -run 'TestOldSampleUpgradeTwicePreservesMembershipAndOrder|TestBackupRestoreCompositeMembershipAcross500' -count=1  # PASS sqlite+postgres
SUI_TEST_PG_DSN=... go test ./service -run TestClientInboundOccurrencesAreOrderedAndProjected -count=1  # PASS sqlite+postgres
go build ./...                                                 # PASS
go vet ./sub ./service ./database                              # PASS
git diff --check                                               # PASS
```

原三处失败修复前后实际值（SQLite 与 PG 一致）：

| 用例 | 失败时实际值 | 适配后实际值 |
|---|---|---|
| `TestV1IntegrationNewSaveProjectionChain`（旧名称/新保存 plain） | `lines=2`（仅 2 条外链，缺 3 条本地链接） | `lines=5`（按序 `c.example,a.example,b.example` 3 本地 + 2 外链） |
| `TestV1IntegrationOldDatabaseUpgradeTwice`（旧库两次升级后组 plain） | `lines=3`（残留旧本地链接 `stale-old.example` + 2 外链） | `lines=5`（重新生成的 `c,a,b` 3 本地 + 2 外链，旧本地链接消失） |
| `TestV1IntegrationGroupSQLAndProjection`（真实 addbulk 组渲染） | 8 成员 `lines=0`（want 24） | 8 成员 `lines=24 cold_plain_sql=8`；40 成员 `lines=120 cold_plain_sql=8`（两库相同；无逐成员 SQL 增长） |

- 同组用例中其余断言全部实际通过：`[12,10,11]` 全启用保序、真实入站编辑禁用 11 输出 `[12,10]` 且重开恢复；个人+组/短码/旧 token/旧名称路径；无中转 plain、JSON、Clash；外链保留且顺序不变；旧 JSON 残留不覆盖关系表、真实编辑 [10] 仅投影 [10]；修改入站地址与 TLS `server_name` 热缓存下一请求立即更新（未手工清缓存）；轮换与吊销首个请求立即生效；`.suibak` 备份恢复关系顺序/订阅/序列，新保存恢复后继续；`database` 复合键 >500 恢复通过。
- 证据日志：`tmp/v1-evidence/baseline.log`、`baseline-supporting.log`、`green_v1.log`、`green_sub_all.log`、`green_v1_race.log`、`green_supporting.log`、`green_build.log`（本树忽略目录）。
- 无最终失败；未发现夹具错误，未修改原断言；V1 范围内未改动生产代码。
- V1 绿灯终点 bundle 保存于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v1-<最终短SHA>/`（`s-ui-custom.bundle` 以 `refs/heads/beacon8/sui100k-integration` 引用最终提交；附 `git bundle verify` / `list-heads` / SHA256 校验记录）。

### 记录纠正与待办

1. 上一轮记录“协调者在回答前停止且无在跑 worker”已过时且不准确：当时 subs 与 data 仍在开发，并非无在跑 worker；本轮已收到规划核验通过的唯一适配 SHA `857df74...` 并完成双库绿灯复验。
2. 本 V1 终点未合入 main、未推送、未发布、未打标签；保留实际分支与历史合并。
3. 未测（V1 范围外）：真实协议连接、5 万/10 万压测、Linux 安装/升级链路、前端构建、端到端公网出口，以及全仓 `go test ./...`（本轮完成订阅整包、相关 `database`/`service` 定向用例、`go build ./...` 与 race 定向检查）。

## V2/V3 联合候选首轮基线（8b89dd5，未放行）

- 基线：`8b89dd5c5ad4ccb7e61ed6d5f7cd711435e688eb`（`c0d4043` 上按精确链 `4e839a8 → da5d104 → 9e19fc6 → 3bb8258 → 84131d1 → ffc1cb2 → 77e5b11` 用 `merge --no-ff` 合入 `77e5b11`；无 sessions/dbadmin/02D）。当前仅联合候选，存在已知规模缺陷与下列红灯，**不是最终验收通过**。
- 新增独立用例：`service/integration_02b_egress_test.go`、`sub/integration_02c_usage_test.go`；未改生产代码、已有测试或其他工作树。
- 环境：隔离 SQLite + 本树私有 Unix socket PG17（`tmp/v1pg/sock:55439`，`listen_addresses=''` 禁 TCP），`SUI_TEST_PG_DSN=postgres://yuzai@localhost:55439/postgres?host=$PWD/tmp/v1pg/sock&sslmode=disable`。

### 首轮实测（两库分列，日志 `tmp/v1-evidence/*baseline*.log`）

| 套件 | SQLite | PostgreSQL | 说明 |
|---|---|---|---|
| `go test ./service -run 'TestIntegrationV2\|TestIntegrationV3'` | 正向用例 PASS；3 个缺陷复现 FAIL | 同 SQLite | 真实保存/导入、回环 mock 出口核心路由、地址页 SQL、02C 旧值/重置/+7/旧列/失败重试/备份恢复均实测 |
| `TestIntegrationV2ManagedEgressLifecycle` | PASS | PASS | 真实 import 2 受管 + Save 3 未受管；零外网回环 mock SOCKS 出口实测核心路由：受管 A→EXIT-A、B→EXIT-B，共享 final direct 下未受管→DIRECT-ECHO，`reject` 无数据；ReplaceServers 后第二次回环核心实测仅 B→EXIT-C、A 仍 EXIT-A；顺序/条件 split/优先级/冲突回滚/禁止删除仍绑定出口/改名/同名重建均通过 |
| `TestIntegrationV2PageSQLAndMixedSemantics` | PASS | PASS | 50 受管页冷查询 SQL=1（10 人=1，两库相同），无 inbounds/tls/services/endpoints 全配置查询；混合页 SQL=8，受管仍 `binding`，未受管条件用户保留 `split` 候选 `[page-manual direct]` 不误标绑定 |
| `TestIntegrationV2ReproNewWithExistingIDBypass` | FAIL | FAIL | `ClientService.Save(new)` 携已有 `id=1` 被接受：原客户名 `IV2ID-001` → `iv2-id-hijack`，原 `binding outbound=2` 保留，原用量 `total_up=50` 保留，形成身份/绑定/用量劫持（红灯） |
| `TestIntegrationV2ReproNewWithExplicitUnusedID` | FAIL | FAIL | `Save(new)` 携显式未用 `id=90001` 被接受并落库 id=90001；客户稳定主键未由服务端分配（红灯） |
| `TestIntegrationV2ReproImplicitDefaultSharedBound` | FAIL | FAIL | `route.final` 未设且删除默认 `direct` 后，首个出站为独占绑定 `out-IV2DEF-001`；未受管 `iv2-loose` 地址解析落到该独占出口（reason=final），隐式默认共享未拦截（红灯） |
| `TestIntegrationV3UsageLegacyResetGrowthOldColumns` | PASS | PASS | 旧值 `70/80 + 30/40 → total 100/120 base 70/80`；旧列污染 555/666/777/888/999 不覆盖；前端重置信号 → base=total、cycle=1；`+7` → up=7/totalUp=100；旧列未被写回 |
| `TestIntegrationV3StatsCommitFailureRetryIdentity` | PASS | PASS | 注入 commit 失败返回错误且用量/stats 不落库、pending 按稳定 ID 保留；期间改名 alice、删除并同名重建 bob、新增 charlie；重试后 alice=139（130+9），新 bob 仅 11，旧 bob 无行，charlie=13，管理/订阅投影一致 |
| `TestIntegrationV2V3BackupRestoreBindingsUsage` | PASS | PASS | `.suibak` 排除 `stats` 后 manifest 仍含 `client_egress_bindings=2`、`client_usage>=3`；恢复后绑定/用量（total 107/base 100/cycle 1）/有效受管路由/地址投影/序列全部恢复 |
| `go test ./sub -run TestV1Integration` | PASS | PASS | 原 V1 三个用例保持不变，双库通过 |
| `go test ./sub -run TestIntegrationV3SubscriptionUsageCoherence` | PASS（基线旧行为） | PASS（基线旧行为） | 原测试在 8b89dd5 上通过：旧实现把用量纳入渲染键，纯用量变化时发生重渲染；该断言与 08 合同不符，待订阅适配合入后改为热请求 Hits 增加且 Renders 不增加（正文/Header 不变且不含用量，管理/组/个人投影与视图 online_at 更新） |
| `go test ./sub -count=1`（订阅整包） | FAIL | FAIL | 仅旧断言 `TestSubscriptionBatchMatrixOnBothBackends` 失败：10/100/1000 组冷 SQL 实际 `8/8/14`（个人 7），旧 `+5` 增长断言失败；其余现有用例与本轮新增 V1/V3 用例通过 |

### 结论与下一步

1. V2 独立复现确认「`new` 带 ID 劫持既有客户/绑定/用量」「`new` 带显式主键落库」「隐式默认（无 final 时首出站为独占绑定）泄漏」三项真实红灯，已保留用例与证据，待 data 返修；不弱化断言。
2. V3 服务端旧值/重置/增长/失败重试/提交错误/旧列不覆盖/备份恢复均双库通过；订阅基线同步保留，待精确订阅适配后按合同修正自身用例断言并复验订阅整包。
3. 未测：真实公网出口/真实协议外联、5 万/10 万规模、Linux 安装/升级、前端构建、sessions 身份采集与持久重放；候选未放行，未合 main、未推送/发布/打标签。

## 订阅终点 53d9c7c 合入复验（c9f2ba1）

- 先提交基线 `eb93f8408d73dbd687270fb01ea9c0e5196ecb81`（从 8b89dd5 起独立 V2/V3 用例与基线记录，保留三项 V2 红灯与旧行为日志），确认工作区干净且无其他合并后，只按精确 SHA `git merge --no-ff --no-edit 53d9c7cf3febcd5f4db0a803dd0cdc36ea2022f9`；父链 `35b5fae → 8594aca → 91caf81 → 53d9c7c` 已核验：`35b5fae` 是 `857df74` 与 `77e5b11` 的合并，相比 `8b89dd5` 仅缺 `docs/100k-integration.md`、`docs/100k-progress.md` 与 `sub/integration_02a_projection_test.go`（合入后均保留）；`35b5fae..53d9c7c` 仅订阅写区/测试/`docs/100k-subs.md`，无 `35ecba9`、sessions、dbadmin。合并提交 `c9f2ba16fa0c8b42df78c393595d38ffe6b75c07`。
- 测试契约修正（仅改自己新增的 `sub/integration_02c_usage_test.go`，未改 V1 原用例/他人测试/生产代码）：只变用量时不再要求重渲染，改为热请求 Hits 增加且 Renders 不增加，正文/Header 不变且不含流量；管理/组/个人实时投影与未缓存视图 `online_at` 更新；并保留真实依赖变化首请求重渲染与撤权首请求失败断言。实测两库一致：旧值变化 `hits 0→2 renders 2→2`、增长 `hits 2→4 renders 4→4`；日志 `tmp/v1-evidence/v3_sub_baseline.log`（旧基线）与 `v3_sub_after53d9c7c.log`（修正后）。
- 隔离 SQLite + 私有 Unix socket PG17（禁 TCP）复验：
  - `SUI_TEST_PG_DSN=... go test ./sub -count=1 -v` → **PASS（两库整包）**，含 V1 三用例、V3 独立用量用例、`TestSubscription02CUsageProjectionCacheAndInvalidation`、`TestSubscription02CGroupColdHotSQLAndUsageOnBothBackends`、`TestSubscriptionExpiryAvailabilityOnBothBackends`、`TestSubscriptionHotCacheCrossesExpiryAndRenewalOnBothBackends`、`TestSubscriptionBatchMatrixOnBothBackends` 全部通过；10/100/1000 组冷/热 SQL 实际 `8/8/14`（两库相同），个人 `7`；正文/透传协议无用量展示。日志 `tmp/v1-evidence/v2v3_sub_full_after53d9c7c.log`。
  - `go test -race ./sub -run 'TestV1Integration|TestIntegrationV3|TestSubscription02CUsageProjectionCacheAndInvalidation|TestSubscriptionExpiryAvailabilityOnBothBackends' -count=1` → PASS；日志 `v2v3_sub_race_after53d9c7c.log`。
  - 服务端 `TestIntegrationV2*`/`TestIntegrationV3*`：正向用例与 V3 用例两库 PASS；三个 V2 红灯复现仍 FAIL（见下节，data 尚未合入返修）；日志 `v2v3_service_after53d9c7c.log`。
  - 相关既有定向用例（非全仓）：`go test ./service -run 'TestImportBindings|TestImportBindingConflict|TestBinding|TestExplicitOutbound|TestConfigSaveRejects|TestUsageProjection|TestStatsStableID|TestUsageConcurrent|TestDepleteUses|TestStatsRetry|TestClientInboundOccurrencesAreOrderedAndProjected' -count=1` 双库 PASS；`go test ./database -run 'TestOldSampleUpgradeTwicePreservesMembershipAndOrder|TestBackupRestoreCompositeMembershipAcross500|TestEgress|TestClientUsage|TestOldSample' -count=1` 双库 PASS。
- 当前 c9f2ba1 仍非最终通过：V2 三项红灯（new 携已有 ID 劫持、new 显式主键落库、删除 direct 后隐式默认落到独占绑定）未修复，等待 data 返修候选合并；sessions/dbadmin/02D 尚未引入；不标验收、不合 main、不推送/发布。

## V2 三项返修候选 2a298d1 合入（当前联合候选，不自动放行）

- 合入前工作区干净，`HEAD=189ae2f3d002a90cb87d89b3cfcce897713e5187`（是 `c9f2ba1` 后代，仅 `docs/100k-integration.md`、`docs/100k-progress.md`、`sub/integration_02c_usage_test.go` 增量）。按精确 SHA `git merge --no-ff --no-edit 2a298d1aa11cb2d8c21590817a15eaa1832be9d5`；链 `77e5b11 → 35ecba9（02D 初版）→ 266d44d → a192adb → 2a5c28f → b981e2b → b0fec64 → 2a298d1` 逐父核验通过，无授权外 data SHA、sessions、dbadmin；合并提交 `c509cbb3d12eed79b612955939743bb4e6c4ea47`。02D 仅按新授权引入并做隔离临时库基础复验，**35ecba9 仍在安全返修，不等于迁移验收通过**；未接管理入口、未在非临时库执行迁移。

### V2 三项红灯修复前后实际值（两库一致）

| 缺陷复现 | 上次基线（eb93f84/8b89dd5）实际值 | 本候选实际值 |
|---|---|---|
| `TestIntegrationV2ReproNewWithExistingIDBypass` | FAIL：`new` 带已有 id=1 被接受，原客户名 `IV2ID-001`→`iv2-id-hijack`，原 binding outbound=2 保留，原 usage total_up=50 保留 | PASS：`new` 携带非零 id 被拒绝（`new client must not carry an id; use edit to change an existing client`），原客户名/config/绑定/用量不变 |
| `TestIntegrationV2ReproNewWithExplicitUnusedID` | FAIL：`new` 带未用 id=90001 被接受并落库 id=90001 | PASS：拒绝非零 id，无 id=90001/name 行落库；客户主键保持服务端分配 |
| `TestIntegrationV2ReproImplicitDefaultSharedBound` | FAIL：无 `route.final` 删除 `direct` 后，未受管 `iv2-loose` 落到独占绑定 `out-IV2DEF-001`（reason=final） | PASS：删除 `direct` 被隐式默认守卫拒绝（`validateNoBoundImplicitDefaultAfterChange`），无共享泄漏，原出站/绑定不变 |

### 复验结果（隔离 SQLite + 私有 Unix socket PG17 禁 TCP）

- `go test ./service -run 'TestIntegrationV2|TestIntegrationV3' -count=1 -v`：两库全部 PASS（V2 生命周期+真实回环核心路由、地址页 SQL、三项返修、V3 用量/重试、备份恢复），日志 `tmp/v1-evidence/v2_candidate_service.log`。50 受管绑定页 SQL=1（10 人=1）；混合页 SQL=8，条件用户保持 `split` 候选。真实回环 mock 出口两次核心小样：修复后仍 A→`EXIT-A`、B→`EXIT-B`，ReplaceServers 后 A→`EXIT-A`、B→`EXIT-C`，未受管共享 final→`DIRECT-ECHO`，reject 无数据。
- `go test ./sub -count=1 -v`：两库整包 PASS（V1 旧库/顺序回归、V3 独立用量、订阅 02C/有效期/续期/旋转撤权/缓存/视图等），日志 `tmp/v1-evidence/v2_candidate_sub_full.log`；10/100/1000 组冷/热 SQL `8/8/14`、个人 `7`。
- `go test -race ./service -run 'TestBindingRenameReplaceDeleteAndManualPreservation|TestConfigSaveRejectsManagedRuleChangesAndSharedOutbound|TestIntegrationV2' -count=1 -v`：两库 PASS、无 DATA RACE，日志 `tmp/v1-evidence/v2_candidate_service_race.log`；V2 页 SQL=1/混合=8，未出现 maintenance SQL 干扰。
- 相关既有定向（非全仓）：`go test ./service -run 'TestImportBindings|TestImportBindingConflict|TestBinding|TestExplicitOutbound|TestConfigSaveRejects|TestUsageProjection|TestStatsStableID|TestUsageConcurrent|TestDepleteUses|TestStatsRetry|TestClientInboundOccurrencesAreOrderedAndProjected' -count=1` 双库 PASS；`go test ./database` 的旧库升级/复合键恢复/EgressBinding 迁移/共享 final 预检/用量回填用例 PASS（日志 `v2_candidate_database_remaining.log`）。
- **新增失败（保留证据，退回 data）**：`go test ./database -run 'Test...Egress...'` 中既有 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes` 在 SQLite/PG 均 FAIL：`only renamed alice should be bound, got []`（`egress_binding_test.go:191`）。原因是 2a298d1 预检在 `route.final` 未设时把 DB 首个出站 `out-alice` 判为隐式共享默认并抑制绑定；属于待 data 修补的“缺省 final 下首项顺序/预检语义”范围，未改测试/生产代码。日志 `tmp/v1-evidence/v2_candidate_database_existing.log`。
- 02D 隔离临时库复验全部 PASS：`cmd` CLI preflight/confirm/replay；`database` 迁移 Old SQLite→SQLite/PG、双向 round-trip、备份排除 stats、损坏输入/中断回滚、PG 中断目标可用、01F 晚失败序列回滚；日志 `tmp/v1-evidence/v2_candidate_02d_isolated.log`。未做管理入口或真实库迁移验收，35ecba9 安全返修未完成。
- 当前候选 bundle（完整分支引用）保存于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v2-candidate-<最终短SHA>/`，含 `s-ui-custom.bundle`、`VERIFY.txt`（`git bundle verify`/`list-heads`/SHA256）与克隆校验。
- 遗留/未测：上述新增 database 旧预检失败与 data 已知待补“缺省 final 下首项顺序、无 route、干跑/实际一致性”；06A 未接入；sessions/dbadmin/02D 管理入口不在本候选；真实公网/协议外联、5 万/10 万规模、Linux 安装升级、前端构建、全仓 `go test ./...` 未做；不自动放行，未合 main/未推送/未发布/未打标签。

## V2 收口候选 dd4844e 合入与最终联测（e0eb580 之后文档终点）

- 起点干净 `HEAD=2d0a741544932c08cb08d5b5d9d3ecae186cc080`；核对 `dd4844e5e6708e6a3ea90913369424377fefb391` 直父为 `2a298d1aa11cb2d8c21590817a15eaa1832be9d5`、单提交范围 8 文件且与集成独占写区无交集，按精确 SHA `git merge --no-ff --no-edit dd4844e...` 得合并提交 `b15802d9e5ceeefd08ea1a0ba1074675e9119bc2`；未跟随分支、未合其他 data/sessions/dbadmin/main。
- **原失败复现与夹具修正**：在 2d0a741 原样复跑与合入 dd4844e 后（b15802d）双库均同样 FAIL：`database/egress_binding_test.go:191 only renamed alice should be bound, got []`（日志 `tmp/v1-evidence/v2_final_original_failure.log`、`v2_final_after_dd_failure.log`）。按规划定位为夹具漏写显式 `route.final`：基线 `database/data_migration_02a_test.go` 样本 final=direct（out-alice id=20，direct id=21），本用例重写路由时省略 final 使首项 out-alice 成为未受管默认出口，与“alice 仍独占绑定”正例期望矛盾。仅在 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes` 正例重写路由恢复 `"final":"direct"`（不改期望值、不跳过、不改冲突清单/出站顺序、不改生产代码）并在 `bafd6664b39fbfcf67c0adf9fa70926c7be8b5a4` 单独提交；修正后双库 PASS（`v2_final_fixed_fixture.log`）。反例 `TestEgressBindingPreflightRejectsImplicitDefaultOutbound`（缺 final 不得绑定、`outbound_shared`、手工规则保留）完整保留并双库 PASS。
- 追加独立验证（仅本树 `service/integration_02b_egress_test.go`，提交 `e0eb5801b5dce16fb08c8d291c90a3d6e0f287a4`）：`TestIntegrationV2DeterministicDefaultAfterOutboundUpdate` 在双库验证真实编辑首项出站（PG 产生新 tuple）后，最低 id 出站仍为首项，未受管默认解析、`OutboundService.GetAll`、`OutboundAddressService` 地址与 `GetConfig` 有效出站顺序/端口一致；双库 PASS（`v2_final_order_update.log`）。
- 全量/定向复验（临时 SQLite + 私有 Unix socket PG17 禁 TCP，两库均实际执行）：
  - `go test ./database -count=1 -v`：**整包 PASS**，仅门控 `TestDataScaleSynthetic` SKIP；含旧样本升级两次、复合键 >500 恢复、EgressBinding 迁移与歧义正例（修正后）、隐式默认反例、显式共享 final/前置拒绝、02D 双库迁移基础/排除 stats/损坏中断回滚/01F 序列回滚、用量回填；日志 `v2_final_database_full.log`。
  - `go test ./service -run '<V1-V3 联测 + 02B/02C 定向 + dd4844e 新增默认出口/空 route/dry-run 与真实一致/异常批次/null 元素>' -count=1 -v`：**全部 PASS（两库）**，含真实回环核心路由两次小样、替换 B 地址后 A/B 路由、10/50 绑定页 SQL=1 与混合页 SQL=8 保留 split、排除 stats 同库恢复、V3 旧值重置/+7/+9 与失败重试、空 route/缺 final 拒绝、dry-run 与真实一致拒绝、addbulk/editbulk null 元素整批失败；日志 `v2_final_service_matrix.log`。
  - `go test ./sub -count=1 -v`：**整包 PASS（两库）**，含 V1 旧库/顺序回归、V3 用量缓存契约（只变用量 Hits 增/Renders 不变、正文/Header 无流量、视图 online_at 与投影更新）、订阅 02C/有效期/续期/授权/缓存/视图；10/100/1000 组 SQL `8/8/14`、个人 `7`；日志 `v2_final_sub_full.log`。
  - `go build ./...`、`go vet ./database ./service ./sub ./cmd`、`git diff --check` 全部通过（`v2_final_build.log`）。
- 最终完整候选分支 bundle 位于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v2-final-<最终短SHA>/`，含 `refs/heads/beacon8/sui100k-integration` 引用最终提交、`git bundle verify`、`list-heads`、SHA256 与克隆完整历史核验；工作区干净。
- 范围/未测：本轮主检查点 02B/02C DB 端及订阅已复验；不放行 06A、02D 安全（35ecba9 返修）或 dbadmin；02D 仅隔离临时库基础测试通过，未接管理入口、未在真实库迁移；真实公网/协议外联、5 万/10 万规模、Linux 安装升级、前端构建、全仓测试未做；未合 main、未推送、未发布、未打标签。

## V3（02C 数据端 + 06A 核心采集 + 09 索引）联测

- 起点干净 `HEAD=4f0bd8d28a59fc9ab2cebdd6e198f8b8db14b3b1`；核对目标 `6998f0acaa006e916389bc0e4c1197e62f710aac` 直父 `a7cff64`，链 `150d530 → a44dea2（合 c0d4043）→ ab0ae69 → 8a07ce0 → a3c3612 → 74e1e43 → 4ecf240 → 0331ee1 → a7cff64 → 6998f0a`，相对 V1 仅 `core/`、`service/dynamic_limit.go` 及测试、`service/session_index*`、`docs/100k-sessions.md`，与当前 V2 写区无交集；按精确 SHA `git merge --no-ff --no-edit 6998f0a` 无冲突得合并提交 `0ed3fd5457e7226c55ad31f1f863185b1f1e912f`；未合其他 data/dbadmin/api/ui/main 或跟随分支。
- 新增独立跨层测试 `service/integration_06a_identity_test.go`（提交 `1df4aa5`；未改生产代码、原测试、未加持久队列）：实际 DB 稳定 ID 与 `GetConfig` 有效配置，测试内仅显式 `Core.SetClientIdentities` 交接身份（`legacy` 故意漏配以产生真实认证但未标识流量），VLESS TCP 回环 + 本机按行回显（上下行字节不等：请求 3/响应 4）实测真实核心；批次在真实 DB 事务内调用 `ApplyClientUsageDelta`（`TrafficBatch.SampledAt` 毫秒按既有 `online_at` 秒单位换算 `/1000`，属 06B 接缝注意点），提交成功后才 `AckTrafficBatch`。此测试为手动接缝验证，**不代表 05/06B 生产接线已完成**。
- 双库（隔离 SQLite + 私有 Unix socket PG17 禁 TCP）结果：
  - `TestIntegrationV306AIdentityBatchAccounting` 两库 PASS：只读 runtime/UserSessions/speed 查询不清计数；batch1（alice/B 各 3/4，legacy 未标识 3/4）故意回滚后 DB 不增、pending 未 ACK、同 Instance/ID/payload 重读完全一致；提交并 ACK 后改名 alice→alice-renamed 保持 ID A，旧会话仍记 A/alice（3/4）、新会话记 A/alice-renamed（3/4），按 ID 合计 6/8，DB 累计 9/12；删除 A 同名新建 A2 后，旧 A 会话继续 6/8、新 A2 记 6/8、bob 3/4、legacy 3/4 仍仅 Unmanaged；新字节到达期间 pending 不变、提交 ACK 后重复 ACK 返回 false；batch4 只含新字节（已删 A 3/4、A2 3/4），A2 最终 9/12，已删 A 无孤儿、`client_usage` 无孤儿行、legacy 同名 DB 客户用量保持 0、旧 `clients.up/down/total` 保持 0、同重建面板 runtime 只显示 A2 3/4（排除旧 A 同名流量）。
  - `TestIntegrationV306ALegacySaveStatsIndependentTracker` 两库 PASS：独立核心/tracker 上旧 `StatsService.SaveStats` 消费 s1（3/4），空调用幂等；切批后 `ReadTrafficBatch` 只含新 s2（3/4）、未重投旧窗口；批模式下 `SaveStats/GetStats` 为空且不消费 pending；s3 下一批仅 3/4，DB 最终 9/12，旧新消费者不共吃同一窗口。
  - 目标回归（两库）：service 定向（V1–V3 联测、02C 重试/重置、09 SessionIndexService、动态限速、V2 路由/地址页/恢复）PASS（`v3_service_targeted.log`）；core 定向（VLESS TCP/smux 真实身份、06A 守恒/切换/面板隔离、tracker 09 查询）PASS（`v3_core_targeted.log`）；`core/usersession` PASS；`sub` 整包 PASS（02C 订阅/有效期/续期/授权/缓存/视图，`v3_sub_full.log`）。
  - 定向 `-race`：service（V3 新用例、SessionIndexService、DynamicLimit/ApplyChangedRates、V2 路由、V3 用量）、core（VLESS TCP/smux、06A 守恒/切换/面板隔离）、core/usersession 均 PASS 无 DATA RACE（`v3_service_race.log`、`v3_core_race.log`、`v3_usersession_race.log`）；`go build ./...`、`go vet ./service ./core/... ./sub ./database ./cmd`、`git diff --check` PASS（`v3_build.log`、`v3_vet.log`）。
- 明确未覆盖/待接线：05 生产核心启动/授权保存仍不会自动同步 `SetClientIdentities`（本轮仅测试显式调用）；06B `service/stats.go.SaveStats` 仍走旧 `GetStats`，未持久化批次身份/去重/ACK 账本；无持久队列，核心重启/崩溃窗口内未确认字节会丢；09 连接/IP/限速仍按认证名索引，动态限速按名订阅，按页 API/前端接线未做；其他协议实网握手未逐一跑；真实外联、5 万/10 万规模、Linux 安装升级、前端构建、全仓测试未做；不放行 06A 生产启用、02D 安全或 dbadmin。当前候选完整分支 bundle 保存于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v3-06a-<最终短SHA>/`（分支引用、`git bundle verify`/`list-heads`、SHA256、克隆核验）。

## V4（02D + 03D 实际接线）联测

- 起点干净 `HEAD=2bbcff85dec2bc9e6fe3c7afa9fb2af445648760`；核对目标 `73e5e85c6fd5c14ed6977de634b79bb6a2918282` 直父 `702b006`、共同祖先 `dd4844e`、父链 `81b377a（两父 9da9b84 + 1517644）→ b3ad28a → 135a72e → 3e75789 → be9bd70 → a3e71e8 → 702b006 → 73e5e85`，两侧相对祖先改动路径无交集；按精确 SHA `git merge --no-ff --no-edit 73e5e85...` 无冲突得合并提交 `e3569c4b79f1244da3a2f2ae068fa0e5f35483e0`，合并后双亲正确且继承 V2 夹具修复 `database/egress_binding_test.go` 的显式 `final=direct` 仍在。
- 仅新增 `service/integration_02d_migration_test.go`（未改生产/原测试/前端/schema/其他写区）。新增独立跨层样本：真实 Save/Import/旋转订阅 token/手工出站/显式 final+手工规则/真实 usage 生命周期（alice total 107/53、base 100/50、online 1700000200、cycle 1；导入 A 11/13/online 1700000300）、3 条历史 stats、合成 API Token、管理员/TLS/settings secret、非排序关系 `[12,10,11]` 配旧 JSON 残留 `[11]`、禁用入站 11、外链 ext1/ext2 与残留旧本地链接、导入独占绑定组及成员。
- 双库隔离（临时 SQLite + 私有 Unix socket PG17 禁 TCP、`SUI_DB_ENV_FILE` 不存在路径、umask 077）实测：
  - `TestIntegrationV402DMigrationCrossLayer` 四子场景全部 PASS：SQLite→空 PG 与 PG→独立 SQLite，各跑 includeHistory=true/false。预检返回安全 DTO（无路径/DSN/confirmToken；snapshot 不追平/不自动切换；exclude 分支 Excluded=[stats]）；确认前目标为空（SQLite 文件不存在 / PG public 0 表）；预检后源端新增客户、改 alice desc、usage +1/+1、加第 4 条 stats，确认后目标仍为预检时点（4 客户、alice desc=preflight-desc、usage 107/53、stats 3/0），源端保持 5 客户/新 desc/108/54/4 stats 且活跃 env 与 `database.GetDB()` 未切换；一次性确认/取消拒绝且迁移工作目录清空。
  - 目标实际内容经三路核对（非只看 Verified）：原始表逐项比对（客户 ID/凭据/旧 JSON、关系表位置、inbound/TLS、outbound/binding、settings secret/config、管理员密码与合成 Token、group/member 密文与短码）；显式 db 生产读取（`LoadClientInboundIDsProjection` [12,10,11]、`LoadClientInboundProjection` 仅启用 [12,10]、`LoadSubscriptionClientProjection` 投影 usage 与入站、`LoadSubscriptionGroupBatch`/`LoadSubscriptionMemberBatch`、`SubscriptionLinksForClient` 本地 c/a 有序 + 外链 ext1/ext2 保留且无 b.example/stale）；独立子进程重开目标（SQLite 复制或 PG 目标 DSN，`database.InitDB` 后走生产全局读路径 `ClientService.Get`、`ConfigService.GetConfig`、`OutboundAddressService`、组/个人访问与批量投影）核对绑定/手工规则/final direct、未受管 split 候选 [manual-exit direct]、导入链接含 import-ext、stats 包含/排除、禁用入站排除、旧名字/旧 JSON 不冒充权威；随后在目标探测新客户/入站/组 ID 均大于预检最大 ID（序列推进）。
  - `./database` 整包（umask 077 + PG DSN）PASS：V2 正例 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes` SQLite/Postgres 均 PASS；仅门控 `TestDataScaleSynthetic` SKIP（日志 `tmp/v1-evidence/v4_database_full.log`）。
  - `./service` 整包双库 PASS（含 V4 新用例、既有 busy 保留预览、取消/重复/过期、执行失败保守提示与不泄露、同库恢复预览、备份根/轮换/孤儿清理/进程锁、V1–V3 联测）；日志 `v4_service_full.log`、定向 `v4_service_targeted_v.log`。
  - `./api` 整包与定向 SQLite e2e PASS（含 DatabaseAdmin API/Token 流程、同名管理员重建拒绝、执行错误脱敏、同库恢复预览替换拒绝、busy/取消/上传、restore/backup 流程）；日志 `v4_api_full.log`、`v4_api_targeted_v.log`。API 测试为 SQLite 夹具，**PG Token HTTP 仍待下一轮**（已知 `service/user.go:LoadTokens` PG `==` 与 `service/client.go:GetAll` 反引号由 api 树 `d735230` 修复，未授权合入，本轮未注入内存 Token 假绿）。
  - `./cmd` 整包与定向 PASS（CLI backup/restore/dbmigrate 锁、busy 不建库、确认期文件变更拒绝、取消）；日志 `v4_cmd_full.log`、`v4_cmd_targeted_v.log`；`./sub` 整包双库 PASS（`v4_sub_full.log`）；`./cronjob` 无测试文件（不报成实测，`v4_cronjob.log`）。
  - V1–V3 原接缝定向 PASS（service V2 真实回环路由、V3 用量、V3 06A；sub V1 旧库/投影、V3 用量缓存契约；`v4_v1v3_service_seams.log`、`v4_v1v3_sub_seams.log`）；定向 `-race` service（V4 迁移/管理、维护锁、孤儿清理、动态等）与 api（同库恢复预览拒绝、恢复锁、同名管理员）均 PASS（`v4_service_race.log`、`v4_api_race.log`）；`go build ./...`、`go vet`、`git diff --check` PASS（`v4_build.log`、`v4_vet.log`）。
- 未测/范围：PG Token HTTP、真实浏览器 Ego UI、Linux systemd/OpenRC 安装联调、10 万规模迁移实盘、前端重装/构建（本轮无前端改动）未做；不宣称 PG Token、浏览器、全项目或 main 验收；未合 main、未推送/发版/改版本。

## V5（03 schema 兼容 × 幂等表 × 历史备份联测）

- 起点干净 `HEAD=80d21ee7186722b68109c69cc03966f7ef4d6292`；核对目标 `d86e162` 父 `3d14626`，`c003d9b` 两父 `1517644 + 486b2c7`（`486b2c7` 父 `4f0bd8d`），随后 `0a1f6c0→8987fb4→577f429→8334b34→3d14626→d86e162`；`git merge-base --all` 恰为 `1517644` 与 `4f0bd8d` 两个最佳共同祖先；双方独有非合并提交路径交集为空；V2 `database/egress_binding_test.go` 两端 blob 均为 `e63078f50e67111ab1769acc43ef0820079bacfb`。按精确 SHA `git merge --no-ff --no-edit d86e162` 得合并提交 `5741155a3ea80c7966661cc7bcf4865d5e3b6328`；相对 V4 仅变化指定 10 文件且 blob 与 d86e162 逐一相同，V1–V4 测试与 dbadmin 生产代码未变。
- 证据与夹具：`backups/s-ui-custom-schema-review-d86e162/s-ui-custom.bundle` 验证通过（HEAD d86e162，SHA256 `444f7a...` 与 BUNDLE-VERIFY 一致）；三份历史夹具 SHA256 与 VERIFY.txt 一致后复制到本树私有 `tmp/v5-fixtures`（未提交，SUI_SCHEMA_FIXTURE_DIR 指向副本；原备份额外未写）。
- 先实跑旧用例（SUI_SCHEMA_FIXTURE_DIR=临时副本、PG17 私有 socket 禁 TCP、umask 077）：database 定向（TestSchemaCompat* 含 TestSchemaCompatPlannedFixtures、TestSuibak*、TestMigration*、TestClientIdempotency*、TestOldSample*、TestBackupRestore*）全部 PASS；api `TestRestore|TestBackupDownload|TestDatabaseAdmin` 全部 PASS；cmd `TestCLIRestore|TestDBMigrate` 全部 PASS；无新增红灯（规划旧红灯日志保留在 backups，未改原断言）。日志 `tmp/v1-evidence/v5_old_*.log`。
- 新增 `api/integration_03_schema_test.go`（提交 `e5e0476`）：真实 SQLite 临时环境，先验证未登录上传 401，再通过真实 `/api/login`（admin/admin cookie，未注入内存 Token）上传历史夹具：
  - `TestIntegrationV503HistoricalBackupHTTPRestore` 三分支（01f-16 全量、01f-16-no-stats 排除 stats、02d-19）PASS：预览展示历史原始布局（16/15/19 表、无 schemaLayout、exclude 显示 stats），确认并规范化后清单显示 `schemaLayout=s-ui-20`、20 表（排除 stats 分支为 19 表 + Excluded=[stats]）；锁忙时确认返回 busy 且预览保留，释放后确认成功且一次性；恢复前安全备份实际为 20 表当前布局并解码确认含旧目标 `actor_id=1/idem_key=api-stale-check` 幂等行；恢复后客户 42 凭据/外链、关系 `[12,10,11]` 与启用投影 `[12,10]`、手工 `auth_user fixture→out-fixture` 规则（无 binding）、用量 total117/223 base100/200 online1700000001 cycle0、inbound 11 停用、旧幂等清空、stats 包含替换/排除保留目标哨兵均核对；后续使用独立 DB 读取与重新真实登录验证重复确认被拒，不依赖旧 cookie。
  - `TestIntegrationV503AmbiguousLegacyFixtureHTTPPreviewRejected` PASS：真实受权 HTTP 上传无标识 19 表 + `excluded=["client_idempotencies"]` 被拒（错误含 indistinguishable），目标旧 `actor_id=1/idem_key=check-stale` 幂等行保持且不产生 pending restore。
  - API 仅 SQLite 实测；PG Token HTTP 仍待下一轮（已知 `LoadTokens` PG 比较与 `GetAll` 反引号问题由 api 树 `d735230` 修复，未合入、未注入内存 Token）。日志 `tmp/v1-evidence/v5_api_new.log`。
- 新增 `service/integration_03_schema_test.go`（提交 `d5f8b20`）：复用 V4 业务样本并加入真实有效主体 3 条 `client_idempotencies`（同 actor 两键、不同 actor 同键、联合唯一重复拒绝）；`TestIntegrationV503IdempotencyBackupAndMigration` 双库 PASS：`BackupNow(true/false)` 当前 20 表备份 manifest=20 表/19 表+Excluded stats 且 payload 含 3 条幂等行；面板迁移三分支（快照含历史、快照排除历史、受管备份排除历史）在 SQLite 源→空 PG 与 PG 源→独立 SQLite 均成功；目标经 V4 状态核验并逐项核对幂等 ID/actor/key/hash/kind/result/created_at、联合唯一重复失败不改原行、同 key 不同 actor 允许、幂等与客户序列推进，排除历史分支 stats=0 且用量保留。日志 `tmp/v1-evidence/v5_service_new.log`。
- 现有面板/CLI 风险复核（旧用例/整包实测通过）：预览到确认中途换包（DatabaseAdminMigrationTargetReplacedOccupiedOrSnapshotTampered、RestoreConfirmRejectsReplacedBackupAfterPreview、CLIRestoreRejectsFileChangedDuringConfirmation）、锁忙（DatabaseAdminRestoreConfirmHonorsOperationLock、DatabaseAdminMigrationExpiryBusyAndFailureKeepSource、CLIRestoreBusyDoesNotInitializeOrModifyDatabase、DatabaseOperationLock*、定时备份跳过）、一次性/重复/取消/过期（ConcurrentConfirmOnlyOnce、UploadRestrictionsAndCancel、RestorePreviewExpiresWithoutNewRequests、CLI dbmigrate replay）、定时备份与安全副本/轮换（ScheduledBackup*、ManagedBackup*、SuibakLateFailureRollsBackSequences、MigrationTargetChangeDuringApplyAndSafetyBackups、MigrationPGLockedSafetyAndUncertainOutcome）。
- **TOCTOU 已测/未测区间**：已测内层 `database.TestSchemaCompatRestoreTOCTOUAfterValidation`（`RestoreBeforeOpenHook` 在 RestoreBackup 自身 Inspect 后替换同布局同行数合法包 B 或改写 payload，仍拒绝，目标 marker/旧幂等/序列不变——只证明 RestoreBackup 内部防替换）；API 外层 `TestRestoreConfirmRejectsReplacedBackupAfterPreview` 覆盖预览后、确认前替换（`revalidatePendingRestore`）；CLI `TestCLIRestoreRejectsFileChangedDuringConfirmation` 覆盖确认期间替换。**未测缺口**：`api/restore.go:259` 与 `cmd/restore.go:107` 当前把路径传给 `RestoreBackup`，最后一次外层校验到内层首次 Inspect 之间的窗口没有现成同步 hook；不通过 sleep 碰运气、不越界加生产 hook，也未改生产；保留交原负责人后续单独修复（如传入确认 manifest/fd），不能据现有测试宣称整个链路无窗口。
- 全量隔离验证（umask 077、临时 SQLite、PG17 私有 socket 禁 TCP、SUI_DB_ENV_FILE 不存在临时路径、SUI_SCHEMA_FIXTURE_DIR 指向本树副本）：`go test ./database -count=1 -v` PASS（仅门控 `TestDataScaleSynthetic` SKIP；含 TestSchemaCompatPlannedFixtures 三历史包+歧义拒绝+PG 迁移）；`./service ./sub` 整包双库 PASS；`./api` 整包 SQLite PASS；`./cmd/...` 整包 PASS（cmd、cmd/migration）；`./cronjob` 无测试文件；定向 `-race` database（schema compat/TOCTOU/suibak/idempotency）、api、service 均 PASS；`go build ./...`、`go vet`、`git diff --check` PASS。日志 `v5_database_full.log`、`v5_service_full.log`、`v5_sub_full.log`、`v5_api_full.log`、`v5_cmd_full.log`、`v5_cronjob.log`、`v5_*_race.log`、`v5_build.log`、`v5_vet.log`。
- 未测/范围：API 仅 SQLite（PG Token HTTP 待下一轮）；真实浏览器/前端、Linux 系统服务联调、10 万规模未跑；外层 TOCTOU 窗口待后续修复；不宣称 API/05/06B/发行或 main 验收；未合 main、未推送、未发布、未改版本。完整分支 bundle 保存于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v5-<最终短SHA>/`（verify/list-heads/SHA256 见 VERIFY.txt）。

## V5.1 确认清单绑定恢复执行与 s-ui-20 夹具

- 合入：起点 `8cbc94db02a09fec542667677f42e8f3c1c87ed8` 干净；核验后按精确 SHA `git merge --no-ff --no-edit 58d65f5c1ebd7d96649f049771f05a5915717583` 得 `9795aa3a6a5786c7bb45f964cd6eca3681186e2c`；合后双亲 `8cbc94d+58d65f5`，树 `cd504e050de4c54d1fc62c64c240ee116eeead8d` 与目标 58d65f5 一致；仅授权 8 文件，无其他分支/SHA。
- 验证结果：旧 V5/确认/备份/CLI 用例与新增 19→16 外层换包拒绝用例通过；双库 `./database`、`./service ./sub` 整包 PASS（仅门控规模/合成 SKIP），SQLite `./api`、`./cmd` 整包 PASS；定向 `-race`（database 双库确认/TOCTOU/序列回滚、api、cmd）与 `go build ./...`、`go vet ./...`、`git diff --check` PASS。日志 `tmp/v1-evidence/v51_database_pg.log`、`v51_service_sub_pg.log`、`v51_api_sqlite.log`、`v51_cmd_sqlite.log`、`v51_*_race.log`、`v51_new_confirm_test.log`、`v51_build.log`、`v51_vet.log`、`v51_diffcheck.log`。
- 夹具：新目录 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-schema-fixtures-v5/`（0700/0600，未提交，未动旧夹具/schema），由本树精确 CLI（9795aa3）基于校验后的 `02d-19`（105aafe5...）生成并 CLI 再恢复验证：`s-ui-20-full.suibak` `dafb7b182aac2e3baf2bf5626464303a32d6c764014759d63082b82ab258b77a`、`s-ui-20-no-stats.suibak` `870af73092d255d0b1e7241168101420bff8d9812fe5efefb799de94b7978932`；`VERIFY.txt` 仅两条摘要，来源/步骤/可核对值在 `README.md`。
- 未测/遗留：API 仅 SQLite，PG Token HTTP 未合且未验证；浏览器/前端、Linux 系统服务、10 万规模、恢复选择/缓存/核心 reload 接线、05/06B/09/UI/发行/main 均未做；不宣称 API/05/06B/发行或 main 验收；未合 main、未推送、未发布、未改版本。完整分支 bundle 见 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v51-<最终短SHA>/`。

## V6 客户接缝（API 0cf238a + UI 5c44f40）

- 合入顺序与核验：起点 `516d823` 干净；API `0cf238a7...` 唯一共同祖先 `486b2c78...`，链 `ea8d295→2e4802c→9c8758f→0c8a2ec→0cf238a`，28 文件，交集仅两 handler，自动合并得 `326e890891ebb8cec6610db97c9e2377597d4517`，双方数据库管理分支/精确豁免/客户路由均保留、其余 26 blob 与目标一致；合后先跑 Cookie/Token 路由与 V5.1 原测试（`v6_pre_step2_api_routes_pg.log`）PASS。再合 UI `5c44f409...`：唯一共同祖先 `4f0bd8d2...`，链 `aecbd56→dd65de9→5531b59→37c7d4a→27c713a→5c44f40`，36 文件，交集仅三语 locale，自动合并得 `b388bbb111b0c69dc7ad73fdfc5c72f4d1ab1909`，`ui.dbAdmin` 与客户/导出键均保留，其余非 locale blob 与目标一致；未合 05/09/06B/21 表。
- 新增 `api/integration_04_clients_test.go`：提交 `86839a27a6c6f76d40b7ef02eecf83471dbff78c` 为三组双库接缝绿灯（路由/鉴权含真实 Cookie 与真实建库 Token→ReloadTokens、数据库管理读与同后端预览、匿名/无效/过期/撤销 Token 拒绝；真实写入缺省/显式零值 false、关系顺序、跨页冻结减排除、幂等重放/冲突、同秒 revision、未接 09 依赖不可用；02A/02C/订阅样本的 `clients/export` limit=2 三页、预览 1↔2、末页/历史页重读、空链接、动态 local 顺序、排除与失效、UI 字段对照）；提交 `cb4aaa0f4400fb0772dbd067abcc2e0d7a904b37` 单独记录恢复冻结选集缺口红灯。
- 恢复缺口（保留阻塞）：真实 HTTP 同库成功恢复（SQLite+PG 均复现）后，恢复前选择新建导出与原续页 cursor 仍 HTTP 200 成功（`total=3 ids=[1]` 与 `total=3 ids=[2]`），因 `api/restore.go RestoreConfirm`、`cmd/restore.go restoreDb` 未调用 `service.InvalidateClientSelections()`；未手工清空全局选集假绿，红灯日志 `tmp/v1-evidence/v6_red_restore_selection_gap.log`，交原负责人接线。其余组合缺口：在途写隔离、旧 Save/import 名称锁、05 统一提交后应用、09 运行状态、备份切换缓存及核心 reload 均未接。
- 回归/race/前端：`./database ./service ./sub` 整包双库 PASS（仅门控规模 SKIP）；`./cmd/...` SQLite PASS；`./api` 用 `-skip '^TestIntegrationV604RestoreFrozenSelectionInvalidation$'` 通过（新增 3 组+原客户资源 4 组双库，其他 API 仅 SQLite）；红灯用例独立 FAIL；定向 `-race` api/service/database/sub 双库均 PASS；build/vet/diff PASS。前端未改锁文件，`npm ci` 一次（312 packages），`npm test` 39 files/364 tests PASS，`npm run build` PASS，定向三语/轮询/导出 5 files/32 tests PASS；未做真实浏览器/Ego Lite。日志 `tmp/v1-evidence/v6_*.log`。
- 本地双库启动/清理步骤已写入 `docs/100k-integration.md`（loopback 高位端口、隔离 DB 目录/私有 PG socket、仅按记录 PID 清理、不打印凭据）。未测：真实浏览器/Ego Lite、真实下载保存、Linux 服务联调、10 万规模实盘；不宣称 API 整包双库、UI 浏览器、05/06B/09/发行/main 验收；未合 main/未推送/未发布/未改版本。最终 bundle 见 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v6-<最终短SHA>/`。

## V6.1 三层合并（V6-A、21 表权威布局、07A 历史守恒）

- 层 1 V6-A `9f5ccc7cf643bda55f9435c591657956089feb34`：唯一祖先 `7b45011`，`9445e6b` 同树，目标树 `f4aa7590...`，9 文件无交集；合并提交 `a84e4c2a3399e5648791bc914a89222615840ba4`（双亲 `7b45011+9f5ccc7`），树与目标一致。原 `TestIntegrationV604RestoreFrozenSelectionInvalidation` 不改断言 SQLite/PG 转绿，旧 selection/cursor 按业务码拒绝非 401；四组 V6、V5/V5.1、V6-A fence/失效/导入/回滚/未知/重启失败通过（`v61_l1_api_v6a.log`、`v61_l1_v6a_faults.log`）。仅进程内 API 屏障，非完整切库。
- 层 2 21 表 `5bf5912c38859410f0da162c86b5ee95cb79ae29`：唯一祖先 `516d823`，双向 no-merges 无交集，data 侧 18 文件；合并提交 `02855eed6a58e9864c3ca90330c6fcdaa9bb9794`（双亲 `a84e4c2+5bf5912`），18 blob 与目标一致。未调断言先留旧布局红灯 `v61_l2_red_layout_assertions.log`（首个 Fatal 分别在 integration_04:503/504 与 restore_fence:544/545，未声称后续全触发）；独立测试提交 `34e83d7` 仅将三处当前布局 `s-ui-20/20` 改 `s-ui-21/21`。五包验证后复制 `tmp/v61-fixtures`；`TestTrafficCheckpointV5Fixtures`、权威 marker 重开、双库旧包/排除/歧义、真实 HTTP/CLI、迁移与回滚序列均 PASS（`v61_l2_database_targeted_pg.log`、`v61_l2_api_full_pg.log`、`v61_l2_cmd_full_sqlite.log`、`v61_l2_service_v5.log`）。
- 层 3 07A `43710b188a6951e3151167c706425d89ce9cbca9`：唯一祖先 `5bf5912`，双向无交集，data 侧 5 文件；合并提交 `10f228dc6e5fd02513351b5e6995334299da33ea`（双亲 `34e83d7+43710b1`），5 blob 一致。正常 SQLite 启动不扫历史、异常旧库/触发器/危险 collation/错误索引首次拒绝与回滚守恒、旧/新备份恢复后重开、PG 不走 SQLite 迁移均 PASS。
- 最终整包：database 双库 362 PASS（2 门控 SKIP：`TestDataScaleSynthetic`、`TestStatsStartupScaleMetrics` 未设 `SUI_STATS_SCALE_TEST=1`）；service 双库 481 PASS（5 门控规模 SKIP）；sub 双库 194 PASS；api 整包 139 PASS（V6/V6-A 双库，其余 SQLite）；cmd/... SQLite 73 PASS；定向 race database/api/service/sub 均 PASS；build/vet/diff PASS。未测/障碍：V6-B1 及后续身份缓存、迁移预览、CLI 跨进程、后台/核心停启未合；07A 大容量门控未重跑；真实浏览器/Ego、Linux 服务、10 万规模实盘、05/09/06B、main/版本/推送未做。日志 `v61_*`，完整分支 bundle `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v61-<最终短SHA>/`。

## V7 05+09 应用层合入（6c73c17）

- 合并：起点干净 `82cc012`（树 `078b9638...`）；目标 `6c73c176fe432b897fc6ed57cc875e9e902b4531`（树 `c48b01e2...`）；`merge-base --all` 唯一 `2bbcff85dec2bc9e6fe3c7afa9fb2af445648760`；双向 no-merges 文件集 integration 137/apply 67，交集仅 `service/client.go`。`git merge --no-ff --no-edit` 得 `829d5a13048b4989636eb03b31038765a77a233e`（双亲 `82cc012+6c73c17`），67 文件；66 apply-only blob 与目标一致，136 integration-only blob 与 parent1 一致；`service/client.go` 仅新增 `sync/atomic` import 及三个 `atomic.StoreInt64`（DepleteClients/ResetClients/ResetAllClientsTraffic），完整保留 V6.1 GetAll PG 列清单/去 errors/applyLegacyBulkEditPartial；diff --check PASS。
- 新增 `service/integration_05_apply_test.go`（提交 `87601ca`）：双库真实生产核心/本地 VLESS TCP+smux，经真实 `ConfigService.Save("clients","editbulk",...)` 集合分支验证重复 ID/显式 false→true、旧载体不能续开/旧流断/重新授权新连、无关用户 TCP/smux 原长流+原 mux 新流保留、02A 顺序 `[apply-in-2, apply-in]`/未选用户/未写字段/凭据/usage 保留、audit `clients/editbulk` 与状态 version/applied/pending0/LastUpdate；完整 SQL 记录 SQLite 31/PG 33 且见 `UPDATE clients SET`（不把旧 helper 2/2/10 当全 Save 成本）；缺失目标与 commit hook 故障整批回滚且版本/audit/LastUpdate/授权不变；另测 V6 PatchClient 与旧 CheckChanges/Save 并发屏障（4 轮、20s 有界、无 sleep、无伪造原子），双库 `-race` PASS。
- 测试隔离观察（仅报告，未改原测试/生产）：全 `./service`+PG 初次跑失败 `setupProductionApplyCore` 不启动核心，红日志 `v7_service_full_pg_first_pollution_fail.log`；根因是 `service/egress_binding_02b_test.go` 多个绑定用例在固定端口 21080 启动核心后未 Stop（SQLite 子测遗留导致 postgres 子测启动失败，全局 `lastStartFailTime` 进入 cooldown）；新测试入口 `v7ClearLeakedStartCooldown` 仅清理测试全局冷却，建议原负责人修夹具清理/改用随机端口。
- 最终结果：`./service` 双库整包 PASS 691（5 门控规模 SKIP）；`./api` 整包 PASS 139（V6/V6-A 双库，其余 SQLite）；`./sub ./database` PASS 556（2 门控 SKIP）；`./cmd/...` SQLite PASS 73；core 三子包 PASS 48/SKIP1（`TestAuthGenerationScaleMicro`），core 定向 25 PASS；定向 `-race` service 双库 70、api 双库 52、core 定向 25、core 子包 48/SKIP1 均 PASS，无 DATA RACE；build/vet/diff PASS。日志 `tmp/v1-evidence/v7_*.log`。
- 未测/边界：05 仅服务层/本地回环/事务与提交后应用，未接 03/04 客户资源生产逻辑，B1/其他 SHA 未合；CLI 跨进程、app/后台/核心停启、06B 结算、QUIC/UDP/其他协议、真实浏览器/Ego、Linux 服务、10 万实盘未做；未碰现场/2095/真实凭据/其他树/main/版本/推送发布；备份由规划负责。

## V7.1 四层合并与 06B 接缝

- 层1 夹具 `3f09b2f`：唯一祖先 `48744c1`，0/1 无交集，仅 `service/egress_binding_02b_test.go`；合并 `5e329613d51df69000d08144788f5f2c1107cc69`（双亲 `48744c1+3f09b2f`），树 `5d9c2eec...`。测试提交 `c13b3342fb93a717d45f81d3ff5876853bff0f96` 删除 `v7ClearLeakedStartCooldown`/调用，补提交失败前后 usage 不变，收齐3结果后报首错+单次30s整体超时；原单组合 `-race -count=2` 6项×两轮×双库 PASS，V605 `-race -count=2` 双库真进入两轮，service 全包无冷却辅助 PASS 798/10 SKIP（v71_l1_*）。
- 层2 B1 `e4d9cd7`：唯一祖先 `9f5ccc7`，95/19，交集仅 `api/integration_04_clients_test.go`/`api/restore_fence_test.go`；合并 `c508b984c2f55cc8f112d2a8873932e5fc3d97b5`（双亲 `c13b334+e4d9cd7`），两文件相对 B1 仅多 V6.1 三处 `s-ui-21/21` 断言，其余17文件 blob 与目标一致。全 API 212 PASS（双库 HTTP/Token、旧 Token 拒绝/旧 router 重载、迁移预览、Cookie 重建/回滚、importdb 阶段）；`TestImportDBStageSignal` 与 API B1/Coherence 定向 `-race`（137 PASS）双库通过；service migration 双库 PASS。
- 层3 06B `b9014224`：唯一祖先 `5bf5912`，158/22 无交集；合并 `f12445716b74f6c15f83fc4a848a33c71861bf0f`（双亲 `c508b98+b901422` 缩写，完整 `b9014224bc785587726e75d9fb78cda822fdd7aa`），22 新文件一致。定向双库 `-race` 41 PASS（PGHistory 四项、真实 VLESS Settle/ACK 丢失、reset pending+尾量、失联/损坏隔离、备份恢复旧水位阻断、旧独立 tracker）与 UsageBatch 13 PASS；未接生产消费者。
- 层4 09 QUIC `930d6e5`：唯一祖先 `ec66f82`，180/10 无交集；合并 `8a714e7413355553bfc69420b1a4ba29160005b5`（双亲 `f124457+930d6e5`），10 文件一致。`core/quicgrace`/`usersession`/`protocol/hysteria`/`protocol/vless` 非-race 与 `-race` 均 60 PASS/1 SKIP，core 既有载体定向 `-race` 11 PASS；仅 Hysteria TCP 路径有真实握手证据，不宣称 UDP/其他协议。
- 层5 新 `service/integration_06b_apply_test.go`（提交 `12f9c4322fd0b795c7fd45810b9aed257b16fc60`）：生产 `setupProductionApplyCore`/`saveVLESSClientNew` 自动发布身份 + 真实 Box tracker/非对称 echo，正式21表含 `traffic_checkpoints`；Sample→spool→同稳定 ID 原地改名（Box未换）→Settle 保留旧名历史3/4、新名0、用量3/4、水位摘要；batch2新名采样→提交成功后ACK丢失→重放不双计（6/8）、历史新旧各3/4、pending/spool清空、重复ACK false；双库非-race/`-race` PASS，仅新单消费者接缝，旧消费者独立 tracker。
- 最终全包：service 双库 798 PASS/10 SKIP（5客户端规模门控+5 accounting门控/子进程helper）；api 212 PASS；database 双库 380 PASS/2 SKIP；sub 双库 194 PASS；cmd/... SQLite 73 PASS；受影响 core 子包/定向 PASS；最终跨模块定向 `-race` 34 PASS；build/vet/diff PASS。日志 `tmp/v1-evidence/v71_*.log`。未测/边界：B2a/其他 API/sessions/其他 SHA 未合，03/04 接入、05 CLI/app 生命周期、06B 生产 cron 切换、QUIC UDP/其他协议真实握手、真实浏览器/Ego、Linux 服务、10 万实盘、前端未做；未碰现场/2095/真实凭据/其他树/main/版本/推送发布。

## V7.2 两层合并、原红采样同步修复与最终小范围联测

- 起点 `fb1fbfdbbbea9fc134c53bcaef2e356c19c76866`（树 `1934ac2e...`）。层1 `2154309df5536d3cdb7a5d2c36306d99f655399f` → `a8241bf5667dbee9aca1851c5e92f042b93c3bf0`（唯一祖先 `6c73c17`，182/3 无交集，双亲 `fb1fbfd+2154309`，3 目标 blob 一致）；双库 `-race` 12 顶层/26 含子项 PASS（round9 四项、round8 snapshot/delete token、round7 snapshot receipt、VLESS TCP/Smux、V605 两项、V706B；`v72_l1_targeted_race.log`）。层2 `b659e51efd6379697c880255bfd3b31e7d7df69d` → `9c9fbff2703acbc0e11de0abab89e9c9f859d840`（唯一祖先 `930d6e5`，182/4 无交集，双亲 `a8241bf+b659e51`，4 目标 blob 一致：quicgrace owner 局部变量、tuic/hysteria2 真实握手测试、sessions 文档）；六包 `-race` 49 顶层/62 含子项 PASS、1 SKIP（`TestAuthGenerationScaleMicro`），日志 `v72_l2_quic_packages_race.log`；仅 TCP 流握手证据，不宣称 UDP/其他协议。
- 层2 core 定向首跑发现原红 `TestStableIdentityRealVlessMultiplexKeepsCarrierAuth`：`old carrier client 42 = 2/3, want 2/2 (b+d)`（`v72_l2_core_carrier_race.log`/`_red.log` 保留，SHA256 `e02bd779...`）。私有归档 M2/V7.1 各 `-count=5` 均 PASS、只读诊断 5 PASS 未复现；私有确定性屏障 `tmp/v72-barrier/m2` 对照：pass 放行 1/1→2/2（PASS），pause 阻塞在底层交付后返回计数前构造首批 1/0→末批 2/3（原断言失败且合并 3/3、末后 tail 0/0、双 ACK true、无实际丢量/重复/错归属）；证明现有 mux 测试缺采样前发布条件，不声称唯一成因、不外推 Stop 尾量安全。屏障/diff/日志仅私有 tmp（`v72_barrier_minimal.diff`、`v72_barrier_summary.txt`、`v72_barrier_pass_race.log`、`v72_barrier_pause_race.log`）。
- 正式测试提交 `ff0b9691f277c18689c6c108f946cf9dec9e906a` 仅改 `core/identity_e2e_test.go`（+83/-1）：局部 `waitClientRuntimeTotals` 用 `ClientRuntimeSummarySnapshot` 按稳定 ID 只读累计、3s 有界 `runtime.Gosched`、超期望立即失败、超时打印实测；首批前 42=1/1，首批原 `mustReadAndAckBatch` 后明确仅 42/alice 1/1、同实例、无 unmanaged、ACK 后无 pending；末批前 42=3/3、99=2/2，末批保留原逐 ID/名称 2/2 断言并排除额外归属/unmanaged、核对同实例/两次 ACK/无 pending；未改共享 helper、其他测试、生产代码或私有钩子/环境变量。私有修正对照 `v72_barrier_fixed_wait_race.log` PASS：屏障命中 WriteBuffer，测试阻塞时观察 1/0 且 `no_batch_taken=true`，显式释放 `release_cause=observed_1/0`、`timed_out=false`，随后首批 1/1、末批两人各 2/2。
- 正式验证：目标 `-race -count=5` 5 PASS（`v72_fix_target_count5_race.log`）；层二 core 定向组 `-race` 12 顶层/14 含子项 PASS（`v72_fix_l2_core_carrier_race.log`）。最终小范围联测：service 双库 `-race` 7 顶层/13 含子项 PASS（V605、V706B、PGHistory；`v72_final_service_small_race.log`）；api 双库 `-race` 6 顶层/18 含子项 PASS（B1 恢复后旧 Cookie/Token 双路由、router 重建、代际切换、V6 旧 selection 拒绝、恢复清理选集/续页/预览；`v72_final_api_small_race.log`）；五夹具校验后复制 `tmp/v72-fixtures`；build/vet/diff PASS（`v72_final_build.log`、`v72_final_vet.log`、`v72_final_diffcheck.log`）；日志 `tmp/v1-evidence/v72_*`。未重复全包/容量/前端/安装。边界：未合 B2/API 名称/06C1/AnyTLS 或其他 SHA；仅 TCP 握手证据，无 UDP/特殊 listener/首流前撤权；不声称原红唯一成因或 Stop 尾量安全；不改生产接口/启用状态；未碰现场/2095/真实凭据/其他树/main/版本/推送发布。

## V7.3 B2a/B2b1 与名称行锁协调集成

- 起点 `e32c982277219fd71079f9114f960023731704c5`（树 `61c6e4a7...`）。层1 `4c257448e2699e464112ae180719359e8fc25d3f` → 合并 `38c178d51422f9722aa32394bb771d85f6399404`（唯一祖先 `e4d9cd7`，127/20 无交集，双亲 `e32c982+4c25744`，树 `8e32217d...`，20 目标 blob 一致）；保留现行 `s-ui-21`/21 表及 `cmd/restore_confirmed_cli_test.go:292` 断言。定向 `-race`：service 意图/运行锁 10 顶层/26 含子项 PASS；api 会话校验/绑定 7 顶层/34 含子项 PASS；cmd 实际 CLI 子进程 23 顶层/64 含子项 PASS（V6B2b1 两项+V6B2c 四项正常/回退/替换/溢出真实进入 sqlite 与 postgres 子项；离线互斥、未决/重复恢复 InitDB 前阻断、当前及旧包确认恢复均 PASS；夹具校验复制 `tmp/v73-fixtures`）；主包真实 runApp 6 顶层 PASS（使用测试 runtimeApplication 替身，不称真实面板；HTTP Cookie/busy 测试用本地路由也不称真实面板）。日志 `v73_l1_*`。
- 层2 `34fe094554055f1001575475aa35c81ddd9a6ffb` → 合并 `aa6f74a75654efa5fa9be4a17327518f6dc7a55d`（唯一祖先 `3f09b2f`，79/6 无交集，双亲 `38c178d+34fe094`，树 `8e7855c4...`，6 目标 blob 一致；仅 client.go/import_nodes.go/client_resource_write.go/config.go、新协调测试、api 文档；无 CRUD 接 05）。service `-race` 9 顶层/27 含子项 PASS（五顶层协调测试双库含 PG 名称锁键 `7283940011223344` 真实 holder/waiter PID、`pg_locks`/`pg_stat_activity`、行锁 `NOWAIT` SQLSTATE `55P03`/`transactionid` 证据；V605 两项、V706B、旧 ImportBindingsDryRunReplayAndApplyFailure 双库 PASS；`v73_l2_service_coord_race.log`）；api `-race` 8 顶层/28 含子项 PASS（V604 路由/HTTP 写/恢复旧 selection 拒绝，B1 Cookie/Token 代际与恢复清理双库；`v73_l2_api_v604_b1_race.log`）。
- build/vet/diff rc=0（`v73_final_build.log`、`v73_final_vet.log`、`v73_final_diffcheck.log`）；私有 PG17 以 `initdb -E UTF8 --locale=C` 新建、UTF8、禁 TCP 仅 Unix socket 端口 55441，已停止；日志 `tmp/v1-evidence/v73_*`。未重复整包/容量/前端/安装/额外测试。边界：未合 B2b2、单客 CRUD 接 05、06C1、AnyTLS 或其他 SHA；B2b1 仅 CLI 恢复绑定，不等于 HTTP/全后台持久恢复隔离；不称测试 router/替身是真实发布面板；未启用生产消费者；未碰现场/2095/真实凭据/其他树/main/版本/推送发布；备份由规划负责。

## V7.4 06C1 周期服务集成

- 起点 `0989e0909a82921b4219fadfc20acd705dec2699`（树 `1b605a7...`）。仅合 `3cda8ea17d5ad1b88c11ae9d1398b2cbfaa0a64b` → 合并 `bdb771527248ccbab4d31de69053ce46afafd6f7`（双亲 `0989e09+3cda8ea`，树 `fb3b507e...`）；唯一祖先 `fb1fbfd`；目标侧 5 / 集成侧 36 无交集，右侧仅 accounting 文档、stats.go、traffic_accounting.go、traffic_accounting_cycle.go 及其测试；5/36 单侧 blob 一致，无额外改动。
- 私有 UTF8 PG17（`initdb -E UTF8 --locale=C`，实测 UTF8/禁 TCP/Unix socket 端口 55442，已停）、临时 SQLite、五夹具校验后复制 `tmp/v74-fixtures`。周期定向 `-race` 15 顶层/45 含子项 PASS、0 FAIL，1 SKIP 为 helper 入口（不计业务）；覆盖生产 VLESS、待处理 A+新 B、提交后 ACK 丢失、context、无 tracker 重开、旧目标/旧备份拒绝、旧新同轮与在线投影、内存 pending、重置交错/失败回收/双向及 500ms timeout probe；两父用子进程 `business_marker_count=2` 且子输出真实 sqlite+postgres 标记并收齐（`v74_cycle_race.log`）。既有链 `-race` 10 顶层/22 含子项 PASS（V605 两项、V306A 两项含旧 SaveStats 独立 tracker、V706B、PGHistory 四项、旧水位阻断；`v74_service_chain_race.log`）；V7.2 mux 修复用例 `-race` PASS（`v74_v72_identity_race.log`）。
- 审计：`RunTrafficCycle` 仅 `service/traffic_accounting_cycle.go` 自身引用，未接 cron/app/core；`cronjob/statsJob.go` 仍调 `SaveStats`，`service/stats.go` 仍保 `SaveStats`/`GetStats`（仅新增 `publishOnlineResources` 助手）；build/vet/diff rc=0（`v74_build.log`/`v74_vet.log`/`v74_diffcheck.log`）。边界：仅合 06C1，不启用生产计费；不合 B2b2、单客 CRUD/路由保护、AnyTLS 或其他 SHA；不宣称 Stop 尾量安全或容量达标；未碰现场/2095/真实凭据/其他树/main/版本/推送发布；备份由规划负责。

## V7.5 B2b2 CLI 与 05 第十轮路由保护集成

- 起点 `88a9d9253ee6832915e1d02c677f9aab8f0c0a26`（树 `d2f1fc85...`）。层1 合 `d9d36a6572cc3bea611a3e568795783768b85e22` → `2c2cf55af44dd4eabe2081854ac2ed4f019469a1`（唯一祖先 `4c257448`，10/133 无交集，双亲 `88a9d92+d9d36a6`，树 `123f585c...`）；仅 cmd 守卫/帮助、对应测试及 dbadmin 文档，保留 21 表断言。cmd `-race` 45 顶层/316 含子项 PASS、0 FAIL/SKIP（B2b2 19 顶层含 18 业务+1 helper 不计业务；5 个无参命令帮助测试 60 子项全真实进入；62 个命名 postgres 子项；未决/不可达 PG 不拨号/无凭据回显、健康假监听共存、admin -fresh 三态、确认前未锁、此前 CLI 未知阻断/会话回退/离线锁/当前及历史确认恢复/dbmigrate 回归均 PASS；`v75_l1_cmd_race.log`）；根包真实 runApp 6 顶层 PASS（4 业务+2 helper 不计业务；`v75_l1_main_race.log`）。健康证明仅临时假监听，不是真实面板；OpenDB 预检后窗口仍在。
- 层2 合 `2b531482af59151ac67ba6f02f07d2ded1110246` → `d17a7b0adf10bfd392762a0cf1d2ec7f43dec8eb`（唯一祖先 `aa6f74a`，17/4 无交集，双亲 `2c2cf55+2b53148`，树 `85bff37f...`）；仅 apply 文档、config.go、core_route_guard.go 及新 route guard 测试，属第十轮非第十一轮。service `-race` 18 顶层/50 含子项 PASS、0 FAIL/SKIP（`v75_l2_service_race.log`）：第十轮 7 项（5 双库 + stable stopped 条件 + 探针负对照）全 PASS；关键日志旧凭据非超时 EOF 10 次、Bob 原长流保留 12 次、提交前 hook 观察到 lifecycleMu 已持有 4 次、同轮 A/B/Bob 标记对照 24 条，A/B 为每次新流标记不称同一载体；探针负对照本地拨号/协议/超时均判错误；五项名称协调、V605、V706B、V2 受管生命周期、06C1 生产 VLESS 与旧实例同轮成功隔离全 PASS。
- 环境：临时 SQLite、私有 PG17 `initdb -E UTF8 --locale=C`（UTF8、禁 TCP 仅 Unix socket 端口 55443，已停）、五夹具 SHA256 校验后复制 `tmp/v75-fixtures`；`GORACE=atexit_sleep_ms=0` 仅缩被子进程等待不改 race 判错；build/vet/diff rc=0（`v75_build.log`/`v75_vet.log`/`v75_diffcheck.log`）；日志 `tmp/v1-evidence/v75_*`。未跑容量/全包/发布面板/前端。边界：未合 API 单客、05 第十一轮、AnyTLS、06C2 或其他 SHA；未接生产计费/HTTP 持久切换，未全链验证路由；健康证明非真实面板且 OpenDB 窗口仍在；未宣称所有路由修改路径安全或停核尾量结清；未碰现场/2095/真实凭据/其他树/main/版本/推送发布；备份由规划负责。

## V7.6 联合收尾：02A 夹具修复与 068d400 合并候选

- 起点 `971dd055c431a074b837ad672db37a47270d014b`（树 `d892ab94...`）；原 V7.6 首跑 service 整包 `-race` 红保留（`v76_service_full_race.log`/最小复现 `v76_service_pollution_repro_race.log`：原 02A 固定 443、只还原 corePtr 未停测试核），未清冷却/等待/禁用启动/调序跳过；data 独立修复测试资源所有权。
- 层1 `a2ae16e21bfae250fba1f14216fb88dd38fd89e2` → 合并 `b694a830693680f28d3e34f8a3648b2556b7b471`（唯一祖先 `971dd055`，0/1 仅 `service/client_inbound_02a_test.go`，树 `167722119b6221f94082fd5cf281bfb15443297b` 与规划目标一致；复用 `backups/s-ui-custom-v76-fixture-a2ae16e/` 已核原两项及九项日志，不额外重跑）。
- 层2 `068d400bef8318e37286e5dc4725809ee3de5a5a` → 合并 `5b58536bb24dfe71e2ccddb946f1e8fafea57780`（唯一祖先 `a5ad125d`，19/5 无交集，双亲 `b694a830+068d400b`，树 `968f15b311b1dfc1a22e400668bdf25d9c64ae15`；仅 docs、action_apply_test、apply、idempotency、write；无在途批量写；无 cooldown Go 引用，21 表断言保留；规划另验 9 个轮换项；API B2 锁后重放池耗尽风险未代修/未称通过）。
- 组合候选仅跑一次 `go test -race ./service ./api -count=1 -v -timeout 360s`（无 shuffle；私有 UTF8 PG17 端口 55445、五夹具先校验复制 `tmp/v76c-fixtures`、临时 SQLite、随机回环、`GORACE=atexit_sleep_ms=0`；实际日志：service 419 顶层/944 含子项 PASS、0 FAIL、11 SKIP；API 86 顶层/249 含子项 PASS、0 FAIL/SKIP；`v76_combined_race.log`）。02A 在前，6 个 `TestClientResourceActionRotate...`、7 个 `TestClientResourceApply...` 每个 sqlite/postgres 双侧业务 PASS；V605、`TestIntegrationV705ClientCRUDHTTPVersionsDualBackend`、Token action/Token 生命周期与 V604 四项、原 CoreApply/核心生命周期 PASS。服务 11 SKIP 原因：5 个客户端/聚合/规模未设门控环境变量、4 个 accounting helper/子进程入口不计业务、`TestTrafficAccountingCapacityGated` 与 `TestTrafficAccountingScaleSyntheticGated` 未设容量/规模门控；API 无 SKIP。
- build/vet/diff rc=0（`v76_combined_build.log`/`v76_combined_vet.log`/`v76_combined_diffcheck.log`）；日志 `tmp/v1-evidence/v76_*`。原红与合后绿并列，未重复原单独整包、未清 cooldown/等待/禁用启动/调序跳过。边界：V7.6 集成候选非最终验收/发行；API B2 池耗尽风险未解决；未接生产计费/HTTP 持久切换、出站第十一轮、AnyTLS、06C2、在途批量写或其他 SHA；未跑前端/容量/发布面板/Linux/10万实盘；未碰现场/2095/真实凭据/其他树/main/版本/推送发布；不打包备份。

## V7.7 三层接续、跨入口真实锁交错与唯一组合整包

- 起点 `65e7e807423cde37c1cf1c6eb9fe2e08d7630117`（树 `ad18588...`）。层1 API B2 `a021993...` → `19918cc6336162058f4c0f13ff32989c7a41d982`（唯一祖先 `068d400b`，7/19 无交集，双亲 `65e7e80+a021993`，树 `860ad9db...`；特批 noop 断言改 `notRequired` 无版本并验 core state 不变，21 表保留，无 cooldown；小池 PG 实测 holder pid/xid+waiter+ordered client FOR UPDATE 等待；点验 3 项 batch + HTTP V705 双库 PASS）。层2 05 出站锁 `7ef1a30...` → `c6842629695018689622d292d76524f6e078bfc1`（唯一祖先 `a5ad125d`，13/28 无交集，双亲 `19918cc+7ef1a30`，树 `2f8f8b22...`；`outboundLockHolder` 与 `clientAPIOutboundLockHolder` 共存；4 项定向点验含真实子进程 holder/waiter PID/XID/SQL PASS；内部组合非单独跨写者证明）。层3 06C2 drain 原语 `bc7e9cb...` → `49a27851a9cffd82dfb0d696cb27b00b99214e1d`（唯一祖先 `65e7e80`，5/20 无交集，双亲 `c684262+bc7e9cb`，树 `c22be556...`；仅 core box/tracker/traffic_drain/test 与 accounting 文档；默认 `sealed=false`，生产无 Seal/Wait/Status 调用者，未启用计费；实回环 TCP/smux drain 点验及 V706B 双库 PASS）。
- 新增真实交错测试提交 `b0b97cc21acd8adb20bdeb384afece4a9372814c` 仅新增 `service/integration_05_outbound_lock_test.go`（6 顶层/14 含子项 PASS）与 `api/integration_05_batch_test.go`（1 顶层/3 含子项 PASS）：真实 PG17 旧 Save/Replace 持出站行锁 → API Create/Patch/Batch 等待后串行合法绑定；反向真实 API 持锁 → 旧 Save direct/delete 等待后因已绑定拒绝；running core 拒绝写保留原 Box 与 A/B/Bob 旧长流；StartCore 与路由写者生命周期 TryLock 边界；所有等待均实际 `pg_stat_activity` PID/xid/`pg_blocking_pids`/ordered `FROM "outbounds" ... FOR UPDATE` 证据，真实 StartCore+VLESS A/B/C/Bob 无 EOF/混用；HTTP Cookie+Token(ReloadTokens) 真实 router batch create pending 版本持久、同 key 重放不重复、缺 mixed 整批 CONFIG_INVALID 无残留无凭据回显（非真实发布面板）。
- 唯一组合整包 `go test -race -count=1 -v -timeout 420s ./core ./service ./api` 只跑一次（无 shuffle；私有 PG17 initdb -E UTF8 --locale=C 端口 55446 禁 TCP，五夹具校验复制 `tmp/v77-fixtures`，临时 SQLite，umask 077，`GORACE=atexit_sleep_ms=0`，随机回环）：core 148 顶层/220 含子项 PASS、4/27 SKIP、0 FAIL；service 453 顶层/1060 含子项 PASS、12 SKIP、0 FAIL；API 87 顶层/252 含子项 PASS、0 SKIP/FAIL；合计 688 顶层/1532 含子项 PASS、0 FAIL、39 SKIP。跳过全部原因见 `v77_combined_summary.txt`：core 24 个构建特性未编译（OpenVPN 15、ACME 2、WireGuard/gVisor 1、Tailscale 1、OpenConnect 3、Cloudflared 1、uTLS/Reality 1）及 3 个 `SUI_RUN_SCALE_MICRO` 门控；service 7 个规模/容量门控环境变量未设（client page/batch/export、stats agg、scale seed、traffic capacity/scale）及 5 个子进程 helper 入口（不计业务）；API 无 SKIP。嵌套原始结果保留：timeout_probe 500ms killed=true、reset_interleave/failure_recovery business_marker_count=2、TRAFFIC_DRAIN_REAL_VLESS tcp/smux Sealed:true CompletedTCP:1 ack_once=true tail_empty=true old_isolated=true、真实交错 wait 证据与回归全 PASS，无 DATA RACE。
- `go build ./...`/`go vet ./...`/`git diff --check` rc=0（`v77_build.log`/`v77_vet.log`/`v77_diffcheck.log`）；测试提交 `b0b97cc...` 与文档提交分离，日志 `tmp/v1-evidence/v77_*`。边界：V7.7 为集成候选非最终验收/发行；未合后续 Import、healthcheck、尾量结算、AnyTLS、main 或其他 SHA；TCP drain 默认不 seal、未启用新计费/HTTP 持久切换；真实交错仅覆盖所写旧 Save/Replace/API Create/Patch/Batch 与 StartCore 路径，不宣称所有写者、cron、重置调用方或全链安全；未跑前端/容量/发布面板/Linux/10万实盘；未碰现场/2095/真实凭据/其他树/main/版本/推送发布；不打包备份。
