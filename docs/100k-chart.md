# 07 客户历史图表区分稳定 ID 与旧名称记录

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-chart`
- 分支：`beacon8/sui100k-chart`
- 起点：`19809a1ec03b5ade7685b90e060b3642cc8ecec6`（会话只读 UI 已交付提交）
- 交付性质：仅前端候选。历史后端稳定 ID 写入、权限与真实读写联测通过前不合入。

## 范围与文件

只改图表入口、图表弹窗、独立图表测试、`stats` 文案键和本记录；未改会话、`Clients.ui.test.ts`、全局 store、后端、依赖或 `GET api/stats` / `StatsResponse`。

- `frontend/src/views/Clients.vue`：图表入口与本地状态（`showStats(row)`），新增 `displayName` 传递；校验客户 ID 为正安全整数后才作为规范十进制字符串。
- `frontend/src/layouts/modals/Stats.vue`：客户图表的作用域选择、记录口径提示、请求目标、代次防护与自动刷新边界。
- `frontend/src/layouts/modals/Stats.client.test.ts`：图表弹窗定向组件与请求参数测试。
- `frontend/src/views/Clients.chart.test.ts`：客户页图表入口按行传递稳定 ID 与展示名称的定向测试。
- `frontend/src/locales/{en,zhcn,zhtw}.ts`：仅 `stats` 下新增图表作用域与客户 ID 提示键；其余语言沿用英文回退。
- `docs/100k-chart.md`：本记录。

## 行为口径

- **客户入口**：有规范正十进制客户 ID 时，向 `Stats` 传 `resource="client"`、`tag=规范正十进制客户 ID`、`displayName=客户名`，默认只读 `resource=client&tag=<ID>`。缺失或非法 ID 时不伪造稳定身份，改以 `resource="user"`、`tag=名字` 和展示名称进入缺少 ID 的旧按名入口。
- **两个口径分开**：`Stats` 在客户上下文显示“按客户 ID / 旧按名记录”现有单选按钮式切换与简要口径说明。按 ID 历史归属当前客户，改名不改变请求 tag；旧历史 `resource=user&tag=当前名字` 只在用户明确切换到旧作用域时读取，页面说明其按名字保存、可能包含同名其他身份，且不并入当前 ID 的历史。
- **禁止自动与混合**：打开客户图表时只自动请求 ID 作用域；缺少 ID 时不自动发任何 `api/stats` 请求，需明确选择旧按名记录。ID 请求空数据、失败或同名场景不自动改按名字取数；不合并、不静默累加两个作用域的总量或曲线；切换、刷新、关闭、卸载均递增请求序号并清空当前图表与总量，迟到旧响应丢弃，避免跨作用域或跨人显示。
- **刷新与时间窗**：手动刷新、自动刷新只重读当前选中的作用域；自动刷新仅在预设时间窗、当前存在明确作用域且弹窗可见时运行，关闭或无效作用域停止。既有时间窗单选、预设与自定义范围、统计响应处理保留。
- **非客户兼容**：`inbound`/`outbound`/`endpoint` 及不带 `displayName` 的旧直接调用保持原 `resource/tag` 行为，不显示客户作用域控件或说明。在线状态与计费逻辑未改动。

## 定向验证

环境：本树 `frontend/node_modules`（从 `sui100k-integration` 只读复制的独立副本）、`en` 界面语言、axios adapter 级测试传输层夹具，无真实网络或数据库。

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

## 未验证范围与待联调依赖

- 当前树没有 07 稳定客户 ID 历史后端与真实权限联测，测试只证明前端组件、请求参数、代次处理与界面口径；未验证真实 SQLite/PG 历史读写、改名/同名重建数据、双库权限、401/403 与响应时延。
- 后端需按约定把受管客户历史写成 `resource=client`、`tag=规范正十进制客户 ID`，并保留旧 `resource=user` 按名写入及按原权限读取；权限必须对两种作用域分别生效。真实读写联调前不合入。
- 未做真实浏览器/视觉验收、其他语言翻译（依赖英文回退）、全仓测试或 Vite 发行构建；未改后端、store、会话或计费消费者。

## 回退

本候选为单一文件集提交，无数据库、schema 或外部契约变更；回退时撤销该提交并恢复起点 `19809a1ec03b5ade7685b90e060b3642cc8ecec6` 即可，不影响主树、main 或其他工作树。
