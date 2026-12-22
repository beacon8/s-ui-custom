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

	"gorm.io/gorm"
)

func setupTrafficAccountingDB(t *testing.T) *gorm.DB {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	if !db.Migrator().HasTable(&model.TrafficCheckpoint{}) {
		t.Fatal("production InitDB schema is missing traffic_checkpoints")
	}
	var tableCount int64
	if db.Dialector.Name() == "postgres" {
		if err := db.Raw(`SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&tableCount).Error; err != nil {
			t.Fatal(err)
		}
	} else {
		if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tableCount).Error; err != nil {
			t.Fatal(err)
		}
	}
	if tableCount != 22 {
		t.Fatalf("production InitDB schema tables = %d, want 22", tableCount)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func trafficSpoolTestDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "accounting-spool")
}

func newMinimalTracker(t *testing.T) *core.SessionTracker {
	t.Helper()
	c := core.NewCore()
	if err := c.Start([]byte(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`)); err != nil {
		t.Fatalf("start minimal core: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	box := c.GetInstance()
	if box == nil || box.SessionTracker() == nil {
		t.Fatal("minimal core has no session tracker")
	}
	return box.SessionTracker()
}

// persistSyntheticEntry writes an immutable spool entry through the real spool
// writer (checksum, permissions, queue limits, fsync) so tests can drive
// settlement without manufacturing network traffic for every case.
func bindTrafficTargetForTest(t *testing.T, acc *TrafficAccounting, db *gorm.DB) {
	t.Helper()
	target, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		t.Fatalf("target identity: %v", err)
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
	if ledger.Target == "" {
		ledger.Target = target
		if err := acc.spool.saveLedger(ledger); err != nil {
			t.Fatal(err)
		}
	} else if ledger.Target != target {
		t.Fatalf("ledger target mismatch: have %q want %q", ledger.Target, target)
	}
}

func persistSyntheticEntry(t *testing.T, acc *TrafficAccounting, entry trafficSpoolEntry) *trafficSpoolEntry {
	t.Helper()
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatalf("lock spool: %v", err)
	}
	defer release()
	if err := acc.spool.validate(); err != nil {
		t.Fatalf("validate spool: %v", err)
	}
	ledger, err := acc.spool.loadLedger()
	if err != nil {
		t.Fatalf("load ledger: %v", err)
	}
	if entry.Instance == "" {
		entry.Instance = entry.Batch.Instance
	}
	if entry.BatchID == 0 {
		entry.BatchID = entry.Batch.ID
	}
	entry.Batch.Instance = entry.Instance
	entry.Batch.ID = entry.BatchID
	entry.Batch = normalizeTrafficBatch(entry.Batch)
	entry.BatchDigest = trafficBatchDigest(entry.Batch)
	if entry.BatchDigest == "" {
		t.Fatal("empty synthetic digest")
	}
	if entry.Target == "" {
		entry.Target = ledger.Target
	}
	if entry.BucketSeconds == 0 {
		entry.BucketSeconds = 60
	}
	if entry.PersistedAt == 0 {
		entry.PersistedAt = 1700000000
	}
	entry.Version = trafficSpoolVersion
	entry.InstallationID = acc.spool.installationID
	if err := acc.spool.writeEntry(&entry, ledger); err != nil {
		t.Fatalf("write synthetic entry: %v", err)
	}
	return &entry
}

func spoolEntryCount(t *testing.T, acc *TrafficAccounting) int {
	t.Helper()
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	entries, err := acc.spool.loadEntries()
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func quarantineCount(t *testing.T, death string) int {
	t.Helper()
	items, err := os.ReadDir(death)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	count := 0
	for _, item := range items {
		if strings.HasSuffix(item.Name(), ".quarantine") {
			count++
		}
	}
	return count
}

func TestTrafficAccountingDurableReplayFailureAndACKLossBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c1 := model.Client{Name: "alice", Enable: true}
		c2 := model.Client{Name: "bob", Enable: true}
		if err := db.Create(&c1).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&c2).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c1.Id}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c2.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		prevAfterApply, prevAfterCommit := trafficAccountingAfterApplyHook, trafficAccountingAfterCommitHook
		t.Cleanup(func() {
			trafficAccountingAfterApplyHook = prevAfterApply
			trafficAccountingAfterCommitHook = prevAfterCommit
		})

		instance := "replay-instance"
		const sampledAt = int64(1700000000123)
		const baseSec = int64(1700000000)
		const bucket = int64(60)
		bucketStart := baseSec - baseSec%bucket
		batch1 := core.TrafficBatch{
			Instance:  instance,
			ID:        1001,
			SampledAt: sampledAt,
			Inbound:   []core.TagTraffic{{Tag: "in", Up: 4, Down: 5}},
			Outbound:  []core.TagTraffic{{Tag: "direct", Up: 4, Down: 5}},
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(c1.Id), Name: "alice", Up: 10, Down: 20},
				{ClientID: uint64(c2.Id), Name: "bob", Up: 3, Down: 4},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(c1.Id), Name: "alice", Up: 10, Down: 20},
				{ClientID: uint64(c2.Id), Name: "bob", Up: 3, Down: 4},
			}},
			Unmanaged: []core.TagTraffic{{Tag: "alice", Up: 7, Down: 8}, {Tag: "guest", Up: 1, Down: 2}},
		}
		entry1 := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance:      instance,
			BatchID:       1001,
			EnableTraffic: true,
			BucketSeconds: bucket,
			CyclesKnown:   true,
			Batch:         batch1,
		})
		if got := spoolEntryCount(t, acc); got != 1 {
			t.Fatalf("pending entries after persist = %d, want 1", got)
		}
		if info, err := os.Stat(acc.spool.pendingDir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("pending dir mode/permissions: info=%v err=%v", info, err)
		}
		entryFiles, err := os.ReadDir(acc.spool.pendingDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entryFiles) != 1 {
			t.Fatalf("pending files = %d", len(entryFiles))
		}
		if info, err := entryFiles[0].Info(); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("entry file mode/permissions: info=%v err=%v", info, err)
		}

		results, err := acc.Settle(nil, db)
		if err != nil {
			t.Fatalf("settle batch1: %v", err)
		}
		if len(results) != 1 || results[0].AlreadyCommitted || !results[0].RemovedEntry || results[0].ACKed {
			t.Fatalf("batch1 results = %+v", results)
		}
		if results[0].Usage.AssignedUp != 13 || results[0].Usage.AssignedDown != 24 {
			t.Fatalf("batch1 usage result = %+v", results[0].Usage)
		}
		if results[0].HistoryBucket != bucketStart || results[0].HistoryRows != 12 {
			t.Fatalf("batch1 history = bucket %d rows %d, want %d/12", results[0].HistoryBucket, results[0].HistoryRows, bucketStart)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("batch1 entry still pending after settle")
		}
		usage, _ := database.LoadClientUsage(db, []uint{c1.Id, c2.Id})
		if u := usage[c1.Id]; u.TotalUp != 10 || u.TotalDown != 20 || u.OnlineAt != baseSec || u.BaseUp != 0 || u.Cycle != 0 {
			t.Fatalf("batch1 alice usage = %+v", u)
		}
		if u := usage[c2.Id]; u.TotalUp != 3 || u.TotalDown != 4 || u.OnlineAt != baseSec {
			t.Fatalf("batch1 bob usage = %+v", u)
		}
		// History uses the first sampled time bucket (not replay wall clock),
		// attributes managed clients to their stable id, and keeps unmanaged
		// display labels separate without billing the same-name client.
		var stats []model.Stats
		if err := db.Where("date_time = ?", bucketStart).Order("resource ASC, tag ASC, direction ASC").Find(&stats).Error; err != nil {
			t.Fatal(err)
		}
		if len(stats) != 12 {
			t.Fatalf("history rows at first-sampled bucket = %d (%+v), want 12", len(stats), stats)
		}
		wantStats := map[string]int64{
			"inbound/in/up": 4, "inbound/in/down": 5,
			"outbound/direct/up": 4, "outbound/direct/down": 5,
			"client/" + statsClientTag(uint64(c1.Id)) + "/up": 10, "client/" + statsClientTag(uint64(c1.Id)) + "/down": 20,
			"client/" + statsClientTag(uint64(c2.Id)) + "/up": 3, "client/" + statsClientTag(uint64(c2.Id)) + "/down": 4,
			"user/alice/up": 7, "user/alice/down": 8,
			"user/guest/up": 1, "user/guest/down": 2,
		}
		gotStats := make(map[string]int64, len(stats))
		for _, row := range stats {
			dir := "up"
			if !row.Direction {
				dir = "down"
			}
			gotStats[row.Resource+"/"+row.Tag+"/"+dir] = row.Traffic
		}
		for key, want := range wantStats {
			if got := gotStats[key]; got != want {
				t.Fatalf("history %s = %d, want %d (all=%v)", key, got, want, gotStats)
			}
		}
		var cpRows []model.TrafficCheckpoint
		if err := db.Find(&cpRows).Error; err != nil {
			t.Fatal(err)
		}
		if len(cpRows) != 1 || cpRows[0].Instance != instance || cpRows[0].LastBatchID != 1001 || cpRows[0].LastDigest != entry1.BatchDigest || cpRows[0].Status != model.TrafficCheckpointActive {
			t.Fatalf("checkpoint after batch1 = %+v", cpRows)
		}
		// One row per instance despite many batches later.
		walBefore := int64(0)
		if db.Dialector.Name() == "sqlite" {
			if info, err := os.Stat(config.GetDBPath() + "-wal"); err == nil {
				walBefore = info.Size()
			}
		}

		// ---- failure before commit: nothing applied, spool entry retained
		batch2 := batch1
		batch2.ID = 1002
		batch2.SampledAt = sampledAt + 1000
		batch2.Users = []core.UserTrafficDelta{{ClientID: uint64(c1.Id), Name: "alice", Up: 5, Down: 6}}
		batch2.UserSources = &core.TrafficBatchUserSources{Confirmed: batch2.Users}
		batch2.Inbound = nil
		batch2.Outbound = nil
		batch2.Unmanaged = nil
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1002, EnableTraffic: true, BucketSeconds: bucket,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c1.Id): 0}, Batch: batch2,
		})
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return errors.New("injected pre-commit failure") }
		if _, err := acc.Settle(nil, db); err == nil || !strings.Contains(err.Error(), "injected pre-commit failure") {
			t.Fatalf("pre-commit failure err = %v", err)
		}
		trafficAccountingAfterApplyHook = nil
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("failed batch cleared spool entry before commit")
		}
		usage, _ = database.LoadClientUsage(db, []uint{c1.Id})
		if u := usage[c1.Id]; u.TotalUp != 10 || u.TotalDown != 20 {
			t.Fatalf("failed pre-commit batch changed usage: %+v", u)
		}
		cpRows = nil
		_ = db.Find(&cpRows).Error
		if len(cpRows) != 1 || cpRows[0].LastBatchID != 1001 {
			t.Fatalf("failed pre-commit batch changed checkpoint: %+v", cpRows)
		}
		// Replay after DB recovery.
		results, err = acc.Settle(nil, db)
		if err != nil {
			t.Fatalf("replay batch2: %v", err)
		}
		if len(results) != 1 || results[0].AlreadyCommitted || !results[0].RemovedEntry {
			t.Fatalf("batch2 replay result = %+v", results)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c1.Id})
		if u := usage[c1.Id]; u.TotalUp != 15 || u.TotalDown != 26 {
			t.Fatalf("batch2 usage after replay = %+v, want 15/26", u)
		}

		// ---- failure after commit (commit response lost / crash): retry proves
		// already committed from checkpoint ID+digest and never double-bills.
		batch3 := batch2
		batch3.ID = 1003
		batch3.SampledAt = sampledAt + 2000
		batch3.Users = []core.UserTrafficDelta{{ClientID: uint64(c2.Id), Name: "bob", Up: 7, Down: 9}}
		batch3.UserSources = &core.TrafficBatchUserSources{Confirmed: batch3.Users}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1003, EnableTraffic: true, BucketSeconds: 3600,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c2.Id): 0}, Batch: batch3,
		})
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return errors.New("commit ack lost after commit") }
		if _, err := acc.Settle(nil, db); err == nil || !strings.Contains(err.Error(), "commit ack lost") {
			t.Fatalf("after-commit hook err = %v", err)
		}
		trafficAccountingAfterCommitHook = nil
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("spool entry lost after commit-but-before-finish failure")
		}
		usage, _ = database.LoadClientUsage(db, []uint{c2.Id})
		if u := usage[c2.Id]; u.TotalUp != 10 || u.TotalDown != 13 {
			t.Fatalf("batch3 committed usage = %+v, want 10/13", u)
		}
		cpRows = nil
		_ = db.Find(&cpRows).Error
		if len(cpRows) != 1 || cpRows[0].LastBatchID != 1003 {
			t.Fatalf("checkpoint after batch3 commit = %+v", cpRows)
		}
		results, err = acc.Settle(nil, db)
		if err != nil {
			t.Fatalf("retry after commit loss: %v", err)
		}
		if len(results) != 1 || !results[0].AlreadyCommitted || !results[0].RemovedEntry {
			t.Fatalf("already-committed retry result = %+v", results)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c2.Id})
		if u := usage[c2.Id]; u.TotalUp != 10 || u.TotalDown != 13 {
			t.Fatalf("already-committed replay double billed: %+v", u)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry not removed after already-committed proof")
		}

		// ---- duplicate replay of the last committed batch is a proved no-op.
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1003, EnableTraffic: true, BucketSeconds: 3600,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c2.Id): 0}, Batch: batch3,
		})
		results, err = acc.Settle(nil, db)
		if err != nil || len(results) != 1 || !results[0].AlreadyCommitted {
			t.Fatalf("duplicate last-batch replay = %+v err=%v", results, err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c2.Id})
		if u := usage[c2.Id]; u.TotalUp != 10 || u.TotalDown != 13 {
			t.Fatalf("duplicate replay changed usage: %+v", u)
		}

		// ---- same ID different content is quarantined, never overwritten/applied.
		conflictBatch := batch3
		conflictBatch.SampledAt = sampledAt + 9000
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1003, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, Batch: conflictBatch,
		})
		_, err = acc.Settle(nil, db)
		var qerr *TrafficQuarantineError
		if !errors.As(err, &qerr) || !errors.Is(err, ErrTrafficBatchConflict) {
			t.Fatalf("same id different digest err = %v", err)
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatalf("quarantine count = %d, want 1", quarantineCount(t, acc.spool.quarantineDir))
		}
		if st, err := acc.ReconciliationStatus(); err != nil || !st.Blocked || st.Reason != "same_id_digest_conflict" {
			t.Fatalf("reconciliation status after conflict = %+v err=%v", st, err)
		}
		if err := acc.ClearTrafficReconciliation("reviewed same-id conflict fixture"); err != nil {
			t.Fatalf("clear reconciliation after conflict: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c2.Id})
		if u := usage[c2.Id]; u.TotalUp != 10 || u.TotalDown != 13 {
			t.Fatalf("same-id conflict changed usage: %+v", u)
		}

		// ---- gap (skip 1004, send 1005) is quarantined with order evidence.
		gapBatch := batch3
		gapBatch.ID = 1005
		gapBatch.SampledAt = sampledAt + 10000
		gapBatch.Users = []core.UserTrafficDelta{{ClientID: uint64(c1.Id), Name: "alice", Up: 1, Down: 1}}
		gapBatch.UserSources = &core.TrafficBatchUserSources{Confirmed: gapBatch.Users}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1005, EnableTraffic: true, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c1.Id): 0}, Batch: gapBatch,
		})
		_, err = acc.Settle(nil, db)
		if !errors.As(err, &qerr) || !errors.Is(err, ErrTrafficBatchOrder) {
			t.Fatalf("gap batch err = %v", err)
		}
		if err := acc.ClearTrafficReconciliation("reviewed gap fixture"); err != nil {
			t.Fatalf("clear reconciliation after gap: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c1.Id})
		if u := usage[c1.Id]; u.TotalUp != 15 || u.TotalDown != 26 {
			t.Fatalf("gap batch was applied: %+v", u)
		}

		// ---- empty batch advances the sequence and checkpoint with no usage/history.
		emptyBatch := core.TrafficBatch{Instance: instance, ID: 1004, SampledAt: sampledAt + 11000}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1004, EnableTraffic: true, BucketSeconds: 60,
			CyclesKnown: true, Batch: emptyBatch,
		})
		var historyBefore int64
		_ = db.Model(&model.Stats{}).Count(&historyBefore).Error
		results, err = acc.Settle(nil, db)
		if err != nil || len(results) != 1 || results[0].AlreadyCommitted || results[0].HistoryRows != 0 {
			t.Fatalf("empty batch settle = %+v err=%v", results, err)
		}
		cpRows = nil
		_ = db.Find(&cpRows).Error
		if len(cpRows) != 1 || cpRows[0].LastBatchID != 1004 || cpRows[0].LastDigest != results[0].BatchDigest {
			t.Fatalf("empty batch checkpoint = %+v", cpRows)
		}
		var historyAfter int64
		_ = db.Model(&model.Stats{}).Count(&historyAfter).Error
		if historyAfter != historyBefore {
			t.Fatalf("empty batch changed history rows %d -> %d", historyBefore, historyAfter)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("empty batch entry not removed")
		}

		// ---- stale/late replay older than the last confirmed batch is
		// quarantined and cannot resurrect old watermarks.
		lateBatch := batch3
		lateBatch.ID = 1002
		lateBatch.SampledAt = sampledAt + 12000
		lateBatch.Users = []core.UserTrafficDelta{{ClientID: uint64(c1.Id), Name: "alice", Up: 99, Down: 99}}
		lateBatch.UserSources = &core.TrafficBatchUserSources{Confirmed: lateBatch.Users}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1002, EnableTraffic: true, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c1.Id): 0}, Batch: lateBatch,
		})
		_, err = acc.Settle(nil, db)
		if !errors.As(err, &qerr) || !errors.Is(err, ErrTrafficBatchOrder) || !strings.Contains(err.Error(), "batch_late_replay") {
			t.Fatalf("late replay err = %v", err)
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 3 {
			t.Fatalf("quarantine count after late replay = %d, want 3", quarantineCount(t, acc.spool.quarantineDir))
		}
		if err := acc.ClearTrafficReconciliation("reviewed late replay fixture"); err != nil {
			t.Fatalf("clear reconciliation after late replay: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c1.Id})
		if u := usage[c1.Id]; u.TotalUp != 15 || u.TotalDown != 26 {
			t.Fatalf("late replay changed usage: %+v", u)
		}
		cpRows = nil
		_ = db.Find(&cpRows).Error
		if len(cpRows) != 1 || cpRows[0].LastBatchID != 1004 {
			t.Fatalf("late replay moved checkpoint: %+v", cpRows)
		}
		// ---- uncertain commit (commit error): spool retained, no ACK/removal,
		// retry applies once after DB recovers.
		commitErrBatch := batch3
		commitErrBatch.ID = 1005
		commitErrBatch.SampledAt = sampledAt + 13000
		commitErrBatch.Users = []core.UserTrafficDelta{{ClientID: uint64(c1.Id), Name: "alice", Up: 2, Down: 3}}
		commitErrBatch.UserSources = &core.TrafficBatchUserSources{Confirmed: commitErrBatch.Users}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 1005, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c1.Id): 0}, Batch: commitErrBatch,
		})
		prevBeforeCommit := trafficAccountingBeforeCommitHook
		trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error {
			return tx.Rollback().Error
		}
		_, err = acc.Settle(nil, db)
		trafficAccountingBeforeCommitHook = prevBeforeCommit
		if !errors.Is(err, ErrTrafficCommitUncertain) {
			t.Fatalf("commit error err = %v, want ErrTrafficCommitUncertain", err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("commit error removed spool entry")
		}
		usage, _ = database.LoadClientUsage(db, []uint{c1.Id})
		if u := usage[c1.Id]; u.TotalUp != 15 || u.TotalDown != 26 {
			t.Fatalf("commit error changed usage: %+v", u)
		}
		cpRows = nil
		_ = db.Find(&cpRows).Error
		if len(cpRows) != 1 || cpRows[0].LastBatchID != 1004 {
			t.Fatalf("commit error changed checkpoint: %+v", cpRows)
		}
		results, err = acc.Settle(nil, db)
		if err != nil || len(results) != 1 || results[0].AlreadyCommitted || !results[0].RemovedEntry {
			t.Fatalf("retry after commit error = %+v err=%v", results, err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c1.Id})
		if u := usage[c1.Id]; u.TotalUp != 17 || u.TotalDown != 29 {
			t.Fatalf("usage after commit-error retry = %+v, want 17/29", u)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry left after commit-error retry")
		}

		if db.Dialector.Name() == "sqlite" {
			if info, err := os.Stat(config.GetDBPath() + "-wal"); err == nil && info.Size() < walBefore {
				t.Fatalf("unexpected WAL shrinkage: %d -> %d", walBefore, info.Size())
			}
		}
	})
}

