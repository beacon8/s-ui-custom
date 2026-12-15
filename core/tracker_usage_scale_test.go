package core

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
)

func buildSyntheticTrafficTracker(n int, active bool) *SessionTracker {
	tracker := NewSessionTracker()
	registry := identity.NewRegistry()
	regMap := make(map[string]uint64, n)
	tracker.access.Lock()
	makeCounter := func(obj map[string]Counter, name string, up, down int64) Counter {
		c := tracker.loadOrCreateCounter(obj, name)
		if active {
			c.read.Store(up)
			c.write.Store(down)
		}
		return c
	}
	for i := 0; i < 10; i++ {
		makeCounter(tracker.inbounds, "in-"+strconv.Itoa(i), int64(i+1), int64(i+2))
		makeCounter(tracker.outbounds, "out-"+strconv.Itoa(i), int64(i+3), int64(i+4))
	}
	for i := 0; i < n; i++ {
		name := "user-" + strconv.Itoa(i)
		id := uint64(i + 1)
		regMap[name] = id
		// Same bucket-creation path as newSessionWithContext.
		counter := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: id, Name: name})
		if active {
			counter.read.Store(10)
			counter.write.Store(20)
		}
		_ = tracker.loadOrCreateCounter(tracker.users, name)
	}
	unmanaged := n / 10
	if unmanaged < 1 {
		unmanaged = 1
	}
	for i := 0; i < unmanaged; i++ {
		name := "unmanaged-" + strconv.Itoa(i)
		makeCounter(tracker.unmanaged, name, 3, 4)
		_ = tracker.loadOrCreateCounter(tracker.users, name)
	}
	tracker.access.Unlock()
	registry.Replace(regMap)
	tracker.SetIdentityRegistry(registry)
	return tracker
}

type scaleSample struct {
	n          int
	active     bool
	read       time.Duration
	ack        time.Duration
	batchItems int
	heapBytes  uint64
}

func measureSyntheticScale(n int, active bool) scaleSample {
	// Keep the retained tracker isolated for a stable heap measurement.
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	tracker := buildSyntheticTrafficTracker(n, active)
	runtime.GC()
	runtime.ReadMemStats(&after)
	start := time.Now()
	batch := tracker.ReadTrafficBatch()
	read := time.Since(start)
	start = time.Now()
	ackOK := tracker.AckTrafficBatch(batch.ID)
	ack := time.Since(start)
	if !ackOK {
		panic("synthetic ack failed")
	}
	items := len(batch.Inbound) + len(batch.Outbound) + len(batch.Users) + len(batch.Unmanaged)
	var heap uint64
	if after.HeapAlloc > before.HeapAlloc {
		heap = after.HeapAlloc - before.HeapAlloc
	}
	runtime.KeepAlive(tracker)
	return scaleSample{n: n, active: active, read: read, ack: ack, batchItems: items, heapBytes: heap}
}

// TestTrafficAccountingScaleMicro measures synthetic atomic-counter Read/Ack
// cost and retained heap for 1k/10k/50k/100k active and idle accounts. It is
// gated so normal suites stay fast; run with SUI_RUN_SCALE_MICRO=1 -v. This is
// a micro-measurement, not persistence throughput or real online capacity.
func TestTrafficAccountingScaleMicro(t *testing.T) {
	if os.Getenv("SUI_RUN_SCALE_MICRO") == "" {
		t.Skip("set SUI_RUN_SCALE_MICRO=1 to run synthetic 1k..100k scale micro test")
	}
	for _, active := range []bool{true, false} {
		mode := "idle"
		if active {
			mode = "active"
		}
		for _, n := range []int{1000, 10000, 50000, 100000} {
			sample := measureSyntheticScale(n, active)
			t.Logf("%s n=%d items=%d read=%s ack=%s retained_heap~=%d bytes",
				mode, sample.n, sample.batchItems, sample.read, sample.ack, sample.heapBytes)
		}
	}
}

func BenchmarkTrafficBatchReadAckActive(b *testing.B) {
	for _, n := range []int{1000, 10000, 50000, 100000} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				tracker := buildSyntheticTrafficTracker(n, true)
				b.StartTimer()
				batch := tracker.ReadTrafficBatch()
				if !tracker.AckTrafficBatch(batch.ID) {
					b.Fatal("ack failed")
				}
			}
		})
	}
}

