package core

import (
	"net"
	"net/netip"
	"testing"
	"time"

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

	// New order is first-created descending: IPv6 was created last, then .11,
	// then .10 (two sessions under the same prefix share one order entry).
	first := tracker.ClientIPsStrict(42, 2, "", "", 0, "bob")
	if !first.InstanceMatched || !first.AnchorValid || first.Instance == "" || first.SampledAt <= 0 || first.Count != 3 || len(first.Entries) != 2 || first.NextAnchor == "" || first.NextAnchorOrder == 0 || first.Ambiguous {
		t.Fatalf("strict first IP page matched=%v anchorValid=%v count=%d entries=%d next=%v ambiguous=%v", first.InstanceMatched, first.AnchorValid, first.Count, len(first.Entries), first.NextAnchor != "", first.Ambiguous)
	}
	if first.Entries[0].IP != "2001:db8:1:2::/64" || first.Entries[1].IP != "192.0.2.11/32" || first.Entries[1].Sessions != 1 {
		t.Fatalf("stable creation order wrong: first=%s second=%s/%d", first.Entries[0].IP, first.Entries[1].IP, first.Entries[1].Sessions)
	}
	if first.NextAnchor != "192.0.2.11/32" || first.NextAnchorOrder == 0 {
		t.Fatal("first page next anchor invalid")
	}
	second := tracker.ClientIPsStrict(42, 2, first.Instance, first.NextAnchor, first.NextAnchorOrder, "bob")
	if !second.InstanceMatched || !second.AnchorValid || second.Count != 3 || len(second.Entries) != 1 || second.Entries[0].IP != "192.0.2.10/32" || second.Entries[0].Sessions != 2 || second.NextAnchor != "" {
		t.Fatalf("strict second IP page valid=%v count=%d entries=%d nextZero=%v", second.AnchorValid, second.Count, len(second.Entries), second.NextAnchor == "")
	}
	missingAnchor := tracker.ClientIPsStrict(42, 1, first.Instance, "192.0.2.99/32", 1, "bob")
	if missingAnchor.AnchorValid || len(missingAnchor.Entries) != 0 {
		t.Fatal("missing IP anchor accepted")
	}
	mismatchOrder := tracker.ClientIPsStrict(42, 1, first.Instance, first.NextAnchor, first.NextAnchorOrder+1, "bob")
	if mismatchOrder.AnchorValid || len(mismatchOrder.Entries) != 0 {
		t.Fatal("wrong IP anchor generation accepted")
	}
	wrongInstance := tracker.ClientIPsStrict(42, 1, "other-instance", first.NextAnchor, first.NextAnchorOrder, "bob")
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

	unmanaged := open("192.0.2.30:50000", nil)
	ambiguous := tracker.ClientIPsStrict(42, 10, "", "", 0, "alice")
	if !ambiguous.Ambiguous {
		t.Fatal("unmanaged same-name IP activity was not ambiguous")
	}
	if tracker.ClientIPsStrict(42, 10, "", "", 0, "bob").Ambiguous {
		t.Fatal("unrelated target name marked ambiguous")
	}
	closeP(unmanaged)

	closeP(ip6)
	afterIPv6 := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if afterIPv6.Count != 2 || len(afterIPv6.Entries) != 2 || afterIPv6.Entries[0].IP != "192.0.2.11/32" || afterIPv6.Entries[1].IP != "192.0.2.10/32" {
		t.Fatal("IPv6 release order/count wrong")
	}
	closeP(ip10a)
	afterOne := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if afterOne.Count != 2 || len(afterOne.Entries) != 2 || afterOne.Entries[1].IP != "192.0.2.10/32" || afterOne.Entries[1].Sessions != 1 {
		t.Fatalf("partial IP release count=%d entries=%d", afterOne.Count, len(afterOne.Entries))
	}
	closeP(ip10b)
	afterBoth := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if afterBoth.Count != 1 || len(afterBoth.Entries) != 1 || afterBoth.Entries[0].IP != "192.0.2.11/32" {
		t.Fatalf("full IP release count=%d entries=%d", afterBoth.Count, len(afterBoth.Entries))
	}
	// Anchor .11 is now the tail: valid empty page, not stale.
	tail := tracker.ClientIPsStrict(42, 2, first.Instance, first.NextAnchor, first.NextAnchorOrder, "bob")
	if !tail.AnchorValid || !tail.InstanceMatched || tail.Count != 1 || len(tail.Entries) != 0 || tail.NextAnchor != "" {
		t.Fatalf("tail IP anchor valid=%v count=%d entries=%d", tail.AnchorValid, tail.Count, len(tail.Entries))
	}
	// Recreate the released .10 prefix: new creation order, old cursor anchor
	// .10 generation no longer valid.
	open("192.0.2.10:50000", &p42)
	recreated := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if recreated.Count != 2 || len(recreated.Entries) != 2 || recreated.Entries[0].IP != "192.0.2.10/32" || recreated.Entries[1].IP != "192.0.2.11/32" {
		t.Fatalf("recreated prefix not first in creation order: count=%d", recreated.Count)
	}
	oldAnchor := tracker.ClientIPsStrict(42, 10, first.Instance, "192.0.2.10/32", 1, "bob")
	if oldAnchor.AnchorValid {
		t.Fatal("stale old prefix generation accepted")
	}
	for _, p := range pairs {
		closeP(p)
	}
	ended := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if ended.Count != 0 || len(ended.Entries) != 0 || ended.NextAnchor != "" || ended.Entries == nil {
		t.Fatalf("final released client count=%d entries=%d entriesNil=%v", ended.Count, len(ended.Entries), ended.Entries == nil)
	}
	tracker.access.Lock()
	orderLeak := len(tracker.clientIPOrder)
	ipLeak := len(tracker.clientIPs)
	tracker.access.Unlock()
	if orderLeak != 0 || ipLeak != 0 {
		t.Fatalf("inactive client order/IP residue ips=%d order=%d", ipLeak, orderLeak)
	}
}

