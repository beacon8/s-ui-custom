package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/core"
)

func onlineSummaryRestore(t *testing.T) {
	t.Helper()
	statsMu.Lock()
	previous := onlineResources
	statsMu.Unlock()
	previousCore := corePtr
	t.Cleanup(func() {
		statsMu.Lock()
		onlineResources = previous
		statsMu.Unlock()
		corePtr = previousCore
	})
}

func TestOnlineSummaryEmptyDedupIdleOldEntryAndPreviewBounds(t *testing.T) {
	onlineSummaryRestore(t)
	corePtr = nil

	// Empty snapshot still returns non-nil [] arrays and the exact shape.
	publishOnlineResources(nil)
	empty, err := (&StatsService{}).GetOnlineSummary()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `{"user":{"count":0,"items":[]},"inbound":{"count":0,"items":[]},"outbound":{"count":0,"items":[]}}`
	if string(raw) != wantJSON {
		t.Fatalf("empty summary JSON changed: %s", raw)
	}

	// Duplicate tags are deduplicated in summary counts/previews while the old
	// GetOnlines entry keeps its original slices and order.
	publishOnlineResources(&onlines{
		User:     []string{"alice", "alice", "bob"},
		Inbound:  []string{"in-a", "in-a"},
		Outbound: []string{"out-b", "out-b"},
	})
	dedup, err := (&StatsService{}).GetOnlineSummary()
	if err != nil {
		t.Fatal(err)
	}
	if dedup.User.Count != 2 || !reflect.DeepEqual(dedup.User.Items, []string{"alice", "bob"}) ||
		dedup.Inbound.Count != 1 || !reflect.DeepEqual(dedup.Inbound.Items, []string{"in-a"}) ||
		dedup.Outbound.Count != 1 || !reflect.DeepEqual(dedup.Outbound.Items, []string{"out-b"}) {
		t.Fatalf("dedup summary mismatch: %+v", dedup)
	}
	legacy, err := (&StatsService{}).GetOnlines()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(legacy.User, []string{"alice", "alice", "bob"}) ||
		!reflect.DeepEqual(legacy.Inbound, []string{"in-a", "in-a"}) ||
		!reflect.DeepEqual(legacy.Outbound, []string{"out-b", "out-b"}) {
		t.Fatalf("old GetOnlines changed: %+v", legacy)
	}

	// Synthetic 10 and 100000 labels: response is bounded and allocations do not
	// grow with label total.
	labels := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("user-%06d", i+1)
		}
		return out
	}
	smallLabels := labels(10)
	bigLabels := labels(100000)
	publishOnlineResources(&onlines{User: smallLabels, Inbound: smallLabels[:3], Outbound: smallLabels[:2]})
	small, err := (&StatsService{}).GetOnlineSummary()
	if err != nil {
		t.Fatal(err)
	}
	smallAllocs := testing.AllocsPerRun(100, func() {
		_ = mustOnlineSummary(t)
	})
	publishOnlineResources(&onlines{User: bigLabels, Inbound: bigLabels, Outbound: bigLabels})
	big, err := (&StatsService{}).GetOnlineSummary()
	if err != nil {
		t.Fatal(err)
	}
	bigAllocs := testing.AllocsPerRun(100, func() {
		_ = mustOnlineSummary(t)
	})
	if small.User.Count != 10 || !reflect.DeepEqual(small.User.Items, smallLabels) {
		t.Fatalf("10-label summary user mismatch count=%d items=%v", small.User.Count, small.User.Items)
	}
	if big.User.Count != 100000 || len(big.User.Items) != onlineSummaryPreviewLimit ||
		big.Inbound.Count != 100000 || len(big.Inbound.Items) != onlineSummaryPreviewLimit ||
		big.Outbound.Count != 100000 || len(big.Outbound.Items) != onlineSummaryPreviewLimit {
		t.Fatalf("100000-label summary bounds mismatch user=%d/%d inbound=%d/%d outbound=%d/%d",
			big.User.Count, len(big.User.Items), big.Inbound.Count, len(big.Inbound.Items), big.Outbound.Count, len(big.Outbound.Items))
	}
	if !reflect.DeepEqual(big.User.Items, bigLabels[:onlineSummaryPreviewLimit]) {
		t.Fatal("100000-label user preview is not the stable first 20 labels")
	}
	bigRaw, _ := json.Marshal(big)
	if len(bigRaw) > 2048 || !strings.Contains(string(bigRaw), bigLabels[19]) || strings.Contains(string(bigRaw), bigLabels[20]) {
		t.Fatalf("100000-label response was not bounded preview size=%d", len(bigRaw))
	}
	if smallAllocs != bigAllocs {
		t.Fatalf("summary allocations depend on label count small=%v big=%v", smallAllocs, bigAllocs)
	}
	t.Logf("ONLINE_SUMMARY_EVIDENCE labels_small=10 labels_big=100000 preview=%d bytes_big=%d small_allocs=%.0f big_allocs=%.0f",
		onlineSummaryPreviewLimit, len(bigRaw), smallAllocs, bigAllocs)

	// Idle session users merge with traffic users, deduplicate, sort idle labels
	// like GetOnlines, and preserve the old entry's complete behavior.
	server := core.NewCore()
	corePtr = server
	t.Cleanup(func() { _ = server.Stop() })
	if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
		t.Fatalf("start minimal core for idle summary: %v", err)
	}
	tracker := server.GetInstance().SessionTracker()
	var pairs []crpClientSessionPair
	open := func(user, addr string) {
		pair := crpClientSessionOpen(tracker, 1, user, addr, nil, "")
		pairs = append(pairs, pair)
	}
	t.Cleanup(func() {
		for i := range pairs {
			pairs[i].close()
		}
	})
	open("shared", "192.0.2.10:50000")
	open("idle-b", "192.0.2.11:50000")
	open("idle-a", "192.0.2.12:50000")
	open("idle-a", "192.0.2.13:50000")
	open("", "192.0.2.14:50000")
	publishOnlineResources(&onlines{User: []string{"traffic-z", "shared"}, Inbound: []string{"in-1"}, Outbound: []string{"out-1"}})
	idleSummary, err := (&StatsService{}).GetOnlineSummary()
	if err != nil {
		t.Fatal(err)
	}
	oldOnlines, err := (&StatsService{}).GetOnlines()
	if err != nil {
		t.Fatal(err)
	}
	if idleSummary.User.Count != 4 || !reflect.DeepEqual(idleSummary.User.Items, []string{"traffic-z", "shared", "idle-a", "idle-b"}) {
		t.Fatalf("idle union summary mismatch: %+v", idleSummary.User)
	}
	if len(oldOnlines.User) != idleSummary.User.Count || !reflect.DeepEqual(oldOnlines.User[:2], []string{"traffic-z", "shared"}) ||
		!reflect.DeepEqual(oldOnlines.User[2:], []string{"idle-a", "idle-b"}) {
		t.Fatalf("old GetOnlines order/content changed: %+v", oldOnlines.User)
	}
	conns := (&StatsService{}).GetConnections()
	if conns["idle-a"] != 2 || conns["shared"] != 1 {
		t.Fatalf("old GetConnections changed: %v", conns)
	}

	// Traffic labels fill 19 preview slots; only the smallest idle label is
	// appended, while count includes every unique idle user.
	nineteen := labels(19)
	publishOnlineResources(&onlines{User: nineteen})
	capped, err := (&StatsService{}).GetOnlineSummary()
	if err != nil {
		t.Fatal(err)
	}
	if capped.User.Count != 22 || len(capped.User.Items) != onlineSummaryPreviewLimit ||
		!reflect.DeepEqual(capped.User.Items[:19], nineteen) || capped.User.Items[19] != "idle-a" {
		t.Fatalf("capped idle preview mismatch count=%d items=%v", capped.User.Count, capped.User.Items)
	}
}

