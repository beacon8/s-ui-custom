package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/service"
)

type v6b2cKeys struct {
	authKey []byte
	encKey  []byte
}

type v6b2cStateDisk struct {
	Version    int    `json:"version"`
	Generation uint64 `json:"generation"`
	AuthKey    string `json:"authKey"`
	EncKey     string `json:"encKey"`
}

func v6b2cNewKeys(t *testing.T) v6b2cKeys {
	t.Helper()
	authKey := make([]byte, 32)
	encKey := make([]byte, 32)
	if _, err := rand.Read(authKey); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(encKey); err != nil {
		t.Fatal(err)
	}
	return v6b2cKeys{authKey: authKey, encKey: encKey}
}

func v6b2cStateBytes(t *testing.T, generation uint64, keys v6b2cKeys) []byte {
	t.Helper()
	raw, err := json.Marshal(v6b2cStateDisk{
		Version:    1,
		Generation: generation,
		AuthKey:    base64.RawStdEncoding.EncodeToString(keys.authKey),
		EncKey:     base64.RawStdEncoding.EncodeToString(keys.encKey),
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func v6b2cSessionStatePath(folder string) string {
	return filepath.Join(folder, ".s-ui-session", "state.json")
}

func v6b2cWriteFileAtomic(t *testing.T, dir, path string, raw []byte) {
	t.Helper()
	tmp, err := os.CreateTemp(dir, ".state-swap-*")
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

func v6b2cWriteSessionState(t *testing.T, folder string, generation uint64, keys v6b2cKeys) []byte {
	t.Helper()
	sessionDir := filepath.Join(folder, ".s-ui-session")
	if err := os.Mkdir(sessionDir, 0o700); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	if err := os.Chmod(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := v6b2cStateBytes(t, generation, keys)
	v6b2cWriteFileAtomic(t, sessionDir, filepath.Join(sessionDir, "state.json"), raw)
	return raw
}

func v6b2cMkdirSession(t *testing.T, folder string) {
	t.Helper()
	sessionDir := filepath.Join(folder, ".s-ui-session")
	if err := os.Mkdir(sessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
}

func v6b2cWriteStateCopy(t *testing.T, generation uint64, keys v6b2cKeys) (string, []byte) {
	t.Helper()
	raw := v6b2cStateBytes(t, generation, keys)
	path := filepath.Join(t.TempDir(), fmt.Sprintf("old-state-%d.json", generation))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, raw
}

func v6b2cSwapHook() {
	action := os.Getenv("SUI_V6B2C_SWAP_ACTION")
	source := os.Getenv("SUI_V6B2C_SWAP_SOURCE")
	fail := func() {
		fmt.Println("SWAP_HOOK_ERROR")
		os.Exit(90)
	}
	sessionDir := filepath.Join(config.GetDBFolderPath(), ".s-ui-session")
	statePath := filepath.Join(sessionDir, "state.json")
	switch action {
	case "replace_state":
		raw, err := os.ReadFile(source)
		if err != nil {
			fail()
		}
		if _, err := os.Lstat(sessionDir); err != nil {
			fail()
		}
		tmp, err := os.CreateTemp(sessionDir, ".swap-*")
		if err != nil {
			fail()
		}
		tmpPath := tmp.Name()
		if _, err := tmp.Write(raw); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			fail()
		}
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			fail()
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			fail()
		}
		if err := os.Rename(tmpPath, statePath); err != nil {
			_ = os.Remove(tmpPath)
			fail()
		}
	case "delete_state":
		if err := os.Remove(statePath); err != nil {
			fail()
		}
	case "delete_session_dir":
		if err := os.Remove(statePath); err != nil {
			fail()
		}
		if err := os.Remove(sessionDir); err != nil {
			fail()
		}
	case "appear_state":
		raw, err := os.ReadFile(source)
		if err != nil {
			fail()
		}
		if err := os.Mkdir(sessionDir, 0o700); err != nil && !os.IsExist(err) {
			fail()
		}
		if _, err := os.Lstat(sessionDir); err != nil {
			fail()
		}
		tmp, err := os.CreateTemp(sessionDir, ".swap-*")
		if err != nil {
			fail()
		}
		tmpPath := tmp.Name()
		if _, err := tmp.Write(raw); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			fail()
		}
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			fail()
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			fail()
		}
		if err := os.Rename(tmpPath, statePath); err != nil {
			_ = os.Remove(tmpPath)
			fail()
		}
	case "appear_empty_dir":
		if err := os.Mkdir(sessionDir, 0o700); err != nil {
			fail()
		}
	default:
		fail()
	}
}

func TestV6B2cSessionBindingHelperProcess(t *testing.T) {
	if os.Getenv("SUI_V6B2C_HELPER_MODE") != "cli-restore-swap" {
		return
	}
	afterCLIRestoreCommittedHook = v6b2cSwapHook
	os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2C_INPUT"), "-yes"}
	ParseCmd()
}

func v6b2cRunSwapCLI(t *testing.T, action, source, backupPath string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestV6B2cSessionBindingHelperProcess$")
	base := make([]string, 0, len(os.Environ())+4)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "SUI_V6B2C_") {
			continue
		}
		base = append(base, item)
	}
	child.Env = append(base,
		"SUI_V6B2C_HELPER_MODE=cli-restore-swap",
		"SUI_V6B2C_SWAP_ACTION="+action,
		"SUI_V6B2C_SWAP_SOURCE="+source,
		"SUI_V6B2C_INPUT="+backupPath,
	)
	out, err := child.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("swap CLI helper timed out: %v output=%s", ctx.Err(), out)
	}
	return string(out), err
}

