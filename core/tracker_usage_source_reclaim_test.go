package core

import (
	"context"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
)

func createUnmanagedRebuild(t *testing.T, tracker *SessionTracker, name, inbound string, up, down int64) {
	t.Helper()
	gen := identity.NewAuthGeneration(inbound)
	ctx := identity.WithPrincipal(context.Background(), (identity.Principal{Name: name}).WithAuthGeneration(gen))
	session, write := routeAccountingSource(t, tracker, ctx, name, inbound)
	write(up, down)
	tracker.leave(session)
	gen.Retire()
}

func totalUnmanagedSourceEntries(tracker *SessionTracker) int {
	tracker.access.Lock()
	defer tracker.access.Unlock()
	total := 0
	for _, sources := range tracker.unmanagedSources {
		total += len(sources)
	}
	return total
}

func waitUnmanagedFinalizers(t *testing.T, tracker *SessionTracker) {
	t.Helper()
	runtime.GC()
	deadline := time.Now().Add(2 * time.Second)
	for {
		tracker.access.Lock()
		holders := 0
		for _, sources := range tracker.unmanagedSources {
			for _, entry := range sources {
				holders += entry.holders
			}
		}
		tracker.access.Unlock()
		if holders == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %d source holder finalizers", holders)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestUnmanagedSourceRebuildAndEmptyRoundCost(t *testing.T) {
	const rebuilds = 512
	tracker := NewSessionTracker()
	var history UserTraffic
	for i := 0; i < rebuilds; i++ {
		createUnmanagedRebuild(t, tracker, "shared", "in-a", 4, 6)
		sample := tracker.DrainLegacyStats()
		for _, row := range sample.Stats {
			if row.Resource == "user" && row.Tag == "shared" {
				if row.Direction {
					history.Up += row.Traffic
				} else {
					history.Down += row.Traffic
				}
			}
		}
	}
	if history != (UserTraffic{Up: rebuilds * 4, Down: rebuilds * 6}) {
		t.Fatalf("history = %+v", history)
	}
	before := totalUnmanagedSourceEntries(tracker)
	waitUnmanagedFinalizers(t, tracker)
	if sample := tracker.DrainLegacyStats(); len(sample.Stats)+len(sample.Users)+len(sample.Unmanaged)+len(sample.UnmanagedSources) != 0 {
		t.Fatalf("post-GC empty round was not empty: %+v", sample)
	}
	after := totalUnmanagedSourceEntries(tracker)
	if after != 0 {
		t.Fatalf("completed sources retained after GC+drain: before=%d after=%d", before, after)
	}
	for _, users := range [][]string{{"shared"}, nil} {
		if got := tracker.UserSpeedSnapshot(users).Users["shared"]; got != history {
			t.Errorf("cumulative traffic after reclaim, filter %v = %+v, want %+v", users, got, history)
		}
	}
	const rounds = 200
	for i := 0; i < rounds; i++ {
		if sample := tracker.DrainLegacyStats(); len(sample.Stats)+len(sample.Users)+len(sample.Unmanaged)+len(sample.UnmanagedSources) != 0 {
			t.Fatalf("empty round %d repeated traffic: %+v", i, sample)
		}
	}
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"shared": 42})
	tracker.SetIdentityRegistry(registry)
	for _, users := range [][]string{{"shared"}, nil} {
		if got := tracker.UserSpeedSnapshot(users).Users["shared"]; got != (UserTraffic{}) {
			t.Errorf("managed same-name traffic, filter %v = %+v, want zero", users, got)
		}
	}
	if got := tracker.ClientRuntimeSummarySnapshot([]uint64{42}, "shared").Clients[0]; got.Online || got.Ambiguous || got.Connections != 0 {
		t.Errorf("completed source reported as current activity: %+v", got)
	}
	t.Logf("rebuilds=%d before_gc=%d after_reclaim=%d empty_rounds=%d", rebuilds, before, after, rounds)
}

