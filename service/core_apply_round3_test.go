package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func inboundEditPayloadFor(t *testing.T, inboundID uint) json.RawMessage {
	t.Helper()
	var row model.Inbound
	if err := database.GetDB().First(&row, inboundID).Error; err != nil {
		t.Fatalf("load inbound %d: %v", inboundID, err)
	}
	full, err := row.MarshalFull()
	if err != nil {
		t.Fatalf("marshal inbound full: %v", err)
	}
	data, err := json.Marshal(*full)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCoreApplyMergedReloadConfigFailureStillRevokes(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, nil)
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidBob   = "22222222-2222-4222-8222-222222222222"
		)
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob", uuidBob, []uint{inbound.Id})
		alicePort := iv306aStartClientCore(t, port, uuidAlice)
		bobPort := iv306aStartClientCore(t, port, uuidBob)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))

		baseCfg, err := (&SettingService{}).GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		// Commit a revocation and a base-config reload in the same pending set.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("disable alice: %v", err)
		}
		if _, err := (&ConfigService{}).Save("config", "edit", json.RawMessage(baseCfg), "", "admin", "panel.example"); err != nil {
			t.Fatalf("config save: %v", err)
		}
		coreApplySkipPublishHook = nil
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				return fmt.Errorf("injected reload failure")
			}
			return nil
		}
		if _, err := RetryCoreApply(); err == nil {
			t.Fatal("RetryCoreApply succeeded despite reload failure")
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("state after reload failure = %+v pending=%d", result, len(state.Pending))
		}
		// Even though the config reload failed, the same-round revocation must
		// cut the old session and reject the old credential; bob stays online.
		exchangeOrClosed(t, aliceConn, true, "disabled-in-reload-round")
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("revoked credential still authenticated after failed merged reload round")
		}
		bobConn.exchange(t, "bob-alive")
		_ = db
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after reload fault = %+v err=%v", retried, err)
		}
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("revoked credential still authenticated after reload retry")
		}
		// A successful full config reload restarts the core, so bob opens a new
		// connection after it; the disabled alice remains rejected.
		bobConn2 := iv306aOpenSocks(t, bobPort, echoPort)
		bobConn2.exchange(t, "bob-alive-2")
	})
}

func TestCoreApplyMergedRestartInboundFailureStillRevokes(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, nil)
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidBob   = "22222222-2222-4222-8222-222222222222"
		)
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob", uuidBob, []uint{inbound.Id})
		alicePort := iv306aStartClientCore(t, port, uuidAlice)
		bobPort := iv306aStartClientCore(t, port, uuidBob)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))

		// Commit a client revocation and an inbound edit (upsert) together.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("disable alice: %v", err)
		}
		if _, err := (&ConfigService{}).Save("inbounds", "edit", inboundEditPayloadFor(t, inbound.Id), "", "admin", "panel.example"); err != nil {
			t.Fatalf("inbound edit: %v", err)
		}
		coreApplySkipPublishHook = nil
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_upsert" && target == inbound.Tag {
				return fmt.Errorf("injected inbound upsert failure")
			}
			return nil
		}
		if _, err := RetryCoreApply(); err == nil {
			t.Fatal("RetryCoreApply succeeded despite inbound upsert failure")
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("state after upsert failure = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, aliceConn, true, "disabled-with-failed-upsert")
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("revoked credential still authenticated after failed merged upsert round")
		}
		bobConn.exchange(t, "bob-alive")
		_ = db
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after upsert fault = %+v err=%v", retried, err)
		}
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("revoked credential still authenticated after upsert retry")
		}
		bobConn.exchange(t, "bob-alive-2")
	})
}

