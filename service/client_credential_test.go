package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util"
)

func credentialConfig() map[string]map[string]any {
	return map[string]map[string]any{
		"mixed":         {"username": "old", "password": "mixed-pass"},
		"socks":         {"username": "old", "password": "mixed-pass"},
		"http":          {"username": "old", "password": "mixed-pass"},
		"shadowsocks":   {"name": "old", "password": "ss-old"},
		"shadowsocks16": {"name": "old", "password": "ss16-old"},
		"shadowtls":     {"name": "old", "password": "shadowtls-old"},
		"vmess":         {"name": "old", "uuid": "vmess-old", "alterId": 0},
		"vless":         {"name": "old", "uuid": "vless-old", "flow": "xtls-rprx-vision"},
		"anytls":        {"name": "old", "password": "anytls-old"},
		"trojan":        {"name": "old", "password": "trojan-old"},
		"naive":         {"username": "old", "password": "naive-pass"},
		"hysteria":      {"name": "old", "auth_str": "hysteria-old"},
		"snell":         {"name": "old", "userkey": "snell-old"},
		"tuic":          {"name": "old", "uuid": "tuic-uuid", "password": "tuic-pass"},
		"hysteria2":     {"name": "old", "password": "hy2-pass"},
	}
}

func configJSON(t *testing.T, config map[string]map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func readConfig(t *testing.T, raw json.RawMessage) map[string]map[string]any {
	t.Helper()
	var config map[string]map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func newClientPayload(name string, config map[string]map[string]any) json.RawMessage {
	payload := map[string]any{
		"enable": true, "name": name, "config": config, "inbounds": []uint{}, "links": []any{},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func assertSharedCredential(t *testing.T, config map[string]map[string]any, uuid string) {
	t.Helper()
	for _, protocol := range util.SharedCredentialProtocols {
		field := util.SharedCredentialField(protocol)
		if config[protocol][field] != uuid {
			t.Errorf("%s.%s = %v, want %s", protocol, field, config[protocol][field], uuid)
		}
	}
}

func TestNewClientGetsUUIDButKeepsSuppliedCredentials(t *testing.T) {
	db := clientTestDB(t)
	config := credentialConfig()
	raw := newClientPayload("unified-new", config)
	if _, err := (&ClientService{}).Save(db, "new", raw, ""); err != nil {
		t.Fatalf("save: %v", err)
	}
	var got model.Client
	if err := db.Where("name = ?", "unified-new").First(&got).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := util.NormalizeUUID(got.UUID); err != nil {
		t.Fatalf("uuid = %q: %v", got.UUID, err)
	}
	stored := readConfig(t, got.Config)
	if stored["vmess"]["uuid"] != "vmess-old" || stored["vless"]["uuid"] != "vless-old" {
		t.Errorf("supplied credentials were overwritten: %+v", stored)
	}
	if stored["vless"]["flow"] != "xtls-rprx-vision" {
		t.Errorf("flow changed: %v", stored["vless"]["flow"])
	}
	if stored["tuic"]["uuid"] == got.UUID || stored["tuic"]["password"] != "tuic-pass" {
		t.Errorf("tuic credential changed: %+v", stored["tuic"])
	}
	if stored["mixed"]["password"] != "mixed-pass" || stored["hysteria2"]["password"] != "hy2-pass" {
		t.Errorf("non-shared credential changed")
	}
}

func TestEditLegacyClientWithoutUUIDKeepsCredentials(t *testing.T) {
	db := clientTestDB(t)
	config := credentialConfig()
	c := createClient(t, db, &model.Client{Name: "legacy-keep", Enable: true, Config: configJSON(t, config)})
	payload, _ := json.Marshal(map[string]any{
		"id": c.Id, "name": c.Name, "config": config, "inbounds": []uint{}, "links": []any{}, "desc": "edited",
	})
	if _, err := (&ClientService{}).Save(db, "edit", payload, ""); err != nil {
		t.Fatal(err)
	}
	got := reload(t, db, c.Id)
	if got.UUID != "" {
		t.Fatalf("legacy client was unified without asking: %q", got.UUID)
	}
	if readConfig(t, got.Config)["vmess"]["uuid"] != "vmess-old" {
		t.Fatalf("legacy credential changed")
	}
}

func TestEditWithExplicitUUIDKeepsIndividualCredentials(t *testing.T) {
	db := clientTestDB(t)
	config := credentialConfig()
	c := createClient(t, db, &model.Client{Name: "legacy-unify", Enable: true, Config: configJSON(t, config)})
	uuid := "11111111-1111-4111-8111-111111111111"
	payload, _ := json.Marshal(map[string]any{
		"id": c.Id, "name": c.Name, "uuid": uuid, "config": config, "inbounds": []uint{}, "links": []any{},
	})
	if _, err := (&ClientService{}).Save(db, "edit", payload, ""); err != nil {
		t.Fatal(err)
	}
	got := reload(t, db, c.Id)
	if got.UUID != uuid {
		t.Fatalf("uuid = %q", got.UUID)
	}
	stored := readConfig(t, got.Config)
	if stored["vmess"]["uuid"] != "vmess-old" || stored["vless"]["uuid"] != "vless-old" {
		t.Errorf("individual credentials were overwritten: %+v", stored)
	}
	if stored["vless"]["flow"] != "xtls-rprx-vision" {
		t.Errorf("flow changed: %v", stored["vless"]["flow"])
	}
	if stored["tuic"]["uuid"] != "tuic-uuid" || stored["mixed"]["password"] != "mixed-pass" {
		t.Errorf("other protocols were overwritten")
	}
}

func TestEditUnifiedClientKeepsIndividualCredentials(t *testing.T) {
	db := clientTestDB(t)
	config := credentialConfig()
	uuid := "11111111-1111-4111-8111-111111111111"
	c := createClient(t, db, &model.Client{Name: "unified-keep", Enable: true, UUID: uuid, Config: configJSON(t, config)})
	// A legacy caller sends a config without the uuid field and with stale values.
	payload, _ := json.Marshal(map[string]any{
		"id": c.Id, "name": c.Name, "config": config, "inbounds": []uint{}, "links": []any{},
	})
	if _, err := (&ClientService{}).Save(db, "edit", payload, ""); err != nil {
		t.Fatal(err)
	}
	got := reload(t, db, c.Id)
	if got.UUID != uuid {
		t.Fatalf("uuid changed to %q", got.UUID)
	}
	stored := readConfig(t, got.Config)
	if stored["vmess"]["uuid"] != "vmess-old" || stored["vless"]["uuid"] != "vless-old" {
		t.Fatalf("individual credentials were overwritten: %+v", stored)
	}
}

func TestNewClientFillsMissingCredentialsFromUUID(t *testing.T) {
	db := clientTestDB(t)
	raw := newClientPayload("missing-creds", map[string]map[string]any{
		"mixed": {"username": "old", "password": "mixed-pass"},
	})
	if _, err := (&ClientService{}).Save(db, "new", raw, ""); err != nil {
		t.Fatal(err)
	}
	var got model.Client
	if err := db.Where("name = ?", "missing-creds").First(&got).Error; err != nil {
		t.Fatal(err)
	}
	assertSharedCredential(t, readConfig(t, got.Config), got.UUID)
}

func TestInvalidUUIDIsRejected(t *testing.T) {
	db := clientTestDB(t)
	config := credentialConfig()
	payload, _ := json.Marshal(map[string]any{
		"enable": true, "name": "bad-uuid", "uuid": "not-a-uuid", "config": config, "inbounds": []uint{}, "links": []any{},
	})
	if _, err := (&ClientService{}).Save(db, "new", payload, ""); err == nil {
		t.Fatal("invalid uuid was accepted")
	}
	var count int64
	db.Model(&model.Client{}).Where("name = ?", "bad-uuid").Count(&count)
	if count != 0 {
		t.Fatal("invalid client was persisted")
	}
}

func TestBulkNewClientsGetIndependentUUIDs(t *testing.T) {
	db := clientTestDB(t)
	var clients []*model.Client
	for _, name := range []string{"bulk-uuid-a", "bulk-uuid-b"} {
		clients = append(clients, &model.Client{
			Enable: true, Name: name, Config: configJSON(t, credentialConfig()), Inbounds: json.RawMessage("[]"), Links: json.RawMessage("[]"),
		})
	}
	payload, _ := json.Marshal(clients)
	if _, err := (&ClientService{}).Save(db, "addbulk", payload, ""); err != nil {
		t.Fatal(err)
	}
	var rows []model.Client
	db.Where("name LIKE ?", "bulk-uuid-%").Find(&rows)
	if len(rows) != 2 || rows[0].UUID == "" || rows[0].UUID == rows[1].UUID {
		t.Fatalf("bulk uuids = %+v", rows)
	}
	for _, row := range rows {
		stored := readConfig(t, row.Config)
		if stored["vmess"]["uuid"] != "vmess-old" {
			t.Fatalf("%s supplied credential changed: %v", row.Name, stored["vmess"]["uuid"])
		}
	}
}

func TestRuntimeUsersDeriveShadowsocksKeysPerMethod(t *testing.T) {
	db := clientTestDB(t)
	uuid := "11111111-1111-4111-8111-111111111111"
	config := credentialConfig()
	util.ApplyUnifiedCredential(config, uuid)
	c := createClient(t, db, &model.Client{
		Name: "ss-methods", Enable: true, UUID: uuid, Config: configJSON(t, config),
		Inbounds: json.RawMessage("[1,2,3]"),
	})
	_ = c
	svc := &InboundService{}
	for _, method := range []string{"aes-256-gcm", "2022-blake3-aes-128-gcm", "2022-blake3-aes-256-gcm"} {
		inbound := map[string]interface{}{"method": method}
		users, err := svc.fetchUsers(db, "shadowsocks", "1 IN (SELECT json_each.value FROM json_each(CAST(clients.inbounds AS TEXT)))", nil, inbound)
		if err != nil {
			t.Fatal(err)
		}
		if len(users) != 1 {
			t.Fatalf("%s: users = %d", method, len(users))
		}
		var user map[string]interface{}
		if err := json.Unmarshal(users[0], &user); err != nil {
			t.Fatal(err)
		}
		want, err := util.ShadowsocksUserPassword(uuid, method)
		if err != nil {
			t.Fatal(err)
		}
		if user["password"] != want {
			t.Fatalf("%s password = %v, want %s", method, user["password"], want)
		}
		if method == "aes-256-gcm" && want != uuid {
			t.Fatalf("plain method did not use UUID text")
		}
	}
}

func TestRuntimeUsersUseIndividualCredentials(t *testing.T) {
	db := clientTestDB(t)
	uuid := "11111111-1111-4111-8111-111111111111"
	config := credentialConfig()
	createClient(t, db, &model.Client{
		Name: "all-protocols", Enable: true, UUID: uuid, Config: configJSON(t, config),
		Inbounds: json.RawMessage("[1]"),
	})
	svc := &InboundService{}
	condition := "1 IN (SELECT json_each.value FROM json_each(CAST(clients.inbounds AS TEXT)))"
	for _, tc := range []struct {
		inboundType string
		field       string
		inbound     map[string]interface{}
	}{
		{"vmess", "uuid", nil},
		{"vless", "uuid", map[string]interface{}{"tls": map[string]interface{}{}}},
		{"shadowtls", "password", map[string]interface{}{"version": float64(3)}},
		{"anytls", "password", nil},
		{"trojan", "password", nil},
		{"hysteria", "auth_str", nil},
	} {
		users, err := svc.fetchUsers(db, tc.inboundType, condition, nil, tc.inbound)
		if err != nil {
			t.Fatalf("%s: %v", tc.inboundType, err)
		}
		var user map[string]interface{}
		if err := json.Unmarshal(users[0], &user); err != nil {
			t.Fatal(err)
		}
		if user[tc.field] == uuid {
			t.Errorf("%s.%s still uses the top-level uuid instead of the individual config", tc.inboundType, tc.field)
		}
	}
}

func TestRuntimeUsersKeepLegacyCredentialWithoutUUID(t *testing.T) {
	db := clientTestDB(t)
	config := credentialConfig()
	createClient(t, db, &model.Client{
		Name: "legacy-runtime", Enable: true, Config: configJSON(t, config), Inbounds: json.RawMessage("[1]"),
	})
	users, err := (&InboundService{}).fetchUsers(db, "vmess", "1 IN (SELECT json_each.value FROM json_each(CAST(clients.inbounds AS TEXT)))", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var user map[string]interface{}
	if err := json.Unmarshal(users[0], &user); err != nil {
		t.Fatal(err)
	}
	if user["uuid"] != "vmess-old" {
		t.Fatalf("legacy uuid = %v", user["uuid"])
	}
}

func TestRenameClientKeepsUUID(t *testing.T) {
	db := clientTestDB(t)
	uuid := "33333333-3333-4333-8333-333333333333"
	config := credentialConfig()
	util.ApplyUnifiedCredential(config, uuid)
	c := createClient(t, db, &model.Client{Name: "rename-old", Enable: true, UUID: uuid, Config: configJSON(t, config)})
	payload, _ := json.Marshal(map[string]any{
		"id": c.Id, "name": "rename-new", "config": config, "inbounds": []uint{}, "links": []any{},
	})
	if _, err := (&ClientService{}).Save(db, "edit", payload, ""); err != nil {
		t.Fatal(err)
	}
	got := reload(t, db, c.Id)
	if got.UUID != uuid {
		t.Fatalf("rename rotated uuid to %q", got.UUID)
	}
	if got.Name != "rename-new" {
		t.Fatalf("name = %q", got.Name)
	}
	assertSharedCredential(t, readConfig(t, got.Config), uuid)
}

func TestRuntimeUsersKeepCustomShadowsocks2022Key(t *testing.T) {
	db := clientTestDB(t)
	custom := "MDEyMzQ1Njc4OWFiY2RlZg==" // 16 bytes, Base64
	config := credentialConfig()
	config["shadowsocks16"]["password"] = custom
	createClient(t, db, &model.Client{
		Name: "ss-custom-key", Enable: true, Config: configJSON(t, config), Inbounds: json.RawMessage("[1]"),
	})
	users, err := (&InboundService{}).fetchUsers(db, "shadowsocks", "1 IN (SELECT json_each.value FROM json_each(CAST(clients.inbounds AS TEXT)))", nil, map[string]interface{}{"method": "2022-blake3-aes-128-gcm"})
	if err != nil {
		t.Fatal(err)
	}
	var user map[string]interface{}
	if err := json.Unmarshal(users[0], &user); err != nil {
		t.Fatal(err)
	}
	if user["password"] != custom {
		t.Fatalf("custom key changed to %v", user["password"])
	}
}
