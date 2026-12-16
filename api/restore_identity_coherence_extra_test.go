package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestV6BCoherenceLateNormalReloadTokensDoesNotPublish(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		p := v6bCoherenceSetup(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var hookMu sync.Mutex
		blocked := false
		afterPanelTokensLoadedForTestHook = func() {
			hookMu.Lock()
			if blocked {
				hookMu.Unlock()
				return
			}
			blocked = true
			hookMu.Unlock()
			close(entered)
			<-release
		}
		t.Cleanup(func() { afterPanelTokensLoadedForTestHook = nil })
		done := make(chan struct{})
		go func() {
			p.handler2.ReloadTokens()
			close(done)
		}()
		fenceWaitSignal(t, entered, "late normal ReloadTokens after real load")
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: p.browser}
		preview := fencePreview(t, p.srv, cookieAuth, "late-reload.suibak", p.targetBackup)
		status, confirmMsg, raw := fenceConfirm(t, p.srv, cookieAuth, preview.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			releaseFn()
			t.Fatalf("switch during late ReloadTokens failed: status=%d body=%s", status, raw)
		}
		releaseFn()
		fenceWaitSignal(t, done, "late normal ReloadTokens completion")
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				if status, msg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusUnauthorized || msg.Success {
					t.Fatalf("%s old token %q accepted after late ReloadTokens: status=%d msg=%+v", name, tok, status, msg)
				}
			}
		}
		// The late old load was discarded, so the old router must not have
		// published target tokens until an explicit current-epoch reload.
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, p.router2, tok); status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("late old ReloadTokens published target token %q into old router: status=%d msg=%+v", tok, status, msg)
			}
		}
		p.handler2.ReloadTokens()
		for _, tok := range p.targetTokens {
			if status, msg := v6bCoherenceTokenStatus(t, p.router2, tok); status != http.StatusOK || !msg.Success {
				t.Fatalf("explicit current-epoch reload target token %q rejected: status=%d msg=%+v", tok, status, msg)
			}
		}
	})
}

func TestV6BCoherenceLateSwitchRefreshEpochChangeRejectsPublish(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		p := v6bCoherenceSetup(t)
		before := v6bCoherenceReadDiskState(t).Generation
		afterPanelTokensLoadedForTestHook = func() {
			afterPanelTokensLoadedForTestHook = nil
			advancePanelTokenEpoch()
		}
		t.Cleanup(func() { afterPanelTokensLoadedForTestHook = nil })
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: p.browser}
		preview := fencePreview(t, p.srv, cookieAuth, "late-switch-refresh.suibak", p.targetBackup)
		status, msg, raw := fenceConfirm(t, p.srv, cookieAuth, preview.uploadID)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("epoch-changed switch refresh unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		if !strings.Contains(msg.Msg, "authentication") || !strings.Contains(msg.Msg, "manual verification") || !strings.Contains(msg.Msg, "do not retry") {
			t.Fatalf("epoch-changed switch refresh response not explicit: %q", msg.Msg)
		}
		if got := v6bCoherenceReadDiskState(t).Generation; got != before+1 {
			t.Fatalf("session generation after epoch-changed refresh = %d, want %d", got, before+1)
		}
		resetDatabaseSwitchFenceForTest()
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				if status, tmsg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusUnauthorized || tmsg.Success {
					t.Fatalf("%s old token %q accepted after epoch-changed refresh: status=%d msg=%+v", name, tok, status, tmsg)
				}
			}
		}
		if status, tmsg := v6bCoherenceTokenStatus(t, p.srv, p.targetTokens[0]); status != http.StatusUnauthorized || tmsg.Success {
			t.Fatalf("target token published from epoch-changed refresh: status=%d msg=%+v", status, tmsg)
		}
		rebuilt, _ := v6bCoherenceRouterWithHandler(t)
		for _, tok := range p.targetTokens {
			if status, tmsg := v6bCoherenceTokenStatus(t, rebuilt, tok); status != http.StatusOK || !tmsg.Success {
				t.Fatalf("rebuilt router target token %q rejected: status=%d msg=%+v", tok, status, tmsg)
			}
		}
	})
}

