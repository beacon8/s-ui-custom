package service

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"
	"github.com/alireza0/s-ui/util/rateconv"

	"gorm.io/gorm"
)

// Test seams for legacy client save/import name and row-lock coordination.
var clientLegacySaveBeforeNameLockHook func(act string)
var clientLegacySaveAfterNameCheckHook func(act string)

type ClientService struct{}

const clientCurrentUsageExpr = "COALESCE((SELECT (cu.total_up - cu.base_up + cu.total_down - cu.base_down) FROM client_usage cu WHERE cu.client_id = clients.id), 0)"

func (s *ClientService) Get(id string) (*[]model.Client, error) {
	if id == "" {
		return s.GetAll()
	}
	return s.getById(id)
}

func (s *ClientService) getById(id string) (*[]model.Client, error) {
	db := database.GetDB()
	var client []model.Client
	err := db.Model(model.Client{}).Where("id in ?", strings.Split(id, ",")).Scan(&client).Error
	if err != nil {
		return nil, err
	}
	if err := projectClientData(db, client, true, ""); err != nil {
		return nil, err
	}
	if err := projectClientUsage(db, client); err != nil {
		return nil, err
	}
	enrichClientRuntime(client)

	return &client, nil
}

func (s *ClientService) GetAll() (*[]model.Client, error) {
	db := database.GetDB()
	var clients []model.Client
	err := db.Model(model.Client{}).
		Select(
			"id", "enable", "name", "desc", "group", "remark", "inbounds",
			"up", "down", "volume", "expiry", "created_at", "online_at",
			"max_conns", "ip_limit", "up_mbps", "down_mbps", "uuid",
			"dynamic_down_enabled", "dynamic_down_threshold_mbps",
			"dynamic_down_trigger_seconds", "dynamic_down_limit_mbps",
			"dynamic_down_limit_seconds", "total_up", "total_down",
		).
		Scan(&clients).Error
	if err != nil {
		return nil, err
	}
	if err := projectClientData(db, clients, false, ""); err != nil {
		return nil, err
	}
	if err := projectClientUsage(db, clients); err != nil {
		return nil, err
	}
	enrichClientRuntime(clients)
	return &clients, nil
}

// GetMaxConnsMap returns a map of client name -> max concurrent connections
// for all clients that have a positive connection limit configured.
func (s *ClientService) GetMaxConnsMap(db *gorm.DB) (map[string]int, error) {
	if db == nil {
		db = database.GetDB()
	}
	var rows []struct {
		Name     string
		MaxConns int
	}
	err := db.Model(model.Client{}).
		Select("name, max_conns").
		Where("max_conns > 0").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	limits := make(map[string]int, len(rows))
	for _, row := range rows {
		limits[row.Name] = row.MaxConns
	}
	return limits, nil
}

// GetIPLimitMap returns the distinct-IP limits by client name for all clients
// that have a positive limit.
func (s *ClientService) GetIPLimitMap(db *gorm.DB) (map[string]int, error) {
	if db == nil {
		db = database.GetDB()
	}
	var rows []struct {
		Name    string
		IPLimit int
	}
	err := db.Model(model.Client{}).
		Select("name, ip_limit").
		Where("ip_limit > 0").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	limits := make(map[string]int, len(rows))
	for _, row := range rows {
		limits[row.Name] = row.IPLimit
	}
	return limits, nil
}

func clientIPLimitPresent(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return true
	}
	_, present := fields["ipLimit"]
	return present
}

// preserveMissingIPLimit keeps the stored limit when a caller that predates
// the field omits it. Sending an explicit 0 clears it.
func (s *ClientService) preserveMissingIPLimit(tx *gorm.DB, client *model.Client, raw json.RawMessage) {
	if clientIPLimitPresent(raw) {
		return
	}
	var existing model.Client
	if err := tx.Select("id", "ip_limit").First(&existing, client.Id).Error; err == nil {
		client.IPLimit = existing.IPLimit
	}
}

// GetRateLimitsMap returns the non-zero bandwidth caps by client name. The
// query does not look at max_conns, so a client that only sets a rate is
// still loaded into the tracker.
func (s *ClientService) GetRateLimitsMap(db *gorm.DB) (map[string]core.UserRate, error) {
	if db == nil {
		db = database.GetDB()
	}
	var rows []struct {
		Name     string
		UpMbps   int
		DownMbps int
	}
	err := db.Model(model.Client{}).
		Select("name, up_mbps, down_mbps").
		Where("up_mbps > 0 OR down_mbps > 0").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	rates := make(map[string]core.UserRate, len(rows))
	for _, row := range rows {
		if int64(row.UpMbps) > rateconv.MaxMbps || int64(row.DownMbps) > rateconv.MaxMbps {
			return nil, common.NewErrorf("client %q rate exceeds the maximum of %d Mbps", row.Name, rateconv.MaxMbps)
		}
		rates[row.Name] = core.UserRate{UpMbps: row.UpMbps, DownMbps: row.DownMbps}
	}
	return rates, nil
}

func validateClientRates(client *model.Client) error {
	if client.UpMbps < 0 {
		client.UpMbps = 0
	}
	if client.DownMbps < 0 {
		client.DownMbps = 0
	}
	if int64(client.UpMbps) > rateconv.MaxMbps {
		return common.NewErrorf("upMbps must not exceed %d", rateconv.MaxMbps)
	}
	if int64(client.DownMbps) > rateconv.MaxMbps {
		return common.NewErrorf("downMbps must not exceed %d", rateconv.MaxMbps)
	}
	return nil
}

// clientRateFieldsPresent reports whether the request carried each rate field.
// An absent field must keep the stored value; an explicit 0 must clear it.
func clientRateFieldsPresent(raw json.RawMessage) (up, down bool) {
	if len(raw) == 0 {
		return true, true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return true, true
	}
	_, up = fields["upMbps"]
	_, down = fields["downMbps"]
	return
}

func (s *ClientService) preserveMissingRates(tx *gorm.DB, client *model.Client, raw json.RawMessage) {
	up, down := clientRateFieldsPresent(raw)
	if up && down {
		return
	}
	var existing model.Client
	if err := tx.Select("id", "up_mbps", "down_mbps").First(&existing, client.Id).Error; err != nil {
		return
	}
	if !up {
		client.UpMbps = existing.UpMbps
	}
	if !down {
		client.DownMbps = existing.DownMbps
	}
}

func (s *ClientService) preserveMissingRatesBulk(tx *gorm.DB, clients []*model.Client, data json.RawMessage) {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil || len(raws) != len(clients) {
		return
	}
	type presence struct{ up, down bool }
	pres := make(map[uint]presence, len(clients))
	missing := make([]uint, 0, len(clients))
	for i, client := range clients {
		up, down := clientRateFieldsPresent(raws[i])
		if up && down {
			continue
		}
		pres[client.Id] = presence{up: up, down: down}
		missing = append(missing, client.Id)
	}
	if len(missing) == 0 {
		return
	}
	var rows []model.Client
	if err := tx.Select("id", "up_mbps", "down_mbps").Where("id IN ?", missing).Find(&rows).Error; err != nil {
		return
	}
	old := make(map[uint]model.Client, len(rows))
	for _, row := range rows {
		old[row.Id] = row
	}
	for _, client := range clients {
		p, ok := pres[client.Id]
		if !ok {
			continue
		}
		existing, ok := old[client.Id]
		if !ok {
			continue
		}
		if !p.up {
			client.UpMbps = existing.UpMbps
		}
		if !p.down {
			client.DownMbps = existing.DownMbps
		}
	}
}

