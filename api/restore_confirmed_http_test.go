package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func buildCurrentBackupForConfirmTest(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := database.BuildBackup(&buf, ""); err != nil {
		t.Fatalf("BuildBackup: %v", err)
	}
	return buf.Bytes()
}

func createConfirmTargetSentinel(t *testing.T) (uint, string) {
	t.Helper()
	db := database.GetDB()
	marker := &model.Client{
		Name: "confirm-target-live", Enable: true, Remark: "target-keep",
		Config: jsonRaw(`{}`), Inbounds: jsonRaw(`[]`), Links: jsonRaw(`[]`),
	}
	if err := db.Create(marker).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: marker.Id, TotalUp: 13, TotalDown: 17, BaseUp: 3, BaseDown: 4}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientIdempotency{
		ActorId: 1, IdemKey: "confirm-stale", RequestHash: "hash", Kind: "batch", Result: `{"clientId":99}`,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return marker.Id, "confirm-stale"
}

func jsonRaw(s string) []byte { return []byte(s) }

func assertConfirmTargetUnchanged(t *testing.T, markerID uint, staleKey, uploadID string, preRestoreBefore []string) {
	t.Helper()
	db := database.GetDB()
	var marker model.Client
	if err := db.Where("id = ?", markerID).First(&marker).Error; err != nil || marker.Name != "confirm-target-live" || marker.Remark != "target-keep" {
		t.Fatalf("target changed after rejected confirm: marker=%+v err=%v", marker, err)
	}
	var stale int64
	db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", staleKey).Count(&stale)
	if stale != 1 {
		t.Fatalf("target idempotency changed after rejected confirm: %d", stale)
	}
	var dbFile string
	_ = db.Raw("SELECT COALESCE(file, '') FROM pragma_database_list WHERE name = 'main'").Scan(&dbFile).Error
	if dbFile != "" {
		after, _ := filepath.Glob(filepath.Join(filepath.Dir(dbFile), "pre-restore-*.suibak"))
		if len(after) != len(preRestoreBefore) {
			t.Fatalf("rejected confirm changed safety backups: before=%v after=%v", preRestoreBefore, after)
		}
	}
	next := &model.Client{
		Name: "confirm-seq-probe", Enable: true, Remark: "probe",
		Config: jsonRaw(`{}`), Inbounds: jsonRaw(`[]`), Links: jsonRaw(`[]`),
	}
	if err := db.Create(next).Error; err != nil {
		t.Fatalf("sequence probe client: %v", err)
	}
	if next.Id <= markerID {
		t.Fatalf("target sequence did not stay above marker: next=%d marker=%d", next.Id, markerID)
	}
	if err := db.Delete(next).Error; err != nil {
		t.Fatal(err)
	}
	pendingRestoreMu.Lock()
	_, stillPending := pendingRestores[uploadID]
	pendingRestoreMu.Unlock()
	if stillPending {
		t.Fatal("rejected confirm left upload pending")
	}
}

func apiManifestHasTable(m database.BackupManifest, name string) bool {
	for _, table := range m.Tables {
		if table.Name == name {
			return true
		}
	}
	return false
}

