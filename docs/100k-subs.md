# S-UI Custom 100k｜08 订阅批读、性能与授权隔离执行记录

- 分支/工作树：`beacon8/sui100k-subs`，仅在 Orca 分配的 `sui100k-subs` 工作树操作。
- 第一阶段（08）：起点 `fedb52c`，本地提交 `958d43194250f3c78f74bae8cff87cdad2c0ea8f`。
- 第二阶段 V1（02A 集成适配）：按授权以 `git merge --no-ff` 合入精确 02A 提交 `4e839a8dc1765589c38154cbaaea1badfbd585aa`（父 `fedb52c`），生成合并提交 `26a7c4c`（保留两边历史，未 rebase/cherry-pick/推送/合并 integration 或 main）；适配提交 `857df74ba6199146e260674f5bf1d7302abe058d`（标题：`fix(subs): wire 02A ordered projection into subscription rendering`）。
- 第三阶段 V2（02C 用量投影与缓存验证）：按授权以 `git merge --no-ff --no-edit` 合入精确 `77e5b11763854ed25597e1a11c6ccaaa302edfd2`（包含 02B/02C 及修复，直接父 `ffc1cb2`），生成合并提交 `35b5fae`；适配提交 `8594acadd44a76c6f9d3b2be17155656ee96c779`（标题：`fix(subs): validate 02C usage projection and keep usage-only cache stable`）。本线只做消费端验证与最小缓存键修正，不代表 data 阶段已验收，未修改 data 文件。
- 第四阶段 V3（08 有效期门禁修复）：起点 `8594aca`；按 `v3-subs.md` 约束未合入新分支；修复“先验证停用和有效期再使用缓存”的缺口，独立提交见本分支 `git log -1`（标题：`fix(subs): fail expired subscriptions before cache use`）。
- 写入范围仍仅 `sub/`、`service/subscription.go`、`service/subscription_batch*`、`docs/100k-subs.md`。未改客户 CRUD、数据模型、备份、核心、API、前端、版本号；未触碰现场库、凭据、2095。

## 1. 02A 语义统一后的真实链路

授权先行、渲染随后，所有订阅入口共用同一份按成员顺序装配的快照：

