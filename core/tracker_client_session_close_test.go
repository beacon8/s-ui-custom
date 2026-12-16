package core

import (
	"errors"
	"strconv"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

func crpStrictSessionID(t *testing.T, tracker *SessionTracker, clientID uint64, name string) uint64 {
	t.Helper()
	page := tracker.ClientSessions(clientID, 0, 10)
	if len(page.Sessions) == 0 {
		t.Fatalf("no session for client=%d", clientID)
	}
	id, err := strconv.ParseUint(page.Sessions[0].ID, 10, 64)
	if err != nil || id == 0 {
		t.Fatalf("invalid session id string")
	}
	return id
}

func TestClientSessionCloseStrictBindingAmbiguityAndFailure(t *testing.T) {
	tracker := NewSessionTracker()
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	p99 := identity.Principal{ClientID: 99, Name: "alice"}
	closePair := func(c, tr interface{ Close() error }) {
		_ = tr.Close()
		_ = c.Close()
	}
	targetClient, targetTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.10:50000", &p42)
	t.Cleanup(func() { closePair(targetClient, targetTracked) })
	otherClient, otherTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.11:50000", &p99)
	t.Cleanup(func() { closePair(otherClient, otherTracked) })
	unmanagedClient, unmanagedTracked := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.12:50000", nil)
	t.Cleanup(func() { closePair(unmanagedClient, unmanagedTracked) })
	targetID := crpStrictSessionID(t, tracker, 42, "alice")

	// Wrong tracker instance never removes target, even with matching ids.
	wrongInstance := tracker.CloseClientSessionStrict(42, targetID, "different-instance", "bob")
	if wrongInstance.InstanceMatched || wrongInstance.Removed || wrongInstance.Ambiguous {
		t.Fatalf("wrong instance matched=%v removed=%v ambiguous=%v", wrongInstance.InstanceMatched, wrongInstance.Removed, wrongInstance.Ambiguous)
	}
	if tracker.ClientSessions(42, 0, 10).Total != 1 {
		t.Fatal("wrong instance removed target")
	}
	// Wrong stable client id never crosses into client 42's index.
	wrongClient := tracker.CloseClientSessionStrict(99, targetID, tracker.instanceID, "bob")
	if !wrongClient.InstanceMatched || wrongClient.Removed || wrongClient.Ambiguous {
		t.Fatalf("wrong client matched=%v removed=%v ambiguous=%v", wrongClient.InstanceMatched, wrongClient.Removed, wrongClient.Ambiguous)
	}
	if tracker.ClientSessions(42, 0, 10).Total != 1 || tracker.ClientSessions(99, 0, 10).Total != 1 {
		t.Fatal("wrong client id removed or crossed sessions")
	}
	// Unmanaged same-name activity vetoes removal as ambiguity.
	ambiguous := tracker.CloseClientSessionStrict(42, targetID, tracker.instanceID, "alice")
	if !ambiguous.InstanceMatched || !ambiguous.Ambiguous || ambiguous.Removed {
		t.Fatalf("ambiguous matched=%v ambiguous=%v removed=%v", ambiguous.InstanceMatched, ambiguous.Ambiguous, ambiguous.Removed)
	}
	if tracker.ClientSessions(42, 0, 10).Total != 1 {
		t.Fatal("ambiguous close removed target")
	}
	// Remove the unmanaged session so the exact target can be closed.
	_ = unmanagedTracked.Close()
	_ = unmanagedClient.Close()

	// A failing closer is removed from the index exactly once while the close
	// failure is reported separately.
	tracker.access.Lock()
	target := tracker.sessions[targetID]
	if target == nil {
		tracker.access.Unlock()
		t.Fatal("target session missing before failure test")
	}
	failing := &failingCloser{err: errors.New("close failed")}
	target.closer = failing
	tracker.access.Unlock()
	outcome := tracker.CloseClientSessionStrict(42, targetID, tracker.instanceID, "alice")
	if !outcome.InstanceMatched || !outcome.Removed || outcome.Ambiguous || outcome.CloseErr == nil || failing.calls != 1 {
		t.Fatalf("failure close matched=%v removed=%v ambiguous=%v closerCalled=%v calls=%d", outcome.InstanceMatched, outcome.Removed, outcome.Ambiguous, outcome.CloseErr != nil, failing.calls)
	}
	if tracker.ClientSessions(42, 0, 10).Total != 0 || tracker.ClientSessions(99, 0, 10).Total != 1 {
		t.Fatal("failure close leaked target or removed unrelated client")
	}
	repeat := tracker.CloseClientSessionStrict(42, targetID, tracker.instanceID, "alice")
	if repeat.Removed || !repeat.InstanceMatched || failing.calls != 1 {
		t.Fatalf("repeat close removed=%v calls=%d", repeat.Removed, failing.calls)
	}

	// New tracker generation reusing session id 1 must not be closed by an old
	// instance-bound reference.
	next := NewSessionTracker()
	newClient, newTracked := routeSyntheticClientSession(t, next, "in", "alice", "192.0.2.20:50000", &p42)
	t.Cleanup(func() { closePair(newClient, newTracked) })
	newID := crpStrictSessionID(t, next, 42, "alice")
	stale := next.CloseClientSessionStrict(42, newID, tracker.instanceID, "bob")
	if stale.InstanceMatched || stale.Removed {
		t.Fatalf("cross-tracker close matched=%v removed=%v", stale.InstanceMatched, stale.Removed)
	}
	if next.ClientSessions(42, 0, 10).Total != 1 {
		t.Fatal("cross-tracker close removed replacement target")
	}
	fresh := next.CloseClientSessionStrict(42, newID, next.instanceID, "alice")
	if !fresh.InstanceMatched || !fresh.Removed || fresh.CloseErr != nil {
		t.Fatalf("fresh close matched=%v removed=%v closeFailed=%v", fresh.InstanceMatched, fresh.Removed, fresh.CloseErr != nil)
	}
	if next.ClientSessions(42, 0, 10).Total != 0 {
		t.Fatal("fresh close left session behind")
	}
}
