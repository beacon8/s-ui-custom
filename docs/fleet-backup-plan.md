# S-UI Custom 主/副服务器角色与集中备份恢复中心开发文档

- **目标仓库**：`s-ui-custom`（分支 `feat/multi-node-fleet`）
- **前置基线**：`f270a23`（已完成多节点监控总览、Agent 反向长连、透明代理与视觉对齐）
- **核心目标**：
  1. 明确区分 **主服务器（Primary）** 与 **副服务器（Secondary）** 的身份、视觉标识与可管理范围。
  2. 支持在服务器总览页与备份中心 **多选服务器**（含主服务器与具备面板/数据库能力的副服务器），执行 **立即集中备份** 与 **定时集中备份计划**。
  3. 所有备份的 `.suibak` 文件统一拉取、校验并持久化存放在 **主服务器** 的受控备份目录中；主服务器持久化记录所有备份与恢复任务日志。
  4. 新增 **备份中心（`/backups`）**，提供 **备份档案管理与恢复（支持原机恢复与跨机恢复）**、**定时备份计划管理**、**备份与恢复日志查看** 三大功能模块。

---

## 一、主服务器与副服务器角色定义

| 角色 | 标识 (`role`) | 说明 | 视觉标识 | 是否支持备份/恢复 |
|---|---|---|---|---|
| **主服务器** | `primary` | 当前运行的控制中心本机（唯一主节点），集中存放所有节点的 `.suibak` 备份档案与日志 | 醒目蓝色 `主服务器` 徽标 + 表格首行置顶淡色高亮 | 支持（`targetKey = "local"`） |
| **副服务器（面板/直连）** | `secondary` | 通过 Agent 面板联动（`panel`）、独立代理（`relay`）或 Pull 直连（`pull`）接入的节点 | `副服务器` 徽标 + 能力子标签（`面板` / `代理` / `直连`） | 支持（`targetKey = "node:<id>"`） |
| **副服务器（纯探针）** | `secondary` | `monitor-only` 仅上报系统监控指标、不运行面板和数据库 | `副服务器` 徽标 + `纯探针` 标签 | 不支持（多选禁用并提示无数据库） |

### 界面体现
1. **服务器总览页 (`Nodes.vue`)**：
   - 将 **主服务器** 统一纳入服务器列表的首行置顶展示（带 `主服务器` 徽标与淡蓝行高亮），与各台 `副服务器` 同表对齐展示出口 IP、CPU/内存、实时带宽、开机时长、业务摘要。
   - 表格启用行多选复选框（`rowSelection`）：主服务器行与可管理副服务器行均可勾选，`monitor` 纯探针行禁用勾选并提示原因。
   - 勾选 ≥1 台服务器时，工具栏展示 **「立即备份所选 (N)」** 与 **「配置定时备份 (N)」** 快捷按钮；工具栏常驻 **「备份中心」** 跳转入口。
   - 顶部 KPI 卡中「服务器总数」清晰标明主/副构成（如 `主 1 · 副 N`）。
2. **顶栏全局节点切换器 (`AppBar.vue`) & 远程提示条 (`Default.vue`)**：
   - 选项和当前状态明确区分 `[主服务器] 本机` 与 `[副服务器] <节点名>`。
3. **侧边栏新增一级菜单「备份中心」(`/backups`)**：
   - 始终操作主服务器本地集中备份接口（`/fleetBackups/*` 列入 `isReservedLocalRoute`，永不被 `X-SUI-Node-ID` 转发到副服务器）。

---

## 二、数据模型（SQLite / PostgreSQL 双库 + `.suibak` 兼容）

> 严格约束：`database/suibak.go` 仅支持 `uint / int / int64 / string / bool / json.RawMessage`，**所有时间字段必须为 `int64` Unix 秒，禁止 `time.Time` / `float64`**。

新增文件 `database/model/fleet_backups.go`，包含 3 张表并加入 `database/schema.go`（布局版本升级 `s-ui-22` → `s-ui-23`，保持对 `s-ui-21` 与 `s-ui-22` 历史备份的严格兼容和自动升级）：

