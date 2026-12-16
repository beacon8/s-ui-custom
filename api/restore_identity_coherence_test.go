package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

type v6bCoherencePair struct {
	srv          *httptest.Server
	handler      *APIv2Handler
	router2      *httptest.Server
	handler2     *APIv2Handler
	browser      *http.Client
	oldCookie    string
	oldTokens    []string
	targetTokens []string
	targetBackup []byte
}

func v6bCoherenceRouterWithHandler(t *testing.T) (*httptest.Server, *APIv2Handler) {
	t.Helper()
	engine := gin.New()
	store := cookie.NewStore([]byte("client-resource-test-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv, apiv2
}

func v6bCoherenceTokenStatus(t *testing.T, srv *httptest.Server, token string) (int, Msg) {
	t.Helper()
	status, _, msg, _ := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2/clients/page?limit=1", token, "", "", false)
	return status, msg
}

func v6bCoherenceSetup(t *testing.T) *v6bCoherencePair {
	t.Helper()
	fenceReset(t)
	fenceSwapRestart(t, func() error { return nil })
	srv, _, baseHandler := clientResourceServer(t)
	db := database.GetDB()
	adminID := v6bUserID(t, "admin")
	targetTokens := []string{
		"v6b-coh-target-permanent-00000001",
		"v6b-coh-target-future-0000000002",
	}
	// Build a target backup containing target-valid tokens, but not old tokens.
	if err := db.Where("1 = 1").Delete(&model.Tokens{}).Error; err != nil {
		t.Fatal(err)
	}
	for i, tok := range targetTokens {
		expiry := int64(0)
		if i > 0 {
			expiry = 4102444800
		}
		if err := db.Create(&model.Tokens{Token: tok, Desc: "coherence-target", Expiry: expiry, UserId: adminID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	targetBackup := buildCurrentBackupForConfirmTest(t)

	// Old live state: target tokens removed, old-only tokens present.
	if err := db.Where("token IN ?", targetTokens).Delete(&model.Tokens{}).Error; err != nil {
		t.Fatal(err)
	}
	oldTokens := []string{
		"v6b-coh-old-only-token-0000000001",
		"v6b-coh-old-only-token-0000000002",
	}
	for _, tok := range oldTokens {
		if err := db.Create(&model.Tokens{Token: tok, Desc: "coherence-old", Expiry: 0, UserId: adminID}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Both actual router/handlers load the old DB state through real LoadTokens.
	baseHandler.ReloadTokens()
	router2, handler2 := v6bCoherenceRouterWithHandler(t)
	for _, tok := range oldTokens {
		for name, router := range map[string]*httptest.Server{"router1": srv, "router2": router2} {
			if status, msg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("%s old token %q not usable before switch: status=%d msg=%+v", name, tok, status, msg)
			}
		}
		for _, router := range []*httptest.Server{srv, router2} {
			for _, targetTok := range targetTokens {
				if status, msg := v6bCoherenceTokenStatus(t, router, targetTok); status != http.StatusUnauthorized || msg.Success {
					t.Fatalf("target token %q unexpectedly usable in old state: status=%d msg=%+v", targetTok, status, msg)
				}
			}
		}
	}
	browser, oldCookie := v6bLoginAs(t, srv, "admin", "admin")
	return &v6bCoherencePair{
		srv: srv, handler: baseHandler, router2: router2, handler2: handler2,
		browser: browser, oldCookie: oldCookie, oldTokens: oldTokens,
		targetTokens: targetTokens, targetBackup: targetBackup,
	}
}

func v6bCoherenceReadDiskState(t *testing.T) panelSessionState {
	t.Helper()
	raw, err := os.ReadFile(panelSessionStatePath())
	if err != nil {
		t.Fatal(err)
	}
	var state panelSessionState
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("decode session state: %v", err)
	}
	return state
}

func v6bCoherenceWriteDiskState(t *testing.T, state panelSessionState) []byte {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	path := panelSessionStatePath()
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestV6BCoherenceTwoRoutersCookieSwitch(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		p := v6bCoherenceSetup(t)
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: p.browser}
		preview := fencePreview(t, p.srv, cookieAuth, "coherence-cookie.suibak", p.targetBackup)
		status, confirmMsg, raw := fenceConfirm(t, p.srv, cookieAuth, preview.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("cookie-route switch failed: status=%d body=%s", status, raw)
		}
		// Old DB-only tokens must be 401 immediately on both actual routers.
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				if status, msg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusUnauthorized || msg.Success {
					t.Fatalf("%s old token %q accepted after cookie-route switch: status=%d msg=%+v", name, tok, status, msg)
				}
			}
		}
		// Triggering router has target-valid tokens.
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, p.srv, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("triggering router target token %q rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
		if status, _, raw := v6bDoCookie(p.srv, p.oldCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived coherence switch: status=%d body=%s", status, raw)
		}
		// The untriggered old router's stale cache rejects old tokens; after a
		// real ReloadTokens it can serve the target generation.
		p.handler2.ReloadTokens()
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, p.router2, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("refreshed old router target token %q rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
		rebuilt, _ := v6bCoherenceRouterWithHandler(t)
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, rebuilt, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("rebuilt router target token %q rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
	})
}

func TestV6BCoherenceTwoRoutersTokenSwitch(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		p := v6bCoherenceSetup(t)
		tokenAuth := fenceAuth{name: "token", base: "/apiv2", token: p.oldTokens[0], client: p.router2.Client()}
		preview := fencePreview(t, p.router2, tokenAuth, "coherence-token.suibak", p.targetBackup)
		status, confirmMsg, raw := fenceConfirm(t, p.router2, tokenAuth, preview.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("token-route switch failed: status=%d body=%s", status, raw)
		}
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				if status, msg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusUnauthorized || msg.Success {
					t.Fatalf("%s old token %q accepted after token-route switch: status=%d msg=%+v", name, tok, status, msg)
				}
			}
		}
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, p.router2, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("triggering token router target token %q rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
		// Old cookie on both routers is rejected by session generation.
		if status, _, raw := v6bDoCookie(p.srv, p.oldCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived token-route switch on router1: status=%d body=%s", status, raw)
		}
		// Untriggered old router reloads target tokens through the real DB path.
		p.handler.ReloadTokens()
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, p.srv, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("refreshed old router target token %q rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
		rebuilt, _ := v6bCoherenceRouterWithHandler(t)
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, rebuilt, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("rebuilt router target token %q rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
	})
}

func TestV6BCoherenceRefreshFailureTwoRoutersSingleGenerationWrite(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		p := v6bCoherenceSetup(t)
		before := v6bCoherenceReadDiskState(t).Generation
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: p.browser}
		preview := fencePreview(t, p.srv, cookieAuth, "coherence-refresh-fail.suibak", p.targetBackup)
		previousLoad := loadTokensForDatabaseSwitch
		loadTokensForDatabaseSwitch = func(a *APIv2Handler) error {
			return errors.New("injected coherence token load failure")
		}
		defer func() { loadTokensForDatabaseSwitch = previousLoad }()
		status, msg, raw := fenceConfirm(t, p.srv, cookieAuth, preview.uploadID)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("refresh failure unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		if !strings.Contains(msg.Msg, "restored") || !strings.Contains(msg.Msg, "authentication") || !strings.Contains(msg.Msg, "manual verification") || !strings.Contains(msg.Msg, "do not retry") {
			t.Fatalf("refresh failure response not explicit: %q", msg.Msg)
		}
		if strings.Contains(msg.Msg, "injected coherence token load failure") {
			t.Fatalf("refresh failure leaked internal error: %q", msg.Msg)
		}
		// While quarantined, both routers block requests with the explicit
		// manual-verification message.
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				status, tmsg := v6bCoherenceTokenStatus(t, router, tok)
				if status != http.StatusOK || tmsg.Success || !strings.Contains(tmsg.Msg, "manual verification") {
					t.Fatalf("%s old token %q not quarantined after refresh failure: status=%d msg=%+v", name, tok, status, tmsg)
				}
			}
		}
		// A failed refresh followed by abandon must persist/invalidate exactly
		// once (g+1), not perform a second advance write (g+2).
		afterState := v6bCoherenceReadDiskState(t)
		if afterState.Generation != before+1 {
			t.Fatalf("session generation after refresh failure = %d, want exactly %d (no abandon retry write)", afterState.Generation, before+1)
		}
		info, err := os.Lstat(panelSessionStatePath())
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Fatalf("session state after refresh failure = %v err=%v", info, err)
		}
		// After test-only verified reset, stale token caches on both routers must
		// reject old DB-only tokens (not just the triggering handler).
		resetDatabaseSwitchFenceForTest()
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				if status, tmsg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusUnauthorized || tmsg.Success {
					t.Fatalf("%s old token %q accepted after refresh failure: status=%d msg=%+v", name, tok, status, tmsg)
				}
			}
		}
		if status, _, raw := v6bDoCookie(p.srv, p.oldCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived refresh failure: status=%d body=%s", status, raw)
		}
		// A rebuilt router loads the target DB generation and tokens.
		rebuilt, _ := v6bCoherenceRouterWithHandler(t)
		for _, tok := range p.targetTokens {
			if status, tmsg := v6bCoherenceTokenStatus(t, rebuilt, tok); status != http.StatusOK || !tmsg.Success {
				t.Fatalf("rebuilt target token %q rejected after refresh failure: status=%d msg=%+v", tok, status, tmsg)
			}
		}
	})
}

