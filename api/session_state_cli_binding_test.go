package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type v6b2cAPIKeys struct {
	authKey []byte
	encKey  []byte
}

func v6b2cAPIEnv(t *testing.T) string {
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

func v6b2cAPIKeysNew(t *testing.T) v6b2cAPIKeys {
	t.Helper()
	authKey, err := randomPanelSessionKey()
	if err != nil {
		t.Fatal(err)
	}
	encKey, err := randomPanelSessionKey()
	if err != nil {
		t.Fatal(err)
	}
	return v6b2cAPIKeys{authKey: authKey, encKey: encKey}
}

func v6b2cAPIBytes(t *testing.T, generation uint64, keys v6b2cAPIKeys) []byte {
	t.Helper()
	raw, err := panelSessionDiskBytes(generation, keys.authKey, keys.encKey)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func v6b2cAPIAtomicWrite(t *testing.T, dir, path string, raw []byte) {
	t.Helper()
	tmp, err := os.CreateTemp(dir, ".state-test-*")
	if err != nil {
		t.Fatal(err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		t.Fatal(err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatal(err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatal(err)
	}
}

func v6b2cAPIMkdir(t *testing.T, folder string) string {
	t.Helper()
	dir := filepath.Join(folder, ".s-ui-session")
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func v6b2cAPIWriteState(t *testing.T, folder string, raw []byte) string {
	t.Helper()
	dir := v6b2cAPIMkdir(t, folder)
	path := filepath.Join(dir, "state.json")
	v6b2cAPIAtomicWrite(t, dir, path, raw)
	return path
}

func v6b2cAPIStatePath(folder string) string {
	return filepath.Join(folder, ".s-ui-session", "state.json")
}

func v6b2cAPIReadState(t *testing.T, folder string) (panelSessionState, []byte, []byte, []byte) {
	t.Helper()
	path := v6b2cAPIStatePath(folder)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	state, authKey, encKey, err := readPanelSessionStateFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return state, authKey, encKey, raw
}

func v6b2cAPINoSecrets(t *testing.T, text string, keys ...v6b2cAPIKeys) {
	t.Helper()
	for _, key := range keys {
		for _, encoded := range []string{
			base64.RawStdEncoding.EncodeToString(key.authKey),
			base64.RawStdEncoding.EncodeToString(key.encKey),
		} {
			if encoded != "" && strings.Contains(text, encoded) {
				t.Fatalf("error/output leaked session key material: %s", text)
			}
		}
	}
}

func TestCLIRestoreSessionBindingNormalExistingAndMissing(t *testing.T) {
	t.Run("existing state binds and advances once", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		keys := v6b2cAPIKeysNew(t)
		v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
		path := v6b2cAPIStatePath(dir)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatalf("prepare existing state: %v", err)
		}
		afterPrepare, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, afterPrepare) {
			t.Fatalf("prepare wrote session state")
		}
		if err := binding.AdvanceAfterRestoreCommit(); err != nil {
			t.Fatalf("advance existing state: %v", err)
		}
		state, authKey, encKey, raw := v6b2cAPIReadState(t, dir)
		if state.Generation != 3 || !bytes.Equal(authKey, keys.authKey) || !bytes.Equal(encKey, keys.encKey) {
			t.Fatalf("advanced state mismatch: gen=%d", state.Generation)
		}
		if bytes.Equal(before, raw) {
			t.Fatal("advance did not rewrite state")
		}
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("same binding advanced twice")
		}
		stateAgain, _, _, rawAgain := v6b2cAPIReadState(t, dir)
		if stateAgain.Generation != 3 || !bytes.Equal(raw, rawAgain) {
			t.Fatal("reused binding modified state")
		}
		nextBinding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatalf("prepare after advance: %v", err)
		}
		if err := nextBinding.AdvanceAfterRestoreCommit(); err != nil {
			t.Fatalf("advance second bound generation: %v", err)
		}
		stateFinal, _, _, _ := v6b2cAPIReadState(t, dir)
		if stateFinal.Generation != 4 {
			t.Fatalf("second advance generation = %d, want 4", stateFinal.Generation)
		}
	})

	t.Run("missing state binds absence and creates once", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatalf("prepare missing state: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, ".s-ui-session")); !os.IsNotExist(err) {
			t.Fatalf("prepare created missing session dir: %v", err)
		}
		if err := binding.AdvanceAfterRestoreCommit(); err != nil {
			t.Fatalf("advance missing first create: %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, ".s-ui-session"))
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("created session dir wrong: info=%v err=%v", info, err)
		}
		state, _, _, _ := v6b2cAPIReadState(t, dir)
		if state.Generation == 0 || state.Generation == math.MaxUint64 {
			t.Fatalf("created generation unexpected: %d", state.Generation)
		}
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("same missing binding advanced twice")
		}
		nextBinding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatalf("prepare created state: %v", err)
		}
		if err := nextBinding.AdvanceAfterRestoreCommit(); err != nil {
			t.Fatalf("advance created state: %v", err)
		}
		stateAfter, _, _, _ := v6b2cAPIReadState(t, dir)
		if stateAfter.Generation != state.Generation+1 {
			t.Fatalf("generation after second advance = %d, want %d", stateAfter.Generation, state.Generation+1)
		}
	})
}

