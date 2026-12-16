package service

import (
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
		return nil, err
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
		var existing model.Outbound
		oldTag := ""
		bound := false
		effectiveChanged := true
		if act == "edit" {
			if err = tx.Where("id = ?", outbound.Id).First(&existing).Error; err != nil {
				return common.NewErrorf("outbound #%d not found", outbound.Id)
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
		if act == "edit" {
			bound, err = validateManagedOutboundChangeStatus(tx, existing, outbound, outbound.Tag != existing.Tag)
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
		var existing model.Outbound
		loadErr := tx.Where("tag = ?", tag).First(&existing).Error
		if loadErr != nil && !errors.Is(loadErr, gorm.ErrRecordNotFound) {
			return loadErr
		}
		if loadErr == nil {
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
				return common.NewErrorf("outbound %q is exclusively bound to %d client(s); rebind or delete the client before deleting the outbound", tag, bound)
			}
			if err = validateNoBoundImplicitDefaultAfterChange(tx, existing.Id, nil); err != nil {
				return err
			}
		}
		if plan != nil {
			plan.addOutboundDelete(tag)
		} else if corePtr != nil && corePtr.IsRunning() {
			err = corePtr.RemoveOutbound(tag)
			if err != nil && err != os.ErrInvalid {
				return err
			}
		}
		if loadErr == nil {
			if err = deleteBindingForOutboundTx(tx, existing.Id); err != nil {
				return err
			}
		}
		err = tx.Where("tag = ?", tag).Delete(model.Outbound{}).Error
		if err != nil {
			return err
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

type ReplaceOutboundsResult struct {
	Saved     int                      `json:"saved"`
	Applied   bool                     `json:"applied"`
	Warning   string                   `json:"warning,omitempty"`
	Outbounds []map[string]interface{} `json:"outbounds"`
}

// ReplaceServers updates server/server_port/username/password in place for a
// batch of SOCKS/HTTP outbounds. All rows are validated before any write; a bad
// target rolls the whole batch back. The other options, id, tag and type are
// preserved byte-for-byte at the JSON value level.
func (o *OutboundService) ReplaceServers(items []ReplaceOutboundItem) (*ReplaceOutboundsResult, error) {
	if len(items) == 0 {
		return nil, common.NewError("no outbound targets")
	}
	var routeGuard *coreRouteWriteGuard
	defer func() { routeGuard.release() }()
	var updatedIDs []uint
	handle, err := RunCoreApplyTxWithRequest(func(tx *gorm.DB) (CoreApplyRequest, error) {
		seen := make(map[string]bool, len(items))
		tags := make([]string, 0, len(items))
		changedIDs := make([]uint, 0, len(items))
		for _, item := range items {
			tag := strings.TrimSpace(item.Tag)
			if tag == "" {
				return CoreApplyRequest{}, common.NewError("outbound target tag is empty")
			}
			if seen[tag] {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q appears more than once", tag)
			}
			seen[tag] = true
			tags = append(tags, tag)
			if item.ServerPort == 0 {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: port must be 1-65535", tag)
			}
			server := strings.TrimSpace(item.Server)
			if server == "" {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: server is empty", tag)
			}

			var outbound model.Outbound
			if err := tx.Where("tag = ?", tag).First(&outbound).Error; err != nil {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: %v", tag, err)
			}
			kind := strings.ToLower(outbound.Type)
			if kind != "socks" && kind != "http" {
				return CoreApplyRequest{}, common.NewErrorf("outbound %q: type %q is not supported", tag, outbound.Type)
			}

			options := make(map[string]json.RawMessage)
			if len(outbound.Options) > 0 {
				if err := json.Unmarshal(outbound.Options, &options); err != nil {
					return CoreApplyRequest{}, common.NewErrorf("outbound %q: invalid options", tag)
				}
			}
			options["server"] = mustJSON(server)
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
			if changed {
				if err = tx.Model(model.Outbound{}).Where("id = ?", outbound.Id).
					Update("options", encoded).Error; err != nil {
					return CoreApplyRequest{}, err
				}
				changedIDs = append(changedIDs, outbound.Id)
			}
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
		updatedIDs = changedIDs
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

	result := &ReplaceOutboundsResult{Saved: len(items)}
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
	_ = updatedIDs
	if list, err := o.GetAll(); err == nil {
		result.Outbounds = *list
	} else if result.Warning == "" {
		result.Warning = fmt.Sprintf("configuration saved, but reloading the outbound list failed: %s", coreApplyErrorSummary(err))
	}
	return result, nil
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
