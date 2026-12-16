package core

import (
	"net"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

func TestClientIPsStrictPaginationPrefixesAndRelease(t *testing.T) {
	tracker := NewSessionTracker()
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	p99 := identity.Principal{ClientID: 99, Name: "alice"}
	type pair struct {
		client  net.Conn
		tracked net.Conn
	}
	var pairs []pair
	open := func(addr string, p *identity.Principal) pair {
		c, tr := routeSyntheticClientSession(t, tracker, "in", "alice", addr, p)
		pr := pair{client: c, tracked: tr}
		pairs = append(pairs, pr)
		return pr
	}
	closeP := func(p pair) {
		_ = p.tracked.Close()
		_ = p.client.Close()
	}
	t.Cleanup(func() {
		for _, p := range pairs {
			closeP(p)
		}
	})
	ip10a := open("192.0.2.10:50000", &p42)
	ip10b := open("192.0.2.10:50001", &p42)
	open("192.0.2.11:50000", &p42)
	ip6 := open("[2001:db8:1:2::1]:50000", &p42)
	open("192.0.2.20:50000", &p99)

	first := tracker.ClientIPsStrict(42, 2, "", "", 0, "bob")
	if !first.InstanceMatched || !first.AnchorValid || first.Instance == "" || first.SampledAt <= 0 || first.Count != 3 || len(first.Entries) != 2 || first.NextAnchor == "" || first.NextAnchorSinceNano <= 0 || first.Ambiguous {
		t.Fatalf("strict first IP page matched=%v anchorValid=%v count=%d entries=%d next=%v ambiguous=%v", first.InstanceMatched, first.AnchorValid, first.Count, len(first.Entries), first.NextAnchor != "", first.Ambiguous)
	}
	if first.Entries[0].IP != "192.0.2.10/32" || first.Entries[0].Sessions != 2 || first.Entries[1].IP != "192.0.2.11/32" || first.Entries[1].Sessions != 1 {
		t.Fatalf("stable IP order/content wrong: %s/%d then %s/%d", first.Entries[0].IP, first.Entries[0].Sessions, first.Entries[1].IP, first.Entries[1].Sessions)
	}
	if first.NextAnchor != "192.0.2.11/32" || first.NextAnchorSinceNano <= 0 {
		t.Fatal("first page next anchor invalid")
	}
	second := tracker.ClientIPsStrict(42, 2, first.Instance, first.NextAnchor, first.NextAnchorSinceNano, "bob")
	if !second.InstanceMatched || !second.AnchorValid || second.Count != 3 || len(second.Entries) != 1 || second.Entries[0].IP != "2001:db8:1:2::/64" || second.NextAnchor != "" {
		t.Fatalf("strict second IP page valid=%v count=%d entries=%d nextZero=%v", second.AnchorValid, second.Count, len(second.Entries), second.NextAnchor == "")
	}
	// Missing anchor, wrong incarnation and wrong instance all reject cursor.
	missingAnchor := tracker.ClientIPsStrict(42, 1, first.Instance, "192.0.2.99/32", 1, "bob")
	if missingAnchor.AnchorValid || len(missingAnchor.Entries) != 0 {
		t.Fatal("missing IP anchor accepted")
	}
	mismatchSince := tracker.ClientIPsStrict(42, 1, first.Instance, first.Entries[0].IP, 1, "bob")
	if mismatchSince.AnchorValid || len(mismatchSince.Entries) != 0 {
		t.Fatal("wrong IP anchor incarnation accepted")
	}
	wrongInstance := tracker.ClientIPsStrict(42, 1, "other-instance", first.NextAnchor, first.NextAnchorSinceNano, "bob")
	if wrongInstance.InstanceMatched || wrongInstance.AnchorValid || len(wrongInstance.Entries) != 0 {
		t.Fatal("wrong IP cursor instance accepted")
	}
	other := tracker.ClientIPsStrict(99, 10, "", "", 0, "bob")
	if other.Count != 1 || len(other.Entries) != 1 || other.Entries[0].IP != "192.0.2.20/32" {
		t.Fatalf("client 99 isolation count=%d entries=%d", other.Count, len(other.Entries))
	}
	crossAnchor := tracker.ClientIPsStrict(42, 10, first.Instance, "192.0.2.20/32", 1, "bob")
	if crossAnchor.AnchorValid {
		t.Fatal("cross-client IP anchor accepted")
	}

	// Unmanaged same-name activity vetoes ambiguity only, without name matching.
	unmanaged := open("192.0.2.30:50000", nil)
	ambiguous := tracker.ClientIPsStrict(42, 10, "", "", 0, "alice")
	if !ambiguous.Ambiguous {
		t.Fatal("unmanaged same-name IP activity was not ambiguous")
	}
	if tracker.ClientIPsStrict(42, 10, "", "", 0, "bob").Ambiguous {
		t.Fatal("unrelated target name marked ambiguous")
	}
	closeP(unmanaged)

	// Remove the IPv6 entry: the previous cursor anchor (.11) is now the tail
	// and must return a valid empty page, not stale.
	closeP(ip6)
	tail := tracker.ClientIPsStrict(42, 2, first.Instance, first.NextAnchor, first.NextAnchorSinceNano, "bob")
	if !tail.AnchorValid || !tail.InstanceMatched || tail.Count != 2 || len(tail.Entries) != 0 || tail.NextAnchor != "" {
		t.Fatalf("tail IP anchor valid=%v count=%d entries=%d", tail.AnchorValid, tail.Count, len(tail.Entries))
	}
	afterIPv6 := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if afterIPv6.Count != 2 || len(afterIPv6.Entries) != 2 {
		t.Fatalf("IPv6 release count=%d entries=%d, want 2", afterIPv6.Count, len(afterIPv6.Entries))
	}
	// Releasing one of two sessions keeps prefix with sessions=1; second removes it.
	closeP(ip10a)
	afterOne := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if afterOne.Count != 2 || len(afterOne.Entries) != 2 || afterOne.Entries[0].IP != "192.0.2.10/32" || afterOne.Entries[0].Sessions != 1 {
		t.Fatalf("partial IP release count=%d entries=%d", afterOne.Count, len(afterOne.Entries))
	}
	closeP(ip10b)
	afterBoth := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if afterBoth.Count != 1 || len(afterBoth.Entries) != 1 || afterBoth.Entries[0].IP != "192.0.2.11/32" {
		t.Fatalf("full IP release count=%d entries=%d", afterBoth.Count, len(afterBoth.Entries))
	}
	// Removed anchor no longer valid once its IP is fully released.
	for _, p := range pairs {
		if p.tracked != nil {
			closeP(p)
		}
	}
	ended := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if ended.Count != 0 || len(ended.Entries) != 0 || ended.NextAnchor != "" || ended.Entries == nil {
		t.Fatalf("final released client count=%d entries=%d entriesNil=%v", ended.Count, len(ended.Entries), ended.Entries == nil)
	}
	staleTail := tracker.ClientIPsStrict(42, 2, first.Instance, first.NextAnchor, first.NextAnchorSinceNano, "bob")
	if staleTail.AnchorValid {
		t.Fatal("released IP anchor remained valid")
	}
}
