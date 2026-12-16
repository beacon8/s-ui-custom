package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"
	"github.com/alireza0/s-ui/util/rateconv"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ClientApply struct {
	State   string `json:"state"`
	Version string `json:"version,omitempty"`
}

type ClientWriteResult struct {
	ID      uint           `json:"id"`
	Changes map[string]any `json:"changes"`
	Apply   ClientApply    `json:"apply"`
}

// Test seams for lock-order and name coordination regressions.
var clientSingleAfterLoadHook func()
var clientSingleAfterNameCheckHook func()
var clientSingleBeforeRowLockHook func()
var clientActionBeforeRowLockHook func()
var clientSingleBeforeNameLockHook func()

var clientMutableFields = map[string]bool{
	"enable": true, "name": true, "config": true, "inbounds": true, "links": true,
	"volume": true, "expiry": true, "desc": true, "group": true, "remark": true,
	"delayStart": true, "autoReset": true, "resetDays": true, "nextReset": true,
	"maxConns": true, "ipLimit": true, "upMbps": true, "downMbps": true,
	"uuid": true, "dynamicDownEnabled": true, "dynamicDownThresholdMbps": true,
	"dynamicDownTriggerSeconds": true, "dynamicDownLimitMbps": true,
	"dynamicDownLimitSeconds": true, "outboundId": true,
}

// Fields that do not need a running-core update after the database commits.
var clientMetadataFields = map[string]bool{
	"desc": true, "remark": true, "group": true, "links": true,
	"delayStart": true, "autoReset": true, "resetDays": true, "nextReset": true,
}

const clientNameWriteLockKey int64 = 7283940011223344

// LockClientName serializes new-API name validation/writes for PostgreSQL
// with one dedicated transaction-scoped advisory lock (not one per name and
// not a lock on all client writes). Options/no-op on SQLite, whose immediate
// transaction already serializes writers. Callers must take it before name
// validation; lock order is client row lock (when renaming) then this name
// lock, while create paths take it before inserting new rows. Old Save/import
// and 05 paths still need this same helper (or shared name coordination) wired
// in integration; no schema unique index is added here.
func LockClientName(tx *gorm.DB, _ string) error {
	if tx.Dialector.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(?)", clientNameWriteLockKey).Error
}

// lockClientResourceRows locks the given stable client rows in ascending ID
// order on PostgreSQL before any name lock is taken, so rename/delete/write
// paths cannot deadlock or validate against stale rows. SQLite serializes
// writers at BEGIN, so this is a no-op there.
func lockClientResourceRows(tx *gorm.DB, ids []uint) error {
	if tx == nil || len(ids) == 0 || tx.Dialector.Name() != "postgres" {
		return nil
	}
	unique := make([]uint, 0, len(ids))
	seen := make(map[uint]bool, len(ids))
	for _, id := range ids {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	sort.Slice(unique, func(i, j int) bool { return unique[i] < unique[j] })
	for start := 0; start < len(unique); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(unique) {
			end = len(unique)
		}
		var found []uint
		if err := tx.Model(&model.Client{}).
			Select("id").
			Where("id IN ?", unique[start:end]).
			Order("id ASC").
			Clauses(clause.Locking{Strength: "UPDATE"}).
			Pluck("id", &found).Error; err != nil {
			return err
		}
	}
	return nil
}

func lockClientResourceRow(tx *gorm.DB, id uint, columns ...string) (*model.Client, error) {
	var client model.Client
	q := tx.Where("id = ?", id)
	if len(columns) > 0 {
		q = q.Select(columns)
	}
	if tx.Dialector.Name() == "postgres" {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	err := q.First(&client).Error
	return &client, err
}

func parseClientObject(raw []byte) (map[string]json.RawMessage, *ClientResourceError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, clientErr("BAD_REQUEST", "request body must be a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, clientFieldErr("BAD_REQUEST", "", "invalid JSON body")
	}
	return fields, nil
}

func rejectNullField(field string, raw json.RawMessage) *ClientResourceError {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return clientFieldErr("NULL_NOT_ALLOWED", field, field+" must not be null")
	}
	return nil
}

func parseClientStringField(field string, raw json.RawMessage) (string, *ClientResourceError) {
	if ce := rejectNullField(field, raw); ce != nil {
		return "", ce
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", clientFieldErr("INVALID_FIELD", field, field+" must be a string")
	}
	return v, nil
}

func parseClientBoolField(field string, raw json.RawMessage) (bool, *ClientResourceError) {
	if ce := rejectNullField(field, raw); ce != nil {
		return false, ce
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, clientFieldErr("INVALID_FIELD", field, field+" must be a boolean")
	}
	return v, nil
}

func parseClientIntField(field string, raw json.RawMessage, bits int) (int64, *ClientResourceError) {
	if ce := rejectNullField(field, raw); ce != nil {
		return 0, ce
	}
	var v int64
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, clientFieldErr("INVALID_FIELD", field, field+" must be an integer")
	}
	if bits == 32 && (v < -1<<31 || v > 1<<31-1) {
		return 0, clientFieldErr("INVALID_FIELD", field, field+" is out of range")
	}
	return v, nil
}

func parseClientUintField(field string, raw json.RawMessage) (uint, *ClientResourceError) {
	if ce := rejectNullField(field, raw); ce != nil {
		return 0, ce
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, clientFieldErr("INVALID_FIELD", field, field+" must be a positive integer")
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, clientFieldErr("INVALID_FIELD", field, field+" must be a positive integer")
	}
	u, err := strconv.ParseUint(string(n), 10, 64)
	if err != nil || u == 0 || uint64(uint(u)) != u {
		return 0, clientFieldErr("INVALID_FIELD", field, field+" must be a positive integer")
	}
	return uint(u), nil
}

func parseClientConfigField(raw json.RawMessage) (json.RawMessage, *ClientResourceError) {
	if ce := rejectNullField("config", raw); ce != nil {
		return nil, ce
	}
	var configs map[string]map[string]any
	if err := json.Unmarshal(raw, &configs); err != nil || configs == nil {
		return nil, clientFieldErr("INVALID_FIELD", "config", "config must be an object of protocol objects")
	}
	encoded, err := json.Marshal(configs)
	if err != nil {
		return nil, clientFieldErr("INVALID_FIELD", "config", "config cannot be encoded")
	}
	return json.RawMessage(encoded), nil
}

func parseClientLinksField(raw json.RawMessage) (json.RawMessage, *ClientResourceError) {
	if ce := rejectNullField("links", raw); ce != nil {
		return nil, ce
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, clientFieldErr("INVALID_FIELD", "links", "links must be an array")
	}
	links, err := stripLocalLinks(raw)
	if err != nil {
		return nil, clientFieldErr("INVALID_FIELD", "links", "links must be an array of link objects")
	}
	return links, nil
}

