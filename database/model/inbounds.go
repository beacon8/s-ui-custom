package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

type Inbound struct {
	Id     uint   `json:"id" form:"id" gorm:"primaryKey;autoIncrement"`
	Type   string `json:"type" form:"type"`
	Tag    string `json:"tag" form:"tag" gorm:"unique"`
	Enable bool   `json:"enable" form:"enable" gorm:"default:true"`

	// Foreign key to tls table
	TlsId uint `json:"tls_id" form:"tls_id"`
	Tls   *Tls `json:"tls" form:"tls" gorm:"foreignKey:TlsId;references:Id"`

	Addrs   json.RawMessage `json:"addrs" form:"addrs"`
	OutJson json.RawMessage `json:"out_json" form:"out_json"`
	Options json.RawMessage `json:"-" form:"-"`

	// ProxyProtocol is panel-side policy: it never reaches the sing-box
	// config, because sing-box rejects unknown inbound fields. A nil value
	// means the inbound does not accept a PROXY header.
	ProxyProtocol json.RawMessage `json:"proxyProtocol,omitempty" form:"proxyProtocol"`
}

func (i *Inbound) UnmarshalJSON(data []byte) error {
	var err error
	var raw map[string]interface{}
	if err = json.Unmarshal(data, &raw); err != nil {
		return err
	}

	// Extract fixed fields and store the rest in Options
	if val, exists := raw["id"].(float64); exists {
		i.Id = uint(val)
	}
	delete(raw, "id")
	i.Type, _ = raw["type"].(string)
	delete(raw, "type")
	i.Tag, _ = raw["tag"].(string)
	delete(raw, "tag")
	// Absent means enabled, so callers that predate the switch keep working
	i.Enable = true
	if val, exists := raw["enable"].(bool); exists {
		i.Enable = val
	}
	delete(raw, "enable")

	// TlsId
	if val, exists := raw["tls_id"].(float64); exists {
		i.TlsId = uint(val)
	}
	delete(raw, "tls_id")
	delete(raw, "tls")
	delete(raw, "users")

	// Addrs
	i.Addrs, _ = json.MarshalIndent(raw["addrs"], "", "  ")
	delete(raw, "addrs")

	// OutJson
	i.OutJson, _ = json.MarshalIndent(raw["out_json"], "", "  ")
	delete(raw, "out_json")

	// ProxyProtocol is stored on its own column so MarshalJSON can leave it
	// out of the sing-box config.
	if val, exists := raw["proxyProtocol"]; exists && val != nil {
		i.ProxyProtocol, _ = json.MarshalIndent(val, "", "  ")
	}
	delete(raw, "proxyProtocol")

	// Remaining fields
	i.Options, err = json.MarshalIndent(raw, "", "  ")
	return err
}

// optionsForMarshal decodes each member once and keeps the stored type and tag
// authoritative. A missing Options value or top-level JSON null means no
// options. A present type or tag must be a string exactly matching the row,
// including when an older object contains duplicate keys. The returned options
// omit those two verified keys. Runtime output retains raw dynamic values;
// detail output retains the standard Go JSON value types.
func (i Inbound) optionsForMarshal(rawValues bool) (map[string]any, error) {
	if i.Options == nil {
		return nil, nil
	}
	invalid := func() error { return fmt.Errorf("inbound %d: invalid options object", i.Id) }
	decoder := json.NewDecoder(bytes.NewReader(i.Options))
	start, err := decoder.Token()
	if err != nil || (start != nil && start != json.Delim('{')) {
		return nil, invalid()
	}
	var options map[string]any
	if start != nil {
		options = make(map[string]any)
		for decoder.More() {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, invalid()
			}
			switch name {
			case "type", "tag":
				want := i.Type
				if name == "tag" {
					want = i.Tag
				}
				var value *string
				if err := decoder.Decode(&value); err != nil || value == nil || *value != want {
					return nil, fmt.Errorf("inbound %d: option %q must be a string matching the stored field", i.Id, name)
				}
			default:
				var value any
				if rawValues {
					var raw json.RawMessage
					if err := decoder.Decode(&raw); err != nil {
						return nil, invalid()
					}
					value = raw
				} else if err := decoder.Decode(&value); err != nil {
					return nil, invalid()
				}
				options[name] = value
			}
		}
		if close, err := decoder.Token(); err != nil || close != json.Delim('}') {
			return nil, invalid()
		}
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, invalid()
	}
	return options, nil
}

// MarshalJSON customizes marshalling
func (i Inbound) MarshalJSON() ([]byte, error) {
	// Combine fixed fields and dynamic fields into one map
	combined := make(map[string]interface{})
	combined["type"] = i.Type
	combined["tag"] = i.Tag
	if i.Tls != nil {
		combined["tls"] = i.Tls.Server
	}

	options, err := i.optionsForMarshal(true)
	if err != nil {
		return nil, err
	}
	for k, v := range options {
		combined[k] = v
	}

	return json.Marshal(combined)
}

func (i Inbound) MarshalFull() (*map[string]interface{}, error) {
	combined := make(map[string]interface{})
	combined["id"] = i.Id
	combined["type"] = i.Type
	combined["tag"] = i.Tag
	combined["enable"] = i.Enable
	combined["tls_id"] = i.TlsId
	combined["addrs"] = i.Addrs
	combined["out_json"] = i.OutJson
	if len(i.ProxyProtocol) > 0 {
		var proxyProtocol interface{}
		if err := json.Unmarshal(i.ProxyProtocol, &proxyProtocol); err == nil {
			combined["proxyProtocol"] = proxyProtocol
		}
	}

	options, err := i.optionsForMarshal(false)
	if err != nil {
		return nil, err
	}
	for k, value := range options {
		combined[k] = value
	}
	return &combined, nil
}
