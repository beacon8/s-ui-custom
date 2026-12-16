package hysteria

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/quicgrace"

	"github.com/sagernet/sing-box/adapter"
	sbtls "github.com/sagernet/sing-box/common/tls"
	sbLog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	qtls "github.com/sagernet/sing-quic"
	quicHysteria "github.com/sagernet/sing-quic/hysteria"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type fixedUDPDialer struct {
	localPort int
}

func (d *fixedUDPDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	dialer := net.Dialer{LocalAddr: &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: d.localPort}}
	return dialer.DialContext(ctx, network, destination.String())
}

func (d *fixedUDPDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	var lc net.ListenConfig
	return lc.ListenPacket(ctx, "udp", net.JoinHostPort("127.0.0.1", fmt.Sprint(d.localPort)))
}

type hysteriaTestRouter struct {
	adapter.Router
	routed chan net.Conn
	done   chan net.Conn
}

func (r *hysteriaTestRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.routed <- conn
	go func() {
		_, _ = io.Copy(conn, conn)
		_ = conn.Close()
		r.done <- conn
		if onClose != nil {
			onClose(nil)
		}
	}()
}

func (r *hysteriaTestRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	_ = conn.Close()
	if onClose != nil {
		onClose(nil)
	}
}

func testHysteriaCert(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "hysteria-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	return certPEM, keyPEM
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}

func waitHysteriaCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func waitHysteriaConn(t *testing.T, ch <-chan net.Conn, what string) net.Conn {
	t.Helper()
	select {
	case conn := <-ch:
		return conn
	case <-time.After(4 * time.Second):
		t.Fatalf("timeout waiting for %s", what)
		return nil
	}
}

func waitHysteriaChannel(t *testing.T, ch <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn := <-ch:
		return conn
	case <-time.After(4 * time.Second):
		t.Fatal("timeout waiting for hysteria route")
		return nil
	}
}

func echoHysteria(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("hysteria write: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("hysteria read echo: %v", err)
	}
	if string(buf) != payload {
		t.Fatalf("hysteria echo = %q, want %q", buf, payload)
	}
}

func expectHysteriaClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte("x")); err != nil {
		return
	}
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("hysteria stream remained usable after carrier close")
	}
}

type hysteriaFakePacketConn struct {
	closed atomic.Bool
}