func parseClientInboundsStrict(raw json.RawMessage) ([]uint, *ClientResourceError) {
	if ce := rejectNullField("inbounds", raw); ce != nil {
		return nil, ce
	}
	var ids []uint
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, clientFieldErr("INVALID_INBOUNDS", "inbounds", "inbounds must be an array of positive integers")
	}
	seen := make(map[uint]bool, len(ids))
	out := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			return nil, clientFieldErr("INVALID_INBOUNDS", "inbounds", "inbounds must be an array of positive integers")
		}
		if seen[id] {
			return nil, clientFieldErr("INVALID_INBOUNDS", "inbounds", "inbounds must not contain duplicate ids")
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func validateClientInboundAccess(tx *gorm.DB, ids []uint) *ClientResourceError {
	if len(ids) == 0 {
		return nil
	}
	if err := validateInboundIDsExist(tx, ids); err != nil {
		return clientFieldErr("INVALID_INBOUNDS", "inbounds", "one or more inbounds do not exist or are not permitted")
	}
	return nil
}

func validateClientNameUnique(tx *gorm.DB, id uint, name string) (string, *ClientResourceError) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", clientFieldErr("INVALID_FIELD", "name", "client name must not be empty")
	}
	q := tx.Model(&model.Client{}).Where("name = ?", name)
	if id != 0 {
		q = q.Where("id != ?", id)
	}
	var count int64
	if err := q.Count(&count).Error; err != nil {
		return "", clientDBError("name check", err)
	}
	if count > 0 {
		return "", clientFieldErr("NAME_CONFLICT", "name", "client name is already in use")
	}
	return name, nil
}

func clientApplyFor(changedFields []string) ClientApply {
	for _, field := range changedFields {
		if !clientMetadataFields[field] {
			return ClientApply{State: "pending"}
		}
	}
	return ClientApply{State: "notRequired"}
}

func clientFieldNames(changes map[string]any) []string {
	names := make([]string, 0, len(changes))
	for key := range changes {
		names = append(names, key)
	}
	sort.Strings(names)
	return names
}

func insertClientAudit(tx *gorm.DB, actor, action string, obj any) error {
	return tx.Create(&model.Changes{
		DateTime: time.Now().Unix(),
		Actor:    actor,
		Key:      "clients",
		Action:   action,
		Obj:      encodeAuditObj(obj),
	}).Error
}

// ---- route / outbound assignment guard -----------------------------------

type clientStoredRoute struct {
	Final string
	Rules []json.RawMessage
}

func readClientStoredRoute(tx *gorm.DB) (clientStoredRoute, *ClientResourceError) {
	var out clientStoredRoute
	var setting model.Setting
	if err := tx.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
		return out, clientDBError("route config read", err)
	}
	value := strings.TrimSpace(setting.Value)
	if value == "" {
		value = defaultConfig
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(value), &root); err != nil {
		return out, clientErr("CONFIG_INVALID", "the stored route config cannot be read")
	}
	rawRoute, ok := root["route"]
	if !ok || len(bytes.TrimSpace(rawRoute)) == 0 || bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
		return out, nil
	}
	var route struct {
		Final string            `json:"final"`
		Rules []json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(rawRoute, &route); err != nil {
		return out, clientErr("CONFIG_INVALID", "the stored route cannot be read")
	}
	out.Final = strings.TrimSpace(route.Final)
	out.Rules = route.Rules
	return out, nil
}

// lockClientOutboundRowsTx locks the given outbound rows in stable ascending ID
// order, globally deduplicated and chunked. PostgreSQL uses ORDER BY id ASC FOR
// UPDATE; SQLite relies on its immediate-write transaction. This is the shared
// coordination row lock for new API binding writes; validation must use these
// freshly locked rows rather than pre-lock snapshots.
func lockClientOutboundRowsTx(tx *gorm.DB, outboundIDs []uint) (map[uint]model.Outbound, *ClientResourceError) {
	ids := normalizeUintList(outboundIDs)
	byID := make(map[uint]model.Outbound, len(ids))
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		q := tx.Model(&model.Outbound{}).Select("id", "type", "tag", "options").Where("id IN ?", chunk).Order("id ASC")
		if tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var rows []model.Outbound
		if err := q.Find(&rows).Error; err != nil {
			return nil, clientDBError("outbound lock", err)
		}
		for _, row := range rows {
			byID[row.Id] = row
		}
	}
	return byID, nil
}

func validateClientOutboundAssignment(tx *gorm.DB, clientID uint, clientName string, outboundID uint) *ClientResourceError {
	locked, ce := lockClientOutboundRowsTx(tx, []uint{outboundID})
	if ce != nil {
		return ce
	}
	if err := lockRouteConfigSharedTx(tx); err != nil {
		return clientDBError("route config lock", err)
	}
	return validateClientOutboundAssignmentLocked(tx, clientID, clientName, outboundID, locked)
}

// validateClientOutboundAssignmentLocked enforces exclusive managed-egress
// safety before a binding is written: target must be a concrete non-builtin
// outbound, not bound to another client, not a shared final/implicit default,
// and not referenced by a manual route for this client or the target tag.
func validateClientOutboundAssignmentLocked(tx *gorm.DB, clientID uint, clientName string, outboundID uint, locked map[uint]model.Outbound) *ClientResourceError {
	outbound, ok := locked[outboundID]
	if !ok {
		return clientFieldErr("OUTBOUND_NOT_FOUND", "outboundId", "outbound does not exist")
	}
	switch strings.ToLower(strings.TrimSpace(outbound.Type)) {
	case "direct", "block":
		return clientFieldErr("OUTBOUND_NOT_EXCLUSIVE", "outboundId", "direct/block outbounds cannot be exclusive managed exits")
	}
	var other model.ClientEgressBinding
	res := tx.Where("outbound_id = ? AND client_id <> ?", outboundID, clientID).Limit(1).Find(&other)
	if res.Error != nil {
		return clientDBError("binding conflict check", res.Error)
	}
	if other.ClientId != 0 {
		return clientFieldErr("OUTBOUND_CONFLICT", "outboundId", "outbound is already exclusively bound to another client")
	}
	route, ce := readClientStoredRoute(tx)
	if ce != nil {
		return ce
	}
	if route.Final == outbound.Tag {
		return clientFieldErr("OUTBOUND_CONFLICT", "outboundId", "outbound is the shared route.final; change route.final before binding it exclusively")
	}
	if route.Final == "" {
		var first model.Outbound
		if err := tx.Select("id", "tag").Order("id ASC").Limit(1).Find(&first).Error; err != nil {
			return clientDBError("first outbound check", err)
		}
		if first.Id == outboundID {
			return clientFieldErr("OUTBOUND_CONFLICT", "outboundId", "route.final is unset and this outbound is the implicit shared default; set route.final first")
		}
	}
	for i, raw := range route.Rules {
		action, tag, ok := database.RouteRuleSummary(raw)
		if !ok {
			continue
		}
		if tag == outbound.Tag {
			return &ClientResourceError{
				Code: "OUTBOUND_CONFLICT", Field: "outboundId",
				Message: fmt.Sprintf("manual route rule #%d already references this outbound; update the manual rule first", i+1),
			}
		}
		if clientName != "" && action != "sniff" && action != "hijack-dns" {
			for _, user := range database.RouteRuleAuthUsers(raw) {
				if user == clientName {
					return &ClientResourceError{
						Code: "OUTBOUND_CONFLICT", Field: "outboundId",
						Message: fmt.Sprintf("manual route rule #%d already targets this client; update the manual rule first", i+1),
					}
				}
			}
		}
	}
	return nil
}