func BenchmarkTrafficBatchReadAckIdle(b *testing.B) {
	for _, n := range []int{1000, 10000, 50000, 100000} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				tracker := buildSyntheticTrafficTracker(n, false)
				b.StartTimer()
				batch := tracker.ReadTrafficBatch()
				if !tracker.AckTrafficBatch(batch.ID) {
					b.Fatal("ack failed")
				}
			}
		})
	}
}

type panelMappedFixture struct {
	tracker     *SessionTracker
	names       []string
	unmanaged   int
	renameEvery int
	pageIndexes []int
	active      bool
}

func buildPanelMappedFixture(n int, active bool) *panelMappedFixture {
	tracker := NewSessionTracker()
	registry := identity.NewRegistry()
	regMap := make(map[string]uint64, n)
	names := make([]string, n)
	const renameEvery = 10
	tracker.access.Lock()
	makeCounter := func(obj map[string]Counter, name string, up, down int64) Counter {
		c := tracker.loadOrCreateCounter(obj, name)
		if active {
			c.read.Store(up)
			c.write.Store(down)
		}
		return c
	}
	for i := 0; i < 10; i++ {
		makeCounter(tracker.inbounds, "in-"+strconv.Itoa(i), int64(i+1), int64(i+2))
		makeCounter(tracker.outbounds, "out-"+strconv.Itoa(i), int64(i+3), int64(i+4))
	}
	for i := 0; i < n; i++ {
		name := "user-" + strconv.Itoa(i)
		id := uint64(i + 1)
		names[i] = name
		regMap[name] = id
		counter := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: id, Name: name})
		if active {
			counter.read.Store(10)
			counter.write.Store(20)
		}
		_ = tracker.loadOrCreateCounter(tracker.users, name)
		if i%renameEvery == 0 {
			oldName := "old-user-" + strconv.Itoa(i)
			oldCounter := tracker.loadOrCreateIdentityCounterLocked(identityKey{ClientID: id, Name: oldName})
			if active {
				oldCounter.read.Store(5)
				oldCounter.write.Store(7)
			}
			_ = tracker.loadOrCreateCounter(tracker.users, oldName)
		}
	}
	unmanaged := n / 10
	if unmanaged < 1 {
		unmanaged = 1
	}
	for i := 0; i < unmanaged; i++ {
		name := "unmanaged-" + strconv.Itoa(i)
		makeCounter(tracker.unmanaged, name, 3, 4)
		_ = tracker.loadOrCreateCounter(tracker.users, name)
	}
	tracker.access.Unlock()
	registry.Replace(regMap)
	tracker.SetIdentityRegistry(registry)
	step := n / 50
	if step < 2 {
		step = 2
	}
	pageIdx := make([]int, 0, 50)
	for i := 0; i < 50; i++ {
		idx := step * i
		if i%2 == 1 {
			idx++
		}
		if idx >= n {
			idx = (idx - n) % n
		}
		pageIdx = append(pageIdx, idx)
	}
	return &panelMappedFixture{tracker: tracker, names: names, unmanaged: unmanaged, renameEvery: renameEvery, pageIndexes: pageIdx, active: active}
}

func (f *panelMappedFixture) expectedForIndex(i int) (int64, int64) {
	if !f.active {
		return 0, 0
	}
	up, down := int64(10), int64(20)
	if i%f.renameEvery == 0 {
		up += 5
		down += 7
	}
	return up, down
}

func measureOp(fn func()) (time.Duration, uint64) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	fn()
	dur := time.Since(start)
	runtime.ReadMemStats(&after)
	var alloc uint64
	if after.TotalAlloc > before.TotalAlloc {
		alloc = after.TotalAlloc - before.TotalAlloc
	}
	return dur, alloc
}

