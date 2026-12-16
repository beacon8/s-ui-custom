package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

const (
	mixedOldName260 = "mixed-old"
	mixedNewName260 = "mixed-renamed"
)

type mixedTrafficPair260 [2]int64

type mixedPanelFixture260 struct {
	db                                           *gorm.DB
	tracker                                      *core.SessionTracker
	alice, idle, reused                          model.Client
	vlessTag, socksTag, httpTag                  string
	httpBefore, httpAfter, httpReuse, staticHTTP mixedTrafficPair260
}

func prepareMixedPanel260(t *testing.T) mixedPanelFixture260 {
	t.Helper()
	db, vless, vlessPort := setupProductionApplyCore(t, nil)
	config := &ConfigService{}
	addInbound := func(protocol, tag string) (model.Inbound, int) {
		t.Helper()
		port := iv2FreePort(t)
		data, err := json.Marshal(map[string]any{
			"type": protocol, "tag": tag, "enable": true,
			"listen": "127.0.0.1", "listen_port": port, "addrs": []any{}, "out_json": map[string]any{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := config.Save("inbounds", "new", data, "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		var inbound model.Inbound
		if err := db.Where("tag = ?", tag).Take(&inbound).Error; err != nil {
			t.Fatal(err)
		}
		return inbound, port
	}
	socks, socksPort := addInbound("socks", "panel-socks-260")
	http, httpPort := addInbound("http", "panel-http-260")
	create := func(name, uuid, password string) model.Client {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"name": name, "uuid": uuid, "enable": true, "inbounds": []uint{vless.Id, socks.Id, http.Id}, "links": []any{},
			"config": map[string]any{
				"vless": map[string]string{"name": name, "uuid": uuid, "flow": ""},
				"socks": map[string]string{"username": name, "password": password},
				"http":  map[string]string{"username": name, "password": password},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := config.Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		return iv2ClientByName(t, db, name)
	}
	const (
		aliceUUID     = "26000000-1111-4111-8111-000000000001"
		idleUUID      = "26000000-2222-4222-8222-000000000002"
		reuseUUID     = "26000000-3333-4333-8333-000000000003"
		alicePassword = "local-260-a"
		reusePassword = "local-260-c"
	)
	alice := create(mixedOldName260, aliceUUID, alicePassword)
	idle := create("mixed-idle", idleUUID, "local-260-idle")
	if idle.Id == 0 || idle.Id == alice.Id {
		t.Fatal("idle customer must have its own ID")
	}
	// Take initial panel evidence from the real committed startup snapshot.
	if err := config.RestartCore(); err != nil {
		t.Fatal(err)
	}
	box := corePtr.GetInstance()
	tracker := box.SessionTracker()
	target := iv306aStartEcho(t)
	alicePort := iv306aStartClientCore(t, vlessPort, aliceUUID)
	exchange := func(conn *iv306aEchoConn, client model.Client, tag, payload string, expected mixedTrafficPair260) {
		t.Helper()
		up, down := conn.exchange(t, payload)
		session := waitWireCounter(t, tracker, client.Name, up, down)
		if session.ClientID != uint64(client.Id) || session.Inbound != tag || (mixedTrafficPair260{int64(up), int64(down)}) != expected {
			t.Fatalf("wrong routed ownership or payload: session=%+v expected ID=%d inbound=%q bytes=%v", session, client.Id, tag, expected)
		}
		if err := conn.conn.Close(); err != nil {
			t.Fatal(err)
		}
		finalWaitSessions(t, tracker, 0)
		t.Logf("closed before sample: client=%d name=%s inbound=%s up/down=%v", client.Id, client.Name, tag, expected)
	}
	exchange(iv306aOpenSocks(t, alicePort, target), alice, vless.Tag, "aa", mixedTrafficPair260{3, 4})
	exchange(wireClient(t, "socks", socksPort, target, alice.Name, alicePassword), alice, socks.Tag, "socks-old", mixedTrafficPair260{10, 11})

	httpGet := func(port int, user, password, body string) mixedTrafficPair260 {
		t.Helper()
		value := ordinaryProxyHTTP248(t, port, user, password, body, nil)
		finalWaitSessions(t, tracker, 0)
		return mixedTrafficPair260(value)
	}
	before := httpGet(httpPort, alice.Name, alicePassword, "alice-before")

	if err := saveClientEdit(t, alice, func(p map[string]any) { p["name"] = mixedNewName260 }); err != nil {
		t.Fatal(err)
	}
	var renamed model.Client
	if err := db.First(&renamed, alice.Id).Error; err != nil || renamed.Name != mixedNewName260 || renamed.UUID != aliceUUID {
		t.Fatalf("rename must retain A's ID and UUID: %v", err)
	}

	reused := create(mixedOldName260, reuseUUID, reusePassword)
	if reused.Id == 0 || reused.Id == alice.Id || reused.Id == idle.Id || corePtr.GetInstance() != box || corePtr.ClientIdentities()[mixedOldName260] != uint64(reused.Id) {
		t.Fatal("panel edits must allocate a distinct customer ID and keep the sampling tracker")
	}
	exchange(iv306aOpenSocks(t, alicePort, target), renamed, vless.Tag, "vless-a", mixedTrafficPair260{8, 9})
	exchange(wireClient(t, "socks", socksPort, target, renamed.Name, alicePassword), renamed, socks.Tag, "socks-a-new", mixedTrafficPair260{12, 13})
	reusePort := iv306aStartClientCore(t, vlessPort, reuseUUID)
	exchange(iv306aOpenSocks(t, reusePort, target), reused, vless.Tag, "c", mixedTrafficPair260{2, 3})
	exchange(wireClient(t, "socks", socksPort, target, reused.Name, reusePassword), reused, socks.Tag, "sc", mixedTrafficPair260{3, 4})
	after := httpGet(httpPort, renamed.Name, alicePassword, "alice-after")
	reuse := httpGet(httpPort, reused.Name, reusePassword, "reuse-before-cut")
	staticPort := iv2FreePort(t)
	staticOpts := fmt.Sprintf(`{"type":"http","tag":"static-http-260","listen":"127.0.0.1","listen_port":%d,"users":[{"username":%q,"password":"local-260-static"}]}`, staticPort, mixedOldName260)
	if err := corePtr.AddInbound([]byte(staticOpts)); err != nil {
		t.Fatal(err)
	}
	static := httpGet(staticPort, mixedOldName260, "local-260-static", "static-no-owner")
	if tracker.TrafficBatchMode() {
		t.Fatal("expected legacy stats mode")
	}
	t.Logf("independently counted HTTP A old=%v A new=%v C=%v static=%v", before, after, reuse, static)
	return mixedPanelFixture260{db: db, tracker: tracker, alice: alice, idle: idle, reused: reused,
		vlessTag: vless.Tag, socksTag: socks.Tag, httpTag: http.Tag,
		httpBefore: before, httpAfter: after, httpReuse: reuse, staticHTTP: static}
}

func sumMixed260(values ...mixedTrafficPair260) mixedTrafficPair260 {
	var sum mixedTrafficPair260
	for _, value := range values {
		sum[0] += value[0]
		sum[1] += value[1]
	}
	return sum
}

type historyKey260 struct{ resource, tag string }

func (f mixedPanelFixture260) expectedHistory() map[historyKey260]mixedTrafficPair260 {
	http := sumMixed260(f.httpBefore, f.httpAfter, f.httpReuse)
	return map[historyKey260]mixedTrafficPair260{
		{"inbound", f.vlessTag}: {13, 16}, {"inbound", f.socksTag}: {25, 28},
		{"inbound", f.httpTag}: http, {"inbound", "static-http-260"}: f.staticHTTP,
		{"outbound", "direct"}:    sumMixed260(mixedTrafficPair260{38, 44}, http, f.staticHTTP),
		{"user", mixedOldName260}: sumMixed260(mixedTrafficPair260{18, 22}, f.httpBefore, f.httpReuse, f.staticHTTP),
		{"user", mixedNewName260}: sumMixed260(mixedTrafficPair260{20, 22}, f.httpAfter),
	}
}

func TestMixedThreeProtocolSingleDrain260(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	var stable, legacy map[historyKey260]mixedTrafficPair260
	t.Run("stable_drain", func(t *testing.T) {
		f := prepareMixedPanel260(t)
		sample := f.tracker.DrainLegacyStats()
		type owner struct {
			id   uint64
			name string
		}
		want := map[owner]mixedTrafficPair260{
			{uint64(f.alice.Id), mixedOldName260}:  sumMixed260(mixedTrafficPair260{13, 15}, f.httpBefore),
			{uint64(f.alice.Id), mixedNewName260}:  sumMixed260(mixedTrafficPair260{20, 22}, f.httpAfter),
			{uint64(f.reused.Id), mixedOldName260}: sumMixed260(mixedTrafficPair260{5, 7}, f.httpReuse),
		}
		for _, projection := range []struct {
			name  string
			users []core.UserTrafficDelta
		}{
			{"Users", sample.Users}, {"ConfirmedUsers", sample.ConfirmedUsers},
		} {
			got := make(map[owner]mixedTrafficPair260)
			for _, row := range projection.users {
				got[owner{row.ClientID, row.Name}] = mixedTrafficPair260{row.Up, row.Down}
			}
			if len(projection.users) != len(want) || !maps.Equal(got, want) {
				t.Errorf("%s=%v want=%v", projection.name, projection.users, want)
			}
			t.Logf("%s=%v", projection.name, got)
		}
		if len(sample.UnverifiedUsers) != 0 || len(sample.Unmanaged) != 1 ||
			sample.Unmanaged[0].Tag != mixedOldName260 ||
			(mixedTrafficPair260{sample.Unmanaged[0].Up, sample.Unmanaged[0].Down}) != f.staticHTTP || sample.HistoryOverflow {
			t.Fatalf("unexpected remaining sources: unverified=%v unmanaged=%v overflow=%v", sample.UnverifiedUsers, sample.Unmanaged, sample.HistoryOverflow)
		}
		t.Logf("UnverifiedUsers=%v Unmanaged=%v", sample.UnverifiedUsers, sample.Unmanaged)
		stable = assertMixedHistory260(t, sample.Stats, f.expectedHistory())
	})
	t.Run("legacy_projection", func(t *testing.T) {
		f := prepareMixedPanel260(t)
		legacy = assertMixedHistory260(t, *f.tracker.GetStats(), f.expectedHistory())
	})
	if stable == nil || !maps.Equal(stable, legacy) {
		t.Fatalf("stable history=%v independent GetStats history=%v", stable, legacy)
	}
}

func assertMixedHistory260(t *testing.T, rows []model.Stats, want map[historyKey260]mixedTrafficPair260) map[historyKey260]mixedTrafficPair260 {
	t.Helper()
	got := make(map[historyKey260]mixedTrafficPair260)
	for _, row := range rows {
		key := historyKey260{row.Resource, row.Tag}
		value := got[key]
		direction := 1
		if row.Direction {
			direction = 0
		}
		if value[direction] != 0 || row.Traffic <= 0 {
			t.Fatalf("duplicate or nonpositive history row: %+v", row)
		}
		value[direction] = row.Traffic
		got[key] = value
	}
	if !maps.Equal(got, want) {
		t.Fatalf("history=%v want=%v", got, want)
	}
	t.Logf("history=%v", got)
	return got
}
