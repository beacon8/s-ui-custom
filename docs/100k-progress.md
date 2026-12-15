# S-UI Custom 10 万用户项目进度（集成开发）

> 仅记录 `sui100k-integration` 工作树的 V1 联测进度；最终汇总由集成负责人维护本文件。

## V1 双库联测（02A + 订阅）

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-integration`，分支 `beacon8/sui100k-integration`。
- 起点：`fedb52c376f671ff3b647cbc15a93b41f25d4f6b`（工作区干净）。
- 按精确 SHA 用 `git merge --no-ff` 合入：
  - 02A `4e839a8dc1765589c38154cbaaea1badfbd585aa` → 合并提交 `5569088a2eb379bb5875870c0e5a976b9611a41f`
  - 订阅 `958d43194250f3c78f74bae8cff87cdad2c0ea8f` → 合并提交 `005a3c0e4625521972fa36faac4f7445745f7897`（V1 基线）
- 已核验两个原始提交的父提交均为 `fedb52c`，二者均为 HEAD 祖先；`da5d104`（02B）不是 HEAD 祖先；未引入 sessions/dbadmin。
- 状态：**基线已合入，预期红灯已记录；V1 适配精确 SHA 尚未取得（协调者在回答 ask 前已停止，无在跑 worker；按 Orca 指示自行决定并上报：不代改 subs/data 生产逻辑、不自行追踪其他分支，本轮按基线交付，下一轮凭审核通过的明确 SHA 继续）。**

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

### 本轮结论与待办（V1）

1. 已通过 Orca ask 向规划会话请求【V1 适配精确 SHA】；协调者在回答前停止且无在跑 worker。未收到明确 SHA 的前提下，不实现/不代改 `sub/`、`service/` 生产逻辑，不按分支名或未经审核的提交自行合入；本轮按**基线红灯 + 完整可复现用例与证据**交付。
2. 下一轮：由规划/审核给出【V1 适配精确 SHA】后，先核对只含预期祖先与订阅写区，`git merge --no-ff`，在**同一组** `TestV1Integration*` 用例上复验 SQLite + 私有 Unix socket PG17；红线不得作为最终验收。
3. 绿灯后核对差异/HEAD/工作树、旧库与复合键恢复，保存完整可校验 Git bundle（`git bundle verify` + `refs/heads/实际分支` + SHA256），再交付 V1 绿灯终点。
4. 未测（V1 范围外）：真实协议连接、5 万/10 万压测、Linux 安装/升级、端到端公网出口；V1 绿灯未达成（缺适配 SHA）。
