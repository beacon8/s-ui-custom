package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/rateconv"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// clientBatchCreateAfterNameCheckHook is a test seam between batch-create
// name validation and inserts.
var clientBatchCreateAfterNameCheckHook func()

// clientBatchBeforeNameLockHook is a test seam before batch-create acquires
// the shared name lock.
var clientBatchBeforeNameLockHook func()

// clientTargetVerifyBeforeQueryHook is a test seam before the lock/verify query
// in lockAndVerifyClientTargets.
var clientTargetVerifyBeforeQueryHook func()

// clientBatchAfterVerifyHook is a test seam for the gap between target
// verification/locking and the first write.
var clientBatchAfterVerifyHook func()

type ClientBatchResult struct {
	Matched int         `json:"matched"`
	Changed int         `json:"changed"`
	Apply   ClientApply `json:"apply"`
	DryRun  bool        `json:"dryRun,omitempty"`
}

var clientBatchPatchFields = map[string]bool{
	"enable": true, "desc": true, "remark": true, "group": true,
	"volume": true, "expiry": true, "maxConns": true, "ipLimit": true,
	"upMbps": true, "downMbps": true, "delayStart": true, "autoReset": true,
	"resetDays": true, "nextReset": true,
	"dynamicDownEnabled": true, "dynamicDownThresholdMbps": true,
	"dynamicDownTriggerSeconds": true, "dynamicDownLimitMbps": true,
	"dynamicDownLimitSeconds": true,
	"inbounds":                true, "addInbounds": true, "removeInbounds": true,
}

var clientRenewPatchFields = map[string]bool{
	"enable": true, "maxConns": true, "ipLimit": true, "upMbps": true, "downMbps": true,
	"dynamicDownEnabled": true, "dynamicDownThresholdMbps": true,
	"dynamicDownTriggerSeconds": true, "dynamicDownLimitMbps": true,
	"dynamicDownLimitSeconds": true,
}

type clientBatchSet struct {
	Column string
	Value  any
	// Compare expression against the old column value for changed counting.
	Compare string
	// CompareKind selects bool/int/string argument normalization.
	CompareKind string
	// AddArg is non-nil for renew arithmetic set/compare expressions.
	AddMode string
	AddArg  int64
	Field   string
}

func parseBatchParamsObject(raw json.RawMessage) (map[string]json.RawMessage, *ClientResourceError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, clientFieldErr("INVALID_PARAMS", "params", "params must be an object")
	}
	if trimmed[0] != '{' {
		return nil, clientFieldErr("INVALID_PARAMS", "params", "params must be an object")
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &params); err != nil {
		return nil, clientFieldErr("INVALID_PARAMS", "params", "params must be an object")
	}
	return params, nil
}

func parseBatchDynamicRule(params map[string]json.RawMessage, prefix string) ([]clientBatchSet, *ClientResourceError) {
	keys := []string{"dynamicDownEnabled", "dynamicDownThresholdMbps", "dynamicDownTriggerSeconds", "dynamicDownLimitMbps", "dynamicDownLimitSeconds"}
	present := 0
	for _, key := range keys {
		if _, ok := params[key]; ok {
			present++
		}
	}
	if present == 0 {
		return nil, nil
	}
	// A single explicit enabled=false releases the running cap while keeping
	// each client's stored parameters.
	if present == 1 {
		if raw, ok := params["dynamicDownEnabled"]; ok {
			v, ce := parseClientBoolField("dynamicDownEnabled", raw)
			if ce != nil {
				return nil, ce
			}
			if !v {
				return []clientBatchSet{{
					Column: "dynamic_down_enabled", Value: false,
					Compare: "(CASE WHEN dynamic_down_enabled THEN 1 ELSE 0 END) <> ?", CompareKind: "bool", Field: "dynamicDownEnabled",
				}}, nil
			}
		}
		return nil, clientFieldErr("INVALID_PARAMS", prefix+"dynamicDown", "dynamic download rule requires all five flat fields when enabling or changing parameters")
	}
	if present != 5 {
		return nil, clientFieldErr("INVALID_PARAMS", prefix+"dynamicDown", "dynamic download rule requires all five flat fields")
	}
	enabledRaw := params["dynamicDownEnabled"]
	enabled, ce := parseClientBoolField("dynamicDownEnabled", enabledRaw)
	if ce != nil {
		return nil, ce
	}
	parseInt := func(key string, max int64) (int64, *ClientResourceError) {
		raw := params[key]
		v, ce := parseClientIntField(key, raw, 32)
		if ce != nil {
			return 0, ce
		}
		if v < 0 || (max >= 0 && v > max) {
			return 0, clientFieldErr("INVALID_PARAMS", prefix+key, key+" is out of range")
		}
		return v, nil
	}
	threshold, ce := parseInt("dynamicDownThresholdMbps", rateconv.MaxMbps)
	if ce != nil {
		return nil, ce
	}
	trigger, ce := parseInt("dynamicDownTriggerSeconds", MaxDynamicDownSeconds)
	if ce != nil {
		return nil, ce
	}
	limit, ce := parseInt("dynamicDownLimitMbps", rateconv.MaxMbps)
	if ce != nil {
		return nil, ce
	}
	limitSec, ce := parseInt("dynamicDownLimitSeconds", MaxDynamicDownSeconds)
	if ce != nil {
		return nil, ce
	}
	rule := DynamicDownRule{Enabled: enabled, ThresholdMbps: int(threshold), TriggerSeconds: int(trigger), LimitMbps: int(limit), LimitSeconds: int(limitSec)}
	if err := validateDynamicRule(rule); err != nil {
		return nil, clientFieldErr("INVALID_PARAMS", prefix+"dynamicDown", err.Error())
	}
	return []clientBatchSet{
		{Column: "dynamic_down_enabled", Value: enabled, Compare: "(CASE WHEN dynamic_down_enabled THEN 1 ELSE 0 END) <> ?", CompareKind: "bool", Field: "dynamicDownEnabled"},
		{Column: "dynamic_down_threshold_mbps", Value: int(threshold), Compare: "dynamic_down_threshold_mbps <> ?", CompareKind: "int", Field: "dynamicDownThresholdMbps"},
		{Column: "dynamic_down_trigger_seconds", Value: int(trigger), Compare: "dynamic_down_trigger_seconds <> ?", CompareKind: "int", Field: "dynamicDownTriggerSeconds"},
		{Column: "dynamic_down_limit_mbps", Value: int(limit), Compare: "dynamic_down_limit_mbps <> ?", CompareKind: "int", Field: "dynamicDownLimitMbps"},
		{Column: "dynamic_down_limit_seconds", Value: int(limitSec), Compare: "dynamic_down_limit_seconds <> ?", CompareKind: "int", Field: "dynamicDownLimitSeconds"},
	}, nil
}

