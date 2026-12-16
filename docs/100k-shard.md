# S-UI Custom 100k｜10 双节点归属、迁移与故障切换小样

- 工作树/分支：`beacon8/sui100k-shard`，起点 `a8d3969a59f23f39d70e2b1d6b80257c3925886f`（在 `2c2a1ff` 上继续）。
- 新增范围仅 `internal/sharding/` 和本文档；未改生产入口、`core`、`database`、路由配置、订阅、版本号，也没有接入真实数据库或节点。
- 验证范围：本机 macOS arm64、Go 1.27.3，仅本树代码、回环随机端口、合成凭据与合成用户/出口，无外网和真实容量数据。

## 1. 小样组成

`internal/sharding/` 只依赖 Go 标准库，包含：

- **控制面 `Coordinator`**：保存当前唯一归属 `client -> (node, generation, egress, lease)`；每次指令使用本实例单调递增的 `Seq` 和唯一 `ID`。同时保存跨客户独占的 `egress -> client` 预留表。
- **节点 `Node`**：独立入口 HTTP 监听和签名的控制 HTTP 监听，只持有本节点控制密钥与自己范围内的最小授权 `Grant`（稳定 client ID、凭据 SHA-256、绑定出口、代次、租约、剩余配额）。节点没有数据库句柄、DSN 或管理员凭据。
- **控制通道 `HTTPControlClient`**：标准库 `HMAC-SHA256`，签名覆盖方法、路径、目标节点、时间戳、随机 nonce 和请求体哈希；节点检查时间窗、常量时间签名及 nonce 防重放。测试只使用回环 HTTP。
- **节点入口转发**：客户端使用稳定凭据的 `Authorization: Bearer <token>`；节点按自己的凭据哈希定位唯一 stable client ID，只转发到该客户独占绑定的 `Egress`（`host:port`）。客户端 `Authorization` 不会转发给出口。不存在默认、共享或回退出口；事件路径设置 `CheckRedirect = ErrUseLastResponse`，出口返回 3xx 时原样回传，不自动跟随到别的目标。
- **在途排空与最终快照**：节点按 `(client, generation)` 登记 `inflight`。`OpIsolate` 立即拒绝新入口请求，但只在 `inflight == 0` 且记账无歧义时冻结 `finalUsage` 并标记 `Settled=true`。请求体在连出站前同步读完（小样上限 1 MiB），请求体读失败、连出站失败、响应复制失败、客户端取消或超时均标记该代次 `Ambiguous`，不伪造已结清，永久阻断切换直到真实对账处理。
- **稳定回环入口 `StableEntry`**：固定回环地址先校验凭据哈希得到稳定 client ID，再每次通过 `EntryResolver` 解析当前归属节点入口，不跟随 3xx。用于验证迁移前后客户访问地址不变；不是生产订阅或入口实现。
- **尚未接通的边界**：
  - `UsageConfirmer`：旧代次用量结清的显式小接口。生产实现必须按 `(client, node, generation)` 幂等持久确认后返回非空回执；目前只有测试里的 `memoryConfirmer` 模拟替身，只记录最终快照并返回合成回执，不代表真实计费结清。
  - `EntryResolver`：已认证稳定 client ID 到当前归属节点入口的解析接口。`Coordinator.Entry` 是本小样的测试实现/替身；生产需由订阅与稳定入口层实现，不能按源 IP 哈希或随机四层均衡分配归属。
  - 剩余配额只是 `Grant` 中的本地快照，节点在转发后扣减；不是中心配额或真实计费结算。

## 2. 迁移、排空、独占出口与故障处理语义

1. 初始 `Assign` 先原子预留出口再下发 gen1 `activate`，收到节点确认后才记录归属；节点只保存本节点客户的最小授权。定义性节点拒绝释放自己的占位和出口；结果未知时保留占位与出口预留，禁止另一客户复用，也绝不误删其他客户占用；若节点实际已生效则通过签名 `Status` 对账恢复。
2. `Assign`/`Migrate` 禁止两个客户占用同一出口（节点也拒绝为另一活跃客户安装重复出口）。`Migrate` 启动时原子预留目标出口，旧出口保留到切换完成；失败、确认失败、激活结果未知或待恢复期间旧与新出口都保持同一客户预留，不会被误释放；完成后释放旧出口（目标与旧相同时保持）。
3. `Migrate` 串行迁移：先查询或发送 `isolate`；节点先拒新，若仍有在途则只返回 `Draining=true, Settled=false`，协调面返回 `old_node_draining`，不确认、不启用目标。任何重试、`ResumeMigration`、延迟 ACK 或丢失 ACK 都只能从签名 `Status` 重查：在途归零并 `Settled=true` 后才取得最终快照。存在歧义计量返回 `old_usage_ambiguous` 并阻断切换。
4. `UsageConfirmer.Confirm` 仅在拿到 `Settled` 最终快照后调用并返回非空回执，随后目标节点才 `activate` gen+1；只有收到目标确认或从签名 `Status` 核到目标已激活（且目标旧代次未隔离激活等冲突会被拒绝）才更新中心归属。延迟/丢失确认不会重放已生效旧指令。
5. 控制面失联时节点只在有效租约内服务；租约过期返回 `lease_expired`，不回退默认出口；旧节点未确认隔离与结清前目标节点不得激活，因此不会双活。控制恢复后可 `ResumeMigration` 或 `Renew`。
6. 节点拒绝：旧序号/旧代次指令、同指令重放、目标节点不匹配、已过期租约、缺失或非法出口、另一客户活跃出口、重复占用其他租户凭据哈希、上一代未结清时的重新激活；控制面拒绝无签名、错误签名、重用 nonce。