func TestV6BCoherenceExplicitRollbackKeepsTokensAndGeneration(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		p := v6bCoherenceSetup(t)
		before := v6bCoherenceReadDiskState(t).Generation
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: p.browser}
		preview := fencePreview(t, p.srv, cookieAuth, "coherence-rollback.suibak", p.targetBackup)
		status, msg, raw := func() (int, Msg, []byte) {
			previousHook := database.MigrationCommitHook
			database.MigrationCommitHook = func() error { return errors.New("injected coherence rollback") }
			defer func() { database.MigrationCommitHook = previousHook }()
			return fenceConfirm(t, p.srv, cookieAuth, preview.uploadID)
		}()
		if status != http.StatusOK || msg.Success {
			t.Fatalf("rollback restore unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				if status, tmsg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusOK || !tmsg.Success {
					t.Fatalf("%s old token %q invalidated by definite rollback: status=%d msg=%+v", name, tok, status, tmsg)
				}
			}
		}
		if status, patchedMsg, pageRaw := v6bGetPanel(t, p.browser, p.srv, "/api/clients/page?limit=1"); status != http.StatusOK || !patchedMsg.Success {
			t.Fatalf("old cookie invalidated by definite rollback: status=%d body=%s", status, pageRaw)
		}
		if after := v6bCoherenceReadDiskState(t).Generation; after != before {
			t.Fatalf("session generation changed on definite rollback: before=%d after=%d", before, after)
		}
		for _, tok := range p.targetTokens {
			if status, tmsg := v6bCoherenceTokenStatus(t, p.srv, tok); status != http.StatusUnauthorized || tmsg.Success {
				t.Fatalf("target token %q accepted after rollback: status=%d msg=%+v", tok, status, tmsg)
			}
		}
	})
}

