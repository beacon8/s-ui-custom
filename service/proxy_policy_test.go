package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestParseProxyProtocolOptions(t *testing.T) {
	options, mode, trusted, err := parseProxyProtocolOptions(json.RawMessage(`{
		"enabled": true,
		"mode": "auto",
		"trustedCidrs": ["10.0.0.0/8", " 2001:db8::/32 ", ""],
		"headerTimeout": 3
	}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if mode != core.ProxyProtocolModeAuto {
		t.Fatalf("mode = %q", mode)
	}
	if options.Enabled == nil || !*options.Enabled || options.HeaderTimeout != 3 {
		t.Fatalf("unexpected options: %+v", options)
	}
	if len(trusted) != 2 || trusted[0].String() != "10.0.0.0/8" || trusted[1].String() != "2001:db8::/32" {
		t.Fatalf("unexpected trusted prefixes: %v", trusted)
	}
}

func TestParseProxyProtocolOptionsLegacyModes(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		mode core.ProxyProtocolMode
	}{
		{"missing policy", ``, core.ProxyProtocolModeOff},
		{"explicit null", `null`, core.ProxyProtocolModeOff},
		{"empty object", `{}`, core.ProxyProtocolModeOff},
		{"legacy off", `{"enabled": false}`, core.ProxyProtocolModeOff},
		{"legacy strict", `{"enabled": true, "trustedCidrs": ["10.0.0.0/8"]}`, core.ProxyProtocolModeStrict},
		{"explicit strict", `{"mode": "strict", "trustedCidrs": ["10.0.0.0/8"]}`, core.ProxyProtocolModeStrict},
		{"explicit auto", `{"mode": "AUTO", "trustedCidrs": ["10.0.0.0/8"]}`, core.ProxyProtocolModeAuto},
		{"explicit off keeps cidrs", `{"mode": "off", "trustedCidrs": ["10.0.0.0/8"]}`, core.ProxyProtocolModeOff},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, mode, _, err := parseProxyProtocolOptions(json.RawMessage(testCase.raw))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if mode != testCase.mode {
				t.Fatalf("mode = %q, want %q", mode, testCase.mode)
			}
		})
	}
}

func TestParseProxyProtocolOptionsRejectsInvalidInput(t *testing.T) {
	cases := map[string]string{
		"legacy empty trusted list": `{"enabled": true, "trustedCidrs": []}`,
		"auto empty trusted list":   `{"mode": "auto", "trustedCidrs": []}`,
		"strict empty trusted list": `{"mode": "strict", "trustedCidrs": []}`,
		"invalid mode":              `{"mode": "sometimes", "trustedCidrs": ["10.0.0.0/8"]}`,
		"mode conflicts with off":   `{"enabled": false, "mode": "auto", "trustedCidrs": ["10.0.0.0/8"]}`,
		"mode conflicts with on":    `{"enabled": true, "mode": "off", "trustedCidrs": ["10.0.0.0/8"]}`,
		"invalid cidr":              `{"enabled": true, "trustedCidrs": ["not-a-cidr"]}`,
		"negative timeout":          `{"enabled": true, "trustedCidrs": ["10.0.0.0/8"], "headerTimeout": -1}`,
		"bad json":                  `[]`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := parseProxyProtocolOptions(json.RawMessage(raw)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestGetProxyProtocolPolicies(t *testing.T) {
	db := clientTestDB(t)
	inbounds := []model.Inbound{
		{
			Type: "socks", Tag: "auto-in", Enable: true,
			Options:       json.RawMessage(`{"listen_port": 1080}`),
			ProxyProtocol: json.RawMessage(`{"mode": "auto", "trustedCidrs": ["10.0.0.0/8"], "headerTimeout": 3}`),
		},
		{
			Type: "vless", Tag: "legacy-strict-in", Enable: true,
			Options:       json.RawMessage(`{"listen_port": 1081}`),
			ProxyProtocol: json.RawMessage(`{"enabled": true, "trustedCidrs": ["10.0.0.0/8"]}`),
		},
		{
			Type: "mixed", Tag: "legacy-off-in", Enable: true,
			Options:       json.RawMessage(`{"listen_port": 1082}`),
			ProxyProtocol: json.RawMessage(`{"enabled": false}`),
		},
		{
			Type: "vmess", Tag: "disabled-in", Enable: false,
			Options:       json.RawMessage(`{"listen_port": 1083}`),
			ProxyProtocol: json.RawMessage(`{"mode": "auto", "trustedCidrs": ["10.0.0.0/8"]}`),
		},
		{
			Type: "trojan", Tag: "invalid-in", Enable: true,
			Options:       json.RawMessage(`{"listen_port": 1084}`),
			ProxyProtocol: json.RawMessage(`{"mode": "auto", "trustedCidrs": ["bad"]}`),
		},
	}
	for i := range inbounds {
		if err := db.Create(&inbounds[i]).Error; err != nil {
			t.Fatalf("create inbound: %v", err)
		}
	}
	// GORM reads the column default back for a false bool, so disable it
	// explicitly the way InboundService.Save does.
	if err := db.Model(&model.Inbound{}).Where("tag = ?", "disabled-in").Update("enable", false).Error; err != nil {
		t.Fatalf("disable inbound: %v", err)
	}
	service := &InboundService{}
	policies, err := service.GetProxyProtocolPolicies(db)
	if err != nil {
		t.Fatalf("policies: %v", err)
	}
	if len(policies) != 2 {
		t.Fatalf("policies = %+v, want the auto and legacy strict inbounds", policies)
	}
	auto, loaded := policies[1080]
	if !loaded || auto.Mode != core.ProxyProtocolModeAuto || auto.HeaderTimeout != 3*time.Second {
		t.Fatalf("unexpected auto policy: %+v", auto)
	}
	if len(auto.Trusted) != 1 || auto.Trusted[0].String() != "10.0.0.0/8" {
		t.Fatalf("unexpected trusted prefixes: %v", auto.Trusted)
	}
	legacy, loaded := policies[1081]
	if !loaded || legacy.Mode != core.ProxyProtocolModeStrict {
		t.Fatalf("legacy enabled policy is not strict: %+v", legacy)
	}
}

func storedProxy(t *testing.T, tag string) (model.Inbound, proxyProtocolOptions, core.ProxyProtocolMode) {
	t.Helper()
	var inbound model.Inbound
	if err := database.GetDB().Where("tag = ?", tag).First(&inbound).Error; err != nil {
		t.Fatalf("load %s: %v", tag, err)
	}
	options, mode, _, err := parseProxyProtocolOptions(inbound.ProxyProtocol)
	if err != nil {
		t.Fatalf("stored policy of %s: %v", tag, err)
	}
	return inbound, options, mode
}

func TestSaveNewInboundUsesAutoProxyDefault(t *testing.T) {
	s := enableTestService(t)

	saveInbound(t, s, "new", `{"type":"mixed","tag":"default","listen":"::","listen_port":1080}`)
	_, options, mode := storedProxy(t, "default")
	if mode != core.ProxyProtocolModeAuto {
		t.Fatalf("mode = %q, want auto", mode)
	}
	if options.Enabled == nil || !*options.Enabled {
		t.Fatalf("auto default is not enabled: %+v", options)
	}
	if len(options.TrustedCidrs) != 1 || options.TrustedCidrs[0] != "0.0.0.0/0" {
		t.Fatalf("trusted = %v, want 0.0.0.0/0", options.TrustedCidrs)
	}
	if options.HeaderTimeout != 5 {
		t.Fatalf("headerTimeout = %d, want 5", options.HeaderTimeout)
	}

	// The default is only for TCP inbounds that actually read a header.
	saveInbound(t, s, "new", `{"type":"hysteria2","tag":"quic","listen":"::","listen_port":8443}`)
	quic, _, _ := storedProxy(t, "quic")
	if len(quic.ProxyProtocol) != 0 {
		t.Fatalf("QUIC inbound received a PROXY policy: %s", quic.ProxyProtocol)
	}
}

func TestSaveNewInboundRespectsExplicitProxyPolicy(t *testing.T) {
	s := enableTestService(t)

	saveInbound(t, s, "new", `{"type":"mixed","tag":"off","listen":"::","listen_port":1080,
		"proxyProtocol":{"enabled":false}}`)
	_, options, mode := storedProxy(t, "off")
	if mode != core.ProxyProtocolModeOff || (options.Enabled != nil && *options.Enabled) {
		t.Fatalf("explicit off was not kept: %+v mode=%q", options, mode)
	}

	// A legacy caller that only knows the boolean switch keeps strict mode.
	saveInbound(t, s, "new", `{"type":"socks","tag":"legacy","listen":"::","listen_port":1081,
		"proxyProtocol":{"enabled":true,"trustedCidrs":["10.0.0.0/8"]}}`)
	_, options, mode = storedProxy(t, "legacy")
	if mode != core.ProxyProtocolModeStrict || len(options.TrustedCidrs) != 1 {
		t.Fatalf("legacy strict was not kept: %+v mode=%q", options, mode)
	}

	// A custom CIDR is stored as typed (trimmed) rather than masked or
	// replaced by the auto default.
	saveInbound(t, s, "new", `{"type":"vless","tag":"custom","listen":"::","listen_port":1082,
		"proxyProtocol":{"mode":"auto","trustedCidrs":[" 192.0.2.9/24 "],"headerTimeout":3}}`)
	_, options, mode = storedProxy(t, "custom")
	if mode != core.ProxyProtocolModeAuto || len(options.TrustedCidrs) != 1 || options.TrustedCidrs[0] != "192.0.2.9/24" {
		t.Fatalf("custom policy was rewritten: %+v mode=%q", options, mode)
	}
	if options.HeaderTimeout != 3 {
		t.Fatalf("headerTimeout = %d, want 3", options.HeaderTimeout)
	}

	// Explicitly submitting an empty trusted list is an error, never a silent
	// 0.0.0.0/0.
	tx := database.GetDB().Begin()
	err := s.Save(tx, "new", json.RawMessage(`{"type":"mixed","tag":"empty","listen":"::","listen_port":1083,
		"proxyProtocol":{"mode":"auto","trustedCidrs":[]}}`), "", "localhost")
	tx.Rollback()
	if err == nil || !strings.Contains(err.Error(), "trusted CIDR") {
		t.Fatalf("empty trusted list error = %v", err)
	}
}

func TestSaveEditPreservesProxyProtocol(t *testing.T) {
	s := enableTestService(t)
	saveInbound(t, s, "new", `{"type":"mixed","tag":"keep","listen":"::","listen_port":1080}`)
	var id uint
	if err := database.GetDB().Model(model.Inbound{}).Select("id").Where("tag = ?", "keep").Scan(&id).Error; err != nil {
		t.Fatal(err)
	}

	// Editing an unrelated field without sending the policy must keep the
	// stored auto default.
	saveInbound(t, s, "edit", `{"id":`+itoa(id)+`,"type":"mixed","tag":"keep","listen":"::","listen_port":1085}`)
	_, options, mode := storedProxy(t, "keep")
	if mode != core.ProxyProtocolModeAuto || len(options.TrustedCidrs) != 1 || options.TrustedCidrs[0] != "0.0.0.0/0" {
		t.Fatalf("policy was lost on an unrelated edit: %+v mode=%q", options, mode)
	}

	// An explicit off is stored and a later edit that omits the policy keeps
	// it off rather than restoring the auto default.
	saveInbound(t, s, "edit", `{"id":`+itoa(id)+`,"type":"mixed","tag":"keep","listen":"::","listen_port":1085,
		"proxyProtocol":{"mode":"off"}}`)
	if _, _, mode = storedProxy(t, "keep"); mode != core.ProxyProtocolModeOff {
		t.Fatalf("explicit off was not stored: %q", mode)
	}
	saveInbound(t, s, "edit", `{"id":`+itoa(id)+`,"type":"mixed","tag":"keep","listen":"::","listen_port":1085}`)
	if _, _, mode = storedProxy(t, "keep"); mode != core.ProxyProtocolModeOff {
		t.Fatalf("omitted policy changed an existing off inbound: %q", mode)
	}
}

func TestProxyProtocolModesSurviveRestartAndBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.db")
	if err := database.InitDB(path); err != nil {
		t.Fatalf("init db: %v", err)
	}
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })

	rows := []model.Inbound{
		{Type: "socks", Tag: "old-off", Enable: true, Options: json.RawMessage(`{"listen_port":1080}`),
			ProxyProtocol: json.RawMessage(`{"enabled": false}`)},
		{Type: "vless", Tag: "old-strict", Enable: true, Options: json.RawMessage(`{"listen_port":1081}`),
			ProxyProtocol: json.RawMessage(`{"enabled": true, "trustedCidrs": ["192.0.2.0/24"], "headerTimeout": 7}`)},
		{Type: "mixed", Tag: "new-auto", Enable: true, Options: json.RawMessage(`{"listen_port":1082}`),
			ProxyProtocol: json.RawMessage(`{"enabled": true, "mode": "auto", "trustedCidrs": ["0.0.0.0/0"], "headerTimeout": 5}`)},
		{Type: "trojan", Tag: "no-policy", Enable: true, Options: json.RawMessage(`{"listen_port":1083}`)},
	}
	for i := range rows {
		if err := database.GetDB().Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed %s: %v", rows[i].Tag, err)
		}
	}

	service := &InboundService{}
	before, err := service.GetProxyProtocolPolicies(database.GetDB())
	if err != nil {
		t.Fatalf("policies: %v", err)
	}
	if len(before) != 2 {
		t.Fatalf("before restart = %+v", before)
	}
	if before[1081].Mode != core.ProxyProtocolModeStrict || before[1081].HeaderTimeout != 7*time.Second {
		t.Fatalf("legacy strict policy changed: %+v", before[1081])
	}
	if before[1082].Mode != core.ProxyProtocolModeAuto {
		t.Fatalf("auto policy changed: %+v", before[1082])
	}

	// Restart: open the same database again and rebuild the policy table.
	if err := database.InitDB(path); err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	afterRestart, err := service.GetProxyProtocolPolicies(database.GetDB())
	if err != nil {
		t.Fatalf("policies after restart: %v", err)
	}
	if len(afterRestart) != len(before) ||
		afterRestart[1081].Mode != core.ProxyProtocolModeStrict ||
		afterRestart[1082].Mode != core.ProxyProtocolModeAuto {
		t.Fatalf("policies after restart = %+v", afterRestart)
	}

	// Backup and restore: the policy column travels with the row.
	contents, err := database.GetDb("")
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	restoredPath := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(restoredPath, contents, 0o600); err != nil {
		t.Fatalf("write backup: %v", err)
	}
	if err := database.InitDB(restoredPath); err != nil {
		t.Fatalf("restore db: %v", err)
	}
	afterRestore, err := service.GetProxyProtocolPolicies(database.GetDB())
	if err != nil {
		t.Fatalf("policies after restore: %v", err)
	}
	if len(afterRestore) != len(before) {
		t.Fatalf("policies after restore = %+v", afterRestore)
	}
	for port, policy := range before {
		restored, loaded := afterRestore[port]
		if !loaded || restored.Mode != policy.Mode || restored.HeaderTimeout != policy.HeaderTimeout {
			t.Fatalf("port %d after restore = %+v, want %+v", port, restored, policy)
		}
		if len(restored.Trusted) != len(policy.Trusted) {
			t.Fatalf("port %d trusted after restore = %v, want %v", port, restored.Trusted, policy.Trusted)
		}
	}
}

func TestClientIPLimitMapAndDefaults(t *testing.T) {
	db := clientTestDB(t)
	createClient(t, db, &model.Client{Name: "limited", IPLimit: 2})
	createClient(t, db, &model.Client{Name: "unlimited", IPLimit: 0})
	service := &ClientService{}
	limits, err := service.GetIPLimitMap(db)
	if err != nil {
		t.Fatalf("GetIPLimitMap: %v", err)
	}
	if len(limits) != 1 || limits["limited"] != 2 {
		t.Fatalf("limits = %v", limits)
	}

	clients, err := service.GetAll()
	if err != nil {
		t.Fatalf("GetAll: %v", err)
	}
	found := false
	for _, client := range *clients {
		if client.Name == "limited" {
			found = true
			if client.IPLimit != 2 {
				t.Fatalf("ipLimit = %d, want 2", client.IPLimit)
			}
		}
	}
	if !found {
		t.Fatal("limited client missing from GetAll")
	}
}
