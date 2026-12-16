package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrTrafficSpoolLocked         = errors.New("traffic accounting spool is locked by another process")
	ErrTrafficSpoolFull           = errors.New("traffic accounting spool queue limit reached")
	ErrTrafficSpoolUnsafe         = errors.New("traffic accounting spool path is unsafe")
	ErrTrafficTargetMismatch      = errors.New("traffic accounting target database mismatch")
	ErrTrafficRestoredSnapshot    = errors.New("traffic accounting detected a mismatched or restored database snapshot")
	ErrTrafficInstanceRetired     = errors.New("traffic accounting instance is retired")
	ErrTrafficBatchConflict       = errors.New("traffic accounting batch conflict")
	ErrTrafficBatchOrder          = errors.New("traffic accounting batch id is out of order")
	ErrTrafficDatabaseUnavailable = errors.New("traffic accounting database unavailable")
	ErrTrafficCommitUncertain     = errors.New("traffic accounting commit result is uncertain; pending entry retained")
	ErrTrafficEntryCorrupt        = errors.New("traffic accounting spool entry is corrupt")
	ErrTrafficSpoolReplayRequired = errors.New("traffic accounting has unconfirmed pending entries that must be replayed first")
	ErrTrafficCheckpointConflict  = errors.New("traffic accounting checkpoint changed concurrently")
	ErrTrafficNeedsReconciliation = errors.New("traffic accounting requires manual reconciliation before continuing")
	ErrTrafficLedgerFull          = errors.New("traffic accounting ledger exceeds its bounded size limit")
	ErrTrafficUserSourcesUnknown  = errors.New("traffic accounting pending batch has no user source evidence")
)

// TrafficQuarantineError reports an entry that was isolated instead of being
// blindly replayed. The original file is preserved under QuarantinePath.
type TrafficQuarantineError struct {
	Reason         string
	File           string
	QuarantinePath string
	Err            error
}

func (e *TrafficQuarantineError) Error() string {
	if e == nil {
		return "traffic entry quarantined"
	}
	return fmt.Sprintf("traffic entry %s quarantined (%s) at %s: %v", e.File, e.Reason, e.QuarantinePath, e.Err)
}

func (e *TrafficQuarantineError) Unwrap() error { return e.Err }

// Deterministic failure injection points for settlement tests. Both are nil
// in production.
var (
	trafficAccountingAfterApplyHook   func(entry *trafficSpoolEntry) error
	trafficAccountingBeforeCommitHook func(tx *gorm.DB) error
	trafficAccountingAfterCommitHook  func(entry *trafficSpoolEntry) error
	trafficAccountingBeforeACKHook    func(entry *trafficSpoolEntry) error
)

// trafficMutex is a standard-library channel mutex (capacity one) shared by
// all old/new traffic accounting entry points. It preserves Lock/Unlock/TryLock
// semantics and adds a select-based context-aware acquisition without polling,
// helper goroutines or a second lock set.
type trafficMutex struct {
	ch chan struct{}
}

func newTrafficMutex() trafficMutex {
	return trafficMutex{ch: make(chan struct{}, 1)}
}

func (m *trafficMutex) Lock() {
	m.ch <- struct{}{}
}

func (m *trafficMutex) Unlock() {
	select {
	case <-m.ch:
	default:
		panic("sync: unlock of unlocked traffic mutex")
	}
}

func (m *trafficMutex) TryLock() bool {
	select {
	case m.ch <- struct{}{}:
		return true
	default:
		return false
	}
}

