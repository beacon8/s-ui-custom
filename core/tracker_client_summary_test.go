package core

import (
	"net/netip"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
)

func makeClientIPMap(tracker *SessionTracker, id uint64, count int) {
	ips := make(map[netip.Prefix]*userIPState, count)
	base := netip.MustParseAddr("198.51.100.0")
	for i := 0; i < count; i++ {
		addr := base
		addr = netip.AddrFrom4([4]byte{byte(198), byte((i >> 16) & 0xff), byte((i >> 8) & 0xff), byte(i & 0xff)})
		prefix := netip.PrefixFrom(addr, 32)
		ips[prefix] = &userIPState{sessions: 1, since: time.Unix(int64(1_700_000_000+i), 0)}
	}
	tracker.clientIPs[id] = ips
}

func TestClientRuntimeSummaryMatchesCountsAndSkipsIPDetails(t *testing.T) {
	tracker := NewSessionTracker()
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	c1, t1 := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.10:50000", &p42)
	defer c1.Close()
	defer t1.Close()
	exchangeTraffic(t, c1, t1, 5, 2)
	c2, t2 := routeSyntheticClientSession(t, tracker, "in2", "alice", "192.0.2.11:50000", &p42)
	defer c2.Close()
	defer t2.Close()
	exchangeTraffic(t, c2, t2, 3, 1)
	p99 := identity.Principal{ClientID: 99, Name: "alice"}
	c3, t3 := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.20:50000", &p99)
	defer c3.Close()
	defer t3.Close()
	exchangeTraffic(t, c3, t3, 1, 1)

	detail := tracker.ClientRuntimeSnapshot([]uint64{42, 99, 777})
	summary := tracker.ClientRuntimeSummarySnapshot([]uint64{42, 99, 777, 0, 42})
	if !summary.Running || summary.Instance == "" || summary.SampledAt <= 0 {
		t.Fatalf("summary header = %+v", summary)
	}
	if len(summary.Clients) != len(detail.Clients) {
		t.Fatalf("summary clients=%+v detail=%+v", summary.Clients, detail.Clients)
	}
	for i := range detail.Clients {
		d, s := detail.Clients[i], summary.Clients[i]
		if s.ClientID != d.ClientID || s.Connections != d.Connections || s.IPCount != d.IPCount || s.Up != d.Up || s.Down != d.Down {
			t.Fatalf("summary mismatch at %d: detail=%+v summary=%+v", i, d, s)
		}
		if len(s.IPs) != 0 {
			t.Fatalf("summary copied IP details: %+v", s.IPs)
		}
	}
	if len(detail.Clients[0].IPs) != 2 || detail.Clients[0].IPCount != 2 {
		t.Fatalf("detail IPs changed: %+v", detail.Clients[0])
	}
	if detail.Clients[2].IPs == nil || len(detail.Clients[2].IPs) != 0 || summary.Clients[2].IPs == nil {
		t.Fatalf("unknown IPs should be empty slices: detail=%+v summary=%+v", detail.Clients[2], summary.Clients[2])
	}
}

