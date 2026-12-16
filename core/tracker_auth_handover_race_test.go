package core

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/option"
)

func recvWithTimeout[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(3 * time.Second):
		t.Fatalf("timeout waiting for %s", what)
		var zero T
		return zero
	}
}

func TestPrepareSealsOldInboundAgainstLateUpdate(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceNew = "11111111-2222-4333-8444-555555555555"
		uuidBob      = "33333333-4444-4555-8666-777777777777"
	)
	port := freeTCPPort(t)
	configOld := authGenInboundJSON(port, "vless-a", []authGenUserSpec{
		{Name: "seal-alice", UUID: uuidAliceOld},
		{Name: "seal-bob", UUID: uuidBob},
	}, true)
	configTarget := authGenInboundJSON(port, "vless-a", []authGenUserSpec{
		{Name: "seal-alice", UUID: uuidAliceNew},
		{Name: "seal-bob", UUID: uuidBob},
	}, true)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"seal-alice": 42, "seal-bob": 77})
	// The fixture stands in for managed clients and carries no provenance.
	if err := server.StartWithInboundOrigins([]byte(authGenServerConfig(configOld)), nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	alicePort := startVlessMultiplexClient(t, port, uuidAliceOld)
	aliceConn := openSocksEcho(t, alicePort, echoAddr)
	echoPayload(t, aliceConn, "INIT")
	bobPort := startVlessMultiplexClient(t, port, uuidBob)
	bobConn := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobConn, "INIT")
	waitInboundSessionCount(t, server, "vless-a", "seal-alice", 42, 1)
	waitInboundSessionCount(t, server, "vless-a", "seal-bob", 77, 1)
	mustReadAndAckBatch(t, server.GetInstance().SessionTracker())

	// A failed (malformed) prepare must not seal or pollute pending state.
	if _, err := server.PrepareInboundRebuild([]byte(`{"type":"vless","tag":"vless-a","users":[`)); err == nil {
		t.Fatal("malformed PrepareInboundRebuild succeeded")
	}
	// Capture the old inbound pointer before prepare, as an in-flight update can.
	oldInbound, found := server.GetInstance().Inbound().Get("vless-a")
	if !found {
		t.Fatal("old inbound not found")
	}
	if prep, err := server.PrepareInboundRebuild([]byte(configTarget)); err != nil || !prep.Supported {
		t.Fatalf("prepare = %+v, %v", prep, err)
	}
	expectConnBroken(t, aliceConn, "old alice after prepare")
	if err := trySocksEchoHandshake(alicePort, echoAddr); err == nil {
		t.Fatal("old alice reconnected after prepare")
	}

	// A late update via Core (old pointer still in manager) or through the old
	// Inbound pointer must not republish credentials on the sealed old object.
	if handled, err := server.UpdateInboundUsers([]byte(configTarget)); err == nil {
		t.Fatalf("late UpdateInboundUsers after prepare = handled %v err nil, want sealed error", handled)
	}
	if vlessOld, ok := oldInbound.(interface {
		UpdateUsers([]option.VLESSUser) error
	}); !ok {
		t.Fatalf("old inbound type %T does not expose UpdateUsers", oldInbound)
	} else if err := vlessOld.UpdateUsers([]option.VLESSUser{
		{Name: "seal-alice", UUID: uuidAliceNew},
		{Name: "seal-bob", UUID: uuidBob},
	}); err == nil {
		t.Fatal("old sealed Inbound.UpdateUsers succeeded through retained old pointer")
	}
	// Target-only credential must still be rejected by the old listener.
	targetClient := startVlessMultiplexClient(t, port, uuidAliceNew)
	if err := trySocksEchoHandshake(targetClient, echoAddr); err == nil {
		t.Fatal("old sealed listener accepted target credential after late update")
	}
	// Bob unchanged carrier/stream survives prepare and the rejected late update.
	echoPayload(t, bobConn, "BOB1")
	bobMux2 := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobConn, "BOB2")
	echoPayload(t, bobMux2, "BOB2")
	ack := mustReadAndAckBatch(t, server.GetInstance().SessionTracker())
	if up, down := sumClient(ack, 77); up != 12 || down != 12 {
		t.Fatalf("bob traffic after sealed late update = %d/%d, want 12/12", up, down)
	}
	// Failed late update did not pollute pending plan: same-target replan is a
	// no-op, then remove/add still recover with target alice and bob handover.
	replan, err := server.PrepareInboundRebuild([]byte(configTarget))
	if err != nil || !replan.Supported || replan.Carriers != 0 || replan.Sessions != 0 {
		t.Fatalf("replan after rejected late update = %+v, %v", replan, err)
	}
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatal(err)
	}
	if err := server.AddInbound([]byte(configTarget)); err != nil {
		t.Fatalf("add after rejected late update: %v", err)
	}
	newAlicePort := startVlessMultiplexClient(t, port, uuidAliceNew)
	newAliceConn := openSocksEcho(t, newAlicePort, echoAddr)
	echoPayload(t, newAliceConn, "NEW1")
	echoPayload(t, bobConn, "BOB3")
	batch := mustReadAndAckBatch(t, server.GetInstance().SessionTracker())
	if up, down := sumClient(batch, 42); up != 4 || down != 4 {
		t.Fatalf("new alice after recovery = %d/%d", up, down)
	}
	if up, down := sumClient(batch, 77); up != 4 || down != 4 {
		t.Fatalf("old bob after recovery = %d/%d", up, down)
	}
}

