package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func registerFleetBackupRoutes(g *gin.RouterGroup, apiSvc *ApiService) {
	svc := &service.FleetBackupService{}
	fb := g.Group("/fleetBackups")
	{
		fb.GET("/targets", func(c *gin.Context) {
			targets, err := svc.ListTargets()
			if err != nil {
				jsonMsg(c, "fleetBackups", err)
				return
			}
			jsonObj(c, targets, nil)
		})
		fb.GET("/coverage", func(c *gin.Context) {
			cov, err := svc.GetCoverage()
			if err != nil {
				jsonMsg(c, "fleetBackups", err)
				return
			}
			jsonObj(c, cov, nil)
		})
		fb.GET("/archives", func(c *gin.Context) {
			page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
			pageSize, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
			resp, err := svc.ListArchives(page, pageSize, c.Query("targetKey"), c.Query("trigger"), c.Query("search"))
			if err != nil {
				jsonMsg(c, "fleetBackups", err)
				return
			}
			jsonObj(c, resp, nil)
		})
		fb.POST("/run", func(c *gin.Context) {
			identity, ok := requireDatabaseAdmin(c)
			if !ok {
				return
			}
			var req service.FleetBackupRunRequest
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body: " + err.Error()})
				return
			}
			ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Minute)
			defer cancel()
			res, err := svc.RunBackup(ctx, req, identity.Username, "manual", 0, "", 0)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonObj(c, res, nil)
		})
		fb.GET("/archives/:id/download", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			archive, err := svc.GetArchive(id)
			if err != nil {
				handleFleetDBErr(c, err)
				return
			}
			absPath, err := svc.ResolveArchivePath(archive)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			if _, err := os.Stat(absPath); err != nil {
				c.JSON(http.StatusNotFound, Msg{Success: false, Msg: "backup file not found"})
				return
			}
			downloadName := filepath.Base(absPath)
			c.Header("Content-Type", "application/octet-stream")
			c.Header("Content-Disposition", "attachment; filename="+downloadName)
			c.File(absPath)
		})
		fb.POST("/archives/upload", func(c *gin.Context) {
			identity, ok := requireDatabaseAdmin(c)
			if !ok {
				return
			}
			// Guard against unbounded upload sizes (512 MiB cap).
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 512<<20)
			file, _, err := c.Request.FormFile("file")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "missing backup file field 'file'"})
				return
			}
			defer file.Close()
			tmp, err := os.CreateTemp("", "s-ui-fleet-upload-*.suibak")
			if err != nil {
				c.JSON(http.StatusInternalServerError, Msg{Success: false, Msg: err.Error()})
				return
			}
			tmpPath := tmp.Name()
			defer os.Remove(tmpPath)
			if _, err := io.Copy(tmp, file); err != nil {
				_ = tmp.Close()
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			if err := tmp.Close(); err != nil {
				c.JSON(http.StatusInternalServerError, Msg{Success: false, Msg: err.Error()})
				return
			}
			archive, err := svc.ImportUploadedArchive(tmpPath, c.PostForm("targetKey"), c.PostForm("remark"), identity.Username)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonMsgObj(c, "save", archive, nil)
		})
		fb.POST("/archives/batchDelete", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			var body struct {
				IDs []uint `json:"ids"`
			}
			if err := c.ShouldBindJSON(&body); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body"})
				return
			}
			res, err := svc.BatchDeleteArchives(body.IDs)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonObj(c, res, nil)
		})
		fb.POST("/archives/:id/verify", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			res, err := svc.VerifyArchive(id)
			if err != nil {
				handleFleetDBErr(c, err)
				return
			}
			jsonObj(c, res, nil)
		})
		fb.PATCH("/archives/:id", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			var body struct {
				Locked *bool   `json:"locked"`
				Remark *string `json:"remark"`
			}
			if err := c.ShouldBindJSON(&body); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body"})
				return
			}
			row, err := svc.UpdateArchive(id, body.Locked, body.Remark)
			if err != nil {
				handleFleetDBErr(c, err)
				return
			}
			jsonMsgObj(c, "save", row, nil)
		})
		fb.DELETE("/archives/:id", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			if err := svc.DeleteArchive(id); err != nil {
				if errors.Is(err, service.ErrArchiveLocked) {
					c.JSON(http.StatusConflict, Msg{
						Success: false,
						Msg:     err.Error(),
						Obj:     gin.H{"code": "ARCHIVE_LOCKED"},
					})
					return
				}
				handleFleetDBErr(c, err)
				return
			}
			jsonMsg(c, "del", nil)
		})
		fb.POST("/archives/:id/restorePreview", func(c *gin.Context) {
			identity, ok := requireDatabaseAdmin(c)
			if !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			var body struct {
				TargetKey string `json:"targetKey"`
			}
			_ = c.ShouldBindJSON(&body)
			ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Minute)
			defer cancel()
			res, err := svc.PrepareRestorePreview(ctx, id, body.TargetKey, identity.ID, identity.Username, prepareLocalRestorePreview)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonObj(c, res, nil)
		})
		fb.POST("/archives/:id/restoreConfirm", func(c *gin.Context) {
			identity, ok := requireDatabaseAdmin(c)
			if !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			var body struct {
				PreviewToken string `json:"previewToken"`
			}
			if err := c.ShouldBindJSON(&body); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body"})
				return
			}
			ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Minute)
			defer cancel()
			localConfirm := func(uploadID string, actorID uint, _ string) (string, error) {
				return confirmLocalRestore(c, apiSvc, uploadID, actorID)
			}
			res, err := svc.ConfirmRestore(ctx, id, body.PreviewToken, identity.ID, identity.Username, localConfirm)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error(), Obj: res})
				return
			}
			jsonObj(c, res, nil)
		})
		fb.GET("/plans", func(c *gin.Context) {
			plans, err := svc.ListPlans()
			if err != nil {
				jsonMsg(c, "fleetBackups", err)
				return
			}
			jsonObj(c, plans, nil)
		})
		fb.POST("/plans", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			var in service.FleetBackupPlanInput
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body: " + err.Error()})
				return
			}
			plan, err := svc.CreatePlan(in)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonMsgObj(c, "save", plan, nil)
		})
		fb.PATCH("/plans/:id", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			var in service.FleetBackupPlanInput
			if err := c.ShouldBindJSON(&in); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body: " + err.Error()})
				return
			}
			plan, err := svc.UpdatePlan(id, in)
			if err != nil {
				handleFleetDBErr(c, err)
				return
			}
			jsonMsgObj(c, "save", plan, nil)
		})
		fb.DELETE("/plans/:id", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			if err := svc.DeletePlan(id); err != nil {
				handleFleetDBErr(c, err)
				return
			}
			jsonMsg(c, "del", nil)
		})
		fb.POST("/plans/:id/runNow", func(c *gin.Context) {
			identity, ok := requireDatabaseAdmin(c)
			if !ok {
				return
			}
			id, err := parseUintIDParam(c, "id")
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Minute)
			defer cancel()
			res, err := svc.RunPlanNow(ctx, id, identity.Username)
			if err != nil {
				handleFleetDBErr(c, err)
				return
			}
			jsonObj(c, res, nil)
		})
		fb.GET("/logs", func(c *gin.Context) {
			page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
			pageSize, _ := strconv.Atoi(c.DefaultQuery("pageSize", "20"))
			resp, err := svc.ListLogs(page, pageSize, c.Query("action"), c.Query("status"), c.Query("targetKey"), c.Query("trigger"), c.Query("runId"))
			if err != nil {
				jsonMsg(c, "fleetBackups", err)
				return
			}
			jsonObj(c, resp, nil)
		})
		fb.POST("/logs/prune", func(c *gin.Context) {
			if _, ok := requireDatabaseAdmin(c); !ok {
				return
			}
			var body struct {
				OlderThanDays int `json:"olderThanDays"`
			}
			if err := c.ShouldBindJSON(&body); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body"})
				return
			}
			deleted, err := svc.PruneLogs(body.OlderThanDays)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonObj(c, gin.H{"deletedCount": deleted}, nil)
		})
	}
}

