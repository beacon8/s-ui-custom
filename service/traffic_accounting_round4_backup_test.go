package service

import (
	"errors"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"os"
	"path/filepath"
	"testing"

	"gorm.io/gorm"
)

func TestTrafficAccountingRestoreBackupConfirmedRejectsStaleLedgerBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "restore-ledger", Enable: true}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		instance := "restore-ledger-instance"
		batch1 := core.TrafficBatch{
			Instance: instance, ID: 9501, SampledAt: 1700000000000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 5, Down: 6}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 5, Down: 6}}},
		}
		entry1 := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 9501, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch1,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch1: %v", err)
		}
		requireUsage(t, db, c.Id, 5, 6, "batch1 before backup")

		// Real .suibak backup taken at batch1 watermark.
		backupPath := filepath.Join(t.TempDir(), "capacity-backup.suibak")
		f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := database.BuildBackup(f, "")
		if err != nil {
			f.Close()
			t.Fatalf("BuildBackup: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		inspected, err := database.InspectBackup(backupPath)
		if err != nil {
			t.Fatalf("InspectBackup: %v", err)
		}
		if inspected.SchemaLayout != "s-ui-21" {
			t.Fatalf("backup schema layout = %q, want s-ui-21", inspected.SchemaLayout)
		}
		if manifest.SchemaLayout != "s-ui-21" {
			t.Fatalf("build manifest layout = %q, want s-ui-21", manifest.SchemaLayout)
		}

		// Submit newer batch2 after the backup (DB + ledger move to 12/14).
		batch2 := core.TrafficBatch{
			Instance: instance, ID: 9502, SampledAt: 1700000001000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 7, Down: 8}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 7, Down: 8}}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 9502, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch2,
			PreviousKnown: true, PreviousBatchID: 9501, PreviousDigest: entry1.BatchDigest,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch2: %v", err)
		}
		requireUsage(t, db, c.Id, 12, 14, "batch2 after backup")

		// Sample a newer pending batch3 into the real spool, then restore the
		// old backup in place: DB returns to batch1 while ledger anchor/spool
		// still describe batch2/batch3.
		batch3 := core.TrafficBatch{
			Instance: instance, ID: 9503, SampledAt: 1700000002000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 9, Down: 10}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 9, Down: 10}}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 9503, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch3,
			PreviousKnown: true, PreviousBatchID: 9502, PreviousDigest: trafficBatchDigest(batch2),
		})
		if _, err := database.RestoreBackupConfirmed(backupPath, inspected); err != nil {
			t.Fatalf("RestoreBackupConfirmed: %v", err)
		}
		requireUsage(t, db, c.Id, 5, 6, "restored backup watermark")
		cp, err := database.LoadTrafficCheckpoint(db, instance, false)
		if err != nil || !cp.Exists || cp.LastBatchID != 9501 {
			t.Fatalf("restored checkpoint = %+v err=%v, want batch 9501", cp, err)
		}
		ledger, err := acc.spool.loadLedger()
		if err != nil || ledger.LastBatchID != 9502 {
			t.Fatalf("ledger anchor after restore = %+v err=%v, want still 9502", ledger, err)
		}

		// Pending batch3 must not be blindly applied to the old restored DB.
		if _, err := acc.Settle(nil, db); err == nil || (!errors.Is(err, ErrTrafficRestoredSnapshot) && !errors.Is(err, ErrTrafficTargetMismatch)) {
			t.Fatalf("Settle pending new batch after restore err = %v, want restored-snapshot/mismatch refusal", err)
		}
		requireUsage(t, db, c.Id, 5, 6, "new batch must not be applied to restored DB")
		if quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatalf("pending new batch not quarantined: count=%d", quarantineCount(t, acc.spool.quarantineDir))
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("pending new batch still in pending after refusal/quarantine")
		}
		cpAfter, err := database.LoadTrafficCheckpoint(db, instance, false)
		if err != nil || !cpAfter.Exists || cpAfter.LastBatchID != 9501 {
			t.Fatalf("refused new batch moved restored checkpoint: %+v err=%v", cpAfter, err)
		}

		// Reset boundary must also refuse rather than reset across stale ledger.
		resetCalled := false
		err = acc.RunTrafficResetBoundary(nil, db, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}, func() error {
			resetCalled = true
			return db.Transaction(func(tx *gorm.DB) error { return nil })
		})
		if err == nil || resetCalled {
			t.Fatalf("reset boundary after stale ledger restore err=%v resetCalled=%v", err, resetCalled)
		}
		requireUsage(t, db, c.Id, 5, 6, "reset must not run/change restored DB")
	})
}
