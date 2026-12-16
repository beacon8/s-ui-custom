package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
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

func crpHTTPRateTCPPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal("listen loopback TCP pair failed")
	}
	t.Cleanup(func() { _ = listener.Close() })
	tcpListener, ok := listener.(*net.TCPListener)
	if !ok {
		_ = listener.Close()
		t.Fatal("loopback TCP listener type invalid")
	}
	if err := tcpListener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		_ = listener.Close()
		t.Fatal("set listener accept deadline failed")
	}
	client, err := net.DialTimeout("tcp", listener.Addr().String(), 5*time.Second)
	if err != nil {
		_ = listener.Close()
		t.Fatal("dial loopback TCP pair failed")
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		_ = client.Close()
		_ = listener.Close()
		t.Fatal("set loopback client deadline failed")
	}
	server, err := tcpListener.Accept()
	if err != nil {
		_ = client.Close()
		_ = listener.Close()
		t.Fatal("accept loopback TCP pair failed")
	}
	t.Cleanup(func() { _ = server.Close() })
	if err := server.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		_ = server.Close()
		_ = client.Close()
		_ = listener.Close()
		t.Fatal("set loopback server deadline failed")
	}
	_ = listener.Close()
	if client.RemoteAddr().String() != server.LocalAddr().String() || client.LocalAddr().String() != server.RemoteAddr().String() {
		_ = server.Close()
		_ = client.Close()
		t.Fatal("loopback TCP pair addresses mismatch")
	}
	if !client.RemoteAddr().(*net.TCPAddr).IP.IsLoopback() || !server.LocalAddr().(*net.TCPAddr).IP.IsLoopback() {
		_ = server.Close()
		_ = client.Close()
		t.Fatal("loopback TCP pair not bound to loopback")
	}
	return client, server
}

func crpHTTPRatePattern(n int, seed byte) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = seed + byte(i)
	}
	return out
}

func crpHTTPRateExchangeTraffic(t *testing.T, client, tracked net.Conn, up, down int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal("set exchange client deadline failed")
	}
	if err := tracked.SetDeadline(deadline); err != nil {
		t.Fatal("set exchange tracked deadline failed")
	}
	if up > 0 {
		payload := crpHTTPRatePattern(up, 0x41)
		n, err := client.Write(payload)
		if err != nil || n != up {
			t.Fatal("synthetic upload write failed")
		}
		buffer := make([]byte, up)
		if _, err := io.ReadFull(tracked, buffer); err != nil {
			t.Fatal("synthetic upload read failed")
		}
		if !bytes.Equal(buffer, payload) {
			t.Fatal("synthetic upload byte mismatch")
		}
	}
	if down > 0 {
		payload := crpHTTPRatePattern(down, 0x61)
		n, err := tracked.Write(payload)
		if err != nil || n != down {
			t.Fatal("synthetic download write failed")
		}
		buffer := make([]byte, down)
		if _, err := io.ReadFull(client, buffer); err != nil {
			t.Fatal("synthetic download read failed")
		}
		if !bytes.Equal(buffer, payload) {
			t.Fatal("synthetic download byte mismatch")
		}
	}
}

