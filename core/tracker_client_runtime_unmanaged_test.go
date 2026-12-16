package core

import (
	"math"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
)

func crpUnmanagedUserTotals(stats []model.Stats) map[string][2]int64 {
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

func TestClientRuntimeUnmanagedSameNameAmbiguityAndCycle(t *testing.T) {
	tracker := NewSessionTracker()
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	managedClient, managedTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.10:50000", &p42)
	exchangeTraffic(t, managedClient, managedTracked, 1, 1)

	unmanagedClient, unmanagedTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.11:50000", nil)
	exchangeTraffic(t, unmanagedClient, unmanagedTracked, 4, 4)

	ids := []uint64{42, 99}
	names := []string{"alice", "bob"}
	snap := tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if len(snap.Clients) != 2 || snap.Clients[0].ClientID != 42 || snap.Clients[1].ClientID != 99 {
		t.Fatalf("summary order/count mismatch len=%d", len(snap.Clients))
	}
	if !snap.Clients[0].Ambiguous || snap.Clients[1].Ambiguous {
		t.Fatalf("mixed known+unmanaged ambiguity id42=%v id99=%v, want true/false", snap.Clients[0].Ambiguous, snap.Clients[1].Ambiguous)
	}
	detail := tracker.ClientRuntimeSnapshot(ids, names...)
	if len(detail.Clients) != 2 || !detail.Clients[0].Ambiguous || detail.Clients[1].Ambiguous {
		t.Fatalf("detail ambiguity id42=%v id99=%v, want true/false", detail.Clients[0].Ambiguous, detail.Clients[1].Ambiguous)
	}

	_ = managedClient.Close()
	_ = managedTracked.Close()
	_ = unmanagedClient.Close()
	_ = unmanagedTracked.Close()
	crpCoreWaitNoSessions(t, tracker)

	// Before the first normal cycle the pending unmanaged cumulative counters
	// still veto by same display name.
	pre := tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if !pre.Clients[0].Ambiguous || pre.Clients[1].Ambiguous {
		t.Fatalf("pre-cycle ambiguity id42=%v id99=%v, want true/false", pre.Clients[0].Ambiguous, pre.Clients[1].Ambiguous)
	}
	first := tracker.GetStats()
	totals := crpUnmanagedUserTotals(*first)
	if totals["alice"] != [2]int64{5, 5} {
		t.Fatalf("first GetStats alice up/down=%d/%d, want 5/5", totals["alice"][0], totals["alice"][1])
	}
	afterFirst := tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if !afterFirst.Clients[0].Ambiguous || afterFirst.Clients[1].Ambiguous {
		t.Fatalf("active-period ambiguity id42=%v id99=%v, want true/false", afterFirst.Clients[0].Ambiguous, afterFirst.Clients[1].Ambiguous)
	}
	second := tracker.GetStats()
	if len(*second) != 0 {
		t.Fatalf("second GetStats rows=%d, want 0", len(*second))
	}
	afterEmpty := tracker.ClientRuntimeSummarySnapshot(ids, names...)
	if afterEmpty.Clients[0].Ambiguous || afterEmpty.Clients[0].Online || afterEmpty.Clients[1].Ambiguous {
		t.Fatalf("empty-cycle ambiguity/online id42 amb=%v online=%v id99 amb=%v", afterEmpty.Clients[0].Ambiguous, afterEmpty.Clients[0].Online, afterEmpty.Clients[1].Ambiguous)
	}

	// A managed session attributed to another stable ClientID under the same
	// display name is not unmanaged ambiguity and must not make current id42
	// active.
	p77 := identity.Principal{ClientID: 77, Name: "alice"}
	oldClient, oldTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.12:50000", &p77)
	defer oldClient.Close()
	defer oldTracked.Close()
	oldSnap := tracker.ClientRuntimeSummarySnapshot([]uint64{42, 77}, "alice", "alice")
	if len(oldSnap.Clients) != 2 {
		t.Fatalf("old-id summary len=%d", len(oldSnap.Clients))
	}
	if oldSnap.Clients[0].Ambiguous || oldSnap.Clients[0].Online || oldSnap.Clients[0].Connections != 0 {
		t.Fatalf("current id42 affected by old managed same-name: ambiguous=%v online=%v connections=%d", oldSnap.Clients[0].Ambiguous, oldSnap.Clients[0].Online, oldSnap.Clients[0].Connections)
	}
	if oldSnap.Clients[1].Ambiguous || !oldSnap.Clients[1].Online || oldSnap.Clients[1].Connections != 1 {
		t.Fatalf("old managed id77 state: ambiguous=%v online=%v connections=%d", oldSnap.Clients[1].Ambiguous, oldSnap.Clients[1].Online, oldSnap.Clients[1].Connections)
	}

	// Batch mode has no second publication; pending unmanaged traffic vetoes
	// the matching target until the pending batch is acknowledged.
	_ = oldClient.Close()
	_ = oldTracked.Close()
	crpCoreWaitNoSessions(t, tracker)
	batchUnmanagedClient, batchUnmanagedTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.13:50000", nil)
	exchangeTraffic(t, batchUnmanagedClient, batchUnmanagedTracked, 2, 1)
	_ = batchUnmanagedClient.Close()
	_ = batchUnmanagedTracked.Close()
	crpCoreWaitNoSessions(t, tracker)
	batch := tracker.ReadTrafficBatch()
	pendingSnap := tracker.ClientRuntimeSummarySnapshot([]uint64{42, 99}, "alice", "bob")
	if pendingSnap.ActivityKnown || !pendingSnap.Clients[0].Ambiguous || pendingSnap.Clients[1].Ambiguous {
		t.Fatalf("batch pending ambiguity activityKnown=%v id42=%v id99=%v", pendingSnap.ActivityKnown, pendingSnap.Clients[0].Ambiguous, pendingSnap.Clients[1].Ambiguous)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack batch failed")
	}
	afterAckSnap := tracker.ClientRuntimeSummarySnapshot([]uint64{42, 99}, "alice", "bob")
	if afterAckSnap.Clients[0].Ambiguous || afterAckSnap.Clients[1].Ambiguous {
		t.Fatalf("acknowledged batch ambiguity id42=%v id99=%v, want false/false", afterAckSnap.Clients[0].Ambiguous, afterAckSnap.Clients[1].Ambiguous)
	}
}

func TestClientRuntimeUnmanagedOverflowAndAckPerSource(t *testing.T) {
	install := func(tracker *SessionTracker, name string, unmanagedUp, unmanagedDown, legacyUp, legacyDown int64) (Counter, Counter) {
		tracker.access.Lock()
		defer tracker.access.Unlock()
		unmanaged := tracker.loadOrCreateCounter(tracker.unmanaged, name)
		legacy := tracker.loadOrCreateCounter(tracker.users, name)
		unmanaged.read.Store(unmanagedUp)
		unmanaged.write.Store(unmanagedDown)
		legacy.read.Store(legacyUp)
		legacy.write.Store(legacyDown)
		return unmanaged, legacy
	}

	// Legacy first period compares each source direction against zero; the sum
	// of two individually valid MaxInt64 buckets must not overflow false.
	legacyTracker := NewSessionTracker()
	install(legacyTracker, "alice", math.MaxInt64, 0, math.MaxInt64, 0)
	pre := legacyTracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if !pre.Clients[0].Ambiguous {
		t.Fatal("legacy pre-cycle overflow lost ambiguity")
	}
	// Only one direction in one source pending is still ambiguous.
	install(legacyTracker, "alice", math.MaxInt64, 0, math.MaxInt64, 1)
	pre = legacyTracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if !pre.Clients[0].Ambiguous {
		t.Fatal("legacy pre-cycle down-only pending lost ambiguity")
	}

	// Batch mode compares each source independently against its own ACK
	// watermark. Start with a real empty batch/ack to enter batch mode cleanly.
	tracker := NewSessionTracker()
	first := tracker.ReadTrafficBatch()
	if !tracker.AckTrafficBatch(first.ID) {
		t.Fatal("ack empty batch failed")
	}
	install(tracker, "alice", math.MaxInt64, 0, math.MaxInt64, 0)
	overflow := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if !overflow.Clients[0].Ambiguous {
		t.Fatal("batch overflow lost ambiguity for pending MaxInt64 buckets")
	}
	// A batch whose unmanaged name projection overflows int64 cannot be
	// acknowledged; its raw fragments stay pending for reconciliation.
	overflowBatch := tracker.ReadTrafficBatch()
	if !overflowBatch.CounterOverflow || tracker.AckTrafficBatch(overflowBatch.ID) {
		t.Fatal("overflow batch was not flagged or was acknowledged")
	}
	ackedOverflow := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "alice")
	if !ackedOverflow.Clients[0].Ambiguous {
		t.Fatal("overflow pending batch lost ambiguity")
	}

	// ACK then new traffic per source/direction is bounded and exact.
	tracker = NewSessionTracker()
	firstClean := tracker.ReadTrafficBatch()
	if !tracker.AckTrafficBatch(firstClean.ID) {
		t.Fatal("ack empty clean batch failed")
	}
	unmanagedBob, legacyBob := install(tracker, "bob", 5, 2, 3, 1)
	beforeAck := tracker.ClientRuntimeSummarySnapshot([]uint64{43}, "bob")
	if !beforeAck.Clients[0].Ambiguous {
		t.Fatal("unacknowledged bob sources not ambiguous")
	}
	bobBatch := tracker.ReadTrafficBatch()
	if !tracker.AckTrafficBatch(bobBatch.ID) {
		t.Fatal("ack bob batch failed")
	}
	afterAck := tracker.ClientRuntimeSummarySnapshot([]uint64{43}, "bob")
	if afterAck.Clients[0].Ambiguous {
		t.Fatal("acknowledged bob sources remained ambiguous")
	}
	unmanagedBob.read.Add(1)
	// Old implementation summed both sources before comparison; new traffic
	// after ACK must still be detected per source.
	afterNew := tracker.ClientRuntimeSummarySnapshot([]uint64{43}, "bob")
	if !afterNew.Clients[0].Ambiguous {
		t.Fatal("new unmanaged traffic after ACK not ambiguous")
	}
	newBatch := tracker.ReadTrafficBatch()
	if !tracker.AckTrafficBatch(newBatch.ID) {
		t.Fatal("ack new unmanaged batch failed")
	}
	afterNewAck := tracker.ClientRuntimeSummarySnapshot([]uint64{43}, "bob")
	if afterNewAck.Clients[0].Ambiguous {
		t.Fatal("new unmanaged traffic stayed ambiguous after ACK")
	}
	legacyBob.write.Add(1)
	afterLegacyNew := tracker.ClientRuntimeSummarySnapshot([]uint64{43}, "bob")
	if !afterLegacyNew.Clients[0].Ambiguous {
		t.Fatal("new legacy down traffic after ACK not ambiguous")
	}
	legacyBatch := tracker.ReadTrafficBatch()
	if !tracker.AckTrafficBatch(legacyBatch.ID) {
		t.Fatal("ack legacy batch failed")
	}
	afterLegacyAck := tracker.ClientRuntimeSummarySnapshot([]uint64{43}, "bob")
	if afterLegacyAck.Clients[0].Ambiguous {
		t.Fatal("new legacy traffic stayed ambiguous after ACK")
	}
}
