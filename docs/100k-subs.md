# S-UI Custom 100k｜08 订阅批读、性能与授权隔离执行记录

- 分支/工作树：`beacon8/sui100k-subs`，仅在 Orca 分配的 `sui100k-subs` 工作树操作。
- 第一阶段（08）：起点 `fedb52c`，本地提交 `958d43194250f3c78f74bae8cff87cdad2c0ea8f`。
- 第二阶段 V1（02A 集成适配）：按授权以 `git merge --no-ff` 合入精确 02A 提交 `4e839a8dc1765589c38154cbaaea1badfbd585aa`（父 `fedb52c`），生成合并提交 `26a7c4c`（保留两边历史，未 rebase/cherry-pick/推送/合并 integration 或 main）；适配提交见本分支 `git log -1`（标题：`fix(subs): wire 02A ordered projection into subscription rendering`）。
- 写入范围仍仅 `sub/`、`service/subscription.go`、`service/subscription_batch*`、`docs/100k-subs.md`。未改客户 CRUD、数据模型、备份、核心、API、前端、版本号；未触碰现场库、凭据、2095。

## 1. 02A 语义统一后的真实链路

授权先行、渲染随后，所有订阅入口共用同一份按成员顺序装配的快照：

1. **授权与可用性新鲜校验**：短码 / 旧 `subid+token` 查库校验（`LoadSubscriptionGroupForAccess` / `LoadSubscriptionMemberForAccess`，常量时间 token 比较）；组吊销与成员吊销分别检查，保持“组吊销不影响个人链接”的既有语义；客户启用/停用由投影过滤。授权失败发生在任何缓存查找之前。
2. **单次批量客户投影**：`LoadSubscriptionGroupBatch` / `LoadSubscriptionMemberBatch` 调用 data 的 `service.LoadSubscriptionClientProjection`（按成员顺序传入客户 ID），一次得到启用客户、按 `client_inbounds.position` 排序的启用入站（含 TLS）；不再解析 `clients.inbounds` JSON，也不再逐成员查库。中转绑定/方案、订阅设置各自一次/分块批量读取。
3. **本地链接按 02A 语义现场生成**：`service.SubscriptionLinksForClient` 在同一 service 包复用 `localLinksForClient`、`stripLocalLinks`、`localLinksForClient` 的地址覆盖（`out_json.server` / inbound Addrs）、配置域名回退（`webDomain` 优先，其次 `subDomain`，**不使用也不持久化请求 Host**）与 `subRemarkPrefix` 备注语义。顺序固定为：先按关联顺序生成启用的本地链接，再保留 `clients.links` 中 `external`/`sub` 链接的原始顺序；残留旧 `local` 链接一律剥离，不作为权威来源。`clients.links` 在内存投影中只保留外链，供 JSON/Clash 外链解析，不写回数据库。
4. **中转/视图/格式共用**：中转方案通过 `relayResolver` 在投影入站上覆盖地址；普通、Happ、JSON、Clash、组入口、个人入口、短码、旧 `subid?token=` 和旧 `/sub/<name>` 名称路径、`/sub/view/...` 页面与客户页面线路数都走同一份投影。`sub.GetClientInbounds` 改为调用 data 的 `LoadClientInboundProjection`（启用、position 顺序、含 TLS），不再读旧 JSON。
5. **客户管理页 vs 订阅隔离**：管理详情使用 `projectClientData`（`loadInboundsByIDs(..., false)`，保留停用关联）；订阅使用 `LoadSubscriptionClientProjection`（仅启用投影）。回归测试同时断言停用入站仍在管理投影中（本地链接数 3），但不进入订阅输出（本地链接数 2）。
6. **缓存键在装配后计算**：`subscriptionRenderKey` 基于装配完成的快照计算，覆盖授权对象、格式/客户端变体、设置（含 `webDomain`/`subDomain`/入口/编码/JSON/Clash 选项）、每个有序客户的投影字段（含配置、凭据、用量计数）、已生成本地+外链列表、生效入站（含 TLS 与中转地址覆盖）以及中转 entries 和日期桶。改入站、TLS、凭据、域名、中转、停用/启用、吊销/恢复/轮换/删除后的首个请求即使用新键；旧缓存项不会绕过先行授权校验。缓存仍有字节上限（单条 4 MiB、总计 16 MiB、TTL 15s、LRU 淘汰、同键 singleflight）与外部 `sub` URL 单次渲染去重（外部内容变化由 TTL 约束）。

## 2. 修改文件