func TestClientRuntimeSummaryCostIndependentOfIPDetailCount(t *testing.T) {
	const clients = 50
	ids := make([]uint64, 0, clients)
	small := NewSessionTracker()
	large := NewSessionTracker()
	for i := 0; i < clients; i++ {
		id := uint64(i + 1)
		ids = append(ids, id)
		small.access.Lock()
		makeClientIPMap(small, id, 20)
		small.access.Unlock()
		large.access.Lock()
		makeClientIPMap(large, id, 500)
		large.access.Unlock()
	}
	smallSummary := small.ClientRuntimeSummarySnapshot(ids)
	largeSummary := large.ClientRuntimeSummarySnapshot(ids)
	if len(smallSummary.Clients) != clients || len(largeSummary.Clients) != clients {
		t.Fatal("summary client count mismatch")
	}
	for i := 0; i < clients; i++ {
		if largeSummary.Clients[i].IPCount != 500 || len(largeSummary.Clients[i].IPs) != 0 {
			t.Fatalf("large summary %d = %+v", i, largeSummary.Clients[i])
		}
	}
	detail := large.ClientRuntimeSnapshot(ids)
	if detail.Clients[0].IPCount != 500 || len(detail.Clients[0].IPs) != 500 {
		t.Fatalf("detail count = %d ips=%d", detail.Clients[0].IPCount, len(detail.Clients[0].IPs))
	}
	smallAllocs := testing.AllocsPerRun(10, func() {
		_ = small.ClientRuntimeSummarySnapshot(ids)
	})
	largeAllocs := testing.AllocsPerRun(10, func() {
		_ = large.ClientRuntimeSummarySnapshot(ids)
	})
	detailAllocs := testing.AllocsPerRun(1, func() {
		_ = large.ClientRuntimeSnapshot(ids)
	})
	t.Logf("allocations per snapshot: summary_20ips=%.0f summary_500ips=%.0f detail_500ips=%.0f",
		smallAllocs, largeAllocs, detailAllocs)
	if largeAllocs > 200 || largeAllocs > smallAllocs+20 {
		t.Fatalf("summary allocations scale with IP details: small=%.0f large=%.0f", smallAllocs, largeAllocs)
	}
	if detailAllocs < largeAllocs*20 {
		t.Fatalf("detail allocations %.0f not clearly linear in IP details vs summary %.0f", detailAllocs, largeAllocs)
	}
}

func TestClientRuntimeSummaryScaleMicro(t *testing.T) {
	if os.Getenv("SUI_RUN_SCALE_MICRO") == "" {
		t.Skip("set SUI_RUN_SCALE_MICRO=1 to run client runtime summary scale micro test")
	}
	const clients = 50
	ids := make([]uint64, 0, clients)
	for i := 0; i < clients; i++ {
		ids = append(ids, uint64(i+1))
	}
	measure := func(fn func()) (time.Duration, uint64) {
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
	for _, ipsPerClient := range []int{200, 1000, 5000} {
		tracker := NewSessionTracker()
		tracker.access.Lock()
		for _, id := range ids {
			makeClientIPMap(tracker, id, ipsPerClient)
		}
		tracker.access.Unlock()
		var summary ClientRuntimeSnapshot
		summaryDur, summaryAlloc := measure(func() {
			summary = tracker.ClientRuntimeSummarySnapshot(ids)
		})
		for _, entry := range summary.Clients {
			if entry.IPCount != ipsPerClient || len(entry.IPs) != 0 {
				t.Fatalf("ips=%d summary=%+v", ipsPerClient, entry)
			}
		}
		detailDur, detailAlloc := measure(func() {
			_ = tracker.ClientRuntimeSnapshot(ids)
		})
		t.Logf("ips_per_client=%d summary=%s alloc=%dB detail=%s alloc=%dB",
			ipsPerClient, summaryDur, summaryAlloc, detailDur, detailAlloc)
	}
}

func BenchmarkClientRuntimeSummaryVsDetail(b *testing.B) {
	const clients = 50
	ids := make([]uint64, 0, clients)
	tracker := NewSessionTracker()
	tracker.access.Lock()
	for i := 0; i < clients; i++ {
		id := uint64(i + 1)
		ids = append(ids, id)
		makeClientIPMap(tracker, id, 1000)
	}
	tracker.access.Unlock()
	b.Run("summary", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if got := tracker.ClientRuntimeSummarySnapshot(ids); got.Clients[0].IPCount != 1000 {
				b.Fatal("wrong count")
			}
		}
	})
	b.Run("detail", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if got := tracker.ClientRuntimeSnapshot(ids); len(got.Clients[0].IPs) != 1000 {
				b.Fatal("wrong ips")
			}
		}
	})
}
