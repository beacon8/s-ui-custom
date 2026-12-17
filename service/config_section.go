package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/gorm"
)

const (
	configSectionDns       = "dns"
	configSectionRoute     = "route"
	configSectionBasics    = "basics"
	configSectionProviders = "certificate_providers"
)

// The basics section is a composite of the top-level keys Basics.vue edits.
// Omission in a save patch preserves the stored key; an explicit null deletes
// it. Unknown top-level config keys and other sections are never touched.
var configBasicsKeys = []string{"log", "ntp", "experimental", "http_clients"}

// ConfigSectionError carries a stable client-visible classification for the
// section endpoint without exposing storage details or unrelated config data.
type ConfigSectionError struct {
	Code    string `json:"code"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

func (e *ConfigSectionError) Error() string { return e.Message }

func configSectionErr(code, field, message string) *ConfigSectionError {
	return &ConfigSectionError{Code: code, Field: field, Message: message}
}

type ConfigSectionResponse struct {
	Section string          `json:"section"`
	Value   json.RawMessage `json:"value"`
	Version string          `json:"version"`
}

type ConfigSectionApply struct {
	State   string `json:"state"`
	Version string `json:"version,omitempty"`
}

type ConfigSectionSaveResult struct {
	ConfigSectionResponse
	Apply ConfigSectionApply `json:"apply"`
}

type configSectionWrite struct {
	Section                 string
	Version                 string
	Value                   json.RawMessage
	SavedValue              json.RawMessage
	SavedVersion            string
	RemovedBindingClientIDs []uint
}

// ConfigSectionSaveOptions carries route-section changes that are not part of
// the sing-box route JSON itself. RemovedBindingClientIDs are managed route
// rows the operator deleted or replaced with explicit rules in the same save.
type ConfigSectionSaveOptions struct {
	RemovedBindingClientIDs []uint
}

func normalizeConfigSection(section string) (string, error) {
	section = strings.TrimSpace(section)
	switch section {
	case configSectionDns, configSectionRoute, configSectionBasics, configSectionProviders:
		return section, nil
	default:
		return "", configSectionErr("INVALID_SECTION", "section", "config section must be dns or route (or basics or certificate_providers)")
	}
}

func isConfigBasicsKey(key string) bool {
	for _, item := range configBasicsKeys {
		if key == item {
			return true
		}
	}
	return false
}

func parseConfigRoot(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, configSectionErr("CONFIG_INVALID", "", "stored config must be a JSON object")
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil || root == nil {
		return nil, configSectionErr("CONFIG_INVALID", "", "stored config must be a JSON object")
	}
	return root, nil
}

func configSectionRaw(root map[string]json.RawMessage, section string) json.RawMessage {
	if section == configSectionBasics {
		value := make(map[string]json.RawMessage, len(configBasicsKeys))
		for _, key := range configBasicsKeys {
			if raw, ok := root[key]; ok && len(bytes.TrimSpace(raw)) > 0 {
				value[key] = append(json.RawMessage(nil), raw...)
			}
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return json.RawMessage("{}")
		}
		return encoded
	}
	if raw, ok := root[section]; ok && len(bytes.TrimSpace(raw)) > 0 {
		return append(json.RawMessage(nil), raw...)
	}
	return json.RawMessage("null")
}

// configSectionVersion hashes only the compact stored section value. Unrelated
// top-level sections never affect it, while any material change to this
// section (including key/value order) changes its version. Number literals are
// never decoded through float64.
func configSectionVersion(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		trimmed = []byte("null")
	}
	var canonical bytes.Buffer
	if err := json.Compact(&canonical, trimmed); err != nil {
		canonical.Reset()
		canonical.Write(trimmed)
	}
	sum := sha256.Sum256(canonical.Bytes())
	return hex.EncodeToString(sum[:])
}

func configSectionSnapshot(root map[string]json.RawMessage, section string) ConfigSectionResponse {
	if _, present := root[section]; section == configSectionProviders && !present {
		// Project the missing list as empty for editing. Hash an empty input,
		// which the stored JSON version path never hashes, for its baseline.
		missing := sha256.Sum256(nil)
		return ConfigSectionResponse{Section: section, Value: json.RawMessage("[]"), Version: hex.EncodeToString(missing[:])}
	}
	value := configSectionRaw(root, section)
	return ConfigSectionResponse{Section: section, Value: value, Version: configSectionVersion(value)}
}

func validateConfigSectionValue(section string, value json.RawMessage) error {
	trimmed := bytes.TrimSpace(value)
	switch section {
	case configSectionProviders:
		if len(trimmed) == 0 || trimmed[0] != '[' {
			return configSectionErr("INVALID_SECTION_VALUE", "value", "certificate_providers value must be a JSON array")
		}
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil || items == nil {
			return configSectionErr("INVALID_SECTION_VALUE", "value", "certificate_providers value must be a JSON array")
		}
		for _, item := range items {
			itemTrimmed := bytes.TrimSpace(item)
			if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' {
				return configSectionErr("INVALID_SECTION_VALUE", "value", "certificate_providers entries must be JSON objects")
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(itemTrimmed, &obj); err != nil || obj == nil {
				return configSectionErr("INVALID_SECTION_VALUE", "value", "certificate_providers entries must be JSON objects")
			}
		}
		return nil
	case configSectionBasics:
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return configSectionErr("INVALID_SECTION_VALUE", "value", "basics section value must be a JSON object")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return configSectionErr("INVALID_SECTION_VALUE", "value", "basics section value must be a JSON object")
		}
		for key, raw := range obj {
			if !isConfigBasicsKey(key) {
				return configSectionErr("INVALID_SECTION_VALUE", "value", "basics section only supports log, ntp, experimental and http_clients keys")
			}
			valueTrimmed := bytes.TrimSpace(raw)
			if bytes.Equal(valueTrimmed, []byte("null")) {
				continue
			}
			if key == "http_clients" {
				if len(valueTrimmed) == 0 || valueTrimmed[0] != '[' {
					return configSectionErr("INVALID_SECTION_VALUE", "value", "basics http_clients must be a JSON array")
				}
				var items []json.RawMessage
				if err := json.Unmarshal(valueTrimmed, &items); err != nil || items == nil {
					return configSectionErr("INVALID_SECTION_VALUE", "value", "basics http_clients must be a JSON array")
				}
				for _, item := range items {
					itemTrimmed := bytes.TrimSpace(item)
					if len(itemTrimmed) == 0 || itemTrimmed[0] != '{' {
						return configSectionErr("INVALID_SECTION_VALUE", "value", "basics http_clients entries must be JSON objects")
					}
					var itemObj map[string]json.RawMessage
					if err := json.Unmarshal(itemTrimmed, &itemObj); err != nil || itemObj == nil {
						return configSectionErr("INVALID_SECTION_VALUE", "value", "basics http_clients entries must be JSON objects")
					}
				}
				continue
			}
			if len(valueTrimmed) == 0 || valueTrimmed[0] != '{' {
				return configSectionErr("INVALID_SECTION_VALUE", "value", "basics "+key+" must be a JSON object")
			}
			var valueObj map[string]json.RawMessage
			if err := json.Unmarshal(valueTrimmed, &valueObj); err != nil || valueObj == nil {
				return configSectionErr("INVALID_SECTION_VALUE", "value", "basics "+key+" must be a JSON object")
			}
		}
		return nil
	default:
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return configSectionErr("INVALID_SECTION_VALUE", "value", "config section value must be a JSON object")
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return configSectionErr("INVALID_SECTION_VALUE", "value", "config section value must be a JSON object")
		}
		return nil
	}
}

func (w *configSectionWrite) recordStoredConfig(stripped json.RawMessage) error {
	root, err := parseConfigRoot(stripped)
	if err != nil {
		return err
	}
	snapshot := configSectionSnapshot(root, w.Section)
	w.SavedValue = snapshot.Value
	w.SavedVersion = snapshot.Version
	return nil
}

// GetConfigSection returns one stored section and the version that binds a
// later section-only write to this baseline. It never injects managed route
// rules or exposes the rest of the config.
func (s *ConfigService) GetConfigSection(section string) (*ConfigSectionResponse, error) {
	sec, err := normalizeConfigSection(section)
	if err != nil {
		return nil, err
	}
	db := database.GetDB()
	if db == nil {
		return nil, common.NewError("database is not initialized")
	}
	raw, err := readBaseConfigFromDB(db)
	if err != nil {
		return nil, err
	}
	root, err := parseConfigRoot([]byte(raw))
	if err != nil {
		return nil, err
	}
	snapshot := configSectionSnapshot(root, sec)
	return &snapshot, nil
}

// mergeConfigSectionTx reads the latest stored base config under the route
// exclusive lock, verifies only this section's baseline version and replaces
// only that top-level member. Other members stay as json.RawMessage so unknown
// keys and number literals are preserved exactly.
func mergeConfigSectionTx(tx *gorm.DB, write *configSectionWrite) (json.RawMessage, error) {
	currentRaw, err := readBaseConfigFromDB(tx)
	if err != nil {
		return nil, err
	}
	root, err := parseConfigRoot([]byte(currentRaw))
	if err != nil {
		return nil, err
	}
	if write.Version != configSectionSnapshot(root, write.Section).Version {
		return nil, configSectionErr("CONFIG_SECTION_CONFLICT", "version", "config section "+write.Section+" changed since it was loaded; reload the section and retry")
	}
	switch write.Section {
	case configSectionBasics:
		var patch map[string]json.RawMessage
		if err := json.Unmarshal(write.Value, &patch); err != nil || patch == nil {
			return nil, configSectionErr("INVALID_SECTION_VALUE", "value", "basics section value must be a JSON object")
		}
		for key, raw := range patch {
			if !isConfigBasicsKey(key) {
				return nil, configSectionErr("INVALID_SECTION_VALUE", "value", "basics section only supports log, ntp, experimental and http_clients keys")
			}
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				delete(root, key)
				continue
			}
			root[key] = append(json.RawMessage(nil), raw...)
		}
	case configSectionProviders:
		root[configSectionProviders] = append(json.RawMessage(nil), write.Value...)
	default:
		root[write.Section] = append(json.RawMessage(nil), write.Value...)
	}
	merged, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// SaveConfigSection validates and commits a single section (dns, route,
// basics owned top-level keys or certificate_providers array) through the
// shared ConfigService transaction entry, reusing the exclusive route lock,
// managed-rule stripping, binding validation, sanitized audit and core apply
// version/publish machinery. A stale or malformed request leaves no section
// write, audit row or core version change.
func (s *ConfigService) SaveConfigSection(section string, version string, value json.RawMessage, loginUser string, hostname string) (*ConfigSectionSaveResult, error) {
	return s.SaveConfigSectionWithOptions(section, version, value, ConfigSectionSaveOptions{}, loginUser, hostname)
}

func (s *ConfigService) SaveConfigSectionWithOptions(section string, version string, value json.RawMessage, opts ConfigSectionSaveOptions, loginUser string, hostname string) (*ConfigSectionSaveResult, error) {
	sec, err := normalizeConfigSection(section)
	if err != nil {
		return nil, err
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return nil, configSectionErr("INVALID_VERSION", "version", "config section version is required")
	}
	if err := validateConfigSectionValue(sec, value); err != nil {
		return nil, err
	}
	var removed []uint
	if len(opts.RemovedBindingClientIDs) > 0 {
		if sec != configSectionRoute {
			return nil, configSectionErr("INVALID_SECTION_VALUE", "removedBindingClientIds", "removedBindingClientIds is only supported for the route section")
		}
		seen := make(map[uint]bool, len(opts.RemovedBindingClientIDs))
		for _, id := range opts.RemovedBindingClientIDs {
			if id == 0 {
				return nil, configSectionErr("INVALID_SECTION_VALUE", "removedBindingClientIds", "removedBindingClientIds entries must be positive client ids")
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			removed = append(removed, id)
		}
	}
	write := &configSectionWrite{
		Section:                 sec,
		Version:                 version,
		Value:                   append(json.RawMessage(nil), value...),
		RemovedBindingClientIDs: removed,
	}
	applyOut := &ConfigSectionApply{}
	_, err = s.saveInternal("config", "section", write.Value, "", loginUser, hostname, write, applyOut)
	if err != nil {
		return nil, err
	}
	return &ConfigSectionSaveResult{
		ConfigSectionResponse: ConfigSectionResponse{
			Section: sec,
			Value:   write.SavedValue,
			Version: write.SavedVersion,
		},
		Apply: *applyOut,
	}, nil
}