func mustOnlineSummary(t *testing.T) OnlineSummary {
	t.Helper()
	summary, err := (&StatsService{}).GetOnlineSummary()
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func TestOnlineSummaryConcurrentPublishAndReadRace(t *testing.T) {
	onlineSummaryRestore(t)
	corePtr = nil
	labels := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("u-%06d", i+1)
		}
		return out
	}
	snapshots := []*onlines{
		{User: labels(10), Inbound: labels(3), Outbound: labels(2)},
		{User: labels(100000), Inbound: labels(100000), Outbound: labels(100000)},
		{},
	}
	publishOnlineResources(snapshots[0])
	var wg sync.WaitGroup
	errCh := make(chan string, 1)
	report := func(msg string) {
		select {
		case errCh <- msg:
		default:
		}
	}
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 80; i++ {
				summary, err := (&StatsService{}).GetOnlineSummary()
				if err != nil {
					report("summary returned error")
					return
				}
				if summary.User.Count != 0 && summary.User.Count != 10 && summary.User.Count != 100000 {
					report("summary mixed publish counts")
					return
				}
				if len(summary.User.Items) > onlineSummaryPreviewLimit || len(summary.Inbound.Items) > onlineSummaryPreviewLimit || len(summary.Outbound.Items) > onlineSummaryPreviewLimit {
					report("summary exceeded preview cap")
					return
				}
				if summary.User.Count == 0 && (summary.User.Items == nil || summary.Inbound.Items == nil || summary.Outbound.Items == nil) {
					report("summary empty items nil")
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			publishOnlineResources(snapshots[i%len(snapshots)])
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			if _, err := (&StatsService{}).GetOnlines(); err != nil {
				report("legacy GetOnlines error")
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}