func parseBatchPatchFields(params map[string]json.RawMessage, allowed map[string]bool, prefix string) ([]clientBatchSet, map[string]bool, *ClientResourceError) {
	var sets []clientBatchSet
	fields := map[string]bool{}
	for key := range params {
		if !allowed[key] {
			if key == "outboundId" {
				return nil, nil, clientFieldErr("INVALID_PARAMS", prefix+key, "batch outbound reassignment requires a per-client mapping and preflight; use explicit pairs")
			}
			return nil, nil, clientFieldErr("INVALID_FIELD", prefix+key, key+" is not a batch-safe field")
		}
	}
	inboundKinds := 0
	for _, key := range []string{"inbounds", "addInbounds", "removeInbounds"} {
		if _, ok := params[key]; ok {
			inboundKinds++
		}
	}
	if inboundKinds > 1 {
		return nil, nil, clientFieldErr("INVALID_PARAMS", prefix+"inbounds", "inbounds, addInbounds and removeInbounds are mutually exclusive")
	}
	for _, key := range []string{"enable", "desc", "remark", "group", "volume", "expiry", "maxConns", "ipLimit", "upMbps", "downMbps", "delayStart", "autoReset", "resetDays", "nextReset"} {
		raw, ok := params[key]
		if !ok {
			continue
		}
		if ce := rejectNullField(prefix+key, raw); ce != nil {
			return nil, nil, ce
		}
		fields[key] = true
		switch key {
		case "enable", "delayStart", "autoReset":
			v, ce := parseClientBoolField(key, raw)
			if ce != nil {
				return nil, nil, ce
			}
			column := map[string]string{"enable": "enable", "delayStart": "delay_start", "autoReset": "auto_reset"}[key]
			sets = append(sets, clientBatchSet{Column: column, Value: v, Compare: "(CASE WHEN " + column + " THEN 1 ELSE 0 END) <> ?", CompareKind: "bool", Field: key})
		case "desc", "remark", "group":
			v, ce := parseClientStringField(key, raw)
			if ce != nil {
				return nil, nil, ce
			}
			column := map[string]string{"desc": `"desc"`, "remark": "remark", "group": `"group"`}[key]
			sets = append(sets, clientBatchSet{Column: column, Value: v, Compare: "COALESCE(" + column + ", '') <> ?", CompareKind: "string", Field: key})
		case "volume", "expiry", "nextReset":
			v, ce := parseClientIntField(key, raw, 64)
			if ce != nil {
				return nil, nil, ce
			}
			if v < 0 {
				return nil, nil, clientFieldErr("INVALID_PARAMS", prefix+key, key+" must be zero or positive")
			}
			column := map[string]string{"volume": "volume", "expiry": "expiry", "nextReset": "next_reset"}[key]
			sets = append(sets, clientBatchSet{Column: column, Value: v, Compare: column + " <> ?", CompareKind: "int", Field: key})
		case "maxConns", "ipLimit", "upMbps", "downMbps", "resetDays":
			v, ce := parseClientIntField(key, raw, 32)
			if ce != nil {
				return nil, nil, ce
			}
			if v < 0 {
				return nil, nil, clientFieldErr("INVALID_PARAMS", prefix+key, key+" must be zero or positive")
			}
			if (key == "upMbps" || key == "downMbps") && v > rateconv.MaxMbps {
				return nil, nil, clientFieldErr("INVALID_PARAMS", prefix+key, key+" is out of range")
			}
			column := map[string]string{"maxConns": "max_conns", "ipLimit": "ip_limit", "upMbps": "up_mbps", "downMbps": "down_mbps", "resetDays": "reset_days"}[key]
			sets = append(sets, clientBatchSet{Column: column, Value: int(v), Compare: column + " <> ?", CompareKind: "int", Field: key})
		}
	}
	if _, ok := params["inbounds"]; ok {
		if _, ce := parseClientInboundsStrict(params["inbounds"]); ce != nil {
			return nil, nil, ce
		}
		fields["inbounds"] = true
	}
	if _, ok := params["addInbounds"]; ok {
		if _, ce := parseStrictNonEmptyInboundOp("addInbounds", params["addInbounds"]); ce != nil {
			return nil, nil, ce
		}
		fields["addInbounds"] = true
	}
	if _, ok := params["removeInbounds"]; ok {
		if _, ce := parseStrictNonEmptyInboundOp("removeInbounds", params["removeInbounds"]); ce != nil {
			return nil, nil, ce
		}
		fields["removeInbounds"] = true
	}
	if dynSets, ce := parseBatchDynamicRule(params, prefix); ce != nil {
		return nil, nil, ce
	} else if len(dynSets) > 0 {
		for _, set := range dynSets {
			fields[set.Field] = true
		}
		sets = append(sets, dynSets...)
	}
	return sets, fields, nil
}

