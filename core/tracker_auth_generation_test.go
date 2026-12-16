package core

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
)

type authTestPacketConn struct {
	closed atomic.Bool
}

func (c *authTestPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	return M.Socksaddr{}, io.ErrClosedPipe
}
func (c *authTestPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	buffer.Release()
	return nil
}
func (c *authTestPacketConn) Close() error {
	c.closed.Store(true)
	return nil
}
func (c *authTestPacketConn) LocalAddr() net.Addr              { return nil }
func (c *authTestPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *authTestPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *authTestPacketConn) SetWriteDeadline(time.Time) error { return nil }

func expectTrackedConnClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(200 * time.Millisecond))
	if _, err := conn.Write([]byte("x")); err != nil {
		return
	}
	one := make([]byte, 1)
	if _, err := conn.Read(one); err == nil {
		t.Fatal("connection remained usable after auth generation close")
	}
}

func TestCloseByAuthGenerationsClosesOnlyCapturedInvalidGeneration(t *testing.T) {
	tracker := NewSessionTracker()
	oldGen := identity.NewAuthGeneration("in-a")
	newGen := identity.NewAuthGeneration("in-a")
	otherGen := identity.NewAuthGeneration("in-b")
	pOld := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(oldGen)
	pNew := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(newGen)
	pOther := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(otherGen)
	pUnrelated := identity.Principal{ClientID: 77, Name: "bob"}

	oldClient, oldTracked := routeSyntheticClientSession(t, tracker, "in-a", "alice", "192.0.2.1:50000", &pOld)
	defer oldClient.Close()
	defer oldTracked.Close()
	exchangeTraffic(t, oldClient, oldTracked, 4, 4) // "old1"
	oldPacketRaw := &authTestPacketConn{}
	pOldCtx := identity.WithPrincipal(context.Background(), pOld)
	oldPacketTracked := tracker.RoutedPacketConnection(pOldCtx, oldPacketRaw, adapter.InboundContext{
		Inbound:     "in-a",
		User:        "alice",
		Source:      M.ParseSocksaddr("198.51.100.10:50000"),
		Destination: M.ParseSocksaddr("example.com:53"),
	}, nil, &testOutbound{tag: "direct"})
	defer oldPacketTracked.Close()

	newClient, newTracked := routeSyntheticClientSession(t, tracker, "in-a", "alice", "192.0.2.2:50000", &pNew)
	defer newClient.Close()
	defer newTracked.Close()
	exchangeTraffic(t, newClient, newTracked, 4, 4) // "new1"
	otherClient, otherTracked := routeSyntheticClientSession(t, tracker, "in-b", "alice", "192.0.2.3:50000", &pOther)
	defer otherClient.Close()
	defer otherTracked.Close()
	exchangeTraffic(t, otherClient, otherTracked, 4, 4) // "oth1"
	unrelatedClient, unrelatedTracked := routeSyntheticClientSession(t, tracker, "in-a", "bob", "192.0.2.4:50000", &pUnrelated)
	defer unrelatedClient.Close()
	defer unrelatedTracked.Close()
	exchangeTraffic(t, unrelatedClient, unrelatedTracked, 4, 4) // "unr1"
	unmanagedClient, unmanagedTracked := routeSyntheticClientSession(t, tracker, "in-a", "alice", "192.0.2.5:50000", nil)
	defer unmanagedClient.Close()
	defer unmanagedTracked.Close()
	exchangeTraffic(t, unmanagedClient, unmanagedTracked, 4, 4) // "unm1"
	// Each exchangeTraffic direction writes then reads the same size (4 bytes).
	mustReadAndAckBatch(t, tracker)

	// Mismatched inbound scope is rejected synchronously and creates no session.
	mismatchClient, mismatchTracked := routeSyntheticClientSession(t, tracker, "in-b", "alice", "192.0.2.9:50000", &pNew)
	expectTrackedConnClosed(t, mismatchClient)
	_ = mismatchTracked.Close()
	_ = mismatchClient.Close()

	if !oldGen.Retire() {
		t.Fatal("old token did not retire")
	}
	if closed := tracker.CloseByAuthGenerations([]*identity.AuthGeneration{nil, oldGen}); closed != 2 {
		t.Fatalf("CloseByAuthGenerations(old) = %d, want old TCP+UDP 2", closed)
	}
	if !oldPacketRaw.closed.Load() {
		t.Fatal("old packet session not closed")
	}
	expectTrackedConnClosed(t, oldClient)
	if closed := tracker.CloseByAuthGenerations([]*identity.AuthGeneration{oldGen}); closed != 0 {
		t.Fatalf("repeat CloseByAuthGenerations(old) = %d", closed)
	}
	if page := tracker.ClientSessions(42, 0, 10); page.Total != 2 {
		t.Fatalf("ID42 sessions after old generation close = %+v, want new+other 2", page)
	}
	// Late registration with the retired generation must not create a session
	// or account traffic.
	lateClient, lateTracked := routeSyntheticClientSession(t, tracker, "in-a", "alice", "192.0.2.10:50000", &pOld)
	expectTrackedConnClosed(t, lateClient)
	_ = lateTracked.Close()
	_ = lateClient.Close()
	if page := tracker.ClientSessions(42, 0, 10); page.Total != 2 {
		t.Fatalf("late old generation created session: %+v", page)
	}
	latePacketRaw := &authTestPacketConn{}
	latePacket := tracker.RoutedPacketConnection(pOldCtx, latePacketRaw, adapter.InboundContext{
		Inbound:     "in-a",
		User:        "alice",
		Source:      M.ParseSocksaddr("198.51.100.11:50000"),
		Destination: M.ParseSocksaddr("example.com:53"),
	}, nil, &testOutbound{tag: "direct"})
	_ = latePacket.Close()
	if !latePacketRaw.closed.Load() {
		t.Fatal("late old generation packet connection was not closed")
	}
	if page := tracker.ClientSessions(42, 0, 10); page.Total != 2 {
		t.Fatalf("late old generation packet created session: %+v", page)
	}
	// Current new credential, other inbound same ID, unrelated and unmanaged all
	// remain fully usable.
	exchangeTraffic(t, newClient, newTracked, 4, 4)     // "new2"
	exchangeTraffic(t, otherClient, otherTracked, 4, 4) // "oth2"
	exchangeTraffic(t, unrelatedClient, unrelatedTracked, 2, 2)
	exchangeTraffic(t, unmanagedClient, unmanagedTracked, 4, 4) // "unm2"
	batch := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 8 || down != 8 {
		t.Fatalf("ID42 conservation = %d/%d, want 8/8 (new2+oth2)", up, down)
	}
	if up, down := sumClient(batch, 77); up != 2 || down != 2 {
		t.Fatalf("ID77 conservation = %d/%d, want 2/2", up, down)
	}
	var unmanagedUp, unmanagedDown int64
	for _, entry := range batch.Unmanaged {
		if entry.Tag == "alice" {
			unmanagedUp += entry.Up
			unmanagedDown += entry.Down
		}
	}
	if unmanagedUp != 4 || unmanagedDown != 4 {
		t.Fatalf("unmanaged conservation = %d/%d, want 4/4", unmanagedUp, unmanagedDown)
	}
}

