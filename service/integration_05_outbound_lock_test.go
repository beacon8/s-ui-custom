package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// v77OutboundLockPause pauses the first real transaction that has just
// executed an outbound FOR UPDATE query. It is a test-only GORM query
// callback; no production hook or SQL business mutation is used.
type v77OutboundLockPause struct {
	entered <-chan int
	release func()
	remove  func()
}

func v77PauseOutboundLock(t *testing.T, db *gorm.DB, label string) *v77OutboundLockPause {
	t.Helper()
	name := fmt.Sprintf("test:v77-outbound-lock:%s:%d", label, time.Now().UnixNano())
	entered := make(chan int, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	var matched sync.Once
	if err := db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		sql := tx.Statement.SQL.String()
		upper := strings.ToUpper(sql)
		_, hasForClause := tx.Statement.Clauses["FOR"]
		if !hasForClause && !strings.Contains(upper, "FOR UPDATE") {
			return
		}
		table := tx.Statement.Table
		if table == "" && tx.Statement.Schema != nil {
			table = tx.Statement.Schema.Table
		}
		if table != "outbounds" && !strings.Contains(strings.ToLower(sql), `from "outbounds"`) {
			return
		}
		first := false
		matched.Do(func() { first = true })
		if !first {
			return
		}
		pid := -1
		sess := tx.Session(&gorm.Session{NewDB: true})
		var got int
		if err := sess.Raw("SELECT pg_backend_pid()").Scan(&got).Error; err == nil {
			pid = got
		}
		select {
		case entered <- pid:
		default:
		}
		<-releaseCh
	}); err != nil {
		t.Fatalf("register outbound lock pause callback: %v", err)
	}
	removed := false
	remove := func() {
		if !removed {
			removed = true
			_ = db.Callback().Query().Remove(name)
		}
	}
	t.Cleanup(func() {
		release()
		remove()
	})
	return &v77OutboundLockPause{entered: entered, release: release, remove: remove}
}

func v77WaitPauseEntered(t *testing.T, pause *v77OutboundLockPause, label string) int {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case pid := <-pause.entered:
		if pid <= 0 {
			t.Fatalf("%s: holder outbound lock pause could not observe a PostgreSQL backend pid", label)
		}
		return pid
	case <-timer.C:
		t.Fatalf("%s: timed out waiting for real holder transaction to lock outbound row", label)
		return 0
	}
}

func v77PGActivityEvidence(t *testing.T, pid int, label string) string {
	t.Helper()
	ctxDB := database.GetDB()
	var state, xid, assignedXID, blockers, query string
	err := ctxDB.Raw(`SELECT coalesce(state,''), coalesce(backend_xid::text,''), coalesce(pg_current_xact_id_if_assigned()::text,''), array_to_string(pg_blocking_pids(pid), ','), coalesce(query,'') FROM pg_stat_activity WHERE pid = ?`, pid).Row().Scan(&state, &xid, &assignedXID, &blockers, &query)
	if err != nil {
		t.Fatalf("%s: read pg_stat_activity for holder pid %d: %v", label, pid, err)
	}
	line := fmt.Sprintf("holder pid=%d state=%q backend_xid=%q current_xid=%q blockers=[%s] query=%q", pid, state, xid, assignedXID, blockers, strings.TrimSpace(query))
	if state != "idle in transaction" || strings.TrimSpace(blockers) != "" {
		t.Fatalf("%s: holder transaction not waiting at the pause boundary: %s", label, line)
	}
	t.Logf("%s: %s", label, line)
	return line
}

func v77WaitOutboundWaiter(t *testing.T, holderPID int, label string) outboundLockWaiter {
	t.Helper()
	waiters := outboundLockWaitBlockedBy(t, holderPID, 1, 10*time.Second)
	w := waiters[0]
	if strings.TrimSpace(w.blockers) != fmt.Sprint(holderPID) || w.waitType != "Lock" {
		t.Fatalf("%s: waiter blockers=%q wait=%s/%s, want only holder pid %d Lock", label, w.blockers, w.waitType, w.waitEvt, holderPID)
	}
	low := strings.ToLower(w.query)
	if !strings.Contains(low, `from "outbounds"`) || !strings.Contains(low, "for update") || strings.Contains(low, `from "clients"`) || strings.Contains(low, "client_idempotencies") {
		t.Fatalf("%s: waiter is blocked on unexpected SQL resource/query: %q", label, w.query)
	}
	t.Logf("%s: PG outbound-lock wait evidence holder_pid=%d waiter_pid=%d blockers=[%s] wait=%s/%s query=%q", label, holderPID, w.pid, w.blockers, w.waitType, w.waitEvt, strings.TrimSpace(w.query))
	return w
}

func v77WaitClosed(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("%s: timed out collecting executor goroutine", label)
	}
}

