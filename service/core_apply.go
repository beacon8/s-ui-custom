package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Core apply state is kept in the existing settings table under a bookkeeping
// key. It is not in defaultValueMap, so GetAllSetting never returns it and
// SettingService.Save rejects it instead of letting the settings form overwrite
// it. The value is a small JSON document with the commit-ordered version, the
// pending apply tasks and bounded recent outcomes. No new table is registered.
const (
	coreApplyPlanKey    = "coreApplyPlan"
	coreApplyStateKey   = "coreApplyState"
	maxCoreApplyTries   = 3
	maxCoreApplyPending = 32
	maxCoreApplyResults = 128
)

// coreCommitMu serialises business transactions that register a core apply.
// Holding it across the commit guarantees the persisted version order is the
// commit order, not a timestamp or Max(changes.id).
var coreCommitMu sync.Mutex

// Test seams. Production leaves these nil.
var (
	coreApplyCommitHook func(tx *gorm.DB) error
	coreApplyApplyHook  func(version uint64, kind string, target string) error
)

// CoreApplyRequest describes the core-visible effect of one business
// transaction. Callers outside this package (03 client resources/batches,
// 06 expiry/reset) register it in the same transaction as their data changes
// and publish only after that transaction commits.
type CoreApplyRequest struct {
	// InboundIDs are existing inbounds whose rendered user list may have
	// changed (client create/rename/credential/disable/delete/association).
	InboundIDs []uint `json:"inboundIds,omitempty"`
	// InboundUpsertIDs are inbounds whose own definition changed (new/edit).
	InboundUpsertIDs []uint `json:"inboundUpsertIds,omitempty"`
	// InboundRemovals are old tags to take out of the running core (delete,
	// rename or disable before an optional upsert).
	InboundRemovals []string `json:"inboundRemovals,omitempty"`
	// RestartInboundIDs are inbounds that must be rebuilt (TLS changes).
	RestartInboundIDs []uint `json:"restartInboundIds,omitempty"`

	OutboundUpsertIDs []uint   `json:"outboundUpsertIds,omitempty"`
	OutboundRemovals  []string `json:"outboundRemovals,omitempty"`
	EndpointUpsertIDs []uint   `json:"endpointUpsertIds,omitempty"`
	EndpointRemovals  []string `json:"endpointRemovals,omitempty"`
	ServiceUpsertIDs  []uint   `json:"serviceUpsertIds,omitempty"`
	ServiceRemovals   []string `json:"serviceRemovals,omitempty"`
	RestartServiceIDs []uint   `json:"restartServiceIds,omitempty"`

	SyncLimits        bool `json:"syncLimits,omitempty"`
	SyncProxyPolicies bool `json:"syncProxyPolicies,omitempty"`
	ReloadConfig      bool `json:"reloadConfig,omitempty"`
	// IdentityChanged means the name->client_id snapshot may have changed and
	// must be replaced before any auth table generated from it is installed.
	IdentityChanged bool `json:"identityChanged,omitempty"`

	// ExpectedVersion rejects the transaction if the persisted core apply
	// version has moved, so callers can detect a concurrent change.
	ExpectedVersion *uint64 `json:"-"`
}

type coreApplyPlan struct {
	req CoreApplyRequest
}

type coreApplyPlanContextKey struct{}

func coreApplyPlanFrom(db *gorm.DB) *coreApplyPlan {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil
	}
	plan, _ := db.Statement.Context.Value(coreApplyPlanContextKey{}).(*coreApplyPlan)
	return plan
}

func newCoreApplyPlan() *coreApplyPlan {
	return &coreApplyPlan{}
}

func (p *coreApplyPlan) attach(tx *gorm.DB) *gorm.DB {
	if p == nil || tx == nil {
		return tx
	}
	// GORM's Set clones the statement into a DB with clone=0, which breaks the
	// per-operation statement cloning of a transaction. Carry the plan in the
	// transaction context instead: WithContext keeps the cloneable transaction
	// session, every helper called with it sees the plan, and the pooled parent
	// DB's context/settings are untouched for the next transaction.
	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	return tx.WithContext(context.WithValue(ctx, coreApplyPlanContextKey{}, p))
}

func (p *coreApplyPlan) addInboundUsers(ids []uint) {
	if p == nil || len(ids) == 0 {
		return
	}
	p.req.InboundIDs = append(p.req.InboundIDs, ids...)
	p.req.IdentityChanged = true
}

func (p *coreApplyPlan) addInboundUpsert(id uint, oldTag string) {
	if p == nil || id == 0 {
		return
	}
	p.req.InboundUpsertIDs = append(p.req.InboundUpsertIDs, id)
	if oldTag != "" {
		p.req.InboundRemovals = append(p.req.InboundRemovals, oldTag)
	}
	p.req.IdentityChanged = true
	p.req.SyncProxyPolicies = true
}

func (p *coreApplyPlan) addInboundDelete(tag string) {
	if p == nil || tag == "" {
		return
	}
	p.req.InboundRemovals = append(p.req.InboundRemovals, tag)
	p.req.SyncProxyPolicies = true
}

func (p *coreApplyPlan) addRestartInbounds(ids []uint) {
	if p == nil || len(ids) == 0 {
		return
	}
	p.req.RestartInboundIDs = append(p.req.RestartInboundIDs, ids...)
	p.req.IdentityChanged = true
}

func (p *coreApplyPlan) addOutboundUpsert(id uint, oldTag string) {
	if p == nil || id == 0 {
		return
	}
	p.req.OutboundUpsertIDs = append(p.req.OutboundUpsertIDs, id)
	if oldTag != "" {
		p.req.OutboundRemovals = append(p.req.OutboundRemovals, oldTag)
	}
}

func (p *coreApplyPlan) addOutboundDelete(tag string) {
	if p == nil || tag == "" {
		return
	}
	p.req.OutboundRemovals = append(p.req.OutboundRemovals, tag)
}

func (p *coreApplyPlan) addEndpointUpsert(id uint, oldTag string) {
	if p == nil || id == 0 {
		return
	}
	p.req.EndpointUpsertIDs = append(p.req.EndpointUpsertIDs, id)
	if oldTag != "" {
		p.req.EndpointRemovals = append(p.req.EndpointRemovals, oldTag)
	}
}

func (p *coreApplyPlan) addEndpointDelete(tag string) {
	if p == nil || tag == "" {
		return
	}
	p.req.EndpointRemovals = append(p.req.EndpointRemovals, tag)
}

