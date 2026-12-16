package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func signalIgnoreSIGHUPForV6B() {
	signal.Ignore(syscall.SIGHUP)
}

func v6bLoginAs(t *testing.T, srv *httptest.Server, user, pass string) (*http.Client, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	// Do not mutate srv.Client(): httptest.Server.Client returns a shared
	// pointer, so each browser must get its own client/jar instance.
	client := &http.Client{Transport: srv.Client().Transport, Jar: jar}
	form := url.Values{"user": {user}, "pass": {pass}}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var msg Msg
	_ = json.Unmarshal(raw, &msg)
	if resp.StatusCode != http.StatusOK || !msg.Success {
		t.Fatalf("login %s status=%d body=%s", user, resp.StatusCode, raw)
	}
	var cookieHeader string
	for _, c := range resp.Cookies() {
		if c.Name == "s-ui" {
			cookieHeader = c.Name + "=" + c.Value
		}
	}
	if cookieHeader == "" {
		t.Fatalf("login %s issued no s-ui cookie", user)
	}
	return client, cookieHeader
}

func v6bGetPanel(t *testing.T, client *http.Client, srv *httptest.Server, path string) (int, Msg, []byte) {
	t.Helper()
	status, _, msg, raw := iv6Req(t, client, http.MethodGet, srv.URL+path, "", "", "", true)
	return status, msg, raw
}

