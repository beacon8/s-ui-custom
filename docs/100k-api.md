# 03A/B、04 客户资源后端执行记录（sui100k-api）

## 范围与工作树

- 独立工作树：`/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-api`，分支 `beacon8/sui100k-api`。
- 起点：`4f0bd8d28a59fc9ab2cebdd6e198f8b8db14b3b1`（已验收 V2，含 02D 初版，不含 sessions/dbadmin）。
- 独占写区：新增 `api/client_resource*.go`、`service/client_resource*.go`、`service/client_page*.go`、`docs/100k-api.md`；仅改 `api/apiHandler.go`、`api/apiV2Handler.go` 的 `initRouter`；按协调者单独授权新增 `database/model/client_idempotency.go`、`database/schema.go` 一行注册与 `database/client_idempotency_test.go`。未改 `database/` 其他文件、`core/`、`service/config.go`、`service/stats.go`、`service/client.go`、前端、集成测试或规划文件。
- 本地提交（未合 main、未推送、未打标签、未改版本）：

| 提交 | 内容 |
|---|---|
| `486b2c786da856fc5cb213190210371aa3d0234e` | `client_idempotencies` 模型、schema 备份/迁移注册与双库测试（单独提交） |
| `ba7ea647701cb9ee3fbef5938d31caffa35d5875` | `clients/bootstrap`、`options`、`page`、`runtime`、`detail`；Gin 固定路径与旧通配共存；精确登录豁免；双路由测试 |
| `26c6bd2ffef599ba95ca44c02d3ef7440b83ce81` | 单条 `POST clients` / `PATCH clients/:id` / `DELETE clients/:id` / `POST clients/:id/actions`，审计、事务、提交错误与幂等 |
| `057e74ffa9cb287a1dd6cff5e968b611c5c230fc` | 复审返修：`onlineAt` 以 `client_usage` 为权威口径；深页 offset 溢出/越界守卫；无稳定 ID 索引时 `runtime:null` |
| `2ffb1fbc8821074fcf9a6ad2509d484cc5abb61a` | 冻结筛选 selection、原子集合批量 create/patch/renew/resetUsage/delete、`addInbounds`/`removeInbounds`、export、批量幂等与双库测试 |
| `04231466d6c2df819e44b803af7281c1a229c9be` | `clients/page` 用量改为有界 LEFT JOIN（消除每行相关子查询），补敏感字段 PATCH 审计/apply 测试 |
| `68d165f7ff3bd7a393a57f75d552f94a982611f6` | 串行化 `LastUpdate` 更新，修复定向 race 下的并发写竞态 |
| `d73523021ae98f44c22d981d9e199daa69126439` | 修复 `ClientService.GetAll` 反引号与 `UserService.LoadTokens` 的 `expiry == 0`，双库真实 Token/旧新路由与专用回归；删除测试注入绕过；修订文档 |
| `c95a0882cb78d819b424675655698dc0882ccc63` | 旧 `bulkEditPartial` 改为复用集合 UPDATE（不再逐人 First/整批 Save）；批量目标 PG 锁行校验+并发删除全有或整批失败；显式目标去重查询；renew 溢出拒绝；双库/同步点测试 |
| `d4533aa3a422054783e3f2769d44eb9b96d97bec` | `selection.filter.groups`（精确空串/字面 `-`/逗号、互斥与非法拒绝、分块防参数上限）；export 显式 ids ≤100、按有效目标（扣排除项）校验；options group 双库游标/空组测试 |
| `e02804bc5ea7460b16b921d7415109cce16d4558` | `LastUpdate` 本线写入改用 `sync/atomic.StoreInt64`，去掉私有 mutex；提交失败不发布标记测试；与 05 约定 int64 + atomic.Load/StoreInt64 跨线协议 |
| `6f614115482fe69b20a74dd6fb0e85aece14cfe9` | 组筛选冻结在单一一致快照读取（PG REPEATABLE READ 只读事务；SQLite 独立 deferred WAL 读事务），集合 ID 与修订号同快照；块间并发组交换同步点测试 |
| `6193b76769d84eb6c81407a71b67e4a261cf0a94` | 大范围只读导出续页：HMAC 签名 v2 cursor + 有界导出会话，跨原 300s 写 TTL 连续续页（空闲 300s/首次导出后 2h 上限），复用不可变集合、绑定主体/目标/排除项/页锚点；伪造/切排除项/其他主体/删除/恢复/重复读不续期测试 |
| `7b8cd71102a047f8ade5b067e5df8dc23c465789` | 旧 `applyLegacyBulkEditPartial` 复用 `lockAndVerifyClientTargets`（全局稳定 ID 排序分块、PG FOR UPDATE/SQLite 立即事务）与 `checkBatchRenewOverflow` 正增量溢出拒绝；移除恒假 MinInt64 检查，负增量保持合法；并发删除/正溢出双库测试 |
| `3292b6cf1ddfbf7473704609307a2dd5ccda2c42` | 单条 PATCH/删除/动作先锁稳定客户行（PG FOR UPDATE/SQLite 立即事务）再读依赖/写；改名与凭据并发串行化；同名创建/改名 PG 事务级 advisory name lock 与共享建议；并发删除/过期 config/同名窗口双库测试 |
| `fa33c28bef8cb03c127cdf40be289da8ebad7812` | 选择/导出生命周期合并到单锁；按真实空闲/绝对过期回收选择名额与 500k ID 配额；首导出/过期/新选集/Invalidate 交错的屏障与代际失效测试；只读一致快照改用生产连接（SQLite 手工 BEGIN deferred、单次 ROLLBACK） |
| `6af25259ee1deb729d9b2cbf6b62451783827372` | 导出终页保留有限已完成会话支持历史游标前后翻/末页重读/容量淘汰；新增真实 DB 行门控导出遍历测试（50k/100k，双库，无 verifiedOK 注入） |
| `f00c31b241e289b1cda36cf5d7a70d5b7e0ceca2` | 新 API 单创/改名/批创统一 PG 单一专用名称事务锁（不逐名字锁）、幂等同键重放先于锁且不阻塞；清理固定 sleep、未用 hook/占位引用与自写排序/重复哈希；并发删除/名称/回滚/重放双库测试 |
| `2e4802cffaf599d688b71327ad4f863f1629f470` | 选集创建/导出（含显式 IDs 单页、多页、首次与 continuation）在主体解析和读数据前捕获失效代际，发布/返回前同锁校验；过期交错使用锁定时的当前时钟；SQLite/PG 只读快照回滚去重并覆盖 fn 错误/panic，返回连接可用 |
| `9c8758f31af97db31825d0062d63d8bcbb203929` | 同主体/同目标/同排除项/同 limit 的重复首屏在未完成为主的容量耗尽时复用既有活跃会话签名，不修改其进度/起始时间或续期；不同目标仍显式 EXPORT_SESSION_LIMIT，完成会话可回收；新增 1↔2 20 轮与完整下载/旧游标/原 TTL 回归 |

## 路由与兼容

所有新入口同时注册在 `/api/`（面板 Cookie 会话）与 `/apiv2/`（现有 API Token），共用同一套 `service.ClientResourceService` 处理，actor 只取认证中间件确认的身份（面板 `GetLoginUser`，Token `tokenUsername`），不从请求体取 actor。

- 保留旧路径：`GET load/clients/options?`、`POST save`、导入/导出、替换、订阅等入口未改；`GET /api/clients`、`/api/load`、`POST /api/save` 仍可达（SQLite 实测旧 `clients` 数组形状；旧 PostgreSQL `GetAll` backtick 问题见“已知基线问题”）。
- 新多段路径：`GET clients/bootstrap`、`GET clients/options`、`GET clients/page`、`POST clients/runtime`、`POST clients/selection`、`POST clients/batch`、`POST clients/export`、`POST clients`、`GET clients/:id`、`PATCH clients/:id`、`DELETE clients/:id`、`POST clients/:id/actions`。Gin 静态路径与 `/:getAction`、`/:postAction` 共存，测试覆盖旧 `POST /api/save` 仍进入原 switch。
- 登录豁免精确到 `POST <group>/login` 与 `GET <group>/logout`。`/api/clients/login`、`/apiv2/clients/login` 等新路径后缀不再绕过鉴权；真实登录（Cookie）和真实 Token 双路由测试通过，匿名请求得到 401。
- 业务错误统一 `{success:false,msg,obj}`，`obj.code` 稳定且不返回 SQL、凭据或完整配置；鉴权仍按原约定 401/403。

## 实现摘要与实际接口样本

### 1. 读取（03A / 04）

- `GET clients/bootstrap`：`obj={revision,maintenance,lastLog?,subURI,enableTraffic,os}`。`revision` 取 `changes` 表当前最大自增 ID（`r<id>`），同秒连续管理变更也会推进；不含客户、出站、全配置或在线数组。真实样本：
  ```json
  {"success":true,"msg":"","obj":{"revision":"r41","maintenance":false,"subURI":"http://panel.example:2096/sub/","enableTraffic":true,"os":"darwin"}}
  ```
- `GET clients/options?kind=inbound|outbound|group&q=&limit=50&cursor=&ids=1,2`：单次 ≤100，仅返回 `{value,label}`（inbound/outbound 数值 ID，group 字符串）；`ids` 以一次批量 `IN` 查询按请求顺序回显；游标绑定 kind/q；不含凭据/options。
  ```json
  {"items":[{"value":1,"label":"mixed-in"}],"nextCursor":""}
  ```
- `GET clients/page`：`limit` 默认 50（1..100），`page` 与 `cursor` 互斥，`sort` 默认 `id`，`order=asc|desc`；`q`（`contains|prefix|exact`，查 name/group/desc/remark）、`text`（name/desc/remark）、`group` 精确（支持显式空串）、`state=all|disable|expired|expiring7|online`、`usage=all|expired|expiring|quota`（7 天、90% 口径与页面一致）。`total` 为匹配数，`counts={expired,expiring,quota}` 为全库概览口径，空页 `items:[]`。行字段为列表可见 Client 字段 + 有序 `inbounds:[]uint` + 当期/历史/最后在线 + `outboundId`（无独占 `null`）+ `outboundAddress`（原 OutboundAddress 结构）+ `runtime`（当前恒显式 `null`，见 09 交接）；列表不返回 `uuid`、`config`、`links`、完整 IP 或会话列表。`sampledAt` 为 Unix 毫秒，业务时间字段为 Unix 秒。
  ```json
  {"items":[{"id":1,"enable":true,"name":"managed-user","group":"g1","desc":"alpha desc","remark":"rmk-a","inbounds":[2,1],"volume":1000,"expiry":1797538833,"up":50,"down":50,"totalUp":100,"totalDown":200,"createdAt":0,"onlineAt":1797366028,"maxConns":3,"ipLimit":4,"upMbps":5,"downMbps":6,"delayStart":false,"autoReset":false,"resetDays":0,"nextReset":0,"dynamicDownEnabled":false,"dynamicDownThresholdMbps":0,"dynamicDownTriggerSeconds":0,"dynamicDownLimitMbps":0,"dynamicDownLimitSeconds":0,"dynamicDownActive":false,"dynamicDownRemaining":0,"effectiveDownMbps":6,"outboundId":1,"outboundAddress":{"status":"ok","outbound":"managed-out","address":"198.51.100.10","port":1080,"type":"socks","reason":"binding","ruleIndex":-1},"runtime":null}],"total":6,"nextCursor":"...","sampledAt":1797366033181,"counts":{"expired":1,"expiring":2,"quota":1}}
  ```
  - 排序支持 `id,enable,name,group,inbounds,volume,expiry,onlineAt,desc,address`；`online`/`connections`/`ips`/`speed` 运行时全局排序返回 `DEPENDENCY_UNAVAILABLE`（不扫全量、不用当前页排序冒充全局）。`onlineAt` 与行显示统一以 `client_usage.online_at` 为准（无 usage 行才回退旧列）。
  - `address` 排序在过滤结果全部为独占绑定时通过绑定表+出站表 SQL 正确全局排序（双向游标测试）；只要过滤集含混合/手工路由，因无正确有界路径返回 `DEPENDENCY_UNAVAILABLE`（列为 04 待接线）。
  - 页码超界或 `offset >= total` 直接返回空页，不发出大 OFFSET 查询；乘法溢出返回 `INVALID_PAGINATION`。
  - 游标为不透明 base64 JSON，绑定 sort/order/筛选指纹与锚点时间；条件或排序变化返回 `CURSOR_MISMATCH`。首/中/末/空页、同值 ID 决胜、并发插入均测试。
- `POST clients/runtime`：只收 `{ids:[...]}`（最多 100）；一次批量查询 clients 与 client_usage，缺失 ID 不映射同名账号；不消费计费计数。无稳定 ID 运行态索引时 items 中 `runtime:null`，保留 `sampledAt`、`up/down/totalUp/totalDown/onlineAt`。
  ```json
  {"sampledAt":1797366033181,"items":[{"id":1,"runtime":null,"up":50,"down":50,"totalUp":100,"totalDown":200,"onlineAt":1797366028}]}
  ```
- `GET clients/:id`：正整数 ID；不存在/无效返回明确错误；`obj` 为完整可编辑对象（非数组）并含 `outboundId`（无绑定 `null`）。

### 2. 单条写入（03A）

