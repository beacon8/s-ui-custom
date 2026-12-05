package util

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
)

// SharedCredentialProtocols are the client config keys that authenticate with
// one common UUID. hysteria2 and tuic are deliberately not in this list.
var SharedCredentialProtocols = []string{
	"shadowsocks", "shadowsocks16", "shadowtls", "vmess", "vless", "anytls", "trojan", "hysteria",
}

// SharedCredentialField returns the config field that carries the shared
// credential for one protocol.
func SharedCredentialField(protocol string) string {
	switch protocol {
	case "vmess", "vless":
		return "uuid"
	case "hysteria":
		return "auth_str"
	default:
		return "password"
	}
}

// NewUUID returns an RFC 4122 version 4 UUID in canonical lower-case form.
func NewUUID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	buf[6] = (buf[6] & 0x0f) | 0x40
	buf[8] = (buf[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buf[0:4], buf[4:6], buf[6:8], buf[8:10], buf[10:16])
}

// NormalizeUUID accepts the canonical hyphenated UUID form in either case and
// returns it lower-case. Any other shape is rejected; callers must not replace
// an invalid operator input with a random value.
func NormalizeUUID(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if len(normalized) != 36 {
		return "", fmt.Errorf("uuid must use the 8-4-4-4-12 hyphenated format")
	}
	for i, ch := range normalized {
		switch i {
		case 8, 13, 18, 23:
			if ch != '-' {
				return "", fmt.Errorf("uuid must use the 8-4-4-4-12 hyphenated format")
			}
		default:
			if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
				return "", fmt.Errorf("uuid must contain only hexadecimal digits and hyphens")
			}
		}
	}
	return normalized, nil
}

func uuidBytes(value string) ([]byte, error) {
	normalized, err := NormalizeUUID(value)
	if err != nil {
		return nil, err
	}
	return hex.DecodeString(strings.ReplaceAll(normalized, "-", ""))
}

// ApplyUnifiedCredential writes one UUID into the eight shared protocol
// configs. Names, VLESS Flow and every non-shared protocol are left untouched.
func ApplyUnifiedCredential(configs map[string]map[string]interface{}, uuid string) {
	for _, protocol := range SharedCredentialProtocols {
		fields := configs[protocol]
		if fields == nil {
			fields = map[string]interface{}{}
			configs[protocol] = fields
		}
		fields[SharedCredentialField(protocol)] = uuid
	}
}

// ApplyUnifiedCredentialAny is the map[string]interface{} form used by the
// subscription converters, which decode the config without a fixed value type.
func ApplyUnifiedCredentialAny(configs map[string]interface{}, uuid string) {
	for _, protocol := range SharedCredentialProtocols {
		fields, _ := configs[protocol].(map[string]interface{})
		if fields == nil {
			fields = map[string]interface{}{}
			configs[protocol] = fields
		}
		fields[SharedCredentialField(protocol)] = uuid
	}
}

// IsShadowsocks2022 reports whether method uses the 2022 user-key form.
func IsShadowsocks2022(method string) bool {
	return strings.HasPrefix(method, "2022-")
}

// Shadowsocks2022KeyLength is the user-key length required by a 2022 method.
func Shadowsocks2022KeyLength(method string) int {
	if method == "2022-blake3-aes-128-gcm" {
		return 16
	}
	return 32
}

// ShadowsocksUserPassword returns the password the running core and the share
// links need for this inbound method. Plain methods use the UUID text as-is;
// 2022 methods derive a deterministic key of the method's required length.
func ShadowsocksUserPassword(uuid, method string) (string, error) {
	if !IsShadowsocks2022(method) {
		return uuid, nil
	}
	secret, err := uuidBytes(uuid)
	if err != nil {
		return "", err
	}
	length := Shadowsocks2022KeyLength(method)
	info := "s-ui:ss2022:user-key-16"
	if length == 32 {
		info = "s-ui:ss2022:user-key-32"
	}
	key, err := hkdf.Key(sha256.New, secret, []byte("s-ui:ss2022:user-key"), info, length)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// ShadowsocksUserPasswordForConfig keeps an explicitly configured password
// untouched. Only the UUID text that s-ui generates for a new client is
// expanded into the method's required 2022 key; a manually entered Base64 key
// therefore remains exactly what the operator saved.
func ShadowsocksUserPasswordForConfig(stored, method string) (string, error) {
	if !IsShadowsocks2022(method) {
		return stored, nil
	}
	if _, err := NormalizeUUID(stored); err != nil {
		return stored, nil
	}
	return ShadowsocksUserPassword(stored, method)
}
