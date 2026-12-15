# S-UI Custom 100k｜08 订阅批读、性能与授权隔离执行记录

- 分支/工作树：`beacon8/sui100k-subs`，起点 `fedb52c376f671ff3b647cbc15a93b41f25d4f6b`，仅在 Orca 分配的 `sui100k-subs` 工作树修改。
- 写入范围：`sub/`、`service/subscription.go`、新增 `service/subscription_batch.go`、`sub/subscription_batch.go`、`sub/subscription_cache.go`、`sub/subscription_batch_test.go`、`docs/100k-subs.md`。未改客户 CRUD、数据模型、备份、核心、API、前端、版本号。
- 状态：实现、隔离双库定向测试、竞态测试与文档已完成；本地提交（未推送、未合并）。

## 1. 真实路径与逐成员 SQL 定位

已核对以下入口，均复用同一套 `SubService`/`JsonService`/`ClashService`/`LinkService` 渲染器并保持原有导出签名：

| 入口 | 旧问题 | 现行为 |
|---|---|---|
| `/sub/:name`（旧客户端名） | 单客户查询；保留旧行为与 `legacySubscriptionBlocked` 保护 | 保持原有导出与 400 行为，新增 `Cache-Control: no-store` |
| `/sub/:name?format=json|clash|happ` | 单客户查询；外部 `sub` 链接按 URL 重复请求 | 渲染设置一次读取；单次渲染内外部 URL 取数合并 |
| `/sub/g/:shortcode` 与 `/sub/g/:subid?token=` | 每成员 `GetClientInbounds`（含 TLS preload）2 次、禁用入站查询 1 次、每成员 `newRelayResolver` 1 次绑定+每绑定 1 次方案、每客户设置查询 | 组级批量：成员 1、启用客户分块 `IN`（400/块）、入站+TLS 分块 1 组、禁用 tag 1、中转绑定 1+方案分块 1 组、设置 1 |
| `/sub/c/:shortcode` 与 `/sub/c/:subid?token=` | 成员行重复读取 2 次，入站/中转/设置逐项查询 | 单次鉴权后集中批量装配；SQL 固定约 6 条，与组成员数无关 |
| `/sub/view/g/...`、`/sub/view/c/...`、`/view/g/.../member/:id` | 逐成员重新查中转/禁用/入站/设置计算线路数 | 视图按组批量装配，线路数一次计算；成员详情只渲染所选客户 |
| 中转方案 | 每绑定一次 `First` 查方案 | `WHERE id IN (...)` 分块批量读取，保留绑定/线路顺序 |
| 外部链接 `sub` | 同组每成员重复 HTTP 拉取 | 单次渲染 `externalMemo` 按 URL 合并（成功与失败都只取一次）；跨请求由渲染缓存 TTL 约束 |
| 管理摘要 `GroupSummary`/`ListGroups` | 每成员/每组查询 | 客户分块批量读、成员数单条 `GROUP BY` |

授权检查**先于**依赖装配与缓存查找：

1. 短码/旧 `subid+token` 查库校验（`LoadSubscriptionGroupForAccess` / `LoadSubscriptionMemberForAccess`），常量时间比较 token；组吊销、成员吊销分别检查，保持既有语义“组吊销不影响个人链接”。
2. 组成员仅保留 `enable=true` 且仍存在的客户；个人路径要求成员未吊销且客户启用。
3. 装配当次请求的新鲜依赖快照（客户、链接投影、入站/TLS、禁用 tag、中转、设置）。
4. 用“授权对象 + 格式/客户端变体 + 全部依赖摘要”生成缓存键；未命中才渲染并缓存。
5. 轮换、吊销/恢复、禁用/启用、删除、改链接/配置、改中转方案、停用入站、动态用量变化都会改变授权结果或摘要，下一请求立即生效；旧响应不会绕过授权。

## 2. 批量装配与集成接线

新增 `service/subscription_batch.go`：

- `LoadSubscriptionGroupBatch(db, group, needInbounds)` / `LoadSubscriptionMemberBatch(db, member, needInbounds)`：集中装配 `SubscriptionBatchData`（成员、有序客户、链接投影、禁用入站 tag、按客户分组的有序启用入站、中转 entries、设置快照）。
- `SubscriptionGroupClients` 保留原签名，内部改用分块批量客户加载；`LoadSubscriptionClientsByIDs`、`SubscriptionGroupMemberCounts` 供管理摘要批量使用。
- `LoadRelayEntriesByGroup`：绑定 1 次 + 方案分块 `IN`。
- `LoadDisabledInboundTags`：请求级一次查询。
- `LoadSubscriptionSettingsSnapshot`：订阅相关设置一条 `SELECT`，缺失键回退 `defaultValueMap` 且不写入默认值（避免请求路径并发写设置表）。

