package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func saveAdminTokenServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	srv, token, _ := apiv2TestServer(t)
	return srv, token
}

func apiRequest(t *testing.T, client *http.Client, method, rawURL, token string, body io.Reader, contentType string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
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
	return resp, data
}

func postAdminForm(t *testing.T, client *http.Client, base, token, action string, values url.Values) (int, Msg, []byte) {
	t.Helper()
	resp, data := apiRequest(t, client, http.MethodPost, base+"/apiv2/"+action, token, strings.NewReader(values.Encode()), "application/x-www-form-urlencoded")
	var msg Msg
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(data, &msg)
	}
	return resp.StatusCode, msg, data
}

func getAdminJSON(t *testing.T, client *http.Client, base, token, action string) (int, Msg, []byte) {
	t.Helper()
	resp, data := apiRequest(t, client, http.MethodGet, base+"/apiv2/"+action, token, nil, "")
	var msg Msg
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(data, &msg)
	}
	return resp.StatusCode, msg, data
}

func decodeAdminObj(t *testing.T, msg Msg, out any) {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
}

func TestDatabaseAdminAPIWorkflowAndPermissions(t *testing.T) {
	previousRestart := triggerRestart
	triggerRestart = func() error { return nil }
	defer func() { triggerRestart = previousRestart }()

	srv, token := saveAdminTokenServer(t)
	defer srv.Close()
	client := srv.Client()
	db := database.GetDB()

	if err := db.Create(&model.Client{
		Name: "api-alice", Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "api-alice", DateTime: 60, Direction: true, Traffic: 12}).Error; err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"missing token", ""},
		{"invalid token", "wrong-token"},
	} {
		status, _, _ := getAdminJSON(t, client, srv.URL, tc.token, "databaseAdmin")
		if status != http.StatusUnauthorized {
			t.Fatalf("%s status = %d, want 401", tc.name, status)
		}
		status, _, _ = postAdminForm(t, client, srv.URL, tc.token, "databaseBackupNow", url.Values{"includeHistory": {"false"}})
		if status != http.StatusUnauthorized {
			t.Fatalf("%s backup status = %d, want 401", tc.name, status)
		}
	}

	status, msg, raw := getAdminJSON(t, client, srv.URL, token, "databaseAdmin")
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("databaseAdmin: status=%d body=%s", status, raw)
	}
	var adminStatus struct {
		Engine struct {
			Type      string `json:"type"`
			Connected bool   `json:"connected"`
			Database  string `json:"databaseName"`
		} `json:"engine"`
		Capacity struct {
			Clients   int64 `json:"clients"`
			PanelUser int64 `json:"panelUsers"`
			StatsRows int64 `json:"statsRows"`
		} `json:"capacity"`
		Scheduled struct {
			Enabled   bool   `json:"enabled"`
			Time      string `json:"time"`
			Retention int    `json:"retention"`
		} `json:"scheduled"`
		Restore struct {
			SameBackend            bool `json:"sameBackendRestore"`
			CrossDatabaseMigration bool `json:"crossDatabaseMigration"`
		} `json:"restore"`
	}
	decodeAdminObj(t, msg, &adminStatus)
	if adminStatus.Engine.Type != "sqlite" || !adminStatus.Engine.Connected || adminStatus.Engine.Database == "" {
		t.Fatalf("engine = %+v", adminStatus.Engine)
	}
	if adminStatus.Capacity.Clients != 1 || adminStatus.Capacity.PanelUser != 1 || adminStatus.Capacity.StatsRows != 1 {
		t.Fatalf("counts = %+v", adminStatus.Capacity)
	}
	if adminStatus.Scheduled.Enabled || adminStatus.Scheduled.Retention != 7 || adminStatus.Scheduled.Time != "03:00" {
		t.Fatalf("default schedule = %+v", adminStatus.Scheduled)
	}
	if !adminStatus.Restore.SameBackend || !adminStatus.Restore.CrossDatabaseMigration {
		t.Fatalf("restore contract = %+v", adminStatus.Restore)
	}
	if strings.Contains(string(raw), "SUI_DB_DSN") || strings.Contains(string(raw), "password") {
		t.Fatalf("status leaked sensitive configuration: %s", raw)
	}

	_, badSchedule, _ := postAdminForm(t, client, srv.URL, token, "databaseScheduleSave", url.Values{
		"enabled": {"true"}, "time": {"25:00"}, "timezone": {"UTC"}, "retention": {"7"}, "includeHistory": {"false"},
	})
	if badSchedule.Success {
		t.Fatal("invalid schedule time accepted")
	}
	_, badZone, _ := postAdminForm(t, client, srv.URL, token, "databaseScheduleSave", url.Values{
		"enabled": {"true"}, "time": {"03:00"}, "timezone": {"Not/AZone"}, "retention": {"7"}, "includeHistory": {"false"},
	})
	if badZone.Success {
		t.Fatal("invalid timezone accepted")
	}

	_, savedSchedule, _ := postAdminForm(t, client, srv.URL, token, "databaseScheduleSave", url.Values{
		"enabled": {"true"}, "time": {"03:00"}, "timezone": {"Asia/Shanghai"},
		"retention": {"2"}, "includeHistory": {"false"},
	})
	if !savedSchedule.Success {
		t.Fatalf("save schedule failed: %+v", savedSchedule)
	}
	var savedCfg struct {
		Enabled   bool   `json:"enabled"`
		Time      string `json:"time"`
		Timezone  string `json:"timezone"`
		Retention int    `json:"retention"`
		NextRunAt int64  `json:"nextRunAt"`
	}
	decodeAdminObj(t, savedSchedule, &savedCfg)
	if !savedCfg.Enabled || savedCfg.Timezone != "Asia/Shanghai" || savedCfg.Retention != 2 || savedCfg.NextRunAt <= time.Now().Unix() {
		t.Fatalf("saved schedule = %+v", savedCfg)
	}

	_, backupMsg, backupRaw := postAdminForm(t, client, srv.URL, token, "databaseBackupNow", url.Values{"includeHistory": {"false"}})
	if !backupMsg.Success {
		t.Fatalf("databaseBackupNow failed: %s", backupRaw)
	}
	var backupInfo struct {
		ID        string `json:"id"`
		Kind      string `json:"kind"`
		SizeBytes int64  `json:"sizeBytes"`
	}
	decodeAdminObj(t, backupMsg, &backupInfo)
	if backupInfo.Kind != "manual" || backupInfo.ID == "" || backupInfo.SizeBytes <= 0 {
		t.Fatalf("backup info = %+v", backupInfo)
	}

	dlResp, dlData := apiRequest(t, client, http.MethodGet, srv.URL+"/apiv2/databaseBackupDownload?id="+url.QueryEscape(backupInfo.ID), token, nil, "")
	if dlResp.StatusCode != http.StatusOK || !bytes.HasPrefix(dlData, []byte("SUIBAK1\n")) {
		t.Fatalf("download status=%d prefix=%.16q", dlResp.StatusCode, dlData)
	}
	_, badDL, badDLRaw := getAdminJSON(t, client, srv.URL, token, "databaseBackupDownload?id="+url.QueryEscape("../../etc/passwd"))
	if badDL.Success || strings.Contains(string(badDLRaw), "root:") {
		t.Fatalf("path traversal download = %s", badDLRaw)
	}

	_, statusAfter, _ := getAdminJSON(t, client, srv.URL, token, "databaseAdmin")
	var afterStatus struct {
		LastBackup struct {
			Status  string `json:"status"`
			FileID  string `json:"fileId"`
			Trigger string `json:"trigger"`
		} `json:"lastBackup"`
		Backups []struct {
			ID string `json:"id"`
		} `json:"backups"`
		Scheduled struct {
			Enabled   bool  `json:"enabled"`
			NextRunAt int64 `json:"nextRunAt"`
		} `json:"scheduled"`
	}
	decodeAdminObj(t, statusAfter, &afterStatus)
	if afterStatus.LastBackup.Status != "success" || afterStatus.LastBackup.FileID != backupInfo.ID ||
		afterStatus.LastBackup.Trigger != "manual" || len(afterStatus.Backups) != 1 ||
		!afterStatus.Scheduled.Enabled || afterStatus.Scheduled.NextRunAt == 0 {
		t.Fatalf("status after backup = %+v", afterStatus)
	}

	// Mutate live data and restore through the existing upload preview/confirm path.
	if err := db.Where("name = ?", "api-alice").Delete(&model.Client{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Client{Name: "mutant", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}
	body, contentType := multipartBackupBody(t, "managed.suibak", dlData)
	resp, previewRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restorePreview", token, body, contentType)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restorePreview status=%d body=%s", resp.StatusCode, previewRaw)
	}
	var previewMsg Msg
	if err := json.Unmarshal(previewRaw, &previewMsg); err != nil || !previewMsg.Success {
		t.Fatalf("restorePreview failed: %s", previewRaw)
	}
	var previewObj struct {
		UploadID   string `json:"uploadId"`
		Compatible bool   `json:"compatible"`
	}
	decodeAdminObj(t, previewMsg, &previewObj)
	if previewObj.UploadID == "" || !previewObj.Compatible {
		t.Fatalf("preview = %+v", previewObj)
	}
	confirmBody, _ := json.Marshal(map[string]string{"uploadId": previewObj.UploadID})
	_, confirmRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restoreConfirm", token, bytes.NewReader(confirmBody), "application/json")
	var confirmMsg Msg
	if err := json.Unmarshal(confirmRaw, &confirmMsg); err != nil || !confirmMsg.Success {
		t.Fatalf("restoreConfirm failed: %s", confirmRaw)
	}
	var restored model.Client
	if err := database.GetDB().Where("name = ?", "api-alice").First(&restored).Error; err != nil {
		t.Fatalf("client not restored: %v", err)
	}
	var mutant int64
	database.GetDB().Model(&model.Client{}).Where("name = ?", "mutant").Count(&mutant)
	if mutant != 0 {
		t.Fatal("mutant survived restore")
	}

	_, afterRestore, _ := getAdminJSON(t, client, srv.URL, token, "databaseAdmin")
	var restoredStatus struct {
		Scheduled struct {
			Enabled  bool   `json:"enabled"`
			Timezone string `json:"timezone"`
		} `json:"scheduled"`
	}
	decodeAdminObj(t, afterRestore, &restoredStatus)
	if !restoredStatus.Scheduled.Enabled || restoredStatus.Scheduled.Timezone != "Asia/Shanghai" {
		t.Fatalf("schedule lost after restore: %+v", restoredStatus)
	}

	// A cached token whose user row was deleted is refused with 403.
	if err := database.GetDB().Where("id > 0").Delete(&model.User{}).Error; err != nil {
		t.Fatal(err)
	}
	status, _, _ = getAdminJSON(t, client, srv.URL, token, "databaseAdmin")
	if status != http.StatusForbidden {
		t.Fatalf("deleted-admin token status = %d, want 403", status)
	}
	status, _, _ = postAdminForm(t, client, srv.URL, token, "databaseBackupNow", url.Values{"includeHistory": {"false"}})
	if status != http.StatusForbidden {
		t.Fatalf("deleted-admin backup status = %d, want 403", status)
	}
}

