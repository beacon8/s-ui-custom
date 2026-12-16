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

func TestTlsPageAndSaveBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		items := []model.Tls{
			{Name: "First", Server: json.RawMessage(`{"server_name":"one.example","certificate_provider":"offpage","certificate":"inline"}`), Client: json.RawMessage(`{"alpn":["h2"]}`)},
			{Name: "Second", Server: json.RawMessage(`{"certificate_provider":"offpage"}`), Client: json.RawMessage(`{}`)},
			{Name: "Third", Server: json.RawMessage(`{}`), Client: json.RawMessage(`{}`)},
		}
		if err := db.Create(&items).Error; err != nil {
			t.Fatal(err)
		}
		inbounds := []model.Inbound{
			{Tag: "first-in", Type: "mixed", TlsId: items[0].Id, OutJson: json.RawMessage(`{"secret":"inbound-secret"}`), Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":24444}`)},
			{Tag: "second-in", Type: "mixed", TlsId: items[1].Id},
		}
		if err := db.Create(&inbounds).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Client{Name: "legacy-client"}).Error; err != nil {
			t.Fatal(err)
		}
		recorder := &outboundSaveSQLLogger{}
		previous := db.Logger
		db.Logger = recorder
		t.Cleanup(func() { db.Logger = previous })

		assertBounded := func(t *testing.T, wantLinks bool) {
			t.Helper()
			links := 0
			for _, sql := range recorder.all() {
				sql = strings.NewReplacer(`"`, "", "`", "").Replace(strings.ToLower(sql))
				if !strings.HasPrefix(sql, "select") {
					continue
				}
				for _, table := range []string{"clients", "outbounds", "users"} {
					if strings.Contains(sql, " from "+table) {
						t.Errorf("unexpected resource read: %s", sql)
					}
				}
				if strings.Contains(sql, " from inbounds") && !strings.Contains(sql, "count(") {
					// The existing write transaction needs full matching rows to rebuild links.
					if !wantLinks && (strings.Contains(sql, " where tls_id = ") || strings.Contains(sql, " where id in ")) {
						continue
					}
					links++
					if !strings.Contains(sql, "select id,tls_id,tag") || !strings.Contains(sql, "where tls_id in") {
						t.Errorf("unbounded inbound projection: %s", sql)
					}
				}
				if strings.Contains(sql, " from tls") && !strings.Contains(sql, "count(") && !strings.Contains(sql, " limit ") && (wantLinks || !strings.Contains(sql, " where tls.id = ")) {
					t.Errorf("unbounded TLS read: %s", sql)
				}
			}
			if (wantLinks && links != 1) || (!wantLinks && links != 0) {
				t.Errorf("got %d association reads, expected one batched read only for a TLS page", links)
			}
		}

		for _, auth := range []struct {
			name, path, token string
			client            *http.Client
			cookie            bool
		}{
			{"cookie", "/api", "", panel, true},
			{"token", "/apiv2", token, srv.Client(), false},
		} {
			t.Run(auth.name, func(t *testing.T) {
				base := srv.URL + auth.path
				get := func(path string) (int, Msg, []byte) {
					status, _, msg, raw := iv6Req(t, auth.client, http.MethodGet, base+path, auth.token, "", "", auth.cookie)
					return status, msg, raw
				}
				recorder.reset()
				status, msg, raw := get("/tls/page?limit=1&q=ONE.EXAMPLE")
				var got service.TlsPageResponse
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("TLS page status=%d body=%s", status, raw)
				}
				iv5DecodeObj(t, msg, &got)
				if got.Total != 1 || len(got.Items) != 1 || got.Items[0].Id != items[0].Id || !strings.Contains(string(got.Items[0].Server), "inline") || !strings.Contains(string(got.Items[0].Client), "h2") || len(got.Inbounds) != 1 || got.Inbounds[0].Tag != "first-in" || strings.Contains(string(raw), "inbound-secret") {
					t.Fatalf("unexpected TLS page: %s", raw)
				}
				assertBounded(t, true)

				recorder.reset()
				status, msg, raw = get("/tls/page?limit=1&page=2&q=offpage")
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("second TLS page: %s", raw)
				}
				iv5DecodeObj(t, msg, &got)
				if got.Total != 2 || len(got.Items) != 1 || got.Items[0].Id != items[1].Id || len(got.Inbounds) != 1 || got.Inbounds[0].Tag != "second-in" {
					t.Fatalf("wrong second TLS page: %s", raw)
				}
				assertBounded(t, true)

				recorder.reset()
				status, msg, raw = get("/tls/page?limit=2&q=offpage")
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("batch TLS page: %s", raw)
				}
				iv5DecodeObj(t, msg, &got)
				if len(got.Items) != 2 || len(got.Inbounds) != 2 {
					t.Fatalf("wrong batch TLS page: %s", raw)
				}
				assertBounded(t, true)

				recorder.reset()
				status, msg, raw = get("/tls/page?name=Second&limit=1")
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("TLS name lookup: %s", raw)
				}
				iv5DecodeObj(t, msg, &got)
				if got.Total != 1 || len(got.Items) != 0 || len(got.Inbounds) != 0 {
					t.Fatalf("name lookup fetched TLS content: %s", raw)
				}
				assertBounded(t, false)

				recorder.reset()
				status, msg, raw = get("/tls/providerUsage?tag%5B%5D=offpage")
				usage := map[string]int{}
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("provider usage: %s", raw)
				}
				iv5DecodeObj(t, msg, &usage)
				if usage["offpage"] != 2 {
					t.Fatalf("provider usage missed off-page references: %s", raw)
				}
				assertBounded(t, false)
				_, msg, raw = get("/tls/page?limit=101")
				if msg.Success {
					t.Fatalf("accepted an excessive page limit: %s", raw)
				}

				postForm := func(form url.Values) Msg {
					t.Helper()
					req, err := http.NewRequest(http.MethodPost, base+"/save", strings.NewReader(form.Encode()))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					if auth.cookie {
						req.Header.Set("Origin", srv.URL)
					} else {
						req.Header.Set("Token", auth.token)
					}
					resp, err := auth.client.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()
					var msg Msg
					if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil || resp.StatusCode != http.StatusOK {
						t.Fatalf("save status=%d decode error=%v", resp.StatusCode, err)
					}
					return msg
				}

				post := func(action, response, data string) Msg {
					return postForm(url.Values{"object": {"tls"}, "action": {action}, "response": {response}, "data": {data}})
				}
				for _, tc := range []struct{ object, action, response, initUsers string }{
					{"outbounds", "new", "tlsSaved", ""},
					{"tls", "set", "tlsSaved", ""},
					{"tls", "new", "tlsSaved", "1"},
					{"tls", "new", "saved", ""},
					{"tls", "new", "settings", ""},
					{"tls", "new", "summary", ""},
				} {
					recorder.reset()
					msg := postForm(url.Values{"object": {tc.object}, "action": {tc.action}, "response": {tc.response}, "initUsers": {tc.initUsers}, "data": {`{"name":"must-not-save","server":{},"client":{}}`}})
					if msg.Success || len(recorder.all()) != 0 {
						t.Errorf("invalid save mode reached storage: %+v response=%+v statements=%d", tc, msg, len(recorder.all()))
					}
				}

				assertSaved := func(msg Msg) {
					t.Helper()
					if !msg.Success {
						t.Fatalf("small TLS save: %+v", msg)
					}
					ack := map[string]bool{}
					iv5DecodeObj(t, msg, &ack)
					if len(ack) != 1 || !ack["saved"] {
						t.Fatalf("save acknowledgement leaked payload or apply state: %+v", msg)
					}
					assertBounded(t, false)
				}

				recorder.reset()
				assertSaved(post("new", "tlsSaved", `{"name":"compact-created","server":{},"client":{}}`))
				var created model.Tls
				if err := db.Where("name = ?", "compact-created").First(&created).Error; err != nil {
					t.Fatalf("compact TLS create did not persist: %v", err)
				}
				recorder.reset()
				assertSaved(post("del", "tlsSaved", fmt.Sprint(created.Id)))
				var remaining int64
				if err := db.Model(&model.Tls{}).Where("id = ?", created.Id).Count(&remaining).Error; err != nil || remaining != 0 {
					t.Fatalf("compact TLS delete left %d records: %v", remaining, err)
				}
				recorder.reset()
				assertSaved(post("edit", "tlsSaved", fmt.Sprintf(`{"id":%d,"name":%q,"server":{"enabled":false,"server_name":"one.example","certificate_provider":"offpage","certificate":"inline"},"client":{"alpn":["h2"]}}`, items[0].Id, "saved-"+auth.name)))
				var linked model.Inbound
				if err := db.First(&linked, inbounds[0].Id).Error; err != nil || !strings.Contains(string(linked.OutJson), "one.example") {
					t.Fatalf("TLS edit did not rebuild the associated inbound: out_json=%s err=%v", linked.OutJson, err)
				}
				recorder.reset()
				msg = post("del", "tlsSaved", fmt.Sprint(items[0].Id))
				if msg.Success || !strings.Contains(msg.Msg, "tls in use") {
					t.Fatalf("deleting a referenced TLS should fail: %+v", msg)
				}
				assertBounded(t, false)

				msg = post("new", "", `{"name":"legacy-created","server":{},"client":{}}`)
				var legacy map[string]json.RawMessage
				if !msg.Success {
					t.Fatalf("legacy TLS save: %+v", msg)
				}
				iv5DecodeObj(t, msg, &legacy)
				if legacy["tls"] == nil || !strings.Contains(string(legacy["clients"]), "legacy-client") || legacy["inbounds"] == nil {
					t.Fatalf("legacy TLS response changed: %+v", msg)
				}
			})
		}
		for _, prefix := range []string{"/api", "/apiv2"} {
			status, _, _, _ := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+prefix+"/tls/page", "", "", "", prefix == "/api")
			if status != http.StatusUnauthorized {
				t.Errorf("anonymous TLS GET %s returned %d", prefix, status)
			}
		}
	})
}
