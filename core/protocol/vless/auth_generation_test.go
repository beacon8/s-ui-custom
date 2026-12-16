package vless

import (
	"sync"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/gofrs/uuid/v5"
	"github.com/sagernet/sing-box/option"
)

func authRecordFor(t *testing.T, s *service, rawUUID string) (authRecord, bool) {
	t.Helper()
	userID, err := uuid.FromString(rawUUID)
	if err != nil {
		userID = uuid.NewV5(uuid.Nil, rawUUID)
	}
	snap := s.snapshot.Load()
	if snap == nil {
		return authRecord{}, false
	}
	record, ok := snap.byUUID[userID]
	return record, ok
}

func TestVLESSAuthGenerationReuseRotationAndActualSemantics(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 77})
	s := newService(nil, nil, "vless-a", registry)
	const (
		uuid1 = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuid2 = "11111111-2222-3333-4444-555555555555"
	)
	users := []option.VLESSUser{
		{Name: "alice", UUID: uuid1},
		{Name: "bob", UUID: uuid2},
	}
	if err := s.UpdateUsers(users); err != nil {
		t.Fatal(err)
	}
	alice1, ok := authRecordFor(t, s, uuid1)
	if !ok || alice1.principal.ClientID != 42 || alice1.principal.Name != "alice" {
		t.Fatalf("alice record = %+v ok=%v", alice1, ok)
	}
	bob1, _ := authRecordFor(t, s, uuid2)
	tokAlice := alice1.principal.AuthGeneration()
	tokBob := bob1.principal.AuthGeneration()
	if tokAlice == nil || tokBob == nil || tokAlice == tokBob {
		t.Fatalf("tokens: alice=%v bob=%v", tokAlice, tokBob)
	}
	if got := s.retireInvalidGenerations(); len(got) != 0 {
		t.Fatalf("initial retire = %v", got)
	}

	// Same actual credential content reissued/retried/reordered keeps tokens.
	if err := s.UpdateUsers([]option.VLESSUser{users[1], users[0]}); err != nil {
		t.Fatal(err)
	}
	if again, _ := authRecordFor(t, s, uuid1); again.principal.AuthGeneration() != tokAlice {
		t.Fatal("reorder rotated alice token")
	}
	if again, _ := authRecordFor(t, s, uuid2); again.principal.AuthGeneration() != tokBob {
		t.Fatal("reorder rotated bob token")
	}
	if err := s.UpdateUsers(users); err != nil {
		t.Fatal(err)
	}
	if got := s.retireInvalidGenerations(); len(got) != 0 {
		t.Fatalf("retry/reorder retired tokens: %v", got)
	}

	// Display-name rename with same UUID/ClientID/flow is not a credential change.
	registry.Replace(map[string]uint64{"alice2": 42, "bob": 77})
	renamed := []option.VLESSUser{
		{Name: "alice2", UUID: uuid1},
		{Name: "bob", UUID: uuid2},
	}
	if err := s.UpdateUsers(renamed); err != nil {
		t.Fatal(err)
	}
	aliceRenamed, _ := authRecordFor(t, s, uuid1)
	if aliceRenamed.principal.Name != "alice2" || aliceRenamed.principal.ClientID != 42 || aliceRenamed.principal.AuthGeneration() != tokAlice {
		t.Fatalf("rename changed credential generation: %+v", aliceRenamed)
	}
	if got := s.retireInvalidGenerations(); len(got) != 0 {
		t.Fatalf("rename retired tokens: %v", got)
	}

	// Flow is part of actual auth semantics and rotates the changed credential only.
	flowChanged := []option.VLESSUser{
		{Name: "alice2", UUID: uuid1, Flow: "xtls-rprx-vision"},
		{Name: "bob", UUID: uuid2},
	}
	if err := s.UpdateUsers(flowChanged); err != nil {
		t.Fatal(err)
	}
	aliceFlow, _ := authRecordFor(t, s, uuid1)
	tokAliceFlow := aliceFlow.principal.AuthGeneration()
	if tokAliceFlow == tokAlice || tokAliceFlow.Retired() {
		t.Fatalf("flow change did not allocate fresh generation: old=%v new=%v", tokAlice, tokAliceFlow)
	}
	if again, _ := authRecordFor(t, s, uuid2); again.principal.AuthGeneration() != tokBob {
		t.Fatal("unrelated bob token rotated on alice flow change")
	}
	retired := s.retireInvalidGenerations()
	if len(retired) != 1 || retired[0] != tokAlice || !tokAlice.Retired() || tokAliceFlow.Retired() {
		t.Fatalf("flow retire = %v oldRetired=%v newRetired=%v", retired, tokAlice.Retired(), tokAliceFlow.Retired())
	}

	// Same UUID/name moving to another ClientID rotates the old credential.
	registry.Replace(map[string]uint64{"alice2": 99, "bob": 77})
	if err := s.UpdateUsers(flowChanged); err != nil {
		t.Fatal(err)
	}
	aliceNewID, _ := authRecordFor(t, s, uuid1)
	tokAliceNewID := aliceNewID.principal.AuthGeneration()
	if aliceNewID.principal.ClientID != 99 || tokAliceNewID == tokAliceFlow {
		t.Fatalf("ClientID change reused token: %+v", aliceNewID)
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 1 || retired[0] != tokAliceFlow {
		t.Fatalf("ClientID change retire = %v", retired)
	}

	// Unrelated client update retires only that client's stale token.
	registry.Replace(map[string]uint64{"alice2": 99, "bob": 78})
	bobRotated := []option.VLESSUser{
		{Name: "alice2", UUID: uuid1, Flow: "xtls-rprx-vision"},
		{Name: "bob", UUID: uuid2},
	}
	if err := s.UpdateUsers(bobRotated); err != nil {
		t.Fatal(err)
	}
	if again, _ := authRecordFor(t, s, uuid1); again.principal.AuthGeneration() != tokAliceNewID {
		t.Fatal("unrelated bob update rotated alice token")
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 1 || retired[0] != tokBob {
		t.Fatalf("unrelated update retired %v, want old bob", retired)
	}
}

func TestVLESSAuthGenerationNeverResurrectsAndDeleteReadd(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42})
	const (
		uuidA = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidB = "11111111-2222-3333-4444-555555555555"
	)
	s := newService(nil, nil, "vless-a", registry)
	update := func(name, uuid string) authRecord {
		t.Helper()
		if err := s.UpdateUsers([]option.VLESSUser{{Name: name, UUID: uuid}}); err != nil {
			t.Fatal(err)
		}
		rec, ok := authRecordFor(t, s, uuid)
		if !ok {
			t.Fatalf("missing record for %s", uuid)
		}
		return rec
	}

	recA1 := update("alice", uuidA)
	tokA1 := recA1.principal.AuthGeneration()
	recB1 := update("alice", uuidB)
	tokB1 := recB1.principal.AuthGeneration()
	if tokA1 == tokB1 {
		t.Fatal("A->B reused token")
	}
	if !tokA1.Retired() && recA1.principal.AuthValidForInbound("vless-a") {
		// Legacy behavior until explicit revoke: old token remains valid so old
		// low-level update tests keep their original assertions.
		t.Log("old token remains valid before explicit RevokeInvalidInboundAuth")
	}
	retired := s.retireInvalidGenerations()
	if len(retired) != 1 || retired[0] != tokA1 || !tokA1.Retired() {
		t.Fatalf("A->B retire = %v", retired)
	}
	recA2 := update("alice", uuidA)
	tokA2 := recA2.principal.AuthGeneration()
	if tokA2 == nil || tokA2 == tokA1 || tokA2.Retired() || !tokA1.Retired() {
		t.Fatalf("A->B->A resurrection: old=%v new=%v", tokA1, tokA2)
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 1 || retired[0] != tokB1 || !tokB1.Retired() {
		t.Fatalf("A->B->A retire = %v, want old B only", retired)
	}
	if tokA2.Retired() {
		t.Fatal("current A2 token retired")
	}

	// Delete then re-add the same content must not revive the previously
	// revoked token, even though UUID/ClientID/flow are identical.
	if err := s.UpdateUsers(nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := authRecordFor(t, s, uuidA); ok {
		t.Fatal("deleted UUID still in auth snapshot")
	}
	retired = s.retireInvalidGenerations()
	if len(retired) != 1 || retired[0] != tokA2 || !tokA2.Retired() {
		t.Fatalf("delete retire = %v", retired)
	}
	recA3 := update("alice", uuidA)
	tokA3 := recA3.principal.AuthGeneration()
	if tokA3 == tokA2 || tokA3 == tokA1 || tokA3.Retired() || !tokA2.Retired() {
		t.Fatalf("delete/readd resurrected or reused old token: old2=%v new=%v", tokA2, tokA3)
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 0 {
		t.Fatalf("readd current token retired: %v", retired)
	}
}

func TestVLESSAuthGenerationUUIDNormalizationAndDuplicateSemantics(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 77})
	s := newService(nil, nil, "vless-a", registry)
	const uuidLower = "b831381d-6324-4d53-ad4f-8cda48b30811"
	const uuidUpper = "B831381D-6324-4D53-AD4F-8CDA48B30811"
	lower, lowerErr := uuid.FromString(uuidLower)
	upper, upperErr := uuid.FromString(uuidUpper)
	if lowerErr == nil && upperErr == nil && lower == upper {
		if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidLower}}); err != nil {
			t.Fatal(err)
		}
		first, _ := authRecordFor(t, s, uuidLower)
		tok := first.principal.AuthGeneration()
		if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidUpper}}); err != nil {
			t.Fatal(err)
		}
		second, _ := authRecordFor(t, s, uuidLower)
		if second.principal.AuthGeneration() != tok {
			t.Fatal("equivalent UUID spelling rotated token")
		}
		if retired := s.retireInvalidGenerations(); len(retired) != 0 {
			t.Fatalf("equivalent UUID spelling retired %v", retired)
		}
	}
	// Invalid UUID strings use the upstream V5 fallback: same raw string maps to
	// same effective key; changing raw string changes the credential.
	if err := s.UpdateUsers(nil); err != nil {
		t.Fatal(err)
	}
	_ = s.retireInvalidGenerations()
	const rawInvalid = "not-a-uuid-alice"
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: rawInvalid}}); err != nil {
		t.Fatal(err)
	}
	inv1, ok := authRecordFor(t, s, rawInvalid)
	if !ok {
		t.Fatal("fallback V5 UUID not in snapshot")
	}
	tokInv1 := inv1.principal.AuthGeneration()
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: rawInvalid}}); err != nil {
		t.Fatal(err)
	}
	if invAgain, _ := authRecordFor(t, s, rawInvalid); invAgain.principal.AuthGeneration() != tokInv1 {
		t.Fatal("same raw invalid UUID rotated token")
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 0 {
		t.Fatalf("same invalid UUID retired %v", retired)
	}
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: rawInvalid + "-2"}}); err != nil {
		t.Fatal(err)
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 1 || retired[0] != tokInv1 {
		t.Fatalf("changed invalid UUID retire = %v", retired)
	}
	if err := s.UpdateUsers(nil); err != nil {
		t.Fatal(err)
	}
	_ = s.retireInvalidGenerations()

	// Duplicate UUID follows upstream map semantics: last entry wins for the
	// effective principal, while flow is last-wins per principal.
	const dup = "b831381d-6324-4d53-ad4f-8cda48b30811"
	if err := s.UpdateUsers([]option.VLESSUser{
		{Name: "alice", UUID: dup, Flow: ""},
		{Name: "bob", UUID: dup, Flow: "xtls-rprx-vision"},
	}); err != nil {
		t.Fatal(err)
	}
	eff1, _ := authRecordFor(t, s, dup)
	tokDupB := eff1.principal.AuthGeneration()
	if eff1.principal.Name != "bob" || eff1.principal.ClientID != 77 || eff1.flow != "xtls-rprx-vision" {
		t.Fatalf("duplicate UUID last-wins mismatch: %+v", eff1)
	}
	if err := s.UpdateUsers([]option.VLESSUser{
		{Name: "bob", UUID: dup, Flow: "xtls-rprx-vision"},
		{Name: "alice", UUID: dup, Flow: "xtls-rprx-vision"},
	}); err != nil {
		t.Fatal(err)
	}
	eff2, _ := authRecordFor(t, s, dup)
	tokDupA := eff2.principal.AuthGeneration()
	if eff2.principal.Name != "alice" || eff2.principal.ClientID != 42 || tokDupA == tokDupB {
		t.Fatalf("duplicate UUID order change mismatch: %+v", eff2)
	}
	if retired := s.retireInvalidGenerations(); len(retired) != 1 || retired[0] != tokDupB || tokDupA.Retired() {
		t.Fatalf("duplicate UUID retire = %v", retired)
	}

	// Two UUIDs sharing one principal share the same effective flow (last wins).
	const uuidOther = "22222222-2222-4222-8222-222222222222"
	if err := s.UpdateUsers([]option.VLESSUser{
		{Name: "alice", UUID: dup, Flow: ""},
		{Name: "alice", UUID: uuidOther, Flow: "xtls-rprx-vision"},
	}); err != nil {
		t.Fatal(err)
	}
	firstUUID, _ := authRecordFor(t, s, dup)
	secondUUID, _ := authRecordFor(t, s, uuidOther)
	if firstUUID.flow != "xtls-rprx-vision" || secondUUID.flow != "xtls-rprx-vision" {
		t.Fatalf("shared principal flow semantics: %q/%q", firstUUID.flow, secondUUID.flow)
	}
	if firstUUID.principal.AuthGeneration() == secondUUID.principal.AuthGeneration() {
		t.Fatal("distinct UUID entries shared one generation token")
	}
}

