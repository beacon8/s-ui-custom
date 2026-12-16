package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/sagernet/sing-box/adapter"
	"gorm.io/gorm"
)

const (
	mixedOldName265 = "mixed-old"
	mixedNewName265 = "mixed-renamed"
)

type mixedTrafficPair265 [2]int64

type mixedPanelFixture265 struct {
	db                                           *gorm.DB
	tracker                                      *core.SessionTracker
	alice, idle, reused                          model.Client
	vlessTag, socksTag, httpTag                  string
	httpBefore, httpAfter, httpReuse, staticHTTP mixedTrafficPair265
}

func prepareMixedPanel265(t *testing.T) mixedPanelFixture265 {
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
	socks, socksPort := addInbound("socks", "panel-socks-265")
	http, httpPort := addInbound("http", "panel-http-265")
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
		aliceUUID     = "26500000-1111-4111-8111-000000000001"
		idleUUID      = "26500000-2222-4222-8222-000000000002"
		reuseUUID     = "26500000-3333-4333-8333-000000000003"
		alicePassword = "local-265-a"
		reusePassword = "local-265-c"
	)
	alice := create(mixedOldName265, aliceUUID, alicePassword)
	idle := create("mixed-idle-265", idleUUID, "local-265-idle")
	if idle.Id == 0 || idle.Id == alice.Id {
		t.Fatal("idle customer must have its own ID")
	}
	if err := config.RestartCore(); err != nil {
		t.Fatal(err)
	}
	box := corePtr.GetInstance()
	tracker := box.SessionTracker()
	target := iv306aStartEcho(t)
	alicePort := iv306aStartClientCore(t, vlessPort, aliceUUID)
	exchange := func(conn *iv306aEchoConn, client model.Client, tag, payload string, expected mixedTrafficPair265) {
		t.Helper()
		up, down := conn.exchange(t, payload)
		session := waitWireCounter(t, tracker, client.Name, up, down)
		if session.ClientID != uint64(client.Id) || session.Inbound != tag || (mixedTrafficPair265{int64(up), int64(down)}) != expected {
			t.Fatalf("wrong routed ownership or payload: session=%+v expected ID=%d inbound=%q bytes=%v", session, client.Id, tag, expected)
		}
		if err := conn.conn.Close(); err != nil {
			t.Fatal(err)
		}
		finalWaitSessions(t, tracker, 0)
	}
	exchange(iv306aOpenSocks(t, alicePort, target), alice, vless.Tag, "aa", mixedTrafficPair265{3, 4})
	exchange(wireClient(t, "socks", socksPort, target, alice.Name, alicePassword), alice, socks.Tag, "socks-old", mixedTrafficPair265{10, 11})

	httpGet := func(port int, user, password, body string) mixedTrafficPair265 {
		t.Helper()
		value := ordinaryProxyHTTP248(t, port, user, password, body, nil)
		finalWaitSessions(t, tracker, 0)
		return mixedTrafficPair265(value)
	}
	before := httpGet(httpPort, alice.Name, alicePassword, "alice-before")

	if err := saveClientEdit(t, alice, func(p map[string]any) { p["name"] = mixedNewName265 }); err != nil {
		t.Fatal(err)
	}
	var renamed model.Client
	if err := db.First(&renamed, alice.Id).Error; err != nil || renamed.Name != mixedNewName265 || renamed.UUID != aliceUUID {
		t.Fatalf("rename must retain A's ID and UUID: %v", err)
	}

	reused := create(mixedOldName265, reuseUUID, reusePassword)
	if reused.Id == 0 || reused.Id == alice.Id || reused.Id == idle.Id || corePtr.GetInstance() != box || corePtr.ClientIdentities()[mixedOldName265] != uint64(reused.Id) {
		t.Fatal("panel edits must allocate a distinct customer ID and keep the sampling tracker")
	}
	exchange(iv306aOpenSocks(t, alicePort, target), renamed, vless.Tag, "vless-a", mixedTrafficPair265{8, 9})
	exchange(wireClient(t, "socks", socksPort, target, renamed.Name, alicePassword), renamed, socks.Tag, "socks-a-new", mixedTrafficPair265{12, 13})
	reusePort := iv306aStartClientCore(t, vlessPort, reuseUUID)
	exchange(iv306aOpenSocks(t, reusePort, target), reused, vless.Tag, "c", mixedTrafficPair265{2, 3})
	exchange(wireClient(t, "socks", socksPort, target, reused.Name, reusePassword), reused, socks.Tag, "sc", mixedTrafficPair265{3, 4})
	after := httpGet(httpPort, renamed.Name, alicePassword, "alice-after")
	reuse := httpGet(httpPort, reused.Name, reusePassword, "reuse-before-cut")
	staticPort := iv2FreePort(t)
	staticOpts := fmt.Sprintf(`{"type":"http","tag":"static-http-265","listen":"127.0.0.1","listen_port":%d,"users":[{"username":%q,"password":"local-265-static"}]}`, staticPort, mixedOldName265)
	if err := corePtr.AddInbound([]byte(staticOpts)); err != nil {
		t.Fatal(err)
	}
	static := httpGet(staticPort, mixedOldName265, "local-265-static", "static-no-owner")
	return mixedPanelFixture265{db: db, tracker: tracker, alice: alice, idle: idle, reused: reused,
		vlessTag: vless.Tag, socksTag: socks.Tag, httpTag: http.Tag,
		httpBefore: before, httpAfter: after, httpReuse: reuse, staticHTTP: static}
}

