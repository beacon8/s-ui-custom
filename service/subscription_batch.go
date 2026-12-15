package service

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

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
	WebDomain     string
	SubPort       string
	SubPath       string
	SubCertFile   string
	SubKeyFile    string
}

// ProjectionHostname mirrors projectClientData's fallback host choice: web
// domain first, then the subscription domain. Request Host is never used.
func (s *SubscriptionSettingsSnapshot) ProjectionHostname() string {
	if s == nil {
		return ""
	}
	if value := strings.TrimSpace(s.WebDomain); value != "" {
		return value
	}
	return strings.TrimSpace(s.SubDomain)
}

var subscriptionSettingsKeys = []string{
	"subEncode", "subUpdates", "subShowInfo", "subRemarkPrefix",
	"subJsonExt", "subClashExt", "subClashUdp", "subClashNoDefGrp", "subClashSprtAll",
	"subURI", "subDomain", "webDomain", "subPort", "subPath", "subCertFile", "subKeyFile",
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
		WebDomain:     lookup("webDomain"),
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

// SubscriptionLink is one projected link row in clients.links shape.
type SubscriptionLink struct {
	Type   string `json:"type"`
	Remark string `json:"remark"`
	Uri    string `json:"uri"`
}

// SubscriptionClientExpired applies the same expiry rule as the deplete job
// (expiry > 0 AND expiry < now). Zero/permanent accounts, delay-start accounts
// whose countdown has not begun, and expiry == now remain valid.
func SubscriptionClientExpired(client *model.Client, now int64) bool {
	if client == nil || client.DelayStart {
		return false
	}
	return client.Expiry > 0 && client.Expiry < now
}

// SubscriptionClientAvailable reports whether a client may receive a
// subscription response at now (enabled filtering happens in the projection).
func SubscriptionClientAvailable(client *model.Client, now int64) bool {
	return client != nil && !SubscriptionClientExpired(client, now)
}

// SubscriptionBatchData is the immutable per-request snapshot consumed by the
// subscription renderers. Clients and enabled inbounds come from data's single
// LoadSubscriptionClientProjection batch per member order; legacy clients.links
// is reduced to external/sub entries and is never treated as the local source.
type SubscriptionBatchData struct {
	Group            *model.SubscriptionGroup
	Members          []*model.SubscriptionMember
	Projections      []SubscriptionClientProjection
	Clients          []*model.Client
	InboundsByClient map[uint][]*model.Inbound
	RelayByInbound   map[uint][]RelayEntry
	Settings         *SubscriptionSettingsSnapshot
	ExpiredClients   int
}

func newSubscriptionBatchData() *SubscriptionBatchData {
	return &SubscriptionBatchData{
		InboundsByClient: map[uint][]*model.Inbound{},
		RelayByInbound:   map[uint][]RelayEntry{},
	}
}

// LoadSubscriptionGroupBatch assembles a whole group in a bounded number of
// SQL statements: members, one LoadSubscriptionClientProjection batch (enabled
// clients + ordered enabled inbounds with TLS), relay bindings/plans and the
// settings snapshot. No legacy clients.inbounds JSON is parsed.
func LoadSubscriptionGroupBatch(db *gorm.DB, group *model.SubscriptionGroup) (*SubscriptionBatchData, error) {
	return LoadSubscriptionGroupBatchAt(db, group, time.Now().Unix())
}

// LoadSubscriptionGroupBatchAt assembles the group at a caller-supplied clock,
// dropping expired clients in memory before rendering/cache-key creation.
func LoadSubscriptionGroupBatchAt(db *gorm.DB, group *model.SubscriptionGroup, now int64) (*SubscriptionBatchData, error) {
	if db == nil {
		db = database.GetDB()
	}
	if group == nil {
		return nil, common.NewError("subscription not found")
	}
	data := newSubscriptionBatchData()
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
	projections, err := LoadSubscriptionClientProjection(db, ids)
	if err != nil {
		return nil, err
	}
	available := make([]SubscriptionClientProjection, 0, len(projections))
	for _, projection := range projections {
		if projection.Client != nil && SubscriptionClientExpired(projection.Client, now) {
			data.ExpiredClients++
			continue
		}
		available = append(available, projection)
	}
	if err := data.fill(db, available, group.Id); err != nil {
		return nil, err
	}
	return data, nil
}

// LoadSubscriptionMemberBatch assembles one member's projection. The caller
// must already have authenticated member access; LoadSubscriptionClientProjection
// additionally filters disabled/missing clients.
func LoadSubscriptionMemberBatch(db *gorm.DB, member *model.SubscriptionMember) (*SubscriptionBatchData, error) {
	return LoadSubscriptionMemberBatchAt(db, member, time.Now().Unix())
}

// LoadSubscriptionMemberBatchAt enforces the same expiry rule as the group
// projection before any render cache lookup.
func LoadSubscriptionMemberBatchAt(db *gorm.DB, member *model.SubscriptionMember, now int64) (*SubscriptionBatchData, error) {
	if db == nil {
		db = database.GetDB()
	}
	if member == nil {
		return nil, common.NewError("subscription not found")
	}
	projections, err := LoadSubscriptionClientProjection(db, []uint{member.ClientId})
	if err != nil {
		return nil, err
	}
	if len(projections) != 1 || projections[0].Client == nil || projections[0].Client.Id != member.ClientId {
		return nil, common.NewError("subscription not found")
	}
	if SubscriptionClientExpired(projections[0].Client, now) {
		return nil, common.NewError("subscription not found")
	}
	data := newSubscriptionBatchData()
	data.Members = []*model.SubscriptionMember{member}
	if err := data.fill(db, projections, member.GroupId); err != nil {
		return nil, err
	}
	return data, nil
}

func (d *SubscriptionBatchData) fill(db *gorm.DB, projections []SubscriptionClientProjection, groupID uint) error {
	d.Projections = projections
	clients := make([]*model.Client, 0, len(projections))
	for i := range projections {
		p := projections[i]
		if p.Client == nil {
			continue
		}
		external, err := stripLocalLinks(p.Client.Links)
		if err != nil {
			external = json.RawMessage("[]")
		}
		// In-memory only: downstream JSON/Clash builders read external links
		// from client.Links and must never see residual old local entries.
		p.Client.Links = external
		d.InboundsByClient[p.Client.Id] = p.Inbounds
		clients = append(clients, p.Client)
	}
	d.Clients = clients

	relay, err := LoadRelayEntriesByGroup(db, groupID)
	if err != nil {
		return err
	}
	d.RelayByInbound = relay

	settings, err := LoadSubscriptionSettingsSnapshot(db)
	if err != nil {
		return err
	}
	d.Settings = settings
	return nil
}

// SubscriptionLinksForClient reuses the same 02A helpers as the admin
// projection: generated local links from the ordered enabled inbounds (with
// address overrides, TLS and remark-prefix semantics) followed by preserved
// external/sub links in their original order. Residual local entries are never
// resurrected. Inbounds passed in may already have relay address overrides.
func SubscriptionLinksForClient(client *model.Client, inbounds []*model.Inbound, hostname string, remarkPrefix bool) []SubscriptionLink {
	if client == nil {
		return nil
	}
	local := localLinksForClient(client, inbounds, hostname, remarkPrefix)
	externalRaw, err := stripLocalLinks(client.Links)
	if err != nil {
		externalRaw = json.RawMessage("[]")
	}
	var external []SubscriptionLink
	if len(externalRaw) > 0 {
		_ = json.Unmarshal(externalRaw, &external)
	}
	links := make([]SubscriptionLink, 0, len(local)+len(external))
	for _, item := range local {
		links = append(links, SubscriptionLink{
			Type:   item["type"],
			Remark: item["remark"],
			Uri:    item["uri"],
		})
	}
	links = append(links, external...)
	return links
}

// SubscriptionExternalLinksJSON returns only the external/sub links from a
// persisted client row, stripping residual local entries.
func SubscriptionExternalLinksJSON(client *model.Client) json.RawMessage {
	if client == nil {
		return json.RawMessage("[]")
	}
	external, err := stripLocalLinks(client.Links)
	if err != nil {
		return json.RawMessage("[]")
	}
	return external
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
