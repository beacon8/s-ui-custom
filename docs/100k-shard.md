# S-UI Custom 100k｜10 双节点归属、迁移与故障切换小样

- 工作树/分支：`beacon8/sui100k-shard`，起点 `a8d3969a59f23f39d70e2b1d6b80257c3925886f`。
- 新增范围仅 `internal/sharding/` 和本文档；未改生产入口、`core`、`database`、路由配置、订阅、版本号，也没有接入真实数据库或节点。
- 验证范围：本机 macOS arm64、Go 1.27.3，仅本树代码、回环随机端口、合成凭据与合成用户/出口，无外网和真实容量数据。

## 1. 小样组成

`internal/sharding/` 只依赖 Go 标准库，包含：

- **控制面 `Coordinator`**：保存当前唯一归属 `client -> (node, generation, egress, lease)`；每次指令使用本实例单调递增的 `Seq` 和唯一 `ID`。
- **节点 `Node`**：独立入口 HTTP 监听和签名的控制 HTTP 监听，只持有本节点控制密钥与自己范围内的最小授权 `Grant`（稳定 client ID、凭据 SHA-256、绑定出口、代次、租约、剩余配额）。节点没有数据库句柄、DSN 或管理员凭据。
- **控制通道 `HTTPControlClient`**：标准库 `HMAC-SHA256`，签名覆盖方法、路径、目标节点、时间戳、随机 nonce 和请求体哈希；节点检查时间窗、常量时间签名及 nonce 防重放。测试只使用回环 HTTP。
- **节点入口转发**：客户端使用稳定凭据的 `Authorization: Bearer <token>`；节点按自己的凭据哈希定位唯一 stable client ID，只转发到该客户独占绑定的 `Egress`（`host:port`）。客户端 `Authorization` 不会转发给出口。不存在默认、共享或回退出口。
- **尚未接通的边界**：
  - `UsageConfirmer`：旧代次用量结清的显式小接口。生产实现必须按 `(client, node, generation)` 幂等持久确认后返回非空回执；目前只有测试里的 `memoryConfirmer` 模拟替身，只记录本地观测并返回合成回执，不代表真实计费结清。
  - `EntryResolver`：已认证稳定 client ID 到当前归属节点入口的解析接口。`Coordinator.Entry` 是本小样的测试实现/替身；生产需由订阅与稳定入口层实现，不能按源 IP 哈希或随机四层均衡分配归属。
  - 剩余配额只是 `Grant` 中的本地快照，节点在转发后扣减；不是中心配额或真实计费结算。

## 2. 迁移与故障处理语义

1. 初始 `Assign` 下发 gen1 `activate`，收到节点确认后才记录归属；节点只保存本节点客户的最小授权。
2. `Migrate` 只做串行迁移：先查询或发送 `isolate` 隔离旧节点当前代次，拿到节点确认的旧用量快照；旧节点隔离后拒绝新入口请求。
3. `UsageConfirmer.Confirm` 返回非空回执后，才允许目标节点 `activate` gen+1。目标节点先查询/确认是否有不确定的旧状态；只有收到目标确认或从签名的 `Status` 核到已激活，才更新中心归属。
4. 延迟/丢失确认通过签名 `Status` 对账恢复，`ResumeMigration` 不会重发已生效的旧指令；重复 `Migrate` 返回 `migration_in_progress`（已完成则 `already_owner`）。
5. 控制面失联时节点只在有效租约内服务；租约过期返回 `lease_expired`，不回退默认出口；在旧节点未确认隔离和结清前目标节点不得激活，因此不会双活。控制恢复后可 `ResumeMigration` 或 `Renew`。
6. 节点拒绝：旧序号/旧代次指令、同指令重放、目标节点不匹配、已过期租约、缺失或非法出口、重复占用其他租户凭据哈希；控制面拒绝无签名、错误签名、重用 nonce。已隔离或租约过期均不触达出口。

## 3. 运行与验证

```bash
go test -race -count=1 -v ./internal/sharding
go vet ./internal/sharding
go test -race -count=1 -shuffle=1 ./internal/sharding
git diff --check
```

可运行主小样为 `TestSampleTwoNodeOwnershipForwardAndMigrate`：合成用户 Alice/Bob、节点 `node-a`/`node-b`、三个不同回环出口，真实经节点入口转发到出口 HTTP 回环并核对 marker；随后把 Alice 迁移到另一节点的新回环出口，验证旧节点拒绝、Bob 不受影响和跨租户不串出口。

覆盖矩阵：

- `TestSampleTwoNodeOwnershipForwardAndMigrate`：分配、每节点最小授权、节点确认、当前归属入口、真实回环 marker、旧节点隔离、换节点、跨租户/错误凭据。
- `TestControlPlaneDisconnectLeaseExpiryAndRecovery`：控制面失联、有效租约内继续服务、过期拒绝、无默认出口、不双活、恢复迁移与 `Renew`。
- `TestLocalQuotaStopsForwardingWithoutControlPlane`：本地配额耗尽后在控制面失联下继续拒绝。
- `TestDelayedIsolationAckAndDuplicateMigration`：旧节点已隔离但确认延迟时不提前激活/结清，重复 `Migrate` 被拒绝。
- `TestUsageConfirmationFailureAndResume`：旧用量确认失败时旧节点保持隔离、目标不激活；重复迁移不发额外指令；重试成功。
- `TestLostIsolationAckResumesFromStatus`：旧节点确认丢失后由签名状态对账恢复，不重放旧隔离指令。
- `TestRejectOldCommandsReplayWrongOwnershipMissingEgressAndAuth`：旧指令、精确重放、旧代次新序号、错误归属节点、重复分配/迁移、缺失/非法出口、过期激活租约、跨租户凭据哈希冲突、控制面无签名/错签名/nonce 重放。

## 4. 未覆盖与下一步生产接入

- 本小样是单进程内存控制面和内存节点状态，节点重启不恢复本地授权；未实现控制面持久化、选主或高可用。
- 隔离阻止新入口请求，但已在途的请求不做连接级 drain/强制关闭；生产在结清旧用量前必须接入真实连接/会话撤销与在途量排空。
- 配额扣减是本地转发后计数，并发在途可能短暂超扣；生产需由中心配额/账务预留和幂等结清接管。
- 未做真实可复用高可用入口、订阅 URL 兼容层、节点间协议转发和 Linux 安装包兼容性验证。固定四层入口认证前无法区分用户，不能直接当稳定归属；生产入口需先按稳定凭据认证后解析当前归属。
- 生产接入点：`UsageConfirmer` 接现有记账/结清事务；`EntryResolver` 接订阅和稳定入口；`NodeTransport` 替换为带 mTLS 或现有认证能力的真实控制通道；客户端凭据校验接现有凭据代次能力；`Assign/Migrate` 的来源与出口绑定取现有稳定 `client_id` 与独占出口绑定，不把节点接入中心数据库。
- 回退：本线只新增独立 `internal/sharding/` 与本文档，未被生产入口引用；不接入即无运行时影响。收益与风险尚未经过真实多节点/真实出口验收，不能把本小样当作容量或生产结清证明。
