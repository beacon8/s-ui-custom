package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"runtime"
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

func crpHTTPRateWaitNextMillis(t *testing.T) {
	t.Helper()
	start := time.Now().UnixMilli()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().UnixMilli() == start {
		if time.Now().After(deadline) {
			t.Fatal("clock did not advance within bounded wait")
		}
		runtime.Gosched()
	}
}

func crpHTTPRateExchangeTraffic(t *testing.T, client, tracked net.Conn, up, down int) {
	t.Helper()
	if up > 0 {
		done := make(chan error, 1)
		go func() {
			_, err := client.Write(make([]byte, up))
			done <- err
		}()
		buffer := make([]byte, up)
		if _, err := io.ReadFull(tracked, buffer); err != nil {
			t.Fatal("synthetic upload read failed")
		}
		if err := <-done; err != nil {
			t.Fatal("synthetic upload write failed")
		}
	}
	if down > 0 {
		done := make(chan error, 1)
		go func() {
			buffer := make([]byte, down)
			_, err := io.ReadFull(client, buffer)
			done <- err
		}()
		if _, err := tracked.Write(make([]byte, down)); err != nil {
			t.Fatal("synthetic download write failed")
		}
		if err := <-done; err != nil {
			t.Fatal("synthetic download read failed")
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
			"type": "vless", "tag": "crp-rate-in", "enable": true,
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
		if err := db.Where("tag = ?", "crp-rate-in").First(&inbound).Error; err != nil {
			t.Fatal(err)
		}
		panel := loginClientResource(t, srv)
		const clientName = "crp-rate-http-alice"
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
		tracker := diagCore.GetInstance().SessionTracker()
		clientPeer, serverPeer := net.Pipe()
		ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(created.ID), Name: clientName})
		metadata := adapter.InboundContext{
			Inbound:     "crp-rate-in",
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
		crpHTTPRateWaitNextMillis(t)
		crpHTTPRateExchangeTraffic(t, clientPeer, tracked, 9, 4)
		second := tracker.GetStats()
		if up, down, rows := crpHTTPRateUserStats(*second, clientName); up != 9 || down != 4 || rows != 2 {
			t.Fatalf("second period up=%d down=%d rows=%d, want 9/4", up, down, rows)
		}
		observed := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(created.ID)}, clientName)
		if !observed.PeriodComplete || observed.PeriodEndMs <= observed.PeriodStartMs || len(observed.Clients) != 1 {
			t.Fatal("second observed period metadata incomplete")
		}
		entry := observed.Clients[0]
		if !entry.PeriodKnown || entry.PeriodOverflow || entry.PeriodUp != 9 || entry.PeriodDown != 4 {
			t.Fatalf("second observed entry known=%v overflow=%v up=%d down=%d", entry.PeriodKnown, entry.PeriodOverflow, entry.PeriodUp, entry.PeriodDown)
		}
		duration := observed.PeriodEndMs - observed.PeriodStartMs
		wantUp := float64(entry.PeriodUp) / (float64(duration) / 1000.0)
		wantDown := float64(entry.PeriodDown) / (float64(duration) / 1000.0)
		for i := 0; i < 2; i++ {
			checkPage("cookie second", "/api", "", true, false, wantUp, wantDown)
			checkRuntime("cookie second", "/api", "", true, false, wantUp, wantDown)
			checkPage("token second", "/apiv2", token, false, false, wantUp, wantDown)
			checkRuntime("token second", "/apiv2", token, false, false, wantUp, wantDown)
		}

		// Repeated polls did not consume counters; next boundary shows only the
		// new increment and updates HTTP rates to the new actual interval.
		crpHTTPRateWaitNextMillis(t)
		crpHTTPRateExchangeTraffic(t, clientPeer, tracked, 6, 2)
		third := tracker.GetStats()
		if up, down, rows := crpHTTPRateUserStats(*third, clientName); up != 6 || down != 2 || rows != 2 {
			t.Fatalf("third period up=%d down=%d rows=%d, want 6/2", up, down, rows)
		}
		observed3 := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(created.ID)}, clientName)
		if !observed3.PeriodComplete || observed3.PeriodEndMs <= observed3.PeriodStartMs || len(observed3.Clients) != 1 ||
			!observed3.Clients[0].PeriodKnown || observed3.Clients[0].PeriodOverflow ||
			observed3.Clients[0].PeriodUp != 6 || observed3.Clients[0].PeriodDown != 2 {
			t.Fatal("third observed period metadata invalid")
		}
		duration3 := observed3.PeriodEndMs - observed3.PeriodStartMs
		wantUp3 := float64(observed3.Clients[0].PeriodUp) / (float64(duration3) / 1000.0)
		wantDown3 := float64(observed3.Clients[0].PeriodDown) / (float64(duration3) / 1000.0)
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
