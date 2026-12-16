package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

type OutboundService struct{}

func (o *OutboundService) GetAll() (*[]map[string]interface{}, error) {
	db := database.GetDB()
	outbounds := []*model.Outbound{}
	err := db.Model(model.Outbound{}).Order("id ASC").Scan(&outbounds).Error
	if err != nil {
		return nil, err
	}
	var data []map[string]interface{}
	for _, outbound := range outbounds {
		outData := map[string]interface{}{
			"id":   outbound.Id,
			"type": outbound.Type,
			"tag":  outbound.Tag,
		}
		if outbound.Options != nil {
			var restFields map[string]json.RawMessage
			if err := json.Unmarshal(outbound.Options, &restFields); err != nil {
				return nil, err
			}
			for k, v := range restFields {
				outData[k] = v
			}
		}
		data = append(data, outData)
	}
	return &data, nil
}

func (o *OutboundService) GetAllConfig(db *gorm.DB) ([]json.RawMessage, error) {
	var outboundsJson []json.RawMessage
	var outbounds []*model.Outbound
	err := db.Model(model.Outbound{}).Order("id ASC").Scan(&outbounds).Error
	if err != nil {
		return nil, newStorageReadError(err)
	}
	for _, outbound := range outbounds {
		outboundJson, err := outbound.MarshalJSON()
		if err != nil {
			return nil, err
		}
		outboundsJson = append(outboundsJson, outboundJson)
	}
	return outboundsJson, nil
}