func parseStrictNonEmptyInboundOp(field string, raw json.RawMessage) ([]uint, *ClientResourceError) {
	if ce := rejectNullField(field, raw); ce != nil {
		return nil, ce
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, clientFieldErr("INVALID_PARAMS", field, field+" must be a non-empty array of positive integers")
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return nil, clientFieldErr("INVALID_PARAMS", field, field+" must be a non-empty array of positive integers")
	}
	if len(rawItems) == 0 {
		return nil, clientFieldErr("INVALID_PARAMS", field, field+" must not be empty")
	}
	seen := map[uint]bool{}
	out := make([]uint, 0, len(rawItems))
	for _, item := range rawItems {
		id, ce := parseClientUintField(field, item)
		if ce != nil {
			return nil, clientFieldErr("INVALID_PARAMS", field, field+" must contain positive integers")
		}
		if seen[id] {
			return nil, clientFieldErr("INVALID_PARAMS", field, field+" must not contain duplicates")
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func batchCompareArg(set clientBatchSet) any {
	switch set.CompareKind {
	case "bool":
		if v, ok := set.Value.(bool); ok {
			if v {
				return 1
			}
			return 0
		}
	case "string":
		if v, ok := set.Value.(string); ok {
			return v
		}
	}
	return set.Value
}

func applyBatchSetUpdate(tx *gorm.DB, ids []uint, sets []clientBatchSet) (map[uint]bool, *ClientResourceError) {
	changed := map[uint]bool{}
	if len(ids) == 0 || len(sets) == 0 {
		return changed, nil
	}
	const updateChunk = 150
	for start := 0; start < len(ids); start += updateChunk {
		end := start + updateChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		var setParts, cmpParts []string
		var setArgs, cmpArgs, idArgs []any
		for _, set := range sets {
			if set.AddMode != "" {
				switch set.AddMode {
				case "expiry":
					setParts = append(setParts, "expiry = CASE WHEN expiry > 0 THEN expiry + ? ELSE expiry END")
					setArgs = append(setArgs, set.AddArg)
				case "volume":
					setParts = append(setParts, "volume = CASE WHEN volume > 0 THEN volume + ? ELSE volume END")
					setArgs = append(setArgs, set.AddArg)
				}
				continue
			}
			setParts = append(setParts, set.Column+" = ?")
			setArgs = append(setArgs, set.Value)
		}
		for _, set := range sets {
			if set.AddMode != "" {
				switch set.AddMode {
				case "expiry":
					cmpParts = append(cmpParts, "(expiry > 0)")
				case "volume":
					cmpParts = append(cmpParts, "(volume > 0)")
				}
				continue
			}
			cmpParts = append(cmpParts, set.Compare)
			cmpArgs = append(cmpArgs, batchCompareArg(set))
		}
		marks := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		for _, id := range chunk {
			idArgs = append(idArgs, id)
		}
		args := append(append(append([]any{}, setArgs...), idArgs...), cmpArgs...)
		sqlText := "UPDATE clients SET " + strings.Join(setParts, ", ") + " WHERE id IN (" + marks + ") AND (" + strings.Join(cmpParts, " OR ") + ") RETURNING id"
		var returned []uint
		if err := tx.Raw(sqlText, args...).Scan(&returned).Error; err != nil {
			return changed, clientDBError("batch update", err)
		}
		for _, id := range returned {
			changed[id] = true
		}
	}
	return changed, nil
}

func loadClientInboundRows(tx *gorm.DB, clientIDs []uint) (map[uint][]model.ClientInbound, error) {
	result := make(map[uint][]model.ClientInbound, len(clientIDs))
	for start := 0; start < len(clientIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(clientIDs) {
			end = len(clientIDs)
		}
		var rows []model.ClientInbound
		if err := tx.Where("client_id IN ?", clientIDs[start:end]).Order("client_id ASC, position ASC, inbound_id ASC").Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.ClientId] = append(result[row.ClientId], row)
		}
	}
	return result, nil
}

func applyBatchInbounds(tx *gorm.DB, ids []uint, params map[string]json.RawMessage) (map[uint]bool, map[uint]bool, *ClientResourceError) {
	changedSet := map[uint]bool{}
	affected := map[uint]bool{}
	if raw, ok := params["inbounds"]; ok {
		newIDs, ce := parseClientInboundsStrict(raw)
		if ce != nil {
			return changedSet, affected, ce
		}
		if ce := validateClientInboundAccess(tx, newIDs); ce != nil {
			return changedSet, affected, ce
		}
		changedIDs := make([]uint, 0)
		for start := 0; start < len(ids); start += 500 {
			end := start + 500
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			existing, err := loadClientInboundRows(tx, chunk)
			if err != nil {
				return changedSet, affected, clientDBError("batch inbounds read", err)
			}
			for _, id := range chunk {
				old := existing[id]
				oldIDs := make([]uint, 0, len(old))
				for _, row := range old {
					oldIDs = append(oldIDs, row.InboundId)
				}
				if !equalUintSlices(oldIDs, newIDs) {
					changedSet[id] = true
					changedIDs = append(changedIDs, id)
					for _, row := range old {
						affected[row.InboundId] = true
					}
					for _, in := range newIDs {
						affected[in] = true
					}
				}
			}
		}
		if len(changedIDs) > 0 {
			membership := make(map[uint][]uint, len(changedIDs))
			for _, id := range changedIDs {
				membership[id] = newIDs
			}
			if err := replaceClientInbounds(tx, membership); err != nil {
				return changedSet, affected, clientDBError("batch inbounds replace", err)
			}
		}
		return changedSet, affected, nil
	}
	if raw, ok := params["addInbounds"]; ok {
		addIDs, ce := parseStrictNonEmptyInboundOp("addInbounds", raw)
		if ce != nil {
			return changedSet, affected, ce
		}
		if ce := validateClientInboundAccess(tx, addIDs); ce != nil {
			return changedSet, affected, ce
		}
		addSet := map[uint]bool{}
		for _, id := range addIDs {
			addSet[id] = true
		}
		for start := 0; start < len(ids); start += 500 {
			end := start + 500
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			existing, err := loadClientInboundRows(tx, chunk)
			if err != nil {
				return changedSet, affected, clientDBError("batch inbounds read", err)
			}
			rows := make([]model.ClientInbound, 0)
			for _, id := range chunk {
				old := existing[id]
				have := map[uint]bool{}
				maxPos := -1
				oldIDs := make([]uint, 0, len(old))
				for _, row := range old {
					have[row.InboundId] = true
					oldIDs = append(oldIDs, row.InboundId)
					if row.Position > maxPos {
						maxPos = row.Position
					}
				}
				addedForClient := false
				var addedIDs []uint
				for _, addID := range addIDs {
					if have[addID] {
						continue
					}
					maxPos++
					rows = append(rows, model.ClientInbound{ClientId: id, InboundId: addID, Position: maxPos})
					addedIDs = append(addedIDs, addID)
					addedForClient = true
				}
				if addedForClient {
					changedSet[id] = true
					for _, oldID := range oldIDs {
						affected[oldID] = true
					}
					for _, addID := range addedIDs {
						affected[addID] = true
					}
				}
			}
			for startRow := 0; startRow < len(rows); startRow += copyDataBatch {
				endRow := startRow + copyDataBatch
				if endRow > len(rows) {
					endRow = len(rows)
				}
				if err := tx.Create(rows[startRow:endRow]).Error; err != nil {
					return changedSet, affected, clientDBError("batch inbounds add", err)
				}
			}
		}
		return changedSet, affected, nil
	}
	if raw, ok := params["removeInbounds"]; ok {
		removeIDs, ce := parseStrictNonEmptyInboundOp("removeInbounds", raw)
		if ce != nil {
			return changedSet, affected, ce
		}
		if ce := validateClientInboundAccess(tx, removeIDs); ce != nil {
			return changedSet, affected, ce
		}
		removeSet := map[uint]bool{}
		for _, id := range removeIDs {
			removeSet[id] = true
		}
		for start := 0; start < len(ids); start += 500 {
			end := start + 500
			if end > len(ids) {
				end = len(ids)
			}
			chunk := ids[start:end]
			existing, err := loadClientInboundRows(tx, chunk)
			if err != nil {
				return changedSet, affected, clientDBError("batch inbounds read", err)
			}
			var deleteClientIDs []uint
			for _, id := range chunk {
				removedAny := false
				for _, row := range existing[id] {
					if removeSet[row.InboundId] {
						removedAny = true
					}
				}
				if removedAny {
					changedSet[id] = true
					deleteClientIDs = append(deleteClientIDs, id)
					for _, row := range existing[id] {
						affected[row.InboundId] = true
					}
				}
			}
			if len(deleteClientIDs) > 0 {
				var pending []uint
				for id := range removeSet {
					pending = append(pending, id)
				}
				sort.Slice(pending, func(i, j int) bool { return pending[i] < pending[j] })
				for startC := 0; startC < len(deleteClientIDs); startC += 400 {
					endC := startC + 400
					if endC > len(deleteClientIDs) {
						endC = len(deleteClientIDs)
					}
					clientChunk := deleteClientIDs[startC:endC]
					for startI := 0; startI < len(pending); startI += 400 {
						endI := startI + 400
						if endI > len(pending) {
							endI = len(pending)
						}
						inChunk := pending[startI:endI]
						if err := tx.Where("client_id IN ? AND inbound_id IN ?", clientChunk, inChunk).Delete(&model.ClientInbound{}).Error; err != nil {
							return changedSet, affected, clientDBError("batch inbounds remove", err)
						}
					}
				}
			}
		}
		return changedSet, affected, nil
	}
	return changedSet, affected, nil
}

type clientBatchCoreBaselineRow struct {
	ID                    uint `gorm:"column:id"`
	Enable                bool `gorm:"column:enable"`
	MaxConns              int  `gorm:"column:max_conns"`
	IPLimit               int  `gorm:"column:ip_limit"`
	UpMbps                int  `gorm:"column:up_mbps"`
	DownMbps              int  `gorm:"column:down_mbps"`
	DynamicDownEnabled    bool `gorm:"column:dynamic_down_enabled"`
	DynamicThreshold      int  `gorm:"column:dynamic_down_threshold_mbps"`
	DynamicTriggerSeconds int  `gorm:"column:dynamic_down_trigger_seconds"`
	DynamicLimitMbps      int  `gorm:"column:dynamic_down_limit_mbps"`
	DynamicLimitSeconds   int  `gorm:"column:dynamic_down_limit_seconds"`
}

func clientBatchCoreColumn(column string) bool {
	switch column {
	case "enable", "max_conns", "ip_limit", "up_mbps", "down_mbps",
		"dynamic_down_enabled", "dynamic_down_threshold_mbps",
		"dynamic_down_trigger_seconds", "dynamic_down_limit_mbps",
		"dynamic_down_limit_seconds":
		return true
	}
	return false
}

func clientBatchHasEnableSet(sets []clientBatchSet) bool {
	for _, set := range sets {
		if set.Column == "enable" {
			return true
		}
	}
	return false
}

func clientBatchCoreBaseline(tx *gorm.DB, ids []uint, sets []clientBatchSet) (map[uint]clientBatchCoreBaselineRow, *ClientResourceError) {
	out := make(map[uint]clientBatchCoreBaselineRow)
	columns := map[string]bool{}
	for _, set := range sets {
		if clientBatchCoreColumn(set.Column) {
			columns[set.Column] = true
		}
	}
	if len(columns) == 0 {
		return out, nil
	}
	cols := []string{"id"}
	for column := range columns {
		cols = append(cols, column)
	}
	sort.Strings(cols[1:])
	selectCols := strings.Join(cols, ", ")
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		var rows []clientBatchCoreBaselineRow
		if err := tx.Model(&model.Client{}).Select(selectCols).Where("id IN ?", ids[start:end]).Order("id ASC").Find(&rows).Error; err != nil {
			return nil, clientDBError("batch core baseline", err)
		}
		for _, row := range rows {
			out[row.ID] = row
		}
	}
	return out, nil
}

