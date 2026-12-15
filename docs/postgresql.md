# PostgreSQL 后端配置

默认数据库仍是 SQLite，行为、文件路径与备份方式不变。设置 `SUI_DB_TYPE=postgres` 后使用 PostgreSQL，连接串由 `SUI_DB_DSN` 提供。

## 配置

```bash
export SUI_DB_TYPE=postgres
export SUI_DB_DSN='postgres://<user>:<password>@<host>:<port>/<database>?sslmode=disable'
```

- 未设置 `SUI_DB_TYPE` 或设为 `sqlite`：沿用 `SUI_DB_FOLDER` 下的 `s-ui.db`。
- 未知 `SUI_DB_TYPE`、缺少 `SUI_DB_DSN` 或连接失败都会直接报错退出，不会创建或回退到 SQLite 文件。
- `sui`（服务）、`sui admin`、`sui setting`、`sui healthcheck`、`sui backup`、`sui migrate` 读取同一组环境变量；systemd 安装时把这两个变量写入服务环境（例如 `/etc/default/s-ui` 或 `systemctl edit s-ui`），容器通过 `docker run -e` / `docker-compose.yml` 传入。

## 初始化与升级

```bash
sui migrate
```

PostgreSQL 模式直接按当前版本 schema 建表/补列，并在 `settings` 表记录版本；不执行只针对旧 SQLite 文件的 1.x 历史迁移，也不运行 `PRAGMA` / WAL checkpoint。重复执行是幂等的，不会覆盖已有管理员、设置或数据。SQLite 旧库升级路径保持不变。

## 备份与恢复

面板的 `.db` 导出/导入和 `sui backup` 只适用于 SQLite。PostgreSQL 模式会拒绝 SQLite 导入并提示原生工具，备份/恢复使用 `pg_dump` / `pg_restore`：

```bash
# 备份（自定义格式，含 schema 与数据）
pg_dump --dbname="$SUI_DB_DSN" -Fc -f s-ui.dump

# 恢复到一个空库（会重建对象；已有面板进程时先停止服务）
pg_restore --clean --if-exists --no-owner --dbname="$SUI_DB_DSN" s-ui.dump

# 恢复后检查并启动
sui migrate
```

验证恢复：对目标库执行 `sui admin -show` 确认管理员仍存在，面板登录后核对客户端/入站/订阅数量。SQLite 与 PostgreSQL 之间的数据搬迁工具不在本阶段范围。

## 测试

- SQLite 与 PostgreSQL 双库测试：`SUI_TEST_PG_DSN='postgres://<user>@<host>:5432/<admin_db>?sslmode=disable' go test ./... -count=1`
  测试只在 `<admin_db>` 旁创建并删除随机命名的 `sui_test_*` 数据库，不会改动或删除 `SUI_TEST_PG_DSN` 指向的库；未设置该变量时 PostgreSQL 用例跳过。
- 规模基线（隔离空库）：`SUI_DB_TYPE=postgres SUI_DB_DSN='postgres://<user>@<host>:5432/<scale_db>?sslmode=disable' SUI_SCALE_CLIENTS=100000 go test ./service -run TestScaleSeedAndQueries -v -count=1 -timeout 30m`
