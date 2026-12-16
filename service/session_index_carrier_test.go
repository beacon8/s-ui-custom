package service

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
)

func startServiceCarrierServer(t *testing.T, username, uuid string) (*core.Core, int) {
	t.Helper()
	port := sessionIndexFreePort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "vless",
			"tag": "vless-mux",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"name": %q, "uuid": %q}],
			"multiplex": {"enabled": true}
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port, username, uuid)
	server := core.NewCore()
	server.SetClientIdentities(map[string]uint64{username: 42})
	if err := server.StartWithInboundOrigins([]byte(config), nil, nil); err != nil {
		t.Fatalf("start carrier server: %v", err)
	}
	prev := corePtr
	corePtr = server
	t.Cleanup(func() {
		corePtr = prev
		_ = server.Stop()
	})
	return server, port
}

func startServiceCarrierClient(t *testing.T, serverPort int, uuid string) string {
	t.Helper()
	socksPort := sessionIndexFreePort(t)
	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"username": "alice", "password": "secret"}]
		}],
		"outbounds": [{
			"type": "vless",
			"tag": "vless-out",
			"server": "127.0.0.1",
			"server_port": %d,
			"uuid": %q,
			"multiplex": {"enabled": true, "protocol": "smux", "max_connections": 1, "min_streams": 1}
		}]
	}`, socksPort, serverPort, uuid)
	client := core.NewCore()
	if err := client.Start([]byte(config)); err != nil {
		t.Fatalf("start carrier client: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })
	return fmt.Sprintf("127.0.0.1:%d", socksPort)
}

func waitServiceClientSessions(t *testing.T, server *core.Core, clientID uint64, wantAtLeast int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := server.GetInstance(); instance != nil && instance.SessionTracker() != nil {
			if instance.SessionTracker().ClientSessions(clientID, 0, 10).Total >= wantAtLeast {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client %d sessions did not reach %d", clientID, wantAtLeast)
}

func waitServiceClientSessionsZero(t *testing.T, server *core.Core, clientID uint64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := server.GetInstance(); instance != nil && instance.SessionTracker() != nil {
			if instance.SessionTracker().ClientSessions(clientID, 0, 10).Total == 0 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client %d sessions did not drain", clientID)
}

func expectServiceConnBroken(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("x")); err != nil {
		return
	}
	one := make([]byte, 1)
	if _, err := conn.Read(one); err == nil {
		t.Fatal("connection remained usable after carrier close")
	}
}

func TestSessionIndexServiceCarrierActiveKickAndPermanentRevokeRealVless(t *testing.T) {
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	server, serverPort := startServiceCarrierServer(t, "alice", uuid)
	echo := sessionIndexEchoServer(t)
	socksAddr := startServiceCarrierClient(t, serverPort, uuid)
	svc := &SessionIndexService{}

	conn := sessionIndexSocksConn(t, socksAddr, "alice", "secret", echo)
	echoThroughProxy(t, conn, "ping")
	waitServiceClientSessions(t, server, 42, 1)

	// Active kick: routed sessions + ID-indexed protocol carrier are closed.
	closed, err := svc.CloseClientSessions(42)
	if err != nil || closed < 1 {
		t.Fatalf("CloseClientSessions = %d, %v", closed, err)
	}
	expectServiceConnBroken(t, conn)
	waitServiceClientSessionsZero(t, server, 42)

	// Still-authorized client reconnects immediately after active kick.
	reconnected := sessionIndexSocksConn(t, socksAddr, "alice", "secret", echo)
	echoThroughProxy(t, reconnected, "back")
	waitServiceClientSessions(t, server, 42, 1)

	// Permanent revoke API closes both routed and carrier scope and reports both.
	result, err := svc.RevokeClientSessions([]uint64{0, 42, 42})
	if err != nil || result.RoutedSessions < 1 || result.CarrierSessions != 1 {
		t.Fatalf("RevokeClientSessions = %+v, %v", result, err)
	}
	expectServiceConnBroken(t, reconnected)
	waitServiceClientSessionsZero(t, server, 42)
	if repeat, err := svc.RevokeClientSessions([]uint64{42}); err != nil || repeat.RoutedSessions != 0 || repeat.CarrierSessions != 0 {
		t.Fatalf("repeat RevokeClientSessions = %+v, %v", repeat, err)
	}
}
