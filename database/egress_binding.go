package database

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// EgressBindingPlan is one import record whose stable client id, stable
// outbound id and route evidence all agree on an exclusive managed binding.
type EgressBindingPlan struct {
	ClientID    uint   `json:"clientId"`
	OutboundID  uint   `json:"outboundId"`
	ClientName  string `json:"clientName"`
	OutboundTag string `json:"outboundTag"`
	ImportBatch string `json:"importBatch"`
	RemoveRules []int  `json:"-"`
}

type storedRoute struct {
	Config map[string]json.RawMessage
	Route  map[string]json.RawMessage
	Rules  []json.RawMessage
	Final  string
}

func readStoredRoute(db *gorm.DB) (*storedRoute, error) {
	out := &storedRoute{
		Config: map[string]json.RawMessage{},
		Route:  map[string]json.RawMessage{},
	}
	var row model.Setting
	if err := db.Where("key = ?", "config").Limit(1).Find(&row).Error; err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace([]byte(row.Value))) == 0 {
		return out, nil
	}
	if err := json.Unmarshal([]byte(row.Value), &out.Config); err != nil {
		return nil, fmt.Errorf("stored config is not valid JSON: %w", err)
	}
	rawRoute, ok := out.Config["route"]
	if !ok || len(bytes.TrimSpace(rawRoute)) == 0 || bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
		return out, nil
	}
	if err := json.Unmarshal(rawRoute, &out.Route); err != nil {
		return nil, fmt.Errorf("stored route is not valid JSON: %w", err)
	}
	if rawRules, ok := out.Route["rules"]; ok && len(bytes.TrimSpace(rawRules)) > 0 && !bytes.Equal(bytes.TrimSpace(rawRules), []byte("null")) {
		if err := json.Unmarshal(rawRules, &out.Rules); err != nil {
			return nil, fmt.Errorf("stored route rules are not a JSON array: %w", err)
		}
	}
	if rawFinal, ok := out.Route["final"]; ok {
		_ = json.Unmarshal(rawFinal, &out.Final)
		out.Final = strings.TrimSpace(out.Final)
	}
	return out, nil
}

func (r *storedRoute) encode() ([]byte, error) {
	rulesJSON, err := json.Marshal(r.Rules)
	if err != nil {
		return nil, err
	}
	r.Route["rules"] = rulesJSON
	routeJSON, err := json.Marshal(r.Route)
	if err != nil {
		return nil, err
	}
	r.Config["route"] = routeJSON
	return json.MarshalIndent(r.Config, "", "  ")
}

func writeStoredConfig(tx *gorm.DB, value []byte) error {
	res := tx.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(value))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	return tx.Create(&model.Setting{Key: "config", Value: string(value)}).Error
}