func TestTrafficAccountingSpoolUnsafeLimitsAndCorruption(t *testing.T) {
	// Directory permissions/type are strict: 0755 is rejected, not chmodded.
	unsafe := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(unsafe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafe, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewTrafficAccounting(unsafe); !errors.Is(err, ErrTrafficSpoolUnsafe) {
		t.Fatalf("0755 spool dir err = %v, want ErrTrafficSpoolUnsafe", err)
	}
	symlink := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := NewTrafficAccounting(symlink); !errors.Is(err, ErrTrafficSpoolUnsafe) {
		t.Fatalf("symlink spool dir err = %v", err)
	}

	dir := trafficSpoolTestDir(t)
	acc, err := NewTrafficAccounting(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTrafficAccounting(dir); err != nil {
		t.Fatalf("second sequential open of unused spool: %v", err)
	}
	// Concurrent lock is refused.
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := acc.Sample(newMinimalTracker(t), nil, TrafficAccountingSampleOptions{}); !errors.Is(err, ErrTrafficSpoolLocked) {
		release()
		t.Fatalf("sample while locked err = %v, want ErrTrafficSpoolLocked", err)
	}
	release()

	// Queue entry limit: 8 entries accepted, 9th refused with ErrTrafficSpoolFull.
	for i := 0; i < TrafficAccountingMaxPendingEntries; i++ {
		id := uint64(3000 + i)
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "fill-instance", BatchID: id, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, PreviousKnown: true, PreviousBatchID: id - 1, PreviousDigest: strings.Repeat("a", 64),
			Batch: core.TrafficBatch{Instance: "fill-instance", ID: id, SampledAt: 1700000000000 + int64(i)},
		})
	}
	// Force a clean lookup by round-tripping one entry with a wrong previous digest
	// fixture? Instead create a distinct entry through the raw writer to hit the
	// queue cap without mutating existing entries.
	extra := &trafficSpoolEntry{
		Version: trafficSpoolVersion, InstallationID: acc.spool.installationID, Instance: "full-instance",
		BatchID: 9999, Target: "", EnableTraffic: false, BucketSeconds: 60, CyclesKnown: true,
		Batch: core.TrafficBatch{Instance: "full-instance", ID: 9999, SampledAt: 1700000000000},
	}
	extra.BatchDigest = trafficBatchDigest(extra.Batch)
	releaseQueue, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	queueLedger, err := acc.spool.loadLedger()
	if err != nil {
		releaseQueue()
		t.Fatal(err)
	}
	queueErr := acc.spool.writeEntry(extra, queueLedger)
	releaseQueue()
	if !errors.Is(queueErr, ErrTrafficSpoolFull) {
		t.Fatalf("queue entry cap err = %v, want ErrTrafficSpoolFull", queueErr)
	}
	if err := acc.spool.checkQueueCapacity(TrafficAccountingMaxPendingBytes + 1); !errors.Is(err, ErrTrafficSpoolFull) {
		t.Fatalf("queue byte cap err = %v, want ErrTrafficSpoolFull", err)
	}

	// A spool directory that became unsafe refuses before consuming tracker
	// counters (no ReadTrafficBatch, no ACK, no DB write).
	refusalDir := trafficSpoolTestDir(t)
	refusal, err := NewTrafficAccounting(refusalDir)
	if err != nil {
		t.Fatal(err)
	}
	refusalTracker := newMinimalTracker(t)
	if err := os.Chmod(refusal.spool.pendingDir, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := refusal.Sample(refusalTracker, nil, TrafficAccountingSampleOptions{}); !errors.Is(err, ErrTrafficSpoolUnsafe) {
		t.Fatalf("unsafe pending dir Sample err = %v", err)
	}
	if refusalTracker.TrafficBatchMode() {
		t.Fatal("Sample switched tracker into batch mode despite refusing unsafe spool")
	}
	if err := os.Chmod(refusal.spool.pendingDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Corrupt one entry on disk: quarantined and refused, never applied.
	cleanDir := trafficSpoolTestDir(t)
	clean, err := NewTrafficAccounting(cleanDir)
	if err != nil {
		t.Fatal(err)
	}
	entry := persistSyntheticEntry(t, clean, trafficSpoolEntry{
		Instance: "corrupt-instance", BatchID: 4001, EnableTraffic: true, BucketSeconds: 60,
		CyclesKnown: true, Batch: core.TrafficBatch{Instance: "corrupt-instance", ID: 4001, SampledAt: 1700000000000},
	})
	path := clean.spool.entryPath(entry.Instance, entry.BatchID)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	db := setupTrafficAccountingDB(t)
	if _, err := clean.Settle(nil, db); !errors.Is(err, ErrTrafficEntryCorrupt) {
		t.Fatalf("corrupt entry err = %v, want ErrTrafficEntryCorrupt", err)
	}
	if quarantineCount(t, clean.spool.quarantineDir) != 1 {
		t.Fatalf("corrupt entry not quarantined: count=%d", quarantineCount(t, clean.spool.quarantineDir))
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt entry remained in pending: %v", err)
	}
	cp, err := database.LoadTrafficCheckpoint(db, "corrupt-instance", false)
	if err != nil || cp.Exists {
		t.Fatalf("corrupt entry created checkpoint: %+v err=%v", cp, err)
	}
}

func TestTrafficAccountingTargetBoundaryRetireAndRestoreBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "targeted", Enable: true}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 1, TotalDown: 2}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		instance := "target-instance"
		batch1 := core.TrafficBatch{
			Instance: instance, ID: 2001, SampledAt: 1700000000000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 3, Down: 4}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 3, Down: 4}}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 2001, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: batch1,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch1: %v", err)
		}
		ledger, err := acc.spool.loadLedger()
		if err != nil {
			t.Fatal(err)
		}
		if ledger.Target == "" || !strings.HasPrefix(ledger.Target, "sqlite:") && !strings.HasPrefix(ledger.Target, "postgres:") {
			t.Fatalf("ledger target not bound: %q", ledger.Target)
		}

		// ---- different target database: pending entry quarantined, new DB untouched
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		otherDB, err := openIsolatedSQLiteAccountingDB(t)
		if err != nil {
			t.Fatal(err)
		}
		otherClient := model.Client{Name: "targeted", Enable: true}
		if err := otherDB.Create(&otherClient).Error; err != nil {
			t.Fatal(err)
		}
		if err := otherDB.Create(&model.ClientUsage{ClientId: otherClient.Id}).Error; err != nil {
			t.Fatal(err)
		}
		// Reuse the same spool directory/ledger (bound to db) but settle against otherDB.
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 2002, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0},
			Batch: core.TrafficBatch{
				Instance: instance, ID: 2002, SampledAt: 1700000001000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 9, Down: 9}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 9, Down: 9}}},
			},
		})
		_, err = acc.Settle(nil, otherDB)
		if !errors.Is(err, ErrTrafficTargetMismatch) {
			t.Fatalf("target mismatch err = %v", err)
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatalf("target mismatch not quarantined")
		}
		if st, err := acc.ReconciliationStatus(); err != nil || !st.Blocked || st.Reason != "target_mismatch" {
			t.Fatalf("reconciliation status after target mismatch = %+v err=%v", st, err)
		}
		if err := acc.ClearTrafficReconciliation("reviewed target mismatch fixture"); err != nil {
			t.Fatalf("clear reconciliation after target mismatch: %v", err)
		}
		otherUsage, _ := database.LoadClientUsage(otherDB, []uint{otherClient.Id})
		if u := otherUsage[otherClient.Id]; u.TotalUp != 0 || u.TotalDown != 0 {
			t.Fatalf("pending entry was blindly applied to new target db: %+v", u)
		}
		otherCP, err := database.LoadTrafficCheckpoint(otherDB, instance, false)
		if err != nil || otherCP.Exists {
			t.Fatalf("target mismatch touched new db checkpoint: %+v err=%v", otherCP, err)
		}
		// Original DB still has only batch1.
		usage, _ := database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 4 || u.TotalDown != 6 {
			t.Fatalf("original db changed by target mismatch: %+v", u)
		}

		// ---- retirement boundary: retired instance refuses new increments.
		if ok, err := database.RetireTrafficCheckpoint(db, instance, time.Now().Unix()); err != nil || !ok {
			t.Fatalf("retire instance ok=%v err=%v", ok, err)
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 2002, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0},
			Batch: core.TrafficBatch{
				Instance: instance, ID: 2002, SampledAt: 1700000001000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 9, Down: 9}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 9, Down: 9}}},
			},
		})
		_, err = acc.Settle(nil, db)
		if !errors.Is(err, ErrTrafficInstanceRetired) {
			t.Fatalf("retired replay err = %v", err)
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 2 {
			t.Fatalf("retired entry not quarantined: %d", quarantineCount(t, acc.spool.quarantineDir))
		}
		usage, _ = database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 4 || u.TotalDown != 6 {
			t.Fatalf("retired replay changed usage: %+v", u)
		}

		// ---- restored older snapshot/mismatching checkpoint: quarantined.
		acc2, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		db2 := setupIsolatedSQLiteAccountingDBForRestore(t)
		c2 := model.Client{Name: "restored", Enable: true}
		if err := db2.Create(&c2).Error; err != nil {
			t.Fatal(err)
		}
		if err := db2.Create(&model.ClientUsage{ClientId: c2.Id}).Error; err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc2, db2)
		inst2 := "restore-instance"
		persistSyntheticEntry(t, acc2, trafficSpoolEntry{
			Instance: inst2, BatchID: 5001, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c2.Id): 0},
			Batch: core.TrafficBatch{
				Instance: inst2, ID: 5001, SampledAt: 1700000000000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c2.Id), Name: "restored", Up: 5, Down: 6}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c2.Id), Name: "restored", Up: 5, Down: 6}}},
			},
		})
		if _, err := acc2.Settle(nil, db2); err != nil {
			t.Fatalf("restore fixture batch1: %v", err)
		}
		// Simulate restoring a pre-batch snapshot: roll usage back and remove
		// the checkpoint row while the durable ledger still knows batch 5001.
		if err := db2.Model(&model.ClientUsage{}).Where("client_id = ?", c2.Id).Updates(map[string]any{
			"total_up": 0, "total_down": 0, "base_up": 0, "base_down": 0, "online_at": 0, "cycle": 0,
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db2.Where("instance = ?", inst2).Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		// Early detection at Sample too (ledger anchor ahead of checkpoint).
		tracker := newMinimalTracker(t)
		if _, err := acc2.Sample(tracker, db2, TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}); !errors.Is(err, ErrTrafficRestoredSnapshot) {
			t.Fatalf("sample after restored snapshot err = %v", err)
		}
		if spoolEntryCount(t, acc2) != 0 {
			t.Fatal("sample after restored snapshot persisted a new entry")
		}
		persistSyntheticEntry(t, acc2, trafficSpoolEntry{
			Instance: inst2, BatchID: 5002, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c2.Id): 0},
			Batch: core.TrafficBatch{
				Instance: inst2, ID: 5002, SampledAt: 1700000001000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c2.Id), Name: "restored", Up: 7, Down: 8}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c2.Id), Name: "restored", Up: 7, Down: 8}}},
			},
		})
		_, err = acc2.Settle(nil, db2)
		if !errors.Is(err, ErrTrafficRestoredSnapshot) {
			t.Fatalf("restored snapshot settle err = %v", err)
		}
		if quarantineCount(t, acc2.spool.quarantineDir) != 1 {
			t.Fatal("restored snapshot entry not quarantined")
		}
		usage2, _ := database.LoadClientUsage(db2, []uint{c2.Id})
		if u := usage2[c2.Id]; u.TotalUp != 0 || u.TotalDown != 0 {
			t.Fatalf("restored snapshot entry was applied: %+v", u)
		}
		if err := acc2.ClearTrafficReconciliation("reviewed restored snapshot fixture"); err != nil {
			t.Fatalf("clear reconciliation after restored snapshot: %v", err)
		}

		// ---- entry sampled before the installation ever proved a target cannot
		// prove ownership and is quarantined rather than blindly applied.
		accFresh, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		persistSyntheticEntry(t, accFresh, trafficSpoolEntry{
			Instance: "unproven-instance", BatchID: 1, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0},
			Batch: core.TrafficBatch{
				Instance: "unproven-instance", ID: 1, SampledAt: 1700000000000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 50, Down: 60}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "targeted", Up: 50, Down: 60}}},
			},
		})
		_, err = accFresh.Settle(nil, db)
		if !errors.Is(err, ErrTrafficTargetMismatch) || !strings.Contains(err.Error(), "target_unproven") {
			t.Fatalf("unproven target err = %v", err)
		}
		if quarantineCount(t, accFresh.spool.quarantineDir) != 1 {
			t.Fatal("unproven target entry not quarantined")
		}
		usage, _ = database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 4 || u.TotalDown != 6 {
			t.Fatalf("unproven target entry modified database: %+v", u)
		}
		cpUnproven, err := database.LoadTrafficCheckpoint(db, "unproven-instance", false)
		if err != nil || cpUnproven.Exists {
			t.Fatalf("unproven target created checkpoint: %+v err=%v", cpUnproven, err)
		}
	})
}