func (p *coreApplyPlan) addServiceUpsert(id uint, oldTag string) {
	if p == nil || id == 0 {
		return
	}
	p.req.ServiceUpsertIDs = append(p.req.ServiceUpsertIDs, id)
	if oldTag != "" {
		p.req.ServiceRemovals = append(p.req.ServiceRemovals, oldTag)
	}
}

func (p *coreApplyPlan) addServiceDelete(tag string) {
	if p == nil || tag == "" {
		return
	}
	p.req.ServiceRemovals = append(p.req.ServiceRemovals, tag)
}

func (p *coreApplyPlan) addRestartServices(ids []uint) {
	if p == nil || len(ids) == 0 {
		return
	}
	p.req.RestartServiceIDs = append(p.req.RestartServiceIDs, ids...)
}

// CoreApplyHandle identifies the commit-ordered version registered by a
// transaction. Publish it only after the transaction committed successfully.
type CoreApplyHandle struct {
	Version uint64 `json:"version"`
	Noop    bool   `json:"noop"`
}

// CoreApplyResult is the observable state of one registered version.
type CoreApplyResult struct {
	Version        uint64 `json:"version"`
	State          string `json:"state"` // noop | pending | applied | failed | superseded | unknown
	AppliedVersion uint64 `json:"appliedVersion"`
	Pending        int    `json:"pending"`
	Attempts       int    `json:"attempts,omitempty"`
	Error          string `json:"error,omitempty"`
}

type coreApplyTask struct {
	Version   uint64           `json:"version"`
	Req       CoreApplyRequest `json:"req"`
	Attempts  int              `json:"attempts,omitempty"`
	LastError string           `json:"lastError,omitempty"`
}

type coreApplyOutcome struct {
	Version  uint64 `json:"version"`
	State    string `json:"state"`
	Attempts int    `json:"attempts,omitempty"`
	Error    string `json:"error,omitempty"`
}

type coreApplyState struct {
	Version  uint64             `json:"version"`
	Applied  uint64             `json:"applied"`
	Pending  []coreApplyTask    `json:"pending,omitempty"`
	Outcomes []coreApplyOutcome `json:"outcomes,omitempty"`
}

