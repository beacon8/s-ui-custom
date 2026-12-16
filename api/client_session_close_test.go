package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

type crpSessionCloseHTTPResult struct {
	ClientID uint64 `json:"clientId"`
	ID       string `json:"id"`
	Closed   bool   `json:"closed"`
}

func crpSessionHTTPCloseReq(t *testing.T, client *http.Client, srvURL, base, token string, panelXHR bool, id uint, sessionID, body string) (int, http.Header, Msg) {
	t.Helper()
	target := fmt.Sprintf("%s%s/clients/%d/sessions/%s/close", srvURL, base, id, sessionID)
	status, hdr, msg, _ := iv6Req(t, client, http.MethodPost, target, token, "", body, panelXHR)
	return status, hdr, msg
}

func crpSessionHTTPCloseOK(t *testing.T, msg Msg, hdr http.Header, id uint, sessionID string) crpSessionCloseHTTPResult {
	t.Helper()
	if !msg.Success || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("close success=%v cacheNoStore=%v code=%s", msg.Success, hdr.Get("Cache-Control") == "no-store", iv6ErrorCode(t, msg))
	}
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal("encode close result failed")
	}
	var res crpSessionCloseHTTPResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal("decode close result failed")
	}
	if res.ClientID != uint64(id) || res.ID != sessionID || !res.Closed {
		t.Fatalf("close result idMatch=%v closed=%v", res.ClientID == uint64(id), res.Closed)
	}
	return res
}

func crpSessionHTTPCloseErr(t *testing.T, msg Msg, hdr http.Header, wantCode string) {
	t.Helper()
	if msg.Success || hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("close error success=%v cacheNoStore=%v", msg.Success, hdr.Get("Cache-Control") == "no-store")
	}
	code, _ := crpSessionHTTPError(t, msg)
	if code != wantCode {
		t.Fatalf("close error code=%s want=%s", code, wantCode)
	}
}

func TestClientSessionCloseHTTPDualAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal("seed settings failed")
		}
		db := database.GetDB()
		diagCore := core.NewCore()
		cfgSvc := service.NewConfigService(diagCore)
		t.Cleanup(func() {
			if diagCore.IsRunning() {
				if err := cfgSvc.StopCore(); err != nil {
					t.Error("stop diagnostic core failed")
				}
			}
			service.NewConfigService(nil)
		})
		if err := cfgSvc.SetMaintenance(true); err != nil {
			t.Fatal("maintenance on failed")
		}
		port := crpHTTPFreePort(t)
		inboundPayload, err := json.Marshal(map[string]any{
			"type": "vless", "tag": "crp-close-in", "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": port,
		})
		if err != nil {
			t.Fatal("encode inbound payload failed")
		}
		if _, err := cfgSvc.Save("inbounds", "new", inboundPayload, "", "admin", "panel.example"); err != nil {
			t.Fatal("save loopback inbound failed")
		}
		var inbound model.Inbound
		if err := db.Where("tag = ?", "crp-close-in").First(&inbound).Error; err != nil {
			t.Fatal("load loopback inbound failed")
		}
		panel := loginClientResource(t, srv)
		tokenClient := srv.Client()
		aliceID := crpSessionHTTPCreateClient(t, panel, srv.URL, "", true, "crp-close-http-alice", inbound.Id)
		bobID := crpSessionHTTPCreateClient(t, panel, srv.URL, "", true, "crp-close-http-bob", inbound.Id)
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatal("maintenance off/start failed")
		}
		if !diagCore.IsRunning() || diagCore.ClientIdentities()["crp-close-http-alice"] != uint64(aliceID) || diagCore.ClientIdentities()["crp-close-http-bob"] != uint64(bobID) {
			t.Fatal("core start identities missing close fixtures")
		}
		tracker := diagCore.GetInstance().SessionTracker()
		pAlice := identity.Principal{ClientID: uint64(aliceID), Name: "crp-close-http-alice"}
		pBob := identity.Principal{ClientID: uint64(bobID), Name: "crp-close-http-bob"}
		// Synthetic stable Principal sessions against the real tracker (not VLESS;
		// real loopback VLESS sessions are covered in service client_session tests).
		target := crpSessionHTTPOpen(t, tracker, uint64(aliceID), "crp-close-http-alice", "192.0.2.10:40000", &pAlice, "")
		sibling := crpSessionHTTPOpen(t, tracker, uint64(aliceID), "crp-close-http-alice", "192.0.2.11:40000", &pAlice, "")
		bobSession := crpSessionHTTPOpen(t, tracker, uint64(bobID), "crp-close-http-bob", "192.0.2.12:40000", &pBob, "")

		// Both auth paths return sessionRef per item and never return credentials.
		pageMsg, rawPage, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), "?limit=10")
		page := crpSessionHTTPDecodePage(t, pageMsg)
		if len(page.Items) != 2 {
			t.Fatal("alice close page items wrong")
		}
		var targetItem, siblingItem crpSessionHTTPItem
		for _, item := range page.Items {
			if item.SessionRef == "" || len(item.SessionRef) < 1 || len(item.SessionRef) > 512 || strings.ContainsAny(item.SessionRef, "+/=") {
				t.Fatal("sessionRef missing or not URL-safe length")
			}
			for _, r := range item.SessionRef {
				if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
					t.Fatal("sessionRef contains non-URL-safe character")
				}
			}
			if item.ID == fmt.Sprintf("%d", target.id) {
				targetItem = item
			}
			if item.ID == fmt.Sprintf("%d", sibling.id) {
				siblingItem = item
			}
		}
		if targetItem.SessionRef == "" || siblingItem.SessionRef == "" || targetItem.SessionRef == siblingItem.SessionRef {
			t.Fatal("sessionRef not per-session")
		}
		for _, forbidden := range []string{`"rule"`, `"config"`, `"uuid"`, `"authGen"`, `"identityName"`, `"token"`} {
			if strings.Contains(string(rawPage), forbidden) {
				t.Fatal("close fixture page leaked forbidden key")
			}
		}
		tokenPageMsg, _, _ := crpSessionHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, strconv.FormatUint(uint64(bobID), 10), "")
		tokenPage := crpSessionHTTPDecodePage(t, tokenPageMsg)
		if len(tokenPage.Items) != 1 || tokenPage.Items[0].ID != fmt.Sprintf("%d", bobSession.id) || tokenPage.Items[0].SessionRef == "" {
			t.Fatal("bob token page sessionRef missing")
		}
		bobItem := tokenPage.Items[0]

		// Unauthorized both routes.
		anon := srv.Client()
		for _, tc := range []struct {
			base, token string
			panelXHR    bool
		}{
			{"/api", "", true},
			{"/apiv2", "", false},
			{"/apiv2", "invalid-close-token", false},
		} {
			status, _, _, _ := iv6Req(t, anon, http.MethodPost, fmt.Sprintf("%s%s/clients/%d/sessions/%d/close", srv.URL, tc.base, aliceID, target.id), tc.token, "", fmt.Sprintf(`{"sessionRef":%q}`, targetItem.SessionRef), tc.panelXHR)
			if status != http.StatusUnauthorized {
				t.Fatalf("unauthorized close %s status=%d, want 401", tc.base, status)
			}
		}

		// Request validation: only sessionRef, canonical session path id.
		validBody := fmt.Sprintf(`{"sessionRef":%q}`, targetItem.SessionRef)
		for _, badBody := range []string{
			`{}`, `{"sessionRef":null}`, `{"sessionRef":12}`, `{"sessionRef":""}`,
			`{"sessionRef":"` + strings.Repeat("A", 513) + `"}`,
			`{"sessionRef":"bad space"}`, `{"sessionRef":"ok","extra":1}`, `{`,
		} {
			status, hdr, msg := crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, aliceID, strconv.FormatUint(target.id, 10), badBody)
			if status != http.StatusOK || msg.Success || hdr.Get("Cache-Control") != "no-store" {
				t.Fatal("invalid close body not rejected")
			}
		}
		for _, badSessionID := range []string{"0", "01", "-1", "1x", "1.0"} {
			status, hdr, msg := crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, aliceID, badSessionID, validBody)
			if status != http.StatusOK {
				t.Fatal("invalid session path status not resource JSON")
			}
			crpSessionHTTPCloseErr(t, msg, hdr, "INVALID_ID")
		}
		if tracker.ClientSessions(uint64(aliceID), 0, 10).Total != 2 || tracker.ClientSessions(uint64(bobID), 0, 10).Total != 1 {
			t.Fatal("invalid HTTP close removed a session")
		}

		// Cross-client / wrong-session / malformed refs are stale and non-destructive.
		for _, tc := range []struct {
			id        uint
			sessionID string
			ref       string
		}{
			{bobID, strconv.FormatUint(target.id, 10), targetItem.SessionRef},
			{aliceID, strconv.FormatUint(sibling.id, 10), targetItem.SessionRef},
			{aliceID, strconv.FormatUint(target.id, 10), "not-base64-ref"},
			{aliceID, strconv.FormatUint(target.id, 10), siblingItem.SessionRef},
		} {
			status, hdr, msg := crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, tc.id, tc.sessionID, fmt.Sprintf(`{"sessionRef":%q}`, tc.ref))
			if status != http.StatusOK {
				t.Fatal("stale close status not resource JSON")
			}
			crpSessionHTTPCloseErr(t, msg, hdr, "SESSION_STALE")
		}
		status, hdr, msg := crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, 999999, strconv.FormatUint(target.id, 10), validBody)
		if status != http.StatusOK {
			t.Fatal("missing client close status not resource JSON")
		}
		crpSessionHTTPCloseErr(t, msg, hdr, "CLIENT_NOT_FOUND")

		// Successful close via Cookie; repeat is SESSION_STALE; audit once.
		var auditBefore int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "closeSession").Count(&auditBefore).Error; err != nil {
			t.Fatal("count close audit failed")
		}
		status, hdr, msg = crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, aliceID, strconv.FormatUint(target.id, 10), validBody)
		if status != http.StatusOK {
			t.Fatal("cookie close status not JSON")
		}
		crpSessionHTTPCloseOK(t, msg, hdr, aliceID, strconv.FormatUint(target.id, 10))
		if tracker.ClientSessions(uint64(aliceID), 0, 10).Total != 1 || tracker.ClientSessions(uint64(bobID), 0, 10).Total != 1 {
			t.Fatal("cookie close affected sibling or bob")
		}
		var auditRow model.Changes
		if err := db.Where("key = ? AND action = ?", "clients", "closeSession").Order("id desc").First(&auditRow).Error; err != nil {
			t.Fatal("close audit row missing")
		}
		if auditRow.Actor != "admin" || strings.Contains(string(auditRow.Obj), targetItem.SessionRef) {
			t.Fatal("close audit actor/content invalid")
		}
		var auditAfter int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "closeSession").Count(&auditAfter).Error; err != nil {
			t.Fatal("count close audit repeat failed")
		}
		if auditAfter != auditBefore+1 {
			t.Fatal("close audit count wrong")
		}
		status, hdr, msg = crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, aliceID, strconv.FormatUint(target.id, 10), validBody)
		if status != http.StatusOK {
			t.Fatal("repeat close status not JSON")
		}
		crpSessionHTTPCloseErr(t, msg, hdr, "SESSION_STALE")
		var auditAfterRepeat int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "closeSession").Count(&auditAfterRepeat).Error; err != nil {
			t.Fatal("count close audit repeat2 failed")
		}
		if auditAfterRepeat != auditAfter {
			t.Fatal("repeat stale close wrote audit")
		}

		// Successful close via DB Token + ReloadTokens.
		status, hdr, msg = crpSessionHTTPCloseReq(t, tokenClient, srv.URL, "/apiv2", token, false, bobID, bobItem.ID, fmt.Sprintf(`{"sessionRef":%q}`, bobItem.SessionRef))
		if status != http.StatusOK {
			t.Fatal("token close status not JSON")
		}
		crpSessionHTTPCloseOK(t, msg, hdr, bobID, bobItem.ID)
		if tracker.ClientSessions(uint64(bobID), 0, 10).Total != 0 {
			t.Fatal("token close left bob session")
		}

		// Same-name unmanaged ambiguity rejects close without removing sibling.
		unmanaged := crpSessionHTTPOpen(t, tracker, 0, "crp-close-http-alice", "192.0.2.13:40000", nil, "")
		status, hdr, msg = crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, aliceID, siblingItem.ID, fmt.Sprintf(`{"sessionRef":%q}`, siblingItem.SessionRef))
		if status != http.StatusOK {
			t.Fatal("ambiguous close status not JSON")
		}
		crpSessionHTTPCloseErr(t, msg, hdr, "DEPENDENCY_UNAVAILABLE")
		if tracker.ClientSessions(uint64(aliceID), 0, 10).Total != 1 {
			t.Fatal("ambiguous close removed sibling")
		}
		unmanaged.close()

		// Stopped core -> unavailable; restart new generation reusing session id 1
		// rejects the old ref and leaves the new session untouched.
		restartPageMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), "")
		restartPage := crpSessionHTTPDecodePage(t, restartPageMsg)
		if len(restartPage.Items) != 1 {
			t.Fatal("restart close fixture page invalid")
		}
		oldRef := restartPage.Items[0].SessionRef
		oldSessionID := restartPage.Items[0].ID
		if err := cfgSvc.StopCore(); err != nil {
			t.Fatal("stop diagnostic core failed")
		}
		status, hdr, msg = crpSessionHTTPCloseReq(t, panel, srv.URL, "/api", "", true, aliceID, oldSessionID, fmt.Sprintf(`{"sessionRef":%q}`, oldRef))
		if status != http.StatusOK {
			t.Fatal("stopped close status not JSON")
		}
		crpSessionHTTPCloseErr(t, msg, hdr, "DEPENDENCY_UNAVAILABLE")
		if err := cfgSvc.StartCore(); err != nil {
			t.Fatal("restart diagnostic core failed")
		}
		newTracker := diagCore.GetInstance().SessionTracker()
		if newTracker == tracker {
			t.Fatal("restart did not replace tracker")
		}
		newPair := crpSessionHTTPOpen(t, newTracker, uint64(aliceID), "crp-close-http-alice", "192.0.2.20:40000", &pAlice, "")
		status, hdr, msg = crpSessionHTTPCloseReq(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, oldSessionID, fmt.Sprintf(`{"sessionRef":%q}`, oldRef))
		if status != http.StatusOK {
			t.Fatal("stale cross-generation close status not JSON")
		}
		crpSessionHTTPCloseErr(t, msg, hdr, "SESSION_STALE")
		if newTracker.ClientSessions(uint64(aliceID), 0, 10).Total != 1 {
			t.Fatal("old generation ref removed new session")
		}
		freshMsg, _, _ := crpSessionHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, strconv.FormatUint(uint64(aliceID), 10), "")
		freshPage := crpSessionHTTPDecodePage(t, freshMsg)
		if len(freshPage.Items) != 1 {
			t.Fatal("fresh generation page invalid")
		}
		status, hdr, msg = crpSessionHTTPCloseReq(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, freshPage.Items[0].ID, fmt.Sprintf(`{"sessionRef":%q}`, freshPage.Items[0].SessionRef))
		if status != http.StatusOK {
			t.Fatal("fresh close status not JSON")
		}
		crpSessionHTTPCloseOK(t, msg, hdr, aliceID, freshPage.Items[0].ID)
		if newTracker.ClientSessions(uint64(aliceID), 0, 10).Total != 0 {
			t.Fatal("fresh close left new session")
		}
		_ = newPair

		// Revoking the DB token rejects the next close/read after ReloadTokens.
		if err := db.Where("token = ?", token).Delete(&model.Tokens{}).Error; err != nil {
			t.Fatal("delete close fixture token failed")
		}
		apiv2.ReloadTokens()
		status, _, _, _ = iv6Req(t, tokenClient, http.MethodPost, fmt.Sprintf("%s/apiv2/clients/%d/sessions/%d/close", srv.URL, aliceID, sibling.id), token, "", fmt.Sprintf(`{"sessionRef":%q}`, siblingItem.SessionRef), false)
		if status != http.StatusUnauthorized {
			t.Fatalf("revoked token close status=%d, want 401", status)
		}
	})
}