func TestAddHandoverBusyRejectsInterleavedPrepareAndRetire(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceT1  = "11111111-2222-4333-8444-555555555555"
		uuidAliceT2  = "22222222-3333-4444-8555-666666666666"
		uuidBob      = "33333333-4444-4555-8666-777777777777"
	)
	port := freeTCPPort(t)
	configOld := authGenInboundJSON(port, "vless-a", []authGenUserSpec{
		{Name: "busy-alice", UUID: uuidAliceOld},
		{Name: "busy-bob", UUID: uuidBob},
	}, true)
	configT1 := authGenInboundJSON(port, "vless-a", []authGenUserSpec{
		{Name: "busy-alice", UUID: uuidAliceT1},
		{Name: "busy-bob", UUID: uuidBob},
	}, true)
	configT2 := authGenInboundJSON(port, "vless-a", []authGenUserSpec{
		{Name: "busy-alice", UUID: uuidAliceT2},
		{Name: "busy-bob", UUID: uuidBob},
	}, true)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"busy-alice": 142, "busy-bob": 177})
	if err := server.Start([]byte(authGenServerConfig(configOld))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	oldAlicePort := startVlessMultiplexClient(t, port, uuidAliceOld)
	oldAliceConn := openSocksEcho(t, oldAlicePort, echoAddr)
	echoPayload(t, oldAliceConn, "INIT")
	waitInboundSessionCount(t, server, "vless-a", "busy-alice", 142, 1)
	if prep, err := server.PrepareInboundRebuild([]byte(configT1)); err != nil || !prep.Supported {
		t.Fatalf("prepare T1 = %+v, %v", prep, err)
	}
	expectConnBroken(t, oldAliceConn, "old alice before T1 add")
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatal(err)
	}

	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	oldHook := coreInboundHandoverAfterCreateHook
	var reachedOnce sync.Once
	coreInboundHandoverAfterCreateHook = func(tag string) {
		if tag == "vless-a" {
			reachedOnce.Do(func() { close(reached) })
			<-release
		}
	}
	t.Cleanup(func() {
		releaseFn()
		coreInboundHandoverAfterCreateHook = oldHook
	})

	addDone := make(chan error, 1)
	go func() { addDone <- server.AddInbound([]byte(configT1)) }()
	<-reached

	// While Add has adopted the plan but not completed, Prepare/Retire must fail
	// fast with explicit busy errors and leave ownership with the Add operation.
	prepDone := make(chan error, 1)
	go func() {
		_, err := server.PrepareInboundRebuild([]byte(configT2))
		prepDone <- err
	}()
	prepErr := recvWithTimeout(t, prepDone, "interleaved PrepareInboundRebuild")
	if prepErr == nil {
		t.Fatal("PrepareInboundRebuild succeeded while AddInbound handover was in flight")
	}
	if prep, err := server.PrepareInboundRebuild([]byte(configT1)); err == nil {
		t.Fatalf("second Prepare during Add = %+v err nil, want busy error", prep)
	}
	retireDone := make(chan error, 1)
	go func() {
		_, err := server.RetireInboundAuthGenerations("vless-a")
		retireDone <- err
	}()
	retireErr := recvWithTimeout(t, retireDone, "interleaved RetireInboundAuthGenerations")
	if retireErr == nil {
		t.Fatal("RetireInboundAuthGenerations succeeded while AddInbound handover was in flight")
	}
	releaseFn()
	if err := recvWithTimeout(t, addDone, "AddInbound T1 completion"); err != nil {
		t.Fatalf("AddInbound T1 after busy rejections: %v", err)
	}
	// Old Add completed with T1; later Prepare T2 must work against T1 and not
	// have been silently lost or overwritten during the interleaving.
	t1Port := startVlessMultiplexClient(t, port, uuidAliceT1)
	t1Conn := openSocksEcho(t, t1Port, echoAddr)
	echoPayload(t, t1Conn, "T1OK")
	t2Prep, err := server.PrepareInboundRebuild([]byte(configT2))
	if err != nil || !t2Prep.Supported || t2Prep.Carriers != 1 || t2Prep.Sessions != 1 {
		t.Fatalf("retry Prepare T2 = %+v, %v", t2Prep, err)
	}
	expectConnBroken(t, t1Conn, "T1 alice after T2 prepare")
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatal(err)
	}
	if err := server.AddInbound([]byte(configT2)); err != nil {
		t.Fatalf("AddInbound T2 retry: %v", err)
	}
	t2Port := startVlessMultiplexClient(t, port, uuidAliceT2)
	t2Conn := openSocksEcho(t, t2Port, echoAddr)
	echoPayload(t, t2Conn, "T2OK")
	if err := trySocksEchoHandshake(t1Port, echoAddr); err == nil {
		t.Fatal("T1 credential authenticated after T2 retry apply")
	}
}

