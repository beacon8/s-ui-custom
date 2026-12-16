package api

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func v6b2b1SessionEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	resetPanelSessionStateForTest()
	t.Cleanup(resetPanelSessionStateForTest)
	return dir
}

func v6b2b1EnsureValidSessionState(t *testing.T, dir string) uint64 {
	t.Helper()
	if _, _, err := PanelSessionStoreKeys(); err != nil {
		t.Fatalf("create panel session keys: %v", err)
	}
	gen, err := currentPanelSessionGeneration()
	if err != nil || gen == 0 {
		t.Fatalf("create panel session generation: gen=%d err=%v", gen, err)
	}
	resetPanelSessionStateForTest()
	return gen
}

func TestCLIRestoreSessionStateValidationAndAdvance(t *testing.T) {
	t.Run("missing state allowed without creating then advance creates", func(t *testing.T) {
		dir := v6b2b1SessionEnv(t)
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatalf("missing session state rejected: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".s-ui-session")); !os.IsNotExist(err) {
			t.Fatalf("validation created session state: %v", err)
		}
		if err := binding.AdvanceAfterRestoreCommit(); err != nil {
			t.Fatalf("advance on missing state failed: %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, ".s-ui-session"))
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("created session dir mode wrong: info=%v err=%v", info, err)
		}
		info, err = os.Stat(filepath.Join(dir, ".s-ui-session", "state.json"))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("created session file mode wrong: info=%v err=%v", info, err)
		}
		resetPanelSessionStateForTest()
		if _, err := PrepareCLIRestoreSessionState(); err != nil {
			t.Fatalf("created state failed validation: %v", err)
		}
		if gen, err := currentPanelSessionGeneration(); err != nil || gen == 0 {
			t.Fatalf("created state generation invalid: gen=%d err=%v", gen, err)
		}
	})

	t.Run("existing valid state validation writes nothing and advance increments once", func(t *testing.T) {
		dir := v6b2b1SessionEnv(t)
		initial := v6b2b1EnsureValidSessionState(t, dir)
		statePath := filepath.Join(dir, ".s-ui-session", "state.json")
		before, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatalf("valid session state rejected: %v", err)
		}
		afterValidate, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(before, afterValidate) {
			t.Fatalf("validation wrote session state")
		}
		if err := binding.AdvanceAfterRestoreCommit(); err != nil {
			t.Fatalf("advance failed: %v", err)
		}
		binding2, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatalf("prepare second advance failed: %v", err)
		}
		if err := binding2.AdvanceAfterRestoreCommit(); err != nil {
			t.Fatalf("second advance failed: %v", err)
		}
		resetPanelSessionStateForTest()
		gen, err := currentPanelSessionGeneration()
		if err != nil {
			t.Fatal(err)
		}
		if gen != initial+2 {
			t.Fatalf("generation = %d, want %d", gen, initial+2)
		}
		if _, err := PrepareCLIRestoreSessionState(); err != nil {
			t.Fatalf("advanced state failed validation: %v", err)
		}
		info, err := os.Stat(statePath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("advanced state permissions changed: info=%v err=%v", info, err)
		}
	})

	t.Run("corrupt state rejected and preserved", func(t *testing.T) {
		dir := v6b2b1SessionEnv(t)
		sessionDir := filepath.Join(dir, ".s-ui-session")
		if err := os.Mkdir(sessionDir, 0o700); err != nil {
			t.Fatal(err)
		}
		statePath := filepath.Join(sessionDir, "state.json")
		bad := []byte("not-a-valid-state")
		if err := os.WriteFile(statePath, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := PrepareCLIRestoreSessionState()
		if err == nil || !strings.Contains(err.Error(), "session state") || !strings.Contains(err.Error(), "manual verification") {
			t.Fatalf("corrupt state validation error = %v", err)
		}
		if err := (&CLIRestoreSessionState{}).AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("advance accepted corrupt state")
		}
		got, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(got, bad) {
			t.Fatalf("corrupt state overwritten: %q err=%v", got, err)
		}
	})

	t.Run("unsafe permissions symlink and FIFO rejected and preserved", func(t *testing.T) {
		t.Run("permissions", func(t *testing.T) {
			dir := v6b2b1SessionEnv(t)
			sessionDir := filepath.Join(dir, ".s-ui-session")
			if err := os.Mkdir(sessionDir, 0o700); err != nil {
				t.Fatal(err)
			}
			statePath := filepath.Join(sessionDir, "state.json")
			if err := os.WriteFile(statePath, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(statePath, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareCLIRestoreSessionState(); err == nil {
				t.Fatal("unsafe permissions accepted")
			}
			info, err := os.Stat(statePath)
			if err != nil || info.Mode().Perm() != 0o644 {
				t.Fatalf("unsafe state permissions changed: info=%v err=%v", info, err)
			}
		})
		t.Run("directory symlink", func(t *testing.T) {
			dir := v6b2b1SessionEnv(t)
			outside := t.TempDir()
			link := filepath.Join(dir, ".s-ui-session")
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareCLIRestoreSessionState(); err == nil {
				t.Fatal("symlinked session directory accepted")
			}
			info, err := os.Lstat(link)
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("session dir symlink replaced: info=%v err=%v", info, err)
			}
		})
		t.Run("file symlink", func(t *testing.T) {
			dir := v6b2b1SessionEnv(t)
			sessionDir := filepath.Join(dir, ".s-ui-session")
			if err := os.Mkdir(sessionDir, 0o700); err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(sessionDir, "state.json")
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			if _, err := PrepareCLIRestoreSessionState(); err == nil {
				t.Fatal("symlinked state file accepted")
			}
			info, err := os.Lstat(link)
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("state symlink replaced: info=%v err=%v", info, err)
			}
		})
		t.Run("fifo", func(t *testing.T) {
			dir := v6b2b1SessionEnv(t)
			sessionDir := filepath.Join(dir, ".s-ui-session")
			if err := os.Mkdir(sessionDir, 0o700); err != nil {
				t.Fatal(err)
			}
			fifoPath := filepath.Join(sessionDir, "state.json")
			if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := PrepareCLIRestoreSessionState()
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("FIFO session file accepted")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("validation blocked on FIFO session file")
			}
		})
	})
}