- `POST clients`、`PATCH clients/:id`、`DELETE clients/:id`、`POST clients/:id/actions` 均为 JSON；未知字段、服务端字段（`id/up/down/totalUp/totalDown/onlineAt/createdAt/dynamicDownActive/dynamicDownRemaining/effectiveDownMbps` 等）、`null` 均明确拒绝。缺省保留；`false` 关闭；`0` 按原语义不限/永久；`desc/remark/group` 空串清空；`inbounds:[]` 明示清空、有值保序且拒绝重复/不存在；`outboundId` 仅正 ID 且拒绝 0/null。
- 创建：接受缺省/0 的 `id`，拒绝非零 `id`；校验重名；生成/规范化 UUID，填充共享协议凭据（未提交凭据不变）；外部链接保留并去除本地链接；事务内写 `clients`、`client_inbounds`、`client_usage`、独占绑定、审计。
- 修改：只对实际变化列做局部 `Updates`，并发异字段不互相覆盖；重名校验；改名同步 config 标识但保留凭据/关联/绑定；入站按给定顺序替换；受管出口校验存在、非 direct/block、未被其他客户独占、不是 `route.final` 或隐式默认、无手工规则引用该出站或客户名。真正新增/换绑时按客户 ID 升序及必要名称锁后对涉及的 outbound 行（换绑旧、新一起）全局去重升序分块 `ORDER BY id ASC FOR UPDATE`（SQLite 事务立即写），锁内用最新行重验存在/类型/tag/独占/冲突/manual/final；普通备注/纯限额/同绑定不额外锁出口。敏感字段（`uuid/config/links`）不回显值；响应 `changes` 只含允许回显的实际变化；`apply` 由真实提交后 05 版本结果返回 `applied/pending/failed/notRequired`（无核心工作为不带版本 `notRequired`，不伪报 applied，`version` 为规范正十进制字符串）。失败/提交错误整事务回滚，不留审计、不入幂等。
- 删除：复用事务内 `DeleteClients` 清理客户、关系、用量、绑定、生成路由/出站与订阅关联，保留共享/手工规则；审计同事务；实际核心工作登记版本并返回真实 apply 状态；删除绑定/生成路由由 05 删除路径协调，不重复加出站锁。
- `POST clients/:id/actions` 使用 `Idempotency-Key`：`resetUsage`（原子推进基线，`notRequired`）、`rotateCredential`（轮换共享 UUID 与各协议凭据，不回显密钥；版本化持久结果与 05 最小 `CoreApplyRequest{InboundIDs,IdentityChanged:true}` 同步，重放只读对账）、`kickSessions`/`closeSession` 返回 `DEPENDENCY_UNAVAILABLE`（09 未接；closeSession 参数格式先校验但不按名字踢人）。动作结果 `obj={id,changes,apply}`。
  ```json
  // PATCH /apiv2/clients/12 {"remark":"patched"} -> 200
  {"success":true,"msg":"","obj":{"id":12,"changes":{"remark":"patched"},"apply":{"state":"notRequired"}}}
  // POST /apiv2/clients/12/actions {"action":"rotateCredential","params":{}} + Idempotency-Key
  {"success":true,"msg":"","obj":{"id":12,"changes":{"credentialRotated":true},"apply":{"state":"applied","version":"3"}}}
  ```

### 3. 冻结筛选、批量与导出（03B / 04）

- `POST clients/selection`：授权主体先由认证用户名解析为稳定 user ID；筛选锚点 `nowMs` 在读取前固定；ID 集合与 `changes` 最大 ID（selection revision）在同一只读一致快照内读取（PG 默认 READ COMMITTED 不足，使用 REPEATABLE READ + ReadOnly 事务；SQLite 用独立 deferred 读事务，不持有面板写锁），之后集合不可变并按主体/全局上限保存。`{filter:{q?,match?,text?,group?,groups?,state?,usage?}}`，只接受页面筛选（拒绝排序/分页/未知键）；`groups` 为非空不重复字符串数组，组间 OR、与其余条件 AND，与 `group` 互斥，按原值精确匹配（空串、字面 `-`、逗号均为普通组名）；按当前筛选一次性冻结匹配的稳定 ID 升序集合。返回 `{selectionId,count,expiresAt}`（秒）。进程内不可变快照，随机 24 字节不可预测 ID，绑定认证管理员稳定 user ID；TTL 300 秒，单主体 8 个、全局 64 个、单快照 100000 ID、总量 500000 ID 上限；过期/重启/失效后返回 `SELECTION_EXPIRED`/`SELECTION_NOT_FOUND`，要求重新确认，绝不按最新筛选重算。`state=online` 返回 `DEPENDENCY_UNAVAILABLE`。
- `POST clients/batch`：`{target,action,params}` + 必填 `Idempotency-Key`（同主体同请求重放已提交结果，不同载荷 `IDEMPOTENCY_CONFLICT`；跨管理员同键互不影响；重放判断先于 selection 过期/目标删除校验）。`target:{ids:[...]}` 与 `target:{selectionId,excludeIds?}` 互斥；空列表不当全选；排除越界 `EXCLUDE_OUT_OF_RANGE`；缺失/删除 `TARGET_MISSING`（明细有界）；成功返回 `obj={matched,changed,apply}`（`matched` 为有效目标数/创建项数，`changed` 为实际改变客户数）；失败整批回滚、失败明细有界、审计同事务、提交错误不生效。
  - `create`：唯一不带 `target` 的动作，`params.items` 非空，每项按单条创建白名单逐项校验；凭据随机生成且互异；名称锁后校验重名/入站/出站，出站集合按排序去重一次 `ORDER BY id ASC FOR UPDATE` 锁查询并保留输入顺序错误索引与一对一校验，不为每人 SELECT；同一事务批量插入 clients、关系、usage、绑定、审计、幂等与 05 版本登记，实际绑定存在时按既有停核守卫登记 `ReloadConfig`；提交前预验拒绝无 mixed 等无效配置整批并回滚；重放复用原结果、不重复生成凭据。
  - `patch`：允许批量安全字段 `enable,desc,remark,group,volume,expiry,maxConns,ipLimit,upMbps,downMbps,delayStart,autoReset,resetDays,nextReset,dynamicDown*（扁平五字段；单发 enabled=false 允许释放临时限速）` 与 `inbounds` / `addInbounds` / `removeInbounds` 三选一；拒绝 `name/config/uuid/links/outboundId`（批量换绑需逐对映射契约，本方显式报错，见待接线）。集合 `UPDATE ... RETURNING id` 按参数上限分块，`add/removeInbounds` 按每客户原有序关系集合执行（添加追加未关联项、移除保余序、已存在/已移除无变化），变更数按去重客户计。仅按实际启停/限制/入站差异登记最小 05 请求（受影响入站取旧新关系并集并去重），纯元数据或无变化返回不带版本 `notRequired`，不伪造 pending。
  - `renew`：`params:{addDays?,addVolume?,patch?}`，至少一个非零增量；边界沿用旧逻辑（±36500 天、±1000000 GB、1GB=1024^3）；`patch` 只允许启停/连接/IP/速率/动态限速，禁止绝对 `expiry/volume`；增量与 `patch` 一次原子 `UPDATE`，永久账号 `0` 保持 0；纯 `addDays/addVolume` 不登记核心、返回 `notRequired`（不声称 06 已结清），仅 `patch` 真实启停/限制差异登记版本。
  - `resetUsage`：`params:{}`，集合基线推进，`notRequired`；`delete`：`params:{}`，预检全部存在后事务内 `DeleteClients`，复用其受影响入站与实际路由变化登记最小请求，路由/绑定清理变化时使用既有非阻塞停核守卫，`ReloadConfig` 仅按实际变化。
- `POST clients/export`：`{target,cursor?,limit?}`（limit 默认 100/1..100），只读、不写审计/日志不带链接，响应 `Cache-Control: no-store`。首屏/首次导出仍按原 `selectionId` 的 300 秒写 TTL；首次导出返回非空 `nextCursor` 时创建有界只读导出会话（元数据 + 不可变快照指针，不复制 100k ID、不保存每页 cursor 历史；每主体≤16/全局≤128；只有存在活跃导出会话时过期快照才延迟释放，仍计入原主体/全局容量）。选择快照与导出会话共享同一把生命周期锁；选择创建/查询及导出会话创建时按可控时钟真实判断空闲 300 秒/绝对 2 小时过期，回收过期会话及不再被活跃会话引用的过期快照，不需要定时清理器；终页后会话保留为已完成状态供历史游标重读/前后翻直到空闲或 2 小时过期，容量满时优先淘汰最旧已完成会话，不阻止新预览。续页请求仍传原 target，cursor 为 v2 服务端 HMAC 签名 JSON（绑定 sessionId/actorID/目标哈希/排除项哈希/页锚点 lastID），伪造或旧 base64 JSON 一律 `INVALID_CURSOR`；每页重验当前主体、目标/排除项哈希、稳定成员（小集合全验，大集合按修订号/排除项变化重验并校验当前页 ID）。连续正常进度可跨原 300 秒写 TTL，但距上次有效进度≥300 秒或自首次导出≥7200 秒失效（`SELECTION_EXPIRED`）；重复读旧页不推进 lastProgress/不续期，支持页游标前后回读；原 selection 到期后新发 batch 与新首次导出失败，已提交同键幂等重放仍先命中持久结果；重启/`InvalidateClientSelections()`（恢复钩子）清空会话并轮换签名密钥，旧 cursor 返回 `INVALID_CURSOR`。目标为冻结 selection（含排除）或显式 ID，按稳定 ID 升序分页；每行 `{id,name,links,outboundAddress}`，`links` 仅按管理详情语义动态生成的 local 链接（无 config、外链、密文），无链接也返回 `[]`；空页 `items:[]`，末页 `nextCursor:""`。删除目标成员触发 `TARGET_MISSING` 中止；跨管理员 `SELECTION_FORBIDDEN`；游标绑定 actor+target，`CURSOR_MISMATCH`；过期 selection 明确报错。
  ```json
  // POST /apiv2/clients/batch {"target":{"selectionId":"sel_..."},"action":"patch","params":{"remark":"route-batch"}} + Idempotency-Key
  {"success":true,"msg":"","obj":{"matched":2,"changed":2,"apply":{"state":"notRequired"}}}
  // POST /apiv2/clients/export {"target":{"selectionId":"sel_..."},"limit":1}
  {"items":[{"id":3,"name":"route-a","links":[],"outboundAddress":{"status":"direct","outbound":"direct","reason":"direct","ruleIndex":-1}}],"total":2,"nextCursor":"eyJ2IjoxLCJhIjoxLCJ0Ijoi..."}
  ```
  （实际 HTTP 响应头 `Cache-Control: no-store`；obj 只含 `items/total/nextCursor`。）

## 待接线与交接

### 05 提交后可靠更新核心（已接入 B1/B2）

- 单条 CRUD、`rotateCredential`、批量 `create/patch/renew/delete` 的业务、关系、usage、绑定、脱敏审计、幂等结果与 05 待应用记录在同一事务；`RegisterCoreApplyTx` 始终是提交前最后 DB 操作，版本由现有 `loadCoreApplyStateTx(tx,true)` 事务状态锁内 `current+1` 预测并绑定 `ExpectedVersion=&current`，提交前只在内存核实际 handle 版本与非 Noop。提交成功后才释放路由守卫、更新 `LastUpdate` 并 `PublishCoreApply`；提交错误用 `COMMIT_UNCERTAIN` 规则分类，只有可验证持久幂等结果才确认，否则不伪造成功/不盲重试。
- `apply` 返回真实版本状态：已应用 `applied`、未确认 `pending`、确认失败 `failed`、无核心工作 `notRequired`（无版本）；`version` 为规范正十进制字符串。纯元数据/真正 no-op/纯配额或到期续期不登记核心；停核/维护时持久登记 pending version，启动/看门狗/`RetryCoreApply` 应用后再由重放只读对账。
- 最小 `CoreApplyRequest` 按事务内实际差异：单条/批量 Create 标定身份、实际入站、限制，仅实际生成路由变化时 `ReloadConfig`；Patch 按启停/改名/配置/入站旧新并集及限制差异；Delete 复用 `DeleteClients` 受影响入站与实际路由变化；`rotateCredential` 只按权威入站标定身份。运行中受管路由换绑/重建仍归 05 负责人：新 API 仅在实际改变受管路由/出口时用 `lifecycleMu.TryLock` 非阻塞检查核心稳定停核，运行中/占用时整批 `DEPENDENCY_UNAVAILABLE` 回滚，停核时登记 `ReloadConfig`；普通 CRUD 与无路由变化批量不取该锁。
- 新 API 出口写锁：Create、真正换绑 Patch、批量 Create 在名称锁/客户行锁之后，对实际涉及的 outbound 行（换绑含旧、新 ID）全局去重升序分块 `ORDER BY id ASC FOR UPDATE`；锁内以最新行重验存在、类型、tag、独占冲突、`route.final`/隐式默认与 manual 规则；批量 Create 保持输入顺序与错误索引且只为集合做一次锁/读查询；普通备注/纯限额/同绑定不加锁；删除/旧写者由 05 的共享路径协调，不重复加锁。

### 09 运行态 / 会话

- `sampleClientRuntime` 当前恒返回“无快照”，因此 page 行和 `POST clients/runtime` 的 `runtime` 均为显式 JSON `null`，即使核心运行且内存中存在旧同名在线用户也不按名字贴到新稳定 ID；用量仍真实从 `client_usage` 读取，`sampledAt` 仍返回。
- `state=online`、运行时排序（`online/connections/ips/speed`）、`kickSessions`、`closeSession` 统一返回 `success=false` + `obj.code="DEPENDENCY_UNAVAILABLE"`；不扫全量 online/session，不模拟成功、不按名字踢人。
- 09 完成后应提供按稳定客户 ID 的有界运行态读取接口，再替换 `sampleClientRuntime` 的 null 分支；page 仍只采样当前页 ≤100 个稳定 ID，runtime 请求仍 ≤100，不消费计费计数。

### 其他明确待接线

