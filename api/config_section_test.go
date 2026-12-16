package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func configSectionAPICompact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var out strings.Builder
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		t.Fatalf("compact config json: %v", err)
	}
	out.Write(compact.Bytes())
	return out.String()
}

func configSectionAPIStored(t *testing.T) string {
	t.Helper()
	var row model.Setting
	if err := database.GetDB().Where("key = ?", "config").First(&row).Error; err != nil {
		t.Fatalf("load stored config: %v", err)
	}
	return row.Value
}

func configSectionAPIErrorCode(t *testing.T, msg Msg) (string, string) {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatalf("marshal error obj: %v", err)
	}
	var shape struct {
		Code  string `json:"code"`
		Field string `json:"field"`
	}
	_ = json.Unmarshal(raw, &shape)
	return shape.Code, shape.Field
}

func TestConfigSectionHTTPDualAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, adminToken, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		direct := &model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(direct).Error; err != nil {
			t.Fatalf("seed direct outbound: %v", err)
		}
		const initial = `{"log":{"level":"info"},"custom":{"big":900719925474099312345,"fixed":1.2300},"dns":{"servers":[],"rules":[]},"route":{"final":"direct","rules":[{"action":"sniff"}]}}`
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", initial).Error; err != nil {
			t.Fatalf("seed config: %v", err)
		}
		operator := &model.User{Username: "config-op", Password: "config-op-password"}
		if err := db.Create(operator).Error; err != nil {
			t.Fatalf("create operator: %v", err)
		}
		const operatorToken = "config-section-operator-token-0123456789"
		if err := db.Create(&model.Tokens{Token: operatorToken, Desc: "config section operator", UserId: operator.Id}).Error; err != nil {
			t.Fatalf("create operator token: %v", err)
		}
		apiv2.ReloadTokens()
		panel := loginClientResource(t, srv)

		// Panel cookie GET returns only the requested section and version.
		status, _, msg, raw := iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/sections/dns", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel GET dns status=%d body=%s", status, raw)
		}
		var dnsSection struct {
			Section string          `json:"section"`
			Value   json.RawMessage `json:"value"`
			Version string          `json:"version"`
		}
		iv5DecodeObj(t, msg, &dnsSection)
		if dnsSection.Section != "dns" || dnsSection.Version == "" || strings.Contains(string(dnsSection.Value), "900719925474099312345") || strings.Contains(string(raw), `"route"`) {
			t.Fatalf("panel GET dns leaked or invalid: obj=%+v raw=%s", dnsSection, raw)
		}

		// Anonymous/new path cannot be mistaken for legacy whole-config save.
		anon := &http.Client{}
		for _, path := range []string{"/api/config/sections/dns", "/apiv2/config/sections/dns"} {
			status, _, _, _ = iv6Req(t, anon, http.MethodGet, srv.URL+path, "", "", "", true)
			if status != http.StatusUnauthorized {
				t.Fatalf("anonymous GET %s status=%d, want 401", path, status)
			}
		}

		// Panel cookie POST saves only dns, preserving unknown/other sections.
		dnsValue := json.RawMessage(`{"servers":[{"tag":"local","type":"udp","server":"203.0.113.20"}],"rules":[]}`)
		dnsBody, _ := json.Marshal(map[string]any{"version": dnsSection.Version, "value": dnsValue})
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/config/sections/dns", "", "", string(dnsBody), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel POST dns status=%d body=%s", status, raw)
		}
		var saved struct {
			Section string          `json:"section"`
			Value   json.RawMessage `json:"value"`
			Version string          `json:"version"`
			Apply   struct {
				State   string `json:"state"`
				Version string `json:"version"`
			} `json:"apply"`
		}
		iv5DecodeObj(t, msg, &saved)
		if saved.Section != "dns" || saved.Version == "" || saved.Version == dnsSection.Version || saved.Apply.State == "" || saved.Apply.Version == "" {
			t.Fatalf("panel POST dns result = %+v", saved)
		}
		if saved.Apply.Version == "" || strings.HasPrefix(saved.Apply.Version, "0") {
			t.Fatalf("apply version invalid: %+v", saved.Apply)
		}
		stored := configSectionAPIStored(t)
		if !strings.Contains(stored, "203.0.113.20") || !strings.Contains(stored, "900719925474099312345") || !strings.Contains(stored, "1.2300") {
			t.Fatalf("stored config after dns save = %s", stored)
		}
		var audit model.Changes
		if err := db.Where("key = ? AND action = ?", "config", "section").Order("id DESC").First(&audit).Error; err != nil || audit.Actor != "admin" {
			t.Fatalf("panel audit = %+v err=%v", audit, err)
		}
		if strings.Contains(string(audit.Obj), "9007199254740993") {
			// The untouched custom section must not be part of the section audit.
			t.Fatalf("section audit included unrelated section: %s", audit.Obj)
		}

		// Operator token GET/POST route on /apiv2, actual actor is operator.
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/config/sections/route", operatorToken, "", "", false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token GET route status=%d body=%s", status, raw)
		}
		var routeSection struct {
			Section string          `json:"section"`
			Value   json.RawMessage `json:"value"`
			Version string          `json:"version"`
		}
		iv5DecodeObj(t, msg, &routeSection)
		if routeSection.Section != "route" || routeSection.Version == "" {
			t.Fatalf("token GET route = %+v raw=%s", routeSection, raw)
		}
		routeValue := json.RawMessage(`{"final":"direct","rules":[{"action":"sniff"},{"domain_suffix":["api-section.example"],"action":"route","outbound":"direct"}]}`)
		routeBody, _ := json.Marshal(map[string]any{"version": routeSection.Version, "value": routeValue})
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/config/sections/route", operatorToken, "", string(routeBody), false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token POST route status=%d body=%s", status, raw)
		}
		stored = configSectionAPIStored(t)
		if !strings.Contains(stored, "api-section.example") || !strings.Contains(stored, "203.0.113.20") || !strings.Contains(stored, "900719925474099312345") {
			t.Fatalf("stored config after route save = %s", stored)
		}
		var tokenAudit model.Changes
		if err := db.Where("key = ? AND action = ?", "config", "section").Order("id DESC").First(&tokenAudit).Error; err != nil || tokenAudit.Actor != "config-op" {
			t.Fatalf("token audit = %+v err=%v", tokenAudit, err)
		}

		// Stale version, missing version, invalid value/body and unsupported
		// section reject with no writes/audit/core version changes.
		beforeStored := configSectionAPIStored(t)
		var auditCountBefore int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "config", "section").Count(&auditCountBefore)
		_, versionBefore, appliedBefore, _ := service.CoreApplyPending()
		badBodies := []struct {
			path string
			body string
			code string
		}{
			{"/api/config/sections/dns", fmt.Sprintf(`{"version":%q,"value":{"servers":[]}}`, dnsSection.Version), "CONFIG_SECTION_CONFLICT"},
			{"/api/config/sections/dns", `{"value":{"servers":[]}}`, "INVALID_VERSION"},
			{"/api/config/sections/dns", fmt.Sprintf(`{"version":%q,"value":[]}`, saved.Version), "INVALID_SECTION_VALUE"},
			{"/api/config/sections/dns", fmt.Sprintf(`{"version":%q,"value":null}`, saved.Version), "INVALID_SECTION_VALUE"},
			{"/api/config/sections/dns", fmt.Sprintf(`{"version":%q,"value":{"servers":[]},"extra":1}`, saved.Version), "BAD_REQUEST"},
			{"/api/config/sections/dns", `{"version":`, "BAD_REQUEST"},
			{"/api/config/sections/log", fmt.Sprintf(`{"version":%q,"value":{"level":"debug"}}`, saved.Version), "INVALID_SECTION"},
		}
		for _, tc := range badBodies {
			status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+tc.path, "", "", tc.body, true)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("bad section save %s accepted status=%d body=%s", tc.body, status, raw)
			}
			code, _ := configSectionAPIErrorCode(t, msg)
			if code != tc.code {
				t.Fatalf("bad section save code = %q, want %q body=%s", code, tc.code, raw)
			}
		}
		if got := configSectionAPIStored(t); got != beforeStored {
			t.Fatalf("bad section saves changed stored config:\n%s", got)
		}
		var auditCountAfter int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "config", "section").Count(&auditCountAfter)
		if auditCountAfter != auditCountBefore {
			t.Fatalf("bad section saves wrote audit: %d -> %d", auditCountBefore, auditCountAfter)
		}
		_, versionAfter, appliedAfter, _ := service.CoreApplyPending()
		if versionAfter != versionBefore || appliedAfter != appliedBefore {
			t.Fatalf("bad section saves changed core version: %d/%d -> %d/%d", versionBefore, appliedBefore, versionAfter, appliedAfter)
		}

		// Legacy /api/save whole-config compatibility remains usable.
		full := `{"log":{"level":"info"},"custom":{"big":900719925474099312345,"fixed":1.2300},"dns":{"servers":[],"rules":[]},"route":{"final":"direct","rules":[{"action":"sniff"}]}}`
		form := url.Values{"object": {"config"}, "action": {"set"}, "data": {full}}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/save", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", srv.URL)
		resp, err := panel.Do(req)
		if err != nil {
			t.Fatalf("legacy save request: %v", err)
		}
		var legacy Msg
		_ = json.NewDecoder(resp.Body).Decode(&legacy)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !legacy.Success {
			t.Fatalf("legacy /api/save broke: status=%d msg=%+v", resp.StatusCode, legacy)
		}
		_ = adminToken
	})
}

func TestConfigSectionHTTPFirstProviderDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, _, _ := clientResourceServer(t)
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		direct := &model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(direct).Error; err != nil {
			t.Fatalf("seed direct outbound: %v", err)
		}
		const initial = `{"log":{"level":"info"},"route":{"final":"direct"}}`
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", initial).Error; err != nil {
			t.Fatalf("seed config: %v", err)
		}
		panel := loginClientResource(t, srv)
		endpoint := srv.URL + "/api/config/sections/certificate_providers"
		status, _, msg, raw := iv6Req(t, panel, http.MethodGet, endpoint, "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("GET providers status=%d body=%s", status, raw)
		}
		var baseline service.ConfigSectionResponse
		iv5DecodeObj(t, msg, &baseline)
		if baseline.Section != "certificate_providers" || string(baseline.Value) != "[]" || baseline.Version == "" {
			t.Fatalf("GET missing providers = %s", raw)
		}

		const first = `[{"tag":"first","type":"acme","domain":["first.example"],"email":"a@example.com","data_directory":"acme-first"}]`
		body := fmt.Sprintf(`{"version":%q,"value":%s}`, baseline.Version, first)
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, endpoint, "", "", body, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("first POST providers status=%d body=%s", status, raw)
		}
		var saved service.ConfigSectionResponse
		iv5DecodeObj(t, msg, &saved)
		if saved.Version == "" || saved.Version == baseline.Version || !strings.Contains(string(saved.Value), `"tag":"first"`) {
			t.Fatalf("first POST provider response = %s", raw)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodGet, endpoint, "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("GET after first POST providers status=%d body=%s", status, raw)
		}
		var current service.ConfigSectionResponse
		iv5DecodeObj(t, msg, &current)
		if current.Version != saved.Version || !bytes.Equal(current.Value, saved.Value) {
			t.Fatalf("GET after first POST does not match save response: %s", raw)
		}
		stored := configSectionAPIStored(t)
		var root map[string]json.RawMessage
		if err := json.Unmarshal([]byte(stored), &root); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(configSectionAPICompact(t, root["certificate_providers"]), `"tag":"first"`) || configSectionAPICompact(t, root["log"]) != `{"level":"info"}` {
			t.Fatalf("stored config after first provider POST = %s", stored)
		}

		body = fmt.Sprintf(`{"version":%q,"value":[]}`, baseline.Version)
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, endpoint, "", "", body, true)
		code, field := configSectionAPIErrorCode(t, msg)
		if status != http.StatusOK || msg.Success || code != "CONFIG_SECTION_CONFLICT" || field != "version" || configSectionAPIStored(t) != stored {
			t.Fatalf("stale POST with missing providers baseline status=%d body=%s", status, raw)
		}

		// The whole-config writer can persist a literal null after the earlier GET.
		const explicitNull = `{"log":{"level":"info"},"route":{"final":"direct"},"certificate_providers":null}`
		if _, err := (&service.ConfigService{}).Save("config", "set", json.RawMessage(explicitNull), "", "other-admin", "panel.example"); err != nil {
			t.Fatalf("whole-config save: %v", err)
		}
		stored = configSectionAPIStored(t)
		status, _, msg, raw = iv6Req(t, panel, http.MethodGet, endpoint, "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("GET explicit null providers status=%d body=%s", status, raw)
		}
		iv5DecodeObj(t, msg, &current)
		if string(current.Value) != "null" || current.Version == "" {
			t.Fatalf("GET explicit null providers = %s", raw)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, endpoint, "", "", body, true)
		code, field = configSectionAPIErrorCode(t, msg)
		if status != http.StatusOK || msg.Success || code != "CONFIG_SECTION_CONFLICT" || field != "version" || configSectionAPIStored(t) != stored {
			t.Fatalf("stale POST after explicit null status=%d body=%s", status, raw)
		}
	})
}

