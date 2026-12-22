package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

func iv6JSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func iv6Req(t *testing.T, client *http.Client, method, target, token, idemKey, body string, panel bool) (int, http.Header, Msg, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return resp.StatusCode, resp.Header, msg, raw
}

func iv6Multipart(t *testing.T, client *http.Client, srvURL, token, path, filename string, data []byte, panel bool) (int, Msg, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("backup", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srvURL+path, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", srvURL)
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("multipart %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return resp.StatusCode, msg, raw
}

func iv6CreateClient(t *testing.T, client *http.Client, srvURL, base, token string, panel bool, body string) (uint, Msg, []byte) {
	t.Helper()
	status, _, msg, raw := iv6Req(t, client, http.MethodPost, srvURL+base+"/clients", token, "", body, panel)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("create client status=%d body=%s", status, raw)
	}
	var obj struct {
		ID uint `json:"id"`
	}
	iv5DecodeObj(t, msg, &obj)
	if obj.ID == 0 {
		t.Fatalf("create client returned no id: %s", raw)
	}
	return obj.ID, msg, raw
}

func iv6ObjMap(t *testing.T, msg Msg) map[string]any {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode obj %s: %v", raw, err)
	}
	return out
}

func iv6ErrorCode(t *testing.T, msg Msg) string {
	t.Helper()
	obj, _ := msg.Obj.(map[string]any)
	if obj == nil {
		raw, _ := json.Marshal(msg.Obj)
		_ = json.Unmarshal(raw, &obj)
	}
	code, _ := obj["code"].(string)
	return code
}

func iv6RevisionNum(t *testing.T, revision string) int64 {
	t.Helper()
	if !strings.HasPrefix(revision, "r") || len(revision) < 2 {
		t.Fatalf("bootstrap revision = %q, want r<changes id>", revision)
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(revision, "r"), 10, 64)
	if err != nil {
		t.Fatalf("bootstrap revision = %q: %v", revision, err)
	}
	return n
}

func iv6Bootstrap(t *testing.T, client *http.Client, srvURL, base, token string, panel bool) (string, map[string]any) {
	t.Helper()
	status, _, msg, raw := iv6Req(t, client, http.MethodGet, srvURL+base+"/clients/bootstrap", token, "", "", panel)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("bootstrap status=%d body=%s", status, raw)
	}
	obj := iv6ObjMap(t, msg)
	rev, _ := obj["revision"].(string)
	for _, forbidden := range []string{"clients", "outbounds", "onlines", "inbounds", "config"} {
		if _, ok := obj[forbidden]; ok {
			t.Fatalf("bootstrap leaked %q: %s", forbidden, raw)
		}
	}
	for _, key := range []string{"revision", "maintenance", "subURI", "enableTraffic", "os"} {
		if _, ok := obj[key]; !ok {
			t.Fatalf("bootstrap missing %q: %s", key, raw)
		}
	}
	iv6RevisionNum(t, rev)
	return rev, obj
}