- 选择快照恢复失效钩子：导出 `service.InvalidateClientSelections()`；需由恢复数据库/导入 db/数据库管理/跨库迁移完成路径调用，以在进程内恢复后作废旧快照。本分支未改 `apiService.go`/restore/dbadmin（写区外），列为待集成。
- 失效代际与恢复协调（本次补充）：`clientSelectionStore.generation` 在 `InvalidateClientSelections` 内同锁递增；`CreateClientSelection` 在主体解析和读数据前捕获代际，组冻结/读完成后在发布前同锁比对，失效时拒绝发布；`ClientExport` 同样在读库前捕获代际，首次导出（选集或显式 IDs，多页建会话或单页直接返回）、会话容量复用、continuation 推进/终页确认都在同锁下校验代际与当前时钟过期。旧快照/显式分页在 Invalidate 或过期交错时不会用新 secret 签发游标、不会返回失效前数据，旧游标失效。后续组合树阻止已拿到快照但尚未提交的写跨恢复：恢复/切库前须在停写边界调用 Invalidate 并排空在途写事务（或写路径在查选集前捕获 generation 并在审计/提交前同锁复核 generation，不一致则回滚），不能仅依赖 selectionId 清除；本线未改 batch/写/恢复入口，列为组合集成接线。
- 重复首屏有界复用（本次补充）：首次导出仍必须通过原 selection 写 TTL（显式 IDs 除外）并在正常容量下保留独立会话/不同 cursor；仅当同名同主体同目标哈希同排除项同 limit 的活跃未完成会话已占满容量且无可淘汰完成会话时，返回同一会话签名的首屏后续 cursor，复用不更新 `StartedAt/LastProgressAt/HighestAnchor`，不延长 idle/2h 期限，也不重建过期选集。不同目标在容量全为未完成会话时明确 `EXPORT_SESSION_LIMIT`；完成会话仍可被后续新目标按容量淘汰；原 TTL 与 idle/2h 继续生效。
- `address` 排序在混合/手工路由结果集上明确返回 `DEPENDENCY_UNAVAILABLE`（04 未完）；纯独占绑定过滤集已可正确全局排序。
- 批量换绑出口：`clients/batch` 的 `patch.params.outboundId` 明确拒绝并说明需要逐对映射与冲突预检；单条 PATCH/create 与批量 create 的 per-item `outboundId` 已支持独占保护与有序 outbound 行锁协调。逐对批量映射契约待补充；与 05 旧写者的真实入口交错由 integration 验证。
- 旧导入 dry-run 语义未改，继续由既有 `importClientNodes` 路径覆盖（已跑旧导入测试）。

## 测试证据

### 环境与命令

- SQLite：每测专属临时 `SUI_DB_FOLDER` + 不存在的 `SUI_DB_ENV_FILE`，无共享库。
- PostgreSQL 17：本树私有 Unix socket 集群 `tmp/pg17/sock`（`listen_addresses=''` 禁 TCP，端口 55441），`SUI_TEST_PG_DSN="postgres://yuzai@localhost:55441/postgres?host=$PWD/tmp/pg17/sock&sslmode=disable"`；测试临时建库并用后 `DROP DATABASE ... WITH (FORCE)`，不使用现场 DSN/2095/其他工作树服务/外联。
- 已执行（两库，除注明外）：
  - `go test ./database -run TestClientIdempotencySchemaUniqueRollbackAndBackup -count=1 -v`：SQLite + PG PASS（表名、唯一冲突、回滚、并发同键、`.suibak` 备份恢复）。
  - `go test ./service -run 'TestClientPagePaginationFilterProjectionAndSQL|TestClientPageOnlineAtUsesUsageAuthority|TestClientRuntimeNullOnRunningCoreAndOldOnlineName|TestClientSingleCreatePatchDeleteAndActions|TestClientPatchSensitiveFieldsApplyAndAudit|TestClientSelectionBatchPatchRenewResetDeleteAndIdempotency|TestClientBatchCreateAndExport|TestClientSelectionLimitsExpiryAndConcurrentBatchKey' -count=1 -v`：SQLite + PG PASS。
  - `go test ./api -run 'TestClientResourceReadRoutesPanelAndToken|TestClientLegacyRoutesAndRealTokenLifecycle|TestClientResourceWriteRoutesPanelAndToken|TestClientResourceSelectionBatchExportRoutes' -count=1 -v`：SQLite + PG PASS（真实登录 Cookie、真实 DB Token→ReloadTokens→旧/新 Cookie/Token 路由、永久/有效/过期/删除再加载/非法/未认证、旧 GET clients 形状/用量/关联、旧 load、POST save；无任何 token 内存注入绕过）。红/绿证据：`tmp/api-evidence/subtask1_red_pg.log`（修复前 PG 旧 `/api/clients` 语法错误、真实 Token 401）与 `tmp/api-evidence/subtask1_green_pg.log`。
  - `go test ./api -count=1`：PASS（含现有登录/同源/Token/路由覆盖断言）。
  - `go test ./service -run 'TestLegacyGetAllAndLoadTokensPortableDialect|TestLegacyBulkEditPartialUsesSetSQLAndPreservesSemantics|TestImport|TestBulkEdit|TestDeleteClients|TestResetUsage|TestOutboundAddress|TestClientPage|TestClientSelection|TestClientBatch|TestClientSingle|TestClientRuntime' -count=1`：PASS（双库）。
  - 旧 `bulkEditPartial` 集合写：`go test ./service -run TestLegacyBulkEditPartialUsesSetSQLAndPreservesSemantics -count=1 -v` 双库 PASS；SQL 计数 1/100/1000 目标均为 `2/2/10`（旧实现逐人 `tx.First` 红日志 `tmp/api-evidence/subtask2_bulk_red.log`，绿日志 `subtask2_bulk_green.log`）；保留重复 ID 去重、缺失整批失败、动态规则/续期/零值/负值夹取、并发异字段不覆盖。
  - 只读导出续页：`go test ./service -run 'TestClientExportContinuationTTLIdleReplayForgeryAndRestore|TestClientExport100kSyntheticContinuationCrossesWriteTTL|TestClientExportExplicitIDsContinuation' -count=1 -v` 双库 PASS；受控时钟（不等待真实秒数）验证 100k 合成快照 + 300 个真实客户页在 t=0/290/320 秒严增续页跨原 300 秒写 TTL，2 小时上限、300 秒空闲、重复旧 cursor 不续期、伪造/旧格式 base64 cursor、切换排除项与越界排除、其他主体、删除有效成员、恢复清空、预览与重新下载独立会话、显式 ids≤100 续页均符合；红日志 `tmp/api-evidence/subtask2_red.log`，绿日志 `subtask2_green.log`。
  - 组冻结一致快照：`go test ./service -run TestSelectionGroupsFreezeUsesSingleSnapshot -count=1 -v` 双库 PASS；1200 组跨 3 个 400 块，测试同步点在第一块查询后由独立事务原子交换两位仍在覆盖范围内的客户组别（交换前 A 在块 1 的组、B 在块 2 的组），旧实现红日志 `tmp/api-evidence/subtask1_snapshot_red.log` 冻结出 1 人，修复后绿日志 `subtask1_snapshot_green.log` 冻结 2 人且 ID 精确 `[a,b]`；未使用 sleep，也未长时间持全局写锁。
  - 组范围/导出/选项：`go test ./service -run 'TestClientSelectionGroupsAndOptionsGroupCursor|TestClientExportExplicitLimitAndExcludedDeletion|TestClientBatchCreateAndExport' -count=1 -v` 双库 PASS；`selection.filter.groups` 1200 组跨参数分块、组间 OR/与其他条件 AND、group/groups 互斥与 `[]`/null/混合/重复拒绝；`group:""`、`group:"-"`、`group:"a,b"` 精确；export 显式 ids >100 报 `EXPORT_LIMIT`（批量目标不受此限），排除项删除不阻塞有效目标、有效成员删除报 `TARGET_MISSING`；options group 游标逐页无漏重并区分空组/字面 `-`/逗号；红/绿日志 `tmp/api-evidence/subtask3_red.log`、`subtask3_green.log`。
  - 批量并发删除/溢出：`go test ./service -run 'TestClientBatchConcurrentDeleteAllOrFailAndSingleVerify|TestClientBatchRenewOverflowRejected' -count=1 -v` 双库 PASS；显式目标仅 1 次目标校验查询，PG 双事务同步点验证删除先提交→`TARGET_MISSING` 整批回滚无审计/幂等，批量先锁→删除等待至批量提交；renew 溢出红日志 `tmp/api-evidence/subtask2_renew_red.log`（SQLite 静默回绕、PG DB_ERROR），修复后越界返回 `INVALID_PARAMS` 且合法边界值仍可续期。
  - 单条 PG 竞态与同名窗口：`go test ./service -run 'TestClientPatchDeleteLockRowAgainstConcurrentDelete|TestClientPatchRenameAndCredentialConcurrentPreservesLatest|TestClientConcurrentSameNameWindow' -count=1 -v` 双库 PASS；红日志 `tmp/api-evidence/subtask4_red.log` 复现 PG 仅改关联 PATCH 与已删行并发时的孤儿/错误、改名与 rotate 并发用旧 config 覆盖新凭据（新 UUID 与旧密码配置错配）、并发同名创建产生 2 行重复 name；修复后绿日志 `subtask4_green.log`：PATCH/删除/动作先锁客户行（与批量锁顺序一致），并发删除得到 `CLIENT_NOT_FOUND` 且无孤儿/审计/假成功；改名与 rotate 串行保留新名称与新凭据；PG 同名创建/改名由事务级 advisory lock 串行，恰好 1 成功 1 `NAME_CONFLICT`、1 行。最小共享协调建议：将 `service.LockClientName(tx, name)` 作为共享 helper 供旧 `ClientService.Save`/导入/05 路径在各自 validate+write 前调用（或后续由 schema owner 评估唯一索引/名称锁表）；本提交未加索引、未改旧导入/05 写区，旧路径窗口仍待共享接线。
  - 旧 bulk 并发删除与溢出：`go test ./service -run 'TestLegacyBulkEditPartialConcurrentDeleteAndOverflow|TestLegacyBulkEditPartialUsesSetSQLAndPreservesSemantics|TestClientBatchRenewOverflowRejected' -count=1 -v` 双库 PASS；旧路径按稳定 ID 排序分块复用 `lockAndVerifyClientTargets`，PG/ SQLite 并发删除同步点验证删除先提交则整批报旧格式 `client #id no longer exists` 且无部分更新、批量先锁则删除等待提交；正 `addDays/addVolume` 溢出整批拒绝（红日志 `tmp/api-evidence/subtask3_legacy_red.log` 显示 PG 并发删除后假成功与 SQLite 静默回绕），负增量仅作用于原值 >0 且合法；1/100/1000 SQL 仍为 2/2/10（无逐人 SELECT/Save），绿日志 `subtask3_legacy_green.log`。
  - 选择名额回收/生命周期锁：`TestSelectionQuotaReclamationUsesExpiredSessions`、`TestSelectionQuotaLargeCollectionKeepsActiveSnapshotIDs`、`TestSelectionExportInvalidateAndExpiryInterleaving`、`TestSelectionGroupsFreezeUsesSingleSnapshot` 双库 PASS；8 个单主体弃用选集/会话 >300s 后无需触发导出即创建第 9 个成功，500k 总配额主动会话保留 100k ID、其余 400k 回收，空闲后剩余也回收；首导出暂停点与 Invalidate/过期/新选集交错不复活旧集合、旧游标失效且无死锁。日志 `tmp/api-evidence/subtask1_quota_red.log`（修复前第 9 个被旧名额阻塞）与 `subtask1_snapshot_green.log` 等。
  - 导出前后翻/终页/真实行遍历：`TestClientExportNavigationForwardBackwardAndCompletedSession`、`TestClientExportContinuationTTLIdleReplayForgeryAndRestore`、`TestClientExport100kSyntheticContinuationCrossesWriteTTL`、`TestClientExportExplicitIDsContinuation` 双库 PASS（1→2→3 末页重读成功，末页后历史游标回页 2→3，20 轮前后翻不耗容量，17 次完成会话后仍可新发；红日志 `tmp/api-evidence/subtask2_nav_red.log`）。门控真实行遍历 `TestClientExportScaleRealRows`（`SUI_CLIENT_EXPORT_SCALE`，无 verifiedOK 注入，真实 CreateClientSelection、全部页、严增无缺漏）：1k 正确性双库 PASS；50k 双库 PASS（SQLite pages=500 elapsed 236ms firstSQL=133 mid/last=8 totalSQL=4125；PG 371ms 133/8/8 共 4125，集合占用 snapshots=1 totalIDs=50000 sessions=1）；100k 双库 PASS（SQLite pages=1000 elapsed 442ms firstSQL=258 mid/last=8 totalSQL=8250；PG 717ms 258/8/8 共 8250，totalIDs=100000）；日志 `tmp/api-evidence/subtask2_export_scale_1000.log`、`..._50000.log`、`..._100000.log`。旧 100k 轻量合成续页测试仍仅验证验收续页逻辑（300 真行+合成 ID，跳过存在性校验），完整真实行遍历以本门控探针为准。
  - 名称协调与并发清理：`TestClientBatchCreateNameCoordination`、`TestClientBatchCreateReplaySkipsNameLock`、`TestClientConcurrentSameNameWindow`、`TestClientPatchDeleteLockRowAgainstConcurrentDelete`、`TestClientPatchRenameAndCredentialConcurrentPreservesLatest`、`TestLegacyBulkEditPartialConcurrentDeleteAndOverflow` 双库 PASS；红日志 `tmp/api-evidence/subtask3_name_red.log`（修复前批创与单创同名产生 2 行），修复后单创/改名/批创统一由 PG 单一专用事务名称锁串行（`LockClientName` 固定单个 advisory key、非逐名、不锁普通客户字段写），行锁顺序先客户行后名称锁，幂等同键重放先读持久结果且不占事务/名称锁（SQLite 读也不被写事务阻塞），回滚释放名称锁且无残留；并发测试无 `time.Sleep` 固定等待，使用事务进入/锁等待钩子与有界 `select` 超时；删除未用 hook/占位引用，导出改标准库 `sort.Search`/`sort.Slice` 并去除重复哈希/未用参数；`withClientSelectionSnapshotRead` 使用生产连接（PG 单次 ROLLBACK，SQLite 生产池连接手工 BEGIN deferred 视图、单次 ROLLBACK，不重开路径/不建库）。
  - 提交失败不发布标记：`go test ./service -run TestClientResourceCommitFailureDoesNotPublishMarker -count=1 -v` 双库 PASS（create 成功发布、patch/batch/delete 注入 commit 失败后 `LastUpdate` 不变且无业务/审计/幂等残留）。
  - 构建/校验：`go build ./...`、`go vet ./...`、`git diff --check` 最终复跑通过。
