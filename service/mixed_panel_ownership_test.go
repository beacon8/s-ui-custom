package service

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func TestMixedPanelRenameReuseSingleDrain239(t *testing.T) {
	type pair [2]int64
	type historyKey struct{ resource, tag string }
	type ownerKey struct {
		id   uint64
		name string
	}
	var stableHistory, legacyHistory map[historyKey]pair
	for _, stable := range []bool{true, false} {
		mode := "legacy_projection"
		if stable {
			mode = "stable_drain"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			db, vless, vlessPort := setupProductionApplyCore(t, nil)
			config := &ConfigService{}
			socksPort := iv2FreePort(t)
			inbound, err := json.Marshal(map[string]any{
				"type": "socks", "tag": "panel-socks-239", "enable": true,
				"listen": "127.0.0.1", "listen_port": socksPort, "addrs": []any{}, "out_json": map[string]any{},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := config.Save("inbounds", "new", inbound, "", "admin", "panel.example"); err != nil {
				t.Fatal(err)
			}
			var socks model.Inbound
			if err := db.Where("tag = ?", "panel-socks-239").Take(&socks).Error; err != nil {
				t.Fatal(err)
			}
			create := func(name, uuid, password string) model.Client {
				t.Helper()
				data, err := json.Marshal(map[string]any{
					"name": name, "uuid": uuid, "enable": true, "inbounds": []uint{vless.Id, socks.Id}, "links": []any{},
					"config": map[string]any{
						"vless": map[string]string{"name": name, "uuid": uuid, "flow": ""},
						"socks": map[string]string{"username": name, "password": password},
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
				oldName       = "mixed-old"
				newName       = "mixed-renamed"
				aliceUUID     = "23900000-1111-4111-8111-000000000001"
				idleUUID      = "23900000-2222-4222-8222-000000000002"
				reuseUUID     = "23900000-3333-4333-8333-000000000003"
				alicePassword = "local-239-a"
				reusePassword = "local-239-c"
			)
			alice := create(oldName, aliceUUID, alicePassword)
			idle := create("mixed-idle", idleUUID, "local-239-idle")
			if idle.Id == 0 || idle.Id == alice.Id {
				t.Fatal("idle customer must have its own ID")
			}
			box := corePtr.GetInstance()
			tracker := box.SessionTracker()
			target := iv306aStartEcho(t)
			alicePort := iv306aStartClientCore(t, vlessPort, aliceUUID)
			exchange := func(conn *iv306aEchoConn, client model.Client, tag, payload string, expected pair) {
				t.Helper()
				up, down := conn.exchange(t, payload)
				session := waitWireCounter(t, tracker, client.Name, up, down)
				if session.ClientID != uint64(client.Id) || session.Inbound != tag || (pair{int64(up), int64(down)}) != expected {
					t.Fatalf("wrong routed ownership or payload: session=%+v expected ID=%d inbound=%q bytes=%v", session, client.Id, tag, expected)
				}
				if err := conn.conn.Close(); err != nil {
					t.Fatal(err)
				}
				finalWaitSessions(t, tracker, 0)
				t.Logf("closed before sample: client=%d name=%s inbound=%s up/down=%v", client.Id, client.Name, tag, expected)
			}
			exchange(iv306aOpenSocks(t, alicePort, target), alice, vless.Tag, "aa", pair{3, 4})
			exchange(wireClient(t, "socks", socksPort, target, alice.Name, alicePassword), alice, socks.Tag, "socks-old", pair{10, 11})

			if err := saveClientEdit(t, alice, func(p map[string]any) { p["name"] = newName }); err != nil {
				t.Fatal(err)
			}
			var renamed model.Client
			if err := db.First(&renamed, alice.Id).Error; err != nil || renamed.Name != newName || renamed.UUID != aliceUUID {
				t.Fatalf("rename must retain A's ID and UUID: %v", err)
			}
			reused := create(oldName, reuseUUID, reusePassword)
			if reused.Id == 0 || reused.Id == renamed.Id || reused.Id == idle.Id || corePtr.GetInstance() != box {
				t.Fatal("panel edits must allocate a distinct customer ID and keep the sampling tracker")
			}
			exchange(iv306aOpenSocks(t, alicePort, target), renamed, vless.Tag, "vless-a", pair{8, 9})
			exchange(wireClient(t, "socks", socksPort, target, renamed.Name, alicePassword), renamed, socks.Tag, "socks-a-new", pair{12, 13})
			reusePort := iv306aStartClientCore(t, vlessPort, reuseUUID)
			exchange(iv306aOpenSocks(t, reusePort, target), reused, vless.Tag, "c", pair{2, 3})
			exchange(wireClient(t, "socks", socksPort, target, reused.Name, reusePassword), reused, socks.Tag, "sc", pair{3, 4})

			// The former name already resolves to C; every connection is gone
			// and no caller has yet consumed this window.
			if sessions := tracker.Sessions(); len(sessions) != 0 || tracker.TrafficBatchMode() || corePtr.ClientIdentities()[oldName] != uint64(reused.Id) {
				t.Fatalf("unexpected pre-sampling state: sessions=%v", sessions)
			}
			var stats []model.Stats
			if stable {
				sample := tracker.DrainLegacyStats()
				want := map[ownerKey]pair{
					{uint64(alice.Id), oldName}: {13, 15}, {uint64(alice.Id), newName}: {20, 22},
					{uint64(reused.Id), oldName}: {5, 7},
				}
				got := make(map[ownerKey]pair)
				for _, delta := range sample.Users {
					key := ownerKey{delta.ClientID, delta.Name}
					if _, exists := got[key]; exists {
						t.Fatalf("duplicate fragment: %+v", delta)
					}
					got[key] = pair{delta.Up, delta.Down}
				}
				if !maps.Equal(got, want) || len(sample.Unmanaged) != 0 || sample.HistoryOverflow {
					t.Fatalf("wrong stable sample: users=%v unmanaged=%v overflow=%v", got, sample.Unmanaged, sample.HistoryOverflow)
				}
				t.Logf("single drain, zero live sessions: users=%v unmanaged=%v, idle ID=%d absent", got, sample.Unmanaged, idle.Id)
				stats = sample.Stats
			} else {
				stats = *tracker.GetStats()
			}
			want := map[historyKey]pair{
				{"inbound", vless.Tag}: {13, 16}, {"inbound", socks.Tag}: {25, 28},
				{"outbound", "direct"}: {38, 44}, {"user", oldName}: {18, 22}, {"user", newName}: {20, 22},
			}
			projected := make(map[historyKey]pair)
			for _, row := range stats {
				key := historyKey{row.Resource, row.Tag}
				counts := projected[key]
				direction := 1
				if row.Direction {
					direction = 0
				}
				if counts[direction] != 0 || row.Traffic <= 0 {
					t.Fatalf("duplicate or nonpositive history projection: %+v", row)
				}
				counts[direction] = row.Traffic
				projected[key] = counts
			}
			if !maps.Equal(projected, want) {
				t.Fatalf("projection bytes=%v want=%v", projected, want)
			}
			t.Logf("single %s projection=%v", mode, projected)
			if stable {
				stableHistory = projected
			} else {
				legacyHistory = projected
			}
		})
	}
	if stableHistory == nil || !maps.Equal(stableHistory, legacyHistory) {
		t.Fatalf("sample projection=%v differs from independent GetStats control=%v", stableHistory, legacyHistory)
	}
}
