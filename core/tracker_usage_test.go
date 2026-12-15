package core

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
)

func trackConnWithIdentity(t *testing.T, tracker *SessionTracker, inbound, user string, principal *identity.Principal) (net.Conn, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	metadata := adapter.InboundContext{
		Inbound:     inbound,
		User:        user,
		Source:      M.ParseSocksaddr("10.0.0.1:1234"),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	ctx := context.Background()
	if principal != nil {
		ctx = identity.WithPrincipal(ctx, *principal)
	}
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, &testOutbound{tag: "direct"})
	return client, tracked
}

func exchangeTraffic(t *testing.T, client, tracked net.Conn, up, down int) {
	t.Helper()
	if up > 0 {
		done := make(chan error, 1)
		go func() {
			_, err := client.Write(bytes.Repeat([]byte("u"), up))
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
		if _, err := tracked.Write(bytes.Repeat([]byte("d"), down)); err != nil {
			t.Fatalf("write download: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("read download: %v", err)
		}
	}
}

func batchUserMap(batch TrafficBatch) map[uint64]map[string]UserTrafficDelta {
	out := make(map[uint64]map[string]UserTrafficDelta)
	for _, entry := range batch.Users {
		byName := out[entry.ClientID]
		if byName == nil {
			byName = make(map[string]UserTrafficDelta)
			out[entry.ClientID] = byName
		}
		byName[entry.Name] = entry
	}
	return out
}

func sumClient(batch TrafficBatch, clientID uint64) (int64, int64) {
	var up, down int64
	for _, entry := range batch.Users {
		if entry.ClientID == clientID {
			up += entry.Up
			down += entry.Down
		}
	}
	return up, down
}

func TestTrafficBatchIdentityFixedAcrossRenameRecreateAndClose(t *testing.T) {
	tracker := NewSessionTracker()
	p42alice := identity.Principal{ClientID: 42, Name: "alice"}
	p42renamed := identity.Principal{ClientID: 42, Name: "alice2"}
	p99alice := identity.Principal{ClientID: 99, Name: "alice"}

	oldClient, oldTracked := trackConnWithIdentity(t, tracker, "in", "alice", &p42alice)
	defer oldClient.Close()
	exchangeTraffic(t, oldClient, oldTracked, 100, 50)

	renamedClient, renamedTracked := trackConnWithIdentity(t, tracker, "in", "alice2", &p42renamed)
	defer renamedClient.Close()
	exchangeTraffic(t, renamedClient, renamedTracked, 30, 20)

	// Delete client 42 and recreate a different client under the old name alice.
	newClient, newTracked := trackConnWithIdentity(t, tracker, "in", "alice", &p99alice)
	defer newClient.Close()
	exchangeTraffic(t, newClient, newTracked, 7, 3)

	// The already authenticated old session keeps sending after the recreate;
	// its bytes must stay on 42. Then close it and leave residual bytes behind.
	exchangeTraffic(t, oldClient, oldTracked, 11, 5)
	exchangeTraffic(t, oldClient, oldTracked, 9, 6)
	if err := oldTracked.Close(); err != nil {
		t.Fatal(err)
	}

	// Sessions captured the stable id at creation.
	sessions := tracker.Sessions()
	seenIDs := map[string]uint64{}
	for _, session := range sessions {
		seenIDs[session.User+"/"+session.Client] = session.ClientID
	}
	if seenIDs["alice2/10.0.0.1:1234"] != 42 || seenIDs["alice/10.0.0.1:1234"] != 99 {
		t.Fatalf("session identities = %+v", sessions)
	}

	batch := tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 42); up != 150 || down != 81 {
		t.Fatalf("client 42 = %d/%d, want 150/81", up, down)
	}
	if up, down := sumClient(batch, 99); up != 7 || down != 3 {
		t.Fatalf("client 99 = %d/%d, want 7/3", up, down)
	}
	users := batchUserMap(batch)
	if entry := users[42]["alice"]; entry.Up != 120 || entry.Down != 61 {
		t.Fatalf("client 42 alice = %+v, want 120/61 (closed session residual included)", entry)
	}
	if entry := users[42]["alice2"]; entry.Up != 30 || entry.Down != 20 {
		t.Fatalf("client 42 alice2 = %+v, want 30/20", entry)
	}
	if entry := users[99]["alice"]; entry.Up != 7 || entry.Down != 3 {
		t.Fatalf("client 99 alice = %+v, want 7/3", entry)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}
	_ = renamedTracked.Close()
	_ = newTracked.Close()
}

func TestTrafficBatchDelayedRoutingCapturesOldIdentity(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42})
	authPrincipal := registry.Principal("alice")
	ctx := identity.WithPrincipal(context.Background(), authPrincipal)

	// Authorization changes between authentication and routing. The session
	// must still bill the identity captured at authentication.
	registry.Replace(map[string]uint64{"alice": 99})

	tracker := NewSessionTracker()
	client, server := net.Pipe()
	defer client.Close()
	metadata := adapter.InboundContext{
		Inbound:     "in",
		User:        "alice",
		Source:      M.ParseSocksaddr("10.0.0.1:1234"),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, &testOutbound{tag: "direct"})
	defer tracked.Close()
	exchangeTraffic(t, client, tracked, 8, 4)

	newPrincipal := registry.Principal("alice")
	newClient, newTracked := trackConnWithIdentity(t, tracker, "in", "alice", &newPrincipal)
	defer newClient.Close()
	defer newTracked.Close()
	exchangeTraffic(t, newClient, newTracked, 2, 1)

	batch := tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 42); up != 8 || down != 4 {
		t.Fatalf("old identity 42 = %d/%d, want 8/4", up, down)
	}
	if up, down := sumClient(batch, 99); up != 2 || down != 1 {
		t.Fatalf("new identity 99 = %d/%d, want 2/1", up, down)
	}
}

