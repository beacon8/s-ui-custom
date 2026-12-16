package service

import (
	"encoding/json"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

var (
	LastUpdate int64
	corePtr    *core.Core

	// Serialises whole start/stop/restart/maintenance sequences, not just a
	// flag: corePtr.IsRunning() is false for the seconds a start takes.
	// Outer lock; core.Core.mu is the inner one.
	lifecycleMu sync.Mutex

	failMu            sync.Mutex
	lastStartFailTime time.Time
	startCooldown     = 15 * time.Second

	manualMaintenanceMu sync.Mutex
	manualMaintenanceDB *gorm.DB
)

type ConfigService struct {
	ClientService
	TlsService
	SettingService
	InboundService
	OutboundService
	ServicesService
	EndpointService
}

// SingBoxConfig is the shape GetConfig decodes the stored base config into
// before filling in the objects held in the database. Every top-level sing-box
// key has to be listed here: anything missing is silently dropped on the way
// through, even when the operator wrote it by hand.
type SingBoxConfig struct {
	Schema string          `json:"$schema,omitempty"`
	Log    json.RawMessage `json:"log"`
	Dns    json.RawMessage `json:"dns"`
	Ntp    json.RawMessage `json:"ntp"`
	// Global certificate store settings, and the shared certificate providers
	// referenced by tag from a TLS config's certificate_provider. Providers are
	// edited alongside the TLS configs but stored in the base config.
	Certificate          json.RawMessage   `json:"certificate,omitempty"`
	CertificateProviders []json.RawMessage `json:"certificate_providers,omitempty"`
	// Named HTTP clients, referenced by remote rule-sets and by
	// route.default_http_client.
	HTTPClients       []json.RawMessage `json:"http_clients,omitempty"`
	NetworkNamespaces []json.RawMessage `json:"network_namespaces,omitempty"`
	Inbounds          []json.RawMessage `json:"inbounds"`
	Outbounds         []json.RawMessage `json:"outbounds"`
	Services          []json.RawMessage `json:"services"`
	Endpoints         []json.RawMessage `json:"endpoints"`
	Route             json.RawMessage   `json:"route"`
	Experimental      json.RawMessage   `json:"experimental"`
}

func NewConfigService(core *core.Core) *ConfigService {
	corePtr = core
	return &ConfigService{}
}

// GetConfig renders the effective config from one committed read snapshot so
// inbounds, users, outbounds, route rules and base settings cannot mix states
// from two concurrent commits.
func (s *ConfigService) GetConfig(data string) (*[]byte, error) {
	db := database.GetDB()
	tx, err := beginSnapshotRead(db)
	if err != nil {
		return nil, err
	}
	if tx.Error != nil {
		return nil, tx.Error
	}
	defer finishSnapshotRead(tx)
	return s.getConfigFromDB(tx, data, nil)
}

func (s *ConfigService) getConfigFromDB(db *gorm.DB, data string, owners map[string][]core.ProxyAuthOwner) (*[]byte, error) {
	return s.getConfigFromDBWithManaged(db, data, owners, true)
}

// getCoreConfigFromDB renders the config consumed by the running core. Managed
// auth_user rules are not injected here because the core owns them through
// its hot-switchable runtime route table and sentinel rule.
func (s *ConfigService) getCoreConfigFromDB(db *gorm.DB, data string, owners map[string][]core.ProxyAuthOwner) (*[]byte, error) {
	return s.getConfigFromDBWithManaged(db, data, owners, false)
}

func (s *ConfigService) getConfigFromDBWithManaged(db *gorm.DB, data string, owners map[string][]core.ProxyAuthOwner, includeManagedRules bool) (*[]byte, error) {
	var err error
	if len(data) == 0 {
		data, err = readBaseConfigFromDB(db)
		if err != nil {
			return nil, err
		}
	}
	singboxConfig := SingBoxConfig{}
	err = json.Unmarshal([]byte(data), &singboxConfig)
	if err != nil {
		return nil, err
	}

	singboxConfig.Inbounds, err = s.InboundService.getAllConfig(db, owners)
	if err != nil {
		return nil, err
	}
	singboxConfig.Outbounds, err = s.OutboundService.GetAllConfig(db)
	if err != nil {
		return nil, err
	}
	singboxConfig.Services, err = s.ServicesService.GetAllConfig(db)
	if err != nil {
		return nil, err
	}
	singboxConfig.Endpoints, err = s.EndpointService.GetAllConfig(db)
	if err != nil {
		return nil, err
	}
	if includeManagedRules {
		singboxConfig.Route, err = injectManagedRouteRules(db, singboxConfig.Route)
		if err != nil {
			return nil, err
		}
	}
	if err = ensureDefaultHTTPClient(&singboxConfig); err != nil {
		return nil, err
	}
	rawConfig, err := json.MarshalIndent(singboxConfig, "", "  ")
	if err != nil {
		return nil, err
	}
	return &rawConfig, nil
}

// defaultHTTPClientTag names the HTTP client remote rule-sets download over
// when the operator has not set one up.
const defaultHTTPClientTag = "default"

// ensureDefaultHTTPClient declares an HTTP client for remote rule-sets that
// name none. Left implicit, sing-box 1.14 downloads them over the default
// outbound and reports that fallback as deprecated; declaring a client with no
// detour says exactly the same thing. It is added to the generated config
// rather than to the stored one, so it also covers rule-sets added later.
//
// An operator who named a default themselves is left alone; one who only
// declared clients still gets a default, since otherwise the rule-sets that
// name none keep falling back.
func ensureDefaultHTTPClient(config *SingBoxConfig) error {
	if len(config.Route) == 0 {
		return nil
	}
	var route map[string]json.RawMessage
	if err := json.Unmarshal(config.Route, &route); err != nil {
		// A route section the panel cannot read is passed through untouched.
		return nil
	}
	if raw, ok := route["default_http_client"]; ok && !isEmptyRawJSON(raw) {
		return nil
	}
	if !hasImplicitHTTPClientRuleSet(route["rule_set"]) {
		return nil
	}

	tagName := unusedHTTPClientTag(config.HTTPClients)
	client, err := json.Marshal(map[string]string{"tag": tagName})
	if err != nil {
		return err
	}
	tag, err := json.Marshal(tagName)
	if err != nil {
		return err
	}
	route["default_http_client"] = tag
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return err
	}
	config.HTTPClients = append(config.HTTPClients, client)
	config.Route = encodedRoute
	return nil
}