func TestCLIRestoreSessionBindingRejectsChangedExistingState(t *testing.T) {
	t.Run("generation rollback same keys", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		keys := v6b2cAPIKeysNew(t)
		v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		oldBytes := v6b2cAPIBytes(t, 1, keys)
		v6b2cAPIWriteState(t, dir, oldBytes)
		err = binding.AdvanceAfterRestoreCommit()
		if err == nil {
			t.Fatal("binding overwrote rolled-back generation")
		}
		v6b2cAPINoSecrets(t, err.Error(), keys)
		got, readErr := os.ReadFile(v6b2cAPIStatePath(dir))
		if readErr != nil || !bytes.Equal(got, oldBytes) {
			t.Fatalf("rollback state not preserved exactly: %q err=%v", got, readErr)
		}
	})

	t.Run("higher generation same keys", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		keys := v6b2cAPIKeysNew(t)
		v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		higher := v6b2cAPIBytes(t, 5, keys)
		v6b2cAPIWriteState(t, dir, higher)
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding overwrote higher generation")
		}
		got, err := os.ReadFile(v6b2cAPIStatePath(dir))
		if err != nil || !bytes.Equal(got, higher) {
			t.Fatalf("higher state not preserved: %q err=%v", got, err)
		}
	})

	t.Run("changed auth or enc key same generation", func(t *testing.T) {
		for _, which := range []string{"auth", "enc"} {
			t.Run(which, func(t *testing.T) {
				dir := v6b2cAPIEnv(t)
				keys := v6b2cAPIKeysNew(t)
				other := v6b2cAPIKeysNew(t)
				if which == "auth" {
					other.encKey = keys.encKey
				} else {
					other.authKey = keys.authKey
				}
				v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
				binding, err := PrepareCLIRestoreSessionState()
				if err != nil {
					t.Fatal(err)
				}
				replacement := v6b2cAPIBytes(t, 2, other)
				v6b2cAPIWriteState(t, dir, replacement)
				err = binding.AdvanceAfterRestoreCommit()
				if err == nil {
					t.Fatal("binding accepted changed keys")
				}
				v6b2cAPINoSecrets(t, err.Error(), keys, other)
				got, readErr := os.ReadFile(v6b2cAPIStatePath(dir))
				if readErr != nil || !bytes.Equal(got, replacement) {
					t.Fatalf("changed-key state not preserved: %q err=%v", got, readErr)
				}
			})
		}
	})

	t.Run("invalid version rewrite", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		keys := v6b2cAPIKeysNew(t)
		v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		invalid := []byte(`{"version":2,"generation":2,"authKey":"` + base64.RawStdEncoding.EncodeToString(keys.authKey) + `","encKey":"` + base64.RawStdEncoding.EncodeToString(keys.encKey) + `"}`)
		v6b2cAPIWriteState(t, dir, invalid)
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding accepted invalid version rewrite")
		}
		got, err := os.ReadFile(v6b2cAPIStatePath(dir))
		if err != nil || !bytes.Equal(got, invalid) {
			t.Fatalf("invalid-version state not preserved: %q err=%v", got, err)
		}
	})

	t.Run("existing state removed file", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		keys := v6b2cAPIKeysNew(t)
		v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(v6b2cAPIStatePath(dir)); err != nil {
			t.Fatal(err)
		}
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding recreated removed state file")
		}
		if _, err := os.Stat(v6b2cAPIStatePath(dir)); !os.IsNotExist(err) {
			t.Fatalf("state file recreated: %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, ".s-ui-session"))
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("existing session dir altered: info=%v err=%v", info, err)
		}
	})

	t.Run("existing state removed directory", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		keys := v6b2cAPIKeysNew(t)
		v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(v6b2cAPIStatePath(dir)); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, ".s-ui-session")); err != nil {
			t.Fatal(err)
		}
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding recreated removed session directory")
		}
		if _, err := os.Stat(filepath.Join(dir, ".s-ui-session")); !os.IsNotExist(err) {
			t.Fatalf("session dir recreated: %v", err)
		}
	})

	t.Run("replaced with symlink fifo or unsafe mode", func(t *testing.T) {
		for _, kind := range []string{"symlink", "fifo", "mode"} {
			t.Run(kind, func(t *testing.T) {
				dir := v6b2cAPIEnv(t)
				keys := v6b2cAPIKeysNew(t)
				v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
				binding, err := PrepareCLIRestoreSessionState()
				if err != nil {
					t.Fatal(err)
				}
				path := v6b2cAPIStatePath(dir)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				switch kind {
				case "symlink":
					target := filepath.Join(t.TempDir(), "target.json")
					if err := os.WriteFile(target, v6b2cAPIBytes(t, 2, keys), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, path); err != nil {
						t.Fatal(err)
					}
				case "fifo":
					if err := syscall.Mkfifo(path, 0o600); err != nil {
						t.Fatal(err)
					}
				case "mode":
					v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
					if err := os.Chmod(path, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				done := make(chan error, 1)
				go func() { done <- binding.AdvanceAfterRestoreCommit() }()
				select {
				case err := <-done:
					if err == nil {
						t.Fatal("binding accepted unsafe replacement")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("binding advance blocked on FIFO replacement")
				}
				info, err := os.Lstat(path)
				if err != nil {
					t.Fatalf("unsafe replacement removed: %v", err)
				}
				if kind == "mode" && info.Mode().Perm() != 0o644 {
					t.Fatalf("unsafe mode rewritten: %v", info.Mode().Perm())
				}
			})
		}
	})

	t.Run("installation folder changed", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		keys := v6b2cAPIKeysNew(t)
		v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		otherDir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", otherDir)
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding advanced a different installation folder")
		}
		if _, err := os.Stat(filepath.Join(otherDir, ".s-ui-session")); !os.IsNotExist(err) {
			t.Fatalf("binding wrote other installation: %v", err)
		}
		got, err := os.ReadFile(v6b2cAPIStatePath(dir))
		if err != nil || !bytes.Equal(got, v6b2cAPIBytes(t, 2, keys)) {
			t.Fatalf("original installation state changed: %q err=%v", got, err)
		}
	})
}

