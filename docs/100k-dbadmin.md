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
  - 合入 data `1517644f5c00fe513cb89d891885ec3c22da0ae9`：`81b377a`（`--no-ff --no-edit`，共同祖先 `35ecba9`，目标父链 `dd4844e→74df63b→be82573→5d78f17→b220fc7→d537da9→aeb76b6→23c5a14→c8e051a→1517644`，两侧文件交集为空）
  - v4 管理端兼容/复测整改：`b3ad28a`（稳定管理员 ID 绑定、私有目录/孤儿清理、耗时/失败语义与真实双库复测）、`135a72e`（面板/类型/三语文案）、本文件
- 范围：03D 数据库管理、定时备份、受控跨库迁移管理端与共享维护互斥；未改 `database/`、`cmd/dbmigrate.go`、`cmd/migration/`、全局 API 路由 `initRouter`、客户页面、`client` 文案、全局设置/核心、版本号、main，未 push/发布，未操作现场库、2095 或真实凭据。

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
- 结果 DTO (`MigrationResultView`)：状态/时间/安全错误、`verified`、来源与目标安全字段、`targetId`、`excluded`、`tables`、`totalDurationMs`、`targetSwitchDurationMs`、`sourceWriteStopMeasured`、`offlineSwitchRequired`、`targetMayHaveChanged`、`peakMemoryBytes`、`tempDiskBytes`、脱敏 `verification`、快照/不自动切换/不自动追平标志、停写/手工切换/回退说明；不返回 `SafetyBackup`/`TargetDisplay`/临时路径/内部异常。`stopWriteDurationMs` 不再对外作为“源停写耗时”，详见第六节。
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
npm test        # 25 test files / 249 tests passed（v4 整改后）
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

## 五、与 data 修复的最终重测项（历史记录；1517644 已合入，见第六节）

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


## 六、v4 续作：合入 1517644 的管理端兼容、身份绑定与安全整改

### 1. 合入核对与变动前原测结果

- 起点 `9da9b84cb30263869e9dcb6159f57ee867610aaf` 干净；仅执行 `git merge --no-ff --no-edit 1517644f5c00fe513cb89d891885ec3c22da0ae9`，合并提交 `81b377a`。
- 核对共同祖先 `35ecba9e4852d362dc76c2417e1365f5481d5d7e`；目标父链逐项匹配 `dd4844e→74df63b→be82573→5d78f17→b220fc7→d537da9→aeb76b6→23c5a14→c8e051a→1517644`；从共同祖先到两侧改动路径交集为空。未跟随 data 分支或合其它 SHA；未改 `database/`、`cmd/dbmigrate.go`。
- 变动前（仅合入 data、未改管理端）在隔离私有 PG17 socket + 临时 SQLite 重跑并保留结果：
  - `go test ./api ./service ./cmd ./cronjob -count=1`：api/service/cmd 通过，cronjob 无测试文件（日志 `/tmp/pre-adaptation-test.log`）。
  - `go test ./database -count=1`：仅 `TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes`（sqlite/postgres）失败，为原 data 树缺少 V2 预检正例夹具；按派单说明 integration 已修，本分支不改 `database/`（日志 `/tmp/pre-adaptation-database-test.log`）。

### 2. 稳定管理员 ID 绑定（`b3ad28a`）

- `api/database_admin.go:requireDatabaseAdmin` 复用既有会话/Token 鉴权用户名，再按 `users` 表当前行解析并返回稳定 `databaseAdminIdentity{ID, Username}`；不接收浏览器传来的 ID，不改登录/Token 核心。已删除/同名重建会得到新的 `users.id`。
- 跨库迁移：`MigrationPreflightRequest.ActorID`、`migrationSession.ActorID`、`ConfirmMigration(actorID, migrationID)`、`CancelMigration(actorID, migrationID)` 全部使用稳定 ID；预检绑定当时 ID，确认与取消按当前真实主体重验。同名重建账号不能确认/取消前人的预览，且拒绝不消费原会话与原暂存工作目录；原 ID 仍可用于测试/过期清理。
- 同库恢复预览：`api/restore.go` 的 `pendingRestore` 增加发起管理员 `actorID`；`RestorePreview` 绑定当前稳定 ID，`RestoreConfirm` 仅允许同一当前 ID，同名重建/他人确认被拒且不消费原预览/原文件，不执行还原。
- 测试：`TestDatabaseAdminMigrationBindsStableAdminIDAcrossSameNameRebuild`（服务层）、`TestDatabaseAdminMigrationRejectsSameNameRebuiltAdmin`、`TestDatabaseAdminRestorePreviewRejectsSameNameRebuiltAdmin`（API Token/真实预览上传流程），确认同名重建 ID 不同、确认/取消拒绝、目标未创建、原预览未消费。

### 3. 私有工作/目标目录与孤儿预览清理（`b3ad28a`）

- `service/database_admin_migration.go:ensurePrivateDirectory` 不再 `MkdirAll + Chmod` 既有目录且不跟随符号链接：仅当目标不存在时以 `0700` 创建并复核真实目录/属主/模式；已存在目录必须是当前用户拥有的真实 `0700` 目录，否则拒绝且不 chmod/不修改父数据目录模式（运维传入 0750/0755 数据目录保持原模式）。
- 每次预检（含受控备份来源）建立独立 `<SUI_DB_FOLDER>/migration-work/work-<48hex>` 私有目录；快照/上传文件 0600、数据层确认状态目录 `work/state`（0700）、过期标记 `.preview-expiry`（0600）均在该工作目录内；确认/取消/过期/失败清理整个私有工作目录，不再在数据根目录遗留 `.migration-state`。
- 进程重启丢失内存 timer 后：`cleanupOrphanMigrationPreviewDirs(now)` 仅清理同时满足以下条件的预览：直接位于当前安装 `migration-work` 下的 `work-<48hex>` 真实目录、属主为当前用户、目录 0700、含 0600 普通文件 `.preview-expiry`、标记 expiry 已过期超过 1 小时宽限、且不在活动会话集合；不扫描/不删除 `migration-targets`、`pre-restore-*` 安全备份、活动会话、无/损坏/宽松权限/符号链接标记目录、非匹配名称或其它文件。
- 测试：`TestDatabaseAdminMigrationPrivateDirectories` 覆盖既有父目录 0755 保持、新建 work/target/state root 0700、标记/快照 0600、既有 0755 work/target root 拒绝且不 chmod、work/target symlink 拒绝且不跟随；`TestDatabaseAdminMigrationOrphanCleanupOnlyExpiredOwnedPreviews` 模拟重启删除内存会话后仅清理已过期自有预览，验证目标、`pre-restore-*`、无关文件、无标记/损坏/不安全标记/symlink 标记目录和活动预览全部保留。

### 4. 真实耗时语义与保守执行失败（`b3ad28a` + `135a72e`）

- 适配 data 新字段：`MigrationPreflightView` 与 `MigrationResultView` 传递并暴露 `sourceWriteStopMeasured`、`offlineSwitchRequired`；结果以 `targetSwitchDurationMs` 取代误导性的“停写耗时”展示，保留旧 data 结果 `StopWriteDurationMs` 仅在服务端不使用，不再把目标写入/切换时间当作源停写证明。
- 三语（en/zhcn/zhtw）文案与面板更新：明确源停写未实测/未强制、需要离线停面板/所有写入后手工切换；预检快照不追平后续写入、不自动切换；确认弹窗摘要与预检/结果区均显示这两个真实字段。
- 确认执行错误不再假定目标未变：因 data 错误分类类型未导出，本管理端不解析英文错误串，任何 `database.RunMigration` 执行错误/未校验结果一律按保守不确定处理：`MigrationResultView{status:"failed", verified:false, targetMayHaveChanged:true, offlineSwitchRequired:true, targetId:<保留受控标识>, error:<固定安全提示>}`；不把原始内部错误、路径、DSN、安全备份路径或账号凭据回传浏览器，持久化到 `lastMigration` 并在刷新后继续提示“目标可能已写入，请先核对受控目标和源库，不自动重试/不自动切换”。失败/过期/跨管理员在预检阶段仍返回明确拒绝；只有维护锁 busy 保留原预览。
- busy 改为结构化响应：`MigrationConfirmBusy{busy:true, retryable:true}`（仍通过既有 `Msg` 封装），面板仅在 `obj.busy === true` 时保留原预览，不再解析英文文案猜测 busy/提交状态。
- 测试：`TestDatabaseAdminMigrationExecutionFailuresAreConservative` 覆盖 PG 提交响应丢失（实际已提交且目标有数据、返回失败且 `targetMayHaveChanged=true`、保留 targetId、原始哨兵/路径/密码不泄露）、SQLite 目标已切换后 consumed 状态写入失败（目标数据存在、保守失败、非重放、无内部错误泄露）；`TestDatabaseAdminMigrationExecutionErrorNeverLeaksRawInternalError` 通过 API 注入内部哨兵错误验证响应与 `lastMigration` 均脱敏、保留 targetId、面板显示“可能已写入”警示；前端组件测试覆盖结构化 busy 保留预览、失败结果警示与 targetId 显示。

### 5. 真实双库迁移与 CLI 进程锁复测

- 在隔离临时 SQLite + PG17.10 私有 socket（`-h ''` 禁 TCP）实际重跑并新增：
  - SQLite→空 PG（含统计排除、目标/源核对、非空目标再次拒绝）、PG→独立 SQLite、SQLite→独立 SQLite 快照、PG→独立空 PG 同引擎快照。
  - 受控备份 ID 来源、`.suibak` 受限上传、旧 `.db`/SQL/损坏上传拒绝、取消清理、重复/过期/跨管理员、并发确认只一次、busy 保留会话。
  - 拒绝活跃配置 PG 目标（同现役 DSN）、异构未知表 PG 目标、既有非空 s-ui 目标；错误不泄露 DSN/路径。
  - 预检后目标被占用（SQLite 路径被写入）不覆盖、PG 同 DSN 删除重建（新库身份）确认拒绝且目标空/源不变；预检后快照被替换为另一合法 `.suibak` 时确认拒绝、无目标、源不变。
  - 失败回退：data `MigrationCommitHook`/`MigrationBeforeTargetSwitchHook` 注入失败时源库不变、目标未激活/已应用按保守提示；原有排除统计/用量保留/双向数据校验继续通过。
- CLI 进程锁语义未改变并经复测：独立子进程 CLI backup/restore/dbmigrate 与面板/定时维护锁互斥；restore 预览阶段不初始化数据库、确认期间不持锁、取锁前不写库、busy/取消/文件改变无副作用；锁目录私有权限及异常路径保护测试继续通过。
- 命令与结果（隔离 PG17 socket，已停止并清理临时集群）：
  - `SUI_TEST_PG_DSN=... go test ./api ./service ./cmd ./cronjob -count=1` → api/service/cmd ok，cronjob 无测试文件（日志 `/tmp/final-go-test.log`）。
  - `SUI_TEST_PG_DSN=... go test ./database -run 'TestMigration|TestOldSample|TestBackupRestoreComposite|TestSuibak' -count=1` → database ok（日志 `/tmp/final-database-targeted.log`）。
  - `go test -race` 定向：service 迁移并发/过期/busy/同名重建/孤儿清理/进程锁；api 同名重建/执行错误脱敏/恢复预览同名校验/维护锁；cmd CLI busy/文件改变/进程锁 → 全部通过。
  - `go vet ./api ./service ./cmd ./cronjob`、`git diff --check` 通过；`GOOS=linux GOARCH=amd64|386 CGO_ENABLED=0 go test -c ./cmd` 均通过。
  - `cd frontend && npm test` → 25 文件 / 249 用例通过；`npm run build`（vue-tsc + vite）通过。

### 6. 遗留与边界

- 合入的 data 树仍缺 integration 已修的 V2 预检正例夹具，`go test ./database` 全量仅该已知用例失败；本分支未改 `database/`，集成合并 integration 修复后重跑该用例及全套迁移/恢复。
- Windows 编译受 data 侧 `syscall.Stat_t`/`O_NOFOLLOW` 限制，已知不在定制 Linux 发行范围，未修；Linux amd64/386 已编译检查。
- 真实浏览器 Ego Lite 页面、Linux systemd/OpenRC 面板+CLI 联调与 10 万规模迁移实盘仍未在本轮执行；沿用第三节隔离配置步骤复验，面板不自动切换/不追平，需停写后手工切换与回退。
- 跨主机不提供分布式互斥（flock 仅同主机同安装数据目录）；执行失败因 data 未导出可靠错误分类而一律按“目标可能已写入”保守提示，可能对确实未触碰目标的失败也提示核对（按派单要求不解析英文错误串猜测）；如 data 后续导出稳定类型，可在不改变浏览器语义前提下细化提示并补测。

## 七、v4 复审续作（从 3e75789 起，无新合入）

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `3e75789ef96ce382354c67ee4eafa4689e77e182`；本轮未合入任何 SHA，未改 `service/user.go`、`database/`、全局路由、客户页面/文案、集成测试、版本号或发布配置。
- 分项提交：
  - `be9bd70`：umask 敏感测试夹具显式设置/核对模式。
  - `a3e71e8`：受管备份根目录安全校验与测试。
  - `702b006`：迁移孤儿扫描复用维护锁、同库恢复预览内容重验与测试。
  - 本文件提交。

### 1. umask 077 红灯夹具修复（`be9bd70`）

- 规划独立归档 `backups/s-ui-custom-dbadmin-review-3e75789/` 的原始红灯（已保留）：`v4-standalone.log` 仅 `TestDatabaseAdminMigrationOrphanCleanupOnlyExpiredOwnedPreviews:740`（`work-cccc...` 被当作过期孤儿删除，因 `.preview-expiry` 夹具 `os.WriteFile(...,0644)` 被 umask 077 掩成 0600，从而满足“0600 可证明过期”分支）与 `TestDatabaseOperationLockRejectsUnsafePathsAndPreservesParentMode:282`（symlink target 夹具 `os.WriteFile(...,0640)` 被掩成 0600 而断言期望 0640 未变）失败；`v4-umask022.log` 同两例通过。
- 仅修改这两个测试夹具：`os.WriteFile` 后显式 `os.Chmod` 到预期 0644/0640 并立即核对夹具模式；未改原断言、未改全局 umask、未在生产代码增加任何 chmod 绕过。两处失败与修复后的完整包复跑结果见 `/tmp/final-v4fix-umask077.log` 与 `/tmp/final-v4fix-umask022.log`（均通过）。

### 2. 受管备份根目录安全统一（`a3e71e8`）

- `service/database_admin.go` 新增 `managedBackupRootPath(create bool)`：
  - 父数据目录允许已有 0750/0755 等运维模式并保持原样；若父目录缺失仅在写操作时以 0700 创建，父目录必须为真实目录（拒绝 symlink/非目录）。
  - 受管 `backups` 根必须为当前用户拥有的真实 0700 目录；已存在 symlink、普通文件、非当前用户属主、非 0700 模式一律拒绝且**不 chmod/不更改**。
  - 读操作（列表/下载/状态/预检备份来源）传 `create=false`，根目录不存在返回空/未找到且绝不创建目录；新建根 0700，新建备份临时/最终文件 0600。
- `listManagedBackupFiles` 校验根后逐项 `Lstat`（不跟随），只接受自有普通 0600 文件，跳过 symlink 文件；`ManagedBackupPath` / `OpenManagedBackup` 先校验根再校验叶子非 symlink、普通、自有 0600；`rotateScheduledBackups` 在列出前及每次删除前重新校验根与叶子，只删除自有 scheduled-* 0600 文件；`GetStatus` 与迁移 `backup` 来源经相同校验，拒绝时不读取外部样本。
- 测试 `service/database_admin_backup_root_test.go`：
  - `TestManagedBackupSymlinkRootRejectedWithoutReadingOrDeletingExternalFiles`：根 symlink 指向外部 0755/0700 目录（含受控命名 manual/scheduled 合法 `.suibak` 样本），手动备份、定时备份、列表、轮换、`ManagedBackupPath`、`OpenManagedBackup`、迁移预检、状态全部拒绝；外部文件列表/内容/0600 模式/目录模式 0755/0700 不变，父数据目录 0755 不变，无暂存遗留。
  - `TestManagedBackupUnsafeRealRootRejectedWithoutChmod`：真实 0755 根、根位置普通文件均拒绝且原模式/内容不变。
  - `TestManagedBackupSymlinkFileSkippedNeverReadOrDeleted`：合法根内 symlink 受控命名文件被列表跳过、路径/下载/预检拒绝、轮换不删除；外部目标不变；随后正常手动备份成功且 symlink/外部文件不变。
  - `TestManagedBackupReadDoesNotCreateRootAndParentModesPreserved`：读操作不创建缺失根；父目录 0750/0755 下正常备份成功，父模式保持、新根 0700、新文件 0600。

### 3. 迁移孤儿扫描互斥与同库恢复预览重验（`702b006`）