// unusedHTTPClientTag names the added client without colliding with one the
// operator declared.
func unusedHTTPClientTag(clients []json.RawMessage) string {
	taken := make(map[string]struct{}, len(clients))
	for _, client := range clients {
		var fields struct {
			Tag string `json:"tag"`
		}
		if err := json.Unmarshal(client, &fields); err == nil && fields.Tag != "" {
			taken[fields.Tag] = struct{}{}
		}
	}
	tag := defaultHTTPClientTag
	for i := 2; ; i++ {
		if _, exists := taken[tag]; !exists {
			return tag
		}
		tag = defaultHTTPClientTag + "-" + strconv.Itoa(i)
	}
}

// hasImplicitHTTPClientRuleSet reports whether any remote rule-set would fall
// back to the implicit default HTTP client.
func hasImplicitHTTPClientRuleSet(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var ruleSets []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ruleSets); err != nil {
		return false
	}
	for _, ruleSet := range ruleSets {
		var ruleSetType string
		if err := json.Unmarshal(ruleSet["type"], &ruleSetType); err != nil || ruleSetType != "remote" {
			continue
		}
		if httpClient, ok := ruleSet["http_client"]; !ok || isEmptyRawJSON(httpClient) {
			return true
		}
	}
	return false
}

func isEmptyRawJSON(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", `""`, "{}", "[]":
		return true
	}
	return false
}

// inMaintenance reports whether the operator has asked for the core to stay
// stopped. It is checked here rather than at each caller because five different
// paths start the core -- boot, the five-second watchdog, every config save,
// the scheduled traffic reset and a base config change -- and a maintenance
// mode that any one of them could undo would not be one.
func manualMaintenanceActive() bool {
	manualMaintenanceMu.Lock()
	defer manualMaintenanceMu.Unlock()
	return manualMaintenanceDB != nil && manualMaintenanceDB == database.GetDB()
}

func setManualMaintenance(enabled bool) {
	manualMaintenanceMu.Lock()
	defer manualMaintenanceMu.Unlock()
	if enabled {
		manualMaintenanceDB = database.GetDB()
	} else {
		manualMaintenanceDB = nil
	}
}

