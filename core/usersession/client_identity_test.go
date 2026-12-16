package usersession

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
)

func TestCloseClientsIsolatesSameNameOldNewRenamedAndUnmanaged(t *testing.T) {
	registry := NewRegistry()
	oldA := &countingCloser{}
	oldRenamed := &countingCloser{}
	newB := &countingCloser{}
	unmanaged := &countingCloser{}
	oldToken := registry.TrackIdentity(identity.Principal{ClientID: 42, Name: "alice"}, "src-old", oldA)
	registry.TrackIdentity(identity.Principal{ClientID: 42, Name: "alice-renamed"}, "src-renamed", oldRenamed)
	registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "alice"}, "src-new", newB)
	registry.TrackIdentity(identity.Principal{ClientID: 0, Name: "alice"}, "src-unmanaged", unmanaged)

	if cut := registry.CloseClients([]uint64{0, 42, 42}); cut != 2 {
		t.Fatalf("CloseClients(42) cut = %d, want 2 (old name + renamed old id)", cut)
	}
	if oldA.n.Load() != 1 || oldRenamed.n.Load() != 1 {
		t.Fatalf("old id closers = %d/%d, want 1/1", oldA.n.Load(), oldRenamed.n.Load())
	}
	if newB.n.Load() != 0 || unmanaged.n.Load() != 0 {
		t.Fatalf("new id/unmanaged closers were cut: %d/%d", newB.n.Load(), unmanaged.n.Load())
	}
	if registry.CloseClients([]uint64{42}) != 0 {
		t.Fatal("repeat CloseClients(42) matched stale carriers")
	}
	if !registry.Allowed("src-new") || !registry.Allowed("src-unmanaged") {
		t.Fatal("new id or unmanaged carrier was blocked")
	}
	// New ID carrier stays closable and unmanaged ID0 is never addressable by ID.
	if cut := registry.CloseClients([]uint64{99}); cut != 1 || newB.n.Load() != 1 {
		t.Fatalf("CloseClients(99) = %d closer=%d", cut, newB.n.Load())
	}
	if cut := registry.CloseClients([]uint64{0}); cut != 0 || unmanaged.n.Load() != 0 {
		t.Fatalf("CloseClients(0) = %d closer=%d", cut, unmanaged.n.Load())
	}
	if !registry.Allowed("src-unmanaged") {
		t.Fatal("unmanaged same-name carrier was kicked by ID close")
	}
	// Delayed callback from the revoked old carrier cannot remove new ID state.
	registry.Unregister("src-old", oldToken)
	registry.access.Lock()
	_, oldIndexed := registry.byClient[42]
	_, newIndexed := registry.byClient[99]
	unmanagedIndexed := len(registry.byClient[0])
	registry.access.Unlock()
	if oldIndexed || newIndexed || unmanagedIndexed != 0 {
		t.Fatalf("client index leak: old=%v new=%v unmanaged=%d", oldIndexed, newIndexed, unmanagedIndexed)
	}
	// Legacy name-based kick still sees the unmanaged carrier and remains compatible.
	if kicked := registry.KickUserSessions("alice"); kicked != 1 || unmanaged.n.Load() != 1 {
		t.Fatalf("legacy KickUserSessions = %d closer=%d", kicked, unmanaged.n.Load())
	}
}

