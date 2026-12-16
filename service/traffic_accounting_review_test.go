package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func openSecondEmptyAccountingDB(t *testing.T) *gorm.DB {
	t.Helper()
	var db *gorm.DB
	var err error
	if os.Getenv("SUI_DB_TYPE") == config.DBPostgres {
		dsn := newTestPostgres(t)
		db, err = gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	} else {
		path := filepath.Join(t.TempDir(), "other-target.db")
		db, err = gorm.Open(sqlite.Open(path+"?_busy_timeout=10000&_journal_mode=WAL"), &gorm.Config{Logger: gormlogger.Discard})
	}
	if err != nil {
		t.Fatalf("open second empty db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
		t.Fatalf("AutoMigrate second db checkpoint: %v", err)
	}
	return db
}

func loadLedgerSnapshot(t *testing.T, acc *TrafficAccounting) *trafficSpoolLedger {
	t.Helper()
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ledger, err := acc.spool.loadLedger()
	if err != nil {
		t.Fatal(err)
	}
	return ledger
}

func prepareCommittedUnackedPending(t *testing.T, acc *TrafficAccounting, db *gorm.DB, tracker *core.SessionTracker) core.TrafficBatch {
	t.Helper()
	pending := tracker.ReadTrafficBatch()
	digest := trafficBatchDigest(pending)
	bindTrafficTargetForTest(t, acc, db)
	if err := db.Transaction(func(tx *gorm.DB) error {
		return database.CreateTrafficCheckpoint(tx, pending.Instance, pending.ID, digest, time.Now().Unix())
	}); err != nil {
		t.Fatalf("seed committed checkpoint: %v", err)
	}
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ledger, err := acc.spool.loadLedger()
	if err != nil {
		t.Fatal(err)
	}
	ledger.Instances[pending.Instance] = trafficLedgerInstance{LastBatchID: pending.ID, LastDigest: digest, UpdatedAt: time.Now().Unix()}
	ledger.LastInstance = pending.Instance
	ledger.LastBatchID = pending.ID
	ledger.LastDigest = digest
	if err := acc.spool.saveLedger(ledger); err != nil {
		t.Fatal(err)
	}
	return pending
}

func removeSpoolEntryForTest(t *testing.T, acc *TrafficAccounting, instance string, batchID uint64) {
	t.Helper()
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := acc.spool.validate(); err != nil {
		t.Fatal(err)
	}
	if err := acc.spool.removeEntry(instance, batchID); err != nil {
		t.Fatal(err)
	}
}

func TestTrafficAccountingACKLostDBDownRequiresVerificationBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		pending := prepareCommittedUnackedPending(t, acc, db, tracker)
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := acc.Sample(tracker, db, opts); err == nil {
			t.Fatal("Sample ACKed/returned without DB verification while DB is down")
		}
		if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("Sample while DB down cleared pending: %+v ok=%v", p, ok)
		}
		if _, err := acc.Settle(tracker, db); err == nil {
			t.Fatal("Settle tail ACKed/returned without DB verification while DB is down")
		}
		if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("Settle while DB down cleared pending: %+v ok=%v", p, ok)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("reopen db: %v", err)
		}
		db = database.GetDB()
		t.Cleanup(func() {
			if sqlConn, err := db.DB(); err == nil {
				_ = sqlConn.Close()
			}
		})
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		res, err := acc.Sample(tracker, db, opts)
		if err != nil || !res.AlreadyCommitted || !res.ACKed {
			t.Fatalf("Sample after DB reopen = %+v err=%v, want verified ACK exactly once", res, err)
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending still present after verified ACK")
		}
	})
}

func TestTrafficAccountingACKLostWrongTargetRequiresVerificationBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		pending := prepareCommittedUnackedPending(t, acc, db, tracker)
		wrongDB := openSecondEmptyAccountingDB(t)
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		if _, err := acc.Sample(tracker, wrongDB, opts); !errors.Is(err, ErrTrafficTargetMismatch) {
			t.Fatalf("Sample on wrong target err = %v, want ErrTrafficTargetMismatch", err)
		}
		if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("Sample wrong target cleared pending: %+v ok=%v", p, ok)
		}
		if _, err := acc.Settle(tracker, wrongDB); !errors.Is(err, ErrTrafficTargetMismatch) {
			t.Fatalf("Settle wrong target err = %v, want ErrTrafficTargetMismatch", err)
		}
		if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("Settle wrong target cleared pending: %+v ok=%v", p, ok)
		}
		res, err := acc.Sample(tracker, db, opts)
		if err != nil || !res.AlreadyCommitted || !res.ACKed {
			t.Fatalf("Sample after restoring correct target = %+v err=%v", res, err)
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending still present after verified ACK on correct target")
		}
	})
}