func (c *hysteriaFakePacketConn) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	return M.Socksaddr{}, io.EOF
}
func (c *hysteriaFakePacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	buffer.Release()
	return nil
}
func (c *hysteriaFakePacketConn) Close() error {
	c.closed.Store(true)
	return nil
}
func (c *hysteriaFakePacketConn) LocalAddr() net.Addr              { return nil }
func (c *hysteriaFakePacketConn) SetDeadline(time.Time) error      { return nil }
func (c *hysteriaFakePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *hysteriaFakePacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestHysteriaCarrierTokenSameConnectionMultiStreamAndLifecycle(t *testing.T) {
	certPEM, keyPEM := testHysteriaCert(t)
	port := freeUDPPort(t)
	logger := sbLog.NewNOPFactory().Logger()
	identityRegistry := identity.NewRegistry()
	identityRegistry.Replace(map[string]uint64{"alice": 42})
	ctx := identity.ContextWithRegistry(context.Background(), identityRegistry)
	router := &hysteriaTestRouter{routed: make(chan net.Conn, 16), done: make(chan net.Conn, 16)}
	addr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	options := option.HysteriaInboundOptions{
		ListenOptions: option.ListenOptions{Listen: &addr, ListenPort: uint16(port)},
		UpMbps:        100,
		DownMbps:      100,
		Users:         []option.HysteriaUser{{Name: "alice", AuthString: "secret"}},
	}
	options.TLS = &option.InboundTLSOptions{
		Enabled:     true,
		Certificate: badoption.Listable[string]{certPEM},
		Key:         badoption.Listable[string]{keyPEM},
		ALPN:        badoption.Listable[string]{quicHysteria.DefaultALPN},
	}
	inboundAdapter, err := NewInbound(ctx, router, logger, "hy-test", options)
	if err != nil {
		t.Fatalf("new hysteria inbound: %v", err)
	}
	inbound := inboundAdapter.(*Inbound)
	scope := adapter.NewScope(ctx, logger)
	if err := inbound.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatalf("start hysteria inbound: %v", err)
	}
	t.Cleanup(func() { _ = scope.Close() })

	clientTLS, err := sbtls.NewClient(context.Background(), logger, "127.0.0.1", option.OutboundTLSOptions{
		Enabled:  true,
		Insecure: true,
		ALPN:     badoption.Listable[string]{quicHysteria.DefaultALPN},
	})
	if err != nil {
		t.Fatalf("client tls: %v", err)
	}
	clientPort := freeUDPPort(t)
	clientDialer := &fixedUDPDialer{localPort: clientPort}
	newClient := func() *quicHysteria.Client {
		client, err := quicHysteria.NewClient(quicHysteria.ClientOptions{
			Context:       context.Background(),
			Dialer:        clientDialer,
			Logger:        logger,
			ServerAddress: M.ParseSocksaddrHostPort("127.0.0.1", uint16(port)),
			SendBPS:       100 * quicHysteria.MbpsToBps,
			ReceiveBPS:    100 * quicHysteria.MbpsToBps,
			Password:      "secret",
			TLSConfig:     clientTLS,
			QUICOptions: qtls.QUICOptions{
				IdleTimeout: 15 * time.Second,
			},
		})
		if err != nil {
			t.Fatalf("new hysteria client: %v", err)
		}
		t.Cleanup(func() { _ = client.CloseWithError(context.Canceled) })
		return client
	}
	client := newClient()

	dialOn := func(c *quicHysteria.Client) net.Conn {
		dialCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		conn, err := c.DialConn(dialCtx, M.ParseSocksaddrHostPort("echo.test", 80))
		if err != nil {
			t.Fatalf("hysteria DialConn: %v", err)
		}
		return conn
	}
	openStreamOn := func(c *quicHysteria.Client, payload string) (net.Conn, net.Conn) {
		conn := dialOn(c)
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := conn.Write([]byte(payload)); err != nil {
			t.Fatalf("initial hysteria write: %v", err)
		}
		serverConn := waitHysteriaChannel(t, router.routed)
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("initial hysteria echo read: %v", err)
		}
		if string(buf) != payload {
			t.Fatalf("initial hysteria echo = %q, want %q", buf, payload)
		}
		_ = conn.SetDeadline(time.Time{})
		return conn, serverConn
	}
	openStream := func(payload string) (net.Conn, net.Conn) { return openStreamOn(client, payload) }
	clientConn1, serverConn1 := openStream("stream-1")
	defer clientConn1.Close()
	carrier1 := quicgrace.CarrierFromConn(serverConn1)
	if carrier1 == nil {
		t.Fatal("real hysteria stream did not resolve exact quicgrace carrier")
	}

	// Second stream on the same client reuses one QUIC carrier and token.
	clientConn2, serverConn2 := openStream("stream-2")
	defer clientConn2.Close()
	if got := quicgrace.CarrierFromConn(serverConn2); got != carrier1 {
		t.Fatalf("multi-stream server conns resolved different carrier: %p vs %p", got, carrier1)
	}
	waitHysteriaCondition(t, "one quic carrier", func() bool {
		return inbound.quic.LiveConnections() == 1 && inbound.quic.LiveCarriers() == 1
	})
	// Exact entry is registered once for the connection (multiple streams share).
	if cuts := inbound.CloseClientSessions([]uint64{999}); cuts != 0 {
		t.Fatalf("unrelated client cutoff = %d", cuts)
	}
	// Mixed legacy packet path at the same source registers its own source-based
	// entry for another user. Kicking that user must not close the exact-bound
	// alice carrier at the same source (legacy source closer skips exact carrier).
	source := M.ParseSocksaddrHostPort("127.0.0.1", uint16(clientPort)).String()
	packetConn := &hysteriaFakePacketConn{}
	packetCtx := auth.ContextWithUser(ctx, identity.Principal{ClientID: 99, Name: "bob"})
	inbound.NewPacketConnectionEx(packetCtx, packetConn, M.ParseSocksaddr(source), M.ParseSocksaddrHostPort("udp.test", 53), nil)
	if !packetConn.closed.Load() {
		t.Fatal("legacy packet handler did not route/close fake packet conn")
	}
	if cut := inbound.KickUserSessions("bob"); cut != 1 {
		t.Fatalf("legacy packet bob kick = %d, want 1", cut)
	}
	echoHysteria(t, clientConn2, "stream-2-after-legacy-source-kick")
	waitHysteriaCondition(t, "exact carrier survives legacy kick", func() bool {
		return inbound.quic.LiveConnections() == 1 && inbound.quic.LiveCarriers() == 1
	})

	// Closing one child stream must not remove/revoke the carrier.
	_ = clientConn1.Close()
	if closed := waitHysteriaConn(t, router.done, "first stream server close"); closed != serverConn1 {
		t.Fatalf("unexpected closed stream conn %p, want first %p", closed, serverConn1)
	}
	echoHysteria(t, clientConn2, "stream-2-after-close-1")
	clientConn3, serverConn3 := openStream("stream-3")
	defer clientConn3.Close()
	if got := quicgrace.CarrierFromConn(serverConn3); got != carrier1 {
		t.Fatal("third stream did not resolve same carrier")
	}
	if inbound.KickUserSessions("nobody") != 0 {
		t.Fatal("unrelated user kick matched carrier")
	}
	// Real active kick closes the exact carrier (and all its streams), allows new auth.
	if cut := inbound.KickClientSessions(42); cut != 1 {
		t.Fatalf("KickClientSessions(42) = %d, want 1 carrier", cut)
	}
	expectHysteriaClosed(t, clientConn2)
	expectHysteriaClosed(t, clientConn3)
	waitHysteriaCondition(t, "hysteria carrier closed", func() bool {
		return inbound.quic.LiveConnections() == 0 && inbound.quic.LiveCarriers() == 0
	})
	if kicked := inbound.KickUserSessions("alice"); kicked != 0 {
		t.Fatalf("residual registry entry after real carrier close = %d", kicked)
	}
	if _, ok := carrier1.EnsureTracked(inbound.sessions, identity.Principal{ClientID: 42, Name: "alice"}); ok {
		t.Fatal("revoked hysteria carrier re-registered")
	}
	// A fresh connection after active kick must be allowed and get a new token;
	// closing the old client frees the fixed local UDP source for immediate reuse.
	_ = client.CloseWithError(context.Canceled)
	client2 := newClient()
	clientConn4, serverConn4 := openStreamOn(client2, "reconnected")
	defer clientConn4.Close()
	carrier2 := quicgrace.CarrierFromConn(serverConn4)
	if carrier2 == nil || carrier2 == carrier1 {
		t.Fatalf("reconnected hysteria carrier = %p, want new distinct from %p", carrier2, carrier1)
	}
}