func TestTrafficBatchUnmanagedUnidentifiedAndUDP(t *testing.T) {
	tracker := NewSessionTracker()
	staticClient, staticTracked := trackConnWithIdentity(t, tracker, "in", "static", nil)
	defer staticClient.Close()
	defer staticTracked.Close()
	exchangeTraffic(t, staticClient, staticTracked, 5, 4)

	anonClient, anonTracked := trackConnWithIdentity(t, tracker, "in", "", nil)
	defer anonClient.Close()
	defer anonTracked.Close()
	exchangeTraffic(t, anonClient, anonTracked, 3, 2)

	udpPrincipal := identity.Principal{ClientID: 77, Name: "udp-user"}
	raw := &fakePacketConn{readData: []byte("hello")}
	udpConn := tracker.RoutedPacketConnection(identity.WithPrincipal(context.Background(), udpPrincipal), raw, adapter.InboundContext{
		Inbound: "udp-in",
		User:    "udp-user",
		Source:  M.ParseSocksaddr("198.51.100.9:40000"),
	}, nil, &testOutbound{tag: "direct"})
	defer udpConn.Close()
	out := buf.As(make([]byte, 1000))
	if err := udpConn.WritePacket(out, M.Socksaddr{}); err != nil {
		t.Fatal(err)
	}
	out.Release()
	in := buf.NewSize(8)
	if _, err := udpConn.ReadPacket(in); err != nil {
		t.Fatal(err)
	}
	in.Release()

	batch := tracker.ReadTrafficBatch()
	if len(batch.Users) != 1 || batch.Users[0].ClientID != 77 || batch.Users[0].Up != 5 || batch.Users[0].Down != 1000 {
		t.Fatalf("managed users = %+v", batch.Users)
	}
	if len(batch.Unmanaged) != 1 || batch.Unmanaged[0].Tag != "static" || batch.Unmanaged[0].Up != 5 || batch.Unmanaged[0].Down != 4 {
		t.Fatalf("unmanaged = %+v", batch.Unmanaged)
	}
	if len(batch.Inbound) == 0 || len(batch.Outbound) == 0 {
		t.Fatalf("resource traffic missing: inbound=%+v outbound=%+v", batch.Inbound, batch.Outbound)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}
	empty := tracker.ReadTrafficBatch()
	if len(empty.Users) != 0 || len(empty.Unmanaged) != 0 || len(empty.Inbound) != 0 || len(empty.Outbound) != 0 {
		t.Fatalf("after ack batch not empty: %+v", empty)
	}
	if !tracker.AckTrafficBatch(empty.ID) {
		t.Fatal("acking an empty batch should succeed once")
	}
}

func TestTrafficBatchUnmanagedSameNameIsNotChargedToClientID(t *testing.T) {
	tracker := NewSessionTracker()
	managed := identity.Principal{ClientID: 42, Name: "alice"}
	managedClient, managedTracked := trackConnWithIdentity(t, tracker, "in", "alice", &managed)
	defer managedClient.Close()
	defer managedTracked.Close()
	exchangeTraffic(t, managedClient, managedTracked, 2, 2)

	unmanagedClient, unmanagedTracked := trackConnWithIdentity(t, tracker, "in", "alice", nil)
	defer unmanagedClient.Close()
	defer unmanagedTracked.Close()
	exchangeTraffic(t, unmanagedClient, unmanagedTracked, 1, 1)

	batch := tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 42); up != 2 || down != 2 {
		t.Fatalf("managed client = %d/%d, want 2/2", up, down)
	}
	if len(batch.Users) != 1 || batch.Users[0].ClientID != 42 || batch.Users[0].Name != "alice" {
		t.Fatalf("managed users = %+v", batch.Users)
	}
	if len(batch.Unmanaged) != 1 || batch.Unmanaged[0].Tag != "alice" || batch.Unmanaged[0].Up != 1 || batch.Unmanaged[0].Down != 1 {
		t.Fatalf("unmanaged same-name traffic = %+v", batch.Unmanaged)
	}
}