### 1. `fleet_backup_plans`（集中定时备份计划）
```go
type FleetBackupPlan struct {
    Id             uint   `json:"id" gorm:"primaryKey;autoIncrement"`
    Name           string `json:"name" gorm:"uniqueIndex;size:128;not null"`
    Enabled        bool   `json:"enabled" gorm:"default:true"`
    TargetsJson    string `json:"targetsJson" gorm:"type:text;not null"`   // JSON 数组: ["local","node:1"]
    ScheduleType   string `json:"scheduleType" gorm:"size:16;not null"`    // "daily" | "weekly" | "interval"
    TimeOfDay      string `json:"timeOfDay" gorm:"size:8"`                 // "HH:MM" (daily/weekly)
    Weekday        int    `json:"weekday"`                                 // 0(Sun)..6(Sat) (weekly)
    IntervalHours  int    `json:"intervalHours"`                           // 1..168 (interval)
    Timezone       string `json:"timezone" gorm:"size:64"`                 // IANA 时区，空则取系统/面板默认
    Retention      int    `json:"retention" gorm:"default:7"`              // 每台服务器保留最近 N 份定时备份 (1..100)
    IncludeHistory bool   `json:"includeHistory" gorm:"default:false"`
    LastRunAt      int64  `json:"lastRunAt"`
    LastStatus     string `json:"lastStatus" gorm:"size:16"`               // "" | "success" | "partial" | "failed"
    LastError      string `json:"lastError" gorm:"size:512"`
    NextRunAt      int64  `json:"nextRunAt"`
    CreatedAt      int64  `json:"createdAt"`
    UpdatedAt      int64  `json:"updatedAt"`
}
```

### 2. `fleet_backups`（主服务器集中备份档案）
```go
type FleetBackup struct {
    Id             uint   `json:"id" gorm:"primaryKey;autoIncrement"`
    BackupUid      string `json:"backupUid" gorm:"uniqueIndex;size:64;not null"`
    TargetKey      string `json:"targetKey" gorm:"index;size:64;not null"`   // "local" | "node:<id>"
    TargetRole     string `json:"targetRole" gorm:"size:16;not null"`        // "primary" | "secondary"
    TargetName     string `json:"targetName" gorm:"size:128;not null"`
    NodeId         uint   `json:"nodeId" gorm:"index"`                       // primary=0, secondary=managed_nodes.id
    PlanId         uint   `json:"planId" gorm:"index"`                       // manual=0
    Trigger        string `json:"trigger" gorm:"index;size:16;not null"`     // "manual" | "scheduled"
    FileName       string `json:"fileName" gorm:"size:256;not null"`         // 受控相对文件名，禁止路径穿越
    SizeBytes      int64  `json:"sizeBytes"`
    PayloadSha256  string `json:"payloadSha256" gorm:"size:128"`
    DbType         string `json:"dbType" gorm:"size:32"`
    SchemaVersion  string `json:"schemaVersion" gorm:"size:64"`
    SchemaLayout   string `json:"schemaLayout" gorm:"size:64"`
    IncludeHistory bool   `json:"includeHistory"`
    TablesSummary  string `json:"tablesSummary" gorm:"type:text"`            // JSON: [{name,rows}]
    Remark         string `json:"remark" gorm:"size:512"`
    CreatedAt      int64  `json:"createdAt" gorm:"index"`
}
```

