# 用户管理「Excel + 二维码 ZIP」功能覆盖表

日期：2026-11-28
任务书：`../s-ui-export-xlsx-qr-zip-prompt.md`
实现：`frontend/src/layouts/modals/ClientNodesExport.vue`、
`frontend/src/utils/{clientExport,xlsx,zip,qrCard}.ts`、
`frontend/src/types/clients.ts`、`service/setting.go`、`service/import_nodes.go`

## 1. 界面与数据覆盖

| 功能点 | 入口/位置 | 实现 | 实测结果 |
|---|---|---|---|
| 复用导出范围 | 弹窗「已选 N 个客户端 / 筛选结果 N 个客户端」 | 读取 `clients` / `filteredClients`，按表格显示顺序展开 | ✅ 已选 4 → 4 行；筛选「NAME」→ 2 行 |
| 复用协议筛选 | 协议复选组 | 行协议取链接 scheme；单协议时末列表头 `链接(VLESS)` | ✅ vless 4 行；混选 8 行且表头「节点链接」 |
| 复用每条线路 | 每行「中转地址/中转端口」 | 每条 local link 一行，不去重 | ✅ 同一入站两条 `addrs` → 2 行、2 张 PNG |
| 行顺序 | 表格 `#` 列 | 客户端显示顺序 × 入站顺序 × addrs 顺序 | ✅ `LINE-001` 为 vless-a/vless-b/mixed-socks/mixed-http/anytls/vmess/ss/ss-2022 |
| IP 列 | 表格「IP」、XLSX B 列 | `outboundAddresses`；`ok` 显示地址，其余显示状态 | ✅ 4 个客户端显示 43.230.55.68 / 45.115.32.47 / 43.231.190.193 / 45.115.32.148；无绑定显示「直连」 |
| UUID/Password | 表格、XLSX D 列 | 从最终链接反解（VLESS/TUIC UUID、VMess id、SS 2022 组合密码等） | ✅ VLESS/VMess UUID、AnyTLS 自定义/UUID、SS 普通/2022 均与链接一致 |
| 节点链接 | 表格行、XLSX E 列、二维码 | 与表格/导出同一 `rowLink()` | ✅ 4 张 PNG 解码值逐字等于 XLSX E 列 |
| 服务编号 | 第二行输入、设置页 | `serviceCode` 面板设置；失焦/导出时保存 | ✅ JP-01 复用；改 JP-02 后设置 API 与 PNG 页脚同步 |
| 弹窗布局 | 顶部两行 + 底部固定 | 第一行范围/协议，第二行服务编号/SOCKS 地址；地址库移到表格上方 | ✅ 1440px 两行不换行、底部按钮可见；390px 工具栏换行、表格横向滚动、底部按钮可操作 |
| 连接信息 | 表格第六列 | 「查看详情」展开 UUID/Password、SOCKS链接、最终节点链接；「复制 SOCKS」 | ✅ 改端口 30299 后展开区最终链接立即变 30299，SOCKS 仍 30212；复制到剪贴板 |
| 导出计数 | 底部左侧 | `{clients} 个客户端 · {rows} 条节点`，按范围和协议实时计算 | ✅ 2 客户端 4 行；取消 HTTP 后 2 行/2 客户端 |
| 中转地址历史 | 表格「中转地址」 | AutoComplete 读取面板 `relayAddresses`；导出时自动记录 | ✅ 新增/导出后出现在下一条同地址行；最多 100 条 |
| 中转地址备注 | 表格地址下方、下拉选项 | 备注存 `relayAddresses[].remark`，选项显示 `备注 · 地址` | ✅ 选中 `香港中转 · relay-hk.example.com` 后行内显示「备注: 香港中转-A」 |
| 中转地址库管理 | 工具栏「中转地址库」 | 管理员弹窗：新增、改备注、删除、最近使用时间 | ✅ 重启/重新打开后仍在；所有管理员共享 |
| 导出表格 | 弹窗表格 | 名称/协议/入站/地址/端口/IP/凭据/SOCKS | ✅ 截图 `../.preview/client-export-zip-modal.png` |
| 二维码预览 | 弹窗卡片 | **已按要求移除**；ZIP/HTML 仍逐张离屏生成 | ✅ 弹窗无「二维码预览」，8 行仍导出 8 张可解码 PNG |

## 2. SOCKS 入口覆盖

| 场景 | 数据 | 预期 | 实测 |
|---|---|---|---|
| 默认面板地址 | 仅选 4 个 LN 客户端 | `127.0.0.1:31768:名称:demoPass` | ✅ |
| 面板域名优先 | `webDomain=https://panel.example.com:2095/app/` | 默认 `panel.example.com` | ✅ |
| 批量自定义域名 | 输入 `relay.example.com` | 所有行统一 `relay.example.com:30212:…` | ✅ |
| 批量自定义 IPv6 | 输入 `2001:db8::10` | `[2001:db8::10]:31779:…` | ✅ |
| 自定义地址带协议/端口/路径 | `https://[2001:db8::10]:2095/app/` | 规范化为 `2001:db8::10` | ✅（归一化逻辑 + 单测） |
| 零个入口 | 只绑定 vless 的 `ZERO-SOCKS` | 表格 SOCKS 留空，XLSX C 列空字符串，仍导出 1 行 1 图 | ✅ |
| 一个入口 | 4 个 LN 客户端只绑 `socks-hk` | 自动选中，无选择器 | ✅ |
| 多个入口/多端口 | `MULTI-SOCKS` 绑 `socks-hk` + `socks-two`（两个端口） | 选择器 3 项：`socks-hk·31768`、`socks-two·31769`、`socks-two·31779` | ✅ |
| 按客户端选择 | 选 `socks-two·31779` | 该客户端所有行 SOCKS 值改用 31779 | ✅ |
| SOCKS 与主节点端口独立 | 同上 | SOCKS 31779，VLESS 链接/PNG 端口 30206 | ✅ |
| 非法地址 | `bad host` | 输入框标红、按钮禁用 | ✅ |

