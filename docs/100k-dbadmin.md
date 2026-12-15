# 100k｜dbadmin（03D 数据库管理）执行记录

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-dbadmin`
- 分支：`beacon8/sui100k-dbadmin`
- 起点：`fedb52c376f671ff3b647cbc15a93b41f25d4f6b`
- 范围：03D 数据库管理页面、受权 API、持久化定时备份、受控备份下载与同库还原接线；不含跨库迁移业务（归 data 02D）。

## 已实现

### 后端服务（新文件 `service/database_admin.go`）

- 引擎状态：`sqlite`/`postgres`、连接状态（超时 ping）、服务版本、程序结构版本、库内记录版本、数据库名（SQLite 仅 basename，PostgreSQL 来自 `current_database()`）。
- 容量与口径：
  - SQLite：`databaseBytes = PRAGMA page_count * page_size`；`diskBytes = 数据库文件 + -wal + -shm` 实际大小。
  - PostgreSQL：`databaseBytes = diskBytes = pg_database_size(current_database())`。
  - 计数：`clients`、`panelUsers`、`statsRows` 均为请求时精确 `COUNT(*)`；受管备份字节/数量只统计本服务生成的 `manual-*`/`scheduled-*` `.suibak`，不含 `pre-restore-*` 安全备份。
  - `caliber` 字段随 API 返回口径说明，UI 原样展示。
- 受管备份：
  - 目录：`config.GetDBFolderPath()/backups`，权限 0700；文件 0600；名称 `manual-<unixnano>-<16hex>.suibak` / `scheduled-<unixnano>-<16hex>.suibak`。
  - 立即备份：`BuildBackup` 写入同目录临时文件，`InspectBackup` 全量校验（清单/行数/校验和/白名单）通过后 `os.Rename` 原子发布；失败清理临时文件并记录脱敏错误。
  - 下载：只接受严格匹配的受控 id，校验 `filepath.Base(id)==id` 且 `Lstat` 为普通文件（拒绝路径穿越、非自有前缀、符号链接），不提供任意路径读写接口。
- 定时备份：
  - 持久化到现有 `settings` 表（键前缀 `scheduledBackup*` / `databaseAdmin*`；不在 `defaultValueMap` 中，因此不会进入 `GetAllSetting` 或设置表单，也不会被 `Save` 回写破坏）。
  - 默认关闭、`03:00`、默认时区取现有面板 `timeLocation`（缺失时 UTC）、保留 7 份、默认不包含历史统计；时刻严格 `HH:MM` 24 小时制，时区为有效 IANA 名称，保留 1–100 份。
  - 保存时按服务可注入时钟计算并持久化 `nextRunAt`；运行前检查开关/到期/时间锁；停机期间错过的多个周期只补跑一次并前进到当前时刻之后的下一周期。
  - 运行结果持久化：最近执行时间/状态/脱敏错误、最近成功时间/文件 id、下次运行时间；同时记录最近一次备份结果（手动或定时）。
  - 防重入：`WithDatabaseOperation` 使用 `TryLock` 与立即备份、定时备份、还原确认互斥；定时任务撞锁跳过且不推进 `nextRunAt`，手动备份撞锁返回 `another database operation is in progress` 且不覆盖上次成功结果。
  - 轮换：只在新定时备份校验成功并原子发布后，按名称时间戳倒序保留最新 `retention` 个 `scheduled-*.suibak`；只删除本服务生成的定时文件，不删手工备份、`pre-restore-*`、其他文件；失败不轮换、不动旧成功文件。
- 敏感值：错误信息经 `SanitizeDatabaseError` 处理，替换 DSN 原文、`postgres(ql)://...`、`password/pass/pwd=...` 并截断；状态不返回连接串、密码、完整服务器路径（仅库名/basename 和受控备份 id）。

### API（`api/database_admin.go` 及入口登记）

所有新接口在面板 `/api`（会话 Cookie）与 `/apiv2`（API Token）路由表同时登记，`route_coverage_test.go` 通过：

| 方法 | action | 说明 |
|---|---|---|
| GET | `databaseAdmin` | 返回 `DatabaseAdminStatus`：`engine`/`capacity`/`caliber`/`lastBackup`/`scheduled`/`backups`/`restore` |
| POST | `databaseBackupNow` | 表单或 query `includeHistory=true/false`（默认 false），返回受管备份 `{id,kind,createdAt,sizeBytes}` |
| POST | `databaseScheduleSave` | 表单 `enabled,time,timezone,retention,includeHistory`，校验并持久化，返回 `ScheduledBackupConfig` |
| GET | `databaseBackupDownload?id=<受控id>` | 下载受管备份；非法 id 返回业务错误 |