// clientDynamicFieldsPresent reports whether the request carried any field of
// the dynamic download policy. The policy is one group: callers that predate it
// omit all five fields and must keep the stored rule, while a caller that sends
// one of them owns the whole rule.
func clientDynamicFieldsPresent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return true
	}
	for _, key := range []string{
		"dynamicDownEnabled",
		"dynamicDownThresholdMbps",
		"dynamicDownTriggerSeconds",
		"dynamicDownLimitMbps",
		"dynamicDownLimitSeconds",
	} {
		if _, ok := fields[key]; ok {
			return true
		}
	}
	return false
}

func (s *ClientService) preserveMissingDynamicRule(tx *gorm.DB, client *model.Client, raw json.RawMessage) {
	if clientDynamicFieldsPresent(raw) {
		return
	}
	var existing model.Client
	if err := tx.Select("id", "dynamic_down_enabled", "dynamic_down_threshold_mbps", "dynamic_down_trigger_seconds", "dynamic_down_limit_mbps", "dynamic_down_limit_seconds").First(&existing, client.Id).Error; err != nil {
		return
	}
	applyDynamicRule(client, dynamicRuleOf(&existing))
}

func (s *ClientService) preserveMissingDynamicRuleBulk(tx *gorm.DB, clients []*model.Client, data json.RawMessage) {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil || len(raws) != len(clients) {
		return
	}
	missing := make([]uint, 0, len(clients))
	missingSet := make(map[uint]bool, len(clients))
	for i, client := range clients {
		if !clientDynamicFieldsPresent(raws[i]) {
			missing = append(missing, client.Id)
			missingSet[client.Id] = true
		}
	}
	if len(missing) == 0 {
		return
	}
	var rows []model.Client
	if err := tx.Select("id", "dynamic_down_enabled", "dynamic_down_threshold_mbps", "dynamic_down_trigger_seconds", "dynamic_down_limit_mbps", "dynamic_down_limit_seconds").Where("id IN ?", missing).Find(&rows).Error; err != nil {
		return
	}
	old := make(map[uint]model.Client, len(rows))
	for _, row := range rows {
		old[row.Id] = row
	}
	for _, client := range clients {
		if !missingSet[client.Id] {
			continue
		}
		if existing, ok := old[client.Id]; ok {
			applyDynamicRule(client, dynamicRuleOf(&existing))
		}
	}
}

// validateClientName rejects empty names and globally duplicate names,
// then stores the trimmed name back on the client.
func (s *ClientService) validateClientName(tx *gorm.DB, client *model.Client) error {
	name := strings.TrimSpace(client.Name)
	if name == "" {
		return common.NewError("client name must not be empty")
	}
	query := tx.Model(model.Client{}).Where("name = ?", name)
	if client.Id != 0 {
		query = query.Where("id != ?", client.Id)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return common.NewErrorf("client name %q is already in use", name)
	}
	client.Name = name
	return nil
}

func validateClientNameWithExisting(client *model.Client, existing map[string][]uint, excludeOwnID bool) error {
	name := strings.TrimSpace(client.Name)
	if name == "" {
		return common.NewError("client name must not be empty")
	}
	for _, id := range existing[name] {
		if excludeOwnID && id == client.Id {
			continue
		}
		return common.NewErrorf("client name %q is already in use", name)
	}
	client.Name = name
	return nil
}

func (s *ClientService) loadClientNameIDs(tx *gorm.DB, clients []*model.Client) (map[string][]uint, error) {
	names := make([]string, 0, len(clients))
	seen := make(map[string]bool, len(clients))
	for _, client := range clients {
		if client == nil {
			continue
		}
		name := strings.TrimSpace(client.Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	out := make(map[string][]uint, len(names))
	for start := 0; start < len(names); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(names) {
			end = len(names)
		}
		var rows []struct {
			ID   uint
			Name string
		}
		if err := tx.Model(&model.Client{}).Select("id, name").Where("name IN ?", names[start:end]).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.Name] = append(out[row.Name], row.ID)
		}
	}
	return out, nil
}

func loadExistingClientIDs(tx *gorm.DB, ids []uint) (map[uint]bool, error) {
	out := make(map[uint]bool, len(ids))
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		var found []uint
		if err := tx.Model(&model.Client{}).Where("id IN ?", ids[start:end]).Pluck("id", &found).Error; err != nil {
			return nil, err
		}
		for _, id := range found {
			out[id] = true
		}
	}
	return out, nil
}

// lockManagedClientRenameSharedTx detects actual renames of exclusively bound
// legacy clients and coordinates them with route-config/manual-rule writers.
// It runs after client row/name locks and outbound row locks and acquires the
// route-config shared lock at most once; unbound or unchanged-name edits do not
// take it.
func lockManagedClientRenameSharedTx(tx *gorm.DB, incoming []*model.Client) error {
	if len(incoming) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(incoming))
	byID := make(map[uint]*model.Client, len(incoming))
	for _, c := range incoming {
		if c == nil || c.Id == 0 {
			continue
		}
		ids = append(ids, c.Id)
		byID[c.Id] = c
	}
	ids = normalizeUintList(ids)
	if len(ids) == 0 {
		return nil
	}
	currentNames, err := loadClientNamesByIDsTx(tx, ids)
	if err != nil {
		return err
	}
	bindings, err := GetBindingByClientIDs(tx, ids)
	if err != nil {
		return err
	}
	type renamedBound struct {
		client *model.Client
		outID  uint
	}
	var renames []renamedBound
	outIDs := make([]uint, 0)
	for _, id := range ids {
		oldName, ok := currentNames[id]
		if !ok {
			continue
		}
		c := byID[id]
		if c == nil || strings.TrimSpace(c.Name) == oldName {
			continue
		}
		if outID, bound := bindings[id]; bound {
			renames = append(renames, renamedBound{client: c, outID: outID})
			outIDs = append(outIDs, outID)
		}
	}
	if len(renames) == 0 {
		return nil
	}
	locked, err := lockOutboundRowsByIDsTx(tx, outIDs)
	if err != nil {
		return err
	}
	if err := lockRouteConfigSharedTx(tx); err != nil {
		return err
	}
	tagOwner := make(map[string]string, len(renames))
	boundUsers := make(map[string]string, len(renames))
	for _, rename := range renames {
		outbound, ok := locked[rename.outID]
		if !ok {
			return common.NewErrorf("exclusive outbound %d does not exist", rename.outID)
		}
		newName := strings.TrimSpace(rename.client.Name)
		tagOwner[outbound.Tag] = newName
		boundUsers[newName] = outbound.Tag
	}
	return validateProspectiveBindingsAgainstStoredRoute(tx, tagOwner, boundUsers)
}

func beginLegacyClientEdit(db *gorm.DB, data json.RawMessage) (func(), bool, *ClientResourceError) {
	var client model.Client
	if err := json.Unmarshal(data, &client); err != nil {
		// Let Save report its normal validation error in the transaction.
		return lockLegacyStatsReset(), false, nil
	}
	return beginDefaultTrafficResetIf(db, func() (bool, *ClientResourceError) {
		reset, err := legacyResetRequested(db, &client)
		if database.IsNotFound(err) {
			return false, nil // The edit transaction reports the missing client.
		}
		if err != nil {
			return false, clientDBError("check legacy client reset", err)
		}
		return reset, nil
	})
}

// Save is the transaction-level client writer. ConfigService passes its
// pre-transaction settlement decision to save for legacy edits.
func (s *ClientService) Save(tx *gorm.DB, act string, data json.RawMessage, hostname string) ([]uint, error) {
	return s.save(tx, act, data, hostname, true)
}