## 3. 凭据覆盖

| 协议/场景 | 实测凭据 | 结果 |
|---|---|---|
| VLESS | `b831381d-…`，UUID 来自 client config | ✅ 表格、XLSX、QR 一致 |
| VMess | 同一 UUID，vmess base64 JSON 的 `id` | ✅ |
| AnyTLS 自定义密码 | `custom-anytls-password` | ✅ |
| AnyTLS 新建默认 | 手工新增 `ANY-NEW-001` → `ea116844-a9f9-415c-9618-4e5f7c99f460` | ✅ 标准 UUID、与 VLESS/VMess 不同 |
| AnyTLS 批量导入默认 | `IMPUUID-001`（socks 导入）的 `config.anytls.password` | ✅ `ccb25828-95fd-4980-ab34-810c8d8b3be9` |
| Shadowsocks 普通 | `aes-256-gcm` + `ssClassicPass` | ✅ 链接与 D 列一致 |
| Shadowsocks 2022 | `2022-blake3-aes-128-gcm`，`入站PSK:客户端PSK` | ✅ `TAxIxRAphhNlBXiYYlumiQ==:jPMxeOMkTEqmQqkKx4fMFE==` |
| 重复导出 | 同一 AnyTLS 客户端连续导出 2 次 | ✅ 两次 XLSX/二维码一致；API 回读 `config.anytls` 未变 |

## 4. PNG / ZIP 覆盖

| 检查项 | 结果 |
|---|---|
| 一张图一行 | ✅ 4 行 → 4 PNG；8 行 → 8 PNG |
| PNG 尺寸/配色 | ✅ 1440×1720（2×）；头部 `#00361E`、名称 `#FF4345`、页脚 `#C2E2C1` |
| 页脚服务编号/端口 | ✅ `JP-01` / `30206`；SOCKS 行 `31768`；AnyTLS `30208` |
| 二维码白边 | ✅ 4 模块白边，Vision 解码全部成功 |
| 中文名称 | ✅ `中文客户-测试` 渲染正常，文件名 UTF-8 |
| 文件名清理 | ✅ `NAME/TEST` 与 `NAME:TEST` → `NAME_TEST.png`、`NAME_TEST-vless.png` |
| 唯一性 | ✅ 同名同协议同线路 → `-vless`、`-vless-<入站>`、序号 |
| ZIP 根目录 | ✅ 一个 `s-ui-nodes-2026-11-28.xlsx` + `二维码/` |
| 解压兼容 | ✅ Python `zipfile`、Finder/Numbers 场景；⚠ macOS Info-ZIP `unzip` 6.0 不识别 UTF-8 标记 |

## 5. XLSX 覆盖

| 检查项 | 结果 |
|---|---|
| 表格软件打开 | ✅ Numbers 直接打开，中文表头/4 行正常显示（截图 `../.preview/client-export-zip-numbers.png`） |
| 中文列宽 | ✅ 7 字中文名称列宽 15；`openpyxl` 读取 A15/B16/C40/D38/E110 |
| 单协议表头 | ✅ `链接(VLESS)`、`链接(ANYTLS)` |
| 多协议表头 | ✅ `节点链接` |
| 全部文本 | ✅ `inlineStr` + `numFmtId=49`，前导零 UUID 原样保留 |
| SOCKS 完整值 | ✅ 单单元格 38 字符完整存储；可整格复制 |
| 长链接 | ✅ 完整存储；列宽 110 仅限制显示 |
| 冻结/筛选 | ✅ 首行冻结、A1:E rows 自动筛选 |

## 6. 回归与构建

| 项目 | 结果 |
|---|---|
| `go test ./... -count=1` | ✅ 全部通过 |
| `go vet ./service ./api` | ✅ 无输出 |
| 前端 `npm test` | ✅ 16 文件 / **193** 测试 |
| `npx vue-tsc --noEmit` | ✅ |
| `npm run build` | ✅ 产物 `assets/a846ea87194db32d.js`、`assets/550eb2fb196f514e.css` |
| `go build -tags "$(tags_for test)"` | ✅ 134 MB 本机测试产物 |
| 新单测 | ✅ `clientExport.test.ts` 18 项、AnyTLS 前端 2 项、AnyTLS 导入 1 项、serviceCode 1 项 |

## 7. 未覆盖/边界

- 未在 Windows Excel / WPS 中逐格检查；用 Numbers 打开和 `openpyxl` 读取验证。
- macOS Info-ZIP `unzip` 6.0 不支持 ZIP 的 UTF-8 文件名标记；这是工具限制，不是
  包结构错误。Finder、Python、7-Zip 正常。
- 未在 386 架构运行本功能；实现是纯前端 + 两个后端常量/默认值。
- 未做 1000 行级别的长时间导出压测；二维码逐张顺序渲染，内存只保留一张
  1440×1720 画布和一张隐藏 1840×1840 二维码画布。
- 未测 Safari 的 Canvas/Blob 下载差异；当前验收使用 Chromium。
- 未在真实客户端（v2rayN/Clash/sing-box）中扫描 PNG 导入；二维码内容由
  Vision 解码并与 XLSX 比对。
