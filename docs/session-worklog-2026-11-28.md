# 2026-11-28 用户管理功能迭代工作记录

## 1. 范围

本日围绕「用户管理」完成以下改动：

1. 原「落地 IP」改为「出站地址」：不再探测，直接显示用户路由绑定的出站
   `server` 地址。
2. 列顺序、列宽、创建/到期合并列、描述列恢复并固定在最后。
3. 工具栏左对齐、用户搜索、多选批量删除、页脚分页优化。
4. 删除客户端时联动清理对应的 `auth_user` 路由、出站和订阅成员。
5. 修复手动命名出站（`socks-s28`）未被清理的问题，并清理现场残留。

## 2. 提交

- 前端子模块：
  - `e836a6f` style: keep description as the last client column
  - `1a0449c` feat: show configured outbound server address in client list
  - `9dc6c8b` feat: search clients and batch delete with selection
- 主仓库：
  - `472811b` / `113dffc` 列顺序/日期列/描述列
  - `07b0569` / `62dbbbf` 默认只读缓存（后废弃）
  - `1a0449c` / `8b3c604` 出站地址替换落地 IP 探测
  - `7ef87c4` 出站地址文档
  - `b7d7df8` 删除客户端联动清理
  - `0a6b935` 大批量删除按 400 个 ID 分块
  - `784b249` 支持任意出站 tag 清理
  - `ff39b6e` 订阅成员/空组清理
  - `ea1d6ef` / `0e17f14` 相关文档修正

## 3. 最终行为

### 3.1 出站地址

- 列名「出站地址」，宽度 190px。
- 通过当前生效 `route.rules`/`route.final` 找用户的出站 tag，再读该出站
  `server`/`server_port`/`type`。
- 页面打开即显示，不拨号、不缓存、不轮询、无「检测中/未检测」。
- 状态：`ok`、`direct`、`multi`（selector/urltest）、`none`（无 server 字段）、
  `split`、`unbound`。
- 链式代理显示该出站自己的 `server`；域名原样显示；selector/urltest 不展开成员。
- API：`GET /api/outboundAddresses`、`/apiv2/outboundAddresses`，
  参数 `users` JSON 数组。

### 3.2 列与页脚

- 顺序：启用 → 名称 → 组 → 入站管理 → 出站地址 → 创建时间/到期时间 → 在线 →
  连接数 → IP 数 → 流量 → 实时网速 → 操作 → 最后在线 → 描述。
- 创建/到期一列上下两个标签，`YYYY-MM-DD HH:mm:ss`；到期 0 显示「无限」。
- 速度 `↓ 下行 / ↑ 上行`；描述恢复在最后一列。
- 工具栏全部靠左；搜索按名称/组/描述/备注过滤。
- 多选列 + 批量删除(n) + 确认弹窗；页脚显示总数/筛选数/已选数，分页有
  快速跳页和每页条数。
- 1920px 下含 32px 多选列总宽 1680px，无横向滚动。

### 3.3 删除联动

- 单条 `del` 与批量 `delbulk` 共用 `ClientService.DeleteClients`。
- 删除客户端后：
  - 删除顶层、简单、`auth_user` 全部属于本次删除的路由（任意出站 tag，
    不要求 `out-<name>`）；
  - 删除这些路由引用、且不再被其它规则或 `route.final` 引用的出站；
  - `direct`/`block` 内置出站、共享规则/出站、final 出站保留；
  - 删除个人订阅成员；组内无成员时删除组订阅，共享组保留；
  - 清理入站客户端绑定；路由/出站有变化时事务提交后异步重启核心；
  - 响应带 `clients/inbounds/outbounds/config`，前端立即刷新。
- 大批量删除按 400 个 ID 分块，避免 SQLite 绑定变量上限。

## 4. 验证

- `go test ./... -count=1`：全部通过。
- 前端 `npm test`：12 文件 / 159 测试通过；`vue-tsc --noEmit`、`npm run build`
  通过。
- 隔离实例：
  - `socks-s28` 配置 `1.1.1.1:80`，用户绑定后 API 返回
    `{status:"ok",address:"1.1.1.1",port:80,type:"socks"}`，页面直接显示。
  - 两个导入用户搜索/全选/批量删除后：客户端 0 行，出站只剩 `direct`，路由只剩
    `sniff`/`hijack-dns`，核心仍在 22100 监听。
  - 15 个客户端时页脚 `共 15 条`、分页 `1-10 / 15`，表宽 1680px。
- 现场修复：用户手动删除 `WdkM3DF6` 后，旧实现因出站名为 `socks-s28` 未清理；
  已通过面板 API 删除残留路由/出站，2095 出站只剩 `direct`、路由只剩
  `sniff`/`hijack-dns`。

## 5. 当前运行状态

- 本机 2095：PID `63077`，前端产物 `assets/91f0a974162ecb71.js`。
- 数据库客户端 0，出站 `direct`，路由 `sniff`/`hijack-dns`。

## 6. 边界与后续