func iv6SeedBase(t *testing.T, db *gorm.DB) (map[string]uint, map[string]uint) {
	t.Helper()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	tls := &model.Tls{
		Id: 5, Name: "v6-tls",
		Server: json.RawMessage(`{"enabled":true,"server_name":"tls-v6.example","alpn":["h2"]}`),
		Client: json.RawMessage(`{"enabled":true,"server_name":"tls-v6.example"}`),
	}
	if err := db.Create(tls).Error; err != nil {
		t.Fatalf("seed tls: %v", err)
	}
	inbounds := []*model.Inbound{
		{Id: 12, Type: "vless", Tag: "v6-in-c", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"c.example","server_port":443,"remark":"edge-c"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"v6-in-c","server":"c.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v6.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`)},
		{Id: 10, Type: "vless", Tag: "v6-in-a", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"a.example","server_port":443,"remark":"edge-a"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"v6-in-a","server":"a.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v6.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`)},
		{Id: 11, Type: "trojan", Tag: "v6-in-b", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"b.example","server_port":8443,"remark":"edge-b"}]`),
			OutJson: json.RawMessage(`{"type":"trojan","tag":"v6-in-b","server":"b.example","server_port":8443,"tls":{"enabled":true,"server_name":"tls-v6.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":8443}`)},
	}
	for _, inbound := range inbounds {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatalf("seed inbound %d: %v", inbound.Id, err)
		}
	}
	var direct model.Outbound
	if err := db.Where("tag = ?", "direct").FirstOrCreate(&direct, model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatalf("seed direct outbound: %v", err)
	}
	outboundDefs := []*model.Outbound{
		{Type: "socks", Tag: "v6-managed-1", Options: json.RawMessage(`{"server":"198.51.100.10","server_port":1080}`)},
		{Type: "socks", Tag: "v6-managed-2", Options: json.RawMessage(`{"server":"198.51.100.11","server_port":1081}`)},
		{Type: "socks", Tag: "v6-manual-out", Options: json.RawMessage(`{"server":"198.51.100.20","server_port":2080}`)},
	}
	for _, outbound := range outboundDefs {
		if err := db.Create(outbound).Error; err != nil {
			t.Fatalf("seed outbound %s: %v", outbound.Tag, err)
		}
	}
	if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "config", Value: `{"route":{"final":"direct","rules":[{"action":"sniff"},{"auth_user":["v6-manual"],"action":"route","outbound":"v6-manual-out"}]}}`}).Error; err != nil {
		t.Fatal(err)
	}
	inboundMap := map[string]uint{"v6-in-c": 12, "v6-in-a": 10, "v6-in-b": 11}
	outboundMap := map[string]uint{"direct": direct.Id}
	for _, outbound := range outboundDefs {
		outboundMap[outbound.Tag] = outbound.Id
	}
	return inboundMap, outboundMap
}

func TestIntegrationV604ClientAndDbAdminRoutesAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		service.InvalidateClientSelections()
		t.Cleanup(service.InvalidateClientSelections)
		srv, token, apiv2 := clientResourceServer(t)
		service.NewConfigService(core.NewCore())
		t.Cleanup(func() { service.NewConfigService(nil) })
		db := database.GetDB()
		inbounds, _ := iv6SeedBase(t, db)
		backend := db.Dialector.Name()
		panel := loginClientResource(t, srv)
		clientID, _, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, fmt.Sprintf(`{"name":"v6-route-client","enable":true,"group":"v6grp","inbounds":[%d,%d]}`, inbounds["v6-in-c"], inbounds["v6-in-a"]))

		var admin model.User
		if err := db.Where("username = ?", "admin").First(&admin).Error; err != nil {
			t.Fatal(err)
		}
		now := time.Now().Unix()
		expiredToken := "v6-expired-token-32-chars-0000!"
		revokedToken := "v6-revoked-token-32-chars-0000!"
		if err := db.Create(&model.Tokens{Token: expiredToken, Desc: "v6-expired", Expiry: now - 60, UserId: admin.Id}).Error; err != nil {
			t.Fatal(err)
		}
		revokedRow := &model.Tokens{Token: revokedToken, Desc: "v6-revoked", Expiry: now + 3600, UserId: admin.Id}
		if err := db.Create(revokedRow).Error; err != nil {
			t.Fatal(err)
		}
		apiv2.ReloadTokens()

		anon := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
		for _, tc := range []struct {
			method, path, body string
		}{
			{http.MethodGet, "/api/clients", ""},
			{http.MethodGet, "/api/load", ""},
			{http.MethodGet, "/api/clients/bootstrap", ""},
			{http.MethodGet, "/api/clients/options?kind=inbound", ""},
			{http.MethodGet, "/api/clients/page?limit=10", ""},
			{http.MethodGet, fmt.Sprintf("/api/clients/%d", clientID), ""},
			{http.MethodGet, "/api/clients/login", ""},
			{http.MethodGet, "/api/databaseAdmin", ""},
			{http.MethodPost, "/api/clients/runtime", `{"ids":[1]}`},
			{http.MethodPost, "/api/clients/selection", `{"filter":{}}`},
			{http.MethodPost, "/api/clients/batch", `{"target":{"ids":[1]},"action":"patch","params":{"remark":"x"}}`},
			{http.MethodPost, "/api/clients/export", `{"target":{"ids":[1]}}`},
			{http.MethodPost, fmt.Sprintf("/api/clients/%d/actions", clientID), `{"action":"resetUsage","params":{}}`},
			{http.MethodPost, "/api/restorePreview", ""},
		} {
			status, _, _, raw := iv6Req(t, anon, tc.method, srv.URL+tc.path, "", "", tc.body, true)
			if status != http.StatusUnauthorized {
				t.Fatalf("anonymous panel %s %s status=%d body=%s", tc.method, tc.path, status, raw)
			}
		}
		for _, badToken := range []string{"", "invalid-token", expiredToken} {
			for _, tc := range []struct {
				method, path, body string
			}{
				{http.MethodGet, "/apiv2/clients/page?limit=10", ""},
				{http.MethodGet, "/apiv2/clients/bootstrap", ""},
				{http.MethodGet, "/apiv2/clients/options?kind=inbound", ""},
				{http.MethodGet, "/apiv2/clients", ""},
				{http.MethodGet, "/apiv2/load", ""},
				{http.MethodGet, fmt.Sprintf("/apiv2/clients/%d", clientID), ""},
				{http.MethodGet, "/apiv2/clients/login", ""},
				{http.MethodGet, "/apiv2/databaseAdmin", ""},
				{http.MethodPost, "/apiv2/clients/runtime", `{"ids":[1]}`},
				{http.MethodPost, "/apiv2/clients/selection", `{"filter":{}}`},
				{http.MethodPost, "/apiv2/clients/batch", `{"target":{"ids":[1]},"action":"patch","params":{"remark":"x"}}`},
				{http.MethodPost, "/apiv2/clients/export", `{"target":{"ids":[1]}}`},
				{http.MethodPost, fmt.Sprintf("/apiv2/clients/%d/actions", clientID), `{"action":"resetUsage","params":{}}`},
				{http.MethodPost, "/apiv2/restorePreview", ""},
			} {
				status, _, _, raw := iv6Req(t, anon, tc.method, srv.URL+tc.path, badToken, "", tc.body, false)
				if status != http.StatusUnauthorized {
					t.Fatalf("token %q %s %s status=%d body=%s", badToken, tc.method, tc.path, status, raw)
				}
			}
		}
		// Valid real token succeeds; deleting its DB row and ReloadTokens revokes it immediately.
		status, _, msg, raw := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/clients/page?limit=10", token, "", "", false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("real loaded token page status=%d body=%s", status, raw)
		}
		if err := db.Delete(revokedRow).Error; err != nil {
			t.Fatal(err)
		}
		apiv2.ReloadTokens()
		for _, path := range []string{"/apiv2/clients/page?limit=10", "/apiv2/load", "/apiv2/databaseAdmin"} {
			status, _, _, raw := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+path, revokedToken, "", "", false)
			if status != http.StatusUnauthorized {
				t.Fatalf("revoked token %s status=%d body=%s", path, status, raw)
			}
		}

		for _, tc := range []struct {
			name  string
			cli   *http.Client
			base  string
			token string
			panel bool
		}{
			{"panel", panel, "/api", "", true},
			{"token", srv.Client(), "/apiv2", token, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Legacy routes remain intact and are not swallowed by new multi-segment routes.
				for _, path := range []string{"/clients", "/load"} {
					status, _, msg, raw := iv6Req(t, tc.cli, http.MethodGet, srv.URL+tc.base+path, tc.token, "", "", tc.panel)
					if status != http.StatusOK || !msg.Success {
						t.Fatalf("legacy %s status=%d body=%s", path, status, raw)
					}
					if !strings.Contains(string(raw), `"clients"`) {
						t.Fatalf("legacy %s missing clients: %s", path, raw)
					}
				}

				rev, boot := iv6Bootstrap(t, tc.cli, srv.URL, tc.base, tc.token, tc.panel)
				if rev == "" || boot["os"] == "" {
					t.Fatalf("bootstrap obj = %+v", boot)
				}

				status, _, msg, raw = iv6Req(t, tc.cli, http.MethodGet, srv.URL+tc.base+"/clients/options?kind=inbound&ids=12,10&limit=10", tc.token, "", "", tc.panel)
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("options inbound status=%d body=%s", status, raw)
				}
				var opts struct {
					Items []struct {
						Value any    `json:"value"`
						Label string `json:"label"`
					} `json:"items"`
					NextCursor string `json:"nextCursor"`
				}
				iv5DecodeObj(t, msg, &opts)
				if len(opts.Items) != 2 || opts.Items[0].Value != float64(12) || opts.Items[1].Value != float64(10) || opts.Items[0].Label != "v6-in-c" || opts.Items[1].Label != "v6-in-a" {
					t.Fatalf("options inbound obj = %+v", opts)
				}
				if _, hasCursor := iv6ObjMap(t, msg)["nextCursor"]; !hasCursor {
					t.Fatalf("options response missing nextCursor: %s", raw)
				}
				status, _, msg, raw = iv6Req(t, tc.cli, http.MethodGet, srv.URL+tc.base+"/clients/options?kind=group&q=v6grp&limit=10", tc.token, "", "", tc.panel)
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("options group status=%d body=%s", status, raw)
				}
				if !strings.Contains(string(raw), `"v6grp"`) {
					t.Fatalf("options group body=%s", raw)
				}

				status, _, msg, raw = iv6Req(t, tc.cli, http.MethodGet, srv.URL+tc.base+"/clients/page?limit=25&sort=id&order=asc&group=v6grp", tc.token, "", "", tc.panel)
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("page status=%d body=%s", status, raw)
				}
				pageObj := iv6ObjMap(t, msg)
				for _, key := range []string{"items", "total", "nextCursor", "sampledAt", "counts"} {
					if _, ok := pageObj[key]; !ok {
						t.Fatalf("page missing %q: %s", key, raw)
					}
				}
				if pageObj["total"] != float64(1) {
					t.Fatalf("page total = %v raw=%s", pageObj["total"], raw)
				}
				items, _ := pageObj["items"].([]any)
				if len(items) != 1 {
					t.Fatalf("page items = %v", pageObj["items"])
				}
				row, _ := items[0].(map[string]any)
				for _, forbidden := range []string{"config", "links", "uuid"} {
					if _, ok := row[forbidden]; ok {
						t.Fatalf("page row leaked %q: %s", forbidden, raw)
					}
				}
				if row["runtime"] != nil {
					t.Fatalf("page runtime must be explicit null: %s", raw)
				}
				for _, key := range []string{"id", "enable", "name", "group", "desc", "remark", "inbounds", "volume", "expiry", "up", "down", "totalUp", "totalDown", "createdAt", "onlineAt", "maxConns", "ipLimit", "upMbps", "downMbps", "outboundId", "outboundAddress", "runtime"} {
					if _, ok := row[key]; !ok {
						t.Fatalf("page row missing %q: %s", key, raw)
					}
				}
				inb, _ := row["inbounds"].([]any)
				if len(inb) != 2 || inb[0].(float64) != 12 || inb[1].(float64) != 10 {
					t.Fatalf("page inbounds order = %v", row["inbounds"])
				}

				status, _, msg, raw = iv6Req(t, tc.cli, http.MethodPost, srv.URL+tc.base+"/clients/runtime", tc.token, "", fmt.Sprintf(`{"ids":[%d,999999]}`, clientID), tc.panel)
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("runtime status=%d body=%s", status, raw)
				}
				var rt struct {
					SampledAt int64 `json:"sampledAt"`
					Items     []struct {
						ID        uint            `json:"id"`
						Runtime   *map[string]any `json:"runtime"`
						Up        int64           `json:"up"`
						Down      int64           `json:"down"`
						TotalUp   int64           `json:"totalUp"`
						TotalDown int64           `json:"totalDown"`
						OnlineAt  int64           `json:"onlineAt"`
					} `json:"items"`
				}
				iv5DecodeObj(t, msg, &rt)
				if rt.SampledAt < 1_000_000_000_000 || len(rt.Items) != 1 || rt.Items[0].ID != clientID || rt.Items[0].Runtime != nil {
					t.Fatalf("runtime obj = %+v raw=%s", rt, raw)
				}

				status, _, msg, raw = iv6Req(t, tc.cli, http.MethodGet, srv.URL+fmt.Sprintf("%s/clients/%d", tc.base, clientID), tc.token, "", "", tc.panel)
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("detail status=%d body=%s", status, raw)
				}
				if trimmed := strings.TrimSpace(string(raw)); !strings.Contains(trimmed, `"obj":{`) {
					t.Fatalf("detail obj must be an object: %s", raw)
				}
				detailObj := iv6ObjMap(t, msg)
				if detailObj["id"] != float64(clientID) || detailObj["name"] != "v6-route-client" {
					t.Fatalf("detail obj = %+v", detailObj)
				}
				if _, ok := detailObj["outboundId"]; !ok {
					t.Fatalf("detail missing outboundId: %s", raw)
				}
				for _, key := range []string{"config", "links", "inbounds"} {
					if _, ok := detailObj[key]; !ok {
						t.Fatalf("detail missing %q: %s", key, raw)
					}
				}
				detailInb, _ := detailObj["inbounds"].([]any)
				if len(detailInb) != 2 || detailInb[0].(float64) != 12 || detailInb[1].(float64) != 10 {
					t.Fatalf("detail inbounds = %v", detailObj["inbounds"])
				}

				status, _, msg, raw = iv6Req(t, tc.cli, http.MethodGet, srv.URL+tc.base+"/databaseAdmin", tc.token, "", "", tc.panel)
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("databaseAdmin status=%d body=%s", status, raw)
				}
				var adminStatus struct {
					Engine struct {
						Type      string `json:"type"`
						Connected bool   `json:"connected"`
						Database  string `json:"databaseName"`
					} `json:"engine"`
					Capacity struct {
						Clients int64 `json:"clients"`
					} `json:"capacity"`
				}
				iv5DecodeObj(t, msg, &adminStatus)
				if adminStatus.Engine.Type != backend || !adminStatus.Engine.Connected || adminStatus.Engine.Database == "" || adminStatus.Capacity.Clients < 1 {
					t.Fatalf("databaseAdmin status = %+v", adminStatus)
				}
				for _, forbidden := range []string{"SUI_DB_DSN", "password", token} {
					if strings.Contains(string(raw), forbidden) {
						t.Fatalf("databaseAdmin response leaked %q: %s", forbidden, raw)
					}
				}
			})
		}

		// Controlled preview of the current same-backend backup via both real auth routes.
		var backup bytes.Buffer
		manifest, err := database.BuildBackup(&backup, "")
		if err != nil {
			t.Fatalf("BuildBackup: %v", err)
		}
		if manifest.SchemaLayout != "s-ui-23" || len(manifest.Tables) != 25 || manifest.DBType != backend {
			t.Fatalf("current backup manifest = %+v", manifest)
		}
		for _, tc := range []struct {
			name  string
			cli   *http.Client
			base  string
			token string
			panel bool
		}{
			{"panel", panel, "/api", "", true},
			{"token", srv.Client(), "/apiv2", token, false},
		} {
			status, msg, raw := iv6Multipart(t, tc.cli, srv.URL, tc.token, tc.base+"/restorePreview", "v6-current.suibak", backup.Bytes(), tc.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s restorePreview status=%d body=%s", tc.name, status, raw)
			}
			var preview struct {
				UploadID      string                  `json:"uploadId"`
				Compatible    bool                    `json:"compatible"`
				CurrentDBType string                  `json:"currentDbType"`
				Manifest      database.BackupManifest `json:"manifest"`
			}
			iv5DecodeObj(t, msg, &preview)
			if preview.UploadID == "" || !preview.Compatible || preview.CurrentDBType != backend || preview.Manifest.SchemaLayout != "s-ui-23" || len(preview.Manifest.Tables) != 25 {
				t.Fatalf("%s preview = %+v raw=%s", tc.name, preview, raw)
			}
			uploadID := preview.UploadID
			t.Cleanup(func() { expirePendingRestore(uploadID) })
		}
		if backend == "sqlite" && os.Getenv("SUI_SCHEMA_FIXTURE_DIR") != "" {
			fixture := iv5Fixture(t, "01f-16.suibak", iv5Fixture16SHA)
			status, msg, raw := iv6Multipart(t, srv.Client(), srv.URL, token, "/apiv2/restorePreview", "legacy-16.suibak", fixture, false)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("token historical restorePreview status=%d body=%s", status, raw)
			}
			var preview struct {
				UploadID   string                  `json:"uploadId"`
				Compatible bool                    `json:"compatible"`
				Manifest   database.BackupManifest `json:"manifest"`
			}
			iv5DecodeObj(t, msg, &preview)
			if preview.UploadID == "" || !preview.Compatible || preview.Manifest.SchemaLayout != "" || len(preview.Manifest.Tables) != 16 {
				t.Fatalf("token historical preview = %+v raw=%s", preview, raw)
			}
			uploadID := preview.UploadID
			t.Cleanup(func() { expirePendingRestore(uploadID) })
		}
	})
}

func TestIntegrationV604WriteSeamsRevisionAndDependenciesDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		service.InvalidateClientSelections()
		t.Cleanup(service.InvalidateClientSelections)
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		inbounds, _ := iv6SeedBase(t, db)
		panel := loginClientResource(t, srv)

		maxChangesID := func() int64 {
			var id int64
			if err := db.Model(&model.Changes{}).Select("COALESCE(MAX(id), 0)").Scan(&id).Error; err != nil {
				t.Fatal(err)
			}
			return id
		}
		rev0, _ := iv6Bootstrap(t, panel, srv.URL, "/api", "", true)
		rev0N := iv6RevisionNum(t, rev0)

		// Create full explicit client: relation order [11,12,10] must survive, secrets are not echoed.
		createA := fmt.Sprintf(`{"name":"v6-write-a","enable":true,"volume":1024,"expiry":1900000000,"maxConns":9,"ipLimit":8,"upMbps":7,"downMbps":6,"desc":"dA","remark":"rA","group":"v6write","delayStart":true,"autoReset":true,"resetDays":3,"nextReset":1900000100,"inbounds":[%d,%d,%d],"links":[{"type":"external","remark":"ext","uri":"https://external.invalid/a"}]}`,
			inbounds["v6-in-b"], inbounds["v6-in-c"], inbounds["v6-in-a"])
		status, _, msg, raw := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients", "", "", createA, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("create A status=%d body=%s", status, raw)
		}
		var createObj struct {
			ID      uint           `json:"id"`
			Changes map[string]any `json:"changes"`
			Apply   struct {
				State string `json:"state"`
			} `json:"apply"`
		}
		iv5DecodeObj(t, msg, &createObj)
		idA := createObj.ID
		if idA == 0 || createObj.Apply.State != "pending" {
			t.Fatalf("create A obj = %+v raw=%s", createObj, raw)
		}
		if createObj.Changes["enable"] != true || createObj.Changes["maxConns"] != float64(9) || createObj.Changes["expiry"] != float64(1900000000) {
			t.Fatalf("create A changes = %+v", createObj.Changes)
		}
		if _, leaked := createObj.Changes["uuid"]; leaked {
			t.Fatalf("create A echoed uuid: %s", raw)
		}
		if _, leaked := createObj.Changes["config"]; leaked {
			t.Fatalf("create A echoed config: %s", raw)
		}
		chA, _ := createObj.Changes["inbounds"].([]any)
		if len(chA) != 3 || chA[0].(float64) != 11 || chA[1].(float64) != 12 || chA[2].(float64) != 10 {
			t.Fatalf("create A changes inbounds = %v", createObj.Changes["inbounds"])
		}
		var gotA model.Client
		if err := db.First(&gotA, idA).Error; err != nil {
			t.Fatal(err)
		}
		if !gotA.Enable || gotA.Volume != 1024 || gotA.Expiry != 1900000000 || gotA.MaxConns != 9 || gotA.IPLimit != 8 || gotA.UpMbps != 7 || gotA.DownMbps != 6 || gotA.Desc != "dA" || gotA.Remark != "rA" || !gotA.DelayStart || !gotA.AutoReset || gotA.ResetDays != 3 || gotA.NextReset != 1900000100 {
			t.Fatalf("create A DB row = %+v", gotA)
		}
		var rels []model.ClientInbound
		db.Where("client_id = ?", idA).Order("position ASC").Find(&rels)
		if len(rels) != 3 || rels[0].InboundId != 11 || rels[1].InboundId != 12 || rels[2].InboundId != 10 {
			t.Fatalf("create A relation order = %+v", rels)
		}
		uuidA, configA := gotA.UUID, append([]byte(nil), gotA.Config...)
		rev1, _ := iv6Bootstrap(t, panel, srv.URL, "/api", "", true)
		rev1N := iv6RevisionNum(t, rev1)
		if rev1N != maxChangesID() || rev1N <= rev0N {
			t.Fatalf("revision after create A = %s maxChanges=%d prev=%d", rev1, maxChangesID(), rev0N)
		}

		// Create minimal client: omitted fields default to false/zero and only provided fields echo.
		idB, createBMsg, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, `{"name":"v6-write-b","group":"v6write"}`)
		createBChanges, _ := iv6ObjMap(t, createBMsg)["changes"].(map[string]any)
		if _, ok := createBChanges["enable"]; ok {
			t.Fatalf("minimal create echoed omitted enable: %+v", createBChanges)
		}
		var gotB model.Client
		db.First(&gotB, idB)
		if gotB.Enable || gotB.Volume != 0 || gotB.Expiry != 0 || gotB.MaxConns != 0 || gotB.Group != "v6write" {
			t.Fatalf("minimal create defaults = %+v", gotB)
		}
		rev2, _ := iv6Bootstrap(t, panel, srv.URL, "/api", "", true)
		rev2N := iv6RevisionNum(t, rev2)
		if rev2N != maxChangesID() || rev2N <= rev1N {
			t.Fatalf("revision after create B = %s maxChanges=%d prev=%d", rev2, maxChangesID(), rev1N)
		}

		// PATCH only remark via token: omitted fields and credentials remain untouched; notRequired.
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPatch, srv.URL+fmt.Sprintf("/apiv2/clients/%d", idA), token, "", `{"remark":"rA2"}`, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("patch remark status=%d body=%s", status, raw)
		}
		var patchObj struct {
			Changes map[string]any `json:"changes"`
			Apply   struct {
				State string `json:"state"`
			} `json:"apply"`
		}
		iv5DecodeObj(t, msg, &patchObj)
		if patchObj.Apply.State != "notRequired" || len(patchObj.Changes) != 1 || patchObj.Changes["remark"] != "rA2" {
			t.Fatalf("patch remark obj = %+v raw=%s", patchObj, raw)
		}
		var afterRemark model.Client
		db.First(&afterRemark, idA)
		if afterRemark.UUID != uuidA || !bytes.Equal(afterRemark.Config, configA) || afterRemark.Remark != "rA2" || afterRemark.Volume != 1024 || afterRemark.Expiry != 1900000000 || afterRemark.MaxConns != 9 {
			t.Fatalf("patch remark changed omitted/credential fields: %+v", afterRemark)
		}
		rev3, _ := iv6Bootstrap(t, panel, srv.URL, "/api", "", true)
		rev3N := iv6RevisionNum(t, rev3)
		if rev3N != maxChangesID() || rev3N <= rev2N {
			t.Fatalf("revision after patch = %s maxChanges=%d prev=%d", rev3, maxChangesID(), rev2N)
		}

		// Explicit false/zero/empty/[] edit clears only submitted fields, keeps credentials.
		patchClear := `{"enable":false,"volume":0,"expiry":0,"maxConns":0,"ipLimit":0,"upMbps":0,"downMbps":0,"desc":"","group":"","remark":"","inbounds":[],"delayStart":false,"autoReset":false,"resetDays":0,"nextReset":0}`
		status, _, msg, raw = iv6Req(t, panel, http.MethodPatch, srv.URL+fmt.Sprintf("/api/clients/%d", idA), "", "", patchClear, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("patch clear status=%d body=%s", status, raw)
		}
		iv5DecodeObj(t, msg, &patchObj)
		if patchObj.Apply.State != "pending" || patchObj.Changes["enable"] != false || patchObj.Changes["maxConns"] != float64(0) || patchObj.Changes["desc"] != "" || patchObj.Changes["inbounds"] == nil {
			t.Fatalf("patch clear obj = %+v raw=%s", patchObj, raw)
		}
		var cleared model.Client
		db.First(&cleared, idA)
		if cleared.Enable || cleared.Volume != 0 || cleared.Expiry != 0 || cleared.MaxConns != 0 || cleared.IPLimit != 0 || cleared.UpMbps != 0 || cleared.DownMbps != 0 || cleared.Desc != "" || cleared.Group != "" || cleared.Remark != "" || cleared.DelayStart || cleared.AutoReset || cleared.ResetDays != 0 || cleared.NextReset != 0 {
			t.Fatalf("cleared client = %+v", cleared)
		}
		if cleared.UUID != uuidA || !bytes.Equal(cleared.Config, configA) {
			t.Fatalf("clearing fields mutated credentials: uuid %s config %s", cleared.UUID, cleared.Config)
		}
		var relCount int64
		db.Model(&model.ClientInbound{}).Where("client_id = ?", idA).Count(&relCount)
		if relCount != 0 {
			t.Fatalf("clearing inbounds left %d rows", relCount)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+fmt.Sprintf("/api/clients/%d", idA), "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("detail after clear status=%d body=%s", status, raw)
		}
		detailObj := iv6ObjMap(t, msg)
		if detailObj["uuid"] != uuidA || detailObj["maxConns"] != float64(0) || detailObj["enable"] != false {
			t.Fatalf("detail after clear = %+v", detailObj)
		}

		// Invalid scalar writes are rejected without mutating the row.
		for _, bad := range []struct {
			body, code string
		}{
			{`{"remark":null}`, "NULL_NOT_ALLOWED"},
			{`{"id":123}`, "INVALID_FIELD"},
			{`{"bogus":1}`, "INVALID_FIELD"},
		} {
			status, _, msg, raw := iv6Req(t, panel, http.MethodPatch, srv.URL+fmt.Sprintf("/api/clients/%d", idA), "", "", bad.body, true)
			if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != bad.code {
				t.Fatalf("invalid patch %s status=%d body=%s", bad.body, status, raw)
			}
		}

		// Batch target: frozen selection minus excluded client; late client untouched; relation order preserved.
		idC, _, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, fmt.Sprintf(`{"name":"v6-batch-c","enable":true,"expiry":1900000000,"volume":1073741824,"group":"v6batch","inbounds":[%d,%d]}`, inbounds["v6-in-c"], inbounds["v6-in-a"]))
		idD, _, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, fmt.Sprintf(`{"name":"v6-batch-d","enable":true,"expiry":1900000000,"group":"v6batch","inbounds":[%d,%d]}`, inbounds["v6-in-a"], inbounds["v6-in-c"]))
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/selection", token, "", `{"filter":{"group":"v6batch"}}`, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("selection status=%d body=%s", status, raw)
		}
		var sel struct {
			SelectionID string `json:"selectionId"`
			Count       int    `json:"count"`
			ExpiresAt   int64  `json:"expiresAt"`
		}
		iv5DecodeObj(t, msg, &sel)
		if sel.SelectionID == "" || sel.Count != 2 || sel.ExpiresAt <= 0 {
			t.Fatalf("selection obj = %+v raw=%s", sel, raw)
		}
		idE, _, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, `{"name":"v6-batch-e","enable":true,"group":"v6batch","inbounds":[11]}`)
		batchPatch := fmt.Sprintf(`{"target":{"selectionId":%q,"excludeIds":[%d]},"action":"patch","params":{"desc":"batch-desc","maxConns":0,"addInbounds":[%d]}}`, sel.SelectionID, idD, inbounds["v6-in-b"])
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/batch", token, "v6-batch-patch-1", batchPatch, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("batch patch status=%d body=%s", status, raw)
		}
		var batchObj struct {
			Matched int `json:"matched"`
			Changed int `json:"changed"`
			Apply   struct {
				State string `json:"state"`
			} `json:"apply"`
		}
		iv5DecodeObj(t, msg, &batchObj)
		if batchObj.Matched != 1 || batchObj.Changed != 1 || batchObj.Apply.State != "pending" {
			t.Fatalf("batch patch obj = %+v raw=%s", batchObj, raw)
		}
		var gotC, gotD, gotE model.Client
		db.First(&gotC, idC)
		db.First(&gotD, idD)
		db.First(&gotE, idE)
		if gotC.Desc != "batch-desc" || gotC.MaxConns != 0 || gotD.Desc != "" || gotE.Desc != "" {
			t.Fatalf("batch patch targets C=%+v D=%+v E=%+v", gotC, gotD, gotE)
		}
		db.Where("client_id = ?", idC).Order("position ASC").Find(&rels)
		if len(rels) != 3 || rels[0].InboundId != 12 || rels[1].InboundId != 10 || rels[2].InboundId != 11 {
			t.Fatalf("batch addInbounds order = %+v", rels)
		}
		db.Where("client_id = ?", idD).Order("position ASC").Find(&rels)
		if len(rels) != 2 || rels[0].InboundId != 10 || rels[1].InboundId != 12 {
			t.Fatalf("excluded D relations changed = %+v", rels)
		}
		db.Where("client_id = ?", idE).Order("position ASC").Find(&rels)
		if len(rels) != 1 || rels[0].InboundId != 11 {
			t.Fatalf("late E relations changed = %+v", rels)
		}

		// remove/add preserve remaining order and append new IDs.
		removeBody := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"removeInbounds":[%d]}}`, idC, inbounds["v6-in-a"])
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/batch", "", "v6-batch-remove-1", removeBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("batch remove status=%d body=%s", status, raw)
		}
		db.Where("client_id = ?", idC).Order("position ASC").Find(&rels)
		if len(rels) != 2 || rels[0].InboundId != 12 || rels[1].InboundId != 11 {
			t.Fatalf("remove order = %+v", rels)
		}
		addBody := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"addInbounds":[%d]}}`, idC, inbounds["v6-in-a"])
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/batch", token, "v6-batch-add-1", addBody, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("batch add status=%d body=%s", status, raw)
		}
		db.Where("client_id = ?", idC).Order("position ASC").Find(&rels)
		if len(rels) != 3 || rels[0].InboundId != 12 || rels[1].InboundId != 11 || rels[2].InboundId != 10 {
			t.Fatalf("append order = %+v", rels)
		}
		metaBody := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"meta-batch"}}`, idC)
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/batch", "", "v6-batch-meta-1", metaBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("batch meta status=%d body=%s", status, raw)
		}
		iv5DecodeObj(t, msg, &batchObj)
		if batchObj.Apply.State != "notRequired" || batchObj.Matched != 1 || batchObj.Changed != 1 {
			t.Fatalf("batch meta obj = %+v raw=%s", batchObj, raw)
		}

		// Idempotent batch renew: same key+payload replays without incrementing twice; different payload conflicts.
		expiryBefore := gotC.Expiry
		renewBody := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"renew","params":{"addDays":1,"patch":{"enable":false,"maxConns":5}}}`, idC)
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/batch", token, "v6-renew-1", renewBody, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("renew status=%d body=%s", status, raw)
		}
		iv5DecodeObj(t, msg, &batchObj)
		if batchObj.Matched != 1 || batchObj.Changed != 1 || batchObj.Apply.State != "pending" {
			t.Fatalf("renew obj = %+v raw=%s", batchObj, raw)
		}
		var afterRenew model.Client
		db.First(&afterRenew, idC)
		if afterRenew.Expiry != expiryBefore+86400 || afterRenew.Enable || afterRenew.MaxConns != 5 {
			t.Fatalf("renew applied = %+v", afterRenew)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/batch", "", "v6-renew-1", renewBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("renew replay status=%d body=%s", status, raw)
		}
		iv5DecodeObj(t, msg, &batchObj)
		if batchObj.Matched != 1 || batchObj.Changed != 1 {
			t.Fatalf("renew replay obj = %+v raw=%s", batchObj, raw)
		}
		var afterReplay model.Client
		db.First(&afterReplay, idC)
		if afterReplay.Expiry != afterRenew.Expiry || afterReplay.Enable != afterRenew.Enable || afterReplay.MaxConns != afterRenew.MaxConns {
			t.Fatalf("renew replay executed twice: before=%+v after=%+v", afterRenew, afterReplay)
		}
		conflictBody := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"conflict"}}`, idC)
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/batch", "", "v6-renew-1", conflictBody, true)
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("same key different payload status=%d body=%s", status, raw)
		}
		var afterConflict model.Client
		db.First(&afterConflict, idC)
		if afterConflict.Expiry != afterRenew.Expiry || afterConflict.Remark != afterRenew.Remark {
			t.Fatalf("idempotency conflict mutated row: %+v", afterConflict)
		}

		// Unwired 09 dependencies remain explicit failures, never fake success.
		status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?state=online&limit=10", "", "", "", true)
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("online filter status=%d body=%s", status, raw)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+fmt.Sprintf("/api/clients/%d/actions", idC), "", "v6-kick-1", `{"action":"kickSessions","params":{}}`, true)
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("kickSessions status=%d body=%s", status, raw)
		}

		// Same-second management changes still advance the opaque revision via the changes ID.
		var lastChanges []model.Changes
		db.Order("id DESC").Limit(4).Find(&lastChanges)
		sameSecond := false
		for i := 1; i < len(lastChanges); i++ {
			if lastChanges[i-1].DateTime == lastChanges[i].DateTime {
				sameSecond = true
				break
			}
		}
		t.Logf("recent changes same-second=%v last=%+v", sameSecond, lastChanges)
		// Revision is derived from max changes ID, so a second-resolution timestamp cannot stall it.
		revNow, _ := iv6Bootstrap(t, panel, srv.URL, "/api", "", true)
		if revNow != fmt.Sprintf("r%d", maxChangesID()) {
			t.Fatalf("revision %s != r%d", revNow, maxChangesID())
		}
	})
}

