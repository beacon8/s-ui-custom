package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestSettingsSaveResponseOptInBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		inbound := model.Inbound{
			Type: "vless", Tag: "prefix-inbound", Options: json.RawMessage(`{"listen_port":443}`),
			Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"example.com"}`),
		}
		if err := db.Create(&inbound).Error; err != nil {
			t.Fatal(err)
		}
		const name = "settings-response-client"
		const remark = "settings-response-remark"
		const uuid = "8b5e6d3c-3f3e-4c1a-9b1e-2b8a4f6f0a11"
		client := model.Client{
			Enable: true, Name: name, Remark: remark,
			Config:   json.RawMessage(fmt.Sprintf(`{"vless":{"name":%q,"uuid":%q}}`, name, uuid)),
			Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id)), Links: json.RawMessage(`[]`),
		}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
			t.Fatal(err)
		}

		rec := &outboundSaveSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		t.Cleanup(func() { db.Logger = previousLogger })
		post := func(t *testing.T, base string, form url.Values) outboundSaveEnvelope {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, srv.URL+base+"/save", strings.NewReader(form.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			httpClient := srv.Client()
			if base == "/api" {
				req.Header.Set("Origin", srv.URL)
				httpClient = panel
			} else {
				req.Header.Set("Token", token)
			}
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			var env struct {
				Success bool            `json:"success"`
				Msg     string          `json:"msg"`
				Obj     json.RawMessage `json:"obj"`
			}
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("decode settings save status=%d: %v", resp.StatusCode, err)
			}
			return outboundSaveEnvelope{status: resp.StatusCode, raw: raw, success: env.Success, msg: env.Msg, objRaw: env.Obj}
		}
		fullClientRead := func() bool {
			for _, sql := range rec.all() {
				sql = strings.ToLower(strings.NewReplacer(`"`, "", "`", "").Replace(strings.TrimSpace(sql)))
				if strings.HasPrefix(sql, "select ") && strings.Contains(sql+" ", " from clients ") &&
					!strings.Contains(sql, " where ") && !strings.Contains(sql, " limit ") {
					return true
				}
			}
			return false
		}
		for _, tc := range []struct {
			name, base, response, prefix string
		}{
			{"compact-cookie", "/api", "settings", "false"},
			{"compact-token", "/apiv2", "settings", "true"},
			{"legacy-cookie", "/api", "", "false"},
			{"legacy-token", "/apiv2", "", "true"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				form := url.Values{"object": {"settings"}, "action": {"set"},
					"data": {fmt.Sprintf(`{"subRemarkPrefix":%q}`, tc.prefix)}}
				if tc.response != "" {
					form.Set("response", tc.response)
				}
				rec.reset()
				env := post(t, tc.base, form)
				if env.status != http.StatusOK || !env.success {
					t.Fatalf("settings save status=%d success=%v msg=%q", env.status, env.success, env.msg)
				}
				var obj map[string]json.RawMessage
				var settings map[string]string
				if err := json.Unmarshal(env.objRaw, &obj); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(obj["settings"], &settings); err != nil || settings["subRemarkPrefix"] != tc.prefix {
					t.Fatalf("saved prefix=%q err=%v, want %q", settings["subRemarkPrefix"], err, tc.prefix)
				}
				if tc.response == "settings" {
					if len(obj) != 1 || fullClientRead() || strings.Contains(string(env.raw), name) || strings.Contains(string(env.raw), uuid) {
						t.Fatalf("settings-only response included client data or read client list: object keys=%d full read=%v", len(obj), fullClientRead())
					}
				} else if len(obj) != 2 || !strings.Contains(string(obj["clients"]), name) || !fullClientRead() {
					t.Fatal("legacy prefix save lost its client list contract")
				}

				_, msg := doClientResourceReq(t, srv.Client(), http.MethodGet, fmt.Sprintf("%s/apiv2/clients/%d", srv.URL, client.Id), token, "", false)
				detail, err := json.Marshal(msg.Obj)
				if err != nil || !msg.Success || !strings.Contains(string(detail), "vless://") ||
					strings.Contains(string(detail), remark+"-prefix-inbound") != (tc.prefix == "true") {
					t.Fatalf("client detail did not reflect saved remark prefix %q", tc.prefix)
				}
			})
		}

		for _, tc := range []struct{ object, action, response, initUsers string }{
			{"config", "set", "settings", ""},
			{"settings", "edit", "settings", ""},
			{"settings", "set", "settings", "1"},
			{"settings", "set", "invalid", ""},
		} {
			rec.reset()
			env := post(t, "/api", url.Values{"object": {tc.object}, "action": {tc.action}, "response": {tc.response},
				"initUsers": {tc.initUsers}, "data": {`{"subRemarkPrefix":"false"}`}})
			if env.success || fullClientRead() || len(rec.all()) != 0 {
				t.Fatalf("invalid settings response parameters reached storage: %+v", tc)
			}
		}
	})
}
