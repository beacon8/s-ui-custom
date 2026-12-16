package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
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
)

func v6bStartSQLiteServer(t *testing.T) (*httptest.Server, string, *http.Client) {
	t.Helper()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	resetPanelSessionStateForTest()
	t.Cleanup(resetPanelSessionStateForTest)
	srv, token, _ := clientResourceServer(t)
	browser, _ := v6bLoginAs(t, srv, "admin", "admin")
	return srv, token, browser
}

func v6bSnapshotSQLite(t *testing.T) []byte {
	t.Helper()
	db := database.GetDB()
	if err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
		t.Fatalf("wal checkpoint: %v", err)
	}
	data, err := os.ReadFile(config.GetDBPath())
	if err != nil {
		t.Fatalf("read sqlite snapshot: %v", err)
	}
	valid, err := database.IsSQLiteDB(bytes.NewReader(data))
	if err != nil || !valid {
		t.Fatalf("snapshot sqlite valid=%v err=%v", valid, err)
	}
	return data
}

func TestV6BRestoreAuthRefreshFailureQuarantines(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restartCalls int32
		fenceSwapRestart(t, func() error { restartCalls++; return nil })
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		if err := db.Create(&model.Client{Name: "v6b-auth-refresh-marker", Enable: true, Group: "v6bauthref", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		backup := buildCurrentBackupForConfirmTest(t)
		if err := db.Create(&model.Client{Name: "v6b-auth-refresh-extra", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		browser, oldCookie := v6bLoginAs(t, srv, "admin", "admin")
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
		oldSelection := fenceFreezeSelection(t, srv, cookieAuth, "v6bauthref")
		preview := fencePreview(t, srv, cookieAuth, "auth-refresh-fail.suibak", backup)
		stale := fencePreview(t, srv, cookieAuth, "stale.suibak", backup)

		previousLoad := loadTokensForDatabaseSwitch
		loadTokensForDatabaseSwitch = func(a *APIv2Handler) error { return errors.New("injected token load failure") }
		defer func() { loadTokensForDatabaseSwitch = previousLoad }()
		status, confirmMsg, confirmRaw := fenceConfirm(t, srv, cookieAuth, preview.uploadID)
		if status != http.StatusOK || confirmMsg.Success {
			t.Fatalf("auth refresh failure unexpectedly succeeded: status=%d body=%s", status, confirmRaw)
		}
		if !strings.Contains(confirmMsg.Msg, "restored") || !strings.Contains(confirmMsg.Msg, "authentication") || !strings.Contains(confirmMsg.Msg, "manual verification") || !strings.Contains(confirmMsg.Msg, "do not retry") {
			t.Fatalf("auth refresh failure response not explicit: %q", confirmMsg.Msg)
		}
		if strings.Contains(confirmMsg.Msg, "injected token load failure") {
			t.Fatalf("auth refresh failure leaked internal error: %q", confirmMsg.Msg)
		}
		if restartCalls != 0 {
			t.Fatalf("auth refresh failure called triggerRestart %d times", restartCalls)
		}
		var restored model.Client
		if err := db.Where("name = ?", "v6b-auth-refresh-marker").First(&restored).Error; err != nil {
			t.Fatalf("database was not actually restored before refresh failure: %v", err)
		}
		var extra int64
		db.Model(&model.Client{}).Where("name = ?", "v6b-auth-refresh-extra").Count(&extra)
		if extra != 0 {
			t.Fatalf("database restore not committed before auth refresh failure: extra=%d", extra)
		}
		if fencePendingCount() != 0 {
			t.Fatalf("auth refresh failure left pending previews: %d", fencePendingCount())
		}
		if _, err := os.Stat(stale.path); !os.IsNotExist(err) {
			t.Fatalf("auth refresh failure left stale preview file: %v", err)
		}
		for _, a := range []fenceAuth{cookieAuth, {name: "token", base: "/apiv2", token: token, client: srv.Client()}} {
			status, msg, raw := fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
			fenceAssertQuarantined(t, status, msg, raw)
		}
		// Test-only reset: old cookie and token cache are gone; fresh login works.
		resetDatabaseSwitchFenceForTest()
		if status, _, raw := v6bDoCookie(srv, oldCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived auth refresh failure: status=%d body=%s", status, raw)
		}
		if status, msg := v6bTokenStatus(t, srv, token); status != http.StatusUnauthorized || msg.Success {
			t.Fatalf("old token cache survived auth refresh failure: status=%d msg=%+v", status, msg)
		}
		freshBrowser, _ := v6bLoginAs(t, srv, "admin", "admin")
		if status, msg, raw := v6bGetPanel(t, freshBrowser, srv, "/api/clients/page?limit=1"); status != http.StatusOK || !msg.Success {
			t.Fatalf("fresh login failed after auth refresh failure: status=%d body=%s", status, raw)
		}
		_ = oldSelection
	})
}

func TestV6BImportDBAuthSwitchBothRoutes(t *testing.T) {
	signalIgnoreSIGHUPForV6B()
	for _, entry := range []string{"cookie", "token"} {
		t.Run(entry, func(t *testing.T) {
			fenceReset(t)
			fenceSwapRestart(t, func() error { return nil })
			srv, initialToken, browser := v6bStartSQLiteServer(t)
			db := database.GetDB()
			adminID := v6bUserID(t, "admin")
			targetToken := "v6b-import-target-token-0000009"
			if err := db.Create(&model.Tokens{Token: targetToken, Desc: "import-target", Expiry: 0, UserId: adminID}).Error; err != nil {
				t.Fatal(err)
			}
			// Target snapshot keeps targetToken but drops initialToken.
			if err := db.Where("token = ?", initialToken).Delete(&model.Tokens{}).Error; err != nil {
				t.Fatal(err)
			}
			source := &model.Client{Name: "v6b-import-auth-original", Enable: true, Group: "v6bimportauth", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(source).Error; err != nil {
				t.Fatal(err)
			}
			snapshot := v6bSnapshotSQLite(t)
			// Old live state has initialToken back (still cached in handler from
			// startup) and no targetToken row.
			db.Where("token = ?", targetToken).Delete(&model.Tokens{})
			if err := db.Create(&model.Tokens{Token: initialToken, Desc: "old-only", Expiry: 0, UserId: adminID}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Client{}).Where("id = ?", source.Id).Update("name", "v6b-import-auth-mutated").Error; err != nil {
				t.Fatal(err)
			}
			if status, msg := v6bTokenStatus(t, srv, initialToken); status != http.StatusOK || !msg.Success {
				t.Fatalf("old token not usable before import: status=%d msg=%+v", status, msg)
			}
			if status, msg := v6bTokenStatus(t, srv, targetToken); status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("target token unexpectedly usable before import: status=%d msg=%+v", status, msg)
			}
			importer := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
			if entry == "token" {
				importer = fenceAuth{name: "token", base: "/apiv2", token: initialToken, client: srv.Client()}
			}
			status, msg, raw := fenceUpload(t, srv, importer, "/importdb", "db", "auth-snapshot.db", snapshot)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("importdb via %s failed: status=%d body=%s", entry, status, raw)
			}
			// Old cookie must be 401 immediately after import switch.
			if status, msg, raw := v6bGetPanel(t, browser, srv, "/api/clients/page?limit=1"); status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("old cookie survived importdb via %s: status=%d body=%s", entry, status, raw)
			}
			if status, msg := v6bTokenStatus(t, srv, initialToken); status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("old-only token survived importdb via %s: status=%d msg=%+v", entry, status, msg)
			}
			if status, msg := v6bTokenStatus(t, srv, targetToken); status != http.StatusOK || !msg.Success {
				t.Fatalf("target token rejected after importdb via %s: status=%d msg=%+v", entry, status, msg)
			}
			var restored model.Client
			if err := database.GetDB().Where("id = ?", source.Id).First(&restored).Error; err != nil || restored.Name != "v6b-import-auth-original" {
				t.Fatalf("same-id imported data = %+v err=%v", restored, err)
			}
			freshBrowser, _ := v6bLoginAs(t, srv, "admin", "admin")
			if status, msg, raw := v6bGetPanel(t, freshBrowser, srv, "/api/clients/page?limit=1"); status != http.StatusOK || !msg.Success {
				t.Fatalf("fresh login failed after importdb via %s: status=%d body=%s", entry, status, raw)
			}
		})
	}
}

