package usageorigin

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"

	"github.com/alireza0/s-ui/util"
	"github.com/gofrs/uuid/v5"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing/common/auth"
)

// Handles covers the user tables outside the existing VLESS and proxy paths.
func Handles(inboundType string) bool {
	switch inboundType {
	case "shadowsocks", "vmess", "trojan", "naive", "hysteria", "shadowtls", "tuic", "hysteria2", "anytls", "snell":
		return true
	default:
		return false
	}
}

// Bind validates the artifact against the JSON supplied to the core and the
// corresponding decoded options. A mismatch invalidates the entire artifact.
func (r Rendered) Bind(config []byte, inbound option.Inbound) Config {
	if r.inboundID == 0 || !Handles(inbound.Type) {
		return Config{}
	}
	digest, ok := configDigest(config)
	if !ok || digest != r.digest {
		return Config{}
	}
	keys, ok := credentialKeys(inbound.Options)
	if !ok || len(keys) != len(r.ids) {
		return Config{}
	}
	var structure map[string]json.RawMessage
	if json.Unmarshal(config, &structure) != nil || structure == nil {
		return Config{}
	}
	delete(structure, "users")
	encoded, err := json.Marshal(structure)
	if err != nil {
		return Config{}
	}
	return Config{
		Rows:      bindRows(keys, r.ids, Panel),
		inboundID: r.inboundID,
		structure: sha256.Sum256(encoded),
	}
}

// BindStatic marks rows only for the explicitly static core start path.
func BindStatic(inbound option.Inbound) Config {
	if !Handles(inbound.Type) {
		return Config{}
	}
	keys, ok := credentialKeys(inbound.Options)
	if !ok {
		return Config{}
	}
	return Config{Rows: bindRows(keys, nil, Static)}
}

// credential identifies the effective authentication key for collision checks.
// It exists only while building the metadata and is never part of Rows.
type credential struct {
	key      string
	username string // Naive authenticates both fields.
	valid    bool
}

func bindRows(keys []credential, ids []uint64, state State) Rows {
	if len(keys) == 0 {
		return Rows{empty: true}
	}
	rows := make([]row, len(keys))
	seen := make(map[credential]int, len(keys))
	for i, key := range keys {
		var id uint64
		if state == Panel {
			id = ids[i]
		}
		valid := key.valid
		// Include rows with missing proof in collision checks. Such a row
		// could still shadow a row with a positive panel ID.
		key.valid = false
		if first, exists := seen[key]; exists {
			rows[first] = row{}
			continue
		}
		seen[key] = i
		if valid && (state == Static || id != 0) {
			rows[i] = row{state: state, id: id}
		}
	}
	return Rows{entries: rows}
}

func password(value string) credential {
	return credential{key: value, valid: value != ""}
}

func credentials[T any](users []T, key func(T) credential) []credential {
	keys := make([]credential, len(users))
	for i, user := range users {
		keys[i] = key(user)
	}
	return keys
}

func credentialKeys(options any) ([]credential, bool) {
	switch o := options.(type) {
	case *option.ShadowsocksInboundOptions:
		if o.Managed || len(o.Destinations) != 0 {
			return nil, true
		}
		return credentials(o.Users, func(u option.ShadowsocksUser) credential {
			if !util.IsShadowsocks2022(o.Method) {
				return password(u.Password)
			}
			size := util.Shadowsocks2022KeyLength(o.Method)
			key, err := base64.StdEncoding.DecodeString(u.Password)
			if err != nil || len(key) < size {
				return credential{}
			}
			if len(key) > size {
				key = shadowaead_2022.Key(key, size)
			}
			return password(string(key))
		}), true
	case *option.VMessInboundOptions:
		return credentials(o.Users, func(u option.VMessUser) credential {
			id, err := uuid.FromString(u.UUID)
			if err != nil {
				id = uuid.NewV5(uuid.Nil, u.UUID)
			}
			return credential{key: string(id[:]), valid: u.UUID != ""}
		}), true
	case *option.TrojanInboundOptions:
		return credentials(o.Users, func(u option.TrojanUser) credential { return password(u.Password) }), true
	case *option.NaiveInboundOptions:
		return credentials(o.Users, func(u auth.User) credential {
			return credential{key: u.Password, username: u.Username, valid: u.Username != "" && u.Password != ""}
		}), true
	case *option.HysteriaInboundOptions:
		return credentials(o.Users, func(u option.HysteriaUser) credential {
			if u.AuthString != "" {
				return password(u.AuthString)
			}
			return password(string(u.Auth))
		}), true
	case *option.ShadowTLSInboundOptions:
		if o.Version < 3 {
			return nil, true
		}
		return credentials(o.Users, func(u option.ShadowTLSUser) credential { return password(u.Password) }), true
	case *option.TUICInboundOptions:
		return credentials(o.Users, func(u option.TUICUser) credential {
			id, err := uuid.FromString(u.UUID)
			return credential{key: string(id[:]), valid: err == nil && u.Password != ""}
		}), true
	case *option.Hysteria2InboundOptions:
		return credentials(o.Users, func(u option.Hysteria2User) credential { return password(u.Password) }), true
	case *option.AnyTLSInboundOptions:
		return credentials(o.Users, func(u option.AnyTLSUser) credential { return password(u.Password) }), true
	case *option.SnellInboundOptions:
		return credentials(o.Users, func(u option.SnellUser) credential { return password(u.UserKey) }), true
	default:
		return nil, false
	}
}
