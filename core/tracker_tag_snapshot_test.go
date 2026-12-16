package core

import (
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

func TestSnapshotTagSessionsExactMembershipAndPageOrder(t *testing.T) {
	tracker := NewSessionTracker()
	both := newTagTestSession(t, tracker, " edge ", " edge ")
	left := newTagTestSession(t, tracker, " edge ", "other")
	right := newTagTestSession(t, tracker, "other", " edge ")
	newTagTestSession(t, tracker, "edge", "edge")
	newTagTestSession(t, tracker, "", "")

	for _, tc := range []struct {
		resource, tag string
		want          []uint64
	}{
		{"inbound", " edge ", []uint64{left.ID, both.ID}},
		{"outbound", " edge ", []uint64{right.ID, both.ID}},
		{"endpoint", " edge ", []uint64{right.ID, left.ID, both.ID}},
		{"endpoint", "edge ", nil},
		{"endpoint", "", nil},
	} {
		rows, instance, tooLarge := tracker.SnapshotTagSessions(tc.resource, tc.tag, len(tc.want))
		if rows == nil || instance != tracker.instanceID || tooLarge {
			t.Fatalf("snapshot %s/%q: rows=%v instance=%q over=%t", tc.resource, tc.tag, rows, instance, tooLarge)
		}
		var got []uint64
		for _, row := range rows {
			id, err := strconv.ParseUint(row.ID, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("snapshot %s/%q = %v, want %v", tc.resource, tc.tag, got, tc.want)
		}
	}
	before := tracker.TagSessionsStrict("endpoint", " edge ", 0, "", 2)
	rows, instance, tooLarge := tracker.SnapshotTagSessions("endpoint", " edge ", 2)
	if rows == nil || len(rows) != 0 || instance != before.Instance || !tooLarge {
		t.Fatalf("over-limit snapshot leaked rows or lost instance: %v %q %t", rows, instance, tooLarge)
	}
	following := tracker.TagSessionsStrict("endpoint", " edge ", before.NextAnchor, instance, 2)
	if before.NextAnchor != left.ID || !following.AnchorValid || !following.InstanceMatched || len(following.Sessions) != 1 || following.Sessions[0].ID != strconv.FormatUint(both.ID, 10) {
		t.Fatalf("endpoint continuation changed: first=%+v next=%+v", before, following)
	}
}

func TestSnapshotTagSessionsUsageIsNotConsumed(t *testing.T) {
	tracker := NewSessionTracker()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	client, tracked := trackConnWithIdentity(t, tracker, "edge", "alice", &principal)
	defer client.Close()
	defer tracked.Close()
	exchangeTraffic(t, client, tracked, 13, 7)
	first, _, over := tracker.SnapshotTagSessions("inbound", "edge", 1)
	if over || len(first) != 1 || first[0].Upload != 13 || first[0].Download != 7 {
		t.Fatalf("initial snapshot: %v %t", first, over)
	}
	exchangeTraffic(t, client, tracked, 5, 11)
	second, _, over := tracker.SnapshotTagSessions("inbound", "edge", 1)
	if over || len(second) != 1 || second[0].Upload != 18 || second[0].Download != 18 || first[0].Upload != 13 || first[0].Download != 7 {
		t.Fatalf("usage snapshot changed or consumed counters: first=%v second=%v over=%t", first, second, over)
	}
	var inboundRows int
	for _, row := range *tracker.GetStats() {
		if row.Resource == "inbound" && row.Tag == "edge" {
			inboundRows++
			if row.Traffic != 18 {
				t.Fatalf("snapshot consumed tracking counters: %+v", row)
			}
		}
	}
	if inboundRows != 2 || len(*tracker.GetStats()) != 0 {
		t.Fatal("traffic delta must be sampled once by GetStats")
	}
}

func TestSnapshotTagSessionsConcurrentUnregister(t *testing.T) {
	tracker := NewSessionTracker()
	live := make([]*Session, 51)
	for i := range live {
		live[i] = newTagTestSession(t, tracker, "edge", "edge")
	}
	frozen, instance, tooLarge := tracker.SnapshotTagSessions("endpoint", "edge", len(live))
	if tooLarge || len(frozen) != len(live) {
		t.Fatalf("snapshot before unregister: len=%d over=%t", len(frozen), tooLarge)
	}
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Go(func() {
		<-start
		for _, session := range live {
			tracker.leave(session)
			runtime.Gosched()
		}
	})
	workers.Go(func() {
		<-start
		previousCount := len(live)
		for range len(live) {
			rows, current, over := tracker.SnapshotTagSessions("endpoint", "edge", len(live))
			if rows == nil || current != instance || over || len(rows) > previousCount {
				t.Errorf("snapshot grew during close: len=%d previous=%d instance=%q over=%t", len(rows), previousCount, current, over)
			}
			previousCount = len(rows)
			previousID := uint64(len(live) + 1)
			for _, row := range rows {
				id, err := strconv.ParseUint(row.ID, 10, 64)
				if err != nil || id == 0 || id >= previousID || row.Inbound != "edge" || row.Outbound != "edge" {
					t.Errorf("snapshot not a descending endpoint union: %+v after %d", row, previousID)
					return
				}
				previousID = id
			}
			runtime.Gosched()
		}
	})
	close(start)
	workers.Wait()
	if rows, current, over := tracker.SnapshotTagSessions("endpoint", "edge", 0); rows == nil || len(rows) != 0 || current != instance || over {
		t.Fatalf("after unregister: %v %q %t", rows, current, over)
	}
	for i, row := range frozen {
		if row.ID != strconv.FormatUint(live[len(live)-1-i].ID, 10) {
			t.Fatal("returned membership changed after unregister")
		}
	}
}

func TestSnapshotTagSessionsCost(t *testing.T) {
	for _, n := range []int{0, 2, 51, 1000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			tracker := NewSessionTracker()
			for range n {
				newTagTestSession(t, tracker, "edge", "edge")
			}
			measure := func(name string, limit, want int, reject bool) {
				t.Helper()
				read := func() {
					rows, instance, tooLarge := tracker.SnapshotTagSessions("endpoint", "edge", limit)
					if rows == nil || instance != tracker.instanceID || len(rows) != want || tooLarge != reject {
						t.Fatalf("n=%d limit=%d got len=%d instance=%q reject=%t", n, limit, len(rows), instance, tooLarge)
					}
				}
				const calls = 12
				allocs := testing.AllocsPerRun(calls, read)
				if want == 0 && allocs != 0 {
					t.Fatalf("%s allocated %.2f objects per call", name, allocs)
				}
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for range calls {
					read()
				}
				runtime.ReadMemStats(&after)
				t.Logf("TAG_SNAPSHOT_COST n=%d mode=%s limit=%d rows=%d too_large=%t allocs_per_call=%.2f bytes_per_call=%.2f", n, name, limit, want, reject, allocs, float64(after.TotalAlloc-before.TotalAlloc)/calls)
			}
			measure("accepted", 30000, n, false)
			if n > 0 {
				measure("rejected", n-1, 0, true)
			}
		})
	}
}
