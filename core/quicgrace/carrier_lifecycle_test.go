package quicgrace

import (
	"context"
	"crypto/tls"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/quic-go"
	qtls "github.com/sagernet/sing-quic"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
)

func waitCarrierCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func startCarrierTestListener(t *testing.T, sessions *Sessions) (qtls.Listener, string) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := Wrap(serverTLS(t), Options{Sessions: sessions}).(qtls.ServerConfig).Listen(pc, &quic.Config{})
	if err != nil {
		_ = pc.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, pc.LocalAddr().String()
}

func acceptCarrierConn(t *testing.T, listener qtls.Listener) *quic.Conn {
	t.Helper()
	result := make(chan *quic.Conn, 1)
	errs := make(chan error, 1)
	go func() {
		conn, err := listener.Accept(context.Background())
		if err != nil {
			errs <- err
			return
		}
		result <- conn
	}()
	select {
	case conn := <-result:
		return conn
	case err := <-errs:
		t.Fatalf("accept: %v", err)
		return nil
	case <-time.After(4 * time.Second):
		t.Fatal("timeout waiting for QUIC accept")
		return nil
	}
}

func dialCarrierClient(t *testing.T, addr string) *quic.Conn {
	t.Helper()
	client, err := quic.DialAddr(context.Background(), addr,
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"quicgrace"}},
		&quic.Config{MaxIdleTimeout: 20 * time.Second})
	if err != nil {
		t.Fatalf("dial QUIC: %v", err)
	}
	t.Cleanup(func() { _ = client.CloseWithError(0, "") })
	return client
}

func openAcceptedStream(t *testing.T, client *quic.Conn, server *quic.Conn) (*quic.Stream, *quic.Stream) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	clientStream, err := client.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open client stream: %v", err)
	}
	if _, err = clientStream.Write([]byte("x")); err != nil {
		t.Fatalf("write client stream: %v", err)
	}
	serverStream, err := server.AcceptStream(ctx)
	if err != nil {
		t.Fatalf("accept server stream: %v", err)
	}
	return clientStream, serverStream
}

type testStreamConn struct {
	*quic.Stream
}

func (c *testStreamConn) LocalAddr() net.Addr              { return nil }
func (c *testStreamConn) RemoteAddr() net.Addr             { return nil }
func (c *testStreamConn) SetDeadline(time.Time) error      { return nil }
func (c *testStreamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *testStreamConn) SetWriteDeadline(time.Time) error { return nil }

