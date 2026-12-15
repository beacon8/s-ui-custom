# 100k｜dbadmin（03D 数据库管理）执行记录

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-dbadmin`
- 分支：`beacon8/sui100k-dbadmin`
- 起点与已合入提交：
  - 基线 `fedb52c376f671ff3b647cbc15a93b41f25d4f6b`
  - 初始 03D 提交 `76f3e94`（管理 UI/API、持久化定时备份、受控备份）
  - 合入 data `35ecba9e4852d362dc76c2417e1365f5481d5d7e`：`29dcbaf`（`--no-ff --no-edit`，未跟随 data 分支后续改动）
  - 共享进程间维护锁 `090dcc9`
  - 面板跨库迁移接线 `015649d`
  - 维护锁私有目录与 CLI restore 预览/加锁顺序修正 `b1bf91c`
- 范围：03D 数据库管理、定时备份、受控跨库迁移管理端与共享维护互斥；未改 `database/`、`cmd/dbmigrate.go`、`cmd/migration/`、全局设置/核心、版本号、main，未 push/发布，未操作现场库、2095 或真实凭据。

## 一、交付能力

### 1. 数据库状态与管理（初始 03D）

- `GET api|apiv2/databaseAdmin` 返回引擎/连接状态、服务版本、结构版本与库内记录版本、安全库名（仅 basename/`current_database()`）、容量与口径（SQLite `page_count*page_size`/文件+`-wal`+`-shm`，PG `pg_database_size`）、客户/面板用户/统计精确计数、受管备份统计、最近备份结果、定时备份状态/下次运行/最近成功/最近错误、最近迁移结果（安全 DTO）与能力项。
- 受管备份目录 `<SUI_DB_FOLDER>/backups`（0700，文件 0600），名称 `manual|scheduled-<unixnano>-<16hex>.suibak`；立即备份/定时备份先写临时文件、`BuildBackup` 完整校验通过后原子发布；定时备份持久化在现有 `settings` 表内部键（不进入 `GetAllSetting`/设置保存），默认关闭、`03:00`、保留 7 份、默认不含历史统计；支持开关/时刻/IANA 时区/保留 1–100 份/历史选项，失败记录脱敏错误，重启恢复、错过多周期只补跑一次、`TryLock` 防重入、新备份成功校验后才按名称时间戳轮换本身生成的 `scheduled-*.suibak`，不删手工/`pre-restore-*`。
- 受控下载 `GET api|apiv2/databaseBackupDownload?id=<受控 id>` 仅接受严格自有文件名、`filepath.Base` 相等、`Lstat` 普通文件（拒绝路径穿越/符号链接）。
- 既有下载 `getdb`、旧 `importdb`、`restorePreview`、`restoreConfirm` 保留；全部管理入口真实校验管理员会话或 Token 所属用户在 `users` 表仍存在（缺失/错误 Token 401，已删除用户但仍缓存 Token 403）。错误经 DSN/密码脱敏，不返回连接密钥。

### 2. 共享非阻塞进程间维护锁（`090dcc9` + `b1bf91c` 修正）

- `service.WithDatabaseOperation` 同时持有进程内 `TryLock` 与 Unix `flock(LOCK_EX|LOCK_NB)`；繁忙返回 `ErrDatabaseOperationInProgress`（`another database operation is in progress`），不阻塞等待。
- 锁位置：`<SUI_DB_FOLDER>/.s-ui-locks/.database-operation.lock`（锁目录 0700、锁文件 0600），位于安装数据目录，不共用公共 `/tmp`，兼容 systemd `PrivateTmp`；不同 `SUI_DB_FOLDER` 的安装互不共享锁；CLI 与面板需指向同一数据目录才互斥（systemd 安装默认一致）。
- 私有目录/路径安全（`b1bf91c`）：不 chmod/chown 运维传入的既有父数据目录（父目录原模式保留）；只在专属子目录创建 `0700`；父目录/锁目录/锁文件拒绝符号链接、非目录/非普通文件、非私有权限或非当前用户所有；不 chmod 未知既有锁文件/目录，遇到不安全状态返回错误而非忽略。
- 覆盖调用链（按实际执行段单次获取，无重入）：
  - 面板：立即备份 `BackupNow`、定时 `RunScheduledBackup`、同库 `restoreConfirm`、跨库 `databaseMigrationPreflight` 与 `databaseMigrationConfirm`、旧 `getdb` 下载构建、旧 `importdb` 导入。
  - CLI：`backupDb`（初始化+构建整体）、`runDBMigrateLocked`（`cmd/cmd.go` 中唯一包裹 `dbmigrate` 调用的入口，覆盖预检与执行）、`restoreDb` 仅在确认后的实际还原段加锁。
  - `cmd/cmd.go` 全局分发在取锁前不初始化数据库；未改 data 的 `cmd/dbmigrate.go`/`database/`。
- 进程退出/被杀后内核释放锁；busy 时定时任务跳过且不推进 `nextRunAt`、不轮换；面板迁移/同库恢复 busy 不消费待确认 ID；CLI restore 繁忙时不执行 `InitDB`/不创建或修改数据库文件。
- 跨主机范围：flock 只保证同一主机、同一本地/可共享文件系统上同一安装目录的进程互斥；不提供跨主机分布式督促。跨主机数据库事务一致性由数据库自身事务与 data 02D 负责。

### 3. CLI restore 顺序修正（`b1bf91c`）

- 预览阶段改用 data 新增的 `database.InspectBackupFile`（独立 schema 模型，无业务库打开/迁移），`fingerprint=sha256+size` 记录所确认文件，`CheckRestoreCompatibility` 也不打开业务库。
- 交互确认期间不持锁；确认后进入 `WithDatabaseOperation`：先重算指纹并重新 `InspectBackupFile`，与预览 manifest/指纹逐项比对、重验同库兼容性；只有一致才 `database.InitDB`，随后再次核对指纹再 `RestoreBackup`。确认期间文件改变、不兼容、损坏或跟锁繁忙均在写入/替换前拒绝并以非零退出，不创建安全备份、不自动恢复，避免把未确认数据写入目标。

### 4. 受控跨库迁移管理端（`015649d`）

真实调用 data 接口：`database.PreflightMigration(database.MigrationOptions)` 与 `database.RunMigration(database.MigrationOptions, token)`，未复制/未改 data 迁移逻辑。

- 接口（面板 `/api` 与 Token `/apiv2` 同时登记，均经 `requireDatabaseAdmin`）：
  - `POST databaseMigrationPreflight`
    - 固定字段：`sourceKind=snapshot|backup|upload`、`backupId`（`backup` 时）、`targetKind=sqlite|postgres`、`includeHistory=true|false`；`upload` 时为 multipart 字段 `sourceUpload`（只接收 `.suibak` 内容，经 `InspectBackupFile` 完整校验，旧 `.db`/SQL/损坏文件拒绝）。
    - 绝不接受浏览器提供的服务器路径、DSN、环境变量名；`sourcePath/targetPath/targetDsn/targetDsnEnv` 等额外字段被忽略（API e2e 验证不会创建提交的路径）。
    - 来源：
      1. `snapshot`：服务端在当前维护锁内用 `database.BuildBackup` 生成一致性 `.suibak` 私有临时快照（按 `includeHistory` 排除或不排除 `stats`），再预检。
      2. `backup`：仅受控 `managedBackupId`（复用 `ManagedBackupPath` 严格校验），不删除备份。
      3. `upload`：复制到 `<SUI_DB_FOLDER>/migration-work/work-<随机>/source.suibak`（0700 目录、0600 文件），上限 4GiB，完整校验后预检；绝不执行上传 DB/SQL。
    - 目标：
      - `sqlite`：服务端在 `<SUI_DB_FOLDER>/migration-targets/sqlite-<targetId>.db` 生成随机空目标路径，与现役 SQLite 文件/数据目录分离；预检要求目标文件不存在；成功后文件 0600 保留供手工切换/定位，不覆盖现役。
      - `postgres`：只读取服务端运维预置固定环境变量 `SUI_MIGRATE_TARGET_DSN`；未配置时返回可操作提示（说明设置该变量并重启面板）；不读取请求中的任何 DSN/环境变量名。
    - 面板额外服务端护栏：若 data 预检报告 `TargetExists` 或 `Overwrite` 为真，直接拒绝（“必须独立空目标”），不仅靠前端禁用；本分支不依赖 35ecba9 既有 PG 目标保护返修，所有目标都限定为空目标。
    - 成功且 `valid=true` 时创建不可预测的一次性确认 ID（`crypto/rand` 24 字节 hex），服务端会话绑定发起管理员、固定选项、快照/上传路径、data `confirmToken`（仅内存保存，从不返回）、目标受控 ID/路径、数据表统计、过期时间 `min(15 分钟, data token 到期)`；启动 TTL 清理定时器。无效预检不创建会话并清理暂存。
    - 返回安全 DTO (`MigrationPreflightView`)：`migrationId`、`valid`、来源类型/引擎/版本/大小、目标类型/安全标签/受控 `targetId`（仅 SQLite）、`targetExists/overwrite`、`excluded`、`tables`、脱敏 `conflicts`（severity/kind/table/objectId/relatedId/count/message）、`estimatedTempBytes`、`issuedAt/expiresAt`、`snapshotMigration=true`、`autoSwitch=false`、`autoCatchUp=false`、`stopWriteImpact`/`switchInstructions`/`rollbackInstructions`。不返回 data 原始报告、`targetDisplay`、路径、`confirmToken`、DSN 或原始异常。
  - `POST databaseMigrationConfirm`：字段 `migrationId`（表单或 JSON）；重新校验管理员身份与会话绑定管理员；加维护锁后才校验/消费会话；`busy` 返回忙且会话保留可重试；成功、失败、过期、重复、跨管理员或取消后按一次性规则拒绝；执行 `RunMigration` 后清理快照/上传暂存。成功/失败结果均落安全 DTO（失败信息脱敏），持久化到设置内部键 `databaseAdminLastMigration` 并在 `databaseAdmin` 状态返回。
  - `POST databaseMigrationCancel`：仅发起管理员可取消未使用会话；停止定时器、清除暂存文件并使确认 ID 失效；过期/不存在/他人会话拒绝。
- 结果 DTO (`MigrationResultView`)：状态/时间/脱敏错误、`verified`、来源与目标安全字段、`targetId`、`excluded`、`tables`、`totalDurationMs`、`stopWriteDurationMs`、`peakMemoryBytes`、`tempDiskBytes`、脱敏 `verification`、快照/不自动切换/不自动追平标志、停写/手工切换/回退说明；不返回 `SafetyBackup`/`TargetDisplay`/临时路径/异常。
- `GET databaseAdmin` 的 `restore.crossDatabaseMigration` 已改为 `true`，`restore.migrationTargets` 返回 `sqlite`（始终可用）与 `postgres`（依据服务端 `SUI_MIGRATE_TARGET_DSN` 是否配置）及提示；`lastMigration` 返回最近一次安全结果。同库 `restorePreview/restoreConfirm` 行为保留。
- 前端：新增 `frontend/src/components/DatabaseMigrationPanel.vue` 并嵌入 `DatabaseAdminPanel.vue`（替换原“待集成”提示，不再有假按钮/死按钮），提供来源快照/受管备份/`.suibak` 上传、目标选择、包含历史选项、预检、冲突与拒绝显示、源/目标引擎/版本/大小/覆盖风险/表范围/排除/预计临时磁盘、停写/手工切换/回退说明、显式 Modal 二次确认、取消、结果与错误显示、PG 未配置提示；无可用目标/非法输入时按钮禁用且服务端仍独立拒绝。新增 `frontend/src/utils/databaseAdmin.ts` 迁移类型与 `buildMigrationConfirmText` 及测试。
- 明文/回退说明：迁移与备份均默认不加密，备份/快照包含管理员密码哈希、Token、订阅密文、用户凭据、TLS；运维层用目录权限/加密卷/`gpg --symmetric` 保护；失败保留源库，切换只能手工改服务配置并验证后开放流量。

## 二、前端与文案

- `DatabaseAdminPanel.vue`、`BackupPanel.vue`、`Backup.vue`、`restoreBackup.ts`、`DatabaseMigrationPanel.vue` 及专用工具/测试。
- `frontend/src/locales/en.ts`、`zhcn.ts`、`zhtw.ts` 新增 `ui.dbAdmin.*` 与迁移文案、恢复预览文案；其他语言回退英文。
- 备份/迁移面板通过现有设置页备份入口与首页备份弹窗访问，保留原有下载备份、旧 `.suibak` 恢复、配置下载。

## 三、隔离环境与 Ego Lite 复验入口

本轮所有自动化测试使用：临时目录 SQLite（每用例 `t.TempDir()`）与本机 PostgreSQL 17.10 临时集群，仅私有 Unix socket（`-h ''`，无 TCP），如 `/tmp/sui-dbadmin-pg-<pid>`，未接触现场库、2095、共享数据库或真实凭据。

供集成/规划用 Ego Lite 本地独立复验的配置方法（均使用临时目录、非 2095 端口）：

```bash
# 1) 私有 PG17 目标（仅 socket，禁 TCP；仅本地合成数据）
base=$(mktemp -d /tmp/sui-ego-pg-XXXXXX); mkdir -p "$base/data" "$base/sock"
LC_ALL=C initdb -D "$base/data" -A trust -U yuzai --no-locale -E UTF8
LC_ALL=C LANG=C pg_ctl -D "$base/data" -l "$base/pg.log" -o "-k $base/sock -h ''" -w start
psql "postgres://yuzai@localhost/postgres?host=$base/sock&sslmode=disable" \
  -c 'CREATE DATABASE sui_migrate_target;'