### 3. `fleet_backup_logs`（集中备份与恢复日志）
```go
type FleetBackupLog struct {
    Id          uint   `json:"id" gorm:"primaryKey;autoIncrement"`
    RunId       string `json:"runId" gorm:"index;size:64;not null"`
    Action      string `json:"action" gorm:"index;size:16;not null"`       // "backup" | "restore"
    Trigger     string `json:"trigger" gorm:"index;size:16;not null"`      // "manual" | "scheduled"
    PlanId      uint   `json:"planId" gorm:"index"`
    PlanName    string `json:"planName" gorm:"size:128"`
    TargetKey   string `json:"targetKey" gorm:"index;size:64;not null"`
    TargetRole  string `json:"targetRole" gorm:"size:16;not null"`
    TargetName  string `json:"targetName" gorm:"size:128;not null"`
    NodeId      uint   `json:"nodeId" gorm:"index"`
    BackupId    uint   `json:"backupId"`
    Status      string `json:"status" gorm:"index;size:16;not null"`       // "running" | "success" | "failed" | "skipped"
    SizeBytes   int64  `json:"sizeBytes"`
    DurationMs  int64  `json:"durationMs"`
    Message     string `json:"message" gorm:"size:512"`
    ErrorDetail string `json:"errorDetail" gorm:"size:1024"`
    Actor       string `json:"actor" gorm:"size:128"`
    StartedAt   int64  `json:"startedAt" gorm:"index"`
    FinishedAt  int64  `json:"finishedAt"`
}
```

---

## 三、核心后端实现细节与关键避坑点

### 1. 备份文件受控存储与完整性校验
- **存储路径**：`<SUI_DB_FOLDER>/fleet-backups/<safe_target_dir>/<trigger>-<unix_ts>-<rand8>.suibak`（目录 `0700`，文件 `0600`）。读取/下载/删除路径时严格校验仅允许合法文件名并 `filepath.Clean` + 前缀验证，杜绝路径穿越。
- **采集流程**：
  - **主服务器 (`local`)**：直接调用 `database.BuildBackup`（根据 `includeHistory` 决定是否排除 `stats,changes`）写入临时文件 → `database.InspectBackup` 校验清单与 SHA256 → 原子 `os.Rename` 落位 → 写入 `fleet_backups` 与 `fleet_backup_logs`。
  - **副服务器 (`node:<id>`)**：
    - 通过受控传输拉取副服务器的 `GET /getdb`（附带 `?exclude=stats,changes` 当 `includeHistory == false`）：
      - **Agent 模式**：从 `NodeRegistry.OpenStream(node.NodeKey)` 打开 `yamux` Stream 发起 HTTP 请求到副服务器内部隧道 Handler。
      - **Pull 模式**：使用 `http.Client`（尊重 `node.SkipTlsVerify`）向登记的 `node.ApiUrl + "/getdb"` 携带 `Token: node.ApiToken` 拉取。
    - 流式写入主服务器临时文件（不整包进内存），再在**主服务器侧调用 `database.InspectBackup(tmpPath)` 验证**（确保下载的是完整、未损坏、格式合法的 `.suibak` 文件，非 HTML/错误页）→ 原子落位并写表记录。
    - 任一步失败均清理临时文件、写入 `status = "failed"` 日志（含原因），绝不触碰已有有效备份。

### 2. 副服务器隧道管理员身份兼容（重要避坑！）
- 现有 `api/database_admin.go` 的 `requireDatabaseAdmin` 会查副服务器本地 `users` 表 `WHERE username = actor`。
- 当主服务器管理员用户名与副服务器不一致时，副服务器内部隧道 Handler（`web/web.go` / `api/apiV2Handler.go` 的内嵌 tunnel 上下文）必须先检查 `X-SUI-Hub-User` 是否存在于本机 `users` 表；若不存在，自动解析本机 `users` 表首个有效管理员用户名写入 `tokenUserKey`（审计字段仍可记明来源），从而保证主副管理员不同名时，`getdb`、`restorePreview`、`restoreConfirm` 均可正常鉴权通过！

