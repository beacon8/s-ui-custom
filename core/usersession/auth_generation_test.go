package usersession

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
)

type blockingCloser struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int64
}

func (c *blockingCloser) Close() error {
	c.calls.Add(1)
	c.once.Do(func() { close(c.started) })
	<-c.release
	return nil
}

func TestTrackIdentityRejectsRetiredGenerationAndClosesOnlyRetired(t *testing.T) {
	registry := NewRegistry()
	oldGen := identity.NewAuthGeneration("vless-a")
	newGen := identity.NewAuthGeneration("vless-a")
	otherGen := identity.NewAuthGeneration("vless-b")
	oldPrincipal := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(oldGen)
	newPrincipal := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(newGen)
	otherPrincipal := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(otherGen)
	unmanaged := identity.Principal{Name: "alice"}

	oldCloser := &countingCloser{}
	newCloser := &countingCloser{}
	otherCloser := &countingCloser{}
	unmanagedCloser := &countingCloser{}
	if token := registry.TrackIdentity(oldPrincipal, "src-old", oldCloser); token == 0 {
		t.Fatal("old carrier registration rejected while valid")
	}
	if token := registry.TrackIdentity(newPrincipal, "src-new", newCloser); token == 0 {
		t.Fatal("new carrier registration rejected")
	}
	if token := registry.TrackIdentity(otherPrincipal, "src-other", otherCloser); token == 0 {
		t.Fatal("other inbound carrier registration rejected")
	}
	if token := registry.TrackIdentity(unmanaged, "src-unmanaged", unmanagedCloser); token == 0 {
		t.Fatal("unmanaged carrier registration rejected")
	}
	if !oldGen.Retire() {
		t.Fatal("old generation did not retire")
	}
	if cut := registry.CloseAuthGenerations([]*identity.AuthGeneration{nil, oldGen}); cut != 1 || oldCloser.n.Load() != 1 {
		t.Fatalf("CloseAuthGenerations = %d closer=%d", cut, oldCloser.n.Load())
	}
	if newCloser.n.Load() != 0 || otherCloser.n.Load() != 0 || unmanagedCloser.n.Load() != 0 {
		t.Fatalf("unrelated carriers closed: new=%d other=%d unmanaged=%d", newCloser.n.Load(), otherCloser.n.Load(), unmanagedCloser.n.Load())
	}
	if !registry.Allowed("src-new") || !registry.Allowed("src-other") || !registry.Allowed("src-unmanaged") {
		t.Fatal("unrelated carriers blocked")
	}
	if cut := registry.CloseAuthGenerations([]*identity.AuthGeneration{oldGen}); cut != 0 || oldCloser.n.Load() != 1 {
		t.Fatalf("repeat CloseAuthGenerations = %d closer=%d", cut, oldCloser.n.Load())
	}
	// Late registration with an already-retired generation is rejected.
	lateCloser := &countingCloser{}
	if token := registry.TrackIdentity(oldPrincipal, "src-late", lateCloser); token != 0 {
		t.Fatalf("late retired generation registered token=%d", token)
	}
	if lateCloser.n.Load() != 0 || !registry.Allowed("src-late") {
		t.Fatal("late retired registration closed or blocked unrelated source")
	}
	registry.access.Lock()
	if len(registry.byAuthGen[oldGen]) != 0 {
		t.Fatal("retired generation index leaked")
	}
	registry.access.Unlock()
	// Repeated revocation of other/new generation must not disturb old sources
	// with a newer valid registration on the same address.
	newGen2 := identity.NewAuthGeneration("vless-a")
	newPrincipal2 := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(newGen2)
	if token := registry.TrackIdentity(newPrincipal2, "src-old", oldCloser); token == 0 {
		t.Fatal("reused source rejected for valid new generation")
	}
	newGen.Retire()
	if cut := registry.CloseAuthGenerations([]*identity.AuthGeneration{newGen}); cut != 1 || newCloser.n.Load() != 1 {
		t.Fatalf("new generation close = %d/%d", cut, newCloser.n.Load())
	}
}

func TestCloseAuthGenerationsBarrierRejectsLateRegistrationAndPreservesNew(t *testing.T) {
	registry := NewRegistry()
	oldGen := identity.NewAuthGeneration("vless-a")
	oldPrincipal := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(oldGen)
	oldCloser := &blockingCloser{started: make(chan struct{}), release: make(chan struct{})}
	if token := registry.TrackIdentity(oldPrincipal, "src", oldCloser); token == 0 {
		t.Fatal("old carrier rejected")
	}
	if !oldGen.Retire() {
		t.Fatal("old generation retire failed")
	}
	done := make(chan int, 1)
	go func() { done <- registry.CloseAuthGenerations([]*identity.AuthGeneration{oldGen}) }()
	<-oldCloser.started
	// While the old closer is still blocked outside the registry lock, late
	// old-generation registration must be rejected and a new-generation carrier
	// on the same source must register without waiting for old I/O.
	late := &countingCloser{}
	if token := registry.TrackIdentity(oldPrincipal, "src", late); token != 0 {
		t.Fatal("late old generation registered during close")
	}
	newGen := identity.NewAuthGeneration("vless-a")
	newPrincipal := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(newGen)
	newCloser := &countingCloser{}
	if token := registry.TrackIdentity(newPrincipal, "src", newCloser); token == 0 {
		t.Fatal("new generation registration blocked by old closer")
	}
	close(oldCloser.release)
	if cut := <-done; cut != 1 || oldCloser.calls.Load() != 1 {
		t.Fatalf("old close = %d calls=%d", cut, oldCloser.calls.Load())
	}
	if late.n.Load() != 0 || newCloser.n.Load() != 0 || !registry.Allowed("src") {
		t.Fatal("new registration was disturbed by old close")
	}
	newGen.Retire()
	if cut := registry.CloseAuthGenerations([]*identity.AuthGeneration{newGen}); cut != 1 || newCloser.n.Load() != 1 {
		t.Fatalf("new generation close = %d closer=%d", cut, newCloser.n.Load())
	}
}