func TestConfigSectionHTTPBasicsAndProvidersDualAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, adminToken, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		direct := &model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(direct).Error; err != nil {
			t.Fatalf("seed direct outbound: %v", err)
		}
		const initial = `{"log":{"level":"info","output":"/var/log/base.log"},"ntp":{"enabled":true,"server":"time.example","server_port":123,"interval":"30m"},"experimental":{"cache_file":{"enabled":false},"clash_api":{"external_controller":"127.0.0.1:9090","secret":"api-clash-secret"}},"http_clients":[{"tag":"shared","detour":"direct"}],"certificate_providers":[{"tag":"p-old","type":"acme","domain":["old.example"],"email":"a@example.com","data_directory":"acme-old","dns01_challenge":{"provider":"cloudflare","api_token":"api-provider-secret-old"}}],"dns":{"servers":[],"rules":[]},"route":{"final":"direct","rules":[{"action":"sniff"}]},"custom":{"big":900719925474099312345,"fixed":1.2300},"unknownTop":{"secret":"api-top-secret"}}`
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", initial).Error; err != nil {
			t.Fatalf("seed config: %v", err)
		}
		panel := loginClientResource(t, srv)

		// Cookie GET/POST basics: only the requested composite keys and patch
		// semantics preserve omitted owned keys and every other block.
		status, _, msg, raw := iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/sections/basics", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel GET basics status=%d body=%s", status, raw)
		}
		var basics struct {
			Section string          `json:"section"`
			Value   json.RawMessage `json:"value"`
			Version string          `json:"version"`
		}
		iv5DecodeObj(t, msg, &basics)
		if basics.Section != "basics" || basics.Version == "" {
			t.Fatalf("panel GET basics = %+v raw=%s", basics, raw)
		}
		var basicsValueMap map[string]json.RawMessage
		if err := json.Unmarshal(basics.Value, &basicsValueMap); err != nil {
			t.Fatalf("decode basics value: %v raw=%s", err, basics.Value)
		}
		for key := range basicsValueMap {
			switch key {
			case "log", "ntp", "experimental", "http_clients":
			default:
				t.Fatalf("basics GET included unrelated key %q value=%s", key, basics.Value)
			}
		}
		for _, forbidden := range []string{"api-provider-secret-old", "api-top-secret", `"certificate_providers"`, `"dns"`, `"route"`, `"custom"`, `"unknownTop"`} {
			if strings.Contains(string(raw), forbidden) || strings.Contains(string(basics.Value), forbidden) {
				t.Fatalf("basics GET leaked %q body=%s value=%s", forbidden, raw, basics.Value)
			}
		}
		basicsBody, _ := json.Marshal(map[string]any{"version": basics.Version, "value": json.RawMessage(`{"log":{"level":"debug"}}`)})
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/config/sections/basics", "", "", string(basicsBody), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel POST basics status=%d body=%s", status, raw)
		}
		var savedBasics struct {
			Section string          `json:"section"`
			Value   json.RawMessage `json:"value"`
			Version string          `json:"version"`
			Apply   struct {
				State   string `json:"state"`
				Version string `json:"version"`
			} `json:"apply"`
		}
		iv5DecodeObj(t, msg, &savedBasics)
		if savedBasics.Section != "basics" || savedBasics.Version == basics.Version || savedBasics.Apply.State == "" || savedBasics.Apply.Version == "" {
			t.Fatalf("saved basics = %+v", savedBasics)
		}
		stored := configSectionAPIStored(t)
		var storedMap map[string]json.RawMessage
		if err := json.Unmarshal([]byte(stored), &storedMap); err != nil {
			t.Fatalf("parse stored config: %v", err)
		}
		if !strings.Contains(configSectionAPICompact(t, storedMap["log"]), `"level":"debug"`) || !strings.Contains(configSectionAPICompact(t, storedMap["ntp"]), "time.example") || !strings.Contains(configSectionAPICompact(t, storedMap["custom"]), "900719925474099312345") || !strings.Contains(configSectionAPICompact(t, storedMap["custom"]), "1.2300") || !strings.Contains(configSectionAPICompact(t, storedMap["unknownTop"]), "api-top-secret") {
			t.Fatalf("stored after basics patch = %s", stored)
		}
		// Explicit null deletes ntp only; other keys remain.
		deleteBody, _ := json.Marshal(map[string]any{"version": savedBasics.Version, "value": json.RawMessage(`{"ntp":null}`)})
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/config/sections/basics", "", "", string(deleteBody), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel POST basics delete status=%d body=%s", status, raw)
		}
		iv5DecodeObj(t, msg, &savedBasics)
		var storedRoot map[string]json.RawMessage
		if err := json.Unmarshal([]byte(configSectionAPIStored(t)), &storedRoot); err != nil {
			t.Fatalf("parse stored root: %v", err)
		}
		if _, ok := storedRoot["ntp"]; ok {
			t.Fatalf("basics delete left ntp: %s", storedRoot["ntp"])
		}
		if !strings.Contains(configSectionAPICompact(t, storedRoot["log"]), `"level":"debug"`) || !strings.Contains(configSectionAPICompact(t, storedRoot["experimental"]), "clash-secret") || !strings.Contains(configSectionAPICompact(t, storedRoot["http_clients"]), "shared") {
			t.Fatalf("basics delete changed other owned keys: %s", storedRoot)
		}

		// Token GET/POST certificate_providers: only array changes; other blocks
		// and secrets outside it are untouched and audit stays sanitized.
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/config/sections/certificate_providers", adminToken, "", "", false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token GET providers status=%d body=%s", status, raw)
		}
		var providers struct {
			Section string          `json:"section"`
			Value   json.RawMessage `json:"value"`
			Version string          `json:"version"`
		}
		iv5DecodeObj(t, msg, &providers)
		if providers.Section != "certificate_providers" || providers.Version == "" || !strings.Contains(string(providers.Value), "p-old") {
			t.Fatalf("token GET providers = %+v raw=%s", providers, raw)
		}
		providerValue := json.RawMessage(`[{"tag":"p-new","type":"acme","domain":["new.example"],"email":"a@example.com","data_directory":"acme-new","dns01_challenge":{"provider":"cloudflare","api_token":"api-provider-secret-new"}}]`)
		providerBody, _ := json.Marshal(map[string]any{"version": providers.Version, "value": providerValue})
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/config/sections/certificate_providers", adminToken, "", string(providerBody), false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token POST providers status=%d body=%s", status, raw)
		}
		if err := json.Unmarshal([]byte(configSectionAPIStored(t)), &storedRoot); err != nil {
			t.Fatalf("parse stored root after providers: %v", err)
		}
		if !strings.Contains(configSectionAPICompact(t, storedRoot["certificate_providers"]), "p-new") || strings.Contains(configSectionAPICompact(t, storedRoot["certificate_providers"]), "p-old") {
			t.Fatalf("providers save did not replace array: %s", storedRoot["certificate_providers"])
		}
		for _, key := range []string{"log", "experimental", "http_clients", "dns", "route", "custom", "unknownTop"} {
			if len(storedRoot[key]) == 0 {
				t.Fatalf("providers save removed unrelated key %q", key)
			}
		}
		var tokenAudit model.Changes
		if err := db.Where("key = ? AND action = ?", "config", "section").Order("id DESC").First(&tokenAudit).Error; err != nil || tokenAudit.Actor == "" {
			t.Fatalf("providers audit = %+v err=%v", tokenAudit, err)
		}
		for _, secret := range []string{"api-provider-secret-new", "api-provider-secret-old", "api-clash-secret", "api-top-secret"} {
			if strings.Contains(string(tokenAudit.Obj), secret) {
				t.Fatalf("providers audit leaked %q: %s", secret, tokenAudit.Obj)
			}
		}

		// Invalid/stale requests reject with static safe errors and no writes.
		beforeBad := configSectionAPIStored(t)
		var auditBefore int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "config", "section").Count(&auditBefore)
		_, versionBefore, appliedBefore, _ := service.CoreApplyPending()
		badBodies := []struct {
			path, token, body, code string
			panel                   bool
		}{
			{"/api/config/sections/basics", "", fmt.Sprintf(`{"version":%q,"value":{"dns":{"servers":[]}}}`, savedBasics.Version), "INVALID_SECTION_VALUE", true},
			{"/api/config/sections/basics", "", fmt.Sprintf(`{"version":%q,"value":{"log":{"level":"info"}}}`, basics.Version), "CONFIG_SECTION_CONFLICT", true},
			{"/apiv2/config/sections/certificate_providers", adminToken, fmt.Sprintf(`{"version":%q,"value":{"tag":"bad"}}`, providers.Version), "INVALID_SECTION_VALUE", false},
			{"/apiv2/config/sections/certificate_providers", adminToken, fmt.Sprintf(`{"version":%q,"value":[{"tag":"stale","type":"acme","domain":["stale.example"],"email":"a@example.com","data_directory":"acme-stale"}]}`, providers.Version), "CONFIG_SECTION_CONFLICT", false},
		}
		for _, tc := range badBodies {
			status, _, msg, raw = iv6Req(t, func() *http.Client {
				if tc.panel {
					return panel
				}
				return srv.Client()
			}(), http.MethodPost, srv.URL+tc.path, tc.token, "", tc.body, tc.panel)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("bad section body %s accepted status=%d body=%s", tc.body, status, raw)
			}
			code, _ := configSectionAPIErrorCode(t, msg)
			if code != tc.code {
				t.Fatalf("bad section body code=%q want %q body=%s", code, tc.code, raw)
			}
			for _, secret := range []string{"api-clash-secret", "api-provider-secret", "api-top-secret"} {
				if strings.Contains(string(raw), secret) {
					t.Fatalf("bad section error leaked secret %q: %s", secret, raw)
				}
			}
		}
		if configSectionAPIStored(t) != beforeBad {
			t.Fatal("bad basics/providers requests changed stored config")
		}
		var auditAfter int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "config", "section").Count(&auditAfter)
		if auditAfter != auditBefore {
			t.Fatalf("bad requests wrote audit: %d -> %d", auditBefore, auditAfter)
		}
		_, versionAfter, appliedAfter, _ := service.CoreApplyPending()
		if versionAfter != versionBefore || appliedAfter != appliedBefore {
			t.Fatalf("bad requests changed core version: %d/%d -> %d/%d", versionBefore, appliedBefore, versionAfter, appliedAfter)
		}
	})
}