func v77WaitCoreStarted(t *testing.T, env *routeOutboundEnv, label string) {
	t.Helper()
	if err := env.cfg.SettingService.SetMaintenance(false); err != nil {
		t.Fatalf("%s: clear maintenance setting: %v", label, err)
	}
	if err := env.cfg.StartCore(); err != nil {
		t.Fatalf("%s: real StartCore: %v", label, err)
	}
	if corePtr == nil || !corePtr.IsRunning() {
		t.Fatalf("%s: real core did not start", label)
	}
}

func v77OutboundTagCount(t *testing.T, db *gorm.DB, tag string) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&model.Outbound{}).Where("tag = ?", tag).Count(&n).Error; err != nil {
		t.Fatalf("count outbound %q: %v", tag, err)
	}
	return n
}

func v77AssertAppliedVersion(t *testing.T, version uint64, label string) {
	t.Helper()
	res := CoreApplyResultOf(version)
	if res.Version != version || res.State != "applied" {
		t.Fatalf("%s: CoreApplyResultOf(%d) = %+v, want same version applied", label, version, res)
	}
}

func v77AssertCStream(t *testing.T, env *routeOutboundEnv, name, uuid, label string) {
	t.Helper()
	if got := routeGuardProbe(t, env.inboundPort, uuid, env.echoPort, label+"-fresh"); got != "EXIT-RG-C" {
		t.Fatalf("%s: fresh VLESS stream = %q, want EXIT-RG-C", label, got)
	}
	long := routeOutboundStreamMarker(t, env, uuid)
	line, err := routeOutboundStreamExchange(t, long, label+"-long")
	if err != nil || line != "EXIT-RG-C:"+label+"-long" {
		t.Fatalf("%s: same-client long stream = %q err=%v, want EXIT-RG-C:%s-long", label, line, err, label)
	}
	if got := routeGuardProbe(t, env.inboundPort, uuid, env.echoPort, label+"-after-long"); got != "EXIT-RG-C" {
		t.Fatalf("%s: fresh stream after long = %q, want EXIT-RG-C", label, got)
	}
}

func v77AssertManagedBaseline(t *testing.T, env *routeOutboundEnv) {
	t.Helper()
	routeGuardAssertExits(t, env.routeGuardEnv, env.clientA.UUID, env.clientB.UUID, env.bob.UUID, "EXIT-RG-A", "EXIT-RG-B", "DIRECT-ECHO")
}