func writeClientOutboundBinding(tx *gorm.DB, clientID, outboundID uint) *ClientResourceError {
	var existing model.ClientEgressBinding
	if err := tx.Where("client_id = ?", clientID).Limit(1).Find(&existing).Error; err != nil {
		return clientDBError("binding lookup", err)
	}
	if existing.ClientId != 0 {
		if existing.OutboundId == outboundID {
			return nil
		}
		if err := tx.Model(&model.ClientEgressBinding{}).Where("client_id = ?", clientID).Update("outbound_id", outboundID).Error; err != nil {
			return clientFieldErr("OUTBOUND_CONFLICT", "outboundId", "outbound is already exclusively bound to another client")
		}
		return nil
	}
	row := &model.ClientEgressBinding{ClientId: clientID, OutboundId: outboundID, CreatedAt: time.Now().Unix()}
	if err := tx.Create(row).Error; err != nil {
		return clientFieldErr("OUTBOUND_CONFLICT", "outboundId", "outbound is already exclusively bound to another client")
	}
	return nil
}

// ---- create / patch / delete --------------------------------------------

func (s *ClientResourceService) CreateClient(raw json.RawMessage, actor string) (*ClientWriteResult, *ClientResourceError) {
	fields, ce := parseClientObject(raw)
	if ce != nil {
		return nil, ce
	}
	db := database.GetDB()
	_, canonicalActor, ce := clientResourceActor(db, actor)
	if ce != nil {
		return nil, ce
	}
	clientPtr, inbounds, outboundID, provided, ce := parseCreateClientFields(fields)
	if ce != nil {
		return nil, ce
	}
	client := *clientPtr
	tx := db.Begin()
	if tx.Error != nil {
		return nil, clientDBError("begin create", tx.Error)
	}
	settled := false
	var routeGuard *coreRouteWriteGuard
	defer func() {
		if !settled {
			_ = tx.Rollback().Error
		}
		if routeGuard != nil {
			routeGuard.release()
		}
	}()
	if ce := validateClientInboundAccess(tx, inbounds); ce != nil {
		return nil, ce
	}
	if clientSingleBeforeNameLockHook != nil {
		clientSingleBeforeNameLockHook()
	}
	if err := LockClientName(tx, client.Name); err != nil {
		return nil, clientDBError("name lock", err)
	}
	name, ce := validateClientNameUnique(tx, 0, client.Name)
	if ce != nil {
		return nil, ce
	}
	client.Name = name
	if clientSingleAfterNameCheckHook != nil {
		clientSingleAfterNameCheckHook()
	}
	if outboundID != nil {
		lockedOutbounds, ce := lockClientOutboundRowsTx(tx, []uint{*outboundID})
		if ce != nil {
			return nil, ce
		}
		if err := lockRouteConfigSharedTx(tx); err != nil {
			return nil, clientDBError("route config lock", err)
		}
		if ce := validateClientOutboundAssignmentLocked(tx, 0, client.Name, *outboundID, lockedOutbounds); ce != nil {
			return nil, ce
		}
	}
	client.Inbounds = json.RawMessage(`[]`)
	if err := tx.Omit("inbounds", "up", "down", "total_up", "total_down", "online_at").Create(&client).Error; err != nil {
		return nil, clientDBError("create client", err)
	}
	if err := replaceClientInbounds(tx, map[uint][]uint{client.Id: inbounds}); err != nil {
		if ce := validateInboundIDsExist(tx, inbounds); ce != nil {
			return nil, clientFieldErr("INVALID_INBOUNDS", "inbounds", "one or more inbounds do not exist or are not permitted")
		}
		return nil, clientDBError("create inbounds", err)
	}
	if err := database.EnsureClientUsageForClients(tx, []uint{client.Id}); err != nil {
		return nil, clientDBError("create usage", err)
	}
	if outboundID != nil {
		if ce := writeClientOutboundBinding(tx, client.Id, *outboundID); ce != nil {
			return nil, ce
		}
	}
	afterState, err := loadClientCoreStateTx(tx, client.Id)
	if err != nil {
		return nil, clientDBError("load created client core state", err)
	}
	routeChanged := clientCoreRoutePairOf(afterState) != (clientCoreRoutePair{})
	if routeChanged {
		guard, guardErr := clientAcquireRouteWriteGuard()
		if guard != nil {
			routeGuard = guard
		}
		if guardErr != nil {
			return nil, guardErr
		}
	}
	changes := map[string]any{}
	for _, field := range clientFieldNamesFromFields(provided) {
		switch field {
		case "config", "links", "uuid":
			// Secrets, full config and links are not echoed back.
		case "inbounds":
			changes[field] = inbounds
		case "outboundId":
			if outboundID != nil {
				changes[field] = *outboundID
			}
		default:
			changes[field] = clientFieldValue(&client, field)
		}
	}
	req := clientCoreRequestForCreate(afterState, routeChanged)
	audit := map[string]any{"id": client.Id, "name": client.Name, "fields": clientFieldNames(changes)}
	if err := insertClientAudit(tx, canonicalActor, "create", audit); err != nil {
		return nil, clientDBError("create audit", err)
	}
	handle, ce := clientRegisterCoreApplyTx(tx, req)
	if ce != nil {
		return nil, ce
	}
	commitCe := clientCommitResourceTx(tx, "create")
	settled = true
	if commitCe != nil {
		return nil, commitCe
	}
	if routeGuard != nil {
		routeGuard.release()
		routeGuard = nil
	}
	touchClientResourceLastUpdate()
	apply := clientApplyResultFromHandle(handle)
	return &ClientWriteResult{ID: client.Id, Changes: changes, Apply: apply}, nil
}

