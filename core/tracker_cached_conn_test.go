package core

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
)

type syncReadConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (c *syncReadConn) Read(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Read(p)
}

// upstreamWrapper emulates another tracker wrapping the connection before
// SessionTracker, so cached buffer absorption must walk Upstream().
type upstreamWrapper struct {
	net.Conn
}

func (w *upstreamWrapper) Upstream() any           { return w.Conn }
func (w *upstreamWrapper) ReaderReplaceable() bool { return true }
func (w *upstreamWrapper) WriterReplaceable() bool { return true }

func cachedSessionPair(t *testing.T, tracker *SessionTracker, inbound, user, prefix string, wrap bool) (net.Conn, net.Conn, *syncReadConn) {
	t.Helper()
	client, server := net.Pipe()
	syncConn := &syncReadConn{Conn: server, started: make(chan struct{})}
	var base net.Conn = syncConn
	if prefix != "" {
		buffer := buf.NewSize(len(prefix))
		_, _ = buffer.Write([]byte(prefix))
		base = bufio.NewCachedConn(base, buffer)
	}
	if wrap {
		base = &upstreamWrapper{Conn: base}
	}
	metadata := adapter.InboundContext{
		Inbound:     inbound,
		User:        user,
		Source:      M.ParseSocksaddr("10.0.0.1:1234"),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	tracked := tracker.RoutedConnection(context.Background(), base, metadata, nil, &testOutbound{tag: "direct"})
	return client, tracked, syncConn
}

func TestCachedConnAbsorbMultiBufferAndByteConservation(t *testing.T) {
	tracker := NewSessionTracker()
	client, server := net.Pipe()
	inner := buf.NewSize(2)
	_, _ = inner.Write([]byte("cd"))
	outer := buf.NewSize(2)
	_, _ = outer.Write([]byte("ab"))
	wrapped := bufio.NewCachedConn(bufio.NewCachedConn(innerConn{Conn: server}, inner), outer)
	tracked := tracker.RoutedConnection(context.Background(), &upstreamWrapper{Conn: wrapped}, adapter.InboundContext{
		Inbound: "in",
		User:    "alice",
		Source:  M.ParseSocksaddr("10.0.0.1:1234"),
	}, nil, &testOutbound{tag: "direct"})
	defer client.Close()
	defer tracked.Close()

	prefix := make([]byte, 4)
	if _, err := io.ReadFull(tracked, prefix); err != nil {
		t.Fatalf("read cached prefix: %v", err)
	}
	if string(prefix) != "abcd" {
		t.Fatalf("prefix = %q, want abcd", prefix)
	}
	go func() { _, _ = client.Write([]byte("ef")) }()
	tail := make([]byte, 2)
	if _, err := io.ReadFull(tracked, tail); err != nil {
		t.Fatalf("read live bytes: %v", err)
	}
	if string(tail) != "ef" {
		t.Fatalf("tail = %q, want ef", tail)
	}
	downDone := make(chan error, 1)
	go func() {
		buffer := make([]byte, 3)
		_, err := io.ReadFull(client, buffer)
		downDone <- err
	}()
	if _, err := tracked.Write([]byte("123")); err != nil {
		t.Fatalf("write download: %v", err)
	}
	if err := <-downDone; err != nil {
		t.Fatalf("client read: %v", err)
	}

	batch := tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 0); up != 0 || down != 0 {
		t.Fatalf("unexpected managed client traffic: %d/%d", up, down)
	}
	if len(batch.Unmanaged) != 1 || batch.Unmanaged[0].Tag != "alice" || batch.Unmanaged[0].Up != 6 || batch.Unmanaged[0].Down != 3 {
		t.Fatalf("unmanaged traffic = %+v, want up=6 down=3", batch.Unmanaged)
	}
	if len(batch.Inbound) != 1 || batch.Inbound[0].Up != 6 || batch.Inbound[0].Down != 3 {
		t.Fatalf("inbound traffic = %+v", batch.Inbound)
	}
	if len(batch.Outbound) != 1 || batch.Outbound[0].Up != 6 || batch.Outbound[0].Down != 3 {
		t.Fatalf("outbound traffic = %+v", batch.Outbound)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}
}