- 只删除顶层、简单 `auth_user` 路由；逻辑/反选规则不自动删，避免影响其他用户。
- 共享出站、共享订阅组、`route.final` 保留。
- 出站地址是配置的服务器地址，不保证等于外部服务看到的真实公网出口。
- 未在 386 运行本日功能；未做真实公网出口探测（已按需求移除）。

## 7. 追加调整（同日）

- 「添加入站」弹窗的类型下拉改为固定顺序：
  `VLESS → ANYTLS → VMess → Shadowsocks → Mixed → SOCKS → HTTP → Trojan →
  Hysteria2 → TUIC → Hysteria → Naive → ShadowTLS → Snell → Direct → Tun →
  Redirect → TProxy → Cloudflared`。
- 仅新增 `Inbound.vue` 的 `inTypeOrder` 并替换下拉 options 生成方式；协议组件、
  `InTypes` 常量、保存/校验逻辑均未改。
- 实测：下拉 19 个类型全部存在且顺序正确；选择 VLESS 后正确显示传输、TLS、
  用户管理、多路复用等 VLESS 字段；`npm test` 159/159、`vue-tsc`、构建通过；
  2095 已重启加载 `assets/12a27f38bacf223b.js`。

## 8. 用户名称单元格操作按钮（同日）

- 将「二维码」和「复制个人订阅链接」从「操作」列移到「名称」单元格，紧跟
  用户名，顺序为 `名称 → 二维码 → 复制个人链接`。
- 沿用原图标、tooltip、`aria-label`、`showQrCode(record.id)` 和
  `copyClientSubscription(record.id)`；「出站地址」旁的复制 IP 按钮未动。
- 名称列加宽到 200px，完整显示 `LONG-NAME-001` 等名称；两个 24px 按钮固定完整
  可点。为保持 1920px 表格 1680px，重排：组 100、出站地址 169、流量 125、
  实时网速 190、操作 100、描述 105。
- 实测：US-001 点击二维码发出 `GET api/clients?id=1`；US-002 点击复制发出
  `POST api/enableClientSubscription` body `clientId=2`；操作列只剩编辑/删除/
  流量图表，无重复二维码/复制按钮；长名称 `LONG-NAME-001` 显示省略号，按钮
  宽度 24+24px。

## 9. 路由「匹配条件」显示标签名（同日）

- 原表格只显示条件数量（0/1/2），无法看出规则实际匹配什么。新增
  `utils/ruleSummary.ts`，按规则编辑器的同一套名称输出条件摘要：
  - `auth_user` → `用户管理: LONG-NAME-001`
  - `protocol` → `协议: dns`
  - `domain_suffix` → `域名后缀: example.com`
  - 逻辑规则 → `OR: 协议: dns + 域名后缀: example.org`
  - 无条件 → `尚未添加匹配条件`
- 判断条件值支持数组/数字/布尔；`action`/`outbound`/`type`/`mode` 等动作字段
  不参与摘要。空数组只显示标签，不显示空值。
- 表格「匹配条件」列宽 320px，超过 320px 省略并保留完整 tooltip；不改变规则
  编辑、保存和核心配置。
- 验证：临时实例 5 条规则分别显示简单/逻辑条件；`协议: dns`、`用户管理:
  LONG-NAME-001`、`域名后缀: example.com`、`OR: ...` 均正确；新增 4 个
  `ruleSummary` 单测，前端 14 文件 / **169** 测试、`vue-tsc`、构建通过。

## 10. 用户管理「入站管理」列显示入站标签（同日）

- 原列显示客户端绑定的入站数量（0/1/2），无法直接看出是哪个入站。
- 改为按 `record.inbounds` 映射 `Data().inbounds` 的 `tag`，直接显示实际标签：
  - `vless-50757`
  - `socks-hk`
  - 多个入站用 `, ` 连接；无绑定显示 `-`；已被删除的 id 回退为 `#<id>`。
- 列宽 92→120px；超长文本 104px 省略，悬停 tooltip 逐行显示全部标签。为保持
  1920px 表宽 1680px，出站地址 169→160、实时网速 190→181、描述 105→95。
- 实测：US-001 显示 `vless-50757`，HK-001 显示 `socks-hk`，列宽 120px，
  表格 `scrollWidth = clientWidth = 1680`；前端 169 测试、`vue-tsc`、构建通过。

## 11. 侧边栏「路由列表」移到「出站管理」下方（同日）

- 仅改前端 `Drawer.vue` 菜单顺序：主页 → 入站管理 → 用户管理 → 出站管理 →
  **路由列表** → 节点管理 → 服务管理 → TLS 设置 → 基础信息 → DNS → 管理员 →
  设置。
- 路由、图标、路径和权限均未改；菜单实际 DOM 顺序已验证与上述一致；
  169 测试、`vue-tsc`、构建通过。

## 12. 入站编辑「节点导出地址」与客户端连接预览（同日）

- **备份**：主仓库分支/标签 `backup/before-inbound-export-20261128-1825`、
  `backup-before-inbound-export-20261128-1825`；前端同名分支/标签；bundle
  `backups/s-ui-before-inbound-export-20261128-1825.bundle`、
  `backups/s-ui-frontend-before-inbound-export-20261128-1825.bundle`、
  `backups/s-ui-custom-before-inbound-export-20261128-1825.bundle`；数据库
  `backups/s-ui-db-before-inbound-export-20261128-1825.db`。bundle verify 通过。