func (s *ClientService) save(tx *gorm.DB, act string, data json.RawMessage, hostname string, legacyResetPrepared bool) ([]uint, error) {
	var err error
	var inboundIds []uint

	switch act {
	case "new", "edit":
		var client model.Client
		err = json.Unmarshal(data, &client)
		if err != nil {
			return nil, err
		}
		if act == "new" && client.Id != 0 {
			return nil, common.NewError("new client must not carry an id; use edit to change an existing client")
		}
		if act == "edit" && client.Id == 0 {
			return nil, common.NewError("client id is required for edit")
		}
		if act == "edit" {
			if _, lockErr := lockClientResourceRow(tx, client.Id, "id"); lockErr != nil {
				if database.IsNotFound(lockErr) {
					return nil, common.NewErrorf("client #%d no longer exists", client.Id)
				}
				return nil, lockErr
			}
		}
		if clientLegacySaveBeforeNameLockHook != nil {
			clientLegacySaveBeforeNameLockHook(act)
		}
		if err = LockClientName(tx, client.Name); err != nil {
			return nil, err
		}
		if err = s.validateClientName(tx, &client); err != nil {
			return nil, err
		}
		if clientLegacySaveAfterNameCheckHook != nil {
			clientLegacySaveAfterNameCheckHook(act)
		}
		if act == "edit" {
			if err = lockManagedClientRenameSharedTx(tx, []*model.Client{&client}); err != nil {
				return nil, err
			}
		}
		var resetUsage bool
		if act == "edit" {
			s.preserveMissingRates(tx, &client, data)
			s.preserveMissingDynamicRule(tx, &client, data)
			s.preserveMissingUUID(tx, &client, data)
			resetUsage, err = legacyResetRequested(tx, &client)
			if err != nil {
				return nil, err
			}
			if resetUsage {
				if !legacyResetPrepared {
					return nil, clientErr("DB_BUSY", "the client edit now requires a traffic reset; retry the edit")
				}
				if resetErr := checkLegacyStatsReset(); resetErr != nil {
					return nil, resetErr
				}
			}
		} else if strings.TrimSpace(client.UUID) == "" {
			client.UUID = util.NewUUID()
		}
		if err = normalizeUnifiedUUID(&client); err != nil {
			return nil, err
		}
		if act == "new" {
			if err = fillMissingUnifiedCredential(&client); err != nil {
				return nil, err
			}
		}
		if client.MaxConns < 0 {
			client.MaxConns = 0
		}
		if client.IPLimit < 0 {
			client.IPLimit = 0
		}
		if act == "edit" {
			s.preserveMissingIPLimit(tx, &client, data)
		}
		if err = validateClientRates(&client); err != nil {
			return nil, err
		}
		if err = validateDynamicRule(dynamicRuleOf(&client)); err != nil {
			return nil, err
		}
		if err = setConfigIdentity(&client); err != nil {
			return nil, err
		}
		err = s.updateLinksWithFixedInbounds(tx, []*model.Client{&client}, hostname)
		if err != nil {
			return nil, err
		}
		if act == "edit" {
			// Find changed inbounds
			inboundIds, err = s.findInboundsChanges(tx, &client, false)
			if err != nil {
				return nil, err
			}
			// Preserve managed timestamps (immutable createdAt, stats-managed onlineAt)
			s.preserveServerOwnedFields(tx, &client)
		} else {
			client.CreatedAt = time.Now().Unix()
			inboundIds, err = parseClientInboundIDs(client.Inbounds)
			if err != nil {
				return nil, err
			}
		}
		err = tx.Omit("inbounds", "up", "down", "total_up", "total_down", "online_at").Save(&client).Error
		if err != nil {
			return nil, err
		}
		if err = saveClientInboundRelations(tx, []*model.Client{&client}); err != nil {
			return nil, err
		}
		if act == "edit" && resetUsage {
			if err = database.ResetClientUsage(tx, []uint{client.Id}); err != nil {
				return nil, err
			}
		} else if act == "new" {
			if err = database.EnsureClientUsageForClients(tx, []uint{client.Id}); err != nil {
				return nil, err
			}
		}
	case "addbulk":
		return s.saveClientAddBulk(tx, data, hostname, true)
	case "editbulk":
		// The limits dialog sends a field-level object; older callers (and the
		// inbound add/remove actions) still send a full client array.
		if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '{' {
			return s.bulkEditPartial(tx, trimmed)
		}
		var clients []*model.Client
		err = json.Unmarshal(data, &clients)
		if err != nil {
			return nil, err
		}
		seenIds := make(map[uint]bool, len(clients))
		ids := make([]uint, 0, len(clients))
		for i, client := range clients {
			if client == nil {
				return nil, common.NewErrorf("editbulk client #%d is empty", i+1)
			}
			// GORM's Save would insert a missing row. A bulk edit must only
			// touch clients that still exist, otherwise a user deleted in
			// another tab would be resurrected by a stale selection.
			if client.Id == 0 {
				return nil, common.NewErrorf("client id is required for bulk edit")
			}
			if seenIds[client.Id] {
				return nil, common.NewErrorf("duplicate client id %d in request", client.Id)
			}
			seenIds[client.Id] = true
			ids = append(ids, client.Id)
		}
		if err = lockClientResourceRows(tx, ids); err != nil {
			return nil, err
		}
		if clientLegacySaveBeforeNameLockHook != nil {
			clientLegacySaveBeforeNameLockHook(act)
		}
		if err = LockClientName(tx, ""); err != nil {
			return nil, err
		}
		s.preserveMissingRatesBulk(tx, clients, data)
		s.preserveMissingDynamicRuleBulk(tx, clients, data)
		s.preserveMissingUUIDBulk(tx, clients, data)
		existingIDs, err := loadExistingClientIDs(tx, ids)
		if err != nil {
			return nil, err
		}
		existingNames, err := s.loadClientNameIDs(tx, clients)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, len(clients))
		for _, client := range clients {
			if !existingIDs[client.Id] {
				return nil, common.NewErrorf("client %q no longer exists", client.Name)
			}
			if err = validateClientNameWithExisting(client, existingNames, true); err != nil {
				return nil, err
			}
			if client.MaxConns < 0 {
				client.MaxConns = 0
			}
			if client.IPLimit < 0 {
				client.IPLimit = 0
			}
			if err = validateClientRates(client); err != nil {
				return nil, err
			}
			if err = validateDynamicRule(dynamicRuleOf(client)); err != nil {
				return nil, err
			}
			if err = normalizeUnifiedUUID(client); err != nil {
				return nil, err
			}
			if seen[client.Name] {
				return nil, common.NewErrorf("duplicate client name %q in request", client.Name)
			}
			seen[client.Name] = true
			changedInboundIds, err := s.findInboundsChanges(tx, client, true)
			if err != nil {
				return nil, err
			}
			if err = setConfigIdentity(client); err != nil {
				return nil, err
			}
			s.preserveServerOwnedFields(tx, client)
			if len(changedInboundIds) > 0 {
				inboundIds = common.UnionUintArray(inboundIds, changedInboundIds)
			}
		}
		if clientLegacySaveAfterNameCheckHook != nil {
			clientLegacySaveAfterNameCheckHook(act)
		}
		if err = lockManagedClientRenameSharedTx(tx, clients); err != nil {
			return nil, err
		}
		if len(inboundIds) > 0 {
			err = s.updateLinksWithFixedInbounds(tx, clients, hostname)
			if err != nil {
				return nil, err
			}
		}
		err = tx.Omit("inbounds", "up", "down", "total_up", "total_down", "online_at").Save(clients).Error
		if err != nil {
			return nil, err
		}
		if err = saveClientInboundRelations(tx, clients); err != nil {
			return nil, err
		}
		editedIDs := make([]uint, 0, len(clients))
		for _, c := range clients {
			editedIDs = append(editedIDs, c.Id)
		}
		if err = database.EnsureClientUsageForClients(tx, editedIDs); err != nil {
			return nil, err
		}
	default:
		return nil, common.NewErrorf("unknown action: %s", act)
	}

	return inboundIds, nil
}

