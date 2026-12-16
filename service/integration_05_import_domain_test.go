package service

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
)

const (
	importDomainPrefix       = "IMP"
	importDomainClientName   = "IMP-001"
	importDomainOutboundTag  = "out-IMP-001"
	importDomainIdemKey      = "import-domain-key"
	importDomainOldExitTag   = "old-exit"
	importDomainMarkerC      = "EXIT-RG-C"
	importDomainMarkerA      = "EXIT-RG-A"
	importDomainMarkerB      = "EXIT-RG-B"
	importDomainMarkerDirect = "DIRECT-ECHO"
)

type importDomainOutcome struct {
	side string // import|old
	res  *ImportResult
	ierr *ImportError
	err  error
}

func (o importDomainOutcome) success() bool {
	if o.side == "import" {
		return o.err == nil && o.ierr == nil && o.res != nil
	}
	return o.err == nil
}

func (o importDomainOutcome) detail() string {
	parts := []string{"side=" + o.side, fmt.Sprintf("success=%v", o.success())}
	if o.err != nil {
		parts = append(parts, fmt.Sprintf("old_err_present=true old_err_len=%d", len(o.err.Error())))
	}
	if o.ierr != nil {
		parts = append(parts, fmt.Sprintf("import_code=%s import_msg_len=%d", o.ierr.Code, len(o.ierr.Message)))
	}
	if o.res != nil {
		parts = append(parts, "result={"+importSafetySafeResultSummary(o.res)+"}")
	}
	return strings.Join(parts, " ")
}

func importDomainSetup(t *testing.T) *routeOutboundEnv {
	t.Helper()
	env := outboundLockSetupPG(t)
	importSafetySetLastUpdate(t)
	routeOutboundCreateManual(t, env, importDomainOldExitTag, env.exitCPort, "rg-user-c", "rg-pass-c", true)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("enter maintenance: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running under maintenance")
	}
	return env
}

func importDomainSetupImplicit(t *testing.T) *routeOutboundEnv {
	t.Helper()
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	importSafetySetLastUpdate(t)
	prevApply := applyImportCore
	applyImportCore = nil
	t.Cleanup(func() { applyImportCore = prevApply })
	db, inbound, inboundPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
	cfg := &ConfigService{}
	if err := cfg.SetMaintenance(true); err != nil {
		t.Fatalf("enter maintenance: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running under maintenance")
	}
	if _, err := cfg.Save("config", "edit", routeDomainPayloadUnsetFinal(t), "", "admin", "panel.example"); err != nil {
		t.Fatalf("save route.final unset: %v", err)
	}
	exitCPort, hitsC := routeOutboundStartExit(t, importDomainMarkerC, "rg-user-c", "rg-pass-c")
	echoPort := iv2StartEcho(t)
	env := &routeOutboundEnv{
		routeGuardEnv: &routeGuardEnv{
			db: db, inbound: inbound, inboundPort: inboundPort, echoPort: echoPort, cfg: cfg,
		},
		exitCPort: exitCPort, hitsC: hitsC,
	}
	env.bob = saveVLESSClientNew(t, "imp-domain-bob", "b8b8b8b8-b8b8-48b8-88b8-b8b8b8b8b888", []uint{inbound.Id})
	env.bobEchoPort = echoPort
	return env
}

func importDomainRequest(env *routeOutboundEnv) *ImportRequest {
	return iv2ImportRequest(env.inbound.Id, importDomainPrefix,
		fmt.Sprintf("127.0.0.1:%d:rg-user-c:rg-pass-c", env.exitCPort))
}

func importDomainOldConfigOp(env *routeOutboundEnv, payload json.RawMessage) func() importDomainOutcome {
	return func() importDomainOutcome {
		_, err := env.cfg.Save("config", "edit", payload, "", "admin", "panel.example")
		return importDomainOutcome{side: "old", err: err}
	}
}

func importDomainOldDeleteOp(env *routeOutboundEnv, tag string) func() importDomainOutcome {
	payload, _ := json.Marshal(tag)
	return func() importDomainOutcome {
		_, err := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
		return importDomainOutcome{side: "old", err: err}
	}
}

func importDomainOp(env *routeOutboundEnv, req *ImportRequest, idemKey string) func() importDomainOutcome {
	return func() importDomainOutcome {
		res, ierr := (&ImportService{}).Import(req, "admin", idemKey, "panel.example")
		return importDomainOutcome{side: "import", res: res, ierr: ierr}
	}
}

func importDomainStartOp(wg *sync.WaitGroup, fn func() importDomainOutcome) <-chan importDomainOutcome {
	ch := make(chan importDomainOutcome, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- fn()
	}()
	return ch
}

func importDomainWaitPause(t *testing.T, p *routeDomainPause, label string) int {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case pid := <-p.entered:
		if pid <= 0 {
			t.Fatalf("%s: pause did not observe a real PostgreSQL backend pid", label)
		}
		t.Logf("IMPORT_DOMAIN_PAUSE=%s holder_pid=%d holder_sql=%q", label, pid, strings.TrimSpace(p.sqlText()))
		return pid
	case <-timer.C:
		t.Fatalf("%s: timed out waiting for real production write pause", label)
		return 0
	}
}