- 未运行（本线范围外/另行授权）：全仓 `go test ./...`（含真实协议/集成全套）、前端测试/构建、Linux 安装/升级、5 万/10 万门控矩阵、真实公网出口/压测。

### 50 人含出口分页采样分位数与计划（门控，合成数据）

命令：
```bash
SUI_CLIENT_PAGE_SCALE=10000 SUI_TEST_PG_DSN="postgres://yuzai@localhost:55441/postgres?host=$PWD/tmp/pg17/sock&sslmode=disable" \
  go test ./service -run TestClientPageScaleSynthetic -count=1 -v
```
证据日志 `tmp/api-evidence/page_scale_10000.log`（合成 10,000 客户 + 10,000 独占出站/绑定/用量；每 case 预热 1 次后 20 次；SQL 记录器统计每次请求）。实测：

| 后端 | 50 行样例（120 个样本） | 全用例 P50 / P95 / P99 | 每页 SQL | 响应字节 | 计划摘要 |
|---|---|---|---|---|---|
| SQLite | 首/中/末、name、volume desc、onlineAt desc、address asc、q 过滤 | `4.327ms / 7.560ms / 7.724ms` | 7（address 排序 8） | 36,448–36,973 B | `SCAN clients` / 左连接 `SEARCH client_usage USING INTEGER PRIMARY KEY` / `USE TEMP B-TREE FOR ORDER BY`；无每行相关子查询 |
| PostgreSQL | 同上 | `6.833ms / 17.934ms / 18.694ms` | 7（address 排序 8） | 36,448–36,973 B | overview：`Aggregate -> Seq Scan on clients`；volume 排序：`Hash Right Join (client_usage cu)` + `Sort` + `Limit`；无相关子查询 |

- 分 case 范围：SQLite P95 2.04–7.85 ms；PostgreSQL P95 3.54–24.71 ms（address 排序最慢，10k 合成含 10k 绑定出站 P95 24.7ms；PG last-volume 次之 9.57ms）。目标 P95 ≤250ms 目前仅 10k 合成、未到 50k/100k；50k/100k 门控计划需运行 `SUI_CLIENT_PAGE_SCALE=50000/100000`（本线只做定向 10k，不声称大矩阵通过）。
- 该探针也覆盖 `address` 全绑定全局排序游标、跨页 `filter-q`、`volume`/`onlineAt` 排序，并打印 SQL 计划；当前 10k 下每页 SQL 恒 7/8，不随页大小增长。

### 1 / 100 / 1000 合成批对照（门控）

命令：
```bash
SUI_CLIENT_BATCH_SCALE=1000 SUI_TEST_PG_DSN="postgres://yuzai@localhost:55441/postgres?host=$PWD/tmp/pg17/sock&sslmode=disable" \
  go test ./service -run TestClientBatchScaleSynthetic -count=1 -v
```
证据日志 `tmp/api-evidence/batch_scale_1000.log`（合成 1000 客户；批量 patch 真实 `UPDATE ... RETURNING id` 分块；每档响应为新逻辑幂等 key）：

| 后端 | target=1 | target=100 | target=1000 | 50 行分页 P50/P95 |
|---|---|---|---|---|
| SQLite | matched/changed 1/1，SQL 6，53 B，~2.96ms | 100/100，SQL 6，57 B，~0.66ms | 1000/1000，SQL 14，59 B，~4.17ms | ~0.87ms / 1.26ms |
| PostgreSQL | 1/1，SQL 6，53 B，~0.99ms | 100/100，SQL 6，57 B，~1.15ms | 1000/1000，SQL 14，59 B，~6.48ms | ~1.12ms / 1.51ms |

- 批量 SQL 按分块增长：1/100 各 6 条（含幂等查询、单次遍目标校验/锁行、单条 UPDATE、审计、幂等写入），1000 条 14 条（客户端 ID 分 3 个 400 块锁定校验 + 7 个 150 块 UPDATE 等），响应字节 53–59 B；无逐人 SELECT/Save、无逐人旧入口调用。
- 1/100/1000 为合成小样对照，不代表 50k/100k 全量矩阵；门控大矩阵另排。

### 定向竞态/构建/校验

- 已执行并通过：`go build ./...`、`go vet ./...`、`git diff --check`。
- 本次生命周期/代际复作：`go test ./service -run 'TestSelectionCreateGenerationRejectsInvalidationDuringFreeze|TestExportGenerationChecksExplicitAndSelectionPages|TestWithClientSelectionSnapshotReadRollbackErrorAndPanic|TestClientExportRepeatedFirstPagePreviewBounded' -count=1 -v` 双库 PASS；红日志 `tmp/api-evidence/subtask1_generation_red.log`（创建选集跨 Invalidate 仍发布、显式多页跨 Invalidate 仍返回新签名 cursor）、`subtask1_panic_red.log`（SQLite 连接留在事务/PG 阻塞）、`subtask2_preview_red.log`（第 17 次 1↔2 预览 `EXPORT_SESSION_LIMIT`），绿日志 `subtask1_generation_green.log`、`subtask2_preview_green.log`；关键 race 双库 PASS（含暂停 hook 同步修复）。
- 本次复作最终复跑：双库定向 service/api/database 回归 PASS；`go build ./...`、`go vet ./...`、`git diff --check` PASS；关键 race（SQLite 与 PG）PASS（含单锁选择/导出生命周期、名额回收与并发失效交错、导出终页前后翻、批创/单创/改名名称锁、旧 bulk 并发删除/溢出）；真实行门控导出 1k/50k/100k 双库 PASS（日志见上）。
- 定向 race（SQLite 与 PG，实测 PASS，含本线原子 `LastUpdate`、并发批量/删除同步点、组范围/导出、旧 bulk set 与新增提交失败测试）：`go test -race ./service -run 'TestClientPageOnlineAtUsesUsageAuthority|TestClientRuntimeNullOnRunningCoreAndOldOnlineName|TestClientSelectionLimitsExpiryAndConcurrentBatchKey|TestClientSingleCreatePatchDeleteAndActions|TestClientSelectionBatchPatchRenewResetDeleteAndIdempotency|TestLegacyBulkEditPartialUsesSetSQLAndPreservesSemantics|TestClientBatchConcurrentDeleteAllOrFailAndSingleVerify|TestClientBatchRenewOverflowRejected|TestClientSelectionGroupsAndOptionsGroupCursor|TestClientExportExplicitLimitAndExcludedDeletion|TestClientResourceCommitFailureDoesNotPublishMarker' -count=1` 与 `go test -race ./api -run 'TestClientResourceReadRoutesPanelAndToken|TestClientLegacyRoutesAndRealTokenLifecycle|TestClientResourceWriteRoutesPanelAndToken|TestClientResourceSelectionBatchExportRoutes' -count=1`。
- 未测项：真实 50k/100k 矩阵、真实协议/公网出口、Linux 安装/升级、前端构建、全仓 `go test ./...`；旧 PostgreSQL 基线问题见下。

## 已修复的既有跨库阻塞（本次续作授权写区）

1. `service/client.go:GetAll` 反引号列名改为 GORM 可移植字段列选择（不改列集合/顺序语义），PostgreSQL `GET /api/clients`、旧 `/load` 与旧 `POST /save` 随即可用；SQLite 形状与用量/关联投影保持。
2. `service/user.go:LoadTokens` 的 `expiry == 0` 改为标准比较 `(expiry = ? OR expiry > ?)`，不改变永久/到期语义或用户关联；PostgreSQL 真实 Token→`ReloadTokens` 加载恢复，删除/过期/孤儿 Token 按原语义过滤。
3. 测试已删除 `api/client_resource_test.go` 中对 PostgreSQL 的 `apiv2.tokens` 内存注入绕过与旧接口跳过；双库均走真实 DB 用户/Token 与真实登录/旧新路由验证（红绿日志见测试证据）。
4. `service/client.go` 的旧 `bulkEditPartial` 已改为复用集合 UPDATE 辅助（无逐人 SELECT/整批 Save、无新事务）；`LastUpdate` 三行属 05 写区，未改。
5. `LastUpdate` 跨线协议：与 05 约定保留 `int64`，生产读写统一使用 `sync/atomic.LoadInt64`/`StoreInt64`；本线 `touchClientResourceLastUpdate` 已去掉 `68d165f` 的私有 mutex 改为 `atomic.StoreInt64`，旧读写由 05 处理；跨线 race 需在 05 接线后联测才算通过（本轮只验证本线定向 race）。

### 合并 V7 业务缝与旧路径名称/行锁接线（本轮）

- 合并提交 `ac79056f751633a60a231a370de2b44a9b9a88c6`：仅以 `git merge --no-ff --no-edit` 合入 `3f09b2f2b6ecb3af77502e1eb10fa6b8a4588eb6`，父提交为 `0cf238a7b21effed524d325f40f47447946d843a` 与 `3f09b2f2b6ecb3af77502e1eb10fa6b8a4588eb6`，合并树为 `5d9c2eec74dc1e5a5bc8e5332aedadcdc1826e38`；合并前唯一 merge-base 为 `0cf238a...`，双向文件交集为空（API 侧 0、目标侧 191 文件）。
- 红线提交 `597a2862242a63a36925679c5ba8d975650cf903` 增加真实入口交错测试（红日志 `tmp/api-evidence/subtask_legacy_coord_red.log`，PG 四组红灯：旧新建未持名称锁、旧改名未先锁行、旧 addbulk 未持名称锁、导入未持名称锁；SQLite 因 BEGIN 即写锁串行均通过）。
- 修复接线：`ConfigService.Save("clients", ...)` 在任何旧行读取/指纹读取前按稳定 ID 升序锁目标行（SQLite 为 no-op，依赖 BEGIN 写串行）；旧 `ClientService.Save` 的 new/edit 先锁客户行（edit）再取 PG 单一事务名称锁 `LockClientName`，名称校验/写入均在锁内，edit 目标缺失返回 `client #<id> no longer exists` 不再由 GORM Save 复活；addbulk 与全量数组 editbulk 每事务仅取 1 次名称锁，批量名称查询按 400 分块且不再逐人 `Count`，字段对象 `editbulk`（仅限速/上限）不取名称锁；导入真实提交在 `prepare` 前取同一名称锁并在锁内重查幂等记录，写批复用共享 addbulk helper（`lockName=false`，不重复加锁），同键并发重试等待后重放同一批次，不产生重名错误/双写；dry-run、首次命中幂等重放及新 API 已有幂等重放均不取锁。
- 绿证据：`tmp/api-evidence/subtask_legacy_coord_green2.log`（双库四组全 PASS）；定向 race（含旧/新名称锁、导入幂等、旧 bulk）`tmp/api-evidence/subtask_legacy_coord_race_green.log` PASS；`go test ./service -count=1 -timeout 600s` 全包 PASS（`tmp/api-evidence/subtask_legacy_coord_service_full.log`，66.2s）；`go build ./...`、`go vet ./...`、`git diff --check` PASS。测试使用可控事务/锁等待屏障与有界 `select`，无固定 sleep 正确性等待。
- 未声称/后续：05 资源写入与版本应用接线、09 运行时稳定 ID 索引仍在后续轮次；旧路径依赖应用层名称锁+行锁，未新增唯一索引/未改数据库恢复入口，绕过各写入口的直接 SQL 不在协调范围。

### 测试证据返修：真实 PG 锁等待与有界回收（本轮）

