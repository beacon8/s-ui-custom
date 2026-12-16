package core

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

type authGenUserSpec struct {
	Name string
	UUID string
}

func authGenInboundJSON(port int, tag string, users []authGenUserSpec, mux bool) string {
	var userJSON strings.Builder
	for i, user := range users {
		if i > 0 {
			userJSON.WriteByte(',')
		}
		fmt.Fprintf(&userJSON, `{"name":%q,"uuid":%q}`, user.Name, user.UUID)
	}
	muxJSON := ""
	if mux {
		muxJSON = `,"multiplex":{"enabled":true}`
	}
	return fmt.Sprintf(`{"type":"vless","tag":%q,"listen":"127.0.0.1","listen_port":%d,"users":[%s]%s}`, tag, port, userJSON.String(), muxJSON)
}

func authGenServerConfig(inbounds ...string) string {
	return fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [%s],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, strings.Join(inbounds, ","))
}

func waitInboundSessionCount(t *testing.T, c *Core, inbound, user string, clientID uint64, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last []SessionInfo
	for time.Now().Before(deadline) {
		count := 0
		last = nil
		if instance := c.GetInstance(); instance != nil && instance.SessionTracker() != nil {
			last = instance.SessionTracker().Sessions()
			for _, session := range last {
				if session.Inbound == inbound && session.User == user && session.ClientID == clientID {
					count++
				}
			}
		}
		if count == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("inbound %s user %s client %d session count != %d (seen %+v)", inbound, user, clientID, want, last)
}

func TestAuthGenerationRealVlessSmuxAndTCPRotationRevokesOnlyOldCredential(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidOldA  = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidNewA  = "11111111-2222-4333-8444-555555555555"
		uuidBobA  = "33333333-4444-4555-8666-777777777777"
		uuidB     = "44444444-5555-4666-8777-888888888888"
		uuidC     = "55555555-6666-4777-8888-999999999999"
		uuidGhost = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	)
	portA := freeTCPPort(t)
	portB := freeTCPPort(t)
	portC := freeTCPPort(t)
	configA := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{
		{Name: "alice", UUID: uuidOldA},
		{Name: "bob", UUID: uuidBobA},
		{Name: "ghost", UUID: uuidGhost},
	}, true)
	configArotated := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{
		{Name: "alice", UUID: uuidNewA},
		{Name: "bob", UUID: uuidBobA},
		{Name: "ghost", UUID: uuidGhost},
	}, true)
	configB := authGenInboundJSON(portB, "vless-b", []authGenUserSpec{{Name: "alice", UUID: uuidB}}, true)
	configC := authGenInboundJSON(portC, "vless-c", []authGenUserSpec{{Name: "alice", UUID: uuidC}}, true)

	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"alice": 42, "bob": 77})
	// The fixture stands in for managed clients and carries no provenance.
	if err := server.StartWithInboundOrigins([]byte(authGenServerConfig(configA, configB, configC)), nil, nil); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()

	// Old credential on inbound A: real smux carrier/stream and real TCP stream.
	oldSMuxPort := startVlessMultiplexClient(t, portA, uuidOldA)
	oldSMuxConn := openSocksEcho(t, oldSMuxPort, echoAddr)
	echoPayload(t, oldSMuxConn, "HELLO")
	oldTCPPort := startVlessIdentityClient(t, portA, uuidOldA)
	oldTCPConn := openSocksEcho(t, oldTCPPort, echoAddr)
	echoPayload(t, oldTCPConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-a", "alice", 42, 2)

	// Another still-authorized inbound B and an unrelated account bob on A.
	bPort := startVlessMultiplexClient(t, portB, uuidB)
	bConn := openSocksEcho(t, bPort, echoAddr)
	echoPayload(t, bConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-b", "alice", 42, 1)
	bobPort := startVlessMultiplexClient(t, portA, uuidBobA)
	bobConn := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-a", "bob", 77, 1)
	ghostPort := startVlessMultiplexClient(t, portA, uuidGhost)
	ghostConn := openSocksEcho(t, ghostPort, echoAddr)
	echoPayload(t, ghostConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-a", "ghost", 0, 1)

	// Recreate/rename identity namespace to same-name new ClientID 99.
	server.SetClientIdentities(map[string]uint64{"alice": 99, "bob": 77})
	if handled, err := server.UpdateInboundUsers([]byte(configC)); err != nil || !handled {
		t.Fatalf("update C for new ID: handled=%v err=%v", handled, err)
	}
	cPort := startVlessMultiplexClient(t, portC, uuidC)
	cConn := openSocksEcho(t, cPort, echoAddr)
	echoPayload(t, cConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-c", "alice", 99, 1)

	// Successful in-place auth-table switch on A: new credential same ID 99,
	// bob unchanged; no explicit revoke entry has run yet.
	if handled, err := server.UpdateInboundUsers([]byte(configArotated)); err != nil || !handled {
		t.Fatalf("rotate A: handled=%v err=%v", handled, err)
	}
	newSMuxPort := startVlessMultiplexClient(t, portA, uuidNewA)
	newSMuxConn := openSocksEcho(t, newSMuxPort, echoAddr)
	echoPayload(t, newSMuxConn, "HELLO")
	newTCPPort := startVlessIdentityClient(t, portA, uuidNewA)
	newTCPConn := openSocksEcho(t, newTCPPort, echoAddr)
	echoPayload(t, newTCPConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-a", "alice", 99, 2)

	// Before revocation, old and new credential paths on A are both live.
	echoPayload(t, oldSMuxConn, "HELLO")
	echoPayload(t, oldTCPConn, "HELLO")
	echoPayload(t, newSMuxConn, "HELLO")
	echoPayload(t, newTCPConn, "HELLO")
	if err := trySocksEchoHandshake(oldSMuxPort, echoAddr); err != nil {
		t.Fatalf("old carrier unexpectedly unavailable before revocation: %v", err)
	}
	// Old credential cannot establish a brand-new client/carrier after switch.
	freshOldPort := startVlessMultiplexClient(t, portA, uuidOldA)
	if err := trySocksEchoHandshake(freshOldPort, echoAddr); err == nil {
		t.Fatal("old credential established a new carrier after auth-table switch")
	}
	// Clear setup/handshake accounting and verify exact pre-revoke billing by ID.
	mustReadAndAckBatch(t, tracker)
	preRevoke := []struct {
		conn net.Conn
		text string
	}{
		{oldSMuxConn, "00001"}, {oldTCPConn, "00001"},
		{newSMuxConn, "00001"}, {newTCPConn, "00001"},
		{bConn, "00001"}, {cConn, "00001"}, {bobConn, "00001"}, {ghostConn, "00001"},
	}
	for _, item := range preRevoke {
		echoPayload(t, item.conn, item.text)
	}
	batch := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 15 || down != 15 {
		t.Fatalf("pre-revoke ID42 = %d/%d, want 15/15 (old A tcp+smux + B)", up, down)
	}
	if up, down := sumClient(batch, 99); up != 15 || down != 15 {
		t.Fatalf("pre-revoke ID99 = %d/%d, want 15/15 (new A tcp+smux + C)", up, down)
	}
	if up, down := sumClient(batch, 77); up != 5 || down != 5 {
		t.Fatalf("pre-revoke ID77 = %d/%d, want 5/5 (bob A)", up, down)
	}
	if up, down := sumUnmanaged(batch, "ghost"); up != 5 || down != 5 {
		t.Fatalf("pre-revoke unmanaged ghost = %d/%d, want 5/5", up, down)
	}

	// Explicit post-switch revocation for inbound A only.
	result, err := server.RevokeInvalidInboundAuth("vless-a")
	if err != nil || !result.Supported {
		t.Fatalf("RevokeInvalidInboundAuth = %+v, %v", result, err)
	}
	if result.Carriers != 1 || result.Sessions != 2 {
		t.Fatalf("RevokeInvalidInboundAuth = %+v, want old A carrier 1 and sessions 2", result)
	}
	// Old A carriers/sessions are cut, cannot open new streams, and old
	// credential still cannot create new connections.
	expectConnBroken(t, oldSMuxConn, "old A smux stream")
	expectConnBroken(t, oldTCPConn, "old A TCP stream")
	if err := trySocksEchoHandshake(oldSMuxPort, echoAddr); err == nil {
		t.Fatal("old smux carrier opened a new stream after revocation")
	}
	if err := trySocksEchoHandshake(oldTCPPort, echoAddr); err == nil {
		t.Fatal("old TCP client opened a new connection after revocation")
	}
	if err := trySocksEchoHandshake(freshOldPort, echoAddr); err == nil {
		t.Fatal("old credential opened a new carrier after revocation")
	}
	waitInboundSessionCount(t, server, "vless-a", "alice", 42, 0)
	if page := tracker.ClientSessions(42, 0, 10); page.Total != 1 {
		t.Fatalf("ID42 sessions after revoke = %+v, want B only", page)
	}

	// Same-ID new credential on A, other inbound B, same-name new ID on C,
	// unrelated bob and unmanaged paths all stay usable with new streams.
	echoPayload(t, newSMuxConn, "after")
	echoPayload(t, newTCPConn, "after")
	echoPayload(t, bConn, "after")
	echoPayload(t, cConn, "after")
	echoPayload(t, bobConn, "after")
	echoPayload(t, ghostConn, "after")
	newSMux2 := openSocksEcho(t, newSMuxPort, echoAddr)
	echoPayload(t, newSMux2, "after")
	newTCP2 := openSocksEcho(t, newTCPPort, echoAddr)
	echoPayload(t, newTCP2, "after")
	bConn2 := openSocksEcho(t, bPort, echoAddr)
	echoPayload(t, bConn2, "after")
	cConn2 := openSocksEcho(t, cPort, echoAddr)
	echoPayload(t, cConn2, "after")
	bobConn2 := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobConn2, "after")
	ghostConn2 := openSocksEcho(t, ghostPort, echoAddr)
	echoPayload(t, ghostConn2, "after")
	postRevoke := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(postRevoke, 99); up != 30 || down != 30 {
		t.Fatalf("post-revoke ID99 = %d/%d, want 30/30 (new A tcp+smux old+new streams + C old+new)", up, down)
	}
	if up, down := sumClient(postRevoke, 42); up != 10 || down != 10 {
		t.Fatalf("post-revoke ID42 = %d/%d, want 10/10 (B old+new streams)", up, down)
	}
	if up, down := sumClient(postRevoke, 77); up != 10 || down != 10 {
		t.Fatalf("post-revoke ID77 = %d/%d, want 10/10 (bob old+new streams)", up, down)
	}
	if up, down := sumUnmanaged(postRevoke, "ghost"); up != 10 || down != 10 {
		t.Fatalf("post-revoke unmanaged ghost = %d/%d, want 10/10", up, down)
	}

	// Repeated revocation is a strict no-op and does not kick current carriers.
	repeat, err := server.RevokeInvalidInboundAuth("vless-a")
	if err != nil || !repeat.Supported || repeat.Carriers != 0 || repeat.Sessions != 0 {
		t.Fatalf("repeat RevokeInvalidInboundAuth = %+v, %v", repeat, err)
	}
	echoPayload(t, newSMux2, "again")
	echoPayload(t, bConn2, "again")
	again := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(again, 99); up != 5 || down != 5 {
		t.Fatalf("repeat revoke affected ID99: %d/%d", up, down)
	}
	if up, down := sumClient(again, 42); up != 5 || down != 5 {
		t.Fatalf("repeat revoke affected ID42: %d/%d", up, down)
	}
}

func sumUnmanaged(batch TrafficBatch, name string) (int64, int64) {
	var up, down int64
	for _, entry := range batch.Unmanaged {
		if entry.Tag == name {
			up += entry.Up
			down += entry.Down
		}
	}
	return up, down
}

func TestAuthGenerationRealVlessSameIDCredentialRotationKeepsNewCredential(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidNew = "11111111-2222-4333-8444-555555555555"
		uuidB   = "44444444-5555-4666-8777-888888888888"
	)
	portA := freeTCPPort(t)
	portB := freeTCPPort(t)
	configAOld := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{{Name: "alice", UUID: uuidOld}}, true)
	configANew := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{{Name: "alice", UUID: uuidNew}}, true)
	configB := authGenInboundJSON(portB, "vless-b", []authGenUserSpec{{Name: "alice", UUID: uuidB}}, true)

	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"alice": 42})
	// The fixture stands in for managed clients and carries no provenance.
	if err := server.StartWithInboundOrigins([]byte(authGenServerConfig(configAOld, configB)), nil, nil); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()

	oldSMuxPort := startVlessMultiplexClient(t, portA, uuidOld)
	oldSMuxConn := openSocksEcho(t, oldSMuxPort, echoAddr)
	echoPayload(t, oldSMuxConn, "HELLO")
	oldTCPPort := startVlessIdentityClient(t, portA, uuidOld)
	oldTCPConn := openSocksEcho(t, oldTCPPort, echoAddr)
	echoPayload(t, oldTCPConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-a", "alice", 42, 2)

	bPort := startVlessMultiplexClient(t, portB, uuidB)
	bConn := openSocksEcho(t, bPort, echoAddr)
	echoPayload(t, bConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-b", "alice", 42, 1)

	// Rotate only the credential for the SAME stable ID 42 and same display name.
	if handled, err := server.UpdateInboundUsers([]byte(configANew)); err != nil || !handled {
		t.Fatalf("rotate same-ID credential: handled=%v err=%v", handled, err)
	}
	newSMuxPort := startVlessMultiplexClient(t, portA, uuidNew)
	newSMuxConn := openSocksEcho(t, newSMuxPort, echoAddr)
	echoPayload(t, newSMuxConn, "HELLO")
	newTCPPort := startVlessIdentityClient(t, portA, uuidNew)
	newTCPConn := openSocksEcho(t, newTCPPort, echoAddr)
	echoPayload(t, newTCPConn, "HELLO")
	waitInboundSessionCount(t, server, "vless-a", "alice", 42, 4)

	// Old and new credentials for the same ID are both live before revocation.
	echoPayload(t, oldSMuxConn, "HELLO")
	echoPayload(t, oldTCPConn, "HELLO")
	echoPayload(t, newSMuxConn, "HELLO")
	echoPayload(t, newTCPConn, "HELLO")
	freshOldPort := startVlessMultiplexClient(t, portA, uuidOld)
	if err := trySocksEchoHandshake(freshOldPort, echoAddr); err == nil {
		t.Fatal("old credential established a new carrier after same-ID rotation")
	}
	mustReadAndAckBatch(t, tracker)
	for _, conn := range []net.Conn{oldSMuxConn, oldTCPConn, newSMuxConn, newTCPConn, bConn} {
		echoPayload(t, conn, "00001")
	}
	batch := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 25 || down != 25 {
		t.Fatalf("pre-revoke same-ID traffic = %d/%d, want 25/25 (old A 2 + new A 2 + B)", up, down)
	}

	result, err := server.RevokeInvalidInboundAuth("vless-a")
	if err != nil || !result.Supported || result.Carriers != 1 || result.Sessions != 2 {
		t.Fatalf("RevokeInvalidInboundAuth = %+v, %v", result, err)
	}
	expectConnBroken(t, oldSMuxConn, "old same-ID smux")
	expectConnBroken(t, oldTCPConn, "old same-ID TCP")
	if err := trySocksEchoHandshake(oldSMuxPort, echoAddr); err == nil {
		t.Fatal("old smux carrier opened a new stream after same-ID rotation revoke")
	}
	waitInboundSessionCount(t, server, "vless-a", "alice", 42, 2) // new smux+tcp only; B unaffected

	// New same-ID credential and another inbound on the same ID stay usable.
	echoPayload(t, newSMuxConn, "after")
	echoPayload(t, newTCPConn, "after")
	echoPayload(t, bConn, "after")
	newSMux2 := openSocksEcho(t, newSMuxPort, echoAddr)
	echoPayload(t, newSMux2, "after")
	newTCP2 := openSocksEcho(t, newTCPPort, echoAddr)
	echoPayload(t, newTCP2, "after")
	bConn2 := openSocksEcho(t, bPort, echoAddr)
	echoPayload(t, bConn2, "after")
	post := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(post, 42); up != 30 || down != 30 {
		t.Fatalf("post-revoke same-ID traffic = %d/%d, want 30/30", up, down)
	}
	repeat, err := server.RevokeInvalidInboundAuth("vless-a")
	if err != nil || !repeat.Supported || repeat.Carriers != 0 || repeat.Sessions != 0 {
		t.Fatalf("repeat same-ID revoke = %+v, %v", repeat, err)
	}
	echoPayload(t, newSMux2, "again")
	echoPayload(t, bConn2, "again")
	again := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(again, 42); up != 10 || down != 10 {
		t.Fatalf("repeat same-ID revoke affected traffic: %d/%d", up, down)
	}
}

func TestAuthGenerationFailedUpdateDoesNotPublishOrRotate(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
	port := freeTCPPort(t)
	config := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "alice", UUID: uuid}}, true)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"alice": 42})
	// The fixture stands in for managed clients and carries no provenance.
	if err := server.StartWithInboundOrigins([]byte(authGenServerConfig(config)), nil, nil); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()
	clientPort := startVlessMultiplexClient(t, port, uuid)
	conn := openSocksEcho(t, clientPort, echoAddr)
	echoPayload(t, conn, "HELLO")
	waitInboundSessionCount(t, server, "vless-a", "alice", 42, 1)
	mustReadAndAckBatch(t, tracker)

	// Malformed update fails before publication; existing auth table and carrier
	// generation remain current and must not be rolled or revoked.
	if handled, err := server.UpdateInboundUsers([]byte(`{"type":"vless","tag":"vless-a","users":[`)); err == nil || handled {
		t.Fatalf("malformed update = handled %v err %v", handled, err)
	}
	result, err := server.RevokeInvalidInboundAuth("vless-a")
	if err != nil || !result.Supported || result.Carriers != 0 || result.Sessions != 0 {
		t.Fatalf("revoke after failed update = %+v, %v", result, err)
	}
	echoPayload(t, conn, "still")
	newConn := openSocksEcho(t, clientPort, echoAddr)
	echoPayload(t, newConn, "works")
	batch := mustReadAndAckBatch(t, tracker)
	if up, down := sumClient(batch, 42); up != 10 || down != 10 {
		t.Fatalf("failed update traffic = %d/%d, want 10/10", up, down)
	}
	// Unsupported/missing tag is reported as supported=false without kicking.
	missing, err := server.RevokeInvalidInboundAuth("no-such-inbound")
	if err != nil || missing.Supported || missing.Carriers != 0 || missing.Sessions != 0 {
		t.Fatalf("missing inbound revoke = %+v, %v", missing, err)
	}
	stopped := NewCore()
	if _, err := stopped.RevokeInvalidInboundAuth("vless-a"); err == nil {
		t.Fatal("stopped core did not report error")
	}
}
