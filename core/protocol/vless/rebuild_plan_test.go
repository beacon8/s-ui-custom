package vless

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/gofrs/uuid/v5"
	"github.com/sagernet/sing-box/adapter/inbound"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	vmess "github.com/sagernet/sing-vmess"
	M "github.com/sagernet/sing/common/metadata"
)

func newPlanTestInbound(t *testing.T, registry *identity.Registry, handler *testCapturedHandler) *Inbound {
	t.Helper()
	if handler == nil {
		handler = &testCapturedHandler{entered: make(chan identity.Principal, 2)}
	}
	inb := &Inbound{
		Adapter:    inbound.NewAdapter(C.TypeVLESS, "vless-a"),
		identities: registry,
		sessions:   usersession.NewRegistry(),
	}
	inb.service = newService(nil, handler, "vless-a", registry)
	return inb
}

func TestPrepareRebuildPlanAdoptReplanAndRetireAll(t *testing.T) {
	const (
		uuidOldAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidNewAlice = "11111111-2222-4333-8444-555555555555"
		uuidBob      = "33333333-4444-4555-8666-777777777777"
		uuidBobNew   = "44444444-5555-4666-8777-888888888888"
		uuidMismatch = "55555555-6666-4777-8888-999999999999"
	)
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 77})
	inb := newPlanTestInbound(t, registry, nil)
	oldUsers := []option.VLESSUser{{Name: "alice", UUID: uuidOldAlice}, {Name: "bob", UUID: uuidBob}}
	if err := inb.UpdateUsers(oldUsers); err != nil {
		t.Fatal(err)
	}
	oldAliceRec, _ := authRecordFor(t, inb.service, uuidOldAlice)
	oldBobRec, _ := authRecordFor(t, inb.service, uuidBob)
	oldAliceToken := oldAliceRec.principal.AuthGeneration()
	oldBobToken := oldBobRec.principal.AuthGeneration()
	bobCloser := &countingTestCloser{}
	if token := inb.sessions.TrackIdentity(oldBobRec.principal, "bob-source", bobCloser); token == 0 {
		t.Fatal("bob carrier registration rejected")
	}
	targetUsers := []option.VLESSUser{{Name: "alice", UUID: uuidNewAlice}, {Name: "bob", UUID: uuidBob}}
	plan, retired := inb.PrepareRebuild(targetUsers, registry.Acquire())
	if len(retired) != 1 || retired[0] != oldAliceToken || !oldAliceToken.Retired() {
		t.Fatalf("prepare retired = %v, want old alice", retired)
	}
	if oldBobToken.Retired() {
		t.Fatal("unchanged bob token retired at prepare")
	}
	if _, ok := inb.service.lookupAuthRecord(mustParseUUID(t, uuidOldAlice)); ok {
		t.Fatal("old service auth lookup not cleared at prepare")
	}
	if _, ok := inb.service.lookupAuthRecord(mustParseUUID(t, uuidBob)); ok {
		t.Fatal("old service bob lookup not cleared at prepare (old listener must stay blocked)")
	}
	if bobCloser.calls != 0 {
		t.Fatal("unchanged bob carrier closed at prepare")
	}
	snapshot, shared, err := plan.adoptSnapshot("vless-a", targetUsers)
	if err != nil {
		t.Fatalf("adopt matching target: %v", err)
	}
	if shared != inb.sessions {
		t.Fatal("plan did not share carrier registry for handover")
	}
	if rec := snapshot.byUUID[mustParseUUID(t, uuidBob)]; rec.principal.AuthGeneration() != oldBobToken {
		t.Fatal("unchanged bob token not reused in planned snapshot")
	}
	newAliceToken := snapshot.byUUID[mustParseUUID(t, uuidNewAlice)].principal.AuthGeneration()
	if newAliceToken == nil || newAliceToken == oldAliceToken || newAliceToken.Retired() {
		t.Fatal("new alice token invalid")
	}
	if _, _, err := plan.adoptSnapshot("other-tag", targetUsers); err == nil {
		t.Fatal("mismatched tag adopted plan")
	}
	mismatchUsers := []option.VLESSUser{{Name: "alice", UUID: uuidNewAlice}, {Name: "bob", UUID: uuidMismatch}}
	if _, _, err := plan.adoptSnapshot("vless-a", mismatchUsers); err == nil {
		t.Fatal("mismatched target config adopted plan")
	}
	// Mismatch did not consume/break the plan.
	if snapshot, _, err = plan.adoptSnapshot("vless-a", targetUsers); err != nil || snapshot == nil {
		t.Fatalf("plan not reusable after mismatch: %v", err)
	}

	// Replan while old inbound is gone rotates only bob and preserves alice.
	rotatedTarget := []option.VLESSUser{{Name: "alice", UUID: uuidNewAlice}, {Name: "bob", UUID: uuidBobNew}}
	retiredBob := plan.Replan(rotatedTarget, registry.Acquire())
	if len(retiredBob) != 1 || retiredBob[0] != oldBobToken || !oldBobToken.Retired() {
		t.Fatalf("replan retired = %v, want old bob", retiredBob)
	}
	if closed := plan.CloseRetiredAuthCarriers(retiredBob); closed != 1 || bobCloser.calls != 1 {
		t.Fatalf("replan bob carrier close = %d/%d", closed, bobCloser.calls)
	}
	rotatedSnap, _, err := plan.adoptSnapshot("vless-a", rotatedTarget)
	if err != nil {
		t.Fatal(err)
	}
	bobNewToken := rotatedSnap.byUUID[mustParseUUID(t, uuidBobNew)].principal.AuthGeneration()
	aliceStill := rotatedSnap.byUUID[mustParseUUID(t, uuidNewAlice)].principal.AuthGeneration()
	if bobNewToken == nil || bobNewToken == oldBobToken || bobNewToken.Retired() {
		t.Fatal("rotated bob token invalid")
	}
	if aliceStill != newAliceToken {
		t.Fatal("replan rotated unchanged alice token")
	}
	if again := plan.Replan(rotatedTarget, registry.Acquire()); len(again) != 0 {
		t.Fatalf("same-target replan retired %v", again)
	}
	if _, _, err := plan.adoptSnapshot("vless-a", targetUsers); err == nil {
		t.Fatal("old target config adopted after replan")
	}
	allRetired := plan.RetireAll()
	if len(allRetired) != 2 || !aliceStill.Retired() || !bobNewToken.Retired() {
		t.Fatalf("plan RetireAll = %v", allRetired)
	}
	if plan.RetireAll() != nil {
		t.Fatal("repeat plan RetireAll returned tokens")
	}
	if _, _, err := plan.adoptSnapshot("vless-a", rotatedTarget); err == nil {
		t.Fatal("retired plan was adopted")
	}
}