- 起点 `0dbaf92c8846a23dfb5d8738add2fb0bc04ccaf7`；本轮只改 `service/client_resource_legacy_coordination_test.go` 与本文档，生产代码/旧测试/schema 未改，未报告生产红灯。
- PG 证明改为本库本轮等待者/阻塞者：名称锁通过 `pg_locks` advisory `classid/objid` 精确匹配 `7283940011223344`，核对 `granted` holder 的 `pid`、等待者 `NOT granted`+`Lock/advisory`、`pg_blocking_pids(waiter)` 包含该 holder 且查询为 `pg_advisory_xact_lock`；客户行锁通过 holder `pg_backend_pid()`/`txid_current()`（或内部 holder 名称锁 pid 的 `transactionid` ExclusiveLock）与等待者 `transactionid` ShareLock、`pg_blocking_pids`、`FROM "clients"`+`FOR UPDATE` 查询绑定，目标行另用独立 `FOR UPDATE NOWAIT` 仅 SQLSTATE `55P03` 判为锁住，缺失行必须返回未锁且无错误；不再用 250ms 超时、全库任意 Lock 或错误即锁住作证。
- SQLite 仅声称实际 `BEGIN IMMEDIATE` 写串行、并发终态与业务守恒：测试专用 ConnPool BeginTx 观察器（仅本轮安装并回收）配合 `sql.DB.Stats().InUse`，条件观测确认等待者已在第二连接进入 `BEGIN` 尝试且尚未完成，再释放持有者；不使用固定 sleep/等待时间作为锁证明，也不将 SQLite 结果表述为 PG 风格锁等待证据。
- 测试库局部 SQL 上限：临时 PG 库执行 `ALTER DATABASE ... SET statement_timeout='5s'`、`lock_timeout='3s'`，关闭空闲池连接并 `SHOW` 核验生效；SQLite 沿用测试 DSN `busy_timeout=10000`；Go 侧操作等待上限 4s、清理上限 12s（覆盖驱动本地 SQL 上限），生产代码未加超时。
- 清理与故障样本：场景统一先构造负载，工作 goroutine 不调用 `t.Fatal`；任一失败释放所有屏障、先回滚测试自开事务、收齐已启动操作后才恢复 SQLite 观察器/logger 并清除全局 hook/交给测试夹具关闭；首错与清理错误用 `errors.Join` 同时保留。`TestLegacyCoordinationFaultCleanupAndRecovery` 在双库验证持有锁且等待者已到屏障时提前返回可正常收尾、PG 名称锁 holder 清空、缺失行 NOWAIT 不误判、首错+清理哨兵均保留，随后同进程正常一对仍通过；因屏障释放与 PG 3s/SQLite 10s 本地 SQL 上限保证驱动调用有界返回，未启用子进程；若后续新增无法依赖驱动上限的场景需另做子进程硬隔离。
- 导入/回滚守恒补核：真实 import 输家校验 outbounds、client_egress_bindings、client_usage、subscription_groups、subscription_members、import_batches 及 import/create 审计均为 0 或不增写；赢家各资源恰好 1 行；并发同键重试两次返回同一 BatchID/客户/订阅 ID，且全部资源与 import 审计仍为 1；先回滚旧改名仅留下 win 的新 API 客户（create 审计 1、失败 edit 审计 0、无额外绑定/订阅）。既有同名拒绝、批量单名称锁/字段级不加锁及 PG 行锁先于名称锁/ID 排序 SQL 断言全部保留。
- 证据：双库定向绿 `tmp/api-evidence/subtask_lockproof_green.log`；`-race` 两轮（本组+导入幂等/并发/旧 bulk 相邻用例）`tmp/api-evidence/subtask_lockproof_race_r1.log`、`subtask_lockproof_race_r2.log` 均 PASS；`go vet ./service`、`git diff --check` PASS；上一轮红灯/合并证据 `subtask_legacy_coord_*.log` 原样保留。未重跑 service 整包/scale/前端/Linux 安装；未改 05/09/恢复入口或新增唯一索引。

### 03/05 A：单客户 Create/Patch/Delete 接入提交后核心应用

- 起点 `34fe094554055f1001575475aa35c81ddd9a6ffb`；本地提交：红灯 `0a69d02a6604a65562bcf21433010f828fc7a3b2`（新增 `client_resource_apply_test.go`）、授权夹具 `04594a6839e1f0256e48ed68b3ab2c525ea4c80c`（仅旧 `TestClientBatchCreateAndExport` 的 `batch-new-b` 补独立合法 mixed 配置，保留随机 UUID 与原断言）、修复 `98cab5377b3c04433630a3bd32e18b8111a800b4`（仅 `client_resource_apply.go`、`client_resource_write.go` 三 CRUD 与新增测试）。
- 事务/应用协议：Create/Patch/Delete 的业务、关系、usage、绑定、脱敏审计、`clientResourceCommit`、`RegisterCoreApplyTx` 同一事务；`RegisterCoreApplyTx` 是提交前最后 DB 操作，提交成功（`clientResourceCommit` 通过）后才 `touchClientResourceLastUpdate` 并 `PublishCoreApply`（遵守 `coreApplyPublishSkipped`；路由类写入先释放生命周期守卫再发布）。提交失败回滚业务/审计/核心待办/版本，不发布、不更新 LastUpdate、不产生授权副作用；提交后 apply 失败保留已提交业务并以 `apply:{state:"failed",version:"<十进制>"}` 返回，不冒充业务回滚，重试 `RetryCoreApply` 仅对账应用且不重复审计。
- `ClientApply` 状态：真实登记版本以规范十进制字符串返回；仅明确 `applied` 返回 applied，已登记未核实返回 pending，确认失败 failed，无核心工作（纯 metadata 或真正 no-op；额度/到期改动按既有执行者处理，不声称 06 已即时结清）返回不带 version 的 notRequired；停核/维护/核心未初始化时实际工作持久登记 pending 版本，启动/看门狗由已提交快照应用并收敛 applied。
- 最小 `CoreApplyRequest`：Create 标定 `IdentityChanged`、实际入站与 `SyncLimits`；Patch 按事务内前后真实状态计算启停/改名/配置与 UUID 的入站并集、固定与动态限制差异，metadata/同值显式字段/同入站/同绑定不产生 pending，凭据或 UUID 变更不设 `RevokeClientIDs`（依赖按入站认证代际撤失效代际）；Delete 保留 `DeleteClients` 返回的受影响入站并标定身份/限制，按事务内真实前后状态（绑定变更、存储路由/出站集合变化，不只看输入字段或 changed 布尔）决定 `ReloadConfig`。
- 临时安全边界（裁决 B）：仅当单客户写实际改变受管路由/出口（新绑、换绑、已绑定改名、删除绑定/`DeleteClients` 路由变化）时，事务内用现有 `lifecycleMu.TryLock` 非阻塞取得排他权，复核核心稳定停核（含未初始化），持锁至事务提交/回滚完成，释放后再发布；核心运行中或锁被占用则整笔回滚并返回 `DEPENDENCY_UNAVAILABLE`（提示需先停核维护），不主动停核/改 maintenance，无审计、版本、发布、LastUpdate 或授权副作用；普通 CRUD 不取该锁，绑定未变编辑/限制/改名（未绑定）/入站/凭据/启停照常走 05。停核/维护时持久登记 `ReloadConfig` 及关联意图，重启加载目标受管路由（真实 mock SOCKS 出口验证绑定、换绑、绑定改名、删除清理与未绑定直连隔离）；运行中安全换绑仍留 05 负责人，本轮不声明支持。
- 证据（本树 `tmp/api-evidence/`）：原双库红 `subtask_apply_red.log`；整包夹具冲突原失败日志 `subtask_apply_service_full.log`（`TestClientBatchCreateAndExport` 在 `batch-new-b` 无 mixed 配置时，后续 DeleteClient 预验真实拒绝，未放宽预验）；定向夹具 `-race` `subtask_apply_fixture_race.log` 双库 PASS；修复后双库定向绿 `subtask_apply_final_targeted.log`（5 项：CRUD 启停/改名/凭据/入站收缩/同名重建/绑定与极限/metadata、维护停核/生命周期占用/路由守卫与真实出口、预验/提交失败回滚、旧生成路由删除守卫、提交后 apply 失败与重试）；定向 `-race` `subtask_apply_final_race.log` 双库 PASS（含 V605、旧/新名称行锁交错、真实争用回归）；V605 `subtask_apply_v605.log`、V604 及 API 相关 `subtask_apply_api_v604.log`、API 整包 `subtask_apply_api_full.log` PASS；`service` 整包 `subtask_apply_service_full_green.log` PASS（双库，58.2s）；`go build ./...`、`go vet ./...`、`git diff --check` PASS。
- 未解边界/下一轮：批创生产接线不在本轮，当前 `ClientBatch` 批创仍可能落入缺失 mixed 等无效配置用户并阻塞后续真实预验；下一轮必须在补预验时用原缺配置输入（batch-new-b 无 config）做双库负例，验证整批提交前拒绝且不留业务、审计、幂等和版本残留，不得以本轮夹具修补代替负例；ClientAction/ClientBatch（幂等、版本）、06C 重置、09 runtime、运行中安全路由换绑、前端均未接通。

### 03/05 A 复核：提交结果不确定、删除路由返回值与测试快照

- 起点 `0faafa0d5f362ce0468574b514878e0c9b1a65b5`；本地提交：红灯 `c2bdf166d42b987659bd001d48b609158b3807e4`（双库真实 commit 成功后再报错）、修复 `d6ceed0db8ea8f2799b1fd80f36e67ca2ae9be9c`（提交分类与单 defer 收口）、修复 `69a6823979913de14ecb92b81038d20f1117896e`（删除复用 `DeleteClients` 返回值与绑定保留出站测试）、测试 `b5b37d0fe65010a78d07602362cd5e3923c51e18`（快照与 Count 错误核对）。
- 提交结果契约：三 CRUD 在 `clientResourceCommit` 报错时调用 `tx.Rollback().Error`；仅 rollback 返回 nil 能证明该事务已回滚，此时保留原 `DB_ERROR`“no changes were committed”；rollback 非 nil（含 `sql.ErrTxDone`，即真实 `tx.Commit()` 已成功但回报丢失）不能推断提交与否，返回脱敏 `COMMIT_UNCERTAIN`（提示先核查持久数据、不可盲重试），不依赖错误字符串分类，不改报成功、不按名称猜归属、不再次提交；三 CRUD 共用单个 defer 在未 settled 时先回滚再释放生命周期守卫，成功提交后释放守卫再发布。
- 回报丢失后持久任务仍可对账：真实 commit 成功后业务/关系/绑定的持久变化、脱敏审计与核心待办版本已在 DB，但本轮不直接 `PublishCoreApply`、不伪造 `LastUpdate`；由现有 `StartCore`/看门狗或 `RetryCoreApply` 应用真实持久任务并收敛 `applied`，不重复写客户/审计、不凭内存 handle 伪造结果。测试双库覆盖 Create/Patch 停用/Delete 丢失回报及停核路由创建（守卫释放后启动加载 `ReloadConfig`），并明确 `LastUpdate` 在未确认窗口内不更新，需后续确认写/人工刷新，非成功确认。
- 删除路由判定：移除 `loadClientDeleteRouteSnapshotTx` 的两次全表 Outbound Count 与两次完整 config SHA256；直接复用 `DeleteClients` 事务返回值 `changed`（`removeClientRoutes` 删除旧生成规则回 true；`cleanupDeletedClientOutbounds` 只要 removed binding 非空即回 true，包括出站仍被 route.final/manual 引用而保留）；保留受管绑定删除、旧生成路由清理、普通未绑定删除断言，并新增“绑定删除但引用出站保留”双库实证：运行核仍 `DEPENDENCY_UNAVAILABLE` 整笔回滚，停核持久登记 `ReloadConfig` 后启动清理绑定并保留被 route.final 引用的出站。
- 测试质量：去掉双 Count 覆盖与忽略错误；所有新增测试 Count 经 `clientApplyTableCount` 检查 `.Error`；`clientApplySnapshot` 以稳定 ID/顺序快照核对 clients、client_inbounds、client_usage、client_egress_bindings、outbounds、changes（审计）；预验失败与提交失败除状态/LastUpdate/identity 外比较前后夹具快照，并单独查孤儿 `client_inbounds`/`client_usage`（`NOT IN clients`）为零；保留 mixed 单项配置授权差异与全部旧断言。
- 证据（`tmp/api-evidence/`）：`subtask_commit_uncertain_red.log`（双库红灯：丢回报被误报 DB_ERROR no changes）；`subtask_commit_uncertain_green1.log`、`subtask_delete_return_green1.log`、`subtask_review_testfix_green1.log`、`subtask_review_final_targeted.log`（双库 7 项定向 PASS）；`subtask_review_race_green.log`（双库 `-race`：新旧 CRUD、路由、锁证据五协调、V605、夹具等 PASS）；`subtask_review_v604_green.log`（V604 写接缝双库 PASS）；`subtask_review_service_full_green.log`（双库 service 整包 PASS，61.6s）；`go build ./...`、`go vet ./...`、`git diff --check` PASS。
- 未解边界：运行中安全换绑/受管路由重建仍按裁决留 05 负责人；`ClientAction`/`ClientBatch` 幂等与版本应用、06C、09 runtime、前端未接；`COMMIT_UNCERTAIN` 需人工/后续读核对，不提供盲重试；批创生产仍可创建缺 mixed 等无效用户并阻塞后续预验，下一轮必须用原缺配置输入做双库负例验证整批提交前拒绝且无业务/审计/幂等/版本残留；本轮未全局改其他写者，也未扩大生命周期锁到普通 CRUD。

### 03/05 A 跨分支复核：移除 V7 已删除冷却清空与只读审计