func (s *ConfigService) inMaintenance() bool {
	if !manualMaintenanceActive() {
		if stored, err := s.SettingService.GetMaintenance(); err == nil && stored {
			logger.Warning("legacy maintenance=true setting detected; clearing it for active core recovery")
			if setErr := s.SettingService.SetMaintenance(false); setErr != nil {
				logger.Warning("unable to clear legacy maintenance setting:", setErr)
			}
		}
		return false
	}
	maintenance, err := s.SettingService.GetMaintenance()
	if err != nil {
		logger.Warning("unable to read maintenance setting, assuming off:", err)
		return false
	}
	return maintenance
}

// StartCore starts the core if it is not already running. It does not queue:
// the five-second watchdog calls this, so a caller that finds a sequence in
// flight returns rather than piling up behind it.
func (s *ConfigService) StartCore() error {
	if !lifecycleMu.TryLock() {
		return nil
	}
	defer lifecycleMu.Unlock()
	return s.startCoreLocked(false)
}

// startCoreLocked starts the core. The caller must hold lifecycleMu.
// bypassCooldown is set for operator actions, so a recent failure cannot make
// a button press silently do nothing.
func (s *ConfigService) startCoreLocked(bypassCooldown bool) error {
	// An explicit stop/settlement marker from the current core lifecycle blocks
	// every new generation until the original holder settles the same target
	// and ledger. With no marker this check is a no-op and the default path is
	// unchanged.
	if err := trafficCycleStartBlockedError(); err != nil {
		return err
	}
	// Re-checked under the lock: maintenance can be switched on while this
	// goroutine was waiting.
	if s.inMaintenance() {
		return nil
	}
	if corePtr.IsRunning() {
		// The watchdog also drains committed tasks that arrived while a long
		// lifecycle sequence held the lock.
		if err := applyPendingCoreLocked(); err != nil {
			return err
		}
		return coreApplyRegistrationFailureError()
	}
	if !bypassCooldown && coolingDown() {
		logger.Info("start core cooldown ", startCooldown/time.Second, " seconds")
		return nil
	}

	logger.Info("starting core")
	// One committed snapshot supplies the base config, identities, limits and
	// proxy policies so the started core cannot mix versions.
	snapshot, err := loadStartSnapshot("")
	if err != nil {
		return err
	}
	clearCoreApplyReceipts()
	publishStartSnapshot(snapshot)
	if err = corePtr.StartWithRuntimeState(snapshot.RawConfig, snapshot.ProxyAuthOwners, snapshot.ManagedRoutes); err != nil {
		failMu.Lock()
		lastStartFailTime = time.Now()
		failMu.Unlock()
		logger.Error("start sing-box err:", err.Error())
		return err
	}
	// A successful start from the committed snapshot satisfies every pending
	// apply task at or below that snapshot version. Record the box-bound
	// snapshot receipt first so a registration write failure is retried as a
	// non-destructive record-only operation instead of replaying delete intents.
	recordCoreApplySnapshotReceipt(snapshot.Version)
	markErr := markCoreApplyAppliedObserved(snapshot.Version)
	if markErr != nil {
		logger.Warning("unable to record core apply after start: ", markErr)
	}
	// A save may have committed while this start was in progress; apply its
	// task under the lifecycle lock before returning.
	drainErr := applyPendingCoreLocked()
	if drainErr != nil {
		logger.Warning("unable to apply pending core tasks after start: ", drainErr)
	}
	// Cleared on success, or one failure arms the cooldown forever.
	failMu.Lock()
	lastStartFailTime = time.Time{}
	failMu.Unlock()
	if drainErr != nil {
		return drainErr
	}
	if markErr != nil {
		if regErr := coreApplyRegistrationFailureError(); regErr != nil {
			logger.Warning("unable to record core apply after start: ", regErr)
			return regErr
		}
	}
	logger.Info("sing-box started")
	return nil
}

// coolingDown reports whether a start failed recently enough that the watchdog
// should hold off.
func coolingDown() bool {
	failMu.Lock()
	defer failMu.Unlock()
	return time.Since(lastStartFailTime) < startCooldown
}

