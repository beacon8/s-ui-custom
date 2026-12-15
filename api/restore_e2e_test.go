package api

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func multipartBackupBody(t *testing.T, filename string, data []byte) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("backup", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return &body, writer.FormDataContentType()
}

func TestBackupDownloadAndRestoreAPI(t *testing.T) {
	previousRestart := triggerRestart
	triggerRestart = func() error { return nil }
	defer func() { triggerRestart = previousRestart }()
	srv, token, _ := apiv2TestServer(t)
	db := database.GetDB()

	client := &model.Client{
		Name: "api-alice", Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}

	// Download the unified .suibak backup through the panel endpoint.
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/apiv2/getdb", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	backupBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("getdb status = %d body=%s", resp.StatusCode, backupBytes)
	}
	if !bytes.HasPrefix(backupBytes, []byte("SUIBAK1\n")) {
		t.Fatalf("getdb did not return a suibak container: %.20q", backupBytes)
	}

	// Mutate the live database, then preview and restore the backup.
	if err := db.Where("name = ?", "api-alice").Delete(&model.Client{}).Error; err != nil {
		t.Fatal(err)
	}
	body, contentType := multipartBackupBody(t, "backup.suibak", backupBytes)
	req, err = http.NewRequest(http.MethodPost, srv.URL+"/apiv2/restorePreview", body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Token", token)
	req.Header.Set("Content-Type", contentType)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var preview Msg
	if err := json.NewDecoder(resp.Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !preview.Success {
		t.Fatalf("restorePreview failed: %+v", preview)
	}
	raw, _ := json.Marshal(preview.Obj)
	var previewObj struct {
		UploadID   string `json:"uploadId"`
		Compatible bool   `json:"compatible"`
		Manifest   struct {
			DBType string `json:"dbType"`
			Tables []struct {
				Name string `json:"name"`
				Rows int64  `json:"rows"`
			} `json:"tables"`
		} `json:"manifest"`
	}
	if err := json.Unmarshal(raw, &previewObj); err != nil {
		t.Fatal(err)
	}
	if previewObj.UploadID == "" || !previewObj.Compatible || previewObj.Manifest.DBType == "" {
		t.Fatalf("preview = %s", raw)
	}
	var sawClients bool
	for _, table := range previewObj.Manifest.Tables {
		if table.Name == "clients" && table.Rows == 1 {
			sawClients = true
		}
	}
	if !sawClients {
		t.Fatalf("preview manifest missing clients row count: %s", raw)
	}
	// Preview must not have changed the live database yet.
	var count int64
	db.Model(&model.Client{}).Where("name = ?", "api-alice").Count(&count)
	if count != 0 {
		t.Fatal("preview modified live data")
	}

	confirmBody, _ := json.Marshal(map[string]string{"uploadId": previewObj.UploadID})
	req, err = http.NewRequest(http.MethodPost, srv.URL+"/apiv2/restoreConfirm", bytes.NewReader(confirmBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var confirm Msg
	if err := json.NewDecoder(resp.Body).Decode(&confirm); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !confirm.Success {
		t.Fatalf("restoreConfirm failed: %+v", confirm)
	}
	var restored model.Client
	if err := db.Where("name = ?", "api-alice").First(&restored).Error; err != nil {
		t.Fatalf("client not restored through API: %v", err)
	}

	// Garbage upload and unknown upload id are rejected.
	badBody, badType := multipartBackupBody(t, "bad.suibak", []byte("not a backup"))
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/apiv2/restorePreview", badBody)
	req.Header.Set("Token", token)
	req.Header.Set("Content-Type", badType)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var badPreview Msg
	_ = json.NewDecoder(resp.Body).Decode(&badPreview)
	resp.Body.Close()
	if badPreview.Success {
		t.Fatal("invalid backup accepted by preview")
	}

	unknownBody, _ := json.Marshal(map[string]string{"uploadId": "does-not-exist"})
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/apiv2/restoreConfirm", bytes.NewReader(unknownBody))
	req.Header.Set("Token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var unknown Msg
	_ = json.NewDecoder(resp.Body).Decode(&unknown)
	resp.Body.Close()
	if unknown.Success {
		t.Fatal("unknown upload id accepted")
	}
}