func parseCreateClientFields(fields map[string]json.RawMessage) (*model.Client, []uint, *uint, map[string]bool, *ClientResourceError) {
	var client model.Client
	client.Config = json.RawMessage(`{}`)
	client.Links = json.RawMessage(`[]`)
	client.Inbounds = json.RawMessage(`[]`)
	var inbounds []uint
	var outboundID *uint
	provided := map[string]bool{}
	for key, val := range fields {
		if key == "id" {
			if ce := rejectNullField("id", val); ce != nil {
				return nil, nil, nil, nil, ce
			}
			n, err := strconv.ParseInt(strings.TrimSpace(string(val)), 10, 64)
			if err != nil || n != 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", "id", "new clients must not carry a nonzero id")
			}
			continue
		}
		if !clientMutableFields[key] {
			return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "field is not writable")
		}
		provided[key] = true
		switch key {
		case "enable":
			v, e := parseClientBoolField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.Enable = v
		case "name":
			v, e := parseClientStringField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.Name = v
		case "desc":
			v, e := parseClientStringField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.Desc = v
		case "remark":
			v, e := parseClientStringField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.Remark = v
		case "group":
			v, e := parseClientStringField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.Group = v
		case "volume":
			v, e := parseClientIntField(key, val, 64)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "volume must be zero or positive")
			}
			client.Volume = v
		case "expiry":
			v, e := parseClientIntField(key, val, 64)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "expiry must be zero or positive")
			}
			client.Expiry = v
		case "maxConns":
			v, e := parseClientIntField(key, val, 32)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "maxConns must be zero or positive")
			}
			client.MaxConns = int(v)
		case "ipLimit":
			v, e := parseClientIntField(key, val, 32)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "ipLimit must be zero or positive")
			}
			client.IPLimit = int(v)
		case "upMbps":
			v, e := parseClientIntField(key, val, 32)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 || int64(v) > rateconv.MaxMbps {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "upMbps must be between 0 and the maximum")
			}
			client.UpMbps = int(v)
		case "downMbps":
			v, e := parseClientIntField(key, val, 32)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 || int64(v) > rateconv.MaxMbps {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "downMbps must be between 0 and the maximum")
			}
			client.DownMbps = int(v)
		case "delayStart":
			v, e := parseClientBoolField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.DelayStart = v
		case "autoReset":
			v, e := parseClientBoolField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.AutoReset = v
		case "resetDays":
			v, e := parseClientIntField(key, val, 32)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "resetDays must be zero or positive")
			}
			client.ResetDays = int(v)
		case "nextReset":
			v, e := parseClientIntField(key, val, 64)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, "nextReset must be zero or positive")
			}
			client.NextReset = v
		case "dynamicDownEnabled":
			v, e := parseClientBoolField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.DynamicDownEnabled = v
		case "dynamicDownThresholdMbps", "dynamicDownTriggerSeconds", "dynamicDownLimitMbps", "dynamicDownLimitSeconds":
			v, e := parseClientIntField(key, val, 32)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			if v < 0 {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, key+" must be zero or positive")
			}
			if (key == "dynamicDownTriggerSeconds" || key == "dynamicDownLimitSeconds") && v > MaxDynamicDownSeconds {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, key+" is out of range")
			}
			if (key == "dynamicDownThresholdMbps" || key == "dynamicDownLimitMbps") && int64(v) > rateconv.MaxMbps {
				return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", key, key+" is out of range")
			}
			switch key {
			case "dynamicDownThresholdMbps":
				client.DynamicDownThresholdMbps = int(v)
			case "dynamicDownTriggerSeconds":
				client.DynamicDownTriggerSeconds = int(v)
			case "dynamicDownLimitMbps":
				client.DynamicDownLimitMbps = int(v)
			case "dynamicDownLimitSeconds":
				client.DynamicDownLimitSeconds = int(v)
			}
		case "config":
			v, e := parseClientConfigField(val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.Config = v
		case "links":
			v, e := parseClientLinksField(val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.Links = v
		case "inbounds":
			v, e := parseClientInboundsStrict(val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			inbounds = v
		case "uuid":
			v, e := parseClientStringField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			client.UUID = strings.TrimSpace(v)
		case "outboundId":
			v, e := parseClientUintField(key, val)
			if e != nil {
				return nil, nil, nil, nil, e
			}
			outboundID = &v
		}
	}
	if strings.TrimSpace(client.UUID) == "" {
		client.UUID = util.NewUUID()
	}
	if err := normalizeUnifiedUUID(&client); err != nil {
		return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", "uuid", "invalid unified credential uuid")
	}
	if err := fillMissingUnifiedCredential(&client); err != nil {
		return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", "config", "config cannot be normalised")
	}
	if err := validateClientRates(&client); err != nil {
		return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", "upMbps", err.Error())
	}
	if err := validateDynamicRule(dynamicRuleOf(&client)); err != nil {
		return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", "dynamicDown", err.Error())
	}
	if err := setConfigIdentity(&client); err != nil {
		return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", "config", "config cannot be normalised")
	}
	links, err := stripLocalLinks(client.Links)
	if err != nil {
		return nil, nil, nil, nil, clientFieldErr("INVALID_FIELD", "links", "links must be an array of link objects")
	}
	client.Links = links
	client.CreatedAt = time.Now().Unix()
	return &client, inbounds, outboundID, provided, nil
}

func clientFieldNamesFromFields(provided map[string]bool) []string {
	names := make([]string, 0, len(provided))
	for key := range provided {
		names = append(names, key)
	}
	sort.Strings(names)
	return names
}

func clientFieldValue(client *model.Client, field string) any {
	switch field {
	case "enable":
		return client.Enable
	case "name":
		return client.Name
	case "desc":
		return client.Desc
	case "remark":
		return client.Remark
	case "group":
		return client.Group
	case "volume":
		return client.Volume
	case "expiry":
		return client.Expiry
	case "maxConns":
		return client.MaxConns
	case "ipLimit":
		return client.IPLimit
	case "upMbps":
		return client.UpMbps
	case "downMbps":
		return client.DownMbps
	case "delayStart":
		return client.DelayStart
	case "autoReset":
		return client.AutoReset
	case "resetDays":
		return client.ResetDays
	case "nextReset":
		return client.NextReset
	case "dynamicDownEnabled":
		return client.DynamicDownEnabled
	case "dynamicDownThresholdMbps":
		return client.DynamicDownThresholdMbps
	case "dynamicDownTriggerSeconds":
		return client.DynamicDownTriggerSeconds
	case "dynamicDownLimitMbps":
		return client.DynamicDownLimitMbps
	case "dynamicDownLimitSeconds":
		return client.DynamicDownLimitSeconds
	}
	return nil
}

