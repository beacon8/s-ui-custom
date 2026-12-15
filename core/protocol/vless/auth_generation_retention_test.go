package vless

import (
	"bytes"
	"context"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/gofrs/uuid/v5"
	"github.com/sagernet/sing-box/option"
	vmess "github.com/sagernet/sing-vmess"
	singvless "github.com/sagernet/sing-vmess/vless"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type gcProbe struct{ id int }

func makeGarbageWeakProbe() weak.Pointer[gcProbe] {
	return weak.Make(&gcProbe{id: 1})
}

func forceGCUntilCollected(t *testing.T, control weak.Pointer[gcProbe]) {
	t.Helper()
	for i := 0; i < 64; i++ {
		runtime.GC()
		if control.Value() == nil {
			return
		}
	}
	t.Fatal("GC control object was not collected")
}

func waitWeakCollected[T any](t *testing.T, target weak.Pointer[T]) {
	t.Helper()
	for i := 0; i < 64; i++ {
		runtime.GC()
		if target.Value() == nil {
			return
		}
	}
	t.Fatal("target object remained reachable across repeated GC")
}

type signalFirstReadConn struct {
	net.Conn
	once    sync.Once
	entered chan struct{}
}

func (c *signalFirstReadConn) Read(p []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Read(p)
}

type signalNextReadAfterConn struct {
	net.Conn
	limit  int
	read   int
	once   sync.Once
	signal chan struct{}
}

func (c *signalNextReadAfterConn) Read(p []byte) (int, error) {
	if c.read >= c.limit {
		c.once.Do(func() { close(c.signal) })
	}
	n, err := c.Conn.Read(p)
	c.read += n
	return n, err
}

type upstreamRetentionHandler struct{}

func (h *upstreamRetentionHandler) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	_ = conn.Close()
}

func (h *upstreamRetentionHandler) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	_ = conn.Close()
}

type retentionProbe struct{ name string }

func upstreamUsers() ([]*retentionProbe, []string, []string) {
	return []*retentionProbe{
			{name: "matched"},
			{name: "unmatched-in-table"},
		}, []string{
			"b831381d-6324-4d53-ad4f-8cda48b30811",
			"11111111-2222-4333-8444-555555555555",
		}, []string{"", ""}
}

// startUpstreamSlowService starts a real singvless.Service.NewConnection that
// is blocked in ReadRequest before authentication. Only the goroutine stack
// holds the upstream Service (and thus its full user map).
func startUpstreamSlowService(t *testing.T) (weak.Pointer[retentionProbe], net.Conn, chan error) {
	t.Helper()
	client, server := net.Pipe()
	entered := make(chan struct{})
	gated := &signalFirstReadConn{Conn: server, entered: entered}
	done := make(chan error, 1)
	var target weak.Pointer[retentionProbe]
	func() {
		users, uuids, flows := upstreamUsers()
		target = weak.Make(users[1])
		svc := singvless.NewService[*retentionProbe](nil, &upstreamRetentionHandler{})
		svc.UpdateUsers(users, uuids, flows)
		go func() {
			done <- svc.NewConnection(context.Background(), gated, M.ParseSocksaddr("127.0.0.1:1234"), nil)
		}()
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream slow service did not enter ReadRequest")
	}
	return target, client, done
}

// startUpstreamMuxService starts a real singvless.Service.NewConnection with a
// legacy mux command, blocked in vmess.HandleMuxConnection after successful auth.
func startUpstreamMuxService(t *testing.T) (weak.Pointer[retentionProbe], net.Conn, chan error) {
	t.Helper()
	users, uuids, flows := upstreamUsers()
	target := weak.Make(users[1])
	svc := singvless.NewService[*retentionProbe](nil, &upstreamRetentionHandler{})
	svc.UpdateUsers(users, uuids, flows)
	parsed, err := uuid.FromString(uuids[0])
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := singvless.WriteRequest(&buf, singvless.Request{UUID: parsed, Command: vmess.CommandMux}, nil); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	client, server := net.Pipe()
	gated := &signalNextReadAfterConn{Conn: server, limit: len(raw), signal: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		done <- svc.NewConnection(context.Background(), gated, M.ParseSocksaddr("127.0.0.1:1234"), nil)
	}()
	go func() {
		_, _ = client.Write(raw)
	}()
	select {
	case <-gated.signal:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream mux service did not reach post-auth recv loop")
	}
	return target, client, done
}