func TestCarrierTokenBindsSameConnectionMultipleStreams(t *testing.T) {
	sessions := NewSessions()
	listener, addr := startCarrierTestListener(t, sessions)
	client1 := dialCarrierClient(t, addr)
	server1 := acceptCarrierConn(t, listener)

	clientStream1, serverStream1 := openAcceptedStream(t, client1, server1)
	clientStream2, serverStream2 := openAcceptedStream(t, client1, server1)
	carrier1 := CarrierFromConn(serverStream1)
	if carrier1 == nil {
		t.Fatal("server stream did not expose ConnContext carrier token")
	}
	if got := CarrierFromConn(serverStream2); got != carrier1 {
		t.Fatalf("second stream resolved different carrier: %p vs %p", got, carrier1)
	}
	if got := CarrierFromConn(server1); got != carrier1 {
		t.Fatalf("server conn resolved different carrier: %p vs %p", got, carrier1)
	}
	if CarrierFromConn(clientStream1) != nil || CarrierFromConn(clientStream2) != nil {
		t.Fatal("client-side stream should not see server carrier token")
	}
	_, cachedServerStream := openAcceptedStream(t, client1, server1)
	cachedBuf := buf.NewSize(1)
	cachedConn := bufio.NewCachedConn(&testStreamConn{Stream: cachedServerStream}, cachedBuf)
	if got := CarrierFromConn(cachedConn); got != carrier1 {
		t.Fatal("CachedConn wrapper did not resolve server carrier token")
	}
	_ = cachedConn.Close()
	cachedBuf.Release()

	// A different connection gets a distinct non-reusable carrier token.
	client2 := dialCarrierClient(t, addr)
	server2 := acceptCarrierConn(t, listener)
	_, serverStream3 := openAcceptedStream(t, client2, server2)
	carrier2 := CarrierFromConn(serverStream3)
	if carrier2 == nil || carrier2 == carrier1 {
		t.Fatalf("second connection carrier = %p, want distinct from %p", carrier2, carrier1)
	}

	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	token1, ok := carrier1.EnsureTracked(registry, principal)
	if !ok || token1 == 0 {
		t.Fatal("first carrier registration failed")
	}
	token2, ok := carrier1.EnsureTracked(registry, principal)
	if !ok || token2 != token1 {
		t.Fatalf("multi-stream registration token = %d, want same as %d", token2, token1)
	}
	tokenOther, ok := carrier2.EnsureTracked(registry, principal)
	if !ok || tokenOther == 0 || tokenOther == token1 {
		t.Fatalf("second carrier token = %d, want distinct from %d", tokenOther, token1)
	}

	// Closing a child stream must not revoke or unregister the carrier.
	_ = clientStream1.Close()
	_ = serverStream1.Close()
	waitCarrierCondition(t, "stream close doesn't remove conn", func() bool {
		return sessions.connCount() == 2
	})
	_, serverStream4 := openAcceptedStream(t, client1, server1)
	if got := CarrierFromConn(serverStream4); got != carrier1 {
		t.Fatal("late stream on same connection resolved a different carrier")
	}
	if tokenAgain, ok := carrier1.EnsureTracked(registry, principal); !ok || tokenAgain != token1 {
		t.Fatalf("same carrier re-registration after child close = %d/%v, want %d", tokenAgain, ok, token1)
	}
	_ = clientStream2.Close()
	_ = serverStream2.Close()

	// Natural connection exit unregisters the carrier (not stream exit).
	_ = client1.CloseWithError(0, "")
	_ = serverStream4.Close()
	waitCarrierCondition(t, "first connection exit cleanup", func() bool {
		return sessions.connCount() == 1
	})
	if kicked := registry.KickUserSessions("alice"); kicked != 1 {
		// The remaining carrier2 is still registered and belongs to alice.
		t.Fatalf("remaining carrier kick = %d, want 1 (carrier2 only)", kicked)
	}
	// carrier2 was kicked/closed; carrier1's entry must already be gone.
	_ = client2.CloseWithError(0, "")
	waitCarrierCondition(t, "all connections cleanup", func() bool {
		return sessions.connCount() == 0 && sessions.carrierCount() == 0
	})
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("stale carrier entry after exits = %d, want 0", kicked)
	}
	if _, ok := carrier1.EnsureTracked(registry, principal); ok {
		t.Fatal("exited carrier re-registered")
	}
}

