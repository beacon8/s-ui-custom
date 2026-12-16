package core

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	vmess "github.com/sagernet/sing-vmess"
	singvless "github.com/sagernet/sing-vmess/vless"
	M "github.com/sagernet/sing/common/metadata"
)

func TestInboundRebuildHandoverFailurePreservesBobAndClosesObsoleteGenerations(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceNew = "11111111-2222-4333-8444-555555555555"
		uuidBobOld   = "33333333-4444-4555-8666-777777777777"
		uuidBobNew   = "44444444-5555-4666-8777-888888888888"
		uuidAliceB   = "55555555-6666-4777-8888-999999999999"
	)
	portA := freeTCPPort(t)
	portB := freeTCPPort(t)
	configAOld := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{
		{Name: "rb-alice", UUID: uuidAliceOld},
		{Name: "rb-bob", UUID: uuidBobOld},
	}, true)
	configATarget := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{
		{Name: "rb-alice", UUID: uuidAliceNew},
		{Name: "rb-bob", UUID: uuidBobOld},
	}, true)
	configABobRotated := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{
		{Name: "rb-alice", UUID: uuidAliceNew},
		{Name: "rb-bob", UUID: uuidBobNew},
	}, true)
	configB := authGenInboundJSON(portB, "vless-b", []authGenUserSpec{{Name: "rb-alice", UUID: uuidAliceB}}, true)

	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"rb-alice": 142, "rb-bob": 177})
	// The fixture stands in for managed clients and carries no provenance.
	if err := server.StartWithInboundOrigins([]byte(authGenServerConfig(configAOld, configB)), nil, nil); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	tracker := server.GetInstance().SessionTracker()

	// Existing old-alice mux carrier + TCP stream, bob mux carrier + TCP stream,
	// and another still-authorized inbound B with the same stable ID as alice.
	oldAliceMuxPort := startVlessMultiplexClient(t, portA, uuidAliceOld)
	oldAliceMuxConn := openSocksEcho(t, oldAliceMuxPort, echoAddr)
	echoPayload(t, oldAliceMuxConn, "INIT")
	oldAliceTCPPort := startVlessIdentityClient(t, portA, uuidAliceOld)
	oldAliceTCPConn := openSocksEcho(t, oldAliceTCPPort, echoAddr)
	echoPayload(t, oldAliceTCPConn, "INIT")
	bobMuxPort := startVlessMultiplexClient(t, portA, uuidBobOld)
	bobMuxConn := openSocksEcho(t, bobMuxPort, echoAddr)
	echoPayload(t, bobMuxConn, "INIT")
	bobTCPPort := startVlessIdentityClient(t, portA, uuidBobOld)
	bobTCPConn := openSocksEcho(t, bobTCPPort, echoAddr)
	echoPayload(t, bobTCPConn, "INIT")
	otherBPort := startVlessMultiplexClient(t, portB, uuidAliceB)
	otherBConn := openSocksEcho(t, otherBPort, echoAddr)
	echoPayload(t, otherBConn, "INIT")
	waitInboundSessionCount(t, server, "vless-a", "rb-alice", 142, 2)
	waitInboundSessionCount(t, server, "vless-a", "rb-bob", 177, 2)
	waitInboundSessionCount(t, server, "vless-b", "rb-alice", 142, 1)
	mustReadAndAckBatch(t, tracker)

	assertBatch := func(stage string, want142Up, want142Down, want177Up, want177Down int64) {
		t.Helper()
		batch := mustReadAndAckBatch(t, tracker)
		if up, down := sumClient(batch, 142); up != want142Up || down != want142Down {
			t.Fatalf("%s ID142 = %d/%d, want %d/%d", stage, up, down, want142Up, want142Down)
		}
		if up, down := sumClient(batch, 177); up != want177Up || down != want177Down {
			t.Fatalf("%s ID177 = %d/%d, want %d/%d", stage, up, down, want177Up, want177Down)
		}
	}

	// Pre-rebuild traffic baseline.
	for _, conn := range []net.Conn{oldAliceMuxConn, oldAliceTCPConn, bobMuxConn, bobTCPConn, otherBConn} {
		echoPayload(t, conn, "P100")
	}
	assertBatch("pre-rebuild", 12, 12, 8, 8)

	// Prepare handover while old inbound is still locatable. Only old-alice is
	// retired; bob's token/carrier/session and inbound B stay untouched.
	prep, err := server.PrepareInboundRebuild([]byte(configATarget))
	if err != nil || !prep.Supported {
		t.Fatalf("PrepareInboundRebuild = %+v, %v", prep, err)
	}
	if prep.Carriers != 1 || prep.Sessions != 2 {
		t.Fatalf("PrepareInboundRebuild = %+v, want old alice carrier 1 and sessions 2", prep)
	}
	// Old listener is still present but must not accept target-only new creds.
	newCredOldListener := startVlessMultiplexClient(t, portA, uuidAliceNew)
	if err := trySocksEchoHandshake(newCredOldListener, echoAddr); err == nil {
		t.Fatal("old listener accepted target-only new credential before rebuild")
	}
	oldAliceMuxConn2 := oldAliceMuxConn
	oldAliceTCPConn2 := oldAliceTCPConn
	expectConnBroken(t, oldAliceMuxConn2, "old alice mux before rebuild")
	expectConnBroken(t, oldAliceTCPConn2, "old alice TCP before rebuild")
	if err := trySocksEchoHandshake(oldAliceMuxPort, echoAddr); err == nil {
		t.Fatal("old alice carrier opened new stream after prepare")
	}
	if err := trySocksEchoHandshake(oldAliceTCPPort, echoAddr); err == nil {
		t.Fatal("old alice credential reconnected after prepare")
	}
	// Bob carrier and TCP session remain usable through prepare; B unaffected.
	bobMux2 := openSocksEcho(t, bobMuxPort, echoAddr)
	echoPayload(t, bobMuxConn, "P200")
	echoPayload(t, bobMux2, "P200")
	echoPayload(t, bobTCPConn, "P200")
	echoPayload(t, otherBConn, "P200")
	assertBatch("after-prepare", 4, 4, 12, 12)
	repeatPrep, err := server.PrepareInboundRebuild([]byte(configATarget))
	if err != nil || !repeatPrep.Supported || repeatPrep.Carriers != 0 || repeatPrep.Sessions != 0 {
		t.Fatalf("repeat PrepareInboundRebuild = %+v, %v", repeatPrep, err)
	}

	// Rebuild failure: remove old object, fail new listener bind while temporarily
	// blocking the port. Old alice must stay dead, bob's old carrier/TCP remain.
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatalf("remove old inbound: %v", err)
	}
	blocker, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", portA))
	if err != nil {
		t.Fatalf("block port: %v", err)
	}
	if err := server.AddInbound([]byte(configATarget)); err == nil {
		blocker.Close()
		t.Fatal("AddInbound succeeded while target port was blocked")
	}
	blocker.Close()
	expectConnBroken(t, oldAliceMuxConn2, "old alice mux during failed rebuild")
	expectConnBroken(t, oldAliceTCPConn2, "old alice TCP during failed rebuild")
	if err := trySocksEchoHandshake(oldAliceMuxPort, echoAddr); err == nil {
		t.Fatal("old alice carrier opened stream while rebuild listener down")
	}
	bobMux3 := openSocksEcho(t, bobMuxPort, echoAddr)
	echoPayload(t, bobMuxConn, "P300")
	echoPayload(t, bobMux2, "P300")
	echoPayload(t, bobMux3, "P300")
	echoPayload(t, bobTCPConn, "P300")
	echoPayload(t, otherBConn, "P300")
	assertBatch("rebuild-failed", 4, 4, 16, 16)
	waitInboundSessionCount(t, server, "vless-a", "rb-alice", 142, 0)

	// Retry: replan same target is a no-op, RemoveInbound is already gone, then
	// AddInbound succeeds and adopts the planned table + shared carrier registry.
	retryPrep, err := server.PrepareInboundRebuild([]byte(configATarget))
	if err != nil || !retryPrep.Supported || retryPrep.Carriers != 0 || retryPrep.Sessions != 0 {
		t.Fatalf("retry PrepareInboundRebuild = %+v, %v", retryPrep, err)
	}
	if err := server.RemoveInbound("vless-a"); err != nil && !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("retry remove: %v", err)
	}
	if err := server.AddInbound([]byte(configATarget)); err != nil {
		t.Fatalf("retry AddInbound: %v", err)
	}
	newAliceMuxPort := startVlessMultiplexClient(t, portA, uuidAliceNew)
	newAliceMuxConn := openSocksEcho(t, newAliceMuxPort, echoAddr)
	echoPayload(t, newAliceMuxConn, "P400")
	newAliceTCPPort := startVlessIdentityClient(t, portA, uuidAliceNew)
	newAliceTCPConn := openSocksEcho(t, newAliceTCPPort, echoAddr)
	echoPayload(t, newAliceTCPConn, "P400")
	bobNewMuxPort := startVlessMultiplexClient(t, portA, uuidBobOld)
	bobNewMuxConn := openSocksEcho(t, bobNewMuxPort, echoAddr)
	echoPayload(t, bobNewMuxConn, "P400")
	for _, conn := range []net.Conn{bobMuxConn, bobMux2, bobMux3, bobTCPConn, otherBConn} {
		echoPayload(t, conn, "P400")
	}
	assertBatch("rebuild-success", 12, 12, 20, 20)
	// Old alice remains dead; old credential cannot reconnect; bob existing
	// carrier/streams and new listener connections all work; B unaffected.
	expectConnBroken(t, oldAliceMuxConn2, "old alice mux after rebuild retry")
	expectConnBroken(t, oldAliceTCPConn2, "old alice TCP after rebuild retry")
	freshOldAlice := startVlessMultiplexClient(t, portA, uuidAliceOld)
	if err := trySocksEchoHandshake(freshOldAlice, echoAddr); err == nil {
		t.Fatal("old alice credential authenticated after rebuild retry")
	}
	bobMux4 := openSocksEcho(t, bobMuxPort, echoAddr)
	echoPayload(t, bobMux4, "CHK1")
	echoPayload(t, newAliceMuxConn, "CHK1")
	echoPayload(t, otherBConn, "CHK1")
	assertBatch("post-rebuild-check", 8, 8, 4, 4)

	// Next rotation of bob on the rebuilt instance must also close all leftover
	// bob carriers/sessions, including the old shared-registry carrier.
	if handled, err := server.UpdateInboundUsers([]byte(configABobRotated)); err != nil || !handled {
		t.Fatalf("rotate bob update = %v,%v", handled, err)
	}
	revoked, err := server.RevokeInvalidInboundAuth("vless-a")
	if err != nil || !revoked.Supported || revoked.Carriers != 2 || revoked.Sessions < 4 {
		t.Fatalf("bob rotation revoke = %+v, %v", revoked, err)
	}
	for name, conn := range map[string]net.Conn{
		"bobMuxConn":    bobMuxConn,
		"bobMux2":       bobMux2,
		"bobMux3":       bobMux3,
		"bobMux4":       bobMux4,
		"bobTCPConn":    bobTCPConn,
		"bobNewMuxConn": bobNewMuxConn,
	} {
		expectConnBroken(t, conn, name)
	}
	if err := trySocksEchoHandshake(bobMuxPort, echoAddr); err == nil {
		t.Fatal("old bob carrier opened new stream after rotation")
	}
	freshOldBob := startVlessMultiplexClient(t, portA, uuidBobOld)
	if err := trySocksEchoHandshake(freshOldBob, echoAddr); err == nil {
		t.Fatal("old bob credential authenticated after rotation")
	}
	// New bob credential and current alice/B stay alive.
	newBobMuxPort := startVlessMultiplexClient(t, portA, uuidBobNew)
	newBobMuxConn := openSocksEcho(t, newBobMuxPort, echoAddr)
	newBobTCPPort := startVlessIdentityClient(t, portA, uuidBobNew)
	newBobTCPConn := openSocksEcho(t, newBobTCPPort, echoAddr)
	newAliceMux2 := openSocksEcho(t, newAliceMuxPort, echoAddr)
	otherB2 := openSocksEcho(t, otherBPort, echoAddr)
	for _, conn := range []net.Conn{newBobMuxConn, newBobTCPConn, newAliceMuxConn, newAliceMux2, otherBConn, otherB2} {
		echoPayload(t, conn, "P500")
	}
	assertBatch("after-bob-rotation", 16, 16, 8, 8)
	repeatRevoke, err := server.RevokeInvalidInboundAuth("vless-a")
	if err != nil || !repeatRevoke.Supported || repeatRevoke.Carriers != 0 || repeatRevoke.Sessions != 0 {
		t.Fatalf("repeat revoke = %+v, %v", repeatRevoke, err)
	}
	echoPayload(t, newBobMuxConn, "P600")
	echoPayload(t, newAliceMuxConn, "P600")
	echoPayload(t, otherBConn, "P600")
	assertBatch("repeat-revoke-noop", 8, 8, 4, 4)
}