func v77VLESSClientBody(t *testing.T, name, uuid string, inboundID uint, outboundID *uint) json.RawMessage {
	t.Helper()
	body := map[string]any{
		"name": name, "enable": true, "uuid": uuid,
		"config":   map[string]any{"vless": map[string]any{"name": name, "uuid": uuid, "flow": ""}},
		"inbounds": []uint{inboundID},
	}
	if outboundID != nil {
		body["outboundId"] = *outboundID
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestIntegrationV77OldSaveAPICreateLockAndRestart(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		outID := routeOutboundCreateManual(t, env, "r77-save-c", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running under maintenance")
		}
		row := routeOutboundRow(t, env.db, "r77-save-c")
		before := routeGuardSnapshotNow(t)
		payload := routeOutboundEditPayload(t, row, func(p map[string]any) { p["tag"] = "r77-save-c-renamed" })
		pause := v77PauseOutboundLock(t, env.db, "old-save-rename")

		var wg sync.WaitGroup
		allDone := make(chan struct{})
		wg.Add(1)
		go func() { wg.Wait(); close(allDone) }()
		var launchGuardOnce sync.Once
		releaseLaunchGuard := func() { launchGuardOnce.Do(func() { wg.Done() }) }
		cleanup := newOutboundLockCleanup("old Save edit + API create", allDone)
		defer cleanup.finish(t)
		defer releaseLaunchGuard()
		cleanup.release(pause.release)

		holderErr := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
			holderErr <- err
		}()
		holderPID := v77WaitPauseEntered(t, pause, "old Save edit")
		v77PGActivityEvidence(t, holderPID, "old Save edit")

		type apiOutcome struct {
			res *ClientWriteResult
			ce  *ClientResourceError
		}
		apiCh := make(chan apiOutcome, 1)
		svc := &ClientResourceService{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, ce := svc.CreateClient(v77VLESSClientBody(t, "r77-api-c", "f7700002-0001-4001-8001-000000000001", env.inbound.Id, &outID), "admin")
			apiCh <- apiOutcome{res: res, ce: ce}
		}()
		releaseLaunchGuard()
		v77WaitOutboundWaiter(t, holderPID, "API Create waiting on old Save outbound lock")
		pause.release()

		if err := outboundLockWaitResult(t, holderErr, "old Save edit completion"); err != nil {
			t.Fatalf("old Save edit failed: %v", err)
		}
		apiOut := outboundLockWaitResult(t, apiCh, "API Create completion")
		if apiOut.ce != nil || apiOut.res == nil {
			t.Fatalf("API Create after outbound lock wait = res:%v ce:%+v", apiOut.res == nil, apiOut.ce)
		}
		v77WaitClosed(t, allDone, "old Save edit + API Create")
		apiVer := clientApplyVersionString(t, apiOut.res.Apply, "pending")
		if res := CoreApplyResultOf(apiVer); res.Version != apiVer || res.State != "pending" {
			t.Fatalf("CoreApplyResultOf(api create %d) = %+v, want pending", apiVer, res)
		}
		if v77OutboundTagCount(t, env.db, "r77-save-c") != 0 || v77OutboundTagCount(t, env.db, "r77-save-c-renamed") != 1 {
			t.Fatal("old Save rename did not leave exactly the renamed outbound")
		}
		renamed := routeOutboundRow(t, env.db, "r77-save-c-renamed")
		if renamed.Id != outID || routeOutboundServerPort(t, renamed) != env.exitCPort {
			t.Fatalf("renamed outbound = %+v, want id %d exit C %d", renamed, outID, env.exitCPort)
		}
		if n := outboundLockBindingCount(t, apiOut.res.ID); n != 1 {
			t.Fatalf("API Create bindings = %d, want 1", n)
		}
		var binding model.ClientEgressBinding
		if err := env.db.Where("client_id = ?", apiOut.res.ID).First(&binding).Error; err != nil || binding.OutboundId != outID {
			t.Fatalf("API Create binding = %+v err=%v, want outbound %d", binding, err, outID)
		}
		var createdClient model.Client
		if err := env.db.First(&createdClient, apiOut.res.ID).Error; err != nil || createdClient.UUID == "" {
			t.Fatalf("created client missing: %+v err=%v", createdClient, err)
		}
		after := routeGuardSnapshotNow(t)
		if after.ClientCount != before.ClientCount+1 || after.BindingCount != before.BindingCount+1 || after.AuditCount != before.AuditCount+2 {
			t.Fatalf("after interleaving counts = client:%d binding:%d audit:%d before=%+v after=%+v", after.ClientCount, after.BindingCount, after.AuditCount, before, after)
		}

		v77WaitCoreStarted(t, env, "old Save rename + API create")
		v77AssertAppliedVersion(t, apiVer, "old Save rename + API create")
		if corePtr.ClientIdentities()[createdClient.Name] != uint64(createdClient.Id) {
			t.Fatalf("new client identity missing after core start: %+v", corePtr.ClientIdentities())
		}
		v77AssertManagedBaseline(t, env)
		v77AssertCStream(t, env, "r77-api-c", createdClient.UUID, "r77-api-c")
	})
}