func TestCarrierRevocationClosesExactConnAndReusedSourceIsolation(t *testing.T) {
	sessions := NewSessions()
	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}

	// Shared client UDP socket keeps the same source address across connections.
	serverPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener, err := Wrap(serverTLS(t), Options{Sessions: sessions}).(qtls.ServerConfig).Listen(serverPC, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	serverAddr, err := net.ResolveUDPAddr("udp", serverPC.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	clientPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clientPC.Close() })
	clientTransport := &quic.Transport{Conn: clientPC}
	t.Cleanup(func() { _ = clientTransport.Close() })
	tlsConfig := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"quicgrace"}}
	dial := func() (*quic.Conn, *quic.Conn) {
		conn, err := clientTransport.Dial(context.Background(), serverAddr, tlsConfig, &quic.Config{MaxIdleTimeout: 20 * time.Second})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		server := acceptCarrierConn(t, listener)
		return conn, server
	}

	client1, server1 := dial()
	_, stream1 := openAcceptedStream(t, client1, server1)
	_, stream2 := openAcceptedStream(t, client1, server1)
	carrier1 := CarrierFromConn(stream1)
	if carrier1 == nil || CarrierFromConn(stream2) != carrier1 {
		t.Fatal("first connection streams did not share carrier token")
	}
	token1, ok := carrier1.EnsureTracked(registry, principal)
	if !ok || token1 == 0 {
		t.Fatal("carrier1 registration failed")
	}
	source1 := M.SocksaddrFrom(M.ParseAddr("127.0.0.1"), M.SocksaddrFromNet(client1.LocalAddr()).Port).String()
	legacyToken := registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "bob"}, source1, sessions.Closer(source1))
	if legacyToken == 0 {
		t.Fatal("legacy source tracking failed")
	}

	// Revoking the stable ID closes only the exact carrier; legacy source entry
	// for another client at the same source is not used to close the exact conn.
	if cut := registry.CloseClients([]uint64{42}); cut != 1 {
		t.Fatalf("CloseClients(42) = %d, want 1", cut)
	}
	select {
	case <-client1.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("revoked carrier connection not closed")
	}
	if !isRemoteClose(context.Cause(client1.Context())) {
		t.Fatalf("revoked client cause = %v, want remote application close", context.Cause(client1.Context()))
	}
	waitCarrierCondition(t, "revoked carrier cleanup", func() bool {
		return sessions.connCount() == 0 && sessions.carrierCount() == 0
	})
	if token, ok := carrier1.EnsureTracked(registry, principal); ok || token != 0 {
		t.Fatal("revoked carrier was re-registered by late stream")
	}
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("revoked exact carrier left residual entry (kicked=%d)", kicked)
	}
	// Revoking bob's legacy source entry must not affect a new exact carrier on
	// the same reused source.
	_ = registry.CloseClients([]uint64{99})

	// Reuse the same local UDP source for a brand-new connection; old callback
	// and legacy source closer must not touch it.
	client2, server2 := dial()
	_, stream3 := openAcceptedStream(t, client2, server2)
	carrier2 := CarrierFromConn(stream3)
	if carrier2 == nil || carrier2 == carrier1 {
		t.Fatal("reused source connection reused old carrier token")
	}
	source2 := M.SocksaddrFrom(M.ParseAddr("127.0.0.1"), M.SocksaddrFromNet(client2.LocalAddr()).Port).String()
	if source2 != source1 {
		t.Fatalf("source not reused: %s vs %s", source2, source1)
	}
	token2, ok := carrier2.EnsureTracked(registry, principal)
	if !ok || token2 == 0 || token2 == token1 {
		t.Fatalf("new carrier registration = %d/%v, token1=%d", token2, ok, token1)
	}
	// Delayed old close/unregister must not affect carrier2 or its conn.
	_ = carrier1.Close()
	registry.UnregisterCarrier(carrier1.key, token1)
	_ = sessions.Closer(source1).Close()
	if _, ok := carrier2.EnsureTracked(registry, principal); !ok {
		t.Fatal("new carrier lost after old callbacks")
	}
	_, serverStream4 := openAcceptedStream(t, client2, server2)
	if got := CarrierFromConn(serverStream4); got != carrier2 {
		t.Fatal("new carrier conn was disturbed by old callbacks")
	}
	// Mixed legacy stream/packet style registration at the same source must not
	// overwrite/unregister the exact carrier.
	legacySame := registry.TrackIdentity(principal, source1, sessions.Closer(source1))
	if legacySame == 0 {
		t.Fatal("legacy same-source tracking failed")
	}
	registry.Unregister(source1, legacySame)
	if _, ok := carrier2.EnsureTracked(registry, principal); !ok {
		t.Fatal("legacy unregister removed exact carrier")
	}
	legacyBobToken := registry.TrackIdentity(identity.Principal{ClientID: 99, Name: "bob"}, source1, sessions.Closer(source1))
	if legacyBobToken == 0 {
		t.Fatal("legacy bob tracking failed")
	}
	// Revoking the legacy other client at this source must not close the exact
	// tracked carrier through the legacy source closer.
	if cut := registry.CloseClients([]uint64{99}); cut != 1 {
		t.Fatalf("legacy bob close cut = %d, want 1", cut)
	}
	if _, ok := carrier2.EnsureTracked(registry, principal); !ok {
		t.Fatal("legacy source closer disturbed exact carrier")
	}
	_, serverStream5 := openAcceptedStream(t, client2, server2)
	if got := CarrierFromConn(serverStream5); got != carrier2 {
		t.Fatal("legacy source closer closed exact carrier connection")
	}
	if cut := registry.CloseClients([]uint64{42}); cut != 1 {
		t.Fatalf("new carrier revocation cut = %d, want 1", cut)
	}
	select {
	case <-client2.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("new carrier connection not closed by revocation")
	}
	waitCarrierCondition(t, "final carrier cleanup", func() bool {
		return sessions.connCount() == 0 && sessions.carrierCount() == 0
	})
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("residual entries after final cleanup = %d", kicked)
	}
}