func TestAuthSnapshotRetentionUpstreamComparisonAndLocalRelease(t *testing.T) {
	t.Run("upstream_slow_client_retains_old_table", func(t *testing.T) {
		target, client, done := startUpstreamSlowService(t)
		control := makeGarbageWeakProbe()
		forceGCUntilCollected(t, control)
		runtime.GC()
		runtime.GC()
		if target.Value() == nil {
			t.Fatal("upstream Service slow ReadRequest did not retain old table probe (expected retained)")
		}
		_ = client.Close()
		<-done
		waitWeakCollected(t, target) // release after connection ends proves the weak check works
	})

	t.Run("upstream_mux_carrier_releases_old_table", func(t *testing.T) {
		target, client, done := startUpstreamMuxService(t)
		control := makeGarbageWeakProbe()
		forceGCUntilCollected(t, control)
		runtime.GC()
		runtime.GC()
		if target.Value() != nil {
			t.Fatal("upstream HandleMuxConnection unexpectedly retained old full table")
		}
		_ = client.Close()
		<-done
	})

	t.Run("local_slow_handshake_releases_old_snapshot", func(t *testing.T) {
		const (
			uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidNew = "11111111-2222-4333-8444-555555555555"
		)
		registry := identity.NewRegistry()
		registry.Replace(map[string]uint64{"alice": 42})
		handler := &testCapturedHandler{entered: make(chan identity.Principal, 1)}
		s := newService(nil, handler, "vless-a", registry)
		if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}); err != nil {
			t.Fatal(err)
		}
		weakOld := weak.Make(s.snapshot.Load())
		client, server := net.Pipe()
		entered := make(chan struct{})
		gated := &signalFirstReadConn{Conn: server, entered: entered}
		done := make(chan error, 1)
		go func() {
			done <- s.NewConnection(context.Background(), gated, M.ParseSocksaddr("127.0.0.1:1234"), nil)
		}()
		<-entered
		if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidNew}}); err != nil {
			t.Fatal(err)
		}
		control := makeGarbageWeakProbe()
		forceGCUntilCollected(t, control)
		runtime.GC()
		runtime.GC()
		if weakOld.Value() != nil {
			t.Fatal("local slow handshake retained old full auth snapshot")
		}
		select {
		case err := <-done:
			t.Fatalf("slow handshake ended before connection close: %v", err)
		default:
		}
		_ = client.Close()
		_ = server.Close()
		<-done
	})

	t.Run("local_mux_carrier_releases_old_snapshot", func(t *testing.T) {
		const (
			uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidNew = "11111111-2222-4333-8444-555555555555"
		)
		registry := identity.NewRegistry()
		registry.Replace(map[string]uint64{"alice": 42})
		handler := &testCapturedHandler{entered: make(chan identity.Principal, 1)}
		s := newService(nil, handler, "vless-a", registry)
		if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}); err != nil {
			t.Fatal(err)
		}
		weakOld := weak.Make(s.snapshot.Load())
		raw := marshalTestVLESSRequest(t, uuidOld, vmess.CommandMux, "", "")
		client, server := net.Pipe()
		gated := &signalNextReadAfterConn{Conn: server, limit: len(raw), signal: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			done <- s.NewConnection(context.Background(), gated, M.ParseSocksaddr("127.0.0.1:1234"), nil)
		}()
		go func() {
			_, _ = client.Write(raw)
		}()
		select {
		case <-gated.signal:
		case <-time.After(2 * time.Second):
			t.Fatal("local mux service did not reach post-auth recv loop")
		}
		if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidNew}}); err != nil {
			t.Fatal(err)
		}
		control := makeGarbageWeakProbe()
		forceGCUntilCollected(t, control)
		runtime.GC()
		runtime.GC()
		if weakOld.Value() != nil {
			t.Fatal("local long-lived mux carrier retained old full auth snapshot")
		}
		select {
		case err := <-done:
			t.Fatalf("mux carrier ended before connection close: %v", err)
		default:
		}
		_ = client.Close()
		_ = server.Close()
		<-done
	})
}