- 起点 `6047701a080755182cbe2a7c8cde80d0a25f424c`，提交 `e9ed28d86cf8111849cf0377c9eccb0e02ad2100` 仅删除 `client_resource_apply_test.go` 中七处 `v7ClearLeakedStartCooldown(t)` 调用（新七项各一处），不补函数、不改冷却/核心失败时间、不改 production/旧测试；本文件已无该函数引用。旧分支 `integration_05_apply_test.go` 原样保留其定义与两处调用，但本轮未运行它，不让其清空动作参与无冷却证明。
- 双库同进程无冷却证明：命令 `go test -race ./service -run '^(<新七项>|<六个旧: CoreApplyVlessTCPProductionLifecycle、BindingRenameReplaceDeleteAndManualPreservation、ExplicitOutboundDeleteAndRecreateDoesNotInheritBinding、BindingSurvivesOutboundTagRename、ManagedOutboundEditAndNewSafety、DeletingUnboundDefaultCannotMakeBoundOutboundImplicitDefault>)$' -count=2 -shuffle=20261216 -json -timeout 600s`，SQLite 与私有 Unix socket PG17 在同一个测试进程内按固定种子运行两轮，13 个顶层测试×2 轮（两层子测试 sqlite/postgres）全 PASS，退出码 0；未重跑碰运气。日志：`tmp/api-evidence/subtask_nocooldown_race_raw.jsonl`、`subtask_nocooldown_race_stderr.log` 与按后端/轮次标注的 `subtask_nocooldown_race.txt`。
- 只读撤权探针审计（暂不新增 helper，待 05 严格拒绝探针精确 SHA 授权后统一）：以下断言使用 `tryOpenSocks(..., ok)` 或 `exchangeOrClosed(..., true)`；前者把 Dial/超时/读错误/EOF 都当 `ok=false`，后者把写失败或读错误（含 deadline 超时/本地失败）都当已关闭，因此负面断言可能因超时/本地故障假通过，正面 `tryOpenSocks(...); !ok` 也会因本地失败误失败而非误通过：
  - `TestClientResourceApplyCrudRunningCore`：517 `exchangeOrClosed(aliceLong1,true,"alice-long-1-after-disable")`、518 `aliceLong2`、519 `tryOpenSocks(...) if ok`（禁用后拒绝）、559 `exchangeOrClosed(aliceReLong,true,"alice-old-name-carrier")`、581 `exchangeOrClosed(aliceBeforeShrink2,true,"alice-inbound2-after-shrink")`、582 `tryOpenSocks(...) if ok`（移除 inbound2 拒绝）、616 `exchangeOrClosed(aliceRenamedLong,true,"alice-old-credential-stream")`、617/620 `tryOpenSocks(...) if ok`（旧载体/旧凭据拒绝）、641 `exchangeOrClosed(aliceNewCredLong,true,"alice-deleted-stream")`、642/666 `tryOpenSocks(...) if ok`（删除后/同名重建旧凭据拒绝）。
  - `TestClientResourceApplyRouteGuardMaintenanceAndStopped`：1092 `tryOpenSocks(...) if ok`（删除绑定清理重启后拒绝）。
  - `TestClientResourceApplyPrevalidationAndCommitFailureRollback`：1223 `tryOpenSocks(...); !ok`（提交失败后 bob 仍可认证；本地失败会误报测试失败）。
  - `TestClientResourceApplyDeleteLegacyRouteCleanupGuard`：1327 `tryOpenSocks(...) if ok`（旧生成路由删除重启后拒绝）。
  - `TestClientResourceApplyPostCommitFailureRetry`：1505 `exchangeOrClosed(aliceLong,true,"alice-after-failed-delete")`、1506 `tryOpenSocks(...) if ok`、1520 `tryOpenSocks(...) if ok`（删除失败/重试后拒绝）、1551 `exchangeOrClosed(carolLong,true,"carol-after-failed-disable")`、1552 `tryOpenSocks(...) if ok`（停用 apply 失败后拒绝）。
  - `TestClientResourceApplyCommitAckLostUncertainReconcile`：1643 `tryOpenSocks(...) if ok`（丢回报未直接发布）、1698 `tryOpenSocks(...); !ok`（丢回报 patch 未发布撤权，旧授权应仍可用）、1707 `exchangeOrClosed(aliceLong,true,"alice-after-lost-ack-patch-reconcile")`、1708 `tryOpenSocks(...) if ok`（重试后拒绝）、1757 `exchangeOrClosed(carolLong,true,"carol-after-lost-ack-delete-reconcile")`、1758 `tryOpenSocks(...) if ok`（重试后拒绝）。
- 只读检查 ClientAction/ClientBatch 幂等与 05 注册（本轮不写生产）：现状 Action/Batch 均为预查幂等→`db.Begin()`（SQLite 立即写锁；PG 普通事务）→事务内再查幂等→Action 锁客户行（`lockClientResourceRow`）后执行 resetUsage/rotateCredential；Batch create 取 `LockClientName` 单 advisory 后插入客户/关系/绑定/usage，patch/renew/delete 经 `resolveClientTarget`（内存冻结选集）与 `lockAndVerifyClientTargets` 排序行锁（PG）后集合写/删除；随后审计→`insertClientIdempotency`（结果 JSON 含 `Apply` 但无 version）→`clientResourceCommit`；两处都未调用 `RegisterCoreApplyTx`，且当前 commit 错误仍走旧 rollback/conflictResolve 路径而非 COMMIT_UNCERTAIN。
  - 风险与最小方案：`RegisterCoreApplyTx` 必须保持提交前最后 DB 操作，故不能先注册再写幂等；而幂等 row 又需存储真实 version 供重放。并发同键调用仅靠唯一索引和行锁，第二调用可能已执行重复业务/审计后靠唯一冲突回滚（Batch create 在名称锁后未重查幂等，并发同键可能先变 NAME_CONFLICT；Batch selection 过期/缺失也可能在等待后抢先报错）。建议下一轮：在 Action/Batch 取得目标行锁/名称锁后、校验与写业务前，复用同一 actor+key 事务级幂等锁（PG advisory keyed by actor/key hash，SQLite BEGIN 已串行）并重查幂等；对需要核心应用的动作，在写审计/幂等前持同一事务的现有 `lockCoreApplyStateTx` 锁读取当前版本并预测 next version（与 `RegisterCoreApplyTx` 同一事务重入，状态锁一直持到提交），将 pending 与十进制 version 写入幂等结果，仍由 `RegisterCoreApplyTx` 作为最后 DB 操作提交；重放只读持久幂等结果并用 `CoreApplyResultOf`/Store 对账而非重放业务或核心操作，commit 错误统一走 COMMIT_UNCERTAIN 规则。Batch 删除须保留 `DeleteClients` 的 inbound/changed 并对路由变化复用生命周期守卫；Batch create 仍须先补缺 mixed 等配置预验负例并拒绝整批。该方案不新增 schema/不改 05 内部，但幂等锁和状态锁需后续任务授权写入。

### 03/05 A 合入旧路由守卫并统一严格拒绝/长流证据

- 合并提交 `d4286af385e684a513b0440a464250bb33fe5118`：仅 `git merge --no-ff --no-edit 2b531482af59151ac67ba6f02f07d2ded1110246`，双亲 `76536df49bb256c5f8cdcf3b2bc25c0b09c94349` + `2b531482af59151ac67ba6f02f07d2ded1110246`，合并树 `6256f42a007141335324f122b637d710360c1787`；合并前唯一 merge-base `34fe094554055f1001575475aa35c81ddd9a6ffb`，双向去重文件本侧 5/对方 82 无交集；相对对方仅多 API 五文件（docs/100k-api.md、client_resource_apply.go/test、client_resource_write.go、client_resource_batch_test.go），相对 API 侧 82 文件；旧 `v7ClearLeakedStartCooldown` 已消失，21 表断言原样保留。合后先跑双库七项 CRUD + V605 smoke `tmp/api-evidence/subtask_postmerge_smoke.log` PASS。
- 共享守卫统一（`3408825bf5565095b58e7afdef8a7eb8d91123ea`）：删除 `client_resource_apply.go` 重复 `clientRouteWriteGuard`/锁实现，三 CRUD 改由窄 helper 调用 05 `tryAcquireCoreRouteWriteGuard` 并只使用 `coreRouteWriteGuard.release`；拒绝仍返回 `DEPENDENCY_UNAVAILABLE` 且保留 05 可操作维护提示，不按错误字符串猜测；成功取得守卫后持有直至 Commit/Rollback 完成，随后释放再 `LastUpdate`/`PublishCoreApply`；普通未改路由 CRUD 不加锁；未改 05/旧测试/锁序/行锁/身份与回滚语义。
- 严格拒绝与长流探针统一（`eab80981d0fa2418c0b2fae23ebb92b447563bf9`）：本文件全部 `tryOpenSocks` 拒绝断言替换为 `routeGuardCheckRejected(socksPort,targetPort,4s)` 经 `clientApplyAssertTargetRejected`/`clientApplyRejectNewMuxCredential`，原有“本地未连上/协议错/超时/其他 I/O”均作为探针错误而非拒绝；旧同 ID mux 客户端重试仍使用原 `aliceRenamedSocks` 端口，其余新凭据探针按原场景新建；保留两处正向成功 `tryOpenSocks(...); !ok` 断言和同轮正常对照/业务/版本/稳定身份/真实出口。所有 `exchangeOrClosed(true)` 改用 `clientApplyAssertEstablishedStreamClosed`：仅接受原已回显连接的非超时 EOF/ECONNRESET/EPIPE/ECONNABORTED（复用 `routeGuardIsNonTimeoutDisconnect`），显式拒绝本地 `net.ErrClosed`、timeout、短写、不明错误和任何实际回包字节；日志不输出凭据。
- 实测探针输出与边界：双库两轮日志 `tmp/api-evidence/subtask_shared_guard_targeted_race.log` 中 56 次拒绝观测均为有效本地 SOCKS 握手并完成目标 CONNECT 后的非超时连接关闭（41 次 EOF，其余为 `connection reset by peer`），无 timeout/本地关闭/短写/回包字节；40 次已建立长流关闭观测均为读侧非超时 EOF（无写错误）。这些仅报告本地客户端实际观察到的 SOCKS/VLESS 代理关闭或 reset，不将其解释为特定协议内部拒绝原因。
- 定向 `-race -count=2 -shuffle=549` 双库结果：service 正则含七项 CRUD、05 路由守卫/负对照 7 项、V605 2 项、五项真实名称协调，`subtask_shared_guard_targeted_race.log` 118 条 PASS、0 FAIL、0 SKIP；api V604 写接缝/鉴权两项 `subtask_shared_guard_v604_race.log` 20 条 PASS、0 FAIL、0 SKIP；`go build ./...`、`go vet ./...`、`git diff --check` PASS。未跑容量矩阵/整包（按需未触发）。边界：运行中安全换绑/受管路由重建仍归 05 负责人；动作/批量幂等版本仍下一轮；05 严格探针以精确合并 SHA 运行，未另建一套 helper。

### 03/05 B1：ClientAction.rotateCredential 持久版本与幂等对账

- 起点 `a5ad125dabba5734d2e236c0337c2d20e97d2d91`；本地提交：红灯 `520158016b9de81ee00b3c8ad9f629935effa5fa`（新增 `client_resource_action_apply_test.go`）、修复 `b00bb16fffbfc7c6d32e2559e0e167d3e37cfa47`（仅 `client_resource_write.go` ClientAction/rotate 防错、`client_resource_apply.go`、`client_resource_idempotency.go` 与新增测试）。`resetUsage` 业务与旧无版本结果契约、`kickSessions`/`closeSession` 的 `DEPENDENCY_UNAVAILABLE`、Batch/05/schema/API handler 未改。
- `rotateCredential`：沿用旧协议轮换 UUID 与各协议凭据，保留稳定 ID/名称/使能/权威入站关系顺序/订阅 group+member/未知协议自定义配置；所有可达的嵌套协议 `null` 配置明确返回 `CONFIG_INVALID`（不 panic、不静默伪成功）。受影响入站取事务内权威 `loadClientInboundIDs`，登记最小 `CoreApplyRequest{InboundIDs, IdentityChanged:true}`（无关联入口也保留真实身份发布任务，与凭据 Patch 同语义），不设 `RevokeClientIDs`、不 reload、不粗踢整个 ID/其他入口/无关人。返回、审计、幂等结果不写凭据/UUID/config/请求/DSN，仅回显 `credentialRotated:true` 与版本。
- 版本/幂等同事务与锁序：目标行锁后再次核幂等（行锁失败/缺失目标时也复查已删除目标的重放）；完成业务与审计后，紧邻注册前调用现有 `loadCoreApplyStateTx(tx,true)` 在 PG 版本锁或 SQLite 写锁内取 current 并检查 uint64 溢出，用受锁 `current+1` 生成 pending 版本结果写幂等行，`CoreApplyRequest.ExpectedVersion=&current`，最后调用现有 `RegisterCoreApplyTx`（提交前最后 DB 操作），Commit 前仅内存核实际 `handle.Version==predicted && !handle.Noop`，否则回滚。未持行锁等待 `coreCommitMu`、未加新全局锁/第二事务补写/注册后追加 SQL；锁序为行锁→05 状态锁→幂等唯一插入→最后注册（未来 Batch 同样在唯一键插入前取状态锁即可避免状态锁与唯一索引反序；现有 `resetUsage` 不动业务、无状态锁）。幂等插入唯一冲突先回滚再查已提交行：同载荷/同键重放精确返回，异载荷 `IDEMPOTENCY_CONFLICT`，损坏 `IDEMPOTENCY_CORRUPT`；无双重 Rollback、不在开着 tx 时用外部 DB 查询（SQLite 不卡锁）。
- 提交/重放与证据：共用 `clientCommitResourceTxOutcome` 分类；已证实回滚保留 `DB_ERROR`，真实 Commit 丢回报时仅当外部已提交幂等行 actor/键/摘要/结果可验证才确认并返回对账后的持久结果（不 Publish、不 Retry、不写审计/版本、不刷新 LastUpdate，留待 watchdog/StartCore 应用；不确定则 `COMMIT_UNCERTAIN`），不盲重投、不伪造发布。正常 Commit 成功后才 `LastUpdate` 并 `PublishCoreApply` 一次；已提交后 apply 失败返回 `failed+version` 保留业务与审计，重试 `RetryCoreApply` 后重放只读 `CoreApplyResultOf` 对账。所有重放入口先校验 actor/键/请求摘要再解码；旧无版本结果保持旧契约不绑定最新版本；有版本必须是规范正十进制字符串，损坏拒绝；状态映射移除“更高 task 失败推断旧版本失败”：确切失败 failed、未证实/未知/高版本失败覆盖不足 pending、已越过 AppliedVersion 水位且有覆盖证据才 applied。
- 定向验证（`tmp/api-evidence/`）：红 `subtask_action_rotate_red.log`（双库缺版本/预验未接/状态映射红）；绿 `subtask_action_rotate_green1.log`、`subtask_action_rotate_green2.log`、`subtask_action_null_green.log`、`subtask_action_rotate_green3.log`、旧单客回归 `subtask_action_old_regression.log`；最终定向 `-race` 逐项 verbose `subtask_action_final_race_verbose.log`（6 项新 rotate/状态+1 状态单测+6 项旧单客/并发+2 项 V605，双库子项 PASS、0 FAIL、0 SKIP）及 `-count=2 -shuffle=549` 包级 `subtask_action_final_race.log`；API 真实 Token action/重放与 V604 `-race` 逐项 `subtask_action_api_race_green.log`（6 项含双库 panel/token 子项 PASS、0 FAIL、0 SKIP）及 count=2 包级 `subtask_action_final_api_race.log`；`go build ./...`、`go vet ./...`、`git diff --check` PASS。真实 05 双库验证覆盖 VLESS TCP/smux 同 ID 旧 TCP/smux 长流关闭、旧本地 mux 原端口新流与旧凭据严格非超时拒绝（EOF/reset）、新凭据与无关 Bob 长流正常、同 Box 未整核重启；维护/停核/skipPublish、并发同键/异客户端冲突/跨主体/跨动作/改名并发、预验/提交前/apply 失败重试、真正 Commit 丢回报确认与不可确认 `COMMIT_UNCERTAIN`、删除同名重建旧结果、损坏版本与旧无版本重放均有覆盖。
- 已知整包阻塞（按规划裁决仅记录）：按需尝试 `go test ./service -count=1` 失败，日志 `subtask_action_service_full.log`；6 项新轮换+7 项原 CRUD 共 13 顶层/26 双库子项都在 `setupProductionApplyCore` 报 `core did not start from production save`，属已知 V7.6 同型旧 02A 固定监听/自有核清理导致同进程 watchdog cooldown 污染；该日志不能单独证明首次失败原因，也不计为业务通过。未重跑整包、未清冷却/等待/调序/改旧夹具，旧 02A 夹具由 data 独立修复，待夹具修复集成后统一复验。
- 边界：本轮仅 `rotateCredential`；`ClientBatch` 幂等/版本与其余批量路由、`resetUsage` 06 接线、09 runtime、前端仍未接；Commit 丢回报确认结果不伪造发布/不更新 LastUpdate；运行中安全换绑仍归 05 负责人。

