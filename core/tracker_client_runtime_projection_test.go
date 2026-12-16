package core

import (
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
)

func crpCoreWaitNoSessions(t *testing.T, tracker *SessionTracker) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(tracker.Sessions()) == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("tracker sessions did not clear: count=%d", len(tracker.Sessions()))
}

func crpCoreRuntimeByID(snapshot ClientRuntimeSnapshot) map[uint64]ClientRuntime {
	out := make(map[uint64]ClientRuntime, len(snapshot.Clients))
	for _, entry := range snapshot.Clients {
		out[entry.ClientID] = entry
	}
	return out
}

func TestClientRuntimeRecentTrafficProjectionStableIDs(t *testing.T) {
	tracker := NewSessionTracker()
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	p50 := identity.Principal{ClientID: 50, Name: "alice"}

	c42, t42 := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.10:50000", &p42)
	exchangeTraffic(t, c42, t42, 5, 2)
	_ = c42.Close()
	_ = t42.Close()
	c50, t50 := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.11:50000", &p50)
	exchangeTraffic(t, c50, t50, 3, 3)
	_ = c50.Close()
	_ = t50.Close()
	cUnmanaged, tUnmanaged := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.12:50000", nil)
	exchangeTraffic(t, cUnmanaged, tUnmanaged, 7, 7)
	_ = cUnmanaged.Close()
	_ = tUnmanaged.Close()
	crpCoreWaitNoSessions(t, tracker)

	ids := []uint64{42, 50, 99, 777}
	snap := tracker.ClientRuntimeSummarySnapshot(ids)
	if !snap.Running || snap.Instance == "" || snap.SampledAt <= 0 || !snap.ActivityKnown {
		t.Fatalf("legacy summary header running=%v instanceSet=%v sampledAtPositive=%v activityKnown=%v", snap.Running, snap.Instance != "", snap.SampledAt > 0, snap.ActivityKnown)
	}
	byID := crpCoreRuntimeByID(snap)
	if !byID[42].Online || !byID[50].Online || byID[99].Online || byID[777].Online {
		t.Fatalf("pre-cycle online projection 42=%v 50=%v 99=%v 777=%v", byID[42].Online, byID[50].Online, byID[99].Online, byID[777].Online)
	}
	detail := tracker.ClientRuntimeSnapshot(ids)
	if detail.ActivityKnown != snap.ActivityKnown {
		t.Fatalf("detail/summary ActivityKnown mismatch detail=%v summary=%v", detail.ActivityKnown, snap.ActivityKnown)
	}
	detailByID := crpCoreRuntimeByID(detail)
	for _, id := range ids {
		if detailByID[id].Online != byID[id].Online {
			t.Fatalf("detail/summary online mismatch for %d detail=%v summary=%v", id, detailByID[id].Online, byID[id].Online)
		}
	}

	first := tracker.GetStats()
	var up, down int64
	for _, row := range *first {
		if row.Resource != "user" || row.Tag != "alice" {
			continue
		}
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	if up != 15 || down != 12 {
		t.Fatalf("GetStats alice = %d/%d, want 15/12", up, down)
	}
	snap = tracker.ClientRuntimeSummarySnapshot(ids)
	byID = crpCoreRuntimeByID(snap)
	if !snap.ActivityKnown || !byID[42].Online || !byID[50].Online || byID[99].Online || byID[777].Online {
		t.Fatalf("active period projection 42=%v 50=%v 99=%v 777=%v", byID[42].Online, byID[50].Online, byID[99].Online, byID[777].Online)
	}

	second := tracker.GetStats()
	if len(*second) != 0 {
		t.Fatalf("second cycle rows=%d, want 0", len(*second))
	}
	snap = tracker.ClientRuntimeSummarySnapshot(ids)
	byID = crpCoreRuntimeByID(snap)
	for _, id := range ids {
		if byID[id].Online {
			t.Fatalf("empty period projection id %d still online=%v", id, byID[id].Online)
		}
	}

	// A closed session whose traffic is drained in the current normal period is
	// online for that period; the following empty period clears it.
	p99 := identity.Principal{ClientID: 99, Name: "alice"}
	c99, t99 := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.20:50000", &p99)
	exchangeTraffic(t, c99, t99, 1, 1)
	_ = c99.Close()
	_ = t99.Close()
	crpCoreWaitNoSessions(t, tracker)
	_ = tracker.GetStats()
	snap = tracker.ClientRuntimeSummarySnapshot([]uint64{42, 99})
	byID = crpCoreRuntimeByID(snap)
	if !byID[99].Online || byID[42].Online {
		t.Fatalf("post-drain projection 42=%v 99=%v", byID[42].Online, byID[99].Online)
	}
	_ = tracker.GetStats()
	snap = tracker.ClientRuntimeSummarySnapshot([]uint64{42, 99})
	byID = crpCoreRuntimeByID(snap)
	if byID[99].Online {
		t.Fatalf("next empty period kept id99 online=%v", byID[99].Online)
	}

	// Batch mode has no second publication: live connections still prove
	// online, but ActivityKnown is false and disconnected rows cannot be
	// mistaken for trusted offline by callers.
	c99b, t99b := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.21:50000", &p99)
	exchangeTraffic(t, c99b, t99b, 2, 1)
	batch := tracker.ReadTrafficBatch()
	pendingBefore, ok := tracker.PendingTrafficBatch()
	if !ok || pendingBefore.ID != batch.ID {
		t.Fatalf("batch not pending ok=%v idMatch=%v", ok, pendingBefore.ID == batch.ID)
	}
	snap = tracker.ClientRuntimeSummarySnapshot([]uint64{42, 99})
	if snap.ActivityKnown {
		t.Fatalf("batch mode activityKnown=%v, want false", snap.ActivityKnown)
	}
	byID = crpCoreRuntimeByID(snap)
	if !byID[99].Online || byID[42].Online {
		t.Fatalf("batch live projection 42=%v 99=%v", byID[42].Online, byID[99].Online)
	}
	pendingAfter, ok := tracker.PendingTrafficBatch()
	if !ok || pendingAfter.ID != pendingBefore.ID || pendingAfter.Instance != pendingBefore.Instance || len(pendingAfter.Users) != len(pendingBefore.Users) {
		t.Fatalf("summary snapshot disturbed pending batch ok=%v idMatch=%v instanceMatch=%v usersMatch=%v", ok, pendingAfter.ID == pendingBefore.ID, pendingAfter.Instance == pendingBefore.Instance, len(pendingAfter.Users) == len(pendingBefore.Users))
	}
	_ = c99b.Close()
	_ = t99b.Close()
	crpCoreWaitNoSessions(t, tracker)
	snap = tracker.ClientRuntimeSummarySnapshot([]uint64{99})
	byID = crpCoreRuntimeByID(snap)
	if snap.ActivityKnown || byID[99].Online {
		t.Fatalf("batch disconnected projection online=%v activityKnown=%v", byID[99].Online, snap.ActivityKnown)
	}
	if rows := *tracker.GetStats(); len(rows) != 0 {
		t.Fatalf("GetStats consumed batch mode rows=%d", len(rows))
	}
}