func TestRetireHandoverCaptureDoesNotRetireLaterInstance(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceNew = "11111111-2222-4333-8444-555555555555"
	)
	port := freeTCPPort(t)
	configOld := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "cap-alice", UUID: uuidAliceOld}}, true)
	configNew := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "cap-alice", UUID: uuidAliceNew}}, true)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"cap-alice": 242})
	if err := server.Start([]byte(authGenServerConfig(configOld))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	oldPort := startVlessMultiplexClient(t, port, uuidAliceOld)
	oldConn := openSocksEcho(t, oldPort, echoAddr)
	echoPayload(t, oldConn, "INIT")
	waitInboundSessionCount(t, server, "vless-a", "cap-alice", 242, 1)

	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	oldHook := coreRetireInboundAuthAfterCaptureHook
	var reachedOnce sync.Once
	coreRetireInboundAuthAfterCaptureHook = func(tag string) {
		if tag == "vless-a" {
			reachedOnce.Do(func() { close(reached) })
			<-release
		}
	}
	t.Cleanup(func() {
		releaseFn()
		coreRetireInboundAuthAfterCaptureHook = oldHook
	})
	retireDone := make(chan struct {
		res InboundAuthRevokeResult
		err error
	}, 1)
	go func() {
		res, err := server.RetireInboundAuthGenerations("vless-a")
		retireDone <- struct {
			res InboundAuthRevokeResult
			err error
		}{res, err}
	}()
	<-reached

	// Remove old and attempt to create a new same-tag instance while Retire is
	// between capture and closing. Add must be rejected busy; no new instance
	// may be created and then mis-retired when Retire resumes.
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatalf("remove old during retire pause: %v", err)
	}
	if err := server.AddInbound([]byte(configNew)); err == nil {
		t.Fatal("AddInbound succeeded while RetireInboundAuthGenerations was in flight")
	}
	releaseFn()
	result := recvWithTimeout(t, retireDone, "RetireInboundAuthGenerations completion")
	if result.err != nil || !result.res.Supported {
		t.Fatalf("retire result = %+v, %v", result.res, result.err)
	}
	expectConnBroken(t, oldConn, "captured old alice after retire")
	// Retry Add after Retire completes must succeed and its new instance must
	// remain alive (not touched by the retired old capture).
	if err := server.AddInbound([]byte(configNew)); err != nil {
		t.Fatalf("retry AddInbound after retire: %v", err)
	}
	newPort := startVlessMultiplexClient(t, port, uuidAliceNew)
	newConn := openSocksEcho(t, newPort, echoAddr)
	echoPayload(t, newConn, "NEW1")
	newConn2 := openSocksEcho(t, newPort, echoAddr)
	echoPayload(t, newConn2, "NEW2")
}

