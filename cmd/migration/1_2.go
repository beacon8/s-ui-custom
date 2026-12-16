package migration

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type InboundData struct {
	Id      uint
	Tag     string
	Addrs   json.RawMessage
	OutJson json.RawMessage
}

func legacyInboundJSON(value any) (json.RawMessage, bool) {
	switch value := value.(type) {
	case []byte:
		return json.RawMessage(value), true
	case string:
		return json.RawMessage(value), true
	case nil:
		return json.RawMessage("null"), true
	default:
		return nil, false
	}
}

func readLegacyInboundFields(db *gorm.DB, tag string) (addrs, out json.RawMessage, err error) {
	rows, err := db.Raw("SELECT id, addrs, out_json FROM inbound_data WHERE tag = ?", tag).Rows()
	if err != nil {
		return nil, nil, errors.New("querying legacy inbound data failed")
	}
	defer rows.Close()
	if !rows.Next() {
		if rows.Err() != nil {
			return nil, nil, errors.New("reading legacy inbound data failed")
		}
		return json.RawMessage("[]"), json.RawMessage("{}"), nil
	}
	var id uint
	var rawAddrs, rawOut any
	if err := rows.Scan(&id, &rawAddrs, &rawOut); err != nil {
		return nil, nil, errors.New("scanning legacy inbound data failed")
	}
	if rows.Next() {
		return nil, nil, errors.New("multiple legacy inbound rows match")
	}
	if rows.Err() != nil {
		return nil, nil, errors.New("reading legacy inbound data failed")
	}
	addrs, addrsOK := legacyInboundJSON(rawAddrs)
	out, outOK := legacyInboundJSON(rawOut)
	if !addrsOK || !outOK {
		return nil, nil, errors.New("scanning legacy inbound data found an unsupported column type")
	}
	compactOut := bytes.TrimSpace(out)
	if !utf8.Valid(out) || !json.Valid(out) || (compactOut[0] != '{' && string(compactOut) != "null") {
		return nil, nil, errors.New("invalid legacy inbound output JSON")
	}
	return addrs, out, nil
}

func convertLegacyInboundAddrs(raw json.RawMessage) (json.RawMessage, error) {
	var addresses []map[string]json.RawMessage
	if !utf8.Valid(raw) || json.Unmarshal(raw, &addresses) != nil {
		return nil, errors.New("invalid legacy inbound addresses JSON")
	}
	changed := false
	for _, addr := range addresses {
		if addr == nil {
			return nil, errors.New("invalid legacy inbound addresses entry")
		}
		if value := string(addr["tls"]); value != "true" && value != "false" {
			continue
		}
		tls := map[string]json.RawMessage{"enabled": addr["tls"]}
		if insecure := addr["insecure"]; string(insecure) == "true" || string(insecure) == "false" {
			tls["insecure"] = insecure
			delete(addr, "insecure")
		}
		if name := addr["server_name"]; len(name) > 0 && name[0] == '"' {
			tls["server_name"] = name
			delete(addr, "server_name")
		}
		tlsJSON, err := json.Marshal(tls)
		if err != nil {
			return nil, errors.New("encoding legacy inbound address TLS failed")
		}
		addr["tls"] = tlsJSON
		changed = true
	}
	if !changed {
		return raw, nil
	}
	out, err := json.Marshal(addresses)
	if err != nil {
		return nil, errors.New("encoding legacy inbound addresses failed")
	}
	return out, nil
}

