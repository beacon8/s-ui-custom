package core

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	N "github.com/sagernet/sing/common/network"
)

func newTagTestSession(t *testing.T, tracker *SessionTracker, inbound, outbound string) *Session {
	t.Helper()
	meta := testSessionMetadata("alice", "")
	meta.Inbound, meta.RouteOutbound = inbound, outbound
	session, _, _ := tracker.newSession(meta, nil, nil, N.NetworkTCP)
	if session == nil {
		t.Fatal("synthetic session rejected")
	}
	return session
}

func TestTagSessionsStrictInterleavedPaging(t *testing.T) {
	tracker := NewSessionTracker()
	type registration struct {
		inbound, outbound string
		session           *Session
		live              bool
	}
	var history []registration
	add := func(inbound, outbound string) {
		history = append(history, registration{inbound, outbound, newTagTestSession(t, tracker, inbound, outbound), true})
	}
	remove := func(i int) {
		t.Helper()
		row := &history[i]
		tracker.leave(row.session)
		tracker.leave(row.session)
		row.live = false
		if row.session.tagLinks != ([4]tagSessionLink{}) {
			t.Fatalf("released session %d retains neighbors", row.session.ID)
		}
	}
	compare := func() {
		t.Helper()
		for _, resource := range []string{"inbound", "outbound", "endpoint"} {
			for _, tag := range []string{" tag ", "other", "tag", ""} {
				var want []uint64
				for i := len(history) - 1; i >= 0; i-- {
					row := history[i]
					in := resource != "outbound" && row.inbound == tag
					out := resource != "inbound" && row.outbound == tag
					if row.live && tag != "" && (in || out) {
						want = append(want, row.session.ID)
					}
				}
				var anchor uint64
				for offset := 0; ; offset += 2 {
					page := tracker.TagSessionsStrict(resource, tag, anchor, tracker.instanceID, 2)
					end := min(offset+2, len(want))
					var got []uint64
					for _, row := range page.Sessions {
						id, err := strconv.ParseUint(row.ID, 10, 64)
						if err != nil {
							t.Fatal(err)
						}
						got = append(got, id)
					}
					var next uint64
					if end < len(want) {
						next = want[end-1]
					}
					if !page.AnchorValid || !page.InstanceMatched || page.Total != len(want) || !slices.Equal(got, want[offset:end]) || page.NextAnchor != next {
						t.Fatalf("%s/%q after %d: got %v page=%+v want %v next=%d", resource, tag, anchor, got, page, want[offset:end], next)
					}
					if next == 0 {
						break
					}
					anchor = next
				}
			}
		}
	}

	add(" tag ", " tag ")
	add(" tag ", "other")
	add("other", " tag ")
	add(" tag ", " tag ")
	add("", " tag ")
	add("", "")
	compare()
	wrongTag := tracker.TagSessionsStrict("endpoint", "other", history[0].session.ID, tracker.instanceID, 2)
	wrongSide := tracker.TagSessionsStrict("inbound", " tag ", history[2].session.ID, tracker.instanceID, 2)
	foreign := tracker.TagSessionsStrict("endpoint", " tag ", history[3].session.ID, NewSessionTracker().instanceID, 2)
	missing := tracker.TagSessionsStrict("endpoint", " tag ", history[3].session.ID, "", 2)
	if wrongTag.AnchorValid || wrongSide.AnchorValid || foreign.AnchorValid || foreign.InstanceMatched || missing.InstanceMatched {
		t.Fatal("accepted anchor with mismatched ownership or instance")
	}
	tail := tracker.TagSessionsStrict("endpoint", " tag ", history[0].session.ID, tracker.instanceID, 2)
	if !tail.AnchorValid || len(tail.Sessions) != 0 || tail.NextAnchor != 0 {
		t.Fatalf("live tail should return a valid empty page: %+v", tail)
	}

	remove(2) // middle, outbound-only membership in the endpoint union
	compare()
	stale := tracker.TagSessionsStrict("endpoint", " tag ", history[2].session.ID, tracker.instanceID, 2)
	if stale.AnchorValid || !stale.InstanceMatched || len(stale.Sessions) != 0 {
		t.Fatalf("removed anchor should not scan for a replacement: %+v", stale)
	}
	add("other", " tag ")
	compare()
	remove(6) // new head
	compare()
	remove(0) // old tail
	add(" tag ", "")
	compare()
	for _, i := range []int{1, 3, 4, 5, 7} {
		remove(i)
	}
	compare()
	if tracker.tagSessions != nil || len(tracker.sessions) != 0 {
		t.Fatal("session indexes not cleared")
	}
}