func (s *ClientResourceService) PatchClient(id uint, raw json.RawMessage, actor string) (*ClientWriteResult, *ClientResourceError) {
	if id == 0 {
		return nil, clientErr("INVALID_ID", "id must be a positive integer")
	}
	fields, ce := parseClientObject(raw)
	if ce != nil {
		return nil, ce
	}
	if len(fields) == 0 {
		return nil, clientErr("NO_CHANGES", "at least one editable field is required")
	}
	db := database.GetDB()
	_, canonicalActor, ce := clientResourceActor(db, actor)
	if ce != nil {
		return nil, ce
	}
	for key := range fields {
		if key == "id" {
			return nil, clientFieldErr("INVALID_FIELD", "id", "write requests must not carry an id")
		}
		if !clientMutableFields[key] {
			return nil, clientFieldErr("INVALID_FIELD", key, "field is not writable")
		}
	}
	tx := db.Begin()
	if tx.Error != nil {
		return nil, clientDBError("begin patch", tx.Error)
	}
	settled := false
	var routeGuard *coreRouteWriteGuard
	defer func() {
		if !settled {
			_ = tx.Rollback().Error
		}
		if routeGuard != nil {
			routeGuard.release()
		}
	}()
	if clientSingleBeforeRowLockHook != nil {
		clientSingleBeforeRowLockHook()
	}
	clientPtr, err := lockClientResourceRow(tx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
		return nil, clientDBError("patch load", err)
	}
	client := *clientPtr
	oldInboundsMap, err := loadClientInboundIDs(tx, []uint{id})
	if err != nil {
		return nil, clientDBError("patch inbounds", err)
	}
	oldInbounds := oldInboundsMap[id]
	if oldInbounds == nil {
		oldInbounds = []uint{}
	}
	oldBindings, err := GetBindingByClientIDs(tx, []uint{id})
	if err != nil {
		return nil, clientDBError("patch bindings", err)
	}
	oldBinding, hasOldBinding := oldBindings[id]
	if clientSingleAfterLoadHook != nil {
		clientSingleAfterLoadHook()
	}
	updates := map[string]any{}
	changes := map[string]any{}
	var newInbounds []uint
	hasNewInbounds := false
	var newOutboundID *uint
	if rawVal, ok := fields["outboundId"]; ok {
		oid, e := parseClientUintField("outboundId", rawVal)
		if e != nil {
			return nil, e
		}
		newOutboundID = &oid
	}
	outboundRebind := newOutboundID != nil && (!hasOldBinding || oldBinding != *newOutboundID)
	beforeState := &clientCoreState{
		ID: client.Id, Name: client.Name, Enable: client.Enable, UUID: client.UUID, Config: string(client.Config),
		MaxConns: client.MaxConns, IPLimit: client.IPLimit, UpMbps: client.UpMbps, DownMbps: client.DownMbps,
		Dynamic:  dynamicRuleOf(&client),
		Inbounds: append([]uint{}, oldInbounds...),
		Bound:    hasOldBinding, OutboundID: oldBinding,
	}
	if hasOldBinding && !outboundRebind {
		tag, tagErr := clientLoadOutboundTagTx(tx, oldBinding)
		if tagErr != nil {
			return nil, clientDBError("load bound outbound", tagErr)
		}
		beforeState.OutboundTag = tag
	}

	// First validate and apply non-relational scalar fields into a copy.
	candidate := client
	if rawName, ok := fields["name"]; ok {
		v, e := parseClientStringField("name", rawName)
		if e != nil {
			return nil, e
		}
		if clientSingleBeforeNameLockHook != nil {
			clientSingleBeforeNameLockHook()
		}
		if err := LockClientName(tx, v); err != nil {
			return nil, clientDBError("name lock", err)
		}
		name, e := validateClientNameUnique(tx, id, v)
		if e != nil {
			return nil, e
		}
		if clientSingleAfterNameCheckHook != nil {
			clientSingleAfterNameCheckHook()
		}
		if name != client.Name {
			candidate.Name = name
			updates["name"] = name
			changes["name"] = name
		}
	}
	if rawEnable, ok := fields["enable"]; ok {
		v, e := parseClientBoolField("enable", rawEnable)
		if e != nil {
			return nil, e
		}
		if v != client.Enable {
			candidate.Enable = v
			updates["enable"] = v
			changes["enable"] = v
		}
	}
	for _, key := range []string{"desc", "remark", "group"} {
		if rawVal, ok := fields[key]; ok {
			v, e := parseClientStringField(key, rawVal)
			if e != nil {
				return nil, e
			}
			var old string
			switch key {
			case "desc":
				old = client.Desc
			case "remark":
				old = client.Remark
			case "group":
				old = client.Group
			}
			if v != old {
				updates[key] = v
				changes[key] = v
				switch key {
				case "desc":
					candidate.Desc = v
				case "remark":
					candidate.Remark = v
				case "group":
					candidate.Group = v
				}
			}
		}
	}
	applyInt64Field := func(key, column string, old int64, min int64, max int64, set func(int64)) *ClientResourceError {
		rawVal, ok := fields[key]
		if !ok {
			return nil
		}
		v, e := parseClientIntField(key, rawVal, 64)
		if e != nil {
			return e
		}
		if v < min || (max >= 0 && v > max) {
			return clientFieldErr("INVALID_FIELD", key, key+" is out of range")
		}
		if v != old {
			updates[column] = v
			changes[key] = v
			set(v)
		}
		return nil
	}
	if ce := applyInt64Field("volume", "volume", client.Volume, 0, -1, func(v int64) { candidate.Volume = v }); ce != nil {
		return nil, ce
	}
	if ce := applyInt64Field("expiry", "expiry", client.Expiry, 0, -1, func(v int64) { candidate.Expiry = v }); ce != nil {
		return nil, ce
	}
	if ce := applyInt64Field("nextReset", "next_reset", client.NextReset, 0, -1, func(v int64) { candidate.NextReset = v }); ce != nil {
		return nil, ce
	}
	if ce := applyInt64Field("maxConns", "max_conns", int64(client.MaxConns), 0, 1<<31-1, func(v int64) { candidate.MaxConns = int(v) }); ce != nil {
		return nil, ce
	}
	if ce := applyInt64Field("ipLimit", "ip_limit", int64(client.IPLimit), 0, 1<<31-1, func(v int64) { candidate.IPLimit = int(v) }); ce != nil {
		return nil, ce
	}
	if ce := applyInt64Field("upMbps", "up_mbps", int64(client.UpMbps), 0, rateconv.MaxMbps, func(v int64) { candidate.UpMbps = int(v) }); ce != nil {
		return nil, ce
	}
	if ce := applyInt64Field("downMbps", "down_mbps", int64(client.DownMbps), 0, rateconv.MaxMbps, func(v int64) { candidate.DownMbps = int(v) }); ce != nil {
		return nil, ce
	}
	if ce := applyInt64Field("resetDays", "reset_days", int64(client.ResetDays), 0, 1<<31-1, func(v int64) { candidate.ResetDays = int(v) }); ce != nil {
		return nil, ce
	}
	for _, key := range []string{"delayStart", "autoReset"} {
		rawVal, ok := fields[key]
		if !ok {
			continue
		}
		v, e := parseClientBoolField(key, rawVal)
		if e != nil {
			return nil, e
		}
		var old bool
		column := "delay_start"
		if key == "delayStart" {
			old = client.DelayStart
		} else {
			old = client.AutoReset
			column = "auto_reset"
		}
		if v != old {
			updates[column] = v
			changes[key] = v
			if key == "delayStart" {
				candidate.DelayStart = v
			} else {
				candidate.AutoReset = v
			}
		}
	}
	// Dynamic rule fields form one validated policy; keep stored fields not sent.
	dynamicChanged := false
	dynamicPresent := false
	for _, key := range []string{"dynamicDownEnabled", "dynamicDownThresholdMbps", "dynamicDownTriggerSeconds", "dynamicDownLimitMbps", "dynamicDownLimitSeconds"} {
		if _, ok := fields[key]; ok {
			dynamicPresent = true
			break
		}
	}
	if dynamicPresent {
		rule := dynamicRuleOf(&client)
		if rawVal, ok := fields["dynamicDownEnabled"]; ok {
			v, e := parseClientBoolField("dynamicDownEnabled", rawVal)
			if e != nil {
				return nil, e
			}
			if v != client.DynamicDownEnabled {
				updates["dynamic_down_enabled"] = v
				changes["dynamicDownEnabled"] = v
				rule.Enabled = v
				candidate.DynamicDownEnabled = v
				dynamicChanged = true
			}
		}
		setDynInt := func(key, column string, old int, target *int) *ClientResourceError {
			rawVal, ok := fields[key]
			if !ok {
				return nil
			}
			v, e := parseClientIntField(key, rawVal, 32)
			if e != nil {
				return e
			}
			if v < 0 {
				return clientFieldErr("INVALID_FIELD", key, key+" must be zero or positive")
			}
			if (key == "dynamicDownTriggerSeconds" || key == "dynamicDownLimitSeconds") && v > MaxDynamicDownSeconds {
				return clientFieldErr("INVALID_FIELD", key, key+" is out of range")
			}
			if (key == "dynamicDownThresholdMbps" || key == "dynamicDownLimitMbps") && v > rateconv.MaxMbps {
				return clientFieldErr("INVALID_FIELD", key, key+" is out of range")
			}
			if int(v) != old {
				updates[column] = int(v)
				changes[key] = int(v)
				*target = int(v)
				dynamicChanged = true
			}
			return nil
		}
		if ce := setDynInt("dynamicDownThresholdMbps", "dynamic_down_threshold_mbps", client.DynamicDownThresholdMbps, &rule.ThresholdMbps); ce != nil {
			return nil, ce
		}
		if ce := setDynInt("dynamicDownTriggerSeconds", "dynamic_down_trigger_seconds", client.DynamicDownTriggerSeconds, &rule.TriggerSeconds); ce != nil {
			return nil, ce
		}
		if ce := setDynInt("dynamicDownLimitMbps", "dynamic_down_limit_mbps", client.DynamicDownLimitMbps, &rule.LimitMbps); ce != nil {
			return nil, ce
		}
		if ce := setDynInt("dynamicDownLimitSeconds", "dynamic_down_limit_seconds", client.DynamicDownLimitSeconds, &rule.LimitSeconds); ce != nil {
			return nil, ce
		}
		if dynamicChanged {
			if err := validateDynamicRule(rule); err != nil {
				return nil, clientFieldErr("INVALID_FIELD", "dynamicDown", err.Error())
			}
			applyDynamicRule(&candidate, rule)
		}
	}
	// Credentials/config/links preserve secrets unless explicitly supplied.
	if rawVal, ok := fields["uuid"]; ok {
		v, e := parseClientStringField("uuid", rawVal)
		if e != nil {
			return nil, e
		}
		v = strings.TrimSpace(v)
		if v == "" {
			return nil, clientFieldErr("INVALID_FIELD", "uuid", "uuid must not be empty; use rotateCredential")
		}
		tmp := model.Client{UUID: v}
		if err := normalizeUnifiedUUID(&tmp); err != nil {
			return nil, clientFieldErr("INVALID_FIELD", "uuid", "invalid unified credential uuid")
		}
		if tmp.UUID != client.UUID {
			candidate.UUID = tmp.UUID
			updates["uuid"] = tmp.UUID
		}
	}
	if rawVal, ok := fields["config"]; ok {
		v, e := parseClientConfigField(rawVal)
		if e != nil {
			return nil, e
		}
		existingConfig, _ := parseClientConfigField(client.Config)
		if !bytes.Equal(bytes.TrimSpace(v), bytes.TrimSpace(existingConfig)) {
			candidate.Config = v
		}
	}
	if changes["name"] != nil && len(fields) > 0 {
		if err := setConfigIdentity(&candidate); err != nil {
			return nil, clientFieldErr("INVALID_FIELD", "config", "config cannot be normalised")
		}
	}
	if rawVal, ok := fields["links"]; ok {
		v, e := parseClientLinksField(rawVal)
		if e != nil {
			return nil, e
		}
		existingLinks := client.Links
		if _, err := stripLocalLinks(existingLinks); err == nil {
			if stripped, err := stripLocalLinks(existingLinks); err == nil {
				existingLinks = stripped
			}
		}
		if !bytes.Equal(bytes.TrimSpace(v), bytes.TrimSpace(existingLinks)) {
			candidate.Links = v
			updates["links"] = []byte(v)
		}
	}
	if candidate.Config != nil && !bytes.Equal(bytes.TrimSpace(candidate.Config), bytes.TrimSpace(client.Config)) {
		updates["config"] = []byte(candidate.Config)
	}
	if candidate.Links != nil && !bytes.Equal(bytes.TrimSpace(candidate.Links), bytes.TrimSpace(client.Links)) {
		if _, ok := updates["links"]; !ok {
			updates["links"] = []byte(candidate.Links)
		}
	}
	if ce := validateClientRates(&candidate); ce != nil {
		if strings.Contains(ce.Error(), "upMbps") {
			return nil, clientFieldErr("INVALID_FIELD", "upMbps", ce.Error())
		}
		return nil, clientFieldErr("INVALID_FIELD", "downMbps", ce.Error())
	}
	if rawVal, ok := fields["inbounds"]; ok {
		ids, e := parseClientInboundsStrict(rawVal)
		if e != nil {
			return nil, e
		}
		if ce := validateClientInboundAccess(tx, ids); ce != nil {
			return nil, ce
		}
		newInbounds = ids
		hasNewInbounds = true
		if !equalUintSlices(ids, oldInbounds) {
			changes["inbounds"] = ids
		}
	}
	boundNameChanged := hasOldBinding && candidate.Name != client.Name
	if outboundRebind || boundNameChanged {
		lockIDs := make([]uint, 0, 2)
		if outboundRebind {
			lockIDs = append(lockIDs, *newOutboundID)
		}
		if hasOldBinding {
			lockIDs = append(lockIDs, oldBinding)
		}
		lockedOutbounds, ce := lockClientOutboundRowsTx(tx, lockIDs)
		if ce != nil {
			return nil, ce
		}
		if err := lockRouteConfigSharedTx(tx); err != nil {
			return nil, clientDBError("route config lock", err)
		}
		if hasOldBinding {
			oldRow, ok := lockedOutbounds[oldBinding]
			if !ok || strings.TrimSpace(oldRow.Tag) == "" {
				return nil, clientDBError("load bound outbound", fmt.Errorf("exclusive outbound %d does not exist", oldBinding))
			}
			beforeState.OutboundTag = strings.TrimSpace(oldRow.Tag)
		}
		if outboundRebind {
			if ce := validateClientOutboundAssignmentLocked(tx, id, candidate.Name, *newOutboundID, lockedOutbounds); ce != nil {
				return nil, ce
			}
			changes["outboundId"] = *newOutboundID
		} else if boundNameChanged {
			if err := validateBoundClientNameAgainstStoredConfig(tx, candidate.Name, beforeState.OutboundTag); err != nil {
				return nil, clientFieldErr("OUTBOUND_CONFLICT", "name", err.Error())
			}
		}
	}
	if len(changes) == 0 && len(updates) == 0 &&
		(!hasNewInbounds || equalUintSlices(newInbounds, oldInbounds)) &&
		(newOutboundID == nil || (hasOldBinding && oldBinding == *newOutboundID)) {
		return &ClientWriteResult{ID: id, Changes: map[string]any{}, Apply: ClientApply{State: "notRequired"}}, nil
	}
	if hasNewInbounds {
		if !equalUintSlices(newInbounds, oldInbounds) {
			if err := replaceClientInbounds(tx, map[uint][]uint{id: newInbounds}); err != nil {
				return nil, clientDBError("patch inbounds", err)
			}
		}
	}
	if newOutboundID != nil {
		if !hasOldBinding || oldBinding != *newOutboundID {
			if ce := writeClientOutboundBinding(tx, id, *newOutboundID); ce != nil {
				return nil, ce
			}
		}
	}
	if len(updates) > 0 {
		res := tx.Model(&model.Client{}).Where("id = ?", id).Updates(updates)
		if res.Error != nil {
			return nil, clientDBError("patch update", res.Error)
		}
		if res.RowsAffected == 0 {
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
	}
	afterState, err := loadClientCoreStateTx(tx, id)
	if err != nil {
		return nil, clientDBError("load patched client core state", err)
	}
	req, routeChanged := clientCoreRequestForPatch(beforeState, afterState)
	if routeChanged {
		guard, guardErr := clientAcquireRouteWriteGuard()
		if guard != nil {
			routeGuard = guard
		}
		if guardErr != nil {
			return nil, guardErr
		}
	}
	audit := map[string]any{"id": id, "name": candidate.Name, "fields": clientFieldNames(changes)}
	if err := insertClientAudit(tx, canonicalActor, "patch", audit); err != nil {
		return nil, clientDBError("patch audit", err)
	}
	handle, ce := clientRegisterCoreApplyTx(tx, req)
	if ce != nil {
		return nil, ce
	}
	commitCe := clientCommitResourceTx(tx, "patch")
	settled = true
	if commitCe != nil {
		return nil, commitCe
	}
	if routeGuard != nil {
		routeGuard.release()
		routeGuard = nil
	}
	touchClientResourceLastUpdate()
	if changes == nil {
		changes = map[string]any{}
	}
	apply := clientApplyResultFromHandle(handle)
	return &ClientWriteResult{ID: id, Changes: changes, Apply: apply}, nil
}

func equalUintSlices(a, b []uint) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *ClientResourceService) DeleteClient(id uint, actor string) (*ClientWriteResult, *ClientResourceError) {
	if id == 0 {
		return nil, clientErr("INVALID_ID", "id must be a positive integer")
	}
	db := database.GetDB()
	_, canonicalActor, ce := clientResourceActor(db, actor)
	if ce != nil {
		return nil, ce
	}
	tx := db.Begin()
	if tx.Error != nil {
		return nil, clientDBError("begin delete", tx.Error)
	}
	settled := false
	var routeGuard *coreRouteWriteGuard
	defer func() {
		if !settled {
			_ = tx.Rollback().Error
		}
		if routeGuard != nil {
			routeGuard.release()
		}
	}()
	if clientSingleBeforeRowLockHook != nil {
		clientSingleBeforeRowLockHook()
	}
	clientPtr, err := lockClientResourceRow(tx, id, "id", "name")
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
		return nil, clientDBError("delete load", err)
	}
	client := *clientPtr
	inboundIDs, changed, err := (&ClientService{}).DeleteClients(tx, []uint{id})
	if err != nil {
		return nil, clientDBError("delete client", err)
	}
	// DeleteClients reports any removed legacy generated route/outbound change
	// and any removed exclusive binding (cleanupDeletedClientOutbounds returns
	// true whenever bindings were removed, even if the outbound row is kept).
	// Reuse that transaction-derived result instead of extra global scans.
	routeChanged := changed
	if routeChanged {
		guard, guardErr := clientAcquireRouteWriteGuard()
		if guard != nil {
			routeGuard = guard
		}
		if guardErr != nil {
			return nil, guardErr
		}
	}
	req := clientCoreRequestForDelete(inboundIDs, routeChanged)
	audit := map[string]any{"id": id, "name": client.Name, "fields": []string{"deleted"}}
	if err := insertClientAudit(tx, canonicalActor, "delete", audit); err != nil {
		return nil, clientDBError("delete audit", err)
	}
	handle, ce := clientRegisterCoreApplyTx(tx, req)
	if ce != nil {
		return nil, ce
	}
	commitCe := clientCommitResourceTx(tx, "delete")
	settled = true
	if commitCe != nil {
		return nil, commitCe
	}
	if routeGuard != nil {
		routeGuard.release()
		routeGuard = nil
	}
	touchClientResourceLastUpdate()
	apply := clientApplyResultFromHandle(handle)
	return &ClientWriteResult{ID: id, Changes: map[string]any{"deleted": true}, Apply: apply}, nil
}

