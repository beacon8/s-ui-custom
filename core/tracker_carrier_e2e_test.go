package core

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

func waitForClientSessionCount(t *testing.T, c *Core, clientID uint64, min int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := c.GetInstance(); instance != nil && instance.SessionTracker() != nil {
			if instance.SessionTracker().ClientSessions(clientID, 0, 10).Total >= min {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client %d sessions did not reach %d", clientID, min)
}

func waitForClientSessionsZero(t *testing.T, c *Core, clientID uint64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if instance := c.GetInstance(); instance != nil && instance.SessionTracker() != nil {
			if instance.SessionTracker().ClientSessions(clientID, 0, 10).Total == 0 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client %d sessions did not drain", clientID)
}

func expectConnBroken(t *testing.T, conn net.Conn, what string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("x")); err != nil {
		return
	}
	buffer := make([]byte, 1)
	if _, err := conn.Read(buffer); err == nil {
		t.Fatalf("%s connection still working after carrier close", what)
	}
}

func trySocksEchoHandshake(socksPort int, target *net.TCPAddr) error {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", socksPort), time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil {
		return err
	}
	ip := target.IP.To4()
	request := []byte{0x05, 0x01, 0x00, 0x01, ip[0], ip[1], ip[2], ip[3], 0, 0}
	binary.BigEndian.PutUint16(request[8:10], uint16(target.Port))
	if _, err := conn.Write(request); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, make([]byte, 10)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte("z")); err != nil {
		return err
	}
	one := make([]byte, 1)
	if _, err := io.ReadFull(conn, one); err != nil {
		return err
	}
	if one[0] != 'z' {
		return fmt.Errorf("unexpected echo %q", one)
	}
	return nil
}

func TestStableIDCarrierRevokeRealVlessSmuxIsolation(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
	const uuidNew = "11111111-2222-3333-4444-555555555555"
	const uuidUnmanaged = "22222222-3333-4444-5555-666666666666"
	serverPort := freeTCPPort(t)

	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"alice": 42})
	// This fixture exercises managed accounting with a caller-supplied registry.
	if err := server.StartWithInboundOrigins([]byte(vlessMultiplexServerConfig(serverPort, "alice", uuidOld)), nil, nil); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()

	// Active carrier 1: old ID 42, captured name alice, credential uuidOld.
	clientOld := startVlessMultiplexClient(t, serverPort, uuidOld)
	oldStream1 := openSocksEcho(t, clientOld, echoAddr)
	echoPayload(t, oldStream1, "a")
	waitForSessionIdentity(t, server, "alice", 42)

	// Same name recreated with ID 99 and new credential; old carrier stays live.
	server.SetClientIdentities(map[string]uint64{"alice": 99})
	if handled, err := server.UpdateInboundUsers([]byte(vlessMultiplexInbound(serverPort, "alice", uuidNew))); err != nil || !handled {
		t.Fatalf("recreate update: %v %v", handled, err)
	}
	clientNew := startVlessMultiplexClient(t, serverPort, uuidNew)
	newStream1 := openSocksEcho(t, clientNew, echoAddr)
	echoPayload(t, newStream1, "bb")
	waitForSessionIdentity(t, server, "alice", 99)

	// Third carrier with the same display name but unmanaged ClientID 0.
	server.SetClientIdentities(map[string]uint64{})
	if handled, err := server.UpdateInboundUsers([]byte(vlessMultiplexInbound(serverPort, "alice", uuidUnmanaged))); err != nil || !handled {
		t.Fatalf("unmanaged update: %v %v", handled, err)
	}
	clientUnmanaged := startVlessMultiplexClient(t, serverPort, uuidUnmanaged)
	unmanagedStream1 := openSocksEcho(t, clientUnmanaged, echoAddr)
	echoPayload(t, unmanagedStream1, "ccc")
	waitForSessionIdentity(t, server, "alice", 0)

	// All three carriers exist before revocation (old 42, new 99, unmanaged 0).
	if got := tracker.ClientSessions(42, 0, 10).Total; got < 1 {
		t.Fatalf("old ID42 sessions before revoke = %d", got)
	}
	if got := tracker.ClientSessions(99, 0, 10).Total; got < 1 {
		t.Fatalf("new ID99 sessions before revoke = %d", got)
	}
	unmanagedBefore := 0
	for _, session := range tracker.Sessions() {
		if session.User == "alice" && session.ClientID == 0 {
			unmanagedBefore++
		}
	}
	if unmanagedBefore < 1 {
		t.Fatal("unmanaged same-name carrier/session not active before revoke")
	}

	// Revoke only old stable ID 42.
	if carriers := server.CloseClientCarriers([]uint64{0, 42, 42}); carriers != 1 {
		t.Fatalf("CloseClientCarriers(42) = %d, want 1 old carrier", carriers)
	}
	if repeat := server.CloseClientCarriers([]uint64{42}); repeat != 0 {
		t.Fatalf("repeat CloseClientCarriers(42) = %d, want 0", repeat)
	}

	// Old carrier/streams are cut and cannot open another stream.
	expectConnBroken(t, oldStream1, "old")
	if err := trySocksEchoHandshake(clientOld, echoAddr); err == nil {
		t.Fatal("old revoked carrier opened a new stream")
	}
	waitForClientSessionsZero(t, server, 42)

	// New ID99 carrier stays alive: existing and new streams both work.
	echoPayload(t, newStream1, "new-after")
	newStream2 := openSocksEcho(t, clientNew, echoAddr)
	echoPayload(t, newStream2, "new-stream2")
	if got := tracker.ClientSessions(99, 0, 10).Total; got < 2 {
		t.Fatalf("new ID99 sessions after old revoke = %d, want >=2", got)
	}

	// Unmanaged same-name carrier stays alive and opens new streams.
	echoPayload(t, unmanagedStream1, "unmanaged-after")
	unmanagedStream2 := openSocksEcho(t, clientUnmanaged, echoAddr)
	echoPayload(t, unmanagedStream2, "unmanaged-stream2")
	unmanagedAfter := 0
	for _, session := range tracker.Sessions() {
		if session.User == "alice" && session.ClientID == 0 {
			unmanagedAfter++
		}
	}
	if unmanagedAfter < 2 {
		t.Fatalf("unmanaged same-name sessions after revoke = %d, want >=2", unmanagedAfter)
	}

	// Exact stable-id traffic accounting remains intact (payload bytes only).
	batch := tracker.ReadTrafficBatch()
	if up, down := sumClient(batch, 42); up != int64(len("a")) || down != int64(len("a")) {
		t.Fatalf("ID42 accounting after close = %d/%d", up, down)
	}
	// New carrier payloads: bb + new-after + new-stream2; old 42 payload is not
	// attributed to new ID99.
	wantNew := int64(len("bb") + len("new-after") + len("new-stream2"))
	if up, down := sumClient(batch, 99); up != wantNew || down != wantNew {
		t.Fatalf("ID99 accounting = %d/%d, want %d", up, down, wantNew)
	}
	wantUnmanaged := int64(len("ccc") + len("unmanaged-after") + len("unmanaged-stream2"))
	var unmanagedUp, unmanagedDown int64
	for _, entry := range batch.Unmanaged {
		if entry.Tag == "alice" {
			unmanagedUp += entry.Up
			unmanagedDown += entry.Down
		}
	}
	if unmanagedUp != wantUnmanaged || unmanagedDown != wantUnmanaged {
		t.Fatalf("unmanaged same-name accounting = %d/%d, want %d", unmanagedUp, unmanagedDown, wantUnmanaged)
	}
	if !tracker.AckTrafficBatch(batch.ID) {
		t.Fatal("ack failed")
	}

	// Restore current authorization for the active-kick check (existing
	// unmanaged carrier keeps its captured principal).
	server.SetClientIdentities(map[string]uint64{"alice": 99})
	if handled, err := server.UpdateInboundUsers([]byte(vlessMultiplexInbound(serverPort, "alice", uuidNew))); err != nil || !handled {
		t.Fatalf("restore new auth: %v %v", handled, err)
	}
	// Active kick (temporary semantics) closes ID99 carrier; uuidNew is still
	// authorized so a fresh carrier can reconnect immediately.
	if kicked := server.KickClientCarriers(99); kicked != 1 {
		t.Fatalf("KickClientCarriers(99) = %d, want 1", kicked)
	}
	expectConnBroken(t, newStream1, "new kicked")
	waitForClientSessionsZero(t, server, 99)
	reconnectStream := openSocksEcho(t, clientNew, echoAddr)
	echoPayload(t, reconnectStream, "reconnected")
	waitForSessionIdentity(t, server, "alice", 99)
}

