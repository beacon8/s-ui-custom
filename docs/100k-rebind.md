# 03/05 独占出口批量换绑与事务预检（rebindOutbounds）

## 范围与起点

- 工作树：`sui100k-history`，分支 `beacon8/sui100k-history`，起点 `28197bfe0d8de5137d81d61ae258ff8618c19d7a`（干净）。
- 修改：`service/client_resource_batch.go`（新增 action、结果 `dryRun` 字段与分发）、新增 `service/client_resource_rebind.go`、`api/client_resource_rebind_test.go`、本文件。未改 `api/client_resource.go`、既有双鉴权路由、schema、旧写者、前端或其它包。

## 共用契约

保留 `POST api/clients/batch` 与现有 `target`（明确 `ids`，或冻结 `selectionId` + `excludeIds`）；新增：

```json
{"target":{"ids":[1,2]},"action":"rebindOutbounds","params":{
  "dryRun":true,
  "pairs":[
    {"clientId":1,"expectedOutboundId":2,"outboundId":3},
    {"clientId":2,"expectedOutboundId":null,"outboundId":4}
  ]
}}
```

- `params` 只允许 `dryRun`（必填布尔）与 `pairs`（必填非空数组）；每个 pair 必须同时含 `clientId`、`expectedOutboundId`、`outboundId` 三键，未知键拒绝。
- 所有 ID 为规范安全正整数：十进制数字、无前导零/符号/小数/指数、非零、≤ `2^53-1`。`expectedOutboundId` 额外允许 `null`，仅表示目标客户当前未绑定；`outboundId` 不允许 `null` 或 0（禁止批量空解绑）。
- `pairs` 内 `clientId` 不得重复、`outboundId` 不得重复；`pairs` 的 `clientId` 集合必须与有效 `target` 严格一一对应（冻结选择扣除 `excludeIds` 后），不得按姓名匹配。
- `dryRun:true`：完整预检但只读。不写绑定/路由/审计/幂等/核心应用版本/`LastUpdate`，不取路由写守卫（核心运行中也可预检）。返回 `matched`、`changed`、`dryRun:true` 与无版本的 `apply.notRequired`；请求键不被占用，重复预检仍是只读。
- `dryRun:false`：要求与预检相同的 `target` 和 `pairs`，并使用新的 `Idempotency-Key`。服务端在事务与行/路由锁内完整重验后原子提交，返回既有 `ClientBatchResult`（`matched`、`changed`、`apply`）；`dryRun` 字段在确认响应中省略。无变化确认返回 `apply.notRequired` 且不登记核心，但仍记审计与幂等。
- 幂等沿用批量路径：请求摘要包含 `action`、`target` 与完整 `params`（含 `dryRun`、`pairs`），同主体同键同载荷返回已提交结果不重写；不同载荷/不同 `dryRun` 返回 `IDEMPOTENCY_CONFLICT`。提交结果不确定时只能以原请求、原键重试；确认重放不再应用或重写审计。旧批量 `patch.outboundId` 继续明确拒绝（`INVALID_PARAMS`）。

## 校验与明确支持范围

- 每对先精确核对当前绑定：`expectedOutboundId` 为 `null` 时客户必须未绑定，为数字时必须等于当前绑定；不一致返回 `REBIND_CONFLICT`（字段定位到 `pairs[i].expectedOutboundId`，附预期/当前稳定 ID，可重新预检）。
- 仅支持把客户改绑到**当前未被任何客户独占**的具体非 `direct/block` 出口；同一批生效后的 `outboundId` 不得重复。
  - 出口已是任一客户绑定（包括本批其他目标客户正要释放的出口）即整批 `OUTBOUND_CONFLICT`。原子互换（A↔B）与链式腾挪（A→B 旧出口）统一拒绝，不做删除后强占、不做部分提交；避免唯一独占索引下的误解绑/临时回落。
  - 支持范围明确为：改绑到当前空闲出口（旧出口随事务释放）、原未绑定客户插入绑定、`expectedOutboundId == outboundId` 的 no-op 对（计入 `matched`，不计 `changed`；全 no-op 返回 `notRequired`）。不支持批量解绑、绑定转移/互换、按名字或标签映射。
