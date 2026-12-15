package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func clientResourcePGDSN(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL, got %q", base)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_api_" + hex.EncodeToString(b[:])
	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Cleanup(func() {
		admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			return
		}
		sqlDB, err := admin.DB()
		if err == nil {
			defer sqlDB.Close()
		}
		_ = admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error
	})
	u.Path = "/" + name
	return u.String()
}

func clientResourceForEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
	t.Run("postgres", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", clientResourcePGDSN(t))
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
}

func clientResourceServer(t *testing.T) (*httptest.Server, string, *APIv2Handler) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	var admin model.User
	if err := database.GetDB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	token := "client-resource-api-token-32chars!!"
	if err := database.GetDB().Create(&model.Tokens{Token: token, Desc: "client-resource-test", UserId: admin.Id}).Error; err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	store := cookie.NewStore([]byte("client-resource-test-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	apiv2.ReloadTokens()
	// Baseline UserService.LoadTokens uses "expiry == 0", which PostgreSQL
	// rejects (sql syntax error), so real token loading is only exercised on
	// SQLite. For the PostgreSQL route test seed the already-authenticated
	// token slice directly without touching the out-of-scope user service.
	if database.GetDB().Dialector.Name() == "postgres" {
		apiv2.tokensMu.Lock()
		apiv2.tokens = []TokenInMemory{{Token: token, Expiry: 0, Username: "admin"}}
		apiv2.tokensMu.Unlock()
	}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv, token, apiv2
}

func loginClientResource(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	form := url.Values{"user": {"admin"}, "pass": {"admin"}}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d", resp.StatusCode)
	}
	return client
}