func TestPermanentRevokeVersusActiveKickBlockWindows(t *testing.T) {
	t.Run("no-closer", func(t *testing.T) {
		registry := NewRegistry()
		registry.BindIdentity(identity.Principal{ClientID: 42, Name: "alice"}, "src-perm")
		registry.BindIdentity(identity.Principal{ClientID: 99, Name: "alice"}, "src-kick")
		if cut := registry.CloseClients([]uint64{42}); cut != 1 {
			t.Fatalf("permanent revoke cut = %d", cut)
		}
		if kicked := registry.KickClient(99); kicked != 1 {
			t.Fatalf("active kick = %d", kicked)
		}
		if registry.Allowed("src-perm") || registry.Allowed("src-kick") {
			t.Fatal("blocked sources allowed immediately")
		}
		setBlockAge(registry, "src-perm", kickMuteWindow+time.Second)
		setBlockAge(registry, "src-kick", kickMuteWindow+time.Second)
		if registry.Allowed("src-perm") {
			t.Fatal("permanent revoke mute lifted after temporary kick window")
		}
		if !registry.Allowed("src-kick") {
			t.Fatal("active kick mute did not lift after kickMuteWindow")
		}
		setBlockAge(registry, "src-perm", blockTimeout+time.Second)
		if !registry.Allowed("src-perm") {
			t.Fatal("permanent backstop block did not expire")
		}
	})

	t.Run("closer-not-located", func(t *testing.T) {
		registry := NewRegistry()
		registry.TrackIdentity(identity.Principal{ClientID: 42, Name: "alice"}, "src-perm-miss", missingSession{})
		registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "alice"}, "src-kick-miss", missingSession{})
		if cut := registry.CloseClients([]uint64{42}); cut != 1 {
			t.Fatalf("permanent missing close cut = %d", cut)
		}
		if kicked := registry.KickClient(99); kicked != 1 {
			t.Fatalf("active missing kick = %d", kicked)
		}
		if registry.Allowed("src-perm-miss") || registry.Allowed("src-kick-miss") {
			t.Fatal("missing closer sources allowed immediately")
		}
		setBlockAge(registry, "src-perm-miss", kickMuteWindow+time.Second)
		setBlockAge(registry, "src-kick-miss", kickMuteWindow+time.Second)
		if registry.Allowed("src-perm-miss") {
			t.Fatal("ErrNotClosed permanent revoke treated as 30s temporary kick")
		}
		if !registry.Allowed("src-kick-miss") {
			t.Fatal("ErrNotClosed active kick mute did not lift")
		}
		setBlockAge(registry, "src-perm-miss", blockTimeout+time.Second)
		if !registry.Allowed("src-perm-miss") {
			t.Fatal("permanent ErrNotClosed block did not expire")
		}
	})
}

func setBlockAge(registry *Registry, source string, age time.Duration) {
	registry.access.Lock()
	if b := registry.blocked[source]; b != nil {
		b.at = time.Now().Add(-age)
	}
	registry.access.Unlock()
}