// saveClientAddBulk is shared by legacy ConfigService.Save addbulk and real
// imports. Import holds the name lock around its whole transaction, so it
// calls this with lockName=false to avoid taking the same advisory lock twice.
func (s *ClientService) saveClientAddBulk(tx *gorm.DB, data json.RawMessage, hostname string, lockName bool) ([]uint, error) {
	var err error
	var inboundIds []uint
	var clients []*model.Client
	if err = json.Unmarshal(data, &clients); err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	if lockName {
		if clientLegacySaveBeforeNameLockHook != nil {
			clientLegacySaveBeforeNameLockHook("addbulk")
		}
		if err = LockClientName(tx, ""); err != nil {
			return nil, err
		}
	}
	existingNames, err := s.loadClientNameIDs(tx, clients)
	if err != nil {
		return nil, err
	}
	// Every client is validated before any of them is written, so the
	// batch has to be checked against itself as well as against the table.
	seen := make(map[string]bool, len(clients))
	for i, client := range clients {
		if client == nil {
			return nil, common.NewErrorf("addbulk client #%d is empty", i+1)
		}
		if client.Id != 0 {
			return nil, common.NewErrorf("addbulk client #%d must not carry an id; new clients cannot overwrite existing rows", i+1)
		}
		if err = validateClientNameWithExisting(client, existingNames, false); err != nil {
			return nil, err
		}
		if client.MaxConns < 0 {
			client.MaxConns = 0
		}
		if client.IPLimit < 0 {
			client.IPLimit = 0
		}
		if err = validateClientRates(client); err != nil {
			return nil, err
		}
		if err = validateDynamicRule(dynamicRuleOf(client)); err != nil {
			return nil, err
		}
		if strings.TrimSpace(client.UUID) == "" {
			client.UUID = util.NewUUID()
		}
		if err = normalizeUnifiedUUID(client); err != nil {
			return nil, err
		}
		if err = fillMissingUnifiedCredential(client); err != nil {
			return nil, err
		}
		if seen[client.Name] {
			return nil, common.NewErrorf("duplicate client name %q in request", client.Name)
		}
		seen[client.Name] = true
		if err = setConfigIdentity(client); err != nil {
			return nil, err
		}
		client.CreatedAt = now
		var ids []uint
		if ids, err = parseClientInboundIDs(client.Inbounds); err != nil {
			return nil, err
		}
		inboundIds = common.UnionUintArray(inboundIds, ids)
	}
	if lockName && clientLegacySaveAfterNameCheckHook != nil {
		clientLegacySaveAfterNameCheckHook("addbulk")
	}
	err = s.updateLinksWithFixedInbounds(tx, clients, hostname)
	if err != nil {
		return nil, err
	}
	err = tx.Omit("inbounds", "up", "down", "total_up", "total_down", "online_at").Save(clients).Error
	if err != nil {
		return nil, err
	}
	if err = saveClientInboundRelations(tx, clients); err != nil {
		return nil, err
	}
	newIDs := make([]uint, 0, len(clients))
	for _, c := range clients {
		newIDs = append(newIDs, c.Id)
	}
	if err = database.EnsureClientUsageForClients(tx, newIDs); err != nil {
		return nil, err
	}
	return inboundIds, nil
}

// bulkClientEdit is the field-level editbulk payload. Absent limit fields keep
// the stored value, an explicit 0 clears the limit, and addDays/addVolume are
// applied to the value read inside the same transaction.
type bulkClientEdit struct {
	Ids         []uint           `json:"ids"`
	AddDays     int64            `json:"addDays"`
	AddVolume   int64            `json:"addVolume"` // GB
	MaxConns    *int             `json:"maxConns"`
	IPLimit     *int             `json:"ipLimit"`
	UpMbps      *int             `json:"upMbps"`
	DownMbps    *int             `json:"downMbps"`
	Enable      *bool            `json:"enable"`
	DynamicDown *bulkDynamicDown `json:"dynamicDown"`
}

// bulkDynamicDown expresses the three intents of the bulk dialog: omitted means
// keep each client's policy; enabled=true replaces it with the given full rule;
// enabled=false releases any running temporary cap.
type bulkDynamicDown struct {
	Enabled        bool `json:"enabled"`
	ThresholdMbps  int  `json:"thresholdMbps"`
	TriggerSeconds int  `json:"triggerSeconds"`
	LimitMbps      int  `json:"limitMbps"`
	LimitSeconds   int  `json:"limitSeconds"`
}

func (d *bulkDynamicDown) rule() DynamicDownRule {
	return DynamicDownRule{
		Enabled:        d.Enabled,
		ThresholdMbps:  d.ThresholdMbps,
		TriggerSeconds: d.TriggerSeconds,
		LimitMbps:      d.LimitMbps,
		LimitSeconds:   d.LimitSeconds,
	}
}

const (
	maxBulkAddDays = 36500     // 100 years
	maxBulkAddGB   = 1_000_000 // keeps the byte conversion inside int64
)

// bulkEditPartial updates only the fields the administrator filled in. Reading
// and writing each row inside one transaction means a renewal saved by another
// window between opening the dialog and saving is kept, instead of being
// overwritten by a stale full-record copy.
func (s *ClientService) bulkEditPartial(tx *gorm.DB, data json.RawMessage) ([]uint, error) {
	var req bulkClientEdit
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, err
	}
	if err := applyLegacyBulkEditPartial(tx, req); err != nil {
		return nil, err
	}
	return nil, nil
}

// clientDeleteIDs normalizes the single-id and bulk-id payloads used by the
// clients delete actions.
func clientDeleteIDs(act string, data json.RawMessage) ([]uint, error) {
	if act == "del" {
		var id uint
		if err := json.Unmarshal(data, &id); err != nil {
			return nil, err
		}
		return []uint{id}, nil
	}
	var ids []uint
	if err := json.Unmarshal(data, &ids); err != nil {
		return nil, err
	}
	return ids, nil
}

// DeleteClients removes clients together with the outbounds and top-level
// auth_user routes that were generated for them. A route is only removed when
// every auth_user it names is being deleted and its outbound is the generated
// out-<client> tag; shared or conditional rules are left untouched. The second
// return value reports whether the running core must be restarted because its
// route/outbound set changed.
func (s *ClientService) DeleteClients(tx *gorm.DB, ids []uint) ([]uint, bool, error) {
	inboundIds, changed, _, err := s.deleteClientsTrace(tx, ids)
	return inboundIds, changed, err
}

