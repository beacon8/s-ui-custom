package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/sub"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

type ApiService struct {
	// trafficRestoreGuard enables the explicit protected restore mode when set
	// by the holder through web.Server before startup. Nil keeps legacy paths.
	trafficRestoreGuard func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)

	service.SettingService
	service.UserService
	service.ConfigService
	service.ClientService
	service.TlsService
	service.InboundService
	service.OutboundService
	service.EndpointService
	service.ServicesService
	service.PanelService
	service.StatsService
	service.OutboundAddressService
	service.ServerService
	service.UpdateService
}

func (a *ApiService) LoadData(c *gin.Context) {
	data, err := a.getData(c)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	jsonObj(c, data, nil)
}

func (a *ApiService) getData(c *gin.Context) (interface{}, error) {
	data := make(map[string]interface{}, 0)
	lu := c.Query("lu")
	isUpdated, err := a.ConfigService.CheckChanges(lu)
	if err != nil {
		return "", err
	}
	onlines, err := a.StatsService.GetOnlines()

	// Carried on every poll so the panel can keep saying the core is down on
	// purpose, wherever the operator happens to be looking.
	maintenance, mErr := a.SettingService.GetMaintenance()
	if mErr != nil {
		logger.Warning("unable to read maintenance setting:", mErr)
	}
	data["maintenance"] = maintenance

	sysInfo := a.ServerService.GetSingboxInfo()
	// A core stopped on purpose is not a failure to report; without this the
	// panel raises the last log as an error on every poll of a quiet system.
	if sysInfo["running"] == false && !maintenance {
		logs := a.ServerService.GetLogs("1", "debug")
		if len(logs) > 0 {
			data["lastLog"] = logs[0]
		}
	}

	if err != nil {
		return "", err
	}
	connections := a.StatsService.GetConnections()
	ipCounts := a.StatsService.GetActiveIPCounts()
	if isUpdated {
		config, err := a.SettingService.GetConfig()
		if err != nil {
			return "", err
		}
		clients, err := a.ClientService.GetAll()
		if err != nil {
			return "", err
		}
		tlsConfigs, err := a.TlsService.GetAll()
		if err != nil {
			return "", err
		}
		inbounds, err := a.InboundService.GetAll()
		if err != nil {
			return "", err
		}
		outbounds, err := a.OutboundService.GetAll()
		if err != nil {
			return "", err
		}
		endpoints, err := a.EndpointService.GetAll()
		if err != nil {
			return "", err
		}
		services, err := a.ServicesService.GetAll()
		if err != nil {
			return "", err
		}
		subURI, err := a.SettingService.GetFinalSubURI(getHostname(c))
		if err != nil {
			return "", err
		}
		trafficAge, err := a.SettingService.GetTrafficAge()
		if err != nil {
			return "", err
		}
		data["config"] = json.RawMessage(config)
		data["clients"] = clients
		data["tls"] = tlsConfigs
		data["inbounds"] = inbounds
		data["outbounds"] = outbounds
		data["endpoints"] = endpoints
		data["services"] = services
		data["subURI"] = subURI
		data["enableTraffic"] = trafficAge > 0
		data["onlines"] = onlines
		data["connections"] = connections
		data["ipCounts"] = ipCounts
		data["os"] = runtime.GOOS
	} else {
		data["onlines"] = onlines
		data["connections"] = connections
		data["ipCounts"] = ipCounts
	}

	return data, nil
}

func (a *ApiService) LoadPartialData(c *gin.Context, objs []string) error {
	data := make(map[string]interface{}, 0)
	id := c.Query("id")

	for _, obj := range objs {
		switch obj {
		case "inbounds":
			inbounds, err := a.InboundService.Get(id)
			if err != nil {
				return err
			}
			data[obj] = inbounds
		case "outbounds":
			outbounds, err := a.OutboundService.GetAll()
			if err != nil {
				return err
			}
			data[obj] = outbounds
		case "endpoints":
			endpoints, err := a.EndpointService.GetAll()
			if err != nil {
				return err
			}
			data[obj] = endpoints
		case "services":
			services, err := a.ServicesService.GetAll()
			if err != nil {
				return err
			}
			data[obj] = services
		case "tls":
			tlsConfigs, err := a.TlsService.GetAll()
			if err != nil {
				return err
			}
			data[obj] = tlsConfigs
		case "clients":
			clients, err := a.ClientService.Get(id)
			if err != nil {
				return err
			}
			data[obj] = clients
		case "config":
			config, err := a.SettingService.GetConfig()
			if err != nil {
				return err
			}
			data[obj] = json.RawMessage(config)
		case "settings":
			settings, err := a.SettingService.GetAllSetting()
			if err != nil {
				return err
			}
			data[obj] = settings
		}
	}

	jsonObj(c, data, nil)
	return nil
}

