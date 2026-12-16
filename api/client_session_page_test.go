package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

type crpSessionHTTPConn struct {
	tracker *core.SessionTracker
	client  net.Conn
	tracked net.Conn
	id      uint64
	closed  bool
}

func (p *crpSessionHTTPConn) close() {
	if p == nil || p.closed {
		return
	}
	p.closed = true
	_ = p.tracked.Close()
	_ = p.client.Close()
}

func crpSessionHTTPOpen(t *testing.T, tracker *core.SessionTracker, targetID uint64, user, clientAddr string, principal *identity.Principal, rule string) *crpSessionHTTPConn {
	t.Helper()
	client, server := crpHTTPRateTCPPair(t)
	metadata := adapter.InboundContext{
		Inbound:     "crp-session-in",
		User:        user,
		Source:      M.ParseSocksaddr("198.51.100.10:40000"),
		ClientAddr:  M.ParseSocksaddr(clientAddr),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	if rule != "" {
		metadata.RouteRule = rule
	}
	ctx := context.Background()
	if principal != nil {
		ctx = identity.WithPrincipal(ctx, *principal)
	}
	// Real tracker with synthesized stable Principal where needed (not VLESS; service
	// TestClientSessionPageRealVLESSDualBackend covers real loopback VLESS).
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, nil)
	pair := &crpSessionHTTPConn{tracker: tracker, client: client, tracked: tracked}
	t.Cleanup(pair.close)
	page := tracker.ClientSessions(targetID, 0, 10)
	if len(page.Sessions) > 0 {
		if id, err := strconv.ParseUint(page.Sessions[0].ID, 10, 64); err == nil {
			pair.id = id
		}
	}
	return pair
}

type crpSessionHTTPItem struct {
	ID          string `json:"id"`
	ClientID    uint64 `json:"clientId"`
	SessionRef  string `json:"sessionRef"`
	Inbound     string `json:"inbound"`
	User        string `json:"user"`
	Outbound    string `json:"outbound"`
	Network     string `json:"network"`
	Source      string `json:"source"`
	Client      string `json:"client"`
	Destination string `json:"destination"`
	Domain      string `json:"domain"`
	CreatedAt   int64  `json:"createdAt"`
	Up          int64  `json:"up"`
	Down        int64  `json:"down"`
}

type crpSessionHTTPPage struct {
	ClientID   uint64               `json:"clientId"`
	Items      []crpSessionHTTPItem `json:"items"`
	Total      int                  `json:"total"`
	NextCursor string               `json:"nextCursor"`
	SampledAt  int64                `json:"sampledAt"`
}

func crpSessionHTTPDecodePage(t *testing.T, msg Msg) crpSessionHTTPPage {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal("encode session page response failed")
	}
	var page crpSessionHTTPPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal("decode session page response failed")
	}
	return page
}

func crpSessionHTTPError(t *testing.T, msg Msg) (string, string) {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal("encode session error response failed")
	}
	var ce service.ClientResourceError
	if err := json.Unmarshal(raw, &ce); err != nil {
		t.Fatal("decode session error response failed")
	}
	return ce.Code, ce.Field
}

func crpSessionHTTPGet(t *testing.T, client *http.Client, srvURL, base, token string, panelXHR bool, id string, query string) (Msg, []byte, http.Header) {
	t.Helper()
	target := fmt.Sprintf("%s%s/clients/%s/sessions%s", srvURL, base, id, query)
	status, hdr, msg, raw := iv6Req(t, client, http.MethodGet, target, token, "", "", panelXHR)
	if status != http.StatusOK {
		t.Fatalf("sessions GET status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
	}
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatal("sessions response missing Cache-Control no-store")
	}
	return msg, raw, hdr
}

