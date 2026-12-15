package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestDatabaseAdminMigrationRejectsSameNameRebuiltAdmin(t *testing.T) {
	srv, token, handler := saveAdminTokenServerWithHandler(t)
	defer srv.Close()
	client := srv.Client()
	seedMigrationAPIData(t)

	var oldAdmin model.User
	if err := database.GetDB().Where("username = ?", "admin").First(&oldAdmin).Error; err != nil {
		t.Fatal(err)
	}
	_, preflightMsg, preflightRaw := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
	})
	if !preflightMsg.Success {
		t.Fatalf("preflight failed: %s", preflightRaw)
	}
	var view service.MigrationPreflightView
	decodeAdminObj(t, preflightMsg, &view)

	// Delete and recreate the same username: the current stable id changes.
	if err := database.GetDB().Where("id = ?", oldAdmin.Id).Delete(&model.User{}).Error; err != nil {
		t.Fatal(err)
	}
	rebuilt := &model.User{Username: "admin", Password: "rebuilt-password"}
	if err := database.GetDB().Create(rebuilt).Error; err != nil {
		t.Fatal(err)
	}
	if rebuilt.Id == 0 || rebuilt.Id == oldAdmin.Id {
		t.Fatalf("same-name rebuild id old=%d new=%d", oldAdmin.Id, rebuilt.Id)
	}
	newToken := "rebuilt-admin-token-0123456789abcdef!!"
	if err := database.GetDB().Create(&model.Tokens{Token: newToken, UserId: rebuilt.Id, Desc: "rebuilt"}).Error; err != nil {
		t.Fatal(err)
	}
	handler.ReloadTokens()

	_, confirmMsg, _ := postAdminJSON(t, client, srv.URL, newToken, "databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	if confirmMsg.Success {
		t.Fatal("same-name rebuilt admin executed the old admin's migration preview")
	}
	_, cancelMsg, _ := postAdminJSON(t, client, srv.URL, newToken, "databaseMigrationCancel", url.Values{"migrationId": {view.MigrationID}})
	if cancelMsg.Success {
		t.Fatal("same-name rebuilt admin cancelled the old admin's migration preview")
	}
	targetPath := filepath.Join(config.GetDBFolderPath(), "migration-targets", "sqlite-"+view.TargetID+".db")
	if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
		t.Fatalf("rebuilt admin attempt created a migration target: %v", err)
	}
	// The original stable id can still clean up the pending preview; API auth
	// could not authenticate that deleted id anymore, so tests clean directly.
	if err := (&service.DatabaseAdminService{}).CancelMigration(oldAdmin.Id, view.MigrationID); err != nil {
		t.Fatalf("cleanup pending preview by original id: %v", err)
	}
	if len(migrationWorkEntries(t)) != 0 {
		t.Fatal("pending preview workdir remained after cancellation")
	}
}

func TestDatabaseAdminMigrationExecutionErrorNeverLeaksRawInternalError(t *testing.T) {
	srv, token, _ := saveAdminTokenServerWithHandler(t)
	defer srv.Close()
	client := srv.Client()
	seedMigrationAPIData(t)

	_, preflightMsg, preflightRaw := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
	})
	if !preflightMsg.Success {
		t.Fatalf("preflight failed: %s", preflightRaw)
	}
	var view service.MigrationPreflightView
	decodeAdminObj(t, preflightMsg, &view)

	sentinel := "SENTINEL_RAW_INTERNAL_ERROR /tmp/secret-migration password=topsecret"
	previousHook := database.MigrationBeforeTargetSwitchHook
	database.MigrationBeforeTargetSwitchHook = func() error { return errors.New(sentinel) }
	defer func() { database.MigrationBeforeTargetSwitchHook = previousHook }()

	_, confirmMsg, confirmRaw := postAdminJSON(t, client, srv.URL, token, "databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	if confirmMsg.Success {
		t.Fatal("injected execution failure reported success")
	}
	var result service.MigrationResultView
	decodeAdminObj(t, confirmMsg, &result)
	if result.Status != "failed" || result.Verified || !result.TargetMayHaveChanged || result.TargetID != view.TargetID {
		t.Fatalf("conservative failure result = %+v", result)
	}
	for _, blob := range []string{string(confirmRaw), confirmMsg.Msg, string(mustJSONResult(t, result))} {
		for _, forbidden := range []string{"SENTINEL_RAW_INTERNAL_ERROR", "/tmp/secret-migration", "topsecret", config.GetDBFolderPath(), "migration-targets", "migration-work"} {
			if forbidden != "" && strings.Contains(blob, forbidden) {
				t.Fatalf("response leaked raw/internal %q: %s", forbidden, blob)
			}
		}
	}
	if len(migrationWorkEntries(t)) != 0 {
		t.Fatal("failed confirmation left migration workdir behind")
	}

	_, statusMsg, statusRaw := getAdminJSON(t, client, srv.URL, token, "databaseAdmin")
	if !statusMsg.Success {
		t.Fatalf("status failed: %s", statusRaw)
	}
	var statusObj struct {
		LastMigration *service.MigrationResultView `json:"lastMigration"`
	}
	decodeAdminObj(t, statusMsg, &statusObj)
	if statusObj.LastMigration == nil || statusObj.LastMigration.Status != "failed" ||
		!statusObj.LastMigration.TargetMayHaveChanged || statusObj.LastMigration.TargetID != view.TargetID {
		t.Fatalf("status lastMigration = %+v", statusObj.LastMigration)
	}
	if strings.Contains(string(statusRaw), "SENTINEL_RAW_INTERNAL_ERROR") || strings.Contains(string(statusRaw), "topsecret") {
		t.Fatalf("status leaked internal failure: %s", statusRaw)
	}
}

