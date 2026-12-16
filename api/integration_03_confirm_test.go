package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func iv51TargetSnapshot(t *testing.T, dataDir string) string {
	t.Helper()
	db := database.GetDB()
	var clients []model.Client
	if err := db.Order("id").Find(&clients).Error; err != nil {
		t.Fatal(err)
	}
	var usage []model.ClientUsage
	if err := db.Order("client_id").Find(&usage).Error; err != nil {
		t.Fatal(err)
	}
	var idem []model.ClientIdempotency
	if err := db.Order("id").Find(&idem).Error; err != nil {
		t.Fatal(err)
	}
	var stats []model.Stats
	if err := db.Order("id").Find(&stats).Error; err != nil {
		t.Fatal(err)
	}
	var settings []model.Setting
	if err := db.Order("key").Find(&settings).Error; err != nil {
		t.Fatal(err)
	}
	var users []model.User
	if err := db.Order("id").Find(&users).Error; err != nil {
		t.Fatal(err)
	}
	var seqRows []struct {
		Name string
		Seq  int64
	}
	if err := db.Raw("SELECT name, seq FROM sqlite_sequence ORDER BY name").Scan(&seqRows).Error; err != nil {
		t.Fatal(err)
	}
	safety, _ := filepath.Glob(filepath.Join(dataDir, "pre-restore-*.suibak"))
	sort.Strings(safety)
	for i := range safety {
		safety[i] = filepath.Base(safety[i])
	}
	snapshot := map[string]any{
		"clients": clients, "usage": usage, "idempotencies": idem,
		"stats": stats, "settings": settings, "users": users,
		"sqlite_sequence": seqRows, "safety_backups": safety,
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// TestIntegrationV503ConfirmLegacy19SwappedTo16AfterRevalidate targets the
// last outer lock boundary for a real 19-table historical fixture: preview A
// (02d-19), revalidate successfully inside the maintenance lock, then replace
// the staged file with a different valid legacy package B (01f-16) before the
// first inner Inspect/read. The confirmed manifest must refuse B without
// touching target business data, the pre-existing idempotency row, sequences
// or safety backups, and the consumed confirmation cannot be replayed.
func TestIntegrationV503ConfirmLegacy19SwappedTo16AfterRevalidate(t *testing.T) {
	fixtureA := iv5Fixture(t, "02d-19.suibak", iv5Fixture19SHA)
	fixtureB := iv5Fixture(t, "01f-16.suibak", iv5Fixture16SHA)

	srv, client := iv5StartAPIServer(t)
	iv5LoginReal(t, srv, client, "admin", "admin")
	db := database.GetDB()
	dataDir := os.Getenv("SUI_DB_FOLDER")

	marker := &model.Client{
		Name: "v51-confirm-target-live", Enable: true, Remark: "target-before-swap",
		Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(marker).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{
		ClientId: marker.Id, TotalUp: 19, TotalDown: 23, BaseUp: 5, BaseDown: 7, OnlineAt: 1700001234, Cycle: 2,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientIdempotency{
		ActorId: 1, IdemKey: "v51-confirm-stale", RequestHash: "hash-target",
		Kind: "batch", Result: `{"clientId":77}`, CreatedAt: 1700001235,
	}).Error; err != nil {
		t.Fatal(err)
	}

	status, previewMsg, previewRaw := iv5MultipartUpload(t, client, srv.URL, "backup", "legacy-A-19.suibak", fixtureA, "/api/restorePreview")
	if status != http.StatusOK || !previewMsg.Success {
		t.Fatalf("preview 19-table fixture status=%d body=%s", status, previewRaw)
	}
	var preview struct {
		UploadID   string                  `json:"uploadId"`
		Compatible bool                    `json:"compatible"`
		Manifest   database.BackupManifest `json:"manifest"`
	}
	iv5DecodeObj(t, previewMsg, &preview)
	if preview.UploadID == "" || !preview.Compatible || preview.Manifest.SchemaLayout != "" || len(preview.Manifest.Tables) != 19 {
		t.Fatalf("19-table preview = %+v", preview)
	}

	beforeSnapshot := iv51TargetSnapshot(t, dataDir)
	afterRestorePreviewRevalidate = func(path string) {
		_ = os.WriteFile(path, fixtureB, 0o600)
		_ = os.Chmod(path, 0o600)
	}
	defer func() { afterRestorePreviewRevalidate = nil }()

	status, confirmMsg, confirmRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
	afterRestorePreviewRevalidate = nil
	if status != http.StatusOK || confirmMsg.Success {
		t.Fatalf("19→16 swapped confirm unexpectedly succeeded: status=%d body=%s", status, confirmRaw)
	}
	if !strings.Contains(confirmMsg.Msg, "changed after confirmation") {
		t.Fatalf("swapped confirm error = %q, want changed-after-confirmation refusal", confirmMsg.Msg)
	}
	if got := iv51TargetSnapshot(t, dataDir); got != beforeSnapshot {
		t.Fatalf("rejected 19→16 swap changed target business/idempotency/sequence/safety state:\nbefore=%s\nafter=%s", beforeSnapshot, got)
	}
	var markerRows, staleIdem int64
	db.Model(&model.Client{}).Where("name = ?", "v51-confirm-target-live").Count(&markerRows)
	db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "v51-confirm-stale").Count(&staleIdem)
	if markerRows != 1 || staleIdem != 1 {
		t.Fatalf("target sentinel changed after rejection: marker=%d stale_idem=%d", markerRows, staleIdem)
	}
	pendingRestoreMu.Lock()
	_, stillPending := pendingRestores[preview.UploadID]
	pendingRestoreMu.Unlock()
	if stillPending {
		t.Fatal("rejected swapped confirmation remained pending")
	}

	// One-time confirmation is consumed and cannot be replayed.
	status, repeatMsg, repeatRaw := iv5PostAction(t, client, srv.URL, "restoreConfirm", url.Values{"uploadId": {preview.UploadID}})
	if status != http.StatusOK || repeatMsg.Success {
		t.Fatalf("replay of swapped confirmation succeeded: status=%d body=%s", status, repeatRaw)
	}
	if got := iv51TargetSnapshot(t, dataDir); got != beforeSnapshot {
		t.Fatalf("replayed confirmation changed target state")
	}
}