type innerConn struct{ net.Conn }

func TestCachedConnCloseInterruptsBlockedReadAndIsIdempotent(t *testing.T) {
	tracker := NewSessionTracker()
	client, tracked, syncConn := cachedSessionPair(t, tracker, "in", "alice", "hello", true)
	defer client.Close()
	defer tracked.Close()

	head := make([]byte, 5)
	if _, err := io.ReadFull(tracked, head); err != nil {
		t.Fatalf("read cached: %v", err)
	}
	if string(head) != "hello" {
		t.Fatalf("cached = %q", head)
	}
	page := tracker.UserSessions("alice", 0, 10)
	if len(page.Sessions) != 1 {
		t.Fatalf("sessions = %+v", page.Sessions)
	}
	id, _ := parseIntUint(page.Sessions[0].ID)

	blocked := make(chan error, 1)
	go func() {
		buffer := make([]byte, 1)
		_, err := tracked.Read(buffer)
		blocked <- err
	}()
	select {
	case <-syncConn.started:
	case <-time.After(2 * time.Second):
		t.Fatal("read did not reach underlying conn")
	}

	closed := false
	closed, err := tracker.CloseSession("alice", id)
	if err != nil || !closed {
		t.Fatalf("CloseSession = %v, %v", closed, err)
	}
	select {
	case err := <-blocked:
		if err == nil {
			t.Fatal("blocked Read returned nil after close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Read was not interrupted by close")
	}
	if again, err := tracker.CloseSession("alice", id); again || err != nil {
		t.Fatalf("repeat CloseSession = %v, %v", again, err)
	}
	_ = tracked.Close()
	_ = tracked.Close()
	if tracker.ActiveConns("alice") != 0 {
		t.Fatalf("active conns = %d, want 0", tracker.ActiveConns("alice"))
	}
	if got := tracker.UserSpeedSnapshot([]string{"alice"}).Users["alice"]; got.Up != 5 || got.Down != 0 {
		t.Fatalf("traffic after close = %+v, want up=5", got)
	}
}

func TestCachedConnSiblingClosePathsDoNotKickUnrelatedUser(t *testing.T) {
	closeCases := []struct {
		name string
		run  func(tracker *SessionTracker, aliceID uint64)
	}{
		{"CloseSession", func(tracker *SessionTracker, aliceID uint64) {
			if closed, err := tracker.CloseSession("alice", aliceID); err != nil || !closed {
				t.Fatalf("CloseSession = %v %v", closed, err)
			}
		}},
		{"CloseByUser", func(tracker *SessionTracker, _ uint64) {
			if closed := tracker.CloseByUser("alice"); closed != 1 {
				t.Fatalf("CloseByUser = %d", closed)
			}
		}},
		{"CloseByInboundUsers", func(tracker *SessionTracker, _ uint64) {
			if closed := tracker.CloseByInboundUsers("in-a", map[string]struct{}{"bob": {}}); closed != 1 {
				t.Fatalf("CloseByInboundUsers = %d", closed)
			}
		}},
		{"CloseByInbound", func(tracker *SessionTracker, _ uint64) {
			if closed := tracker.CloseByInbound("in-a"); closed != 1 {
				t.Fatalf("CloseByInbound = %d", closed)
			}
		}},
	}
	for _, tc := range closeCases {
		t.Run(tc.name, func(t *testing.T) {
			tracker := NewSessionTracker()
			aliceClient, aliceTracked, aliceSync := cachedSessionPair(t, tracker, "in-a", "alice", "a", true)
			defer aliceClient.Close()
			defer aliceTracked.Close()
			bobClient, bobTracked, _ := cachedSessionPair(t, tracker, "in-b", "bob", "b", true)
			defer bobClient.Close()
			defer bobTracked.Close()

			// Drain alice cached prefix, then block a real underlying Read.
			one := make([]byte, 1)
			if _, err := io.ReadFull(aliceTracked, one); err != nil {
				t.Fatal(err)
			}
			alicePage := tracker.UserSessions("alice", 0, 10)
			if len(alicePage.Sessions) != 1 {
				t.Fatalf("alice sessions = %+v", alicePage.Sessions)
			}
			aliceID, _ := parseIntUint(alicePage.Sessions[0].ID)
			aliceErr := make(chan error, 1)
			go func() {
				buffer := make([]byte, 1)
				_, err := aliceTracked.Read(buffer)
				aliceErr <- err
			}()
			select {
			case <-aliceSync.started:
			case <-time.After(2 * time.Second):
				t.Fatal("alice blocked read did not start")
			}
			tc.run(tracker, aliceID)
			select {
			case err := <-aliceErr:
				if err == nil {
					t.Fatal("alice Read returned nil after close")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("alice Read not interrupted")
			}

			// Bob's cached prefix and live connection stay intact.
			bobPrefix := make([]byte, 1)
			if _, err := io.ReadFull(bobTracked, bobPrefix); err != nil || string(bobPrefix) != "b" {
				t.Fatalf("bob cached read = %q, %v", bobPrefix, err)
			}
			go func() { _, _ = bobClient.Write([]byte("z")) }()
			bobLive := make([]byte, 1)
			if _, err := io.ReadFull(bobTracked, bobLive); err != nil || string(bobLive) != "z" {
				t.Fatalf("bob live read = %q, %v", bobLive, err)
			}
			if tracker.ActiveConns("bob") != 1 {
				t.Fatalf("bob active conns = %d", tracker.ActiveConns("bob"))
			}
			if tracker.ActiveConns("alice") != 0 {
				t.Fatalf("alice active conns = %d", tracker.ActiveConns("alice"))
			}
		})
	}
}

func parseIntUint(s string) (uint64, error) {
	var v uint64
	_, err := fmt.Sscanf(s, "%d", &v)
	return v, err
}

type syncPacketConn struct {
	started chan struct{}
	closed  chan struct{}
	once    sync.Once
	closeOn sync.Once
}

func newSyncPacketConn() *syncPacketConn {
	return &syncPacketConn{started: make(chan struct{}), closed: make(chan struct{})}
}

func (c *syncPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	c.once.Do(func() { close(c.started) })
	<-c.closed
	return M.Socksaddr{}, io.ErrClosedPipe
}

func (c *syncPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	buffer.Release()
	return nil
}

func (c *syncPacketConn) Close() error {
	c.closeOn.Do(func() { close(c.closed) })
	return nil
}

func (c *syncPacketConn) LocalAddr() net.Addr              { return nil }
func (c *syncPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *syncPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *syncPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestCachedPacketConnAbsorbAndCloseDuringRead(t *testing.T) {
	tracker := NewSessionTracker()
	raw := newSyncPacketConn()
	packetBuf := buf.NewSize(4)
	_, _ = packetBuf.Write([]byte("pkt1"))
	cached := bufio.NewCachedPacketConn(raw, packetBuf, M.ParseSocksaddr("203.0.113.9:53"))
	tracked := tracker.RoutedPacketConnection(context.Background(), cached, adapter.InboundContext{
		Inbound: "udp-in",
		User:    "alice",
		Source:  M.ParseSocksaddr("10.0.0.1:1234"),
	}, nil, &testOutbound{tag: "direct"})
	defer tracked.Close()

	buffer := buf.NewSize(16)
	defer buffer.Release()
	destination, err := tracked.ReadPacket(buffer)
	if err != nil || destination.String() != "203.0.113.9:53" || string(buffer.Bytes()) != "pkt1" {
		t.Fatalf("cached packet = %q %v %v", buffer.Bytes(), destination, err)
	}
	blocked := make(chan error, 1)
	go func() {
		next := buf.NewSize(16)
		defer next.Release()
		_, err := tracked.ReadPacket(next)
		blocked <- err
	}()
	select {
	case <-raw.started:
	case <-time.After(2 * time.Second):
		t.Fatal("packet read did not reach underlying conn")
	}
	if closed := tracker.CloseByUser("alice"); closed != 1 {
		t.Fatalf("CloseByUser = %d", closed)
	}
	select {
	case err := <-blocked:
		if err == nil {
			t.Fatal("blocked packet read returned nil after close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("packet read not interrupted by close")
	}
	_ = tracked.Close()
}