### 03/05 B2：批量写版本/幂等接入与有序出站行锁（补充授权）

- 起点 `068d400bef8318e37286e5dc4725809ee3de5a5a`；提交链：红灯测试 `35a8ff80b4e9d0e35534b3535d47fe78f9ee9c81`；特批旧断言 `86849cd3a546bca8965014e7dd7f458a40b78e48`（先保留原失败日志 `tmp/api-evidence/subtask_batch_old_regression1.log`，`batch-add-noop` 原期待 `pending` 与无工作契约冲突，改为严格 `notRequired`+空 Version 并核对 05 水位/pending 未变，保留 `Changed=0` 等原断言）；生产修复 `bff06fdeed375dfce15c237f40ddc5a8813697a9`；测试补齐 `5fa1f476a21bfdf4b988e8d7361cb8748d492702`；测试稳态修正 `282e80267ea6f2ad4bc134504cc691462e36a9a5`；补充出站锁生产 `3b780e14a1a74232e6b16935c541938c99ab650c`、测试 `9c839df8319e122721322da12f3797f10dfea18a`。
- 重放连接风险与共用：抽取 `clientRollbackTxOnce`、`clientTryStoredReplayTx`、`clientReconcileStoredApply`、`clientLookupActionResult`/`clientLookupBatchReplay`，Action 与 Batch 共用 actor+key 空间与摘要校验。幂等命中时先校验摘要/结果（冲突/损坏保留原错误，回滚失败只记录内部错误且不二次 Rollback），显式 Rollback 成功后才从连接池读取 `CoreApplyResultOf`；有界两连接池+占位连接测试（SQLite 与 PG）证明锁后重查分支不再持事务连接读状态。版本必须规范正十进制；旧无版本结果按旧契约透传不绑定当前版本；状态只按确认结果/水位映射 `applied/failed/pending/notRequired`。
- 批量接入：Create/Patch/Renew/ResetUsage/Delete 复用同一事务收口：业务/关系/绑定/usage/审计后按真实差异构造最小 `CoreApplyRequest`；有核心工作时在状态锁内预测 `current+1`、写 pending 版本幂等行、绑定 `ExpectedVersion`，最后 `RegisterCoreApplyTx` 并核 handle 版本；Commit 成功释放守卫再 `LastUpdate`/发布；提交确认失败按 `COMMIT_UNCERTAIN` 仅在持久行可验证时返回重放；真正 Commit 丢回报返回 pending 持久结果且不发布/不刷新 LastUpdate；提交后 apply 失败保留业务与 `failed+version`，重试 `RetryCoreApply` 后重放对账 `applied`。同键并发 create 只创建一组客户/关系/usage/审计/幂等/版本；同键并发 renew 仅续期一次；已删除目标/过期选择重放先命中持久结果不重执行。批量 Create 真实 05 预验拒绝缺 `config.mixed` 的原始 `batch-new-b` 输入（原样还原自 34fe094），双库整批 `CONFIG_INVALID` 且业务/关系/usage/审计/版本/幂等零残留；合法 mixed 正例保留。元数据/无变化补丁与纯 `addDays/addVolume` renew 返回无版本 `notRequired` 且不改 05 状态；启停/真实限制/入站差异登记最小请求（`addInbounds` 无变化不再污染 affected，`removeInbounds` 收齐全旧入站并集）。批量路由变化（create 实际绑定、delete 实际路由变化）复用非阻塞停核守卫，运行中整批 `DEPENDENCY_UNAVAILABLE` 回滚，停核登记 `ReloadConfig` 并真实 mock SOCKS 路由/重启验证；`resetUsage` 保留旧业务/06 未接线；Running live route rebuild 留 05。
- 出站锁（补充授权范围）：`lockClientOutboundRowsTx` 对 outbound ID 复用 `normalizeUintList` 全局去重升序分块，PG `ORDER BY id ASC FOR UPDATE`、SQLite 立即写事务；单创在名称锁后锁/验目标再写绑定；Patch 仅真实新增/改绑时合并旧+新 ID 锁并锁内重读旧 tag/新行最新类型/tag/独占/manual/final，普通备注/限额/同绑定不加锁；批创将原集合读取改为同一次有序 `FOR UPDATE` 锁查询，保留输入顺序与 `items[index]` 错误索引及一对一校验，锁后才写绑定；删除不重复加锁；守卫仍仅 `lifecycleMu.TryLock` 持至事务结束，状态锁最后，不阻塞等 `coreCommitMu`，无新全局/全表锁。
- 验证证据（`tmp/api-evidence/`）：红 `subtask_batch_red.log`（旧实现 create 未 applied/版本、缺 mixed 未拒绝、bound 创建 running 未拒绝、2 连接池 replay 无版本）；原旧断言冲突 `subtask_batch_old_regression1.log`；SQLite 定向绿 `subtask_batch_green4.log`；双库新测试绿 `subtask_batch_new_dual_green2.log`；最终一次定向 `-race -v` service `subtask_batch_final_service_race.log`（84 PASS、0 FAIL、0 SKIP，含 5 项新 Batch、旧批量/选择/名称协调、7 项 Action、旧单条/提交失败/并发、2 项 V605、PG 出站锁 4 子场景）；API Token/V604 `-race` 逐项 `subtask_batch_final_api_race.log`（18 PASS、0 FAIL、0 SKIP）。PG 出站锁证据在日志中逐场景记录 holder pid/xid、waiter pid、`pg_blocking_pids` 的 `Lock/transactionid` 等待及实际 `SELECT ... FROM "outbounds" WHERE id IN (...) ORDER BY id ASC FOR UPDATE`：Create 等待后类型被改 direct 拒 `OUTBOUND_NOT_EXCLUSIVE`；Patch 换绑等待旧目标锁且无关出口控制 Patch 同步成功、锁内旧 tag 取最新并成功换绑；Patch 新目标被删等待后拒 `OUTBOUND_NOT_FOUND` 且旧绑定保留；批量创建按 ID 排序锁但删除目标仍按输入顺序报 `items[1].outboundId`，整批无业务/关系/usage/绑定/审计/版本/LastUpdate/幂等残留。小档 SQL 趋势 `subtask_batch_scale_1000.log`：1/100/1000 目标 SQLite SQL 14/14/24、PG 16/16/26，matched/changed 与响应字节稳定，无逐人查询。
- 边界：仅改新 API 一侧 outbound 锁；05 旧写者/共享删除由 05 树独占，双方真实入口交错留 integration；运行中安全换绑/受管路由重建仍归 05，不声明覆盖；批量 `patch.params.outboundId` 仍拒绝；06C、09 runtime/会话索引、前端未接；未跑 service/api 整包、大容量档、02A 固定监听或全仓 build/vet；未合 main/未推送/未发布/未改版本。

- 组合前收口（测试侧，`7c9e278d6344439c2c62d38dd4baf52e3842968a`，无生产/旧契约改动）：本树 outbound 测试类型改为 `clientAPIOutboundLockHolder` 避免与 05 同包同名冲突；清除批写测试占位与未用 helper；小池重放测试同时覆盖 Batch patch 与 Action.rotateCredential，SQLite 准确标注为 BEGIN 等待后的首次事务内命中路径，PG 由池外独立观察连接核 holder PID/XID、waiter PID、`pg_blocking_pids` 实际等待和目标 `clients ... FOR UPDATE` SQL（锁后重查 occurrence=3），测试专属 GORM query callback 在占位连接取得后才放行重放查询并核 small pool `inUse=2/maxOpen=2`；并发 create/renew、出站锁含无关对照等失败路径先释放/回滚并收齐全部执行者，再恢复全局/夹具，收集超时硬失败。最终一次定向 `-race -shuffle=558`（3 顶层：pool dual + 并发批写 dual + 出站锁 PG）`tmp/api-evidence/subtask_b2clos_targeted_race.log` PASS，未重复整包；PG17 私有 Unix socket 测试服务运行于 077 临时配置、TCP 禁用。

### P0 独占出口：PG 事务级共享/独占路由配置锁

- 起点 `a02199303528841cbd0d220ce1e07f79327aca21`；仅 `git merge --no-ff --no-edit 7ce34afe23ca78fb8305a2692b8389ed2adcdb91`，合并提交 `b91a51ae25a8c4ccdfef6b234433aee576be3f2a`，双亲 `a02199303528841cbd0d220ce1e07f79327aca21` + `7ce34afe23ca78fb8305a2692b8389ed2adcdb91`，合并树 `9bae73e61ce8ab79ac377bda457298ad64d83c21`；合并前唯一祖先 `a021993...`，`git log --no-merges --name-only A..B` 去空去重本侧 0 文件/对方 38 文件、交集 0。原红证据保留于 `/Users/yuzai/Tools/ip_api/backups/s-ui-custom-config-proof-7ce34af/`（10/10 双提交、8/10 实际共享 `EXIT-RG-C`）；根因是旧 config Save/outbound 校验及 API 绑定校验缺少共同锁，`RegisterCoreApplyTx` 版本锁在预验之后不能维持绑定/手工规则/隐式默认不变量。未采用整 API `coreCommitMu` 或进程级互斥。
- 协议：同一安装库复用现有 PG advisory 命名空间 `1414089025` 但独立键 `(1414089025, 6)`（与 05 版本键 5、客户名 bigint 键 `7283940011223344` 均不冲突）；新增 `lockRouteConfigSharedTx`/`lockRouteConfigExclusiveTx`：共享锁 `pg_advisory_xact_lock_shared(1414089025, 6)` 给新增/改变受管绑定或受管客户名的入口，独占锁 `pg_advisory_xact_lock(1414089025, 6)` 给改 config、删除出站可能改变隐式默认、清理旧客户路由/关联出站的事务。SQLite immediate 写事务已串行，helper 为 no-op。锁顺序固定为客户 ID/名称 → 涉及的出站稳定 ID 全局去重升序行锁（保留既有 `ORDER BY id ASC FOR UPDATE`）→ 本路由锁 → 必要时非阻塞 `lifecycleMu.TryLock` → 05 最终版本状态锁；锁持有至事务 Commit/Rollback，不在锁内等待 `coreCommitMu` 或阻塞 `lifecycleMu`；无共享转独占、无持新锁再等逆序行锁、无全局全表锁。
- 参与路径：共享锁用于 API Create 带 outbound、Patch 真实新增/改绑或已绑定客户改名（旧/新 outbound 行锁后，改名只改已绑定名也复核手工 auth_user）、ClientBatch.create 带 outbound（一次有序出站行锁+共享锁，保留输入顺序/错误索引）、旧 outbound edit 命中已绑定行、旧 ClientService.Save 单条/全量 editbulk 的真实已绑定改名、Import `CreateImportBindings` 在已有 config 时（先客户行、出站行锁，再共享锁，复验最新用户/目标名/默认/手工规则）。独占锁用于旧 Config Save `config` 在 strip/校验之前、旧 outbound 删除在取得原行之后/查绑定与下一默认之前、DeleteClient/Batch delete/旧 clients del 的 `deleteClientResources` 在出站行锁之后（fresh 重读当前绑定、核旧精确标签，清理旧客户路由/关联出站后用按规则/标签/用户定向查询复验 route.final/首有效出站/手工规则，不加载全部绑定），以及 Import 缺失/空 config 时入口直接取独占（不共享升级）。只读、无绑定创建、同绑定 no-op、普通限额/备注/入站/凭据动作、无绑定/无旧路由删除、无绑定批创与无绑定 outbound edit 不取此锁；共享参与者之间可并发，不串行无关绑定。
- 验证（`tmp/api-evidence/`）：最终一次定向 `-race -count=1 -v` 日志 `subtask_p0_targeted_race.log` 通过（18 顶层 PASS/55 含子项 PASS、0 FAIL、0 SKIP，含新 4 项 + 原同出站行锁/小池/受管删除/Import/绑定回归）。新增 `service/client_route_domain_lock_test.go`：PG 键/模式证明共享+共享共存、回滚释放、与 key5 独立；实际参与者等待证据逐项记录 holder PID/XID、waiter PID、`pg_blocking_pids`、`Lock/advisory` 与真实锁 SQL（共享参与者 7 项，独占参与者 5 项）；独占锁持有期间读只读/无绑定创建/无绑定删除/已绑定备注与限额/同绑定 no-op/无绑定批创/无绑定 outbound edit 均直接完成；API 绑定冲突（共享锁后校验失败）与 config 校验失败（独占锁后失败）均回滚释放；双库串行拒绝和合法 Import/已绑定改名/手工 auth_user 复核均覆盖。开发探针日志 `subtask_p0_serial_probe2.log`、`subtask_p0_protocol_probe.log`、`subtask_p0_modes_probe.log`、`subtask_p0_release_probe.log`；原回归探针 `subtask_p0_existing_domain_probe2.log`、`subtask_p0_regression_set1.log`、`subtask_p0_regression_set2.log`。`go build ./...` 通过（`subtask_p0_build.log`），`git diff --check` 通过；未跑 service 整包/容量/前端/Linux 安装。
- 未证边界：正式旧 Save/Replace/Import 与新 API 的真实跨入口交错联测由 integration 在合并树上独立完成；本单侧测试覆盖锁模式、fresh 复验、失败释放与串行不变量，不替代该联测。按授权未改 `import_nodes.go`，Import 在调用 `CreateImportBindings` 之前由既有路径读取 base config/插入 clients/outbounds 的窗口不在本次锁入口内，本次保证从 `CreateImportBindings` 入口到事务提交的绑定写与路由约束复验（缺 config 取独占），该既有导入/base-config 组合窗口仍留 integration 观察。未改 `core_apply.go`、旧测试断言、冷却或全局锁；未合 main/未推送/未发布/未改版本。

