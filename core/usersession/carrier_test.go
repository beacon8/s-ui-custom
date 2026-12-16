package usersession

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

type invalidatingTestCloser struct {
	invalidated atomic.Bool
	started     chan struct{}
	release     chan struct{}
	once        sync.Once
	calls       atomic.Int64
	err         error
}

func (c *invalidatingTestCloser) InvalidateExactCarrier() { c.invalidated.Store(true) }

func (c *invalidatingTestCloser) Close() error {
	c.calls.Add(1)
	if c.started != nil {
		c.once.Do(func() { close(c.started) })
		<-c.release
	}
	return c.err
}

func TestTrackCarrierExactKeysIsolationAndCloseRace(t *testing.T) {
	registry := NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	c1 := &countingCloser{}
	c2 := &countingCloser{}
	legacy := &countingCloser{}
	t1 := registry.TrackCarrier(principal, "carrier-1", c1, nil)
	t2 := registry.TrackCarrier(principal, "carrier-2", c2, nil)
	if t1 == 0 || t2 == 0 || t1 == t2 {
		t.Fatalf("exact carrier tokens = %d/%d, want distinct nonzero", t1, t2)
	}
	if again := registry.TrackCarrier(principal, "carrier-1", c1, nil); again != 0 {
		t.Fatalf("duplicate carrier key accepted token=%d, want 0", again)
	}
	// Legacy source entry for another client never collides with exact keys.
	legacyToken := registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "bob"}, "127.0.0.1:1000", legacy)
	if legacyToken == 0 {
		t.Fatal("legacy source tracking failed")
	}
	if cut := registry.CloseClients([]uint64{42}); cut != 2 || c1.n.Load() != 1 || c2.n.Load() != 1 {
		t.Fatalf("CloseClients(42) = %d closers=%d/%d", cut, c1.n.Load(), c2.n.Load())
	}
	if legacy.n.Load() != 0 || !registry.Allowed("127.0.0.1:1000") {
		t.Fatal("exact carrier close disturbed legacy source entry/address")
	}
	registry.UnregisterCarrier("carrier-1", t1)
	// Token mismatch cannot remove a newer exact entry on the same key (unique
	// key normally, but verify token check semantics through a fresh registry).
	r2 := NewRegistry()
	cc := &countingCloser{}
	rt := r2.TrackCarrier(principal, "carrier-x", cc, nil)
	r2.UnregisterCarrier("carrier-x", rt+1)
	if cut := r2.CloseClients([]uint64{42}); cut != 1 || cc.n.Load() != 1 {
		t.Fatalf("mismatched unregister removed entry: cut=%d closer=%d", cut, cc.n.Load())
	}
	if cut := registry.KickUserSessions("bob"); cut != 1 || legacy.n.Load() != 1 {
		t.Fatalf("legacy bob kick = %d closer=%d", cut, legacy.n.Load())
	}

	// Invalidation is visible while the exact closer is blocked outside the
	// registry lock, so a late stream cannot re-register the revoked carrier.
	r3 := NewRegistry()
	blocking := &invalidatingTestCloser{started: make(chan struct{}), release: make(chan struct{})}
	token := r3.TrackCarrier(principal, "carrier-race", blocking, func() bool { return !blocking.invalidated.Load() })
	if token == 0 {
		t.Fatal("carrier-race registration failed")
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if cut := r3.CloseClients([]uint64{42}); cut != 1 {
			t.Errorf("CloseClients race cut = %d", cut)
		}
	}()
	<-blocking.started
	if !blocking.invalidated.Load() {
		t.Fatal("closer not invalidated before Close outside lock")
	}
	late := &countingCloser{}
	if lateToken := r3.TrackCarrier(principal, "carrier-race", late, func() bool { return !blocking.invalidated.Load() }); lateToken != 0 {
		t.Fatal("late stream re-registered invalidated carrier")
	}
	close(blocking.release)
	wg.Wait()
	if blocking.calls.Load() != 1 || late.n.Load() != 0 {
		t.Fatalf("blocking closer calls=%d late=%d", blocking.calls.Load(), late.n.Load())
	}

	// ErrNotClosed on an exact carrier must not block any source address.
	r4 := NewRegistry()
	miss := &invalidatingTestCloser{err: ErrNotClosed}
	if tok := r4.TrackCarrier(principal, "carrier-miss", miss, nil); tok == 0 {
		t.Fatal("carrier miss registration failed")
	}
	if cut := r4.CloseClients([]uint64{42}); cut != 1 {
		t.Fatalf("exact miss cut=%d", cut)
	}
	if !r4.Allowed("carrier-miss") || !r4.Allowed("127.0.0.1:1000") {
		t.Fatal("ErrNotClosed exact carrier muted a source address")
	}

	// CloseUsers and auth-generation invalidation cover exact entries via the
	// same user/client/auth-gen indexes.
	gen := identity.NewAuthGeneration("vless-a")
	genPrincipal := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(gen)
	r5 := NewRegistry()
	gc := &invalidatingTestCloser{}
	gt := r5.TrackCarrier(genPrincipal, "carrier-gen", gc, func() bool { return genPrincipal.AuthValidForInbound("vless-a") })
	if gt == 0 {
		t.Fatal("auth-generation carrier registration failed")
	}
	if keep := r5.CloseUsers(map[string]struct{}{"alice": {}}); keep != 0 || gc.invalidated.Load() {
		t.Fatalf("kept exact carrier closed: %d invalidated=%v", keep, gc.invalidated.Load())
	}
	if cut := r5.CloseUsers(nil); cut != 1 || !gc.invalidated.Load() || gc.calls.Load() != 1 {
		t.Fatalf("CloseUsers removed exact carrier = %d invalidated=%v calls=%d", cut, gc.invalidated.Load(), gc.calls.Load())
	}
	r6 := NewRegistry()
	gen2 := identity.NewAuthGeneration("vless-a")
	genPrincipal2 := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(gen2)
	gc2 := &invalidatingTestCloser{}
	if tok := r6.TrackCarrier(genPrincipal2, "carrier-gen2", gc2, nil); tok == 0 {
		t.Fatal("gen2 registration failed")
	}
	gen2.Retire()
	if cut := r6.CloseAuthGenerations([]*identity.AuthGeneration{gen2}); cut != 1 || gc2.calls.Load() != 1 {
		t.Fatalf("CloseAuthGenerations exact cut=%d calls=%d", cut, gc2.calls.Load())
	}
	// Validation callback false rejects before adding any entry.
	r7 := NewRegistry()
	if tok := r7.TrackCarrier(principal, "carrier-reject", &countingCloser{}, func() bool { return false }); tok != 0 {
		t.Fatalf("valid=false token=%d", tok)
	}
	if cut := r7.KickUserSessions("alice"); cut != 0 {
		t.Fatalf("rejected carrier left entry: %d", cut)
	}
}

type legacyInvalidatingCloser struct {
	invalidated atomic.Int64
	closed      atomic.Int64
}

func (c *legacyInvalidatingCloser) InvalidateExactCarrier() { c.invalidated.Add(1) }

func (c *legacyInvalidatingCloser) Close() error {
	c.closed.Add(1)
	return nil
}

func TestLegacyEntryNeverCallsExactCarrierInvalidator(t *testing.T) {
	registry := NewRegistry()
	principal := identity.Principal{ClientID: 7, Name: "legacy"}
	closer := &legacyInvalidatingCloser{}
	if tok := registry.TrackIdentity(principal, "127.0.0.1:2020", closer); tok == 0 {
		t.Fatal("legacy tracking failed")
	}
	if cut := registry.CloseClients([]uint64{7}); cut != 1 {
		t.Fatalf("legacy CloseClients cut=%d", cut)
	}
	if closer.invalidated.Load() != 0 {
		t.Fatalf("legacy closer invalidation callback called %d times", closer.invalidated.Load())
	}
	if closer.closed.Load() != 1 {
		t.Fatalf("legacy closer Close calls=%d, want 1", closer.closed.Load())
	}
}