// TestPanelTrafficScaleMicro runs bounded 1k..100k mapped synthetic identity
// checks for the 09 panel read paths using the real bucket-creation helper,
// including rename-history buckets. Every requested item is asserted for exact
// values; it measures 50-row speed/runtime, full speed, batch Read/Ack and
// retained heap. Gated to keep normal suites fast; run with
// SUI_RUN_SCALE_MICRO=1 -v. Synthetic atomics only: not real persistence or
// real online capacity.
func TestPanelTrafficScaleMicro(t *testing.T) {
	if os.Getenv("SUI_RUN_SCALE_MICRO") == "" {
		t.Skip("set SUI_RUN_SCALE_MICRO=1 to run synthetic 1k..100k panel scale micro test")
	}
	for _, n := range []int{1000, 10000, 50000, 100000} {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fixture := buildPanelMappedFixture(n, true)
		runtime.GC()
		runtime.ReadMemStats(&after)
		var heapBytes uint64
		if after.HeapAlloc > before.HeapAlloc {
			heapBytes = after.HeapAlloc - before.HeapAlloc
		}

		pageNames := make([]string, 0, 50)
		for _, idx := range fixture.pageIndexes {
			pageNames = append(pageNames, fixture.names[idx])
		}
		speed50Dur, speed50Alloc := measureOp(func() {
			snap := fixture.tracker.UserSpeedSnapshot(pageNames)
			if len(snap.Users) != 50 {
				t.Fatalf("n=%d speed50 len=%d", n, len(snap.Users))
			}
			for _, idx := range fixture.pageIndexes {
				name := fixture.names[idx]
				wantUp, wantDown := fixture.expectedForIndex(idx)
				got := snap.Users[name]
				if got.Up != wantUp || got.Down != wantDown {
					t.Fatalf("n=%d speed50 %s = %+v, want %d/%d", n, name, got, wantUp, wantDown)
				}
			}
		})
		runtime50Dur, runtime50Alloc := measureOp(func() {
			snap := fixture.tracker.UserRuntimeSnapshot(pageNames)
			if len(snap.Users) != 50 {
				t.Fatalf("n=%d runtime50 len=%d", n, len(snap.Users))
			}
			for i, idx := range fixture.pageIndexes {
				wantUp, wantDown := fixture.expectedForIndex(idx)
				got := snap.Users[i]
				if got.User != fixture.names[idx] || got.Up != wantUp || got.Down != wantDown {
					t.Fatalf("n=%d runtime50 %s = %+v, want %d/%d", n, got.User, got, wantUp, wantDown)
				}
			}
		})
		fullDur, fullAlloc := measureOp(func() {
			snap := fixture.tracker.UserSpeedSnapshot(nil)
			wantLen := n + fixture.unmanaged
			if len(snap.Users) != wantLen {
				t.Fatalf("n=%d full len=%d, want %d", n, len(snap.Users), wantLen)
			}
			for i := 0; i < n; i++ {
				name := fixture.names[i]
				wantUp, wantDown := fixture.expectedForIndex(i)
				got := snap.Users[name]
				if got.Up != wantUp || got.Down != wantDown {
					t.Fatalf("n=%d full %s = %+v, want %d/%d", n, name, got, wantUp, wantDown)
				}
				if i%fixture.renameEvery == 0 {
					oldName := "old-user-" + strconv.Itoa(i)
					if _, ok := snap.Users[oldName]; ok {
						t.Fatalf("n=%d full leaked rename history key %s", n, oldName)
					}
				}
			}
			for i := 0; i < fixture.unmanaged; i++ {
				name := "unmanaged-" + strconv.Itoa(i)
				got := snap.Users[name]
				if got.Up != 3 || got.Down != 4 {
					t.Fatalf("n=%d full %s = %+v, want 3/4", n, name, got)
				}
			}
		})
		var batch TrafficBatch
		batchReadDur, batchReadAlloc := measureOp(func() {
			batch = fixture.tracker.ReadTrafficBatch()
		})
		wantItems := 0
		for i := 0; i < n; i++ {
			wantItems++
			if i%fixture.renameEvery == 0 {
				wantItems++
			}
		}
		wantItems += fixture.unmanaged + 20
		var batchAckDur time.Duration
		batchAckDur, _ = measureOp(func() {
			if got := len(batch.Inbound) + len(batch.Outbound) + len(batch.Users) + len(batch.Unmanaged); got != wantItems {
				t.Fatalf("n=%d batch items=%d, want %d", n, got, wantItems)
			}
			if !fixture.tracker.AckTrafficBatch(batch.ID) {
				t.Fatalf("n=%d ack failed", n)
			}
			if _, ok := fixture.tracker.PendingTrafficBatch(); ok {
				t.Fatalf("n=%d pending batch survived ack", n)
			}
		})
		t.Logf("panel n=%d speed50=%s(%dB) runtime50=%s(%dB) full=%s(%dB) batchRead=%s(%dB) batchAck=%s heap~=%dB",
			n, speed50Dur, speed50Alloc, runtime50Dur, runtime50Alloc,
			fullDur, fullAlloc, batchReadDur, batchReadAlloc, batchAckDur, heapBytes)
		runtime.KeepAlive(fixture)
	}
}