- 沿用 02B 单人路径不变量：目标出口必须存在且不是 `direct/block`；不能是 `route.final` 指向的共享出口；`route.final` 未设置时不能是首个有效出口（隐式默认）；不能已被任何手工路由规则按出口 tag 引用；目标客户名不能被非 sniff/hijack-dns 手工规则的 `auth_user` 引用；改绑前旧出口行必须仍存在且有 tag。失败整批回滚，无绑定、审计、幂等或版本残留。
- 错误码：`INVALID_PARAMS`（参数/映射/名称匹配/旧 patch）、`REBIND_CONFLICT`（旧值不匹配或写入时绑定集合变化）、`OUTBOUND_CONFLICT`（独占/共享默认/手工规则/互换拒绝/重复出口）、`OUTBOUND_NOT_FOUND`、`OUTBOUND_NOT_EXCLUSIVE`、既有 `TARGET_MISSING`/`INVALID_TARGET`/`SELECTION_*`/`DEPENDENCY_UNAVAILABLE`/`IDEMPOTENCY_*`。错误不回显 SQL、凭据或配置。

## 锁序、成组读写与 02B/05 复用

1. 复用批量 `lockAndVerifyClientTargets`：稳定客户 ID 升序分块锁/验存在（PG `ORDER BY id ASC FOR UPDATE`，SQLite 立即写事务）。
2. 成组读当前 `client_egress_bindings`（按块 `IN`），确定变化对与旧/新出口集合；不逐客户查询。
3. 确认路径复用 `lockClientOutboundRowsTx` 对旧、新出口 ID 全局去重升序分块 `ORDER BY id ASC FOR UPDATE`，再取路由共享 advisory 锁（`lockRouteConfigSharedTx`）；锁后重新成组读取当前绑定并重验旧值，避免等锁前快照。读取出口属性、绑定归属、客户名、存储路由与首出口各用成组/单次查询。
4. 全量校验通过后才写：已有绑定用分块 `CASE client_id` 原地更新 `outbound_id`，未绑定用分块插入；不先删后插、不逐客户 SQL，事务内不存在临时未绑状态。受影响行数不符返回 `REBIND_CONFLICT` 回滚。
5. 有实际变化时复用 `clientAcquireRouteWriteGuard`（`lifecycleMu.TryLock` + 核心不得运行，运行/占用返回 `DEPENDENCY_UNAVAILABLE` 整批回滚）与非阻塞核心应用登记：请求仅 `CoreApplyRequest{ReloadConfig:true}`，沿用批量提交前预测版本、`ExpectedVersion`、后置幂等、提交后 `touchClientResourceLastUpdate` 与 `PublishCoreApply`。提交失败/版本登记失败/守卫失败全部回滚。
6. 审计复用 `insertClientAudit`，`action="rebindOutbounds"`，摘要含 `matched`、`changed`、目标类型/样本与 `pairs`/`changedPairs` 计数。

## 定向验证与证据

- `api/client_resource_rebind_test.go`（SQLite + 私有 PG17 Unix socket，无 TCP，`GOPROXY=off`，`-race`）：
  - `TestClientRebindOutboundsHTTPDualAuthDualBackend`：双路由鉴权（匿名 401、Cookie 预检/重放、Token 确认）、双键独立、dryRun 零落库/零版本/零 `LastUpdate`/键不占用、确认原子绑定、`apply` 版本、同键重放与冲突、旧 `patch.outboundId` 拒绝。
  - `TestClientRebindOutboundsSelectionConflictsAndRollbackDualBackend`：冻结选择含排除严格映射、no-op、旧值 null/错 ID/过期确认、互换与链式拒绝、多对冲突整批回滚、直接/block/缺失/手工规则（tag 与用户）/`route.final`、非法/不安全 ID/重复/未知键/缺键、未绑定客户 `null` 插入成功、更新+插入混合成功。
  - `TestClientRebindOutboundsImplicitDefaultRejectedDualBackend`：`route.final` 未设置时首个出口绑定被拒。
  - `TestClientRebindOutboundsConcurrencyAndReplayDualBackend`：同客户并发竞争、不同客户抢占同一未绑定出口、同键并发重复提交，均唯一胜者且审计/幂等唯一。
  - `TestClientRebindOutboundsRealApplyBoundaryDualBackend`：真实核心运行中 dryRun 可预检、确认返回 `DEPENDENCY_UNAVAILABLE` 回滚；停核确认持久 `pending` `ReloadConfig`；重新启动后真实应用、有效配置的受管规则切到新出口 tag，重放只读对账为 `applied`。
- 受影响既有定向回归（双后端 `-race`）：批量 patch/renew/overflow/并发删除锁序、批量同键并发、`TestIntegrationV77HTTPBatchRouterCookieTokenReplayAndMixedReject`、`TestClientBatchRouteGuardRunningAndStopped`。
- 边界：未执行前端/UI、外部网络、重型压测或真实安装；测试只用本树 SQLite、回环合成夹具与私有 PG17 socket，不触碰现场库/系统服务/2095。未改 schema 或既有单人 02B/05 路径，回滚为本提交的精确文件反转。