// ---- explicit actions ----------------------------------------------------

func rotateClientCredentials(client *model.Client) (string, json.RawMessage, *ClientResourceError) {
	newUUID := util.NewUUID()
	configs := map[string]map[string]any{}
	if len(bytes.TrimSpace(client.Config)) > 0 && !bytes.Equal(bytes.TrimSpace(client.Config), []byte("null")) {
		if err := json.Unmarshal(client.Config, &configs); err != nil {
			return "", nil, clientFieldErr("CONFIG_INVALID", "config", "client config cannot be read")
		}
	}
	for _, fields := range configs {
		if fields == nil {
			return "", nil, clientFieldErr("CONFIG_INVALID", "config", "client protocol configuration is incomplete and cannot be rotated")
		}
	}
	for _, protocol := range util.SharedCredentialProtocols {
		fields := configs[protocol]
		if fields == nil {
			fields = map[string]any{}
			configs[protocol] = fields
		}
		fields[util.SharedCredentialField(protocol)] = newUUID
	}
	for key, fields := range configs {
		switch key {
		case "mixed", "socks", "http", "naive", "hysteria2":
			fields["password"] = common.Random(10)
		case "snell":
			fields["userkey"] = common.Random(32)
		case "tuic":
			fields["uuid"] = util.NewUUID()
			fields["password"] = common.Random(10)
		}
	}
	encoded, err := json.Marshal(configs)
	if err != nil {
		return "", nil, clientFieldErr("CONFIG_INVALID", "config", "client config cannot be encoded")
	}
	return newUUID, json.RawMessage(encoded), nil
}