func normalizeUintList(in []uint) []uint {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[uint]struct{}, len(in))
	out := make([]uint, 0, len(in))
	for _, id := range in {
		if id == 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func normalizeStringList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, value := range in {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func normalizeCoreApplyRequest(req CoreApplyRequest) CoreApplyRequest {
	return CoreApplyRequest{
		InboundIDs:        normalizeUintList(req.InboundIDs),
		InboundUpsertIDs:  normalizeUintList(req.InboundUpsertIDs),
		InboundRemovals:   normalizeStringList(req.InboundRemovals),
		RestartInboundIDs: normalizeUintList(req.RestartInboundIDs),
		OutboundUpsertIDs: normalizeUintList(req.OutboundUpsertIDs),
		OutboundRemovals:  normalizeStringList(req.OutboundRemovals),
		EndpointUpsertIDs: normalizeUintList(req.EndpointUpsertIDs),
		EndpointRemovals:  normalizeStringList(req.EndpointRemovals),
		ServiceUpsertIDs:  normalizeUintList(req.ServiceUpsertIDs),
		ServiceRemovals:   normalizeStringList(req.ServiceRemovals),
		RestartServiceIDs: normalizeUintList(req.RestartServiceIDs),
		SyncLimits:        req.SyncLimits,
		SyncProxyPolicies: req.SyncProxyPolicies,
		ReloadConfig:      req.ReloadConfig,
		IdentityChanged:   req.IdentityChanged,
	}
}

func (req CoreApplyRequest) needsApply() bool {
	return len(req.InboundIDs) > 0 || len(req.InboundUpsertIDs) > 0 || len(req.InboundRemovals) > 0 ||
		len(req.RestartInboundIDs) > 0 || len(req.OutboundUpsertIDs) > 0 || len(req.OutboundRemovals) > 0 ||
		len(req.EndpointUpsertIDs) > 0 || len(req.EndpointRemovals) > 0 || len(req.ServiceUpsertIDs) > 0 ||
		len(req.ServiceRemovals) > 0 || len(req.RestartServiceIDs) > 0 || req.SyncLimits ||
		req.SyncProxyPolicies || req.ReloadConfig || req.IdentityChanged
}

func unionCoreApplyRequest(into *CoreApplyRequest, add CoreApplyRequest) {
	if into == nil {
		return
	}
	into.InboundIDs = append(into.InboundIDs, add.InboundIDs...)
	into.InboundUpsertIDs = append(into.InboundUpsertIDs, add.InboundUpsertIDs...)
	into.InboundRemovals = append(into.InboundRemovals, add.InboundRemovals...)
	into.RestartInboundIDs = append(into.RestartInboundIDs, add.RestartInboundIDs...)
	into.OutboundUpsertIDs = append(into.OutboundUpsertIDs, add.OutboundUpsertIDs...)
	into.OutboundRemovals = append(into.OutboundRemovals, add.OutboundRemovals...)
	into.EndpointUpsertIDs = append(into.EndpointUpsertIDs, add.EndpointUpsertIDs...)
	into.EndpointRemovals = append(into.EndpointRemovals, add.EndpointRemovals...)
	into.ServiceUpsertIDs = append(into.ServiceUpsertIDs, add.ServiceUpsertIDs...)
	into.ServiceRemovals = append(into.ServiceRemovals, add.ServiceRemovals...)
	into.RestartServiceIDs = append(into.RestartServiceIDs, add.RestartServiceIDs...)
	into.SyncLimits = into.SyncLimits || add.SyncLimits
	into.SyncProxyPolicies = into.SyncProxyPolicies || add.SyncProxyPolicies
	into.ReloadConfig = into.ReloadConfig || add.ReloadConfig
	into.IdentityChanged = into.IdentityChanged || add.IdentityChanged
}

func unionPendingRequest(tasks []coreApplyTask) CoreApplyRequest {
	var merged CoreApplyRequest
	for _, task := range tasks {
		unionCoreApplyRequest(&merged, task.Req)
	}
	return normalizeCoreApplyRequest(merged)
}

func loadCoreApplyStateTx(tx *gorm.DB, lock bool) (coreApplyState, error) {
	var row model.Setting
	query := tx.Where("key = ?", coreApplyStateKey)
	if lock && tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.Limit(1).Find(&row).Error; err != nil {
		return coreApplyState{}, err
	}
	if row.Id == 0 || strings.TrimSpace(row.Value) == "" {
		return coreApplyState{}, nil
	}
	var state coreApplyState
	if err := json.Unmarshal([]byte(row.Value), &state); err != nil {
		return coreApplyState{}, common.NewErrorf("invalid core apply state: %v", err)
	}
	if state.Applied > state.Version {
		state.Applied = state.Version
	}
	return state, nil
}

func saveCoreApplyStateTx(tx *gorm.DB, state coreApplyState) error {
	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	res := tx.Model(model.Setting{}).Where("key = ?", coreApplyStateKey).Update("value", string(encoded))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return tx.Create(&model.Setting{Key: coreApplyStateKey, Value: string(encoded)}).Error
	}
	return nil
}

func setCoreApplyOutcome(state *coreApplyState, version uint64, status string, attempts int, errText string) {
	if state == nil || version == 0 {
		return
	}
	for i := range state.Outcomes {
		if state.Outcomes[i].Version == version {
			state.Outcomes[i].State = status
			state.Outcomes[i].Attempts = attempts
			state.Outcomes[i].Error = errText
			return
		}
	}
	state.Outcomes = append(state.Outcomes, coreApplyOutcome{Version: version, State: status, Attempts: attempts, Error: errText})
	if len(state.Outcomes) > maxCoreApplyResults {
		state.Outcomes = append([]coreApplyOutcome(nil), state.Outcomes[len(state.Outcomes)-maxCoreApplyResults:]...)
	}
}

func compactPendingLocked(state *coreApplyState, version uint64) {
	if state == nil || len(state.Pending) <= maxCoreApplyPending {
		return
	}
	merged := unionPendingRequest(state.Pending)
	old := state.Pending
	state.Pending = []coreApplyTask{{Version: version, Req: merged}}
	for _, task := range old {
		if task.Version == version {
			continue
		}
		setCoreApplyOutcome(state, task.Version, "superseded", task.Attempts, task.LastError)
	}
	setCoreApplyOutcome(state, version, "pending", 0, "")
}

// RegisterCoreApplyTx registers the post-commit core apply for changes already
// written in tx. It must be the last database operation before tx.Commit so
// the locked version row (or SQLite's writer lock) orders versions by commit.
// The caller must not publish the handle when Commit fails.
func RegisterCoreApplyTx(tx *gorm.DB, req CoreApplyRequest) (CoreApplyHandle, error) {
	if tx == nil {
		return CoreApplyHandle{}, common.NewError("core apply registration requires a transaction")
	}
	state, err := loadCoreApplyStateTx(tx, true)
	if err != nil {
		return CoreApplyHandle{}, err
	}
	if req.ExpectedVersion != nil && *req.ExpectedVersion != state.Version {
		return CoreApplyHandle{}, common.NewErrorf("core apply version conflict: expected %d, current %d", *req.ExpectedVersion, state.Version)
	}
	normalized := normalizeCoreApplyRequest(req)
	next := state.Version + 1
	handle := CoreApplyHandle{Version: next, Noop: !normalized.needsApply()}
	if handle.Noop {
		state.Version = next
		if len(state.Pending) == 0 {
			state.Applied = next
		}
		setCoreApplyOutcome(&state, next, "noop", 0, "")
	} else {
		state.Version = next
		state.Pending = append(state.Pending, coreApplyTask{Version: next, Req: normalized})
		compactPendingLocked(&state, next)
		setCoreApplyOutcome(&state, next, "pending", 0, "")
	}
	if err := saveCoreApplyStateTx(tx, state); err != nil {
		return CoreApplyHandle{}, err
	}
	return handle, nil
}

// RunCoreApplyTx runs fn in a transaction, registers req in that same
// transaction and commits while holding the commit-order lock. This is the
// narrow entry for 03 client resources/batches and 06 expiry/reset writes.
func RunCoreApplyTx(req CoreApplyRequest, fn func(tx *gorm.DB) error) (CoreApplyHandle, error) {
	coreCommitMu.Lock()
	defer coreCommitMu.Unlock()
	db := database.GetDB()
	if db == nil {
		return CoreApplyHandle{}, common.NewError("database is not initialized")
	}
	tx := db.Begin()
	if tx.Error != nil {
		return CoreApplyHandle{}, tx.Error
	}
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
	if fn != nil {
		if err := fn(tx); err != nil {
			return CoreApplyHandle{}, err
		}
	}
	handle, err := RegisterCoreApplyTx(tx, req)
	if err != nil {
		return CoreApplyHandle{}, err
	}
	if coreApplyCommitHook != nil {
		if err := coreApplyCommitHook(tx); err != nil {
			return CoreApplyHandle{}, err
		}
	}
	if err := tx.Commit().Error; err != nil {
		return CoreApplyHandle{}, err
	}
	committed = true
	return handle, nil
}

// PublishCoreApply applies committed pending work in version order. Call it
// only after the registering transaction committed. An apply failure never
// rolls back the committed business data; it is recorded and queryable.
func PublishCoreApply(handle CoreApplyHandle) CoreApplyResult {
	if handle.Version == 0 {
		return CoreApplyResult{State: "unknown"}
	}
	if err := applyPendingCore(); err != nil {
		logger.Warning("core apply failed: ", err)
	}
	return CoreApplyResultOf(handle.Version)
}

// CoreApplyResultOf reports the state of a registered version.
func CoreApplyResultOf(version uint64) CoreApplyResult {
	if version == 0 {
		return CoreApplyResult{State: "unknown"}
	}
	db := database.GetDB()
	if db == nil {
		return CoreApplyResult{Version: version, State: "unknown"}
	}
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		return CoreApplyResult{Version: version, State: "unknown", Error: err.Error()}
	}
	result := CoreApplyResult{Version: version, AppliedVersion: state.Applied, Pending: len(state.Pending)}
	for _, task := range state.Pending {
		if task.Version == version {
			result.Attempts = task.Attempts
			result.Error = task.LastError
			if task.LastError != "" || task.Attempts > 0 || task.Attempts >= maxCoreApplyTries {
				result.State = "failed"
			} else {
				result.State = "pending"
			}
			return result
		}
	}
	for i := len(state.Outcomes) - 1; i >= 0; i-- {
		if state.Outcomes[i].Version == version {
			result.State = state.Outcomes[i].State
			result.Attempts = state.Outcomes[i].Attempts
			result.Error = state.Outcomes[i].Error
			return result
		}
	}
	if version <= state.Applied {
		result.State = "applied"
		return result
	}
	result.State = "unknown"
	return result
}

// CoreApplyPending reports how many committed tasks are still waiting and the
// persisted version / applied version pair.
func CoreApplyPending() (pending int, version uint64, applied uint64, err error) {
	db := database.GetDB()
	if db == nil {
		return 0, 0, 0, common.NewError("database is not initialized")
	}
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		return 0, 0, 0, err
	}
	return len(state.Pending), state.Version, state.Applied, nil
}