### P0 收口：路由校验 SQL 批量化、精确标签与锁测试硬隔离

- 起点 `9083d751a5db567c145f99e0c151948d4c74f60c`；提交：红 SQL `e67d615abb2ceb35b08e68b62178c2f927580907`、红精确标签 `339f62419f6a11466731731ee99286688fe79ae9`、共享路由解析/SQL 去重 `2613e5508cb47124941842168a9c06043086d8ba`、守卫/常量清理 `e38e2f5f369d8be673cb445f23bf919a92e659b4`、精确标签修复 `0cade2a1890b73a0da26482aad792cc7fd963df6`、锁测试隔离 `390e6a38f886b0283e261f8e6bd3fd6f59628484`；本单不合并其他 SHA、不改 `database/egress_rules.go`。
- 路由校验 SQL：`validateStoredRouteAgainstCurrentBindingsTargeted` 不再按每条规则 tag/每个 auth_user 循环查询；统一从单一路由解码器 `parseStoredRouteValue` 取 route 定义，复用同一规则约束解析/校验核心（`validateBindingsAgainstManualRules`、prospective binding 校验与删除后校验共享语义/错误文本/规则索引），去重精确 tag/user 引用后按 `chunkStringIDs` 分块 JOIN 查询（LEFT JOIN 保留不完整绑定行并拒绝，未加载全部绑定）。实测双库 1/100/1000 不同引用及重复引用：红日志 `tmp/api-evidence/subtask_p0fix_sql_red.log` 为 5/203/2003 SQL（两库、不同/重复均线性）；绿日志 `tmp/api-evidence/subtask_p0fix_sql_green1.log` 为不同引用 3/3/7（1000 仅 3 个 chunk 查询），重复引用 3/3/3，均含配置读取与 implicit-first 查询。新增 `TestClientRouteDomainDeleteValidationSQLTrend`、`TestClientRouteDomainRouteValidationGuardsDualBackend` 覆盖残存手工/嵌套 auth_user 索引、手工 outbound 精确 tag、空 owner/不完整规则拒绝、删除多候选后隐式默认拒绝并回滚。出站 edit 只保留一次 `isBoundOutbound`，删除冗余查询 helper/常量；API 脱敏错误码/字段错误/索引保留。
- 精确标签：确认旧存量字面空格标签确会绕过/误伤（`route.final` 与手工 `outbound` 被 TrimSpace 后对应到另一行），红日志 `tmp/api-evidence/subtask_p0fix_exact_red.log`：真实 PG17 VLESS 在旧存量 DB 上以 `route.final:" rd-exact-exit "` 指向字面空格 outbound 可正常启动，Bob 实测走 `EXIT-RG-C`；旧代码随后允许 API 绑定同一 padded outbound 重启后 exclusive 与 Bob 均实测 `EXIT-RG-C`（共享独占出口）。修复为对 route.final、路由规则 outbound、managed 生成规则识别、Batch/Patch 约束均按编译期实际字面精确 tag 比较；Patch 锁内旧 tag 不再 TrimSpace；保留新输入既有 TrimSpace 规范化、旧数据不改写/不迁移、前端展示与其他模块公共契约未改；`exactManagedRulePair` 避免把 padded 手工规则误认成另一精确 tag 的托管规则剥离，同时正确剥离 padded 绑定自身的生成规则。双库 Create/Patch/ClientBatch 与 Config Save 行为、精确 managed 规则剥离/手工保留、Patch 改名不误伤均测试；修复后真实 PG17 VLESS 启动与数据面仍实测 `EXIT-RG-C`，API 绑定 padded 目标实测拒绝 `OUTBOUND_CONFLICT`（`subtask_p0fix_item12_green1.log`）。
- 锁测试隔离：`TestClientRouteDomainLockProtocolPG`/`LockModesPG`/`FailureReleasePG` 改用既有 `outboundLockIsolate` 同 race 二进制子进程方案；失败清理先回滚 holder，再等待实际执行者；子进程内未收齐用 `os.Exit(2)` 直接硬退出而不执行 Go defer/t.Cleanup，父进程有界收尸并保留原始输出；key5 独立性改用独立事务 `pg_try_advisory_xact_lock_shared(1414089025,5)`（无 goroutine）；`pg_blocking_pids` 以精确整数数组匹配/SQL 条件核 holder PID，不再用字符串子串。新增 `TestClientRouteDomainCleanupFailureIsolation`：真实业务先进入 route advisory wait（记录 waiter/holder PID 与 SQL），清理释放 route holder 后因真实 key5 锁仍未收齐，子进程输出超时标记并退出非零，父进程验证输出含真实业务等待与释放标记（探针日志 `subtask_p0fix_isolation_probe.log`、最终日志同上）。
- 最终一次定向双库 `-race -count=1 -v` 日志 `tmp/api-evidence/subtask_p0fix_targeted_race.log`：27 顶层 PASS/65 含子项 PASS、0 FAIL、0 SKIP，覆盖本单 SQL/守卫/精确标签/真实 VLESS/锁模式与失败隔离，以及原同 outbound 行锁、小池重放、受管删除/legacy/精确 tag 删除、Import 冲突/重放、绑定改名替换删除回归。`go build ./...` PASS（`subtask_p0fix_build.log`），`git diff --check` PASS；未跑 service 整包/容量/前端/Linux 安装。PG17 私有 UTF8 Unix socket、077 临时配置、禁 TCP、默认持久性未降级，测试服务已停止。
- 未证/边界：真实 VLESS 实测覆盖旧存量 padded `route.final` 的启动/数据面及修复后绑定拒绝，未再单独跑 padded 手工规则的完整 VLESS 数据面（其规则编译路径由同一精确 tag 解析覆盖）；`database/egress_rules.go` 未改，未做旧数据自动 trim/迁移；跨入口完整联测由 integration 在新组合树继续验证；未改其他模块/旧测试/冷却/上游/其他工作树，未合 main/未推送/未发布/未改版本。

### Import HTTP 契约与新版组合联测

- 起点 `b22e64b010b87eee0e9653bb5bd30499a298663e`；提交：红/绿测试 `f5052c58158397b82701e8c73b41b533def3ebc7`、HTTP 映射修复 `44401debe6cced59987ad500594d2fa384c1180d`、本文件。仅改 `api/apiService.go` 的 `writeImportError` 与新增 `api/import_http*_test.go`，未改 service/路由/旧测试/其他模块。
- `writeImportError` 映射：`DEPENDENCY_UNAVAILABLE`（在线核/生命周期忙）与 `DB_BUSY` 同为 503；`COMMIT_UNCERTAIN` 为 500 结果未知，原样保留 `code/message/batchId/retry` 与人工核查/禁止盲重试文本，不改成回滚、不自动补 retry、不新增提交丢失测试 hook；既有 `UNAUTHORIZED`/`BAD_REQUEST`/`IDEMPOTENCY_CONFLICT`/`BATCH_DATA_MISSING`/`BATCH_NOT_FOUND`/`BATCH_FORBIDDEN`/`CORE_APPLY_FAILED`/`BATCH_STATUS_UNSAVED`/`BATCH_CORRUPT`/`DB_ERROR`/`INTERNAL` 与未知码默认 422 保持不变，响应仍为 `{success,msg,obj}`。`TestImportHTTPErrorStatusMappingAndSerialization` 对映射做真实 Gin JSON 序列化测试，覆盖全部既有码、失败结构化脱敏字段与 COMMIT_UNCERTAIN 语义；旧红 `tmp/api-evidence/subtask_import_http_mapping_red.log`（DEPENDENCY_UNAVAILABLE/COMMIT_UNCERTAIN 原为 422），绿 `subtask_import_http_mapping_green.log`。
- 预计算组合树联测：以 `git archive 38c6f3aad6e03eea7c6d2b644b2aa405cfadfe30`（precomputed merge-tree of `007d92c6d975161aa16c0e6eac2f64ba96d22e41` + `b22e64b010b87eee0e9653bb5bd30499a298663e`）解到忽略的 `tmp/p0integ`，叠加本提交的 `apiService.go` 与两个 HTTP 测试文件；叠加补丁 `tmp/api-evidence/subtask_import_http_overlay.patch` SHA256 `636901e6fa470d7a48784fecb56a500555289b495a048bf3a7f87be5f6183913`。未在单分支增加跳过条件：`TestImportHTTPOnlineReject503NoResidueDualBackend` 与 `TestImportHTTPStoppedAuthReplayGetReapplyDualBackend` 明确需新版组合运行，`TestImportHTTPErrorStatusMappingAndSerialization` 当前分支也可运行。
- 组合红 `tmp/api-evidence/subtask_import_http_combination_red.log`：真实双库在线运行核导入旧映射返回 422（应为 503）与映射测试红灯；组合绿 `tmp/api-evidence/subtask_import_http_combination_green_race.log`：最终定向 `-race -count=1 -v` 三测试双库全部 PASS（0 FAIL/0 SKIP）。真实 HTTP 双库覆盖：`/api` 真实登录 Cookie 与 `/apiv2` 真实 DB Token/ReloadTokens 各自鉴权（匿名 import/importBatch/reapply 均 401）；admin 面板与 admin token 在真实 actor 模型下同为用户名 `admin`，同键同载荷跨路由重放同 batch/客户/绑定/订阅且不增业务/审计/版本/LastUpdate；同键异载荷 409；另一管理员 token 与登录 Cookie 对 importBatch/Reapply 均 403 `BATCH_FORBIDDEN` 且无写入；`/api` 与 `/apiv2` 分别成功创建停核 pending 正版本批次；GET importBatch 双路由只读、无上游密码/链接/token；在线自有真实 VLESS 核运行中 import 双路由 503 `DEPENDENCY_UNAVAILABLE`、无业务/绑定/usage/审计/批次/版本/LastUpdate 残留且核 Box 未重启；停核（维护关闭）成功 pending 正版本，显式 Reapply 冷启动同一自有真实回环随机端口 VLESS 核并对账 applied/replayed、业务/绑定/订阅稳定且无新增；已 applied 后重复 Reapply 只读不重启/不增审计/版本；第二批次经 token 创建停核 pending 后显式 StartCore 对账核心状态、再 Reapply 仅补记批次 applied 且不新增版本/审计/业务。所有失败断言的日志均不输出响应原文、token、订阅链接、上游密码或 SQL；未启动真实整面板，未操纵冷却。
- 边界：COMMIT_UNCERTAIN 仅覆盖映射与真实序列化，不编造真实 HTTP 丢提交证据，也未修改/新增服务端 commit 故障 hook；真实丢回报分类由 service 既有测试/组合树验证。临时组合树与补丁仅在忽略 `tmp/`，未合并任何提交；未跑 api/service 整包、容量、前端或 Linux 安装；跨入口完整组合测试由集成下一轮执行；未改版本/main/推送/发布。

## 复现入口

- 启动隔离 PG17（仅私有 Unix socket，禁 TCP）后设置 `SUI_TEST_PG_DSN`；所有测试使用专属临时 SQLite/PG 库与 `SUI_DB_ENV_FILE` 不存在路径。
- 最小回归命令见上；门控入口：`TestClientPageScaleSynthetic`（`SUI_CLIENT_PAGE_SCALE`）、`TestClientBatchScaleSynthetic`（`SUI_CLIENT_BATCH_SCALE`）、`TestClientIdempotencySchemaUniqueRollbackAndBackup`。
- 本分支未合入 main、未推送、未发布、未打标签、未改版本；最终 SHA 与工作区在 worker_done 中报告。