权限真实校验：新增 `requireDatabaseAdmin`，要求会话登录用户或 Token 对应用户名非空，并再次查询 `users` 表确认该用户仍存在；伪造/缺失/撤销 Token 由既有中间件返回 401，已删除用户但仍在内存缓存的 Token 返回 403。该检查同时接入既有 `getdb`、`importdb`、`restorePreview`、`restoreConfirm` 入口。前台恢复确认、手动备份、定时任务共用 `service.WithDatabaseOperation`，繁忙时 `restoreConfirm` 不消费预览 id、不丢待确认上传。

### 定时任务（`cronjob/scheduledBackupJob.go`、`cronjob/cronJob.go`）

- 新增 `@every 30s` 的 `ScheduledBackupJob`，每次触发读取持久化配置与 `nextRunAt`；已有 cron 链的 `Recover`/`SkipIfStillRunning` 继续生效。
- 应用重启后由 settings 行恢复开关、时刻、时区、保留份数、历史选项、下次运行时间与最近结果。

### 前端

- 新增 `frontend/src/components/DatabaseAdminPanel.vue`：展示引擎/连接/版本/数据库名、容量与口径、客户/面板用户/统计行数、最近备份结果与错误/警告、受控下载、立即备份（含包含历史统计勾选）、同库恢复文件选择与说明、定时备份表单（开关/时刻/时区/保留份数/包含历史统计/保存/最近执行/下次运行/失败）、受管备份列表、明文备份风险与运维加密提示。跨库迁移只展示 `restore.crossDatabaseNote` 提示，不提供假按钮或假成功。
- 新增 `frontend/src/utils/databaseAdmin.ts`：类型、受控备份 id 校验与下载 URL、表单序列化、时间/时区/保留份数校验、字节与按时区格式化。
- 更新 `frontend/src/components/BackupPanel.vue`（设置页备份入口）与 `frontend/src/layouts/modals/Backup.vue`（首页备份入口）内嵌管理面板；保留既有下载备份/下载配置/恢复按钮。
- 更新 `frontend/src/utils/restoreBackup.ts`：预览显式显示来源/目标后端、版本、表行数、排除项、覆盖/安全备份/重启警告和不兼容原因；不可兼容时禁用确认；确认失败用错误弹窗显示服务器原因。
- 备份文案更新：`frontend/src/locales/en.ts`、`zhcn.ts`、`zhtw.ts` 新增 `ui.dbAdmin.*` 与恢复预览文案；静态“定时备份未启用”改为指向下方数据库管理。

## 同库路径与跨库待集成契约

- 同库路径已真实可用：管理面板立即/定时生成的 `.suibak` 可通过既有 `restorePreview` → `restoreConfirm` 或 `database.RestoreBackup` 还原；测试验证了恢复后客户数据、订阅/设置（含定时备份配置）与统计（按排除项）恢复正确。
- 跨库迁移业务由 data 02D 实现，本轮不重造。当前 `GET databaseAdmin` 返回：
  - `restore.sameBackendRestore = true`、`restore.requiresPreview = true`
  - `restore.crossDatabaseMigration = false`
  - `restore.crossDatabaseNote = "Cross-database migration (02D) is owned by the data integration contract; this panel exposes same-backend .suibak restore only."`
- 待集成的最小接线契约（data 提供实现后由集成接入，不在本分支伪造）：
  1. data 提供跨库预检/确认服务，建议沿用同一上传暂存与 TTL/一次性消费语义，并返回来源/目标引擎、程序与结构版本、冲突、排除项、停写影响、目标容量需求、确认 id；必须由 `requireDatabaseAdmin` 保护。
  2. 跨库执行必须复用 `service.WithDatabaseOperation`（或由集成把 data 实现接入该锁），保证与定时备份、立即备份、同库恢复互斥；失败不能破坏源库或现役目标。
  3. 面板需新增 `POST api/crossDatabasePreview`（上传受控 `.suibak`/旧 `.db`，返回预检）与 `POST api/crossDatabaseConfirm`（显式二次确认后执行并重启）；同时把 `GET databaseAdmin` 的 `restore.crossDatabaseMigration` 改由 data 能力探测驱动。
  4. `DatabaseAdminPanel.vue` 的恢复区在 `crossDatabaseMigration=true` 时用专用跨库预览/确认控件替换当前 `ui.dbAdmin.crossMigration` 警告；未启用时不显示可点按钮。需要补的字段/调用点：`restore.crossDatabasePreview`、`restore.stopWriteImpact`、`restore.conflicts`、`restore.targetCapacity`；前端测试覆盖来源/目标、预检拒绝、二次确认与失败回显。