### 3. 定时调度器与轮换策略
- 新增 `service/fleet_backup_scheduler.go`，在 `app/app.go` 随面板启停（每 30 秒检查一次到期的 `enabled` 计划，基于 `NextRunAt <= now` 触发，触发后立即推进 `NextRunAt` 并加内存运行锁防重叠）。
- 单次计划内多台服务器使用受控并发（最多 3 个并发 worker），每台独立写日志；单台失败不影响其他台执行，整批状态为 `success` / `partial` / `failed`。
- **轮换安全**：某目标服务器定时备份校验通过并落库后，只统计该 `(target_key, trigger='scheduled')` 的档案，超出 `plan.Retention` 时删除最旧的定时档案与磁盘文件；**绝不删除 `trigger='manual'` 的手工备份**。

### 4. 安全两步恢复流程（原机恢复 & 跨机恢复）
- **Step 1：`POST /fleetBackups/archives/:id/restorePreview`**（Body：`{"targetKey":"local" | "node:<id>"}`，缺省用档案原 `targetKey`）：
  - 先验证主服务器上该档案文件存在且再次 `database.InspectBackup` 校验通过。
  - 若目标为 `local`：直接将本地档案走现有本地 `RestorePreview` 路径（复制到待恢复暂存文件并生成 `uploadId`）。
  - 若目标为副服务器 `node:<id>`：主服务器通过 `yamux` Stream（或 Pull HTTP）以 `multipart/form-data`（字段 `file`，与现有 `POST /restorePreview` 一致）流式上传该 `.suibak` 到目标服务器，解析返回的目标机预览详情（`uploadId`、源/目标 DB 类型、是否跨库转换、各表行数、警告）。
  - 主服务器签发短期有效的 `previewToken`（15 分钟过期，绑定当前操作者 `actorID`、`archiveId`、`targetKey`、`upstreamUploadId`）返回给前端。
- **Step 2：`POST /fleetBackups/archives/:id/restoreConfirm`**（Body：`{"previewToken":"..."}`）：
  - 校验 `previewToken` 归属、未过期且未被重复使用（一次性消费）。
  - 目标为 `local`：执行本地受保护 `RestoreConfirm`。
  - 目标为副服务器：通过隧道/Pull 调用目标机 `POST /restoreConfirm`（表单/查询参数携带 `uploadId` 与 `confirm=true`）。
  - 无论成功或失败，主服务器写入一条 `action="restore"` 的 `fleet_backup_logs` 审计记录，返回结果和提示（如目标机正在重载）。

---

## 四、API 契约（v1 & v2 同步注册，均归入 `isReservedLocalRoute` 仅走主服务器）

| 方法与路径 | 说明 |
|---|---|
| `GET /fleetBackups/targets` | 返回所有可选备份/恢复目标列表（含主服务器 `local` 与所有副服务器，标注 `role`、`online`、`backupSupported`） |
| `GET /fleetBackups/archives` | 分页/筛选备份档案列表（`page`, `pageSize`, `targetKey`, `trigger`, `search`）+ 汇总（总档案数、总字节数、覆盖服务器数） |
| `POST /fleetBackups/run` | 立即对多台目标服务器执行集中备份（`{"targetKeys":["local","node:1"],"includeHistory":false,"remark":""}`） |
| `GET /fleetBackups/archives/:id/download` | 流式下载主服务器保存的 `.suibak` 文件 |
| `DELETE /fleetBackups/archives/:id` | 删除指定档案记录及其磁盘文件 |
| `POST /fleetBackups/archives/:id/restorePreview` | 对指定目标服务器发起恢复预览（返回预览摘要与一次性 `previewToken`） |
| `POST /fleetBackups/archives/:id/restoreConfirm` | 二次确认执行恢复并记入日志 |
| `GET /fleetBackups/plans` | 获取全部集中定时备份计划列表 |
| `POST /fleetBackups/plans` | 创建定时备份计划 |
| `PATCH /fleetBackups/plans/:id` | 更新/启停定时备份计划 |
| `DELETE /fleetBackups/plans/:id` | 删除定时备份计划（不删除已生成的历史备份档案） |
| `POST /fleetBackups/plans/:id/runNow` | 立即手动触发执行一次指定定时计划 |
| `GET /fleetBackups/logs` | 分页/筛选备份与恢复执行日志（`page`, `pageSize`, `action`, `status`, `targetKey`, `trigger`） |