## 3. 运行与验证

```bash
go test -race -count=1 -v ./internal/sharding
go vet ./internal/sharding
go test -race -count=1 -shuffle=1 ./internal/sharding
git diff --check
```

可运行主小样为 `TestSampleTwoNodeOwnershipForwardAndMigrate`：合成用户 Alice/Bob、节点 `node-a`/`node-b`、三个不同回环出口，真实经节点入口转发到出口 HTTP 回环并核对 marker；随后把 Alice 迁移到另一节点的新回环出口，验证旧节点拒绝、Bob 不受影响和跨租户不串出口。

新增/覆盖矩阵：

- `TestInFlightDrainFinalSnapshotBlocksSwitch`：真实回环响应屏障；在途请求经 POST 传送请求体并流式响应，旧出口只发前半段时 `Migrate`/重试/`Resume` 只得到 draining，不确认不激活；最后字节到达后冻结最终请求数/上下行字节，恢复迁移才确认并切换。
- `TestCanceledInFlightBlocksSettlement`：客户端取消后响应复制失败进入歧义状态，切换与恢复均返回 `old_usage_ambiguous`，不确认不激活。
- `TestRequestUploadFailureBlocksSettlement`：请求体未完整上传导致歧义并阻止切换，旧出口零触达。
- `TestExclusiveEgressReservations`：两人同出口拒绝、并发预留仅一人成功、节点侧活跃出口唯一约束。
- `TestMigrationEgressReservationsOnFailureAndUnknownOutcome`：确认失败、目标激活结果未知、定义性激活拒绝时旧与新出口预留都保持同一客户且不误释放，未知结果经状态对账完成且不重发激活。
- `TestAssignEgressReservationFailureAndUnknownOutcome`：Assign 定义性失败只释放自己的预留；结果未知保持预留不可被抢；丢失 ACK 经状态恢复。
- `TestProxyDoesNotFollowEgressRedirect`：出口 302 原样返回，不自动访问重定向目标，且不泄漏客户端凭据。
- `TestStableEntryKeepsClientAddressAcrossMigration`：固定回环入口按已认证身份解析当前归属，迁移前后客户访问地址与 token 不变；待迁移时同地址 fail-closed；跨租户不串出口。
- 原有 7 项仍通过：双节点分配与换节点、控制面失联/租约恢复、本地配额、延迟隔离确认与重复迁移、用量确认失败恢复、丢失确认状态对账、旧指令/重放/错误归属/缺失出口/控制面认证拒绝。

## 4. 未覆盖与下一步生产接入

- 本小样是单进程内存控制面和内存节点状态，节点重启不恢复本地授权；未实现控制面持久化、选主或高可用。`Ambiguous` 代次只能由真实账务对账处理，不提供伪造清除入口。
- 排空按 HTTP 请求在途量计数，非完整连接/会话协议层 drain；请求体为样本上限内的内存副本。生产需把连接/会话撤销、流式计量、超时与真实 tracker/账务对齐，并在旧节点确认隔离与结清前保持阻断。
- 配额扣减和用量是本地样本计数，并发在途可能短暂超出；生产需由中心配额/账务预留和幂等结清接管。未做真实公网出口、Linux 安装包兼容性、容量或性能验证。
- 生产接入点：`UsageConfirmer` 接现有记账/结清事务；`EntryResolver`/`StableEntry` 的稳定身份解析接订阅和稳定入口；`NodeTransport` 替换为带 mTLS 或现有认证能力的真实控制通道；客户端凭据校验接现有凭据代次能力；`Assign/Migrate` 的来源、稳定 `client_id` 与独占出口绑定取现有数据库业务层，不把节点接入中心数据库。
- 回退：本线只新增独立 `internal/sharding/` 与本文档，未被生产入口引用；不接入即无运行时影响。收益与风险尚未经过真实多节点/真实出口验收，不能把本小样当作容量或生产结清证明。