func TestTrafficAccountingACKLostRollbackRequiresVerificationBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		pending := prepareCommittedUnackedPending(t, acc, db, tracker)
		digest := trafficBatchDigest(pending)
		if err := db.Where("instance = ?", pending.Instance).Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		if _, err := acc.Sample(tracker, db, opts); err == nil {
			t.Fatal("Sample ACKed without verifying DB checkpoint after snapshot rollback")
		}
		if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("Sample after rollback cleared pending: %+v ok=%v", p, ok)
		}
		if _, err := acc.Settle(tracker, db); err == nil {
			t.Fatal("Settle tail ACKed without verifying DB checkpoint after snapshot rollback")
		}
		if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("Settle after rollback cleared pending: %+v ok=%v", p, ok)
		}
		if err := database.CreateTrafficCheckpoint(db, pending.Instance, pending.ID, digest, time.Now().Unix()); err != nil {
			t.Fatalf("restore committed checkpoint: %v", err)
		}
		res, err := acc.Sample(tracker, db, opts)
		if err != nil || !res.AlreadyCommitted || !res.ACKed {
			t.Fatalf("Sample after restoring snapshot = %+v err=%v", res, err)
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending still present after verified snapshot restore ACK")
		}
	})
}

func TestTrafficAccountingLedgerAnchorAheadRecoveryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "anchor-ahead", Enable: true}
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
		instance := "anchor-instance"
		batch1 := core.TrafficBatch{
			Instance: instance, ID: 8101, SampledAt: 1700000000000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}}},
		}
		entry1 := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 8101, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch1,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch1: %v", err)
		}
		batch2 := core.TrafficBatch{
			Instance: instance, ID: 8102, SampledAt: 1700000001000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 2, Down: 2}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 2, Down: 2}}},
		}
		entry2 := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 8102, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch2,
			PreviousKnown: true, PreviousBatchID: 8101, PreviousDigest: entry1.BatchDigest,
		})
		prevHook := trafficAccountingAfterCommitHook
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return errors.New("simulate crash before ledger update") }
		if _, err := acc.Settle(nil, db); err == nil {
			trafficAccountingAfterCommitHook = prevHook
			t.Fatal("expected crash-after-commit error")
		}
		trafficAccountingAfterCommitHook = prevHook
		// DB has committed 8102 while local ledger still stops at 8101 and the
		// pending file is gone.
		removeSpoolEntryForTest(t, acc, instance, 8102)
		ledger := loadLedgerSnapshot(t, acc)
		if ledger.LastBatchID != 8101 || ledger.LastInstance != instance {
			t.Fatalf("precondition ledger anchor = %+v, want 8101", ledger)
		}
		batch3 := core.TrafficBatch{
			Instance: instance, ID: 8103, SampledAt: 1700000002000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 3, Down: 3}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 3, Down: 3}}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 8103, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch3,
			PreviousKnown: true, PreviousBatchID: 8102, PreviousDigest: entry2.BatchDigest,
		})
		if results, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle after DB-ahead/ledger-behind recovery: %v", err)
		} else if len(results) != 1 || results[0].AlreadyCommitted || !results[0].RemovedEntry {
			t.Fatalf("settle after DB-ahead results = %+v", results)
		}
		usage, _ := database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 6 || u.TotalDown != 6 {
			t.Fatalf("usage after DB-ahead recovery = %+v, want 6/6", u)
		}
		ledger = loadLedgerSnapshot(t, acc)
		if ledger.LastInstance != instance || ledger.LastBatchID != 8103 {
			t.Fatalf("ledger anchor after recovery = %+v, want 8103", ledger)
		}
	})
}