func parseUintIDParam(c *gin.Context, param string) (uint, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(c.Param(param)), 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("invalid id")
	}
	return uint(id), nil
}

func handleFleetDBErr(c *gin.Context, err error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, Msg{Success: false, Msg: "record not found"})
		return
	}
	c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
}

// prepareLocalRestorePreview stages a verified hub archive inside pendingRestores
// so RestoreConfirm reuses the exact same fingerprint/manifest/safety guarantees.
func prepareLocalRestorePreview(filePath string, actorID uint) (uploadID string, manifest *database.BackupManifest, currentDBType, currentVersion string, compatible bool, reason string, err error) {
	src, err := os.Open(filePath)
	if err != nil {
		return "", nil, "", "", false, "", err
	}
	defer src.Close()

	tmp, err := os.CreateTemp("", "s-ui-fleet-restore-*.suibak")
	if err != nil {
		return "", nil, "", "", false, "", err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return "", nil, "", "", false, "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, "", "", false, "", err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, "", "", false, "", err
	}
	manifest, err = database.InspectBackup(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, "", "", false, "", err
	}
	fp, err := restoreUploadFingerprint(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, "", "", false, "", err
	}
	compatErr := database.CheckRestoreCompatibility(manifest)
	currentDBType, _ = config.GetDBType()
	currentVersion = config.GetVersion()
	compatible = compatErr == nil
	if compatErr != nil {
		reason = compatErr.Error()
	}

	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, "", "", false, "", err
	}
	uploadID = hex.EncodeToString(raw[:])
	cleanupPendingRestores()
	entry := pendingRestore{
		path:        tmpPath,
		actorID:     actorID,
		fingerprint: fp,
		manifest:    *manifest,
		expires:     time.Now().Add(pendingRestoreTTL),
	}
	entry.timer = time.AfterFunc(pendingRestoreTTL, func() { expirePendingRestore(uploadID) })
	pendingRestoreMu.Lock()
	pendingRestores[uploadID] = entry
	pendingRestoreMu.Unlock()
	return uploadID, manifest, currentDBType, currentVersion, compatible, reason, nil
}

