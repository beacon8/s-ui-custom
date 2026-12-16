package api

import (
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

func crpHTTPRateExchangeTraffic(t *testing.T, client, tracked net.Conn, up, down int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	if err := client.SetDeadline(deadline); err != nil {
		t.Fatal("set exchange client deadline failed")
	}
	if err := tracked.SetDeadline(deadline); err != nil {
		t.Fatal("set exchange tracked deadline failed")
	}
	closeBoth := func() {
		_ = tracked.Close()
		_ = client.Close()
	}
	waitDone := func(done <-chan error) {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			closeBoth()
			t.Fatal("synthetic exchange did not finish within bounded wait")
		}
	}
	if up > 0 {
		done := make(chan error, 1)
		go func() {
			_, err := client.Write(make([]byte, up))
			done <- err
		}()
		buffer := make([]byte, up)
		if _, err := io.ReadFull(tracked, buffer); err != nil {
			closeBoth()
			waitDone(done)
			t.Fatal("synthetic upload read failed")
		}
		select {
		case err := <-done:
			if err != nil {
				closeBoth()
				t.Fatal("synthetic upload write failed")
			}
		case <-time.After(2 * time.Second):
			closeBoth()
			waitDone(done)
			t.Fatal("synthetic upload write not collected")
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
			closeBoth()
			waitDone(done)
			t.Fatal("synthetic download write failed")
		}
		select {
		case err := <-done:
			if err != nil {
				closeBoth()
				t.Fatal("synthetic download read failed")
			}
		case <-time.After(2 * time.Second):
			closeBoth()
			waitDone(done)
			t.Fatal("synthetic download read not collected")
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
		clientPeer, serverPeer := net.Pipe()
		initialDeadline := time.Now().Add(10 * time.Second)
		if err := clientPeer.SetDeadline(initialDeadline); err != nil {
			t.Fatal("set client deadline failed")
		}
		if err := serverPeer.SetDeadline(initialDeadline); err != nil {
			t.Fatal("set server deadline failed")
		}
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