// RestartCore stops and starts the core as one sequence. It blocks rather than
// bailing out like StartCore, so an operator action cannot report success with
// the core left down.
func (s *ConfigService) RestartCore() error {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	if err := trafficCycleStartBlockedError(); err != nil {
		return err
	}
	if s.inMaintenance() {
		return common.NewError("core is stopped for maintenance")
	}
	if err := s.stopCoreLocked(); err != nil {
		return err
	}
	return s.startCoreLocked(true)
}

func (s *ConfigService) restartCoreWithConfig(config json.RawMessage) error {
	if !lifecycleMu.TryLock() {
		return nil
	}
	defer lifecycleMu.Unlock()

	if err := trafficCycleStartBlockedError(); err != nil {
		return err
	}
	if s.inMaintenance() {
		// The config is saved either way; it takes effect when the core is
		// started again.
		return nil
	}

	snapshot, err := loadStartSnapshot(string(config))
	if err != nil {
		logger.Error("restart sing-box err (get config):", err.Error())
		return err
	}
	if corePtr.IsRunning() {
		err := corePtr.Stop()
		clearCoreApplyReceipts()
		if err != nil {
			logger.Error("restart sing-box err (stop):", err.Error())
			return err
		}
	} else {
		clearCoreApplyReceipts()
	}
	publishStartSnapshot(snapshot)
	if err := corePtr.StartWithRuntimeState(snapshot.RawConfig, snapshot.ProxyAuthOwners, snapshot.ManagedRoutes); err != nil {
		logger.Error("restart sing-box err (start):", err.Error())
		return err
	}
	recordCoreApplySnapshotReceipt(snapshot.Version)
	if err := markCoreApplyAppliedObserved(snapshot.Version); err != nil {
		logger.Warning("unable to record core apply after restart: ", err)
		return err
	}
	logger.Info("sing-box restarted with new config")
	return nil
}

// syncUserLimits loads per-client connection limits from the database and
// pushes them to the running Core / SessionTracker.
func (s *ConfigService) syncUserLimits() {
	if corePtr == nil {
		return
	}
	limits, err := s.ClientService.GetMaxConnsMap(database.GetDB())
	if err != nil {
		logger.Warning("unable to load client connection limits:", err)
	} else {
		corePtr.SetUserLimits(limits)
	}
	// The dynamic manager owns the full rate map: fixed caps plus any running
	// temporary download cap. Passing only this tick's account would drop the
	// limits of every other account.
	rates, err := SyncEffectiveUserRates(database.GetDB())
	if err != nil {
		logger.Warning("unable to load client bandwidth limits:", err)
	} else {
		corePtr.SetUserRates(rates)
	}
	ipLimits, err := s.ClientService.GetIPLimitMap(database.GetDB())
	if err != nil {
		logger.Warning("unable to load client IP limits:", err)
	} else {
		corePtr.SetUserIPLimits(ipLimits)
	}
	ipv4Prefix, ipv6Prefix := s.SettingService.GetIPPrefixes()
	corePtr.SetIPOptions(ipv4Prefix, ipv6Prefix, s.SettingService.GetIPLimitDryRun())
}

// syncProxyProtocolPolicies loads the per-inbound PROXY policy and publishes it
// to the connection preprocessor. It takes effect on the next accepted
// connection, so no listener restart is needed.
func (s *ConfigService) syncProxyProtocolPolicies() {
	if corePtr == nil {
		return
	}
	policies, err := s.InboundService.GetProxyProtocolPolicies(database.GetDB())
	if err != nil {
		logger.Warning("unable to load inbound PROXY policies:", err)
		return
	}
	corePtr.SetProxyProtocolPolicies(policies)
}

// SetMaintenance takes the core out of service, or puts it back. The setting is
// written first so the watchdog will not restart what was just stopped, and the
// blocking lock means an in-flight start has finished before we look at
// IsRunning().
func (s *ConfigService) SetMaintenance(enabled bool) error {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	if !enabled {
		// Reject before writing maintenance=false so a blocked start does not
		// mutate the persisted setting or claim the core came back.
		if err := trafficCycleStartBlockedError(); err != nil {
			return err
		}
	}
	if err := s.SettingService.SetMaintenance(enabled); err != nil {
		return err
	}
	setManualMaintenance(enabled)
	if enabled {
		if !corePtr.IsRunning() {
			return nil
		}
		logger.Warning("maintenance mode on: stopping core, clients cannot connect until it is turned off")
		return s.stopCoreLocked()
	}
	logger.Info("maintenance mode off: starting core")
	return s.startCoreLocked(true)
}