// deleteClientsTrace is DeleteClients plus the exact outbound tags removed
// from the running core set in this transaction, so hot route apply can drop
// only those tags.
func (s *ClientService) deleteClientsTrace(tx *gorm.DB, ids []uint) ([]uint, bool, []string, error) {
	var inboundIds []uint
	if len(ids) == 0 {
		return inboundIds, false, nil, nil
	}
	// Keep the IN list below SQLite's bound-variable limit; a select-all across
	// many pages can legitimately exceed it.
	const deleteChunk = 400
	var clients []model.Client
	for start := 0; start < len(ids); start += deleteChunk {
		end := start + deleteChunk
		if end > len(ids) {
			end = len(ids)
		}
		var batch []model.Client
		if err := tx.Where("id in ?", ids[start:end]).Find(&batch).Error; err != nil {
			return nil, false, nil, err
		}
		clients = append(clients, batch...)
	}
	if len(clients) == 0 {
		return inboundIds, false, nil, nil
	}
	names := make(map[string]bool, len(clients))
	clientIDs := make([]uint, 0, len(clients))
	for _, client := range clients {
		names[client.Name] = true
		clientIDs = append(clientIDs, client.Id)
	}
	inboundByClient, err := loadClientInboundIDs(tx, clientIDs)
	if err != nil {
		return nil, false, nil, err
	}
	for _, ids := range inboundByClient {
		inboundIds = common.UnionUintArray(inboundIds, ids)
	}

	changed, removedOutboundTags, err := deleteClientResources(tx, names, clientIDs)
	if err != nil {
		return nil, false, nil, err
	}
	for start := 0; start < len(ids); start += deleteChunk {
		end := start + deleteChunk
		if end > len(ids) {
			end = len(ids)
		}
		if err = tx.Where("id in ?", ids[start:end]).Delete(model.Client{}).Error; err != nil {
			return nil, false, nil, err
		}
	}
	if err = deleteClientInbounds(tx, ids); err != nil {
		return nil, false, nil, err
	}
	if err = database.DeleteClientUsage(tx, ids); err != nil {
		return nil, false, nil, err
	}
	if err = DeleteClientSubscriptions(tx, ids); err != nil {
		return nil, false, nil, err
	}
	return inboundIds, changed, removedOutboundTags, nil
}

func authUserNames(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err == nil {
		return names
	}
	var name string
	if err := json.Unmarshal(raw, &name); err == nil && name != "" {
		return []string{name}
	}
	return nil
}

func routeFinal(route map[string]json.RawMessage) string {
	raw, ok := route["final"]
	if !ok {
		return ""
	}
	var final string
	if json.Unmarshal(raw, &final) != nil {
		return ""
	}
	return final
}

// preserveServerOwnedFields restores the columns the panel maintains itself.
// The traffic counters matter as much as the timestamps: the stats job writes
// up/down every ten seconds, so a stale form would roll them back.
func (s *ClientService) preserveServerOwnedFields(tx *gorm.DB, client *model.Client) {
	// Usage and online time live in client_usage now; this only keeps the
	// immutable createdAt column. Server-owned columns are also omitted from
	// the Save calls so a stale form can never write legacy counters back.
	var existing model.Client
	if err := tx.Model(model.Client{}).Select("created_at").Where("id = ?", client.Id).First(&existing).Error; err != nil {
		return
	}
	client.CreatedAt = existing.CreatedAt
}

func linkRemark(prefix bool, remark string) string {
	if !prefix {
		return ""
	}
	return remark
}

func clientNameJSON(name string) json.RawMessage {
	encoded, err := json.Marshal(name)
	if err != nil {
		// json.Marshal of a string cannot fail, but never emit broken JSON.
		return json.RawMessage(`""`)
	}
	return json.RawMessage(encoded)
}

func (s *ClientService) updateLinksWithFixedInbounds(tx *gorm.DB, clients []*model.Client, hostname string) error {
	// Local links are generated on read from client_inbounds. Persisted links
	// keep only external/sub entries so no hostname from a request becomes a
	// stored address and an inbound edit never rewrites every client row.
	for _, client := range clients {
		links, err := stripLocalLinks(client.Links)
		if err != nil {
			return err
		}
		client.Links = links
	}
	return nil
}

func (s *ClientService) UpdateClientsOnInboundAdd(tx *gorm.DB, initIds string, inboundId uint, hostname string) error {
	if strings.TrimSpace(initIds) == "" {
		return nil
	}
	parts := strings.Split(initIds, ",")
	ids := make([]uint, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return common.NewError("invalid client id: ", part)
		}
		ids = append(ids, uint(id))
	}
	return appendInboundToClients(tx, ids, inboundId)
}

func (s *ClientService) UpdateClientsOnInboundDelete(tx *gorm.DB, id uint, tag string) error {
	return deleteInboundRelations(tx, id)
}

// UpdateLinksByInboundChange is kept as the call-site contract for inbound,
// TLS, relay and remark changes. Local links are generated on read, so no
// client row is rewritten here.
func (s *ClientService) UpdateLinksByInboundChange(tx *gorm.DB, inbounds *[]model.Inbound, hostname string, oldTag string) error {
	return nil
}

const (
	clientResetDelayNoPeriodicCondition = "enable = true AND delay_start = true AND auto_reset = false AND " + clientCurrentUsageExpr + " > 0"
	clientResetDelayPeriodicCondition   = "enable = true AND delay_start = true AND auto_reset = true AND " + clientCurrentUsageExpr + " > 0"
	clientPeriodicResetCondition        = "delay_start = false AND auto_reset = true AND reset_days > 0 AND next_reset < ?"
	clientExpiredCondition              = "expiry > 0 AND expiry < ?"
	clientDepleteCondition              = "enable = true AND ((volume > 0 AND " + clientCurrentUsageExpr + " > volume) OR (" + clientExpiredCondition + "))"
	clientDepleteWhileResetBlocked      = clientDepleteCondition + " AND (NOT COALESCE((" + clientPeriodicResetCondition + "), false) OR (" + clientExpiredCondition + "))"
	clientResetCandidateCondition       = "(enable = true AND delay_start = true AND " + clientCurrentUsageExpr + " > 0) OR (" + clientPeriodicResetCondition + ")"
	clientDepleteCandidateCondition     = clientResetCandidateCondition + " OR (" + clientDepleteCondition + ")"
)

func clientDBInTransaction(db *gorm.DB) bool {
	if db == nil || db.Statement == nil {
		return false
	}
	_, ok := db.Statement.ConnPool.(gorm.TxCommitter)
	return ok
}

func clientRowsAffectedMismatch() *ClientResourceError {
	return clientErr("DB_ERROR", "database operation failed; no changes were committed")
}

func loadClientCandidateIDs(tx *gorm.DB, condition string, args ...any) ([]uint, *ClientResourceError) {
	var ids []uint
	if err := tx.Model(&model.Client{}).Where(condition, args...).Order("id ASC").Pluck("id", &ids).Error; err != nil {
		return nil, clientDBError("clients candidates", err)
	}
	return ids, nil
}

func loadLockedClientRows(tx *gorm.DB, lockedIDs []uint, columns, condition string, args ...any) ([]model.Client, *ClientResourceError) {
	var rows []model.Client
	for start := 0; start < len(lockedIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(lockedIDs) {
			end = len(lockedIDs)
		}
		var batch []model.Client
		query := tx.Model(&model.Client{}).
			Select(columns).
			Where("id IN ?", lockedIDs[start:end]).
			Where(condition, args...).
			Order("id ASC")
		if err := query.Find(&batch).Error; err != nil {
			return nil, clientDBError("clients load after lock", err)
		}
		rows = append(rows, batch...)
	}
	return rows, nil
}

func updateClientRowsByID(tx *gorm.DB, ids []uint, fields map[string]any, op string) *ClientResourceError {
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		result := tx.Model(&model.Client{}).Where("id IN ?", ids[start:end]).UpdateColumns(fields)
		if result.Error != nil {
			return clientDBError(op, result.Error)
		}
		if result.RowsAffected != int64(end-start) {
			return clientRowsAffectedMismatch()
		}
	}
	return nil
}

