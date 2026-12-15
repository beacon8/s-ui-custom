package core

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func buildSyntheticTrafficTracker(n int, active bool) *SessionTracker {
	tracker := NewSessionTracker()
	tracker.access.Lock()
	defer tracker.access.Unlock()
	makeCounter := func(up, down int64) Counter {
		c := Counter{read: &atomic.Int64{}, write: &atomic.Int64{}}
		if active {
			c.read.Store(up)
			c.write.Store(down)
		}
		return c
	}
	for i := 0; i < 10; i++ {
		tracker.inbounds["in-"+strconv.Itoa(i)] = makeCounter(int64(i+1), int64(i+2))
		tracker.outbounds["out-"+strconv.Itoa(i)] = makeCounter(int64(i+3), int64(i+4))
	}
	for i := 0; i < n; i++ {
		name := "user-" + strconv.Itoa(i)
		tracker.identities[identityKey{ClientID: uint64(i + 1), Name: name}] = makeCounter(10, 20)
	}
	unmanaged := n / 10
	if unmanaged < 1 {
		unmanaged = 1
	}
	for i := 0; i < unmanaged; i++ {
		tracker.unmanaged["unmanaged-"+strconv.Itoa(i)] = makeCounter(3, 4)
	}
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
