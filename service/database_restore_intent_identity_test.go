package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func v6b2cIntentEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	return dir
}

func v6b2cIntentID(t *testing.T, raw []byte) string {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decode intent fields: %v", err)
	}
	value, ok := fields["intentId"].(string)
	if !ok || value == "" {
		t.Fatalf("restore intent lacks a per-marker opaque identity: %s", raw)
	}
	return value
}

func TestRestoreIntentClearRejectsSemanticallyEquivalentRewrite(t *testing.T) {
	dir := v6b2cIntentEnv(t)
	intent, err := BeginRestoreIntent(strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, ".s-ui-restore", "intent.json")
	original, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(original, &fields); err != nil {
		t.Fatal(err)
	}
	// Same decoded fields/values, different exact bytes (indentation/order).
	rewritten, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(original, rewritten) {
		t.Fatal("fixture rewrite did not change bytes")
	}
	if err := os.WriteFile(statePath, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(statePath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrPendingRestoreIntent) {
		t.Fatalf("semantically valid rewritten marker not reported pending: %v", err)
	}
	if err := intent.Clear(); err == nil {
		t.Fatal("handle cleared a marker whose exact bytes were rewritten")
	}
	got, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(got, rewritten) {
		t.Fatalf("rewritten marker was modified/removed: %q err=%v", got, err)
	}
	if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrPendingRestoreIntent) {
		t.Fatalf("rewritten marker no longer blocks: %v", err)
	}
}

func TestRestoreIntentIdentityOldHandleAndDuplicateClear(t *testing.T) {
	dir := v6b2cIntentEnv(t)
	fingerprint := strings.Repeat("b", 64)
	first, err := BeginRestoreIntent(fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, ".s-ui-restore", "intent.json")
	firstRaw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	firstID := v6b2cIntentID(t, firstRaw)
	if err := first.Clear(); err != nil {
		t.Fatalf("clear first intent: %v", err)
	}
	second, err := BeginRestoreIntent(fingerprint)
	if err != nil {
		t.Fatalf("begin second intent immediately: %v", err)
	}
	secondRaw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	secondID := v6b2cIntentID(t, secondRaw)
	if firstID == secondID {
		t.Fatalf("two Begin calls reused the same marker identity %q", firstID)
	}
	if bytes.Equal(firstRaw, secondRaw) {
		t.Fatalf("two Begin calls persisted identical marker bytes")
	}
	if err := first.Clear(); err == nil {
		t.Fatal("old handle cleared a newer marker")
	}
	got, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(got, secondRaw) {
		t.Fatalf("old handle modified newer marker: %q err=%v", got, err)
	}
	if err := CheckPendingRestoreIntent(); !errors.Is(err, ErrPendingRestoreIntent) {
		t.Fatalf("newer marker no longer blocks: %v", err)
	}
	if err := second.Clear(); err != nil {
		t.Fatalf("clear newer marker: %v", err)
	}
	if err := second.Clear(); err == nil {
		t.Fatal("duplicate Clear succeeded")
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("marker path remains after clear: %v", err)
	}
}

func TestRestoreIntentClearPreservesUnrelatedDirectoryFiles(t *testing.T) {
	dir := v6b2cIntentEnv(t)
	intent, err := BeginRestoreIntent(strings.Repeat("c", 64))
	if err != nil {
		t.Fatal(err)
	}
	intentDir := filepath.Join(dir, ".s-ui-restore")
	statePath := filepath.Join(intentDir, "intent.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	extraPath := filepath.Join(intentDir, "unrelated.txt")
	extra := []byte("keep-unrelated")
	if err := os.WriteFile(extraPath, extra, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := intent.Clear(); err == nil {
		t.Fatal("clear succeeded with unrelated file in intent directory")
	}
	gotMarker, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(gotMarker, raw) {
		t.Fatalf("clear modified/removed marker although unrelated file exists: %q err=%v", gotMarker, err)
	}
	gotExtra, err := os.ReadFile(extraPath)
	if err != nil || !bytes.Equal(gotExtra, extra) {
		t.Fatalf("clear modified/removed unrelated file: %q err=%v", gotExtra, err)
	}
}
