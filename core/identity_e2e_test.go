package core

import (
	"fmt"
	"io"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
)

func waitForSessionIdentity(t *testing.T, c *Core, user string, clientID uint64) SessionInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := c.GetInstance(); instance != nil {
			for _, session := range instance.SessionTracker().Sessions() {
				if session.User == user && session.ClientID == clientID {
					return session
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	var seen []SessionInfo
	if instance := c.GetInstance(); instance != nil {
		seen = instance.SessionTracker().Sessions()
	}
	t.Fatalf("no live session for %q id=%d (seen %+v)", user, clientID, seen)
	return SessionInfo{}
}

func waitForUserSessionCount(t *testing.T, c *Core, user string, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		count := 0
		if instance := c.GetInstance(); instance != nil {
			for _, session := range instance.SessionTracker().Sessions() {
				if session.User == user {
					count++
				}
			}
		}
		if count == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("user %q session count did not reach %d", user, want)
}

func vlessIdentityInbound(port int, username, uuid string) string {
	return fmt.Sprintf(`{
		"type": "vless",
		"tag": "vless-id",
		"listen": "127.0.0.1",
		"listen_port": %d,
		"users": [{"name": %q, "uuid": %q}]
	}`, port, username, uuid)
}

func vlessIdentityServerConfig(port int, username, uuid string) string {
	return fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [%s],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, vlessIdentityInbound(port, username, uuid))
}

func startVlessIdentityClient(t *testing.T, serverPort int, uuid string) int {
	t.Helper()
	socksPort := freeTCPPort(t)
	config := fmt.Sprintf(`{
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
			"uuid": %q
		}]
	}`, socksPort, serverPort, uuid)
	client := NewCore()
	if err := client.Start([]byte(config)); err != nil {
		t.Fatalf("start client: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })
	return socksPort
}

func openSocksEcho(t *testing.T, socksPort int, target *net.TCPAddr) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort))
	if err != nil {
		t.Fatalf("dial client socks: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	socksNegotiateNoAuth(t, conn)
	if err := socksConnect(t, conn, target); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	return conn
}

func echoPayload(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	defer conn.SetDeadline(time.Time{})
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	buffer := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, buffer); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(buffer) != payload {
		t.Fatalf("echo = %q, want %q", buffer, payload)
	}
}

func mustReadAndAckBatch(t *testing.T, tracker *SessionTracker) TrafficBatch {
	t.Helper()
	batch := tracker.ReadTrafficBatch()
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatalf("ack batch %d failed", batch.ID)
	}
	return batch
}

