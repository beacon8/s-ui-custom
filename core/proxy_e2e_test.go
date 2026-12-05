package core

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func startEchoServer(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener
}

func socksNegotiate(t *testing.T, conn net.Conn, user, password string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte{0x05, 0x01, 0x02}); err != nil {
		t.Fatalf("socks greeting: %v", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("socks greeting reply: %v", err)
	}
	if reply[0] != 0x05 || reply[1] != 0x02 {
		t.Fatalf("unexpected socks greeting reply: %v", reply)
	}
	auth := []byte{0x01, byte(len(user))}
	auth = append(auth, user...)
	auth = append(auth, byte(len(password)))
	auth = append(auth, password...)
	if _, err := conn.Write(auth); err != nil {
		t.Fatalf("socks auth: %v", err)
	}
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("socks auth reply: %v", err)
	}
	if reply[1] != 0x00 {
		t.Fatalf("socks auth failed: %v", reply)
	}
}

func socksConnect(t *testing.T, conn net.Conn, target *net.TCPAddr) error {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	ip := target.IP.To4()
	if ip == nil {
		t.Fatal("test target is not IPv4")
	}
	request := []byte{0x05, 0x01, 0x00, 0x01, ip[0], ip[1], ip[2], ip[3], 0, 0}
	binary.BigEndian.PutUint16(request[8:10], uint16(target.Port))
	if _, err := conn.Write(request); err != nil {
		return err
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	if reply[1] != 0x00 {
		return fmt.Errorf("socks connect status %d", reply[1])
	}
	return nil
}

func waitForSession(t *testing.T, c *Core, user string) SessionInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := c.GetInstance(); instance != nil {
			for _, session := range instance.SessionTracker().Sessions() {
				if session.User == user {
					return session
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no live session for %q", user)
	return SessionInfo{}
}

func TestProxyProtocolEndToEndSocks(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	port := freeTCPPort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "relay-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"username": "alice", "password": "secret"}]
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port)

	c := NewCore()
	c.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(port): {
			Mode:          ProxyProtocolModeStrict,
			InboundTag:    "relay-in",
			Trusted:       []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			HeaderTimeout: 2 * time.Second,
		},
	})
	c.SetUserIPLimits(map[string]int{"alice": 1})
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	address := fmt.Sprintf("127.0.0.1:%d", port)
	first, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial first: %v", err)
	}
	defer first.Close()
	if _, err = first.Write([]byte("PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")); err != nil {
		t.Fatalf("write proxy header: %v", err)
	}
	socksNegotiate(t, first, "alice", "secret")
	if err = socksConnect(t, first, echoAddr); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	if _, err = first.Write([]byte("ping")); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	echoed := make([]byte, 4)
	if _, err = io.ReadFull(first, echoed); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(echoed) != "ping" {
		t.Fatalf("echo = %q", echoed)
	}

	session := waitForSession(t, c, "alice")
	if session.Client != "192.0.2.10:50000" {
		t.Fatalf("client = %q, want 192.0.2.10:50000", session.Client)
	}
	if session.Source == session.Client {
		t.Fatalf("source was overwritten with the client address: %q", session.Source)
	}
	if session.Source[:10] != "127.0.0.1:" {
		t.Fatalf("source = %q, want the loopback peer", session.Source)
	}
	if got := c.GetInstance().SessionTracker().ActiveIPCounts()["alice"]; got != 1 {
		t.Fatalf("active IPs = %d, want 1", got)
	}

	second, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial second: %v", err)
	}
	defer second.Close()
	if _, err = second.Write([]byte("PROXY TCP4 198.51.100.20 203.0.113.1 50001 443\r\n")); err != nil {
		t.Fatalf("write second proxy header: %v", err)
	}
	socksNegotiate(t, second, "alice", "secret")
	// The connection may already be closed by the IP limit, in which case the
	// SOCKS reply itself fails. Either way no payload may flow.
	if err = socksConnect(t, second, echoAddr); err == nil {
		_ = second.SetDeadline(time.Now().Add(500 * time.Millisecond))
		_, _ = second.Write([]byte("ping"))
		buffer := make([]byte, 1)
		if _, readErr := second.Read(buffer); readErr == nil {
			t.Fatal("second IP was not cut off")
		}
	}
	if got := c.GetInstance().SessionTracker().ActiveIPCounts()["alice"]; got != 1 {
		t.Fatalf("active IPs after rejection = %d, want 1", got)
	}
	summary := c.GetInstance().SessionTracker().UserIPs("alice")
	if summary.Count != 1 || summary.IPs[0].IP != "192.0.2.10/32" {
		t.Fatalf("unexpected summary: %+v", summary)
	}
}

