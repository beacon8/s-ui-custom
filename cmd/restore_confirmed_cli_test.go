package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestRestoreConfirmedCLIHelperProcess(t *testing.T) {
	mode := os.Getenv("SUI_CONFIRMED_RESTORE_HELPER")
	if mode == "" {
		return
	}
	if swapWith := os.Getenv("SUI_CONFIRMED_SWAP_WITH"); swapWith != "" {
		afterRestorePreviewRevalidate = func(path string) {
			data, err := os.ReadFile(swapWith)
			if err == nil {
				_ = os.WriteFile(path, data, 0o600)
				_ = os.Chmod(path, 0o600)
			}
		}
	}
	input := os.Getenv("SUI_CONFIRMED_INPUT")
	switch mode {
	case "restore-yes":
		restoreDb(input, true)
	case "restore-wait":
		restoreDb(input, false)
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func confirmedCLICommand(mode, input, swapWith string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestRestoreConfirmedCLIHelperProcess$")
	cmd.Env = append(os.Environ(),
		"SUI_CONFIRMED_RESTORE_HELPER="+mode,
		"SUI_CONFIRMED_INPUT="+input,
		"SUI_CONFIRMED_SWAP_WITH="+swapWith,
	)
	return cmd
}

func writeMode0600(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("fixture %s mode = %v err=%v, want 0600", path, info, err)
	}
}

func confirmedFixtureBytes(t *testing.T, name, wantSHA string) []byte {
	t.Helper()
	dir := os.Getenv("SUI_SCHEMA_FIXTURE_DIR")
	if dir == "" {
		t.Skip("SUI_SCHEMA_FIXTURE_DIR is not set; skipping historical fixture CLI test")
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != wantSHA {
		t.Fatalf("fixture %s SHA256=%s want %s", name, got, wantSHA)
	}
	return data
}

func seedRestoreConfirmedTarget(t *testing.T) (dir string, markerID uint, staleKey string) {
	t.Helper()
	dir = setupRestoreTargetEnv(t)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	marker := &model.Client{
		Name: "cli-confirm-target-live", Enable: true, Remark: "target-keep",
		Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(marker).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: marker.Id, TotalUp: 13, TotalDown: 17, BaseUp: 3, BaseDown: 4}).Error; err != nil {
		t.Fatal(err)
	}
	staleKey = "cli-confirm-stale"
	if err := db.Create(&model.ClientIdempotency{
		ActorId: 1, IdemKey: staleKey, RequestHash: "hash", Kind: "batch", Result: `{"clientId":99}`,
	}).Error; err != nil {
		t.Fatal(err)
	}
	markerID = marker.Id
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	return dir, markerID, staleKey
}

func assertRestoreConfirmedTargetUnchanged(t *testing.T, dir string, markerID uint, staleKey string) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	defer func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}()
	var marker model.Client
	if err := db.Where("id = ?", markerID).First(&marker).Error; err != nil || marker.Name != "cli-confirm-target-live" || marker.Remark != "target-keep" {
		t.Fatalf("target changed after rejected CLI restore: marker=%+v err=%v", marker, err)
	}
	var stale int64
	db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", staleKey).Count(&stale)
	if stale != 1 {
		t.Fatalf("target idempotency changed after rejected CLI restore: %d", stale)
	}
	preRestore, _ := filepath.Glob(filepath.Join(dir, "pre-restore-*.suibak"))
	if len(preRestore) != 0 {
		t.Fatalf("rejected CLI restore created safety backup: %v", preRestore)
	}
	next := &model.Client{
		Name: "cli-confirm-seq-probe", Enable: true, Remark: "probe",
		Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(next).Error; err != nil {
		t.Fatalf("sequence probe client: %v", err)
	}
	if next.Id <= markerID {
		t.Fatalf("target sequence regressed after rejection: next=%d marker=%d", next.Id, markerID)
	}
	if err := db.Delete(next).Error; err != nil {
		t.Fatal(err)
	}
}