1. **授权与可用性新鲜校验**：短码 / 旧 `subid+token` 查库校验（`LoadSubscriptionGroupForAccess` / `LoadSubscriptionMemberForAccess`，常量时间 token 比较）；组吊销与成员吊销分别检查，保持“组吊销不影响个人链接”的既有语义；客户启用/停用由投影过滤；**V3 增加请求时有效期校验**：与 `DepleteClients` 同口径 `expiry > 0 AND expiry < now`，仅排除 `expiry=0`（永久账号或 `delayStart && !autoReset` 保存为 0 的正常延迟起算）与 `expiry == now` 边界；`delayStart=true && autoReset=true` 仍可独立配置正有效期且 `ResetClients` 只改 `next_reset` 不延长 `expiry`，因此 `expiry<now` 时同样过期。组批读在内存过滤过期成员（不增 SQL），个人过期返回不存在，混合组保留有效成员原序，全部过期/过期个人 fail-closed。授权与有效期检查发生在任何缓存查找/旧头部返回之前。
2. **单次批量客户投影**：`LoadSubscriptionGroupBatch` / `LoadSubscriptionMemberBatch` 调用 data 的 `service.LoadSubscriptionClientProjection`（按成员顺序传入客户 ID），一次得到启用客户、按 `client_inbounds.position` 排序的启用入站（含 TLS）以及 02C `client_usage` 投影（当期 `up/down=Total-Base`、历史 `total_up/down=Base`、`online_at`，64 位累计）；不再解析 `clients.inbounds` JSON，也不再逐成员查库。中转绑定/方案、订阅设置各自一次/分块批量读取。
3. **本地链接按 02A 语义现场生成**：`service.SubscriptionLinksForClient` 在同一 service 包复用 `localLinksForClient`、`stripLocalLinks`、`localLinksForClient` 的地址覆盖（`out_json.server` / inbound Addrs）、配置域名回退（`webDomain` 优先，其次 `subDomain`，**不使用也不持久化请求 Host**）与 `subRemarkPrefix` 备注语义。顺序固定为：先按关联顺序生成启用的本地链接，再保留 `clients.links` 中 `external`/`sub` 链接的原始顺序；残留旧 `local` 链接一律剥离，不作为权威来源。`clients.links` 在内存投影中只保留外链，供 JSON/Clash 外链解析，不写回数据库。
4. **中转/视图/格式共用**：中转方案通过 `relayResolver` 在投影入站上覆盖地址；普通、Happ、JSON、Clash、组入口、个人入口、短码、旧 `subid?token=` 和旧 `/sub/<name>` 名称路径、`/sub/view/...` 页面与客户页面线路数都走同一份投影。`sub.GetClientInbounds` 改为调用 data 的 `LoadClientInboundProjection`（启用、position 顺序、含 TLS），不再读旧 JSON。
5. **客户管理页 vs 订阅隔离**：管理详情使用 `projectClientData`（`loadInboundsByIDs(..., false)`，保留停用关联）；订阅使用 `LoadSubscriptionClientProjection`（仅启用投影）。回归测试同时断言停用入站仍在管理投影中（本地链接数 3），但不进入订阅输出（本地链接数 2）。
6. **缓存键在装配后计算（V2 修正）**：`subscriptionRenderKey` 基于装配完成的快照计算，覆盖授权对象、格式/客户端变体、设置（含 `webDomain`/`subDomain`/入口/编码/JSON/Clash 选项）、每个有序客户的**渲染相关字段**（Id/Name/Remark/Expiry/Config/外链 Links/投影 Inbounds/UUID）、已生成本地+外链列表、生效入站（含 TLS 与中转地址覆盖）以及中转 entries 和日期桶。V1 曾把整行客户 JSON（含用量、online_at、限额）计入键，导致只改 `client_usage` 也让正文缓存失效；V2 按“正文与 Header 不暴露流量/配额，视图不缓存且每次读新鲜投影”的事实改为显式渲染字段投影并提升内部缓存键格式版本 `subs-render-v3`（未发明任何跨模块数据版本）。改入站、TLS、凭据、域名、中转、停用/启用、吊销/恢复/轮换/删除后的首个请求即使用新键；旧缓存项不会绕过先行授权校验。仅改 `client_usage`（不同时维护旧列）时正文缓存保持命中、响应字节不变；视图仍即时显示新 `online_at`。若未来正文嵌入用量，必须把显式用量投影/版本加入键。缓存仍有字节上限（单条 4 MiB、总计 16 MiB、TTL 15s、LRU 淘汰、同键 singleflight）与外部 `sub` URL 单次渲染去重（外部内容变化由 TTL 约束）。

## 2. 修改文件

- `service/subscription_batch.go`：设置快照（增加 `webDomain` 与 `ProjectionHostname`）、`LoadSubscriptionGroupBatch`/`LoadSubscriptionMemberBatch`（改接 `LoadSubscriptionClientProjection`）、`SubscriptionLinksForClient` / `SubscriptionExternalLinksJSON`（复用 02A 同包辅助函数）、中转批量读取与摘要管理查询。
- `service/subscription.go`：保留原有导出签名，`SubscriptionGroupClients` 分块批量加载。
- `sub/subscription_batch.go`：按成员顺序构造渲染快照（relay 生效入站 + 本地/外链投影），装配后生成缓存键；02C 缓存键使用仅影响正文/Header 的 `subscriptionCacheClient`（排除用量、online_at、配额与限量），并把内部键版本提升为 `subs-render-v3`。
- `sub/groupService.go`、`sub/subService.go`、`sub/jsonService.go`、`sub/clashService.go`、`sub/view.go`、`sub/linkService.go`、`sub/relay.go`、`sub/subHandler.go`：接入快照渲染、旧名称路径/JSON/Clash/中转/视图投影、`Cache-Control: no-store` 与 VMess 端口字符串视图解析。
- 测试：`sub/subscription_02a_test.go`（V1 专项回归）、`sub/subscription_02c_test.go`（新增 V2 用量投影/缓存/恢复/并发回归）、`sub/subscription_batch_test.go`（更新夹具为真实关联投影并调整仅用量更新缓存断言）、`sub/relay_test.go`、`sub/view_test.go`、`sub/disabled_inbound_test.go`、`sub/dual_db_test.go`（支持私有 socket DSN）。

## 3. 回归场景与双库证据

