# 04 客户批量编辑接入出口换绑预检与确认

- 工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-chart`
- 分支：`beacon8/sui100k-chart`
- 起点：`fcdfeea7d27b7787e075c9315f8003c3b4c3a22f`
- 交付状态：前端候选，仅接入共用 `POST api/clients/batch` 契约，未合入其他分支/正式树。

## 修改文件

- `frontend/src/layouts/modals/ClientEditBulk.vue`：新增 `rebind_outbounds` 批量模式、映射输入/预检/确认状态、目标对应校验、请求代次与双阶段键处理；保留原批量动作与目标选择。
- `frontend/src/layouts/modals/ClientRebind.vue`：独立换绑映射面板，三列说明与示例、粘贴输入、预检结果/断开风险/错误/应用状态展示。
- `frontend/src/layouts/modals/ClientRebind.test.ts`：真实组件请求、失败、重放、延迟、筛选排除与旧功能定向测试。
- `frontend/src/clients/rebind.ts`：严格三列映射解析、规范安全正整数/`null` 校验、目标一一对应与重复出口检查、共用请求构造与响应形状校验。
- `frontend/src/clients/rebind.test.ts`：解析/校验/请求/响应形状定向测试。
- `frontend/src/types/clients.ts`：仅扩展 `ClientBatchRequest.action` 联合类型加入 `rebindOutbounds`。
- `frontend/src/locales/{en,zhcn,zhtw}.ts`：新增独立 `rebind` 命名空间文案；其余语言沿用英文回退。
- `docs/100k-rebind-ui.md`：本记录。

未修改 `Clients.vue`、运行时、store、现有 API 通用方法或后端正式树，也未修改既有 `ClientBulk.modal.test.ts`。

## 共用契约与界面行为

- 请求保持 `POST api/clients/batch` 与现有 `target`：明确 ID `{ids}` 或冻结选择 `{selectionId, excludeIds}`。
- 模式 `action="rebindOutbounds"`，`params={dryRun, pairs:[{clientId, expectedOutboundId, outboundId}]}`；三键逐项必填，ID 为规范正安全整数，`expectedOutboundId` 仅允许正整数或显式 `null`（仅表示当前未绑定），`outboundId` 必须为正整数，禁止批量空解绑、同一目标出口多人、按姓名匹配或前导零/符号/空白/指数形式。
- 输入面板三列分别标注客户 ID、当前绑定出口 ID、目标出口 ID 及示例，提示支持空格/制表符/逗号分隔，旧绑定为空必须写 `null`；可一次粘贴多行。
- 目标范围复用现有选择控件：明确 `selected/ids` 模式要求映射客户 ID 集合与目标严格一致；筛选/全部/分组冻结快照要求映射行数等于冻结目标的实际计数（含排除项），分组未冻结时先复用现有冻结流程，不拉取全量客户或出口选项。
- `dryRun=true` 只发预检请求，展示 `matched`、`changed` 与断开风险提示，不写入成功状态或触发 `done`。预检成功后才显示“确认换绑”；点击显式确认发 `dryRun=false`，使用同一 `target` 与 `pairs`、全新独立 `Idempotency-Key`。
- 任何映射文本编辑、目标模式/ID/分组/排除项变化、快照重新冻结或动作切换均递增请求序号并废弃预检、确认重放状态与旧键；迟到成功/失败/异常响应按序号与可见性丢弃。
- 不确定结果（网络/5xx）只保留原请求与原键用于显式重试：预检重试复用原预检键；确认重试复用原确认键；编辑或更换目标后必须重新预检并生成新键。已知业务失败清空预检并要求重新预检。
- 仅当确认响应的 `apply.state` 合法时进入结果处理：`failed` 展示失败且不报成功；`pending` 展示待应用且不冒充已应用；`applied/notRequired` 才展示应用结果。格式无效或缺少 `apply` 的响应不报成功并保留同键重试。
- 保留旧全部批量动作与图标入口；旧 `patch.outboundId` 未在 UI 生成，服务端拒绝契约不变。

## 定向验证

环境：本树 `frontend/node_modules` 独立副本，axios adapter 级测试传输层夹具，`en` 语言。

```bash
cd frontend
./node_modules/.bin/vitest run src/clients/rebind.test.ts \
  src/layouts/modals/ClientRebind.test.ts src/layouts/modals/ClientBulk.modal.test.ts \
  src/clients/groupScope.test.ts src/clients/submissionOutcomes.test.ts \
  src/locales/i18n.test.ts
# PASS：6 文件 / 43 用例

./node_modules/.bin/eslint \
  src/layouts/modals/ClientEditBulk.vue src/layouts/modals/ClientRebind.vue \
  src/layouts/modals/ClientRebind.test.ts src/clients/rebind.ts \
  src/clients/rebind.test.ts src/types/clients.ts \
  src/locales/en.ts src/locales/zhcn.ts src/locales/zhtw.ts
# exit 0，0 error；仅 ClientEditBulk.vue 原有 6 条 style/order warning

./node_modules/.bin/vue-tsc --noEmit
# exit 0

git diff --check
# exit 0
```

覆盖场景：真实组件预检请求参数与独立确认键、成功应用、已知预检失败与原键重试、预检未知结果原键重试/编辑新键、确认未知结果原键重放、编辑后废弃预检与迟到响应不写回、双击防重、失败/待应用/畸形成功响应不误报应用成功、明确 ID 一一对应/缺列/姓名/重复目标出口拒绝、冻结快照排除项与排除变更失效、旧批量 patch 请求保持。

## 未验证范围与依赖

- 后端 `rebindOutbounds` 实现与双库并发/事务/应用边界不在本前端线；本测试只证明前端请求契约、状态机与夹具响应，未做真实后端 HTTP/数据库联测或真实浏览器视觉验收。
- 依赖后端按共用契约实现 `dryRun` 返回 `matched/changed/dryRun:true`、确认返回既有 `ClientBatchResult`，并保留 `patch.outboundId` 拒绝与两把独立幂等键语义。
- 未跑全仓测试、发行构建或其他语言翻译（仅 en/zhcn/zhtw 独立 rebind 文案）。

## 回退

撤销本记录所在提交即可回到 `fcdfeea7d27b7787e075c9315f8003c3b4c3a22f`；图表与旧批量状态不受影响，无数据库/schema 变更。