func TestIntegrationV77OldReplaceAPIPatchLockAndRestart(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		outID := routeOutboundCreateManual(t, env, "r77-repl", env.exitAPort, "rg-user-a", "rg-pass-a", true)
		svc := &ClientResourceService{}
		created, ce := svc.CreateClient(v77VLESSClientBody(t, "r77-patch-client", "f7700001-0001-4001-8001-000000000001", env.inbound.Id, nil), "admin")
		if ce != nil || created == nil {
			t.Fatalf("create unbound patch client = %+v ce=%+v", created, ce)
		}
		var patchClient model.Client
		if err := env.db.First(&patchClient, created.ID).Error; err != nil || patchClient.UUID == "" {
			t.Fatalf("load patch client: %+v err=%v", patchClient, err)
		}
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running under maintenance")
		}
		before := routeGuardSnapshotNow(t)

		pause := v77PauseOutboundLock(t, env.db, "old-replace")
		var wg sync.WaitGroup
		allDone := make(chan struct{})
		wg.Add(1)
		go func() { wg.Wait(); close(allDone) }()
		var launchGuardOnce sync.Once
		releaseLaunchGuard := func() { launchGuardOnce.Do(func() { wg.Done() }) }
		cleanup := newOutboundLockCleanup("old Replace + API Patch", allDone)
		defer cleanup.finish(t)
		defer releaseLaunchGuard()
		cleanup.release(pause.release)

		replaceCh := make(chan struct {
			res *ReplaceOutboundsResult
			err error
		}, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
				Tag: "r77-repl", Server: "127.0.0.1", ServerPort: uint16(env.exitCPort), Username: "rg-user-c", Password: "rg-pass-c",
			}})
			replaceCh <- struct {
				res *ReplaceOutboundsResult
				err error
			}{res: res, err: err}
		}()
		holderPID := v77WaitPauseEntered(t, pause, "old ReplaceServers")
		v77PGActivityEvidence(t, holderPID, "old ReplaceServers")

		type patchOutcome struct {
			res *ClientWriteResult
			ce  *ClientResourceError
		}
		patchCh := make(chan patchOutcome, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, ce := svc.PatchClient(patchClient.Id, json.RawMessage(fmt.Sprintf(`{"outboundId":%d,"remark":"r77-repl-pat"}`, outID)), "admin")
			patchCh <- patchOutcome{res: res, ce: ce}
		}()
		releaseLaunchGuard()
		v77WaitOutboundWaiter(t, holderPID, "API Patch waiting on old Replace outbound lock")
		pause.release()

		replOut := outboundLockWaitResult(t, replaceCh, "old ReplaceServers completion")
		if replOut.err != nil || replOut.res == nil || replOut.res.Saved != 1 {
			t.Fatalf("old ReplaceServers = res:%+v err=%v", replOut.res, replOut.err)
		}
		patchOut := outboundLockWaitResult(t, patchCh, "API Patch completion")
		if patchOut.ce != nil || patchOut.res == nil {
			t.Fatalf("API Patch after outbound lock wait = res:%v ce:%+v", patchOut.res == nil, patchOut.ce)
		}
		v77WaitClosed(t, allDone, "old ReplaceServers + API Patch")
		patchVer := clientApplyVersionString(t, patchOut.res.Apply, "pending")
		if res := CoreApplyResultOf(patchVer); res.Version != patchVer || res.State != "pending" {
			t.Fatalf("CoreApplyResultOf(patch %d) = %+v, want pending", patchVer, res)
		}
		replRow := routeOutboundRow(t, env.db, "r77-repl")
		if replRow.Id != outID || routeOutboundServerPort(t, replRow) != env.exitCPort {
			t.Fatalf("old Replace final outbound = %+v, want id %d exit C %d", replRow, outID, env.exitCPort)
		}
		if n := outboundLockBindingCount(t, patchClient.Id); n != 1 {
			t.Fatalf("API Patch bindings = %d, want 1", n)
		}
		var binding model.ClientEgressBinding
		if err := env.db.Where("client_id = ?", patchClient.Id).First(&binding).Error; err != nil || binding.OutboundId != outID {
			t.Fatalf("patch binding = %+v err=%v, want %d", binding, err, outID)
		}
		after := routeGuardSnapshotNow(t)
		if after.BindingCount != before.BindingCount+1 || after.AuditCount < before.AuditCount+2 {
			t.Fatalf("replace/patch persistence counts unexpected: before=%+v after=%+v", before, after)
		}

		v77WaitCoreStarted(t, env, "old Replace + API patch")
		v77AssertAppliedVersion(t, patchVer, "old Replace + API patch")
		if corePtr.ClientIdentities()[patchClient.Name] != uint64(patchClient.Id) {
			t.Fatalf("patched client identity missing: %+v", corePtr.ClientIdentities())
		}
		v77AssertManagedBaseline(t, env)
		v77AssertCStream(t, env, patchClient.Name, patchClient.UUID, "r77-patch")
	})
}

