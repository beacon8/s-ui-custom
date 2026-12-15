package service

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

const dataQueryChunk = 400

// parseClientInboundIDs reads the legacy API payload's inbounds array. Null,
// empty and omitted all mean "no memberships"; duplicate ids collapse to their
// first occurrence so (client_id, inbound_id) stays unique.
func parseClientInboundIDs(raw json.RawMessage) ([]uint, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var ids []uint
	if err := json.Unmarshal(trimmed, &ids); err != nil {
		return nil, common.NewError("invalid inbounds array: ", err.Error())
	}
	return normalizeInboundIDs(ids), nil
}

func normalizeInboundIDs(ids []uint) []uint {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[uint]bool, len(ids))
	out := make([]uint, 0, len(ids))
	for _, id := range ids {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// loadClientInboundIDs returns each client's inbound ids in stored position
// order. It never parses clients.inbounds JSON.
func loadClientInboundIDs(db *gorm.DB, clientIDs []uint) (map[uint][]uint, error) {
	result := make(map[uint][]uint, len(clientIDs))
	if len(clientIDs) == 0 {
		return result, nil
	}
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var rows []model.ClientInbound
		if err := db.Model(&model.ClientInbound{}).
			Where("client_id IN ?", clientIDs[start:end]).
			Order("client_id ASC, position ASC, inbound_id ASC").
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.ClientId] = append(result[row.ClientId], row.InboundId)
		}
	}
	return result, nil
}

// loadInboundsByIDs loads the ordered inbound objects (with TLS) for the given
// client ids in batch. When enabledOnly is set, disabled inbounds are omitted,
// matching the subscription contract.
func loadInboundsByIDs(db *gorm.DB, clientIDs []uint, enabledOnly bool) (map[uint][]*model.Inbound, error) {
	order, err := loadClientInboundIDs(db, clientIDs)
	if err != nil {
		return nil, err
	}
	needed := make(map[uint]bool)
	for _, ids := range order {
		for _, id := range ids {
			needed[id] = true
		}
	}
	inboundByID := make(map[uint]*model.Inbound, len(needed))
	if len(needed) > 0 {
		ids := make([]uint, 0, len(needed))
		for id := range needed {
			ids = append(ids, id)
		}
		for start := 0; start < len(ids); start += dataQueryChunk {
			end := start + dataQueryChunk
			if end > len(ids) {
				end = len(ids)
			}
			var inbounds []*model.Inbound
			if err := db.Model(&model.Inbound{}).Preload("Tls").Where("id IN ?", ids[start:end]).Find(&inbounds).Error; err != nil {
				return nil, err
			}
			for _, inbound := range inbounds {
				inboundByID[inbound.Id] = inbound
			}
		}
	}
	result := make(map[uint][]*model.Inbound, len(clientIDs))
	for _, clientID := range clientIDs {
		for _, inboundID := range order[clientID] {
			inbound, ok := inboundByID[inboundID]
			if !ok {
				continue
			}
			if enabledOnly && !inbound.Enable {
				continue
			}
			result[clientID] = append(result[clientID], inbound)
		}
	}
	return result, nil
}

// LoadClientInboundProjection is the batch reader for consumers such as subs:
// it returns enabled inbounds in stored position order for every requested
// client id without issuing one query per client.
func LoadClientInboundProjection(db *gorm.DB, clientIDs []uint) (map[uint][]*model.Inbound, error) {
	if db == nil {
		db = database.GetDB()
	}
	return loadInboundsByIDs(db, clientIDs, true)
}

// LoadClientInboundIDsProjection returns the raw ordered inbound ids for a
// batch of clients. The order is the original clients.inbounds order captured
// by the phase-02A backfill or by later writes.
func LoadClientInboundIDsProjection(db *gorm.DB, clientIDs []uint) (map[uint][]uint, error) {
	if db == nil {
		db = database.GetDB()
	}
	return loadClientInboundIDs(db, clientIDs)
}

// SubscriptionClientProjection is one client's batch projection for the
// subscription layer: the client row, its enabled inbounds in original order,
// and its original position in the requested member list.
type SubscriptionClientProjection struct {
	Client   *model.Client
	Inbounds []*model.Inbound
	Order    int
}