func TestClientIPsStrictOrderIgnoresSinceAndRecreateGeneration(t *testing.T) {
	tracker := NewSessionTracker()
	prefixes := []netip.Prefix{
		netip.MustParsePrefix("192.0.2.1/32"),
		netip.MustParsePrefix("192.0.2.2/32"),
		netip.MustParsePrefix("192.0.2.3/32"),
	}
	tracker.access.Lock()
	for _, prefix := range prefixes {
		tracker.trackClientIPLocked(42, prefix)
	}
	// Reassign displayed since values in an order opposite to creation order;
	// the new strict order must still be first-created descending, while the
	// old UserIPs view keeps its own since-desc behavior.
	tracker.clientIPs[42][prefixes[0]].since = time.Unix(300, 0)
	tracker.clientIPs[42][prefixes[1]].since = time.Unix(100, 0)
	tracker.clientIPs[42][prefixes[2]].since = time.Unix(200, 0)
	tracker.access.Unlock()
	strict := tracker.ClientIPsStrict(42, 10, "", "", 0, "bob")
	if len(strict.Entries) != 3 || strict.Entries[0].IP != "192.0.2.3/32" || strict.Entries[1].IP != "192.0.2.2/32" || strict.Entries[2].IP != "192.0.2.1/32" {
		t.Fatal("strict IP order changed by since values")
	}
	legacy := tracker.UserIPs("alice")
	_ = legacy // userIPs is separate from clientIPs; old ordering untouched.
	// Release/recreate prefix .3 gets a new tracker-local generation; an old
	// cursor anchored at old .3 generation is rejected.
	tracker.access.Lock()
	firstOrder := tracker.clientIPs[42][prefixes[2]].order
	tracker.access.Unlock()
	anchor := tracker.ClientIPsStrict(42, 1, "", "", 0, "bob")
	if len(anchor.Entries) != 1 || anchor.Entries[0].IP != "192.0.2.3/32" || anchor.NextAnchor == "" {
		t.Fatal("anchor fixture invalid")
	}
	// Remove and recreate the anchored .3 prefix; its generation advances.
	tracker.access.Lock()
	tracker.releaseClientIPLocked(42, prefixes[2])
	tracker.trackClientIPLocked(42, prefixes[2])
	if tracker.clientIPs[42][prefixes[2]].order <= firstOrder {
		tracker.access.Unlock()
		t.Fatal("recreated prefix order did not advance")
	}
	tracker.access.Unlock()
	if old := tracker.ClientIPsStrict(42, 1, anchor.Instance, anchor.NextAnchor, anchor.NextAnchorOrder, "bob"); old.AnchorValid {
		t.Fatal("old prefix generation accepted after recreate")
	}
}

func TestClientIPsStrictPageAllocationsIndependentOfTotal(t *testing.T) {
	build := func(total int) *SessionTracker {
		tracker := NewSessionTracker()
		tracker.access.Lock()
		for i := 0; i < total; i++ {
			prefix := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), 32)
			tracker.trackClientIPLocked(42, prefix)
		}
		tracker.access.Unlock()
		return tracker
	}
	small := build(30)
	large := build(3000)
	for _, tc := range []struct {
		name  string
		tr    *SessionTracker
		total int
	}{{"small", small, 30}, {"large", large, 3000}} {
		page := tc.tr.ClientIPsStrict(42, 2, "", "", 0, "bob")
		if len(page.Entries) != 2 || page.Count != tc.total {
			t.Fatalf("%s page count/entries wrong", tc.name)
		}
	}
	smallAllocs := testing.AllocsPerRun(20, func() {
		_ = small.ClientIPsStrict(42, 2, "", "", 0, "bob")
	})
	largeAllocs := testing.AllocsPerRun(20, func() {
		_ = large.ClientIPsStrict(42, 2, "", "", 0, "bob")
	})
	t.Logf("strict page allocs small=%0.f large=%0.f", smallAllocs, largeAllocs)
	if largeAllocs > smallAllocs+15 {
		t.Fatalf("page allocation grew with total IPs: small=%0.f large=%0.f", smallAllocs, largeAllocs)
	}
}
