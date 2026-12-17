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
	"weak"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/usageorigin"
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
	coreApplyQueryChunk = 400
)

// coreCommitMu serialises business transactions that register a core apply.
// Holding it across the commit guarantees the persisted version order is the
// commit order, not a timestamp or Max(changes.id).
var coreCommitMu sync.Mutex

// Test seams. Production leaves these nil.
var (
	coreApplyCommitHook          func(tx *gorm.DB) error
	coreApplyApplyHook           func(version uint64, kind string, target string) error
	coreApplySkipPublishHook     func(handle CoreApplyHandle) bool
	coreApplyFailureWriteHook    func(tx *gorm.DB) error
	coreApplyRevokeResultHook    func(tag string, result core.InboundAuthRevokeResult)
	coreApplyMarkAppliedHook     func(tx *gorm.DB) error
	coreApplyAfterMarkCommitHook func(version uint64) error
)

func coreApplyPublishSkipped(handle CoreApplyHandle) bool {
	if coreApplySkipPublishHook == nil {
		return false
	}
	return coreApplySkipPublishHook(handle)
}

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
	// InboundDeleteTags marks explicit delete intents. It is distinct from an
	// edit's oldTag in InboundRemovals: a delete followed by creating a new
	// entity under the same tag must not inherit the old entity's credentials.
	InboundDeleteTags []string `json:"inboundDeleteTags,omitempty"`
	// InboundDeleteIntentTokens binds each explicit delete intent to the version
	// that created it, so pending compaction/merge preserves intent identity
	// instead of mistaking an older consumed intent for a newer delete.
	InboundDeleteIntentTokens map[string]uint64 `json:"inboundDeleteIntentTokens,omitempty"`
	// RestartInboundIDs are inbounds that must be rebuilt (TLS changes).
	RestartInboundIDs []uint `json:"restartInboundIds,omitempty"`

	OutboundUpsertIDs []uint   `json:"outboundUpsertIds,omitempty"`
	OutboundRemovals  []string `json:"outboundRemovals,omitempty"`
	EndpointUpsertIDs []uint   `json:"endpointUpsertIds,omitempty"`
	EndpointRemovals  []string `json:"endpointRemovals,omitempty"`
	ServiceUpsertIDs  []uint   `json:"serviceUpsertIds,omitempty"`
	ServiceRemovals   []string `json:"serviceRemovals,omitempty"`
	RestartServiceIDs []uint   `json:"restartServiceIds,omitempty"`

	// RevokeClientIDs explicitly revokes sessions/carriers for stable client
	// ids whose credentials changed while name and id stayed the same.
	RevokeClientIDs []uint64 `json:"revokeClientIds,omitempty"`

	SyncLimits        bool `json:"syncLimits,omitempty"`
	SyncProxyPolicies bool `json:"syncProxyPolicies,omitempty"`
	ReloadConfig      bool `json:"reloadConfig,omitempty"`
	// ManagedRoutes means the exclusive binding snapshot (name -> outbound
	// tag) changed and must be hot-switched on the running core without a
	// full config reload.
	ManagedRoutes bool `json:"managedRoutes,omitempty"`
	// IdentityChanged means the name->client_id snapshot may have changed and
	// must be replaced before any auth table generated from it is installed.
	IdentityChanged bool `json:"identityChanged,omitempty"`

	// ExpectedVersion rejects the transaction if the persisted core apply
	// version has moved, so callers can detect a concurrent change.
	ExpectedVersion *uint64 `json:"-"`
}

