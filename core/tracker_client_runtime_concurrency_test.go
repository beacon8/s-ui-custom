package core

import (
	"fmt"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
)

func crpConcurrencyUserTotals(stats []model.Stats) map[string][2]int64 {
	out := map[string][2]int64{}
	for _, row := range stats {
		if row.Resource != "user" {
			continue
		}
		v := out[row.Tag]
		if row.Direction {
			v[0] += row.Traffic
		} else {
			v[1] += row.Traffic
		}
		out[row.Tag] = v
	}
	return out
}

func crpConcurrencyWait(t *testing.T, wg *sync.WaitGroup, label string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatalf("%s did not finish within bounded deadline", label)
	}
}

func TestClientRuntimeSnapshotRaceWithGetStatsCycles(t *testing.T) {
	tracker := NewSessionTracker()
	tracker.access.Lock()
	c42 := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: 42, Name: "alice"})
	c99 := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: 99, Name: "bob"})
	tracker.access.Unlock()

	// Establish one normal empty cycle before the concurrent readers start so
	// the activity projection is observed (not a partially-written first
	// period). Pre-cycle large-integer behavior remains covered separately.
	initial := tracker.GetStats()
	if len(*initial) != 0 {
		t.Fatalf("initial normal cycle rows=%d, want 0", len(*initial))
	}
	initialSnap := tracker.ClientRuntimeSummarySnapshot([]uint64{42, 99})
	if !initialSnap.ActivityKnown || len(initialSnap.Clients) != 2 || initialSnap.Clients[0].Online || initialSnap.Clients[1].Online {
		t.Fatalf("initial empty projection activityKnown=%v online=%v,%v", initialSnap.ActivityKnown, initialSnap.Clients[0].Online, initialSnap.Clients[1].Online)
	}

	const cycles = 400
	const reads = 5000
	ids := []uint64{42, 99}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	fail := func(err error) {
		once.Do(func() { firstErr = err })
	}
	reader := func(detail bool) {
		defer wg.Done()
		<-start
		for i := 0; i < reads; i++ {
			var snap ClientRuntimeSnapshot
			if detail {
				snap = tracker.ClientRuntimeSnapshot(ids)
			} else {
				snap = tracker.ClientRuntimeSummarySnapshot(ids)
			}
			if !snap.Running || !snap.ActivityKnown || len(snap.Clients) != 2 {
				fail(fmt.Errorf("header invalid: running=%v activityKnown=%v clients=%d", snap.Running, snap.ActivityKnown, len(snap.Clients)))
				return
			}
			a, b := snap.Clients[0], snap.Clients[1]
			if a.ClientID != 42 || b.ClientID != 99 {
				fail(fmt.Errorf("request order changed: ids=%d,%d", a.ClientID, b.ClientID))
				return
			}
			if a.Connections != 0 || b.Connections != 0 {
				fail(fmt.Errorf("zero-connection setup changed: conns=%d,%d", a.Connections, b.Connections))
				return
			}
			if a.Online != b.Online {
				fail(fmt.Errorf("torn same-period online snapshot: id42=%v id99=%v", a.Online, b.Online))
				return
			}
		}
	}
	wg.Add(3)
	go reader(false)
	go reader(true)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < cycles; i++ {
			c42.read.Add(1)
			c42.write.Add(1)
			c99.read.Add(1)
			c99.write.Add(1)
			runtime.Gosched()
			nonEmpty := tracker.GetStats()
			totals := crpConcurrencyUserTotals(*nonEmpty)
			for _, tag := range []string{"alice", "bob"} {
				if totals[tag] != [2]int64{1, 1} {
					fail(fmt.Errorf("cycle %d user %s delta=(%d,%d), want (1,1)", i, tag, totals[tag][0], totals[tag][1]))
					return
				}
			}
			empty := tracker.GetStats()
			if len(*empty) != 0 {
				fail(fmt.Errorf("cycle %d second GetStats rows=%d, want 0", i, len(*empty)))
				return
			}
			runtime.Gosched()
		}
	}()
	close(start)
	crpConcurrencyWait(t, &wg, "runtime/GetStats concurrency")
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	final := tracker.ClientRuntimeSummarySnapshot(ids)
	if !final.ActivityKnown || len(final.Clients) != 2 {
		t.Fatalf("final header activityKnown=%v clients=%d", final.ActivityKnown, len(final.Clients))
	}
	for _, entry := range final.Clients {
		if entry.Up != cycles || entry.Down != cycles || entry.Online {
			t.Fatalf("final id=%d up=%d down=%d online=%v, want %d/%d offline", entry.ClientID, entry.Up, entry.Down, entry.Online, cycles, cycles)
		}
	}
}