func openIsolatedSQLiteAccountingDB(t *testing.T) (*gorm.DB, error) {
	t.Helper()
	// This helper only ever runs on SQLite; callers reset SUI_DB_TYPE/DSN.
	if err := database.InitDB(config.GetDBPath()); err != nil {
		return nil, err
	}
	db := database.GetDB()
	if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
		return nil, err
	}
	return db, nil
}

func setupIsolatedSQLiteAccountingDBForRestore(t *testing.T) *gorm.DB {
	t.Helper()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	db, err := openIsolatedSQLiteAccountingDB(t)
	if err != nil {
		t.Fatalf("open restore sqlite db: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func TestTrafficAccountingCycleAttributionAndResetBoundaryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "cycled", Enable: true}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{
			ClientId: c.Id, TotalUp: 100, TotalDown: 100, BaseUp: 50, BaseDown: 50, OnlineAt: 10, Cycle: 0,
		}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		doReset := func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				return database.ResetClientUsage(tx, []uint{c.Id})
			})
		}
		instance := "cycle-instance"
		// Batch sampled at cycle 0; two resets happen before settlement.
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 6001, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0},
			Batch: core.TrafficBatch{
				Instance: instance, ID: 6001, SampledAt: 1700000000000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 7, Down: 8}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 7, Down: 8}}},
			},
		})
		if err := doReset(); err != nil {
			t.Fatal(err)
		}
		if err := doReset(); err != nil {
			t.Fatal(err)
		}
		if res, err := acc.Settle(nil, db); err != nil || len(res) != 1 || res[0].Usage.OldCycleClients != 1 || res[0].Usage.OldCycleUp != 7 || res[0].Usage.OldCycleDown != 8 {
			t.Fatalf("old cycle settle = %+v err=%v", res, err)
		}
		usage, _ := database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 107 || u.TotalDown != 108 || u.BaseUp != 107 || u.BaseDown != 108 || u.Cycle != 2 || (u.TotalUp-u.BaseUp) != 0 || (u.TotalDown-u.BaseDown) != 0 {
			t.Fatalf("old-cycle delta occupied new period or lost lifetime: %+v", u)
		}
		var disabledHistoryCount int64
		if err := db.Model(&model.Stats{}).Count(&disabledHistoryCount).Error; err != nil {
			t.Fatal(err)
		}
		if disabledHistoryCount != 0 {
			t.Fatalf("EnableTraffic=false wrote %d history rows (history switch must not gate usage)", disabledHistoryCount)
		}

		// New batch sampled at current cycle 2 counts in the new period.
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 6002, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 2},
			Batch: core.TrafficBatch{
				Instance: instance, ID: 6002, SampledAt: 1700000001000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 5, Down: 6}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 5, Down: 6}}},
			},
		})
		if res, err := acc.Settle(nil, db); err != nil || len(res) != 1 || res[0].Usage.OldCycleClients != 0 {
			t.Fatalf("current cycle settle = %+v err=%v", res, err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 112 || u.TotalDown != 114 || u.BaseUp != 107 || u.BaseDown != 108 || u.Cycle != 2 || (u.TotalUp-u.BaseUp) != 5 || (u.TotalDown-u.BaseDown) != 6 {
			t.Fatalf("current-cycle usage = %+v", u)
		}

		// ---- DB unavailable at sample (cycles unknown) then recovered:
		// RunTrafficResetBoundary must settle the pending batch before reset so
		// it belongs to the pre-reset cycle; repeated reset is idempotent for base.
		unknownBatch := core.TrafficBatch{
			Instance: instance, ID: 6003, SampledAt: 1700000002000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 9, Down: 10}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 9, Down: 10}}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 6003, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: false, PreviousKnown: false, Batch: unknownBatch,
		})
		resetRuns := 0
		resetErr := acc.RunTrafficResetBoundary(nil, db, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}, func() error {
			resetRuns++
			return doReset()
		})
		if resetErr != nil {
			t.Fatalf("reset boundary with unknown-cycle pending: %v", resetErr)
		}
		if resetRuns != 1 || spoolEntryCount(t, acc) != 0 {
			t.Fatalf("reset runs=%d spool=%d", resetRuns, spoolEntryCount(t, acc))
		}
		usage, _ = database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 121 || u.TotalDown != 124 || u.BaseUp != 121 || u.BaseDown != 124 || u.Cycle != 3 || (u.TotalUp-u.BaseUp) != 0 || (u.TotalDown-u.BaseDown) != 0 {
			t.Fatalf("unknown-cycle pre-reset settlement usage = %+v", u)
		}
		// Repeated reset via the boundary: cycle advances, base stays at total.
		if err := acc.RunTrafficResetBoundary(nil, db, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}, doReset); err != nil {
			t.Fatalf("repeated reset boundary: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.BaseUp != 121 || u.BaseDown != 124 || u.Cycle != 4 {
			t.Fatalf("repeated reset usage = %+v", u)
		}
		// Failed settlement while DB unavailable aborts the reset boundary.
		failResetCalled := false
		_ = persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 6004, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: false, Batch: core.TrafficBatch{
				Instance: instance, ID: 6004, SampledAt: 1700000003000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 1, Down: 1}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: "cycled", Up: 1, Down: 1}}},
			},
		})
		err = acc.RunTrafficResetBoundary(nil, nil, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}, func() error { failResetCalled = true; return nil })
		if !errors.Is(err, ErrTrafficDatabaseUnavailable) || failResetCalled {
			t.Fatalf("nil db reset boundary err=%v called=%v", err, failResetCalled)
		}
		// Cleanup pending entry through normal settle with a usable db.
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle after failed reset boundary: %v", err)
		}
		if err := doReset(); err != nil {
			t.Fatal(err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 122 || u.TotalDown != 125 || u.BaseUp != 122 || u.BaseDown != 125 || u.Cycle != 5 {
			t.Fatalf("post-recovery reset usage = %+v", u)
		}
	})
}