func clientBatchCoreValue(row clientBatchCoreBaselineRow, column string) any {
	switch column {
	case "enable":
		return row.Enable
	case "max_conns":
		return row.MaxConns
	case "ip_limit":
		return row.IPLimit
	case "up_mbps":
		return row.UpMbps
	case "down_mbps":
		return row.DownMbps
	case "dynamic_down_enabled":
		return row.DynamicDownEnabled
	case "dynamic_down_threshold_mbps":
		return row.DynamicThreshold
	case "dynamic_down_trigger_seconds":
		return row.DynamicTriggerSeconds
	case "dynamic_down_limit_mbps":
		return row.DynamicLimitMbps
	case "dynamic_down_limit_seconds":
		return row.DynamicLimitSeconds
	}
	return nil
}

func clientBatchCoreDelta(baseline map[uint]clientBatchCoreBaselineRow, sets []clientBatchSet) (map[uint]bool, bool) {
	enableChanged := map[uint]bool{}
	limitsChanged := false
	for _, set := range sets {
		if !clientBatchCoreColumn(set.Column) || set.AddMode != "" {
			continue
		}
		for id, row := range baseline {
			if clientBatchCoreValue(row, set.Column) == set.Value {
				continue
			}
			if set.Column == "enable" {
				enableChanged[id] = true
			} else {
				limitsChanged = true
			}
		}
	}
	return enableChanged, limitsChanged
}

func clientBatchBuildCoreRequest(enableChanged map[uint]bool, limitsChanged bool, oldInbounds map[uint][]model.ClientInbound, affectedIn map[uint]bool) CoreApplyRequest {
	var req CoreApplyRequest
	inboundIDs := map[uint]bool{}
	if len(enableChanged) > 0 {
		req.IdentityChanged = true
		for id := range enableChanged {
			for _, row := range oldInbounds[id] {
				inboundIDs[row.InboundId] = true
			}
		}
	}
	for id := range affectedIn {
		inboundIDs[id] = true
	}
	for id := range inboundIDs {
		req.InboundIDs = append(req.InboundIDs, id)
	}
	req.SyncLimits = limitsChanged
	return normalizeCoreApplyRequest(req)
}

func clientBatchOldInbounds(tx *gorm.DB, ids []uint, needed bool) (map[uint][]model.ClientInbound, *ClientResourceError) {
	if !needed {
		return map[uint][]model.ClientInbound{}, nil
	}
	rows, err := loadClientInboundRows(tx, ids)
	if err != nil {
		return nil, clientDBError("batch inbounds read", err)
	}
	return rows, nil
}

func batchAuditSummary(action string, matched, changed int, target *resolvedClientTarget, extra map[string]any) map[string]any {
	summary := map[string]any{"batch": true, "action": action, "matched": matched, "changed": changed}
	if target != nil {
		if target.Snapshot != nil {
			summary["target"] = "selection"
			summary["selectionId"] = target.Snapshot.id
			summary["excluded"] = len(target.Exclude)
		} else {
			summary["target"] = "explicit"
			summary["targetIds"] = len(target.Explicit)
			summary["sampleIds"] = boundedIDs(target.Explicit, 20)
		}
	}
	for k, v := range extra {
		summary[k] = v
	}
	return summary
}