**待集成（data 分支）**：`loadSubscriptionClientLinks` 与 `loadSubscriptionClientInbounds` 是仅有的旧 JSON 列读取点，也是接线点。合入 data 后把这两个函数改为读取其有序 `client_links` / `client_inbounds`（按位置顺序）投影；`loadSubscriptionClientInbounds` 仍负责按去重 ID 分块批量取入站及 TLS。当前为保持旧输出兼容，入站按 inbound id 升序；data 接入后改为 `client_inbounds.position` 顺序。订阅正文当前有意不展示流量/配额（沿用隐私约束）；若集成后正文引入用量，必须把 data 的稳定 ID 用量快照/版本纳入 `subscriptionRenderKey` 的客户摘要（当前已把 `Down/Up/Volume` 计入客户 JSON 摘要，动态用量更新也会立即刷新键）。未新增任何表、双写或伪造数据层接口。

**待集成（跨模块版本信号）**：客户编辑、入站修改/禁用、中转方案、设置等模块当前未发布订阅版本号。本实现不假设存在版本钩子，而是每次请求读取新鲜快照并把全部渲染依赖哈希进缓存键；因此改动即时生效，但热请求仍需执行上述常量级批量 DB 读取。若后续核心/数据层提供订阅版本，可在 `subscriptionRenderKey` 增加版本段以跳过重复读取与哈希。外部 `sub` 链接内容无上游版本信号，由单次渲染合并 + 进程缓存 TTL（默认 15 秒）约束；后续可接入 ETag/Last-Modified 缩短。

## 3. 渲染合并与有界缓存

`sub/subscription_cache.go`：

- 默认上限：单条 `4 MiB`、总计 `16 MiB`、TTL `15s`；超限条目跳过缓存但正常返回响应；总字节超限按 LRU 淘汰并统计 `evictions`。`entry size = body + key + headers`。
- 并发相同渲染键用 singleflight 合并：只有一个 goroutine 执行渲染，其余等待同一结果；错误不缓存。
- 缓存键 `subscriptionRenderKey` 包含：版本前缀、授权对象（组 ID 或成员/组/客户 ID）、格式（`plain/json/clash/happ`，即客户端变体）、日期桶（`subShowInfo` 到期天数）、设置快照（含域名/路径/URI、编码、JSON/Clash 扩展、UDP/分组选项等）、组 ID/名称、每个有序客户的完整字段（含配置、用量、过期、链接投影）及入站/TLS/禁用 tag/中转 entries。因此不同授权对象、组、格式、域名/入口设置、中转不会串缓存；旧缓存项不会绕过先行的授权失败。
- 日志：沿用 `subscriptionLogger` 的 `g/c` 短码脱敏；新增代码不打印 token、短码或完整订阅链接；组/个人/旧订阅响应均带 `Cache-Control: no-store`。
- 进程缓存仅在本进程有效；测试中可重置。多实例部署时各实例独立缓存且按授权/新鲜摘要校验，无共享状态。

## 4. 隔离测试与证据

环境：macOS arm64（Apple M5 Pro），Go 1.27.3；SQLite 临时目录；PostgreSQL 17.10 本地临时集群（私有 Unix socket、`listen_addresses = ''` 禁 TCP、路径 `/tmp/sui100k-subs-pg.*`，测试后停止清理）。外部订阅测试仅访问 `httptest` 本地模拟服务（127.0.0.1），无真实外联与真实凭据；合成地址使用 `192.0.2.0/24`、`198.51.100.0/24`。

新增测试：`sub/subscription_batch_test.go`

- `TestSubscriptionBatchMatrixOnBothBackends`：SQLite + PG 各测 10/100/1000 成员组与个人，记录冷/热延迟、SQL 数、输出字节、线路顺序与个人隔离；个人热请求 30 样本 P95 断言 ≤ 200 ms。
- `TestSubscriptionExternalLinkMemoAndTTL`（双库）：本地模拟外部订阅，10 成员共享 URL 单次渲染仅 1 次请求；缓存命中不重复请求；TTL 过期后重新拉取并更新内容；JSON 渲染每渲染仅 1 次外部请求。
- `TestSubscriptionInvalidationAndAuthorizationIsolation`（双库）：跨组/跨个人/错误 token/组 token 解锁个人均失败；热缓存后改链接、改动态用量、改中转方案、停用/启用入站、轮换组/成员短码与 token、吊销/恢复成员与组、禁用/启用客户、删除成员行，下一请求立即反映；组吊销不影响个人链接保持原语义。
- `TestSubscriptionCacheBoundsAndClientVariants`（双库）：小字节上限触发 LRU 淘汰且总字节不超限，超大条目跳过缓存仍成功返回；HTTP 覆盖旧 `/sub/:name` 与 group/personal 的 `sing-box`/Clash/Happ/未知 UA、显式 `format` 覆盖、`Vary: User-Agent`、`no-store`、旧 `subid?token=` 路径与短码内容逐字节一致、旧名对已导入成员仍 400。
- `TestSubscriptionRenderCacheCoalescesAndIsolatesConcurrentRequests`（双库）：20 并发相同键只渲染 1 次；12 并发混合组 A/组 B JSON/个人/错误 token 无串订阅、无错误。
- `TestSubscriptionAdminSummariesBatchOnBothBackends`（双库）：450 成员 `GroupSummary` 5 条 SQL。

