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
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)

	cmd, stdin, _, stderr := startExternalLockHolder(t, dir)
	lockPath := filepath.Join(dir, databaseOperationLockFileName)
	st, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("lock file mode = %o, want 0600", st.Mode().Perm())
	}
	dirInfo, err := os.Stat(dir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("lock dir mode = %v err=%v, want 0700", dirInfo.Mode().Perm(), err)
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
