package service

import (
	"sort"

	"github.com/alireza0/s-ui/util/common"
	"github.com/alireza0/s-ui/util/rateconv"

	"gorm.io/gorm"
)

// applyLegacyBulkEditPartial runs the legacy clients editbulk partial dialog
// payload through the same chunked set UPDATE helper as the new batch patch.
// It uses only the caller's transaction: validation and existence checks finish
// before the first write; any missing id fails the whole batch.
// clientLegacyBulkAfterVerifyHook is a test seam between target verification
// and the legacy bulk UPDATE.
var clientLegacyBulkAfterVerifyHook func()

func applyLegacyBulkEditPartial(tx *gorm.DB, req bulkClientEdit) error {
	if len(req.Ids) == 0 {
		return common.NewErrorf("no clients selected for bulk edit")
	}
	if req.AddDays > maxBulkAddDays || req.AddDays < -maxBulkAddDays {
		return common.NewErrorf("addDays must be between -%d and %d", maxBulkAddDays, maxBulkAddDays)
	}
	if req.AddVolume > maxBulkAddGB || req.AddVolume < -maxBulkAddGB {
		return common.NewErrorf("addVolume must be between -%d and %d GB", maxBulkAddGB, maxBulkAddGB)
	}
	clamp := func(v *int) *int {
		if v == nil {
			return nil
		}
		n := *v
		if n < 0 {
			n = 0
		}
		return &n
	}
	maxConns := clamp(req.MaxConns)
	ipLimit := clamp(req.IPLimit)
	upMbps := clamp(req.UpMbps)
	downMbps := clamp(req.DownMbps)
	if upMbps != nil && int64(*upMbps) > rateconv.MaxMbps {
		return common.NewErrorf("upMbps must not exceed %d", rateconv.MaxMbps)
	}
	if downMbps != nil && int64(*downMbps) > rateconv.MaxMbps {
		return common.NewErrorf("downMbps must not exceed %d", rateconv.MaxMbps)
	}
	if req.DynamicDown != nil {
		if err := validateDynamicRule(req.DynamicDown.rule()); err != nil {
			return err
		}
	}
	seen := make(map[uint]bool, len(req.Ids))
	ids := make([]uint, 0, len(req.Ids))
	for _, id := range req.Ids {
		if id == 0 {
			return common.NewErrorf("client id is required for bulk edit")
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	// Global stable ID order for deterministic chunking/locking, then reuse
	// the same lock-and-verify helper as the new batch path (PG FOR UPDATE,
	// SQLite immediate transaction) so concurrent deletes cannot slip between
	// verification and the UPDATE.
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if ce := lockAndVerifyClientTargets(tx, ids); ce != nil {
		if ce.Code == "TARGET_MISSING" && len(ce.IDs) > 0 {
			return common.NewErrorf("client #%d no longer exists", ce.IDs[0])
		}
		return common.NewError(ce.Message)
	}
	if ce := checkBatchRenewOverflow(tx, ids, req.AddDays, req.AddVolume); ce != nil {
		return common.NewError(ce.Message)
	}
	if clientLegacyBulkAfterVerifyHook != nil {
		clientLegacyBulkAfterVerifyHook()
	}
	var sets []clientBatchSet
	if maxConns != nil {
		sets = append(sets, clientBatchSet{Column: "max_conns", Value: *maxConns, Compare: "max_conns <> ?", CompareKind: "int", Field: "maxConns"})
	}
	if ipLimit != nil {
		sets = append(sets, clientBatchSet{Column: "ip_limit", Value: *ipLimit, Compare: "ip_limit <> ?", CompareKind: "int", Field: "ipLimit"})
	}
	if upMbps != nil {
		sets = append(sets, clientBatchSet{Column: "up_mbps", Value: *upMbps, Compare: "up_mbps <> ?", CompareKind: "int", Field: "upMbps"})
	}
	if downMbps != nil {
		sets = append(sets, clientBatchSet{Column: "down_mbps", Value: *downMbps, Compare: "down_mbps <> ?", CompareKind: "int", Field: "downMbps"})
	}
	if req.Enable != nil {
		sets = append(sets, clientBatchSet{Column: "enable", Value: *req.Enable, Compare: "(CASE WHEN enable THEN 1 ELSE 0 END) <> ?", CompareKind: "bool", Field: "enable"})
	}
	if req.DynamicDown != nil {
		if req.DynamicDown.Enabled {
			rule := req.DynamicDown.rule()
			sets = append(sets,
				clientBatchSet{Column: "dynamic_down_enabled", Value: rule.Enabled, Compare: "(CASE WHEN dynamic_down_enabled THEN 1 ELSE 0 END) <> ?", CompareKind: "bool", Field: "dynamicDown"},
				clientBatchSet{Column: "dynamic_down_threshold_mbps", Value: rule.ThresholdMbps, Compare: "dynamic_down_threshold_mbps <> ?", CompareKind: "int", Field: "dynamicDown"},
				clientBatchSet{Column: "dynamic_down_trigger_seconds", Value: rule.TriggerSeconds, Compare: "dynamic_down_trigger_seconds <> ?", CompareKind: "int", Field: "dynamicDown"},
				clientBatchSet{Column: "dynamic_down_limit_mbps", Value: rule.LimitMbps, Compare: "dynamic_down_limit_mbps <> ?", CompareKind: "int", Field: "dynamicDown"},
				clientBatchSet{Column: "dynamic_down_limit_seconds", Value: rule.LimitSeconds, Compare: "dynamic_down_limit_seconds <> ?", CompareKind: "int", Field: "dynamicDown"},
			)
		} else {
			sets = append(sets, clientBatchSet{Column: "dynamic_down_enabled", Value: false, Compare: "(CASE WHEN dynamic_down_enabled THEN 1 ELSE 0 END) <> ?", CompareKind: "bool", Field: "dynamicDown"})
		}
	}
	if req.AddDays != 0 {
		sets = append(sets, clientBatchSet{AddMode: "expiry", AddArg: req.AddDays * 86400, Field: "addDays"})
	}
	if req.AddVolume != 0 {
		sets = append(sets, clientBatchSet{AddMode: "volume", AddArg: req.AddVolume * (1024 * 1024 * 1024), Field: "addVolume"})
	}
	if len(sets) == 0 {
		return nil
	}
	if _, ce := applyBatchSetUpdate(tx, ids, sets); ce != nil {
		return common.NewError(ce.Message)
	}
	return nil
}