func sumMixed265(values ...mixedTrafficPair265) mixedTrafficPair265 {
	var sum mixedTrafficPair265
	for _, value := range values {
		sum[0] += value[0]
		sum[1] += value[1]
	}
	return sum
}

type historyKey265 struct{ resource, tag string }

func (f mixedPanelFixture265) expectedHistory265() map[historyKey265]mixedTrafficPair265 {
	http := sumMixed265(f.httpBefore, f.httpAfter, f.httpReuse)
	return map[historyKey265]mixedTrafficPair265{
		{"inbound", f.vlessTag}: {13, 16}, {"inbound", f.socksTag}: {25, 28},
		{"inbound", f.httpTag}: http, {"inbound", "static-http-265"}: f.staticHTTP,
		{"outbound", "direct"}:    sumMixed265(mixedTrafficPair265{38, 44}, http, f.staticHTTP),
		{"user", mixedOldName265}: sumMixed265(mixedTrafficPair265{18, 22}, f.httpBefore, f.httpReuse, f.staticHTTP),
		{"user", mixedNewName265}: sumMixed265(mixedTrafficPair265{20, 22}, f.httpAfter),
	}
}

type accountingRows265 struct {
	usage   map[uint]mixedTrafficPair265
	history map[historyKey265]mixedTrafficPair265
	rows    int
}

func readAccountingRows265(t *testing.T, db *gorm.DB) accountingRows265 {
	t.Helper()
	var usage []model.ClientUsage
	if err := db.Find(&usage).Error; err != nil {
		t.Fatal(err)
	}
	var history []model.Stats
	if err := db.Find(&history).Error; err != nil {
		t.Fatal(err)
	}
	observed := accountingRows265{usage: make(map[uint]mixedTrafficPair265), history: make(map[historyKey265]mixedTrafficPair265), rows: len(history)}
	for _, row := range usage {
		observed.usage[row.ClientId] = mixedTrafficPair265{row.TotalUp, row.TotalDown}
	}
	for _, row := range history {
		key := historyKey265{row.Resource, row.Tag}
		counts := observed.history[key]
		if row.Direction {
			counts[0] += row.Traffic
		} else {
			counts[1] += row.Traffic
		}
		observed.history[key] = counts
	}
	return observed
}