func TestUnmanagedSourcesKeepLateWriterAcrossGCAndReclaimAfterDrop(t *testing.T) {
	tracker := NewSessionTracker()
	name := "shared"
	gen := identity.NewAuthGeneration("in-a")
	ctx := identity.WithPrincipal(context.Background(), (identity.Principal{Name: name}).WithAuthGeneration(gen))
	session, lateWrite := routeAccountingSource(t, tracker, ctx, name, "in-a")
	lateWrite(2, 3)
	tracker.leave(session)
	gen.Retire()
	first := tracker.DrainLegacyStats()
	if len(first.UnmanagedSources) != 1 {
		t.Fatalf("first source = %+v", first.UnmanagedSources)
	}
	sourceID := first.UnmanagedSources[0].SourceID
	if sample := tracker.DrainLegacyStats(); len(sample.UnmanagedSources) != 0 {
		t.Fatalf("empty round = %+v", sample)
	}
	session = nil
	runtime.GC()
	runtime.GC()
	// The closure still owns the counter pointers: GC must not reclaim them.
	lateWrite(4, 6)
	late := tracker.DrainLegacyStats()
	if len(late.UnmanagedSources) != 1 || late.UnmanagedSources[0].SourceID != sourceID ||
		late.UnmanagedSources[0].Up != 4 || late.UnmanagedSources[0].Down != 6 {
		t.Fatalf("late write lost or conflated: %+v want SourceID %d 4/6", late.UnmanagedSources, sourceID)
	}
	lateWrite = nil
	waitUnmanagedFinalizers(t, tracker)
	if sample := tracker.DrainLegacyStats(); len(sample.UnmanagedSources) != 0 {
		t.Fatalf("empty round after drop = %+v", sample)
	}
	if got := totalUnmanagedSourceEntries(tracker); got != 0 {
		t.Fatalf("late writer source retained after drop: %d", got)
	}

	// A write that lands after a completed drain, followed by dropping the
	// only writer and GC before the next drain, must still be retained.
	gen2 := identity.NewAuthGeneration("in-a")
	ctx2 := identity.WithPrincipal(context.Background(), (identity.Principal{Name: name}).WithAuthGeneration(gen2))
	session2, late2 := routeAccountingSource(t, tracker, ctx2, name, "in-a")
	late2(2, 3)
	tracker.leave(session2)
	gen2.Retire()
	if sample := tracker.DrainLegacyStats(); len(sample.UnmanagedSources) != 1 {
		t.Fatalf("second source = %+v", sample.UnmanagedSources)
	}
	late2(5, 7)
	late2 = nil
	session2 = nil
	waitUnmanagedFinalizers(t, tracker)
	afterDrop := tracker.DrainLegacyStats()
	if len(afterDrop.UnmanagedSources) != 1 || afterDrop.UnmanagedSources[0].Up != 5 || afterDrop.UnmanagedSources[0].Down != 7 {
		t.Fatalf("late write dropped after writer GC: %+v", afterDrop.UnmanagedSources)
	}
	if sample := tracker.DrainLegacyStats(); len(sample.UnmanagedSources) != 0 {
		t.Fatalf("empty round after second source = %+v", sample)
	}
	if got := totalUnmanagedSourceEntries(tracker); got != 0 {
		t.Fatalf("second source retained after drop: %d", got)
	}
}