func TestRetireInboundAuthGenerationsExplicitRestartDisableAndSameTagRecreate(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceNew = "11111111-2222-4333-8444-555555555555"
		uuidBobOld   = "33333333-4444-4555-8666-777777777777"
		uuidBobNew   = "44444444-5555-4666-8777-888888888888"
		uuidAliceB   = "55555555-6666-4777-8888-999999999999"
	)
	portA := freeTCPPort(t)
	portB := freeTCPPort(t)
	portMixed := freeTCPPort(t)
	configAOld := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{
		{Name: "ra-alice", UUID: uuidAliceOld},
		{Name: "ra-bob", UUID: uuidBobOld},
	}, true)
	configANew := authGenInboundJSON(portA, "vless-a", []authGenUserSpec{
		{Name: "ra-alice", UUID: uuidAliceNew},
		{Name: "ra-bob", UUID: uuidBobNew},
	}, true)
	configB := authGenInboundJSON(portB, "vless-b", []authGenUserSpec{{Name: "ra-alice", UUID: uuidAliceB}}, true)
	mixedConfig := fmt.Sprintf(`{"type":"mixed","tag":"mixed-in","listen":"127.0.0.1","listen_port":%d}`, portMixed)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"ra-alice": 242, "ra-bob": 277})
	// The fixture stands in for managed clients and carries no provenance.
	if err := server.StartWithInboundOrigins([]byte(authGenServerConfig(configAOld, configB, mixedConfig)), nil, nil); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	// Unsupported protocol and mismatched target are reported as Supported=false
	// without retiring anything.
	if res, err := server.RetireInboundAuthGenerations("mixed-in"); err != nil || res.Supported {
		t.Fatalf("retire unsupported = %+v, %v", res, err)
	}
	if res, err := server.RetireInboundAuthGenerations("no-such"); err != nil || res.Supported {
		t.Fatalf("retire missing = %+v, %v", res, err)
	}
	vmessConfig := fmt.Sprintf(`{"type":"vmess","tag":"vless-a","listen":"127.0.0.1","listen_port":%d,"users":[{"name":"ra-alice","uuid":%q}]}`, portA, uuidAliceNew)
	if res, err := server.PrepareInboundRebuild([]byte(vmessConfig)); err != nil || res.Supported {
		t.Fatalf("prepare non-VLESS target = %+v, %v", res, err)
	}

	alicePort := startVlessMultiplexClient(t, portA, uuidAliceOld)
	aliceConn := openSocksEcho(t, alicePort, echoAddr)
	echoPayload(t, aliceConn, "INIT")
	bobPort := startVlessMultiplexClient(t, portA, uuidBobOld)
	bobConn := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobConn, "INIT")
	bPort := startVlessMultiplexClient(t, portB, uuidAliceB)
	bConn := openSocksEcho(t, bPort, echoAddr)
	echoPayload(t, bConn, "INIT")
	waitInboundSessionCount(t, server, "vless-a", "ra-alice", 242, 1)
	waitInboundSessionCount(t, server, "vless-a", "ra-bob", 277, 1)
	waitInboundSessionCount(t, server, "vless-b", "ra-alice", 242, 1)
	mustReadAndAckBatch(t, server.GetInstance().SessionTracker())

	// Explicit restart/disable/delete retirement closes every old generation on
	// A (alice and bob), while inbound B with the same stable ID is untouched.
	retired, err := server.RetireInboundAuthGenerations("vless-a")
	if err != nil || !retired.Supported || retired.Carriers < 2 || retired.Sessions < 2 {
		t.Fatalf("RetireInboundAuthGenerations(vless-a) = %+v, %v", retired, err)
	}
	expectConnBroken(t, aliceConn, "explicit-retire alice")
	expectConnBroken(t, bobConn, "explicit-retire bob")
	if err := trySocksEchoHandshake(alicePort, echoAddr); err == nil {
		t.Fatal("explicitly retired alice opened new stream")
	}
	if err := trySocksEchoHandshake(bobPort, echoAddr); err == nil {
		t.Fatal("explicitly retired bob opened new stream")
	}
	// B is fully unaffected.
	echoPayload(t, bConn, "BOK1")
	waitInboundSessionCount(t, server, "vless-a", "ra-alice", 242, 0)
	waitInboundSessionCount(t, server, "vless-a", "ra-bob", 277, 0)
	bBatch := mustReadAndAckBatch(t, server.GetInstance().SessionTracker())
	if up, down := sumClient(bBatch, 242); up != 4 || down != 4 {
		t.Fatalf("B after explicit retire = %d/%d, want 4/4", up, down)
	}
	repeatWhilePresent, err := server.RetireInboundAuthGenerations("vless-a")
	if err != nil || !repeatWhilePresent.Supported || repeatWhilePresent.Carriers != 0 || repeatWhilePresent.Sessions != 0 {
		t.Fatalf("repeat retire while present = %+v, %v", repeatWhilePresent, err)
	}
	if _, err := server.PrepareInboundRebuild([]byte(configANew)); err == nil {
		t.Fatal("PrepareInboundRebuild succeeded on an explicitly retired/sealed inbound")
	}
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatalf("remove retired inbound: %v", err)
	}
	repeatAfterRemove, err := server.RetireInboundAuthGenerations("vless-a")
	if err != nil || repeatAfterRemove.Supported || repeatAfterRemove.Carriers != 0 || repeatAfterRemove.Sessions != 0 {
		t.Fatalf("retire after remove = %+v, %v", repeatAfterRemove, err)
	}
	echoPayload(t, bConn, "BOK2")
	bBatch = mustReadAndAckBatch(t, server.GetInstance().SessionTracker())
	if up, down := sumClient(bBatch, 242); up != 4 || down != 4 {
		t.Fatalf("B after old remove = %d/%d, want 4/4", up, down)
	}

	// Delete + same-tag recreate with fresh credentials; old object callbacks /
	// old credentials cannot affect the new instance, B still unaffected.
	if err := server.AddInbound([]byte(configANew)); err != nil {
		t.Fatalf("re-add same tag: %v", err)
	}
	newAlicePort := startVlessMultiplexClient(t, portA, uuidAliceNew)
	newAliceConn := openSocksEcho(t, newAlicePort, echoAddr)
	newBobPort := startVlessMultiplexClient(t, portA, uuidBobNew)
	newBobConn := openSocksEcho(t, newBobPort, echoAddr)
	echoPayload(t, newAliceConn, "NEW1")
	echoPayload(t, newBobConn, "NEW1")
	echoPayload(t, bConn, "BOK3")
	batch := mustReadAndAckBatch(t, server.GetInstance().SessionTracker())
	if up, down := sumClient(batch, 242); up != 8 || down != 8 {
		t.Fatalf("same-tag recreate ID242 = %d/%d, want 8/8 (new alice + B)", up, down)
	}
	if up, down := sumClient(batch, 277); up != 4 || down != 4 {
		t.Fatalf("same-tag recreate ID277 = %d/%d, want 4/4 (new bob)", up, down)
	}
	if err := trySocksEchoHandshake(alicePort, echoAddr); err == nil {
		t.Fatal("old alice credential authenticated on re-created same-tag instance")
	}
	if err := trySocksEchoHandshake(bobPort, echoAddr); err == nil {
		t.Fatal("old bob credential authenticated on re-created same-tag instance")
	}
	newAliceConn2 := openSocksEcho(t, newAlicePort, echoAddr)
	echoPayload(t, newAliceConn, "NEW2")
	echoPayload(t, newAliceConn2, "NEW2")
	echoPayload(t, bConn, "BOK4")
	batch = mustReadAndAckBatch(t, server.GetInstance().SessionTracker())
	if up, down := sumClient(batch, 242); up != 12 || down != 12 {
		t.Fatalf("recreated instance continued ID242 = %d/%d, want 12/12", up, down)
	}
}

