package core

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/trafficcontrol"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
)

func TestAbsorbPreservesOuterStreamCounterWrappers(t *testing.T) {
	tracker := NewSessionTracker()
	client, server := net.Pipe()
	defer client.Close()
	innerBuf := buf.NewSize(2)
	_, _ = innerBuf.Write([]byte("cd"))
	outerBuf := buf.NewSize(2)
	_, _ = outerBuf.Write([]byte("ab"))
	cached := bufio.NewCachedConn(bufio.NewCachedConn(server, innerBuf), outerBuf)
	var outerRead, outerWrite atomic.Int64
	counted := bufio.NewInt64CounterConn(cached, []*atomic.Int64{&outerRead}, []*atomic.Int64{&outerWrite})
	tracked := tracker.RoutedConnection(context.Background(), counted, adapter.InboundContext{
		Inbound: "in", User: "alice",
		Source: M.ParseSocksaddr("10.0.0.1:1234"), Destination: M.ParseSocksaddr("example.com:443"),
	}, nil, &testOutbound{tag: "direct"})
	defer tracked.Close()

	// Short 1-byte reads preserve ab+cd order and count once in both layers.
	for i, want := range []byte("abcd") {
		one := make([]byte, 1)
		if _, err := io.ReadFull(tracked, one); err != nil {
			t.Fatalf("short read %d: %v", i, err)
		}
		if one[0] != want {
			t.Fatalf("short read %d = %q, want %q", i, one[0], want)
		}
	}
	if got := outerRead.Load(); got != 4 {
		t.Fatalf("outer read counter after cached bytes = %d, want 4", got)
	}
	if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"].Up; got != 4 {
		t.Fatalf("inner tracker upload after cached bytes = %d, want 4", got)
	}

	go func() { _, _ = client.Write([]byte("efgh")) }()
	live := make([]byte, 4)
	if _, err := io.ReadFull(tracked, live); err != nil || string(live) != "efgh" {
		t.Fatalf("live bytes = %q, %v", live, err)
	}
	if got := outerRead.Load(); got != 8 {
		t.Fatalf("outer read counter after live bytes = %d, want 8", got)
	}
	if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"].Up; got != 8 {
		t.Fatalf("inner tracker upload after live bytes = %d, want 8", got)
	}

	downDone := make(chan error, 1)
	go func() {
		data := make([]byte, 3)
		_, err := io.ReadFull(client, data)
		downDone <- err
	}()
	if _, err := tracked.Write([]byte("123")); err != nil {
		t.Fatal(err)
	}
	if err := <-downDone; err != nil {
		t.Fatal(err)
	}
	if got := outerWrite.Load(); got != 3 {
		t.Fatalf("outer write counter = %d, want 3", got)
	}
	if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"].Down; got != 3 {
		t.Fatalf("inner tracker download = %d, want 3", got)
	}
	batch := tracker.ReadTrafficBatch()
	if len(batch.Unmanaged) != 1 || batch.Unmanaged[0].Up != 8 || batch.Unmanaged[0].Down != 3 {
		t.Fatalf("inner batch traffic = %+v, want 8/3", batch.Unmanaged)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}
}