func TestMixedThreeProtocolExplicit265(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	for _, scenario := range []struct {
		name     string
		rollback bool
	}{
		{"commit_ack_loss_reopen", false},
		{"rollback_ack_loss_reopen", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				f := prepareMixedPanel265(t)
				if active := f.tracker.Sessions(); len(active) != 0 {
					t.Fatalf("expected all connections closed before sampling: %v", active)
				}
				db := f.db
				acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
				if err != nil {
					t.Fatal(err)
				}
				opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
				sample, err := acc.Sample(f.tracker, db, opts)
				if err != nil || !sample.Persisted || sample.ACKed || spoolEntryCount(t, acc) != 1 {
					t.Fatalf("sample = %+v, err = %v", sample, err)
				}
				pending, ok := f.tracker.PendingTrafficBatch()
				if !ok || pending.ID != sample.BatchID || trafficBatchDigest(pending) != sample.Digest {
					t.Fatalf("pending = %+v sample = %+v", pending, sample)
				}
				unverified, err := unverifiedTrafficUsers(pending)
				if err != nil || len(unverified) != 0 || len(pending.ConfirmedUsers()) != 3 || len(pending.Users) != 3 {
					t.Fatalf("unexpected source evidence: confirmed=%v users=%v unverified=%v err=%v", pending.ConfirmedUsers(), pending.Users, unverified, err)
				}
				wantAlice := sumMixed265(mixedTrafficPair265{33, 37}, f.httpBefore, f.httpAfter)
				wantReused := sumMixed265(mixedTrafficPair265{5, 7}, f.httpReuse)
				if wantAlice != (mixedTrafficPair265{229, 176}) || wantReused != (mixedTrafficPair265{103, 81}) {
					t.Fatalf("fixture totals drifted: A=%v C=%v", wantAlice, wantReused)
				}
				if f.staticHTTP != (mixedTrafficPair265{98, 73}) {
					t.Fatalf("static fixture drifted: %v", f.staticHTTP)
				}
				// Explicit 261 settlement writes confirmed stable-ID traffic to
				// the client resource; only name-only static traffic stays in
				// the ordinary user-name history.
				http := sumMixed265(f.httpBefore, f.httpAfter, f.httpReuse)
				want := map[historyKey265]mixedTrafficPair265{
					{"inbound", f.vlessTag}: {13, 16}, {"inbound", f.socksTag}: {25, 28},
					{"inbound", f.httpTag}: http, {"inbound", "static-http-265"}: f.staticHTTP,
					{"outbound", "direct"}:                          sumMixed265(mixedTrafficPair265{38, 44}, http, f.staticHTTP),
					{"user", mixedOldName265}:                       f.staticHTTP,
					{"client", statsClientTag(uint64(f.alice.Id))}:  wantAlice,
					{"client", statsClientTag(uint64(f.reused.Id))}: wantReused,
				}
				entryPath := acc.spool.entryPath(sample.Instance, sample.BatchID)
				raw, err := os.ReadFile(entryPath)
				if err != nil {
					t.Fatal(err)
				}
				readCheckpoint := func() database.TrafficCheckpointState {
					t.Helper()
					cp, err := database.LoadTrafficCheckpoint(db, sample.Instance, false)
					if err != nil {
						t.Fatal(err)
					}
					return cp
				}
				if scenario.rollback {
					beforeCP := readCheckpoint()
					injected := errors.New("265 forced pre-commit rollback")
					original := trafficAccountingBeforeCommitHook
					t.Cleanup(func() { trafficAccountingBeforeCommitHook = original })
					trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error { return injected }
					settled, err := acc.Settle(f.tracker, db)
					trafficAccountingBeforeCommitHook = original
					if !errors.Is(err, injected) || len(settled) != 0 || spoolEntryCount(t, acc) != 1 {
						t.Fatalf("rollback settled=%+v err=%v", settled, err)
					}
					rolled := readAccountingRows265(t, db)
					if rolled.rows != 0 {
						t.Fatalf("rollback left history: %v", rolled.history)
					}
					for id, usage := range rolled.usage {
						if usage != (mixedTrafficPair265{}) {
							t.Fatalf("rollback left client %d usage %v", id, usage)
						}
					}
					if readCheckpoint() != beforeCP {
						t.Fatal("rollback advanced checkpoint")
					}
					again, ok := f.tracker.PendingTrafficBatch()
					if !ok || again.ID != sample.BatchID || trafficBatchDigest(again) != sample.Digest {
						t.Fatalf("rollback changed pending: %+v", again)
					}
					if repeat, err := acc.Sample(f.tracker, db, opts); err != nil || !repeat.ReusedExisting || repeat.BatchID != sample.BatchID || repeat.Digest != sample.Digest {
						t.Fatalf("resample = %+v err=%v", repeat, err)
					}
					if againRaw, err := os.ReadFile(entryPath); err != nil || !bytes.Equal(raw, againRaw) {
						t.Fatalf("resample rewrote spool: %v", err)
					}
				}
				ackLost := errors.New("265 lost ACK after commit")
				originalACK := trafficAccountingBeforeACKHook
				t.Cleanup(func() { trafficAccountingBeforeACKHook = originalACK })
				trafficAccountingBeforeACKHook = func(*trafficSpoolEntry) error { return ackLost }
				settled, err := acc.Settle(f.tracker, db)
				trafficAccountingBeforeACKHook = originalACK
				if !errors.Is(err, ackLost) || len(settled) != 0 || spoolEntryCount(t, acc) != 0 {
					t.Fatalf("ACK loss settled=%+v err=%v spool=%d", settled, err, spoolEntryCount(t, acc))
				}
				if again, ok := f.tracker.PendingTrafficBatch(); !ok || trafficBatchDigest(again) != sample.Digest {
					t.Fatalf("ACK loss did not retain pending: %+v", again)
				}
				observed := readAccountingRows265(t, db)
				if observed.rows != len(want)*2 {
					t.Fatalf("history rows=%d want=%d history=%v", observed.rows, len(want)*2, observed.history)
				}
				a, b, c := observed.usage[f.alice.Id], observed.usage[f.idle.Id], observed.usage[f.reused.Id]
				if a != wantAlice || b != (mixedTrafficPair265{}) || c != wantReused {
					t.Fatalf("committed usage A=%v B=%v C=%v want A=%v B=[0 0] C=%v", a, b, c, wantAlice, wantReused)
				}
				if !maps.Equal(observed.history, want) {
					t.Fatalf("history=%v want=%v", observed.history, want)
				}
				if up, down := statsRetentionSum(t, db, "user", mixedOldName265); up != 98 || down != 73 {
					t.Fatalf("static-only name history = %d/%d", up, down)
				}
				if up, down := statsRetentionSum(t, db, "user", mixedNewName265); up != 0 || down != 0 {
					t.Fatalf("confirmed new-name leaked into ordinary user history = %d/%d", up, down)
				}
				if up, down := statsRetentionSum(t, db, "outbound", "direct"); up != 430 || down != 330 {
					t.Fatalf("direct history = %d/%d", up, down)
				}
				if count := statsRetentionCount(t, db, "traffic_unverified") + statsRetentionCount(t, db, "traffic_anonymous"); count != 0 {
					t.Fatalf("unexpected audit rows = %d", count)
				}
				reopened, err := NewTrafficAccounting(acc.spool.dir)
				if err != nil {
					t.Fatal(err)
				}
				recovered, err := reopened.Sample(f.tracker, db, opts)
				if err != nil || !recovered.ACKed || !recovered.AlreadyCommitted || recovered.Digest != sample.Digest {
					t.Fatalf("reopen sample = %+v err=%v", recovered, err)
				}
				if replay, err := reopened.Settle(f.tracker, db); err != nil || len(replay) != 0 {
					t.Fatalf("reopen replay = %+v err=%v", replay, err)
				}
				for round := 1; round <= 2; round++ {
					empty, err := reopened.Sample(f.tracker, db, opts)
					if err != nil || empty.BatchID != sample.BatchID+uint64(round) {
						t.Fatalf("empty sample %d = %+v err=%v", round, empty, err)
					}
					result, err := reopened.Settle(f.tracker, db)
					if err != nil || len(result) != 1 || !result[0].ACKed || result[0].HistoryRows != 0 || result[0].Usage.InputEntries != 0 {
						t.Fatalf("empty settle %d = %+v err=%v", round, result, err)
					}
				}
				quiet := readAccountingRows265(t, db)
				if quiet.rows != observed.rows || !maps.Equal(quiet.usage, observed.usage) || !maps.Equal(quiet.history, observed.history) {
					t.Fatalf("empty rounds changed state: before=%+v after=%+v", observed, quiet)
				}
				t.Logf("%s %s A=%v B=%v C=%v static=%v rows=%d empty-round stable", db.Dialector.Name(), scenario.name, a, b, c, f.staticHTTP, observed.rows)
			})
		})
	}
}

