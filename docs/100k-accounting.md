# 100k accounting 分支执行记录（06B 持久结算第一轮）

## 状态、起点与提交

- 分支：`beacon8/sui100k-accounting`，独立工作树 `/Users/yuzai/orca/workspaces/s-ui-custom/sui100k-accounting`
- 起点：`8cbc94db02a09fec542667677f42e8f3c1c87ed8`（已验 V5），干净工作树，保留原 06A 与 V3 计费契约。
- 本轮只在本地提交，未合任何其他分支、未改 `main`、未推送/打标签/发布/改版本。
- 提交：
  1. 模型提交 `43cdc6d2b1add83d46edb1b42935d180a9ca75ae` — `feat(accounting): add traffic_checkpoints progress model`
     - 只含 `database/model/traffic_checkpoint.go` 与 `database/traffic_checkpoint_test.go`，无任何业务代码。
     - **data 后续只承接该模型提交**：把 `model.TrafficCheckpoint` 注册到生产 schema、备份布局、旧布局 16–20→新布局升级与恢复校验；本轮未改 `database/schema.go`、`suibak.go`、迁移、`cmd/`、`cronjob/`、`api/`、`sub/`、`core/`、`service/stats.go`、`service/client.go` 或任何原测试。
  2. 实现提交 `a619205ead0d999c162da8b9202b576332c0e5c1` — `feat(accounting): durable traffic settlement with replay and bounded usage SQL`
     - `database/usage_batch.go`、`database/usage_batch_checkpoint.go`、`database/usage_batch_test.go`
     - `service/traffic_accounting.go`、`service/traffic_accounting_spool.go`、`service/traffic_accounting_fs_unix.go`、`service/traffic_accounting_fs_other.go`
     - `service/traffic_accounting_test.go`、`service/traffic_accounting_integration_test.go`、`service/traffic_accounting_scale_test.go`
  3. 本文件（文档提交；最终 HEAD 以 `git rev-parse HEAD` / `worker_done` 为准）。

### 未改动的生产消费路径

- `service/stats.go` 未改：旧 `SaveStats`/`GetStats` 仍按原路径消费，`aggregateOnlineFromStats`、`upsertStats`、`mergeStats`、`statsMu`/`onlineResources` 由新代码在同 package 内直接复用。
- 未改 `cronjob/`、`service/client.go`、`core/`、`api/`、`sub/`、`database/schema.go`、`suibak`、迁移、dbadmin/前端/版本。
- 生产尚未注册 `traffic_checkpoints`，也未把新结算挂到生产 cron；测试只在隔离临时库显式 `AutoMigrate(&model.TrafficCheckpoint{})`（单表），业务事务从不临时建表。
- 旧 `TestIntegrationV306ALegacySaveStatsIndependentTracker` 未改并实测双库通过（见验证）。

## 1. 持久进度模型（`traffic_checkpoints`）

`database/model/traffic_checkpoint.go`：

```go
type TrafficCheckpoint struct {
    Id          uint   // 普通数值自增主键
    Instance    string // 稳定实例键，唯一索引 idx_traffic_checkpoints_instance（varchar(128)）
    LastBatchID uint64 // 最后确认的连续批次 ID（column last_batch_id）
    LastDigest  string // 该批次载荷摘要（64 位小写 hex，column last_digest）
    Status      string // active / retired（默认 active）
    UpdatedAt   int64  // 秒
}
```

- 每实例最多一行，确认下一批时原地推进 `last_batch_id/last_digest/updated_at`，10 秒周期不会永久追加行。
- 约束（SQLite/PG 均由模型 check tag 创建并在测试验证）：实例唯一；`status` 仅 `active`/`retired`；`(last_batch_id=0 AND last_digest='') OR (last_batch_id>0 AND length(last_digest)=64)`。
- 不复用 `ImportBatch`、`client_idempotencies`、`settings`。
- 退役与旧重放边界：
  - `active` 实例只接受紧接上一条的 `LastBatchID+1`（首批从 0 起）；`LastBatchID/LastDigest` 同时是丢失 ACK 后的已提交证明。
  - `retired` 实例原地保留最后水位（`RetireTrafficCheckpoint`）：拒绝任何新增量/更旧/跳号批次；只有与最后已确认 `(BatchID,Digest)` 完全一致的重复重放可被证明“已提交”而无副作用；其余批次隔离报错。实例密钥不复用、不重置。
  - 创建/推进/退役均在业务事务或显式运维边界内使用 compare-and-set：`CreateTrafficCheckpoint`、`InitializeTrafficCheckpoint`、`AdvanceTrafficCheckpoint`、`RetireTrafficCheckpoint`；推进 `RowsAffected != 1` 即冲突。

## 2. 导出接口签名

### `service`（06B 独立结算入口）

```go
type TrafficAccountingSampleOptions struct { EnableTraffic bool; BucketSeconds int64 }

type TrafficAccountingSampleResult struct {
    Instance, Digest string
    BatchID uint64
    Persisted, ReusedExisting, AlreadyCommitted, ACKed, DBUnavailable bool
    Target string
    CyclesKnown, PreviousKnown bool
    PreviousBatchID uint64
    PreviousDigest string
}

type TrafficAccountingSettlementResult struct {
    Instance string
    BatchID uint64
    BatchDigest string
    AlreadyCommitted bool
    ACKed bool
    RemovedEntry bool
    Usage database.UsageBatchResult
    HistoryRows int
    HistoryBucket int64
    EnableTraffic bool
}

func NewTrafficAccounting(spoolDir string) (*TrafficAccounting, error)
func (a *TrafficAccounting) Sample(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingSampleResult, error)
func (a *TrafficAccounting) Settle(tracker *core.SessionTracker, db *gorm.DB) ([]TrafficAccountingSettlementResult, error)
func (a *TrafficAccounting) RunTrafficResetBoundary(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions, reset func() error) error
func (a *TrafficAccounting) ReconciliationStatus() (TrafficReconciliationState, error)
func (a *TrafficAccounting) ClearTrafficReconciliation(note string) error

const (
    TrafficAccountingMaxLedgerBytes    = 1 << 20
    TrafficAccountingLedgerRecentLimit = 16
)
```

- 第二轮新增/变更错误：`ErrTrafficNeedsReconciliation`（隔离/损坏/归属不明后持久阻断，直到人工复核清除）、`ErrTrafficLedgerFull`（安全裁剪后仍超过 1 MiB 时明确拒绝写入）；`*TrafficReconciliationState`/`ClearTrafficReconciliation(note)` 为可执行人工恢复边界（非空 note 必填，不删除 quarantine 证据）。
- `database.EnsureZeroTrafficCheckpoint(db, instance, now)`：首次可达 `Sample` 为实例建立 active 零水位 checkpoint 凭据（已有行不改写）。

- 限额常量：`TrafficAccountingMaxPendingEntries = 8`、`TrafficAccountingMaxEntryBytes = 32 MiB`、`TrafficAccountingMaxPendingBytes = 64 MiB`。
- 哨兵错误：`ErrTrafficSpoolLocked/Full/Unsafe`、`ErrTrafficTargetMismatch`、`ErrTrafficRestoredSnapshot`、`ErrTrafficInstanceRetired`、`ErrTrafficBatchConflict`、`ErrTrafficBatchOrder`、`ErrTrafficDatabaseUnavailable`、`ErrTrafficCommitUncertain`、`ErrTrafficEntryCorrupt`、`ErrTrafficSpoolReplayRequired`、`ErrTrafficCheckpointConflict`。
- 隔离错误：`*TrafficQuarantineError{Reason, File, QuarantinePath, Err}`，`Unwrap` 支持 `errors.Is`。

### `database`

```go
const UsageBatchChunk = 150
const MaxStableClientID = uint64(1<<32 - 1)

type UsageBatchDelta struct { ClientID uint64; Name string; Up, Down int64 }
type UsageBatchOptions struct {
    SampledAtMillis int64
    CyclesKnown bool
    SampleCycles map[uint64]int64
}
type UsageBatchResult struct {
    InputEntries, MergedClients, ChangedClients, UnchangedClients, UnassignedClients int
    UnassignedUp, UnassignedDown, AssignedUp, AssignedDown int64
    OldCycleClients int
    OldCycleUp, OldCycleDown int64
    InitializedRows, Chunks int
}
type UsageBatchValidationError struct { Reason string; ClientID uint64 }

func ApplyUsageBatch(tx *gorm.DB, deltas []UsageBatchDelta, opts UsageBatchOptions) (UsageBatchResult, error)

type TrafficCheckpointState struct { Exists bool; Instance string; LastBatchID uint64; LastDigest, Status string; UpdatedAt int64 }
func LoadTrafficCheckpoint(tx *gorm.DB, instance string, forUpdate bool) (TrafficCheckpointState, error)
func CreateTrafficCheckpoint(tx *gorm.DB, instance string, batchID uint64, digest string, now int64) error
func InitializeTrafficCheckpoint(tx *gorm.DB, instance string, batchID uint64, digest string, now int64) (bool, error)
func AdvanceTrafficCheckpoint(tx *gorm.DB, instance string, prevBatchID uint64, prevDigest string, batchID uint64, digest string, now int64) (bool, error)
func RetireTrafficCheckpoint(db *gorm.DB, instance string, now int64) (bool, error)
func UsageBatchTargetIdentity(db *gorm.DB) (string, error) // 不返回 DSN/凭据
```

## 3. 单消费者、提交与 ACK 契约

`Sample` 流程（从不越过 tracker 全局锁做 DB/磁盘 I/O；只在 `PendingTrafficBatch/ReadTrafficBatch` 短锁内取快照）：

1. 持重置边界与进程/文件锁，检查 spool 私有目录/安装 ID/ledger/现有条目与限额。
2. 已有 matching pending `(Instance,ID,Digest)`：原样复用原 spool 条目（首次 `SampledAt`、`EnableTraffic`、`BucketSeconds` 均不重写），不重复落盘。
3. 没有 pending 但 spool 非空：返回 `ErrTrafficSpoolReplayRequired`，拒绝继续消费新窗口，必须先重放旧条目。
4. 无 pending：调用 `tracker.ReadTrafficBatch()` 生成唯一 pending；若当前 tracker pending 已由 durable ledger 证明是最后已提交 `(Instance,ID,Digest)`（ACK 丢失场景），直接 `AckTrafficBatch` 而不生成新批次。
5. 捕获目标库身份、`traffic_checkpoints` 前驱（若 DB 可达）、批内用户 `client_usage.cycle` 快照；DB 不可用时仍持久化条目并标记 `PreviousKnown/CyclesKnown=false`。
6. 原子写入不可变 spool 条目并 fsync 文件与目录后才返回。写盘失败/队列满/目录不安全返回错误，**不 ACK、不清 pending、不写 DB**；`ReadTrafficBatch` 已创建的 pending 仍在 tracker 内存中等待下次重试（不丢已采样窗口），若进程随后崩溃则该窗口丢失（见“窗口与拒绝继续消费”）。

`Settle` 流程：

- 在单事务中执行：`ApplyUsageBatch` + （首次选项 `EnableTraffic=true` 时）历史 `stats` upsert + 同实例 `traffic_checkpoints` 创建/推进。任一步失败回滚，spool 条目保留；永久冲突/损坏/归属不符移入 quarantine 并报错。
- 提交结果明确成功，或 checkpoint 已存在且 `LastBatchID == BatchID && LastDigest == Digest`（持久 ID+摘要证明曾提交），才更新 ledger、删除 spool 条目并 ACK 当前 tracker：且仅当 tracker 当前 pending 的 `Instance/ID` 与条目一致、载荷摘要一致才调用 `AckTrafficBatch(ID)`；跨实例或同号不同载荷绝不 ACK。
- 目标/前驱匹配：
  - 已提交证明：cp 为 `(BatchID,Digest)` → `AlreadyCommitted` 无副作用补账，仍更新 ledger/删条目/按同实例 ACK。
  - 新实例首批：DB 可达时 `Sample` 先建立 active 零水位行（`last_batch_id=0,last_digest=''`），`PreviousKnown=true` 的条目要求 `cp.Exists` 且水位为 0（恢复到零水位行之前会以 `previous_missing` 隔离）；DB 不可用采样且无前驱证明时按前驱 0 处理并仍受目标/锚点校验约束。
  - 连续批次：DB cp 必须等于条目记录的 `PreviousBatchID/PreviousDigest`（若 DB 不可用时采样，则使用 durable ledger 对同实例的最后确认水位并校验）；并且 `BatchID == prev+1`。跳号/迟到/前驱不符隔离报错。
  - 同号不同摘要：隔离 `same_id_digest_conflict`，不覆盖旧 pending，不写用量。
  - DB checkpoint 与 ledger（含 ledger anchor）不一致：判定恢复老快照/篡改，隔离 `restored_snapshot`/`checkpoint_mismatch`/`previous_*`。
  - 实例已退役：除已提交证明外隔离 `instance_retired`。
- 并发调用：同进程 `opMu` + spool flock（跨进程非阻塞），`Settle` 的 compare-and-set 与 `traffic_checkpoints` 唯一键保证不重复记账；未确认/永久错误不无限循环（条目在每次 `Settle` 至多处理一轮，批量处理受条目上限约束，隔离后移出 pending）。

## 4. 持久 spool 设计（进程退出后可重放）

目录布局（`NewTrafficAccounting(spoolDir)` 严格控制，已有 0755 等不修改权限直接拒绝）：

- 根目录 `0700`、`pending/` `0700`、`quarantine/` `0700`，均要求真实目录、非 symlink、当前用户所有、权限恰为 `0700`；文件 `0600`，用 `O_NOFOLLOW` 打开并校验类型/权限/属主。
- `installation`：首次生成 32 hex 安装身份（0600、临时文件 + link + fsync 目录），后续跨进程绑定。
- `ledger.json`：仅含安装身份、目标身份（SQLite 规范化绝对路径 + 文件 `dev:ino` 身份 / PostgreSQL `system_identifier/db_oid/schema`，**不含 DSN/凭据**）、每实例最后确认水位与 `LastInstance/LastBatchID/LastDigest` 锚点、以及隔离后的 `BlockedReason/BlockedInstance/BlockedBatchID/BlockedDigest/BlockedFile/BlockedAt`；带 SHA256 校验，损坏拒绝而不是静默重置。写入遵守 1 MiB 上限并只保留锚点、未决条目引用实例与最近 16 个实例（无法安全裁剪则 `ErrTrafficLedgerFull` 且不覆盖旧 ledger）；被裁剪的旧实例的退役/旧重放边界仍由数据库 `traffic_checkpoints` 行保留。锚点用于在实例更新后发现数据库被恢复成旧快照。
- `lock`：`0600` + 非阻塞 flock；第二个进程/实例共用同一 spool 目录立即 `ErrTrafficSpoolLocked`，进程崩溃内核自动释放。
- `pending/entry-<sha256(instance\\0batchID)[:32]>.entry.json`：不可变条目；内容含版本、安装 ID、目标身份、`(Instance,BatchID)`、载荷摘要、前驱已知/前驱行存在标志（`previousKnown/previousExists`）与水位、周期快照、首次历史选项、规范化 `core.TrafficBatch`、落盘时间与条目 SHA256。读取时额外校验原始字节必须等于结构体规范化 JSON（拒绝被忽略的未知字段/字节篡改）；文件名由 `(instance,batchID)` 确定，已存在只允许完全一致内容复用；不同内容返回 `ErrTrafficBatchConflict`，不覆盖旧 pending。JSON 大小超过条目/队列上限返回 `ErrTrafficSpoolFull`。
- 落盘：同目录临时文件（0600）→ 写 → `fsync` → `os.Link` 原子创建立即不可覆盖 → 删临时文件 → `fsync` 目录；ledger 用同目录临时文件+fsync+rename+目录 fsync。启动/加锁时清理遗留 `.traffic-tmp-*`。
- 校验与隔离：条目按 `O_NOFOLLOW`/0600/大小/JSON/校验和/载荷摘要/载荷合法性（负数、溢出、ClientID 范围）验证；损坏、重复、目标变化、无法证明目标归属、恢复旧快照、同号不同摘要、跳号/迟到、退役等情况先验证源为当前用户私有的真实普通文件并计算完整 SHA256，**先把隔离阻断（含计划证据路径）持久化到 ledger，成功后再移动/删除证据**到 `quarantine/<原文件名>.<原因>.<完整SHA256>.quarantine` 并 fsync 两侧目录，返回 `*TrafficQuarantineError`；同名隔离证据必须验证为目标私有普通文件且完整摘要一致才允许清理源，否则保留源与旧证据并报错；不跟随 symlink/非普通文件，不覆盖旧 pending，不盲投新库。
- 目标绑定：首次 DB 可达的 `Sample` / `Settle` 绑定 ledger 目标身份；若采样时 DB 不可用且安装从未绑定目标，条目会落盘但在结算时因 `target_unproven` 隔离报错，不会投到后来出现的任意库；绑定后目标切换（包括 SQLite 同路径换成另一文件/空进度库：`dev:ino` 不同）一律 `target_mismatch` 隔离；同一 SQLite 文件原地恢复到零水位行之前会因 `previous_missing` 隔离，零水位行之后且无已确认进度丢失的恢复可用该行继续。
- 不依赖 Go 全局变量恢复：所有恢复状态来自磁盘条目/ledger 与重新打开的 DB；子进程测试验证。

### 窗口与拒绝继续消费语义

- 落盘前窗口：最后一次成功 ACK 之后到达并停留 tracker 内存的字节；以及 `ReadTrafficBatch` 生成 pending 到 spool 条目 fsync 完成之间的极小窗口。两者都未确认；若进程崩溃，该窗口丢失（不宣称零丢失）。正常运行时此窗口 ≤ 一个采样周期（生产 10 秒）。
- spool 写入失败/队列满/目录不安全：`Sample` 返回错误；不 ACK、不改 DB、不把 pending 当新批次推进。tracker 内存 pending 保留，下一次可重试同一 `(Instance,ID,payload)`；在错误解决前调用方必须停止继续采集新窗口（当前没有伪造生产阻断，见接线范围）。
- 已在 spool 持久化的未确认批次：进程崩溃/重启后由 `NewTrafficAccounting` + `Settle` 重放；DB 暂不可用时保持 pending 重试（无自动无限循环，由调用方周期重试）；提交明确成功/已证明提交后才删除并 ACK。

## 5. 双库集合 SQL 与用量/周期语义

`database.ApplyUsageBatch`（必须在含 checkpoint 的结算事务内调用）：

- 按稳定 `ClientID` 合并同一 ID 多个历史名字（旧/新捕获名），名字不参与计费；校验负数、合并加法溢出、`ClientID` 非 0 且 `<= MaxStableClientID (2^32-1)`，在 32 位 Linux 目标上不做 `uint64→uint` 静默截断。
- 每 150 个去重 ID 一块：1 条 `SELECT id FROM clients WHERE id IN (...)`（判定已删除/不存在）、1 条有界 `client_usage` 读取（PG 加 `FOR UPDATE`；SQLite 走 `_txlock=immediate`）、缺失的既有客户行用既有 `EnsureClientUsageForClients` 按旧 `clients.total_up/up` 语义初始化、1 条 `UPDATE client_usage ... CASE client_id WHEN ...` 批量更新（只包含实际变化行；一次 UPDATE/块，无逐客户 SELECT/Save、不扫描全部身份）。不存在的 ID 计入 `UnassignedClients/UnassignedUp/UnassignedDown`，不产生孤儿行、不转给同名新 ID。
- 周期语义：读取采样时记录的 `SampleCycles` 与当前行 `cycle` 比较（不按结算时最新周期猜）；对应行按 PG 行锁/ SQLite 写事务原子。若采样周期 `<` 当前周期（一次或多次重置后），增量只推进 `total_up/down` 同时等额推进 `base_up/down`，当前周期 `total-base` 不变；若采样周期 `>` 当前周期（疑似恢复旧库），返回 `*UsageBatchValidationError` 整批回滚，不猜归属。
- `SampledAt` 为 Unix 毫秒；`online_at = CASE WHEN sampledAt/1000 > online_at THEN sampledAt/1000 ELSE online_at END`（秒，不回退）；原始 `base/cycle` 与累计在正常周期内保持原语义。
- `ApplyUsageBatch` 在调用方事务内执行；测试验证用量与 checkpoint 同事务回滚。

## 6. 重置/采样串行边界

- 全局窄锁 `trafficAccountingResetMu`：`Sample` 在“读取 tracker pending + 捕获目标/前驱/周期快照 + 写 spool”期间持有。`Settle` 仅当待处理条目含 `CyclesKnown=false`（DB 不可用时采样）才取该锁；已知周期条目靠存储的采样周期与事务内 cycle 比较，不需要持锁。
- **第二轮修正（以采样为界，而非只锁 reset 回调）**：`RunTrafficResetBoundary(tracker, db, opts, resetFn)` 在持锁期间：① 先结算所有已持久 pending（含失败重放/ACK 丢失验证）；② 若 tracker 非空，对当前未采样尾量做**恰好一次**明确切点的 `Sample`（使用调用方真实 `EnableTraffic/BucketSeconds`）并结算该快照，不循环追到零；③ 再在仍持锁状态下执行 resetFn。采样之后到达的流量保持未采样，归下一周期；reset 回调失败不推进基线、已结清流量不重复记；DB 不可用/写盘失败/磁盘满留下 pending 时拒绝 reset，只在恢复后重试。空 tracker 允许结算持久条目后 reset；空批仍推进序号/水位。已删除不安全的 `WithTrafficAccountingResetBoundary` 捷径。
- 本轮不直接改现有重置调用方；后续统一接线点：
  - `service/client.go`：`ClientService.Save` 显式重置分支（当前 `database.ResetClientUsage` 调用处，约 line 439）；`ClientService.ResetClients`（由 `DepleteClients`/周期自动重置调用）；`ClientService.ResetAllClientsTraffic`（全局批量重置）。
  - `cronjob/resetTrafficJob.go:66` 调用 `ResetAllClientsTraffic` 的定时全局重置。
  - `api/apiService.go:496` 的全局重置入口（与上面共用 `ResetAllClientsTraffic`）。
  - 接线方式：在持有对应 `TrafficAccounting` 实例与当前 tracker/db 时，用 `RunTrafficResetBoundary(tracker, db, opts, resetFn)` 包裹实际重置事务（`opts` 传真实历史开关/桶宽）；不在本包装内做无界重试。
- 实测交错：真实 VLESS 回环流量 + 阻塞 reset 回调 + 并发 `Sample`，证明 `Sample` 等待边界、捕获重置后的 `cycle=1`，旧/新周期归属正确；另覆盖 DB 不可用未知周期条目在重置前结清、连续两次重置、结算失败中止重置边界。

## 7. 历史统计、在线聚合与 Unmanaged

- 历史行投影（`buildTrafficHistoryRows`）沿用原 `model.Stats` 口径：`inbound`/`outbound` 按 Tag，`user` 按展示名（`Users[].Name` 与 `Unmanaged[].Tag` 均进同一历史流并按 `(resource,tag,direction)` 合并）。`Unmanaged` 可进独立历史展示但绝不进入 `client_usage`；已删除稳定 ID 也不产生 `client_usage` 孤儿（历史按捕获名记录）。历史条目仅由首次采样记录的 `EnableTraffic` 开关控制，**不是用量开关**：`EnableTraffic=false` 时仍正常结算用量、checkpoint 与 ACK，只是不写 `stats`。
- 桶口径：沿用原 `bucketSeconds`（`<1` 归一为 1），时间取首次采样 `SampledAt/1000` 向下对齐，不取重放时钟；`upsertStats` 同事务写 `stats`，与用量/checkpoint 同提交/回滚。
- 在线聚合：复用 `aggregateOnlineFromStats`，仅在所有落库步骤成功后更新 `onlineResources`（与旧 `SaveStats` 的 `statsMu` 语义一致），读取接口未扩写。
- 07 历史聚合与保留策略另单，本轮不改 `GetStats` 读接口。

## 8. 验证命令与证据

环境：Apple M5 Pro，darwin/arm64，Go 1.27.3；SQLite 临时文件（`t.TempDir()`）；本树私有 PostgreSQL 17.10 集群（`tmp/pg17/`，`listen_addresses=''`、Unix socket `tmp/pg17/sock`、端口 55467、`--encoding=UTF8 --locale=C`、禁 TCP，`LC_ALL=C LANG=C`、`umask 077`、隔离 `SUI_DB_ENV_FILE`）；真实 VLESS 回环复用本 package V3 夹具（`iv306aSetupDB/iv306aCreateVLESSClient/iv306aStartEcho/iv306aStartClientCore/iv306aOpenSocks/iv306aWaitSession`），仅 127.0.0.1，无公网/真实凭据。原始日志均在忽略目录 `tmp/06b-logs/`。

通用环境变量（命令均在仓根执行）：

```bash
export LC_ALL=C LANG=C
export SUI_DB_ENV_FILE="$PWD/tmp/absent.env"
export SUI_TEST_PG_DSN="postgres://yuzai@localhost:55467/postgres?host=$PWD/tmp/pg17/sock&sslmode=disable"
umask 077
```

1. 模型/数据库双库定向：`go test ./database -run 'TestTrafficCheckpointSchemaConstraintsBothBackends|TestUsageBatch' -count=1 -v` → PASS（SQLite + PG）；日志 `tmp/06b-logs/final-database.log`。覆盖：数值主键、唯一实例、状态/摘要/水位 check 约束、原地推进、退役状态、回滚、并发唯一；用量集合 SQL 合并名字/删除未归属/旧周期基线/未回填初值/online_at 不回退/负数溢出/386 超界/310 客户 3 块/checkpoint helper 与事务原子性。
2. 服务双库定向：`go test ./service -run 'TestTrafficAccounting|TestIntegrationV306ALegacySaveStatsIndependentTracker' -count=1 -v` → PASS；日志 `tmp/06b-logs/final-service.log`。覆盖：
   - 真实 VLESS 回环 `ReadTrafficBatch→Sample(持久化 spool)→事务落库/checkpoint/stats→Settle/ACK`；未确认前 DB 0 用量/0 历史/仅零水位 checkpoint（`last_batch_id=0,last_digest=''`）；改选项重采样复用首次条目/时间；提交成功 ACK 丢失后 `AlreadyCommitted` 补课不双计；改名同 ID 多名字合并；删除后同名重建不继承、旧 ID 报未归属、无孤儿；Unmanaged 不按同名客户计费但进历史；全空批推进序号/水位；DB 不可用采样持久化 + 重试期间新流量下一批；写盘失败保留 pending 并重试；跨实例条目绝不 ACK 其他 tracker pending。
   - 故障与重放：提交前失败（apply hook）、提交错误不确定（before-commit rollback hook）、提交后响应丢失/崩溃（after-commit hook）、重复最后批已提交证明、同号不同内容、跳号、迟到旧批、退役实例、目标库变化、目标未证明、恢复旧快照（DB 水位回退/ledger 锚点）、spool 损坏/队列上限/权限拒绝、独立子进程 `sample-only` 与 `commit-then-die` 后重开 DB/spool 恢复。
   - 周期/重置：采样周期 0 后两次重置→旧周期增量只进 total+base 不占新周期；当前周期正常计入；DB 不可用未知周期条目经 `RunTrafficResetBoundary` 重置前结清；重复重置；真实 VLESS 采样与阻塞 reset 交错；`EnableTraffic=false` 不写历史但仍记用量。
3. 定向竞态：`go test -race ./database -run 'TestTrafficCheckpointSchemaConstraintsBothBackends|TestUsageBatch' -count=1` 与 `go test -race ./service -run 'TestTrafficAccounting(RealVless|ResetSampling|Concurrent|Durable|Spool|Target|Cycle|SubprocessRecovery)' -count=1` → PASS；日志 `tmp/06b-logs/final-database-race.log`、`tmp/06b-logs/final-service-race.log`。并发守恒用例 4 发送者×20 次真实 VLESS 回环 + 2 并发 Sample/Settle worker，最终逐字节累计与历史总量均精确等于输入。
4. 既有旧路径回归：`TestIntegrationV306ALegacySaveStatsIndependentTracker` 双库 PASS（含在 final-service 日志）；未改原测试/断言。
5. 整包回归：`go test ./database ./service -count=1` 双库 PASS；日志 `tmp/06b-logs/final-full-database-service.log`。
6. 构建/静态：`go build ./...`、`go vet ./...`、`git diff --check`、`GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build ./...`、`GOOS=linux GOARCH=386 CGO_ENABLED=0 go build ./...` → 全部 PASS；日志 `tmp/06b-logs/final-build-vet.log`。
7. 1k/10k 合成双向活跃实表（失败注入→重放，SQLite+PG；日志 `tmp/06b-logs/final-scale.log`；单次观测非 P95，非真实连接容量）：

| 后端 | N | 分块(150/块) | 持久化 spool | 失败回滚耗时 | 重放结算耗时 | SQL 条数 | 历史行 | 已归属 up/down | 未归属 ID/up/down | 失败后总量(保持) | 重放后总量 | WAL 前→后（增量） |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| SQLite | 1,000 | 7 | 8.98ms | 15.38ms | 51.66ms | 29 | 2,010 | 12,997/22,000 | 2 / 63/83 | 2,997/4,995 | 15,994/26,995 | 848,752→1,071,232 (+222,480) |
| PG17 | 1,000 | 7 | 9.01ms | 16.29ms | 41.21ms | 31 | 2,010 | 12,997/22,000 | 2 / 63/83 | 2,997/4,995 | 15,994/26,995 | LSN 累计字节差 +1,425,408 |
| SQLite | 10,000 | 67 | 19.96ms | 137.51ms | 174.61ms | 227 | 20,010 | 129,994/220,000 | 2 / 63/83 | 29,994/49,995 | 159,988/269,995 | 1,627,432→3,543,232 (+1,915,800) |
| PG17 | 10,000 | 67 | 17.00ms | 133.72ms | 267.53ms | 229 | 20,010 | 129,994/220,000 | 2 / 63/83 | 29,994/49,995 | 159,988/269,995 | LSN 累计字节差 +14,241,352 |

- 断言覆盖：每客户端首/中/末与全表 SUM 总量 = 初始 + 已归属增量；失败回滚前后总量/历史/checkpoint 完全不变；未归属 2 个已删除 ID 的 63/83 字节仅出现在报告中且无孤儿；历史 `user` 总流量 = 已归属 + 未归属历史 + Unmanaged；SQL 数上界 ≤ `4*chunks + ceil(historyRows/1000) + 30`；`traffic_checkpoints` 仅 1 行且水位/摘要正确。
- 50k/100k 本轮未实测（不与 API 规模矩阵争资源）；可复跑门控：

```bash
SUI_TRAFFIC_SCALE_N=50000 go test ./service -run '^TestTrafficAccountingScaleSyntheticGated$' -count=1 -v
SUI_TRAFFIC_SCALE_N=100000 go test ./service -run '^TestTrafficAccountingScaleSyntheticGated$' -count=1 -v
```

  需先按上面通用环境变量启动私有 PG17 集群；未设 `SUI_TRAFFIC_SCALE_N` 时该用例明确 SKIP（日志 `tmp/06b-logs/final-scale.log` 末尾）。

## 9. 后续接线说明（本轮未启用生产路径）

1. **data**：承接模型提交 `43cdc6d2b1add83d46edb1b42935d180a9ca75ae`（仅 `database/model/traffic_checkpoint.go` + 测试），把 `traffic_checkpoints` 注册进 `database/schema.go`、`suibak` 白名单/布局与 16–20 旧布局升级/恢复；完成前生产不得启用新结算（测试表只由测试显式 AutoMigrate）。
2. **06B 生产入口（后续独占 `service/stats.go` 写入与计费/统计 cron）**：
   - 单一消费者：同一 tracker 只能二选一；切换前保留旧 `SaveStats/GetStats`，不得双消费者。新 `cronjob/statsJob.go` 应创建/持有单例 `TrafficAccounting`（私有 spool 目录），每次 tick 调 `Sample`（按当前设置传入历史开关/桶秒）再 `Settle`，不得再用 `StatsService.SaveStats` 消费同一 tracker；旧 `SaveStats` 路径不能同开。
   - `service/config.go`/`inbounds.go` 的 05 身份快照接线仍必须先完成（`Core.SetClientIdentities` + `UpdateInboundsUsers`），否则流量保持 Unmanaged，不能按名补账。
   - 重启/核心替换时：新 tracker 实例重放旧 spool 条目后再采样；优雅停止前可 `RetireTrafficCheckpoint` 旧实例；不要复用/重置实例键。
3. **重置调用方统一接线**：`service/client.go`（Save 显式重置、`ResetClients`、`ResetAllClientsTraffic`）、`cronjob/resetTrafficJob.go`、`api/apiService.go` 全局重置入口，都需通过 `RunTrafficResetBoundary`（或等价持锁边界）串行化采样/结算；本轮未改这些文件。
4. **后续需要 05 限流停核的调用点（本轮不伪造生产阻断）**：
   - `cronjob/statsJob.go:StatsJob.Run`：`Sample`/`Settle` 返回 spool unsafe/full/写盘失败、`*TrafficQuarantineError`（target/restore/conflict/validation）、`ErrTrafficSpoolReplayRequired` 等不可自动恢复错误时，记录结构化错误并置“记账阻塞”状态；不得跳过/无界重试。
   - `service/stats.go:SaveStats` 替换点（06B 后续接线）：把上述阻塞状态回传调用方；旧路径不得继续 drain。
   - `service/config.go` 核心启动/重载（`RestartCore`/`syncUserLimits` 等）与 `service/inbounds.go:UpdateInboundsUsers`（05 写区）：检测到记账阻塞/未确认 spool 无法持久化时，拒绝应用新配置或主动停核/保持核心停止，避免继续计费不可恢复流量。
   - `core/tracker_session.go:newSessionWithContext`（新会话准入）与 `core/main.go` 生命周期（05/core 写区）：需要时在记账阻塞状态拒绝新会话/限流或停止核心；由 05 后续统一实现，本轮仅在 service 层提供可判定的错误与结果。
5. **07 历史聚合**：本分支只把历史写入同事务接到 `stats` 原表与原桶口径；分级聚合/保留策略/读接口优化由 07 单独承接，不改 `GetStats`。

## 10. 未测项与边界

- 50k/100k 本轮未实测，仅提供门控命令；10k 规模为合成单批实表测试，不是持续多周期在线容量，也不含真实 10 万连接、磁盘满/断电内核故障（仅确定性故障 hook/子进程/回滚与队列/权限测试覆盖逻辑路径）。
- 真实 PostgreSQL 仅私有 Unix socket 单机 PG17；未验证 PG 复制/故障切换/高可用、网络库、Windows 文件锁（`_other.go` 仅进程内互斥，非发行平台）。
- 05 生产身份下发、cron 接线、重置调用方包装、`traffic_checkpoints` 生产 schema/备份升级均按分工留给后续/其他分支；当前启用生产 cron 会在未注册表/未接身份时失败，故意未接。
- 多周期持续 10 万吞吐、SQLite WAL checkpoint 行为与 PG WAL 容量在不同负载下的长期表现未测。


---

## 11. 第二轮规划复审修复（从 2724b25 续作）

### 11.1 提交与边界

- 起点：`2724b2549550bc306f04bbab6601bd9dbaa16c4e`（干净），未合其他 SHA。
- 本地分项提交：
  1. `177cb93f4d4089f4acf4eeb789d0604e493492f8` — `fix(accounting): cut and settle pre-reset tracker tail inside reset boundary`
  2. `db6e436cfba4968c0dc46c5a9aeb509d7fd58a85` — `fix(accounting): verify target file identity, committed ACK proof and quarantine reconciliation`
  3. `d676ddf27b40a0c4a1c90a55e132dc1bad1191a7` — `fix(accounting): bound ledger pruning, dedupe quarantine evidence and lock PG client rows`
  4. 文档提交（最终 HEAD 以 `git rev-parse HEAD` / `worker_done` 为准）。
- 只改 `service/traffic_accounting*.go`、`database/usage_batch*.go`、本线专属测试与 `docs/100k-accounting.md`；模型提交 `43cdc6d2b1add83d46edb1b42935d180a9ca75ae` 未改，schema/备份/迁移/生产调用方/旧 `SaveStats/GetStats`/cron/core/API/他人测试均未改。

### 11.2 失败契约原日志与红绿证据

- 原错误断言通过的旧日志保留：`tmp/06b-logs/final-service.log`（第一轮将 reset 前 3/4 计入新周期时曾 PASS）。
- 01 重置红/绿：`tmp/06b-logs/round2-01-reset-red.log`（旧实现 reset 后 `TotalUp/TotalDown=0，Base=0`，红）、`tmp/06b-logs/round2-01-reset-green.log`（新契约双库 PASS）。
- 02 目标/ACK/隔离红/绿：`tmp/06b-logs/round2-02-target-ack-red.log`、`tmp/06b-logs/round2-02-target-ack-green.log`、`tmp/06b-logs/round2-02-all-check.log`。
- 03 有界性/隔离/PG 并发红/绿：`tmp/06b-logs/round2-03-bounded-red.log`、`tmp/06b-logs/round2-03-bounded-green.log`、`tmp/06b-logs/round2-03-pg-concurrency-green.log`。
- 第二轮最终原始日志：`tmp/06b-logs/round2-final-database.log`、`round2-final-service.log`、`round2-final-database-race.log`、`round2-final-service-race.log`、`round2-final-scale.log`、`round2-final-full.log`、`round2-final-build-vet.log`。

### 11.3 重置契约与采样切点（提交 177cb93）

- 新签名 `RunTrafficResetBoundary(tracker, db, opts, reset)`；删除 `WithTrafficAccountingResetBoundary`。持锁顺序统一为 boundary → `opMu` → spool flock，边界内单次 tail 采样/结算复用内部 `sampleOpLocked`/`settleEntriesLocked`，无递归持锁。
- 实测（`TestTrafficAccountingResetSamplingInterleavingRealVlessBothBackends`，双库真实 VLESS）：
  - 重置前已完整交换并同步确认 3/4 → 旧 pending 3/4 + 新尾量 3/4 在 reset 回调前结清（DB `total=6/8, base=0, cycle=0`，spool 空，pending 空）；
  - 重置期间新流量（3/4）不进入旧周期：阻塞 reset 回调时该流量只进 tracker，采样被边界挡住；reset 后采样周期=1，结清后 `total=9/12, base=6/8, current=3/4, cycle=1`；
  - 旧 6/8 在 reset 后严格为 `total=base=6/8, current=0, cycle=1`；reset 后独立增量只进新周期；
  - 重复周期、无新流量空批（推进序号/水位、`EnableTraffic=false` 不写历史）、按调用方 `BucketSeconds=30` 对齐历史桶均通过。
- 失败/重试（`TestTrafficAccountingResetBoundaryFailureRetryAndPendingBothBackends`，双库）：
  - reset 回调报错：tail 已结清一次，`base=0/cycle=0` 不推进，重试 reset 后 `total=base=3/4 cycle=1`，不重复记量；
  - spool 写盘注入失败：放宽 reset 不执行，tracker pending 保留（3/4），恢复后重试结清并 reset；
  - DB 关闭（断库）：边界持久化条目但无法结算时返回 `ErrTrafficDatabaseUnavailable`，reset 不执行、spool/pending 保留；重开 DB 后重试结清 3/4 恰好一次再 reset (`total=base=9/12 cycle=3`)。
  - 原 150ms 等待替换为可控通道同步（`resetEntered/allowResetFinish` + `sync.Once`/`defer` 防重复 close）、有界超时与确定性周期/水位结果断言。
- 原有合成未知周期/无 tracker/重复重置测试更新为新签名并保持通过。

### 11.4 目标身份、已提交 ACK 证明与隔离恢复（提交 db6e436）

- SQLite 目标身份改为 `sqlite:<canonical path>#<dev>:<ino>`（`database/usage_batch_fs_unix.go`；非 Unix 降级 `noid` 不是发行平台）；同路径换库（关闭/替换为空进度同 ID 库/重开）因文件身份不同返回 `ErrTrafficTargetMismatch` 并隔离，不写新库。测试 `TestTrafficAccountingSQLiteTargetIdentityRejectsSamePathReplacement`、`TestUsageBatchTargetIdentitySQLiteFileIdentityStableAcrossReopenAndReplacement`；同文件重开身份稳定。
- PostgreSQL 身份仍为 `postgres:<cluster system_identifier>/<database oid>/<current schema>`，不按序列名/路径/DSN 猜；新增数据库测试校验与 `pg_control_system()/pg_database.oid/public` 一致。
- 零水位凭据：首次 DB 可达 `Sample` 调用 `database.EnsureZeroTrafficCheckpoint` 创建 active `last_batch_id=0,last_digest=''` 行（复用现有模型，不改 schema）；条目记录 `previousExists=true`。同一文件原地恢复到零水位行之前的旧快照（行消失）→ `previous_missing` 隔离；恢复到零水位行之后且未丢已确认进度可继续。测试 `TestTrafficAccountingZeroWatermarkCreatedAndRestoreBlockedBothBackends`（双库）验证创建、行删除后拒绝且 pending 保留、无新 checkpoint；条目原始字节必须等于规范 JSON，未知字段/字节篡改按损坏隔离。
- ACK 证明：`Sample` 的 ledger 已提交分支与 `settleEntriesLocked` 尾部统一改为 `verifyPendingCommittedLocked` + `reconcileAckLostPendingLocked`，必须同时验证：目标身份/ledger 绑定、ledger 锚点（允许 DB 领先 ledger 的崩溃窗口，拒绝 DB 落后/缺失）、DB checkpoint 的 `(Instance,ID,Digest)` 精确匹配；本地 ledger 单独不再 ACK。覆盖双库测试：
  - `ACKLostDBDownRequiresVerificationBothBackends`：ledger 已写/pending 文件已移除/pending 仍在，DB 断开时 `Sample`/`Settle` 均拒绝 ACK 且 pending 保留；重开 DB 后验证 ACK 恰好一次；
  - `ACKLostWrongTargetRequiresVerificationBothBackends`：换目标库拒绝 ACK，回正确目标后恰好一次；
  - `ACKLostRollbackRequiresVerificationBothBackends`：回退/删除 checkpoint 后拒绝 ACK，恢复快照后恰好一次；
  - `RealVlessACKLostVerificationRecoveryBothBackends`：真实 VLESS 3/4 通过 `trafficAccountingBeforeACKHook` 模拟提交后 ACK 丢失，再经历断库/回退快照拒绝，正确目标恢复后 ACK 一次（仍 3/4，无重复），下一批 3/4 得 6/8。
- 锚点不回退与落后恢复：
  - `checkTrafficLedgerAnchor` 允许 DB checkpoint 领先 ledger（崩溃在提交后/ledger 写前），拒绝 DB 落后/缺失/同号不同摘要；`confirmTrafficLedgerInstance` 仅在 `forceAnchor`（正常新提交）或同实例前进时移动全局锚点，跨实例 non-forced 不移动。
  - 测试 `LedgerAnchorAheadRecoveryBothBackends`（DB 已提交 8102、ledger 仍 8101、pending 文件已移除，恢复 8103 必须成功并总量 6/6、锚点 8103）与 `LedgerAnchorNoRegressionBothBackends`（重复重放旧实例已提交批次不回退 新实例锚点）双库通过。
- 持久隔离阻断与人工恢复边界：ledger 记 `BlockedReason/Instance/BatchID/Digest/File/At`；`loadEntries` 损坏/重复与 `settleOne` 所有 quarantine 路径（target_unproven/target_mismatch/retired/previous/restore/conflict/gap/late/validation）写入阻断；阻断期间 `Sample`/`Settle`/`RunTrafficResetBoundary` 返回 `ErrTrafficNeedsReconciliation`，不会把仍存活 pending 重新当作首批绑定新库或继续 reset。`ReconciliationStatus()` 只读检查，`ClearTrafficReconciliation(note)` 需非空人工说明后清除阻断，不删除 quarantine 证据。测试 `QuarantineBlocksLivePendingRebindAndResetBothBackends`（含空 note 拒绝、clear 后显式恢复 Sample/Settle/ACK 且证据保留）、`CorruptEntryBlocksLivePendingRebindBothBackends` 双库通过。

### 11.5 有界性、隔离目录与 PG 行锁（提交 d676ddf）

- Ledger 上限：`loadLedger` 与 `saveLedger` 统一 1 MiB；`saveLedgerKeep` 保留锚点、调用方 pending 条目引用实例、最近 16 个实例，超过上限时逐步丢弃最近实例；仍超限返回 `ErrTrafficLedgerFull` 且不覆盖原 ledger。被裁剪旧实例的退役/旧重放保护仍由 DB checkpoint 行承担（测试中 retired-old 行未入 ledger 时重放仍被 `ErrTrafficInstanceRetired` 隔离）。
  - 测试 `LedgerBoundedPrunePreservesAnchorAndRetiredReplay` 双库：15000 个历史实例保存后文件 <1 MiB、可被 load 读回、锚点保留、实例数受限、最新实例与 pending 引用实例保留；强制 15000 个 mandatory 实例触发 `ErrTrafficLedgerFull` 且旧 ledger 仍可读；retired 重放仍被隔离。
- 隔离目录幂等：隔离目标名使用 `<entry>.<reason>.<完整SHA256>.quarantine`；同一内容重复隔离复用同一证据文件（不无限增殖），不同内容保留为不同证据。第三轮进一步改为先持久化阻断再移动证据并全量校验源/目标内容（见 12.2）。测试 `QuarantineRepeatedFailureIdempotent` 验证重复返回同一路径/1 个文件/原内容未丢、不同内容得独立文件。
- PG `ApplyUsageBatch` 在客户存在性查询前按稳定 ID 排序加客户端行锁（`ORDER BY id ASC FOR UPDATE`），usage 行读取按 `client_id ASC FOR UPDATE`；并发删除要么先提交使这些 ID 计入 `Unassigned`，要么等待本批提交后再级联删除，不会插入孤儿或把归属算给同名新 ID。`TestUsageBatchPGConcurrentDeleteMissingUsageInterleaving`（PG17）分别覆盖 usage 行原来不存在/已存在两种交错：Apply 在客户端锁上等待（有界 `pg_stat_activity` 锁等待确认），删除提交后 Apply 返回 `UnassignedClients=1, UnassignedUp/Down=5/6, Changed=0`，无 usage 行、全表孤儿=0；`round2-final-database-race.log` 通过。

### 11.6 第二轮验证结果

- 双库定向：`go test ./database -run 'TestTrafficCheckpointSchemaConstraintsBothBackends|TestUsageBatch' -count=1 -v` → PASS（`round2-final-database.log`）；`go test ./service -run 'TestTrafficAccounting|TestIntegrationV306ALegacySaveStatsIndependentTracker' -count=1 -v` → PASS（`round2-final-service.log`，含旧 `TestIntegrationV306ALegacySaveStatsIndependentTracker` 双库）。
- 定向 `-race`：`go test -race ./database -run 'TestTrafficCheckpointSchemaConstraintsBothBackends|TestUsageBatch' -count=1` 与 `go test -race ./service -run 'TestTrafficAccounting(...)' -count=1` → PASS（`round2-final-database-race.log`、`round2-final-service-race.log`）。
- 整包回归：`go test ./service ./database -count=1` 双库 PASS（`round2-final-full.log`）。
- 构建/静态：`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 `CGO_ENABLED=0 go build ./...` → PASS（`round2-final-build-vet.log`）。
- 1k/10k 合成双向活跃单次失败重放（未重复 50k/100k 大矩阵；`round2-final-scale.log`）：SQLite 1k 分块7/SQL29/失败15.38→重放32.46ms/WAL +222,480；PG17 1k 分块7/SQL31/16.87→40.27ms/WAL +1,138,688；SQLite 10k 分块67/SQL227/134.78→176.88ms/WAL +1,915,800；PG17 10k 分块67/SQL229/167.08→339.78ms/WAL +24,563,160；失败后总量保持不变（1k 2,997/4,995；10k 29,994/49,995），重放后总量 15,994/26,995 与 159,988/269,995 精确一致；50k/100k 门控用例仍 SKIP。规划第一轮复核记录的 50k/100k 单次合成结果（100k SQLite 1.537s、PG 2.606s）来自 `backups/s-ui-custom-accounting-review-2724b25/`，本轮未重复运行，也不代表持续 P99 或实测生产采集。
- 未测/边界：持续多周期 10 万在线吞吐与长时 P99 另排；真实断电/磁盘满内核行为仍由确定性故障 hook/队列上限/权限拒绝/子进程覆盖；Windows 文件锁/文件身份非发行平台未适配；生产接线（data schema/备份/升级、06B cron 单消费者切换、重置调用方包装、05 身份快照与记账阻塞时限流停核调用点）仍按第 9 节待集成，未启用。


---

## 12. 第三轮复审修复（从 9a241fb 续作）

### 12.1 提交与边界

- 起点：`9a241fb55ff72ceb364e7b86a34aae048e3c22ad`（干净），未合其他 SHA；只改 `service/traffic_accounting*.go`、本线专属测试与 `docs/100k-accounting.md`，未改模型/schema/备份/生产调用方/旧 `SaveStats/GetStats`/cron/core/API/他人测试。
- 本地分项提交：
  1. `ebfef1998f33a5aff2d518c04a0fb8ac78afb5af` — `fix(accounting): finish entry-time pending before reset tail cut and verify boundary DB`
  2. `d0d4b45c8ba18424ee569f03b47e139c998ed98b` — `fix(accounting): persist quarantine block before moving evidence and verify content safety`
  3. 文档提交（最终 HEAD 以 `git rev-parse HEAD` / `worker_done` 为准）。

### 12.2 重置入口旧 pending 与新尾量（提交 ebfef19）

- 根因：`RunTrafficResetBoundary` 的 `settleAll` 在无磁盘条目时直接跳过，且随后唯一一次 `sampleOpLocked` 遇到 tracker 既有 pending 只重用/补 ACK，不会读取 pending 之后已收到的尾量。补修后边界内顺序：
  1. 结算磁盘条目；**即使磁盘条目为空**也调用 `settleEntriesLocked`，由 `reconcileAckLostPendingLocked` 对 ACK 丢失的已提交 pending 做目标/锚点/DB checkpoint 验证并 ACK；
  2. 若边界入口仍有未解决的 tracker pending（仅内存、上次写盘失败等），用 `sampleOpLocked` 持久化该旧 pending 并结算一次，不把重试旧批当新切点，不循环追零；
  3. 再对仍未采样的尾量做**恰好一次**新的切点 `sampleOpLocked` + 结算；无旧 pending 的普通路径只有这一次新切点，不每次调用做两次新采样；
  4. 最后在仍持边界锁下验证目标身份/ledger 锚点（`verifyTrafficBoundaryDB`），再执行 reset 回调。无磁盘条目且 DB 断开或锚点回退时返回 `ErrTrafficDatabaseUnavailable`/`ErrTrafficRestoredSnapshot` 且不执行 reset。
- 真实 VLESS 双库新测试（`service/traffic_accounting_round3_test.go`）红/绿日志 `tmp/06b-logs/round3-01-reset-pending-red.log`、`round3-01-reset-pending-green.log`：
  - `TestTrafficAccountingResetBoundaryMemoryPendingTailBothBackends`：A=3/4 首次写盘注入失败只留 tracker pending；B=3/4 在边界前到达；带故障的边界调用不执行 reset 且保留 pending；恢复可写后边界得到 `total=base=6/8, current=0, cycle=1`，历史 A+B 合计 14 恰好一次；只有切点之后的 C=3/4 进入新周期（`total=9/12, base=6/8, current=3/4`，历史 21）。
  - `TestTrafficAccountingResetBoundaryACKLostPendingTailBothBackends`：A=3/4 已入库/ledger 记录/spool 已删但 `BeforeACKHook` 失败；B=3/4 在边界前到达；边界验证 ACK A 后对 B 做新切点并结算，得到 `total=base=6/8, current=0`，A/B 各一次；C 之后 `current=3/4`。
  - `TestTrafficAccountingResetBoundaryNoEntriesDBAndAnchorChecksBothBackends`：无磁盘条目、无 tracker 时关闭 DB 返回 `ErrTrafficDatabaseUnavailable`，回退 checkpoint 锚点返回 `ErrTrafficRestoredSnapshot`，均不执行 reset；恢复后允许恰好一次。
  - 原有 `ResetBoundaryFailureRetryAndPending`、`ResetSamplingInterleaving`、`CycleAttribution`（含无 tracker/回调失败/空批/重复周期/未知周期）同步回归通过。

### 12.3 隔离顺序、崩溃窗与证据内容校验（提交 d0d4b45）

- 先持久化阻断再动证据：新增 `quarantineTarget`（校验源为当前用户私有 0600 真实普通文件、`O_NOFOLLOW`+`os.SameFile`、完整 SHA256，绝不以路径/大小降级）、`completeQuarantine`（源/目标完整摘要必须匹配；已有同名目标必须是私有普通文件且摘要与源一致才允许删除源，目标为目录/symlink 时拒绝且不跟随/不删源）、`quarantineWithBlock`（①②③ 顺序）与 `quarantineFile`（仅证据移动原语，不含阻断写入，测试/内部复用）。`settleOneLocked.quarantine`、`loadEntriesWithLedger` 的 corrupt/duplicate、以及 `writeEntry` 复查与并发复查 corrupt 分支统一走同一条“先写 ledger 阻断、再移动证据”路径；原 `recordQuarantineBlock` 重复分支删除。阻断记录写入失败时 pending 源文件保持原字节且不生成 quarantine 证据；证据移动/同步失败时阻断已持久化。失败重试幂等（同内容同目标路径复用；不同内容分别保留）。
- 故障点验证（双库、真实重开）：`TestTrafficAccountingQuarantineBlockWriteFailureKeepsPendingBothBackends` 注入 ledger 阻断写入失败：源文件原字节保留、无 quarantine 文件、ledger 未阻断、旧 tracker pending 不被 ACK/用量 0；清除故障并重开 spool 后重试才隔离并阻断，旧 tracker pending 仍未 ACK，新 tracker 的 `Sample`/`Settle`/reset 均返回 `ErrTrafficNeedsReconciliation` 且不投递。
  `TestTrafficAccountingQuarantineCrashAfterBlockReopenBothBackends` 通过独立子进程在“阻断已持久化、证据未移动”处 `os.Exit(0)` 模拟崩溃：父进程重开 DB/spool 看到 `BlockedReason=corrupt`、计划目标路径存在且尚未创建、原 pending 损坏字节仍在、用量 0；新 tracker 的 Sample/Settle/reset 全部被阻断且不误 ACK/不丢证据；人工 clear 后重试把同一份证据移动到同一目标路径一次，阻断再次建立且状态路径一致；复核后再次 clear，旧 quarantine 证据不再永久阻断，新 tracker 可正常空批采样/结算且旧证据内容保持不变。
  `TestTrafficAccountingWriteEntryCorruptRecheckUsesBlockBeforeEvidence` 覆盖 writeEntry 复查分支同样先阻断后移动。
  `TestTrafficAccountingQuarantineEvidenceContentAndFileSafety` 覆盖：同名已存在目标被篡改为不同内容时拒绝删除源且双方保留；目录源拒绝；symlink 源不被跟随/移动且 decoy 不变；已存在目录/symlink 目标不被跟随且源保留；不可读/非私有源拒绝且源保留。原 `QuarantineRepeatedFailureIdempotent` 继续通过。
- 文档同步修正：§4/§11.5 隔离文件名更新为完整 SHA256 确定性命名并说明先阻断后移动；§3/§11.4/§11 的“真实第一批无 checkpoint/随机隔离文件名”过期描述已改为零水位行与当前隔离语义。

### 12.4 第三轮验证与未测

- 原始红绿日志：`tmp/06b-logs/round3-01-reset-pending-red.log`、`round3-01-reset-pending-green.log`、`round3-02-quarantine-order-red.log`、`round3-02-quarantine-order-green.log`；全量本轮服务检查 `round3-02-all-check.log`；最终双库定向/整包/`-race`/bundle 构建日志见 `round3-final-*.log`。
- 定向 `-race`、双库 SQLite+私有 PG17 Unix socket、真实 VLESS 回环与独立子进程重开、既有 `TestIntegrationV306ALegacySaveStatsIndependentTracker` 均要求通过；`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 `CGO_ENABLED=0 go build ./...` 要求通过（见最终日志）。
- 未测/边界：本轮未重复 50k/100k 大矩阵与持续多周期 P99（仍按 §11.6 门控命令/历史复核记录，不代表生产采集）；真实断电内核行为由确定性故障 hook/子进程/重开覆盖；非 Unix 文件锁/文件身份仍非发行平台未适配；生产接线仍按 §9 待集成，未启用。


---

## 13. 第四轮：合入 data schema、非普通 spool 文件收尾与 06B 首轮全计数链容量试跑

### 13.1 合并 data 与提交边界

- 起点：`ec80c187dd60b1b725648789ee2310392553835b`（干净）。
- 仅按授权执行 `git merge --no-ff --no-edit 5bf5912c38859410f0da162c86b5ee95cb79ae29`，合并提交 `60d2bb96b1748cdc0d3dd8d064c23165a110b3a5`，双亲 `ec80c187dd60b1b725648789ee2310392553835b` + `5bf5912c38859410f0da162c86b5ee95cb79ae29`；`git merge-base --all` 唯一为 `43cdc6d2b1add83d46edb1b42935d180a9ca75ae`。
- 核对：合并带入对方自 `43cdc6d` 独有 23 个文件（V5.1 确认绑定、`traffic_checkpoints` 注册为 `s-ui-21` 21 表、权威布局标记修复及对应测试/文档），合并后这些文件与 `5bf5912` 的 blob 逐一一致；我方自 `43cdc6d` 独有的 17 个文件在 merge 后相对我方父提交零改动；未合其他 SHA。
- 生产 schema 现由 `database.InitDB` 建立 21 张表（含 `traffic_checkpoints`）；本线 `setupTrafficAccountingDB` 已移除重复 `AutoMigrate(&model.TrafficCheckpoint{})`，改为显式断言生产建表存在且表计数=21（SQLite/PG）。独立的 `database/traffic_checkpoint_test.go` 单表 AutoMigrate 约束测试保持原样未改。新容量/恢复小样均只复用生产 `database.InitDB`。

### 13.2 项 1：非普通 spool 文件不阻塞、不当作空队列（提交 `9cf7862a900d5f7b46bcd15e306be9e3bfd06023`）

- `traffic_accounting_fs_unix.go`：共用打开助手 `trafficOpenNoFollow` 增加 `O_NONBLOCK`（Unix），因此 `readEntryFile` / `readInstallation` / `loadLedger` / lock 等对无写端 FIFO 不再卡在 open；打开后 `f.Stat` 立即按非普通文件拒绝；不 chmod、不跟随 symlink。`readInstallation`/`loadLedger`/`readEntryFile` 已知大小读取改为 `io.ReadFull`。
- `loadEntriesWithLedger` 对所有带 `*.entry.json` 后缀的目录项（包括目录/链接）都进入条目校验，不再用 `item.IsDir()` 跳过；`checkQueueCapacity` 同样按实际后缀 Lstat 并拒绝目录/symlink/非普通项，防止把坏类型视为空队列让 reset/ACK 越过；证据原样保留。
- 红绿证据：`tmp/06b-logs/round4-01-nonregular-red.log`（旧实现 installation/ledger/pending FIFO 子进程均 4s 超时被有界杀死，同后缀目录 reset 被放行、ACK 越过）、`round4-01-nonregular-green.log`（FIFO 入口不挂、返回错误且 FIFO 原权限 0600/类型不变、无 quarantine 移动；同后缀目录双库 reset/verified ACK 均拒绝且目录证据保留）。原始安全/重开隔离回归见 `round4-final-targeted-service.log`、`round4-final-full.log`。

### 13.3 项 2：显式门控全计数链容量试跑（提交 `18ee27b09c2fe6d20bf2e239b94c493990d689d1`）

- 新增 `service/traffic_accounting_capacity_test.go`，原 `TestTrafficAccountingScaleSyntheticGated` 保留未改。门控变量：
  - `SUI_TRAFFIC_CAPACITY_N` ∈ `{1000,50000,100000}`（未设时 SKIP，最大 100000 硬上限）；
  - `SUI_TRAFFIC_CAPACITY_BACKEND` ∈ `sqlite|postgres|空`（空=依次跑两库）；
  - `SUI_TRAFFIC_CAPACITY_ACTIVE_CYCLES` ∈ `3..5`（默认 3；总轮数=1 次预热+active 轮活跃完整周期）；
  - `SUI_TRAFFIC_CAPACITY_MAX_CYCLE_MS` 默认 120000（安全上限 ≤300000），任一轮超界即诊断并停止，不跑下一轮。
- 真实计数入口：`core.NewSessionTracker()` + `identity.WithPrincipal(ClientID=1..N, Name=cap-%06d)` + `RoutedConnection(ctx, capacityMemConn, metadata{RouteOutbound=cap-out-%06d, Inbound=cap-in}, nil, nil)`；`capacityMemConn` 为纯内存 `net.Conn` 替身，无 socket/网络、无每用户 goroutine、不直接捏 `TrafficBatch`、不改 core；N 个稳定 ID/N 个独立出站 tag，每周期所有用户上下行非零且金额按 `(ID,cycle)` 变化；历史 `EnableTraffic=true`、真实采样时刻、`BucketSeconds=60` 实际桶对齐。每周期完整走生产 `Sample`（tracker Read+周期 SQL+序列化+fsync 落盘）→ 真实本地 spool → `Settle`（事务内用量集合 SQL+历史 upsert+checkpoint+删 spool+ACK）→ SQLite/PG 生产 21 表；预热 1 轮 + 活跃 3 轮；活跃第 1 轮确定性注入 `trafficAccountingAfterApplyHook` 事务内失败（回滚），故障前后全量分块流式逐客户核对摘要一致（账差 0），清除注入后重放恰好一次并拒绝重复 ACK。
- 数据一致性/观测断言：每周期结果 `UnassignedClients=0`、`ChangedClients=N`、`Unassigned 字节 0`、`HistoryRows=4N+2`、`Chunks=ceil(N/150)`；tracker pending 在 Settle 前为同一 `(Instance,ID,payload)`、ACK 后清空且重复 `AckTrafficBatch` 返回 false；spool pending 深度峰值=1、健康/恢复后=0；每周期 batch ID 为 UnixNano 级（首 ID > 1<<60）且严格 +1 连续，checkpoint 仅 1 行且 `LastBatchID/LastDigest` 与批次一致；每次成功后按 keyset `LIMIT 1000` 流式核对全部客户端累计/基线 0/周期 0/当期/online_at/归属名（无逐用户 SQL），并查 `client_usage` 行数=N、全表孤儿=0；历史按 `GROUP BY resource,tag,direction` 流式核对入站/用户/出口每 tag 双向精确等于公式累计、distinct 入站 1/用户 N/出口 N、总流量=3×(up+down)，原始行数=每桶行数×实际桶数；`status` 中 `same_bucket_cycles/cross_bucket_cycles` 记录同桶冲突更新与跨桶插入，均实观测到。
- 运行命令（四组分开顺序执行，未并发；临时 SQLite + 本树 PG17 私有 socket 禁 TCP、`LC_ALL=C LANG=C`、`umask 077`、`SUI_DB_ENV_FILE` 指向不存在路径；硬件 Apple M5 Pro darwin/arm64，Go 1.27.3，PostgreSQL 17.10）：

```bash
export LC_ALL=C LANG=C
export SUI_DB_ENV_FILE="$PWD/tmp/absent.env"
export SUI_TEST_PG_DSN="postgres://yuzai@localhost:55467/postgres?host=$PWD/tmp/pg17/sock&sslmode=disable"
umask 077
SUI_TRAFFIC_CAPACITY_N=1000 go test ./service -run '^TestTrafficAccountingCapacityGated$' -count=1 -timeout 180s -v
SUI_TRAFFIC_CAPACITY_N=50000  SUI_TRAFFIC_CAPACITY_BACKEND=sqlite   go test ./service -run '^TestTrafficAccountingCapacityGated$' -count=1 -timeout 420s -v
SUI_TRAFFIC_CAPACITY_N=50000  SUI_TRAFFIC_CAPACITY_BACKEND=postgres go test ./service -run '^TestTrafficAccountingCapacityGated$' -count=1 -timeout 420s -v
SUI_TRAFFIC_CAPACITY_N=100000 SUI_TRAFFIC_CAPACITY_BACKEND=sqlite   go test ./service -run '^TestTrafficAccountingCapacityGated$' -count=1 -timeout 480s -v
SUI_TRAFFIC_CAPACITY_N=100000 SUI_TRAFFIC_CAPACITY_BACKEND=postgres go test ./service -run '^TestTrafficAccountingCapacityGated$' -count=1 -timeout 600s -v
```

- 五组均 PASS（每档两库各一次预热 + 3 个完整活跃周期；活跃第 1 轮含故障回滚+重放一次）。观察值（单次连续 4 轮峰值，3 个活跃周期不是可靠 P99；原始逐轮行见 `tmp/06b-logs/round4-capacity-{1k,50k-sqlite,50k-postgres,100k-sqlite,100k-postgres}.log`）：

| 后端 | N | max Sample ms | max Settle ms | max 成功轮 ms | max 含故障轮 ms | 失败 Settle ms | max Sample SQL | max Settle SQL | 分块 | 每轮历史行 | 最大 entry 字节 | 32MiB 余量 | seed/inject/verify ms | WAL 增量 | DB 增量 | RSS raw 后 | CPU user/sys s |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| SQLite | 1,000 | 18.86 | 43.64 | 54.51 | 78.56 | 24.05 | 9 | 32 | 7 | 4,002 | 110,689 | 33,443,743 | 7.1 / 6.7 / 13.8 | 1,009,400 | 1,009,400 | 55,820,288 | 0.183 / 0.030 |
| PG17 | 1,000 | 19.55 | 66.79 | 80.10 | 92.65 | 17.35 | 11 | 34 | 7 | 4,002 | 110,586 | 33,443,846 | 32.7 / 5.0 / 11.6 | 10,166,272 | 2,564,096 | 60,407,808 | 0.187 / 0.035 |
| SQLite | 50,000 | 145.11 | 1,095.42 | 1,221.83 | 1,911.78 | 689.95 | 131 | 1,209 | 334 | 200,002 | 5,678,693 | 27,875,739 | 303.6 / 267.7 / 614.3 | 66,669,840 | 66,800,912 | 257,982,464 | 8.232 / 0.411 |
| PG17 | 50,000 | 149.52 | 2,582.51 | 2,722.96 | 3,374.87 | 651.90 | 133 | 1,211 | 334 | 200,002 | 5,678,591 | 27,875,841 | 1,281.4 / 266.4 / 1,466.2 | 471,002,192 | 120,332,288 | 273,498,112 | 8.414 / 0.556 |
| SQLite | 100,000 | 275.39 | 2,121.31 | 2,380.09 | 3,763.00 | 1,382.91 | 256 | 2,408 | 667 | 400,002 | 11,378,697 | 22,175,735 | 598.6 / 563.7 / 1,068.7 | 95,052,520 | 95,249,128 | 457,424,896 | 17.248 / 0.669 |
| PG17 | 100,000 | 293.01 | 4,980.56 | 5,266.49 | 6,618.98 | 1,352.49 | 258 | 2,410 | 667 | 400,002 | 11,378,594 | 22,175,838 | 2,325.9 / 545.4 / 4,814.8 | 926,991,456 | 286,810,112 | 460,750,848 | 18.592 / 0.980 |

  说明：`max 成功轮 ms` = Sample + 成功 Settle；`max 含故障轮 ms` 额外含一次注入失败 Settle（回滚）。每成功轮显式事务 1 次 commit；失败轮额外 1 次显式 begin+rollback；Sample 无显式事务（只读/单语句）。逐轮 WAL/磁盘/RSS 记录见 summary 行（SQLite `wal_delta` 为实际 `-wal` 字节增长，PG 为 `pg_wal_lsn_diff` 区间增量，PG WAL 受共享集群其他活动影响仅作量级参考，`db_delta` 为 `pg_database_size` 精确增量）；`maxrss_raw` 为 Darwin `getrusage` 原始字节单位（进程含测试夹具，非纯 accounting RSS）。目标“每 10s 周期全链 ≤5s”：50k 两库与 100k SQLite 的成功轮均 ≤5s；100k PG 的最大成功轮采样 `5,266.49ms` 略高于 5s 目标（+266ms，仍远低于 10s 节拍与 120s 安全上限），记录为观察到的目标差距，未调上限、未关历史或放宽断言。
- 历史总量/唯一数（最终流式核对；入站 1 个公共 tag、用户 N 个、出口 N 个）：

| 后端 | N | 入站 up/down | 用户 up/down (distinct) | 出口 up/down (distinct) | 桶数/原始 stats 行 | 同桶更新/跨桶插入轮数 |
|---|---:|---:|---:|---:|---:|---:|
| SQLite | 1,000 | 665,980 / 1,075,144 | 同值 (1,000) | 同值 (1,000) | 1 / 4,002 | 3 / 1（两者均发生） |
| PG17 | 1,000 | 665,980 / 1,075,144 | 同值 (1,000) | 同值 (1,000) | 1 / 4,002 | 3 / 1 |
| SQLite | 50,000 | 33,495,320 / 53,897,444 | 同值 (50,000) | 同值 (50,000) | 2 / 400,004 | 2 / 2 |
| PG17 | 50,000 | 33,495,320 / 53,897,444 | 同值 (50,000) | 同值 (50,000) | 1 / 200,002 | 3 / 1 |
| SQLite | 100,000 | 66,998,740 / 107,796,184 | 同值 (100,000) | 同值 (100,000) | 1 / 400,002 | 3 / 1 |
| PG17 | 100,000 | 66,998,740 / 107,796,184 | 同值 (100,000) | 同值 (100,000) | 2 / 800,004 | 2 / 2 |

  （最终核对额外断言 `raw_rows == 4N+2 × buckets`、三个资源总量精确相等、`client_usage` 全表逐客户累计/基线0/当期/周期0/归属无误、`Unassigned=0`、孤儿=0、重复 ACK 拒绝、故障前后全量使用摘要一致；锁等待未测 `lock_wait=not_measured`，单消费者顺序运行无并发锁争用观测。）
- 1k 双库小样日志：`tmp/06b-logs/round4-capacity-1k.log`；另 `round4-final-capacity-1k-race.log` 双库 `-race` 通过。

### 13.4 真实确认恢复小样（`18ee27b`）

- `TestTrafficAccountingRestoreBackupConfirmedRejectsStaleLedgerBothBackends` 双库 PASS（日志 `round4-final-backup-restore.log`）：生产 `InitDB` 21 表下，批1提交（usage 5/6、checkpoint 9501）→ 真实 `database.BuildBackup` 生成 `.suibak`（`schemaLayout=s-ui-21`）并用 `InspectBackup` 取得确认 manifest → 随后提交批2（12/14、ledger anchor 9502）→ 将批3（9/10）采样落入真实 spool → `database.RestoreBackupConfirmed` 恢复旧备份回到批1水位（DB usage 5/6、checkpoint 9501，ledger anchor 仍 9502）。此后 `Settle` 拒绝盲投批3（`ErrTrafficRestoredSnapshot`/目标不匹配隔离，批3证据进入 quarantine，DB 仍 5/6，checkpoint 仍 9501，spool pending 清空），`RunTrafficResetBoundary` 亦拒绝且不执行 reset 回调、不改水位。未改任何生产恢复入口，非删除 checkpoint 模拟。

### 13.5 第四轮验证与未测

- 红绿：`tmp/06b-logs/round4-01-nonregular-red.log`、`round4-01-nonregular-green.log`；容量原始日志 5 份 `round4-capacity-*.log`；恢复小样 `round4-final-backup-restore.log`。
- 回归：`round4-final-targeted-service.log`、`round4-final-race.log`、`round4-final-capacity-1k-race.log`、`round4-final-full.log`（`go test ./service ./database -count=1` 双库 PASS）、`round4-final-build-vet.log`（`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 `CGO_ENABLED=0 go build ./...` PASS）。
- 未测/边界：容量测试为合成稳定标签/内存计数器替身 + 真实双库/本地 spool，不包含真实认证握手、真实协议路由、并发会话/公网 IP、独立公网出口或生产 cron；仅 1 次预热+3 个活跃周期，不是持续 4h/24h 或可靠 P99；总进程 RSS/CPU 含测试夹具且 Darwin raw 单位，非纯 accounting 子进程指标；锁等待未测；100k PG 最大成功轮 5.27s 略超 5s 目标；未触发 32 MiB 上限（最大 entry 11.38MB，余量 22.18MB）；未重复原手工批重放 50k/100k 矩阵及 Linux 系统服务/安装；生产写入接线仍留给后续 06B 集成，未启用。


---

## 14. 第五轮：测量口径修正、PG 历史主耗时窄改与同口径复测

### 14.1 提交、范围与基线

- 起点：`7ea490f3cc4292a47c9346a238e29b6f1ffbaf23`（干净），未合任何 SHA。
- 本地提交：
  1. `4584212a9269bcc6ca5dc4f99a49d997c9289dbd` — `test(accounting): separate production-same timing from diagnostics and fix bucket/observed accounting`
  2. `bda811588dd35ed343de92fdfad82dc1e1ebbf5a` — `test(accounting): count history distinct tags across buckets`
  3. `2101fad5649c28793e587160790b7f0126ea92d6` — `perf(accounting): use bounded PG set-update path for existing history buckets`（生产改动，仅 `service/traffic_accounting.go`）
  4. `f43640fe60c18978017bd85190fe754e4f700700` — `test(accounting): cover PG partial history bucket and deterministic bucket boundary`
  5. `eb2411ed2f2f90c06f0e21ff1ffba5d3be3dce2b` — `perf(accounting): bound PG history chunk at 64MiB for single 100k update`
  6. 本文件所在文档提交（最终 HEAD 以 `git rev-parse HEAD` / `worker_done` 为准）。
- 未改模型、schema、旧 `SaveStats/GetStats`（`upsertStats` 原路径/`service/stats.go` 未改）、旧消费者、cron、API、core、接线；未加依赖、未改共享实例设置。

### 14.2 测量口径修正（提交 4584212、bda8115）

- 旧 §13 的 `CAPACITY_SUMMARY` 首次样本口径存在偏差，本节数据取代 §13 的容量判断：`first_batch_id` 改为真正记录 cycle0 的 batch ID 并单独记录 `last_batch_id`、`first_big_id_ok`；以实际采样时间的 `BucketSeconds=60` 桶区分 `first_write`（首次初始化桶）、`same_bucket_update`（同桶冲突更新）、`cross_bucket_insert`（真正跨桶插入），并分别计数（旧实现把首个空桶误记为 cross_bucket，且 `first_batch_id` 实为最后值）；同桶/跨桶通过与 Settle 前该桶已有行数和前后实际桶日期双重断言。
- 逐桶核账：`capacityVerifyHistory` 不再只按 `(resource,tag,direction)` 跨桶相加；现在流式读取 `stats` 原始行 `(date_time,resource,tag,direction,traffic)`，用实际采样落入该 `date_time` 的周期集合逐桶计算期望金额，逐桶逐 tag 双向精确核对，同时校验每桶行数=`4N+2`、桶内所有用户/出口方向掩码齐全、全局 distinct 数（按跨桶 union 计算，修复 bda8115 初版把每桶 distinct 相加为 2N 的测试缺陷）、资源方向总量一致、原始行数=`每桶行数×桶数`。小样 `TestTrafficAccountingCapacityDeterministicBucketBoundaryBothBackends`（`round5-final-buckets-partial.log`）以真实 Sample 时间 + 合法 `BucketSeconds` 选项（首轮 `1<<40` 强制桶 0、第二轮真实 `BucketSeconds=60`）确定性产生两桶，验证每桶入站/用户/出口各向金额与 2 桶 12 行，不手造 batch、不改 Sample 时间、不用 sleep。
- 预期/实测分离：每轮日志区分 `expected_cycle_up/down` 与从 DB 聚合观察的 `observed_total/cycle_up/down`、`observed_usage_rows`、`expected/observed_bucket_traffic`；故障前后逐客户全量流式摘要与观察总量一致；总结中的 `observed_usage_rows/orphans/total_up/down/history_*_distinct/unassigned/ack_observed_cycles/duplicate_ack_rejected_all/fault_*` 均来自实际观测返回值，不再写死事务次数、distinct 或输入金额。事务/commit/rollback 由测试专用 `gorm.ConnPool` 包装器观测：发现 Sample 第 0 轮 GORM 默认 Create 事务 begin+commit 1 次、后续 Sample 0 次、每轮 Settle 显式 begin+commit 1 次、故障尝试 begin+rollback 1 次（日志 `tx_*` 分列）。
- 日志口径分离：生产口径端到端设置 `db.Logger=gormlogger.Discard`（与 `database/db.go` 非 debug 相同），`trafficSQLCounter.Trace` 不再调用 GORM `fc()` 渲染 SQL 参数（只计数）；诊断模式由 `SUI_TRAFFIC_CAPACITY_DIAGNOSTIC=1` 打开测试专用包装器，记录事务、SQL 条数、分类耗时、ACK（现有 `BeforeACKHook` 测 ackLiveTracker）、spool 重读校验（单独 `lockOp`+`loadEntriesWithLedger` 计时，不进入 Sample/Settle 计时）并输出单独 `CAPACITY_DIAGNOSTIC_CYCLE/SUMMARY` 行；生产口径与诊断结果分列，互不混用。
- SQLite WAL 说明：生产 `database/db.go` 的 SQLite DSN 为 `_journal_mode=WAL&_busy_timeout=10000&_cache_size=-200&_txlock=immediate`，未设置 `wal_autocheckpoint`，沿用 SQLite 默认 1000 页（约 4MiB）自动检查点；容量测试中的 `PRAGMA wal_autocheckpoint=0` 仅用于观测本次运行的 WAL 增长，不代表生产配置，因此测试 `wal_delta` 是未触发自动检查点时的量级参考，不是生产稳态 WAL 大小。
- 最小时延诊断（100k PG，诊断口径，`round5-measure-100k-pg-diag.log` 改前）：Sample SQL≤260/131ms；Settle SQL≤2412，其中同桶历史冲突更新平均约 `2,613ms`（首写约 `1,280ms`）、usage SQL 4 轮合计 `2,316ms`（约 0.58s/轮）、ACK 4 轮合计 `244ms`（~61ms/轮）、checkpoint SQL 合计 `2.6ms`、commit 合计 `0.35ms`、spool 重读校验合计 `720ms`（~180ms/轮）、失败回滚使用 SQL 仅 usage 约 `731ms`；`pg_stat_activity` 采样锁等待最大 0。证据表明主要耗时为 PG 同桶历史 `INSERT ... ON CONFLICT DO UPDATE`（40 万行冲突更新与重复唯一索引检查），其次为 usage 集合 SQL，ACK/checkpoint/commit 很小。

### 14.3 最小生产窄改（提交 2101fad、eb2411e；已在第六轮整段移除，见 §15）

- 仅 `service/traffic_accounting.go` 的 06B 历史写入调用改为 `upsertTrafficHistory`；SQLite 路径仍直接调用原 `upsertStats`（未改 `service/stats.go` 与旧 `SaveStats`/旧测试）。
- PG 路径按桶是否存在选择：
  - 桶不存在（首次/新跨桶）：保持原 `upsertStats` 的 `INSERT ... ON CONFLICT` 路径（保留重复键/并发冲突语义）。
  - 桶已存在（同桶更新）：每批有界 `jsonb_to_recordset`（上限 500,000 行/64MiB）执行 `UPDATE stats AS s SET traffic = s.traffic + v.traffic FROM jsonb_to_recordset(...) WHERE s.date_time=? AND s.resource=v.resource AND s.tag=v.tag AND s.direction=v.direction`，单条集合 UPDATE 处理 100k 的 400,002 行；若 `RowsAffected < len(rows)`（桶中仅部分 tag 存在的真实边界），再对该批剩余键执行 `INSERT ... WHERE NOT EXISTS ... ON CONFLICT DO UPDATE traffic=stats.traffic+EXCLUDED.traffic` 仅补缺失键且保持累加语义。历史粒度、`(resource,tag,date_time,direction)` 冲突键、双向明细、同事务计费/历史/checkpoint、迟到/重放/未归属/溢出/32MiB spool 上限全部不变。
- 回归测试 `TestTrafficAccountingHistoryPartialBucketAndRepeatedUpdateBothBackends`：同桶首批部分键、第二批新增用户/出口/Unmanaged 且旧键累加、第三批全旧键重复累加，双库核对每 tag 双向精确金额、14 行无重复、客户端用量精确；`round5-final-buckets-partial.log` PASS。旧 `upsertStats`/旧 SaveStats 双库整包回归通过。

### 14.4 同口径前后对照与最终观测（硬件 Apple M5 Pro darwin/arm64、Go 1.27.3、私有 PG17.10 socket 禁 TCP、临时 SQLite、077）

- 100k PG 生产口径（`db.Logger=Discard`，无 SQL 参数渲染；每轮真实 Sample 时间，1 预热 + 3 活跃周期，cycle1 在 `trafficAccountingAfterApplyHook` 注入失败后同周期重放恢复；该 hook 位于 `ApplyUsageBatch` 用量 SQL 之后、历史 upsert/checkpoint/commit 之前，失败走事务 rollback，不是历史写入后回滚；原始日志）：
  - 改前（代码 4584212，`round5-measure-100k-pg-prod.log`）：warmup 成功轮 `2,912.84ms`；健康活跃最大 `3,838.95ms`；故障恢复成功轮 `5,019.11ms`；含失败尝试完整轮 `6,361.95ms`；max Sample `356.29ms`、max Settle `4,662.83ms`。
  - 改后观测 A（32MiB 分块代码 2101fad，`round5-final-100k-pg-prod.log`）：warmup `2,893.72ms`；健康活跃最大 `3,693.37ms`；故障恢复成功轮 `4,538.78ms`；含失败完整轮 `5,744.62ms`（failed settle `1,205.85ms`）；max Sample `269.70ms`、max Settle `4,269.08ms`。
  - 改后最终代码观测 B（64MiB 单块代码 eb2411e，`round5-final-100k-pg-prod2.log`）：warmup `3,398.49ms`；健康活跃最大 `4,238.92ms`；故障恢复成功轮 `4,768.04ms`；含失败完整轮 `5,896.65ms`（failed settle `1,128.61ms`）；max Sample `294.68ms`、max Settle `4,483.25ms`。
  - 100k PG 最终诊断口径（`round5-opt4-100k-pg-diag.log`）：同桶历史平均约 `2,906ms`（单轮 3.6/2.8/2.3s，受共享主机负载波动）、usage 4 轮合计 `2,767ms`、ACK 合计 `216ms`、spool 重读校验合计 `696ms`、Sample SQL 合计 `138ms`、失败 SQL 合计 `722ms`、checkpoint `27ms`、commit `0.31ms`；诊断包装器运行本身出现一次成功轮 `5,040.86ms`，与生产口径结果分列，不作生产时延结论。
  - 纠正与边界：A 为 32MiB 分块（2101fad），B 才是最终 64MiB 代码（eb2411e）；B 的正常最大成功轮 `4,238.92ms` 高于改前 `3,838.95ms`（也高于 A 的 `3,693.37ms`），说明该优化收益不可重复，且两者都只有 1 预热+3 活跃样本，**均不是 P99**。本节只做了 100k PG 前后对照和 50k SQLite 回归；上一轮 §13 的 PG50k、SQLite100k 是旧日志/旧测量口径（`trafficSQLCounter.Trace` 仍渲染参数、bucket 分类未修正），**不能当成本轮生产日志口径通过**，本轮未用新口径重跑它们。本节旧结论不再作为放行依据；该 PG 快路径随后因并发正确性缺陷在第六轮整体移除（见 §15）。含注入失败完整轮只是失败点（afterApply 早于历史写）下 usage SQL 作废+重放额外约 1.1–1.2s，非历史写后回滚；生产诊断与实际结果分列。
- 50k SQLite 受影响回归（`round5-final-50k-sqlite.log`，生产口径）：warmup `1,152.69ms`、健康活跃最大 `1,173.64ms`、故障恢复 `1,147.93ms`、含失败轮 `1,819.69ms`；observed buckets=2、`first_write=1/same_bucket_update=2/cross_bucket_insert=1`、`observed_history_raw_rows=400,004`、每桶金额/总量/逐客户核对全通过（SQLite 路径未改）。
- 1k 双库小样（`round5-final-1k-prod.log`、`round5-final-1k-diag.log`）：SQLite/PG 生产口径最大成功轮 `56.51ms/81.48ms`（Sample 19.36/26.68、Settle 40.45/54.80），warmup/健康/故障恢复分列，fault diff zero、单次 ACK、观测用量/历史/桶金额/归属全通过；`round5-final-capacity-1k-race.log` 双库 `-race` PASS。确定性跨桶/部分桶测试双库 PASS（`round5-final-buckets-partial.log`）。
- 最终校验：`round5-final-race.log`（新部分桶/确定性跨桶/旧 V3 回归 `-race` PASS）、`round5-final-capacity-1k-race.log`、`round5-final-full.log`（`go test ./service ./database -count=1` 双库整包 PASS）、`round5-final-build-vet.log`（`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 `CGO_ENABLED=0 go build ./...` PASS）。
- 未测/边界：容量仍为合成标签/内存 net.Conn 计数器 + 真实双库/本地 spool，不含真实认证/协议握手/同一账号并发会话/独立公网 IP/生产 cron；每档仅 1 预热+3 活跃轮，不是 P99；进程 RSS/CPU 含测试夹具且 Darwin raw；锁等待仅 PG 周期末 `pg_stat_activity` 采样最大 0，SQLite 未测；PG WAL 增量受私有集群其他测试活动影响仅量级参考；SQLite 测试关闭自动检查点以观察 WAL，生产默认 1000 页检查点；未重复整套 50k/100k 双库矩阵（仅 100k PG 前后对照、1k 双库、50k SQLite 回归），生产接线仍未启用。


---

## 15. 第六轮：移除并发不安全 PG 历史快路径并恢复原子 upsert 回归

### 15.1 起点、提交与生产文件边界

- 起点：`7bee0150df7eea2bf02ab7cb877d4d804f3a9a08`（干净），未合任何 SHA。
- 完整父链与提交（`7bee0150df7eea2bf02ab7cb877d4d804f3a9a08` 之后）：
  1. `f782ecbe0431a6e61a000ebbc5dc862b75e270c4` — `fix(accounting): restore atomic history upsert to prevent concurrent silent loss`（仅 `service/traffic_accounting.go`）
  2. `c79b207628edf45a21f9330ed85dd0e25851b96c` — `test(accounting): reproduce PG history overlap and verify rollback replay ACK`
  3. `bad5a5e14f9f75e781ab5a3c6c1979c2967d13ce` — `docs(accounting): record removal of unsafe PG history path and atomic upsert evidence`
  4. `ecd90eb5cb362e5b2631712e713a476f8d793cec` — `test(accounting): drive PG overlap regression through production Settle and clean up failures`（仅测试夹具；未改生产）
  5. `037f927150d64d6e2991a578bfe975b78ecd634e` — `docs(accounting): record PG overlap fixture cleanup and archive proof`
  6. `d74f55b1fff0fd936d4e88ba273c54e46a9bc6a8` — `docs(accounting): fix early-error evidence wording`
  7. `b4c5c77e6903e9725198cc5ae126805ca3ca7067` — `test(accounting): bound PG overlap SQL contexts and order rollback hook cleanup`（仅测试夹具；未改生产）
  8. 本文件所在文档提交（最终 HEAD 以 `git rev-parse HEAD` / `worker_done` 为准）。
- 生产恢复结果：`git diff 7ea490f3cc4292a47c9346a238e29b6f1ffbaf23 -- service/traffic_accounting.go` 为 0 行，即 06B 历史写入完全回到既有原子 `upsertStats`（`INSERT ... ON CONFLICT DO UPDATE traffic=stats.traffic+EXCLUDED.traffic`）路径；第五轮的 `upsertTrafficHistory`/JSONB `UPDATE` + `NOT EXISTS` 补插及 `trafficPGStats*` JSON 分块估算代码全部删除，未保留不安全快路径，因此不存在按估算切分/JSON 转义漏算路径；spool 32MiB 上限未扩大。未改 `service/stats.go`、模型、schema、旧消费者、cron、API、接线、依赖或共享实例设置；无新增表、无全表锁、无重试循环。

### 15.2 并发缺陷红灯/绿灯与真实交错证据

- 缺陷机理（双会话历史 SQL，不宣称单消费者客户用量已丢）：已有同桶 `outbound/a/up=100`；事务 A 写 `a+=5,b+=7` 时旧快路径先 `UPDATE` 命中 a、未命中 b；事务 B 在 A 的 UPDATE 之后提交 `b=20`；A 第二条 `INSERT ... WHERE NOT EXISTS` 的新快照看到 b 已存在遂跳过 A 的 b+=7，双方成功但最终 `a=105,b=20`（应为 `b=27`），随后会推进 checkpoint 造成静默漏记历史。
- 真实 PG17 独立连接确定性回归 `TestTrafficAccountingPGHistoryConcurrentInsertAtomicBothDirections`（`round6-01-pg-overlap-red.log` 红、`round6-01-pg-overlap-green.log` 绿）：
  - 屏障：独立连接 `txL` 用 `SELECT id FROM stats ... WHERE tag='a' AND direction=true FOR UPDATE` 锁住已有 a 行；连接 A 调生产历史写入；以有界（5s）`pg_stat_activity wait_event_type='Lock'` 轮询确认 A 实际进入目标锁等待交错（`lock_wait_observed=true`，无 sleep）；连接 B 用生产历史写入插入 `b=20` 并提交；释放 `txL`；有界等待 A 完成。日志明确打印 `PG_HISTORY_OVERLAP ... traffic_a=... traffic_b=... lock_wait_observed=...`。
  - 红灯（旧快路径）：`traffic_a=105 traffic_b=20 lock_wait_observed=true`，`b=27` 断言失败，真实进入目标交错。
  - 绿灯（恢复原子 upsertStats）：`traffic_a=105 traffic_b=27 lock_wait_observed=true`；随后回滚/重放场景：同样交错下 A 回滚后 `a=100,b=20`（B 的 20 保留、A 的 5/7 全撤销），新事务重放 A 后 `a=105,b=27`（双方各累加一次）。
- 同测试套件 `TestTrafficAccountingPGHistoryRollbackReplayACK` 验证完整结算链路的回滚/重放/ACK：真实 tracker 采样生成待结算批次（history 开启）后，在 `trafficAccountingBeforeCommitHook`（历史/用量/checkpoint 已写入事务但提交前，hook 内 `tx.Rollback()`）注入提交前失败，Settle 返回 `ErrTrafficCommitUncertain`；断言历史行=0、客户端用量=0、spool pending 仍为 1、tracker pending 未 ACK；清除 hook 后重放 Settle 成功，`stats_rows=6, history_total=900, usage=100/200`，ACK 一次且重复 `AckTrafficBatch` 返回 false（`PG_HISTORY_SETTLE ... ack_once=true`）。
- 现有 `TestTrafficAccountingHistoryPartialBucketAndRepeatedUpdateBothBackends`、`TestTrafficAccountingCapacityDeterministicBucketBoundaryBothBackends` 在新原子路径下双库继续通过（`round6-02-targeted.log`）。

### 15.3 第六轮最终验证与实测界限

- 1k 双库生产口径（`round6-final-1k-prod.log`，1 预热+3 活跃，cycle1 afterApply 失败重放）：SQLite 最大成功轮 `144.79ms`、健康最大 `90.71ms`、故障恢复 `51.77ms`、含失败轮 `67.75ms`；PG 最大成功轮 `212.66ms`、健康最大 `129.94ms`、故障恢复 `212.66ms`、含失败轮 `264.28ms`（共享主机当时存在短时负载波动，仅客观记录本次观测）；两库均 `first_write=1/same_bucket_update=3/cross=0`、`observed_usage_rows=1000`、`orphans=0`、`unassigned=0`、`observed_total_up/down=665,980/1,075,144`、`ack_observed_cycles=4`、`duplicate_ack_rejected_all=true`、`fault_diff_zero=true`、`fault_recovery_verified=true`、历史每桶逐 tag 精确核对通过。
- 最终唯一一组 100k PG 生产日志口径 1+3（`round6-final-100k-pg-prod.log`，未再调参或重跑矩阵）：warmup 成功轮 `3,889.81ms`；健康活跃最大成功轮 `4,750.91ms`；故障恢复成功轮 `3,931.95ms`；含注入失败完整轮 `4,979.08ms`（failed settle `1,047.13ms`，afterApply 位于 usage SQL 后、历史写前）；max Sample `291.46ms`、max Settle `4,459.46ms`；`first_write=1/same_bucket_update=3/cross_bucket_insert=0`（实际 1 桶，真实同桶冲突更新发生）、`buckets=1/raw_rows=400,002`；`observed_usage_rows=100,000`、`orphans=0`、`unassigned=0`、`observed_total_up/down=66,998,740/107,796,184`、历史入站/用户/出口每向总量相同、distinct `1/100,000/100,000`、故障前后总量一致、`ack_observed_cycles=4/duplicate_ack_rejected_all=true`、PG 锁等待周期末采样 `0`；本次单组样本全部 ≤5s，但仅 4 个周期观测，**不是可靠 P99，也不代表后续运行必然≤5s**。
- 诊断口径可复用边界：最终生产代码与 7ea490f 完全一致，故 `round5-measure-100k-pg-diag.log`（同代码、诊断 profiler）仍可参考其阶段拆分：同桶历史冲突更新约 2.6s/轮、usage 约 0.58s/轮、ACK 约 61ms/轮、spool 重读校验约 180ms/轮、checkpoint/commit 极小；诊断包装器与生产 `Discard` 口径分开，不作为生产时延结论；未对最终代码新增 100k 诊断跑，避免按任务要求额外重跑矩阵。
- 回归/竞态/构建：`round6-02-targeted.log`（新并发/回滚重放 ACK/部分桶/确定性跨桶/真实恢复/V3 旧路径 PASS）、`round6-final-race.log`（同组测试含 1k 容量 `-race` 双库 PASS）、`round6-final-full.log`（`go test ./service ./database -count=1` 双库整包 PASS）、`round6-final-build-vet.log`（`go build ./...`、`go vet ./...`、`git diff --check`、Linux amd64/386 `CGO_ENABLED=0 go build ./...` PASS）。
- 未测/边界：本轮只测 1k 双库、受影响回归/race/整包/构建与最终一组 100k PG 生产口径；未重复 50k/100k 双库或 SQLite100k/PG50k 大矩阵，未把前轮旧口径结果当本轮通过；并发回归针对双会话历史 SQL 交错，不宣称单消费者 client_usage 已丢或已有生产多消费者；无真实认证/协议/并发会话/公网 IP/cron；RSS/CPU 含夹具且 Darwin raw，SQLite 锁等待未测，PG WAL 增量受共享私有集群活动影响；生产接线仍未启用。


### 15.4 并发回归夹具修正与经 Settle 的真实选择证明（提交 ecd90eb）

- 仅修改 `service/traffic_accounting_round6_pg_concurrency_test.go` 与本节文档；`bad5a5e` 之后生产代码零改动（`service/traffic_accounting.go` 仍与 `7ea490f` 一致），未跑容量矩阵/整包/发行构建，仅跑本组定向与 `-race`、`git diff --check`。
- 夹具可靠性与早退收尾：
  - 合并提交/回滚两个场景的重复逻辑到 `runPGSettleOverlap`；事务 A 只用单个缓冲结果 channel `aDone`（`pgSettleOutcome`），不再有 `upsertDone/finishDone/decision` 多通道在 Begin/upsert 失败时漏发导致等待 `finishDone` 死锁或 T.Fatal 留下等待 `decision` 的 goroutine。
  - 所有失败路径均先 `txL.Rollback()` 释放 `FOR UPDATE` 行锁，再在 5s 有界超时内从 `aDone` 回收 A 协程，并返回原始操作错误（B 错误/等待错误/L 回滚错误分别保留，不用 `t.Fatal` 留下事务或等待协程）；`BeforeCommit/AfterApply` hook 的恢复顺序已由 §15.5 统一收口为 A/B 确认结束后才复位。
  - A 目标等待判定不再查库内任意 lock：A/B 使用独立 gorm 连接并设置 DSN `application_name`（`cap_settle_a`/`cap_settle_b`），用 `pg_stat_activity.application_name=? AND wait_event_type='Lock' AND ? = ANY(pg_blocking_pids(pid))` 精确确认 A 的会话等待在 L（`SELECT pg_backend_pid()`）持有的行锁上，日志输出 `lock_wait_observed=true`；等待循环同时非阻塞检查 `aDone`，A 在进入锁等待前出错时立即走早退清理路径。
  - 故障小样 `TestTrafficAccountingPGHistoryOverlapEarlyErrorCleanup`：在 `trafficAccountingAfterApplyHook` 注入 A 早期错误（位于历史写入/锁等待之前，且未启动 B）；结果 `PG_OVERLAP_EARLY_ERROR original_error_preserved=true elapsed_ms=79.29 early_cleanup_ms=2.63 lock_released=true pending_retained=true b_started=false`（race 日志为 2.46ms），`errors.Is(err, sentinel)` 保留原错误，L 锁由随后 `SELECT ... FOR UPDATE NOWAIT` 验证已释放，A pending/spool 仍保留、未误 ACK，无 sleep、无 goroutine 残留。
- 并发提交场景改为真正经过生产 `TrafficAccounting.Settle` 选择历史写入：使用真实 `core.NewSessionTracker` + 纯内存 `capacityMemConn`/`RoutedConnection` 注入 `inbound=pg-in-a/pg-in-b` 与 `outbound=a(5)/b(7)`、`b(20)` 流量，经 `Sample`（`BucketSeconds=1<<40` 仅作为合法桶选项使 A/B 同桶 0，真实采样时间不变）落 spool；A/B 两个 `TrafficAccounting` 实例使用独立 PG 连接与各自 pending/checkpoint 同时调用 `Settle`。测试不再直接调用 `upsertStats`，因此被测实现若切回旧 `UPDATE + NOT EXISTS` 快路径，该用例会实际走旧路径并失败。
  - 当前 HEAD（原子 `upsertStats`）绿日志 `tmp/06b-logs/round7-current-green.log`：commit 场景 `PG_SETTLE_OVERLAP mode=commit traffic_a=105 traffic_b=27 lock_wait_observed=true a_ack=true b_ack=true pending_a=false pending_b=false spool_a=0 spool_b=0 duplicate_ack_rejected_a=true duplicate_ack_rejected_b=true`；rollback 场景 A 在 `BeforeCommitHook` 注入 rollback 后 `traffic_a=100 traffic_b=20`、pending_after_rollback=true/spool_after_rollback=1、replay 后 `105/27`、pending/spool 清空、A/B 重复 ACK 均拒绝；`TestTrafficAccountingPGHistoryRollbackReplayACK` 保持事务前失败路径 `stats_rows=6 history_total=900 usage=100/200 ack_once=true`。
  - 私有归档旧实现证明（不切分支、不改历史、不动生产）：用 `git archive 7bee0150df7eea2bf02ab7cb877d4d804f3a9a08 | tar -x -C <mktemp私有目录>`，仅复制同一份 `service/traffic_accounting_round6_pg_concurrency_test.go` 到归档的 `service/`，在相同 PG17 私有 socket 环境执行该并发用例；日志 `tmp/06b-logs/round7-archive-7bee015-red.log` 显示**编译成功**并实际进入目标交错后失败：`PG_SETTLE_OVERLAP mode=commit traffic_a=105 traffic_b=20 lock_wait_observed=true ...`、`concurrent additive traffic = a:105 b:20, want a:105 b:27 (silent loss of new-key increment)`（rc=1，非编译错误）。证明同一测试会拒绝旧路径而不是依赖手动指定函数。
- 定向 `-race`：`round7-current-race.log` 中上述并发/回滚/早退收尾/事务前失败四类用例全部 PASS（并发 `a=105/b=27`、回滚 `100/20→105/27`、早退 2.46ms 清理、ACK 一次）；`git diff --check` 无输出。本轮未重跑容量矩阵、整包或 Linux 发行构建，未改任何旧测试断言/统计路径/生产接线。


### 15.5 PG 夹具 SQL 有界取消、统一清理与 B 超时小样（提交 b4c5c77）

- 范围：仅 `service/traffic_accounting_round6_pg_concurrency_test.go` 与本 §15 文档；生产代码仍与 `7ea490f` 逐字一致，未改旧业务断言/其他文件/版本/推送/发布/接线；按本轮指令未重跑旧树 `7bee015`、容量矩阵、整包或发行构建，仅定向与 `-race`、`git diff --check`（077、私有 PG17 无 TCP Unix socket）。上轮归档红证 `round7-archive-7bee015-red.log` 仍留作旧路径真实交错证据，本轮未再重跑归档树。
- SQL 有界与统一清理（`runPGSettleOverlap`）：
  - A、B 的 `Settle` 分别通过 `dbA.WithContext(ctxA)` / `dbB.WithContext(ctxB)` 注入有界上下文（SQL 默认 8s；B 小样 600ms），使阻塞 SQL/事务在本地 deadline 或取消时终止；`defer cancelA()`/`defer cancelB()` 在函数返回时先于清理执行，A 的结果等待超时不再只是 5s `select` 而会真正取消 SQL 并回收协程；等待观测 `pg_stat_activity` 查询也带 5s 上下文，L 建锁 `SET LOCAL lock_timeout='2s'`，seed/读取/回放均带上下文。B 在独立协程中执行并经有界结果 channel 回收（用于等待观测，不丢弃）；无裸 goroutine 泄漏。
  - 单一 defer 清理统一处理 L 释放、A/B 有界回收（各 5s）、成功后恢复 hook；清理错误用 `errors.Join` 与原错误合并（原错误保持 `errors.Is` 可识别且清理失败可见），删除原先各分支重复清理与丢弃 `collectErr` 的逻辑；若 A/B 未能确认结束则不复位全局 hook 并报告清理失败。去掉未使用的 `seedHistoryRow`/`readOutboundTraffic` 包装，选项集中为 `pgOverlapOptions{rollbackA,earlyErr,lockB,bTimeout}`。
  - Hook 顺序：回滚注入在启动 A 前固定，通过 A 上下文私有 marker（`pgOverlapHookContextKey`）与 `atomic.Bool` 单次触发只作用于 A 首次事务，B 的并发事务不受影响；A/B 全部确认结束后才恢复全局 `BeforeCommit/AfterApply` hook，不再于 A 活跃期间（原 line 385）改写全局 hook。早退 `afterApply` 注入同样在启动 A 前设置，由统一 cleanup 在 A 回收后恢复。
- 新增 B 等锁超时小样 `TestTrafficAccountingPGHistoryBTimeoutCleanupThenNormal`（`lockB=true, bTimeout=600ms`）：
  - L 同时 `FOR UPDATE` 锁住已有 `a=100` 与 `b=0` 两行；A 在行 a 上等 L，B 用独立生产 `Settle` 写 b 并在行 b 上等 L，`pg_stat_activity`/`pg_blocking_pids` 分别确认 A、B 都等待在 L 的锁上（`waited_a=true waited_b=true`）。B 到达本地 600ms 上界后返回原错误 `traffic accounting database unavailable: timeout: context deadline exceeded`（`ErrTrafficDatabaseUnavailable` 与 `context deadline exceeded` 均可识别），B 事务回滚、pending/spool 保留；随后释放 L、A 提交并被收回（`a=105,b=7`、ACK 一次、pending/spool 清空）。实测 `PG_OVERLAP_B_TIMEOUT err="traffic accounting database unavailable: timeout: context deadline exceeded" waited_a=true waited_b=true a_err=<nil> b_err=... hooks_restored=true pending_a=false pending_b=true spool_a=0 spool_b=1 traffic=105/7`，`hooks_restored=true` 且断言两全局 hook 均回到空；`FOR UPDATE NOWAIT` 复核 a/b 行锁均已释放。
  - 同用例紧接着运行正常并发提交场景（`PG_OVERLAP_B_TIMEOUT_THEN_NORMAL original_error_preserved=true a_collected=true lock_released=true hooks_restored=true normal_traffic=105/27 normal_ack=true`），正常场景仍保持 `a=105,b=27`、双方 ACK 一次、重复 ACK 拒绝、pending/spool 清空，证明超时清理后测试/DB/hook 状态可继续使用；全程无 `time.Sleep`，不依赖 `go test` 全局超时。
- 保留原场景与证据（日志 `tmp/06b-logs/round8-targeted-green.log`，命令 `go test ./service -run 'TestTrafficAccountingPGHistory(ConcurrentInsertAtomicBothDirections|OverlapEarlyErrorCleanup|BTimeoutCleanupThenNormal|RollbackReplayACK)' -count=1 -v`）：
  - commit/rollback 实际交错：`traffic_a=105 traffic_b=27` 与回滚 `100/20→重放 105/27`、pending/spool/重复 ACK 断言全保持；A rollback 仅由 A 首次事务上下文 marker 注入，B 正常 ACK。
  - 早退收尾：`PG_OVERLAP_EARLY_ERROR original_error_preserved=true elapsed_ms=83.12 early_cleanup_ms=2.46 lock_released=true hooks_restored=true pending_retained=true b_started=false`。
  - 事务前失败路径：`PG_HISTORY_SETTLE rollback_then_replay stats_rows=6 history_total=900 usage=100/200 ack_once=true`。
- 竞态验证 `tmp/06b-logs/round8-race.log`（`go test -race ./service -run 'TestTrafficAccountingPGHistory(ConcurrentInsertAtomicBothDirections|OverlapEarlyErrorCleanup|BTimeoutCleanupThenNormal|RollbackReplayACK)' -count=2 -v`）：4 项 ×2 轮全部 PASS（commit `105/27`、rollback `100/20→105/27`、早退 2.44/2.31ms 清理 hook/锁、B 超时 `105/7` 后正常 `105/27`、ACK 一次）；`git diff --check` 无输出。边界：本轮未重跑旧树归档、容量、整包、发行构建或生产接线；B 超时为本机隔离上下文 deadline 600ms 小样，不代表生产耗时或持续并发分布；未人为注入 driver 不响应取消的极端故障。


## 16. 06C1：持久计费周期与启动核对入口（合入 V7.1 集成后）

### 16.1 起点、授权合并与提交边界

- 起点：`b9014224bc785587726e75d9fb78cda822fdd7aa`（干净工作树 `beacon8/sui100k-accounting`）。
- 授权合并：仅合入精确 `fb1fbfdbbbea9fc134c53bcaef2e356c19c76866`。合并前核对 `git merge-base --all` 唯一等于起点；双方非合并提交文件集本侧 0、目标 164，去重后无交集（本侧为 0）；`git merge --no-ff --no-edit fb1fbfdbbbea9fc134c53bcaef2e356c19c76866` 成功，无冲突。
  - 合并提交：`fb945bd2c774f048fd72973957a135413c67ad79`，双亲 `b9014224bc785587726e75d9fb78cda822fdd7aa` + `fb1fbfdbbbea9fc134c53bcaef2e356c19c76866`。
  - 合并树：`1934ac2e7a19137bd81164f704c01c64f5761d11`（等于目标树）；未合其他 SHA、未修改 `main`、未切分支或重写历史。
- 本轮自身改动仅：
  1. `57724bd4570d765ddd96691b09ce6c0a442954a3` — `feat(accounting): add single durable billing cycle entry`：`service/traffic_accounting.go`、新增 `service/traffic_accounting_cycle.go`、极窄 `service/stats.go` 旧在线投影发布助手 `publishOnlineResources`（不改旧 `SaveStats` 消费路径）。
  2. `4025a30a1a1f490c720e60c725617229a872a32f` — `test(accounting): cover durable cycle, reconcile and online projection`：新增 `service/traffic_accounting_cycle_test.go`，未修改任何既有测试。
  3. `0abe46d53974e23426002224a58788dc376f9995` — `test(accounting): prove reset interleave mutex ownership and cleanup`：复核返修测试提交（仅测试文件）。
  4. `7e2bc13a735a2ad74a7b7c745b0e83d712488b5b` — `perf(accounting): scope cycle online labels to the active tracker instance`：复核返修优化提交（仅 `service/traffic_accounting.go`、`service/traffic_accounting_cycle.go`）。
  5. `eb80f1635add924d29785876d3a0d27f7881b49c` — `docs(accounting): record 06C1 review hardening and projection scoping`。
  6. `628c205c122f11a6de3a4991ea9ca1044fd2c897` — `test(accounting): hard-isolate fault-sensitive interleave cases in bounded child processes`（仅 `service/traffic_accounting_cycle_test.go`；本阶段未改生产）。
  7. 本文件所在文档提交（最终 HEAD 以 `git rev-parse HEAD` / `worker_done` 为准）。
- 未改 `cronjob/`、`core/`、`api/`、`config`、生产 `SaveStats`/`GetStats`、旧重置调用方、schema/备份布局、spool 32 MiB/64 MiB 上限、ledger 1 MiB 策略或外部 `Sample`/`Settle`/`RunTrafficResetBoundary` 签名；本轮没有启用生产 cron、没有切消费者。

### 16.2 单次计费周期入口与共用私有流程

- 新增导出入口（可由后续 `StatsJob` 直接调用，`tracker == nil` 用于启动/停核无 tracker 核对）：
  ```go
  type TrafficAccountingCycleResult struct {
      Succeeded, Sampled, OnlineUpdated bool
      Sample      TrafficAccountingSampleResult
      Settlements []TrafficAccountingSettlementResult
  }
  func (a *TrafficAccounting) RunTrafficCycle(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingCycleResult, error)
  ```
  - `Succeeded` 仅在整个周期无错误完成时为 true；失败时返回非 nil `error`（保留 `ErrTrafficSpoolLocked/Full/Unsafe`、`ErrTrafficDatabaseUnavailable`、`ErrTrafficCommitUncertain`、`ErrTrafficTargetMismatch`、`ErrTrafficRestoredSnapshot`、`ErrTrafficNeedsReconciliation`、`*TrafficQuarantineError` 等原哨兵/类型），`Settlements` 可能包含失败前已提交项，调用方不得当作完整周期。错误不退回 `GetStats`、不按显示名投递、不把无法证明的 pending/checkpoint 当成功。
  - `runTrafficBoundaryLocked` 为 `RunTrafficCycle` 与 `RunTrafficResetBoundary` 共用私有管线（不把 cron 包成伪 reset，不重复完整校验）：持有 `trafficAccountingResetMu` 后在内部按 `lockOp`（`a.opMu` → spool flock）执行 ① 结算 ledger 中已落盘所有 pending（含已验证 ACK 丢失；校验目标/锚点/阻断）；② tracker 非空时先处理入口仅内存 pending（落盘→结算→ACK 并确认清空）；③ 对当前未采样尾量只做**一次**新采样落盘→结算→ACK（切点后新量留给下一周期，不循环追零）；④ 只做一次 ledger `verifyTrafficBoundaryDB`（目标 + 锚点）。`RunTrafficResetBoundary` 复用该私有管线后在仍持边界时执行 reset 回调，`opMu` 在回调前已释放，保持原互斥与回调失败不推进基线语义。
  - `tracker == nil`：无新采样、无 reset 回调、不更新在线投影；仍读取 ledger 校验持久阻断、重放旧已落盘条目（不 ACK 任何 tracker）、最终校验 ledger 目标与锚点；空库无 target/anchor 时是空核对成功，目标不符/旧快照/阻断返回明确错误。新增 `TestTrafficAccountingCycleReconcileNoTrackerReopenBothBackends` 双库验证关闭核心+关闭重开 DB 后原 tracker 未 ACK、旧 spool 条目重放成功、第二次无条目仍核对 ledger、在线投影哨兵不被改动；`OldTargetRejected` 验证阻断后 nil tracker 也返回 `ErrTrafficNeedsReconciliation`。
  - 数据库 context 透传：周期及共用管线使用传入的 `db` 不变，不重新取 `database.GetDB()` 或换 `Background` 上下文；GORM `db.Begin()` 继承 `db.Statement.Context`，所有 SQL/事务随调用方 `db.WithContext(ctx)` 取消。`wrapTrafficDBError` 与提交不确定错误改为多 `%w` 保留底层错误链（错误文本不变），仍可 `errors.Is(ErrTrafficDatabaseUnavailable)`/`errors.Is(ErrTrafficCommitUncertain)` 同时识别 `context.Canceled`/`DeadlineExceeded`。`TestTrafficAccountingCycleContextCancelBothBackends` 在事务提交前取消 context，得到 `traffic accounting commit result is uncertain; pending entry retained: context canceled`（`errors.Is` 同时匹配 `ErrTrafficCommitUncertain` 与 `context.Canceled`），回滚无 usage/stats/checkpoint 推进、pending/spool 保留；正常 context 重试先结清 pending A 再结清空 tail，用量 3/4 只计一次。

### 16.3 旧 GetOnlines 流量活跃标签兼容与稳定 ID 计费隔离

- 删除 `settleOneLocked` 中按每个条目直接覆盖 `onlineResources` 的旧逻辑（原 `finishAlreadyCommitted`/提交路径），改为只有 `RunTrafficCycle` 在**当前活跃 tracker + 整周期成功 + ledger 验证通过**后调用 narrowly scoped `publishOnlineResources` 一次；无 tracker 启动/停核核对、旧实例重放、失败周期（含目标/恢复/隔离/提交不确定/context 取消）均不更新在线投影。
- 在线投影来源为**当前活跃 tracker 实例在本成功周期内已结算的条目**（含当前实例落盘 pending、仅内存 pending 结算后、已验证 ACK 丢失当前实例 pending、以及当前尾量）；复核返修后仅 `RunTrafficCycle` 为传入 tracker 构造单个 `trafficOnlineAccumulator` 并发布其直接持有的 `onlines`（无 `byInstance` map、无额外切片拷贝），`RunTrafficResetBoundary` 与 nil tracker 传入 nil observer 不构造投影；周期先用已核验不扫表的 `tracker.UserRuntimeSnapshot(nil).Instance` 取本次 tracker 实例 ID，observer 只对 `instance == currentInstance` 的已结算批次收集显示标签，旧实例条目不收集、不伪造当前在线。不重扫 tracker 会话、不按名字查/映射 client id、不生成 runtime；显式 tracker 的活跃归属仍由后续生命周期调用者保证（不能假定传入任意退休 tracker 代表当前 Box），本轮未接 cron/core。
- 历史开关只决定是否写 `stats`，不影响在线标签：`EnableTraffic=false` 的周期仍从当前实例已结算批次发布标签（`TestTrafficAccountingCycleProductionVlessBothBackends` cycle4 核验 usage 9/12、history 仍 6/8、标签仍活跃）。空活跃窗口（当前实例无流量批次）按旧语义发布空标签清掉流量标签；`GetOnlines` 仍合并实时空闲会话 user，`Test...Production...` cycle3/6 核验 `onlineResources` 清空而 `GetOnlines().User` 仍包含在线空闲会话用户。改名场景同一 tracker 实例的旧 pending 旧显示标签与新 tail 新显示标签都保留在流量活跃标签中，但计费始终用同一稳定 ClientID 且历史分别记旧/新名（不据此生成新 runtime）。
- 旧 `SaveStats`/`GetStats` 与生产 `cronjob` 未改；`StatsJob` 后续切换时仍必须保证同一 tracker 只走一个消费者（不得新旧并跑）。

### 16.4 双库真实 VLESS/故障/恢复验证（SQLite + 私有 PG17 socket 禁 TCP，077）

所有新增集成测试使用真实 05 `ConfigService.Save` 发布身份（`setupProductionApplyCore`）、正式 `database.InitDB` 21 表、同 Box `box.SessionTracker()`、真实本机 VLESS 非对称 TCP 回环（3/4 字节），不手造 batch、不关闭持久性；私有临时 SQLite/PG17、无 sleep（等待用 `runtime.Gosched`/有界 channel/timeout）、有界收尾。命令/日志：

- 复核返修后定向（新项 + V306A/V706B/PGHistory/关键 reset）：`tmp/06b-logs/06c1-review-family-targeted.log`（`go test ./service -run '<family>' -count=1 -v`，`ok service 23.391s`）；优化前同组 3 项验证留存 `tmp/06b-logs/06c1-review-preopt-tests.log`。
- 复核返修后双库同组竞态 `-count=2`：`tmp/06b-logs/06c1-review-family-race-count2.log`（`go test -race ... -count=2 -v`，`ok service 50.152s`，交错/失败收尾两轮 SQLite+PG 均 PASS 无 data race）。
- 构建/静态：`tmp/06b-logs/06c1-review-build-vet-diff.log`（`go build ./...` rc=0、`go vet ./...` rc=0、`git diff --check` rc=0）。
- 前一轮（a087986）日志 `06c1-family-targeted.log`、`06c1-family-race.log`、`06c1-full-service-database.log`、`06c1-build-vet-diff.log` 仍保留作历史证据；本次复核按指令不重跑整包或容量矩阵，未跑门控大档/发行构建。

覆盖场景与关键观测（同组双库均 PASS）：

- `TestTrafficAccountingCycleProductionVlessBothBackends`：真实两轮正常周期（batch 1→2，usage 3/4→6/8，history 旧名 6/8，checkpoint/摘要/ACK 连续，spool/pending 清空，重复 ACK 拒绝）；空窗口周期只推进空 checkpoint、usage/history 不重计、在线流量标签清空且 `GetOnlines` 仍合并实时空闲 user；`EnableTraffic=false` 周期 usage 到 9/12、history 不动、标签更新；改名后旧 pending 旧名批次与新 tail 新名批次在同一周期经 `Settle` 各结算一次（usage 15/20、历史旧名 9/12/新名 3/4、同稳定 ID、同 Box 未换、checkpoint 最终为新 tail、在线标签旧+新显示标签、无新 runtime）；成功后再次空周期不重计并再次清空标签。
- `TestTrafficAccountingCyclePendingAAndNewBRecoveryBothBackends`：真实流量 A 的第一次周期在 `trafficAccountingAfterApplyHook` 注入失败并回滚（usage/history 0、spool1、pending A 3/4、checkpoint 未推进、在线投影不变）；新增真实流量 B 后成功周期先结清 A 再结清新 tail B（每人各一次，usage/history 6/8、两批 ACK、最终 checkpoint B、spool/pending 清空、在线来自当前实例批次）。
- `TestTrafficAccountingCyclePostCommitACKLossBothBackends`：`trafficAccountingAfterCommitHook` 在真实提交成功后报错（失败周期不更新在线投影、usage/history/checkpoint 已提交、spool/pending 保留）；重试先证明 checkpoint 并 ACK 旧批次（`AlreadyCommitted=true`、不重计 usage/history），再结清空 tail（新 checkpoint、在线从已结算旧批次恢复显示标签）；额外第三次空周期只推进空 checkpoint、不重计、在线清空。
- `TestTrafficAccountingCycleContextCancelBothBackends`：见 §16.2；取消的 cycle 无提交/无 ACK/无在线更新，重试结清 pending A 与空 tail 后 usage/history 3/4 一次。
- `TestTrafficAccountingCycleResetInterleaveBothBackends`（复核返修）：双向交错均不再用 250ms 观察窗推断已等待。reset 回调持边界时，测试直接对真实 `trafficAccountingResetMu.TryLock()` 断言取不到（意外取到立即释放并失败），cycle 对向调用在调用点前发 launch 信号，再用 TryLock 证明持有者仍持边界；回调期间到达的真实流量 B 留到 reset 后 cycle，最终 total6/8/base3/4/cycle1/current3/4。反向 cycle 在 settlement hook 持边界时同样 TryLock 取不到且有 reset 对向 launch 信号；释放后 cycle 提交 C、reset 再执行空 tail 与回调，最终 total=base=9/12、cycle2/current0、spool/pending 清空、cycle 批次与 reset 空 tail 批次连续；无重复 ACK、无死锁。日志只记录 `reset_holder_trylock_held=true cycle_holder_trylock_held=true competitor_launch_signaled=true`，不声称证明 goroutine 已进入内核等待；所有路径 defer 先释放双方屏障、10s 有界回收已启动执行者、合并不吞首错，最后才恢复全局 hook（测试失败也先回收再恢复；无 sleep）。
- `TestTrafficAccountingCycleInterleaveFailureCleanupThenSuccessBothBackends`（复核返修新项）：在 reset 对向调用已 launch、cycle 持边界于 settlement hook 时，释放 hook 并注入首错 sentinel 让 cycle 提交前失败（`Err` 保持 sentinel、结果失败且不改在线）；reset 等待后接管边界、先结清失败周期留下的已落盘 A 再执行空 tail 与 reset 回调。所有执行者回收后才恢复全局 hook；断言 usage total=base=3/4 cycle1 current0、history 3/4、checkpoint 推进、spool/pending 清空、在线仍为空；随后同进程同一后端真流量 B 的下一成功 cycle 通过（total6/8 base3/4 cycle1 current3/4、history6/8、checkpoint/摘要、在线标签、ACK 拒绝），日志 `CYCLE_INTERLEAVE_FAILURE_RECOVERY first_error_preserved=true joined_both=true hook_restored=true reset_recovered=true next_cycle_success=true usage=6/8 base=3/4 cycle=1`。
- `TestTrafficAccountingCycleOldInstanceSuccessIsolationBothBackends`（复核返修新项）：旧生产核心/tracker1 真实流量采样并落盘旧实例非空批次后停启生产核心得到新 Box/tracker2，生产 Save 新客户端并产生真实新实例非空尾量；同一成功周期实际结算旧实例落盘批次与新实例尾量，结果 2 条 settlements：旧批次 `AlreadyCommitted=false/RemovedEntry=true/ACKed=false`（旧 tracker 不误 ACK、旧 tracker pending 保留），新尾量 ACKed=true。旧新两客户端 usage 各 3/4、历史旧名 3/4/新名 3/4、最终 checkpoint 为新实例尾量、spool 清空、在线投影仅新标签（旧标签不在内部投影/当前 GetOnlines 中），直接排除成功轮误投旧在线。
- `TestTrafficAccountingCycleReconcileNoTrackerReopenBothBackends`：真实采样落盘后停核心、关闭并 `InitDB` 重开数据库，新 `TrafficAccounting` 以 nil tracker 周期重放旧条目（`Sampled=false`、`OnlineUpdated=false`、ACK 未发给旧 tracker、旧 tracker pending 保留、在线哨兵不变、ledger 目标/锚点匹配、quarantine=0）；再次 nil tracker 核对无条目成功且不改任何状态。
- `TestTrafficAccountingCycleOldInstanceDoesNotForgeOnlineBothBackends`：旧 Box/tracker1 真实采样条目 + 停止/重启生产核心得到新 Box/tracker2；新 tracker 空 tail 写入失败周期先结清旧实例条目但失败后在线哨兵保持原值（旧实例不能伪造在线）；随后生产 Save 新客户端 + 真实流量 B，新 tracker 周期先处理其仅内存 pending 再结清新 tail，最终在线只含新实例当前活跃标签、旧实例/旧 tracker pending 未被 ACK、两客户端 usage/history 各 3/4。
- `TestTrafficAccountingCycleOldTargetRejectedBothBackends`：真实 spool 条目绑定原 DB 后切到另一正式 21 表目标，活跃 tracker 周期返回 `ErrTrafficTargetMismatch`+`TrafficQuarantineError(reason=target_mismatch)`、持久 Blocked、quarantine=1、pending=0、源/新目标 usage/stats/checkpoint 均未被改动、在线哨兵不变；随后 nil tracker 周期被 `ErrTrafficNeedsReconciliation` 拒绝且不动目标。
- `TestTrafficAccountingCycleSafetyBasicsBothBackends`：nil DB / spool flock 被另一实例持有时均明确拒绝（`ErrTrafficDatabaseUnavailable`/`ErrTrafficSpoolLocked`）、不采样不改在线；空正式库首次空批与第二次空批各推进 checkpoint/ACK，usage/stats 行仍 0，在线哨兵被空窗口清空。
- `TestTrafficAccountingCycleMemoryPendingAndNewBRecoveryBothBackends`：首次 spool 写失败留下真实仅内存 pending A（spool0），新流量 B 后成功周期先落盘结算 A 再结算 B，usage/history 6/8、两批 ACK、最终 checkpoint B、在线来自当前实例 tail。
- `TestTrafficAccountingCycleOldBackupRestoreRejectedBothBackends`：正式 21 表下真实 `database.BuildBackup`/`InspectBackup` 生成 `s-ui-21` .suibak，提交更新周期 B 后采样真实待处理 C，再实际 `RestoreBackupConfirmed` 回到 A 水位（ledger anchor 仍 B）；cycle 返回 `restored_snapshot` quarantine/阻断（源/恢复 DB 保持 A 的 usage 3/4、history 3/4、checkpoint A、pending C 保留、spool0、quarantine1、在线哨兵不变）；随后 nil tracker cycle 被 `ErrTrafficNeedsReconciliation` 拒绝。
- 既有回归同组通过：`TestIntegrationV306ALegacySaveStatsIndependentTracker`（旧 SaveStats 独立 tracker 未被新路径污染）、`TestIntegrationV706BProductionTrackerSampleRenameSettle`、`TestTrafficAccountingPGHistory*` 四项（105/20→105/27、回滚 100/20、重放 105/27、早退/B 超时 hook/锁释放）及关键 reset（SamplingInterleaving、FailureRetryAndPending、MemoryPendingTail、ACKLostPendingTail、NoEntriesDBAndAnchorChecks）双库/竞态通过；整包 service/database 通过。

### 16.5 未测/边界

- 本轮未改/未启用生产 `cronjob`、`app`/进程入口、`core`、`API`、`config`、`SaveStats`、旧重置调用方；生产尚未切换到 `RunTrafficCycle`，`Old SaveStats/GetStats` 仍原路径。
- 未跑 50k/100k 容量矩阵、门控规模、Linux 发行交叉构建或真实外网；真实 VLESS 仅本机回环 TCP 非对称 echo，不等同生产多协议/UDP/并发公网会话/持续 P99。
- 数据库 context 取消的测试在事务提交前取消（`context.Canceled` 贯穿到 `ErrTrafficCommitUncertain`）；未测数据库驱动不响应取消的极端故障、锁/文件 IO 被取消（`trafficAccountingResetMu`、`opMu`、spool flock、本地 fsync 不接收 context，无法由调用方 DB context 打断等待）。
- 仅测试单消费者接缝与周期入口；旧实例重放/旧目标/旧备份恢复证明按目标/锚点/阻断拒绝与隔离，不宣称跨主机高可用或在线恢复自动结清。

### 16.6 只读审计：后续生产切换的锁序与停核/恢复缺口（未改这些文件）

以下只是只读核对结论，本轮没有修改 `cronjob/`、`core/`、`api/`、`config`、`service/client.go`/`service/config.go` 等调用方。

- **当前记账锁序（新代码 + 既有入口）**：
  - 统一顺序：`trafficAccountingResetMu`（进程内全局采样/重置/周期边界）→ `TrafficAccounting.opMu`（每实例）→ spool `flock`（跨进程文件锁）。`Sample`、`RunTrafficCycle`、`RunTrafficResetBoundary` 均先取边界；`RunTrafficResetBoundary` 在调用 reset 回调前已由共用管线释放 `opMu`（仅继续持边界），回调内不得再同步调用 `Sample`/`RunTrafficCycle`/`RunTrafficResetBoundary`（会自锁边界）；回调持有自己的 DB 事务。
  - 既有 `Settle` 保留外部契约：当磁盘条目全部 `CyclesKnown=true` 时只走 `opMu→flock` 不取边界；若需要边界（有未知周期条目）会先释放 `opMu` 再取 `trafficAccountingResetMu`；后续接线不要在外层持 `opMu` 时调用需边界的入口，避免锁序反转。`ReconciliationStatus`/`ClearTrafficReconciliation` 只走 `lockOp`。
  - 后续生产切换建议统一外层串行门（如 `service.lifecycleMu` / 维护锁 / 恢复开关）→ 记账边界 → `opMu` → flock → DB 事务；先确保没有旧 `SaveStats` 与新周期在同一 tracker 并发，再扩展停核/恢复编排。DB 取消只取消 SQL/事务，`resetMu`/`opMu`/flock/本地文件 IO 的等待不接收 DB context，停核外层的超时/取消需要独立有界锁或进程分离设计。
- **`Core.Stop` → `Box.Close` 返回是否保证无迟到计数**：不能保证仅凭返回即无迟到计数。
  - `core/main.go:294-310`：`Core.Stop` 在 `c.mu` 下把 `c.instance=nil`、`isRunning=false`，随后退役 VLESS 认证代际（`retireInboundAuthForBox`）并返回 `instance.Close()`；实例字段早已 detach，并发 `GetInstance()` 看不到旧 Box。
  - `core/box.go:670-672`：`Box.Close()` 只是 `s.scope.Close()`；sing-box `adapter.Scope.Close`（模块 `adapter/lifecycle.go:128-142`）取消 scope context 后逆序同步调用已注册 cleanup，没有对所有连接处理/copy goroutine 的全局 join。`core/tracker_session.go:1714-1760` 的 `RoutedConnection`/`RoutedPacketConnection` 在每连接上包 `bufio.NewInt64CounterConn`/`Int64CounterPacketConn`，counter 在底层 Read/Write 返回后原子累加；`sessionConn.Close`/`sessionPacketConn.Close`（`core/tracker_session.go:2505/2535`）只 cancel+leave+关底层，不等待并发 Read/Write 在 Close 返回前完成其后续 counter Add。因此 `Box.Close` 返回后仍可能有旧连接 copy/迟到关闭路径在旧 Box 的 tracker 上落最后几次计数；旧 Box 的 tracker `instanceID` 是新 Box 不会复用的（`core/box.go:475` 每 Box 新建 `NewSessionTracker`，`core/tracker_session.go:396-413` 实例键含时间/序号），若此时已对旧 tracker 完成最后采样/退役，这些迟到字节不会进入新 Box tracker，也不能靠之后的无 tracker 重放找回。
  - 生产停核尾量还需要 core/tracker 写区的明确变更：停止新准入/捕获旧 tracker 后，等待/封存旧连接 copy 与计数器，确认旧 tracker 无迟到更新，再以旧 tracker 做最后 `RunTrafficCycle`（或明确接受丢弃边界的业务裁决）并退役旧实例；仅等待 `Core.Stop()` 返回不够。另 `Core.Stop` 自身只取 `Core.mu`，调用方的 `lifecycleMu`/`coreCommitMu` 互斥与 cron/API 并发需统一门控（`ConfigService.SetMaintenance`/`StopCore` 持 `lifecycleMu`，但 `Core.Stop` 不知道记账周期）。
- **`CronJob.Stop` 是否等待**：不等待。`cronjob/cronJob.go:69-73` 的 `CronJob.Stop` 调用 `c.cron.Stop()` 后丢弃返回值；robfig/cron v3 `Cron.Stop()`（`cron.go:323-336`）停止新调度并返回一个在运行中 job 全部结束后才 cancel 的 `context.Context`（内部另起 goroutine `jobWaiter.Wait`）。当前 `Stop` 立即返回，已在跑的 `StatsJob`/`ResetTrafficJob`/`ScheduledBackupJob` 等可继续执行并访问 DB/核心/spool；`SkipIfStillRunning` 只防同 job 重入，不取消运行。后续停核/恢复必须等待返回的 context（有界超时并处理超期任务）或把 cron/StatsJob 纳入统一停机屏障；旧 `StatsJob` 还调用 `SaveStats` 且不会自动切到周期入口。
- **旧 reset 入口事务归属**：
  - `ConfigService.Save`（`service/config.go:488` 起，`coreCommitMu` 在 500，`tx=db.Begin()` 507，提交 687）：`ClientService.Save` 编辑客户端请求重置时在**同一 tx 内**调用 `database.ResetClientUsage(tx, ...)`（`service/client.go:446`），属于 `ConfigService.Save` 的事务，且与 `coreCommitMu`/提交后 apply 计划耦合；未被 `RunTrafficResetBoundary` 包裹。
  - `ClientService.DepleteClients`（`service/client.go:1003`）自己 `db.Begin()`，在同一事务内调用 `ResetClients(tx, dt)`（1029）；`ResetClients(tx, dt)`（1077）使用调用方事务并对周期重置调用 `database.ResetClientUsage(tx, ...)`（1160）；由 `cronjob/depleteJob.go` 的 `DepleteJob.Run` 调用，返回 inbounds 后 job 在事务外 `UpdateInboundsUsers`。重置 `ResetClients` 不自行 commit。
  - `ClientService.ResetAllClientsTraffic`（`service/client.go:1188`）内部自己 `db.Transaction` 包住 `EnsureAllClientUsage`/启用字段更新/`database.ResetAllClientUsage`/changes 并在此方法内提交（1217 区域）；调用方是 `cronjob/resetTrafficJob.go:66`（之后事务外 `UpdateInboundsUsers`，再单独推进 global reset setting 87 附近）和 `api/apiService.go:496`（事务外 `UpdateInboundsUsers`）。两处目前都未接采样/结算边界；未来接线应使其在 `RunTrafficResetBoundary` 的 callback 内完成重置 DB 事务，并明确 `UpdateInboundsUsers`/计划时间更新与结算边界的顺序，避免重置回调已释放 `opMu` 后与周期交错。
- **离线/在线恢复的阻断点与缺口**：
  - 离线 CLI restore：`cmd/restore.go:98-118` 在 `service.WithDatabaseOperation`（`service/database_admin.go:193-233`，进程内 TryLock + 安装目录 flock）内 `InitDB`→`RestoreBackupConfirmed`；它在持有 maintenance 锁时防并发离线备份/恢复/迁移，但**不自停面板进程/core/cron**，依赖文档要求的人工“stop panel and all writes”；普通 `ConfigService.Save`、旧 `SaveStats`、重置任务当前并不取该 maintenance 锁，故同机面板若未真正停机仍可能与替换发生写入。启动后无 tracker 周期/正常周期会通过 ledger 目标/锚点/checkpoint 校验发现回退/错目标并拒绝或隔离阻断（§16.4 `restore`/`old target` 小样证明结果安全），但这是替换后的反应式拒绝，不是替换前的计价结清。
  - 在线 API restore/import：`api/restore.go:249-335`（`RestoreConfirm`）和 `api/apiService.go:519` 起的 `ImportDb` 取 `WithDatabaseOperation` 维护锁及 `databaseSwitchFenceMiddleware`；fence 仅阻断/排空 API HTTP 请求（`api/restore_fence.go:116-154`），不停止运行中的核心、不等待 `CronJob`/旧 `StatsJob`/其它后台任务，也不先做一次记账周期或持久阻断；`RestoreConfirm` 是恢复成功后再 `triggerRestart()`。因此在替换窗口内 core/tracker/cron 仍可能抽样/记账，若信任旧 ledger/checkpoint 的拒绝保护可以避免误应用到错误快照，但缺少恢复前“停新会话+收尾旧 tracker+等待任务+阻断记账”的统一屏障；`ImportDb` 同样只 fence API。
  - 维护模式/重启：`ConfigService.SetMaintenance`（`service/config.go:443-459`）在 `lifecycleMu` 下只写 setting 并 `stopCoreLocked`/`startCoreLocked`，不执行最后周期/退役/启动前无 tracker 重放核对；`StartCore` 的启动快照流程不检查未确认 spool/ledger block；`StatsJob` 若换成 `RunTrafficCycle` 需自行决定 core 未运行期间是否以 nil tracker 做核对、如何把阻断态回传维护/恢复路径。旧 `SaveStats` 当前在 core 未运行时直接返回 nil，不处理 spool/block。
  - 恢复阻断结论：06B 服务层已有可复用的明确拒绝/阻断（目标不符、旧快照、隔离、`ErrTrafficNeedsReconciliation`、持久 Blocked 需人工 `ClearTrafficReconciliation`），但生产切换还需要把 (a) 停 core 尾量验证、(b) 等待 cron/StatsJob 当前 tick 完成、(c) 恢复/导入/切换前先持久阻断并结清/核对、(d) 离线/在线恢复与 `ConfigService.Save`/旧重置入口的串行门做成统一的 05/集成层接线；这些均未在本轮修改。


### 16.7 06C1 复核返修（测试 0abe46d、优化 7e2bc13）

- 起点 `a08798637ae4adc1f3dd25f5fae481514a2ee5b8` 干净续作，未合其他 SHA；只改允许文件：测试提交 `0abe46d53974e23426002224a58788dc376f9995` 仅 `service/traffic_accounting_cycle_test.go`，优化提交 `7e2bc13a735a2ad74a7b7c745b0e83d712488b5b` 仅 `service/traffic_accounting.go`/`service/traffic_accounting_cycle.go`，文档为本文件提交；测试与优化分开提交。
- 测试收尾：`TestTrafficAccountingCycleResetInterleaveBothBackends` 移除 250ms 猜测与 `waited=true` 日志，改为真实 `trafficAccountingResetMu.TryLock` 直接证明持有者持锁（意外取到立即释放并失败）、对向调用 launch 信号、非阻塞检查未绕过；所有错误路径（如 `cycleExchangeErr`/tracker 非致命确认失败）先释放双方屏障、回收已启动执行者、把清理错误与原错 `errors.Join`，最后才恢复全局 hook/在线/夹具；`TestTrafficAccountingCycleInterleaveFailureCleanupThenSuccessBothBackends` 证明可控中途失败后同进程下一组真实成功。无 sleep、未改生产锁或加生产测试钩子；初版 10s 超时回收在本机均成功；最终收尾改为两个故障敏感场景有界子进程硬隔离，见 §16.8。
- 优化：共享管线 `runTrafficBoundaryLocked` 增加可选 `observe` 仅周期传入，reset 与 nil tracker 传 nil 不构造投影；`RunTrafficCycle` 用 `tracker.UserRuntimeSnapshot(nil).Instance` 取本次显式 tracker 实例 ID（已核对空用户参数只取 `instanceID`、`copyUserIPsLocked(nil)` 空循环、无表扫描；未使用 `UserSpeedSnapshot(nil)`），observer 仅对 `instance==currentInstance` 的已结算批次调用 `trafficOnlineAccumulator.add`；删除 `trafficOnlineCollector`/`byInstance` map 与 `snapshot` 冗余拷贝，accumulator 直接持有 `onlines` 并在成功后由 `publishOnlineResources` 发布指针；删除错贴在 `trafficBoundaryOutcome` 上的重复 reset 注释，保留正常累计/重放/历史关闭/空窗口语义。显式 tracker 是否活跃仍由后续生命周期调用者保证，本轮未接 cron/core。
- 验证日志：`tmp/06b-logs/06c1-review-preopt-tests.log`（优化前 3 项双库定向 PASS）、`06c1-review-cycle-targeted.log`（优化后完整新周期族双库定向 PASS，含 `CYCLE_OLD_INSTANCE_SUCCESS old_not_acked=true new_acked=true old_usage=3/4 new_usage=3/4 online_old_absent=true`）、`06c1-review-family-targeted.log`（新项+原 V306A/V706B/PGHistory/关键 reset 双库定向 `ok service 23.391s`）、`06c1-review-family-race-count2.log`（同组 `-race -count=2` 两轮 `ok service 50.152s`，交错与失败收尾两轮双库均 PASS 无 data race）、`06c1-review-build-vet-diff.log`（`go build ./...`、`go vet ./...`、`git diff --check` 均 rc=0）。按本轮指令未重跑整包或容量矩阵/门控大档/发行构建；私有 PG17 UTF8 Unix socket 禁 TCP、隔离 SQLite、077、无 sleep，未碰现场/2095/真实凭据/其他树/智能体/main/版本/推送发布；未测边界同 §16.5（驱动不响应取消极端故障、跨主机恢复、生产接线/停核尾量仍待集成）。


### 16.8 交错故障夹具最后收尾：有界子进程硬隔离（提交 628c205）

- 范围：起点干净 `eb80f1635add924d29785876d3a0d27f7881b49c`；本阶段仅改 `service/traffic_accounting_cycle_test.go`（`628c205c122f11a6de3a4991ea9ca1044fd2c897`）与本文件；生产 `service/traffic_accounting.go`/`service/traffic_accounting_cycle.go`、业务锁、注入 hook、原业务断言、原 06C1 投影逻辑均未改。未扩展矩阵、未跑容量/整包/发行构建，未接生产 cron/core。
- 最小隔离机制：仅把 `TestTrafficAccountingCycleResetInterleaveBothBackends` 与 `TestTrafficAccountingCycleInterleaveFailureCleanupThenSuccessBothBackends` 两个故障敏感场景放入独立子进程（同一测试二进制 `os.Args[0]`，因此在 `go test -race` 下子进程同样是 race 检测二进制）。
  - 父进程测试只做薄调度：`exec.CommandContext` + `Start`/`Wait`，子进程硬上限 45s；捕获子进程完整输出，要求真实业务标记在双库下均出现（PG 未配置时按 sqlite 1 份，配置时为 sqlite+postgres 2 份），并在父日志完整输出子进程业务结果。辅助入口 `TestTrafficAccountingCycleInterleaveHelper` 正常运行时 Skip、不计业务；没有按 SQLite/PostgreSQL 子项再嵌套子进程，一个子进程内通过既有 `forEachBackend` 跑双库。
  - 子进程清理：三个场景（reset 回调持锁、cycle hook 持锁、失败注入恢复）重复的释放/收齐逻辑复用极窄测试助手 `cycleExecutorSet`。`cleanup()` 先释放阻塞屏障，再对每个已启动 executor 用无内部超时的阻塞 channel receive 真正 join；不把执行者错误用 `_ = val` 丢掉，未收齐时用 executor verdict 汇总（故意注入的首错按原 `expectedCycleErr=sentinel` 判定为预期，其它错误用 `cycleJoinFirstError` 与原首错 `errors.Join`）。全局 hook 仅在所有执行者已 join 后恢复；调用函数的 `defer restoreOnline`、测试 `t.Cleanup` 夹具清理只会在内层 cleanup 返回后执行。如果 join 真的不返回，子进程会停在 cleanup 中，不会恢复 hook/在线/DB/核心或跑下一项，父进程 45s 硬上限杀死子进程。所有事件等待仍有 10s 上限，超时走上述释放+阻塞 join；子进程内不使用 `os.Exit`，不伪造成功。
  - 超时硬隔离路径验证：新增 `TestTrafficAccountingCycleInterleaveHelperTimeoutIsolation`，以 500ms 上限启动 `timeout_probe` 子进程（helper 内仅永久阻塞，不建任何 DB/端口/夹具），父进程 `CommandContext` 到点杀死并 `Wait` 返回；日志实测 `CYCLE_SUBPROCESS_TIMEOUT mode=timeout_probe hard_timeout=500ms context_deadline=true killed=true wait_error=signal: killed output_bytes=53`，证明超时由独立子进程隔离而非在同进程继续/伪造成功。
- 验证日志（双库、077、私有 PG17 UTF8 Unix socket 禁 TCP、临时 SQLite、随机本机回环，无 sleep；未跑整包矩阵/容量）：
  - 定向回归：`tmp/06b-logs/06c1-last-family-targeted.log`（`go test ./service -run '<06C1/reset/PGHistory/V306A/V706B family>' -count=1 -v`，`ok service 24.670s`）；父日志含 `CYCLE_SUBPROCESS mode=reset_interleave hard_timeout=45s parent_context_wait_ok=true business_marker_count=2`、`CYCLE_SUBPROCESS mode=failure_recovery ... business_marker_count=2`，子进程输出完整 `CYCLE_RESET_INTERLEAVE ... reset_holder_trylock_held=true cycle_holder_trylock_held=true competitor_launch_signaled=true`（SQLite/PG 各一）与 `CYCLE_INTERLEAVE_FAILURE_RECOVERY ... first_error_preserved=true joined_both=true hook_restored=true reset_recovered=true next_cycle_success=true`（SQLite/PG 各一），以及 `CYCLE_OLD_INSTANCE_SUCCESS` 等既有新项业务日志。
  - 同组双库 `-race -count=2`：`tmp/06b-logs/06c1-last-family-race-count2.log`（`ok service 55.787s`）；两轮均跑通两个子进程硬隔离场景（每轮 SQLite/PG 业务标记 count=2、无 data race）、超时 probe 均 killed，既有新项/原 reset/PGHistory/V306A/V706B 全 PASS。
  - 构建/静态：`tmp/06b-logs/06c1-last-build-vet-diff.log`（`go build ./...`、`go vet ./...`、`git diff --check` 均 rc=0）；首次隔离验证日志 `tmp/06b-logs/06c1-last-isolation-try.log` 保留。
- 边界：本轮只验证测试夹具隔离与既有业务回归，不宣称新增业务覆盖；`timeout_probe` 证明父进程对子进程的硬上限杀死/回收，未人为让真实业务子进程 join 挂死（同一 CommandContext 机制适用）；子进程正常路径依赖既有 `t.TempDir`/DB/core cleanup 正常退出无资源残留；未跑容量/整包/发行构建或生产接线，未改其他模块/现场/凭据/其他树/main/版本/发布。


## 17. 06C2 交付：per-tracker TCP 排空原语与 UDP 可行性实证（不切消费者）

### 17.1 起点、精确合并与提交边界

- 起点：`3cda8ea17d5ad1b88c11ae9d1398b2cbfaa0a64b`（干净工作树，分支 `beacon8/sui100k-accounting`）。保留此前私有诊断 `tmp/06c2-stop`、`tmp/06c2-drain` 原样不动。
- 合并前核对：`git merge-base --all HEAD 65e7e807423cde37c1cf1c6eb9fe2e08d7630117` 仅返回起点 HEAD（目标为该 HEAD 的后代）；`git log --no-merges --format= --name-only HEAD..65e7...` 与 `...65e7... ..HEAD` 去空去重交集为空（本侧列表为空）。仅执行授权合并：
  `git merge --no-ff --no-edit 65e7e807423cde37c1cf1c6eb9fe2e08d7630117`
  - 合并提交：`2846940ceec155ec610f1d271597ec8da7fcbb82`，双亲
    `3cda8ea17d5ad1b88c11ae9d1398b2cbfaa0a64b` + `65e7e807423cde37c1cf1c6eb9fe2e08d7630117`。
  - 合并树：`ad18588554b9ebfafddb0b55eae5233234045321`，与目标树逐字一致；`git diff --stat 65e7... HEAD` 为空（目标全部 blob 保留），复用该 V7.6 树已验证据，未在本单重复 V7.6 整包验收。
  - 未合其他 SHA、未改 `main`、未切分支或重写历史、未触碰现场/2095/真实凭据/其他树/上游缓存/依赖。
- 正式提交（仅写区：`core/box.go`、`core/tracker_session.go`、新增 `core/traffic_drain.go`、新增 `core/traffic_drain_test.go`、本文件）：
  1. `c72ad2dc70f39d4b5986eb8864d2b73b6bccc061` — `feat(core): add per-tracker traffic drain admission primitive`（`core/box.go`、`core/tracker_session.go`、`core/traffic_drain.go`）。
  2. `1fe225e550a0c18da05fe67e9a4a111df9da0f30` — `test(core): cover TCP drain boundary, lease retention and packet fail-closed gate`（`core/traffic_drain_test.go`）。
  3. 本 §17 文档提交（最终 HEAD 以 `git rev-parse HEAD` / `worker_done` 为准）。
- 未改 `Core.Stop` 对外语义、`core/main.go`、`cronjob/`、`service/`、`api/`、`config`、旧 `SaveStats`/`GetStats`/`ReadTrafficBatch`/计费消费者、schema/备份/spool、版本、发布或前端；生产默认不主动调用 seal。

### 17.2 正式小原语：tracker 自持 gate，默认完全惰性

- `SessionTracker` 内嵌 `trafficDrain trafficDrainState`（零值未封存），`Session` 内嵌两字节候选状态 `trafficDrain trafficDrainCandidate`；不使用 sidecar 全局 map，不新增每字节热锁/诊断 hook，不复制既有 counter/limit/cache/握手逻辑。候选在 `newSessionWithContext` 持有既有 `t.access` 锁时注册（覆盖 `RoutedConnection` / `RoutedPacketConnection` 在返回前）；普通 Start/Stop、快路径和限速/cache/共享计数均不走额外路径。
- 导出的可测试原语（尚未接入任何生产生命周期/计费消费者）：
  ```go
  func (t *SessionTracker) SealTrafficDrain()
  func (t *SessionTracker) TrafficDrainStatus() TrafficDrainStatus
  func (t *SessionTracker) WaitTrafficDrain(ctx context.Context) (TrafficDrainStatus, error)
  ```
  错误哨兵：`ErrTrafficDrainNotSealed`、`ErrTrafficDrainUnprovable`、`ErrTrafficDrainPacketUnsupported`（可 `errors.Is`/`errors.Join` 组合）。
  `TrafficDrainStatus{Sealed, Unhanded, InFlightTCP, Rejected, CompletedTCP, UnprovableClosed, PacketUnsupported}`：
  - `Unhanded`：已在 tracker 阶段登记、尚未被公共 ConnectionManager wrapper 接管/拒绝/关闭（未交接）；
  - `InFlightTCP`：已被 wrapper 接管、等待原 manager TCP `onClose`（接管/在途）；
  - `Rejected`：封存后在产生可写计数器或 manager I/O 前拒绝（含封存后 Routed* 拒绝与 manager 入口拒绝）；
  - `CompletedTCP`：wrapper 收到原 TCP `onClose` 并释放租约；
  - `UnprovableClosed`：未交给 manager 的 TCP 候选被 Close/注销（绕过 manager、不透明包装或撤销等）——粘性保守失败标量；
  - `PacketUnsupported`：packet 候选被交给原 manager 或未经过 manager 就关闭——粘性保守失败标量。
- 封存与准入原子性：
  - `SealTrafficDrain()` 在同一 `t.access` 锁下置位并唤醒等待；重复调用幂等。`newSessionWithContext` 在同一把锁下先检查 seal，封存后的新路由在创建 session/counter 之前就返回拒绝（只增加 `Rejected`，不交出可写计数器）；`attachSessionCloser` 也检查 seal，封存竞态中未发布 closer 的 tracker 连接会关闭并按拒绝处理。`RoutedConnection` / `RoutedPacketConnection` 在封存且 `newSessionWithContext` 返回 nil 时关闭底层并返回仅被公开 ConnectionManager wrapper 识别的拒绝 marker（`trafficDrainRejectedConn` / `trafficDrainRejectedPacketConn`），由 wrapper 在调用原 manager 之前拒绝并仅调用一次原 `onClose`。
  - 非拒绝 marker 的候选在 tracker 锁内完成状态转换：TCP 未交接且未封存 → `ManagedTCP`（`unhanded--, inFlightTCP++`）；封存后到达 manager → `Rejected`（`unhanded--, rejected++`）并关闭、不调用原 manager。原 manager `NewConnection` 中的拨号/握手错误在 `onClose` 同步回调时由 wrapper 释放；原 manager TCP copy 正常路径只在**第二方向** `done.Swap(true)` 的 `onClose` 释放，此时两方向 copy/计数回调已完成；wrapper 用 `sync.Once` 保证完成与传递原 `onClose` 恰好一次，重复回调不重复扣减。
  - 释放只来自原 manager TCP `onClose`；`sessionConn.Close`/session 注销/撤权/Close 调用本身不释放 `ManagedTCP` 租约（`revocation_keeps_managed_lease` 验证）。未交接即被关闭的 TCP 候选不再保留每连接条目，而是汇总为 `UnprovableClosed` 标量；`WaitTrafficDrain` 在无 seal 时返回 `ErrTrafficDrainNotSealed`，有未交接/在途时以 context 取消/超时返回可重试错误（不释放租约、不取批），出现 `UnprovableClosed`/`PacketUnsupported` 时立即保守失败（有界错误而非每连接永久堆积）。sticky 失败不会因重试变为成功。
- 未识别/绕过路径：wrapper 仅识别直接 `*sessionConn`/`*sessionPacketConn` 或通过公开 `Upstream() any` 链（深度上限 64；无 unsafe/反射/linkname）找到的本 tracker 连接。不透明包装/绕过 manager（如普通 handler 直通）不会交给原 manager 或保持 `Unhanded`（等待超时）；一关闭就转为 `UnprovableClosed` 粘性失败，绝不静默当排空；未受保护的普通原始连接由 wrapper 原样委托，不进入 gate。当前 V7.6 实际配置校验拒绝已废弃的 DNS outbound（`type:"dns"` 在 v1.14 报 deprecated/removed），未在正式测试中伪造该 outbound；用“tracker 候选未经过 manager 直接关闭”覆盖非 manager 接管路径，并在只读审查中保留未来 `adapter.ConnectionHandler`/`PacketConnectionHandler` 分支的保守失败边界。
- Packet 边界（本单不实现 packet 排空）：
  - `handlePacketDrainEntry` 在**单个 `t.access` 临界区**内同时判断 seal 和转换状态，避免第二轮诊断中 `isSealed` 与 `markPacketUnsupported` 分成两个临界区的竞态。
  - 封存后到达的 packet 在计数器/原 manager 之前拒绝（`Rejected++`，关闭且不调用原 `NewPacketConnection`，原 `onClose` 一次）；封存前到达的 packet 标记 `PacketUnsupported++` 并原样委托原 manager（不包裹其 `onClose`、不宣称 TCP 完成）；未交接即关闭的 packet 也计入 `PacketUnsupported`。只要存在任一 packet 候选被委托/关闭，`WaitTrafficDrain` 就返回 `ErrTrafficDrainPacketUnsupported`，不会把“仅 TCP 等待完成”报告为整体成功；packet 在封存后于任何 I/O 前被拒绝、无计数路径时只报告 `Rejected`，不产生 packet 计数资格。
  - 生产默认不 seal：正常 UDP/历史 packet 仅增加 tracker 内标量，`Core.Stop`/重启不依赖 gate，不因历史 UDP 失效；新核心/新 tracker 状态完全独立（旧 tracker 的 packet 失败不影响新 tracker TCP 成功）。
- 根本未进计数器的分支：`newSessionWithContext` 在退役认证代际、用户连接数限制、IP 限制等路径在创建 session/counter 前返回 nil，不登记候选，不会污染 gate；路由在进入 tracker 前的 `InboundDetour`、TUN/DNS hijack、`RuleActionHijackDNS`/reject 等分支同样无候选。`go test` 新项 `never_counted_retired_auth`、`never_counted_user_limit` 断言这些情况 gate 保持零未交接/未证明且 seal 后成功。
- 只读审查真实入口/早失败（未改业务与计费语义；无需 ask 阻断）：
  - `route.routeConnection` / `routePacketConnection`：detour、TUN+DNS、DNS hijack/reject 在 tracker 循环前返回；tracker 循环后若 outbound 实现 `adapter.ConnectionHandler`/`PacketConnectionHandler`，直调 handler 绕过 `r.connection`（本树上游已移除可配置 DNS outbound；未来/自定义 handler 若不经过 manager 会被 `Unhandled→UnprovableClosed` 或超时捕获，绝不静默成功）；否则进入公开 `r.connection.NewConnection` / `NewPacketConnection`，即本原语的 wrapper。
  - `route.ConnectionManager.NewConnection` 的缺省/拨号失败、`ReportConnHandshakeSuccess` 失败、TLS spoof 设置失败、`kickWriteHandshake` 失败均会在启动 copy 前同步调用 `onClose`；本原语在调用原 manager 前先登记 `InFlightTCP`，wrapper 的 once 回调在这些路径释放租约。实际 e2e 覆盖真实 closed-port 拨号早错（`early_dial_failure`）；握手成功回调/TLS spoof/kick 错误分支按代码只读核对，未逐一故障注入；若未来 manager 早返回而不调用 `onClose`，lease 保留并由 `WaitTrafficDrain` 超时返回错误，不会假成功。
  - `route.ConnectionManager.NewPacketConnection` / `packetConnectionCopy` 的首方向 `onClose` 与末计数可分离（§17.4 私有实证），不能在当前公共接口下作为 packet 完成证明；正式原语按上一条保守失败。
- 开销证据（结构性，无额外热路径锁）：候选为 `Session` 内嵌值字段（无每连接 map 节点/额外分配），登记/状态转换复用既有 `t.access` 锁和整数计数；`WaitTrafficDrain` 的等待 channel 仅在有等待者时惰性分配；每受保护 TCP 连接只多一次 wrapper 查找、一次状态转换和一次 `sync.Once` 回调包装，逐字节 copy/counter/rate/cache/握手路径未增加锁或分支。未为该原语单独运行吞吐基准（受本单“仅一次受影响定向 race”约束），不宣称生产吞吐数值。

### 17.3 正式验证证据

- 唯一正式定向 race 命令（`tmp/06c2-delivery/final-core-race.log`）：
  `go test -race -v -count=1 ./core`
  结果：顶层 **148 PASS**、**4 SKIP**（均为该包既有门控/构建标签跳过）、**0 FAIL**；`ok github.com/alireza0/s-ui/core 3.608s`，无 DATA RACE。新增 5 组顶层测试全部 PASS（全部本机随机回环/内存连接，不涉及 DB）：
  - `TestTrafficDrainTCPBarrierAndControl`（plain/smux 的 barrier/control 四子项）
  - `TestTrafficDrainRealVLESSTCPAndSmux`（tcp/smux 真实 VLESS 客户端/服务端，各含第二实例隔离）
  - `TestTrafficDrainEarlyFailureLateRejectionAndBypass`（dial 早错、封存后迟到拒绝、用户限额/退役 auth 未进计数器、非 manager 绕过关闭）
  - `TestTrafficDrainWrapperCoverage`（透明包装完成、不透明包装超时→关闭后 unprovable、未保护原始连接委托、重复回调 once）
  - `TestTrafficDrainConcurrentSealAndPacket`（并发 seal/迟到路由、seal 与路由并发、路由后 manager 前 seal、撤权保留租约、packet 先/后到、packet 关闭绕过与旧 tracker 隔离）
- 构建/静态（`tmp/06c2-delivery/final-build.log`、`final-diff-check.log`）：`go build ./...` rc=0；`git diff --check` rc=0。未跑整包、容量、DB/PG、前端或发行构建。
- 关键断言（不是仅日志）：
  - plain/smux barrier（测试内 `N.ExtendedConn` 包装位于 `CounterConn` 之下，经真实 Box Router/tracker/`ConnectionManager` wrapper/direct outbound，无生产 hook）：客户端已收到 `"a"` 时用户计数 `1/0`；seal 后原 `Core.Stop()` 返回（本机短样本 `stop_us=150/144`）且无 pending，关闭客户端使 sessions=0 后仍 `InFlightTCP=1, CompletedTCP=0, UnprovableClosed=0`；取消/40ms 超时后 `InFlightTCP=1`、用户仍 `1/0`、重试不丢状态；释放 barrier 后 `WaitTrafficDrain` 成功，`CompletedTCP=1`，用户/进/出各 `1/1`，原 `onClose` 恰好一次，仅取一次正式批且 ACK 成功、重复 ACK 拒绝、再取空尾批；无屏障 control plain/smux 同样单次 1/1+ACK+空尾批；Stop 原语义与私有等待分开断言。
  - 真实 VLESS TCP/smux（真实 `Core` + VLESS client/server + echo，无测试 hook）：payload "a"/"b" 后 `InFlightTCP=1`，seal→真实 `Core.Stop`→`WaitTrafficDrain` 完成 `CompletedTCP=1`，各单批 `42/alice 1/1`、inbound/outbound 各 1/1、ACK/no duplicate/empty tail；启动第二个新 Core/tracker 验证旧 tracker 状态不受新实例影响且新实例独立成功。
  - dial 早错：`CompletedTCP=1, InFlightTCP=0`、原 `onClose` 一次、空批；封存后迟到路由：`Rejected=1`、echo 接受 0、原 `onClose` 一次、空批；用户限额/退役 auth：无候选、gate 零污染；非 manager 绕过关闭/不透明包装：关闭后 `UnprovableClosed=1` 且 `WaitTrafficDrain` 返回 `ErrTrafficDrainUnprovable`（不透明包装先超时保留 `Unhanded=1` 再 fail closed）。
  - 重复回调：base 同步调用两次 wrapped onClose，原回调仅 1 次、`CompletedTCP=1`；并发 seal：4 在途保持、迟到路由 `Rejected=1`，8 个 seal 并发无竞态，重复完成不重复扣减；路由与 seal 真并发 16 协程最终全为拒绝或粘性不可证明且无未交接泄漏；路由后 manager 前 seal：`Rejected=1`、base 调用 0、原 `onClose` 一次；撤权 `CloseByUser` 后 sessions=0 但 `InFlightTCP=1` 仍等原完成回调。
  - packet：seal 前委托 `PacketUnsupported=1` 且 `WaitTrafficDrain` 返回 `ErrTrafficDrainPacketUnsupported`；seal 后新 packet `Rejected=1`、底层关闭、原 manager 调用 0、原 `onClose` 一次、无计数路径；packet 关闭绕过 `PacketUnsupported=1`；旧 tracker packet 失败不影响新 tracker TCP `CompletedTCP=1`。

### 17.4 UDP（packet）私有实证：公共接口无法证明末计数完成

在独立忽略目录 `tmp/06c2-packet/` 从精确 `2846940ceec155ec610f1d271597ec8da7fcbb82` 归档（`diagnostic.diff` 仅新增私有测试文件 `core/06c2_packet_diag_test.go`；原 `tmp/06c2-stop`、`tmp/06c2-drain` 未动）。使用真实原 `route.NewConnectionManager`、真实 tracker `RoutedPacketConnection`/`Int64CounterPacketConn`、真实本机回环 UDP echo、真实上游 `packetConnectionCopy`/`bufio.CopyPacket`/`packetCopySession.Transfer`；测试内 `N.PacketConn` 包装位于 `CounterPacketConn` 之下做写前/写后屏障与注入失败，未复制/改写上游、无 unsafe/linkname/私有反射。全部 `-race` PASS，日志：

- `logs/udp-after-race.log`（写后屏障）：`C2P_AFTER_DELIVERED client_received=true user=1/0 barrier_held=true`；关闭入站使上传方向结束后，**第一方向 `onClose` 已触发**：`C2P_AFTER_ONCLOSE_BEFORE_RELEASE ... user=1/0 ... onclose_count=1 barrier_released=false`；释放屏障后：`C2P_AFTER_RELEASE user=1/1 onclose_before_last_count=true onclose_count=1`。证明实际已交付字节的首方向 `onClose` 可在下载末计数之前发生，释放后 `Transfer` 才补上 `1/1`（若按 TCP 方式在 onClose 释放租约将漏计/提前完成）。
- `logs/udp-before-race.log`（写前屏障）：`client_received=false delivered=false user=1/0`；第一方向 `onClose` 仍在屏障持有期间发生；关闭后释放导致底层写失败，`C2P_BEFORE_FAILURE_COUNTS user=1/0 write_failed=true no_count_on_failure=true delivered=false`，失败不计。
- `logs/udp-fail-race.log`：注入写失败对照 `user=1/0 write_failed=true no_count_on_failure=true delivered=false onclose_count=1`。
- `logs/udp-normal-race.log`：无屏障 + 8 Mbps up/down 限速路径 `user=1/1 delivered=true rate_enabled=true onclose_count=1`。
- `logs/udp-cache-batch-rate-race.log`：缓存成功 `user=3/0`、缓存失败 `user=0/0`；`TransferBatch` 批路径成功 `writer_batches=1 bytes=3 user=3/0`、批写失败 `bytes=0 user=0/0`（批路径仅对无 ratePacketConn 包装的匿名会话可达，命名用户被生产 `ratePacketConn` 包在计数内层，避免猜测）；限速正常路径 `rate_enabled=true user=1/1 target_write_success=true`。
- 结论与最小上游契约：当前 `route.packetConnectionCopy` 在 `!done.Swap(true)`（第一方向）就调用 `onClose` 后 `common.Close`；`packetCopySession.Transfer/TransferBatch` 在目标写成功之后才更新计数，无公共回调保证两方向均完成。Close 次数/注销/睡眠/两次追零都不能替代。最小所需上游契约：要么修改 `route.ConnectionManager.NewPacketConnection` 使 `onClose` 仅在**两方向 packet copy 均 join/返回**后调用一次（类似 TCP 第二方向），要么公开显式双向 packet copy 完成协调（覆盖 batch/cache/NAT/timeout/unwrap 与 `PacketConnectionHandler` 外发分支）。本单未改上游、未实现 packet 完成排空；正式原语因此对 packet 一律保守失败，TCP 原语独立交付。
- 私有 UDP 复现产物：`tmp/06c2-packet/{diagnosis.md,diagnostic.diff,commands.log,logs/*}`（diff 已在精确归档上 `patch -p1 --dry-run`/apply 校验一致）。

### 17.5 未测、边界与后续

- 本单未改/未接 `Core.Stop` 调用链、`cronjob`/`StatsJob` 单消费者、service/config/api、DB/spool/ACK/启动重放；封存/等待只是可测试原语，生产未主动 seal，无生产接线声明。
- 未跑整包/容量/DB/PG/前端/Linux 发行构建；正式只跑一次受影响 `go test -race -v -count=1 ./core`、`go build ./...` 与 `git diff --check`。diff/提交仅限本单写区；旧私有诊断三目录（`tmp/06c2-stop`、`tmp/06c2-drain`、`tmp/06c2-packet`）均保留在 gitignored `tmp/`。
- TCP barrier 正式测试用测试内 `N.ExtendedConn` 包装（位于 CounterConn 下）经真实 Box Router/tracker/原 ConnectionManager/直接出口路径验证延迟计数与 Stop；不是实际 VLESS 协议帧路径的 barrier；真实 VLESS 普通/smux 测试另行以真实 Core/client/echo 验证 seal/Stop/批/隔离，无 barrier。
- 本树可配置出口中没有正在使用的 `ConnectionHandler`/`PacketConnectionHandler`（DNS outbound v1.14 已从配置移除并报错）；未来自定义 handler/包装若绕过 manager，仅能通过“未交接→关闭则 UnprovableClosed / 不关闭则超时”绝不静默成功，无法证明其计数完成。未识别包装若隐藏 sessionConn 且不经过公开 `Upstream()`，同样走保守路径。
- 未逐一故障注入真实握手成功回调/TLS spoof/kickWriteHandshake 早失败分支（只读核对并实跑拨号早错）；若 base 未来早返回而不调用 onClose，租约保留并超时失败，不假释放。
- UDP 私有实证仅本机回环 UDP echo 单流 + 测试包装屏障；未覆盖 QUIC/Hysteria/TUIC/AnyTLS/UDP 大规模并发/真实丢包/多租户限速；批路径覆盖匿名无 rate 包装的 `TransferBatch`，不等同于命名用户经 ratePacketConn 可达；需上游双向完成契约后方可考虑正式 packet 排空。
- 后续生产接线需另行授权：旧 tracker seal→原 `Core.Stop`→有界可重试 drain（超时保留旧 tracker/pending，不启动新消费者）→旧 tracker 最后单次 durable 结算/ACK→再启用新实例；`CronJob.Stop` 等待运行 job context、单消费者切换、恢复/导入/维护阻断与在线清尾需统一门禁；本单完成且未启用。


## 18. 06C2 旧 tracker 持久尾量结算入口（不接生产消费者/停核调度）

### 18.1 起点与写区

- 起点：`bc7e9cb08ecd4e81421749d7959dc53ef425301b`（干净工作树，分支 `beacon8/sui100k-accounting`）；本单无新合并、未合任何其他 SHA、未切分支/改历史。
- 仅改允许文件：`service/traffic_accounting_cycle.go`（新增显式末尾结算入口与结果类型）、新增 `service/traffic_accounting_final_test.go`、本文件。`service/traffic_accounting.go` 的既有 `runTrafficBoundaryLocked` 等边界无需改动，直接复用；未改 `core/`、`Stop`、`app`、`cron`、生产消费者、reset 调用方、schema、spool 32 MiB 上限、依赖或上游。`tmp/06c2-stop`、`tmp/06c2-drain`、`tmp/06c2-packet` 原诊断保留未动。

### 18.2 显式入口语义

```go
type TrafficAccountingFinalSettlementResult struct {
    Succeeded   bool
    Sampled     bool
    Sample      TrafficAccountingSampleResult
    Settlements []TrafficAccountingSettlementResult
    Drain       core.TrafficDrainStatus
}
func (a *TrafficAccounting) RunTrafficFinalSettlement(ctx context.Context, tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingFinalSettlementResult, error)
```

- **调用方前置条件**：生命周期持有者保留同一旧 tracker，调用前已 `SealTrafficDrain`、真实 `Core.Stop()` 成功且旧实例已脱离。入口不接收/不启动/不停止 Core，不能自行验证或冒称核已停；测试在 `Core.Stop()` 后单独断言 `GetInstance()==nil`/`IsRunning()==false`，入口调用后再次断言仍保持停止，未重启/重连。
- **拒绝条件（无采样、无 ACK、无 retire、无在线投影）**：`a==nil`、`tracker==nil`、`ctx==nil`、`db==nil`、未 seal（`core.ErrTrafficDrainNotSealed`）、等待取消/超时（`context.Canceled`/`DeadlineExceeded`）、未交接（`Unhanded` 未清空而超时）、不可证明（`core.ErrTrafficDrainUnprovable`）、packet（`core.ErrTrafficDrainPacketUnsupported`）均在取得任何 spool/DB 锁或写入前返回；`result.Succeeded/Sampled/Settlements` 保持空/失败态，checkpoint、usage、history、ledger、quarantine/block 与在线哨兵均不变。`db==nil` 在 Wait 前以 `ErrTrafficDatabaseUnavailable` 拒绝。
- **先等待、不持锁**：入口先调用 `tracker.WaitTrafficDrain(ctx)`；等待期间不持有 `trafficAccountingResetMu`、`opMu`、spool flock 或 DB 连接。测试用可控 manual context 在进入 Wait 后探测 `trafficAccountingResetMu.TryLock`、`acc.opMu.TryLock` 与 `acc.lockOp()` 均可立即取得并释放；释放屏障后才 retry 成功。调用方必须提供有界可取消 ctx；`trafficAccountingResetMu`/`opMu`/spool flock 的互斥等待本身不能被 ctx 打断，不能宣称为其提供硬 deadline；DB 操作全部通过 `db.WithContext(ctx)`，DB 取消测试在提交前注入 `context.Canceled` 得 `ErrTrafficCommitUncertain + context.Canceled`。
- **边界与结算复用**：drain 干净后按既有锁序取得 `trafficAccountingResetMu`，仅调用 `a.runTrafficBoundaryLocked(tracker, db.WithContext(ctx), opts, nil)`（内部 `opMu → flock → DB`，`observe=nil`）；不调用 `RunTrafficCycle`、不发布旧在线标签、不构造假 reset、不使用第二结算管线。该 pipeline 先结清已有落盘条目与已验证 ACK-lost pending，再落盘/结清旧 tracker 的内存 pending，最后对旧 tracker 只取一次新采样切点并结清；最终校验 ledger 目标与锚点、要求 pending 清空。入口另核对 `tailSample.Instance` 等于调用前旧 tracker 的不可变 instance id，并再次确认无 pending。
- **失败/退役/重复调用**：任何阶段失败都返回已提交的 `Settlements`/`Sample` 进度（若已产生）并保留可重试的磁盘/pending/ledger 状态；本入口从不调用 retire（checkpoint 保持 `active`，旧实例不退役），未知提交时由重试的 checkpoint 证明后再 ACK/移除，绝不盲退役。重复成功调用会推进到一个新的**空批 ID/摘要**的 checkpoint（每次 `ReadTrafficBatch` 使用新 batch id），但 `usage/history` 不增加字节，不把空批新 ID 误判为业务重复；旧批 ACK 仍被拒绝。

### 18.3 双库真实验证（SQLite + PG17，`-race -v -count=1`）

- 环境：`umask 077`；SQLite 临时目录 + 私有 PG17 17.10 集群 `tmp/06c2-final-pg17`（`initdb -E UTF8 --locale=C`，端口 55471，`listen_addresses=''`，仅 Unix socket `tmp/06c2-final-pg17/sock`，测试结束已停止）；`LC_ALL=C LANG=C`；`SUI_TEST_PG_DSN=postgres://yuzai@localhost:55471/postgres?host=$PWD/tmp/06c2-final-pg17/sock&sslmode=disable`；随机本机回环，无现场/2095/真实凭据/其他工作树。
- 唯一正式定向命令与日志（`tmp/06c2-final/logs/final-targeted-race.log`）：
  `go test -race -v -count=1 ./service -run '^TestTrafficAccountingFinalSettlement'`
  → **11 个顶层测试双后端全 PASS**（每个顶层均含 `sqlite` 与 `postgres` 子项，共 22 项业务后端通过及 7 项拒绝子项×2），无 DATA RACE；`ok github.com/alireza0/s-ui/service 12.304s`。`go build ./...` rc=0、`git diff --check` rc=0（`tmp/06c2-final/logs/final-build.log`、`final-diff-check.log`）。未跑整包/容量/前端/Linux/发行构建。
- 各项真实行为（全部使用真实 Core、真实 `ConfigService.Save` 身份/21 表、真实 VLESS TCP/smux client/server、echo 回环、真实 tracker 计数/usage/history/ledger/checkpoint；无手工构造 batch）：
  1. `RealVlesTcpBothBackends` / `RealVlesSmuxBothBackends`：先以真实流量产生并提交已有批 A（3/4），再产生未采样尾量 B（累计 6/8）；`SealTrafficDrain → 真实 Core.Stop（含脱离断言）→ RunTrafficFinalSettlement`。结果 `Succeeded=true/Sampled=true`，`Sample.Instance==旧实例`、`BatchID>A`，单条尾批 settlement ACKed；usage/history 均 6/8；DB checkpoint 从 A 推进到 B 且 `active`（无 retire）；ledger target/anchor/instance 指向 B 且 `Retired=false`；spool/pending 清空；重复 ACK 拒绝；旧在线哨兵保持 `final-sentinel-*` 未被旧标签覆盖；入口与重试后 Core 仍 stopped。再次调用生成新空尾批 ID（`final_batch > existing_batch`、`repeated_empty_batch > final_batch`，摘要不同）、0 历史行、usage/history 仍 6/8，ledger/checkpoint 推进到新空批、无业务重复、重复 ACK 拒绝。日志 `FINAL_REAL_VLESS ... usage=6/8 history=6/8 online_sentinel_preserved=true no_retire=true`（SQLite/PG 各一）。
  2. `WaitCancelRetryBothBackends`：真实生产 Core 下用测试内屏障连接经真实 Router/tracker/ConnectionManager/direct 路径延迟下载计数，真实 Stop 返回且 sessions=0 后仍 `InFlightTCP=1`、用户 1/0；取消 ctx 与 40ms 超时 ctx 均在 Wait 处拒绝且无采样/ACK/DB/ledger/online 变化；manual context 证明 Wait 期间未持 resetMu/opMu/spool flock；释放屏障后 retry 成功，`CompletedTCP=1`，单尾批 3/4、usage/history 3/4、ACK/no tail、在线哨兵不变、原 onClose 一次。日志 `FINAL_WAIT_RETRY canceled_no_work=true timed_out_no_work=true locks_free_during_wait=true ... completed_tcp=1`。
  3. `RejectionsBothBackends`：`nil_tracker`、`nil_context`、`nil_db`、`unsealed`、`unhanded_timeout`、`unprovable_closed`、`packet_unsupported` 全部拒绝，断言无 spool/quarantine/ledger/DB usage/stats/checkpoint、无 pending、无 ACK、无在线变化；unhanded 超时保留 `Unhanded=1`，unprovable 关闭得 `UnprovableClosed=1`，packet 得 `PacketUnsupported=1`。
  4. `MemoryPendingBothBackends`：真实流量 3/4、seal/Stop 后注入首写盘失败 `trafficAccountingSpoolWriteHook`：入口返回 sentinel，无 settled/sampled、spool0、DB0、checkpoint 仅可为零水位且未推进/未退役、tracker 内存 pending A 保留、在线哨兵不变；解除 hook 后 retry 结清 A 并生成空尾批（两 settlements，usage/history 3/4），无重复计数、ledger/checkpoint 推进、ACK/no tail、在线哨兵不变。
  5. `PostCommitACKLossBothBackends`：先真实 `Sample` 落盘批 A，再产生尾量 B；seal/Stop 后注入 `trafficAccountingAfterCommitHook` 失败：提交已发生但入口报错、`Sampled=false/Settlements` 空、spool 仍 1、pending A 保留、DB usage/history 已 3/4/checkpoint A；解除 hook retry 以 `AlreadyCommitted=true` 证明确已提交并 ACK/移除 A（不重计历史/用量），再取尾 B 结清，最终 usage/history 6/8、checkpoint/ledger 到 B、spool/pending 清空、ACK/no tail、在线哨兵不变。
  6. `PartialProgressBothBackends`：已有落盘批 A，尾量 B；seal/Stop 后注入仅对 B 生效的 `trafficAccountingAfterApplyHook` 失败：首段 A 已 ACK/提交并出现在返回 `Settlements`（usage/history 3/4、checkpoint A），B 回滚且盘/pending 保留（`Sampled=true`、返回 B sample，无 B settlement）；retry 结清 pending B + 空尾批，usage/history 6/8、checkpoint 推进、spool/pending 清空、无重复 A/在线哨兵不变。
  7. `TargetMismatchBothBackends`：真实 A 已结算后，seal/Stop，改用另一正式 21 表数据库调用入口：因 ledger 目标不符返回 `ErrTrafficTargetMismatch`，无 sample/ack/retire/online 变化；原 DB 3/4、checkpoint A、ledger anchor A 不变，另一 DB 三表全 0；改回原属 DB 重试成功结清保留的尾批与空尾，usage/history 6/8、checkpoint/ledger 推进、无重复。
  8. `HistoryDisabledBothBackends`：真实流量 3/4，`EnableTraffic=false` 尾结算成功：usage 3/4、history/stats 0 行、`EnableTraffic=false/HistoryRows=0`、checkpoint/ledger 推进、ACK/no tail、在线哨兵不变、无 retire。
  9. `RestoredSnapshotBothBackends`：真实 A 提交后 `database.BuildBackup/InspectBackup` 生成 `s-ui-21` 包，B 提交，C 真实采样落盘后 seal/Stop，真实 `RestoreBackupConfirmed` 回退到 A 水位；入口拒绝并隔离 C（`TrafficQuarantineError.reason=restored_snapshot`、`ErrTrafficRestoredSnapshot`、spool 0/quarantine 1、ledger `BlockedReason=restored_snapshot`、pending C 保留、DB 保持 A 的 3/4/checkpoint A、在线哨兵不变、无退役）；重试立即被 `ErrTrafficNeedsReconciliation` 拒绝且不再改 DB/在线。
  10. `DBCancelRetryBothBackends`：seal/Stop 后真实流量 3/4，在 `BeforeCommitHook` 取消传入 ctx：入口返回 `ErrTrafficCommitUncertain + context.Canceled`，尾 sample 已生成但 DB 0/0/无推进、spool1/pending 保留、在线哨兵不变；fresh ctx retry 结清 pending + 空尾批，usage/history 3/4、checkpoint/ledger 推进、spool/pending 清空、ACK/no tail、无退役。

### 18.4 生产锁序、可挂接位置与边界

- 本入口仅完成“旧 tracker 已 seal 且真实 Core.Stop 成功/脱离之后”的服务层持久尾结算；**未接** `Core.Stop`/`core/main.go`、`ConfigService.SetMaintenance`/`StartCore`、`CronJob.Stop`、`StatsJob` 单消费者、reset 调用方或恢复/导入编排，不改变任何生产默认生命周期。生产锁序仍应是：外层生命周期/恢复总门（关闭新周期与 reset 准入并等待当前执行者退出）→ 保留同一旧 tracker、先 seal → 真实停核并确认成功/脱离 → 有界 `RunTrafficFinalSettlement`（内部 `trafficAccountingResetMu → opMu → flock → DB`）→ 成功后才由外层决定退役/启动新实例；失败/取消必须保留旧 sealed tracker 与 pending，重试或进入明确 reconciliation，不得在未知提交上盲退役。调用入口时外层不得持有 `trafficAccountingResetMu`/`opMu`/spool flock/未提交 DB 事务，否则 Wait 或边界锁序冲突。
- 可挂接位置（后续授权再做）：生命周期持有旧 `Box`/`SessionTracker` 的停核/替换/维护关闭/恢复前阻断编排点，在关闭调度准入并 join 完在途周期/重置任务后、`Core.Stop()` 成功之后调用本入口；随后才启动新核/消费者。`CronJob.Stop` 需等待 cron 返回的 job context、`StatsJob` 需真正切单消费者后再接，当前保持未接。
- UDP/特殊 handler 边界未变：§17.4 已证明 packet 首方向 `onClose` 可在末计数前触发，本入口对 packet/unprovable/unhanded 明确拒绝，绝不把 TCP 等待通过当作完整生产验收；`ConnectionHandler`/不透明包装绕过 manager 仍靠 core 原语保守失败。未新增 packet 方案、依赖或上游修改。

### 18.5 未测/边界

- 仅运行受影响定向双库 `-race`（本文件 11 组）及必要 `go build ./...`/`git diff --check`；未重跑 `./service` 整包、`./core`、`./database`、容量、前端、Linux 发行构建。未做真实生产锁/调度接线，不宣称 Stop 尾量已在生产自动结清。
- ctx 可取消等待与 DB 操作；`trafficAccountingResetMu.Lock`、`opMu.Lock`、spool `flock` 及本地文件 IO 仍不可被 ctx 中断；未测试驱动忽略 ctx/进程强杀或跨主机恢复；手工屏障测试为测试内连接包装经真实 Router/tracker/manager 路径，不等同 VLESS 真实线上延迟；VLESS TCP/smux 主测试为真实 Core/client/echo 无屏障。PG17 为本机隔离 Unix socket 单机验证，非高可用/故障切换。


## 19. 06C2 取消边界与 CronJob 在途收齐

### 19.1 起点、写区与双库环境

- 起点：`3dfcddcf0ee2225550799d21ec3f169c29c1b7cc`（干净工作树，分支 `beacon8/sui100k-accounting`），无新合并/未合其他 SHA；仅写本单允许文件：`service/traffic_accounting_cycle.go`、`service/traffic_accounting.go`（仅共用边界检查）、`service/traffic_accounting_final_test.go`、`cronjob/cronJob.go`、`cronjob/cron_stop_test.go`、本文件。`core/`、`Stop`、`app/main`、生产消费者、reset 后端入口、schema、依赖与版本均未改；`tmp/06c2-stop`、`tmp/06c2-drain`、`tmp/06c2-packet`、`tmp/06c2-final` 原诊断保留不动。
- 双库环境：`umask 077`；临时 SQLite + 本树私有 PG17 17.10 UTF8 集群 `tmp/06c2-final-pg17`（`initdb -E UTF8 --locale=C`，端口 55471，`listen_addresses=''`，仅 Unix socket `tmp/06c2-final-pg17/sock`，`LC_ALL=C LANG=C`，`SUI_TEST_PG_DSN=postgres://yuzai@localhost:55471/postgres?host=$PWD/tmp/06c2-final-pg17/sock&sslmode=disable`，测试后已停）；随机本机回环，无现场/2095/真实凭据/其他树/额外智能体。

### 19.2 取消边界：真实红与最小必要修复

- 新增双库测试（`service/traffic_accounting_final_test.go`）：`TestTrafficAccountingFinalSettlementContextBoundaryBothBackends`（已 seal、真实 Stop、完整 drained 旧 tracker 上先传预取消 ctx，再传已过期 deadline；均断言不只看 Sampled：错误为 `context.Canceled`/`DeadlineExceeded`、Sample 为零、无 `Settlements`、`TrafficBatchMode()==false`（未切批模式）、`PendingTrafficBatch()` 不存在、spool/quarantine=0、ledger 目标/anchor/instances/block 全空、无 checkpoint、client_usage 汇总 0/0、stats=0、在线哨兵未变、无 ACK；随后第一次有效 retry 正常结算 3/4）；`TestTrafficAccountingFinalSettlementCancelWhileResetLockWaitBothBackends`（测试持有 `trafficAccountingResetMu`，入口等待中取消，确认取消后仍持锁不返回，释放锁后入口以 Canceled 返回且无任何上述副作用，重试成功）；`TestTrafficAccountingFinalSettlementCancelWhileOpMuWaitBothBackends`（持有 `acc.opMu` 等待中取消再释放，共用边界在 `lockOp` 等待后拒绝且无副作用，重试成功）。
- 原始红灯（`tmp/06c2-cancel-cron/logs/red-service-context-dual-race.log`，`-race -v -count=1` 双库）：
  - 修复前 `WaitTrafficDrain` 在已 drained 时先按状态直接返回 nil，未检查 `ctx.Err()`；入口继续进入 `runTrafficBoundaryLocked`/`sampleOpLocked`，先 `ReadTrafficBatch` 切模式并写 spool/pending，再做 SQL；日志中预取消/SQLite 与 PG 均得到 `Sampled:true, Sample.Persisted:true, DBUnavailable:true`，错误为 `traffic accounting database unavailable: context canceled`（PG 为 `cannot determine PostgreSQL database identity: context canceled`）；reset 锁/opMu 等待取消同样出现 `Sampled:true/Persisted:true` 红。原始红灯保留未改写。
- 修复（最小位置，不在每个 SQL 重复检查）：
  1. `RunTrafficFinalSettlement`：先按既有语义调用 `WaitTrafficDrain(ctx)`；若其返回 nil，再检查真实 `ctx.Err()`，已取消/到 deadline 立即返回且不读取实例/不取 reset 锁/不走管线；在取得 `trafficAccountingResetMu` 之后、调用共用管线之前再检查一次 `ctx.Err()`，覆盖等待 reset 锁期间取消。
  2. `service/traffic_accounting.go` 新增窄助手 `trafficAccountingDBContextErr(db)`（只读 `db.Statement.Context`）：`runTrafficBoundaryLocked` 在 `lockOp()`（`opMu→flock`）返回之后、任何 ledger/spool/settle/sample 前检查；`sampleOpLocked` 顶部在 `loadLedger`/`ReadTrafficBatch` 之前检查。这样等待 resetMu/opMu/flock 期间取消后，一开始做事前即拒绝；不把不可中断的互斥/flock 等待声称为硬超时。
  3. 不在每个 SQL 加重复检查，不改既有 transaction/apply/checkpoint/ACK 证据链；执行中取消仍经 DB ctx 传播（既有 `TestTrafficAccountingCycleContextCancelBothBackends` 双库继续通过，提交前取消仍为 `ErrTrafficCommitUncertain + context.Canceled`、重试一次结算）；已提交进度仍通过 `outcome.results` 保留，不在取消时丢弃或越过 ACK 证明。
- 夹具清理收尾：`TestTrafficAccountingFinalSettlementWaitCancelRetryBothBackends` 去掉未使用的六返回值匿名闭包，直接写 fixture 初始化；manual wait 与 `lockOp` probe 的失败路径先 `manual.cancel()`、`barrier.release()`，非阻塞/有界回收 probe unlock（若已拿到锁先释放）并 join entry/probe（各 3s 上限）再暴露错误，不让 `t.Fatal` 留下持锁 goroutine 或越过后续全局状态；原有取消/超时/屏障等待、锁空闲证明和有效重试断言保持。
- 绿证（`tmp/06c2-cancel-cron/logs/final-service-targeted-race.log`，`LC_ALL=C LANG=C` + 上述私有 PG DSN）：
  `go test -race -v -count=1 ./service -run '^(TestTrafficAccountingFinalSettlement|TestTrafficAccountingCycleContextCancelBothBackends$)'`
  → **15 个顶层测试、30 个后端/子项全部 PASS，0 FAIL、无 DATA RACE**，`ok github.com/alireza0/s-ui/service 15.565s`。新增三项日志 `FINAL_CONTEXT_BOUNDARY ... precanceled_no_work=true deadline_no_work=true batch_mode_untouched=true spool_pending_untouched=true retry_batch=... usage=3/4 history=3/4 online_sentinel_preserved=true`、`FINAL_RESET_LOCK_CANCEL ... waited_reset_lock=true canceled_no_work=true batch_mode_untouched=true`、`FINAL_OPMU_WAIT_CANCEL ... waited_opmu=true canceled_no_work=true batch_mode_untouched=true` 双库各一；此前有效项（真实 VLESS TCP/smux、内存 pending、提交后 ACK 丢失、部分进度、目标不符、历史关闭、备份回退、DB 提交取消、屏障取消重试、拒绝项）保持 PASS。

### 19.3 本项边界

- `trafficAccountingResetMu`/`opMu`/spool `flock` 与本地文件 IO 本身不可被 ctx 中断；本项只保证等待完锁开始做事前检查实际 ctx 取消，不宣称锁等待有硬 deadline；未测驱动忽略 ctx 或强制杀进程。未跑整包、容量、前端、Linux 发行构建；未改生产接线/外部消费者。

### 19.4 CronJob 可取消可重等的在途收齐入口

- 原始红灯（`tmp/06c2-cancel-cron/logs/red-cron-start-pending-race.log`，`go test -race -v -count=1 ./cronjob -run '^TestCronJobStartWhilePreviousStopPendingRejected$'`）：旧实现 `CronJob.Stop()` 丢弃 robfig `cron.Stop()` 返回的完成 context；已进入 Run 的可控任务仍阻塞时，`Start` 覆盖 `c.cron` 返回 nil 并启动第二套调度（红灯日志 `Start while previous stopped job still running unexpectedly succeeded; old cron preserved=false`）。原日志保留。
- `cronjob/cronJob.go` 改动（保持对外 `Start(loc, trafficAge, bucket)` 签名、既有 `Stop()` 签名/无返回值与 APP 接口不变）：
  - `CronJob` 增加 `mu sync.Mutex`、保留 `cron *cron.Cron` 及 `stopCtx context.Context`；不自建任务计数、不轮询，复用 robfig 原生 `Stop()` 的完成 context/Done。
  - `Stop()` 仍异步：仅在首次调用 `c.cron.Stop()` 并把返回的完成 context 存入 `stopCtx`，保留旧 `cron` 引用，不等待运行中任务；重复 `Stop()` 幂等复用同一 `stopCtx`。
  - 新增窄入口 `func (c *CronJob) StopAndWait(ctx context.Context) error`：若尚未停止则先停调度；仅在 `c.mu` 下读取/启动等待，随后**释放锁**再基于原生 `stopCtx.Done()` 与 `ctx.Done()` 等待，不在持锁状态下等待任务（避免任务/Start 反向需要该锁时阻塞）。`ctx` 超时/取消返回原 `ctx.Err()`，不清旧 `cron`/`stopCtx`，后续可用新 ctx 重试同一原生完成；正常收齐后清理旧引用/等待态，重复/后续 `StopAndWait` 幂等返回 nil。`nil` CronJob/`nil` ctx 返回错误。
  - `Start`：若 `stopCtx` 未完成（旧任务未收齐）返回错误 `"cronjob previous stop still running"`，不覆盖旧 `cron`、不启动第二套；若旧 `stopCtx` 已完成则清理旧等待态后创建全新调度并启动（正常完成后允许同一对象重启）；已有运行中调度时返回 `"cronjob already started"`，避免覆盖启动第二套。
  - 保持 `Stop()` 不新增无界等待；APP.Stop 仍保持原非等待行为，不声称 APP 退出/重启已安全。
- 新增 `cronjob/cron_stop_test.go`：使用真实 robfig cron/CronJob，测试内注入一次性可控 Job（`Run` 入口信号、释放屏障、完成信号；无替身调度器），验证：
  1. `TestCronJobStartWhilePreviousStopPendingRejected`：旧任务已进入 Run 且阻塞时，`Stop()` 返回但旧 `cron` 引用保留、`Start` 拒绝且引用不被覆盖；释放后完成。
  2. `TestCronJobStopAndWaitCancellationRetryAndRestart`：`StopAndWait` 进入等待后，旧 `cron` 引用保留且其调度已停止（停止后向旧 cron 添加的即时一次性 Job 不会运行，有界负观察 40ms），`Start` 不因等待锁阻塞而立即拒绝；取消与 25ms 超时均返回 `context.Canceled/DeadlineExceeded` 且保留旧 `cron`/原生等待能力；释放阻塞任务后第一次有效 `StopAndWait` 成功清理，重复等待幂等，同一对象 `Start` 成功创建全新 cron。
  3. `TestCronJobConcurrentStopAndWaitAndRepeatedStop`：`StopAndWait` 在未 Start 对象上返回 nil；异步 `Stop()` 重复调用幂等且不等待阻塞任务；两个并发 `StopAndWait` 共用同一原生完成上下文、一个取消返回 Canceled 时另一个仍等待，两者取消后旧 cron 保留；释放后重试成功并允许重启创建不同 cron。
  4. `TestCronJobStopAndWaitInvalidInputs`：nil CronJob/nil ctx 拒绝；运行中重复 `Start` 拒绝。
- 绿证（`tmp/06c2-cancel-cron/logs/final-cron-targeted-race.log`，`go test -race -v -count=1 ./cronjob -run '^TestCronJob'`）：**4 个顶层测试全部 PASS、0 FAIL、无 DATA RACE**，`ok github.com/alireza0/s-ui/cronjob 1.585s`；业务日志 `CRON_STOP_WAIT ... cancellation_retries=true old_cron_retained=true scheduler_stopped_before_job_done=true start_rejected_until_done=true restart_after_done=true`、`CRON_STOP_CONCURRENT repeated_stop_idempotent=true concurrent_waits_cancelable=true old_cron_retained=true restart_after_completion=true`。
- 构建/静态：`go build ./...` rc=0、`git diff --check` rc=0（`tmp/06c2-cancel-cron/logs/final-build.log`、`final-diff-check.log`）。

### 19.5 CronJob 后续调用方传播与边界

- 下一步 APP/恢复/停核生命周期调用方（本单未改 `app/`、`main.go`、StatsJob、重置/恢复/后端入口、生产消费者）应以有界 ctx 调用 `CronJob.StopAndWait(ctx)`，不要在 `APP.Stop()` 这类无错误返回接口中硬切为无界等待；建议后续给关闭/重启/恢复编排增加可传播 error 的生命周期方法或返回值，先停止/拒绝新周期和重置准入、等待 `StopAndWait` 成功并确认旧运行任务全部返回，再停核心/做持久尾结算/启动新实例；若返回超时或取消错误，必须保留旧 `CronJob`/调度引用和运行状态并中止/重试，不得覆盖创建第二套或继续宣称旧任务已收齐。已有 `Stop()` 仍异步丢弃等待结果，因此未接 `StopAndWait` 的当前 APP 关闭/重启路径不能视为已安全。
- 边界：`StopAndWait` 等待的 `ctx` 取消/超时只影响等待返回值；`CronJob.mu` 获取及 robfig 内部任务完成本身不可被 ctx 强杀；未测试任务忽略取消永久阻塞、跨进程重启、`cron.Stop` 后带新 AddJob 长期运行组合或真实生产生命周期接线；未跑整包、容量、前端、Linux 发行构建；无新依赖/上游改动。PG17 私有集群已停止，`tmp/06c2-cancel-cron/logs` 保留红绿与构建日志。


## 20. 06C2 取消边界测试收口与真实 APP/主循环停核生命周期

### 20.1 复核退回收口：确定性信号与同 race 子进程硬隔离

- 起点：`636c72a627e255a4633ddf7bfdb310de1cbaf871`（干净工作树，分支 `beacon8/sui100k-accounting`），无新合并/未合其他 SHA。本项仅改允许测试文件 `service/traffic_accounting_final_test.go`、`service/traffic_accounting_cycle_test.go`（仅复用既有子进程 helper 模式分发）、`cronjob/cron_stop_test.go` 与本文件；未改任何生产计费/边界代码、core、cronjob 生产文件、APP/main/DB/消费者。原有红日志 `tmp/06c2-cancel-cron/logs/{red-service-context-dual-race,red-service-context-sqlite,red-cron-start-pending-race}.log` 保留不动，新任务日志放 `tmp/06c2-stop-app/logs`。
- 确定性上下文/锁边界测试（替换前版 25ms/15ms 未返回推断和清理 `t.Errorf` 后继续恢复全局）：
  - 新增 `finalGateContext`：指定第 N 次 `Err()` 读取真实底层 `Context.Err()`（必须为 nil）并记录 capturedNil，关闭 observed 信号后阻塞在 releaseCh 屏障；测试取消底层 ctx 后才释放屏障，该次调用仍返回此前捕获的 nil；后续 `Err()` 调用读到底层真实 canceled。测试检查完整 returns 轨迹、样本为零/无 Settlements/无切批/无 pending/无 spool/无 ledger/无 checkpoint/无 usage/history/无 ACK/在线哨兵不变，随后第一次有效重试仍按 3/4 正常结算。
  - `final_reset_lock_cancel`：测试持有 `trafficAccountingResetMu`；第 1 次 Err（Wait 后、锁前）在屏障前捕获真实 nil；测试确认调用尚在屏障内、取消后再放行，然后释放 reset 锁；第 2 次 Err（锁内进入共用边界前）得到 `context.Canceled`，入口拒绝且无任何副作用。
  - `final_opmu_wait_cancel`：测试持有 `acc.opMu`；第 1 次 Err（Wait 后）为 nil，第 2 次 Err（已取得 reset 锁后、进入 opMu 边界前）捕获真实 nil 并在屏障暂停；此时测试用 `trafficAccountingResetMu.TryLock()` 必失败确定证明入口已持有 resetMu；取消并释放屏障时 opMu 仍由测试持有，之后释放 opMu，第 3 次 Err（`lockOp` 后共用边界缓存 context 检查）得到 canceled 并拒绝。精确描述：证明的是取消发生在 reset 持有/reset 与 opMu 边界及锁后检查拒绝，不把测试未返回或 sleep 当作已观测到内核锁等待。
- 三个含异步执行者的场景（WaitCancelRetry manual/probe、reset 锁边界、opMu 锁边界）现在都通过既有同 race 测试二进制子进程运行：`TestTrafficAccountingCycleInterleaveHelper` 增加 `final_wait_cancel_retry`/`final_reset_lock_cancel`/`final_opmu_wait_cancel` 模式并顺序执行 SQLite 与 PostgreSQL 业务；父进程 `finalRunIsolatedSubprocessTest` 用 `exec.CommandContext` 硬限 30s、捕获完整输出、要求子进程正常退出且实际业务 marker 数严格等于 `cycleExpectedBackendMarkerCount()`（本轮 finalservice 日志中三项均 `business_marker_count=2`）。子进程内每项注册清理：失败先 `cancel/release` 屏障与锁、非阻塞回收已持有的 `lockOp` unlock、有界 3s 收齐 entry/probe/barrier goroutine；清理无法收齐时调用仅限隔离子进程的 `FINAL_ISOLATED_CLEANUP_FAILURE` 并以非零退出（不恢复全局、不伪造成功），父进程按非零退出/超时失败。normal 路径先显式清理并收齐再恢复在线哨兵、打印业务 marker，随后 fixture t.Cleanup 负责 DB/core/client 清理并由子进程正常退出证明回收；简化了重复等待 helper 与恒真状态变量。
- Cron 测试自身释放/收齐检查：`cronjob/cron_stop_test.go` 的红灯用例与非法输入用例统一改用 `cronCleanupJob`（先释放 held job，再等待 jobDone，再用 3s 有界 ctx 调 `StopAndWait` 收齐）；现有取消/超时/并发等待/重启用例已分别 `defer cancel` 释放 ctx 并在 cleanup 中释放 job + 有界 `StopAndWait` 清理新旧 cron；未把 fake/替身当作真实调度证据。
- 受影响定向 race 绿证（私有 PG17 仍为 `tmp/06c2-final-pg17`，UTF8/C locale，Unix socket 禁 TCP 端口 55471；`LC_ALL=C LANG=C`、`SUI_TEST_PG_DSN=postgres://yuzai@localhost:55471/postgres?host=$PWD/tmp/06c2-final-pg17/sock&sslmode=disable`）：
  - `go test -race -v -count=1 ./service -run '^TestTrafficAccountingFinalSettlement(WaitCancelRetry|CancelWhileResetLockWait|CancelWhileOpMuWait)BothBackends$' -timeout 120s`（`tmp/06c2-stop-app/logs/final-service-isolated-dual-race.log`）：三个父测试均 `PASS`，每个子进程 SQLite+PostgreSQL 双后端实际业务 marker=2，`ok github.com/alireza0/s-ui/service 7.582s`，无 DATA RACE；日志保留 `FINAL_WAIT_RETRY ... canceled_no_work=true timed_out_no_work=true locks_free_during_wait=true retry_batch=... usage=3/4 history=3/4 completed_tcp=1 online_sentinel_preserved=true`、`FINAL_RESET_LOCK_CANCEL reset_mu_held_during_cancel=true pre_lock_err_captured_nil=true pre_lock_err_returned_after_cancel=true post_lock_err_canceled=true ...`、`FINAL_OPMU_WAIT_CANCEL reset_mu_held_at_pre_opmu_boundary=true pre_boundary_err_captured_nil=true pre_boundary_err_returned_after_cancel=true op_mu_held_until_after_cancel=true post_lockop_err_canceled=true ...`（双库各一）。
  - `go test -race -v -count=1 ./cronjob -run '^TestCronJob' -timeout 60s`（`tmp/06c2-stop-app/logs/final-cron-targeted-race.log`）：4 顶层测试全 PASS，`ok github.com/alireza0/s-ui/cronjob 1.590s`，无 DATA RACE。
- 边界：硬隔离子进程失败退出使用 `os.Exit(9)` 仅存在于子进程 cleanup 收不齐的防御路径（正常绿路径不触发）；父进程超时 kill 行为沿用既有周期测试同一 race 二进制机制。未重跑完整 `./service` 包或容量矩阵；ctx 仍不能打断 mutex/flock 本身，测试精确区分边界检查与真实内核等待。

### 20.2 真实 APP 停止/重启接入 StopAndWait 与错误传播

- 写区：仅 `app/app.go`、新增 `app/app_cron_test.go`、`main.go`、新增 `main_cron_lifecycle_test.go`、两个旧 main fake 签名跟随（`main_runtime_lock_lifecycle_test.go`、`main_restore_intent_test.go`）及本文件；未改 core/service 生产计费、cronjob 实现、重置/恢复/API/DB/依赖，旧 main 断言（`INIT/STARTED/RESTART_* /STOP_*` 行、锁保持/恢复、pending intent 行为）保持不动。
- APP 停止/重启路径：
  - `APP.Stop(ctx context.Context) error`、`APP.RestartApp(ctx context.Context) error`（`runtimeApplication` 同步改为带 `context.Context` 并返回 `error`；`main_runtime_lock_lifecycle_test.go` 的 `v6b2aFakeRuntimeApp` 与 `main_restore_intent_test.go` 的 `v6b2b1IntentFakeApp` 只跟随签名返回 nil，输出/旧断言不动）。
  - 新增 `appBoundedStopContext`：nil ctx 或已取消/已过期 ctx 在停止任何服务前返回错误；无 deadline 的 caller ctx 自动加 `appCronStopWaitBudget=30s` 有界预算；已有 deadline 的 ctx 原样使用。首步调用 `a.cronJob.StopAndWait(stopCtx)`，并再次检查预算 ctx 是否耗尽；只有成功才按原顺序停止 `subServer → webServer → configService.StopCore()`（其错误保留原 logger.Warning 行为）。等待失败/预算耗尽立即返回 `"stop app: ..."`，**不继续停 sub/web/core、不新启、不丢旧 cron/StopAndWait 状态**，由后续信号重试。
  - `APP.RestartApp(ctx)` 先调用同一 `Stop(ctx)`；Stop 失败直接返回不进入 Start；Stop 成功后才调用 `a.Start()`，任何 `Start` 错误（设置读取、`cronJob.Start`、`webServer.Start`、`subServer.Start`，以及原本只记录日志的 `configService.StartCore()` 错误也改为返回）通过 `"restart app: start: ..."` 上报给运行主循环，不再静默留在半停状态。`maintenance=true` 时仍跳过 StartCore 并保持原警告；`Start` 中途失败后已启动部分不回滚（原有局限，见下）。
- 主循环生命周期（`main.go`）：
  - `runtimeLifecycleWaitBudget` 默认 30s；信号循环保持串行，每次 SIGHUP/SIGTERM 各自创建新的有界 `context.WithTimeout`，依次调用 `application.RestartApp(ctx)` / `application.Stop(ctx)` 并立即 cancel。
  - SIGHUP 失败用 `log.Printf("restart failed: %v; runtime retained for next signal retry", err)` 明确上报并继续等待下一信号；SIGTERM 失败用 `log.Printf("stop failed: %v; runtime retained for next signal retry", err)` 并 `continue`，不退出、不释放 runtime lock、不停止服务；只有 SIGTERM 的 Stop 成功才 `return` 触发 `defer runtimeRelease()`。不循环强试、不伪造成功；下一次同名/另一信号可基于旧 cron/原生等待上下文重试。
  - Init 检查、`CheckPendingRestoreIntent`、初始 Start `log.Fatal`、runtime lock 获取/释放作用域和跨 SIGHUP 持锁行为保持；旧 fake 生命周期/CLI restore exclusion/pending intent 测试继续通过。
- 真实 APP 定向测试（`app/app_cron_test.go`）：真实 `NewApp/Init/Start`、隔离 SQLite、预置 `maintenance=true`、`webListen=subListen=127.0.0.1`、两个不同随机端口；验证：
  - 过期 deadline `Stop`/`RestartApp` 和已取消 ctx `Stop` 均返回对应 context 错误，随后 panel/sub 端口仍可访问（未停止服务）；有效 `RestartApp(ctx)` 成功且端口仍可用；
  - 占用新的 `webPort` 后调用 `RestartApp(ctx)`：Stop 阶段完成但 Start 阶段 `webServer.Start` 绑定失败，错误包含 `"start"`/`bind: address already in use` 且确实返回给 caller；最后 `Stop` 可清理新启动的 cron 和原服务，旧 panel/sub 端口关闭。
  - 日志 `tmp/06c2-stop-app/logs/final-app-cron-targeted-race.log`（`go test -race -v -count=1 ./app -run '^TestAppCron' -timeout 60s`）：`ok github.com/alireza0/s-ui/app 1.976s`，无 DATA RACE；`APP_CRON_ERROR_PATHS expired_stop_no_service_stop=true canceled_stop_no_service_stop=true expired_restart_no_service_stop=true start_failure_reported=...`。
- 主循环信号与真实面板测试（`main_cron_lifecycle_test.go`）：
  - `TestMainCronSignalFailuresRetryAndKeepRuntimeLock`：用同测试二进制 helper + 可控 fake runtime app（其 `Init/Start/RestartApp(ctx)/Stop(ctx)` 检查 runtime/offline 锁占用并强制请求 context 必须有 Deadline；通过 stdin 控制 fail/ok），真实信号 `SIGHUP → 失败（stderr 出现 restart failed、进程存活、runtime lock 仍被占用）→ 再 SIGHUP 成功 → SIGTERM 失败（stderr 出现 stop failed、进程存活、锁仍占用）→ 再 SIGTERM 成功退出并释放锁`；证明串行分派、错误上报、失败不提前释放锁、下一次信号重试、不启动第二套；日志 `final-main-targeted-race.log` 中 `MAIN_CRON_SIGNAL_RETRY ... runtime_lock_retained_on_failures=true released_after_clean_exit=true sequential_dispatch=true`。
  - `TestMainCronRealPanelSIGHUPPortsAndLock`：隔离目录、预置并断言 `maintenance=true`、`webListen`/`subListen` 均 `127.0.0.1`、`webPort`/`subPort` 为两个不同随机端口（`REAL_PANEL_PRECHECK maintenance=true ... distinct_ports=true`），测试前仅将已构建 `web/html` 复制到本树 ignored 目录（不提交）；以独立子进程启动真实 `runApp/app.NewApp`。
    - SIGHUP 前核实 panel `/app/` 与订阅 `/sub/` 实际 HTTP 可达，runtime lock 被 panel 持有；
    - 建立一条 keep-alive 空闲连接并确认第二次请求复用 (reused=true)；发送真实 SIGHUP 后以 `httptrace.GotConn.Reused` 观察到第一次 new connection (`fresh_connection=true`, 本轮 `reload_ms=12`)，证明旧 panel 服务器确实停止并重启到新监听，而不是未处理信号；随后重新核实 panel/sub 端口均可达、子进程存活、runtime lock 仍被持有；
    - 发送真实 SIGTERM 后子进程正常退出，panel/sub 端口均关闭，runtime lock 可立即重新获取；日志 `REAL_PANEL_SIGHUP ... runtime_lock_held=true process_alive=true`、`REAL_PANEL_SIGTERM clean_exit=true runtime_lock_released=true panel_port_closed=true sub_port_closed=true`。
  - 综合日志（`tmp/06c2-stop-app/logs/final-main-targeted-race.log`）：`go test -race -v -count=1 . -run '^(TestMainCron|TestV6B2a|TestV6B2b1)' -timeout 120s` → 新增 3 项与旧 `TestV6B2aRunAppDenied...`、`TestV6B2b1RealCLICommitError...`、`TestV6B2aRealRunApp...` 等全部 PASS，`ok github.com/alireza0/s-ui 8.878s`，无 DATA RACE；旧断言未改。

### 20.3 未证边界与后续

- 真实 robfig 调度任务阻塞/超时/取消保留/重试/并发等待/重启由 `cronjob/cron_stop_test.go` 的既有测试内注入真实一次性 Job（测试访问既有 unexported scheduler 接缝）证明；APP/真实面板测试没有向真实 APP 的 CronJob 注入阻塞任务（没有不改生产代码的新公共接缝，未新造 hook），因此 APP 层阻塞等待失败由“CronJob 真调度阻塞 + APP/主循环错误传播与有界 ctx 拒绝”分别证明，不宣称端到端实测了 SIGHUP 中断正在运行的真实 StatsJob 的完整路径。真正运行中 cron 任务的持久计费尾量仍依赖后续把 `RunTrafficFinalSettlement` 接入停核/恢复生命周期，未在本单接线。
- `APP.Start` 中途失败（例如 cron 已启动后 web/sub 绑定失败，或 web 成功而 sub/StartCore 失败）不会回滚此前已启动组件；本单已把错误返回给 caller/main，但半启/半停状态的自动清理/恢复未实现，不宣称完整恢复安全。`APP.Stop` 对 sub/web/core 的 Stop 错误仍沿用 logger.Warning 后继续停止其他组件，不把其作为阻塞信号失败；HTTP 在途请求仍由 `http.Server.Shutdown` 的 30s 超时各自处理（web/sub 内部固定 30s），未纳入本次 cron 预算统一收口。
- `main.go` 初始 Init/Start 仍 `log.Fatal`（原语义），信号循环不退出直到 SIGTERM Stop 成功；关闭期间新到达的 HTTP 请求/后台 cron 停止后的在途工作与生产计费消费者切换仍未接，未改 app/main 之外任何生产入口。未跑整包、容量前端或 Linux 发行构建；私有 PG17 集群已验证后停止，`tmp/06c2-stop-app/logs` 保留本轮红绿/构建日志；旧 `tmp/06c2-cancel-cron/logs` 原红/绿未改。

## 21. 06C2 P1 复审修复：首次启核错误、共享 HTTP 排空与启动回滚

### 21.1 起点、写区与原始红灯

- 起点：`ad7c27b20326803e10b32b79b3195cf19c4563f7`（干净工作树，分支 `beacon8/sui100k-accounting`），无新合并/未合其他 SHA。仅写允许文件：`web/web.go`、`sub/sub.go`、新增 `web/web_stop_test.go`/`sub/sub_stop_test.go`、`app/app.go`、`app/app_cron_test.go`、`main_cron_lifecycle_test.go` 与本文件；`main.go` 已具备有界信号分派与错误上报，无需再改。未改 `core/`、`service/`、`cronjob/`、数据库/schema/恢复/消费者、依赖或版本；旧诊断目录保留不动。
- 原始红灯（`tmp/06c2-stop-app/logs/red-app-p1.log`，对修复前 `ad7c27b` 执行 `go test -race -v -count=1 ./app -run '^TestApp(CoreStartFailure|StopHTTPTimeout|StartListenFailure)'`）：
  1. `TestAppCoreStartFailureKeepsPanelAndRestartReportsError`：修复前 `APP.Start()` 直接返回 `unexpected end of JSON input`，首次 `runApp` 会 `log.Fatal`，面板/订阅未保留；红灯于初始 Start 失败。
  2. `TestAppStopHTTPTimeoutBlocksStartAndRetriesThenNewPort`：真实登录 handler 经 `Expect: 100-continue` 确认进入并阻塞读 body 后，`APP.Stop(ctx 120ms)` 不尊重共享预算，阻塞在旧无参 `web.Stop()`（内部固定 30s），释放请求后返回 `err=<nil>`；红灯日志 `Stop did not honor shared HTTP timeout while handler blocked (err=<nil> response_len=356)`。
  3. `TestAppStartListenFailureRollsBackAndRetries`：占用 web 端口后 `a.Start()` 失败但旧实现已先启动 cron，测试探测 `a.cronJob.Start` 得 `cronjob already started`；红灯证明绑定失败遗留新 cron/watchdog。
- 红灯初次夹具曾未带 `X-Requested-With` 收到 403；补该头后 handler 真正读 body 并发送 100 Continue，以上红日志保留修正后的真实红灯。

### 21.2 web/sub 的共享上下文排空与新一代隔离

- `web.Server` / `sub.Server` 各新增 `mu sync.Mutex` 与 `StopContext(ctx context.Context) error`；原无参 `Stop() error` 保留，内部以独立 30s ctx 调用同一 `StopContext`，已有调用者签名不变。APP 使用同一个有界 `stopCtx` 顺序调用 sub/web，避免两次各自 30s。
- `StopContext`：nil/已取消/已过期 ctx 在调用 `http.Server.Shutdown` 前拒绝；`Shutdown` 错误（超时/取消）立即返回 `web server stop: ...`/`sub server stop: ...`，**保留同一 `httpServer`/`listener` 引用且不取消旧 `ctx`/`cancel`**；不把监听关闭当作完成。仅 `Shutdown` 成功才在锁下清理 `httpServer/listener/cancel` 并取消旧 ctx；后续重试 `StopContext` 继续等待同一批活动连接。
- `Start`：`mu` 下拒绝 `httpServer != nil`（已启动或上次停止未完成）；所有初始化/绑定/TLS 在局部变量完成后才一次性写入字段，失败不会留下 `listener/httpServer`；成功时创建全新 `context.WithCancel(context.Background())` 与 `http.Server`，启动 goroutine 只捕获局部 `httpServer/listener`，不读取之后可能被替换的 `s.httpServer`。`GetCtx` 锁下读取。旧 goroutine 不会读取新一代字段，新服务不复用已取消旧 ctx。
- 直接验证（`tmp/06c2-stop-app/logs/final-web-sub-targeted-race.log`，`go test -race -v -count=1 -shuffle=567 ./web ./sub -run '^TestServer' -timeout 90s`）：web/sub 各 2 个顶层测试全 PASS，`ok web 2.262s`、`ok sub 1.718s`，无 DATA RACE：
  - 自有阻塞 `http.Handler` 进入后 `StopContext(80ms)` 返回 `DeadlineExceeded`，同一 server/listener 保留、旧 ctx 仍活跃、`Start` 被拒；释放 handler 后重试成功清理并取消旧 ctx，旧 keep-alive 连接读到 `204 No Content` 后 EOF（连接关闭）。
  - 真实 `Start → StopContext → 改端口 Start → StopContext`：旧 ctx 被取消，新 ctx 为新对象且 Err=nil，旧端口关闭，新端口 `/app/` 或 `/sub/` 可达；日志 `WEB_RESTART old_port=... new_port=... fresh_ctx=true old_ctx_canceled=true`、`SUB_RESTART ...`。

### 21.3 APP 启动顺序、回滚、首次启核语义与错误传播

- `APP` 新增 `mu/started/stopping/stopPending` 状态；`mu` 只用于短暂状态迁移，等待 cron/HTTP 时不持有。
- `start()` 顺序改为 **web → sub → cron → core**（原 cron→web→sub）。web 启动失败不再遗留新 cron；sub 失败只回滚本代已起的 web；cron 失败回滚已起的 sub 与 web；回滚用共享 30s `rollbackStarted` 并保留原始错误与清理错误（`errors.Join`）；若回滚本身失败则置 `stopPending=true` 阻断新一代，等待后续 `Stop` 重试清理。Step 中设置读取错误、web/sub/cron/绑定错误都按非 nil 返回；核心启动错误例外见下。
- **首次启动核心错误**：`APP.Start()` 调用内部 `start()`；若 web/sub/cron 已成功而仅 `StartCore` 失败，则 `start()` 记录 `logger.Error(err)` 并保留 `coreErr`，`APP.Start()` 仍返回 `nil`，面板/订阅/cron 继续运行供修复（`started=true` 阻止直接重复 Start）；`APP.RestartApp(ctx)` 则在停旧代后把 `coreErr` 包装成 `restart app: core: ...` 返回主循环。首次错误已写入应用日志缓冲区并在真实子进程测试中可见。
  - 验证（`final-app-targeted-race.log` 与 `green-app-core-log.log`）：真实 `NewApp/Init/Start` + 临时 SQLite + `maintenance=false` + 无效 `config` JSON，`APP.Start()` 返回 nil、panel/sub HTTP 可达、`logger.GetLogs` 含核心解析错误；`RestartApp` 返回 `restart app: core: unexpected end of JSON input` 且 panel/sub 仍可达。
  - 真实信号验证（`tmp/06c2-stop-app/logs/final-main-targeted-race.log`，`go test -race -v -count=1 -shuffle=567 . -run '^(TestMainCron|TestV6B2a|TestV6B2b1)' -timeout 120s`）：`TestMainCronRealPanelCoreStartErrorRetainsPanelAndLock` 以 `container=1` 仅令日志输出到 stderr，真实子进程 `runApp`：初始核心错误可见（`ERROR - unexpected end of JSON input`），panel/sub 可达且 runtime lock 持有；SIGHUP 失败日志 `restart failed: restart app: core: unexpected end of JSON input; runtime retained for next signal retry`，进程存活、panel/sub 保留、锁仍持有；SIGTERM 正常退出、锁释放、端口关闭。`maintenance=true` 真实面板 `TestMainCronRealPanelSIGHUPPortsAndLock` 保持 PASS（fresh connection，reload 13ms，锁持有/释放），旧 `TestV6B2a*`/`TestV6B2b1*` 全部 PASS；`ok . 10.056s`，无 DATA RACE。
- **启动绑定失败回滚验证**（`final-app-targeted-race.log`，`APP_START_ROLLBACK web_failure_no_cron=true sub_failure_web_rolled_back=true retries_succeeded=true`）：占用 web 端口启动失败后探测 `cronJob.Start` 可成功（证明无遗留旧 cron）且 sub 端口关闭，释放端口后重试 Start 成功；占用 sub 端口时 web 先起、sub 失败回滚 web（新 web 端口关闭）且无 cron 遗留，释放后重试成功。测试与现有 `TestAppCronStopAndRestartErrorPaths` 全部通过（`ok app 2.026s`，无 DATA RACE）。

### 21.4 APP.Stop 共享预算、失败上报与可重试半停

- `APP.Stop(ctx)`：
  1. `appBoundedStopContext` 校验 nil/canceled/expired，无 deadline 时加 30s 预算；已有 deadline 原样复用。
  2. 仅短暂置 `stopping`，释放 `mu` 后按 **cron → sub → web → core** 执行：`cronJob.StopAndWait(stopCtx)`，检查预算、`subServer.StopContext(stopCtx)`、`webServer.StopContext(stopCtx)`、`configService.StopCore()`。cron/HTTP 使用同一 `stopCtx`；Core.Stop 无 ctx 参数，不被声称为有界/可取消。
  3. 每阶段失败立即带阶段前缀返回（`stop app: cron/sub server/web server/core: ...`），**不再 logger.Warning 后返回 nil**；`stopPending=true` 阻断任何新 `Start`；调用方（主循环）保留 runtime/offline 锁并等待后续信号。失败的 HTTP/core 保留同一服务引用，下次 Stop 先重试它；已成功停止的阶段（如 cron/sub）幂等跳过。只有全部成功才清 `stopPending/started` 并允许新代。
  4. 任何失败不宣称所有旧服务仍在或已全部停止：超时时 `http.Server.Shutdown` 可能已关闭 listener，但活动 handler 连接仍存在；已通过的阶段已停止。下一次 `Stop` 重试同一旧代。
- 验证（`final-app-targeted-race.log`）：真实 APP + 临时 SQLite + 随机回环端口 + 真实 `/app/api/login` handler 经 `Expect: 100-continue` 确认进入后阻塞读 body，`a.Stop(120ms)` 返回 `DeadlineExceeded`（`error_reported=true`），随后 `a.Start()` 被拒（`start_blocked=true`），旧 web listener 不再接受连接、已完成的 sub 端口关闭，但旧活动连接仍待释放；发送剩余 body 释放后，重试同一 `a.Stop` 成功、旧连接读完响应并关闭，更新 webPort 后 `Start` 成功（新端口可达、旧端口关闭、sub 可用）。日志 `APP_STOP_HTTP_TIMEOUT error_reported=true start_blocked=true old_conn_closed=true old_port=59926 new_port=59932 retry_after_release=true`。
- 现有 `TestAppCronStopAndRestartErrorPaths`（过期/取消 Stop 不停止服务、RestartApp 绑定失败返回错误）与新增用例均 PASS；未改变已有断言。

### 21.5 未测边界与 Core.Stop 错误

- 本轮无数据库/计费/core/cronjob 生产代码变化，未启动私有 PG17，仅临时 SQLite 与随机本机回环端口；未跑整包、容量、前端、Linux/发行构建；`go build ./...` rc=0、`git diff --check` rc=0（`tmp/06c2-stop-app/logs/final-{build,diff-check}.log`）。主循环 runtime/offline 锁仍在信号间持有以排斥离线 restore（旧 `TestV6B2aRealRunAppLifecycleAndCLIRestoreExclusion` PASS）；APP 自身 `mu` 不跨 cron/HTTP 等待持有。
- **Core.Stop 错误**：`APP.Stop` 现在将 `ConfigService.StopCore()` 错误作为 `stop app: core: ...` 返回并置 `stopPending=true`，不标记成功，不启动新代，主循环不释放 runtime 锁，需后续信号重试/离线核对。但 `ConfigService.StopCore`/`core.Core.Stop` 生产代码未改，`StopCore` 仍会清理 apply receipts 且 `Core.Stop` 无上下文/可能已部分停止，无法从 APP 证明旧 core/计费安全；本轮没有安全受控接缝在不改生产代码的情况下注入 Core.Stop 错误，因此该错误路径**未实测**。若生产出现该错误，不得假设旧计费受保护，应走编排协调/离线恢复核对，而不是重试外的新启动或宣称安全。
- 启动回滚失败路径（回滚内 web/sub 超时/错误）仅由代码 `errors.Join` + `stopPending` 阻断，未做受控注入测试；APP 首次核心错误以日志可见且返回 nil，直接调用者需通过日志/后续 RestartApp 得知核心错误；真实 panel/SIGHUP/SIGTERM 已验证，但未覆盖真实阻塞 cron job 与 HTTP 同时超时的组合、未覆盖 `APP.Start` 部分启动失败的跨进程恢复。§20.3 中“Start 中途失败不回滚、Stop 吞错、HTTP 各自 30s”已由本节修复；其余未测边界仍适用。

## 22. 06C2 P1 复核收尾：Core.Stop 未确证错误粘滞、初始化错误传播与隔离清理

### 22.1 起点、写区与原始红灯

- 起点：`8c2d48d19b9ccfeee1d51e2c3cc766c7f41b99c9`（干净工作树，分支 `beacon8/sui100k-accounting`），无新合并/未合其他 SHA。仅改允许文件：`app/app.go`、`app/app_cron_test.go`、`main.go`（仅两条主循环日志中性化）、`main_cron_lifecycle_test.go`、`web/web_stop_test.go`、`sub/sub_stop_test.go` 与本文件。未改 `core/`、`service/`、`cronjob/`、数据库/schema/恢复/消费者/版本/依赖；`tmp/06c2-stop-app/logs` 旧红绿/构建日志全部保留未覆盖。
- 红灯（临时 SQLite+随机回环，仅维护模式/阶段注入，无真实核心/面板 false 预置）：
  - `tmp/06c2-stop-app/logs/red-sticky-init-race.log`（接缝接线后、修复前）：`TestAppCoreStopFailureRemainsStickyAndBlocksRestart` 首次错误未带人工核对语义、`TestAppInitSettingsErrorPropagatesBeforeListeners` 得到 `err=<nil>`。
  - `tmp/06c2-stop-app/logs/red-sticky-init-selfheal-race.log`（调整顺序让红灯直接展示自愈缺口）：旧 `APP.Stop` 首次 core 注入失败后，第二次 Stop 调用模拟“instance 已清空后的空 Stop”返回 nil 并清掉 `stopPending`，红灯 `second Stop self-healed/unexpected err=<nil>, want retained injected error`；`APP.Init` 仍忽略 `GetAllSetting` 错误返回 `err=<nil>`。

### 22.2 Core.Stop 未确证错误在 APP 代内粘滞阻断

- `APP` 新增进程内字段 `coreStopErr error`（不落盘、不清除）。当 `stopCorePhase()` 返回错误时：保留原错误链与阶段，包装为 `stop app: core: old core stop unconfirmed (old core and billing state is not proven safe; manual reconciliation required before retry or restart): %w`，存入 `coreStopErr`，并经既有 `finish(err)` 置 `stopPending=true` 返回同一错误。
- 之后该 APP 实例：
  - `Stop(ctx)` 在任何 ctx 校验/服务调用前读取 `coreStopErr`，非空直接返回**同一个**粘滞错误；不再调用 `StopCore`/`stopCorePhase`，不重试空 Stop，不清 `stopPending`/不把 `started` 复位。
  - `Start()` 在状态检查前检查 `coreStopErr`，返回 `start app: blocked until manual reconciliation: %w`（保留原错误链）；不启动 web/sub/cron/新端口。
  - `RestartApp(ctx)` 先 `Stop` 得到粘滞错误并包装返回，不进入 Start。
  - cron/sub/web 阶段的可重试错误不设置 `coreStopErr`，仍按既有逻辑保留 `stopPending` 后成功重试可重启；`TestAppStopHTTPTimeout...` 首次 HTTP 超时后显式断言 `coreStopErr == nil`，重试 Stop 成功并重启到新端口。
- 最小实例级失败接缝：`APP` 三个 unexported 实例字段 `settingsLoadHook`、`coreStartHook`、`coreStopHook` 仅同包测试在单个实例上设置，生产恒为 nil，不导出、不读取配置/环境，不修改任何生产维护开关或 service/core 代码。`coreStopHook` 测试首次返回注入错误、若被二次调用则返回 nil（精确模拟 `Core.Stop` 先清 instance 再 Close 失败后第二次空 Stop 返回 nil 的行为），日志明确标注 `simulated_failure_not_real_close=true`，并非真实上游 `Core.Stop`/`Close` 故障复现。
- 验证（`final-p2-app-race.log`，`TestAppCoreStopFailureRemainsStickyAndBlocksRestart` PASS，`maintenance=true`，核心未启动）：
  - `stopCalls=1`（尽管钩子第二次会返回 nil，APP 未再调用）；`firstErr`/`secondErr` 文本相同、均 `errors.Is(err, injected)` 且带 `core`/`manual reconciliation`/`old core and billing state is not proven safe`；`Start`/`RestartApp` 均被阻断且保留原错误链。
  - 第一次 Stop 后 web/sub 端口均已关闭、真实 core `IsRunning()==false`；后续 Start/RestartApp 后端口仍关闭；直接探测 `a.cronJob.Start` 可成功（证明无遗留 cron），随即停止探测 cron。没有新端口或新 cron。
  - 自定义 cleanup：接受预期粘滞错误后再次核实 web/sub 无监听、真实 core 未运行才关闭临时 SQLite；否则 `t.Errorf` 且不关库。
- 主循环与日志：`main.go` 两条失败日志改为 `restart failed: %v; runtime lock retained` / `stop failed: %v; runtime lock retained`，不再建议“next signal retry”；保留 `restart failed`/`stop failed` 与运行锁持有/释放契约，既有 `TestMainCronSignalFailuresRetryAndKeepRuntimeLock` PASS（日志可见中性措辞）。
- 未改 `core.Core.Stop`/`ConfigService.StopCore`：上游 `instance=nil` 后 Close 错误及 apply receipt 清理行为仍在原生产代码；APP 只保证自身不再把第二次空 Stop 当成功、不启动新代、主循环不释放运行锁。真实 Close 失败路径未被复现，若生产遇此错误仍应人工/离线核对，不能据本单宣称旧计费已安全。

### 22.3 APP.Init 设置读取错误传播

- `app.Init` 改为调用 `loadSettingsForInit()` 并检查返回：错误包装为 `init app: settings: %w` 立即返回，发生在 `EnsureSubscriptionShortCodes`、`core`、`NewCronJob`/`NewServer`/配置服务创建与任何监听之前。
- 新增 `TestAppInitSettingsErrorPropagatesBeforeListeners`（临时 SQLite、`settingsLoadHook` 注入失败，不启监听）：`errors.Is(err, injected)` 成立、loader 调用 1 次、`core/cronJob/webServer/subServer` 均仍为 nil、后续 `Start` 返回错误；红→绿日志见 22.1 与 `final-p2-app-race.log`。

### 22.4 隔离纠正：消除 maintenance=false 与真实面板违规启动

- 已从本轮写区测试中消除所有 `maintenance=false` 预置：`appCronSeedSettings` 与 `mainCronSeedRealPanelWith` 均硬编码 `maintenance=true` 并在启动前断言 `maintenance==true`、`webListen/subListen=="127.0.0.1"`、两个不同随机回环端口；真实主循环面板仅 `TestMainCronRealPanelSIGHUPPortsAndLock`，PASS（`REAL_PANEL_PRECHECK maintenance=true ... distinct_ports=true`，SIGHUP fresh connection reload 12ms、锁持有、SIGTERM 退出释放锁关闭端口）。
- §21 中两项使用 `maintenance=false` 启动完整 APP/面板的测试结果**撤回，不计入正式验收**（对应原日志文件保留作历史）；相关违规测试/夹具已移除。
  - `TestAppCoreStartFailureKeepsPanelAndRestartReportsError` 重写为 `maintenance=true` + 私有 `startCorePhase`（实际包含 maintenance 判断与 `StartCore` 调用）的实例级 `coreStartHook` 注入：测试只替换该阶段返回注入错误，不启动真实核心，并断言 `a.GetCore().IsRunning()==false`、阶段调用次数；初始 `APP.Start()` 返回 nil 后真实 HTTP `/app/`、`/sub/` 可达，且以默认 `admin/admin` 实际 POST `/app/api/login` 得到 `success=true` 与 `s-ui` 会话 cookie（初始可登录）；错误写入应用日志可见；`RestartApp` 返回包裹注入 sentinel 的 `restart app: core: ...`，面板/订阅与新登录仍可用。
  - 原 main 真实面板 core 启动错误子进程测试及 `mainCronSeedRealPanelCoreError` 夹具已删除（不再以 false 启面板）；main 层错误传播与运行锁仅由既有运行生命周期测试替身 `TestMainCronSignalFailuresRetryAndKeepRuntimeLock` 证明，明确它不是完整面板，不宣称真实面板核心错误重启路径。

### 22.5 失败清理：幂等释放、先收齐再关库与有界等待

- `web/web_stop_test.go`、`sub/sub_stop_test.go` 阻塞 handler 测试：`release` 用 `sync.Once` 包装为幂等 `releaseHandler`；`t.Cleanup` 总是先释放 handler、关闭客户端连接、用 2s 有界 `StopContext` 排空/失败时关闭 listener，再等待 `Serve` goroutine 的 `serveDone`（2s 上界）并对清理错误 `t.Errorf`；提前 `t.Fatal` 不再遗留阻塞 handler/Serve goroutine。
- `app/app_cron_test.go`：
  - 阻塞登录请求使用 `appBlockedLogin`：`t.Cleanup` 幂等关闭连接（在 APP cleanup 之前运行，LIFO），释放/读响应使用 `sync.Once`；HTTP 超时测试改为同步 `a.Stop(shortCtx)`，移除 goroutine/`stopDone`/超时兜底分支，不再有 release 前 `Fatal` 或无限等待 stopDone。
  - `appCronInitSeeded` 清理改为 3s 有界 `APP.Stop`：失败时 `t.Errorf` 报告且**不关闭 SQLite**（避免在服务可能仍活动时关库）；仅在 Stop 成功后才关库。
  - 粘滞 Core.Stop 测试使用专用 cleanup（见 22.2），证明无监听、真实 core 未运行后才关库。
- 同步 Stop 优先：APP/web/sub 正常与超时测试均直接同步调用，不再用无必要 goroutine；真实信号测试沿用既有子进程/流式输出与有界等待，不新增全局阻塞状态。

### 22.6 正式验证结果与边界

- 受影响定向（`umask 077`；临时 SQLite + 随机 127.0.0.1 回环端口；无 PG17、无现场/2095/真实凭据/其他树）：
  - `go test -race -v -count=1 -shuffle=571 ./app -run '^TestApp' -timeout 90s` → **6 个顶层测试全部 PASS**，`ok github.com/alireza0/s-ui/app 3.522s`，无 DATA RACE（`tmp/06c2-stop-app/logs/final-p2-app-race.log`）。
  - `go test -race -v -count=1 -shuffle=571 ./web ./sub -run '^TestServer' -timeout 60s` → web 2/2 PASS `ok 1.758s`、sub 2/2 PASS `ok 2.272s`，无 DATA RACE（`final-p2-web-sub-race.log`）。
  - `go test -race -v -count=1 -shuffle=571 . -run '^(TestMainCron|TestV6B2a|TestV6B2b1)' -timeout 120s` → 全部 PASS，`ok github.com/alireza0/s-ui 8.846s`，无 DATA RACE（`final-p2-main-race.log`）；真实维护面板 SIGHUP/SIGTERM、运行锁、旧 restore exclusion/pending intent 断言保持。
  - `go build ./...` rc=0（仅既有 macOS ld duplicate libraries warning）、`git diff --check` rc=0（`final-p2-build.log`、`final-p2-diff-check.log`）。
- 边界：
  - Core.Stop 真实 `instance.Close()` 故障未在本机复现（无安全受控生产接缝且不改 core/service）；`coreStopHook` 仅实例级模拟首错后空 Stop nil。APP 粘滞状态仅进程内本代有效，进程退出/重启后不保留；生产遇到该错误需人工或离线核对 core/计费状态，`ConfigService.StopCore` 原生产行为（含 apply receipts 清理）未改，不宣称旧计费受保护。
  - 核心启动错误验证是私有阶段替换，不解析真实无效 config JSON、不调用真实 `StartCore`；真实核心启动成功/失败解析路径未在本轮跑。初始可登录是维护模式下真实 HTTP 登录（默认 admin/admin、临时 SQLite），非生产凭据。
  - main 核心错误传播仅由运行时生命周期替身测试覆盖，非完整面板；真实面板只验证维护模式 SIGHUP 新连接/锁与 SIGTERM 释放。未测试真实运行中 cron job 与 HTTP 同时超时、APP 启动回滚失败注入、跨进程粘滞状态恢复。
  - 未跑整包/容量/前端/Linux 发行；`docs/100k-accounting.md` §21 中两项 maintenance=false 结果由本节撤回，旧日志保留。

## 23. 06C2 P1 最小收尾：Stop 认领与粘滞 Core.Stop 失败的同一临界区

### 23.1 起点、窄竞态与最小改动

- 起点：`dbebdb14bc9cf99e83d0ca107c7c91e1a1032bd7`（干净工作树，分支 `beacon8/sui100k-accounting`），无新合并/未合其他 SHA。仅改允许文件：`app/app.go`（仅 `Stop` 开头的认领逻辑）、`app/app_cron_test.go`（仅新增一个有界确定性回归及其清理）与本文件；未改 `Start`/`RestartApp`/初始化/`main`/web/sub/`core`/`service`/`cronjob`/hook/生产计费/数据库/依赖/版本。
- 复查指出的 TOCTOU：旧 `APP.Stop` 先在 `mu` 下读 `coreStopErr` 后解锁，再调用 `appBoundedStopContext`，最后再次加 `mu` 检查 `stopping` 并置位。若调用 A 读到 nil 后暂停，调用 B 可完成 core 失败、置粘滞 `coreStopErr` 并 `finish(sticky)` 解锁；A 随后第二次加锁看到 `stopping==false` 再次认领，走一遍已停服务并调用模拟“空 Stop 返回 nil”的 core 阶段，`finish(nil)` 清掉 `stopPending`/返回 nil，可能让后续 SIGHUP/SIGTERM 误判。主循环信号分派是串行的，因此不声称该交错已在生产线上发生；本单修复的是 APP 实例内的并发 Stop 认领窗口。
- 最小修复：将“读粘滞错误 → 判 `stopping` → 认领 `stopping=true`”合并进同一个 `mu` 临界区，顺序固定：
  1. `coreStopErr != nil` 优先返回已保存的原错误（即使同时 `stopping` 为 true、后续传入取消/过期 ctx 也不覆盖）；
  2. 否则 `stopping` 为 true 返回 `stop app: stop already in progress`；
  3. 否则置 `stopping=true` 后释放锁。
  随后才在锁外调用 `appBoundedStopContext(ctx)`；若 ctx 为 nil/已取消/已过期，则在独立短临界区将本次认领的 `stopping=false` 后返回 context 错误，保证不遗留 stopping。任何阶段都不持 `mu` 等待 cron/HTTP/core 作业或排空。core 失败仍写入同一粘滞 `coreStopErr` 并保留原错误链/阶段；不再需要的早期 sticky 预读与第二次加锁检查已删除。

### 23.2 确定性红灯与收齐后的绿证

- 确定性场景：新增测试类型 `appStopDeadlineBarrierContext` 实现 `context.Context`，其 `Deadline()` 首次调用关闭 `entered` 并阻塞在 `release` 通道，`Err()==nil`；`Done()` 为 nil。新增唯一回归 `TestAppStopDelayedContextCannotBypassCoreStopFailure`（临时 SQLite、随机 127.0.0.1 web/sub 端口、`maintenance=true` 核实、真实 core 未启动、`coreStopHook` 仍为既有私有实例阶段接缝：第一次返回注入错误、第二次返回 nil 模拟空 Stop）。
  1. `a.Stop(barrierCtx)` 在 goroutine 中运行；测试有界等待 `entered`，确认调用停在 `appBoundedStopContext` 的 `Deadline` 屏障。
  2. 此时同步调用第二次 `a.Stop(正常 3s ctx)`；随后释放 `release`，有界等待延迟调用返回。
  3. 断言最终粘滞失败不能被任何延迟/空 Stop 覆盖：延迟调用必须返回包裹注入 sentinel 的错误（`errors.Is` 成立、带 `core`/`manual reconciliation`），第二次并发调用必须是 `stop already in progress`；`coreStopHook` 只调用 1 次；之后传过期 ctx 的 `Stop` 仍返回原粘滞错误（不返回 DeadlineExceeded/不覆盖）；再之后的延迟 `Stop` 仍返回同一粘滞错误文本；`Start`/`RestartApp` 均被阻断且包裹注入 sentinel/带人工核对语义；web/sub 端口保持关闭、无新监听，直接探测 `cronJob.Start` 可成功（无遗留 cron）并立即停止探测任务。
- 原始红灯（`tmp/06c2-stop-app/logs/red-stop-claim-race.log`，修复前 `dbebdb1` 执行 `go test -race -v -count=1 ./app -run '^TestAppStopDelayedContextCannotBypassCoreStopFailure$'`）：`delayed Stop err=<nil>`；并发 Stop 报注入 core 失败；`stop_calls=2`。直接复现延迟调用绕过已发生失败并返回 nil 的旧行为。
- 修复后绿证（`tmp/06c2-stop-app/logs/green-stop-claim-race.log` 与 `final-p3-app-race.log`）：延迟调用在 context 屏障前已认领 `stopping`，并发 Stop 被以 `stop app: stop already in progress` 拒绝且不调用 core；释放后延迟调用成为唯一 core 阶段调用者并产生注入粘滞错误，`stop_calls=1`，后续延迟/过期 ctx 调用保持同一错误，Start/Restart 阻断，端口关闭且无新 cron。日志 `APP_STOP_CLAIM_RACE delayed_stop_err_preserves_injected=true concurrent_err="stop app: stop already in progress" stop_calls=1 later_delayed_stop_preserved=true start_blocked=true restart_blocked=true no_new_listeners=true no_new_cron=true`。
- 回归清理：`release` 用 `sync.Once` 幂等释放；cleanup 总是释放屏障、3s 有界等待延迟 goroutine 收齐（`aDone` 缓冲通道），再核实 web/sub 无监听且真实 core 未运行时才关闭临时 SQLite；若 goroutine 未收齐或仍有监听/运行 core 则 `t.Errorf` 并禁止关库。不遗留阻塞 goroutine/全局状态。未收齐时禁止清理全局/关库的既有 web/sub/APP 清理约束保持。
- 其他逻辑保持：既有 `TestAppCronStopAndRestartErrorPaths` 继续验证过期/取消 ctx 后 `stopping` 复位且后续 Restart 可用；HTTP 超时可重试后重启、粘滞失败 `stop_calls=1`、维护模式阶段注入登录/错误可见均保持 PASS。

### 23.3 正式验证结果与未证边界

- 受影响定向（`umask 077`；临时 SQLite + 随机 127.0.0.1 回环；无 PG17/现场/2095/真实凭据/其他树/新智能体）：
  - `go test -race -v -count=1 -shuffle=574 ./app -run '^TestApp' -timeout 90s` → **7 个顶层测试全 PASS**，`ok github.com/alireza0/s-ui/app 3.666s`，无 DATA RACE（`tmp/06c2-stop-app/logs/final-p3-app-race.log`）。
  - `go test -race -v -count=1 -shuffle=574 . -run '^(TestMainCron|TestV6B2a|TestV6B2b1)' -timeout 120s` → 全部 PASS，`ok github.com/alireza0/s-ui 8.895s`，无 DATA RACE（`final-p3-main-race.log`）；真实维护面板仍先核实 `maintenance=true`/127.0.0.1/不同随机端口，SIGHUP fresh connection/reload 12ms/运行锁、SIGTERM 释放锁关闭端口，运行锁替身日志中性 `runtime lock retained`。
  - `go build ./...` rc=0（既有 ld warning）、`git diff --check` rc=0（`final-p3-build.log`、`final-p3-diff-check.log`）。旧日志全部保留。
- 边界与未证：
  - 主循环分派本身串行，本单未重新声称线上曾发生该并发交错；测试证明 APP 在并发调用时同一 `mu` 认领与粘滞错误优先级正确。
  - 屏障测试使用私有 `coreStopHook` 阶段注入（生产 nil、非导出、无配置/环境绕过）；注入的是“首次错误、二次空 Stop nil”的阶段行为，不是上游真实 `Core.Stop`/`instance.Close` 故障；真实 core 未启动（`maintenance=true`），未验证真实 core Close 故障、真实运行中 cron 作业与 HTTP 同时停止或跨进程恢复。
  - 粘滞错误仍是 APP 实例进程内本代状态；进程重启/新 APP 不保留，原 `ConfigService.StopCore` 清理 receipts 等生产行为未改，仍不能据此宣称旧计费受保护，生产遇核心停止未确证错误需人工/离线核对。
  - 仅跑 APP 与主包相关定向；未跑整包、web/sub 本轮未改未重跑、容量、前端、Linux 发行构建。

## 24. 06C2 测试隔离收尾：Stop 认领回归子进程化与同步嵌套屏障

### 24.1 起点与只改测试范围

- 起点：`3c812b67c62970efcb09ae08822f6a0423719f22`（干净工作树，分支 `beacon8/sui100k-accounting`），无合并、无生产改动；仅改 `app/app_cron_test.go`（仅 Stop 回归夹具）与本文件。未改 `app/app.go` 等生产代码、未改 main/web/sub/core/service/cronjob/scripts/依赖/版本。旧红日志 `tmp/06c2-stop-app/logs/red-stop-claim-race.log` 保持原样（修复前 `stop_calls=2` 对照），本单按要求未重跑旧生产；§23 中关于该测试使用 goroutine/释放通道的描述由本节替代，旧日志与记录保留。
- 问题：原 `TestAppStopDelayedContextCannotBypassCoreStopFailure` 在当前进程内启动 goroutine、且在 `Start` 与两次 `appCronWaitHTTP` 之后才注册 cleanup；若 goroutine 未收齐，cleanup 仅 `t.Errorf` 并跳过关库，测试函数返回后 Go 仍继续运行本进程后续测试，可能接触已变化的全局 DB/`corePtr`/logger，无法证明无残留执行者。

### 24.2 同一个测试名 + 专有环境标志的子进程隔离

- 仍只有一个 `TestAppStopDelayedContextCannotBypassCoreStopFailure`（不新增空 PASS helper）：
  - 父进程分支（`SUI_APP_STOP_CLAIM_CHILD` 为空）：创建 `0700` 临时目录并设为子进程 `TMPDIR`（子进程 SQLite/`t.TempDir` 都落在其下，父进程清理可回收，即使子进程被强杀），过滤继承的 `SUI_*`/`TMPDIR` 后注入 `SUI_APP_STOP_CLAIM_CHILD=1`、临时 `SUI_DB_*`；用 `exec.CommandContext` 以 **20s 硬超时**启动同一已带 `-race` 测试二进制，只跑 `-test.run=^TestAppStopDelayedContextCannotBypassCoreStopFailure$ -test.v=true -test.count=1`（同 race 子进程，避免失败污染父进程全局状态）。父进程读取合并输出，检查：超时上下文未触发（若触发由 `CommandContext` 杀子进程并失败）、子进程正常退出（`err==nil`）、输出包含子进程末尾打印的完整业务成功 marker（含 `concurrent_err="stop app: stop already in progress"`、`stop_calls=1`、延迟调用保错/Start/Restart 阻断/无新监听/无新 cron）；父进程不初始化 APP/DB、不等待真实 HTTP 服务、不触碰全局 logger/DB/corePtr。成功日志 `APP_STOP_CLAIM_PARENT_CHILD isolated=true business_marker=true exit_success=true hard_timeout_ms=20000`。
  - 子进程分支（同一测试函数内按环境标志进入）：沿用原夹具预置 `maintenance=true`、核实 web/sub 为两个不同随机 `127.0.0.1` 端口、真实 core 未启动、临时 SQLite 隔离与既有私有 `coreStopHook` 首次注入失败/二次 nil 模拟空 Stop（生产 nil、非导出、无配置/环境绕过）。
- 先注册 cleanup 再 `Start`/等 HTTP：子进程在 `Init`/设置钩子后、`a.Start()` 与两次 `appCronWaitHTTP` 之前注册 cleanup；正常或提前失败（`t.Fatal`）都会执行：
  1. 以 3s 有界 `a.Stop(ctx)` 停止自有服务，期望得到仍包裹注入 sentinel 的预期粘滞错误（首次 core 阶段失败可预期，绝不能通过 nil/二次空 Stop 洗白；因 APP 粘滞，停止 `stopCalls` 仍只允许 1）；
  2. 核实 `stopCalls==1`、web/sub 端口无监听、真实 core 未运行；
  3. 确认后再关闭本子进程 SQLite（检查 close 错误）；
  4. 任一步不满足（含 stop 返回 nil/非预期错误、挂起超过 3s、端口仍开、core 运行、关库失败），打印 `APP_STOP_CLAIM_CHILD_CLEANUP_FAILED ...` 到 stderr 并直接 `os.Exit(91)`，**不继续执行剩余测试/全局 Cleanup**，也不关库；父进程据非零退出与缺失/不完整业务输入判失败。子进程正常路径由测试框架在测试体结束后运行 cleanup，清理成功后才正常退出 0。
- 同步嵌套屏障消除额外的 Stop goroutine/自造 join：`appStopDeadlineBarrierContext` 的 `Deadline()` 首次进入时同步调用 `onFirstDeadline`，在其中用独立 3s ctx 调用第二次 `a.Stop`，随后返回无 deadline。新修复代码下延迟调用的第一次 `Stop` 已在同一 `mu` 临界区认领 `stopping`，嵌套的第二次 `Stop` 立即返回 `stop app: stop already in progress`（不触发 core 阶段），随后原 `Stop` 触发唯一一次注入失败、置粘滞错误；因此无需 goroutine、`entered`/`release` 通道或等待 join。若在旧生产上运行同一嵌套路径，则外层先读到 nil 暂停、嵌套内层完成失败、外层恢复后再次空 Stop 返回 nil 且 `stop_calls=2`，与保留的旧红日志 `red-stop-claim-race.log` 对应（本单按要求未重跑旧生产）。原有断言全部保留：外层错误包裹注入 sentinel 且带 `core`/`manual reconciliation`、内层必须 `already in progress`、`stopCalls==1`、过期 ctx 的 `Stop` 仍返回原粘滞错误（优先原错误不覆盖）、之后延迟 `Stop` 仍返回同一错误文本、`Start`/`RestartApp` 均被阻断且保留错误链/人工核对语义、端口关闭、`cronJob.Start` 探测可启动后停止（无新 cron）。

### 24.3 单次验证与边界

- 本单按要求只执行一次定向测试，未重复主包/整包/build 或其他模块：
  - `umask 077; go test -race -count=1 -v ./app -run '^TestApp' -timeout 90s` → **7 个顶层测试全 PASS**，`ok github.com/alireza0/s-ui/app 4.716s`，无 DATA RACE（`tmp/06c2-stop-app/logs/final-p4-app-subprocess.log`）。其中新回归的父进程行 `APP_STOP_CLAIM_PARENT_CHILD isolated=true business_marker=true exit_success=true hard_timeout_ms=20000`，证明子进程真实业务 marker、正常退出与硬超时配置；旧红日志保留未改。
- 边界：本单只收尾测试隔离，不改生产 `Stop` 修复或任何 hook/断言语义；测试仍用维护模式 + 私有阶段注入，不启动真实核心、不验证真实上游 `Core.Stop`/`Close` 故障；子进程硬超时杀死路径仅由 `exec.CommandContext` 机制保证，未人为制造超时（避免增加测试/等待）；若子进程 cleanup 无法收齐，其 `os.Exit(91)` 会跳过本进程后续 Cleanup，父进程临时目录最终仍由父 cleanup 回收；未运行主包/web/sub/整包/容量/前端/Linux 构建或生产环境/2095/真实凭据。

## 25. 07B 历史图表读取有界：GetStats 数据库端整数聚合

### 25.1 起点、写区与现有调用核对

- 起点：`b65207d2c44f7a1d3d12d875f4defbae38078fab`（干净工作树，分支 `beacon8/sui100k-accounting`），无合并/无其他 SHA。仅改允许文件：`service/stats.go`（仅 `GetStats` 及其紧邻聚合 helpers；删除无用的旧生产 `downsampleStats`）、新增 `service/stats_window_test.go`、本文件。未改 API/前端/模型/schema/索引/清理/保留设置/计费写入/其他模块/旧测试/依赖/版本。
- API/UI 调用核对：`api/apiService.go` 的 `/api/stats` 读取 `resource/tag/limit/start/end` 并原样 JSON 返回 `GetStats` 的 `any`；`frontend/src/layouts/modals/Stats.vue` 使用 `stats` 稀疏 map（键为桶索引、值为 `[upload, download]`）、`startTime`、`bucketSpan`、`numBuckets`，缺桶保留空点，总上行/下行由桶求和。返回 JSON 结构严格保持 `map[string]any{"stats": map[int64][]int64, "startTime": int64, "bucketSpan": int64, "numBuckets": int}`；旧 API 输入解析行为未改。

### 25.2 原始测量与最小原红（修改生产前）

- 私有双库环境：`umask 077`；临时 SQLite 位于临时目录；私有 PostgreSQL 17.10 UTF8/C 集群位于 ignored `tmp/07b-pg17`，**仅 Unix socket、`listen_addresses=''` 禁 TCP**，默认 `fsync=on` 等持久性全开，未改 schema/索引/数据清理，测试后已 `pg_ctl stop`。临时 SQLite/回环端口；无现场/2095/真实凭据/其他树/新智能体/主分支/发布。未记录或泄漏任何 DSN/SQL 到失败错误（测试只记录行数/资源/输出，错误断言检查无 SQL/DSN 标记）。
- 数据：5000 条 `stats` 明细（`resource=user, tag=measure`，3600 秒范围，桶秒 10，覆盖 360 桶；插入后 `GetStats` 自定义范围一次）。原生产 `GetStats` 先扫描全部区间行再 Go 压桶，用临时替换的 GORM logger 记录实际 stats 查询行数与查询数（不改生产）。
- 原红日志 `tmp/07b-logs/red-measure.log`（修复前 `go test -race -count=1 -v ./service -run '^TestStatsWindowRowBoundMeasurementDualBackend$'`，SQLite+PostgreSQL 两子项均 FAIL）：
  - SQLite：`rows_inserted=5000 stats_queries=1 total_queries=2 stats_rows_returned=5000 num_buckets=360 buckets_present=360 output_json_bytes=6719 alloc_bytes=2862616 duration_ms=59.207 total_up=149997000 total_down=82715500`；断言 `stats DB returned 5000 rows to application, want bounded <= numBuckets 360` 红。
  - PostgreSQL：`rows_inserted=5000 stats_queries=1 total_queries=2 stats_rows_returned=5000 num_buckets=360 buckets_present=360 output_json_bytes=6719 alloc_bytes=3072624 duration_ms=60.133 total_up=149997000 total_down=82715500`；同一边界断言红。
  - 证明旧路径 SQL 向应用返回全部明细行（与本机时间/内存随行数线性），但 bucket 输出仅 360 桶、JSON 6719 字节；原红保留未覆盖。

### 25.3 生产实现：单条整数聚合 SQL 与严格拒绝

- `service/stats.go` 保留旧范围分支（`start>0 && end>start` 用自定义 `[start,end]`，否则 `now - limit*3600..now`）、`endpoint` 合并 `inbound+outbound`、`true` 上行/`false` 下行、严格 `date_time > startTime AND date_time <= endTime`、`bucketSeconds<1` 归一、`numBuckets=min(360,max(1,floor(window/bucketSeconds)))`、`bucketSpan=floor(window/numBuckets)` 且为 0 时钳为 1；用 `checkedMul/checkedSub` 检测 limit 小时跨度、时间窗与阈值乘法溢出，溢出直接返回 `traffic stats range overflow`，不截断/不回绕。
- 新增 `statsWindowAggregateSQL(resourceCount)`：**单条参数化 SQL**（仅 1 次 stats 查询 + 既有 1 次 settings 读取，不按桶发 SQL）：
  - 内层按 resource 占位符（单资源 `?`，endpoint 两个 `?`）+ tag + 严格时间范围过滤，`CASE WHEN date_time - ? >= ? THEN ? ELSE (date_time - ?) / ? END` 计算桶（整数除法；`threshold=numBuckets*bucketSpan`，到期/末尾行钳到 `numBuckets-1`；与旧 Go `(date_time-start)/bucketSpan` 截断并在末尾钳位等价；过滤保证非负且时间差在安全窗口内，SQLite 不把大整数差转浮点）。
  - `GROUP BY bucket` 后条件 `SUM(CASE WHEN direction THEN traffic ELSE 0 END)` / `SUM(CASE WHEN NOT direction THEN traffic ELSE 0 END)` 一次返回每桶一行；`invalid_rows = SUM(CASE WHEN direction IS NULL OR traffic IS NULL THEN 1 ELSE 0 END)` 检测不可解析 NULL；结果至多 `numBuckets ≤ 360` 行，不把全量明细搬回 Go。
  - SQL 对 `resource/tag/start/threshold/maxBucket/span/end` 全部参数绑定；无字符串拼接用户输入；未改 schema/索引/清理/历史数据。
- 严格整数与错误：`statsWindowExactInt` 仅接受 SQLite 返回的 `int64` 或 PostgreSQL `SUM(bigint)` 返回的精确整数文本/字节（`strconv.ParseInt(base10,64)`），拒绝浮点/未知类型/语法错误/超出 int64；不使用浮点合计（PostgreSQL SQLite 溢出均返回错误）。`statsWindowReadError` 仅输出固定安全文案（如 `traffic stats aggregate overflow`、`traffic stats query failed`、`invalid traffic stats aggregate result`、`unable to read traffic stats bucket setting`）并通过 `Unwrap` 保留原 cause，错误文本不含 SQL/DSN；settings 读取错误不再被吞（旧为忽略错误后按 0 归一）；结果行数超过 `numBuckets`、重复桶、桶越界、NULL 行或字段空均拒绝。`db == nil` 也返回安全错误而非 panic。
- 删除生产 `StatsService.downsampleStats`，旧压桶算法只在测试文件 `stats_window_test.go` 中作为 `statsWindowLegacyDownsample` 对照保留，不留下无用生产重复逻辑。

### 25.4 双库对照测试与实测（最终一次性定向命令）

- 测试文件 `service/stats_window_test.go` 复用既有双库夹具 `forEachBackend`（SQLite 临时库 + 私有 PG17、每轮随机测试数据库并在 cleanup drop），用旧 SQL+旧 `downsampleStats` 复制为参考 `statsWindowLegacyReference`，同时比较 `reflect.DeepEqual` 与 JSON 字节（保证输出结构和类型）、逐桶与上下行总量；所有用例双库均 PASS：
  - 边界 start=1000,end=1100 严格排除 start、包含并钳紧 end；窗口不可整除 `bucketSeconds=7`（14 桶 span7），桶 0={5,7}、1={11,0}、2={0,13}、13={17,0}，总量 33/20；重复读取结果完全一致。
  - 窄窗 1 秒（`bucketSeconds=60`, numBuckets=1 span1）只含 end 行且同秒双向 [9,3]；空 tag 空 stats；无关 tag/resource 被排除。
  - 同秒不同方向、乱序插入、同名不同资源、`endpoint` 合并 inbound+outbound（endpoint 总量 180/120，user 同 tag 仅 70/0）。
  - >2^53：`start=1<<53`，`DateTime` 与 `Traffic` 均 >2^53，桶 0 精确 `[18014398509481990 9007199254740999]`、桶 59 `[9007199254741001 0]`；与旧算法一致，无 float 舍入。
  - 极端 `date_time=MinInt64/MaxInt64` 行被严格范围过滤，未导致窗口算术溢出；有效行匹配旧算法。
  - 默认落回窗口（limit=1 小时）按返回 `startTime/endTime` 对照旧算法（总量 28/13），limit=0 空 stats、1 桶；其余 default/limit 元数据一致。
  - 聚合溢出：同桶同向 `MaxInt64 + 1` 双库均返回 `traffic stats aggregate overflow` 且 result=nil；limit 极大小时跨度溢出返回 `traffic stats range overflow`。
  - 错误：把 `statsBucketSeconds` 设为非法文本双库均返回 `unable to read traffic stats bucket setting`；drop 表后返回 `traffic stats query failed`；断言错误文本不含 `select ` / ` from ` / `postgres://` / `sslmode=` / `host=` 且不吞错（result=nil）。
- 最终唯一正式命令（`umask 077`，前述私有 PG17 Unix socket 环境；未再跑主包/整包/build/web/sub）：
  `go test -race -count=1 -v ./service -run '^TestStatsWindow' -timeout 180s` → 4 个顶层测试各含 sqlite/postgres 子项（共 8 子项）全部 PASS，`ok github.com/alireza0/s-ui/service 2.400s`，无 DATA RACE（`tmp/07b-logs/final-green.log`）。
- 最终实测（同 5000 行、360 桶、同 totals/JSON）：
  - SQLite：`stats_queries=1 total_queries=2 stats_rows_returned=360 num_buckets=360 buckets_present=360 output_json_bytes=6719 alloc_bytes=777432 duration_ms=4.870 total_up=149997000 total_down=82715500`；窄窗 `stats_queries=1 total_queries=2 stats_rows_returned=1 num_buckets=1`。
  - PostgreSQL：`stats_queries=1 total_queries=2 stats_rows_returned=360 num_buckets=360 buckets_present=360 output_json_bytes=6719 alloc_bytes=934008 duration_ms=5.010 total_up=149997000 total_down=82715500`；窄窗 `stats_queries=1 total_queries=2 stats_rows_returned=1 num_buckets=1`。
  - 对比原红：网络/应用接收行数 5000→360（仅桶数上界），查询数不变（stats 查询始终 1，总查询 settings+stats 最多 2，与桶数无关），本机示例耗时约 59→4.9ms（SQLite）/60→5.0ms（PG）、`TotalAlloc` 约 2.86→0.78MB / 3.07→0.93MB；输出 JSON 字节与 totals 完全一致。样本为单次本机 5000 行测量，不是 P99/容量保证。
- 执行计划（测试内对同一参数化聚合 SQL 执行 EXPLAIN，仅报告不改 schema/索引）：
  - SQLite：`SEARCH stats USING INDEX idx_stats_bucket (resource=? AND tag=? AND date_time>? AND date_time<?) | USE TEMP B-TREE FOR GROUP BY`。
  - PostgreSQL：`Index Scan using idx_stats_bucket on stats`（`Index Cond: resource=... AND tag=... AND date_time>... AND date_time<=...`）+ `Sort` + `GroupAggregate`（小数据成本估计下；未改/未添加索引）。
  - **扫描成本与网络返回有界区别**：DB 仍需通过现有索引读取时间范围内全部匹配明细行并在数据库内排序/分组（扫描成本随匹配行数增长，未做 schema 预聚合/保留期清理）；改变的是不再把全部明细行返回应用/在 Go 端扫描和累加，应用接收行数严格 ≤ `numBuckets`（≤360），每桶聚合精度与输出不变。未做 5/10 万矩阵；大表下 PostgreSQL 计划器可能选择不同计划（如 HashAggregate/Bitmap），本报告只记录本样例实际计划。

### 25.5 兼容边界与未覆盖

- 本单只优化历史图表读路径：不改计费写入/旧 `SaveStats`/结算/清理/保留设置/迁移/模型/其他模块/旧测试；旧 `stats` 表和现有历史数据保持；未运行整包或旧 `TestServiceQueriesOnBothBackends`（仅有针对性地一次运行本单新增测试），旧测试文件未改。
- `GetStats` 合法旧输入（正/零 limit、自定义 start/end、endpoint、窄窗/不可整除、空集、缺桶、大整数、重跑）保持元数据与值；负 limit 等非图表常规输入仍沿用旧窗口/空结果语义（溢出除外）；settings 读取失败从“忽略后按 1 秒”改为明确报错（满足不吞错/拒绝非法设置）。API 层对查询字符串的旧解析（如非法 limit 回退 100、start/end 忽略 parse error）未在允许写区内改动。
- 未测试：NULL direction/traffic 明确非法行用例虽有 SQL 检测与拒绝但未单独构造测试；极端超大时间窗/大量匹配行下真实查询超时；SQLite 锁竞争与 PG 故障切换；分页/多消费者；前端真实浏览器渲染；未改索引/schema所以未承诺 O(桶) 数据库扫描；PG17 私有集群已停止，日志位于 ignored `tmp/07b-logs`。

## 26. 07B 边界补强：SQLite 动态类型守卫、错误分类收敛与 32 位边界

### 26.1 起点与原红

- 起点：`c5e36cb04dd2b6c1886957d1b443647f2f0771cc`（干净工作树，分支 `beacon8/sui100k-accounting`），无合并/其他 SHA。沿用 07B 独占写区：仅改 `service/stats.go`（GetStats 紧邻 SQL/错误 helpers）、`service/stats_window_test.go`、本文件；未改 schema/索引/清理/保留设置/其他模块/旧测试/依赖。原 07B 测量日志 `tmp/07b-logs/red-measure.log`、`final-green.log` 保留未覆盖。
- 私有双库环境：`umask 077`；临时 SQLite；私有 PG17 17.10 UTF8/C（ignored `tmp/07b-pg17`）仅 Unix socket、`listen_addresses=''` 禁 TCP、默认 `fsync=on` 等持久性全开，测试后 `pg_ctl stop`；无现场/2095/真实凭据/公网/面板/其他树/新智能体/main/版本/推送发布。
- 原生 SQL 注入与回读（修复前 `tmp/07b-logs/red-anomaly.log`、`red-anomaly-full.log`；后者中 out-of-range 夹具曾误把 NULL direction 放在范围内，修正为范围外后最终绿，原日志保留说明）：
  - SQLite 合法布局回读：GORM 插入与原生整数插入均为 `date_time/direction/traffic typeof=integer`（direction 0/1），旧规范合法值被兼容。
  - REAL `date_time`（400 条范围匹配、窗口仅 1 桶）：旧 SQL `(date_time-?)/?` 产生 400 个浮点分组，stats 查询向 GORM/应用返回 `rows_returned=400` > `numBuckets=1`，随后靠类型扫描偶发报错；原红明确命中 `matched=400 rows_returned=400 num_buckets=1`，事后 len 检查无法保证数据库返回有界。
  - 异常 direction `2`：旧查询静默成功 `stats:map[0:[7 5]]`（把 abnormal 7 计入上行）；异常 direction 文本 `"not-a-bool"`：旧查询静默成功 `map[0:[0 12]]`（把 abnormal 7 计入下行）。两者均无错误、类型违规被静默计入。
  - 非法 traffic 文本/REAL：旧查询进入 SQLite SUM 浮点/文本失败路径，但仅凭 GORM 扫描偶发报错（不是 SQLite 类型守卫的 `errStatsInvalidAggregation`），无法防止变浮点累加/错误归类。
  - NULL direction/traffic：SQLite/PostgreSQL 旧查询已有 `invalid_rows` 检测，均返回 `errStatsInvalidAggregation`、`rows_returned=1`、总查询 2；本轮保留并纳入双库回归。
  - 错误分类原红：`statsWindowAggregateError(errors.New("server text mentions integer overflow and out of range"))` 旧实现按英文子串误报 `traffic stats aggregate overflow`；SQLite 原生 SUM 溢出同样被文本猜测误报为 aggregate overflow。
  - 对 386 的 `maxInt*3600`：原测试无条件把真实 int 位宽最大值当溢出，386 下该乘积在 int64 内合法；改为按 `strconv.IntSize`/int64 上限断言并另加确定的 int64 算术溢出检查，保留 64 位原溢出断言。

### 26.2 生产改动（仅 `service/stats.go`）

- SQLite 局部类型守卫 + 有界异常桶（仅 SQLite SQL 方言，PG 保持强类型 + NULL 检测；WHERE 过滤与索引条件不变）：内层计算
  - `bucket`：`WHEN typeof(date_time) <> 'integer' THEN 0`，否则保持原整数 `CASE WHEN date_time - ? >= ? THEN ? ELSE (date_time - ?) / ? END`，异常时间不再产生浮点 GROUP BY / 无界组。
  - `invalid_flag`：`typeof(date_time) <> 'integer' OR typeof(direction) <> 'integer' OR direction NOT IN (0,1) OR typeof(traffic) <> 'integer'` 为 1；兼容 SQLite GORM bool 与旧规范整数 0/1 布局；REAL/TEXT/BLOB/NULL 等一律标记异常。
  - 外层仅对 `invalid_flag=0` 且 direction 合法 0/1 的规范行求上行/下行 `SUM(...)`（不把异常行以文本/REAL 计入任何方向或触发浮点 SUM），并计算 `invalid_rows`；异常匹配行都归入有界桶（仅 0..numBuckets-1），查询始终返回 ≤numBuckets 行；应用发现 `invalid_rows != 0` 直接返回 `errStatsInvalidAggregation`（不返回部分结果、不丢弃异常行、不静默计数）。
  - PostgreSQL SQL 保持 typed bigint/boolean 的同一桶 `CASE`，`invalid_flag = direction IS NULL OR traffic IS NULL`，条件 SUM 排除异常行并统计 invalid；NULL width 行/方向返回错误，不静默计入。范围外异常行由 WHERE 过滤，不参与 invalid/统计，不污染当前窗口（SQLite 用例实测只返回范围内合法行）。
- 错误分类去掉英文子串猜测：仅当 `errors.As(*strconv.NumError)` 的 `ErrRange`/`ErrSyntax` 或 `errors.Is(strconv.ErrRange/ErrSyntax)` 命中时分别分类 `traffic stats aggregate overflow` / `invalid traffic stats aggregate result`；`errors.Is(err, errStatsAggregateType)`（扫描器类型哨兵）归类 invalid result；其余数据库/未类型化错误一律固定安全文案 `traffic stats query failed`，保留 cause 经 `Unwrap` 但不输出 SQL/DSN。SQLite 原生 SUM 溢出无类型错误保守归 `traffic stats query failed`（不伪报溢出），PostgreSQL numeric 扫描越界可 `errors.Is(ErrRange)` 精确归类 overflow。设置读取失败仍固定安全 `unable to read traffic stats bucket setting` 并保留 cause。溢出/SQL/设置均返回非 nil、result=nil。
- 简化：改用 GORM Raw 原生 `resource IN ?` 传 `[]string`（移除手拼 `?` 占位 helper），SQLite/PG 真 SQL 与 EXPLAIN 已确认展开为 `IN (?)`/`IN (?,?)` 并继续命中现有索引；删除冗余 `db==nil` 假错误包装、`statsWindowAggregateError` nil 判断及未用 int32 扫描分支；返回结构、`numBuckets`/`bucketSpan`、精确 int64 与合法值语义保持不变。未新增依赖/索引/schema/清理。

### 26.3 测试与验证（最终一次性定向命令）

- 新增/调整 `service/stats_window_test.go`：
  - `TestStatsWindowAbnormalRowsDualBackend`（sqlite/postgres 子项）：合法 GORM/raw 整数 layout typeof 回读；NULL direction/traffic 双库拒绝（errStatsInvalidAggregation，stats 行 ≤1、总查询 ≤2）；SQLite REAL date_time 400 行/1 桶 → 守卫返回 1 行并报 invalid（红时 400 行）；direction 2/text 与 traffic text/REAL → `errStatsInvalidAggregation`、行数 ≤1、总查询 ≤2（不再静默计入或依赖浮点扫描偶发错）；范围外 REAL/异常方向/非法 traffic/NULL/文本时间不污染窗口，仅合法行 `[9,0]`。
  - `TestStatsWindowAggregateErrorClassification`：ErrRange/ErrSyntax 精确分类并保留 cause；含 "overflow/out of range" 文本的无类型错误固定 `traffic stats query failed`，不伪报。
  - `TestStatsWindowOverflowRejectedDualBackend`：按真实 int 位宽判断 `maxInt*3600`（64 位保留溢出断言；32 位合法不误报并解码有效结果）；另直接断言 checkedMul/checkedSub 的确定 int64 溢出（MaxInt64/3600+1 × 3600、MinInt64×-1、MinInt64-1、MaxInt64-(-1)）；SQLite SUM 溢出固定安全 query failed，PostgreSQL 精确 overflow 并 errors.Is ErrRange。
  - 原有合法双库逐桶/总量/JSON 对照、大整数、default/limit0、row-bound 5000 行测量与 EXPLAIN 保留；`statsWindowExplainPlan` 随 `resource IN ?` 更新。
- 最终唯一正式命令（`umask 077`，私有 PG17 Unix socket 环境）：
  `go test -race -count=1 -v ./service -run '^(TestStatsWindow|TestServiceQueriesOnBothBackends$)' -timeout 180s` → 7 个顶层测试及全部 sqlite/postgres 子项 PASS（含补跑既有 `TestServiceQueriesOnBothBackends` 双库夹具），`ok github.com/alireza0/s-ui/service 2.962s`，无 DATA RACE（`tmp/07b-logs/final-p2.log`；另有首次编译失败日志 `final-p2-compile-fail.log` 保留）。
- 最终实测（同一 5000 行/360 桶数据集；5000 旧测量 `red-measure.log` 保留）：SQLite `stats_rows_returned=360 stats_queries=1 total_queries=2 output_json_bytes=6719 alloc_bytes=847760 duration_ms=5.608`；PostgreSQL `stats_rows_returned=360 stats_queries=1 total_queries=2 output_json_bytes=6719 alloc_bytes=1416552 duration_ms=5.151`；窄窗各 `rows=1 num_buckets=1 stats=1 total=2`；totals 仍 `149997000/82715500`。EXPLAIN 仍显示 SQLite `SEARCH stats USING INDEX idx_stats_bucket (...) | USE TEMP B-TREE FOR GROUP BY`，PostgreSQL `Index Scan using idx_stats_bucket on stats` + `Sort` + `GroupAggregate`（`IN ?` 展开后 SQL/真实计划确认，未改索引）。
- `go build ./...` rc=0（仅既有 macOS ld warning）、`git diff --check` rc=0（`final-p2-build.log`、`final-p2-diff-check.log`）；私有 PG17 集群已停止（`pg-stop-p2.log`）。

### 26.4 边界与未覆盖

- 守卫只在 SELECT 表达式/异常计数层增加 SQLite 类型检查，不改变 WHERE 范围条件，故仍使用既有 `(resource,tag,date_time,direction)` 索引范围扫描；数据库仍需读取匹配明细并在 DB 内分组（扫描成本随匹配行数），有界的是应用接收 ≤numBuckets 行与避免异常时间无界浮点分组；未改 schema/索引/清理/保留策略。
- SQLite 异常类型行在范围内被整体拒绝（返回 errStatsInvalidAggregation），不会返回部分合法行；范围外异常行不影响当前窗口。SQLite 中终值为 REAL 的布尔/整数字段（如 `direction=1.0`、`traffic=1.0`）按非法拒绝（合法 GORM/旧规范布局为 integer，已核对）；PG 强类型只构造 NULL 异常；BLOB 非法 traffic 未单独构造（typeof 守卫按非 integer 拒绝）。
- SQLite 原生 SUM 溢出是不带类型码的错误，按固定安全 `traffic stats query failed` 拒绝，不宣称其具体是溢出；只有 typed ErrRange/ErrSyntax 才分类。错误文案不含 SQL/DSN，但 Rows/Plan 仅测试日志记录表/索引/谓词计划，不是生产输出。
- 未实际在 386 VM 运行（禁 VM/下载工具）；按 `strconv.IntSize` 编写 32 位合法分支并保留 64 位断言，确定 int64 溢出由直接 helper 测试覆盖；未跑整包、其他模块、5/10 万矩阵或旧双库以外测试；旧 `TestServiceQueriesOnBothBackends` 已补跑且未改。

## 27. 06C2 锁等待取消：容量一 channel 互斥与 context 感知获取

### 27.1 起点、原红与写入范围

- 起点：`de410c1047725a374fc1b355d033ca6dc9e5394e`（冻结干净工作树，分支 `beacon8/sui100k-accounting`），无合并/无其他 SHA。仅改 `service/traffic_accounting.go`、`service/traffic_accounting_cycle.go`、新增 `service/traffic_accounting_lock_test.go`、本文件；未改旧测试、其他模块、schema、生产消费者、spool/持久策略或上游。07B 已由规划独立复验，本轮未重跑 07B。
- 私有双库：`umask 077`；临时 SQLite；私有 PG17 17.10 UTF8/C（ignored `tmp/07b-pg17`）仅 Unix socket、`listen_addresses=''` 禁 TCP，预检 `fsync=on`、`synchronous_commit=on`、`full_page_writes=on`，测试后已 `pg_ctl stop`；无现场/2095/公网/面板/真实凭据/其他树/其他智能体/main/版本/推送发布。
- 真实原红（修复前 `de410c1`，日志 `tmp/06c2-lock/logs/red-final-wait.log`；首次编译失败日志 `red-final-wait-compile.log` 保留）：新增同 race 测试二进制子进程 `TestTrafficAccountingLockWaitCancelFinalDualBackend` 实际拿住 `trafficAccountingResetMu` / `acc.opMu`，让真实 `RunTrafficFinalSettlement` 到达受控 context 边界后取消，并在 holder 尚未释放时要求调用返回：
  - resetMu 场景（取消）：SQLite、PostgreSQL 均 `final-reset-lock entry did not return while reset holder was still held (want context canceled before release)`（有界 2s 未返回即失败）。
  - opMu 场景（已过期/DeadlineExceeded）：双库均 `final-op-lock entry did not return while op holder was still held (want context deadline exceeded before release)`。
  - 清理按先 `cancel`/释放 context 边界、释放 holder 锁、再有界 join 旧调用执行；旧调用在 holder 释放后才返回取消/超时且无副作用，证明原红来自调用被阻塞在硬锁等待而非释放后不消费；旧 `TestTrafficAccountingFinalSettlementCancelWhile*` 测试保持不变并继续通过。

### 27.2 最小实现（唯一两把锁、原生容量一 channel）

- `service/traffic_accounting.go` 新增私有 `trafficMutex`：`ch chan struct{}` 容量 1；`newTrafficMutex()` 明确初始化；全局 `var trafficAccountingResetMu = newTrafficMutex()`；`TrafficAccounting.opMu` 改为 `trafficMutex`，`NewTrafficAccounting` 显式 `opMu: newTrafficMutex()`。保留原方法：`Lock`（channel send 阻塞）、`TryLock`（非阻塞 send）、`Unlock`（非阻塞 receive，未持锁时 panic 与原 sync.Mutex 语义一致）。
- 新增 `LockContext(ctx)`：`ctx == nil` 走原阻塞 `Lock`（无上下文调用语义不变）；否则 `select { case m.ch <- token: ... case <-ctx.Done(): ... }`。若 send（获得 token）与取消同时可达并选中 send，立即在非阻塞 select 再检查 `ctx.Done()`：已取消则 `<-m.ch` 释放 token 并返回 `ctx.Err()`（异常 context Done 而 Err 为 nil 时保守返回 `context.Canceled`），否则返回 nil；若选中 Done 则返回 `ctx.Err()`。不使用 goroutine 帮抢锁、不轮询 TryLock、不 sleep、不并行第二套锁、未加依赖。
- 锁序保持 `resetMu → opMu → 非阻塞 flock → DB`：
  - `lockOpContext(ctx)` 先 `opMu.LockContext(ctx)`，取消/错误在任何 spool/DB 接触前直接返回；成功后才执行既有非阻塞 `spool.lock()`（冲突仍立即 `ErrTrafficSpoolLocked`，不重试）与 `validate`；`lockOp()` 作为 `lockOpContext(nil)` 保持无上下文阻塞语义。
  - `trafficAccountingDBContext(db)` 提取现有 DB context（空 db/Statement/Context 返回 nil，后续照旧阻塞并在既有位置返回 db 未初始化等兼容错误）；`trafficAccountingDBContextErr` 复用同一 helper。
  - `runTrafficBoundaryLocked` 用 `lockOpContext(trafficAccountingDBContext(db))`，获得后仍先检查 DB context 错误再 load spool / 采样 / 结算。
  - `RunTrafficFinalSettlement` 的 resetMu 用调用方 `ctx` 的 `LockContext(ctx)`；随后 `db.WithContext(ctx)` 传入共用管线令 opMu 也使用同一调用 ctx，并保留既有锁后 `ctx.Err()` 检查。
  - `RunTrafficCycle` 与 `RunTrafficResetBoundary` 的 resetMu 使用 `trafficAccountingDBContext(db)`；opMu 由 `runTrafficBoundaryLocked` 使用同一 DB context。取消/超时在等锁时返回 context 错误，不采样、不写 spool/ledger、不落 DB、不 ACK、不发布在线标签、不执行 reset 回调。
  - `Sample`、`Settle`（含其内部 reset 边界重试锁）及 `ReconciliationStatus`/`ClearTrafficReconciliation` 保持原有阻塞/无上下文 `lockOp` 语义；它们与新入口共用同一 `resetMu`/`opMu` 实例，不引入替代锁。DB commit 不确定仍沿原逻辑（`ErrTrafficCommitUncertain`，不把取消改写成普通未写错误）；Unix flock 仍 `LOCK_NB` 不重试。

### 27.3 新回归与最终验证

- 新增 `service/traffic_accounting_lock_test.go`：
  - `TestTrafficAccountingTrafficMutex`：容量一 mutex 的 Lock/Unlock/TryLock、nil 上下文阻塞获取、Background 获取、持锁时预取消/已过期 context 被拒绝且 holder 保持占用、1000 次“空闲锁+已取消 context”并发到达循环验证获得后被再检查并释放、不遗留锁。
  - `TestTrafficAccountingLockWaitCancelFinalDualBackend`（父进程同 race 测试二进制 120s 硬超时 `exec.CommandContext` 隔离子进程，双库）：真实 `finalFixture` + Seal/Stop/Dedicated old tracker，受控 `ControlledContext`（可注入 Canceled 与 DeadlineExceeded）+ 复用 `finalGateContext` 在 resetMu/opMu 等待边界同步；分别验证 cancel while holder held（reset）与 deadline while holder held（op）均**在 holder 仍持锁时**返回，错误类型正确，结果无 Succeeded/Sampled/Settlements，`finalRequireUntouchedTrackerRejection` 证明无采样/ACK/spool/quarantine/ledger/checkpoint/usage/history/在线哨兵变化，holder 仍占用且取消者未占对端锁；释放 holder 后两锁可 TryLock；随后正常 `RunTrafficFinalSettlement` 重试成功，usage/history 3/4、ACK 成功、重复 ACK 拒绝、checkpoint 正确、无 pending/ledger、在线哨兵保持。
  - `TestTrafficAccountingLockWaitCancelOperationsDualBackend`（同隔离方式、双库）：cycle/reset boundary 各自在 resetMu（Canceled）与 opMu（DeadlineExceeded）等待边界由受控 `Done()` 屏障同步；持锁取消后均在 holder 未释放时返回期望 context 错误，无副作用（cycle 不切批/不采样/不发布 online；reset 回调计数保持 0）；释放 holder 后正常 `RunTrafficCycle` / `RunTrafficResetBoundary` 重试成功，usage/history 3/4、ACK 成功/重复 ACK 拒绝、checkpoint active、无 pending/spool；reset 回调只执行 1 次且在线哨兵保持；cycle 正常发布当前标签。
  - 测试清理顺序：defer 先 cancel context / release gate barrier / 释放 holder 锁，再有界 join（3s）；若无法证明收齐，子进程打印 `TRAFFIC_LOCK_CHILD_CLEANUP_FAILURE` 后直接 `os.Exit(9)` 不再执行全局 Cleanup；父进程检查子进程退出成功、硬超时 kill 路径与每个 marker 双库数量（未设 PG DSN 时 1、设置时 2），不把未收齐子进程结果带进父进程全局状态。
- 最终唯一正式验证命令（`umask 077`，私有 PG17 Unix socket 环境；未跑整包/容量/其他模块）：
  `go test -race -count=1 -v ./service -run '^(TestTrafficAccountingLockWaitCancel(Final|Operations)DualBackend|TestTrafficAccountingTrafficMutex|TestTrafficAccountingFinalSettlement(CancelWhileResetLockWait|CancelWhileOpMuWait|ContextBoundary|WaitCancelRetry|DBCancelRetry)BothBackends|TestTrafficAccountingCycle(ContextCancel|ResetInterleave|InterleaveFailureCleanupThenSuccess)BothBackends)$' -timeout 240s`
  → 全部 PASS，`ok github.com/alireza0/s-ui/service 21.895s`，无 DATA RACE（`tmp/06c2-lock/logs/final-lock-wait.log`；首次编译失败日志 `final-lock-wait-compile-fail.log` 保留）。其中：
  - 新隔离测试父进程日志 `TRAFFIC_LOCK_SUBPROCESS ... exit_success=true ... backend_markers=2`（final 两个 marker、operations 四个 marker 各 SQLite/PostgreSQL 各一）；原始红中最终场景现均在 holder 未释放时返回。
  - 既有 `TestTrafficAccountingFinalSettlementCancelWhileResetLockWaitBothBackends`、`CancelWhileOpMuWaitBothBackends`、`ContextBoundaryBothBackends`、`WaitCancelRetryBothBackends`、`DBCancelRetryBothBackends`（提交未知仍 uncertain + pending 保留重试 3/4）、`TestTrafficAccountingCycleContextCancelBothBackends`（DB commit unknown）、`ResetInterleaveBothBackends`、`InterleaveFailureCleanupThenSuccessBothBackends` 及双库子项全部通过（旧断言未改）。
- `go build ./...` rc=0（仅既有 macOS ld warning）、`git diff --check` rc=0（`tmp/06c2-lock/logs/final-build.log`、`final-diff-check.log`）；私有 PG17 已停止（`pg-stop.log`）。

### 27.4 边界与未覆盖

- 本修复仅让 reset 边界与 per-accounting op 两把锁在等待时响应 context；`Sample`/`Settle`/对账/清理入口保持原先无上下文阻塞与持久化语义；Unix flock 仍是非阻塞单次尝试（冲突即 `ErrTrafficSpoolLocked`，不重试/不可取消）；文件系统 IO、核心停止、数据库事务本身不宣称硬 deadline，DB commit 未知仍可能保留 pending 由重试证明，绝不改成未写错误；未解决 UDP 末计数，不改生产消费者/调度接线。
- 取消与锁释放同时到达时由 LockContext 取得 token 后释放并返回 ctx 错误；调用方取得锁后的紧邻 DB/调用 ctx 检查仍保留（final 显式检查、runBoundary 在 op 锁后检查 DB ctx），避免锁后到采样/DB 之间的窗口继续操作。合法 `context.Context` 应满足 Done 关闭时 Err 非 nil；异常 context 会保守返回 `context.Canceled`。
- 真实验证只覆盖上述定向双库场景；未做全包/容量/前端/Linux/跨进程锁竞争或进程强杀；旧测试虽保持未改仍通过，但未重跑所有历史 06C2/06B 测试；PG17 私有集群已停止，证据日志在 ignored `tmp/06c2-lock/logs`（含原红、编译失败日志、最终绿、构建/diff/停止日志）。

## 28. 06C2 锁等待取消复核收尾：父进程脱敏与后端口径逐项核验

### 28.1 起点与写区

- 起点：`de18fd41b8e8a1d54cec97c218dfba3faa5f071a`（干净工作树，分支 `beacon8/sui100k-accounting`），无合并/其他 SHA。仅改 `service/traffic_accounting.go`（`LockContext` 内部）、`service/traffic_accounting_cycle.go`（过期等待注释）、`service/traffic_accounting_lock_test.go`、本文件；未改旧测试/旧断言、其他模块、生产消费者、schema、spool/DB 语义。旧红 `tmp/06c2-lock/logs/red-final-wait.log`、旧最终日志 `final-lock-wait.log`、编译失败日志等全部保留未改。

### 28.2 生产收口

- `trafficMutex.LockContext` 去掉两处 `Err()==nil` 时凭空推断 `context.Canceled` 的 fallback：`ctx.Done()` 已关闭时标准 `context.Context` 保证 `Err()` 非 nil，直接返回真实 `ctx.Err()`（Canceled 或 DeadlineExceeded）。`ctx==nil` 分支复用 `m.Lock()`，拿 token 与取消同时到达后通过 `m.Unlock()` 释放已得 token（复用原方法，不直接操作释放细节），仍保持取得 token 后的 Done 复核；无 goroutine、轮询、sleep、新依赖或并行锁。
- `RunTrafficFinalSettlement` 的过期注释更新：reset 边界与 per-accounting op 互斥等待现经 `LockContext` 响应 ctx；spool flock 仍是 **非阻塞 `LOCK_NB`**（冲突立即返回 `ErrTrafficSpoolLocked`，不等待、不重试）；DB 操作使用 `db.WithContext(ctx)`，但不宣称文件系统 IO/不可取消数据库工作有硬 deadline。原 Sample/Settle/对账无上下文阻塞语义、DB commit 未知 `ErrTrafficCommitUncertain`、旧 Err 屏障含义及锁序均未改。

### 28.3 父进程失败输出脱敏、逐场景后端标记与受控核验

- `trafficLockRunIsolated` 不再把 `CombinedOutput`/`out`/原始 `waitErr` 打印到 `t.Fatalf`，也不把子进程完整输出写入任何文件；失败仅输出安全摘要：`test` 名、`timeout` 布尔、安全提取的 `exit_code`（`*exec.ExitError.ExitCode()`，其它错误为 -1）、`output_bytes`、受控 marker 及每 marker 的 `{sqlite,postgres,unexpected}` 计数（不包含原始输出/原错误/未识别 backend token/SQL/DSN）。
- 成功也不再只数总数：`trafficLockVerifyChildOutput` 逐个期望 marker 校验每个场景在 SQLite 与 PostgreSQL 各有且恰有一次成功标记（PG DSN 配置时 `postgres=1`；未配置时仅要求 `sqlite=1` 且 `postgres=0`），并拒绝重复同后端、缺失 marker、任意 `unexpected>0` 及未知 `TRAFFIC_LOCK_* backend=` 标记行；父进程成功日志只保留安全字段与每 marker 逐后端计数（`marker_counts=[...{sqlite=1,postgres=1,unexpected=0}]`）。
- 受控自检（在 `TestTrafficAccountingLockWaitCancelFinalDualBackend` 父进程 `controlled_output_checks` 子测试中，无需大型夹具/DB）：合格双后端样本通过、仅 sqlite 样本在非 PG 模式通过；缺失 postgres、重复 sqlite 冒充双后端、缺失 marker、未知 backend（附带敏感 sentinel 字符串）全部被拒绝且错误/摘要不回显 sentinel 或 SQL；超时/失败摘要仅含固定计数与 `exit_code=-1` 等安全字段，回显敏感 sentinel 检查通过。子进程硬超时（120s `CommandContext`）与清理不齐 `os.Exit(9)` 语义保持不变。
- 测试 context 去重：原 `trafficLockControlledContext` 与 `trafficLockDoneBarrierContext` 合并为单一 `trafficLockControlledContext`（`barrierAt` 为 0 时供 final 受控注入 Canceled/DeadlineExceeded，1/3 时在 cycle/reset boundary 的 `LockContext` `Done()` 边界阻塞同步），复用同一 cancel/Err/Deadline/Value/done 状态，不新增抽象类型；final/cycle/reset 原红与业务断言、锁状态/无副作用/重试守恒检查均不变。

### 28.4 单次定点验证与边界

- 唯一正式命令（`umask 077`；私有 PG17 17.10 UTF8/C ignored `tmp/07b-pg17` 仅 Unix socket、`listen_addresses=''` 禁 TCP，预检 `fsync=on|synchronous_commit=on|full_page_writes=on`，跑后已 `pg_ctl stop`；无现场/2095/公网/面板/真实凭据/其他树/其他智能体/main/版本/推送发布）：
  `go test -race -count=1 -v ./service -run '^(TestTrafficAccountingLockWaitCancel(Final|Operations)DualBackend|TestTrafficAccountingTrafficMutex|TestTrafficAccountingFinalSettlementCancelWhile(ResetLockWait|OpMuWait)BothBackends|TestTrafficAccountingFinalSettlementDBCancelRetryBothBackends)$' -timeout 180s`
  → 全部 PASS，`ok github.com/alireza0/s-ui/service 14.954s`，无 DATA RACE（`tmp/06c2-lock/logs/final-lock-wait-r2.log`）。覆盖：两个新 LockWait 子进程测试（final reset/op 与 cycle/reset boundary reset/op）、`TestTrafficAccountingTrafficMutex`、受控父输出校验、旧 `TestTrafficAccountingFinalSettlementCancelWhileResetLockWaitBothBackends`/`CancelWhileOpMuWaitBothBackends`、`TestTrafficAccountingFinalSettlementDBCancelRetryBothBackends`。
- 安全日志证据：`TRAFFIC_LOCK_OUTPUT_CHECKS good_both_pass=true ... duplicate_sqlite_rejected=true missing_marker_rejected=true unexpected_backend_rejected=true sentinel_not_echoed=true timeout_summary_safe=true`；`TRAFFIC_LOCK_SUBPROCESS ... marker_counts=[TRAFFIC_LOCK_FINAL_RESET{sqlite=1,postgres=1,unexpected=0},TRAFFIC_LOCK_FINAL_OP{sqlite=1,postgres=1,unexpected=0}] exit_success=true`；operations 四个 marker 均 `sqlite=1,postgres=1,unexpected=0`；旧两条 final CancelWhile 双库 PASS、DBCancelRetry 双库仍 `before_commit_uncertain=true pending_preserved=true usage=3/4 history=3/4 ... no_retire=true`。`go build ./...` rc=0（既有 ld warning）、`git diff --check` rc=0（`final-build-r2.log`、`final-diff-check-r2.log`）；PG 停止日志 `pg-stop-r2.log`。
- 边界：本轮仅收口测试输出脱敏/后端口径核验、LockContext fallback 清理与过期注释；不重跑整包/容量/其他模块/07B；旧子进程 helper（final CancelWhile 既有测试）仍保留其原有日志行为，不阻断本轮所述新 `trafficLockRunIsolated` 脱敏；`LockContext` 依赖合法 context 在 Done 关闭时 Err 非 nil 的标准契约；flock 仍非阻塞 `LOCK_NB`，不宣称文件系统/不可取消 DB 工作硬 deadline；原红日志与旧断言保留。

## 29. 06D 首单：同步合并 e815e21 与 DepleteClients / ResetClients 事务修复

### 29.1 起点与 Part A 同步合并

- 同步前起点：`9eb320410f82177193ef1b9ce7323151a7bac24f`（干净工作树，分支 `beacon8/sui100k-accounting`）。按授权执行 `git merge --no-ff --no-edit e815e21ccf7427dbd2bf3bce11eecfccb1ffefef`，生成合并提交 `90e9f511a4e0920b0f79827749ce7e6251422b08`（第一父 `9eb3204…`，第二父 `e815e21…`，树 `f29206290d78b08df080bb2c515997d0e4044a8a`）。
- 合并前后核对：e815e21 树为 `f2920629…`（父 `5e14aeb1…` / `40fdb66a…`）；merge-base 为 `9eb3204…`，`9eb` 是 e815e21 祖先；双侧路径差异 `0/59`（59 个文件全在 e815 侧：27 新增/32 修改，HEAD 侧独有文件 0，无重叠）；合并提交树为 `f2920629…`，与 e815e21 树逐文件 `git diff --name-only` 为 0（单侧 blob 原样保留，无额外改动）。合并提交已独立保留，未 amend；未触碰其他 worktree/main/版本/发布。
- 合并后、修改业务代码前的 seam 测试：`TestDepleteUsesUsageNotLegacyColumns`（SQLite/PG 双库子项）与 `TestPeriodicResetReenablesAndAnnounces` 运行通过（初次未配置 PG DSN 时 PG 子项按既有夹具跳过，配置私有 PG17 后双库实际通过）；本轮最终命令再次包含并验证两者。

### 29.2 生产修复（仅 `service/client.go` 两个方法及直接必要 private helpers）

- 事务边界：`DepleteClients` 保留单事务原子性，去除 defer 中被忽略的 `Commit`；经既有 `clientCommitResourceTxOutcome` 提交，只有确认成功后才发布 `LastUpdate` 与返回入站 ID。提交错误且实际 `Rollback()` 成功归 `DB_ERROR`（安全固定文案，无原始错误/SQL/DSN）；回滚失败或结果不明归 `COMMIT_UNCERTAIN`，不更新 `LastUpdate`、不返回入站、不把未知提交伪报成未写入。`ResetClients(db,dt)` 传入基础 DB 时自建单个事务并通过同一 helper 提交，也是提交成功后才发布 `LastUpdate`/返回入站；传入调用方已有事务时只在该事务内执行，不嵌套 `Begin/Commit`、不提前发布 `LastUpdate`（调用方负责最终提交后发布）。`DepleteClients` 改调私有事务内 helper，不再调用公开 `ResetClients` 造成嵌套提交。
- 统一候选锁与顺序：先以同一组条件读取本轮 reset + deplete 候选稳定 ID（主键查询天然唯一有序；06D 收紧单已移除重复 map/sort 与重复查询，详见 §30）；在第一次写前经既有 `lockClientResourceRows` 按升序分块持有 PostgreSQL `FOR UPDATE` 行锁（SQLite 依赖现有 `_txlock=immediate` 在 BEGIN 时取得写锁）。锁后以**新的 SELECT 语句**按锁定 ID 与当前状态重新筛选目标；重置阶段完成客户端字段与 `client_usage` 更新后再按新语句筛选耗尽目标，仍限定在同一已锁候选集合内。未锁的新进入候选不会在本轮被 broad UPDATE 命中（留下一轮）；不持有 usage 后再等待新客户行，避免 reset/deplete 与编辑路径的锁序反转。
- 精确字段更新：删除旧 `Save(allClients)` 整行 upsert（会覆盖并发编辑并复活已删除行）及宽条件 `Update("enable", false)`。改为按确切 ID 分块 `UpdateColumns`：
  - delay-start 非周期：仅 `expiry = dt + reset_days * 86400`、`delay_start = false`；
  - delay-start 周期：仅 `next_reset = dt + reset_days * 86400`、`delay_start = false`；
  - 到期周期：仅 `next_reset = dt + reset_days * 86400`，且仅对本轮实际关闭者 `enable = true`；`database.ResetClientUsage` 在客户端行已锁定后更新 baseline/cycle；
  - 耗尽：仅对锁定后重新筛出的实际目标按确切 ID `enable = false`。
- 原条件/阈值/业务策略不变（`enable`、`delay_start`、`auto_reset`、`reset_days > 0`、`next_reset < dt`、`volume > 0` 严格 `usage > volume`、`expiry > 0` 严格 `expiry < dt`、零天保护、禁用到期周期重置后重新启用语义）；不写回 legacy `up/down/total_up/total_down` 列，不按名字归属，不新增 schema/索引/依赖/全局锁/消费者。审计 `Changes` 与返回入站 ID 仅覆盖本轮实际改变的客户端；被重新启用的禁用客户端的关联入站仍计入返回。

### 29.3 新增测试、原红与最终验证

- 新增 `service/client_deplete_transaction_test.go`：故障同步/全局 GORM 回调测试以同 race 测试二进制子进程硬隔离（75s `exec.CommandContext` 硬超时），父进程只输出安全摘要和受控 `CLIENT_TXN_EVIDENCE` 标记，不打印 `CombinedOutput`/原始错误/SQL/DSN；子进程完成有序释放、bounded WaitGroup 回收后才移除全局回调，回收失败直接打印 `CLIENT_TXN_CHILD_CLEANUP_FAILED` 并 `os.Exit(9)`。不使用 sleep 等待；锁等待证据通过 PG `pg_blocking_pids`/`pg_stat_activity`/`pg_locks` 获取指定 waiter/holder PID、holder XID、唯一 blocker、`FOR_UPDATE` 锁子句、`transactionid` 等待事件和 `clients` 的 `RowShareLock`。
- 真实原红（保留在 ignored `tmp/06d-logs/`）：
  - `red-rollback.log`（SQLite + PostgreSQL）：旧 `ResetClients` 未启用事务/提交 helper 且未调用注入 seam，仍返回入站、发布 `LastUpdate`、落 usage/审计；旧 `DepleteClients` defer 忽略 `Commit` 错误，提交失败仍禁用客户端并落审计；两种提交/回滚故障均未分类。**更正口径：旧实现未调用注入 seam 只证明提交接缝未接入/提交错误被忽略，不等于已观察真实数据库 `Commit` 失败；真实提交成功但回报丢失的路径由 §30 新测试单独覆盖。**
  - `red-normal-boundary-r2.log`（SQLite + PostgreSQL）：调用方事务内调用旧 `ResetClients(tx,dt)` 在回滚前即发布 `LastUpdate`（`red-normal-boundary.log` 为首次夹具保留日志）。
  - `red-concurrent.log`（实时 PostgreSQL 17 私有集群，真实独立事务 + 首写屏障）：周期到期客户端并发编辑被旧整行 upsert 覆盖（名称/备注/描述/续期 expiry/volume）；延迟启动客户端并发编辑/续期被覆盖；并发删除的行被旧 `Save` 复活；新进入耗尽条件的未锁候选被旧宽条件 UPDATE 误禁用且无审计；已扫描耗尽客户端并发续期后被静默跳过（审计/实际改变集合不一致）。
  - `red-duplicate-cycle.log`（PostgreSQL）：两个并发旧 `ResetClients` 对同一到期客户端产生 `cycle=2 base=500` 与 2 条 reset 审计（重复周期）。
- 最终定向验证命令（私有 PG17 17.10 UTF8/C，仅 Unix socket、`listen_addresses=''`、`fsync/synchronous_commit/full_page_writes=on`，`umask 077`；未跑整包/容量/其他模块/前端/VM）：
  `go test -race -count=1 -v ./service -run '^(TestClientDepletion(TransactionRollbackAndPublishDualBackend|NormalAndBoundaryDualBackend|ConcurrentEditsAndDeletePostgres)|TestDepleteUsesUsageNotLegacyColumns|TestPeriodicReset(ReenablesAndAnnounces|SkipsZeroResetDays|LeavesFutureBoundariesAlone|RollsTrafficForward))$' -timeout 240s`
  全部 PASS，`ok github.com/alireza0/s-ui/service 6.001s`，无 DATA RACE（`tmp/06d-logs/final-green.log`；最终 HEAD 复跑见 `final-green-head.log`）。新测试覆盖：提交失败回滚（`LastUpdate`/返回入站/usage/审计不变）与 `COMMIT_UNCERTAIN` 分类（SQLite/PG）；正常与边界（延迟启动两分支、周期重置轮转、禁用到期重启用及入站、零 `reset_days` 跳过、严格 volume/expiry 边界、legacy 列不写）；调用方事务回滚不提前发布；PG 并发编辑/续期/删除/重复周期/耗尽目标重筛，均在锁内复验并保留编辑字段、不复活删除行、不重复 cycle/审计、不误伤未锁新候选；等待证据实际出现 5 次（waiter/holder PID、holder XID、`blockers=1`、`lock_clause=FOR_UPDATE`、`wait_event=transactionid`、`clients_lock_mode=RowShareLock`）。旧 `TestPeriodicReset*` 与 `TestDepleteUsesUsageNotLegacyColumns` 断言未改并保持通过。
- 构建/差异检查与私有 PG17 停止：见本轮 `tmp/06d-logs/final-build.log`、`final-diff-check.log`、`pg-stop.log`；私有集群测试后已停止，无现场/2095/真实凭据/公网/面板/VM/其他树/其他智能体/版本/推送发布。

### 29.4 边界与未覆盖

- 本修复只解决 `DepleteClients` / `ResetClients` 的事务提交错误、陈旧整行回写、删除复活、宽条件重算目标漂移与重复周期风险；不拆分提交、不承诺解决 10 万账号集中到期、实时配额或手动禁用重启语义，不改 `ResetAllClientsTraffic`、cron、API、schema/迁移/保留策略、其他消费者或旧测试断言。
- 调用方已有事务调用公开 `ResetClients(tx,dt)` 时不自动提交、不发布 `LastUpdate`，由调用方对自身事务提交结果负责；只有基础 DB 调用与 `DepleteClients` 路径具备本轮确认提交后发布语义。文件系统/core/数据库锁等待没有新增硬 deadline，DB 提交未知仍保留 `COMMIT_UNCERTAIN` 由调用方核验后重试。
- SQLite 事务内/提交错误、正常与边界已双库验证；PG 并发屏障验证使用私有集群小样本行锁协议，未做百万级锁竞争/跨进程故障注入/整包与 386 运行；未实测 `cronjob` 生产者调度、面板 UI 绑定或真实远端数据库。私有 PG17 已停止，日志位于 ignored `tmp/06d-logs`。


## 30. 06D 收紧单：审计分批/RowsAffected、提交回报丢失、隔离标记校验与真实锁证据

### 30.1 起点、写区与原红

- 起点：`a7247225a8b97da408456e7f0f3958b7928a93df`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。沿用授权写区：仅改 `service/client.go` 中 `DepleteClients`/`ResetClients` 及直接私有 helper、`service/client_deplete_transaction_test.go`、本文件；未改其他文件/旧测试/`ResetAllClientsTraffic`/cron/05/API/schema/依赖/消费者。
- 先留真实规模原红（均在 `a724722` 旧生产代码上运行，日志保留于 ignored `tmp/06d-logs/`；记录器在 `Begin` 前接入 GORM `After` 回调命中真实 SQL，日志只记计数/批大小，不回显 SQL 参数或 DSN）：
  - `red-scale-bounds.log`（SQLite + PostgreSQL，501 人跨块）：reset 与 deplete 两处 `tx.Create(&changes)` 各只有一次插入，实际审计批行数 501 超过既有块长 400，审计插入事件 2 次而期望按 400 分块为 4 次；旧实现其余更新/锁/入站/周期断言同机通过，证明缺口是审计整批插入无界。
  - `red-scale-failure-r2.log`（SQLite + PostgreSQL，501 人后块触发器失败）：旧单次插入不存在“前批 400 已成功、后批失败”的可验证分批行为（成功审计批次数 0/重置期望 1、或 disable 场景含 501 行超块与 1/3 成功批）；`red-scale-failure.log` 为首次触发器未命中 PostgreSQL 形参问题保留的中间日志。
  - `red-silent-ignore.log`（SQLite 局部）：`RAISE(IGNORE)` 让客户端 `UPDATE` 静默跳过或审计 `INSERT` 静默跳过；旧实现未检查 `RowsAffected`，reset/deplete 仍返回成功/入站/发布 `LastUpdate`，出现“审计/周期已变而客户未变”或“客户已变而审计缺失”的静默不一致。
- 原 06D 红日志全部保留；上文 §29 已明确旧提交失败红未调用 seam 不等于观察到真实数据库 `Commit` 失败，本单新增真实 `tx.Commit()` 成功后的回报丢失证明。

### 30.2 生产修复（仍仅 `service/client.go` 两个入口与直接 helper）

- 审计分批与 RowsAffected：新增 `insertClientChanges(tx, changes, op)`，复用项目 `CreateInBatches(&changes, dataQueryChunk)`（既有块长 400）并用 `Session(&gorm.Session{SkipDefaultTransaction:true})` 保持所有批次处于调用方同一外层事务内，不拆事务、不创建嵌套提交/savepoint；插入后严格校验总 `RowsAffected == len(changes)`，不符返回安全 `DB_ERROR` 交由外层回滚，绝不静默丢审计。客户端各字段更新 `updateClientRowsByID` 每块校验 `RowsAffected == 该块 ID 数`（不是只看无错误），不符安全失败回滚，避免客户未变却写审计/推进周期；`database.ResetClientUsage` 原接口与调用位置保持。
- 简化/收敛且不改变顺序：删除 `sortedUniqueClientIDs` 与 `sort` 依赖；候选查询复用 `loadClientCandidateIDs`（reset/deplete 条件由常量组合），利用 `clients` 主键查询唯一升序，不再额外 map 去重/sort；锁后读取合并为 `loadLockedClientRows`，仍是在 `lockClientResourceRows` 之后执行的新 SELECT 语句按当前状态复验；`ResetClients` 基础 DB 与调用方事务两路共享 `resetClientsTx`，调用方事务仍不提交、不写 `LastUpdate`；入站去重排序统一复用 `normalizeUintList`。A/B/C 与耗尽阶段的业务处理先后顺序未变，未改阈值/兼容语义/锁序。
- 提交语义：原有两种提交故障注入保留（提交接缝返回错误且真实回滚成功归类 `DB_ERROR`；回滚本身失败/结果不明归类 `COMMIT_UNCERTAIN`，其中“先真实 Rollback 再返回注入错”只是回滚失败分类用例，**不是已提交回报丢失**）。新增真实 `tx.Commit()` 成功后故意返回 sentinel 的回报丢失用例：session 确实提交但应用无法确认，返回安全 `COMMIT_UNCERTAIN`（明确 `do not repeat` 不可盲重试）、不返回入站、不发布 `LastUpdate`，存储侧新只读连接可读到已提交状态/周期/审计。

### 30.3 收紧后的测试、隔离证据与最终验证

- 子进程隔离与标记校验：每个隔离测试仍以当前同 race 测试二进制子进程运行（`-test.run=^Name$ -test.v -test.count=1 -test.shuffle=589`，75s 硬超时；子进程释放/有界 WaitGroup 回收后才移除全局回调，回收失败 `CLIENT_TXN_CHILD_CLEANUP_FAILED` 后 `os.Exit(9)`）。父进程不再只看 exit 0 或转发任意子进程文本：严格解析 `CLIENT_TXN_SCENARIO scenario=… backend=… status=… [reason=pg_dsn_unset]` 与 `CLIENT_TXN_EVIDENCE …` 固定字段语法，按预期清单核对每个场景的实际 `sqlite/postgres` pass/skip 恰一次、无重复/缺失/意外后端/意外跳过/原始 malformed 标记及 cleanup 标记；失败只输出安全计数摘要，不输出 `CombinedOutput`/原始行/SQL/DSN；成功只重放已校验字段构造的规范证据行。受控自检 `TestClientDepletionMarkerVerification` 覆盖重复、缺失、错误状态、malformed sentinel、cleanup 标记与 evidence blocker 不一致拒绝且不回显 sentinel。
- 无 DSN 对照：`final-no-dsn-parent.log` 中双库测试仍实际运行 SQLite 并 PASS，摘要明确列出 `postgres:skip:pg_dsn_unset=1` 可见 PG 缺失；PG-only 顶层测试外层显式 `--- SKIP`，普通 SQLite-only 开发默认不失败。`final-no-dsn-child-pg.log` 直接子进程显示 7 个 PG 子项全部 SKIP 且该直接子进程自身 PASS（原规划基线为 6 个 PG 子项，本单新增反向续期场景为第 7 个）。正式配置私有 PG17 双库时 `final-green.log` 全部场景实际 PASS：5 个双库场景的 sqlite/postgres 标记各一次（共 10 个）、4 个 SQLite 局部场景一次（共 4 个）、7 个 PG-Only 场景各一次（共 7 个），合计 21 个场景标记与 6 条锁等待证据。
- 提交回报丢失实测（两个入口 SQLite/PostgreSQL）：`ResetClients(db,dt)` 与 `DepleteClients` 各自实际 `tx.Commit()` 成功后返回 sentinel，提交 seam 各只调用 1 次；新连接只读重读确认客户字段、usage baseline/cycle、reset/disable 审计均已落库；返回入站为空、`LastUpdate` 保持 0；返回 `COMMIT_UNCERTAIN` 且包含不可盲重试提示，不泄露 sentinel/原始错误；未做盲重投。明确此情形下 cron/调用方可能已持久化数据但核心未刷新（入站未返回），需后续持久对账，不在本单接线。
- 真实锁等待证据（PG17 私有集群，SQLite/PG 双库 `-shuffle=589`）：
  - 捕获生产事务 PID/XID 在 GORM 查询回调内通过该事务同一连接直接执行（`tx.Statement.ConnPool` 的 `*sql.Tx` 直接 `QueryRowContext`，不递归进入 GORM 回调）；编辑器/第二 Reset 也捕获指定 waiter PID；不再使用全库任意等待观察，也不再硬编码 `FOR_UPDATE` 事件。
  - 六次等待逐场景严格核对同 `current_database()`、唯一 `pg_blocking_pids == 预期 holder`、等待事务 `wait_event_type=Lock`/`wait_event=transactionid`、holder `pg_locks` 的 `transactionid` 持有值等于捕获 XID、`clients` 相关表锁模式（生产 `SELECT ... FOR UPDATE` holder 为 `RowShareLock`，反向编辑 holder 的 `UPDATE` 为 `RowExclusiveLock`）、等待方真实 SQL（`pg_stat_activity.query`）分类与生产已执行 SQL 记录的分类匹配；有界观察循环等齐整个快照，无 sleep/任意 blocker 查询。`final-green.log` 中 6 条 `CLIENT_TXN_LOCK_EVIDENCE` 分别对应：`periodic_edit`（holder `clients_id_lock_for_update` / waiter `clients_update`）、`delayed_start_edit`（同左）、`delete_not_revived`（waiter `clients_delete`）、`concurrent_reset_no_duplicate_cycle`（holder/waiter 均为有序锁 SQL，第二 Reset 为 waiter）、`deplete_reverse_edit_renewal_skips_deplete`（编辑方先锁并持有为 holder `clients_update` / 生产 waiter 为有序锁 SQL，模式 `RowExclusiveLock`）、`deplete_scanned_client_renewed`（lock / update）。
  - 测试已删除可在新代码无锁通过的旧实现分支（不再按 `sawRowLock` 分支）；未锁新进入候选场景单独验证生产在暂停期间锁定集合实际只含旧候选（真实锁 SQL 参数核对不含新候选），对方编辑在当前事务暂停期间已提交，释放后本轮未处理该新候选、无审计/入站/误禁用；反向续期场景验证 Deplete 锁后新 SELECT 复验看到未来 expiry 后不误禁用、无 reset/disable 审计、无入站、不发布 `LastUpdate`。所有超时通过释放屏障并收齐 goroutine 后再移除回调；没有添加冷却等待或锁超时冷却。
- 真实规模与静默写验证（`final-scale-child.log`）：501 人同时触发 reset+deplete，记录器在 `Begin` 前接入并命中真实 SQL：SQLite `total_sql=28 audit_events=4 max_audit_batch=400`、PostgreSQL `total_sql=29 audit_events=4 max_audit_batch=400`（重置/禁用审计各 2 批、无 N+1；PG 有序锁按 400/101 两块全局升序，实际更新每块均校验 RowsAffected）；实际 501 条 reset + 501 条 disable 审计、501 个 usage 周期各推进 1 次、返回 501 个入站、旧 legacy 列不变；第二轮无任何写/审计/周期/入站/LastUpdate 重复。后块失败（reset 与 disable 审计各在 SQLite/PG 双库用真实触发器令后块失败）证明前批/其他业务整体回滚：全部客户/usage/审计/LastUpdate 恢复、无残留。SQLite 四种 `RAISE(IGNORE)`（reset/deplete 各自的 client update 与 audit insert）均被 RowsAffected 校验拒绝为安全 `DB_ERROR` 并完整回滚。
- 最终验证命令（`umask 077`，PG17 17.10 UTF8/C 仅 Unix socket、`listen_addresses=''`、`fsync/synchronous_commit/full_page_writes=on`，私有 `tmp/06d-pg17`；未跑整包/容量/面板/VM/其他模块）：
  `go test -race -count=1 -v ./service -run '^(TestClientDepletion(TransactionRollbackAndPublishDualBackend|NormalAndBoundaryDualBackend|BatchBoundsDualBackend|BatchFailureRollbackDualBackend|SQLiteSilentWriteGuards|ConcurrentEditsAndDeletePostgres|MarkerVerification)|TestDepleteUsesUsageNotLegacyColumns|TestPeriodicReset(ReenablesAndAnnounces|SkipsZeroResetDays|LeavesFutureBoundariesAlone|RollsTrafficForward))$' -shuffle=589 -timeout 300s`
  → 全部 PASS（`final-green.log`，最终 HEAD 复跑见 `final-green-head.log`），无 DATA RACE；旧 `TestDepleteUsesUsageNotLegacyColumns` 双库与 `TestPeriodicReset*` 断言未改且通过。`go build ./...`、`git diff --check` 结果及私有 PG17 停止日志见 `final-build.log`、`final-diff-check.log`、`pg-stop.log`。

### 30.4 边界与未覆盖

- 本单仅是这两个方法事务内一致性与提交错误处理补强：审计分批仍在同一外层事务，未拆多次提交，不承诺解决 10 万集中到期、实时配额或手动禁用重启；提交回报丢失后 cron/外部调用方可能已落库而核心未刷新，需要后续持久对账/版本化刷新接线，不在本单实现。
- 调用方已有事务调用 `ResetClients(tx,dt)` 仍不自动提交且不发布 `LastUpdate`，由调用方负责自身事务提交后发布；SQLite 依赖既有 `_txlock=immediate` 整库写串行化，没有 `FOR UPDATE` 行锁语句，行锁有序证据仅针对 PostgreSQL。
- 未做真实驱动级网络断连/Commit 回报丢失故障注入（以真实 `tx.Commit()` 成功后返回 sentinel 的接替验证存储事实）；未跑整包/容量/面板/VM/386/真实 cron 调度；PG 并发使用小规模私有集群协议样本；私有 PG17 测试后已停止，日志均在 ignored `tmp/06d-logs`。

## 31. 06D 补单：ResetClientUsage 受影响行校验与跨块局部跳写回滚

### 31.1 起点、写区、调用者审计与风险实证

- 起点：`9745960f1064f2cc2e8e84e77375cfde9873c77c`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。本轮仅改 `database/usage_data.go` 的 `ResetClientUsage` 函数、`service/client_deplete_transaction_test.go`、新增 `database/usage_reset_affected_test.go`、本文件；未改 `database/migration_transfer_test.go`、`EnsureClientUsageForClients` 的 `ON CONFLICT DO NOTHING`、`ResetAllClientUsage`、schema、事务边界、锁序、旧测试断言或生产消费者。
- 真实调用者审计（全部生产调用均提供唯一、已存在、同一事务内的稳定 ID，无跨块重复/缺失合法路径）：
  - `service/client.go` 旧编辑表单 `ResetClientUsage(tx, []uint{client.Id})`：单 ID，编辑前 `lockClientResourceRow(..., "id")` 已确认/锁定客户行，处于调用方事务内。
  - `service/client.go` `resetClientsLocked` 周期重置：`periodicIDs` 来自已按 ID 升序分块锁定并经新 SELECT 重新筛出的 client 行，主键唯一且同轮无重复；`ResetClients` 基础 DB 自建事务或遵循调用方已有事务。
  - `service/client_resource_batch.go` 批量 `resetUsage`：`targetIDs` 来自显式 ID（解析时拒绝重复并排序）或冻结 selection 的天然唯一有序 ID 去掉 excludes，随后 `lockAndVerifyClientTargets` 在事务内锁定并验证全部存在；`ResetClientUsage` 在该批量事务内调用。
  - `service/client_resource_write.go` action `resetUsage`：单 ID，先 `lockClientResourceRow` 并验证存在，处于调用方事务内。
  - 旧测试 `database/usage_migration_test.go` 以基础 `db`（无外层显式事务）调用单 ID 且 usage 行存在；该旧直接调用保持成功路径，但无事务直接调用不宣称跨块整批原子性。仓库内所有其他调用均为测试且单 ID/已存在/事务内；无生产调用传缺失 ID 或重复 ID，因此固定错误校验不破坏既有合法生产路径，无需额外复制/排序大集合。
- 先留原红（保留于 ignored `tmp/06d-logs/`，不覆盖 9745960 旧日志；SQLite/PG17 私有集群双库实跑）：
  - `red-usage-reset-service-child.log`：SQLite `BEFORE UPDATE ON client_usage ... RAISE(IGNORE)` 与 PostgreSQL `BEFORE UPDATE ... RETURN NULL` 临时测试 trigger 只跳过指定到期客户的 usage 更新。旧 `ResetClientUsage` 只检查 Error，实际 `RowsAffected` 不足仍返回 nil；旧 `ResetClients(db,dt)` 返回入站 `[7]`、发布 `LastUpdate`、提交 `enable=true` 与未来 `next_reset` 及 1 条 reset 审计，但该客户 `cycle` 仍为 0/baseline 未推进；旧 `DepleteClients()` 同样在重置+耗尽后发布 `LastUpdate`、返回入站、提交客户端状态与 reset/disable 各 1 条审计，但周期未推进，证实“客户状态/审计/启用/LastUpdate 已提交而周期未推进”的假成功。缺 usage 但客户存在的旧回填路径同时通过，确认基线。
  - `red-usage-reset-batch-child.log`：501 客户跨 400/101 两块，第二块 trigger 仅跳过 1 个客户 usage 更新；旧实现 `DepleteClients` 仍成功返回 501 入站、发布 `LastUpdate`、提交 501 客户变更、500 个客户周期推进（局部）/1 个未推进及 501+501 审计，未整体回滚。
  - `red-usage-reset-db.log`：直接 `database.ResetClientUsage` 在 SQLite/PG 均静默接受缺失客户 ID（UPDATE 命中 0）与同一块内重复 ID（命中 1 < 2），未返回错误。

### 31.2 最小生产修复（仅 `database/usage_data.go:ResetClientUsage`）

- 保留签名、空集直接返回、先调用既有 `EnsureClientUsageForClients` 补建缺失 usage 行且只检查其 Error（不改 `ON CONFLICT DO NOTHING` 语义、不误用其 RowsAffected）。
- 每块执行原 UPDATE 后保存 GORM `Updates` 结果：先返回真实 `result.Error`；再核对 `result.RowsAffected == int64(end-start)`（该块准确目标数），不符返回固定安全错误 `client usage reset affected unexpected row count`（使用函数内常量，不含 SQL/参数/DSN）。拥有事务的调用者收到错误后回滚；单客户/跨块正常唯一列表每行恰更新一次，缺失 usage 但客户存在时由 Ensure 补建后正常推进 baseline 与 cycle；无新增逐人查询、副本排序/去重集合、新事务或客户锁。
- 生产调用者（`service/client.go`、`service/client_resource_batch.go`、`service/client_resource_write.go`）将底层错误按既有 `clientDBError` 转成安全 `DB_ERROR`；无事务旧直接调用保持“每块各自执行、非整批原子”的旧边界，不新宣称整批原子性。

### 31.3 新证据与最终验证

- 新增/扩展测试（复用既有双库小夹具、同 race 子进程隔离与安全标记校验，无新框架/额外进程解析器）：
  - `service/client_deplete_transaction_test.go` 新增 `TestClientDepletionUsageResetAffectedDualBackend` 三个双库场景：`reset_usage_skip_rejected`、`deplete_usage_skip_rejected`（SQLite RAISE(IGNORE) / PG 临时 BEFORE UPDATE trigger RETURN NULL 跳过指定客户 usage 更新后，两入口均返回安全 `DB_ERROR`、无入站、无 `LastUpdate`、客户/usage/审计/启用/next_reset 全回滚）、`reset_missing_usage_backfilled`（客户存在但缺 usage 行：由 Ensure 按 legacy 值补建 total 100/120、online 1700000000，随后重置 baseline=total、cycle=1，客户启用/next_reset/审计/入站/LastUpdate 正常）。
  - `TestClientDepletionBatchFailureRollbackDualBackend` 新增 `usage_reset_later_chunk` 双库场景：501 客户第二块 usage 更新仅 1 行被本地跳过后，记录到先成功更新 400 行、第二块仅 100 行（局部），随后 `ResetClientUsage` 返回安全错误并回滚整个拥有事务：全部 501 客户、全部 usage（含前块已更新的 400 行）、reset/disable 审计、返回入站与 `LastUpdate` 均无残留。
  - 新增 `database/usage_reset_affected_test.go`（复用既有 `forEachBackend`/`openUsageBatchDB`）：双库验证缺 usage 的现有客户可补建并保留 legacy total/online；缺失客户目标、同一块重复 ID 均返回精确安全固定错误且事务回滚后中间状态不变；正常已有 usage 目标重置为 cycle+1、base=total。
- 红绿日志：原红 `red-usage-reset-service-child.log`、`red-usage-reset-batch-child.log`、`red-usage-reset-db.log`；修复后对应 `green-usage-reset-service-child.log`、`green-usage-reset-batch.log`、`green-usage-reset-db.log`。
- 最终定向验证（`umask 077`，`GOPROXY=off`，私有 PG17 17.10 UTF8/C 仅 Unix socket、`listen_addresses=''`、`fsync/synchronous_commit/full_page_writes=on`，真实 `SUI_TEST_PG_DSN` 传入不回显；未跑整包/容量/面板/VM/网络/其他模块）：
  - `go test -race -count=1 -v ./service -run '^(TestClientDepletion(UsageResetAffectedDualBackend|BatchFailureRollbackDualBackend|BatchBoundsDualBackend|NormalAndBoundaryDualBackend)|TestClientSelectionBatchPatchRenewResetDeleteAndIdempotency|TestResetUsageThroughTheClientForm|TestResetUsageCountsTrafficArrivingWhileOpen|TestPeriodicReset(ReenablesAndAnnounces|RollsTrafficForward)|TestUsageConcurrentAccountingAndReset|TestTrafficAccountingCycleResetInterleaveBothBackends|TestDepleteUsesUsageNotLegacyColumns)$' -timeout 300s` → 全部 PASS，`ok github.com/alireza0/s-ui/service 11.630s`，无 DATA RACE（`final-usage-reset-service.log`）；包含原批量 reset、单客 reset 表单/并发、501 跨块批量、`TestTrafficAccountingCycleResetInterleaveBothBackends` 双库真实子进程 marker、`TestUsageConcurrentAccountingAndReset` 双库。
  - `go test -race -count=1 -v ./database -run '^(TestResetClientUsageBackfillsExistingAndRejectsShortChunks|TestOldSampleUsageBackfillProjectionAndIdempotentReplay)$' -timeout 180s` → SQLite/PostgreSQL 全部 PASS，`ok github.com/alireza0/s-ui/database 2.265s`（`final-usage-reset-database.log`）；旧库重放/backfill 幂等与 reset 行为保持。
  - 无 PG 负对照：`env -u SUI_TEST_PG_DSN go test -race -count=1 -v ./service -run '^(TestClientDepletionUsageResetAffectedDualBackend|TestClientDepletionBatchFailureRollbackDualBackend|TestClientDepletionBatchBoundsDualBackend)$' -timeout 180s` → 全部 PASS，`ok github.com/alireza0/s-ui/service 5.249s`（`final-usage-reset-no-pg.log`），各场景 SQLite pass，PostgreSQL 均显式标记 `skip reason=pg_dsn_unset`，外层标记校验按预期接受并可见 PG 缺失。
  - 构建/差异检查与 PG 停止：见 `final-usage-reset-build.log`、`final-usage-reset-diff-check.log`、`final-usage-reset-pg-stop.log`；私有集群已停止。

### 31.4 边界与风险

- 本修复只在共享 `ResetClientUsage` 按块核对真实 `RowsAffected`，不改 `EnsureClientUsageForClients`、`ResetAllClientUsage`、schema、锁序或外层事务；有事务调用者（全部生产路径）在错误时回滚整批，无事务旧直接调用在后续块失败时前块可能已各自提交，不宣称整批原子性。
- 所有生产调用者均经审计为唯一、存在、同事务 ID；实现不复制/排序/跨块去重集合，因此若未来出现新的非生产直接调用在**不同块**传入同一 ID，本函数不会识别跨块重复并可能重复推进两次（同块重复会被 RowsAffected 校验拒绝）；调用方契约仍是提供唯一可靠 ID，若需要防御任意恶意重复输入应在明确写区另做契约评估。
- 未实测整包/容量/面板/VM/386/真实驱动断连/无触发器生产数据路径；私有 PG17 已停止，旧 9745960 日志全部保留，新日志均位于 ignored `tmp/06d-logs/`。

## 32. 06D 补单：ResetAllClientsTraffic 冻结锁定、精确更新与提交语义

### 32.1 起点、调用者与写区

- 起点：`249e87b286c459941d3e2a5f03c9c899314873fe`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并；integration 另取此冻结 SHA）。本轮仅改 `service/client.go` 内 `ResetAllClientsTraffic` 及直接私有 helper、新增 `service/client_reset_all_transaction_test.go`、本文件；未改 `database/`（含 `database.ResetAllClientUsage` 导出函数、`ResetClientUsage`、schema）、api、cron、旧测试、05、计费消费者或其他模块。
- 真实调用核对：仅 `cronjob/resetTrafficJob.go`（自动调度）与 `api/apiService.go` 的 `ResetTraffic`（手工触发）调用 `ResetAllClientsTraffic()`，无调用方事务参数；方法保留无参签名并自建单事务。cron 在成功后才会更新客户端入站用户并推进 `SetGlobalResetLast`；若后续“下次时间另写”失败导致重复重置，以及 05 核心刷新失败后的对账，均为后续依赖，本单未接线、不宣称已修。旧 `TestResetAllClientsTrafficReturnsReenabledInbounds` 及上一轮 06D 定点功能均未回退。
- 原有风险：旧实现先读 `enable=false` 的 ID 与入站，再调用全表 `EnsureAllClientUsage`、宽条件 `UPDATE clients SET enable=true`、全表 `ResetAllClientUsage`（内部再次 `EnsureAllClientUsage`），并在事务内提前 `atomic.StoreInt64(&LastUpdate, dt)`；无客户行锁/冻结集合，提交失败仍提前发布，宽 UPDATE 与后续重算目标可能和已读禁用集合/返回入站不一致。

### 32.2 原红证据（旧实现，保留于 ignored `tmp/06d-logs/`）

- `red-reset-all-guards-child.log`（SQLite + PostgreSQL，触发器仅跳过指定行，真实执行旧 `ResetAllClientsTraffic`）：
  - 501 客户第二块 `client_usage` 更新被静默跳过：旧实现仍返回 501 入站、发布 `LastUpdate`、提交 reset 审计、500 个周期推进与 1 个未推进，客户端启用状态与 usage 局部不一致；未按块校验 `RowsAffected`。
  - 指定禁用客户 `clients` enable 更新被静默跳过：旧宽 UPDATE 忽略 `RowsAffected` 短少，仍提交审计/LastUpdate/usage 推进并返回入站，该客户实际仍未启用。
  - `ResetTrafficJob` 审计插入被静默跳过：旧 `tx.Create` 未核对 `RowsAffected`，提交客户启用/usage 周期/`LastUpdate` 但审计缺失。
  - 审计插入真实报错时旧实现返回原始数据库错误而非固定安全 `DB_ERROR`（事务虽回滚，错误文本未受控）。
  - 提交接缝故障与真实 `tx.Commit()` 后 sentinel：旧实现使用 `db.Transaction` 直接提交，未调用 `clientResourceCommit`（seam calls=0），仍返回成功/入站并发布 `LastUpdate`。**此处旧红只证明未命中提交 seam，不等于观察到真实数据库 Commit 失败**；新实现才通过共享提交 helper 覆盖提交错误/回报丢失。
- `red-reset-all-semantics-child.log`（SQLite + PostgreSQL）：501 混合客户上旧宽 UPDATE 影响 351 行（期望只精确更新 151 个禁用幸存者）；返回入站顺序不稳定（旧 map union）；PostgreSQL 有序客户锁语句 0（期望 2 块 400/101，覆盖 501 个冻结 ID）；旧审计 Create 在真实记录器下无批次信息；全空闲/零客户在旧实现本就不产生审计（新实现保留该基线）。
- `red-reset-all-new-client-child.log`（真实 PostgreSQL 17，读集合与首写之间暂停）：旧实现没有在首写前取得有序客户行锁；暂停期间提交的新客户被旧全表 Ensure/Reset 修改并创建 usage，未留在下轮。
- `red-reset-all-concurrent-disable.log`（私有临时红用例，已从最终树移除）：暂停旧实现于禁用 ID 读取与首写之间，并发禁用另一活跃客户后，旧宽 UPDATE 重新命中并将其启用，但返回入站未含该客户入站，审计/入站与实际启用不一致且并发禁用被覆盖。

### 32.3 最小生产修复（仅 `service/client.go`）

- 事务所有权与提交：`ResetAllClientsTraffic` 仍无参，读取全局 DB 后自建事务；业务在 `resetAllClientsTrafficTx` 执行。全部成功才复用 `clientCommitResourceTxOutcome` 提交；提交错误经真实回滚归类 `DB_ERROR`，回滚失败/结果不明归类 `COMMIT_UNCERTAIN`。只有确认 Commit 成功后才在 `auditNeeded` 时发布 `LastUpdate` 并返回入站；提交失败/不确定返回空入站、不发布，真实提交后故意返回 sentinel 的错误走 `COMMIT_UNCERTAIN`（不可盲重试）。不新增全局互斥、分次提交或事务外写入。
- 冻结与锁：先单次查询全部现有客户主键（`ORDER BY id ASC`，PK 天然唯一有序，不重复 map/sort），在首写前复用 `lockClientResourceRows` 按既有 `dataQueryChunk=400` 升序分块持有 PostgreSQL `FOR UPDATE` 行锁（SQLite 依赖 `_txlock=immediate` 串行写）。锁后调用复用 `loadLockedClientRows(tx, lockedIDs, "id, enable, up, down", "1 = 1")` 以新 SELECT 按确切锁定 ID 复验存活客户及当前状态；本轮后插入的新客户不在冻结集合内，已删/未锁客户不处理、不复活；后续仅操作这些确切 ID。
- 审计条件与启用：以复验后的存活行计算旧语义等价条件 `auditNeeded = 任一存活客户 enable=false 或 当期用量>0`；当期用量优先取现有 `client_usage` 的 `(total_up-base_up)+(total_down-base_down)`，缺失 usage 时按旧 Ensure 语义取 legacy `up+down`。仅对复验为禁用的确切存活 ID 加载入站关系（`loadClientInboundIDs`）并经 `normalizeUintList` 排序去重，作为返回入站；随后复用 `updateClientRowsByID` 仅更新这些禁用 ID 的 `enable=true`（逐块校验 `RowsAffected == 目标数`），不触碰备注/名称/其他字段，保护并发编辑；已启用有量/空闲客户端不重复写 enable。
- 用量重置：仅对冻结后复验的存活目标 ID 调用一次 `database.ResetClientUsage(tx, targetIDs)`（复用其内部 `EnsureClientUsageForClients` 按 legacy total+up/down 补建缺失 usage、base=total、cycle+1 及分块 RowsAffected 校验；不再调用全表 `EnsureAllClientUsage` 或 `ResetAllClientUsage`，无重复 Ensure、无逐人查询/无界 IN）。每个存活目标（含有量、空闲、禁用）周期恰进一次，基线=累计，总量与在线时间不变；缺失 usage 的客户按 legacy 总量+当期补建后归零当期并保留总量/在线。
- 审计与失败回滚：仅 `auditNeeded` 为 true 时插入一条 `ResetTrafficJob`/`clients`/`reset`/`"all"` 审计，复用 `insertClientChanges` 校验 `RowsAffected==1`；全空闲/零客户不插入审计也不发布 `LastUpdate`。任何锁/读取/更新/usage/审计/提交失败均由拥有事务整笔回滚；错误统一安全分类，不泄露原始 SQL/参数/DSN。

### 32.4 新测试、证据与最终验证

- 新增 `service/client_reset_all_transaction_test.go`（复用 06D 已有子进程严格标记校验、`withClientTxnBarrier`/`clientTxnRunProductionHolderEditor`/`clientTxnObserveWait`/`clientTxnEmitEvidence`、SQL 记录器、触发器、只读新连接等能力，未复制第二套框架；旧测试文件未改）：
  - 双库语义 `TestResetAllClientsTrafficSemanticsDualBackend`：`reset_all_scale_mixed`（501 客户跨 400/101 两块，混合有量/空闲/禁用/缺 usage/legacy 正负当期、多个共享/重复入站关系、legacy 字段保留、精确更新/审计 RowsAffected、PG 有序锁 SQL、SQL 总数有界无 N+1、第二轮全空闲不重复审计/`LastUpdate` 且每客户周期再恰进一次）、`reset_all_all_idle`（无审计/LastUpdate，周期各进一次、缺失 usage 保留 legacy 总量在线）、`reset_all_zero_clients`。
  - 双库失败 `TestResetAllClientsTrafficGuardsDualBackend`：`usage_later_chunk_rollback`（501 客户第二块 usage 更新局部短少后前块 400 usage、客户启用、审计、入站与 `LastUpdate` 全回滚）、`enable_update_skip_rejected`、`audit_insert_skip_rejected`、`audit_insert_error_rolls_back`、`commit_error_rollback`、`commit_ack_lost`（真实 `tx.Commit()` 后 sentinel：seam 恰一次、`COMMIT_UNCERTAIN`、无入站/不发布 `LastUpdate`、只读新连接确认客户/usage/审计已落库、不盲重投）。
  - PG 并发 `TestResetAllClientsTrafficConcurrentPostgres`：`new_client_untouched`（暂停于冻结读与首写之间，新客户未建 usage/未被处理）、`disable_editor_waits`、`delete_editor_waits`、`reverse_disable_revalidated`（编辑方先锁并提交禁用，生产等待后复验并重新启用/返回入站；删除不复活；保护并发编辑）；三条锁等待证据由既有观察器核验同库、唯一 blocker=实际 holder、holder XID、`Lock`/`transactionid`、真实等待 SQL 分类（`clients_id_lock_for_update` / `clients_update` / `clients_delete`）、`clients` 表锁模式（`RowShareLock` / `RowExclusiveLock`），有界观察、释放收齐后移除回调。
- 原红全部保留（`red-reset-all-guards-child.log`、`red-reset-all-semantics-child.log`、`red-reset-all-new-client-child.log`、`red-reset-all-concurrent-disable.log` 及首次夹具修正记录 `*-r1.log`）；旧 9745960 日志未覆盖。
- 最终定向命令（`umask 077`，`GOPROXY=off`，私有 PG17 17.10 UTF8/C 仅 Unix socket、`listen_addresses=''`、`fsync/synchronous_commit/full_page_writes=on`，预核非空 `SUI_TEST_PG_DSN` 不回显）：
  - `go test -race -count=1 -v ./service -run '^(TestResetAllClientsTraffic(SemanticsDualBackend|GuardsDualBackend|ConcurrentPostgres|ReturnsReenabledInbounds)|TestClientDepletion(TransactionRollbackAndPublishDualBackend|NormalAndBoundaryDualBackend|BatchBoundsDualBackend|BatchFailureRollbackDualBackend|UsageResetAffectedDualBackend|SQLiteSilentWriteGuards|ConcurrentEditsAndDeletePostgres|MarkerVerification)|TestDepleteUsesUsageNotLegacyColumns|TestPeriodicResetReenablesAndAnnounces|TestUsageConcurrentAccountingAndReset|TestTrafficAccountingCycleResetInterleaveBothBackends)$' -shuffle=589 -timeout 300s` → 全部 PASS，无 DATA RACE（`final-reset-all-service.log`）；含旧 `TestResetAllClientsTrafficReturnsReenabledInbounds`、上一轮 06D 定点与重置/计费交错用例全部通过。
  - 无 PG 负对照：`env -u SUI_TEST_PG_DSN go test -race -count=1 -v ./service -run '^TestResetAllClientsTraffic(SemanticsDualBackend|GuardsDualBackend|ConcurrentPostgres)$' -timeout 180s` → 全部 PASS（`final-reset-all-no-pg.log`）：双库场景实际运行 SQLite 并显式列出 `postgres:skip:pg_dsn_unset=1`，PG-only 顶层测试外层显式 `SKIP`；普通 SQLite-only 开发不失败。
  - 构建/差异与 PG 停止见 `final-reset-all-build.log`、`final-reset-all-diff-check.log`、`final-reset-all-pg-stop.log`；私有集群已停止。

### 32.5 边界与后续依赖

- 本修复只覆盖 `ResetAllClientsTraffic` 单次调用的冻结/锁/精确更新/审计/提交事务一致性；不拆提交、不新增全局互斥、不改 API/cron/05/计费消费者/schema/数据库函数；不宣称解决 10 万容量、极端并发锁竞争或 cron 调度可靠性。
- 仍存在且未接线的后续项：cron 成功重置后若 `SetGlobalResetLast` 写失败，旧“下次时间”可能保持过期而导致下一轮重复重置；05 核心刷新/入站用户更新失败后的持久对账/重试未接线；核心内存状态与 DB 之间无跨进程事务，调用方需在提交后自行刷新。
- 并发删除路径中 PostgreSQL `client_usage` 具备 `ON DELETE CASCADE`（SQLite 有删除触发器），客户端在提交后删除时其 usage 随删除清理；生产按锁定顺序先处理再被删除，不复活客户行。SQLite 依赖 immediate 整库写锁，无行锁 SQL/等待证据；PG 锁等待证据仅覆盖私有小样本协议。
- 未跑整包、容量矩阵、真实面板/现场库/2095、VM/386、公网外联；未改 `database.ResetAllClientUsage` 导出函数且无调用者外部事务验证之外的新契约；私有 PG17 已停止，所有证据位于 ignored `tmp/06d-logs/`。

## 33. 06 全局定时重置与下次触发时间同事务防重

### 33.1 起点、写区、原红与调用边界

- 起点：`018d7763caf45ff4255125d0ed00642971f0b730`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。仅改 `cronjob/resetTrafficJob.go`、`service/client.go` 重置相关、`service/setting.go` 的 globalReset/Last 与调度写互斥、新增 `service/reset_schedule_transaction_test.go`、`cronjob/reset_traffic_job_test.go`、本文件；未新增表、未改 schema/database/消费者/核心重启/历史归属/流量结算文件，旧手工 `ResetAllClientsTraffic()` 语义保持（立即重置且不动调度边界）。
- 原红 `tmp/06d-logs/red-global-reset-setting-failure.log`（SQLite，旧 `ResetTrafficJob.Run`，对 `settings.globalResetLast` 更新注入 `RAISE(ABORT)`）：旧流程先由 `ResetAllClientsTraffic()` 独立提交清零/启用/审计/`LastUpdate`，随后才写 `globalResetLast`；写失败后边界仍是到期旧值，下一 tick 再次清零，已提交后到达的新流量 `130/20` 在重复重置后 `cycle=2` 丢失，且 `globalResetLast` 未推进。此为旧“先清零后写边界”路径的直接原红。
- 调度写互斥与校验（`service/setting.go`）：新增事务级 PostgreSQL advisory lock（`pg_advisory_xact_lock`）及 SQLite 依赖现有 `_txlock=immediate` 写事务串行化的 `lockGlobalResetScheduleTx`；`SettingService.Save` 涉及 `globalReset` 时若在基础 DB 上先自建事务，随后与 `SetGlobalResetLast`、定时 tick 共用该 DB 锁。新增 `getGlobalResetSettingTx`/`setGlobalResetSettingTx` 按确切行读写并校验 `RowsAffected`（缺失时按需要创建、静默跳过或错误返回固定安全错误），`Save` 修改 `globalReset` 时以同事务清 `globalResetLast=0`，调度变更/Kill 旧边界不会被旧值覆盖；保护键与旧设置行为保持。

### 33.2 生产修复

- `service/client.go` 新增 `ScheduledGlobalResetResult` 与 `RunScheduledGlobalReset(now)`：单个数据库事务内先取得调度互斥锁，再读取 `globalReset`/`globalResetLast`；停用/空 schedule 直接返回 disabled，不写不重置；无效 spec 返回 invalid（不落任何变更）；`globalResetLast==0` 时仅计算并持久化首个边界，提交后才返回 armed，不重置客户；未到期返回 waiting；到期时在**同一事务**调用既有 `resetAllClientsTrafficTx`（复用已交付的冻结升序客户行锁、锁后新语句复验、精确启用、目标 `database.ResetClientUsage`、单条 reset/all 审计及 RowsAffected 校验），再同一事务推进到 `schedule.Next(now)`，经既有 `clientCommitResourceTxOutcome` 提交；只有确认 Commit 成功后才按审计条件发布 `LastUpdate` 并返回有序入站。跨多个错过的周期只重置一次并推进到最近未来边界；设置写失败/审计失败/重置失败整笔回滚连 `LastUpdate`/入站/客户/usage/审计一起撤销；提交未知返回 `COMMIT_UNCERTAIN`、无入站、不发布，不盲重试；并发 tick/重启/设置更新均经数据库事务锁串行化（非仅进程锁）。
- `cronjob/resetTrafficJob.go`：`Run` 改为调用 `run()`，由服务层原子判定/推进；仅 armed 记录下次时间，reset 结果在提交后更新核心入站用户（沿用 `UpdateInboundsUsers`，不重启核心），核心更新失败显式 `logger.Error` 返回错误并注明需后续持久核心对账，因边界已在同事务推进，后续 tick 不会重复清零；保留初次仅设置、停用、跨多期一次、手工 API 原语义及既有日志格式。

### 33.3 测试与定向验证

- 新增 `service/reset_schedule_transaction_test.go`（复用 06D 子进程严格父标记校验、双库夹具、barrier/锁观察、触发器、只读新连接）：
  - `TestScheduledGlobalResetSemanticsDualBackend`（SQLite/PostgreSQL 全 PASS）：`schedule_arm_due_restart_new_traffic`（首次仅 arm、未到期等待、到期提交后重启新实例不重复、新流量保留）、`missed_periods_disabled_change_manual`（跨多期一次、变更清旧边界、off 停用无重置、手工重置不改调度边界）、`settings_write_failure_rollback`（`globalResetLast` UPDATE 静默跳过/报错两种故障均完整回滚客户/usage/审计/`LastUpdate`/边界，去 trigger 后重试恰一次）、`commit_error_and_lost_ack`（提交错误回滚；真实 `tx.Commit()` 成功后 sentinel 返回 `COMMIT_UNCERTAIN`、无入站/不发布、只读新连接看到已提交状态与未来边界）、`core_update_failure_no_duplicate`（已提交后核心更新失败可观测、边界已推进、后续 tick 不重复）、`settings_change_clear_failure_rolls_back`（清旧边界静默失败回滚旧调度）、`concurrent_ticks_serialized`（双库并发 tick 仅一次重置/一条审计）。
  - `TestScheduledGlobalResetConcurrentPostgres`（真实 PG17）：`advisory_waiter_ticks_single_reset`（外部事务持有 advisory lock，两个真实 tick 在 `pg_stat_activity` 显示 Lock/advisory wait 且阻塞者为 holder；释放后恰一次 Reset + 一次 Waiting，cycle=1/audit=1）、`schedule_change_waits_for_tick`（tick 持有调度锁并被真实客户行锁暂停期间并发 Save 新调度阻塞在 advisory lock；释放后 tick 提交旧轮，Save 再更新新 schedule 并清边界为 0，旧 tick 未覆盖新边界，下一 tick 按新调度 arm）。
- 新增 `cronjob/reset_traffic_job_test.go`：`TestResetTrafficJobSettingFailureRollsBackAndDoesNotRepeat`（原红转绿：设置写失败整笔回滚、重试一次、新流量不被二次清零）、`TestResetTrafficJobCoreUpdateFailureAfterCommitDoesNotRepeat`（提交后核心更新失败由 `run()` 返回错误、DB 重置/未来边界/审计已提交且后续 tick 不重复）。
- 最终定向（`umask 077`，`GOPROXY=off`，预核非空 `SUI_TEST_PG_DSN` 不回显，PG17 UTF8/C 私有 socket、禁 TCP、三项持久性全开；未跑整包/容量/面板/VM/外联）：
  - `go test -race -count=1 -v ./service -run '^(TestScheduledGlobalReset(SemanticsDualBackend|ConcurrentPostgres)|TestResetAllClientsTraffic(ReturnsReenabledInbounds|SemanticsDualBackend|GuardsDualBackend)|TestSave(ClearsArmedResetOnScheduleChange|RejectsInvalidGlobalReset|RejectsProtectedSettings)|TestGetAllSettingWithholdsProtectedSettings|TestSaveStillWritesOrdinarySettings|TestResetSettingsKeepsBookkeepingRows)$' -shuffle=589 -timeout 240s` → 全部 PASS（`final-scheduled-reset-service.log`）。
  - `go test -race -count=1 -v ./cronjob -run '^(TestResetTrafficJob.*|TestCronJob.*)$' -timeout 120s` → 全部 PASS（`final-scheduled-reset-cronjob.log`）。
  - 无 PG 负对照：`env -u SUI_TEST_PG_DSN go test -race -count=1 -v ./service -run '^TestScheduledGlobalReset(SemanticsDualBackend|ConcurrentPostgres)$' -timeout 180s` → 全部 PASS（`final-scheduled-reset-no-pg.log`），SQLite 实际运行并通过、PostgreSQL 场景显式 `skip reason=pg_dsn_unset`、PG-only 顶层外层显式 `SKIP`。
  - `go build ./...`、`git diff --check` rc=0（`final-scheduled-reset-build.log`、`final-scheduled-reset-diff-check.log`）；私有 PG17 已停止（`final-scheduled-reset-pg-stop.log`）。原 9745960 等历史日志均保留。

### 33.4 边界与后续依赖

- 本单确保“到期边界核验+本轮重置+推进下次触发时间”在一个数据库事务提交；核心入站用户刷新仍在提交后执行（不把核心内存纳入 DB 事务），已提交但核心更新失败或进程在提交后退出时，DB 重置与未来边界已落库不会重做，但核心旧用户列表的持久对账/恢复仍待后续接线（日志 `logger.Error ... core reconciliation required` 为观测点，不改核心重启/05）。`COMMIT_UNCERTAIN` 只返回错误不更新核心/`LastUpdate`，由后续核验处理。
- `globalReset` 调度变更、停用、下次时间写均与 tick 经 DB 锁/事务互斥；未改 `ResetSettings` 等其他设置删除路径的并发语义，重置设置与定时 tick 同时发生不在本轮保证范围。SQLite 依赖 `_txlock=immediate`，无 advisory/行级等待证据；PG advisory 等待证据仅小样。未测试真实跨机多进程、长时间调度边界漂移、整包/容量/现场/面板/VM，未修改任何生产消费者或新表。

## 34. 06 定时全局重置的核心应用登记、失败恢复与 ResetSettings 互斥

### 34.1 起点、写区与原红

- 起点：`e46e51870b9d803dd6bec81d3db80aca0af0f992`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。仅改 `service/client.go` 定时重置路径、`service/setting.go` 调度互斥与 `ResetSettings`、`cronjob/resetTrafficJob.go`、`service/reset_schedule_transaction_test.go`、`cronjob/reset_traffic_job_test.go`、本文件；未新增表、未改全局 `RegisterCoreApplyTx`/`PublishCoreApply`/重试版本机制、未切计费消费者、未全量重启或触碰历史归属/结算文件。
- 原红 `tmp/06d-logs/red-reset-settings-lock.log`（PG17）：外部事务锁住客户行使定时 tick 持有调度 advisory lock 并阻塞在客户锁时，并发 `SettingService.ResetSettings()` 绕过了调度互斥锁直接删除 settings（观察不到 advisory waiter，提前完成）；按任务要求实测确认冲突后才在该入口补同一互斥。

### 34.2 生产修复

- `service/client.go` `RunScheduledGlobalReset` 到期分支：在同一重置事务内、写完全局边界后最后一笔数据库操作调用现有 `RegisterCoreApplyTx(tx, CoreApplyRequest{InboundIDs: inboundIDs})`（仅当有真实被重新启用的入站受影响时登记），随后通过 `clientCommitResourceTxOutcome` 提交。登记失败/事务回滚时客户、usage、审计、`LastUpdate`、`globalResetLast` 全部撤销；提交回报丢失返回 `COMMIT_UNCERTAIN` 且不返回已登记 handle/不发布核心；确认提交成功后才发布 `LastUpdate` 并调用现有 `PublishCoreApply(handle)`，结果随 `ScheduledGlobalResetResult.CoreApply/CoreApplyResult` 返回。`db.Transaction`/旧手工 `ResetAllClientsTraffic()` 与 API 手工路径保持原语义（仍由调用方执行 `UpdateInboundsUsers`），未在事务内做慢运行时操作。
- `cronjob/resetTrafficJob.go`：删除提交后再次调用 `UpdateInboundsUsers` 的双执行路径；`run()` 仅检查已发布结果：`CoreApplyResult.State=="failed"` 时记录 `core apply failed; RetryCoreApply reconciliation required` 并返回错误，pending 记录可重试告警，随后按既有日志记录成功重置；待恢复的版本保留在既有 `coreApplyState` 的设置行中，由现有 `RetryCoreApply` 补应用，不重复执行重置或重新登记新版本。
- `service/setting.go`：`ResetSettings` 改为事务内先取得与定时 tick/调度保存相同的全局重置调度锁（PG advisory，SQLite immediate），再删除设置但保留 `version`/`coreApplyState`，避免并发删除绕过调度互斥。

### 34.3 测试与定向验证

- `service/reset_schedule_transaction_test.go` 更新/新增：
  - 语义双库场景 `core_apply_registration_failure_rolls_back`：coreApplyState 写入故障使整个重置事务回滚（客户/usage/审计/边界/`LastUpdate` 不变），移除故障后重试一次成功，登记一个含真实 InboundIDs 的 pending core apply 版本，后续 tick 不再重复。
  - `TestScheduledGlobalResetConcurrentPostgres` 新增 `reset_settings_waits_for_tick`：PG 实测 `ResetSettings` 阻塞在 tick 持有的 advisory lock（观察 `pg_stat_activity` 唯一 blocker），tick 提交保留 pending core apply 后 ResetSettings 才清理 globalReset/globalResetLast；原红转绿。
  - 新增 `TestScheduledGlobalResetCoreApplyRecoveryBothBackends`（SQLite/PostgreSQL，真实 `setupProductionApplyCore` 启动核心与真实 VLESS 入站）：
    - `apply_failure_then_retry`：用现有 `coreApplyApplyHook` 使首次发布失败，确认结果 `failed`、重置/边界/审计/`LastUpdate` 已提交且 pending 版本保留；下一 tick 只 waiting 不重登记/不增版本；写入新流量后清除故障，`RetryCoreApply` 将同一 pending 版本应用为 `applied`，总计/基线/周期/审计保持仅一次、新流量不丢。
    - `lost_commit_ack_pending_retry`：真实 `tx.Commit` 成功后注入 sentinel 返回 `COMMIT_UNCERTAIN`、无返回 handle/入站/不发布 `LastUpdate`；只读新连接核实已提交客户/usage/审计/未来边界与 pending core apply 版本；新流量后 `RetryCoreApply` 只补应用 pending 版本，不重复重置且不清新流量。
- `cronjob/reset_traffic_job_test.go`：设置写失败原红转绿测试保持；核心登记失败测试改为验证登记故障整笔回滚后重试一次、pending core apply 保留、重启/后续 tick 不重复、新流量保留。
- 最终定向（`umask 077`，`GOPROXY=off`，预核非空 `SUI_TEST_PG_DSN` 不回显，PG17 UTF8/C 私有 socket 禁 TCP 三项持久性全开）：
  - `go test -race -count=1 -v ./service -run '^(TestScheduledGlobalReset(SemanticsDualBackend|ConcurrentPostgres|CoreApplyRecoveryBothBackends)|TestResetAllClientsTraffic(ReturnsReenabledInbounds|SemanticsDualBackend|GuardsDualBackend)|TestSave(ClearsArmedResetOnScheduleChange|RejectsInvalidGlobalReset|RejectsProtectedSettings)|TestResetSettingsKeepsBookkeepingRows)$' -shuffle=589 -timeout 300s` → 全部 PASS（`final-core-reset-service.log`）。
  - `go test -race -count=1 -v ./cronjob -run '^(TestResetTrafficJob.*|TestCronJob.*)$' -timeout 120s` → 全部 PASS（`final-core-reset-cronjob.log`）。
  - 无 PG 负对照：`env -u SUI_TEST_PG_DSN go test -race -count=1 -v ./service -run '^(TestScheduledGlobalReset(SemanticsDualBackend|ConcurrentPostgres)|TestScheduledGlobalResetCoreApplyRecoveryBothBackends)$' -timeout 180s` → SQLite 实际通过、PostgreSQL 场景显式 skip/SKIP，无失败（`final-core-reset-no-pg.log`）。
  - `go build ./...`、`git diff --check` rc=0（`final-core-reset-build.log`、`final-core-reset-diff-check.log`）；私有 PG17 已停止（`final-core-reset-pg-stop.log`）；原 9745960/e46e518 历史红绿日志均保留。

### 34.4 边界与未完成

- 核心应用登记与重置、边界推进同事务：登记故障会回滚整轮重置；发布/应用失败不回滚已提交 DB 重置与未来边界，pending 版本由现有 `RetryCoreApply`/核心重启路径补应用（本单不新增强制恢复调度或新表），需后续把 retry 调度与 05 对账接线明确纳入运维/启动路径；不宣称已实现自动跨进程恢复调度或面板 UI 对账。
- `cronjob` 的失败/pending 通过日志和 `run()` 错误可观测；`Run()` 仍不向上层返回错误（保留旧 cronjob 接口）。提交丢确认时 DB reset/next/pending core apply 已提交但服务返回 `COMMIT_UNCERTAIN` 且不发布 `LastUpdate`，面板 `LastUpdate` 可能需后续核对。
- 手工 `ResetAllClientsTraffic()` API 仍走原返回入站 + `UpdateInboundsUsers` 语义，不改为同事务登记；`ResetSettings` 仅补调度锁互斥，其他设置并发删除语义未扩大。SQLite 依赖 immediate 写锁，无 advisory 等待证据；未跑整包/容量/面板/VM/外网/真实多主机，私有 PG 仅小样。

## 35. 06 定时重置核心应用版本对账、失败恢复与 ResetSettings 并发锁

### 35.1 起点、写区与原红

- 起点：`e46e51870b9d803dd6bec81d3db80aca0af0f992`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。仅改 78-accounting 写区内的 `service/client.go` 定时重置路径、`service/setting.go` 调度互斥与 `ResetSettings`、`cronjob/resetTrafficJob.go`、`service/reset_schedule_transaction_test.go`、`cronjob/reset_traffic_job_test.go`、本文件；未新增表、未改现有 `RegisterCoreApplyTx`/`PublishCoreApply`/`RetryCoreApply` 版本机制及计费消费者、未全量重启核心或触碰结算/历史归属文件。
- 原红 `tmp/06d-logs/red-reset-settings-lock.log`（PG17）：持有调度 advisory lock 的定时 tick 正值事务中并被客户行锁暂停时，并发 `ResetSettings()` 直接删除 settings（观察不到 advisory 等待者），确实绕过调度互斥；按“实测有冲突只在该入口补同一互斥”在 `ResetSettings` 补事务与同一调度锁，转绿 `green-reset-settings-lock.log`。

### 35.2 生产修复

- 定时重置事务内核登记（`service/client.go`）：`RunScheduledGlobalReset` 到期分支在写入客户/usage/审计/`globalResetLast` 后，若有真实被重新启用的受影响入站，调用现有 `RegisterCoreApplyTx(tx, CoreApplyRequest{InboundIDs: inboundIDs})` 作为提交前最后一笔 DB 操作，随后经 `clientCommitResourceTxOutcome` 提交；登记失败、验证失败或设置/重置失败一起整笔回滚（不产生客户变更、审计、`LastUpdate`、未来边界或核心版本）。确认 Commit 成功后才按原有条件发布 `LastUpdate` 并调用现有 `PublishCoreApply(handle)`；`ScheduledGlobalResetResult` 返回 `CoreApply` handle 与 `CoreApplyResult`。提交回报丢失（真实 Commit 后返回 `COMMIT_UNCERTAIN`）不返回入站/handle、不发布 `LastUpdate`、不发布核心，已提交的 pending 版本留待 `RetryCoreApply` 核对补应用。
- 去除双执行（`cronjob/resetTrafficJob.go`）：不再在提交后调用 `UpdateInboundsUsers`；`run()` 只读取服务层返回的 `CoreApplyResult`：`failed` 时记录 `reset committed; core apply failed; RetryCoreApply reconciliation required` 并返回错误，`pending` 时记录需 `RetryCoreApply` 的告警，成功则保持原日志/时间推进语义。手工 `ResetAllClientsTraffic()` + API `UpdateInboundsUsers` 原语义未改；不在事务内做慢运行时变更。
- `ResetSettings`（`service/setting.go`）：改为事务内先取得与定时 tick/调度保存相同的 DB 调度锁（PG advisory/SQLite immediate），再删除除 `version`/`coreApplyState` 外的设置行，避免并发删除绕过互斥并保留 core apply 版本状态。

### 35.3 测试与验证

- `service/reset_schedule_transaction_test.go`：原 `core_update_failure_no_duplicate` 场景更新为 `core_apply_registration_failure_rolls_back`（双库）：对 `coreApplyState` 写入注入故障使整笔定时重置事务回滚（客户/usage/审计/边界/`LastUpdate` 不变），故障解除后重试一次成功并登记一个含真实入站 ID 的 pending core apply 版本，后续 tick 不重复登记/重置。
- `TestScheduledGlobalResetConcurrentPostgres` 增加 `reset_settings_waits_for_tick`：外部客户行锁使 tick 持有调度 advisory lock 并阻塞，并发 `ResetSettings` 经 `pg_stat_activity` 观察确实阻塞在该 holder 的 advisory lock 上；释放后 tick 提交保留 pending core apply，`ResetSettings` 随后清除 globalReset/globalResetLast 并保留 `coreApplyState`，重置周期仍恰一次。
- 新增 `TestScheduledGlobalResetCoreApplyRecoveryBothBackends`（SQLite/PG，复用真实 `setupProductionApplyCore` 与真实 VLESS 入站）：
  - `apply_failure_then_retry`：通过既有 `coreApplyApplyHook` 使首次发布失败，确认 DB 重置/边界/审计/`LastUpdate` 已提交且结果为 `failed`、待处理版本保留；下一 tick 仅等待不重登记/不新增版本；写入新流量、解除故障后 `RetryCoreApply` 只把同一 pending 版本补应用为 `applied`，usage/审计保持一次且新流量未被二次清零。
  - `lost_commit_ack_pending_retry`：真实 `tx.Commit` 成功后注入 sentinel 返回 `COMMIT_UNCERTAIN`、无入站/不发布 `LastUpdate`/不发布核心；只读新连接核实客户、usage、审计、未来边界及 pending core apply 版本已落库；新流量不被清零，`RetryCoreApply` 仅补应用该版本一次，不重复重置。
- `cronjob/reset_traffic_job_test.go`：核心登记失败测试更新为整笔回滚、重试一次、pending core apply 保留、重启 tick 不重复及新流量保留；设置写失败原红测试继续通过。
- 最终定向（`umask 077`、`GOPROXY=off`、预核非空 `SUI_TEST_PG_DSN` 不回显、PG17 UTF8/C 私有 socket 禁 TCP 三持久性全开；不跑整包/容量/现场/面板/VM/外网）：
  - `go test -race -count=1 -v ./service -run '^(TestScheduledGlobalReset(SemanticsDualBackend|ConcurrentPostgres|CoreApplyRecoveryBothBackends)|TestResetAllClientsTraffic(ReturnsReenabledInbounds|SemanticsDualBackend|GuardsDualBackend)|TestSave(ClearsArmedResetOnScheduleChange|RejectsInvalidGlobalReset|RejectsProtectedSettings)|TestResetSettingsKeepsBookkeepingRows)$' -shuffle=589 -timeout 300s` → 全部 PASS，`ok github.com/alireza0/s-ui/service 10.930s`（`final-core-reset-service.log`）。
  - `go test -race -count=1 -v ./cronjob -run '^(TestResetTrafficJob.*|TestCronJob.*)$' -timeout 120s` → 全部 PASS，`ok github.com/alireza0/s-ui/cronjob 1.642s`（`final-core-reset-cronjob.log`）。
  - 无 PG 负对照：`env -u SUI_TEST_PG_DSN go test -race -count=1 -v ./service -run '^(TestScheduledGlobalReset(SemanticsDualBackend|ConcurrentPostgres)|TestScheduledGlobalResetCoreApplyRecoveryBothBackends)$' -timeout 180s` → SQLite 场景/核心恢复 SQLite 实际 PASS，PostgreSQL 场景显式 `skip`/`SKIP`（`final-core-reset-no-pg.log`）。
  - `go build ./...`、`git diff --check` rc=0（`final-core-reset-build.log`、`final-core-reset-diff-check.log`）；私有 PG17 已停止（`final-core-reset-pg-stop.log`）。此前 9745960/e46e518 历史证据与原红日志全部保留。

### 35.4 边界与未完成

- 登记失败与重置失败一样整笔回滚；提交成功后的核心发布失败/进程退出只保留 DB 重置、未来边界与 `coreApplyState` pending 版本，本单复用现有 `RetryCoreApply`/核心恢复路径，不新增自动补偿调度器、表或版本机制；核心恢复仍由运维/后续启动对账触发，不宣称自动后台补齐或面板 UI 已显示 pending 状态。
- `COMMIT_UNCERTAIN` 真实提交后无法确认时返回错误且不发布 `LastUpdate`/核心；新连接可核实已提交的 pending 版本并用 `RetryCoreApply` 补应用；面板刷新标记可能滞后，需后续对账。手工 API 路径保持原 `ResetAllClientsTraffic` + `UpdateInboundsUsers` 语义；手工与定时并发重置仍按客户行锁/调度边界各自语义，不在本单统一改造。
- `ResetSettings` 仅在调度写互斥；SQLite 无 advisory 等待证据；核心真实恢复测试使用本地回放假核心/钩子与实际 `RetryCoreApply`，未覆盖真实多主机/外网/容量/整包/面板/VM 与跨进程崩溃瞬间。

## 36. 06 手工全局重置 API 的幂等键、核心应用登记与失败恢复

### 36.1 起点、写区与保留边界

- 起点：`a382f2c5e592b232781b0491a62852fb687f4993`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。仅改 `api/apiService.go` 的 `ResetTraffic`、新增 `service/reset_manual.go`、`service/reset_manual_test.go`、`api/reset_manual_test.go` 与本文件；未改 `service/client.go` 旧 `ResetAllClientsTraffic()` 方法约定、`cronjob/`、全局版本机制、schema/database、计费消费者或前端（`Clients.vue` 带键冻结批量 `resetUsage` 未动）。
- 旧 API 路径为 `ResetAllClientsTraffic()` 提交后，再由 `ResetTraffic` 单独调用 `InboundService.UpdateInboundsUsers(database.GetDB(), inboundIDs)`：核心更新失败时重置已提交，调用方重试会再次清零新累计流量，既不能证明登记/应用与业务原子衔接，也会出现登记和旧调用双执行风险。旧 `ResetAllClientsTraffic()` 仍保留无参签名、返回重新启用入站及调用方自行更新核心的既有服务合同；API 不再走该调用后更新路径。

### 36.2 生产实现

- `api/apiService.go` `ResetTraffic`：
  - 访问权限、路由入口和成功信封保持原样：仍由既有 `/api`（面板会话）与 `/apiv2`（Token）鉴权中间件保护；成功仍为 `jsonMsg(c, "resetTraffic", nil)`（`success=true`、`msg="resetTraffic"`、`obj=null`），业务/应用错误仍为 `jsonMsg(c, "resetTraffic", err)`（HTTP 200、`success=false`）。
  - 无 `Idempotency-Key` 头时执行无键手工全量重置兼容路径；显式提供该头（包括空值、超长或冲突键）时不再回退无键执行。带键请求从认证上下文取真实操作者（面板会话用户名优先，其次 Token 认证写入上下文的用户名），交给服务层按稳定用户行解析；不伪造操作者。API 不再调用 `UpdateInboundsUsers`，避免与事务内登记双执行，也不因单次核心应用失败重启整核。
- `service/reset_manual.go` 新增 `ResetAllClientsTrafficManual(actor string, idemKey *string)`：
  - 复用既有 `resetAllClientsTrafficTx`（冻结升序客户主键、首写前行锁、锁后新 SELECT 复验、精确客户启用更新、目标 `database.ResetClientUsage`、RowsAffected 校验与单条 reset/all 审计）、共享提交 helper `clientCommitResourceTxOutcome` 与既有核心应用机制 `RegisterCoreApplyTx`/`PublishCoreApply`。
  - 业务事务内：执行全量重置；若存在真实被重新启用入站，读取/锁定现有 `coreApplyState` 预测下一版本号，先写幂等记录，再用 `clientRegisterCoreApplyTx`（包内既有安全错误映射）将 `CoreApplyRequest{InboundIDs, ExpectedVersion}` 作为**提交前最后一笔数据库操作**登记；仅确认 Commit 成功后才按审计条件发布 `LastUpdate`，并在存在登记版本时提交后调用 `PublishCoreApply`。登记失败、版本校验不一致、配置预校验拒绝或重置/审计/usage 故障均整笔回滚（客户、usage、审计、`LastUpdate`、幂等记录和 core apply 状态不变）。无重新启用入站时仍持久化带键幂等记录（版本 0），不登记核心应用。提交错误经真实回滚确认后返回安全 `DB_ERROR`；提交回报不明返回 `COMMIT_UNCERTAIN`、无结果、不发布核心/`LastUpdate`，不给出盲目重试指引。
  - 核心应用后结果处理：`PublishCoreApply` 返回 `applied`/`noop` 或应用水位已覆盖版本时返回成功；`failed` 返回安全 `CORE_APPLY_FAILED`，`pending`/未确认返回安全 `CORE_APPLY_PENDING`，消息明确说明流量重置已提交（`traffic reset committed`）、需使用既有 `RetryCoreApply` 补应用/对账、不要再次清零流量；已提交的重置与 pending 版本由现有 `coreApplyState` 保留，后续通过既有 `RetryCoreApply` 补应用，不新增后台守护/表或更改版本机制。应用失败时不把失败包装为可安全再走一次重置。
  - 显式 `Idempotency-Key`：使用既有 `clientResourceActor`、`clientIdempotencyKeyFrom`、`clientRequestHash`、`clientIdempotencyReplay`、`clientTryStoredReplayTx`、`insertClientIdempotency` 和 `ClientIdempotency` 表，键作用域为 `(actor_id, idem_key)`，哈希绑定 `kind/action = resetTraffic`（含请求体规范空参数）。同一操作者同一键同动作重放只读取并核对既有记录，不执行重置；若记录含应用版本则用 `CoreApplyResultOf` 核对原结果（已应用成功、失败/未确认仍返回已提交需补应用错误），不会重新应用或再注销新流量。跨操作者同键按独立行隔离可各自执行；跨动作/不同哈希复用同键返回既有 `IDEMPOTENCY_CONFLICT` 且不发生重置；空/超长显式键返回 `IDEMPOTENCY_KEY_REQUIRED`/`INVALID_IDEMPOTENCY_KEY`，缺失稳定操作者用户行返回 `UNAUTHORIZED`，均不回退无键路径；损坏记录返回 `IDEMPOTENCY_CORRUPT`。同一操作者同键并发时以唯一索引与事务回滚保证仅一轮重置/审计/版本提交，其余请求回读并重放原结果。
  - 无键兼容路径复用同一事务内登记/发布/失败分类，但不写 `ClientIdempotency`、不跨请求去重，也不按时间或全局状态猜测是否重放；独立无键调用每次都会重置一次，这是保留的旧接口合同边界（带键调用才提供跨请求幂等）。

### 36.3 测试与验证

- 新增 `service/reset_manual_test.go`（复用 `forEachBackend`/`setupProductionApplyCore`/`saveVLESSClientMany`/`withClientTxnFreshReadDB`/核心故障钩子/触发器/提交 seam）：
  - `TestManualResetCoreApplyRecoveryBothBackends`（SQLite 与私有 PG17 均实际通过）：
    - `keyed_apply_failure_replay_retry`：真实核心 VLESS 入站 + 被禁用客户，`coreApplyApplyHook` 使首次发布失败：重置/启用/usage/审计/`LastUpdate` 已提交，幂等行记录预测版本且 pending 版本保留；同键重放返回 `CORE_APPLY_FAILED` 且不再调用应用/不重置随后新增流量；`RetryCoreApply` 只补应用原 pending 版本，之后同键重放成功且不重复重置/审计。
    - `keyed_lost_ack_replay_retry`：`clientResourceCommit` 真实 `tx.Commit()` 后返回 sentinel：得到 `COMMIT_UNCERTAIN`、无结果、`LastUpdate` 不发布；只读新连接核实客户/usage/审计及 pending core apply 与幂等记录已提交；新流量后同键重放核对为 `CORE_APPLY_PENDING` 且不重置，`RetryCoreApply` 补应用一次后重放成功且新流量保留、审计仅一条。
    - `TestManualResetRegistrationFailureRollsBackBothBackends`：对 `coreApplyState` 写入注入故障，登记失败回滚客户启用/usage/审计/`LastUpdate`/幂等记录与核心版本；移除故障后同键重试一次成功并仅登记一个版本。
  - `TestManualResetKeylessAndKeyValidationBothBackends`：无键连续独立调用各重置一次、无幂等行；显式空键/超长键/缺失操作者分别安全拒绝且不重置、不写幂等行。
  - `TestManualResetSameKeyConcurrentPostgres`：PG17 两并发同操作者同键请求恰好一轮真实重置/一条审计/一条幂等记录，一个执行结果一个重放结果。
- 新增 `api/reset_manual_test.go`（复用 `clientResourceForEachBackend`/`clientResourceServer`/`loginClientResource` 双鉴权与双库夹具）：
  - `TestResetTrafficManualAuthKeylessAndIdempotency`：面板 Cookie 与 API Token 双鉴权无键成功信封保持且各执行一次；同一 admin 操作者跨 Cookie/Token 使用同一显式键只执行一次并重放；同键跨操作者（admin 与第二用户 Token）各自隔离执行、原操作者重放不重置新流量；显式空键被拒绝且不回退无键；客户 action 与 resetTraffic 双向跨动作复用同键均冲突且不改变流量。
  - `TestResetTrafficManualCommittedApplyFailureEnvelope`：在维护模式（核心未运行）下用真实有效 VLESS 入站/禁用客户触发 API 重置：数据库重置已提交且核心应用 pending，API 返回 `success=false` 且消息明确“traffic reset committed / RetryCoreApply / do not reset”；同键再次调用仍返回相同已提交需补应用错误、不再次清零新流量，幂等记录仅一条。
- 保留旧合同验证：`TestResetAllClientsTrafficReturnsReenabledInbounds` 继续通过（旧服务方法未改）。
- 最终定向日志（`umask 077`、`GOPROXY=off`、私有 PG17 UTF8/C Unix socket 禁 TCP 且三项持久性开启，均在 ignored `tmp/reset-manual-logs/`；未跑整包/容量/现场/VM/公网）：
  - `SUI_TEST_PG_DSN=... go test -race ./service -run '^TestManualReset' -count=1 -v -timeout 180s` → PASS，`ok service 3.301s`（`final-service-pg.log`）。
  - `SUI_TEST_PG_DSN=... go test -race ./api -run '^TestResetTrafficManual' -count=1 -v -timeout 180s` → PASS，`ok api 3.560s`（`final-api-pg.log`）。
  - 无 PG 负对照：同样命令去掉 `SUI_TEST_PG_DSN` → SQLite 全部通过、PG 场景显式 skip/SKIP（`final-no-pg-service.log`、`final-no-pg-api.log`）。
  - `go test ./service -run '^TestResetAllClientsTrafficReturnsReenabledInbounds$'`、`go build ./...`、`git diff --check` 均 rc=0（`final-old-contract.log`、`final-build.log`、`final-diff-check.log`）；私有 PG17 已停止（`final-pg-stop.log`）。

### 36.4 边界与未完成

- 无键旧调用仍无跨请求去重：没有显式 `Idempotency-Key` 时无法区分“新一次手工重置”和“上次超时重试”，继续按原独立调用每次执行，不按时间/全局判断猜测；需要防重与故障后核对必须显式带键。
- 带键绑定依赖现有鉴权提供的用户名可解析到真实用户行；旧会话/Token 对应用户已删除或不存在时拒绝且不伪造操作者。跨操作者同键按既有表唯一索引按 actor 隔离，不承诺阻止不同操作者各自执行重置。
- 已提交但核心应用失败/未确认时只保留 DB 状态与 pending 版本并明确报错，由现有 `RetryCoreApply`/运维对账补应用；不新增强制后台重试守护、面板 UI 提示或跨进程崩溃恢复协议；不宣称整核重启恢复。`COMMIT_UNCERTAIN` 后未发布 `LastUpdate`/核心，新连接可核对已提交数据与幂等记录，重同键可核对原结果而不重复清零。
- 旧 `ResetAllClientsTraffic()` 服务方法未改，仍供保留服务调用方沿用原“返回入站、自行更新核心”的合同；API 已切换到事务内登记路径。未改定时任务、全局版本机制、schema、计费消费者、前端 `Clients.vue` 带键批量 `resetUsage`、其它设置删除/调度路径；未测试真实多主机/大容量/现场库/2095/公网。

## 37. 06 手工重置幂等键按路由实际鉴权主体归属与多值头拒绝

### 37.1 起点、写区与原红

- 起点：`7bb97673323500338712868a7bfc6e64d3b5f0de`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。仅改 `api/apiService.go` 的 `ResetTraffic`、`api/reset_manual_test.go` 与本文件；未改 `service/reset_manual.go`/其他服务逻辑、权限中间件、路由、版本机制、schema、计费消费者或前端。
- 原问题：`web/web.go` 在两组路由外层共享会话中间件，而 APIv2 的 `checkToken` 只验证 Token 并写入 `tokenUserKey`；旧 `ResetTraffic` 却先取 `GetLoginUser(c)` 再回退 `tokenUserKey`。因此 `/apiv2/resetTraffic` 同时携带不同用户的合法 Cookie 与 Token 时，带键重置会把幂等记录归到 Cookie 用户名下；`Header.Values("Idempotency-Key")` 多值则直接取 `values[0]`，重复/冲突头被静默接受并执行重置。
- 真实原红（SQLite，`tmp/reset-manual-logs/red-mixed-auth-multi-header.log`，保留未覆盖）：
  - `TestResetTrafficManualMixedCredentialsUseRouteActor`：admin 合法会话 Cookie + operator2（用户 id=2）合法 Token 调用 `/apiv2/resetTraffic`，实际写入的 `client_idempotencies` 行 `ActorId=1`（admin），而非 token 主体 `2`；断言失败。此后同键由 admin 调用会被错误重放、由 operator2 调用会再次执行重置。
  - `TestResetTrafficManualMultipleIdempotencyHeadersRejected`：Token 与面板两组路由上重复同值、冲突不同值及复用既有键的重复 `Idempotency-Key` 多行头都返回 `{"success":true,"msg":"resetTraffic","obj":null}` 并实际执行，而非拒绝零变更。
  - 其余既有行为与预判一致：同一 admin 的 Cookie/Token 共用主体，跨操作者同键相互隔离，跨动作同键冲突，无键每次独立执行，已提交待补应用错误带明确提示。

### 37.2 生产修复（仅 `api/apiService.go` `ResetTraffic`）

- 路由主体选择：显式带键时若 Gin 上下文存在 `tokenUserKey`（仅 APIv2 `checkToken` 写入的已验证 Token 主体），直接以该上下文字符串为 actor，不再回退 Cookie/登录会话；不存在该上下文键时（登录路由没有 Token 鉴权中间件）只使用 `GetLoginUser(c)` 的已验证会话身份。登录路由上即使携带 Token 请求头也不会被信任；不新增认证方式或权限，成功/失败信封与原中间件访问控制不变。
- 多值 `Idempotency-Key`：`Header.Values("Idempotency-Key")` 长度大于 1（重复同值或冲突不同值）时在调用服务层前直接返回 `resetTraffic: multiple Idempotency-Key headers are not allowed; provide exactly one`（HTTP 200、`success=false`），不解析请求头、不触碰数据库、不写幂等记录或重置流量。长度 0 保持无键兼容路径；长度 1 的显式空/非法/冲突键仍由既有服务层规则拒绝，不回退无键。

### 37.3 测试、证据与边界

- 扩展 `api/reset_manual_test.go`：
  - `TestResetTrafficManualMixedCredentialsUseRouteActor`（双库）：admin 合法 Cookie + operator2 合法 Token 在 `/apiv2/resetTraffic` 带键重置，幂等行恰好归属 operator2 且非 admin；随后 admin 同键执行自己的重置（周期/基线按新流量前进）、operator2 同键只重放不重置新流量；面板 `/api/resetTraffic` 带 admin Cookie + operator2 Token 头按 admin 登录身份落库，之后 operator2 同键在 APIv2 执行独立重置，证实登录路由不信任未验证 Token 头。
  - `TestResetTrafficManualMultipleIdempotencyHeadersRejected`（双库）：Token 与面板路由上重复同值、冲突不同值、重复既有键五类多值请求全部明确失败；流量周期/基线/总量与幂等行数保持请求前状态，已有单键记录未被改写。
  - 同文件既有 `TestResetTrafficManualAuthKeylessAndIdempotency`、`TestResetTrafficManualCommittedApplyFailureEnvelope` 继续覆盖无键双鉴权兼容、跨操作者/跨动作隔离、非法/空键拒绝、同键重试不再次清零及已提交应用失败信封。
- 定向验证（`umask 077`、`GOPROXY=off`；私有 PG17 UTF8/C Unix socket 禁 TCP、`fsync/synchronous_commit/full_page_writes=on`，已停止；日志均位于 ignored `tmp/reset-manual-logs/`）：
  - 原红 `env -u SUI_TEST_PG_DSN go test ./api -run '^TestResetTrafficManual(MixedCredentialsUseRouteActor|MultipleIdempotencyHeadersRejected)$'` 失败如上（`red-mixed-auth-multi-header.log`）。
  - 修复后定向 SQLite：`env -u SUI_TEST_PG_DSN go test -race ./api -run '^TestResetTrafficManual' -count=1 -v` 全部 PASS，`ok api 3.627s`（`final-mixed-api-no-pg.log`；PG 场景显式 SKIP）。
  - 私有 PG17 + SQLite race：`SUI_TEST_PG_DSN=... go test -race ./api -run '^TestResetTrafficManual' -count=1 -v` 全部 PASS，`ok api 6.542s`（`final-mixed-api-pg.log`），涵盖混合凭据落库主体、跨人重放、跨动作、非法/无键、多值头拒绝与同键重试不重清零。
  - `go build ./...`、`git diff --check` rc=0（`final-mixed-build.log`、`final-mixed-diff-check.log`）；私有 PG17 已停止（`final-mixed-pg-stop.log`）。
- 边界：本单只修正手工 `ResetTraffic` 路由主体与多值头；未改变服务层幂等键规则、其它接口的路由/鉴权、全局版本、调度、schema 或前端；多值头仅按 `Header.Values` 多条目拒绝（单条内逗号仍是单个原样值按既有键规则处理）；未跑整包、容量、现场库、2095、VM 或公网。

## 38. 06 定时到期与配额停用的事务内核心版本登记与恢复

### 38.1 起点、写区与原链路

- 起点：`84c0a0389431c6be3db1b25b23ba5bdd0824f97b`（干净工作树，分支 `beacon8/sui100k-accounting`，无合并）。仅改 `cronjob/depleteJob.go`、`service/client.go` 的 `DepleteClients` 事务区、新增 `service/deplete_job.go`、`service/deplete_job_test.go`、`cronjob/deplete_job_test.go` 与本文件；未改 `depleteClientsTx`/`resetClientsLocked` 业务条件与锁序、公共 API、schema/database、计费消费者、前端、其它写者或后台任务。
- 原链路：每隔一分钟的 `cronjob.DepleteJob.Run` 调用无参 `ClientService.DepleteClients()`，其提交到期/配额停用与审计后才返回受影响入站，再在事务外调用 `InboundService.UpdateInboundsUsers(database.GetDB(), inboundIDs)`；核心更新失败只记日志，既无法用既有 `coreApplyState` 持久对账，后续调度重试也无法只补应用，而不是再次处理同一批客户。旧 `DepleteClients() ([]uint,error)` 仍被旧调用方与既有测试使用，需保留其“提交后返回入站由调用方刷新核心”的原合同。

### 38.2 生产实现

- `service/deplete_job.go` 提取共用事务边界 `runDepleteClientsTx(now, registerCore)`：保持既有 `depleteClientsTx` 的冻结升序客户/入站候选、`lockClientResourceRows` 行锁、锁后新 SELECT 复验、精确 `enable=false` 与 reset 字段更新、审计批次与 `database.ResetClientUsage` 行数校验及原事务锁序；统一由它执行开始事务、可选核心登记、`clientCommitResourceTxOutcome` 分类提交、确认提交后按 `changed` 发布 `LastUpdate`、以及 SQLite `PRAGMA wal_checkpoint(FULL)`（PostgreSQL 不做）。`DepleteClients()` 仅委托该边界且 `registerCore=false`，返回入站/错误行为与提交/回滚/WAL 语义保持，不登记新核心版本；旧调用方仍自行刷新核心。
- 新 `RunScheduledDepleteClients(now time.Time) (DepleteClientsResult, error)`：以 `registerCore=true` 运行同一事务；仅当本轮确有变化且存在受影响入站（`changed && len(inboundIDs)>0`）时，在 `depleteClientsTx` 之后调用既有 `clientRegisterCoreApplyTx`（内部 `RegisterCoreApplyTx`），以 `CoreApplyRequest{InboundIDs: inboundIDs}` 作为提交前最后一笔数据库操作登记版本。到期、延迟周期重置与配额用尽仍由同一 `depleteClientsTx` 处理，`InboundIDs` 归一化去重；无变化或无受影响入站不登记核心版本。登记失败、业务写入/审计/usage 失败或配置校验拒绝整笔回滚（客户启用状态、reset 字段、usage、审计、`LastUpdate`、core state 均不落库）；提交错误经真实回滚确认返回 `DB_ERROR`，提交结果不明返回 `COMMIT_UNCERTAIN` 且无结果、不发布 `LastUpdate`/WAL/核心。确认提交后先发布 `LastUpdate` 与执行 WAL（保持旧顺序），再由 `PublishCoreApply(handle)` 发布一次，结果随 `DepleteClientsResult.CoreApply/CoreApplyResult` 返回；应用失败或 pending 不会重复执行业务停用，待恢复版本保留在既有 `coreApplyState` 中由现有 `RetryCoreApply` 补应用。
- `cronjob/depleteJob.go:DepleteJob.Run` 改为调用 `RunScheduledDepleteClients(time.Now())`，删除提交后 `InboundService.UpdateInboundsUsers` 调用，禁止登记与旧调用双执行，也不重启整核。成功/无变化保持静默；`CoreApplyResult.State=="failed"` 记录 `DepleteJob: depletion committed; core apply failed; RetryCoreApply reconciliation required` 并返回日志路径，`pending` 记录含待应用版本号的 `RetryCoreApply required` 告警；预提交错误保留原 `Disable depleted users failed` 警告。沿用既有 `coreApplyState` 版本机制与 `RetryCoreApply`，不新增表/守护任务。

### 38.3 测试与验证

- 新增 `service/deplete_job_test.go`（复用现有 `forEachBackend`、`setupProductionApplyCore`、`saveVLESSClientMany`、`withClientTxnFreshReadDB`、`resetScheduleInstallCoreApplyFailureTrigger`、核心故障钩子/提交 seam，未造新框架）：
  - `TestScheduledDepleteCoreApplyRecoveryBothBackends/expired_and_quota_apply_failure_then_retry`（SQLite/PostgreSQL 均 PASS）：真实 VLESS 核心 + 同时到期与配额超限两个客户，`coreApplyApplyHook` 使首次核心发布失败；确认客户已停用、两条 `DepleteJob` disable 审计、`LastUpdate` 与 pending 版本已提交，结果为 `failed`；后续无变化 tick 不重登记/不重审计/不改 `LastUpdate`；清除故障后 `RetryCoreApply` 只补应用同一 pending 版本，客户保持停用，之后 tick 仍无重复。
  - `.../lost_commit_ack_no_publish_then_retry`：`clientResourceCommit` 真实 `tx.Commit()` 后返回 sentinel；结果为 `COMMIT_UNCERTAIN`、无入站/handle、不发布 `LastUpdate`；只读新连接核实客户停用、disable 审计及唯一 pending 版本已提交；下一 tick 不重登记，`RetryCoreApply` 补应用一次且审计仍一条。
  - `.../registration_failure_rolls_back`：对 `coreApplyState` 写入注入故障；返回安全 `DB_ERROR` 且到期/超限客户保持启用、无审计、`LastUpdate` 不变、core state 版本/pending 不变；移除故障后重试成功一次并应用一个版本，再 tick 无重复。
  - `.../no_changes_no_registration`：无候选客户时返回零结果，core state 版本/pending、`LastUpdate` 与审计均不变，不登记核心版本。
- 新增 `cronjob/deplete_job_test.go`（复用既有 `resetTrafficJobTestDB` 与模型夹具）：`TestDepleteJobRunSchedulesCoreApplyOnceAndNoRepeat` 实际调用 `NewDepleteJob().Run()`，覆盖到期停用、配额用尽停用（严格 `101>100` 停用、`100=100` 保留）、零到期/配额保留、挂起 pending 版本、无重复 tick；`TestDepleteJobNoChangesDoesNotRegisterCoreApply` 覆盖无变化不登记/无变更发布；`TestDepleteJobCoreApplyRegistrationFailureRollsBack` 实际调度在登记被 SQLite 触发器拒绝时整笔回滚，移除故障后重试成功且后续 tick 不重复。
- 既有合同回归：`TestClientDepletionNormalAndBoundaryDualBackend`（SQLite/PostgreSQL）与 `TestDepleteUsesUsageNotLegacyColumns`（SQLite/PostgreSQL）继续 PASS，确认旧 `DepleteClients()` 合同/边界/使用当前 usage 语义未被重构破坏。
- 定向验证日志（`umask 077`、`GOPROXY=off`；私有 PG17 UTF8/C Unix socket 禁 TCP、三项持久性全开，已停止；均位于 ignored `tmp/deplete-core-logs/`）：
  - `SUI_TEST_PG_DSN=... go test -race ./service -run '^TestScheduledDepleteCoreApplyRecoveryBothBackends$' -count=1 -v -timeout=180s` → 全部 PASS，`ok service 2.993s`（`green-service-pg.log`）。
  - 无 PG SQLite 对照同命令去 DSN → PASS，`ok service 1.891s`，PG 场景显式 `SKIP`（`final-service-no-pg.log`）。
  - `SUI_TEST_PG_DSN=... go test -race ./service -run '^(TestClientDepletionNormalAndBoundaryDualBackend|TestDepleteUsesUsageNotLegacyColumns)$' -count=1 -v -timeout=180s` → PASS，`ok service 3.135s`（`final-old-contract.log`）。
  - `go test -race ./cronjob -run '^(TestDepleteJob.*|TestResetTrafficJob.*)$' -count=1 -v -timeout=180s` → PASS，`ok cronjob 1.733s`（`final-cronjob.log`）。
  - `go build ./...`、`git diff --check` rc=0（`final-build.log`、`final-diff-check.log`）；私有 PG17 已停止（`final-pg-stop.log`）。

### 38.4 边界与未完成

- 定时调度不再在提交后直接调用 `UpdateInboundsUsers`；已提交核心应用失败/pending 时只保留原有 `coreApplyState` 待处理版本，由现有 `RetryCoreApply` 或核心恢复路径补应用，不新增自动后台补偿调度、面板 UI 提示或跨进程崩溃瞬间恢复协议，不宣称核心列表已自动更新。
- `DepleteJob.Run` 无返回值，只记录失败/pending 日志；`COMMIT_UNCERTAIN` 时不发布 `LastUpdate`/核心，面板标记可能滞后，后续需按既有数据库核实/重试边界处理。旧 `DepleteClients()` 仍不登记核心版本且不自动重试核心，保留给旧调用合同；手工 `ResetAllClientsTraffic`/`ResetClients` 与定时全局重置保持各自既有语义。
- SQLite 依赖现有 immediate 写事务/WAL 检查点，无行锁等待证据；未跑整包、容量矩阵、现场库/2095、真实面板、VM、外网或重压。
