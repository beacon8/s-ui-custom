package core

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

// The runtime serializes finalizers. Park its goroutine independently of the
// tracker lock so weak references can clear while the drain and sampling run.
func parkTrafficSourceFinalizers(t *testing.T) func() {
	t.Helper()
	started, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	func() {
		obj := new([64]byte)
		runtime.SetFinalizer(obj, func(*[64]byte) {
			close(started)
			<-resume
		})
	}()
	runtime.GC()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("could not park the finalizer goroutine")
	}
	return release
}

func checkFinalUnmanagedSample(t *testing.T, tracker *SessionTracker, mode string, sourceID uint64, up, down int64) {
	t.Helper()
	var want []TagTraffic
	if up > 0 || down > 0 {
		want = []TagTraffic{{Tag: "shared", Up: up, Down: down}}
	}
	if mode == "default" {
		got := tracker.DrainLegacyStats()
		if !reflect.DeepEqual(got.Unmanaged, want) {
			t.Fatalf("final sample unmanaged = %+v, want %+v", got.Unmanaged, want)
		}
		if len(want) > 0 && (len(got.UnmanagedSources) != 1 || got.UnmanagedSources[0].SourceID != sourceID) {
			t.Fatalf("unexpected source provenance: %+v", got.UnmanagedSources)
		}
		return
	}
	batch := tracker.ReadTrafficBatch()
	if !reflect.DeepEqual(batch.Unmanaged, want) {
		t.Fatalf("final batch unmanaged = %+v, want %+v", batch.Unmanaged, want)
	}
	if retry := tracker.ReadTrafficBatch(); !reflect.DeepEqual(retry, batch) {
		t.Fatalf("unacknowledged retry = %+v, want %+v", retry, batch)
	}
	if !tracker.AckTrafficBatch(batch.ID) || tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("batch was not acknowledged exactly once")
	}
}

func TestTrafficDrainUnmanagedFinalSample(t *testing.T) {
	for _, mode := range []string{"default", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			tracker := NewSessionTracker()
			base := &drainStubManager{}
			manager := newTrafficDrainConnectionManager(base, tracker)
			ctx := context.Background()
			session, write := routeAccountingSource(t, tracker, ctx, "shared", "in-a")
			manager.NewConnection(ctx, nil, &sessionConn{tracker: tracker, session: session}, testSessionMetadata("shared", ""), nil)
			key := unmanagedSourceKey{inbound: "in-a", origin: TrafficOriginUnknown}
			entry := tracker.unmanagedSources["shared"][key]
			write(2, 3)

			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 2, 3)
			tracker.leave(session)
			write(5, 7)
			if got := tracker.UserSpeedSnapshot([]string{"shared"}).Users["shared"]; got != (UserTraffic{Up: 7, Down: 10}) {
				t.Fatalf("cumulative traffic = %+v, want 7/10", got)
			}
			release := parkTrafficSourceFinalizers(t)
			write(11, 13)
			write = nil
			runtime.GC()
			t.Logf("before completion: weak cleared=%t pending finalizers=%d observed=%+v", entry.current.Value() == nil, entry.holders, entry.total)
			tracker.SealTrafficDrain()
			timedCtx, cancel := context.WithDeadline(ctx, time.Now())
			status, err := tracker.WaitTrafficDrain(timedCtx)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) || status.InFlightTCP != 1 {
				t.Fatalf("before completion: status=%+v err=%v", status, err)
			}
			if entry.acked != (userTrafficTotal{up: 2, down: 3}) {
				t.Fatalf("timeout advanced the watermark: %+v", entry.acked)
			}
			if _, pending := tracker.PendingTrafficBatch(); pending {
				t.Fatal("timeout created a pending batch")
			}
			base.completeAll(nil)
			waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			status, err = tracker.WaitTrafficDrain(waitCtx)
			if err != nil || status.CompletedTCP != 1 {
				t.Fatalf("after completion: status=%+v err=%v", status, err)
			}
			runtime.GC()
			if entry.current.Value() != nil || entry.holders != 1 {
				t.Fatal("did not reach weak clearing with no source finalizer run")
			}
			t.Log("drain succeeded with weak reference cleared and finalizer still parked")
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 16, 20)
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 0, 0)
			release()
			waitUnmanagedFinalizers(t, tracker)
			if retry, err := tracker.WaitTrafficDrain(waitCtx); err != nil || retry != status {
				t.Fatalf("drain retry: status=%+v err=%v", retry, err)
			}
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 0, 0)
			if got := totalUnmanagedSourceEntries(tracker); got != 0 {
				t.Fatalf("acked sources retained: %d", got)
			}
			for _, names := range [][]string{{"shared"}, nil} {
				if got := tracker.UserSpeedSnapshot(names).Users["shared"]; got != (UserTraffic{Up: 18, Down: 23}) {
					t.Errorf("cumulative traffic, filter %v = %+v, want 18/23", names, got)
				}
			}
		})
	}
}