func v6b2cSafetyBackupPath(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "safety backup: ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "safety backup: "))
		}
	}
	return ""
}

func v6b2cAssertCommittedFailure(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{
		"restore committed",
		"finalization failed",
		"manual verification",
		"do not retry",
		"safety backup:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("committed failure output missing %q: %s", want, out)
		}
	}
	if safetyPath := v6b2cSafetyBackupPath(out); safetyPath == "" {
		t.Errorf("committed failure output lacks safety backup path: %s", out)
	} else if _, err := os.Stat(safetyPath); err != nil {
		t.Errorf("reported safety backup missing: %v", err)
	}
}

func TestV6B2cCLIRestoreNormalGenerationAndRelogin(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		folder := config.GetDBFolderPath()
		keys := v6b2cNewKeys(t)
		v6b2cWriteSessionState(t, folder, 2, keys)
		statePath := v6b2cSessionStatePath(folder)
		preflightRaw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		backupPath := filepath.Join(t.TempDir(), "normal-binding.suibak")
		markerID := v6b2b1SeedBackup(t, backupPath, "normal-before-marker")
		v6b2b1RenameMarker(t, markerID, "normal-after-marker")

		panel1 := v6b2b1StartPanelChild(t)
		_, oldCookie := v6b2b1Login(t, panel1.baseURL)
		if status, msg, raw := v6b2b1CookieReq(t, panel1.baseURL, oldCookie, http.MethodGet, "/api/clients/bootstrap"); status != http.StatusOK || !msg.Success {
			t.Fatalf("generation-2 old cookie not accepted before restore: status=%d body=%s", status, raw)
		}
		panel1.stop(t)

		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err != nil {
			t.Fatalf("normal CLI restore failed: %v output=%s", err, out)
		}
		if !strings.Contains(out, "restore completed") || !strings.Contains(out, "safety backup:") {
			t.Fatalf("normal restore output unexpected: %s", out)
		}
		if got := v6b2b1MarkerName(t, markerID); got != "normal-before-marker" {
			t.Fatalf("normal restore marker = %q", got)
		}
		afterRaw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(afterRaw, preflightRaw) {
			t.Fatalf("normal restore did not rewrite session state")
		}
		var disk v6b2cStateDisk
		if err := json.Unmarshal(afterRaw, &disk); err != nil {
			t.Fatalf("parse advanced state: %v", err)
		}
		if disk.Generation != 3 {
			t.Fatalf("advanced generation = %d, want 3", disk.Generation)
		}
		if disk.AuthKey != base64.RawStdEncoding.EncodeToString(keys.authKey) ||
			disk.EncKey != base64.RawStdEncoding.EncodeToString(keys.encKey) {
			t.Fatalf("advanced state changed keys unexpectedly")
		}
		info, err := os.Stat(statePath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("advanced state permissions wrong: info=%v err=%v", info, err)
		}
		if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore")); !os.IsNotExist(err) {
			t.Fatalf("normal restore left restore intent: %v", err)
		}

		panel2 := v6b2b1StartPanelChild(t)
		if status, msg, raw := v6b2b1CookieReq(t, panel2.baseURL, oldCookie, http.MethodGet, "/api/clients/bootstrap"); status == http.StatusOK && msg.Success {
			t.Fatalf("old generation-2 cookie accepted after normal restore: status=%d body=%s", status, raw)
		}
		_, newCookie := v6b2b1Login(t, panel2.baseURL)
		if newCookie == oldCookie {
			t.Fatalf("fresh login reused old cookie")
		}
		if status, msg, raw := v6b2b1CookieReq(t, panel2.baseURL, newCookie, http.MethodGet, "/api/clients/page?limit=10&q=normal-before-marker"); status != http.StatusOK || !msg.Success || !strings.Contains(string(raw), "normal-before-marker") {
			t.Fatalf("fresh login could not read restored marker: status=%d body=%s", status, raw)
		}
		panel2.stop(t)
	})
}

