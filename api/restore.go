package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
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
// layout/version compatibility check (older layouts normalized, cross-engine
// converted, newer/unknown versions refused), and refuses content that differs
// from the exact file and manifest shown at preview time. It runs inside the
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

var defaultRestoreStopTimeout = 30 * time.Second

type restoreConfirmInput struct {
	uploadID          string
	confirmOverwrite  bool
	confirmDisconnect bool
}

func restoreConfirmBoolField(payload map[string]json.RawMessage, key string) bool {
	raw, ok := payload[key]
	if !ok {
		return false
	}
	var value bool
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		text = strings.TrimSpace(text)
		return text == "true" || text == "1"
	}
	return false
}

func parseRestoreConfirmInput(c *gin.Context) restoreConfirmInput {
	var in restoreConfirmInput
	contentType := strings.ToLower(c.GetHeader("Content-Type"))
	if strings.Contains(contentType, "application/json") {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 8192))
		if err != nil {
			return in
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(body, &payload) != nil {
			return in
		}
		if raw, ok := payload["uploadId"]; ok {
			_ = json.Unmarshal(raw, &in.uploadID)
		}
		in.confirmOverwrite = restoreConfirmBoolField(payload, "confirmOverwrite")
		in.confirmDisconnect = restoreConfirmBoolField(payload, "confirmDisconnect")
		return in
	}
	in.uploadID = c.PostForm("uploadId")
	if raw := strings.TrimSpace(c.PostForm("confirmOverwrite")); raw == "true" || raw == "1" {
		in.confirmOverwrite = true
	}
	if raw := strings.TrimSpace(c.PostForm("confirmDisconnect")); raw == "true" || raw == "1" {
		in.confirmDisconnect = true
	}
	if in.uploadID == "" {
		var body struct {
			UploadID          string `json:"uploadId"`
			ConfirmOverwrite  bool   `json:"confirmOverwrite"`
			ConfirmDisconnect bool   `json:"confirmDisconnect"`
		}
		if json.NewDecoder(io.LimitReader(c.Request.Body, 8192)).Decode(&body) == nil {
			in.uploadID = body.UploadID
			in.confirmOverwrite = in.confirmOverwrite || body.ConfirmOverwrite
			in.confirmDisconnect = in.confirmDisconnect || body.ConfirmDisconnect
		}
	}
	return in
}

// confirmedRestoreBlockedError maps confirmed-default-restore stop/settlement
// failures to fixed Chinese messages without leaking internal ledger paths.
func confirmedRestoreBlockedError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "requires reconciliation"):
		return common.NewError("存在待人工核对的流量记录，数据库恢复已阻断；请先完成对账后再试")
	case strings.Contains(msg, "traffic settlement is pending"):
		return common.NewError("仍有未结流量，数据库恢复已阻断；请先完成流量结清后再试")
	case strings.Contains(msg, "outcome is unknown"):
		return common.NewError("流量结清结果未决，数据库恢复已阻断；请先人工核对后再试")
	case strings.Contains(msg, "old core stop is unconfirmed"):
		return common.NewError("旧核心停止结果未确认，数据库恢复已阻断；请人工核对后再试")
	case strings.Contains(msg, "old tracker can still hold traffic"):
		return common.NewError("旧核心仍在运行，数据库恢复已阻断；请明确确认覆盖并接受断网后再试")
	case errors.Is(err, service.ErrTrafficTargetMismatch) || strings.Contains(msg, "generation") || strings.Contains(msg, "target"):
		return common.NewError("数据库代次或目标已变化，数据库恢复已阻断")
	case errors.Is(err, service.ErrTrafficCycleLifecycleUnproven):
		return common.NewError("旧核心停止或流量结清未能确认，数据库恢复已阻断；请人工核对后再试")
	default:
		return common.NewError("恢复前安全检查未通过，数据库恢复已阻断：" + service.SanitizeDatabaseError(err))
	}
}