环境：macOS arm64（Apple M5 Pro），Go 1.27.3；SQLite 临时目录；PostgreSQL 17.10 临时集群（私有 Unix socket、`listen_addresses=''` 禁 TCP）。外部订阅测试仅使用 `127.0.0.1` 的 `httptest` 模拟服务，无真实外联与真实凭据。

### V1 专项回归（`sub/subscription_02a_test.go`，SQLite + PG 双库）

`TestSubscription02AOrderedRelationsAndCacheInvalidation` 覆盖：

- 关联 `[12,10,11]` 全启用时 plain 本地链接按 `12 → 10 → 11`（含地址覆盖、TLS SNI、配置域名回退）输出，外链 `ext1/ext2` 顺序保留在其后；故意写入不一致的旧 `clients.inbounds=[11,12]` 与残留旧 local 链接，输出不含旧 local。
- 禁用 11 后输出顺序为 `[12,10]`（外链保留），重新启用后恢复 `[12,10,11]`。
- 与旧 JSON 完全不一致且无旧本地链接（`links=[]`、旧 `inbounds=[999,998]`）的第二个客户，仍仅按关系 `[10,12]` 生成正确本地链接。
- 管理端 `ClientService.Get` 在 11 停用时保留 3 条本地投影（含停用关联），同一时刻订阅只输出 2 条启用本地链接，证明未混用。
- 热缓存后依次修改入站地址、TLS `server_name`、客户凭据、`webDomain`/`subDomain`，下一请求立即反映新值且旧值消失；中转入站在 `TestSubscriptionInvalidationAndAuthorizationIsolation` 中同样即时生效。
- 热缓存后吊销组，首个请求立即拒绝；恢复后正常；个人短码同样遵循关联投影。

`TestLegacyNamePathUses02AProjectionOnBothBackends` 使用真实 `ClientService.Save` 新建客户（`inbounds=[12,10,11]`、外链+残留旧 local），验证旧名称 `/sub/<name>` plain 为 5 行（3 本地+2 外链，按序、无旧 local/请求 Host），旧 JSON/Clash 均含投影 outbounds 与外链。

### 批量查询/性能矩阵（`TestSubscriptionBatchMatrixOnBothBackends`）

SQLite 与 PG 各自初始化独立库，测 10/100/1000 成员组与个人（关系投影真实夹具；捕获 GORM 查询计数）：

| 后端 | 成员数 | 冷 plain SQL | JSON SQL | 个人 SQL | plain 输出 | JSON 输出 | Clash 输出 | 组热 P95 | 个人热 P95 |
|---|---|---|---|---|---|---|---|---|---|
| SQLite | 10 | 8 | 8 | 7 | 919 B | 3,660 B | 2,820 B | 0.27 ms | 0.13 ms |
| SQLite | 100 | 8 | 8 | 7 | 9,199 B | 25,080 B | 20,370 B | 1.90 ms | 0.10 ms |
| SQLite | 1000 | 14 | 14 | 7 | 91,999 B | 239,280 B | 195,870 B | 12.92 ms | 0.09 ms |
| PG 17 | 10 | 8 | 8 | 7 | 919 B | 3,660 B | 2,820 B | 0.47 ms | 0.43 ms |
| PG 17 | 100 | 8 | 8 | 7 | 9,199 B | 25,080 B | 20,370 B | 1.87 ms | 0.31 ms |
| PG 17 | 1000 | 14 | 14 | 7 | 91,999 B | 239,280 B | 195,870 B | 10.92 ms | 0.25 ms |

- SQL 分块精确解释：`LoadSubscriptionClientProjection` 中按客户 ID 分块的查询恰好 3 个——`clients WHERE id IN (...)`、`client_inbounds WHERE client_id IN (...)`、`client_usage WHERE client_id IN (...)`，均 400/块；其余为固定查询。10/100 成员各 1 块 → 8 条；1000 成员各 3 块 → 固定基准 8 + 3*(3-1)=14 条；个人 1 块恒 7。测试按 `3*ceil(N/400)` 上限校验：1000 相对 10 允许增量恰为 6，10 与 100 必须相等，个人各组大小必须相等，无逐成员 SQL；个人热 P95 ≤ 200 ms 断言保留。
- 缓存上限：`maxBytes=1800, maxEntry=1500` 下 6 个 10 人组最终 `entries=1, bytes=1322, evictions=5`；`maxEntry=100` 时超大响应跳过缓存（`skipped>0, bytes=0`）仍完整返回；同键 20 并发仅渲染 1 次。
- 并发混读组 A/组 B JSON/个人/错误 token 无串订阅。