// TestStableIdentityRealVlessRenameRecreate drives isolated real VLESS
// connections through the local tests. It verifies the identity is fixed at
// authentication: rename keeps the id, same-name recreate gets a new id, and
// old sessions keep billing the old id across later traffic and close.
func TestStableIdentityRealVlessRenameRecreate(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const uuid1 = "b831381d-6324-4d53-ad4f-8cda48b30811"
	const uuid2 = "11111111-2222-3333-4444-555555555555"
	serverPort := freeTCPPort(t)

	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"alice": 42})
	// Use a synthetic managed fixture with no provenance sidecar.
	if err := server.StartWithInboundOrigins([]byte(vlessIdentityServerConfig(serverPort, "alice", uuid1)), nil, nil); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()

	clientPort1 := startVlessIdentityClient(t, serverPort, uuid1)
	conn1 := openSocksEcho(t, clientPort1, echoAddr)
	echoPayload(t, conn1, "ping")
	session := waitForSessionIdentity(t, server, "alice", 42)
	if session.ClientID != 42 {
		t.Fatalf("session id = %d, want 42", session.ClientID)
	}
	// Discard handshake window.
	mustReadAndAckBatch(t, tracker)

	// Rename the client: same stable id 42, new display name alice2.
	server.SetClientIdentities(map[string]uint64{"alice2": 42})
	renamedConfig := vlessIdentityInbound(serverPort, "alice2", uuid1)
	if handled, err := server.UpdateInboundUsers([]byte(renamedConfig)); err != nil || !handled {
		t.Fatalf("rename update: handled=%v err=%v", handled, err)
	}
	conn2 := openSocksEcho(t, clientPort1, echoAddr)
	echoPayload(t, conn2, "pong")
	waitForSessionIdentity(t, server, "alice2", 42)
	// Old connection keeps its captured name and id.
	echoPayload(t, conn1, "old")
	batch := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 7 || down != 7 {
		t.Fatalf("rename traffic id42 = %d/%d, want 7/7", up, down)
	}
	users := batchUserMap(batch)
	if entry := users[42]["alice"]; entry.Up != 3 || entry.Down != 3 {
		t.Fatalf("old session identity = %+v, want alice 3/3", entry)
	}
	if entry := users[42]["alice2"]; entry.Up != 4 || entry.Down != 4 {
		t.Fatalf("renamed session identity = %+v, want alice2 4/4", entry)
	}

	// Delete client 42 and recreate a different client under name alice2.
	server.SetClientIdentities(map[string]uint64{"alice2": 99})
	recreatedConfig := vlessIdentityInbound(serverPort, "alice2", uuid2)
	if handled, err := server.UpdateInboundUsers([]byte(recreatedConfig)); err != nil || !handled {
		t.Fatalf("recreate update: handled=%v err=%v", handled, err)
	}
	clientPort2 := startVlessIdentityClient(t, serverPort, uuid2)
	conn3 := openSocksEcho(t, clientPort2, echoAddr)
	echoPayload(t, conn3, "new")
	waitForSessionIdentity(t, server, "alice2", 99)
	waitForUserSessionCount(t, server, "alice2", 2)

	// Old sessions (conn1 name alice, conn2 name alice2) still bill 42; the new
	// connection bills 99 even though the name alice2 is identical.
	echoPayload(t, conn2, "more")
	echoPayload(t, conn3, "data")
	echoPayload(t, conn2, "bye")
	_ = conn2.Close()
	waitForUserSessionCount(t, server, "alice2", 1)
	echoPayload(t, conn3, "after")

	batch = mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 7 || down != 7 {
		t.Fatalf("old client 42 after recreate = %d/%d, want 7/7", up, down)
	}
	if up, down := sumClient(batch, 99); up != 12 || down != 12 {
		t.Fatalf("new client 99 = %d/%d, want 12/12", up, down)
	}
	users = batchUserMap(batch)
	if entry := users[42]["alice2"]; entry.Up != 7 || entry.Down != 7 {
		t.Fatalf("old alice2 session traffic = %+v, want 7/7", entry)
	}
	if entry := users[99]["alice2"]; entry.Up != 12 || entry.Down != 12 {
		t.Fatalf("new alice2 session traffic = %+v, want 12/12", entry)
	}
	if entry := users[99]["alice"]; entry.Up != 0 || entry.Down != 0 {
		t.Fatalf("new client inherited old name traffic: %+v", entry)
	}

	// Closing the remaining old connection leaves its residual bytes on 42.
	echoPayload(t, conn1, "end")
	_ = conn1.Close()
	_ = conn3.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(tracker.Sessions()) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	batch = mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 3 || down != 3 {
		t.Fatalf("closed session residual = %d/%d, want 3/3", up, down)
	}
	if up, down := sumClient(batch, 99); up != 0 || down != 0 {
		t.Fatalf("closed old bytes leaked to new client: %d/%d", up, down)
	}
}

func TestIdentityRegistrySnapshotAndPrincipal(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 7, "": 1, "zero": 0})
	if got := registry.Principal("alice"); got.ClientID != 42 || got.Name != "alice" || !got.Managed() {
		t.Fatalf("alice principal = %+v", got)
	}
	if got := registry.Principal("ghost"); got.ClientID != 0 || got.Name != "ghost" || got.Managed() {
		t.Fatalf("ghost principal = %+v", got)
	}
	if snap := registry.Snapshot(); len(snap) != 2 || snap["alice"] != 42 || snap["bob"] != 7 {
		t.Fatalf("snapshot = %+v", snap)
	}
	registry.Replace(map[string]uint64{"alice": 99})
	if id, ok := registry.Lookup("bob"); ok || id != 0 {
		t.Fatalf("removed bob lookup = %d,%v", id, ok)
	}
	if got := registry.Principal("alice"); got.ClientID != 99 {
		t.Fatalf("recreated alice = %+v", got)
	}
	if registry.Revision() != 2 {
		t.Fatalf("revision = %d, want 2", registry.Revision())
	}
}

