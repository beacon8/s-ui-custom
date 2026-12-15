package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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
