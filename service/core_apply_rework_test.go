package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func TestCoreApplyRegisterConcurrentFirstRowAndOrdering(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := applyTestDB(t)
		prevCore := corePtr
		corePtr = nil
		t.Cleanup(func() { corePtr = prevCore })

		countStateRows := func() int64 {
			var count int64
			if err := db.Model(&model.Setting{}).Where("key = ?", coreApplyStateKey).Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			return count
		}
		type regResult struct {
			handle CoreApplyHandle
			err    error
		}
		startBlockedRegistration := func() (chan regResult, chan struct{}) {
			result := make(chan regResult, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				tx := db.Begin()
				if tx.Error != nil {
					result <- regResult{err: tx.Error}
					return
				}
				h, err := RegisterCoreApplyTx(tx, CoreApplyRequest{IdentityChanged: true})
				if err != nil {
					tx.Rollback()
					result <- regResult{err: err}
					return
				}
				if err := tx.Commit().Error; err != nil {
					result <- regResult{err: err}
					return
				}
				result <- regResult{handle: h}
			}()
			return result, done
		}

		// Phase 1: two transactions start with no state row. One must block in
		// registration until the first commits, then take version 2. Both tasks
		// and a single state row must be present.
		txA := db.Begin()
		if txA.Error != nil {
			t.Fatal(txA.Error)
		}
		hA, err := RegisterCoreApplyTx(txA, CoreApplyRequest{IdentityChanged: true})
		if err != nil {
			t.Fatalf("register first: %v", err)
		}
		if hA.Version != 1 {
			t.Fatalf("first version = %d, want 1", hA.Version)
		}
		resB, doneB := startBlockedRegistration()
		select {
		case got := <-resB:
			txA.Rollback()
			t.Fatalf("second registration returned before first commit: %+v", got)
		case <-time.After(150 * time.Millisecond):
		}
		if err := txA.Commit().Error; err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-resB:
			if got.err != nil {
				t.Fatalf("second register: %v", got.err)
			}
			if got.handle.Version != 2 {
				t.Fatalf("second version = %d, want 2", got.handle.Version)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("second registration never completed after first commit")
		}
		<-doneB
		if rows := countStateRows(); rows != 1 {
			t.Fatalf("state rows = %d, want 1", rows)
		}
		state, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if state.Version != 2 || len(state.Pending) != 2 || state.Pending[0].Version != 1 || state.Pending[1].Version != 2 {
			t.Fatalf("state after concurrent first registration = %+v", state)
		}

		// Phase 2: delete the state row and prove rollback releases the version:
		// the waiting transaction must become version 1, not version 2.
		if err := db.Where("key = ?", coreApplyStateKey).Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		txA = db.Begin()
		if txA.Error != nil {
			t.Fatal(txA.Error)
		}
		hA, err = RegisterCoreApplyTx(txA, CoreApplyRequest{IdentityChanged: true})
		if err != nil || hA.Version != 1 {
			t.Fatalf("first after reset = %+v err=%v", hA, err)
		}
		resB, _ = startBlockedRegistration()
		select {
		case got := <-resB:
			txA.Rollback()
			t.Fatalf("second returned before rollback released lock: %+v", got)
		case <-time.After(150 * time.Millisecond):
		}
		if err := txA.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-resB:
			if got.err != nil || got.handle.Version != 1 {
				t.Fatalf("second after first rollback = %+v", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("second registration did not resume after rollback")
		}
		if rows := countStateRows(); rows != 1 {
			t.Fatalf("state rows after rollback = %d, want 1", rows)
		}
		state, err = loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if state.Version != 1 || len(state.Pending) != 1 {
			t.Fatalf("state after rollback case = %+v", state)
		}

		// Phase 3: an existing row serialises by commit order, and a concurrent
		// ExpectedVersion mismatch is rejected without overwriting.
		txC := db.Begin()
		if txC.Error != nil {
			t.Fatal(txC.Error)
		}
		expected := uint64(1)
		hC, err := RegisterCoreApplyTx(txC, CoreApplyRequest{IdentityChanged: true, ExpectedVersion: &expected})
		if err != nil || hC.Version != 2 {
			t.Fatalf("C register = %+v err=%v", hC, err)
		}
		resD := make(chan regResult, 1)
		go func() {
			tx := db.Begin()
			if tx.Error != nil {
				resD <- regResult{err: tx.Error}
				return
			}
			h, err := RegisterCoreApplyTx(tx, CoreApplyRequest{IdentityChanged: true, ExpectedVersion: &expected})
			if err != nil {
				tx.Rollback()
				resD <- regResult{err: err}
				return
			}
			if err := tx.Commit().Error; err != nil {
				resD <- regResult{err: err}
				return
			}
			resD <- regResult{handle: h}
		}()
		select {
		case got := <-resD:
			txC.Rollback()
			t.Fatalf("D returned before C committed: %+v", got)
		case <-time.After(150 * time.Millisecond):
		}
		if err := txC.Commit().Error; err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-resD:
			if got.err == nil || !strings.Contains(got.err.Error(), "version conflict") {
				t.Fatalf("D ExpectedVersion conflict = %+v, want conflict error", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("D did not finish after C commit")
		}
		state, err = loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if state.Version != 2 || len(state.Pending) != 2 {
			t.Fatalf("state after conflict = %+v", state)
		}
		if rows := countStateRows(); rows != 1 {
			t.Fatalf("state rows after conflict = %d, want 1", rows)
		}
	})
}

func addProductionInbound(t *testing.T, tag string) (*model.Inbound, int) {
	t.Helper()
	port := iv306aFreePort(t)
	data := json.RawMessage(fmt.Sprintf(`{"type":"vless","tag":%q,"enable":true,"addrs":[],"out_json":{"server":"panel.example"},"listen":"127.0.0.1","listen_port":%d}`, tag, port))
	if _, err := (&ConfigService{}).Save("inbounds", "new", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save inbound %s: %v", tag, err)
	}
	var inbound model.Inbound
	if err := database.GetDB().Where("tag = ?", tag).First(&inbound).Error; err != nil {
		t.Fatalf("load inbound %s: %v", tag, err)
	}
	return &inbound, port
}

func saveVLESSClientMany(t *testing.T, name, uuid string, inboundIDs []uint) model.Client {
	t.Helper()
	payload := map[string]any{
		"name": name, "enable": true, "remark": name, "uuid": uuid,
		"config":   map[string]any{"vless": map[string]any{"name": name, "uuid": uuid, "flow": ""}},
		"inbounds": inboundIDs,
		"links":    []map[string]string{},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save client %s: %v", name, err)
	}
	var row model.Client
	if err := database.GetDB().Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatalf("load client %s: %v", name, err)
	}
	return row
}