// LockContext waits for the mutex or context cancellation. If acquisition and
// cancellation race and the token was won first, it rechecks cancellation,
// releases the acquired token and returns the context error before any caller
// can touch spool or database state.
func (m *trafficMutex) LockContext(ctx context.Context) error {
	if ctx == nil {
		m.Lock()
		return nil
	}
	select {
	case m.ch <- struct{}{}:
		select {
		case <-ctx.Done():
			m.Unlock()
			return ctx.Err()
		default:
			return nil
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// trafficAccountingResetMu is the reset/sampling serialization boundary:
// sampling takes it while reading the tracker snapshot, capturing the current
// cycle and persisting the spool entry; resets take it through
// RunTrafficResetBoundary while settling any pre-existing pending batch,
// cutting and settling the tracker's unsampled tail, and running the reset
// callback. Existing reset callers must be wired to RunTrafficResetBoundary in
// the follow-up integration pass.
var trafficAccountingResetMu = newTrafficMutex()

// TrafficAccountingSampleOptions carries the original history switch and bucket
// width captured with the first sample. Replays always reuse the options stored
// in the immutable spool entry, never the replay-time options.
type TrafficAccountingSampleOptions struct {
	EnableTraffic bool
	BucketSeconds int64
}

// TrafficAccountingSampleResult describes the pending batch persisted to disk.
type TrafficAccountingSampleResult struct {
	Instance         string
	BatchID          uint64
	Digest           string
	Persisted        bool
	ReusedExisting   bool
	AlreadyCommitted bool
	ACKed            bool
	DBUnavailable    bool
	Target           string
	CyclesKnown      bool
	PreviousKnown    bool
	PreviousBatchID  uint64
	PreviousDigest   string
}

// TrafficAccountingSettlementResult describes one settled/replayed entry.
type TrafficAccountingSettlementResult struct {
	Instance         string
	BatchID          uint64
	BatchDigest      string
	AlreadyCommitted bool
	ACKed            bool
	RemovedEntry     bool
	Usage            database.UsageBatchResult
	HistoryRows      int
	HistoryBucket    int64
	EnableTraffic    bool
}

// TrafficAccounting is the single-consumer durable settlement path for 06B. It
// combines the tracker's immutable pending batch with a private write-ahead
// spool, a per-instance traffic_checkpoints high watermark and bounded
// set-based usage/history writes in one database transaction.
// TrafficReconciliationState reports a persistent quarantine block recorded in
// the durable ledger. While blocked, Sample/Settle/reset boundaries refuse to
// consume or rebind live pending batches until ClearTrafficReconciliation is
// explicitly called after an operator review.
type TrafficReconciliationState struct {
	Blocked         bool
	Reason          string
	Instance        string
	BatchID         uint64
	Digest          string
	QuarantinedFile string
	At              int64
}

type TrafficAccounting struct {
	spool *trafficAccountingSpool
	opMu  trafficMutex
}

func NewTrafficAccounting(spoolDir string) (*TrafficAccounting, error) {
	spool, err := newTrafficAccountingSpool(spoolDir)
	if err != nil {
		return nil, err
	}
	return &TrafficAccounting{spool: spool, opMu: newTrafficMutex()}, nil
}

// lockOpContext locks the per-accounting operation mutex (blocking when ctx is
// nil) and the cross-process non-blocking spool flock, then validates private
// spool paths. Callers must hold the reset boundary first when the operation
// participates in the reset/sampling serialization (all public entry points use
// boundary -> opMu -> flock order).
func (a *TrafficAccounting) lockOpContext(ctx context.Context) (func(), error) {
	if err := a.opMu.LockContext(ctx); err != nil {
		return nil, err
	}
	release, err := a.spool.lock()
	if err != nil {
		a.opMu.Unlock()
		return nil, err
	}
	if err := a.spool.validate(); err != nil {
		release()
		a.opMu.Unlock()
		return nil, err
	}
	return func() {
		release()
		a.opMu.Unlock()
	}, nil
}

// lockOp preserves the original no-context operation lock behavior used by
// Sample, Settle and reconciliation/clear entry points.
func (a *TrafficAccounting) lockOp() (func(), error) {
	return a.lockOpContext(nil)
}

func validateTrafficDigestHex(digest string) error {
	if len(digest) != 64 {
		return fmt.Errorf("traffic batch digest must be 64 hex chars, got %d", len(digest))
	}
	for _, c := range digest {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return errors.New("traffic batch digest is not lowercase hex")
		}
	}
	return nil
}

func normalizeTrafficBatch(batch core.TrafficBatch) core.TrafficBatch {
	return batch.SortedCopy()
}

// unverifiedTrafficUsers subtracts one exact fragment per explicit confirmation.
// Matching by ID, name or amount alone would let one source confirm another.
func unverifiedTrafficUsers(batch core.TrafficBatch) ([]core.UserTrafficDelta, error) {
	confirmed := batch.ConfirmedUsers()
	if len(confirmed) == 0 {
		return batch.Users, nil
	}
	remaining := make(map[core.UserTrafficDelta]int, len(confirmed))
	for _, item := range confirmed {
		remaining[item]++
	}
	var unverified []core.UserTrafficDelta
	for _, item := range batch.Users {
		switch remaining[item] {
		case 0:
			unverified = append(unverified, item)
		case 1:
			delete(remaining, item)
		default:
			remaining[item]--
		}
	}
	if len(remaining) != 0 {
		return nil, errors.New("batch confirms fragments absent from its user traffic")
	}
	return unverified, nil
}

func trafficBatchDigest(batch core.TrafficBatch) string {
	normalized := normalizeTrafficBatch(batch)
	data, _ := json.Marshal(normalized)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func validateTrafficBatchPayload(batch core.TrafficBatch) error {
	if strings.TrimSpace(batch.Instance) == "" || len(batch.Instance) > 128 {
		return errors.New("invalid batch instance key")
	}
	if batch.ID == 0 {
		return errors.New("batch id must be non-zero")
	}
	if batch.SampledAt < 0 {
		return errors.New("batch sampledAt is negative")
	}
	if batch.CounterOverflow {
		return errors.New("batch traffic counter addition overflows int64")
	}
	checkAdd := func(current, add int64, what string) (int64, error) {
		if add < 0 {
			return 0, fmt.Errorf("%s has negative delta %d", what, add)
		}
		if current > math.MaxInt64-add {
			return 0, fmt.Errorf("%s addition overflows int64", what)
		}
		return current + add, nil
	}
	type tagKey struct {
		tag      string
		download bool
	}
	checkTags := func(kind string, items []core.TagTraffic) error {
		sums := make(map[tagKey]int64, len(items))
		for _, item := range items {
			upKey, downKey := tagKey{tag: item.Tag}, tagKey{tag: item.Tag, download: true}
			next, err := checkAdd(sums[upKey], item.Up, kind+"/"+item.Tag+" up")
			if err != nil {
				return err
			}
			sums[upKey] = next
			next, err = checkAdd(sums[downKey], item.Down, kind+"/"+item.Tag+" down")
			if err != nil {
				return err
			}
			sums[downKey] = next
		}
		return nil
	}
	if err := checkTags("inbound", batch.Inbound); err != nil {
		return err
	}
	if err := checkTags("outbound", batch.Outbound); err != nil {
		return err
	}
	if err := checkTags("unmanaged", batch.Unmanaged); err != nil {
		return err
	}
	if batch.UserSources != nil {
		for _, item := range batch.UserSources.Anonymous {
			if item.Tag != "" {
				return errors.New("anonymous traffic has a display name")
			}
		}
		if err := checkTags("anonymous", batch.UserSources.Anonymous); err != nil {
			return err
		}
	}
	userUp := make(map[uint64]int64)
	userDown := make(map[uint64]int64)
	for _, item := range batch.Users {
		if item.ClientID == 0 {
			return errors.New("batch user entry has client id 0")
		}
		if item.ClientID > database.MaxStableClientID {
			return fmt.Errorf("batch user client id %d exceeds 32-bit Linux target range", item.ClientID)
		}
		next, err := checkAdd(userUp[item.ClientID], item.Up, "user up")
		if err != nil {
			return err
		}
		userUp[item.ClientID] = next
		next, err = checkAdd(userDown[item.ClientID], item.Down, "user down")
		if err != nil {
			return err
		}
		userDown[item.ClientID] = next
	}
	_, err := unverifiedTrafficUsers(batch)
	return err
}

func keepTrafficEntryInstances(entries []trafficSpoolEntry) map[string]bool {
	if len(entries) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(entries))
	for i := range entries {
		keep[entries[i].Instance] = true
	}
	return keep
}

func wrapTrafficDBError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrTrafficDatabaseUnavailable) || errors.Is(err, ErrTrafficCommitUncertain) || errors.Is(err, ErrTrafficCheckpointConflict) {
		return err
	}
	var validation *database.UsageBatchValidationError
	if errors.As(err, &validation) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrTrafficDatabaseUnavailable, err)
}

func trafficAccountingDBContext(db *gorm.DB) context.Context {
	if db == nil || db.Statement == nil {
		return nil
	}
	return db.Statement.Context
}

func trafficAccountingDBContextErr(db *gorm.DB) error {
	if ctx := trafficAccountingDBContext(db); ctx != nil {
		return ctx.Err()
	}
	return nil
}

func checkTrafficLedgerAnchor(db *gorm.DB, ledger *trafficSpoolLedger) error {
	if ledger == nil || ledger.LastBatchID == 0 {
		return nil
	}
	cp, err := database.LoadTrafficCheckpoint(db, ledger.LastInstance, false)
	if err != nil {
		return wrapTrafficDBError(err)
	}
	// A database checkpoint behind the ledger anchor means a restored old
	// snapshot. A checkpoint ahead of the ledger is the crash-after-commit /
	// ledger-stale window and is proven by the pending/entry batch digest at
	// recovery time, so it is allowed here.
	if !cp.Exists || cp.LastBatchID < ledger.LastBatchID ||
		(cp.LastBatchID == ledger.LastBatchID && cp.LastDigest != ledger.LastDigest) {
		return fmt.Errorf("%w: ledger anchor instance %s last=%d does not match database checkpoint", ErrTrafficRestoredSnapshot, ledger.LastInstance, ledger.LastBatchID)
	}
	if inst, ok := ledger.Instances[ledger.LastInstance]; ok && inst.Retired && cp.Status != model.TrafficCheckpointRetired {
		return fmt.Errorf("%w: ledger anchor retired state differs from database", ErrTrafficRestoredSnapshot)
	}
	return nil
}

func verifyTrafficBoundaryDB(db *gorm.DB, ledger *trafficSpoolLedger) error {
	currentTarget, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return wrapTrafficDBError(err)
	}
	if ledger.Target != "" && ledger.Target != currentTarget {
		return fmt.Errorf("%w: ledger target does not match current database", ErrTrafficTargetMismatch)
	}
	return checkTrafficLedgerAnchor(db, ledger)
}

func trafficReconciliationError(ledger *trafficSpoolLedger) error {
	if ledger == nil || ledger.BlockedReason == "" {
		return nil
	}
	return fmt.Errorf("%w: reason=%s instance=%s batch=%d file=%s", ErrTrafficNeedsReconciliation, ledger.BlockedReason, ledger.BlockedInstance, ledger.BlockedBatchID, ledger.BlockedFile)
}

