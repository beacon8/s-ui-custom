# 用户管理「导出节点」XLSX + 二维码 ZIP 工作记录

日期：2026-11-28
任务书：`../s-ui-export-xlsx-qr-zip-prompt.md`
状态：已完成实现与实测（2026-11-28）

## 1. 开工前已读资料

| 资料 | 位置 | 本次用到的结论 |
|---|---|---|
| 协作规范与工作记录 | `AGENTS.md` | 改动后必须更新 Understand-Anything 图谱、追加工作记录；前端是独立子模块；构建产物要同步 `web/html`。 |
| 知识图谱 | `.ua/meta.json`、`.ua/knowledge-graph.json` | 基线 `be42a93` / 313 文件；图谱只覆盖后端，前端以源码为准。 |
| 上一版导出弹窗 | `docs/session-worklog-2026-11-28.md` 第 13 节 | 弹窗已有范围、协议、逐行中转地址/端口、落地 IP、二维码预览和 HTML 下载；本次在其上增加 XLSX+ZIP。 |
| 入站导出地址 | 同日第 12 节 | `inbound.addrs` 每行一条线路，`LinkGenerator` 按地址逐条生成链接，地址顺序即导出顺序。 |
| 按节点导入 | `docs/import-nodes-worklog.md` | 后端 `generateClientConfig` 是批量导入的凭据默认值来源；前端 `randomConfigs` 是手工新增的默认值来源。 |
| 出站地址 API | `docs/outbound-address-api.md` | `GET /{api,apiv2}/outboundAddresses` 返回 `ok/direct/multi/none/split/unbound`，与用户管理「出站地址」列同源。 |
| 参考交付包 | `/Users/yuzai/Downloads/LN1127-JP-1-4_list_1127.zip` | 一份 XLSX + `二维码/` 目录；一条 VLESS 链接一行、一张 PNG；XLSX 列宽按内容调整，长链接列固定宽。 |
| 定稿样图 | `/Users/yuzai/.codex/generated_images/01a21eec-.../exec-...png` | 720×860 比例：墨绿头部约 20%，白底二维码区约 63%，浅绿双栏页脚约 17%；红名、浅绿协议、深绿页脚文字。取色：头部 `#00361E`、红 `#FF4345`、页脚 `#C2E2C1`、分隔 `#B8DCBA`。 |

## 2. 可复用的现有实现

1. **导出行来源**：`frontend/src/layouts/modals/ClientNodesExport.vue` 已有
   `api/clients?id=...` → 本地 `links` → 解析地址 → 逐行改中转地址/端口 →
   `api/outboundAddresses` → 预览。本次继续用同一批 `rows`，表格、预览卡片和
   最终 PNG/XLSX 都从它派生，避免三套数据。
2. **链接生成规则**：`util/genLink.go` 每个 `addrs` 条目生成一条链接；
   `mixed` 入站会同时生成 `socks5` 与 `http` 链接；SS 2022 的链接 userinfo 是
   `method:入站密码:客户端密码`；VMess 是 base64 JSON；VLESS/AnyTLS 等 userinfo
   即真实凭据。导出凭据和 SOCKS 端口都从这些**最终链接**反解，保证与链接
   生成同源。
3. **顺序**：`service/client.go:updateLinksWithFixedInbounds` 按
   `client.inbounds` 顺序、每个入站的 `addrs` 顺序写入 links，因此 links 顺序
   就是预览/导出顺序；本次去掉旧弹窗按 `客户端+入站+协议` 去重的逻辑，改为
   一条链接一行。
4. **SOCKS 凭据与端口**：客户端绑定或包含的 socks/mixed 入站会生成
   `socks5://用户名:密码@地址:端口` 链接；链接端口就是该入口的对外导出端口
   （无自定义地址时是 `listen_port`），用户名/密码就是该客户端在入口生效的
   SOCKS 账号。导出时只把主机名替换为「本次 SOCKS 地址」，端口与认证保持链接
   原值。
5. **IP 列**：复用 `outboundAddresses` 与现有六种状态的文案；`ok` 写地址，
   其余写「直连/多出口/按规则分流/未绑定/—」。
