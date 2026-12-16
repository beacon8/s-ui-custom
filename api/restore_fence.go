package api

import (
	"mime/multipart"
	"net/http"
	"strings"
	"sync"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

const (
	databaseSwitchBusyMessage = "another database operation is in progress"

	restoreOutcomeUncertainMessage = "database restore outcome is uncertain: the database may have been changed; manual verification is required before retrying or resuming API operations (do not retry)"
	importOutcomeUncertainMessage  = "database import outcome is uncertain: the database may have been exchanged; manual verification is required before retrying or resuming API operations (do not retry)"
	restoreRestartFailedMessage    = "database was restored, but the panel restart could not be scheduled; manual verification and a manual panel restart are required (do not retry the restore)"
	importPostFailureMessage       = "database was imported, but a required post-import step failed; manual verification and a manual panel restart are required (do not retry the import)"
)

// ensureSubscriptionShortCodesAfterImport is a test seam for the post-import
// step API performs after database.ImportDB has already replaced the SQLite
// file. Production always uses the real service function.
var ensureSubscriptionShortCodesAfterImport = service.EnsureSubscriptionShortCodes

// databaseSwitchFenceState is the minimal in-process API request fence shared
// by the /api and /apiv2 route groups. Normal requests hold a shared slot from
// before auth/principal parsing until the handler returns. The two live
// database replacement actions (restoreConfirm and raw importdb) require an
// exclusive slot: they fail non-blocking while any normal request is in flight,
// reject new requests while switching, and never wait or queue an old request
// across a database exchange. After an uncertain/committed-failure outcome the
// fence stays blocked until manual verification (or process restart); there is
// deliberately no automatic re-enable path.
type databaseSwitchFenceState struct {
	mu             sync.Mutex
	active         int
	switching      bool
	blocked        bool
	blockedMessage string
}

var databaseSwitchFence = &databaseSwitchFenceState{}

func (f *databaseSwitchFenceState) tryEnterNormal() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blocked {
		return false, f.blockedMessage
	}
	if f.switching {
		return false, databaseSwitchBusyMessage
	}
	f.active++
	return true, ""
}

func (f *databaseSwitchFenceState) endNormal() {
	f.mu.Lock()
	if f.active > 0 {
		f.active--
	}
	f.mu.Unlock()
}

func (f *databaseSwitchFenceState) tryEnterSwitch() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blocked {
		return false, f.blockedMessage
	}
	if f.switching || f.active > 0 {
		return false, databaseSwitchBusyMessage
	}
	f.switching = true
	return true, ""
}

func (f *databaseSwitchFenceState) endSwitch() {
	f.mu.Lock()
	f.switching = false
	f.mu.Unlock()
}

func (f *databaseSwitchFenceState) block(message string) {
	f.mu.Lock()
	f.blocked = true
	if message != "" {
		f.blockedMessage = message
	}
	f.mu.Unlock()
}

// resetDatabaseSwitchFenceForTest clears process-local test state only. It is
// never called by production request paths; production recovery is an explicit
// operator verification/restart, not an API call.
func resetDatabaseSwitchFenceForTest() {
	databaseSwitchFence.mu.Lock()
	databaseSwitchFence.active = 0
	databaseSwitchFence.switching = false
	databaseSwitchFence.blocked = false
	databaseSwitchFence.blockedMessage = ""
	databaseSwitchFence.mu.Unlock()
}

func databaseSwitchFenceMiddleware(basePath string) gin.HandlerFunc {
	switchRoute := strings.TrimSuffix(basePath, "/") + "/:postAction"
	return func(c *gin.Context) {
		if isDatabaseSwitchRequest(c, switchRoute) {
			ok, reason := databaseSwitchFence.tryEnterSwitch()
			if !ok {
				c.AbortWithStatusJSON(http.StatusOK, Msg{Success: false, Msg: reason})
				return
			}
			defer databaseSwitchFence.endSwitch()
			c.Next()
			return
		}
		ok, reason := databaseSwitchFence.tryEnterNormal()
		if !ok {
			c.AbortWithStatusJSON(http.StatusOK, Msg{Success: false, Msg: reason})
			return
		}
		defer databaseSwitchFence.endNormal()
		c.Next()
	}
}

// isDatabaseSwitchRequest matches the Gin-matched full route plus the exact
// action parameter. Only POST /<api|apiv2>/:postAction with action
// restoreConfirm or importdb replaces the live database; restorePreview,
// backups, migration preflight/confirm to a separate target, and all client
// resource paths stay shared requests.
func isDatabaseSwitchRequest(c *gin.Context, switchRoute string) bool {
	if c.Request.Method != http.MethodPost || c.FullPath() != switchRoute {
		return false
	}
	switch c.Param("postAction") {
	case "restoreConfirm", "importdb":
		return true
	default:
		return false
	}
}

func invalidateAfterDatabaseSwitch() {
	service.InvalidateClientSelections()
	clearPendingRestores()
}

func quarantineDatabaseSwitch(message string) {
	invalidateAfterDatabaseSwitch()
	databaseSwitchFence.block(message)
	logger.Warning("database switch outcome requires manual verification; API requests quarantined")
}

func writeDatabaseSwitchFailure(c *gin.Context, message string) {
	c.JSON(http.StatusOK, Msg{Success: false, Msg: message})
}

// precheckImportDBFile proves the obvious pre-write ImportDB rejections before
// taking the maintenance lock: PostgreSQL mode and non-SQLite headers can never
// have touched the live file, so they must not invalidate selections or
// quarantine the panel. Errors after this point come from database.ImportDB
// without a stage signal and are treated conservatively.
func precheckImportDBFile(file multipart.File) error {
	dbType, err := config.GetDBType()
	if err != nil {
		return err
	}
	if dbType == config.DBPostgres {
		return common.NewError(database.PostgresImportHint)
	}
	valid, err := database.IsSQLiteDB(file)
	if err != nil {
		return common.NewErrorf("Error checking db file format: %v", err)
	}
	if !valid {
		return common.NewError("Invalid db file format")
	}
	if _, err := file.Seek(0, 0); err != nil {
		return common.NewErrorf("Error resetting file reader: %v", err)
	}
	return nil
}