// Read the old associations once, before creating any TLS rows. Zero marks
// a tag claimed by distinct rows, while a missing key is a legitimate miss.
func readLegacyTLSBindings(db *gorm.DB) (map[string]uint, error) {
	rows, err := db.Raw(`SELECT id, tls."inbounds" FROM tls`).Rows()
	if err != nil {
		return nil, errors.New("querying legacy TLS associations failed")
	}
	defer rows.Close()
	bindings := make(map[string]uint)
	for rows.Next() {
		var id uint
		var stored any
		if err := rows.Scan(&id, &stored); err != nil {
			return nil, errors.New("reading legacy TLS associations failed")
		}
		raw, ok := legacyInboundJSON(stored)
		var tags []json.RawMessage
		if !ok || !utf8.Valid(raw) || json.Unmarshal(raw, &tags) != nil {
			return nil, errors.New("invalid legacy TLS associations")
		}
		for _, rawTag := range tags {
			tag, ok := decodeLegacyTLSTag(rawTag)
			if !ok || id == 0 {
				return nil, errors.New("invalid legacy TLS associations")
			}
			if owner, exists := bindings[tag]; exists && owner != id {
				bindings[tag] = 0
			} else {
				bindings[tag] = id
			}
		}
	}
	if rows.Err() != nil {
		return nil, errors.New("reading legacy TLS associations failed")
	}
	return bindings, nil
}

func decodeLegacyTLSTag(raw json.RawMessage) (string, bool) {
	var tag *string
	if json.Unmarshal(raw, &tag) != nil || tag == nil {
		return "", false
	}
	// encoding/json replaces unpaired UTF-16 surrogates with U+FFFD. Only
	// match that rune when it was present literally or explicitly escaped.
	const replacement = "\uFFFD"
	missing := strings.Count(*tag, replacement) - bytes.Count(raw, []byte(replacement))
	for i := 0; missing > 0 && i+1 < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i+5 <= len(raw) && bytes.EqualFold(raw[i:i+5], []byte("uFFFD")) {
			missing--
		}
	}
	return *tag, missing == 0
}

