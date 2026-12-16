package api

import (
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