// LoadSubscriptionClientProjection builds the ordered customer projection in a
// bounded number of queries. Disabled/missing clients are dropped, matching
// the legacy SubscriptionGroupClients contract.
func LoadSubscriptionClientProjection(db *gorm.DB, clientIDs []uint) ([]SubscriptionClientProjection, error) {
	if db == nil {
		db = database.GetDB()
	}
	if len(clientIDs) == 0 {
		return nil, nil
	}
	byID := make(map[uint]*model.Client, len(clientIDs))
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var clients []*model.Client
		if err := db.Model(&model.Client{}).Where("id IN ? AND enable = ?", clientIDs[start:end], true).Find(&clients).Error; err != nil {
			return nil, err
		}
		for _, client := range clients {
			byID[client.Id] = client
		}
	}
	if len(byID) == 0 {
		return nil, nil
	}
	present := make([]uint, 0, len(byID))
	seen := make(map[uint]bool, len(byID))
	for _, id := range clientIDs {
		if _, ok := byID[id]; ok && !seen[id] {
			seen[id] = true
			present = append(present, id)
		}
	}
	inboundsByClient, err := loadInboundsByIDs(db, present, true)
	if err != nil {
		return nil, err
	}
	out := make([]SubscriptionClientProjection, 0, len(present))
	for i, id := range present {
		client := byID[id]
		inbounds := inboundsByClient[id]
		ids := make([]uint, 0, len(inbounds))
		for _, inbound := range inbounds {
			ids = append(ids, inbound.Id)
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		// In-memory projection only; clients.inbounds is not the online store.
		client.Inbounds = encoded
		out = append(out, SubscriptionClientProjection{Client: client, Inbounds: inbounds, Order: i})
	}
	ptrs := make([]*model.Client, 0, len(out))
	for i := range out {
		ptrs = append(ptrs, out[i].Client)
	}
	if err := projectClientUsagePtrs(db, ptrs); err != nil {
		return nil, err
	}
	return out, nil
}

func validateInboundIDsExist(tx *gorm.DB, ids []uint) error {
	if len(ids) == 0 {
		return nil
	}
	unique := make([]uint, 0, len(ids))
	seen := make(map[uint]bool, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	found := make(map[uint]bool, len(unique))
	for start := 0; start < len(unique); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(unique) {
			end = len(unique)
		}
		var got []uint
		if err := tx.Model(&model.Inbound{}).Where("id IN ?", unique[start:end]).Pluck("id", &got).Error; err != nil {
			return err
		}
		for _, id := range got {
			found[id] = true
		}
	}
	for _, id := range unique {
		if !found[id] {
			return common.NewErrorf("inbound %d does not exist", id)
		}
	}
	return nil
}

// replaceClientInbounds writes the complete ordered membership of the given
// clients in one transaction step. clients.inbounds JSON is not updated.
func replaceClientInbounds(tx *gorm.DB, membership map[uint][]uint) error {
	if len(membership) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(membership))
	var allInboundIDs []uint
	for clientID, inboundIDs := range membership {
		ids = append(ids, clientID)
		allInboundIDs = append(allInboundIDs, inboundIDs...)
	}
	if err := validateInboundIDsExist(tx, allInboundIDs); err != nil {
		return err
	}
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		if err := tx.Where("client_id IN ?", ids[start:end]).Delete(&model.ClientInbound{}).Error; err != nil {
			return err
		}
	}
	var rows []model.ClientInbound
	for clientID, inboundIDs := range membership {
		_ = clientID
		for pos, inboundID := range normalizeInboundIDs(inboundIDs) {
			rows = append(rows, model.ClientInbound{ClientId: clientID, InboundId: inboundID, Position: pos})
		}
	}
	// Deterministic order is not required for correctness, but stable batching
	// keeps SQL traces readable. Sort not needed; batches stay under the limit.
	for start := 0; start < len(rows); start += copyDataBatch {
		end := start + copyDataBatch
		if end > len(rows) {
			end = len(rows)
		}
		if err := tx.Create(rows[start:end]).Error; err != nil {
			return err
		}
	}
	return nil
}

const copyDataBatch = 500

// saveClientInboundRelations replaces memberships from each client's Inbounds
// JSON input after the client rows have been saved (and have ids).
func saveClientInboundRelations(tx *gorm.DB, clients []*model.Client) error {
	membership := make(map[uint][]uint, len(clients))
	for _, client := range clients {
		if client == nil || client.Id == 0 {
			continue
		}
		ids, err := parseClientInboundIDs(client.Inbounds)
		if err != nil {
			return err
		}
		membership[client.Id] = ids
	}
	return replaceClientInbounds(tx, membership)
}

// appendInboundToClients adds one newly created inbound to the selected
// clients at the end of their existing order. It is a single SQL statement per
// chunk: no per-client Save and no rewrite of clients.inbounds JSON.
func appendInboundToClients(tx *gorm.DB, clientIDs []uint, inboundID uint) error {
	if len(clientIDs) == 0 {
		return nil
	}
	if err := validateInboundIDsExist(tx, []uint{inboundID}); err != nil {
		return err
	}
	dialect := tx.Dialector.Name()
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		chunk := clientIDs[start:end]
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+1)
		args = append(args, inboundID)
		for _, id := range chunk {
			args = append(args, id)
		}
		var sqlText string
		if dialect == "postgres" {
			sqlText = `INSERT INTO client_inbounds (client_id, inbound_id, position)
				SELECT c.id, ?, COALESCE((SELECT MAX(ci.position)+1 FROM client_inbounds ci WHERE ci.client_id = c.id), 0)
				FROM clients c WHERE c.id IN (` + marks + `)
				ON CONFLICT (client_id, inbound_id) DO NOTHING`
		} else {
			sqlText = `INSERT OR IGNORE INTO client_inbounds (client_id, inbound_id, position)
				SELECT c.id, ?, COALESCE((SELECT MAX(ci.position)+1 FROM client_inbounds ci WHERE ci.client_id = c.id), 0)
				FROM clients c WHERE c.id IN (` + marks + `)`
		}
		if err := tx.Exec(sqlText, args...).Error; err != nil {
			return err
		}
	}
	return nil
}

