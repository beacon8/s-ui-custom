package core

import (
	"math"
	"testing"
	"time"
)

func crpRateIdentity(t *testing.T, tracker *SessionTracker, id uint64, name string) Counter {
	t.Helper()
	tracker.access.Lock()
	defer tracker.access.Unlock()
	return tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: id, Name: name})
}

func crpRateByID(snapshot ClientRuntimeSnapshot) map[uint64]ClientRuntime {
	out := make(map[uint64]ClientRuntime, len(snapshot.Clients))
	for _, entry := range snapshot.Clients {
		out[entry.ClientID] = entry
	}
	return out
}

func TestClientRuntimeRateDeterministicPeriodsRenameRecreateMembership(t *testing.T) {
	tracker := NewSessionTracker()
	old42 := crpRateIdentity(t, tracker, 42, "alice-old")
	new42 := crpRateIdentity(t, tracker, 42, "alice-new")
	sameName99 := crpRateIdentity(t, tracker, 99, "alice")
	zero77 := crpRateIdentity(t, tracker, 77, "bob")
	_ = zero77

	const t0 = int64(1_000_000)
	if rows := tracker.getStatsAt(time.UnixMilli(t0)); len(*rows) != 0 {
		t.Fatalf("first boundary rows=%d, want 0", len(*rows))
	}
	first := tracker.ClientRuntimeSummarySnapshot([]uint64{42, 77}, "alice", "bob")
	if !first.ActivityKnown || first.PeriodComplete || first.PeriodStartMs != 0 || first.PeriodEndMs != 0 {
		t.Fatalf("first boundary metadata complete=%v startPositive=%v endPositive=%v", first.PeriodComplete, first.PeriodStartMs != 0, first.PeriodEndMs != 0)
	}

	old42.read.Add(3)
	old42.write.Add(1)
	new42.read.Add(4)
	new42.write.Add(2)
	sameName99.read.Add(10)
	sameName99.write.Add(10)
	_ = crpRateIdentity(t, tracker, 88, "carol") // first seen at boundary 2, zero delta

	const t1 = int64(1_003_500)
	rows := tracker.getStatsAt(time.UnixMilli(t1))
	if len(*rows) == 0 {
		t.Fatal("second boundary returned no stats rows")
	}
	ids := []uint64{42, 99, 77, 88, 555}
	names := []string{"alice", "alice", "bob", "carol", "ghost"}
	snap := tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if !snap.ActivityKnown || !snap.PeriodComplete || snap.PeriodStartMs != t0 || snap.PeriodEndMs != t1 {
		t.Fatalf("period metadata complete=%v start=%d end=%d", snap.PeriodComplete, snap.PeriodStartMs, snap.PeriodEndMs)
	}
	byID := crpRateByID(snap)
	if got := byID[42]; !got.PeriodKnown || got.PeriodOverflow || got.PeriodUp != 7 || got.PeriodDown != 3 || !got.Online {
		t.Fatalf("id42 rename aggregate known=%v overflow=%v up=%d down=%d online=%v", got.PeriodKnown, got.PeriodOverflow, got.PeriodUp, got.PeriodDown, got.Online)
	}
	if got := byID[99]; !got.PeriodKnown || got.PeriodOverflow || got.PeriodUp != 10 || got.PeriodDown != 10 || !got.Online {
		t.Fatalf("id99 same-name separate known=%v up=%d down=%d online=%v", got.PeriodKnown, got.PeriodUp, got.PeriodDown, got.Online)
	}
	if got := byID[77]; !got.PeriodKnown || got.PeriodUp != 0 || got.PeriodDown != 0 || got.Online {
		t.Fatalf("known zero-delta id77 known=%v up=%d down=%d online=%v", got.PeriodKnown, got.PeriodUp, got.PeriodDown, got.Online)
	}
	if got := byID[88]; got.PeriodKnown || got.PeriodUp != 0 || got.PeriodDown != 0 {
		t.Fatalf("new id88 should be unproven: known=%v up=%d down=%d", got.PeriodKnown, got.PeriodUp, got.PeriodDown)
	}
	if got := byID[555]; got.PeriodKnown || got.PeriodUp != 0 || got.PeriodDown != 0 {
		t.Fatalf("unknown id555 proven unexpectedly: known=%v", got.PeriodKnown)
	}

	// Burst repeated reads must not mutate period metadata or deltas.
	for i := 0; i < 20; i++ {
		again := tracker.ClientRuntimeSummarySnapshot(ids, names...)
		got := crpRateByID(again)
		if again.PeriodStartMs != t0 || again.PeriodEndMs != t1 || got[42].PeriodUp != 7 || got[42].PeriodDown != 3 || got[99].PeriodUp != 10 || got[77].PeriodKnown != true || got[88].PeriodKnown {
			t.Fatalf("repeated snapshot %d changed period state", i)
		}
	}

	// Empty next interval: known members get 0/0 eligibility, while id88 now
	// existed at boundary 2; a never-seen id remains unproven.
	const t2 = int64(1_005_500)
	if rows := tracker.getStatsAt(time.UnixMilli(t2)); len(*rows) != 0 {
		t.Fatalf("empty third boundary rows=%d, want 0", len(*rows))
	}
	emptySnap := tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if !emptySnap.PeriodComplete || emptySnap.PeriodStartMs != t1 || emptySnap.PeriodEndMs != t2 {
		t.Fatalf("empty period metadata complete=%v start=%d end=%d", emptySnap.PeriodComplete, emptySnap.PeriodStartMs, emptySnap.PeriodEndMs)
	}
	emptyByID := crpRateByID(emptySnap)
	for _, id := range []uint64{42, 99, 77, 88} {
		got := emptyByID[id]
		if !got.PeriodKnown || got.PeriodUp != 0 || got.PeriodDown != 0 || got.Online {
			t.Fatalf("empty period id=%d known=%v up=%d down=%d online=%v", id, got.PeriodKnown, got.PeriodUp, got.PeriodDown, got.Online)
		}
	}
	if got := emptyByID[555]; got.PeriodKnown {
		t.Fatal("unknown id555 became proven in empty period")
	}

	// Only the new delta after repeated polls is drained at the next boundary.
	old42.read.Add(1)
	const t3 = int64(1_006_500)
	_ = tracker.getStatsAt(time.UnixMilli(t3))
	nextSnap := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if nextSnap.PeriodStartMs != t2 || nextSnap.PeriodEndMs != t3 {
		t.Fatalf("next period boundaries start=%d end=%d", nextSnap.PeriodStartMs, nextSnap.PeriodEndMs)
	}
	got42 := nextSnap.Clients[0]
	if !got42.PeriodKnown || got42.PeriodUp != 1 || got42.PeriodDown != 0 {
		t.Fatalf("next period id42 up=%d down=%d known=%v", got42.PeriodUp, got42.PeriodDown, got42.PeriodKnown)
	}
}