func TestUnmanagedSourcesRetainPendingThroughUnackedBatchAcrossGC(t *testing.T) {
	tracker := NewSessionTracker()
	gen := identity.NewAuthGeneration("in-a")
	ctx := identity.WithPrincipal(context.Background(), (identity.Principal{Name: "shared"}).WithAuthGeneration(gen))
	session, write := routeAccountingSource(t, tracker, ctx, "shared", "in-a")
	write(5, 7)
	tracker.leave(session)
	gen.Retire()
	session = nil
	write = nil
	// No writer or live session remains, but bytes are unacknowledged.
	waitUnmanagedFinalizers(t, tracker)
	if got := totalUnmanagedSourceEntries(tracker); got != 1 {
		t.Fatalf("pending source collected before drain: %d", got)
	}
	batch := tracker.ReadTrafficBatch()
	if len(batch.Unmanaged) != 1 || batch.Unmanaged[0].Up != 5 || batch.Unmanaged[0].Down != 7 {
		t.Fatalf("pending batch lost bytes after GC: %+v", batch)
	}
	// Another source arrives while the first batch is still unacknowledged.
	gen2 := identity.NewAuthGeneration("in-b")
	ctx2 := identity.WithPrincipal(context.Background(), (identity.Principal{Name: "shared"}).WithAuthGeneration(gen2))
	session2, write2 := routeAccountingSource(t, tracker, ctx2, "shared", "in-b")
	write2(1, 2)
	tracker.leave(session2)
	gen2.Retire()
	runtime.GC()
	runtime.GC()
	write2(3, 4)
	if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.Unmanaged[0].Up != 5 || pending.Unmanaged[0].Down != 7 {
		t.Fatalf("pending batch changed before ACK: %+v ok=%t", pending, ok)
	}
	if !tracker.AckTrafficBatch(batch.ID) || tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("batch ACK contract changed")
	}
	next := tracker.ReadTrafficBatch()
	if len(next.Users) != 0 || len(next.Unmanaged) != 1 || next.Unmanaged[0].Up != 4 || next.Unmanaged[0].Down != 6 {
		t.Fatalf("post-ACK batch = %+v", next)
	}
	if !tracker.AckTrafficBatch(next.ID) {
		t.Fatal("second ACK rejected")
	}
	write2 = nil
	session2 = nil
	waitUnmanagedFinalizers(t, tracker)
	if final := tracker.ReadTrafficBatch(); len(final.Users)+len(final.Unmanaged) != 0 {
		t.Fatalf("final batch repeated traffic: %+v", final)
	}
	if got := totalUnmanagedSourceEntries(tracker); got != 0 {
		t.Fatalf("acked sources retained: %d", got)
	}
}

func TestUnmanagedSourcesKeepBareWriterThroughReadAndAck(t *testing.T) {
	tracker := NewSessionTracker()
	meta := testSessionMetadata("shared", "")
	meta.Inbound = "in-a"
	session, reads, writes := tracker.newSession(meta, nil, nil, "tcp")
	if session == nil {
		t.Fatal("synthetic admission failed")
	}
	source := tracker.unmanagedSourceCounterLocked("shared", unmanagedSourceKey{inbound: "in-a", origin: TrafficOriginUnknown})
	up, down := source.read, source.write
	reads[0].Add(2)
	writes[0].Add(3)
	up.Add(2)
	down.Add(3)
	tracker.leave(session)
	first := tracker.ReadTrafficBatch()
	wantFirst := []TagTraffic{{Tag: "shared", Up: 2, Down: 3}}
	if !reflect.DeepEqual(first.Unmanaged, wantFirst) {
		t.Fatalf("first batch = %+v", first)
	}
	// Only the actual accounting pointers survive the GC before ACK.
	runtime.GC()
	runtime.GC()
	if !tracker.AckTrafficBatch(first.ID) || tracker.AckTrafficBatch(first.ID) {
		t.Fatal("first batch ACK contract changed")
	}
	up.Add(5)
	down.Add(7)
	for _, users := range [][]string{{"shared"}, nil} {
		if got := tracker.UserSpeedSnapshot(users).Users["shared"]; got != (UserTraffic{Up: 7, Down: 10}) {
			t.Errorf("after late bare write, filter %v = %+v, want 7/10", users, got)
		}
	}
	// The last writes have not been observed by an accounting reader. Hold
	// the tracker lock so GC can clear the weak pointer before the finalizer
	// can merge those writes. The cumulative view must retain its last value.
	up.Add(11)
	down.Add(13)
	func() {
		tracker.access.Lock()
		defer tracker.access.Unlock()
		runtime.GC()
		entry := tracker.unmanagedSources["shared"][unmanagedSourceKey{inbound: "in-a", origin: TrafficOriginUnknown}]
		if entry == nil || entry.current.Value() != nil || entry.holders != 1 {
			t.Fatal("did not reach the interval between weak clearing and finalization")
		}
		if got := tracker.unmanagedTrafficLocked("shared"); got != (UserTraffic{Up: 7, Down: 10}) {
			t.Fatalf("cumulative traffic during finalization = %+v, want 7/10", got)
		}
	}()
	waitUnmanagedFinalizers(t, tracker)
	next := tracker.ReadTrafficBatch()
	if want := []TagTraffic{{Tag: "shared", Up: 16, Down: 20}}; !reflect.DeepEqual(next.Unmanaged, want) {
		t.Fatalf("late batch = %+v, want %+v", next, want)
	}
	if !tracker.AckTrafficBatch(next.ID) || len(tracker.ReadTrafficBatch().Unmanaged) != 0 {
		t.Fatal("late batch was not acknowledged exactly once")
	}
	if got := totalUnmanagedSourceEntries(tracker); got != 0 {
		t.Fatalf("late source retained after ACK: %d", got)
	}
	for _, users := range [][]string{{"shared"}, nil} {
		if got := tracker.UserSpeedSnapshot(users).Users["shared"]; got != (UserTraffic{Up: 18, Down: 23}) {
			t.Errorf("after reclaim, filter %v = %+v, want 18/23", users, got)
		}
	}
}

