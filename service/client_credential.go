package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

func clientUUIDPresent(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return true
	}
	_, ok := fields["uuid"]
	return ok
}

// preserveMissingUUID keeps the stored unified credential when an older caller
// omits the field. An explicit empty value is treated the same way: a normal
// edit must not silently undo a unification.
func (s *ClientService) preserveMissingUUID(tx *gorm.DB, client *model.Client, raw json.RawMessage) {
	if clientUUIDPresent(raw) && strings.TrimSpace(client.UUID) != "" {
		return
	}
	var existing model.Client
	if err := tx.Select("uuid").First(&existing, client.Id).Error; err != nil {
		return
	}
	client.UUID = existing.UUID
}

func (s *ClientService) preserveMissingUUIDBulk(tx *gorm.DB, clients []*model.Client, data json.RawMessage) {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil || len(raws) != len(clients) {
		return
	}
	missing := make([]uint, 0, len(clients))
	missingSet := make(map[uint]bool, len(clients))
	for i, client := range clients {
		if !clientUUIDPresent(raws[i]) || strings.TrimSpace(client.UUID) == "" {
			missing = append(missing, client.Id)
			missingSet[client.Id] = true
		}
	}
	if len(missing) == 0 {
		return
	}
	var rows []model.Client
	if err := tx.Select("id", "uuid").Where("id IN ?", missing).Find(&rows).Error; err != nil {
		return
	}
	old := make(map[uint]string, len(rows))
	for _, row := range rows {
		old[row.Id] = row.UUID
	}
	for _, client := range clients {
		if missingSet[client.Id] {
			client.UUID = old[client.Id]
		}
	}
}

// normalizeUnifiedUUID validates operator input and returns the canonical
// lower-case form. Invalid input is reported, never replaced by a random value.
func normalizeUnifiedUUID(client *model.Client) error {
	value := strings.TrimSpace(client.UUID)
	if value == "" {
		return nil
	}
	normalized, err := util.NormalizeUUID(value)
	if err != nil {
		return common.NewErrorf("uuid: %v", err)
	}
	client.UUID = normalized
	return nil
}

// fillMissingUnifiedCredential gives a new client the generated UUID wherever
// a shared credential is absent. It never overwrites a value supplied by the
// caller, and it is not used for edits: once a client exists, each protocol's
// field is independently authoritative.
func fillMissingUnifiedCredential(client *model.Client) error {
	if client.UUID == "" {
		return nil
	}
	configs := map[string]map[string]interface{}{}
	if len(client.Config) > 0 {
		if err := json.Unmarshal(client.Config, &configs); err != nil {
			return common.NewError("cannot read the client config: ", err)
		}
	}
	for _, protocol := range util.SharedCredentialProtocols {
		fields := configs[protocol]
		if fields == nil {
			fields = map[string]interface{}{}
			configs[protocol] = fields
		}
		field := util.SharedCredentialField(protocol)
		if value, ok := fields[field]; ok && strings.TrimSpace(fmt.Sprint(value)) != "" {
			continue
		}
		fields[field] = client.UUID
	}
	encoded, err := json.Marshal(configs)
	if err != nil {
		return err
	}
	client.Config = encoded
	return nil
}
