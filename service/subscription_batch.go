package service

import (
	"encoding/json"
	"sort"
	"strconv"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// subscriptionBatchChunk keeps IN lists well below SQLite's variable limit and
// PostgreSQL's bind parameter limit.
const subscriptionBatchChunk = 400

// SubscriptionSettingsSnapshot is read once per subscription render so the
// renderers never query settings per member. Zero values are not used as
// defaults; DefaultSubscriptionSettingsSnapshot comes from defaultValueMap.
type SubscriptionSettingsSnapshot struct {
	Encode        bool
	Updates       int
	ShowInfo      bool
	RemarkPrefix  bool
	JsonExt       string
	ClashExt      string
	ClashUDP      bool
	ClashNoDefGrp bool
	ClashSprtAll  bool
	SubURI        string
	SubDomain     string
	SubPort       string
	SubPath       string
	SubCertFile   string
	SubKeyFile    string
}

var subscriptionSettingsKeys = []string{
	"subEncode", "subUpdates", "subShowInfo", "subRemarkPrefix",
	"subJsonExt", "subClashExt", "subClashUdp", "subClashNoDefGrp", "subClashSprtAll",
	"subURI", "subDomain", "subPort", "subPath", "subCertFile", "subKeyFile",
}

func subscriptionSettingsFromValues(lookup func(string) string) *SubscriptionSettingsSnapshot {
	boolValue := func(key string) bool {
		b, _ := strconv.ParseBool(lookup(key))
		return b
	}
	intValue := func(key string) int {
		i, _ := strconv.Atoi(lookup(key))
		return i
	}
	remark, remarkErr := strconv.ParseBool(lookup("subRemarkPrefix"))
	return &SubscriptionSettingsSnapshot{
		Encode:        boolValue("subEncode"),
		Updates:       intValue("subUpdates"),
		ShowInfo:      boolValue("subShowInfo"),
		RemarkPrefix:  remarkErr != nil || remark,
		JsonExt:       lookup("subJsonExt"),
		ClashExt:      lookup("subClashExt"),
		ClashUDP:      boolValue("subClashUdp"),
		ClashNoDefGrp: boolValue("subClashNoDefGrp"),
		ClashSprtAll:  boolValue("subClashSprtAll"),
		SubURI:        lookup("subURI"),
		SubDomain:     lookup("subDomain"),
		SubPort:       lookup("subPort"),
		SubPath:       lookup("subPath"),
		SubCertFile:   lookup("subCertFile"),
		SubKeyFile:    lookup("subKeyFile"),
	}
}

// DefaultSubscriptionSettingsSnapshot returns the defaults Getters fall back to
// when a row is absent, without writing anything to the settings table.
func DefaultSubscriptionSettingsSnapshot() *SubscriptionSettingsSnapshot {
	return subscriptionSettingsFromValues(func(key string) string { return defaultValueMap[key] })
}

// LoadSubscriptionSettingsSnapshot reads every subscription-related setting in
// one SELECT. Missing keys keep their built-in defaults, matching getString.
func LoadSubscriptionSettingsSnapshot(db *gorm.DB) (*SubscriptionSettingsSnapshot, error) {
	if db == nil {
		db = database.GetDB()
	}
	var rows []model.Setting
	if err := db.Model(model.Setting{}).Where("key IN ?", subscriptionSettingsKeys).Find(&rows).Error; err != nil {
		return nil, err
	}
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return subscriptionSettingsFromValues(func(key string) string {
		if value, ok := values[key]; ok {
			return value
		}
		return defaultValueMap[key]
	}), nil
}

// SubscriptionBatchData is the immutable per-request snapshot consumed by the
// subscription renderers. It is assembled once, before rendering and cache
// lookup, so authorization/membership changes are always visible to the very
// next request.
type SubscriptionBatchData struct {
	Group               *model.SubscriptionGroup
	Members             []*model.SubscriptionMember
	Clients             []*model.Client
	LinksByClient       map[uint]json.RawMessage
	InboundsByClient    map[uint][]*model.Inbound
	DisabledInboundTags map[string]struct{}
	RelayByInbound      map[uint][]RelayEntry
	Settings            *SubscriptionSettingsSnapshot
}

func newSubscriptionBatchData(groupID uint) *SubscriptionBatchData {
	return &SubscriptionBatchData{
		LinksByClient:       map[uint]json.RawMessage{},
		InboundsByClient:    map[uint][]*model.Inbound{},
		DisabledInboundTags: map[string]struct{}{},
		RelayByInbound:      map[uint][]RelayEntry{},
	}
}

// LoadSubscriptionGroupBatch assembles a whole group in a bounded number of
// SQL statements: members, enabled clients (chunked IN), link projections,
// disabled inbound tags, relay bindings/plans and, when needed, enabled
// inbounds with their TLS rows.
//
// Integration seam: loadSubscriptionClientLinks and
// loadSubscriptionClientInbounds below are the only places that read the legacy
// JSON columns. Once data exposes ordered client_inbounds / client_links /
// usage projections, replace those two loaders (and add usage to the render
// key if it ever appears in a subscription body). No new table or dual write
// is introduced here.
func LoadSubscriptionGroupBatch(db *gorm.DB, group *model.SubscriptionGroup, needInbounds bool) (*SubscriptionBatchData, error) {
	if db == nil {
		db = database.GetDB()
	}
	if group == nil {
		return nil, common.NewError("subscription not found")
	}
	data := newSubscriptionBatchData(group.Id)
	data.Group = group
	var members []*model.SubscriptionMember
	if err := db.Where("group_id = ?", group.Id).Order("id").Find(&members).Error; err != nil {
		return nil, err
	}
	data.Members = members
	ids := make([]uint, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.ClientId)
	}
	clients, err := loadSubscriptionBatchClients(db, ids, true)
	if err != nil {
		return nil, err
	}
	data.Clients = clients
	if err := data.fill(db, needInbounds); err != nil {
		return nil, err
	}
	return data, nil
}