func setTrafficLedgerBlock(ledger *trafficSpoolLedger, reason, instance string, batchID uint64, digest, file string) {
	ledger.BlockedReason = reason
	ledger.BlockedInstance = instance
	ledger.BlockedBatchID = batchID
	ledger.BlockedDigest = digest
	ledger.BlockedFile = file
	ledger.BlockedAt = time.Now().Unix()
}

// confirmTrafficLedgerInstance updates one instance's confirmed watermark and
// advances the global restore-detection anchor without ever regressing it on a
// repeated old already-committed replay. zero-watermark rows are not confirmed
// batches and do not alter the anchor/instances map.
func confirmTrafficLedgerInstance(ledger *trafficSpoolLedger, instance string, cp database.TrafficCheckpointState, forceAnchor bool) {
	if cp.LastBatchID == 0 && cp.LastDigest == "" {
		return
	}
	existing, hasExisting := ledger.Instances[instance]
	if hasExisting && existing.LastBatchID > cp.LastBatchID {
		return
	}
	retired := existing.Retired || cp.Status == model.TrafficCheckpointRetired
	ledger.Instances[instance] = trafficLedgerInstance{
		LastBatchID: cp.LastBatchID,
		LastDigest:  cp.LastDigest,
		Retired:     retired,
		UpdatedAt:   cp.UpdatedAt,
	}
	anchorSet := ledger.LastInstance != "" && ledger.LastBatchID != 0
	if forceAnchor || !anchorSet {
		ledger.LastInstance = instance
		ledger.LastBatchID = cp.LastBatchID
		ledger.LastDigest = cp.LastDigest
		return
	}
	if ledger.LastInstance == instance {
		if cp.LastBatchID > ledger.LastBatchID || (cp.LastBatchID == ledger.LastBatchID && cp.LastDigest != "") {
			ledger.LastInstance = instance
			ledger.LastBatchID = cp.LastBatchID
			ledger.LastDigest = cp.LastDigest
		}
		return
	}
	// Non-forced confirmation for a different (possibly pruned old) instance
	// must never move the global anchor backwards; new commits advance it with
	// forceAnchor=true. Existing per-instance state is still updated above.
}

func (a *TrafficAccounting) verifyPendingCommittedLocked(ledger *trafficSpoolLedger, pending core.TrafficBatch, digest string, db *gorm.DB, ledgerClaims bool) (bool, database.TrafficCheckpointState, error) {
	var cp database.TrafficCheckpointState
	if db == nil {
		return false, cp, fmt.Errorf("%w: database handle is nil", ErrTrafficDatabaseUnavailable)
	}
	currentTarget, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return false, cp, wrapTrafficDBError(err)
	}
	if ledger.Target == "" || ledger.Target != currentTarget {
		return false, cp, fmt.Errorf("%w: target binding cannot prove committed pending batch", ErrTrafficTargetMismatch)
	}
	if err := checkTrafficLedgerAnchor(db, ledger); err != nil {
		return false, cp, err
	}
	cp, err = database.LoadTrafficCheckpoint(db, pending.Instance, false)
	if err != nil {
		return false, cp, wrapTrafficDBError(err)
	}
	if cp.Exists && cp.LastBatchID == pending.ID {
		if cp.LastDigest != digest {
			return false, cp, fmt.Errorf("%w: committed checkpoint id %d has different digest", ErrTrafficBatchConflict, pending.ID)
		}
		if li, ok := ledger.Instances[pending.Instance]; ok && li.LastBatchID > cp.LastBatchID {
			return false, cp, fmt.Errorf("%w: ledger instance is ahead of database checkpoint", ErrTrafficRestoredSnapshot)
		}
		return true, cp, nil
	}
	if cp.Exists && cp.LastBatchID > pending.ID {
		return false, cp, fmt.Errorf("%w: database checkpoint is ahead of live pending batch", ErrTrafficRestoredSnapshot)
	}
	if ledgerClaims {
		return false, cp, fmt.Errorf("%w: ledger records pending batch %d committed but database checkpoint does not match", ErrTrafficRestoredSnapshot, pending.ID)
	}
	return false, cp, nil
}

func (a *TrafficAccounting) reconcileAckLostPendingLocked(ledger *trafficSpoolLedger, tracker *core.SessionTracker, db *gorm.DB, observe func(instance string, batch core.TrafficBatch)) (*TrafficAccountingSettlementResult, error) {
	if tracker == nil {
		return nil, nil
	}
	pending, ok := tracker.PendingTrafficBatch()
	if !ok || pending.ID == 0 {
		return nil, nil
	}
	digest := trafficBatchDigest(pending)
	li, hasInstance := ledger.Instances[pending.Instance]
	claim := hasInstance && li.LastBatchID == pending.ID
	claimDigest := ""
	if claim {
		claimDigest = li.LastDigest
	}
	if ledger.LastInstance == pending.Instance && ledger.LastBatchID == pending.ID {
		claim = true
		if claimDigest == "" {
			claimDigest = ledger.LastDigest
		} else if ledger.LastDigest != "" && claimDigest != ledger.LastDigest {
			return nil, fmt.Errorf("%w: ledger instance/anchor claim digests differ", ErrTrafficBatchConflict)
		}
	}
	if claim && claimDigest != "" && claimDigest != digest {
		return nil, fmt.Errorf("%w: live pending digest differs from ledger claim", ErrTrafficBatchConflict)
	}
	if !claim && ledger.Target == "" {
		return nil, nil
	}
	committed, cp, err := a.verifyPendingCommittedLocked(ledger, pending, digest, db, claim)
	if err != nil {
		if !claim && errors.Is(err, ErrTrafficDatabaseUnavailable) {
			return nil, nil
		}
		return nil, err
	}
	if !committed {
		if claim {
			return nil, fmt.Errorf("%w: ledger claim for pending batch %d could not be proven", ErrTrafficRestoredSnapshot, pending.ID)
		}
		return nil, nil
	}
	confirmTrafficLedgerInstance(ledger, pending.Instance, cp, false)
	if err := a.spool.saveLedger(ledger); err != nil {
		return nil, err
	}
	acked := tracker.AckTrafficBatch(pending.ID)
	if observe != nil {
		observe(pending.Instance, pending)
	}
	return &TrafficAccountingSettlementResult{
		Instance:         pending.Instance,
		BatchID:          pending.ID,
		BatchDigest:      digest,
		AlreadyCommitted: true,
		ACKed:            acked,
	}, nil
}

// ReconciliationStatus reports whether a persistent quarantine block needs
// operator review.
func (a *TrafficAccounting) ReconciliationStatus() (TrafficReconciliationState, error) {
	var state TrafficReconciliationState
	unlock, err := a.lockOp()
	if err != nil {
		return state, err
	}
	defer unlock()
	ledger, err := a.spool.loadLedger()
	if err != nil {
		return state, err
	}
	if ledger.BlockedReason == "" {
		return state, nil
	}
	return TrafficReconciliationState{
		Blocked:         true,
		Reason:          ledger.BlockedReason,
		Instance:        ledger.BlockedInstance,
		BatchID:         ledger.BlockedBatchID,
		Digest:          ledger.BlockedDigest,
		QuarantinedFile: ledger.BlockedFile,
		At:              ledger.BlockedAt,
	}, nil
}

