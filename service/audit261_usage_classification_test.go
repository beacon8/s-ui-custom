package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestAudit261UnknownCommitAndRetentionFailure(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		audit252Isolate(t)
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		confirmed := createClient(t, db, &model.Client{Name: "audit261-confirmed", Enable: true})
		unverified := createClient(t, db, &model.Client{Name: "audit261-unverified", Enable: true})
		base := context.Background()
		audit252Open(t, tracker, audit252Panel(base, confirmed.Id, confirmed.Name), confirmed.Name, "audit261-panel", 3, 4)
		principal := identity.WithPrincipal(base, identity.Principal{ClientID: uint64(unverified.Id), Name: unverified.Name})
		audit252Open(t, tracker, principal, unverified.Name, "audit261-unknown", 5, 6)

		lost := errors.New("audit261 lost commit acknowledgement")
		statsCommit = func(tx *gorm.DB) error {
			receipt := tx.Statement.ConnPool.(*statsCommitReceipt)
			receipt.TxCommitter = statsLostDriverACK{TxCommitter: receipt.TxCommitter, lost: lost}
			return tx.Commit().Error
		}
		dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
		if err := os.WriteFile(dir, []byte("fixture prevents the first retention write"), 0o600); err != nil {
			t.Fatal(err)
		}
		fault := errors.New("audit261 retained entry directory sync failed")
		syncRejectedLegacyStatsDir = func(string) error { return fault }
		drains := 0
		afterStatsDrainHook = func() { drains++ }
		stats := &StatsService{}
		requireBoth := func(err error) {
			t.Helper()
			if !errors.Is(err, errStatsCommitUnknown) || !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || errors.Is(err, lost) || drains != 1 {
				t.Fatalf("must report both failures without exposing driver detail or draining again: %v (drains=%d)", err, drains)
			}
		}
		requireBoth(stats.SaveStats(true, 60))
		statsMu.Lock()
		held, uncertain := unwrittenRejectedLegacyStats, uncertainStatsCommit
		pending := len(pendingStats) + len(pendingUsage)
		statsMu.Unlock()
		if held == nil || held.db != db || pending != 0 || uncertain == nil || uncertain.db != db ||
			!errors.Is(uncertain.err, lost) || len(uncertain.usage) != 1 {
			t.Fatalf("original cuts not held separately: held=%+v uncertain=%+v pending=%d", held, uncertain, pending)
		}
		if delta := uncertain.usage[confirmed.Id]; delta == nil || delta.Up != 3 || delta.Down != 4 {
			t.Fatalf("unknown batch lost confirmed usage: %+v", delta)
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		for round := 1; round <= 2; round++ {
			err := stats.SaveStats(true, 60)
			requireBoth(err)
			if !errors.Is(err, fault) {
				t.Fatalf("round %d must report the failed sync: %v", round, err)
			}
		}
		paths := audit252RecordPaths(t)
		if len(paths) != 1 || filepath.Base(paths[0]) != held.record.ID+trafficSpoolEntrySuffix {
			t.Fatalf("sync failure must keep only the original linked entry: %v", paths)
		}

		syncRejectedLegacyStatsDir = syncTrafficDir
		for round := 1; round <= 3; round++ {
			if err := stats.SaveStats(true, 60); err != errStatsCommitUnknown || drains != 1 {
				t.Fatalf("recovered retention round %d must keep the accounting barrier: %v (drains=%d)", round, err, drains)
			}
		}
		statsMu.Lock()
		unwritten, stillUncertain := unwrittenRejectedLegacyStats, uncertainStatsCommit
		statsMu.Unlock()
		if unwritten != nil || stillUncertain != uncertain || !reflect.DeepEqual(audit252RecordPaths(t), paths) {
			t.Fatalf("retention recovery duplicated or lost an original cut: unwritten=%+v uncertain=%+v", unwritten, stillUncertain)
		}
		record, err := readRejectedLegacyStats(paths[0])
		want := []core.UserTrafficDelta{{ClientID: uint64(unverified.Id), Name: unverified.Name, Up: 5, Down: 6}}
		if err != nil || !reflect.DeepEqual(record.Sample.UnverifiedUsers, want) || len(record.Sample.ConfirmedUsers) != 0 || len(record.Sample.Stats) != 0 {
			t.Fatalf("durable entry must contain only the unverified cut: %+v %v", record, err)
		}
		if got := clientTxnUsage(t, db, confirmed.Id); got.TotalUp != 3 || got.TotalDown != 4 {
			t.Fatalf("actually committed usage changed after the lost acknowledgement: %+v", got)
		}
		if got := clientTxnUsage(t, db, unverified.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("unverified bytes were charged: %+v", got)
		}
		if up, down := audit252History(t, db, confirmed.Name); up != 3 || down != 4 {
			t.Fatalf("confirmed history=%d/%d, want 3/4", up, down)
		}
		if up, down := audit252History(t, db, unverified.Name); up != 5 || down != 6 {
			t.Fatalf("unverified history=%d/%d, want 5/6", up, down)
		}
	})
}