func TestV6B2cCLIRestoreBindingRollbackSwapFailClosed(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		folder := config.GetDBFolderPath()
		keys := v6b2cNewKeys(t)
		v6b2cWriteSessionState(t, folder, 2, keys)
		statePath := v6b2cSessionStatePath(folder)
		preflightRaw, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		oldCopyPath, oldRaw := v6b2cWriteStateCopy(t, 1, keys)
		backupPath := filepath.Join(t.TempDir(), "rollback-binding.suibak")
		markerID := v6b2b1SeedBackup(t, backupPath, "rollback-before-marker")
		v6b2b1RenameMarker(t, markerID, "rollback-after-marker")

		panel1 := v6b2b1StartPanelChild(t)
		_, oldCookie := v6b2b1Login(t, panel1.baseURL)
		if status, msg, raw := v6b2b1CookieReq(t, panel1.baseURL, oldCookie, http.MethodGet, "/api/clients/bootstrap"); status != http.StatusOK || !msg.Success {
			t.Fatalf("generation-2 old cookie not accepted before restore: status=%d body=%s", status, raw)
		}
		panel1.stop(t)

		out, err := v6b2cRunSwapCLI(t, "replace_state", oldCopyPath, backupPath)
		if err == nil {
			t.Errorf("rollback-swap CLI restore unexpectedly exited success: %s", out)
		}
		v6b2cAssertCommittedFailure(t, out)
		if got := v6b2b1MarkerName(t, markerID); got != "rollback-before-marker" {
			t.Errorf("committed restore did not restore marker: %q", got)
		}
		gotState, readErr := os.ReadFile(statePath)
		if readErr != nil || !bytes.Equal(gotState, oldRaw) {
			t.Errorf("changed generation-1 state was not preserved exactly: %q err=%v", gotState, readErr)
		}
		if bytes.Equal(gotState, preflightRaw) {
			t.Errorf("state file was overwritten back to preflight generation-2 bytes")
		}
		if err := service.CheckPendingRestoreIntent(); !errors.Is(err, service.ErrPendingRestoreIntent) {
			t.Errorf("committed failure did not preserve pending restore intent: %v", err)
		}
		intentPath := filepath.Join(folder, ".s-ui-restore", "intent.json")
		intentBefore, intentReadErr := os.ReadFile(intentPath)
		if intentReadErr != nil {
			t.Errorf("restore intent missing after committed failure: %v", intentReadErr)
		}

		panel2 := v6b2b1StartPanelChild(t)
		status, msg, raw := v6b2b1CookieReq(t, panel2.baseURL, oldCookie, http.MethodGet, "/api/clients/bootstrap")
		panel2.stop(t)
		if status == http.StatusOK && msg.Success {
			t.Errorf("old generation-2 cookie was still accepted after rollback swap: status=%d body=%s", status, raw)
		}

		v6b2b1RenameMarker(t, markerID, "between-retry-marker")
		preRestoreBefore, _ := filepath.Glob(filepath.Join(folder, "pre-restore-*.suibak"))
		retryOut, retryErr := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if retryErr == nil {
			t.Errorf("repeated CLI restore succeeded after committed failure: %s", retryOut)
		}
		if !strings.Contains(retryOut, "intent") || !strings.Contains(retryOut, "manual verification") {
			t.Errorf("repeated CLI restore output lacks intent guidance: %s", retryOut)
		}
		if got := v6b2b1MarkerName(t, markerID); got != "between-retry-marker" {
			t.Errorf("repeated CLI restore wrote database before InitDB block: %q", got)
		}
		preRestoreAfter, _ := filepath.Glob(filepath.Join(folder, "pre-restore-*.suibak"))
		if len(preRestoreAfter) != len(preRestoreBefore) {
			t.Errorf("repeated CLI restore created safety backups: %d -> %d", len(preRestoreBefore), len(preRestoreAfter))
		}
		intentAfter, readIntentErr := os.ReadFile(intentPath)
		if intentReadErr == nil && (readIntentErr != nil || !bytes.Equal(intentBefore, intentAfter)) {
			t.Errorf("repeated CLI restore changed intent: %q err=%v", intentAfter, readIntentErr)
		}
		stateAfter, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(stateAfter, oldRaw) {
			t.Errorf("state changed during blocked retry: %q err=%v", stateAfter, err)
		}
	})
}