func TestCarrierHandshakeFailureAndListenerCloseReclaimIndexes(t *testing.T) {
	sessions := NewSessions()
	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	listener, addr := startCarrierTestListener(t, sessions)

	// Failed TLS handshake (wrong ALPN) still creates a ConnContext carrier; it
	// must be reclaimed without ever reaching Accept/streams. Keep a reference to
	// the listener result so the error path is exercised.
	badClient, err := quic.DialAddr(context.Background(), addr,
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"wrong-alpn"}},
		&quic.Config{MaxIdleTimeout: 5 * time.Second})
	if err == nil {
		_ = badClient.CloseWithError(0, "")
		t.Fatal("wrong ALPN handshake unexpectedly succeeded")
	}
	waitCarrierCondition(t, "failed handshake carrier cleanup", func() bool {
		return sessions.carrierCount() == 0 && sessions.connCount() == 0
	})

	// Active connection with exact carrier; listener.Close must wait/reclaim all
	// sessions, carriers, and the registry entry.
	client := dialCarrierClient(t, addr)
	server := acceptCarrierConn(t, listener)
	_, stream := openAcceptedStream(t, client, server)
	carrier := CarrierFromConn(stream)
	if carrier == nil {
		t.Fatal("missing carrier token")
	}
	if token, ok := carrier.EnsureTracked(registry, principal); !ok || token == 0 {
		t.Fatal("carrier registration failed")
	}
	if err := listener.Close(); err != nil {
		t.Fatalf("listener close: %v", err)
	}
	if sessions.connCount() != 0 || sessions.carrierCount() != 0 {
		t.Fatalf("listener close left sessions=%d carriers=%d", sessions.connCount(), sessions.carrierCount())
	}
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("listener close left registry entry (kicked=%d)", kicked)
	}
	select {
	case <-client.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("listener close did not close client connection")
	}
}

func TestCarrierConcurrentRevokeCloseAndRepeatedLifecycleNoResidual(t *testing.T) {
	sessions := NewSessions()
	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	listener, addr := startCarrierTestListener(t, sessions)

	for iteration := 0; iteration < 12; iteration++ {
		client := dialCarrierClient(t, addr)
		server := acceptCarrierConn(t, listener)
		_, stream := openAcceptedStream(t, client, server)
		carrier := CarrierFromConn(stream)
		if carrier == nil {
			t.Fatalf("iteration %d missing carrier", iteration)
		}
		if token, ok := carrier.EnsureTracked(registry, principal); !ok || token == 0 {
			t.Fatalf("iteration %d registration failed", iteration)
		}
		if iteration%2 == 0 {
			// Concurrent explicit Close + registry kick of the same carrier.
			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = carrier.Close()
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				registry.CloseClients([]uint64{42})
			}()
			wg.Wait()
		} else {
			if cut := registry.KickClient(42); cut != 1 {
				t.Fatalf("iteration %d kick cut = %d", iteration, cut)
			}
		}
		waitCarrierCondition(t, "iteration cleanup", func() bool {
			return sessions.connCount() == 0 && sessions.carrierCount() == 0
		})
		if kicked := registry.KickUserSessions("alice"); kicked != 0 {
			t.Fatalf("iteration %d residual registry entry = %d", iteration, kicked)
		}
		if _, ok := carrier.EnsureTracked(registry, principal); ok {
			t.Fatalf("iteration %d closed carrier re-registered", iteration)
		}
		select {
		case <-client.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d client not closed", iteration)
		}
	}

	// Concurrent revocation of multiple exact carriers with late EnsureTracked
	// attempts must not re-create entries or leave callbacks behind.
	clients := make([]*quic.Conn, 0, 6)
	carriers := make([]*Carrier, 0, 6)
	for i := 0; i < 6; i++ {
		client := dialCarrierClient(t, addr)
		server := acceptCarrierConn(t, listener)
		_, stream := openAcceptedStream(t, client, server)
		carrier := CarrierFromConn(stream)
		if carrier == nil {
			t.Fatal("missing carrier")
		}
		if token, ok := carrier.EnsureTracked(registry, principal); !ok || token == 0 {
			t.Fatal("carrier registration failed")
		}
		clients = append(clients, client)
		carriers = append(carriers, carrier)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			registry.CloseClients([]uint64{42})
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, carrier := range carriers {
				_, _ = carrier.EnsureTracked(registry, principal)
			}
		}()
	}
	wg.Wait()
	waitCarrierCondition(t, "concurrent revoke cleanup", func() bool {
		return sessions.connCount() == 0 && sessions.carrierCount() == 0
	})
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("concurrent revoke residual entry = %d", kicked)
	}
	for _, carrier := range carriers {
		if _, ok := carrier.EnsureTracked(registry, principal); ok {
			t.Fatal("late stream reviving revoked carrier")
		}
	}
	for _, client := range clients {
		select {
		case <-client.Context().Done():
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent revoke left client open")
		}
	}
}

