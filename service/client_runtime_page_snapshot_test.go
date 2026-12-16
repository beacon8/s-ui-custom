package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
)

func TestClientRuntimePageSnapshotFilterSortPaginationAndFreezeDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		previousNow := clientResourceNow
		now := time.Unix(1_700_000_000, 0)
		clientResourceNow = func() time.Time { return now }
		t.Cleanup(func() {
			clientResourceNow = previousNow
			InvalidateClientSelections()
		})
		InvalidateClientSelections()
		db := clientPageSetup(t)
		var clients []*model.Client
		for i, name := range []string{"crp-rt-alice", "crp-rt-bob", "crp-rt-carol", "crp-rt-dave"} {
			c := &model.Client{Name: name, Enable: i%2 == 0, Group: "rt", Config: json.RawMessage(`{}`)}
			if err := db.Create(c).Error; err != nil {
				t.Fatal("create runtime fixture failed")
			}
			clients = append(clients, c)
		}
		alice, bob, carol, dave := clients[0], clients[1], clients[2], clients[3]
		operator2 := &model.User{Username: "crp-rt-ops2", Password: "x"}
		if err := db.Create(operator2).Error; err != nil {
			t.Fatal("create second operator failed")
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
			t.Fatal("load identity snapshot failed")
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("start minimal core failed")
		}
		tracker := server.GetInstance().SessionTracker()
		var pairs []crpClientSessionPair
		t.Cleanup(func() {
			for i := range pairs {
				pairs[i].close()
			}
		})
		open := func(targetID uint64, name, addr string, p *identity.Principal) crpClientSessionPair {
			pair := crpClientSessionOpen(tracker, targetID, name, addr, p, "")
			pairs = append(pairs, pair)
			return pair
		}
		pAlice := identity.Principal{ClientID: uint64(alice.Id), Name: alice.Name}
		pBob := identity.Principal{ClientID: uint64(bob.Id), Name: bob.Name}
		pDave := identity.Principal{ClientID: uint64(dave.Id), Name: dave.Name}
		_ = carol
		a1 := open(uint64(alice.Id), alice.Name, "192.0.2.10:50000", &pAlice)
		open(uint64(alice.Id), alice.Name, "192.0.2.11:50000", &pAlice)
		b1 := open(uint64(bob.Id), bob.Name, "192.0.2.20:50000", &pBob)
		d1 := open(uint64(dave.Id), dave.Name, "192.0.2.30:50000", &pDave)
		_ = tracker.GetStats() // establish first normal boundary (rates unknown)
		exchangeServiceTraffic(t, a1.client, a1.tracked, 100, 0)
		exchangeServiceTraffic(t, b1.client, b1.tracked, 20, 0)
		exchangeServiceTraffic(t, d1.client, d1.tracked, 5, 0)
		_ = tracker.GetStats() // complete period with rates for all three
		svc := &ClientResourceService{}

		first, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, Actor: "admin"})
		if ce != nil || first == nil {
			t.Fatalf("runtime online connections page failed: %+v", ce)
		}
		if first.RuntimeSnapshot == "" || first.Total != 3 || len(first.Items) != 2 || first.SampledAt != now.UnixMilli() {
			t.Fatalf("runtime page header snapshotSet=%v total=%d items=%d sampledMatch=%v", first.RuntimeSnapshot != "", first.Total, len(first.Items), first.SampledAt == now.UnixMilli())
		}
		if first.Items[0].ID != alice.Id || first.Items[1].ID != bob.Id {
			t.Fatalf("connections sort order wrong ids=%d,%d", first.Items[0].ID, first.Items[1].ID)
		}
		if first.Items[0].Runtime == nil || first.Items[0].Runtime.Online != true || first.Items[0].Runtime.Connections != 2 || first.Items[0].Runtime.IPs != 2 {
			t.Fatalf("alice runtime row wrong: %+v", first.Items[0].Runtime)
		}
		if first.Items[1].Runtime == nil || first.Items[1].Runtime.Connections != 1 || first.Items[1].Runtime.IPs != 1 {
			t.Fatalf("bob runtime row wrong: %+v", first.Items[1].Runtime)
		}
		token := first.RuntimeSnapshot
		if len(token) < 1 || strings.ContainsAny(token, "+/=") {
			t.Fatal("runtime snapshot token not URL-safe")
		}
		second, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 2, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: token, Actor: "admin"})
		if ce != nil || second == nil || second.Total != 3 || len(second.Items) != 1 || second.Items[0].ID != dave.Id || second.NextCursor != "" || second.SampledAt != first.SampledAt || second.RuntimeSnapshot != token {
			t.Fatalf("runtime page2 mismatch total=%d items=%d nextEmpty=%v sameToken=%v", func() int64 {
				if second == nil {
					return -1
				}
				return second.Total
			}(), func() int {
				if second == nil {
					return -1
				}
				return len(second.Items)
			}(), second != nil && second.NextCursor == "", second != nil && second.RuntimeSnapshot == token)
		}
		// Newly logged-in carol and an extra alice connection must not change the frozen snapshot.
		carolPair := open(uint64(carol.Id), carol.Name, "192.0.2.40:50000", &identity.Principal{ClientID: uint64(carol.Id), Name: carol.Name})
		_ = carolPair
		open(uint64(alice.Id), alice.Name, "192.0.2.12:50000", &pAlice)
		frozen, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: token, Actor: "admin"})
		if ce != nil || frozen == nil || frozen.Total != 3 || len(frozen.Items) != 2 || frozen.Items[0].ID != alice.Id || frozen.Items[0].Runtime == nil || frozen.Items[0].Runtime.Connections != 2 {
			t.Fatal("frozen runtime snapshot changed membership/order/runtime after new login")
		}
		fresh, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, Actor: "admin"})
		if ce != nil || fresh == nil || fresh.Total != 4 || fresh.RuntimeSnapshot == token || len(fresh.Items) != 4 || fresh.Items[0].ID != alice.Id || fresh.Items[0].Runtime == nil || fresh.Items[0].Runtime.Connections != 3 {
			t.Fatal("fresh runtime snapshot did not include new login/connections")
		}
		// Snapshot stale on changed query, page size, malformed/expired/cross-operator/restore.
		for _, req := range []ClientPageRequest{
			{Limit: 2, Page: 1, Sort: "ips", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: token, Actor: "admin"},
			{Limit: 1, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: token, Actor: "admin"},
			{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "all"}, RuntimeSnapshot: token, Actor: "admin"},
			{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: "not-a-token", Actor: "admin"},
			{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: token, Actor: "crp-rt-ops2"},
		} {
			if _, ce := svc.ClientPage(req); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
				t.Fatalf("expected stale runtime snapshot for sort=%s limit=%d filter=%s actor=%s code=%v", req.Sort, req.Limit, req.Filter.State, req.Actor, ce)
			}
		}
		now = now.Add(clientRuntimeSnapshotTTL*time.Second + time.Second)
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: token, Actor: "admin"}); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
			t.Fatal("expired runtime snapshot accepted")
		}
		now = now.Add(-clientRuntimeSnapshotTTL*time.Second - time.Second)
		// Sort online asc/desc, ips desc, speed desc, and online filter with static name sort.
		onlineSnap, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 1, Sort: "online", Order: "desc", Actor: "admin"})
		if ce != nil || onlineSnap == nil || onlineSnap.Total != 4 || len(onlineSnap.Items) != 4 || onlineSnap.RuntimeSnapshot == "" {
			t.Fatal("online runtime sort snapshot invalid")
		}
		if onlineSnap.Items[0].ID != alice.Id || onlineSnap.Items[1].ID != bob.Id || onlineSnap.Items[2].ID != carol.Id || onlineSnap.Items[3].ID != dave.Id {
			t.Fatal("online desc sort/stable ID tie order wrong")
		}
		// carol is online with 1 connection; bob/dave tie 1 connection => ID asc; online sort should put online first then offline carol? carol is online so all four online; IDs align connections? Wait online sort tie is ID asc: alice(1),bob(2),carol(3),dave(4) with all online true => ID order. But carol has 1 connection too; check ID order only.
		onlineAsc, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 1, Sort: "connections", Order: "asc", Filter: ClientPageFilter{State: "online"}, Actor: "admin"})
		if ce != nil || onlineAsc == nil || onlineAsc.Total != 4 || onlineAsc.Items[0].ID != carol.Id && onlineAsc.Items[0].ID != bob.Id && onlineAsc.Items[0].ID != dave.Id {
			t.Fatal("connections asc sort invalid")
		}
		speedSnap, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 1, Sort: "speed", Order: "desc", Actor: "admin"})
		if ce != nil || speedSnap == nil || speedSnap.Total != 4 || len(speedSnap.Items) != 4 || speedSnap.Items[0].ID != alice.Id || speedSnap.Items[1].ID != bob.Id || speedSnap.Items[2].ID != dave.Id {
			t.Fatal("speed desc runtime sort order wrong")
		}
		// ips sort: alice 2/3? alice now 3 sessions 3 IPs; bob/dave/carol 1 IP? carol 1; desc alice first; tie ID asc.
		ipsSnap, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 1, Sort: "ips", Order: "desc", Actor: "admin"})
		if ce != nil || ipsSnap == nil || ipsSnap.Items[0].ID != alice.Id || ipsSnap.Items[1].ID != bob.Id {
			t.Fatal("ips desc runtime sort order wrong")
		}
		staticOnline, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 1, Sort: "name", Order: "asc", Filter: ClientPageFilter{State: "online"}, Actor: "admin"})
		if ce != nil || staticOnline == nil || staticOnline.Total != 4 || staticOnline.Items[0].Name != "crp-rt-alice" || len(staticOnline.Items) != 4 || staticOnline.RuntimeSnapshot == "" {
			t.Fatal("online filter with static sort wrong")
		}
		// Static query remains exact and carries no runtimeSnapshot.
		static, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 1, Sort: "id", Order: "asc", Actor: "admin"})
		if ce != nil || static == nil || static.Total != 4 || static.RuntimeSnapshot != "" {
			t.Fatal("static query changed")
		}
		// Restore invalidation makes an old snapshot stale.
		InvalidateClientSelections()
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: fresh.RuntimeSnapshot, Actor: "admin"}); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
			t.Fatal("snapshot survived restore invalidation")
		}
		// Runtime selection freezes the same IDs and rejects stale/other filters/operators.
		snapForSel, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, Actor: "admin"})
		if ce != nil || snapForSel == nil || snapForSel.RuntimeSnapshot == "" || snapForSel.Total != 4 {
			t.Fatal("selection snapshot fixture invalid")
		}
		body := []byte(fmt.Sprintf(`{"filter":{"state":"online"},"runtimeSnapshot":%q}`, snapForSel.RuntimeSnapshot))
		sel, ce := svc.CreateClientSelection(body, "admin")
		if ce != nil || sel == nil || sel.Count != 4 || sel.SelectionID == "" || sel.ExpiresAt <= 0 {
			t.Fatal("runtime selection freeze failed")
		}
		if _, ce := svc.CreateClientSelection([]byte(fmt.Sprintf(`{"filter":{"state":"all"},"runtimeSnapshot":%q}`, snapForSel.RuntimeSnapshot)), "admin"); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
			t.Fatal("runtime selection cross-filter accepted")
		}
		if _, ce := svc.CreateClientSelection(body, "crp-rt-ops2"); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
			t.Fatal("runtime selection cross-operator accepted")
		}
		InvalidateClientSelections()
		if _, ce := svc.CreateClientSelection(body, "admin"); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
			t.Fatal("runtime selection after invalidation accepted")
		}
		// Identity change invalidates old snapshot; stopped core is unavailable not all offline.
		snapForIdentity, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, Actor: "admin"})
		if ce != nil || snapForIdentity == nil || snapForIdentity.RuntimeSnapshot == "" {
			t.Fatal("identity snapshot fixture invalid")
		}
		server.SetClientIdentities(map[string]uint64{alice.Name: uint64(alice.Id)})
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, RuntimeSnapshot: snapForIdentity.RuntimeSnapshot, Actor: "admin"}); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
			t.Fatal("old snapshot accepted after identity change")
		}
		if err := server.Stop(); err != nil {
			t.Fatal("stop core failed")
		}
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 1, Sort: "connections", Order: "desc", Filter: ClientPageFilter{State: "online"}, Actor: "admin"}); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core runtime query not DEPENDENCY_UNAVAILABLE")
		}
		if _, ce := svc.CreateClientSelection([]byte(`{"filter":{"state":"online"}}`), "admin"); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core online selection not DEPENDENCY_UNAVAILABLE")
		}
	})
}