func (s *ClientResourceService) ClientBatch(raw json.RawMessage, actor, idemRaw string) (*ClientBatchResult, *ClientResourceError) {
	fields, ce := parseClientObject(raw)
	if ce != nil {
		return nil, ce
	}
	for key := range fields {
		if key != "target" && key != "action" && key != "params" {
			return nil, clientFieldErr("BAD_REQUEST", key, "unknown batch request field")
		}
	}
	rawAction, ok := fields["action"]
	if !ok {
		return nil, clientFieldErr("BAD_REQUEST", "action", "action is required")
	}
	if ce := rejectNullField("action", rawAction); ce != nil {
		return nil, ce
	}
	var action string
	if err := json.Unmarshal(rawAction, &action); err != nil {
		return nil, clientFieldErr("BAD_REQUEST", "action", "action must be a string")
	}
	action = strings.TrimSpace(action)
	switch action {
	case "create", "patch", "renew", "resetUsage", "delete", "rebindOutbounds":
	default:
		return nil, clientFieldErr("INVALID_ACTION", "action", "unsupported batch action")
	}
	var canonicalTarget any
	if rawTarget, ok := fields["target"]; ok {
		var err error
		canonicalTarget, err = canonicalClientJSON(rawTarget)
		if err != nil {
			return nil, clientFieldErr("INVALID_TARGET", "target", "target is not valid JSON")
		}
	}
	rawParams, hasParams := fields["params"]
	canonicalParams := any(map[string]any{})
	if !hasParams {
		rawParams = json.RawMessage(`{}`)
	} else {
		var err error
		canonicalParams, err = canonicalClientJSON(rawParams)
		if err != nil {
			return nil, clientFieldErr("BAD_REQUEST", "params", "params is not valid JSON")
		}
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
	hash := clientRequestHash("batch", 0, action, canonicalTarget, canonicalParams)
	if stored, found, ce := replayClientIdempotencyIfExists(db, actorID, key, hash); ce != nil {
		return nil, ce
	} else if found {
		return clientDecodeBatchResult(stored)
	}
	var unlockSettlement func()
	if action == "resetUsage" {
		unlock, ce := beginDefaultTrafficReset(db)
		if ce != nil {
			return nil, ce
		}
		unlockSettlement = unlock
		defer unlockSettlement()
	}
	tx := db.Begin()
	if tx.Error != nil {
		return nil, clientDBError("begin batch", tx.Error)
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
	// Idempotency replay/conflict must be resolved before parsing a possibly
	// expired selection or a since-deleted target; decoding happens after the
	// transaction is rolled back so it never queries the pool holding tx.
	if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
		return nil, replayErr
	} else if found {
		return clientDecodeBatchResult(stored)
	}
	params, ce := parseBatchParamsObject(rawParams)
	if ce != nil {
		return nil, ce
	}
	var result ClientBatchResult
	var target *resolvedClientTarget
	var targetIDs []uint
	var extraAudit map[string]any
	var coreReq CoreApplyRequest
	hasCore := false
	var predictedVersion uint64
	routeChanged := false
	acquireGuard := func() *ClientResourceError {
		if !routeChanged {
			return nil
		}
		guard, guardErr := clientAcquireRouteWriteGuard()
		if guardErr != nil {
			return guardErr
		}
		routeGuard = guard
		return nil
	}
	if action == "create" {
		if _, ok := fields["target"]; ok {
			return nil, clientFieldErr("INVALID_TARGET", "target", "create must not include target")
		}
		for key := range params {
			if key != "items" {
				return nil, clientFieldErr("INVALID_PARAMS", "params."+key, "create accepts only params.items")
			}
		}
		rawItems, ok := params["items"]
		if !ok {
			return nil, clientFieldErr("INVALID_PARAMS", "items", "create requires params.items")
		}
		if ce := rejectNullField("items", rawItems); ce != nil {
			return nil, ce
		}
		var itemRaws []json.RawMessage
		if err := json.Unmarshal(rawItems, &itemRaws); err != nil || len(itemRaws) == 0 {
			return nil, clientFieldErr("INVALID_PARAMS", "items", "items must be a non-empty array of client objects")
		}
		clients := make([]*model.Client, 0, len(itemRaws))
		itemInbounds := make([][]uint, 0, len(itemRaws))
		itemOutbounds := make([]*uint, 0, len(itemRaws))
		allInboundIDs := make([]uint, 0)
		inboundSeen := map[uint]bool{}
		nameSeen := map[string]bool{}
		for i, rawItem := range itemRaws {
			trimmed := bytes.TrimSpace(rawItem)
			if len(trimmed) == 0 || trimmed[0] != '{' {
				return nil, clientFieldErr("INVALID_PARAMS", fmt.Sprintf("items[%d]", i), "item must be an object")
			}
			var itemFields map[string]json.RawMessage
			if err := json.Unmarshal(trimmed, &itemFields); err != nil {
				return nil, clientFieldErr("INVALID_PARAMS", fmt.Sprintf("items[%d]", i), "item must be an object")
			}
			clientPtr, inb, outb, _, ce := parseCreateClientFields(itemFields)
			if ce != nil {
				ce.Field = fmt.Sprintf("items[%d].%s", i, ce.Field)
				return nil, ce
			}
			clientPtr.Name = strings.TrimSpace(clientPtr.Name)
			if clientPtr.Name == "" {
				return nil, clientFieldErr("INVALID_FIELD", fmt.Sprintf("items[%d].name", i), "client name must not be empty")
			}
			if nameSeen[clientPtr.Name] {
				return nil, &ClientResourceError{Code: "NAME_CONFLICT", Field: fmt.Sprintf("items[%d].name", i), Message: "duplicate client name within batch"}
			}
			nameSeen[clientPtr.Name] = true
			for _, inID := range inb {
				if !inboundSeen[inID] {
					inboundSeen[inID] = true
					allInboundIDs = append(allInboundIDs, inID)
				}
			}
			clients = append(clients, clientPtr)
			itemInbounds = append(itemInbounds, inb)
			itemOutbounds = append(itemOutbounds, outb)
		}
		if clientBatchBeforeNameLockHook != nil {
			clientBatchBeforeNameLockHook()
		}
		if err := LockClientName(tx, ""); err != nil {
			return nil, clientDBError("name lock", err)
		}
		// Recheck after taking the name lock: a concurrent same-key create may
		// have committed while this transaction waited for the lock.
		if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
			return nil, replayErr
		} else if found {
			return clientDecodeBatchResult(stored)
		}
		names := make([]string, 0, len(clients))
		for _, client := range clients {
			names = append(names, client.Name)
		}
		for start := 0; start < len(names); start += dataQueryChunk {
			end := start + dataQueryChunk
			if end > len(names) {
				end = len(names)
			}
			var existing []string
			if err := tx.Model(&model.Client{}).Where("name IN ?", names[start:end]).Pluck("name", &existing).Error; err != nil {
				return nil, clientDBError("batch create names", err)
			}
			if len(existing) > 0 {
				return nil, &ClientResourceError{Code: "NAME_CONFLICT", Field: "items", Message: "one or more client names are already in use"}
			}
		}
		if clientBatchCreateAfterNameCheckHook != nil {
			clientBatchCreateAfterNameCheckHook()
		}
		if ce := validateClientInboundAccess(tx, allInboundIDs); ce != nil {
			return nil, ce
		}
		if ce := validateBatchCreateOutbounds(tx, clients, itemOutbounds); ce != nil {
			return nil, ce
		}
		nowUnix := time.Now().Unix()
		for _, client := range clients {
			client.CreatedAt = nowUnix
			client.Inbounds = json.RawMessage(`[]`)
		}
		for start := 0; start < len(clients); start += 200 {
			end := start + 200
			if end > len(clients) {
				end = len(clients)
			}
			if err := tx.Omit("inbounds", "up", "down", "total_up", "total_down", "online_at").CreateInBatches(clients[start:end], 200).Error; err != nil {
				return nil, clientDBError("batch create clients", err)
			}
		}
		var relRows []model.ClientInbound
		var bindingRows []model.ClientEgressBinding
		clientIDs := make([]uint, 0, len(clients))
		for i, client := range clients {
			clientIDs = append(clientIDs, client.Id)
			for pos, inID := range itemInbounds[i] {
				relRows = append(relRows, model.ClientInbound{ClientId: client.Id, InboundId: inID, Position: pos})
			}
			if itemOutbounds[i] != nil {
				bindingRows = append(bindingRows, model.ClientEgressBinding{ClientId: client.Id, OutboundId: *itemOutbounds[i], CreatedAt: nowUnix})
			}
		}
		for start := 0; start < len(relRows); start += copyDataBatch {
			end := start + copyDataBatch
			if end > len(relRows) {
				end = len(relRows)
			}
			if err := tx.Create(relRows[start:end]).Error; err != nil {
				return nil, clientDBError("batch create inbounds", err)
			}
		}
		for start := 0; start < len(bindingRows); start += copyDataBatch {
			end := start + copyDataBatch
			if end > len(bindingRows) {
				end = len(bindingRows)
			}
			if err := tx.Create(bindingRows[start:end]).Error; err != nil {
				return nil, clientFieldErr("OUTBOUND_CONFLICT", "outboundId", "outbound is already exclusively bound to another client")
			}
		}
		if err := database.EnsureClientUsageForClients(tx, clientIDs); err != nil {
			return nil, clientDBError("batch create usage", err)
		}
		routeChanged = len(bindingRows) > 0
		if ce := acquireGuard(); ce != nil {
			return nil, ce
		}
		coreReq = CoreApplyRequest{
			InboundIDs:      append([]uint{}, allInboundIDs...),
			IdentityChanged: true,
			SyncLimits:      true,
			ReloadConfig:    routeChanged,
		}
		hasCore = true
		result = ClientBatchResult{Matched: len(clients), Changed: len(clients)}
		sampleNames := make([]string, 0, 20)
		for _, client := range clients {
			if len(sampleNames) < 20 {
				sampleNames = append(sampleNames, client.Name)
			}
		}
		extraAudit = map[string]any{"names": sampleNames}
	} else {
		rawTarget, ok := fields["target"]
		if !ok {
			return nil, clientFieldErr("INVALID_TARGET", "target", "target is required")
		}
		spec, ce := parseClientTarget(rawTarget)
		if ce != nil {
			return nil, ce
		}
		resolved, ce := resolveClientTarget(tx, actorID, spec, true)
		if ce != nil {
			if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
				return nil, replayErr
			} else if found {
				return clientDecodeBatchResult(stored)
			}
			return nil, ce
		}
		target = resolved
		targetIDs = resolved.allIDs()
		if len(targetIDs) == 0 {
			return nil, clientErr("EMPTY_TARGET", "target matched no clients")
		}
		if ce := lockAndVerifyClientTargets(tx, targetIDs); ce != nil {
			if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
				return nil, replayErr
			} else if found {
				return clientDecodeBatchResult(stored)
			}
			return nil, ce
		}
		// Recheck after acquiring all target row locks (including a deleted
		// target replay above) before any business write or audit.
		if stored, found, replayErr := clientTryStoredReplayTx(tx, &settled, actorID, key, hash); replayErr != nil {
			return nil, replayErr
		} else if found {
			return clientDecodeBatchResult(stored)
		}
		if clientBatchAfterVerifyHook != nil {
			clientBatchAfterVerifyHook()
		}
		matched := len(targetIDs)
		switch action {
		case "patch":
			if len(params) == 0 {
				return nil, clientFieldErr("INVALID_PARAMS", "params", "patch requires at least one field")
			}
			sets, patchFields, ce := parseBatchPatchFields(params, clientBatchPatchFields, "")
			if ce != nil {
				return nil, ce
			}
			baseline, ce := clientBatchCoreBaseline(tx, targetIDs, sets)
			if ce != nil {
				return nil, ce
			}
			oldInbounds, ce := clientBatchOldInbounds(tx, targetIDs, clientBatchHasEnableSet(sets))
			if ce != nil {
				return nil, ce
			}
			changedSet, ce := applyBatchSetUpdate(tx, targetIDs, sets)
			if ce != nil {
				return nil, ce
			}
			affectedIn := map[uint]bool{}
			if patchFields["inbounds"] || patchFields["addInbounds"] || patchFields["removeInbounds"] {
				inbChanged, affected, ce := applyBatchInbounds(tx, targetIDs, params)
				if ce != nil {
					return nil, ce
				}
				for id := range inbChanged {
					changedSet[id] = true
				}
				affectedIn = affected
			}
			enableChanged, limitsChanged := clientBatchCoreDelta(baseline, sets)
			coreReq = clientBatchBuildCoreRequest(enableChanged, limitsChanged, oldInbounds, affectedIn)
			hasCore = coreReq.needsApply()
			result = ClientBatchResult{Matched: matched, Changed: len(changedSet)}
			extraAudit = map[string]any{"fields": clientFieldNamesFromBoolMap(patchFields)}
		case "renew":
			for key := range params {
				if key != "addDays" && key != "addVolume" && key != "patch" {
					return nil, clientFieldErr("INVALID_FIELD", "params."+key, "renew accepts addDays, addVolume and optional patch")
				}
			}
			var addDays int64
			if raw, ok := params["addDays"]; ok {
				v, ce := parseClientIntField("addDays", raw, 64)
				if ce != nil {
					return nil, ce
				}
				if v < -maxBulkAddDays || v > maxBulkAddDays {
					return nil, clientFieldErr("INVALID_PARAMS", "params.addDays", "addDays is out of range")
				}
				addDays = v
			}
			var addVolume int64
			if raw, ok := params["addVolume"]; ok {
				v, ce := parseClientIntField("addVolume", raw, 64)
				if ce != nil {
					return nil, ce
				}
				if v < -maxBulkAddGB || v > maxBulkAddGB {
					return nil, clientFieldErr("INVALID_PARAMS", "params.addVolume", "addVolume is out of range")
				}
				addVolume = v
			}
			if addDays == 0 && addVolume == 0 {
				return nil, clientFieldErr("INVALID_PARAMS", "params", "renew requires addDays or addVolume to be non-zero")
			}
			if ce := checkBatchRenewOverflow(tx, targetIDs, addDays, addVolume); ce != nil {
				return nil, ce
			}
			var sets []clientBatchSet
			patchSets := []clientBatchSet{}
			patchFields := map[string]bool{}
			if rawPatch, ok := params["patch"]; ok {
				if ce := rejectNullField("params.patch", rawPatch); ce != nil {
					return nil, ce
				}
				trimmed := bytes.TrimSpace(rawPatch)
				if len(trimmed) == 0 || trimmed[0] != '{' {
					return nil, clientFieldErr("INVALID_PARAMS", "params.patch", "patch must be an object")
				}
				var patchParams map[string]json.RawMessage
				if err := json.Unmarshal(trimmed, &patchParams); err != nil {
					return nil, clientFieldErr("INVALID_PARAMS", "params.patch", "patch must be an object")
				}
				for key := range patchParams {
					if key == "expiry" || key == "volume" {
						return nil, clientFieldErr("INVALID_FIELD", "params.patch."+key, "renew patch must not specify absolute expiry or volume")
					}
				}
				ps, pf, ce := parseBatchPatchFields(patchParams, clientRenewPatchFields, "patch.")
				if ce != nil {
					return nil, ce
				}
				patchSets = ps
				sets = append(sets, ps...)
				patchFields = pf
			}
			if addDays != 0 {
				sets = append(sets, clientBatchSet{AddMode: "expiry", AddArg: addDays * 86400, Field: "addDays"})
			}
			if addVolume != 0 {
				sets = append(sets, clientBatchSet{AddMode: "volume", AddArg: addVolume * (1024 * 1024 * 1024), Field: "addVolume"})
			}
			baseline, ce := clientBatchCoreBaseline(tx, targetIDs, patchSets)
			if ce != nil {
				return nil, ce
			}
			oldInbounds, ce := clientBatchOldInbounds(tx, targetIDs, clientBatchHasEnableSet(patchSets))
			if ce != nil {
				return nil, ce
			}
			changedSet, ce := applyBatchSetUpdate(tx, targetIDs, sets)
			if ce != nil {
				return nil, ce
			}
			enableChanged, limitsChanged := clientBatchCoreDelta(baseline, patchSets)
			coreReq = clientBatchBuildCoreRequest(enableChanged, limitsChanged, oldInbounds, nil)
			hasCore = coreReq.needsApply()
			result = ClientBatchResult{Matched: matched, Changed: len(changedSet)}
			extraAudit = map[string]any{"fields": clientFieldNamesFromBoolMap(patchFields), "addDays": addDays, "addVolumeGB": addVolume}
		case "rebindOutbounds":
			rebindResult, rebindReq, rebindRouteChanged, rebindAudit, rebindDryRun, ce := s.batchRebindOutbounds(tx, targetIDs, params)
			if ce != nil {
				return nil, ce
			}
			result = *rebindResult
			coreReq = rebindReq
			routeChanged = rebindRouteChanged
			hasCore = rebindReq.needsApply()
			extraAudit = rebindAudit
			if rebindDryRun {
				if rbErr := clientRollbackTxOnce(tx, &settled); rbErr != nil {
					return nil, clientDBError("rebind dry run rollback", rbErr)
				}
				return &result, nil
			}
			if ce := acquireGuard(); ce != nil {
				return nil, ce
			}
		case "resetUsage":
			if len(params) != 0 {
				return nil, clientFieldErr("INVALID_PARAMS", "params", "resetUsage params must be {}")
			}
			if ce := checkLegacyStatsReset(); ce != nil {
				return nil, ce
			}
			if err := database.ResetClientUsage(tx, targetIDs); err != nil {
				return nil, clientDBError("batch reset usage", err)
			}
			result = ClientBatchResult{Matched: matched, Changed: matched, Apply: ClientApply{State: "notRequired"}}
		case "delete":
			if len(params) != 0 {
				return nil, clientFieldErr("INVALID_PARAMS", "params", "delete params must be {}")
			}
			inboundIDs, changed, err := (&ClientService{}).DeleteClients(tx, targetIDs)
			if err != nil {
				return nil, clientDBError("batch delete", err)
			}
			routeChanged = changed
			if ce := acquireGuard(); ce != nil {
				return nil, ce
			}
			coreReq = CoreApplyRequest{
				InboundIDs:      append([]uint{}, inboundIDs...),
				IdentityChanged: true,
				SyncLimits:      true,
				ReloadConfig:    routeChanged,
			}
			hasCore = true
			result = ClientBatchResult{Matched: matched, Changed: matched}
		}
	}
	if !hasCore && result.Apply.State == "" {
		result.Apply = ClientApply{State: "notRequired"}
	}
	if ce := insertClientAudit(tx, canonicalActor, action, batchAuditSummary(action, result.Matched, result.Changed, target, extraAudit)); ce != nil {
		return nil, clientDBError("batch audit", ce)
	}
	var predictedHandle CoreApplyHandle
	if hasCore {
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
	if err := insertClientIdempotency(tx, actorID, key, hash, "batch", result); err != nil {
		if rbErr := clientRollbackTxOnce(tx, &settled); rbErr != nil {
			return nil, clientDBError("batch idempotency rollback", errors.Join(err, rbErr))
		}
		if unlockSettlement != nil {
			unlockSettlement()
		}
		if routeGuard != nil {
			routeGuard.release()
			routeGuard = nil
		}
		replay, found, replayErr := clientLookupBatchReplay(db, actorID, key, hash)
		if found {
			if replayErr != nil {
				return nil, replayErr
			}
			return replay, nil
		}
		return nil, clientDBError("batch idempotency save", err)
	}
	if hasCore {
		handle, ce := clientRegisterCoreApplyTx(tx, coreReq)
		if ce != nil {
			return nil, ce
		}
		if handle.Noop || handle.Version != predictedVersion {
			return nil, clientDBError("verify batch core apply", fmt.Errorf("registered version %d does not match stored version %d", handle.Version, predictedVersion))
		}
		predictedHandle = handle
	}
	commitCe, uncertain := clientCommitResourceTxOutcome(tx, "batch")
	settled = true
	if unlockSettlement != nil {
		unlockSettlement()
	}
	if routeGuard != nil {
		routeGuard.release()
		routeGuard = nil
	}
	if uncertain {
		replay, found, replayErr := clientLookupBatchReplay(db, actorID, key, hash)
		if found && replayErr == nil {
			return replay, nil
		}
		return nil, commitCe
	}
	if commitCe != nil {
		return nil, commitCe
	}
	touchClientResourceLastUpdate()
	if hasCore {
		result.Apply = clientApplyResultFromHandle(predictedHandle)
	}
	return &result, nil
}

