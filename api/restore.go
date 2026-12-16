package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"reflect"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

type pendingRestore struct {
	path        string
	actorID     uint
	fingerprint string
	manifest    database.BackupManifest
	expires     time.Time
	timer       *time.Timer
}

// restoreUploadFingerprint identifies the exact uploaded bytes the operator
// previewed so a replacement file cannot be restored under the same preview id.
func restoreUploadFingerprint(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// revalidatePendingRestore reuses the existing backup inspector and
// same-backend compatibility check, and refuses content that differs from the
// exact file and manifest shown at preview time. It runs inside the
// maintenance lock before RestoreBackupConfirmed writes anything; the original
// preview manifest is also carried into RestoreBackupConfirmed so the inner
// reopened-stream validation binds that confirmed manifest rather than a fresh
// inspection of a later file.
func revalidatePendingRestore(p *pendingRestore) error {
	fingerprint, err := restoreUploadFingerprint(p.path)
	if err != nil {
		return common.NewError("previewed backup file is no longer readable; restore aborted")
	}
	if p.fingerprint == "" || fingerprint != p.fingerprint {
		return common.NewError("backup file changed after preview; restore aborted")
	}
	manifest, err := database.InspectBackup(p.path)
	if err != nil {
		return common.NewError("backup file changed or became invalid after preview; restore aborted")
	}
	if !reflect.DeepEqual(manifest, &p.manifest) {
		return common.NewError("backup content changed after preview; restore aborted")
	}
	if err := database.CheckRestoreCompatibility(manifest); err != nil {
		return common.NewError("previewed backup is no longer compatible: ", err)
	}
	again, err := restoreUploadFingerprint(p.path)
	if err != nil || again != p.fingerprint {
		return common.NewError("backup file changed before restore; restore aborted")
	}
	return nil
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

// afterRestorePreviewRevalidate is a test seam invoked after the outer
// fingerprint/manifest/compatibility revalidation and immediately before the
// restore call, to reproduce a swap at the last outer boundary. Nil in
// production; it is never read from request data or environment settings.
var afterRestorePreviewRevalidate func(path string)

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

// clearPendingRestores drops every uploaded preview that cannot cross a
// database switch. Stop timers before deleting entries under the mutex, then
// remove files outside it so a timer callback cannot deadlock or resurrect a
// removed preview. Callers invoke this inside the exclusive switch section.
func clearPendingRestores() {
	var paths []string
	pendingRestoreMu.Lock()
	for id, p := range pendingRestores {
		if p.timer != nil {
			p.timer.Stop()
		}
		delete(pendingRestores, id)
		if p.path != "" {
			paths = append(paths, p.path)
		}
	}
	pendingRestoreMu.Unlock()
	for _, path := range paths {
		_ = os.Remove(path)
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
	fingerprint, err := restoreUploadFingerprint(tmpPath)
	if err != nil {
		os.Remove(tmpPath)
		jsonMsg(c, "", common.NewError("unable to read uploaded backup"))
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
		path:        tmpPath,
		actorID:     identity.ID,
		fingerprint: fingerprint,
		manifest:    *manifest,
		expires:     time.Now().Add(pendingRestoreTTL),
	}
	entry.timer = time.AfterFunc(pendingRestoreTTL, func() { expirePendingRestore(uploadID) })
	pendingRestoreMu.Lock()
	pendingRestores[uploadID] = entry
	pendingRestoreMu.Unlock()

	resp.UploadID = uploadID
	jsonObj(c, resp, nil)
}

// protectedRestoreError maps guard failures to safe fixed messages so a
// ledger/spool path or internal detail is never returned to HTTP clients.
// Migration commit uncertainty stays unchanged for the existing quarantine
// branch that runs before this helper.
func protectedRestoreError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, service.ErrTrafficCycleLifecycleUnproven):
		return common.NewError("protected restore rejected: core stop and traffic settlement could not be confirmed")
	case errors.Is(err, service.ErrTrafficNeedsReconciliation):
		return common.NewError("protected restore rejected: traffic accounting requires manual reconciliation")
	case errors.Is(err, service.ErrTrafficSpoolReplayRequired):
		return common.NewError("protected restore rejected: traffic accounting has unconfirmed pending entries")
	case errors.Is(err, service.ErrTrafficTargetMismatch):
		return common.NewError("protected restore rejected: traffic accounting target mismatch")
	case errors.Is(err, service.ErrTrafficBatchConflict):
		return common.NewError("protected restore rejected: traffic accounting batch conflict")
	case errors.Is(err, service.ErrTrafficRestoredSnapshot):
		return common.NewError("protected restore rejected: traffic accounting snapshot verification failed")
	default:
		return common.NewError("protected restore failed")
	}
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
	outcomeUncertain := false
	authRefreshFailed := false
	err := service.WithDatabaseOperation(func() error {
		cleanupPendingRestores()
		pendingRestoreMu.Lock()
		pending, ok := pendingRestores[uploadID]
		if ok && pending.actorID != identity.ID {
			pendingRestoreMu.Unlock()
			return common.NewError("not authorized for this restore request")
		}
		if ok {
			if a.trafficRestoreGuard != nil {
				// The explicit guard settles its own tracker and cannot run
				// while this handler holds the default lifecycle lock.
				if err := service.CheckLegacyStatsBeforeDatabaseSwitch(); err != nil {
					pendingRestoreMu.Unlock()
					return err
				}
			} else {
				// Keep the authorized upload available while the default
				// tracker or pending traffic still belongs to the live DB.
				release, err := service.BeginLegacyStatsDatabaseSwitch()
				if err != nil {
					pendingRestoreMu.Unlock()
					return err
				}
				defer release()
			}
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

		if err := revalidatePendingRestore(&pending); err != nil {
			return err
		}
		if afterRestorePreviewRevalidate != nil {
			afterRestorePreviewRevalidate(pending.path)
		}
		var restored database.RestoreResult
		var restoreErr error
		if a.trafficRestoreGuard != nil {
			// Already inside the existing admin authorization, preview
			// revalidation and switch exclusive section; the explicit guard
			// must not acquire the switch exclusive again or stop HTTP.
			restored, restoreErr = a.trafficRestoreGuard(c.Request.Context(), pending.path, &pending.manifest)
		} else {
			restored, restoreErr = database.RestoreBackupConfirmed(pending.path, &pending.manifest)
		}
		result = restored
		if restoreErr != nil {
			if database.IsMigrationCommitUncertain(restoreErr) {
				outcomeUncertain = true
				invalidateAfterDatabaseSwitch()
				abandonDatabaseSwitchAuth(c)
				quarantineDatabaseSwitchAfterCleanup(restoreOutcomeUncertainMessage)
				return common.NewError(restoreOutcomeUncertainMessage)
			}
			if a.trafficRestoreGuard != nil {
				return protectedRestoreError(restoreErr)
			}
			return restoreErr
		}
		// Still exclusive here: old selections, continuations, previews and
		// administrator credentials from the replaced database can never be
		// used against the new one.
		invalidateAfterDatabaseSwitch()
		if refreshErr := refreshDatabaseSwitchAuth(c); refreshErr != nil {
			authRefreshFailed = true
			abandonDatabaseSwitchAuth(c)
			quarantineDatabaseSwitchAfterCleanup(restoreAuthRefreshFailedMessage)
			return common.NewError(restoreAuthRefreshFailedMessage)
		}
		return nil
	})
	if outcomeUncertain {
		writeDatabaseSwitchFailure(c, restoreOutcomeUncertainMessage)
		return
	}
	if authRefreshFailed {
		writeDatabaseSwitchFailure(c, restoreAuthRefreshFailedMessage)
		return
	}
	if err != nil {
		databaseAdminError(c, err)
		return
	}
	if restartErr := triggerRestart(); restartErr != nil {
		abandonDatabaseSwitchAuth(c)
		quarantineDatabaseSwitchAfterCleanup(restoreRestartFailedMessage)
		writeDatabaseSwitchFailure(c, restoreRestartFailedMessage)
		return
	}
	jsonObj(c, map[string]any{"safetyBackup": result.SafetyBackup, "manifest": result.Manifest}, nil)
}