// ClearTrafficReconciliation is the explicit operator recovery boundary after
// inspecting the preserved quarantine evidence and restoring/confirming the
// intended target database. A non-empty note is required; it does not delete
// quarantine files or replay batches automatically.
func (a *TrafficAccounting) ClearTrafficReconciliation(note string) error {
	if strings.TrimSpace(note) == "" {
		return errors.New("manual reconciliation note is required")
	}
	unlock, err := a.lockOp()
	if err != nil {
		return err
	}
	defer unlock()
	ledger, err := a.spool.loadLedger()
	if err != nil {
		return err
	}
	if ledger.BlockedReason == "" {
		return errors.New("traffic accounting is not blocked for reconciliation")
	}
	ledger.BlockedReason = ""
	ledger.BlockedInstance = ""
	ledger.BlockedBatchID = 0
	ledger.BlockedDigest = ""
	ledger.BlockedFile = ""
	ledger.BlockedAt = 0
	return a.spool.saveLedger(ledger)
}

func loadSampleCycles(db *gorm.DB, confirmed []core.UserTrafficDelta) (map[uint64]int64, error) {
	cycles := make(map[uint64]int64)
	seen := make(map[uint64]bool)
	ids64 := make([]uint64, 0, len(confirmed))
	for _, item := range confirmed {
		if !seen[item.ClientID] {
			seen[item.ClientID] = true
			ids64 = append(ids64, item.ClientID)
			cycles[item.ClientID] = 0
		}
	}
	sort.Slice(ids64, func(i, j int) bool { return ids64[i] < ids64[j] })
	const chunk = 400
	for start := 0; start < len(ids64); start += chunk {
		end := start + chunk
		if end > len(ids64) {
			end = len(ids64)
		}
		ids := make([]uint, 0, end-start)
		for _, id := range ids64[start:end] {
			ids = append(ids, uint(id))
		}
		var rows []struct {
			ClientId uint  `gorm:"column:client_id"`
			Cycle    int64 `gorm:"column:cycle"`
		}
		if err := db.Model(&model.ClientUsage{}).Select("client_id, cycle").Where("client_id IN ?", ids).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			cycles[uint64(row.ClientId)] = row.Cycle
		}
	}
	return cycles, nil
}

// Sample reads the tracker's single pending batch and persists an immutable
// write-ahead spool entry before any database settlement. If the batch was
// already persisted, the stored first sample time/options are reused; if the
// tracker pending batch was already committed (ACK lost), it is acknowledged
// from durable proof after target/database verification. Sampling holds the
// reset boundary so cycle attribution cannot race a reset boundary.
func (a *TrafficAccounting) Sample(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingSampleResult, error) {
	var result TrafficAccountingSampleResult
	if tracker == nil {
		return result, errors.New("traffic accounting tracker is nil")
	}
	trafficAccountingResetMu.Lock()
	defer trafficAccountingResetMu.Unlock()
	unlock, err := a.lockOp()
	if err != nil {
		return result, err
	}
	defer unlock()
	return a.sampleOpLocked(tracker, db, opts)
}