func clientFieldNamesFromBoolMap(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func lockAndVerifyClientTargets(tx *gorm.DB, ids []uint) *ClientResourceError {
	if clientTargetVerifyBeforeQueryHook != nil {
		clientTargetVerifyBeforeQueryHook()
	}
	missing := make([]uint, 0, 8)
	missingCount := 0
	for start := 0; start < len(ids); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		q := tx.Model(&model.Client{}).Where("id IN ?", chunk).Order("id ASC")
		if tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var found []uint
		if err := q.Pluck("id", &found).Error; err != nil {
			return clientDBError("target lock", err)
		}
		foundSet := make(map[uint]bool, len(found))
		for _, id := range found {
			foundSet[id] = true
		}
		for _, id := range chunk {
			if !foundSet[id] {
				missingCount++
				if len(missing) < 20 {
					missing = append(missing, id)
				}
			}
		}
	}
	if missingCount > 0 {
		return &ClientResourceError{
			Code: "TARGET_MISSING", Field: "target",
			Message: fmt.Sprintf("%d target client(s) no longer exist; confirm the selection again", missingCount),
			IDs:     missing,
			Details: map[string]any{"missingCount": missingCount, "sampleIds": missing},
		}
	}
	return nil
}

func checkBatchRenewOverflow(tx *gorm.DB, ids []uint, addDays, addVolume int64) *ClientResourceError {
	expiryDelta := addDays * 86400
	volumeDelta := addVolume * (1024 * 1024 * 1024)
	check := func(column string, delta int64, field string) *ClientResourceError {
		// Old/new semantics only add to values > 0, and both increments are
		// bounded by the request validation above. Negative decrements cannot
		// underflow int64, so only positive addition can overflow.
		if delta <= 0 {
			return nil
		}
		cond := column + " > 0 AND " + column + " > ?"
		threshold := int64(math.MaxInt64) - delta
		for start := 0; start < len(ids); start += dataQueryChunk {
			end := start + dataQueryChunk
			if end > len(ids) {
				end = len(ids)
			}
			var count int64
			if err := tx.Model(&model.Client{}).Where("id IN ?", ids[start:end]).Where(cond, threshold).Count(&count).Error; err != nil {
				return clientDBError("renew overflow check", err)
			}
			if count > 0 {
				return clientFieldErr("INVALID_PARAMS", field, field+" would overflow the stored value")
			}
		}
		return nil
	}
	if ce := check("expiry", expiryDelta, "params.addDays"); ce != nil {
		return ce
	}
	if ce := check("volume", volumeDelta, "params.addVolume"); ce != nil {
		return ce
	}
	return nil
}

