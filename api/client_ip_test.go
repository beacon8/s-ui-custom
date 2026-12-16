package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

type crpIPHTTPItem struct {
	IP       string `json:"ip"`
	Sessions int    `json:"sessions"`
	Since    int64  `json:"since"`
}

type crpIPHTTPPage struct {
	ClientID   uint64          `json:"clientId"`
	Count      int             `json:"count"`
	Limit      int             `json:"limit"`
	IPs        []crpIPHTTPItem `json:"ips"`
	NextCursor string          `json:"nextCursor"`
	SampledAt  int64           `json:"sampledAt"`
}

func crpIPHTTPPageDecode(t *testing.T, msg Msg) crpIPHTTPPage {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal("encode IP page failed")
	}
	var page crpIPHTTPPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal("decode IP page failed")
	}
	return page
}

func crpIPHTTPGet(t *testing.T, client *http.Client, srvURL, base, token string, panelXHR bool, id uint, query string) (Msg, []byte, http.Header) {
	t.Helper()
	target := fmt.Sprintf("%s%s/clients/%d/ips%s", srvURL, base, id, query)
	status, hdr, msg, raw := iv6Req(t, client, http.MethodGet, target, token, "", "", panelXHR)
	if status != http.StatusOK {
		t.Fatalf("IPs GET status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatal("IPs response missing Cache-Control no-store")
	}
	return msg, raw, hdr
}

func crpIPHTTPCreateClient(t *testing.T, panel *http.Client, srvURL, name string, inboundID, ipLimit uint) uint {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"enable":true,"ipLimit":%d,"inbounds":[%d]}`, name, ipLimit, inboundID)
	status, _, msg, _ := iv6Req(t, panel, http.MethodPost, srvURL+"/api/clients", "", "", body, true)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("create IP fixture client status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
	}
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal("encode created IP fixture failed")
	}
	var created v76CRUDResult
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == 0 {
		t.Fatal("decode created IP fixture failed")
	}
	return created.ID
}

func TestClientIPPageHTTPDualAuthDualBackend(t *testing.T) {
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
			"type": "vless", "tag": "crp-ip-in", "enable": true,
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
		if err := db.Where("tag = ?", "crp-ip-in").First(&inbound).Error; err != nil {
			t.Fatal("load loopback inbound failed")
		}
		panel := loginClientResource(t, srv)
		tokenClient := srv.Client()
		aliceID := crpIPHTTPCreateClient(t, panel, srv.URL, "crp-ip-http-alice", inbound.Id, 7)
		bobID := crpIPHTTPCreateClient(t, panel, srv.URL, "crp-ip-http-bob", inbound.Id, 0)
		carolID := crpIPHTTPCreateClient(t, panel, srv.URL, "crp-ip-http-carol", inbound.Id, 0)
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatal("maintenance off/start failed")
		}
		if !diagCore.IsRunning() || diagCore.ClientIdentities()["crp-ip-http-alice"] != uint64(aliceID) {
			t.Fatal("core start identities missing IP fixtures")
		}
		// Real tracker with synthesized stable Principal sessions (not VLESS); the
		// service VLESS tests cover real protocol traffic.
		tracker := diagCore.GetInstance().SessionTracker()
		pAlice := identity.Principal{ClientID: uint64(aliceID), Name: "crp-ip-http-alice"}
		pBob := identity.Principal{ClientID: uint64(bobID), Name: "crp-ip-http-bob"}
		a10a := crpSessionHTTPOpen(t, tracker, uint64(aliceID), "crp-ip-http-alice", "192.0.2.10:40000", &pAlice, "")
		a10b := crpSessionHTTPOpen(t, tracker, uint64(aliceID), "crp-ip-http-alice", "192.0.2.10:40001", &pAlice, "")
		a11 := crpSessionHTTPOpen(t, tracker, uint64(aliceID), "crp-ip-http-alice", "192.0.2.11:40000", &pAlice, "")
		a6 := crpSessionHTTPOpen(t, tracker, uint64(aliceID), "crp-ip-http-alice", "[2001:db8:1:2::1]:40000", &pAlice, "")
		b20 := crpSessionHTTPOpen(t, tracker, uint64(bobID), "crp-ip-http-bob", "192.0.2.20:40000", &pBob, "")
		b21 := crpSessionHTTPOpen(t, tracker, uint64(bobID), "crp-ip-http-bob", "192.0.2.21:40000", &pBob, "")
		_ = a10a
		_ = a10b
		_ = a11
		_ = a6
		_ = b20
		_ = b21

		// Unauthorized both paths + old userIps route remains untouched.
		anon := srv.Client()
		status, _, _, _ := iv6Req(t, anon, http.MethodGet, fmt.Sprintf("%s/api/clients/%d/ips", srv.URL, aliceID), "", "", "", true)
		if status != http.StatusUnauthorized {
			t.Fatalf("anonymous panel IPs status=%d, want 401", status)
		}
		status, _, _, _ = iv6Req(t, anon, http.MethodGet, fmt.Sprintf("%s/apiv2/clients/%d/ips", srv.URL, aliceID), "", "", "", false)
		if status != http.StatusUnauthorized {
			t.Fatalf("anonymous token IPs status=%d, want 401", status)
		}
		status, _, _, _ = iv6Req(t, tokenClient, http.MethodGet, fmt.Sprintf("%s/apiv2/clients/%d/ips", srv.URL, aliceID), "invalid-ip-token", "", "", false)
		if status != http.StatusUnauthorized {
			t.Fatalf("invalid token IPs status=%d, want 401", status)
		}
		status, _, oldMsg, _ := iv6Req(t, panel, http.MethodGet, srv.URL+"/api/userIps?user=crp-ip-http-alice", "", "", "", true)
		if status != http.StatusOK || !oldMsg.Success {
			t.Fatal("old userIps route changed")
		}

		cookieMsg, rawPage, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "")
		cookiePage := crpIPHTTPPageDecode(t, cookieMsg)
		if !cookieMsg.Success || cookiePage.ClientID != uint64(aliceID) || cookiePage.Count != 3 || cookiePage.Limit != 7 || len(cookiePage.IPs) != 3 || cookiePage.NextCursor != "" || cookiePage.SampledAt <= 0 {
			t.Fatalf("cookie IP page shape clientMatch=%v count=%d limit=%d ips=%d nextEmpty=%v", cookiePage.ClientID == uint64(aliceID), cookiePage.Count, cookiePage.Limit, len(cookiePage.IPs), cookiePage.NextCursor == "")
		}
		if cookiePage.IPs[0].IP != "2001:db8:1:2::/64" || cookiePage.IPs[1].IP != "192.0.2.11/32" || cookiePage.IPs[2].IP != "192.0.2.10/32" || cookiePage.IPs[2].Sessions != 2 {
			t.Fatalf("cookie IP prefixes wrong: %s/%d %s/%d %s/%d", cookiePage.IPs[0].IP, cookiePage.IPs[0].Sessions, cookiePage.IPs[1].IP, cookiePage.IPs[1].Sessions, cookiePage.IPs[2].IP, cookiePage.IPs[2].Sessions)
		}
		for _, item := range cookiePage.IPs {
			if item.Since <= 0 || item.Since > cookiePage.SampledAt/1000+5 {
				t.Fatal("IP since not unix seconds")
			}
		}
		for _, forbidden := range []string{`"user"`, `"config"`, `"uuid"`, `"token"`, `"sessionRef"`} {
			if strings.Contains(string(rawPage), forbidden) {
				t.Fatal("IP page JSON leaked forbidden key")
			}
		}
		tokenDefault, _, _ := crpIPHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, "")
		tokenDefaultPage := crpIPHTTPPageDecode(t, tokenDefault)
		if !tokenDefault.Success || tokenDefaultPage.Count != 3 || tokenDefaultPage.Limit != 7 || len(tokenDefaultPage.IPs) != 3 {
			t.Fatal("token default IP page invalid")
		}

		// Pagination 1/50/100/101 with opaque cursor and response limit = IP limit.
		oneMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "?limit=1")
		onePage := crpIPHTTPPageDecode(t, oneMsg)
		if !oneMsg.Success || len(onePage.IPs) != 1 || onePage.Count != 3 || onePage.Limit != 7 || onePage.NextCursor == "" {
			t.Fatal("limit=1 IP page invalid")
		}
		hundredMsg, _, _ := crpIPHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, "?limit=100")
		hundredPage := crpIPHTTPPageDecode(t, hundredMsg)
		if !hundredMsg.Success || len(hundredPage.IPs) != 3 || hundredPage.Count != 3 || hundredPage.Limit != 7 || hundredPage.NextCursor != "" {
			t.Fatal("limit=100 IP page invalid")
		}
		tailMsg, _, _ := crpIPHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, "?limit=1&cursor="+urlQueryEscape(onePage.NextCursor))
		tailPage := crpIPHTTPPageDecode(t, tailMsg)
		if !tailMsg.Success || len(tailPage.IPs) != 1 || tailPage.IPs[0].IP == onePage.IPs[0].IP {
			t.Fatal("token continuation IP page invalid")
		}
		for _, query := range []string{"?limit=101", "?limit=0", "?limit=abc", "?limit=-1"} {
			msg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, query)
			code, field := crpSessionHTTPError(t, msg)
			if msg.Success || code != "INVALID_PAGINATION" || field != "limit" {
				t.Fatalf("invalid IP limit code=%s field=%s", code, field)
			}
		}
		badCursorMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "?cursor=bad-cursor")
		code, _ := crpSessionHTTPError(t, badCursorMsg)
		if badCursorMsg.Success || code != "INVALID_CURSOR" {
			t.Fatal("malformed IP cursor not rejected")
		}
		bobPageMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, bobID, "?limit=1")
		bobPage := crpIPHTTPPageDecode(t, bobPageMsg)
		if !bobPageMsg.Success || bobPage.NextCursor == "" || bobPage.Count != 2 || bobPage.Limit != 0 {
			t.Fatal("bob IP page invalid")
		}
		crossMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "?cursor="+urlQueryEscape(bobPage.NextCursor))
		code, _ = crpSessionHTTPError(t, crossMsg)
		if crossMsg.Success || code != "INVALID_CURSOR" {
			t.Fatal("cross-client IP cursor accepted")
		}
		carolMsg, rawCarol, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, carolID, "")
		carolPage := crpIPHTTPPageDecode(t, carolMsg)
		if !carolMsg.Success || carolPage.Count != 0 || carolPage.Limit != 0 || carolPage.IPs == nil || len(carolPage.IPs) != 0 || carolPage.NextCursor != "" || !strings.Contains(string(rawCarol), `"ips":[]`) {
			t.Fatal("empty IP page invalid")
		}

		// Offline release updates sessions/count and invalidates an anchor whose IP disappeared.
		cursorMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "?limit=1")
		cursorPage := crpIPHTTPPageDecode(t, cursorMsg)
		if cursorPage.NextCursor == "" {
			t.Fatal("offline cursor fixture missing")
		}
		a10a.close()
		a10b.close()
		afterPartialMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "")
		afterPartial := crpIPHTTPPageDecode(t, afterPartialMsg)
		if !afterPartialMsg.Success || afterPartial.Count != 2 || len(afterPartial.IPs) != 2 || afterPartial.IPs[0].IP != "2001:db8:1:2::/64" || afterPartial.IPs[1].IP != "192.0.2.11/32" {
			t.Fatal("offline partial IP page wrong")
		}
		a11.close()
		a6.close()
		emptyMsg, rawEmpty, _ := crpIPHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, "")
		emptyPage := crpIPHTTPPageDecode(t, emptyMsg)
		if !emptyMsg.Success || emptyPage.Count != 0 || emptyPage.Limit != 7 || len(emptyPage.IPs) != 0 || !strings.Contains(string(rawEmpty), `"ips":[]`) {
			t.Fatal("offline empty IP page invalid")
		}
		staleMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "?cursor="+urlQueryEscape(cursorPage.NextCursor))
		code, _ = crpSessionHTTPError(t, staleMsg)
		if staleMsg.Success || code != "INVALID_CURSOR" {
			t.Fatal("removed IP anchor cursor accepted")
		}

		// Stopped core unavailable; restart instance change rejects old cursor.
		if err := cfgSvc.StopCore(); err != nil {
			t.Fatal("stop diagnostic core failed")
		}
		stoppedMsg, _, _ := crpIPHTTPGet(t, panel, srv.URL, "/api", "", true, aliceID, "")
		code, _ = crpSessionHTTPError(t, stoppedMsg)
		if stoppedMsg.Success || code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core IP page not rejected")
		}
		if err := cfgSvc.StartCore(); err != nil {
			t.Fatal("restart diagnostic core failed")
		}
		newTracker := diagCore.GetInstance().SessionTracker()
		pNew := identity.Principal{ClientID: uint64(aliceID), Name: "crp-ip-http-alice"}
		crpSessionHTTPOpen(t, newTracker, uint64(aliceID), "crp-ip-http-alice", "192.0.2.30:40000", &pNew, "")
		crpSessionHTTPOpen(t, newTracker, uint64(aliceID), "crp-ip-http-alice", "192.0.2.31:40000", &pNew, "")
		oldCursorMsg, _, _ := crpIPHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, "?cursor="+urlQueryEscape(cursorPage.NextCursor))
		code, _ = crpSessionHTTPError(t, oldCursorMsg)
		if oldCursorMsg.Success || code != "INVALID_CURSOR" {
			t.Fatal("old generation IP cursor accepted")
		}
		newPageMsg, _, _ := crpIPHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, aliceID, "")
		newPage := crpIPHTTPPageDecode(t, newPageMsg)
		if !newPageMsg.Success || newPage.Count != 2 || len(newPage.IPs) != 2 {
			t.Fatal("restarted IP page invalid")
		}

		// Revoked DB token + ReloadTokens rejects next IP read.
		if err := db.Where("token = ?", token).Delete(&model.Tokens{}).Error; err != nil {
			t.Fatal("delete IP fixture token failed")
		}
		apiv2.ReloadTokens()
		status, _, _, _ = iv6Req(t, tokenClient, http.MethodGet, fmt.Sprintf("%s/apiv2/clients/%d/ips", srv.URL, aliceID), token, "", "", false)
		if status != http.StatusUnauthorized {
			t.Fatalf("revoked token IPs status=%d, want 401", status)
		}
	})
}

func urlQueryEscape(s string) string {
	var b strings.Builder
	const hex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}