func (a *TrafficAccounting) sampleOpLocked(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingSampleResult, error) {
	var result TrafficAccountingSampleResult
	if err := trafficAccountingDBContextErr(db); err != nil {
		return result, err
	}
	ledger, err := a.spool.loadLedger()
	if err != nil {
		return result, err
	}
	if err := trafficReconciliationError(ledger); err != nil {
		return result, err
	}
	entries, err := a.spool.loadEntriesWithLedger(ledger)
	if err != nil {
		return result, err
	}
	keepInstances := keepTrafficEntryInstances(entries)

	pending, hasPending := tracker.PendingTrafficBatch()
	if !hasPending && len(entries) > 0 {
		return result, fmt.Errorf("%w: %d pending spool entries", ErrTrafficSpoolReplayRequired, len(entries))
	}
	if !hasPending {
		pending = tracker.ReadTrafficBatch()
	}
	if err := validateTrafficBatchPayload(pending); err != nil {
		return result, err
	}
	digest := trafficBatchDigest(pending)
	if err := validateTrafficDigestHex(digest); err != nil {
		return result, err
	}
	result.Instance = pending.Instance
	result.BatchID = pending.ID
	result.Digest = digest

	for i := range entries {
		entry := &entries[i]
		if entry.Instance == pending.Instance && entry.BatchID == pending.ID {
			if entry.BatchDigest != digest {
				return result, fmt.Errorf("%w: pending id %d has different content than persisted entry", ErrTrafficBatchConflict, pending.ID)
			}
			if db != nil && ledger.Target != "" {
				if currentTarget, tErr := database.UsageBatchTargetIdentity(db); tErr == nil {
					if ledger.Target != currentTarget {
						return result, fmt.Errorf("%w: ledger target does not match current database", ErrTrafficTargetMismatch)
					}
					if err := checkTrafficLedgerAnchor(db, ledger); err != nil {
						return result, err
					}
				}
			}
			result.Persisted = true
			result.ReusedExisting = true
			result.Target = entry.Target
			result.CyclesKnown = entry.CyclesKnown
			result.PreviousKnown = entry.PreviousKnown
			result.PreviousBatchID = entry.PreviousBatchID
			result.PreviousDigest = entry.PreviousDigest
			result.DBUnavailable = !entry.CyclesKnown || !entry.PreviousKnown
			return result, nil
		}
	}
	if len(entries) > 0 {
		return result, fmt.Errorf("%w: %d pending spool entries belong to another batch/instance", ErrTrafficSpoolReplayRequired, len(entries))
	}

	// ACK-lost recovery: require both durable target proof and the database
	// checkpoint (instance, ID, payload digest) before acknowledging. A local
	// ledger claim alone is never sufficient.
	li, hasInstance := ledger.Instances[pending.Instance]
	claim := hasInstance && li.LastBatchID == pending.ID
	claimDigest := ""
	if claim {
		claimDigest = li.LastDigest
	}
	if ledger.LastInstance == pending.Instance && ledger.LastBatchID == pending.ID {
		claim = true
		if claimDigest == "" {
			claimDigest = ledger.LastDigest
		} else if ledger.LastDigest != "" && claimDigest != ledger.LastDigest {
			return result, fmt.Errorf("%w: ledger instance/anchor claim digests differ", ErrTrafficBatchConflict)
		}
	}
	if claim && claimDigest != "" && claimDigest != digest {
		return result, fmt.Errorf("%w: tracker pending id %d digest differs from committed ledger digest", ErrTrafficBatchConflict, pending.ID)
	}
	if claim {
		if db == nil {
			return result, fmt.Errorf("%w: cannot verify committed pending batch while database unavailable", ErrTrafficDatabaseUnavailable)
		}
		committed, cp, err := a.verifyPendingCommittedLocked(ledger, pending, digest, db, true)
		if err != nil {
			return result, err
		}
		if !committed {
			return result, fmt.Errorf("%w: ledger claim for pending batch %d could not be proven", ErrTrafficRestoredSnapshot, pending.ID)
		}
		confirmTrafficLedgerInstance(ledger, pending.Instance, cp, false)
		if err := a.spool.saveLedgerKeep(ledger, keepInstances); err != nil {
			return result, err
		}
		result.AlreadyCommitted = true
		if tracker.AckTrafficBatch(pending.ID) {
			result.ACKed = true
		}
		return result, nil
	}
	// Even without a ledger claim, the database may already prove this pending
	// batch committed (crash after commit before local ledger update). Verify
	// target/anchor/checkpoint before falling through to normal sampling.
	if db != nil && ledger.Target != "" {
		committed, cp, verifyErr := a.verifyPendingCommittedLocked(ledger, pending, digest, db, false)
		if verifyErr != nil {
			if !errors.Is(verifyErr, ErrTrafficDatabaseUnavailable) {
				return result, verifyErr
			}
		} else if committed {
			confirmTrafficLedgerInstance(ledger, pending.Instance, cp, false)
			if err := a.spool.saveLedgerKeep(ledger, keepInstances); err != nil {
				return result, err
			}
			result.AlreadyCommitted = true
			if tracker.AckTrafficBatch(pending.ID) {
				result.ACKed = true
			}
			return result, nil
		}
	}

	target := ledger.Target
	dbUnavailable := false
	previousKnown := false
	previousExists := false
	var previousBatchID uint64
	previousDigest := ""
	cyclesKnown := false
	sampleCycles := map[uint64]int64{}

	if db == nil {
		dbUnavailable = true
	} else {
		currentTarget, tErr := database.UsageBatchTargetIdentity(db)
		if tErr != nil {
			dbUnavailable = true
		} else {
			if ledger.Target == "" {
				ledger.Target = currentTarget
				if err := a.spool.saveLedgerKeep(ledger, keepInstances); err != nil {
					return result, err
				}
			} else if ledger.Target != currentTarget {
				return result, fmt.Errorf("%w: ledger target does not match current database", ErrTrafficTargetMismatch)
			}
			target = ledger.Target
			if err := checkTrafficLedgerAnchor(db, ledger); err != nil {
				return result, err
			}
			cp, cpErr := database.LoadTrafficCheckpoint(db, pending.Instance, false)
			if cpErr != nil {
				dbUnavailable = true
			} else {
				if !cp.Exists {
					cp, cpErr = database.EnsureZeroTrafficCheckpoint(db, pending.Instance, time.Now().Unix())
					if cpErr != nil {
						dbUnavailable = true
					}
				}
				if cpErr == nil && cp.Exists {
					if li, ok := ledger.Instances[pending.Instance]; ok {
						if cp.Status == model.TrafficCheckpointRetired {
							return result, fmt.Errorf("%w: instance %s", ErrTrafficInstanceRetired, pending.Instance)
						}
						if li.Retired {
							return result, fmt.Errorf("%w: ledger retired state differs for instance %s", ErrTrafficRestoredSnapshot, pending.Instance)
						}
						if li.LastBatchID > 0 {
							if cp.LastBatchID < li.LastBatchID || (cp.LastBatchID == li.LastBatchID && cp.LastDigest != li.LastDigest) {
								return result, fmt.Errorf("%w: checkpoint for instance %s is behind/mismatched with durable ledger", ErrTrafficRestoredSnapshot, pending.Instance)
							}
						}
					}
					if cp.Status == model.TrafficCheckpointRetired {
						return result, fmt.Errorf("%w: instance %s", ErrTrafficInstanceRetired, pending.Instance)
					}
					previousKnown = true
					previousExists = true
					previousBatchID = cp.LastBatchID
					previousDigest = cp.LastDigest
					confirmed := pending.ConfirmedUsers()
					if len(confirmed) == 0 {
						cyclesKnown = true
					} else {
						cycles, cyErr := loadSampleCycles(db, confirmed)
						if cyErr == nil {
							cyclesKnown = true
							sampleCycles = cycles
						} else {
							dbUnavailable = true
						}
					}
				} else if cpErr == nil {
					dbUnavailable = true
				}
			}
		}
	}
	result.DBUnavailable = dbUnavailable || !cyclesKnown || !previousKnown
	result.Target = target
	result.CyclesKnown = cyclesKnown
	result.PreviousKnown = previousKnown
	result.PreviousBatchID = previousBatchID
	result.PreviousDigest = previousDigest

	bucket := opts.BucketSeconds
	if bucket < 1 {
		bucket = 1
	}
	entry := &trafficSpoolEntry{
		Version:         trafficSpoolVersion,
		InstallationID:  a.spool.installationID,
		Target:          target,
		Instance:        pending.Instance,
		BatchID:         pending.ID,
		BatchDigest:     digest,
		PreviousKnown:   previousKnown,
		PreviousExists:  previousExists,
		PreviousBatchID: previousBatchID,
		PreviousDigest:  previousDigest,
		CyclesKnown:     cyclesKnown,
		SampleCycles:    sampleCycles,
		EnableTraffic:   opts.EnableTraffic,
		BucketSeconds:   bucket,
		Batch:           normalizeTrafficBatch(pending),
		PersistedAt:     time.Now().Unix(),
	}
	if err := a.spool.writeEntry(entry, ledger); err != nil {
		return result, err
	}
	result.Persisted = true
	return result, nil
}

// Settle replays every persisted pending entry in bounded order. A batch is
// acknowledged only after its transaction committed definitively or the
// checkpoint proves the exact (instance, id, digest) already committed.
func (a *TrafficAccounting) Settle(tracker *core.SessionTracker, db *gorm.DB) ([]TrafficAccountingSettlementResult, error) {
	if db == nil {
		return nil, fmt.Errorf("%w: database handle is nil", ErrTrafficDatabaseUnavailable)
	}
	heldBoundary := false
	for attempt := 0; attempt < 2; attempt++ {
		unlock, err := a.lockOp()
		if err != nil {
			if heldBoundary {
				trafficAccountingResetMu.Unlock()
			}
			return nil, err
		}
		ledger, err := a.spool.loadLedger()
		if err != nil {
			unlock()
			if heldBoundary {
				trafficAccountingResetMu.Unlock()
			}
			return nil, err
		}
		if err := trafficReconciliationError(ledger); err != nil {
			unlock()
			if heldBoundary {
				trafficAccountingResetMu.Unlock()
			}
			return nil, err
		}
		entries, err := a.spool.loadEntriesWithLedger(ledger)
		if err != nil {
			unlock()
			if heldBoundary {
				trafficAccountingResetMu.Unlock()
			}
			return nil, err
		}
		needBoundary := false
		for i := range entries {
			if !entries[i].CyclesKnown {
				needBoundary = true
				break
			}
		}
		if needBoundary && !heldBoundary && attempt == 0 {
			unlock()
			trafficAccountingResetMu.Lock()
			heldBoundary = true
			continue
		}
		results, settleErr := a.settleEntriesLocked(ledger, entries, tracker, db, nil)
		unlock()
		if heldBoundary {
			trafficAccountingResetMu.Unlock()
		}
		return results, settleErr
	}
	return nil, errors.New("traffic settlement could not acquire reset boundary")
}

// trafficBoundaryOutcome carries the settled results and active tail sample
// metadata from the shared reset/cycle boundary pipeline.
type trafficBoundaryOutcome struct {
	results     []TrafficAccountingSettlementResult
	tailSample  TrafficAccountingSampleResult
	tailSampled bool
}