func (a *ApiService) GetUsers(c *gin.Context) {
	users, err := a.UserService.GetUsers()
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	jsonObj(c, *users, nil)
}

func (a *ApiService) GetSettings(c *gin.Context) {
	data, err := a.SettingService.GetAllSetting()
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	jsonObj(c, data, err)
}

func (a *ApiService) GetStats(c *gin.Context) {
	resource := c.Query("resource")
	tag := c.Query("tag")
	limit, err := strconv.Atoi(c.Query("limit"))
	if err != nil {
		limit = 100
	}
	start, _ := strconv.ParseInt(c.Query("start"), 10, 64)
	end, _ := strconv.ParseInt(c.Query("end"), 10, 64)
	data, err := a.StatsService.GetStats(resource, tag, limit, start, end)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	jsonObj(c, data, err)
}

func (a *ApiService) GetStatus(c *gin.Context) {
	request := c.Query("r")
	result := a.ServerService.GetStatus(request)
	// A core that is down on purpose looks exactly like a core that crashed,
	// and the panel has to tell the operator which one it is looking at.
	if sbd, ok := (*result)["sbd"].(map[string]interface{}); ok {
		maintenance, err := a.SettingService.GetMaintenance()
		if err != nil {
			logger.Warning("unable to read maintenance setting:", err)
		}
		sbd["maintenance"] = maintenance
	}
	jsonObj(c, result, nil)
}

func (a *ApiService) GetOnlines(c *gin.Context) {
	onlines, err := a.StatsService.GetOnlines()
	jsonObj(c, onlines, err)
}

func (a *ApiService) GetSessions(c *gin.Context) {
	resource := c.Query("resource")
	if resource == "" {
		resource = "user"
	}
	sessions, err := a.StatsService.GetSessions(resource, c.Query("tag"))
	jsonObj(c, sessions, err)
}

// GetUserIps returns the distinct IPs of one user, for the client list and the
// session modal.
func (a *ApiService) GetUserIps(c *gin.Context) {
	summary, err := a.StatsService.GetUserIPs(c.Query("user"))
	jsonObj(c, summary, err)
}

// GetUserRates returns a read-only per-user byte snapshot for the visible
// clients. The frontend sends a JSON array so names containing commas or other
// punctuation stay unambiguous. It is polled every ~2s and must never drain the
// counters used by the stats job.
func (a *ApiService) GetUserRates(c *gin.Context) {
	raw := c.Query("users")
	if raw == "" {
		raw = c.PostForm("users")
	}
	var users []string
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &users); err != nil {
			jsonMsg(c, "", common.NewError("invalid users parameter: ", err))
			return
		}
	}
	jsonObj(c, a.StatsService.GetUserRates(users), nil)
}

// GetOutboundAddresses returns the configured server address of the outbound
// each visible client is routed to. It reads the current config only and never
// dials the network. The frontend sends a JSON array because client names may
// contain commas.
func (a *ApiService) GetOutboundAddresses(c *gin.Context) {
	raw := c.Query("users")
	if raw == "" {
		raw = c.PostForm("users")
	}
	var users []string
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &users); err != nil {
			jsonMsg(c, "", common.NewError("invalid users parameter: ", err))
			return
		}
	}
	result, err := a.OutboundAddressService.GetOutboundAddresses(users)
	jsonObj(c, result, err)
}

func (a *ApiService) CloseSessions(c *gin.Context) {
	user := c.PostForm("u")
	if user == "" {
		user = c.Query("u")
	}
	err := a.StatsService.CloseUserSessions(user)
	jsonMsg(c, "closeSessions", err)
}

func (a *ApiService) GetLogs(c *gin.Context) {
	count := c.Query("c")
	level := c.Query("l")
	logs := a.ServerService.GetLogs(count, level)
	jsonObj(c, logs, nil)
}

func (a *ApiService) CheckChanges(c *gin.Context) {
	actor := c.Query("a")
	chngKey := c.Query("k")
	count := c.Query("c")
	changes := a.ConfigService.GetChanges(actor, chngKey, count)
	jsonObj(c, changes, nil)
}

func (a *ApiService) GetKeypairs(c *gin.Context) {
	kType := c.Query("k")
	options := c.Query("o")
	keypair := a.ServerService.GenKeypair(kType, options)
	jsonObj(c, keypair, nil)
}

func (a *ApiService) CheckUpdate(c *gin.Context) {
	jsonObj(c, a.UpdateService.CheckUpdate(), nil)
}

func (a *ApiService) Upgrade(c *gin.Context) {
	err := a.UpdateService.Upgrade()
	jsonMsg(c, "update", err)
}

