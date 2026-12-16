package service

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func scanPendingFiles(t *testing.T, dir string) []string {
	t.Helper()
	items, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, item := range items {
		if !item.IsDir() && strings.HasSuffix(item.Name(), trafficSpoolEntrySuffix) {
			files = append(files, filepath.Join(dir, item.Name()))
		}
	}
	return files
}

func TestTrafficAccountingQuarantineBlockWriteFailureKeepsPendingBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, client, conn, f := newResetVlessFixture(t, "qfail", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1")
		spoolDir := trafficSpoolTestDir(t)
		acc, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		conn.exchange(t, "a1")
		waitTrackerUserBytes(t, f.tracker, "qfail", 3, 4)
		res, err := acc.Sample(f.tracker, db, opts)
		if err != nil || !res.Persisted {
			t.Fatalf("sample = %+v err=%v", res, err)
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
		corruptBytes := append([]byte(nil), raw...)
		prevLedgerHook := trafficAccountingBeforeLedgerSaveHook
		trafficAccountingBeforeLedgerSaveHook = func() error { return errors.New("injected block ledger write failure") }
		_, err = acc.Settle(f.tracker, db)
		trafficAccountingBeforeLedgerSaveHook = prevLedgerHook
		if err == nil || !strings.Contains(err.Error(), "injected block ledger write failure") {
			t.Fatalf("block ledger write failure err = %v", err)
		}
		// Source pending must be untouched when the durable block could not be
		// persisted first.
		onDisk, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("pending source lost after failed ledger block write: %v", readErr)
		}
		if string(onDisk) != string(corruptBytes) {
			t.Fatal("pending source content changed after failed ledger block write")
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 0 {
			t.Fatalf("quarantine evidence created despite failed block write: %d", quarantineCount(t, acc.spool.quarantineDir))
		}
		ledger, err := acc.spool.loadLedger()
		if err != nil || ledger.BlockedReason != "" {
			t.Fatalf("ledger unexpectedly blocked/error after failed write: %+v err=%v", ledger, err)
		}
		if p, ok := f.tracker.PendingTrafficBatch(); !ok || p.ID != res.BatchID {
			t.Fatalf("failed quarantine changed tracker pending: %+v ok=%v", p, ok)
		}
		requireUsage(t, db, client.Id, 0, 0, "failed quarantine must not deliver bytes")

		// Reopen spool/accounting: old tracker pending must not be ACKed or
		// delivered automatically; retry now persists block before moving.
		reopened, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reopened.Settle(f.tracker, db); !errors.Is(err, ErrTrafficEntryCorrupt) {
			t.Fatalf("retry quarantine err = %v, want ErrTrafficEntryCorrupt", err)
		}
		if p, ok := f.tracker.PendingTrafficBatch(); !ok || p.ID != res.BatchID {
			t.Fatalf("old tracker pending ACKed/cleared by quarantine retry: %+v ok=%v", p, ok)
		}
		requireUsage(t, db, client.Id, 0, 0, "quarantine retry must not deliver bytes")
		status, err := reopened.ReconciliationStatus()
		if err != nil || !status.Blocked || status.Reason != "corrupt" {
			t.Fatalf("reconciliation status after retry = %+v err=%v", status, err)
		}
		if status.QuarantinedFile == "" {
			t.Fatal("blocked status lacks quarantine evidence path")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("corrupt source still in pending after quarantine: %v", err)
		}
		if ev, err := os.ReadFile(status.QuarantinedFile); err != nil || string(ev) != string(corruptBytes) {
			t.Fatalf("quarantine evidence lost/corrupted: err=%v", err)
		}

		// New tracker pending also cannot auto-deliver or ACK while blocked.
		newTracker := newMinimalTracker(t)
		newPending := newTracker.ReadTrafficBatch()
		if _, err := reopened.Sample(newTracker, db, opts); !errors.Is(err, ErrTrafficNeedsReconciliation) {
			t.Fatalf("new tracker Sample while blocked err = %v", err)
		}
		if _, err := reopened.Settle(newTracker, db); !errors.Is(err, ErrTrafficNeedsReconciliation) {
			t.Fatalf("new tracker Settle while blocked err = %v", err)
		}
		resetCalled := false
		if err := reopened.RunTrafficResetBoundary(newTracker, db, opts, func() error { resetCalled = true; return nil }); !errors.Is(err, ErrTrafficNeedsReconciliation) || resetCalled {
			t.Fatalf("new tracker reset while blocked err=%v called=%v", err, resetCalled)
		}
		if p, ok := newTracker.PendingTrafficBatch(); !ok || p.ID != newPending.ID {
			t.Fatalf("new tracker pending changed while blocked: %+v ok=%v", p, ok)
		}
		requireUsage(t, db, client.Id, 0, 0, "blocked new tracker must not deliver bytes")
	})
}

