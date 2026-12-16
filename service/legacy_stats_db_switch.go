package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"gorm.io/gorm"
)

var (
	errLegacySwitchBusy            = errors.New("traffic lifecycle or settlement is busy; retry the database switch after it finishes")
	errLegacySwitchPending         = errors.New("traffic settlement is pending; retry the database switch after settlement succeeds")
	errLegacySwitchUnknown         = errors.New("traffic settlement outcome is unknown; database switch is blocked pending reconciliation")
	errLegacySwitchStopUnconfirmed = errors.New("the old core stop is unconfirmed; verify and reconcile before retrying the database switch")
	errLegacySwitchTracker         = errors.New("the old tracker can still hold traffic; enable maintenance and wait for the orderly stop before retrying the database switch")
)

// BeginLegacyStatsDatabaseSwitch is called under the exclusive switch fence for
// default accounting only. Hold the returned release through replacement so a
// lifecycle transition cannot start a replacement core across the check. The
// caller already excludes the normal cron and API paths. Never wait for a
// sampler or stop routine while holding the exclusive fence.
func BeginLegacyStatsDatabaseSwitch() (func(), error) {
	if !lifecycleMu.TryLock() {
		return nil, errLegacySwitchBusy
	}
	if !legacyStatsSettlementMu.TryLock() {
		lifecycleMu.Unlock()
		return nil, errLegacySwitchBusy
	}
	if err := checkLegacyStatsSwitchState(); err != nil {
		legacyStatsSettlementMu.Unlock()
		lifecycleMu.Unlock()
		return nil, err
	}
	fence := DatabaseSwitchFence
	fence.mu.Lock()
	admissionGeneration := fence.generation
	fence.mu.Unlock()
	db := database.GetDB()
	release := func() {
		recordDefaultTrafficSwitchHandover(admissionGeneration, db)
		legacyStatsSettlementMu.Unlock()
		lifecycleMu.Unlock()
	}
	return release, nil
}

// BeginLegacySQLiteImport provides rollback rebinding only during the admitted
// exclusive import. A rollback does not advance the generation or publish a
// successful handover proof.
func BeginLegacySQLiteImport() (release func(), rebind func(error) bool, err error) {
	unlock, err := BeginLegacyStatsDatabaseSwitch()
	if err != nil {
		return nil, nil, err
	}
	original := database.GetDB()
	fence := DatabaseSwitchFence
	fence.mu.Lock()
	generation := fence.generation
	fence.mu.Unlock()
	held := true
	return func() {
			held = false
			unlock()
		}, func(importErr error) bool {
			if !held {
				return false
			}
			current := database.GetDB()
			if current == original {
				return true
			}
			prior, reopened, ok := database.SQLiteImportRollbackPools(importErr)
			if !ok || prior != original || reopened != current {
				return false
			}
			fence.mu.Lock()
			admitted := fence.switching && !fence.blocked && fence.generation == generation
			fence.mu.Unlock()
			if !admitted || checkLegacyStatsSwitchState() != nil {
				return false
			}
			return rebindLegacySQLiteRollback(original, reopened, generation)
		}, nil
}

// Both lifecycle and legacy settlement locks are held. Updating the existing
// reset binding preserves its compare-and-swap retirement callback. The cron
// owner is also retained across retirement so a concurrent stop can finish.
func rebindLegacySQLiteRollback(original, reopened *gorm.DB, generation uint64) bool {
	binding := currentResetStatsScheduler.Load()
	owner := scheduledDefaultTrafficStop.Load()
	ownerMatches := owner != nil && !owner.finished && owner.db == original && owner.generation == generation
	if binding != nil && (!binding.legacy || binding.db != original || binding.generation != generation || !ownerMatches) {
		return false
	}
	if ownerMatches {
		owner.db = reopened
	}
	if binding != nil {
		binding.db = reopened
	}
	return true
}

func checkLegacyStatsSwitchState() error {
	queueErr := CheckLegacyStatsBeforeDatabaseSwitch()
	if queueErr == errLegacySwitchUnknown {
		return queueErr
	}
	if block := trafficCycleStopBlockedForCurrentCore(); block != nil {
		if !block.stopConfirmed {
			return errLegacySwitchStopUnconfirmed
		}
		return errLegacySwitchPending
	}
	if queueErr != nil {
		return queueErr
	}
	if corePtr != nil && (corePtr.IsRunning() || corePtr.GetInstance() != nil) {
		return errLegacySwitchTracker
	}
	return nil
}

// CheckLegacyStatsBeforeDatabaseSwitch checks the legacy queue and rejected
// samples under the exclusive database fence. A protected restore owns its
// explicit tracker; default replacement also checks lifecycle admission.
func CheckLegacyStatsBeforeDatabaseSwitch() error {
	if err := checkLegacyStatsSwitchMemory(); err != nil {
		return err
	}
	dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot verify rejected traffic retention before database switch: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || !trafficFileOwnedByUser(info) {
		return errors.New("cannot verify rejected traffic retention before database switch: unsafe directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cannot verify rejected traffic retention before database switch: %w", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), trafficSpoolEntrySuffix) || strings.HasPrefix(entry.Name(), trafficSpoolTempPrefix+"rejected-") {
			return errors.New("rejected traffic requires reconciliation before database switch")
		}
	}
	return nil
}

func checkLegacyStatsSwitchMemory() error {
	statsMu.Lock()
	defer statsMu.Unlock()
	if uncertainStatsCommit != nil {
		return errLegacySwitchUnknown
	}
	if unwrittenRejectedLegacyStats != nil {
		return errLegacyStatsRetentionUnconfirmed
	}
	if len(pendingStats) != 0 || len(pendingUsage) != 0 {
		return errLegacySwitchPending
	}
	return nil
}

// PrepareLegacyMaintenance freezes future starts without detaching the live
// tracker. The caller schedules the ordinary APP restart when needed so its
// existing stop path can settle the old tracker against the original database.
func (s *ConfigService) PrepareLegacyMaintenance() (bool, error) {
	if !lifecycleMu.TryLock() {
		return false, errors.New("core lifecycle is busy; retry enabling maintenance")
	}
	defer lifecycleMu.Unlock()
	if statsCommitBarrier() != nil {
		return false, errLegacySwitchUnknown
	}
	block := trafficCycleStopBlockedForCurrentCore()
	if block != nil && !block.stopConfirmed {
		return false, errLegacySwitchStopUnconfirmed
	}
	live := corePtr != nil && (corePtr.IsRunning() || corePtr.GetInstance() != nil)
	if live {
		binding := currentResetStatsScheduler.Load()
		generation, ready, _ := DatabaseSwitchFence.CaptureGeneration()
		if !ready || binding == nil || !binding.legacy || binding.db != database.GetDB() || binding.generation != generation {
			return false, errors.New("the default traffic scheduler is not ready; retry enabling maintenance")
		}
	}
	if err := s.SettingService.SetMaintenance(true); err != nil {
		return false, err
	}
	return live || block != nil, nil
}
