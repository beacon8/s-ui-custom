package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

type APIHandler struct {
	ApiService
	apiv2 *APIv2Handler
}

func NewAPIHandler(g *gin.RouterGroup, a2 *APIv2Handler, guard ...func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)) {
	a := &APIHandler{
		apiv2: a2,
	}
	if len(guard) > 0 {
		a.ApiService.trafficRestoreGuard = guard[0]
		if a.apiv2 != nil {
			a.apiv2.ApiService.trafficRestoreGuard = guard[0]
		}
	}
	a.initRouter(g)
}

func (a *APIHandler) initRouter(g *gin.RouterGroup) {
	g.Use(databaseSwitchFenceMiddleware(g.BasePath()))
	g.Use(func(c *gin.Context) {
		path := c.Request.URL.Path
		base := strings.TrimSuffix(g.BasePath(), "/")
		rel := strings.TrimPrefix(path, base)
		exempt := (c.Request.Method == http.MethodPost && rel == "/login") ||
			(c.Request.Method == http.MethodGet && rel == "/logout")
		if !exempt {
			checkLogin(c)
		}
	})
	g.Use(nodeProxyMiddleware(g.BasePath(), func(c *gin.Context) string { return GetLoginUser(c) }, nil, nil))
	g.POST("/:postAction", a.postHandler)
	g.GET("/:getAction", a.getHandler)
	registerNodeRoutes(g)
	registerHubLinkRoutes(g)
	registerFleetBackupRoutes(g, &a.ApiService)
	registerClientResourceRoutes(g, func(c *gin.Context) string { return GetLoginUser(c) })
	registerOutboundPageRoutes(g)
	registerInboundPageRoutes(g)
	registerTagSessionPageRoute(g)
	registerTlsPageRoutes(g)
	registerServicesPageRoutes(g)
	registerEndpointsPageRoutes(g)
	registerDNSOptionRoutes(g)
	registerConfigSectionRoutes(g, func(c *gin.Context) string { return GetLoginUser(c) })
}

func (a *APIHandler) postHandler(c *gin.Context) {
	loginUser := GetLoginUser(c)
	action := c.Param("postAction")

	switch action {
	case "login":
		a.ApiService.Login(c)
	case "changePass":
		a.ApiService.ChangePass(c, loginUser)
		// A renamed admin's tokens still belong to the same user row, but their
		// in-memory username is stale until the next load.
		a.apiv2.ReloadTokens()
	case "replaceOutbounds":
		a.ApiService.ReplaceOutbounds(c)
	case "save":
		a.ApiService.Save(c, loginUser)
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
		a.ApiService.AddToken(c, loginUser)
		a.apiv2.ReloadTokens()
	case "deleteToken":
		a.ApiService.DeleteToken(c, loginUser)
		a.apiv2.ReloadTokens()
	case "closeSessions":
		a.ApiService.CloseSessions(c)
	case "update":
		a.ApiService.Upgrade(c)
	case "getCertPing":
		a.ApiService.GetCertPing(c)
	case "importClientNodes":
		a.ApiService.ImportClientNodes(c, loginUser)
	case "reapplyImportBatch":
		a.ApiService.ReapplyImportBatch(c, loginUser)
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

func (a *APIHandler) getHandler(c *gin.Context) {
	action := c.Param("getAction")

	switch action {
	case "logout":
		a.ApiService.Logout(c)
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
		a.ApiService.GetTokens(c, GetLoginUser(c))
	case "singbox-config":
		a.ApiService.GetSingboxConfig(c)
	case "checkOutbound":
		a.ApiService.GetCheckOutbound(c)
	case "importBatch":
		a.ApiService.GetImportBatch(c, GetLoginUser(c))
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