// importDomainRace pauses one real production transaction after its write and
// races the peer operation against strict PG Lock/advisory waiter evidence.
// The peer is released if it completes first; otherwise the holder is released
// only after the wait evidence is captured.
func importDomainRace(t *testing.T, label string, pause *routeDomainPause, holderFn, peerFn func() importDomainOutcome, observeMid func()) (
	holder, peer importDomainOutcome, peerWhilePaused bool, waitEv *routeDomainWaitEvidence, pausedPID int, raceErrs []string) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(1)
	allDone := make(chan struct{})
	go func() { wg.Wait(); close(allDone) }()
	var launchOnce sync.Once
	releaseLaunch := func() { launchOnce.Do(func() { wg.Done() }) }
	cleanup := newOutboundLockCleanup(label, allDone)
	defer cleanup.finish(t)
	defer releaseLaunch()
	cleanup.release(pause.release)

	holderCh := importDomainStartOp(&wg, holderFn)
	holderPID := importDomainWaitPause(t, pause, label)
	pausedPID = holderPID
	routeDomainHolderActivity(t, holderPID, label)
	peerCh := importDomainStartOp(&wg, peerFn)
	releaseLaunch()

	var peerOut *importDomainOutcome
	deadline := time.Now().Add(12 * time.Second)
	for {
		select {
		case out := <-peerCh:
			peerWhilePaused = true
			peerOut = &out
			t.Logf("IMPORT_DOMAIN_PEER_COMPLETED_WHILE_HOLDER_PAUSED=true case=%s outcome={%s}", label, out.detail())
			goto collect
		default:
		}
		ev, err := routeDomainObserveWait(holderPID)
		if err != nil {
			raceErrs = append(raceErrs, fmt.Sprintf("observe PG route advisory wait: %v", err))
			break
		}
		if ev != nil {
			waitEv = ev
			t.Logf("IMPORT_DOMAIN_WAITER case=%s waiter_pid=%d wait=%s/%s blockers=[%s] waiter_mode=%s waiter_xid=%q waiter_xmin=%q query=%q key=(%d,%d,sub=%d,db=%d) holder_pid=%d holder_mode=%s holder_state=%q holder_xid=%q holder_xmin=%q holder_key=(%d,%d,sub=%d,db=%d)",
				label, ev.WaiterPID, ev.WaiterWaitType, ev.WaiterWaitEvt, ev.WaiterBlockers, ev.WaiterMode, ev.WaiterXID, ev.WaiterXmin, strings.TrimSpace(ev.WaiterQuery),
				ev.WaiterClassID, ev.WaiterObjID, ev.WaiterObjSub, ev.WaiterDBOID,
				ev.HolderPID, ev.HolderMode, ev.HolderState, ev.HolderXID, ev.HolderXmin,
				ev.HolderClassID, ev.HolderObjID, ev.HolderObjSub, ev.HolderDBOID)
			break
		}
		if time.Now().After(deadline) {
			raceErrs = append(raceErrs, fmt.Sprintf("peer neither completed nor waited on PG route lock (%d,%d) while holder pid=%d paused for 12s", routeDomainLockNamespace, routeDomainLockKey, holderPID))
			break
		}
		runtime.Gosched()
	}
collect:
	if observeMid != nil {
		observeMid()
	}
	pause.release()
	holder = outboundLockWaitResult(t, holderCh, label+" holder completion")
	if peerOut == nil {
		peer = outboundLockWaitResult(t, peerCh, label+" peer completion")
	} else {
		peer = *peerOut
	}
	v77WaitClosed(t, allDone, label+" operations")
	pause.remove()
	t.Logf("IMPORT_DOMAIN_OUTCOME case=%s holder={%s} peer={%s} peer_while_holder_paused=%v", label, holder.detail(), peer.detail(), peerWhilePaused)
	return holder, peer, peerWhilePaused, waitEv, pausedPID, raceErrs
}

func importDomainValidateWait(label string, pausedPID int, ev *routeDomainWaitEvidence, wantHolderMode, wantWaiterMode, wantWaiterSQL string, exclusiveWaiter bool) []string {
	var errs []string
	if ev == nil {
		return []string{"missing PG route lock wait evidence"}
	}
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Sprintf(format, args...))
		}
	}
	check(ev.HolderPID == pausedPID, "holder pid=%d want paused pid=%d", ev.HolderPID, pausedPID)
	check(ev.HolderState == "idle in transaction", "holder state=%q want idle in transaction", ev.HolderState)
	check(ev.HolderXID != "", "holder backend_xid empty")
	check(ev.HolderBlockers == "", "holder blockers=[%s] want none", ev.HolderBlockers)
	check(ev.HolderMode == wantHolderMode, "holder mode=%q want %q", ev.HolderMode, wantHolderMode)
	check(ev.HolderClassID == routeDomainLockNamespace && ev.HolderObjID == routeDomainLockKey && ev.HolderObjSub == 2,
		"holder lock key=(%d,%d,sub=%d) want (%d,%d,sub=2)", ev.HolderClassID, ev.HolderObjID, ev.HolderObjSub, routeDomainLockNamespace, routeDomainLockKey)
	check(ev.HolderDBOID > 0, "holder database oid=%d", ev.HolderDBOID)
	check(ev.WaiterRows == 1, "waiter rows=%d want exactly one", ev.WaiterRows)
	check(ev.WaiterPID > 0 && ev.WaiterPID != pausedPID, "waiter pid=%d must differ from holder pid=%d", ev.WaiterPID, pausedPID)
	check(ev.WaiterBlockers == strconv.Itoa(pausedPID), "waiter blockers=[%s] want single holder pid [%s]", ev.WaiterBlockers, strconv.Itoa(pausedPID))
	check(ev.WaiterWaitType == "Lock", "waiter wait_event_type=%q want Lock", ev.WaiterWaitType)
	check(ev.WaiterWaitEvt == "advisory", "waiter wait_event=%q want advisory", ev.WaiterWaitEvt)
	check(ev.WaiterMode == wantWaiterMode, "waiter mode=%q want %q", ev.WaiterMode, wantWaiterMode)
	check(strings.Contains(ev.WaiterQuery, wantWaiterSQL), "waiter SQL %q missing %q", ev.WaiterQuery, wantWaiterSQL)
	if exclusiveWaiter {
		check(!strings.Contains(ev.WaiterQuery, "pg_advisory_xact_lock_shared"), "exclusive waiter SQL %q unexpectedly calls shared lock", ev.WaiterQuery)
	}
	check(ev.WaiterClassID == routeDomainLockNamespace && ev.WaiterObjID == routeDomainLockKey && ev.WaiterObjSub == 2,
		"waiter lock key=(%d,%d,sub=%d) want (%d,%d,sub=2)", ev.WaiterClassID, ev.WaiterObjID, ev.WaiterObjSub, routeDomainLockNamespace, routeDomainLockKey)
	check(ev.WaiterDBOID == ev.HolderDBOID, "waiter db oid=%d want holder db oid=%d", ev.WaiterDBOID, ev.HolderDBOID)
	return errs
}

