package core

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type pauseUpstreamConn struct {
	net.Conn
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (c *pauseUpstreamConn) Upstream() any {
	c.once.Do(func() {
		close(c.reached)
		<-c.release
	})
	return c.Conn
}

func (c *pauseUpstreamConn) ReaderReplaceable() bool { return true }
func (c *pauseUpstreamConn) WriterReplaceable() bool { return true }

type pausePacketUpstreamConn struct {
	N.PacketConn
	once    sync.Once
	reached chan struct{}
	release chan struct{}
}

func (c *pausePacketUpstreamConn) Upstream() any {
	c.once.Do(func() {
		close(c.reached)
		<-c.release
	})
	return c.PacketConn
}

func (c *pausePacketUpstreamConn) ReaderReplaceable() bool { return true }
func (c *pausePacketUpstreamConn) WriterReplaceable() bool { return true }

type recordingPacketConn struct {
	closed atomic.Bool
}

func (c *recordingPacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	return M.Socksaddr{}, io.ErrClosedPipe
}
func (c *recordingPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	buffer.Release()
	return nil
}
func (c *recordingPacketConn) Close() error {
	c.closed.Store(true)
	return nil
}
func (c *recordingPacketConn) LocalAddr() net.Addr              { return nil }
func (c *recordingPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *recordingPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *recordingPacketConn) SetWriteDeadline(time.Time) error { return nil }

func readWithTimeout(conn interface{ Read([]byte) (int, error) }, timeout time.Duration) (int, error) {
	done := make(chan struct {
		n   int
		err error
	}, 1)
	buffer := make([]byte, 8)
	go func() {
		n, err := conn.Read(buffer)
		done <- struct {
			n   int
			err error
		}{n, err}
	}()
	select {
	case result := <-done:
		return result.n, result.err
	case <-time.After(timeout):
		return 0, fmt.Errorf("read timed out")
	}
}

func TestLateConnectionRevokedDuringAbsorbIsClosedBeforeReturn(t *testing.T) {
	revokes := []struct {
		name string
		run  func(t *testing.T, tracker *SessionTracker, user string, clientID uint64)
	}{
		{"CloseByUser", func(t *testing.T, tracker *SessionTracker, user string, _ uint64) {
			if closed := tracker.CloseByUser(user); closed != 1 {
				t.Fatalf("CloseByUser = %d, want 1", closed)
			}
		}},
		{"CloseByInboundUsers", func(t *testing.T, tracker *SessionTracker, _ string, _ uint64) {
			if closed := tracker.CloseByInboundUsers("in", map[string]struct{}{}); closed != 1 {
				t.Fatalf("CloseByInboundUsers = %d, want 1", closed)
			}
		}},
		{"CloseClientSessions", func(t *testing.T, tracker *SessionTracker, _ string, clientID uint64) {
			if closed := tracker.CloseClientSessions(clientID); closed != 1 {
				t.Fatalf("CloseClientSessions = %d, want 1", closed)
			}
		}},
		{"CloseClientSession", func(t *testing.T, tracker *SessionTracker, _ string, clientID uint64) {
			page := tracker.ClientSessions(clientID, 0, 10)
			if len(page.Sessions) != 1 {
				t.Fatalf("client sessions while paused = %+v", page.Sessions)
			}
			id, _ := parseIntUint(page.Sessions[0].ID)
			if closed, err := tracker.CloseClientSession(clientID, id); err != nil || !closed {
				t.Fatalf("CloseClientSession = %v, %v", closed, err)
			}
		}},
	}
	for _, tc := range revokes {
		t.Run(tc.name, func(t *testing.T) {
			tracker := NewSessionTracker()
			rawClient, rawServer := net.Pipe()
			defer rawClient.Close()
			cachedBuf := buf.NewSize(1)
			_, _ = cachedBuf.Write([]byte("x"))
			cached := bufio.NewCachedConn(rawServer, cachedBuf)
			paused := &pauseUpstreamConn{Conn: cached, reached: make(chan struct{}), release: make(chan struct{})}
			p42 := identity.Principal{ClientID: 42, Name: "alice"}
			ctx := identity.WithPrincipal(context.Background(), p42)
			metadata := adapter.InboundContext{
				Inbound: "in", User: "alice",
				Source: M.ParseSocksaddr("10.0.0.1:1234"), Destination: M.ParseSocksaddr("example.com:443"),
			}
			result := make(chan net.Conn, 1)
			go func() {
				result <- tracker.RoutedConnection(ctx, paused, metadata, nil, &testOutbound{tag: "direct"})
			}()
			select {
			case <-paused.reached:
			case <-time.After(2 * time.Second):
				t.Fatal("absorb did not reach Upstream pause")
			}
			// Session indexes are already published while RoutedConnection is
			// still in absorb; revoke now, before the closer is attached.
			tc.run(t, tracker, "alice", 42)
			close(paused.release)
			var tracked net.Conn
			select {
			case tracked = <-result:
			case <-time.After(2 * time.Second):
				t.Fatal("RoutedConnection did not return")
			}
			defer tracked.Close()
			n, err := readWithTimeout(tracked, 2*time.Second)
			if err == nil {
				t.Fatalf("late revoked connection remained readable (n=%d); must be closed before copy", n)
			}
			if tracker.ActiveConns("alice") != 0 || tracker.ClientSessions(42, 0, 10).Total != 0 {
				t.Fatalf("ghost session indexes remained: conns=%d", tracker.ActiveConns("alice"))
			}
			if tracker.CloseByUser("alice") != 0 {
				t.Fatal("repeat revoke found ghost session")
			}
			tracker.access.Lock()
			if len(tracker.clientIPs) != 0 || len(tracker.clientSessions) != 0 {
				t.Fatalf("client indexes leaked: ips=%d sessions=%d", len(tracker.clientIPs), len(tracker.clientSessions))
			}
			tracker.access.Unlock()
		})
	}
}

func TestLatePacketConnectionRevokedDuringAbsorbIsClosedBeforeReturn(t *testing.T) {
	tracker := NewSessionTracker()
	raw := &recordingPacketConn{}
	packetBuf := buf.NewSize(1)
	_, _ = packetBuf.Write([]byte("p"))
	cached := bufio.NewCachedPacketConn(raw, packetBuf, M.ParseSocksaddr("203.0.113.9:53"))
	paused := &pausePacketUpstreamConn{PacketConn: cached, reached: make(chan struct{}), release: make(chan struct{})}
	p42 := identity.Principal{ClientID: 42, Name: "alice"}
	ctx := identity.WithPrincipal(context.Background(), p42)
	metadata := adapter.InboundContext{
		Inbound: "udp-in", User: "alice",
		Source: M.ParseSocksaddr("10.0.0.1:1234"), Destination: M.ParseSocksaddr("203.0.113.9:53"),
	}
	result := make(chan N.PacketConn, 1)
	go func() {
		result <- tracker.RoutedPacketConnection(ctx, paused, metadata, nil, &testOutbound{tag: "direct"})
	}()
	select {
	case <-paused.reached:
	case <-time.After(2 * time.Second):
		t.Fatal("packet absorb did not reach Upstream pause")
	}
	if closed := tracker.CloseClientSessions(42); closed != 1 {
		t.Fatalf("CloseClientSessions = %d, want 1", closed)
	}
	close(paused.release)
	var tracked N.PacketConn
	select {
	case tracked = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("RoutedPacketConnection did not return")
	}
	buffer := buf.NewSize(8)
	defer buffer.Release()
	if _, err := tracked.ReadPacket(buffer); err == nil {
		t.Fatalf("late revoked packet connection remained readable: %q", buffer.Bytes())
	}
	if !raw.closed.Load() {
		t.Fatal("underlying packet conn was not closed before returning late connection")
	}
	if tracker.ActiveConns("alice") != 0 || tracker.ClientSessions(42, 0, 10).Total != 0 {
		t.Fatal("ghost packet session indexes remained")
	}
	_ = tracked.Close()
}