func crpSessionHTTPCreateClient(t *testing.T, client *http.Client, srvURL, token string, panelXHR bool, name string, inboundID uint) uint {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"enable":true,"inbounds":[%d]}`, name, inboundID)
	status, _, msg, _ := iv6Req(t, client, http.MethodPost, srvURL+"/api/clients", token, "", body, panelXHR)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("create session fixture client status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
	}
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal("encode created session fixture failed")
	}
	var created v76CRUDResult
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == 0 {
		t.Fatal("decode created session fixture failed")
	}
	return created.ID
}

func TestClientSessionPageHTTPDualAuthDualBackend(t *testing.T) {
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
			"type": "vless", "tag": "crp-session-in", "enable": true,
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
		if err := db.Where("tag = ?", "crp-session-in").First(&inbound).Error; err != nil {
			t.Fatal("load loopback inbound failed")
		}
		panel := loginClientResource(t, srv)
		tokenClient := srv.Client()
		aliceID := crpSessionHTTPCreateClient(t, panel, srv.URL, "", true, "crp-session-http-alice", inbound.Id)
		bobID := crpSessionHTTPCreateClient(t, panel, srv.URL, "", true, "crp-session-http-bob", inbound.Id)
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatal("maintenance off/start failed")
		}
		if !diagCore.IsRunning() || diagCore.ClientIdentities()["crp-session-http-alice"] != uint64(aliceID) || diagCore.ClientIdentities()["crp-session-http-bob"] != uint64(bobID) {
			t.Fatal("core start identities missing session fixtures")
		}
		tracker := diagCore.GetInstance().SessionTracker()
		var sessions []*crpSessionHTTPConn
		open := func(tr *core.SessionTracker, targetID uint64, user, addr string, p *identity.Principal, rule string) *crpSessionHTTPConn {
			s := crpSessionHTTPOpen(t, tr, targetID, user, addr, p, rule)
			sessions = append(sessions, s)
			return s
		}
		closeSession := func(tr *core.SessionTracker, id uint64) {
			t.Helper()
			for _, s := range sessions {
				if s.tracker == tr && s.id == id && !s.closed {
					s.close()
					return
				}
			}
			t.Fatalf("session id=%d not found for close", id)
		}
		pAlice := identity.Principal{ClientID: uint64(aliceID), Name: "crp-session-http-alice"}
		pBob := identity.Principal{ClientID: uint64(bobID), Name: "crp-session-http-bob"}
		for i := 0; i < 101; i++ {
			open(tracker, uint64(aliceID), "crp-session-http-alice", fmt.Sprintf("192.0.2.%d:%d", (i/200)+10, 10000+i), &pAlice, "")
		}
		b1 := open(tracker, uint64(bobID), "crp-session-http-bob", "192.0.2.200:10001", &pBob, "")
		_ = b1
		b2 := open(tracker, uint64(bobID), "crp-session-http-bob", "192.0.2.200:10002", &pBob, "")
		_ = b2

		// Unauthorized on both auth paths; old routes remain intact.
		anon := srv.Client()
		status, _, _, _ := iv6Req(t, anon, http.MethodGet, fmt.Sprintf("%s/api/clients/%d/sessions", srv.URL, aliceID), "", "", "", true)
		if status != http.StatusUnauthorized {
			t.Fatalf("anonymous panel sessions status=%d, want 401", status)
		}
		status, _, _, _ = iv6Req(t, anon, http.MethodGet, fmt.Sprintf("%s/apiv2/clients/%d/sessions", srv.URL, aliceID), "", "", "", false)
		if status != http.StatusUnauthorized {
			t.Fatalf("anonymous token sessions status=%d, want 401", status)
		}
		status, _, _, _ = iv6Req(t, anon, http.MethodGet, fmt.Sprintf("%s/apiv2/clients/%d/sessions", srv.URL, aliceID), "invalid-session-token", "", "", false)
		if status != http.StatusUnauthorized {
			t.Fatalf("invalid token sessions status=%d, want 401", status)
		}
		status, _, oldMsg, _ := iv6Req(t, panel, http.MethodGet, fmt.Sprintf("%s/api/clients/%d", srv.URL, aliceID), "", "", "", true)
		if status != http.StatusOK || !oldMsg.Success {
			t.Fatal("old client detail route changed")
		}
		status, _, oldMsg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?limit=10", "", "", "", true)
		if status != http.StatusOK || !oldMsg.Success {
			t.Fatal("old client page route changed")
		}

		// Pagination limits 1/50/100/101 and valid/null JSON fields.
		baseDefault, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), "")
		pageDefault := crpSessionHTTPDecodePage(t, baseDefault)
		if !baseDefault.Success || pageDefault.ClientID != uint64(aliceID) || pageDefault.Total != 101 || len(pageDefault.Items) != 50 || pageDefault.NextCursor == "" || pageDefault.SampledAt <= 0 {
			t.Fatal("default sessions HTTP page shape invalid")
		}
		oneMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), "?limit=1")
		pageOne := crpSessionHTTPDecodePage(t, oneMsg)
		if pageOne.Total != 101 || len(pageOne.Items) != 1 || pageOne.NextCursor == "" {
			t.Fatal("limit=1 sessions page invalid")
		}
		hundredMsg, rawHundred, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), "?limit=100")
		pageHundred := crpSessionHTTPDecodePage(t, hundredMsg)
		if pageHundred.Total != 101 || len(pageHundred.Items) != 100 || pageHundred.NextCursor == "" {
			t.Fatal("limit=100 sessions page invalid")
		}
		tokenHundredMsg, _, _ := crpSessionHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, strconv.FormatUint(uint64(aliceID), 10), "?limit=100")
		pageTokenHundred := crpSessionHTTPDecodePage(t, tokenHundredMsg)
		if pageTokenHundred.Total != 101 || len(pageTokenHundred.Items) != 100 || pageTokenHundred.NextCursor == "" {
			t.Fatal("token limit=100 sessions page invalid")
		}
		tokenTailMsg, _, _ := crpSessionHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, strconv.FormatUint(uint64(aliceID), 10), "?limit=100&cursor="+url.QueryEscape(pageTokenHundred.NextCursor))
		pageTokenTail := crpSessionHTTPDecodePage(t, tokenTailMsg)
		if pageTokenTail.Total != 101 || len(pageTokenTail.Items) != 1 || pageTokenTail.NextCursor != "" {
			t.Fatal("token continuation sessions page invalid")
		}
		seenIDs := map[string]bool{}
		for _, item := range pageHundred.Items {
			if item.ClientID != uint64(aliceID) {
				t.Fatal("page item clientId mismatch")
			}
			parsed, err := strconv.ParseUint(item.ID, 10, 64)
			if err != nil || parsed == 0 || strconv.FormatUint(parsed, 10) != item.ID {
				t.Fatal("page item id not canonical decimal string")
			}
			if item.Source == "" || item.Client == "" || item.Destination == "" || item.CreatedAt <= 0 {
				t.Fatal("page item display fields invalid")
			}
			if seenIDs[item.ID] {
				t.Fatal("duplicate session id on page")
			}
			seenIDs[item.ID] = true
		}
		if seenIDs[pageTokenTail.Items[0].ID] {
			t.Fatal("token tail item duplicated first page")
		}
		for _, forbidden := range []string{`"rule"`, `"config"`, `"uuid"`, `"authGen"`, `"identityName"`, `"token"`, "raw-rule"} {
			if strings.Contains(string(rawHundred), forbidden) {
				t.Fatal("sessions HTTP JSON leaked forbidden key or field")
			}
		}
		for _, query := range []string{"?limit=101", "?limit=0", "?limit=abc", "?limit=-1"} {
			msg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), query)
			code, field := crpSessionHTTPError(t, msg)
			if msg.Success || code != "INVALID_PAGINATION" || field != "limit" {
				t.Fatalf("invalid limit query code=%s field=%s success=%v", code, field, msg.Success)
			}
		}
		invalidCursor, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), "?cursor=not-a-cursor")
		code, _ := crpSessionHTTPError(t, invalidCursor)
		if invalidCursor.Success || code != "INVALID_CURSOR" {
			t.Fatal("malformed cursor not rejected over HTTP")
		}
		// Cross-client cursor (alice cursor on bob).
		crossMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(aliceID), 10), "?limit=1")
		crossPage := crpSessionHTTPDecodePage(t, crossMsg)
		bobCross, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "?cursor="+url.QueryEscape(crossPage.NextCursor))
		code, _ = crpSessionHTTPError(t, bobCross)
		if bobCross.Success || code != "INVALID_CURSOR" {
			t.Fatal("cross-client cursor accepted over HTTP")
		}

		// Unpublished row is DEPENDENCY_UNAVAILABLE, never empty fake success.
		ghost := &model.Client{Name: "crp-session-http-ghost", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(ghost).Error; err != nil {
			t.Fatal("create ghost client failed")
		}
		ghostMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(ghost.Id), 10), "")
		code, _ = crpSessionHTTPError(t, ghostMsg)
		if ghostMsg.Success || code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unpublished ghost sessions not rejected over HTTP")
		}

		// No Principal same-name activity vetoes through both auth paths.
		unmanaged := open(tracker, 0, "crp-session-http-bob", "192.0.2.201:10003", nil, "")
		ambMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "")
		code, _ = crpSessionHTTPError(t, ambMsg)
		if ambMsg.Success || code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unmanaged same-name ambiguity not rejected over HTTP panel")
		}
		ambToken, _, _ := crpSessionHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, strconv.FormatUint(uint64(bobID), 10), "")
		code, _ = crpSessionHTTPError(t, ambToken)
		if ambToken.Success || code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unmanaged same-name ambiguity not rejected over HTTP token")
		}
		unmanaged.close()

		// Tail anchor valid empty page, then deleted anchor INVALID_CURSOR.
		bobFullMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "")
		bobFull := crpSessionHTTPDecodePage(t, bobFullMsg)
		if bobFull.Total != 2 || len(bobFull.Items) != 2 {
			t.Fatal("bob full sessions page invalid")
		}
		var bobIDs []uint64
		for _, item := range bobFull.Items {
			parsed, _ := strconv.ParseUint(item.ID, 10, 64)
			bobIDs = append(bobIDs, parsed)
		}
		bobOneMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "?limit=1")
		bobOne := crpSessionHTTPDecodePage(t, bobOneMsg)
		if bobOne.NextCursor == "" || len(bobOne.Items) != 1 {
			t.Fatal("bob limit1 cursor missing")
		}
		anchor, _ := strconv.ParseUint(bobOne.Items[0].ID, 10, 64)
		for _, id := range bobIDs {
			if id != anchor {
				closeSession(tracker, id)
			}
		}
		tailMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "?cursor="+url.QueryEscape(bobOne.NextCursor))
		tailPage := crpSessionHTTPDecodePage(t, tailMsg)
		if !tailMsg.Success || tailPage.Total != 1 || len(tailPage.Items) != 0 || tailPage.NextCursor != "" {
			t.Fatal("tail anchor did not return empty HTTP page")
		}
		b3 := open(tracker, uint64(bobID), "crp-session-http-bob", "192.0.2.200:10004", &pBob, "")
		bobTwoMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "?limit=1")
		bobTwo := crpSessionHTTPDecodePage(t, bobTwoMsg)
		if bobTwo.NextCursor == "" || len(bobTwo.Items) != 1 || bobTwo.Items[0].ID != strconv.FormatUint(b3.id, 10) {
			t.Fatal("bob new anchor page invalid")
		}
		closeSession(tracker, b3.id)
		deletedMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "?cursor="+url.QueryEscape(bobTwo.NextCursor))
		code, _ = crpSessionHTTPError(t, deletedMsg)
		if deletedMsg.Success || code != "INVALID_CURSOR" {
			t.Fatal("deleted anchor cursor accepted over HTTP")
		}

		// Stopped core: DEPENDENCY_UNAVAILABLE. Restart with a new tracker whose
		// session IDs restart at 1 must reject the old cursor as INVALID_CURSOR.
		restartPageMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "")
		restartPage := crpSessionHTTPDecodePage(t, restartPageMsg)
		open(tracker, uint64(bobID), "crp-session-http-bob", "192.0.2.200:10005", &pBob, "")
		open(tracker, uint64(bobID), "crp-session-http-bob", "192.0.2.200:10006", &pBob, "")
		bobRestartMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "?limit=1")
		bobRestart := crpSessionHTTPDecodePage(t, bobRestartMsg)
		if bobRestart.NextCursor == "" || restartPage.Total != 1 {
			t.Fatal("restart cursor fixture invalid")
		}
		oldCursor := bobRestart.NextCursor
		if err := cfgSvc.StopCore(); err != nil {
			t.Fatal("stop diagnostic core failed")
		}
		stoppedMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "")
		code, _ = crpSessionHTTPError(t, stoppedMsg)
		if stoppedMsg.Success || code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core sessions not rejected over HTTP")
		}
		stoppedToken, _, _ := crpSessionHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, strconv.FormatUint(uint64(bobID), 10), "?cursor="+url.QueryEscape(oldCursor))
		code, _ = crpSessionHTTPError(t, stoppedToken)
		if stoppedToken.Success || code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core token cursor not rejected over HTTP")
		}
		if err := cfgSvc.StartCore(); err != nil {
			t.Fatal("restart diagnostic core failed")
		}
		newTracker := diagCore.GetInstance().SessionTracker()
		if newTracker == tracker {
			t.Fatal("restart did not replace tracker generation")
		}
		open(newTracker, uint64(bobID), "crp-session-http-bob", "192.0.2.202:10007", &pBob, "")
		open(newTracker, uint64(bobID), "crp-session-http-bob", "192.0.2.202:10008", &pBob, "")
		oldCursorMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "?cursor="+url.QueryEscape(oldCursor))
		code, _ = crpSessionHTTPError(t, oldCursorMsg)
		if oldCursorMsg.Success || code != "INVALID_CURSOR" {
			t.Fatal("old tracker cursor accepted after HTTP core restart")
		}
		newPageMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "")
		newPage := crpSessionHTTPDecodePage(t, newPageMsg)
		if !newPageMsg.Success || newPage.Total != 2 || len(newPage.Items) != 2 {
			t.Fatal("restarted HTTP sessions page invalid")
		}

		// Rename via real resource route publishes identity; existing stable-ID
		// sessions stay under the same clientId. Direct DB rename without publish
		// makes the current identity mismatch visible as DEPENDENCY_UNAVAILABLE.
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatal("ensure maintenance off failed")
		}
		status, _, renameMsg, _ := iv6Req(t, panel, http.MethodPatch, fmt.Sprintf("%s/api/clients/%d", srv.URL, bobID), "", "", `{"name":"crp-session-http-bob-renamed"}`, true)
		if status != http.StatusOK || !renameMsg.Success {
			t.Fatal("rename session fixture client failed")
		}
		if diagCore.ClientIdentities()["crp-session-http-bob-renamed"] != uint64(bobID) {
			t.Fatal("renamed client identity was not published")
		}
		renameTracker := diagCore.GetInstance().SessionTracker()
		pRenamed := identity.Principal{ClientID: uint64(bobID), Name: "crp-session-http-bob-renamed"}
		newAfterRename := open(renameTracker, uint64(bobID), "crp-session-http-bob-renamed", "192.0.2.203:10009", &pRenamed, "")
		renamedMsg, rawRenamed, _ := crpSessionHTTPGet(t, tokenClient, srv.URL, "/apiv2", token, false, strconv.FormatUint(uint64(bobID), 10), "")
		renamedPage := crpSessionHTTPDecodePage(t, renamedMsg)
		foundNew := false
		for _, item := range renamedPage.Items {
			if item.ClientID != uint64(bobID) {
				t.Fatal("renamed page item clientId mismatch")
			}
			if item.ID == strconv.FormatUint(newAfterRename.id, 10) {
				foundNew = true
			}
		}
		if !renamedMsg.Success || renamedPage.Total < 1 || len(renamedPage.Items) < 1 || !foundNew {
			t.Fatalf("renamed published sessions page invalid success=%v total=%d items=%d foundNew=%v", renamedMsg.Success, renamedPage.Total, len(renamedPage.Items), foundNew)
		}
		if strings.Contains(string(rawRenamed), `"rule"`) || strings.Contains(string(rawRenamed), "raw-rule") {
			t.Fatal("renamed session page leaked rule")
		}
		if err := db.Model(&model.Client{}).Where("id = ?", bobID).Update("name", "crp-session-http-stale-db").Error; err != nil {
			t.Fatal("update stale DB identity failed")
		}
		staleMsg, _, _ := crpSessionHTTPGet(t, panel, srv.URL, "/api", "", true, strconv.FormatUint(uint64(bobID), 10), "")
		code, _ = crpSessionHTTPError(t, staleMsg)
		if staleMsg.Success || code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("DB current identity mismatch not rejected over HTTP")
		}

		// Revoking the DB token + ReloadTokens makes the next session read fail
		// authentication (each read re-authorizes; no cursor carries auth).
		if err := db.Where("token = ?", token).Delete(&model.Tokens{}).Error; err != nil {
			t.Fatal("delete session fixture token failed")
		}
		apiv2.ReloadTokens()
		status, _, _, _ = iv6Req(t, tokenClient, http.MethodGet, fmt.Sprintf("%s/apiv2/clients/%d/sessions", srv.URL, aliceID), token, "", "", false)
		if status != http.StatusUnauthorized {
			t.Fatalf("revoked token sessions status=%d, want 401", status)
		}
	})
}
