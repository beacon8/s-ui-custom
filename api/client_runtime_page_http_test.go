package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

func crpHTTPFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func crpHTTPWaitClientSessions(t *testing.T, tracker *core.SessionTracker, id uint64, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if tracker.ClientSessions(id, 0, 10).Total == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client %d sessions never reached %d", id, want)
}

func crpHTTPFindPageItem(t *testing.T, msg Msg, id uint) map[string]any {
	t.Helper()
	obj := iv6ObjMap(t, msg)
	items, _ := obj["items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		if got, _ := item["id"].(float64); uint(got) == id {
			return item
		}
	}
	t.Fatalf("page response missing id %d (items=%d)", id, len(items))
	return nil
}

func crpHTTPRuntimeItem(t *testing.T, msg Msg, id uint) map[string]any {
	t.Helper()
	obj := iv6ObjMap(t, msg)
	items, _ := obj["items"].([]any)
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item == nil {
			continue
		}
		if got, _ := item["id"].(float64); uint(got) == id {
			return item
		}
	}
	t.Fatalf("runtime response missing id %d (items=%d)", id, len(items))
	return nil
}

func TestClientRuntimePageHTTPDualAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()
		diagCore := core.NewCore()
		cfgSvc := service.NewConfigService(diagCore)
		t.Cleanup(func() {
			if diagCore.IsRunning() {
				if err := cfgSvc.StopCore(); err != nil {
					t.Errorf("stop diagnostic core: %v", err)
				}
			}
			service.NewConfigService(nil)
		})
		if err := cfgSvc.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		port := crpHTTPFreePort(t)
		inboundPayload, err := json.Marshal(map[string]any{
			"type": "vless", "tag": "crp-http-in", "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": port,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfgSvc.Save("inbounds", "new", inboundPayload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save loopback inbound: %v", err)
		}
		var inbound model.Inbound
		if err := db.Where("tag = ?", "crp-http-in").First(&inbound).Error; err != nil {
			t.Fatal(err)
		}
		panel := loginClientResource(t, srv)
		const clientName = "crp-http-alice"
		status, _, msg, _ := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients", "", "",
			fmt.Sprintf(`{"name":%q,"enable":true,"inbounds":[%d]}`, clientName, inbound.Id), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("create client status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		var created v76CRUDResult
		iv5DecodeObj(t, msg, &created)
		if created.ID == 0 {
			t.Fatal("create returned no id")
		}
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off/start: %v", err)
		}
		if !diagCore.IsRunning() || diagCore.ClientIdentities()[clientName] != uint64(created.ID) {
			t.Fatalf("core start running=%v identityMatch=%v", diagCore.IsRunning(), diagCore.ClientIdentities()[clientName] == uint64(created.ID))
		}

		// Unpublished client: no runtime snapshot.
		ghost := &model.Client{Name: "crp-http-ghost", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(ghost).Error; err != nil {
			t.Fatal(err)
		}

		tracker := diagCore.GetInstance().SessionTracker()
		clientPeer, serverPeer := net.Pipe()
		ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(created.ID), Name: clientName})
		metadata := adapter.InboundContext{
			Inbound:     "crp-http-in",
			User:        clientName,
			Source:      M.ParseSocksaddr("198.51.100.1:40000"),
			ClientAddr:  M.ParseSocksaddr("192.0.2.10:50000"),
			Destination: M.ParseSocksaddr("example.com:443"),
		}
		tracked := tracker.RoutedConnection(ctx, serverPeer, metadata, nil, nil)
		liveClosed := false
		closeLive := func() {
			if liveClosed {
				return
			}
			liveClosed = true
			_ = clientPeer.Close()
			_ = tracked.Close()
		}
		t.Cleanup(closeLive)
		crpHTTPWaitClientSessions(t, tracker, uint64(created.ID), 1)

		checkOnline := func(label string, rt map[string]any, online bool, connections float64) {
			t.Helper()
			if rt == nil {
				t.Fatalf("%s runtime missing", label)
			}
			if got, _ := rt["online"].(bool); got != online {
				t.Fatalf("%s runtime online=%v want %v", label, got, online)
			}
			if got, _ := rt["connections"].(float64); got != connections {
				t.Fatalf("%s runtime connections=%v want %v", label, got, connections)
			}
			if rt["upBps"] != nil || rt["downBps"] != nil {
				t.Fatalf("%s runtime rates not null", label)
			}
			if _, has := rt["ips"].(float64); !has {
				t.Fatalf("%s runtime ips count missing", label)
			}
		}

		// Cookie auth through /api.
		status, _, msg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?limit=10", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("cookie page status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		item := crpHTTPFindPageItem(t, msg, created.ID)
		rt, _ := item["runtime"].(map[string]any)
		checkOnline("cookie page live", rt, true, 1)
		rawPage, _ := json.Marshal(msg.Obj)
		for i, forbidden := range []string{"192.0.2", "127.0.0.1", `"uuid"`, `"config"`} {
			if containsBytes(rawPage, forbidden) {
				t.Fatalf("cookie page leaked forbidden pattern index=%d", i)
			}
		}
		status, _, msg, _ = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/runtime", "", "",
			fmt.Sprintf(`{"ids":[%d,%d]}`, created.ID, ghost.Id), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("cookie runtime status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		checkOnline("cookie runtime live", crpHTTPRuntimeItem(t, msg, created.ID)["runtime"].(map[string]any), true, 1)
		if got := crpHTTPRuntimeItem(t, msg, ghost.Id)["runtime"]; got != nil {
			t.Fatalf("unpublished ghost runtime nonNull=%v", got != nil)
		}

		// DB token auth through /apiv2 with ReloadTokens.
		tokenClient := srv.Client()
		status, _, msg, _ = iv6Req(t, tokenClient, http.MethodGet, srv.URL+"/apiv2/clients/page?limit=10", token, "", "", false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token page status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		item = crpHTTPFindPageItem(t, msg, created.ID)
		rt, _ = item["runtime"].(map[string]any)
		checkOnline("token page live", rt, true, 1)
		status, _, msg, _ = iv6Req(t, tokenClient, http.MethodPost, srv.URL+"/apiv2/clients/runtime", token, "",
			fmt.Sprintf(`{"ids":[%d]}`, created.ID), false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token runtime status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		checkOnline("token runtime live", crpHTTPRuntimeItem(t, msg, created.ID)["runtime"].(map[string]any), true, 1)

		// Close the live connection: published and truly offline -> false/0.
		closeLive()
		crpHTTPWaitClientSessions(t, tracker, uint64(created.ID), 0)
		status, _, msg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?limit=10", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("cookie offline page status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		item = crpHTTPFindPageItem(t, msg, created.ID)
		rt, _ = item["runtime"].(map[string]any)
		checkOnline("cookie page offline", rt, false, 0)
		status, _, msg, _ = iv6Req(t, tokenClient, http.MethodGet, srv.URL+"/apiv2/clients/page?limit=10", token, "", "", false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token offline page status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		item = crpHTTPFindPageItem(t, msg, created.ID)
		rt, _ = item["runtime"].(map[string]any)
		checkOnline("token page offline", rt, false, 0)

		// Live runtime filtering and sorting are available on both auth paths with an opaque snapshot.
		status, _, msg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?limit=10&state=online", "", "", "", true)
		if status != http.StatusOK || !msg.Success || iv6ErrorCode(t, msg) != "" {
			t.Fatalf("online filter status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		onlineObj := iv6ObjMap(t, msg)
		if onlineObj["total"] != float64(0) {
			t.Fatalf("online filter total=%v want 0", onlineObj["total"])
		}
		onlineSnap, _ := onlineObj["runtimeSnapshot"].(string)
		if onlineSnap == "" {
			t.Fatal("online filter response missing runtimeSnapshot")
		}
		status, _, msg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+"/api/clients/page?limit=1&sort=connections&order=desc", "", "", "", true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("runtime sort page1 status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		runtimeObj := iv6ObjMap(t, msg)
		runtimeSnap, _ := runtimeObj["runtimeSnapshot"].(string)
		pageItems, _ := runtimeObj["items"].([]any)
		if runtimeSnap == "" || len(pageItems) != 1 || runtimeObj["total"] != float64(2) {
			t.Fatalf("runtime sort page1 snapshotSet=%v items=%d total=%v", runtimeSnap != "", len(pageItems), runtimeObj["total"])
		}
		if got, _ := pageItems[0].(map[string]any)["id"].(float64); uint(got) != created.ID {
			t.Fatalf("runtime sort page1 first id=%v want %d", got, created.ID)
		}
		sampledAt, _ := runtimeObj["sampledAt"].(float64)
		status, _, msg, _ = iv6Req(t, tokenClient, http.MethodGet, srv.URL+"/apiv2/clients/page?limit=1&sort=connections&order=desc&page=2&runtimeSnapshot="+runtimeSnap, token, "", "", false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("runtime sort page2 token status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		page2Obj := iv6ObjMap(t, msg)
		page2Items, _ := page2Obj["items"].([]any)
		if page2Obj["runtimeSnapshot"] != runtimeSnap || len(page2Items) != 1 || page2Obj["sampledAt"] != sampledAt {
			t.Fatal("runtime page2 did not preserve snapshot/order/total")
		}
		if got, _ := page2Items[0].(map[string]any)["id"].(float64); uint(got) != ghost.Id {
			t.Fatalf("runtime sort page2 id=%v want ghost %d", got, ghost.Id)
		}
		// Changed query/page-size/expired or invalid token must ask for refresh, never silently re-select.
		for _, path := range []string{
			"/api/clients/page?limit=2&sort=connections&order=desc&runtimeSnapshot=" + runtimeSnap,
			"/api/clients/page?limit=1&sort=ips&order=desc&runtimeSnapshot=" + runtimeSnap,
			"/api/clients/page?limit=1&sort=connections&order=desc&state=online&runtimeSnapshot=" + runtimeSnap,
			"/api/clients/page?limit=1&sort=connections&order=desc&runtimeSnapshot=not-a-token",
		} {
			status, _, msg, _ = iv6Req(t, panel, http.MethodGet, srv.URL+path, "", "", "", true)
			if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "RUNTIME_SNAPSHOT_STALE" {
				t.Fatalf("stale runtime snapshot path=%s status=%d success=%v code=%s", path, status, msg.Success, iv6ErrorCode(t, msg))
			}
		}
		// Select-all runtime query freezes the same batch using the snapshot at top level.
		selectionBody := fmt.Sprintf(`{"filter":{"state":"online"},"runtimeSnapshot":%q}`, onlineSnap)
		status, _, msg, _ = iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients/selection", "", "", selectionBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("runtime selection status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		selObj := iv6ObjMap(t, msg)
		if selObj["selectionId"] == "" || selObj["count"] != float64(0) || selObj["expiresAt"] == nil {
			t.Fatal("runtime selection response shape invalid")
		}
		status, _, msg, _ = iv6Req(t, tokenClient, http.MethodPost, srv.URL+"/apiv2/clients/selection", token, "", fmt.Sprintf(`{"filter":{"state":"all"},"runtimeSnapshot":%q}`, onlineSnap), false)
		if status != http.StatusOK || msg.Success || iv6ErrorCode(t, msg) != "RUNTIME_SNAPSHOT_STALE" {
			t.Fatalf("runtime selection cross-filter status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
	})
}

func containsBytes(b []byte, s string) bool {
	return len(s) > 0 && stringIndex(string(b), s) >= 0
}

func stringIndex(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