func TestV6BCoherenceSessionStateFIFOOpenNonBlocking(t *testing.T) {
	t.Run("lstat-to-open-swap", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		resetPanelSessionStateForTest()
		t.Cleanup(resetPanelSessionStateForTest)
		if _, _, err := PanelSessionStoreKeys(); err != nil {
			t.Fatal(err)
		}
		before, err := currentPanelSessionGeneration()
		if err != nil {
			t.Fatal(err)
		}
		statePath := panelSessionStatePath()
		var once sync.Once
		beforePanelSessionStateOpenForTestHook = func() {
			once.Do(func() {
				_ = os.Remove(statePath)
				if err := syscall.Mkfifo(statePath, 0o600); err != nil {
					t.Errorf("mkfifo state swap: %v", err)
				}
			})
		}
		t.Cleanup(func() { beforePanelSessionStateOpenForTestHook = nil })
		resultCh := make(chan error, 1)
		go func() { resultCh <- advancePanelSessionGenerationAfterSwitch() }()
		select {
		case err := <-resultCh:
			if err == nil {
				t.Fatal("advance accepted FIFO swapped between lstat and open")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("advance blocked opening FIFO after lstat/open swap")
		}
		info, err := os.Lstat(statePath)
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("state path after FIFO swap = %v err=%v", info, err)
		}
		after, err := currentPanelSessionGeneration()
		if err != nil || after <= before {
			t.Fatalf("in-memory generation after FIFO failure = %d err=%v, want > %d", after, err, before)
		}
	})

	t.Run("fresh-load-fifo", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		resetPanelSessionStateForTest()
		t.Cleanup(resetPanelSessionStateForTest)
		sdir := filepath.Join(dir, panelSessionStateDirName)
		if err := os.Mkdir(sdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(sdir, panelSessionStateFileName), 0o600); err != nil {
			t.Fatal(err)
		}
		resultCh := make(chan error, 1)
		go func() {
			_, _, err := PanelSessionStoreKeys()
			resultCh <- err
		}()
		select {
		case err := <-resultCh:
			if err == nil {
				t.Fatal("fresh load accepted FIFO state path")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("fresh load blocked opening FIFO state path")
		}
	})
}

func TestV6BCoherenceRefreshFailureSessionWriteFailureNotRetried(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		p := v6bCoherenceSetup(t)
		statePath := panelSessionStatePath()
		original, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		before := v6bCoherenceReadDiskState(t).Generation
		if err := os.Chmod(statePath, 0o644); err != nil {
			t.Fatal(err)
		}
		cookieAuth := fenceAuth{name: "cookie", base: "/api", panel: true, client: p.browser}
		preview := fencePreview(t, p.srv, cookieAuth, "session-write-fail.suibak", p.targetBackup)
		status, msg, raw := fenceConfirm(t, p.srv, cookieAuth, preview.uploadID)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("unsafe session write failure unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		if !strings.Contains(msg.Msg, "authentication") || !strings.Contains(msg.Msg, "manual verification") || !strings.Contains(msg.Msg, "do not retry") {
			t.Fatalf("unsafe session write response not explicit: %q", msg.Msg)
		}
		got, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(got, original) {
			t.Fatalf("session state file was modified on failed advance: err=%v", err)
		}
		info, err := os.Lstat(statePath)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o644 {
			t.Fatalf("session state metadata changed on failed advance: %v err=%v", info, err)
		}
		if after := v6bCoherenceReadDiskState(t).Generation; after != before {
			t.Fatalf("on-disk generation changed on failed advance: before=%d after=%d", before, after)
		}
		memGen, err := currentPanelSessionGeneration()
		if err != nil || memGen <= before {
			t.Fatalf("in-memory generation after failed write = %d err=%v, want > %d", memGen, err, before)
		}
		resetDatabaseSwitchFenceForTest()
		for _, tok := range p.oldTokens {
			for name, router := range map[string]*httptest.Server{"router1": p.srv, "router2": p.router2} {
				if status, tmsg := v6bCoherenceTokenStatus(t, router, tok); status != http.StatusUnauthorized || tmsg.Success {
					t.Fatalf("%s old token %q accepted after session write failure: status=%d msg=%+v", name, tok, status, tmsg)
				}
			}
		}
	})
}

func TestV6BCoherenceNormalReloadTokensFailureKeepsCurrentCache(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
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
	adminID := v6bUserID(t, "admin")
	token := "v6b-coh-normal-reload-failure-01"
	if err := database.GetDB().Create(&model.Tokens{Token: token, Desc: "normal", Expiry: 0, UserId: adminID}).Error; err != nil {
		t.Fatal(err)
	}
	router, handler := v6bCoherenceRouterWithHandler(t)
	if status, msg := v6bCoherenceTokenStatus(t, router, token); status != http.StatusOK || !msg.Success {
		t.Fatalf("token not usable before normal ReloadTokens failure: status=%d msg=%+v", status, msg)
	}
	if err := database.GetDB().Migrator().DropTable(&model.Tokens{}); err != nil {
		t.Fatal(err)
	}
	handler.ReloadTokens()
	// Existing normal ReloadTokens failure semantics: failed load leaves the
	// current-epoch cache intact (unlike switch refresh which clears it).
	if status, msg := v6bCoherenceTokenStatus(t, router, token); status != http.StatusOK || !msg.Success {
		t.Fatalf("normal ReloadTokens failure dropped current token cache: status=%d msg=%+v", status, msg)
	}
}