func TestTrafficDrainUnmanagedReusedSource(t *testing.T) {
	for _, mode := range []string{"default", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			tracker := NewSessionTracker()
			base := &drainStubManager{}
			manager := newTrafficDrainConnectionManager(base, tracker)
			ctx := context.Background()
			meta := testSessionMetadata("shared", "")
			release := parkTrafficSourceFinalizers(t)

			first, writeFirst := routeAccountingSource(t, tracker, ctx, "shared", "in-a")
			entry := first.usageSource
			manager.NewConnection(ctx, nil, &sessionConn{tracker: tracker, session: first}, meta, nil)
			writeFirst(2, 3)
			writeFirst = nil
			base.callbacks[0](nil)
			tracker.leave(first)
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 2, 3)
			runtime.GC()
			if entry.current.Value() != nil || entry.holders != 1 {
				t.Fatal("old holder did not clear with its finalizer parked")
			}

			second, writeSecond := routeAccountingSource(t, tracker, ctx, "shared", "in-a")
			third, writeThird := routeAccountingSource(t, tracker, ctx, "shared", "in-a")
			if second.usageSource != entry || third.usageSource != entry || entry.holders != 2 {
				t.Fatal("the two sessions did not reuse the same source and new holder")
			}
			wrapper := &sessionConn{tracker: tracker, session: second}
			if !tracker.attachSessionCloser(second, wrapper) {
				t.Fatal("could not publish session closer")
			}
			// Revoke unlinks before it closes the published wrapper. The manager
			// can take over in that interval, while the other session stays live.
			tracker.access.Lock()
			removed := tracker.removeSessionLocked(second)
			tracker.access.Unlock()
			if !removed || second.usageSource != entry {
				t.Fatal("unlinked TCP wrapper lost its source before handoff")
			}
			manager.NewConnection(ctx, nil, wrapper, meta, nil)
			tracker.leave(second)
			manager.NewConnection(ctx, nil, &sessionConn{tracker: tracker, session: third}, meta, nil)
			if len(base.callbacks) != 3 {
				t.Fatalf("manager callbacks = %d, want 3", len(base.callbacks))
			}
			tracker.SealTrafficDrain()

			start, finished := make(chan struct{}), make(chan struct{})
			var copies sync.WaitGroup
			copies.Add(2)
			go func(write func(int64, int64)) {
				defer copies.Done()
				<-start
				write(5, 7)
				base.callbacks[1](nil)
			}(writeSecond)
			go func(write func(int64, int64)) {
				defer copies.Done()
				<-start
				write(11, 13)
				base.callbacks[2](nil)
			}(writeThird)
			writeSecond, writeThird = nil, nil
			go func() {
				copies.Wait()
				close(finished)
			}()
			waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			close(start)
			_ = tracker.UserSpeedSnapshot([]string{"shared"})
			if status, err := tracker.WaitTrafficDrain(waitCtx); err != nil || status.CompletedTCP != 3 {
				t.Fatalf("drain status=%+v err=%v", status, err)
			}
			if _, err := drainAwait(finished, 2*time.Second, "copy callbacks"); err != nil {
				t.Fatal(err)
			}
			tracker.leave(third)
			runtime.GC()
			if entry.current.Value() != nil || entry.holders != 2 {
				t.Fatal("both holders should await finalization before sampling")
			}
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 16, 20)
			release()
			waitUnmanagedFinalizers(t, tracker)
			checkFinalUnmanagedSample(t, tracker, mode, entry.id, 0, 0)
			if got := totalUnmanagedSourceEntries(tracker); got != 0 {
				t.Fatalf("reused source retained after ACK: %d", got)
			}
			if got := tracker.UserSpeedSnapshot(nil).Users["shared"]; got != (UserTraffic{Up: 18, Down: 23}) {
				t.Fatalf("reused source cumulative traffic = %+v, want 18/23", got)
			}
		})
	}
}