实测结果（最新一轮，测试日志原始值；单进程本地测试，非生产压测）：

| 后端 | 成员数 | 冷 plain SQL | JSON SQL | 个人 SQL | plain 输出 | JSON 输出 | Clash 输出 | 组热 P95 | 个人热 P95 |
|---|---|---|---|---|---|---|---|---|---|
| SQLite | 10 | 6 | 7 | 6 | 459 B | 6,460 B | 4,960 B | 0.16 ms | 0.12 ms |
| SQLite | 100 | 6 | 7 | 6 | 4,609 B | 53,080 B | 41,770 B | 1.15 ms | 0.08 ms |
| SQLite | 1000 | 8 | 9 | 6 | 46,549 B | 519,280 B | 409,870 B | 8.67 ms | 0.08 ms |
| PG 17 | 10 | 6 | 7 | 6 | 459 B | 6,460 B | 4,960 B | 0.54 ms | 0.29 ms |
| PG 17 | 100 | 6 | 7 | 6 | 4,609 B | 53,080 B | 41,770 B | 1.02 ms | 0.29 ms |
| PG 17 | 1000 | 8 | 9 | 6 | 46,549 B | 519,280 B | 409,870 B | 6.91 ms | 0.22 ms |

- 组 SQL 仅因客户分块（>400/块）从 6 增到 8/9，不随成员数线性增长；个人 SQL 恒为 6。
- 缓存上限测试：`maxBytes=1800, maxEntry=1500` 下 6 个 10 人组最终 `entries=2, bytes=1284, evictions=4`；`maxEntry=100` 时超大条目 `skipped>0`、`bytes=0`，响应仍完整返回。

### 复现命令

```bash
# 1) 本分支必要测试（SQLite + 隔离 PG Unix socket）
PGROOT=$(mktemp -d /tmp/sui100k-subs-pg.XXXXXX)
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

# 2) 定向新测试 + 竞态
SUI_TEST_PG_DSN="postgres://yuzai@/postgres?host=$PGROOT/sock" \
  go test -race ./sub -run 'TestSubscription|TestSearchMembers' -count=1 -v

# 3) service 测试（注：service/dual_db_test.go 原有断言不接受无 host 的 socket URL，本线不改其测试文件，故 service 不设该 DSN 跑，PG 分支其自身跳过；双库订阅验证由 ./sub 覆盖）
go test ./service -count=1

# 4) 静态检查与清理
go build ./... && go vet ./sub ./service && git diff --check
/opt/homebrew/bin/pg_ctl -D "$PGROOT/data" stop
```

已执行结果：`go test ./sub -count=1`（带隔离 PG DSN）通过；`go test -race ./sub -run 'TestSubscription|TestSearchMembers' -count=1` 通过；`go test ./service -count=1` 通过；`go build ./...`、`go vet ./sub ./service`、`git diff --check` 通过。测试辅助 `sub/dual_db_test.go` 仅放宽 `SUI_TEST_PG_DSN` 校验以允许 `?host=/socket` 私有 socket URL（仍兼容原 TCP URL）。

## 5. 未测与风险

- 未在 50,000/100,000 真实数据规模或真实网络压测（按分工由 data/集成统一跑全量）；本线实测上限为 1,000 成员组与 450 成员摘要。
- 未验证多实例共享缓存/版本总线（当前每实例独立，依赖内容键正确性）。
- 外部订阅 URL 上游内容变化最多延迟一个 TTL（默认 15s）；数据库内的授权、配置、中转、入站改动为首请求即时生效。
- 视图 HTML 未做响应级缓存（仅批量化依赖读取）；个人/组订阅渲染缓存按字节和 TTL 有界，未测 RSS 绝对值（以 `stats.Bytes` 断言字节上限）。
- 未改前端/API/数据模型/核心；集成时需按第 2 节接入 data 的有序入站/链接/用量投影并补跨模块版本信号（如需进一步降热请求读取成本）。
