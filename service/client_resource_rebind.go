package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// clientRebindMaxSafeID is the largest integer exactly representable in a
// JavaScript JSON number. Rebind IDs are capped here because the request is
// shared with the browser client; decimal/exponent/string/float forms are
// rejected by parseClientRebindID rather than coerced.
const clientRebindMaxSafeID uint64 = 1<<53 - 1

type clientRebindPair struct {
	Index            int
	ClientID         uint
	ExpectedOutbound *uint
	OutboundID       uint
}

func parseClientRebindID(field string, raw json.RawMessage) (uint, *ClientResourceError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, clientFieldErr("INVALID_PARAMS", field, field+" must be a canonical safe positive integer")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return 0, clientFieldErr("INVALID_PARAMS", field, field+" must be a canonical safe positive integer")
	}
	num, ok := value.(json.Number)
	if !ok {
		return 0, clientFieldErr("INVALID_PARAMS", field, field+" must be a canonical safe positive integer")
	}
	text := string(num)
	if len(text) == 0 || text[0] < '1' || text[0] > '9' {
		return 0, clientFieldErr("INVALID_PARAMS", field, field+" must be a canonical safe positive integer")
	}
	for i := 1; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, clientFieldErr("INVALID_PARAMS", field, field+" must be a canonical safe positive integer")
		}
	}
	u, err := strconv.ParseUint(text, 10, 64)
	if err != nil || u == 0 || u > clientRebindMaxSafeID || uint64(uint(u)) != u {
		return 0, clientFieldErr("INVALID_PARAMS", field, field+" must be a canonical safe positive integer")
	}
	return uint(u), nil
}

func parseClientRebindParams(params map[string]json.RawMessage) (bool, []clientRebindPair, *ClientResourceError) {
	for key := range params {
		if key != "dryRun" && key != "pairs" {
			return false, nil, clientFieldErr("INVALID_PARAMS", "params."+key, "rebindOutbounds accepts only dryRun and pairs")
		}
	}
	rawDryRun, ok := params["dryRun"]
	if !ok {
		return false, nil, clientFieldErr("INVALID_PARAMS", "dryRun", "dryRun is required")
	}
	if ce := rejectNullField("dryRun", rawDryRun); ce != nil {
		return false, nil, clientFieldErr("INVALID_PARAMS", "dryRun", "dryRun must be a boolean")
	}
	var dryRun bool
	if err := json.Unmarshal(rawDryRun, &dryRun); err != nil {
		return false, nil, clientFieldErr("INVALID_PARAMS", "dryRun", "dryRun must be a boolean")
	}
	rawPairs, ok := params["pairs"]
	if !ok {
		return false, nil, clientFieldErr("INVALID_PARAMS", "pairs", "pairs is required")
	}
	if ce := rejectNullField("pairs", rawPairs); ce != nil {
		return false, nil, clientFieldErr("INVALID_PARAMS", "pairs", "pairs must be a non-empty array of pair objects")
	}
	trimmed := bytes.TrimSpace(rawPairs)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false, nil, clientFieldErr("INVALID_PARAMS", "pairs", "pairs must be a non-empty array of pair objects")
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil || len(rawItems) == 0 {
		return false, nil, clientFieldErr("INVALID_PARAMS", "pairs", "pairs must be a non-empty array of pair objects")
	}
	pairs := make([]clientRebindPair, 0, len(rawItems))
	seenClients := make(map[uint]bool, len(rawItems))
	seenOutbounds := make(map[uint]bool, len(rawItems))
	for i, rawItem := range rawItems {
		itemTrimmed := bytes.TrimSpace(rawItem)
		if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' {
			return false, nil, clientFieldErr("INVALID_PARAMS", fmt.Sprintf("pairs[%d]", i), "pair must be an object")
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(itemTrimmed, &fields); err != nil {
			return false, nil, clientFieldErr("INVALID_PARAMS", fmt.Sprintf("pairs[%d]", i), "pair must be an object")
		}
		for key := range fields {
			if key != "clientId" && key != "expectedOutboundId" && key != "outboundId" {
				return false, nil, clientFieldErr("INVALID_PARAMS", fmt.Sprintf("pairs[%d].%s", i, key), "unknown pair field")
			}
		}
		for _, key := range []string{"clientId", "expectedOutboundId", "outboundId"} {
			if _, present := fields[key]; !present {
				return false, nil, clientFieldErr("INVALID_PARAMS", fmt.Sprintf("pairs[%d].%s", i, key), key+" is required")
			}
		}
		clientID, ce := parseClientRebindID(fmt.Sprintf("pairs[%d].clientId", i), fields["clientId"])
		if ce != nil {
			return false, nil, ce
		}
		if seenClients[clientID] {
			return false, nil, clientFieldErr("INVALID_PARAMS", fmt.Sprintf("pairs[%d].clientId", i), "clientId must appear only once in pairs")
		}
		seenClients[clientID] = true
		var expected *uint
		if !bytes.Equal(bytes.TrimSpace(fields["expectedOutboundId"]), []byte("null")) {
			expectedID, ce := parseClientRebindID(fmt.Sprintf("pairs[%d].expectedOutboundId", i), fields["expectedOutboundId"])
			if ce != nil {
				return false, nil, ce
			}
			expected = &expectedID
		}
		outboundID, ce := parseClientRebindID(fmt.Sprintf("pairs[%d].outboundId", i), fields["outboundId"])
		if ce != nil {
			return false, nil, ce
		}
		if seenOutbounds[outboundID] {
			return false, nil, &ClientResourceError{
				Code: "OUTBOUND_CONFLICT", Field: fmt.Sprintf("pairs[%d].outboundId", i),
				Message: "an outbound can be bound to only one client; duplicate outboundId in pairs",
			}
		}
		seenOutbounds[outboundID] = true
		pairs = append(pairs, clientRebindPair{Index: i, ClientID: clientID, ExpectedOutbound: expected, OutboundID: outboundID})
	}
	return dryRun, pairs, nil
}