func (s *OutboundService) Save(tx *gorm.DB, act string, data json.RawMessage) error {
	var err error
	plan := coreApplyPlanFrom(tx)

	switch act {
	case "new", "edit":
		var outbound model.Outbound
		err = outbound.UnmarshalJSON(data)
		if err != nil {
			return err
		}
		exactOptions, err := outboundRequestExactOptionsJSON(data)
		if err != nil {
			return err
		}
		outbound.Options = exactOptions
		outbound.Type = strings.TrimSpace(outbound.Type)
		outbound.Tag = strings.TrimSpace(outbound.Tag)
		if outbound.Type == "" || outbound.Tag == "" {
			return common.NewError("outbound type and tag are required")
		}
		if act == "new" && outbound.Id != 0 {
			return common.NewError("new outbound must not carry an id; use edit to change an existing outbound")
		}
		if err = lockOutboundTagWriteTx(tx); err != nil {
			return err
		}
		var existing model.Outbound
		oldTag := ""
		bound := false
		effectiveChanged := true
		if act == "edit" {
			existing, err = lockOutboundByIDTx(tx, outbound.Id)
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return common.NewErrorf("outbound #%d not found", outbound.Id)
				}
				return err
			}
			oldTag = existing.Tag
		}
		// Check tag uniqueness and managed binding invariants before touching
		// the running core or the database, so a rejected change has no side
		// effect.
		tagQuery := tx.Model(&model.Outbound{}).Where("tag = ?", outbound.Tag)
		if act == "edit" {
			tagQuery = tagQuery.Where("id != ?", outbound.Id)
		}
		var tagCount int64
		if err = tagQuery.Count(&tagCount).Error; err != nil {
			return err
		}
		if tagCount > 0 {
			return common.NewErrorf("outbound tag %q is already in use", outbound.Tag)
		}
		// Check the reverse table only when the tag is new or being changed;
		// leaving a legacy duplicate tag untouched keeps the row editable,
		// while renaming away or deleting remains available to repair it.
		if act == "new" || outbound.Tag != oldTag {
			takenByEndpoint, conflictErr := outboundTagExistsTx(tx, "endpoints", outbound.Tag)
			if conflictErr != nil {
				return conflictErr
			}
			if takenByEndpoint {
				return common.NewErrorf("outbound tag %q is already in use", outbound.Tag)
			}
		}
		if act == "edit" {
			boundNow, bindErr := isBoundOutbound(tx, existing.Id)
			if bindErr != nil {
				return bindErr
			}
			if boundNow {
				if err = lockRouteConfigSharedTx(tx); err != nil {
					return err
				}
			}
			bound, err = validateManagedOutboundChangeStatusWithBound(tx, existing, outbound, outbound.Tag != existing.Tag, boundNow)
			if err != nil {
				return err
			}
			if err = validateNoBoundImplicitDefaultAfterChange(tx, 0, &outbound); err != nil {
				return err
			}
			effectiveChanged, err = outboundEffectiveChanged(existing, outbound)
			if err != nil {
				return err
			}
		} else {
			if err = validateNoBoundImplicitDefaultAfterChange(tx, 0, nil); err != nil {
				return err
			}
		}

		if plan == nil && corePtr != nil && corePtr.IsRunning() && effectiveChanged {
			configData, err := outbound.MarshalJSON()
			if err != nil {
				return err
			}
			if act == "edit" {
				err = corePtr.RemoveOutbound(oldTag)
				if err != nil && err != os.ErrInvalid {
					return err
				}
			}
			err = corePtr.AddOutbound(configData)
			if err != nil {
				return err
			}
		}

		err = tx.Save(&outbound).Error
		if err != nil {
			return err
		}
		if plan != nil && effectiveChanged {
			plan.addOutboundUpsert(outbound.Id, oldTag)
			if act == "edit" && bound {
				plan.markRouteWrite()
			}
		}
	case "del":
		var tag string
		err = json.Unmarshal(data, &tag)
		if err != nil {
			return err
		}
		existing, found, err := lockOutboundByTagTx(tx, tag)
		if err != nil {
			return err
		}
		if !found {
			// Do not issue a blind DELETE by tag after a missing lookup: a
			// concurrent transaction may have created a new row with this tag
			// while we waited. A delete that found no locked row is a no-op and
			// must not remove or schedule removal of another transaction's row.
			return nil
		}
		// The outbound row is already locked; acquire the route-config exclusive
		// lock only now, before checking bindings or the next implicit default.
		if err = lockRouteConfigExclusiveTx(tx); err != nil {
			return err
		}
		// A managed exclusive outbound must not be deleted out from under its
		// authenticated client: removing it would silently fall that client
		// through to the default/final outbound. Refuse before touching the
		// running core or the database; the operator must rebind or delete
		// the client first.
		var bound int64
		if err = tx.Model(&model.ClientEgressBinding{}).
			Where("outbound_id = ?", existing.Id).Count(&bound).Error; err != nil {
			return err
		}
		if bound > 0 {
			return common.NewErrorf("outbound %q is exclusively bound to %d client(s); rebind or delete the client before deleting the outbound", existing.Tag, bound)
		}
		if err = validateNoBoundImplicitDefaultAfterChange(tx, existing.Id, nil); err != nil {
			return err
		}
		if plan != nil {
			plan.addOutboundDelete(existing.Tag)
		} else if corePtr != nil && corePtr.IsRunning() {
			err = corePtr.RemoveOutbound(existing.Tag)
			if err != nil && err != os.ErrInvalid {
				return err
			}
		}
		if err = deleteBindingForOutboundTx(tx, existing.Id); err != nil {
			return err
		}
		res := tx.Where("id = ? AND tag = ?", existing.Id, existing.Tag).Delete(model.Outbound{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return common.NewErrorf("outbound %q changed during delete", tag)
		}
	default:
		return common.NewErrorf("unknown action: %s", act)
	}
	return nil
}

// ReplaceOutboundItem is one target in an atomic "replace IP" batch. Tag, not
// id, is the stable target: users and routes keep referring to the same tag.
type ReplaceOutboundItem struct {
	Tag        string `json:"tag"`
	Server     string `json:"server"`
	ServerPort uint16 `json:"server_port"`
	Username   string `json:"username"`
	Password   string `json:"password"`
}

type ReplaceOutboundsSummary struct {
	Saved   int    `json:"saved"`
	Applied bool   `json:"applied"`
	Warning string `json:"warning,omitempty"`
}

type ReplaceOutboundsResult struct {
	ReplaceOutboundsSummary
	Outbounds []map[string]interface{} `json:"outbounds"`
}

