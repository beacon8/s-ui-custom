package service

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

const OutboundAddressReasonBinding = "binding"

type managedBindingRule struct {
	ClientId    uint
	OutboundId  uint
	ClientName  string
	OutboundTag string
}

// CreateImportBindings writes one exclusive binding per imported
// client/outbound pair inside the import transaction. Any existing binding on
// an outbound makes the whole batch fail and roll back.
func CreateImportBindings(tx *gorm.DB, clients []*model.Client, outbounds []*model.Outbound) error {
	if len(clients) != len(outbounds) {
		return common.NewError("import binding data is incomplete")
	}
	if len(clients) == 0 {
		return nil
	}
	outboundIDs := make([]uint, 0, len(outbounds))
	for _, o := range outbounds {
		if o == nil || o.Id == 0 {
			return common.NewError("import outbound was not saved")
		}
		if o.Type == "direct" || o.Type == "block" {
			return common.NewErrorf("outbound %q of type %s cannot be an exclusive managed binding", o.Tag, o.Type)
		}
		outboundIDs = append(outboundIDs, o.Id)
	}
	var boundOutbounds []uint
	if err := tx.Model(&model.ClientEgressBinding{}).
		Where("outbound_id IN ?", outboundIDs).
		Pluck("outbound_id", &boundOutbounds).Error; err != nil {
		return err
	}
	if len(boundOutbounds) > 0 {
		boundSet := make(map[uint]bool, len(boundOutbounds))
		for _, id := range boundOutbounds {
			boundSet[id] = true
		}
		for _, o := range outbounds {
			if boundSet[o.Id] {
				return common.NewErrorf("outbound %q is already exclusively bound", o.Tag)
			}
		}
	}
	now := time.Now().Unix()
	rows := make([]model.ClientEgressBinding, 0, len(clients))
	for i, client := range clients {
		if client == nil || client.Id == 0 {
			return common.NewError("import client was not saved")
		}
		rows = append(rows, model.ClientEgressBinding{
			ClientId: client.Id, OutboundId: outbounds[i].Id, CreatedAt: now,
		})
	}
	if err := tx.Create(&rows).Error; err != nil {
		return common.NewError("unable to save exclusive bindings: ", err.Error())
	}
	return nil
}

func loadBindingRules(db *gorm.DB) ([]managedBindingRule, error) {
	var rows []managedBindingRule
	err := db.Table("client_egress_bindings").
		Select("client_egress_bindings.client_id, client_egress_bindings.outbound_id, clients.name AS client_name, outbounds.tag AS outbound_tag").
		Joins("JOIN clients ON clients.id = client_egress_bindings.client_id").
		Joins("JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
		Order("client_egress_bindings.client_id ASC").
		Scan(&rows).Error
	return rows, err
}

func bindingPairSet(rows []managedBindingRule) [][2]string {
	pairs := make([][2]string, 0, len(rows))
	for _, row := range rows {
		pairs = append(pairs, [2]string{row.ClientName, row.OutboundTag})
	}
	return pairs
}

// injectManagedRouteRules adds the generated auth_user rules for managed
// bindings after the leading sniff/hijack-dns rules. Generated rules already
// present in the input are stripped first, so saving the whole config from the
// admin UI cannot duplicate them. Manual rules keep their relative order.
func injectManagedRouteRules(db *gorm.DB, routeRaw json.RawMessage) (json.RawMessage, error) {
	rows, err := loadBindingRules(db)
	if err != nil {
		return nil, err
	}
	route := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(routeRaw)) > 0 && !bytes.Equal(bytes.TrimSpace(routeRaw), []byte("null")) {
		if err := json.Unmarshal(routeRaw, &route); err != nil {
			return nil, common.NewError("cannot read route: ", err.Error())
		}
	}
	var rules []json.RawMessage
	if raw, ok := route["rules"]; ok && len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &rules); err != nil {
			return nil, common.NewError("cannot read route rules: ", err.Error())
		}
	}
	pairs := bindingPairSet(rows)
	filtered := make([]json.RawMessage, 0, len(rules))
	for _, rule := range rules {
		managed := false
		for _, pair := range pairs {
			if database.IsExactManagedRule(rule, pair[0], pair[1]) {
				managed = true
				break
			}
		}
		if managed {
			continue
		}
		filtered = append(filtered, rule)
	}
	if len(rows) == 0 {
		if len(filtered) == len(rules) {
			return routeRaw, nil
		}
	} else {
		insertAt := 0
		for insertAt < len(filtered) {
			var probe struct {
				Action string `json:"action"`
			}
			if err := json.Unmarshal(filtered[insertAt], &probe); err != nil {
				break
			}
			if probe.Action == "sniff" || probe.Action == "hijack-dns" {
				insertAt++
				continue
			}
			break
		}
		merged := make([]json.RawMessage, 0, len(filtered)+len(rows))
		merged = append(merged, filtered[:insertAt]...)
		for _, row := range rows {
			if row.ClientName == "" || row.OutboundTag == "" {
				continue
			}
			encoded, err := json.Marshal(map[string]any{
				"auth_user": []string{row.ClientName},
				"action":    "route",
				"outbound":  row.OutboundTag,
			})
			if err != nil {
				return nil, err
			}
			merged = append(merged, encoded)
		}
		merged = append(merged, filtered[insertAt:]...)
		filtered = merged
	}
	encodedRules, err := json.Marshal(filtered)
	if err != nil {
		return nil, err
	}
	route["rules"] = encodedRules
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return nil, err
	}
	return encodedRoute, nil
}