func importDomainLogWaitProof(t *testing.T, label string, ev *routeDomainWaitEvidence) {
	t.Helper()
	t.Logf("IMPORT_DOMAIN_WAIT_PROOF=PASS label=%s holder_pid=%d waiter_pid=%d holder_mode=%s waiter_mode=%s holder_xid=%q waiter_xid=%q waiter_xmin=%q blockers=[%s] key=(%d,%d,sub=%d,db=%d) waiter_sql=%q",
		label, ev.HolderPID, ev.WaiterPID, ev.HolderMode, ev.WaiterMode, ev.HolderXID, ev.WaiterXID, ev.WaiterXmin,
		ev.WaiterBlockers, ev.WaiterClassID, ev.WaiterObjID, ev.WaiterObjSub, ev.WaiterDBOID, strings.TrimSpace(ev.WaiterQuery))
}

func importDomainState(t *testing.T, env *routeOutboundEnv) (uint64, int, uint64) {
	t.Helper()
	state, err := loadCoreApplyStateTx(env.db, false)
	if err != nil {
		t.Fatalf("load core apply state: %v", err)
	}
	return state.Version, len(state.Pending), state.Applied
}

func importDomainSnapshotLog(t *testing.T, label string, before, now importSafetySnapshot) {
	t.Helper()
	t.Logf("IMPORT_DOMAIN_SNAPSHOT label=%s %s", label, importSafetySnapshotDiff(before, now))
}

func importDomainLoadOutbound(t *testing.T, env *routeOutboundEnv, tag string) (model.Outbound, bool) {
	t.Helper()
	var row model.Outbound
	if err := env.db.Where("tag = ?", tag).Limit(1).Find(&row).Error; err != nil {
		t.Fatalf("load outbound %q: %v", tag, err)
	}
	return row, row.Id != 0
}

func importDomainBindingForClient(t *testing.T, env *routeOutboundEnv, clientID uint) (model.ClientEgressBinding, bool) {
	t.Helper()
	var rows []model.ClientEgressBinding
	if err := env.db.Where("client_id = ?", clientID).Find(&rows).Error; err != nil {
		t.Fatalf("load binding for client %d: %v", clientID, err)
	}
	if len(rows) == 0 {
		return model.ClientEgressBinding{}, false
	}
	if len(rows) > 1 {
		t.Fatalf("client %d has %d exclusive bindings", clientID, len(rows))
	}
	return rows[0], true
}

func importDomainVLESSProbeUUID(t *testing.T, row model.Client) string {
	t.Helper()
	var cfg map[string]map[string]any
	if err := json.Unmarshal(row.Config, &cfg); err != nil {
		t.Fatalf("decode imported client config: %v", err)
	}
	uuid, _ := cfg["vless"]["uuid"].(string)
	if strings.TrimSpace(uuid) == "" {
		t.Fatalf("imported client %q has no vless uuid", row.Name)
	}
	return uuid
}

func importDomainAssertStartedApplied(t *testing.T, env *routeOutboundEnv, targetVersion uint64, label string) {
	t.Helper()
	if corePtr == nil || !corePtr.IsRunning() {
		t.Fatalf("%s: real core not running after StartCore", label)
	}
	state, err := loadCoreApplyStateTx(env.db, false)
	if err != nil {
		t.Fatalf("%s: read core apply state after StartCore failed", label)
	}
	if state.Version != targetVersion || len(state.Pending) != 0 || state.Applied != targetVersion {
		t.Errorf("%s: StartCore settled version=%d pending=%d applied=%d want version=%d pending=0 applied=%d",
			label, state.Version, len(state.Pending), state.Applied, targetVersion, targetVersion)
	}
	result := CoreApplyResultOf(targetVersion)
	if result.State != "applied" {
		t.Errorf("%s: CoreApplyResultOf(%d) state=%q want applied", label, targetVersion, result.State)
	}
	t.Logf("IMPORT_DOMAIN_START_APPLIED label=%s core_running=true version=%d pending=%d applied=%d target_version=%d result_state=%q",
		label, state.Version, len(state.Pending), state.Applied, targetVersion, result.State)
}