// LoadSubscriptionMemberBatch assembles one member's projection. The caller
// must already have authenticated member access; this loader additionally
// requires the underlying client to be enabled, same as the legacy path.
func LoadSubscriptionMemberBatch(db *gorm.DB, member *model.SubscriptionMember, needInbounds bool) (*SubscriptionBatchData, error) {
	if db == nil {
		db = database.GetDB()
	}
	if member == nil {
		return nil, common.NewError("subscription not found")
	}
	var client model.Client
	if err := db.Where("id = ? AND enable = ?", member.ClientId, true).First(&client).Error; err != nil {
		return nil, common.NewError("subscription not found")
	}
	data := newSubscriptionBatchData(member.GroupId)
	data.Members = []*model.SubscriptionMember{member}
	data.Clients = []*model.Client{&client}
	if err := data.fill(db, needInbounds); err != nil {
		return nil, err
	}
	return data, nil
}

func (d *SubscriptionBatchData) fill(db *gorm.DB, needInbounds bool) error {
	links, err := loadSubscriptionClientLinks(db, d.Clients)
	if err != nil {
		return err
	}
	d.LinksByClient = links
	// Point the client rows at the loaded projection so the existing JSON,
	// Clash and link builders keep their signatures and consume the same links.
	for _, client := range d.Clients {
		if raw, ok := d.LinksByClient[client.Id]; ok {
			client.Links = raw
		}
	}

	disabled, err := LoadDisabledInboundTags(db)
	if err != nil {
		return err
	}
	d.DisabledInboundTags = disabled

	groupID := uint(0)
	if d.Group != nil {
		groupID = d.Group.Id
	} else if len(d.Members) > 0 {
		groupID = d.Members[0].GroupId
	}
	relay, err := LoadRelayEntriesByGroup(db, groupID)
	if err != nil {
		return err
	}
	d.RelayByInbound = relay

	if needInbounds || len(relay) > 0 {
		inbounds, err := loadSubscriptionClientInbounds(db, d.Clients)
		if err != nil {
			return err
		}
		d.InboundsByClient = inbounds
	}

	settings, err := LoadSubscriptionSettingsSnapshot(db)
	if err != nil {
		return err
	}
	d.Settings = settings
	return nil
}

// loadSubscriptionClientLinks is the legacy ordered-link projection. It reads
// each client's Links JSON column; no query per client is needed because the
// rows are already loaded. Integration replaces this with data's ordered link
// projection keyed by the same client IDs.
func loadSubscriptionClientLinks(db *gorm.DB, clients []*model.Client) (map[uint]json.RawMessage, error) {
	out := make(map[uint]json.RawMessage, len(clients))
	for _, client := range clients {
		out[client.Id] = client.Links
	}
	return out, nil
}