func (a *ApiService) GetDb(c *gin.Context) {
	if _, ok := requireDatabaseAdmin(c); !ok {
		return
	}
	exclude := c.Query("exclude")
	tmp, err := os.CreateTemp("", "s-ui-backup-*.suibak")
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	path := tmp.Name()
	defer os.Remove(path)
	if err := service.WithDatabaseOperation(func() error {
		_, buildErr := database.BuildBackup(tmp, exclude)
		return buildErr
	}); err != nil {
		tmp.Close()
		jsonMsg(c, "", err)
		return
	}
	if err := tmp.Close(); err != nil {
		jsonMsg(c, "", err)
		return
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", "attachment; filename=s-ui_"+time.Now().Format("20060102-150405")+".suibak")
	c.File(path)
}

func (a *ApiService) postActions(c *gin.Context) (string, json.RawMessage, error) {
	var data map[string]json.RawMessage
	err := c.ShouldBind(&data)
	if err != nil {
		return "", nil, err
	}
	return string(data["action"]), data["data"], nil
}

func (a *ApiService) Login(c *gin.Context) {
	remoteIP := getRemoteIp(c)
	loginUser, err := a.UserService.Login(c.Request.FormValue("user"), c.Request.FormValue("pass"), remoteIP)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}

	sessionMaxAge, err := a.SettingService.GetSessionMaxAge()
	if err != nil {
		logger.Infof("Unable to get session's max age from DB")
	}

	if err = SetLoginUser(c, loginUser, sessionMaxAge); err != nil {
		// Reported, not logged and swallowed: the old code answered "success"
		// with no cookie set, so the panel bounced straight back to the login
		// form with nothing to explain why.
		logger.Warning("login failed to start a session: ", err)
		jsonMsg(c, "", err)
		return
	}
	logger.Info("user ", loginUser, " login success")

	jsonMsg(c, "", nil)
}

func (a *ApiService) ChangePass(c *gin.Context, loginUser string) {
	oldPass := c.Request.FormValue("oldPass")
	newUsername := c.Request.FormValue("newUsername")
	newPass := c.Request.FormValue("newPass")
	err := a.UserService.ChangePass(loginUser, oldPass, newUsername, newPass)
	if err == nil {
		logger.Info("change user credentials success")
		jsonMsg(c, "save", nil)
	} else {
		logger.Warning("change user credentials failed:", err)
		jsonMsg(c, "", err)
	}
}

func (a *ApiService) Save(c *gin.Context, loginUser string) {
	hostname := getHostname(c)
	obj := c.Request.FormValue("object")
	act := c.Request.FormValue("action")
	data := c.Request.FormValue("data")
	initUsers := c.Request.FormValue("initUsers")
	// Opt-in response modes leave the default partial-data contract intact.
	response := c.Request.FormValue("response")
	var selection *service.InboundClientSelection
	if values, present := c.Request.Form["clientSelection"]; present {
		mixed := false
		for _, legacy := range c.Request.Form["initUsers"] {
			mixed = mixed || legacy != ""
		}
		if obj != "inbounds" || act != "new" || len(values) != 1 || mixed {
			jsonMsg(c, "save", common.NewError("clientSelection is only available for inbound creation without initUsers"))
			return
		}
		var err error
		selection, err = decodeInboundClientSelection(values[0])
		if err != nil {
			jsonMsg(c, "save", err)
			return
		}
	}
	switch response {
	case "":
	case "saved":
		if obj != "outbounds" {
			jsonMsg(c, "save", common.NewError("saved response is only available for outbounds"))
			return
		}
		if act != "new" && act != "edit" && act != "del" {
			jsonMsg(c, "save", common.NewError("saved response is not available for this outbound action"))
			return
		}
		if initUsers != "" {
			jsonMsg(c, "save", common.NewError("initUsers is not supported with saved response"))
			return
		}
	case "settings":
		if obj != "settings" || act != "set" || initUsers != "" {
			jsonMsg(c, "save", common.NewError("settings response requires object=settings, action=set and no initUsers"))
			return
		}
	case "inboundSaved":
		if obj != "inbounds" || (act != "new" && act != "edit" && act != "del") {
			jsonMsg(c, "save", common.NewError("inboundSaved response requires an inbound create, edit or delete"))
			return
		}
	case "serviceSaved", "endpointSaved":
		expected := "services"
		if response == "endpointSaved" {
			expected = "endpoints"
		}
		if obj != expected || (act != "new" && act != "edit" && act != "del") || initUsers != "" {
			jsonMsg(c, "save", common.NewError(response, " response requires a create, edit or delete of ", expected, " without initUsers"))
			return
		}
	case "tlsSaved":
		if obj != "tls" || (act != "new" && act != "edit" && act != "del") || initUsers != "" {
			jsonMsg(c, "save", common.NewError("tlsSaved response requires a TLS create, edit or delete without initUsers"))
			return
		}
	default:
		jsonMsg(c, "save", common.NewError("unsupported response mode"))
		return
	}
	var objs []string
	var err error
	if selection != nil || response == "inboundSaved" {
		var apply service.ConfigSectionApply
		objs, apply, err = a.ConfigService.SaveInbound(act, json.RawMessage(data), initUsers, loginUser, hostname, selection)
		if err == nil && response == "inboundSaved" {
			jsonObj(c, gin.H{"saved": true, "apply": apply}, nil)
			return
		}
	} else {
		objs, err = a.ConfigService.Save(obj, act, json.RawMessage(data), initUsers, loginUser, hostname)
	}
	if err != nil {
		jsonMsg(c, "save", err)
		return
	}
	if response == "saved" || response == "tlsSaved" || response == "serviceSaved" || response == "endpointSaved" {
		// Saved confirms the database commit. The caller refreshes its bounded resource.
		jsonObj(c, map[string]bool{"saved": true}, nil)
		return
	}
	if response == "settings" {
		objs = []string{"settings"}
	}
	err = a.LoadPartialData(c, objs)
	if err != nil {
		jsonMsg(c, obj, err)
	}
}

