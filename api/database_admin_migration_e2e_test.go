package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func saveAdminTokenServerWithHandler(t *testing.T) (*httptest.Server, string, *APIv2Handler) {
	t.Helper()
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_MIGRATE_TARGET_DSN", "")
	return apiv2TestServer(t)
}

func seedMigrationAPIData(t *testing.T) {
	t.Helper()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	client := &model.Client{
		Name: "api-mig-alice", Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 120, BaseUp: 70, BaseDown: 80}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "api-mig-alice", DateTime: 60, Direction: true, Traffic: 11}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Changes{DateTime: 1, Actor: "admin", Key: "clients", Action: "new", Obj: json.RawMessage(`"api-mig-alice"`)}).Error; err != nil {
		t.Fatal(err)
	}
}

func postAdminJSON(t *testing.T, client *http.Client, base, token, action string, values url.Values) (int, Msg, []byte) {
	t.Helper()
	resp, data := apiRequest(t, client, http.MethodPost, base+"/apiv2/"+action, token, strings.NewReader(values.Encode()), "application/x-www-form-urlencoded")
	var msg Msg
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(data, &msg)
	}
	return resp.StatusCode, msg, data
}

func migrationWorkEntries(t *testing.T) []os.DirEntry {
	t.Helper()
	root := filepath.Join(config.GetDBFolderPath(), "migration-work")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	return entries
}

func targetSQLiteCounts(t *testing.T, targetID string) (clients, stats, usage int64, totals [4]int64) {
	t.Helper()
	path := filepath.Join(config.GetDBFolderPath(), "migration-targets", "sqlite-"+targetID+".db")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("managed target missing at %s: %v", path, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("target mode = %o, want 0600", info.Mode().Perm())
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}()
	db.Model(&model.Client{}).Count(&clients)
	db.Model(&model.Stats{}).Count(&stats)
	db.Model(&model.ClientUsage{}).Count(&usage)
	var u model.ClientUsage
	db.First(&u)
	totals = [4]int64{u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown}
	return
}

