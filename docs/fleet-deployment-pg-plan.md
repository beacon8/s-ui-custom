# S-UI Custom 多节点真机持久化接入（A1）与 PostgreSQL 双库实测（C6）方案

- **目标仓库**：`s-ui-custom`（分支 `feat/multi-node-fleet`，起点 `135a68c`）
- **交付范围**：
  - **A1（真机持久化接入）**：打通 Linux 副服务器 `systemd` 持久化配置、面板 UI 免 SSH 热接入主控、以及纯探针 `systemd` 开机自启一键命令。
  - **C6（PostgreSQL 双库实测）**：使用临时私有 Unix socket PostgreSQL 实例实跑 `s-ui-23` 全套数据库/服务/API 双库回归与 `-race`，修复任何 PG 方言问题并留存实测记录（跑完清理临时 PG，不触碰系统 PG 实例）。
- **红线**：不改版本号、不 `git push`、不打标签、不触碰现场 2095 实例与系统数据库服务、不改 `s-ui/`。

---

## 一、A1：真机持久化接入方案

### 1.1 配置加载优先级与持久化（零破坏现有单机）

内嵌 Agent 启动配置按以下确定性优先级解析（高优先级覆盖低优先级）：

1. **显式进程环境变量**（`source = "env"`）：`SUI_HUB_URL`、`SUI_HUB_NODE_KEY`、`SUI_HUB_SECRET`、`SUI_HUB_INSECURE`（及可选 `SUI_HUB_INTERVAL`、`SUI_HUB_NET_IFACE`、`SUI_HUB_EGRESS_V4_URL`、`SUI_HUB_EGRESS_V6_URL`）。
2. **环境文件**（`source = "file"`）：`SUI_HUB_ENV_FILE` 指定路径，未指定时默认检查 `/etc/s-ui/hub.env`（文件不存在时静默跳过；解析 `KEY=VALUE` 行，支持去除引号与注释行，复用与 `database.env` 一致的安全解析风格）。
3. **数据库持久化配置**（`source = "db"`）：`settings` 表中的受控键（仅当 `hubEnabled == "true"` 且 `hubUrl`、`hubNodeKey`、`hubSecret` 均非空时启用）：
   - `hubEnabled`（`"true"` / `"false"`）
   - `hubUrl`
   - `hubNodeKey`
   - `hubSecret`
   - `hubInsecure`（`"true"` / `"false"`）
   - **安全保护**：将以上 5 个键（至少 `hubSecret` 及全部 `hub*` 键）加入 `service/setting.go` 的 `protectedSettings`，防止通用 `GetAllSetting` / `SaveSettings` 泄露明文密钥或被无关设置页覆盖。

### 1.2 `s-ui.service` 持久化支持

- 在 `s-ui.service` 的 `[Service]` 段 `EnvironmentFile=-/etc/s-ui/database.env` 下方新增一行：
  ```ini
  EnvironmentFile=-/etc/s-ui/hub.env
  ```
- 带 `-` 前缀，文件不存在时不影响现有单机 `systemd` 服务启动。
- 注意：`s-ui-custom/AGENTS.md` 提醒修改 `s-ui.service` 后在交付中区分本机静态检查与 Linux systemd 实机未测项。

### 1.3 副服务器面板内热配置接入（免 SSH + 不重启 sing-box）

- **运行时控制器**（`service/embedded_agent_manager.go` 或扩展 `service/node_agent.go` + `app/app.go` 挂载）：
  - 维护内嵌 Agent 生命周期（`Start`、`Reload`、`Stop`）及实时运行态：`source`、`connected`、`connectedAt`、`lastError`、`hubUrl`、`nodeKey`。
  - 面板 `Start` 时注册内部 `apiv2` `http.Handler` 并按优先级启动内嵌 Agent；`Stop`/`RestartApp` 时优雅关闭。
  - 当管理员通过 API 保存数据库 Hub 配置时，若当前未被 `env`/`file` 接管，**立即热停止旧 Agent goroutine 并按新配置拉起新连接（不触碰 sing-box 核心、不断开任何代理用户连接）**；关闭 `enabled=false` 时立即断开连接。
