package core

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

func crpRateIdentity(t *testing.T, tracker *SessionTracker, id uint64, name string) Counter {
	t.Helper()
	tracker.access.Lock()
	defer tracker.access.Unlock()
	return tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: id, Name: name})
}

func crpRateStatsAt(t *testing.T, tracker *SessionTracker, now time.Time) *[]model.Stats {
	t.Helper()
	tracker.access.Lock()
	defer tracker.access.Unlock()
	return tracker.getStatsAtLocked(now)
}

func crpRateSummaryAt(t *testing.T, tracker *SessionTracker, ids []uint64, names []string, now time.Time) ClientRuntimeSnapshot {
	t.Helper()
	return tracker.clientRuntimeSnapshotAt(ids, names, false, now)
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

	base := time.Now()
	t0 := base
	if rows := crpRateStatsAt(t, tracker, t0); len(*rows) != 0 {
		t.Fatalf("first boundary rows=%d, want 0", len(*rows))
	}
	firstRead := base.Add(10 * time.Millisecond)
	first := crpRateSummaryAt(t, tracker, []uint64{42, 77}, []string{"alice", "bob"}, firstRead)
	if !first.ActivityKnown || first.PeriodAvailable || first.PeriodDuration != 0 || first.PeriodAge != 10*time.Millisecond || first.SampledAt != firstRead.UnixMilli() {
		t.Fatalf("first boundary metadata available=%v durationPositive=%v ageExact=%v sampledMatch=%v", first.PeriodAvailable, first.PeriodDuration != 0, first.PeriodAge == 10*time.Millisecond, first.SampledAt == firstRead.UnixMilli())
	}

	old42.read.Add(3)
	old42.write.Add(1)
	new42.read.Add(4)
	new42.write.Add(2)
	sameName99.read.Add(10)
	sameName99.write.Add(10)
	_ = crpRateIdentity(t, tracker, 88, "carol") // first seen at boundary 2, zero delta

	t1 := base.Add(3_500 * time.Millisecond)
	rows := crpRateStatsAt(t, tracker, t1)
	if len(*rows) == 0 {
		t.Fatal("second boundary returned no stats rows")
	}
	ids := []uint64{42, 99, 77, 88, 555}
	names := []string{"alice", "alice", "bob", "carol", "ghost"}
	read1 := t1.Add(7 * time.Millisecond)
	snap := crpRateSummaryAt(t, tracker, ids, names, read1)
	if !snap.ActivityKnown || !snap.PeriodAvailable || snap.PeriodDuration != 3500*time.Millisecond || snap.PeriodAge != 7*time.Millisecond || snap.SampledAt != read1.UnixMilli() {
		t.Fatalf("period metadata available=%v durationExact=%v ageExact=%v sampledMatch=%v", snap.PeriodAvailable, snap.PeriodDuration == 3500*time.Millisecond, snap.PeriodAge == 7*time.Millisecond, snap.SampledAt == read1.UnixMilli())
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

	// Internal rate metadata must not leak into the existing snapshot JSON.
	rawSnap, _ := json.Marshal(snap)
	for fi, forbidden := range []string{"periodAvailable", "periodDuration", "periodAge", "periodUp", "periodDown", "periodKnown", "periodOverflow", "duration", "age"} {
		if strings.Contains(string(rawSnap), forbidden) {
			t.Fatalf("snapshot JSON leaked internal rate field index=%d", fi)
		}
	}

	// Burst repeated reads must not mutate period metadata or deltas.
	for i := 0; i < 20; i++ {
		again := crpRateSummaryAt(t, tracker, ids, names, read1)
		got := crpRateByID(again)
		if again.PeriodDuration != 3500*time.Millisecond || again.PeriodAge != 7*time.Millisecond || got[42].PeriodUp != 7 || got[42].PeriodDown != 3 || got[99].PeriodUp != 10 || got[77].PeriodKnown != true || got[88].PeriodKnown {
			t.Fatalf("repeated snapshot %d changed period state", i)
		}
	}

	// Empty next interval: known members get 0/0 eligibility, while id88 now
	// existed at boundary 2; a never-seen id remains unproven.
	t2 := t1.Add(2_000 * time.Millisecond)
	if rows := crpRateStatsAt(t, tracker, t2); len(*rows) != 0 {
		t.Fatalf("empty third boundary rows=%d, want 0", len(*rows))
	}
	read2 := t2.Add(3 * time.Millisecond)
	emptySnap := crpRateSummaryAt(t, tracker, ids, names, read2)
	if !emptySnap.PeriodAvailable || emptySnap.PeriodDuration != 2*time.Second || emptySnap.PeriodAge != 3*time.Millisecond {
		t.Fatalf("empty period metadata available=%v durationExact=%v ageExact=%v", emptySnap.PeriodAvailable, emptySnap.PeriodDuration == 2*time.Second, emptySnap.PeriodAge == 3*time.Millisecond)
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
	t3 := t2.Add(time.Second)
	_ = crpRateStatsAt(t, tracker, t3)
	nextRead := t3.Add(time.Millisecond)
	nextSnap := crpRateSummaryAt(t, tracker, []uint64{42}, []string{"alice"}, nextRead)
	if !nextSnap.PeriodAvailable || nextSnap.PeriodDuration != time.Second || nextSnap.PeriodAge != time.Millisecond {
		t.Fatalf("next period boundaries available=%v durationExact=%v ageExact=%v", nextSnap.PeriodAvailable, nextSnap.PeriodDuration == time.Second, nextSnap.PeriodAge == time.Millisecond)
	}
	got42 := nextSnap.Clients[0]
	if !got42.PeriodKnown || got42.PeriodUp != 1 || got42.PeriodDown != 0 {
		t.Fatalf("next period id42 up=%d down=%d known=%v", got42.PeriodUp, got42.PeriodDown, got42.PeriodKnown)
	}
}

func TestClientRuntimeRateSubMillisecondAndPrecisionBoundaries(t *testing.T) {
	// Sub-millisecond positive interval and age must survive without UnixMilli
	// truncation.
	tracker := NewSessionTracker()
	counter := crpRateIdentity(t, tracker, 42, "alice")
	base := time.Now()
	_ = crpRateStatsAt(t, tracker, base)
	counter.read.Add(1)
	b1 := base.Add(500 * time.Microsecond)
	_ = crpRateStatsAt(t, tracker, b1)
	read := b1.Add(250 * time.Microsecond)
	snap := crpRateSummaryAt(t, tracker, []uint64{42}, []string{"alice"}, read)
	if !snap.PeriodAvailable || snap.PeriodDuration != 500*time.Microsecond || snap.PeriodAge != 250*time.Microsecond || snap.SampledAt != read.UnixMilli() {
		t.Fatalf("sub-ms metadata available=%v durationExact=%v ageExact=%v sampledMatch=%v", snap.PeriodAvailable, snap.PeriodDuration == 500*time.Microsecond, snap.PeriodAge == 250*time.Microsecond, snap.SampledAt == read.UnixMilli())
	}

	// 60s + 1ns must remain distinguishable from exactly 60s.
	edge := NewSessionTracker()
	_ = crpRateIdentity(t, edge, 42, "alice")
	edgeBase := time.Now()
	_ = crpRateStatsAt(t, edge, edgeBase)
	edgeEnd := edgeBase.Add(60*time.Second + time.Nanosecond)
	_ = crpRateStatsAt(t, edge, edgeEnd)
	edgeRead := edgeEnd.Add(time.Nanosecond)
	edgeSnap := crpRateSummaryAt(t, edge, []uint64{42}, []string{"alice"}, edgeRead)
	if !edgeSnap.PeriodAvailable || edgeSnap.PeriodDuration != 60*time.Second+time.Nanosecond || edgeSnap.PeriodAge != time.Nanosecond {
		t.Fatalf("60s+1ns precision available=%v durationExact=%v ageExact=%v", edgeSnap.PeriodAvailable, edgeSnap.PeriodDuration == 60*time.Second+time.Nanosecond, edgeSnap.PeriodAge == time.Nanosecond)
	}

	// Negative age and reverse boundaries are preserved as negative durations
	// for service to reject, not wall-clock repaired.
	negAge := crpRateSummaryAt(t, edge, []uint64{42}, []string{"alice"}, edgeEnd.Add(-time.Nanosecond))
	if !negAge.PeriodAvailable || negAge.PeriodAge != -time.Nanosecond {
		t.Fatalf("negative age metadata available=%v negative=%v", negAge.PeriodAvailable, negAge.PeriodAge < 0)
	}
	reverse := NewSessionTracker()
	_ = crpRateIdentity(t, reverse, 42, "alice")
	revBase := time.Now()
	_ = crpRateStatsAt(t, reverse, revBase.Add(2*time.Second))
	_ = crpRateStatsAt(t, reverse, revBase.Add(time.Second))
	revSnap := crpRateSummaryAt(t, reverse, []uint64{42}, []string{"alice"}, revBase.Add(time.Second))
	if !revSnap.PeriodAvailable || revSnap.PeriodDuration != -time.Second {
		t.Fatalf("reverse boundaries metadata available=%v negative=%v", revSnap.PeriodAvailable, revSnap.PeriodDuration < 0)
	}
}

func TestClientRuntimeRateOverflowPreservesOnlineAndMaxExact(t *testing.T) {
	tracker := NewSessionTracker()
	old42 := crpRateIdentity(t, tracker, 42, "alice-old")
	new42 := crpRateIdentity(t, tracker, 42, "alice-new")
	exact43 := crpRateIdentity(t, tracker, 43, "bob")
	base := time.Now()
	_ = crpRateStatsAt(t, tracker, base)

	old42.read.Store(math.MaxInt64)
	new42.read.Store(math.MaxInt64)
	exact43.write.Store(math.MaxInt64)
	end := base.Add(5 * time.Second)
	_ = crpRateStatsAt(t, tracker, end)

	read := end.Add(time.Millisecond)
	snap := crpRateSummaryAt(t, tracker, []uint64{42, 43}, []string{"alice", "bob"}, read)
	if !snap.PeriodAvailable || snap.PeriodDuration != 5*time.Second || snap.PeriodAge != time.Millisecond {
		t.Fatalf("overflow period metadata available=%v durationExact=%v ageExact=%v", snap.PeriodAvailable, snap.PeriodDuration == 5*time.Second, snap.PeriodAge == time.Millisecond)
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
	base := time.Now()
	_ = crpRateStatsAt(t, tracker, base)
	c42.read.Add(5)
	_ = crpRateStatsAt(t, tracker, base.Add(2*time.Second))
	before := crpRateSummaryAt(t, tracker, []uint64{42}, []string{"alice"}, base.Add(2*time.Second+time.Millisecond))
	if !before.PeriodAvailable || before.Clients[0].PeriodUp != 5 {
		t.Fatalf("legacy before batch available=%v up=%d", before.PeriodAvailable, before.Clients[0].PeriodUp)
	}
	batch := tracker.ReadTrafficBatch()
	pendingBefore, ok := tracker.PendingTrafficBatch()
	if !ok || pendingBefore.ID != batch.ID {
		t.Fatalf("pending batch missing ok=%v idMatch=%v", ok, pendingBefore.ID == batch.ID)
	}
	// GetStats in batch mode is a no-op and must not read time/alter metadata.
	_ = tracker.GetStats()
	during := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if during.ActivityKnown || during.PeriodAvailable || during.PeriodDuration != 0 || during.PeriodAge != 0 {
		t.Fatalf("batch metadata activityKnown=%v available=%v durationPositive=%v agePositive=%v", during.ActivityKnown, during.PeriodAvailable, during.PeriodDuration != 0, during.PeriodAge != 0)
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
	if afterAck.ActivityKnown || afterAck.PeriodAvailable {
		t.Fatalf("batch after ack metadata activityKnown=%v available=%v", afterAck.ActivityKnown, afterAck.PeriodAvailable)
	}
}