func TestDatabaseAdminMigrationAPITokenFlowAndPermissions(t *testing.T) {
	srv, token, handler := saveAdminTokenServerWithHandler(t)
	defer srv.Close()
	client := srv.Client()
	seedMigrationAPIData(t)

	// Unauthenticated and invalid tokens are refused.
	status, _, _ := postAdminJSON(t, client, srv.URL, "", "databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated migration preflight status = %d, want 401", status)
	}
	status, _, _ = postAdminJSON(t, client, srv.URL, "wrong-token", "databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("invalid-token migration preflight status = %d, want 401", status)
	}

	// Browser-provided paths/DSNs/env names are ignored; only fixed fields count.
	evilTarget := filepath.Join(t.TempDir(), "evil-target.db")
	_, preflightMsg, preflightRaw := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
		"sourcePath": {"/etc/passwd"}, "targetPath": {evilTarget},
		"targetDsn": {"postgres://u:secret@127.0.0.1:1/x"}, "targetDsnEnv": {"EVIL_ENV"},
	})
	if !preflightMsg.Success {
		t.Fatalf("preflight failed: %s", preflightRaw)
	}
	var view service.MigrationPreflightView
	decodeAdminObj(t, preflightMsg, &view)
	if !view.Valid || view.MigrationID == "" || view.TargetType != "sqlite" || view.TargetID == "" || view.TargetLabel == "" {
		t.Fatalf("preflight view = %+v", view)
	}
	if view.SourceType != "sqlite" || view.TargetType != "sqlite" || !view.SnapshotMigration || view.AutoSwitch || view.AutoCatchUp {
		t.Fatalf("preflight flags = %+v", view)
	}
	if view.Tables["clients"] != 1 || view.Tables["stats"] != 1 || view.SourceSizeBytes <= 0 || view.ExpiresAt <= view.IssuedAt {
		t.Fatalf("preflight counts/size/expiry = %+v", view)
	}
	if view.SourceWriteStopMeasured || !view.OfflineSwitchRequired {
		t.Fatalf("preflight stop-write flags = %+v", view)
	}
	if view.StopWriteImpact == "" || view.SwitchInstructions == "" || view.RollbackInstructions == "" {
		t.Fatal("missing stop-write/switch/rollback guidance")
	}
	if _, err := os.Stat(evilTarget); !os.IsNotExist(err) {
		t.Fatalf("client-supplied target path was created: %v", err)
	}
	for _, forbidden := range []string{config.GetDBFolderPath(), "targetDisplay", "confirmToken", "postgres://", "secret@", migrationWorkEntriesMarker()} {
		if forbidden != "" && strings.Contains(string(preflightRaw), forbidden) {
			t.Fatalf("preflight response leaked %q: %s", forbidden, preflightRaw)
		}
	}
	if len(migrationWorkEntries(t)) != 1 {
		t.Fatalf("expected one pending migration staging dir, got %d", len(migrationWorkEntries(t)))
	}

	// Another administrator's token cannot confirm or cancel; the session survives.
	bob := &model.User{Username: "bob-mig", Password: "x"}
	if err := database.GetDB().Create(bob).Error; err != nil {
		t.Fatal(err)
	}
	bobToken := "bob-mig-token-0123456789abcdef!!"
	if err := database.GetDB().Create(&model.Tokens{Token: bobToken, UserId: bob.Id, Desc: "bob"}).Error; err != nil {
		t.Fatal(err)
	}
	handler.ReloadTokens()
	_, bobConfirm, _ := postAdminJSON(t, client, srv.URL, bobToken, "databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	if bobConfirm.Success || !strings.Contains(bobConfirm.Msg, "not authorized") {
		t.Fatalf("cross-admin confirm = %+v", bobConfirm)
	}
	_, bobCancel, _ := postAdminJSON(t, client, srv.URL, bobToken, "databaseMigrationCancel", url.Values{"migrationId": {view.MigrationID}})
	if bobCancel.Success || !strings.Contains(bobCancel.Msg, "not authorized") {
		t.Fatalf("cross-admin cancel = %+v", bobCancel)
	}

	// Busy lock does not consume the one-time confirmation; retry succeeds after release.
	started := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- service.WithDatabaseOperation(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started
	_, busyConfirm, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	var busyObj service.MigrationConfirmBusy
	decodeAdminObj(t, busyConfirm, &busyObj)
	if busyConfirm.Success || !busyObj.Busy || !busyObj.Retryable {
		t.Fatalf("busy confirm = %+v obj=%+v", busyConfirm, busyObj)
	}
	close(release)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}

	_, confirmMsg, confirmRaw := postAdminJSON(t, client, srv.URL, token, "databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	if !confirmMsg.Success {
		t.Fatalf("confirm failed: %s", confirmRaw)
	}
	var result service.MigrationResultView
	decodeAdminObj(t, confirmMsg, &result)
	if result.Status != "success" || !result.Verified || result.TargetID != view.TargetID || !result.SnapshotMigration || result.AutoSwitch || result.AutoCatchUp ||
		result.SourceWriteStopMeasured || !result.OfflineSwitchRequired || result.TargetMayHaveChanged || result.TargetSwitchDurationMs < 0 {
		t.Fatalf("confirm result = %+v", result)
	}
	for _, forbidden := range []string{config.GetDBFolderPath(), "migration-targets", "targetDisplay", "safetyBackup", "confirmToken", "postgres://"} {
		if forbidden != "" && strings.Contains(string(confirmRaw), forbidden) {
			t.Fatalf("confirm response leaked %q: %s", forbidden, confirmRaw)
		}
	}
	if len(migrationWorkEntries(t)) != 0 {
		t.Fatal("migration staging dir was not cleaned after confirm")
	}
	clients, stats, usage, totals := targetSQLiteCounts(t, view.TargetID)
	if clients != 1 || stats != 1 || usage != 1 || totals != [4]int64{100, 120, 70, 80} {
		t.Fatalf("target data clients=%d stats=%d usage=%d totals=%v", clients, stats, usage, totals)
	}

	// Repeat confirmation and cancel after success are rejected.
	_, repeatMsg, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	if repeatMsg.Success {
		t.Fatal("repeated migration confirmation accepted")
	}
	_, cancelAfterMsg, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationCancel", url.Values{"migrationId": {view.MigrationID}})
	if cancelAfterMsg.Success {
		t.Fatal("cancel after migration confirm accepted")
	}

	// Status exposes safe last result and capabilities without raw paths/DSNs.
	_, statusMsg, statusRaw := getAdminJSON(t, client, srv.URL, token, "databaseAdmin")
	if !statusMsg.Success {
		t.Fatalf("status failed: %s", statusRaw)
	}
	var statusObj struct {
		Restore struct {
			CrossDatabaseMigration bool                                `json:"crossDatabaseMigration"`
			MigrationTargets       []service.MigrationTargetCapability `json:"migrationTargets"`
		} `json:"restore"`
		LastMigration *service.MigrationResultView `json:"lastMigration"`
	}
	decodeAdminObj(t, statusMsg, &statusObj)
	if !statusObj.Restore.CrossDatabaseMigration || len(statusObj.Restore.MigrationTargets) != 2 {
		t.Fatalf("status migration capabilities = %+v", statusObj.Restore)
	}
	if statusObj.LastMigration == nil || statusObj.LastMigration.Status != "success" || statusObj.LastMigration.TargetID != view.TargetID {
		t.Fatalf("status lastMigration = %+v", statusObj.LastMigration)
	}
	if strings.Contains(string(statusRaw), config.GetDBFolderPath()) {
		t.Fatalf("status leaked data folder path: %s", statusRaw)
	}
}