- 迁移孤儿扫描：`service/database_admin.go` 抽出非阻塞 `tryAcquireDatabaseOperation()`（进程内 TryLock + 同安装 flock）供 `WithDatabaseOperation` 与清理复用；`cleanupExpiredMigrationSessions` 清理内存过期 pending 后调用 `cleanupOrphanMigrationPreviewDirs`，后者自身先尝试维护锁，锁被占用或不确定时直接跳过扫描（不阻塞请求、不等待、不创建嵌套锁）。`ConfirmMigration` 执行 `RunMigration` 期间始终持有维护锁，因此即使会话已从 map 移除且可控时钟已越过过期+宽限，`GetStatus`/其它清理也不会删除运行中工作目录；锁空闲时（含进程重启后）仍按原有“自有私有 work-<48hex>+0600 过期标记+1h 宽限”规则清理真孤儿；不扫描公共 tmp 或其它安装目录。
- 测试 `TestMigrationOrphanCleanupSkipsWhileRunInProgressAndSkipsCrossProcessBusy`：用 data `MigrationBeforeApplyHook` 将确认卡在执行中，推进可控时钟超过 expiry+grace：`GetStatus` 限时返回且不删运行中工作目录；同时第二个确认返回 busy 不消耗，取消另一预览快速成功；释放钩子后执行成功、目标 0600、运行目录最终清理。随后模拟重启遗留真孤儿，外部子进程持锁期间 `GetStatus` 不删该孤儿，子进程退出释放锁后 `GetStatus` 清理成功。
- 同库恢复预览：`api/restore.go` 的 `pendingRestore` 记录预览时文件整包 SHA256 `fingerprint` 与 `manifest`；`RestoreConfirm` 在原管理员校验及取得维护锁/消费一次性预览后、调用 `RestoreBackup` 前执行 `revalidatePendingRestore`：重算整包指纹必须一致、重新 `database.InspectBackup` 与预览 manifest 逐项相等、复用 `database.CheckRestoreCompatibility` 重验同库兼容、再核对指纹。失败不调用 `RestoreBackup`/不写库、不产生 `pre-restore-*` 安全备份、清理暂存并消费该预览；busy 不消费、重复确认拒绝、原管理员绑定（含同名重建拒绝）保持。
- 测试 `api/restore_preview_safety_test.go`：`TestRestoreConfirmRejectsReplacedBackupAfterPreview` 预览备份 A 后将暂存上传替换为另一份合法备份 B，实时库置为独立哨兵数据后确认被拒，原数据未被 A/B 覆盖、无安全备份、暂存删除、预览已消费、重复确认拒绝；替换为损坏内容同样拒绝且不写库。既有 busy/重复/同管理员/同名重建用例继续通过。

### 4. 本轮验证与遗留

- 隔离环境：临时 SQLite + 本机 PG17 私有 socket（`-h ''` 禁 TCP）临时集群；已停止并删除临时集群。按任务无需重复前端与全仓构建。
- 命令与结果：
  - `(umask 077; go test ./service ./api ./cmd ./cronjob -count=1)` 与 `(umask 022; go test ./service ./api ./cmd ./cronjob -count=1)`（均带 `SUI_TEST_PG_DSN`）→ service/api/cmd 全部通过，cronjob 无测试文件。
  - `go test -race` 定向：service 备份根/孤儿运行态/过期清理/锁异常路径/执行失败保守结果/并发确认；api 替换恢复预览/恢复 busy/过期/同名重建；cmd CLI restore busy/确认期换文件 → 全部通过。
  - `go vet ./service ./api ./cmd ./cronjob`、`git diff --check` 通过。
- 遗留边界：合入 data 树仍缺 integration 已修的 V2 预检正例夹具（`database` 全量仅该已知用例失败，本分支不改 `database/`）；Windows data 编译限制不在范围；未实测真实浏览器/Linux 服务/10 万规模（本轮未要求）；执行失败仍按保守“可能已写入”提示，不解析英文错误串；受管备份根/迁移私有目录依赖当前用户拥有 0700 且不跟随 symlink，既有运维目录权限不被修改。

## 八、V5 恢复确认绑定（合入 8cbc94d 后修复外层→内层 TOCTOU 缺口）

### 1. 合入核对

- 起点 `73e5e85c6fd5c14ed6977de634b79bb6a2918282`（干净）即 `git merge-base --all HEAD 8cbc94db02a09fec542667677f42e8f3c1c87ed8` 唯一共同祖先，且为 8cbc94d 祖先。
- 目标核验：`5741155a3ea80c7966661cc7bcf4865d5e3b6328` 双亲为 `80d21ee7186722b68109c69cc03966f7ef4d6292` + `d86e16242671717e8a1d4fe27c8d647d92969e85`；后续 `e5e0476→d5f8b20→8cbc94d`；相对原树 `api/restore.go`、`cmd/restore.go` 无变化。
- 仅执行 `git merge --no-ff --no-edit 8cbc94db02a09fec542667677f42e8f3c1c87ed8` 得合并提交 `31c8bd59b3e3b9a420499512056b0899781060d9`，双亲 `73e5e85 + 8cbc94d`；合并后树 SHA 与 8cbc94d 完全相同（`b794ba86f9e310d3d54f4f5c0b9940d6c7902bf5`），工作区无冲突/未合其他 SHA。
- 历史夹具：校验 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-schema-fixtures/VERIFY.txt`（三份 SHA256 均 OK）后复制到本树忽略目录 `tmp/dbadmin-v5-fixtures/` 并再次校验，测试设置 `SUI_SCHEMA_FIXTURE_DIR` 指向副本；未修改原件/未提交夹具。

### 2. 缺口与红绿复现

- 原缺口：`api/restore.go` 外层在锁内完成整包指纹、manifest 与兼容性重验后调用 `database.RestoreBackup(path)`；`cmd/restore.go` 在指纹/InitDB/再次指纹后也调用 `database.RestoreBackup(path)`。`RestoreBackup` 内部重新 `InspectBackup(path)` 后才生成用于内层流校验的清单；在最后一次外层检查结束到内层首次 Inspect 之间若把路径换成另一份合法包 B，内层只保护 B 而不保护用户确认的 A。
- 用不可运行开关的包内 nil 测试接缝复现（`api/restore.go:afterRestorePreviewRevalidate`、`cmd/restore.go:afterRestorePreviewRevalidate`，生产恒为 nil，不读环境/请求/参数），在原调用链上运行红灯：
  - API Cookie HTTP（`/tmp/v5-confirm-red-api.log`）：`current/before_confirm`、`legacy16/before_confirm` 已被外层层拦住通过；`current/after_revalidate` 与 `legacy16/after_revalidate` 在最后外层校验后替换为合法 B，旧实现 `restoreConfirm` 返回 `success:true` 并恢复 B（生成 safetyBackup），红灯确认缺口。
  - CLI 子进程（`/tmp/v5-confirm-red-cli.log`）：`TestCLIRestoreConfirmedRejectsPostRevalidateSwapCurrentAndLegacy` 的 current 与 legacy16 均被旧 CLI 接受并输出 `restore completed` + `safety backup:`，恢复 B，红灯确认缺口。
- 红灯保留：未修改旧测试断言；修复只改变生产调用链并新增专属测试。

### 3. 修复实现

- `database/suibak.go`（仅授权范围）：
  - 保留旧接口 `RestoreBackup(path string)` 原行为与签名，内部委托 `restoreBackup(path, nil)`。
  - 新增 `RestoreBackupConfirmed(path string, confirmed *BackupManifest) (RestoreResult, error)`：要求非空确认清单并在入口深拷贝 `Excluded`/`Tables`，把不可变确认清单贯穿到后续执行：
    1. 对当前路径执行单次现有 `InspectBackup` 流校验；与确认清单逐字段 `reflect.DeepEqual`（含 payload SHA256、payloadBytes、全部表及行数、Excluded、backend、schemaVersion、createdAt、SchemaLayout、format/version）；不等即返回 `backup file changed after confirmation; refusing to restore`，不进入事务、不写安全备份/不清空目标/不动序列、不返回成功。
    2. 兼容性及后续归一化/导入均使用该确认清单（不再用后续新 Inspect 清单替换）：旧 16–19 表无布局包绑定的是**原旧清单**，由现有 `normalizeLegacyBackup` 在隔离 staging 归一化生成内部 s-ui-20 清单并走现有单次导入流复验；当前 20 表包走现有 fast path。
    3. 复用既有内层 `restoreBackupInTransactionOnDB` 在打开原始/归一化流前对 `openedManifest` 与确认清单的比对，以及导入流 SHA256、长度、表行数校验；没有整包读内存、没有新增无休止 path 重复 hash，也没有新窗口。
  - `RestoreResult.Manifest` 仍返回现有语义：成功旧包返回归一化后的当前清单；失败替换返回已确认清单与错误。
- `api/restore.go`：保留预览整包 SHA256 指纹、manifest 深比较与兼容性重验；确认时在维护锁内先按现有逻辑校验/消费一次性预览，再通过不变测试接缝后调用 `database.RestoreBackupConfirmed(pending.path, &pending.manifest)`，将预览确认的原清单传入执行。失败继续经 `databaseAdminError` 返回非成功清晰错误，不触发重启。
- `cmd/restore.go`：保留取锁前仅用 `InspectBackupFile` 无库预览/确认期间不持锁/`WithDatabaseOperation` 锁内重验/指纹再核/后 `InitDB` 顺序；最后调用 `database.RestoreBackupConfirmed(input, manifest)`，将预览确认原清单传入执行；失败打印 `restore failed:` 非零退出，不产生安全备份/不清空目标/序列不变，仍不产生取锁前目标文件。
- 一次性确认/跨管理员/锁 busy/取消语义保持不变：busy 不消费预览；确认成功或失败替换后消费；CLI 取消不建库；CLI 先锁后 InitDB。

### 4. 复测证据

- 环境：umask 077、临时 SQLite、本树临时 PG17.10 私有 Unix socket 禁 TCP、独立 `SUI_DB_ENV_FILE`/`SUI_DB_FOLDER`、`SUI_SCHEMA_FIXTURE_DIR` 指向校验后的夹具副本；每用例隔离库/目录，临时 PG 集群已停止清理。API 以真实 `/api/login` Cookie HTTP 验证（SQLite），API PG Token 在本树仍不计通过。
- 新测试：
  - `database/restore_confirmed_test.go`（SQLite+PG 双库）：当前 20 表与 legacy16 旧清单的 `RestoreBackupConfirmed`；外部在调用前换 B、在 wrapper Inspect 后经 `RestoreBeforeOpenHook` 换 B 均拒绝且目标/旧幂等/序列/安全备份不变；保持 A 原样恢复成功、legacy 内部归一化为 s-ui-20 且旧清单绑定成功、安全备份有效、nil 清单拒绝。
  - `api/restore_confirmed_http_test.go`（真实 Cookie HTTP 登录）：current A/B、legacy16 A/B 分别覆盖 `before_confirm`（预览后确认前替换）与 `after_revalidate`（最后外层校验后替换）均非成功、目标标记/旧幂等/序列不变、无新增 `pre-restore-*` 安全备份、确认消费且重复确认拒绝；锁 busy 保留预览、过期/取消不写目标；current 原包成功产生 safetyBackup 并核对 s-ui-20 清单。
  - `cmd/restore_confirmed_cli_test.go`（独立子进程真实 CLI）：current/legacy16 post-revalidate 替换 B 非零退出且无目标变化/无安全备份/序列不变；legacy16 预确认阶段替换在锁内重验被拒；legacy16 原包成功恢复并产生可检安全备份；既有 CLI busy 不建库/不改库、取消不建库、确认等待不持锁、替换文件拒绝等原测试继续通过。
- 命令结果（日志）：
  - 红：`/tmp/v5-confirm-red-api.log`、`/tmp/v5-confirm-red-cli.log`（旧代码在 post-revalidate 替换下恢复 B）。
  - 绿：`/tmp/v5-confirm-db-green.log`（`umask 077; go test ./database -count=1` 含 PG + fixtures 全通过，20s）、`/tmp/v5-confirm-api-cmd-green.log`（`umask 077; go test ./api ./cmd -count=1` 全通过）、`/tmp/v5-confirm-service-green.log`（V5 `TestIntegrationV503` 双库通过）、`/tmp/v5-confirm-api-verbose-green.log`（Cookie HTTP 当前/历史三包成功+歧义拒绝+新替换/busy/成功 case）、`/tmp/v5-confirm-cmd-verbose-green.log`（CLI 等待/busy/取消/前后阶段替换/legacy 成功）。
  - 定向 `-race`：`/tmp/v5-confirm-db-race.log`、`/tmp/v5-confirm-api-race.log`、`/tmp/v5-confirm-cmd-race.log` 全通过。
  - `go build ./database/... ./api/... ./cmd/... ./service/...`、`go vet ./database ./api ./cmd ./service`、`git diff --check` 全通过（未构建嵌入 `web/html` 的整仓二进制，该目录按规则不检出）。

### 5. 后续恢复成功/结果未知的 cache、selection 与核心重载交接

- 本轮明确不接入尚未合入的 `InvalidateClientSelections`，未改 core/全局缓存/前端。
- 恢复成功时：API 仍按既有路径在 `RestoreConfirm` 成功后调用延迟 SIGHUP `triggerRestart` 重载面板；CLI 打印 `restore completed` 与安全备份路径，需由运维重启/重载服务以读取新库。`InvalidateClientSelections` 合入后，应在确认恢复成功且新库可读后（API 在重启/重载前或重启初始化时、CLI 在退出前提示/服务启动时）清空 client selection 与其他库派生缓存，避免旧库选择继续服务；核心重载仍走既有 SIGHUP/服务重启，不由本确认包装直接启动核心。
- 结果未知/失败时：本确认包装在任何文件替换/校验/导入失败时返回明确非成功，事务回滚或未进入，不自动重试、不切换；调用方不得据此清空 selection 缓存或假定新库生效。若未来出现“已提交但响应丢失”的不确定结果，应先按既有安全备份/源库核对实际状态，再人工决定是否重载核心/清缓存；在拿到确定成功前不得自动清 selection 或执行第二套切换。

## 九、确认清单空排除数组复制修正（`slices.Clone` 保持 nil/空原状）

### 1. 复审红灯与根因

- 规划在 `backups/s-ui-custom-dbadmin-review-871b2f0/empty-excluded.log` 复现：把校验过的 `01f-16.suibak` 私有副本清单仅加显式 `"excluded":[]`、payload 原样，预览成功，但未换包 `restore -yes` 报 `backup file changed after confirmation; refusing to restore`；原缺省清单 rc=0。
- 根因：`database/suibak.go` 的确认清单复制使用 `append([]string(nil), confirmed.Excluded...)`，把非 nil 空切片（JSON `[]` 反序列化结果）复制成 nil；随后 `InspectBackup` 重新解析得到非 nil 空切片，`reflect.DeepEqual` 因 nil/空表示差异误判为换包。`Tables` 使用同类 `append([]BackupTableInfo(nil), ...)` 存在相同隐患。
- 本轮先在 `/tmp/v5-confirm-evidence`（本树忽略目录）复现红灯：
  - `red-db-explicit-empty.log`：当前包与旧 16 表包显式空 `excluded:[]` 均误拒；缺省 nil、非空 `["stats"]` 正常。
  - `red-cli-explicit-empty.log`：实际独立 CLI 子进程对 `01f-16.suibak` 私有副本加显式 `"excluded":[]`（payload 校验未变）未换包恢复失败；缺省与非空排除成功。
  - `red-api-explicit-empty.log`：真实 Cookie HTTP 登录预览成功、确认显式空 `excluded:[]` 报 `backup file changed after confirmation`。
- 私有夹具：再次校验 `tmp/dbadmin-v5-fixtures/VERIFY.txt` 三份原件 SHA256 均 OK（`tmp/v5-confirm-evidence/fixture-verify.log`），生成仅清单含显式 `"excluded":[]` 且 payload 字节/SHA256 不变的私有副本（`tmp/v5-confirm-evidence/explicit-empty-fixture.log`、`01f-16-explicit-empty-excluded.suibak`）；未修改历史原件。

### 2. 修复（仅 `database/suibak.go` 确认清单复制）

- 使用 Go 标准库 `slices.Clone` 增加 `cloneBackupManifestForRestore(confirmed *BackupManifest)`：
  - `slices.Clone(nil)` 返回 nil，`slices.Clone([]T{})` 返回非 nil 空切片，保持 JSON 缺省与显式空数组的原始表示；`Excluded` 与 `Tables` 均使用 `slices.Clone`，深拷贝独立 backing array。
- `restoreBackup` 以该 helper 替换原来的 `append(nil, ...)` 复制；不改 `reflect.DeepEqual` 比较、不放宽实际比较、不拒绝空数组、不改 hash/清单/归一化/旧接口与预览/API/CLI 接线，不做多余校验。当前包与旧 16–19 表包仍绑定原确认清单并走既有单次归一化/导入流复验。
- 新增 `database/restore_confirmed_clone_internal_test.go`：直接覆盖 nil、空非 nil、非空 `Excluded`/`Tables` 的 nilness 与独立复制；扩展 `database/restore_confirmed_test.go`、`api/restore_confirmed_http_test.go`、`cmd/restore_confirmed_cli_test.go` 覆盖缺省 nil、显式 `[]`、非空 `["stats"]` 的数据库/实际 CLI/真实 Cookie HTTP 正向路径，保留原 A→B 替换拒绝（内外层）、当前/旧包、busy/取消/目标不变/安全备份/一次性用例断言不变。

### 3. 复测证据（umask 077、临时 SQLite、私有 PG17 socket 禁 TCP）

- 绿日志均在树忽略目录 `tmp/v5-confirm-evidence/`：
  - `green-db-umask077-pg.log`：`TestRestoreBackupConfirmedExcludedManifestRepresentations`（SQLite+PG：当前/旧包、缺省 nil、显式 `[]`、非空排除）、`TestCloneBackupManifest...`、`TestRestoreBackupConfirmedBindsCurrentAndLegacyManifest`（A→B 前后替换拒绝 + 原包成功安全备份）、`TestSchemaCompatRestoreTOCTOUAfterValidation`、`TestSchemaCompatLegacyLayoutRestoreAndNormalization` 全通过。
  - `green-cli-umask077.log` / `green-api-umask077.log`：实际独立 CLI 子进程与真实 Cookie HTTP 的缺省/显式空/非空排除恢复全部成功（含 legacy 16 fixture、安全备份）；原替换拒绝/busy/取消/当前成功用例继续通过。
  - `race-db.log`、`race-api.log`、`race-cli.log` 定向 `-race` 全通过。
  - `go build ./database/... ./api/... ./cmd/... ./service/...`、`go vet ./database ./api ./cmd ./service`、`git diff --check` 通过。
- 未重复整包矩阵、前端与全仓构建；未改 API/CLI/05/schema/其他工作树/历史原件；API PG Token 在本树仍不计通过。

### 4. 恢复结果未知与旧快照交接补充

- 明确：恢复结果未知或失败时，不可把旧快照/旧库缓存当作有效状态继续写入。后续组合树须先隔离旧库相关的可写选择（client selection/路由选择等）和缓存，核实实际数据库状态（成功/失败/安全备份）后再恢复服务；本轮不改接线、API/CLI、05、schema 或其他工作树。

## 十、V6-A：合入 V6 候选，进程内 API 请求隔离与恢复结果分类

### 1. 合入核对

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `58d65f5c1ebd7d96649f049771f05a5915717583`。
- 仅执行授权合并 `git merge --no-ff --no-edit 7b45011dae583ecfb50c829d8d8583e2ff736960`，无冲突、无其他 SHA 合入。
  - `git merge-base --all HEAD 7b45011` 唯一为 `58d65f5c1ebd7d96649f049771f05a5915717583`；`9795aa3^{tree}` 与合并前 HEAD 树相同（`cd504e050de4c54d1fc62c64c240ee116eeead8d`）。
  - 目标父链核对：`516d823→0cf238a→326e890→5c44f40→b388bbb→86839a2→cb4aaa0→7b45011`。
  - 相对合并前共 68 个改动文件（V5.1 集成测试/文档、V6 客户 API/UI、service/client* 与 user、两个 handler、接缝测试/文档）；`git diff --name-only HEAD..7b45011 -- database cmd` 为空，未改 data 的 `database/` 或 `cmd/`。
  - 合并提交 `9445e6b5ef6d1dc749a97c7cba9b1236912885f3`，双亲 `58d65f5c... + 7b45011d...`；合并后树 SHA `42a3c7e1e0aadb7f0cae65baf5e11957d3df7082` 与 `7b45011` 树相同；合并后工作区干净。
- `7b45011` 是含红灯的 V6 候选，不是通过版本：原 `TestIntegrationV604RestoreFrozenSelectionInvalidation` 在 SQLite/PG 两库均失败，旧选集和 cursor 恢复后仍返回 HTTP 200（归档证据 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-v6-7b45011/independent-race.log`：selection 读 `[1]`、cursor 读 `[2]`）。本轮不修改该测试，按原断言修绿。

