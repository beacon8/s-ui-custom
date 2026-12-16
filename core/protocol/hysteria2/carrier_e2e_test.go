package hysteria2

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
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/quicgrace"

	"github.com/sagernet/sing-box/adapter"
	sbtls "github.com/sagernet/sing-box/common/tls"
	sbLog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	qtls "github.com/sagernet/sing-quic"
	hy2 "github.com/sagernet/sing-quic/hysteria"
	"github.com/sagernet/sing-quic/hysteria2"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type hy2FixedUDPDialer struct {
	localPort int
}

func (d *hy2FixedUDPDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	dialer := net.Dialer{LocalAddr: &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: d.localPort}}
	return dialer.DialContext(ctx, network, destination.String())
}

func (d *hy2FixedUDPDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	var lc net.ListenConfig
	return lc.ListenPacket(ctx, "udp", net.JoinHostPort("127.0.0.1", fmt.Sprint(d.localPort)))
}

type hy2Route struct {
	conn    net.Conn
	user    string
	carrier *quicgrace.Carrier
}

type hy2TestRouter struct {
	adapter.Router
	routed chan hy2Route
	done   chan net.Conn
}

func (r *hy2TestRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	r.routed <- hy2Route{conn: conn, user: metadata.User, carrier: quicgrace.CarrierFromConn(conn)}
	go func() {
		_, _ = io.Copy(conn, conn)
		_ = conn.Close()
		r.done <- conn
		if onClose != nil {
			onClose(nil)
		}
	}()
}

func (r *hy2TestRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	_ = conn.Close()
	if onClose != nil {
		onClose(nil)
	}
}

func hy2TestCertificate(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "hysteria2-test"},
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
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

func hy2FreeUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}

func waitHY2Condition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func waitHY2Route(t *testing.T, ch <-chan hy2Route, wantUser string) hy2Route {
	t.Helper()
	select {
	case route := <-ch:
		if route.user != wantUser {
			t.Fatalf("routed user = %q, want %q", route.user, wantUser)
		}
		return route
	case <-time.After(4 * time.Second):
		t.Fatalf("timeout waiting for %s route", wantUser)
		return hy2Route{}
	}
}

func echoHY2(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("hysteria2 write: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("hysteria2 read echo: %v", err)
	}
	if string(buf) != payload {
		t.Fatalf("hysteria2 echo = %q, want %q", buf, payload)
	}
}

func expectHY2Closed(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte("x")); err != nil {
		return
	}
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("hysteria2 stream remained usable after carrier close")
	}
}