// RetryCoreApply resets the retry budget of failed/pending tasks and applies
// them from the latest committed snapshot.
func RetryCoreApply() (CoreApplyResult, error) {
	coreCommitMu.Lock()
	db := database.GetDB()
	if db == nil {
		coreCommitMu.Unlock()
		return CoreApplyResult{}, common.NewError("database is not initialized")
	}
	tx := db.Begin()
	if tx.Error != nil {
		coreCommitMu.Unlock()
		return CoreApplyResult{}, tx.Error
	}
	state, err := loadCoreApplyStateTx(tx, true)
	if err != nil {
		tx.Rollback()
		coreCommitMu.Unlock()
		return CoreApplyResult{}, err
	}
	retryVersion := state.Version
	if len(state.Pending) > 0 {
		retryVersion = state.Pending[0].Version
		for i := range state.Pending {
			if state.Pending[i].Version > retryVersion {
				retryVersion = state.Pending[i].Version
			}
			state.Pending[i].Attempts = 0
			state.Pending[i].LastError = ""
			setCoreApplyOutcome(&state, state.Pending[i].Version, "pending", 0, "")
		}
	}
	if err := saveCoreApplyStateTx(tx, state); err != nil {
		tx.Rollback()
		coreCommitMu.Unlock()
		return CoreApplyResult{}, err
	}
	if err := tx.Commit().Error; err != nil {
		coreCommitMu.Unlock()
		return CoreApplyResult{}, err
	}
	coreCommitMu.Unlock()
	if err := applyPendingCore(); err != nil {
		logger.Warning("core apply retry failed: ", err)
	}
	return CoreApplyResultOf(retryVersion), nil
}

func beginSnapshotRead(db *gorm.DB) (*gorm.DB, error) {
	if db == nil {
		return nil, common.NewError("database is not initialized")
	}
	var tx *gorm.DB
	if db.Dialector.Name() == "postgres" {
		tx = db.Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	} else {
		tx = db.Begin()
	}
	if tx.Error != nil {
		return nil, tx.Error
	}
	return tx, nil
}

func finishSnapshotRead(tx *gorm.DB) {
	if tx == nil {
		return
	}
	_ = tx.Rollback().Error
}

func readSettingValueTx(tx *gorm.DB, key string) (string, bool, error) {
	var row model.Setting
	if err := tx.Where("key = ?", key).Limit(1).Find(&row).Error; err != nil {
		return "", false, err
	}
	if row.Id == 0 {
		return "", false, nil
	}
	return row.Value, true, nil
}

func readBaseConfigFromDB(db *gorm.DB) (string, error) {
	value, found, err := readSettingValueTx(db, "config")
	if err != nil {
		return "", err
	}
	if !found {
		return defaultConfig, nil
	}
	return value, nil
}

func loadClientIdentitiesTx(tx *gorm.DB) (map[string]uint64, error) {
	var rows []struct {
		Id   uint
		Name string
	}
	if err := tx.Model(&model.Client{}).Select("id, name").Where("enable = ?", true).Scan(&rows).Error; err != nil {
		return nil, err
	}
	identities := make(map[string]uint64, len(rows))
	for _, row := range rows {
		if row.Id == 0 || row.Name == "" {
			continue
		}
		if _, exists := identities[row.Name]; exists {
			// Same name can only be one client row; if legacy data has a
			// duplicate keep the lowest stable id deterministically.
			continue
		}
		identities[row.Name] = uint64(row.Id)
	}
	return identities, nil
}

func loadIPOptionsTx(tx *gorm.DB) (int, int, bool) {
	ipv4Prefix, ipv6Prefix := 32, 64
	if value, found, err := readSettingValueTx(tx, "ipv4Prefix"); err == nil && found {
		if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed >= 1 && parsed <= 32 {
			ipv4Prefix = parsed
		}
	}
	if value, found, err := readSettingValueTx(tx, "ipv6Prefix"); err == nil && found {
		if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed >= 1 && parsed <= 128 {
			ipv6Prefix = parsed
		}
	}
	dryRun := false
	if value, found, err := readSettingValueTx(tx, "ipLimitDryRun"); err == nil && found {
		if parsed, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			dryRun = parsed
		}
	}
	return ipv4Prefix, ipv6Prefix, dryRun
}

type preparedInbound struct {
	ID        uint
	Tag       string
	Enabled   bool
	Config    []byte
	KeepNames map[string]struct{}
	Upsert    bool
	Restart   bool
	UsersOnly bool
}

type preparedResource struct {
	ID      uint
	Tag     string
	Config  []byte
	Restart bool
}

type corePreparedApply struct {
	State      coreApplyState
	Request    CoreApplyRequest
	Identities map[string]uint64
	Inbounds   []preparedInbound
	Outbounds  []preparedResource
	Endpoints  []preparedResource
	Services   []preparedResource
	FullConfig []byte
	Limits     map[string]int
	Rates      map[string]core.UserRate
	IPLimits   map[string]int
	IPv4Prefix int
	IPv6Prefix int
	DryRun     bool
	Policies   map[uint16]core.ProxyProtocolConfig
}