func importDomainVerifyReplay(t *testing.T, label string, env *routeOutboundEnv, req *ImportRequest, first *ImportResult) {
	t.Helper()
	if first == nil || !first.Valid || len(first.Items) != 1 || first.BatchID == "" {
		t.Fatalf("%s replay setup first result invalid: %s", label, importSafetySafeResultSummary(first))
	}
	beforeSnap := importSafetySnapshotNow(t, env.db)
	verBefore, pendBefore, appliedBefore := importDomainState(t, env)
	var batchBefore model.ImportBatch
	if err := env.db.Where("batch_id = ?", first.BatchID).First(&batchBefore).Error; err != nil {
		t.Fatalf("%s replay batch lookup failed", label)
	}
	clientBefore, clientOK := routeDomainLoadClientByName(t, env.db, importDomainClientName)
	outboundBefore, outboundOK := importDomainLoadOutbound(t, env, importDomainOutboundTag)
	bindingBefore, bindingOK := importDomainBindingForClient(t, env, first.Items[0].ClientID)
	var groupBefore model.SubscriptionGroup
	if err := env.db.Where("sub_id = ?", first.GroupSubscription.SubscriptionID).Limit(1).Find(&groupBefore).Error; err != nil {
		t.Fatalf("%s replay group lookup failed", label)
	}
	var memberBefore model.SubscriptionMember
	if err := env.db.Where("sub_id = ?", first.Items[0].SubscriptionID).Limit(1).Find(&memberBefore).Error; err != nil {
		t.Fatalf("%s replay member lookup failed", label)
	}
	if !clientOK || !outboundOK || !bindingOK || clientBefore.Id != first.Items[0].ClientID ||
		bindingBefore.OutboundId != outboundBefore.Id || groupBefore.Id == 0 || memberBefore.Id == 0 {
		t.Fatalf("%s replay fixture identities invalid before replay", label)
	}

	replayRes, replayErr := (&ImportService{}).Import(req, "admin", importDomainIdemKey, "panel.example")
	if replayErr != nil || replayRes == nil || !replayRes.Replayed || replayRes.BatchID != first.BatchID {
		t.Fatalf("%s replay failed: result={%s} err={%s}", label, importSafetySafeResultSummary(replayRes), importSafetySafeErrorSummary(replayErr))
	}
	clientStable := len(replayRes.Items) == 1 && replayRes.Items[0].ClientID == first.Items[0].ClientID &&
		replayRes.Items[0].ClientName == first.Items[0].ClientName && replayRes.Items[0].OutboundTag == first.Items[0].OutboundTag
	groupIdentityStable := replayRes.GroupSubscription.SubscriptionID == first.GroupSubscription.SubscriptionID && groupBefore.Id != 0
	memberIdentityStable := len(replayRes.Items) == 1 && replayRes.Items[0].SubscriptionID == first.Items[0].SubscriptionID &&
		memberBefore.Id != 0
	if !clientStable || !groupIdentityStable || !memberIdentityStable {
		t.Fatalf("%s replay stable identity mismatch clientStable=%v outboundIdentityStable=%v groupIdentityStable=%v memberIdentityStable=%v",
			label, clientStable, len(replayRes.Items) == 1 && replayRes.Items[0].OutboundTag == importDomainOutboundTag, groupIdentityStable, memberIdentityStable)
	}
	afterSnap := importSafetySnapshotNow(t, env.db)
	stateStable := beforeSnap == afterSnap
	verAfter, pendAfter, appliedAfter := importDomainState(t, env)
	versionStable := verAfter == verBefore && pendAfter == pendBefore && appliedAfter == appliedBefore
	var batchAfter model.ImportBatch
	if err := env.db.Where("batch_id = ?", first.BatchID).First(&batchAfter).Error; err != nil {
		t.Fatalf("%s replay batch re-lookup failed", label)
	}
	batchStatusStable := batchAfter.Status == batchBefore.Status && batchAfter.Count == batchBefore.Count
	var groupAfter model.SubscriptionGroup
	if err := env.db.Where("sub_id = ?", first.GroupSubscription.SubscriptionID).Limit(1).Find(&groupAfter).Error; err != nil {
		t.Fatalf("%s replay group re-lookup failed", label)
	}
	var memberAfter model.SubscriptionMember
	if err := env.db.Where("sub_id = ?", first.Items[0].SubscriptionID).Limit(1).Find(&memberAfter).Error; err != nil {
		t.Fatalf("%s replay member re-lookup failed", label)
	}
	clientAfter, clientAfterOK := routeDomainLoadClientByName(t, env.db, importDomainClientName)
	outboundAfter, outboundAfterOK := importDomainLoadOutbound(t, env, importDomainOutboundTag)
	bindingAfter, bindingAfterOK := importDomainBindingForClient(t, env, first.Items[0].ClientID)
	bindingStable := clientAfterOK && outboundAfterOK && bindingAfterOK && clientAfter.Id == clientBefore.Id &&
		outboundAfter.Id == outboundBefore.Id && bindingAfter.OutboundId == bindingBefore.OutboundId && bindingAfter.OutboundId == outboundAfter.Id
	groupStable := groupAfter.Id == groupBefore.Id && groupAfter.SubID == groupBefore.SubID && groupAfter.Name == groupBefore.Name
	memberStable := memberAfter.Id == memberBefore.Id && memberAfter.SubID == memberBefore.SubID && memberAfter.ClientId == memberBefore.ClientId
	auditStable := beforeSnap.Changes == afterSnap.Changes && beforeSnap.Batches == afterSnap.Batches
	if !stateStable || !versionStable || !batchStatusStable || !bindingStable || !groupStable || !memberStable || !auditStable {
		t.Fatalf("%s replay stability failed state=%v version=%v pending=%v batch_status=%v binding=%v group=%v member=%v audit=%v",
			label, stateStable, versionStable, pendAfter == pendBefore, batchStatusStable, bindingStable, groupStable, memberStable, auditStable)
	}
	importSafetyAssertUnchanged(t, label+" replay snapshot", beforeSnap, afterSnap)
	importSafetyAssertGuardFree(t, label+" replay")
	t.Logf("IMPORT_DOMAIN_REPLAY_STABLE label=%s replayed=true client_id=%d outbound_id=%d group_row_id=%d member_row_id=%d batch_status=%q state_stable=true audit_stable=true version_stable=true pending_stable=true binding_stable=true group_stable=true member_stable=true",
		label, clientAfter.Id, outboundAfter.Id, groupAfter.Id, memberAfter.Id, batchAfter.Status)
}

func importDomainProbeCore(t *testing.T, env *routeOutboundEnv, imported model.Client, checkBaseline bool, targetVersion uint64) {
	t.Helper()
	if err := routeDomainStartCore(t, env); err != nil {
		t.Fatalf("real StartCore: %v", err)
	}
	importDomainAssertStartedApplied(t, env, targetVersion, "import-success")
	identities := corePtr.ClientIdentities()
	if got := identities[imported.Name]; got != uint64(imported.Id) {
		t.Errorf("imported identity %s=%d want %d (all=%v)", imported.Name, got, imported.Id, identities)
	}
	uuid := importDomainVLESSProbeUUID(t, imported)
	if got := routeGuardProbe(t, env.inboundPort, uuid, env.echoPort, "import-domain-imported"); got != importDomainMarkerC {
		t.Errorf("imported client probe=%q want %q", got, importDomainMarkerC)
	}
	if checkBaseline {
		if env.bob.UUID != "" {
			if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "import-domain-bob"); got != importDomainMarkerDirect {
				t.Errorf("unbound Bob probe=%q want %q", got, importDomainMarkerDirect)
			}
		}
		if env.clientA.UUID != "" {
			if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "import-domain-a"); got != importDomainMarkerA {
				t.Errorf("ordinary A probe=%q want %q", got, importDomainMarkerA)
			}
		}
		if env.clientB.UUID != "" {
			if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "import-domain-b"); got != importDomainMarkerB {
				t.Errorf("ordinary B probe=%q want %q", got, importDomainMarkerB)
			}
		}
	}
	t.Logf("IMPORT_DOMAIN_CORE_PROBE imported=%s clientID=%d exit=%q baseline_checked=%v identities=%v",
		imported.Name, imported.Id, importDomainMarkerC, checkBaseline, identities)
}

