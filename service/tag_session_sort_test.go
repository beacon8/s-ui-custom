package service

import (
	"crypto/sha256"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alireza0/s-ui/core"
)

func TestSortedTagSessionsFreezeAndScope(t *testing.T) {
	store := newTagSortStore(20, 1<<20, 1, time.Second)
	tag := strings.Repeat("你", 90) + " exact "
	scope := tagSortScope{Auth: sha256.Sum256([]byte("cookie-a")), Generation: 1, Instance: "tracker-a", Resource: "endpoint", Tag: sha256.Sum256([]byte(tag)), Direction: "usageDesc"}
	rows := []core.SessionInfo{
		{ID: "1", Inbound: tag, Upload: math.MaxInt64, Download: math.MaxInt64, Rule: "not-for-display"},
		{ID: "2", Outbound: tag, Upload: math.MaxInt64},
		{ID: "3", Inbound: tag, Outbound: tag, Upload: math.MaxInt64},
		{ID: "3", Inbound: tag, Outbound: tag, Upload: math.MaxInt64},
		{ID: "4", Outbound: tag, Upload: math.MinInt64, Download: math.MinInt64},
	}
	calls := 0
	capture := func(limit int) ([]core.SessionInfo, string, bool) {
		calls++
		if limit != 20 {
			t.Fatalf("tracker received wrong group limit: %d", limit)
		}
		return rows, scope.Instance, false
	}
	first, err := store.page(scope, tag, "", 1, capture)
	if err != nil || first.Total != 4 || len(first.Items) != 1 || first.Items[0].ID != "1" || first.NextCursor == "" {
		t.Fatalf("unexpected descending first page: %+v err=%v", first, err)
	}
	item := first.Items[0]
	if item.TagSide != "inbound" || item.RuleMatched == nil || !*item.RuleMatched || !utf8.ValidString(item.Inbound) || len(item.Inbound) > 256 {
		t.Fatalf("raw side or bounded UTF-8 display is incorrect: %+v", item)
	}
	rows[2].Upload = 0
	rows = []core.SessionInfo{{ID: "5", Inbound: tag}}
	for _, mutation := range []func(*tagSortScope){
		func(s *tagSortScope) { s.Auth = sha256.Sum256([]byte("same-user-other-cookie")) },
		func(s *tagSortScope) { s.Generation++ },
		func(s *tagSortScope) { s.Instance = "tracker-b" },
		func(s *tagSortScope) { s.Resource = "inbound" },
		func(s *tagSortScope) { s.Tag = sha256.Sum256([]byte(strings.TrimSpace(tag))) },
		func(s *tagSortScope) { s.Direction = "usageAsc" },
	} {
		other := scope
		mutation(&other)
		if _, err := store.page(other, tag, first.NextCursor, 2, capture); err == nil || err.Code != "INVALID_CURSOR" {
			t.Fatalf("cursor escaped its scope: %+v", err)
		}
	}
	id, _, ok := store.decodeCursor(first.NextCursor)
	if !ok {
		t.Fatal("could not decode an issued cursor")
	}
	if _, err := store.page(scope, tag, store.encodeCursor(id, 4), 2, capture); err == nil || err.Code != "INVALID_CURSOR" {
		t.Fatalf("out-of-range cursor position was accepted: %+v", err)
	}
	last, err := store.page(scope, tag, first.NextCursor, 3, capture)
	if err != nil || calls != 1 || last.SampledAt != first.SampledAt || last.Total != 4 || last.NextCursor != "" {
		t.Fatalf("continuation resampled or changed metadata: %+v calls=%d err=%v", last, calls, err)
	}
	if len(last.Items) != 3 || last.Items[0].ID != "3" || last.Items[0].Upload != math.MaxInt64 || last.Items[0].TagSide != "both" ||
		last.Items[0].RuleMatched == nil || *last.Items[0].RuleMatched || last.Items[1].ID != "2" || last.Items[2].ID != "4" {
		t.Fatalf("frozen items or descending tie-break changed: %+v", last.Items)
	}
	refresh, err := store.page(scope, tag, "", 1, capture)
	if err != nil || calls != 2 || len(refresh.Items) != 1 || refresh.Items[0].ID != "5" {
		t.Fatalf("first page did not refresh: %+v calls=%d err=%v", refresh, calls, err)
	}
	ascending, _, ok := sortedTagSessionItems([]core.SessionInfo{
		{ID: "1", Inbound: tag, Upload: math.MaxInt64, Download: math.MaxInt64},
		{ID: "2", Inbound: tag, Upload: 7}, {ID: "3", Inbound: tag, Download: 7},
		{ID: "4", Inbound: tag, Upload: math.MinInt64, Download: math.MinInt64},
	}, "inbound", tag, "usageAsc")
	if !ok || len(ascending) != 4 || ascending[0].ID != "4" || ascending[1].ID != "3" || ascending[2].ID != "2" || ascending[3].ID != "1" {
		t.Fatalf("ascending sum overflow or incorrect tie order: %+v", ascending)
	}
}