type blockingTestCloser struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   int
}

func (c *blockingTestCloser) Close() error {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return nil
}

func TestVLESSLateAuthRegistrationAndConcurrentRevokeBarrier(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42})
	const (
		uuidOld = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidNew = "11111111-2222-3333-4444-555555555555"
	)
	s := newService(nil, nil, "vless-a", registry)
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidOld}}); err != nil {
		t.Fatal(err)
	}
	oldRecord, _ := authRecordFor(t, s, uuidOld)
	oldPrincipal := oldRecord.principal // authentication completed with old table
	oldGen := oldPrincipal.AuthGeneration()

	// Successful switch publishes new credential while old in-flight principal
	// is still captured (legacy behavior preserved until explicit revoke).
	if err := s.UpdateUsers([]option.VLESSUser{{Name: "alice", UUID: uuidNew}}); err != nil {
		t.Fatal(err)
	}
	newRecord, _ := authRecordFor(t, s, uuidNew)
	newPrincipal := newRecord.principal
	newGen := newPrincipal.AuthGeneration()
	if newGen == oldGen {
		t.Fatal("rotation reused generation")
	}
	if !oldPrincipal.AuthValidForInbound("vless-a") {
		t.Fatal("old captured principal retired before explicit revoke")
	}

	// Register an old carrier that was already live before the switch.
	carriers := usersession.NewRegistry()
	oldCloser := &blockingTestCloser{started: make(chan struct{}), release: make(chan struct{})}
	if token := carriers.TrackIdentity(oldPrincipal, "src", oldCloser); token == 0 {
		t.Fatal("pre-switch old carrier not registered")
	}
	// Retire invalid generations, then close sessions/carriers with a barrier:
	// the old closer blocks outside the registry lock while late old-generation
	// registration is attempted.
	retired := s.retireInvalidGenerations()
	if len(retired) != 1 || retired[0] != oldGen || !oldGen.Retired() {
		t.Fatalf("retire = %v", retired)
	}
	done := make(chan int, 1)
	go func() { done <- carriers.CloseAuthGenerations(retired) }()
	<-oldCloser.started

	lateOld := &countingTestCloser{}
	if token := carriers.TrackIdentity(oldPrincipal, "src-late", lateOld); token != 0 {
		t.Fatal("late old generation registered")
	}
	if token := carriers.TrackIdentity(newPrincipal, "src-new", &countingTestCloser{}); token == 0 {
		t.Fatal("new generation registration blocked by old close")
	}
	close(oldCloser.release)
	if cut := <-done; cut != 1 {
		t.Fatalf("old carrier close = %d", cut)
	}
	if !oldGen.Retired() {
		t.Fatal("old generation not retired")
	}
	if oldPrincipal.AuthValidForInbound("vless-a") {
		t.Fatal("old principal valid after retirement")
	}
	if !newPrincipal.AuthValidForInbound("vless-a") {
		t.Fatal("new principal invalid")
	}
	if lateOld.calls != 0 {
		t.Fatal("late old closer called")
	}
	if cut := carriers.CloseAuthGenerations(retired); cut != 0 {
		t.Fatalf("repeat carrier close = %d", cut)
	}
	if s.retireInvalidGenerations() != nil {
		t.Fatal("repeat retire returned tokens")
	}
}