// stripManagedRouteRules removes the canonical generated managed block before
// a full base-config save is stored. If a managed rule was moved out of the
// leading block, duplicated, or partially removed, the save is rejected with an
// explicit error instead of silently reordering the operator's rules. Unknown
// top-level keys and manual rules are preserved raw.
func stripManagedRouteRules(db *gorm.DB, data json.RawMessage) (json.RawMessage, error) {
	rows, err := loadBindingRules(db)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return data, nil
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, common.NewError("cannot read config: ", err.Error())
	}
	rawRoute, ok := config["route"]
	if !ok || len(bytes.TrimSpace(rawRoute)) == 0 || bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
		return data, nil
	}
	var route map[string]json.RawMessage
	if err := json.Unmarshal(rawRoute, &route); err != nil {
		return nil, common.NewError("cannot read route: ", err.Error())
	}
	var rules []json.RawMessage
	if raw, ok := route["rules"]; ok && len(bytes.TrimSpace(raw)) > 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &rules); err != nil {
			return nil, common.NewError("cannot read route rules: ", err.Error())
		}
	}
	expected := make(map[string]bool, len(rows))
	owner := make(map[string]string, len(rows))
	for _, row := range rows {
		key := row.ClientName + "\x00" + row.OutboundTag
		expected[key] = true
		owner[key] = row.ClientName
	}
	hasManaged := false
	for _, rule := range rules {
		if user, tag, ok := database.ExactManagedRulePair(rule); ok {
			if expected[user+"\x00"+tag] {
				hasManaged = true
				break
			}
		}
	}
	if !hasManaged {
		return data, nil
	}
	insertAt := 0
	for insertAt < len(rules) {
		action, _, ok := database.RouteRuleSummary(rules[insertAt])
		if !ok {
			break
		}
		if action == "sniff" || action == "hijack-dns" {
			insertAt++
			continue
		}
		break
	}
	if insertAt+len(expected) > len(rules) {
		return nil, common.NewError("the managed route block is incomplete or was moved; keep the generated auth_user rules together after sniff/hijack-dns")
	}
	seen := make(map[string]bool, len(expected))
	for i := insertAt; i < insertAt+len(expected); i++ {
		user, tag, ok := database.ExactManagedRulePair(rules[i])
		if !ok {
			return nil, common.NewErrorf("managed route rules were moved or modified at rule #%d; rebind through the exclusive binding instead of editing generated rules", i+1)
		}
		key := user + "\x00" + tag
		if !expected[key] {
			return nil, common.NewErrorf("managed route rule for client %q is not part of the current binding set (rule #%d)", user, i+1)
		}
		if seen[key] {
			return nil, common.NewErrorf("duplicate managed route rule for client %q at rule #%d", user, i+1)
		}
		seen[key] = true
	}
	if len(seen) != len(expected) {
		return nil, common.NewError("the managed route block is incomplete; all exclusive bindings must keep their generated rules together")
	}
	for i := insertAt + len(expected); i < len(rules); i++ {
		user, tag, ok := database.ExactManagedRulePair(rules[i])
		if ok && expected[user+"\x00"+tag] {
			return nil, common.NewErrorf("managed route rule for client %q was moved after manual rules (rule #%d); update the binding instead", user, i+1)
		}
	}
	kept := make([]json.RawMessage, 0, len(rules)-len(expected))
	kept = append(kept, rules[:insertAt]...)
	kept = append(kept, rules[insertAt+len(expected):]...)
	encodedRules, err := json.Marshal(kept)
	if err != nil {
		return nil, err
	}
	route["rules"] = encodedRules
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return nil, err
	}
	config["route"] = encodedRoute
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, err
	}
	return encoded, nil
}

