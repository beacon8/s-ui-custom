package core

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	N "github.com/sagernet/sing/common/network"
)

func routeAccountingSource(t *testing.T, tracker *SessionTracker, ctx context.Context, name, inbound string) (*Session, func(int64, int64)) {
	t.Helper()
	meta := testSessionMetadata(name, "")
	meta.Inbound, meta.RouteOutbound = inbound, "direct"
	session, reads, writes := tracker.newSessionWithContext(ctx, meta, nil, nil, N.NetworkTCP)
	if session == nil {
		t.Fatal("synthetic admission failed")
	}
	return session, func(up, down int64) {
		for _, counter := range reads {
			counter.Add(up)
		}
		for _, counter := range writes {
			counter.Add(down)
		}
	}
}

func TestLegacyDrainRetainsUnmanagedSourcesAfterClose(t *testing.T) {
	tracker := NewSessionTracker()
	ctx := context.Background()
	name := "shared"
	oldGeneration := identity.NewAuthGeneration("in-a")
	old := identity.WithPrincipal(ctx, (identity.Principal{Name: name}).WithAuthGeneration(oldGeneration))
	oldSession, oldWrite := routeAccountingSource(t, tracker, old, name, "in-a")
	oldWrite(2, 3)
	tracker.leave(oldSession)
	oldGeneration.Retire()

	newGeneration := identity.NewAuthGeneration("in-a")
	fresh := identity.WithPrincipal(ctx, (identity.Principal{Name: name}).WithAuthGeneration(newGeneration))
	newSession, newWrite := routeAccountingSource(t, tracker, fresh, name, "in-a")
	newWrite(5, 7)
	tracker.leave(newSession)

	otherSession, otherWrite := routeAccountingSource(t, tracker, ctx, name, "in-b")
	otherWrite(11, 13)
	tracker.leave(otherSession)
	staticSession, staticWrite := routeAccountingSource(t, tracker, WithTrafficOrigin(fresh, TrafficOriginStatic, 0), name, "in-a")
	staticWrite(17, 19)
	tracker.leave(staticSession)

	claimed := identity.WithPrincipal(ctx, identity.Principal{ClientID: 42, Name: name})
	confirmedSession, confirmedWrite := routeAccountingSource(t, tracker, WithTrafficOrigin(claimed, TrafficOriginPanel, 42), name, "in-a")
	confirmedWrite(23, 29)
	tracker.leave(confirmedSession)
	claimedSession, claimedWrite := routeAccountingSource(t, tracker, WithTrafficOrigin(claimed, TrafficOriginPanel, 99), name, "in-a")
	claimedWrite(31, 37)
	tracker.leave(claimedSession)
	// Positive ID claims still exist in old auth adapters. Trusted static
	// evidence wins for billing, while the connection identity stays intact.
	conflictSession, conflictWrite := routeAccountingSource(t, tracker, WithTrafficOrigin(claimed, TrafficOriginStatic, 0), name, "in-b")
	if conflictSession.ClientID != 42 {
		t.Fatal("accounting changed the authenticated session identity")
	}
	conflictWrite(41, 43)
	tracker.leave(conflictSession)
	panelSession, panelWrite := routeAccountingSource(t, tracker, WithTrafficOrigin(ctx, TrafficOriginPanel, 0), name, "in-b")
	panelWrite(47, 53)
	tracker.leave(panelSession)

	tracker.users[name].read.Add(59)
	tracker.users[name].write.Add(61)
	tracker.access.Lock()
	legacyUnmanaged := tracker.loadOrCreateCounter(tracker.unmanaged, name)
	legacyUnmanaged.read.Add(73)
	legacyUnmanaged.write.Add(79)
	tracker.access.Unlock()
	anonSession, anonWrite := routeAccountingSource(t, tracker, ctx, "", "in-c")
	anonWrite(67, 71)
	tracker.leave(anonSession)

	sample := tracker.DrainLegacyStats()
	wantConfirmed := UserTrafficDelta{ClientID: 42, Name: name, Up: 23, Down: 29}
	wantUnverified := UserTrafficDelta{ClientID: 42, Name: name, Up: 31, Down: 37}
	if len(sample.Users) != 2 || !slices.Contains(sample.Users, wantConfirmed) || !slices.Contains(sample.Users, wantUnverified) ||
		!slices.Equal(sample.ConfirmedUsers, []UserTrafficDelta{wantConfirmed}) || !slices.Equal(sample.UnverifiedUsers, []UserTrafficDelta{wantUnverified}) {
		t.Fatalf("managed compatibility or proof partition: %+v", sample)
	}
	wantSources := map[int64]UnmanagedTrafficSource{
		2:  {TagTraffic: TagTraffic{Tag: name, Up: 2, Down: 3}, Inbound: "in-a", Origin: TrafficOriginUnknown, HasPrincipal: true},
		5:  {TagTraffic: TagTraffic{Tag: name, Up: 5, Down: 7}, Inbound: "in-a", Origin: TrafficOriginUnknown, HasPrincipal: true},
		11: {TagTraffic: TagTraffic{Tag: name, Up: 11, Down: 13}, Inbound: "in-b", Origin: TrafficOriginUnknown},
		17: {TagTraffic: TagTraffic{Tag: name, Up: 17, Down: 19}, Inbound: "in-a", Origin: TrafficOriginStatic, HasPrincipal: true},
		41: {TagTraffic: TagTraffic{Tag: name, Up: 41, Down: 43}, Inbound: "in-b", Origin: TrafficOriginStatic, HasPrincipal: true},
		47: {TagTraffic: TagTraffic{Tag: name, Up: 47, Down: 53}, Inbound: "in-b", Origin: TrafficOriginPanel},
		59: {TagTraffic: TagTraffic{Tag: name, Up: 59, Down: 61}, Origin: TrafficOriginUnknown},
		73: {TagTraffic: TagTraffic{Tag: name, Up: 73, Down: 79}, Origin: TrafficOriginUnknown},
		67: {TagTraffic: TagTraffic{Up: 67, Down: 71}, Inbound: "in-c", Origin: TrafficOriginUnknown},
	}
	ids := make(map[int64]uint64)
	for _, row := range sample.UnmanagedSources {
		id := row.SourceID
		if (row.Up == 59 || row.Up == 73) != (id == 0) {
			t.Fatalf("unexpected opaque source ID: %+v", row)
		}
		ids[row.Up] = id
		row.SourceID = 0
		if row != wantSources[row.Up] {
			t.Fatalf("source %+v want %+v", row, wantSources[row.Up])
		}
		delete(wantSources, row.Up)
	}
	if len(wantSources) != 0 || len(sample.Unmanaged) != 8 || ids[2] == ids[5] || ids[2] == ids[11] {
		t.Fatalf("missing or conflated sources: missing=%v compat=%v ids=%v", wantSources, sample.Unmanaged, ids)
	}
	var history UserTraffic
	for _, row := range sample.Stats {
		if row.Resource == "user" && row.Tag == name {
			if row.Direction {
				history.Up += row.Traffic
			} else {
				history.Down += row.Traffic
			}
		}
	}
	if history != (UserTraffic{Up: 309, Down: 344}) || sample.HistoryOverflow {
		t.Fatalf("history projection = %+v overflow=%t", history, sample.HistoryOverflow)
	}
	if next := tracker.DrainLegacyStats(); len(next.Stats)+len(next.Users)+len(next.UnmanagedSources) != 0 {
		t.Fatalf("empty round repeated traffic: %+v", next)
	}
	oldWrite(4, 6) // an operation that finishes after the connection was detached
	late := tracker.DrainLegacyStats()
	if len(late.UnmanagedSources) != 1 || late.UnmanagedSources[0].SourceID != ids[2] || late.UnmanagedSources[0].Up != 4 || late.UnmanagedSources[0].Down != 6 {
		t.Fatalf("late bytes lost or attached to the rebuilt generation: %+v", late.UnmanagedSources)
	}
}