func TestDatabaseAdminPanelSessionAuthorization(t *testing.T) {
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	srv := httptest.NewServer(loginEngine(t))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/databaseAdmin", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated panel status = %d, want 401", resp.StatusCode)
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

	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/api/databaseAdmin", nil)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var msg Msg
	if err := json.Unmarshal(body, &msg); err != nil || !msg.Success {
		t.Fatalf("authenticated panel databaseAdmin failed: status=%d body=%s", resp.StatusCode, body)
	}

	backupForm := url.Values{"includeHistory": {"false"}}
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/databaseBackupNow", strings.NewReader(backupForm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	var backupMsg Msg
	if err := json.Unmarshal(body, &backupMsg); err != nil || !backupMsg.Success {
		t.Fatalf("session backup failed: status=%d body=%s", resp.StatusCode, body)
	}
}

func TestDatabaseAdminRestoreConfirmHonorsOperationLock(t *testing.T) {
	previousRestart := triggerRestart
	triggerRestart = func() error { return nil }
	defer func() { triggerRestart = previousRestart }()

	srv, token := saveAdminTokenServer(t)
	defer srv.Close()
	client := srv.Client()
	db := database.GetDB()
	if err := db.Create(&model.Client{Name: "lock-alice", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}

	backupPath := filepath.Join(t.TempDir(), "lock.suibak")
	f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.BuildBackup(f, ""); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	backupBytes, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	body, contentType := multipartBackupBody(t, "lock.suibak", backupBytes)
	_, previewRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restorePreview", token, body, contentType)
	var previewMsg Msg
	if err := json.Unmarshal(previewRaw, &previewMsg); err != nil || !previewMsg.Success {
		t.Fatalf("preview failed: %s", previewRaw)
	}
	var previewObj struct {
		UploadID string `json:"uploadId"`
	}
	decodeAdminObj(t, previewMsg, &previewObj)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- service.WithDatabaseOperation(func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	confirmBody, _ := json.Marshal(map[string]string{"uploadId": previewObj.UploadID})
	_, busyConfirmRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restoreConfirm", token, bytes.NewReader(confirmBody), "application/json")
	var busyConfirm Msg
	if err := json.Unmarshal(busyConfirmRaw, &busyConfirm); err != nil {
		t.Fatal(err)
	}
	if busyConfirm.Success || !strings.Contains(busyConfirm.Msg, "another database operation is in progress") {
		t.Fatalf("restoreConfirm under lock = %s", busyConfirmRaw)
	}
	_, busyBackup, _ := postAdminForm(t, client, srv.URL, token, "databaseBackupNow", url.Values{"includeHistory": {"false"}})
	if busyBackup.Success || !strings.Contains(busyBackup.Msg, "another database operation is in progress") {
		t.Fatalf("backupNow under lock = %+v", busyBackup)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	_, confirmRaw := apiRequest(t, client, http.MethodPost, srv.URL+"/apiv2/restoreConfirm", token, bytes.NewReader(confirmBody), "application/json")
	var confirmMsg Msg
	if err := json.Unmarshal(confirmRaw, &confirmMsg); err != nil || !confirmMsg.Success {
		t.Fatalf("restoreConfirm after release failed: %s", confirmRaw)
	}
	var restored model.Client
	if err := database.GetDB().Where("name = ?", "lock-alice").First(&restored).Error; err != nil {
		t.Fatalf("restored client missing: %v", err)
	}
}
