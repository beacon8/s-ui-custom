package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

// requireDatabaseAdmin verifies both that the request authenticated and that
// the authenticated username still exists as a panel user. Token validation
// happens in checkToken; session validation in checkLogin. This extra check
// rejects a cached token/session whose user row was deleted, and gives the
// database-management actions a single real authorization gate.
func requireDatabaseAdmin(c *gin.Context) (string, bool) {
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
		return "", false
	}
	db := database.GetDB()
	if db == nil {
		c.AbortWithStatusJSON(http.StatusForbidden, Msg{Success: false, Msg: "not authorized"})
		return "", false
	}
	var count int64
	if err := db.Model(&model.User{}).Where("username = ?", actor).Count(&count).Error; err != nil || count == 0 {
		c.AbortWithStatusJSON(http.StatusForbidden, Msg{Success: false, Msg: "not authorized"})
		return "", false
	}
	return actor, true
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
