package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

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
