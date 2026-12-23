package api

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

type TokenInMemory struct {
	Token    string
	Expiry   int64
	Username string
}

const tokenUserKey = "API_TOKEN_USER"

type APIv2Handler struct {
	ApiService
	// tokensMu guards tokens/tokenEpoch. Every request reads the slice while
	// addToken/deleteToken/switch refresh replace it from another connection.
	// tokenEpoch binds the cache to the same-process authorization generation.
	tokensMu   sync.RWMutex
	tokens     []TokenInMemory
	tokenEpoch uint64
}

func NewAPIv2Handler(g *gin.RouterGroup, guard ...func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)) *APIv2Handler {
	a := &APIv2Handler{}
	if len(guard) > 0 {
		a.ApiService.trafficRestoreGuard = guard[0]
	}
	a.ReloadTokens()
	a.initRouter(g)
	return a
}

// NewInternalAPIv2Handler mounts the full apiv2 route surface for trusted
// in-process callers (specifically the embedded panel-mode reverse tunnel
// agent). Callers are already authenticated at the hub by HMAC-SHA256 + admin
// session, so no child API token is required; if X-SUI-Hub-User does not exist
// locally, it resolves the first local admin user so database admin operations
// (getdb/restorePreview/restoreConfirm) work across hubs with different usernames.
func NewInternalAPIv2Handler(g *gin.RouterGroup, guard ...func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)) *APIv2Handler {
	a := &APIv2Handler{}
	if len(guard) > 0 {
		a.ApiService.trafficRestoreGuard = guard[0]
	}
	g.Use(databaseSwitchFenceMiddleware(g.BasePath()))
	g.Use(func(c *gin.Context) {
		actor := resolveInternalTunnelActor(c.GetHeader(HeaderHubUser))
		c.Set(tokenUserKey, actor)
		c.Next()
	})
	a.registerRoutes(g)
	return a
}

func resolveInternalTunnelActor(hubUser string) string {
	db := database.GetDB()
	candidate := strings.TrimSpace(hubUser)
	if db != nil {
		if candidate != "" {
			var u model.User
			if err := db.Model(&model.User{}).Select("username").Where("username = ?", candidate).Order("id ASC").First(&u).Error; err == nil && u.Username != "" {
				return u.Username
			}
		}
		var first model.User
		if err := db.Model(&model.User{}).Select("username").Order("id ASC").First(&first).Error; err == nil && first.Username != "" {
			return first.Username
		}
	}
	if candidate != "" {
		return candidate
	}
	return "hub-admin"
}

func (a *APIv2Handler) initRouter(g *gin.RouterGroup) {
	g.Use(databaseSwitchFenceMiddleware(g.BasePath()))
	g.Use(func(c *gin.Context) {
		a.checkToken(c)
	})
	g.Use(nodeProxyMiddleware(g.BasePath(), func(c *gin.Context) string { return a.tokenUsername(c) }, nil, nil))
	a.registerRoutes(g)
}

func (a *APIv2Handler) registerRoutes(g *gin.RouterGroup) {
	g.POST("/:postAction", a.postHandler)
	g.GET("/:getAction", a.getHandler)
	registerNodeRoutes(g)
	registerHubLinkRoutes(g)
	registerFleetBackupRoutes(g, &a.ApiService)
	registerClientResourceRoutes(g, func(c *gin.Context) string { return a.tokenUsername(c) })
	registerOutboundPageRoutes(g)
	registerInboundPageRoutes(g)
	registerTagSessionPageRoute(g)
	registerTlsPageRoutes(g)
	registerServicesPageRoutes(g)
	registerEndpointsPageRoutes(g)
	registerDNSOptionRoutes(g)
	registerConfigSectionRoutes(g, func(c *gin.Context) string { return a.tokenUsername(c) })
}

