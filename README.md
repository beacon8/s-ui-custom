# S-UI Custom

基于 [alireza0/s-ui](https://github.com/alireza0/s-ui) 1.6.8 与 [alireza0/s-ui-frontend](https://github.com/alireza0/s-ui-frontend) 的定制版，面向 Debian 等 Linux 系统发布。管理界面使用 Ant Design Vue + Vite，后端使用 Go 与 sing-box 内核，前端源码位于 `frontend/` 并随主仓库一起发布。

本版本为 **v1.11.0**。保留上游后端与前端的 GPLv3 授权，见 [LICENSE](LICENSE) 与 [frontend/LICENSE](frontend/LICENSE)。

[下载发行包](https://github.com/beacon8/s-ui-custom/releases) · [上游后端](https://github.com/alireza0/s-ui) · [上游前端](https://github.com/alireza0/s-ui-frontend)

## 目录

- [版本亮点](#版本亮点v1110)
- [目录结构](#目录结构)
- [环境与架构](#环境与架构)
- [同标签安装与校验](#同标签安装与校验)
- [从 v1.9.0 备份升级与回退](#从-v190-备份升级与回退)
- [面板登录与服务管理](#面板登录与服务管理)
- [双库、备份、恢复与迁移](#双库备份恢复与迁移)
- [按节点添加 SOCKS、客户绑定与路由热更新](#按节点添加-socks客户绑定与路由热更新)
- [订阅与节点导出](#订阅与节点导出)
- [配额、流量计量与限速](#配额流量计量与限速)
- [异常对账](#异常对账)
- [常见问题](#常见问题)
- [构建与发布](#构建与发布)
- [文档链接](#文档链接)

## 版本亮点（v1.11.0）

- **多节点联邦管理（主/副服务器总览与透明代理）**：主控面板新增「服务器总览」（`/nodes`）与顶栏全局节点切换器，清晰区分 **主服务器（Primary）** 与 **副服务器（Secondary）**；支持 Agent 反向长连（`WSS + yamux` 多路复用，无需开放子节点管理端口，HMAC-SHA256 + 时间戳 + Nonce 防重放）与存量面板 Pull 直连，统一查看各台服务器的公网出口 IPv4/IPv6、CPU、内存、磁盘、实时上下行带宽（过滤虚拟网卡）、开机运行时长、sing-box 状态、业务摘要与近 1 小时内存趋势图；支持一键切入任意在线副服务器复用全套管理页面（流式透传，防环路，上游认证错误不触发主控误登出）。
- **集中备份与恢复中心（`/backups`）**：支持在服务器总览与备份中心多选主/副服务器执行立即集中备份与定时集中备份计划（支持每日/每周/间隔与动态全选 `allTargets` 自动覆盖新接入副机），所有 `.suibak` 备份统一校验并保存在主服务器受控目录；提供备份档案上传入库、表行数明细与一键磁盘 SHA256 完整性复验、保护锁（防误删与防自动轮换）、批量删除、两步安全原机/跨机恢复向导、覆盖健康度漏备提醒，以及完整的备份/恢复日志（支持筛选、一键重试与清理旧日志）。`.suibak` 布局升级为 `s-ui-23`（兼容 `s-ui-21`/`s-ui-22` 历史备份升级），已通过 SQLite 与 PostgreSQL 17.10 双库实测。
- **副服务器真机持久化接入**：`s-ui.service` 支持 `EnvironmentFile=-/etc/s-ui/hub.env`；内嵌 Agent 按 `显式环境变量 > /etc/s-ui/hub.env > 面板数据库配置` 确定性加载；副服务器「系统设置」新增「主服务器接入」卡片支持免 SSH 热重连；主控「接入命令」弹窗分标签提供免 SSH 参数、Linux 面板 `systemd` 持久化命令与纯探针 `s-ui-agent.service` 一键开机自启/卸载命令。

## 版本亮点（v1.10.9）

- **回退 accept 后设置接收缓冲的逻辑**：v1.10.8 对已建立的 TCP 连接调用 `SO_RCVBUF` 会锁住 Linux 接收窗口自动调优，在 170 ms 高 RTT 链路上把上行吞吐压到约 3 Mbps；v1.10.9 移除该逻辑，恢复内核自动调优，上行限速继续由用户态令牌桶按配置生效。
- **保留 VLESS 限速回归测试**：保留 plain TCP + managed route 的 VLESS 上下行独立限速 E2E（验证服务端转发速率 `sinkRecv` 受 6 Mbps 约束、下载 10→20 Mbps 热更新生效且上传仍受限），并保留 `ratee2e` 构建下 `freeTCPPort` 重复定义的修复。

## 版本亮点（v1.10.7）

- **旧版备份直接上传恢复（SQLite ↔ PostgreSQL 自动转换）**：面板上传恢复按真实表布局判定兼容性，支持 v1.10.5、v1.10.7 及结构可迁移的更早版本（16–20 表历史布局自动归一化为当前 21 表结构），支持换服务器、同引擎换库和 SQLite ↔ PostgreSQL 双向自动转换到当前配置的目标库；不修改数据库连接配置，也不切换后端配置。
- **统一覆盖确认、有序停核与排除表清空**：确认前完整预览来源、目标后端、版本、结构布局、各表行数与排除项；明确确认全量覆盖并接受断网后，有序停止旧核心并结清流量、生成恢复前安全备份，在单个事务内替换表（不合并），成功后正常重启面板；任一步失败整体回滚并保留原库与安全备份。旧默认排除 `stats`、`changes` 的备份可直接恢复：排除表在恢复后清空，避免混入目标原有数据；仅清空这些表，不删除无关表；客户身份、凭据、订阅、绑定路由、余额与已含历史保留，当前结构标记与库内版本维护为当前版本。
- **兼容边界与明确拒绝**：不兼容布局、未知结构/表列和高于当前版本的备份会在停止核心前明确拒绝，高版本不会自动降级；排除 `changes` 仅表示恢复后清空该表，不再阻止上传恢复或跨引擎转换；受控跨库迁移面板保持独立空目标与手工切换流程，不替代直接上传恢复。
- **限制与操作提示**：确认恢复会中断网络并重启面板，请提前安排维护窗口并保留恢复前安全备份；恢复只作用于当前配置的目标库，不修改 `/etc/s-ui/database.env`；面板「下载到本地」默认仍仅排除 `stats`、保留 `changes`；`SUI_LANG=zhcn` 安装/升级仍固定使用同标签脚本与安装包。
- **备份恢复界面精简**：设置→备份与主页备份弹窗复用同一界面，首屏只显示连接状态、数据库大小、最近备份结果和“下载到本地 / 备份到服务器 / 上传恢复”主操作；排除项、配置导出、备份历史下载、预览确认、覆盖重启与敏感数据提醒保留，定时备份、数据库详情、跨库迁移默认折叠，移除统计口径英文原文块。

- **客户表单全选按钮样式**：客户新增/编辑弹窗入站标签右侧的“全选”改为主题蓝描边次按钮，去掉易误解为已选复选框的图标，与选择框同行等高、窄屏不挤出，保留提示、可访问名称、全选事件与分页行为。

## 版本亮点（v1.10.3）

- **导入路由可手动编辑**：批量导入与已有受管路由在路由表中改为可编辑行，去掉操作列“自动管理”只读徽标，复用原表单的编辑、删除、上下移动操作，搜索与分页保持不变；编辑匹配条件、出口或顺序会转为显式规则并移除旧绑定，避免旧绑定抢先命中；未编辑绑定继续按原方式热更新，删除路由不删除客户或出站，保存失败整体回滚。
- **客户表单精简**：客户弹窗移除独占出口字段并预加载入站选项，减少首次打开时的重复加载。

## 版本亮点（v1.10.2）

- **入站与独占出口下拉**：客户弹窗首次打开即加载入站与独占出口远程选项，不再需要先手动触发或重复操作。
- **统一路由表展示**：路由列表统一展示手工规则与自动管理规则，生成路由在路由表中可见，受管规则仍保持只读。
- **导入错误中文化**：中文界面导入节点时的错误提示已完成本地化，不再混入英文原始报错。
- **PostgreSQL 安装目录告警**：安装器运行 `psql`/`pg_ctl` 等数据库管理工具时切换到安全目录，避免在受限工作目录下出现权限告警或失败。

## 版本亮点（v1.10.1）

- **双库安装与升级**：默认 SQLite；全新交互安装可选“自动安装本机 PostgreSQL”“SQLite”或“连接已有 PostgreSQL”，数据库连接统一由 `/etc/s-ui/database.env` 共享（目录 `0700`、文件 `0600`），systemd 与 OpenRC 服务及 `sui` 子命令使用同一份配置。已有安装升级时沿用原数据库与管理员，不会重新初始化或覆盖。面板内更新会把连接环境写入 `/run/s-ui` 的私有临时文件，不再把密码放进 `systemd-run` 命令行；停服务或迁移失败时保持服务停止，不会让新二进制在未迁移的库上启动。
- **客户端流量计量与停核结清**：默认 `SaveStats` 只把已证实稳定客户 ID 的面板来源计入客户用量，覆盖 VLESS、VMess、Trojan、Shadowsocks、Hysteria、Hysteria2、TUIC、Snell，以及 Naive、AnyTLS 和 ShadowTLS v3；未确认归属或无法可靠归属的流量不会按名称猜测或静默丢弃，而是进入受保护的待对账队列。停止/重启面板或内核前会封存并结清原核心尾量，失败可重试，不重复扣量。**ShadowTLS 仅 v3 支持用户身份与计费归属，v1/v2 不支持按客户归属。**
- **客户绑定与路由热更新**：客户独占出口绑定生成受管 `auth_user` 路由，并在运行中的核心上原子切换；客户改名、换绑出口、批量添加/删除的受管路由变更无需重启内核。路由列表页只读展示“自动管理规则”及绑定状态，不允许手工改动生成规则。
- **移除手动停核入口**：设置页不再提供“维护中”手动停核；`maintenance` 接口变为仅恢复用途（只接受显式 `enable=false`，`enable=true` 被拒绝）。面板提供“启动内核”恢复按钮；重启面板/内核仍会断开活动连接并有明确提示。
- **用户管理批量化与分页**：客户页使用服务端筛选/排序/分页、冻结选择快照、原子批量启用/禁用/删除/续期/重置/修改限制；批量换绑出口支持预检与确认；节点导出支持分页读取、逐页校验和分卷下载。
- **按节点批量添加**：每行节点（`地址:端口:用户名:密码`、`socks5/http/https/vless/vmess` 分享链接）创建一个独立客户、一个出站、一条受管路由，并生成订阅组与个人订阅链接。支持预览、幂等键重放、批次记录和失败后“重新应用到内核”。
- **订阅组与个人订阅**：支持组订阅、个人订阅、短码入口、完整组/个人链接复制、查看页、状态筛选、跨组搜索、改名、轮换 Token、独立撤销/恢复、中转方案与地址库；订阅正文支持普通 Base64、Happ、JSON、Clash 等格式，授权与有效期校验先于缓存。
- **节点导出**：支持导出选中或筛选结果中的节点为 HTML、XLSX + 二维码 PNG 的 ZIP；可逐行改中转地址/端口，管理共享中转地址库，设置服务编号，选择或覆盖 SOCKS 入口，显示落地出口地址。ZIP 按真实压缩后大小与行数分卷（默认每卷最多 500 行、64 MiB），生成在浏览器内完成，不新增服务端凭据导出接口。
- **会话、IP 与限速**：按稳定客户 ID 记录会话/在线/IP 数据，支持按节点标签分页会话、客户会话与 IP 明细；支持 PROXY protocol 可信中转识别真实客户端 IP，按 IPv4/IPv6 前缀限制不同 IP 数，按客户限制并发连接、上下行 Mbps、动态下载触发限速。
- **数据库管理、备份与跨库迁移**：设置→备份提供 `.suibak` 下载、受管立即/定时备份、上传恢复（按真实表布局兼容旧版并自动转换 SQLite ↔ PostgreSQL 到当前配置目标库），以及受控独立空目标迁移面板（预检、二次确认、校验结果；不自动切换后端、不自动追平新写入）。
- **异常流量对账**：设置→异常对账列出当前数据库目标下的脱敏待处理记录；需逐条勾选人工核对并确认，只写入审计凭证并移出待处理队列，不补扣流量、不删除原始证据；仍有待处理记录时数据库恢复保护保持阻断。
- **更新地址修正**：面板“检查更新/立即更新”指向本仓库 `beacon8/s-ui-custom` 的 Release 与校验和，不再查询其他仓库的发行包。

> 本版本不承诺 10 万在线/客户的实测容量或性能指标。仓库内 `docs/100k-*.md` 是开发与隔离测试记录，不是容量保证；`internal/sharding` 是未接入生产路径的隔离小样。

## 目录结构

```text
api/                 HTTP 处理、面板与 API Token（/apiv2）接口、备份/恢复/迁移/对账 API
web/                 面板 HTTP 服务、前端资源嵌入（web/html）与页面入口
sub/                 订阅服务、组/个人订阅、格式转换、查看页、缓存与授权校验
service/             业务逻辑：客户/入站/出站/路由/设置/统计结算/数据库管理/更新
core/                sing-box 集成、协议适配、会话追踪、稳定客户身份、受管路由热切换
database/            GORM 模型、SQLite/PostgreSQL 初始化与迁移、.suibak 备份/恢复
app/                 APP 生命周期、核心/面板/订阅/定时任务的启停与故障处理
cronjob/             统计、扣量禁用、定时重置、动态限速、看门狗、WAL、定时备份
cmd/                 命令行子命令（admin/setting/backup/restore/dbmigrate/migrate/healthcheck 等）
config/              名称与版本（config/version）、数据库配置解析
frontend/            Vue 3 + Vite + Ant Design Vue 前端源码与测试
web/html/            前端构建产物（供 Go embed，本地构建后同步，不提交）
docs/                功能、API、备份/双库与 100k 集成开发记录
internal/sharding/   隔离的双节点分片/迁移小样（未接入生产入口）
install.sh            Linux 安装/升级脚本（systemd / OpenRC）
s-ui.sh              s-ui 管理菜单脚本（安装到 /usr/bin/s-ui）
s-ui.service         systemd 单元模板
entrypoint.sh        Docker 镜像入口脚本（首次启动初始化并可选降权运行）
build-tags.sh        构建标签与链接参数统一入口
.github/workflows/   测试与 Release 工作流（release.yml 负责构建与发布）
```

## 环境与架构

### 运行环境

- 官方发行包面向 Debian 等 Linux 系统，提供 `linux/386`（32 位 x86）与 `linux/amd64`（64 位 x86）两个静态 ELF 包；不提供 Windows、macOS、ARM 等官方包。
- 服务器需为 root 安装，支持 systemd 或 OpenRC；安装器需要 Bash、`curl`、`wget`、`tar`、`sha256sum` 等基础工具。
- 默认面板端口 `2095`，默认面板路径 `/app/`，默认订阅端口 `2096`，默认订阅路径 `/sub/`；安装完成时输出实际访问地址。
- 默认数据库为 SQLite，文件位于 `/usr/local/s-ui/db/s-ui.db`；可选 PostgreSQL，通过 `/etc/s-ui/database.env` 或进程环境变量配置。
- 程序安装到 `/usr/local/s-ui`，管理菜单安装为 `/usr/bin/s-ui`；systemd 单元名为 `s-ui`，OpenRC 服务名为 `s-ui`。

### 架构与数据流

```text
浏览器（Vue/Ant Design Vue）
   │  Cookie 会话 /api
   ▼
面板 Web 服务（web + api） ── API Token /apiv2（管理员身份）
   │
   ├── service 业务层 ── database（SQLite 或 PostgreSQL）
   │        │
   │        └── 核心应用队列（版本、幂等、受管路由热切换）
   │
   ├── sing-box 核心（VMess/VLESS/Trojan/Shadowsocks/Hysteria/Hysteria2/TUIC/AnyTLS/Naive 等）
   │        └── 会话、在线、流量计数 → 客户端流量账本 / 统计历史
   │
   ├── 订阅服务 /sub（普通、Happ、JSON、Clash；查看页）
   │
   └── 定时任务（每 10 秒统计、动态限速、每分钟扣量/重置检查、看门狗、WAL、定时备份）
```

- **数据库层**：`database/` 通过 GORM 统一支持 SQLite 与 PostgreSQL；未知 `SUI_DB_TYPE`、缺少 `SUI_DB_DSN` 或连接失败会直接报错，不会静默回退到 SQLite。
- **核心层**：`core/` 维护运行中的 sing-box Box、稳定的客户身份映射、会话索引、按客户统计与受管路由快照；路由切换通过原子快照完成，配置重载/重启仍在独占生命周期锁下执行。
- **配置与备份**：`.suibak` 为流式压缩容器，包含管理员密码哈希、API Token、订阅令牌密文、客户凭据与 TLS 配置，默认不加密；运维侧应限制目录权限并用加密卷或 `gpg --symmetric` 保护。
- **前端**：构建产物输出到 `frontend/dist`，再复制到 `web/html` 供 `embed` 打包；不提交 `frontend/dist` 与 `web/html`。

## 同标签安装与校验

固定标签安装命令（脚本与安装包均固定到同一标签）：

```bash
SUI_LANG=zhcn bash <(curl -fsSL "https://raw.githubusercontent.com/beacon8/s-ui-custom/v1.11.0/install.sh") "v1.11.0"
```

安装器根据 CPU 架构下载 `s-ui-linux-386.tar.gz` 或 `s-ui-linux-amd64.tar.gz`，下载同标签的 `SHA256SUMS` 并逐文件校验后解包，安装到 `/usr/local/s-ui`，写入 `/usr/bin/s-ui` 并启用服务。校验失败、缺少校验项或归档异常都会中止，不会继续安装。

手动校验下载文件：

```bash
base="https://github.com/beacon8/s-ui-custom/releases/download/v1.11.0"
mkdir -p s-ui-v1.11.0 && cd s-ui-v1.11.0
curl -fsSLO "$base/SHA256SUMS"
curl -fsSLO "$base/s-ui-linux-amd64.tar.gz"
# 如需 32 位包，同时下载 s-ui-linux-386.tar.gz
sha256sum -c SHA256SUMS --ignore-missing
tar tzf s-ui-linux-amd64.tar.gz   # 应包含 s-ui/sui、s-ui/s-ui.service、s-ui/s-ui.sh
```

正式 Release 的自定义附件恰好为四项：`s-ui-linux-386.tar.gz`、`s-ui-linux-amd64.tar.gz`、`install.sh`、`SHA256SUMS`。`SHA256SUMS` 包含三者的 SHA-256。

### 全新安装的数据库选择

全新交互安装会询问数据库后端：

1. `自动安装本机 PostgreSQL`（推荐）：通过系统软件源安装并启动 PostgreSQL，要求监听在回环地址，创建非超级用户角色 `sui` 和同名数据库，生成随机密码并写入 `/etc/s-ui/database.env`。
2. `SQLite`：保持单文件数据库行为。
3. `连接已有 PostgreSQL`：输入主机、端口、库名、用户名、密码与 `sslmode`；远程主机强制要求 `require`、`verify-ca` 或 `verify-full`。

非交互全新安装默认使用 SQLite；自动化可用 `SUI_INSTALL_DB_CHOICE=auto-pg|sqlite|external-pg` 选择同一流程。已有 SQLite 文件或 `/etc/s-ui/database.env` 的目录升级/复装会直接沿用原配置，不重新询问或覆盖已有数据库和管理员。

## 从 v1.9.0 备份升级与回退

### 升级前备份

升级前先做一份可恢复的备份，并确认文件可读、包含管理员与客户数据：

- 面板：登录后打开「主页 → 备份与恢复」或「设置 → 备份」，点击「下载备份」下载 `.suibak`；可勾选排除图表数据/变更数据。
- 命令行（推荐在服务运行时执行一致性快照）：

```bash
# 自动读取当前后端（SQLite 默认；PostgreSQL 读取 /etc/s-ui/database.env）
sui backup -output /root/s-ui-before-v1.11.0.suibak
# 如需同时保留数据库配置与 SQLite 物理文件
cp -a /etc/s-ui /root/etc-s-ui-before-v1.11.0 2>/dev/null || true
cp -a /usr/local/s-ui/db /root/s-ui-db-before-v1.11.0
```

> 备份包含敏感凭据且默认不加密，请存放在仅 root 可读的位置。PostgreSQL 安装还需备份 `/etc/s-ui/database.env` 或在数据库侧保留快照/逻辑备份。

### 升级到 v1.11.0

```bash
SUI_LANG=zhcn bash <(curl -fsSL "https://raw.githubusercontent.com/beacon8/s-ui-custom/v1.11.0/install.sh") "v1.11.0"
# 升级后核对版本、数据库类型与服务状态
sui -v
sui dbtype
systemctl status s-ui --no-pager   # OpenRC: rc-service s-ui status
```

安装器会停止旧服务、替换二进制与脚本/服务单元、执行 `sui migrate`，然后启动服务。SQLite 旧库会在 `migrate` 中补齐当前 21 表布局与迁移标记；PostgreSQL 会按当前模型补齐表（包括 `traffic_checkpoints`）并更新版本记录。升级前已存在的数据库、客户、管理员与设置保留，不会生成新的随机管理员。建议升级后检查面板登录、客户列表、订阅和一条节点导出，并用「设置 → 数据库管理」确认版本与最近备份状态。

### 回退到 v1.9.0

本版本**没有自动降级，也没有“重启即降级”入口**；面板“立即更新”只升级到本仓库较新版本，不会回退。需要回退时按以下步骤手动处理，并优先在非生产环境演练：

1. 停止服务：`s-ui stop`（或 `systemctl stop s-ui` / `rc-service s-ui stop`）。
2. 再备份一份当前 v1.11.0 数据，避免回退期间丢失升级后的变更。
3. 本版本的上传恢复已支持直接读取 v1.9.0 等旧版 `.suibak`，并按真实表布局升级到当前 25 表结构（含排除表清空与跨引擎转换），因此 v1.11.0 可直接恢复旧备份；但恢复结果会被升级为当前结构，**不等于回退到 v1.9.0**。如确实需要降级到 v1.9.0，请使用与备份匹配的 **v1.9.0 程序**恢复升级前的 v1.9.0 `.suibak`；SQLite 也可在停服后直接用升级前复制的 `/usr/local/s-ui/db` 文件替换（连同 `-wal`/`-shm`，权限保持）；PostgreSQL 使用同库一致的数据库快照或由 v1.9.0 执行同后端恢复。
4. 将可执行文件换回 v1.9.0（可使用 v1.9.0 发行包中的 `s-ui/sui`，同时恢复对应 `s-ui.sh` 与 `s-ui.service`），在服务停止状态下执行 v1.9.0 的 `sui restore -input /root/s-ui-before-v1.11.0.suibak` 并确认；随后启动 v1.9.0 服务并验证登录、客户与订阅。
5. 回退会使 v1.11.0 新增表/字段对应的功能不可用；若之后再次升级，请重新备份并按升级流程执行。

## 面板登录与服务管理

### 登录与菜单

- 访问 `http://<服务器地址>:2095/app/`（或安装器输出的 `sui uri` 地址）。首次安装的随机管理员用户名和密码只会在安装输出中显示一次；请在首次登录后到「管理员」页修改凭据。
- 左侧菜单依次为：主页、入站管理、用户管理、出站管理、路由列表、节点管理、服务管理、TLS 设置、基础信息、DNS、管理员、设置。界面语言随 `SUI_LANG` 安装选择和面板设置切换。
- 「设置」页顶部标签为：界面、订阅、JSON 订阅、Clash 订阅、备份、异常对账；工具栏提供「API 令牌」「保存」「重启面板」，以及仅在维护状态下出现的「启动内核」恢复按钮。

### API 令牌

管理员可在「设置」或「管理员」中管理 API 令牌：添加、填写说明和有效期（天，`0` 为长期）、复制一次性显示的 Token、撤销或轮换。外部程序使用 `Token` 请求头调用：

```bash
export SUI_API='http://127.0.0.1:2095/app/apiv2'
curl -sS "$SUI_API/status" -H "Token: <token>"
```

令牌身份等同签发它的管理员，跨管理员的令牌管理/批次查看会被拒绝；撤销后下一次请求立即失效。浏览器 Cookie 路由 `/api` 与 API Token 路由 `/apiv2` 共用业务能力，但登录/退出仅限浏览器会话。详见 [docs/api-token.md](docs/api-token.md) 与 [docs/api-coverage.md](docs/api-coverage.md)。

### 服务与常用命令

服务由 systemd 或 OpenRC 管理，也可运行 `/usr/bin/s-ui` 打开管理菜单（查看状态、启停、重启、日志、更新、卸载、设置管理员与面板设置、证书管理等）。常用子命令：

```bash
s-ui start | stop | restart | status | log | enable | disable | update | uninstall
systemctl status s-ui --no-pager        # OpenRC: rc-service s-ui status
sui uri                                 # 显示当前面板访问地址
sui healthcheck                         # 面板正常监听时返回 0
sui admin -show | -fresh | -username <user> -password <pass>
sui setting -port 2095 -path /app/ -subPort 2096 -subPath /sub/
```

- 忘记管理员密码：运行 `s-ui` 菜单的“设置管理员凭据”选项；或使用 `sui admin -username <user> -password <pass>`；重置为默认 `admin/admin` 会带来安全风险，生产环境不要使用默认凭据。
- 面板内「重启面板」会重启 Web/订阅/核心并短暂断开客户端；「重启 Singbox」会直接重启内核并断开活动连接。
- 手动停核入口已移除：设置页的维护状态仅用于故障恢复，`maintenance` 接口拒绝 `enable=true`；点击「启动内核」会走正常核心启动流程并清除维护标记。
- 卸载默认保留 `/usr/local/s-ui/db`、`/etc/s-ui` 和 PostgreSQL 数据库；脚本会再次确认是否删除本地 SQLite 文件与 `/etc/s-ui` 数据库配置，且永远不会删除 PostgreSQL 服务器上的数据。
- 面板内「检查更新/立即更新」只适用于 systemd 安装：检查本仓库最新 Release，下载匹配架构的包、校验 `SHA256SUMS`、运行新二进制 `-v` 校验后再替换并通过临时 systemd 单元执行停服务→迁移→启动。Docker/手动安装只显示升级提示。部署在容器中更新时不会替换自身镜像，请在宿主机拉取镜像并重启容器。

## 双库、备份、恢复与迁移

### SQLite 与 PostgreSQL

默认 SQLite，未配置时不会主动切换。使用 PostgreSQL 时在 `/etc/s-ui/database.env` 写入：

```bash
SUI_DB_TYPE=postgres
SUI_DB_DSN=postgres://<user>:<password>@<host>:5432/<db>?sslmode=require
```

显式环境变量优先于文件。目录与文件权限由安装器设为 `0700`/`0600`；systemd 服务通过 `EnvironmentFile=-/etc/s-ui/database.env` 读取，OpenRC 与所有 `sui` 子命令读取同一文件。PostgreSQL 首次启动可自动初始化，`sui migrate` 幂等补齐当前结构，不执行旧 SQLite 的 1.x 历史迁移；连接失败或配置缺失会直接停止，不会创建 SQLite 文件兜底。详见 [docs/postgresql.md](docs/postgresql.md)。

### 备份与上传恢复

- 面板「设置 → 备份」或「主页 → 备份与恢复」可下载 `.suibak`、上传恢复（先预览再确认）、下载 sing-box 配置；设置→备份还包含数据库管理面板：立即备份、受管备份列表/下载、定时备份（开关、时刻、IANA 时区、保留 1–100 份、是否含历史统计，默认关闭、03:00、保留 7 份，只轮换自己生成的 `scheduled-*.suibak`）。
- 命令行：

```bash
sui backup -output /root/s-ui.suibak
sui backup -output /root/s-ui.suibak -exclude stats,changes
sui restore -input /root/s-ui.suibak          # 先预览来源/版本/行数再确认
sui restore -input /root/s-ui.suibak -yes
```

- `.suibak` 支持 SQLite（WAL 只读快照事务）与 PostgreSQL（`REPEATABLE READ READ ONLY` 一致快照）；上传恢复按真实表布局判定兼容性，支持 v1.10.5、v1.10.6 及结构可迁移的更早版本（16–20 表历史布局在隔离环境中自动归一化为当前 21 表结构），并支持换服务器、同引擎换库以及 SQLite ↔ PostgreSQL 双向自动转换到当前配置的目标库，不修改数据库连接配置。恢复在同一事务中替换备份包含的表、清空被排除的表、核对行数、重置序列并维护当前结构标记与库内版本，写入前生成 `pre-restore-*.suibak` 安全备份（位于数据库目录，权限 `0600`）；任一步失败整体回滚并保留原库与安全备份。
- 排除表（例如旧默认排除的 `stats`、`changes`）不包含在备份中，恢复后当前库对应表数据会被清空，**不会保留或混入目标原有数据**；只清空这些表，不删除无关表。预览会明确列出排除项与清空后果，恢复前安全备份仍完整保留旧数据。
- 不兼容布局、未知结构/表列或高于当前版本的备份会在停止核心前明确拒绝；高版本不会自动降级。恢复成功会按正常流程重启面板并刷新管理员认证，旧 Cookie/Token 需要重新登录/重新加载；CLI 恢复完成后需要运维重启或重载服务以读取新库。
- 面板恢复成功后发送 SIGHUP 延迟重载应用，管理员 Cookie 代际前进，旧 Cookie/Token 需要重新登录/重新加载；CLI 恢复完成后需要运维重启或重载服务以读取新库。`importdb` 旧 SQLite `.db` 导入仍保留，但 PostgreSQL 模式拒绝，且旧导入会进入同一套切换隔离与认证刷新逻辑。
- 恢复保护边界：恢复/导入切换期间 HTTP API、订阅与定时任务共用同一进程内 `DatabaseSwitchFence`，不确定提交或提交后失败会进入人工核实隔离（进程内状态，重启后需要按提示人工核对）；后台任务与旧连接不会自动迁移到新库，切换后应重新登录并检查核心/订阅。未确认覆盖与断网、核心无法有序停止/结清流量或存在未结流量/未决记录时仍会阻断恢复。详见 [docs/backup.md](docs/backup.md)。

### 受控跨数据库迁移

「设置 → 备份 → 数据库管理 → 跨数据库迁移（快照）」提供受控迁移面板：

- 来源可选：当前数据库快照、受管备份、上传 `.suibak`；目标可选 SQLite（服务端在数据目录生成独立空目标文件）或 PostgreSQL（运维需预先在面板进程环境中设置 `SUI_MIGRATE_TARGET_DSN` 并重启面板，目标必须是独立空库）。迁移不会接收浏览器提交的服务器路径或 DSN。
- 先预检：显示源/目标引擎与版本、表行数、排除项、冲突、源大小、预计临时磁盘、停写与手工切换/回退说明；确认只对本次预检创建的一次性会话有效，成功后结果为校验报告，**不会自动切换面板后端、不会自动追平之后的新写入**，也不会覆盖源库。
- 完成迁移后由运维手动修改数据库配置（或环境变量）、重启面板并验证登录、客户、流量与订阅，再开放流量；回退保留源库与安全备份。`sui dbmigrate` 提供同一受控迁移能力的 CLI 预检/执行入口。直接上传恢复已支持把旧备份自动转换到当前配置的目标库（不修改连接配置）；跨库迁移面板仍用于生成独立空目标并手工切换，该功能不替代直接上传恢复，也不能用于自动降级。详见 [docs/100k-dbadmin.md](docs/100k-dbadmin.md) 与 [docs/100k-data.md](docs/100k-data.md)。

## 按节点添加 SOCKS、客户绑定与路由热更新

### 按节点批量添加

入口：**用户管理 → 工具栏“工具”菜单 → “按节点添加”**。

- 支持逐行输入 `地址:端口:用户名:密码`（按默认协议生成 SOCKS5/HTTP 出站），或 `socks5://`、`http://`、`https://`、`vless://`、`vmess://` 分享链接；空行忽略，错误保留原始行号。
- 可设置批次前缀、起始编号、编号最小宽度、默认协议、可用入站（仅列出支持按客户身份匹配的入站）、启用状态、流量 GiB、到期时间、并发数、IP 限制、上下行 Mbps、自动重置/延迟启动/周期、描述与备注。
- 先「预览」不写入；确认后在**单个事务**内创建 `N` 个客户、`N` 个 `out-<客户名>` 出站、`N` 条独占出口绑定/受管路由、批次与审计记录，并创建订阅组及个人订阅成员；写入包含幂等键，同键同内容重放返回原批次，不重复创建或重复扣量。
- 批次结果显示批次 ID、组订阅 ID、各客户个人订阅链接及内核状态（已应用/已跳过/未应用/失败）；失败后可点「重新应用到内核」，只重放核心应用，不重建客户/出站/路由。节点密码与原始分享链接不会进入批次审计或列表响应。
- 每个客户创建后生成独立凭据与本地链接；在「用户管理」中可编辑、禁用、重置用量、更换凭据（轮换凭据）或删除，相关入站用户表、独占绑定和订阅状态会同步更新。

### 客户绑定自动路由与热更新

- 绑定了独占出口的客户（包括按节点添加生成的客户）拥有由 `client_egress_bindings` 派生的受管路由规则；它们展示在 **路由列表 → 自动管理规则**（只读投影），只表示配置绑定关系，**不表示内核实际运行状态**。不能在手工规则里新增、删除、重排或复制这些自动规则；手工规则引用受管出站、客户或 `route.final` 使用受管出站会被校验拒绝。
- 受管路由运行在核心的原子路由快照上：新增、换绑、删除客户绑定或改名时，面板只在事务提交后热切换运行中核心的路由快照，不重建 Box、不重启内核；新连接看到完整的新快照，不会短暂落到手工/默认路由。
- **已有连接的边界**：已建立的连接在路由时已确定目标出站，热切换不会把它中途改到新出口；它继续使用原目标直至连接关闭，新连接才使用新路由。客户被禁用、删除、凭据轮换、入站用户被移除等撤销动作会断开受影响客户的连接，无关客户的长连接保留。批量换绑出口（批量编辑中的“批量换绑出口”，先预检再确认）在界面明确提示“受影响客户的现有连接可能中断”；实际中断取决于生效的绑定/入站/核心应用，建议在低峰操作。
- 设置页的「重启面板」、主页/入站页的「重启 Singbox」、需要整核重载的配置修改、停止核心进行恢复或维护等操作会断开所有活动连接；面板会在对应确认框中提示。手动停核已移除，只有显式恢复才能启动处于维护状态的核。
- 在线修改受管出站的 tag/类型/拨号选项、手工规则冲突修改等场景会被路由守卫拒绝并要求先处理绑定或使用受控路径；未绑定出站的普通编辑仍可在线窄路径生效（不影响在用长流）。

## 订阅与节点导出

### 订阅组与个人订阅

入口：**用户管理 → 工具栏“工具”菜单 → “订阅组”**（按节点导入结果中也直接显示组订阅与个人订阅链接）。

- 每次按节点导入创建一个订阅组，每个客户对应一个个人订阅成员。支持：
  - 组订阅链接 `/sub/g/<短码>` 与个人订阅链接 `/sub/c/<短码>`；兼容 `/sub/<subid>?token=<token>` 旧链接形式；
  - 普通 Base64、Happ、JSON（`format=json`）、Clash（`format=clash`）等格式，`GET`/`HEAD` 均带 `Cache-Control: no-store`；
  - 客户查看页 `/sub/view/g/<短码>` 与 `/sub/view/c/<短码>`，按组内成员显示线路数、到期、上次在线与二维码，不泄露 token；
  - 组与个人独立撤销/恢复（撤销组不会让个人链接失效，反之亦然）、轮换 Token（旧短码立即失效，新链接复制给客户）、改显示名与客户可见名称、按成员状态/用户名跨组搜索、绑定订阅组中转方案；
  - 订阅请求先校验启用状态、组/成员吊销、有效期与凭据，再做缓存查找；有界渲染缓存按投影快照与显式渲染字段计算键（单条 4 MiB、总计 16 MiB、TTL 15 秒、LRU、同键 singleflight），仅更新用量不会错误命中过期/旧权限内容；
  - 外部 `sub`/`external` 链接按客户顺序追加，本地链接按启用入站关联顺序现场生成；停用入站不出现在订阅中。

### 节点导出

入口：**用户管理 → “导出节点”**。弹窗只展示导出行表格与操作，不提供二维码预览卡片。

- 导出范围可选“已选客户端”或“筛选结果”；可按协议筛选；每行对应一条本地节点线路（按客户 × 启用入站 × 地址顺序），保留中转地址/端口覆盖与当前账号凭据。
- 可填写面板级“服务编号”（用于二维码页脚与表格）、本次导出的“SOCKS 地址”（默认取面板主机名，可覆盖为 IP/域名，支持 IPv6 与带协议/端口/路径的规范化输入）；同一客户有多个 SOCKS/mixed 入口时可按客户选择入口；SOCKS 链接端口与行节点端口互不影响。
- 中转地址自动记录到共享“中转地址库”，支持新增、备注、删除与最近使用时间；最多保留 100 条。列包含名称、协议、入站、中转地址、中转端口、落地 IP/出站地址状态（直连/多出口/按规则分流/未绑定等）、凭据、SOCKS 链接与最终节点链接。
- 输出格式：
  - **下载 HTML**：浏览器直接下载分卷 HTML 文件，包含当前行表格与逐行生成的内嵌二维码 PNG；
  - **下载 ZIP**：每卷包含一个 XLSX 与 `二维码/` 目录，每个导出行一张 PNG，二维码内容与 XLSX 的节点链接逐字一致；默认每卷最多 500 行、64 MiB、经典 ZIP 条目上限；超出时分卷下载并提示实际已发起的卷数/行数/图片数。
- 导出在浏览器内生成，不新增服务端凭据导出接口；导出读取接口按页返回并逐页校验客户集合，缺失/重复/乱序/被排除客户会中止并报错，不会伪造“导出成功”；取消时会如实提示已发起的卷数。详见 [docs/client-export-xlsx-qr-api.md](docs/client-export-xlsx-qr-api.md)。

## 配额、流量计量与限速

### 客户配额与自动重置

每个客户在「用户管理 → 新建/编辑客户」中可配置：

- **流量配额**：`volume` 以 GiB 显示（数据库按字节保存），`0` 表示不限；当前周期用量取自权威表 `client_usage` 的 `Total - Base`（累计 64 位计数器，历史上限与当期基线分离）。
- **到期时间**：`expiry` 为 Unix 秒，`0` 表示永久/延迟起算；到期按 `expiry > 0 && expiry < now` 判断。
- **自动重置 / 延迟启动**：开启自动重置后按 `resetDays` 周期滚动下一重置时间，重置时推进 `client_usage` 基线/周期并重新启用被禁用的存活客户；延迟启动可把周期起算推迟到首次产生流量；设置页可配置全局流量重置 Cron。
- **自动扣量禁用**：每分钟定时任务检查，`volume > 0` 且当前用量超过配额，或已过期，会自动禁用客户并把核心用户更新纳入同一应用版本；未到期且未超额的客户不受影响。注意判断条件是“超过配额”（`>`），恰好等于配额暂不触发。
- 客户列表顶部提供“已过期”“7 天内到期”“流量超 90%”快捷筛选；行内与统计图显示当前周期、历史与总用量。

### 流量计量与结算

- 面板默认每 10 秒运行统计任务。默认路径 `SaveStats` 从运行核心的追踪器一次性取出待结算窗口，只把**已证实属于面板稳定客户 ID** 的流量写入 `client_usage` 与历史统计；可信来源包括 VLESS、VMess、Trojan、Shadowsocks、Hysteria、Hysteria2、TUIC、Snell 的行/认证表绑定，以及 Naive、AnyTLS、ShadowTLS v3（Naive/ShadowTLS 使用唯一已验证用户名与行槽，AnyTLS 在本地认证表嵌入稳定 Principal）。静态/未知/重复凭据与无法证明归属的旧份额只进入历史统计或不确认，绝不按名字猜测扣到某个客户。
- **停核/重启结清**：停止面板或重启核心前，会先封存旧核心的流量排空并等待在途 TCP 与直接 UDP 完成，做一次最终切分后入账；`ConfigService.RestartCore` 及相关重启路径共用同一套失败重试与阻断逻辑，重复空重启不重复扣量。迁移失败时服务保持停止而不是在新库上启动未迁移程序。
- **待对账保留**：未确认 ID 的份额、无 Principal 的可疑份额、无法表示的超界统计或计量写入失败会写入数据库目录下的私有 `.legacy-stats-rejected` 队列（`0700`/`0600`），不重放到 SQL、不自动补扣；存在未处理记录时数据库切换/恢复保护保持阻断，需在设置→异常对账中逐条人工确认。
- **独立持久账本**：`service/traffic_accounting*.go` 中的持久 spool/批次/checkpoint 与可注入周期入口（`TrafficAccounting` / `RunTrafficCycle`）保留在代码与隔离/双库测试中；**默认生产调度仍由 `SaveStats` 与 `DefaultTrafficStop` 承担，不会自动启用注入式持久周期**。不要在未经验证的部署上把这些隔离入口当作已启用的默认能力。
- **协议与已知边界**：ShadowTLS v1/v2 不携带用户身份，不能关联客户、不会按客户计费归属；只支持 v3 的客户级归属。`internal/sharding` 与相关 10 万分片小样未接入生产入口；不宣称 10 万容量或跨主机高可用。直接 UDP 完成排空依赖当前固定的路由连接管理契约，升级上游依赖时需重新验证。

### 限速与连接/IP 限制

- **上下行 Mbps**：`upMbps`/`downMbps` 按客户聚合，覆盖该客户所有入站、所有 TCP/UDP 会话与连接重连（不因重连刷新额度），`1 Mbps = 125,000 B/s`，`0` 为不限；在线改速对长连接生效。
- **并发连接数** `maxConns`：`0` 为不限；超过时拒绝新连接/会话，不盲目切断已有无关客户。
- **IP 限制** `ipLimit`：按真实客户端 IP 的前缀计数（设置页可配置 IPv4 前缀默认 `/32`、IPv6 前缀默认 `/64`），超过后只拒绝新 IP，已在线 IP 不受影响；可开启“IP 限制演练”只记录不拒绝。
- **真实客户端 IP**：当客户端经可信中转并发送 PROXY protocol 时，入站按配置的可信 CIDR 解析真实来源 IP；`metadata.Source` 仍用于路由/访问控制，不依赖可伪造的 `X-Forwarded-For`。详见 [docs/real-ip-worklog.md](docs/real-ip-worklog.md)。
- **动态下载限速**：可为客户配置下载触发阈值 Mbps、连续触发时长、触发后限速 Mbps 与持续时长；定时任务每 10 秒采样一次，触发后列表显示“下载限速中”及剩余时间，到期恢复。
- **入站/出站/路由**：入站列表支持按类型/标签搜索与分页、PROXY protocol 状态显示；出站列表支持分页、批量新增、按记录批量替换 IP（保留 id/tag/类型及其它选项）；路由列表含手工规则编辑与只读自动管理规则。菜单与页面行为以当前前端为准。

## 异常对账

入口：**设置 → 异常对账**（`GET /api/rejectedTraffic`、`POST /api/reconcileRejectedTraffic`，及 `/apiv2` 同路径，需已存在管理员会话或有效 Token）。

- 页面只列出**当前数据库目标**的待对账保留记录；每条显示脱敏后的记录 ID、捕获时间、原因、目标摘要、用量上行/下行、归属条目（客户 ID、脱敏名称/入站、来源与用量），归属过多时只显示前若干条并标明总数。原始证据文件始终保留，不显示完整凭据/令牌/原始路径。
- 处理方式：选择一条 `pending` 记录，勾选“我已人工核对该条记录及其归属、用量”，点击“确认已人工核对”。确认会写入独立的审计凭证并移出待处理队列，**不会补扣/重放任何流量、不会修改原始证据，不会按名称猜测归属**；重复确认按幂等处理。
- 记录状态为待处理、已确认、未落盘、未决；只有已落盘的待处理记录可以确认。错误数据库目标、未落盘、损坏/未决记录会被拒绝，不能批量跳过。
- 只要仍有待处理记录，数据库恢复保护会保持阻断（页面显示“仍有待处理记录，数据库恢复保护保持生效”）；逐条处理完成后页面提示恢复不再被阻断。若怀疑记录有误，请先备份数据目录中的原证据文件再由运维人工核对，不要直接删除证据。

## 常见问题

**Q：安装完成后打不开面板怎么办？**
确认服务状态（`s-ui status` 或 `systemctl status s-ui`）、防火墙是否放行默认 `2095` 面板端口与 `2096` 订阅端口，以及 `sui uri` 输出的实际路径（默认 `/app/`）。修改端口/路径可执行 `sui setting` 或在面板「设置 → 界面」保存后重启面板。OpenRC 日志在 `/var/log/s-ui.log`，systemd 用 `journalctl -u s-ui -e` 或 `s-ui log`。

**Q：忘记管理员密码或管理员被锁？**
运行 `s-ui` 菜单选择设置管理员凭据，`sui admin -username <user> -password <pass>` 修改首个管理员；仅在确认重置时使用 `sui admin -reset -yes`（会恢复为默认 `admin/admin`，生产环境重置后应立即改密）。不要直接编辑数据库哈希。

**Q：面板提示“没有新版本”或立即更新失败？**
面板只检查本仓库 `beacon8/s-ui-custom` 的 Release；仅 systemd 安装（运行于 `s-ui.service` 且存在 `systemd-run`）支持面板内更新。容器或手动安装请使用 `s-ui update` 或固定标签的 `install.sh`。若停服务/迁移失败，临时更新单元会保持服务停止并提示检查，不会启动未迁移数据库；修复数据库/配置后手动启动。面板没有自动降级按钮。

**Q：为什么设置页没有“停止内核”？**
v1.10.3 已移除手动停核入口，受管路由在线热切换，不需要停核修改。只有核心已处于维护/恢复状态时，设置页才显示“启动内核”恢复按钮；`maintenance` 接口只接受显式 `enable=false`。需要重启核心时使用“重启 Singbox”或“重启面板”，都会断开活动连接并提示确认。

**Q：修改客户绑定或换绑出口，现有连接会断吗？**
新增/改绑/删除受管路由的切换本身不重启核心：已建立的连接保持路由时选定的原出站，新连接立即使用新路由；但禁用/删除/轮换凭据等撤权会断开受影响客户，批量换绑也提示现有连接可能中断；重启面板/内核或整核重载会断开全部活动连接。建议在低峰操作并观察“自动管理规则”页面确认绑定关系（该页只展示配置绑定，不代表内核实时状态）。

**Q：为什么恢复备份被拒绝？**
上传恢复按真实表布局判定兼容性：支持 v1.10.5、v1.10.6 及结构可迁移的更早版本（含 v1.9.0 等 16–20 表历史布局），并支持 SQLite ↔ PostgreSQL 双向自动转换到当前配置的目标库。下列情况会在停止核心前明确拒绝：备份版本高于当前版本（不支持自动降级）、未知或不匹配的 `schemaLayout`/表集合/表列、文件损坏或校验失败、目标库缺少当前结构表/列；旧 `.db` 导入仍只支持 SQLite，PostgreSQL 模式会拒绝。若备份排除了 `stats`/`changes`，恢复是允许的，但目标库对应表会被清空（不会混入目标原有数据）。受控跨库迁移入口仍要求独立空目标和手工切换，不要直接改配置后强行恢复。

**Q：跨库迁移为什么完成后面板还是旧数据库？**
设计如此：迁移面板只执行受控快照迁移与校验，不自动切换后端、不自动追平迁移后的新写入。完成迁移后请停写并确认目标数据，再手动修改数据库配置/环境变量、重启面板并重新登录验证，最后再开放流量；回退请保留源库与安全备份。

**Q：订阅 404、内容为空或旧链接失效？**
可能是组/个人订阅被撤销、客户被禁用或已过期、轮换 Token 后仍使用旧短码、短码/Token 写错；组撤销与个人撤销相互独立。客户有效期在请求时校验，过期后即使定时任务尚未运行也不会返回凭据。外链订阅内容由 TTL（默认 15 秒）和外部服务决定。订阅缓存不返回用量/配额字段，Header 仅按规则返回；请联系管理员在「订阅组」中查看状态、恢复或重新复制链接。

**Q：为什么节点导出没有二维码预览？**
按当前界面设计，弹窗只保留导出行表格与下载按钮，不展示二维码预览卡片；下载 ZIP/HTML 时仍在浏览器内逐行生成二维码 PNG，ZIP 包含 XLSX 与 `二维码/` 目录。大范围导出会自动分卷（每卷最多 500 行、64 MiB），请允许浏览器多文件下载并核对提示的卷数。

**Q：异常对账确认后会自动补扣吗？**
不会。确认只写审计凭证并移出待处理队列，不重放流量、不补扣、不删除原始证据。仍有其他待处理记录时数据库恢复保护继续阻断，需逐条核完。

**Q：支持 ShadowTLS v1/v2、ARM、Windows、macOS 或 10 万容量吗？**
官方安装包只提供 Linux 386/amd64 静态包；ShadowTLS 仅 v3 支持按客户身份归属与计量，v1/v2 不支持用户级归属；不提供 ARM/Windows/macOS 官方包。本版本不宣称 10 万实盘容量或跨主机分片高可用，相关 100k 文档是实现与测试记录。

## 构建与发布

### 本地开发构建

要求：Go 1.27.3、Node.js 26（与发布工作流一致）、npm。先构建前端并同步嵌入资源：

```bash
cd frontend
npm ci
npm test
npm run build
cd ..
rm -fr web/html/* && mkdir -p web/html && cp -R frontend/dist/* web/html/

go test ./...
go vet ./...
bash -n install.sh
bash -n s-ui.sh
bash -n entrypoint.sh
```

`go test ./...` 使用临时 SQLite（PostgreSQL 相关双库测试仅在设置 `SUI_TEST_PG_DSN` 等隔离测试变量时执行，不会接触生产数据库）。本地开发构建脚本 `./build.sh` 会执行 `npm i && npm run build`、同步 `web/html` 并使用 `build-tags.sh` 的 `dev` 标签编译当前平台二进制；`build-tags.sh` 是构建标签与链接参数唯一来源，不要在工作流或 Dockerfile 中硬编码 `with_quic` 等标签。

### Linux 发行构建

标签 `v[0-9]*` 触发 `.github/workflows/release.yml`：

1. 构建并测试前端（`npm ci`、`npm test`、`npm run build`），上传 `frontend-dist`；
2. 在 `ubuntu-26.04` 上分别构建 `linux/amd64`、`linux/386` 静态 ELF（使用 cronet/Chromium 工具链、musl 与 `release` 标签），校验 ELF 架构且无 ELF 解释器，打包为包含 `s-ui/sui`、`s-ui/s-ui.service`、`s-ui/s-ui.sh` 的 `s-ui-linux-<arch>.tar.gz`；
3. 校验归档内容、生成 `SHA256SUMS`，创建/更新草稿 Release，核对远端附件与本地 SHA-256 完全一致后转为正式 Release，并匿名校验哈希清单与两个归档下载地址。

本地无完整 cronet/musl 工具链时不要冒充发行包；正式包由上述工作流构建并产出恰好四个自定义附件：`s-ui-linux-386.tar.gz`、`s-ui-linux-amd64.tar.gz`、`install.sh`、`SHA256SUMS`。

## 文档链接

- 数据库与备份：[docs/postgresql.md](docs/postgresql.md)、[docs/backup.md](docs/backup.md)
- API 与令牌：[docs/api-token.md](docs/api-token.md)、[docs/api-coverage.md](docs/api-coverage.md)
- 按节点添加与路由：[docs/import-nodes-worklog.md](docs/import-nodes-worklog.md)、[docs/outbound-address-api.md](docs/outbound-address-api.md)、[docs/outbound-replace-ip-api.md](docs/outbound-replace-ip-api.md)
- 节点导出：[docs/client-export-xlsx-qr-api.md](docs/client-export-xlsx-qr-api.md)
- 真实 IP、限速与历史记录：[docs/real-ip-worklog.md](docs/real-ip-worklog.md)、[docs/rate-limit-worklog.md](docs/rate-limit-worklog.md)
- 订阅与客户页：[docs/subscriptions-worklog.md](docs/subscriptions-worklog.md)、[docs/100k-subs.md](docs/100k-subs.md)、[docs/100k-ui.md](docs/100k-ui.md)、[docs/100k-rebind.md](docs/100k-rebind-ui.md)
- 计费、对账、数据库管理与双库改造：[docs/100k-accounting.md](docs/100k-accounting.md)、[docs/100k-cycle.md](docs/100k-cycle.md)、[docs/100k-fence.md](docs/100k-fence.md)、[docs/100k-dbadmin.md](docs/100k-dbadmin.md)、[docs/100k-data.md](docs/100k-data.md)、[docs/100k-api.md](docs/100k-api.md)、[docs/100k-apply.md](docs/100k-apply.md)、[docs/100k-sessions.md](docs/100k-sessions.md)
- 集成进度与已知边界：[docs/100k-progress.md](docs/100k-progress.md)、[docs/100k-integration.md](docs/100k-integration.md)、[docs/100k-shard.md](docs/100k-shard.md)、[docs/100k-chart.md](docs/100k-chart.md)、[docs/100k-history.md](docs/100k-history.md)
- 上游与安全说明：[SECURITY.md](SECURITY.md)、[CONTRIBUTING.md](CONTRIBUTING.md)
