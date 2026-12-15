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