func parseClientActionBody(raw json.RawMessage) (action string, params map[string]json.RawMessage, canonicalParams any, ce *ClientResourceError) {
	fields, ce := parseClientObject(raw)
	if ce != nil {
		return "", nil, nil, ce
	}
	for key := range fields {
		if key != "action" && key != "params" {
			return "", nil, nil, clientFieldErr("BAD_REQUEST", key, "unknown action request field")
		}
	}
	rawAction, ok := fields["action"]
	if !ok {
		return "", nil, nil, clientFieldErr("BAD_REQUEST", "action", "action is required")
	}
	if ce := rejectNullField("action", rawAction); ce != nil {
		return "", nil, nil, ce
	}
	if err := json.Unmarshal(rawAction, &action); err != nil {
		return "", nil, nil, clientFieldErr("BAD_REQUEST", "action", "action must be a string")
	}
	action = strings.TrimSpace(action)
	if action == "" {
		return "", nil, nil, clientFieldErr("BAD_REQUEST", "action", "action is required")
	}
	params = map[string]json.RawMessage{}
	if rawParams, ok := fields["params"]; ok {
		if ce := rejectNullField("params", rawParams); ce != nil {
			return "", nil, nil, ce
		}
		trimmed := bytes.TrimSpace(rawParams)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return "", nil, nil, clientFieldErr("BAD_REQUEST", "params", "params must be an object")
		}
		if err := json.Unmarshal(trimmed, &params); err != nil {
			return "", nil, nil, clientFieldErr("BAD_REQUEST", "params", "params must be an object")
		}
	}
	canonicalParams, err := canonicalClientJSON(raw)
	if err != nil {
		return "", nil, nil, clientFieldErr("BAD_REQUEST", "", "invalid JSON body")
	}
	// Hash only params (the action is part of the hash separately).
	if rawParams, ok := fields["params"]; ok {
		canonicalParams, _ = canonicalClientJSON(rawParams)
	} else {
		canonicalParams = map[string]any{}
	}
	return action, params, canonicalParams, nil
}

