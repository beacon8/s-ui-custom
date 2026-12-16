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
	configSectionDns   = "dns"
	configSectionRoute = "route"
)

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
	Section      string
	Version      string
	Value        json.RawMessage
	SavedValue   json.RawMessage
	SavedVersion string
}

func normalizeConfigSection(section string) (string, error) {
	section = strings.TrimSpace(section)
	switch section {
	case configSectionDns, configSectionRoute:
		return section, nil
	default:
		return "", configSectionErr("INVALID_SECTION", "section", "config section must be dns or route")
	}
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

func validateConfigSectionValue(value json.RawMessage) error {
	trimmed := bytes.TrimSpace(value)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return configSectionErr("INVALID_SECTION_VALUE", "value", "config section value must be a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return configSectionErr("INVALID_SECTION_VALUE", "value", "config section value must be a JSON object")
	}
	return nil
}

func (w *configSectionWrite) recordStoredConfig(stripped json.RawMessage) error {
	root, err := parseConfigRoot(stripped)
	if err != nil {
		return err
	}
	value := configSectionRaw(root, w.Section)
	w.SavedValue = value
	w.SavedVersion = configSectionVersion(value)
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
	value := configSectionRaw(root, sec)
	return &ConfigSectionResponse{
		Section: sec,
		Value:   value,
		Version: configSectionVersion(value),
	}, nil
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
	currentValue := configSectionRaw(root, write.Section)
	currentVersion := configSectionVersion(currentValue)
	if write.Version != currentVersion {
		return nil, configSectionErr("CONFIG_SECTION_CONFLICT", "version", "config section "+write.Section+" changed since it was loaded; reload the section and retry")
	}
	root[write.Section] = append(json.RawMessage(nil), write.Value...)
	merged, err := json.Marshal(root)
	if err != nil {
		return nil, err
	}
	return merged, nil
}

// SaveConfigSection validates and commits a single dns/route block through the
// shared ConfigService transaction entry, reusing the exclusive route lock,
// managed-rule stripping, binding validation, sanitized audit and core apply
// version/publish machinery. A stale or malformed request leaves no section
// write, audit row or core version change.
func (s *ConfigService) SaveConfigSection(section string, version string, value json.RawMessage, loginUser string, hostname string) (*ConfigSectionSaveResult, error) {
	sec, err := normalizeConfigSection(section)
	if err != nil {
		return nil, err
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return nil, configSectionErr("INVALID_VERSION", "version", "config section version is required")
	}
	if err := validateConfigSectionValue(value); err != nil {
		return nil, err
	}
	write := &configSectionWrite{
		Section: sec,
		Version: version,
		Value:   append(json.RawMessage(nil), value...),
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