func TestAbsorbUnreadAndShortReadCloseDoNotPreCount(t *testing.T) {
	t.Run("unread-close", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		defer client.Close()
		outerBuf := buf.NewSize(4)
		_, _ = outerBuf.Write([]byte("unrd"))
		cached := bufio.NewCachedConn(server, outerBuf)
		var outerRead, outerWrite atomic.Int64
		counted := bufio.NewInt64CounterConn(cached, []*atomic.Int64{&outerRead}, []*atomic.Int64{&outerWrite})
		tracked := tracker.RoutedConnection(context.Background(), counted, adapter.InboundContext{
			Inbound: "in", User: "alice",
			Source: M.ParseSocksaddr("10.0.0.1:1234"),
		}, nil, &testOutbound{tag: "direct"})
		if err := tracked.Close(); err != nil {
			t.Fatal(err)
		}
		if outerRead.Load() != 0 || outerWrite.Load() != 0 {
			t.Fatalf("unread close pre-counted outer traffic: read=%d write=%d", outerRead.Load(), outerWrite.Load())
		}
		if outerBuf.Len() != 0 {
			t.Fatalf("unread cached buffer was not released: len=%d", outerBuf.Len())
		}
		if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"]; got.Up != 0 || got.Down != 0 {
			t.Fatalf("unread close pre-counted inner traffic: %+v", got)
		}
		batch := tracker.ReadTrafficBatch()
		if len(batch.Users)+len(batch.Unmanaged)+len(batch.Inbound)+len(batch.Outbound) != 0 {
			t.Fatalf("unread close produced batch entries: %+v", batch)
		}
	})

	t.Run("short-read-close", func(t *testing.T) {
		tracker := NewSessionTracker()
		client, server := net.Pipe()
		defer client.Close()
		outerBuf := buf.NewSize(4)
		_, _ = outerBuf.Write([]byte("wxyz"))
		cached := bufio.NewCachedConn(server, outerBuf)
		var outerRead atomic.Int64
		counted := bufio.NewInt64CounterConn(cached, []*atomic.Int64{&outerRead}, nil)
		tracked := tracker.RoutedConnection(context.Background(), counted, adapter.InboundContext{
			Inbound: "in", User: "alice",
			Source: M.ParseSocksaddr("10.0.0.1:1234"),
		}, nil, &testOutbound{tag: "direct"})
		one := make([]byte, 1)
		if _, err := io.ReadFull(tracked, one); err != nil || one[0] != 'w' {
			t.Fatalf("first byte = %q, %v", one, err)
		}
		if err := tracked.Close(); err != nil {
			t.Fatal(err)
		}
		if outerRead.Load() != 1 {
			t.Fatalf("short-read close outer count = %d, want 1", outerRead.Load())
		}
		if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"].Up; got != 1 {
			t.Fatalf("short-read close inner count = %d, want 1", got)
		}
		if outerBuf.Len() != 0 {
			t.Fatalf("remaining cached buffer not released: len=%d", outerBuf.Len())
		}
	})
}