export SUI_MIGRATE_TARGET_DSN="postgres://yuzai@localhost/sui_migrate_target?host=$base/sock&sslmode=disable"

# 2) 面板当前库与数据目录必须完全隔离（不要让程序读到 /etc/s-ui/database.env）
panel=$(mktemp -d /tmp/sui-ego-panel-XXXXXX)
export SUI_DB_ENV_FILE="$panel/absent.env"   # 显式屏蔽默认环境文件
export SUI_DB_FOLDER="$panel/data"
export SUI_DB_TYPE=""                         # SQLite 源；若测 PG→SQLite 另设独立 SUI_DB_DSN
export SUI_DB_DSN=""
# 启动前在隔离库设置非 2095 监听端口/路径（集成/规划按发布构建入口执行；不要用现场 2095）
mkdir -p "$SUI_DB_FOLDER"
# 例如启动构建好的面板二进制后仅用临时端口访问；前端使用本树或集成构建产物
```

- 页面路径：登录（合成临时管理员，凭据不写入报告）→ 设置 → 备份，或首页“备份与恢复”→ 页面内“跨数据库迁移（快照）”：
  - 来源选“当前数据库快照”；目标 SQLite 默认可用（服务端生成，受控 `targetId` 文件位于 `$SUI_DB_FOLDER/migration-targets/sqlite-<targetId>.db`，0700 目录/0600 文件）；目标 PostgreSQL 需在面板进程环境配置 `SUI_MIGRATE_TARGET_DSN` 并重启面板，且目标必须是独立空库。
  - 勾选是否包含历史统计 → 预检：查看来源/目标、版本、表行数、排除项、冲突、来源大小/预计临时磁盘、停写/手工切换/回退提示 → 显式二次确认 → 查看校验结果；可测试取消、重复确认、刷新后最近结果。
  - 不兼容/冲突/损坏上传/旧 `.db`/未配置 PG 均显示可操作失败，不产生目标库或安全备份。
- 清理：只停止本次启动的面板 PID；`LC_ALL=C pg_ctl -D "$base/data" -m fast -w stop`；删除自己的 `$base`、`$panel` 临时目录；不清理公共进程名、不触碰共享目录。

## 四、验证证据

执行环境：macOS arm64，Go 1.27.3；隔离 PostgreSQL 17.10 私有 socket；Node/npm 按 `frontend/package-lock.json` 安装。实际命令与结果：

```bash
# 双库定向（含 data 02D 真实迁移、面板互斥、API、CLI 子进程）
BASE=$(cat /tmp/sui-dbadmin-pg-current)
SUI_TEST_PG_DSN="postgres://yuzai@localhost/postgres?host=$BASE/sock&sslmode=disable" \
  go test ./api ./service ./cmd ./cronjob -count=1