func runCookieRestoreSwapCase(t *testing.T, aBytes, bBytes []byte, wantTables int, wantLayout string, stage string) {
	t.Helper()
	srv, client := iv5StartAPIServer(t)
	iv5LoginReal(t, srv, client, "admin", "admin")
	db := database.GetDB()
	markerID, staleKey := createConfirmTargetSentinel(t)
	var dbFile string
	_ = db.Raw("SELECT COALESCE(file, '') FROM pragma_database_list WHERE name = 'main'").Scan(&dbFile).Error
	var beforeSafety []string
	if dbFile != "" {
		beforeSafety, _ = filepath.Glob(filepath.Join(filepath.Dir(dbFile), "pre-restore-*.suibak"))
	}

	status, previewMsg, previewRaw := iv5MultipartUpload(t, client, srv.URL, "backup", "A.suibak", aBytes, "/api/restorePreview")
	if status != http.StatusOK || !previewMsg.Success {
		t.Fatalf("preview A status=%d body=%s", status, previewRaw)
	}
	var preview struct {
		UploadID   string                  `json:"uploadId"`
		Compatible bool                    `json:"compatible"`
		Manifest   database.BackupManifest `json:"manifest"`
	}
	iv5DecodeObj(t, previewMsg, &preview)
	if preview.UploadID == "" || !preview.Compatible {
		t.Fatalf("preview response = %+v", preview)
	}
	if wantLayout != "" && preview.Manifest.SchemaLayout != wantLayout {
		t.Fatalf("preview layout=%q want %q", preview.Manifest.SchemaLayout, wantLayout)
	}
	if wantLayout == "s-ui-22" && !apiManifestHasTable(preview.Manifest, "traffic_checkpoints") {
		t.Fatalf("preview manifest missing checkpoint table: %+v", preview.Manifest)
	}
	if wantTables > 0 && len(preview.Manifest.Tables) != wantTables {
		t.Fatalf("preview tables=%d want %d", len(preview.Manifest.Tables), wantTables)
	}

	switch stage {
	case "before_confirm":
		pendingRestoreMu.Lock()
		pending, ok := pendingRestores[preview.UploadID]
		path := pending.path
		pendingRestoreMu.Unlock()
		if !ok {
			t.Fatal("pending restore missing before replace")
		}
		if err := os.WriteFile(path, bBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
	case "after_revalidate":
		afterRestorePreviewRevalidate = func(path string) {
			_ = os.WriteFile(path, bBytes, 0o600)
		}
		defer func() { afterRestorePreviewRevalidate = nil }()
	default:
		t.Fatalf("unknown stage %q", stage)
	}

	status, confirmMsg, confirmRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
	afterRestorePreviewRevalidate = nil
	if status != http.StatusOK || confirmMsg.Success {
		t.Fatalf("replaced backup confirm status=%d success=%v body=%s", status, confirmMsg.Success, confirmRaw)
	}
	assertConfirmTargetUnchanged(t, markerID, staleKey, preview.UploadID, beforeSafety)

	// Consumed one-time confirmation cannot be replayed.
	_, repeatMsg, repeatRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
	if repeatMsg.Success {
		t.Fatalf("repeated confirm succeeded after rejection: %s", repeatRaw)
	}
}

func TestCookieHTTPRestoreConfirmedRejectsReplacementAtOuterBoundary(t *testing.T) {
	// Current 21-table packages A/B (same backend/version/layout, different content).
	srvSeed, clientSeed := iv5StartAPIServer(t)
	iv5LoginReal(t, srvSeed, clientSeed, "admin", "admin")
	db := database.GetDB()
	a := &model.Client{Name: "confirm-package-A", Enable: true, Remark: "package-A", Config: jsonRaw(`{}`), Inbounds: jsonRaw(`[]`), Links: jsonRaw(`[]`)}
	if err := db.Create(a).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: a.Id, TotalUp: 21}).Error; err != nil {
		t.Fatal(err)
	}
	currentA := buildCurrentBackupForConfirmTest(t)
	if err := db.Where("client_id = ?", a.Id).Delete(&model.ClientUsage{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(a).Error; err != nil {
		t.Fatal(err)
	}
	b := &model.Client{Name: "confirm-package-B", Enable: true, Remark: "package-B", Config: jsonRaw(`{}`), Inbounds: jsonRaw(`[]`), Links: jsonRaw(`[]`)}
	if err := db.Create(b).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: b.Id, TotalUp: 22}).Error; err != nil {
		t.Fatal(err)
	}
	currentB := buildCurrentBackupForConfirmTest(t)
	// Leave the seed server/DB isolated for the actual subtests.
	_ = srvSeed
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}

	legacyA := iv5Fixture(t, "01f-16.suibak", iv5Fixture16SHA)
	legacyB := iv5Fixture(t, "01f-16-no-stats.suibak", iv5Fixture16NoStatsSHA)

	for _, tc := range []struct {
		name       string
		a, b       []byte
		wantTables int
		wantLayout string
	}{
		{name: "current", a: currentA, b: currentB, wantTables: 22, wantLayout: "s-ui-22"},
		{name: "legacy16", a: legacyA, b: legacyB, wantTables: 16, wantLayout: ""},
	} {
		for _, stage := range []string{"before_confirm", "after_revalidate"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				runCookieRestoreSwapCase(t, tc.a, tc.b, tc.wantTables, tc.wantLayout, stage)
			})
		}
	}
}