func doClientResourceReq(t *testing.T, client *http.Client, method, target, token string, body string, panelXHR bool) (*http.Response, Msg) {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	if panelXHR {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var msg Msg
	_ = json.NewDecoder(resp.Body).Decode(&msg)
	return resp, msg
}

func TestClientResourceReadRoutesPanelAndToken(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		inbound := &model.Inbound{Id: 1, Type: "mixed", Tag: "mixed-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1080}`)}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		client := &model.Client{
			Name: "page-user", Enable: true, Desc: "page desc", Remark: "rmk", Group: "grp",
			Config: json.RawMessage(`{"mixed":{"username":"page-user","password":"pw"}}`),
			UUID:   "22222222-2222-2222-2222-222222222222",
		}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}

		// Authentication: new paths never inherit the old suffix exemption.
		anon := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
		for _, path := range []string{"/api/clients/page", "/api/clients/login", "/api/clients/bootstrap", "/api/clients/1"} {
			resp, msg := doClientResourceReq(t, anon, http.MethodGet, srv.URL+path, "", "", true)
			if resp.StatusCode != http.StatusUnauthorized || msg.Success {
				t.Fatalf("anonymous panel GET %s status=%d msg=%+v", path, resp.StatusCode, msg)
			}
		}
		for _, path := range []string{"/apiv2/clients/page", "/apiv2/clients/login", "/apiv2/clients/1"} {
			resp, _ := doClientResourceReq(t, anon, http.MethodGet, srv.URL+path, "", "", false)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("anonymous token GET %s status=%d", path, resp.StatusCode)
			}
		}

		panel := loginClientResource(t, srv)
		// Still-online legacy routes preserve their old shape on SQLite. The
		// baseline PostgreSQL GetAll projection is pre-existing and outside this
		// task's write area; assert routing still reaches the old handler.
		resp, legacyMsg := doClientResourceReq(t, panel, http.MethodGet, srv.URL+"/api/clients", "", "", true)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("legacy /api/clients status=%d msg=%+v", resp.StatusCode, legacyMsg)
		}
		if db.Dialector.Name() == "sqlite" {
			if !legacyMsg.Success {
				t.Fatalf("legacy /api/clients failed: %+v", legacyMsg)
			}
			legacyRaw, _ := json.Marshal(legacyMsg.Obj)
			if !strings.Contains(string(legacyRaw), `"clients"`) || !strings.Contains(string(legacyRaw), `"page-user"`) {
				t.Fatalf("legacy clients shape changed: %s", legacyRaw)
			}
		} else if strings.Contains(legacyMsg.Msg, "unknown action") {
			t.Fatalf("legacy /api/clients route was shadowed: %+v", legacyMsg)
		}

		// New reads over both authenticated routes.
		for _, tc := range []struct {
			name   string
			client *http.Client
			base   string
			token  string
			panel  bool
		}{
			{"panel", panel, "/api", "", true},
			{"token", srv.Client(), "/apiv2", token, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp, msg := doClientResourceReq(t, tc.client, http.MethodGet, srv.URL+tc.base+"/clients/page?limit=10", tc.token, "", tc.panel)
				if resp.StatusCode != http.StatusOK || !msg.Success {
					t.Fatalf("page status=%d msg=%+v", resp.StatusCode, msg)
				}
				raw, _ := json.Marshal(msg.Obj)
				if !strings.Contains(string(raw), `"items"`) || !strings.Contains(string(raw), `"total"`) || !strings.Contains(string(raw), `"counts"`) || !strings.Contains(string(raw), `"sampledAt"`) || !strings.Contains(string(raw), `"runtime":null`) {
					t.Fatalf("page payload = %s", raw)
				}
				if strings.Contains(string(raw), "22222222-2222-2222-2222-222222222222") || strings.Contains(string(raw), `"config"`) || strings.Contains(string(raw), `"links"`) {
					t.Fatalf("page leaked detail fields: %s", raw)
				}

				_, msg = doClientResourceReq(t, tc.client, http.MethodGet, srv.URL+tc.base+"/clients/bootstrap", tc.token, "", tc.panel)
				if msg.Success != true {
					t.Fatalf("bootstrap failed: %+v", msg)
				}
				bootRaw, _ := json.Marshal(msg.Obj)
				for _, forbidden := range []string{`"clients"`, `"outbounds"`, `"onlines"`} {
					if strings.Contains(string(bootRaw), forbidden) {
						t.Fatalf("bootstrap leaked %s: %s", forbidden, bootRaw)
					}
				}
				if !strings.Contains(string(bootRaw), `"revision"`) || !strings.Contains(string(bootRaw), `"maintenance"`) {
					t.Fatalf("bootstrap shape = %s", bootRaw)
				}

				_, msg = doClientResourceReq(t, tc.client, http.MethodGet, srv.URL+tc.base+"/clients/options?kind=inbound&limit=10", tc.token, "", tc.panel)
				if !msg.Success {
					t.Fatalf("options failed: %+v", msg)
				}
				optsRaw, _ := json.Marshal(msg.Obj)
				if !strings.Contains(string(optsRaw), `"mixed-in"`) || !strings.Contains(string(optsRaw), `"nextCursor"`) {
					t.Fatalf("options payload = %s", optsRaw)
				}

				_, msg = doClientResourceReq(t, tc.client, http.MethodPost, srv.URL+tc.base+"/clients/runtime", tc.token, `{"ids":[1,999999]}`, tc.panel)
				if !msg.Success {
					t.Fatalf("runtime failed: %+v", msg)
				}
				rtRaw, _ := json.Marshal(msg.Obj)
				if !strings.Contains(string(rtRaw), `"sampledAt"`) || !strings.Contains(string(rtRaw), `"runtime":null`) {
					t.Fatalf("runtime payload = %s", rtRaw)
				}

				_, msg = doClientResourceReq(t, tc.client, http.MethodGet, srv.URL+tc.base+"/clients/1", tc.token, "", tc.panel)
				if !msg.Success {
					t.Fatalf("detail failed: %+v", msg)
				}
				detailRaw, _ := json.Marshal(msg.Obj)
				if !strings.Contains(string(detailRaw), `"outboundId"`) || !strings.Contains(string(detailRaw), `"page-user"`) {
					t.Fatalf("detail payload = %s", detailRaw)
				}
				if strings.HasPrefix(strings.TrimSpace(string(detailRaw)), "[") {
					t.Fatalf("detail must be an object not an array: %s", detailRaw)
				}

				// Invalid id is a business error, never an insertion/panic.
				_, msg = doClientResourceReq(t, tc.client, http.MethodGet, srv.URL+tc.base+"/clients/not-a-number", tc.token, "", tc.panel)
				if msg.Success {
					t.Fatalf("invalid id accepted: %+v", msg)
				}
			})
		}
	})
}