// ReplaceOutbounds updates the server and credentials of selected SOCKS/HTTP
// outbounds in one transaction. A runtime apply failure is reported as a warning
// because the database transaction has already committed.
func (a *ApiService) ReplaceOutbounds(c *gin.Context) {
	var req struct {
		Items    []service.ReplaceOutboundItem `json:"items"`
		Response json.RawMessage               `json:"response"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		jsonMsg(c, "replaceOutbounds", common.NewError("invalid JSON body: ", err))
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		jsonMsg(c, "replaceOutbounds", common.NewError("the body must contain exactly one JSON object"))
		return
	}
	var result any
	var err error
	if len(req.Response) == 0 {
		result, err = a.OutboundService.ReplaceServers(req.Items)
	} else {
		var response string
		if json.Unmarshal(req.Response, &response) != nil || response != "summary" {
			jsonMsg(c, "replaceOutbounds", common.NewError("unsupported response mode"))
			return
		}
		result, err = a.OutboundService.ReplaceServersSummary(req.Items)
	}
	if err != nil {
		jsonMsg(c, "replaceOutbounds", err)
		return
	}
	jsonObj(c, result, nil)
}

func (a *ApiService) RestartApp(c *gin.Context) {
	err := a.PanelService.RestartPanel(3 * time.Second)
	jsonMsg(c, "restartApp", err)
}

func (a *ApiService) RestartSb(c *gin.Context) {
	err := a.ConfigService.RestartCore()
	jsonMsg(c, "restartSb", err)
}

// SetMaintenance is recovery-only: it accepts exactly an explicit
// enable=false, starts the core through the normal lifecycle path and clears
// the persisted maintenance flag. enable=true and malformed parameters are
// rejected without changing the database or stopping the core.
func (a *ApiService) SetMaintenance(c *gin.Context) {
	if !maintenanceRecoveryRequested(c) {
		jsonMsg(c, "maintenance", common.NewError("maintenance is recovery-only: explicit enable=false is required"))
		return
	}
	err := a.ConfigService.SetMaintenance(false)
	jsonMsg(c, "maintenance", err)
}

func maintenanceRecoveryRequested(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	contentType := strings.ToLower(c.GetHeader("Content-Type"))
	if strings.Contains(contentType, "application/json") {
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4096))
		if err != nil {
			return false
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(body, &payload) != nil || len(payload) != 1 {
			return false
		}
		raw, ok := payload["enable"]
		if !ok {
			return false
		}
		var value bool
		if json.Unmarshal(raw, &value) == nil {
			return !value
		}
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return text == "false"
		}
		return false
	}
	if c.Request.ParseForm() != nil || len(c.Request.PostForm) != 1 {
		return false
	}
	values, ok := c.Request.PostForm["enable"]
	return ok && len(values) == 1 && values[0] == "false"
}

func (a *ApiService) ResetTraffic(c *gin.Context) {
	values := c.Request.Header.Values("Idempotency-Key")
	if len(values) > 1 {
		jsonMsg(c, "resetTraffic", common.NewError("multiple Idempotency-Key headers are not allowed; provide exactly one"))
		return
	}
	var idemKey *string
	if len(values) == 1 {
		key := values[0]
		idemKey = &key
	}
	actor := ""
	if idemKey != nil {
		// The Token route's checkToken middleware writes the verified subject
		// into the context. Only the cookie route (which has no token subject)
		// uses the verified login session; unverified headers are never used.
		if value, ok := c.Get(tokenUserKey); ok {
			actor, _ = value.(string)
		} else {
			actor = GetLoginUser(c)
		}
	}
	_, err := a.ClientService.ResetAllClientsTrafficManual(actor, idemKey)
	jsonMsg(c, "resetTraffic", err)
}

func (a *ApiService) LinkConvert(c *gin.Context) {
	link := c.Request.FormValue("link")
	result, _, err := util.GetOutbound(link, 0)
	jsonObj(c, result, err)
}

func (a *ApiService) SubConvert(c *gin.Context) {
	link := c.Request.FormValue("link")
	result, err := util.GetExternalSub(link)
	jsonObj(c, result, err)
}

func (a *ApiService) ImportDb(c *gin.Context) {
	if a.trafficRestoreGuard != nil {
		jsonMsg(c, "", common.NewError("raw database import is disabled while protected traffic accounting restore mode is enabled"))
		return
	}
	if _, ok := requireDatabaseAdmin(c); !ok {
		return
	}
	file, _, err := c.Request.FormFile("db")
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	defer file.Close()
	outcomeUncertain := false
	committedPostFailure := false
	committedRestartFailed := false
	authRefreshFailed := false
	var ordinaryErr error
	err = service.WithDatabaseOperation(func() error {
		release, rebindRollback, err := service.BeginLegacySQLiteImport()
		if err != nil {
			return err
		}
		defer release()
		importErr := importDatabaseFile(file)
		if importErr != nil {
			stage, ok := database.ImportDBErrorStage(importErr)
			if !ok || (stage == database.ImportDBStageBeforeWrite || stage == database.ImportDBStageRolledBack) && !rebindRollback(importErr) {
				stage = database.ImportDBStageUnknown
			}
			switch stage {
			case database.ImportDBStageBeforeWrite, database.ImportDBStageRolledBack:
				ordinaryErr = importErr
				return importErr
			case database.ImportDBStageCommitted:
				committedRestartFailed = true
				invalidateAfterDatabaseSwitch()
				abandonDatabaseSwitchAuth(c)
				quarantineDatabaseSwitchAfterCleanup(importCommittedRestartFailedMessage)
				return common.NewError(importCommittedRestartFailedMessage)
			default:
				outcomeUncertain = true
				invalidateAfterDatabaseSwitch()
				abandonDatabaseSwitchAuth(c)
				quarantineDatabaseSwitchAfterCleanup(importOutcomeUncertainMessage)
				return common.NewError(importOutcomeUncertainMessage)
			}
		}
		// ImportDB returned nil, so the SQLite file was definitely replaced.
		// Invalidate old selections/previews and refresh administrator auth even
		// if a subsequent step fails.
		invalidateAfterDatabaseSwitch()
		if refreshErr := refreshDatabaseSwitchAuth(c); refreshErr != nil {
			authRefreshFailed = true
			abandonDatabaseSwitchAuth(c)
			quarantineDatabaseSwitchAfterCleanup(importAuthRefreshFailedMessage)
			return common.NewError(importAuthRefreshFailedMessage)
		}
		if ensureErr := ensureSubscriptionShortCodesAfterImport(); ensureErr != nil {
			committedPostFailure = true
			abandonDatabaseSwitchAuth(c)
			quarantineDatabaseSwitchAfterCleanup(importPostFailureMessage)
			return common.NewError(importPostFailureMessage)
		}
		return nil
	})
	if outcomeUncertain {
		writeDatabaseSwitchFailure(c, importOutcomeUncertainMessage)
		return
	}
	if committedRestartFailed {
		writeDatabaseSwitchFailure(c, importCommittedRestartFailedMessage)
		return
	}
	if authRefreshFailed {
		writeDatabaseSwitchFailure(c, importAuthRefreshFailedMessage)
		return
	}
	if committedPostFailure {
		writeDatabaseSwitchFailure(c, importPostFailureMessage)
		return
	}
	if ordinaryErr != nil {
		jsonMsg(c, "", ordinaryErr)
		return
	}
	jsonMsg(c, "", err)
}

func (a *ApiService) Logout(c *gin.Context) {
	loginUser := GetLoginUser(c)
	if loginUser != "" {
		logger.Infof("user %s logout", loginUser)
	}
	ClearSession(c)
	jsonMsg(c, "", nil)
}

func (a *ApiService) LoadTokens() ([]byte, error) {
	return a.UserService.LoadTokens()
}

func (a *ApiService) GetTokens(c *gin.Context, loginUser string) {
	tokens, err := a.UserService.GetUserTokens(loginUser)
	jsonObj(c, tokens, err)
}

func (a *ApiService) AddToken(c *gin.Context, loginUser string) {
	expiry := c.Request.FormValue("expiry")
	expiryInt, err := strconv.ParseInt(expiry, 10, 64)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	desc := c.Request.FormValue("desc")
	token, err := a.UserService.AddToken(loginUser, expiryInt, desc)
	jsonObj(c, token, err)
}

func (a *ApiService) DeleteToken(c *gin.Context, loginUser string) {
	tokenId := c.Request.FormValue("id")
	err := a.UserService.DeleteToken(loginUser, tokenId)
	jsonMsg(c, "", err)
}

func (a *ApiService) GetSingboxConfig(c *gin.Context) {
	rawConfig, err := a.ConfigService.GetConfig("")
	if err != nil {
		c.Status(400)
		c.Writer.WriteString(err.Error())
		return
	}
	c.Header("Content-Type", "application/json")
	c.Header("Content-Disposition", "attachment; filename=config_"+time.Now().Format("20060102-150405")+".json")
	c.Writer.Write(*rawConfig)
}

func (a *ApiService) GetCheckOutbound(c *gin.Context) {
	tag := c.Query("tag")
	link := c.Query("link")
	result := a.ConfigService.CheckOutbound(tag, link)
	jsonObj(c, result, nil)
}

func (a *ApiService) GetCertPing(c *gin.Context) {
	domain := c.PostForm("domain")
	port := c.PostForm("port")
	tlsPing, err := util.GetTlsPing(domain, port)
	jsonObj(c, tlsPing, err)
}

// ImportClientNodes creates one client, its inbound identity, its outbound and
// its route per node in a single request. The panel and an API token call the
// same service; only the actor used for audit and ownership differs.
func (a *ApiService) ImportClientNodes(c *gin.Context, actor string) {
	idemRaw, ok := singleIdempotencyKeyHeader(c)
	if !ok {
		writeImportError(c, &service.ImportError{Code: "BAD_REQUEST", Message: "Idempotency-Key header must have a single value"})
		return
	}
	var req service.ImportRequest
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeImportError(c, &service.ImportError{Code: "BAD_REQUEST", Message: "invalid JSON body: " + err.Error()})
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeImportError(c, &service.ImportError{Code: "BAD_REQUEST", Message: "the body must contain exactly one JSON object"})
		return
	}
	idempotencyKey := strings.TrimSpace(idemRaw)
	if len(idempotencyKey) > 200 {
		writeImportError(c, &service.ImportError{Code: "BAD_REQUEST", Message: "Idempotency-Key must be at most 200 characters"})
		return
	}
	result, ierr := (&service.ImportService{}).Import(&req, actor, idempotencyKey, getHostname(c))
	if ierr != nil {
		writeImportError(c, ierr)
		return
	}
	c.JSON(http.StatusOK, Msg{Success: true, Obj: result})
}

// ReapplyImportBatch applies a batch that committed but whose core update
// failed. It never creates clients again.
func (a *ApiService) ReapplyImportBatch(c *gin.Context, actor string) {
	batchID := strings.TrimSpace(c.Query("batchId"))
	if batchID == "" {
		batchID = strings.TrimSpace(c.PostForm("batchId"))
	}
	if batchID == "" && strings.Contains(c.GetHeader("Content-Type"), "application/json") {
		var body struct {
			BatchID string `json:"batchId"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)).Decode(&body); err == nil {
			batchID = strings.TrimSpace(body.BatchID)
		}
	}
	if batchID == "" {
		writeImportError(c, &service.ImportError{Code: "BAD_REQUEST", Message: "batchId is required"})
		return
	}
	result, ierr := (&service.ImportService{}).Reapply(batchID, actor, getHostname(c))
	if ierr != nil {
		writeImportError(c, ierr)
		return
	}
	c.JSON(http.StatusOK, Msg{Success: true, Obj: result})
}

