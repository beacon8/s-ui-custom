package quicgrace

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usersession"

	M "github.com/sagernet/sing/common/metadata"
)

func TestLegacySourceCloserSelectionAndExactRegistrationAreMutuallyExclusive(t *testing.T) {
	t.Run("legacy-first-disposition-rejects-late-exact", func(t *testing.T) {
		sessions := NewSessions()
		registry := usersession.NewRegistry()
		listener, addr := startCarrierTestListener(t, sessions)
		client := dialCarrierClient(t, addr)
		server := acceptCarrierConn(t, listener)
		_, serverStream := openAcceptedStream(t, client, server)
		carrier := CarrierFromConn(serverStream)
		if carrier == nil {
			t.Fatal("missing exact carrier token")
		}
		source := M.SocksaddrFromNet(server.RemoteAddr()).Unwrap().String()

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		setLegacySelectionHookForTest(func(src string) {
			if src == source {
				close(entered)
				<-release
			}
		})
		t.Cleanup(func() {
			releaseFn()
			setLegacySelectionHookForTest(nil)
		})
		legacyDone := make(chan error, 1)
		go func() { legacyDone <- sessions.Closer(source).Close() }()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("timeout waiting for legacy closer selection")
		}

		// The legacy close already selected this connection and holds the
		// irreversible close disposition. A late stream must not be able to
		// publish an exact registration or claim success.
		principal := identity.Principal{ClientID: 99, Name: "bob"}
		token, ok := carrier.EnsureTracked(registry, principal)
		if ok || token != 0 {
			t.Fatalf("exact registration succeeded after legacy disposition: token=%d ok=%v", token, ok)
		}
		if kicked := registry.KickUserSessions("bob"); kicked != 0 {
			t.Fatalf("late exact registration left registry entry (kicked=%d)", kicked)
		}

		releaseFn()
		select {
		case err := <-legacyDone:
			if err != nil {
				t.Fatalf("legacy source close: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("legacy source close did not finish")
		}
		select {
		case <-client.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("legacy disposition did not close selected connection")
		}
		waitCarrierCondition(t, "legacy-won cleanup", func() bool {
			return sessions.connCount() == 0 && sessions.carrierCount() == 0
		})
		if kicked := registry.KickUserSessions("bob"); kicked != 0 {
			t.Fatalf("residual registry after legacy-won close = %d", kicked)
		}
		if token, ok := carrier.EnsureTracked(registry, principal); ok || token != 0 {
			t.Fatal("closed carrier registered after legacy close")
		}
	})

	t.Run("exact-first-survives-late-legacy-source-close", func(t *testing.T) {
		sessions := NewSessions()
		registry := usersession.NewRegistry()
		listener, addr := startCarrierTestListener(t, sessions)
		client := dialCarrierClient(t, addr)
		server := acceptCarrierConn(t, listener)
		_, serverStream := openAcceptedStream(t, client, server)
		carrier := CarrierFromConn(serverStream)
		if carrier == nil {
			t.Fatal("missing exact carrier token")
		}
		principal := identity.Principal{ClientID: 42, Name: "alice"}
		if token, ok := carrier.EnsureTracked(registry, principal); !ok || token == 0 {
			t.Fatal("exact registration failed")
		}
		source := M.SocksaddrFromNet(server.RemoteAddr()).Unwrap().String()
		if err := sessions.Closer(source).Close(); !errors.Is(err, usersession.ErrNotClosed) {
			t.Fatalf("late legacy source closer = %v, want ErrNotClosed (exact carrier skipped)", err)
		}
		_, serverStream2 := openAcceptedStream(t, client, server)
		if got := CarrierFromConn(serverStream2); got != carrier {
			t.Fatal("late legacy closer disturbed exact carrier")
		}
		waitCarrierCondition(t, "exact-first stays live", func() bool {
			return sessions.connCount() == 1 && sessions.carrierCount() == 1
		})
		if cut := registry.CloseClients([]uint64{42}); cut != 1 {
			t.Fatalf("exact carrier revoke cut = %d", cut)
		}
		waitCarrierCondition(t, "exact-first cleanup", func() bool {
			return sessions.connCount() == 0 && sessions.carrierCount() == 0
		})
	})
}

func TestCarrierCleanupOwnerWaitsBeforeListenerCloseReportsCleanup(t *testing.T) {
	sessions := NewSessions()
	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	listener, addr := startCarrierTestListener(t, sessions)
	client := dialCarrierClient(t, addr)
	server := acceptCarrierConn(t, listener)
	_, serverStream := openAcceptedStream(t, client, server)
	carrier := CarrierFromConn(serverStream)
	if carrier == nil {
		t.Fatal("missing carrier")
	}
	if token, ok := carrier.EnsureTracked(registry, principal); !ok || token == 0 {
		t.Fatal("registration failed")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	setCarrierDetachHookForTest(func(c *Carrier) {
		if c == carrier {
			close(entered)
			<-release
		}
	})
	t.Cleanup(func() {
		releaseFn()
		setCarrierDetachHookForTest(nil)
	})
	closeDone := make(chan error, 1)
	go func() { closeDone <- carrier.Close() }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for first cleanup detach pause")
	}

	// While the first cleanup owner is paused after detach, another cleanup
	// path (listener close + connection watcher) must not report completion
	// until the registry/session indexes are actually released.
	stopDone := make(chan error, 1)
	go func() { stopDone <- listener.Close() }()
	select {
	case err := <-stopDone:
		t.Fatalf("listener.Close returned before first cleanup finished: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	releaseFn()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("carrier close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("carrier close did not complete")
	}
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("listener close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listener close did not complete")
	}
	if sessions.connCount() != 0 || sessions.carrierCount() != 0 {
		t.Fatalf("cleanup left sessions=%d carriers=%d at completion", sessions.connCount(), sessions.carrierCount())
	}
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("registry entry remained at listener.Close completion: kicked=%d", kicked)
	}
	select {
	case <-client.Context().Done():
	default:
		t.Fatal("client connection not closed at cleanup completion")
	}
}

func TestCarrierCleanupFirstDetachByWatcherBlocksListenerClose(t *testing.T) {
	sessions := NewSessions()
	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	listener, addr := startCarrierTestListener(t, sessions)
	client := dialCarrierClient(t, addr)
	server := acceptCarrierConn(t, listener)
	_, serverStream := openAcceptedStream(t, client, server)
	carrier := CarrierFromConn(serverStream)
	if carrier == nil {
		t.Fatal("missing carrier")
	}
	if token, ok := carrier.EnsureTracked(registry, principal); !ok || token == 0 {
		t.Fatal("registration failed")
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	setCarrierDetachHookForTest(func(c *Carrier) {
		if c == carrier {
			close(entered)
			<-release
		}
	})
	t.Cleanup(func() {
		releaseFn()
		setCarrierDetachHookForTest(nil)
	})

	// Force the accepted connection watcher to own first detach by closing the
	// client side; it pauses inside cleanup before releasing indexes.
	_ = client.CloseWithError(0, "")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for watcher first detach pause")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- listener.Close() }()
	select {
	case err := <-stopDone:
		t.Fatalf("listener.Close returned while watcher cleanup owner paused: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	releaseFn()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("listener close: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("listener close did not complete after watcher cleanup")
	}
	if sessions.connCount() != 0 || sessions.carrierCount() != 0 {
		t.Fatalf("cleanup left sessions=%d carriers=%d at completion", sessions.connCount(), sessions.carrierCount())
	}
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("registry entry remained at watcher/listener completion: kicked=%d", kicked)
	}
}