// PreflightEgressBindings reports which import batches can be proven as
// exclusive managed bindings and lists every manual/shared/conditional/renamed
// ambiguity that must keep its old routing behaviour.
func PreflightEgressBindings(db *gorm.DB) (*DataMigrationReport, []EgressBindingPlan, error) {
	report := &DataMigrationReport{
		Step:      "client_egress_bindings",
		Valid:     true,
		Conflicts: []DataConflict{},
		Counts:    map[string]int64{},
	}
	plans := []EgressBindingPlan{}

	clientNames := map[uint]string{}
	var clientRows []struct {
		Id   uint
		Name string
	}
	if err := db.Model(&model.Client{}).Select("id, name").Find(&clientRows).Error; err != nil {
		return nil, nil, err
	}
	for _, c := range clientRows {
		clientNames[c.Id] = c.Name
	}
	type outboundInfo struct {
		ID   uint
		Type string
		Tag  string
	}
	outboundsByTag := map[string]outboundInfo{}
	var outboundRows []struct {
		Id   uint
		Type string
		Tag  string
	}
	if err := db.Model(&model.Outbound{}).Select("id, type, tag").Find(&outboundRows).Error; err != nil {
		return nil, nil, err
	}
	for _, o := range outboundRows {
		info := outboundInfo{ID: o.Id, Type: o.Type, Tag: o.Tag}
		outboundsByTag[o.Tag] = info
	}
	existingByClient := map[uint]uint{}
	existingByOutbound := map[uint]uint{}
	var existing []model.ClientEgressBinding
	if err := db.Find(&existing).Error; err != nil {
		return nil, nil, err
	}
	for _, b := range existing {
		existingByClient[b.ClientId] = b.OutboundId
		existingByOutbound[b.OutboundId] = b.ClientId
	}

	route, err := readStoredRoute(db)
	if err != nil {
		report.Valid = false
		report.Conflicts = append(report.Conflicts, DataConflict{
			Severity: "error", Kind: "config_invalid", Table: "settings", Field: "config", Count: 1,
			Message: err.Error(),
		})
		return report, plans, nil
	}

	routeIndex := BuildRouteIndex(route.Rules, route.Final)
	implicitDefaultTag := ""
	if route.Final == "" {
		var first model.Outbound
		res := db.Model(&model.Outbound{}).Select("id", "tag").Order("id ASC").Limit(1).Scan(&first)
		if res.Error != nil {
			return nil, nil, res.Error
		}
		if first.Id != 0 {
			implicitDefaultTag = first.Tag
		}
	}
	type claim struct {
		item    EgressBindingPlan
		verdict string
		reason  string
	}
	claims := []claim{}
	seenPair := map[string]int{}
	conflictedClients := map[uint]bool{}
	addConflict := func(severity, kind string, clientID, relatedID uint, field, msg string, count int) {
		if count == 0 {
			count = 1
		}
		if severity == "error" {
			report.Valid = false
		}
		report.Conflicts = append(report.Conflicts, DataConflict{
			Severity: severity, Kind: kind, Table: "client_egress_bindings",
			ObjectID: clientID, RelatedID: relatedID, Field: field, Count: count, Message: msg,
		})
		if clientID != 0 {
			conflictedClients[clientID] = true
		}
	}

	var batchLastID uint
	for {
		var batches []model.ImportBatch
		if err := db.Model(&model.ImportBatch{}).
			Where("id > ?", batchLastID).Order("id ASC").Limit(500).Find(&batches).Error; err != nil {
			return nil, nil, err
		}
		if len(batches) == 0 {
			break
		}
		for _, batch := range batches {
			batchLastID = batch.Id
			report.Counts["import_batches_scanned"]++
			var parsed struct {
				Items []struct {
					ClientID    uint   `json:"clientId"`
					ClientName  string `json:"clientName"`
					OutboundTag string `json:"outboundTag"`
				} `json:"items"`
			}
			if err := json.Unmarshal([]byte(batch.Result), &parsed); err != nil {
				addConflict("warning", "import_result_invalid", 0, batch.Id, "batchId", "import batch result cannot be read; its clients stay on existing rules", 1)
				continue
			}
			for _, item := range parsed.Items {
				report.Counts["items_scanned"]++
				plan := EgressBindingPlan{
					ClientID: item.ClientID, ClientName: item.ClientName,
					OutboundTag: item.OutboundTag, ImportBatch: batch.BatchId,
				}
				key := fmt.Sprintf("%d/%s", item.ClientID, item.OutboundTag)
				if _, dup := seenPair[key]; dup {
					continue
				}
				seenPair[key] = 1

				currentName, clientOK := clientNames[item.ClientID]
				if !clientOK {
					addConflict("warning", "client_missing_or_reused", item.ClientID, 0, "clientId", "import record refers to a deleted client; same-name recreated clients do not inherit the binding", 1)
					continue
				}
				plan.ClientName = currentName
				outbound, outboundOK := outboundsByTag[item.OutboundTag]
				if !outboundOK {
					addConflict("warning", "outbound_missing", item.ClientID, 0, "outboundTag", "import outbound tag no longer exists; keeping existing route behaviour", 1)
					continue
				}
				plan.OutboundID = outbound.ID
				if outbound.Type == "direct" || outbound.Type == "block" {
					addConflict("warning", "unsupported_outbound", item.ClientID, outbound.ID, "outboundId", "direct/block outbounds are not managed exclusive egress resources", 1)
					continue
				}
				if boundOutbound, ok := existingByClient[item.ClientID]; ok {
					if boundOutbound == outbound.ID {
						report.Counts["already_bound"]++
						plan.RemoveRules = routeIndex.RemoveIndices(currentName, item.OutboundTag)
						plans = append(plans, plan)
					} else {
						addConflict("warning", "client_already_bound", item.ClientID, boundOutbound, "clientId", "client already has a different managed binding", 1)
					}
					continue
				}
				if boundClient, ok := existingByOutbound[outbound.ID]; ok && boundClient != item.ClientID {
					addConflict("warning", "outbound_conflict", item.ClientID, outbound.ID, "outboundId", "outbound is already bound to another client", 1)
					continue
				}
				if implicitDefaultTag != "" && implicitDefaultTag == item.OutboundTag {
					addConflict("warning", "outbound_shared", item.ClientID, outbound.ID, "route", "route.final is unset and this outbound is the implicit default shared with unbound users; old rules preserved", 1)
					continue
				}
				_, reason, ok := routeIndex.Exclusive(currentName, item.OutboundTag)
				if !ok {
					addConflict("warning", reason, item.ClientID, outbound.ID, "route", "route evidence does not prove an exclusive first-match route; old rules preserved", 1)
					continue
				}
				plan.RemoveRules = routeIndex.RemoveIndices(currentName, item.OutboundTag)
				claims = append(claims, claim{item: plan, verdict: "ok"})
			}
		}
		if len(batches) < 500 {
			break
		}
	}

	// Two import records claiming the same outbound for different clients are
	// conflicts for both sides rather than a guess based on tag/name order.
	byOutbound := map[uint][]EgressBindingPlan{}
	for _, c := range claims {
		byOutbound[c.item.OutboundID] = append(byOutbound[c.item.OutboundID], c.item)
	}
	for outboundID, group := range byOutbound {
		distinct := map[uint]bool{}
		for _, p := range group {
			distinct[p.ClientID] = true
		}
		if len(distinct) > 1 {
			report.Counts["outbound_conflicts"]++
			for _, p := range group {
				addConflict("warning", "outbound_conflict", p.ClientID, outboundID, "outboundId", "more than one import record claims this outbound; none is bound", 1)
			}
			continue
		}
		// Deduplicate same client/outbound repeated across batches.
		plans = append(plans, group[0])
	}
	sort.Slice(plans, func(i, j int) bool {
		if plans[i].ClientID == plans[j].ClientID {
			return plans[i].OutboundID < plans[j].OutboundID
		}
		return plans[i].ClientID < plans[j].ClientID
	})
	report.Counts["bindings_planned"] = int64(len(plans))
	report.Counts["conflicts"] = int64(len(report.Conflicts))

	// List simple manual routes for clients not covered by approved binding
	// plans so the operator can see exactly what was intentionally left
	// untouched. Rejected/conflicting candidates are never marked covered.
	nameToClientID := make(map[string]uint, len(clientNames))
	for id, name := range clientNames {
		nameToClientID[name] = id
	}
	coveredClients := make(map[uint]bool, len(plans))
	for _, plan := range plans {
		coveredClients[plan.ClientID] = true
	}
	for _, raw := range route.Rules {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil {
			continue
		}
		action := ruleAction(object)
		if action != "" && action != "route" {
			continue
		}
		tag := ruleOutbound(object)
		if tag == "" {
			continue
		}
		users, ok := jsonStringList(object["auth_user"])
		if !ok || len(users) != 1 {
			continue
		}
		clientID := nameToClientID[users[0]]
		if clientID == 0 || conflictedClients[clientID] {
			continue
		}
		if coveredClients[clientID] {
			continue
		}
		// Conditional rules for this user are not exclusive either; still list
		// them once so nothing is silently claimed.
		if ruleIsSimpleUserRoute(raw, users[0], tag) {
			addConflict("warning", "manual_route_preserved", clientID, 0, "route", "manual/import route without proven stable binding kept unchanged", 1)
		} else {
			addConflict("warning", "conditional_or_priority_conflict", clientID, 0, "route", "conditional route kept unchanged", 1)
		}
	}
	report.Counts["conflicts"] = int64(len(report.Conflicts))
	return report, plans, nil
}

