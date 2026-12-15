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