func TestProxyProtocolUntrustedPeerIsNotParsedEndToEnd(t *testing.T) {
	port := freeTCPPort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "relay-in",
			"listen": "127.0.0.1",
			"listen_port": %d
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port)

	c := NewCore()
	c.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(port): {
			Mode:          ProxyProtocolModeStrict,
			InboundTag:    "relay-in",
			Trusted:       []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
			HeaderTimeout: 200 * time.Millisecond,
		},
	})
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	// A forged header from an untrusted peer must reach the SOCKS handshake,
	// which rejects it as an invalid version: "PROXY " starts with 'P', not
	// 0x05, so there is no valid greeting reply.
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	_, _ = conn.Write([]byte("PROXY TCP4 1.2.3.4 5.6.7.8 1 2\r\n"))
	_, _ = conn.Write([]byte{0x05, 0x01, 0x00})
	buffer := make([]byte, 2)
	if n, readErr := io.ReadFull(conn, buffer); readErr == nil && n == 2 && buffer[0] == 0x05 && buffer[1] == 0x00 {
		t.Fatal("the forged PROXY header was consumed as a valid handshake")
	}
}

// headerForwarder accepts local connections, prefixes each with a PROXY header
// and forwards the stream to target, emulating the relay in front of s-ui.
func startHeaderForwarder(t *testing.T, target string, header string) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("forwarder listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close()
				upstream, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer upstream.Close()
				if _, err = upstream.Write([]byte(header)); err != nil {
					return
				}
				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(upstream, client)
					done <- struct{}{}
				}()
				go func() {
					_, _ = io.Copy(client, upstream)
					done <- struct{}{}
				}()
				<-done
			}()
		}
	}()
	return listener
}

type transportCase struct {
	name       string
	transport  string
	serverPort int
	socksPort  int
}

func TestProxyProtocolEndToEndTransports(t *testing.T) {
	cases := []struct {
		name       string
		serverJSON string
		clientJSON string
	}{
		{
			name:       "websocket",
			serverJSON: `"transport": {"type": "ws", "path": "/ws"}`,
			clientJSON: `"transport": {"type": "ws", "path": "/ws"}`,
		},
		{
			name:       "httpupgrade",
			serverJSON: `"transport": {"type": "httpupgrade", "path": "/upgrade"}`,
			clientJSON: `"transport": {"type": "httpupgrade", "path": "/upgrade"}`,
		},
		{
			name:       "http",
			serverJSON: `"transport": {"type": "http", "host": ["example.com"], "path": "/h"}`,
			clientJSON: `"transport": {"type": "http", "host": ["example.com"], "path": "/h"}`,
		},
		{
			name:       "grpc",
			serverJSON: `"transport": {"type": "grpc", "service_name": "GunService"}`,
			clientJSON: `"transport": {"type": "grpc", "service_name": "GunService"}`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			runProxyTransportCase(t, testCase.serverJSON, testCase.clientJSON)
		})
	}
}

