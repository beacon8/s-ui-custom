package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func configSectionSetStored(t *testing.T, db *gorm.DB, raw string) {
	t.Helper()
	if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", raw).Error; err != nil {
		t.Fatalf("set stored config: %v", err)
	}
}

func configSectionStored(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var row model.Setting
	if err := db.Where("key = ?", "config").First(&row).Error; err != nil {
		t.Fatalf("load stored config: %v", err)
	}
	return row.Value
}

func configSectionSeedDirect(t *testing.T, db *gorm.DB) model.Outbound {
	t.Helper()
	row := model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}
	if err := db.Where("tag = ?", "direct").FirstOrCreate(&row).Error; err != nil {
		t.Fatalf("seed direct outbound: %v", err)
	}
	var got model.Outbound
	if err := db.Where("tag = ?", "direct").First(&got).Error; err != nil {
		t.Fatalf("load direct outbound: %v", err)
	}
	return got
}

func configSectionAuditCount(t *testing.T, db *gorm.DB, action string) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "config", action).Count(&n).Error; err != nil {
		t.Fatalf("count config audit: %v", err)
	}
	return n
}

func TestConfigSectionDualSectionConcurrencyAndPrecisionDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		configSectionSeedDirect(t, db)
		const base = `{"log":{"level":"info"},"custom":{"big":900719925474099312345,"fixed":1.2300,"unknown":{"nested":true}},"dns":{"servers":[{"tag":"local","type":"udp","server":"203.0.113.10"}],"rules":[{"domain_suffix":["base.example"],"server":"local"}],"strategy":"prefer_ipv4"},"route":{"final":"direct","rules":[{"action":"sniff"},{"domain_suffix":["base-route.example"],"action":"route","outbound":"direct"}]},"experimental":{"cache_file":{"enabled":false}}}`
		configSectionSetStored(t, db, base)
		svc := &ConfigService{}
		dnsSection, err := svc.GetConfigSection("dns")
		if err != nil || dnsSection.Version == "" || dnsSection.Section != "dns" {
			t.Fatalf("get dns section = %+v err=%v", dnsSection, err)
		}
		routeSection, err := svc.GetConfigSection("route")
		if err != nil || routeSection.Version == "" || routeSection.Section != "route" {
			t.Fatalf("get route section = %+v err=%v", routeSection, err)
		}
		if strings.Contains(string(dnsSection.Value), "base-route.example") || strings.Contains(string(routeSection.Value), "base.example") {
			t.Fatalf("section read leaked another section: dns=%s route=%s", dnsSection.Value, routeSection.Value)
		}

		dnsNext := json.RawMessage(`{"servers":[{"tag":"local","type":"udp","server":"203.0.113.11"}],"rules":[{"domain_suffix":["new.example"],"server":"local"}],"strategy":"prefer_ipv6"}`)
		routeNext := json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"},{"domain_suffix":["new-route.example"],"action":"route","outbound":"direct"}],"default_mark":255}`)
		type saveOut struct {
			label string
			res   *ConfigSectionSaveResult
			err   error
		}
		var wg sync.WaitGroup
		results := make(chan saveOut, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			res, e := svc.SaveConfigSection("dns", dnsSection.Version, dnsNext, "admin", "panel.example")
			results <- saveOut{"dns", res, e}
		}()
		go func() {
			defer wg.Done()
			res, e := svc.SaveConfigSection("route", routeSection.Version, routeNext, "admin", "panel.example")
			results <- saveOut{"route", res, e}
		}()
		wg.Wait()
		close(results)
		for got := range results {
			if got.err != nil || got.res == nil {
				t.Fatalf("%s concurrent section save failed: res=%+v err=%v", got.label, got.res, got.err)
			}
			if got.res.Apply.State != "pending" || got.res.Apply.Version == "" {
				t.Fatalf("%s apply = %+v, want pending with version", got.label, got.res.Apply)
			}
			if got.res.Version == "" || len(got.res.Value) == 0 {
				t.Fatalf("%s saved response incomplete: %+v", got.label, got.res)
			}
		}

		stored := configSectionStored(t, db)
		storedCompact := strings.Join(strings.Fields(stored), "")
		for _, needle := range []string{
			`"big":900719925474099312345`, `"fixed":1.2300`, `"unknown":{"nested":true}`,
			`"custom"`, `"experimental"`, `"cache_file"`,
			`"default_mark":255`, `"new.example"`, `"new-route.example"`,
		} {
			if !strings.Contains(storedCompact, needle) {
				t.Fatalf("stored config missing %q:\n%s", needle, stored)
			}
		}
		var root map[string]json.RawMessage
		if err := json.Unmarshal([]byte(stored), &root); err != nil {
			t.Fatalf("stored config invalid: %v", err)
		}
		if string(root["custom"]) == "" || string(root["experimental"]) == "" {
			t.Fatalf("unknown top-level sections lost: %s", stored)
		}
		if !strings.Contains(string(root["dns"]), "203.0.113.11") || !strings.Contains(string(root["route"]), "new-route.example") {
			t.Fatalf("concurrent section updates did not both persist: dns=%s route=%s", root["dns"], root["route"])
		}
		if !strings.Contains(string(root["custom"]), "900719925474099312345") {
			t.Fatalf("untouched custom number precision lost: %s", root["custom"])
		}
	})
}