# 结果：api ok、service ok、cmd ok、cronjob 无测试文件；sqlite 与 postgres 子测试实际执行无跳过

SUI_TEST_PG_DSN="..." go test ./database -run 'TestMigration|TestOldSample|TestBackupRestoreComposite' -count=1
# 结果：database ok（复用 data 02D 迁移测试在合入后的行为；未跑 PG 原生 pg_dump 测试，见未测项）

go vet ./api ./service ./cmd ./cronjob
git diff --check

# 跨编译检查 Linux 两个发行架构（进程锁 build tag 与 API/CLI）
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/...test ./cmd  # ok
GOOS=linux GOARCH=386   CGO_ENABLED=0 go test -c -o /tmp/...test ./cmd  # ok
GOOS=windows GOARCH=amd64 go test -c -o /tmp/...test ./cmd              # ok

cd frontend
npm ci
npm test        # 25 test files / 248 tests passed
npm run build   # vue-tsc + vite build passed
```

关键定向用例：

- `service/database_admin_migration_test.go`
  - `TestDatabaseAdminMigrationSQLiteSourceSnapshotToSQLiteTarget`：快照预检字段/无路径/无 confirmToken、暂存 0700/源快照 0600、跨管理员拒绝且不消费、确认后目标 SQLite 0600 且 clients/usage(100/120, base 70/80)/stats 与原库一致、源库未变、重复确认/确认后取消拒绝、状态 `lastMigration` 与能力项。
  - `TestDatabaseAdminMigrationExcludeHistoryAndBackupSource`：排除统计时目标 stats=0 但 client_usage 保留；受管备份来源；非法备份 ID/穿越拒绝。
  - `TestDatabaseAdminMigrationUploadRestrictionsAndCancel`：`.suibak` 上传 0600 与大小、跨管理员取消拒绝且会话保留、管理员取消清理并拒绝确认、旧 SQLite 头/SQL/损坏容器拒绝且无残留。
  - `TestDatabaseAdminMigrationExpiryBusyAndFailureKeepSource`：注入 `MigrationCommitHook` 失败后源库不变、目标未激活、会话/暂存清理、失败 ID 不可复用；持锁 busy 返回忙且会话保留、释放后成功；过期后拒绝并删除暂存。
  - `TestDatabaseAdminMigrationPGTargetConfiguredEmptyOnly`：缺 `SUI_MIGRATE_TARGET_DSN` 可操作提示；不可达目标错误不含密码/DSN/路径；独立空 PG 目标成功、排除 stats、保留用量且源不变；既有/非空 PG 目标被面板拒绝且不建会话。
  - `TestDatabaseAdminMigrationPGSourceToSQLiteTarget`：当前 PG 源快照 → 服务端托管空 SQLite 目标成功，数据一致、PG 源不变。
  - `TestDatabaseAdminMigrationConcurrentConfirmOnlyOnce`：并发确认仅一次成功。
- `api/database_admin_migration_e2e_test.go`
  - Token 流程：无/错 Token 401；提交伪造 `sourcePath/targetPath/targetDsn/targetDsnEnv` 被忽略且不建伪造路径；预检安全响应无路径/DSN/confirmToken；第二管理员 Token 确认/取消被拒且会话不消费；持锁 busy 不消费，释放后确认成功；目标数据与源一致、暂存清理；重复确认/确认后取消拒绝；状态能力与最近结果；已删除管理员 Token 403（既有测试）。
  - 取消/上传：挂起取消后再确认拒绝且暂存清空；上传 `.db` 拒绝、上传合法 `.suibak` 可预检/取消；受管备份来源；非法备份 ID/缺文件/未配置 PG 拒绝。
  - 面板会话：未登录 POST 401；Cookie 登录后预检→确认→目标数据一致→确认后取消/重复拒绝→新预检取消清理。
- `service/database_operation_lock_test.go`：子进程持锁父进程繁忙、进程退出/被杀释放、锁目录 0700/锁文件 0600、既有父目录 0750/0755 模式保持不变、父目录 symlink/锁路径非目录/锁目录 symlink/锁文件 symlink/既有不安全权限均拒绝且不 chmod 原目标、外部进程持锁时定时任务跳过不推进 `nextRunAt`/不产生备份、释放后运行。
- `cmd/cli_lock_test.go`、`cmd/restore_cli_test.go`：真实独立 `go test` 子进程调用 CLI backup/restore/dbmigrate，父进程持锁时 busy 且不产生备份/目标、不在取锁前初始化当前库；restore 提示确认期间不持锁；restore busy 不创建 DB 文件、不迁移空 SQLite 文件、不改已有数据；确认期间替换备份文件被拒绝、目标数据与文件摘要不变、不生成 `pre-restore-*` 安全备份；交互取消（`n`）不建库/不改已有库；解锁后 CLI restore 正常恢复。
- 前端：`DatabaseMigrationPanel.test.ts`（预检参数/安全展示、取消、冲突禁用确认、显式确认一次、busy 错误内联保持可重试）、`DatabaseAdminPanel.test.ts`（迁移面板接入与状态）、`databaseAdmin.test.ts`（迁移确认摘要、字节/时区/校验/受控 ID）、`restoreBackup.test.ts`、i18n 编译测试。

## 五、与 data 修复的最终重测项（待集成）

- 35ecba9 的 PG 既有目标保护仍在 data 返修；本分支面板已独立拒绝 `TargetExists/Overwrite` 并只生成空 SQLite/空目标策略，不依赖前端禁用。data 最终修复合并后必须重跑：
  1. 本文件全部 `TestDatabaseAdminMigration*`、CLI/API 迁移流程，确认 data 预检/执行字段与错误语义未变（尤其 `TargetExists/Overwrite`、`ExpiresAt`、`ConfirmToken`、`MigrationCommitHook` 测试 seam）。
  2. PG 既有目标/非空目标、预检后目标或源被篡改、事务中断回滚、凭据/路径脱敏、源/目标同一现役库保护等 data 修复场景；若 data 改回允许既有目标覆盖，本面板的空目标守卫与端到端测试须同步复核。
  3. 最终 data 修复的 02A–D 业务一致性/备份恢复/失败回滚与真实 Linux 进程切换路径；本分支只验证了面板接线与调用契约，不代替 data 内部修复验收。
- 未测/范围说明：
  - 未运行真实浏览器 Ego Lite 页面端到端（仅前端组件/工具测试和构建；提供上述隔离启动/配置步骤供集成验收）、真实 Linux systemd/OpenRC 面板+独立 CLI 进程联测（仅 Linux amd64/386 交叉编译与独立进程单测）。跨主机分布式互斥未提供；flock 仅同主机同数据目录。
  - 未做 10 万规模迁移实盘（数据/临时磁盘/耗时仅来自小样与 data 合成记录）；迁移快照/上传大文件未做 100k 全尺寸压测。
  - `TestPostgresNativeBackupRestore` 等 data 原生 `pg_dump` 测试未在私有 socket-only 夹具下执行（既有 fixture 需 TCP/本地工具行为），不属于本分支改动；已执行双库受控 `.suibak`/迁移定向用例。
  - 面板不自动切换服务后端、不自动追平快照后的新写入；须停写并重新预检获取新鲜数据，手工切换/回退步骤见状态与指导文案。
  - `cmd/cmd.go` 仅获授权包裹 `dbmigrate`；`admin/setting/migrate/healthcheck` 等未加维护锁、未改动（`ParseCmd` 分发前无数据库初始化）；如需覆盖须由集成另行授权。