func runProxyTransportCase(t *testing.T, serverTransport string, clientTransport string) SessionInfo {
	t.Helper()
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	vlessPort := freeTCPPort(t)
	socksPort := freeTCPPort(t)
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"

	serverConfig := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "vless",
			"tag": "vless-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"name": "alice", "uuid": "%s"}],
			%s
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, vlessPort, uuid, serverTransport)

	server := NewCore()
	server.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(vlessPort): {
			Mode:          ProxyProtocolModeStrict,
			InboundTag:    "vless-in",
			Trusted:       []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			HeaderTimeout: 2 * time.Second,
		},
	})
	if err := server.Start([]byte(serverConfig)); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })

	forwarder := startHeaderForwarder(t,
		fmt.Sprintf("127.0.0.1:%d", vlessPort),
		"PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")
	forwarderPort := forwarder.Addr().(*net.TCPAddr).Port

	clientConfig := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d
		}],
		"outbounds": [{
			"type": "vless",
			"tag": "vless-out",
			"server": "127.0.0.1",
			"server_port": %d,
			"uuid": "%s",
			%s
		}]
	}`, socksPort, forwarderPort, uuid, clientTransport)

	client := NewCore()
	if err := client.Start([]byte(clientConfig)); err != nil {
		t.Fatalf("start client: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort))
	if err != nil {
		t.Fatalf("dial client socks: %v", err)
	}
	defer conn.Close()
	socksNegotiateNoAuth(t, conn)
	if err = socksConnect(t, conn, echoAddr); err != nil {
		t.Fatalf("socks connect through vless: %v", err)
	}
	if _, err = conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	echoed := make([]byte, 4)
	if _, err = io.ReadFull(conn, echoed); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(echoed) != "ping" {
		t.Fatalf("echo = %q", echoed)
	}

	session := waitForSession(t, server, "alice")
	if session.Client != "192.0.2.10:50000" {
		t.Fatalf("client over transport = %q, want 192.0.2.10:50000", session.Client)
	}
	if session.Source == session.Client {
		t.Fatalf("source was overwritten: %q", session.Source)
	}
	if got := server.GetInstance().SessionTracker().ActiveIPCounts()["alice"]; got != 1 {
		t.Fatalf("active IPs = %d, want 1", got)
	}
	return session
}

func socksNegotiateNoAuth(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("socks greeting: %v", err)
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("socks greeting reply: %v", err)
	}
	if reply[0] != 0x05 || reply[1] != 0x00 {
		t.Fatalf("unexpected socks greeting reply: %v", reply)
	}
}

type proxyTestServer struct {
	core *Core
	port int
}

func startProxyTestServer(t *testing.T, headerTimeout time.Duration, route string) *proxyTestServer {
	t.Helper()
	port := freeTCPPort(t)
	routeField := ""
	if route != "" {
		routeField = `,"route":` + route
	}
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "relay-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"username": "alice", "password": "secret"}]
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
		%s
	}`, port, routeField)
	core := NewCore()
	core.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(port): {
			Mode:          ProxyProtocolModeStrict,
			InboundTag:    "relay-in",
			Trusted:       []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			HeaderTimeout: headerTimeout,
		},
	})
	if err := core.Start([]byte(config)); err != nil {
		t.Fatalf("start proxy test server: %v", err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	return &proxyTestServer{core: core, port: port}
}

func (s *proxyTestServer) dial() (net.Conn, error) {
	return net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", s.port), 3*time.Second)
}

func TestProxyProtocolByteByByteHeader(t *testing.T) {
	server := startProxyTestServer(t, 2*time.Second, "")
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)

	forwarder := startBytewiseHeaderForwarder(t,
		fmt.Sprintf("127.0.0.1:%d", server.port),
		"PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")
	conn, err := net.Dial("tcp", forwarder.Addr().String())
	if err != nil {
		t.Fatalf("dial forwarder: %v", err)
	}
	defer conn.Close()
	socksNegotiate(t, conn, "alice", "secret")
	if err = socksConnect(t, conn, echoAddr); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	if _, err = conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	echoed := make([]byte, 4)
	if _, err = io.ReadFull(conn, echoed); err != nil || string(echoed) != "ping" {
		t.Fatalf("echo = %q, err = %v", echoed, err)
	}
	session := waitForSession(t, server.core, "alice")
	if session.Client != "192.0.2.10:50000" {
		t.Fatalf("client = %q", session.Client)
	}
}

