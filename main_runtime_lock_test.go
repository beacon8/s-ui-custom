package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestV6B2aRunAppHelperProcess(t *testing.T) {
	if os.Getenv("SUI_V6B2A_RUN_APP_HELPER") != "1" {
		return
	}
	runApp()
}

func TestV6B2aRunAppDeniedBeforeInitDBWhenRuntimeLockHeld(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(t.TempDir(), "absent.env")
	lockDir := filepath.Join(dir, ".s-ui-locks")
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(lockDir, ".runtime-offline.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		t.Fatalf("parent could not take runtime lock fixture: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV6B2aRunAppHelperProcess$")
	cmd.Env = append(os.Environ(),
		"SUI_V6B2A_RUN_APP_HELPER=1",
		"SUI_DB_FOLDER="+dir,
		"SUI_DB_TYPE=",
		"SUI_DB_DSN=",
		"SUI_DB_ENV_FILE="+envFile,
	)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("runApp helper timed out: %v output=%s", ctx.Err(), out)
	}
	if err == nil {
		t.Fatalf("runApp started despite runtime lock held: output=%s", out)
	}
	text := string(out)
	if !strings.Contains(text, "stop the running panel") || !strings.Contains(text, "offline restore") {
		t.Fatalf("runApp did not report runtime/offline lock busy before InitDB: %s", text)
	}
	for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
		if _, statErr := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(statErr) {
			t.Fatalf("denied runApp created %s before rejecting: %v", name, statErr)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".s-ui-session")); !os.IsNotExist(err) {
		t.Fatalf("denied runApp created session state directory: %v", err)
	}
}
