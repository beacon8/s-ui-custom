package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

// databaseAdminIdentity is the authenticated panel user resolved from the
// existing session/token username to its current stable users.id row. The
// browser never supplies the id; deleting and recreating the same username
// produces a different id, so old previews cannot be taken over.
type databaseAdminIdentity struct {
	ID       uint
	Username string
}

// requireDatabaseAdmin verifies both that the request authenticated and that
// the authenticated username still exists as a panel user, returning the
// current stable user id. Token validation happens in checkToken; session
// validation in checkLogin. This extra check rejects a cached token/session
// whose user row was deleted or rebuilt under the same username, and gives
// database-management actions a single real authorization gate.
func requireDatabaseAdmin(c *gin.Context) (databaseAdminIdentity, bool) {
	actor := ""
	if value, ok := c.Get(tokenUserKey); ok {
		actor, _ = value.(string)
	}
	if actor == "" {
		actor = GetLoginUser(c)
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		c.AbortWithStatusJSON(http.StatusForbidden, Msg{Success: false, Msg: "not authorized"})
		return databaseAdminIdentity{}, false
	}
	db := database.GetDB()
	if db == nil {
		c.AbortWithStatusJSON(http.StatusForbidden, Msg{Success: false, Msg: "not authorized"})
		return databaseAdminIdentity{}, false
	}
	var user model.User
	if err := db.Model(&model.User{}).Select("id", "username").Where("username = ?", actor).Order("id ASC").First(&user).Error; err != nil || user.Id == 0 {
		c.AbortWithStatusJSON(http.StatusForbidden, Msg{Success: false, Msg: "not authorized"})
		return databaseAdminIdentity{}, false
	}
	return databaseAdminIdentity{ID: user.Id, Username: user.Username}, true
}

func databaseAdminError(c *gin.Context, err error) {
	jsonMsg(c, "", errors.New(service.SanitizeDatabaseError(err)))
}

func (a *ApiService) GetDatabaseAdmin(c *gin.Context) {
	if _, ok := requireDatabaseAdmin(c); !ok {
		return
	}
	status, err := (&service.DatabaseAdminService{}).GetStatus()
	if err != nil {
		databaseAdminError(c, err)
		return
	}
	jsonObj(c, status, nil)
}

func (a *ApiService) BackupNow(c *gin.Context) {
	if _, ok := requireDatabaseAdmin(c); !ok {
		return
	}
	includeHistory := false
	raw := strings.TrimSpace(c.PostForm("includeHistory"))
	if raw == "" {
		raw = strings.TrimSpace(c.Query("includeHistory"))
	}
	if raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			jsonMsg(c, "", common.NewError("includeHistory must be true or false"))
			return
		}
		includeHistory = parsed
	}
	info, err := (&service.DatabaseAdminService{}).BackupNow(includeHistory)
	if err != nil {
		databaseAdminError(c, err)
		return
	}
	jsonObj(c, info, nil)
}

func (a *ApiService) SaveBackupSchedule(c *gin.Context) {
	if _, ok := requireDatabaseAdmin(c); !ok {
		return
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(c.PostForm("enabled")))
	if err != nil {
		jsonMsg(c, "", common.NewError("enabled must be true or false"))
		return
	}
	includeHistory, err := strconv.ParseBool(strings.TrimSpace(c.PostForm("includeHistory")))
	if err != nil {
		jsonMsg(c, "", common.NewError("includeHistory must be true or false"))
		return
	}
	retention, err := strconv.Atoi(strings.TrimSpace(c.PostForm("retention")))
	if err != nil {
		jsonMsg(c, "", common.NewError("retention must be an integer"))
		return
	}
	update := service.ScheduledBackupUpdate{
		Enabled:        enabled,
		Time:           c.PostForm("time"),
		Timezone:       c.PostForm("timezone"),
		Retention:      retention,
		IncludeHistory: includeHistory,
	}
	cfg, err := (&service.DatabaseAdminService{}).SaveSchedule(update)
	if err != nil {
		databaseAdminError(c, err)
		return
	}
	jsonObj(c, cfg, nil)
}