func TestCoreApplyTwoInboundsRevocationFailureStillBlocksSecond(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound1, port1 := setupProductionApplyCore(t, nil)
		inbound2, port2 := addProductionInbound(t, "apply-in-2")
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidBob   = "22222222-2222-4222-8222-222222222222"
		)
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound1.Id, inbound2.Id})
		bob := saveVLESSClientMany(t, "bob", uuidBob, []uint{inbound1.Id, inbound2.Id})
		alicePort1 := iv306aStartClientCore(t, port1, uuidAlice)
		alicePort2 := iv306aStartClientCore(t, port2, uuidAlice)
		bobPort1 := iv306aStartClientCore(t, port1, uuidBob)
		bobPort2 := iv306aStartClientCore(t, port2, uuidBob)
		connA1 := iv306aOpenSocks(t, alicePort1, echoPort)
		connA2 := iv306aOpenSocks(t, alicePort2, echoPort)
		connB1 := iv306aOpenSocks(t, bobPort1, echoPort)
		connB2 := iv306aOpenSocks(t, bobPort2, echoPort)
		for _, c := range []*iv306aEchoConn{connA1, connA2, connB1, connB2} {
			c.exchange(t, "init")
		}
		iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))
		iv306aWaitSession(t, corePtr, "bob", uint64(bob.Id))

		// First inbound user update and rebuild both fail; the second inbound
		// must still apply the revocation in the same round.
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if target == inbound1.Tag && (kind == "inbound_users" || kind == "inbound_rebuild_add") {
				return errors.New("injected first-inbound failure")
			}
			return nil
		}
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("disable save: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("state after partial failure = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, connA1, true, "revoked-in1")
		exchangeOrClosed(t, connA2, true, "revoked-in2")
		connB1.exchange(t, "bob-in1-alive")
		connB2.exchange(t, "bob-in2-alive")
		if ok, _ := tryOpenSocks(t, alicePort2, echoPort); ok {
			t.Fatal("revoked credential still authenticated on the second inbound")
		}
		if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port1), 300*time.Millisecond); err == nil {
			_ = conn.Close()
			t.Fatal("failed fallback left the first inbound listener accepting connections")
		}
		connB3 := iv306aOpenSocks(t, bobPort2, echoPort)
		connB3.exchange(t, "bob-in2-new")

		// Clear the fault and retry: both inbounds finish and stay consistent.
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after partial failure = %+v err=%v", retried, err)
		}
		state, result = latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("state after retry = %+v pending=%d", result, len(state.Pending))
		}
		connB1.exchange(t, "bob-in1-after-retry")
		connB2.exchange(t, "bob-in2-after-retry")
		connB1New := iv306aOpenSocks(t, bobPort1, echoPort)
		connB1New.exchange(t, "bob-in1-new-after-retry")
		if ok, _ := tryOpenSocks(t, alicePort1, echoPort); ok {
			t.Fatal("disabled credential authenticated on first inbound after retry")
		}
		if ok, _ := tryOpenSocks(t, alicePort2, echoPort); ok {
			t.Fatal("disabled credential authenticated on second inbound after retry")
		}
		_ = bob
	})
}

func TestCoreApplyEarlierIndependentTaskFailureDoesNotBlockRevocation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound1, port1 := setupProductionApplyCore(t, nil)
		inbound2, port2 := addProductionInbound(t, "apply-in-2")
		echoPort := iv306aStartEcho(t)
		const (
			uuidCarol = "99999999-9999-4999-8999-999999999991"
			uuidBob   = "99999999-9999-4999-8999-999999999992"
		)
		carol := saveVLESSClientMany(t, "carol", uuidCarol, []uint{inbound1.Id, inbound2.Id})
		saveVLESSClientMany(t, "bob", uuidBob, []uint{inbound1.Id, inbound2.Id})
		carolPort1 := iv306aStartClientCore(t, port1, uuidCarol)
		carolPort2 := iv306aStartClientCore(t, port2, uuidCarol)
		bobPort1 := iv306aStartClientCore(t, port1, uuidBob)
		bobPort2 := iv306aStartClientCore(t, port2, uuidBob)
		connC1 := iv306aOpenSocks(t, carolPort1, echoPort)
		connC2 := iv306aOpenSocks(t, carolPort2, echoPort)
		connB1 := iv306aOpenSocks(t, bobPort1, echoPort)
		connB2 := iv306aOpenSocks(t, bobPort2, echoPort)
		for _, c := range []*iv306aEchoConn{connC1, connC2, connB1, connB2} {
			c.exchange(t, "init")
		}
		iv306aWaitSession(t, corePtr, "carol", uint64(carol.Id))

		// Commit an outbound task first and a client revocation second without
		// publishing either (simulates a crash/lifecycle pause between them).
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := (&ConfigService{}).Save("outbounds", "new", json.RawMessage(`{"type":"socks","tag":"failing-early-out","server":"127.0.0.1","server_port":1}`), "", "admin", "panel.example"); err != nil {
			t.Fatalf("outbound save: %v", err)
		}
		if err := saveClientEdit(t, carol, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("carol disable save: %v", err)
		}
		coreApplySkipPublishHook = nil
		// The earlier outbound task fails during the same apply round.
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "outbound_upsert" && target == "failing-early-out" {
				return errors.New("injected early outbound failure")
			}
			return nil
		}
		if _, err := RetryCoreApply(); err == nil {
			t.Fatal("RetryCoreApply succeeded despite outbound failure")
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("state with early outbound failure = %+v pending=%d", result, len(state.Pending))
		}
		// Revocation on both inbounds must have been applied despite the earlier
		// task failure, and unrelated bob long connections must stay alive.
		exchangeOrClosed(t, connC1, true, "carol-in1")
		exchangeOrClosed(t, connC2, true, "carol-in2")
		connB1.exchange(t, "bob-stays-in1")
		connB2.exchange(t, "bob-stays-in2")
		if ok, _ := tryOpenSocks(t, carolPort1, echoPort); ok {
			t.Fatal("carol authenticated on inbound1 after failed round")
		}
		if ok, _ := tryOpenSocks(t, carolPort2, echoPort); ok {
			t.Fatal("carol authenticated on inbound2 after failed round")
		}
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry clearing outbound fault = %+v err=%v", retried, err)
		}
		state, result = latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("state after recovery = %+v pending=%d", result, len(state.Pending))
		}
	})
}