- **专用 API（挂载于 v1 & v2，属于单机/副机设置，允许经 `X-SUI-Node-ID` 查看或在本机直接配置）**：
  - `GET /hubLink`：返回脱敏状态与配置：
    ```json
    {
      "source": "db",
      "envControlled": false,
      "enabled": true,
      "hubUrl": "https://hub.example.com:2095/app",
      "nodeKey": "nd_xxxx",
      "hasSecret": true,
      "insecure": false,
      "connected": true,
      "connectedAt": 1797972000,
      "lastError": ""
    }
    ```
    （`hubSecret` 永不回显明文！）
  - `POST /hubLink`（JSON Body：`{ enabled, hubUrl, nodeKey, secret, insecure, clearSecret }`）：
    - 校验：`enabled=true` 时校验 `hubUrl`（`http`/`https` 合法 URL）、`nodeKey` 非空，且 `secret` 非空或库中已有 `hubSecret`（`secret` 为空字符串且 `clearSecret!=true` 时保留原密钥）。
    - 若当前由 `env`/`file` 接管，落库前/后明确返回提示或拒绝误操作（推荐：允许保存或返回清晰状态字段 `overriddenByEnv: true` 并在 UI 显式提示环境变量优先级）。
    - 保存成功后立即触发热重载并返回最新 `HubLinkStatus`。
- **前端 `Settings.vue` 新增「主服务器接入（Hub Link）」区块**：
  - 展示当前连接状态徽标（已连接 / 连接异常 + 错误详情 / 未启用）与配置来源徽标（环境变量 / `hub.env` / 面板配置）。
  - 提供表单：启用开关、主服务器地址、Node Key、Node Secret（密码框，已有密钥时显示留空保持提示）、跳过 TLS 证书校验开关；按钮「保存并连接」与「刷新状态」。
  - 同步补齐 `en`、`zhcn`、`zhtw` 文案。

### 1.4 主控一键持久化接入命令升级（`BuildInstallCommands` + `Nodes.vue` 弹窗）

扩展 `service.InstallCommands` 结构（保持既有字段兼容不破坏老测试）：
- `Monitor`：原有前台纯探针命令（排障/容器用）
- `Relay`：原有独立代理命令
- `PanelEnv`：原有环境变量内容
- **新增 `PanelSystemd`**：Linux 副面板一键持久化接入命令（自动以 `0600` 权限写入 `/etc/s-ui/hub.env` 并 `systemctl restart s-ui`，含合法单引号防注入转义）
- **新增 `MonitorSystemd`**：Linux 纯探针一键持久化注册并启动 `s-ui-agent.service` 开机自启命令（写入 `0600` 权限 `/etc/s-ui/agent.env` + `/etc/systemd/system/s-ui-agent.service` + `systemctl daemon-reload && systemctl enable --now s-ui-agent`）
- **新增 `UninstallAgent`**：纯探针 `s-ui-agent.service` 一键停止并卸载命令

前端 `Nodes.vue` 的「接入命令」弹窗改为清晰分标签展示：
1. **面板免 SSH 配置**（直接展示可逐项复制的 Hub URL / Node Key / Node Secret，指引粘贴到副服务器「系统设置 → 主服务器接入」）；
2. **Linux 面板持久化（systemd）**（一键写入 `/etc/s-ui/hub.env` 并重启 `s-ui`）；
3. **纯探针开机自启（systemd）**（一键安装 `s-ui-agent.service` + 卸载命令）；
4. **高级 / 容器命令**（原有前台 `sui agent` 与 `PanelEnv` 片段）。

---

## 二、C6：PostgreSQL 双库实测方案

1. **隔离私有 PG 实例**：
   - 使用 `/opt/homebrew/bin/initdb` 与 `/opt/homebrew/bin/pg_ctl` 在临时目录（如 `/tmp/sui-pg-c6-<ts>`）初始化并启动私有 PG（`-o "-c listen_addresses='' -k <sockdir> -p 55499"`，禁 TCP，零干扰宿主机 PG 5432）。
   - 构造 `SUI_TEST_PG_DSN="postgres://<whoami>@localhost:55499/postgres?host=<sockdir>&sslmode=disable"`。
