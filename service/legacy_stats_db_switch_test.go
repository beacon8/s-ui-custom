package service

import (
	"errors"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestLegacyStatsDatabaseSwitchRejectsUnknownCommit(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := manualResetSimpleDB(t)
		client := createClient(t, db, &model.Client{Name: "unknown-switch-commit", Enable: true})
		tracker := legacyResetTestTracker(t)
		lost := errors.New("private driver failure")
		statsCommit = func(tx *gorm.DB) error {
			receipt := tx.Statement.ConnPool.(*statsCommitReceipt)
			receipt.TxCommitter = statsLostDriverACK{TxCommitter: receipt.TxCommitter, lost: lost}
			return tx.Commit().Error
		}
		injectLegacyResetTraffic(t, tracker, client, 3, 4)
		if err := (&StatsService{}).SaveStats(false, 60); !errors.Is(err, errStatsCommitUnknown) {
			t.Fatalf("expected unknown commit: %v", err)
		}
		if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatalf("cannot enter exclusive switch: %s", reason)
		}
		defer DatabaseSwitchFence.EndSwitch()
		if err := CheckLegacyStatsBeforeDatabaseSwitch(); err == nil || err.Error() != "traffic settlement outcome is unknown; database switch is blocked pending reconciliation" {
			t.Fatalf("unknown legacy outcome admission: %v", err)
		}
		statsMu.Lock()
		retained := uncertainStatsCommit
		retryCount := len(pendingStats) + len(pendingUsage)
		statsMu.Unlock()
		if retained == nil || retained.db != db || !errors.Is(retained.err, lost) || retryCount != 0 {
			t.Fatalf("switch admission changed uncertain batch or retry queue: retained=%+v retryCount=%d", retained, retryCount)
		}
		if delta := retained.usage[client.Id]; delta == nil || delta.Up != 3 || delta.Down != 4 {
			t.Fatalf("retained usage = %+v", delta)
		}
	})
}