func importDomainProbeOldConfigCore(t *testing.T, env *routeOutboundEnv, targetVersion uint64) {
	t.Helper()
	if err := routeDomainStartCore(t, env); err != nil {
		t.Fatalf("real StartCore after old-config winner: %v", err)
	}
	importDomainAssertStartedApplied(t, env, targetVersion, "old-config-winner")
	identities := corePtr.ClientIdentities()
	if _, exists := identities[importDomainClientName]; exists {
		t.Errorf("rejected import identity unexpectedly present: %v", identities)
	}
	if env.bob.UUID != "" {
		if got := routeGuardProbe(t, env.inboundPort, env.bob.UUID, env.echoPort, "import-domain-old-bob"); got != importDomainMarkerDirect {
			t.Errorf("old-winner Bob probe=%q want %q", got, importDomainMarkerDirect)
		}
	}
	if env.clientA.UUID != "" {
		if got := routeGuardProbe(t, env.inboundPort, env.clientA.UUID, env.echoPort, "import-domain-old-a"); got != importDomainMarkerA {
			t.Errorf("old-winner A probe=%q want %q", got, importDomainMarkerA)
		}
	}
	if env.clientB.UUID != "" {
		if got := routeGuardProbe(t, env.inboundPort, env.clientB.UUID, env.echoPort, "import-domain-old-b"); got != importDomainMarkerB {
			t.Errorf("old-winner B probe=%q want %q", got, importDomainMarkerB)
		}
	}
	t.Logf("IMPORT_DOMAIN_CORE_PROBE_OLD_WINNER no_imported_identity=true bob=%q identities=%v", importDomainMarkerDirect, identities)
}

func importDomainAssertImportSuccessState(t *testing.T, label string, env *routeOutboundEnv, res *ImportResult, before, after importSafetySnapshot) model.Client {
	t.Helper()
	if res == nil || !res.Valid || res.Replayed || res.Count != 1 || len(res.Items) != 1 {
		t.Fatalf("%s invalid import result: %s", label, importSafetySafeResultSummary(res))
	}
	item := res.Items[0]
	if item.ClientName != importDomainClientName || item.OutboundTag != importDomainOutboundTag || item.ClientID == 0 {
		t.Fatalf("%s import item name=%q tag=%q clientID=%d subscriptionIDPresent=%v linkPresent=%v; want name/tag %s/%s", label, item.ClientName, item.OutboundTag, item.ClientID, item.SubscriptionID != "", item.SubscriptionLink != "", importDomainClientName, importDomainOutboundTag)
	}
	if after.Clients != before.Clients+1 || after.Outbounds != before.Outbounds+1 || after.Bindings != before.Bindings+1 ||
		after.Batches != before.Batches+1 || after.Changes != before.Changes+1 || after.Groups != before.Groups+1 ||
		after.Members != before.Members+1 || after.ClientInbounds != before.ClientInbounds+1 || after.Usages != before.Usages+1 {
		t.Fatalf("%s import deltas mismatch: %s", label, importSafetySnapshotDiff(before, after))
	}
	client, exists := routeDomainLoadClientByName(t, env.db, importDomainClientName)
	if !exists || client.Id != item.ClientID {
		t.Fatalf("%s imported client missing/mismatched: exists=%v id=%d want %d", label, exists, client.Id, item.ClientID)
	}
	outbound, exists := importDomainLoadOutbound(t, env, importDomainOutboundTag)
	if !exists {
		t.Fatalf("%s imported outbound %q missing", label, importDomainOutboundTag)
	}
	binding, exists := importDomainBindingForClient(t, env, client.Id)
	if !exists || binding.OutboundId != outbound.Id {
		t.Fatalf("%s imported binding client_id=%d outbound_id=%d exists=%v want outbound %d", label, binding.ClientId, binding.OutboundId, exists, outbound.Id)
	}
	var batch model.ImportBatch
	if err := env.db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
		t.Fatalf("%s imported batch missing", label)
	}
	if batch.Count != 1 || batch.Actor != "admin" {
		t.Fatalf("%s imported batch = count:%d actor:%q", label, batch.Count, batch.Actor)
	}
	return client
}

func TestIntegrationV05ImportDomainOldConfigWinsBeforeBinding(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := importDomainSetup(t)
		oldPayload := routeDomainPayloadManualRule(t, importDomainClientName, importDomainOldExitTag)
		req := importDomainRequest(env)
		before := importSafetySnapshotNow(t, env.db)
		verBefore, pendBefore, _ := importDomainState(t, env)

		pause := routeDomainPauseAfter(t, env.db, "create", "outbounds", "import-before-bindings")
		var midSnap importSafetySnapshot
		midCaptured := false
		observeMid := func() {
			midSnap = importSafetySnapshotNow(t, env.db)
			midCaptured = true
			importDomainSnapshotLog(t, "old-config-first-mid", before, midSnap)
		}
		holder, peer, peerWhilePaused, waitEv, _, raceErrs := importDomainRace(t, "old-config-first",
			pause, importDomainOp(env, req, importDomainIdemKey), importDomainOldConfigOp(env, oldPayload), observeMid)
		if !midCaptured {
			t.Errorf("mid snapshot not captured for old-config-first")
		}
		if waitEv != nil {
			t.Errorf("old-config peer unexpectedly blocked on route lock: waiter_pid=%d holder_pid=%d", waitEv.WaiterPID, waitEv.HolderPID)
		}
		for _, e := range raceErrs {
			t.Errorf("race observation: %s", e)
		}
		if !peerWhilePaused {
			t.Errorf("old config did not complete while import was paused before CreateImportBindings")
		}
		if holder.success() {
			t.Errorf("import should reject after old config win, got %s", holder.detail())
		}
		if holder.ierr == nil || holder.ierr.Code != "DB_ERROR" {
			t.Errorf("import failure = %s want DB_ERROR after route recheck", importSafetySafeErrorSummary(holder.ierr))
		}
		if !peer.success() {
			t.Errorf("old config should commit first, got %s", peer.detail())
		}
		if holder.res != nil {
			t.Errorf("failed import returned result: %s", importSafetySafeResultSummary(holder.res))
		}
		after := importSafetySnapshotNow(t, env.db)
		verAfter, pendAfter, _ := importDomainState(t, env)
		importDomainSnapshotLog(t, "old-config-wins", before, after)
		if !midCaptured || midSnap.ConfigValue == before.ConfigValue || midSnap.Clients != before.Clients || midSnap.Outbounds != before.Outbounds || midSnap.Bindings != before.Bindings {
			t.Errorf("mid state after old config commit before import release unexpected: captured=%v diff=%s", midCaptured, importSafetySnapshotDiff(before, midSnap))
		}
		importSafetyAssertUnchanged(t, "old-config mid vs final import rollback", midSnap, after)
		if verAfter != verBefore+1 || pendAfter != pendBefore+1 {
			t.Errorf("watermark after race version=%d pending=%d want version=%d pending=%d", verAfter, pendAfter, verBefore+1, pendBefore+1)
		}
		if after.Clients != before.Clients || after.Outbounds != before.Outbounds || after.Bindings != before.Bindings ||
			after.Batches != before.Batches || after.Groups != before.Groups || after.Members != before.Members ||
			after.ClientInbounds != before.ClientInbounds || after.Usages != before.Usages {
			t.Errorf("failed import left residue: %s", importSafetySnapshotDiff(before, after))
		}
		if after.Changes != before.Changes+1 || !after.ConfigFound || after.ConfigValue == before.ConfigValue {
			t.Errorf("old config commit mismatched: %s", importSafetySnapshotDiff(before, after))
		}
		if _, exists := routeDomainLoadClientByName(t, env.db, importDomainClientName); exists {
			t.Errorf("failed import left client %s", importDomainClientName)
		}
		if _, exists := importDomainLoadOutbound(t, env, importDomainOutboundTag); exists {
			t.Errorf("failed import left outbound %s", importDomainOutboundTag)
		}
		if _, exists := importDomainLoadOutbound(t, env, importDomainOldExitTag); !exists {
			t.Errorf("existing old-exit outbound missing")
		}
		client, exists := routeDomainLoadClientByName(t, env.db, importDomainClientName)
		if exists {
			if b, bound := importDomainBindingForClient(t, env, client.Id); bound {
				t.Errorf("failed import left binding client_id=%d outbound_id=%d", b.ClientId, b.OutboundId)
			}
		}
		_, rules := routeDomainStoredRoute(t, env.db)
		if !routeDomainRuleExists(rules, "route", importDomainOldExitTag, importDomainClientName) {
			t.Errorf("old config manual rule was not persisted")
		}
		var batchCount int64
		if err := env.db.Model(&model.ImportBatch{}).Count(&batchCount).Error; err != nil {
			t.Fatal(err)
		}
		if batchCount != before.Batches {
			t.Errorf("failed import left %d batch rows want %d", batchCount, before.Batches)
		}
		importSafetyAssertGuardFree(t, "old-config-wins")
		importDomainProbeOldConfigCore(t, env, verAfter)
	})
}