func TestTagSessionsStrictPreservesAccountingAndClientPages(t *testing.T) {
	tracker := NewSessionTracker()
	meta := testSessionMetadata("alice", "")
	meta.Inbound, meta.RouteOutbound = "edge", "edge"
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 42, Name: "alice"})
	session, reads, writes := tracker.newSessionWithContext(ctx, meta, nil, nil, N.NetworkTCP)
	if session == nil {
		t.Fatal("synthetic session rejected")
	}
	for _, counter := range reads {
		counter.Add(13)
	}
	for _, counter := range writes {
		counter.Add(7)
	}
	id := strconv.FormatUint(session.ID, 10)
	for range 2 {
		page := tracker.TagSessionsStrict("endpoint", "edge", 0, "", 2)
		if len(page.Sessions) != 1 || page.Sessions[0].ID != id || page.Sessions[0].Upload != 13 || page.Sessions[0].Download != 7 {
			t.Fatalf("tag page counters: %+v", page)
		}
	}
	byUser := tracker.UserSessions("alice", 0, 2)
	byID := tracker.ClientSessionsStrict(42, 0, "", 2, "alice")
	if byUser.Total != 1 || len(byUser.Sessions) != 1 || byUser.Sessions[0].ID != id ||
		byID.Total != 1 || len(byID.Sessions) != 1 || byID.Sessions[0].ID != id || byID.Ambiguous {
		t.Fatalf("user and client pages: %+v / %+v", byUser, byID)
	}
	tracker.leave(session)
	if tracker.UserSessions("alice", 0, 2).Total != 0 || tracker.ClientSessionsStrict(42, 0, "", 2, "alice").Total != 0 {
		t.Fatal("session remained in user or client page after leave")
	}
	want := map[string]string{"inbound": "edge", "outbound": "edge", "user": "alice"}
	rows := *tracker.GetStats()
	type trafficKey struct {
		resource string
		up       bool
	}
	seen := make(map[trafficKey]bool)
	for _, row := range rows {
		traffic := int64(7)
		if row.Direction {
			traffic = 13
		}
		key := trafficKey{row.Resource, row.Direction}
		if seen[key] || want[row.Resource] != row.Tag || row.Traffic != traffic {
			t.Fatalf("unexpected or duplicate traffic row: %+v", row)
		}
		seen[key] = true
	}
	if len(seen) != 2*len(want) || len(*tracker.GetStats()) != 0 {
		t.Fatal("stats lost or repeated a traffic delta")
	}
}

type tagTestSlowCloser struct {
	entered chan struct{}
	release chan struct{}
	err     error
}

func (c tagTestSlowCloser) Close() error {
	close(c.entered)
	<-c.release
	return c.err
}

func TestTagSessionsStrictConcurrentCloseError(t *testing.T) {
	tracker := NewSessionTracker()
	first := newTagTestSession(t, tracker, "edge", "edge")
	left := newTagTestSession(t, tracker, "edge", "other")
	right := newTagTestSession(t, tracker, "other", "edge")
	closeErr := errors.New("synthetic close error")
	closer := tagTestSlowCloser{entered: make(chan struct{}), release: make(chan struct{}), err: closeErr}
	first.closer = closer
	release := sync.OnceFunc(func() { close(closer.release) })
	defer release()
	done := make(chan error, 1)
	go func() {
		closed, err := tracker.CloseSession(first.User, first.ID)
		if !closed {
			t.Error("first close did not remove the session")
		}
		done <- err
	}()
	select {
	case <-closer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("slow closer did not run")
	}
	read := make(chan StrictTagSessionPage, 1)
	go func() { read <- tracker.TagSessionsStrict("endpoint", "edge", first.ID, tracker.instanceID, 2) }()
	select {
	case page := <-read:
		if page.AnchorValid || page.Total != 2 || first.tagLinks != ([4]tagSessionLink{}) {
			t.Fatalf("slow close left session indexed: %+v", page)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader blocked behind slow close")
	}

	var work sync.WaitGroup
	for _, session := range []*Session{first, left, right} {
		work.Go(func() {
			tracker.leave(session)
			if closed, err := tracker.CloseSession(session.User, session.ID); closed || err != nil {
				t.Errorf("repeat close for %d: %t %v", session.ID, closed, err)
			}
			page := tracker.TagSessionsStrict("endpoint", "edge", 0, "", 2)
			if !page.AnchorValid || len(page.Sessions) != page.Total || page.Total > 2 {
				t.Errorf("inconsistent concurrent page: %+v", page)
			}
		})
	}
	work.Wait()
	release()
	select {
	case err := <-done:
		if !errors.Is(err, closeErr) {
			t.Fatalf("close error = %v, want %v", err, closeErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow closer did not finish")
	}
	if tracker.tagSessions != nil || len(tracker.sessions) != 0 || tracker.ActiveConns(first.User) != 0 {
		t.Fatal("concurrent close leaked sessions or counts")
	}
}