func TestClientRuntimeSnapshotCapacityEvictsOldestSameActorRangeBounded(t *testing.T) {
	previousNow := clientResourceNow
	nowTime := time.Unix(1_700_100_000, 0)
	clientResourceNow = func() time.Time { return nowTime }
	oldPer, oldAll, oldIDs := clientRuntimeSnapshotMaxPer, clientRuntimeSnapshotMaxAll, clientRuntimeSnapshotMaxIDs
	clientRuntimeSnapshotMaxPer = 2
	clientRuntimeSnapshotMaxAll = 3
	clientRuntimeSnapshotMaxIDs = 4
	t.Cleanup(func() {
		clientRuntimeSnapshotMaxPer, clientRuntimeSnapshotMaxAll, clientRuntimeSnapshotMaxIDs = oldPer, oldAll, oldIDs
		clientResourceNow = previousNow
		InvalidateClientSelections()
	})
	InvalidateClientSelections()
	now := nowTime.Unix()
	gen := clientSelections.currentGeneration()
	makeSnap := func(actor uint, entries int, createdAt int64) *clientRuntimeSnapshot {
		list := make([]clientRuntimeSnapshotEntry, entries)
		for i := range list {
			list[i] = clientRuntimeSnapshotEntry{ID: actor*100 + uint(i+1), Runtime: &ClientRuntime{Online: true}}
		}
		return &clientRuntimeSnapshot{
			actorID: actor, generation: gen, entries: list, total: entries,
			createdAt: createdAt, expiresAt: createdAt + clientRuntimeSnapshotTTL,
		}
	}
	put := func(actor uint, entries int, createdAt int64) string {
		t.Helper()
		token, ce := clientRuntimeSnapshots.put(makeSnap(actor, entries, createdAt), createdAt)
		if ce != nil {
			t.Fatalf("unexpected snapshot put failure code=%s", ce.Code)
		}
		return token
	}
	// Independent frozen selection must survive runtime snapshot eviction.
	sel, ce := clientSelections.createFrozen(1, ClientPageFilter{State: "online"}, []uint{7, 8}, 0, gen)
	if ce != nil || sel == nil {
		t.Fatal("frozen selection setup failed")
	}
	a1 := put(1, 1, now)
	a2 := put(1, 1, now+1)
	o1 := put(2, 1, now+2)
	if clientRuntimeSnapshots.totalEntries != 3 {
		t.Fatal("runtime snapshot entry accounting mismatch")
	}
	// The next snapshot from actor 1 recycles actor 1's oldest snapshot, never actor 2's.
	a3 := put(1, 1, now+3)
	if _, ce := clientRuntimeSnapshots.lookup(1, a1, now+3); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
		t.Fatal("evicted oldest same-actor snapshot was not stale")
	}
	held, ce := clientRuntimeSnapshots.lookup(1, a2, now+3)
	if ce != nil || held == nil || len(held.entries) != 1 || held.entries[0].ID != 101 || held.entries[0].Runtime == nil || !held.entries[0].Runtime.Online {
		held = nil
		t.Fatal("retained snapshot reference invalid before eviction")
	}
	if _, ce := clientRuntimeSnapshots.lookup(1, a3, now+3); ce != nil {
		t.Fatal("newest same-actor snapshot unavailable")
	}
	if _, ce := clientRuntimeSnapshots.lookup(2, o1, now+3); ce != nil {
		t.Fatal("other actor's snapshot was evicted")
	}
	// Evict a2 (now oldest for actor 1); an already-obtained pointer stays immutable and readable.
	a4 := put(1, 1, now+4)
	if _, ce := clientRuntimeSnapshots.lookup(1, a3, now+4); ce != nil {
		t.Fatal("a3 unexpectedly evicted")
	}
	if held == nil || len(held.entries) != 1 || held.entries[0].ID != 101 || held.entries[0].Runtime == nil || !held.entries[0].Runtime.Online {
		t.Fatal("evicted snapshot mutated held immutable reference")
	}
	// A new actor with no snapshots cannot evict another actor's snapshot.
	if _, ce := clientRuntimeSnapshots.put(makeSnap(3, 1, now+5), now+5); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_LIMIT" {
		t.Fatal("new actor evicted another actor's snapshot")
	}
	if _, ce := clientRuntimeSnapshots.lookup(2, o1, now+5); ce != nil {
		t.Fatal("other actor snapshot lost after rejected new actor put")
	}
	// Actor 2 replacing its own snapshot keeps actor 1 snapshots intact.
	o2 := put(2, 1, now+6)
	if _, ce := clientRuntimeSnapshots.lookup(2, o1, now+6); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
		t.Fatal("actor 2 oldest snapshot not recycled")
	}
	if _, ce := clientRuntimeSnapshots.lookup(2, o2, now+6); ce != nil {
		t.Fatal("actor 2 newest snapshot missing")
	}
	if _, ce := clientRuntimeSnapshots.lookup(1, a4, now+6); ce != nil {
		t.Fatal("actor 1 snapshot evicted by actor 2")
	}
	// Expired snapshots are pruned and free capacity without eviction.
	expiredNow := now + clientRuntimeSnapshotTTL + 10
	a5 := put(1, 1, expiredNow)
	if _, ce := clientRuntimeSnapshots.lookup(1, a3, expiredNow); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
		t.Fatal("expired snapshot not stale")
	}
	if _, ce := clientRuntimeSnapshots.lookup(1, a5, expiredNow); ce != nil {
		t.Fatal("fresh snapshot after expiry unavailable")
	}
	if _, ce := clientRuntimeSnapshots.lookup(2, o2, expiredNow); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_STALE" {
		t.Fatal("expired other-actor snapshot not stale")
	}
	// Entry-count upper bound rejects a single oversized snapshot without insertion.
	if _, ce := clientRuntimeSnapshots.put(makeSnap(1, clientRuntimeSnapshotMaxIDs+1, expiredNow+1), expiredNow+1); ce == nil || ce.Code != "RUNTIME_SNAPSHOT_LIMIT" {
		t.Fatal("oversized snapshot accepted")
	}
	// Selection remained independent and usable.
	if _, ce := clientSelections.lookup(1, sel.SelectionID); ce != nil {
		t.Fatal("frozen selection was affected by runtime snapshot eviction")
	}
	// Concurrent puts/lookups respect hard capacities and keep references immutable.
	start := expiredNow + 100
	var wait sync.WaitGroup
	failures := make(chan string, 8)
	for worker := 0; worker < 6; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			actor := uint(worker%3 + 1)
			for i := 0; i < 40; i++ {
				at := start + int64(i)
				snap := makeSnap(actor, 1, at)
				token, ce := clientRuntimeSnapshots.put(snap, at)
				if ce != nil {
					if ce.Code != "RUNTIME_SNAPSHOT_LIMIT" {
						failures <- "unexpected concurrent put code"
						return
					}
					continue
				}
				if _, ce := clientRuntimeSnapshots.lookup(actor, token, at); ce != nil && ce.Code != "RUNTIME_SNAPSHOT_STALE" {
					failures <- "unexpected concurrent lookup code"
					return
				}
				if len(snap.entries) != 1 || snap.entries[0].ID != actor*100+1 || snap.entries[0].Runtime == nil || !snap.entries[0].Runtime.Online {
					failures <- "concurrent snapshot reference mutated"
					return
				}
			}
		}(worker)
	}
	wait.Wait()
	close(failures)
	for msg := range failures {
		t.Fatal(msg)
	}
	clientRuntimeSnapshots.mu.Lock()
	count := len(clientRuntimeSnapshots.byID)
	total := clientRuntimeSnapshots.totalEntries
	sum := 0
	for _, snap := range clientRuntimeSnapshots.byID {
		sum += len(snap.entries)
	}
	clientRuntimeSnapshots.mu.Unlock()
	if count > clientRuntimeSnapshotMaxAll || total > clientRuntimeSnapshotMaxIDs || sum != total || total < 0 {
		t.Fatal("runtime snapshot store exceeded hard upper bounds")
	}
}