func TestIntegrationV05ImportDomainSharedLockBlocksOldConfig(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := importDomainSetup(t)
		oldPayload := routeDomainPayloadManualRule(t, importDomainClientName, importDomainOldExitTag)
		req := importDomainRequest(env)
		before := importSafetySnapshotNow(t, env.db)
		verBefore, pendBefore, _ := importDomainState(t, env)

		pause := routeDomainPauseAfter(t, env.db, "create", "client_egress_bindings", "import-shared-lock")
		var midSnap importSafetySnapshot
		midCaptured := false
		observeMid := func() {
			midSnap = importSafetySnapshotNow(t, env.db)
			midCaptured = true
			importDomainSnapshotLog(t, "import-shared-first-mid", before, midSnap)
		}
		holder, peer, peerWhilePaused, waitEv, pausedPID, raceErrs := importDomainRace(t, "import-shared-first",
			pause, importDomainOp(env, req, importDomainIdemKey), importDomainOldConfigOp(env, oldPayload), observeMid)
		if !midCaptured {
			t.Errorf("mid snapshot not captured for import-shared-first")
		}
		if peerWhilePaused {
			t.Errorf("old config completed while import held the shared route lock")
		}
		for _, e := range raceErrs {
			t.Errorf("race observation: %s", e)
		}
		var proofErrs []string
		if waitEv == nil {
			proofErrs = append(proofErrs, "missing PG route lock wait evidence")
		} else {
			proofErrs = importDomainValidateWait("import-shared-first", pausedPID, waitEv, "ShareLock", "ExclusiveLock", "pg_advisory_xact_lock", true)
			if len(proofErrs) == 0 {
				importDomainLogWaitProof(t, "import-shared-first", waitEv)
			}
		}
		for _, pe := range proofErrs {
			t.Errorf("wait proof: %s", pe)
		}
		if !holder.success() {
			t.Fatalf("import holder failed: %s", holder.detail())
		}
		if peer.success() {
			t.Errorf("old config should reject after import bound target; got success")
		}
		if !routeDomainContainsAll(peer.err, []string{"manual rule", "targets client", importDomainClientName, importDomainOutboundTag}) {
			t.Errorf("old config rejection present=%v len=%d; want manual-rule bound-client error", peer.err != nil, func() int {
				if peer.err == nil {
					return 0
				}
				return len(peer.err.Error())
			}())
		}
		after := importSafetySnapshotNow(t, env.db)
		verAfter, pendAfter, _ := importDomainState(t, env)
		importDomainSnapshotLog(t, "import-shared-first", before, after)
		importSafetyAssertUnchanged(t, "import-shared-first mid wait vs initial", before, midSnap)
		if verAfter != verBefore+1 || pendAfter != pendBefore+1 {
			t.Errorf("watermark version=%d pending=%d want version=%d pending=%d", verAfter, pendAfter, verBefore+1, pendBefore+1)
		}
		if after.ConfigFound != before.ConfigFound || after.ConfigValue != before.ConfigValue {
			t.Errorf("old config rejection changed stored config: %s", importSafetySnapshotDiff(before, after))
		}
		imported := importDomainAssertImportSuccessState(t, "import-shared-first", env, holder.res, before, after)
		_, rules := routeDomainStoredRoute(t, env.db)
		if routeDomainRuleExists(rules, "route", importDomainOldExitTag, importDomainClientName) {
			t.Errorf("rejected old manual rule was persisted")
		}
		var batchCount int64
		if err := env.db.Model(&model.ImportBatch{}).Count(&batchCount).Error; err != nil {
			t.Fatal(err)
		}
		if batchCount != before.Batches+1 {
			t.Errorf("import batch rows=%d want %d", batchCount, before.Batches+1)
		}
		importSafetyAssertGuardFree(t, "import-shared-first")

		// Same-key replay must return stable identities without adding writes.
		importDomainVerifyReplay(t, "import-shared-first", env, req, holder.res)
		if holder.res.Core.ApplyVersion != verAfter {
			t.Errorf("import apply version=%d want race watermark=%d", holder.res.Core.ApplyVersion, verAfter)
		}
		importDomainProbeCore(t, env, imported, true, verAfter)
	})
}