### V2 02C 专项回归（`sub/subscription_02c_test.go`，SQLite + PG 双库）

`TestSubscription02CUsageProjectionCacheAndInvalidation` 覆盖：

- 仅写 `client_usage`（`clients` 旧列故意为错值 `up=999/down=888/total_up=5/online_at=123`）时，`LoadSubscriptionGroupBatch` / `LoadSubscriptionClientProjection` 投影得到 A 当期 30/40、历史 70/80、online_at 1800000000；B 的累计/历史使用 `1<<40`、`1<<35` 量级（超 32 位）无截断；管理端 `ClientService.Get` 同口径。到期（Header `expire=1900000000`）、`volume`、`maxConns`、`ipLimit` 保持原值。
- 预热组 plain/JSON/Clash/Happ、组旧 token、个人 plain/JSON/旧 token、旧名称 `/sub/<name>` plain/JSON/Clash、中转组及视图后，只通过 `database.ApplyClientUsageDelta` 修改 `client_usage`（不改旧列）：响应正文与 Header 逐字节不变，`subscriptionCache` 渲染次数不增加且命中次数增加（不为用量改动不必要地废正文缓存）；客户端视图 `上次在线` 立即更新为新的 usage `online_at`；响应 Header 无 `upload/download/total`，正文无流量字段。
- `ResetClientUsage` 后投影当期归 0、历史推进为 105/127；再增量 +7/0（online_at 更新）后投影当期 7/0、历史 105/127、累计 112，缓存仍保持命中。
- 普通编辑通过真实 `ClientService.Save` 提交零计数字段：usage 行（Total=112/Base=105）不变；非渲染字段编辑不废正文缓存，Remark 编辑立即刷新个人标题/正文但 usage 不变。
- 同名删除重建：旧个人短码首个请求 404，旧 usage 行清理，新客户新 ID 零用量且 `online_at=0`；新组/个人短码正常、视图显示“暂无记录”，不继承旧量。
- 热缓存后轮换成员短码/组吊销首个请求即失败/恢复后正常；`RestoreBackup` 恢复旧 `.suibak` 后 A/旧名称客户的 usage 行、投影、正文与 Header 均回到备份值（不显示备份后被修改的 700/800/900/1000 或新 online_at），视图显示恢复后的 online_at，全程未手工清缓存。
- 中转绑定组在用量更新前后正文不变且缓存命中；旧名称路径同样覆盖。

`TestSubscription02CGroupColdHotSQLAndUsageOnBothBackends` 在 10/100/1000 成员组各写入独立 64 位用量（BaseUp `1<<33` 起、BaseDown `1<<34` 起）并测量：

| 后端 | 成员数 | 组冷 SQL | 组热 SQL | 个人冷 SQL | 个人热 SQL | 输出字节 | 首个投影用量（up/down/total_up/total_down/online_at） |
|---|---|---|---|---|---|---|---|
| SQLite | 10 | 8 | 8 | 7 | 7 | 1,228 | 100 / 50 / 8589934592 / 17179869184 / 1800000000 |
| SQLite | 100 | 8 | 8 | 7 | 7 | 12,268 | 同上 |
| SQLite | 1000 | 14 | 14 | 7 | 7 | 122,668 | 同上 |
| PG 17 | 10 | 8 | 8 | 7 | 7 | 1,228 | 同上 |
| PG 17 | 100 | 8 | 8 | 7 | 7 | 12,268 | 同上 |
| PG 17 | 1000 | 14 | 14 | 7 | 7 | 122,668 | 同上 |

- 冷/热 SQL 相同（缓存命中仍需新鲜授权与投影以核对键）；SQL 仅按上述 3 个 400/块 ID 查询增长（10/100 为 8，1000 为 8+6=14，断言按分块上限而非 +10/+12 宽松值），个人 SQL 恒 7 不随组成员数增长；测试同时校验组内每个成员用量独立不串且 64 位不截断。

### V3 有效期门禁回归（`sub/subscription_expiry_test.go`，SQLite + PG 双库）

