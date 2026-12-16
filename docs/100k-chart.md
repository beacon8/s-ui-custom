# 07 客户历史图表区分稳定 ID 与旧名称记录

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-chart`
- 分支：`beacon8/sui100k-chart`
- 起点：`19809a1ec03b5ade7685b90e060b3642cc8ecec6`（会话只读 UI 已交付提交）
- 前端首提交：`9e63b71a9e563814d05dad2aea0a74372fc02581`
- 本次续作：从 `9e63b71` 起做真实 SQLite/PG17 读写桥接验证并修正口径文案；未合入任何其他分支或提交。

## 范围与文件

只改图表入口、图表弹窗、独立图表测试、`stats` 文案键和本记录；未改会话、`Clients.ui.test.ts`、全局 store、后端正式树、依赖或 `GET api/stats` / `StatsResponse`。

- `frontend/src/views/Clients.vue`：图表入口与本地状态（`showStats(row)`），新增 `displayName` 传递；校验客户 ID 为正安全整数后才作为规范十进制字符串。
- `frontend/src/layouts/modals/Stats.vue`：客户图表的作用域选择、记录口径提示、请求目标、代次防护与自动刷新边界。
- `frontend/src/layouts/modals/Stats.client.test.ts`：图表弹窗定向组件与请求参数测试。
- `frontend/src/views/Clients.chart.test.ts`：客户页图表入口按行传递稳定 ID 与展示名称的定向测试。
- `frontend/src/locales/{en,zhcn,zhtw}.ts`：仅 `stats` 下新增图表作用域与客户 ID 提示键；其余语言沿用英文回退。
- `docs/100k-chart.md`：本记录。

## 行为口径

- **客户入口**：有规范正十进制客户 ID 时，向 `Stats` 传 `resource="client"`、`tag=规范正十进制客户 ID`、`displayName=客户名`，默认只读 `resource=client&tag=<ID>`。缺失或非法 ID 时不伪造稳定身份，改以 `resource="user"`、`tag=名字` 和展示名称进入缺少 ID 的旧按名入口。
- **两个口径分开**：`Stats` 在客户上下文显示“按客户 ID / 旧按名记录”现有单选按钮式切换与简要口径说明。按 ID 历史只包含已按稳定 ID 写入的 `resource=client` 行，改名不改变请求 tag；旧历史 `resource=user&tag=当前名字` 只在用户明确切换到旧作用域时读取，页面说明其按名字保存、可能包含同名其他身份，且不并入当前 ID 的历史。
- **当前生产写入边界**：后端 `TrafficAccounting.Settle` 已按规范十进制 ID 写 `resource=client`（见归档 `78c3cba` 的 `buildTrafficHistoryRows`）；**当前生产 `StatsService.SaveStats` 仍按名称写旧口径，尚未切换消费者**。页面提示明确“仅显示按客户 ID 写入的历史……仍按名字写入的记录不在此处”，不向用户暗示稳定 ID 页已经记录所有新流量。
- **禁止自动与混合**：打开客户图表时只自动请求 ID 作用域；缺少 ID 时不自动发任何 `api/stats` 请求，需明确选择旧按名记录。ID 请求空数据、失败或同名场景不自动改按名字取数；不合并、不静默累加两个作用域的总量或曲线；切换、刷新、关闭、卸载均递增请求序号并清空当前图表与总量，迟到旧响应丢弃，避免跨作用域或跨人显示。
- **刷新与时间窗**：手动刷新、自动刷新只重读当前选中的作用域；自动刷新仅在预设时间窗、当前存在明确作用域且弹窗可见时运行，关闭或无效作用域停止。既有时间窗单选、预设与自定义范围、统计响应处理保留。
- **非客户兼容**：`inbound`/`outbound`/`endpoint` 及不带 `displayName` 的旧直接调用保持原 `resource/tag` 行为，不显示客户作用域控件或说明。在线状态与计费逻辑未改动。

## 定向验证（前端夹具）

环境：本树 `frontend/node_modules`（独立副本）、`en` 界面语言、axios adapter 级测试传输层夹具。

```bash
cd frontend
./node_modules/.bin/vitest run src/layouts/modals/Stats.client.test.ts \
  src/views/Clients.chart.test.ts src/locales/i18n.test.ts
# PASS：3 文件 / 11 用例

./node_modules/.bin/vitest run src/views/Clients.ui.test.ts
# PASS：1 文件 / 6 用例（未修改该文件）

./node_modules/.bin/eslint \
  src/views/Clients.vue src/layouts/modals/Stats.vue \
  src/layouts/modals/Stats.client.test.ts src/views/Clients.chart.test.ts \
  src/locales/en.ts src/locales/zhcn.ts src/locales/zhtw.ts