### 2. 实现

- 新增 `api/restore_fence.go` 共用请求隔离与故障状态：
  - 路由判定使用 Gin 真正命中的完整路由模板、方法与 action 参数精确匹配（`POST` + `c.FullPath() == <base>/:postAction` + `action ∈ {restoreConfirm, importdb}`），不使用路径包含/前缀猜测；只把同库恢复确认与原始 SQLite importdb 归为切换，`restorePreview`、备份、旧 `getdb`、迁移预检/独立空目标确认及全部客户资源路径均为普通共享请求。
  - 两个路由组 `api/apiHandler.go`、`api/apiV2Handler.go` 均在鉴权中间件之前注册 `databaseSwitchFenceMiddleware`，覆盖新旧资源、POST/PATCH/DELETE、旧 save/import/换绑/读取以及 Cookie/Token 两种鉴权，从主体解析前保持到整个 handler 返回。
  - 普通请求只取共享计数，可并行；切换请求非阻塞获取独占槽：有在途普通请求或已有切换时立即返回 `another database operation is in progress`（不消费预览、不排队、不等待）；切换期间新普通请求同样被非阻塞拒绝；无重入（第二切换直接 busy）、无固定延时屏障。保持既有 `WithDatabaseOperation` 调用顺序（API fence → 维护锁），无锁序反转；busy 仍在取锁处保留预览，锁内复验与一次性确认语义不变。
  - 成功后仍在独占与维护锁内调用 `service.InvalidateClientSelections()` 并清理全部待确认恢复预览（`clearPendingRestores`：在 `pendingRestoreMu` 下停 timer、删除表项，解锁后删除暂存文件；当前请求的 `defer os.Remove` 也在维护锁回调返回前执行）。失败分类前不清理其它有效预览。
  - 故障隔离状态 `blocked/blockedMessage` 持久保留在进程内：一旦置位，后续普通和切换请求均被明确提示人工核实并拒绝；不提供运行时自动解锁/重试开关。`resetDatabaseSwitchFenceForTest` 仅为测试内无环境/请求入口的状态清理，生产恢复必须人工核实并重启进程。
- 新增 `database/restore_uncertain.go`（仅该小文件，未改 data 的 suibak/schema/migration 文件）：`IsMigrationCommitUncertain(err)` 用 `errors.As` 识别既有 `migrationCommitUncertainError`，不解析英文错误文案。
- `api/restore.go`：
  - 成功提交后立即在维护锁回调/切换独占内失效旧 client selection、续页会话并清理所有旧恢复预览；成功响应保持原 `{safetyBackup, manifest}` 约定。
  - `RestoreBackupConfirmed` 返回不确定 Commit 类型时：按保守结果处理，失效旧选择与预览、置故障隔离、返回固定“outcome uncertain / manual verification / do not retry”提示，不泄露内部错误或路径，不调用重启；实际可能已提交的数据由运维核实。
  - 确定未写入的校验失败与明确回滚（非不确定类型错误）不失效选集、不清理其它预览、不隔离，也不触发重启。
  - `triggerRestart` 同步错误不再忽略：数据库已提交时仍保留失效/清理结果，返回固定“已恢复但重启调度失败，需人工核实并手动重启、不要重试”非成功提示并对进程置故障隔离，不泄露原始异常；异步 SIGHUP 调度成功仍保留原成功响应，但仅表示已调度，不等于重启或核对成功。
- `api/apiService.go` 仅 `ImportDb` 入口：
  - 进入维护锁前预检 PostgreSQL 模式与非 SQLite 文件头：这些可证明未写盘的情况保持原错误，不失效选集、不隔离。
  - 入口预检后 `database.ImportDB` 无阶段信号，任何非 nil 错误均无法证明是否已替换/是否已回滚成功，按保守策略失效旧选择/清理旧预览、置故障隔离并返回固定“import outcome uncertain / manual verification / do not retry”提示，不泄露原始异常；未改 `database/backup.go`（若下轮要精确区分“有效 SQLite 但非 s-ui 库”等写前校验失败，需先协调新增窄阶段信号）。
  - `database.ImportDB` 返回 nil 即已替换：即使随后 `EnsureSubscriptionShortCodes` 失败，仍先失效旧选择并清理旧预览，再置故障隔离并返回固定“已导入但后置步骤失败，需人工核实并手动重启、不要重试”提示；不再当作未替换/可重试。`ImportDB` 内部同步重启错误同样落入保守分支，异步 SIGHUP 调度成功不等于已完成重启核对。
  - 用包内 `ensureSubscriptionShortCodesAfterImport` 测试接缝模拟写完后失败；生产始终调用真实 `service.EnsureSubscriptionShortCodes`。
- 新增 `service/restore_fence_hooks.go`：仅把既有 `clientSingleAfterLoadHook` / `clientBatchAfterVerifyHook` 包成测试可用的暂停适配器，生产保持 nil，不读取请求/环境/运行时配置，用于跨包 API 集成测试构造真实在途 PATCH/批写屏障。
- 说明：本轮仅实现进程内 API 层在途请求隔离与结果分类，不实施 V6-B，不宣称整机切库安全。

### 3. 测试与证据（umask 077、临时 SQLite、PG17 私有 Unix socket 禁 TCP）