func TestOldBoxRetireCannotTakeNewBoxHandoverPlan(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceNew = "11111111-2222-4333-8444-555555555555"
		uuidAliceT2  = "22222222-3333-4444-8555-666666666666"
		uuidBob      = "33333333-4444-4555-8666-777777777777"
	)
	port := freeTCPPort(t)
	configOld := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "cross-alice", UUID: uuidAliceOld}, {Name: "cross-bob", UUID: uuidBob}}, true)
	configNew := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "cross-alice", UUID: uuidAliceNew}, {Name: "cross-bob", UUID: uuidBob}}, true)
	configT2 := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "cross-alice", UUID: uuidAliceT2}, {Name: "cross-bob", UUID: uuidBob}}, true)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"cross-alice": 342, "cross-bob": 377})
	if err := server.Start([]byte(authGenServerConfig(configOld))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })

	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	oldHook := coreRetireInboundAuthAfterBoxLookupHook
	coreRetireInboundAuthAfterBoxLookupHook = func(tag string) {
		if tag == "vless-a" {
			close(reached)
			<-release
		}
	}
	t.Cleanup(func() {
		releaseFn()
		coreRetireInboundAuthAfterBoxLookupHook = oldHook
	})
	oldRetireDone := make(chan struct {
		res InboundAuthRevokeResult
		err error
	}, 1)
	go func() {
		res, err := server.RetireInboundAuthGenerations("vless-a")
		oldRetireDone <- struct {
			res InboundAuthRevokeResult
			err error
		}{res, err}
	}()
	<-reached

	// Old box operation is paused after capturing its box. Stop old box, start a
	// new box, create a new pending plan for the same tag with a preserved bob
	// carrier, then release the old operation. It must not touch new-box plan,
	// bob carrier, or new instance.
	if err := server.Stop(); err != nil {
		t.Fatalf("stop old box: %v", err)
	}
	if err := server.Start([]byte(authGenServerConfig(configNew))); err != nil {
		t.Fatalf("start new box: %v", err)
	}
	bobPort := startVlessMultiplexClient(t, port, uuidBob)
	bobConn := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobConn, "BOOT")
	if prep, err := server.PrepareInboundRebuild([]byte(configT2)); err != nil || !prep.Supported {
		t.Fatalf("new box prepare T2 = %+v, %v", prep, err)
	}
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatal(err)
	}
	releaseFn()
	oldResult := recvWithTimeout(t, oldRetireDone, "old box retire completion")
	_ = oldResult
	// New box pending plan and bob's shared old carrier must still be intact;
	// AddInbound adopts it and both old bob and new alice work.
	if err := server.AddInbound([]byte(configT2)); err != nil {
		t.Fatalf("new box add T2 after old retire release: %v", err)
	}
	echoPayload(t, bobConn, "BOB1")
	bobNew := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobNew, "BOB2")
	newAlicePort := startVlessMultiplexClient(t, port, uuidAliceT2)
	newAliceConn := openSocksEcho(t, newAlicePort, echoAddr)
	echoPayload(t, newAliceConn, "NEW1")
	verify := fmt.Sprintf("done")
	_ = verify
}