type iv6ExportObj struct {
	Items      []map[string]any `json:"items"`
	Total      int              `json:"total"`
	NextCursor string           `json:"nextCursor"`
}

func iv6ExportCall(t *testing.T, client *http.Client, srvURL, base, token string, panel bool, payload map[string]any) (int, http.Header, Msg, []byte) {
	t.Helper()
	return iv6Req(t, client, http.MethodPost, srvURL+base+"/clients/export", token, "", iv6JSON(t, payload), panel)
}

func iv6DecodeExport(t *testing.T, msg Msg) iv6ExportObj {
	t.Helper()
	var obj iv6ExportObj
	iv5DecodeObj(t, msg, &obj)
	return obj
}

func iv6DedactedExportSummary(t *testing.T, msg Msg) string {
	t.Helper()
	var obj iv6ExportObj
	raw, _ := json.Marshal(msg.Obj)
	_ = json.Unmarshal(raw, &obj)
	return fmt.Sprintf("total=%d ids=%v nextCursor=%t code=%s", obj.Total, iv6ItemIDs(obj.Items), obj.NextCursor != "", iv6ErrorCode(t, msg))
}

func iv6ItemIDs(items []map[string]any) []uint {
	out := make([]uint, 0, len(items))
	for _, item := range items {
		if id, ok := item["id"].(float64); ok {
			out = append(out, uint(id))
		}
	}
	return out
}