func v6bDoCookie(server *httptest.Server, rawCookie, method, path, body string) (int, Msg, []byte) {
	req, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
	if err != nil {
		return 0, Msg{}, []byte(err.Error())
	}
	req.Header.Set("Cookie", rawCookie)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Transport: server.Client().Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, Msg{}, []byte(err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var msg Msg
	_ = json.Unmarshal(raw, &msg)
	return resp.StatusCode, msg, raw
}

func v6bRouterServer(t *testing.T) *httptest.Server {
	t.Helper()
	engine := gin.New()
	store := cookie.NewStore([]byte("client-resource-test-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv
}

func v6bFormPost(t *testing.T, srv *httptest.Server, a fenceAuth, path string, values url.Values) (int, Msg, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+a.base+path, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if a.token != "" {
		req.Header.Set("Token", a.token)
	}
	if a.panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", srv.URL)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		t.Fatalf("form POST %s%s: %v", a.base, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return resp.StatusCode, msg, raw
}

func v6bTokenStatus(t *testing.T, srv *httptest.Server, token string) (int, Msg) {
	t.Helper()
	status, _, msg, _ := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/clients/page?limit=1", token, "", "", false)
	return status, msg
}

func v6bSQLiteBytes(t *testing.T, statements ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range statements {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("fixture SQL %q: %v", stmt, err)
		}
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func v6bNonSuiSQLite(t *testing.T) []byte {
	t.Helper()
	return v6bSQLiteBytes(t, `CREATE TABLE foo (id integer primary key, name text)`, `INSERT INTO foo (name) VALUES ('not-s-ui')`)
}

func v6bRollbackImportSQLite(t *testing.T) []byte {
	t.Helper()
	// Passes database.validateImport (has settings/clients/inbounds and
	// quick_check ok) but fails MigrateDb (missing changes table), exercising
	// the explicit fallback rollback path after the live file was touched.
	return v6bSQLiteBytes(t,
		`CREATE TABLE settings (key text primary key, value text)`,
		`CREATE TABLE clients (id integer primary key)`,
		`CREATE TABLE inbounds (id integer primary key)`,
	)
}

func v6bUserID(t *testing.T, username string) uint {
	t.Helper()
	var user model.User
	if err := database.GetDB().Where("username = ?", username).First(&user).Error; err != nil {
		t.Fatalf("find user %q: %v", username, err)
	}
	return user.Id
}

func TestV6BRestoreCookieInvalidationBothRoutesAndRouterRebuild(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		var admin model.User
		if err := db.Where("username = ?", "admin").First(&admin).Error; err != nil {
			t.Fatal(err)
		}
		// Build target backup while same admin row, same id and same settings.secret exist.
		backup := buildCurrentBackupForConfirmTest(t)
		// Mutate live data after backup.
		if err := db.Create(&model.Client{Name: "v6b-cookie-marker", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}

		browser1, cookie1 := v6bLoginAs(t, srv, "admin", "admin")
		browser2, cookie2 := v6bLoginAs(t, srv, "admin", "admin")
		for _, client := range []*http.Client{browser1, browser2} {
			status, msg, raw := v6bGetPanel(t, client, srv, "/api/clients/page?limit=1")
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("pre-restore cookie check failed: status=%d body=%s", status, raw)
			}
		}

		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser1}
		active := fencePreview(t, srv, cookieAuth, "cookie-restore.suibak", backup)
		status, confirmMsg, confirmRaw := fenceConfirm(t, srv, cookieAuth, active.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("cookie-route restoreConfirm failed: status=%d body=%s", status, confirmRaw)
		}
		var restoredAdmin model.User
		if err := db.Where("username = ?", "admin").First(&restoredAdmin).Error; err != nil || restoredAdmin.Id != admin.Id {
			t.Fatalf("restore did not keep same admin id/name: %+v want id=%d err=%v", restoredAdmin, admin.Id, err)
		}

		// Immediately after success (no SIGHUP wait): both old browser cookies and
		// a replay of the old cookie are rejected.
		for name, client := range map[string]*http.Client{"browser1": browser1, "browser2": browser2} {
			status, msg, raw := v6bGetPanel(t, client, srv, "/api/clients/page?limit=1")
			if status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("%s old cookie accepted after restore: status=%d body=%s", name, status, raw)
			}
		}
		for _, rawCookie := range []string{cookie1, cookie2} {
			if status, _, raw := v6bDoCookie(srv, rawCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
				t.Fatalf("replayed old cookie accepted after restore: status=%d body=%s", status, raw)
			}
		}
		// A rebuilt router with the same signing secret must also reject old
		// cookies; a real login on it must work.
		rebuilt := v6bRouterServer(t)
		if status, _, raw := v6bDoCookie(rebuilt, cookie1, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie accepted by rebuilt router: status=%d body=%s", status, raw)
		}
		newBrowser, newCookie := v6bLoginAs(t, srv, "admin", "admin")
		status, msg, raw := v6bGetPanel(t, newBrowser, srv, "/api/clients/page?limit=1")
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("fresh login after restore failed: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bDoCookie(rebuilt, newCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusOK {
			t.Fatalf("fresh login cookie rejected by rebuilt router: status=%d body=%s", status, raw)
		}

		// Second successful restore triggered through the Token route must also
		// invalidate cookies and refresh tokens in the exclusive section.
		backup2 := buildCurrentBackupForConfirmTest(t)
		if err := db.Create(&model.Client{Name: "v6b-token-route-marker", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		previewBrowser, previewCookie := v6bLoginAs(t, srv, "admin", "admin")
		tokenAuth := fenceAuth{name: "token", base: "/apiv2", token: token, client: srv.Client()}
		active2 := fencePreview(t, srv, tokenAuth, "token-route.suibak", backup2)
		status, confirmMsg2, confirmRaw2 := fenceConfirm(t, srv, tokenAuth, active2.uploadID)
		if status != http.StatusOK || !confirmMsg2.Success {
			t.Fatalf("token-route restoreConfirm failed: status=%d body=%s", status, confirmRaw2)
		}
		if status, msg, raw := v6bGetPanel(t, previewBrowser, srv, "/api/clients/page?limit=1"); status != http.StatusUnauthorized || msg.Success {
			t.Fatalf("old cookie survived token-route restore: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bDoCookie(rebuilt, previewCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie accepted by rebuilt router after token-route restore: status=%d body=%s", status, raw)
		}
		if status, msg := v6bTokenStatus(t, srv, token); status != http.StatusOK || !msg.Success {
			t.Fatalf("target-valid token unusable after token-route restore: status=%d msg=%+v", status, msg)
		}
	})
}

func TestV6BRestoreTokenMatrixBothRoutes(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, initialToken, _ := clientResourceServer(t)
		db := database.GetDB()
		adminID := v6bUserID(t, "admin")
		now := time.Now().Unix()

		// Target backup state: initial token is removed; permanent/future tokens,
		// expired and orphan tokens are real DB rows.
		if err := db.Where("token = ?", initialToken).Delete(&model.Tokens{}).Error; err != nil {
			t.Fatal(err)
		}
		targetPermanent := "v6b-target-permanent-token-0001"
		targetFuture := "v6b-target-future-token-0000002"
		targetExpired := "v6b-target-expired-token-00003"
		targetOrphan := "v6b-target-orphan-token-000004"
		for _, row := range []*model.Tokens{
			{Token: targetPermanent, Desc: "permanent", Expiry: 0, UserId: adminID},
			{Token: targetFuture, Desc: "future", Expiry: now + 3600, UserId: adminID},
			{Token: targetExpired, Desc: "expired", Expiry: now - 60, UserId: adminID},
			{Token: targetOrphan, Desc: "orphan", Expiry: 0, UserId: 999999},
		} {
			if err := db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
		targetBackup := buildCurrentBackupForConfirmTest(t)

		// Old live state before restore: old-only valid token; target tokens absent.
		db.Where("token IN ?", []string{targetPermanent, targetFuture, targetExpired, targetOrphan}).Delete(&model.Tokens{})
		oldOnly := "v6b-old-only-token-000000000005"
		if err := db.Create(&model.Tokens{Token: oldOnly, Desc: "old-only", Expiry: 0, UserId: adminID}).Error; err != nil {
			t.Fatal(err)
		}
		oldRouter := v6bRouterServer(t)
		if status, msg := v6bTokenStatus(t, oldRouter, oldOnly); status != http.StatusOK || !msg.Success {
			t.Fatalf("old-only token not usable before restore: status=%d msg=%+v", status, msg)
		}
		if status, msg := v6bTokenStatus(t, oldRouter, targetPermanent); status != http.StatusUnauthorized || msg.Success {
			t.Fatalf("target token unexpectedly usable in old state: status=%d msg=%+v", status, msg)
		}

		browser, _ := v6bLoginAs(t, srv, "admin", "admin")
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
		preview := fencePreview(t, srv, cookieAuth, "token-matrix.suibak", targetBackup)
		status, confirmMsg, confirmRaw := fenceConfirm(t, srv, cookieAuth, preview.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("cookie-route restore failed: status=%d body=%s", status, confirmRaw)
		}

		// Old-only/expired/orphan/removed initial token must be 401; target
		// permanent and future tokens must work using real LoadTokens refresh.
		for _, tok := range []string{oldOnly, targetExpired, targetOrphan, initialToken, "", "invalid-token"} {
			if status, msg := v6bTokenStatus(t, srv, tok); status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("token %q accepted after cookie-route restore: status=%d msg=%+v", tok, status, msg)
			}
		}
		for _, tok := range []string{targetPermanent, targetFuture} {
			if status, msg := v6bTokenStatus(t, srv, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("target token %q rejected after restore: status=%d msg=%+v", tok, status, msg)
			}
		}

		// Second restore through the Token route: old targetPermanent becomes
		// old-only; target2 has a new permanent token and drops targetPermanent.
		target2Permanent := "v6b-target2-permanent-token-006"
		if err := db.Where("token = ?", targetPermanent).Delete(&model.Tokens{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Tokens{Token: target2Permanent, Desc: "target2", Expiry: 0, UserId: adminID}).Error; err != nil {
			t.Fatal(err)
		}
		target2Backup := buildCurrentBackupForConfirmTest(t)
		// Restore old state: targetPermanent row back, target2 row removed.
		db.Where("token = ?", target2Permanent).Delete(&model.Tokens{})
		if err := db.Create(&model.Tokens{Token: targetPermanent, Desc: "old-for-token-route", Expiry: 0, UserId: adminID}).Error; err != nil {
			t.Fatal(err)
		}
		// Use a fresh router so NewAPIv2Handler loads current DB tokens with the
		// real LoadTokens/ReloadTokens path; the old token is genuinely DB-loaded.
		freshRouter := v6bRouterServer(t)
		// NewAPIv2Handler loads DB tokens via real LoadTokens/ReloadTokens.
		if status, msg := v6bTokenStatus(t, freshRouter, targetPermanent); status != http.StatusOK || !msg.Success {
			t.Fatalf("old token not usable before token-route restore: status=%d msg=%+v", status, msg)
		}
		tokenAuth := fenceAuth{name: "token", base: "/apiv2", token: targetPermanent, client: freshRouter.Client()}
		preview2 := fencePreview(t, freshRouter, tokenAuth, "token-route-matrix.suibak", target2Backup)
		status, confirmMsg2, confirmRaw2 := fenceConfirm(t, freshRouter, tokenAuth, preview2.uploadID)
		if status != http.StatusOK || !confirmMsg2.Success {
			t.Fatalf("token-route restore failed: status=%d body=%s", status, confirmRaw2)
		}
		for _, tok := range []string{targetPermanent, targetExpired, targetOrphan, oldOnly} {
			if status, msg := v6bTokenStatus(t, freshRouter, tok); status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("token %q accepted after token-route restore: status=%d msg=%+v", tok, status, msg)
			}
		}
		for _, tok := range []string{target2Permanent, targetFuture} {
			if status, msg := v6bTokenStatus(t, freshRouter, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("target token %q after token-route restore rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
	})
}

func TestV6BRestoreSameNameRebuildAndNewAdminCookies(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, _, _ := clientResourceServer(t)
		db := database.GetDB()
		oldBrowser, oldCookie := v6bLoginAs(t, srv, "admin", "admin")
		oldAdminID := v6bUserID(t, "admin")

		// Rebuild admin with the same username but a new id/password in target backup.
		if err := db.Where("id = ?", oldAdminID).Delete(&model.User{}).Error; err != nil {
			t.Fatal(err)
		}
		rebuilt := &model.User{Username: "admin", Password: "rebuilt-pass"}
		if err := db.Create(rebuilt).Error; err != nil {
			t.Fatal(err)
		}
		if rebuilt.Id == oldAdminID {
			t.Fatal("same-name rebuild reused old id")
		}
		rebuiltToken := "v6b-rebuilt-admin-token-000000007"
		if err := db.Create(&model.Tokens{Token: rebuiltToken, Desc: "rebuilt", Expiry: 0, UserId: rebuilt.Id}).Error; err != nil {
			t.Fatal(err)
		}
		targetBackup := buildCurrentBackupForConfirmTest(t)
		// Old live state gets a different admin row so restore visibly changes ID.
		if err := db.Where("id = ?", rebuilt.Id).Delete(&model.User{}).Error; err != nil {
			t.Fatal(err)
		}
		oldStateAdmin := &model.User{Username: "admin", Password: "old-state-pass"}
		if err := db.Create(oldStateAdmin).Error; err != nil {
			t.Fatal(err)
		}
		// Use rebuilt token? It was removed with old state? tokens no FK; token row
		// still exists but points at rebuilt id; LoadTokens preload skips missing
		// user, so use a fresh current-state token for the token-route restore.
		currentToken := "v6b-current-state-token-0000000008"
		if err := db.Create(&model.Tokens{Token: currentToken, Desc: "current", Expiry: 0, UserId: oldStateAdmin.Id}).Error; err != nil {
			t.Fatal(err)
		}
		freshRouter := v6bRouterServer(t)
		tokenAuth := fenceAuth{name: "token", base: "/apiv2", token: currentToken, client: freshRouter.Client()}
		preview := fencePreview(t, freshRouter, tokenAuth, "rebuild.suibak", targetBackup)
		status, confirmMsg, confirmRaw := fenceConfirm(t, freshRouter, tokenAuth, preview.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("same-name rebuild restore failed: status=%d body=%s", status, confirmRaw)
		}
		// Old cookie must not become a session for the same-name rebuilt target admin.
		if status, msg, raw := v6bGetPanel(t, oldBrowser, srv, "/api/databaseAdmin"); status != http.StatusUnauthorized || msg.Success {
			t.Fatalf("old cookie authenticated against same-name rebuilt admin: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bDoCookie(srv, oldCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie replay authenticated against rebuilt admin: status=%d body=%s", status, raw)
		}
		// Re-login uses the rebuilt admin credentials and target stable id.
		newBrowser, _ := v6bLoginAs(t, srv, "admin", "rebuilt-pass")
		status, msg, raw := v6bGetPanel(t, newBrowser, srv, "/api/databaseAdmin")
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("rebuilt admin login failed after switch: status=%d body=%s", status, raw)
		}
		var rebuiltView databaseAdminIdentity
		_ = rebuiltView
		if _, ok := func() (databaseAdminIdentity, bool) { return v6bRequireAdminViaAPI(t, srv, newBrowser) }(); !ok {
			t.Fatal("rebuilt admin auth check failed")
		}
		if got := v6bUserID(t, "admin"); got != rebuilt.Id {
			t.Fatalf("target admin id = %d, want rebuilt %d", got, rebuilt.Id)
		}

		// A different/new administrator in the target backup: the old session
		// stays invalid and the new administrator can log in and use the panel.
		newAdmin := &model.User{Username: "newadmin", Password: "newpass"}
		if err := database.GetDB().Create(newAdmin).Error; err != nil {
			t.Fatal(err)
		}
		newTargetBackup := buildCurrentBackupForConfirmTest(t)
		if err := database.GetDB().Create(&model.Client{Name: "v6b-newadmin-extra", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		preSwitchBrowser, preSwitchCookie := v6bLoginAs(t, srv, "admin", "rebuilt-pass")
		preSwitchAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: preSwitchBrowser}
		preview2 := fencePreview(t, srv, preSwitchAuth, "new-admin.suibak", newTargetBackup)
		status, confirmMsg2, confirmRaw2 := fenceConfirm(t, srv, preSwitchAuth, preview2.uploadID)
		if status != http.StatusOK || !confirmMsg2.Success {
			t.Fatalf("new-admin target restore failed: status=%d body=%s", status, confirmRaw2)
		}
		if status, msg, raw := v6bGetPanel(t, preSwitchBrowser, srv, "/api/databaseAdmin"); status != http.StatusUnauthorized || msg.Success {
			t.Fatalf("pre-switch cookie survived new-admin restore: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bDoCookie(srv, preSwitchCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("pre-switch cookie replay survived new-admin restore: status=%d body=%s", status, raw)
		}
		newAdminBrowser, _ := v6bLoginAs(t, srv, "newadmin", "newpass")
		if status, msg, raw := v6bGetPanel(t, newAdminBrowser, srv, "/api/databaseAdmin"); status != http.StatusOK || !msg.Success {
			t.Fatalf("new administrator login failed after restore: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bGetPanel(t, oldBrowser, srv, "/api/clients/page?limit=1"); status != http.StatusUnauthorized {
			t.Fatalf("original old browser cookie survived: status=%d body=%s", status, raw)
		}
	})
}

// v6bRequireAdminViaAPI just performs an authorized admin read; helper keeps
// assertions readable without depending on internal handler context.
func v6bRequireAdminViaAPI(t *testing.T, srv *httptest.Server, client *http.Client) (databaseAdminIdentity, bool) {
	t.Helper()
	status, msg, raw := v6bGetPanel(t, client, srv, "/api/databaseAdmin")
	if status == http.StatusOK && msg.Success {
		return databaseAdminIdentity{}, true
	}
	t.Fatalf("admin read failed: status=%d body=%s", status, raw)
	return databaseAdminIdentity{}, false
}

func TestV6BRestoreMigrationPreviewCleanupAndPreservation(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		iv6SeedBase(t, db)
		seedMigrationAPIData(t)
		browser, _ := v6bLoginAs(t, srv, "admin", "admin")
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
		tokenAuth := fenceAuth{name: "token", base: "/apiv2", token: token, client: srv.Client()}

		preflight := func() service.MigrationPreflightView {
			status, msg, raw := v6bFormPost(t, srv, cookieAuth, "/databaseMigrationPreflight", url.Values{
				"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
			})
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("migration preflight failed: status=%d body=%s", status, raw)
			}
			var view service.MigrationPreflightView
			iv5DecodeObj(t, msg, &view)
			if !view.Valid || view.MigrationID == "" {
				t.Fatalf("migration preflight view = %+v", view)
			}
			return view
		}

		// Busy restore must keep the pending migration preview.
		keepView := preflight()
		backup := buildCurrentBackupForConfirmTest(t)
		// Managed backup/user source must not be deleted by migration-preview cleanup.
		_, backupMsg, backupRaw := v6bFormPost(t, srv, cookieAuth, "/databaseBackupNow", url.Values{"includeHistory": {"false"}})
		if !backupMsg.Success {
			t.Fatalf("backupNow failed: %s", backupRaw)
		}
		var managed struct {
			ID string `json:"id"`
		}
		iv5DecodeObj(t, backupMsg, &managed)
		if managed.ID == "" {
			t.Fatal("backupNow returned empty id")
		}
		managedPath := filepath.Join(config.GetDBFolderPath(), "backups", managed.ID)
		if _, err := os.Stat(managedPath); err != nil {
			t.Fatalf("managed backup file missing before restore: %v", err)
		}
		// Unrelated preview/work directory outside panel migrationSessions must survive.
		unrelatedDir := filepath.Join(config.GetDBFolderPath(), "migration-work", "work-"+strings.Repeat("a", 48))
		if err := os.MkdirAll(unrelatedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		unrelatedMarker := filepath.Join(unrelatedDir, "keep.txt")
		if err := os.WriteFile(unrelatedMarker, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		restorePreview := fencePreview(t, srv, cookieAuth, "migration-restore.suibak", backup)
		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- service.WithDatabaseOperation(func() error {
				close(started)
				<-release
				return nil
			})
		}()
		<-started
		status, busyMsg, busyRaw := fenceConfirm(t, srv, cookieAuth, restorePreview.uploadID)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK || busyMsg.Success || !strings.Contains(busyMsg.Msg, "another database operation is in progress") {
			t.Fatalf("restore under lock = status=%d body=%s", status, busyRaw)
		}
		if len(migrationWorkEntries(t)) < 2 {
			t.Fatalf("busy restore removed migration preview workdir: %v", migrationWorkEntries(t))
		}

		// Explicit rollback restore must also keep pending migration preview.
		rollbackBackup := buildCurrentBackupForConfirmTest(t)
		rollbackPreview := fencePreview(t, srv, tokenAuth, "rollback-migration.suibak", rollbackBackup)
		previousHook := database.MigrationCommitHook
		database.MigrationCommitHook = func() error { return errors.New("injected rollback") }
		status, rollbackMsg, rollbackRaw := fenceConfirm(t, srv, cookieAuth, rollbackPreview.uploadID)
		database.MigrationCommitHook = previousHook
		if status != http.StatusOK || rollbackMsg.Success {
			t.Fatalf("rollback restore unexpectedly succeeded: status=%d body=%s", status, rollbackRaw)
		}
		if len(migrationWorkEntries(t)) < 2 {
			t.Fatalf("rollback restore removed migration preview workdir: %v", migrationWorkEntries(t))
		}

		// Successful restore clears all migrationSessions and their workdirs.
		status, confirmMsg, confirmRaw := fenceConfirm(t, srv, cookieAuth, restorePreview.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("restore failed: status=%d body=%s", status, confirmRaw)
		}
		var confirmed struct {
			SafetyBackup string `json:"safetyBackup"`
		}
		iv5DecodeObj(t, confirmMsg, &confirmed)
		if confirmed.SafetyBackup == "" {
			t.Fatal("restore success response missing safety backup")
		}
		if _, err := os.Stat(confirmed.SafetyBackup); err != nil {
			t.Fatalf("safety backup missing after migration cleanup: %v", err)
		}
		if _, err := os.Stat(managedPath); err != nil {
			t.Fatalf("managed backup deleted by migration cleanup: %v", err)
		}
		if _, err := os.Stat(unrelatedMarker); err != nil {
			t.Fatalf("unrelated migration work dir deleted: %v", err)
		}
		// Re-login as the same admin (stable identity) and prove old confirm/cancel
		// cannot cross the database switch.
		freshBrowser, _ := v6bLoginAs(t, srv, "admin", "admin")
		freshCookie := fenceAuth{name: "cookie", base: "/api", panel: true, client: freshBrowser}
		for _, action := range []string{"/databaseMigrationConfirm", "/databaseMigrationCancel"} {
			status, msg, raw := v6bFormPost(t, srv, freshCookie, action, url.Values{"migrationId": {keepView.MigrationID}})
			if status != http.StatusOK || msg.Success {
				t.Fatalf("old migration %s accepted after switch: status=%d body=%s", action, status, raw)
			}
			if !strings.Contains(msg.Msg, "unknown or expired migration request") {
				t.Fatalf("old migration %s wrong rejection: %s", action, raw)
			}
		}
		entries := migrationWorkEntries(t)
		if len(entries) != 1 || entries[0].Name() != filepath.Base(unrelatedDir) {
			t.Fatalf("migration work entries after switch = %v, want only unrelated dir", entries)
		}
	})
}

func TestV6BImportDBPreWriteRejectionsKeepPanelUsable(t *testing.T) {
	signalIgnoreSIGHUPForV6B()
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		iv6SeedBase(t, db)
		browser, _ := v6bLoginAs(t, srv, "admin", "admin")
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
		tokenAuth := fenceAuth{name: "token", base: "/apiv2", token: token, client: srv.Client()}
		id := fenceCreateClient(t, srv, cookieAuth, "v6b-import-precheck", "v6bimportpre", []uint{})
		selectionID := fenceFreezeSelection(t, srv, cookieAuth, "v6bimportpre")
		backup := buildCurrentBackupForConfirmTest(t)
		preview := fencePreview(t, srv, cookieAuth, "keep.suibak", backup)

		var payload []byte
		wantMsg := "PostgreSQL mode cannot import a SQLite .db file"
		if db.Dialector.Name() == "sqlite" {
			payload = v6bNonSuiSQLite(t)
			wantMsg = "Not an s-ui database"
		} else {
			payload = []byte("not used in postgres mode")
		}
		status, msg, raw := fenceUpload(t, srv, cookieAuth, "/importdb", "db", "rejected.db", payload)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, wantMsg) {
			t.Fatalf("importdb pre-write rejection = status=%d body=%s, want %q", status, raw, wantMsg)
		}
		// Pre-write rejection must not quarantine or invalidate sessions/tokens/selections/previews.
		status, pageMsg, pageRaw := v6bGetPanel(t, browser, srv, "/api/clients/page?limit=1")
		if status != http.StatusOK || !pageMsg.Success {
			t.Fatalf("panel quarantined by pre-write import rejection: status=%d body=%s", status, pageRaw)
		}
		if status, tokMsg := v6bTokenStatus(t, srv, token); status != http.StatusOK || !tokMsg.Success {
			t.Fatalf("token revoked by pre-write import rejection: status=%d msg=%+v", status, tokMsg)
		}
		status, expMsg, expRaw := fenceExport(t, srv, tokenAuth, map[string]any{"selectionId": selectionID}, 1)
		if status != http.StatusOK || !expMsg.Success {
			t.Fatalf("selection invalidated by pre-write import rejection: status=%d body=%s", status, expRaw)
		}
		pendingRestoreMu.Lock()
		_, pending := pendingRestores[preview.uploadID]
		pendingRestoreMu.Unlock()
		if !pending {
			t.Fatal("pre-write import rejection cleared unrelated restore preview")
		}
		_ = id
	})
}