6. **凭据默认值**：
   - 前端 `frontend/src/types/clients.ts:randomConfigs/shuffleConfigs`；
   - 后端 `service/import_nodes.go:generateClientConfig`（`crypto/rand`）。
   两处目前 AnyTLS 都用 10 位随机串，需改为标准 UUID；VLESS/VMess 已是标准
   UUID；SS 已按 16/32 字节 Base64 生成，对应 2022 方法长度。
7. **服务编号**：`service/setting.go:defaultValueMap` 与设置页表单可直接扩一个
   `serviceCode`，导出弹窗读取后复用。
8. **二维码**：前端已有 `qrcode.vue`，可离屏按需渲染高分辨率 canvas；项目没有
   xlsx/zip 依赖，因此用自带的轻量 XLSX + ZIP（store）写入器，避免新增运行时
   依赖与字体文件。

## 3. 尚待验证的问题（开工时登记）

| # | 问题 | 验证方式 |
|---|---|---|
| Q1 | 自写 XLSX 能否被 Excel/LibreOffice/pandas 正常打开，中文列宽、前导零、超长链接是否保真 | 生成的包用 LibreOffice 打开/转 CSV，用 openpyxl 校验单元格值与列宽 |
| Q2 | 720×860 PNG 的二维码能否逐张解码出完整链接，长 VLESS URI 在 M 级纠错下是否仍可扫 | 解压后逐张用二维码解码器比对 XLSX 单元格 |
| Q3 | 同一客户端同一入站多条 `addrs` 是否确实逐条保留，顺序与弹窗一致 | 建两条导出地址的入站，核对行数/图片数/顺序 |
| Q4 | SOCKS 候选从 links 反解是否覆盖 socks/mixed、多个入口、多个端口、IPv6 | 隔离实例组合绑定；检查 0/1/多入口与 `[IPv6]:port:user:pass` |
| Q5 | 同名客户端/协议/线路下的 PNG 文件名清理与唯一性 | 构造重名、含 `/`、含空格、超长名称，解压检查 |
| Q6 | AnyTLS 默认 UUID 改造后，手工新增与批量导入是否都生效，显式编辑是否优先 | 前端单测 + 导入 e2e + 数据库配置回读 |
| Q7 | `serviceCode` 默认值、保存、导出复用是否一致 | 设置页保存后导出，核对 PNG 页脚 |
| Q8 | 浏览器画布合成 PNG 的中文/长名称/深色配色是否与样图一致 | 截图与像素取色对比 |

## 4. 备份

- 主仓库分支/标签 `backup/before-qr-zip-20261128-2120`、
  `backup-before-qr-zip-20261128-2120`。
- 前端子模块分支/标签同名。
- bundle：`backups/s-ui-before-qr-zip-20261128-2120.bundle`、
  `backups/s-ui-frontend-before-qr-zip-20261128-2120.bundle`，
  `git bundle verify` 通过。
- 功能提交：前端 `2ef3641`，主仓库 `686d523`；文档与 `AGENTS.md` 随收尾提交。

## 5. 实现

### 5.1 导出行（一条最终链接一行）

- 删除了旧弹窗按 `客户端+入站标签+协议` 去重的逻辑。现在遍历
  `client.links` 中的全部 `type=local` 链接，每条生成一行；key 使用
  `clientId + linkIndex + protocol`，协议筛选只改变可见行，不改变行本身。
- 行顺序 = 客户端表显示顺序 × `client.inbounds` 顺序 × 该入站 `addrs` 顺序；
  实测 `LINE-001` 同一入站的两条地址产生两行。
- 表格、预览卡片、XLSX、PNG 全部使用同一个 `visibleRows` 数组和同一个
  `rowLink(row)`，因此「最终节点链接」只有一份。

### 5.2 凭据、SOCKS 与服务编号

