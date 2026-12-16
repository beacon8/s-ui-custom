package api

import (
	"net/http"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

const (
	restoreOutcomeUncertainMessage      = "database restore outcome is uncertain: the database may have been changed; manual verification is required before retrying or resuming API operations (do not retry)"
	importOutcomeUncertainMessage       = "database import outcome is uncertain: the database may have been exchanged; manual verification is required before retrying or resuming API operations (do not retry)"
	restoreRestartFailedMessage         = "database was restored, but the panel restart could not be scheduled; manual verification and a manual panel restart are required (do not retry the restore)"
	importPostFailureMessage            = "database was imported, but a required post-import step failed; manual verification and a manual panel restart are required (do not retry the import)"
	restoreAuthRefreshFailedMessage     = "database was restored, but administrator authentication could not be refreshed; manual verification and re-login are required (do not retry the restore)"
	importAuthRefreshFailedMessage      = "database was imported, but administrator authentication could not be refreshed; manual verification and re-login are required (do not retry the import)"
	importCommittedRestartFailedMessage = "database was imported, but the panel restart could not be scheduled; manual verification and a manual panel restart are required (do not retry the import)"
)

// ensureSubscriptionShortCodesAfterImport is a test seam for the post-import
// step API performs after database.ImportDB has already replaced the SQLite
// file. Production always uses the real service function.
var ensureSubscriptionShortCodesAfterImport = service.EnsureSubscriptionShortCodes

// importDatabaseFile is a test seam around the real database.ImportDB stage
// error path; production always calls database.ImportDB.
var importDatabaseFile = database.ImportDB

// The /api and /apiv2 route groups reuse service.DatabaseSwitchFence so
// subscription routes observe the same read/write admission. Normal requests
// hold a shared slot from before auth/principal parsing until the handler
// returns. The two live database replacement actions (restoreConfirm and raw
// importdb) require the exclusive slot: they fail non-blocking while any
// normal request is in flight, reject new requests while switching, and never
// wait or queue an old request across a database exchange. After an
// uncertain/committed-failure outcome the fence stays blocked until manual
// verification (or process restart); there is deliberately no automatic
// re-enable path.

// resetDatabaseSwitchFenceForTest clears process-local test state only. It is
// never called by production request paths; production recovery is an explicit
// operator verification/restart, not an API call.
func resetDatabaseSwitchFenceForTest() {
	service.DatabaseSwitchFence.ResetForTest()
}

func databaseSwitchFenceMiddleware(basePath string) gin.HandlerFunc {
	switchRoute := strings.TrimSuffix(basePath, "/") + "/:postAction"
	return func(c *gin.Context) {
		if isDatabaseSwitchRequest(c, switchRoute) {
			ok, reason := service.DatabaseSwitchFence.TryEnterSwitch()
			if !ok {
				c.AbortWithStatusJSON(http.StatusOK, Msg{Success: false, Msg: reason})
				return
			}
			defer service.DatabaseSwitchFence.EndSwitch()
			c.Next()
			return
		}
		ok, reason := service.DatabaseSwitchFence.TryEnterNormal()
		if !ok {
			c.AbortWithStatusJSON(http.StatusOK, Msg{Success: false, Msg: reason})
			return
		}
		defer service.DatabaseSwitchFence.EndNormal()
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
	// This runs inside the exclusive switch section after the live database
	// was replaced (or may have been replaced). Advancing the generation makes
	// every cron task bound to the previous database reject before touching the
	// new one, even though SIGHUP restarts the app asynchronously.
	service.DatabaseSwitchFence.InvalidateGeneration()
	service.InvalidateClientSelections()
	clearPendingRestores()
	service.InvalidateMigrationPreviewsAfterDatabaseSwitch()
}

func quarantineDatabaseSwitchAfterCleanup(message string) {
	service.DatabaseSwitchFence.Block(message)
	logger.Warning("database switch outcome requires manual verification; API requests quarantined")
}

func writeDatabaseSwitchFailure(c *gin.Context, message string) {
	c.JSON(http.StatusOK, Msg{Success: false, Msg: message})
}