func TestCLIRestoreSessionBindingRejectsMissingStateAppearance(t *testing.T) {
	t.Run("missing directory then state appears", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		keys := v6b2cAPIKeysNew(t)
		appeared := v6b2cAPIBytes(t, 1, keys)
		v6b2cAPIWriteState(t, dir, appeared)
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding adopted appeared valid state")
		}
		got, err := os.ReadFile(v6b2cAPIStatePath(dir))
		if err != nil || !bytes.Equal(got, appeared) {
			t.Fatalf("appeared state not preserved exactly: %q err=%v", got, err)
		}
	})

	t.Run("missing directory then empty directory appears", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		v6b2cAPIMkdir(t, dir)
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding wrote into appeared empty directory")
		}
		entries, err := os.ReadDir(filepath.Join(dir, ".s-ui-session"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("appeared empty dir modified: entries=%v err=%v", entries, err)
		}
	})

	t.Run("existing empty directory then state appears", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		v6b2cAPIMkdir(t, dir)
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		keys := v6b2cAPIKeysNew(t)
		appeared := v6b2cAPIBytes(t, 1, keys)
		v6b2cAPIAtomicWrite(t, filepath.Join(dir, ".s-ui-session"), v6b2cAPIStatePath(dir), appeared)
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding adopted state appearing under existing dir")
		}
		got, err := os.ReadFile(v6b2cAPIStatePath(dir))
		if err != nil || !bytes.Equal(got, appeared) {
			t.Fatalf("appeared state under existing dir not preserved: %q err=%v", got, err)
		}
	})

	t.Run("existing empty directory then directory removed", func(t *testing.T) {
		dir := v6b2cAPIEnv(t)
		v6b2cAPIMkdir(t, dir)
		binding, err := PrepareCLIRestoreSessionState()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, ".s-ui-session")); err != nil {
			t.Fatal(err)
		}
		if err := binding.AdvanceAfterRestoreCommit(); err == nil {
			t.Fatal("binding recreated removed empty directory")
		}
		if _, err := os.Stat(filepath.Join(dir, ".s-ui-session")); !os.IsNotExist(err) {
			t.Fatalf("session dir recreated: %v", err)
		}
	})
}

