package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestInboundReadPagesBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		resetDatabaseSwitchFenceForTest()
		t.Cleanup(resetDatabaseSwitchFenceForTest)
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		if err := (&service.SettingService{}).SetMaintenance(true); err != nil {
			t.Fatal(err)
		}
		tls := model.Tls{Name: "page-tls", Server: json.RawMessage(`{"certificate":"tls-secret"}`)}
		if err := db.Create(&tls).Error; err != nil {
			t.Fatal(err)
		}
		inbounds := []model.Inbound{{
			Type: "vless", Tag: "Alpha_1", TlsId: tls.Id,
			Options:       json.RawMessage(`{"listen":"2001:db8::7","listen_port":443,"password":"inbound-secret"}`),
			Addrs:         json.RawMessage(`[{"server":"hidden.example"}]`),
			ProxyProtocol: json.RawMessage(`{"mode":"strict","trustedCidrs":["192.0.2.0/24"],"headerTimeout":9,"unknown":"proxy-secret"}`),
		}}
		for i := 1; i < 50; i++ {
			inbounds = append(inbounds, model.Inbound{Type: "vless", Tag: fmt.Sprintf("in-%02d", i), Options: json.RawMessage(`{"listen":"127.0.0.1"}`)})
		}
		inbounds = append(inbounds,
			model.Inbound{Type: "shadowtls", Tag: "shadow2", Options: json.RawMessage(`{"version":2}`)},
			model.Inbound{Type: "shadowtls", Tag: "shadow3", Options: json.RawMessage(`{"version":3}`)},
			model.Inbound{Type: "shadowsocks", Tag: "ss-managed", Options: json.RawMessage(`{"managed":true}`)},
			model.Inbound{Type: "shadowsocks", Tag: "ss-unmanaged", Options: json.RawMessage(`{"managed":false}`)},
			model.Inbound{Type: "direct", Tag: "disabled-direct", Options: json.RawMessage(`{}`)},
		)
		if err := db.Create(&inbounds).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&inbounds[54]).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		var clients []model.Client
		var names []string
		for i := 23; i > 0; i-- {
			name := fmt.Sprintf("page-member-%02d", i)
			names = append(names, name)
			clients = append(clients, model.Client{Name: name, Config: json.RawMessage(`{"secret":"client-secret"}`)})
		}
		if err := db.Create(&clients).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&clients[len(clients)-1]).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		var relations []model.ClientInbound
		for _, client := range clients {
			relations = append(relations, model.ClientInbound{ClientId: client.Id, InboundId: inbounds[0].Id})
		}
		for i := 50; i < 55; i++ {
			relations = append(relations, model.ClientInbound{ClientId: clients[0].Id, InboundId: inbounds[i].Id, Position: i})
		}
		if err := db.Create(&relations).Error; err != nil {
			t.Fatal(err)
		}

		logger := &outboundSaveSQLLogger{}
		previous := db.Logger
		db.Logger = logger
		t.Cleanup(func() { db.Logger = previous })
		for _, auth := range []struct {
			base   string
			client *http.Client
			token  string
		}{
			{"/api", panel, ""}, {"/apiv2", srv.Client(), token},
		} {
			t.Run(auth.base[1:], func(t *testing.T) {
				get := func(path string) (Msg, []byte) {
					t.Helper()
					logger.reset()
					status, _, msg, raw := iv6Req(t, auth.client, http.MethodGet, srv.URL+auth.base+path, auth.token, "", "", auth.token == "")
					if status != http.StatusOK {
						t.Fatalf("%s returned status %d", path, status)
					}
					return msg, raw
				}
				read := func(path string, target any) {
					t.Helper()
					msg, raw := get(path)
					if !msg.Success {
						t.Fatalf("%s failed: %s", path, msg.Msg)
					}
					obj, err := json.Marshal(msg.Obj)
					if err != nil || json.Unmarshal(obj, target) != nil {
						t.Fatalf("%s response could not be decoded", path)
					}
					for _, forbidden := range []string{"inbound-secret", "tls-secret", "proxy-secret", "client-secret", "hidden.example", `"users"`, `"headerTimeout"`, `"config"`} {
						if strings.Contains(string(raw), forbidden) {
							t.Fatalf("%s leaked %q", path, forbidden)
						}
					}
				}
				page := func(query string) service.InboundPageResponse {
					var result service.InboundPageResponse
					read("/inbounds/page?"+query, &result)
					return result
				}
				one := page("limit=1")
				oneQueries := len(logger.all())
				fifty := page("limit=50")
				if fiftyQueries := len(logger.all()); oneQueries != 3 || fiftyQueries != oneQueries {
					t.Fatalf("SQL count for 1/50 rows: %d/%d, want 3/3", oneQueries, fiftyQueries)
				}
				for _, sql := range logger.all() {
					if strings.Contains(sql, "clients") && !strings.Contains(sql, "GROUP BY") {
						t.Fatalf("non-aggregate client query on list: %s", sql)
					}
				}
				if len(one.Items) != 1 || len(fifty.Items) != 50 || one.Total != 55 || one.TotalAll != 55 ||
					!reflect.DeepEqual(one.Types, []string{"direct", "shadowsocks", "shadowtls", "vless"}) || one.NextCursor == "" {
					t.Fatalf("unexpected bounded pages: first=%+v rows50=%d", one, len(fifty.Items))
				}
				first := one.Items[0]
				if first.ID != inbounds[0].Id || first.Tag != "Alpha_1" || first.Listen != "2001:db8::7" ||
					first.ListenPort == nil || *first.ListenPort != 443 || first.TLSID != tls.Id || first.TLSName != tls.Name ||
					first.UserCount == nil || *first.UserCount != int64(len(names)) || first.ProxyProtocol == nil || first.Online {
					t.Fatalf("unexpected row projection: %+v", first)
				}
				cursorPage := page("limit=5&cursor=" + url.QueryEscape(fifty.NextCursor))
				offsetPage := page("limit=50&page=2")
				if len(cursorPage.Items) != 5 || cursorPage.NextCursor != "" || !reflect.DeepEqual(cursorPage.Items, offsetPage.Items) {
					t.Fatalf("cursor/offset mismatch: %+v / %+v", cursorPage, offsetPage)
				}
				for i, row := range cursorPage.Items {
					capable := i == 1 || i == 3
					if (row.UserCount != nil) != capable || (capable && *row.UserCount != 1) {
						t.Fatalf("user capability/count for %s: %v", row.Tag, row.UserCount)
					}
				}
				if zero := fifty.Items[1].UserCount; zero == nil || *zero != 0 {
					t.Fatalf("zero-member capability lost: %v", zero)
				}
				desc := page("limit=1&order=desc")
				if len(desc.Items) != 1 || desc.Items[0].Tag != "disabled-direct" {
					t.Fatalf("descending page=%+v", desc)
				}
				if next := page("limit=1&order=desc&cursor=" + desc.NextCursor); len(next.Items) != 1 || next.Items[0].Tag != "ss-unmanaged" {
					t.Fatalf("descending cursor=%+v", next)
				}
				for query, count := range map[string]int64{
					"q=ALPHA_": 1, "q=SHADOWTLS": 2, "q=DB8%3A%3A": 1, "type=shadowsocks&state=on": 2, "state=off": 1,
				} {
					filtered := page(query)
					if filtered.Total != count || filtered.TotalAll != 55 || !reflect.DeepEqual(filtered.Types, one.Types) {
						t.Fatalf("%s: %+v", query, filtered)
					}
				}

				clientsPath := func(id uint) string { return fmt.Sprintf("/inbounds/%d/clients", id) }
				primary := clientsPath(inbounds[0].Id)
				var members, rest, numbered service.InboundClientsResponse
				read(primary, &members)
				if len(logger.all()) != 3 || members.Total != 23 || !members.UserCapable || len(members.Items) != 20 || members.NextCursor == "" {
					t.Fatalf("first member page: %+v, SQL=%d", members, len(logger.all()))
				}
				read(primary+"?cursor="+members.NextCursor, &rest)
				read(primary+"?page=2", &numbered)
				if len(rest.Items) != 3 || rest.NextCursor != "" || !reflect.DeepEqual(rest, numbered) {
					t.Fatalf("last member page: %+v / %+v", rest, numbered)
				}
				for i, item := range append(members.Items, rest.Items...) {
					if item.ID != clients[i].Id || item.Name != names[i] {
						t.Fatalf("member %d not in legacy order: %+v", i, item)
					}
				}
				var empty service.InboundClientsResponse
				read(clientsPath(inbounds[1].Id), &empty)
				if !empty.UserCapable || empty.Total != 0 || len(empty.Items) != 0 {
					t.Fatalf("empty capable inbound: %+v", empty)
				}
				read(clientsPath(inbounds[50].Id), &empty)
				if empty.UserCapable || empty.Total != 0 || len(empty.Items) != 0 {
					t.Fatalf("unsupported inbound: %+v", empty)
				}
				for _, path := range []string{
					"/inbounds/page?cursor=bad", "/inbounds/page?limit=51", "/inbounds/page?page=2&cursor=" + one.NextCursor,
					"/inbounds/page?state=unknown", "/inbounds/page?order=desc&cursor=" + one.NextCursor,
					primary + "?cursor=" + one.NextCursor, clientsPath(inbounds[1].Id) + "?cursor=" + members.NextCursor,
					"/inbounds/0/clients", "/inbounds/999999/clients",
				} {
					msg, _ := get(path)
					obj, _ := msg.Obj.(map[string]any)
					if msg.Success || obj["code"] == nil {
						t.Fatalf("expected structured error: %s", path)
					}
				}
				msg, raw := get(fmt.Sprintf("/inbounds?id=%d", inbounds[0].Id))
				if !msg.Success || !strings.Contains(string(raw), "inbound-secret") || !strings.Contains(string(raw), "hidden.example") {
					t.Fatal("authenticated legacy edit detail lost its full options")
				}
				msg, _ = get("/inbounds")
				if !msg.Success {
					t.Fatal("legacy inbound list failed")
				}
				var legacy struct{ Inbounds []struct{ Users []string } }
				raw, _ = json.Marshal(msg.Obj)
				if err := json.Unmarshal(raw, &legacy); err != nil || len(legacy.Inbounds) != 55 || !reflect.DeepEqual(legacy.Inbounds[0].Users, names) {
					t.Fatal("legacy full member list differs from paged membership")
				}
			})
		}

		for _, path := range []string{"/inbounds/page", fmt.Sprintf("/inbounds/%d/clients", inbounds[0].Id)} {
			for _, base := range []string{"/api", "/apiv2"} {
				status, _, _, _ := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+base+path, "", "", "", true)
				if status != http.StatusUnauthorized {
					t.Fatalf("anonymous read of %s%s returned %d", base, path, status)
				}
			}
		}
		if entered, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !entered {
			t.Fatal(reason)
		}
		t.Cleanup(service.DatabaseSwitchFence.EndSwitch)
		logger.reset()
		_, _, cookieMsg, _ := iv6Req(t, panel, http.MethodGet, srv.URL+"/api/inbounds/page", "", "", "", true)
		_, _, tokenMsg, _ := iv6Req(t, srv.Client(), http.MethodGet, fmt.Sprintf("%s/apiv2/inbounds/%d/clients", srv.URL, inbounds[0].Id), token, "", "", false)
		if cookieMsg.Success || tokenMsg.Success || len(logger.all()) != 0 {
			t.Fatal("database switch did not fence both inbound readers before SQL")
		}
	})
}