func TestCoreApplyPrepareFailureBoundedByWatchdog(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		const uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound.Id})
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("disable alice: %v", err)
		}
		coreApplySkipPublishHook = nil
		originalOptions := inbound.Options
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("options", json.RawMessage(`not-json`)).Error; err != nil {
			t.Fatalf("corrupt inbound options: %v", err)
		}
		// Simulate the 5s watchdog calling StartCore repeatedly under a
		// persistent prepare failure.
		errorsSeen := 0
		for i := 0; i < 5; i++ {
			if err := applyPendingCore(); err != nil {
				errorsSeen++
			}
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || result.Attempts != maxCoreApplyTries || len(state.Pending) == 0 {
			t.Fatalf("prepare failure attempts not capped: result=%+v pending=%d errorsSeen=%d", result, len(state.Pending), errorsSeen)
		}
		if errorsSeen != maxCoreApplyTries {
			t.Fatalf("prepare failure returned errors %d times, want %d", errorsSeen, maxCoreApplyTries)
		}
		// Repair the row and use manual retry.
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("options", originalOptions).Error; err != nil {
			t.Fatal(err)
		}
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("manual retry after prepare failure = %+v err=%v", retried, err)
		}
		state, result = latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("state after prepare recovery = %+v pending=%d", result, len(state.Pending))
		}
	})
}

var _ = core.NewCore
var _ = gorm.ErrRecordNotFound
var _ = strings.Contains
var _ = time.Second
var _ = database.GetDB