func TestCarrierSurvivesClientPathSwitchWithoutSourceBinding(t *testing.T) {
	sessions := NewSessions()
	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	listener, addr := startCarrierTestListener(t, sessions)
	serverAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	pc1, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc1.Close() })
	transport1 := &quic.Transport{Conn: pc1}
	t.Cleanup(func() { _ = transport1.Close() })
	tlsConfig := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"quicgrace"}}
	client, err := transport1.Dial(context.Background(), serverAddr, tlsConfig, &quic.Config{MaxIdleTimeout: 20 * time.Second})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	server := acceptCarrierConn(t, listener)
	_, stream1 := openAcceptedStream(t, client, server)
	carrier := CarrierFromConn(stream1)
	if carrier == nil {
		t.Fatal("missing carrier before migration")
	}
	token, ok := carrier.EnsureTracked(registry, principal)
	if !ok || token == 0 {
		t.Fatal("carrier registration before migration failed")
	}
	source1 := M.SocksaddrFromNet(server.RemoteAddr()).Unwrap().String()

	pc2, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc2.Close() })
	transport2 := &quic.Transport{Conn: pc2}
	t.Cleanup(func() { _ = transport2.Close() })
	path, err := client.AddPath(transport2)
	if err != nil {
		t.Fatalf("AddPath: %v", err)
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	err = path.Probe(probeCtx)
	cancel()
	if err != nil {
		t.Fatalf("probe new path: %v", err)
	}
	if err := path.Switch(); err != nil {
		t.Fatalf("switch path: %v", err)
	}
	waitCarrierCondition(t, "server observes migrated source", func() bool {
		return M.SocksaddrFromNet(server.RemoteAddr()).Unwrap().String() != source1
	})
	// Old source-based closer must not close the exact carrier after migration;
	// the same carrier token/tracking entry survives and handles new streams.
	_ = sessions.Closer(source1).Close()
	_, stream2 := openAcceptedStream(t, client, server)
	if got := CarrierFromConn(stream2); got != carrier {
		t.Fatal("migrated stream lost carrier token")
	}
	if again, ok := carrier.EnsureTracked(registry, principal); !ok || again != token {
		t.Fatalf("migrated carrier registration = %d/%v, want %d", again, ok, token)
	}
	if sessions.connCount() != 1 || sessions.carrierCount() != 1 {
		t.Fatalf("migration leaked/forgot carrier: conns=%d carriers=%d", sessions.connCount(), sessions.carrierCount())
	}
	if cut := registry.CloseClients([]uint64{42}); cut != 1 {
		t.Fatalf("revoke migrated carrier cut = %d, want 1", cut)
	}
	select {
	case <-client.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("revoked migrated carrier not closed")
	}
	waitCarrierCondition(t, "migrated cleanup", func() bool {
		return sessions.connCount() == 0 && sessions.carrierCount() == 0
	})
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("migrated carrier residual entry = %d", kicked)
	}
}

func TestCarrierIdleBoundConnectionStillRevocable(t *testing.T) {
	sessions := NewSessions()
	registry := usersession.NewRegistry()
	principal := identity.Principal{ClientID: 42, Name: "alice"}
	listener, addr := startCarrierTestListener(t, sessions)
	client := dialCarrierClient(t, addr)
	server := acceptCarrierConn(t, listener)
	clientStream, serverStream := openAcceptedStream(t, client, server)
	carrier := CarrierFromConn(serverStream)
	if carrier == nil {
		t.Fatal("missing carrier")
	}
	if token, ok := carrier.EnsureTracked(registry, principal); !ok || token == 0 {
		t.Fatal("registration failed")
	}
	// Close the only stream on both sides; the QUIC connection remains open but
	// idle. The carrier entry must remain registered and revocable until exit.
	_ = clientStream.Close()
	_ = serverStream.Close()
	if sessions.connCount() != 1 || sessions.carrierCount() != 1 {
		t.Fatalf("child stream close removed conn/carrier: conns=%d carriers=%d", sessions.connCount(), sessions.carrierCount())
	}
	select {
	case <-client.Context().Done():
		t.Fatal("idle connection closed by child stream close")
	default:
	}
	if cut := registry.KickClient(42); cut != 1 {
		t.Fatalf("idle carrier kick = %d, want 1", cut)
	}
	select {
	case <-client.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("idle carrier not closed by kick")
	}
	waitCarrierCondition(t, "idle carrier cleanup", func() bool {
		return sessions.connCount() == 0 && sessions.carrierCount() == 0
	})
	if kicked := registry.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("idle carrier residual registry entry = %d", kicked)
	}
}