func TestCLIRestoreSessionBindingOverflowRejectedInPrepare(t *testing.T) {
	dir := v6b2cAPIEnv(t)
	keys := v6b2cAPIKeysNew(t)
	raw := v6b2cAPIBytes(t, math.MaxUint64, keys)
	v6b2cAPIWriteState(t, dir, raw)
	path := v6b2cAPIStatePath(dir)
	binding, err := PrepareCLIRestoreSessionState()
	if err == nil || binding != nil {
		t.Fatalf("overflow prepare returned binding=%v err=%v", binding, err)
	}
	if !strings.Contains(err.Error(), "session state") || !strings.Contains(err.Error(), "cannot be advanced") {
		t.Fatalf("overflow prepare error = %v", err)
	}
	v6b2cAPINoSecrets(t, err.Error(), keys)
	got, readErr := os.ReadFile(path)
	if readErr != nil || !bytes.Equal(got, raw) {
		t.Fatalf("overflow prepare modified state: %q err=%v", got, readErr)
	}
	info, statErr := os.Stat(path)
	if statErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("overflow prepare changed permissions: info=%v err=%v", info, statErr)
	}
}

func TestCLIRestoreSessionBindingHandleDoesNotLeakKeys(t *testing.T) {
	dir := v6b2cAPIEnv(t)
	keys := v6b2cAPIKeysNew(t)
	v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
	binding, err := PrepareCLIRestoreSessionState()
	if err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("%v %+v %#v", binding, binding, binding)
	v6b2cAPINoSecrets(t, text, keys)
	if strings.Contains(text, "authKey") || strings.Contains(text, "encKey") {
		t.Fatalf("binding formatting exposed field names/keys: %s", text)
	}
	var nilBinding *CLIRestoreSessionState
	if err := nilBinding.AdvanceAfterRestoreCommit(); err == nil {
		t.Fatal("nil binding advance succeeded")
	}
}

func TestCLIRestoreSessionBindingRejectsStateJSONRewrittenSameFields(t *testing.T) {
	dir := v6b2cAPIEnv(t)
	keys := v6b2cAPIKeysNew(t)
	v6b2cAPIWriteState(t, dir, v6b2cAPIBytes(t, 2, keys))
	binding, err := PrepareCLIRestoreSessionState()
	if err != nil {
		t.Fatal(err)
	}
	// The binding identifies version/keys/generation; reserializing the same
	// values remains the same legal session state and may advance safely.
	path := v6b2cAPIStatePath(dir)
	var fields map[string]any
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pretty, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := binding.AdvanceAfterRestoreCommit(); err != nil {
		t.Fatalf("same legal state fields rejected: %v", err)
	}
	state, _, _, _ := v6b2cAPIReadState(t, dir)
	if state.Generation != 3 {
		t.Fatalf("generation = %d, want 3", state.Generation)
	}
}
