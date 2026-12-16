package core

import (
	"context"
	"net"
	"testing"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

func routeSyntheticClientSession(t *testing.T, tracker *SessionTracker, inbound, user, clientAddr string, principal *identity.Principal) (net.Conn, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	metadata := adapter.InboundContext{
		Inbound:     inbound,
		User:        user,
		Source:      M.ParseSocksaddr("198.51.100.1:40000"),
		ClientAddr:  M.ParseSocksaddr(clientAddr),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	ctx := context.Background()
	if principal != nil {
		ctx = identity.WithPrincipal(ctx, *principal)
	}
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, &testOutbound{tag: "direct"})
	return client, tracked
}

func TestClientIndexStableIDIsolationPagingCloseAndRuntime(t *testing.T) {
	tracker := NewSessionTracker()
	pOld := identity.Principal{ClientID: 42, Name: "alice"}
	pRenamed := identity.Principal{ClientID: 42, Name: "alice2"}
	pNew := identity.Principal{ClientID: 99, Name: "alice"}

	c1, t1 := routeSyntheticClientSession(t, tracker, "in1", "alice", "192.0.2.10:50000", &pOld)
	defer c1.Close()
	defer t1.Close()
	exchangeTraffic(t, c1, t1, 5, 2)
	c2, t2 := routeSyntheticClientSession(t, tracker, "in1", "alice", "192.0.2.11:50000", &pOld)
	defer c2.Close()
	defer t2.Close()
	exchangeTraffic(t, c2, t2, 3, 1)
	renamedClient, renamedTracked := routeSyntheticClientSession(t, tracker, "in1", "alice2", "192.0.2.12:50000", &pRenamed)
	defer renamedClient.Close()
	defer renamedTracked.Close()
	exchangeTraffic(t, renamedClient, renamedTracked, 4, 4)
	newClient, newTracked := routeSyntheticClientSession(t, tracker, "in1", "alice", "192.0.2.20:50000", &pNew)
	defer newClient.Close()
	defer newTracked.Close()
	exchangeTraffic(t, newClient, newTracked, 1, 1)
	unmanagedClient, unmanagedTracked := routeSyntheticClientSession(t, tracker, "in1", "alice", "192.0.2.30:50000", nil)
	defer unmanagedClient.Close()
	defer unmanagedTracked.Close()
	exchangeTraffic(t, unmanagedClient, unmanagedTracked, 7, 7)

	snap := tracker.ClientRuntimeSnapshot([]uint64{42, 99, 42, 0, 777})
	if !snap.Running || snap.Instance == "" || snap.SampledAt <= 0 {
		t.Fatalf("snapshot header = %+v", snap)
	}
	if len(snap.Clients) != 3 {
		t.Fatalf("clients = %+v, want 42,99,777", snap.Clients)
	}
	id42 := snap.Clients[0]
	if id42.ClientID != 42 || id42.Connections != 3 || id42.IPCount != 3 || id42.Up != 12 || id42.Down != 7 {
		t.Fatalf("id42 runtime = %+v", id42)
	}
	id99 := snap.Clients[1]
	if id99.ClientID != 99 || id99.Connections != 1 || id99.IPCount != 1 || id99.Up != 1 || id99.Down != 1 {
		t.Fatalf("id99 runtime = %+v", id99)
	}
	unknown := snap.Clients[2]
	if unknown.ClientID != 777 || unknown.Connections != 0 || unknown.IPCount != 0 || unknown.Up != 0 || unknown.Down != 0 || unknown.IPs == nil {
		t.Fatalf("unknown runtime = %+v", unknown)
	}

	// Paging by stable id returns only that id's sessions, newest first.
	page1 := tracker.ClientSessions(42, 0, 2)
	if !page1.Running || page1.ClientID != 42 || page1.Total != 3 || len(page1.Sessions) != 2 || page1.NextCursor == 0 || page1.SampledAt <= 0 {
		t.Fatalf("page1 = %+v", page1)
	}
	for _, session := range page1.Sessions {
		if session.ClientID != 42 {
			t.Fatalf("page1 leaked session: %+v", session)
		}
	}
	page2 := tracker.ClientSessions(42, page1.NextCursor, 2)
	if page2.Total != 3 || len(page2.Sessions) != 1 || page2.NextCursor != 0 || page2.Sessions[0].ClientID != 42 {
		t.Fatalf("page2 = %+v", page2)
	}
	page99 := tracker.ClientSessions(99, 0, 10)
	if !page99.Running || page99.Total != 1 || len(page99.Sessions) != 1 || page99.Sessions[0].ClientID != 99 {
		t.Fatalf("id99 page = %+v", page99)
	}
	if unmanagedPage := tracker.ClientSessions(0, 0, 10); !unmanagedPage.Running || unmanagedPage.Total != 0 || len(unmanagedPage.Sessions) != 0 {
		t.Fatalf("id0 page = %+v", unmanagedPage)
	}
	if ghost := tracker.ClientSessions(777, 0, 10); !ghost.Running || ghost.Total != 0 || len(ghost.Sessions) != 0 {
		t.Fatalf("ghost page = %+v", ghost)
	}

	// Reading runtime/session pages does not consume the accounting batch.
	batch := tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 42); up != 12 || down != 7 {
		t.Fatalf("batch id42 = %d/%d, want 12/7", up, down)
	}
	if up, down := sumClient(batch, 99); up != 1 || down != 1 {
		t.Fatalf("batch id99 = %d/%d, want 1/1", up, down)
	}
	if len(batch.Unmanaged) != 1 || batch.Unmanaged[0].Tag != "alice" || batch.Unmanaged[0].Up != 7 || batch.Unmanaged[0].Down != 7 {
		t.Fatalf("batch unmanaged = %+v", batch.Unmanaged)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}

	// Cross-id close is rejected; close by id closes only that id's sessions.
	session99ID := page99.Sessions[0].ID
	session42ID := page1.Sessions[0].ID
	id99Val, _ := parseIntUint(session99ID)
	id42Val, _ := parseIntUint(session42ID)
	if closed, err := tracker.CloseClientSession(42, id99Val); closed || err != nil {
		t.Fatalf("cross-id close = %v %v", closed, err)
	}
	if tracker.ActiveConns("alice") == 0 || len(tracker.ClientSessions(99, 0, 10).Sessions) != 1 {
		t.Fatal("cross-id close changed sessions")
	}
	if closed, err := tracker.CloseClientSession(42, id42Val); !closed || err != nil {
		t.Fatalf("id close = %v %v", closed, err)
	}
	if again, err := tracker.CloseClientSession(42, id42Val); again || err != nil {
		t.Fatalf("repeat id close = %v %v", again, err)
	}
	if closed := tracker.CloseClientSessions(42); closed != 2 {
		t.Fatalf("CloseClientSessions(42) = %d, want 2", closed)
	}
	if tracker.ClientSessions(42, 0, 10).Total != 0 || tracker.ClientRuntimeSnapshot([]uint64{42}).Clients[0].Connections != 0 {
		t.Fatal("id42 sessions remained")
	}
	if len(tracker.ClientSessions(99, 0, 10).Sessions) != 1 {
		t.Fatal("id99 session was closed with id42")
	}
	// Unmanaged same-name session stays alive and is never addressable by id.
	if tracker.ActiveConns("alice") == 0 {
		t.Fatal("unmanaged session was lost")
	}
	if err := unmanagedTracked.Close(); err != nil {
		t.Fatal(err)
	}
	if closed := tracker.CloseClientSessions(99); closed != 1 {
		t.Fatalf("CloseClientSessions(99) = %d, want 1", closed)
	}

	tracker.access.Lock()
	defer tracker.access.Unlock()
	if len(tracker.clientSessions) != 0 || len(tracker.clientIPs) != 0 {
		t.Fatalf("client indexes not cleaned: sessions=%d ips=%d", len(tracker.clientSessions), len(tracker.clientIPs))
	}
	if len(tracker.sessions) != 0 {
		t.Fatalf("all sessions should be closed, left=%d", len(tracker.sessions))
	}
}