## 测试与验收证据

环境：macOS arm64，Go 1.27.3，Node/npm + `frontend/package-lock.json`；PostgreSQL 17.10 本机临时集群，仅私有 Unix socket（`-h ''`，无 TCP），目录 `/tmp/sui-dbadmin-pg-*`，测试结束停止并清理；SQLite 使用每个用例独立 `t.TempDir()`。未接触现场库、2095、其他工作树或 main。

已执行命令与结果：

```bash
# 双库定向（SQLite + PostgreSQL 17 私有 socket DSN）
SUI_TEST_PG_DSN='postgres://yuzai@localhost/postgres?host=/tmp/sui-dbadmin-pg-.../sock&sslmode=disable' \
  go test ./service -run 'TestDatabaseAdmin|TestSanitize|TestScheduledBackup' -count=1 -v
# 结果：全部 PASS（sqlite 与 postgres 子测试均实际执行，无 skip）

SUI_TEST_PG_DSN='postgres://yuzai@localhost/postgres?host=/tmp/sui-dbadmin-pg-.../sock&sslmode=disable' \
  go test ./api ./service ./cronjob -count=1
# 结果：api ok、service ok、cronjob ok（route_coverage_test 通过）

go vet ./service ./api ./cronjob
git diff --check

cd frontend
npm ci
npm test        # 24 files / 243 tests passed
npm run build   # vue-tsc --noEmit && vite build passed
```

定向覆盖（`service/database_admin_test.go` 双库循环、`api/database_admin_e2e_test.go`）：

- 状态：两库引擎类型/连接/版本/数据库名、容量字节非零、精确计数、口径字段、默认关闭与默认值、响应不含 DSN 原文；`GetAllSetting` 不泄露内部键。
- 立即备份：排除/包含历史统计的 `.suibak` 清单与行数、文件权限 0600、受控 id 下载、直接 `RestoreBackup` 可用、恢复后数据与排除语义正确。
- 可控时钟定时：保存校验（非法时刻/时区/空时区/保留越界）、跨时区下次运行计算、到期前不运行、到期只跑一次并推进次日、新服务实例模拟重启恢复、停机多周期只补跑一次并快进、关闭后不运行。
- 失败与轮换：注入构建失败与校验失败时记录脱敏失败、保留旧成功文件与旧 `lastSuccessFileId`、不轮换、清理临时文件、推进下次运行；保留份数 1/2 时只轮换自身 `scheduled-*`，保留手动备份和同目录 `pre-restore-*`。
- 防重入：持锁时立即备份返回 busy 且不改上次成功结果；并发立即备份只有一个写入；持锁时定时任务跳过且不推进 `nextRunAt`，释放后仍到期可运行；API 持锁时 `restoreConfirm` 返回 busy 且未消费待确认 id，释放后可继续还原；手动备份与还原互斥。
- 权限：无 Token/错误 Token 401；已删除管理员但 Token 仍缓存时 403；面板无会话 401；Cookie 登录后读写成功；路径穿越/非法 id/符号链接被拒；跨库/错误版本不兼容预览拒绝由既有 01F 测试覆盖。
- 前端：新增工具单测（受控 id、表单序列化、时刻/时区/保留校验、字节/时区格式化）、恢复预览摘要单测、管理面板组件测试（状态渲染、立即备份参数、保存定时参数、服务器失败内联显示）；全量前端测试与构建通过。

## 未测项与风险

- 未在 Linux systemd/OpenRC 或真实浏览器/Ego Lite 中走面板端到端与进程级重启；本轮验证为服务层可控时钟 + API httptest + 前端组件/构建。集成验收应在隔离 Linux 实例实测真实定时触发、重启恢复、下载、恢复与页面状态。
- 跨库迁移（02D）未实现，仅保留上述接口/UI 接线契约；需 data 完成后集成联测。
- 容量/人数为实时精确统计（`statsRows` 为精确 COUNT），大数据量下高频刷新状态的耗时未做规模压测；建议面板按需刷新，规模验收时补测。
- 既有 `getdb` 直接下载仍保持原流式行为，不计入新的“最近备份结果”（新的结果记录面板内立即备份与定时备份）；`getdb`/`importdb`/恢复入口已加管理员存在性校验。
- `ResetSettings`（`sui setting reset`）沿用既有删除非 version 设置行的语义，会清除定时备份配置；如需要保留须在集成阶段调整全局设置重置策略（本分支按写区限制未改 `service/setting.go`）。