func TestConfigSectionStaleInvalidRollbackAndManagedRulesDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		configSectionSeedDirect(t, db)
		managed := &model.Outbound{Type: "socks", Tag: "section-managed", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1080}`)}
		if err := db.Create(managed).Error; err != nil {
			t.Fatal(err)
		}
		client := &model.Client{Name: "section-bound", Enable: true, Config: json.RawMessage(`{"mixed":{"username":"section-bound","password":"pw"}}`), UUID: "b1000000-0000-4000-8000-000000000001", Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: client.Id, OutboundId: managed.Id}).Error; err != nil {
			t.Fatal(err)
		}
		const base = `{"log":{"level":"info"},"unknownTop":{"precise":900719925474099312345},"dns":{"servers":[{"tag":"local","type":"udp","server":"203.0.113.10"}],"rules":[]},"route":{"final":"direct","rules":[{"action":"sniff"},{"domain_suffix":["manual.example"],"action":"route","outbound":"direct"}]}}`
		configSectionSetStored(t, db, base)
		svc := &ConfigService{}
		dnsBefore, err := svc.GetConfigSection("dns")
		if err != nil {
			t.Fatal(err)
		}
		auditBefore := configSectionAuditCount(t, db, "section")
		pendingBefore, versionBefore, appliedBefore, err := CoreApplyPending()
		if err != nil {
			t.Fatal(err)
		}
		// Missing/invalid version and invalid section/value reject before any write.
		badSaves := []struct {
			name     string
			section  string
			version  string
			value    json.RawMessage
			contains string
		}{
			{"missing version", "dns", "", json.RawMessage(`{"servers":[],"rules":[]}`), "version"},
			{"unknown section", "log", dnsBefore.Version, json.RawMessage(`{"level":"debug"}`), "dns or route"},
			{"non-object value", "dns", dnsBefore.Version, json.RawMessage(`["not-object"]`), "JSON object"},
			{"null value", "dns", dnsBefore.Version, json.RawMessage(`null`), "JSON object"},
		}
		for _, tc := range badSaves {
			if _, err := svc.SaveConfigSection(tc.section, tc.version, tc.value, "admin", "panel.example"); err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.contains)) {
				t.Fatalf("%s error = %v, want substring %q", tc.name, err, tc.contains)
			}
		}
		if got := configSectionStored(t, db); got != base {
			t.Fatalf("invalid saves changed stored config:\n%s", got)
		}
		if configSectionAuditCount(t, db, "section") != auditBefore {
			t.Fatal("invalid saves wrote audit")
		}
		if p, v, a, _ := CoreApplyPending(); p != pendingBefore || v != versionBefore || a != appliedBefore {
			t.Fatal("invalid saves changed core apply state")
		}

		// Stale/expired section baseline after a successful section save.
		firstValue := json.RawMessage(`{"servers":[{"tag":"local","type":"udp","server":"203.0.113.12"}],"rules":[]}`)
		first, err := svc.SaveConfigSection("dns", dnsBefore.Version, firstValue, "admin", "panel.example")
		if err != nil || first.Version == dnsBefore.Version || first.Version == "" {
			t.Fatalf("first section save res=%+v err=%v", first, err)
		}
		storedAfterFirst := configSectionStored(t, db)
		auditAfterFirst := configSectionAuditCount(t, db, "section")
		pendingFirst, versionFirst, appliedFirst, _ := CoreApplyPending()
		if _, err := svc.SaveConfigSection("dns", dnsBefore.Version, json.RawMessage(`{"servers":[],"rules":[]}`), "admin", "panel.example"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "changed") {
			t.Fatalf("stale section save err = %v", err)
		}
		if got := configSectionStored(t, db); got != storedAfterFirst {
			t.Fatal("stale save changed stored config")
		}
		if configSectionAuditCount(t, db, "section") != auditAfterFirst {
			t.Fatal("stale save wrote audit")
		}
		if p, v, a, _ := CoreApplyPending(); p != pendingFirst || v != versionFirst || a != appliedFirst {
			t.Fatal("stale save changed core apply state")
		}

		// Route section save keeps manual rules, strips submitted generated
		// managed rules instead of deleting the binding, and effective config
		// still injects the managed rule.
		routeBefore, err := svc.GetConfigSection("route")
		if err != nil {
			t.Fatal(err)
		}
		routeValue := json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"},{"auth_user":["section-bound"],"action":"route","outbound":"section-managed"},{"domain_suffix":["manual.example"],"action":"route","outbound":"direct"},{"domain_suffix":["manual-two.example"],"action":"route","outbound":"direct"}]}`)
		routeSaved, err := svc.SaveConfigSection("route", routeBefore.Version, routeValue, "admin", "panel.example")
		if err != nil || routeSaved == nil {
			t.Fatalf("route section save = %+v err=%v", routeSaved, err)
		}
		if strings.Contains(string(routeSaved.Value), `"auth_user"`) || !strings.Contains(string(routeSaved.Value), "manual-two.example") {
			t.Fatalf("route save did not strip managed / keep manual rules: %s", routeSaved.Value)
		}
		var bindingCount int64
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ? AND outbound_id = ?", client.Id, managed.Id).Count(&bindingCount)
		if bindingCount != 1 {
			t.Fatalf("route section save changed binding rows: %d", bindingCount)
		}
		effective, err := svc.GetConfig("")
		if err != nil {
			t.Fatalf("render effective config: %v", err)
		}
		if !strings.Contains(string(*effective), "manual-two.example") || !strings.Contains(string(*effective), `"auth_user"`) || !strings.Contains(string(*effective), `"section-managed"`) {
			t.Fatalf("effective config lost manual or managed rules: %s", *effective)
		}

		// Commit failure rolls back the section write, audit and apply version.
		routeBefore, err = svc.GetConfigSection("route")
		if err != nil {
			t.Fatal(err)
		}
		storedBeforeFail := configSectionStored(t, db)
		auditBeforeFail := configSectionAuditCount(t, db, "section")
		pBefore, vBefore, aBefore, _ := CoreApplyPending()
		previousCommitHook := coreApplyCommitHook
		coreApplyCommitHook = func(tx *gorm.DB) error { return &ConfigSectionError{Code: "TEST", Message: "injected commit failure"} }
		t.Cleanup(func() { coreApplyCommitHook = previousCommitHook })
		failValue := json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"},{"domain_suffix":["must-not-commit.example"],"action":"route","outbound":"direct"}]}`)
		if _, err := svc.SaveConfigSection("route", routeBefore.Version, failValue, "admin", "panel.example"); err == nil {
			t.Fatal("commit failure unexpectedly succeeded")
		}
		coreApplyCommitHook = previousCommitHook
		if got := configSectionStored(t, db); got != storedBeforeFail {
			t.Fatalf("commit failure changed stored config:\n%s", got)
		}
		if configSectionAuditCount(t, db, "section") != auditBeforeFail {
			t.Fatal("commit failure wrote audit")
		}
		if p, v, a, _ := CoreApplyPending(); p != pBefore || v != vBefore || a != aBefore {
			t.Fatal("commit failure published core apply state")
		}
	})
}

