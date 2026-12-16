package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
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
	if page.Total != 2 || page.Page != 1 || page.PageSize != managedRouteRuleDefaultPageSize || len(page.Items) != 2 {
		t.Fatalf("managed page shape = %+v", page)
	}
	first, second := page.Items[0], page.Items[1]
	if first.ClientName != "alice" || first.OutboundTag != "socks-a" || first.ClientId != alice.Id || first.OutboundId != outA.Id || !first.Binding {
		t.Fatalf("first managed row = %+v", first)
	}
	if second.ClientName != "bob" || second.OutboundTag != "socks-b" || !second.Binding {
		t.Fatalf("second managed row = %+v", second)
	}
	for _, forbidden := range []string{"top-secret-log", "dns-secret.example", "manual.example", "203.0.113", `"effective"`, `"effectiveAvailable"`, `"ruleIndex"`} {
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
	if rebound.OutboundTag != "socks-c" || rebound.OutboundId != outC.Id || !rebound.Binding {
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

	// Maintenance (core stopped) is not a binding change and must not be
	// reported as effective/inactive by this read-only binding projection.
	if err := (&service.SettingService{}).SetMaintenance(true); err != nil {
		t.Fatalf("set maintenance: %v", err)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules", "", "", "", true)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("maintenance GET body=%s", raw)
	}
	maintenancePage := managedRouteRulesDecodePage(t, msg)
	if maintenancePage.Total != 1 || len(maintenancePage.Items) != 1 || maintenancePage.Items[0].ClientName != "alice" || !maintenancePage.Items[0].Binding {
		t.Fatalf("maintenance state = %+v", maintenancePage)
	}
	if strings.Contains(string(raw), `"effective"`) || strings.Contains(string(raw), `"effectiveAvailable"`) || strings.Contains(string(raw), `"ruleIndex"`) {
		t.Fatalf("maintenance response exposed unproven effective state: %s", raw)
	}
	// An unreadable stored route does not affect the binding projection and
	// must never leak unrelated config or grant writes.
	if err := db.Model(&model.Setting{}).Where("id = ?", cfg.Id).Update("value", `{"route":`).Error; err != nil {
		t.Fatalf("break config: %v", err)
	}
	status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/config/managed-route-rules", "", "", "", true)
	if status != http.StatusOK || !msg.Success || managedRouteRulesDecodePage(t, msg).Total != 1 {
		t.Fatalf("broken config GET body=%s", raw)
	}
	if strings.Contains(string(raw), "top-secret-log") || strings.Contains(string(raw), "dns-secret.example") || strings.Contains(string(raw), "203.0.113") {
		t.Fatalf("broken config response leaked config: %s", raw)
	}
}

type managedRouteSQLCapture struct {
	mu   sync.Mutex
	sqls []string
}

func (l *managedRouteSQLCapture) LogMode(logger.LogLevel) logger.Interface      { return l }
func (l *managedRouteSQLCapture) Info(context.Context, string, ...interface{})  {}
func (l *managedRouteSQLCapture) Warn(context.Context, string, ...interface{})  {}
func (l *managedRouteSQLCapture) Error(context.Context, string, ...interface{}) {}
func (l *managedRouteSQLCapture) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.sqls = append(l.sqls, sql)
	l.mu.Unlock()
}

func TestManagedRouteRulesPaginationDoesNotScanAllBindings(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/absent.env")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	_, _, _ = clientResourceServer(t)
	db := database.GetDB()

	clientIDs := make([]uint, 0, 25)
	outboundIDs := make([]uint, 0, 25)
	for i := 0; i < 25; i++ {
		client := model.Client{Name: "managed-" + strconv.Itoa(i), Enable: true}
		if err := db.Create(&client).Error; err != nil {
			t.Fatalf("create client: %v", err)
		}
		out := model.Outbound{Type: "socks", Tag: "managed-out-" + strconv.Itoa(i), Options: json.RawMessage(`{"server":"203.0.113.1","server_port":1080}`)}
		if err := db.Create(&out).Error; err != nil {
			t.Fatalf("create outbound: %v", err)
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: client.Id, OutboundId: out.Id}).Error; err != nil {
			t.Fatalf("create binding: %v", err)
		}
		clientIDs = append(clientIDs, client.Id)
		outboundIDs = append(outboundIDs, out.Id)
	}

	capture := &managedRouteSQLCapture{}
	instrumented := db.Session(&gorm.Session{Logger: capture})
	result, err := queryManagedRouteRules(instrumented, managedRouteRuleQuery{Page: 2, PageSize: 5})
	if err != nil {
		t.Fatalf("query managed page: %v", err)
	}
	if result.Total != 25 || len(result.Items) != 5 || result.Items[0].ClientName != "managed-5" {
		t.Fatalf("paged result = %+v", result)
	}
	capture.mu.Lock()
	queries := append([]string(nil), capture.sqls...)
	capture.mu.Unlock()
	listQueries := 0
	for _, sql := range queries {
		lower := strings.ToLower(sql)
		if !strings.Contains(lower, "client_egress_bindings") || strings.Contains(lower, "count(") {
			continue
		}
		listQueries++
		if !strings.Contains(lower, "limit") {
			t.Fatalf("binding list query must be paginated, got: %s", sql)
		}
	}
	if listQueries == 0 {
		t.Fatalf("expected one paginated binding list query, captured: %v", queries)
	}
}