func TestIntegrationV604SelectionExportPagingUIAndSubscriptionDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		service.InvalidateClientSelections()
		t.Cleanup(service.InvalidateClientSelections)
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		inbounds, outbounds := iv6SeedBase(t, db)
		panel := loginClientResource(t, srv)
		create := func(payload map[string]any) uint {
			id, _, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, iv6JSON(t, payload))
			return id
		}
		out1 := outbounds["v6-managed-1"]
		idA := create(map[string]any{
			"name": "v6-export-a", "enable": true, "group": "v6export", "remark": "rmk-a",
			"inbounds": []uint{inbounds["v6-in-c"], inbounds["v6-in-a"], inbounds["v6-in-b"]}, "outboundId": out1,
			"links": []map[string]any{{"type": "external", "remark": "ext-a", "uri": "https://external.invalid/a"}},
		})
		idB := create(map[string]any{"name": "v6-export-b", "enable": true, "group": "v6export", "remark": "rmk-b", "inbounds": []uint{inbounds["v6-in-a"], inbounds["v6-in-c"]}})
		idC := create(map[string]any{"name": "v6-export-c", "enable": true, "group": "v6export", "remark": "rmk-c", "inbounds": []uint{}})
		idD := create(map[string]any{"name": "v6-export-d", "enable": true, "group": "v6export", "remark": "rmk-d", "inbounds": []uint{inbounds["v6-in-b"]}})
		idE := create(map[string]any{"name": "v6-export-e", "enable": true, "group": "v6export", "remark": "rmk-e", "inbounds": []uint{inbounds["v6-in-a"]}})
		idF := create(map[string]any{"name": "v6-export-f", "enable": true, "group": "v6export", "remark": "rmk-f", "inbounds": []uint{inbounds["v6-in-c"]}})

		// Real 02C usage lifecycle for A and a simple usage row for B.
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if err := database.ApplyClientUsageDelta(tx, idA, 100, 200, 1700000000); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := database.ResetClientUsage(tx, []uint{idA}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := database.ApplyClientUsageDelta(tx, idA, 17, 23, 1700000001); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := database.ApplyClientUsageDelta(tx, idB, 5, 7, 1700000002); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}

		// Real subscription sample on top of the 02A relation sample; batch projection keeps order and usage.
		member, group, err := service.EnsureClientSubscription(idA)
		if err != nil || member == nil || group == nil || member.ClientId != idA || member.GroupId != group.Id {
			t.Fatalf("EnsureClientSubscription(%d) = member:%+v group:%+v err:%v", idA, member, group, err)
		}
		proj, err := service.LoadSubscriptionClientProjection(db, []uint{idA})
		if err != nil || len(proj) != 1 {
			t.Fatalf("subscription projection = %+v err=%v", proj, err)
		}
		if proj[0].Client.Id != idA || proj[0].Client.Name != "v6-export-a" || proj[0].Client.Up != 17 || proj[0].Client.Down != 23 || proj[0].Client.TotalUp != 100 || proj[0].Client.TotalDown != 200 {
			t.Fatalf("subscription projection client = %+v", proj[0].Client)
		}
		if len(proj[0].Inbounds) != 3 || proj[0].Inbounds[0].Id != 12 || proj[0].Inbounds[1].Id != 10 || proj[0].Inbounds[2].Id != 11 {
			t.Fatalf("subscription projection inbound order = %+v", proj[0].Inbounds)
		}

		// Page response must match the frozen UI handler/types and usage authority.
		status, _, msg, raw := iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?limit=25&sort=id&order=asc&group=v6export", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("page status=%d body=%s", status, raw)
		}
		pageObj := iv6ObjMap(t, msg)
		if pageObj["total"] != float64(6) || pageObj["sampledAt"].(float64) < 1_000_000_000_000 {
			t.Fatalf("page meta = total:%v sampledAt:%v", pageObj["total"], pageObj["sampledAt"])
		}
		pageItems, _ := pageObj["items"].([]any)
		var rowA, rowC map[string]any
		for _, rawItem := range pageItems {
			row, _ := rawItem.(map[string]any)
			switch row["id"] {
			case float64(idA):
				rowA = row
			case float64(idC):
				rowC = row
			}
		}
		if rowA == nil || rowC == nil {
			t.Fatalf("page rows missing A/C: %s", raw)
		}
		for _, forbidden := range []string{"config", "links", "uuid"} {
			if _, ok := rowA[forbidden]; ok {
				t.Fatalf("page row A leaked %q: %s", forbidden, raw)
			}
		}
		if rowA["runtime"] != nil || rowA["up"] != float64(17) || rowA["down"] != float64(23) || rowA["totalUp"] != float64(100) || rowA["totalDown"] != float64(200) || rowA["onlineAt"] != float64(1700000001) {
			t.Fatalf("page row A usage/runtime = %+v", rowA)
		}
		inA, _ := rowA["inbounds"].([]any)
		if len(inA) != 3 || inA[0].(float64) != 12 || inA[1].(float64) != 10 || inA[2].(float64) != 11 {
			t.Fatalf("page row A inbounds = %v", rowA["inbounds"])
		}
		if rowA["outboundId"] != float64(out1) {
			t.Fatalf("page row A outboundId = %v want %d", rowA["outboundId"], out1)
		}
		addrA, _ := rowA["outboundAddress"].(map[string]any)
		if addrA["status"] != "ok" || addrA["outbound"] != "v6-managed-1" || addrA["address"] != "198.51.100.10" || addrA["port"] != float64(1080) || addrA["type"] != "socks" || addrA["reason"] != "binding" || addrA["ruleIndex"] != float64(-1) {
			t.Fatalf("page row A outboundAddress = %+v", addrA)
		}
		inC, okC := rowC["inbounds"].([]any)
		if !okC || len(inC) != 0 || rowC["runtime"] != nil {
			t.Fatalf("page row C = %+v", rowC)
		}

		// Runtime request uses current-page stable IDs, returns null runtime, and does not consume usage.
		usageBefore, err := database.LoadClientUsage(db, []uint{idA})
		if err != nil {
			t.Fatal(err)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/runtime", "", "", iv6JSON(t, map[string]any{"ids": []uint{idA, idB, idC, 999999}}), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("runtime status=%d body=%s", status, raw)
		}
		var rt struct {
			SampledAt int64 `json:"sampledAt"`
			Items     []struct {
				ID        uint `json:"id"`
				Runtime   any  `json:"runtime"`
				Up        int64
				Down      int64
				TotalUp   int64
				TotalDown int64
				OnlineAt  int64
			} `json:"items"`
		}
		iv5DecodeObj(t, msg, &rt)
		if rt.SampledAt < 1_000_000_000_000 || len(rt.Items) != 3 || rt.Items[0].ID != idA || rt.Items[0].Runtime != nil || rt.Items[0].Up != 17 || rt.Items[0].Down != 23 || rt.Items[0].TotalUp != 100 || rt.Items[0].TotalDown != 200 || rt.Items[0].OnlineAt != 1700000001 {
			t.Fatalf("runtime obj = %+v raw=%s", rt, raw)
		}
		usageAfter, err := database.LoadClientUsage(db, []uint{idA})
		if err != nil || usageBefore[idA] != usageAfter[idA] {
			t.Fatalf("runtime consumed usage: before=%+v after=%+v err=%v", usageBefore[idA], usageAfter[idA], err)
		}

		// Options echo order and labels; group selector returns exact group string.
		status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/options?kind=inbound&ids=12,10,11&limit=10", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("options inbound status=%d body=%s", status, raw)
		}
		var opts struct {
			Items []struct {
				Value any    `json:"value"`
				Label string `json:"label"`
			} `json:"items"`
			NextCursor string `json:"nextCursor"`
		}
		iv5DecodeObj(t, msg, &opts)
		if len(opts.Items) != 3 || opts.Items[0].Value != float64(12) || opts.Items[1].Value != float64(10) || opts.Items[2].Value != float64(11) || opts.Items[0].Label != "v6-in-c" || opts.Items[1].Label != "v6-in-a" || opts.Items[2].Label != "v6-in-b" || opts.NextCursor != "" {
			t.Fatalf("options inbound = %+v", opts)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/options?kind=group&q=v6export&limit=10", "", "", "", true)
		if status != http.StatusOK || !msg.Success || !strings.Contains(string(raw), `"value":"v6export"`) {
			t.Fatalf("options group status=%d body=%s", status, raw)
		}

		// The filter spans multiple server pages; freezing it must capture the whole filter, not only the first page.
		status, _, msg, raw = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?limit=2&sort=id&order=asc&group=v6export", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("cross-page filter status=%d body=%s", status, raw)
		}
		pageTwoObj := iv6ObjMap(t, msg)
		if pageTwoObj["total"] != float64(6) || len(pageTwoObj["items"].([]any)) != 2 || pageTwoObj["nextCursor"] == "" {
			t.Fatalf("cross-page filter obj = total:%v items:%d next:%q", pageTwoObj["total"], len(pageTwoObj["items"].([]any)), pageTwoObj["nextCursor"])
		}

		// Freeze through token route, add a late client, delete the excluded member, then page export via both routes.
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/selection", token, "", `{"filter":{"group":"v6export"}}`, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("selection status=%d body=%s", status, raw)
		}
		var sel struct {
			SelectionID string `json:"selectionId"`
			Count       int    `json:"count"`
			ExpiresAt   int64  `json:"expiresAt"`
		}
		iv5DecodeObj(t, msg, &sel)
		if sel.SelectionID == "" || sel.Count != 6 || sel.ExpiresAt <= time.Now().Unix() {
			t.Fatalf("selection = %+v raw=%s", sel, raw)
		}
		idLate := create(map[string]any{"name": "v6-export-late", "enable": true, "group": "v6export", "inbounds": []uint{}})
		status, _, msg, raw = iv6Req(t, panel, http.MethodDelete, srv.URL+fmt.Sprintf("/api/clients/%d", idB), "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("delete excluded member status=%d body=%s", status, raw)
		}

		target := map[string]any{"selectionId": sel.SelectionID, "excludeIds": []uint{idB}}
		// Page 1 (cookie), page 2 (token), preview back to page 1 with empty cursor, then page 2/3, and last-page re-read.
		status, hdr, msg, raw := iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "limit": 2})
		if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" || !msg.Success {
			t.Fatalf("export p1 status=%d cache=%q body=%s", status, hdr.Get("Cache-Control"), raw)
		}
		p1 := iv6DecodeExport(t, msg)
		if p1.Total != 5 || p1.NextCursor == "" || fmt.Sprint(iv6ItemIDs(p1.Items)) != fmt.Sprint([]uint{idA, idC}) {
			t.Fatalf("export p1 = %+v", p1)
		}
		itemA, itemC := p1.Items[0], p1.Items[1]
		if len(itemA) != 4 {
			t.Fatalf("export item A keys = %v", itemA)
		}
		for _, key := range []string{"id", "name", "links", "outboundAddress"} {
			if _, ok := itemA[key]; !ok {
				t.Fatalf("export item A missing %q: %v", key, itemA)
			}
		}
		for _, forbidden := range []string{"external.invalid", `"config"`, `"uuid"`, `"links":null`} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("export p1 leaked %q: %s", forbidden, raw)
			}
		}
		linksA, okA := itemA["links"].([]any)
		if !okA || len(linksA) != 3 {
			t.Fatalf("export A links = %#v", itemA["links"])
		}
		wantTags := []string{"v6-in-c", "v6-in-a", "v6-in-b"}
		wantFragments := []string{"rmk-a-v6-in-c-edge-c", "rmk-a-v6-in-a-edge-a", "rmk-a-v6-in-b-edge-b"}
		for i, rawLink := range linksA {
			link, _ := rawLink.(map[string]any)
			uri := fmt.Sprint(link["uri"])
			if link["type"] != "local" || link["remark"] != wantTags[i] || (!strings.HasPrefix(uri, "vless://") && !strings.HasPrefix(uri, "trojan://")) || !strings.HasSuffix(uri, "#"+wantFragments[i]) {
				t.Fatalf("export A link[%d] = %+v, want local tag %q fragment %q", i, link, wantTags[i], wantFragments[i])
			}
		}
		addrExport, _ := itemA["outboundAddress"].(map[string]any)
		if addrExport["status"] != "ok" || addrExport["outbound"] != "v6-managed-1" || addrExport["address"] != "198.51.100.10" || addrExport["reason"] != "binding" {
			t.Fatalf("export A outboundAddress = %+v", addrExport)
		}
		linksC, okC := itemC["links"].([]any)
		if !okC || linksC == nil || len(linksC) != 0 {
			t.Fatalf("empty-link client export links = %#v, want []", itemC["links"])
		}

		status, hdr, msg, raw = iv6ExportCall(t, srv.Client(), srv.URL, "/apiv2", token, false, map[string]any{"target": target, "cursor": p1.NextCursor, "limit": 2})
		if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" || !msg.Success {
			t.Fatalf("export p2 status=%d cache=%q body=%s", status, hdr.Get("Cache-Control"), raw)
		}
		p2 := iv6DecodeExport(t, msg)
		if p2.Total != 5 || p2.NextCursor == "" || fmt.Sprint(iv6ItemIDs(p2.Items)) != fmt.Sprint([]uint{idD, idE}) {
			t.Fatalf("export p2 = %+v", p2)
		}
		status, hdr, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "limit": 2})
		if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" || !msg.Success {
			t.Fatalf("export p1 preview return status=%d cache=%q body=%s", status, hdr.Get("Cache-Control"), raw)
		}
		p1b := iv6DecodeExport(t, msg)
		if p1b.Total != 5 || p1b.NextCursor == "" || fmt.Sprint(iv6ItemIDs(p1b.Items)) != fmt.Sprint([]uint{idA, idC}) {
			t.Fatalf("export p1 preview return = %+v", p1b)
		}
		status, hdr, msg, raw = iv6ExportCall(t, srv.Client(), srv.URL, "/apiv2", token, false, map[string]any{"target": target, "cursor": p1b.NextCursor, "limit": 2})
		if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" || !msg.Success {
			t.Fatalf("export p2b status=%d cache=%q body=%s", status, hdr.Get("Cache-Control"), raw)
		}
		p2b := iv6DecodeExport(t, msg)
		if p2b.Total != 5 || p2b.NextCursor == "" || fmt.Sprint(iv6ItemIDs(p2b.Items)) != fmt.Sprint([]uint{idD, idE}) {
			t.Fatalf("export p2b = %+v", p2b)
		}
		status, hdr, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "cursor": p2b.NextCursor, "limit": 2})
		if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" || !msg.Success {
			t.Fatalf("export p3 status=%d cache=%q body=%s", status, hdr.Get("Cache-Control"), raw)
		}
		p3 := iv6DecodeExport(t, msg)
		if p3.Total != 5 || p3.NextCursor != "" || fmt.Sprint(iv6ItemIDs(p3.Items)) != fmt.Sprint([]uint{idF}) {
			t.Fatalf("export p3 = %+v", p3)
		}
		status, hdr, msg, raw = iv6ExportCall(t, srv.Client(), srv.URL, "/apiv2", token, false, map[string]any{"target": target, "cursor": p2b.NextCursor, "limit": 2})
		if status != http.StatusOK || hdr.Get("Cache-Control") != "no-store" || !msg.Success {
			t.Fatalf("export p3 retry status=%d cache=%q body=%s", status, hdr.Get("Cache-Control"), raw)
		}
		p3Retry := iv6DecodeExport(t, msg)
		if p3Retry.Total != 5 || p3Retry.NextCursor != "" || fmt.Sprint(iv6ItemIDs(p3Retry.Items)) != fmt.Sprint([]uint{idF}) {
			t.Fatalf("export p3 retry = %+v", p3Retry)
		}
		status, _, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "cursor": p1.NextCursor, "limit": 2})
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("export historical p2 status=%d body=%s", status, raw)
		}
		p2Hist := iv6DecodeExport(t, msg)
		if p2Hist.Total != 5 || fmt.Sprint(iv6ItemIDs(p2Hist.Items)) != fmt.Sprint([]uint{idD, idE}) {
			t.Fatalf("export historical p2 = %+v", p2Hist)
		}
		for _, id := range iv6ItemIDs(p1.Items) {
			if id == idB || id == idLate {
				t.Fatalf("export leaked excluded/late id %d", id)
			}
		}

		// Explicit failures: out-of-range exclude, bad cursor, missing selection, and missing effective target.
		status, _, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": map[string]any{"selectionId": sel.SelectionID, "excludeIds": []uint{idLate}}, "limit": 2})
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "EXCLUDE_OUT_OF_RANGE" {
			t.Fatalf("export out-of-range exclude status=%d body=%s", status, raw)
		}
		status, _, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "cursor": "not-a-cursor", "limit": 2})
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "INVALID_CURSOR" {
			t.Fatalf("export invalid cursor status=%d body=%s", status, raw)
		}
		status, _, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": map[string]any{"selectionId": "sel_missing_v6"}, "limit": 2})
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "SELECTION_NOT_FOUND" {
			t.Fatalf("export missing selection status=%d body=%s", status, raw)
		}
		status, _, msg, raw = iv6Req(t, panel, http.MethodDelete, srv.URL+fmt.Sprintf("/api/clients/%d", idF), "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("delete effective member status=%d body=%s", status, raw)
		}
		status, _, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "limit": 2})
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "TARGET_MISSING" {
			t.Fatalf("export after effective delete status=%d body=%s", status, raw)
		}
		status, _, msg, raw = iv6ExportCall(t, srv.Client(), srv.URL, "/apiv2", token, false, map[string]any{"target": target, "cursor": p2b.NextCursor, "limit": 2})
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "TARGET_MISSING" {
			t.Fatalf("export continuation after effective delete status=%d body=%s", status, raw)
		}
	})
}