// GetImportBatch reports the stored status of one batch so an operator can
// locate it after a timeout without guessing ids.
func (a *ApiService) GetImportBatch(c *gin.Context, actor string) {
	batchID := strings.TrimSpace(c.Query("batchId"))
	if batchID == "" {
		batchID = strings.TrimSpace(c.PostForm("batchId"))
	}
	if batchID == "" {
		writeImportError(c, &service.ImportError{Code: "BAD_REQUEST", Message: "batchId is required"})
		return
	}
	view, ierr := (&service.ImportService{}).GetBatch(batchID, actor, getHostname(c))
	if ierr != nil {
		writeImportError(c, ierr)
		return
	}
	c.JSON(http.StatusOK, Msg{Success: true, Obj: view})
}

func writeImportError(c *gin.Context, ierr *service.ImportError) {
	status := http.StatusUnprocessableEntity
	switch ierr.Code {
	case "UNAUTHORIZED":
		status = http.StatusUnauthorized
	case "IDEMPOTENCY_CONFLICT", "BATCH_DATA_MISSING":
		status = http.StatusConflict
	case "BATCH_NOT_FOUND":
		status = http.StatusNotFound
	case "BATCH_FORBIDDEN":
		status = http.StatusForbidden
	case "DB_BUSY", "DEPENDENCY_UNAVAILABLE":
		status = http.StatusServiceUnavailable
	case "CORE_APPLY_FAILED", "BATCH_STATUS_UNSAVED", "BATCH_CORRUPT", "DB_ERROR", "INTERNAL", "COMMIT_UNCERTAIN":
		status = http.StatusInternalServerError
	case "BAD_REQUEST":
		status = http.StatusBadRequest
	}
	c.JSON(status, Msg{Success: false, Msg: ierr.Message, Obj: ierr})
}