func TestSameNameExplicitAuditAndReclaim265(t *testing.T) {
	for _, history := range []bool{false, true} {
		name := "history_disabled"
		if history {
			name = "history_enabled"
		}
		t.Run(name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := setupTrafficAccountingDB(t)
				c := model.Client{Name: "same-source-265", Enable: true}
				if err := db.Create(&c).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
					t.Fatal(err)
				}
				tracker := core.NewSessionTracker()
				seedSameNamedSource256(t, tracker, c.Name, uint64(c.Id))
				acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
				if err != nil {
					t.Fatal(err)
				}
				sample, err := acc.Sample(tracker, db, TrafficAccountingSampleOptions{EnableTraffic: history, BucketSeconds: 60})
				if err != nil {
					t.Fatal(err)
				}
				settled, err := acc.Settle(tracker, db)
				if err != nil || len(settled) != 1 || !settled[0].ACKed {
					t.Fatalf("settle = %+v err=%v", settled, err)
				}
				requireUsage(t, db, c.Id, 7, 10, "265 same-name")
				tag := fmt.Sprintf("%s/%d/%d:%q", sample.Instance, sample.BatchID, c.Id, c.Name)
				if up, down := statsRetentionSum(t, db, "traffic_unverified", tag); up != 28 || down != 32 {
					t.Fatalf("unverified audit = %d/%d", up, down)
				}
				if history {
					if up, down := statsRetentionSum(t, db, "client", statsClientTag(uint64(c.Id))); up != 7 || down != 10 {
						t.Fatalf("client history = %d/%d", up, down)
					}
					if up, down := statsRetentionSum(t, db, "user", c.Name); up != 23 || down != 29 {
						t.Fatalf("name history = %d/%d", up, down)
					}
				} else {
					if count := statsRetentionCount(t, db, "client") + statsRetentionCount(t, db, "user"); count != 0 {
						t.Fatalf("history disabled wrote client/user rows = %d", count)
					}
					if up, down := statsRetentionSum(t, db, "user", c.Name); up != 0 || down != 0 {
						t.Fatalf("history disabled wrote named no-ID row = %d/%d", up, down)
					}
					if count := statsRetentionCount(t, db, "traffic_unverified"); count != 2 {
						t.Fatalf("history disabled unverified rows = %d", count)
					}
				}
				// No-ID named traffic must not be merged into client usage or
				// duplicated across audit and ordinary history resources.
				if count := statsRetentionCount(t, db, "traffic_unverified"); count != 2 {
					t.Fatalf("unverified rows = %d", count)
				}
				requireUsage(t, db, c.Id, 7, 10, "265 unverified separation")
				// Confirmed source reclaim: after the explicit ACK and GC, a
				// legacy drain stays empty and new no-ID traffic adds only its
				// own delta without replaying the already-settled 23/29.
				if drained := tracker.DrainLegacyStats(); len(drained.Users)+len(drained.Unmanaged)+len(drained.UnmanagedSources)+len(drained.Stats) != 0 {
					t.Fatalf("legacy drain after explicit settlement repeated data: %+v", drained)
				}
				late := tracker.RoutedConnection(context.Background(), &capacityMemConn{readRemaining: 1}, adapter.InboundContext{
					User: c.Name, Inbound: "late-no-id-265", RouteOutbound: "direct",
				}, nil, nil)
				if _, err := io.ReadFull(late, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
				if n, err := late.Write(make([]byte, 2)); err != nil || n != 2 {
					t.Fatalf("late write = %d err=%v", n, err)
				}
				if err := late.Close(); err != nil {
					t.Fatal(err)
				}
				lateSample, err := acc.Sample(tracker, db, TrafficAccountingSampleOptions{EnableTraffic: history, BucketSeconds: 60})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := acc.Settle(tracker, db); err != nil {
					t.Fatal(err)
				}
				requireUsage(t, db, c.Id, 7, 10, "265 reclaim")
				if history {
					if up, down := statsRetentionSum(t, db, "user", c.Name); up != 24 || down != 31 {
						t.Fatalf("history after reclaim delta = %d/%d", up, down)
					}
				}
				_ = lateSample
				if history {
					if count := statsRetentionCount(t, db, "traffic_anonymous"); count != 0 {
						t.Fatalf("named no-ID traffic leaked to anonymous audit: %d", count)
					}
				}
				t.Logf("%s history=%t client=7/10 audit=28/32 noID-name=23/29 plus late=1/2 rows client=%d user=%d unverified=%d",
					db.Dialector.Name(), history, statsRetentionCount(t, db, "client"), statsRetentionCount(t, db, "user"), statsRetentionCount(t, db, "traffic_unverified"))
			})
		})
	}
}