---

## 五、前端页面规划与视觉要求

1. **服务器总览 (`frontend/src/views/Nodes.vue`)**：
   - 将 **主服务器** 置顶纳入服务器总览表首行（明确 `主服务器` 主徽标 + 浅蓝微底色），所有接入节点标注 `副服务器` + 能力标签（`面板` / `探针` / `直连`）。
   - 开启表格多选复选框（`monitor` 探针行禁用勾选并给 tooltip），勾选后工具栏展示「立即备份所选 (N)」「配置定时备份 (N)」；「配置定时备份」可直接打开计划弹窗并预填已选目标服务器。
   - 保持上一轮已修好的全部视觉对齐（等宽等高 5 KPI、定宽 CPU/内存列、右对齐操作列、`tabular-nums`）。
2. **新增「备份中心」(`frontend/src/views/Backups.vue`，路由 `/backups`，侧边栏菜单新增入口)**：
   - 顶部汇总 KPI：档案总数、已用备份空间、已启用定时计划数、近 24h 成功/失败任务数。
   - **Tab 1 — 备份档案（管理与恢复）**：
     - 筛选（按服务器主/副、手工/定时、搜索）+「立即集中备份」按钮（弹窗多选服务器 + 是否含历史统计 + 备注）。
     - 档案表展示：目标服务器（主/副徽标）、触发方式、数据库引擎/布局、文件大小、SHA256 缩写（可复制）、备份时间、备注、操作（`恢复`、`下载`、`删除`）。
     - **恢复向导弹窗**：选择目标服务器（默认原服务器，支持切换跨机恢复）→ 点击「预览校验」调用 `restorePreview` 展示来源/目标引擎、表行数与跨库提示 → 勾选/点击二次确认执行 `restoreConfirm`。
   - **Tab 2 — 定时备份计划**：
     - 展示计划名、包含的服务器（带主/副徽标 Tag）、执行周期、下次运行时间、上次运行状态/时间、保留份数、启停开关、操作（`立即执行`、`编辑`、`删除`）。
     - 新建/编辑弹窗支持清晰多选服务器（含全选可用服务器）、每日/每周/间隔小时配置、时区、保留份数（1~100）、是否包含历史统计。
   - **Tab 3 — 备份与恢复日志**：
     - 筛选（备份/恢复、状态、服务器、手工/定时），表格清晰展示批次、操作类型、目标服务器（主/副徽标）、触发来源、状态徽标、大小、耗时、时间、错误信息（展开/tooltip 完整显示）。
3. **顶栏切换器 (`AppBar.vue` / `Default.vue`)**：
   - 下拉列表明确区分 `主服务器` 与 `副服务器` 徽标；处于副服务器视图时进入 `/backups` 显示提示条说明当前查看的是主服务器集中备份中心。
4. **多语言**：补齐 `en`、`zhcn`、`zhtw` 全量文案及 `fa`、`ru`、`vi` 导航键。

---

## 六、验收标准（不可跳过）

1. **后端测试（含 `-race`）**：
   - `database`：`s-ui-23` 建表、`.suibak` 备份恢复、以及 `s-ui-21` / `s-ui-22` 历史备份向 `s-ui-23` 升级兼容测试。
   - `service` & `api` 真实回环端到端测试：
     - 多选「主服务器 `local` + 在线副服务器（Agent `panel` 模式）」执行立即集中备份，验证主服务器磁盘生成合法 `.suibak`、通过 `InspectBackup`、`fleet_backups` 与 `fleet_backup_logs` 记录完整，且纯探针/离线副服务器按预期记为失败/跳过不影响其他台；
     - 定时计划 CRUD、到期自动触发与轮换清理（保留最近 N 份定时备份，绝不误删手工备份）；
     - **真实恢复端到端验证**：从主服务器保存的副服务器备份档案，先改副服务器数据（如新增/删除客户），再通过 `restorePreview` + `restoreConfirm` 经由 `WSS + yamux` 隧道恢复回副服务器，验证副服务器数据确实还原且 `fleet_backup_logs` 记录 `action=restore, status=success`；验证过期/重复 `previewToken` 被拒绝、主副管理员不同名仍可成功备份恢复；
     - 验证 `/fleetBackups/*` 即使带 `X-SUI-Node-ID` 也始终留在主服务器本地执行。
   - `go vet ./...`、`go test ./... -count=1`、新增/改动包 `go test -race` 全部通过。