func insertClientChanges(tx *gorm.DB, changes []model.Changes, op string) *ClientResourceError {
	if len(changes) == 0 {
		return nil
	}
	// Keep every audit batch inside the caller's transaction. Without
	// SkipDefaultTransaction, CreateInBatches opens a nested savepoint when
	// there is more than one batch.
	result := tx.Session(&gorm.Session{SkipDefaultTransaction: true}).CreateInBatches(&changes, dataQueryChunk)
	if result.Error != nil {
		return clientDBError(op, result.Error)
	}
	if result.RowsAffected != int64(len(changes)) {
		return clientRowsAffectedMismatch()
	}
	return nil
}

type clientResetTxResult struct {
	inboundIDs       []uint
	changed          bool
	periodicDeferred bool
}

// resetClientsLocked updates only the columns owned by the reset action for
// rows already locked by the caller. Callers re-read the locked rows with new
// statements and pass their exact IDs; no whole-row Save can overwrite a
// concurrent edit or revive a deleted row.
func (s *ClientService) resetClientsLocked(tx *gorm.DB, dt int64, lockedIDs []uint, periodicBlocked *ClientResourceError, deferPeriodic bool) (clientResetTxResult, *ClientResourceError) {
	var result clientResetTxResult
	if len(lockedIDs) == 0 {
		return result, nil
	}

	delayNoPeriodic, ce := loadLockedClientRows(tx, lockedIDs, "id, name, enable", clientResetDelayNoPeriodicCondition)
	if ce != nil {
		return result, ce
	}
	delayPeriodic, ce := loadLockedClientRows(tx, lockedIDs, "id, name, enable", clientResetDelayPeriodicCondition)
	if ce != nil {
		return result, ce
	}
	periodic, ce := loadLockedClientRows(tx, lockedIDs, "id, name, enable", clientPeriodicResetCondition, dt)
	if ce != nil {
		return result, ce
	}
	if len(periodic) > 0 && periodicBlocked != nil {
		if !deferPeriodic {
			return result, periodicBlocked
		}
		periodic = nil
		result.periodicDeferred = true
	}

	var delayNoPeriodicIDs, delayPeriodicIDs, periodicIDs, reenabledIDs []uint
	changes := make([]model.Changes, 0, len(delayNoPeriodic)+len(delayPeriodic)+len(periodic))
	for _, client := range delayNoPeriodic {
		delayNoPeriodicIDs = append(delayNoPeriodicIDs, client.Id)
		changes = append(changes, model.Changes{
			DateTime: dt,
			Actor:    "ResetJob",
			Key:      "clients",
			Action:   "reset",
			Obj:      clientNameJSON(client.Name),
		})
	}
	for _, client := range delayPeriodic {
		delayPeriodicIDs = append(delayPeriodicIDs, client.Id)
		changes = append(changes, model.Changes{
			DateTime: dt,
			Actor:    "ResetJob",
			Key:      "clients",
			Action:   "reset",
			Obj:      clientNameJSON(client.Name),
		})
	}
	for _, client := range periodic {
		periodicIDs = append(periodicIDs, client.Id)
		if !client.Enable {
			reenabledIDs = append(reenabledIDs, client.Id)
		}
		changes = append(changes, model.Changes{
			DateTime: dt,
			Actor:    "ResetJob",
			Key:      "clients",
			Action:   "reset",
			Obj:      clientNameJSON(client.Name),
		})
	}

	inboundIDs := make([]uint, 0)
	if len(reenabledIDs) > 0 {
		reenabledInbounds, err := loadClientInboundIDs(tx, reenabledIDs)
		if err != nil {
			return result, clientDBError("reset clients load inbounds", err)
		}
		for _, ids := range reenabledInbounds {
			inboundIDs = append(inboundIDs, ids...)
		}
	}

	if len(delayNoPeriodicIDs) > 0 {
		if ce := updateClientRowsByID(tx, delayNoPeriodicIDs, map[string]any{
			"expiry":      gorm.Expr("? + reset_days * 86400", dt),
			"delay_start": false,
		}, "reset clients delay start"); ce != nil {
			return result, ce
		}
	}
	if len(delayPeriodicIDs) > 0 {
		if ce := updateClientRowsByID(tx, delayPeriodicIDs, map[string]any{
			"next_reset":  gorm.Expr("? + reset_days * 86400", dt),
			"delay_start": false,
		}, "reset clients delay periodic"); ce != nil {
			return result, ce
		}
	}
	if len(periodicIDs) > 0 {
		if ce := updateClientRowsByID(tx, periodicIDs, map[string]any{
			"next_reset": gorm.Expr("? + reset_days * 86400", dt),
		}, "reset clients periodic"); ce != nil {
			return result, ce
		}
		if len(reenabledIDs) > 0 {
			if ce := updateClientRowsByID(tx, reenabledIDs, map[string]any{"enable": true}, "reset clients reenable"); ce != nil {
				return result, ce
			}
		}
		if err := database.ResetClientUsage(tx, periodicIDs); err != nil {
			return result, clientDBError("reset clients usage", err)
		}
	}
	if ce := insertClientChanges(tx, changes, "reset clients audit"); ce != nil {
		return result, ce
	}
	result.inboundIDs = normalizeUintList(inboundIDs)
	result.changed = len(changes) > 0
	return result, nil
}

func (s *ClientService) resetClientsTx(tx *gorm.DB, dt int64, periodicBlocked *ClientResourceError) (clientResetTxResult, *ClientResourceError) {
	candidateIDs, ce := loadClientCandidateIDs(tx, clientResetCandidateCondition, dt)
	if ce != nil {
		return clientResetTxResult{}, ce
	}
	if err := lockClientResourceRows(tx, candidateIDs); err != nil {
		return clientResetTxResult{}, clientDBError("reset clients lock", err)
	}
	return s.resetClientsLocked(tx, dt, candidateIDs, periodicBlocked, false)
}

func (s *ClientService) depleteClientsTx(tx *gorm.DB, dt int64, periodicBlocked *ClientResourceError) ([]uint, bool, *ClientResourceError) {
	candidateIDs, ce := loadClientCandidateIDs(tx, clientDepleteCandidateCondition, dt, dt)
	if ce != nil {
		return nil, false, ce
	}
	if err := lockClientResourceRows(tx, candidateIDs); err != nil {
		return nil, false, clientDBError("deplete clients lock", err)
	}

	resetResult, ce := s.resetClientsLocked(tx, dt, candidateIDs, periodicBlocked, true)
	if ce != nil {
		return nil, false, ce
	}

	condition, args := clientDepleteCondition, []any{dt}
	if resetResult.periodicDeferred {
		// A due client still has the previous period's usage. Defer quota
		// depletion for it, while expiration remains independent of reset.
		condition, args = clientDepleteWhileResetBlocked, []any{dt, dt, dt}
	}
	depleteClients, ce := loadLockedClientRows(tx, candidateIDs, "id, name", condition, args...)
	if ce != nil {
		return nil, false, ce
	}
	depleteIDs := make([]uint, 0, len(depleteClients))
	for _, client := range depleteClients {
		depleteIDs = append(depleteIDs, client.Id)
	}
	inboundIDs := append([]uint(nil), resetResult.inboundIDs...)
	if len(depleteIDs) > 0 {
		depleteInbounds, err := loadClientInboundIDs(tx, depleteIDs)
		if err != nil {
			return nil, false, clientDBError("deplete clients load inbounds", err)
		}
		changes := make([]model.Changes, 0, len(depleteClients))
		for _, client := range depleteClients {
			logger.Debug("Client ", client.Name, " is going to be disabled")
			inboundIDs = append(inboundIDs, depleteInbounds[client.Id]...)
			changes = append(changes, model.Changes{
				DateTime: dt,
				Actor:    "DepleteJob",
				Key:      "clients",
				Action:   "disable",
				Obj:      clientNameJSON(client.Name),
			})
		}
		// The candidate set was locked before any write; update only the
		// exact locked IDs re-read from current state, never a broad
		// condition that could pick up a newly-entering unlocked row.
		if ce := updateClientRowsByID(tx, depleteIDs, map[string]any{"enable": false}, "deplete clients disable"); ce != nil {
			return nil, false, ce
		}
		if ce := insertClientChanges(tx, changes, "deplete clients audit"); ce != nil {
			return nil, false, ce
		}
	}
	return normalizeUintList(inboundIDs), resetResult.changed || len(depleteIDs) > 0, nil
}