真实复现（修复前）：启用仍为 `true` 的过期客户经旧名称路径 GET 返回 200 完整 JSON（含 `vless://`/外链）；热缓存后将可控时钟推进越过到期边界（DB 行不变、同一日期桶、未清缓存），组入口仍返回预热的过期成员正文。原因：`LoadSubscriptionClientProjection` 与旧路径 `getClientBySubId`/`getClientByID`/`getData` 只校验 `enable`，请求时无有效期过滤，缓存键只随 DB 字段变化，定时任务未跑时旧缓存仍可用。

修复范围（仅订阅写区）：

- `service/subscription_batch.go`：新增 `SubscriptionClientExpired`（精确谓词 `expiry > 0 && expiry < now`，零值/永久与 `expiry==now` 有效，不对 `DelayStart` 设例外）；新增 `LoadSubscriptionGroupBatchAt`/`LoadSubscriptionMemberBatchAt` 接收调用方时钟，在 `LoadSubscriptionClientProjection` 之后内存过滤过期成员并记录 `ExpiredClients`，无额外 SQL；旧导出函数保留并以当前时间包装。
- `sub/groupService.go`、`sub/subscription_batch.go`、`sub/view.go`：统一请求时钟（`subscriptionNowUnix`，测试可替换；缓存 TTL 仍用真实墙钟）；组/个人/视图/成员详情先校验有效期再生成快照与缓存键；混合组仅保留有效成员并保序；组无有效成员且存在过期客户返回 404，个人过期返回 404；视图不再返回过期凭据。
- `sub/subService.go`、`sub/jsonService.go`：旧名称、旧 token、legacy JSON/Clash/Happ、HEAD/GET 全部在加载客户后校验有效期，保持既有 400 `Error!` / 404 `Not Found` 错误格式；不改变独立组/个人吊销语义、管理端可见性、数据库契约或定时任务。

测试覆盖（`base=1800014400` 固定正午时钟，+11s 仍同日期桶；现有夹具 1.9e9 绝对时间仍为未来，未弱化断言）：

- `TestSubscriptionExpiryAvailabilityOnBothBackends`：启用=true 的过期客户在短码、旧 token、旧名称、个人/组、HEAD/GET、视图/成员详情、plain/JSON/Clash/Happ 均拒绝且无 `Subscription-Userinfo`/`Profile-Title` 旧头部与凭据；混合组 3 成员仅保留有效 2 人且原序，组头有效到期取有效成员最小值；全过期组 GET/HEAD/旧 token/视图/成员详情 404；`expiry=0` 永久、`delayStart=true` 延迟起算、`expiry==now` 边界均可用，时钟 +1s 后边界客户才过期。
- `TestSubscriptionHotCacheCrossesExpiryAndRenewalOnBothBackends`：预热组/个人/短码/旧 token/旧名称/视图后仅推进时钟跨到期边界（不改 DB、不手工清缓存、不跨日期桶），过期请求在任何渲染前失败（`Renders` 不变），混合组与视图只保留长期成员并刷新 Header，长期个人保持热缓存命中；续期（只改 `expiry` DB 值）后组/个人/旧 token/旧名称/视图首个请求即恢复且顺序正确。

### 已执行命令与结果

```bash
# 隔离 PG17 私有 socket（禁 TCP）
PGROOT=$(mktemp -d /tmp/sui100k-subs-pg-v1.XXXXXX)
export LC_ALL=C LANG=C
/opt/homebrew/bin/initdb -D "$PGROOT/data" -U yuzai --auth=trust --no-locale -E UTF8
mkdir -p "$PGROOT/sock"
cat >> "$PGROOT/data/postgresql.conf" <<EOF
listen_addresses = ''
unix_socket_directories = '$PGROOT/sock'
fsync = off
synchronous_commit = off
EOF
/opt/homebrew/bin/pg_ctl -D "$PGROOT/data" -l "$PGROOT/pg.log" start

SUI_TEST_PG_DSN="postgres://yuzai@/postgres?host=$PGROOT/sock" \
  go test ./sub -count=1
SUI_TEST_PG_DSN="postgres://yuzai@/postgres?host=$PGROOT/sock" \
  go test -race ./sub -run 'TestSubscription|TestSearchMembers' -count=1
go test ./service -count=1
go build ./... && go vet ./sub ./service && git diff --check
/opt/homebrew/bin/pg_ctl -D "$PGROOT/data" stop
```