// runTrafficBoundaryLocked is the single settlement pipeline shared by the
// periodic billing cycle and reset boundaries. Callers must hold
// trafficAccountingResetMu. It:
//  1. settles every persisted pending entry/replays ACK-lost committed batches
//     and verifies durable reconciliation state;
//  2. when a tracker is supplied, finishes any entry-time memory-only pending
//     batch first, then takes exactly one new sampling cut and settles it;
//  3. verifies the durable ledger target and anchor once before returning.
//
// The reset callback (when any) stays outside this helper while the caller
// still holds trafficAccountingResetMu.
func (a *TrafficAccounting) runTrafficBoundaryLocked(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions, observe func(instance string, batch core.TrafficBatch)) (outcome trafficBoundaryOutcome, err error) {
	if a == nil {
		return outcome, errors.New("traffic accounting is nil")
	}
	if db == nil {
		return outcome, fmt.Errorf("%w: database handle is nil", ErrTrafficDatabaseUnavailable)
	}
	unlock, err := a.lockOpContext(trafficAccountingDBContext(db))
	if err != nil {
		return outcome, err
	}
	defer unlock()
	if err := trafficAccountingDBContextErr(db); err != nil {
		return outcome, err
	}

	settleAll := func() error {
		ledger, err := a.spool.loadLedger()
		if err != nil {
			return err
		}
		if err := trafficReconciliationError(ledger); err != nil {
			return err
		}
		entries, err := a.spool.loadEntriesWithLedger(ledger)
		if err != nil {
			return err
		}
		// Always run settleEntriesLocked when a tracker exists: even with no
		// disk entries it performs the verified ACK-lost reconciliation for a
		// tracker pending batch whose spool entry was already removed.
		if len(entries) == 0 && tracker == nil {
			return nil
		}
		results, settleErr := a.settleEntriesLocked(ledger, entries, tracker, db, observe)
		if len(results) > 0 {
			outcome.results = append(outcome.results, results...)
		}
		return settleErr
	}
	if err := settleAll(); err != nil {
		return outcome, err
	}
	if tracker != nil {
		// Finish an entry-time pending batch that could not be resolved from
		// disk/verified ACK (memory-only pending after a failed spool write or
		// manually removed spool file). Persist and settle that exact old
		// batch once before taking the new cut.
		if _, hasPending := tracker.PendingTrafficBatch(); hasPending {
			if _, err := a.sampleOpLocked(tracker, db, opts); err != nil {
				return outcome, err
			}
			if err := settleAll(); err != nil {
				return outcome, err
			}
			if _, stillPending := tracker.PendingTrafficBatch(); stillPending {
				return outcome, fmt.Errorf("%w: pending batch remained after finishing entry-time pending", ErrTrafficSpoolReplayRequired)
			}
		}
		// Exactly one new sampling cut for the still-unsampled tail. Traffic
		// arriving after this snapshot belongs to the next cycle/reset period;
		// do not loop chasing it to zero.
		sample, err := a.sampleOpLocked(tracker, db, opts)
		if err != nil {
			return outcome, err
		}
		outcome.tailSample = sample
		outcome.tailSampled = true
		if err := settleAll(); err != nil {
			return outcome, err
		}
		if _, stillPending := tracker.PendingTrafficBatch(); stillPending {
			return outcome, fmt.Errorf("%w: pending batch remained after tail cut", ErrTrafficSpoolReplayRequired)
		}
	}
	finalLedger, err := a.spool.loadLedger()
	if err != nil {
		return outcome, err
	}
	if err := verifyTrafficBoundaryDB(db, finalLedger); err != nil {
		return outcome, err
	}
	return outcome, nil
}

// RunTrafficResetBoundary is the reset/sampling serialization point that future
// reset callers (single/bulk/auto/global reset) must wrap. While holding the
// boundary it:
//  1. settles every existing pending spool entry (including failed replays and
//     lost-ACK recoveries) and verifies ledger target/anchor/block state;
//  2. if a tracker is supplied, performs exactly one explicit sampling cut of
//     the tracker's unsampled tail, persists it with the caller's real history
//     options, and settles that snapshot;
//  3. runs resetFn while still holding the boundary. Traffic arriving after the
//     sampling cut stays unsampled and belongs to the next cycle; it is never
//     chased to zero.
//
// Any failure in steps 1-2 leaves the pending state in place, returns the
// error, and does not run resetFn. A failing reset callback does not advance
// our baseline (the callback owns its transaction) and settled traffic is not
// recorded twice on retry.
func (a *TrafficAccounting) RunTrafficResetBoundary(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions, reset func() error) error {
	if reset == nil {
		return errors.New("nil traffic reset callback")
	}
	if a == nil {
		return errors.New("traffic accounting is nil")
	}
	if err := trafficAccountingResetMu.LockContext(trafficAccountingDBContext(db)); err != nil {
		return err
	}
	defer trafficAccountingResetMu.Unlock()
	if _, err := a.runTrafficBoundaryLocked(tracker, db, opts, nil); err != nil {
		return err
	}
	return reset()
}

func (a *TrafficAccounting) settleEntriesLocked(ledger *trafficSpoolLedger, entries []trafficSpoolEntry, tracker *core.SessionTracker, db *gorm.DB, observe func(instance string, batch core.TrafficBatch)) ([]TrafficAccountingSettlementResult, error) {
	results := make([]TrafficAccountingSettlementResult, 0, len(entries))
	keepInstances := keepTrafficEntryInstances(entries)
	for i := range entries {
		res, err := a.settleOneLocked(ledger, &entries[i], tracker, db, keepInstances)
		if err != nil {
			return results, err
		}
		results = append(results, res)
		if observe != nil {
			observe(entries[i].Instance, entries[i].Batch)
		}
	}
	if tracker != nil {
		res, err := a.reconcileAckLostPendingLocked(ledger, tracker, db, observe)
		if err != nil {
			return results, err
		}
		if res != nil {
			results = append(results, *res)
		}
	}
	return results, nil
}