- 新增 `utils/clientExport.ts`：
  - `nodeCredential()` 从最终链接反解 UUID/密码：VLESS/TUIC 取 userinfo，
    VMess 解 base64 JSON 的 `id`，SS 解 SIP002 userinfo（SS 2022 保留
    `入站PSK:客户端PSK`），Hysteria 取 `auth`，HTTP2 解 base64。
  - `parseSocksLink()` 从 `socks5://` 链接取地址/端口/账号；`formatSocksCell()`
    输出 `host:port:user:pass`，IPv6 加方括号。
  - `normalizeSocksHost()`/`isValidSocksHost()` 支持域名、IPv4、IPv6，接受
    粘贴的 `协议://主机:端口/路径` 并只保留主机。
  - `sanitizeFileName()`/`assignPngNames()` 清理路径分隔符并分三级追加协议、
    入站标签、序号；大小写不敏感比较。
  - `displayWidth()`/`fittedWidth()` 把中文按双宽计算 Excel 列宽。
- 弹窗新增「服务编号」「本次 SOCKS 地址」输入、按客户端的 SOCKS 入口选择器、
  `UUID/Password` 与 `SOCKS链接` 两列。服务编号默认读 `settings.serviceCode`，
  失焦/回车或导出时只保存该键。
- 设备默认 SOCKS 地址：优先 `settings.webDomain` 的主机，否则
  `window.location.hostname`；去协议/端口/路径。
- 每个 SOCKS 入口的端口和认证来自该客户端的 `socks5://` 链接；多个入口/
  多个端口时在预览区选择，选项显示「入站标签 · 端口」。

### 5.3 图片、XLSX 与 ZIP

- `utils/qrCard.ts` 按定稿样图绘制 720×860 卡片，导出 2 倍（1440×1720）：
  墨绿头部、亮红名称、浅绿协议；白底 QR；浅绿双栏页脚（服务编号/客户端端口）。
- `utils/xlsx.ts` 是零依赖 SpreadsheetML 写入器：inlineStr + 文本格式 `@`，
  中文双宽自适应列宽，节点链接固定 110，冻结首行 + 自动筛选。
- `utils/zip.ts` 是零依赖 STORE ZIP 写入器，UTF-8 文件名标志位，CRC32。
- 导出时用一个隐藏的 920px `QrcodeVue` 顺序渲染每一行，合成画布后转 PNG；
  避免为每行长期保留一张大画布。进度显示「正在生成 N/M 张二维码」。

### 5.4 凭据默认值

- `frontend/src/types/clients.ts`：`randomConfigs` 为 AnyTLS 单独生成
  `RandomUtil.randomUUID()`；`shuffleConfigs` 重置 AnyTLS 也生成 UUID。
  VLESS/VMess/TUIC 继续使用标准 UUID；SS 继续按 16/32 字节 Base64。
- `service/import_nodes.go:generateClientConfig`：AnyTLS 密码改为独立
  `randomUUID()`，与 VLESS/VMess 的 UUID 不同。显式编辑过的凭据不受影响。
- `service/setting.go`：新增 `serviceCode` 默认值（空）。
- 设置页「界面」新增「服务编号」输入，保存走现有 settings 表单。

### 5.5 涉及文件

- 前端新增：`src/utils/clientExport.ts`、`xlsx.ts`、`zip.ts`、`qrCard.ts`、
  `clientExport.test.ts`。
- 前端修改：`layouts/modals/ClientNodesExport.vue`、`types/clients.ts`、
  `types/clients.test.ts`、`views/Settings.vue`、6 个语言文件。
- 后端修改：`service/import_nodes.go`、`service/setting.go` 及两个测试文件。
- 文档：本文件、`docs/client-export-xlsx-qr-api.md`、
  `docs/client-export-xlsx-qr-coverage.md`、`docs/api-coverage.md`、`AGENTS.md`。

### 5.6 是否有新增 API

没有新增 HTTP 端点。导出读取现有 `api/clients`、`api/outboundAddresses`、
`api/settings`，文件在浏览器生成。`serviceCode` 是唯一新增的设置键，复用
`api/save object=settings`。详见 API 文档第 1 节。


## 6. 逐项实测

测试实例：隔离数据库 `/tmp/sui-qr-e2e/db`，面板 `http://127.0.0.1:22095/app/`，
`serviceCode=JP-01`，9 个入站（socks-hk、socks-two、vless-reality、vless-two、
anytls-1、vmess-1、ss-256、ss-2022、mixed-a）和 9+ 个客户端。除特别说明外，
测试数据均为 2026-11-28 新建，未改动 2095 现场面板。