func (s *ClientResourceService) ClientAction(id uint, raw json.RawMessage, actor, idemRaw string) (*ClientWriteResult, *ClientResourceError) {
	if id == 0 {
		return nil, clientErr("INVALID_ID", "id must be a positive integer")
	}
	action, params, canonicalParams, ce := parseClientActionBody(raw)
	if ce != nil {
		return nil, ce
	}
	switch action {
	case "resetUsage", "rotateCredential", "kickSessions", "closeSession":
	default:
		return nil, clientFieldErr("INVALID_ACTION", "action", "unsupported client action")
	}
	db := database.GetDB()
	actorID, canonicalActor, ce := clientResourceActor(db, actor)
	if ce != nil {
		return nil, ce
	}
	key, ce := clientIdempotencyKeyFrom(idemRaw)
	if ce != nil {
		return nil, ce
	}
	hash := clientRequestHash("action", id, action, nil, canonicalParams)
	if stored, found, ce := replayClientIdempotencyIfExists(db, actorID, key, hash); ce != nil {
		return nil, ce
	} else if found {
		return clientDecodeActionResult(stored)
	}
	tx := db.Begin()
	if tx.Error != nil {
		return nil, clientDBError("begin action", tx.Error)
	}
	settled := false
	defer func() {
		if !settled {
			_ = tx.Rollback().Error
		}
	}()
	// Replay/conflict is checked before client existence or parameter parsing
	// of mutable state so a committed result survives later deletion/expiry.
	if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
		return nil, replayErr
	} else if found {
		return clientDecodeActionResult(stored)
	}
	if action == "kickSessions" || action == "closeSession" {
		if action == "closeSession" {
			if len(params) != 1 {
				return nil, clientFieldErr("INVALID_PARAMS", "sessionId", "closeSession requires params.sessionId")
			}
			rawID, ok := params["sessionId"]
			if !ok {
				return nil, clientFieldErr("INVALID_PARAMS", "sessionId", "closeSession requires params.sessionId")
			}
			sessionID, e := parseClientStringField("sessionId", rawID)
			if e != nil {
				return nil, e
			}
			if strings.TrimSpace(sessionID) == "" {
				return nil, clientFieldErr("INVALID_PARAMS", "sessionId", "sessionId must be a non-empty string")
			}
		} else if len(params) != 0 {
			return nil, clientFieldErr("INVALID_PARAMS", "params", "kickSessions params must be {}")
		}
		return nil, clientFieldErr("DEPENDENCY_UNAVAILABLE", "action", action+" requires the session index (09), which is not connected on this branch")
	}
	if len(params) != 0 {
		return nil, clientFieldErr("INVALID_PARAMS", "params", action+" params must be {}")
	}
	if clientActionBeforeRowLockHook != nil {
		clientActionBeforeRowLockHook()
	}
	clientPtr, err := lockClientResourceRow(tx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Recheck after waiting/failing the row lock so a concurrent same-key
			// result (including one whose target was later deleted) replays.
			if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
				return nil, replayErr
			} else if found {
				return clientDecodeActionResult(stored)
			}
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
		return nil, clientDBError("action load", err)
	}
	client := *clientPtr
	// Recheck after acquiring the target row lock: another same-key action may
	// have committed while this transaction waited on the row lock.
	if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
		return nil, replayErr
	} else if found {
		return clientDecodeActionResult(stored)
	}
	changes := map[string]any{}
	apply := ClientApply{State: "notRequired"}
	var coreReq CoreApplyRequest
	var coreHandle CoreApplyHandle
	var predictedVersion uint64
	hasCore := false
	switch action {
	case "resetUsage":
		if err := database.ResetClientUsage(tx, []uint{id}); err != nil {
			return nil, clientDBError("reset usage", err)
		}
		changes["resetUsage"] = true
		apply = ClientApply{State: "notRequired"}
	case "rotateCredential":
		newUUID, newConfig, ce := rotateClientCredentials(&client)
		if ce != nil {
			return nil, ce
		}
		res := tx.Model(&model.Client{}).Where("id = ?", id).Updates(map[string]any{
			"uuid":   newUUID,
			"config": []byte(newConfig),
		})
		if res.Error != nil {
			return nil, clientDBError("rotate credential", res.Error)
		}
		if res.RowsAffected == 0 {
			return nil, clientErr("CLIENT_NOT_FOUND", "client does not exist")
		}
		changes["credentialRotated"] = true
		inboundMap, err := loadClientInboundIDs(tx, []uint{id})
		if err != nil {
			return nil, clientDBError("rotate inbounds", err)
		}
		coreReq = clientCoreRequestForCredentialRotation(inboundMap[id])
		hasCore = true
	}
	result := &ClientWriteResult{ID: id, Changes: changes, Apply: apply}
	if ce := insertClientAudit(tx, canonicalActor, action, map[string]any{
		"id": id, "name": client.Name, "fields": clientFieldNames(changes),
	}); ce != nil {
		return nil, clientDBError("action audit", ce)
	}
	if hasCore {
		// Bind the predicted version under the existing 05 transaction state lock
		// (same PG advisory lock / SQLite write lock used by RegisterCoreApplyTx),
		// then persist the versioned pending result in the idempotency row before
		// RegisterCoreApplyTx remains the final DB operation before Commit.
		currentState, err := loadCoreApplyStateTx(tx, true)
		if err != nil {
			return nil, clientDBError("load core apply state", err)
		}
		if currentState.Version == ^uint64(0) {
			return nil, clientDBError("core apply version overflow", errors.New("core apply version overflow"))
		}
		expectedVersion := currentState.Version
		predictedVersion = expectedVersion + 1
		coreReq.ExpectedVersion = &expectedVersion
		result.Apply = ClientApply{State: "pending", Version: strconv.FormatUint(predictedVersion, 10)}
	}
	if err := insertClientIdempotency(tx, actorID, key, hash, "action", result); err != nil {
		if rbErr := clientRollbackTxOnce(tx, &settled); rbErr != nil {
			return nil, clientDBError("action idempotency rollback", errors.Join(err, rbErr))
		}
		replay, found, replayErr := clientLookupActionResult(db, actorID, key, hash)
		if found {
			if replayErr != nil {
				return nil, replayErr
			}
			return replay, nil
		}
		return nil, clientDBError("action idempotency save", err)
	}
	if hasCore {
		handle, ce := clientRegisterCoreApplyTx(tx, coreReq)
		if ce != nil {
			return nil, ce
		}
		if handle.Noop || handle.Version != predictedVersion {
			return nil, clientDBError("verify rotated core apply", fmt.Errorf("registered version %d does not match stored version %d", handle.Version, predictedVersion))
		}
		coreHandle = handle
	}
	commitCe, uncertain := clientCommitResourceTxOutcome(tx, "action")
	settled = true
	if uncertain {
		// Only a verifiable committed idempotency result confirms this outcome;
		// otherwise keep COMMIT_UNCERTAIN and do not publish or write again.
		if replay, found, replayErr := clientLookupActionResult(db, actorID, key, hash); found && replayErr == nil {
			return replay, nil
		}
		return nil, commitCe
	}
	if commitCe != nil {
		return nil, commitCe
	}
	touchClientResourceLastUpdate()
	if hasCore {
		result.Apply = clientApplyResultFromHandle(coreHandle)
	}
	return result, nil
}
