package app

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func panel250StartTCPEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				reader := bufio.NewReader(c)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if _, err := c.Write([]byte(strings.TrimSuffix(line, "\n") + "!\n")); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func panel250StartUDPEcho(t *testing.T) *net.UDPAddr {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			reply := append(append([]byte{}, buf[:n]...), '!')
			_, _ = conn.WriteToUDP(reply, addr)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr)
}

func panel250StartClientCore(t *testing.T, serverPort int, uuid string) int {
	t.Helper()
	socksPort := appCronFreePort(t)
	cfg := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d
		}],
		"outbounds": [{
			"type": "vless",
			"tag": "vless-out",
			"server": "127.0.0.1",
			"server_port": %d,
			"uuid": %q,
			"packet_encoding": ""
		}]
	}`, socksPort, serverPort, uuid)
	client := core.NewCore()
	if err := client.Start([]byte(cfg)); err != nil {
		t.Fatalf("start VLESS client core: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })
	return socksPort
}

type panel250TCPClient struct {
	conn net.Conn
	r    *bufio.Reader
}

func panel250OpenSocksTCP(t *testing.T, socksPort int, target string) *panel250TCPClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", socksPort), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil || greeting[0] != 5 || greeting[1] != 0 {
		t.Fatalf("SOCKS greeting=%v err=%v", greeting, err)
	}
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP(host).To4()
	var port int
	if _, err := fmt.Sscanf(portText, "%d", &port); err != nil || ip == nil {
		t.Fatalf("fixture target %q invalid", target)
	}
	request := append([]byte{5, 1, 0, 1}, ip...)
	request = append(request, byte(port>>8), byte(port))
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 || head[1] != 0 || head[3] != 1 {
		t.Fatalf("SOCKS connect reply=%v err=%v", head, err)
	}
	tail := make([]byte, 6)
	if _, err := io.ReadFull(conn, tail); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Time{})
	return &panel250TCPClient{conn: conn, r: bufio.NewReader(conn)}
}

func (c *panel250TCPClient) exchange(t *testing.T, msg string) (int, int) {
	t.Helper()
	_ = c.conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.conn.SetDeadline(time.Time{})
	request := msg + "\n"
	if _, err := io.WriteString(c.conn, request); err != nil {
		t.Fatal(err)
	}
	reply, err := c.r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	want := msg + "!\n"
	if reply != want {
		t.Fatalf("TCP echo reply=%q want %q", reply, want)
	}
	return len(request), len(reply)
}

type panel250UDPClient struct {
	control net.Conn
	udp     *net.UDPConn
}

func panel250OpenSocksUDP(t *testing.T, socksPort int) *panel250UDPClient {
	t.Helper()
	control, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", socksPort), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Close() })
	_ = control.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := control.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(control, greeting); err != nil || greeting[0] != 5 || greeting[1] != 0 {
		t.Fatalf("SOCKS greeting=%v err=%v", greeting, err)
	}
	if _, err := control.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(control, head); err != nil || head[0] != 5 || head[1] != 0 {
		t.Fatalf("SOCKS UDP reply=%v err=%v", head, err)
	}
	var host string
	switch head[3] {
	case 1:
		raw := make([]byte, 4)
		if _, err := io.ReadFull(control, raw); err != nil {
			t.Fatal(err)
		}
		host = net.IP(raw).String()
	case 3:
		length := make([]byte, 1)
		if _, err := io.ReadFull(control, length); err != nil {
			t.Fatal(err)
		}
		raw := make([]byte, int(length[0]))
		if _, err := io.ReadFull(control, raw); err != nil {
			t.Fatal(err)
		}
		host = string(raw)
	case 4:
		raw := make([]byte, 16)
		if _, err := io.ReadFull(control, raw); err != nil {
			t.Fatal(err)
		}
		host = net.IP(raw).String()
	default:
		t.Fatalf("SOCKS UDP atyp %d", head[3])
	}
	portBytes := make([]byte, 2)
	if _, err := io.ReadFull(control, portBytes); err != nil {
		t.Fatal(err)
	}
	port := int(binary.BigEndian.Uint16(portBytes))
	if host == "0.0.0.0" || host == "" {
		host = "127.0.0.1"
	}
	relay := &net.UDPAddr{IP: net.ParseIP(host), Port: port}
	udp, err := net.DialUDP("udp4", nil, relay)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = udp.Close() })
	_ = control.SetDeadline(time.Time{})
	return &panel250UDPClient{control: control, udp: udp}
}

func (c *panel250UDPClient) exchange(t *testing.T, target *net.UDPAddr, payload string) (int, int) {
	t.Helper()
	_ = c.udp.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.udp.SetDeadline(time.Time{})
	header := []byte{0, 0, 0, 1}
	header = append(header, target.IP.To4()...)
	header = append(header, byte(target.Port>>8), byte(target.Port))
	packet := append(append([]byte{}, header...), payload...)
	if _, err := c.udp.Write(packet); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 2048)
	n, err := c.udp.Read(buffer)
	if err != nil {
		t.Fatal(err)
	}
	if n < 10 || buffer[3] != 1 {
		t.Fatalf("SOCKS UDP reply malformed: %x", buffer[:n])
	}
	reply := string(buffer[10:n])
	want := payload + "!"
	if reply != want {
		t.Fatalf("UDP echo reply=%q want %q", reply, want)
	}
	return len(payload), len(reply)
}

func panel250WaitTracker(t *testing.T, tracker *core.SessionTracker, id uint, up, down int64) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		snap := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(id)})
		if len(snap.Clients) == 1 && snap.Clients[0].Up == up && snap.Clients[0].Down == down && snap.Instance != "" {
			return snap.Instance
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracker summary=%+v want id=%d %d/%d", snap, id, up, down)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func panel250WaitUsage(t *testing.T, id uint, up, down, seconds int64) {
	t.Helper()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	for {
		usage, err := database.LoadClientUsage(database.GetDB(), []uint{id})
		if err != nil {
			t.Fatal(err)
		}
		row, ok := usage[id]
		if ok && row.TotalUp == up && row.TotalDown == down {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("scheduled usage=%+v ok=%v want %d/%d", row, ok, up, down)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func panel250RequireLedger(t *testing.T, id uint, name, inboundTag string, volume, tcpUp, tcpDown, udpUp, udpDown int64, stage string) {
	t.Helper()
	db := database.GetDB()
	usages, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatal(err)
	}
	usage, ok := usages[id]
	var stored model.Client
	if err := db.Select("id", "volume").First(&stored, id).Error; err != nil {
		t.Fatal(err)
	}
	up, down := tcpUp+udpUp, tcpDown+udpDown
	balance := stored.Volume - (usage.TotalUp - usage.BaseUp) - (usage.TotalDown - usage.BaseDown)
	if !ok || usage.TotalUp != up || usage.TotalDown != down || usage.BaseUp != 0 || usage.BaseDown != 0 || stored.Volume != volume || balance != volume-up-down {
		t.Fatalf("%s usage=%+v ok=%v volume=%d balance=%d want %d/%d balance=%d", stage, usage, ok, stored.Volume, balance, up, down, volume-up-down)
	}
	var histories []string
	for _, dim := range []struct {
		resource, tag string
		up, down      int64
	}{{"user", name, up, down}, {"inbound", inboundTag, up, down}, {"outbound", "direct", up, down}} {
		var h struct{ Up, Down int64 }
		if err := db.Model(&model.Stats{}).Where("resource = ? AND tag = ?", dim.resource, dim.tag).
			Select("COALESCE(SUM(CASE WHEN direction THEN traffic ELSE 0 END), 0) AS up, COALESCE(SUM(CASE WHEN NOT direction THEN traffic ELSE 0 END), 0) AS down").Scan(&h).Error; err != nil {
			t.Fatal(err)
		}
		if h.Up != dim.up || h.Down != dim.down {
			t.Fatalf("%s history %s/%s=%d/%d want %d/%d", stage, dim.resource, dim.tag, h.Up, h.Down, dim.up, dim.down)
		}
		histories = append(histories, fmt.Sprintf("%s/%s=%d/%d", dim.resource, dim.tag, h.Up, h.Down))
	}
	t.Logf("PANEL250_LEDGER stage=%s id=%d usage=%d/%d balance=%d %s", stage, id, usage.TotalUp, usage.TotalDown, balance, strings.Join(histories, " "))
}

func TestDefaultPanelVLESSMixedRestart267(t *testing.T) {
	appTrafficForEachBackend(t, panel250Exercise)
}

func panel250Exercise(t *testing.T) {
	const name = "client-250"
	const uuid = "55555555-5555-4555-8555-555555555555"
	const inboundTag = "vless-250"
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
	var outbounds []model.Outbound
	if err := db.Find(&outbounds).Error; err != nil || len(outbounds) != 1 || outbounds[0].Type != "direct" || outbounds[0].Tag != "direct" || string(outbounds[0].Options) != "{}" {
		t.Fatalf("fixture must have one unconfigured direct outbound: count=%d err=%v", len(outbounds), err)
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
	if a.GetCore().IsRunning() || a.GetCore().GetInstance() != nil {
		t.Fatal("maintenance fixture unexpectedly started a core")
	}
	rendered, err := a.configService.GetConfig("")
	if err != nil || rendered == nil || !strings.Contains(string(*rendered), uuid) {
		t.Fatalf("rendered panel config omitted the client credential: %v", err)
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
	if got := a.GetCore().ClientIdentities()[name]; got != uint64(client.Id) {
		t.Fatalf("panel identity=%d want %d", got, client.Id)
	}
	old := oldBox.SessionTracker()

	tcpEcho := panel250StartTCPEcho(t)
	udpEcho := panel250StartUDPEcho(t)
	clientPort := panel250StartClientCore(t, inPort, uuid)
	tcpConn := panel250OpenSocksTCP(t, clientPort, tcpEcho)
	udpConn := panel250OpenSocksUDP(t, clientPort)

	// Initial traffic on real VLESS TCP and UDP existing paths.
	tcpFirstUp, tcpFirstDown := tcpConn.exchange(t, "first-tcp")
	udpFirstUp, udpFirstDown := udpConn.exchange(t, udpEcho, "first-udp")
	if tcpFirstUp != 10 || tcpFirstDown != 11 || udpFirstUp != 9 || udpFirstDown != 10 {
		t.Fatalf("unexpected first payload lengths tcp=%d/%d udp=%d/%d", tcpFirstUp, tcpFirstDown, udpFirstUp, udpFirstDown)
	}
	oldID := panel250WaitTracker(t, old, client.Id, int64(tcpFirstUp+udpFirstUp), int64(tcpFirstDown+udpFirstDown))
	var liveTCP, liveUDP bool
	for _, session := range old.Sessions() {
		if session.ClientID == uint64(client.Id) && session.User == name && session.Inbound == inboundTag {
			switch session.Network {
			case "tcp":
				liveTCP = true
			case "udp":
				liveUDP = true
			}
		}
	}
	if !liveTCP || !liveUDP {
		t.Fatalf("real VLESS auth sessions missing protocol: tcp=%t udp=%t sessions=%+v", liveTCP, liveUDP, old.Sessions())
	}
	t.Logf("PANEL250_SESSIONS id=%d user=%s inbound=%s tcp=%t udp=%t", client.Id, name, inboundTag, liveTCP, liveUDP)

	// Actual default cron commits the first window.
	panel250WaitUsage(t, client.Id, 19, 21, 13)
	panel250RequireLedger(t, client.Id, name, inboundTag, volume,
		int64(tcpFirstUp), int64(tcpFirstDown), int64(udpFirstUp), int64(udpFirstDown), "scheduled-first")
	t.Logf("PANEL267_FIRST usage=19/21 balance=960 observer_dependency=false")

	// Old-generation tails, still on the same real VLESS connections.
	tcpTailUp, tcpTailDown := tcpConn.exchange(t, "tail-tcp")
	udpTailUp, udpTailDown := udpConn.exchange(t, udpEcho, "tail-udp")
	if tcpTailUp != 9 || tcpTailDown != 10 || udpTailUp != 8 || udpTailDown != 9 {
		t.Fatalf("unexpected tail payload lengths tcp=%d/%d udp=%d/%d", tcpTailUp, tcpTailDown, udpTailUp, udpTailDown)
	}
	panel250WaitTracker(t, old, client.Id,
		int64(tcpFirstUp+tcpTailUp+udpFirstUp+udpTailUp),
		int64(tcpFirstDown+tcpTailDown+udpFirstDown+udpTailDown))
	preStatus := old.TrafficDrainStatus()
	if preStatus.Sealed {
		t.Fatalf("unexpected pre-stop sealed drain status: %+v", preStatus)
	}
	t.Logf("PANEL250_PRE old_tracker=%s tcp=%d/%d udp=%d/%d drain=%+v", oldID, tcpFirstUp+tcpTailUp, tcpFirstDown+tcpTailDown, udpFirstUp+udpTailUp, udpFirstDown+udpTailDown, preStatus)

	ctx, cancel := appTrafficBoundedCtx(5)
	restartErr := a.RestartApp(ctx)
	cancel()
	if restartErr != nil {
		// Preserve the original failure and record the unchanged observable
		// state for the default-off direct UDP path.
		usageAfter, usageErr := database.LoadClientUsage(database.GetDB(), []uint{client.Id})
		var storedAfter model.Client
		_ = database.GetDB().Select("id", "volume").First(&storedAfter, client.Id).Error
		oldRuntime := old.ClientRuntimeSummarySnapshot([]uint64{uint64(client.Id)})
		statusAfter := old.TrafficDrainStatus()
		retryCtx, retryCancel := appTrafficBoundedCtx(5)
		retryErr := a.RestartApp(retryCtx)
		retryCancel()
		usageRetry, retryUsageErr := database.LoadClientUsage(database.GetDB(), []uint{client.Id})
		newFlow := "refused"
		if conn, dialErr := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", inPort), time.Second); dialErr == nil {
			_ = conn.Close()
			newFlow = "accepted"
		}
		t.Logf("PANEL267_OFF original_error=%v", restartErr)
		t.Logf("PANEL267_OFF old_usage=%d/%d usage_err=%v stored_volume=%d core_running=%t core_instance_nil=%t scheduler_retained=%t default_stop_pending=%v stop_pending=%t sticky_core_stop_err=%t retry_error=%v retry_same_error=%t retry_usage=%d/%d retry_usage_err=%v old_tracker_sealed=%t packet_unsupported=%d old_runtime=%+v new_flow=%s",
			usageAfter[client.Id].TotalUp, usageAfter[client.Id].TotalDown, usageErr, storedAfter.Volume,
			a.GetCore().IsRunning(), a.GetCore().GetInstance() == nil, a.cronJob.DefaultTrafficStop() != nil,
			a.stopPending, a.stopPending, a.coreStopErr != nil, retryErr, retryErr != nil && a.coreStopErr != nil && strings.Contains(retryErr.Error(), a.coreStopErr.Error()),
			usageRetry[client.Id].TotalUp, usageRetry[client.Id].TotalDown, retryUsageErr,
			statusAfter.Sealed, statusAfter.PacketUnsupported, oldRuntime, newFlow)
		t.Fatalf("normal APP.RestartApp with real VLESS TCP+UDP tails: %v", restartErr)
	}
	freshBox := a.GetCore().GetInstance()
	if a.trafficCycle != nil || freshBox == nil || freshBox == oldBox || a.stopPending || a.coreStopErr != nil {
		t.Fatal("normal APP restart did not publish a fresh core")
	}
	fresh := freshBox.SessionTracker()
	freshID := fresh.UserRuntimeSnapshot(nil).Instance
	status := old.TrafficDrainStatus()
	if freshID == "" || freshID == oldID || status.PacketUnsupported != 0 || status.InFlightPacket != 0 {
		t.Fatalf("old=%q fresh=%q status=%+v", oldID, freshID, status)
	}
	panel250WaitUsage(t, client.Id, 36, 40, 3)
	panel250RequireLedger(t, client.Id, name, inboundTag, volume,
		int64(tcpFirstUp+tcpTailUp), int64(tcpFirstDown+tcpTailDown),
		int64(udpFirstUp+udpTailUp), int64(udpFirstDown+udpTailDown), "restart-tail")
	if got := panel250WaitTracker(t, old, client.Id,
		int64(tcpFirstUp+tcpTailUp+udpFirstUp+udpTailUp),
		int64(tcpFirstDown+tcpTailDown+udpFirstDown+udpTailDown)); got != oldID {
		t.Fatalf("old runtime changed generation: got=%q want=%q", got, oldID)
	}
	t.Logf("PANEL250_RESTART old=%s fresh=%s drain=%+v", oldID, freshID, status)
	t.Logf("PANEL267_RESTART usage=36/40 balance=924 observer_dependency=false")

	// New generation: fresh client connection after the normal restart.
	newClientPort := panel250StartClientCore(t, inPort, uuid)
	newTCP := panel250OpenSocksTCP(t, newClientPort, tcpEcho)
	newUDP := panel250OpenSocksUDP(t, newClientPort)
	newTCPUp, newTCPDown := newTCP.exchange(t, "new-tcp")
	newUDPUp, newUDPDown := newUDP.exchange(t, udpEcho, "new-udp")
	if newTCPUp != 8 || newTCPDown != 9 || newUDPUp != 7 || newUDPDown != 8 {
		t.Fatalf("unexpected new payload lengths tcp=%d/%d udp=%d/%d", newTCPUp, newTCPDown, newUDPUp, newUDPDown)
	}
	panel250WaitTracker(t, fresh, client.Id, int64(newTCPUp+newUDPUp), int64(newTCPDown+newUDPDown))

	// Actual default cron credits the new generation's first window.
	panel250WaitUsage(t, client.Id, 51, 57, 13)
	panel250RequireLedger(t, client.Id, name, inboundTag, volume,
		int64(tcpFirstUp+tcpTailUp+newTCPUp), int64(tcpFirstDown+tcpTailDown+newTCPDown),
		int64(udpFirstUp+udpTailUp+newUDPUp), int64(udpFirstDown+udpTailDown+newUDPDown), "new-save")
	t.Logf("PANEL267_NEW usage=51/57 balance=892 observer_dependency=false")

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
		t.Logf("PANEL267_EMPTY round=%d usage=51/57 balance=892 new_rows=0", round)
	}
	if got := panel250WaitTracker(t, old, client.Id,
		int64(tcpFirstUp+tcpTailUp+udpFirstUp+udpTailUp),
		int64(tcpFirstDown+tcpTailDown+udpFirstDown+udpTailDown)); got != oldID {
		t.Fatal("final old tracker observation changed")
	}
	t.Logf("PANEL267_FINAL observer_dependency=false first=19/21 restart=36/40 new=51/57 balance=892 empty_rounds=2 old_tracker=%s", oldID)
}