### 6.1 验收 1：4 个客户端复现参考包

- 选中 `LN1127-JP-001…004`，只勾选 vless，表格 4 行（前端不再展示二维码预览）。
- 下载 `ref4b.zip`（447 KB 级别）：
  - 根：`s-ui-nodes-2026-11-28.xlsx`
  - `二维码/LN1127-JP-001.png` … `-004.png`
- XLSX 5 行 × 5 列：
  - 名称：LN1127-JP-001…004
  - IP：43.230.55.68 / 45.115.32.47 / 43.231.190.193 / 45.115.32.148
  - SOCKS：`127.0.0.1:31768:LN1127-JP-00x:demoPass`
  - UUID/Password：`0000000x-1bef-4fbd-942a-09adf9575ff5`
  - 表头：`链接(VLESS)`
- 用 Vision 逐张解码 4 张 PNG，4 条结果与 XLSX 对应 E 列**逐字相同**。
- PNG 尺寸 1440×1720；头部 `#00361E`、名称 `#FF4345`、页脚 `#C2E2C1`；
  页脚为 `JP-01` / `30206`。见 `../.preview/client-export-zip-card.png`。
- 列宽 `A15/B16/C40/D38/E110`；文字单元格均为文本，UUID 前导零保留。

### 6.2 验收 2：SOCKS 地址与入口

- 默认：`webDomain` 为空，SOCKS 默认地址为浏览器主机 `127.0.0.1`。
- 面板域名：临时设 `webDomain=https://panel.example.com:2095/app/`，重开弹窗
  默认变为 `panel.example.com`；测试后恢复为空。
- 自定义域名：`relay.example.com` 整批生效；XLSX C 列
  `relay.example.com:30212:LINE-001:demoPass`。
- IPv6：`2001:db8::10` → `[2001:db8::10]:31779:MULTI-SOCKS:demoPass`。
- 零入口：`ZERO-SOCKS` 只有 vless，SOCKS 列空字符串，1 行 1 图，导出成功。
- 一个入口：4 个 LN 客户端只绑 socks-hk，自动选中 31768，无选择器。
- 多个入口/端口：`MULTI-SOCKS` 选择器 3 项（31768/31769/31779）；选
  31779 后所有行 SOCKS 值变为 31779，而该客户端 vless 链接/PNG 仍是 30206。
- 非法地址 `bad host`：输入框红字「请输入有效的 IP 或域名」，下载按钮禁用。
- 解压 `multi.zip`：4 行/4 PNG，文件名依次
  `MULTI-SOCKS.png`、`-socks5.png`、`-socks5-socks-two.png`、`-vless.png`。

### 6.3 验收 3：两条中转线路与多协议混选

- `LINE-001`（vless-two 两条 addrs + mixed + anytls + vmess + 两个 SS）：
  - 默认 8 行/8 卡；
  - 只勾 vless：2 行/2 卡，链接分别为 `line-a.example.com:30207`、
    `line-b.example.com:30217`；
  - 文件名 `LINE-001.png`、`LINE-001-vless.png`，均唯一；
  - 多协议 8 行导出表头「节点链接」，图片 8 张，
    `LINE-001-ss.png` 与 `LINE-001-ss-ss-2022.png` 分别对应两个 SS 方法。
- 行顺序与弹窗一致：vless-a、vless-b、mixed-socks5、mixed-http、anytls、
  vmess、ss-256、ss-2022。
- 逐张二维码解码结果与 XLSX E 列一致。

### 6.4 验收 4：AnyTLS / VLESS / VMess / SS 凭据

- AnyTLS 自定义：`LINE-001` 的 D 列为 `custom-anytls-password`，链接/二维码
  同一字符串。
- AnyTLS 新建：手工「添加」一个 `ANY-NEW-001`（只绑 anytls-1），配置页默认
  密码为 `ea116844-a9f9-415c-9618-4e5f7c99f460`；保存后 API 回读相同，导出
  1 行 1 图，D 列/二维码均为该 UUID。
- 批量导入：用 socks5 节点导入 `IMPUUID-001`，其 `config.anytls.password`
  为 `ccb25828-95fd-4980-ab34-810c8d8b3be9`（标准 UUID），说明后端默认值也生效。
