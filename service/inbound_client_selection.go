package service

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// InboundClientSelection describes the customer relationships for a new inbound.
type InboundClientSelection struct {
	Mode   string
	Groups []string
	IDs    []uint
}

func (s *InboundService) validateClientSelection(data json.RawMessage, inboundType string) error {
	var fields struct {
		ID      uint `json:"id"`
		Version int  `json:"version"`
		Managed bool `json:"managed"`
	}
	if json.Unmarshal(data, &fields) != nil || fields.ID != 0 || fields.Managed || !s.hasUser(inboundType) || (inboundType == "shadowtls" && fields.Version < 3) {
		return errors.New("clientSelection requires a new user-capable inbound")
	}
	return nil
}

func bindInboundClientSelection(tx *gorm.DB, inboundID uint, selection *InboundClientSelection) error {
	pg := tx.Dialector.Name() == "postgres"
	lockAndBind := func(query *gorm.DB, expected int) error {
		if pg {
			query = query.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var selected []uint
		if err := query.Order("id ASC").Pluck("id", &selected).Error; err != nil {
			return err
		}
		if expected > 0 && len(selected) != expected {
			return errors.New("some selected clients no longer exist; reselect clients and try again")
		}
		// Use a new statement snapshot after acquiring the client locks so
		// MAX(position) sees relationship writes committed while we waited.
		for ids := range slices.Chunk(selected, dataQueryChunk) {
			result := tx.Exec(`INSERT INTO client_inbounds (client_id, inbound_id, position)
				SELECT c.id, ?, COALESCE((SELECT MAX(ci.position)+1 FROM client_inbounds ci WHERE ci.client_id = c.id), 0)
				FROM clients c WHERE c.id IN ?`, inboundID, ids)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(ids)) {
				return errors.New("inbound client relationships changed during save")
			}
		}
		return nil
	}
	clients := tx.Model(&model.Client{})
	switch selection.Mode {
	case "all":
		return lockAndBind(clients, 0)
	case "group":
		if len(selection.Groups) == 0 {
			return nil
		}
		// One bound group predicate acquires rows in global ID order, even
		// when a request lists more groups than a normal bind chunk.
		groups, err := json.Marshal(selection.Groups)
		if err != nil {
			return err
		}
		predicate := `COALESCE("group", '') IN (SELECT value FROM json_each(?))`
		if pg {
			predicate = `COALESCE("group", '') IN (SELECT jsonb_array_elements_text(CAST(? AS jsonb)))`
		}
		return lockAndBind(clients.Where(predicate, string(groups)), 0)
	case "client":
		ids := slices.Clone(selection.IDs)
		slices.Sort(ids)
		for chunk := range slices.Chunk(slices.Compact(ids), dataQueryChunk) {
			if err := lockAndBind(clients.Session(&gorm.Session{}).Where("id IN ?", chunk), len(chunk)); err != nil {
				return err
			}
		}
	default:
		return errors.New("invalid clientSelection mode")
	}
	return nil
}

// SaveInbound uses the normal config save transaction and exposes only the
// existing post-commit apply status to the small-response caller.
func (s *ConfigService) SaveInbound(act string, data json.RawMessage, initUsers, actor, hostname string, selection *InboundClientSelection) ([]string, ConfigSectionApply, error) {
	var apply ConfigSectionApply
	if selection != nil && (act != "new" || initUsers != "") {
		return nil, apply, errors.New("clientSelection is only available for inbound creation without initUsers")
	}
	objects, err := s.saveWithInboundSelection("inbounds", act, data, initUsers, actor, hostname, nil, &apply, selection)
	return objects, apply, err
}