func TestDatabaseAdminMigrationAPICancelAndUpload(t *testing.T) {
	srv, token, _ := saveAdminTokenServerWithHandler(t)
	defer srv.Close()
	client := srv.Client()
	seedMigrationAPIData(t)

	// Pending preflight can be cancelled; its id is then invalid.
	_, previewMsg, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"false"},
	})
	var view service.MigrationPreflightView
	decodeAdminObj(t, previewMsg, &view)
	if !view.Valid || len(view.Excluded) != 1 || view.Excluded[0] != "stats" {
		t.Fatalf("preview = %+v", view)
	}
	_, cancelMsg, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationCancel", url.Values{"migrationId": {view.MigrationID}})
	if !cancelMsg.Success {
		t.Fatalf("cancel failed: %+v", cancelMsg)
	}
	if len(migrationWorkEntries(t)) != 0 {
		t.Fatal("cancel left migration staging dir")
	}
	_, afterCancelConfirm, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	if afterCancelConfirm.Success {
		t.Fatal("confirm after cancel accepted")
	}

	// Uploaded old .db / SQL is refused; uploaded .suibak is accepted and can be cancelled.
	var dbUpload bytes.Buffer
	dbUpload.WriteString("SQLite format 3\x00")
	dbUpload.Write(make([]byte, 2048))
	if status, msg, raw := postMigrationMultipart(t, client, srv.URL, token, url.Values{
		"sourceKind": {"upload"}, "targetKind": {"sqlite"}, "includeHistory": {"false"},
	}, "sourceUpload", "evil.db", dbUpload.Bytes()); status != http.StatusOK || msg.Success {
		t.Fatalf("uploaded .db accepted: status=%d body=%s", status, raw)
	}

	var suibak bytes.Buffer
	if _, err := database.BuildBackup(&suibak, ""); err != nil {
		t.Fatal(err)
	}
	_, uploadMsg, uploadRaw := postMigrationMultipart(t, client, srv.URL, token, url.Values{
		"sourceKind": {"upload"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
	}, "sourceUpload", "backup.suibak", suibak.Bytes())
	if !uploadMsg.Success {
		t.Fatalf("uploaded .suibak refused: %s", uploadRaw)
	}
	var uploadView service.MigrationPreflightView
	decodeAdminObj(t, uploadMsg, &uploadView)
	if !uploadView.Valid || uploadView.SourceKind != "upload" || uploadView.SourceSizeBytes != int64(suibak.Len()) {
		t.Fatalf("upload view = %+v", uploadView)
	}
	if _, cancelMsg, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationCancel", url.Values{"migrationId": {uploadView.MigrationID}}); !cancelMsg.Success {
		t.Fatalf("cancel upload failed: %+v", cancelMsg)
	}

	// Managed backup id source and invalid / upload-no-file inputs.
	_, backupMsg, _ := postAdminForm(t, client, srv.URL, token, "databaseBackupNow", url.Values{"includeHistory": {"false"}})
	var backupInfo struct {
		ID string `json:"id"`
	}
	decodeAdminObj(t, backupMsg, &backupInfo)
	_, backupPreflight, backupRaw := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"backup"}, "backupId": {backupInfo.ID}, "targetKind": {"sqlite"}, "includeHistory": {"false"},
	})
	if !backupPreflight.Success {
		t.Fatalf("backup-source preflight failed: %s", backupRaw)
	}
	var backupView service.MigrationPreflightView
	decodeAdminObj(t, backupPreflight, &backupView)
	if !backupView.Valid || backupView.SourceKind != "backup" || len(backupView.Excluded) != 1 || backupView.Excluded[0] != "stats" {
		t.Fatalf("backup-source view = %+v", backupView)
	}
	if _, cancelMsg, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationCancel", url.Values{"migrationId": {backupView.MigrationID}}); !cancelMsg.Success {
		t.Fatalf("cancel backup preflight failed: %+v", cancelMsg)
	}
	if _, badBackup, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"backup"}, "backupId": {"../s-ui.db"}, "targetKind": {"sqlite"},
	}); badBackup.Success {
		t.Fatal("traversal backup id accepted")
	}
	if _, missingUpload, _ := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"upload"}, "targetKind": {"sqlite"},
	}); missingUpload.Success {
		t.Fatal("upload without file accepted")
	}
	if _, pgUnavailable, pgRaw := postAdminJSON(t, client, srv.URL, token, "databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"postgres"},
	}); pgUnavailable.Success || !strings.Contains(string(pgRaw), "SUI_MIGRATE_TARGET_DSN") {
		t.Fatalf("unconfigured PG target response = %s", pgRaw)
	}
}