func TestTrafficAccountingLedgerAnchorNoRegressionBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "anchor-noregress", Enable: true}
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
		batch1 := core.TrafficBatch{
			Instance: "old-instance", ID: 8201, SampledAt: 1700000000000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}}},
		}
		entryOld := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "old-instance", BatchID: 8201, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch1,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatal(err)
		}
		batch2 := core.TrafficBatch{
			Instance: "new-instance", ID: 8301, SampledAt: 1700000001000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 2, Down: 2}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 2, Down: 2}}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "new-instance", BatchID: 8301, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch2,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatal(err)
		}
		ledger := loadLedgerSnapshot(t, acc)
		if ledger.LastInstance != "new-instance" || ledger.LastBatchID != 8301 {
			t.Fatalf("anchor before duplicate replay = %+v", ledger)
		}
		// Replaying the older already-committed instance must not regress the
		// global restore-detection anchor.
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "old-instance", BatchID: 8201, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch1,
		})
		results, err := acc.Settle(nil, db)
		if err != nil || len(results) != 1 || !results[0].AlreadyCommitted {
			t.Fatalf("duplicate old replay results=%+v err=%v", results, err)
		}
		ledger = loadLedgerSnapshot(t, acc)
		if ledger.LastInstance != "new-instance" || ledger.LastBatchID != 8301 || ledger.LastDigest == entryOld.BatchDigest {
			t.Fatalf("duplicate replay regressed ledger anchor: %+v", ledger)
		}
	})
}

func TestTrafficAccountingQuarantineBlocksLivePendingRebindAndResetBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		if res, err := acc.Sample(tracker, nil, opts); err != nil || !res.Persisted {
			t.Fatalf("initial unbound sample = %+v err=%v", res, err)
		}
		if _, err := acc.Settle(tracker, db); !errors.Is(err, ErrTrafficTargetMismatch) {
			t.Fatalf("unproven target settle err = %v", err)
		}
		if _, ok := tracker.PendingTrafficBatch(); !ok {
			t.Fatal("quarantine cleared live tracker pending")
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatalf("quarantine count = %d, want 1", quarantineCount(t, acc.spool.quarantineDir))
		}
		if _, err := acc.Sample(tracker, db, opts); err == nil {
			t.Fatal("next Sample rebound live pending to a new target after quarantine")
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("next Sample re-persisted quarantined live pending")
		}
		ledger := loadLedgerSnapshot(t, acc)
		if ledger.Target != "" {
			t.Fatalf("ledger target silently bound after quarantine: %q", ledger.Target)
		}
		resetCalled := false
		if err := acc.RunTrafficResetBoundary(tracker, db, opts, func() error { resetCalled = true; return nil }); !errors.Is(err, ErrTrafficNeedsReconciliation) {
			t.Fatalf("reset boundary after quarantine err = %v, want ErrTrafficNeedsReconciliation", err)
		}
		if resetCalled {
			t.Fatal("reset callback ran after quarantine")
		}
		st, err := acc.ReconciliationStatus()
		if err != nil || !st.Blocked || st.Reason != "target_unproven" || st.QuarantinedFile == "" || st.At == 0 {
			t.Fatalf("reconciliation status = %+v err=%v", st, err)
		}
		if err := acc.ClearTrafficReconciliation("   "); err == nil {
			t.Fatal("ClearTrafficReconciliation accepted empty note")
		}
		if err := acc.ClearTrafficReconciliation("operator inspected quarantine and chose target"); err != nil {
			t.Fatalf("ClearTrafficReconciliation: %v", err)
		}
		if st, err := acc.ReconciliationStatus(); err != nil || st.Blocked {
			t.Fatalf("reconciliation status after clear = %+v err=%v", st, err)
		}
		// The preserved quarantine evidence remains even after explicit clear.
		if quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatal("manual reconciliation clear deleted quarantine evidence")
		}
		res, err := acc.Sample(tracker, db, opts)
		if err != nil || !res.Persisted {
			t.Fatalf("Sample after explicit reconciliation clear = %+v err=%v", res, err)
		}
		results, err := acc.Settle(tracker, db)
		if err != nil || len(results) != 1 || !results[0].ACKed {
			t.Fatalf("Settle after explicit reconciliation clear = %+v err=%v", results, err)
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending not acknowledged after explicit recovery flow")
		}
	})
}