func waitClientRuntimeTotals(t *testing.T, ids []uint64, want map[uint64][2]int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last core.ClientRuntimeSnapshot
	for time.Now().Before(deadline) {
		last = (&SessionIndexService{}).ClientRuntimeSnapshot(ids)
		ok := true
		for _, item := range last.Clients {
			w, tracked := want[item.ClientID]
			if tracked && (item.Up != w[0] || item.Down != w[1]) {
				ok = false
			}
		}
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("client runtime totals did not converge: got %+v want %+v", last.Clients, want)
}

func clientRuntimeTotals(t *testing.T, ids []uint64) map[uint64][2]int64 {
	t.Helper()
	snap := (&SessionIndexService{}).ClientRuntimeSnapshot(ids)
	out := map[uint64][2]int64{}
	for _, item := range snap.Clients {
		out[item.ClientID] = [2]int64{item.Up, item.Down}
	}
	return out
}

func TestCoreApplySameNameInterleavedNewCarrierSurvivesRevoke(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidOld = "15151515-1515-4151-8151-151515151511"
			uuidNew = "16161616-1616-4161-8161-161616161612"
			uuidBob = "17171717-1717-4171-8171-171717171713"
		)
		oldAlice := saveVLESSClientMany(t, "mux-race", uuidOld, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-race", uuidBob, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuidOld)
		bobPort := startApplySmuxClient(t, port, uuidBob)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		oldUp, oldDown := oldConn.exchange(t, "old-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "mux-race", uint64(oldAlice.Id))
		iv306aWaitSession(t, corePtr, "bob-race", uint64(bob.Id))

		// Delete old id and create new same-name client; do not publish yet.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := (&ConfigService{}).Save("clients", "del", json.RawMessage(fmt.Sprint(oldAlice.Id)), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old mux client: %v", err)
		}
		newAlice := saveVLESSClientMany(t, "mux-race", uuidNew, []uint{inbound.Id})
		if newAlice.Id == oldAlice.Id {
			t.Fatalf("recreate reused id %d", oldAlice.Id)
		}
		coreApplySkipPublishHook = nil
		state, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) == 0 {
			t.Fatal("expected pending same-name recreate tasks")
		}

		// Pause apply inside the per-inbound auth-generation revocation step
		// (after auth table update, before old-generation carriers/sessions and
		// the whole-client stable-ID close run).
		hookReached := make(chan struct{})
		release := make(chan struct{})
		var revokeCalls, authRevokeCalls int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			switch kind {
			case "revoke_invalid_auth":
				authRevokeCalls++
				close(hookReached)
				<-release
			case "revoke_client_sessions":
				revokeCalls++
			}
			return nil
		}
		resultCh := make(chan CoreApplyResult, 1)
		go func() {
			resultCh <- PublishCoreApply(CoreApplyHandle{Version: state.Version})
		}()
		select {
		case <-hookReached:
		case <-time.After(10 * time.Second):
			t.Fatal("apply did not reach revocation pause point")
		}

		// While old id is still not closed, the new credential/target table is
		// active: bring up a same-name NEW id carrier and streams first.
		newPort := startApplySmuxClient(t, port, uuidNew)
		newConn1 := iv306aOpenSocks(t, newPort, echoPort)
		newUp1, newDown1 := newConn1.exchange(t, "new-before-1")
		newConn2 := iv306aOpenSocks(t, newPort, echoPort)
		newUp2, newDown2 := newConn2.exchange(t, "new-before-2")
		iv306aWaitSession(t, corePtr, "mux-race", uint64(newAlice.Id))
		// Old carrier is still alive at this interleaving point and can send.
		oldUp2, oldDown2 := oldConn.exchange(t, "old-before-revoke")
		before := clientRuntimeTotals(t, []uint64{uint64(oldAlice.Id), uint64(newAlice.Id)})
		if before[uint64(oldAlice.Id)][0] < int64(oldUp+oldUp2) || before[uint64(oldAlice.Id)][1] < int64(oldDown+oldDown2) ||
			before[uint64(newAlice.Id)][0] < int64(newUp1+newUp2) || before[uint64(newAlice.Id)][1] < int64(newDown1+newDown2) {
			t.Fatalf("pre-revoke runtime totals missing traffic: %+v", before)
		}

		close(release)
		select {
		case res := <-resultCh:
			if res.State != "applied" {
				t.Fatalf("interleaved revocation result = %+v", res)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("apply did not finish after interleaving pause")
		}

		// Old carrier/connection must be cut and old credential cannot open new.
		exchangeOrClosed(t, oldConn, true, "old-after-revoke")
		if ok, _ := tryOpenSocks(t, oldPort, echoPort); ok {
			t.Fatal("old credential opened a new stream/carrier after stable-id revocation")
		}
		// Reused new-id carrier/streams must continue and open more streams.
		var newUpTotal, newDownTotal int64
		recordNew := func(conn *iv306aEchoConn, msg string) {
			u, d := conn.exchange(t, msg)
			newUpTotal += int64(u)
			newDownTotal += int64(d)
		}
		recordNew(newConn1, "new-after-1")
		recordNew(newConn2, "new-after-2")
		newConn3 := iv306aOpenSocks(t, newPort, echoPort)
		recordNew(newConn1, "new-after-3")
		recordNew(newConn2, "new-after-4")
		recordNew(newConn3, "new-after-5")
		bobConn.exchange(t, "bob-after-revoke")
		bobNew := iv306aOpenSocks(t, bobPort, echoPort)
		bobNew.exchange(t, "bob-new-after-revoke")

		// Retry/duplicate publish must not mis-kill the new id or bob and must
		// not repeat the revocation.
		coreApplyApplyHook = nil
		if _, err := RetryCoreApply(); err != nil {
			t.Fatalf("RetryCoreApply after applied: %v", err)
		}
		_ = PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if revokeCalls != 1 || authRevokeCalls != 1 {
			t.Fatalf("revocation calls: client=%d auth-generation=%d, want 1/1", revokeCalls, authRevokeCalls)
		}
		recordNew(newConn1, "new-after-retry")
		recordNew(newConn2, "new-after-retry-2")
		recordNew(newConn3, "new-after-retry-3")
		bobConn.exchange(t, "bob-after-retry")
		bobNew.exchange(t, "bob-new-after-retry")

		// Billing remains with captured stable ids: old id gets no new bytes after
		// revoke, and its earlier bytes never appear under the new same-name id.
		oldWant := [2]int64{before[uint64(oldAlice.Id)][0], before[uint64(oldAlice.Id)][1]}
		newWant := [2]int64{
			before[uint64(newAlice.Id)][0] + newUpTotal,
			before[uint64(newAlice.Id)][1] + newDownTotal,
		}
		_ = newUp1 + newUp2 + newDown1 + newDown2
		waitClientRuntimeTotals(t, []uint64{uint64(oldAlice.Id), uint64(newAlice.Id)}, map[uint64][2]int64{
			uint64(oldAlice.Id): oldWant,
			uint64(newAlice.Id): newWant,
		})
		after := clientRuntimeTotals(t, []uint64{uint64(oldAlice.Id), uint64(newAlice.Id)})
		if after[uint64(oldAlice.Id)][0] != oldWant[0] || after[uint64(oldAlice.Id)][1] != oldWant[1] {
			t.Fatalf("revoked old id gained bytes after revoke: before=%+v after=%+v", before, after)
		}
		if after[uint64(newAlice.Id)][0] != newWant[0] || after[uint64(newAlice.Id)][1] != newWant[1] {
			t.Fatalf("new id billing mismatch: before=%+v after=%+v want=%+v", before, after, newWant)
		}
	})
}

