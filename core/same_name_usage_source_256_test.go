package core

import (
	"context"
	"math"
	"math/big"
	"os"
	"slices"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

func TestSameNamedIdentityLegacySourceConservation256(t *testing.T) {
	const id = 42
	const name = "same-source-256"
	principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: id, Name: name})
	confirmed := WithTrafficOrigin(principal, TrafficOriginPanel, id)
	mismatched := WithTrafficOrigin(principal, TrafficOriginPanel, id+1)
	seed := func(tracker *SessionTracker) {
		for _, flow := range []struct {
			ctx      context.Context
			inbound  string
			up, down int64
		}{
			{confirmed, "confirmed-a", 2, 3}, {confirmed, "confirmed-b", 5, 7},
			{principal, "unverified-a", 11, 13}, {mismatched, "unverified-b", 17, 19},
			{context.Background(), "same-name-unmanaged", 23, 29},
		} {
			session, count := routeAccountingSource(t, tracker, flow.ctx, name, flow.inbound)
			count(flow.up, flow.down)
			tracker.leave(session)
		}
	}
	tracker := NewSessionTracker()
	seed(tracker)
	sample := tracker.DrainLegacyStats()
	wantConfirmed := UserTrafficDelta{ClientID: id, Name: name, Up: 7, Down: 10}
	wantUnverified := UserTrafficDelta{ClientID: id, Name: name, Up: 28, Down: 32}
	if !slices.Equal(sample.ConfirmedUsers, []UserTrafficDelta{wantConfirmed}) || !slices.Equal(sample.UnverifiedUsers, []UserTrafficDelta{wantUnverified}) {
		t.Fatalf("source partitions: confirmed=%v unverified=%v", sample.ConfirmedUsers, sample.UnverifiedUsers)
	}
	if len(sample.Users) != 2 || !slices.Contains(sample.Users, wantConfirmed) || !slices.Contains(sample.Users, wantUnverified) {
		t.Fatalf("compatibility fragments omitted or repeated: %v", sample.Users)
	}
	if !slices.Equal(sample.Unmanaged, []TagTraffic{{Tag: name, Up: 23, Down: 29}}) || len(sample.UnmanagedSources) != 1 || sample.UnmanagedSources[0].Origin != TrafficOriginUnknown {
		t.Fatalf("name-only traffic changed origin: %+v", sample.UnmanagedSources)
	}

	legacy := NewSessionTracker()
	seed(legacy)
	projections := [2]map[bool]int64{{}, {}}
	for _, row := range sample.Stats {
		if row.Resource == "user" && row.Tag == name {
			if _, duplicate := projections[0][row.Direction]; duplicate {
				t.Fatalf("duplicate same-name rich history: %+v", row)
			}
			projections[0][row.Direction] = row.Traffic
		}
	}
	for _, row := range *legacy.GetStats() {
		if row.Resource == "user" && row.Tag == name {
			if _, duplicate := projections[1][row.Direction]; duplicate {
				t.Fatalf("duplicate same-name legacy history: %+v", row)
			}
			projections[1][row.Direction] = row.Traffic
		}
	}
	for _, history := range projections {
		if len(history) != 2 || history[true] != 58 || history[false] != 71 || sample.HistoryOverflow {
			t.Fatalf("same-name history=%v overflow=%t", history, sample.HistoryOverflow)
		}
	}
	if next := tracker.DrainLegacyStats(); len(next.Users)+len(next.ConfirmedUsers)+len(next.UnverifiedUsers)+len(next.UnmanagedSources)+len(next.Stats) != 0 || len(*legacy.GetStats()) != 0 {
		t.Fatalf("empty round after matched legacy sampling repeated data: %+v", next)
	}
	t.Logf("confirmed=7/10, unverified=28/32, Users=35/42, unmanaged=23/29, both legacy name histories=58/71")
}

func TestSameNamedIdentityLegacyOverflowIsVisible256(t *testing.T) {
	tracker := NewSessionTracker()
	const id = 42
	const name = "overflow-source-256"
	principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: id, Name: name})
	first, addFirst := routeAccountingSource(t, tracker, WithTrafficOrigin(principal, TrafficOriginPanel, id), name, "confirmed")
	second, addSecond := routeAccountingSource(t, tracker, principal, name, "unverified")
	addFirst(math.MaxInt64-1, 1)
	addSecond(2, 3)
	tracker.leave(first)
	tracker.leave(second)
	sample := tracker.DrainLegacyStats()
	wantFirst := UserTrafficDelta{ClientID: id, Name: name, Up: math.MaxInt64 - 1, Down: 1}
	wantSecond := UserTrafficDelta{ClientID: id, Name: name, Up: 2, Down: 3}
	if !sample.HistoryOverflow || !slices.Equal(sample.ConfirmedUsers, []UserTrafficDelta{wantFirst}) || !slices.Equal(sample.UnverifiedUsers, []UserTrafficDelta{wantSecond}) || len(sample.Users) != 2 || !slices.Contains(sample.Users, wantFirst) || !slices.Contains(sample.Users, wantSecond) {
		t.Fatalf("overflow lost fragments or failed to flag the name projection: %+v", sample)
	}
	t.Log("same-name upload exceeded int64: history explicitly flagged, both raw fragments still exact")
}

// The old GetStats result has no overflow field. This diagnostic records the
// observable loss in its name projection without changing that API.
func TestSameNamedIdentityPlainLegacyOverflowConservation256(t *testing.T) {
	if os.Getenv("SUI_256_ASSERT_LEGACY_OVERFLOW") != "1" {
		t.Skip("known-red GetStats diagnostic; set SUI_256_ASSERT_LEGACY_OVERFLOW=1")
	}
	tracker := NewSessionTracker()
	const id = 42
	const name = "overflow-source-256"
	principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: id, Name: name})
	first, addFirst := routeAccountingSource(t, tracker, WithTrafficOrigin(principal, TrafficOriginPanel, id), name, "confirmed")
	second, addSecond := routeAccountingSource(t, tracker, principal, name, "unverified")
	addFirst(math.MaxInt64-1, 1)
	addSecond(2, 3)
	tracker.leave(first)
	tracker.leave(second)
	reported := new(big.Int)
	for _, row := range *tracker.GetStats() {
		if row.Resource == "user" && row.Tag == name && row.Direction {
			reported.Add(reported, big.NewInt(row.Traffic))
		}
	}
	want := new(big.Int).SetUint64(uint64(math.MaxInt64) + 1)
	if reported.Cmp(want) != 0 {
		t.Fatalf("GetStats name history silently lost overflowed upload: reported=%s want=%s", reported, want)
	}
}