# exit 0，0 error；仅保留 Clients.vue 原有样式 warning

./node_modules/.bin/vue-tsc --noEmit
# exit 0

git diff --check
# exit 0
```

覆盖场景：同一展示名不同稳定 ID 分别请求；改名后 ID 作用域不变、旧按名仅在明确选择后按新名字读取；两种历史独立且切换不求和；旧作用域迟到响应不覆盖新作用域；手动与自动刷新仅读当前作用域并在关闭后停止；失败或空历史不回退按名；缺 ID 与非法/前导零 tag 不冒充稳定身份；非客户资源、旧直接调用、预设与自定义时间窗兼容。

## 双库真实读写桥接（SQLite + 私有 socket PG17）

后端按 `78c3cba6218b0786ac4a21dec6c17e6c7aa6733a` 用 `git archive` 解到本树忽略目录 `tmp/chart-bridge/backend`，临时桥接只在该归档内新增种子/服务测试文件，不改正式后端树。种子经真实 `TrafficAccounting.Settle`（spool 写盘、事务结算、生产 `buildTrafficHistoryRows`）写入稳定 ID 历史，并写入旧 `resource=user` 按名历史；随后启动真实 gin 路由与真实鉴权：cookie `/api/login` + `checkLogin`，以及 `Token` header + `checkToken`（生产 `/apiv2/stats`，并临时将同一 APIv2 处理器挂到 `/api` 以便本树 `Stats.vue` 以固定相对路径 `api/stats` 走真实 token 请求）。

本树真实 `Stats.vue` 不安装 testTransport/adapter 夹具，使用真实 axios Node HTTP adapter 请求随机回环端口；`LineChart`/`DatePick` 仅作渲染占位，解析、状态、总量和图表数据均来自真实 `Stats.vue` 代码与真实 HTTP JSON。结果：

```text
SQLite:  TestChartBridgeServer PASS (2.58s); frontend bridge 1 file / 8 tests passed
Postgres: TestChartBridgeServer PASS (2.31s); frontend bridge 8 passed
```

SQLite 与 PG17 各自执行同一组 8 个桥接用例，全部通过：

1. 真实 cookie 鉴权读取改名后的客户 ID：稀疏 7 桶数据 `[10,12,null,7,null,null,null]` / `[20,14,null,8,null,null,null]`，总量 29/42，旧按名作用域仅 3/4，不合并。
2. 旧名称 `stable-old` 的按名历史仅 9001/9002，与改名后 ID 的 29/42 分离。
3. 同名不同 ID 分别仅 3/4 与 4/5，不求和。
4. 删除后同名重建：旧 ID 保留 1/2；新 ID 5/9；按名旧历史 9003+1 / 9004+1，不混入新 ID。
5. 未知 ID 空数据返回全空桶，页面不显示同名旧按名的 3/4 或当前 ID 的 29/42，不回退按名。
6. 非客户 `inbound/in` 真实读取 4/5 与 3/3 桶，总量 7/8，兼容。
7. 真实 `Token` 鉴权下 `Stats.vue` 读取同组稀疏 ID 数据。
8. 未登录 cookie `/api/stats` 与错误 token `/apiv2/stats` 均真实返回 401 `Invalid login` / `invalid token`；有效 token 返回 200 且序列化 stats 键为 `0/1/3`。

证据归档（本树忽略目录）：`tmp/chart-bridge/evidence/`，包含两库 bridge 前后端日志、运行时夹具、PG17 仅私有 socket 证明（`listen_addresses=''`、`unix_socket_directories=.../tmp/pgs`）、SQLite/PG 实际 `stats` 分组行与校验和清单。SQLite 文件与 PG17 私有集群均在验证后清理；未启动 2095、未访问外网或现场库。

## 未验证范围与待联调依赖

- 真实浏览器/Canvas 渲染和手工视觉未验；本次为真实后端 HTTP + 真实 `Stats.vue` 组件解析，不是浏览器 E2E。
- 当前生产 `SaveStats` 仍按名写，生产消费者未切换；真实生产周期下的长期数据、完整备份还原、持续并发与容量不在本轮。
- 其他语言未逐一翻译（依赖英文回退）；未跑全仓测试或 Vite 发行构建；未改后端正式树、store、会话或计费消费者。
- 新口径 `resource=client` 需继续依赖历史后端稳定 ID 写入、旧按名写入保留及两口径权限（本次已通过 78c3cba 双库桥接验证）；正式集成仍按规划授权单独合入。

## 回退

前端首提交 `9e63b71` 及本次文案/文档修正可独立撤销，无数据库、schema 或外部契约变更；不影响主树、main 或其他工作树。