func TestTrafficAccountingQuarantineEvidenceContentAndFileSafety(t *testing.T) {
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := acc.spool.validate(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(acc.spool.pendingDir, "dup.entry.json")

	// Existing same-name quarantine evidence whose content was tampered must
	// not cause the source pending to be deleted without proving both match.
	if err := os.WriteFile(path, []byte("source-content-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	q1, err := acc.spool.quarantineFile(path, "corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(q1, []byte("tampered-evidence-C"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("source-content-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.spool.quarantineFile(path, "corrupt"); err == nil {
		t.Fatal("quarantine deleted source despite mismatched existing evidence content")
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "source-content-A" {
		t.Fatalf("source pending lost after mismatched evidence refusal: raw=%q err=%v", raw, err)
	}
	if raw, err := os.ReadFile(q1); err != nil || string(raw) != "tampered-evidence-C" {
		t.Fatalf("existing evidence changed after refusal: raw=%q err=%v", raw, err)
	}

	// Non-regular source (directory) is rejected and never moved/removed.
	dirPath := filepath.Join(acc.spool.pendingDir, "dir.entry.json")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.spool.quarantineFile(dirPath, "corrupt"); err == nil {
		t.Fatal("quarantine accepted a directory source")
	}
	if info, err := os.Lstat(dirPath); err != nil || !info.IsDir() {
		t.Fatalf("directory source modified/rejected evidence lost: info=%v err=%v", info, err)
	}

	// Symlink source must not be followed/moved (target decoy stays intact).
	decoy := filepath.Join(t.TempDir(), "decoy.txt")
	if err := os.WriteFile(decoy, []byte("decoy-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(acc.spool.pendingDir, "link.entry.json")
	if err := os.Symlink(decoy, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.spool.quarantineFile(linkPath, "corrupt"); err == nil {
		t.Fatal("quarantine accepted a symlink source")
	}
	if info, err := os.Lstat(linkPath); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink source was moved/followed: info=%v err=%v", info, err)
	}
	if raw, err := os.ReadFile(decoy); err != nil || string(raw) != "decoy-content" {
		t.Fatalf("symlink target decoy modified: raw=%q err=%v", raw, err)
	}

	// Existing target that is a directory or symlink is rejected without
	// following it or deleting the source.
	targetSource := filepath.Join(acc.spool.pendingDir, "target.entry.json")
	if err := os.WriteFile(targetSource, []byte("target-source-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	q2, err := acc.spool.quarantineFile(targetSource, "corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(q2); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(q2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetSource, []byte("target-source-A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.spool.quarantineFile(targetSource, "corrupt"); err == nil {
		t.Fatal("quarantine followed existing directory target")
	}
	if raw, err := os.ReadFile(targetSource); err != nil || string(raw) != "target-source-A" {
		t.Fatalf("source lost after existing directory target refusal: raw=%q err=%v", raw, err)
	}
	if info, err := os.Lstat(q2); err != nil || !info.IsDir() {
		t.Fatalf("existing directory target modified: info=%v err=%v", info, err)
	}
	if err := os.Remove(q2); err != nil {
		t.Fatal(err)
	}
	targetDecoy := filepath.Join(t.TempDir(), "target-decoy.txt")
	if err := os.WriteFile(targetDecoy, []byte("target-decoy-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetDecoy, q2); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.spool.quarantineFile(targetSource, "corrupt"); err == nil {
		t.Fatal("quarantine followed existing symlink target")
	}
	if raw, err := os.ReadFile(targetSource); err != nil || string(raw) != "target-source-A" {
		t.Fatalf("source lost after existing symlink target refusal: raw=%q err=%v", raw, err)
	}
	if info, err := os.Lstat(q2); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("existing symlink target changed: info=%v err=%v", info, err)
	}
	if raw, err := os.ReadFile(targetDecoy); err != nil || string(raw) != "target-decoy-content" {
		t.Fatalf("existing symlink target decoy modified: raw=%q err=%v", raw, err)
	}

	// Unreadable source file is refused without moving/removing it.
	unreadable := filepath.Join(acc.spool.pendingDir, "unreadable.entry.json")
	if err := os.WriteFile(unreadable, []byte("unreadable-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := acc.spool.quarantineFile(unreadable, "corrupt"); err == nil {
		_ = os.Chmod(unreadable, 0o600)
		t.Fatal("quarantine accepted unreadable source")
	}
	if info, err := os.Lstat(unreadable); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("unreadable source lost/type changed: info=%v err=%v", info, err)
	}
	if err := os.Chmod(unreadable, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTrafficAccountingWriteEntryCorruptRecheckUsesBlockBeforeEvidence(t *testing.T) {
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	entry := persistSyntheticEntry(t, acc, trafficSpoolEntry{
		Instance: "write-recheck", BatchID: 9201, EnableTraffic: false, BucketSeconds: 60,
		CyclesKnown: true, Batch: core.TrafficBatch{Instance: "write-recheck", ID: 9201, SampledAt: 1700000000000},
	})
	path := acc.spool.entryPath(entry.Instance, entry.BatchID)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	corruptBytes := append([]byte(nil), raw...)
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ledger, err := acc.spool.loadLedger()
	if err != nil {
		t.Fatal(err)
	}
	prevHook := trafficAccountingBeforeLedgerSaveHook
	trafficAccountingBeforeLedgerSaveHook = func() error { return errors.New("injected write-recheck block failure") }
	if err := acc.spool.writeEntry(entry, ledger); err == nil || !strings.Contains(err.Error(), "injected write-recheck block failure") {
		trafficAccountingBeforeLedgerSaveHook = prevHook
		t.Fatalf("writeEntry corrupt recheck block failure err = %v", err)
	}
	trafficAccountingBeforeLedgerSaveHook = prevHook
	if onDisk, err := os.ReadFile(path); err != nil || string(onDisk) != string(corruptBytes) {
		t.Fatalf("writeEntry corrupt recheck lost source on block write failure: err=%v", err)
	}
	if quarantineCount(t, acc.spool.quarantineDir) != 0 {
		t.Fatalf("writeEntry moved evidence before block persisted: count=%d", quarantineCount(t, acc.spool.quarantineDir))
	}
	if diskLedger, err := acc.spool.loadLedger(); err != nil || diskLedger.BlockedReason != "" {
		t.Fatalf("ledger blocked despite failed write: %+v err=%v", diskLedger, err)
	}
	if err := acc.spool.writeEntry(entry, ledger); !errors.Is(err, ErrTrafficEntryCorrupt) {
		t.Fatalf("writeEntry corrupt recheck retry err = %v, want ErrTrafficEntryCorrupt", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt source still pending after writeEntry quarantine: %v", err)
	}
	finalLedger, err := acc.spool.loadLedger()
	if err != nil || finalLedger.BlockedReason != "corrupt" || finalLedger.BlockedFile == "" {
		t.Fatalf("ledger after writeEntry quarantine = %+v err=%v", finalLedger, err)
	}
	if ev, err := os.ReadFile(finalLedger.BlockedFile); err != nil || string(ev) != string(corruptBytes) {
		t.Fatalf("writeEntry quarantine evidence lost: err=%v", err)
	}
	if quarantineCount(t, acc.spool.quarantineDir) != 1 {
		t.Fatalf("writeEntry quarantine count = %d, want 1", quarantineCount(t, acc.spool.quarantineDir))
	}
}

func TestTrafficAccountingRound3QuarantineCrashHelper(t *testing.T) {
	if os.Getenv("SUI_R3_QUARANTINE_HELPER") == "" {
		t.Skip("subprocess helper")
	}
	db := setupTrafficAccountingDB(t)
	acc, err := NewTrafficAccounting(os.Getenv("SUI_R3_SPOOL"))
	if err != nil {
		t.Fatalf("child spool: %v", err)
	}
	tracker := newMinimalTracker(t)
	opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
	res, err := acc.Sample(tracker, db, opts)
	if err != nil || !res.Persisted {
		t.Fatalf("child sample = %+v err=%v", res, err)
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
	trafficAccountingBeforeQuarantineMoveHook = func() error {
		os.Exit(0)
		return nil
	}
	if _, err := acc.Settle(tracker, db); err == nil {
		t.Fatal("child settlement unexpectedly succeeded")
	}
	os.Exit(2)
}

func TestTrafficAccountingQuarantineCrashAfterBlockReopenBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "crash-evidence", Enable: true}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
			t.Fatal(err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		spoolDir := trafficSpoolTestDir(t)
		cmd := exec.Command(os.Args[0], "-test.run=^TestTrafficAccountingRound3QuarantineCrashHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"SUI_R3_QUARANTINE_HELPER=1",
			"SUI_R3_SPOOL="+spoolDir,
		)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("crash helper failed: %v\n%s", err, output)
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
		acc, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatalf("reopen spool: %v", err)
		}
		status, err := acc.ReconciliationStatus()
		if err != nil || !status.Blocked || status.Reason != "corrupt" || status.QuarantinedFile == "" {
			t.Fatalf("block after crash-before-move = %+v err=%v", status, err)
		}
		plannedTarget := status.QuarantinedFile
		if _, err := os.Stat(plannedTarget); !os.IsNotExist(err) {
			t.Fatalf("planned quarantine target existed before evidence move: %v", err)
		}
		pending := scanPendingFiles(t, acc.spool.pendingDir)
		if len(pending) != 1 {
			t.Fatalf("stale pending files after block-before-move crash = %d, want 1", len(pending))
		}
		corruptBytes, err := os.ReadFile(pending[0])
		if err != nil {
			t.Fatal(err)
		}
		requireUsage(t, db, c.Id, 0, 0, "crash reopen must not deliver usage")

		// Neither a new tracker nor reset may auto-deliver/ACK while blocked.
		newTracker := newMinimalTracker(t)
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		if _, err := acc.Sample(newTracker, db, opts); !errors.Is(err, ErrTrafficNeedsReconciliation) {
			t.Fatalf("new tracker Sample after crash err = %v", err)
		}
		if _, err := acc.Settle(newTracker, db); !errors.Is(err, ErrTrafficNeedsReconciliation) {
			t.Fatalf("new tracker Settle after crash err = %v", err)
		}
		resetCalled := false
		if err := acc.RunTrafficResetBoundary(newTracker, db, opts, func() error { resetCalled = true; return nil }); !errors.Is(err, ErrTrafficNeedsReconciliation) || resetCalled {
			t.Fatalf("reset after crash err=%v called=%v", err, resetCalled)
		}
		if pendingNow := scanPendingFiles(t, acc.spool.pendingDir); len(pendingNow) != 1 {
			t.Fatalf("blocked operation touched pending evidence: %d", len(pendingNow))
		}

		// Explicit retry completes the same planned evidence move once.
		if err := acc.ClearTrafficReconciliation("operator retry evidence move after crash"); err != nil {
			t.Fatalf("clear for retry: %v", err)
		}
		if _, err := acc.Settle(nil, db); !errors.Is(err, ErrTrafficEntryCorrupt) {
			t.Fatalf("retry quarantine after crash err = %v, want ErrTrafficEntryCorrupt", err)
		}
		if pendingNow := scanPendingFiles(t, acc.spool.pendingDir); len(pendingNow) != 0 {
			t.Fatalf("pending evidence remained after retry move: %d", len(pendingNow))
		}
		if ev, err := os.ReadFile(plannedTarget); err != nil || string(ev) != string(corruptBytes) {
			t.Fatalf("quarantine evidence missing/altered after retry move: err=%v", err)
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 1 {
			t.Fatalf("quarantine evidence count after retry = %d, want 1", quarantineCount(t, acc.spool.quarantineDir))
		}
		status, err = acc.ReconciliationStatus()
		if err != nil || !status.Blocked || status.QuarantinedFile != plannedTarget {
			t.Fatalf("blocked status after retry = %+v err=%v, want same target %s", status, err, plannedTarget)
		}

		// Reviewed old evidence must not permanently block further work.
		if err := acc.ClearTrafficReconciliation("reviewed moved evidence"); err != nil {
			t.Fatalf("clear after evidence move: %v", err)
		}
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("Settle after reviewed old evidence: %v", err)
		}
		if status, err := acc.ReconciliationStatus(); err != nil || status.Blocked {
			t.Fatalf("old quarantine evidence permanently blocked ledger: %+v err=%v", status, err)
		}
		if ev, err := os.ReadFile(plannedTarget); err != nil || string(ev) != string(corruptBytes) {
			t.Fatalf("reviewed evidence lost after clear: err=%v", err)
		}
		// New tracker should now be able to sample/settle normally without
		// touching the old evidence.
		if _, err := acc.Sample(newTracker, db, opts); err != nil {
			t.Fatalf("Sample after reviewed clearance: %v", err)
		}
		if _, err := acc.Settle(newTracker, db); err != nil {
			t.Fatalf("Settle after reviewed clearance: %v", err)
		}
		requireUsage(t, db, c.Id, 0, 0, "post-clear empty batch must not create usage")
	})
}