// validateBindingsAgainstManualRules rejects a config save that would break an
// exclusive binding: a manual rule using a bound outbound tag, route.final
// pointing at it, or a manual rule explicitly naming a bound client. Global
// manual rules (domain/port/etc.) and rules for unbound users stay legal.
func validateBindingsAgainstManualRules(db *gorm.DB, data json.RawMessage) error {
	rows, err := loadBindingRules(db)
	if err != nil || len(rows) == 0 {
		return err
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(data, &config); err != nil {
		return common.NewError("cannot read config: ", err.Error())
	}
	rawRoute, ok := config["route"]
	if !ok || len(bytes.TrimSpace(rawRoute)) == 0 || bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
		return nil
	}
	var route struct {
		Rules []json.RawMessage `json:"rules"`
		Final string            `json:"final"`
	}
	if err := json.Unmarshal(rawRoute, &route); err != nil {
		return common.NewError("cannot read route: ", err.Error())
	}
	tagOwner := make(map[string]string, len(rows))
	for _, row := range rows {
		tagOwner[row.OutboundTag] = row.ClientName
	}
	if owner, exists := tagOwner[strings.TrimSpace(route.Final)]; exists {
		return common.NewErrorf("route.final %q is exclusively bound to client %q; change the binding or route.final before saving", route.Final, owner)
	}
	for i, raw := range route.Rules {
		action, outbound, ok := database.RouteRuleSummary(raw)
		if !ok {
			return common.NewErrorf("manual rule #%d is not a JSON object", i+1)
		}
		if action != "" && action != "route" && action != "reject" {
			continue
		}
		if outbound != "" {
			if owner, exists := tagOwner[outbound]; exists {
				return common.NewErrorf("manual rule #%d references exclusively bound outbound %q of client %q; rebind or remove the binding first", i+1, outbound, owner)
			}
		}
		for _, row := range rows {
			if database.RouteRuleMentionsUser(raw, row.ClientName) {
				return common.NewErrorf("manual rule #%d targets client %q whose egress is exclusively bound to %q; update the binding or remove the manual rule first", i+1, row.ClientName, row.OutboundTag)
			}
		}
	}
	return nil
}

func deleteBindingsForClients(tx *gorm.DB, clientIDs []uint) ([]model.ClientEgressBinding, error) {
	if len(clientIDs) == 0 {
		return nil, nil
	}
	var removed []model.ClientEgressBinding
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var chunk []model.ClientEgressBinding
		if err := tx.Where("client_id IN ?", clientIDs[start:end]).Find(&chunk).Error; err != nil {
			return nil, err
		}
		removed = append(removed, chunk...)
		if err := tx.Where("client_id IN ?", clientIDs[start:end]).Delete(&model.ClientEgressBinding{}).Error; err != nil {
			return nil, err
		}
	}
	return removed, nil
}

func deleteBindingForOutboundTx(tx *gorm.DB, outboundID uint) error {
	if outboundID == 0 {
		return nil
	}
	return tx.Where("outbound_id = ?", outboundID).Delete(&model.ClientEgressBinding{}).Error
}