func TestProxyProtocolV2IPv6(t *testing.T) {
	server := startProxyTestServer(t, 2*time.Second, "")
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)

	header := v2IPv6Header(netip.MustParseAddr("2001:db8:1:2::1"), 50000)
	forwarder := startHeaderForwarder(t, fmt.Sprintf("127.0.0.1:%d", server.port), string(header))
	conn, err := net.Dial("tcp", forwarder.Addr().String())
	if err != nil {
		t.Fatalf("dial forwarder: %v", err)
	}
	defer conn.Close()
	socksNegotiate(t, conn, "alice", "secret")
	if err = socksConnect(t, conn, echoAddr); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	if _, err = conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	echoed := make([]byte, 4)
	if _, err = io.ReadFull(conn, echoed); err != nil || string(echoed) != "ping" {
		t.Fatalf("echo = %q, err = %v", echoed, err)
	}
	session := waitForSession(t, server.core, "alice")
	if session.Client != "[2001:db8:1:2::1]:50000" {
		t.Fatalf("client = %q", session.Client)
	}
	summary := server.core.GetInstance().SessionTracker().UserIPs("alice")
	if summary.Count != 1 || summary.IPs[0].IP != "2001:db8:1:2::/64" {
		t.Fatalf("ip summary = %+v", summary)
	}
}

func TestProxyProtocolSlowConnectionsDoNotBlockAccept(t *testing.T) {
	if testing.Short() {
		t.Skip("opens 200 slow connections")
	}
	server := startProxyTestServer(t, 700*time.Millisecond, "")
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)

	slow := make([]net.Conn, 0, 200)
	defer func() {
		for _, conn := range slow {
			_ = conn.Close()
		}
	}()
	for i := 0; i < cap(slow); i++ {
		conn, err := server.dial()
		if err != nil {
			t.Fatalf("dial slow %d: %v", i, err)
		}
		// A single byte in the header leaves the preprocessor blocked until
		// the header timeout; the accept loop must keep running.
		if _, err = conn.Write([]byte("P")); err != nil {
			t.Fatalf("write slow %d: %v", i, err)
		}
		slow = append(slow, conn)
	}

	started := time.Now()
	conn, err := server.dial()
	if err != nil {
		t.Fatalf("dial fast: %v", err)
	}
	defer conn.Close()
	if _, err = conn.Write([]byte("PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")); err != nil {
		t.Fatalf("write header: %v", err)
	}
	socksNegotiate(t, conn, "alice", "secret")
	if err = socksConnect(t, conn, echoAddr); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("new connection took %v behind slow connections", elapsed)
	}
}

func TestProxyProtocolSourceRoutingUsesPeerNotClient(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)

	// The peer is 127.0.0.1, so a rule on the relay range must reject the
	// session even though the verified client address is 192.0.2.10.
	rejectRelay := startProxyTestServer(t, 2*time.Second, `{"rules":[{"source_ip_cidr":["127.0.0.0/8"],"action":"reject"}]}`)
	conn, err := rejectRelay.dial()
	if err != nil {
		t.Fatalf("dial relay-rule server: %v", err)
	}
	if _, err = conn.Write([]byte("PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")); err != nil {
		t.Fatalf("write header: %v", err)
	}
	socksNegotiate(t, conn, "alice", "secret")
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if err = socksConnect(t, conn, echoAddr); err == nil {
		_, _ = conn.Write([]byte("ping"))
		buffer := make([]byte, 4)
		if _, readErr := io.ReadFull(conn, buffer); readErr == nil {
			t.Fatal("source_ip_cidr on the relay did not reject the session")
		}
	}
	_ = conn.Close()

	// A rule on the verified client range must not match: Source stays the
	// peer address for routing.
	rejectClient := startProxyTestServer(t, 2*time.Second, `{"rules":[{"source_ip_cidr":["192.0.2.0/24"],"action":"reject"}]}`)
	conn, err = rejectClient.dial()
	if err != nil {
		t.Fatalf("dial client-rule server: %v", err)
	}
	defer conn.Close()
	if _, err = conn.Write([]byte("PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")); err != nil {
		t.Fatalf("write header: %v", err)
	}
	socksNegotiate(t, conn, "alice", "secret")
	if err = socksConnect(t, conn, echoAddr); err != nil {
		t.Fatalf("source_ip_cidr matched the verified client address: %v", err)
	}
	if _, err = conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	echoed := make([]byte, 4)
	if _, err = io.ReadFull(conn, echoed); err != nil || string(echoed) != "ping" {
		t.Fatalf("echo = %q, err = %v", echoed, err)
	}
}