- 夹具：使用树内忽略副本 `tmp/dbadmin-v5-fixtures/`，已与 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-schema-fixtures/VERIFY.txt` 三份 SHA256 逐一核对一致；历史包测试设置 `SUI_SCHEMA_FIXTURE_DIR` 指向该副本。PG 使用临时私有 socket 集群 `/tmp/sui-dbadmin-pg-*`（`-h ''` 禁 TCP，运行后停止删除），独立临时 `SUI_DB_FOLDER`/`SUI_DB_ENV_FILE`；未接触现场库、2095、真实凭据或共享服务。
- 原红灯修绿：`TestIntegrationV604RestoreFrozenSelectionInvalidation`（测试未修改）SQLite/PG 两库均由原 HTTP 200 变为拒绝，见 `tmp/v6a-evidence/v6-red-test-green-pg.log`；原归档红灯见上述 `independent-race.log`。
- 新增 `api/restore_fence_test.go`（SQLite + PG17 双库真实 Cookie 登录与真实数据库 Token 双入口）：
  - 在途 PATCH（Token 发起）阻止 Cookie restore、在途批量写（Cookie 发起）阻止 Token restore：切换非阻塞 busy、预览与文件保留、并发普通读取仍成功，写完成后重试恢复成功。
  - 独占段内 Cookie/Token 普通读取、selection、PATCH、批写，以及重入 restoreConfirm 与 importdb 全部 busy 拒绝；其它待确认预览不被重入请求消费；独占恢复成功后旧预览清空、文件删除、确认拒绝，普通 API 恢复可用。
  - 成功恢复后：旧 selection、selection cursor、显式 IDs cursor 在两入口均失效；旧 selection 的未执行批写被拒；另一待确认预览文件与 timer 被清理且确认拒绝；成功响应保持 `safetyBackup` 与 `s-ui-20` manifest；恢复后新 selection 正常服务，同一 ID 读到恢复后的不同数据（备份中的旧名称而非恢复前变更名称）。
  - 真实提交后回报丢失（`database.MigrationCommitFunc` 先 Commit 再返回错误）：两库、两入口响应均明确 uncertain/manual verification/do not retry、不泄露原始错误或路径、不调用重启；数据库实际已提交；旧选集与预览清理；随后 Cookie/Token 普通 GET/PATCH、重试 restoreConfirm、importdb 持续被隔离拒绝；测试内重置后才确认旧 selection 已失效、新 selection 可用。
  - 明确回滚（`MigrationCommitHook` 注入）与写前校验失败（预览文件被替换）：原选集仍可用、无关待确认预览保留且后续可成功、不触发重启/隔离。
  - `triggerRestart` 同步报错：恢复已提交、响应明确已恢复但重启调度失败需人工核实/手动重启/不重试、不泄露原始错误；旧选择与预览已清理，后续两入口请求持续隔离拒绝。
  - 旧 SQLite importdb 实际 HTTP 上传（Cookie 与 Token 两入口）：同 ID 数据被替换、旧选集与旧预览清理/拒绝、新选集可用、成功不隔离不失效鉴权；`EnsureSubscriptionShortCodes` 写完后失败：数据库已实际替换、旧选集/预览仍清理、响应明确已导入但后置失败需人工核实/手动重启/不重试、不泄露原始错误、后续持续隔离拒绝；非法文件头预检失败保持错误且不失效选集/预览、不隔离。
  - 所有故障隔离测试仅在完成断言后调用包内测试状态重置函数以便同进程后续用例运行；生产无自动或 API 解锁路径。
- 实际命令与结果（日志保留在树忽略目录 `tmp/v6a-evidence/`）：
  - 定向双库（含原红灯、新隔离/失效/故障/导入用例）：`SUI_TEST_PG_DSN=... go test ./api -run 'TestRestoreFence|TestRestoreInvalidates|TestRestoreUncertain|TestRestoreDefinite|TestRestoreRestart|TestImportDB|TestIntegrationV604RestoreFrozenSelectionInvalidation' -count=1 -v` → 全通过；实际日志路径为 `tmp/fence-api-targeted-pg.log`（V6-A 交付文本中误写为 `tmp/v6a-evidence/fence-api-targeted-pg.log`，未为改文件名重跑；`tmp/v6a-evidence/v6-restore-groups-pg.log` 覆盖 V6 三组接缝、`tmp/v6a-evidence/v6-red-test-green-pg.log` 覆盖原红灯两库、`tmp/v6a-evidence/race-api-fence.log` 覆盖定向 race）。
  - 原 V6 四组双库与 V5/V5.1/旧恢复回归：`SUI_TEST_PG_DSN=... SUI_SCHEMA_FIXTURE_DIR=... go test ./api ./service ./cmd ./cronjob -count=1`（umask 077）→ api ok 8.131s、service ok 24.296s、cmd ok 1.298s、cronjob 无测试文件（`full-packages-umask077-pg.log`）。
  - `go test ./database -count=1`（umask 077 + PG DSN）→ database ok 17.519s（`full-database-umask077-pg.log`；本树全量 database 已通过，未再复现旧 V2 夹具失败）。
  - 定向 `-race`：`go test -race ./api -run 'TestRestoreFence|TestRestoreInvalidates|TestRestoreUncertain|TestRestoreDefinite|TestRestoreRestart|TestImportDB|TestIntegrationV604RestoreFrozenSelectionInvalidation|TestCookieHTTPRestoreConfirmed|TestRestoreConfirmRejectsReplacedBackupAfterPreview' -count=1`（umask 077 + PG DSN）→ ok 19.792s（`race-api-fence.log`）。
  - `go build ./api/... ./database/... ./service/... ./cmd/...`、`go vet ./api ./database ./service ./cmd ./cronjob`、`git diff --check` 全通过。

### 4. V6-B 交接（本轮只调查并记录，不实现）

- 管理员 Cookie/Token 缓存刷新：
  - 现有接入点：`web/web.go:initRouter` 每次 `webServer.Start` 读取恢复库的 `settings.secret`（`SettingService.GetSecret`）构造 `cookie.NewStore`，并 `api.NewAPIv2Handler` → `ReloadTokens` 从 `tokens` 表重新加载内存切片；`app/app.go:RestartApp` 是 Stop/Start，SIGHUP 后约 3 秒才触发，期间当前进程仍使用旧 `APIv2Handler.tokens` 与旧 cookie store secret。`api/session.go` 的 Cookie 只有 `LOGIN_USER` 用户名，未绑定稳定 user ID/session 版本；`api/database_admin.go:requireDatabaseAdmin` 每次按用户名查当前库 users 行（同名重建可得到新 ID，但旧 Cookie 本身仍可能以新身份通过）。
  - 旧 Token 测试夹具：`api/apiv2_e2e_test.go`（`test-valid-api-token-32-chars!!`）与 `api/client_resource_test.go`（`client-resource-api-token-32chars!!`）都是插入 `model.Tokens` 行后调用真实 `ReloadTokens()`，不是内存注 Token；后续可直接复用并扩展“恢复后旧 Token 被删除/替换/同名重建”场景。
  - 后续风险：恢复成功响应到 SIGHUP 完成之间旧 Token/旧 Cookie 仍可用；SIGHUP 调度失败/重启失败或 `ReloadTokens` 失败时缓存不刷新；`RestartApp` 不是原子事务，Stop/Start 中途失败可能留下部分服务停机。需在独占切换内确定性地刷新/撤销管理员 Cookie 与 Token 缓存、处理 reload 错误，并补真实 Token 生命周期双库测试；本轮未改 `service/user.go` 或 web/api 鉴权缓存。
- 迁移预览失效：
  - `service/database_admin_migration.go` 有内存 `migrationSessions` map、TTL timer、确认 token、私有 `migration-work` 目录与 `lastMigration` 持久化设置；`api/restore.go` 仅清理同库恢复预览。恢复/importdb 切换后旧迁移预检/确认不能跨库，需要按同类锁边界停止 timer、清理暂存、作废确认 ID，并补跨库切换后的拒绝测试；本轮未改迁移代码。
  - 如要精确区分原始 importdb 的有效 SQLite 写前校验失败（例如非 s-ui 库）而避免保守隔离，需要协调者在 `database/backup.go`/API 边界授权窄阶段信号；本轮按授权仅做保守处理，未改该文件。
- CLI 独立进程与离线互斥/应用生命周期：
  - 现有 `cmd/restore.go`/`cmd/backup.go`/`cmd/cmd.go` 通过 `service.WithDatabaseOperation` 的文件 flock 与面板维护操作互斥，但 CLI 是独立进程，无法清空正在运行面板的 `clientSelections`、fence 隔离状态、Cookie/Token 缓存；面板 API fence 也不能感知 CLI 的磁盘替换。CLI 恢复后 `SIGHUP` 只作用于原 API 进程，不能通知 CLI 进程；SIGHUP `RestartApp` 只原进程 Stop/Start，且 `app.Start` 不重新 `database.InitDB`。需要同安装离线互斥/停服切换、面板生命周期（停核心/子服务/cron/HTTP）与重新核对数据库文件的协议。
- 后台 cron/订阅/旧流量与核心停启：
  - API fence 只覆盖 HTTP 请求，不覆盖后台 `cronjob`（`WALCheckpointJob`、`depleteJob`、`resetTrafficJob`、`statsJob`、`dynamicLimitJob`、定时备份仅自身走维护锁）、`sub.Server` 订阅请求、核心 `core` 旧连接与旧配置应用；这些可能在恢复期间继续读写旧库或使用旧快照。SIGHUP 的 Stop/Start 发生在维护锁之外并延迟约 3 秒，失败/部分失败与重启后核心状态尚无验证协议。需全局停写/停服屏障、核心与订阅重启健康核对后再恢复流量；当前不宣称整机切库安全。
- 其它残留：旧 `Save/import` 命名锁与 05 统一提交后应用链未在本轮改动；进程内隔离/故障状态不持久化，完整人工核实路径仍需下一轮与管理员缓存刷新、迁移预览失效、后台停止和核心启停一起收口。`resetDatabaseSwitchFenceForTest` 仅测试使用，生产不得提供自动解锁开关。


## 十一、V6-B1：切换后管理员身份切换、迁移预览失效与原始导入阶段

### 1. 起点与日志路径澄清

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `9f5ccc7cf643bda55f9435c591657956089feb34`；本轮未合入任何 SHA。
- V6-A 交付日志澄清：实际定向日志在 `tmp/fence-api-targeted-pg.log`（含 `TestRestoreFence*`、`TestRestoreInvalidates*`、`TestRestoreUncertain*`、`TestRestoreDefinite*`、`TestRestoreRestart*`、`TestImportDB*` 与原 `TestIntegrationV604RestoreFrozenSelectionInvalidation` 两库），不是交付文本写的 `tmp/v6a-evidence/fence-api-targeted-pg.log`；`tmp/v6a-evidence/v6-restore-groups-pg.log` 覆盖 V6 三组接缝（该命令正则未含原红灯测试名），`tmp/v6a-evidence/v6-red-test-green-pg.log` 单独覆盖原红灯两库，`tmp/v6a-evidence/race-api-fence.log` 覆盖含原红灯/恢复/导入的定向 race。未为补文件名重跑 V6-A。
- 本轮边界：只做 HTTP `restoreConfirm` / 原始 `importdb` 成功或确定失败路径的进程内授权切换、全部面板迁移预览失效、原始 `ImportDB` 最小阶段信号；跨进程 offline 互斥、未知结果跨进程持久阻断、切换意外崩溃窗口仍归 B2，未实现。

### 2. 管理员 Cookie 会话代际与 Token 刷新

- 新增 `api/session_state.go`：安装私有会话状态位于 `<SUI_DB_FOLDER>/.s-ui-session/state.json`，独立于数据库、数据库备份和 `settings.secret`。
  - 目录由本进程在缺失时创建为 `0700`；已存在目录必须为当前用户拥有、非符号链接的真实 `0700` 目录；父数据目录允许已有运维权限且不 chmod。
  - 状态文件必须是当前用户拥有、非符号链接、`0600` 普通文件；解析 `version=1`、`generation>0`、32 字节 auth/enc key（base64）。异常类型/权限/属主/损坏内容一律失败关闭（不自动 chmod、不跟随链接）。
  - 首次创建以 `0600 O_EXCL` 写入并 `fsync`；切换时先推进内存代际（即使后续校验/持久化失败也先使旧 Cookie 失效），再校验目录/文件与签名密钥不变，以临时文件 `0600` + `fsync` + 原子 rename + 目录 `fsync` 更新 generation；调用方在任一步失败时隔离进程并返回人工核实提示。
  - `web/web.go:initRouter` 的 Cookie store 改为使用 `api.PanelSessionStoreKeys()` 返回的安装私有 auth/enc key，不再用 `settings.secret` 签名/加密管理 Cookie；`service/subscription.go` 仍使用 `settings.secret`，未修改或破坏订阅密文/短码。`web.NoRoute` 继续经 `api.IsLogin` 检查。
  - Cookie 会话新增 `LOGIN_GENERATION` 字段（与用户名一起由私有 auth/enc key 保护，不含明文口令/hash）；`SetLoginUser` 写入当前代际；`GetLoginUser`/`IsLogin`/`/api` 的 `checkLogin`/`requireDatabaseAdmin`/`web.NoRoute` 共用内存缓存的当前代际校验。普通请求不读盘、不新增每请求管理员扫描；状态按数据目录缓存。
  - 普通非切换重启（含缓存清空后的新 router/新进程从磁盘读取）保留同密钥和代际，remember-me Cookie 继续有效；成功切换原子推进代际后，旧 Cookie（两个浏览器、旧副本重放、同名重建、同 ID、同签名 secret、旧备份恢复、重建 router/清缓存后）统一 401 或 NoRoute 重定向，必须重新登录；新登录 Cookie 使用新代际。
- Token 刷新：
  - `api/auth_switch.go` 在 `APIHandler` 与 `APIv2Handler` 的 `restoreConfirm` / `importdb` 入口设置切换认证 hooks；两个路由组均触发同一刷新流程，并在 API 独占段与维护锁内、成功提交数据库后、独占结束前完成。
  - `APIv2Handler.reloadTokensAfterDatabaseSwitch` 先清空旧 `tokens` 内存切片，再调用真实 `LoadTokens` + JSON 反序列化后一次性发布；加载/解析失败不会保留旧缓存。`loadTokensForDatabaseSwitch` 仅作为测试内失败注入接缝，生产恒走真实 `service.UserService.LoadTokens`/token 行。没有注入内存 Token。
  - 刷新后严格以切换后数据库为准：旧库独有、被删除、过期（含 expiry>0 已过期）与孤儿（`Preload("User")` 无用户）Token 均 401；目标库有效 Token（含 `expiry=0`）仍可用；目标库同名重建用户/Token 由真实用户行解析。
  - 刷新错误在已提交后返回固定“database was restored/imported, but administrator authentication could not be refreshed; manual verification and re-login are required (do not retry ...)”非成功提示（不泄露内部异常/路径），置进程隔离，清空旧 Token 缓存并使旧 Cookie 失效；不会伪报恢复/导入未提交，不自动重试。正常 `ReloadTokens`（改密/增删 Token 后）原行为保留；切换专用严格路径负责清除旧缓存。
- 会话代际/密钥失败关闭测试：fresh 创建权限、0755 目录、符号链接目录/状态文件、状态文件路径为目录/普通文件、0644 状态文件、损坏 JSON、父目录符号链接、缓存代际不每请求读盘、advance 遇文件篡改失败但仍推进内存代际；以及 production keys 下普通重启 remember-me、NoRoute 检查、切换后旧 Cookie/NoRoute 拒绝与新登录成功。

### 3. 迁移预览失效

- `service/database_admin_migration.go` 新增 `InvalidateMigrationPreviewsAfterDatabaseSwitch()`：在 `migrationSessionsMu` 下取出并删除全部面板 `migrationSessions`、停止各自 timer，解锁后仅调用现有安全 `removeMigrationWorkDir` 删除各自受管 `work-*` 目录，并清空内存 `DataToken`/`WorkDir`。
- `api/restore_fence.go:invalidateAfterDatabaseSwitch` 现同时调用 `service.InvalidateMigrationPreviewsAfterDatabaseSwitch()`；该点覆盖成功切换、uncertain Commit、导入未知/已提交后失败、认证刷新失败、restart 失败和 Ensure 写完后失败等隔离点。
- 不删除：managed backups、恢复安全备份 `pre-restore-*`、迁移目标 `migration-targets`、用户源文件、非本面板 `migrationSessions` 的其它目录（测试创建无关 `work-<48hex>` 目录和 marker 验证保留）。
- busy 维护锁、确定回滚、写前校验失败不经过该失效函数，因此保持原迁移预览/工作目录；旧 `databaseMigrationConfirm`/`databaseMigrationCancel` 即使在切换后以同稳定 actorID 重新登录也返回 `unknown or expired migration request`，不能跨库确认或取消。
- `TestV6BRestoreMigrationPreviewCleanupAndPreservation` 覆盖 busy 保留、明确回滚保留、成功后清理并保留安全备份/managed 备份/无关目录、重登后旧 confirm/cancel 拒绝；`TestV6BImportDBClearsMigrationPreviews` 与 `TestV6BRestoreUncertainCommitClearsMigrationPreviews` 覆盖 importdb 与不确定恢复同一失效点清理。

### 4. 原始 ImportDB 阶段信号与分类

- `database/backup.go`（仅原始 `ImportDB` 结果阶段及必要测试）新增：
  - `ImportDBStage`：`ImportDBStageBeforeWrite`（可证明未触碰现场：配置错误/PostgreSQL 模式、非 SQLite 文件头、Seek/临时文件/复制错误、`validateImport` 有效 SQLite 但非 s-ui 库或不完整/损坏）；`ImportDBStageRolledBack`（触碰现场后显式 fallback 恢复成功：rename 回退 + `reopen` 成功）；`ImportDBStageCommitted`（已完成替换与 `InitDB`，随后 `SendSighup` 同步报错）；`ImportDBStageUnknown`（触碰现场后无法证明安全回滚：rename/恢复 fallback 失败或 reopen 失败等）。
  - `ImportDBError{Stage, Err}` 保留原始错误文本并 `Unwrap`；`ImportDBErrorStage(err)` 用 `errors.As` 取阶段，不解析错误文案。`reopen`/`restoreFallback` 仅增加返回是否成功以支撑阶段判定，WAL/fallback/生命周期行为未扩写，已有风险留给 B2。
- `api/restore_fence.go` 移除 V6-A 的重复 API 预检 `precheckImportDBFile`，`ImportDb` 直接调用真实 `database.ImportDB`（`importDatabaseFile` 仅为测试阶段注入接缝，生产恒为真实函数）：
  - `BeforeWrite` / `RolledBack`：保持原错误响应（包含“Not an s-ui database”“PostgreSQL mode cannot import”等真实校验信息），不失效 selection/恢复预览/迁移预览，不清 Cookie/Token，不隔离，旧业务继续可用。
  - `Unknown`：失效 old selection/恢复预览/迁移预览，清空旧 Token 缓存并推进会话代际，置隔离，返回固定 import outcome uncertain / manual verification / do not retry 提示，不泄露内部错误。
  - `Committed`（`ImportDB` 写完但重启调度失败）：失效/清理同上，置隔离并返回固定“已导入但 restart 调度失败，需人工核实/手动重启/不重试”提示；不当作未替换、不自动重投。
  - `ImportDB` 返回 nil 后：先失效旧选择/恢复预览/迁移预览，再刷新管理员 Cookie/Token；随后 `EnsureSubscriptionShortCodes` 失败仍按已提交处理，失效清理隔离并返回固定已导入/后置步骤失败提示，不泄露原始错误；认证刷新失败同样按已提交后失败隔离，不伪报未提交。两个切换动作始终保持 API fence → `WithDatabaseOperation` → 提交 → 失效/清理/认证刷新的顺序，无锁序反转。

### 5. 测试与证据（umask 077、临时 SQLite、PG17 私有 Unix socket 禁 TCP）

- 夹具：`tmp/dbadmin-v5-fixtures/` 与 `VERIFY.txt` 三份 SHA256 全部 `OK`（`tmp/v6b1-evidence/fixture-verify.log`），历史包测试设置 `SUI_SCHEMA_FIXTURE_DIR` 指向该副本；PG 临时集群 `/tmp/sui-dbadmin-pg-*` 仅私有 socket、`-h ''` 禁 TCP，运行后停止删除；未接触现场/2095/真实凭据/其他树/main。
- 先红（新测试在原实现上真实 HTTP 失败）：
  - `tmp/v6b1-evidence/red-v6b-tests-dual.log`（SQLite+PG）：旧 Cookie 恢复后仍 200、旧 Token 仍可用、同名/同 ID 旧 Cookie 仍认证、旧迁移 preview confirm 仍成功、有效 SQLite 非 s-ui 被误判 import uncertain 并隔离、明确回滚被误判 uncertain。
  - `tmp/v6b1-evidence/red-existing-tests-new-contract.log`（新实现后、授权测试更新前，SQLite+PG 整包 api）：精确列出 V6-A 旧 Cookie 继续使用的失败点（均位于特批的 `api/restore_fence_test.go` 与 `TestIntegrationV604RestoreFrozenSelectionInvalidation`；无其他原测试失败）。
- 再绿（授权测试独立更新：仅在 `api/restore_fence_test.go` 与 `api/integration_04_clients_test.go:TestIntegrationV604RestoreFrozenSelectionInvalidation` 成功切换后先断言旧 Cookie 401/重放拒绝，再真实重新登录同身份继续原 selection/cursor/batch/预览具体业务拒绝；未放宽任何原断言，未改其他原测试）：
  - 新测试 `api/restore_identity_test.go` + `api/restore_identity_extra_test.go` 覆盖：双浏览器 Cookie 立即失效、旧 Cookie 重放、同名重建/同 ID/新管理员、重建 router、Cookie 与 Token 两路由触发认证切换；两个浏览器/双库 Token 矩阵（保留 expiry=0/未来、删除/旧库独有/过期/孤儿、删除初始 Token、目标新 Token）、真实 LoadTokens/ReloadTokens；Cookie 路由与 Token 路由 importdb 认证切换；Token 刷新失败（Cookie restore 与 Token importdb）已提交后隔离、清旧缓存、不泄露内部错误、不伪报未提交；服务端真实 session state 权限/类型/损坏/父链接失败关闭、remember-me 正常重启、NoRoute 与 handler 旧 Cookie 拒绝；`ImportDB` 写前拒绝（PG/坏头/有效 SQLite 非 s-ui）、真实 explicit rollback（crafted SQLite 通过 `validateImport` 后在 `MigrateDb` 失败并成功 fallback）、Committed/Unknown seam 阶段隔离、原始导入成功/Ensure 写完后失败、认证刷新失败；迁移预览 busy/rollback 保留、成功/不确定/importdb 清理、旧 confirm/cancel 重登拒绝、无关目录/备份保留。
  - `tmp/v6b1-evidence/green-v6b-tests-dual-final.log`：全部 `TestV6B*` 双库/双路由通过（SQLite+PG）。
  - `tmp/v6b1-evidence/green-v6b-tests-dual.log` 保留早前完整通过记录；`tmp/v6b1-evidence/green-v6b-tests-dual-partial.log` 为中间运行记录。
  - `tmp/v6b1-evidence/full-packages-umask077-pg.log`：`(umask 077; SUI_TEST_PG_DSN=... SUI_SCHEMA_FIXTURE_DIR=... go test ./api ./service ./database ./cmd ./cronjob ./web -count=1)` → api ok 18.953s、service ok 36.929s、database ok 27.260s、cmd ok 2.730s、cronjob/web 无测试文件；含原 V5/V5.1、V6 四组、新旧恢复、鉴权、全部新 V6-B1 测试。
  - `tmp/v6b1-evidence/green-api-full-dual.log`：更新授权测试后单独整包 api 双库通过（11.933s）。
  - 定向 `-race`：`tmp/v6b1-evidence/race-api-v6b1-pg.log`（`go test -race ./api -run 'TestV6B|TestIntegrationV60|TestIntegrationV50|TestIntegrationV503|TestRestore|TestCookieHTTPRestore|TestImportDB|TestLogin|TestTokenLifecycle|TestAPIv2'`，双库+fixtures，ok 63.087s）；`tmp/v6b1-evidence/race-database-v6b1-pg.log`（新 ImportDB stage + 恢复/兼容/Postgres 拒绝用例，ok 4.117s）；`tmp/v6b1-evidence/race-service-migration-pg.log`（迁移定向 race，ok 6.454s）。
  - `go build ./api/... ./database/... ./service/... ./cmd/... ./web/...`、`go vet ./api ./database ./service ./cmd ./cronjob ./web`、`git diff --check` 全通过。

### 6. B2 未覆盖与保留风险

- 跨进程/离线互斥与停服切换、CLI 恢复/导入与运行中面板的隔离、切换意外崩溃/持久阻断标记、未知结果跨进程重启后的自动阻断仍属 B2：本轮隔离状态 `databaseSwitchFence.blocked` 仍是进程内状态；`advancePanelSessionGenerationAfterSwitch` 持久化失败时仅推进内存代际并进程隔离，重启后可能从旧状态文件复活旧代际；认证刷新失败后若跨进程重启也不会保留进程隔离标记（Cookie 代际通常已持久前进，但 Token/隔离判断仍应人工核实）。不得把这些进程内保证宣称为跨进程持久保证。
- 原始 `database.ImportDB` 既有的 WAL checkpoint/关闭连接/`removeSidecars`、秒级时间戳 fallback 命名、fallback 恢复生命周期与崩溃窗口未在本轮扩写；仅补充最小阶段信号与提交后/回滚判定，后续离线生命周期与跨进程互斥由 B2 继续。
- SIGHUP 仍是异步延迟重载原进程，不是新进程也不等于核心/订阅/缓存核对成功；后台 cron/sub/旧流量/核心停启仍不在此本轮 API fence 内，后台与核心停写屏障、CLI offline 模式及迁移预览/管理员缓存的跨进程一致性归属 B2。
- 普通请求的既有 `requireDatabaseAdmin` 稳定 user ID 查询、订阅密文/短码和旧业务凭据保持原协议；未改 `service/user.go`、`service/subscription.go`、`service/setting.go`、模型、前端、app、CLI、cron、core、计费及既有 `database` suibak/schema/migration 文件。测试注入的 `loadTokensForDatabaseSwitch`/`importDatabaseFile` 为包内测试接缝，生产恒走真实实现，不读取请求/环境/运行时配置。

## 十二、V6-B1 同进程授权一致性收口（多 router Token 代际与磁盘会话状态复验）

### 1. 起点与红灯

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `5b6c6b2178f5409babb128d42ff1d48e2ed6c200`；未合入任何 SHA，未改 database/service/web/CLI/订阅/其他模块/既有测试。
- 红提交 `b6b2e69`（仅新增 `api/restore_identity_coherence_test.go`，在原实现上真实 HTTP 双库红灯）：
  - `tmp/v6b1-evidence/red-coherence-dual.log`（SQLite+PG）与 `red-coherence-sqlite.log`：
    1. 同一安装、同一 DB 下两个真实 router/handler 都通过真实 DB+`ReloadTokens` 验证旧 Token 200；Cookie 入口或 Token 入口任一切换后，未触发切换的旧 router 仍用旧缓存接受旧库独有 Token 200（`router2`/`router1` 失败）。
    2. Token 刷新失败后 handler 再调用 abandon 发生第二次 session generation 推进写入：磁盘 generation 从 g 变 g+2，测试要求恰好 g+1 失败。
    3. 磁盘同 authKey 不同 encKey、或磁盘 generation 已为 g+3（> g+1）时，`advancePanelSessionGenerationAfterSwitch` 仍返回成功并覆盖原文件（红灯）。
- 现有 V6-B1 的刷新失败/旧 Cookie/迁移清理测试未修改；补丁后继续通过。

### 2. 同进程多 router Token 授权代际（`api/auth_switch.go`、`api/apiV2Handler.go`）

- 新增进程内共享原子 `panelTokenEpoch`（初始化 1）；每个 `APIv2Handler` 内存缓存带 `tokenEpoch` 字段并与 `tokens` 同受 `tokensMu` 保护。`findUsername` 在扫描本地缓存前校验 `tokenEpoch != 0 && tokenEpoch == currentPanelTokenEpoch()`，代际不匹配直接 401；普通请求只做一次原子读 + handler 自身 RLock 扫描，不读盘、不扫 DB，普通请求仍并行。没有全局强引用保存旧 handler。
- 正常 `ReloadTokens` 与切换刷新复用同一套真实路径：`loadTokensSnapshot` 调用真实 `ApiService.LoadTokens()` + JSON 解码；`publishTokensAtEpoch(startEpoch, tokens)` 持锁发布，发布前校验当前进程 epoch 仍等于加载开始 epoch。迟到旧 `LoadTokens`（正常 ReloadTokens 或切换刷新在 epoch 改变后才完成）一律丢弃，不会发布成新代际。`loadTokensForDatabaseSwitch` 接缝签名保持，仅测试可模拟失败，生产仍走真实加载/解码/发布。
- 正常 `ReloadTokens` 失败语义保留：`LoadTokens`/JSON 失败记录日志并返回，不替换当前缓存；同代际下旧行为仍是保留现有可用 Token，而旧 epoch 缓存因代际不匹配继续 401（测试 `TestV6BCoherenceNormalReloadTokensFailureKeepsCurrentCache`）。
- 切换授权 hooks 改为单请求一次性状态（`databaseSwitchAuthHooksFor`）：
  - `refresh`：仅首次调用生效；先推进一次进程 Token epoch，再清空入口 handler 缓存并真实重载切换后 DB 的 Token，再推进一次 session generation。Token 加载与 session 推进在同一过渡内分别尝试一次；任一失败清空入口 Token 缓存并返回第一错误，不进入成功态。
  - `abandon`：若尚未 refresh（uncertain/unknown/committed 等）则推进一次 Token epoch、清空入口缓存并推进一次 session generation；若此前 refresh 失败则直接返回，绝不重试/追加第二次 session generation 写入去掩盖第一错误；若此前 refresh 成功而后续 Ensure/restart 失败，则只清空入口 Token 缓存用于隔离，不再写第二次 session generation。
  - 结果：刷新失败场景磁盘 generation 恰好 g+1；session 写入失败场景磁盘原件保持不变且无第二次写。
- 切换后行为：触发切换的 router 以新 epoch 发布目标库有效 Token；同进程其它旧 router 的缓存仍为旧 epoch，所有 Token 立即 401（旧库独有 Token 不再通过；目标 Token 在旧 router 上也不会被过时代际缓存偷偷接受，需显式 `ReloadTokens()`/重建 router 后才加载目标 Token）；重建 router 或新 handler 通过真实 `NewAPIv2Handler → ReloadTokens` 加载目标 Token。显式回滚/写前失败不推进 epoch/session，两个 router 的旧 Token、Cookie、generation 保持原状。
- 实际 web 生命周期边界：生产 `web.Server.Start` 在 SIGHUP/重启时先 `Stop` 旧 HTTP server 再重建 router，不会长期同时服务两个监听器；测试中的多 router 用于验证旧 router 仍被调用/路由重建/迟到加载等窗口下的同进程一致性，不代表已有生产多监听事故。本设计仅覆盖同一进程内授权代际；跨进程/CLI/离线场景仍归 B2。

### 3. 磁盘会话状态完整复验与 FIFO 非阻塞（`api/session_state.go`）

- `advancePanelSessionGenerationAfterSwitch` 在内存先推进 generation（失败时旧 Cookie 也在内存失效）后，重新验证目录并读取完整磁盘状态：
  - 解析并校验 `authKey` 与 `encKey` 字节均与缓存完全一致（不再只比 authKey）；
  - 要求磁盘 `generation` 与缓存基线 g 完全一致；磁盘为 g+1 以外的值（含 > g+1）或任何 key/generation 不一致都返回错误；
  - 所有验证都在写临时文件/rename 之前完成，失败时不覆盖、不回退、不 chmod 原文件，保留原件字节/权限/类型；调用方进入人工核实隔离。
  - 测试 `TestV6BCoherenceSessionStateAdvanceRejectsDiskMismatch` 覆盖同 authKey 不同 encKey 与磁盘 generation=g+3：返回错误、原件字节/0600 不变、内存 generation 大于 g、旧 Cookie 401、磁盘仍为被篡改状态而非我们写入的 g+1。
- 修复 `O_NOFOLLOW` 打开窗口阻塞风险：`readPanelSessionStateFile` 使用 `O_RDONLY|O_NOFOLLOW|O_NONBLOCK` 打开，Lstat 后若路径被换成 FIFO，open 立即返回而非等待不存在的 writer，随后 `f.Stat()` 因非普通文件拒绝。测试通过 nil 生产接缝 `beforePanelSessionStateOpenForTestHook` 在 Lstat 与 open 间确定性替换成 FIFO，验证 advance 在限时内返回错误、FIFO 保持、内存 generation 前进；另测已存在 FIFO 的新加载失败关闭。
- 刷新/session 写入失败测试：切换时先将状态文件 chmod 0644 使 advance 验证失败；响应为固定认证刷新失败提示，磁盘字节/0644/原 generation 均不变（无重试写/掩盖），内存代际前进、旧 Cookie 与两个 router 的旧 Token 均失效；`TestV6BSessionStateSecurityRememberMeAndFailClosed` 等既有普通重启 remember-me、权限/类型失败关闭用例继续通过；`settings.secret`/订阅密文未改。

### 4. 复测证据与结果（umask 077、临时 SQLite、PG17 私有 Unix socket 禁 TCP）

- 夹具副本 `tmp/dbadmin-v5-fixtures` 三份 SHA256 全部 OK（`tmp/v6b1-evidence/fixture-verify-coherence.log`）；PG 集群 `/tmp/sui-dbadmin-pg-SxJoDw` 仅私有 socket、`-h ''` 禁 TCP，运行后停止删除；未接触现场/2095/真实凭据/其他树/main。
- 红：`tmp/v6b1-evidence/red-coherence-dual.log`（SQLite+PG 真实 HTTP，4 个测试组失败：Cookie/Token 两 router 旧 Token、刷新失败 g+2、两种磁盘状态错配）。
- 绿：
  - `tmp/v6b1-evidence/green-coherence-and-v6b-dual.log`：`SUI_TEST_PG_DSN=... go test ./api -run 'TestV6BCoherence|TestV6B' -count=1 -v`（umask 077）→ 全 PASS、0 FAIL、0 SKIP；双库真实 HTTP 覆盖 Cookie/Token 两 router 切换、旧/重建 router、刷新失败、明确回滚、迟到普通/切换 LoadTokens、FIFO、session 写失败、正常 ReloadTokens 失败语义，并复跑全部原 V6-B1 测试（无跳过）。
  - `tmp/v6b1-evidence/full-api-coherence-fix.log`：`SUI_TEST_PG_DSN=... SUI_SCHEMA_FIXTURE_DIR=... go test ./api -count=1`（umask 077）→ ok 15.540s。
  - `tmp/v6b1-evidence/full-api-coherence-fix-verbose.log`：同命令 `-v` → 顶层测试 **78 PASS / 0 FAIL / 0 SKIP**，PASS ok 13.949s。
  - `tmp/v6b1-evidence/race-api-coherence-fix.log`：`SUI_TEST_PG_DSN=... go test -race ./api -run 'TestV6BCoherence|TestV6B|TestTokenLifecycle' -count=1`（umask 077）→ ok 39.897s。
  - `go build ./api/... ./web/...`、`go vet ./api ./web`、`git diff --check` 全通过。
- 提交：`b6b2e69` 红灯回归测试（新文件）；`7f71d79` 修复实现与补充回归测试；本文件为文档提交。原已有测试未修改，未改 database/service/web/CLI/订阅/其他模块/核心。

### 5. 遗留边界（B2）

- 仍不提供跨进程/离线互斥、CLI 恢复/导入与运行中面板一致性、切换意外崩溃窗口持久阻断、认证刷新失败跨进程持久隔离；进程内 `blocked`/Token epoch 不落盘。`advance` 持久化失败只保证当前进程内存代际前进与进程隔离，重启后仍可能需要人工核实（见第十一节）。
- 原始 ImportDB 的 WAL/fallback/生命周期风险、后台 cron/订阅/旧流量/核心停启与 SIGHUP 异步重载未在本轮扩展；多 router 测试仅验证同进程授权代际，不代表生产存在多监听器问题。

## 十三、V6-B2a：同安装运行面板与 CLI restore 离线互斥

### 1. 起点与边界

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `e4d9cd76518141ba04cd5790e3dffcee03c75859`；未合入任何 SHA，未改 database/service 业务/订阅/web/其他模块，未改既有测试。
- 本轮只做**入口互斥**：运行中的面板进程（`main.go:runApp`）与 CLI `restore` 确认后的离线执行共享同一安装私有内核锁。B2b 的持久恢复意图/崩溃核对、CLI 恢复后运行面板管理 Cookie 代际刷新、后台 cron/订阅/计费停写、原始 ImportDB WAL/fallback 生命周期均未在本轮实现或宣称解决；不得用进程内 API cache invalidation 或 SIGHUP 重启信号冒充离线锁。

### 2. 锁文件与共用校验实现

- `service/database_operation_lock_unix.go` 将既有 `.s-ui-locks` 0700 / 锁文件 0600 / 非符号链接 / 普通文件 / 当前用户属主 / 非阻塞 `flock` / 退出自动释放校验抽为单一 `acquireDatabaseLockFile(fileName, lockLabel, busyErr)`，既有维护锁 `.database-operation.lock` 文件名、模式和 `ErrDatabaseOperationInProgress` 语义保持不变；新增独立固定文件 `.runtime-offline.lock`，复用同一套路径/权限/属主/flock 校验，未复制实现、未引入依赖；锁文件不删除，数据目录既有权限模式不被 chmod。
- 新增窄锁助手 `service/database_operation_lock_runtime.go`：
  - 导出 `AcquireDatabaseRuntimeLock()`（`runApp` 使用）与 `AcquireDatabaseOfflineRestoreLock()`（CLI restore 确认后使用），共用同一 `.s-ui-locks/.runtime-offline.lock` 内核锁和进程内 `TryLock`；busy 返回 `ErrDatabaseRuntimeActive`（提示停止运行面板或等待离线恢复完成）。
  - 与维护锁完全独立：面板运行期只持有 runtime/offline 文件锁，不持有维护锁，因此正常维护备份/API 管理操作仍可在运行期取得维护锁；测试已验证 runtime 锁持有期间同安装 CLI backup 成功。
  - `database_operation_lock_other.go` 对不支持 flock 的平台返回 `ErrDatabaseLockUnsupported`，不为新锁伪造 no-op 成功；原维护锁跨平台旧行为未改动。

### 3. 面板运行入口（`main.go:runApp`）

- 在 `newRuntimeApp()/app.Init()/InitDB` 之前非阻塞获取运行锁；获取失败 `log.Fatal` 明确非零退出，绝不启动 app/InitDB/网络服务。锁在 `app.Start()`、信号循环期间持续持有；SIGHUP `RestartApp()` 的 Stop/Start 全程不释放；SIGTERM 仅在 `app.Stop()` 完成后从 `runApp` 返回时由 defer 释放，不存在释放后继续访问 DB 的路径。
- `newRuntimeApp` 是包内生产默认 `app.NewApp()` 的测试接缝（nil 之外只由自建测试子进程覆盖），用于在不启动真实端口/核心/静态前端资产的前提下验证真实 `runApp` 的锁生命周期；真实默认入口的锁定拒绝也在独立子进程中验证（锁被占用时在 InitDB 前退出、不创建 DB 文件/会话目录）。未触碰真实服务/2095/公网。
- 异常退出/被 kill 时由内核释放文件锁，无需也无法依赖 PID/端口/文件存在性；锁文件本身保留不删。

### 4. CLI `restore` 接入（`cmd/restore.go`）

- 保持原有无副作用预览（`backupFingerprint`/`InspectBackupFile`/`CheckRestoreCompatibility`/范围打印）和交互确认；取消 `n` 仍直接返回 0，不取得任何锁。`-yes` 也在确认后才进入执行段。
- 新增 `runConfirmedRestoreWithLocks`：确认后先非阻塞 `AcquireDatabaseOfflineRestoreLock()`，失败打印 `restore failed: ...` 并返回非零（提示停止运行面板或等待离线恢复完成），不进入 `WithDatabaseOperation`/复验/`InitDB`/安全备份/结果输出，不产生数据库或 Cookie 副作用；取得离线锁后再取原 `WithDatabaseOperation` 维护锁，包住原锁内复验、`InitDB`、再次指纹核对、`afterRestorePreviewRevalidate` 测试接缝、真实 `RestoreBackupConfirmed` 与结果/安全备份输出；defer 释放离线锁后 `restoreDb` 才 `os.Exit`，维护锁 busy 同样先释放离线锁再非零退出。
- 保留原确认清单绑定、A→B 替换拒绝、历史包归一化/安全备份、失败分类和退出码；在线 HTTP `restoreConfirm`/`importdb` 不抢运行锁（运行面板本身已持有 runtime 锁，仍只用维护锁与 API fence）。其他 CLI 子命令本轮未改。

### 5. 测试与证据（umask 077、临时 SQLite、PG17 私有 Unix socket 禁 TCP）

- 红提交 `03e12bdb01bea6aba6a18197257cb1631f0e7e5c`（仅新增红灯测试 `main_runtime_lock_test.go` 与 `cmd/restore_offline_lock_test.go`，真实失败记录）：
  - `tmp/v6b2a-evidence/red-main-runtime-lock.log`：旧 `runApp` 未检查运行锁，进入 `app.Init`/InitDB（创建临时 DB/未报告锁忙）。
  - `tmp/v6b2a-evidence/red-cli-offline-lock.log`：旧 CLI restore 在 raw runtime 锁被占用时仍成功恢复并创建安全备份；CLI 确认后未持 runtime 锁（仅 maintenance=true）。
- 修复提交 `ded9a2f2500afa14291d60c4d6e3b4c74214c23c`（入口/锁实现与新增专属测试）：
  - `service/database_runtime_lock_test.go`：跨进程同安装 runtime/offline 互斥、不同 `SUI_DB_FOLDER` 互不干扰、与维护锁独立、同进程重入 busy、父数据目录 0750 保持、锁目录 0700/锁文件 0600、符号链接父目录/锁目录 0755/锁文件符号链接/0644/路径为目录均拒绝且不 chmod、杀掉持有进程后内核自动释放。
  - `main_runtime_lock_lifecycle_test.go`：用真实 `runApp` 入口 + 自建子进程验证 Init/Start 前取锁、SIGHUP `RestartApp` 间隙持锁、SIGTERM `Stop` 到退出持锁；面板持锁期间 CLI backup 成功（维护锁可用）而 CLI restore 被拒且 DB 未变；正常退出与异常 kill 后真实 CLI restore 成功恢复 marker；另验证 raw runtime 锁占用时真实默认 `runApp` 在 InitDB 前拒绝且不建 DB。
  - `cmd/restore_offline_lock_barrier_test.go`：`beforeRestoreExecutionHook`（生产 nil 测试接缝）在确认后已取离线锁+维护锁、revalidate/InitDB 前显式 ready/释放屏障；期间目标 DB 文件不存在，父进程取 runtime 锁得到 `ErrDatabaseRuntimeActive`、维护锁被占用；释放后 CLI 真正恢复并释放锁；维护锁 busy 时不泄漏离线锁。
  - 原 `cmd/restore_offline_lock_test.go`：raw runtime 锁占用时 CLI 非零、输出 stop panel/offline restore 提示、无 DB/安全备份；release 后真正恢复；FIFO 阻塞确认前 InitDB 无副作用，kill 后锁自动释放并可恢复。
- 绿日志：
  - `tmp/v6b2a-evidence/full-affected-packages-verbose.log`：`SUI_TEST_PG_DSN=... SUI_SCHEMA_FIXTURE_DIR=... go test ./service ./cmd ./api . -count=1 -v`（umask 077）→ rc=0，**357 PASS / 0 FAIL / 5 SKIP**；5 个跳过均为既有规模门控（`TestClientPageScaleSynthetic`、`TestClientBatchScaleSynthetic`、`TestClientExportScaleRealRows`、`TestOnlineAggregationScale`、`TestScaleSeedAndQueries`），无新增跳过。
  - `tmp/v6b2a-evidence/race-lock-restore-dual.log`：`go test -race ./service ./cmd ./api . -run 'Test.*(Lock|Restore|Backup|V6B2a)' -count=1 -v`（双库+fixtures，umask 077）→ rc=0，**74 PASS / 0 FAIL / 0 SKIP**。
  - `tmp/v6b2a-evidence/fixture-verify.log`：历史夹具副本三份 SHA256 全部 OK。
  - `go build ./service/... ./cmd/... .`、`go vet ./service ./cmd .`、`git diff --check` 通过；`GOOS=linux GOARCH=amd64|386 CGO_ENABLED=0 go build .` 均产出静态 ELF（`tmp/v6b2a-evidence/build-linux.log`）。
  - PG 临时集群 `/tmp/sui-dbadmin-pg-DuiV09` 仅私有 socket、`-h ''` 禁 TCP，运行后停止删除。

### 6. 其他 CLI 并发风险与后续范围（本轮不扩改）

- `backup` CLI：只取维护锁（与面板运行锁独立，运行期备份保持可用）；未取离线锁，仍可能在内部 `InitDB` 时触发 schema 升级/与面板后台写入交错，如需强一致离线备份另派范围。
- `dbmigrate`：只取维护锁并操作独立目标；可在线预检/执行源快照，未与运行面板或 CLI restore 的 runtime 离线锁互斥，其源快照一致性/面板在线迁移风险归后续。
- `migrate`、`admin`、`setting`、`uri`、`healthcheck`、`dbtype`：不取 runtime/offline 或维护锁，可能并发访问/修改数据库；不在 B2a 范围。
- 在线 HTTP `restoreConfirm`/`importdb` 在面板进程内只使用维护锁 + API fence，不重复抢运行锁；CLI restore 与运行面板入口已互斥，但 CLI 恢复后的 Cookie 代际刷新、后台停写/核心启停、持久意图/崩溃核对、原始 ImportDB WAL 风险仍归 B2b。

## 十四、V6-B2b1：CLI 恢复会话代际刷新与持久恢复意图

> 注：本节记录 `6ffce60` 版实现；第十五节返修收窄了 CLI 会话接口（移除未绑定的独立预检/推进导出）并增强意图句柄身份，涉及接口名、字段与校验差异以第十五节为准。

### 1. 起点、范围与红灯

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `2ca25bc52fd1f4f7b688e60ba3b652c1705d67f7`；未合入任何 SHA。仅改 `main.go`（启动前意图检查）、`cmd/restore.go`、`api/session_state.go`（窄 CLI 接口）、新增 `service/database_restore_intent.go`、各自新增专属测试与本文件；未改 `database/`、其他 CLI、HTTP 切换、旧测试、后台 cron/订阅/核心/计费、前端/版本，未 push/发布。
- 先保留原实现真实红灯（日志在 `tmp/v6b2b1-evidence/`，测试文件随各实现分步提交）：
  - `red-cli-cookie-intent.log`（SQLite 目标，真实 HTTP router + 真实 CLI 子进程）：
    1. 成功 CLI restore 后重启面板，旧 Cookie 重放 `GET /api/clients/bootstrap` 仍返回 200 `success:true`（与旧现场/规划复现一致；当时 generation 未变）。
    2. `MigrationCommitFunc` 真实 Commit 后报错时，旧 CLI 只打印普通 `restore failed:`，无 uncertain/manual verification/do not retry、无安全备份提示、不保留意图；重复 CLI restore 仍成功并再次改写数据库（marker 被覆盖）。
    3. 已存在 `.s-ui-restore`（有效意图目录或符号链接）时旧 CLI 仍执行恢复并初始化数据库；损坏/不安全权限/符号链接的 `.s-ui-session` 也被接受并写入。
  - `red-main-runapp-intent.log`：存在待核实恢复意图时，旧 `main.runApp` 仍进入 fake app 的 `Init`/`Start`（打印 `INIT`/`STARTED`）。
- 修复分步提交：`d5ebb568fc668f50b8a468a1aa4fb3b5fb8114fd`（api 窄会话接口及测试）、`8e6b0172f11359ce1eace265a6b8d9dfa19eb2c4`（service 持久恢复意图助手及测试）、`6ffce60ae4a6fdb94e561ba5bff12339ba7a7c0f`（main/cmd 接线与双库/子进程/失败路径测试）。

### 2. CLI 恢复推进管理会话代际（`api/session_state.go`、`cmd/restore.go`）

- `api/session_state.go` 仅新增两个窄导出入口，复用既有 `.s-ui-session/state.json`（0700 目录/0600 普通文件/属主/完整 key+generation 校验/原子写+目录同步）实现，不复制密钥解析或写盘逻辑，不触碰 `settings.secret`、订阅密文、Token 数据或备份格式：
  - `ValidatePanelSessionStateForCLIRestore()`：只读检查已有状态；缺失状态允许且绝不创建（无旧 Cookie 可验证）。目录/父目录符号链接、非真实目录、非当前用户属主、非 `0700`/`0600`、FIFO/非普通文件、损坏 JSON、密钥/generation 无效均返回固定 `panel session state is unsafe or unreadable; manual verification is required before restore`，保留原件不 chmod/不覆盖。
  - `AdvancePanelSessionGenerationForCLIRestore()`：复用 `advancePanelSessionGenerationAfterSwitch()`，成功后磁盘 generation 原子推进一次（临时文件 0600+fsync+rename+目录 fsync）；已有合法状态严格校验磁盘 authKey/encKey/generation 与缓存一致，任何错配/权限/类型异常失败且不写原件。缺失状态首次创建后推进到有效代际（不会出现 0 代际）。
- CLI 顺序（确认后）：离线锁 → 维护锁 → `CheckPendingRestoreIntent()` → `revalidateRestorePreview`（原确认清单/兼容复验）→ `ValidatePanelSessionStateForCLIRestore()` → `BeginRestoreIntent(fingerprint)` → `database.InitDB` 前仅写意图 → 二次指纹核对/测试接缝 → `RestoreBackupConfirmed` → 提交成功记录/测试接缝 → `AdvancePanelSessionGenerationForCLIRestore()` → `intent.Clear()`。
- 只有 `RestoreBackupConfirmed` 成功返回（确定已提交）才推进代际；明确回滚/写前校验失败/`InitDB` 或指纹失败均清除本次意图且不推进代际，旧 Cookie 保持有效（不踢旧 Cookie）；`busy` 在进入回调前失败，无任何意图/会话/DB 写入。
- 成功恢复后：即使备份同名/同管理员 ID/相同 auth/enc key，已持久 generation 前进后旧 Cookie 在重开面板的新进程被 401/拒绝，必须重新登录；新登录有效并可读到恢复后数据；普通非切换重启（未恢复）不推进代际，remember-me 旧 Cookie 继续有效（真实 HTTP router + 新面板子进程双库验证，持有原始 Cookie 重放，而非只看代际数字）。
- 已提交但收尾失败分类（不解析英文错误文案）：
  - `RestoreBackupConfirmed` 返回 `database.IsMigrationCommitUncertain(err)` 类型：保留意图、不推进代际、固定输出 `restore outcome is uncertain: the database may have been replaced; manual verification is required and the panel remains blocked; do not retry` 并打印安全备份路径，非零退出。
  - 已提交但代际写入失败或意图清除失败：返回固定 `restore committed, but finalization failed (...); manual verification is required and the panel remains blocked; do not retry` + 安全备份提示，非零退出；不自动重试/不伪报未提交/不覆盖异常会话原件。
  - 明确未提交但意图清除失败：返回 `restore did not commit, but the pending restore intent could not be cleared; manual verification is required and panel startup remains blocked; do not retry (...)` 非零退出；不推进代际。
- 测试接缝：`cmd/restore.go` 新增 `afterCLIRestoreCommittedHook`（生产恒 nil，不读环境/请求/运行时配置，仅子进程测试设置）用于真实 Commit 后、代际推进前模拟退出/显式代际失败/意图清理失败；`database.MigrationCommitFunc` 用于真实 Commit 后回报丢失；原有 `beforeRestoreExecutionHook`/`afterRestorePreviewRevalidate` 保留。

### 3. 持久恢复意图（`service/database_restore_intent.go`、`main.go`）

- 位置：`<SUI_DB_FOLDER>/.s-ui-restore/intent.json`，独立于数据库、备份目录和 `.s-ui-session`。目录 `0700`、文件 `0600`、当前用户所有、真实普通文件（非符号链接/FIFO/设备），大小上限 2048 字节；严格 JSON 字段仅 `version=1`、`operation="cli-restore"`、`backupSha256`（64 位小写 hex）、`createdAtUnix`，不存口令、DSN、Cookie、密钥、路径或备份内容。
- 安全读写：`Lstat` 预检 + `O_NOFOLLOW|O_NONBLOCK` 打开 + `f.Stat` 复检 + 限量读取 + 严格 JSON 解码；拒绝目录/文件符号链接、异常权限/属主、FIFO（不阻塞）、超长、空目录、损坏 JSON、未知字段、替换成其它有效内容。任何残留/损坏/不可读/不安全/父目录缺失或不可检查状态均 fail closed（固定 `database restore intent state is unsafe, unreadable, or corrupt; manual verification is required` 或 `unresolved database restore intent detected; manual verification is required before starting the panel or retrying restore`）。
- `CheckPendingRestoreIntent()` 只读，不创建目录/文件；`BeginRestoreIntent(fingerprint)` 用 `Mkdir 0700` + 父目录 fsync + `O_CREATE|O_EXCL|O_NOFOLLOW 0600` 写文件 + `f.Sync` + 目录 fsync + 重新读取校验一致后才返回；`Mkdir`/写/同步失败只清理本次新建项并报错，不覆盖已有标记；没有第二标记、没有按时间自动清理、没有强制清除/bypass 开关。
- `RestoreIntent.Clear()` 先完整重读目录/文件并比对本次版本/操作/指纹/创建时间的完整身份，再删文件→同步目录→删目录→同步父目录；身份不符/损坏/替换不删除并报错；父目录同步失败返回错误并尝试留下空目录使后续检查继续 fail closed。除明确未替换/回滚后显式清除或成功提交且代际持久推进后显式清除外，不在 `defer` 中无条件删除；崩溃/被杀可能保守留下意图并阻断后续启动。
- `main.go:runApp`：在取得 runtime 锁之后、`newRuntimeApp()/app.Init/InitDB` 之前调用 `CheckPendingRestoreIntent()`；有任意残留/不安全意图即 `log.Fatal` 非零退出，不初始化数据库、不调用应用 Init/Start、不监听端口；正常无意图启动不写入任何意图文件。
- `cmd/restore.go`：预览/取消/`-yes` 确认前不取离线锁、不写意图；确认并取得离线锁+维护锁后，在任何 `InitDB`/恢复写入前检查意图；已有意图或会话状态不安全时以非零退出，保留原数据库/意图/异常会话文件不变，重复 CLI restore 不再初始化数据库或创建安全备份。

### 4. 待核实状态识别、验证材料保留与运营边界

- 面板启动或 CLI restore 输出包含 `unresolved database restore intent detected`、`database restore intent state is unsafe, unreadable, or corrupt`、`panel session state is unsafe or unreadable` 等固定提示时，表示存在中断/异常恢复状态，必须人工核对：本仓库不提供 `--force`/环境变量/API/手动删除开关，**不得手工删除、修改、移动或绕过 `.s-ui-restore` 目录/文件**（包括空目录、符号链接或损坏文件）。
- 保留验证材料：原样保留 `.s-ui-restore/`（若有）、`.s-ui-session/`（即使权限/内容异常）、当前数据库文件/连接目标、全部 `pre-restore-*.suibak` 安全备份、受管 `backups/`、本次输入 `.suibak`、面板/CLI 日志及必要的数据库副本；先按安全备份提示与恢复前状态区分“数据库实际未替换”“数据库已提交但认证/收尾未完成”“仅意图 / 代际残留”，核对后再按另行派单的受管恢复/清理流程处理。本轮只实现阻断与保留，不实现运营清理命令或自动恢复；不要把清除意图当作绕过人工核验。
- 其他 CLI 风险（本轮未扩改，仍归后续）：`backup` 只取维护锁不取离线锁，仍可能在内部 `InitDB`/schema 升级时与运行面板后台写入交错；`dbmigrate` 只取维护锁、不互斥 runtime/offline 锁；`migrate`、`admin`、`setting`、`uri`、`healthcheck`、`dbtype` 未接入 runtime/offline 锁、意图检查或会话代际；在线 HTTP `restoreConfirm`/`importdb` 仍走进程内 API fence + 维护锁及其既有会话刷新/失效路径，不复用本 CLI 持久意图；后台 cron/订阅/计费/核心与旧流量未停写/停服；原始 `ImportDB` 的 WAL/fallback/崩溃生命周期未改。不得将本轮宣称为 HTTP 切换或全部在线写入者已覆盖，也不得宣称进程内 fence 持久化。

### 5. 测试与证据（umask 077、临时 SQLite、PG17 私有 Unix socket 禁 TCP）

- 夹具：`tmp/dbadmin-v5-fixtures` 与 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-schema-fixtures/` 三份 `.suibak` 的 `VERIFY.txt` SHA256 全部 `OK`（`tmp/v6b2b1-evidence/fixture-verify.log`）；PG 临时集群 `/tmp/sui-dbadmin-pg-3QIb9J` 以 `-h ''`/`listen_addresses=''` 仅私有 Unix socket（`?host=...` DSN）、无 TCP，运行后停止删除；未接触现场/2095/真实凭据/其他树/main。
- 新增测试：
  - `api/session_state_cli_test.go`：缺失状态只读不创建、首次推进创建 0700/0600、已有合法状态校验零写入、推进恰好递增两次、损坏/0644/目录链接/文件链接/FIFO 拒绝且保留原件、FIFO 不阻塞。
  - `service/database_restore_intent_test.go`：清理检查不创建、无效指纹、创建权限/内容无敏感字段、单标记不可覆盖、重复 Begin 保留原文件、Clear 成功/二次失败、损坏与替换意图保留、空目录/目录链接/0755/文件链接/0644/FIFO/超长/父目录缺失全部 fail closed 且不覆盖/不阻塞。
  - `cmd/restore_intent_cli_test.go`（SQLite+PG 双库真实面板 HTTP 子进程 + 真实 CLI 子进程）：双库登录→忙碌 CLI 拒绝且 DB/generation/意图不变且旧 Cookie 有效→停止面板→明确回滚 CLI 失败且不推进代际/无意图→普通重启旧 Cookie remember-me 有效→成功 CLI restore 输出完成+安全备份（文件存在）、数据库恢复且无意图→重启新面板旧 Cookie 重放 bootstrap 与 page 均被拒、新登录 Cookie 不同且能读到恢复 marker、磁盘 generation 前进；双库 `MigrationCommitFunc` 真实提交后报错输出 uncertain/manual verification/do not retry+安全备份、保留意图、重复 CLI 在 InitDB 前被拦且无二次写；独立子进程真实 Commit 后 `os.Exit(42)` 保留意图、generation 未变、重复 CLI 被拦；显式 generation 写失败（hook chmod 状态 0644）输出已提交/收尾失败/人工核实/不重试+安全备份、保留原状态文件字节/0644/原 generation 与意图、重复 CLI 被拦；显式意图清理失败（提交后 chmod 意图目录）输出已提交收尾失败、代际已推进但意图保留阻断；显式意图写入失败（确认后钩子使数据目录不可写）在 InitDB 前失败且无 DB/意图/会话文件；损坏/0644/符号链接会话状态、有效/符号链接意图均在写前拒绝并保留原件。
  - `main_restore_intent_test.go`：真实 `runApp` 入口在 runtime 锁后、app.Init/InitDB 前被真实 CLI commit-error 留下的意图阻断（无 INIT/STARTED、marker 未二次写、重复 CLI 被拦且无新安全备份、意图字节不变）；另用直接构造的合法意图验证同一阻断路径。