// TestIntegrationV604RestoreFrozenSelectionInvalidation freezes a selection and
// starts a read-only continuation, performs a real same-backend HTTP restore in
// the isolated target, then checks whether the pre-restore selection/continuation
// can still serve post-restore data. Restore/DB-switch must invalidate frozen
// selections (service.InvalidateClientSelections); until that wiring exists this
// test is expected to remain red and is handed off to the restore owners.
func TestIntegrationV604RestoreFrozenSelectionInvalidation(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		service.InvalidateClientSelections()
		t.Cleanup(service.InvalidateClientSelections)
		previousRestart := triggerRestart
		triggerRestart = func() error { return nil }
		t.Cleanup(func() { triggerRestart = previousRestart })
		srv, _, _ := clientResourceServer(t)
		db := database.GetDB()
		iv6SeedBase(t, db)
		panel := loginClientResource(t, srv)

		var ids []uint
		for _, name := range []string{"v6-restore-a", "v6-restore-b", "v6-restore-c"} {
			id, _, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, fmt.Sprintf(`{"name":%q,"enable":true,"group":"v6restore","inbounds":[12,10]}`, name))
			ids = append(ids, id)
		}
		var backup bytes.Buffer
		if _, err := database.BuildBackup(&backup, ""); err != nil {
			t.Fatalf("BuildBackup: %v", err)
		}

		status, _, msg, raw := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/selection", "", "", `{"filter":{"group":"v6restore"}}`, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("freeze selection status=%d body=%s", status, raw)
		}
		var sel struct {
			SelectionID string `json:"selectionId"`
			Count       int    `json:"count"`
		}
		iv5DecodeObj(t, msg, &sel)
		if sel.SelectionID == "" || sel.Count != 3 {
			t.Fatalf("selection = %+v raw=%s", sel, raw)
		}
		target := map[string]any{"selectionId": sel.SelectionID}
		status, _, msg, raw = iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "limit": 1})
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("pre-restore export status=%d body=%s", status, raw)
		}
		pre := iv6DecodeExport(t, msg)
		if len(pre.Items) != 1 || pre.NextCursor == "" || pre.Total != 3 {
			t.Fatalf("pre-restore export = %+v", pre)
		}
		preCursor := pre.NextCursor

		// Mutate live data after backup; restore must replace it with the backup snapshot.
		mutatedID, _, _ := iv6CreateClient(t, panel, srv.URL, "/api", "", true, `{"name":"v6-restore-mutated","enable":true,"group":"v6restore","inbounds":[]}`)
		status, previewMsg, previewRaw := iv6Multipart(t, panel, srv.URL, "", "/api/restorePreview", "v6-restore.suibak", backup.Bytes(), true)
		if status != http.StatusOK || !previewMsg.Success {
			t.Fatalf("restorePreview status=%d body=%s", status, previewRaw)
		}
		var preview struct {
			UploadID   string `json:"uploadId"`
			Compatible bool   `json:"compatible"`
		}
		iv5DecodeObj(t, previewMsg, &preview)
		if preview.UploadID == "" || !preview.Compatible {
			t.Fatalf("restore preview = %+v raw=%s", preview, previewRaw)
		}
		status, _, confirmMsg, confirmRaw := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/restoreConfirm", "", "", fmt.Sprintf(`{"uploadId":%q}`, preview.UploadID), true)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("restoreConfirm status=%d body=%s", status, confirmRaw)
		}
		var liveCount, mutatedCount int64
		db.Model(&model.Client{}).Where("id IN ?", ids).Count(&liveCount)
		db.Model(&model.Client{}).Where("id = ?", mutatedID).Count(&mutatedCount)
		if liveCount != 3 || mutatedCount != 0 {
			t.Fatalf("restore did not replace live data: kept=%d mutated=%d", liveCount, mutatedCount)
		}

		// The successful switch invalidates the old panel Cookie; assert that
		// rejection explicitly, then re-login the same identity so the original
		// selection/cursor assertions still see their concrete business errors.
		oldFirstStatus, _, oldFirstMsg, oldFirstRaw := iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "limit": 1})
		oldCursorStatus, _, oldCursorMsg, oldCursorRaw := iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "cursor": preCursor, "limit": 1})
		if oldFirstStatus != http.StatusUnauthorized || oldFirstMsg.Success || oldCursorStatus != http.StatusUnauthorized || oldCursorMsg.Success {
			t.Fatalf("old panel cookie accepted after successful restore: selection(HTTP %d success=%v body=%s) cursor(HTTP %d success=%v body=%s)",
				oldFirstStatus, oldFirstMsg.Success, oldFirstRaw, oldCursorStatus, oldCursorMsg.Success, oldCursorRaw)
		}
		freshPanel := loginClientResource(t, srv)

		// Do NOT call InvalidateClientSelections manually here: the restore entry
		// itself is expected to invalidate the pre-restore selection and cursor.
		firstStatus, _, firstMsg, _ := iv6ExportCall(t, freshPanel, srv.URL, "/api", "", true, map[string]any{"target": target, "limit": 1})
		cursorStatus, _, cursorMsg, _ := iv6ExportCall(t, freshPanel, srv.URL, "/api", "", true, map[string]any{"target": target, "cursor": preCursor, "limit": 1})
		if firstMsg.Success || cursorMsg.Success {
			firstObj := iv6DedactedExportSummary(t, firstMsg)
			cursorObj := iv6DedactedExportSummary(t, cursorMsg)
			t.Fatalf("pre-restore selection/cursor remained usable after successful restore: selection(HTTP %d success=%v msg=%q summary=%s) cursor(HTTP %d success=%v msg=%q summary=%s); restore call sites api/restore.go RestoreConfirm and cmd/restore.go restoreDb do not call service.InvalidateClientSelections (service/client_resource_selection.go)",
				firstStatus, firstMsg.Success, firstMsg.Msg, firstObj, cursorStatus, cursorMsg.Success, cursorMsg.Msg, cursorObj)
		}
		for _, code := range []string{iv6ErrorCode(t, firstMsg), iv6ErrorCode(t, cursorMsg)} {
			switch code {
			case "SELECTION_NOT_FOUND", "SELECTION_EXPIRED", "INVALID_CURSOR":
			default:
				t.Fatalf("unexpected pre-restore rejection codes: selection=%q cursor=%q", iv6ErrorCode(t, firstMsg), iv6ErrorCode(t, cursorMsg))
			}
		}
		replayStatus, _, replayMsg, replayRaw := iv6ExportCall(t, panel, srv.URL, "/api", "", true, map[string]any{"target": target, "limit": 1})
		if replayStatus != http.StatusUnauthorized || replayMsg.Success {
			t.Fatalf("old panel cookie replay accepted after fresh login: HTTP %d success=%v body=%s", replayStatus, replayMsg.Success, replayRaw)
		}
	})
}