func v77ReverseAPILockOldSaveBody(t *testing.T, kind string) {
	env := outboundLockSetupPG(t)
	prevLU := atomic.SwapInt64(&LastUpdate, 123)
	t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
	tag := "r77-reverse-" + kind
	outID := routeOutboundCreateManual(t, env, tag, env.exitCPort, "rg-user-c", "rg-pass-c", true)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running under maintenance")
	}
	row := routeOutboundRow(t, env.db, tag)
	before := routeGuardSnapshotNow(t)
	beforeClients := before.ClientCount
	beforeBindings := before.BindingCount
	beforeAudit := before.AuditCount
	beforeVersion := before.ApplyVersion
	atomic.StoreInt64(&LastUpdate, 100)
	beforeLU := int64(100)

	pause := v77PauseOutboundLock(t, env.db, "reverse-api-"+kind)
	var wg sync.WaitGroup
	allDone := make(chan struct{})
	wg.Add(1)
	go func() { wg.Wait(); close(allDone) }()
	var launchGuardOnce sync.Once
	releaseLaunchGuard := func() { launchGuardOnce.Do(func() { wg.Done() }) }
	cleanup := newOutboundLockCleanup("reverse API lock + old Save "+kind, allDone)
	defer cleanup.finish(t)
	defer releaseLaunchGuard()
	cleanup.release(pause.release)

	type apiOutcome struct {
		res *ClientWriteResult
		ce  *ClientResourceError
	}
	apiCh := make(chan apiOutcome, 1)
	svc := &ClientResourceService{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		res, ce := svc.CreateClient(v77VLESSClientBody(t, "r77-reverse-client-"+kind, "f7700003-0001-4001-8001-00000000000"+map[string]string{"direct": "1", "delete": "2"}[kind], env.inbound.Id, &outID), "admin")
		apiCh <- apiOutcome{res: res, ce: ce}
	}()
	holderPID := v77WaitPauseEntered(t, pause, "API Create holder "+kind)
	v77PGActivityEvidence(t, holderPID, "API Create holder "+kind)

	var oldPayload []byte
	var oldAct string
	if kind == "direct" {
		oldAct = "edit"
		oldPayload = routeOutboundEditPayload(t, row, func(p map[string]any) { p["type"] = "direct" })
	} else {
		oldAct = "del"
		oldPayload, _ = json.Marshal(tag)
	}
	oldErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := env.cfg.Save("outbounds", oldAct, oldPayload, "", "admin", "panel.example")
		oldErrCh <- err
	}()
	releaseLaunchGuard()
	v77WaitOutboundWaiter(t, holderPID, "old Save "+kind+" waiting on API outbound lock")
	pause.release()

	apiOut := outboundLockWaitResult(t, apiCh, "API Create completion "+kind)
	if apiOut.ce != nil || apiOut.res == nil {
		t.Fatalf("reverse API Create (%s) = res:%v ce:%+v", kind, apiOut.res == nil, apiOut.ce)
	}
	oldErr := outboundLockWaitResult(t, oldErrCh, "old Save "+kind+" completion")
	if oldErr == nil || !strings.Contains(strings.ToLower(oldErr.Error()), "exclusively bound") {
		t.Fatalf("old Save %s after API binding = %v, want exclusively-bound rejection", kind, oldErr)
	}
	v77WaitClosed(t, allDone, "reverse API Create + old Save "+kind)

	apiVer := clientApplyVersionString(t, apiOut.res.Apply, "pending")
	if res := CoreApplyResultOf(apiVer); res.Version != apiVer || res.State != "pending" {
		t.Fatalf("CoreApplyResultOf(reverse %s %d) = %+v, want pending", kind, apiVer, res)
	}
	rowAfter := routeOutboundRow(t, env.db, tag)
	if rowAfter.Id != outID || rowAfter.Type != "socks" {
		t.Fatalf("reverse %s mutated outbound: %+v", kind, rowAfter)
	}
	if n := v77OutboundTagCount(t, env.db, tag); n != 1 {
		t.Fatalf("reverse %s outbound count=%d, want 1", kind, n)
	}
	var binding model.ClientEgressBinding
	if err := env.db.Where("client_id = ?", apiOut.res.ID).First(&binding).Error; err != nil || binding.OutboundId != outID {
		t.Fatalf("reverse %s binding=%+v err=%v", kind, binding, err)
	}
	after := routeGuardSnapshotNow(t)
	if after.ClientCount != beforeClients+1 || after.BindingCount != beforeBindings+1 || after.AuditCount != beforeAudit+1 {
		t.Fatalf("reverse %s changed unexpected records: before=%+v after=%+v", kind, before, after)
	}
	if after.ApplyVersion != beforeVersion+1 {
		t.Fatalf("reverse %s apply version=%d, want %d", kind, beforeVersion+1, after.ApplyVersion)
	}
	if atomic.LoadInt64(&LastUpdate) <= beforeLU {
		t.Fatalf("reverse %s LastUpdate did not advance from %d", kind, beforeLU)
	}
	var created model.Client
	if err := env.db.First(&created, apiOut.res.ID).Error; err != nil || created.UUID == "" {
		t.Fatalf("reverse %s created client missing: %+v err=%v", kind, created, err)
	}

	v77WaitCoreStarted(t, env, "reverse "+kind)
	v77AssertAppliedVersion(t, apiVer, "reverse "+kind)
	if corePtr.ClientIdentities()[created.Name] != uint64(created.Id) {
		t.Fatalf("reverse %s identity missing: %+v", kind, corePtr.ClientIdentities())
	}
	v77AssertManagedBaseline(t, env)
	v77AssertCStream(t, env, created.Name, created.UUID, "r77-reverse-"+kind)
}

func TestIntegrationV77ReverseAPILockRejectsOldSaveDirectAndDelete(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		for _, kind := range []string{"direct", "delete"} {
			kind := kind
			t.Run(kind, func(t *testing.T) {
				v77ReverseAPILockOldSaveBody(t, kind)
			})
		}
	})
}

func v77VLESSConfigUUID(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var cfg map[string]map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("decode batch client config: %v", err)
	}
	uuid, _ := cfg["vless"]["uuid"].(string)
	if uuid == "" {
		t.Fatalf("batch client config lacks vless uuid: %s", raw)
	}
	return uuid
}