func csExtRoot(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		t.Fatalf("parse stored config: %v", err)
	}
	return root
}

func csExtCompactRaw(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return string(raw)
	}
	return buf.String()
}

func csExtRequireRawEqual(t *testing.T, before, after map[string]json.RawMessage, key, label string) {
	t.Helper()
	if csExtCompactRaw(before[key]) != csExtCompactRaw(after[key]) {
		t.Fatalf("%s changed preserved top-level key %q:\nbefore=%s\nafter=%s", label, key, before[key], after[key])
	}
}

func csExtDecodeSectionValue(t *testing.T, res *ConfigSectionSaveResult) map[string]json.RawMessage {
	t.Helper()
	var value map[string]json.RawMessage
	if err := json.Unmarshal(res.Value, &value); err != nil {
		t.Fatalf("decode response section value: %v raw=%s", err, res.Value)
	}
	return value
}

func TestConfigSectionBasicsAndProvidersIsolationDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		configSectionSeedDirect(t, db)
		const base = `{"log":{"level":"info","disabled":false,"output":"/var/log/sui.log"},"ntp":{"enabled":true,"server":"time.example","server_port":123,"interval":"30m"},"experimental":{"cache_file":{"enabled":false,"path":"cache.db"},"clash_api":{"external_controller":"127.0.0.1:9090","secret":"clash-secret-xyz"}},"http_clients":[{"tag":"shared","detour":"direct"}],"certificate_providers":[{"tag":"p-old","type":"acme","domain":["old.example"],"email":"a@example.com","data_directory":"acme-old","dns01_challenge":{"provider":"cloudflare","api_token":"provider-secret-old"}}],"dns":{"servers":[],"rules":[]},"route":{"final":"direct","rules":[{"action":"sniff"}]},"custom":{"big":900719925474099312345,"fixed":1.2300},"unknownTop":{"secret":"top-secret-value"}}`
		configSectionSetStored(t, db, base)
		svc := &ConfigService{}
		auditBefore := configSectionAuditCount(t, db, "section")
		pendingBefore, versionBefore, appliedBefore, _ := CoreApplyPending()

		basics, err := svc.GetConfigSection("basics")
		if err != nil || basics.Section != "basics" || basics.Version == "" {
			t.Fatalf("get basics = %+v err=%v", basics, err)
		}
		var basicsKeys map[string]json.RawMessage
		if err := json.Unmarshal(basics.Value, &basicsKeys); err != nil {
			t.Fatalf("decode basics value: %v raw=%s", err, basics.Value)
		}
		for key := range basicsKeys {
			if !isConfigBasicsKey(key) {
				t.Fatalf("basics GET included unrelated top-level key %q: %s", key, basics.Value)
			}
		}
		for _, forbidden := range []string{"certificate_providers", "p-old", "dns", "route", "unknownTop", "900719925474099312345", "provider-secret-old", "top-secret-value"} {
			if strings.Contains(string(basics.Value), forbidden) {
				t.Fatalf("basics GET leaked or included unrelated %q: %s", forbidden, basics.Value)
			}
		}
		for _, required := range []string{`"log"`, `"ntp"`, `"experimental"`, `"http_clients"`, `"interval":"30m"`, `"detour":"direct"`} {
			if !strings.Contains(string(basics.Value), required) {
				t.Fatalf("basics GET missing owned content %q: %s", required, basics.Value)
			}
		}
		providers, err := svc.GetConfigSection("certificate_providers")
		if err != nil || providers.Section != "certificate_providers" || providers.Version == "" {
			t.Fatalf("get providers = %+v err=%v", providers, err)
		}
		if !strings.Contains(string(providers.Value), "p-old") || strings.Contains(string(providers.Value), "clash-secret-xyz") || strings.Contains(string(providers.Value), "top-secret-value") || strings.Contains(string(providers.Value), "custom_ntp") {
			t.Fatalf("providers GET value invalid: %s", providers.Value)
		}

		badSaves := []struct {
			name, section, version string
			value                  json.RawMessage
			code, contains         string
		}{
			{"basics unknown key", "basics", basics.Version, json.RawMessage(`{"dns":{"servers":[]}}`), "INVALID_SECTION_VALUE", "only supports"},
			{"basics bad log type", "basics", basics.Version, json.RawMessage(`{"log":["bad"]}`), "INVALID_SECTION_VALUE", "log must be a JSON object"},
			{"basics bad http_clients", "basics", basics.Version, json.RawMessage(`{"http_clients":[1]}`), "INVALID_SECTION_VALUE", "http_clients entries"},
			{"providers object", "certificate_providers", providers.Version, json.RawMessage(`{"tag":"p"}`), "INVALID_SECTION_VALUE", "must be a JSON array"},
			{"providers scalar element", "certificate_providers", providers.Version, json.RawMessage(`["bad"]`), "INVALID_SECTION_VALUE", "entries must be JSON objects"},
		}
		for _, tc := range badSaves {
			_, err := svc.SaveConfigSection(tc.section, tc.version, tc.value, "admin", "panel.example")
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			var se *ConfigSectionError
			if !errors.As(err, &se) || se.Code != tc.code || !strings.Contains(strings.ToLower(se.Message), strings.ToLower(tc.contains)) {
				t.Fatalf("%s err = %v, want code=%s contains=%q", tc.name, err, tc.code, tc.contains)
			}
			for _, secret := range []string{"clash-secret-xyz", "provider-secret-old", "top-secret-value"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("%s error leaked secret %q: %v", tc.name, secret, err)
				}
			}
		}
		if got := configSectionStored(t, db); got != base {
			t.Fatalf("invalid extended section saves changed stored config:\n%s", got)
		}
		if configSectionAuditCount(t, db, "section") != auditBefore {
			t.Fatal("invalid extended section saves wrote audit")
		}
		if p, v, a, _ := CoreApplyPending(); p != pendingBefore || v != versionBefore || a != appliedBefore {
			t.Fatal("invalid extended section saves changed core apply state")
		}

		// Basics patch: only the changed top-level key is written; omitted owned
		// keys and every other section/unknown key stay untouched.
		beforeRoot := csExtRoot(t, configSectionStored(t, db))
		logNext := json.RawMessage(`{"log":{"level":"debug","disabled":true}}`)
		savedBasics, err := svc.SaveConfigSection("basics", basics.Version, logNext, "admin", "panel.example")
		if err != nil || savedBasics == nil || savedBasics.Version == basics.Version || savedBasics.Section != "basics" {
			t.Fatalf("basics patch save = %+v err=%v", savedBasics, err)
		}
		afterRoot := csExtRoot(t, configSectionStored(t, db))
		if !strings.Contains(csExtCompactRaw(afterRoot["log"]), `"level":"debug"`) {
			t.Fatalf("basics log was not updated: %s", afterRoot["log"])
		}
		for _, key := range []string{"ntp", "experimental", "http_clients", "certificate_providers", "dns", "route", "custom", "unknownTop"} {
			csExtRequireRawEqual(t, beforeRoot, afterRoot, key, "basics patch")
		}
		if !strings.Contains(string(afterRoot["custom"]), "900719925474099312345") || !strings.Contains(string(afterRoot["custom"]), "1.2300") {
			t.Fatalf("custom precision lost: %s", afterRoot["custom"])
		}
		savedMap := csExtDecodeSectionValue(t, savedBasics)
		for _, owned := range []string{"log", "ntp", "experimental", "http_clients"} {
			if _, ok := savedMap[owned]; !ok {
				t.Fatalf("basics response missing preserved owned key %q: %s", owned, savedBasics.Value)
			}
		}
		var lastAudit model.Changes
		if err := db.Where("key = ? AND action = ?", "config", "section").Order("id DESC").First(&lastAudit).Error; err != nil || lastAudit.Actor != "admin" {
			t.Fatalf("basics audit = %+v err=%v", lastAudit, err)
		}
		for _, secret := range []string{"clash-secret-xyz", "provider-secret-old", "top-secret-value", "new-basics-secret"} {
			if strings.Contains(string(lastAudit.Obj), secret) {
				t.Fatalf("basics audit leaked secret %q: %s", secret, lastAudit.Obj)
			}
		}

		// Explicit null deletes one owned key; omission preserves all others.
		afterLogRoot := csExtRoot(t, configSectionStored(t, db))
		deleted, err := svc.SaveConfigSection("basics", savedBasics.Version, json.RawMessage(`{"ntp":null}`), "admin", "panel.example")
		if err != nil || deleted == nil || deleted.Version == savedBasics.Version {
			t.Fatalf("basics delete ntp = %+v err=%v", deleted, err)
		}
		deletedRoot := csExtRoot(t, configSectionStored(t, db))
		if _, ok := deletedRoot["ntp"]; ok {
			t.Fatalf("basics delete ntp left key: %s", deletedRoot["ntp"])
		}
		for _, key := range []string{"log", "experimental", "http_clients", "certificate_providers", "dns", "route", "custom", "unknownTop"} {
			csExtRequireRawEqual(t, afterLogRoot, deletedRoot, key, "basics delete")
		}
		deletedMap := csExtDecodeSectionValue(t, deleted)
		if _, ok := deletedMap["ntp"]; ok || deletedMap["log"] == nil || deletedMap["experimental"] == nil || deletedMap["http_clients"] == nil {
			t.Fatalf("basics delete response = %+v raw=%s", deletedMap, deleted.Value)
		}
		// Stale basics version is rejected with no writes.
		storedBeforeStale := configSectionStored(t, db)
		auditBeforeStale := configSectionAuditCount(t, db, "section")
		if _, err := svc.SaveConfigSection("basics", savedBasics.Version, json.RawMessage(`{"log":{"level":"warn"}}`), "admin", "panel.example"); err == nil {
			t.Fatal("stale basics version unexpectedly succeeded")
		} else {
			var se *ConfigSectionError
			if !errors.As(err, &se) || se.Code != "CONFIG_SECTION_CONFLICT" {
				t.Fatalf("stale basics err = %v", err)
			}
		}
		if configSectionStored(t, db) != storedBeforeStale || configSectionAuditCount(t, db, "section") != auditBeforeStale {
			t.Fatal("stale basics save mutated storage/audit")
		}

		// Provider section replaces only the array; excludes managed TLS/other
		// config and keeps stale version/audit protections.
		providersBeforeRoot := csExtRoot(t, configSectionStored(t, db))
		providerNext := json.RawMessage(`[{"tag":"p-new","type":"acme","domain":["new.example"],"email":"a@example.com","data_directory":"acme-new","dns01_challenge":{"provider":"cloudflare","api_token":"new-provider-secret"}}]`)
		savedProviders, err := svc.SaveConfigSection("certificate_providers", providers.Version, providerNext, "admin", "panel.example")
		if err != nil || savedProviders == nil || savedProviders.Version == providers.Version || savedProviders.Section != "certificate_providers" {
			t.Fatalf("providers save = %+v err=%v", savedProviders, err)
		}
		providersSavedRoot := csExtRoot(t, configSectionStored(t, db))
		if !strings.Contains(csExtCompactRaw(providersSavedRoot["certificate_providers"]), "p-new") || strings.Contains(csExtCompactRaw(providersSavedRoot["certificate_providers"]), "p-old") {
			t.Fatalf("providers array not replaced: %s", providersSavedRoot["certificate_providers"])
		}
		for _, key := range []string{"log", "experimental", "http_clients", "dns", "route", "custom", "unknownTop"} {
			csExtRequireRawEqual(t, providersBeforeRoot, providersSavedRoot, key, "providers save")
		}
		if err := db.Where("key = ? AND action = ?", "config", "section").Order("id DESC").First(&lastAudit).Error; err != nil || lastAudit.Actor != "admin" {
			t.Fatalf("providers audit = %+v err=%v", lastAudit, err)
		}
		for _, secret := range []string{"new-provider-secret", "clash-secret-xyz", "top-secret-value"} {
			if strings.Contains(string(lastAudit.Obj), secret) {
				t.Fatalf("providers audit leaked secret %q: %s", secret, lastAudit.Obj)
			}
		}
		storedBeforeStale = configSectionStored(t, db)
		auditBeforeStale = configSectionAuditCount(t, db, "section")
		if _, err := svc.SaveConfigSection("certificate_providers", providers.Version, json.RawMessage(`[{"tag":"p-stale","type":"acme","domain":["stale.example"],"email":"a@example.com","data_directory":"acme-stale"}]`), "admin", "panel.example"); err == nil {
			t.Fatal("stale providers version unexpectedly succeeded")
		} else {
			var se *ConfigSectionError
			if !errors.As(err, &se) || se.Code != "CONFIG_SECTION_CONFLICT" {
				t.Fatalf("stale providers err = %v", err)
			}
		}
		if configSectionStored(t, db) != storedBeforeStale || configSectionAuditCount(t, db, "section") != auditBeforeStale {
			t.Fatal("stale providers save mutated storage/audit")
		}

		// Atomic multi-key basics rollback: commit failure leaves BOTH keys,
		// audit and core apply state untouched.
		basicsNow, err := svc.GetConfigSection("basics")
		if err != nil {
			t.Fatal(err)
		}
		beforeFail := configSectionStored(t, db)
		auditBeforeFail := configSectionAuditCount(t, db, "section")
		pBefore, vBefore, aBefore, _ := CoreApplyPending()
		prevHook := coreApplyCommitHook
		coreApplyCommitHook = func(tx *gorm.DB) error {
			return &ConfigSectionError{Code: "TEST", Message: "injected multi-key commit failure"}
		}
		t.Cleanup(func() { coreApplyCommitHook = prevHook })
		atomicValue := json.RawMessage(`{"log":{"level":"warn"},"experimental":{"clash_api":{"secret":"new-basics-secret"}}}`)
		if _, err := svc.SaveConfigSection("basics", basicsNow.Version, atomicValue, "admin", "panel.example"); err == nil {
			t.Fatal("atomic basics commit failure unexpectedly succeeded")
		}
		coreApplyCommitHook = prevHook
		if configSectionStored(t, db) != beforeFail || configSectionAuditCount(t, db, "section") != auditBeforeFail {
			t.Fatal("atomic basics rollback changed storage/audit")
		}
		if p, v, a, _ := CoreApplyPending(); p != pBefore || v != vBefore || a != aBefore {
			t.Fatal("atomic basics rollback changed core apply state")
		}
	})
}

func TestConfigSectionProvidersMissingBaselineDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		configSectionSeedDirect(t, db)
		svc := &ConfigService{}
		for _, tc := range []struct {
			name, stored, value, baseline string
		}{
			{"missing", `{}`, `[]`, ``},
			{"explicit null", `{"certificate_providers":null}`, `null`, `null`},
			{"wrong shape", `{"certificate_providers":{}}`, `{}`, `{}`},
			{"invalid entry", `{"certificate_providers":[null]}`, `[null]`, `[null]`},
			{"empty array", `{"certificate_providers":[]}`, `[]`, `[]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				configSectionSetStored(t, db, tc.stored)
				got, err := svc.GetConfigSection(configSectionProviders)
				if err != nil || got == nil {
					t.Fatalf("GET: response=%+v error=%v", got, err)
				}
				if got.Section != configSectionProviders || string(got.Value) != tc.value || got.Version == "" {
					t.Fatalf("GET section=%s value=%s version=%s, want providers value=%s and a version", got.Section, got.Value, got.Version, tc.value)
				}
				if tc.baseline != "" && got.Version != configSectionVersion(json.RawMessage(tc.baseline)) {
					t.Fatalf("stored baseline version changed: %s", got.Version)
				}
				if tc.baseline == "" && got.Version == configSectionVersion(got.Value) {
					t.Fatal("missing providers share a version with a stored empty array")
				}
				if configSectionStored(t, db) != tc.stored {
					t.Fatal("GET changed stored config")
				}
			})
		}
		const missing = `{"route":{"final":"direct"}}`
		const explicitNull = `{"route":{"final":"direct"},"certificate_providers":null}`
		for _, tc := range []struct{ name, before, after, value string }{
			{"missing to null", missing, explicitNull, "null"},
			{"null to missing", explicitNull, missing, "[]"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				configSectionSetStored(t, db, tc.before)
				baseline, err := svc.GetConfigSection(configSectionProviders)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := svc.Save("config", "set", json.RawMessage(tc.after), "", "other-admin", "panel.example"); err != nil {
					t.Fatalf("whole-config save: %v", err)
				}
				current, err := svc.GetConfigSection(configSectionProviders)
				if err != nil || string(current.Value) != tc.value {
					t.Fatalf("GET after whole-config save: response=%+v error=%v", current, err)
				}
				if current.Version == baseline.Version {
					t.Error("provider baseline version did not change")
				}
				stored := configSectionStored(t, db)
				audit := configSectionAuditCount(t, db, "section")
				pending, version, applied, err := CoreApplyPending()
				if err != nil {
					t.Fatal(err)
				}
				result, err := svc.SaveConfigSection(configSectionProviders, baseline.Version, json.RawMessage(`[]`), "admin", "panel.example")
				var sectionErr *ConfigSectionError
				if result != nil || !errors.As(err, &sectionErr) || sectionErr.Code != "CONFIG_SECTION_CONFLICT" || sectionErr.Field != "version" {
					t.Errorf("stale provider save: got response=%+v error=%v, want version conflict", result, err)
				}
				if configSectionStored(t, db) != stored || configSectionAuditCount(t, db, "section") != audit {
					t.Error("stale provider save changed storage or audit")
				}
				if p, v, a, err := CoreApplyPending(); err != nil || p != pending || v != version || a != applied {
					t.Errorf("stale provider save changed core apply state: pending=%d version=%d applied=%d error=%v", p, v, a, err)
				}
			})
		}
		t.Run("concurrent creates", func(t *testing.T) {
			configSectionSetStored(t, db, `{"route":{"final":"direct"}}`)
			baseline, err := svc.GetConfigSection(configSectionProviders)
			if err != nil || baseline == nil || string(baseline.Value) != "[]" {
				t.Fatalf("GET before concurrent creates: response=%+v error=%v", baseline, err)
			}
			before := configSectionAuditCount(t, db, "section")
			start := make(chan struct{})
			results := make(chan error, 2)
			for _, tag := range []string{"p-one", "p-two"} {
				go func() {
					<-start
					value := json.RawMessage(`[{"tag":"` + tag + `","type":"tailscale"}]`)
					_, err := svc.SaveConfigSection(configSectionProviders, baseline.Version, value, "admin", "panel.example")
					results <- err
				}()
			}
			close(start)
			saved, conflicts := 0, 0
			for range 2 {
				err := <-results
				var sectionErr *ConfigSectionError
				switch {
				case err == nil:
					saved++
				case errors.As(err, &sectionErr) && sectionErr.Code == "CONFIG_SECTION_CONFLICT":
					conflicts++
				default:
					t.Errorf("unexpected concurrent save error: %v", err)
				}
			}
			if saved != 1 || conflicts != 1 || configSectionAuditCount(t, db, "section") != before+1 {
				t.Fatalf("concurrent creates: %d saves, %d conflicts, want one of each and one audit row", saved, conflicts)
			}
		})
		configSectionSetStored(t, db, `{"certificate_providers":`)
		got, err := svc.GetConfigSection(configSectionProviders)
		var sectionErr *ConfigSectionError
		if got != nil || !errors.As(err, &sectionErr) || sectionErr.Code != "CONFIG_INVALID" {
			t.Fatalf("GET invalid stored config: response=%+v error=%v", got, err)
		}
	})
}

func TestConfigSectionBasicsProvidersConcurrentCrossSectionDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		configSectionSeedDirect(t, db)
		const base = `{"log":{"level":"info"},"ntp":{"enabled":true,"server":"time.example"},"experimental":{"cache_file":{"enabled":false}},"http_clients":[{"tag":"shared","detour":"direct"}],"certificate_providers":[{"tag":"p-old","type":"acme","domain":["old.example"],"email":"a@example.com","data_directory":"acme-old"}],"dns":{"servers":[],"rules":[]},"route":{"final":"direct","rules":[{"action":"sniff"}]},"custom":{"big":900719925474099312345,"fixed":1.2300},"unknownTop":{"keep":true}}`
		configSectionSetStored(t, db, base)
		svc := &ConfigService{}
		basics, err := svc.GetConfigSection("basics")
		if err != nil {
			t.Fatal(err)
		}
		providers, err := svc.GetConfigSection("certificate_providers")
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			label string
			err   error
		}
		var wg sync.WaitGroup
		results := make(chan result, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, e := svc.SaveConfigSection("basics", basics.Version, json.RawMessage(`{"log":{"level":"debug"}}`), "admin", "panel.example")
			results <- result{"basics", e}
		}()
		go func() {
			defer wg.Done()
			_, e := svc.SaveConfigSection("certificate_providers", providers.Version, json.RawMessage(`[{"tag":"p-new","type":"acme","domain":["new.example"],"email":"a@example.com","data_directory":"acme-new"}]`), "admin", "panel.example")
			results <- result{"providers", e}
		}()
		wg.Wait()
		close(results)
		for r := range results {
			if r.err != nil {
				t.Fatalf("concurrent %s save failed: %v", r.label, r.err)
			}
		}
		root := csExtRoot(t, configSectionStored(t, db))
		if !strings.Contains(csExtCompactRaw(root["log"]), `"level":"debug"`) {
			t.Fatalf("concurrent basics log not preserved: %s", root["log"])
		}
		if !strings.Contains(csExtCompactRaw(root["certificate_providers"]), "p-new") {
			t.Fatalf("concurrent provider array not preserved: %s", root["certificate_providers"])
		}
		for _, key := range []string{"ntp", "experimental", "http_clients", "dns", "route", "custom", "unknownTop"} {
			before := csExtRoot(t, base)
			csExtRequireRawEqual(t, before, root, key, "concurrent basics+providers")
		}
	})
}