结果（V1）：`go test ./sub -count=1`（含 PG 双库全部用例）通过；`go test -race` 目标并发用例通过；`go test ./service -count=1` 通过；`go build ./...`、`go vet ./sub ./service`、`git diff --check` 通过。测试前已先写 `TestSubscription02AOrderedRelationsAndCacheInvalidation` 复现失败（输出残留旧 local 与旧外链顺序），适配后 SQLite/PostgreSQL 双库通过。

结果（V2，02C 合并后）：`SUI_TEST_PG_DSN=... go test ./sub -count=1`（全部子测试 SQLite+PG）通过；`go test -race ./sub -run 'TestSubscription|TestLegacyNamePath|TestSearchMembers|TestCustomer|TestRelay' -count=1` 通过；`go build ./...`、`go vet ./sub ./service`、`git diff --check` 通过；`go test ./service -count=1` 首轮出现 data 既有 `TestConfigSaveRejectsManagedRuleChangesAndSharedOutbound/sqlite` 临时目录清理失败，单测复跑通过（本线未改 service 测试或数据代码，记录为 data 侧待集成复验项）。

结果（V3，有效期门禁）：先写 `sub/subscription_expiry_test.go` 在未修复代码上复现失败（过期旧名称 GET 200 返回完整 JSON；跨到期边界后热缓存仍返回旧组正文），修复后 `SUI_TEST_PG_DSN=... go test ./sub -count=1` 全部 SQLite+PG 通过；两个新增有效期测试双库通过；`go test -race ./sub -run 'TestSubscription|TestLegacyNamePath|TestSearchMembers|TestCustomer|TestRelay' -count=1` 通过；`go build ./...`、`go vet ./sub ./service`、`git diff --check` 通过；SQL 批读仍为 8/8/14（个人恒 7），无逐成员 SQL。未跑 data 的 service 全套（按要求交由 data）；未测真实 10 万规模/生产时钟边界并发滚动过期。

## 4. 待集成 / 剩余缺口与风险

- **02C 用量消费结论**：订阅正文与 Header 按既有隐私约束不展示流量/配额；`LoadSubscriptionClientProjection` 已正确携带 `client_usage` 的当期/历史/总量/online_at 投影，V2 缓存键已收敛为渲染相关字段，因此只改 `client_usage` 不再不必要地淘汰正文缓存，而视图每次读取新鲜投影。若后续订阅正文需要嵌入用量，需要显式加用量投影/版本到 `subscriptionRenderKey`，不得直接恢复整行客户 JSON 哈希。
- **02C 数据侧验收/06 持久化**：02C 仍保留 `SaveStats` 每周期全量 `id/name` 快照与内存 pending 窗口，10 万活跃规模与异常退出重放由 data 后续/06 负责；本线未改 data，仅验证消费端与缓存。恢复旧备份/迁移后的用量正确性依赖 data 备份注册与投影，本线回归仅覆盖同库 `.suibak` 恢复路径。
- **02B/其他模块版本信号**：客户/入站/TLS/中转/设置暂无统一订阅版本号；本实现每次请求重新批量装配并哈希全部依赖，因此首请求即生效但热请求仍需常量级读库；若后续提供版本号可在渲染键中加入版本段以进一步减少读取。有效期门禁不依赖后台 `DepleteClients` 是否已跑：请求时按同一谓词过滤，但过期客户在定时任务运行前仍保持 `enable=true`（管理端可见性未改），此为本线刻意保持的原业务口径。
- **外部 `sub` URL**：上游内容无版本信号，跨请求由渲染缓存 TTL（默认 15s）约束；需要更短刷新可后续接入 ETag/Last-Modified。
- **未测**：50,000/100,000 全量规模压测与真实网络外联（按分工由 data/集成统一跑全量）；多实例共享版本总线/缓存一致性；视图 HTML 响应级缓存（当前仅批量化依赖读取）；缓存 RSS 绝对值（以字节统计断言上限）。
- **集成复验注意**：管理/订阅投影必须始终保持“管理含停用关联、订阅仅启用”的分界；旧 `clients.links` 仅允许作为外链来源，不能作为本地链接权威；`service/dual_db_test.go` 的 socket DSN 校验是否统一由集成侧决定。