2. **前端测试与构建**：
   - 补齐备份中心/节点多选相关单测；`npm --prefix frontend test`、`npx --prefix frontend vue-tsc --noEmit`、`npm --prefix frontend run build` 同步 `web/html/` 后 `go build ./...` 全部通过。
3. **刷新 22095 隔离演示环境**：
   - 重编 `/tmp/sui-fleet-demo/sui` 并重启隔离演示环境的 Hub（22095）和 Node-HK（22195）（绝不触碰 2095 现场进程或数据），确认两台副服务器均在线，并实测一次集中备份落盘成功，方便用户直接打开浏览器体验。

---

## 七、实施记录与已知限制

### 实施摘要（分支 `feat/multi-node-fleet`）
- **数据层与升级兼容**：新增 `database/model/fleet_backups.go`（`fleet_backup_plans`、`fleet_backups`、`fleet_backup_logs`，仅含 `uint/int/int64/string/bool` 列）并纳入 `database/schema.go`；`.suibak` 当前布局升至 `s-ui-23`（25 表），保留对 `s-ui-21` 与 `s-ui-22` 历史备份的严格兼容与自动升级。
- **集中备份/调度/恢复引擎**：新增 `service/fleet_backup.go` 与 `service/fleet_backup_scheduler.go`（在 `app/app.go` 联动启停）：受控目录 `<SUI_DB_FOLDER>/fleet-backups/<safe_target_dir>/`（0700/0600，严格防路径穿越）、最多 3 并发 worker、主服务器侧 `database.InspectBackup` 校验后原子落盘、定时轮换仅清理同目标超额 `scheduled` 档案绝不删除 `manual` 备份、两步安全恢复（一次性 15 分钟 `previewToken` 绑定 `actorID` + 原机/跨机恢复并记录 `action=restore` 审计日志）。
- **跨管理员隧道与路由保护**：`api/apiV2Handler.go` 的 `resolveInternalTunnelActor` 在 `X-SUI-Hub-User` 不存在于副机时自动回退至本机首个有效管理员，保障主副不同管理员用户名下 `getdb`/`restorePreview`/`restoreConfirm` 畅通；`api/fleet_backups.go` 挂载全部 13 个 v1/v2 接口，并由 `api/node_proxy.go` 的 `isReservedLocalRoute` 强制留在主服务器本地执行。
- **前端界面**：`Nodes.vue` 将主服务器置顶首行高亮展示（`主服务器` 徽标）、副服务器标明 `副服务器` + 能力子标签，支持表格多选（纯探针禁用）及工具栏「立即备份所选」「配置定时备份」「备份中心」快捷入口；新增 `frontend/src/views/Backups.vue`（`/backups`，含 4 张等高 KPI 卡、备份档案与两步恢复向导、定时备份计划、备份与恢复日志三大 Tab）；`AppBar.vue` 与 `Default.vue` 区分主/副角色并在 `/backups` 远程视图提示操作目标为主服务器。补齐 `en`/`zhcn`/`zhtw` 全量文案及 `fa`/`ru`/`vi` 导航键。

