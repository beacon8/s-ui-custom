package service

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func v6b2b1IntentEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	return dir
}

func TestRestoreIntentLifecycle(t *testing.T) {
	fingerprint := strings.Repeat("a", 64)
	dir := v6b2b1IntentEnv(t)
	if err := CheckPendingRestoreIntent(); err != nil {
		t.Fatalf("clean folder reported intent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".s-ui-restore")); !os.IsNotExist(err) {
		t.Fatalf("check created intent directory: %v", err)
	}
	if _, err := BeginRestoreIntent("bad"); err == nil {
		t.Fatal("invalid fingerprint accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, ".s-ui-restore")); !os.IsNotExist(err) {
		t.Fatalf("invalid fingerprint created intent: %v", err)
	}

	intent, err := BeginRestoreIntent(fingerprint)
	if err != nil {
		t.Fatalf("begin intent: %v", err)
	}
	intentDir := filepath.Join(dir, ".s-ui-restore")
	intentPath := filepath.Join(intentDir, "intent.json")
	dirInfo, err := os.Stat(intentDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("intent dir mode wrong: info=%v err=%v", dirInfo, err)
	}
	fileInfo, err := os.Stat(intentPath)
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("intent file mode wrong: info=%v err=%v", fileInfo, err)
	}
	raw, err := os.ReadFile(intentPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"dsn", "password", "cookie", "authKey", "encKey", "backupContent"} {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(forbidden)) {
			t.Fatalf("intent file leaked %q: %s", forbidden, raw)
		}
	}
	if !bytes.Contains(raw, []byte(fingerprint)) {
		t.Fatalf("intent file lacks backup fingerprint: %s", raw)
	}
	if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrPendingRestoreIntent) {
		t.Fatalf("pending check = %v", err)
	}
	if _, err := BeginRestoreIntent(fingerprint); !errors.Is(err, ErrPendingRestoreIntent) {
		t.Fatalf("second begin = %v", err)
	}
	afterSecond, err := os.ReadFile(intentPath)
	if err != nil || !bytes.Equal(raw, afterSecond) {
		t.Fatalf("second begin overwrote intent")
	}
	if err := intent.Clear(); err != nil {
		t.Fatalf("clear intent: %v", err)
	}
	if err := CheckPendingRestoreIntent(); err != nil {
		t.Fatalf("clear left pending intent: %v", err)
	}
	if _, err := os.Stat(intentDir); !os.IsNotExist(err) {
		t.Fatalf("clear left intent dir: %v", err)
	}
	if err := intent.Clear(); err == nil {
		t.Fatal("second clear accepted missing intent")
	}
}