func validateClientRebindPairMapping(pairs []clientRebindPair, targetIDs []uint) *ClientResourceError {
	targetSet := make(map[uint]bool, len(targetIDs))
	for _, id := range targetIDs {
		targetSet[id] = true
	}
	if len(pairs) != len(targetIDs) {
		return clientFieldErr("INVALID_PARAMS", "pairs", "pairs must map one-to-one to the target clients")
	}
	for _, pair := range pairs {
		if !targetSet[pair.ClientID] {
			return clientFieldErr("INVALID_PARAMS", fmt.Sprintf("pairs[%d].clientId", pair.Index), "clientId is not in the target")
		}
	}
	return nil
}

func loadClientRebindBindingsTx(tx *gorm.DB, clientIDs []uint) (map[uint]uint, *ClientResourceError) {
	rows, err := loadClientBindingsTx(tx, clientIDs)
	if err != nil {
		return nil, clientDBError("rebind bindings read", err)
	}
	byClient := make(map[uint]uint, len(rows))
	for _, row := range rows {
		byClient[row.ClientId] = row.OutboundId
	}
	return byClient, nil
}

func clientRebindExpectedMismatch(pair clientRebindPair, current uint, bound bool) *ClientResourceError {
	expectedVal := any(nil)
	if pair.ExpectedOutbound != nil {
		expectedVal = *pair.ExpectedOutbound
	}
	currentVal := any(nil)
	if bound {
		currentVal = current
	}
	return &ClientResourceError{
		Code: "REBIND_CONFLICT", Field: fmt.Sprintf("pairs[%d].expectedOutboundId", pair.Index),
		Message: "current outbound binding does not match expectedOutboundId; preflight and confirm again",
		Details: map[string]any{
			"clientId": pair.ClientID, "expectedOutboundId": expectedVal, "currentOutboundId": currentVal,
		},
	}
}