func (s *ConfigService) StopCore() error {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()
	return s.stopCoreLocked()
}

// stopCoreLocked stops the core. The caller must hold lifecycleMu.
func (s *ConfigService) stopCoreLocked() error {
	err := corePtr.Stop()
	clearCoreApplyReceipts()
	if err != nil {
		return err
	}
	logger.Info("sing-box stopped")
	return nil
}

func (s *ConfigService) CheckOutbound(tag string, link string) core.CheckOutboundResult {
	if tag == "" {
		return core.CheckOutboundResult{Error: "missing query parameter: tag"}
	}
	if corePtr == nil {
		return core.CheckOutboundResult{Error: "core not running"}
	}
	return corePtr.CheckOutbound(tag, link)
}

func (s *ConfigService) Save(obj string, act string, data json.RawMessage, initUsers string, loginUser string, hostname string) ([]string, error) {
	return s.saveInternal(obj, act, data, initUsers, loginUser, hostname, nil, nil)
}

// saveInternal is the shared ConfigService transaction entry. Section saves
// pass a non-nil sectionWrite so the config case checks that section's baseline
// and merges only that block inside the same exclusive lock/transaction; applyOut
// optionally receives the committed core-apply state for callers that surface
// saved-versus-applied separately.
func (s *ConfigService) saveInternal(obj string, act string, data json.RawMessage, initUsers string, loginUser string, hostname string, sectionWrite *configSectionWrite, applyOut *ConfigSectionApply) ([]string, error) {
	return s.saveWithInboundSelection(obj, act, data, initUsers, loginUser, hostname, sectionWrite, applyOut, nil)
}