func TestRestoreIntentFailsClosedOnUnsafeOrChangedState(t *testing.T) {
	fingerprint := strings.Repeat("b", 64)
	t.Run("corrupt file preserved and clear refuses", func(t *testing.T) {
		dir := v6b2b1IntentEnv(t)
		intent, err := BeginRestoreIntent(fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		statePath := filepath.Join(dir, ".s-ui-restore", "intent.json")
		tampered := []byte("not-json")
		if err := os.WriteFile(statePath, tampered, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrRestoreIntentUnavailable) {
			t.Fatalf("corrupt check = %v", err)
		}
		if err := intent.Clear(); err == nil {
			t.Fatal("clear removed corrupt intent")
		}
		got, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(got, tampered) {
			t.Fatalf("corrupt intent modified: %q err=%v", got, err)
		}
	})
	t.Run("replaced valid intent preserved", func(t *testing.T) {
		dir := v6b2b1IntentEnv(t)
		first, err := BeginRestoreIntent(fingerprint)
		if err != nil {
			t.Fatal(err)
		}
		// A different valid state at the same path cannot be removed by the
		// original handle: clear compares the complete marker identity.
		statePath := filepath.Join(dir, ".s-ui-restore", "intent.json")
		replacement := []byte(`{"version":1,"operation":"cli-restore","backupSha256":"` + strings.Repeat("c", 64) + `","createdAtUnix":1700000001}`)
		if err := os.WriteFile(statePath, replacement, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := first.Clear(); err == nil {
			t.Fatal("clear removed replaced intent")
		}
		got, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(got, replacement) {
			t.Fatalf("replaced intent modified: %q err=%v", got, err)
		}
	})
	t.Run("empty directory fails closed", func(t *testing.T) {
		dir := v6b2b1IntentEnv(t)
		if err := os.Mkdir(filepath.Join(dir, ".s-ui-restore"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrRestoreIntentUnavailable) {
			t.Fatalf("empty intent dir check = %v", err)
		}
		if _, err := BeginRestoreIntent(fingerprint); err == nil {
			t.Fatal("begin accepted existing empty intent dir")
		}
	})
	t.Run("directory symlink preserved", func(t *testing.T) {
		dir := v6b2b1IntentEnv(t)
		outside := t.TempDir()
		link := filepath.Join(dir, ".s-ui-restore")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrRestoreIntentUnavailable) {
			t.Fatalf("symlink dir check = %v", err)
		}
		if _, err := BeginRestoreIntent(fingerprint); err == nil {
			t.Fatal("begin accepted symlink intent dir")
		}
		info, err := os.Lstat(link)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("intent symlink replaced: info=%v err=%v", info, err)
		}
	})
	t.Run("directory permissions preserved", func(t *testing.T) {
		dir := v6b2b1IntentEnv(t)
		intentDir := filepath.Join(dir, ".s-ui-restore")
		if err := os.Mkdir(intentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(intentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := CheckPendingRestoreIntent(); err == nil {
			t.Fatal("unsafe intent dir permissions accepted")
		}
		info, err := os.Stat(intentDir)
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("intent dir permissions changed: info=%v err=%v", info, err)
		}
	})
	t.Run("file symlink permissions and fifo preserved", func(t *testing.T) {
		for _, kind := range []string{"symlink", "permissions", "fifo", "oversized"} {
			t.Run(kind, func(t *testing.T) {
				dir := v6b2b1IntentEnv(t)
				intentDir := filepath.Join(dir, ".s-ui-restore")
				if err := os.Mkdir(intentDir, 0o700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(intentDir, "intent.json")
				switch kind {
				case "symlink":
					target := filepath.Join(t.TempDir(), "target")
					if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, path); err != nil {
						t.Fatal(err)
					}
				case "permissions":
					if err := os.WriteFile(path, []byte(`{"version":1,"operation":"cli-restore","backupSha256":"`+strings.Repeat("d", 64)+`","createdAtUnix":1700000000}`), 0o644); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(path, 0o644); err != nil {
						t.Fatal(err)
					}
				case "fifo":
					if err := syscall.Mkfifo(path, 0o600); err != nil {
						t.Fatal(err)
					}
				case "oversized":
					big := bytes.Repeat([]byte("x"), 4096)
					if err := os.WriteFile(path, big, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				before, _ := os.Lstat(path)
				done := make(chan error, 1)
				go func() { done <- CheckPendingRestoreIntent() }()
				select {
				case err := <-done:
					if !errors.Is(err, ErrRestoreIntentUnavailable) {
						t.Fatalf("unsafe intent check = %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("intent check blocked on unsafe file")
				}
				if _, err := BeginRestoreIntent(fingerprint); err == nil {
					t.Fatal("begin accepted unsafe existing intent")
				}
				after, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("unsafe intent removed: %v", err)
				}
				if before.Mode() != after.Mode() || (kind != "symlink" && kind != "fifo") {
					// content checks for regular file kinds
					if kind == "permissions" || kind == "oversized" {
						data, _ := os.ReadFile(path)
						if kind == "permissions" && len(data) == 0 {
							t.Fatal("unsafe regular intent truncated")
						}
						if kind == "oversized" && len(data) != 4096 {
							t.Fatalf("oversized intent changed size %d", len(data))
						}
					}
				}
			})
		}
	})
	t.Run("missing parent fails closed", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "missing")
		t.Setenv("SUI_DB_FOLDER", parent)
		if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrRestoreIntentUnavailable) {
			t.Fatalf("check with missing parent = %v", err)
		}
		if _, err := BeginRestoreIntent(fingerprint); !errors.Is(err, ErrRestoreIntentUnavailable) {
			t.Fatalf("begin with missing parent = %v", err)
		}
		if _, err := os.Stat(parent); !os.IsNotExist(err) {
			t.Fatalf("begin created missing parent: %v", err)
		}
	})
}