func (a *ApiService) DownloadManagedBackup(c *gin.Context) {
	if _, ok := requireDatabaseAdmin(c); !ok {
		return
	}
	id := c.Query("id")
	if id == "" {
		id = c.PostForm("id")
	}
	f, path, err := (&service.DatabaseAdminService{}).OpenManagedBackup(id)
	if err != nil {
		databaseAdminError(c, err)
		return
	}
	defer f.Close()
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", "attachment; filename="+strings.TrimSpace(id))
	c.File(path)
}

// DatabaseMigrationPreflight validates a panel-controlled migration source and
// an independent empty server-managed target, returning only a safe DTO and a
// one-time confirmation id. Raw database reports, paths, DSNs and confirm
// tokens never leave the server.
func (a *ApiService) DatabaseMigrationPreflight(c *gin.Context) {
	identity, ok := requireDatabaseAdmin(c)
	if !ok {
		return
	}
	if strings.HasPrefix(c.ContentType(), "multipart/form-data") {
		if err := c.Request.ParseMultipartForm(32 << 20); err != nil {
			jsonMsg(c, "", common.NewError("invalid migration upload"))
			return
		}
		defer c.Request.MultipartForm.RemoveAll()
	}
	sourceKind := strings.TrimSpace(c.PostForm("sourceKind"))
	backupID := strings.TrimSpace(c.PostForm("backupId"))
	targetKind := strings.TrimSpace(c.PostForm("targetKind"))
	includeHistory := false
	if raw := strings.TrimSpace(c.PostForm("includeHistory")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			jsonMsg(c, "", common.NewError("includeHistory must be true or false"))
			return
		}
		includeHistory = parsed
	}
	req := service.MigrationPreflightRequest{
		ActorID:        identity.ID,
		SourceKind:     sourceKind,
		BackupID:       backupID,
		TargetKind:     targetKind,
		IncludeHistory: includeHistory,
	}
	if strings.EqualFold(sourceKind, service.MigrationSourceUploadKind) {
		file, _, err := c.Request.FormFile("sourceUpload")
		if err != nil {
			jsonMsg(c, "", common.NewError("missing sourceUpload .suibak file"))
			return
		}
		defer file.Close()
		req.Upload = io.Reader(file)
	}
	view, err := (&service.DatabaseAdminService{}).PreflightMigration(req)
	if err != nil {
		databaseAdminError(c, err)
		return
	}
	jsonObj(c, view, nil)
}

func (a *ApiService) DatabaseMigrationConfirm(c *gin.Context) {
	identity, ok := requireDatabaseAdmin(c)
	if !ok {
		return
	}
	migrationID := strings.TrimSpace(c.PostForm("migrationId"))
	if migrationID == "" {
		var body struct {
			MigrationID string `json:"migrationId"`
		}
		_ = json.NewDecoder(io.LimitReader(c.Request.Body, 1<<20)).Decode(&body)
		migrationID = strings.TrimSpace(body.MigrationID)
	}
	if migrationID == "" {
		jsonMsg(c, "", common.NewError("missing migrationId"))
		return
	}
	result, err := (&service.DatabaseAdminService{}).ConfirmMigration(identity.ID, migrationID)
	if err != nil {
		if result != nil {
			jsonMsgObj(c, "", result, errors.New(service.SanitizeDatabaseError(err)))
			return
		}
		if errors.Is(err, service.ErrDatabaseOperationInProgress) {
			jsonMsgObj(c, "", service.MigrationConfirmBusy{Busy: true, Retryable: true}, err)
			return
		}
		databaseAdminError(c, err)
		return
	}
	jsonObj(c, result, nil)
}

func (a *ApiService) DatabaseMigrationCancel(c *gin.Context) {
	identity, ok := requireDatabaseAdmin(c)
	if !ok {
		return
	}
	migrationID := strings.TrimSpace(c.PostForm("migrationId"))
	if migrationID == "" {
		var body struct {
			MigrationID string `json:"migrationId"`
		}
		_ = json.NewDecoder(io.LimitReader(c.Request.Body, 1<<20)).Decode(&body)
		migrationID = strings.TrimSpace(body.MigrationID)
	}
	if migrationID == "" {
		jsonMsg(c, "", common.NewError("missing migrationId"))
		return
	}
	if err := (&service.DatabaseAdminService{}).CancelMigration(identity.ID, migrationID); err != nil {
		databaseAdminError(c, err)
		return
	}
	jsonObj(c, map[string]bool{"cancelled": true}, nil)
}