func loadPreparedCoreApply() (*corePreparedApply, error) {
	db := database.GetDB()
	tx, err := beginSnapshotRead(db)
	if err != nil {
		return nil, err
	}
	if tx.Error != nil {
		return nil, tx.Error
	}
	defer finishSnapshotRead(tx)
	state, err := loadCoreApplyStateTx(tx, false)
	if err != nil {
		return nil, err
	}
	prepared := &corePreparedApply{State: state}
	if len(state.Pending) == 0 {
		return prepared, nil
	}
	prepared.Request = unionPendingRequest(state.Pending)
	req := prepared.Request
	prepared.Identities, err = loadClientIdentitiesTx(tx)
	if err != nil {
		return nil, err
	}
	if req.ReloadConfig {
		raw, err := (&ConfigService{}).getConfigFromDB(tx, "")
		if err != nil {
			return nil, err
		}
		prepared.FullConfig = append([]byte(nil), (*raw)...)
	}
	// Inbounds: structural upserts, restarts and user updates, each rendered
	// from this same committed snapshot and deduplicated by inbound id.
	inboundIDs := normalizeUintList(append(append(append([]uint{}, req.InboundIDs...), req.InboundUpsertIDs...), req.RestartInboundIDs...))
	if len(inboundIDs) > 0 {
		var rows []*model.Inbound
		if err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ?", inboundIDs).Find(&rows).Error; err != nil {
			return nil, err
		}
		byID := make(map[uint]*model.Inbound, len(rows))
		for _, row := range rows {
			byID[row.Id] = row
		}
		upsertSet := toUintSet(req.InboundUpsertIDs)
		restartSet := toUintSet(req.RestartInboundIDs)
		userSet := toUintSet(req.InboundIDs)
		for _, id := range inboundIDs {
			row := byID[id]
			if row == nil {
				continue
			}
			item := preparedInbound{ID: id, Tag: row.Tag, Enabled: row.Enable}
			item.Upsert = upsertSet[id]
			item.Restart = restartSet[id]
			item.UsersOnly = userSet[id] && !item.Upsert && !item.Restart && row.Enable
			if row.Enable {
				rendered, err := (&InboundService{}).renderInboundConfig(tx, row)
				if err != nil {
					return nil, err
				}
				item.Config = rendered
				keep, err := (&InboundService{}).enabledClientNames(tx, row.Id)
				if err != nil {
					return nil, err
				}
				item.KeepNames = keep
			}
			prepared.Inbounds = append(prepared.Inbounds, item)
		}
	}
	// Outbounds / endpoints / services upserts.
	if len(req.OutboundUpsertIDs) > 0 {
		var rows []*model.Outbound
		if err := tx.Where("id in ?", req.OutboundUpsertIDs).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return nil, err
			}
			prepared.Outbounds = append(prepared.Outbounds, preparedResource{ID: row.Id, Tag: row.Tag, Config: encoded})
		}
	}
	if len(req.EndpointUpsertIDs) > 0 {
		var rows []*model.Endpoint
		if err := tx.Where("id in ?", req.EndpointUpsertIDs).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return nil, err
			}
			prepared.Endpoints = append(prepared.Endpoints, preparedResource{ID: row.Id, Tag: row.Tag, Config: encoded})
		}
	}
	serviceIDs := normalizeUintList(append(append([]uint{}, req.ServiceUpsertIDs...), req.RestartServiceIDs...))
	if len(serviceIDs) > 0 {
		var rows []*model.Service
		if err := tx.Model(model.Service{}).Preload("Tls").Where("id in ?", serviceIDs).Find(&rows).Error; err != nil {
			return nil, err
		}
		upsertSet := toUintSet(req.ServiceUpsertIDs)
		restartSet := toUintSet(req.RestartServiceIDs)
		for _, row := range rows {
			if !upsertSet[row.Id] && !restartSet[row.Id] {
				continue
			}
			encoded, err := row.MarshalJSON()
			if err != nil {
				return nil, err
			}
			prepared.Services = append(prepared.Services, preparedResource{ID: row.Id, Tag: row.Tag, Config: encoded, Restart: restartSet[row.Id]})
		}
	}
	if req.SyncLimits || req.ReloadConfig {
		prepared.Limits, err = (&ClientService{}).GetMaxConnsMap(tx)
		if err != nil {
			return nil, err
		}
		prepared.Rates, err = SyncEffectiveUserRates(tx)
		if err != nil {
			return nil, err
		}
		prepared.IPLimits, err = (&ClientService{}).GetIPLimitMap(tx)
		if err != nil {
			return nil, err
		}
		prepared.IPv4Prefix, prepared.IPv6Prefix, prepared.DryRun = loadIPOptionsTx(tx)
	}
	if req.SyncProxyPolicies || req.ReloadConfig || len(req.InboundUpsertIDs) > 0 || len(req.InboundRemovals) > 0 {
		prepared.Policies, err = (&InboundService{}).GetProxyProtocolPolicies(tx)
		if err != nil {
			return nil, err
		}
	}
	return prepared, nil
}

func toUintSet(ids []uint) map[uint]bool {
	set := make(map[uint]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// preValidateCoreApplyTx rejects a config the core would fail to decode before
// the transaction commits, so an invalid save returns an error and leaves the
// running core untouched.
func preValidateCoreApplyTx(tx *gorm.DB, req CoreApplyRequest) error {
	if !req.needsApply() {
		return nil
	}
	vc := validationCore()
	inboundIDs := normalizeUintList(append(append(append([]uint{}, req.InboundIDs...), req.InboundUpsertIDs...), req.RestartInboundIDs...))
	if len(inboundIDs) > 0 {
		var rows []*model.Inbound
		if err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ?", inboundIDs).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			if !row.Enable {
				continue
			}
			config, err := (&InboundService{}).renderInboundConfig(tx, row)
			if err != nil {
				return err
			}
			if err := vc.ValidateInboundConfig(config); err != nil {
				return common.NewErrorf("invalid inbound %q: %v", row.Tag, err)
			}
		}
	}
	if len(req.OutboundUpsertIDs) > 0 {
		var rows []*model.Outbound
		if err := tx.Where("id in ?", req.OutboundUpsertIDs).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return err
			}
			if err := vc.ValidateOutbound(encoded); err != nil {
				return common.NewErrorf("invalid outbound %q: %v", row.Tag, err)
			}
		}
	}
	if len(req.EndpointUpsertIDs) > 0 {
		var rows []*model.Endpoint
		if err := tx.Where("id in ?", req.EndpointUpsertIDs).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return err
			}
			if err := vc.ValidateEndpointConfig(encoded); err != nil {
				return common.NewErrorf("invalid endpoint %q: %v", row.Tag, err)
			}
		}
	}
	serviceIDs := normalizeUintList(append(append([]uint{}, req.ServiceUpsertIDs...), req.RestartServiceIDs...))
	if len(serviceIDs) > 0 {
		var rows []*model.Service
		if err := tx.Model(model.Service{}).Preload("Tls").Where("id in ?", serviceIDs).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return err
			}
			if err := vc.ValidateServiceConfig(encoded); err != nil {
				return common.NewErrorf("invalid service %q: %v", row.Tag, err)
			}
		}
	}
	if req.ReloadConfig {
		raw, err := (&ConfigService{}).getConfigFromDB(tx, "")
		if err != nil {
			return err
		}
		if err := vc.ValidateConfig(*raw); err != nil {
			return common.NewErrorf("invalid config: %v", err)
		}
	}
	return nil
}

func coreApplyFault(version uint64, kind string, target string) error {
	if coreApplyApplyHook == nil {
		return nil
	}
	return coreApplyApplyHook(version, kind, target)
}

func applyPendingCore() error {
	if corePtr == nil {
		return nil
	}
	// Never block a save behind a long lifecycle sequence: the task and its
	// version are already persisted, and the next save, retry or the watchdog
	// start path drains them once the lifecycle lock is free.
	if !lifecycleMu.TryLock() {
		return nil
	}
	defer lifecycleMu.Unlock()
	return applyPendingCoreLocked()
}