- **改动（仅前端）**：
  1. `Inbound.vue` 的原「多域名」卡改为「节点导出地址」，增加说明；每行保留
     `AddrVue` 的地址/端口/备注/TLS（`inbound.addrs` 原结构），导出地址和端口
     写入 `addrs[].server` / `addrs[].server_port`；`listen` / `listen_port` 完全
     独立、未改。
  2. 实时「客户端连接预览」按填写顺序显示 `地址:端口`；IPv6 自动加方括号；
     地址空、端口非 1–65535 时行内标红，预览显示 `—`，保存按钮禁用。
  3. 删除全部线路后显示默认提示，文案包含当前监听端口，并说明默认主机名取自
     订阅请求；仍可保存，后端 `LinkGenerator` 继续按无 addrs 的默认逻辑导出。
  4. `Addr.vue` 增加错误状态和行内错误文本；六个语言文件新增导出文案。
- **验收（隔离实例）**：创建 `relay-test` SOCKS，`listen 0.0.0.0:35030`
  （35028 被当前 2095 实例占用，使用等价的 35030 验收），绑定 `tester-001`。
  - 添加 `relay.example.com:45001`、`203.0.113.20:46002`：保存前预览
    `1.relay.example.com:45001`、`2.203.0.113.20:46002`；保存后
    `api/inbounds?id=1` 的 addrs 逐条一致，`listen_port` 仍 35030。
  - 客户端本地链接：
    `socks5://tester-001:…@relay.example.com:45001#relay-test`、
    `socks5://tester-001:…@203.0.113.20:46002#relay-test`，与预览逐条一致。
  - IPv6 `2001:db8::10` → `[2001:db8::10]:45001`。
  - 空地址/端口 70000：行内「请填写导出地址」「端口必须在 1–65535 之间」，
    预览 `—`，保存按钮 disabled。
  - 删除全部线路：提示「使用默认导出地址：主机名取自订阅请求，端口为当前入站
    监听端口 35030。」；保存后 addrs 为 []，客户端链接恢复
    `socks5://tester-001:…@127.0.0.1:35030#relay-test`，监听端口仍 35030。
  - `npm test` 14 文件 / **169** 测试、`vue-tsc`、构建通过。

## 13. 用户管理批量导出节点（协议 / 中转地址 / 落地 IP / 二维码）

- **备份**：主仓库与前端分支/标签 `backup/before-node-export-20261128-2010`、
  `backup-before-node-export-20261128-2010`；bundle
  `backups/s-ui-before-node-export-20261128-2010.bundle`、
  `backups/s-ui-frontend-before-node-export-20261128-2010.bundle`、
  `backups/s-ui-custom-before-node-export-20261128-2010.bundle`；数据库
  `backups/s-ui-db-before-node-export-20261128-2010.db`。
- **入口**：用户管理工具栏「导出节点 (N)」；弹窗支持「已选客户端 / 筛选结果」
  两种范围，筛选范围沿用当前分组/搜索，因此按分组或搜索后可直接批量导出。
- **数据来源**：`api/clients?id=...` 取完整客户端 links，按本地链接去重为
  `客户端 + 入站标签 + 协议`；协议来自链接 scheme，mixed 入站会同时出现
  socks5/http。每个链接的默认中转地址/端口来自当前链接，随后可逐行改。
- **协议选择**：勾选协议集合，取消协议立即减少预览行和二维码；只有有效行可下载。
- **中转地址**：每行独立「中转地址 / 中转端口」；校验非空、1–65535，错误阻止
  下载。链接按协议重写：普通 URL 设置 host/port，VMess 解码 JSON 后改 add/port，
  IPv6 自动加方括号；不修改服务端配置。
- **落地 IP**：调用现有 `api/outboundAddresses`，每行显示落地 IP 和出站 tag
  （例如 `1.1.1.1` / `out-ALL-001`），与用户管理「出站地址」一致。
- **二维码**：每个节点一个二维码，卡片顶部显示客户端名字/标签，下方显示编号、
  协议、地址:端口、入站标签和落地 IP。下载为自包含 HTML（4 个二维码内嵌为
  data URL），可打印或分发。
- **验收**：隔离实例 `ALL-001` 绑定 `socks-a:22100`、`http-a:22101`、
  `mixed-a:22102`，导出弹窗显示 4 行（socks5/http 各两条），默认中转分别为
  22100/22101/22102，落地 IP 均为 `1.1.1.1`，出站 `out-ALL-001`；自定义
  `relay.example.com:45001`、`203.0.113.20:46002` 后预览/下载 HTML 均一致；
  4 个二维码顶部均为 `ALL-001`；取消 http 后仅剩 2 条 socks5；清空中转地址
  显示「请填写中转地址」且下载按钮禁用。下载 HTML 约 45 KB，含 4 个 base64
  二维码和四条自定义地址。`npm test` 15 文件 / **173** 测试、`vue-tsc`、构建
  通过。
