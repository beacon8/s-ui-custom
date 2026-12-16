package core

import (
	"net"
	"strconv"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

type crpStrictSessionPair struct {
	client  net.Conn
	tracked net.Conn
	id      uint64
}

func TestClientSessionsStrictPaginationAnchorAndOldFallback(t *testing.T) {
	tracker := NewSessionTracker()
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	p99 := identity.Principal{ClientID: 99, Name: "alice"}
	var pairs []crpStrictSessionPair
	closePair := func(p crpStrictSessionPair) {
		_ = p.tracked.Close()
		_ = p.client.Close()
	}
	t.Cleanup(func() {
		for _, p := range pairs {
			closePair(p)
		}
	})
	for i := 0; i < 5; i++ {
		c, tr := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.10:50000", &p42)
		sessions := tracker.Sessions()
		var id uint64
		for _, info := range sessions {
			if info.ClientID == 42 {
				parsed, _ := strconv.ParseUint(info.ID, 10, 64)
				if parsed > id {
					id = parsed
				}
			}
		}
		pairs = append(pairs, crpStrictSessionPair{client: c, tracked: tr, id: id})
	}
	c99, tr99 := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.11:50000", &p99)
	t.Cleanup(func() {
		_ = tr99.Close()
		_ = c99.Close()
	})

	first := tracker.ClientSessionsStrict(42, 0, "", 2, "alice")
	if !first.AnchorValid || !first.InstanceMatched || first.Instance != tracker.instanceID || first.Total != 5 || len(first.Sessions) != 2 || first.NextAnchor == 0 {
		t.Fatalf("strict first page valid=%v instanceMatch=%v instanceNonempty=%v total=%d items=%d nextZero=%v", first.AnchorValid, first.InstanceMatched, first.Instance != "", first.Total, len(first.Sessions), first.NextAnchor == 0)
	}
	second := tracker.ClientSessionsStrict(42, first.NextAnchor, first.Instance, 2, "alice")
	if !second.AnchorValid || !second.InstanceMatched || second.Total != 5 || len(second.Sessions) != 2 || second.NextAnchor == 0 || second.NextAnchor == first.NextAnchor {
		t.Fatalf("strict second page valid=%v total=%d items=%d nextPresent=%v", second.AnchorValid, second.Total, len(second.Sessions), second.NextAnchor != 0)
	}
	third := tracker.ClientSessionsStrict(42, second.NextAnchor, second.Instance, 2, "alice")
	if !third.AnchorValid || third.Total != 5 || len(third.Sessions) != 1 || third.NextAnchor != 0 {
		t.Fatalf("strict third page valid=%v total=%d items=%d nextZero=%v", third.AnchorValid, third.Total, len(third.Sessions), third.NextAnchor == 0)
	}
	seen := map[string]bool{}
	for _, page := range []StrictClientSessionPage{first, second, third} {
		for _, item := range page.Sessions {
			if item.ClientID != 42 || item.ID == "" {
				t.Fatalf("item clientId=%d idPresent=%v", item.ClientID, item.ID != "")
			}
			if seen[item.ID] {
				t.Fatalf("duplicate session id across strict pages")
			}
			seen[item.ID] = true
		}
	}
	if len(seen) != 5 {
		t.Fatalf("strict walk unique=%d, want 5", len(seen))
	}
	oldest := pairs[0].id
	tail := tracker.ClientSessionsStrict(42, oldest, first.Instance, 2, "alice")
	if !tail.AnchorValid || !tail.InstanceMatched || tail.Total != 5 || len(tail.Sessions) != 0 || tail.NextAnchor != 0 {
		t.Fatalf("tail anchor valid=%v total=%d items=%d nextZero=%v", tail.AnchorValid, tail.Total, len(tail.Sessions), tail.NextAnchor == 0)
	}

	// Delete a middle anchor: strict returns invalid without scanning; old
	// ClientSessions keeps its fallback behavior and is not changed.
	deleted := pairs[2]
	closePair(deleted)
	pairs = append(pairs[:2], pairs[3:]...)
	missing := tracker.ClientSessionsStrict(42, deleted.id, first.Instance, 2, "alice")
	if missing.AnchorValid || !missing.InstanceMatched || len(missing.Sessions) != 0 {
		t.Fatalf("deleted anchor valid=%v instanceMatch=%v items=%d", missing.AnchorValid, missing.InstanceMatched, len(missing.Sessions))
	}
	legacy := tracker.ClientSessions(42, deleted.id, 2)
	if len(legacy.Sessions) == 0 {
		t.Fatal("old ClientSessions fallback behavior changed")
	}

	mismatch := tracker.ClientSessionsStrict(42, pairs[0].id, "another-instance", 2, "alice")
	if mismatch.InstanceMatched || mismatch.AnchorValid || len(mismatch.Sessions) != 0 {
		t.Fatalf("instance mismatch matched=%v anchorValid=%v items=%d", mismatch.InstanceMatched, mismatch.AnchorValid, len(mismatch.Sessions))
	}

	isolated := tracker.ClientSessionsStrict(99, 0, "", 50, "alice")
	if !isolated.AnchorValid || isolated.Total != 1 || len(isolated.Sessions) != 1 || isolated.Sessions[0].ClientID != 99 {
		t.Fatalf("id99 isolation total=%d items=%d", isolated.Total, len(isolated.Sessions))
	}

	// Unmanaged same-name activity only vetoes ambiguity; no name matching.
	cU, trU := routeSyntheticClientSession(t, tracker, "in", "alice", "192.0.2.12:50000", nil)
	t.Cleanup(func() {
		_ = trU.Close()
		_ = cU.Close()
	})
	ambiguous := tracker.ClientSessionsStrict(42, 0, "", 10, "alice")
	if !ambiguous.Ambiguous {
		t.Fatal("unmanaged same-name session was not ambiguous")
	}
	notAmbiguous := tracker.ClientSessionsStrict(42, 0, "", 10, "other-name")
	if notAmbiguous.Ambiguous {
		t.Fatal("unrelated target name was marked ambiguous")
	}
	empty := tracker.ClientSessionsStrict(999, 0, "", 10, "nobody")
	if !empty.AnchorValid || empty.Total != 0 || len(empty.Sessions) != 0 || empty.NextAnchor != 0 {
		t.Fatalf("missing client index page valid=%v total=%d items=%d", empty.AnchorValid, empty.Total, len(empty.Sessions))
	}
	missingAnchor := tracker.ClientSessionsStrict(999, 1, first.Instance, 10, "nobody")
	if missingAnchor.AnchorValid {
		t.Fatal("missing client index accepted continuation anchor")
	}
}