func TestCoreApplyMergedRestartInboundTaskFailureStillRevokes(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, nil)
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidBob   = "22222222-2222-4222-8222-222222222222"
		)
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob", uuidBob, []uint{inbound.Id})
		alicePort := iv306aStartClientCore(t, port, uuidAlice)
		bobPort := iv306aStartClientCore(t, port, uuidBob)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice", uint64(alice.Id))

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("disable alice: %v", err)
		}
		// A TLS-style restart task for the same inbound committed in the same
		// pending set without publishing.
		if _, err := RunCoreApplyTx(CoreApplyRequest{RestartInboundIDs: []uint{inbound.Id}, IdentityChanged: true}, nil); err != nil {
			t.Fatalf("register restart task: %v", err)
		}
		coreApplySkipPublishHook = nil
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_restart" && target == inbound.Tag {
				return fmt.Errorf("injected inbound restart failure")
			}
			return nil
		}
		if _, err := RetryCoreApply(); err == nil {
			t.Fatal("RetryCoreApply succeeded despite inbound restart failure")
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("state after restart failure = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, aliceConn, true, "disabled-with-failed-restart")
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("revoked credential still authenticated after failed merged restart round")
		}
		bobConn.exchange(t, "bob-alive-restart-failure")
		_ = db
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after restart fault = %+v err=%v", retried, err)
		}
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("revoked credential still authenticated after restart retry")
		}
		bobConn2 := iv306aOpenSocks(t, bobPort, echoPort)
		bobConn2.exchange(t, "bob-after-restart-retry")
	})
}

func TestCoreApplyPrepareFailureMaintenanceAndNewVersion(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		const (
			uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
			uuidBob   = "22222222-2222-4222-8222-222222222222"
		)
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob", uuidBob, []uint{inbound.Id})
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("disable alice: %v", err)
		}
		coreApplySkipPublishHook = nil
		originalOptions := inbound.Options
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("options", json.RawMessage(`not-json`)).Error; err != nil {
			t.Fatal(err)
		}
		if err := applyPendingCore(); err == nil {
			t.Fatal("expected prepare failure")
		}
		state1, result1 := latestCoreApplyState(t)
		if result1.State != "failed" || result1.Attempts != 1 || len(state1.Pending) == 0 {
			t.Fatalf("state after first prepare failure = %+v pending=%d", result1, len(state1.Pending))
		}
		failedVersion := state1.Version
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("options", originalOptions).Error; err != nil {
			t.Fatal(err)
		}

		// Maintenance stops the core; a later version commits and must not be
		// overwritten by the old failure state.
		cfg := &ConfigService{}
		if err := cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		if err := saveClientEdit(t, bob, func(p map[string]any) { p["enable"] = false }); err != nil {
			t.Fatalf("disable bob under maintenance: %v", err)
		}
		state2, _ := loadCoreApplyStateTx(db, false)
		if state2.Version != failedVersion+1 || len(state2.Pending) != 2 {
			t.Fatalf("new version state = %+v", state2)
		}
		if state2.Pending[0].Version != failedVersion || state2.Pending[0].Attempts != 1 || state2.Pending[0].LastError == "" {
			t.Fatalf("old failure task lost: %+v", state2.Pending[0])
		}
		if state2.Pending[1].Version != failedVersion+1 || state2.Pending[1].Attempts != 0 || state2.Pending[1].LastError != "" {
			t.Fatalf("new task overwritten by old failure: %+v", state2.Pending[1])
		}
		// New core instance + maintenance off reconciles the whole snapshot,
		// clearing both pending versions without the old failure blocking it.
		prev := corePtr
		restarted := core.NewCore()
		corePtr = restarted
		t.Cleanup(func() {
			_ = restarted.Stop()
			corePtr = prev
		})
		if err := cfg.SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core did not start after repair")
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied != state2.Version {
			t.Fatalf("after recovery state = %+v pending=%d", resultAfter, len(stateAfter.Pending))
		}
		identities := corePtr.ClientIdentities()
		if _, exists := identities["alice"]; exists {
			t.Fatalf("disabled alice still in identities: %+v", identities)
		}
		if _, exists := identities["bob"]; exists {
			t.Fatalf("disabled bob still in identities: %+v", identities)
		}
	})
}