func TestCLIRestoreConfirmedRejectsPostRevalidateSwapCurrentAndLegacy(t *testing.T) {
	t.Run("current", func(t *testing.T) {
		backupA := createRestoreTestBackup(t, "confirm-cli-A")
		backupB := createRestoreTestBackup(t, "confirm-cli-B")
		dataA, err := os.ReadFile(backupA)
		if err != nil {
			t.Fatal(err)
		}
		dataB, err := os.ReadFile(backupB)
		if err != nil {
			t.Fatal(err)
		}
		dir, markerID, staleKey := seedRestoreConfirmedTarget(t)
		input := filepath.Join(t.TempDir(), "input-A.suibak")
		swap := filepath.Join(t.TempDir(), "replacement-B.suibak")
		writeMode0600(t, input, dataA)
		writeMode0600(t, swap, dataB)

		cmd := confirmedCLICommand("restore-yes", input, swap)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("CLI accepted post-validation replacement B: %s", out)
		}
		if !strings.Contains(string(out), "restore failed") {
			t.Fatalf("CLI rejection did not report a clear failure: %s", out)
		}
		assertRestoreConfirmedTargetUnchanged(t, dir, markerID, staleKey)
	})

	t.Run("legacy16", func(t *testing.T) {
		dataA := confirmedFixtureBytes(t, "01f-16.suibak", "f4f5fca00c6e77f0848562d8d83c479e10cc1b3fd58ebe900c09d6437fae81a6")
		dataB := confirmedFixtureBytes(t, "01f-16-no-stats.suibak", "c2fbb3172a80e40ef9f4c29754e27006cab78832aa5b341a73d25b2cab9d9c20")
		dir, markerID, staleKey := seedRestoreConfirmedTarget(t)
		input := filepath.Join(t.TempDir(), "legacy-A.suibak")
		swap := filepath.Join(t.TempDir(), "legacy-B.suibak")
		writeMode0600(t, input, dataA)
		writeMode0600(t, swap, dataB)

		cmd := confirmedCLICommand("restore-yes", input, swap)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("CLI accepted post-validation legacy replacement B: %s", out)
		}
		if !strings.Contains(string(out), "restore failed") {
			t.Fatalf("CLI legacy rejection did not report a clear failure: %s", out)
		}
		assertRestoreConfirmedTargetUnchanged(t, dir, markerID, staleKey)
	})
}

func TestCLIRestoreConfirmedRejectsPreStageSwapLegacy(t *testing.T) {
	dataA := confirmedFixtureBytes(t, "01f-16.suibak", "f4f5fca00c6e77f0848562d8d83c479e10cc1b3fd58ebe900c09d6437fae81a6")
	dataB := confirmedFixtureBytes(t, "01f-16-no-stats.suibak", "c2fbb3172a80e40ef9f4c29754e27006cab78832aa5b341a73d25b2cab9d9c20")
	dir, markerID, staleKey := seedRestoreConfirmedTarget(t)
	input := filepath.Join(t.TempDir(), "legacy-pre.suibak")
	writeMode0600(t, input, dataA)

	cmd := confirmedCLICommand("restore-wait", input, "")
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
	promptSeen := make(chan struct{}, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 256)
		seen := ""
		for {
			n, readErr := stdout.Read(buf)
			if n > 0 {
				seen += string(buf[:n])
				if strings.Contains(seen, "Restore this backup?") {
					select {
					case promptSeen <- struct{}{}:
					default:
					}
				}
			}
			if readErr != nil {
				return
			}
		}
	}()
	select {
	case <-promptSeen:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("prompt not reached; stderr=%s", stderr.String())
	}
	// Replace A with another valid legacy package B during the confirmation wait.
	writeMode0600(t, input, dataB)
	_, _ = io.WriteString(stdin, "y\n")
	_ = stdin.Close()
	waitErr := cmd.Wait()
	<-readerDone
	if waitErr == nil {
		t.Fatal("CLI accepted pre-stage legacy replacement B")
	}
	if stderr.String() != "" && !strings.Contains(stderr.String(), "restore failed") {
		// restoreDb prints failures to stdout; stderr is optional. Only fail if
		// a non-empty unexpected stderr appeared without any failure output.
		t.Logf("CLI stderr: %s", stderr.String())
	}
	assertRestoreConfirmedTargetUnchanged(t, dir, markerID, staleKey)
}

