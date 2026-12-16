package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type trafficRestoreCheckpoint struct {
	LastBatchID uint64
	LastDigest  string
	Status      string
}

// RestoreTrafficProtectedBackupConfirmed is the explicit protected restore
// path for callers that already hold the upper database-switch exclusive,
// stopped scheduling and drained/stopped core settlement. It validates the
// real TrafficAccounting ledger/spool against the original database target
// before switching, rechecks after the safety backup is written, and verifies
// the restored checkpoint rows inside the same restore transaction before
// commit. A mismatch or error rolls back the restore and leaves the original
// database and traffic ledger unchanged.
func RestoreTrafficProtectedBackupConfirmed(acc *TrafficAccounting, path string, confirmed *database.BackupManifest) (database.RestoreResult, error) {
	if acc == nil || acc.spool == nil {
		return database.RestoreResult{}, errors.New("traffic accounting is nil")
	}
	if confirmed == nil {
		return database.RestoreResult{}, errors.New("confirmed backup manifest is required")
	}
	// Match the existing accounting lock order: reset boundary -> opMu ->
	// cross-process spool flock. The same locks stay held across the real
	// RestoreBackupConfirmed transaction so no sample/settle/reset can mutate
	// the ledger or pending queue while the switch is in progress.
	trafficAccountingResetMu.Lock()
	defer trafficAccountingResetMu.Unlock()
	unlock, err := acc.lockOp()
	if err != nil {
		return database.RestoreResult{}, err
	}
	defer unlock()

	ledger, err := loadTrafficLedgerForProtectedRestore(acc)
	if err != nil {
		return database.RestoreResult{}, err
	}
	var expected map[string]trafficRestoreCheckpoint
	verifyCurrent := func(tx *gorm.DB) error {
		if err := ensureTrafficRestorePendingEmpty(acc); err != nil {
			return err
		}
		if err := validateTrafficRestoreLedger(tx, ledger); err != nil {
			return err
		}
		current, err := loadTrafficRestoreCheckpoints(tx)
		if err != nil {
			return err
		}
		if expected == nil {
			expected = current
			return nil
		}
		return compareTrafficRestoreCheckpoints(expected, current, "current")
	}
	verifyRestored := func(tx *gorm.DB) error {
		if err := ensureTrafficRestorePendingEmpty(acc); err != nil {
			return err
		}
		if err := validateTrafficRestoreLedger(tx, ledger); err != nil {
			return err
		}
		restored, err := loadTrafficRestoreCheckpoints(tx)
		if err != nil {
			return err
		}
		if expected == nil {
			return fmt.Errorf("%w: pre-switch traffic checkpoint snapshot is missing", ErrTrafficRestoredSnapshot)
		}
		return compareTrafficRestoreCheckpoints(expected, restored, "restored")
	}

	return database.RestoreBackupConfirmedWithVerify(path, confirmed, database.RestoreVerifyCallbacks{
		PreSwitchVerify:   verifyCurrent,
		AfterSafetyVerify: verifyCurrent,
		Verify:            verifyRestored,
	})
}

func loadTrafficLedgerForProtectedRestore(acc *TrafficAccounting) (*trafficSpoolLedger, error) {
	ledgerPath := filepath.Join(acc.spool.dir, trafficSpoolLedgerFile)
	if _, err := os.Lstat(ledgerPath); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: traffic ledger is missing", ErrTrafficRestoredSnapshot)
		}
		return nil, err
	}
	ledger, err := acc.spool.loadLedger()
	if err != nil {
		return nil, err
	}
	if err := trafficReconciliationError(ledger); err != nil {
		return nil, err
	}
	if ledger.Target == "" {
		return nil, fmt.Errorf("%w: traffic ledger target identity is not bound", ErrTrafficTargetMismatch)
	}
	if err := ensureTrafficRestorePendingEmpty(acc); err != nil {
		return nil, err
	}
	return ledger, nil
}

func ensureTrafficRestorePendingEmpty(acc *TrafficAccounting) error {
	entries, err := os.ReadDir(acc.spool.pendingDir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("%w: %d pending or unknown traffic spool entries remain", ErrTrafficSpoolReplayRequired, len(entries))
	}
	return nil
}