func TestTrafficAccountingCorruptEntryBlocksLivePendingRebindBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		res, err := acc.Sample(tracker, db, opts)
		if err != nil || !res.Persisted {
			t.Fatalf("sample for corrupt fixture = %+v err=%v", res, err)
		}
		path := acc.spool.entryPath(res.Instance, res.BatchID)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		raw[len(raw)/2] ^= 0xff
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := acc.Settle(tracker, db); !errors.Is(err, ErrTrafficEntryCorrupt) {
			t.Fatalf("corrupt settle err = %v", err)
		}
		if _, ok := tracker.PendingTrafficBatch(); !ok {
			t.Fatal("corrupt quarantine cleared live pending")
		}
		if _, err := acc.Sample(tracker, db, opts); err == nil {
			t.Fatal("next Sample re-persisted live pending after corrupt-entry quarantine")
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("corrupt quarantine allowed live pending to be re-persisted")
		}
	})
}

func TestTrafficAccountingSQLiteTargetIdentityRejectsSamePathReplacement(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	db := setupTrafficAccountingDB(t)
	c := model.Client{Name: "same-path", Enable: true}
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
	persistSyntheticEntry(t, acc, trafficSpoolEntry{
		Instance: "replace-instance", BatchID: 9001, EnableTraffic: false, BucketSeconds: 60,
		CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0},
		Batch: core.TrafficBatch{
			Instance: "replace-instance", ID: 9001, SampledAt: 1700000000000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 5, Down: 6}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 5, Down: 6}}},
		},
	})
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	path := config.GetDBPath()
	backupBase := path + ".original"
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(path + suffix); err == nil {
			if err := os.Rename(path+suffix, backupBase+suffix); err != nil {
				t.Fatalf("move original sqlite sidecar: %v", err)
			}
		}
	}
	if err := database.InitDB(path); err != nil {
		t.Fatalf("create replacement db: %v", err)
	}
	replacement := database.GetDB()
	t.Cleanup(func() {
		if sqlConn, err := replacement.DB(); err == nil {
			_ = sqlConn.Close()
		}
	})
	if err := replacement.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
		t.Fatal(err)
	}
	c2 := model.Client{Name: "same-path", Enable: true}
	if err := replacement.Create(&c2).Error; err != nil {
		t.Fatal(err)
	}
	if c2.Id != c.Id {
		t.Fatalf("replacement fixture id = %d, want same id %d", c2.Id, c.Id)
	}
	if err := replacement.Create(&model.ClientUsage{ClientId: c2.Id}).Error; err != nil {
		t.Fatal(err)
	}
	_, err = acc.Settle(nil, replacement)
	if !errors.Is(err, ErrTrafficTargetMismatch) {
		t.Fatalf("same-path replaced target settle err = %v, want ErrTrafficTargetMismatch", err)
	}
	if quarantineCount(t, acc.spool.quarantineDir) != 1 {
		t.Fatalf("same-path replacement quarantine count = %d", quarantineCount(t, acc.spool.quarantineDir))
	}
	usage, _ := database.LoadClientUsage(replacement, []uint{c2.Id})
	if u := usage[c2.Id]; u.TotalUp != 0 || u.TotalDown != 0 {
		t.Fatalf("pending batch was misapplied to same-path replacement db: %+v", u)
	}
	cp, err := database.LoadTrafficCheckpoint(replacement, "replace-instance", false)
	if err != nil || cp.Exists {
		t.Fatalf("same-path replacement gained checkpoint: %+v err=%v", cp, err)
	}
	_ = strings.TrimSpace
}

func TestTrafficAccountingZeroWatermarkCreatedAndRestoreBlockedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		res, err := acc.Sample(tracker, db, opts)
		if err != nil || !res.Persisted {
			t.Fatalf("sample = %+v err=%v", res, err)
		}
		cp, err := database.LoadTrafficCheckpoint(db, res.Instance, false)
		if err != nil {
			t.Fatal(err)
		}
		if !cp.Exists || cp.LastBatchID != 0 || cp.LastDigest != "" || cp.Status != model.TrafficCheckpointActive {
			t.Errorf("first Sample did not establish zero-watermark credential: cp=%+v", cp)
		}
		// Simulate same-file restoration to before the zero-watermark row.
		if cp.Exists {
			if err := db.Where("instance = ?", res.Instance).Delete(&model.TrafficCheckpoint{}).Error; err != nil {
				t.Fatal(err)
			}
		}
		_, err = acc.Settle(tracker, db)
		if err == nil {
			t.Error("Settle accepted pending batch after zero-watermark credential disappeared")
		}
		if _, ok := tracker.PendingTrafficBatch(); !ok {
			t.Error("restored-snapshot refusal cleared live tracker pending")
		}
		if cpAfter, _ := database.LoadTrafficCheckpoint(db, res.Instance, false); cpAfter.Exists {
			t.Errorf("restored snapshot refusal created a new checkpoint: %+v", cpAfter)
		}
	})
}