func TestV6BCoherenceSessionStateAdvanceRejectsDiskMismatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(state *panelSessionState, before uint64)
	}{
		{
			name: "enc-key-mismatch",
			mutate: func(state *panelSessionState, before uint64) {
				// Same authKey, same generation, valid but different encKey.
				state.EncKey = base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, panelSessionKeyBytes))
			},
		},
		{
			name: "generation-ahead",
			mutate: func(state *panelSessionState, before uint64) {
				// Same auth/enc keys, but on-disk generation is already > g+1.
				state.Generation = before + 3
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			t.Setenv("SUI_DB_ENV_FILE", "")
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
			_, rawCookie := v6bLoginAs(t, srv, "admin", "admin")
			before := v6bCoherenceReadDiskState(t).Generation
			tampered := v6bCoherenceReadDiskState(t)
			tc.mutate(&tampered, before)
			written := v6bCoherenceWriteDiskState(t, tampered)
			if err := advancePanelSessionGenerationAfterSwitch(); err == nil {
				t.Fatal("advance accepted mismatched on-disk session state")
			}
			// Original on-disk bytes/mode must be preserved (no overwrite/rollback).
			got, err := os.ReadFile(panelSessionStatePath())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, written) {
				t.Fatalf("mismatched state file was overwritten/rolled back:\nwant=%s\ngot=%s", written, got)
			}
			info, err := os.Lstat(panelSessionStatePath())
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
				t.Fatalf("state file metadata after failed advance = %v err=%v", info, err)
			}
			// In-memory generation advances, invalidating old cookies fail-closed.
			afterGen, err := currentPanelSessionGeneration()
			if err != nil || afterGen <= before {
				t.Fatalf("in-memory generation after failed advance = %d err=%v, want > %d", afterGen, err, before)
			}
			if status, _, raw := v6bDoCookie(srv, rawCookie, http.MethodGet, "/api/clients/page?limit=1", ""); status != http.StatusUnauthorized {
				t.Fatalf("old cookie survived failed advance: status=%d body=%s", status, raw)
			}
			// What remains readable on disk is the original tampered state, not our write.
			disk := v6bCoherenceReadDiskState(t)
			if disk.Generation != tampered.Generation || disk.AuthKey != tampered.AuthKey || disk.EncKey != tampered.EncKey {
				t.Fatalf("disk state changed after failed advance: %+v want %+v", disk, tampered)
			}
		})
	}
}