// GetSubscriptionGroups lists subscription group metadata. Tokens and links
// are deliberately absent; one group's links are only returned by the
// explicit GroupSummary endpoint.
func (a *ApiService) GetSubscriptionGroups(c *gin.Context) {
	groups, err := (&sub.GroupSubService{}).ListGroups()
	jsonObj(c, groups, err)
}

// SearchSubscriptionMembers searches members across all groups by client name
// and effective status. Only display fields are read: no tokens or links.
func (a *ApiService) SearchSubscriptionMembers(c *gin.Context) {
	page, _ := strconv.Atoi(c.Query("page"))
	size, _ := strconv.Atoi(c.Query("pageSize"))
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 10
	}
	items, total, err := (&sub.GroupSubService{}).SearchMembers(c.Query("q"), c.Query("status"), page, size)
	jsonObj(c, map[string]any{"items": items, "total": total, "page": page, "pageSize": size}, err)
}

func (a *ApiService) GetSubscriptionGroup(c *gin.Context) {
	id, err := strconv.ParseUint(c.Query("groupId"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid groupId"))
		return
	}
	summary, err := (&sub.GroupSubService{}).GroupSummary(uint(id), getHostname(c))
	jsonObj(c, summary, err)
}

func (a *ApiService) RotateSubscription(c *gin.Context) {
	kind := c.Request.FormValue("kind")
	id, err := strconv.ParseUint(c.Request.FormValue("id"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid id"))
		return
	}
	base, _ := service.SubscriptionLinkBase(getHostname(c))
	switch kind {
	case "group":
		if _, err := service.RotateGroupSubscriptionToken(uint(id)); err != nil {
			jsonMsg(c, "", err)
			return
		}
		group, err := service.LoadSubscriptionGroup(nil, uint(id))
		if err != nil {
			jsonMsg(c, "", err)
			return
		}
		link, _ := service.GroupSubscriptionLink(base, group)
		jsonObj(c, map[string]any{"kind": kind, "id": id, "subscriptionId": group.SubID, "link": link}, nil)
	case "member":
		if _, err := service.RotateMemberSubscriptionToken(uint(id)); err != nil {
			jsonMsg(c, "", err)
			return
		}
		var row model.SubscriptionMember
		if err := database.GetDB().First(&row, uint(id)).Error; err != nil {
			jsonMsg(c, "", err)
			return
		}
		link, _ := service.MemberSubscriptionLink(base, &row)
		jsonObj(c, map[string]any{"kind": kind, "id": id, "subscriptionId": row.SubID, "link": link}, nil)
	default:
		jsonMsg(c, "", common.NewError("kind must be group or member"))
	}
}

func (a *ApiService) RevokeSubscription(c *gin.Context) {
	kind := c.Request.FormValue("kind")
	id, err := strconv.ParseUint(c.Request.FormValue("id"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid id"))
		return
	}
	revoked, err := strconv.ParseBool(c.Request.FormValue("revoke"))
	if err != nil {
		jsonMsg(c, "", common.NewError("missing or invalid revoke"))
		return
	}
	switch kind {
	case "group":
		err = service.SetGroupSubscriptionRevoked(uint(id), revoked)
	case "member":
		err = service.SetMemberSubscriptionRevoked(uint(id), revoked)
	default:
		err = common.NewError("kind must be group or member")
	}
	jsonMsg(c, "save", err)
}

func (a *ApiService) RenameSubscriptionGroup(c *gin.Context) {
	id, err := strconv.ParseUint(c.Request.FormValue("groupId"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid groupId"))
		return
	}
	if err := service.RenameSubscriptionGroup(uint(id), c.Request.FormValue("name")); err != nil {
		jsonMsg(c, "", err)
		return
	}
	summary, err := (&sub.GroupSubService{}).GroupSummary(uint(id), getHostname(c))
	jsonObj(c, summary, err)
}

func (a *ApiService) SetSubscriptionCustomerName(c *gin.Context) {
	kind := c.Request.FormValue("kind")
	id, err := strconv.ParseUint(c.Request.FormValue("id"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid id"))
		return
	}
	name := c.Request.FormValue("customerName")
	switch kind {
	case "group":
		err = service.SetSubscriptionGroupCustomerName(uint(id), name)
	case "member":
		err = service.SetSubscriptionMemberCustomerName(uint(id), name)
	default:
		err = common.NewError("kind must be group or member")
	}
	jsonMsg(c, "save", err)
}

func (a *ApiService) RemoveSubscriptionMember(c *gin.Context) {
	id, err := strconv.ParseUint(c.Request.FormValue("memberId"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid memberId"))
		return
	}
	jsonMsg(c, "save", service.RemoveSubscriptionMember(uint(id)))
}

// Relay plans are administrator-only. Customer token routes live under /sub
// and never reach these handlers, so no subscription token can edit them.
func (a *ApiService) SaveRelayPlan(c *gin.Context) {
	planID, _ := strconv.ParseUint(c.Request.FormValue("planId"), 10, 64)
	var entries []service.RelayEntry
	if raw := strings.TrimSpace(c.Request.FormValue("entries")); raw != "" {
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			jsonMsg(c, "", common.NewError("entries must be a JSON array"))
			return
		}
	}
	plan, err := service.SaveRelayPlan(uint(planID), c.Request.FormValue("name"), entries)
	jsonObj(c, plan, err)
}

func (a *ApiService) DeleteRelayPlan(c *gin.Context) {
	id, err := strconv.ParseUint(c.Request.FormValue("planId"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid planId"))
		return
	}
	jsonMsg(c, "save", service.DeleteRelayPlan(uint(id)))
}

func (a *ApiService) SaveInboundRelay(c *gin.Context) {
	id, err := strconv.ParseUint(c.Request.FormValue("inboundId"), 10, 64)
	if err != nil || id == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid inboundId"))
		return
	}
	raw := strings.TrimSpace(c.Request.FormValue("addrs"))
	if raw == "" {
		raw = "[]"
	}
	if !json.Valid([]byte(raw)) {
		jsonMsg(c, "", common.NewError("addrs must be a JSON array"))
		return
	}
	err = service.SaveInboundRelayAddrs(uint(id), json.RawMessage(raw), getHostname(c))
	jsonMsg(c, "save", err)
}

func (a *ApiService) AssignRelayPlan(c *gin.Context) {
	groupID, err := strconv.ParseUint(c.Request.FormValue("groupId"), 10, 64)
	if err != nil || groupID == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid groupId"))
		return
	}
	inboundID, err := strconv.ParseUint(c.Request.FormValue("inboundId"), 10, 64)
	if err != nil || inboundID == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid inboundId"))
		return
	}
	planID, _ := strconv.ParseUint(c.Request.FormValue("planId"), 10, 64)
	err = service.AssignRelayPlan(uint(groupID), uint(inboundID), uint(planID))
	jsonMsg(c, "save", err)
}

func (a *ApiService) GetRelayPlans(c *gin.Context) {
	plans, err := service.ListRelayPlans(nil)
	jsonObj(c, plans, err)
}

func (a *ApiService) GetRelayBindings(c *gin.Context) {
	groupID, err := strconv.ParseUint(c.Query("groupId"), 10, 64)
	if err != nil || groupID == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid groupId"))
		return
	}
	bindings, err := service.ListRelayBindings(uint(groupID))
	jsonObj(c, bindings, err)
}

// EnableClientSubscription is the explicit opt-in for older clients. It is
// idempotent for clients that already have a member row.
func (a *ApiService) EnableClientSubscription(c *gin.Context) {
	clientID, err := strconv.ParseUint(c.Request.FormValue("clientId"), 10, 64)
	if err != nil || clientID == 0 {
		jsonMsg(c, "", common.NewError("missing or invalid clientId"))
		return
	}
	member, group, err := service.EnsureClientSubscription(uint(clientID))
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	base, _ := service.SubscriptionLinkBase(getHostname(c))
	link, _ := service.MemberSubscriptionLink(base, member)
	groupLink, _ := service.GroupSubscriptionLink(base, group)
	jsonObj(c, map[string]any{
		"subscriptionId":      member.SubID,
		"link":                link,
		"groupId":             group.Id,
		"groupSubscriptionId": group.SubID,
		"groupLink":           groupLink,
	}, nil)
}