func TestTrafficAccountingRealVlessACKLostVerificationRecoveryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := iv306aSetupDB(t)
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		echoPort := iv306aStartEcho(t)
		const uuid = "88888888-8888-4888-8888-888888888888"
		client := iv306aCreateVLESSClient(t, db, "acklost", uuid, inbound.Id)
		f := newVlessAccountingFixture(t, db, inbound, inboundPort, echoPort, map[string]uint64{"acklost": uint64(client.Id)})
		conn := f.open(uuid)
		conn.exchange(t, "a1")
		iv306aWaitSession(t, f.server, "acklost", uint64(client.Id))
		waitTrackerUserBytes(t, f.tracker, "acklost", 3, 4)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		res, err := acc.Sample(f.tracker, db, opts)
		if err != nil || !res.Persisted {
			t.Fatalf("sample = %+v err=%v", res, err)
		}
		pending, ok := f.tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("missing pending batch")
		}
		digest := trafficBatchDigest(pending)
		prevHook := trafficAccountingBeforeACKHook
		trafficAccountingBeforeACKHook = func(*trafficSpoolEntry) error {
			return errors.New("simulate ACK lost after local ledger/spool removal")
		}
		if _, err := acc.Settle(f.tracker, db); err == nil {
			trafficAccountingBeforeACKHook = prevHook
			t.Fatal("expected before-ACK fault")
		}
		trafficAccountingBeforeACKHook = prevHook
		requireUsage(t, db, client.Id, 3, 4, "committed before ACK loss")
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry remained after commit/ledger/remove")
		}
		if p, ok := f.tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("pending after ACK loss = %+v ok=%v", p, ok)
		}
		// DB down: refuse ACK and keep pending.
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := acc.Sample(f.tracker, db, opts); err == nil {
			t.Fatal("Sample ACKed unverified pending while DB down")
		}
		if _, err := acc.Settle(f.tracker, db); err == nil {
			t.Fatal("Settle ACKed unverified pending while DB down")
		}
		if p, ok := f.tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("pending cleared while DB down: %+v ok=%v", p, ok)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("reopen DB: %v", err)
		}
		db = database.GetDB()
		t.Cleanup(func() {
			if sqlConn, err := db.DB(); err == nil {
				_ = sqlConn.Close()
			}
		})
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		// Restored older snapshot (checkpoint missing): refuse ACK, keep pending.
		if err := db.Where("instance = ?", pending.Instance).Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := acc.Sample(f.tracker, db, opts); err == nil {
			t.Fatal("Sample ACKed pending after snapshot rollback")
		}
		if _, err := acc.Settle(f.tracker, db); err == nil {
			t.Fatal("Settle ACKed pending after snapshot rollback")
		}
		if p, ok := f.tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("pending cleared after rollback refusal: %+v ok=%v", p, ok)
		}
		if err := database.CreateTrafficCheckpoint(db, pending.Instance, pending.ID, digest, time.Now().Unix()); err != nil {
			t.Fatalf("restore committed checkpoint: %v", err)
		}
		// Correct target/snapshot restored: verified ACK once; no double bill.
		res, err = acc.Sample(f.tracker, db, opts)
		if err != nil || !res.AlreadyCommitted || !res.ACKed {
			t.Fatalf("Sample after restore = %+v err=%v", res, err)
		}
		if _, ok := f.tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending still present after verified ACK")
		}
		requireUsage(t, db, client.Id, 3, 4, "verified ACK must not double bill")
		conn.exchange(t, "a2")
		waitTrackerUserBytes(t, f.tracker, "acklost", 6, 8)
		if _, err := acc.Sample(f.tracker, db, opts); err != nil {
			t.Fatalf("sample next batch: %v", err)
		}
		if _, err := acc.Settle(f.tracker, db); err != nil {
			t.Fatalf("settle next batch: %v", err)
		}
		requireUsage(t, db, client.Id, 6, 8, "next batch after recovered ACK")
	})
}