### 已知限制
- 本地未配置 `SUI_TEST_PG_DSN`，PostgreSQL 双库用例在本次回归中跳过（列类型严格符合 SQLite/PostgreSQL 双库规范）。
- 定时计划调度依赖主服务器进程运行；若主服务器停机跨过计划窗口，将在下次启动后按 `NextRunAt <= now` 补触发一次。
- 下载 `.suibak` 通过浏览器直接打开 `./api/fleetBackups/archives/:id/download` 依赖当前管理员同域 Cookie 会话。
- 跨机恢复执行 `restoreConfirm` 后目标副服务器会自动重载服务（`SIGHUP`），短时间内隧道会短暂重连；日志已完整记录发起与结果状态。


---

## 八、备份中心一期增强（高优先 1~5 项）

本节在既有备份中心（`519946e`）基础上，完成 5 项高价值日常运维增强，所有接口均继续保留在 `isReservedLocalRoute` 内（仅主服务器本地执行）：

### 1. 上传外部 `.suibak` 备份档案入库
- **接口**：`POST /fleetBackups/archives/upload`（`multipart/form-data`：字段 `file` 必填，可选 `targetKey`、`remark`）。
- **逻辑**：限制合理单文件大小上限（复用既有备份上传上限），流式写临时文件 → 调用 `database.InspectBackup` 严格校验魔数、JSON 清单、表行与 SHA256（非法/损坏文件一律拒绝并清理临时文件）→ 校验通过后原子移入 `<SUI_DB_FOLDER>/fleet-backups/<safe_dir>/upload-<ts>-<rand8>.suibak`（权限 `0600`）→ 写入 `fleet_backups`（`trigger = "upload"`，若未选归属目标则 `targetKey = "external"`、`targetRole = "external"`、`targetName = "外部导入"` 或按所选目标写入）及一条 `fleet_backup_logs`（`action = "backup"`, `trigger = "upload"`, `status = "success"`）。
- **前端**：档案 Tab 工具栏新增 **「上传备份」** 按钮与弹窗（拖拽/选择 `.suibak` 文件、可选归属服务器或“外部导入”、备注）；入库后可直接查看明细、校验、下载，并用于原机或跨机恢复。

### 2. 查看备份内容明细 + 一键磁盘完整性校验
- **接口**：`POST /fleetBackups/archives/:id/verify`
- **逻辑**：根据档案定位主服务器受控磁盘路径，重新核验文件存在性、实际字节数、重新执行 `database.InspectBackup` 校验载荷 SHA256 是否与 `fleet_backups.payload_sha256` 完全一致，返回 `{ valid, checkedAt, sizeBytes, payloadSha256, tables, error }`。
- **前端**：档案表格新增 **「详情」** 操作（打开侧边抽屉或弹窗），展示完整元信息、解析 `tablesSummary` 以表格列出各表行数（`clients`、`inbounds`、`outbounds`、`subscription_groups`、`managed_nodes` 等），并提供 **「立即校验磁盘文件」** 按钮显示实时复验结果。

### 3. 定时计划「动态包含全部可用服务器」+ 备份覆盖健康度提醒
- **动态全选模式**：
  - `fleet_backup_plans` 复用现有 `targets_json` 字段：约定 `["*"]` 表示「动态包含全部可用服务器（含主服务器 + 所有具备面板/数据库能力的副服务器，自动涵盖未来新增节点）」，API 读写层同时支持清晰的 `allTargets: bool` 映射（不破坏既有表结构）。
  - 定时触发或「立即执行」时，若 `allTargets == true`（或 `targets_json` 含 `"*"`），实时解析当前所有 `backupSupported` 目标执行备份。
- **覆盖健康度**：
  - `GET /fleetBackups/targets`（或新增 `GET /fleetBackups/coverage`）附带每台 `backupSupported` 服务器的覆盖状态：`lastSuccessAt`、`neverBackedUp`、`staleOver7Days`（超过 7 天未成功备份）、`coveredByPlan`（是否被任一已启用定时计划或动态全选计划覆盖）。