func TestCoreApplySameNameRecreateMergedRoundCutsOldSession(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, nil)
		echoPort := iv306aStartEcho(t)
		const (
			uuidOld = "12121212-1212-4121-8121-121212121211"
			uuidNew = "12121212-1212-4121-8121-121212121212"
			uuidBob = "12121212-1212-4121-8121-121212121213"
		)
		oldAlice := saveVLESSClientMany(t, "alice-dup", uuidOld, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob-keep", uuidBob, []uint{inbound.Id})
		oldPort := iv306aStartClientCore(t, port, uuidOld)
		bobPort := iv306aStartClientCore(t, port, uuidBob)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		oldConn.exchange(t, "old-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-dup", uint64(oldAlice.Id))

		// Delete old id and create a new same-name client, both committed but
		// not published, so one apply round contains only the new name row.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := (&ConfigService{}).Save("clients", "del", json.RawMessage(fmt.Sprint(oldAlice.Id)), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old alice: %v", err)
		}
		recreated := saveVLESSClientMany(t, "alice-dup", uuidNew, []uint{inbound.Id})
		if recreated.Id == oldAlice.Id {
			t.Fatalf("same-name recreate reused id %d", oldAlice.Id)
		}
		coreApplySkipPublishHook = nil
		stateBeforePublish, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		if len(stateBeforePublish.Pending) == 0 {
			t.Fatal("expected pending same-name recreate tasks")
		}
		result := PublishCoreApply(CoreApplyHandle{Version: stateBeforePublish.Version})
		if result.State != "applied" {
			t.Fatalf("same-name recreate apply = %+v", result)
		}
		// KeepNames contains the reused name, so the stable-id close path must
		// cut the old connection; old credential must be rejected and bob stays.
		exchangeOrClosed(t, oldConn, true, "old-same-name-session")
		bobConn.exchange(t, "bob-stays")
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old credential authenticated after same-name recreate")
		}
		newPort := iv306aStartClientCore(t, port, uuidNew)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		newConn.exchange(t, "new-session")
		iv306aWaitSession(t, corePtr, "alice-dup", uint64(recreated.Id))

		// Failure variant: same-name recreate merged while the inbound update
		// and rebuild both fail must still cut the old id/session and remain
		// failed (never marked applied).
		const (
			uuidOld2 = "13131313-1313-4131-8131-131313131311"
			uuidNew2 = "13131313-1313-4131-8131-131313131312"
		)
		oldCarol := saveVLESSClientMany(t, "carol-dup", uuidOld2, []uint{inbound.Id})
		carolPort := iv306aStartClientCore(t, port, uuidOld2)
		carolConn := iv306aOpenSocks(t, carolPort, echoPort)
		carolConn.exchange(t, "carol-init")
		iv306aWaitSession(t, corePtr, "carol-dup", uint64(oldCarol.Id))

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := (&ConfigService{}).Save("clients", "del", json.RawMessage(fmt.Sprint(oldCarol.Id)), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old carol: %v", err)
		}
		carolNew := saveVLESSClientMany(t, "carol-dup", uuidNew2, []uint{inbound.Id})
		coreApplySkipPublishHook = nil
		statePending, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_users" || kind == "inbound_rebuild_add" {
				return errors.New("injected same-name recreate failure")
			}
			return nil
		}
		failedResult := PublishCoreApply(CoreApplyHandle{Version: statePending.Version})
		if failedResult.State != "failed" {
			t.Fatalf("same-name recreate failure state = %+v", failedResult)
		}
		exchangeOrClosed(t, carolConn, true, "old-carol-session-failed-round")
		bobConn.exchange(t, "bob-still-after-failure")
		if ok, _ := tryOpenSocks(t, carolPort, echoPort); ok {
			t.Fatal("old carol credential authenticated during failed recreate round")
		}
		state2, failedState := latestCoreApplyState(t)
		if failedState.State == "applied" || len(state2.Pending) == 0 {
			t.Fatalf("failed same-name recreate was wrongly marked applied: %+v", failedState)
		}
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry carol recreate = %+v err=%v", retried, err)
		}
		newCarolPort := iv306aStartClientCore(t, port, uuidNew2)
		newCarolConn := iv306aOpenSocks(t, newCarolPort, echoPort)
		newCarolConn.exchange(t, "carol-new")
		iv306aWaitSession(t, corePtr, "carol-dup", uint64(carolNew.Id))
		bobConn.exchange(t, "bob-final")
	})
}

var _ = sync.Mutex{}
var _ = atomic.LoadInt32
var _ = core.NewCore
var _ = gorm.ErrRecordNotFound