func clientRebindChangedPairs(pairs []clientRebindPair, current map[uint]uint) ([]clientRebindPair, *ClientResourceError) {
	changed := make([]clientRebindPair, 0, len(pairs))
	for _, pair := range pairs {
		currentID, bound := current[pair.ClientID]
		if pair.ExpectedOutbound == nil {
			if bound {
				return nil, clientRebindExpectedMismatch(pair, currentID, true)
			}
		} else if !bound || currentID != *pair.ExpectedOutbound {
			return nil, clientRebindExpectedMismatch(pair, currentID, bound)
		}
		if pair.ExpectedOutbound == nil || *pair.ExpectedOutbound != pair.OutboundID {
			changed = append(changed, pair)
		}
	}
	return changed, nil
}

func loadClientRebindOutboundRowsTx(tx *gorm.DB, outboundIDs []uint, lock bool) (map[uint]model.Outbound, *ClientResourceError) {
	ids := normalizeUintList(outboundIDs)
	byID := make(map[uint]model.Outbound, len(ids))
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		var rows []model.Outbound
		if lock {
			chunkLocked, ce := lockClientOutboundRowsTx(tx, ids[start:end])
			if ce != nil {
				return nil, ce
			}
			for id, row := range chunkLocked {
				byID[id] = row
			}
			continue
		}
		q := tx.Model(&model.Outbound{}).Select("id", "type", "tag").Where("id IN ?", ids[start:end]).Order("id ASC")
		if err := q.Find(&rows).Error; err != nil {
			return nil, clientDBError("rebind outbound lookup", err)
		}
		for _, row := range rows {
			byID[row.Id] = row
		}
	}
	return byID, nil
}

func loadClientRebindOutboundOwnersTx(tx *gorm.DB, outboundIDs []uint) (map[uint][]uint, *ClientResourceError) {
	ids := normalizeUintList(outboundIDs)
	owners := make(map[uint][]uint, len(ids))
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		var rows []model.ClientEgressBinding
		if err := tx.Select("client_id", "outbound_id").Where("outbound_id IN ?", ids[start:end]).Order("outbound_id ASC, client_id ASC").Find(&rows).Error; err != nil {
			return nil, clientDBError("rebind outbound bindings read", err)
		}
		for _, row := range rows {
			owners[row.OutboundId] = append(owners[row.OutboundId], row.ClientId)
		}
	}
	return owners, nil
}

// applyClientBatchRebind writes the validated rebind mappings in grouped
// statements. New outbounds were verified unbound, so updating existing rows
// in place or inserting new rows cannot transiently violate the exclusive
// outbound index or leave a client unbound inside the transaction.
func applyClientBatchRebind(tx *gorm.DB, changed []clientRebindPair) *ClientResourceError {
	updates := make([]clientRebindPair, 0, len(changed))
	inserts := make([]clientRebindPair, 0, len(changed))
	for _, pair := range changed {
		if pair.ExpectedOutbound == nil {
			inserts = append(inserts, pair)
		} else {
			updates = append(updates, pair)
		}
	}
	const rebindUpdateChunk = 150
	for start := 0; start < len(updates); start += rebindUpdateChunk {
		end := start + rebindUpdateChunk
		if end > len(updates) {
			end = len(updates)
		}
		chunk := updates[start:end]
		var sqlText strings.Builder
		sqlText.WriteString("UPDATE client_egress_bindings SET outbound_id = CASE client_id")
		args := make([]any, 0, len(chunk)*3)
		for _, pair := range chunk {
			sqlText.WriteString(" WHEN ? THEN ?")
			args = append(args, pair.ClientID, pair.OutboundID)
		}
		sqlText.WriteString(" ELSE outbound_id END WHERE client_id IN (")
		for i, pair := range chunk {
			if i > 0 {
				sqlText.WriteString(",")
			}
			sqlText.WriteString("?")
			args = append(args, pair.ClientID)
		}
		sqlText.WriteString(")")
		res := tx.Exec(sqlText.String(), args...)
		if res.Error != nil {
			return clientDBError("rebind bindings update", res.Error)
		}
		if res.RowsAffected != int64(len(chunk)) {
			return clientErr("REBIND_CONFLICT", "outbound bindings changed during rebind; no changes were committed")
		}
	}
	if len(inserts) > 0 {
		now := time.Now().Unix()
		rows := make([]model.ClientEgressBinding, 0, len(inserts))
		for _, pair := range inserts {
			rows = append(rows, model.ClientEgressBinding{ClientId: pair.ClientID, OutboundId: pair.OutboundID, CreatedAt: now})
		}
		for start := 0; start < len(rows); start += copyDataBatch {
			end := start + copyDataBatch
			if end > len(rows) {
				end = len(rows)
			}
			if err := tx.Create(rows[start:end]).Error; err != nil {
				return clientFieldErr("OUTBOUND_CONFLICT", "pairs", "unable to save exclusive binding; outbound is already bound or unavailable")
			}
		}
	}
	return nil
}

