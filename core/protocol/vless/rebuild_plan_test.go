package vless

import (
	"context"
	"net"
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
	if err := inb.UpdateUsers(targetUsers); err == nil {
		t.Fatal("UpdateUsers succeeded on sealed inbound after PrepareRebuild")
	}
	if _, ok := inb.service.lookupAuthRecord(mustParseUUID(t, uuidNewAlice)); ok {
		t.Fatal("late UpdateUsers republished target table on sealed inbound")
	}
	if secondPlan, secondRetired := inb.PrepareRebuild(targetUsers, registry.Acquire()); secondPlan != nil || secondRetired != nil {
		t.Fatalf("second PrepareRebuild on sealed inbound = %+v/%v, want nil", secondPlan, secondRetired)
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
	const (
		uuidOldAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidNewAlice = "11111111-2222-4333-8444-555555555555"
		uuidBobOld   = "33333333-4444-4555-8666-777777777777"
		uuidBobT1    = "44444444-5555-4666-8777-888888888888"
		uuidBobT2    = "55555555-6666-4777-8888-999999999999"
	)
	signals := make(chan struct{}, 4)
	waitSignal := func(name string) {
		t.Helper()
		select {
		case <-signals:
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for %s", name)
		}
	}

	// A concurrent Replan to a DIFFERENT target racing an adoption of the old
	// target must linearize: either old target adopt succeeds and its bob token
	// is then retired by Replan, or adopt observes the mismatch error. After
	// both, the new target adopts cleanly with its new bob token while the
	// unchanged alice token remains intact throughout.
	t.Run("different_target_replan_vs_adopt", func(t *testing.T) {
		for iteration := 0; iteration < 16; iteration++ {
			registry := identity.NewRegistry()
			registry.Replace(map[string]uint64{"alice": 42, "bob": 77})
			inb := newPlanTestInbound(t, registry, nil)
			oldUsers := []option.VLESSUser{{Name: "alice", UUID: uuidOldAlice}, {Name: "bob", UUID: uuidBobOld}}
			if err := inb.UpdateUsers(oldUsers); err != nil {
				t.Fatal(err)
			}
			targetT1 := []option.VLESSUser{{Name: "alice", UUID: uuidNewAlice}, {Name: "bob", UUID: uuidBobT1}}
			targetT2 := []option.VLESSUser{{Name: "alice", UUID: uuidNewAlice}, {Name: "bob", UUID: uuidBobT2}}
			plan, retired := inb.PrepareRebuild(targetT1, registry.Acquire())
			if len(retired) != 2 {
				t.Fatalf("iteration %d prepare retired=%d want old alice+old bob", iteration, len(retired))
			}
			snapshotT1, _, err := plan.adoptSnapshot("vless-a", targetT1)
			if err != nil {
				t.Fatal(err)
			}
			aliceToken := snapshotT1.byUUID[mustParseUUID(t, uuidNewAlice)].principal.AuthGeneration()
			bobT1Token := snapshotT1.byUUID[mustParseUUID(t, uuidBobT1)].principal.AuthGeneration()
			if aliceToken == nil || bobT1Token == nil {
				t.Fatal("missing T1 tokens")
			}

			start := make(chan struct{})
			replanRetired := make(chan []*identity.AuthGeneration, 1)
			type adoptResult struct {
				snapshot *authSnapshot
				err      error
			}
			adoptDone := make(chan adoptResult, 1)
			go func() {
				<-start
				ret := plan.Replan(targetT2, registry.Acquire())
				replanRetired <- ret
				signals <- struct{}{}
			}()
			go func() {
				<-start
				snap, _, err := plan.adoptSnapshot("vless-a", targetT1)
				adoptDone <- adoptResult{snap, err}
				signals <- struct{}{}
			}()
			close(start)
			waitSignal("concurrent replan")
			waitSignal("concurrent adopt old target")
			ret := <-replanRetired
			adoptRes := <-adoptDone
			if len(ret) != 1 || ret[0] != bobT1Token || !bobT1Token.Retired() {
				t.Fatalf("iteration %d replan retired=%v, want T1 bob token retired", iteration, ret)
			}
			if adoptRes.err == nil {
				if adoptRes.snapshot != snapshotT1 {
					t.Fatalf("iteration %d adopt returned unexpected snapshot", iteration)
				}
				if !bobT1Token.Retired() {
					t.Fatal("adopted T1 snapshot bob token not retired after concurrent replan")
				}
				if aliceToken.Retired() {
					t.Fatal("unchanged alice token retired by concurrent replan")
				}
			}
			snapshotT2, _, err := plan.adoptSnapshot("vless-a", targetT2)
			if err != nil {
				t.Fatalf("iteration %d adopt new target after concurrent replan: %v", iteration, err)
			}
			bobT2Token := snapshotT2.byUUID[mustParseUUID(t, uuidBobT2)].principal.AuthGeneration()
			if bobT2Token == nil || bobT2Token == bobT1Token || bobT2Token.Retired() {
				t.Fatal("new target bob token invalid after concurrent replan")
			}
			if got := snapshotT2.byUUID[mustParseUUID(t, uuidNewAlice)].principal.AuthGeneration(); got != aliceToken || aliceToken.Retired() {
				t.Fatal("unchanged alice token not preserved across concurrent replan")
			}
		}
	})

	// Concurrent adopt and RetireAll must linearize: if adopt returns a snapshot,
	// every token in that snapshot is retired once RetireAll returns; otherwise
	// adopt must observe the retired plan error. No snapshot may adopt after
	// RetireAll completes. Note RetireAll is launched concurrently (not after a
	// wg.Wait of adopt).
	t.Run("adopt_vs_retire_all", func(t *testing.T) {
		for iteration := 0; iteration < 32; iteration++ {
			registry := identity.NewRegistry()
			registry.Replace(map[string]uint64{"alice": 42})
			inb := newPlanTestInbound(t, registry, nil)
			if err := inb.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidOldAlice}}); err != nil {
				t.Fatal(err)
			}
			target := []option.VLESSUser{{Name: "alice", UUID: uuidNewAlice}}
			plan, _ := inb.PrepareRebuild(target, registry.Acquire())
			start := make(chan struct{})
			type adoptResult struct {
				snapshot *authSnapshot
				err      error
			}
			adoptDone := make(chan adoptResult, 1)
			retireDone := make(chan []*identity.AuthGeneration, 1)
			go func() {
				<-start
				snap, _, err := plan.adoptSnapshot("vless-a", target)
				adoptDone <- adoptResult{snap, err}
			}()
			go func() {
				<-start
				retireDone <- plan.RetireAll()
			}()
			close(start)
			select {
			case <-time.After(3 * time.Second):
				t.Fatal("timeout waiting for concurrent adopt/retire")
			case adoptRes := <-adoptDone:
				retired := <-retireDone
				if adoptRes.err == nil {
					if adoptRes.snapshot == nil || len(adoptRes.snapshot.byUUID) != 1 {
						t.Fatal("adopted snapshot missing token")
					}
					for _, record := range adoptRes.snapshot.byUUID {
						if token := record.principal.AuthGeneration(); token == nil || !token.Retired() {
							t.Fatalf("iteration %d returned snapshot token not retired after RetireAll", iteration)
						}
					}
					if len(retired) != 1 || !retired[0].Retired() {
						t.Fatalf("iteration %d RetireAll = %v", iteration, retired)
					}
				} else if len(retired) == 0 {
					t.Fatalf("iteration %d adopt saw retired plan but RetireAll returned none", iteration)
				}
				if _, _, err := plan.adoptSnapshot("vless-a", target); err == nil {
					t.Fatalf("iteration %d adopt succeeded after concurrent RetireAll", iteration)
				}
			}
		}
	})
}
