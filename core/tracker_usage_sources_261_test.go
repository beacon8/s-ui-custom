package core

import (
	"context"
	"math"
	"slices"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

func TestExplicitTrafficBatchSourceWatermarks261(t *testing.T) {
	tracker := NewSessionTracker()
	principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "same"})
	panel := WithTrafficOrigin(principal, TrafficOriginPanel, 42)
	verified, addVerified := routeAccountingSource(t, tracker, panel, "same", "panel")
	defer tracker.leave(verified)
	unverified, addUnverified := routeAccountingSource(t, tracker, principal, "same", "unknown")
	defer tracker.leave(unverified)
	anon, addAnonymous := routeAccountingSource(t, tracker, context.Background(), "", "anon")
	defer tracker.leave(anon)
	addVerified(7, 10)
	addUnverified(28, 32)
	addAnonymous(23, 29)
	first := tracker.ReadTrafficBatch()
	addVerified(3, 5)
	addUnverified(7, 11)
	addAnonymous(13, 17)
	if again := tracker.ReadTrafficBatch(); again.ID != first.ID || !slices.Equal(again.ConfirmedUsers(), first.ConfirmedUsers()) ||
		!slices.Equal(again.Users, first.Users) || !slices.Equal(again.UserSources.Anonymous, first.UserSources.Anonymous) {
		t.Fatalf("repeat changed the sampled window: %+v", again)
	}
	if !tracker.AckTrafficBatch(first.ID) {
		t.Fatal("cannot ACK first batch")
	}
	tail := tracker.ReadTrafficBatch()
	if !slices.Equal(first.ConfirmedUsers(), []UserTrafficDelta{{ClientID: 42, Name: "same", Up: 7, Down: 10}}) ||
		!slices.Equal(first.UserSources.Anonymous, []TagTraffic{{Up: 23, Down: 29}}) ||
		!slices.Equal(tail.ConfirmedUsers(), []UserTrafficDelta{{ClientID: 42, Name: "same", Up: 3, Down: 5}}) ||
		!slices.Equal(tail.Users, []UserTrafficDelta{{ClientID: 42, Name: "same", Up: 3, Down: 5}, {ClientID: 42, Name: "same", Up: 7, Down: 11}}) ||
		!slices.Equal(tail.UserSources.Anonymous, []TagTraffic{{Up: 13, Down: 17}}) {
		t.Fatalf("first = %+v, tail = %+v", first, tail)
	}
}

func TestExplicitTrafficBatchRejectsWrappedCounters261(t *testing.T) {
	tracker := NewSessionTracker()
	first, addFirst := routeAccountingSource(t, tracker, context.Background(), "same", "first")
	second, addSecond := routeAccountingSource(t, tracker, context.Background(), "same", "second")
	defer tracker.leave(first)
	defer tracker.leave(second)
	addFirst(math.MaxInt64-1, 1)
	addSecond(2, 3)
	batch := tracker.ReadTrafficBatch()
	if !batch.CounterOverflow || !slices.Equal(batch.Unmanaged, []TagTraffic{{Tag: "same", Up: 2, Down: 3}, {Tag: "same", Up: math.MaxInt64 - 1, Down: 1}}) {
		t.Fatalf("overflow lost the original fragments: %+v", batch)
	}
	if tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ACK accepted an overflowed window")
	}
}