func uuidFromStringOrV5(raw string) [16]byte {
	uid, err := uuid.FromString(raw)
	if err != nil {
		uid = uuid.NewV5(uuid.Nil, raw)
	}
	return uid
}

func mustParseUUID(t *testing.T, raw string) [16]byte {
	t.Helper()
	return uuidFromStringOrV5(raw)
}

func TestPrepareRebuildSlowHandshakeRejected(t *testing.T) {
	const (
		uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidNew = "11111111-2222-4333-8444-555555555555"
		uuidBob = "33333333-4444-4555-8666-777777777777"
	)
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 77})
	handler := &testCapturedHandler{entered: make(chan identity.Principal, 2)}
	inb := newPlanTestInbound(t, registry, handler)
	oldUsers := []option.VLESSUser{{Name: "alice", UUID: uuidOld}, {Name: "bob", UUID: uuidBob}}
	if err := inb.UpdateUsers(oldUsers); err != nil {
		t.Fatal(err)
	}
	oldAliceRec, _ := authRecordFor(t, inb.service, uuidOld)
	oldAliceToken := oldAliceRec.principal.AuthGeneration()

	rawOld := marshalTestVLESSRequest(t, uuidOld, vmess.CommandTCP, "", "example.com:80")
	partial := len(rawOld) / 2
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	gated := &signalAfterBytesConn{Conn: server, limit: partial, signal: make(chan struct{})}
	connResult := make(chan error, 1)
	go func() {
		connResult <- inb.service.NewConnection(context.Background(), gated, M.ParseSocksaddr("127.0.0.1:1234"), nil)
	}()
	partialWrite := make(chan error, 1)
	go func() {
		_, err := client.Write(rawOld[:partial])
		partialWrite <- err
	}()
	select {
	case <-gated.signal:
	case <-time.After(2 * time.Second):
		t.Fatal("slow handshake did not reach partial-read barrier")
	}
	if err := <-partialWrite; err != nil {
		t.Fatalf("partial write: %v", err)
	}
	targetUsers := []option.VLESSUser{{Name: "alice", UUID: uuidNew}, {Name: "bob", UUID: uuidBob}}
	plan, retired := inb.PrepareRebuild(targetUsers, registry.Acquire())
	if len(retired) != 1 || retired[0] != oldAliceToken || !oldAliceToken.Retired() {
		t.Fatalf("prepare during slow handshake retired = %v", retired)
	}
	go func() { _, _ = client.Write(rawOld[partial:]) }()
	select {
	case err := <-connResult:
		if err != errVLESSAuthRejected {
			t.Fatalf("slow old handshake error = %v, want sanitized auth rejection", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow old handshake did not finish after prepare")
	}
	select {
	case principal := <-handler.entered:
		t.Fatalf("old slow handshake crossed prepare into handler: %+v", principal)
	default:
	}
	snapshot, _, err := plan.adoptSnapshot("vless-a", targetUsers)
	if err != nil {
		t.Fatal(err)
	}
	if rec := snapshot.byUUID[mustParseUUID(t, uuidBob)]; rec.principal.AuthGeneration() == nil || rec.principal.AuthGeneration().Retired() {
		t.Fatal("bob planned token invalid")
	}
}

func TestRebuildPlanConcurrentAdoptAndRetire(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42})
	const uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
	inb := newPlanTestInbound(t, registry, nil)
	if err := inb.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}); err != nil {
		t.Fatal(err)
	}
	plan, retired := inb.PrepareRebuild([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}, registry.Acquire())
	if len(retired) != 0 {
		t.Fatalf("unchanged prepare retired %v", retired)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := 0; i < 50; i++ {
				if worker%2 == 0 {
					_, _, err := plan.adoptSnapshot("vless-a", []option.VLESSUser{{Name: "alice", UUID: uuidOld}})
					if err != nil {
						t.Errorf("adopt before retire failed: %v", err)
						return
					}
				} else {
					_ = plan.Replan([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}, registry.Acquire())
				}
			}
		}(worker)
	}
	close(start)
	wg.Wait()
	if got := plan.RetireAll(); len(got) != 1 || !got[0].Retired() {
		t.Fatalf("retire all = %v", got)
	}
	if _, _, err := plan.adoptSnapshot("vless-a", []option.VLESSUser{{Name: "alice", UUID: uuidOld}}); err == nil {
		t.Fatal("retired plan adopted concurrently")
	}
}
