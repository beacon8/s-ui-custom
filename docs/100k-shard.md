# S-UI Custom 100k｜10 双节点归属、迁移与故障切换小样

- 工作树/分支：`beacon8/sui100k-shard`，起点 `a8d3969a59f23f39d70e2b1d6b80257c3925886f`；`2c2a1ff`、`b0a48ef` 后续提交，并按授权以 `--no-ff` 合入 `78c3cba` 稳定 ID 历史，合并树 `dffe422271be73195e88712209cce2f6a25bd972` 与预测一致。
- 源码范围仅 `internal/sharding/`、`service/shard_settlement_test.go` 和本文档；未改生产服务、入口、schema、账本或真实节点。
- 验证范围：本机 macOS arm64、Go 1.27.3，仅本树私有 SQLite、PG17 私有 Unix socket（禁 TCP）和回环随机端口合成数据，无外网和真实容量数据。

## 1. 小样组成

`internal/sharding/` 只依赖 Go 标准库，包含：

- **控制面 `Coordinator`**：保存当前唯一归属 `client -> (node, generation, egress, lease)`、跨客户独占 `egress -> client` 预留表；每次指令使用本实例单调递增 `Seq` 和唯一 `ID`。
- **节点 `Node`**：独立入口 HTTP 监听和签名的控制 HTTP 监听，只持有本节点控制密钥与自己范围内的最小授权 `Grant`（稳定 client ID、凭据 SHA-256、绑定出口、代次、租约、剩余配额）。节点没有数据库句柄、DSN 或管理员凭据。
- **控制通道 `HTTPControlClient`**：标准库 `HMAC-SHA256` 覆盖方法、路径、目标节点、时间戳、随机 nonce 和请求体哈希；节点检查时间窗、常量时间签名及 nonce 防重放。
- **节点入口转发**：客户端 `Authorization: Bearer <token>` 按凭据哈希定位唯一稳定 client ID，只转发到独占绑定的 `Egress`；客户端 `Authorization` 不转发给出口；无默认/共享/回退出口；`CheckRedirect=ErrUseLastResponse` 不自动跟随 3xx。
- **在途排空与冻结快照**：节点按 `(client, generation)` 记录 `inflight`。`OpIsolate` 立即拒新，但只在 `inflight == 0` 且无歧义时冻结 `finalUsage` 与 `finalRemainingQuota` 并 `Settled=true`。请求体同步读完（小样上限 1 MiB）；请求体读失败、连出站失败、响应复制失败、客户端取消/超时均标记该代次 `Ambiguous`，永久阻断切换直到真实对账，不伪造已结清。线上模式 `countingConn.Close` 先停止新读写，再关闭底层并等待已有 Read/Write 退出和计数完成才标记连接关闭；关闭错误或等待超时按 `wire_close_failed`/`wire_lifecycle_unsettled` 阻断确认。有限额度客户在同客户同代次间共享可用额度，不再用 `quotaBusy` 拒绝正常并行：普通 body 口径在请求体发出前和响应每块写前原子预留、写失败/短写退回未用部分；真实 tracker 线上口径在 `countingConn` 读写边界按可用字节预留并在短读/写退回未用部分，额度不为负；底层读长度在调用前按剩余预算与有界块（64 字节）裁剪，绝不先读再看额度，发送写入按有界块逐段预留，阻塞读不会独占全部余额饿死同连接写；`n>0` 可随额度错误返回，EOF/零长度保持兼容。额度不足时请求不完整成功（中途截断连接并标记歧义，后续 `quota_exhausted`），不再传完整响应后事后截 0；-1 仍无限、0 直接禁止。失败/断联歧义后有限配额拒绝继续服务（`quota_exhausted`）。
- **中心结算适配 `AccountingUsageConfirmer`**：只接受 `CommittedSettlementProof`，逐项核对客户、节点、代次、上下行用量、数据库目标地址、已提交批次/摘要、traffic_checkpoints 与历史行；同键重试返回同一真实批次派生回执，同键不同用量返回 `settlement_conflict`，缺失/不匹配返回 `settlement_proof_invalid`。`SettlementProofSource` 必须幂等，不得用模拟 ID 或显示名推断身份。
- **稳定回环入口 `StableEntry`**：固定回环地址先按凭据哈希认证稳定 client ID，再每次经 `EntryResolver` 解析当前归属节点入口，不跟随 3xx；不是生产订阅/入口实现。
- **边界接口**：`UsageConfirmer`/`SettlementProofSource` 为中心计费边界（测试用真实 `TrafficAccounting` 桥接）；`EntryResolver` 为入口边界；剩余配额仍是 `Grant` 本地快照，节点转发后扣减，非中心配额预留。