func TestTrafficBatchReadRetryAndInterleavedAck(t *testing.T) {
	tracker := NewSessionTracker()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	client, tracked := trackConnWithIdentity(t, tracker, "in", "alice", &principal)
	defer client.Close()
	defer tracked.Close()

	// No traffic: a batch exists, is empty and can be acknowledged once.
	if empty := tracker.ReadTrafficBatch(); len(empty.Users) != 0 || empty.ID == 0 {
		t.Fatalf("empty batch = %+v", empty)
	}
	exchangeTraffic(t, client, tracked, 10, 10)

	// First read fails before ack; re-read must include the same bytes plus new.
	first := tracker.ReadTrafficBatch()
	if up, down := sumClient(first, 42); up != 10 || down != 10 {
		t.Fatalf("first = %d/%d", up, down)
	}
	exchangeTraffic(t, client, tracked, 5, 3)
	retry := tracker.ReadTrafficBatch()
	if retry.ID == first.ID {
		t.Fatal("re-read reused batch id")
	}
	if up, down := sumClient(retry, 42); up != 15 || down != 13 {
		t.Fatalf("retry = %d/%d, want merged 15/13", up, down)
	}
	if !tracker.AckTrafficBatch(retry.ID) {
		t.Fatal("ack retry failed")
	}
	if tracker.AckTrafficBatch(retry.ID) {
		t.Fatal("duplicate ack succeeded")
	}
	if next := tracker.ReadTrafficBatch(); len(next.Users) != 0 {
		t.Fatalf("traffic after ack = %+v", next.Users)
	}

	// New traffic between read and ack is not swallowed by that ack.
	exchangeTraffic(t, client, tracked, 4, 1)
	before := tracker.ReadTrafficBatch()
	if up, down := sumClient(before, 42); up != 4 || down != 1 {
		t.Fatalf("before = %d/%d", up, down)
	}
	exchangeTraffic(t, client, tracked, 6, 2)
	if !tracker.AckTrafficBatch(before.ID) {
		t.Fatal("ack before failed")
	}
	if up, down := sumClient(tracker.ReadTrafficBatch(), 42); up != 6 || down != 2 {
		t.Fatalf("interleaved new traffic = %d/%d, want 6/2", up, down)
	}
	// Duplicate ack of the old batch must not consume the new batch's bytes.
	if tracker.AckTrafficBatch(before.ID) {
		t.Fatal("duplicate old ack succeeded")
	}
	after := tracker.ReadTrafficBatch()
	if up, down := sumClient(after, 42); up != 6 || down != 2 {
		t.Fatalf("new traffic swallowed by duplicate ack: %d/%d", up, down)
	}
	if !tracker.AckTrafficBatch(after.ID) {
		t.Fatal("ack after failed")
	}

	// Late ack of an older batch after a newer ack never lowers the watermark.
	exchangeTraffic(t, client, tracked, 3, 3)
	older := tracker.ReadTrafficBatch()
	exchangeTraffic(t, client, tracked, 2, 2)
	newer := tracker.ReadTrafficBatch()
	if !tracker.AckTrafficBatch(newer.ID) {
		t.Fatal("ack newer failed")
	}
	if !tracker.AckTrafficBatch(older.ID) {
		t.Fatal("ack older after newer failed")
	}
	if next := tracker.ReadTrafficBatch(); len(next.Users) != 0 {
		t.Fatalf("late ack regressed watermark: %+v", next.Users)
	}
}

func TestTrafficBatchOutstandingCapKeepsUnackedBytes(t *testing.T) {
	tracker := NewSessionTracker()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	client, tracked := trackConnWithIdentity(t, tracker, "in", "alice", &principal)
	defer client.Close()
	defer tracked.Close()
	exchangeTraffic(t, client, tracked, 1, 1)

	first := tracker.ReadTrafficBatch()
	for i := 0; i < MaxOutstandingTrafficBatches; i++ {
		tracker.ReadTrafficBatch()
	}
	if tracker.AckTrafficBatch(first.ID) {
		t.Fatal("evicted batch id was still ackable")
	}
	latest := tracker.ReadTrafficBatch()
	if up, down := sumClient(latest, 42); up != 1 || down != 1 {
		t.Fatalf("evicted snapshot lost bytes: %d/%d", up, down)
	}
	if !tracker.AckTrafficBatch(latest.ID) {
		t.Fatal("ack latest failed")
	}
	if next := tracker.ReadTrafficBatch(); len(next.Users) != 0 {
		t.Fatalf("bytes remained after ack: %+v", next.Users)
	}
}