func (a *APIv2Handler) postHandler(c *gin.Context) {
	username := a.tokenUsername(c)
	action := c.Param("postAction")

	switch action {
	case "replaceOutbounds":
		a.ApiService.ReplaceOutbounds(c)
	case "save":
		a.ApiService.Save(c, username)
	case "changePass":
		a.ApiService.ChangePass(c, username)
		a.ReloadTokens()
	case "restartApp":
		a.ApiService.RestartApp(c)
	case "restartSb":
		a.ApiService.RestartSb(c)
	case "maintenance":
		a.ApiService.SetMaintenance(c)
	case "resetTraffic":
		a.ApiService.ResetTraffic(c)
	case "linkConvert":
		a.ApiService.LinkConvert(c)
	case "subConvert":
		a.ApiService.SubConvert(c)
	case "importdb":
		setDatabaseSwitchAuthHooks(c, a.databaseSwitchAuthHooks())
		a.ApiService.ImportDb(c)
	case "restorePreview":
		a.ApiService.RestorePreview(c)
	case "restoreConfirm":
		setDatabaseSwitchAuthHooks(c, a.databaseSwitchAuthHooks())
		a.ApiService.RestoreConfirm(c)
	case "databaseBackupNow":
		a.ApiService.BackupNow(c)
	case "databaseScheduleSave":
		a.ApiService.SaveBackupSchedule(c)
	case "databaseMigrationPreflight":
		a.ApiService.DatabaseMigrationPreflight(c)
	case "databaseMigrationConfirm":
		a.ApiService.DatabaseMigrationConfirm(c)
	case "databaseMigrationCancel":
		a.ApiService.DatabaseMigrationCancel(c)
	case "addToken":
		a.ApiService.AddToken(c, username)
		a.ReloadTokens()
	case "deleteToken":
		a.ApiService.DeleteToken(c, username)
		a.ReloadTokens()
	case "closeSessions":
		a.ApiService.CloseSessions(c)
	case "getCertPing":
		a.ApiService.GetCertPing(c)
	case "update":
		a.ApiService.Upgrade(c)
	case "importClientNodes":
		a.ApiService.ImportClientNodes(c, username)
	case "reapplyImportBatch":
		a.ApiService.ReapplyImportBatch(c, username)
	case "rotateSubscription":
		a.ApiService.RotateSubscription(c)
	case "revokeSubscription":
		a.ApiService.RevokeSubscription(c)
	case "renameSubscriptionGroup":
		a.ApiService.RenameSubscriptionGroup(c)
	case "removeSubscriptionMember":
		a.ApiService.RemoveSubscriptionMember(c)
	case "setSubscriptionCustomerName":
		a.ApiService.SetSubscriptionCustomerName(c)
	case "saveRelayPlan":
		a.ApiService.SaveRelayPlan(c)
	case "deleteRelayPlan":
		a.ApiService.DeleteRelayPlan(c)
	case "saveInboundRelay":
		a.ApiService.SaveInboundRelay(c)
	case "assignRelayPlan":
		a.ApiService.AssignRelayPlan(c)
	case "enableClientSubscription":
		a.ApiService.EnableClientSubscription(c)
	case "reconcileRejectedTraffic":
		a.ApiService.ReconcileRejectedTraffic(c)
	default:
		jsonMsg(c, "failed", common.NewError("unknown action: ", action))
	}
}