func vlessMultiplexServerConfig(port int, username, uuid string) string {
	return fmt.Sprintf(`{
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
}

func vlessMultiplexInbound(port int, username, uuid string) string {
	return fmt.Sprintf(`{
		"type": "vless",
		"tag": "vless-mux",
		"listen": "127.0.0.1",
		"listen_port": %d,
		"users": [{"name": %q, "uuid": %q}],
		"multiplex": {"enabled": true}
	}`, port, username, uuid)
}

func startVlessMultiplexClient(t *testing.T, serverPort int, uuid string) int {
	t.Helper()
	socksPort := freeTCPPort(t)
	config := fmt.Sprintf(`{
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
			"uuid": %q,
			"multiplex": {"enabled": true, "protocol": "smux", "max_connections": 1, "min_streams": 1}
		}]
	}`, socksPort, serverPort, uuid)
	client := NewCore()
	if err := client.Start([]byte(config)); err != nil {
		t.Fatalf("start mux client: %v", err)
	}
	t.Cleanup(func() { _ = client.Stop() })
	return socksPort
}

type clientRuntimeWant struct {
	clientID uint64
	up, down int64
}

func waitClientRuntimeTotals(t *testing.T, tracker *SessionTracker, wants ...clientRuntimeWant) ClientRuntimeSnapshot {
	t.Helper()
	ids := make([]uint64, len(wants))
	for i, want := range wants {
		ids[i] = want.clientID
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		snapshot := tracker.ClientRuntimeSummarySnapshot(ids)
		if !snapshot.Running || len(snapshot.Clients) != len(wants) {
			t.Fatalf("client runtime snapshot not ready: %+v wants=%+v", snapshot, wants)
		}
		allEqual := true
		for i, want := range wants {
			got := snapshot.Clients[i]
			if got.ClientID != want.clientID {
				t.Fatalf("client runtime snapshot id = %d, want %d (snapshot %+v)", got.ClientID, want.clientID, snapshot)
			}
			if got.Up > want.up || got.Down > want.down {
				t.Fatalf("client runtime counter exceeded id=%d got=%d/%d want=%d/%d (snapshot %+v wants=%+v)", want.clientID, got.Up, got.Down, want.up, want.down, snapshot, wants)
			}
			if got.Up != want.up || got.Down != want.down {
				allEqual = false
			}
		}
		if allEqual {
			return snapshot
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("client runtime counter wait timeout snapshot=%+v wants=%+v", snapshot, wants)
		}
		runtime.Gosched()
	}
}

// TestStableIdentityRealVlessMultiplexKeepsCarrierAuth verifies that streams
// opened later on an existing multiplex carrier keep the identity captured when
// the carrier authenticated, even after rename/recreate updates the auth table.
func TestStableIdentityRealVlessMultiplexKeepsCarrierAuth(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const uuid1 = "b831381d-6324-4d53-ad4f-8cda48b30811"
	const uuid2 = "11111111-2222-3333-4444-555555555555"
	serverPort := freeTCPPort(t)

	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"alice": 42})
	// Use a synthetic managed fixture with no provenance sidecar.
	if err := server.StartWithInboundOrigins([]byte(vlessMultiplexServerConfig(serverPort, "alice", uuid1)), nil, nil); err != nil {
		t.Fatalf("start mux server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()

	clientPort1 := startVlessMultiplexClient(t, serverPort, uuid1)
	conn1 := openSocksEcho(t, clientPort1, echoAddr)
	echoPayload(t, conn1, "a")
	waitForSessionIdentity(t, server, "alice", 42)
	firstReady := waitClientRuntimeTotals(t, tracker, clientRuntimeWant{clientID: 42, up: 1, down: 1})
	firstBatch := mustReadAndAckBatch(t, tracker)
	if firstBatch.Instance != firstReady.Instance {
		t.Fatalf("first batch instance = %q, want %q", firstBatch.Instance, firstReady.Instance)
	}
	if len(firstBatch.Unmanaged) != 0 {
		t.Fatalf("first batch unmanaged = %+v, want none", firstBatch.Unmanaged)
	}
	if len(firstBatch.Users) != 1 {
		t.Fatalf("first batch users = %+v, want only 42/alice 1/1", firstBatch.Users)
	}
	if entry := firstBatch.Users[0]; entry.ClientID != 42 || entry.Name != "alice" || entry.Up != 1 || entry.Down != 1 {
		t.Fatalf("first batch user = %+v, want 42/alice 1/1", entry)
	}
	if pending, ok := tracker.PendingTrafficBatch(); ok {
		t.Fatalf("first batch still pending after ACK: %+v", pending)
	}

	// Rename and recreate authorization entries while the carrier stays open.
	server.SetClientIdentities(map[string]uint64{"alice2": 42})
	if handled, err := server.UpdateInboundUsers([]byte(vlessMultiplexInbound(serverPort, "alice2", uuid1))); err != nil || !handled {
		t.Fatalf("rename mux update: handled=%v err=%v", handled, err)
	}
	// New stream on the already-authenticated carrier must stay on 42/alice.
	conn2 := openSocksEcho(t, clientPort1, echoAddr)
	echoPayload(t, conn2, "b")

	// Recreate same name with new id and new credential; old carrier unchanged.
	server.SetClientIdentities(map[string]uint64{"alice2": 99})
	if handled, err := server.UpdateInboundUsers([]byte(vlessMultiplexInbound(serverPort, "alice2", uuid2))); err != nil || !handled {
		t.Fatalf("recreate mux update: handled=%v err=%v", handled, err)
	}
	clientPort2 := startVlessMultiplexClient(t, serverPort, uuid2)
	conn3 := openSocksEcho(t, clientPort2, echoAddr)
	echoPayload(t, conn3, "c")
	waitForSessionIdentity(t, server, "alice2", 99)
	echoPayload(t, conn1, "d")
	echoPayload(t, conn3, "e")
	lastReady := waitClientRuntimeTotals(t, tracker,
		clientRuntimeWant{clientID: 42, up: 3, down: 3},
		clientRuntimeWant{clientID: 99, up: 2, down: 2},
	)

	batch := mustReadAndAckBatch(t, tracker)
	if batch.Instance != firstBatch.Instance || batch.Instance != lastReady.Instance {
		t.Fatalf("batch instance changed: first=%q lastReady=%q batch=%q", firstBatch.Instance, lastReady.Instance, batch.Instance)
	}
	if firstBatch.ID == 0 || batch.ID == 0 || firstBatch.ID == batch.ID {
		t.Fatalf("batch ACK ids = %d, %d", firstBatch.ID, batch.ID)
	}
	if up, down := sumClient(batch, 42); up != 2 || down != 2 {
		t.Fatalf("old carrier client 42 = %d/%d, want 2/2 (b+d)", up, down)
	}
	if up, down := sumClient(batch, 99); up != 2 || down != 2 {
		t.Fatalf("new carrier client 99 = %d/%d, want 2/2 (c+e)", up, down)
	}
	users := batchUserMap(batch)
	if entry := users[42]["alice"]; entry.Up != 2 || entry.Down != 2 {
		t.Fatalf("old carrier stayed on captured identity: %+v (all users %+v)", entry, batch.Users)
	}
	if entry := users[99]["alice2"]; entry.Up != 2 || entry.Down != 2 {
		t.Fatalf("new carrier identity: %+v", entry)
	}
	if len(batch.Users) != 2 {
		t.Fatalf("last batch users = %+v, want only 42/alice 2/2 and 99/alice2 2/2", batch.Users)
	}
	for _, entry := range batch.Users {
		if !(entry.ClientID == 42 && entry.Name == "alice" && entry.Up == 2 && entry.Down == 2) &&
			!(entry.ClientID == 99 && entry.Name == "alice2" && entry.Up == 2 && entry.Down == 2) {
			t.Fatalf("last batch unexpected user attribution: %+v (all users %+v)", entry, batch.Users)
		}
	}
	if len(batch.Unmanaged) != 0 {
		t.Fatalf("last batch unmanaged = %+v, want none", batch.Unmanaged)
	}
	if pending, ok := tracker.PendingTrafficBatch(); ok {
		t.Fatalf("last batch still pending after ACK: %+v", pending)
	}
}