func (s *ClientResourceService) batchRebindOutbounds(tx *gorm.DB, targetIDs []uint, params map[string]json.RawMessage) (*ClientBatchResult, CoreApplyRequest, bool, map[string]any, bool, *ClientResourceError) {
	dryRun, pairs, ce := parseClientRebindParams(params)
	if ce != nil {
		return nil, CoreApplyRequest{}, false, nil, dryRun, ce
	}
	if ce := validateClientRebindPairMapping(pairs, targetIDs); ce != nil {
		return nil, CoreApplyRequest{}, false, nil, dryRun, ce
	}
	current, ce := loadClientRebindBindingsTx(tx, targetIDs)
	if ce != nil {
		return nil, CoreApplyRequest{}, false, nil, dryRun, ce
	}
	changed, ce := clientRebindChangedPairs(pairs, current)
	if ce != nil {
		return nil, CoreApplyRequest{}, false, nil, dryRun, ce
	}
	audit := map[string]any{"pairs": len(pairs), "changedPairs": len(changed)}
	if len(changed) > 0 {
		lockIDs := make([]uint, 0, len(changed)*2)
		for _, pair := range changed {
			if pair.ExpectedOutbound != nil {
				lockIDs = append(lockIDs, *pair.ExpectedOutbound)
			}
			lockIDs = append(lockIDs, pair.OutboundID)
		}
		outbounds, ce := loadClientRebindOutboundRowsTx(tx, lockIDs, !dryRun)
		if ce != nil {
			return nil, CoreApplyRequest{}, false, nil, dryRun, ce
		}
		if !dryRun {
			if err := lockRouteConfigSharedTx(tx); err != nil {
				return nil, CoreApplyRequest{}, false, nil, dryRun, clientDBError("route config lock", err)
			}
			// Recheck the expected bindings under both the client and outbound
			// locks so a waiter never commits against a stale pre-lock snapshot.
			fresh, ce := loadClientRebindBindingsTx(tx, targetIDs)
			if ce != nil {
				return nil, CoreApplyRequest{}, false, nil, dryRun, ce
			}
			changed, ce = clientRebindChangedPairs(pairs, fresh)
			if ce != nil {
				return nil, CoreApplyRequest{}, false, nil, dryRun, ce
			}
			audit["changedPairs"] = len(changed)
		}
		names, err := loadClientNamesByIDsTx(tx, targetIDs)
		if err != nil {
			return nil, CoreApplyRequest{}, false, nil, dryRun, clientDBError("rebind client names", err)
		}
		route, ce := readClientStoredRoute(tx)
		if ce != nil {
			return nil, CoreApplyRequest{}, false, nil, dryRun, ce
		}
		ruleTags := map[string]bool{}
		ruleUsers := map[string]bool{}
		for _, raw := range route.Rules {
			action, tag, ok := database.RouteRuleSummary(raw)
			if !ok {
				continue
			}
			if tag != "" {
				ruleTags[tag] = true
			}
			if action != "sniff" && action != "hijack-dns" {
				for _, user := range database.RouteRuleAuthUsers(raw) {
					ruleUsers[user] = true
				}
			}
		}
		firstID := uint(0)
		if route.Final == "" {
			var first model.Outbound
			if err := tx.Select("id", "tag").Order("id ASC").Limit(1).Find(&first).Error; err != nil {
				return nil, CoreApplyRequest{}, false, nil, dryRun, clientDBError("rebind first outbound", err)
			}
			firstID = first.Id
		}
		newOutboundIDs := make([]uint, 0, len(changed))
		for _, pair := range changed {
			newOutboundIDs = append(newOutboundIDs, pair.OutboundID)
		}
		owners, ce := loadClientRebindOutboundOwnersTx(tx, newOutboundIDs)
		if ce != nil {
			return nil, CoreApplyRequest{}, false, nil, dryRun, ce
		}
		for _, pair := range changed {
			if pair.ExpectedOutbound != nil {
				oldRow, ok := outbounds[*pair.ExpectedOutbound]
				if !ok || strings.TrimSpace(oldRow.Tag) == "" {
					return nil, CoreApplyRequest{}, false, nil, dryRun, clientDBError("rebind old outbound", fmt.Errorf("exclusive outbound %d does not exist", *pair.ExpectedOutbound))
				}
			}
			outbound, ok := outbounds[pair.OutboundID]
			if !ok {
				return nil, CoreApplyRequest{}, false, nil, dryRun, clientFieldErr("OUTBOUND_NOT_FOUND", fmt.Sprintf("pairs[%d].outboundId", pair.Index), "outbound does not exist")
			}
			kind := strings.ToLower(strings.TrimSpace(outbound.Type))
			if kind == "direct" || kind == "block" {
				return nil, CoreApplyRequest{}, false, nil, dryRun, clientFieldErr("OUTBOUND_NOT_EXCLUSIVE", fmt.Sprintf("pairs[%d].outboundId", pair.Index), "direct/block outbounds cannot be exclusive managed exits")
			}
			if len(owners[pair.OutboundID]) > 0 {
				return nil, CoreApplyRequest{}, false, nil, dryRun, clientFieldErr("OUTBOUND_CONFLICT", fmt.Sprintf("pairs[%d].outboundId", pair.Index), "outbound is already exclusively bound; atomic swaps or moving a bound outbound between clients are not supported, choose an unbound outbound")
			}
			if route.Final == outbound.Tag || (route.Final == "" && firstID == outbound.Id) {
				return nil, CoreApplyRequest{}, false, nil, dryRun, clientFieldErr("OUTBOUND_CONFLICT", fmt.Sprintf("pairs[%d].outboundId", pair.Index), "outbound is a shared final or implicit default")
			}
			clientName := names[pair.ClientID]
			if ruleTags[outbound.Tag] || (clientName != "" && ruleUsers[clientName]) {
				return nil, CoreApplyRequest{}, false, nil, dryRun, clientFieldErr("OUTBOUND_CONFLICT", fmt.Sprintf("pairs[%d].outboundId", pair.Index), "a manual route rule already references this outbound or client")
			}
		}
		if !dryRun {
			if ce := applyClientBatchRebind(tx, changed); ce != nil {
				return nil, CoreApplyRequest{}, false, nil, dryRun, ce
			}
		}
	}
	result := &ClientBatchResult{Matched: len(targetIDs), Changed: len(changed), DryRun: dryRun}
	if dryRun {
		result.Apply = ClientApply{State: "notRequired"}
		return result, CoreApplyRequest{}, false, audit, true, nil
	}
	if len(changed) == 0 {
		return result, CoreApplyRequest{}, false, audit, false, nil
	}
	return result, CoreApplyRequest{ManagedRoutes: true}, true, audit, false, nil
}