// ReplaceServers retains the legacy response with the refreshed outbound list.
func (o *OutboundService) ReplaceServers(items []ReplaceOutboundItem) (*ReplaceOutboundsResult, error) {
	summary, err := o.ReplaceServersSummary(items)
	if err != nil {
		return nil, err
	}
	result := &ReplaceOutboundsResult{ReplaceOutboundsSummary: *summary}
	if list, err := o.GetAll(); err == nil {
		result.Outbounds = *list
	} else if result.Warning == "" {
		result.Warning = fmt.Sprintf("configuration saved, but reloading the outbound list failed: %s", coreApplyErrorSummary(err))
	}
	return result, nil
}

// ReplaceServersSummary updates server/server_port/username/password in place
// for a batch of SOCKS/HTTP outbounds. All rows are validated before any write;
// a bad target rolls the whole batch back. The other options, id, tag and type
// are preserved at the JSON value level. The result reports commit and apply
// state without loading the outbound list.
func (o *OutboundService) ReplaceServersSummary(items []ReplaceOutboundItem) (*ReplaceOutboundsSummary, error) {
	if len(items) == 0 {
		return nil, common.NewError("no outbound targets")
	}
	var routeGuard *coreRouteWriteGuard
	defer func() { routeGuard.release() }()
	handle, err := RunCoreApplyTxWithRequest(func(tx *gorm.DB) (CoreApplyRequest, error) {
		type replacePlan struct {
			tag     string
			locked  model.Outbound
			encoded json.RawMessage
			changed bool
		}
		seen := make(map[string]bool, len(items))
		firstStructuralErr := error(nil)
		tags := make([]string, 0, len(items))
		trimmedTags := make([]string, 0, len(items))
		for _, raw := range items {
			tag := strings.TrimSpace(raw.Tag)
			var itemErr error
			if tag == "" {
				itemErr = common.NewError("outbound target tag is empty")
			} else if seen[tag] {
				itemErr = common.NewErrorf("outbound %q appears more than once", tag)
			} else {
				seen[tag] = true
				if raw.ServerPort == 0 {
					itemErr = common.NewErrorf("outbound %q: port must be 1-65535", tag)
				} else if strings.TrimSpace(raw.Server) == "" {
					itemErr = common.NewErrorf("outbound %q: server is empty", tag)
				}
			}
			if itemErr != nil {
				firstStructuralErr = itemErr
				break
			}
			tags = append(tags, tag)
			trimmedTags = append(trimmedTags, tag)
		}
		// Phase 1: resolve requested tags to stable IDs without relying on
		// per-item queries. Phase 2: lock every candidate row in globally
		// ascending stable-ID order before any write or validation decision.
		initialByTag := make(map[string]model.Outbound)
		if len(tags) > 0 {
			rows, loadErr := loadOutboundsByTagsTx(tx, tags)
			if loadErr != nil {
				return CoreApplyRequest{}, loadErr
			}
			initialByTag = rows
		}
		candidateIDs := make([]uint, 0, len(initialByTag))
		for _, row := range initialByTag {
			candidateIDs = append(candidateIDs, row.Id)
		}
		lockedByID, err := lockOutboundRowsByIDsTx(tx, candidateIDs)
		if err != nil {
			return CoreApplyRequest{}, err
		}
		plans := make([]replacePlan, 0, len(trimmedTags))
		changedIDs := make([]uint, 0, len(trimmedTags))
		for i := 0; i < len(trimmedTags); i++ {
			item := items[i]
			tag := trimmedTags[i]
			kickoff, ok := initialByTag[tag]
			if !ok {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: %v", tag, gorm.ErrRecordNotFound)
			}
			outbound, ok := lockedByID[kickoff.Id]
			if !ok || outbound.Tag != tag {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: %v", tag, gorm.ErrRecordNotFound)
			}
			kind := strings.ToLower(outbound.Type)
			if kind != "socks" && kind != "http" {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: type %q is not supported", tag, outbound.Type)
			}
			options, err := outboundStoredOptionsMap(outbound.Options)
			if err != nil {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: invalid options", tag)
			}
			options["server"] = mustJSON(strings.TrimSpace(item.Server))
			options["server_port"] = mustJSON(item.ServerPort)
			// Empty credentials mean "no auth" in the existing SOCKS/HTTP forms.
			setOrDeleteOption(options, "username", item.Username)
			setOrDeleteOption(options, "password", item.Password)
			encoded, err := json.MarshalIndent(options, "", "  ")
			if err != nil {
				return CoreApplyRequest{}, err
			}
			changed, err := outboundOptionsChanged(outbound.Options, encoded, outbound.Type)
			if err != nil {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: invalid options", tag)
			}
			plans = append(plans, replacePlan{tag: tag, locked: outbound, encoded: encoded, changed: changed})
			if changed {
				changedIDs = append(changedIDs, outbound.Id)
			}
		}
		if firstStructuralErr != nil {
			return CoreApplyRequest{}, firstStructuralErr
		}
		routeChanged := false
		if len(changedIDs) > 0 {
			boundSet, err := boundOutboundIDs(tx, changedIDs)
			if err != nil {
				return CoreApplyRequest{}, err
			}
			for _, id := range changedIDs {
				if boundSet[id] {
					routeChanged = true
					break
				}
			}
			if routeChanged {
				guard, guardErr := tryAcquireCoreRouteWriteGuard()
				if guardErr != nil {
					return CoreApplyRequest{}, guardErr
				}
				routeGuard = guard
			}
		}
		// All validation, fresh-row checks, diffs and binding checks completed
		// under the outbound row locks before any UPDATE/audit write.
		for _, plan := range plans {
			if !plan.changed {
				continue
			}
			res := tx.Model(model.Outbound{}).Where("id = ? AND tag = ?", plan.locked.Id, plan.locked.Tag).Update("options", plan.encoded)
			if res.Error != nil {
				return CoreApplyRequest{}, res.Error
			}
			if res.RowsAffected != 1 {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q changed during replace", plan.tag)
			}
		}
		// Sanitized audit summary in the same transaction (never store raw
		// options/credentials).
		summary, _ := json.Marshal(map[string]interface{}{"count": len(items), "tags": tags})
		if err := tx.Create(&model.Changes{
			DateTime: time.Now().Unix(),
			Actor:    "",
			Key:      "outbounds",
			Action:   "replace",
			Obj:      sanitizeAuditData(summary),
		}).Error; err != nil {
			return CoreApplyRequest{}, err
		}
		req := CoreApplyRequest{OutboundUpsertIDs: changedIDs}
		if routeChanged {
			req.ReloadConfig = true
		}
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	// Release the lifecycle guard after commit/rollback, before PublishCoreApply.
	routeGuard.release()

	result := &ReplaceOutboundsSummary{Saved: len(items)}
	if corePtr == nil {
		result.Warning = "configuration saved, but the core is not available"
	} else {
		status := CoreApplyResult{Version: handle.Version, State: "pending"}
		if !coreApplyPublishSkipped(handle) {
			status = PublishCoreApply(handle)
		}
		switch status.State {
		case "applied", "noop":
			result.Applied = true
		case "failed":
			msg := status.Error
			if msg == "" {
				msg = "core apply failed"
			}
			result.Warning = fmt.Sprintf("configuration saved, but applying it failed: %s", msg)
		case "pending":
			result.Warning = "configuration saved, but applying it is pending"
		default:
			result.Warning = "configuration saved, but applying it failed: core apply result unavailable"
		}
	}
	return result, nil
}

func outboundStoredOptionsMap(raw []byte) (map[string]json.RawMessage, error) {
	if len(raw) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, fmt.Errorf("outbound options must be a JSON object")
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &options); err != nil {
		return nil, err
	}
	if options == nil {
		return nil, fmt.Errorf("outbound options must be a JSON object")
	}
	return options, nil
}

func mustJSON(value interface{}) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`null`)
	}
	return encoded
}

func setOrDeleteOption(options map[string]json.RawMessage, key, value string) {
	if value == "" {
		delete(options, key)
		return
	}
	options[key] = mustJSON(value)
}
