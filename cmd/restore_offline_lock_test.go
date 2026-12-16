package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func rawRuntimeLockFixture(t *testing.T, dir string) (release func()) {
	t.Helper()
	lockDir := filepath.Join(dir, ".s-ui-locks")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(lockDir, ".runtime-offline.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		t.Fatalf("take raw runtime lock fixture: %v", err)
	}
	var released bool
	return func() {
		if released {
			return
		}
		released = true
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

func rawLockHeld(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return true
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func TestV6B2aCLIRestoreRejectsWhileRuntimeLockHeld(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "runtime-lock-marker")
	targetDir := setupRestoreTargetEnv(t)
	release := rawRuntimeLockFixture(t, targetDir)
	cmd := helperCommand("restore-yes", "SUI_CMD_INPUT="+backupPath)
	out, err := cmd.CombinedOutput()
	if err == nil {
		release()
		t.Fatalf("CLI restore succeeded while runtime/offline lock held: %s", out)
	}
	text := string(out)
	if !strings.Contains(text, "stop the running panel") || !strings.Contains(text, "offline restore") {
		release()
		t.Fatalf("CLI restore busy output lacks stop-panel/offline-restore hint: %s", text)
	}
	for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
		if _, statErr := os.Stat(filepath.Join(targetDir, name)); !os.IsNotExist(statErr) {
			release()
			t.Fatalf("busy CLI restore created %s: %v", name, statErr)
		}
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		release()
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "pre-restore-") {
			release()
			t.Fatalf("busy CLI restore created safety backup: %s", entry.Name())
		}
	}
	release()
	// After releasing the runtime lock, the real CLI restore must succeed.
	cmd = helperCommand("restore-yes", "SUI_CMD_INPUT="+backupPath)
	out, err = cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("CLI restore after runtime lock release failed: %v output=%s", err, out)
	}
	if !strings.Contains(string(out), "restore completed") {
		t.Fatalf("restored CLI output missing completion: %s", out)
	}
}

func TestV6B2aCLIRestoreHoldsOfflineLockBeforeInitDBAndReleasesOnKill(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "cli-offline-hold-marker")
	originalBackup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	targetDir := setupRestoreTargetEnv(t)
	cmd := helperCommand("restore-wait", "SUI_CMD_INPUT="+backupPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	cleaned := false
	t.Cleanup(func() {
		if !cleaned {
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		}
	})
	prompt, readerDone := waitRestorePrompt(t, stdout)
	select {
	case <-prompt:
	case <-time.After(5 * time.Second):
		t.Fatalf("restore prompt not reached; stderr=%s", stderr.String())
	}
	// Replace the confirmed input with a FIFO after preview. After confirmation
	// the CLI takes its locks and blocks reopening the input before InitDB.
	if err := os.Remove(backupPath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(backupPath, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(stdin, "y\n")
	_ = stdin.Close()

	runtimeLockPath := filepath.Join(targetDir, ".s-ui-locks", ".runtime-offline.lock")
	maintenanceLockPath := filepath.Join(targetDir, ".s-ui-locks", ".database-operation.lock")
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if rawLockHeld(runtimeLockPath) && rawLockHeld(maintenanceLockPath) {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("CLI did not hold runtime+maintenance offline locks before InitDB; runtime=%v maintenance=%v stderr=%s",
				rawLockHeld(runtimeLockPath), rawLockHeld(maintenanceLockPath), stderr.String())
		case <-ticker.C:
		}
	}
	for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
		if _, statErr := os.Stat(filepath.Join(targetDir, name)); !os.IsNotExist(statErr) {
			t.Fatalf("CLI initialized %s before InitDB lock barrier: %v", name, statErr)
		}
	}
	// Killing the self-started CLI process must release both kernel locks.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("killed restore CLI exited success unexpectedly")
	}
	cleaned = true
	<-readerDone
	if err := os.Remove(backupPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPath, originalBackup, 0o600); err != nil {
		t.Fatal(err)
	}
	// Locks auto-released: a real restore now succeeds.
	next := helperCommand("restore-yes", "SUI_CMD_INPUT="+backupPath)
	out, err := next.CombinedOutput()
	if err != nil {
		t.Fatalf("restore after killing lock holder failed: %v output=%s", err, out)
	}
	if !strings.Contains(string(out), "restore completed") {
		t.Fatalf("restore after kill missing completion: %s", out)
	}
}