// loadSubscriptionClientInbounds reads the ordered inbound membership from the
// legacy client.Inbounds JSON column and batch-loads the enabled Inbound rows
// (plus their TLS row) with chunked IN queries. Order matches the legacy
// per-client "WHERE id IN (...) AND enable" result: ascending inbound id.
// Integration replaces the JSON decode with data's ordered client_inbounds
// projection while keeping this batch query for the inbound rows.
func loadSubscriptionClientInbounds(db *gorm.DB, clients []*model.Client) (map[uint][]*model.Inbound, error) {
	out := make(map[uint][]*model.Inbound, len(clients))
	idsByClient := make(map[uint][]uint, len(clients))
	unique := make(map[uint]struct{})
	for _, client := range clients {
		var ids []uint
		if err := json.Unmarshal(client.Inbounds, &ids); err != nil {
			return nil, err
		}
		idsByClient[client.Id] = ids
		for _, id := range ids {
			unique[id] = struct{}{}
		}
		out[client.Id] = nil
	}
	if len(unique) == 0 {
		return out, nil
	}
	allIDs := make([]uint, 0, len(unique))
	for id := range unique {
		allIDs = append(allIDs, id)
	}
	sort.Slice(allIDs, func(i, j int) bool { return allIDs[i] < allIDs[j] })
	var inbounds []*model.Inbound
	for start := 0; start < len(allIDs); start += subscriptionBatchChunk {
		end := start + subscriptionBatchChunk
		if end > len(allIDs) {
			end = len(allIDs)
		}
		var part []*model.Inbound
		if err := db.Model(model.Inbound{}).Preload("Tls").
			Where("id IN ? AND enable = ?", allIDs[start:end], true).
			Find(&part).Error; err != nil {
			return nil, err
		}
		inbounds = append(inbounds, part...)
	}
	sort.SliceStable(inbounds, func(i, j int) bool { return inbounds[i].Id < inbounds[j].Id })
	for _, client := range clients {
		wanted := make(map[uint]struct{}, len(idsByClient[client.Id]))
		for _, id := range idsByClient[client.Id] {
			wanted[id] = struct{}{}
		}
		for _, inbound := range inbounds {
			if _, ok := wanted[inbound.Id]; ok {
				out[client.Id] = append(out[client.Id], inbound)
			}
		}
	}
	return out, nil
}

// LoadDisabledInboundTags returns the tags of disabled inbounds once per
// request. The legacy link filter removes local links whose remark matches a
// disabled inbound tag.
func LoadDisabledInboundTags(db *gorm.DB) (map[string]struct{}, error) {
	if db == nil {
		db = database.GetDB()
	}
	var tags []string
	if err := db.Model(model.Inbound{}).Where("enable = ?", false).Pluck("tag", &tags).Error; err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		out[tag] = struct{}{}
	}
	return out, nil
}

// LoadRelayEntriesByGroup batch-loads relay bindings and their plans: one
// SELECT for bindings plus one chunked SELECT for the referenced plans, instead
// of one plan query per binding.
func LoadRelayEntriesByGroup(db *gorm.DB, groupID uint) (map[uint][]RelayEntry, error) {
	if db == nil {
		db = database.GetDB()
	}
	out := map[uint][]RelayEntry{}
	if groupID == 0 {
		return out, nil
	}
	var bindings []model.SubscriptionRelayBinding
	if err := db.Where("group_id = ?", groupID).Find(&bindings).Error; err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		return out, nil
	}
	planIDs := make([]uint, 0, len(bindings))
	seen := make(map[uint]struct{}, len(bindings))
	for _, binding := range bindings {
		if _, ok := seen[binding.PlanId]; ok {
			continue
		}
		seen[binding.PlanId] = struct{}{}
		planIDs = append(planIDs, binding.PlanId)
	}
	sort.Slice(planIDs, func(i, j int) bool { return planIDs[i] < planIDs[j] })
	plans := make(map[uint]*model.RelayPlan, len(planIDs))
	for start := 0; start < len(planIDs); start += subscriptionBatchChunk {
		end := start + subscriptionBatchChunk
		if end > len(planIDs) {
			end = len(planIDs)
		}
		var part []*model.RelayPlan
		if err := db.Where("id IN ?", planIDs[start:end]).Find(&part).Error; err != nil {
			return nil, err
		}
		for _, plan := range part {
			plans[plan.Id] = plan
		}
	}
	for _, binding := range bindings {
		plan, ok := plans[binding.PlanId]
		if !ok {
			logger.Warning("relay plan ", binding.PlanId, " is missing: record not found")
			continue
		}
		var entries []RelayEntry
		if err := json.Unmarshal(plan.Entries, &entries); err != nil {
			logger.Warning("relay plan ", plan.Id, " has invalid entries: ", err)
			continue
		}
		normalized, err := NormalizeRelayEntries(entries)
		if err != nil || len(normalized) == 0 {
			logger.Warning("relay plan ", plan.Id, " has no usable entries: ", err)
			continue
		}
		out[binding.InboundId] = normalized
	}
	return out, nil
}