func validateTrafficRestoreLedger(tx *gorm.DB, ledger *trafficSpoolLedger) error {
	if ledger == nil {
		return fmt.Errorf("%w: traffic ledger is missing", ErrTrafficRestoredSnapshot)
	}
	if err := trafficReconciliationError(ledger); err != nil {
		return err
	}
	target, err := database.UsageBatchTargetIdentity(tx)
	if err != nil {
		return wrapTrafficDBError(err)
	}
	if ledger.Target == "" || ledger.Target != target {
		return fmt.Errorf("%w: traffic ledger target identity does not match restore target", ErrTrafficTargetMismatch)
	}
	if ledger.LastBatchID != 0 {
		li, ok := ledger.Instances[ledger.LastInstance]
		if !ok || li.LastBatchID != ledger.LastBatchID || li.LastDigest != ledger.LastDigest {
			return fmt.Errorf("%w: ledger anchor for instance %s does not match managed instance state", ErrTrafficRestoredSnapshot, ledger.LastInstance)
		}
	}
	instances := make([]string, 0, len(ledger.Instances))
	for instance := range ledger.Instances {
		instances = append(instances, instance)
	}
	sort.Strings(instances)
	for _, instance := range instances {
		li := ledger.Instances[instance]
		cp, err := database.LoadTrafficCheckpoint(tx, instance, false)
		if err != nil {
			return wrapTrafficDBError(err)
		}
		if !cp.Exists {
			return fmt.Errorf("%w: checkpoint for instance %s is missing", ErrTrafficRestoredSnapshot, instance)
		}
		if cp.LastBatchID < li.LastBatchID {
			return fmt.Errorf("%w: checkpoint for instance %s is behind the traffic ledger", ErrTrafficRestoredSnapshot, instance)
		}
		if cp.LastBatchID > li.LastBatchID {
			return fmt.Errorf("%w: checkpoint for instance %s is ahead of the traffic ledger without pending evidence", ErrTrafficRestoredSnapshot, instance)
		}
		if cp.LastDigest != li.LastDigest {
			return fmt.Errorf("%w: checkpoint digest for instance %s conflicts with the traffic ledger", ErrTrafficBatchConflict, instance)
		}
		if cp.Status != model.TrafficCheckpointActive && cp.Status != model.TrafficCheckpointRetired {
			return fmt.Errorf("%w: checkpoint status for instance %s is invalid", ErrTrafficRestoredSnapshot, instance)
		}
		if (cp.Status == model.TrafficCheckpointRetired) != li.Retired {
			return fmt.Errorf("%w: checkpoint retired state for instance %s differs from the traffic ledger", ErrTrafficRestoredSnapshot, instance)
		}
	}
	return nil
}

func loadTrafficRestoreCheckpoints(tx *gorm.DB) (map[string]trafficRestoreCheckpoint, error) {
	var rows []model.TrafficCheckpoint
	if err := tx.Model(&model.TrafficCheckpoint{}).Order("instance ASC").Find(&rows).Error; err != nil {
		return nil, wrapTrafficDBError(err)
	}
	out := make(map[string]trafficRestoreCheckpoint, len(rows))
	for _, row := range rows {
		if row.Instance == "" {
			return nil, fmt.Errorf("%w: empty checkpoint instance in database", ErrTrafficRestoredSnapshot)
		}
		out[row.Instance] = trafficRestoreCheckpoint{
			LastBatchID: row.LastBatchID,
			LastDigest:  row.LastDigest,
			Status:      row.Status,
		}
	}
	return out, nil
}

func compareTrafficRestoreCheckpoints(expected, actual map[string]trafficRestoreCheckpoint, phase string) error {
	instances := make([]string, 0, len(expected))
	for instance := range expected {
		instances = append(instances, instance)
	}
	sort.Strings(instances)
	for _, instance := range instances {
		want := expected[instance]
		got, ok := actual[instance]
		if !ok {
			return fmt.Errorf("%w: %s traffic checkpoint for instance %s is missing", ErrTrafficRestoredSnapshot, phase, instance)
		}
		if got.LastBatchID < want.LastBatchID {
			return fmt.Errorf("%w: %s traffic checkpoint for instance %s went backwards", ErrTrafficRestoredSnapshot, phase, instance)
		}
		if got.LastBatchID > want.LastBatchID {
			return fmt.Errorf("%w: %s traffic checkpoint for instance %s is ahead without evidence", ErrTrafficRestoredSnapshot, phase, instance)
		}
		if got.LastDigest != want.LastDigest {
			return fmt.Errorf("%w: %s traffic checkpoint digest for instance %s conflicts", ErrTrafficBatchConflict, phase, instance)
		}
		if got.Status != want.Status {
			return fmt.Errorf("%w: %s traffic checkpoint retired state for instance %s differs", ErrTrafficRestoredSnapshot, phase, instance)
		}
	}
	restoredNames := make([]string, 0, len(actual))
	for instance := range actual {
		restoredNames = append(restoredNames, instance)
	}
	sort.Strings(restoredNames)
	for _, instance := range restoredNames {
		if _, ok := expected[instance]; !ok {
			return fmt.Errorf("%w: %s traffic checkpoint contains unknown instance %s", ErrTrafficRestoredSnapshot, phase, instance)
		}
	}
	return nil
}