func TestIntegrationV77OldSaveBatchCreateLockAndReplayRestart(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		outID := routeOutboundCreateManual(t, env, "r77-batch-out", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		if err := env.cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running under maintenance")
		}
		row := routeOutboundRow(t, env.db, "r77-batch-out")
		before := routeGuardSnapshotNow(t)
		payload := routeOutboundEditPayload(t, row, func(p map[string]any) { p["tag"] = "r77-batch-renamed" })
		body := batchApplyJSON(t, map[string]any{
			"action": "create",
			"params": map[string]any{"items": []map[string]any{
				{"name": "r77-batch-bound", "enable": true, "inbounds": []uint{env.inbound.Id}, "outboundId": outID,
					"config": map[string]any{"vless": map[string]any{"name": "r77-batch-bound", "uuid": "f77b0001-0001-4001-8001-000000000001", "flow": ""}}},
				{"name": "r77-batch-plain", "enable": true, "inbounds": []uint{env.inbound.Id},
					"config": map[string]any{"vless": map[string]any{"name": "r77-batch-plain", "uuid": "f77b0001-0001-4001-8001-000000000002", "flow": ""}}},
			}},
		})
		const batchKey = "v77-old-save-batch-key"
		pause := v77PauseOutboundLock(t, env.db, "old-save-batch")
		var wg sync.WaitGroup
		allDone := make(chan struct{})
		wg.Add(1)
		go func() { wg.Wait(); close(allDone) }()
		var launchGuardOnce sync.Once
		releaseLaunchGuard := func() { launchGuardOnce.Do(func() { wg.Done() }) }
		cleanup := newOutboundLockCleanup("old Save + batch create", allDone)
		defer cleanup.finish(t)
		defer releaseLaunchGuard()
		cleanup.release(pause.release)

		holderErr := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
			holderErr <- err
		}()
		holderPID := v77WaitPauseEntered(t, pause, "old Save batch rename")
		v77PGActivityEvidence(t, holderPID, "old Save batch rename")

		type batchOutcome struct {
			res *ClientBatchResult
			ce  *ClientResourceError
		}
		batchCh := make(chan batchOutcome, 1)
		svc := &ClientResourceService{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, ce := svc.ClientBatch(body, "admin", batchKey)
			batchCh <- batchOutcome{res: res, ce: ce}
		}()
		releaseLaunchGuard()
		v77WaitOutboundWaiter(t, holderPID, "API batch create waiting on old Save outbound lock")
		pause.release()

		if err := outboundLockWaitResult(t, holderErr, "old Save batch rename completion"); err != nil {
			t.Fatalf("old Save batch rename failed: %v", err)
		}
		batchOut := outboundLockWaitResult(t, batchCh, "API batch create completion")
		if batchOut.ce != nil || batchOut.res == nil {
			t.Fatalf("batch create after lock wait = res:%v ce:%+v", batchOut.res == nil, batchOut.ce)
		}
		v77WaitClosed(t, allDone, "old Save + batch create")
		if batchOut.res.Matched != 2 || batchOut.res.Changed != 2 {
			t.Fatalf("batch create result = %+v, want 2/2", batchOut.res)
		}
		batchVer := clientApplyVersionString(t, batchOut.res.Apply, "pending")
		if res := CoreApplyResultOf(batchVer); res.Version != batchVer || res.State != "pending" {
			t.Fatalf("CoreApplyResultOf(batch %d) = %+v, want pending", batchVer, res)
		}
		if v77OutboundTagCount(t, env.db, "r77-batch-out") != 0 || v77OutboundTagCount(t, env.db, "r77-batch-renamed") != 1 {
			t.Fatal("old Save batch rename left wrong outbound tags")
		}
		var clients []model.Client
		if err := env.db.Where("name IN ?", []string{"r77-batch-bound", "r77-batch-plain"}).Order("id ASC").Find(&clients).Error; err != nil || len(clients) != 2 {
			t.Fatalf("batch clients = %d err=%v", len(clients), err)
		}
		if n := outboundLockBindingCount(t, clients[0].Id); n != 1 {
			t.Fatalf("batch bound client binding count=%d", n)
		}
		var idemCount int64
		env.db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", batchKey).Count(&idemCount)
		if idemCount != 1 {
			t.Fatalf("batch idempotency rows=%d, want 1", idemCount)
		}
		stateAfter := batchApplyState(t, env.db)
		auditAfter := clientApplyAuditCount(t, env.db, "create", "r77-batch-")
		if auditAfter != 1 {
			t.Fatalf("batch create audit count=%d, want 1", auditAfter)
		}

		// Same key + same body replay must not duplicate business or advance version.
		replayRes, replayCe := svc.ClientBatch(body, "admin", batchKey)
		if replayCe != nil || replayRes == nil {
			t.Fatalf("batch replay = res:%v ce:%+v", replayRes, replayCe)
		}
		replayVer := clientApplyVersionString(t, replayRes.Apply, "pending")
		if replayRes.Matched != batchOut.res.Matched || replayRes.Changed != batchOut.res.Changed || replayVer != batchVer {
			t.Fatalf("batch replay result=%+v ver=%d, want original %+v ver=%d", replayRes, replayVer, batchOut.res, batchVer)
		}
		var clientsAfterReplay int64
		env.db.Model(&model.Client{}).Where("name IN ?", []string{"r77-batch-bound", "r77-batch-plain"}).Count(&clientsAfterReplay)
		var idemAfter int64
		env.db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", batchKey).Count(&idemAfter)
		stateReplay := batchApplyState(t, env.db)
		if clientsAfterReplay != 2 || idemAfter != 1 || clientApplyAuditCount(t, env.db, "create", "r77-batch-") != 1 || stateReplay.Version != stateAfter.Version || len(stateReplay.Pending) != len(stateAfter.Pending) {
			t.Fatalf("batch replay duplicated business/state: clients=%d idem=%d state=%+v before=%+v after=%+v", clientsAfterReplay, idemAfter, stateReplay, stateAfter, batchOut.res)
		}
		after := routeGuardSnapshotNow(t)
		if after.ClientCount != before.ClientCount+2 || after.BindingCount != before.BindingCount+1 {
			t.Fatalf("batch interleaving counts unexpected: before=%+v after=%+v", before, after)
		}

		v77WaitCoreStarted(t, env, "old Save batch create")
		v77AssertAppliedVersion(t, batchVer, "old Save batch create")
		if corePtr.ClientIdentities()[clients[0].Name] != uint64(clients[0].Id) || corePtr.ClientIdentities()[clients[1].Name] != uint64(clients[1].Id) {
			t.Fatalf("batch identities missing: %+v", corePtr.ClientIdentities())
		}
		v77AssertManagedBaseline(t, env)
		v77AssertCStream(t, env, clients[0].Name, v77VLESSConfigUUID(t, clients[0].Config), "r77-batch-bound")
		if got := routeGuardProbe(t, env.inboundPort, v77VLESSConfigUUID(t, clients[1].Config), env.echoPort, "r77-batch-plain"); got != "DIRECT-ECHO" {
			t.Fatalf("batch plain client route=%q, want DIRECT-ECHO", got)
		}
	})
}