func TestAbsorbPreservesOuterPacketCounterWrappers(t *testing.T) {
	tracker := NewSessionTracker()
	raw := &recordingPacketConn{}
	packetBuf := buf.NewSize(3)
	_, _ = packetBuf.Write([]byte("pkt"))
	destination := M.ParseSocksaddr("203.0.113.9:53")
	cached := bufio.NewCachedPacketConn(raw, packetBuf, destination)
	var readBytes, readPackets, writeBytes, writePackets atomic.Int64
	counted := bufio.NewInt64CounterPacketConn(cached,
		[]*atomic.Int64{&readBytes}, []*atomic.Int64{&readPackets},
		[]*atomic.Int64{&writeBytes}, []*atomic.Int64{&writePackets})
	tracked := tracker.RoutedPacketConnection(context.Background(), counted, adapter.InboundContext{
		Inbound: "udp-in", User: "alice",
		Source: M.ParseSocksaddr("10.0.0.1:1234"), Destination: destination,
	}, nil, &testOutbound{tag: "direct"})
	defer tracked.Close()

	buffer := buf.NewSize(16)
	defer buffer.Release()
	gotDest, err := tracked.ReadPacket(buffer)
	if err != nil || gotDest.String() != destination.String() || string(buffer.Bytes()) != "pkt" {
		t.Fatalf("cached packet = %q %v %v", buffer.Bytes(), gotDest, err)
	}
	if readBytes.Load() != 3 || readPackets.Load() != 1 {
		t.Fatalf("outer read counters = bytes %d packets %d, want 3/1", readBytes.Load(), readPackets.Load())
	}
	if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"].Up; got != 3 {
		t.Fatalf("inner packet upload = %d, want 3", got)
	}
	out := buf.As([]byte("ok"))
	if err := tracked.WritePacket(out, destination); err != nil {
		t.Fatal(err)
	}
	if writeBytes.Load() != 2 || writePackets.Load() != 1 {
		t.Fatalf("outer write counters = bytes %d packets %d, want 2/1", writeBytes.Load(), writePackets.Load())
	}
	if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"].Down; got != 2 {
		t.Fatalf("inner packet download = %d, want 2", got)
	}
	// Unread packet close: no pre-count, buffer released.
	tracker2 := NewSessionTracker()
	raw2 := &recordingPacketConn{}
	unreadBuf := buf.NewSize(4)
	_, _ = unreadBuf.Write([]byte("none"))
	cached2 := bufio.NewCachedPacketConn(raw2, unreadBuf, destination)
	var r2b, r2p, w2b, w2p atomic.Int64
	counted2 := bufio.NewInt64CounterPacketConn(cached2,
		[]*atomic.Int64{&r2b}, []*atomic.Int64{&r2p},
		[]*atomic.Int64{&w2b}, []*atomic.Int64{&w2p})
	tracked2 := tracker2.RoutedPacketConnection(context.Background(), counted2, adapter.InboundContext{
		Inbound: "udp-in", User: "alice",
		Source: M.ParseSocksaddr("10.0.0.2:1234"), Destination: destination,
	}, nil, &testOutbound{tag: "direct"})
	if err := tracked2.Close(); err != nil {
		t.Fatal(err)
	}
	if r2b.Load() != 0 || r2p.Load() != 0 || w2b.Load() != 0 || w2p.Load() != 0 {
		t.Fatalf("unread packet close pre-counted outer: %d/%d %d/%d", r2b.Load(), r2p.Load(), w2b.Load(), w2p.Load())
	}
	if unreadBuf.Len() != 0 {
		t.Fatalf("unread packet buffer not released: len=%d", unreadBuf.Len())
	}
	if got := tracker2.UserSpeedSnapshot([]string{"alice"}).Users["alice"]; got.Up != 0 || got.Down != 0 {
		t.Fatalf("unread packet close pre-counted inner: %+v", got)
	}
}

func TestAbsorbPreservesTrafficcontrolTrackerCounters(t *testing.T) {
	tracker := NewSessionTracker()
	manager := trafficcontrol.NewManager()
	client, server := net.Pipe()
	defer client.Close()
	outerBuf := buf.NewSize(2)
	_, _ = outerBuf.Write([]byte("ab"))
	cached := bufio.NewCachedConn(server, outerBuf)
	metadata := adapter.InboundContext{
		Inbound: "in", User: "alice",
		Source: M.ParseSocksaddr("10.0.0.1:1234"), Destination: M.ParseSocksaddr("example.com:443"),
	}
	outbound := &testOutbound{tag: "direct"}
	metadata.RouteOutbound = outbound.tag
	metadata.OutboundChain = []adapter.Outbound{outbound}
	trafficWrapped := manager.RoutedConnection(context.Background(), cached, metadata, nil, outbound)
	tracked := tracker.RoutedConnection(context.Background(), trafficWrapped, metadata, nil, outbound)
	out := make([]byte, 2)
	if _, err := io.ReadFull(tracked, out); err != nil || string(out) != "ab" {
		t.Fatalf("cached read through trafficcontrol tracker = %q, %v", out, err)
	}
	connections := manager.Connections()
	if len(connections) != 1 || connections[0].Upload.Load() != 2 {
		t.Fatalf("trafficcontrol upload counter = %+v", connections)
	}
	if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"].Up; got != 2 {
		t.Fatalf("inner tracker upload = %d, want 2", got)
	}
	if err := tracked.Close(); err != nil {
		t.Fatal(err)
	}
	if manager.ConnectionsLen() != 0 {
		t.Fatalf("trafficcontrol manager still tracks closed conn: %d", manager.ConnectionsLen())
	}
}

func (o *testOutbound) Type() string { return "direct" }