func TestUnmanagedSourcesShareLegacyAndBatchWatermarks(t *testing.T) {
	tracker := NewSessionTracker()
	_, unknown := routeAccountingSource(t, tracker, context.Background(), "shared", "in-a")
	_, static := routeAccountingSource(t, tracker, WithTrafficOrigin(context.Background(), TrafficOriginStatic, 0), "shared", "in-b")
	unknown(2, 3)
	if first := tracker.DrainLegacyStats(); len(first.UnmanagedSources) != 1 || first.UnmanagedSources[0].Up != 2 || len(*tracker.GetStats()) != 0 {
		t.Fatalf("rich and old drain conflict: %+v", first)
	}
	static(5, 7)
	var legacy UserTraffic
	for _, row := range *tracker.GetStats() {
		if row.Resource == "user" && row.Tag == "shared" {
			if row.Direction {
				legacy.Up = row.Traffic
			} else {
				legacy.Down = row.Traffic
			}
		}
	}
	if legacy != (UserTraffic{Up: 5, Down: 7}) || len(tracker.DrainLegacyStats().UnmanagedSources) != 0 {
		t.Fatalf("old drain did not consume exactly one source window: %+v", legacy)
	}
	unknown(11, 13)
	static(17, 19)
	batch := tracker.ReadTrafficBatch()
	if len(batch.Users) != 0 || !slices.Equal(batch.Unmanaged, []TagTraffic{{Tag: "shared", Up: 28, Down: 32}}) {
		t.Fatalf("batch repeated legacy deltas or billed unmanaged bytes: %+v", batch)
	}
	unknown(23, 29)
	if next := tracker.DrainLegacyStats(); len(next.Stats)+len(next.Users)+len(next.UnmanagedSources) != 0 || len(*tracker.GetStats()) != 0 {
		t.Fatalf("legacy mode consumed pending batch: %+v", next)
	}
	if retry := tracker.ReadTrafficBatch(); !reflect.DeepEqual(retry, batch) || !tracker.AckTrafficBatch(batch.ID) || tracker.AckTrafficBatch(batch.ID) {
		t.Fatalf("batch retry or ACK changed the pending watermark: %+v", retry)
	}
	if next := tracker.ReadTrafficBatch(); !slices.Equal(next.Unmanaged, []TagTraffic{{Tag: "shared", Up: 23, Down: 29}}) || len(next.Users) != 0 {
		t.Fatalf("next batch swallowed or repeated a source delta: %+v", next)
	}
}