type v6b2cMismatchCase struct {
	name           string
	setup          func(t *testing.T, folder string, keys v6b2cKeys) (action, source string, expectedRaw []byte, expectFile, expectDir bool)
	expectEmptyDir bool
}

func TestV6B2cCLIRestoreSessionBindingMismatchCases(t *testing.T) {
	cases := []v6b2cMismatchCase{
		{
			name: "higher_generation_same_keys",
			setup: func(t *testing.T, folder string, keys v6b2cKeys) (string, string, []byte, bool, bool) {
				v6b2cWriteSessionState(t, folder, 2, keys)
				source, raw := v6b2cWriteStateCopy(t, 3, keys)
				return "replace_state", source, raw, true, true
			},
		},
		{
			name: "changed_keys_same_generation",
			setup: func(t *testing.T, folder string, keys v6b2cKeys) (string, string, []byte, bool, bool) {
				v6b2cWriteSessionState(t, folder, 2, keys)
				other := v6b2cNewKeys(t)
				source, raw := v6b2cWriteStateCopy(t, 2, other)
				return "replace_state", source, raw, true, true
			},
		},
		{
			name: "existing_state_removed_file",
			setup: func(t *testing.T, folder string, keys v6b2cKeys) (string, string, []byte, bool, bool) {
				v6b2cWriteSessionState(t, folder, 2, keys)
				return "delete_state", "", nil, false, true
			},
		},
		{
			name: "existing_state_removed_directory",
			setup: func(t *testing.T, folder string, keys v6b2cKeys) (string, string, []byte, bool, bool) {
				v6b2cWriteSessionState(t, folder, 2, keys)
				return "delete_session_dir", "", nil, false, false
			},
		},
		{
			name: "missing_state_then_state_appears",
			setup: func(t *testing.T, folder string, keys v6b2cKeys) (string, string, []byte, bool, bool) {
				other := v6b2cNewKeys(t)
				source, raw := v6b2cWriteStateCopy(t, 1, other)
				return "appear_state", source, raw, true, true
			},
		},
		{
			name: "missing_directory_then_empty_directory_appears",
			setup: func(t *testing.T, folder string, keys v6b2cKeys) (string, string, []byte, bool, bool) {
				return "appear_empty_dir", "", nil, false, true
			},
			expectEmptyDir: true,
		},
		{
			name: "existing_empty_directory_then_state_appears",
			setup: func(t *testing.T, folder string, keys v6b2cKeys) (string, string, []byte, bool, bool) {
				v6b2cMkdirSession(t, folder)
				other := v6b2cNewKeys(t)
				source, raw := v6b2cWriteStateCopy(t, 1, other)
				return "appear_state", source, raw, true, true
			},
		},
	}
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				folder := t.TempDir()
				t.Setenv("SUI_DB_FOLDER", folder)
				keys := v6b2cNewKeys(t)
				action, source, expectedRaw, expectFile, expectDir := tc.setup(t, folder, keys)
				backupPath := filepath.Join(t.TempDir(), tc.name+".suibak")
				markerID := v6b2b1SeedBackup(t, backupPath, "case-before-marker")
				v6b2b1RenameMarker(t, markerID, "case-after-marker")

				out, err := v6b2cRunSwapCLI(t, action, source, backupPath)
				if err == nil {
					t.Errorf("mismatch CLI restore unexpectedly exited success: %s", out)
				}
				v6b2cAssertCommittedFailure(t, out)
				if got := v6b2b1MarkerName(t, markerID); got != "case-before-marker" {
					t.Errorf("committed restore did not restore marker: %q", got)
				}
				statePath := v6b2cSessionStatePath(folder)
				if expectFile {
					got, err := os.ReadFile(statePath)
					if err != nil || !bytes.Equal(got, expectedRaw) {
						t.Errorf("changed session state was not preserved exactly: %q err=%v", got, err)
					}
				} else if _, err := os.Lstat(statePath); !os.IsNotExist(err) {
					t.Errorf("session state unexpectedly exists/recreated: %v", err)
				}
				sessionDir := filepath.Join(folder, ".s-ui-session")
				dirInfo, dirErr := os.Lstat(sessionDir)
				if expectDir {
					if dirErr != nil || !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o700 {
						t.Errorf("session dir was not preserved as safe 0700 dir: info=%v err=%v", dirInfo, dirErr)
					}
					if tc.expectEmptyDir {
						entries, err := os.ReadDir(sessionDir)
						if err != nil || len(entries) != 0 {
							t.Errorf("appeared empty session dir was modified: entries=%v err=%v", entries, err)
						}
					}
				} else if !os.IsNotExist(dirErr) {
					t.Errorf("session dir unexpectedly recreated/present: %v", dirErr)
				}
				if err := service.CheckPendingRestoreIntent(); !errors.Is(err, service.ErrPendingRestoreIntent) {
					t.Errorf("committed failure did not preserve pending restore intent: %v", err)
				}
				intentPath := filepath.Join(folder, ".s-ui-restore", "intent.json")
				intentBefore, intentErr := os.ReadFile(intentPath)
				if intentErr != nil {
					t.Errorf("restore intent missing after committed failure: %v", intentErr)
				}

				v6b2b1RenameMarker(t, markerID, "between-retry-marker")
				preRestoreBefore, _ := filepath.Glob(filepath.Join(folder, "pre-restore-*.suibak"))
				retryOut, retryErr := v6b2b1RunCLI(t, "cli-restore", backupPath)
				if retryErr == nil {
					t.Errorf("repeated CLI restore succeeded after committed failure: %s", retryOut)
				}
				if !strings.Contains(retryOut, "intent") || !strings.Contains(retryOut, "manual verification") {
					t.Errorf("repeated CLI restore output lacks intent guidance: %s", retryOut)
				}
				if got := v6b2b1MarkerName(t, markerID); got != "between-retry-marker" {
					t.Errorf("repeated CLI restore wrote database before InitDB block: %q", got)
				}
				preRestoreAfter, _ := filepath.Glob(filepath.Join(folder, "pre-restore-*.suibak"))
				if len(preRestoreAfter) != len(preRestoreBefore) {
					t.Errorf("repeated CLI restore created safety backups: %d -> %d", len(preRestoreBefore), len(preRestoreAfter))
				}
				if intentErr == nil {
					intentAfter, readErr := os.ReadFile(intentPath)
					if readErr != nil || !bytes.Equal(intentBefore, intentAfter) {
						t.Errorf("repeated CLI restore changed intent: %q err=%v", intentAfter, readErr)
					}
				}
				if expectFile {
					got, err := os.ReadFile(statePath)
					if err != nil || !bytes.Equal(got, expectedRaw) {
						t.Errorf("state changed during blocked retry: %q err=%v", got, err)
					}
				}
			})
		}
	})
}