func TestHysteria2CarrierRealHandshakeLifecycle(t *testing.T) {
	certPEM, keyPEM := hy2TestCertificate(t)
	port := hy2FreeUDPPort(t)
	logger := sbLog.NewNOPFactory().Logger()
	identityRegistry := identity.NewRegistry()
	identityRegistry.Replace(map[string]uint64{"alice": 42, "bob": 99})
	ctx := identity.ContextWithRegistry(context.Background(), identityRegistry)
	router := &hy2TestRouter{routed: make(chan hy2Route, 16), done: make(chan net.Conn, 16)}
	addr := badoption.Addr(netip.MustParseAddr("127.0.0.1"))
	options := option.Hysteria2InboundOptions{
		ListenOptions: option.ListenOptions{Listen: &addr, ListenPort: uint16(port)},
		UpMbps:        100,
		DownMbps:      100,
		Users: []option.Hysteria2User{
			{Name: "alice", Password: "alice-password"},
			{Name: "bob", Password: "bob-password"},
		},
	}
	options.TLS = &option.InboundTLSOptions{
		Enabled:     true,
		Certificate: badoption.Listable[string]{certPEM},
		Key:         badoption.Listable[string]{keyPEM},
		ALPN:        badoption.Listable[string]{"h3"},
	}
	inboundAdapter, err := NewInbound(ctx, router, logger, "hy2-test", options)
	if err != nil {
		t.Fatalf("new hysteria2 inbound: %v", err)
	}
	inbound := inboundAdapter.(*Inbound)
	scope := adapter.NewScope(ctx, logger)
	if err := inbound.Start(adapter.StartStateStart, scope); err != nil {
		t.Fatalf("start hysteria2 inbound: %v", err)
	}
	t.Cleanup(func() { _ = scope.Close() })

	clientTLS, err := sbtls.NewClient(context.Background(), logger, "127.0.0.1", option.OutboundTLSOptions{
		Enabled:  true,
		Insecure: true,
		ALPN:     badoption.Listable[string]{"h3"},
	})
	if err != nil {
		t.Fatalf("client tls: %v", err)
	}
	alicePort := hy2FreeUDPPort(t)
	bobPort := hy2FreeUDPPort(t)
	newClient := func(password string, localPort int) *hysteria2.Client {
		client, err := hysteria2.NewClient(hysteria2.ClientOptions{
			Context:       context.Background(),
			Dialer:        &hy2FixedUDPDialer{localPort: localPort},
			Logger:        logger,
			ServerAddress: M.ParseSocksaddrHostPort("127.0.0.1", uint16(port)),
			SendBPS:       100 * hy2.MbpsToBps,
			ReceiveBPS:    100 * hy2.MbpsToBps,
			Password:      password,
			TLSConfig:     clientTLS,
			QUICOptions:   qtls.QUICOptions{IdleTimeout: 15 * time.Second},
		})
		if err != nil {
			t.Fatalf("new hysteria2 client: %v", err)
		}
		t.Cleanup(func() { _ = client.CloseWithError(context.Canceled) })
		return client
	}
	aliceClient := newClient("alice-password", alicePort)
	bobClient := newClient("bob-password", bobPort)
	openStream := func(client *hysteria2.Client, user, payload string) (net.Conn, hy2Route) {
		dialCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		conn, err := client.DialConn(dialCtx, M.ParseSocksaddrHostPort("echo.test", 80))
		if err != nil {
			t.Fatalf("%s DialConn: %v", user, err)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := conn.Write([]byte(payload)); err != nil {
			t.Fatalf("%s initial write: %v", user, err)
		}
		route := waitHY2Route(t, router.routed, user)
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("%s initial echo read: %v", user, err)
		}
		if string(buf) != payload {
			t.Fatalf("%s echo = %q, want %q", user, buf, payload)
		}
		_ = conn.SetDeadline(time.Time{})
		return conn, route
	}

	aliceConn1, route1 := openStream(aliceClient, "alice", "alice-1")
	if route1.carrier == nil || route1.carrier != quicgrace.CarrierFromConn(route1.conn) {
		t.Fatal("routed hysteria2 conn did not resolve its exact carrier")
	}
	aliceCarrier := route1.carrier
	principalAlice := identity.Principal{ClientID: 42, Name: "alice"}
	aliceToken, ok := aliceCarrier.EnsureTracked(inbound.sessions, principalAlice)
	if !ok || aliceToken == 0 {
		t.Fatal("alice carrier not registered by real auth")
	}
	waitHY2Condition(t, "one alice carrier", func() bool {
		return inbound.quic.LiveConnections() == 1 && inbound.quic.LiveCarriers() == 1
	})

	// Same client reuses the original QUIC connection/carrier for another stream.
	aliceConn2, route2 := openStream(aliceClient, "alice", "alice-2")
	if route2.carrier != aliceCarrier {
		t.Fatalf("second Hysteria2 stream resolved different carrier: %p vs %p", route2.carrier, aliceCarrier)
	}
	if again, ok := route2.carrier.EnsureTracked(inbound.sessions, principalAlice); !ok || again != aliceToken {
		t.Fatalf("same hysteria2 carrier token = %d/%v, want %d", again, ok, aliceToken)
	}
	if cut := inbound.CloseClientSessions([]uint64{999}); cut != 0 {
		t.Fatalf("unrelated client cutoff = %d", cut)
	}

	// Unrelated bob has a separate carrier and a long-lived stream.
	bobClientConn, bobRoute := openStream(bobClient, "bob", "bob-1")
	if bobRoute.carrier == nil || bobRoute.carrier == aliceCarrier {
		t.Fatalf("bob carrier = %p, want distinct from alice %p", bobRoute.carrier, aliceCarrier)
	}
	bobCarrier := bobRoute.carrier
	principalBob := identity.Principal{ClientID: 99, Name: "bob"}
	bobToken, ok := bobCarrier.EnsureTracked(inbound.sessions, principalBob)
	if !ok || bobToken == 0 || bobToken == aliceToken {
		t.Fatalf("bob carrier registration = %d/%v, alice=%d", bobToken, ok, aliceToken)
	}
	waitHY2Condition(t, "two client carriers", func() bool {
		return inbound.quic.LiveConnections() == 2 && inbound.quic.LiveCarriers() == 2
	})

	// Closing one child stream must not remove the connection carrier index.
	_ = aliceConn1.Close()
	select {
	case closed := <-router.done:
		if closed != route1.conn {
			t.Fatalf("closed hysteria2 stream %p, want %p", closed, route1.conn)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timeout waiting for first hysteria2 stream close")
	}
	echoHY2(t, aliceConn2, "alice-2-after-child-close")
	aliceConn3, route3 := openStream(aliceClient, "alice", "alice-3")
	if route3.carrier != aliceCarrier {
		t.Fatal("third Hysteria2 stream did not resolve same carrier")
	}
	waitHY2Condition(t, "child close keeps carrier", func() bool {
		return inbound.quic.LiveConnections() == 2 && inbound.quic.LiveCarriers() == 2
	})

	// Active close by stable ClientID cuts the old carrier and all old streams.
	if cut := inbound.KickClientSessions(42); cut != 1 {
		t.Fatalf("KickClientSessions(42) = %d, want 1 carrier", cut)
	}
	expectHY2Closed(t, aliceConn2)
	expectHY2Closed(t, aliceConn3)
	waitHY2Condition(t, "old alice carrier cleanup", func() bool {
		return inbound.quic.LiveConnections() == 1 && inbound.quic.LiveCarriers() == 1
	})
	if _, ok := aliceCarrier.EnsureTracked(inbound.sessions, principalAlice); ok {
		t.Fatal("closed old hysteria2 carrier re-registered")
	}
	// The old carrier cannot be used to reopen a stream; a fresh client dial
	// creates a new connection/carrier even when reusing the same local source.
	_ = aliceClient.CloseWithError(context.Canceled)
	echoHY2(t, bobClientConn, "bob-after-alice-kick")

	aliceClient2 := newClient("alice-password", alicePort)
	newAliceConn, newAliceRoute := openStream(aliceClient2, "alice", "alice-new")
	if newAliceRoute.carrier == nil || newAliceRoute.carrier == aliceCarrier {
		t.Fatalf("fresh alice carrier = %p, want new distinct from old %p", newAliceRoute.carrier, aliceCarrier)
	}
	newAliceToken, ok := newAliceRoute.carrier.EnsureTracked(inbound.sessions, principalAlice)
	if !ok || newAliceToken == 0 || newAliceToken == aliceToken {
		t.Fatalf("fresh alice carrier token = %d/%v, old=%d", newAliceToken, ok, aliceToken)
	}
	if oldKicked := inbound.KickClientSessions(999); oldKicked != 0 {
		t.Fatalf("unrelated bob-style id kick = %d", oldKicked)
	}
	echoHY2(t, bobClientConn, "bob-after-alice-reconnect")
	waitHY2Condition(t, "fresh alice plus bob", func() bool {
		return inbound.quic.LiveConnections() == 2 && inbound.quic.LiveCarriers() == 2
	})

	// Natural exit of all clients must unregister carriers without residue.
	_ = newAliceConn.Close()
	_ = bobClientConn.Close()
	_ = aliceClient2.CloseWithError(context.Canceled)
	_ = bobClient.CloseWithError(context.Canceled)
	waitHY2Condition(t, "all hysteria2 carriers exited", func() bool {
		return inbound.quic.LiveConnections() == 0 && inbound.quic.LiveCarriers() == 0
	})
	if kicked := inbound.KickClientSessions(42); kicked != 0 {
		t.Fatalf("residual alice registry after exit = %d", kicked)
	}
	if kicked := inbound.KickClientSessions(99); kicked != 0 {
		t.Fatalf("residual bob registry after exit = %d", kicked)
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("close hysteria2 inbound scope: %v", err)
	}
	if inbound.quic.LiveConnections() != 0 || inbound.quic.LiveCarriers() != 0 {
		t.Fatal("hysteria2 inbound close left live carriers")
	}
}