func TestCoreApplyReplaceServersUnifiedTransaction(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, _, _ := setupProductionApplyCore(t, nil)
		prevSeam := applyImportCore
		applyImportCore = nil
		t.Cleanup(func() { applyImportCore = prevSeam })

		if _, err := (&ConfigService{}).Save("outbounds", "new", json.RawMessage(`{"type":"socks","tag":"rep-out","server":"127.0.0.1","server_port":1}`), "", "admin", "panel.example"); err != nil {
			t.Fatalf("create outbound: %v", err)
		}
		var countsMu sync.Mutex
		applyCounts := map[string]int{}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			countsMu.Lock()
			applyCounts[kind]++
			countsMu.Unlock()
			return nil
		}
		countKind := func(kind string) int {
			countsMu.Lock()
			defer countsMu.Unlock()
			return applyCounts[kind]
		}

		const sentinel = "AUDIT-SENTINEL-REPLACE-PASS-1"
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "rep-out", Server: "127.0.0.1", ServerPort: 2, Username: "u1", Password: sentinel,
		}})
		if err != nil {
			t.Fatalf("ReplaceServers skip-publish: %v", err)
		}
		if res.Saved != 1 || res.Applied || res.Warning == "" {
			t.Fatalf("pending ReplaceServers result = %+v", res)
		}
		if countKind("outbound_upsert") != 0 {
			t.Fatalf("skipped publish still applied outbound: %+v", applyCounts)
		}
		var state coreApplyState
		state, _ = loadCoreApplyStateTx(db, false)
		pendingVersion := state.Version
		if len(state.Pending) == 0 || state.Pending[len(state.Pending)-1].Req.OutboundUpsertIDs == nil {
			t.Fatalf("ReplaceServers did not persist pending outbound task: %+v", state)
		}
		var audit model.Changes
		if err := db.Where("key = ? AND action = ?", "outbounds", "replace").Order("id DESC").First(&audit).Error; err != nil {
			t.Fatalf("ReplaceServers audit row missing: %v", err)
		}
		if !json.Valid(audit.Obj) || strings.Contains(string(audit.Obj), sentinel) || !strings.Contains(string(audit.Obj), "rep-out") {
			t.Fatalf("ReplaceServers audit unsafe or incomplete: %s", audit.Obj)
		}
		// The watchdog's StartCore drains pending even when the core is running.
		coreApplySkipPublishHook = nil
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore drain pending: %v", err)
		}
		if countKind("outbound_upsert") != 1 {
			t.Fatalf("outbound_upsert apply count = %d, want 1 (%v)", countKind("outbound_upsert"), applyCounts)
		}
		if state, _ = loadCoreApplyStateTx(db, false); len(state.Pending) != 0 || state.Applied < pendingVersion {
			t.Fatalf("pending task not applied by StartCore: %+v", state)
		}
		// Re-publishing/starting again must not apply the same outbound twice.
		_ = PublishCoreApply(CoreApplyHandle{Version: pendingVersion})
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatal(err)
		}
		if countKind("outbound_upsert") != 1 {
			t.Fatalf("outbound_upsert re-applied after convergence: %d", countKind("outbound_upsert"))
		}

		// Apply failure is reported as a warning, not Applied=true, and leaves
		// the committed row and audit row while allowing manual retry.
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			countsMu.Lock()
			applyCounts[kind]++
			countsMu.Unlock()
			if kind == "outbound_upsert" {
				return errors.New("injected outbound failure " + sentinel + " password=" + sentinel)
			}
			return nil
		}
		const sentinel2 = "AUDIT-SENTINEL-REPLACE-PASS-2"
		beforeFail := countKind("outbound_upsert")
		failRes, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "rep-out", Server: "127.0.0.1", ServerPort: 3, Username: "u2", Password: sentinel2,
		}})
		if err != nil {
			t.Fatalf("ReplaceServers failing apply: %v", err)
		}
		if failRes.Saved != 1 || failRes.Applied || !strings.Contains(failRes.Warning, "failed") || strings.Contains(failRes.Warning, sentinel2) {
			t.Fatalf("failed ReplaceServers result = %+v", failRes)
		}
		if countKind("outbound_upsert") != beforeFail+1 {
			t.Fatalf("failed apply count = %d, want %d", countKind("outbound_upsert"), beforeFail+1)
		}
		var stored model.Outbound
		if err := db.Where("tag = ?", "rep-out").First(&stored).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(stored.Options), `"server_port": 3`) {
			t.Fatalf("committed outbound options missing update: %s", stored.Options)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || strings.Contains(result.Error, sentinel) || len(state.Pending) == 0 {
			t.Fatalf("failed outbound state = %+v pending=%d", result, len(state.Pending))
		}
		rawState := readCoreApplyStateRaw(t, db)
		if strings.Contains(rawState, sentinel) || strings.Contains(rawState, sentinel2) {
			t.Fatalf("core apply state persisted credential sentinel: %s", rawState)
		}
		var auditFailed model.Changes
		if err := db.Where("key = ? AND action = ?", "outbounds", "replace").Order("id DESC").First(&auditFailed).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(auditFailed.Obj), sentinel) || strings.Contains(string(auditFailed.Obj), sentinel2) {
			t.Fatalf("failed replace audit leaked credentials: %s", auditFailed.Obj)
		}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			countsMu.Lock()
			applyCounts[kind]++
			countsMu.Unlock()
			return nil
		}
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry replace outbound = %+v err=%v", retried, err)
		}
		if countKind("outbound_upsert") != beforeFail+2 {
			t.Fatalf("manual retry apply count = %d, want %d", countKind("outbound_upsert"), beforeFail+2)
		}
		_ = PublishCoreApply(CoreApplyHandle{Version: retried.Version})
		if countKind("outbound_upsert") != beforeFail+2 {
			t.Fatalf("duplicate publish re-applied outbound: %d", countKind("outbound_upsert"))
		}

		// Commit failure rolls back data/audit/state with no publish.
		versionBefore, _ := loadCoreApplyStateTx(db, false)
		var auditCountBefore int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "outbounds", "replace").Count(&auditCountBefore)
		coreApplyCommitHook = func(tx *gorm.DB) error { return errors.New("injected commit failure") }
		_, err = (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: "rep-out", Server: "127.0.0.1", ServerPort: 4, Username: "u4", Password: "p4",
		}})
		coreApplyCommitHook = nil
		if err == nil {
			t.Fatal("ReplaceServers commit failure returned success")
		}
		if err := db.Where("tag = ?", "rep-out").First(&stored).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(stored.Options), `"server_port": 3`) {
			t.Fatalf("commit failure changed outbound row: %s", stored.Options)
		}
		var auditCountAfter int64
		db.Model(&model.Changes{}).Where("key = ? AND action = ?", "outbounds", "replace").Count(&auditCountAfter)
		if auditCountAfter != auditCountBefore {
			t.Fatalf("commit failure added audit rows: %d -> %d", auditCountBefore, auditCountAfter)
		}
		versionAfter, _ := loadCoreApplyStateTx(db, false)
		if versionAfter.Version != versionBefore.Version || versionAfter.Applied != versionBefore.Applied {
			t.Fatalf("commit failure advanced core apply state: %+v -> %+v", versionBefore, versionAfter)
		}
	})
}

func readCoreApplyStateRaw(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var row model.Setting
	if err := db.Where("key = ?", coreApplyStateKey).First(&row).Error; err != nil {
		t.Fatalf("read core apply state row: %v", err)
	}
	return row.Value
}

