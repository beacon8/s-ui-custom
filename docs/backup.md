# `.suibak` 备份与上传恢复

面板与 CLI 的备份自动识别当前后端（SQLite 或 PostgreSQL），统一输出 `.suibak` 文件。上传恢复按真实表布局兼容旧版（含 v1.10.5、v1.10.6 与 16–20 表可迁移历史布局），自动升级归一化到当前结构，并把 SQLite ↔ PostgreSQL 备份转换到当前配置的目标库（不修改数据库连接配置）；高版本、未知结构或不兼容备份在停核前拒绝。

## 文件格式与一致性

`.suibak` 是流式容器：

```
SUIBAK1
{"format":"suibak","formatVersion":1,"schemaVersion":"<版本>","dbType":"sqlite|postgres","createdAt":"...","excluded":["stats"],"tables":[{"name":"clients","rows":123}],"payloadSha256":"<hex>","payloadBytes":123}
<gzip 压缩的 NDJSON：{"table":"...","rows":[{列:值}]}>
```

- SQLite：在 WAL 下使用独立的只读快照事务（`_txlock=deferred`），不长时间挡住写入方。
- PostgreSQL：在 `REPEATABLE READ READ ONLY` 事务中读取全部表，得到一致的 MVCC 快照。
- `exclude=stats,changes`（面板勾选或 `sui backup -exclude`）只把指定表写入 `excluded`，不包含数据；直接上传恢复会清空当前库中这些表的数据，避免混入目标原有数据（不删除无关表；受控迁移保持其独立语义）。
- 所有表/列来自程序自身模型白名单；JSON 列按 JSON 值原样保存。

## 命令行

```bash
# 备份（自动识别当前后端）
SUI_DB_TYPE=postgres SUI_DB_DSN='postgres://<user>:<password>@<host>:5432/<db>?sslmode=require' \
  sui backup -output s-ui.suibak
sui backup -output s-ui.suibak -exclude stats,changes
sui backup -output - > s-ui.suibak

# 恢复：先校验并显示来源、版本、各表行数，确认后执行
sui restore -input s-ui.suibak
sui restore -input s-ui.suibak -yes
```

## 面板

- 设置页/首页的备份按钮下载 `.suibak`（沿用 `api/getdb?exclude=...` 路径，响应文件名后缀 `.suibak`）。
- 恢复文件选择后调用 `api/restorePreview`：服务端先完整校验容器（清单、SHA256、大小、表列白名单、类型、行数），返回来源后端、版本、排除项、各表行数与是否兼容；预览不修改数据。
- 确认后调用 `api/restoreConfirm`：服务端执行恢复，成功后延迟发送 SIGHUP 重新加载应用（与旧导入行为一致）。
- 预览通过 `api/importdb` 的旧 SQLite `.db` 导入接口仍保留兼容（PostgreSQL 模式下仍明确拒绝）。

## 恢复流程与安全边界

1. 按内容识别文件格式（首行 `SUIBAK1`），不看扩展名；拒绝截断、损坏、校验和不符、未知表/列、类型不符、行数不符的文件。
2. 按真实表布局解析清单（旧版在隔离环境升级归一化到当前 21 表结构），拒绝高于当前版本、未知结构/表列或不兼容布局；跨引擎备份进入当前配置的目标库并自动转换，不修改连接配置。
3. 一致性边界：PostgreSQL 先在恢复事务内对将被替换的表加 `ACCESS EXCLUSIVE` 锁（SQLite 的 `BEGIN IMMEDIATE` 事务本身已持有写锁），随后在同一事务内写安全备份 `pre-restore-<随机>.suibak`（数据目录；SQLite 与数据库文件同目录）。从加锁到提交之间，其他事务无法提交对这些表的写入；提交后到达的写入在新数据上执行，不会被安全备份未覆盖的静默覆盖。
4. 在同一事务内，用 `CREATE TEMP TABLE ... AS SELECT ... WHERE 1=0` 建临时暂存表，按白名单列参数化批量插入、核对每表行数；然后切换正式表：删除后从暂存表复制，并清空被排除的表（不删除无关表），提交前核对包含表行数与被排除表为空；维护当前结构标记与库内版本。
   - PostgreSQL 自增序列用 `ALTER SEQUENCE ... RESTART WITH <max+1|1>` 重置；该语句随事务回滚（`setval` 不随事务回滚，已弃用），空表从 1 开始。
   - SQLite 同步重置 `sqlite_sequence`（空表删除对应序列行，非空表设为 MAX(id)）。
5. 任一步失败整体回滚（包括序列变更与临时表），原数据保持可用；安全备份文件保留。
6. 上传内容从不作为 SQL/脚本执行；表名列名来自程序白名单，值全部走参数绑定。面板上传暂存文件权限 0600、预览后 15 分钟内有效，确认或过期即删除。

原生 `pg_dump` / `pg_restore` 仅用于受信任的运维灾备路径，不属于上传恢复：见 [postgresql.md](postgresql.md)。

## 敏感数据与加密评估

- 备份包含业务敏感数据：管理员密码哈希、API Token、订阅令牌密文、客户端配置、TLS 配置、`settings.secret` 等；**不包含数据库连接密码**（连接信息只在 `/etc/s-ui/database.env` 或环境变量中）。
- 默认不加密：目前没有独立的密钥托管或口令管理，若用库内 `settings.secret` 加密，丢失实例时备份也无法解密，因此未引入伪加密。文件通过 0600 权限、仅认证管理员可下载、临时文件 0600 并在使用后删除、日志不打印行内容来保护。
- 如需静态加密，可在运维层使用 `gpg --symmetric` 或加密卷；后续可在 03D 评估口令派生密钥（如 scrypt + AEAD）的可选加密。

## 实测范围

- Go 测试覆盖两库：完整往返恢复、旧版本（1.10.5/1.10.6/1.9.0 旧布局）兼容恢复、跨引擎双向恢复、排除表清空（不混入目标旧数据）与无关表保留、自增序列、安全备份、截断/损坏/高版本/未知结构/类型不符、失败原库回滚保护、恢复后 InitDB 重开与 API 下载-预览-确认-恢复。
- 原生 `pg_dump`/`pg_restore` 在本地 PostgreSQL 17 实测备份并恢复到新库。
- 未测试项：Linux 面板浏览器端到端交互（留待最终验收用 Ego Lite 实测）。