type coreApplyPlan struct {
	req        CoreApplyRequest
	routeWrite bool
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

func (p *coreApplyPlan) markRouteWrite() {
	if p != nil {
		p.routeWrite = true
	}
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
	p.req.InboundDeleteTags = append(p.req.InboundDeleteTags, tag)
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

type coreApplyTaskPart struct {
	Version uint64           `json:"version"`
	Req     CoreApplyRequest `json:"req"`
}

type coreApplyTask struct {
	Version   uint64              `json:"version"`
	Req       CoreApplyRequest    `json:"req"`
	Parts     []coreApplyTaskPart `json:"parts,omitempty"`
	Attempts  int                 `json:"attempts,omitempty"`
	LastError string              `json:"lastError,omitempty"`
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

func normalizeUint64List(in []uint64) []uint64 {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[uint64]struct{}, len(in))
	out := make([]uint64, 0, len(in))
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
	deleteSet := make(map[string]bool)
	for _, tag := range req.InboundDeleteTags {
		if trimmed := strings.TrimSpace(tag); trimmed != "" {
			deleteSet[trimmed] = true
		}
	}
	for tag, token := range req.InboundDeleteIntentTokens {
		if token == 0 {
			continue
		}
		if trimmed := strings.TrimSpace(tag); trimmed != "" {
			deleteSet[trimmed] = true
		}
	}
	deleteTags := make([]string, 0, len(deleteSet))
	for tag := range deleteSet {
		deleteTags = append(deleteTags, tag)
	}
	deleteTags = normalizeStringList(deleteTags)
	var tokens map[string]uint64
	if len(deleteSet) > 0 {
		tokens = make(map[string]uint64, len(deleteSet))
		for tag := range deleteSet {
			if token := req.InboundDeleteIntentTokens[tag]; token > 0 {
				tokens[tag] = token
			}
		}
		if len(tokens) == 0 {
			tokens = nil
		}
	}
	identityChanged := req.IdentityChanged || len(req.InboundIDs) > 0 || len(req.InboundUpsertIDs) > 0 || len(req.RestartInboundIDs) > 0 || len(deleteTags) > 0 || req.ReloadConfig
	removals := normalizeStringList(append(append([]string{}, req.InboundRemovals...), deleteTags...))
	return CoreApplyRequest{
		InboundIDs:                normalizeUintList(req.InboundIDs),
		InboundUpsertIDs:          normalizeUintList(req.InboundUpsertIDs),
		InboundRemovals:           removals,
		InboundDeleteTags:         deleteTags,
		InboundDeleteIntentTokens: tokens,
		RestartInboundIDs:         normalizeUintList(req.RestartInboundIDs),
		OutboundUpsertIDs:         normalizeUintList(req.OutboundUpsertIDs),
		OutboundRemovals:          normalizeStringList(req.OutboundRemovals),
		EndpointUpsertIDs:         normalizeUintList(req.EndpointUpsertIDs),
		EndpointRemovals:          normalizeStringList(req.EndpointRemovals),
		ServiceUpsertIDs:          normalizeUintList(req.ServiceUpsertIDs),
		ServiceRemovals:           normalizeStringList(req.ServiceRemovals),
		RestartServiceIDs:         normalizeUintList(req.RestartServiceIDs),
		RevokeClientIDs:           normalizeUint64List(req.RevokeClientIDs),
		SyncLimits:                req.SyncLimits,
		SyncProxyPolicies:         req.SyncProxyPolicies,
		ReloadConfig:              req.ReloadConfig,
		ManagedRoutes:             req.ManagedRoutes,
		IdentityChanged:           identityChanged,
	}
}

func (req CoreApplyRequest) needsApply() bool {
	return len(req.InboundIDs) > 0 || len(req.InboundUpsertIDs) > 0 || len(req.InboundRemovals) > 0 ||
		len(req.RestartInboundIDs) > 0 || len(req.OutboundUpsertIDs) > 0 || len(req.OutboundRemovals) > 0 ||
		len(req.EndpointUpsertIDs) > 0 || len(req.EndpointRemovals) > 0 || len(req.ServiceUpsertIDs) > 0 ||
		len(req.ServiceRemovals) > 0 || len(req.RestartServiceIDs) > 0 || len(req.RevokeClientIDs) > 0 || len(req.InboundDeleteTags) > 0 || req.SyncLimits ||
		req.SyncProxyPolicies || req.ReloadConfig || req.ManagedRoutes || req.IdentityChanged
}

func unionCoreApplyRequest(into *CoreApplyRequest, add CoreApplyRequest) {
	if into == nil {
		return
	}
	into.InboundIDs = append(into.InboundIDs, add.InboundIDs...)
	into.InboundUpsertIDs = append(into.InboundUpsertIDs, add.InboundUpsertIDs...)
	into.InboundRemovals = append(into.InboundRemovals, add.InboundRemovals...)
	into.InboundDeleteTags = append(into.InboundDeleteTags, add.InboundDeleteTags...)
	if len(add.InboundDeleteIntentTokens) > 0 {
		if into.InboundDeleteIntentTokens == nil {
			into.InboundDeleteIntentTokens = make(map[string]uint64, len(add.InboundDeleteIntentTokens))
		}
		for tag, token := range add.InboundDeleteIntentTokens {
			if token > into.InboundDeleteIntentTokens[tag] {
				into.InboundDeleteIntentTokens[tag] = token
			}
		}
	}
	into.RestartInboundIDs = append(into.RestartInboundIDs, add.RestartInboundIDs...)
	into.OutboundUpsertIDs = append(into.OutboundUpsertIDs, add.OutboundUpsertIDs...)
	into.OutboundRemovals = append(into.OutboundRemovals, add.OutboundRemovals...)
	into.EndpointUpsertIDs = append(into.EndpointUpsertIDs, add.EndpointUpsertIDs...)
	into.EndpointRemovals = append(into.EndpointRemovals, add.EndpointRemovals...)
	into.ServiceUpsertIDs = append(into.ServiceUpsertIDs, add.ServiceUpsertIDs...)
	into.ServiceRemovals = append(into.ServiceRemovals, add.ServiceRemovals...)
	into.RestartServiceIDs = append(into.RestartServiceIDs, add.RestartServiceIDs...)
	into.RevokeClientIDs = append(into.RevokeClientIDs, add.RevokeClientIDs...)
	into.SyncLimits = into.SyncLimits || add.SyncLimits
	into.SyncProxyPolicies = into.SyncProxyPolicies || add.SyncProxyPolicies
	into.ReloadConfig = into.ReloadConfig || add.ReloadConfig
	into.ManagedRoutes = into.ManagedRoutes || add.ManagedRoutes
	into.IdentityChanged = into.IdentityChanged || add.IdentityChanged
}

func normalizePendingTaskRequest(task coreApplyTask) CoreApplyRequest {
	req := normalizeCoreApplyRequest(task.Req)
	taskDelete := make(map[string]bool)
	for _, tag := range req.InboundDeleteTags {
		taskDelete[tag] = true
	}
	// Backward compatibility for pending tasks written before explicit
	// delete-intent tagging: an old delete task had removals and no upsert or
	// restart id in the same task. An edit's oldTag always accompanied its
	// upsert/restart id and is not a delete intent.
	if len(req.InboundUpsertIDs) == 0 && len(req.RestartInboundIDs) == 0 {
		for _, tag := range req.InboundRemovals {
			taskDelete[tag] = true
		}
	}
	if len(taskDelete) > 0 {
		if req.InboundDeleteIntentTokens == nil {
			req.InboundDeleteIntentTokens = make(map[string]uint64, len(taskDelete))
		}
		for tag := range taskDelete {
			req.InboundDeleteTags = append(req.InboundDeleteTags, tag)
			if req.InboundDeleteIntentTokens[tag] == 0 {
				req.InboundDeleteIntentTokens[tag] = task.Version
			}
		}
		req = normalizeCoreApplyRequest(req)
	}
	return req
}

func unionPendingRequest(tasks []coreApplyTask) CoreApplyRequest {
	var merged CoreApplyRequest
	for _, task := range tasks {
		unionCoreApplyRequest(&merged, normalizePendingTaskRequest(task))
	}
	return normalizeCoreApplyRequest(merged)
}

// lockCoreApplyStateTx serialises state registration/update across connections
// and processes on PostgreSQL. The advisory transaction lock is held until the
// caller's transaction commits or rolls back, so the version assigned under it
// is ordered by commit. SQLite serialises writers with its immediate
// transaction lock (and empty-table no-row SELECT FOR UPDATE has nothing to
// lock, which is why PostgreSQL needs the explicit advisory lock).
func lockCoreApplyStateTx(tx *gorm.DB) error {
	if tx == nil || tx.Dialector == nil {
		return common.NewError("core apply state lock requires a transaction")
	}
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	// Two-int4 form: namespace 1414089025 ("SUI!"), key 5 (05 core apply).
	if err := tx.Exec("SELECT pg_advisory_xact_lock(1414089025, 5)").Error; err != nil {
		return newStorageOperationError(err)
	}
	return nil
}

func loadCoreApplyStateTx(tx *gorm.DB, lock bool) (coreApplyState, error) {
	if lock {
		if err := lockCoreApplyStateTx(tx); err != nil {
			return coreApplyState{}, err
		}
	}
	var rows []model.Setting
	query := tx.Where("key = ?", coreApplyStateKey)
	if lock && tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.Order("id ASC").Limit(2).Find(&rows).Error; err != nil {
		return coreApplyState{}, newStorageReadError(err)
	}
	if len(rows) > 1 {
		return coreApplyState{}, common.NewError("duplicate core apply state rows")
	}
	if len(rows) == 0 || rows[0].Id == 0 || strings.TrimSpace(rows[0].Value) == "" {
		return coreApplyState{}, nil
	}
	var state coreApplyState
	if err := json.Unmarshal([]byte(rows[0].Value), &state); err != nil {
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
	// The state is always a single bookkeeping row. Locking (PG advisory lock,
	// SQLite writer lock) guarantees no concurrent insert can slip between the
	// update and the create.
	var rows []model.Setting
	if err := tx.Where("key = ?", coreApplyStateKey).Order("id ASC").Limit(2).Find(&rows).Error; err != nil {
		return newStorageReadError(err)
	}
	if len(rows) > 1 {
		return common.NewError("duplicate core apply state rows")
	}
	if len(rows) == 0 {
		if err := tx.Create(&model.Setting{Key: coreApplyStateKey, Value: string(encoded)}).Error; err != nil {
			return newStorageOperationError(err)
		}
		return nil
	}
	res := tx.Model(model.Setting{}).Where("id = ?", rows[0].Id).Update("value", string(encoded))
	if res.Error != nil {
		return newStorageOperationError(res.Error)
	}
	if res.RowsAffected != 1 {
		return common.NewErrorf("core apply state update affected %d rows", res.RowsAffected)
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

func taskApplyParts(task coreApplyTask) []coreApplyTaskPart {
	if len(task.Parts) == 0 {
		return []coreApplyTaskPart{{Version: task.Version, Req: task.Req}}
	}
	return task.Parts
}

func expandPendingTasksForApply(tasks []coreApplyTask) []coreApplyTask {
	expanded := make([]coreApplyTask, 0, len(tasks))
	for _, task := range tasks {
		for _, part := range taskApplyParts(task) {
			expanded = append(expanded, coreApplyTask{Version: part.Version, Req: part.Req})
		}
	}
	return expanded
}

func bumpCoreApplyVersion[K comparable](m map[K]uint64, key K, version uint64) {
	if version > m[key] {
		m[key] = version
	}
}

type coreApplyRemovalGuard struct {
	Version        uint64
	UpsertIDs      []uint
	RestartInbound []uint
}

// compactCoreApplyParts keeps only the latest necessary version for each
// atomic intent. A repeated intent updates its version instead of appending a
// new history part, so the persisted part count is bounded by the number of
// distinct pending intents (ids/tags across action fields plus the boolean
// flags), not by the number of commits or compaction rounds. Older "no parts"
// tasks and previous multi-part tasks are interpreted with the same legacy
// delete-intent inference before their intents are coalesced.
func compactCoreApplyParts(tasks []coreApplyTask, fallbackVersion uint64) []coreApplyTaskPart {
	inboundIDs := make(map[uint]uint64)
	inboundUpsertIDs := make(map[uint]uint64)
	inboundRemovals := make(map[string]uint64)
	deleteTokens := make(map[string]uint64)
	deleteVersions := make(map[string]uint64)
	restartInboundIDs := make(map[uint]uint64)
	outboundUpsertIDs := make(map[uint]uint64)
	outboundRemovals := make(map[string]uint64)
	endpointUpsertIDs := make(map[uint]uint64)
	endpointRemovals := make(map[string]uint64)
	serviceUpsertIDs := make(map[uint]uint64)
	serviceRemovals := make(map[string]uint64)
	restartServiceIDs := make(map[uint]uint64)
	revokeClientIDs := make(map[uint64]uint64)
	removalGuards := make(map[string]coreApplyRemovalGuard)
	var syncLimits, syncProxyPolicies, reloadConfig, managedRoutes, identityChanged uint64

	for _, task := range tasks {
		for _, raw := range taskApplyParts(task) {
			v := raw.Version
			if v == 0 {
				v = task.Version
			}
			if v == 0 {
				v = fallbackVersion
			}
			req := normalizePendingTaskRequest(coreApplyTask{Version: v, Req: raw.Req})
			for _, id := range req.InboundIDs {
				bumpCoreApplyVersion(inboundIDs, id, v)
			}
			for _, id := range req.InboundUpsertIDs {
				bumpCoreApplyVersion(inboundUpsertIDs, id, v)
			}
			deleteSet := make(map[string]bool, len(req.InboundDeleteTags))
			for _, tag := range req.InboundDeleteTags {
				deleteSet[tag] = true
				token := req.InboundDeleteIntentTokens[tag]
				if token == 0 {
					token = v
				}
				bumpCoreApplyVersion(deleteTokens, tag, token)
				partVersion := v
				if token > partVersion {
					partVersion = token
				}
				bumpCoreApplyVersion(deleteVersions, tag, partVersion)
			}
			plainRemoval := false
			for _, tag := range req.InboundRemovals {
				bumpCoreApplyVersion(inboundRemovals, tag, v)
				if !deleteSet[tag] {
					plainRemoval = true
				}
			}
			if plainRemoval {
				// A non-delete oldTag removal must stay paired with an edit/restart
				// marker so normalization never reclassifies it as an explicit
				// delete intent after its upsert/restart moves to a newer version.
				for _, tag := range req.InboundRemovals {
					if deleteSet[tag] {
						continue
					}
					if current, ok := removalGuards[tag]; !ok || v >= current.Version {
						// Share the already-normalized slices: every plain removal
						// tag from the same part references the same guard without
						// copying the full upsert/restart lists per tag.
						removalGuards[tag] = coreApplyRemovalGuard{
							Version:        v,
							UpsertIDs:      req.InboundUpsertIDs,
							RestartInbound: req.RestartInboundIDs,
						}
					}
				}
			}
			for _, id := range req.RestartInboundIDs {
				bumpCoreApplyVersion(restartInboundIDs, id, v)
			}
			for _, id := range req.OutboundUpsertIDs {
				bumpCoreApplyVersion(outboundUpsertIDs, id, v)
			}
			for _, tag := range req.OutboundRemovals {
				bumpCoreApplyVersion(outboundRemovals, tag, v)
			}
			for _, id := range req.EndpointUpsertIDs {
				bumpCoreApplyVersion(endpointUpsertIDs, id, v)
			}
			for _, tag := range req.EndpointRemovals {
				bumpCoreApplyVersion(endpointRemovals, tag, v)
			}
			for _, id := range req.ServiceUpsertIDs {
				bumpCoreApplyVersion(serviceUpsertIDs, id, v)
			}
			for _, tag := range req.ServiceRemovals {
				bumpCoreApplyVersion(serviceRemovals, tag, v)
			}
			for _, id := range req.RestartServiceIDs {
				bumpCoreApplyVersion(restartServiceIDs, id, v)
			}
			for _, id := range req.RevokeClientIDs {
				bumpCoreApplyVersion(revokeClientIDs, id, v)
			}
			if req.SyncLimits && v > syncLimits {
				syncLimits = v
			}
			if req.SyncProxyPolicies && v > syncProxyPolicies {
				syncProxyPolicies = v
			}
			if req.ReloadConfig && v > reloadConfig {
				reloadConfig = v
			}
			if req.ManagedRoutes && v > managedRoutes {
				managedRoutes = v
			}
			if req.IdentityChanged && v > identityChanged {
				identityChanged = v
			}
		}
	}

	partsByVersion := make(map[uint64]*CoreApplyRequest)
	part := func(version uint64) *CoreApplyRequest {
		if version == 0 {
			version = fallbackVersion
		}
		if version == 0 {
			version = 1
		}
		req := partsByVersion[version]
		if req == nil {
			req = &CoreApplyRequest{}
			partsByVersion[version] = req
		}
		return req
	}
	for id, v := range inboundIDs {
		part(v).InboundIDs = append(part(v).InboundIDs, id)
	}
	for id, v := range inboundUpsertIDs {
		part(v).InboundUpsertIDs = append(part(v).InboundUpsertIDs, id)
	}
	for id, v := range restartInboundIDs {
		part(v).RestartInboundIDs = append(part(v).RestartInboundIDs, id)
	}
	guardApplied := make(map[uint64]bool)
	for tag, v := range inboundRemovals {
		removeVersion := v
		if deleteVersion := deleteVersions[tag]; deleteVersion > removeVersion {
			removeVersion = deleteVersion
		}
		req := part(removeVersion)
		req.InboundRemovals = append(req.InboundRemovals, tag)
		if guard, ok := removalGuards[tag]; ok && guard.Version == removeVersion && !guardApplied[removeVersion] {
			// The guard only prevents legacy normalization from reclassifying a
			// plain removal as delete; attach it once per version and only when
			// this part does not already carry a real upsert/restart marker.
			if len(req.InboundUpsertIDs) > 0 || len(req.RestartInboundIDs) > 0 {
				guardApplied[removeVersion] = true
			} else if len(guard.UpsertIDs) > 0 || len(guard.RestartInbound) > 0 {
				req.InboundUpsertIDs = append(req.InboundUpsertIDs, guard.UpsertIDs...)
				req.RestartInboundIDs = append(req.RestartInboundIDs, guard.RestartInbound...)
				guardApplied[removeVersion] = true
			}
		}
	}
	for tag, token := range deleteTokens {
		v := deleteVersions[tag]
		if token > v {
			v = token
		}
		req := part(v)
		req.InboundDeleteTags = append(req.InboundDeleteTags, tag)
		if req.InboundDeleteIntentTokens == nil {
			req.InboundDeleteIntentTokens = make(map[string]uint64)
		}
		if token > req.InboundDeleteIntentTokens[tag] {
			req.InboundDeleteIntentTokens[tag] = token
		}
	}
	for id, v := range outboundUpsertIDs {
		part(v).OutboundUpsertIDs = append(part(v).OutboundUpsertIDs, id)
	}
	for tag, v := range outboundRemovals {
		part(v).OutboundRemovals = append(part(v).OutboundRemovals, tag)
	}
	for id, v := range endpointUpsertIDs {
		part(v).EndpointUpsertIDs = append(part(v).EndpointUpsertIDs, id)
	}
	for tag, v := range endpointRemovals {
		part(v).EndpointRemovals = append(part(v).EndpointRemovals, tag)
	}
	for id, v := range serviceUpsertIDs {
		part(v).ServiceUpsertIDs = append(part(v).ServiceUpsertIDs, id)
	}
	for tag, v := range serviceRemovals {
		part(v).ServiceRemovals = append(part(v).ServiceRemovals, tag)
	}
	for id, v := range restartServiceIDs {
		part(v).RestartServiceIDs = append(part(v).RestartServiceIDs, id)
	}
	for id, v := range revokeClientIDs {
		part(v).RevokeClientIDs = append(part(v).RevokeClientIDs, id)
	}
	if syncLimits > 0 {
		part(syncLimits).SyncLimits = true
	}
	if syncProxyPolicies > 0 {
		part(syncProxyPolicies).SyncProxyPolicies = true
	}
	if reloadConfig > 0 {
		part(reloadConfig).ReloadConfig = true
	}
	if managedRoutes > 0 {
		part(managedRoutes).ManagedRoutes = true
	}
	if identityChanged > 0 {
		part(identityChanged).IdentityChanged = true
	}

	versions := make([]uint64, 0, len(partsByVersion))
	for v := range partsByVersion {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	parts := make([]coreApplyTaskPart, 0, len(versions))
	for _, v := range versions {
		norm := normalizeCoreApplyRequest(*partsByVersion[v])
		if !norm.needsApply() {
			continue
		}
		parts = append(parts, coreApplyTaskPart{Version: v, Req: norm})
	}
	return parts
}

func compactPendingLocked(state *coreApplyState, version uint64) {
	if state == nil || len(state.Pending) <= maxCoreApplyPending {
		return
	}
	parts := compactCoreApplyParts(state.Pending, version)
	merged := unionPendingRequest(expandPendingTasksForApply([]coreApplyTask{{Version: version, Parts: parts}}))
	old := state.Pending
	state.Pending = []coreApplyTask{{Version: version, Req: merged, Parts: parts}}
	for _, task := range old {
		if task.Version == version {
			continue
		}
		setCoreApplyOutcome(state, task.Version, "superseded", task.Attempts, task.LastError)
	}
	setCoreApplyOutcome(state, version, "pending", 0, "")
}

// Minimal decidable domain errors keep registration callers from guessing
// rejection classes from an error string. They embed the original error so
// Error()/Unwrap() keep the existing text and error chain unchanged.
type coreApplyVersionConflictError struct {
	error
}

func (e *coreApplyVersionConflictError) Unwrap() error { return e.error }

type coreApplyConfigRejectedError struct {
	error
}

func (e *coreApplyConfigRejectedError) Unwrap() error { return e.error }

// storageReadError marks errors produced by a storage read, while Error()
// continues to forward the original text for existing callers.
type storageReadError struct {
	error
}

func (e *storageReadError) Unwrap() error { return e.error }

// coreApplyStorageReadFailure is the fixed, safe registration error returned
// for storage read failures; Unwrap keeps the underlying cause inspectable.
type coreApplyStorageReadFailure struct {
	error
}

func (e *coreApplyStorageReadFailure) Error() string { return "core apply database read failed" }
func (e *coreApplyStorageReadFailure) Unwrap() error { return e.error }

// storageOperationError marks a state lock/write SQL failure while forwarding
// its original text to non-registration callers.
type storageOperationError struct {
	error
}

func (e *storageOperationError) Unwrap() error { return e.error }

// coreApplyStorageOperationFailure is the neutral fixed-safe registration
// error for state lock/write SQL failures.
type coreApplyStorageOperationFailure struct {
	error
}

func (e *coreApplyStorageOperationFailure) Error() string {
	return "core apply database operation failed"
}
func (e *coreApplyStorageOperationFailure) Unwrap() error { return e.error }

func newCoreApplyVersionConflictError(expected, current uint64) error {
	return &coreApplyVersionConflictError{error: common.NewErrorf("core apply version conflict: expected %d, current %d", expected, current)}
}

func newCoreApplyConfigRejectedError(message string) error {
	return &coreApplyConfigRejectedError{error: common.NewError(message)}
}

func newCoreApplyConfigRejectedErrorf(format string, args ...interface{}) error {
	return &coreApplyConfigRejectedError{error: common.NewErrorf(format, args...)}
}

func newStorageReadError(err error) error {
	return &storageReadError{error: err}
}

func newCoreApplyStorageReadFailure(err error) error {
	return &coreApplyStorageReadFailure{error: err}
}

func newStorageOperationError(err error) error {
	return &storageOperationError{error: err}
}

func newCoreApplyStorageOperationFailure(err error) error {
	return &coreApplyStorageOperationFailure{error: err}
}

func coreApplyStorageFailureOf(err error) error {
	var readErr *storageReadError
	if errors.As(err, &readErr) {
		return newCoreApplyStorageReadFailure(err)
	}
	var opErr *storageOperationError
	if errors.As(err, &opErr) {
		return newCoreApplyStorageOperationFailure(err)
	}
	return nil
}

// RegisterCoreApplyTx registers the post-commit core apply for changes already
// written in tx. It must be the last database operation before tx.Commit so
// the locked version row (or SQLite's writer lock) orders versions by commit.
// The caller must not publish the handle when Commit fails.
func RegisterCoreApplyTx(tx *gorm.DB, req CoreApplyRequest) (CoreApplyHandle, error) {
	if tx == nil {
		return CoreApplyHandle{}, common.NewError("core apply registration requires a transaction")
	}
	normalized := normalizeCoreApplyRequest(req)
	// Every entry point validates the resulting config inside the same
	// transaction before committing, not only ConfigService.Save.
	if err := preValidateCoreApplyTx(tx, normalized); err != nil {
		return CoreApplyHandle{}, err
	}
	state, err := loadCoreApplyStateTx(tx, true)
	if err != nil {
		if storageFailure := coreApplyStorageFailureOf(err); storageFailure != nil {
			return CoreApplyHandle{}, storageFailure
		}
		return CoreApplyHandle{}, err
	}
	if req.ExpectedVersion != nil && *req.ExpectedVersion != state.Version {
		return CoreApplyHandle{}, newCoreApplyVersionConflictError(*req.ExpectedVersion, state.Version)
	}
	if covered, ok := coreApplySnapshotReceiptFor(); ok {
		reconcileCoveredPendingState(&state, covered)
	}
	next := state.Version + 1
	if len(normalized.InboundDeleteTags) > 0 {
		if normalized.InboundDeleteIntentTokens == nil {
			normalized.InboundDeleteIntentTokens = make(map[string]uint64, len(normalized.InboundDeleteTags))
		}
		for _, tag := range normalized.InboundDeleteTags {
			if normalized.InboundDeleteIntentTokens[tag] == 0 {
				normalized.InboundDeleteIntentTokens[tag] = next
			}
		}
	}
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
		if storageFailure := coreApplyStorageFailureOf(err); storageFailure != nil {
			return CoreApplyHandle{}, storageFailure
		}
		return CoreApplyHandle{}, err
	}
	resetCoreApplyPrepareFailures()
	return handle, nil
}

// RunCoreApplyTxWithRequest runs fn in one transaction, lets fn compute the
// core-visible request from the actual affected rows (for example dynamic
// inbound ids found inside the same transaction), registers it and commits.
// This is the narrow entry for 03 client resources/batches and 06 expiry/reset.
func RunCoreApplyTxWithRequest(fn func(tx *gorm.DB) (CoreApplyRequest, error)) (CoreApplyHandle, error) {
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
	var req CoreApplyRequest
	if fn != nil {
		var err error
		req, err = fn(tx)
		if err != nil {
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

// RunCoreApplyTx is the static-request form of RunCoreApplyTxWithRequest.
func RunCoreApplyTx(req CoreApplyRequest, fn func(tx *gorm.DB) error) (CoreApplyHandle, error) {
	return RunCoreApplyTxWithRequest(func(tx *gorm.DB) (CoreApplyRequest, error) {
		if fn != nil {
			if err := fn(tx); err != nil {
				return CoreApplyRequest{}, err
			}
		}
		return req, nil
	})
}

// PublishCoreApply applies committed pending work in version order. Call it
// only after the registering transaction committed. An apply failure never
// rolls back the committed business data; it is recorded and queryable.
func PublishCoreApply(handle CoreApplyHandle) CoreApplyResult {
	if handle.Version == 0 {
		return CoreApplyResult{State: "unknown"}
	}
	if err := trafficCycleStartBlockedError(); err != nil {
		logger.Warning("core apply blocked: ", coreApplyErrorSummary(err))
		return CoreApplyResultOf(handle.Version)
	}
	if err := applyPendingCore(); err != nil {
		logger.Warning("core apply failed: ", coreApplyErrorSummary(err))
	}
	return CoreApplyResultOf(handle.Version)
}

// CoreApplyResultOf reports the state of a registered version.
func coreApplyResultFromState(state coreApplyState, version uint64) CoreApplyResult {
	if version == 0 {
		return CoreApplyResult{State: "unknown"}
	}
	result := CoreApplyResult{Version: version, AppliedVersion: state.Applied, Pending: len(state.Pending)}
	found := false
	isPending := false
	for _, task := range state.Pending {
		if task.Version == version {
			result.Attempts = task.Attempts
			result.Error = task.LastError
			if task.LastError != "" || task.Attempts > 0 || task.Attempts >= maxCoreApplyTries {
				result.State = "failed"
			} else {
				result.State = "pending"
			}
			found = true
			isPending = true
			break
		}
	}
	if !found {
		for i := len(state.Outcomes) - 1; i >= 0; i-- {
			if state.Outcomes[i].Version == version {
				result.State = state.Outcomes[i].State
				result.Attempts = state.Outcomes[i].Attempts
				result.Error = state.Outcomes[i].Error
				if result.State == "pending" && version <= state.Applied {
					result.State = "applied"
					result.Error = ""
				}
				found = true
				break
			}
		}
	}
	if !found {
		if version <= state.Applied {
			result.State = "applied"
		} else {
			result.State = "unknown"
		}
	}
	if isPending {
		if attempts, msg, ok := coreApplyMemFailureOf(version); ok {
			result.State = "failed"
			if attempts > result.Attempts {
				result.Attempts = attempts
			}
			if result.Error == "" {
				result.Error = msg
			}
		}
	}
	return result
}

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
		return CoreApplyResult{Version: version, State: "unknown", Error: "core apply state unreadable"}
	}
	return coreApplyResultFromState(state, version)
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
	if err := trafficCycleStartBlockedError(); err != nil {
		return CoreApplyResult{}, err
	}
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
			clearCoreApplyMemFailureVersion(state.Pending[i].Version)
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
	resetCoreApplyPrepareFailures()
	if err := applyPendingCore(); err != nil {
		summary := coreApplyErrorSummary(err)
		logger.Warning("core apply retry failed: ", summary)
		return CoreApplyResultOf(retryVersion), errors.New(summary)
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
		return "", newStorageReadError(err)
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

func chunkUintIDs(ids []uint) [][]uint {
	if len(ids) == 0 {
		return nil
	}
	chunks := make([][]uint, 0, (len(ids)+coreApplyQueryChunk-1)/coreApplyQueryChunk)
	for start := 0; start < len(ids); start += coreApplyQueryChunk {
		end := start + coreApplyQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunks = append(chunks, ids[start:end])
	}
	return chunks
}

func loadInboundsByIDsTx(tx *gorm.DB, ids []uint) ([]*model.Inbound, error) {
	ids = normalizeUintList(ids)
	rows := make([]*model.Inbound, 0, len(ids))
	for _, chunk := range chunkUintIDs(ids) {
		var batch []*model.Inbound
		if err := tx.Model(model.Inbound{}).Preload("Tls").Where("id in ?", chunk).Find(&batch).Error; err != nil {
			return nil, err
		}
		rows = append(rows, batch...)
	}
	return rows, nil
}

func loadOutboundsByIDsTx(tx *gorm.DB, ids []uint) ([]*model.Outbound, error) {
	ids = normalizeUintList(ids)
	rows := make([]*model.Outbound, 0, len(ids))
	for _, chunk := range chunkUintIDs(ids) {
		var batch []*model.Outbound
		if err := tx.Where("id in ?", chunk).Find(&batch).Error; err != nil {
			return nil, err
		}
		rows = append(rows, batch...)
	}
	return rows, nil
}

func loadEndpointsByIDsTx(tx *gorm.DB, ids []uint) ([]*model.Endpoint, error) {
	ids = normalizeUintList(ids)
	rows := make([]*model.Endpoint, 0, len(ids))
	for _, chunk := range chunkUintIDs(ids) {
		var batch []*model.Endpoint
		if err := tx.Where("id in ?", chunk).Find(&batch).Error; err != nil {
			return nil, err
		}
		rows = append(rows, batch...)
	}
	return rows, nil
}

func loadServicesByIDsTx(tx *gorm.DB, ids []uint) ([]*model.Service, error) {
	ids = normalizeUintList(ids)
	rows := make([]*model.Service, 0, len(ids))
	for _, chunk := range chunkUintIDs(ids) {
		var batch []*model.Service
		if err := tx.Model(model.Service{}).Preload("Tls").Where("id in ?", chunk).Find(&batch).Error; err != nil {
			return nil, err
		}
		rows = append(rows, batch...)
	}
	return rows, nil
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
	ID              uint
	Tag             string
	Enabled         bool
	Config          []byte
	KeepNames       map[string]struct{}
	Upsert          bool
	Restart         bool
	NeedsUsers      bool
	ProxyAuthOwners []core.ProxyAuthOwner
	VLESSOrigins    []core.VLESSUsageOrigin
	InboundUsage    usageorigin.Rendered
}

func (item preparedInbound) addToCore() error {
	return corePtr.AddInboundWithArtifact(item.Config, item.ProxyAuthOwners, item.VLESSOrigins, item.InboundUsage)
}

type preparedResource struct {
	ID      uint
	Tag     string
	Config  []byte
	Restart bool
}

type corePreparedApply struct {
	State                coreApplyState
	Request              CoreApplyRequest
	DeleteInboundTags    map[string]bool
	DeleteIntentVersions map[string]uint64
	UpsertEntityIDByTag  map[string]uint
	Identities           map[string]uint64
	ProxyAuthOwners      map[string][]core.ProxyAuthOwner
	VLESSOrigins         map[string][]core.VLESSUsageOrigin
	InboundUsage         []usageorigin.Rendered
	Inbounds             []preparedInbound
	Outbounds            []preparedResource
	Endpoints            []preparedResource
	Services             []preparedResource
	FullConfig           []byte
	ManagedRoutes        map[string]string
	Limits               map[string]int
	Rates                map[string]core.UserRate
	IPLimits             map[string]int
	IPv4Prefix           int
	IPv6Prefix           int
	DryRun               bool
	Policies             map[uint16]core.ProxyProtocolConfig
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
		pruneCoreApplyReplacementReceipts(nil)
		return prepared, nil
	}
	if coreApplySnapshotCoversPending(state.Pending) {
		return prepared, nil
	}
	if coreApplyPendingCapped(state.Pending) {
		return prepared, nil
	}
	snapshotCovered := uint64(0)
	if covered, ok := coreApplySnapshotReceiptFor(); ok {
		snapshotCovered = covered
	}
	uncoveredTasks := filterUncoveredPendingTasks(expandPendingTasksForApply(state.Pending), snapshotCovered)
	prepared.Request = unionPendingRequest(uncoveredTasks)
	deleteTags := make(map[string]bool)
	deleteVersions := make(map[string]uint64)
	for _, task := range uncoveredTasks {
		taskReq := normalizePendingTaskRequest(task)
		for _, tag := range taskReq.InboundDeleteTags {
			deleteTags[tag] = true
			if token := taskReq.InboundDeleteIntentTokens[tag]; token > deleteVersions[tag] {
				deleteVersions[tag] = token
			}
		}
	}
	pruneCoreApplyReplacementReceipts(deleteTags)
	prepared.DeleteInboundTags = deleteTags
	prepared.DeleteIntentVersions = deleteVersions
	req := prepared.Request
	// Only identity-affecting work loads the complete name->id snapshot.
	if req.IdentityChanged || req.ReloadConfig {
		prepared.Identities, err = loadClientIdentitiesTx(tx)
		if err != nil {
			return prepared, err
		}
	}
	if req.ManagedRoutes || req.ReloadConfig {
		rows, err := loadBindingRules(tx)
		if err != nil {
			return prepared, err
		}
		prepared.ManagedRoutes = make(map[string]string, len(rows))
		for _, row := range rows {
			prepared.ManagedRoutes[row.ClientName] = row.OutboundTag
		}
	}
	if req.ReloadConfig {
		prepared.ProxyAuthOwners = make(map[string][]core.ProxyAuthOwner)
		prepared.VLESSOrigins = make(map[string][]core.VLESSUsageOrigin)
		raw, err := (&ConfigService{}).getCoreConfigFromDB(tx, "", prepared.ProxyAuthOwners, prepared.VLESSOrigins, &prepared.InboundUsage)
		if err != nil {
			return prepared, err
		}
		prepared.FullConfig = append([]byte(nil), (*raw)...)
		prepared.Limits, err = (&ClientService{}).GetMaxConnsMap(tx)
		if err != nil {
			return prepared, err
		}
		prepared.Rates, err = SyncEffectiveUserRates(tx)
		if err != nil {
			return prepared, err
		}
		prepared.IPLimits, err = (&ClientService{}).GetIPLimitMap(tx)
		if err != nil {
			return prepared, err
		}
		prepared.IPv4Prefix, prepared.IPv6Prefix, prepared.DryRun = loadIPOptionsTx(tx)
		prepared.Policies, err = (&InboundService{}).GetProxyProtocolPolicies(tx)
		if err != nil {
			return prepared, err
		}
	}
	// Inbounds: structural upserts, restarts and user updates, each rendered
	// from this same committed snapshot and deduplicated by inbound id. These
	// are prepared even for ReloadConfig so a failed reload can still revoke
	// users in the same pending round.
	inboundIDs := normalizeUintList(append(append(append([]uint{}, req.InboundIDs...), req.InboundUpsertIDs...), req.RestartInboundIDs...))
	if len(inboundIDs) > 0 {
		rows, err := loadInboundsByIDsTx(tx, inboundIDs)
		if err != nil {
			return prepared, err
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
			item.NeedsUsers = userSet[id]
			if row.Enable {
				sources := inboundUserSources{proxy: &item.ProxyAuthOwners, vless: &item.VLESSOrigins}
				rendered, err := (&InboundService{}).renderInboundArtifact(tx, row, sources, &item.InboundUsage)
				if err != nil {
					return prepared, err
				}
				item.Config = rendered
				keep, err := (&InboundService{}).enabledClientNames(tx, row.Id)
				if err != nil {
					return prepared, err
				}
				item.KeepNames = keep
			}
			prepared.Inbounds = append(prepared.Inbounds, item)
		}
	}
	if len(prepared.Inbounds) > 0 {
		prepared.UpsertEntityIDByTag = make(map[string]uint)
		for _, item := range prepared.Inbounds {
			if item.Upsert && item.Enabled {
				prepared.UpsertEntityIDByTag[item.Tag] = item.ID
			}
		}
	}
	if !req.ReloadConfig {
		if len(req.OutboundUpsertIDs) > 0 {
			rows, err := loadOutboundsByIDsTx(tx, req.OutboundUpsertIDs)
			if err != nil {
				return prepared, err
			}
			for _, row := range rows {
				encoded, err := row.MarshalJSON()
				if err != nil {
					return prepared, err
				}
				prepared.Outbounds = append(prepared.Outbounds, preparedResource{ID: row.Id, Tag: row.Tag, Config: encoded})
			}
		}
		if len(req.EndpointUpsertIDs) > 0 {
			rows, err := loadEndpointsByIDsTx(tx, req.EndpointUpsertIDs)
			if err != nil {
				return prepared, err
			}
			for _, row := range rows {
				encoded, err := row.MarshalJSON()
				if err != nil {
					return prepared, err
				}
				prepared.Endpoints = append(prepared.Endpoints, preparedResource{ID: row.Id, Tag: row.Tag, Config: encoded})
			}
		}
		serviceIDs := normalizeUintList(append(append([]uint{}, req.ServiceUpsertIDs...), req.RestartServiceIDs...))
		if len(serviceIDs) > 0 {
			rows, err := loadServicesByIDsTx(tx, serviceIDs)
			if err != nil {
				return prepared, err
			}
			upsertSet := toUintSet(req.ServiceUpsertIDs)
			restartSet := toUintSet(req.RestartServiceIDs)
			for _, row := range rows {
				if !upsertSet[row.Id] && !restartSet[row.Id] {
					continue
				}
				encoded, err := row.MarshalJSON()
				if err != nil {
					return prepared, err
				}
				prepared.Services = append(prepared.Services, preparedResource{ID: row.Id, Tag: row.Tag, Config: encoded, Restart: restartSet[row.Id]})
			}
		}
		if req.SyncLimits {
			prepared.Limits, err = (&ClientService{}).GetMaxConnsMap(tx)
			if err != nil {
				return prepared, err
			}
			prepared.Rates, err = SyncEffectiveUserRates(tx)
			if err != nil {
				return prepared, err
			}
			prepared.IPLimits, err = (&ClientService{}).GetIPLimitMap(tx)
			if err != nil {
				return prepared, err
			}
			prepared.IPv4Prefix, prepared.IPv6Prefix, prepared.DryRun = loadIPOptionsTx(tx)
		}
		if req.SyncProxyPolicies || len(req.InboundUpsertIDs) > 0 || len(req.InboundRemovals) > 0 {
			prepared.Policies, err = (&InboundService{}).GetProxyProtocolPolicies(tx)
			if err != nil {
				return prepared, err
			}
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
	if req.ReloadConfig {
		raw, err := (&ConfigService{}).getConfigFromDB(tx, "", nil, nil, nil)
		if err != nil {
			if storageFailure := coreApplyStorageFailureOf(err); storageFailure != nil {
				return storageFailure
			}
			return newCoreApplyConfigRejectedError("configuration rejected: invalid core config")
		}
		if err := vc.ValidateConfig(*raw); err != nil {
			return newCoreApplyConfigRejectedError("configuration rejected: invalid core config")
		}
		// Full config validation already covers inbounds/outbounds/endpoints/
		// services; do not query/render them a second time.
		return nil
	}
	inboundIDs := normalizeUintList(append(append(append([]uint{}, req.InboundIDs...), req.InboundUpsertIDs...), req.RestartInboundIDs...))
	if len(inboundIDs) > 0 {
		rows, err := loadInboundsByIDsTx(tx, inboundIDs)
		if err != nil {
			return newCoreApplyStorageReadFailure(err)
		}
		for _, row := range rows {
			if !row.Enable {
				continue
			}
			config, err := (&InboundService{}).renderInboundConfig(tx, row, nil)
			if err != nil {
				if storageFailure := coreApplyStorageFailureOf(err); storageFailure != nil {
					return storageFailure
				}
				return newCoreApplyConfigRejectedErrorf("invalid inbound %q: configuration rejected", row.Tag)
			}
			if err := vc.ValidateInboundConfig(config); err != nil {
				return newCoreApplyConfigRejectedErrorf("invalid inbound %q: configuration rejected", row.Tag)
			}
		}
	}
	if len(req.OutboundUpsertIDs) > 0 {
		rows, err := loadOutboundsByIDsTx(tx, req.OutboundUpsertIDs)
		if err != nil {
			return newCoreApplyStorageReadFailure(err)
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return err
			}
			if err := vc.ValidateOutbound(encoded); err != nil {
				return newCoreApplyConfigRejectedErrorf("invalid outbound %q: configuration rejected", row.Tag)
			}
		}
	}
	if len(req.EndpointUpsertIDs) > 0 {
		rows, err := loadEndpointsByIDsTx(tx, req.EndpointUpsertIDs)
		if err != nil {
			return newCoreApplyStorageReadFailure(err)
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return err
			}
			if err := vc.ValidateEndpointConfig(encoded); err != nil {
				return newCoreApplyConfigRejectedErrorf("invalid endpoint %q: configuration rejected", row.Tag)
			}
		}
	}
	serviceIDs := normalizeUintList(append(append([]uint{}, req.ServiceUpsertIDs...), req.RestartServiceIDs...))
	if len(serviceIDs) > 0 {
		rows, err := loadServicesByIDsTx(tx, serviceIDs)
		if err != nil {
			return newCoreApplyStorageReadFailure(err)
		}
		for _, row := range rows {
			encoded, err := row.MarshalJSON()
			if err != nil {
				return err
			}
			if err := vc.ValidateServiceConfig(encoded); err != nil {
				return newCoreApplyConfigRejectedErrorf("invalid service %q: configuration rejected", row.Tag)
			}
		}
	}
	return nil
}

type coreApplyMemFailure struct {
	Attempts int
	Error    string
}

var (
	coreApplyMemMu       sync.Mutex
	coreApplyMemFailures = make(map[uint64]coreApplyMemFailure)
)

func coreApplyErrorSummary(err error) string {
	if err == nil {
		return ""
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "revoke") || strings.Contains(text, "auth generation") || strings.Contains(text, "auth-gen"):
		return "inbound auth revoke failed"
	case strings.Contains(text, "inbound"):
		return "inbound apply failed"
	case strings.Contains(text, "outbound"):
		return "outbound apply failed"
	case strings.Contains(text, "endpoint"):
		return "endpoint apply failed"
	case strings.Contains(text, "service"):
		return "service apply failed"
	case strings.Contains(text, "reload") || strings.Contains(text, "config") || strings.Contains(text, "unmarshal"):
		return "config apply failed"
	case strings.Contains(text, "limit") || strings.Contains(text, "rate"):
		return "limit apply failed"
	case strings.Contains(text, "state") || strings.Contains(text, "duplicate"):
		return "core apply state error"
	default:
		return "core apply failed"
	}
}

func coreApplyMemFailureOf(version uint64) (int, string, bool) {
	coreApplyMemMu.Lock()
	defer coreApplyMemMu.Unlock()
	f, ok := coreApplyMemFailures[version]
	return f.Attempts, f.Error, ok
}

func rememberCoreApplyFailure(tasks []coreApplyTask, version uint64, summary string) {
	coreApplyMemMu.Lock()
	defer coreApplyMemMu.Unlock()
	for _, task := range tasks {
		if task.Version > version {
			continue
		}
		attempts := task.Attempts
		if current, ok := coreApplyMemFailures[task.Version]; ok && current.Attempts > attempts {
			attempts = current.Attempts
		}
		if attempts < maxCoreApplyTries {
			attempts++
		}
		coreApplyMemFailures[task.Version] = coreApplyMemFailure{Attempts: attempts, Error: summary}
	}
}

func pruneCoreApplyMemFailures(pending []coreApplyTask) {
	valid := make(map[uint64]struct{}, len(pending))
	for _, task := range pending {
		valid[task.Version] = struct{}{}
	}
	coreApplyMemMu.Lock()
	defer coreApplyMemMu.Unlock()
	for version := range coreApplyMemFailures {
		if _, ok := valid[version]; !ok {
			delete(coreApplyMemFailures, version)
		}
	}
}

func clearCoreApplyMemFailures(upTo uint64) {
	coreApplyMemMu.Lock()
	defer coreApplyMemMu.Unlock()
	for version := range coreApplyMemFailures {
		if version <= upTo {
			delete(coreApplyMemFailures, version)
		}
	}
}

func clearCoreApplyMemFailureVersion(version uint64) {
	coreApplyMemMu.Lock()
	defer coreApplyMemMu.Unlock()
	delete(coreApplyMemFailures, version)
}

var (
	coreApplyPrepareMu       sync.Mutex
	coreApplyPrepareFailures int
)

func coreApplyPrepareFailureCapped() bool {
	coreApplyPrepareMu.Lock()
	defer coreApplyPrepareMu.Unlock()
	return coreApplyPrepareFailures >= maxCoreApplyTries
}

func rememberCoreApplyPrepareFailure() int {
	coreApplyPrepareMu.Lock()
	defer coreApplyPrepareMu.Unlock()
	coreApplyPrepareFailures++
	return coreApplyPrepareFailures
}

func resetCoreApplyPrepareFailures() {
	coreApplyPrepareMu.Lock()
	coreApplyPrepareFailures = 0
	coreApplyPrepareMu.Unlock()
}

func coreApplyPendingCapped(tasks []coreApplyTask) bool {
	if len(tasks) == 0 {
		return false
	}
	for _, task := range tasks {
		attempts := task.Attempts
		if memAttempts, _, ok := coreApplyMemFailureOf(task.Version); ok && memAttempts > attempts {
			attempts = memAttempts
		}
		if attempts < maxCoreApplyTries {
			return false
		}
	}
	return true
}

func coreApplyFault(version uint64, kind string, target string) error {
	if coreApplyApplyHook == nil {
		return nil
	}
	return coreApplyApplyHook(version, kind, target)
}

func applyPendingCore() error {
	if err := trafficCycleStartBlockedError(); err != nil {
		return err
	}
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

type coreApplyReplacementReceipt struct {
	EntityID uint
	Version  uint64
}

var (
	coreApplyReceiptMu              sync.Mutex
	coreApplyReceiptBox             weak.Pointer[core.Box]
	coreApplyReceiptSnapshotVersion uint64
	coreApplyReceiptReplacements    map[string]coreApplyReplacementReceipt
)

func currentCoreApplyReceiptBox() *core.Box {
	if corePtr == nil || !corePtr.IsRunning() {
		return nil
	}
	return corePtr.GetInstance()
}

func ensureCoreApplyReceiptBoxLocked(box *core.Box) {
	if coreApplyReceiptBox.Value() != box {
		// Weak reference: the global receipt state never keeps a stopped Box
		// (and its tracker/router/user tables) alive.
		coreApplyReceiptBox = weak.Make(box)
		coreApplyReceiptSnapshotVersion = 0
		coreApplyReceiptReplacements = make(map[string]coreApplyReplacementReceipt)
	}
}

func clearCoreApplyReceipts() {
	coreApplyReceiptMu.Lock()
	defer coreApplyReceiptMu.Unlock()
	coreApplyReceiptBox = weak.Pointer[core.Box]{}
	coreApplyReceiptSnapshotVersion = 0
	coreApplyReceiptReplacements = nil
}

// pruneCoreApplyReplacementReceipts drops receipts only for tags that no
// longer have any pending delete intent. Useful receipts for tags still in
// pending tasks are never evicted, and the map remains bounded by the current
// pending delete-intent tags (reset on Box change / snapshot receipt).
func pruneCoreApplyReplacementReceipts(needed map[string]bool) {
	box := currentCoreApplyReceiptBox()
	if box == nil {
		return
	}
	coreApplyReceiptMu.Lock()
	defer coreApplyReceiptMu.Unlock()
	if coreApplyReceiptBox.Value() != box {
		return
	}
	for tag := range coreApplyReceiptReplacements {
		if !needed[tag] {
			delete(coreApplyReceiptReplacements, tag)
		}
	}
}

// recordCoreApplyReplacementReceipt remembers a bounded, box-scoped
// completion credential for a fresh replacement entity installed for an
// explicit delete intent. It is reset when the running Box changes and cleared
// when a full snapshot receipt is recorded, so it cannot accumulate across
// restarts or global apply rounds.
func recordCoreApplyReplacementReceipt(tag string, entityID uint, version uint64) {
	box := currentCoreApplyReceiptBox()
	if box == nil || tag == "" || entityID == 0 || version == 0 {
		return
	}
	coreApplyReceiptMu.Lock()
	defer coreApplyReceiptMu.Unlock()
	ensureCoreApplyReceiptBoxLocked(box)
	if coreApplyReceiptReplacements == nil {
		coreApplyReceiptReplacements = make(map[string]coreApplyReplacementReceipt)
	}
	coreApplyReceiptReplacements[tag] = coreApplyReplacementReceipt{EntityID: entityID, Version: version}
}

func coreApplyReplacementReceiptFor(tag string) (coreApplyReplacementReceipt, bool) {
	box := currentCoreApplyReceiptBox()
	if box == nil || tag == "" {
		return coreApplyReplacementReceipt{}, false
	}
	coreApplyReceiptMu.Lock()
	defer coreApplyReceiptMu.Unlock()
	if coreApplyReceiptBox.Value() != box {
		return coreApplyReplacementReceipt{}, false
	}
	receipt, ok := coreApplyReceiptReplacements[tag]
	return receipt, ok
}

// recordCoreApplySnapshotReceipt records that the current Box has fully
// applied the committed snapshot at version (successful full Start/Restart or a
// complete applyPreparedLocked round). It supersedes per-tag receipts.
func recordCoreApplySnapshotReceipt(version uint64) {
	box := currentCoreApplyReceiptBox()
	if box == nil || version == 0 {
		return
	}
	coreApplyReceiptMu.Lock()
	defer coreApplyReceiptMu.Unlock()
	ensureCoreApplyReceiptBoxLocked(box)
	if version > coreApplyReceiptSnapshotVersion {
		coreApplyReceiptSnapshotVersion = version
	}
	coreApplyReceiptReplacements = make(map[string]coreApplyReplacementReceipt)
}

func coreApplySnapshotReceiptFor() (uint64, bool) {
	box := currentCoreApplyReceiptBox()
	if box == nil {
		return 0, false
	}
	coreApplyReceiptMu.Lock()
	defer coreApplyReceiptMu.Unlock()
	if coreApplyReceiptBox.Value() != box || coreApplyReceiptSnapshotVersion == 0 {
		return 0, false
	}
	return coreApplyReceiptSnapshotVersion, true
}

func maxPendingTaskVersion(tasks []coreApplyTask) uint64 {
	var max uint64
	for _, task := range tasks {
		if task.Version > max {
			max = task.Version
		}
	}
	return max
}

func filterUncoveredPendingTasks(tasks []coreApplyTask, covered uint64) []coreApplyTask {
	if covered == 0 {
		return tasks
	}
	uncovered := make([]coreApplyTask, 0, len(tasks))
	for _, task := range tasks {
		if task.Version > covered {
			uncovered = append(uncovered, task)
		}
	}
	return uncovered
}

// reconcileCoveredPendingState records tasks proven complete on the current
// Box by a snapshot receipt, without touching any task newer than the receipt.
// Callers must already be writing the state in a committed transaction.
func reconcileCoveredPendingState(state *coreApplyState, covered uint64) bool {
	if state == nil || covered == 0 {
		return false
	}
	remaining := make([]coreApplyTask, 0, len(state.Pending))
	changed := false
	for _, task := range state.Pending {
		if task.Version <= covered {
			setCoreApplyOutcome(state, task.Version, "applied", task.Attempts, "")
			changed = true
			continue
		}
		if len(task.Parts) > 0 {
			kept := make([]coreApplyTaskPart, 0, len(task.Parts))
			for _, part := range task.Parts {
				if part.Version > covered {
					kept = append(kept, part)
				}
			}
			if len(kept) == 0 {
				setCoreApplyOutcome(state, task.Version, "applied", task.Attempts, "")
				changed = true
				continue
			}
			if len(kept) != len(task.Parts) {
				task.Parts = kept
				task.Req = unionPendingRequest(expandPendingTasksForApply([]coreApplyTask{{Version: task.Version, Parts: kept}}))
				changed = true
			}
		}
		remaining = append(remaining, task)
	}
	if !changed {
		return false
	}
	state.Pending = remaining
	if len(state.Pending) == 0 {
		if state.Version > state.Applied {
			state.Applied = state.Version
		}
		return true
	}
	if covered > state.Applied && covered <= state.Version {
		state.Applied = covered
	}
	return true
}

func coreApplySnapshotCoversPending(tasks []coreApplyTask) bool {
	snapshotVersion, ok := coreApplySnapshotReceiptFor()
	if !ok {
		return false
	}
	maxVersion := maxPendingTaskVersion(tasks)
	return maxVersion > 0 && maxVersion <= snapshotVersion
}

// effectiveDeleteInboundTags drops delete intents already satisfied by a
// box-scoped replacement receipt (the matching fresh entity is running) or by
// a full snapshot receipt. Newer pending delete intents or a different target
// entity keep the destructive delete behavior.
func effectiveDeleteInboundTags(prepared *corePreparedApply) map[string]bool {
	effective := make(map[string]bool)
	snapshotVersion, snapshotOK := coreApplySnapshotReceiptFor()
	for tag := range prepared.DeleteInboundTags {
		maxIntent := prepared.DeleteIntentVersions[tag]
		covered := false
		if snapshotOK && maxIntent > 0 && maxIntent <= snapshotVersion {
			covered = true
		}
		if !covered && maxIntent > 0 {
			if receipt, ok := coreApplyReplacementReceiptFor(tag); ok && maxIntent <= receipt.Version {
				if entityID, ok := prepared.UpsertEntityIDByTag[tag]; ok && entityID == receipt.EntityID {
					covered = true
				}
			}
		}
		if !covered {
			effective[tag] = true
		}
	}
	return effective
}

func coreApplyVersionConfirmedApplied(state coreApplyState, version uint64) bool {
	for _, task := range state.Pending {
		if task.Version <= version {
			return false
		}
	}
	if state.Applied >= version {
		return true
	}
	for i := len(state.Outcomes) - 1; i >= 0; i-- {
		if state.Outcomes[i].Version == version {
			return state.Outcomes[i].State == "applied" || state.Outcomes[i].State == "noop"
		}
	}
	return false
}

func markCoreApplyAppliedObserved(version uint64) error {
	if err := markCoreApplyApplied(version); err != nil {
		summary := "core apply state write failed"
		// A mark transaction may have committed while its acknowledgement was
		// lost. Reconcile against the actual committed state before writing a
		// failure: never overwrite already-applied tasks or newer pending ones.
		if db := database.GetDB(); db != nil {
			if state, loadErr := loadCoreApplyStateTx(db, false); loadErr == nil {
				if coreApplyVersionConfirmedApplied(state, version) {
					logger.Warning("core apply state write returned an error after commit; reconciled applied version ", version)
					clearCoreApplyMemFailures(version)
					return nil
				}
			}
		}
		var pending []coreApplyTask
		if db := database.GetDB(); db != nil {
			if state, loadErr := loadCoreApplyStateTx(db, false); loadErr == nil {
				pending = state.Pending
			}
		}
		rememberCoreApplyFailure(pending, version, summary)
		if recErr := recordCoreApplyFailure(version, summary); recErr != nil {
			logger.Warning("unable to persist core apply failure state: ", coreApplyErrorSummary(recErr))
			return fmt.Errorf("%s; failure state not persisted", summary)
		}
		return errors.New(summary)
	}
	clearCoreApplyMemFailures(version)
	return nil
}

// coreApplyRegistrationFailureError reports a still-visible registration
// failure for pending work that current snapshot receipts already applied.
func coreApplyRegistrationFailureError() error {
	snapshotVersion, ok := coreApplySnapshotReceiptFor()
	if !ok || snapshotVersion == 0 {
		return nil
	}
	db := database.GetDB()
	if db == nil {
		return errors.New("core apply state write failed")
	}
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		return errors.New("core apply state write failed")
	}
	for _, task := range state.Pending {
		if task.Version > snapshotVersion {
			continue
		}
		if task.LastError == "" && task.Attempts == 0 {
			if memAttempts, _, ok := coreApplyMemFailureOf(task.Version); !ok || memAttempts == 0 {
				continue
			}
		}
		return errors.New("core apply state write failed")
	}
	return nil
}

func applyPendingCoreLocked() error {
	if err := trafficCycleStartBlockedError(); err != nil {
		return err
	}
	if corePtr == nil {
		return nil
	}
	if inMaintenanceSafe() {
		return nil
	}
	if !corePtr.IsRunning() {
		return nil
	}
	if coreApplyPrepareFailureCapped() {
		return nil
	}
	const maxRounds = 16
	for round := 0; round < maxRounds; round++ {
		prepared, err := loadPreparedCoreApply()
		if err != nil {
			summary := coreApplyErrorSummary(err)
			if prepared != nil && prepared.State.Version > 0 {
				covered := uint64(0)
				if v, ok := coreApplySnapshotReceiptFor(); ok {
					covered = v
				}
				rememberCoreApplyFailure(filterUncoveredPendingTasks(prepared.State.Pending, covered), prepared.State.Version, summary)
				if recErr := recordCoreApplyFailureWithReconcile(prepared.State.Version, summary, true); recErr != nil {
					logger.Warning("unable to persist core apply failure state: ", coreApplyErrorSummary(recErr))
					return fmt.Errorf("%s; failure state not persisted", summary)
				}
				return errors.New(summary)
			}
			attempts := rememberCoreApplyPrepareFailure()
			if attempts >= maxCoreApplyTries {
				logger.Warning("core apply prepare failed repeatedly; automatic retries paused until retry or a new version")
			} else {
				logger.Warning("core apply prepare failed: ", summary)
			}
			return errors.New(summary)
		}
		resetCoreApplyPrepareFailures()
		pruneCoreApplyMemFailures(prepared.State.Pending)
		if len(prepared.State.Pending) == 0 {
			if prepared.State.Applied < prepared.State.Version {
				if err := markCoreApplyNoPending(prepared.State.Version); err != nil {
					return err
				}
			}
			return nil
		}
		if coreApplyPendingCapped(prepared.State.Pending) {
			return nil
		}
		if coreApplySnapshotCoversPending(prepared.State.Pending) {
			return markCoreApplyAppliedObserved(prepared.State.Version)
		}
		maxVersion := prepared.State.Version
		if err := applyPreparedLocked(prepared, maxVersion); err != nil {
			summary := coreApplyErrorSummary(err)
			covered := uint64(0)
			if v, ok := coreApplySnapshotReceiptFor(); ok {
				covered = v
			}
			rememberCoreApplyFailure(filterUncoveredPendingTasks(prepared.State.Pending, covered), maxVersion, summary)
			if recErr := recordCoreApplyFailureWithReconcile(maxVersion, summary, true); recErr != nil {
				logger.Warning("unable to persist core apply failure state: ", coreApplyErrorSummary(recErr))
				return fmt.Errorf("%s; failure state not persisted", summary)
			}
			return errors.New(summary)
		}
		// All pending operations at or below this snapshot succeeded before
		// markCoreApplyApplied; record a box-bound snapshot receipt so a failed
		// state write/retry records the applied version without replaying
		// destructive operations.
		recordCoreApplySnapshotReceipt(maxVersion)
		if err := markCoreApplyAppliedObserved(maxVersion); err != nil {
			return err
		}
		clearCoreApplyMemFailures(maxVersion)
	}
	return nil
}

func inMaintenanceSafe() bool {
	return (&ConfigService{}).inMaintenance()
}

func closeStaleInboundUsers(tag string, keep map[string]struct{}) {
	if corePtr == nil {
		return
	}
	if box := corePtr.GetInstance(); box != nil && box.SessionTracker() != nil {
		box.SessionTracker().CloseByInboundUsers(tag, keep)
	}
	corePtr.CloseInboundUserSessions(tag, keep)
}

// closeRevokedClientSessions permanently revokes routed connections and
// protocol carriers for the listed stable client ids through the narrow
// SessionIndexService batch entry. It only closes sessions/carriers captured
// with a revoked ClientID; same-name new ids, unmanaged sessions and still
// authorized ids are untouched. Name-only protocols (AnyTLS/external) remain a
// documented boundary and are never approximated with a global name kick.
func closeRevokedClientSessions(version uint64, revokedIDs map[uint64]struct{}) error {
	if corePtr == nil || len(revokedIDs) == 0 {
		return nil
	}
	ids := make([]uint64, 0, len(revokedIDs))
	for id := range revokedIDs {
		if id != 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	hookErr := coreApplyFault(version, "revoke_client_sessions", "")
	_, revokeErr := (&SessionIndexService{}).RevokeClientSessions(ids)
	return errors.Join(hookErr, revokeErr)
}

// applyInboundRevocationPhasesLocked applies structural inbound removals,
// upserts/restarts and per-inbound user updates, then revokes the stable ids.
// Compatible VLESS upserts and in-place fallback rebuilds use the core's
// structural auth handover (PrepareInboundRebuild -> RemoveInbound ->
// AddInbound); explicit restart/delete/disable/old-tag removal/protocol change
// retire the old generations first. Explicit delete followed by creating a new
// entity under the same tag is deferred to a fresh AddInbound after all other
// operations succeed so a retry never mistakes the new entity for the old one.
func applyInboundRevocationPhasesLocked(prepared *corePreparedApply, version uint64, revokedIDs map[uint64]struct{}, deleteTags map[string]bool) ([]error, []preparedInbound) {
	req := prepared.Request
	var errs []error
	enabledTags := make(map[string]bool)
	for _, item := range prepared.Inbounds {
		if item.Enabled && (item.Upsert || item.Restart) && !deleteTags[item.Tag] {
			enabledTags[item.Tag] = true
		}
	}
	removedDeleteTags := make(map[string]bool)
	for _, tag := range req.InboundRemovals {
		if enabledTags[tag] && !deleteTags[tag] {
			continue
		}
		if err := coreApplyFault(version, "inbound_remove", tag); err != nil {
			errs = append(errs, err)
			continue
		}
		// Explicit removal/delete/old-tag removal/protocol change: retire the
		// old generations and close their carriers/sessions before removing.
		if _, err := corePtr.RetireInboundAuthGenerations(tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.RemoveInbound(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			errs = append(errs, err)
			continue
		}
		if box := corePtr.GetInstance(); box != nil && box.SessionTracker() != nil {
			box.SessionTracker().CloseByInbound(tag)
		}
		if deleteTags[tag] {
			removedDeleteTags[tag] = true
		}
	}
	structuralDone := make(map[uint]bool)
	var deferred []preparedInbound
	for _, item := range prepared.Inbounds {
		if !item.Upsert && !item.Restart {
			continue
		}
		if item.Restart {
			if err := coreApplyFault(version, "inbound_restart", item.Tag); err != nil {
				errs = append(errs, err)
				continue
			}
			if _, err := corePtr.RetireInboundAuthGenerations(item.Tag); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := corePtr.RemoveInbound(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
				errs = append(errs, err)
				continue
			}
			if box := corePtr.GetInstance(); box != nil && box.SessionTracker() != nil {
				box.SessionTracker().CloseByInbound(item.Tag)
			}
			if !item.Enabled {
				structuralDone[item.ID] = true
				continue
			}
			if err := coreApplyFault(version, "inbound_add", item.Tag); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := item.addToCore(); err != nil {
				errs = append(errs, err)
				continue
			}
			structuralDone[item.ID] = true
			continue
		}
		// Upsert.
		if deleteTags[item.Tag] {
			if err := coreApplyFault(version, "inbound_upsert", item.Tag); err != nil {
				errs = append(errs, err)
				continue
			}
			if !removedDeleteTags[item.Tag] {
				// The explicit removal failed earlier (already recorded); do
				// not add the replacement over an old entity.
				continue
			}
			if !item.Enabled {
				structuralDone[item.ID] = true
				continue
			}
			// Explicit delete + new entity under the same tag: add fresh after
			// all other operations succeed so retry cannot mis-kill it.
			deferred = append(deferred, item)
			continue
		}
		if err := coreApplyFault(version, "inbound_upsert", item.Tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if !item.Enabled {
			if _, err := corePtr.RetireInboundAuthGenerations(item.Tag); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := corePtr.RemoveInbound(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
				errs = append(errs, err)
				continue
			}
			if box := corePtr.GetInstance(); box != nil && box.SessionTracker() != nil {
				box.SessionTracker().CloseByInbound(item.Tag)
			}
			structuralDone[item.ID] = true
			continue
		}
		// Compatible enabled upsert: plan the auth handover against the old
		// VLESS instance before removing it; unchanged tokens/carriers (bob)
		// survive, changed/removed ones are retired/closed immediately.
		prep, prepErr := corePtr.PrepareInboundRebuild(item.Config)
		if prepErr != nil {
			errs = append(errs, prepErr)
			continue
		}
		if prep.Supported {
			if err := corePtr.RemoveInbound(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
				errs = append(errs, err)
				continue
			}
			if err := coreApplyFault(version, "inbound_add", item.Tag); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := item.addToCore(); err != nil {
				errs = append(errs, err)
				continue
			}
			if item.Upsert {
				closeStaleInboundUsers(item.Tag, item.KeepNames)
			}
			structuralDone[item.ID] = true
			continue
		}
		// Unsupported/non-VLESS target, non-VLESS old instance, or missing old
		// with no pending plan: retire any old VLESS generations (e.g. protocol
		// change old VLESS -> other protocol), then use original fresh rebuild.
		if _, err := corePtr.RetireInboundAuthGenerations(item.Tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.RemoveInbound(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			errs = append(errs, err)
			continue
		}
		if err := coreApplyFault(version, "inbound_add", item.Tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := item.addToCore(); err != nil {
			errs = append(errs, err)
			continue
		}
		if item.Upsert {
			closeStaleInboundUsers(item.Tag, item.KeepNames)
		}
		structuralDone[item.ID] = true
	}
	for _, item := range prepared.Inbounds {
		if !item.NeedsUsers || structuralDone[item.ID] {
			continue
		}
		if deleteTags[item.Tag] && (item.Upsert || item.Restart) {
			// Fresh replacement entity carries the committed snapshot already.
			continue
		}
		if err := applyInboundUsersLocked(prepared, item, version); err != nil {
			errs = append(errs, err)
			continue
		}
	}
	if err := closeRevokedClientSessions(version, revokedIDs); err != nil {
		errs = append(errs, err)
	}
	return errs, deferred
}

// applyDeferredFreshInboundAddsLocked installs replacement inbounds for
// explicit delete+recreate same-tag intents after every other operation in the
// round succeeded. A failure keeps the replacement pending; on retry the old
// entity is already gone and no new entity exists, so retry cannot close a
// newly-created instance.
func applyDeferredFreshInboundAddsLocked(version uint64, deferred []preparedInbound) []error {
	var errs []error
	for _, item := range deferred {
		if err := coreApplyFault(version, "inbound_add", item.Tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := item.addToCore(); err != nil {
			errs = append(errs, err)
			continue
		}
		recordCoreApplyReplacementReceipt(item.Tag, item.ID, version)
	}
	return errs
}

func applyPreparedLocked(prepared *corePreparedApply, version uint64) error {
	if err := trafficCycleStartBlockedError(); err != nil {
		return err
	}
	req := prepared.Request
	deleteTags := effectiveDeleteInboundTags(prepared)
	var errs []error
	revokedIDs := make(map[uint64]struct{})
	for _, id := range req.RevokeClientIDs {
		if id != 0 {
			revokedIDs[id] = struct{}{}
		}
	}
	if req.ManagedRoutes {
		if fault := coreApplyFault(version, "managed_routes", ""); fault != nil {
			return fault
		}
	}
	if req.IdentityChanged && corePtr != nil {
		oldIdentities := corePtr.ClientIdentities()
		newIDs := make(map[uint64]struct{}, len(prepared.Identities))
		for _, id := range prepared.Identities {
			newIDs[id] = struct{}{}
		}
		for _, oldID := range oldIdentities {
			if _, still := newIDs[oldID]; !still && oldID != 0 {
				revokedIDs[oldID] = struct{}{}
			}
		}
		corePtr.SetClientIdentities(prepared.Identities)
	}
	if req.ReloadConfig {
		var restartErr error
		if fault := coreApplyFault(version, "reload_config", ""); fault != nil {
			restartErr = fault
		} else {
			restartErr = restartCoreFromPrepared(prepared)
		}
		if restartErr == nil {
			return nil
		}
		errs = append(errs, restartErr)
		// A failed reload before Stop leaves the old core serving old auth
		// tables; still apply the same-round inbound revocation updates and
		// stable-id closes. If Stop succeeded and Start failed, the core is
		// down (no old credentials served) and fallback is unnecessary.
		if corePtr != nil && corePtr.IsRunning() {
			phaseErrs, _ := applyInboundRevocationPhasesLocked(prepared, version, revokedIDs, deleteTags)
			errs = append(errs, phaseErrs...)
		}
		return errors.Join(errs...)
	}

	upsertedTags := make(map[string]bool, len(prepared.Outbounds))
	for _, item := range prepared.Outbounds {
		upsertedTags[item.Tag] = true
	}
	runtimeUpsertErrs := 0
	for _, item := range prepared.Outbounds {
		if err := coreApplyFault(version, "outbound_upsert", item.Tag); err != nil {
			errs = append(errs, err)
			runtimeUpsertErrs++
			continue
		}
		if err := corePtr.UpsertOutbound(item.Config); err != nil {
			errs = append(errs, err)
			runtimeUpsertErrs++
		}
	}
	if req.ManagedRoutes {
		// Keep disappearing names bound to their old outbound until inbound
		// revocation/user updates finish, then switch to the final snapshot.
		// New and rebound names switch immediately so new connections never
		// fall through to a manual/default route.
		current := corePtr.ManagedRoutes()
		transitional := make(map[string]string, len(prepared.ManagedRoutes)+len(current))
		for name, tag := range prepared.ManagedRoutes {
			transitional[name] = tag
		}
		for name, tag := range current {
			if _, exists := prepared.ManagedRoutes[name]; !exists {
				transitional[name] = tag
			}
		}
		corePtr.SetManagedRoutes(transitional)
	}

	phaseErrs, deferredInbounds := applyInboundRevocationPhasesLocked(prepared, version, revokedIDs, deleteTags)
	errs = append(errs, phaseErrs...)
	if req.ManagedRoutes && len(phaseErrs) == 0 {
		corePtr.SetManagedRoutes(prepared.ManagedRoutes)
	}

	// --- outbounds / endpoints / services: independent operations; one
	// failure is recorded and the rest still reconcile. Obsolete outbounds are
	// removed only after inbound/route switches, and kept when a replacement or
	// inbound phase failed so the old state remains usable.
	for _, tag := range req.OutboundRemovals {
		if upsertedTags[tag] {
			continue
		}
		if runtimeUpsertErrs > 0 || (req.ManagedRoutes && len(phaseErrs) > 0) {
			continue
		}
		if err := coreApplyFault(version, "outbound_remove", tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.RemoveOutbound(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			errs = append(errs, err)
		}
	}
	for _, tag := range req.EndpointRemovals {
		if err := coreApplyFault(version, "endpoint_remove", tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.RemoveEndpoint(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			errs = append(errs, err)
		}
	}
	for _, item := range prepared.Endpoints {
		if err := coreApplyFault(version, "endpoint_upsert", item.Tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.RemoveEndpoint(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.AddEndpoint(item.Config); err != nil {
			errs = append(errs, err)
		}
	}
	for _, tag := range req.ServiceRemovals {
		if err := coreApplyFault(version, "service_remove", tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.RemoveService(tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			errs = append(errs, err)
		}
	}
	for _, item := range prepared.Services {
		kind := "service_upsert"
		if item.Restart {
			kind = "service_restart"
		}
		if err := coreApplyFault(version, kind, item.Tag); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.RemoveService(item.Tag); err != nil && !errors.Is(err, os.ErrInvalid) {
			errs = append(errs, err)
			continue
		}
		if err := corePtr.AddService(item.Config); err != nil {
			errs = append(errs, err)
		}
	}

	if req.SyncLimits {
		if err := applyLimitsFromPrepared(prepared); err != nil {
			errs = append(errs, err)
		}
	}
	if req.SyncProxyPolicies || len(req.InboundUpsertIDs) > 0 || len(req.InboundRemovals) > 0 {
		if err := coreApplyFault(version, "proxy_policies", ""); err != nil {
			errs = append(errs, err)
		} else {
			corePtr.SetProxyProtocolPolicies(prepared.Policies)
		}
	}
	if len(errs) == 0 && len(deferredInbounds) > 0 {
		errs = append(errs, applyDeferredFreshInboundAddsLocked(version, deferredInbounds)...)
	}
	return errors.Join(errs...)
}

func applyInboundUsersLocked(prepared *corePreparedApply, item preparedInbound, version uint64) error {
	if !item.Enabled {
		if _, err := corePtr.RetireInboundAuthGenerations(item.Tag); err != nil {
			return err
		}
		corePtr.CloseInboundUserSessions(item.Tag, nil)
		if removeErr := corePtr.RemoveInbound(item.Tag); removeErr != nil && !errors.Is(removeErr, os.ErrInvalid) {
			return removeErr
		}
		if box := corePtr.GetInstance(); box != nil && box.SessionTracker() != nil {
			box.SessionTracker().CloseByInbound(item.Tag)
		}
		return nil
	}
	var handled bool
	var err error
	if fault := coreApplyFault(version, "inbound_users", item.Tag); fault != nil {
		err = fault
	} else {
		handled, err = corePtr.UpdateInboundUsersWithArtifact(item.Config, item.VLESSOrigins, item.InboundUsage)
	}
	if err == nil && handled {
		// Auth-table switch succeeded; retire invalidation generations and
		// close their carriers/routed sessions before any name-based cleanup.
		// A failure is observable and leaves the pending task failed so a
		// bounded retry calls this again; the protocol keeps its pending stale
		// generations across repeated UpdateUsers so overwrite cannot forget
		// them. Supported=false (protocols not generation-wired, unhit tag) is
		// never treated as a per-generation success and never approximated by
		// name/ClientID kicks.
		if fault := coreApplyFault(version, "revoke_invalid_auth", item.Tag); fault != nil {
			return fault
		}
		revokeResult, revokeErr := corePtr.RevokeInvalidInboundAuth(item.Tag)
		if revokeErr != nil {
			return fmt.Errorf("inbound %s auth generation revoke failed: %w", item.Tag, revokeErr)
		}
		if coreApplyRevokeResultHook != nil {
			coreApplyRevokeResultHook(item.Tag, revokeResult)
		}
		closeStaleInboundUsers(item.Tag, item.KeepNames)
		return nil
	}
	// In-place update failed or the protocol has no in-place path. For a
	// compatible VLESS target use the structural auth handover first so old
	// changed credentials/carriers are revoked and unchanged bob carriers
	// survive; Prepare failure (busy/sealed/etc.) must not fall through to a
	// bare RemoveInbound.
	prep, prepErr := corePtr.PrepareInboundRebuild(item.Config)
	if prepErr != nil {
		return prepErr
	}
	if prep.Supported {
		if removeErr := corePtr.RemoveInbound(item.Tag); removeErr != nil && !errors.Is(removeErr, os.ErrInvalid) {
			return removeErr
		}
		if fallbackErr := coreApplyFault(version, "inbound_rebuild_add", item.Tag); fallbackErr != nil {
			return fallbackErr
		}
		if addFault := coreApplyFault(version, "inbound_add", item.Tag); addFault != nil {
			return addFault
		}
		if addErr := item.addToCore(); addErr != nil {
			return fmt.Errorf("inbound %s rebuild failed: %w", item.Tag, addErr)
		}
		closeStaleInboundUsers(item.Tag, item.KeepNames)
		return nil
	}
	// Unsupported/non-VLESS target or non-VLESS old instance/missing old with
	// no pending plan: explicit retire of any old VLESS generations (protocol
	// change/removal), then the original structural fallback. Never treat
	// Supported=false as per-generation success or skip a retire error.
	if _, retireErr := corePtr.RetireInboundAuthGenerations(item.Tag); retireErr != nil {
		return retireErr
	}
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
	if fallbackErr := coreApplyFault(version, "inbound_rebuild_add", item.Tag); fallbackErr != nil {
		return fallbackErr
	}
	if addFault := coreApplyFault(version, "inbound_add", item.Tag); addFault != nil {
		return addFault
	}
	if addErr := item.addToCore(); addErr != nil {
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
	if block := trafficCycleStopBlockedForCurrentCore(); block != nil && block.defaultOwner == nil {
		return trafficCycleStartBlockedError()
	}
	if corePtr == nil {
		return nil
	}
	if err := (&ConfigService{}).stopCoreForDefaultRestartLocked(); err != nil {
		return err
	}
	corePtr.SetClientIdentities(prepared.Identities)
	corePtr.SetUserLimits(prepared.Limits)
	corePtr.SetUserRates(prepared.Rates)
	corePtr.SetUserIPLimits(prepared.IPLimits)
	corePtr.SetIPOptions(prepared.IPv4Prefix, prepared.IPv6Prefix, prepared.DryRun)
	corePtr.SetProxyProtocolPolicies(prepared.Policies)
	if err := corePtr.StartWithRuntimeStateAndArtifacts(prepared.FullConfig, prepared.ProxyAuthOwners, prepared.ManagedRoutes, prepared.VLESSOrigins, prepared.InboundUsage); err != nil {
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
	if coreApplyMarkAppliedHook != nil {
		if hookErr := coreApplyMarkAppliedHook(tx); hookErr != nil {
			tx.Rollback()
			return hookErr
		}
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
	if err := tx.Commit().Error; err != nil {
		return err
	}
	if coreApplyAfterMarkCommitHook != nil {
		if hookErr := coreApplyAfterMarkCommitHook(version); hookErr != nil {
			return hookErr
		}
	}
	clearCoreApplyMemFailures(version)
	return nil
}

func recordCoreApplyFailure(version uint64, summary string) error {
	return recordCoreApplyFailureWithReconcile(version, summary, false)
}

func recordCoreApplyFailureWithReconcile(version uint64, summary string, reconcileCovered bool) error {
	if summary == "" {
		summary = "core apply failed"
	}
	coreCommitMu.Lock()
	defer coreCommitMu.Unlock()
	db := database.GetDB()
	if db == nil {
		return common.NewError("database is not initialized")
	}
	tx := db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	latest, err := loadCoreApplyStateTx(tx, true)
	if err != nil {
		tx.Rollback()
		return err
	}
	if reconcileCovered {
		if covered, ok := coreApplySnapshotReceiptFor(); ok {
			reconcileCoveredPendingState(&latest, covered)
		}
	}
	for i := range latest.Pending {
		if latest.Pending[i].Version <= version {
			if latest.Pending[i].Attempts < maxCoreApplyTries {
				latest.Pending[i].Attempts++
			}
			latest.Pending[i].LastError = summary
			setCoreApplyOutcome(&latest, latest.Pending[i].Version, "failed", latest.Pending[i].Attempts, summary)
		}
	}
	if coreApplyFailureWriteHook != nil {
		if err := coreApplyFailureWriteHook(tx); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := saveCoreApplyStateTx(tx, latest); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit().Error; err != nil {
		return err
	}
	return nil
}

// loadStartSnapshot reads the base config, rendered effective config,
// identities, limits and proxy policies from one committed snapshot. The
// returned version is used to mark committed pending applies as satisfied
// after a successful start/restart.
type coreStartSnapshot struct {
	Version         uint64
	RawConfig       []byte
	ManagedRoutes   map[string]string
	Identities      map[string]uint64
	ProxyAuthOwners map[string][]core.ProxyAuthOwner
	VLESSOrigins    map[string][]core.VLESSUsageOrigin
	InboundUsage    []usageorigin.Rendered
	Limits          map[string]int
	Rates           map[string]core.UserRate
	IPLimits        map[string]int
	IPv4Prefix      int
	IPv6Prefix      int
	DryRun          bool
	Policies        map[uint16]core.ProxyProtocolConfig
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
	owners := make(map[string][]core.ProxyAuthOwner)
	vlessOrigins := make(map[string][]core.VLESSUsageOrigin)
	var usage []usageorigin.Rendered
	raw, err := (&ConfigService{}).getCoreConfigFromDB(tx, baseOverride, owners, vlessOrigins, &usage)
	if err != nil {
		return nil, err
	}
	bindingRows, err := loadBindingRules(tx)
	if err != nil {
		return nil, err
	}
	managedRoutes := make(map[string]string, len(bindingRows))
	for _, row := range bindingRows {
		managedRoutes[row.ClientName] = row.OutboundTag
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
		Version:         state.Version,
		RawConfig:       append([]byte(nil), (*raw)...),
		ManagedRoutes:   managedRoutes,
		Identities:      identities,
		ProxyAuthOwners: owners,
		VLESSOrigins:    vlessOrigins,
		InboundUsage:    usage,
		Limits:          limits,
		Rates:           rates,
		IPLimits:        ipLimits,
		IPv4Prefix:      ipv4,
		IPv6Prefix:      ipv6,
		DryRun:          dry,
		Policies:        policies,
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

// sanitizeAuditData turns a request payload into a minimal, safe audit
// summary. It keeps only an allowlist of non-secret identifiers/fields and
// drops credentials, subscription/link URIs, raw sing-box configs, tokens and
// unknown nested objects; URL-shaped strings are masked and unparsable payloads
// are reduced to length metadata.
func sanitizeAuditData(data json.RawMessage) json.RawMessage {
	if len(data) == 0 {
		return data
	}
	var value interface{}
	if err := json.Unmarshal(data, &value); err != nil {
		summary, _ := json.Marshal(map[string]interface{}{"redacted": true, "bytes": len(data)})
		return summary
	}
	masked := sanitizeAuditValue(value)
	encoded, err := json.Marshal(masked)
	if err != nil {
		summary, _ := json.Marshal(map[string]interface{}{"redacted": true, "bytes": len(data)})
		return summary
	}
	return encoded
}

func isSafeAuditKey(key string) bool {
	switch strings.ToLower(key) {
	case "id", "ids", "name", "names", "tag", "tags", "type", "enable", "group",
		"desc", "remark", "count", "startid", "endid", "idwidth", "prefix",
		"protocol", "address", "port", "server", "serverport", "volume", "expiry",
		"maxconns", "iplimit", "upmbps", "downmbps", "inbounds", "inboundids",
		"inboundtags", "batchid", "action", "dryrun", "valid", "replayed",
		"batchstatus":
		return true
	}
	return false
}

func maskAuditString(value string) string {
	lower := strings.ToLower(strings.TrimSpace(value))
	if strings.Contains(value, "://") || strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "ss://") || strings.HasPrefix(lower, "vless://") || strings.HasPrefix(lower, "vmess://") || strings.HasPrefix(lower, "trojan://") {
		return "***"
	}
	return value
}

func sanitizeAuditValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(typed))
		for key, item := range typed {
			if !isSafeAuditKey(key) {
				continue
			}
			out[key] = sanitizeAuditValue(item)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(typed))
		for i, item := range typed {
			out[i] = sanitizeAuditValue(item)
		}
		return out
	case string:
		return maskAuditString(typed)
	default:
		return value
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
	for _, chunk := range chunkUintIDs(normalizeUintList(ids)) {
		var rows []model.Client
		if err := tx.Where("id in ?", chunk).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.Id] = fingerprintClient(row)
		}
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