func moveJsonToDb(db *gorm.DB) error {
	binFolderPath := os.Getenv("SUI_BIN_FOLDER")
	if binFolderPath == "" {
		binFolderPath = "bin"
	}
	dir, err := filepath.Abs(filepath.Dir(os.Args[0]))
	if err != nil {
		return err
	}
	configPath := dir + "/" + binFolderPath + "/config.json"
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		// The next migration step drops inbound_data. Only skip its rebuild
		// when there is no legacy data to preserve.
		var exists bool
		if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM main.sqlite_master WHERE type = 'table' AND name = 'inbound_data' COLLATE NOCASE)`).Scan(&exists).Error; err != nil {
			return errors.New("checking for the legacy inbound table failed")
		}
		if exists {
			var hasData bool
			if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM main.inbound_data)`).Scan(&hasData).Error; err != nil {
				return errors.New("checking for legacy inbound data failed")
			}
			if hasData {
				return errors.New("legacy inbound data requires the matching config.json in the executable's bin directory (SUI_BIN_FOLDER). Restore it and retry the SQLite upgrade")
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	var oldConfig map[string]interface{}
	if err := json.Unmarshal(data, &oldConfig); err != nil {
		return errors.New("decoding legacy configuration failed")
	}

	oldInbounds, ok := oldConfig["inbounds"].([]interface{})
	if !ok {
		return errors.New("legacy inbound configuration must be an array")
	}
	// Keep interpolated configuration values out of GORM's SQL error logs.
	inboundDB := db.Session(&gorm.Session{Logger: logger.Discard})
	if err := inboundDB.Migrator().DropTable(&model.Inbound{}); err != nil {
		return errors.New("dropping legacy inbounds table failed")
	}
	if err := inboundDB.AutoMigrate(&model.Inbound{}); err != nil {
		return errors.New("rebuilding inbounds table failed")
	}
	var tlsBindings map[string]uint
	for index, inbound := range oldInbounds {
		inbObj, _ := inbound.(map[string]interface{})
		tag, _ := inbObj["tag"].(string)
		inboundType, _ := inbObj["type"].(string)
		if tag == "" || inboundType == "" {
			return fmt.Errorf("legacy inbound %d is missing its tag or type", index+1)
		}
		addrs, out, err := readLegacyInboundFields(inboundDB, tag)
		if err != nil {
			return fmt.Errorf("legacy inbound %d: %w", index+1, err)
		}
		addrs, err = convertLegacyInboundAddrs(addrs)
		if err != nil {
			return fmt.Errorf("legacy inbound %d: %w", index+1, err)
		}
		if tlsObj, ok := inbObj["tls"]; ok {
			if tlsBindings == nil {
				tlsBindings, err = readLegacyTLSBindings(inboundDB)
				if err != nil {
					return err
				}
			}
			tlsID, found := tlsBindings[tag]
			if found {
				if tlsID == 0 {
					return fmt.Errorf("multiple legacy TLS rows match inbound %d", index+1)
				}
				inbObj["tls_id"] = tlsID
			} else {
				tls_server, err := json.MarshalIndent(tlsObj, "", "  ")
				if err != nil {
					return fmt.Errorf("encoding TLS for legacy inbound %d failed", index+1)
				}
				if len(tls_server) > 5 {
					newTls := &model.Tls{
						Name:   tag,
						Server: tls_server,
						Client: json.RawMessage("{}"),
					}
					if err := inboundDB.Create(newTls).Error; err != nil {
						return fmt.Errorf("writing TLS for legacy inbound %d failed", index+1)
					}
					inbObj["tls_id"] = newTls.Id
				}
			}
		}

		// Attach the validated bytes after decoding the other inbound fields so
		// the model's generic JSON decoder cannot round extension numbers.
		delete(inbObj, "addrs")
		delete(inbObj, "out_json")
		// Delete deprecated fields
		delete(inbObj, "sniff")
		delete(inbObj, "sniff_override_destination")
		delete(inbObj, "sniff_timeout")
		delete(inbObj, "domain_strategy")
		inbJson, err := json.Marshal(inbObj)
		if err != nil {
			return fmt.Errorf("encoding legacy inbound %d failed", index+1)
		}

		var newInbound model.Inbound
		if err := newInbound.UnmarshalJSON(inbJson); err != nil {
			return fmt.Errorf("decoding reconstructed inbound %d failed", index+1)
		}
		newInbound.Addrs, newInbound.OutJson = addrs, out
		if err := inboundDB.Create(&newInbound).Error; err != nil {
			return fmt.Errorf("writing reconstructed inbound %d failed", index+1)
		}
	}
	delete(oldConfig, "inbounds")

	blockOutboundTags := []string{}
	dnsOutboundTags := []string{}

	oldOutbounds := oldConfig["outbounds"].([]interface{})
	db.Migrator().DropTable(&model.Outbound{}, &model.Endpoint{})
	db.AutoMigrate(&model.Outbound{}, &model.Endpoint{})
	for _, outbound := range oldOutbounds {
		outType, _ := outbound.(map[string]interface{})["type"].(string)
		outboundRaw, _ := json.MarshalIndent(outbound, "", "  ")
		if outType == "wireguard" { // Check if it is Entrypoint
			var newEntrypoint model.Endpoint
			err = newEntrypoint.UnmarshalJSON(outboundRaw)
			if err != nil {
				return err
			}
			err = db.Create(&newEntrypoint).Error
			if err != nil {
				return err
			}
		} else { // It is Outbound
			var newOutbound model.Outbound
			err = newOutbound.UnmarshalJSON(outboundRaw)
			if err != nil {
				return err
			}
			// Delete deprecated fields
			if newOutbound.Type == "direct" {
				var options map[string]interface{}
				json.Unmarshal(newOutbound.Options, &options)
				delete(options, "override_address")
				delete(options, "override_port")
				newOutbound.Options, _ = json.Marshal(options)
			}

			switch newOutbound.Type {
			case "dns":
				dnsOutboundTags = append(dnsOutboundTags, newOutbound.Tag)
			case "block":
				blockOutboundTags = append(blockOutboundTags, newOutbound.Tag)
			default:
				err = db.Create(&newOutbound).Error
				if err != nil {
					return err
				}
			}
		}
	}
	delete(oldConfig, "outbounds")

	// Check routing rules
	if routingRules, ok := oldConfig["route"].(map[string]interface{}); ok {
		if rules, hasRules := routingRules["rules"].([]interface{}); hasRules {
			hasDns := false
			for index, rule := range rules {
				ruleObj, _ := rule.(map[string]interface{})
				isBlock := false
				isDns := false
				outboundTag, _ := ruleObj["outbound"].(string)
				for _, tag := range blockOutboundTags {
					if tag == outboundTag {
						isBlock = true
						delete(ruleObj, "outbound")
						ruleObj["action"] = "reject"
						break
					}
				}
				for _, tag := range dnsOutboundTags {
					if tag == outboundTag {
						isDns = true
						hasDns = true
						delete(ruleObj, "outbound")
						ruleObj["action"] = "hijack-dns"
						break
					}
				}
				if !isBlock && !isDns {
					ruleObj["action"] = "route"
				}
				rules[index] = ruleObj
			}
			if hasDns {
				rules = append(rules, map[string]interface{}{"action": "sniff"})
			}
			routingRules["rules"] = rules
		}
		oldConfig["route"] = routingRules
	}

	// Remove v2rayapi and clashapi from experimental config
	experimental := oldConfig["experimental"].(map[string]interface{})
	delete(experimental, "v2ray_api")
	delete(experimental, "clash_api")
	oldConfig["experimental"] = experimental

	// Save the other configs
	var otherConfigs json.RawMessage
	otherConfigs, err = json.MarshalIndent(oldConfig, "", "  ")
	if err != nil {
		return err
	}

	return db.Save(&model.Setting{
		Key:   "config",
		Value: string(otherConfigs),
	}).Error
}