// confirmLocalRestore executes the existing pendingRestore validation and switch.
func confirmLocalRestore(c *gin.Context, apiSvc *ApiService, uploadID string, actorID uint) (string, error) {
	cleanupPendingRestores()
	pendingRestoreMu.Lock()
	pending, ok := pendingRestores[uploadID]
	if !ok {
		pendingRestoreMu.Unlock()
		return "", errors.New("unknown or expired restore upload")
	}
	if pending.actorID != actorID {
		pendingRestoreMu.Unlock()
		return "", errors.New("not authorized for this restore request")
	}
	if pending.timer != nil {
		pending.timer.Stop()
	}
	delete(pendingRestores, uploadID)
	pendingRestoreMu.Unlock()
	defer os.Remove(pending.path)

	if err := service.WithDatabaseOperation(func() error {
		if err := revalidatePendingRestore(&pending); err != nil {
			return err
		}
		if apiSvc != nil && apiSvc.trafficRestoreGuard != nil {
			_, err := apiSvc.trafficRestoreGuard(c.Request.Context(), pending.path, &pending.manifest)
			return err
		}
		if service.DefaultRestoreCoreActive() {
			stopCtx, cancel := context.WithTimeout(c.Request.Context(), defaultRestoreStopTimeout)
			stopErr := service.StopDefaultCoreAndSettleForConfirmedRestore(stopCtx, &apiSvc.ConfigService)
			cancel()
			if stopErr != nil {
				return confirmedRestoreBlockedError(stopErr)
			}
		}
		release, err := service.BeginLegacyStatsDatabaseSwitch()
		if err != nil {
			return confirmedRestoreBlockedError(err)
		}
		defer release()
		if _, err := database.RestoreBackupConfirmed(pending.path, &pending.manifest); err != nil {
			return err
		}
		invalidateAfterDatabaseSwitch()
		return nil
	}); err != nil {
		return "", err
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		triggerRestart()
	}()
	return "restore completed, panel reloading", nil
}