func startBytewiseHeaderForwarder(t *testing.T, target string, header string) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("forwarder listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close()
				upstream, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer upstream.Close()
				for i := 0; i < len(header); i++ {
					if _, err = upstream.Write([]byte{header[i]}); err != nil {
						return
					}
					time.Sleep(time.Millisecond)
				}
				done := make(chan struct{}, 2)
				go func() {
					_, _ = io.Copy(upstream, client)
					done <- struct{}{}
				}()
				go func() {
					_, _ = io.Copy(client, upstream)
					done <- struct{}{}
				}()
				<-done
			}()
		}
	}()
	return listener
}

func v2IPv6Header(source netip.Addr, sourcePort uint16) []byte {
	header := []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A, 0x21, 0x21, 0x00, 0x24}
	payload := make([]byte, 36)
	copy(payload[0:16], source.AsSlice())
	copy(payload[16:32], netip.MustParseAddr("2001:db8::2").AsSlice())
	binary.BigEndian.PutUint16(payload[32:34], sourcePort)
	binary.BigEndian.PutUint16(payload[34:36], 443)
	return append(header, payload...)
}

func TestProxyProtocolClientAddrIgnoresForwardedFor(t *testing.T) {
	session := runProxyTransportCase(t,
		`"transport": {"type": "ws", "path": "/ws"}`,
		`"transport": {"type": "ws", "path": "/ws", "headers": {"X-Forwarded-For": "203.0.113.99"}}`)
	if session.Client != "192.0.2.10:50000" {
		t.Fatalf("client = %q, want the PROXY address", session.Client)
	}
	if !strings.HasPrefix(session.Source, "203.0.113.99:") {
		t.Fatalf("source = %q, want the spoofed X-Forwarded-For", session.Source)
	}
}