- 绿日志（`tmp/v6b2b1-evidence/`）：
  - `green-cmd-v6b2b1-dual.log`：`SUI_TEST_PG_DSN=... go test ./cmd -run '^TestV6B2b1CLIRestore' -count=1 -v` → SQLite+PG 全部 PASS，0 SKIP。
  - `green-api-session-dual.log`：`go test ./api -run '^TestCLIRestoreSessionStateValidationAndAdvance$|^TestV6BCoherence|^TestV6BSessionState' -count=1 -v` → 全 PASS；`green-service-intent.log`、`green-main-intent.log` 均 PASS。
  - `full-affected-packages-verbose.log`：`SUI_TEST_PG_DSN=... SUI_SCHEMA_FIXTURE_DIR=... go test ./service ./cmd ./api . -count=1 -v`（umask 077）→ exit 0，**372 PASS / 0 FAIL / 5 SKIP**；5 个跳过均为既有规模门控（`TestClientPageScaleSynthetic`、`TestClientBatchScaleSynthetic`、`TestClientExportScaleRealRows`、`TestOnlineAggregationScale`、`TestScaleSeedAndQueries`），无新增跳过。
  - `race-v6b2b1.log`：`go test -race ./service ./cmd ./api . -run 'TestRestoreIntent|TestCLIRestoreSessionStateValidationAndAdvance|TestV6B2b1|TestRunAppBlocksPendingRestoreIntentBeforeInitDB|TestV6B2a' -count=1 -v`（双库+fixtures，umask 077）→ exit 0，24 PASS / 0 FAIL / 0 SKIP。
  - `vet.log`、`build.log`、`build-linux-amd64.log`、`build-linux-386.log`、`build-linux-file.log`、`diff-check.log`：`go vet ./api ./service ./cmd .`、`go build ./api/... ./service/... ./cmd/... .`、`GOOS=linux GOARCH=amd64|386 CGO_ENABLED=0 go build .` 均通过（两个静态 x86 ELF）、`git diff --check` 通过。