- VLESS/VMess：同一客户端 `b831381d-…`；VMess base64 解出同一 `id`。
- SS 普通：`ssClassicPass`；SS 2022：`TAxIxRAphhNlBXiYYlumiQ==:jPMxeOMkTEqmQqkKx4fMFE==`
  （入站 PSK 与客户端 PSK 均在 D 列）。
- 同一 ANY-NEW-001 连续导出两次：两次 XLSX 内容、二维码值相同；两次导出后
  API 回读 `config.anytls` 仍为 `ea116844-…`，客户端配置未被修改。

### 6.5 验收 5：表格软件与构建

- 用 Numbers 直接打开 `ref4b/s-ui-nodes-2026-11-28.xlsx`：中文表头、4 行数据、
  列宽正常；截图 `../.preview/client-export-zip-numbers.png`。
- `openpyxl` 读取：表头/值完整，C 列单格保存完整 38 字符 SOCKS 串，E 列保存
  完整 VLESS URI（超过列宽但未被截断），列宽 A15/B16/C40/D38/E110。
- 中文名称 `中文客户-测试` 导出：Excel A 宽 15（双宽计算），PNG 名称正常渲染。
- 文件名清理：`NAME/TEST` 与 `NAME:TEST` 导出为 `NAME_TEST.png`、
  `NAME_TEST-vless.png`，清理后仍唯一。
- 构建/测试结果见第 7 节。


## 7. 测试与构建

| 命令 | 结果 |
|---|---|
| `go test ./... -count=1` | ✅ 全部包通过（api、service、core、sub、network、util 等） |
| `go test ./api -count=1` | ✅ ok |
| `go vet ./service ./api` | ✅ 无输出 |
| `npm test`（frontend） | ✅ 16 文件 / **193** 测试通过 |
| `npx vue-tsc --noEmit` | ✅ 无错误 |
| `npm run build` | ✅ `assets/892a1f0176c04e61.js`、`assets/d85c74657f87adb9.css` |
| `go build -tags "$(tags_for test)" -o /tmp/sui-e2e main.go` | ✅ 成功（本机测试二进制） |

新增/调整测试：

- `frontend/src/utils/clientExport.test.ts`（18 项）：凭据反解（VLESS/VMess/
  SS/SS2022/AnyTLS/Hysteria/TUIC）、SOCKS 解析与 IPv6、主机规范化、IP 状态文案、
  文件名清理与唯一性、中文列宽、XLSX 表头/文本/完整长链接。
- `frontend/src/types/clients.test.ts`：AnyTLS 新建/重置为 UUID 且与
  VLESS/VMess UUID 不同。
- `service/import_nodes_test.go:TestGenerateClientConfigUsesUUIDForAnyTLS`：
  任何 TLS 默认 UUID、SS 16/32 字节 Base64 长度。
- `service/setting_bookkeeping_test.go:TestServiceCodeSettingRoundTrip`：
  `serviceCode` 出现在 GetAllSetting 并可保存回读。


## 8. 未覆盖与边界

- 未在 Windows Excel / WPS 逐格打开；用 Numbers 打开 + `openpyxl` 读取值/列宽。
- macOS 自带 Info-ZIP `unzip` 6.0 不识别 UTF-8 文件名标志，命令行解压中文
  `二维码/` 会报 `Illegal byte sequence`；Finder、Python `zipfile`、7-Zip 正常。
  验收脚本使用 Python `zipfile`。
- 未在 386 架构运行；本次后端只改默认值和设置键，无平台相关代码。
- 未做 1000 行导出压测；图片逐张顺序渲染，峰值只保留一张 1440×1720 合成画布
  和一张隐藏的 1840×1840 二维码画布。
- 未在 Safari/Firefox 验证 Canvas `toBlob` 与下载差异；本次用 Chromium。
- 未用 v2rayN/Clash/sing-box 扫描图片导入；二维码由 macOS Vision 解码并与
  XLSX 比对。