func TestCoreApplyRevocationNotCalledForNonRevocationChanges(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		const uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := saveVLESSClientMany(t, "alice", uuidAlice, []uint{inbound.Id})
		if _, err := (&ConfigService{}).Save("outbounds", "new", json.RawMessage(`{"type":"socks","tag":"noop-rev-out","server":"127.0.0.1","server_port":1}`), "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		var outbound model.Outbound
		if err := db.Where("tag = ?", "noop-rev-out").First(&outbound).Error; err != nil {
			t.Fatal(err)
		}
		var revokeCalls int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_client_sessions" {
				revokeCalls++
			}
			return nil
		}
		// Remark only.
		if err := saveClientEdit(t, alice, func(p map[string]any) { p["remark"] = "note-only" }); err != nil {
			t.Fatal(err)
		}
		// Limits only.
		if err := saveClientEdit(t, alice, func(p map[string]any) {
			p["maxConns"] = 4
			p["upMbps"] = 9
		}); err != nil {
			t.Fatal(err)
		}
		// Outbound only.
		payload := map[string]any{"id": outbound.Id, "type": outbound.Type, "tag": outbound.Tag, "server": "127.0.0.1", "server_port": 2}
		data, _ := json.Marshal(payload)
		if _, err := (&ConfigService{}).Save("outbounds", "edit", data, "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		if revokeCalls != 0 {
			t.Fatalf("revocation called %d times for non-revocation saves", revokeCalls)
		}
		// Manual active kick is not revocation: CloseClientSessions uses the
		// active-kick interface and must not be invoked by apply paths.
		if _, err := (&SessionIndexService{}).CloseClientSessions(uint64(alice.Id)); err != nil {
			t.Fatalf("manual CloseClientSessions: %v", err)
		}
		if revokeCalls != 0 {
			t.Fatalf("manual kick unexpectedly triggered permanent revocation: %d", revokeCalls)
		}
	})
}

func TestCoreApplyPrepareFailureMemoryCap(t *testing.T) {
	resetCoreApplyPrepareFailures()
	t.Cleanup(resetCoreApplyPrepareFailures)
	for i := 1; i < maxCoreApplyTries; i++ {
		if got := rememberCoreApplyPrepareFailure(); got != i {
			t.Fatalf("attempt %d = %d", i, got)
		}
		if coreApplyPrepareFailureCapped() {
			t.Fatalf("capped before %d attempts", maxCoreApplyTries)
		}
	}
	if got := rememberCoreApplyPrepareFailure(); got != maxCoreApplyTries {
		t.Fatalf("last attempt = %d, want %d", got, maxCoreApplyTries)
	}
	if !coreApplyPrepareFailureCapped() {
		t.Fatal("prepare failure cap not reached")
	}
	resetCoreApplyPrepareFailures()
	if coreApplyPrepareFailureCapped() {
		t.Fatal("reset did not clear prepare failure cap")
	}
}