func validateBatchCreateOutbounds(tx *gorm.DB, clients []*model.Client, itemOutbounds []*uint) *ClientResourceError {
	outboundIDs := make([]uint, 0)
	seen := map[uint]bool{}
	for i, oid := range itemOutbounds {
		if oid == nil {
			continue
		}
		if seen[*oid] {
			return &ClientResourceError{Code: "OUTBOUND_CONFLICT", Field: fmt.Sprintf("items[%d].outboundId", i), Message: "an outbound can be bound to only one client"}
		}
		seen[*oid] = true
		outboundIDs = append(outboundIDs, *oid)
	}
	if len(outboundIDs) == 0 {
		return nil
	}
	// Lock all requested outbound rows once in globally deduplicated ascending
	// ID order, using the same query that reads the latest row snapshot. The
	// validation loop below stays in original item order so error indexes do not
	// change with lock ordering.
	outboundIDs = normalizeUintList(outboundIDs)
	byID := make(map[uint]model.Outbound, len(outboundIDs))
	for start := 0; start < len(outboundIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(outboundIDs) {
			end = len(outboundIDs)
		}
		q := tx.Model(&model.Outbound{}).Select("id", "type", "tag", "options").Where("id IN ?", outboundIDs[start:end]).Order("id ASC")
		if tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var rows []model.Outbound
		if err := q.Find(&rows).Error; err != nil {
			return clientDBError("batch outbound lookup", err)
		}
		for _, row := range rows {
			byID[row.Id] = row
		}
	}
	if err := lockRouteConfigSharedTx(tx); err != nil {
		return clientDBError("route config lock", err)
	}
	bound := map[uint]bool{}
	for start := 0; start < len(outboundIDs); start += dataQueryChunk {
		end := start + dataQueryChunk
		if end > len(outboundIDs) {
			end = len(outboundIDs)
		}
		var rows []model.ClientEgressBinding
		if err := tx.Where("outbound_id IN ?", outboundIDs[start:end]).Find(&rows).Error; err != nil {
			return clientDBError("batch outbound bindings", err)
		}
		for _, row := range rows {
			bound[row.OutboundId] = true
		}
	}
	route, ce := readClientStoredRoute(tx)
	if ce != nil {
		return ce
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
			return clientDBError("batch first outbound", err)
		}
		firstID = first.Id
	}
	for i, oid := range itemOutbounds {
		if oid == nil {
			continue
		}
		o, ok := byID[*oid]
		if !ok {
			return clientFieldErr("OUTBOUND_NOT_FOUND", fmt.Sprintf("items[%d].outboundId", i), "outbound does not exist")
		}
		kind := strings.ToLower(strings.TrimSpace(o.Type))
		if kind == "direct" || kind == "block" {
			return clientFieldErr("OUTBOUND_NOT_EXCLUSIVE", fmt.Sprintf("items[%d].outboundId", i), "direct/block outbounds cannot be exclusive managed exits")
		}
		if bound[*oid] {
			return clientFieldErr("OUTBOUND_CONFLICT", fmt.Sprintf("items[%d].outboundId", i), "outbound is already exclusively bound to another client")
		}
		if route.Final == o.Tag || (route.Final == "" && firstID == o.Id) {
			return clientFieldErr("OUTBOUND_CONFLICT", fmt.Sprintf("items[%d].outboundId", i), "outbound is a shared final or implicit default")
		}
		if ruleTags[o.Tag] || ruleUsers[clients[i].Name] {
			return clientFieldErr("OUTBOUND_CONFLICT", fmt.Sprintf("items[%d].outboundId", i), "a manual route rule already references this outbound or client")
		}
	}
	return nil
}