func (a *TrafficAccounting) settleOneLocked(ledger *trafficSpoolLedger, entry *trafficSpoolEntry, tracker *core.SessionTracker, db *gorm.DB, keepInstances map[string]bool) (TrafficAccountingSettlementResult, error) {
	result := TrafficAccountingSettlementResult{
		Instance:      entry.Instance,
		BatchID:       entry.BatchID,
		BatchDigest:   entry.BatchDigest,
		EnableTraffic: entry.EnableTraffic,
	}
	quarantine := func(reason string, cause error) error {
		path := a.spool.entryPath(entry.Instance, entry.BatchID)
		qpath, qerr := a.spool.quarantineWithBlock(ledger, keepInstances, path, reason, entry.Instance, entry.BatchID, entry.BatchDigest)
		if qerr != nil {
			return fmt.Errorf("quarantine entry %s (%s): %v; original error: %v", trafficEntryFilename(entry.Instance, entry.BatchID), reason, qerr, cause)
		}
		return &TrafficQuarantineError{
			Reason:         reason,
			File:           trafficEntryFilename(entry.Instance, entry.BatchID),
			QuarantinePath: qpath,
			Err:            cause,
		}
	}

	currentTarget, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return result, wrapTrafficDBError(err)
	}
	if ledger.Target == "" {
		// An entry sampled before the installation ever proved its target
		// database has no trustworthy ownership proof: isolate it instead of
		// blindly applying it to whichever database appears later.
		return result, quarantine("target_unproven", ErrTrafficTargetMismatch)
	}
	if ledger.Target != currentTarget || (entry.Target != "" && entry.Target != currentTarget) {
		return result, quarantine("target_mismatch", ErrTrafficTargetMismatch)
	}

	tx := db.Begin()
	if tx.Error != nil {
		return result, wrapTrafficDBError(tx.Error)
	}
	txTarget, err := database.UsageBatchTargetIdentity(tx)
	if err != nil {
		_ = tx.Rollback().Error
		return result, wrapTrafficDBError(err)
	}
	if txTarget != currentTarget {
		_ = tx.Rollback().Error
		return result, quarantine("target_mismatch", ErrTrafficTargetMismatch)
	}
	cp, err := database.LoadTrafficCheckpoint(tx, entry.Instance, true)
	if err != nil {
		_ = tx.Rollback().Error
		return result, wrapTrafficDBError(err)
	}
	ledgerInst, hasLedger := ledger.Instances[entry.Instance]

	finishAlreadyCommitted := func() (TrafficAccountingSettlementResult, error) {
		_ = tx.Rollback().Error
		result.AlreadyCommitted = true
		confirmTrafficLedgerInstance(ledger, entry.Instance, cp, false)
		if err := a.spool.saveLedgerKeep(ledger, keepInstances); err != nil {
			return result, err
		}
		if err := a.spool.removeEntry(entry.Instance, entry.BatchID); err != nil {
			return result, err
		}
		result.RemovedEntry = true
		if trafficAccountingBeforeACKHook != nil {
			if err := trafficAccountingBeforeACKHook(entry); err != nil {
				return result, err
			}
		}
		result.ACKed = a.ackLiveTracker(entry, tracker)
		return result, nil
	}

	if err := checkTrafficLedgerAnchor(tx, ledger); err != nil {
		_ = tx.Rollback().Error
		if errors.Is(err, ErrTrafficRestoredSnapshot) {
			return result, quarantine("restored_snapshot", err)
		}
		return result, err
	}
	if cp.Exists && cp.LastBatchID == entry.BatchID {
		if cp.LastDigest != entry.BatchDigest {
			_ = tx.Rollback().Error
			return result, quarantine("same_id_digest_conflict", ErrTrafficBatchConflict)
		}
		if hasLedger {
			if ledgerInst.LastBatchID > cp.LastBatchID ||
				(ledgerInst.LastBatchID == cp.LastBatchID && ledgerInst.LastDigest != cp.LastDigest) ||
				(ledgerInst.Retired && cp.Status != model.TrafficCheckpointRetired) {
				_ = tx.Rollback().Error
				return result, quarantine("restored_snapshot", ErrTrafficRestoredSnapshot)
			}
		}
		return finishAlreadyCommitted()
	}
	if cp.Exists && cp.Status == model.TrafficCheckpointRetired {
		_ = tx.Rollback().Error
		return result, quarantine("instance_retired", ErrTrafficInstanceRetired)
	}
	if hasLedger {
		if ledgerInst.Retired {
			_ = tx.Rollback().Error
			return result, quarantine("retired_mismatch", ErrTrafficRestoredSnapshot)
		}
		if ledgerInst.LastBatchID > 0 {
			if !cp.Exists || cp.LastBatchID < ledgerInst.LastBatchID ||
				(cp.LastBatchID == ledgerInst.LastBatchID && cp.LastDigest != ledgerInst.LastDigest) {
				_ = tx.Rollback().Error
				return result, quarantine("checkpoint_mismatch", ErrTrafficRestoredSnapshot)
			}
		}
	}

	var prevID uint64
	prevDigest := ""
	if entry.PreviousKnown {
		requirePreviousRow := entry.PreviousExists || entry.PreviousBatchID > 0 || entry.PreviousDigest != ""
		if cp.Exists {
			if cp.LastBatchID != entry.PreviousBatchID || cp.LastDigest != entry.PreviousDigest {
				_ = tx.Rollback().Error
				return result, quarantine("previous_mismatch", ErrTrafficRestoredSnapshot)
			}
		} else if requirePreviousRow {
			_ = tx.Rollback().Error
			return result, quarantine("previous_missing", ErrTrafficRestoredSnapshot)
		}
		prevID, prevDigest = entry.PreviousBatchID, entry.PreviousDigest
	} else if cp.Exists {
		// DB checkpoint is authoritative for an entry sampled while the
		// database was unavailable; a ledger that lags behind the DB is allowed.
		prevID, prevDigest = cp.LastBatchID, cp.LastDigest
	}
	if prevID > 0 && cp.Exists && (cp.LastBatchID != prevID || cp.LastDigest != prevDigest) {
		_ = tx.Rollback().Error
		return result, quarantine("previous_mismatch", ErrTrafficRestoredSnapshot)
	}
	if prevID == 0 {
		if cp.Exists && (cp.LastBatchID != 0 || cp.LastDigest != "") {
			_ = tx.Rollback().Error
			return result, quarantine("previous_mismatch", ErrTrafficRestoredSnapshot)
		}
	} else if entry.BatchID != prevID+1 {
		_ = tx.Rollback().Error
		reason := "batch_gap"
		if entry.BatchID <= prevID {
			reason = "batch_late_replay"
		}
		return result, quarantine(reason, fmt.Errorf("%w: prev=%d next=%d", ErrTrafficBatchOrder, prevID, entry.BatchID))
	}

	if len(entry.Batch.Users) > 0 && entry.Batch.UserSources == nil {
		// Keep the canonical old file in place so it can be recovered. A
		// matching committed checkpoint was already handled above.
		_ = tx.Rollback().Error
		return result, fmt.Errorf("%w: instance %s batch %d", ErrTrafficUserSourcesUnknown, entry.Instance, entry.BatchID)
	}
	unverified, err := unverifiedTrafficUsers(entry.Batch)
	if err != nil {
		_ = tx.Rollback().Error
		return result, err
	}
	confirmed := entry.Batch.ConfirmedUsers()
	deltas := make([]database.UsageBatchDelta, 0, len(confirmed))
	for _, item := range confirmed {
		deltas = append(deltas, database.UsageBatchDelta(item))
	}
	usageResult, err := database.ApplyUsageBatch(tx, deltas, database.UsageBatchOptions{
		SampledAtMillis: entry.Batch.SampledAt,
		CyclesKnown:     entry.CyclesKnown,
		SampleCycles:    entry.SampleCycles,
	})
	if err != nil {
		_ = tx.Rollback().Error
		var validation *database.UsageBatchValidationError
		if errors.As(err, &validation) {
			return result, quarantine("validation", err)
		}
		return result, wrapTrafficDBError(err)
	}
	if trafficAccountingAfterApplyHook != nil {
		if err := trafficAccountingAfterApplyHook(entry); err != nil {
			_ = tx.Rollback().Error
			return result, err
		}
	}

	sec := entry.Batch.SampledAt / 1000
	bucket := sec - sec%entry.BucketSeconds
	if auditRows := buildTrafficAuditRows(entry.Batch, unverified, bucket); len(auditRows) > 0 {
		written := tx.CreateInBatches(&auditRows, statsInsertBatch)
		if written.Error != nil || written.RowsAffected != int64(len(auditRows)) {
			_ = tx.Rollback().Error
			if written.Error != nil {
				return result, wrapTrafficDBError(written.Error)
			}
			return result, errors.New("traffic accounting audit write incomplete")
		}
	}
	if entry.EnableTraffic {
		result.HistoryBucket = bucket
		if historyRows := buildTrafficHistoryRows(entry.Batch); len(historyRows) > 0 {
			if err := upsertTrafficBatchHistory(tx, historyRows, bucket); err != nil {
				_ = tx.Rollback().Error
				return result, wrapTrafficDBError(err)
			}
			result.HistoryRows = len(historyRows)
		}
	}
	result.Usage = usageResult

	now := time.Now().Unix()
	if prevID == 0 {
		if cp.Exists {
			ok, err := database.InitializeTrafficCheckpoint(tx, entry.Instance, entry.BatchID, entry.BatchDigest, now)
			if err != nil {
				_ = tx.Rollback().Error
				return result, wrapTrafficDBError(err)
			}
			if !ok {
				_ = tx.Rollback().Error
				return result, fmt.Errorf("%w: zero-watermark checkpoint changed concurrently", ErrTrafficCheckpointConflict)
			}
		} else {
			if err := database.CreateTrafficCheckpoint(tx, entry.Instance, entry.BatchID, entry.BatchDigest, now); err != nil {
				_ = tx.Rollback().Error
				return result, wrapTrafficDBError(err)
			}
		}
	} else {
		ok, err := database.AdvanceTrafficCheckpoint(tx, entry.Instance, prevID, prevDigest, entry.BatchID, entry.BatchDigest, now)
		if err != nil {
			_ = tx.Rollback().Error
			return result, wrapTrafficDBError(err)
		}
		if !ok {
			_ = tx.Rollback().Error
			return result, fmt.Errorf("%w: checkpoint compare-and-set failed", ErrTrafficCheckpointConflict)
		}
	}
	if trafficAccountingBeforeCommitHook != nil {
		if err := trafficAccountingBeforeCommitHook(tx); err != nil {
			_ = tx.Rollback().Error
			return result, fmt.Errorf("%w: %w", ErrTrafficCommitUncertain, err)
		}
	}
	if err := tx.Commit().Error; err != nil {
		return result, fmt.Errorf("%w: %w", ErrTrafficCommitUncertain, err)
	}
	if trafficAccountingAfterCommitHook != nil {
		if err := trafficAccountingAfterCommitHook(entry); err != nil {
			return result, err
		}
	}

	confirmTrafficLedgerInstance(ledger, entry.Instance, database.TrafficCheckpointState{
		Exists:      true,
		Instance:    entry.Instance,
		LastBatchID: entry.BatchID,
		LastDigest:  entry.BatchDigest,
		Status:      model.TrafficCheckpointActive,
		UpdatedAt:   now,
	}, true)
	if err := a.spool.saveLedgerKeep(ledger, keepInstances); err != nil {
		return result, err
	}
	if err := a.spool.removeEntry(entry.Instance, entry.BatchID); err != nil {
		return result, err
	}
	result.RemovedEntry = true
	if trafficAccountingBeforeACKHook != nil {
		if err := trafficAccountingBeforeACKHook(entry); err != nil {
			return result, err
		}
	}
	result.ACKed = a.ackLiveTracker(entry, tracker)
	return result, nil
}