func TestV6BImportDBCommittedAndUnknownStageQuarantine(t *testing.T) {
	signalIgnoreSIGHUPForV6B()
	for _, stageCase := range []struct {
		name        string
		stage       database.ImportDBStage
		wantPhrases []string
	}{
		{name: "committed-restart-failure", stage: database.ImportDBStageCommitted, wantPhrases: []string{"imported", "restart", "manual verification", "do not retry"}},
		{name: "unknown-outcome", stage: database.ImportDBStageUnknown, wantPhrases: []string{"uncertain", "manual verification", "do not retry"}},
	} {
		t.Run(stageCase.name, func(t *testing.T) {
			fenceReset(t)
			var restartCalls int32
			fenceSwapRestart(t, func() error { restartCalls++; return nil })
			srv, token, browser := v6bStartSQLiteServer(t)
			db := database.GetDB()
			adminID := v6bUserID(t, "admin")
			targetToken := fmt.Sprintf("v6b-import-stage-%s-0123456789", stageCase.name)
			if len(targetToken) > 64 {
				targetToken = targetToken[:64]
			}
			_ = adminID
			source := &model.Client{Name: "v6b-import-stage-original", Enable: true, Group: "v6bimportstage", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(source).Error; err != nil {
				t.Fatal(err)
			}
			targetTokRow := &model.Tokens{Token: targetToken, Desc: "stage-target", Expiry: 0, UserId: adminID}
			if err := db.Create(targetTokRow).Error; err != nil {
				t.Fatal(err)
			}
			snapshot := v6bSnapshotSQLite(t)
			if err := db.Model(&model.Client{}).Where("id = ?", source.Id).Update("name", "v6b-import-stage-mutated").Error; err != nil {
				t.Fatal(err)
			}
			oldSelection := fenceFreezeSelection(t, srv, fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}, "v6bimportstage")
			preview := fencePreview(t, srv, fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}, "stale.suibak", buildCurrentBackupForConfirmTest(t))

			previousImport := importDatabaseFile
			importDatabaseFile = func(file multipart.File) error {
				if err := database.ImportDB(file); err != nil {
					return err
				}
				return &database.ImportDBError{Stage: stageCase.stage, Err: errors.New("injected stage sentinel")}
			}
			defer func() { importDatabaseFile = previousImport }()
			status, msg, raw := fenceUpload(t, srv, fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}, "/importdb", "db", "stage.db", snapshot)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("%s import unexpectedly succeeded: status=%d body=%s", stageCase.name, status, raw)
			}
			for _, phrase := range stageCase.wantPhrases {
				if !strings.Contains(strings.ToLower(msg.Msg), phrase) {
					t.Fatalf("%s response missing %q: %s", stageCase.name, phrase, raw)
				}
			}
			if strings.Contains(msg.Msg, "injected stage sentinel") {
				t.Fatalf("%s leaked raw internal error: %s", stageCase.name, raw)
			}
			if restartCalls != 0 {
				t.Fatalf("%s called triggerRestart", stageCase.name)
			}
			var restored model.Client
			if err := database.GetDB().Where("id = ?", source.Id).First(&restored).Error; err != nil || restored.Name != "v6b-import-stage-original" {
				t.Fatalf("%s DB was not actually imported: %+v err=%v", stageCase.name, restored, err)
			}
			// Old preview cleared, old selection invalidated, quarantine blocks both auth methods.
			if _, err := os.Stat(preview.path); !os.IsNotExist(err) {
				t.Fatalf("%s left stale preview file: %v", stageCase.name, err)
			}
			for _, a := range []fenceAuth{{name: "cookie", base: "/api", panel: true, client: browser}, {name: "token", base: "/apiv2", token: token, client: srv.Client()}} {
				status, qmsg, qraw := fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
				fenceAssertQuarantined(t, status, qmsg, qraw)
			}
			resetDatabaseSwitchFenceForTest()
			if status, _, raw := fenceReq(t, srv, fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}, http.MethodGet, "/clients/page?limit=1", "", ""); status != http.StatusUnauthorized {
				t.Fatalf("%s old cookie survived quarantine reset: status=%d body=%s", stageCase.name, status, raw)
			}
			if status, _, raw := fenceReq(t, srv, fenceAuth{name: "token", base: "/apiv2", token: token, client: srv.Client()}, http.MethodGet, "/clients/page?limit=1", "", ""); status != http.StatusUnauthorized {
				t.Fatalf("%s old token cache survived quarantine reset: status=%d body=%s", stageCase.name, status, raw)
			}
			freshBrowser, _ := v6bLoginAs(t, srv, "admin", "admin")
			if status, pageMsg, pageRaw := v6bGetPanel(t, freshBrowser, srv, "/api/clients/page?limit=1"); status != http.StatusOK || !pageMsg.Success {
				t.Fatalf("%s fresh login failed after quarantine reset: status=%d body=%s", stageCase.name, status, pageRaw)
			}
			freshAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: freshBrowser}
			status, oldMsg, oldRaw := fenceExport(t, srv, freshAuth, map[string]any{"selectionId": oldSelection}, 1)
			if status != http.StatusOK || oldMsg.Success {
				t.Fatalf("%s old selection survived switch after verification re-login: status=%d body=%s", stageCase.name, status, oldRaw)
			}
			fenceErrorCodeIn(t, oldMsg, "SELECTION_NOT_FOUND", "SELECTION_EXPIRED")
			status, previewMsg, previewRaw := fenceConfirm(t, srv, freshAuth, preview.uploadID)
			if status != http.StatusOK || previewMsg.Success || strings.Contains(previewMsg.Msg, "Invalid login") {
				t.Fatalf("%s old preview after verified re-login = status=%d body=%s", stageCase.name, status, previewRaw)
			}
			newSelection := fenceFreezeSelection(t, srv, freshAuth, "v6bimportstage")
			if status, newMsg, newRaw := fenceExport(t, srv, freshAuth, map[string]any{"selectionId": newSelection}, 10); status != http.StatusOK || !newMsg.Success {
				t.Fatalf("%s new selection after verified re-login failed: status=%d body=%s", stageCase.name, status, newRaw)
			}
			newRouter := v6bRouterServer(t)
			if status, tokMsg := v6bTokenStatus(t, newRouter, targetToken); status != http.StatusOK || !tokMsg.Success {
				t.Fatalf("%s target token unavailable after new router reload: status=%d msg=%+v", stageCase.name, status, tokMsg)
			}
		})
	}
}

