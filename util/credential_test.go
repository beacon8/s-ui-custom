package util

import (
	"encoding/base64"
	"testing"
)

func TestNormalizeUUID(t *testing.T) {
	got, err := NormalizeUUID(" 11111111-1111-4111-8111-111111111111 ")
	if err != nil {
		t.Fatal(err)
	}
	if got != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("normalize = %q", got)
	}
	for _, bad := range []string{"", "not-a-uuid", "11111111-1111-4111-8111-11111111111", "11111111_1111_4111_8111_111111111111", "11111111-1111-4111-8111-gggggggggggg"} {
		if _, err := NormalizeUUID(bad); err == nil {
			t.Fatalf("accepted invalid uuid %q", bad)
		}
	}
	first := NewUUID()
	second := NewUUID()
	if first == second {
		t.Fatal("NewUUID repeated")
	}
	if _, err := NormalizeUUID(first); err != nil {
		t.Fatal(err)
	}
}

func TestApplyUnifiedCredentialKeepsOtherFields(t *testing.T) {
	configs := map[string]map[string]interface{}{
		"vless":         {"name": "alice", "uuid": "old", "flow": "xtls-rprx-vision"},
		"vmess":         {"name": "alice", "uuid": "old", "alterId": 0},
		"trojan":        {"name": "alice", "password": "old"},
		"hysteria":      {"name": "alice", "auth_str": "old"},
		"tuic":          {"name": "alice", "uuid": "tuic-uuid", "password": "tuic-pass"},
		"mixed":         {"username": "alice", "password": "mixed-pass"},
		"hysteria2":     {"name": "alice", "password": "hy2-pass"},
		"shadowsocks":   {"name": "alice", "password": "old"},
		"shadowsocks16": {"name": "alice", "password": "old"},
	}
	uuid := "11111111-1111-4111-8111-111111111111"
	ApplyUnifiedCredential(configs, uuid)
	for _, protocol := range SharedCredentialProtocols {
		field := SharedCredentialField(protocol)
		if configs[protocol][field] != uuid {
			t.Fatalf("%s.%s = %v, want uuid", protocol, field, configs[protocol][field])
		}
	}
	if configs["vless"]["flow"] != "xtls-rprx-vision" {
		t.Fatal("vless flow was overwritten")
	}
	if configs["tuic"]["uuid"] != "tuic-uuid" || configs["tuic"]["password"] != "tuic-pass" {
		t.Fatal("tuic credential was overwritten")
	}
	if configs["mixed"]["password"] != "mixed-pass" || configs["hysteria2"]["password"] != "hy2-pass" {
		t.Fatal("non-shared credential was overwritten")
	}
}

func TestShadowsocksUserPassword(t *testing.T) {
	uuid := "11111111-1111-4111-8111-111111111111"
	plain, err := ShadowsocksUserPassword(uuid, "aes-256-gcm")
	if err != nil || plain != uuid {
		t.Fatalf("plain password = %q, %v", plain, err)
	}
	key16, err := ShadowsocksUserPassword(uuid, "2022-blake3-aes-128-gcm")
	if err != nil {
		t.Fatal(err)
	}
	raw16, err := base64.StdEncoding.DecodeString(key16)
	if err != nil || len(raw16) != 16 {
		t.Fatalf("16-byte key = %q (%d), %v", key16, len(raw16), err)
	}
	key16b, _ := ShadowsocksUserPassword(uuid, "2022-blake3-aes-128-gcm")
	if key16b != key16 {
		t.Fatal("16-byte derivation is not deterministic")
	}
	key32, err := ShadowsocksUserPassword(uuid, "2022-blake3-aes-256-gcm")
	if err != nil {
		t.Fatal(err)
	}
	raw32, err := base64.StdEncoding.DecodeString(key32)
	if err != nil || len(raw32) != 32 {
		t.Fatalf("32-byte key = %q (%d), %v", key32, len(raw32), err)
	}
	if key16 == key32 {
		t.Fatal("16- and 32-byte derivations must differ")
	}
	// Fixed vectors lock the deterministic rule used by save, links, JSON and
	// Clash subscriptions.
	if key16 != "KBJd4cV4jLjEny+GPLkkDA==" || key32 != "dyFkDkHjlf1aKruTHyK0oy7Ws2smK9DW1ve3vbKMRwk=" {
		t.Fatalf("unexpected vectors: %q / %q", key16, key32)
	}
	if _, err := ShadowsocksUserPassword("bad", "2022-blake3-aes-128-gcm"); err == nil {
		t.Fatal("invalid uuid must be rejected")
	}
}