func TestProxyProtocolEndToEndReality(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	handshakeTarget := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte("ok"))
	}))
	t.Cleanup(handshakeTarget.Close)
	handshakePort := handshakeTarget.Listener.Addr().(*net.TCPAddr).Port

	privateKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate reality key: %v", err)
	}
	privateKeyText := base64.RawURLEncoding.EncodeToString(privateKey.Bytes())
	publicKeyText := base64.RawURLEncoding.EncodeToString(privateKey.PublicKey().Bytes())
	const shortID = "0123456789abcdef"
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	const serverName = "www.microsoft.com"

	vlessPort := freeTCPPort(t)
	socksPort := freeTCPPort(t)
	serverConfig := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "vless",
			"tag": "reality-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"name": "alice", "uuid": "%s"}],
			"tls": {
				"enabled": true,
				"server_name": "%s",
				"reality": {
					"enabled": true,
					"handshake": {"server": "127.0.0.1", "server_port": %d},
					"private_key": "%s",
					"short_id": ["%s"]
				}
			}
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, vlessPort, uuid, serverName, handshakePort, privateKeyText, shortID)

	server := NewCore()
	server.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(vlessPort): {
			Mode:          ProxyProtocolModeStrict,
			InboundTag:    "reality-in",
			Trusted:       []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			HeaderTimeout: 2 * time.Second,
		},
	})
	if err := server.Start([]byte(serverConfig)); err != nil {
		skipIfFeatureMissing(t, err)
		t.Fatalf("start reality server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })

	forwarder := startHeaderForwarder(t,
		fmt.Sprintf("127.0.0.1:%d", vlessPort),
		"PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")
	forwarderPort := forwarder.Addr().(*net.TCPAddr).Port

	clientConfig := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d
		}],
		"outbounds": [{
			"type": "vless",
			"tag": "reality-out",
			"server": "127.0.0.1",
			"server_port": %d,
			"uuid": "%s",
			"tls": {
				"enabled": true,
				"server_name": "%s",
				"utls": {"enabled": true, "fingerprint": "chrome"},
				"reality": {"enabled": true, "public_key": "%s", "short_id": "%s"}
			}
		}]
	}`, socksPort, forwarderPort, uuid, serverName, publicKeyText, shortID)

	client := NewCore()
	if err := client.Start([]byte(clientConfig)); err != nil {
		t.Fatalf("start reality client: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort))
	if err != nil {
		t.Fatalf("dial client socks: %v", err)
	}
	defer conn.Close()
	socksNegotiateNoAuth(t, conn)
	if err = socksConnect(t, conn, echoAddr); err != nil {
		t.Fatalf("socks connect through reality: %v", err)
	}
	if _, err = conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	echoed := make([]byte, 4)
	if _, err = io.ReadFull(conn, echoed); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(echoed) != "ping" {
		t.Fatalf("echo = %q", echoed)
	}
	session := waitForSession(t, server, "alice")
	if session.Client != "192.0.2.10:50000" {
		t.Fatalf("client over reality = %q", session.Client)
	}
}

func runSocksEcho(t *testing.T, conn net.Conn, target *net.TCPAddr, payload string) {
	t.Helper()
	socksNegotiate(t, conn, "alice", "secret")
	if err := socksConnect(t, conn, target); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	echoed := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echoed); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(echoed) != payload {
		t.Fatalf("echo = %q, want %q", echoed, payload)
	}
}

func waitForSessionClient(t *testing.T, c *Core, user, client string) SessionInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := c.GetInstance(); instance != nil {
			for _, session := range instance.SessionTracker().Sessions() {
				if session.User == user && session.Client == client {
					return session
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	var seen []string
	if instance := c.GetInstance(); instance != nil {
		for _, session := range instance.SessionTracker().Sessions() {
			if session.User == user {
				seen = append(seen, session.Client)
			}
		}
	}
	t.Fatalf("no live session for %q with client %q (seen %v)", user, client, seen)
	return SessionInfo{}
}

// TestProxyProtocolAutoModeEndToEnd drives one real SOCKS request through the
// same inbound three times: no header, PROXY v1 and PROXY v2. The inbound keeps
// the auto default, so only the relay's behavior changes between requests.
func TestProxyProtocolAutoModeEndToEnd(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	port := freeTCPPort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "auto-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"username": "alice", "password": "secret"}]
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port)

	c := NewCore()
	c.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(port): {
			Mode:          ProxyProtocolModeAuto,
			InboundTag:    "auto-in",
			Trusted:       []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			HeaderTimeout: 2 * time.Second,
		},
	})
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	address := fmt.Sprintf("127.0.0.1:%d", port)

	// 1. No header: the relay does not send PROXY, the peer address stays
	// authoritative.
	noHeader, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial no header: %v", err)
	}
	peer := noHeader.LocalAddr().String()
	runSocksEcho(t, noHeader, echoAddr, "no-header")
	session := waitForSessionClient(t, c, "alice", peer)
	if session.Source != peer {
		t.Fatalf("source = %q, want peer %q", session.Source, peer)
	}
	_ = noHeader.Close()

	// 2. PROXY v1 from the same trusted relay port.
	v1, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial v1: %v", err)
	}
	if _, err = v1.Write([]byte("PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n")); err != nil {
		t.Fatalf("write v1 header: %v", err)
	}
	runSocksEcho(t, v1, echoAddr, "v1")
	session = waitForSessionClient(t, c, "alice", "192.0.2.10:50000")
	if session.Source == session.Client {
		t.Fatalf("source was replaced by the verified client: %q", session.Source)
	}
	_ = v1.Close()

	// 3. PROXY v2 in front of the same handshake.
	v2, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatalf("dial v2: %v", err)
	}
	if _, err = v2.Write(v2TCP4Header(netip.MustParseAddr("203.0.113.5"), 60000)); err != nil {
		t.Fatalf("write v2 header: %v", err)
	}
	runSocksEcho(t, v2, echoAddr, "v2")
	session = waitForSessionClient(t, c, "alice", "203.0.113.5:60000")
	if session.Source == session.Client {
		t.Fatalf("source was replaced by the verified client: %q", session.Source)
	}
	_ = v2.Close()
}

// Strict mode still rejects a trusted relay that connects without a header.
func TestProxyProtocolStrictRejectsHeaderlessEndToEnd(t *testing.T) {
	port := freeTCPPort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "strict-in",
			"listen": "127.0.0.1",
			"listen_port": %d
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port)
	c := NewCore()
	c.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(port): {
			Mode:          ProxyProtocolModeStrict,
			InboundTag:    "strict-in",
			Trusted:       []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
			HeaderTimeout: 500 * time.Millisecond,
		},
	})
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err = conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("write greeting: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	reply := make([]byte, 2)
	if n, readErr := conn.Read(reply); readErr == nil {
		t.Fatalf("strict mode replied to a headerless handshake: %v", reply[:n])
	}
}

// TestProxyProtocolAutoModeDualStack checks the IPv4 and IPv6 trusted ranges
// separately on a dual-stack listener, with and without a header.
func TestProxyProtocolAutoModeDualStack(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	port := freeTCPPort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "dual-in",
			"listen": "::",
			"listen_port": %d,
			"users": [{"username": "alice", "password": "secret"}]
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port)
	c := NewCore()
	c.SetProxyProtocolPolicies(map[uint16]ProxyProtocolConfig{
		uint16(port): {
			Mode:       ProxyProtocolModeAuto,
			InboundTag: "dual-in",
			Trusted: []netip.Prefix{
				netip.MustParsePrefix("127.0.0.1/32"),
				netip.MustParsePrefix("::1/128"),
			},
			HeaderTimeout: 2 * time.Second,
		},
	})
	if err := c.Start([]byte(config)); err != nil {
		t.Fatalf("start core: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	run := func(name, address, header, wantClient string) {
		t.Run(name, func(t *testing.T) {
			conn, err := net.Dial("tcp", address)
			if err != nil {
				t.Skipf("%s is not reachable here: %v", address, err)
			}
			defer conn.Close()
			peer := conn.LocalAddr().String()
			if header != "" {
				if _, err = conn.Write([]byte(header)); err != nil {
					t.Fatalf("write header: %v", err)
				}
			}
			runSocksEcho(t, conn, echoAddr, name)
			if wantClient == "" {
				wantClient = peer
			}
			session := waitForSessionClient(t, c, "alice", wantClient)
			if session.Source == session.Client && header != "" {
				t.Fatalf("source was overwritten by the declared client: %q", session.Source)
			}
		})
	}

	run("ipv4-no-header", fmt.Sprintf("127.0.0.1:%d", port), "", "")
	run("ipv4-v1", fmt.Sprintf("127.0.0.1:%d", port),
		"PROXY TCP4 192.0.2.10 203.0.113.1 50000 443\r\n", "192.0.2.10:50000")
	run("ipv6-no-header", fmt.Sprintf("[::1]:%d", port), "", "")
	run("ipv6-v1", fmt.Sprintf("[::1]:%d", port),
		"PROXY TCP6 2001:db8::1 2001:db8::2 50000 443\r\n", "[2001:db8::1]:50000")
}