func TestCookieHTTPRestoreConfirmedBusyKeepsPreviewAndTargetUnchanged(t *testing.T) {
	srv, client := iv5StartAPIServer(t)
	iv5LoginReal(t, srv, client, "admin", "admin")
	db := database.GetDB()
	markerID, staleKey := createConfirmTargetSentinel(t)
	backup := buildCurrentBackupForConfirmTest(t)

	status, previewMsg, previewRaw := iv5MultipartUpload(t, client, srv.URL, "backup", "busy.suibak", backup, "/api/restorePreview")
	if status != http.StatusOK || !previewMsg.Success {
		t.Fatalf("preview failed: status=%d body=%s", status, previewRaw)
	}
	var preview struct {
		UploadID   string                  `json:"uploadId"`
		Compatible bool                    `json:"compatible"`
		Manifest   database.BackupManifest `json:"manifest"`
	}
	iv5DecodeObj(t, previewMsg, &preview)

	release := make(chan struct{})
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- service.WithDatabaseOperation(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started
	_, busyMsg, busyRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if busyMsg.Success || !strings.Contains(busyMsg.Msg, "another database operation is in progress") {
		t.Fatalf("busy confirm body=%s", busyRaw)
	}
	pendingRestoreMu.Lock()
	_, stillPending := pendingRestores[preview.UploadID]
	pendingRestoreMu.Unlock()
	if !stillPending {
		t.Fatal("busy confirm consumed preview")
	}
	// Cancel/expire path: target must remain unchanged and no restore occurs.
	expirePendingRestore(preview.UploadID)
	_ = staleKey
	var marker model.Client
	if err := db.Where("id = ?", markerID).First(&marker).Error; err != nil || marker.Name != "confirm-target-live" {
		t.Fatalf("busy/expire changed target: %+v err=%v", marker, err)
	}
	// Reusing the expired upload id is rejected.
	_, afterExpire, afterRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
	if afterExpire.Success {
		t.Fatalf("expired upload confirmed: %s", afterRaw)
	}
}

func TestCookieHTTPRestoreConfirmedCurrentSuccessAndSafetyBackup(t *testing.T) {
	srv, client := iv5StartAPIServer(t)
	iv5LoginReal(t, srv, client, "admin", "admin")
	db := database.GetDB()
	// Build a valid current package containing a distinctive client.
	pkgClient := &model.Client{Name: "confirmed-current-A", Enable: true, Remark: "package-A", Config: jsonRaw(`{}`), Inbounds: jsonRaw(`[]`), Links: jsonRaw(`[]`)}
	if err := db.Create(pkgClient).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: pkgClient.Id, TotalUp: 31}).Error; err != nil {
		t.Fatal(err)
	}
	backup := buildCurrentBackupForConfirmTest(t)
	if err := db.Where("client_id = ?", pkgClient.Id).Delete(&model.ClientUsage{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(pkgClient).Error; err != nil {
		t.Fatal(err)
	}
	markerID, staleKey := createConfirmTargetSentinel(t)
	var dbFile string
	_ = db.Raw("SELECT COALESCE(file, '') FROM pragma_database_list WHERE name = 'main'").Scan(&dbFile).Error

	status, previewMsg, previewRaw := iv5MultipartUpload(t, client, srv.URL, "backup", "current.suibak", backup, "/api/restorePreview")
	if status != http.StatusOK || !previewMsg.Success {
		t.Fatalf("preview failed: status=%d body=%s", status, previewRaw)
	}
	var preview struct {
		UploadID   string                  `json:"uploadId"`
		Compatible bool                    `json:"compatible"`
		Manifest   database.BackupManifest `json:"manifest"`
	}
	iv5DecodeObj(t, previewMsg, &preview)
	if preview.UploadID == "" || !preview.Compatible || preview.Manifest.SchemaLayout != "s-ui-22" || !apiManifestHasTable(preview.Manifest, "traffic_checkpoints") {
		t.Fatalf("preview = %+v", preview)
	}
	status, confirmMsg, confirmRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
	if status != http.StatusOK || !confirmMsg.Success {
		t.Fatalf("confirm failed: status=%d body=%s", status, confirmRaw)
	}
	var confirmed struct {
		SafetyBackup string                  `json:"safetyBackup"`
		Manifest     database.BackupManifest `json:"manifest"`
	}
	iv5DecodeObj(t, confirmMsg, &confirmed)
	if confirmed.SafetyBackup == "" {
		t.Fatalf("confirm response missing safety backup: %s", confirmRaw)
	}
	if _, err := os.Stat(confirmed.SafetyBackup); err != nil {
		t.Fatalf("safety backup missing: %v", err)
	}
	safetyManifest, err := database.InspectBackup(confirmed.SafetyBackup)
	if err != nil || safetyManifest.SchemaLayout != "s-ui-22" || len(safetyManifest.Tables) != 22 || !apiManifestHasTable(*safetyManifest, "traffic_checkpoints") {
		t.Fatalf("safety backup manifest = %+v err=%v", safetyManifest, err)
	}
	if confirmed.Manifest.SchemaLayout != "s-ui-22" || len(confirmed.Manifest.Tables) != 22 || !apiManifestHasTable(confirmed.Manifest, "traffic_checkpoints") {
		t.Fatalf("confirmed manifest = %+v", confirmed.Manifest)
	}
	var restored model.Client
	if err := db.Where("name = ?", "confirmed-current-A").First(&restored).Error; err != nil {
		t.Fatalf("package A client not restored: %v", err)
	}
	var marker int64
	db.Model(&model.Client{}).Where("id = ?", markerID).Count(&marker)
	if marker != 0 {
		t.Fatal("target sentinel survived successful restore")
	}
	var stale int64
	db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", staleKey).Count(&stale)
	if stale != 0 {
		t.Fatal("target stale idempotency survived successful restore")
	}
	if dbFile != "" {
		// Safety backup was written next to the live SQLite file.
		if _, err := os.Stat(confirmed.SafetyBackup); err != nil {
			t.Fatalf("safety backup path %s: %v", confirmed.SafetyBackup, err)
		}
	}
}

func rewriteExplicitEmptyExcludedHTTP(t *testing.T, data []byte) []byte {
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

func TestCookieHTTPRestoreConfirmedExcludedManifestRepresentations(t *testing.T) {
	defaultData := iv5Fixture(t, "01f-16.suibak", iv5Fixture16SHA)
	excludedData := iv5Fixture(t, "01f-16-no-stats.suibak", iv5Fixture16NoStatsSHA)
	cases := []struct {
		name string
		data []byte
	}{
		{name: "default-nil-excluded", data: defaultData},
		{name: "explicit-empty-excluded", data: rewriteExplicitEmptyExcludedHTTP(t, defaultData)},
		{name: "nonempty-excluded", data: excludedData},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, client := iv5StartAPIServer(t)
			db := database.GetDB()
			iv5LoginReal(t, srv, client, "admin", "admin")
			status, previewMsg, previewRaw := iv5MultipartUpload(t, client, srv.URL, "backup", "fixture.suibak", tc.data, "/api/restorePreview")
			if status != http.StatusOK || !previewMsg.Success {
				t.Fatalf("preview %s status=%d body=%s", tc.name, status, previewRaw)
			}
			var preview struct {
				UploadID   string                  `json:"uploadId"`
				Compatible bool                    `json:"compatible"`
				Manifest   database.BackupManifest `json:"manifest"`
			}
			iv5DecodeObj(t, previewMsg, &preview)
			if preview.UploadID == "" || !preview.Compatible || preview.Manifest.SchemaLayout != "" || len(preview.Manifest.Tables) == 0 {
				t.Fatalf("preview %s = %+v", tc.name, preview)
			}
			status, confirmMsg, confirmRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
			if status != http.StatusOK || !confirmMsg.Success {
				t.Fatalf("confirm %s status=%d body=%s", tc.name, status, confirmRaw)
			}
			var confirmed struct {
				SafetyBackup string                  `json:"safetyBackup"`
				Manifest     database.BackupManifest `json:"manifest"`
			}
			iv5DecodeObj(t, confirmMsg, &confirmed)
			if confirmed.SafetyBackup == "" || confirmed.Manifest.SchemaLayout != "s-ui-22" || !apiManifestHasTable(confirmed.Manifest, "traffic_checkpoints") {
				t.Fatalf("confirm %s = %+v", tc.name, confirmed)
			}
			if _, err := os.Stat(confirmed.SafetyBackup); err != nil {
				t.Fatalf("safety backup missing: %v", err)
			}
			var restored model.Client
			if err := db.Where("id = ?", 42).First(&restored).Error; err != nil || restored.Name != "fixture" {
				t.Fatalf("restored fixture client missing: %+v err=%v", restored, err)
			}
		})
	}
}
