package app

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

// TestDefaultPanelRestartCore267 validates the real panel-triggered core
// restart path (ConfigService.RestartCore) with the default cron scheduler and
// a live VLESS TCP+UDP client. The old generation must finish in-flight TCP and
// directly owned UDP, settle once on the original DB/generation, and publish a
// fresh core generation without dropping or double-billing traffic.
func TestDefaultPanelRestartCore267(t *testing.T) {
	appTrafficForEachBackend(t, panelRestartCoreExercise)
}

func panelRestartCoreExercise(t *testing.T) {
	const name = "client-267-core"
	const uuid = "77777777-7777-4777-8777-777777777777"
	const inboundTag = "vless-267-core"
	const volume = int64(1000)

	service.DatabaseSwitchFence.ResetForTest()
	t.Cleanup(service.DatabaseSwitchFence.ResetForTest)
	webPort, subPort := appTrafficSeedSettings(t)
	inPort := appCronFreePort(t)
	for inPort == webPort || inPort == subPort {
		inPort = appCronFreePort(t)
	}
	appCronUpdateSetting(t, "config", `{"log":{"level":"warn"},"route":{"final":"direct"}}`)
	appCronUpdateSetting(t, "trafficAge", "1")
	appCronUpdateSetting(t, "maintenance", "true")
	db := database.GetDB()
	if err := db.Where("tag <> ?", "direct").Delete(&model.Outbound{}).Error; err != nil {
		t.Fatal(err)
	}

	a := appTrafficInit(t)
	t.Cleanup(appCronCloseDB)
	inboundData, err := json.Marshal(map[string]any{
		"type": "vless", "tag": inboundTag, "enable": true,
		"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
		"listen": "127.0.0.1", "listen_port": inPort,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.configService.Save("inbounds", "new", inboundData, "", "admin", "panel.example"); err != nil {
		t.Fatal(err)
	}
	var inbound model.Inbound
	if err := db.Where("tag = ?", inboundTag).First(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	clientData, err := json.Marshal(map[string]any{
		"name": name, "enable": true, "remark": name, "uuid": uuid, "volume": volume,
		"config":   map[string]any{"vless": map[string]any{"name": name, "uuid": uuid, "flow": ""}},
		"inbounds": []uint{inbound.Id},
		"links":    []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.configService.Save("clients", "new", clientData, "", "admin", "panel.example"); err != nil {
		t.Fatal(err)
	}
	var client model.Client
	if err := db.Where("name = ?", name).First(&client).Error; err != nil {
		t.Fatal(err)
	}
	if client.Id == 0 || client.UUID != uuid {
		t.Fatalf("panel client id=%d uuid=%q", client.Id, client.UUID)
	}
	appCronUpdateSetting(t, "maintenance", "false")
	t.Cleanup(func() {
		ctx, cancel := appTrafficBoundedCtx(5)
		defer cancel()
		if err := a.Stop(ctx); err != nil {
			t.Errorf("cleanup APP.Stop: %v", err)
		}
	})
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	oldBox := a.GetCore().GetInstance()
	if a.trafficCycle != nil || oldBox == nil || !a.GetCore().IsRunning() {
		t.Fatal("expected a live default APP core")
	}
	old := oldBox.SessionTracker()
	oldID := old.UserRuntimeSnapshot(nil).Instance

	tcpEcho := panel250StartTCPEcho(t)
	udpEcho := panel250StartUDPEcho(t)
	clientPort := panel250StartClientCore(t, inPort, uuid)
	tcpConn := panel250OpenSocksTCP(t, clientPort, tcpEcho)
	udpConn := panel250OpenSocksUDP(t, clientPort)
	tcpFirstUp, tcpFirstDown := tcpConn.exchange(t, "first-tcp")
	udpFirstUp, udpFirstDown := udpConn.exchange(t, udpEcho, "first-udp")
	if tcpFirstUp != 10 || tcpFirstDown != 11 || udpFirstUp != 9 || udpFirstDown != 10 {
		t.Fatalf("unexpected first payload lengths tcp=%d/%d udp=%d/%d", tcpFirstUp, tcpFirstDown, udpFirstUp, udpFirstDown)
	}
	panel250WaitTracker(t, old, client.Id, int64(tcpFirstUp+udpFirstUp), int64(tcpFirstDown+udpFirstDown))
	panel250WaitUsage(t, client.Id, 19, 21, 13)
	panel250RequireLedger(t, client.Id, name, inboundTag, volume,
		int64(tcpFirstUp), int64(tcpFirstDown), int64(udpFirstUp), int64(udpFirstDown), "scheduled-first")
	t.Logf("PANEL267_CORE_RESTART_FIRST usage=19/21 balance=960 history=19/21")

	tcpTailUp, tcpTailDown := tcpConn.exchange(t, "tail-tcp")
	udpTailUp, udpTailDown := udpConn.exchange(t, udpEcho, "tail-udp")
	if tcpTailUp != 9 || tcpTailDown != 10 || udpTailUp != 8 || udpTailDown != 9 {
		t.Fatalf("unexpected tail payload lengths tcp=%d/%d udp=%d/%d", tcpTailUp, tcpTailDown, udpTailUp, udpTailDown)
	}
	panel250WaitTracker(t, old, client.Id,
		int64(tcpFirstUp+tcpTailUp+udpFirstUp+udpTailUp),
		int64(tcpFirstDown+tcpTailDown+udpFirstDown+udpTailDown))
	if old.TrafficDrainStatus().Sealed {
		t.Fatal("old tracker unexpectedly sealed before panel restart")
	}

	if err := a.configService.RestartCore(); err != nil {
		t.Fatalf("panel RestartCore with real VLESS TCP+UDP tails: %v", err)
	}
	freshBox := a.GetCore().GetInstance()
	if !a.GetCore().IsRunning() || freshBox == nil || freshBox == oldBox || a.stopPending || a.coreStopErr != nil {
		t.Fatal("panel RestartCore did not publish a fresh core generation")
	}
	fresh := freshBox.SessionTracker()
	freshID := fresh.UserRuntimeSnapshot(nil).Instance
	status := old.TrafficDrainStatus()
	if freshID == "" || freshID == oldID || !status.Sealed || status.InFlightTCP != 0 || status.InFlightPacket != 0 ||
		status.CompletedTCP == 0 || status.CompletedPacket == 0 || status.PacketUnsupported != 0 || status.UnprovableClosed != 0 {
		t.Fatalf("old=%q fresh=%q status=%+v", oldID, freshID, status)
	}
	// The panel restart settles the old generation synchronously on the same DB.
	panel250RequireLedger(t, client.Id, name, inboundTag, volume,
		int64(tcpFirstUp+tcpTailUp), int64(tcpFirstDown+tcpTailDown),
		int64(udpFirstUp+udpTailUp), int64(udpFirstDown+udpTailDown), "core-restart-tail")
	panel250WaitTracker(t, old, client.Id,
		int64(tcpFirstUp+tcpTailUp+udpFirstUp+udpTailUp),
		int64(tcpFirstDown+tcpTailDown+udpFirstDown+udpTailDown))
	t.Logf("PANEL267_CORE_RESTART_TAIL old=%s fresh=%s usage=36/40 balance=924 history=36/40 drain=%+v", oldID, freshID, status)

	newClientPort := panel250StartClientCore(t, inPort, uuid)
	newTCP := panel250OpenSocksTCP(t, newClientPort, tcpEcho)
	newUDP := panel250OpenSocksUDP(t, newClientPort)
	newTCPUp, newTCPDown := newTCP.exchange(t, "new-tcp")
	newUDPUp, newUDPDown := newUDP.exchange(t, udpEcho, "new-udp")
	if newTCPUp != 8 || newTCPDown != 9 || newUDPUp != 7 || newUDPDown != 8 {
		t.Fatalf("unexpected new payload lengths tcp=%d/%d udp=%d/%d", newTCPUp, newTCPDown, newUDPUp, newUDPDown)
	}
	panel250WaitTracker(t, fresh, client.Id, int64(newTCPUp+newUDPUp), int64(newTCPDown+newUDPDown))
	panel250WaitUsage(t, client.Id, 51, 57, 13)
	panel250RequireLedger(t, client.Id, name, inboundTag, volume,
		int64(tcpFirstUp+tcpTailUp+newTCPUp), int64(tcpFirstDown+tcpTailDown+newTCPDown),
		int64(udpFirstUp+udpTailUp+newUDPUp), int64(udpFirstDown+udpTailDown+newUDPDown), "new-save")
	t.Logf("PANEL267_CORE_RESTART_NEW usage=51/57 balance=892 history=51/57")

	var rowsBefore int64
	if err := db.Model(&model.Stats{}).Count(&rowsBefore).Error; err != nil {
		t.Fatal(err)
	}
	bucket, err := a.SettingService.GetStatsBucketSeconds()
	if err != nil {
		t.Fatal(err)
	}
	stats := &service.StatsService{}
	for round := 1; round <= 2; round++ {
		if err := stats.SaveStats(true, bucket); err != nil {
			t.Fatalf("empty-%d SaveStats: %v", round, err)
		}
		panel250RequireLedger(t, client.Id, name, inboundTag, volume,
			int64(tcpFirstUp+tcpTailUp+newTCPUp), int64(tcpFirstDown+tcpTailDown+newTCPDown),
			int64(udpFirstUp+udpTailUp+newUDPUp), int64(udpFirstDown+udpTailDown+newUDPDown), fmt.Sprintf("empty-%d", round))
		var rowsAfter int64
		if err := db.Model(&model.Stats{}).Count(&rowsAfter).Error; err != nil {
			t.Fatal(err)
		}
		if rowsAfter != rowsBefore {
			t.Fatalf("empty-%d wrote %d history rows, want 0", round, rowsAfter-rowsBefore)
		}
		t.Logf("PANEL267_CORE_RESTART_EMPTY round=%d usage=51/57 balance=892 new_rows=0", round)
	}
	t.Logf("PANEL267_CORE_RESTART_FINAL first=19/21 restart=36/40 new=51/57 balance=892 empty_rounds=2 fresh=%s old=%s", freshID, oldID)
}