const defaultTrafficRestoreGuardTimeout = 30 * time.Second

// TrafficRestoreGuardConfig wires the explicit protected restore callback that
// the application holder configures before starting web.Server. The holder is
// responsible for supplying the real confirmed scheduler-stop step; the guard
// runs the real ConfigTrafficCycleLifecycle.StopCoreAndSettle, blocks new core
// lifecycle transitions through the existing lifecycleMu during the restore,
// and then invokes RestoreTrafficProtectedBackupConfirmed under the same
// accounting ledger. It never acquires the database-switch exclusive itself.
type TrafficRestoreGuardConfig struct {
	Lifecycle               *ConfigTrafficCycleLifecycle
	Accounting              *TrafficAccounting
	SampleOptions           TrafficAccountingSampleOptions
	ConfirmSchedulerStopped func(context.Context) error
	Timeout                 time.Duration
}

type trafficRestoreGuardState struct {
	mu         sync.Mutex
	settled    bool
	db         *gorm.DB
	target     string
	accounting *TrafficAccounting
	core       *core.Core
}

// NewTrafficRestoreGuard returns the explicit guard callback for
// web.Server.SetTrafficRestoreGuard. It fails closed when the scheduler-stop
// confirmation is missing, when StopCoreAndSettle cannot prove the old core
// detached and settled against this exact accounting ledger/target, or when a
// previous successful settlement is not bound to the current lifecycle,
// database generation, target identity and ledger.
func NewTrafficRestoreGuard(cfg TrafficRestoreGuardConfig) (func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error), error) {
	if cfg.Lifecycle == nil || cfg.Lifecycle.configService == nil || cfg.Lifecycle.boundDB == nil {
		return nil, fmt.Errorf("%w: traffic restore lifecycle is not initialized", ErrTrafficCycleLifecycleUnproven)
	}
	if cfg.Accounting == nil || cfg.Accounting.spool == nil {
		return nil, errors.New("traffic restore accounting is nil")
	}
	if cfg.ConfirmSchedulerStopped == nil {
		return nil, fmt.Errorf("%w: scheduler stop confirmation is required", ErrTrafficCycleLifecycleUnproven)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTrafficRestoreGuardTimeout
	}
	state := &trafficRestoreGuardState{}
	return func(ctx context.Context, path string, manifest *database.BackupManifest) (database.RestoreResult, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		if err := cfg.ConfirmSchedulerStopped(ctx); err != nil {
			return database.RestoreResult{}, fmt.Errorf("%w: scheduler stop was not confirmed", ErrTrafficCycleLifecycleUnproven)
		}
		db := database.GetDB()
		if db == nil || db != cfg.Lifecycle.boundDB {
			return database.RestoreResult{}, fmt.Errorf("%w: database generation changed", ErrTrafficTargetMismatch)
		}
		target, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			return database.RestoreResult{}, wrapTrafficDBError(err)
		}
		if target != cfg.Lifecycle.boundIdentity {
			return database.RestoreResult{}, fmt.Errorf("%w: database target identity changed", ErrTrafficTargetMismatch)
		}

		markSettled := func() {
			state.mu.Lock()
			state.settled = true
			state.db = db
			state.target = target
			state.accounting = cfg.Accounting
			state.core = corePtr
			state.mu.Unlock()
		}
		running := corePtr != nil && (corePtr.IsRunning() || corePtr.GetInstance() != nil)
		handled := false
		if running {
			// A new/active core generation invalidates any earlier settled proof
			// until it is stopped and settled on this same guard.
			state.mu.Lock()
			state.settled = false
			state.mu.Unlock()
			stopRes, stopErr := cfg.Lifecycle.StopCoreAndSettle(ctx, cfg.Accounting, cfg.SampleOptions)
			if stopErr != nil {
				return database.RestoreResult{}, stopErr
			}
			if !stopRes.Stopped || !stopRes.Succeeded {
				return database.RestoreResult{}, fmt.Errorf("%w: core stop and final settlement were not confirmed", ErrTrafficCycleLifecycleUnproven)
			}
			if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
				return database.RestoreResult{}, fmt.Errorf("%w: old core is still attached after stop", ErrTrafficCycleLifecycleUnproven)
			}
			markSettled()
			handled = true
		} else if block := trafficCycleStopBlockedForCurrentCore(); block != nil {
			// First stop succeeded but final settlement failed: retry only the
			// settlement on the same confirmed holder/database/target/ledger.
			// Unconfirmed stop, takeover, wrong generation or wrong ledger stay
			// blocked and never clear the marker automatically.
			if !block.stopConfirmed || block.owner != cfg.Lifecycle || block.accounting != cfg.Accounting ||
				block.db != db || block.targetIdentity != target {
				return database.RestoreResult{}, fmt.Errorf("%w: unresolved core stop settlement cannot be confirmed for this holder, database and accounting ledger", ErrTrafficCycleLifecycleUnproven)
			}
			if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
				return database.RestoreResult{}, fmt.Errorf("%w: old core is still attached during stop settlement retry", ErrTrafficCycleLifecycleUnproven)
			}
			stopRes, stopErr := cfg.Lifecycle.StopCoreAndSettle(ctx, cfg.Accounting, cfg.SampleOptions)
			if stopErr != nil {
				return database.RestoreResult{}, stopErr
			}
			if !stopRes.Stopped || !stopRes.Succeeded {
				return database.RestoreResult{}, fmt.Errorf("%w: core stop settlement retry was not confirmed", ErrTrafficCycleLifecycleUnproven)
			}
			if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
				return database.RestoreResult{}, fmt.Errorf("%w: old core is still attached after stop settlement retry", ErrTrafficCycleLifecycleUnproven)
			}
			if trafficCycleStopBlockedForCurrentCore() != nil {
				return database.RestoreResult{}, fmt.Errorf("%w: unresolved core stop settlement remains after retry", ErrTrafficCycleLifecycleUnproven)
			}
			markSettled()
			handled = true
		}

		// Block new core starts/restarts/apply while the restore runs using the
		// existing lifecycle lock. A transition already in progress means new
		// starts cannot be confirmed blocked, so fail closed.
		if !lifecycleMu.TryLock() {
			return database.RestoreResult{}, fmt.Errorf("%w: core lifecycle transition in progress during protected restore", ErrTrafficCycleLifecycleUnproven)
		}
		defer lifecycleMu.Unlock()
		if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
			return database.RestoreResult{}, fmt.Errorf("%w: active core generation is present during protected restore", ErrTrafficCycleLifecycleUnproven)
		}
		if trafficCycleStopBlockedForCurrentCore() != nil {
			return database.RestoreResult{}, fmt.Errorf("%w: unresolved core stop settlement remains", ErrTrafficCycleLifecycleUnproven)
		}
		if !handled {
			state.mu.Lock()
			ok := state.settled && state.db == db && state.target == target && state.accounting == cfg.Accounting && state.core == corePtr
			state.mu.Unlock()
			if !ok {
				return database.RestoreResult{}, fmt.Errorf("%w: no confirmed successful stop settlement for this database and accounting ledger", ErrTrafficCycleLifecycleUnproven)
			}
		}
		if current := database.GetDB(); current == nil || current != db {
			return database.RestoreResult{}, fmt.Errorf("%w: database generation changed during protected restore", ErrTrafficTargetMismatch)
		}
		if currentTarget, err := database.UsageBatchTargetIdentity(db); err != nil || currentTarget != target {
			if err != nil {
				return database.RestoreResult{}, wrapTrafficDBError(err)
			}
			return database.RestoreResult{}, fmt.Errorf("%w: database target identity changed during protected restore", ErrTrafficTargetMismatch)
		}
		return RestoreTrafficProtectedBackupConfirmed(cfg.Accounting, path, manifest)
	}, nil
}