func TestTrackIdentityTokenSourceReuseAndDelayedCallbacks(t *testing.T) {
	t.Run("source-reuse-old-unregister-noop", func(t *testing.T) {
		registry := NewRegistry()
		oldCloser := &countingCloser{}
		newCloser := &countingCloser{}
		oldToken := registry.TrackIdentity(identity.Principal{ClientID: 42, Name: "alice"}, "src", oldCloser)
		newToken := registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "alice"}, "src", newCloser)
		if oldToken == newToken {
			t.Fatal("source reuse reused registration token")
		}
		registry.Unregister("src", oldToken)
		if !registry.Allowed("src") {
			t.Fatal("new registration was blocked by old callback")
		}
		if cut := registry.CloseClients([]uint64{99}); cut != 1 || newCloser.n.Load() != 1 {
			t.Fatalf("new registration lost after old Unregister: cut=%d closed=%d", cut, newCloser.n.Load())
		}
		if oldCloser.n.Load() != 0 {
			t.Fatal("old closer was closed by new registration")
		}
	})

	t.Run("old-unregister-cannot-clear-new-block", func(t *testing.T) {
		registry := NewRegistry()
		blockedCloser := &countingCloser{}
		// New registration after permanent mute is allowed and clears the mute.
		registry.BindIdentity(identity.Principal{ClientID: 42, Name: "alice"}, "src-block")
		registry.CloseClients([]uint64{42})
		if registry.Allowed("src-block") {
			t.Fatal("expected mute")
		}
		newCloser := &countingCloser{}
		token := registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "alice"}, "src-block", newCloser)
		if !registry.Allowed("src-block") {
			t.Fatal("new registration did not clear old mute")
		}
		// A stale callback with an old token leaves the new registration intact.
		registry.Unregister("src-block", token+1000)
		if !registry.Allowed("src-block") {
			t.Fatal("stale callback blocked new registration")
		}
		if cut := registry.CloseClients([]uint64{99}); cut != 1 || newCloser.n.Load() != 1 {
			t.Fatalf("new carrier lost after stale callback: %d/%d", cut, newCloser.n.Load())
		}
		_ = blockedCloser
	})

	t.Run("late-err-not-closed-cannot-block-new-registration", func(t *testing.T) {
		registry := NewRegistry()
		closer := &blockingMissingCloser{started: make(chan struct{}), release: make(chan struct{})}
		registry.TrackIdentity(identity.Principal{ClientID: 42, Name: "alice"}, "src-reuse", closer)
		done := make(chan int, 1)
		go func() { done <- registry.CloseClients([]uint64{42}) }()
		select {
		case <-closer.started:
		case <-time.After(2 * time.Second):
			t.Fatal("closer did not start")
		}
		newCloser := &countingCloser{}
		registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "alice"}, "src-reuse", newCloser)
		close(closer.release)
		if cut := <-done; cut != 1 {
			t.Fatalf("revoke cut = %d", cut)
		}
		if !registry.Allowed("src-reuse") {
			t.Fatal("late ErrNotClosed from old closer blocked new registration")
		}
		if cut := registry.CloseClients([]uint64{99}); cut != 1 || newCloser.n.Load() != 1 {
			t.Fatalf("new source was closed by old callback: cut=%d closer=%d", cut, newCloser.n.Load())
		}
	})
}

type blockingMissingCloser struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (c *blockingMissingCloser) Close() error {
	c.once.Do(func() {
		close(c.started)
		<-c.release
	})
	return ErrNotClosed
}

func TestSweepKeepsLiveCloserCarriers(t *testing.T) {
	registry := NewRegistry()
	closer := &countingCloser{}
	registry.TrackIdentity(identity.Principal{ClientID: 42, Name: "alice"}, "src-live", closer)
	registry.access.Lock()
	registry.sources["src-live"].lastSeen = time.Now().Add(-2 * idleTimeout)
	registry.swept = time.Time{}
	registry.access.Unlock()
	// A new source triggers sweep.
	registry.Bind("bob", "src-new")
	if cut := registry.CloseClients([]uint64{42}); cut != 1 || closer.n.Load() != 1 {
		t.Fatalf("sweep forgot live closer carrier: cut=%d closed=%d", cut, closer.n.Load())
	}
}

func TestClientCarriersConcurrentBindCloseRace(t *testing.T) {
	registry := NewRegistry()
	var wg sync.WaitGroup
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				source := fmt.Sprintf("10.0.0.%d:%d", worker, 1000+i%7)
				id := uint64(42 + worker%3)
				var closer countingCloser
				token := registry.TrackIdentity(identity.Principal{ClientID: id, Name: "alice"}, source, &closer)
				registry.Allowed(source)
				if i%3 == 0 {
					registry.CloseClients([]uint64{id})
				} else if i%3 == 1 {
					registry.KickClient(id)
				} else {
					registry.Unregister(source, token)
				}
			}
		}(worker)
	}
	wg.Wait()
	registry.CloseClients([]uint64{42, 43, 44})
	registry.access.Lock()
	defer registry.access.Unlock()
	for _, set := range registry.byClient {
		// Remaining sources may only exist as mute-only entries without closer,
		// never with stale closeable carriers.
		for source := range set {
			if e := registry.sources[source]; e != nil && e.closer != nil {
				t.Fatalf("stale closeable carrier remained for %s", source)
			}
		}
	}
}