func migrateTls(db *gorm.DB) error {
	if !db.Migrator().HasColumn(&model.Tls{}, "inbounds") {
		return nil
	}
	err := db.Migrator().DropColumn(&model.Tls{}, "inbounds")
	if err != nil {
		return err
	}
	var tlsConfig []model.Tls
	err = db.Model(model.Tls{}).Scan(&tlsConfig).Error
	if err != nil {
		return err
	}

	if len(tlsConfig) == 0 {
		return nil
	}

	for index, tls := range tlsConfig {
		var tlsClient map[string]interface{}
		err = json.Unmarshal(tls.Client, &tlsClient)
		if err != nil {
			continue
		}
		for key := range tlsClient {
			switch key {
			case "insecure", "disable_sni", "utls", "ech", "reality":
				continue
			default:
				delete(tlsClient, key)
			}
		}
		tlsConfig[index].Client, _ = json.MarshalIndent(tlsClient, "", "  ")
	}

	return db.Save(&tlsConfig).Error
}

func dropInboundData(db *gorm.DB) error {
	if !db.Migrator().HasTable(&InboundData{}) {
		return nil
	}
	return db.Migrator().DropTable(&InboundData{})
}

func migrateClients(db *gorm.DB) error {
	var oldClients []model.Client
	err := db.Model(model.Client{}).Scan(&oldClients).Error
	if err != nil {
		return err
	}

	if len(oldClients) == 0 {
		return nil
	}

	for index, oldClient := range oldClients {
		var old_inbounds []string
		err = json.Unmarshal(oldClient.Inbounds, &old_inbounds)
		if err != nil {
			return err
		}
		var inbound_ids []uint
		err = db.Raw("SELECT id FROM inbounds WHERE tag in ?", old_inbounds).Find(&inbound_ids).Error
		if err != nil {
			return err
		}
		oldClients[index].Inbounds, _ = json.Marshal(inbound_ids)
	}
	return db.Save(oldClients).Error
}

func migrateChanges(db *gorm.DB) error {
	if !db.Migrator().HasColumn(&model.Changes{}, "index") {
		return nil
	}
	return db.Migrator().DropColumn(&model.Changes{}, "index")
}

func to1_2(db *gorm.DB) error {
	err := moveJsonToDb(db)
	if err != nil {
		return err
	}
	err = migrateTls(db)
	if err != nil {
		return err
	}
	err = dropInboundData(db)
	if err != nil {
		return err
	}
	err = migrateClients(db)
	if err != nil {
		return err
	}
	return migrateChanges(db)
}
