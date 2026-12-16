package service

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

func routeServiceSyntheticSession(t *testing.T, tracker *core.SessionTracker, user, clientAddr string, principal *identity.Principal) (net.Conn, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	metadata := adapter.InboundContext{
		Inbound:     "in",
		User:        user,
		Source:      M.ParseSocksaddr("198.51.100.1:40000"),
		ClientAddr:  M.ParseSocksaddr(clientAddr),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	ctx := context.Background()
	if principal != nil {
		ctx = identity.WithPrincipal(ctx, *principal)
	}
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, nil)
	return client, tracked
}

func exchangeServiceTraffic(t *testing.T, client, tracked net.Conn, up, down int) {
	t.Helper()
	if up > 0 {
		done := make(chan error, 1)
		go func() {
			_, err := client.Write(make([]byte, up))
			done <- err
		}()
		buffer := make([]byte, up)
		if _, err := io.ReadFull(tracked, buffer); err != nil {
			t.Fatalf("read upload: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("write upload: %v", err)
		}
	}
	if down > 0 {
		done := make(chan error, 1)
		go func() {
			buffer := make([]byte, down)
			_, err := io.ReadFull(client, buffer)
			done <- err
		}()
		if _, err := tracked.Write(make([]byte, down)); err != nil {
			t.Fatalf("write download: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("read download: %v", err)
		}
	}
}

func TestSessionIndexServiceStableIDRuntimeSessionsClose(t *testing.T) {
	c, _ := startSessionIndexCore(t)
	tracker := c.GetInstance().SessionTracker()
	svc := &SessionIndexService{}

	pOld := identity.Principal{ClientID: 42, Name: "alice"}
	c1, t1 := routeServiceSyntheticSession(t, tracker, "alice", "192.0.2.10:50000", &pOld)
	defer c1.Close()
	defer t1.Close()
	exchangeServiceTraffic(t, c1, t1, 5, 2)
	c2, t2 := routeServiceSyntheticSession(t, tracker, "alice", "192.0.2.11:50000", &pOld)
	defer c2.Close()
	defer t2.Close()
	exchangeServiceTraffic(t, c2, t2, 3, 1)
	pRenamed := identity.Principal{ClientID: 42, Name: "alice2"}
	c3, t3 := routeServiceSyntheticSession(t, tracker, "alice2", "192.0.2.12:50000", &pRenamed)
	defer c3.Close()
	defer t3.Close()
	exchangeServiceTraffic(t, c3, t3, 4, 4)
	pNew := identity.Principal{ClientID: 99, Name: "alice"}
	c4, t4 := routeServiceSyntheticSession(t, tracker, "alice", "192.0.2.20:50000", &pNew)
	defer c4.Close()
	defer t4.Close()
	exchangeServiceTraffic(t, c4, t4, 1, 1)
	c5, t5 := routeServiceSyntheticSession(t, tracker, "alice", "192.0.2.30:50000", nil)
	defer c5.Close()
	defer t5.Close()
	exchangeServiceTraffic(t, c5, t5, 7, 7)

	snapshot := svc.ClientRuntimeSnapshot([]uint64{42, 99, 0, 777, 42})
	if !snapshot.Running || snapshot.Instance == "" || snapshot.SampledAt <= 0 {
		t.Fatalf("snapshot header = %+v", snapshot)
	}
	if len(snapshot.Clients) != 3 {
		t.Fatalf("snapshot clients = %+v", snapshot.Clients)
	}
	if got := snapshot.Clients[0]; got.ClientID != 42 || got.Connections != 3 || got.IPCount != 3 || got.Up != 12 || got.Down != 7 {
		t.Fatalf("id42 snapshot = %+v", got)
	}
	if got := snapshot.Clients[1]; got.ClientID != 99 || got.Connections != 1 || got.IPCount != 1 || got.Up != 1 || got.Down != 1 {
		t.Fatalf("id99 snapshot = %+v", got)
	}
	if got := snapshot.Clients[2]; got.ClientID != 777 || got.Connections != 0 || got.IPCount != 0 || got.Up != 0 || got.Down != 0 || got.IPs == nil {
		t.Fatalf("unknown snapshot = %+v", got)
	}
	if len(snapshot.Clients[0].IPs) != 3 || len(snapshot.Clients[1].IPs) != 1 {
		t.Fatalf("detail snapshot IP lists = %+v / %+v", snapshot.Clients[0].IPs, snapshot.Clients[1].IPs)
	}
	summary := svc.ClientRuntimeSummarySnapshot([]uint64{42, 99, 0, 777, 42})
	if !summary.Running || summary.Instance == "" || summary.SampledAt <= 0 || len(summary.Clients) != 3 {
		t.Fatalf("summary snapshot = %+v", summary)
	}
	for i := range snapshot.Clients {
		d, s := snapshot.Clients[i], summary.Clients[i]
		if s.ClientID != d.ClientID || s.Connections != d.Connections || s.IPCount != d.IPCount || s.Up != d.Up || s.Down != d.Down {
			t.Fatalf("summary mismatch %d: detail=%+v summary=%+v", i, d, s)
		}
		if len(s.IPs) != 0 {
			t.Fatalf("summary copied IP details: %+v", s.IPs)
		}
	}

	page1, err := svc.ClientSessions(42, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !page1.Running || page1.ClientID != 42 || page1.Total != 3 || len(page1.Sessions) != 2 || page1.NextCursor == 0 || page1.SampledAt <= 0 {
		t.Fatalf("page1 = %+v", page1)
	}
	page2, err := svc.ClientSessions(42, fmt.Sprint(page1.NextCursor), 2)
	if err != nil {
		t.Fatal(err)
	}
	if page2.Total != 3 || len(page2.Sessions) != 1 || page2.NextCursor != 0 || page2.Sessions[0].ClientID != 42 {
		t.Fatalf("page2 = %+v", page2)
	}
	if _, err := svc.ClientSessions(42, "bad-cursor", 10); err == nil {
		t.Fatal("invalid cursor accepted")
	}
	page99, err := svc.ClientSessions(99, "", 10)
	if err != nil || !page99.Running || page99.Total != 1 || page99.Sessions[0].ClientID != 99 {
		t.Fatalf("id99 page = %+v, %v", page99, err)
	}
	if page0, err := svc.ClientSessions(0, "", 10); err != nil || !page0.Running || page0.Total != 0 {
		t.Fatalf("id0 page = %+v, %v", page0, err)
	}

	// The stable-id read entries are non-consuming for accounting batches.
	batch := tracker.ReadTrafficBatch()
	if len(batch.Users) != 3 {
		t.Fatalf("batch users = %+v, want id42/name buckets + id99", batch.Users)
	}
	var up42, down42, up99, down99 int64
	for _, entry := range batch.Users {
		switch entry.ClientID {
		case 42:
			up42 += entry.Up
			down42 += entry.Down
		case 99:
			up99 += entry.Up
			down99 += entry.Down
		}
	}
	if up42 != 12 || down42 != 7 || up99 != 1 || down99 != 1 {
		t.Fatalf("batch accounting changed: 42=%d/%d 99=%d/%d", up42, down42, up99, down99)
	}
	if len(batch.Unmanaged) != 1 || batch.Unmanaged[0].Tag != "alice" || batch.Unmanaged[0].Up != 7 || batch.Unmanaged[0].Down != 7 {
		t.Fatalf("unmanaged batch = %+v", batch.Unmanaged)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}

	id42, _ := parseTestUint(page1.Sessions[0].ID)
	id99, _ := parseTestUint(page99.Sessions[0].ID)
	if closed, err := svc.CloseClientSession(42, page99.Sessions[0].ID); closed || err != nil {
		t.Fatalf("cross-id close = %v %v", closed, err)
	}
	if closed, err := svc.CloseClientSession(42, page1.Sessions[0].ID); !closed || err != nil {
		t.Fatalf("close id42 session = %v %v", closed, err)
	}
	if closed, err := svc.CloseClientSession(42, page1.Sessions[0].ID); closed || err != nil {
		t.Fatalf("repeat close = %v %v", closed, err)
	}
	if closed, err := tracker.CloseClientSession(99, id42); closed || err != nil {
		t.Fatalf("core cross-id close = %v %v", closed, err)
	}
	if closed, err := svc.CloseClientSessions(42); err != nil || closed != 2 {
		t.Fatalf("CloseClientSessions(42) = %d, %v", closed, err)
	}
	if page, _ := svc.ClientSessions(42, "", 10); page.Total != 0 {
		t.Fatalf("id42 sessions remained: %+v", page)
	}
	if page, _ := svc.ClientSessions(99, "", 10); page.Total != 1 {
		t.Fatalf("id99 session was affected by id42 close: %+v", page)
	}
	if tracker.ActiveConns("alice") != 2 { // id99 + unmanaged same-name
		t.Fatalf("same-name active conns = %d, want 2", tracker.ActiveConns("alice"))
	}
	if closed, err := svc.CloseClientSessions(99); err != nil || closed != 1 {
		t.Fatalf("CloseClientSessions(99) = %d, %v", closed, err)
	}
	if page, _ := svc.ClientSessions(99, "", 10); page.Total != 0 {
		t.Fatalf("id99 sessions remained: %+v", page)
	}
	if tracker.ActiveConns("alice") != 1 { // unmanaged same-name survives
		t.Fatalf("unmanaged same-name session was closed: %d", tracker.ActiveConns("alice"))
	}
	if closed, err := tracker.CloseClientSession(0, id99); closed || err != nil {
		t.Fatalf("id0 close = %v %v", closed, err)
	}
	_ = t5.Close()
}

func parseTestUint(s string) (uint64, error) {
	var v uint64
	_, err := fmt.Sscanf(s, "%d", &v)
	return v, err
}

func TestSessionIndexServiceStoppedStableIDAvailability(t *testing.T) {
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })
	svc := &SessionIndexService{}

	snap := svc.ClientRuntimeSnapshot([]uint64{42, 99})
	if snap.Running || snap.SampledAt != 0 || len(snap.Clients) != 0 {
		t.Fatalf("stopped runtime snapshot = %+v", snap)
	}
	summary := svc.ClientRuntimeSummarySnapshot([]uint64{42, 99})
	if summary.Running || summary.SampledAt != 0 || len(summary.Clients) != 0 {
		t.Fatalf("stopped summary snapshot = %+v", summary)
	}
	page, err := svc.ClientSessions(42, "", 10)
	if err != nil || page.Running || page.SampledAt != 0 || page.Total != 0 || len(page.Sessions) != 0 {
		t.Fatalf("stopped sessions page = %+v, %v", page, err)
	}
	if _, err := svc.ClientSessions(42, "bad", 10); err == nil {
		t.Fatal("invalid cursor accepted while stopped")
	}
	if _, err := svc.CloseClientSession(42, "1"); err == nil {
		t.Fatal("CloseClientSession succeeded while stopped")
	}
	if _, err := svc.CloseClientSessions(42); err == nil {
		t.Fatal("CloseClientSessions succeeded while stopped")
	}
	if _, err := svc.CloseClientSession(0, "1"); err == nil {
		t.Fatal("validity check for id 0 missing")
	}
}

func TestSessionIndexServiceRevokeClientSessionsBatch(t *testing.T) {
	c, _ := startSessionIndexCore(t)
	tracker := c.GetInstance().SessionTracker()
	svc := &SessionIndexService{}

	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	c42, t42 := routeServiceSyntheticSession(t, tracker, "alice", "192.0.2.10:50000", &p42)
	defer c42.Close()
	defer t42.Close()
	p99 := identity.Principal{ClientID: 99, Name: "alice"}
	c99, t99 := routeServiceSyntheticSession(t, tracker, "alice", "192.0.2.11:50000", &p99)
	defer c99.Close()
	defer t99.Close()
	cUnmanaged, tUnmanaged := routeServiceSyntheticSession(t, tracker, "alice", "192.0.2.12:50000", nil)
	defer cUnmanaged.Close()
	defer tUnmanaged.Close()

	if result, err := svc.RevokeClientSessions(nil); err != nil || result.RoutedSessions != 0 || result.CarrierSessions != 0 {
		t.Fatalf("empty revoke = %+v, %v", result, err)
	}
	result, err := svc.RevokeClientSessions([]uint64{0, 42, 42})
	if err != nil {
		t.Fatal(err)
	}
	if result.RoutedSessions != 1 {
		t.Fatalf("revoke id42 routed = %d, want 1", result.RoutedSessions)
	}
	if tracker.ClientSessions(42, 0, 10).Total != 0 {
		t.Fatal("id42 routed session remained")
	}
	if page, _ := svc.ClientSessions(99, "", 10); page.Total != 1 {
		t.Fatalf("new id99 affected by id42 revoke: %+v", page)
	}
	if tracker.ActiveConns("alice") != 2 { // id99 + unmanaged same-name
		t.Fatalf("same-name active conns = %d, want 2", tracker.ActiveConns("alice"))
	}
	if again, err := svc.RevokeClientSessions([]uint64{42}); err != nil || again.RoutedSessions != 0 || again.CarrierSessions != 0 {
		t.Fatalf("repeat revoke = %+v, %v", again, err)
	}
	result, err = svc.RevokeClientSessions([]uint64{99})
	if err != nil || result.RoutedSessions != 1 {
		t.Fatalf("revoke id99 = %+v, %v", result, err)
	}
	if tracker.ActiveConns("alice") != 1 { // only unmanaged remains
		t.Fatalf("unmanaged same-name affected: conns=%d", tracker.ActiveConns("alice"))
	}
}

func TestSessionIndexServiceStoppedRevokeClientSessions(t *testing.T) {
	prev := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prev })
	svc := &SessionIndexService{}
	if _, err := svc.RevokeClientSessions([]uint64{42}); err == nil {
		t.Fatal("RevokeClientSessions succeeded while stopped")
	}
	if result, err := svc.RevokeClientSessions(nil); err != nil || result.RoutedSessions != 0 {
		t.Fatalf("empty batch on stopped core = %+v, %v", result, err)
	}
}