func TestSortedTagSessionsResourceBudgetsAndExpiry(t *testing.T) {
	scope := tagSortScope{Instance: "tracker", Resource: "inbound", Direction: "usageAsc"}
	rows := []core.SessionInfo{{ID: "1", Inbound: "tag"}, {ID: "2", Inbound: "tag"}}
	capture := func(limit int) ([]core.SessionInfo, string, bool) {
		return rows, scope.Instance, len(rows) > limit
	}
	store := newTagSortStore(1, 1<<20, 1, time.Second)
	if _, err := store.page(scope, "tag", "", 1, capture); err == nil || err.Code != "SORT_LIMIT" {
		t.Fatalf("oversize group was not rejected: %+v", err)
	}
	store = newTagSortStore(2, 1, 1, time.Second)
	if _, err := store.page(scope, "tag", "", 1, capture); err == nil || err.Code != "SORT_BUSY" {
		t.Fatalf("byte budget was not enforced: %+v", err)
	}
	_, cost, ok := sortedTagSessionItems(rows, scope.Resource, "tag", scope.Direction)
	if !ok {
		t.Fatal("fixture projection rejected")
	}
	store = newTagSortStore(2, cost+tagSortSnapshotReserve+2*len(scope.Instance), 1, 80*time.Millisecond)
	store.builds <- struct{}{}
	if _, err := store.page(scope, "tag", "", 1, func(int) ([]core.SessionInfo, string, bool) {
		t.Fatal("busy sort still read tracker rows")
		return nil, "", false
	}); err == nil || err.Code != "SORT_BUSY" {
		t.Fatalf("build concurrency budget was not enforced: %+v", err)
	}
	<-store.builds
	first, err := store.page(scope, "tag", "", 1, capture)
	if err != nil || first.NextCursor == "" {
		t.Fatalf("could not cache a snapshot: %+v err=%v", first, err)
	}
	if _, err := store.page(scope, "tag", "", 1, capture); err == nil || err.Code != "SORT_BUSY" {
		t.Fatalf("aggregate cache budget was not enforced: %+v", err)
	}
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
wait:
	for {
		select {
		case <-deadline.C:
			t.Fatal("snapshot was not automatically reaped")
		case <-tick.C:
			store.mu.Lock()
			released := len(store.entries) == 0 && store.bytes == 0
			store.mu.Unlock()
			if released {
				break wait
			}
		}
	}
	if _, err := store.page(scope, "tag", first.NextCursor, 1, capture); err == nil || err.Code != "INVALID_CURSOR" {
		t.Fatalf("expired cursor was accepted: %+v", err)
	}
	if _, err := store.page(scope, "tag", "", 1, capture); err != nil {
		t.Fatalf("expired snapshot failed to release its budget: %+v", err)
	}
}