func TestCoreApplyImportUnifiedRecoveryAndRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		prevSeam := applyImportCore
		applyImportCore = nil
		t.Cleanup(func() {
			applyImportCore = prevSeam
			coreApplyMarkAppliedHook = nil
			coreApplyCommitHook = nil
			coreApplySkipPublishHook = nil
		})

		var countsMu sync.Mutex
		reloadCount := 0
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				countsMu.Lock()
				reloadCount++
				countsMu.Unlock()
			}
			return nil
		}
		countReload := func() int {
			countsMu.Lock()
			defer countsMu.Unlock()
			return reloadCount
		}
		countClients := func() int64 {
			var n int64
			if err := db.Model(&model.Client{}).Count(&n).Error; err != nil {
				t.Fatal(err)
			}
			return n
		}
		stateAfter := func() coreApplyState {
			t.Helper()
			st, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state: %v", err)
			}
			return st
		}
		cfg := &ConfigService{}

		// Cold start after a stopped, commit-succeeded import: no online
		// reload_config is executed; the real Box starts from the committed
		// snapshot and the same version becomes applied.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := cfg.StopCore(); err != nil {
			t.Fatalf("StopCore before skip-publish import: %v", err)
		}
		if corePtr != nil && corePtr.IsRunning() {
			t.Fatal("core still running before skip-publish import")
		}
		req := iv2ImportRequest(inbound.Id, "IMPX", "127.0.0.1:42000:imp-user:imp-pass")
		res, ierr := (&ImportService{}).Import(req, "admin", "imp-unified-skip", "panel.example")
		if ierr != nil {
			t.Fatalf("skip-publish import error: %+v", ierr)
		}
		if res.Core.Status != "pending" || res.Core.ApplyVersion == 0 || res.BatchStatus != "committed" {
			t.Fatalf("skip-publish import result = %+v", res)
		}
		version := res.Core.ApplyVersion
		if got := CoreApplyResultOf(version); got.State != "pending" {
			t.Fatalf("committed import state = %+v", got)
		}
		if countReload() != 0 {
			t.Fatalf("cold-start import reload count = %d, want 0", countReload())
		}
		var batchRow model.ImportBatch
		if err := db.Where("batch_id = ?", res.BatchID).First(&batchRow).Error; err != nil {
			t.Fatal(err)
		}
		if batchRow.Status != "committed" {
			t.Fatalf("stored batch status = %q, want committed before publish", batchRow.Status)
		}
		if _, ok := corePtr.ClientIdentities()[res.Items[0].ClientName]; ok {
			t.Fatal("import identities published while core stopped")
		}
		if countClients() != 1 {
			t.Fatalf("import clients = %d, want 1", countClients())
		}

		coreApplySkipPublishHook = nil
		if err := cfg.StartCore(); err != nil {
			t.Fatalf("StartCore cold-start import: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("cold-start import did not start a real Box")
		}
		if countReload() != 0 {
			t.Fatalf("cold-start reload count = %d, want 0", countReload())
		}
		if got := CoreApplyResultOf(version); got.State != "applied" || got.AppliedVersion < version {
			t.Fatalf("import state after cold start = %+v", got)
		}
		if st := stateAfter(); st.Applied < version || len(st.Pending) != 0 {
			t.Fatalf("cold-start watermark/pending = applied %d pending %d", st.Applied, len(st.Pending))
		}
		var imported model.Client
		if err := db.Where("name = ?", res.Items[0].ClientName).First(&imported).Error; err != nil {
			t.Fatal(err)
		}
		if corePtr.ClientIdentities()[res.Items[0].ClientName] != uint64(imported.Id) {
			t.Fatalf("imported identity missing after cold start: %+v", corePtr.ClientIdentities())
		}
		boxBefore := corePtr.GetInstance()

		// Reapply and its replay only close bookkeeping on the same Box/version.
		replayed, ierr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if ierr != nil {
			t.Fatalf("Reapply after cold start apply: %+v", ierr)
		}
		if replayed.Core.Status != "applied" || replayed.Core.ApplyVersion != version || countReload() != 0 || countClients() != 1 || corePtr.GetInstance() != boxBefore {
			t.Fatalf("Reapply after cold start = %+v reload=%d clients=%d boxChanged=%v", replayed, countReload(), countClients(), corePtr.GetInstance() != boxBefore)
		}
		if updatedBatch, loadErr := loadImportBatch(db, res.BatchID); loadErr != nil || updatedBatch.Status != "applied" {
			t.Fatalf("batch status after Reapply = %+v err=%v", updatedBatch, loadErr)
		}
		beforeReplay := stateAfter()
		replayed2, ierr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if ierr != nil || replayed2.Core.Status != "applied" || replayed2.Core.ApplyVersion != version || countReload() != 0 || countClients() != 1 || corePtr.GetInstance() != boxBefore {
			t.Fatalf("second Reapply = %+v err=%+v reload=%d clients=%d boxChanged=%v", replayed2, ierr, countReload(), countClients(), corePtr.GetInstance() != boxBefore)
		}
		if afterReplay := stateAfter(); afterReplay.Version != beforeReplay.Version || afterReplay.Applied != beforeReplay.Applied || len(afterReplay.Pending) != len(beforeReplay.Pending) {
			t.Fatalf("Reapply replay changed core apply state: before=%+v after=%+v", beforeReplay, afterReplay)
		}

		// Apply failure contract via the existing test seam: CORE_APPLY_FAILED,
		// sanitized error, committed batch/business, positive version, no duplicate.
		const errSentinel = "ERR-SENTINEL-IMPORT-PASS-1"
		applyImportCore = func() error {
			return errors.New(errSentinel + " password=" + errSentinel + " vless://user@" + errSentinel)
		}
		if err := cfg.StopCore(); err != nil {
			t.Fatalf("StopCore before seam-failed import: %v", err)
		}
		if corePtr != nil && corePtr.IsRunning() {
			t.Fatal("core still running before seam-failed import")
		}
		req2 := iv2ImportRequest(inbound.Id, "IMPF", "127.0.0.1:42001:imp-user2:imp-pass2")
		_, ierr = (&ImportService{}).Import(req2, "admin", "imp-unified-fail", "panel.example")
		if ierr == nil || ierr.Code != "CORE_APPLY_FAILED" || ierr.BatchID == "" || ierr.Core == nil {
			t.Fatalf("failed import error = %+v", ierr)
		}
		if ierr.Core.Status != "failed" || ierr.Core.ApplyVersion == 0 || strings.Contains(ierr.Core.Error, errSentinel) || ierr.Core.Error == "" {
			t.Fatalf("failed import core status = %+v", ierr.Core)
		}
		if countClients() != 2 {
			t.Fatalf("failed apply rolled back or duplicated import clients: %d", countClients())
		}
		failedBatchID := ierr.BatchID
		failedVersion := ierr.Core.ApplyVersion
		failedBatch, err := loadImportBatch(db, failedBatchID)
		if err != nil || failedBatch.Status != "apply_failed" || strings.Contains(failedBatch.Error, errSentinel) {
			t.Fatalf("failed batch row = %+v err=%v", failedBatch, err)
		}
		if raw := readCoreApplyStateRaw(t, db); strings.Contains(raw, errSentinel) {
			t.Fatalf("core apply state leaked error sentinel: %s", raw)
		}
		if countReload() != 0 {
			t.Fatalf("seam-failed stopped import reload count = %d, want 0", countReload())
		}

		// Restore the real path: committed version is still pending in the
		// stopped core; real StartCore cold-starts the real Box and Reapply
		// reconciles the batch only from persisted applied state.
		applyImportCore = nil
		if st := stateAfter(); st.Version < failedVersion || len(st.Pending) == 0 {
			t.Fatalf("failed seam import left no pending version: %+v", st)
		}
		if err := cfg.StartCore(); err != nil {
			t.Fatalf("real StartCore after seam failure: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("real StartCore after seam failure did not start Box")
		}
		if countReload() != 0 {
			t.Fatalf("real StartCore after seam failure reload count = %d, want 0", countReload())
		}
		if got := CoreApplyResultOf(failedVersion); got.State != "applied" {
			t.Fatalf("failed seam version after real StartCore = %+v", got)
		}
		boxAfterSeamStart := corePtr.GetInstance()
		retried, ierr := (&ImportService{}).Reapply(failedBatchID, "admin", "panel.example")
		if ierr != nil || retried.Core.Status != "applied" || retried.Core.ApplyVersion != failedVersion || countReload() != 0 || countClients() != 2 || corePtr.GetInstance() != boxAfterSeamStart {
			t.Fatalf("real Reapply reconciliation = %+v err=%+v reload=%d clients=%d boxChanged=%v", retried, ierr, countReload(), countClients(), corePtr.GetInstance() != boxAfterSeamStart)
		}
		if updated, err := loadImportBatch(db, failedBatchID); err != nil || updated.Status != "applied" {
			t.Fatalf("reconciled failed batch = %+v err=%v", updated, err)
		}

		// Real cold-start persistent mark-applied failure: Box starts, mark
		// hook fails, StartCore reports error and batch/state remain pending;
		// after removing the fault the same Box's registration recovers.
		if err := cfg.StopCore(); err != nil {
			t.Fatalf("StopCore before mark-fault import: %v", err)
		}
		if corePtr != nil && corePtr.IsRunning() {
			t.Fatal("core still running before mark-fault import")
		}
		req3 := iv2ImportRequest(inbound.Id, "IMPM", "127.0.0.1:42002:imp-user3:imp-pass3")
		markFaultRes, ierr := (&ImportService{}).Import(req3, "admin", "imp-unified-mark", "panel.example")
		if ierr != nil || markFaultRes.Core.Status != "pending" || markFaultRes.Core.ApplyVersion == 0 {
			t.Fatalf("mark-fault stopped import = %+v / %+v", markFaultRes, ierr)
		}
		markVersion := markFaultRes.Core.ApplyVersion
		if countClients() != 3 {
			t.Fatalf("mark-fault import clients = %d, want 3", countClients())
		}
		markHookHits := 0
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			markHookHits++
			return errors.New("mark-applied-sentinel")
		}
		startErr := cfg.StartCore()
		if startErr == nil {
			t.Fatal("StartCore with mark-applied failure reported success")
		}
		if markHookHits == 0 {
			t.Fatal("coreApplyMarkAppliedHook was not hit during cold-start registration")
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("cold start with mark-applied failure did not leave real Box running")
		}
		if got := CoreApplyResultOf(markVersion); got.State != "failed" || got.AppliedVersion >= markVersion || got.Error == "" {
			t.Fatalf("mark-fault version state = %+v, want truthful failed/unapplied state", got)
		}
		if st := stateAfter(); len(st.Pending) == 0 {
			t.Fatalf("mark-fault state unexpectedly cleared pending: %+v", st)
		}
		if markBatch, err := loadImportBatch(db, markFaultRes.BatchID); err != nil || markBatch.Status != "committed" {
			t.Fatalf("mark-fault batch status = %+v err=%v", markBatch, err)
		}
		boxFault := corePtr.GetInstance()
		coreApplyMarkAppliedHook = nil
		if err := cfg.StartCore(); err != nil {
			t.Fatalf("StartCore recovery after mark fault: %v", err)
		}
		if corePtr.GetInstance() != boxFault {
			t.Fatal("mark-fault recovery replaced the running Box")
		}
		if got := CoreApplyResultOf(markVersion); got.State != "applied" {
			t.Fatalf("mark-fault recovered version = %+v", got)
		}
		if st := stateAfter(); len(st.Pending) != 0 || st.Applied < markVersion {
			t.Fatalf("mark-fault recovered state = %+v", st)
		}
		markReplay, ierr := (&ImportService{}).Reapply(markFaultRes.BatchID, "admin", "panel.example")
		if ierr != nil || markReplay.Core.Status != "applied" || markReplay.Core.ApplyVersion != markVersion || countReload() != 0 || countClients() != 3 || corePtr.GetInstance() != boxFault {
			t.Fatalf("mark-fault Reapply = %+v err=%+v reload=%d clients=%d", markReplay, ierr, countReload(), countClients())
		}

		// Commit failure writes no clients/batch/state/audit and proves the
		// commit hook was hit.
		versionBefore := stateAfter()
		clientsBefore := countClients()
		var batchCountBefore int64
		db.Model(&model.ImportBatch{}).Count(&batchCountBefore)
		if err := cfg.StopCore(); err != nil {
			t.Fatalf("StopCore before commit-failure import: %v", err)
		}
		if corePtr != nil && corePtr.IsRunning() {
			t.Fatal("core still running before commit-failure import")
		}
		commitHookHits := 0
		coreApplyCommitHook = func(tx *gorm.DB) error {
			commitHookHits++
			return errors.New("injected import commit failure")
		}
		req4 := iv2ImportRequest(inbound.Id, "IMPC", "127.0.0.1:42003:imp-user4:imp-pass4")
		_, ierr = (&ImportService{}).Import(req4, "admin", "imp-unified-commit", "panel.example")
		coreApplyCommitHook = nil
		if ierr == nil {
			t.Fatal("import commit failure returned success")
		}
		if commitHookHits == 0 {
			t.Fatal("import commit failure did not hit coreApplyCommitHook")
		}
		if countClients() != clientsBefore {
			t.Fatalf("commit failure left clients: %d -> %d", clientsBefore, countClients())
		}
		var batchCountAfter int64
		db.Model(&model.ImportBatch{}).Count(&batchCountAfter)
		if batchCountAfter != batchCountBefore {
			t.Fatalf("commit failure left batch rows: %d -> %d", batchCountBefore, batchCountAfter)
		}
		versionAfter := stateAfter()
		if versionAfter.Version != versionBefore.Version || versionAfter.Applied != versionBefore.Applied || len(versionAfter.Pending) != len(versionBefore.Pending) {
			t.Fatalf("commit failure advanced state: %+v -> %+v", versionBefore, versionAfter)
		}
		if countReload() != 0 {
			t.Fatalf("commit-failure reload count = %d, want 0", countReload())
		}
	})
}

