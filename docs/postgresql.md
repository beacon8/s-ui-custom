# PostgreSQL 后端配置

默认数据库仍是 SQLite，程序未配置时不会主动切换。设置 `SUI_DB_TYPE=postgres` 后使用 PostgreSQL，连接串由 `SUI_DB_DSN` 提供。

## 安装器选项

全新交互安装时，`install.sh` 提供三选一：

1. 自动安装本机 PostgreSQL（推荐）：通过系统软件源安装并启动 PostgreSQL，监听 `127.0.0.1:5432`，创建非超级用户角色 `sui` 与同名数据库，生成 32 位随机密码并写入配置。
2. SQLite：保持原有单文件路径与行为。
3. 连接已有 PostgreSQL：输入主机、端口、库名、用户名与密码；远程主机的 `sslmode` 必须是 `require`、`verify-ca` 或 `verify-full`。

非交互安装（未设置 `SUI_INSTALL_DB_CHOICE` 且 stdin 不是终端）沿用原有 SQLite 默认行为。自动化可用 `SUI_INSTALL_DB_CHOICE=auto-pg|sqlite|external-pg` 选择同一流程。已安装过的环境（存在 SQLite 文件或 `/etc/s-ui/database.env`）升级/复装时直接沿用原配置，不覆盖已有角色、数据库或管理员。

## 连接配置

- 配置文件：`/etc/s-ui/database.env`，目录 0700、文件权限 0600（root）。
- 内容：`SUI_DB_TYPE=postgres` 与 `SUI_DB_DSN=postgres://<user>:<password>@<host>:<port>/<database>?sslmode=<mode>`。
- 服务（systemd 通过 `EnvironmentFile=-/etc/s-ui/database.env`，OpenRC 下由程序读取）和所有 `sui` 子命令读取同一文件；显式环境变量优先于文件。
- 也可以继续只用环境变量，例如：

```bash
export SUI_DB_TYPE=postgres
export SUI_DB_DSN='postgres://<user>:<password>@<host>:<port>/<database>?sslmode=require'
```

- 未知 `SUI_DB_TYPE`、缺少 `SUI_DB_DSN` 或连接失败都会直接报错，不会创建或回退到 SQLite 文件。
- 密码不出现在命令行参数、日志或安装输出中；备份数据不包含数据库连接密码。

## 初始化与升级

```bash
sui migrate
```

PostgreSQL 模式直接按当前版本 schema 建表/补列，并在 `settings` 表记录版本；不执行只针对旧 SQLite 文件的 1.x 历史迁移，也不运行 `PRAGMA` / WAL checkpoint。重复执行是幂等的，不会覆盖已有管理员、设置或数据。SQLite 旧库升级路径保持不变。

## 备份与恢复

SQLite 与 PostgreSQL 统一使用面板/CLI 的 `.suibak` 备份包（同库恢复，按内容识别后端与版本），格式、安全边界与流程见 [backup.md](backup.md)。面板备份、预览与确认恢复接口以及 `sui backup`、`sui restore` 命令支持两种后端，排除历史统计使用 `-exclude stats,changes` 或面板勾选。

PostgreSQL 原生工具仅用于受信任的运维灾备路径（`.suibak` 不走 `pg_dump`/`psql` 执行上传 SQL）。使用 libpq 环境变量传连接信息，避免密码进入命令行参数或 shell 历史：

```bash
read -r -s -p 'PostgreSQL password: ' PGPASSWORD; export PGPASSWORD
export PGHOST=<host> PGPORT=<port> PGUSER=<user> PGDATABASE=<database> PGSSLMODE=<mode>

pg_dump -Fc -f s-ui.dump
pg_restore --clean --if-exists -d <database> s-ui.dump
```

恢复后执行 `sui migrate` 并检查管理员与业务数据。SQLite 与 PostgreSQL 之间的自动数据搬迁工具属于后续阶段（02D）。

## 测试

- SQLite 与 PostgreSQL 双库测试：`SUI_TEST_PG_DSN='postgres://<user>@<host>:5432/<admin_db>?sslmode=disable' go test ./... -count=1`
  测试只在 `<admin_db>` 旁创建并删除随机命名的 `sui_test_*` 数据库，不会改动或删除 `SUI_TEST_PG_DSN` 指向的库；未设置该变量时 PostgreSQL 用例跳过。
- 规模基线（隔离空库）：`SUI_DB_TYPE=postgres SUI_DB_DSN='postgres://<user>@<host>:5432/<scale_db>?sslmode=disable' SUI_SCALE_CLIENTS=100000 go test ./service -run TestScaleSeedAndQueries -v -count=1 -timeout 30m`
