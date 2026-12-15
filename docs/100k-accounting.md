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
func (a *TrafficAccounting) RunTrafficResetBoundary(tracker *core.SessionTracker, db *gorm.DB, reset func() error) error
func WithTrafficAccountingResetBoundary(fn func() error) error
```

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
  - 新实例首批：cp 不存在或水位 0，`PreviousKnown=true` 时前驱必须为 0；否则隔离。
  - 连续批次：DB cp 必须等于条目记录的 `PreviousBatchID/PreviousDigest`（若 DB 不可用时采样，则使用 durable ledger 对同实例的最后确认水位并校验）；并且 `BatchID == prev+1`。跳号/迟到/前驱不符隔离报错。
  - 同号不同摘要：隔离 `same_id_digest_conflict`，不覆盖旧 pending，不写用量。
  - DB checkpoint 与 ledger（含 ledger anchor）不一致：判定恢复老快照/篡改，隔离 `restored_snapshot`/`checkpoint_mismatch`/`previous_*`。
  - 实例已退役：除已提交证明外隔离 `instance_retired`。
- 并发调用：同进程 `opMu` + spool flock（跨进程非阻塞），`Settle` 的 compare-and-set 与 `traffic_checkpoints` 唯一键保证不重复记账；未确认/永久错误不无限循环（条目在每次 `Settle` 至多处理一轮，批量处理受条目上限约束，隔离后移出 pending）。

## 4. 持久 spool 设计（进程退出后可重放）

目录布局（`NewTrafficAccounting(spoolDir)` 严格控制，已有 0755 等不修改权限直接拒绝）：

- 根目录 `0700`、`pending/` `0700`、`quarantine/` `0700`，均要求真实目录、非 symlink、当前用户所有、权限恰为 `0700`；文件 `0600`，用 `O_NOFOLLOW` 打开并校验类型/权限/属主。
- `installation`：首次生成 32 hex 安装身份（0600、临时文件 + link + fsync 目录），后续跨进程绑定。
- `ledger.json`：仅含安装身份、目标身份（SQLite 规范化绝对路径 / PostgreSQL `system_identifier/db_oid/schema`，**不含 DSN/凭据**）、每实例最后确认水位与 `LastInstance/LastBatchID/LastDigest` 锚点；带 SHA256 校验，损坏拒绝而不是静默重置。锚点用于在实例更新后仍能发现数据库被恢复成旧快照。
- `lock`：`0600` + 非阻塞 flock；第二个进程/实例共用同一 spool 目录立即 `ErrTrafficSpoolLocked`，进程崩溃内核自动释放。
- `pending/entry-<sha256(instance\\0batchID)[:32]>.entry.json`：不可变条目；内容含版本、安装 ID、目标身份、`(Instance,BatchID)`、载荷摘要、前驱已知标志/水位、周期快照、首次历史选项、规范化 `core.TrafficBatch`、落盘时间与条目 SHA256。文件名由 `(instance,batchID)` 确定，已存在只允许完全一致内容复用；不同内容返回 `ErrTrafficBatchConflict`，不覆盖旧 pending。JSON 大小超过条目/队列上限返回 `ErrTrafficSpoolFull`。
- 落盘：同目录临时文件（0600）→ 写 → `fsync` → `os.Link` 原子创建立即不可覆盖 → 删临时文件 → `fsync` 目录；ledger 用同目录临时文件+fsync+rename+目录 fsync。启动/加锁时清理遗留 `.traffic-tmp-*`。
- 校验与隔离：条目按 `O_NOFOLLOW`/0600/大小/JSON/校验和/载荷摘要/载荷合法性（负数、溢出、ClientID 范围）验证；损坏、重复、目标变化、无法证明目标归属、恢复旧快照、同号不同摘要、跳号/迟到、退役等情况移动到 `quarantine/<原文件名>.<时间>.<原因>.<随机>.quarantine` 并 fsync 两侧目录，返回 `*TrafficQuarantineError`；原文件保留供核对，不覆盖旧 pending，不盲投新库。
- 目标绑定：首次 DB 可达的 `Sample` / `Settle` 绑定 ledger 目标身份；若采样时 DB 不可用且安装从未绑定目标，条目会落盘但在结算时因 `target_unproven` 隔离报错，不会投到后来出现的任意库；绑定后目标切换一律 `target_mismatch` 隔离。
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

- 全局窄锁 `trafficAccountingResetMu`：`Sample` 在“读取 tracker pending + 捕获目标/前驱/周期快照 + 写 spool”期间持有；`RunTrafficResetBoundary`/`WithTrafficAccountingResetBoundary` 持有同一锁。`Settle` 仅当待处理条目含 `CyclesKnown=false`（DB 不可用时采样）才取该锁；已知周期条目靠存储的采样周期与事务内 cycle 比较，不需要持锁。
- `RunTrafficResetBoundary(tracker, db, resetFn)` 在持锁期间先结算所有 pending 条目（未知周期批次因此在重置**之前**归属旧周期），再执行 resetFn；DB 不可用导致无法结算时拒绝执行 reset，避免未知周期错归新周期。重复重置只推进 `cycle/base=total`，旧周期增量已计入累计并同步基线，后续重置不会重复变化。
- 本轮不直接改现有重置调用方；后续统一接线点：
  - `service/client.go`：`ClientService.Save` 显式重置分支（当前 `database.ResetClientUsage` 调用处，约 line 439）；`ClientService.ResetClients`（由 `DepleteClients`/周期自动重置调用）；`ClientService.ResetAllClientsTraffic`（全局批量重置）。
  - `cronjob/resetTrafficJob.go:66` 调用 `ResetAllClientsTraffic` 的定时全局重置。
  - `api/apiService.go:496` 的全局重置入口（与上面共用 `ResetAllClientsTraffic`）。
  - 接线方式：在持有对应 `TrafficAccounting` 实例与当前 tracker/db 时，用 `RunTrafficResetBoundary` 包裹实际重置事务；不在本包装内做无界重试。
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
   - 真实 VLESS 回环 `ReadTrafficBatch→Sample(持久化 spool)→事务落库/checkpoint/stats→Settle/ACK`；未确认前 DB 0 用量/0 历史/无 checkpoint；改选项重采样复用首次条目/时间；提交成功 ACK 丢失后 `AlreadyCommitted` 补课不双计；改名同 ID 多名字合并；删除后同名重建不继承、旧 ID 报未归属、无孤儿；Unmanaged 不按同名客户计费但进历史；全空批推进序号/水位；DB 不可用采样持久化 + 重试期间新流量下一批；写盘失败保留 pending 并重试；跨实例条目绝不 ACK 其他 tracker pending。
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