func deleteClientInbounds(tx *gorm.DB, clientIDs []uint) error {
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		if err := tx.Where("client_id IN ?", clientIDs[start:end]).Delete(&model.ClientInbound{}).Error; err != nil {
			return err
		}
	}
	return nil
}

func deleteInboundRelations(tx *gorm.DB, inboundID uint) error {
	return tx.Where("inbound_id = ?", inboundID).Delete(&model.ClientInbound{}).Error
}

// stripLocalLinks drops persisted local entries; local links are now generated
// on demand. External/sub links stay byte-for-byte in their original order.
func stripLocalLinks(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage("[]"), nil
	}
	var links []map[string]string
	if err := json.Unmarshal(trimmed, &links); err != nil {
		return nil, err
	}
	kept := make([]map[string]string, 0, len(links))
	for _, link := range links {
		if link["type"] == "local" {
			continue
		}
		kept = append(kept, link)
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

func inboundOutJsonServer(inbound *model.Inbound) string {
	if inbound == nil || len(inbound.OutJson) == 0 {
		return ""
	}
	var probe struct {
		Server string `json:"server"`
	}
	if json.Unmarshal(inbound.OutJson, &probe) != nil {
		return ""
	}
	return strings.TrimSpace(probe.Server)
}

func projectionFallbackHostname(db *gorm.DB) string {
	var rows []model.Setting
	if err := db.Where("key IN ?", []string{"webDomain", "subDomain"}).Find(&rows).Error; err != nil {
		return ""
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Key] = strings.TrimSpace(row.Value)
	}
	if values["webDomain"] != "" {
		return values["webDomain"]
	}
	return values["subDomain"]
}

func localLinksForClient(client *model.Client, inbounds []*model.Inbound, hostname string, remarkPrefix bool) []map[string]string {
	links := make([]map[string]string, 0)
	allowed := make(map[string]bool, len(util.InboundTypeWithLink))
	for _, typ := range util.InboundTypeWithLink {
		allowed[typ] = true
	}
	for _, inbound := range inbounds {
		if inbound == nil || !allowed[inbound.Type] {
			continue
		}
		host := hostname
		if server := inboundOutJsonServer(inbound); server != "" {
			host = server
		}
		generated := util.LinkGenerator(client.Config, inbound, host, linkRemark(remarkPrefix, client.Remark))
		for _, uri := range generated {
			links = append(links, map[string]string{
				"remark": inbound.Tag,
				"type":   "local",
				"uri":    uri,
			})
		}
	}
	return links
}

// projectClientData fills the legacy inbounds array and (when requested) the
// local links from client_inbounds, preserving external links and order. It is
// read-only and uses batched queries.
func projectClientData(db *gorm.DB, clients []model.Client, includeLinks bool, hostname string) error {
	if len(clients) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(clients))
	for i := range clients {
		ids = append(ids, clients[i].Id)
	}
	order, err := loadClientInboundIDs(db, ids)
	if err != nil {
		return err
	}
	var inboundsByClient map[uint][]*model.Inbound
	if includeLinks {
		inboundsByClient, err = loadInboundsByIDs(db, ids, false)
		if err != nil {
			return err
		}
	}
	remarkPrefix := (&SettingService{}).SubRemarkPrefix(db)
	fallbackHost := ""
	if includeLinks {
		fallbackHost = hostname
		if fallbackHost == "" {
			fallbackHost = projectionFallbackHostname(db)
		}
	}
	for i := range clients {
		client := &clients[i]
		inboundIDs := order[client.Id]
		if inboundIDs == nil {
			inboundIDs = []uint{}
		}
		encodedIDs, err := json.Marshal(inboundIDs)
		if err != nil {
			return err
		}
		client.Inbounds = encodedIDs
		if !includeLinks {
			continue
		}
		ext, err := stripLocalLinks(client.Links)
		if err != nil {
			// A malformed legacy links blob should not hide the client row.
			ext = json.RawMessage("[]")
		}
		var external []map[string]string
		_ = json.Unmarshal(ext, &external)
		links := localLinksForClient(client, inboundsByClient[client.Id], fallbackHost, remarkPrefix)
		links = append(links, external...)
		encoded, err := json.MarshalIndent(links, "", "  ")
		if err != nil {
			return err
		}
		client.Links = encoded
	}
	return nil
}