func TestV6B2cCLIRestoreGenerationOverflowRejectedBeforeWrite(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		folder := config.GetDBFolderPath()
		keys := v6b2cNewKeys(t)
		v6b2cWriteSessionState(t, folder, math.MaxUint64, keys)
		statePath := v6b2cSessionStatePath(folder)
		stateBefore, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		backupPath := filepath.Join(t.TempDir(), "overflow.suibak")
		markerID := v6b2b1SeedBackup(t, backupPath, "overflow-before-marker")
		v6b2b1RenameMarker(t, markerID, "overflow-after-marker")

		out, err := v6b2b1RunCLI(t, "cli-restore", backupPath)
		if err == nil {
			t.Fatalf("overflow restore unexpectedly succeeded: %s", out)
		}
		for _, want := range []string{"restore failed:", "session state", "cannot be advanced"} {
			if !strings.Contains(out, want) {
				t.Errorf("overflow rejection output missing %q: %s", want, out)
			}
		}
		if got := v6b2b1MarkerName(t, markerID); got != "overflow-after-marker" {
			t.Errorf("overflow restore wrote database before rejecting: marker=%q", got)
		}
		stateAfter, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(stateBefore, stateAfter) {
			t.Errorf("overflow restore modified session state: %q err=%v", stateAfter, err)
		}
		preRestore, _ := filepath.Glob(filepath.Join(folder, "pre-restore-*.suibak"))
		if len(preRestore) != 0 {
			t.Errorf("overflow restore created safety backup: %v", preRestore)
		}
		if _, err := os.Stat(filepath.Join(folder, ".s-ui-restore")); !os.IsNotExist(err) {
			t.Errorf("overflow restore created restore intent: %v", err)
		}
		if err := service.CheckPendingRestoreIntent(); err != nil {
			t.Errorf("overflow restore left pending intent: %v", err)
		}
	})
}
