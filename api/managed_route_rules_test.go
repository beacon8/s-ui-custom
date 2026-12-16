package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

func managedRouteRulesDecodePage(t *testing.T, msg Msg) managedRouteRuleResult {
	t.Helper()
	var page managedRouteRuleResult
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatalf("marshal managed page: %v", err)
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("decode managed page: %v raw=%s", err, raw)
	}
	return page
}

func TestManagedRouteRulesReadOnlyListSearchPaginationAndRefresh(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/absent.env")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	srv, token, _ := clientResourceServer(t)
	db := database.GetDB()

	const initial = `{"log":{"level":"info","secret":"top-secret-log"},"dns":{"servers":[{"tag":"dns-secret.example"}]},"route":{"final":"direct","rules":[{"action":"sniff"},{"action":"hijack-dns"},{"domain_suffix":["manual.example"],"action":"route","outbound":"direct"}]}}`
	var cfg model.Setting
	if err := db.Where("key = ?", "config").First(&cfg).Error; err != nil {
		cfg = model.Setting{Key: "config", Value: initial}
		if err := db.Create(&cfg).Error; err != nil {
			t.Fatalf("create config: %v", err)
		}
	} else if err := db.Model(&model.Setting{}).Where("id = ?", cfg.Id).Update("value", initial).Error; err != nil {
		t.Fatalf("update config: %v", err)
	}

	outA := model.Outbound{Type: "socks", Tag: "socks-a", Options: json.RawMessage(`{"server":"203.0.113.11","server_port":1080}`)}
	outB := model.Outbound{Type: "socks", Tag: "socks-b", Options: json.RawMessage(`{"server":"203.0.113.12","server_port":1080}`)}
	outC := model.Outbound{Type: "socks", Tag: "socks-c", Options: json.RawMessage(`{"server":"203.0.113.13","server_port":1080}`)}
	for _, out := range []*model.Outbound{&outA, &outB, &outC} {
		if err := db.Create(out).Error; err != nil {
			t.Fatalf("create outbound %s: %v", out.Tag, err)
		}
	}
	alice := model.Client{Name: "alice", Enable: true}
	bob := model.Client{Name: "bob", Enable: true}
	for _, client := range []*model.Client{&alice, &bob} {
		if err := db.Create(client).Error; err != nil {
			t.Fatalf("create client %s: %v", client.Name, err)
		}
	}

	// Import writes the authoritative bindings; the read model must see them.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return service.CreateImportBindings(tx, []*model.Client{&alice, &bob}, []*model.Outbound{&outA, &outB})
	}); err != nil {
		t.Fatalf("import bindings: %v", err)
	}

	panel := loginClientResource(t, srv)
	status, _, msg, raw := iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules", "", "", "", true)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("GET managed rules status=%d body=%s", status, raw)
	}
	page := managedRouteRulesDecodePage(t, msg)
	if page.Total != 2 || page.Page != 1 || page.PageSize != managedRouteRuleDefaultPageSize || !page.EffectiveAvailable || len(page.Items) != 2 {
		t.Fatalf("managed page shape = %+v", page)
	}
	first, second := page.Items[0], page.Items[1]
	if first.ClientName != "alice" || first.OutboundTag != "socks-a" || first.ClientId != alice.Id || first.OutboundId != outA.Id {
		t.Fatalf("first managed row = %+v", first)
	}
	if !first.Binding || !first.Effective || first.RuleIndex != 3 || len(first.Rule.AuthUser) != 1 || first.Rule.AuthUser[0] != "alice" || first.Rule.Action != "route" || first.Rule.Outbound != "socks-a" {
		t.Fatalf("first managed row state = %+v", first)
	}
	if second.ClientName != "bob" || second.OutboundTag != "socks-b" || !second.Binding || !second.Effective || second.RuleIndex != 4 {
		t.Fatalf("second managed row = %+v", second)
	}
	for _, forbidden := range []string{"top-secret-log", "dns-secret.example", "manual.example", "203.0.113"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("managed rules response leaked %q: %s", forbidden, raw)
		}
	}

	// Token route shares the same protected read contract.
	status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/config/managed-route-rules", token, "", "", false)
	if status != http.StatusOK || !msg.Success || managedRouteRulesDecodePage(t, msg).Total != 2 {
		t.Fatalf("token GET managed rules status=%d body=%s", status, raw)
	}
	// Anonymous access stays unauthorized.
	status, _, _, _ = iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/api/config/managed-route-rules", "", "", "", true)
	if status != http.StatusUnauthorized {
		t.Fatalf("anonymous GET managed rules status=%d, want 401", status)
	}

	// Client/outbound search and server-side pagination.
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules?q=ALI", "", "", "", true)
	if status != http.StatusOK || !msg.Success || managedRouteRulesDecodePage(t, msg).Total != 1 || managedRouteRulesDecodePage(t, msg).Items[0].ClientName != "alice" {
		t.Fatalf("client search body=%s", raw)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules?q=socks-b", "", "", "", true)
	if status != http.StatusOK || !msg.Success || managedRouteRulesDecodePage(t, msg).Total != 1 || managedRouteRulesDecodePage(t, msg).Items[0].ClientName != "bob" {
		t.Fatalf("outbound search body=%s", raw)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules?q=%25", "", "", "", true)
	if status != http.StatusOK || !msg.Success || managedRouteRulesDecodePage(t, msg).Total != 0 {
		t.Fatalf("escaped wildcard search body=%s", raw)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules?page=2&pageSize=1", "", "", "", true)
	if status != http.StatusOK || !msg.Success || managedRouteRulesDecodePage(t, msg).Total != 2 || len(managedRouteRulesDecodePage(t, msg).Items) != 1 || managedRouteRulesDecodePage(t, msg).Items[0].ClientName != "bob" {
		t.Fatalf("pagination body=%s", raw)
	}
	status, _, msg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules?page=0", "", "", "", true)
	if status != http.StatusOK || msg.Success {
		t.Fatalf("invalid page accepted: %+v", msg)
	}
	status, _, msg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules?pageSize=101", "", "", "", true)
	if status != http.StatusOK || msg.Success {
		t.Fatalf("oversized page accepted: %+v", msg)
	}

	// Rebind then refresh: the generated target follows the binding row.
	if err := db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", alice.Id).Update("outbound_id", outC.Id).Error; err != nil {
		t.Fatalf("rebind alice: %v", err)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules?q=alice", "", "", "", true)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("rebind GET body=%s", raw)
	}
	rebound := managedRouteRulesDecodePage(t, msg).Items[0]
	if rebound.OutboundTag != "socks-c" || rebound.OutboundId != outC.Id || rebound.Rule.Outbound != "socks-c" || !rebound.Effective {
		t.Fatalf("rebound row = %+v", rebound)
	}
	// Deleting the binding removes the generated auto rule on the next read.
	if err := db.Where("client_id = ?", bob.Id).Delete(&model.ClientEgressBinding{}).Error; err != nil {
		t.Fatalf("delete bob binding: %v", err)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules", "", "", "", true)
	if status != http.StatusOK || !msg.Success || managedRouteRulesDecodePage(t, msg).Total != 1 || managedRouteRulesDecodePage(t, msg).Items[0].ClientName != "alice" {
		t.Fatalf("after delete body=%s", raw)
	}

	// Binding and effective are separate: an unreadable stored route still
	// lists bindings but reports them as not currently effective, without
	// exposing unrelated config or granting writes.
	if err := db.Model(&model.Setting{}).Where("id = ?", cfg.Id).Update("value", `{"route":`).Error; err != nil {
		t.Fatalf("break config: %v", err)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules", "", "", "", true)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("broken config GET body=%s", raw)
	}
	broken := managedRouteRulesDecodePage(t, msg)
	if broken.EffectiveAvailable || broken.Total != 1 || !broken.Items[0].Binding || broken.Items[0].Effective || broken.Items[0].RuleIndex != 0 {
		t.Fatalf("broken config state = %+v", broken)
	}
	if strings.Contains(string(raw), "top-secret-log") || strings.Contains(string(raw), "dns-secret.example") || strings.Contains(string(raw), "203.0.113") {
		t.Fatalf("broken config response leaked config: %s", raw)
	}
}