- **前端**：
  - 备份中心顶部增加轻量「备份覆盖健康度」提醒条：仅当存在从未备份、超过 7 天未备、或未被定时计划覆盖的可用服务器时提示，列出服务器名称并提供「立即补备」快捷入口；全部覆盖健康时简洁提示“全部可用服务器备份正常”。
  - 定时计划弹窗新增 **「自动包含全部可用服务器（含未来新增副机）」** 开关，开启时禁用/隐藏手动多选框并说明原因；计划列表展示醒目的 `全部可用服务器（动态）` 标签。

### 4. 档案保护锁（防误删/防轮换）+ 编辑备注 + 批量删除
- **数据模型**：在 `database/model/fleet_backups.go` 的 `FleetBackup` 中新增 `Locked bool` 字段（仍属 `s-ui-23`，`AutoMigrate` 自动补列，保持向后兼容）。
- **后端接口与保护**：
  - `PATCH /fleetBackups/archives/:id`：更新 `locked`（保护锁）和 `remark`（备注）。
  - `DELETE /fleetBackups/archives/:id`：若档案 `locked == true`，拒绝删除并返回 `409 Conflict`（`{"code":"ARCHIVE_LOCKED"}`）。
  - `POST /fleetBackups/archives/batchDelete`：Body `{"ids":[1,2,3]}`；逐条校验，自动跳过 `locked == true` 的档案并返回 `{ deletedIds, skippedLockedIds, notFoundIds }`，同步删除已删档案的磁盘文件。
  - **轮换保护**：定时轮换清理超额 `scheduled` 档案时，**严格排除 `locked == true` 的档案**，绝不自动删除加锁备份或手工/上传备份。
- **前端**：
  - 档案表开启多选复选框（加锁行禁选并提示“已加锁，需先解锁”），勾选后工具栏展示 **「批量删除 (N)」**（带二次确认）。
  - 档案行支持一键点击锁按钮切换加锁/解锁状态，以及快速编辑备注。

### 5. 日志与计划体验升级（一键重试 + 触发筛选 + 清理旧日志 + 时间/时区选择）
- **后端**：
  - `GET /fleetBackups/logs` 完整支持 `trigger`（`manual` / `scheduled` / `upload`）与 `runId` 过滤。
  - 新增 `POST /fleetBackups/logs/prune`（Body `{"olderThanDays":30}`，范围 `0..365`，删除早于 N 天的历史日志，返回 `{ deletedCount }`）。
- **前端**：
  - 日志 Tab 补齐 **「触发方式」** 筛选下拉（手工 / 定时 / 上传）；对 `action === 'backup' && status === 'failed'` 且目标可用的日志行直接提供 **「重试」** 按钮（一键触发该 `targetKey` 的补备并刷新）；工具栏右上角新增 **「清理旧日志」** 按钮（可选 7 / 30 / 90 天前，带二次确认）。
  - 定时计划弹窗将「执行时间」升级为 `<a-time-picker format="HH:mm" value-format="HH:mm" />`；「时区」升级为可搜索/可手动输入的常用时区预设（`Asia/Shanghai`、`Asia/Hong_Kong`、`Asia/Tokyo`、`Asia/Singapore`、`UTC`、`America/Los_Angeles`、`America/New_York`、`Europe/London`）。

### 验收要求
1. 后端补齐单测与集成测试（含 `-race`）：上传合法 `.suibak` 入库并成功远端恢复、上传非法文件被拒、`verify` 正常通过与磁盘篡改/丢失检出、`allTargets` 动态包含新接入副机、覆盖健康度计算、加锁防删/防轮换/批量跳过、日志 `trigger` 过滤与 `prune` 清理；`go vet ./...` 与相关包 `go test -count=1` 全部通过。
2. 前端补齐单测，`npm --prefix frontend test`、`npx --prefix frontend vue-tsc --noEmit`、`npm --prefix frontend run build` 同步 `web/html/` 后 `go build ./...` 通过。
3. 刷新 22095 隔离演示环境（重编 `/tmp/sui-fleet-demo/sui` 并重启 Hub 22095，验证两台副机重连在线，严禁触碰 2095 现场进程或数据）。