## 2. 迁移、排空、配额与独占出口语义

1. `Assign` 原子预留出口并下发 gen1 `activate`，收到核对后的节点确认才记录归属；定义性节点拒绝只释放自己的占位/出口，结果未知保留占位和出口，不误删他人占用；实际生效时经签名 `Status` 对账恢复。
2. `Assign`/`Migrate` 禁止跨客户占用同一出口（节点也拒绝为另一活跃客户安装重复出口）。`Migrate` 启动时原子预留目标出口，旧出口保留到切换完成；失败、确认失败、激活未知/待恢复期间旧与新出口保持同一客户预留，完成后释放旧出口。
3. `Migrate` 串行执行：先查询/发送 `isolate`；节点拒新后若在途未清只返回 `Draining=true, Settled=false`（协调面 `old_node_draining`），任何重试、`ResumeMigration`、延迟/丢失 ACK 都只能从签名 `Status` 重查：`Settled=true` 后才取得最终快照；存在歧义返回 `old_usage_ambiguous` 且不确认、不启动目标。
4. `UsageConfirmer.Confirm` 仅在拿到 `Settled` 快照后调用并返回非空回执；随后目标 `activate` gen+1。**迁移没有充值权**：有效配额取最终可信旧剩余额度与目标上限的严格较小值；`-1` 只与 `-1` 组合仍为无限，任一侧为 `0` 结果为 `0`，`0` 永不变成无限。
5. **状态/ACK 校验**：协调面核对 `Status`/`ACK` 的客户、节点、代次、指令 ID/序号/操作、状态标志一致性、非负用量，以及冻结剩余额度必须精确等于 `起始配额 - 最终成功字节`（`-1` 仅保持 `-1`）。不匹配/歧义返回 `invalid_snapshot`、`ownership_conflict` 或对应歧义错误，不确认也不更新归属；目标已因丢失 ACK 激活时也只能从签名 `Status` 核对冻结字段后恢复。
6. 控制面失联时节点只在有效租约内服务，过期 `lease_expired`，不回退默认出口；旧节点未确认隔离/结清前目标不得激活，不会双活。控制恢复后可 `ResumeMigration` 或 `Renew`。
7. 节点拒绝旧序号/旧代次、同指令重放、错误归属节点、过期租约、缺失/非法出口、活跃重复出口、跨租户凭据哈希冲突、上一代未结清时激活；控制面拒绝无签名/错签名/nonce 重放。

## 3. 运行与验证

```bash
go vet ./internal/sharding
go test -race -count=1 -v ./internal/sharding
go test -race -count=1 -shuffle=1 ./internal/sharding
# 私有 SQLite + 私有 PG17 Unix socket（无 TCP），非空 SUI_TEST_PG_DSN 不回显
SUI_TEST_PG_DSN="postgres://postgres@localhost:5432/postgres?host=<private-socket-dir>&sslmode=disable" \
  go test -race -count=1 -v ./service -run '^TestShardSettlementRealAccountingBothBackends$'
git diff --check
```