type blockingCloseConn struct {
	net.Conn
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingCloseConn) Close() error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return c.Conn.Close()
}

func TestCloseByAuthGenerationsBarrierRejectsLateAndPreservesNew(t *testing.T) {
	tracker := NewSessionTracker()
	oldGen := identity.NewAuthGeneration("vless-a")
	newGen := identity.NewAuthGeneration("vless-a")
	pOld := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(oldGen)
	pNew := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(newGen)

	client, server := net.Pipe()
	defer client.Close()
	blocking := &blockingCloseConn{Conn: server, started: make(chan struct{}), release: make(chan struct{})}
	metadata := adapter.InboundContext{
		Inbound:     "vless-a",
		User:        "alice",
		Source:      M.ParseSocksaddr("198.51.100.1:40000"),
		ClientAddr:  M.ParseSocksaddr("192.0.2.1:50000"),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	_ = tracker.RoutedConnection(identity.WithPrincipal(context.Background(), pOld), blocking, metadata, nil, &testOutbound{tag: "direct"})
	if !oldGen.Retire() {
		t.Fatal("old token retire failed")
	}
	done := make(chan int, 1)
	go func() { done <- tracker.CloseByAuthGenerations([]*identity.AuthGeneration{oldGen}) }()
	<-blocking.started
	// Old closer is blocked outside tracker lock. Late old registration must be
	// rejected synchronously; new-generation registration must proceed.
	lateClient, lateTracked := routeSyntheticClientSession(t, tracker, "vless-a", "alice", "192.0.2.2:50000", &pOld)
	expectTrackedConnClosed(t, lateClient)
	_ = lateTracked.Close()
	_ = lateClient.Close()
	newClient, newTracked := routeSyntheticClientSession(t, tracker, "vless-a", "alice", "192.0.2.3:50000", &pNew)
	defer newClient.Close()
	defer newTracked.Close()
	exchangeTraffic(t, newClient, newTracked, 5, 5)
	if page := tracker.ClientSessions(42, 0, 10); page.Total != 1 {
		t.Fatalf("sessions while old close blocked = %+v, want new 1", page)
	}
	close(blocking.release)
	if cut := <-done; cut != 1 {
		t.Fatalf("old close count = %d", cut)
	}
	exchangeTraffic(t, newClient, newTracked, 3, 3)
	if page := tracker.ClientSessions(42, 0, 10); page.Total != 1 {
		t.Fatalf("new session disturbed after old close: %+v", page)
	}
	batch := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 8 || down != 8 {
		t.Fatalf("new generation traffic conservation = %d/%d, want 8/8", up, down)
	}
}

func TestCloseByAuthGenerationsConcurrentRegistrationConvergesEmpty(t *testing.T) {
	const workers = 16
	for iteration := 0; iteration < 10; iteration++ {
		tracker := NewSessionTracker()
		oldGen := identity.NewAuthGeneration("vless-a")
		newGen := identity.NewAuthGeneration("vless-a")
		pOld := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(oldGen)
		pNew := identity.Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(newGen)
		start := make(chan struct{})
		type result struct {
			client  net.Conn
			tracked net.Conn
		}
		oldResults := make(chan result, workers)
		newResults := make(chan result, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(2)
			go func(i int) {
				defer wg.Done()
				<-start
				client, tracked := routeSyntheticClientSession(t, tracker, "vless-a", "alice", "192.0.2.1:50000", &pOld)
				oldResults <- result{client, tracked}
			}(i)
			go func(i int) {
				defer wg.Done()
				<-start
				client, tracked := routeSyntheticClientSession(t, tracker, "vless-a", "alice", "192.0.2.2:50000", &pNew)
				newResults <- result{client, tracked}
			}(i)
		}
		close(start)
		oldGen.Retire()
		tracker.CloseByAuthGenerations([]*identity.AuthGeneration{oldGen})
		wg.Wait()
		for i := 0; i < workers; i++ {
			old := <-oldResults
			expectTrackedConnClosed(t, old.client)
			_ = old.client.Close()
			_ = old.tracked.Close()
		}
		if page := tracker.ClientSessions(42, 0, 10); page.Total != workers {
			t.Fatalf("iteration %d sessions after concurrent retire = %+v, want only %d new", iteration, page, workers)
		}
		if closed := tracker.CloseByAuthGenerations([]*identity.AuthGeneration{oldGen}); closed != 0 {
			t.Fatalf("iteration %d repeat old close = %d", iteration, closed)
		}
		for i := 0; i < workers; i++ {
			newResult := <-newResults
			_ = newResult.client.Close()
			_ = newResult.tracked.Close()
		}
	}
}
