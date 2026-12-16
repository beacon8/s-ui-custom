package core

import (
	"context"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/pipe"
)

// This probe uses a synthetic principal to isolate what the tracker would do
// if the proxy router attached one for accounting. Real authentication and
// pipe routing are verified separately in TestOrdinaryHTTPProxyOwnership248.
func TestHTTPPipePrincipalWouldChangeLifecycle248(t *testing.T) {
	const clientID = 17
	metadata := adapter.InboundContext{Inbound: "http-in", InboundType: "http", User: "panel-user"}
	for _, withPrincipal := range []bool{false, true} {
		tracker := NewSessionTracker()
		conn, peer := pipe.Pipe()
		defer peer.Close()
		ctx := context.Background()
		wantClosed := 0
		if withPrincipal {
			// Even a principal with no auth-generation token participates in
			// the actionable stable-client session index.
			ctx = identity.WithPrincipal(ctx, identity.Principal{ClientID: clientID, Name: metadata.User})
			wantClosed = 1
		}
		tracked := tracker.RoutedConnection(ctx, conn, metadata, nil, nil)
		if tracked == nil {
			t.Fatal("tracker did not accept the test connection")
		}
		defer tracked.Close()
		if closed := tracker.CloseClientSessions(clientID); closed != wantClosed {
			t.Fatalf("principal=%v: stable-ID close count=%d want=%d", withPrincipal, closed, wantClosed)
		}
		t.Logf("principal=%v: stable-ID close count=%d", withPrincipal, wantClosed)
	}
}

func TestHTTPPipeAccountingOwnerDoesNotPromoteGenericEvidence248(t *testing.T) {
	const name, inbound, clientID = "panel-user", "http-in", 17
	ctx := context.Background()
	tracker := NewSessionTracker()
	read := func(ctx context.Context, tag string, up, down int64) {
		t.Helper()
		session, write := routeAccountingSource(t, tracker, ctx, name, tag)
		if session.ClientID != 0 || !session.usageUnmanaged || tracker.CloseClientSessions(clientID) != 0 {
			t.Fatalf("accounting evidence changed the session control identity: %+v", session)
		}
		write(up, down)
		tracker.leave(session)
	}
	read(WithTrafficOrigin(ctx, TrafficOriginPanel, clientID), inbound, 3, 4)
	conn, peer := pipe.Pipe()
	defer conn.Close()
	defer peer.Close()
	router := &proxyAuthRouter{tag: inbound, protocol: "http", owners: map[string]uint64{name: clientID}}
	tracked := router.withHTTPPipeUsageOwner(auth.ContextWithUser(ctx, name), adapter.InboundContext{Inbound: inbound, InboundType: "http"}, conn.RemoteAddr())
	read(tracked, inbound, 7, 8)
	read(tracked, "other-in", 11, 12)
	sample := tracker.DrainLegacyStats()
	want := UserTrafficDelta{ClientID: clientID, Name: name, Up: 7, Down: 8}
	if len(sample.Users) != 1 || sample.Users[0] != want || len(sample.ConfirmedUsers) != 1 || sample.ConfirmedUsers[0] != want || len(sample.UnverifiedUsers) != 0 {
		t.Fatalf("ordinary evidence or a stale tag gained stable attribution: %+v", sample)
	}
	if len(sample.UnmanagedSources) != 2 {
		t.Fatalf("generic and misrouted evidence were not kept separate: %+v", sample.UnmanagedSources)
	}
}