// ackLiveTracker acknowledges only the exact pending batch of the same tracker
// instance with the same payload digest. Entries recovered from another
// instance, or a same-ID different payload, are never acknowledged.
func (a *TrafficAccounting) ackLiveTracker(entry *trafficSpoolEntry, tracker *core.SessionTracker) bool {
	if tracker == nil {
		return false
	}
	pending, ok := tracker.PendingTrafficBatch()
	if !ok || pending.Instance != entry.Instance || pending.ID != entry.BatchID {
		return false
	}
	if trafficBatchDigest(pending) != entry.BatchDigest {
		return false
	}
	return tracker.AckTrafficBatch(entry.BatchID)
}

// buildTrafficHistoryRows projects optional history from inbounds, outbounds,
// verified stable IDs and name-only traffic. The separate audit rows below
// are part of settlement even when optional history is disabled.
func buildTrafficHistoryRows(batch core.TrafficBatch) []model.Stats {
	confirmed := batch.ConfirmedUsers()
	rows := make([]model.Stats, 0, 2*(len(batch.Inbound)+len(batch.Outbound)+len(confirmed)+len(batch.Unmanaged)))
	for _, item := range batch.Inbound {
		rows = appendTrafficRows(rows, "inbound", item.Tag, item.Up, item.Down)
	}
	for _, item := range batch.Outbound {
		rows = appendTrafficRows(rows, "outbound", item.Tag, item.Up, item.Down)
	}
	for _, item := range confirmed {
		rows = appendTrafficRows(rows, statsClientResource, statsClientTag(item.ClientID), item.Up, item.Down)
	}
	for _, item := range batch.Unmanaged {
		rows = appendTrafficRows(rows, "user", item.Tag, item.Up, item.Down)
	}
	return mergeStats(rows)
}

const (
	statsTrafficUnverifiedResource = "traffic_unverified"
	statsTrafficAnonymousResource  = "traffic_anonymous"
)

// buildTrafficAuditRows retains attribution evidence under the exact sample
// instance and ID, in the same transaction as the checkpoint. The claimed ID
// and quoted name in each unverified tag are labels for reconciliation only.
func buildTrafficAuditRows(batch core.TrafficBatch, unverified []core.UserTrafficDelta, bucket int64) []model.Stats {
	if batch.UserSources == nil || len(unverified)+len(batch.UserSources.Anonymous) == 0 {
		return nil
	}
	prefix := batch.Instance + "/" + strconv.FormatUint(batch.ID, 10)
	rows := make([]model.Stats, 0, 2*(len(unverified)+len(batch.UserSources.Anonymous)))
	for _, item := range unverified {
		tag := prefix + "/" + strconv.FormatUint(item.ClientID, 10) + ":" + strconv.Quote(item.Name)
		rows = appendTrafficRows(rows, statsTrafficUnverifiedResource, tag, item.Up, item.Down)
	}
	for _, item := range batch.UserSources.Anonymous {
		rows = appendTrafficRows(rows, statsTrafficAnonymousResource, prefix, item.Up, item.Down)
	}
	rows = mergeStats(rows)
	for i := range rows {
		rows[i].DateTime = bucket
	}
	return rows
}

func appendTrafficRows(rows []model.Stats, resource, tag string, up, down int64) []model.Stats {
	if up > 0 {
		rows = append(rows, model.Stats{Resource: resource, Tag: tag, Direction: true, Traffic: up})
	}
	if down > 0 {
		rows = append(rows, model.Stats{Resource: resource, Tag: tag, Direction: false, Traffic: down})
	}
	return rows
}

func upsertTrafficBatchHistory(tx *gorm.DB, rows []model.Stats, bucket int64) error {
	for i := range rows {
		rows[i].DateTime = bucket
	}
	bounded := "stats.traffic BETWEEN 0 AND 9223372036854775807 - excluded.traffic"
	if tx.Dialector.Name() == "sqlite" {
		bounded += " AND typeof(stats.traffic) = 'integer'"
	}
	written := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "resource"}, {Name: "tag"}, {Name: "date_time"}, {Name: "direction"}},
		DoUpdates: clause.Assignments(map[string]any{"traffic": gorm.Expr("stats.traffic + excluded.traffic")}),
		Where:     clause.Where{Exprs: []clause.Expression{gorm.Expr(bounded)}},
	}).CreateInBatches(&rows, statsInsertBatch)
	if written.Error != nil {
		return written.Error
	}
	if written.RowsAffected != int64(len(rows)) {
		return errors.New("traffic accounting history write incomplete or overflows int64")
	}
	return nil
}
