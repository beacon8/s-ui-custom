package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
)

func crpMinimalCoreConfig() string {
	return `{"log":{"level":"error"},"outbounds":[{"type":"direct","tag":"direct"}]}`
}

func crpVlessServerConfig(port int, username, uuid string) string {
	return fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "vless",
			"tag": "crp-vless-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"name": %q, "uuid": %q}]
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port, username, uuid)
}

func crpStartVlessClient(t *testing.T, serverPort int, uuid string) string {
	t.Helper()
	socksPort := sessionIndexFreePort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"username": "u", "password": "p"}]
		}],
		"outbounds": [{
			"type": "vless",
			"tag": "vless-out",
			"server": "127.0.0.1",
			"server_port": %d,
			"uuid": %q
		}]
	}`, socksPort, serverPort, uuid)
	client := core.NewCore()
	if err := client.Start([]byte(config)); err != nil {
		t.Fatal("start vless client failed")
	}
	t.Cleanup(func() { _ = client.Stop() })
	return fmt.Sprintf("127.0.0.1:%d", socksPort)
}

func crpWaitSessions(t *testing.T, tracker *core.SessionTracker, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got int
	for time.Now().Before(deadline) {
		got = len(tracker.Sessions())
		if got == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("tracker sessions = %d, want %d", got, want)
}

func crpWaitClientSessions(t *testing.T, tracker *core.SessionTracker, id uint64, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var got int
	for time.Now().Before(deadline) {
		got = tracker.ClientSessions(id, 0, 10).Total
		if got == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client %d sessions = %d, want %d", id, got, want)
}

func crpWaitStableCumulative(t *testing.T, tracker *core.SessionTracker, id uint64, wantUp, wantDown int64) core.ClientRuntime {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var lastUp, lastDown int64
	for time.Now().Before(deadline) {
		snap := tracker.ClientRuntimeSummarySnapshot([]uint64{id})
		if len(snap.Clients) == 1 && snap.Clients[0].ClientID == id {
			lastUp, lastDown = snap.Clients[0].Up, snap.Clients[0].Down
			if lastUp == wantUp && lastDown == wantDown {
				return snap.Clients[0]
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("stable cumulative id=%d up=%d down=%d, want %d/%d", id, lastUp, lastDown, wantUp, wantDown)
	return core.ClientRuntime{}
}

func crpAssertClientSessionsStable(t *testing.T, tracker *core.SessionTracker, id uint64) {
	t.Helper()
	page := tracker.ClientSessions(id, 0, 10)
	if page.Total != 1 || len(page.Sessions) != 1 {
		t.Fatalf("client sessions id=%d total=%d listed=%d, want 1", id, page.Total, len(page.Sessions))
	}
	if page.Sessions[0].ClientID != id {
		t.Fatalf("session clientID match=%v expected=%d", page.Sessions[0].ClientID == id, id)
	}
}

func crpUserStats(stats []model.Stats, tag string) (up, down int64, rows int) {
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

func crpRuntimeFields(rt *ClientRuntime) string {
	if rt == nil {
		return "nil"
	}
	return fmt.Sprintf("online=%v connections=%d ips=%d ratesNull=%v", rt.Online, rt.Connections, rt.IPs, rt.UpBps == nil && rt.DownBps == nil)
}

func crpFindPageRuntime(t *testing.T, svc *ClientResourceService, id uint) (*ClientRuntime, *ClientListRow, *ClientRuntimeResponse) {
	t.Helper()
	page, ce := svc.ClientPage(ClientPageRequest{Limit: 100})
	if ce != nil {
		t.Fatalf("page error code=%s", ce.Code)
	}
	var found *ClientListRow
	for i := range page.Items {
		if page.Items[i].ID == id {
			found = &page.Items[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("page missing client %d", id)
	}
	rt, ce := svc.ClientRuntimePage([]uint{id})
	if ce != nil || rt == nil || len(rt.Items) != 1 || rt.Items[0].ID != id {
		hasRT := rt != nil
		items := 0
		itemID := uint(0)
		if rt != nil {
			items = len(rt.Items)
			if items > 0 {
				itemID = rt.Items[0].ID
			}
		}
		code := ""
		if ce != nil {
			code = ce.Code
		}
		t.Fatalf("runtime page id=%d hasRT=%v items=%d itemID=%d code=%s", id, hasRT, items, itemID, code)
	}
	if rt.SampledAt <= 0 {
		t.Fatalf("runtime sampledAt = %d", rt.SampledAt)
	}
	return found.Runtime, found, rt
}

func crpUint64Identities(in map[string]uint) map[string]uint64 {
	out := make(map[string]uint64, len(in))
	for name, id := range in {
		out[name] = uint64(id)
	}
	return out
}

func TestClientRuntimePageRealVLESSStableViewDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := &model.Client{Name: "crp-alice", Enable: true, Config: json.RawMessage(`{"vless":{"name":"crp-alice","uuid":"b831381d-6324-4d53-ad4f-8cda48b30811"}}`)}
		bob := &model.Client{Name: "crp-bob", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(alice).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(bob).Error; err != nil {
			t.Fatal(err)
		}

		server := core.NewCore()
		previousCore := corePtr
		corePtr = server
		t.Cleanup(func() {
			corePtr = previousCore
			_ = server.Stop()
		})
		loadAndPublish := func() {
			t.Helper()
			identities, err := loadClientIdentitySnapshot(db)
			if err != nil {
				t.Fatalf("load identity snapshot: %v", err)
			}
			publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		}
		loadAndPublish()
		serverPort := sessionIndexFreePort(t)
		if err := server.StartWithInboundOrigins([]byte(crpVlessServerConfig(serverPort, "crp-alice", uuid)), nil, nil); err != nil {
			t.Fatal("start vless server failed")
		}
		tracker := server.GetInstance().SessionTracker()

		socksAddr := crpStartVlessClient(t, serverPort, uuid)
		echo := sessionIndexEchoServer(t)
		conn := sessionIndexSocksConn(t, socksAddr, "u", "p", echo)
		closed := false
		closeConn := func() {
			if closed {
				return
			}
			closed = true
			_ = conn.Close()
		}
		t.Cleanup(closeConn)

		echoThroughProxy(t, conn, "warm")
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 1)
		crpAssertClientSessionsStable(t, tracker, uint64(alice.Id))
		crpWaitStableCumulative(t, tracker, uint64(alice.Id), 4, 4)
		warmStats := tracker.GetStats()
		if up, down, rows := crpUserStats(*warmStats, "crp-alice"); up != 4 || down != 4 || rows != 2 {
			t.Fatalf("warm stats up=%d down=%d rows=%d, want 4/4 exact", up, down, rows)
		}

		svc := &ClientResourceService{}
		for i := 0; i < 3; i++ {
			rt, row, full := crpFindPageRuntime(t, svc, alice.Id)
			if rt == nil || !rt.Online || rt.Connections != 1 || rt.IPs != 1 {
				t.Fatalf("live runtime sample %d id=%d %s", i, row.ID, crpRuntimeFields(rt))
			}
			if rt.UpBps != nil || rt.DownBps != nil {
				t.Fatalf("live runtime rates not null")
			}
			raw, _ := json.Marshal(row)
			if !strings.Contains(string(raw), `"upBps":null`) || !strings.Contains(string(raw), `"downBps":null`) {
				t.Fatal("page JSON rate fields must be null")
			}
			for fi, forbidden := range []string{uuid, "127.0.0.1", `"config"`, `"ips":[`, "192.0.2"} {
				if strings.Contains(string(raw), forbidden) {
					t.Fatalf("page row leaked forbidden pattern index=%d", fi)
				}
			}
			rawRT, _ := json.Marshal(full)
			for fi, forbidden := range []string{uuid, "127.0.0.1", `"ips":[`} {
				if strings.Contains(string(rawRT), forbidden) {
					t.Fatalf("runtime response leaked forbidden pattern index=%d", fi)
				}
			}
		}

		// One strict empty period while the connection stays idle: online is
		// still proven by the live connection, never by chasing zero.
		emptyWarm := tracker.GetStats()
		if len(*emptyWarm) != 0 {
			t.Fatalf("warm empty cycle rows=%d, want 0", len(*emptyWarm))
		}
		rt, _, _ := crpFindPageRuntime(t, svc, alice.Id)
		if rt == nil || !rt.Online || rt.Connections != 1 || rt.IPs != 1 {
			t.Fatalf("idle live runtime %s", crpRuntimeFields(rt))
		}

		// Repeated polls must not consume bytes: stable-id cumulative must show
		// 4+6 before disconnect, then legacy GetStats drains exactly 6/6.
		echoThroughProxy(t, conn, "abcdef")
		crpWaitStableCumulative(t, tracker, uint64(alice.Id), 10, 10)
		for i := 0; i < 3; i++ {
			if rt, _, _ := crpFindPageRuntime(t, svc, alice.Id); rt == nil || !rt.Online {
				t.Fatalf("poll %d before close %s", i, crpRuntimeFields(rt))
			}
		}
		closeConn()
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 0)
		drained := tracker.GetStats()
		up, down, rows := crpUserStats(*drained, "crp-alice")
		if up != 6 || down != 6 || rows != 2 {
			t.Fatalf("stats after polls = up %d down %d rows %d, want 6/6 exact", up, down, rows)
		}
		rt, row, _ := crpFindPageRuntime(t, svc, alice.Id)
		if rt == nil || !rt.Online || rt.Connections != 0 || rt.IPs != 0 {
			t.Fatalf("closed stream active-period runtime id=%d %s", row.ID, crpRuntimeFields(rt))
		}
		empty := tracker.GetStats()
		if up, down, rows := crpUserStats(*empty, "crp-alice"); up != 0 || down != 0 || rows != 0 {
			t.Fatalf("second stats cycle up=%d down=%d rows=%d", up, down, rows)
		}
		if len(*empty) != 0 {
			t.Fatalf("second stats cycle rows=%d, want 0", len(*empty))
		}
		rt, _, _ = crpFindPageRuntime(t, svc, alice.Id)
		if rt == nil || rt.Online || rt.Connections != 0 || rt.IPs != 0 {
			t.Fatalf("next empty period runtime %s, want trusted offline false/0", crpRuntimeFields(rt))
		}

		// Rename: DB identity changes before the published authorization snapshot
		// is updated -> unknown until published; then trusted offline.
		if err := db.Model(&model.Client{}).Where("id = ?", bob.Id).Update("name", "crp-bob2").Error; err != nil {
			t.Fatal(err)
		}
		if rt, _, _ := crpFindPageRuntime(t, svc, bob.Id); rt != nil {
			t.Fatalf("rename before publish runtime %s, want null", crpRuntimeFields(rt))
		}
		loadAndPublish()
		if rt, _, _ := crpFindPageRuntime(t, svc, bob.Id); rt == nil || rt.Online || rt.Connections != 0 || rt.IPs != 0 {
			t.Fatalf("rename after publish runtime %s", crpRuntimeFields(rt))
		}

		// Unknown/unpublished client remains null, never offline zero.
		ghost := &model.Client{Name: "crp-ghost", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(ghost).Error; err != nil {
			t.Fatal(err)
		}
		if rt, _, _ := crpFindPageRuntime(t, svc, ghost.Id); rt != nil {
			t.Fatalf("unpublished client runtime %s, want null", crpRuntimeFields(rt))
		}

		// Deleted old id traffic must not mark a same-name recreated new id active.
		conn2 := sessionIndexSocksConn(t, socksAddr, "u", "p", echo)
		echoThroughProxy(t, conn2, "old-id")
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 1)
		crpAssertClientSessionsStable(t, tracker, uint64(alice.Id))
		crpWaitStableCumulative(t, tracker, uint64(alice.Id), 16, 16)
		_ = conn2.Close()
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 0)
		oldActive := tracker.GetStats()
		if up, down, rows := crpUserStats(*oldActive, "crp-alice"); up != 6 || down != 6 || rows != 2 {
			t.Fatalf("old id stats up=%d down=%d rows=%d, want 6/6 exact", up, down, rows)
		}
		oldID := alice.Id
		if err := db.Delete(&model.Client{}, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		recreated := &model.Client{Name: "crp-alice", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(recreated).Error; err != nil {
			t.Fatal(err)
		}
		if rt, _, _ := crpFindPageRuntime(t, svc, recreated.Id); rt != nil {
			t.Fatalf("recreate before publish runtime %s, want null", crpRuntimeFields(rt))
		}
		loadAndPublish()
		if rt, _, _ := crpFindPageRuntime(t, svc, recreated.Id); rt == nil || rt.Online || rt.Connections != 0 || rt.IPs != 0 {
			t.Fatalf("recreated id inherited old id traffic %s", crpRuntimeFields(rt))
		}

		// Stop -> unknown null, never stale online/offline.
		boxBefore := server.GetInstance()
		instanceBefore := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(oldID)}).Instance
		if err := server.Stop(); err != nil {
			t.Fatal(err)
		}
		if rt, _, _ := crpFindPageRuntime(t, svc, recreated.Id); rt != nil {
			t.Fatalf("stopped core runtime %s, want null", crpRuntimeFields(rt))
		}
		// Restart generation change: fresh tracker; old online generation is gone.
		if err := server.StartWithInboundOrigins([]byte(crpVlessServerConfig(serverPort, "crp-alice", uuid)), nil, nil); err != nil {
			t.Fatalf("restart core: %v", err)
		}
		newTracker := server.GetInstance().SessionTracker()
		if server.GetInstance() == boxBefore || tracker == newTracker {
			t.Fatal("restart did not replace box/tracker generation")
		}
		instanceAfter := newTracker.ClientRuntimeSummarySnapshot([]uint64{uint64(recreated.Id)}).Instance
		if instanceBefore == "" || instanceAfter == "" || instanceBefore == instanceAfter {
			t.Fatalf("instance generation invalid beforeEmpty=%v afterEmpty=%v same=%v", instanceBefore == "", instanceAfter == "", instanceBefore == instanceAfter)
		}
		if rt, _, _ := crpFindPageRuntime(t, svc, recreated.Id); rt == nil || rt.Online || rt.Connections != 0 || rt.IPs != 0 {
			t.Fatalf("restarted core runtime %s", crpRuntimeFields(rt))
		}
	})
}

func TestClientRuntimePageReadOnlyLegacyStatsExact(t *testing.T) {
	db := clientPageSetup(t)
	client := &model.Client{Name: "crp-legacy", Enable: true, Config: json.RawMessage(`{}`)}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	server := core.NewCore()
	previousCore := corePtr
	corePtr = server
	t.Cleanup(func() {
		corePtr = previousCore
		_ = server.Stop()
	})
	publishStartSnapshot(&coreStartSnapshot{Identities: map[string]uint64{client.Name: uint64(client.Id)}})
	if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
		t.Fatal(err)
	}
	tracker := server.GetInstance().SessionTracker()
	principal := identity.Principal{ClientID: uint64(client.Id), Name: client.Name}
	clientConn, trackedConn := routeServiceSyntheticSession(t, tracker, client.Name, "192.0.2.50:50000", &principal)
	closed := false
	closeBoth := func() {
		if closed {
			return
		}
		closed = true
		_ = clientConn.Close()
		_ = trackedConn.Close()
	}
	t.Cleanup(closeBoth)
	exchangeServiceTraffic(t, clientConn, trackedConn, 9, 4)

	svc := &ClientResourceService{}
	for i := 0; i < 3; i++ {
		rt, _, _ := crpFindPageRuntime(t, svc, client.Id)
		if rt == nil || !rt.Online || rt.Connections != 1 || rt.IPs != 1 {
			t.Fatalf("legacy live sample %d %s", i, crpRuntimeFields(rt))
		}
	}
	first := tracker.GetStats()
	if up, down, rows := crpUserStats(*first, client.Name); up != 9 || down != 4 || rows != 2 {
		t.Fatalf("legacy exact stats = %d/%d rows=%d, want 9/4", up, down, rows)
	}
	closeBoth()
	crpWaitClientSessions(t, tracker, uint64(client.Id), 0)
	second := tracker.GetStats()
	if up, down, rows := crpUserStats(*second, client.Name); up != 0 || down != 0 || rows != 0 {
		t.Fatalf("second legacy cycle not empty: %d/%d rows=%d", up, down, rows)
	}
	rt, _, _ := crpFindPageRuntime(t, svc, client.Id)
	if rt == nil || rt.Online || rt.Connections != 0 || rt.IPs != 0 {
		t.Fatalf("legacy empty cycle runtime %s", crpRuntimeFields(rt))
	}
}

func TestClientRuntimePageReadOnlyBatchPendingUndisturbed(t *testing.T) {
	db := clientPageSetup(t)
	client := &model.Client{Name: "crp-batch", Enable: true, Config: json.RawMessage(`{}`)}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	server := core.NewCore()
	previousCore := corePtr
	corePtr = server
	t.Cleanup(func() {
		corePtr = previousCore
		_ = server.Stop()
	})
	publishStartSnapshot(&coreStartSnapshot{Identities: map[string]uint64{client.Name: uint64(client.Id)}})
	if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
		t.Fatal(err)
	}
	tracker := server.GetInstance().SessionTracker()
	principal := identity.Principal{ClientID: uint64(client.Id), Name: client.Name}
	clientConn, trackedConn := routeServiceSyntheticSession(t, tracker, client.Name, "192.0.2.60:50000", &principal)
	closed := false
	closeBoth := func() {
		if closed {
			return
		}
		closed = true
		_ = clientConn.Close()
		_ = trackedConn.Close()
	}
	t.Cleanup(closeBoth)
	exchangeServiceTraffic(t, clientConn, trackedConn, 7, 3)

	batch1 := tracker.ReadTrafficBatch()
	if !tracker.TrafficBatchMode() {
		t.Fatal("batch mode not active")
	}
	var up, down int64
	for _, entry := range batch1.Users {
		if entry.ClientID == uint64(client.Id) {
			up += entry.Up
			down += entry.Down
		}
	}
	if up != 7 || down != 3 {
		t.Fatalf("batch1 = %d/%d, want 7/3", up, down)
	}
	svc := &ClientResourceService{}
	for i := 0; i < 3; i++ {
		rt, _, _ := crpFindPageRuntime(t, svc, client.Id)
		if rt == nil || !rt.Online || rt.Connections != 1 || rt.IPs != 1 {
			t.Fatalf("batch live sample %d %s", i, crpRuntimeFields(rt))
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok || pending.ID != batch1.ID || pending.Instance != batch1.Instance || len(pending.Users) != len(batch1.Users) {
			t.Fatalf("polls disturbed pending batch: ok=%v idMatch=%v instanceMatch=%v usersMatch=%v", ok, pending.ID == batch1.ID, pending.Instance == batch1.Instance, len(pending.Users) == len(batch1.Users))
		}
	}
	if !tracker.AckTrafficBatch(batch1.ID) {
		t.Fatal("ack batch1 failed")
	}
	exchangeServiceTraffic(t, clientConn, trackedConn, 2, 1)
	if rows := *tracker.GetStats(); len(rows) != 0 {
		t.Fatalf("GetStats in batch mode returned rows=%d", len(rows))
	}
	batch2 := tracker.ReadTrafficBatch()
	pendingBefore, ok := tracker.PendingTrafficBatch()
	if !ok || pendingBefore.ID != batch2.ID {
		t.Fatalf("batch2 pending ok=%v idMatch=%v", ok, pendingBefore.ID == batch2.ID)
	}
	var up2, down2 int64
	for _, entry := range batch2.Users {
		if entry.ClientID == uint64(client.Id) {
			up2 += entry.Up
			down2 += entry.Down
		}
	}
	if up2 != 2 || down2 != 1 {
		t.Fatalf("batch2 = %d/%d, want 2/1", up2, down2)
	}

	// A disconnected client in batch mode cannot prove recent activity from a
	// second publication: it must be unknown (runtime:null), never offline.
	closeBoth()
	crpWaitClientSessions(t, tracker, uint64(client.Id), 0)
	rt, _, full := crpFindPageRuntime(t, svc, client.Id)
	if rt != nil {
		t.Fatalf("batch mode disconnected runtime %s, want null unknown", crpRuntimeFields(rt))
	}
	if full.Items[0].Runtime != nil {
		t.Fatalf("batch mode runtime nonNull=%v", full.Items[0].Runtime != nil)
	}
	raw, _ := json.Marshal(full)
	if !strings.Contains(string(raw), `"runtime":null`) {
		t.Fatal("batch unknown runtime JSON missing explicit null")
	}
	pendingAfter, ok := tracker.PendingTrafficBatch()
	if !ok || pendingAfter.ID != batch2.ID || pendingAfter.Instance != batch2.Instance || len(pendingAfter.Users) != len(batch2.Users) {
		t.Fatalf("runtime polls disturbed pending batch2: ok=%v idMatch=%v instanceMatch=%v usersMatch=%v", ok, pendingAfter.ID == pendingBefore.ID, pendingAfter.Instance == pendingBefore.Instance, len(pendingAfter.Users) == len(pendingBefore.Users))
	}
	if !tracker.AckTrafficBatch(batch2.ID) {
		t.Fatal("ack batch2 failed")
	}
}

func TestClientRuntimePageBoundary100And101DualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		clients := make([]*model.Client, 0, 101)
		for i := 0; i < 101; i++ {
			c := &model.Client{Name: fmt.Sprintf("crp-bound-%03d", i), Enable: true, Config: json.RawMessage(`{}`)}
			if err := db.Create(c).Error; err != nil {
				t.Fatal(err)
			}
			clients = append(clients, c)
		}
		server := core.NewCore()
		previousCore := corePtr
		corePtr = server
		t.Cleanup(func() {
			corePtr = previousCore
			_ = server.Stop()
		})
		identities, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal(err)
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal(err)
		}

		rec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		page, ce := (&ClientResourceService{}).ClientPage(ClientPageRequest{Limit: 100})
		db.Logger = previousLogger
		if ce != nil {
			t.Fatalf("boundary page error code=%s", ce.Code)
		}
		if page.Total != 101 || len(page.Items) != 100 || page.NextCursor == "" {
			t.Fatalf("boundary page total=%d items=%d next=%q", page.Total, len(page.Items), page.NextCursor)
		}
		for _, row := range page.Items {
			if row.Runtime == nil || row.Runtime.Online || row.Runtime.Connections != 0 || row.Runtime.IPs != 0 {
				t.Fatalf("boundary row id=%d runtime %s", row.ID, crpRuntimeFields(row.Runtime))
			}
		}
		if rec.count() > 18 {
			t.Fatalf("page used %d SQL queries for 100 rows, expected bounded batch queries", rec.count())
		}

		ids100 := make([]uint, 100)
		for i := range ids100 {
			ids100[i] = clients[i].Id
		}
		rt, ce := (&ClientResourceService{}).ClientRuntimePage(ids100)
		if ce != nil || rt == nil || len(rt.Items) != 100 {
			hasRT := rt != nil
			items := 0
			if rt != nil {
				items = len(rt.Items)
			}
			code := ""
			if ce != nil {
				code = ce.Code
			}
			t.Fatalf("100-id runtime hasRT=%v items=%d code=%s", hasRT, items, code)
		}
		for _, item := range rt.Items {
			if item.Runtime == nil || item.Runtime.Online {
				t.Fatalf("100-id off runtime id=%d %s", item.ID, crpRuntimeFields(item.Runtime))
			}
		}
		ids101 := append(append([]uint(nil), ids100...), clients[100].Id)
		if _, ce := (&ClientResourceService{}).ClientRuntimePage(ids101); ce == nil || ce.Code != "INVALID_IDS" {
			code := ""
			if ce != nil {
				code = ce.Code
			}
			t.Fatalf("101-id runtime error code=%s", code)
		}
	})
}