func TestUnmanagedSourcesConcurrentRebuildSamplingAndReclaim(t *testing.T) {
	tracker := NewSessionTracker()
	const workers = 16
	const perWorker = 8
	type totals struct{ up, down int64 }
	byInbound := make(map[string]totals)
	seenSourceID := make(map[uint64]string)
	var mu sync.Mutex
	addSample := func(sample LegacyStatsSample) {
		for _, row := range sample.UnmanagedSources {
			if row.Tag != "shared" {
				t.Errorf("unexpected tag %q", row.Tag)
				continue
			}
			mu.Lock()
			if old, ok := seenSourceID[row.SourceID]; ok && old != row.Inbound {
				t.Errorf("source %d mixed inbounds %s/%s", row.SourceID, old, row.Inbound)
			}
			seenSourceID[row.SourceID] = row.Inbound
			value := byInbound[row.Inbound]
			value.up += row.Up
			value.down += row.Down
			byInbound[row.Inbound] = value
			mu.Unlock()
		}
	}
	var writers sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < workers; w++ {
		w := w
		writers.Add(1)
		go func() {
			defer writers.Done()
			<-start
			for i := 0; i < perWorker; i++ {
				inbound := "in-a"
				if (w+i)%2 == 1 {
					inbound = "in-b"
				}
				gen := identity.NewAuthGeneration(inbound)
				ctx := identity.WithPrincipal(context.Background(), (identity.Principal{Name: "shared"}).WithAuthGeneration(gen))
				session, write := routeAccountingSource(t, tracker, ctx, "shared", inbound)
				write(4, 6)
				tracker.leave(session)
				gen.Retire()
			}
		}()
	}
	stop := make(chan struct{})
	var sampler sync.WaitGroup
	sampler.Add(1)
	go func() {
		defer sampler.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			addSample(tracker.DrainLegacyStats())
			_ = tracker.UserSpeedSnapshot([]string{"shared"})
			runtime.Gosched()
		}
	}()
	close(start)
	writers.Wait()
	close(stop)
	sampler.Wait()
	waitUnmanagedFinalizers(t, tracker)
	for {
		sample := tracker.DrainLegacyStats()
		if len(sample.Stats)+len(sample.Users)+len(sample.Unmanaged)+len(sample.UnmanagedSources) == 0 {
			break
		}
		addSample(sample)
	}
	if sample := tracker.DrainLegacyStats(); len(sample.Stats)+len(sample.UnmanagedSources) != 0 {
		t.Fatalf("post-GC drain repeated traffic: %+v", sample)
	}
	if got := totalUnmanagedSourceEntries(tracker); got != 0 {
		t.Fatalf("concurrent sources retained: %d", got)
	}
	wantUp, wantDown := int64(workers*perWorker*4), int64(workers*perWorker*6)
	var gotUp, gotDown int64
	for _, value := range byInbound {
		gotUp += value.up
		gotDown += value.down
	}
	if gotUp != wantUp || gotDown != wantDown {
		t.Fatalf("concurrent totals = %d/%d want %d/%d byInbound=%+v", gotUp, gotDown, wantUp, wantDown, byInbound)
	}
	if len(seenSourceID) != workers*perWorker {
		t.Fatalf("source IDs = %d want %d", len(seenSourceID), workers*perWorker)
	}
	t.Logf("concurrent sources=%d", len(seenSourceID))
}
