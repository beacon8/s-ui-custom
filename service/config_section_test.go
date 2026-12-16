package service

import (
	"encoding/json"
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