2. **必跑双库测试矩阵（确认 PG 用例真实执行、非 SKIP）**：
   - `SUI_TEST_PG_DSN=... go test -count=1 -v ./database -run 'Node|Fleet|Schema|Suibak|Compat|Restore|Migration'`
   - `SUI_TEST_PG_DSN=... go test -count=1 ./database`
   - `SUI_TEST_PG_DSN=... go test -race -count=1 ./service -run 'Node|Fleet|Backup|HubLink'`
   - `SUI_TEST_PG_DSN=... go test -race -count=1 ./api -run 'Node|Fleet|Backup|HubLink'`
3. **问题修复与清理**：
   - 若 PG 双库暴露任何 SQL 方言、列类型、约束、序列或备份转换问题，就地修复并补充双库回归断言，直到 SQLite + PostgreSQL 全部绿灯。
   - 测试完成后务必 `pg_ctl -D <dir> stop -m fast` 并删除临时 PG 数据目录。
4. **文档收口**：
   - 在本文件末尾记录：PG 版本、实际运行命令、各包通过/跳过情况、修复项（如有）、以及未在真实 Linux systemd 机器上运行 `systemctl` 的未测边界。

---

## 三、实施记录与实测结果

### A1 真机持久化接入
- `s-ui.service` 增加可选 `EnvironmentFile=-/etc/s-ui/hub.env`（不破坏单机无文件启动）。
- `service/embedded_agent_manager.go` 实现 `env > file (/etc/s-ui/hub.env / SUI_HUB_ENV_FILE) > db (settings)` 优先级解析与免重启热连接控制器（不重启 sing-box 核心）；5 个 `hub*` 键均加入 `service/setting.go` 的 `protectedSettings`，防止通用 settings 接口回显或覆盖密钥。
- `api/hub_link.go` 在 v1/v2 注册 `GET /hubLink` 与 `POST /hubLink`；`frontend/src/components/HubLinkPanel.vue` 挂载到 `Settings.vue` 的 `t7` 标签页。
- `service/node_service.go` 扩展 `InstallCommands`（保留原有 `Monitor`/`Relay`/`PanelEnv`，新增 `PanelSystemd`/`MonitorSystemd`/`UninstallAgent` 并做 POSIX 单引号转义）；`Nodes.vue` 接入命令弹窗升级为 4 标签展示。
- 补齐 `service/hub_link_test.go`、`api/hub_link_e2e_test.go` 及 `en`/`zhcn`/`zhtw` 文案。

### C6 PostgreSQL 双库实测结果
- **环境**：本机私有 Unix socket 临时实例 **PostgreSQL 17.10 (Homebrew)**（`listen_addresses=''`，禁用 TCP，启动时需 `LC_ALL=C LANG=C` 避免 macOS locale 多线程告警），测完已 `pg_ctl stop -m fast` 并删除临时目录 `/tmp/sui-pg-c6-PNmYUF`（未触碰系统 PG 5432）。
- **实跑结果（全绿，零 PG 用例跳过）**：
  - `go test -count=1 ./database` → **PASS**（`52.799s`，SQLite + PostgreSQL 17.10 双库含 `managed_nodes`、`fleet_backup_*`、`s-ui-21`/`s-ui-22` → `s-ui-23` 升级与跨引擎备份恢复）
  - `go test -race -count=1 -v ./service -run 'Node|Fleet|Backup|HubLink'` → **PASS**（`10.872s`）
  - `go test -race -count=1 -v ./api -run 'Node|Fleet|Backup|HubLink'` → **PASS**（`7.101s`；仅 `TestIntegrationV503HistoricalBackupHTTPRestore` 因未设 `SUI_SCHEMA_FIXTURE_DIR` 跳过）
- **方言修复项**：无（`s-ui-23` 全部表结构与 SQL 查询均一次性通过 PostgreSQL 17.10 严格校验）。

### 未测边界
- 本机为 macOS，未在真实 Linux `systemd` 主机实跑 `systemctl restart s-ui` 与 `s-ui-agent.service` 安装/卸载/开机自启路径（已通过静态检查、POSIX 转义单测及 `s-ui.service` 语法审阅）。