- `service/subscription_batch.go`：设置快照（增加 `webDomain` 与 `ProjectionHostname`）、`LoadSubscriptionGroupBatch`/`LoadSubscriptionMemberBatch`（改接 `LoadSubscriptionClientProjection`）、`SubscriptionLinksForClient` / `SubscriptionExternalLinksJSON`（复用 02A 同包辅助函数）、中转批量读取与摘要管理查询。
- `service/subscription.go`：保留原有导出签名，`SubscriptionGroupClients` 分块批量加载。
- `sub/subscription_batch.go`：按成员顺序构造渲染快照（relay 生效入站 + 本地/外链投影），装配后生成缓存键。
- `sub/groupService.go`、`sub/subService.go`、`sub/jsonService.go`、`sub/clashService.go`、`sub/view.go`、`sub/linkService.go`、`sub/relay.go`、`sub/subHandler.go`：接入快照渲染、旧名称路径/JSON/Clash/中转/视图投影、`Cache-Control: no-store` 与 VMess 端口字符串视图解析。
- 测试：`sub/subscription_02a_test.go`（新增 V1 专项回归）、`sub/subscription_batch_test.go`（更新夹具为真实关联投影）、`sub/relay_test.go`、`sub/view_test.go`、`sub/disabled_inbound_test.go`、`sub/dual_db_test.go`（支持私有 socket DSN）。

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
| SQLite | 10 | 7 | 7 | 6 | 919 B | 3,660 B | 2,820 B | 0.42 ms | 0.14 ms |
| SQLite | 100 | 7 | 7 | 6 | 9,199 B | 25,080 B | 20,370 B | 1.61 ms | 0.10 ms |
| SQLite | 1000 | 11 | 11 | 6 | 91,999 B | 239,280 B | 195,870 B | 12.64 ms | 0.09 ms |
| PG 17 | 10 | 7 | 7 | 6 | 919 B | 3,660 B | 2,820 B | 0.36 ms | 0.25 ms |
| PG 17 | 100 | 7 | 7 | 6 | 9,199 B | 25,080 B | 20,370 B | 1.70 ms | 0.19 ms |
| PG 17 | 1000 | 11 | 11 | 6 | 91,999 B | 239,280 B | 195,870 B | 11.55 ms | 0.23 ms |

- 11 条来源是 `LoadSubscriptionClientProjection` 的客户/关联/入站分块（400/块）及 TLS preload，无逐成员 SQL；个人恒为 6。测试断言组 SQL ≤ 20、个人 SQL ≤ 15、1000 相对 10 增量 ≤ 5 且个人热 P95 ≤ 200 ms。
- 缓存上限：`maxBytes=1800, maxEntry=1500` 下 6 个 10 人组最终 `entries=1, bytes=1322, evictions=5`；`maxEntry=100` 时超大响应跳过缓存（`skipped>0, bytes=0`）仍完整返回；同键 20 并发仅渲染 1 次。
- 并发混读组 A/组 B JSON/个人/错误 token 无串订阅。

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

结果：`go test ./sub -count=1`（含 PG 双库全部用例）通过；`go test -race` 目标并发用例通过；`go test ./service -count=1` 通过（service/dual_db_test 原有断言不接受无 host 的 socket DSN，故 service 未设该 DSN，PG 分支其自身跳过；订阅双库由 `./sub` 覆盖）；`go build ./...`、`go vet ./sub ./service`、`git diff --check` 通过。测试前已先写 `TestSubscription02AOrderedRelationsAndCacheInvalidation` 复现失败（输出残留旧 local 与旧外链顺序），适配后 SQLite/PostgreSQL 双库通过。

## 4. 待集成 / 02C 与风险

- **02C 用量**：订阅正文按隐私约束仍不展示流量/配额；当前缓存键已包含客户 `down/up/volume/total` 字段，确保动态用量更新不会命中旧键。若 02C 后正文需要嵌入稳定 ID 的用量投影，需把 data 的用量投影/版本纳入 `SubscriptionLinksForClient` 快照与 `subscriptionRenderKey`。
- **02B/其他模块版本信号**：客户/入站/TLS/中转/设置暂无统一订阅版本号；本实现每次请求重新批量装配并哈希全部依赖，因此首请求即生效但热请求仍需常量级读库；若后续提供版本号可在渲染键中加入版本段以进一步减少读取。
- **外部 `sub` URL**：上游内容无版本信号，跨请求由渲染缓存 TTL（默认 15s）约束；需要更短刷新可后续接入 ETag/Last-Modified。
- **未测**：50,000/100,000 全量规模压测与真实网络外联（按分工由 data/集成统一跑全量）；多实例共享版本总线/缓存一致性；视图 HTML 响应级缓存（当前仅批量化依赖读取）；缓存 RSS 绝对值（以字节统计断言上限）。
- **集成复验注意**：管理/订阅投影必须始终保持“管理含停用关联、订阅仅启用”的分界；旧 `clients.links` 仅允许作为外链来源，不能作为本地链接权威；`service/dual_db_test.go` 的 socket DSN 校验是否统一由集成侧决定。
