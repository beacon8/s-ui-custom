package service

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

// RelayEntry is one customer-facing connection endpoint. Server may be a
// domain, IPv4 or IPv6 literal; ServerPort is the relay listener customers
// connect to, never the inbound listen port.
type RelayEntry struct {
	Name       string `json:"name"`
	Server     string `json:"server"`
	ServerPort int    `json:"server_port"`
}

type RelayUsage struct {
	GroupId   uint   `json:"groupId"`
	GroupName string `json:"groupName"`
	InboundId uint   `json:"inboundId"`
	Inbound   string `json:"inboundTag"`
}

type RelayPlanView struct {
	Id        uint         `json:"id"`
	Name      string       `json:"name"`
	Entries   []RelayEntry `json:"entries"`
	CreatedAt int64        `json:"createdAt"`
	UpdatedAt int64        `json:"updatedAt"`
	UsedBy    []RelayUsage `json:"usedBy"`
}

type RelayBindingView struct {
	GroupId   uint   `json:"groupId"`
	InboundId uint   `json:"inboundId"`
	PlanId    uint   `json:"planId"`
	PlanName  string `json:"planName"`
}

var relayDomainLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9_-]{0,61}[a-zA-Z0-9])?$`)

func normalizeRelayServer(raw string) (string, error) {
	server := strings.TrimSpace(raw)
	server = strings.TrimPrefix(server, "[")
	server = strings.TrimSuffix(server, "]")
	if server == "" {
		return "", common.NewError("relay address must not be empty")
	}
	if strings.ContainsAny(server, " \t\r\n/?#@") {
		return "", common.NewErrorf("invalid relay address %q", raw)
	}
	if strings.Contains(server, ":") {
		if _, err := netip.ParseAddr(server); err != nil {
			return "", common.NewErrorf("invalid relay IP address %q", raw)
		}
		return server, nil
	}
	if _, err := netip.ParseAddr(server); err == nil {
		return server, nil
	}
	if len(server) > 253 {
		return "", common.NewErrorf("relay domain %q is too long", raw)
	}
	labels := strings.Split(server, ".")
	for _, label := range labels {
		if label == "" || !relayDomainLabel.MatchString(label) {
			return "", common.NewErrorf("invalid relay domain %q", raw)
		}
	}
	return server, nil
}

// NormalizeRelayEntries trims names and addresses, rejects invalid ports and
// fills a stable name for rows saved before line names were required. It never
// changes the order: that order is the order subscribers receive.
func NormalizeRelayEntries(entries []RelayEntry) ([]RelayEntry, error) {
	if len(entries) == 0 {
		return nil, common.NewError("a relay plan must contain at least one line")
	}
	if len(entries) > 100 {
		return nil, common.NewError("a relay plan supports at most 100 lines")
	}
	out := make([]RelayEntry, 0, len(entries))
	for i, entry := range entries {
		server, err := normalizeRelayServer(entry.Server)
		if err != nil {
			return nil, common.NewErrorf("line %d: %v", i+1, err)
		}
		if entry.ServerPort < 1 || entry.ServerPort > 65535 {
			return nil, common.NewErrorf("line %d: port must be between 1 and 65535", i+1)
		}
		name := strings.TrimSpace(entry.Name)
		if name == "" {
			name = "线路 " + strconv.Itoa(i+1)
		}
		if len([]rune(name)) > 80 {
			return nil, common.NewErrorf("line %d: line name is too long", i+1)
		}
		out = append(out, RelayEntry{Name: name, Server: server, ServerPort: entry.ServerPort})
	}
	return out, nil
}

// ValidateInboundAddrs checks the panel-side export list without rewriting it,
// so per-address TLS/SNI overrides survive a save.
func ValidateInboundAddrs(raw json.RawMessage) error {
	if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
		return nil
	}
	var addrs []struct {
		Server     string `json:"server"`
		ServerPort int    `json:"server_port"`
		Remark     string `json:"remark"`
	}
	if err := json.Unmarshal(raw, &addrs); err != nil {
		return common.NewErrorf("addrs: %v", err)
	}
	if len(addrs) > 100 {
		return common.NewError("an inbound supports at most 100 export lines")
	}
	for i, addr := range addrs {
		if _, err := normalizeRelayServer(addr.Server); err != nil {
			return common.NewErrorf("line %d: %v", i+1, err)
		}
		if addr.ServerPort < 1 || addr.ServerPort > 65535 {
			return common.NewErrorf("line %d: port must be between 1 and 65535", i+1)
		}
	}
	return nil
}

func parseRelayEntries(raw json.RawMessage) ([]RelayEntry, error) {
	var entries []RelayEntry
	if len(strings.TrimSpace(string(raw))) == 0 || string(raw) == "null" {
		return nil, common.NewError("a relay plan must contain at least one line")
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, common.NewErrorf("entries: %v", err)
	}
	return NormalizeRelayEntries(entries)
}

// RelayAddrsJSON converts plan entries to the shape LinkGenerator and the JSON
// subscription builders already understand.
func RelayAddrsJSON(entries []RelayEntry) (json.RawMessage, error) {
	addrs := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		remark := strings.TrimSpace(entry.Name)
		if remark != "" {
			remark = "-" + strings.TrimPrefix(remark, "-")
		}
		addrs = append(addrs, map[string]any{
			"server":      entry.Server,
			"server_port": entry.ServerPort,
			"remark":      remark,
		})
	}
	return json.Marshal(addrs)
}

func ListRelayPlans(db *gorm.DB) ([]RelayPlanView, error) {
	if db == nil {
		db = database.GetDB()
	}
	var plans []model.RelayPlan
	if err := db.Order("name COLLATE NOCASE, id").Find(&plans).Error; err != nil {
		return nil, err
	}
	out := make([]RelayPlanView, 0, len(plans))
	for i := range plans {
		view, err := relayPlanView(db, &plans[i])
		if err != nil {
			return nil, err
		}
		out = append(out, *view)
	}
	return out, nil
}

func relayPlanView(db *gorm.DB, plan *model.RelayPlan) (*RelayPlanView, error) {
	var entries []RelayEntry
	if len(plan.Entries) > 0 {
		_ = json.Unmarshal(plan.Entries, &entries)
	}
	if entries == nil {
		entries = []RelayEntry{}
	}
	view := &RelayPlanView{
		Id: plan.Id, Name: plan.Name, Entries: entries,
		CreatedAt: plan.CreatedAt, UpdatedAt: plan.UpdatedAt,
		UsedBy: []RelayUsage{},
	}
	var bindings []model.SubscriptionRelayBinding
	if err := db.Where("plan_id = ?", plan.Id).Order("group_id, inbound_id").Find(&bindings).Error; err != nil {
		return nil, err
	}
	for _, binding := range bindings {
		usage := RelayUsage{GroupId: binding.GroupId, InboundId: binding.InboundId}
		var group model.SubscriptionGroup
		if err := db.Select("name").First(&group, binding.GroupId).Error; err == nil {
			usage.GroupName = group.Name
		}
		var inbound model.Inbound
		if err := db.Select("tag").First(&inbound, binding.InboundId).Error; err == nil {
			usage.Inbound = inbound.Tag
		}
		view.UsedBy = append(view.UsedBy, usage)
	}
	return view, nil
}

func SaveRelayPlan(id uint, name string, entries []RelayEntry) (*RelayPlanView, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, common.NewError("plan name must not be empty")
	}
	if len([]rune(name)) > 80 {
		return nil, common.NewError("plan name is too long")
	}
	normalized, err := NormalizeRelayEntries(entries)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return nil, err
	}
	db := database.GetDB()
	var duplicate int64
	if err := db.Model(model.RelayPlan{}).Where("name = ? AND id <> ?", name, id).Count(&duplicate).Error; err != nil {
		return nil, err
	}
	if duplicate > 0 {
		return nil, common.NewErrorf("plan name %q is already in use", name)
	}
	now := time.Now().Unix()
	plan := &model.RelayPlan{Id: id, Name: name, Entries: raw}
	if id == 0 {
		plan.CreatedAt = now
		plan.UpdatedAt = now
		if err := db.Create(plan).Error; err != nil {
			return nil, err
		}
	} else {
		var existing model.RelayPlan
		if err := db.First(&existing, id).Error; err != nil {
			return nil, err
		}
		if err := db.Model(&model.RelayPlan{}).Where("id = ?", id).Updates(map[string]any{
			"name": name, "entries": raw, "updated_at": now,
		}).Error; err != nil {
			return nil, err
		}
		plan.CreatedAt = existing.CreatedAt
		plan.UpdatedAt = now
	}
	return relayPlanView(db, plan)
}

func DeleteRelayPlan(id uint) error {
	db := database.GetDB()
	var plan model.RelayPlan
	if err := db.First(&plan, id).Error; err != nil {
		return err
	}
	var used int64
	if err := db.Model(model.SubscriptionRelayBinding{}).Where("plan_id = ?", id).Count(&used).Error; err != nil {
		return err
	}
	if used > 0 {
		return common.NewError("this plan is still assigned; unbind it or choose a replacement first")
	}
	return db.Delete(&model.RelayPlan{}, id).Error
}

func ListRelayBindings(groupID uint) ([]RelayBindingView, error) {
	db := database.GetDB()
	var bindings []model.SubscriptionRelayBinding
	if err := db.Where("group_id = ?", groupID).Order("inbound_id").Find(&bindings).Error; err != nil {
		return nil, err
	}
	out := make([]RelayBindingView, 0, len(bindings))
	for _, binding := range bindings {
		view := RelayBindingView{GroupId: binding.GroupId, InboundId: binding.InboundId, PlanId: binding.PlanId}
		var plan model.RelayPlan
		if err := db.Select("name").First(&plan, binding.PlanId).Error; err == nil {
			view.PlanName = plan.Name
		}
		out = append(out, view)
	}
	return out, nil
}

func AssignRelayPlan(groupID, inboundID, planID uint) error {
	db := database.GetDB()
	var group model.SubscriptionGroup
	if err := db.Select("id").First(&group, groupID).Error; err != nil {
		return err
	}
	var inbound model.Inbound
	if err := db.Select("id").First(&inbound, inboundID).Error; err != nil {
		return err
	}
	if planID == 0 {
		return db.Where("group_id = ? AND inbound_id = ?", groupID, inboundID).
			Delete(&model.SubscriptionRelayBinding{}).Error
	}
	var plan model.RelayPlan
	if err := db.First(&plan, planID).Error; err != nil {
		return err
	}
	entries, err := parseRelayEntries(plan.Entries)
	if err != nil || len(entries) == 0 {
		return common.NewError("an empty relay plan cannot be assigned")
	}
	now := time.Now().Unix()
	var binding model.SubscriptionRelayBinding
	err = db.Where("group_id = ? AND inbound_id = ?", groupID, inboundID).First(&binding).Error
	if err == gorm.ErrRecordNotFound {
		return db.Create(&model.SubscriptionRelayBinding{
			GroupId: groupID, InboundId: inboundID, PlanId: planID, CreatedAt: now, UpdatedAt: now,
		}).Error
	}
	if err != nil {
		return err
	}
	return db.Model(&model.SubscriptionRelayBinding{}).Where("id = ?", binding.Id).
		Updates(map[string]any{"plan_id": planID, "updated_at": now}).Error
}

// SaveInboundRelayAddrs is the "save as inbound default" path. It updates only
// addrs and regenerates stored local links, without restarting the core.
func SaveInboundRelayAddrs(inboundID uint, raw json.RawMessage, hostname string) error {
	if err := ValidateInboundAddrs(raw); err != nil {
		return err
	}
	db := database.GetDB()
	return db.Transaction(func(tx *gorm.DB) error {
		var inbound model.Inbound
		if err := tx.Preload("Tls").First(&inbound, inboundID).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.Inbound{}).Where("id = ?", inboundID).
			Update("addrs", json.RawMessage(raw)).Error; err != nil {
			return err
		}
		inbound.Addrs = raw
		return (&ClientService{}).UpdateLinksByInboundChange(tx, &[]model.Inbound{inbound}, hostname, inbound.Tag)
	})
}

func CleanupRelayBindingsForGroups(tx *gorm.DB, groupIDs []uint) error {
	if len(groupIDs) == 0 {
		return nil
	}
	return tx.Where("group_id IN ?", groupIDs).Delete(&model.SubscriptionRelayBinding{}).Error
}

func CleanupRelayBindingsForInbound(tx *gorm.DB, inboundID uint) error {
	return tx.Where("inbound_id = ?", inboundID).Delete(&model.SubscriptionRelayBinding{}).Error
}