- `serviceCode` 为空时 PNG 显示 `—`，不阻止导出；面板级设置没有强制校验。
- 历史导入客户端若 AnyTLS 密码仍是旧的 10 位随机串，导出按实际链接显示，
  不会自动改写；只有新建客户端使用新的 UUID 默认值。

## 9. 参考产物与截图

- 参考交付包：`/Users/yuzai/Downloads/LN1127-JP-1-4_list_1127.zip`。
- 定稿样图：`/Users/yuzai/.codex/generated_images/01a21eec-.../exec-...png`。
- 导出弹窗：`../.preview/client-export-zip-modal.png`。
- 单张卡片：`../.preview/client-export-zip-card.png`。
- Numbers 打开 XLSX：`../.preview/client-export-zip-numbers.png`。
- 实测 ZIP 样例留在 `/tmp/sui-qr-e2e/{ref4b,multi,line-vless,line-all,zero,newany1,dup,cn,jp02}.zip`，
  不属于仓库交付物。

## 10. 同日调整：移除二维码预览并修正弹窗对齐

按要求，前端不再显示二维码预览：

- 删除弹窗中的「二维码预览」标题、卡片网格和对应 CSS；保留隐藏的 920px
  `QrcodeVue` 离屏渲染器，ZIP 和 HTML 下载都改为从这里逐张取图。
- 弹窗宽度 1240 → 1440；表格列宽重排为 #52 / 名称 140 / 协议 86 / 入站 120 /
  中转地址 190 / 端口 110 / IP 130 / 凭据 240 / SOCKS 300，总宽 1368，避免
  SOCKS 列被右侧截断。
- 工具栏 `align-items` 从 `flex-end` 改为 `flex-start`；「本次 SOCKS 地址」下方
  的说明文字不再把该块标签顶高，四个块的标签顶部对齐（实测 `top=152` 一致）。
- 「选择协议」的复选框组额外加 `align-self: flex-start`：Ant Design 默认给
  `.ant-checkbox-group` 设了 `align-self: center`，在列向 flex 里会把整组水平
  居中，两个协议时左侧空出约 58px；修复后复选框左边缘与「选择协议」标签一致
  （实测均为 `left=861`）。
- 6 个语言文件删除未使用的 `client.exportPreview`。
- 实测：隔离实例 `LINE-001` 8 行，无「二维码预览」/`.export-qr-grid`；导出
  `no-preview.zip` 为 1 份 XLSX + 8 张 PNG，8 张二维码全部解码成功；前端 193
  测试、`vue-tsc`、构建通过（`assets/c27d9228886a2464.js`）。

## 11. 知识图谱（Understand-Anything）

- 基线 `be42a93`，图谱阶段提交 `d3730c1`；`prepare-incremental.mjs` 判定
  `PARTIAL_UPDATE`，7 个结构化变化文件（3 个新文档、`api-coverage.md`、
  `AGENTS.md`、2 个 Go 测试）。
- 重新分析 4 个批次（batch 1/4/14/17），`merge-batch-graphs.py` 符号校验通过：
  `import_nodes_test.go` 15→16 节点、`setting_bookkeeping_test.go` 3→4 节点，
  3 个新文档各 1 节点。
- 最终 `knowledge-graph.json`：**1,673 节点 / 6,219 边 / 316 文件 / 9 架构层 /
  13 步学习路径**；`meta.json` 指向 `d3730c1`，`analyzedFiles=316`。

## 12. 中转地址历史与备注（管理员地址库）

- **需求**：中转地址不再只是一次性输入框；管理员需要看到用过的地址、为线路写备注，
  并且所有管理员共用一份。
- **数据模型**：面板设置新增 `relayAddresses`（默认 `[]`），JSON 字符串数组
  `[{address, remark, lastUsedAt}]`。地址只存主机名（去协议/端口/方括号），备注
  最多 80 字，`lastUsedAt` 为 Unix 毫秒；最多 100 条，按最近使用排序。
- **前端**：
  - 表格「中转地址」改为 AutoComplete，选项显示 `备注 · 地址`；选中后地址下方
    显示「备注: …」。
  - 工具栏新增「中转地址库（N）」按钮，弹窗支持新增地址+备注、行内改备注、删除、
    查看最近使用时间；关闭/失焦/新增/删除时保存。
  - 点击下载 ZIP 或 HTML 时，把当前可见行的地址合并进历史；已有备注保留，新地址
    备注为空，等待管理员补充。
  - 地址归一化复用 `normalizeSocksHost`/`isValidSocksHost`；`mergeRelayUsage`
    按小写地址去重，重复使用只更新 `lastUsedAt`。