func (a *APIv2Handler) getHandler(c *gin.Context) {
	action := c.Param("getAction")

	switch action {
	case "load":
		a.ApiService.LoadData(c)
	case "inbounds", "outbounds", "endpoints", "services", "tls", "clients", "config":
		err := a.ApiService.LoadPartialData(c, []string{action})
		if err != nil {
			jsonMsg(c, action, err)
		}
		return
	case "users":
		a.ApiService.GetUsers(c)
	case "settings":
		a.ApiService.GetSettings(c)
	case "stats":
		a.ApiService.GetStats(c)
	case "status":
		a.ApiService.GetStatus(c)
	case "onlines":
		a.ApiService.GetOnlines(c)
	case "onlineSummary":
		a.ApiService.GetOnlineSummary(c)
	case "sessions":
		a.ApiService.GetSessions(c)
	case "userIps":
		a.ApiService.GetUserIps(c)
	case "userRates":
		a.ApiService.GetUserRates(c)
	case "outboundAddresses":
		a.ApiService.GetOutboundAddresses(c)
	case "logs":
		a.ApiService.GetLogs(c)
	case "changes":
		a.ApiService.CheckChanges(c)
	case "keypairs":
		a.ApiService.GetKeypairs(c)
	case "checkUpdate":
		a.ApiService.CheckUpdate(c)
	case "getdb":
		a.ApiService.GetDb(c)
	case "databaseAdmin":
		a.ApiService.GetDatabaseAdmin(c)
	case "databaseBackupDownload":
		a.ApiService.DownloadManagedBackup(c)
	case "tokens":
		a.ApiService.GetTokens(c, a.tokenUsername(c))
	case "singbox-config":
		a.ApiService.GetSingboxConfig(c)
	case "checkOutbound":
		a.ApiService.GetCheckOutbound(c)
	case "importBatch":
		a.ApiService.GetImportBatch(c, a.tokenUsername(c))
	case "subscriptionGroups":
		a.ApiService.GetSubscriptionGroups(c)
	case "searchSubscriptionMembers":
		a.ApiService.SearchSubscriptionMembers(c)
	case "subscriptionGroup":
		a.ApiService.GetSubscriptionGroup(c)
	case "relayPlans":
		a.ApiService.GetRelayPlans(c)
	case "relayBindings":
		a.ApiService.GetRelayBindings(c)
	case "relayInboundOptions":
		a.ApiService.GetRelayInboundOptions(c)
	case "rejectedTraffic":
		a.ApiService.GetRejectedTraffic(c)
	default:
		jsonMsg(c, "failed", common.NewError("unknown action: ", action))
	}
}

func (a *APIv2Handler) findUsername(c *gin.Context) string {
	token := c.Request.Header.Get("Token")
	if token == "" {
		return ""
	}

	a.tokensMu.RLock()
	defer a.tokensMu.RUnlock()
	if a.tokenEpoch == 0 || a.tokenEpoch != currentPanelTokenEpoch() {
		return ""
	}

	now := time.Now().Unix()
	for _, t := range a.tokens {
		// Expired entries are skipped, not spliced out. Deleting from the
		// slice being ranged over shifted every later element back by one and
		// skipped it, so one expired token could hide the valid token stored
		// immediately after it -- and the write happened with no lock held.
		if t.Expiry > 0 && t.Expiry < now {
			continue
		}
		// Constant time, so the response time of a wrong token does not reveal
		// how many leading characters were right.
		if subtle.ConstantTimeCompare([]byte(t.Token), []byte(token)) == 1 {
			return t.Username
		}
	}
	return ""
}

func (a *APIv2Handler) checkToken(c *gin.Context) {
	username := a.findUsername(c)
	if username != "" {
		c.Set(tokenUserKey, username)
		c.Next()
		return
	}
	// 401, not a 200 with a message: a token client has to be able to tell a
	// revoked or expired credential from a business error without parsing
	// English prose.
	c.AbortWithStatusJSON(http.StatusUnauthorized, Msg{Success: false, Msg: "invalid token"})
}

// tokenUsername is the identity checkToken already verified. Reading it from
// the context avoids a second scan of the token list and, more importantly,
// keeps the actor used for audit and ownership exactly the one authenticated
// at the start of the request.
func (a *APIv2Handler) tokenUsername(c *gin.Context) string {
	value, ok := c.Get(tokenUserKey)
	if !ok {
		return ""
	}
	username, _ := value.(string)
	return username
}

func (a *APIv2Handler) ReloadTokens() {
	startEpoch := currentPanelTokenEpoch()
	newTokens, err := a.loadTokensSnapshot()
	if err != nil {
		// Keep the existing normal ReloadTokens failure semantics: a failed
		// load leaves the current cache untouched (stale epochs remain
		// unauthenticated because findUsername checks the epoch).
		logger.Error("unable to load tokens: ", err)
		return
	}
	// If the process epoch advanced while this load was in flight, discard the
	// late snapshot instead of publishing it as the new generation.
	a.publishTokensAtEpoch(startEpoch, newTokens)
}