func (s *ConfigService) saveWithInboundSelection(obj string, act string, data json.RawMessage, initUsers string, loginUser string, hostname string, sectionWrite *configSectionWrite, applyOut *ConfigSectionApply, selection *InboundClientSelection) ([]string, error) {
	var err error
	var objs []string = []string{obj}
	var restartForClients bool

	plan := newCoreApplyPlan()
	db := database.GetDB()
	if db == nil {
		return nil, common.NewError("database is not initialized")
	}
	var unlockSettlement func()
	var legacyResetPrepared bool
	if obj == "clients" && act == "edit" {
		var resetErr *ClientResourceError
		unlockSettlement, legacyResetPrepared, resetErr = beginLegacyClientEdit(db, data)
		if resetErr != nil {
			return nil, resetErr
		}
		defer unlockSettlement()
	}
	// Hold the commit-order lock across the transaction and its commit while
	// still releasing it before any post-commit core work.
	coreCommitMu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			coreCommitMu.Unlock()
		}
	}()
	tx := db.Begin()
	if tx.Error != nil {
		return nil, tx.Error
	}
	tx = plan.attach(tx)
	committed := false
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
		if !committed {
			tx.Rollback()
		}
	}()

	clientsSave := obj == "clients"
	var clientTargetIDs []uint
	var oldClientFP map[uint]clientCoreFingerprint
	if clientsSave {
		clientTargetIDs = clientSaveTargetIDs(act, data)
		if len(clientTargetIDs) > 0 {
			if err = lockClientResourceRows(tx, clientTargetIDs); err != nil {
				return nil, err
			}
			oldClientFP, err = loadClientFingerprints(tx, clientTargetIDs)
			if err != nil {
				return nil, err
			}
		}
	}

	switch obj {
	case "clients":
		var inboundIds []uint
		if act == "del" || act == "delbulk" {
			var ids []uint
			ids, err = clientDeleteIDs(act, data)
			if err == nil {
				var changed bool
				var removedTags []string
				inboundIds, changed, removedTags, err = s.ClientService.deleteClientsTrace(tx, ids)
				restartForClients = changed || len(removedTags) > 0
				for _, tag := range removedTags {
					plan.addOutboundDelete(tag)
				}
				if restartForClients {
					// Let the caller refresh the outbound list and route config
					// in the same response instead of showing stale data.
					objs = append(objs, "outbounds", "config")
				}
			}
		} else {
			inboundIds, err = s.ClientService.save(tx, act, data, hostname, legacyResetPrepared)
		}
		if err == nil && len(inboundIds) > 0 {
			objs = append(objs, "inbounds")
			err = s.InboundService.UpdateInboundsUsers(tx, inboundIds)
			if err != nil {
				return nil, common.NewErrorf("failed to update users for inbounds: %v", err)
			}
		}
	case "tls":
		err = s.TlsService.Save(tx, act, data, hostname)
		objs = append(objs, "clients", "inbounds")
	case "inbounds":
		err = s.InboundService.saveWithClientSelection(tx, act, data, initUsers, hostname, selection)
		objs = append(objs, "clients")
	case "outbounds":
		err = s.OutboundService.Save(tx, act, data)
	case "services":
		err = s.ServicesService.Save(tx, act, data)
	case "endpoints":
		err = s.EndpointService.Save(tx, act, data)
	case "config":
		// Hold the route-config exclusive lock before stripping/validating so
		// concurrent binding/name writers cannot commit between validation and
		// the config write.
		if err = lockRouteConfigExclusiveTx(tx); err != nil {
			return nil, err
		}
		configData := data
		if sectionWrite != nil {
			configData, err = mergeConfigSectionTx(tx, sectionWrite)
			if err != nil {
				return nil, err
			}
		}
		stripped, stripErr := stripManagedRouteRules(tx, configData)
		if stripErr != nil {
			return nil, stripErr
		}
		if sectionWrite != nil {
			if err = sectionWrite.recordStoredConfig(stripped); err != nil {
				return nil, err
			}
		}
		if err = validateBindingsAgainstManualRules(tx, stripped); err != nil {
			return nil, err
		}
		err = s.SettingService.SaveConfig(tx, stripped)
		if err != nil {
			return nil, err
		}
		plan.req.ReloadConfig = true
	case "settings":
		remarkPrefix := s.SettingService.SubRemarkPrefix(tx)
		err = s.SettingService.Save(tx, data)
		// Stored client links carry the remark prefix, so flipping it has to
		// rebuild them, the way a TLS edit does.
		if err == nil && s.SettingService.SubRemarkPrefix(tx) != remarkPrefix {
			var inbounds []model.Inbound
			err = tx.Model(model.Inbound{}).Preload("Tls").Find(&inbounds).Error
			if err == nil {
				err = s.ClientService.UpdateLinksByInboundChange(tx, &inbounds, hostname, "")
				objs = append(objs, "clients")
			}
		}
		if err == nil {
			plan.req.SyncLimits = true
		}
	default:
		return nil, common.NewError("unknown object: ", obj)
	}
	if err != nil {
		return nil, err
	}

	if clientsSave {
		var newClientFP map[uint]clientCoreFingerprint
		if len(clientTargetIDs) > 0 {
			newClientFP, err = loadClientFingerprints(tx, clientTargetIDs)
			if err != nil {
				return nil, err
			}
		}
		routeChanged := false
		switch act {
		case "new", "addbulk":
			plan.req.IdentityChanged = true
			plan.req.SyncLimits = true
		case "del", "delbulk":
			plan.req.IdentityChanged = true
			plan.req.SyncLimits = true
			routeChanged = restartForClients
		default:
			if len(oldClientFP) > 0 || len(newClientFP) > 0 {
				if identityChangedBetween(oldClientFP, newClientFP) {
					plan.req.IdentityChanged = true
				}
				if limitsChangedBetween(oldClientFP, newClientFP) {
					plan.req.SyncLimits = true
				}
			}
			if act == "editbulk" {
				// The field-level bulk edit can flip enable without returning
				// inbound ids; find those clients' inbounds so the core
				// revokes/re-admits them.
				var reenabled []uint
				for id, oldRow := range oldClientFP {
					if newRow, ok := newClientFP[id]; !ok || oldRow.Enable != newRow.Enable {
						reenabled = append(reenabled, id)
					}
				}
				if len(reenabled) > 0 {
					inboundByClient, loadErr := loadClientInboundIDs(tx, reenabled)
					if loadErr != nil {
						return nil, loadErr
					}
					var extra []uint
					for _, ids := range inboundByClient {
						extra = append(extra, ids...)
					}
					if len(extra) > 0 {
						if err = s.InboundService.UpdateInboundsUsers(tx, extra); err != nil {
							return nil, common.NewErrorf("failed to update users for inbounds: %v", err)
						}
					}
				}
			}
			renamedBound, bindErr := managedRenamedClientHasBinding(tx, oldClientFP, newClientFP)
			if bindErr != nil {
				return nil, bindErr
			}
			routeChanged = renamedBound
			if renamedBound {
				// Managed auth_user rules are derived from the client name;
				// callers should refresh the same outbound/route views as a
				// managed delete that changes routing.
				objs = append(objs, "outbounds", "config")
			}
		}
		if routeChanged {
			plan.req.ManagedRoutes = true
		}
	}
	if plan.routeWrite {
		plan.req.ManagedRoutes = true
	}

	auditData := data
	if sectionWrite != nil {
		var auditErr error
		auditData, auditErr = json.Marshal(struct {
			Section string          `json:"section"`
			Value   json.RawMessage `json:"value"`
		}{Section: sectionWrite.Section, Value: data})
		if auditErr != nil {
			return nil, auditErr
		}
	}
	dt := time.Now().Unix()
	err = tx.Create(&model.Changes{
		DateTime: dt,
		Actor:    loginUser,
		Key:      obj,
		Action:   act,
		Obj:      sanitizeAuditData(auditData),
	}).Error
	if err != nil {
		return nil, err
	}

	handle, err := RegisterCoreApplyTx(tx, plan.req)
	if err != nil {
		return nil, err
	}
	if coreApplyCommitHook != nil {
		if hookErr := coreApplyCommitHook(tx); hookErr != nil {
			return nil, hookErr
		}
	}
	if cErr := tx.Commit().Error; cErr != nil {
		return nil, common.NewErrorf("failed to commit config save: %v", cErr)
	}
	committed = true
	atomic.StoreInt64(&LastUpdate, time.Now().Unix())
	coreCommitMu.Unlock()
	unlocked = true
	if unlockSettlement != nil {
		unlockSettlement()
	}

	result := CoreApplyResult{State: "pending", Version: handle.Version}
	if !coreApplyPublishSkipped(handle) {
		result = PublishCoreApply(handle)
	}
	if result.State == "failed" {
		logger.Warning("core apply failed for version ", handle.Version, ": ", result.Error)
	}
	// Preserve existing behaviour: saving while the core is stopped asks the
	// start path to bring it up (maintenance and cooldown still apply).
	if corePtr != nil && !corePtr.IsRunning() {
		if startErr := s.StartCore(); startErr != nil {
			logger.Warning("unable to start core after save: ", startErr)
		}
	}
	if applyOut != nil {
		finalResult := CoreApplyResultOf(handle.Version)
		applyOut.State = clientApplyStateFromResult(finalResult, handle.Version)
		if handle.Version > 0 {
			applyOut.Version = strconv.FormatUint(handle.Version, 10)
		}
	}
	return objs, nil
}

func (s *ConfigService) CheckChanges(lu string) (bool, error) {
	if lu == "" {
		return true, nil
	}
	intLu, err := strconv.ParseInt(lu, 10, 64)
	if err != nil {
		return false, err
	}
	if atomic.LoadInt64(&LastUpdate) == 0 {
		db := database.GetDB()
		var count int64
		err := db.Model(model.Changes{}).Where("date_time > ?", intLu).Count(&count).Error
		if err == nil {
			atomic.StoreInt64(&LastUpdate, time.Now().Unix())
		}
		return count > 0, err
	}
	return atomic.LoadInt64(&LastUpdate) > intLu, nil
}

func (s *ConfigService) GetChanges(actor string, chngKey string, count string) []model.Changes {
	c, _ := strconv.Atoi(count)
	db := database.GetDB()
	tx := db.Model(model.Changes{}).Where("id > 0")
	if len(actor) > 0 {
		tx = tx.Where("actor = ?", actor)
	}
	if len(chngKey) > 0 {
		tx = tx.Where("key = ?", chngKey)
	}
	var chngs []model.Changes
	err := tx.Order("id desc").Limit(c).Scan(&chngs).Error
	if err != nil {
		logger.Warning(err)
	}
	return chngs
}
