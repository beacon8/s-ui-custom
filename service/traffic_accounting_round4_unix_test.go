//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly || android

package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
)

const round4HelperTimeout = 4 * time.Second

func makeRound4FIFO(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertRound4FIFO(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("fifo %s missing: %v", path, err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("%s changed type: %v", path, info.Mode())
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s permissions changed to %o", path, info.Mode().Perm())
	}
}

func TestTrafficAccountingRound4NonregularHelper(t *testing.T) {
	mode := os.Getenv("SUI_R4_MODE")
	if mode == "" {
		t.Skip("subprocess helper")
	}
	spoolDir := os.Getenv("SUI_R4_SPOOL")
	fifoPath := os.Getenv("SUI_R4_FIFO")
	switch mode {
	case "new-install-fifo", "new-ledger-fifo":
		if _, err := NewTrafficAccounting(spoolDir); err == nil {
			t.Fatalf("NewTrafficAccounting %s unexpectedly succeeded", mode)
		}
		assertRound4FIFO(t, fifoPath)
		return
	case "settle-fifo":
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("child InitDB: %v", err)
		}
		db := database.GetDB()
		acc, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatalf("child NewTrafficAccounting: %v", err)
		}
		tracker := newMinimalTracker(t)
		if _, err := acc.Settle(tracker, db); err == nil {
			t.Fatal("Settle with FIFO pending entry unexpectedly succeeded")
		}
		assertRound4FIFO(t, fifoPath)
		return
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func runRound4Helper(t *testing.T, mode, spoolDir, fifoPath string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), round4HelperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTrafficAccountingRound4NonregularHelper$", "-test.v")
	cmd.Env = append(os.Environ(),
		"SUI_R4_MODE="+mode,
		"SUI_R4_SPOOL="+spoolDir,
		"SUI_R4_FIFO="+fifoPath,
	)
	output, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("%s hung opening non-regular file (killed after %s)\n%s", mode, round4HelperTimeout, output)
	}
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", mode, err, output)
	}
}

func TestTrafficAccountingNonregularFIFOInstallAndLedgerBoundedBothPaths(t *testing.T) {
	t.Run("installation FIFO", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "spool")
		for _, sub := range []string{"", trafficSpoolPendingDir, trafficSpoolQuarantineDir} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		fifo := filepath.Join(dir, trafficSpoolInstallationFile)
		makeRound4FIFO(t, fifo)
		runRound4Helper(t, "new-install-fifo", dir, fifo)
		assertRound4FIFO(t, fifo)
	})
	t.Run("ledger FIFO", func(t *testing.T) {
		dir := trafficSpoolTestDir(t)
		acc, err := NewTrafficAccounting(dir)
		if err != nil {
			t.Fatal(err)
		}
		ledgerPath := filepath.Join(acc.spool.dir, trafficSpoolLedgerFile)
		if err := os.Remove(ledgerPath); err != nil {
			t.Fatal(err)
		}
		makeRound4FIFO(t, ledgerPath)
		runRound4Helper(t, "new-ledger-fifo", dir, ledgerPath)
		assertRound4FIFO(t, ledgerPath)
	})
}

func TestTrafficAccountingNonregularFIFOPendingEntryDoesNotHangSettleBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		spoolDir := trafficSpoolTestDir(t)
		acc, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatal(err)
		}
		fifo := acc.spool.entryPath("fifo-instance", 9301)
		makeRound4FIFO(t, fifo)
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		runRound4Helper(t, "settle-fifo", spoolDir, fifo)
		assertRound4FIFO(t, fifo)
		if quarantineCount(t, acc.spool.quarantineDir) != 0 {
			t.Fatalf("non-regular FIFO evidence was moved/removed: %d", quarantineCount(t, acc.spool.quarantineDir))
		}
	})
}

func TestTrafficAccountingNonregularSuffixDirectoryBlocksResetBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		dirPath := acc.spool.entryPath("dir-instance", 9401)
		if err := os.Mkdir(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		resetCalled := false
		err = acc.RunTrafficResetBoundary(tracker, db, opts, func() error {
			resetCalled = true
			return nil
		})
		if err == nil || resetCalled {
			t.Fatalf("same-suffix directory treated as empty queue: err=%v resetCalled=%v", err, resetCalled)
		}
		if info, statErr := os.Lstat(dirPath); statErr != nil || !info.IsDir() {
			t.Fatalf("same-suffix directory evidence changed: info=%v err=%v", info, statErr)
		}
		if quarantineCount(t, acc.spool.quarantineDir) != 0 {
			t.Fatal("same-suffix directory was moved/quarantined")
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("reset boundary created/kept pending despite directory error")
		}
	})
}

func TestTrafficAccountingNonregularSuffixDirectoryBlocksVerifiedACKBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := newMinimalTracker(t)
		pending := prepareCommittedUnackedPending(t, acc, db, tracker)
		dirPath := acc.spool.entryPath("dir-ack-instance", 9402)
		if err := os.Mkdir(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		results, err := acc.Settle(tracker, db)
		if err == nil {
			t.Fatalf("Settle treated same-suffix directory as empty queue: results=%+v", results)
		}
		if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
			t.Fatalf("same-suffix directory allowed premature ACK/clear: %+v ok=%v", p, ok)
		}
		if info, statErr := os.Lstat(dirPath); statErr != nil || !info.IsDir() {
			t.Fatalf("same-suffix directory evidence changed: info=%v err=%v", info, statErr)
		}
	})
}