- **后端**：仅 `service/setting.go` 增加默认值 `"relayAddresses": "[]"`；设置页
  原样回传该 JSON 字符串，不需要新表/新接口。
- **修复（同日）**：Ant AutoComplete 在表格单元格里默认按内容收缩，实测只有约
  30px，看起来像空白小框；给组件加 `width: 100%`（含 selector）后恢复为 176px，
  地址完整可见，备注行仍在下方。前端 `8190d1d`。
- **实测**：隔离实例新增 `relay-hk.example.com`（备注「香港中转」）→ 表格下拉
  显示「香港中转 · relay-hk.example.com」，选中后行内显示「备注: 香港中转-A」；
  第二行改为新地址导出后自动出现，备注为空；修改备注后点 X 关闭再打开仍在；
  API `settings.relayAddresses` 回读 `[香港中转-A, 日本中转]`；重启面板后仍存在。
  前端 **202** 测试（新增 `relayAddresses.test.ts` 9 项）、`vue-tsc`、构建通过
  （`assets/c27d9228886a2464.js`）。
- **未覆盖/边界**：未做并发两个管理员同时改库的冲突合并（后保存者覆盖）；
  地址只支持主机名，不支持在历史里同时存端口；未做跨面板导出/导入地址库。

## 13. 导出弹窗布局与操作反馈重构

- **目标**：把弹窗按管理员实际操作顺序重排，减少横向滚动和无效列，长链接只在需要时展开；
  导出逻辑、XLSX 字段、ZIP 结构、PNG 卡片保持不变。
- **布局**：
  - 顶部两行：第一行「导出范围」「协议」，范围精简为 `已选（N）`/`筛选结果（N）`，
    协议显示 `HTTP`/`SOCKS5`；第二行「服务编号」「本次 SOCKS 地址」。
  - 「中转地址库（N）」移到表格上方；SOCKS 提示缩短为「默认使用面板主机名，可覆盖本次导出」。
  - 表格六列：客户端（名称加粗 + 入站标签）、协议、中转地址、中转端口、出站地址、连接信息；
    同一客户端的后续行加浅色上边框。
  - 底部固定：左侧 `{clients} 个客户端 · {rows} 条节点`，右侧「关闭 / 下载 HTML / 下载 ZIP」，
    ZIP 旁注明「含 XLSX 和二维码」；表格区域独立滚动，底部按钮在窄屏也始终可用。
- **连接信息**：
  - 「查看详情」按行展开 UUID/Password、SOCKS链接、最终节点链接；长文本可选中，每项带复制按钮。
  - 「复制 SOCKS」直接复制完整 SOCKS 字符串；无 SOCKS 入口时禁用。
  - 展开区里的最终链接调用同一个 `rowLink()`，修改中转地址/端口后立即变化；SOCKS 链接仍取
    所选 SOCKS 入口的端口，不受行端口影响。
- **实测**：隔离实例两个 mixed 客户端，HTTP+SOCKS5 全选显示 4 行；取消 HTTP 显示 2 行，
  底部计数从 4 变 2；第一行端口 30212→30299 后展开区最终链接立即变 30299，导出
  XLSX 对应行与二维码均为 30299，SOCKS 列仍 30212。1440px 下表格 `scrollWidth=clientWidth=1356`、
  底部按钮可见；390px 下工具栏两行自然换行、表格横向滚动（980/306）、底部按钮仍可点。
  `npm test` 17 文件 / **202** 测试、`vue-tsc`、构建通过（`assets/a846ea87194db32d.js`）。
- **前端提交**：`4951aaf`。截图：`../.preview/client-export-layout-1440.png`。
- **未覆盖/边界**：未逐项测试所有语言的换行长度；未在手机真机验证复制权限；导出逻辑和
  文件格式未改，复用第 6 节的 XLSX/ZIP/PNG 验收。