func TestIntegrationV05ImportDomainOldExclusiveBlocksImport(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := importDomainSetup(t)
		oldPayload := routeDomainPayloadManualRule(t, importDomainClientName, importDomainOldExitTag)
		req := importDomainRequest(env)
		before := importSafetySnapshotNow(t, env.db)
		verBefore, pendBefore, _ := importDomainState(t, env)

		pause := routeDomainPauseAfter(t, env.db, "update", "settings", "old-config-exclusive")
		var midSnap importSafetySnapshot
		midCaptured := false
		observeMid := func() {
			midSnap = importSafetySnapshotNow(t, env.db)
			midCaptured = true
			importDomainSnapshotLog(t, "old-config-exclusive-mid", before, midSnap)
		}
		holder, peer, peerWhilePaused, waitEv, pausedPID, raceErrs := importDomainRace(t, "old-config-exclusive",
			pause, importDomainOldConfigOp(env, oldPayload), importDomainOp(env, req, importDomainIdemKey), observeMid)
		if !midCaptured {
			t.Errorf("mid snapshot not captured for old-config-exclusive")
		}
		if peerWhilePaused {
			t.Errorf("import completed while old config held the exclusive route lock")
		}
		for _, e := range raceErrs {
			t.Errorf("race observation: %s", e)
		}
		var proofErrs []string
		if waitEv == nil {
			proofErrs = append(proofErrs, "missing PG route lock wait evidence")
		} else {
			proofErrs = importDomainValidateWait("old-config-exclusive", pausedPID, waitEv, "ExclusiveLock", "ShareLock", "pg_advisory_xact_lock_shared", false)
			if len(proofErrs) == 0 {
				importDomainLogWaitProof(t, "old-config-exclusive", waitEv)
			}
		}
		for _, pe := range proofErrs {
			t.Errorf("wait proof: %s", pe)
		}
		if !holder.success() {
			t.Fatalf("old config holder failed: %s", holder.detail())
		}
		if peer.success() {
			t.Errorf("import should reject after old exclusive config commit")
		}
		if peer.ierr == nil || peer.ierr.Code != "DB_ERROR" {
			t.Errorf("import rejection = %s want DB_ERROR", importSafetySafeErrorSummary(peer.ierr))
		}
		if peer.res != nil {
			t.Errorf("rejected import returned result: %s", importSafetySafeResultSummary(peer.res))
		}
		after := importSafetySnapshotNow(t, env.db)
		verAfter, pendAfter, _ := importDomainState(t, env)
		importDomainSnapshotLog(t, "old-config-exclusive", before, after)
		importSafetyAssertUnchanged(t, "old-config-exclusive mid wait vs initial", before, midSnap)
		if verAfter != verBefore+1 || pendAfter != pendBefore+1 {
			t.Errorf("watermark version=%d pending=%d want version=%d pending=%d", verAfter, pendAfter, verBefore+1, pendBefore+1)
		}
		if after.Clients != before.Clients || after.Outbounds != before.Outbounds || after.Bindings != before.Bindings ||
			after.Batches != before.Batches || after.Groups != before.Groups || after.Members != before.Members ||
			after.ClientInbounds != before.ClientInbounds || after.Usages != before.Usages {
			t.Errorf("failed import left residue: %s", importSafetySnapshotDiff(before, after))
		}
		if after.Changes != before.Changes+1 || !after.ConfigFound || after.ConfigValue == before.ConfigValue {
			t.Errorf("old config commit mismatched: %s", importSafetySnapshotDiff(before, after))
		}
		if _, exists := routeDomainLoadClientByName(t, env.db, importDomainClientName); exists {
			t.Errorf("failed import left client %s", importDomainClientName)
		}
		if _, exists := importDomainLoadOutbound(t, env, importDomainOutboundTag); exists {
			t.Errorf("failed import left outbound %s", importDomainOutboundTag)
		}
		_, rules := routeDomainStoredRoute(t, env.db)
		if !routeDomainRuleExists(rules, "route", importDomainOldExitTag, importDomainClientName) {
			t.Errorf("old config manual rule was not persisted")
		}
		var batchCount int64
		if err := env.db.Model(&model.ImportBatch{}).Count(&batchCount).Error; err != nil {
			t.Fatal(err)
		}
		if batchCount != before.Batches {
			t.Errorf("failed import left %d batch rows want %d", batchCount, before.Batches)
		}
		importSafetyAssertGuardFree(t, "old-config-exclusive")
		importDomainProbeOldConfigCore(t, env, verAfter)
	})
}