func rawVLESSRequestForTest(t *testing.T, userUUID string, dest *net.TCPAddr) []byte {
	t.Helper()
	parsed, err := uuid.FromString(userUUID)
	if err != nil {
		t.Fatalf("parse uuid %s: %v", userUUID, err)
	}
	var buffer bytes.Buffer
	if err := singvless.WriteRequest(&buffer, singvless.Request{
		UUID:        parsed,
		Command:     vmess.CommandTCP,
		Destination: M.ParseSocksaddr(dest.String()),
	}, nil); err != nil {
		t.Fatalf("write raw VLESS request: %v", err)
	}
	return buffer.Bytes()
}

func TestCoreStopRetiresVlessCarriersAndPendingHandover(t *testing.T) {
	t.Run("active instance", func(t *testing.T) {
		echo := startEchoServer(t)
		echoAddr := echo.Addr().(*net.TCPAddr)
		const (
			uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidBob   = "33333333-4444-4555-8666-777777777777"
		)
		port := freeTCPPort(t)
		config := authGenInboundJSON(port, "vless-stop", []authGenUserSpec{
			{Name: "stop-alice", UUID: uuidAlice},
			{Name: "stop-bob", UUID: uuidBob},
		}, true)
		server := NewCore()
		server.SetClientIdentities(map[string]uint64{"stop-alice": 342, "stop-bob": 377})
		if err := server.Start([]byte(authGenServerConfig(config))); err != nil {
			t.Fatalf("start: %v", err)
		}
		alicePort := startVlessMultiplexClient(t, port, uuidAlice)
		aliceConn := openSocksEcho(t, alicePort, echoAddr)
		echoPayload(t, aliceConn, "STOP")
		bobPort := startVlessMultiplexClient(t, port, uuidBob)
		bobConn := openSocksEcho(t, bobPort, echoAddr)
		echoPayload(t, bobConn, "STOP")
		waitInboundSessionCount(t, server, "vless-stop", "stop-alice", 342, 1)
		waitInboundSessionCount(t, server, "vless-stop", "stop-bob", 377, 1)
		// Raw accepted-connection partial old handshake that may complete after Stop.
		raw := rawVLESSRequestForTest(t, uuidAlice, echoAddr)
		rawConn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Fatalf("dial raw: %v", err)
		}
		defer rawConn.Close()
		if _, err := rawConn.Write(raw[:len(raw)/2]); err != nil {
			t.Fatalf("write partial raw: %v", err)
		}

		if err := server.Stop(); err != nil {
			t.Fatalf("stop: %v", err)
		}
		expectConnBroken(t, aliceConn, "stop alice")
		expectConnBroken(t, bobConn, "stop bob")
		if err := trySocksEchoHandshake(alicePort, echoAddr); err == nil {
			t.Fatal("stopped instance carrier opened new stream")
		}
		_, _ = rawConn.Write(raw[len(raw)/2:])
		_ = rawConn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := rawConn.Read(make([]byte, 1)); err == nil {
			t.Fatal("late old handshake completed across Core.Stop")
		}

		// Fresh Start creates new instance with fresh tokens; old stopped
		// connections/carriers stay dead while new clients work.
		if err := server.Start([]byte(authGenServerConfig(config))); err != nil {
			t.Fatalf("restart after stop: %v", err)
		}
		t.Cleanup(func() { _ = server.Stop() })
		freshPort := startVlessMultiplexClient(t, port, uuidAlice)
		freshConn := openSocksEcho(t, freshPort, echoAddr)
		echoPayload(t, freshConn, "NEWS")
		expectConnBroken(t, aliceConn, "old stop alice after fresh start")
		expectConnBroken(t, bobConn, "old stop bob after fresh start")
	})
	t.Run("pending handover plan", func(t *testing.T) {
		echo := startEchoServer(t)
		echoAddr := echo.Addr().(*net.TCPAddr)
		const (
			uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidAliceNew = "11111111-2222-4333-8444-555555555555"
			uuidBob      = "33333333-4444-4555-8666-777777777777"
		)
		port := freeTCPPort(t)
		configOld := authGenInboundJSON(port, "vless-plan-stop", []authGenUserSpec{
			{Name: "ps-alice", UUID: uuidAliceOld},
			{Name: "ps-bob", UUID: uuidBob},
		}, true)
		configNew := authGenInboundJSON(port, "vless-plan-stop", []authGenUserSpec{
			{Name: "ps-alice", UUID: uuidAliceNew},
			{Name: "ps-bob", UUID: uuidBob},
		}, true)
		server := NewCore()
		server.SetClientIdentities(map[string]uint64{"ps-alice": 442, "ps-bob": 477})
		if err := server.Start([]byte(authGenServerConfig(configOld))); err != nil {
			t.Fatalf("start: %v", err)
		}
		bobPort := startVlessMultiplexClient(t, port, uuidBob)
		bobConn := openSocksEcho(t, bobPort, echoAddr)
		echoPayload(t, bobConn, "PLAN")
		waitInboundSessionCount(t, server, "vless-plan-stop", "ps-bob", 477, 1)
		if prep, err := server.PrepareInboundRebuild([]byte(configNew)); err != nil || !prep.Supported {
			t.Fatalf("prepare = %+v, %v", prep, err)
		}
		if err := server.RemoveInbound("vless-plan-stop"); err != nil {
			t.Fatalf("remove old: %v", err)
		}
		// Bob's old carrier still works while rebuild is pending/failed.
		echoPayload(t, bobConn, "PEND")
		if err := server.Stop(); err != nil {
			t.Fatalf("stop with pending plan: %v", err)
		}
		expectConnBroken(t, bobConn, "pending-plan bob after stop")
		if err := trySocksEchoHandshake(bobPort, echoAddr); err == nil {
			t.Fatal("pending-plan bob carrier opened stream after stop")
		}
	})
}