// loadSubscriptionBatchClients loads the requested client IDs in bounded
// chunks and returns them in the requested order. Disabled or missing clients
// drop out, preserving the existing group behaviour.
func loadSubscriptionBatchClients(db *gorm.DB, ids []uint, onlyEnabled bool) ([]*model.Client, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	uniqueSet := make(map[uint]struct{}, len(ids))
	for _, id := range ids {
		uniqueSet[id] = struct{}{}
	}
	unique := make([]uint, 0, len(uniqueSet))
	for id := range uniqueSet {
		unique = append(unique, id)
	}
	sort.Slice(unique, func(i, j int) bool { return unique[i] < unique[j] })
	byID := make(map[uint]*model.Client, len(unique))
	for start := 0; start < len(unique); start += subscriptionBatchChunk {
		end := start + subscriptionBatchChunk
		if end > len(unique) {
			end = len(unique)
		}
		query := db.Model(model.Client{}).Where("id IN ?", unique[start:end])
		if onlyEnabled {
			query = query.Where("enable = ?", true)
		}
		var part []*model.Client
		if err := query.Find(&part).Error; err != nil {
			return nil, err
		}
		for _, client := range part {
			byID[client.Id] = client
		}
	}
	ordered := make([]*model.Client, 0, len(ids))
	for _, id := range ids {
		if client, ok := byID[id]; ok {
			ordered = append(ordered, client)
		}
	}
	return ordered, nil
}

// LoadSubscriptionClientsByIDs returns client rows for the requested IDs,
// including disabled ones, in bounded chunks. Used by admin summaries that must
// show disabled members too.
func LoadSubscriptionClientsByIDs(db *gorm.DB, ids []uint) (map[uint]*model.Client, error) {
	if db == nil {
		db = database.GetDB()
	}
	out := make(map[uint]*model.Client, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	uniqueSet := make(map[uint]struct{}, len(ids))
	for _, id := range ids {
		uniqueSet[id] = struct{}{}
	}
	unique := make([]uint, 0, len(uniqueSet))
	for id := range uniqueSet {
		unique = append(unique, id)
	}
	sort.Slice(unique, func(i, j int) bool { return unique[i] < unique[j] })
	for start := 0; start < len(unique); start += subscriptionBatchChunk {
		end := start + subscriptionBatchChunk
		if end > len(unique) {
			end = len(unique)
		}
		var part []*model.Client
		if err := db.Model(model.Client{}).Where("id IN ?", unique[start:end]).Find(&part).Error; err != nil {
			return nil, err
		}
		for _, client := range part {
			out[client.Id] = client
		}
	}
	return out, nil
}

// SubscriptionGroupMemberCounts returns member counts for all groups in one
// grouped query instead of one COUNT per group.
func SubscriptionGroupMemberCounts(db *gorm.DB) (map[uint]int64, error) {
	if db == nil {
		db = database.GetDB()
	}
	var rows []struct {
		GroupId uint
		Count   int64
	}
	if err := db.Model(model.SubscriptionMember{}).
		Select("group_id, COUNT(*) AS count").
		Group("group_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint]int64, len(rows))
	for _, row := range rows {
		out[row.GroupId] = row.Count
	}
	return out, nil
}