## 十五、V6-B2b1 返修：CLI 会话预检绑定与恢复意图句柄身份

### 1. 起点、范围与红灯

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `fe83adacf6d11cf4d453fadc7fa06db31ecb7c51`；未合入任何 SHA。本轮仅改 `api/session_state.go`、`cmd/restore.go`、`service/database_restore_intent.go`、`api/session_state_cli_test.go`（仅接口适配，保留全部原断言）、本阶段新增 `api/session_state_cli_binding_test.go`/`cmd/restore_session_binding_cli_test.go`/`service/database_restore_intent_identity_test.go` 与本文件；未改 `database/`、其他 CLI、`main.go`、HTTP 切换语义、后台/核心/计费、前端、版本；未推送/发布/操作现场、2095、真实凭据或其他树。
- 已读规划与证据：`/Users/yuzai/Tools/ip_api/s-ui-custom-100k-parallel/{README.md,v6b2-cli-intent.md,v6-restore-auth-coherence.md}` 与 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-dbadmin-review-fe83ada/independent-real-pg.log`（真实 PG17 面板+CLI 正常恢复 1→2、旧 Cookie 401、新登录 200；预检后受控屏障内把合法同密钥 generation=2 文件原子换回 generation=1 时旧版仍 rc=0、DB 已恢复、intent 消失、磁盘回到预检 2、重启旧第 2 代 Cookie bootstrap 仍 200）。
- 修复前先保留精确红灯（`tmp/v6b2c-evidence/`，真实 CLI 子进程 SQLite+PG，临时私有资源；红色测试使用真实 `afterCLIRestoreCommittedHook` 受控屏障在 Commit 后/代际推进前原子换入合法状态，无固定等待）：
  - `red-cli-session-binding-dual.log`：
    1. 合成合法 generation=2 会话状态并真实登录持有第 2 代 Cookie；确认/恢复预检成功并写 intent 后，屏障把 `.s-ui-session/state.json` 原子换回同 auth/enc key 的合法 generation=1 副本。旧版 CLI rc=0、`restore completed`、marker 已恢复、无 committed 失败提示、intent 被清空、状态文件逐字变回预检 generation=2 字节；重开 HTTP router 后旧第 2 代 Cookie bootstrap 仍 HTTP 200；重复 CLI 仍成功并再次写 DB/新建安全备份。
    2. 更高代（同 key 2→3/预检 2 后出现 3）、同代换 auth/enc key、预检存在后文件/目录被删、预检缺失后出现合法状态/空目录/原空目录内出现状态：旧版均继续成功并按当前盘上状态递增/覆盖/重建，未保留变化原件或意图。
    3. generation=`math.MaxUint64` 时旧版预检未拒绝，已写 intent、恢复并改写 DB、生成安全备份，直到推进溢出才报 committed failure。
  - `red-service-intent-identity.log`：旧版 `Clear` 可删除“语义相同但字节重写（缩进/字段重排）”的标记；`Begin` 载荷缺少每标记唯一身份；意图目录存在无关文件时旧版先删掉 `intent.json` 再因目录非空报错。

### 2. CLI 会话预检→收尾绑定（`api/session_state.go`、`cmd/restore.go`）

- 收窄接口：移除未绑定的 `ValidatePanelSessionStateForCLIRestore()` 与 `AdvancePanelSessionGenerationForCLIRestore()` 正式导出；改为 `PrepareCLIRestoreSessionState() (*CLIRestoreSessionState, error)` 与 `(*CLIRestoreSessionState).AdvanceAfterRestoreCommit() error`。CLI 不再存在独立预检后无绑定推进的调用路径。
- 预检（锁内、只读、无副作用）复用既有只读校验/解析：通过 `inspectCLISessionStateDisk`（同一 `panelSessionEntryForCurrentFolder` + `readPanelSessionStateFile`）记录当前绝对安装目录、父目录是否存在、`.s-ui-session` 目录是否存在、state 文件是否存在；存在时记录 version、generation、authKey、encKey（原始字节只在 api 包不透明绑定的未导出字段内，不序列化到意图、不返回/打印；`String`/`GoString` 固定文本，错误均为固定文案，不含 key/digest/Cookie/路径）。
  - 缺失状态（无目录或合法目录但无 state 文件）允许并绑定为缺失事实，不创建任何文件。
  - 已知损坏/权限/属主/符号链接/FIFO/父目录/安装不可读状态继续 fail closed 并保留原件。
  - 已有状态 generation 已达 `uint64` 上限（`math.MaxUint64`）时预检直接拒绝，输出固定 `panel session state generation is at its maximum and cannot be advanced; restore aborted before writing`，发生在 `BeginRestoreIntent`/`InitDB`/安全备份之前，不会明知无法推进仍提交。
- 收尾（`AdvanceAfterRestoreCommit`，绑定单次成功使用）：
  - 校验当前安装绝对目录仍与预检绑定一致；只读重读当前盘上快照，要求目录/文件存在性、version、authKey、encKey、generation 与预检绑定逐项一致；任何合法但变化（回退 generation、更高 generation、同代换任一 key、版本变化、存在→缺失、缺失→出现/空目录出现/消失、替换为符号链接/FIFO/异常权限、安装目录变更）都 fail closed：不覆盖、不回退、不自行修复、不重建目录/文件，不采纳中途出现的合法状态为新基线。
  - 原存在分支先只读确认一致，再把预检绑定快照作为基线与密钥注入既有缓存 entry 并调用抽出的既有原子写入器 `advanceLoadedPanelSessionEntryLocked`（复用原 `ensurePanelSessionDirectory`/`readPanelSessionStateFile`/临时文件 0600+fsync+rename+目录 fsync 逻辑），恰好推进一次 generation；写入前原有完整 key/generation 复验仍生效。
  - 原缺失分支要求绑定中的缺失事实未变后，才经既有 `ensurePanelSessionDirectory` 与抽出的严格 `writeNewPanelSessionStateFile`（`O_CREATE|O_EXCL`，若中途出现文件返回 `os.ErrExist` 而不读取/采纳）首次创建，再经同一原子写入器推进一次；不存在→缺失不会默默重建。原 `createPanelSessionState` 继续复用严格 helper，并保留 HTTP 正常并发加载时“已存在则读取”的既有语义。
- `cmd/restore.go`：确认后的锁内顺序仍为 离线锁→维护锁→意图检查→复验预览→`PrepareCLIRestoreSessionState`（只读绑定）→`BeginRestoreIntent`→`InitDB`→二次指纹/测试接缝→`RestoreBackupConfirmed`→`afterCLIRestoreCommittedHook`→`sessionState.AdvanceAfterRestoreCommit()`→`intent.Clear()`。绑定在首次预检失败或溢出时不写意图、不初始化/替换 DB、不创建安全备份；busy、确定回滚、普通重启原语义不变。
- 已提交后绑定推进失败：仍由既有固定 `restore committed, but finalization failed (panel session generation update failed); manual verification is required and the panel remains blocked; do not retry` + 安全备份路径非零输出；不推进/清除意图，保留错误状态原件；重开面板（`main.runApp` 既有 `CheckPendingRestoreIntent` 检查）与再次 CLI（`CheckPendingRestoreIntent` 在复验/`InitDB` 前）均被阻断；真实 CLI 子进程双库验证已提交失败后重复恢复不改 DB/不新建安全备份/意图字节不变。
- 正常路径：合成已有 generation=2 状态正常恢复后真实推进到 3，重开 HTTP router 旧第 2 代 Cookie 被拒、新登录 Cookie 不同且能读恢复 marker；缺失状态首次创建仍成功（`Prepare` 不创建、`Advance` 创建 0700/0600 并有效推进）；上一轮真实 PG17 恢复 1→2/旧 Cookie 401/新登录 200 作为回归保留。仅绑定预检→收尾，不宣称能抵抗持有宿主权限的持续恶意篡改；HTTP 切换/其他入口不走此绑定。

### 3. 恢复意图句柄一次性身份与精确字节（`service/database_restore_intent.go`）

- `restoreIntentState` 增加 `intentId`（每次 `BeginRestoreIntent` 用 `crypto/rand` 16 字节生成 32 位小写 hex 不透明一次性标识，不是秒级时间或备份摘要；无密钥/凭据/Cookie/DSN/路径）；严格解码要求 32 位小写 hex，旧版缺少 `intentId` 的残留意图按 `ErrRestoreIntentUnavailable` fail closed，仍阻断面板与重复 CLI（不自动删除/不当作可清标记）。
- `RestoreIntent` 句柄额外保留本次写入的精确原始字节 `raw`；`Clear` 重新 `inspectRestoreIntent` 后要求目录/文件路径、完整解码状态（含 version/operation/backupSha256/intentId/createdAtUnix）与精确 `raw` 字节全部与创建时一致，再检查 `.s-ui-restore` 目录当前恰好只包含 `intent.json` 一个条目；之后才按原顺序删文件→同步目录→删目录→同步父目录。
- 因此：旧句柄在标记清除后即使同一秒、同指纹再 `Begin` 的新标记上也因 `intentId`/`raw` 不同而拒绝清除；新标记内容被语义等价重写（缩进/字段顺序变化）因精确字节不等拒绝并保留；重复 `Clear` 因标记不存在失败；目录存在无关文件时在删除任何内容前拒绝，保留 `intent.json` 与无关文件。未决/损坏/异常目录/未知结果阻断与父目录同步失败保守残留逻辑保持，不增加强制清除/年龄过期/手工删除指引。

### 4. 测试与证据（umask 077、临时 SQLite、PG17 私有 Unix socket 禁 TCP）

- 资源：PG 临时集群 `/tmp/sui-dbadmin-pg-*` 以 `-h ''`/`listen_addresses=''` 仅私有 Unix socket（`?host=...` DSN）、无 TCP，回环临时端口仅用于测试面板 HTTP 子进程，运行后停止删除；原件全部合成在本树临时目录，未接触现场/2095/真实凭据/其他树/main。
- 红灯（修复前运行，`tmp/v6b2c-evidence/`）：
  - `red-cli-session-binding-dual.log`：真实 CLI 子进程双库失败：回退换入 generation=1 版旧状态后 rc=0/状态覆盖回预检 2/无意图/旧第 2 代 Cookie 仍 200/重复 CLI 再次写库；7 类合法但变化/存在性变化 case 双库均错误成功或覆盖/重建；溢出 case 双库已提交并写 DB/安全备份/意图。
  - `red-service-intent-identity.log`：语义重写被清除、缺一次性身份、无关文件时先删标记。
- 绿灯（修复后）：
  - `green-cli-session-binding-dual.log`：`SUI_TEST_PG_DSN=... go test ./cmd -run '^TestV6B2cCLIRestore(NormalGenerationAndRelogin|BindingRollbackSwapFailClosed|SessionBindingMismatchCases|GenerationOverflowRejectedBeforeWrite)$' -count=1 -v`（umask 077）→ 双库全部 PASS；覆盖正常 2→3/旧 Cookie 拒/新登录可读恢复数据、回退 2→1 已提交失败保留 gen1 原件+意图+安全备份+重复 CLI 阻断+重开 router 旧第 2 代 Cookie 拒绝、higher/changed-key/removed-file/removed-dir/appeared-state/appeared-empty-dir/existing-empty-dir-appeared 双库 committed failure/状态精确保留/意图保留/重试在 InitDB 前拒绝、溢出双库写前拒绝且无 DB/安全备份/意图/状态变化。
  - `green-service-intent-identity.log`：意图旧句柄/重复清除/新标记/语义重写/无关文件全部 PASS，同时原有全部 `TestRestoreIntent*` 回归 PASS。
  - `green-api-session-binding.log`：`TestCLIRestoreSessionStateValidationAndAdvance`（适配后保留全部原断言）+ 新增 `TestCLIRestoreSessionBinding*` → 全 PASS；覆盖已有/缺失绑定推进一次或首次创建、二次复用/绑定点失败、generation 回退/更高/换 auth 或 enc key/非法版本/删除文件或目录/符号链接/FIFO/权限/安装目录变化/缺失目录出现状态或空目录/原空目录出现状态或目录删除/溢出预检/句柄格式化不泄露 key。
  - `full-affected-packages-verbose.log`：`SUI_TEST_PG_DSN=... SUI_SCHEMA_FIXTURE_DIR=... go test ./service ./cmd ./api . -count=1 -v`（umask 077）→ exit 0，**386 PASS / 0 FAIL / 5 SKIP**；5 个跳过均为既有规模门控（`TestClientPageScaleSynthetic`、`TestClientBatchScaleSynthetic`、`TestClientExportScaleRealRows`、`TestOnlineAggregationScale`、`TestScaleSeedAndQueries`），无新增跳过；含上一轮 B2a/B2b1、B1 HTTP 切换/会话测试与旧 CLI 失败分类回归。
  - `race-v6b2c-b1-binding.log`：`go test -race ./service ./cmd ./api . -run 'TestV6BCoherence|TestV6BSessionState|TestCLIRestoreSession|TestRestoreIntent|TestV6B2c|TestRunAppBlocksPendingRestoreIntentBeforeInitDB|TestV6B2a' -count=1 -v`（双库+fixtures，umask 077）→ exit 0，**39 PASS / 0 FAIL / 0 SKIP**。
  - `vet.log`、`build.log`、`build-linux-amd64.log`、`build-linux-386.log`、`build-linux-file.log`、`diff-check.log`：`go vet ./api ./service ./cmd .`、`go build ./api/... ./service/... ./cmd/... .`、`GOOS=linux GOARCH=amd64|386 CGO_ENABLED=0 go build .` 均通过（两个静态 x86 ELF）、`git diff --check` 通过。
- 边界：本轮仅收口 CLI 预检→代际推进绑定与恢复意图句柄身份；不宣称抵抗持有宿主权限的持续恶意篡改，不改变 HTTP 切换/旧 B1 语义、其他 CLI、后台/核心/订阅/计费、HTTP restore/importdb、原始 ImportDB WAL/fallback；运营清理/恢复流程仍未实现（继续保留材料并另行派单）；旧版无 `intentId` 的意图仍按异常 fail closed 阻断。

## 十六、V6-B2b2：其他数据库 CLI 遵守离线恢复阻断

### 1. 起点、范围与红灯

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `4c257448e2699e464112ae180719359e8fc25d3f`；未合入任何 SHA。仅改 `cmd/cmd.go`、`cmd/admin.go`、`cmd/setting.go`、`cmd/backup.go`、`cmd/healthcheck.go`，新增窄助手 `cmd/operation_guard.go` 与本阶段新增测试 `cmd/operation_guard_cli_test.go`/`cmd/operation_guard_normal_test.go`，及本文件；未改原测试、`main.go`、`cmd/restore.go`、`database/`、`service/`、API、安装器、其他 CLI、前端/版本；未推送/发布/操作现场、2095、真实凭据/其他工作树/main。
- 已读同目录 `README.md`、`v6b2-offline-lock.md`、`v6b2-cli-intent.md`、`v6b2-cli-state-binding.md`、`v6b2-cli-operation-guard.md` 及仓库 `AGENTS.md`；不实现清标记/解锁、HTTP、后台/核心/账务或原始 ImportDB。
- 修复前先保留真实红灯（`tmp/v6b2b2-evidence/`；真实 `ParseCmd` CLI 子进程，SQLite + 私有 PG17 Unix socket 禁 TCP，umask 077）：
  - `red-cli-operation-guard-dual.log`（SQLite+PG，pending/corrupt/unsafe 三类意图）：旧版 `backup` 覆盖既有输出并成功；`dbmigrate preflight/run` 访问源并可能创建状态/触达目标；`admin -fresh` 忽略意图返回正常 1 而非 2；`admin -show/update/-reset`、`setting -show/update/-reset`、`uri`、`migrate` 在意图存在时照常打开/改写数据库并退出 0；`healthcheck` 打开 SQLite/连接 PG 并拨号 fake loopback 监听。
  - 同日志 `TestV6B2b2UnreachablePGBlockedBeforeDialAndNoSecretEcho`：不可达 PG 监听收到旧版连接 14 次；旧版输出 PG 连接错误中的 `user=secretuser/database=secretdb` 等信息；备份 sentinel 被改写、dbmigrate 读取无效源而非先被意图拒绝、SQLite 未创建检查等失败。
  - 同日志锁/确认/健康检查红灯：维护锁被父进程占用且无意图时，旧版 admin/setting/uri/migrate 忽略锁执行成功或改写 DB（admin -fresh 返回 1 非 2）；`admin -reset` 确认后忽略父进程锁重置成功；`healthcheck` 遇意图仍打开 SQLite（创建 `s-ui.db`/`-wal`/`-shm`）并连接 fake 监听；unreachable PG healthcheck 拨号。
  - `red-cli-sqlite-probe.log` 为早期 SQLite 红灯探针，行为与 dual 日志一致。

### 2. 命令路径与维护锁/意图检查

- 新增窄助手 `cmd/operation_guard.go`（仅本包，不修改 `service.WithDatabaseOperation`）：
  - `checkOperationIntent()` 调用既有 `service.CheckPendingRestoreIntent()`；生产返回固定 `unresolved database restore intent detected...` 或 `database restore intent state is unsafe, unreadable, or corrupt...`（含 `intent`/`manual verification`），不读取 DSN/凭据、不回显密钥；仅测试可在自建子进程中设置 `afterOperationIntentCheckHook` 屏障（生产恒 nil，不读环境/请求/运行时配置）。
  - `runMaintenanceGuarded(fn)` = 既有同安装非阻塞维护锁 `service.WithDatabaseOperation` → `checkOperationIntent()` → `fn()`；不获取运行/离线排他锁，不嵌套已有锁。各命令只在既有 `WithDatabaseOperation` 处复用，不对 service 全局加检查。
- `backup`（`cmd/backup.go`）：保留 `-output` 非空参数校验；在原有 `WithDatabaseOperation` 回调最前调用 `checkOperationIntent()`，早于 `database.InitDB`、`database.BuildBackup`、临时文件/输出发布；无重复套锁。锁冲突/意图拒绝时 `cmd.go` 照旧 `backup failed:` stderr + exit 1，不创建/覆盖输出、不留 `.s-ui-backup-*`。
- `dbmigrate`（`cmd/cmd.go:runDBMigrateLocked`，未改 `cmd/dbmigrate.go`）：
  - 先在锁外仅解析参数（复用既有 `newDBMigrateFlagSet`）以识别空参数/未知 action/`-h`/解析错误/`run` 缺 confirm：这些用法/帮助/解析路径直接走 `runDBMigrate`，不取维护锁、不检查意图、不访问业务库/目标/状态目录（解析错误输出语义保持原样）。
  - 合法 `preflight`/`run` 仍在一个既有 `WithDatabaseOperation` 回调内、调用 `runDBMigrate` 之前执行 `checkOperationIntent()`，早于源检查、preflight 状态目录、target/state/safety 等全部迁移状态与目标操作；不重复套锁。锁冲突/意图拒绝时沿用 `dbmigrate failed:` stderr + exit 1，不创建 target/state、不读改源证据。
- `admin`（`cmd/admin.go`、`cmd/cmd.go`）：
  - `freshStatus()` 经 `runMaintenanceGuarded`：先拿维护锁并检查意图，再调用既有 `database.IsFresh()`；正常保持 0（fresh）/1（已有 admin）/2（连接或配置错误）；锁冲突、未决/损坏/不安全意图返回 `(2, err)`，`checkFresh` 打印 `admin -fresh:` 后 exit 2；SQLite fresh 仍不创建 `s-ui.db`。
  - `-show`、显式 `-username/-password` 更新、默认无 `-show` 更新再展示、`-reset` 均经维护锁+意图检查后再 `database.InitDB`/`UpdateFirstUser`/`GetFirstUser`；默认更新+展示合并到同一个 `runMaintenanceGuardedVoid` 回调，整个 DB 操作期间不释放/重取锁。`-reset` 的警告与 `confirm` 交互仍在拿锁前：取消原样打印 `cancelled` 并返回 0（不建锁/不检查意图/不碰库）；确认后或 `-yes` 才进锁检查。守卫拒绝 stderr `admin: <err>` + exit 1；内部既有 DB 失败打印/返回语义保持不变。
- `setting`（`cmd/setting.go`、`cmd/cmd.go`）：`-show`、`-reset`、显式更新、默认无参数更新再展示均经 `runMaintenanceGuarded`；默认更新+展示合并到同一个锁内回调；先检查意图再 `InitDB`/`GetAllSetting`/写设置；守卫拒绝 stderr `setting: <err>` + exit 1，内部既有失败语义保持不变。
- `uri`（`cmd/setting.go`）：在 `runMaintenanceGuarded` 内检查意图并 `InitDB` 读取 port/path/listen/domain/cert 等设置，随后立即释放维护锁；地址渲染、`net.Interfaces` 与公网 IP 查询在锁外执行。守卫拒绝 stderr `uri: <err>` + exit 1；既有 `InitDB` 失败打印并提前返回语义保留。`getPanelPublicIP` 默认 `getPublicIP` 仅作为生产实现与测试本地替身接缝（生产不读环境/请求开关）；所有自动化 uri 测试均配置固定 domain 或替换该函数为本地桩，未向真实公网发起请求。
- `migrate`（`cmd/cmd.go:migrateCommand`）：经维护锁+意图检查后才在回调内执行 `config.GetDBType`、PG `database.InitDB` 或 SQLite `migration.MigrateDb`，覆盖整个迁移过程；失败保持 `Migration failed:` + exit 1（守卫拒绝含固定意图/锁错误）。
- 顶层参数解析/`-h`/`-v`/`dbtype` 与各子命令 flag 帮助/参数错误不经过守卫，不取锁、不检查意图、不访问业务库；`dbmigrate` 的解析/帮助/缺失 confirm 亦不取锁（测试以父进程持锁+未决意图验证）。
- `restore` 未改：保留既有离线锁→维护锁→意图检查协议；本轮没有为清标记/解锁添加入口。

### 3. healthcheck 特殊边界（显式意图拒绝、不占维护锁、待决只读窗口）

- `cmd/healthcheck.go` 在 `database.OpenDB`（不是 `InitDB`）之前调用 `service.CheckPendingRestoreIntent()`；遇未决、损坏或不安全意图打印 `healthcheck: <固定意图错误>` 并 exit 1，不打开 SQLite（不产生目录/chmod/`s-ui.db`/`-wal`/`-shm`）、不连接 PostgreSQL、不拨号面板端口。
- 正常健康探测**不获取维护锁**，保留原 `database.OpenDB` 只读路径，不因长时间正常备份/迁移预览持有维护锁而误杀在线容器；测试以真实 CLI `backup` 在意图检查后受控屏障持有维护锁，同时 fake 127.0.0.1 临时监听下 `healthcheck` 仍成功，并验证收到退出/被杀后维护锁可重获。
- **单列待决只读风险**：healthcheck 的意图检查在维护锁外，检查通过到 `database.OpenDB` 之间仍存在意图出现的时间窗，不能称为完整隔离/原子只读；允许写区内没有可安全低成本复用的导出只读打开路径（`database.OpenDB` 对 SQLite 会建目录/chmod/WAL，`sqliteReadOnlyDSN` 位于未获授权的 `database/migration_transfer.go` 内部），本轮未改数据库层或锁协议，先保留显式意图拒绝并列为待决；不将 fake loopback 监听测试冒充真实面板生命周期/容器编排验收。

### 4. 测试与证据（umask 077、临时 SQLite、私有 PG17 Unix socket 禁 TCP）

- 资源：私有 PG17 集群 `/tmp/sui-dbadmin-pg-*` 以 `LC_ALL=C initdb -E UTF8 -U postgres` 初始化、`-h ''`/`listen_addresses=''` 仅私有 Unix socket（`?host=...` DSN）、无 TCP，回环临时端口仅用于假监听/uri 本地测试，运行后停止删除；全部数据与意图为树内临时合成，未碰现场/2095/真实凭据/其他树/main。
- 红灯：`tmp/v6b2b2-evidence/red-cli-operation-guard-dual.log`（真实 CLI 子进程 SQLite+PG，全部命令在 pending/corrupt/unsafe 拒绝、不可达 PG 无回显/不先被意图拒绝、维护锁占用、admin reset 确认前锁、healthcheck 不打开/不拨号上失败）与 `red-cli-sqlite-probe.log`。
- 绿灯：
  - `green-v6b2b2-dual.log`：`SUI_TEST_PG_DSN=... go test ./cmd -run '^TestV6B2b2' -count=1 -v`（umask 077）→ 14 个顶层 PASS / 0 FAIL / 0 SKIP（含子项）；覆盖双库三类意图拒绝所有命令（SQLite DB 文件字节/sidecar、PG 持久化用户/设置状态均不变）、不可达 PG 无拨号/无凭据或 DSN 回显/证据字节不变/backup sentinel 不变/dbmigrate preflight+run 不生成目标或状态、维护锁无标记拒绝写者且健康探测成功、admin -reset 确认前未锁/取消/确认后检查、healthcheck 意图下无 SQLite 文件创建/无拨号、正常 -fresh 三态、双库 admin 显示/默认更新/重置与 setting 显示/default 更新/重置/uri/migrate/backup、SQLite/PG 正常 migrate、healthcheck 与真实 CLI backup 受控屏障并存及退出/被杀后锁重获、runtime 锁存在下在线 CLI 仍可用、顶层 -h/-v/dbtype/子命令帮助与解析错误不取锁、uri 公网 IP 本地桩期间维护锁已释放。
  - `full-affected-packages-verbose.log`：`SUI_TEST_PG_DSN=... SUI_SCHEMA_FIXTURE_DIR=... go test ./cmd . -count=1 -v`（umask 077）→ exit 0，**57 个顶层 PASS / 0 FAIL / 0 SKIP**，含全部既有 B2a/B2b1 CLI/锁/恢复/会话绑定测试与 root `runApp` 锁/意图测试，无断言削弱或新增跳过。
  - `race-v6b2b2.log`：`go test -race ./cmd . -run 'TestV6B2b2|TestCLIBackupRespectsInterprocessLock|TestCLIDBMigrateRespectsInterprocessLock|TestCLIRestoreWaitsWithoutHoldingLockThenRestores|TestV6B2a|TestRunAppBlocksPendingRestoreIntentBeforeInitDB' -count=1 -v`（双库+fixtures，umask 077）→ exit 0，**27 PASS / 0 FAIL / 0 SKIP**。
  - `vet.log`、`build.log`、`build-linux-amd64.log`、`build-linux-386.log`、`build-linux-file.log`、`diff-check.log`：`go vet ./cmd .`、`go build ./cmd/... .`、`GOOS=linux GOARCH=amd64|386 CGO_ENABLED=0 go build .` 均通过（两个静态 x86 ELF）、`git diff --check` 通过。
- 边界：本轮仅覆盖上述 CLI 的维护锁内意图拒绝/`admin -fresh` 2/退出码与 healthcheck 锁外显式意图拒绝；healthcheck 预检→OpenDB 时间窗与真正只读路径仍待决；不改 `restore` 协议、运行/离线排他锁、HTTP/面板生命周期、后台 cron/订阅/计费/核心与旧流量、原始 ImportDB WAL/fallback；不实现清标记/解锁；未改变 admin/setting/uri 等内部原 DB 错误退出语义，仅对锁/意图守卫拒绝按任务要求非零/2；`uri` 公网查询在锁外进行但生产实现仍沿用原 `getPublicIP`，不宣称离线/隔离环境外网可用性。

## 十七、B2b2 补验：uri/migrate/healthcheck 无参数命令的帮助与解析错误前置

### 1. 起点、脚本核对与红灯

- 起点：干净工作树 / 分支 `beacon8/sui100k-dbadmin`，HEAD `1eacaf35527deb20735fff6a6e09842289b8e60d`；未合入任何 SHA，未推送/发布/改版本。只改 `cmd/cmd.go`、`cmd/operation_guard_cli_test.go`、新增 `cmd/operation_guard_help_test.go`、本文件；另按授权仅删除全仓无调用的 `cmd/admin.go:updateAdmin` 与 `cmd/setting.go:updateSetting` 外层死包装（保留 `updateAdminLocked`/`updateSettingLocked` 与默认更新再展示的同一维护锁岗位语义），未改其他旧测试、reset/restore 协议、database/service/API/安装器。
- 已核对调用脚本：`install.sh`（`sui migrate`、`sui uri`）、`s-ui.sh`（`sui uri`）、`entrypoint.sh`（`./sui migrate`）、`Dockerfile` 与 `Dockerfile.frontend-artifact`（`CMD ["./sui", "healthcheck"]`）均不传任何参数；无兼容冲突，无需 ask。原规划证据 `backups/s-ui-custom-dbadmin-review-1eacaf3/independent-help.log` 保持原样，记有旧版 pending 安装 `uri -h`/`migrate -h`/`healthcheck -h` 均 rc=1 进入意图检查，空安装 `migrate -h` rc=0 并创建 `.s-ui-locks/.database-operation.lock`、PG 还走 InitDB。
- 修复前先在临时 SQLite/私有 UTF8 PG17 Unix socket/随机回环/fake 监听环境下保留红灯（`tmp/v6b2b2-help-evidence/red-help.log`，umask 077；uri 使用测试子进程本地 `getPanelPublicIP` 桩，绝不请求公网）：
  - 未决意图 SQLite：三个命令 `-h`/`--help`/未知旗标/多余位置参数全部被旧版忽略，进入意图守卫返回 rc=1，并创建 `.s-ui-locks`；健康检查还拨号 fake 回环并尝试打开 SQLite。
  - 维护忙 SQLite：旧版 `uri`/`migrate` 遇到父进程维护锁返回 busy rc=1；`healthcheck -h` 等忽略参数，继续打开/读取 SQLite 并拨号 fake 监听（输出 listening 而非帮助）。
  - 空 SQLite 安装：旧版 `uri -h`/`migrate -h`/`healthcheck -h` 及解析错误也执行命令，创建 `.s-ui-locks` 与 `s-ui.db`/`-wal`/`-shm`；`migrate -h` 在空安装 rc=0 而不显示帮助。
  - 空/未决 PG：旧版 `migrate -h` 等忽略参数仍走维护锁并访问/初始化数据库（PG 空库产生 public 表，未决 PG 同样进入守卫/锁检查而非帮助）。
  - 红灯结果为 5 个顶层测试失败、60 个子测试失败；旧证据未删改。

### 2. 无业务旗标 FlagSet 前置参数处理（`cmd/cmd.go`）

- 在 `ParseCmd` 的 `uri`、`migrate`、`healthcheck` 分支实际执行函数前调用 `parseNoFlagCommand(name, usage, os.Args[2:])`：
  - 使用标准 `flag.NewFlagSet(name, flag.ContinueOnError)`、无任何业务旗标，丢弃 FlagSet 自身错误/用法输出，使任意附加旗标或位置参数内容不会回显。
  - `-h`/`--help`（`flag.ErrHelp`）：向 stderr 输出固定可辨认用法 `Usage: s-ui uri` / `Usage: s-ui migrate` / `Usage: s-ui healthcheck` 及一行说明，返回成功退出 0；不取维护锁、不检查意图/配置、不初始化或读取数据库、不拨号、不查公网 IP。
  - 未知旗标、多余位置参数（含 `--` 后的位置参数）：输出固定 `s-ui <name>: invalid arguments` 加同一用法，退出 2；不输出原始参数/旗标内容（测试用敏感哨兵值断言不回显）；不取锁、不检查意图、不碰 DB/网络。
  - 无参数：FlagSet 解析成功且 `NArg()==0`，继续执行原函数，行为完全不变（既有正常 uri/migrate/healthcheck、healthcheck 锁外意图拒绝及维护锁并存语义保留）。
- 仅针对这三个无参数命令；其他命令原有参数解析路径未改。`updateAdmin`/`updateSetting` 外层死包装删除后默认 `admin`/`setting` 仍经 `updateAndShowAdmin`/`updateAndShowSetting` 单锁回调覆盖更新再展示，`admin -reset` 仍在确认后才拿锁。

### 3. 测试与证据（umask 077、临时 SQLite、私有 PG17 Unix socket 禁 TCP）

- 资源：临时 SQLite、私有 PG17 集群 `/tmp/sui-dbadmin-pg-*` 以 `LC_ALL=C initdb -E UTF8 -U postgres` + `-h ''`/`listen_addresses=''` 仅私有 Unix socket、无 TCP，随机回环 fake 监听与测试子进程本地公网 IP 桩；运行后 PG 集群已停止删除；未接触现场/2095/真实凭据/其他工作树/main。
- 新增 `cmd/operation_guard_help_test.go` 覆盖：三个命令的 `-h`/`--help` 与未知旗标/多余位置参数，在未决意图、父进程持维护锁、空 SQLite、空 PG、未决 PG 下，均不创建 `.s-ui-locks`/SQLite 文件、不改 SQLite 字节、不建 PG public 表、不拨号 fake 回环、不回显敏感参数；`cmd/operation_guard_cli_test.go` 测试子进程仅在测试环境变量下使用本地公网 IP 桩（生产 `getPanelPublicIP` 仍为 `getPublicIP`，不读环境）。
- 绿灯日志（`tmp/v6b2b2-help-evidence/`）：
  - `green-v6b2b2-help-dual.log`：`SUI_TEST_PG_DSN=... go test ./cmd -run '^TestV6B2b2' -count=1 -v`（umask 077）→ 19 个顶层 PASS / 0 FAIL / 0 SKIP，同时回归原有 14 项 B2b2 操作守卫/健康检查/维护锁测试。
  - `race-v6b2b2-help.log`：`go test -race ./cmd -run '^TestV6B2b2' -count=1 -v`（双库，umask 077）→ 19 PASS / 0 FAIL / 0 SKIP。
  - `green-existing-cli-smoke.log`：既有 `TestFreshStatusExitCodes`、`TestBackupDbErrorsAndSuccess`、`TestCLIBackupRespectsInterprocessLock`、`TestCLIDBMigrateRespectsInterprocessLock`、`TestCLIRestoreWaitsWithoutHoldingLockThenRestores`、`TestDBMigrateCLIPreflightConfirmAndReplay`、`TestDBMigrateCLICrossProcessState` → 7 PASS / 0 FAIL。
  - `vet.log`、`build.log`、`build-linux-amd64.log`、`build-linux-386.log`、`diff-check.log`：`go vet ./cmd .`、`go build ./cmd/... .`、Linux amd64/386 静态构建、`git diff --check` 均通过。
- 边界：本轮仅修正 `uri`/`migrate`/`healthcheck` 帮助与参数错误前置；不改变无参数运行路径、healthcheck 前轮已有“意图检查→OpenDB 时间窗待决只读”边界、维护锁/离线锁协议、restore、HTTP/后台/核心/ImportDB；未新增清标记/解锁/绕过开关；未复跑全仓矩阵。