func TestTrafficBatchAndLegacyGetStatsAreMutuallyExclusive(t *testing.T) {
	tracker := NewSessionTracker()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	client, tracked := trackConnWithIdentity(t, tracker, "in", "alice", &principal)
	defer client.Close()
	defer tracked.Close()

	exchangeTraffic(t, client, tracked, 10, 20)
	legacy := *tracker.GetStats()
	if len(legacy) == 0 {
		t.Fatal("legacy GetStats returned no rows")
	}
	if second := *tracker.GetStats(); len(second) != 0 {
		t.Fatalf("legacy GetStats was not destructive: %+v", second)
	}

	// Switching to batch mode after a legacy drain must not re-bill old bytes.
	batch := tracker.ReadTrafficBatch()
	if len(batch.Users) != 0 || len(batch.Inbound) != 0 || len(batch.Outbound) != 0 {
		t.Fatalf("batch re-billed legacy traffic: %+v", batch)
	}
	exchangeTraffic(t, client, tracked, 5, 5)
	batch = tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 42); up != 5 || down != 5 {
		t.Fatalf("batch = %d/%d, want 5/5", up, down)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}
	// Once batch mode is active, legacy GetStats is empty and consumes nothing.
	exchangeTraffic(t, client, tracked, 2, 1)
	if rows := *tracker.GetStats(); len(rows) != 0 {
		t.Fatalf("GetStats consumed in batch mode: %+v", rows)
	}
	next := tracker.ReadTrafficBatch()
	if up, down := sumClient(next, 42); up != 2 || down != 1 {
		t.Fatalf("after GetStats = %d/%d, want 2/1", up, down)
	}
}

func TestTrafficBatchPanelReadsDoNotConsume(t *testing.T) {
	tracker := NewSessionTracker()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	client, tracked := trackConnWithIdentity(t, tracker, "in", "alice", &principal)
	defer client.Close()
	defer tracked.Close()
	exchangeTraffic(t, client, tracked, 9, 4)

	before := speedSnapshotFor(t, tracker, "alice").Users["alice"]
	if before.Up != 9 || before.Down != 4 {
		t.Fatalf("speed before = %+v", before)
	}
	runtime := tracker.UserRuntimeSnapshot([]string{"alice"})
	if runtime.Users[0].Up != 9 || runtime.Users[0].Down != 4 {
		t.Fatalf("runtime = %+v", runtime.Users[0])
	}
	page := tracker.UserSessions("alice", 0, 10)
	if len(page.Sessions) != 1 || page.Sessions[0].ClientID != 42 {
		t.Fatalf("session page = %+v", page)
	}
	batch := tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 42); up != 9 || down != 4 {
		t.Fatalf("batch after panel reads = %d/%d, want 9/4", up, down)
	}
	after := speedSnapshotFor(t, tracker, "alice").Users["alice"]
	if after.Up != 9 || after.Down != 4 {
		t.Fatalf("speed after batch read = %+v", after)
	}
}

func TestTrafficBatchConcurrentReadAck(t *testing.T) {
	tracker := NewSessionTracker()
	principals := []identity.Principal{
		{ClientID: 42, Name: "alice"},
		{ClientID: 99, Name: "bob"},
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			principal := principals[worker%len(principals)]
			client, tracked := trackConnWithIdentity(t, tracker, "in", principal.Name, &principal)
			defer client.Close()
			defer tracked.Close()
			for i := 0; i < 120; i++ {
				done := make(chan error, 1)
				go func() {
					_, err := client.Write([]byte("x"))
					done <- err
				}()
				one := make([]byte, 1)
				if _, err := io.ReadFull(tracked, one); err != nil {
					t.Errorf("read: %v", err)
					return
				}
				if err := <-done; err != nil {
					t.Errorf("write: %v", err)
					return
				}
			}
		}(worker)
	}
	var reader sync.WaitGroup
	for readerWorker := 0; readerWorker < 2; readerWorker++ {
		reader.Add(1)
		go func() {
			defer reader.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				batch := tracker.ReadTrafficBatch()
				if batch.ID != 0 {
					tracker.AckTrafficBatch(batch.ID)
				}
				tracker.UserRuntimeSnapshot([]string{"alice", "bob"})
			}
		}()
	}
	wg.Wait()
	close(stop)
	reader.Wait()
}