func TestClientRuntimeSnapshotRaceWithBatchSwitchPendingAck(t *testing.T) {
	tracker := NewSessionTracker()
	tracker.access.Lock()
	c42 := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: 42, Name: "alice"})
	c99 := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: 99, Name: "bob"})
	tracker.access.Unlock()
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	liveClient, liveTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.10:50000", &p42)
	defer liveClient.Close()
	defer liveTracked.Close()

	const reads = 6000
	ids := []uint64{42, 99}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	fail := func(err error) {
		once.Do(func() { firstErr = err })
	}
	reader := func(detail bool) {
		defer wg.Done()
		<-start
		seenBatch := false
		for i := 0; i < reads; i++ {
			var snap ClientRuntimeSnapshot
			if detail {
				snap = tracker.ClientRuntimeSnapshot(ids)
			} else {
				snap = tracker.ClientRuntimeSummarySnapshot(ids)
			}
			if !snap.Running || len(snap.Clients) != 2 {
				fail(fmt.Errorf("header invalid: running=%v clients=%d", snap.Running, len(snap.Clients)))
				return
			}
			if !snap.ActivityKnown {
				seenBatch = true
			} else if seenBatch {
				fail(fmt.Errorf("batch mode projection reverted to legacy known=true"))
				return
			}
			a := snap.Clients[0]
			if a.ClientID != 42 || a.Connections != 1 || !a.Online {
				fail(fmt.Errorf("live connection not proven online: id=%d conns=%d online=%v", a.ClientID, a.Connections, a.Online))
				return
			}
		}
	}
	wg.Add(3)
	go reader(false)
	go reader(true)
	go func() {
		defer wg.Done()
		<-start
		runtime.Gosched()
		c42.read.Add(5)
		c42.write.Add(3)
		c99.read.Add(1)
		c99.write.Add(2)
		batch1 := tracker.ReadTrafficBatch()
		if tracker.TrafficBatchMode() != true {
			fail(fmt.Errorf("first ReadTrafficBatch did not enter batch mode"))
			return
		}
		sumUp := map[uint64]int64{42: 0, 99: 0}
		sumDown := map[uint64]int64{42: 0, 99: 0}
		addBatch := func(b TrafficBatch) {
			for _, entry := range b.Users {
				sumUp[entry.ClientID] += entry.Up
				sumDown[entry.ClientID] += entry.Down
			}
		}
		addBatch(batch1)
		if sumUp[42] != 5 || sumDown[42] != 3 || sumUp[99] != 1 || sumDown[99] != 2 {
			fail(fmt.Errorf("batch1 totals id42=(%d,%d) id99=(%d,%d), want (5,3)/(1,2)", sumUp[42], sumDown[42], sumUp[99], sumDown[99]))
			return
		}
		pending1, ok := tracker.PendingTrafficBatch()
		if !ok || pending1.ID != batch1.ID || pending1.Instance != batch1.Instance || len(pending1.Users) != len(batch1.Users) {
			fail(fmt.Errorf("batch1 pending mismatch: ok=%v idMatch=%v instanceMatch=%v", ok, pending1.ID == batch1.ID, pending1.Instance == batch1.Instance))
			return
		}
		c42.read.Add(2)
		c42.write.Add(1)
		c99.read.Add(3)
		c99.write.Add(4)
		runtime.Gosched()
		pendingStill, ok := tracker.PendingTrafficBatch()
		if !ok || pendingStill.ID != batch1.ID || pendingStill.Instance != batch1.Instance || len(pendingStill.Users) != len(batch1.Users) {
			fail(fmt.Errorf("pending batch disturbed before ack: ok=%v idMatch=%v instanceMatch=%v", ok, pendingStill.ID == batch1.ID, pendingStill.Instance == batch1.Instance))
			return
		}
		if !tracker.AckTrafficBatch(batch1.ID) {
			fail(fmt.Errorf("ack batch1 failed"))
			return
		}
		batch2 := tracker.ReadTrafficBatch()
		addBatch(batch2)
		if sumUp[42] != 7 || sumDown[42] != 4 || sumUp[99] != 4 || sumDown[99] != 6 {
			fail(fmt.Errorf("batch2 cumulative id42=(%d,%d) id99=(%d,%d), want (7,4)/(4,6)", sumUp[42], sumDown[42], sumUp[99], sumDown[99]))
			return
		}
		if !tracker.AckTrafficBatch(batch2.ID) {
			fail(fmt.Errorf("ack batch2 failed"))
			return
		}
		for i := 0; i < 20; i++ {
			c42.read.Add(1)
			c99.write.Add(1)
			runtime.Gosched()
			b := tracker.ReadTrafficBatch()
			addBatch(b)
			pending, ok := tracker.PendingTrafficBatch()
			if !ok || pending.ID != b.ID || pending.Instance != b.Instance {
				fail(fmt.Errorf("loop %d pending mismatch: ok=%v idMatch=%v instanceMatch=%v", i, ok, pending.ID == b.ID, pending.Instance == b.Instance))
				return
			}
			if !tracker.AckTrafficBatch(b.ID) {
				fail(fmt.Errorf("loop %d ack failed", i))
				return
			}
		}
		if sumUp[42] != c42.read.Load() || sumDown[42] != c42.write.Load() || sumUp[99] != c99.read.Load() || sumDown[99] != c99.write.Load() {
			fail(fmt.Errorf("batch conservation mismatch id42=(%d,%d) want (%d,%d) id99=(%d,%d) want (%d,%d)", sumUp[42], sumDown[42], c42.read.Load(), c42.write.Load(), sumUp[99], sumDown[99], c99.read.Load(), c99.write.Load()))
			return
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			fail(fmt.Errorf("pending batch remained after final ack"))
			return
		}
	}()
	close(start)
	crpConcurrencyWait(t, &wg, "batch runtime concurrency")
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	final := tracker.ClientRuntimeSummarySnapshot(ids)
	if final.ActivityKnown || len(final.Clients) != 2 || !final.Clients[0].Online || final.Clients[0].Connections != 1 {
		t.Fatalf("final batch projection activityKnown=%v clients=%d online=%v conns=%d", final.ActivityKnown, len(final.Clients), final.Clients[0].Online, final.Clients[0].Connections)
	}
}

func TestClientRuntimePreCycleLargeTrafficOnlineByDirection(t *testing.T) {
	tracker := NewSessionTracker()
	tracker.access.Lock()
	c42 := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: 42, Name: "alice"})
	c42.read.Store(math.MaxInt64)
	c42.write.Store(math.MaxInt64)
	tracker.access.Unlock()
	for _, detail := range []bool{false, true} {
		var snap ClientRuntimeSnapshot
		if detail {
			snap = tracker.ClientRuntimeSnapshot([]uint64{42})
		} else {
			snap = tracker.ClientRuntimeSummarySnapshot([]uint64{42})
		}
		if !snap.Running || !snap.ActivityKnown || len(snap.Clients) != 1 {
			t.Fatalf("large pre-cycle header running=%v activityKnown=%v clients=%d", snap.Running, snap.ActivityKnown, len(snap.Clients))
		}
		entry := snap.Clients[0]
		if !entry.Online || entry.Up != math.MaxInt64 || entry.Down != math.MaxInt64 {
			t.Fatalf("large pre-cycle online=%v upPositive=%v downPositive=%v", entry.Online, entry.Up > 0, entry.Down > 0)
		}
	}
}