func TestAddFailureAfterStopDoesNotRemoveNewBoxInstance(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceT1  = "11111111-2222-4333-8444-555555555555"
		uuidAliceNew = "22222222-3333-4444-8555-666666666666"
	)
	port := freeTCPPort(t)
	configOld := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "stopa-alice", UUID: uuidAliceOld}}, true)
	configT1 := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "stopa-alice", UUID: uuidAliceT1}}, true)
	configNew := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "stopa-alice", UUID: uuidAliceNew}}, true)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"stopa-alice": 442})
	if err := server.Start([]byte(authGenServerConfig(configOld))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	if prep, err := server.PrepareInboundRebuild([]byte(configT1)); err != nil || !prep.Supported {
		t.Fatalf("prepare T1 = %+v, %v", prep, err)
	}
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatal(err)
	}
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	oldHook := coreInboundHandoverAfterCreateHook
	var reachedOnce sync.Once
	coreInboundHandoverAfterCreateHook = func(tag string) {
		if tag == "vless-a" {
			reachedOnce.Do(func() { close(reached) })
			<-release
		}
	}
	t.Cleanup(func() {
		releaseFn()
		coreInboundHandoverAfterCreateHook = oldHook
	})
	addDone := make(chan error, 1)
	go func() { addDone <- server.AddInbound([]byte(configT1)) }()
	<-reached

	stopDone := make(chan error, 1)
	go func() { stopDone <- server.Stop() }()
	if err := recvWithTimeout(t, stopDone, "Stop during Add handover"); err != nil {
		t.Fatalf("stop old box: %v", err)
	}
	if err := server.Start([]byte(authGenServerConfig(configNew))); err != nil {
		t.Fatalf("start new box: %v", err)
	}
	newPort := startVlessMultiplexClient(t, port, uuidAliceNew)
	newConn := openSocksEcho(t, newPort, echoAddr)
	echoPayload(t, newConn, "KEEP")
	releaseFn()
	if err := recvWithTimeout(t, addDone, "old Add failure after stop"); err == nil {
		t.Fatal("old Add succeeded after its box was stopped")
	}
	echoPayload(t, newConn, "KEEP2")
	newConn2 := openSocksEcho(t, newPort, echoAddr)
	echoPayload(t, newConn2, "KEEP3")
}

func TestStopRetiresPendingPlanWhileRetirePaused(t *testing.T) {
	echo := startEchoServer(t)
	echoAddr := echo.Addr().(*net.TCPAddr)
	const (
		uuidAliceOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidAliceNew = "11111111-2222-4333-8444-555555555555"
		uuidBob      = "33333333-4444-4555-8666-777777777777"
	)
	port := freeTCPPort(t)
	configOld := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "stopr-alice", UUID: uuidAliceOld}, {Name: "stopr-bob", UUID: uuidBob}}, true)
	configNew := authGenInboundJSON(port, "vless-a", []authGenUserSpec{{Name: "stopr-alice", UUID: uuidAliceNew}, {Name: "stopr-bob", UUID: uuidBob}}, true)
	server := NewCore()
	server.SetClientIdentities(map[string]uint64{"stopr-alice": 542, "stopr-bob": 577})
	if err := server.Start([]byte(authGenServerConfig(configOld))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	bobPort := startVlessMultiplexClient(t, port, uuidBob)
	bobConn := openSocksEcho(t, bobPort, echoAddr)
	echoPayload(t, bobConn, "INIT")
	waitInboundSessionCount(t, server, "vless-a", "stopr-bob", 577, 1)
	if prep, err := server.PrepareInboundRebuild([]byte(configNew)); err != nil || !prep.Supported {
		t.Fatalf("prepare = %+v, %v", prep, err)
	}
	if err := server.RemoveInbound("vless-a"); err != nil {
		t.Fatal(err)
	}
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	oldHook := coreRetireInboundAuthAfterCaptureHook
	coreRetireInboundAuthAfterCaptureHook = func(tag string) {
		if tag == "vless-a" {
			close(reached)
			<-release
		}
	}
	t.Cleanup(func() {
		releaseFn()
		coreRetireInboundAuthAfterCaptureHook = oldHook
	})
	retireDone := make(chan struct{}, 1)
	go func() {
		_, _ = server.RetireInboundAuthGenerations("vless-a")
		retireDone <- struct{}{}
	}()
	<-reached
	stopDone := make(chan error, 1)
	go func() { stopDone <- server.Stop() }()
	if err := recvWithTimeout(t, stopDone, "Stop while Retire paused"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	expectConnBroken(t, bobConn, "pending plan bob after Stop while Retire paused")
	if err := trySocksEchoHandshake(bobPort, echoAddr); err == nil {
		t.Fatal("bob carrier still opened stream after Stop")
	}
	releaseFn()
	recvWithTimeout(t, retireDone, "paused Retire completion")
}