func loadImportBatch(db *gorm.DB, batchID string) (*model.ImportBatch, error) {
	var row model.ImportBatch
	if err := db.Where("batch_id = ?", batchID).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func TestCoreApplyAuditAndErrorSanitized(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		const sentinel = "SYNTH-SENTINEL-7f3a-pass-uri-raw"
		// Direct helper: nested secrets, raw config, link URI, token and
		// non-JSON text must never survive.
		payload := map[string]any{
			"name":     "safe-name",
			"remark":   "vless://user@" + sentinel + ".invalid:443#node",
			"uuid":     sentinel,
			"password": sentinel,
			"token":    sentinel,
			"config": map[string]any{
				"vless": map[string]any{"uuid": sentinel, "flow": "xtls-rprx-vision"},
			},
			"links": []map[string]any{
				{"type": "external", "remark": sentinel, "uri": "https://example.invalid/sub?token=" + sentinel},
				{"type": "local", "uri": "ss://" + sentinel + "@host#name"},
			},
			"nested": map[string]any{
				"login": map[string]any{"username": sentinel, "password": sentinel, "note": sentinel},
				"plain": "https://example.invalid/" + sentinel,
			},
		}
		raw, _ := json.Marshal(payload)
		sanitized := sanitizeAuditData(raw)
		if !json.Valid(sanitized) {
			t.Fatalf("sanitized audit is not JSON: %s", sanitized)
		}
		if strings.Contains(string(sanitized), sentinel) {
			t.Fatalf("sanitized audit leaked sentinel: %s", sanitized)
		}
		if !strings.Contains(string(sanitized), "safe-name") {
			t.Fatalf("sanitized audit lost safe identifier: %s", sanitized)
		}
		nonJSON := sanitizeAuditData(json.RawMessage("RAW " + sentinel + " password=" + sentinel))
		if !json.Valid(nonJSON) || strings.Contains(string(nonJSON), sentinel) || !strings.Contains(string(nonJSON), "redacted") {
			t.Fatalf("non-JSON audit payload leaked or invalid: %s", nonJSON)
		}

		// Real ConfigService.Save audit row must not contain credentials or link
		// URIs from the submitted payload.
		db, inbound, _ := setupProductionApplyCore(t, nil)
		clientPayload := map[string]any{
			"name": "audit-user", "enable": true, "remark": "vless://" + sentinel + "@host",
			"uuid": "b831381d-6324-4d53-ad4f-8cda48b30811",
			"config": map[string]any{
				"vless": map[string]any{"name": "audit-user", "uuid": "b831381d-6324-4d53-ad4f-8cda48b30811", "flow": ""},
				"socks": map[string]any{"username": sentinel, "password": sentinel},
			},
			"inbounds": []uint{inbound.Id},
			"links": []map[string]string{
				{"type": "external", "remark": "r", "uri": "https://example.invalid/sub?token=" + sentinel},
			},
		}
		data, _ := json.Marshal(clientPayload)
		if _, err := (&ConfigService{}).Save("clients", "new", data, "", "admin", "panel.example"); err != nil {
			t.Fatalf("audited client save: %v", err)
		}
		var audit model.Changes
		if err := db.Where("key = ? AND action = ?", "clients", "new").Order("id DESC").First(&audit).Error; err != nil {
			t.Fatal(err)
		}
		if !json.Valid(audit.Obj) || strings.Contains(string(audit.Obj), sentinel) {
			t.Fatalf("real client audit leaked sentinel or invalid JSON: %s", audit.Obj)
		}
		if !strings.Contains(string(audit.Obj), "audit-user") {
			t.Fatalf("real client audit lost safe name: %s", audit.Obj)
		}

		// pending/outcomes error summaries must not persist or return the raw
		// cause with credentials/URI/config sentinels.
		var client model.Client
		if err := db.Where("name = ?", "audit-user").First(&client).Error; err != nil {
			t.Fatal(err)
		}
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_users" || kind == "inbound_rebuild_add" {
				return errors.New("err " + sentinel + " password=" + sentinel + " vless://user@" + sentinel + " {\"config\":\"" + sentinel + "\"}")
			}
			return nil
		}
		if err := saveClientEdit(t, client, func(p map[string]any) {
			p["enable"] = false
			p["remark"] = "vless://" + sentinel + "@host"
		}); err != nil {
			t.Fatalf("failing audited save: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || result.Error == "" || strings.Contains(result.Error, sentinel) {
			t.Fatalf("sanitized failure result = %+v pending=%d", result, len(state.Pending))
		}
		if rawState := readCoreApplyStateRaw(t, db); strings.Contains(rawState, sentinel) {
			t.Fatalf("core apply state leaked sentinel: %s", rawState)
		}
		audit = model.Changes{}
		if err := db.Where("key = ? AND action = ?", "clients", "edit").Order("id DESC").First(&audit).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(audit.Obj), sentinel) {
			t.Fatalf("failed edit audit leaked sentinel: %s", audit.Obj)
		}
	})
}