func migrationWorkEntriesMarker() string {
	return "migration-work"
}

func postMigrationMultipart(t *testing.T, client *http.Client, base, token string, fields url.Values, fileField, filename string, content []byte) (int, Msg, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, vals := range fields {
		for _, val := range vals {
			if err := writer.WriteField(key, val); err != nil {
				t.Fatal(err)
			}
		}
	}
	part, err := writer.CreateFormFile(fileField, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, base+"/apiv2/databaseMigrationPreflight", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Token", token)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	_ = json.Unmarshal(data, &msg)
	return resp.StatusCode, msg, data
}

func TestDatabaseAdminMigrationPanelSessionFlow(t *testing.T) {
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_MIGRATE_TARGET_DSN", "")
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	// Unauthenticated panel migration request is rejected before the handler.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/databaseMigrationPreflight", strings.NewReader(url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"},
	}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated session migration status = %d, want 401", resp.StatusCode)
	}

	jar, _ := cookiejar.New(nil)
	client := srv.Client()
	client.Jar = jar
	form := url.Values{"user": {"admin"}, "pass": {"admin"}}
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d", resp.StatusCode)
	}

	seedMigrationAPIData(t)
	sessionPost := func(action string, vals url.Values) (int, Msg, []byte) {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/"+action, strings.NewReader(vals.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", srv.URL)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var msg Msg
		_ = json.Unmarshal(data, &msg)
		return resp.StatusCode, msg, data
	}
	status, preflightMsg, preflightRaw := sessionPost("databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
	})
	if status != http.StatusOK || !preflightMsg.Success {
		t.Fatalf("session preflight failed: status=%d body=%s", status, preflightRaw)
	}
	var view service.MigrationPreflightView
	decodeAdminObj(t, preflightMsg, &view)
	if !view.Valid || view.MigrationID == "" {
		t.Fatalf("session preflight view = %+v", view)
	}
	status, confirmMsg, confirmRaw := sessionPost("databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}})
	if status != http.StatusOK || !confirmMsg.Success {
		t.Fatalf("session confirm failed: status=%d body=%s", status, confirmRaw)
	}
	var result service.MigrationResultView
	decodeAdminObj(t, confirmMsg, &result)
	if !result.Verified || result.TargetID != view.TargetID || result.TargetMayHaveChanged || result.SourceWriteStopMeasured || !result.OfflineSwitchRequired {
		t.Fatalf("session confirm result = %+v", result)
	}
	clients, stats, usage, totals := targetSQLiteCounts(t, view.TargetID)
	if clients != 1 || stats != 1 || usage != 1 || totals != [4]int64{100, 120, 70, 80} {
		t.Fatalf("session target data clients=%d stats=%d usage=%d totals=%v", clients, stats, usage, totals)
	}
	if _, cancelAfter, _ := sessionPost("databaseMigrationCancel", url.Values{"migrationId": {view.MigrationID}}); cancelAfter.Success {
		t.Fatal("cancel after confirm accepted")
	}
	// Fresh data requires a fresh preflight; repeated confirm is rejected.
	if _, repeat, _ := sessionPost("databaseMigrationConfirm", url.Values{"migrationId": {view.MigrationID}}); repeat.Success {
		t.Fatal("repeat session confirm accepted")
	}
	// Session-authenticated cancel clears a pending preflight's staging artifacts.
	_, second, _ := sessionPost("databaseMigrationPreflight", url.Values{
		"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
	})
	var secondView service.MigrationPreflightView
	decodeAdminObj(t, second, &secondView)
	if _, cancelMsg, cancelRaw := sessionPost("databaseMigrationCancel", url.Values{"migrationId": {secondView.MigrationID}}); !cancelMsg.Success {
		t.Fatalf("session cancel failed: %s", cancelRaw)
	}
	if len(migrationWorkEntries(t)) != 0 {
		t.Fatal("session cancel left staging artifacts")
	}
}