func TestV6BImportDBAuthRefreshFailureQuarantines(t *testing.T) {
	signalIgnoreSIGHUPForV6B()
	t.Run("sqlite-token-route", func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, browser := v6bStartSQLiteServer(t)
		db := database.GetDB()
		adminID := v6bUserID(t, "admin")
		source := &model.Client{Name: "v6b-import-refresh-original", Enable: true, Group: "v6bimportrefresh", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(source).Error; err != nil {
			t.Fatal(err)
		}
		targetToken := "v6b-import-refresh-target-0000010"
		if err := db.Create(&model.Tokens{Token: targetToken, Desc: "target", Expiry: 0, UserId: adminID}).Error; err != nil {
			t.Fatal(err)
		}
		snapshot := v6bSnapshotSQLite(t)
		if err := db.Model(&model.Client{}).Where("id = ?", source.Id).Update("name", "v6b-import-refresh-mutated").Error; err != nil {
			t.Fatal(err)
		}
		oldSelection := fenceFreezeSelection(t, srv, fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}, "v6bimportrefresh")
		preview := fencePreview(t, srv, fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}, "stale.suibak", buildCurrentBackupForConfirmTest(t))

		previousLoad := loadTokensForDatabaseSwitch
		loadTokensForDatabaseSwitch = func(a *APIv2Handler) error { return errors.New("injected import token load failure") }
		defer func() { loadTokensForDatabaseSwitch = previousLoad }()
		importer := fenceAuth{name: "token", base: "/apiv2", token: token, client: srv.Client()}
		status, msg, raw := fenceUpload(t, srv, importer, "/importdb", "db", "refresh.db", snapshot)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("import auth refresh failure unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		if !strings.Contains(msg.Msg, "imported") || !strings.Contains(msg.Msg, "authentication") || !strings.Contains(msg.Msg, "manual verification") || !strings.Contains(msg.Msg, "do not retry") {
			t.Fatalf("import auth refresh failure not explicit: %q", msg.Msg)
		}
		if strings.Contains(msg.Msg, "injected import token load failure") {
			t.Fatalf("import auth refresh failure leaked internal error: %q", msg.Msg)
		}
		var restored model.Client
		if err := database.GetDB().Where("id = ?", source.Id).First(&restored).Error; err != nil || restored.Name != "v6b-import-refresh-original" {
			t.Fatalf("import auth refresh failure DB not imported: %+v err=%v", restored, err)
		}
		if _, err := os.Stat(preview.path); !os.IsNotExist(err) {
			t.Fatalf("import auth refresh failure left stale preview: %v", err)
		}
		for _, a := range []fenceAuth{{name: "cookie", base: "/api", panel: true, client: browser}, importer} {
			status, qmsg, qraw := fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
			fenceAssertQuarantined(t, status, qmsg, qraw)
		}
		resetDatabaseSwitchFenceForTest()
		if status, oldMsg, _ := fenceExport(t, srv, fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}, map[string]any{"selectionId": oldSelection}, 1); status == http.StatusOK && oldMsg.Success {
			t.Fatal("old selection survived import auth refresh failure")
		}
		if status, tokMsg := v6bTokenStatus(t, srv, token); status != http.StatusUnauthorized || tokMsg.Success {
			t.Fatalf("old token cache survived import auth refresh failure: status=%d msg=%+v", status, tokMsg)
		}
		freshBrowser, _ := v6bLoginAs(t, srv, "admin", "admin")
		if status, pageMsg, pageRaw := v6bGetPanel(t, freshBrowser, srv, "/api/clients/page?limit=1"); status != http.StatusOK || !pageMsg.Success {
			t.Fatalf("fresh login after import auth refresh failure failed: status=%d body=%s", status, pageRaw)
		}
		// New router performs a real LoadTokens/ReloadTokens from the target DB.
		newRouter := v6bRouterServer(t)
		if status, tokMsg := v6bTokenStatus(t, newRouter, targetToken); status != http.StatusOK || !tokMsg.Success {
			t.Fatalf("target token after new router rejected: status=%d msg=%+v", status, tokMsg)
		}
	})
}