type countingTestCloser struct {
	calls int
}

func (c *countingTestCloser) Close() error {
	c.calls++
	return nil
}

func TestVLESSAuthGenerationConcurrentSwitchLookupAndRetire(t *testing.T) {
	registry := identity.NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42})
	const (
		uuidA = "b831381d-6324-4d53-ad4f-8cda48b30811"
		uuidB = "11111111-2222-4333-8444-555555555555"
	)
	s := newService(nil, nil, "vless-a", registry)
	usersA := []option.VLESSUser{{Name: "alice", UUID: uuidA}}
	usersB := []option.VLESSUser{{Name: "alice", UUID: uuidB}}
	if err := s.UpdateUsers(usersA); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	captured := make(chan *identity.AuthGeneration, 512)
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for i := 0; i < 40; i++ {
				if (worker+i)%2 == 0 {
					_ = s.UpdateUsers(usersA)
				} else {
					_ = s.UpdateUsers(usersB)
				}
				_ = s.retireInvalidGenerations()
			}
		}(worker)
	}
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 40; i++ {
				snap := s.snapshot.Load()
				if snap == nil {
					continue
				}
				for _, record := range snap.byUUID {
					token := record.principal.AuthGeneration()
					if token == nil || record.principal.AuthInbound() != "vless-a" {
						t.Errorf("snapshot record missing token/inbound: %+v", record.principal)
						return
					}
					select {
					case captured <- token:
					default:
					}
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	if err := s.UpdateUsers(usersA); err != nil {
		t.Fatal(err)
	}
	_ = s.retireInvalidGenerations()
	finalRecord, ok := authRecordFor(t, s, uuidA)
	if !ok {
		t.Fatal("final A record missing")
	}
	finalToken := finalRecord.principal.AuthGeneration()
	if finalToken == nil || finalToken.Retired() || !finalRecord.principal.AuthValidForInbound("vless-a") {
		t.Fatalf("final token invalid: %v", finalToken)
	}
	close(captured)
	for token := range captured {
		if token != finalToken && !token.Retired() {
			t.Fatalf("stale token escaped final retire: %v", token)
		}
	}
	if got := s.retireInvalidGenerations(); len(got) != 0 {
		t.Fatalf("final repeat retire = %v", got)
	}
}