func TestStableIDCarrierRevokeRealVlessSmuxRename(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	serverPort := freeTCPPort(t)

	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"old-name": 77})
	if err := server.Start([]byte(vlessMultiplexServerConfig(serverPort, "old-name", uuid))); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()

	// Carrier captured old name/ID77.
	clientOld := startVlessMultiplexClient(t, serverPort, uuid)
	oldStream := openSocksEcho(t, clientOld, echoAddr)
	echoPayload(t, oldStream, "old")
	waitForSessionIdentity(t, server, "old-name", 77)

	// Rename same ID77; new carrier captured new name/ID77 while old stays alive.
	server.SetClientIdentities(map[string]uint64{"new-name": 77})
	if handled, err := server.UpdateInboundUsers([]byte(vlessMultiplexInbound(serverPort, "new-name", uuid))); err != nil || !handled {
		t.Fatalf("rename update: %v %v", handled, err)
	}
	clientNew := startVlessMultiplexClient(t, serverPort, uuid)
	newStream := openSocksEcho(t, clientNew, echoAddr)
	echoPayload(t, newStream, "new")
	waitForSessionIdentity(t, server, "new-name", 77)

	if got := tracker.ClientSessions(77, 0, 10).Total; got < 2 {
		t.Fatalf("rename ID77 sessions before revoke = %d, want >=2", got)
	}
	// Both captured-name carriers of ID77 are closed by one stable-ID revoke.
	if carriers := server.CloseClientCarriers([]uint64{77}); carriers != 2 {
		t.Fatalf("CloseClientCarriers(77) = %d, want 2 renamed carriers", carriers)
	}
	expectConnBroken(t, oldStream, "renamed old-name")
	expectConnBroken(t, newStream, "renamed new-name")
	waitForClientSessionsZero(t, server, 77)
	if repeat := server.CloseClientCarriers([]uint64{77}); repeat != 0 {
		t.Fatalf("repeat CloseClientCarriers(77) = %d", repeat)
	}
}
