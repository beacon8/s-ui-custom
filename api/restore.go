package api

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

type pendingRestore struct {
	path     string
	actorID  uint
	manifest database.BackupManifest
	expires  time.Time
	timer    *time.Timer
}

var (
	pendingRestoreMu sync.Mutex
	pendingRestores  = map[string]pendingRestore{}
)

// pendingRestoreTTL is a variable so tests can exercise expiry without waiting 15 minutes.
var pendingRestoreTTL = 15 * time.Minute

// triggerRestart is a variable so tests can avoid sending SIGHUP to the test
// binary; production reloads the panel after a successful restore.
var triggerRestart = database.SendSighup

func cleanupPendingRestores() {
	now := time.Now()
	var expired []string
	pendingRestoreMu.Lock()
	for id, p := range pendingRestores {
		if now.After(p.expires) {
			if p.timer != nil {
				p.timer.Stop()
			}
			delete(pendingRestores, id)
			expired = append(expired, p.path)
		}
	}
	pendingRestoreMu.Unlock()
	for _, path := range expired {
		os.Remove(path)
	}
}

func expirePendingRestore(uploadID string) {
	pendingRestoreMu.Lock()
	p, ok := pendingRestores[uploadID]
	if ok {
		delete(pendingRestores, uploadID)
	}
	pendingRestoreMu.Unlock()
	if ok {
		os.Remove(p.path)
	}
}

type restorePreviewResponse struct {
	UploadID       string                     `json:"uploadId"`
	Manifest       database.BackupManifest    `json:"manifest"`
	CurrentDBType  string                     `json:"currentDbType"`
	CurrentVersion string                     `json:"currentVersion"`
	Compatible     bool                       `json:"compatible"`
	Reason         string                     `json:"reason,omitempty"`
	Tables         []database.BackupTableInfo `json:"tables"`
}

// RestorePreview accepts an uploaded .suibak, validates the whole stream and
// returns its manifest/scope without touching the live database. The caller
// confirms with RestoreConfirm using the returned upload id.
func (a *ApiService) RestorePreview(c *gin.Context) {
	identity, ok := requireDatabaseAdmin(c)
	if !ok {
		return
	}
	file, _, err := c.Request.FormFile("backup")
	if err != nil {
		jsonMsg(c, "", common.NewError("missing backup file"))
		return
	}
	defer file.Close()

	tmp, err := os.CreateTemp("", "s-ui-restore-*.suibak")
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, file); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		jsonMsg(c, "", err)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		jsonMsg(c, "", err)
		return
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		os.Remove(tmpPath)
		jsonMsg(c, "", err)
		return
	}

	manifest, err := database.InspectBackup(tmpPath)
	if err != nil {
		os.Remove(tmpPath)
		jsonMsg(c, "", err)
		return
	}

	compatErr := database.CheckRestoreCompatibility(manifest)
	currentType, _ := config.GetDBType()
	resp := restorePreviewResponse{
		Manifest:       *manifest,
		CurrentDBType:  currentType,
		CurrentVersion: config.GetVersion(),
		Compatible:     compatErr == nil,
		Tables:         manifest.Tables,
	}
	if compatErr != nil {
		resp.Reason = compatErr.Error()
	}

	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		os.Remove(tmpPath)
		jsonMsg(c, "", err)
		return
	}
	uploadID := hex.EncodeToString(raw[:])

	cleanupPendingRestores()
	entry := pendingRestore{
		path:     tmpPath,
		actorID:  identity.ID,
		manifest: *manifest,
		expires:  time.Now().Add(pendingRestoreTTL),
	}
	entry.timer = time.AfterFunc(pendingRestoreTTL, func() { expirePendingRestore(uploadID) })
	pendingRestoreMu.Lock()
	pendingRestores[uploadID] = entry
	pendingRestoreMu.Unlock()

	resp.UploadID = uploadID
	jsonObj(c, resp, nil)
}

// RestoreConfirm restores the previously previewed upload after writing a
// safety backup, inside one transaction with staging tables.
func (a *ApiService) RestoreConfirm(c *gin.Context) {
	identity, ok := requireDatabaseAdmin(c)
	if !ok {
		return
	}
	uploadID := c.PostForm("uploadId")
	if uploadID == "" {
		var body struct {
			UploadID string `json:"uploadId"`
		}
		_ = c.ShouldBindJSON(&body)
		uploadID = body.UploadID
	}
	if uploadID == "" {
		jsonMsg(c, "", common.NewError("missing uploadId"))
		return
	}
	var result database.RestoreResult
	err := service.WithDatabaseOperation(func() error {
		cleanupPendingRestores()
		pendingRestoreMu.Lock()
		pending, ok := pendingRestores[uploadID]
		if ok && pending.actorID != identity.ID {
			pendingRestoreMu.Unlock()
			return common.NewError("not authorized for this restore request")
		}
		if ok {
			if pending.timer != nil {
				pending.timer.Stop()
			}
			delete(pendingRestores, uploadID)
		}
		pendingRestoreMu.Unlock()
		if !ok {
			return common.NewError("unknown or expired restore upload")
		}
		defer os.Remove(pending.path)

		restored, restoreErr := database.RestoreBackup(pending.path)
		result = restored
		return restoreErr
	})
	if err != nil {
		databaseAdminError(c, err)
		return
	}
	_ = triggerRestart()
	jsonObj(c, map[string]any{"safetyBackup": result.SafetyBackup, "manifest": result.Manifest}, nil)
}