func storedConfigReferencesOutbound(tx *gorm.DB, tag string) (bool, error) {
	var row model.Setting
	if err := tx.Where("key = ?", "config").Limit(1).Find(&row).Error; err != nil {
		return false, err
	}
	if strings.TrimSpace(row.Value) == "" {
		return false, nil
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal([]byte(row.Value), &cfg); err != nil {
		return true, nil
	}
	rawRoute := cfg["route"]
	if len(rawRoute) == 0 {
		return false, nil
	}
	var value any
	if err := json.Unmarshal(rawRoute, &value); err != nil {
		return true, nil
	}
	return jsonValueReferencesOutbound(value, tag), nil
}

func jsonValueReferencesOutbound(value any, tag string) bool {
	switch typed := value.(type) {
	case map[string]any:
		for k, v := range typed {
			if (k == "outbound" || k == "final") && v == tag {
				return true
			}
			if jsonValueReferencesOutbound(v, tag) {
				return true
			}
		}
	case []any:
		for _, item := range typed {
			if jsonValueReferencesOutbound(item, tag) {
				return true
			}
		}
	}
	return false
}

// cleanupDeletedClientOutbounds removes generated outbounds whose bound client
// was deleted, unless another binding, a manual rule or route.final still uses
// the tag. Returns true when the effective config changed.
func cleanupDeletedClientOutbounds(tx *gorm.DB, removed []model.ClientEgressBinding) (bool, error) {
	if len(removed) == 0 {
		return false, nil
	}
	changed := true
	seen := map[uint]bool{}
	for _, binding := range removed {
		if seen[binding.OutboundId] {
			continue
		}
		seen[binding.OutboundId] = true
		var outbound model.Outbound
		if err := tx.First(&outbound, binding.OutboundId).Error; err != nil {
			if database.IsNotFound(err) {
				continue
			}
			return false, err
		}
		var otherBindings int64
		if err := tx.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", outbound.Id).Count(&otherBindings).Error; err != nil {
			return false, err
		}
		if otherBindings > 0 {
			continue
		}
		referenced, err := storedConfigReferencesOutbound(tx, outbound.Tag)
		if err != nil {
			return false, err
		}
		if referenced {
			continue
		}
		if outbound.Type == "direct" || outbound.Type == "block" {
			continue
		}
		if err := tx.Where("id = ?", outbound.Id).Delete(&model.Outbound{}).Error; err != nil {
			return false, err
		}
	}
	return changed, nil
}

// loadBindingAddresses resolves the page's users through their stable bindings
// in a constant number of queries. It never builds the whole core config or
// scans route rules.
func loadBindingAddresses(db *gorm.DB, names []string) (map[string]OutboundAddress, error) {
	result := make(map[string]OutboundAddress)
	if len(names) == 0 {
		return result, nil
	}
	type row struct {
		ClientId   uint
		Name       string
		OutboundId uint
		Tag        string
		Type       string
		Options    []byte
	}
	for start := 0; start < len(names); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(names) {
			end = len(names)
		}
		var rows []row
		err := db.Table("clients").
			Select("clients.id AS client_id, clients.name AS name, outbounds.id AS outbound_id, outbounds.tag AS tag, outbounds.type AS type, outbounds.options AS options").
			Joins("JOIN client_egress_bindings ON client_egress_bindings.client_id = clients.id").
			Joins("JOIN outbounds ON outbounds.id = client_egress_bindings.outbound_id").
			Where("clients.name IN ?", names[start:end]).
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			addr := OutboundAddress{Outbound: r.Tag, Type: r.Type, RuleIndex: -1}
			var options struct {
				Server     string `json:"server"`
				ServerPort uint16 `json:"server_port"`
			}
			if len(r.Options) > 0 {
				_ = json.Unmarshal(r.Options, &options)
			}
			switch {
			case strings.EqualFold(r.Type, "direct"):
				addr.Status = OutboundAddressStatusDirect
				addr.Reason = "direct"
			case strings.EqualFold(r.Type, "selector") || strings.EqualFold(r.Type, "urltest"):
				addr.Status = OutboundAddressStatusMulti
				addr.Reason = strings.ToLower(r.Type)
			case strings.EqualFold(r.Type, "block"):
				addr = OutboundAddress{Status: OutboundAddressStatusUnbound, Reason: "reject", RuleIndex: -1}
			case strings.TrimSpace(options.Server) != "":
				addr.Status = OutboundAddressStatusOK
				addr.Address = strings.TrimSpace(options.Server)
				addr.Port = options.ServerPort
				addr.Reason = OutboundAddressReasonBinding
			default:
				addr.Status = OutboundAddressStatusNone
				addr.Reason = "no-address"
			}
			result[r.Name] = addr
		}
	}
	return result, nil
}

// GetBindingByClientIDs is a small read helper for projections/tests.
func GetBindingByClientIDs(db *gorm.DB, clientIDs []uint) (map[uint]uint, error) {
	if db == nil {
		db = database.GetDB()
	}
	out := make(map[uint]uint)
	if len(clientIDs) == 0 {
		return out, nil
	}
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var rows []model.ClientEgressBinding
		if err := db.Where("client_id IN ?", clientIDs[start:end]).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.ClientId] = row.OutboundId
		}
	}
	return out, nil
}