func crpHTTPRateUserStats(stats []model.Stats, tag string) (up, down int64, rows int) {
	for _, row := range stats {
		if row.Resource != "user" || row.Tag != tag {
			continue
		}
		rows++
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return up, down, rows
}

func crpHTTPCheckRuntimeRates(t *testing.T, label string, rt map[string]any, wantNull bool, wantUp, wantDown float64) {
	t.Helper()
	if rt == nil {
		t.Fatalf("%s runtime missing", label)
	}
	upVal, upKey := rt["upBps"]
	downVal, downKey := rt["downBps"]
	if !upKey || !downKey {
		t.Fatalf("%s rate keys missing upKey=%v downKey=%v", label, upKey, downKey)
	}
	if wantNull {
		if upVal != nil || downVal != nil {
			t.Fatalf("%s rates not JSON null upNull=%v downNull=%v", label, upVal == nil, downVal == nil)
		}
		return
	}
	upNum, okUp := upVal.(float64)
	downNum, okDown := downVal.(float64)
	if !okUp || !okDown {
		t.Fatalf("%s rates not JSON numbers upNumber=%v downNumber=%v", label, okUp, okDown)
	}
	tolUp := 1e-9 * math.Max(1, math.Abs(wantUp))
	tolDown := 1e-9 * math.Max(1, math.Abs(wantDown))
	if math.Abs(upNum-wantUp) > tolUp || math.Abs(downNum-wantDown) > tolDown {
		t.Fatalf("%s rate mismatch up=%v down=%v want=%v/%v", label, upNum, downNum, wantUp, wantDown)
	}
}

func TestClientRuntimePageRateHTTPDualAuthDualBackend(t *testing.T) {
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
			"type": "vless", "tag": "crp-rate-in", "enable": true,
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
		if err := db.Where("tag = ?", "crp-rate-in").First(&inbound).Error; err != nil {
			t.Fatal("load loopback inbound failed")
		}
		panel := loginClientResource(t, srv)
		const clientName = "crp-rate-http-alice"
		status, _, msg, _ := iv6Req(t, panel, http.MethodPost, srv.URL+"/api/clients", "", "",
			fmt.Sprintf(`{"name":%q,"enable":true,"inbounds":[%d]}`, clientName, inbound.Id), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("create client status=%d success=%v code=%s", status, msg.Success, iv6ErrorCode(t, msg))
		}
		var created v76CRUDResult
		rawCreated, err := json.Marshal(msg.Obj)
		if err != nil {
			t.Fatal("encode created client failed")
		}
		if err := json.Unmarshal(rawCreated, &created); err != nil {
			t.Fatal("decode created client failed")
		}
		if created.ID == 0 {
			t.Fatal("create returned no id")
		}
		if err := cfgSvc.SetMaintenance(false); err != nil {
			t.Fatal("maintenance off/start failed")
		}
		if !diagCore.IsRunning() || diagCore.ClientIdentities()[clientName] != uint64(created.ID) {
			t.Fatalf("core start running=%v identityMatch=%v", diagCore.IsRunning(), diagCore.ClientIdentities()[clientName] == uint64(created.ID))
		}
		tracker := diagCore.GetInstance().SessionTracker()
		clientPeer, serverPeer := crpHTTPRateTCPPair(t)
		ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(created.ID), Name: clientName})
		metadata := adapter.InboundContext{
			Inbound:     "crp-rate-in",
			User:        clientName,
			Source:      M.ParseSocksaddr("198.51.100.1:40000"),
			ClientAddr:  M.ParseSocksaddr("192.0.2.10:50000"),
			Destination: M.ParseSocksaddr("example.com:443"),
		}
		// Real tracker with a synthesized stable Principal (not VLESS); the real VLESS
		// dual-backend coverage lives in service TestClientRuntimePageRateRealVLESSDualBackend.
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

		tokenClient := srv.Client()
		checkPage := func(label, clientBase, tok string, panelXHR bool, wantNull bool, wantUp, wantDown float64) {
			t.Helper()
			status, _, msg, _ := iv6Req(t, panelOrToken(panel, tokenClient, panelXHR), http.MethodGet, srv.URL+clientBase+"/clients/page?limit=10", tok, "", "", panelXHR)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s page status=%d success=%v code=%s", label, status, msg.Success, iv6ErrorCode(t, msg))
			}
			item := crpHTTPFindPageItem(t, msg, created.ID)
			rt, _ := item["runtime"].(map[string]any)
			crpHTTPCheckRuntimeRates(t, label+" page", rt, wantNull, wantUp, wantDown)
		}
		checkRuntime := func(label, clientBase, tok string, panelXHR bool, wantNull bool, wantUp, wantDown float64) {
			t.Helper()
			status, _, msg, _ := iv6Req(t, panelOrToken(panel, tokenClient, panelXHR), http.MethodPost, srv.URL+clientBase+"/clients/runtime", tok, "", fmt.Sprintf(`{"ids":[%d]}`, created.ID), panelXHR)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s runtime status=%d success=%v code=%s", label, status, msg.Success, iv6ErrorCode(t, msg))
			}
			item := crpHTTPRuntimeItem(t, msg, created.ID)
			rt, _ := item["runtime"].(map[string]any)
			crpHTTPCheckRuntimeRates(t, label+" runtime", rt, wantNull, wantUp, wantDown)
		}

		// First complete boundary still has no previous interval: both Cookie and
		// DB Token/ReloadTokens HTTP must carry explicit JSON null rates.
		crpHTTPRateExchangeTraffic(t, clientPeer, tracked, 5, 0)
		first := tracker.GetStats()
		if len(*first) == 0 {
			t.Fatal("first boundary returned no stats")
		}
		checkPage("cookie first", "/api", "", true, true, 0, 0)
		checkRuntime("cookie first", "/api", "", true, true, 0, 0)
		checkPage("token first", "/apiv2", token, false, true, 0, 0)
		checkRuntime("token first", "/apiv2", token, false, true, 0, 0)

		// Second consecutive boundary with positive actual duration: numbers on
		// both auth paths, same page/runtime value.
		crpHTTPRateExchangeTraffic(t, clientPeer, tracked, 9, 4)
		second := tracker.GetStats()
		if up, down, rows := crpHTTPRateUserStats(*second, clientName); up != 9 || down != 4 || rows != 2 {
			t.Fatalf("second period up=%d down=%d rows=%d, want 9/4", up, down, rows)
		}
		observed := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(created.ID)}, clientName)
		if !observed.PeriodAvailable || observed.PeriodDuration <= 0 || observed.PeriodDuration > 60*time.Second || observed.PeriodAge < 0 || observed.PeriodAge > 60*time.Second || len(observed.Clients) != 1 {
			t.Fatalf("second observed period available=%v durationPositive=%v ageValid=%v clients=%d", observed.PeriodAvailable, observed.PeriodDuration > 0, observed.PeriodAge >= 0 && observed.PeriodAge <= 60*time.Second, len(observed.Clients))
		}
		entry := observed.Clients[0]
		if !entry.PeriodKnown || entry.PeriodOverflow || entry.PeriodUp != 9 || entry.PeriodDown != 4 {
			t.Fatalf("second observed entry known=%v overflow=%v up=%d down=%d", entry.PeriodKnown, entry.PeriodOverflow, entry.PeriodUp, entry.PeriodDown)
		}
		wantUp := float64(entry.PeriodUp) / observed.PeriodDuration.Seconds()
		wantDown := float64(entry.PeriodDown) / observed.PeriodDuration.Seconds()
		for i := 0; i < 2; i++ {
			checkPage("cookie second", "/api", "", true, false, wantUp, wantDown)
			checkRuntime("cookie second", "/api", "", true, false, wantUp, wantDown)
			checkPage("token second", "/apiv2", token, false, false, wantUp, wantDown)
			checkRuntime("token second", "/apiv2", token, false, false, wantUp, wantDown)
		}

		// Repeated polls did not consume counters; next boundary shows only the
		// new increment and updates HTTP rates to the new actual interval.
		crpHTTPRateExchangeTraffic(t, clientPeer, tracked, 6, 2)
		third := tracker.GetStats()
		if up, down, rows := crpHTTPRateUserStats(*third, clientName); up != 6 || down != 2 || rows != 2 {
			t.Fatalf("third period up=%d down=%d rows=%d, want 6/2", up, down, rows)
		}
		observed3 := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(created.ID)}, clientName)
		if !observed3.PeriodAvailable || observed3.PeriodDuration <= 0 || observed3.PeriodDuration > 60*time.Second || observed3.PeriodAge < 0 || observed3.PeriodAge > 60*time.Second || len(observed3.Clients) != 1 ||
			!observed3.Clients[0].PeriodKnown || observed3.Clients[0].PeriodOverflow ||
			observed3.Clients[0].PeriodUp != 6 || observed3.Clients[0].PeriodDown != 2 {
			t.Fatal("third observed period metadata invalid")
		}
		wantUp3 := float64(observed3.Clients[0].PeriodUp) / observed3.PeriodDuration.Seconds()
		wantDown3 := float64(observed3.Clients[0].PeriodDown) / observed3.PeriodDuration.Seconds()
		checkPage("cookie third", "/api", "", true, false, wantUp3, wantDown3)
		checkRuntime("cookie third", "/api", "", true, false, wantUp3, wantDown3)
		checkPage("token third", "/apiv2", token, false, false, wantUp3, wantDown3)
		checkRuntime("token third", "/apiv2", token, false, false, wantUp3, wantDown3)
		closeLive()
	})
}

func panelOrToken(panel *http.Client, tokenClient *http.Client, panelXHR bool) *http.Client {
	if panelXHR {
		return panel
	}
	return tokenClient
}