func TestClientResourceWriteRoutesPanelAndToken(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		panel := loginClientResource(t, srv)
		anon := &http.Client{}

		// Writes require auth on both routes.
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/api/clients", `{"name":"nope"}`},
			{http.MethodPatch, "/api/clients/1", `{"remark":"x"}`},
			{http.MethodDelete, "/api/clients/1", ``},
			{http.MethodPost, "/api/clients/1/actions", `{"action":"resetUsage","params":{}}`},
		} {
			resp, _ := doClientResourceReq(t, anon, tc.method, srv.URL+tc.path, "", tc.body, true)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("anonymous %s %s status=%d", tc.method, tc.path, resp.StatusCode)
			}
		}

		// Panel create.
		resp, msg := doClientResourceReq(t, panel, http.MethodPost, srv.URL+"/api/clients", "", `{"name":"api-write-user","enable":true,"remark":"first"}`, true)
		if resp.StatusCode != http.StatusOK || !msg.Success {
			t.Fatalf("panel create status=%d msg=%+v", resp.StatusCode, msg)
		}
		raw, _ := json.Marshal(msg.Obj)
		var createObj struct {
			ID      uint           `json:"id"`
			Changes map[string]any `json:"changes"`
			Apply   struct {
				State string `json:"state"`
			} `json:"apply"`
		}
		if err := json.Unmarshal(raw, &createObj); err != nil || createObj.ID == 0 || createObj.Apply.State != "pending" {
			t.Fatalf("create obj = %s err=%v", raw, err)
		}
		if strings.Contains(string(raw), "uuid") || strings.Contains(string(raw), `"config"`) {
			t.Fatalf("create response leaked detail fields: %s", raw)
		}

		// Token patch: actual changes only; null rejected without SQL echo.
		_, msg = doClientResourceReq(t, srv.Client(), http.MethodPatch, srv.URL+"/apiv2/clients/"+fmt.Sprint(createObj.ID), token, `{"remark":"patched"}`, false)
		if !msg.Success {
			t.Fatalf("token patch failed: %+v", msg)
		}
		patchRaw, _ := json.Marshal(msg.Obj)
		if !strings.Contains(string(patchRaw), `"remark":"patched"`) || !strings.Contains(string(patchRaw), `"notRequired"`) {
			t.Fatalf("patch obj = %s", patchRaw)
		}
		_, msg = doClientResourceReq(t, srv.Client(), http.MethodPatch, srv.URL+"/apiv2/clients/"+fmt.Sprint(createObj.ID), token, `{"remark":null}`, false)
		if msg.Success {
			t.Fatalf("null patch accepted: %+v", msg)
		}
		errRaw, _ := json.Marshal(msg.Obj)
		if !strings.Contains(string(errRaw), `"code":"NULL_NOT_ALLOWED"`) || strings.Contains(strings.ToLower(string(errRaw)), "sql") {
			t.Fatalf("null patch error = %s", errRaw)
		}

		// Token action with Idempotency-Key replay/conflict; no secrets echoed.
		var before model.Client
		if err := db.First(&before, createObj.ID).Error; err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/apiv2/clients/"+fmt.Sprint(createObj.ID)+"/actions", strings.NewReader(`{"action":"rotateCredential","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Token", token)
		req.Header.Set("Idempotency-Key", "api-rotate-1")
		actionResp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var actionMsg Msg
		_ = json.NewDecoder(actionResp.Body).Decode(&actionMsg)
		actionResp.Body.Close()
		if !actionMsg.Success {
			t.Fatalf("rotate action failed: %+v", actionMsg)
		}
		var after model.Client
		db.First(&after, createObj.ID)
		if after.UUID == before.UUID {
			t.Fatal("rotate action did not change credential")
		}
		actionRaw, _ := json.Marshal(actionMsg.Obj)
		if strings.Contains(string(actionRaw), after.UUID) {
			t.Fatalf("action response leaked credential: %s", actionRaw)
		}
		req, _ = http.NewRequest(http.MethodPost, srv.URL+"/apiv2/clients/"+fmt.Sprint(createObj.ID)+"/actions", strings.NewReader(`{"action":"rotateCredential","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Token", token)
		req.Header.Set("Idempotency-Key", "api-rotate-1")
		replayResp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var replayMsg Msg
		_ = json.NewDecoder(replayResp.Body).Decode(&replayMsg)
		replayResp.Body.Close()
		if !replayMsg.Success {
			t.Fatalf("rotate replay failed: %+v", replayMsg)
		}
		var afterReplay model.Client
		db.First(&afterReplay, createObj.ID)
		if afterReplay.UUID != after.UUID {
			t.Fatal("replay generated a new credential")
		}
		// Same key with a different payload must conflict.
		req, _ = http.NewRequest(http.MethodPost, srv.URL+"/apiv2/clients/"+fmt.Sprint(createObj.ID)+"/actions", strings.NewReader(`{"action":"resetUsage","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Token", token)
		req.Header.Set("Idempotency-Key", "api-rotate-1")
		conflictResp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var conflictMsg Msg
		_ = json.NewDecoder(conflictResp.Body).Decode(&conflictMsg)
		conflictResp.Body.Close()
		if conflictMsg.Success {
			t.Fatalf("same key different payload accepted: %+v", conflictMsg)
		}
		conflictRaw, _ := json.Marshal(conflictMsg.Obj)
		if !strings.Contains(string(conflictRaw), `"code":"IDEMPOTENCY_CONFLICT"`) {
			t.Fatalf("conflict obj = %s", conflictRaw)
		}
		if strings.Contains(conflictMsg.Msg, "SELECT") || strings.Contains(conflictMsg.Msg, "sql") {
			t.Fatalf("conflict leaked SQL: %s", conflictMsg.Msg)
		}

		// Panel delete, and old wildcard POST remains routed.
		_, msg = doClientResourceReq(t, panel, http.MethodDelete, srv.URL+"/api/clients/"+fmt.Sprint(createObj.ID), "", "", true)
		if !msg.Success {
			t.Fatalf("panel delete failed: %+v", msg)
		}
		_, msg = doClientResourceReq(t, panel, http.MethodPost, srv.URL+"/api/save", "", "", true)
		if msg.Success || !strings.Contains(msg.Msg, "save") {
			t.Fatalf("legacy POST /api/save route changed: %+v", msg)
		}
	})
}

