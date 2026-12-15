package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func getBackupBytesForSafetyTest(t *testing.T, base, token string) []byte {
	t.Helper()
	resp, data := apiRequest(t, http.DefaultClient, http.MethodGet, base+"/apiv2/getdb", token, nil, "")
	if resp.StatusCode != http.StatusOK || !bytes.HasPrefix(data, []byte("SUIBAK1\n")) {
		t.Fatalf("getdb failed: status=%d prefix=%.16q body=%s", resp.StatusCode, data, data)
	}
	return data
}

func confirmRestoreForSafetyTest(t *testing.T, base, token, uploadID string) Msg {
	t.Helper()
	confirmBody, _ := json.Marshal(map[string]string{"uploadId": uploadID})
	_, raw := apiRequest(t, http.DefaultClient, http.MethodPost, base+"/apiv2/restoreConfirm", token, bytes.NewReader(confirmBody), "application/json")
	var msg Msg
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("decode restoreConfirm response %s: %v", raw, err)
	}
	return msg
}

func TestRestoreConfirmRejectsReplacedBackupAfterPreview(t *testing.T) {
	previousRestart := triggerRestart
	triggerRestart = func() error { return nil }
	defer func() { triggerRestart = previousRestart }()

	srv, token, _ := saveAdminTokenServerWithHandler(t)
	defer srv.Close()
	client := srv.Client()
	db := database.GetDB()

	orig := &model.Client{Name: "preview-orig", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(orig).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: orig.Id, TotalUp: 1}).Error; err != nil {
		t.Fatal(err)
	}
	backupA := getBackupBytesForSafetyTest(t, srv.URL, token)

	extra := &model.Client{Name: "backup-extra", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(extra).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: extra.Id, TotalUp: 2}).Error; err != nil {
		t.Fatal(err)
	}
	backupB := getBackupBytesForSafetyTest(t, srv.URL, token)

	body, contentType := multipartBackupBody(t, "preview-a.suibak", backupA)
	_, previewRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restorePreview", token, body, contentType)
	var previewMsg Msg
	if err := json.Unmarshal(previewRaw, &previewMsg); err != nil || !previewMsg.Success {
		t.Fatalf("preview failed: %s", previewRaw)
	}
	var previewObj struct {
		UploadID string `json:"uploadId"`
	}
	decodeAdminObj(t, previewMsg, &previewObj)

	pendingRestoreMu.Lock()
	pending, ok := pendingRestores[previewObj.UploadID]
	pendingRestoreMu.Unlock()
	if !ok {
		t.Fatal("pending restore preview missing")
	}
	uploadPath := pending.path
	if pending.fingerprint == "" {
		t.Fatal("preview did not record upload fingerprint")
	}

	// Replace the server-staged upload with a different valid .suibak after preview.
	if err := os.WriteFile(uploadPath, backupB, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(uploadPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Move the live DB to a recognizable state that neither backup contains.
	if err := db.Where("1 = 1").Delete(&model.Client{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("1 = 1").Delete(&model.ClientUsage{}).Error; err != nil {
		t.Fatal(err)
	}
	live := &model.Client{Name: "live-keep", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(live).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: live.Id, TotalUp: 9}).Error; err != nil {
		t.Fatal(err)
	}
	var dbFile string
	_ = db.Raw("SELECT COALESCE(file, '') FROM pragma_database_list WHERE name = 'main'").Scan(&dbFile).Error
	var preRestoreBefore []string
	if dbFile != "" {
		preRestoreBefore, _ = filepath.Glob(filepath.Join(filepath.Dir(dbFile), "pre-restore-*.suibak"))
	}

	confirmMsg := confirmRestoreForSafetyTest(t, srv.URL, token, previewObj.UploadID)
	if confirmMsg.Success {
		t.Fatalf("replaced backup was restored: %+v", confirmMsg)
	}
	var liveCount, origCount, extraCount int64
	db.Model(&model.Client{}).Where("name = ?", "live-keep").Count(&liveCount)
	db.Model(&model.Client{}).Where("name = ?", "preview-orig").Count(&origCount)
	db.Model(&model.Client{}).Where("name = ?", "backup-extra").Count(&extraCount)
	if liveCount != 1 || origCount != 0 || extraCount != 0 {
		t.Fatalf("live DB was modified by rejected restore: live=%d preview-orig=%d backup-extra=%d", liveCount, origCount, extraCount)
	}
	if dbFile != "" {
		after, _ := filepath.Glob(filepath.Join(filepath.Dir(dbFile), "pre-restore-*.suibak"))
		if len(after) != len(preRestoreBefore) {
			t.Fatalf("rejected restore wrote safety backups: before=%v after=%v", preRestoreBefore, after)
		}
	}
	pendingRestoreMu.Lock()
	_, stillPending := pendingRestores[previewObj.UploadID]
	pendingRestoreMu.Unlock()
	if stillPending {
		t.Fatal("rejected replaced-backup preview was not consumed")
	}
	if _, err := os.Stat(uploadPath); !os.IsNotExist(err) {
		t.Fatalf("rejected upload temp file remained: %v", err)
	}
	if repeat := confirmRestoreForSafetyTest(t, srv.URL, token, previewObj.UploadID); repeat.Success {
		t.Fatal("repeated confirm for rejected replaced backup accepted")
	}

	// Corrupt replacement is also refused before any DB write.
	body2, contentType2 := multipartBackupBody(t, "preview-corrupt.suibak", backupA)
	_, previewRaw2 := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restorePreview", token, body2, contentType2)
	var previewMsg2 Msg
	if err := json.Unmarshal(previewRaw2, &previewMsg2); err != nil || !previewMsg2.Success {
		t.Fatalf("second preview failed: %s", previewRaw2)
	}
	var previewObj2 struct {
		UploadID string `json:"uploadId"`
	}
	decodeAdminObj(t, previewMsg2, &previewObj2)
	pendingRestoreMu.Lock()
	pending2, ok := pendingRestores[previewObj2.UploadID]
	pendingRestoreMu.Unlock()
	if !ok {
		t.Fatal("second pending restore missing")
	}
	if err := os.WriteFile(pending2.path, []byte("not a backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if corruptMsg := confirmRestoreForSafetyTest(t, srv.URL, token, previewObj2.UploadID); corruptMsg.Success {
		t.Fatalf("corrupt replacement accepted: %+v", corruptMsg)
	}
	db.Model(&model.Client{}).Where("name = ?", "live-keep").Count(&liveCount)
	if liveCount != 1 {
		t.Fatal("live DB changed after corrupt replacement rejection")
	}
}