// RestoreConfirm restores the previously previewed upload after writing a
// safety backup, inside one transaction with staging tables.
func (a *ApiService) RestoreConfirm(c *gin.Context) {
	identity, ok := requireDatabaseAdmin(c)
	if !ok {
		return
	}
	in := parseRestoreConfirmInput(c)
	uploadID := in.uploadID
	if uploadID == "" {
		jsonMsg(c, "", common.NewError("missing uploadId"))
		return
	}
	confirmed := in.confirmOverwrite && in.confirmDisconnect
	var result database.RestoreResult
	outcomeUncertain := false
	authRefreshFailed := false
	defaultCoreStopped := false
	err := service.WithDatabaseOperation(func() error {
		cleanupPendingRestores()
		pendingRestoreMu.Lock()
		pending, ok := pendingRestores[uploadID]
		if ok && pending.actorID != identity.ID {
			pendingRestoreMu.Unlock()
			return common.NewError("not authorized for this restore request")
		}
		if a.trafficRestoreGuard == nil && ok && service.DefaultRestoreCoreActive() {
			pendingRestoreMu.Unlock()
			// Keep the authorized preview available while pending/rejected
			// traffic or a stop marker still blocks the switch.
			if preErr := service.CheckLegacyStatsBeforeDatabaseSwitch(); preErr != nil {
				if confirmed {
					return confirmedRestoreBlockedError(preErr)
				}
				return preErr
			}
			if !confirmed {
				return common.NewError("请明确确认覆盖当前数据并接受恢复期间断网后再恢复；the old tracker can still hold traffic; enable maintenance and wait for the orderly stop before retrying the database switch")
			}
			pendingRestoreMu.Lock()
			current, still := pendingRestores[uploadID]
			if !still {
				pendingRestoreMu.Unlock()
				return common.NewError("unknown or expired restore upload")
			}
			if current.actorID != identity.ID {
				pendingRestoreMu.Unlock()
				return common.NewError("not authorized for this restore request")
			}
			if current.timer != nil {
				current.timer.Stop()
			}
			delete(pendingRestores, uploadID)
			pendingRestoreMu.Unlock()
			pending = current
			defer os.Remove(pending.path)

			// Validate the exact previewed backup before stopping the old core.
			if err := revalidatePendingRestore(&pending); err != nil {
				return common.NewError("恢复前预览校验失败，备份文件在预览后发生变化或不再兼容，恢复已中止")
			}
			if afterRestorePreviewRevalidate != nil {
				afterRestorePreviewRevalidate(pending.path)
			}
			stopCtx, cancel := context.WithTimeout(c.Request.Context(), defaultRestoreStopTimeout)
			stopErr := service.StopDefaultCoreAndSettleForConfirmedRestore(stopCtx, &a.ConfigService)
			cancel()
			if stopErr != nil {
				return confirmedRestoreBlockedError(stopErr)
			}
			defaultCoreStopped = true
			// Now run the existing default switch protection across replacement.
			release, err := service.BeginLegacyStatsDatabaseSwitch()
			if err != nil {
				return confirmedRestoreBlockedError(err)
			}
			defer release()

			restored, restoreErr := database.RestoreBackupConfirmed(pending.path, &pending.manifest)
			result = restored
			if restoreErr != nil {
				if database.IsMigrationCommitUncertain(restoreErr) {
					outcomeUncertain = true
					invalidateAfterDatabaseSwitch()
					abandonDatabaseSwitchAuth(c)
					quarantineDatabaseSwitchAfterCleanup(restoreOutcomeUncertainMessage)
					return common.NewError(restoreOutcomeUncertainMessage)
				}
				return restoreErr
			}
			invalidateAfterDatabaseSwitch()
			if refreshErr := refreshDatabaseSwitchAuth(c); refreshErr != nil {
				authRefreshFailed = true
				abandonDatabaseSwitchAuth(c)
				quarantineDatabaseSwitchAfterCleanup(restoreAuthRefreshFailedMessage)
				return common.NewError(restoreAuthRefreshFailedMessage)
			}
			return nil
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
					if confirmed {
						return confirmedRestoreBlockedError(err)
					}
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
			if a.trafficRestoreGuard == nil && confirmed {
				return common.NewError("恢复前预览校验失败，备份文件在预览后发生变化或不再兼容，恢复已中止")
			}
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
			if confirmed {
				return common.NewError("恢复失败，原数据库保持安全：" + service.SanitizeDatabaseError(restoreErr))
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
		if defaultCoreStopped {
			if recErr := service.RecoverDefaultCoreAfterFailedRestore(&a.ConfigService); recErr != nil {
				databaseAdminError(c, common.NewError("恢复失败且原数据库保持安全，但核心服务未能自动恢复，请人工核对："+service.SanitizeDatabaseError(err)+"；"+service.SanitizeDatabaseError(recErr)))
				return
			}
			databaseAdminError(c, common.NewError("恢复失败，原数据库保持安全，核心服务已恢复："+service.SanitizeDatabaseError(err)))
			return
		}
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