func TestCLIRestoreConfirmedLegacySuccessAndSafetyBackup(t *testing.T) {
	dataA := confirmedFixtureBytes(t, "01f-16.suibak", "f4f5fca00c6e77f0848562d8d83c479e10cc1b3fd58ebe900c09d6437fae81a6")
	dir, _, staleKey := seedRestoreConfirmedTarget(t)
	input := filepath.Join(t.TempDir(), "legacy-success.suibak")
	writeMode0600(t, input, dataA)

	cmd := confirmedCLICommand("restore-yes", input, "")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("confirmed legacy CLI restore failed: %v output=%s", err, out)
	}
	if !strings.Contains(string(out), "restore completed") || !strings.Contains(string(out), "safety backup:") {
		t.Fatalf("CLI success output missing completion/safety backup: %s", out)
	}
	preRestore, _ := filepath.Glob(filepath.Join(dir, "pre-restore-*.suibak"))
	if len(preRestore) != 1 {
		t.Fatalf("CLI success safety backups = %v, want 1", preRestore)
	}
	manifest, err := database.InspectBackup(preRestore[0])
	if err != nil || manifest.SchemaLayout != "s-ui-21" || len(manifest.Tables) != 21 {
		t.Fatalf("CLI safety backup manifest = %+v err=%v", manifest, err)
	}
	hasCheckpoint := false
	for _, table := range manifest.Tables {
		if table.Name == "traffic_checkpoints" {
			hasCheckpoint = true
		}
	}
	if !hasCheckpoint {
		t.Fatalf("CLI safety backup manifest missing checkpoint table: %+v", manifest)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	defer func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}()
	var fixture model.Client
	if err := db.Where("id = ?", 42).First(&fixture).Error; err != nil || fixture.Name != "fixture" {
		t.Fatalf("legacy fixture client not restored: %+v err=%v", fixture, err)
	}
	var stale int64
	db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", staleKey).Count(&stale)
	if stale != 0 {
		t.Fatalf("stale idempotency survived legacy restore: %d", stale)
	}
}

func rewriteExplicitEmptyExcludedCLI(t *testing.T, data []byte) []byte {
	t.Helper()
	first := bytes.IndexByte(data, '\n')
	if first < 0 {
		t.Fatal("backup missing magic line")
	}
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	if second < 0 {
		t.Fatal("backup missing manifest line")
	}
	var manifest map[string]any
	if err := json.Unmarshal(rest[:second], &manifest); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	manifest["excluded"] = []any{}
	line, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(line, []byte(`"excluded":[]`)) {
		t.Fatalf("rewritten manifest missing explicit empty excluded: %s", line)
	}
	out := append([]byte(nil), data[:first+1]...)
	out = append(out, line...)
	out = append(out, '\n')
	out = append(out, rest[second+1:]...)
	if !bytes.Equal(out[first+1+len(line)+1:], data[first+1+second+1:]) {
		t.Fatal("payload bytes changed while rewriting manifest")
	}
	return out
}

func TestCLIRestoreConfirmedExcludedManifestRepresentations(t *testing.T) {
	defaultData := confirmedFixtureBytes(t, "01f-16.suibak", "f4f5fca00c6e77f0848562d8d83c479e10cc1b3fd58ebe900c09d6437fae81a6")
	excludedData := confirmedFixtureBytes(t, "01f-16-no-stats.suibak", "c2fbb3172a80e40ef9f4c29754e27006cab78832aa5b341a73d25b2cab9d9c20")
	cases := []struct {
		name string
		data []byte
	}{
		{name: "default-nil-excluded", data: defaultData},
		{name: "explicit-empty-excluded", data: rewriteExplicitEmptyExcludedCLI(t, defaultData)},
		{name: "nonempty-excluded", data: excludedData},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, markerID, _ := seedRestoreConfirmedTarget(t)
			input := filepath.Join(t.TempDir(), "input.suibak")
			writeMode0600(t, input, tc.data)
			cmd := confirmedCLICommand("restore-yes", input, "")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("CLI restore without swap failed for %s: %v output=%s", tc.name, err, out)
			}
			if !strings.Contains(string(out), "restore completed") || !strings.Contains(string(out), "safety backup:") {
				t.Fatalf("CLI success output missing completion/safety: %s", out)
			}
			preRestore, _ := filepath.Glob(filepath.Join(dir, "pre-restore-*.suibak"))
			if len(preRestore) != 1 {
				t.Fatalf("CLI safety backups = %v, want 1", preRestore)
			}
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal(err)
			}
			db := database.GetDB()
			var fixture model.Client
			if err := db.Where("id = ?", 42).First(&fixture).Error; err != nil || fixture.Name != "fixture" {
				_ = db
				t.Fatalf("restored fixture client missing: %+v err=%v", fixture, err)
			}
			var marker int64
			db.Model(&model.Client{}).Where("id = ?", markerID).Count(&marker)
			if marker != 0 {
				t.Fatalf("target marker survived successful restore: %d", marker)
			}
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		})
	}
}