func TestIntegrationV77RunningCoreLockWaitRejectsRouteWritePreservesBox(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		outID := routeOutboundCreateManual(t, env, "r77-run-out", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		row := routeOutboundRow(t, env.db, "r77-run-out")
		boxBefore := corePtr.GetInstance()
		aLong := routeOutboundStreamMarker(t, env, env.clientA.UUID)
		bLong := routeOutboundStreamMarker(t, env, env.clientB.UUID)
		bobLong := routeGuardOpenBobLongStream(t, env.routeGuardEnv)
		before := routeGuardSnapshotNow(t)
		payload := routeOutboundEditPayload(t, row, func(p map[string]any) { p["tag"] = "r77-run-renamed" })
		pause := v77PauseOutboundLock(t, env.db, "running-old-save")
		var wg sync.WaitGroup
		allDone := make(chan struct{})
		wg.Add(1)
		go func() { wg.Wait(); close(allDone) }()
		var launchGuardOnce sync.Once
		releaseLaunchGuard := func() { launchGuardOnce.Do(func() { wg.Done() }) }
		cleanup := newOutboundLockCleanup("running core old Save + API create", allDone)
		defer cleanup.finish(t)
		defer releaseLaunchGuard()
		cleanup.release(pause.release)

		holderErr := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
			holderErr <- err
		}()
		holderPID := v77WaitPauseEntered(t, pause, "running old Save edit")
		v77PGActivityEvidence(t, holderPID, "running old Save edit")

		type apiOutcome struct {
			res *ClientWriteResult
			ce  *ClientResourceError
		}
		apiCh := make(chan apiOutcome, 1)
		svc := &ClientResourceService{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, ce := svc.CreateClient(v77VLESSClientBody(t, "r77-run-client", "f7700004-0001-4001-8001-000000000001", env.inbound.Id, &outID), "admin")
			apiCh <- apiOutcome{res: res, ce: ce}
		}()
		releaseLaunchGuard()
		v77WaitOutboundWaiter(t, holderPID, "running API Create waiting on old Save outbound lock")
		pause.release()

		if err := outboundLockWaitResult(t, holderErr, "running old Save edit completion"); err != nil {
			t.Fatalf("running old Save unbound edit failed: %v", err)
		}
		apiOut := outboundLockWaitResult(t, apiCh, "running API Create completion")
		if apiOut.ce == nil || apiOut.res != nil || apiOut.ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running API Create after lock wait = res:%+v ce:%+v, want DEPENDENCY_UNAVAILABLE", apiOut.res, apiOut.ce)
		}
		v77WaitClosed(t, allDone, "running old Save + API Create")
		if corePtr.GetInstance() != boxBefore || !corePtr.IsRunning() {
			t.Fatal("rejected running route write replaced/stopped current Box")
		}
		if v77OutboundTagCount(t, env.db, "r77-run-out") != 0 || v77OutboundTagCount(t, env.db, "r77-run-renamed") != 1 {
			t.Fatal("old Save unbound rename did not persist expected tag")
		}
		var clientCount int64
		env.db.Model(&model.Client{}).Where("name = ?", "r77-run-client").Count(&clientCount)
		if clientCount != 0 {
			t.Fatal("rejected running API Create left a client row")
		}
		var bindingCount int64
		env.db.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", outID).Count(&bindingCount)
		if bindingCount != 0 {
			t.Fatal("rejected running API Create left an outbound binding")
		}
		after := routeGuardSnapshotNow(t)
		if after.ClientCount != before.ClientCount || after.BindingCount != before.BindingCount || after.ApplyVersion != before.ApplyVersion+1 {
			t.Fatalf("running rejection unexpected business/version change: before=%+v after=%+v", before, after)
		}
		if got, err := routeOutboundTryMarker(t, env, env.clientA.UUID); err != nil || got != "EXIT-RG-A" {
			t.Fatalf("A fresh stream after running rejection = %q err=%v", got, err)
		}
		if line, err := routeOutboundStreamExchange(t, aLong, "after-running-reject-a"); err != nil || line != "EXIT-RG-A:after-running-reject-a" {
			t.Fatalf("A long stream after running rejection = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bLong, "after-running-reject-b"); err != nil || line != "EXIT-RG-B:after-running-reject-b" {
			t.Fatalf("B long stream after running rejection = %q err=%v", line, err)
		}
		if line, err := routeOutboundStreamExchange(t, bobLong, "after-running-reject-bob"); err != nil || line != "after-running-reject-bob!" {
			t.Fatalf("Bob long stream after running rejection = %q err=%v", line, err)
		}
		v77AssertManagedBaseline(t, env)
	})
}