func TestCoreApplyFailureWritebackObservableNotOverwritingLater(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		// 1. Older version failure writeback must not touch a later pending task.
		db := applyTestDB(t)
		prevCore := corePtr
		corePtr = nil
		t.Cleanup(func() { corePtr = prevCore })
		if _, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil); err != nil {
			t.Fatal(err)
		}
		stateBefore, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(stateBefore.Pending) != 2 {
			t.Fatalf("pending tasks = %+v", stateBefore.Pending)
		}
		if err := recordCoreApplyFailure(1, "older failure"); err != nil {
			t.Fatalf("record older failure: %v", err)
		}
		stateAfter, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if stateAfter.Pending[0].Attempts != 1 || stateAfter.Pending[0].LastError != "older failure" {
			t.Fatalf("older task not updated: %+v", stateAfter.Pending[0])
		}
		if stateAfter.Pending[1].Attempts != 0 || stateAfter.Pending[1].LastError != "" {
			t.Fatalf("later task was overwritten by older failure: %+v", stateAfter.Pending[1])
		}
		for _, outcome := range stateAfter.Outcomes {
			if outcome.Version == 2 && outcome.State != "pending" {
				t.Fatalf("later outcome overwritten: %+v", outcome)
			}
		}
		_ = db
		_ = core.NewCore
		_ = gorm.ErrRecordNotFound
	})

	// Fresh backend for the writeback-error bounded retry scenario because the
	// previous helper reused the package test DB lifecycle.
	// (The second phase uses its own production-style setup.)
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		const uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound.Id})
		const wbSentinel = "ERR-SENTINEL-WRITEBACK-91"
		var applyCalls int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_users" || kind == "inbound_rebuild_add" {
				atomic.AddInt32(&applyCalls, 1)
				return errors.New("injected failure")
			}
			return nil
		}
		coreApplyFailureWriteHook = func(tx *gorm.DB) error {
			return errors.New("injected failure writeback " + wbSentinel)
		}
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("failed-apply save returned error (should only record failed): %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || result.Attempts < 1 || result.Error == "" || strings.Contains(result.Error, wbSentinel) {
			t.Fatalf("writeback-failed result = %+v pending=%d", result, len(state.Pending))
		}
		if raw := readCoreApplyStateRaw(t, db); strings.Contains(raw, wbSentinel) {
			t.Fatalf("writeback failure leaked sentinel into state: %s", raw)
		}
		// The next automatic attempt reports the writeback failure observably
		// and keeps the task failed, never applied.
		err := applyPendingCore()
		if err == nil || !strings.Contains(err.Error(), "failure state not persisted") || strings.Contains(err.Error(), wbSentinel) {
			t.Fatalf("writeback failure error = %v, want sanitized observable failure", err)
		}
		for i := 0; i < 5; i++ {
			_ = applyPendingCore()
		}
		state, result = latestCoreApplyState(t)
		if result.State == "applied" || result.Attempts != maxCoreApplyTries {
			t.Fatalf("capped failure state = %+v pending=%d", result, len(state.Pending))
		}
		if calls := atomic.LoadInt32(&applyCalls); calls > maxCoreApplyTries*2 {
			t.Fatalf("automatic retries spun past cap: hook calls = %d", calls)
		}
		coreApplyApplyHook = nil
		coreApplyFailureWriteHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("manual retry after writeback recovery = %+v err=%v", retried, err)
		}
		state, result = latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("state after recovered retry = %+v pending=%d", result, len(state.Pending))
		}
	})
}

func isIdentityLoadQuery(q string) bool {
	l := strings.ToLower(q)
	return strings.Contains(l, "select id, name from") && strings.Contains(l, "clients") && strings.Contains(l, "enable")
}

func assertSQLScopeEvidence(t *testing.T, backend, scenario string, count int, queries []string, err error, wantIdentity bool) {
	t.Helper()
	if err != nil {
		t.Fatalf("SQL scope backend=%s scenario=%s stage=save errPresent=true count=%d captured=%d", backend, scenario, count, len(queries))
	}
	if count <= 0 || count != len(queries) {
		t.Fatalf("SQL scope backend=%s scenario=%s countMismatch count=%d captured=%d positive=%t", backend, scenario, count, len(queries), count > 0)
	}
	identity := hasIdentityQuery(queries)
	if identity != wantIdentity {
		t.Fatalf("SQL scope backend=%s scenario=%s identityMismatch identityQuery=%t wantIdentity=%t count=%d", backend, scenario, identity, wantIdentity, count)
	}
	t.Logf("SQL scope backend=%s scenario=%s count=%d identityQuery=%t", backend, scenario, count, identity)
}