func v6bProductionEngine(t *testing.T) *gin.Engine {
	t.Helper()
	authKey, encKey, err := PanelSessionStoreKeys()
	if err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	store := cookie.NewStore(authKey, encKey)
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	engine.NoRoute(func(c *gin.Context) {
		if !IsLogin(c) {
			c.Redirect(http.StatusTemporaryRedirect, "/login")
			return
		}
		c.String(http.StatusOK, "ok")
	})
	return engine
}

func TestV6BSessionStateSecurityRememberMeAndFailClosed(t *testing.T) {
	t.Run("remember-me-and-switch-invalidation", func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		resetPanelSessionStateForTest()
		t.Cleanup(resetPanelSessionStateForTest)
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
		srv := httptest.NewServer(v6bProductionEngine(t))
		defer srv.Close()
		browser, rawCookie := v6bLoginAs(t, srv, "admin", "admin")
		status, msg, raw := v6bGetPanel(t, browser, srv, "/api/clients/page?limit=1")
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("production-key login failed: status=%d body=%s", status, raw)
		}
		if strings.Contains(rawCookie, "admin") || strings.Contains(rawCookie, "password") {
			t.Fatalf("cookie leaked plaintext identity/password: %s", rawCookie)
		}
		// Normal non-switch restart: clear cached state and rebuild router using
		// persisted install-private keys; remember-me cookie stays valid.
		resetPanelSessionStateForTest()
		restarted := httptest.NewServer(v6bProductionEngine(t))
		defer restarted.Close()
		if status, _, raw := v6bDoCookie(restarted, rawCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusOK {
			t.Fatalf("remember-me cookie failed across normal restart: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bDoCookie(restarted, rawCookie, http.MethodGet, "/app", ""); status != http.StatusOK {
			t.Fatalf("remember-me cookie failed NoRoute login check after normal restart: status=%d body=%s", status, raw)
		}
		// A database switch advances generation; rebuilt router rejects old cookie.
		if err := advancePanelSessionGenerationAfterSwitch(); err != nil {
			t.Fatal(err)
		}
		resetPanelSessionStateForTest()
		rebuilt := httptest.NewServer(v6bProductionEngine(t))
		defer rebuilt.Close()
		if status, _, raw := v6bDoCookie(rebuilt, rawCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived session generation switch: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bDoCookie(rebuilt, rawCookie, http.MethodGet, "/app", ""); status != http.StatusTemporaryRedirect {
			t.Fatalf("old cookie passed NoRoute IsLogin after switch: status=%d body=%s", status, raw)
		}
		newBrowser, newCookie := v6bLoginAs(t, rebuilt, "admin", "admin")
		if status, msg, raw := v6bGetPanel(t, newBrowser, rebuilt, "/api/clients/page?limit=1"); status != http.StatusOK || !msg.Success {
			t.Fatalf("fresh login after generation switch failed: status=%d body=%s", status, raw)
		}
		if status, _, raw := v6bDoCookie(rebuilt, newCookie, http.MethodGet, "/app", ""); status != http.StatusOK {
			t.Fatalf("fresh cookie failed NoRoute IsLogin after switch: status=%d body=%s", status, raw)
		}
		dirInfo, err := os.Lstat(panelSessionDirPath())
		if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("session dir metadata = %v err=%v", dirInfo, err)
		}
		stateInfo, err := os.Lstat(panelSessionStatePath())
		if err != nil || !stateInfo.Mode().IsRegular() || stateInfo.Mode()&os.ModeSymlink != 0 || stateInfo.Mode().Perm() != 0o600 {
			t.Fatalf("session state file metadata = %v err=%v", stateInfo, err)
		}
	})

	t.Run("unsafe-paths-fail-closed-without-chmod", func(t *testing.T) {
		setup := func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			t.Setenv("SUI_DB_FOLDER", dir)
			t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			resetPanelSessionStateForTest()
			t.Cleanup(resetPanelSessionStateForTest)
			return dir
		}
		t.Run("dir-0755", func(t *testing.T) {
			dir := setup(t)
			sdir := filepath.Join(dir, panelSessionStateDirName)
			if err := os.Mkdir(sdir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(sdir, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("0755 session dir accepted")
			}
			info, err := os.Lstat(sdir)
			if err != nil || info.Mode().Perm() != 0o755 {
				t.Fatalf("session dir mode changed: %v err=%v", info, err)
			}
		})
		t.Run("dir-symlink", func(t *testing.T) {
			dir := setup(t)
			outside := t.TempDir()
			if err := os.Symlink(outside, filepath.Join(dir, panelSessionStateDirName)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("symlink session dir accepted")
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("symlink target was modified: entries=%v err=%v", entries, err)
			}
		})
		t.Run("state-file-0644", func(t *testing.T) {
			dir := setup(t)
			sdir := filepath.Join(dir, panelSessionStateDirName)
			if err := os.Mkdir(sdir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(sdir, panelSessionStateFileName)
			if err := os.WriteFile(path, []byte(`{"version":1,"generation":1,"authKey":"`+strings.Repeat("A", 43)+`","encKey":"`+strings.Repeat("B", 43)+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("0644 state file accepted")
			}
			info, err := os.Lstat(path)
			if err != nil || info.Mode().Perm() != 0o644 {
				t.Fatalf("state file mode changed: %v err=%v", info, err)
			}
		})
		t.Run("state-file-symlink", func(t *testing.T) {
			dir := setup(t)
			sdir := filepath.Join(dir, panelSessionStateDirName)
			if err := os.Mkdir(sdir, 0o700); err != nil {
				t.Fatal(err)
			}
			outsideFile := filepath.Join(t.TempDir(), "outside.json")
			if err := os.WriteFile(outsideFile, []byte(`{"version":1,"generation":1,"authKey":"`+strings.Repeat("A", 43)+`","encKey":"`+strings.Repeat("B", 43)+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outsideFile, filepath.Join(sdir, panelSessionStateFileName)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("symlink state file accepted")
			}
			data, err := os.ReadFile(outsideFile)
			if err != nil || !strings.Contains(string(data), `"generation":1`) {
				t.Fatalf("symlink target modified: %s err=%v", data, err)
			}
		})
		t.Run("corrupt-state-fail-closed", func(t *testing.T) {
			dir := setup(t)
			sdir := filepath.Join(dir, panelSessionStateDirName)
			if err := os.Mkdir(sdir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sdir, panelSessionStateFileName), []byte(`{"version":1,"generation":0,"authKey":"bad"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("corrupt state file accepted")
			}
		})
		t.Run("session-dir-is-file", func(t *testing.T) {
			dir := setup(t)
			path := filepath.Join(dir, panelSessionStateDirName)
			if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("session dir path regular file accepted")
			}
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
				t.Fatalf("session dir path file modified: %v err=%v", info, err)
			}
		})
		t.Run("state-is-directory", func(t *testing.T) {
			dir := setup(t)
			sdir := filepath.Join(dir, panelSessionStateDirName)
			if err := os.Mkdir(sdir, 0o700); err != nil {
				t.Fatal(err)
			}
			stateDir := filepath.Join(sdir, panelSessionStateFileName)
			if err := os.Mkdir(stateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("state directory accepted as state file")
			}
			info, err := os.Lstat(stateDir)
			if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
				t.Fatalf("state directory modified: %v err=%v", info, err)
			}
		})
		t.Run("parent-symlink", func(t *testing.T) {
			realParent := t.TempDir()
			linkParent := filepath.Join(t.TempDir(), "parent-link")
			if err := os.Symlink(realParent, linkParent); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SUI_DB_FOLDER", linkParent)
			t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
			resetPanelSessionStateForTest()
			t.Cleanup(resetPanelSessionStateForTest)
			if _, _, err := PanelSessionStoreKeys(); err == nil {
				t.Fatal("symlink data folder accepted for panel session state")
			}
			if entries, err := os.ReadDir(realParent); err != nil || len(entries) != 0 {
				t.Fatalf("symlink data folder target modified: entries=%v err=%v", entries, err)
			}
		})
	})
}

func TestV6BSessionStateMutationRevalidatedOnAdvance(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	resetPanelSessionStateForTest()
	t.Cleanup(resetPanelSessionStateForTest)
	if _, _, err := PanelSessionStoreKeys(); err != nil {
		t.Fatal(err)
	}
	before, err := currentPanelSessionGeneration()
	if err != nil {
		t.Fatal(err)
	}
	// Cached generation is served without disk reads; now make the state file
	// unsafe and ensure the switch bump fails closed while advancing in memory.
	if err := os.Chmod(panelSessionStatePath(), 0o644); err != nil {
		t.Fatal(err)
	}
	if cached, err := currentPanelSessionGeneration(); err != nil || cached != before {
		t.Fatalf("cached generation after chmod = %d err=%v, want %d", cached, err, before)
	}
	if err := advancePanelSessionGenerationAfterSwitch(); err == nil {
		t.Fatal("advance accepted unsafe state file")
	}
	after, err := currentPanelSessionGeneration()
	if err != nil || after <= before {
		t.Fatalf("failed advance did not invalidate in-memory cookies: before=%d after=%d err=%v", before, after, err)
	}
	// State file was not silently chmodded back.
	info, err := os.Lstat(panelSessionStatePath())
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("unsafe state file mode changed: %v err=%v", info, err)
	}
}

func TestV6BImportDBClearsMigrationPreviews(t *testing.T) {
	signalIgnoreSIGHUPForV6B()
	t.Run("sqlite", func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, _, _, browser := fenceStartSQLiteServer(t)
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		seedMigrationAPIData(t)
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
		status, preMsg, preRaw := v6bFormPost(t, srv, cookieAuth, "/databaseMigrationPreflight", url.Values{
			"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
		})
		if status != http.StatusOK || !preMsg.Success {
			t.Fatalf("migration preflight failed: status=%d body=%s", status, preRaw)
		}
		var view service.MigrationPreflightView
		iv5DecodeObj(t, preMsg, &view)
		if view.MigrationID == "" || len(migrationWorkEntries(t)) != 1 {
			t.Fatalf("migration preview state = %+v entries=%v", view, migrationWorkEntries(t))
		}
		snapshot := v6bSnapshotSQLite(t)
		status, importMsg, importRaw := fenceUpload(t, srv, cookieAuth, "/importdb", "db", "migration-clear.db", snapshot)
		if status != http.StatusOK || !importMsg.Success {
			t.Fatalf("importdb failed: status=%d body=%s", status, importRaw)
		}
		if entries := migrationWorkEntries(t); len(entries) != 0 {
			t.Fatalf("importdb left migration workdirs: %v", entries)
		}
		freshBrowser, _ := v6bLoginAs(t, srv, "admin", "admin")
		freshAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: freshBrowser}
		for _, action := range []string{"/databaseMigrationConfirm", "/databaseMigrationCancel"} {
			status, msg, raw := v6bFormPost(t, srv, freshAuth, action, url.Values{"migrationId": {view.MigrationID}})
			if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "unknown or expired migration request") {
				t.Fatalf("old migration %s after importdb = status=%d body=%s", action, status, raw)
			}
		}
	})
}

func TestV6BRestoreUncertainCommitClearsMigrationPreviews(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, _, _, browser := fenceStartSQLiteServer(t)
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		seedMigrationAPIData(t)
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: browser}
		status, preMsg, preRaw := v6bFormPost(t, srv, cookieAuth, "/databaseMigrationPreflight", url.Values{
			"sourceKind": {"snapshot"}, "targetKind": {"sqlite"}, "includeHistory": {"true"},
		})
		if status != http.StatusOK || !preMsg.Success {
			t.Fatalf("migration preflight failed: status=%d body=%s", status, preRaw)
		}
		var view service.MigrationPreflightView
		iv5DecodeObj(t, preMsg, &view)
		if view.MigrationID == "" || len(migrationWorkEntries(t)) != 1 {
			t.Fatalf("migration preview state = %+v entries=%v", view, migrationWorkEntries(t))
		}
		preview := fencePreview(t, srv, cookieAuth, "uncertain-migration.suibak", buildCurrentBackupForConfirmTest(t))
		status, msg, raw := fenceConfirmWithUncertainCommit(t, srv, cookieAuth, preview.uploadID, errors.New("injected uncertain commit"))
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "uncertain") || !strings.Contains(msg.Msg, "manual verification") {
			t.Fatalf("uncertain restore response = status=%d body=%s", status, raw)
		}
		if entries := migrationWorkEntries(t); len(entries) != 0 {
			t.Fatalf("uncertain restore left migration workdirs: %v", entries)
		}
		resetDatabaseSwitchFenceForTest()
		freshBrowser, _ := v6bLoginAs(t, srv, "admin", "admin")
		freshAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: freshBrowser}
		for _, action := range []string{"/databaseMigrationConfirm", "/databaseMigrationCancel"} {
			status, errMsg, errRaw := v6bFormPost(t, srv, freshAuth, action, url.Values{"migrationId": {view.MigrationID}})
			if status != http.StatusOK || errMsg.Success || !strings.Contains(errMsg.Msg, "unknown or expired migration request") {
				t.Fatalf("old migration %s after uncertain switch = status=%d body=%s", action, status, errRaw)
			}
		}
	})
}