- `node_lifecycle_test.go`：确定性阻塞连接证明旧 `countingConn.Close` 竞态已修（Close 返回但活跃 Read/Write 未退出时 meter 不关闭、计数为 0；释放后先计数 5/3 再关闭，关闭错误保留）；充足额度 200 下两个并行请求均成功并按实际 14 字节扣减；小额度 15 下两个并行 10 字节响应合计只交付 15 字节（一个完整成功、一个截断失败并标记歧义），剩余 0 且后续 `quota_exhausted`；有限配额断联歧义后不继续服务；线上 `countingConn` 读写边界按余额裁剪底层读取（12 字节写方只读 10 字节，关闭回收余 2 字节）、短读 5 字节退回 11 字节预留、阻塞大读不饿死同连接 5 字节写并最终按 5+20 扣减。
- 小样主用例 `TestSampleTwoNodeOwnershipForwardAndMigrate`：两用户、两节点、三个不同回环出口，真实经节点入口转发到出口并核对 marker、隔离旧节点、换节点、跨租户不串出口。
- 排空/取消/上传失败/独占出口/稳定入口/重复迁移/延迟与丢失确认等原 15 项仍通过；新增 `quota_validation_test.go`：配额取严表、已消耗与排空中最后字节扣减后迁移、目标上限更严、旧耗尽 0 不因目标 `-1` 复活、目标上限 0 生效、冻结快照重试不变、迁移激活指令重放被拒且配额不被重置、超限请求 429 且不触达出口；ACK/Status 逐项篡改（客户/节点/代次/指令/序号/操作/冻结标志/额度/负用量/歧义）均阻断确认与目标激活。
- `settlement_test.go`：中心适配器逐项拒绝未提交/身份/用量/数据库目标/批次摘要/checkpoint/历史不完整，幂等重试、冲突拒绝、并发单飞和缺失来源拒绝。
- `service/shard_settlement_test.go`（SQLite + 私有 PG17 双后端 `-race`）：单客户独立真实 `core.SessionTracker` 通过 `Node.SetEgressDialer` 把旧节点同一 HTTP 请求的真实线上字节（可变长上传/回复内容，含线上头，非固定 3/4）引到 tracker 连接后再交给真实回环出口并返回用户；出口和用户分别收到确切可变内容，tracker 批次增量与节点冻结线上字节严格相等（无第二条等长补数）。数据库预置非零累计/历史基线（100/40 与 1000/2000），`verifyDatabase` 只比较本次增量。覆盖：绑定缺失拒绝；提交前失败不确认不激活且用量/历史/checkpoint 不前移；提交后丢确认不激活目标且已提交用量/历史仅一次；错误数据库目标拒绝后复用 `AlreadyCommitted` 不双扣；目标激活后剩余额度 = 初始 2000 − 实际线上字节，目标后续真实回环请求只再扣其自身负载；适配器幂等重试、篡改用量 `settlement_conflict`、错误节点/代次拒绝；删除同名重建新稳定 ID 无旧用量、旧 `client/<id>` 历史保留、旧证明不能确认到新 ID。
- `TestShardSettlementExplicitModeReceiptsBothBackends`（双库）：历史关闭（真实 tracker 5/7 字节、非零基线 50/60）与零流量两种真实 `TrafficAccounting` 结算分别只接受显式 `HistoryDisabled` / `ZeroTraffic` 可靠回执，DB 增量正确且不写/不伪造历史行；去掉显式模式标志的证明被适配器拒绝。

## 4. 未覆盖与精确缺口（下一步生产接入）

- **节点/代次绑定缺口**：06 的 `TrafficBatch`、`traffic_checkpoints`、spool 与 `stats` 只持久化 tracker `Instance`/批次/摘要/稳定 client ID/字节/目标 DB，不保存 shard `NodeID`、`Generation` 或请求次数。适配器要求证明携带这些字段，缺失即拒绝（有测试）；双库测试在采样时用进程内显式 `shardTrackerBinding` 绑定该单客户 tracker 到 `(node-a,gen1)`，生产必须新增持久化绑定记录/日志（不改 schema 现状下未接通）。
- **真实节点流量接入边界**：小样通过可选 `SetEgressDialer` 把节点实际线上字节绕经真实 tracker 再连回环出口，并等待连接生命周期关闭后才冻结；双库测试证明同一请求内容/线上字节只计一次且 tracker/节点/数据库增量一致。生产仍需由真实旧节点连接/核心 tracker 消费者直接采样，不能靠测试侧桥接；跨进程持久证明（重启后仍能把 node/generation 绑定到 tracker 批次）仍缺 schema，仅进程内显式绑定被验证，绑定缺失按失败关闭。
- 请求次数 `Usage.Requests` 仅用于排空观察，现有 tracker/批次不持久化请求数，适配器回执只绑定已结算线上字节，不把请求数写入计费回执。历史关闭/零流量只在显式可靠回执下允许，否则拒绝迁移；未新增 schema 持久化该模式或节点/代次绑定。配额已改为共享预留/退未用与实际字节扣减（非事后截 0），但仍是单节点本地内存台账，不是中心跨节点配额预留；部分响应截断会标记歧义阻断迁移，生产需中心配额预留/结算与完整流式失败语义。
- 本小样仍是单进程内存控制面/节点状态，无持久化、选主或高可用；`Ambiguous` 代次不能自动清除。排空按 HTTP 请求计数，非完整连接/会话协议层 drain；请求体为 1 MiB 内存副本；本地配额扣减非并发预留。
- 未做真实公网出口、Linux 安装包兼容性、容量/性能验证；未改生产入口、订阅、cron 或默认计费消费者。
- 回退：新增代码位于独立 `internal/sharding/`、新增测试 `service/shard_settlement_test.go` 与本文档；未接入生产路径，不接入即无运行时影响。
