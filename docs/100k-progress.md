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