func backfillEgressBindings(tx *gorm.DB) error {
	report, plans, err := PreflightEgressBindings(tx)
	if err != nil {
		return err
	}
	if !report.Valid {
		return &DataMigrationError{Report: report}
	}
	route, err := readStoredRoute(tx)
	if err != nil {
		return err
	}
	// Only insert plans that are not already present (idempotent if a marker
	// was lost). The pre-input state is empty for a real upgrade.
	toInsert := make([]model.ClientEgressBinding, 0, len(plans))
	now := time.Now().Unix()
	seenBinding := make(map[string]bool, len(plans))
	for _, p := range plans {
		key := fmt.Sprintf("%d/%d", p.ClientID, p.OutboundID)
		if seenBinding[key] {
			continue
		}
		seenBinding[key] = true
		toInsert = append(toInsert, model.ClientEgressBinding{
			ClientId: p.ClientID, OutboundId: p.OutboundID, CreatedAt: now,
		})
	}
	if len(toInsert) > 0 {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&toInsert, copyBatchSize).Error; err != nil {
			return err
		}
	}
	// Remove the verified auto rules from stored config; generated managed
	// rules are added at config build time in the same position (after leading
	// sniff/hijack-dns rules), while all manual rules stay untouched.
	removeIndices := make(map[int]bool)
	for _, p := range plans {
		for _, idx := range p.RemoveRules {
			removeIndices[idx] = true
		}
	}
	keptRules := make([]json.RawMessage, 0, len(route.Rules))
	removed := int64(0)
	for i, raw := range route.Rules {
		if removeIndices[i] {
			removed++
			continue
		}
		keptRules = append(keptRules, raw)
	}
	if removed > 0 {
		route.Rules = keptRules
		encoded, err := route.encode()
		if err != nil {
			return err
		}
		if err := writeStoredConfig(tx, encoded); err != nil {
			return err
		}
	}
	conflictsJSON, err := json.Marshal(report.Conflicts)
	if err != nil {
		return err
	}
	if err := setDataMarker(tx, "migration_02b_conflicts", string(conflictsJSON)); err != nil {
		return err
	}
	marker := fmt.Sprintf("bindings=%d;conflicts=%d;removed_rules=%d",
		report.Counts["bindings_planned"], len(report.Conflicts), removed)
	return setDataMarker(tx, dataMarker02B, marker)
}
