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

func TestListenerPagesAndServiceSSOptionsBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		resetDatabaseSwitchFenceForTest()
		t.Cleanup(resetDatabaseSwitchFenceForTest)
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		if err := (&service.SettingService{}).SetMaintenance(true); err != nil {
			t.Fatal(err)
		}
		services := []model.Service{{Type: "ssm-api", Tag: "service-head", TlsId: 7, Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":"8443","servers":{"/secret":"fixture-server"},"password":"service-secret"}`)}}
		endpoints := []model.Endpoint{{Type: "wireguard", Tag: "endpoint-head", Options: json.RawMessage(`{"listen_port":51820,"address":["192.0.2.2/32","192.0.2.3/32"],"private_key":"endpoint-secret","peers":[{"public_key":"peer-secret"}]}`), Ext: json.RawMessage(`{"keys":["ext-secret"]}`)}}
		for i := 1; i < 51; i++ {
			services = append(services, model.Service{Type: "ssm-api", Tag: fmt.Sprintf("service-%02d", i), Options: json.RawMessage(`{}`)})
			endpoints = append(endpoints, model.Endpoint{Type: "tailscale", Tag: fmt.Sprintf("endpoint-%02d", i), Options: json.RawMessage(`{"auth_key":"endpoint-secret"}`)})
		}
		services = append(services, model.Service{Type: "derp", Tag: "service_needle", Options: json.RawMessage(`{"listen_port":true}`)})
		endpoints = append(endpoints, model.Endpoint{Type: "warp", Tag: "endpoint_needle", Options: json.RawMessage(`{"peers":[]}`)})
		if err := db.Create(&services).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&endpoints).Error; err != nil {
			t.Fatal(err)
		}
		inbounds := []model.Inbound{
			{Type: "shadowsocks", Tag: "ss-unmanaged", Options: json.RawMessage(`{"managed":false}`)},
			{Type: "shadowsocks", Tag: "ss-fake-true", Options: json.RawMessage(`{"managed":"true"}`)},
			{Type: "direct", Tag: "ss-wrong-type", Options: json.RawMessage(`{"managed":true}`)},
			{Type: "shadowsocks", Tag: "ss-first", Enable: true, Options: json.RawMessage(`{"managed":true,"users":[{"password":"ss-secret"}]}`)},
			{Type: "shadowsocks", Tag: "ss-needle", Options: json.RawMessage(`{"managed":true}`)},
		}
		if err := db.Create(&inbounds).Error; err != nil {
			t.Fatal(err)
		}
		legacyServices, err := (&service.ServicesService{}).GetAll()
		if err != nil {
			t.Fatal(err)
		}
		legacyEndpoints, err := (&service.EndpointService{}).GetAll()
		if err != nil {
			t.Fatal(err)
		}
		legacyInbounds, err := (&service.InboundService{}).GetAll()
		if err != nil {
			t.Fatal(err)
		}
		var legacySS []string
		for _, row := range *legacyInbounds {
			if _, hasUsers := row["users"]; row["type"] == "shadowsocks" && !hasUsers {
				legacySS = append(legacySS, row["tag"].(string))
			}
		}
		if len(legacySS) != 2 {
			t.Fatalf("unexpected legacy SS eligibility: %v", legacySS)
		}
		legacyByTag := func(rows []map[string]any, tag string) string {
			for _, row := range rows {
				if row["tag"] == tag {
					return iv6JSON(t, row)
				}
			}
			t.Fatalf("missing legacy row %s", tag)
			return ""
		}

		rec := &outboundSaveSQLLogger{}
		previous := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previous }()
		for _, auth := range []struct {
			base   string
			client *http.Client
			token  string
		}{{"/api", panel, ""}, {"/apiv2", srv.Client(), token}} {
			t.Run(auth.base[1:], func(t *testing.T) {
				call := func(method, path, body string) (Msg, []byte) {
					t.Helper()
					rec.reset()
					status, _, msg, raw := iv6Req(t, auth.client, method, srv.URL+auth.base+path, auth.token, "", body, auth.token == "")
					if status != http.StatusOK {
						t.Fatalf("%s: HTTP %d: %s", path, status, raw)
					}
					return msg, raw
				}
				read := func(method, path, body string, result any) {
					t.Helper()
					msg, raw := call(method, path, body)
					if !msg.Success || json.Unmarshal([]byte(iv6JSON(t, msg.Obj)), result) != nil {
						t.Fatalf("%s: %s", path, raw)
					}
					for _, secret := range []string{"service-secret", "fixture-server", "endpoint-secret", "peer-secret", "ext-secret", "ss-secret", `"options"`, `"peers"`, `"users"`} {
						if strings.Contains(string(raw), secret) {
							t.Fatalf("%s exposed %q", path, secret)
						}
					}
				}
				for _, kind := range []string{"services", "endpoints"} {
					type displayItem struct {
						service.ServiceListItem
						FirstAddress string `json:"firstAddress"`
						PeerCount    *int   `json:"peerCount"`
						Online       bool   `json:"online"`
					}
					page := func(q string) service.ListenerPageResponse[displayItem] {
						t.Helper()
						var result service.ListenerPageResponse[displayItem]
						read(http.MethodGet, "/"+kind+"/page?"+q, "", &result)
						return result
					}
					one := page("limit=1")
					oneSQL := len(rec.all())
					fifty := page("limit=50")
					if fiftySQL := len(rec.all()); oneSQL != 2 || fiftySQL != oneSQL {
						t.Fatalf("%s SQL for 1/50 rows=%d/%d", kind, oneSQL, fiftySQL)
					}
					t.Logf("%s %s SQL for 1/50 rows=2/2", db.Dialector.Name(), kind)
					if one.Total != 52 || one.TotalAll != 52 || len(one.Items) != 1 || len(fifty.Items) != 50 || fifty.NextCursor == "" || one.NextCursor == "" {
						t.Fatalf("%s page counts wrong: one=%+v fifty rows=%d", kind, one, len(fifty.Items))
					}
					first := one.Items[0]
					legacy := legacyByTag(*legacyServices, services[0].Tag)
					if kind == "services" {
						if first.ID != services[0].Id || first.Listen != "127.0.0.1" || first.ListenPort == nil || *first.ListenPort != 8443 || first.TLSID != 7 {
							t.Fatalf("service projection: %+v", first)
						}
					} else {
						legacy = legacyByTag(*legacyEndpoints, endpoints[0].Tag)
						if first.ID != endpoints[0].Id || first.FirstAddress != "192.0.2.2/32" || first.ListenPort == nil || *first.ListenPort != 51820 || first.PeerCount == nil || *first.PeerCount != 1 || first.Online || fifty.Items[1].PeerCount != nil {
							t.Fatalf("endpoint projection in maintenance: %+v", first)
						}
					}
					msg, _ := call(http.MethodGet, fmt.Sprintf("/%s/%d/detail", kind, first.ID), "")
					if n := len(rec.all()); n != 1 || !msg.Success || iv6JSON(t, msg.Obj) != legacy {
						t.Fatalf("%s detail differs from GetAll or did more than one query: %d %+v want %s", kind, n, msg.Obj, legacy)
					}
					search := page("limit=1&q=" + url.QueryEscape("_NEEDLE"))
					if len(search.Items) != 1 || search.Total != 1 || search.TotalAll != 52 || search.Items[0].ListenPort != nil || search.Items[0].ID <= fifty.Items[49].ID {
						t.Fatalf("%s global search: %+v", kind, search)
					}
					if kind == "endpoints" && (search.Items[0].PeerCount == nil || *search.Items[0].PeerCount != 0) {
						t.Fatalf("empty peers should yield zero: %+v", search)
					}
					typeQuery := map[string]string{"services": "DERP", "endpoints": "WARP"}[kind]
					if searchType := page("q=" + typeQuery); len(searchType.Items) != 1 || searchType.Items[0].ID != search.Items[0].ID {
						t.Fatalf("%s type search: %+v", kind, searchType)
					}
					if next := page("limit=50&cursor=" + url.QueryEscape(fifty.NextCursor)); len(next.Items) != 2 || next.Items[0].ID <= fifty.Items[49].ID || next.NextCursor != "" {
						t.Fatalf("%s cursor tail: %+v", kind, next)
					}
					if tail := page("page=2&limit=50"); len(tail.Items) != 2 || tail.Items[1].ID != search.Items[0].ID {
						t.Fatalf("%s offset page: %+v", kind, tail)
					}
					if empty := page("page=3&limit=50"); empty.Items == nil || len(empty.Items) != 0 || empty.Total != 52 {
						t.Fatalf("%s empty page: %+v", kind, empty)
					}
					for _, path := range []string{"/page?limit=51", "/page?q=changed&cursor=" + one.NextCursor, "/0/detail", "/999999/detail"} {
						if msg, _ := call(http.MethodGet, "/"+kind+path, ""); msg.Success {
							t.Fatalf("unexpected success for %s%s", kind, path)
						}
					}
				}
				options := func(body string) service.ServiceSSOptionsResponse {
					t.Helper()
					var result service.ServiceSSOptionsResponse
					read(http.MethodPost, "/services/ss-options", body, &result)
					if len(rec.all()) != 1 {
						t.Fatalf("options should use one SQL statement: %v", rec.all())
					}
					return result
				}
				first := options(`{"limit":1}`)
				if len(first.Items) != 1 || first.Items[0].Tag != "ss-first" || first.NextCursor == "" {
					t.Fatalf("SS filter must run before pagination: %+v", first)
				}
				if second := options(iv6JSON(t, map[string]any{"cursor": first.NextCursor})); len(second.Items) != 1 || second.Items[0].Tag != "ss-needle" || second.NextCursor != "" {
					t.Fatalf("SS cursor result: %+v", second)
				}
				if result := options(`{"q":"NEEDLE"}`); len(result.Items) != 1 || result.Items[0].Tag != "ss-needle" {
					t.Fatalf("SS tag search: %+v", result)
				}
				if result := options(`{"q":"no-match","tags":["ss-needle","ss-unmanaged","ss-first","ss-fake-true","ss-wrong-type","ss-first"]}`); len(result.Items) != 2 || result.Items[0].Tag != "ss-first" || result.Items[1].Tag != "ss-needle" || result.NextCursor != "" {
					t.Fatalf("SS backfill filter: %+v", result)
				}
			})
		}
		for _, base := range []string{"/api", "/apiv2"} {
			for _, route := range []struct{ method, path, body string }{{http.MethodGet, "/services/page", ""}, {http.MethodGet, "/endpoints/1/detail", ""}, {http.MethodPost, "/services/ss-options", `{}`}} {
				if status, _, msg, _ := iv6Req(t, srv.Client(), route.method, srv.URL+base+route.path, "", "", route.body, base == "/api"); status != http.StatusUnauthorized || msg.Success {
					t.Fatalf("unauthorized %s%s: %d %+v", base, route.path, status, msg)
				}
			}
		}
		if entered, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !entered {
			t.Fatal(reason)
		}
		defer service.DatabaseSwitchFence.EndSwitch()
		for _, path := range []string{"/services/page", "/endpoints/page", "/endpoints/1/detail"} {
			if status, _, msg, _ := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2"+path, token, "", "", false); status != http.StatusOK || msg.Success || msg.Msg != service.DatabaseSwitchBusyMessage {
				t.Fatalf("database fence %s: %d %+v", path, status, msg)
			}
		}
	})
}