func (s *ClientService) DepleteClients() ([]uint, error) {
	result, err := s.runDepleteClientsTx(time.Now(), false)
	if err != nil {
		return nil, err
	}
	return result.inboundIDs, nil
}

func beginClientPeriodicReset(db *gorm.DB, dt int64) (func(), bool, *ClientResourceError) {
	return beginDefaultTrafficResetIf(db, func() (bool, *ClientResourceError) {
		var id []uint
		if err := db.Model(&model.Client{}).Where(clientPeriodicResetCondition, dt).Limit(1).Pluck("id", &id).Error; err != nil {
			return false, clientDBError("probe periodic reset", err)
		}
		return len(id) != 0, nil
	})
}

func resetRequiresTrafficCut() *ClientResourceError {
	return clientErr("DB_BUSY", "traffic reset became due after the eligibility check; retry the reset")
}

func (s *ClientService) ResetClients(tx *gorm.DB, dt int64) ([]uint, error) {
	if tx == nil {
		return nil, clientErr("DB_ERROR", "database is unavailable")
	}
	// A caller-owned transaction can still apply delay-start changes. An
	// actual period rollover must use the base DB so its settlement lock
	// covers commit or rollback without waiting inside an existing tx.
	if clientDBInTransaction(tx) {
		blocked := clientErr("DB_BUSY", "periodic traffic reset requires the database handle outside an existing transaction")
		result, ce := s.resetClientsTx(tx, dt, blocked)
		if ce != nil {
			return nil, ce
		}
		return result.inboundIDs, nil
	}

	unlockSettlement, prepared, ce := beginClientPeriodicReset(tx, dt)
	if ce != nil {
		return nil, ce
	}
	defer unlockSettlement()
	var periodicBlocked *ClientResourceError
	if !prepared {
		periodicBlocked = resetRequiresTrafficCut()
	}
	runTx := tx.Begin()
	if runTx.Error != nil {
		return nil, clientDBError("reset clients begin", runTx.Error)
	}
	result, ce := s.resetClientsTx(runTx, dt, periodicBlocked)
	if ce != nil {
		_ = runTx.Rollback().Error
		return nil, ce
	}
	if commitCe, _ := clientCommitResourceTxOutcome(runTx, "reset clients"); commitCe != nil {
		return nil, commitCe
	}
	if result.changed {
		atomic.StoreInt64(&LastUpdate, dt)
	}
	return result.inboundIDs, nil
}

// ResetAllClientsTraffic advances the usage baseline/cycle for every client
// frozen and locked in this round (missing usage rows are initialized from the
// legacy counters), re-enables the disabled survivors, and records one reset
// audit when any survivor was disabled or had positive current usage. The
// transaction commits before publishing LastUpdate or returning the ordered
// unique inbounds of re-enabled clients, whose users the caller updates in the
// running core.
func (s *ClientService) ResetAllClientsTraffic() ([]uint, error) {
	db := database.GetDB()
	if db == nil {
		return nil, clientErr("DB_ERROR", "database is unavailable")
	}
	unlockSettlement, ce := beginDefaultTrafficReset(db)
	if ce != nil {
		return nil, ce
	}
	defer unlockSettlement()
	dt := time.Now().Unix()
	tx := db.Begin()
	if tx.Error != nil {
		return nil, clientDBError("reset all clients begin", tx.Error)
	}
	inboundIDs, auditNeeded, ce := s.resetAllClientsTrafficTx(tx, dt)
	if ce != nil {
		_ = tx.Rollback().Error
		return nil, ce
	}
	if commitCe, _ := clientCommitResourceTxOutcome(tx, "reset all clients"); commitCe != nil {
		return nil, commitCe
	}
	if auditNeeded {
		atomic.StoreInt64(&LastUpdate, dt)
	}
	return inboundIDs, nil
}

// All callers take the legacy settlement read lock before opening tx. Check
// pending only for an actual reset, after schedule and idempotency checks.
func (s *ClientService) resetAllClientsTrafficTx(tx *gorm.DB, dt int64) ([]uint, bool, *ClientResourceError) {
	if ce := checkLegacyStatsReset(); ce != nil {
		return nil, false, ce
	}
	lockedIDs, ce := loadClientCandidateIDs(tx, "1 = 1")
	if ce != nil {
		return nil, false, ce
	}
	if len(lockedIDs) == 0 {
		return nil, false, nil
	}
	if err := lockClientResourceRows(tx, lockedIDs); err != nil {
		return nil, false, clientDBError("reset all clients lock", err)
	}
	clients, ce := loadLockedClientRows(tx, lockedIDs, "id, enable, up, down", "1 = 1")
	if ce != nil {
		return nil, false, ce
	}
	targetIDs := make([]uint, 0, len(clients))
	var reenabledIDs []uint
	auditNeeded := false
	for _, client := range clients {
		targetIDs = append(targetIDs, client.Id)
		if !client.Enable {
			reenabledIDs = append(reenabledIDs, client.Id)
			auditNeeded = true
		}
	}
	usageByClient, err := database.LoadClientUsage(tx, targetIDs)
	if err != nil {
		return nil, false, clientDBError("reset all clients load usage", err)
	}
	for _, client := range clients {
		if usage, ok := usageByClient[client.Id]; ok {
			if usage.TotalUp-usage.BaseUp+usage.TotalDown-usage.BaseDown > 0 {
				auditNeeded = true
			}
		} else if client.Up+client.Down > 0 {
			auditNeeded = true
		}
	}
	var inboundIDs []uint
	if len(reenabledIDs) > 0 {
		inboundsByClient, err := loadClientInboundIDs(tx, reenabledIDs)
		if err != nil {
			return nil, false, clientDBError("reset all clients load inbounds", err)
		}
		for _, ids := range inboundsByClient {
			inboundIDs = append(inboundIDs, ids...)
		}
		if ce := updateClientRowsByID(tx, reenabledIDs, map[string]any{"enable": true}, "reset all clients enable"); ce != nil {
			return nil, false, ce
		}
	}
	if err := database.ResetClientUsage(tx, targetIDs); err != nil {
		return nil, false, clientDBError("reset all clients usage", err)
	}
	if auditNeeded {
		changes := []model.Changes{{
			DateTime: dt,
			Actor:    "ResetTrafficJob",
			Key:      "clients",
			Action:   "reset",
			Obj:      json.RawMessage(`"all"`),
		}}
		if ce := insertClientChanges(tx, changes, "reset all clients audit"); ce != nil {
			return nil, false, ce
		}
	}
	return normalizeUintList(inboundIDs), auditNeeded, nil
}

const (
	ScheduledGlobalResetDisabled = "disabled"
	ScheduledGlobalResetInvalid  = "invalid"
	ScheduledGlobalResetArmed    = "armed"
	ScheduledGlobalResetWaiting  = "waiting"
	ScheduledGlobalResetReset    = "reset"
)

