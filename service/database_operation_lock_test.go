package service

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDatabaseOperationLockHelperProcess(t *testing.T) {
	if os.Getenv("SUI_LOCK_HELPER_MODE") != "hold" {
		return
	}
	err := WithDatabaseOperation(func() error {
		fmt.Println("LOCKED")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func startExternalLockHolder(t *testing.T, dir string) (*exec.Cmd, io.WriteCloser, *bufio.Reader, *bytes.Buffer) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDatabaseOperationLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"SUI_LOCK_HELPER_MODE=hold",
		"SUI_DB_FOLDER="+dir,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	reader := bufio.NewReader(stdout)
	lineCh := make(chan string, 1)
	go func() {
		line, _ := reader.ReadString('\n')
		lineCh <- strings.TrimSpace(line)
	}()
	select {
	case line := <-lineCh:
		if line != "LOCKED" {
			t.Fatalf("lock helper did not report LOCKED: %q stderr=%s", line, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for lock helper; stderr=%s", stderr.String())
	}
	return cmd, stdin, reader, stderr
}

func TestDatabaseOperationLockCrossProcessAndExitRelease(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "shared-data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUI_DB_FOLDER", dir)

	cmd, stdin, _, stderr := startExternalLockHolder(t, dir)
	lockPath := databaseOperationLockPath()
	st, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("lock file mode = %o, want 0600", st.Mode().Perm())
	}
	lockDirInfo, err := os.Stat(databaseOperationLockDir())
	if err != nil || lockDirInfo.Mode().Perm() != 0o700 {
		t.Errorf("lock subdir mode = %v err=%v, want 0700", lockDirInfo.Mode().Perm(), err)
	}
	parentInfo, err := os.Stat(dir)
	if err != nil || parentInfo.Mode().Perm() != 0o755 {
		t.Errorf("existing data folder mode changed: %v err=%v, want 0755", parentInfo.Mode().Perm(), err)
	}
	if err := WithDatabaseOperation(func() error { return nil }); !errors.Is(err, ErrDatabaseOperationInProgress) {
		t.Fatalf("parent acquired while child held lock: %v (child stderr=%s)", err, stderr.String())
	}

	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("lock helper failed on release: %v stderr=%s", err, stderr.String())
	}
	if err := WithDatabaseOperation(func() error { return nil }); err != nil {
		t.Fatalf("lock not released after child exit: %v", err)
	}

	// Killing the owning process must release the kernel lock.
	cmd2, _, _, stderr2 := startExternalLockHolder(t, dir)
	if err := cmd2.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd2.Wait()
	if err := WithDatabaseOperation(func() error { return nil }); err != nil {
		t.Fatalf("lock not released after child kill: %v stderr=%s", err, stderr2.String())
	}
}

func TestScheduledBackupSkipsWhileExternalProcessHoldsLock(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		seedAdminTestData(t)
		dir := os.Getenv("SUI_DB_FOLDER")
		now := time.Date(2026, 5, 1, 2, 59, 0, 0, time.UTC)
		svc := &DatabaseAdminService{Now: func() time.Time { return now }}
		cfg, err := svc.SaveSchedule(ScheduledBackupUpdate{
			Enabled: true, Time: "03:00", Timezone: "UTC", Retention: 2, IncludeHistory: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = time.Unix(cfg.NextRunAt, 0).UTC()

		cmd, stdin, _, stderr := startExternalLockHolder(t, dir)
		ran, info, err := svc.RunScheduledBackup()
		if ran || info != nil || !errors.Is(err, ErrDatabaseOperationInProgress) {
			t.Fatalf("scheduled run while external lock held ran=%v info=%+v err=%v stderr=%s", ran, info, err, stderr.String())
		}
		status, err := svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Scheduled.NextRunAt != cfg.NextRunAt {
			t.Fatalf("nextRun advanced while external lock held: %d -> %d", cfg.NextRunAt, status.Scheduled.NextRunAt)
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 0 {
			t.Fatalf("scheduled backup ran while external lock held: %d files", n)
		}
		if err := stdin.Close(); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("external lock holder exit failed: %v stderr=%s", err, stderr.String())
		}

		ran, info, err = svc.RunScheduledBackup()
		if err != nil || !ran || info == nil {
			t.Fatalf("scheduled run after external unlock ran=%v info=%+v err=%v", ran, info, err)
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 1 {
			t.Fatalf("scheduled files = %d, want 1", n)
		}
	})
}

func TestDatabaseOperationLockRejectsUnsafePathsAndPreservesParentMode(t *testing.T) {
	t.Run("parent mode preserved", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "data")
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := WithDatabaseOperation(func() error { return nil }); err != nil {
			t.Fatalf("lock failed: %v", err)
		}
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0o750 {
			t.Fatalf("parent mode = %v err=%v, want unchanged 0750", info.Mode().Perm(), err)
		}
	})

	t.Run("data folder symlink rejected", func(t *testing.T) {
		realDir := t.TempDir()
		if err := os.Chmod(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "data-link")
		if err := os.Symlink(realDir, link); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Setenv("SUI_DB_FOLDER", link)
		if err := WithDatabaseOperation(func() error { return nil }); err == nil {
			t.Fatal("symlinked data folder accepted")
		}
		info, err := os.Stat(realDir)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("symlink target mode changed: %v err=%v", info.Mode().Perm(), err)
		}
	})

	t.Run("lock directory replaced by file rejected", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SUI_DB_FOLDER", dir)
		bad := databaseOperationLockDir()
		if err := os.WriteFile(bad, []byte("not-a-dir"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(bad, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := WithDatabaseOperation(func() error { return nil }); err == nil {
			t.Fatal("non-directory lock path accepted")
		}
		info, err := os.Stat(bad)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 {
			t.Fatalf("abnormal lock path was modified: %v err=%v", info.Mode(), err)
		}
		parentInfo, _ := os.Stat(dir)
		if parentInfo.Mode().Perm() != 0o755 {
			t.Fatalf("parent mode changed: %o", parentInfo.Mode().Perm())
		}
	})

	t.Run("lock directory symlink rejected", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		outside := t.TempDir()
		if err := os.Chmod(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, databaseOperationLockDir()); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if err := WithDatabaseOperation(func() error { return nil }); err == nil {
			t.Fatal("symlinked lock directory accepted")
		}
		info, err := os.Stat(outside)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("symlink target mode changed: %v err=%v", info.Mode().Perm(), err)
		}
	})

	t.Run("lock file symlink rejected without touching target", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := os.Mkdir(databaseOperationLockDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		outsideFile := filepath.Join(t.TempDir(), "outside.lock")
		if err := os.WriteFile(outsideFile, []byte("keep"), 0o640); err != nil {
			t.Fatal(err)
		}
		// umask (e.g. 077) may mask os.WriteFile's mode; set the fixture mode
		// explicitly so the symlink target's mode-preservation assertion is
		// meaningful under any umask.
		if err := os.Chmod(outsideFile, 0o640); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(outsideFile); err != nil || info.Mode().Perm() != 0o640 {
			t.Fatalf("symlink target fixture mode = %v err=%v, want 0640", info, err)
		}
		if err := os.Symlink(outsideFile, databaseOperationLockPath()); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if err := WithDatabaseOperation(func() error { return nil }); err == nil {
			t.Fatal("symlinked lock file accepted")
		}
		data, err := os.ReadFile(outsideFile)
		if err != nil || string(data) != "keep" {
			t.Fatalf("symlink target changed: %q err=%v", data, err)
		}
		info, _ := os.Stat(outsideFile)
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("symlink target mode changed: %o", info.Mode().Perm())
		}
	})

	t.Run("existing unsafe lock file mode rejected not chmodded", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := os.Mkdir(databaseOperationLockDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(databaseOperationLockPath(), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(databaseOperationLockPath(), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := WithDatabaseOperation(func() error { return nil }); err == nil {
			t.Fatal("unsafe lock file permissions accepted")
		}
		info, err := os.Stat(databaseOperationLockPath())
		if err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("recorded lock file mode = %v err=%v, want unchanged 0644", info, err)
		}
	})

	t.Run("unsafe lock directory mode rejected not chmodded", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := os.Mkdir(databaseOperationLockDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(databaseOperationLockDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WithDatabaseOperation(func() error { return nil }); err == nil {
			t.Fatal("unsafe lock directory permissions accepted")
		}
		info, _ := os.Stat(databaseOperationLockDir())
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("lock dir mode changed to %o", info.Mode().Perm())
		}
	})
}