func TestClientResourceSelectionBatchExportRoutes(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		_ = srv
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Setting{Key: "config", Value: `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}
		// Seed two clients through the panel create route itself.
		panel := loginClientResource(t, srv)
		for _, name := range []string{"route-a", "route-b"} {
			resp, msg := doClientResourceReq(t, panel, http.MethodPost, srv.URL+"/api/clients", "", fmt.Sprintf(`{"name":%q,"enable":true,"group":"route-g","config":{"mixed":{"username":%q,"password":"pw"}}}`, name, name), true)
			if resp.StatusCode != http.StatusOK || !msg.Success {
				t.Fatalf("seed create %s: %+v", name, msg)
			}
		}
		anon := &http.Client{}
		for _, path := range []string{"/api/clients/selection", "/api/clients/batch", "/api/clients/export", "/apiv2/clients/selection", "/apiv2/clients/batch", "/apiv2/clients/export"} {
			resp, _ := doClientResourceReq(t, anon, http.MethodPost, srv.URL+path, "", `{}`, true)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("anonymous POST %s status=%d", path, resp.StatusCode)
			}
		}
		_, msg := doClientResourceReq(t, panel, http.MethodPost, srv.URL+"/api/clients/selection", "", `{"filter":{"group":"route-g","limit":10}}`, true)
		if msg.Success {
			t.Fatalf("selection accepted pagination field: %+v", msg)
		}
		_, msg = doClientResourceReq(t, panel, http.MethodPost, srv.URL+"/api/clients/selection", "", `{"filter":{"group":"route-g"}}`, true)
		if !msg.Success {
			t.Fatalf("selection failed: %+v", msg)
		}
		selRaw, _ := json.Marshal(msg.Obj)
		var sel struct {
			SelectionID string `json:"selectionId"`
			Count       int    `json:"count"`
			ExpiresAt   int64  `json:"expiresAt"`
		}
		if err := json.Unmarshal(selRaw, &sel); err != nil || sel.SelectionID == "" || sel.Count != 2 || sel.ExpiresAt <= 0 {
			t.Fatalf("selection obj = %s err=%v", selRaw, err)
		}
		batchBody := fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"route-batch"}}`, sel.SelectionID)
		_, msg = doClientResourceReq(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/batch", token, batchBody, false)
		if msg.Success {
			t.Fatalf("batch without Idempotency-Key accepted: %+v", msg)
		}
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/apiv2/clients/batch", strings.NewReader(batchBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Token", token)
		req.Header.Set("Idempotency-Key", "api-batch-1")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var batchMsg Msg
		_ = json.NewDecoder(resp.Body).Decode(&batchMsg)
		resp.Body.Close()
		if !batchMsg.Success {
			t.Fatalf("token batch failed: %+v", batchMsg)
		}
		batchRaw, _ := json.Marshal(batchMsg.Obj)
		if !strings.Contains(string(batchRaw), `"matched":2`) || !strings.Contains(string(batchRaw), `"changed":2`) || !strings.Contains(string(batchRaw), `"notRequired"`) {
			t.Fatalf("batch obj = %s", batchRaw)
		}
		exportBody := fmt.Sprintf(`{"target":{"selectionId":%q},"limit":1}`, sel.SelectionID)
		req, _ = http.NewRequest(http.MethodPost, srv.URL+"/apiv2/clients/export", strings.NewReader(exportBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Token", token)
		expResp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if expResp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("export Cache-Control = %q", expResp.Header.Get("Cache-Control"))
		}
		var expMsg Msg
		_ = json.NewDecoder(expResp.Body).Decode(&expMsg)
		expResp.Body.Close()
		if !expMsg.Success {
			t.Fatalf("export failed: %+v", expMsg)
		}
		expRaw, _ := json.Marshal(expMsg.Obj)
		if !strings.Contains(string(expRaw), `"items"`) || !strings.Contains(string(expRaw), `"links"`) || !strings.Contains(string(expRaw), `"outboundAddress"`) || strings.Contains(string(expRaw), `"config"`) {
			t.Fatalf("export payload = %s", expRaw)
		}
	})
}