func TestIntegrationV77StartCoreDuringRouteWriteTryLock(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		outID := routeOutboundCreateManual(t, env, "r77-trylock-out", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		if err := env.cfg.StopCore(); err != nil {
			t.Fatalf("StopCore: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("core still running after StopCore")
		}
		previousCommit := clientResourceCommit
		commitEntered := make(chan struct{}, 1)
		releaseCommit := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCommit) }) }
		t.Cleanup(func() {
			release()
			clientResourceCommit = previousCommit
		})
		clientResourceCommit = func(tx *gorm.DB) error {
			select {
			case commitEntered <- struct{}{}:
			default:
			}
			<-releaseCommit
			return tx.Commit().Error
		}

		svc := &ClientResourceService{}
		type outcome struct {
			res *ClientWriteResult
			ce  *ClientResourceError
		}
		doneCh := make(chan outcome, 1)
		taskDone := make(chan struct{})
		cleanup := newOutboundLockCleanup("API route guard vs StartCore", taskDone)
		defer cleanup.finish(t)
		cleanup.release(release)
		go func() {
			defer close(taskDone)
			res, ce := svc.CreateClient(v77VLESSClientBody(t, "r77-trylock-client", "f7700005-0001-4001-8001-000000000001", env.inbound.Id, &outID), "admin")
			doneCh <- outcome{res: res, ce: ce}
		}()
		timer := time.NewTimer(10 * time.Second)
		select {
		case <-commitEntered:
			timer.Stop()
		case <-timer.C:
			t.Fatalf("API route write did not reach commit seam")
		}
		if lifecycleMu.TryLock() {
			lifecycleMu.Unlock()
			t.Fatal("route write did not hold lifecycleMu before commit")
		}
		if err := env.cfg.StartCore(); err != nil {
			t.Fatalf("StartCore while lifecycle busy returned error: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("StartCore started core while route writer held lifecycleMu")
		}
		release()
		out := outboundLockWaitResult(t, doneCh, "route write commit after StartCore TryLock")
		if out.ce != nil || out.res == nil {
			t.Fatalf("route write commit = res:%v ce:%+v", out.res == nil, out.ce)
		}
		ver := clientApplyVersionString(t, out.res.Apply, "pending")
		v77WaitClosed(t, taskDone, "route write after release")
		v77WaitCoreStarted(t, env, "StartCore after route write")
		v77AssertAppliedVersion(t, ver, "StartCore after route write")
		var created model.Client
		if err := env.db.First(&created, out.res.ID).Error; err != nil || created.UUID == "" {
			t.Fatalf("trylock created client missing: %+v err=%v", created, err)
		}
		if corePtr.ClientIdentities()[created.Name] != uint64(created.Id) {
			t.Fatalf("trylock identity missing: %+v", corePtr.ClientIdentities())
		}
		v77AssertManagedBaseline(t, env)
		v77AssertCStream(t, env, created.Name, created.UUID, "r77-trylock")
	})
}