func TestClientRuntimeRateOverflowPreservesOnlineAndMaxExact(t *testing.T) {
	tracker := NewSessionTracker()
	old42 := crpRateIdentity(t, tracker, 42, "alice-old")
	new42 := crpRateIdentity(t, tracker, 42, "alice-new")
	exact43 := crpRateIdentity(t, tracker, 43, "bob")
	_ = tracker.getStatsAt(time.UnixMilli(2_000_000))

	old42.read.Store(math.MaxInt64)
	new42.read.Store(math.MaxInt64)
	exact43.write.Store(math.MaxInt64)
	_ = tracker.getStatsAt(time.UnixMilli(2_005_000))

	snap := tracker.ClientRuntimeSummarySnapshot([]uint64{42, 43}, "alice", "bob")
	if !snap.PeriodComplete || snap.PeriodStartMs != 2_000_000 || snap.PeriodEndMs != 2_005_000 {
		t.Fatalf("overflow period metadata complete=%v start=%d end=%d", snap.PeriodComplete, snap.PeriodStartMs, snap.PeriodEndMs)
	}
	byID := crpRateByID(snap)
	if got := byID[42]; !got.PeriodKnown || !got.PeriodOverflow || !got.Online {
		t.Fatalf("overflow id42 known=%v overflow=%v online=%v", got.PeriodKnown, got.PeriodOverflow, got.Online)
	}
	if got := byID[43]; !got.PeriodKnown || got.PeriodOverflow || got.PeriodUp != 0 || got.PeriodDown != math.MaxInt64 || !got.Online {
		t.Fatalf("max exact id43 known=%v overflow=%v up=%d downPositive=%v online=%v", got.PeriodKnown, got.PeriodOverflow, got.PeriodUp, got.PeriodDown > 0, got.Online)
	}
}

func TestClientRuntimeRateBatchModeClearsPeriodMetadata(t *testing.T) {
	tracker := NewSessionTracker()
	c42 := crpRateIdentity(t, tracker, 42, "alice")
	_ = tracker.getStatsAt(time.UnixMilli(3_000_000))
	c42.read.Add(5)
	_ = tracker.getStatsAt(time.UnixMilli(3_002_000))
	before := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if !before.PeriodComplete || before.Clients[0].PeriodUp != 5 {
		t.Fatalf("legacy before batch complete=%v up=%d", before.PeriodComplete, before.Clients[0].PeriodUp)
	}
	batch := tracker.ReadTrafficBatch()
	pendingBefore, ok := tracker.PendingTrafficBatch()
	if !ok || pendingBefore.ID != batch.ID {
		t.Fatalf("pending batch missing ok=%v idMatch=%v", ok, pendingBefore.ID == batch.ID)
	}
	_ = tracker.GetStats() // batch mode no-op consumer check must not alter metadata
	during := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if during.ActivityKnown || during.PeriodComplete || during.PeriodStartMs != 0 || during.PeriodEndMs != 0 {
		t.Fatalf("batch metadata known=%v complete=%v startPositive=%v endPositive=%v", during.ActivityKnown, during.PeriodComplete, during.PeriodStartMs != 0, during.PeriodEndMs != 0)
	}
	if got := during.Clients[0]; got.PeriodKnown || got.PeriodUp != 0 || got.PeriodDown != 0 || got.Online {
		t.Fatalf("batch entry period known=%v up=%d down=%d online=%v", got.PeriodKnown, got.PeriodUp, got.PeriodDown, got.Online)
	}
	pendingAfter, ok := tracker.PendingTrafficBatch()
	if !ok || pendingAfter.ID != batch.ID {
		t.Fatalf("snapshots disturbed pending batch ok=%v idMatch=%v", ok, pendingAfter.ID == batch.ID)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack batch failed")
	}
	afterAck := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if afterAck.ActivityKnown || afterAck.PeriodComplete {
		t.Fatalf("batch after ack metadata known=%v complete=%v", afterAck.ActivityKnown, afterAck.PeriodComplete)
	}
}