func TestIntegrationV05ImportDomainDeleteFirstDefaultInterleave(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := importDomainSetupImplicit(t)
		req := importDomainRequest(env)
		before := importSafetySnapshotNow(t, env.db)
		verBefore, pendBefore, _ := importDomainState(t, env)

		pause := routeDomainPauseAfter(t, env.db, "create", "client_egress_bindings", "import-vs-delete-default")
		var midSnap importSafetySnapshot
		midCaptured := false
		observeMid := func() {
			midSnap = importSafetySnapshotNow(t, env.db)
			midCaptured = true
			importDomainSnapshotLog(t, "import-vs-delete-default-mid", before, midSnap)
		}
		holder, peer, peerWhilePaused, waitEv, pausedPID, raceErrs := importDomainRace(t, "import-vs-delete-default",
			pause, importDomainOp(env, req, importDomainIdemKey), importDomainOldDeleteOp(env, "direct"), observeMid)
		if !midCaptured {
			t.Errorf("mid snapshot not captured for import-vs-delete-default")
		}
		if peerWhilePaused {
			t.Errorf("old outbound delete completed while import held the shared route lock")
		}
		for _, e := range raceErrs {
			t.Errorf("race observation: %s", e)
		}
		var proofErrs []string
		if waitEv == nil {
			proofErrs = append(proofErrs, "missing PG route lock wait evidence")
		} else {
			proofErrs = importDomainValidateWait("import-vs-delete-default", pausedPID, waitEv, "ShareLock", "ExclusiveLock", "pg_advisory_xact_lock", true)
			if len(proofErrs) == 0 {
				importDomainLogWaitProof(t, "import-vs-delete-default", waitEv)
			}
		}
		for _, pe := range proofErrs {
			t.Errorf("wait proof: %s", pe)
		}
		if !holder.success() {
			t.Fatalf("import holder failed: %s", holder.detail())
		}
		if peer.success() {
			t.Errorf("old delete of first unbound default should reject once imported outbound is bound")
		}
		if !routeDomainContainsAll(peer.err, []string{"implicitly shared default", importDomainOutboundTag, importDomainClientName}) {
			t.Errorf("old delete rejection present=%v len=%d; want implicit-default bound-client error", peer.err != nil, func() int {
				if peer.err == nil {
					return 0
				}
				return len(peer.err.Error())
			}())
		}
		after := importSafetySnapshotNow(t, env.db)
		verAfter, pendAfter, _ := importDomainState(t, env)
		importDomainSnapshotLog(t, "import-vs-delete-default", before, after)
		importSafetyAssertUnchanged(t, "import-vs-delete-default mid wait vs initial", before, midSnap)
		if verAfter != verBefore+1 || pendAfter != pendBefore+1 {
			t.Errorf("watermark version=%d pending=%d want version=%d pending=%d", verAfter, pendAfter, verBefore+1, pendBefore+1)
		}
		imported := importDomainAssertImportSuccessState(t, "import-vs-delete-default", env, holder.res, before, after)
		if n := v77OutboundTagCount(t, env.db, "direct"); n != 1 {
			t.Errorf("rejected delete changed direct outbound count=%d want 1", n)
		}
		final, rules := routeDomainStoredRoute(t, env.db)
		if final != "" {
			t.Errorf("rejected delete changed route.final=%q want unset", final)
		}
		if routeDomainRuleExists(rules, "route", importDomainOldExitTag, importDomainClientName) {
			t.Errorf("unexpected old manual rule present")
		}
		importDomainVerifyReplay(t, "import-vs-delete-default", env, req, holder.res)
		importSafetyAssertGuardFree(t, "import-vs-delete-default")
		importDomainProbeCore(t, env, imported, true, verAfter)
	})
}

func TestIntegrationV05ImportDomainMissingConfigExclusiveLock(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := importDomainSetup(t)
		oldPayload := routeDomainPayloadManualRule(t, importDomainClientName, importDomainOldExitTag)
		if err := env.db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatalf("remove config row for missing-config fixture: %v", err)
		}
		if _, exists := routeDomainStoredRouteMaybe(t, env); exists {
			t.Fatal("config row still exists after fixture deletion")
		}
		req := importDomainRequest(env)
		before := importSafetySnapshotNow(t, env.db)
		if before.ConfigFound {
			t.Fatal("fixture config unexpectedly found")
		}
		verBefore, pendBefore, _ := importDomainState(t, env)

		pause := routeDomainPauseAfter(t, env.db, "create", "client_egress_bindings", "import-missing-config-exclusive")
		var midSnap importSafetySnapshot
		midCaptured := false
		observeMid := func() {
			midSnap = importSafetySnapshotNow(t, env.db)
			midCaptured = true
			importDomainSnapshotLog(t, "import-missing-config-exclusive-mid", before, midSnap)
		}
		holder, peer, peerWhilePaused, waitEv, pausedPID, raceErrs := importDomainRace(t, "import-missing-config-exclusive",
			pause, importDomainOp(env, req, importDomainIdemKey), importDomainOldConfigOp(env, oldPayload), observeMid)
		if !midCaptured {
			t.Errorf("mid snapshot not captured for import-missing-config-exclusive")
		}
		if peerWhilePaused {
			t.Errorf("old config completed while import held the exclusive route lock for missing config")
		}
		for _, e := range raceErrs {
			t.Errorf("race observation: %s", e)
		}
		var proofErrs []string
		if waitEv == nil {
			proofErrs = append(proofErrs, "missing PG route lock wait evidence")
		} else {
			proofErrs = importDomainValidateWait("import-missing-config-exclusive", pausedPID, waitEv, "ExclusiveLock", "ExclusiveLock", "pg_advisory_xact_lock", true)
			if len(proofErrs) == 0 {
				importDomainLogWaitProof(t, "import-missing-config-exclusive", waitEv)
			}
		}
		for _, pe := range proofErrs {
			t.Errorf("wait proof: %s", pe)
		}
		if !holder.success() {
			t.Fatalf("import missing-config holder failed: %s", holder.detail())
		}
		if peer.success() {
			t.Errorf("old config should reject after import bound client and created config")
		}
		if !routeDomainContainsAll(peer.err, []string{"manual rule", "targets client", importDomainClientName, importDomainOutboundTag}) {
			t.Errorf("old config rejection present=%v len=%d; want manual-rule bound-client error", peer.err != nil, func() int {
				if peer.err == nil {
					return 0
				}
				return len(peer.err.Error())
			}())
		}
		after := importSafetySnapshotNow(t, env.db)
		verAfter, pendAfter, _ := importDomainState(t, env)
		importDomainSnapshotLog(t, "import-missing-config-exclusive", before, after)
		importSafetyAssertUnchanged(t, "import-missing-config-exclusive mid wait vs initial", before, midSnap)
		if verAfter != verBefore+1 || pendAfter != pendBefore+1 {
			t.Errorf("watermark version=%d pending=%d want version=%d pending=%d", verAfter, pendAfter, verBefore+1, pendBefore+1)
		}
		if !after.ConfigFound {
			t.Errorf("import missing-config did not initialize config row: %s", importSafetySnapshotDiff(before, after))
		}
		imported := importDomainAssertImportSuccessState(t, "import-missing-config-exclusive", env, holder.res, before, after)
		_, rules := routeDomainStoredRoute(t, env.db)
		if routeDomainRuleExists(rules, "route", importDomainOldExitTag, importDomainClientName) {
			t.Errorf("rejected old manual rule overwrote initialized config")
		}
		importDomainVerifyReplay(t, "import-missing-config-exclusive", env, req, holder.res)
		importSafetyAssertGuardFree(t, "import-missing-config-exclusive")
		importDomainProbeCore(t, env, imported, true, verAfter)
	})
}

func routeDomainStoredRouteMaybe(t *testing.T, env *routeOutboundEnv) (string, bool) {
	t.Helper()
	final, _ := routeDomainStoredRoute(t, env.db)
	var count int64
	if err := env.db.Model(&model.Setting{}).Where("key = ?", "config").Count(&count).Error; err != nil {
		t.Fatalf("count config row: %v", err)
	}
	return final, count != 0
}
