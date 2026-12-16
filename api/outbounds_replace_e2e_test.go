package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// TestReplaceOutboundsAPI covers the token route and the atomic batch update:
// the response includes the refreshed, flattened outbound list and keeps the
// original type/tag.
func TestReplaceOutboundsAPI(t *testing.T) {
	srv, token, _ := apiv2TestServer(t)
	db := database.GetDB()
	for _, row := range []model.Outbound{
		{Type: "socks", Tag: "socks-a", Options: json.RawMessage(`{"server":"192.0.2.1","server_port":1080,"version":"5"}`)},
		{Type: "http", Tag: "http-b", Options: json.RawMessage(`{"server":"192.0.2.2","server_port":8080,"tls":{"enabled":true}}`)},
	} {
		row := row
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	body := map[string]any{"items": []map[string]any{
		{"tag": "http-b", "server": "192.0.2.61", "server_port": 8080, "username": "user-b", "password": "pass:b"},
		{"tag": "socks-a", "server": "192.0.2.66", "server_port": 9873, "username": "user-a", "password": "pass-a"},
	}}
	payload, _ := json.Marshal(body)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/apiv2/replaceOutbounds", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var msg struct {
		Success bool   `json:"success"`
		Msg     string `json:"msg"`
		Obj     struct {
			Saved     int              `json:"saved"`
			Applied   bool             `json:"applied"`
			Warning   string           `json:"warning"`
			Outbounds []map[string]any `json:"outbounds"`
		} `json:"obj"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatal(err)
	}
	if !msg.Success || msg.Obj.Saved != 2 {
		t.Fatalf("response = %+v", msg)
	}
	if msg.Obj.Applied || msg.Obj.Warning == "" {
		t.Fatalf("core is not expected in this test: %+v", msg.Obj)
	}
	var stored model.Outbound
	if err := db.Where("tag = ?", "http-b").First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	var options map[string]json.RawMessage
	_ = json.Unmarshal(stored.Options, &options)
	var server string
	_ = json.Unmarshal(options["server"], &server)
	if server != "192.0.2.61" {
		t.Fatalf("server = %q", server)
	}
	if stored.Type != "http" || stored.Tag != "http-b" {
		t.Fatalf("identity changed: %+v", stored)
	}
}

func TestReplaceOutboundsSummaryResponseBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		for _, row := range []model.Outbound{
			{Type: "socks", Tag: "selected", Options: json.RawMessage(`{"server":"192.0.2.10","server_port":1080,"version":"5"}`)},
			{Type: "http", Tag: "untouched", Options: json.RawMessage(`{"server":"192.0.2.11","server_port":8080,"password":"unrelated-replace-secret"}`)},
		} {
			if err := db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
		}
		rec := &outboundSaveSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		t.Cleanup(func() { db.Logger = previousLogger })
		for _, auth := range []struct {
			name   string
			path   string
			client *http.Client
			token  string
		}{
			{"cookie", "/api", panel, ""},
			{"token", "/apiv2", srv.Client(), token},
		} {
			t.Run(auth.name, func(t *testing.T) {
				post := func(body string) (int, Msg, []byte) {
					t.Helper()
					status, _, msg, raw := iv6Req(t, auth.client, http.MethodPost, srv.URL+auth.path+"/replaceOutbounds", auth.token, "", body, auth.token == "")
					return status, msg, raw
				}
				server := "192.0.2.25"
				if auth.token != "" {
					server = "192.0.2.26"
				}
				item := `{"tag":"selected","server":"` + server + `","server_port":2080,"username":"replace-user","password":"selected-replace-secret"}`
				for _, mode := range []string{`"unknown"`, `""`, `null`, `false`} {
					rec.reset()
					_, msg, _ := post(`{"items":[` + item + `],"response":` + mode + `}`)
					if msg.Success || strings.TrimSpace(msg.Msg) != "replaceOutbounds: unsupported response mode" || len(rec.all()) != 0 {
						t.Fatalf("invalid mode %s returned success=%v msg=%q after %d SQL statements", mode, msg.Success, msg.Msg, len(rec.all()))
					}
				}

				rec.reset()
				status, msg, raw := post(`{"items":[` + item + `],"response":"summary"}`)
				obj, ok := msg.Obj.(map[string]any)
				if status != http.StatusOK || !msg.Success || !ok || len(obj) != 3 || obj["saved"] != float64(1) || obj["applied"] != false || obj["warning"] != "configuration saved, but the core is not available" {
					t.Fatalf("unexpected compact result status=%d success=%v keys=%d", status, msg.Success, len(obj))
				}
				if rec.fullOutboundRead() {
					t.Fatal("compact replacement read the entire outbound table")
				}
				for _, word := range []string{`"outbounds"`, "192.0.2.", "replace-secret", "replace-user", "selected", "untouched"} {
					if strings.Contains(string(raw), word) {
						t.Fatalf("compact replacement response leaked %q", word)
					}
				}
				var stored model.Outbound
				if err := db.Where("tag = ?", "selected").Take(&stored).Error; err != nil {
					t.Fatal(err)
				}
				var options map[string]any
				if err := json.Unmarshal(stored.Options, &options); err != nil {
					t.Fatal(err)
				}
				if options["server"] != server || options["server_port"] != float64(2080) || options["version"] != "5" || options["password"] != "selected-replace-secret" {
					t.Fatal("compact response did not persist the requested change in place")
				}

				rec.reset()
				status, msg, raw = post(`{"items":[` + item + `]}`)
				if status != http.StatusOK || !msg.Success || !rec.fullOutboundRead() || !strings.Contains(string(raw), `"outbounds"`) || !strings.Contains(string(raw), "unrelated-replace-secret") {
					t.Fatal("legacy replacement lost its full-list response")
				}
			})
		}
	})
}