func applyPendingCoreLocked() error {
	if corePtr == nil {
		return nil
	}
	if inMaintenanceSafe() {
		return nil
	}
	if !corePtr.IsRunning() {
		return nil
	}
	const maxRounds = 16
	for round := 0; round < maxRounds; round++ {
		prepared, err := loadPreparedCoreApply()
		if err != nil {
			return err
		}
		if len(prepared.State.Pending) == 0 {
			if prepared.State.Applied < prepared.State.Version {
				if err := markCoreApplyNoPending(prepared.State.Version); err != nil {
					return err
				}
			}
			return nil
		}
		allCapped := true
		for _, task := range prepared.State.Pending {
			if task.Attempts < maxCoreApplyTries {
				allCapped = false
				break
			}
		}
		if allCapped {
			return nil
		}
		maxVersion := prepared.State.Version
		if err := applyPreparedLocked(prepared, maxVersion); err != nil {
			recordCoreApplyFailure(prepared.State, maxVersion, err)
			return err
		}
		if err := markCoreApplyApplied(maxVersion); err != nil {
			return err
		}
	}
	return nil
}

func inMaintenanceSafe() bool {
	return (&ConfigService{}).inMaintenance()
}

func applyPreparedLocked(prepared *corePreparedApply, version uint64) error {
	req := prepared.Request
	if req.ReloadConfig {
		if err := coreApplyFault(version, "reload_config", ""); err != nil {
			return err
		}
		return restartCoreFromPrepared(prepared)
	}
	if req.IdentityChanged {
		corePtr.SetClientIdentities(prepared.Identities)
	}
	// --- structural inbounds: removals first (revocation/delete), then
	// upserts/restarts rebuilt from the committed snapshot.
	inboundByID := make(map[uint]preparedInbound, len(prepared.Inbounds))
	enabledTags := make(map[string]bool)
	for _, item := range prepared.Inbounds {
		inboundByID[item.ID] = item
		if item.Enabled && (item.Upsert || item.Restart) {
			enabledTags[item.Tag] = true
		}
	}
	for _, tag := range req.InboundRemovals {
		if enabledTags[tag] {
			continue
		}
		if err := coreApplyFault(version, "inbound_remove", tag); err != nil {
			return err
		}
		if err := corePtr.RemoveInbound(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
		if box := corePtr.GetInstance(); box != nil && box.SessionTracker() != nil {
			box.SessionTracker().CloseByInbound(tag)
		}
	}
	for _, item := range prepared.Inbounds {
		if !item.Upsert && !item.Restart {
			continue
		}
		kind := "inbound_upsert"
		if item.Restart {
			kind = "inbound_restart"
		}
		if err := coreApplyFault(version, kind, item.Tag); err != nil {
			return err
		}
		if err := corePtr.RemoveInbound(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
		box := corePtr.GetInstance()
		if item.Restart && box != nil && box.SessionTracker() != nil {
			box.SessionTracker().CloseByInbound(item.Tag)
		}
		if !item.Enabled {
			if box != nil && box.SessionTracker() != nil {
				box.SessionTracker().CloseByInbound(item.Tag)
			}
			continue
		}
		if err := corePtr.AddInbound(item.Config); err != nil {
			return err
		}
	}

	// --- outbounds / endpoints / services
	for _, tag := range req.OutboundRemovals {
		if err := coreApplyFault(version, "outbound_remove", tag); err != nil {
			return err
		}
		if err := corePtr.RemoveOutbound(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
	}
	for _, item := range prepared.Outbounds {
		if err := coreApplyFault(version, "outbound_upsert", item.Tag); err != nil {
			return err
		}
		// Remove first so a retry after a partial apply is idempotent.
		if err := corePtr.RemoveOutbound(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
		if err := corePtr.AddOutbound(item.Config); err != nil {
			return err
		}
	}
	for _, tag := range req.EndpointRemovals {
		if err := coreApplyFault(version, "endpoint_remove", tag); err != nil {
			return err
		}
		if err := corePtr.RemoveEndpoint(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
	}
	for _, item := range prepared.Endpoints {
		if err := coreApplyFault(version, "endpoint_upsert", item.Tag); err != nil {
			return err
		}
		if err := corePtr.RemoveEndpoint(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
		if err := corePtr.AddEndpoint(item.Config); err != nil {
			return err
		}
	}
	for _, tag := range req.ServiceRemovals {
		if err := coreApplyFault(version, "service_remove", tag); err != nil {
			return err
		}
		if err := corePtr.RemoveService(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
	}
	for _, item := range prepared.Services {
		kind := "service_upsert"
		if item.Restart {
			kind = "service_restart"
		}
		if err := coreApplyFault(version, kind, item.Tag); err != nil {
			return err
		}
		if err := corePtr.RemoveService(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			return err
		}
		if err := corePtr.AddService(item.Config); err != nil {
			return err
		}
	}

	// --- in-place inbound user updates (one pass per inbound)
	for _, item := range prepared.Inbounds {
		if !item.UsersOnly {
			continue
		}
		if err := applyInboundUsersLocked(prepared, item, version); err != nil {
			return err
		}
	}

	if req.SyncLimits || req.ReloadConfig {
		if err := applyLimitsFromPrepared(prepared); err != nil {
			return err
		}
	}
	if req.SyncProxyPolicies || req.ReloadConfig || len(req.InboundUpsertIDs) > 0 || len(req.InboundRemovals) > 0 {
		if err := coreApplyFault(version, "proxy_policies", ""); err != nil {
			return err
		}
		corePtr.SetProxyProtocolPolicies(prepared.Policies)
	}
	return nil
}

func applyInboundUsersLocked(prepared *corePreparedApply, item preparedInbound, version uint64) error {
	var handled bool
	var err error
	if fault := coreApplyFault(version, "inbound_users", item.Tag); fault != nil {
		err = fault
	} else {
		handled, err = corePtr.UpdateInboundUsers(item.Config)
	}
	if err == nil && handled {
		if box := corePtr.GetInstance(); box != nil && box.SessionTracker() != nil {
			box.SessionTracker().CloseByInboundUsers(item.Tag, item.KeepNames)
		}
		corePtr.CloseInboundUserSessions(item.Tag, item.KeepNames)
		return nil
	}
	// In-place update failed or the protocol has no in-place path. A failed
	// in-place update must not leave old credentials authenticated: rebuild
	// the inbound from the committed snapshot, and if that also fails take the
	// listener down and cut its sessions before reporting failure.
	// Kick protocol-level sessions for revoked users while the inbound is
	// still reachable, then take the listener down.
	corePtr.CloseInboundUserSessions(item.Tag, item.KeepNames)
	if removeErr := corePtr.RemoveInbound(item.Tag); removeErr != nil && !errors.Is(removeErr, os.ErrInvalid) {
		return removeErr
	}
	box := corePtr.GetInstance()
	if box != nil && box.SessionTracker() != nil {
		// Cut only the revoked users' connections; unrelated users on the same
		// inbound keep their established long connections while the listener
		// is down (no new authentication until rebuild succeeds).
		box.SessionTracker().CloseByInboundUsers(item.Tag, item.KeepNames)
	}
	if !item.Enabled {
		return nil
	}
	if fallbackErr := coreApplyFault(version, "inbound_rebuild_add", item.Tag); fallbackErr != nil {
		return fallbackErr
	}
	if addErr := corePtr.AddInbound(item.Config); addErr != nil {
		// Keep the listener down: revoked/old credentials must not silently
		// keep working while the task is marked failed for retry.
		if box != nil && box.SessionTracker() != nil {
			box.SessionTracker().CloseByInboundUsers(item.Tag, item.KeepNames)
		}
		if err != nil {
			return fmt.Errorf("inbound %s user update failed (%v); rebuild failed: %w", item.Tag, err, addErr)
		}
		return fmt.Errorf("inbound %s rebuild failed: %w", item.Tag, addErr)
	}
	return nil
}

func applyLimitsFromPrepared(prepared *corePreparedApply) error {
	corePtr.SetUserLimits(prepared.Limits)
	corePtr.SetUserRates(prepared.Rates)
	corePtr.SetUserIPLimits(prepared.IPLimits)
	corePtr.SetIPOptions(prepared.IPv4Prefix, prepared.IPv6Prefix, prepared.DryRun)
	return nil
}

func restartCoreFromPrepared(prepared *corePreparedApply) error {
	if corePtr == nil {
		return nil
	}
	if corePtr.IsRunning() {
		if err := corePtr.Stop(); err != nil {
			return err
		}
	}
	corePtr.SetClientIdentities(prepared.Identities)
	corePtr.SetUserLimits(prepared.Limits)
	corePtr.SetUserRates(prepared.Rates)
	corePtr.SetUserIPLimits(prepared.IPLimits)
	corePtr.SetIPOptions(prepared.IPv4Prefix, prepared.IPv6Prefix, prepared.DryRun)
	corePtr.SetProxyProtocolPolicies(prepared.Policies)
	if err := corePtr.Start(prepared.FullConfig); err != nil {
		return err
	}
	return nil
}

func markCoreApplyNoPending(version uint64) error {
	coreCommitMu.Lock()
	defer coreCommitMu.Unlock()
	db := database.GetDB()
	if db == nil {
		return nil
	}
	tx := db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	state, err := loadCoreApplyStateTx(tx, true)
	if err != nil {
		tx.Rollback()
		return err
	}
	if len(state.Pending) != 0 {
		tx.Rollback()
		return nil
	}
	if version > state.Version {
		version = state.Version
	}
	if version > state.Applied {
		state.Applied = version
		if err := saveCoreApplyStateTx(tx, state); err != nil {
			tx.Rollback()
			return err
		}
	} else {
		tx.Rollback()
		return nil
	}
	return tx.Commit().Error
}

func markCoreApplyApplied(version uint64) error {
	coreCommitMu.Lock()
	defer coreCommitMu.Unlock()
	db := database.GetDB()
	if db == nil {
		return nil
	}
	tx := db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	state, err := loadCoreApplyStateTx(tx, true)
	if err != nil {
		tx.Rollback()
		return err
	}
	remaining := make([]coreApplyTask, 0, len(state.Pending))
	for _, task := range state.Pending {
		if task.Version <= version {
			setCoreApplyOutcome(&state, task.Version, "applied", task.Attempts, "")
			continue
		}
		remaining = append(remaining, task)
	}
	state.Pending = remaining
	if version > state.Applied && version <= state.Version {
		state.Applied = version
	}
	if len(state.Pending) == 0 && state.Version > state.Applied {
		state.Applied = state.Version
	}
	if err := saveCoreApplyStateTx(tx, state); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

func recordCoreApplyFailure(state coreApplyState, version uint64, cause error) {
	if cause == nil {
		return
	}
	coreCommitMu.Lock()
	defer coreCommitMu.Unlock()
	db := database.GetDB()
	if db == nil {
		return
	}
	tx := db.Begin()
	if tx.Error != nil {
		return
	}
	latest, err := loadCoreApplyStateTx(tx, true)
	if err != nil {
		tx.Rollback()
		return
	}
	msg := cause.Error()
	for i := range latest.Pending {
		if latest.Pending[i].Version <= version {
			if latest.Pending[i].Attempts < maxCoreApplyTries {
				latest.Pending[i].Attempts++
			}
			latest.Pending[i].LastError = msg
			setCoreApplyOutcome(&latest, latest.Pending[i].Version, "failed", latest.Pending[i].Attempts, msg)
		}
	}
	if err := saveCoreApplyStateTx(tx, latest); err != nil {
		tx.Rollback()
		return
	}
	if err := tx.Commit().Error; err != nil {
		return
	}
}

// loadStartSnapshot reads the base config, rendered effective config,
// identities, limits and proxy policies from one committed snapshot. The
// returned version is used to mark committed pending applies as satisfied
// after a successful start/restart.
type coreStartSnapshot struct {
	Version    uint64
	RawConfig  []byte
	Identities map[string]uint64
	Limits     map[string]int
	Rates      map[string]core.UserRate
	IPLimits   map[string]int
	IPv4Prefix int
	IPv6Prefix int
	DryRun     bool
	Policies   map[uint16]core.ProxyProtocolConfig
}

func loadStartSnapshot(baseOverride string) (*coreStartSnapshot, error) {
	db := database.GetDB()
	tx, err := beginSnapshotRead(db)
	if err != nil {
		return nil, err
	}
	if tx.Error != nil {
		return nil, tx.Error
	}
	defer finishSnapshotRead(tx)
	state, err := loadCoreApplyStateTx(tx, false)
	if err != nil {
		return nil, err
	}
	raw, err := (&ConfigService{}).getConfigFromDB(tx, baseOverride)
	if err != nil {
		return nil, err
	}
	identities, err := loadClientIdentitiesTx(tx)
	if err != nil {
		return nil, err
	}
	limits, err := (&ClientService{}).GetMaxConnsMap(tx)
	if err != nil {
		return nil, err
	}
	rates, err := SyncEffectiveUserRates(tx)
	if err != nil {
		return nil, err
	}
	ipLimits, err := (&ClientService{}).GetIPLimitMap(tx)
	if err != nil {
		return nil, err
	}
	ipv4, ipv6, dry := loadIPOptionsTx(tx)
	policies, err := (&InboundService{}).GetProxyProtocolPolicies(tx)
	if err != nil {
		return nil, err
	}
	return &coreStartSnapshot{
		Version:    state.Version,
		RawConfig:  append([]byte(nil), (*raw)...),
		Identities: identities,
		Limits:     limits,
		Rates:      rates,
		IPLimits:   ipLimits,
		IPv4Prefix: ipv4,
		IPv6Prefix: ipv6,
		DryRun:     dry,
		Policies:   policies,
	}, nil
}

func publishStartSnapshot(snapshot *coreStartSnapshot) {
	if corePtr == nil || snapshot == nil {
		return
	}
	corePtr.SetClientIdentities(snapshot.Identities)
	corePtr.SetUserLimits(snapshot.Limits)
	corePtr.SetUserRates(snapshot.Rates)
	corePtr.SetUserIPLimits(snapshot.IPLimits)
	corePtr.SetIPOptions(snapshot.IPv4Prefix, snapshot.IPv6Prefix, snapshot.DryRun)
	corePtr.SetProxyProtocolPolicies(snapshot.Policies)
}

// sanitizeAuditData masks credential fields before storing the audit row. The
// stored business data itself is never modified.
func sanitizeAuditData(data json.RawMessage) json.RawMessage {
	if len(data) == 0 {
		return data
	}
	var value interface{}
	if err := json.Unmarshal(data, &value); err != nil {
		// Non-JSON payloads are stored as-is (ids/tags/strings).
		return data
	}
	maskSensitive(value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return data
	}
	return encoded
}

func isSensitiveAuditKey(key string) bool {
	lower := strings.ToLower(key)
	if strings.Contains(lower, "public_key") || strings.Contains(lower, "publickey") {
		return false
	}
	for _, token := range []string{"password", "passwd", "secret", "private_key", "privatekey", "auth_str", "userkey", "pre_shared_key", "preshared", "psk", "uuid"} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return lower == "pass"
}

func maskSensitive(value interface{}) {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, item := range typed {
			if isSensitiveAuditKey(key) {
				if _, isString := item.(string); isString {
					typed[key] = "***"
					continue
				}
				typed[key] = "***"
				continue
			}
			maskSensitive(item)
		}
	case []interface{}:
		for _, item := range typed {
			maskSensitive(item)
		}
	}
}

// fingerprints for deciding whether a client save actually needs a core apply
type clientCoreFingerprint struct {
	Name      string
	Enable    bool
	MaxConns  int
	IPLimit   int
	UpMbps    int
	DownMbps  int
	Dynamic   bool
	DynThresh int
	DynTrig   int
	DynLimit  int
	DynSecs   int
	UUID      string
	Config    string
}

func fingerprintClient(client model.Client) clientCoreFingerprint {
	return clientCoreFingerprint{
		Name:      client.Name,
		Enable:    client.Enable,
		MaxConns:  client.MaxConns,
		IPLimit:   client.IPLimit,
		UpMbps:    client.UpMbps,
		DownMbps:  client.DownMbps,
		Dynamic:   client.DynamicDownEnabled,
		DynThresh: client.DynamicDownThresholdMbps,
		DynTrig:   client.DynamicDownTriggerSeconds,
		DynLimit:  client.DynamicDownLimitMbps,
		DynSecs:   client.DynamicDownLimitSeconds,
		UUID:      client.UUID,
		Config:    string(client.Config),
	}
}

func limitsChangedBetween(oldRows, newRows map[uint]clientCoreFingerprint) bool {
	if len(oldRows) != len(newRows) {
		return true
	}
	for id, oldRow := range oldRows {
		newRow, ok := newRows[id]
		if !ok {
			return true
		}
		if oldRow.MaxConns != newRow.MaxConns || oldRow.IPLimit != newRow.IPLimit ||
			oldRow.UpMbps != newRow.UpMbps || oldRow.DownMbps != newRow.DownMbps ||
			oldRow.Dynamic != newRow.Dynamic || oldRow.DynThresh != newRow.DynThresh ||
			oldRow.DynTrig != newRow.DynTrig || oldRow.DynLimit != newRow.DynLimit ||
			oldRow.DynSecs != newRow.DynSecs {
			return true
		}
	}
	return false
}

func identityChangedBetween(oldRows, newRows map[uint]clientCoreFingerprint) bool {
	if len(oldRows) != len(newRows) {
		return true
	}
	for id, oldRow := range oldRows {
		newRow, ok := newRows[id]
		if !ok {
			return true
		}
		if oldRow.Name != newRow.Name || oldRow.Enable != newRow.Enable {
			return true
		}
	}
	return false
}

func loadClientFingerprints(tx *gorm.DB, ids []uint) (map[uint]clientCoreFingerprint, error) {
	out := make(map[uint]clientCoreFingerprint, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []model.Client
	if err := tx.Where("id in ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.Id] = fingerprintClient(row)
	}
	return out, nil
}

// clientSaveTargetIDs extracts the existing client ids a clients Save may
// touch, for before/after comparison inside the same transaction.
func clientSaveTargetIDs(act string, data json.RawMessage) []uint {
	switch act {
	case "edit":
		var client model.Client
		if err := json.Unmarshal(data, &client); err == nil && client.Id != 0 {
			return []uint{client.Id}
		}
	case "del":
		ids, err := clientDeleteIDs("del", data)
		if err == nil {
			return ids
		}
	case "delbulk":
		ids, err := clientDeleteIDs("delbulk", data)
		if err == nil {
			return ids
		}
	case "editbulk":
		trimmed := strings.TrimSpace(string(data))
		if strings.HasPrefix(trimmed, "{") {
			var req bulkClientEdit
			if err := json.Unmarshal(data, &req); err == nil {
				return normalizeUintList(req.Ids)
			}
		} else {
			var clients []model.Client
			if err := json.Unmarshal(data, &clients); err == nil {
				ids := make([]uint, 0, len(clients))
				for _, client := range clients {
					if client.Id != 0 {
						ids = append(ids, client.Id)
					}
				}
				return normalizeUintList(ids)
			}
		}
	}
	return nil
}

// sameFingerprint is used by tests to assert exact snapshot consistency.
func sameFingerprint(a, b clientCoreFingerprint) bool {
	return reflect.DeepEqual(a, b)
}