// ScheduledGlobalResetResult reports the outcome of one global reset tick.
type ScheduledGlobalResetResult struct {
	State           string
	Spec            string
	InvalidErr      error
	NextReset       int64
	InboundIDs      []uint
	CoreApply       CoreApplyHandle
	CoreApplyResult CoreApplyResult
}

func scheduledGlobalResetDue(db *gorm.DB, now time.Time) (bool, *ClientResourceError) {
	spec, _, err := getGlobalResetSettingTx(db, "globalReset", defaultValueMap["globalReset"])
	if err != nil {
		return false, clientDBError("probe global reset schedule", err)
	}
	if spec == "" || spec == "off" {
		return false, nil
	}
	if _, err := CronParser.Parse(spec); err != nil {
		return false, nil
	}
	lastValue, _, err := getGlobalResetSettingTx(db, "globalResetLast", defaultValueMap["globalResetLast"])
	if err != nil {
		return false, clientDBError("probe global reset boundary", err)
	}
	last, err := strconv.ParseInt(lastValue, 10, 64)
	if err != nil {
		return false, clientDBError("probe global reset parse boundary", err)
	}
	return last != 0 && last <= now.Unix(), nil
}

// RunScheduledGlobalReset verifies the armed schedule boundary and, when due,
// resets all clients and advances globalResetLast in one transaction. The
// schedule lock serializes ticks, restarts, settings/schedule changes and
// external boundary writes across processes; callers publish/update the core
// only after this returns a committed "reset" result.
func (s *ClientService) RunScheduledGlobalReset(now time.Time) (ScheduledGlobalResetResult, error) {
	db := database.GetDB()
	if db == nil {
		return ScheduledGlobalResetResult{}, clientErr("DB_ERROR", "database is unavailable")
	}
	unlockSettlement, prepared, ce := beginDefaultTrafficResetIf(db, func() (bool, *ClientResourceError) {
		return scheduledGlobalResetDue(db, now)
	})
	if ce != nil {
		return ScheduledGlobalResetResult{}, ce
	}
	defer unlockSettlement()
	tx := db.Begin()
	if tx.Error != nil {
		return ScheduledGlobalResetResult{}, clientDBError("scheduled global reset begin", tx.Error)
	}
	fail := func(ce *ClientResourceError) (ScheduledGlobalResetResult, error) {
		_ = tx.Rollback().Error
		return ScheduledGlobalResetResult{}, ce
	}
	if err := lockGlobalResetScheduleTx(tx); err != nil {
		return fail(clientDBError("scheduled global reset lock", err))
	}
	spec, _, err := getGlobalResetSettingTx(tx, "globalReset", defaultValueMap["globalReset"])
	if err != nil {
		return fail(clientDBError("scheduled global reset load schedule", err))
	}
	if spec == "" || spec == "off" {
		_ = tx.Rollback().Error
		return ScheduledGlobalResetResult{State: ScheduledGlobalResetDisabled, Spec: spec}, nil
	}
	schedule, parseErr := CronParser.Parse(spec)
	if parseErr != nil {
		_ = tx.Rollback().Error
		return ScheduledGlobalResetResult{State: ScheduledGlobalResetInvalid, Spec: spec, InvalidErr: parseErr}, nil
	}
	lastValue, _, err := getGlobalResetSettingTx(tx, "globalResetLast", defaultValueMap["globalResetLast"])
	if err != nil {
		return fail(clientDBError("scheduled global reset load next boundary", err))
	}
	last, err := strconv.ParseInt(lastValue, 10, 64)
	if err != nil {
		return fail(clientDBError("scheduled global reset parse next boundary", err))
	}
	if last == 0 {
		next := schedule.Next(now).Unix()
		if err := setGlobalResetSettingTx(tx, "globalResetLast", strconv.FormatInt(next, 10), true); err != nil {
			return fail(clientDBError("scheduled global reset arm boundary", err))
		}
		if commitCe, _ := clientCommitResourceTxOutcome(tx, "scheduled global reset arm"); commitCe != nil {
			return ScheduledGlobalResetResult{}, commitCe
		}
		return ScheduledGlobalResetResult{State: ScheduledGlobalResetArmed, Spec: spec, NextReset: next}, nil
	}
	if last > now.Unix() {
		_ = tx.Rollback().Error
		return ScheduledGlobalResetResult{State: ScheduledGlobalResetWaiting, Spec: spec, NextReset: last}, nil
	}
	if !prepared {
		return fail(resetRequiresTrafficCut())
	}
	dt := now.Unix()
	inboundIDs, auditNeeded, ce := s.resetAllClientsTrafficTx(tx, dt)
	if ce != nil {
		return fail(ce)
	}
	after := schedule.Next(now).Unix()
	if err := setGlobalResetSettingTx(tx, "globalResetLast", strconv.FormatInt(after, 10), true); err != nil {
		return fail(clientDBError("scheduled global reset advance boundary", err))
	}
	var coreHandle CoreApplyHandle
	if len(inboundIDs) > 0 {
		coreHandle, err = RegisterCoreApplyTx(tx, CoreApplyRequest{InboundIDs: inboundIDs})
		if err != nil {
			return fail(clientDBError("scheduled global reset register core apply", err))
		}
	}
	if commitCe, _ := clientCommitResourceTxOutcome(tx, "scheduled global reset"); commitCe != nil {
		return ScheduledGlobalResetResult{}, commitCe
	}
	if auditNeeded {
		atomic.StoreInt64(&LastUpdate, dt)
	}
	unlockSettlement()
	result := ScheduledGlobalResetResult{
		State: ScheduledGlobalResetReset, Spec: spec, NextReset: after,
		InboundIDs: inboundIDs, CoreApply: coreHandle,
	}
	if coreHandle.Version > 0 {
		result.CoreApplyResult = PublishCoreApply(coreHandle)
	}
	return result, nil
}

func setConfigIdentity(client *model.Client) error {
	if client.Name == "" || len(client.Config) < 2 {
		return nil
	}
	var configs map[string]map[string]interface{}
	if err := json.Unmarshal(client.Config, &configs); err != nil {
		return err
	}
	for _, cfg := range configs {
		if _, ok := cfg["name"]; ok {
			cfg["name"] = client.Name
		} else if _, ok := cfg["username"]; ok {
			cfg["username"] = client.Name
		}
	}
	newConfig, err := json.Marshal(configs)
	if err != nil {
		return err
	}
	client.Config = newConfig
	return nil
}

func (s *ClientService) findInboundsChanges(tx *gorm.DB, client *model.Client, fillOmitted bool) ([]uint, error) {
	var err error
	var oldClient model.Client
	var oldInboundIds, newInboundIds []uint
	err = tx.Model(model.Client{}).Where("id = ?", client.Id).First(&oldClient).Error
	if err != nil {
		return nil, err
	}
	if fillOmitted {
		client.Links = oldClient.Links
		client.Config = oldClient.Config
	}
	oldMap, err := loadClientInboundIDs(tx, []uint{client.Id})
	if err != nil {
		return nil, err
	}
	oldInboundIds = oldMap[client.Id]
	newInboundIds, err = parseClientInboundIDs(client.Inbounds)
	if err != nil {
		return nil, err
	}

	// Check client.Config changes
	if !bytes.Equal(oldClient.Config, client.Config) ||
		oldClient.Name != client.Name ||
		oldClient.Enable != client.Enable {
		return common.UnionUintArray(oldInboundIds, newInboundIds), nil
	}

	// Check client.Inbounds changes
	diffInbounds := common.DiffUintArray(oldInboundIds, newInboundIds)

	return diffInbounds, nil
}