func mustJSONResult(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDatabaseAdminRestorePreviewRejectsSameNameRebuiltAdmin(t *testing.T) {
	previousRestart := triggerRestart
	triggerRestart = func() error { return nil }
	defer func() { triggerRestart = previousRestart }()

	srv, token, handler := saveAdminTokenServerWithHandler(t)
	defer srv.Close()
	client := srv.Client()
	db := database.GetDB()
	if err := db.Create(&model.Client{
		Name: "restore-same-alice", Enable: true, Config: json.RawMessage(`{}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: clientIdForRestoreTest(t, "restore-same-alice"), TotalUp: 1}).Error; err != nil {
		t.Fatal(err)
	}
	_, backupData := apiRequest(t, client, http.MethodGet, srv.URL+"/apiv2/getdb", token, nil, "")
	if len(backupData) == 0 {
		t.Fatal("getdb returned empty backup")
	}
	if err := db.Where("name = ?", "restore-same-alice").Delete(&model.Client{}).Error; err != nil {
		t.Fatal(err)
	}
	body, contentType := multipartBackupBody(t, "same-name.suibak", backupData)
	_, previewRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restorePreview", token, body, contentType)
	var previewMsg Msg
	if err := json.Unmarshal(previewRaw, &previewMsg); err != nil || !previewMsg.Success {
		t.Fatalf("restore preview failed: %s", previewRaw)
	}
	var previewObj struct {
		UploadID string `json:"uploadId"`
	}
	decodeAdminObj(t, previewMsg, &previewObj)

	var oldAdmin model.User
	if err := db.Where("username = ?", "admin").First(&oldAdmin).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("id = ?", oldAdmin.Id).Delete(&model.User{}).Error; err != nil {
		t.Fatal(err)
	}
	rebuilt := &model.User{Username: "admin", Password: "rebuilt-password"}
	if err := db.Create(rebuilt).Error; err != nil {
		t.Fatal(err)
	}
	newToken := "rebuilt-restore-token-0123456789abcdef!!"
	if err := db.Create(&model.Tokens{Token: newToken, UserId: rebuilt.Id, Desc: "rebuilt"}).Error; err != nil {
		t.Fatal(err)
	}
	handler.ReloadTokens()

	confirmBody, _ := json.Marshal(map[string]string{"uploadId": previewObj.UploadID})
	_, confirmRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restoreConfirm", newToken, strings.NewReader(string(confirmBody)), "application/json")
	var confirmMsg Msg
	if err := json.Unmarshal(confirmRaw, &confirmMsg); err != nil || confirmMsg.Success {
		t.Fatalf("same-name rebuilt admin restored old admin preview: %s", confirmRaw)
	}
	var count int64
	db.Model(&model.Client{}).Where("name = ?", "restore-same-alice").Count(&count)
	if count != 0 {
		t.Fatal("restore executed despite same-name rebuilt admin")
	}
	pendingRestoreMu.Lock()
	pending, ok := pendingRestores[previewObj.UploadID]
	if ok {
		if pending.timer != nil {
			pending.timer.Stop()
		}
		delete(pendingRestores, previewObj.UploadID)
	}
	pendingRestoreMu.Unlock()
	if !ok {
		t.Fatal("same-name rebuilt admin request consumed the original restore preview")
	}
	_ = os.Remove(pending.path)
}

func clientIdForRestoreTest(t *testing.T, name string) uint {
	t.Helper()
	var id uint
	if err := database.GetDB().Model(&model.Client{}).Where("name = ?", name).Select("id").Scan(&id).Error; err != nil || id == 0 {
		t.Fatalf("find client %q id: %d err=%v", name, id, err)
	}
	return id
}