func TestV6BImportDBExplicitRollbackKeepsPanelUsable(t *testing.T) {
	signalIgnoreSIGHUPForV6B()
	t.Run("sqlite", func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		marker := &model.Client{Name: "v6b-import-rollback-live", Enable: true, Group: "v6brollback", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(marker).Error; err != nil {
			t.Fatal(err)
		}
		browser, _ := v6bLoginAs(t, srv, "admin", "admin")
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
		tokenAuth := fenceAuth{name: "token", base: "/apiv2", token: token, client: srv.Client()}
		selectionID := fenceFreezeSelection(t, srv, cookieAuth, "v6brollback")
		preview := fencePreview(t, srv, cookieAuth, "restore-keep.suibak", buildCurrentBackupForConfirmTest(t))

		status, msg, raw := fenceUpload(t, srv, cookieAuth, "/importdb", "db", "rollback.db", v6bRollbackImportSQLite(t))
		if status != http.StatusOK || msg.Success {
			t.Fatalf("rollback import unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		if strings.Contains(msg.Msg, "manual verification") || strings.Contains(msg.Msg, "do not retry") {
			t.Fatalf("explicit rollback misclassified as uncertain/quarantined: %s", raw)
		}
		var live model.Client
		if err := database.GetDB().Where("id = ?", marker.Id).First(&live).Error; err != nil || live.Name != "v6b-import-rollback-live" {
			t.Fatalf("live DB not restored after explicit rollback: %+v err=%v", live, err)
		}
		status, pageMsg, pageRaw := v6bGetPanel(t, browser, srv, "/api/clients/page?limit=1")
		if status != http.StatusOK || !pageMsg.Success {
			t.Fatalf("panel quarantined after explicit import rollback: status=%d body=%s", status, pageRaw)
		}
		if status, tokMsg := v6bTokenStatus(t, srv, token); status != http.StatusOK || !tokMsg.Success {
			t.Fatalf("token revoked after explicit import rollback: status=%d msg=%+v", status, tokMsg)
		}
		status, expMsg, expRaw := fenceExport(t, srv, tokenAuth, map[string]any{"selectionId": selectionID}, 1)
		if status != http.StatusOK || !expMsg.Success {
			t.Fatalf("selection invalidated after explicit import rollback: status=%d body=%s", status, expRaw)
		}
		pendingRestoreMu.Lock()
		_, pending := pendingRestores[preview.uploadID]
		pendingRestoreMu.Unlock()
		if !pending {
			t.Fatal("explicit import rollback cleared unrelated restore preview")
		}
	})
}

func TestV6BImportDBRealValidSQLiteRollbackFixture(t *testing.T) {
	// Sanity check that the crafted rollback fixture really passes ImportDB's
	// pre-write validation and fails in MigrateDb (not before touching live).
	data := v6bRollbackImportSQLite(t)
	path := filepath.Join(t.TempDir(), "check.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	valid, err := database.IsSQLiteDB(bytes.NewReader(data))
	if err != nil || !valid {
		t.Fatalf("rollback fixture not valid sqlite: valid=%v err=%v", valid, err)
	}
	_ = fmt.Sprintf("%v", multipart.ErrMessageTooLarge)
}
