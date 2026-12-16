package core

import (
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

func TestDrainLegacyStatsSeparatesStableAndUnmanagedUsage(t *testing.T) {
	tracker := NewSessionTracker()
	registry := identity.NewRegistry()
	tracker.SetIdentityRegistry(registry)
	send := func(name string, principal *identity.Principal, up, down int) {
		t.Helper()
		client, tracked := trackConnWithIdentity(t, tracker, "in", name, principal)
		defer client.Close()
		defer tracked.Close()
		exchangeTraffic(t, client, tracked, up, down)
	}

	registry.Replace(map[string]uint64{"old": 42})
	old := registry.Principal("old")
	send("old", &old, 5, 7)
	registry.Replace(map[string]uint64{"renamed": 42})
	renamed := registry.Principal("renamed")
	send("renamed", &renamed, 2, 3)
	// Client 42 has left the registry. Its unsampled traffic must retain 42
	// even when the new active client and unmanaged traffic reuse "old".
	registry.Replace(map[string]uint64{"old": 99})
	replacement := registry.Principal("old")
	send("old", &replacement, 11, 13)
	send("old", nil, 17, 19)
	// Include a legacy name-only write as a distinct unmanaged source.
	tracker.users["old"].read.Add(23)
	tracker.users["old"].write.Add(29)

	sample := tracker.DrainLegacyStats()
	wantUsers := []UserTrafficDelta{
		{ClientID: 42, Name: "old", Up: 5, Down: 7},
		{ClientID: 42, Name: "renamed", Up: 2, Down: 3},
		{ClientID: 99, Name: "old", Up: 11, Down: 13},
	}
	if len(sample.Users) != len(wantUsers) {
		t.Fatalf("managed fragments = %+v, want %+v", sample.Users, wantUsers)
	}
	for _, want := range wantUsers {
		if !slices.Contains(sample.Users, want) {
			t.Errorf("managed fragment %+v missing from %+v", want, sample.Users)
		}
	}
	if len(sample.Unmanaged) != 2 || !slices.Contains(sample.Unmanaged, TagTraffic{Tag: "old", Up: 17, Down: 19}) ||
		!slices.Contains(sample.Unmanaged, TagTraffic{Tag: "old", Up: 23, Down: 29}) {
		t.Errorf("unmanaged fragments = %+v", sample.Unmanaged)
	}
	type historyKey struct{ resource, tag string }
	history := make(map[historyKey]UserTraffic)
	for _, row := range sample.Stats {
		key := historyKey{row.Resource, row.Tag}
		value := history[key]
		if row.Direction {
			value.Up += row.Traffic
		} else {
			value.Down += row.Traffic
		}
		history[key] = value
	}
	wantHistory := map[historyKey]UserTraffic{
		{"user", "old"}:        {Up: 56, Down: 68},
		{"user", "renamed"}:    {Up: 2, Down: 3},
		{"inbound", "in"}:      {Up: 35, Down: 42},
		{"outbound", "direct"}: {Up: 35, Down: 42},
	}
	if sample.HistoryOverflow || !reflect.DeepEqual(history, wantHistory) {
		t.Errorf("compatibility history = %+v, want %+v overflow=false", history, wantHistory)
	}
	if tracker.statsBoundarySeq != 1 || tracker.TrafficBatchMode() {
		t.Fatal("legacy sample did not advance the legacy boundary exactly once")
	}
	if next := tracker.DrainLegacyStats(); len(next.Stats)+len(next.Users)+len(next.Unmanaged) != 0 {
		t.Errorf("repeated sample returned old traffic: %+v", next)
	}
}

func TestDrainLegacyStatsSharesWatermarkWithLegacyAndBatch(t *testing.T) {
	tracker := NewSessionTracker()
	counter := crpRateIdentity(t, tracker, 42, "one")
	counter.read.Add(2)
	first := tracker.DrainLegacyStats()
	if len(first.Users) != 1 || first.Users[0].Up != 2 || len(*tracker.GetStats()) != 0 {
		t.Fatalf("first drain = %+v or GetStats redrained it", first)
	}
	counter.read.Add(3)
	if rows := *tracker.GetStats(); len(rows) != 1 || rows[0].Traffic != 3 {
		t.Fatalf("GetStats did not return only its incremental traffic: %+v", rows)
	}
	if next := tracker.DrainLegacyStats(); len(next.Stats)+len(next.Users)+len(next.Unmanaged) != 0 {
		t.Fatalf("new drain repeated GetStats traffic: %+v", next)
	}
	counter.read.Add(5)
	batch := tracker.ReadTrafficBatch()
	if len(batch.Users) != 1 || batch.Users[0].Up != 5 {
		t.Fatalf("first batch repeated legacy traffic: %+v", batch)
	}
	counter.read.Add(7)
	if next := tracker.DrainLegacyStats(); len(next.Stats)+len(next.Users)+len(next.Unmanaged) != 0 {
		t.Fatalf("legacy drain returned traffic in batch mode: %+v", next)
	}
	if pending, ok := tracker.PendingTrafficBatch(); !ok || !reflect.DeepEqual(pending, batch) {
		t.Fatalf("legacy drain altered the pending batch: %+v", pending)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("first batch acknowledgment rejected")
	}
	if next := tracker.ReadTrafficBatch(); len(next.Users) != 1 || next.Users[0].Up != 7 {
		t.Fatalf("legacy drain disturbed traffic added during the batch: %+v", next)
	}
}

func TestDrainLegacyStatsPreservesOverflowingTotalsAsFragments(t *testing.T) {
	tracker := NewSessionTracker()
	// The full display-name total and client 42's sum across names each
	// exceed int64. Their underlying counters still fit separately.
	crpRateIdentity(t, tracker, 42, "shared").read.Store(math.MaxInt64 - 2)
	crpRateIdentity(t, tracker, 42, "renamed").read.Store(3)
	crpRateIdentity(t, tracker, 99, "shared").read.Store(2)
	tracker.loadOrCreateCounter(tracker.unmanaged, "shared").read.Store(1)
	sample := tracker.DrainLegacyStats()
	if !sample.HistoryOverflow {
		t.Error("history projection overflow was not reported")
	}
	want := []UserTrafficDelta{
		{ClientID: 42, Name: "shared", Up: math.MaxInt64 - 2},
		{ClientID: 42, Name: "renamed", Up: 3},
		{ClientID: 99, Name: "shared", Up: 2},
	}
	if len(sample.Users) != len(want) {
		t.Fatalf("usage lost fragments: %+v", sample.Users)
	}
	for _, frag := range want {
		if !slices.Contains(sample.Users, frag) {
			t.Errorf("usage changed fragment %+v in %+v", frag, sample.Users)
		}
	}
	if len(sample.Unmanaged) != 1 || sample.Unmanaged[0] != (TagTraffic{Tag: "shared", Up: 1}) {
		t.Errorf("overflow affected unmanaged traffic: %+v", sample.Unmanaged)
	}
}