func TestCoreApplySQLScopeEvidenceAndChunking(t *testing.T) {
	// Chunk helper guarantees bounded IN lists (<= coreApplyQueryChunk).
	ids := make([]uint, 0, 805)
	for i := uint(1); i <= 805; i++ {
		ids = append(ids, i)
	}
	chunks := chunkUintIDs(ids)
	if len(chunks) != 3 || len(chunks[0]) != coreApplyQueryChunk || len(chunks[1]) != coreApplyQueryChunk || len(chunks[2]) != 5 {
		sizes := make([]int, len(chunks))
		for i, c := range chunks {
			sizes[i] = len(c)
		}
		t.Fatalf("chunk layout mismatch chunks=%d sizes=%v", len(chunks), sizes)
	}
	if len(chunkUintIDs(nil)) != 0 {
		t.Fatal("empty chunk list not nil")
	}

	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		backend := db.Dialector.Name()
		const uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := saveVLESSClientMany(t, "sql-user", uuidAlice, []uint{inbound.Id})
		if _, err := (&ConfigService{}).Save("outbounds", "new", json.RawMessage(`{"type":"socks","tag":"sql-out","server":"127.0.0.1","server_port":1}`), "", "admin", "panel.example"); err != nil {
			t.Fatalf("SQL scope backend=%s scenario=create-sql-out stage=save errPresent=true", backend)
		}
		var outbound model.Outbound
		if err := db.Where("tag = ?", "sql-out").First(&outbound).Error; err != nil {
			t.Fatalf("SQL scope backend=%s scenario=load-sql-out errPresent=true", backend)
		}
		outboundPayload := func(port int) []byte {
			payload := map[string]any{"id": outbound.Id, "type": outbound.Type, "tag": outbound.Tag}
			var opts map[string]any
			_ = json.Unmarshal(outbound.Options, &opts)
			for k, v := range opts {
				payload[k] = v
			}
			payload["server_port"] = port
			data, _ := json.Marshal(payload)
			return data
		}

		// Case 1: a single outbound edit must not load the global identity map.
		sqlOut, queriesOut, err := iv2CountSQL(db, func() error {
			_, saveErr := (&ConfigService{}).Save("outbounds", "edit", outboundPayload(2), "", "admin", "panel.example")
			return saveErr
		})
		assertSQLScopeEvidence(t, backend, "outbound-save", sqlOut, queriesOut, err, false)
		if strings.Contains(strings.Join(queriesOut, "\n"), "clients") && hasIdentityQuery(queriesOut) {
			t.Fatalf("SQL scope backend=%s scenario=outbound-save identityMismatch identityQuery=true count=%d", backend, sqlOut)
		}

		// Case 2: a limits-only change must not load the global identity map
		// either (it only loads limit/rate projections).
		sqlLimits, queriesLimits, err := iv2CountSQL(db, func() error {
			return saveClientEdit(t, alice, func(p map[string]any) {
				p["maxConns"] = 3
				p["upMbps"] = 11
				p["downMbps"] = 22
			})
		})
		assertSQLScopeEvidence(t, backend, "limits-save", sqlLimits, queriesLimits, err, false)

		// Case 3: an auth/identity change loads the snapshot and renders the
		// affected inbound users.
		sqlAuth, queriesAuth, err := iv2CountSQL(db, func() error {
			return saveClientEdit(t, alice, func(p map[string]any) {
				p["name"] = "sql-user-renamed"
				p["config"] = map[string]any{"vless": map[string]any{"name": "sql-user-renamed", "uuid": uuidAlice, "flow": ""}}
			})
		})
		assertSQLScopeEvidence(t, backend, "auth-save", sqlAuth, queriesAuth, err, true)
	})
}

func hasIdentityQuery(queries []string) bool {
	for _, q := range queries {
		if isIdentityLoadQuery(q) {
			return true
		}
	}
	return false
}

var (
	_ = net.DialTimeout
	_ = core.NewCore
	_ = gorm.ErrRecordNotFound
	_ = database.GetDB
)

func TestCoreApplySameNameRecreateMergedCutsOldSmuxCarrier(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidOld = "14141414-1414-4141-8141-141414141411"
			uuidNew = "14141414-1414-4141-8141-141414141412"
		)
		oldAlice := saveVLESSClientMany(t, "mux-dup", uuidOld, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuidOld)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		oldConn.exchange(t, "mux-old-init")
		iv306aWaitSession(t, corePtr, "mux-dup", uint64(oldAlice.Id))

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := (&ConfigService{}).Save("clients", "del", json.RawMessage(fmt.Sprint(oldAlice.Id)), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old mux alice: %v", err)
		}
		recreated := saveVLESSClientMany(t, "mux-dup", uuidNew, []uint{inbound.Id})
		coreApplySkipPublishHook = nil
		state, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		res := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if res.State != "applied" {
			t.Fatalf("merged same-name smux apply = %+v", res)
		}
		exchangeOrClosed(t, oldConn, true, "old-mux-same-name-session")
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old smux credential authenticated after same-name recreate")
		}
		newPort := startApplySmuxClient(t, port, uuidNew)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		newConn.exchange(t, "mux-new")
		iv306aWaitSession(t, corePtr, "mux-dup", uint64(recreated.Id))
	})
}

func TestCoreApplyRunTxWithDynamicRequestAndSharedValidation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := applyTestDB(t)
		prevCore := corePtr
		corePtr = nil
		t.Cleanup(func() { corePtr = prevCore })

		inbound := &model.Inbound{Type: "vless", Tag: "dyn-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":41001}`)}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		handle, err := RunCoreApplyTxWithRequest(func(tx *gorm.DB) (CoreApplyRequest, error) {
			var affected []uint
			if err := tx.Model(&model.Inbound{}).Where("tag = ?", "dyn-in").Pluck("id", &affected).Error; err != nil {
				return CoreApplyRequest{}, err
			}
			return CoreApplyRequest{InboundIDs: affected}, nil
		})
		if err != nil {
			t.Fatalf("dynamic request register: %v", err)
		}
		state, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) != 1 || len(state.Pending[0].Req.InboundIDs) != 1 || state.Pending[0].Req.InboundIDs[0] != inbound.Id || !state.Pending[0].Req.IdentityChanged {
			t.Fatalf("dynamic request task = %+v (version %d)", state.Pending, handle.Version)
		}

		// RunCoreApplyTx/RegisterCoreApplyTx use the same pre-commit validation
		// as ConfigService.Save: an invalid outbound rolls back the caller's
		// writes and registers no task.
		bad := &model.Outbound{Type: "not-a-real-protocol", Tag: "bad-out", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1}`)}
		if err := db.Create(bad).Error; err != nil {
			t.Fatal(err)
		}
		versionBefore, _ := loadCoreApplyStateTx(db, false)
		_, err = RunCoreApplyTx(CoreApplyRequest{OutboundUpsertIDs: []uint{bad.Id}}, func(tx *gorm.DB) error {
			return tx.Create(&model.Setting{Key: "run_tx_should_rollback", Value: "1"}).Error
		})
		if err == nil || !strings.Contains(err.Error(), "invalid outbound") {
			t.Fatalf("invalid outbound RunCoreApplyTx err = %v", err)
		}
		var rollbackCount int64
		db.Model(&model.Setting{}).Where("key = ?", "run_tx_should_rollback").Count(&rollbackCount)
		if rollbackCount != 0 {
			t.Fatalf("validation failure committed caller row: %d", rollbackCount)
		}
		versionAfter, _ := loadCoreApplyStateTx(db, false)
		if versionAfter.Version != versionBefore.Version || len(versionAfter.Pending) != len(versionBefore.Pending) {
			t.Fatalf("validation failure changed state: %+v -> %+v", versionBefore, versionAfter)
		}
	})
}
