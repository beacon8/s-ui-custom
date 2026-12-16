package service

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func makeWeakReceiptBox(t *testing.T, snapshotVersion uint64) weak.Pointer[core.Box] {
	t.Helper()
	box := corePtr.GetInstance()
	if box == nil {
		t.Fatal("core box is nil")
	}
	wp := weak.Make(box)
	recordCoreApplySnapshotReceipt(snapshotVersion)
	return wp
}

func waitWeakCollected(t *testing.T, wp weak.Pointer[core.Box]) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if wp.Value() == nil {
			return
		}
		runtime.GC()
		runtime.Gosched()
	}
	t.Fatal("retired core Box still strongly referenced")
}

func TestCoreApplyRound7ReloadMarkFailureThenCompatibleNewSave(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA1 = "57575757-5757-4757-8757-575757575011"
			uuidB1 = "57575757-5757-4757-8757-575757575012"
			uuidB2 = "57575757-5757-4757-8757-575757575013"
		)
		alice := saveVLESSClientMany(t, "alice-r7reload", uuidA1, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-r7reload", uuidB1, []uint{inbound.Id})
		oldAlicePort := startApplySmuxClient(t, port, uuidA1)
		oldAliceConn := iv306aOpenSocks(t, oldAlicePort, echoPort)
		oldAliceConn.exchange(t, "old-alice-r7reload")

		baseCfg, err := (&SettingService{}).GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inbound.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old inbound: %v", err)
		}
		createReplacementInbound(t, inbound.Tag, port, fmt.Sprintf("%d,%d", alice.Id, bob.Id))
		if _, err := (&ConfigService{}).Save("config", "edit", json.RawMessage(baseCfg), "", "admin", "panel.example"); err != nil {
			t.Fatalf("config reload save: %v", err)
		}
		coreApplySkipPublishHook = nil
		state, _ := loadCoreApplyStateTx(database.GetDB(), false)
		oldVersion := state.Version
		if len(state.Pending) < 2 {
			t.Fatalf("expected reload+delete/recreate pending, got %+v", state.Pending)
		}

		var reloads int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				atomic.AddInt32(&reloads, 1)
			}
			return nil
		}
		var markCalls int32
		var failMark int32 = 1
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			atomic.AddInt32(&markCalls, 1)
			if atomic.LoadInt32(&failMark) == 1 {
				return fmt.Errorf("injected reload mark failure")
			}
			return nil
		}
		first := PublishCoreApply(CoreApplyHandle{Version: oldVersion})
		if first.State == "applied" || first.Error == "" {
			t.Fatalf("first reload mark failure = %+v", first)
		}
		if got := atomic.LoadInt32(&reloads); got != 1 {
			t.Fatalf("reload count after first apply = %d, want 1", got)
		}
		boxAfter := corePtr.GetInstance()
		if boxAfter == nil {
			t.Fatal("core box missing after reload")
		}
		exchangeOrClosed(t, oldAliceConn, true, "old-alice-after-reload")

		alicePort := startApplySmuxClient(t, port, uuidA1)
		bobPort := startApplySmuxClient(t, port, uuidB1)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-new-entity-before-bob-rotation")
		bobConn.exchange(t, "bob-new-entity-before-bob-rotation")

		atomic.StoreInt32(&failMark, 0)
		var bobRow model.Client
		if err := database.GetDB().First(&bobRow, bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, bobRow, func(p map[string]any) {
			p["uuid"] = uuidB2
			p["config"] = map[string]any{"vless": map[string]any{"name": "bob-r7reload", "uuid": uuidB2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotate bob after reload mark failure: %v", err)
		}
		if got := atomic.LoadInt32(&reloads); got != 1 {
			t.Fatalf("old reload replayed on compatible save: reloads=%d", got)
		}
		if corePtr.GetInstance() != boxAfter {
			t.Fatal("old reload replaced the Box during compatible save")
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied != stateAfter.Version {
			t.Fatalf("state after compatible save = %+v state=%+v", resultAfter, stateAfter)
		}
		foundOldOutcome := false
		for _, outcome := range stateAfter.Outcomes {
			if outcome.Version == oldVersion {
				foundOldOutcome = true
				if outcome.State != "applied" {
					t.Fatalf("old reload outcome after reconciliation = %+v", outcome)
				}
			}
		}
		if !foundOldOutcome {
			t.Fatal("old reload outcome missing after reconciliation")
		}
		if got := atomic.LoadInt32(&reloads); got != 1 {
			t.Fatalf("reload count after drain = %d, want 1", got)
		}
		aliceConn.exchange(t, "alice-original-stream-after-bob-rotation")
		aliceExtra := iv306aOpenSocks(t, alicePort, echoPort)
		aliceExtra.exchange(t, "alice-original-carrier-new-stream")
		exchangeOrClosed(t, bobConn, true, "bob-old-generation-after-rotation")
		if ok, _ := tryOpenSocks(t, bobPort, echoPort); ok {
			t.Fatal("old bob mux opened a stream after rotation")
		}
		newBobPort := startApplySmuxClient(t, port, uuidB2)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "bob-new-credential-after-reload")
		if corePtr.GetInstance() != boxAfter {
			t.Fatal("Box identity changed after drain")
		}
	})
}

func TestCoreApplyRound7ExplicitRestartMarkFailureThenCompatibleNewSave(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA1 = "58585858-5858-4858-8858-585858585011"
			uuidB1 = "58585858-5858-4858-8858-585858585012"
			uuidB2 = "58585858-5858-4858-8858-585858585013"
		)
		alice := saveVLESSClientMany(t, "alice-r7restart", uuidA1, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-r7restart", uuidB1, []uint{inbound.Id})
		oldAlicePort := startApplySmuxClient(t, port, uuidA1)
		oldAliceConn := iv306aOpenSocks(t, oldAlicePort, echoPort)
		oldAliceConn.exchange(t, "old-alice-r7restart")

		handle, err := RunCoreApplyTx(CoreApplyRequest{RestartInboundIDs: []uint{inbound.Id}, IdentityChanged: true}, nil)
		if err != nil {
			t.Fatalf("register explicit restart: %v", err)
		}
		var restarts int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_restart" && target == inbound.Tag {
				atomic.AddInt32(&restarts, 1)
			}
			return nil
		}
		var markCalls int32
		var failMark int32 = 1
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			atomic.AddInt32(&markCalls, 1)
			if atomic.LoadInt32(&failMark) == 1 {
				return fmt.Errorf("injected restart mark failure")
			}
			return nil
		}
		first := PublishCoreApply(handle)
		if first.State == "applied" || first.Error == "" {
			t.Fatalf("first restart mark failure = %+v", first)
		}
		if got := atomic.LoadInt32(&restarts); got != 1 {
			t.Fatalf("restart count after first apply = %d, want 1", got)
		}
		boxAfter := corePtr.GetInstance()
		if boxAfter == nil {
			t.Fatal("core box missing after restart")
		}
		exchangeOrClosed(t, oldAliceConn, true, "old-alice-after-explicit-restart")

		alicePort := startApplySmuxClient(t, port, uuidA1)
		bobPort := startApplySmuxClient(t, port, uuidB1)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-after-restart-before-bob-rotation")
		bobConn.exchange(t, "bob-after-restart-before-bob-rotation")

		atomic.StoreInt32(&failMark, 0)
		var bobRow model.Client
		if err := database.GetDB().First(&bobRow, bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, bobRow, func(p map[string]any) {
			p["uuid"] = uuidB2
			p["config"] = map[string]any{"vless": map[string]any{"name": "bob-r7restart", "uuid": uuidB2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotate bob after restart mark failure: %v", err)
		}
		if got := atomic.LoadInt32(&restarts); got != 1 {
			t.Fatalf("explicit restart replayed on compatible save: restartCount=%d", got)
		}
		if corePtr.GetInstance() != boxAfter {
			t.Fatal("Box identity changed during compatible save after explicit restart")
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied != stateAfter.Version {
			t.Fatalf("state after compatible save = %+v state=%+v", resultAfter, stateAfter)
		}
		aliceConn.exchange(t, "alice-original-stream-after-explicit-restart-rotation")
		aliceExtra := iv306aOpenSocks(t, alicePort, echoPort)
		aliceExtra.exchange(t, "alice-original-carrier-new-stream-after-explicit-restart")
		exchangeOrClosed(t, bobConn, true, "bob-old-generation-after-explicit-restart-rotation")
		if ok, _ := tryOpenSocks(t, bobPort, echoPort); ok {
			t.Fatal("old bob mux opened a stream after rotation")
		}
		newBobPort := startApplySmuxClient(t, port, uuidB2)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "bob-new-credential-after-explicit-restart")
		_ = alice
	})
}

func TestCoreApplyRound7PostCommitMarkAckLostReconciles(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA1 = "59595959-5959-4959-8959-595959595011"
			uuidA2 = "59595959-5959-4959-8959-595959595012"
		)
		alice := saveVLESSClientMany(t, "alice-r7ack", uuidA1, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuidA1)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		oldConn.exchange(t, "old-alice-r7ack")

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := saveClientEdit(t, alice, func(p map[string]any) {
			p["uuid"] = uuidA2
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-r7ack", "uuid": uuidA2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotate alice without publish: %v", err)
		}
		coreApplySkipPublishHook = nil
		state, _ := loadCoreApplyStateTx(database.GetDB(), false)
		version := state.Version
		var afterCommitCalls int32
		coreApplyAfterMarkCommitHook = func(v uint64) error {
			atomic.AddInt32(&afterCommitCalls, 1)
			if v == version {
				return fmt.Errorf("injected lost mark commit acknowledgement")
			}
			return nil
		}
		t.Cleanup(func() { coreApplyAfterMarkCommitHook = nil })
		if err := applyPendingCore(); err != nil {
			t.Fatalf("post-commit ack loss should reconcile from committed state: %v", err)
		}
		result := CoreApplyResultOf(version)
		if result.State != "applied" || result.Error != "" {
			t.Fatalf("post-commit ack loss result = %+v", result)
		}
		if got := atomic.LoadInt32(&afterCommitCalls); got != 1 {
			t.Fatalf("after-commit hook calls = %d, want 1", got)
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied != stateAfter.Version {
			t.Fatalf("state after ack-loss reconciliation = %+v state=%+v", resultAfter, stateAfter)
		}
		for _, outcome := range stateAfter.Outcomes {
			if outcome.Version == version && (outcome.State != "applied" || outcome.Attempts != 0 || outcome.Error != "") {
				t.Fatalf("committed applied version overwritten by failure: %+v", outcome)
			}
		}
		if attempts, _, ok := coreApplyMemFailureOf(version); ok && attempts > 0 {
			t.Fatalf("applied version retained failure memory: attempts=%d", attempts)
		}
		exchangeOrClosed(t, oldConn, true, "old-alice-after-ack-loss")
		newPort := startApplySmuxClient(t, port, uuidA2)
		newConn := iv306aOpenSocks(t, newPort, echoPort)
		newConn.exchange(t, "new-alice-after-ack-loss")
		coreApplyAfterMarkCommitHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after ack-loss reconciliation = %+v err=%v", retried, err)
		}
		newConn.exchange(t, "new-alice-after-duplicate-retry")
		newExtra := iv306aOpenSocks(t, newPort, echoPort)
		newExtra.exchange(t, "new-alice-extra-after-duplicate-retry")
	})
}

func TestCoreApplyRound7PostCommitMarkAckLostLeavesHigherPending(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, _, _ = setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		first, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil)
		if err != nil {
			t.Fatalf("register first pending: %v", err)
		}
		second, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil)
		if err != nil {
			t.Fatalf("register second pending: %v", err)
		}
		coreApplyAfterMarkCommitHook = func(v uint64) error {
			if v == first.Version {
				return fmt.Errorf("injected lost mark acknowledgement for first")
			}
			return nil
		}
		t.Cleanup(func() { coreApplyAfterMarkCommitHook = nil })
		if err := markCoreApplyAppliedObserved(first.Version); err != nil {
			t.Fatalf("observed mark for first version should reconcile success: %v", err)
		}
		state, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Pending) != 1 || state.Pending[0].Version != second.Version {
			t.Fatalf("higher pending task changed after ack loss: %+v", state.Pending)
		}
		if state.Pending[0].Attempts != 0 || state.Pending[0].LastError != "" {
			t.Fatalf("higher pending task was marked failed: %+v", state.Pending[0])
		}
		if state.Applied != first.Version {
			t.Fatalf("applied version = %d, want %d", state.Applied, first.Version)
		}
		for _, outcome := range state.Outcomes {
			if outcome.Version == first.Version && outcome.State != "applied" {
				t.Fatalf("first outcome = %+v", outcome)
			}
			if outcome.Version == second.Version && outcome.State != "pending" {
				t.Fatalf("second outcome overwritten = %+v", outcome)
			}
		}
		coreApplyAfterMarkCommitHook = nil
		if err := markCoreApplyAppliedObserved(second.Version); err != nil {
			t.Fatalf("mark second version: %v", err)
		}
		stateFinal, resultFinal := latestCoreApplyState(t)
		if resultFinal.State != "applied" || len(stateFinal.Pending) != 0 || stateFinal.Applied != second.Version {
			t.Fatalf("final state = %+v state=%+v", resultFinal, stateFinal)
		}
	})
}

func TestCoreApplyRound7StartCoreReportsCappedRegistrationFailure(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		const (
			uuidA1 = "60606060-6060-4060-8060-606060606011"
			uuidA2 = "60606060-6060-4060-8060-606060606012"
		)
		alice := saveVLESSClientMany(t, "alice-r7startcap", uuidA1, []uint{inbound.Id})
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if err := saveClientEdit(t, alice, func(p map[string]any) {
			p["uuid"] = uuidA2
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-r7startcap", "uuid": uuidA2, "flow": ""}}
		}); err != nil {
			t.Fatalf("rotate alice without publish: %v", err)
		}
		coreApplySkipPublishHook = nil
		_ = port
		cfg := &ConfigService{}
		if err := cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		var markCalls int32
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			atomic.AddInt32(&markCalls, 1)
			return fmt.Errorf("injected persistent start mark failure")
		}
		if err := cfg.SetMaintenance(false); err == nil {
			t.Fatal("startup registration failure was reported as success")
		}
		for i := 0; i < maxCoreApplyTries+1; i++ {
			if err := cfg.StartCore(); err == nil {
				t.Fatalf("StartCore while registration failure visible returned nil at iteration %d", i)
			}
		}
		stateCapped, _ := loadCoreApplyStateTx(database.GetDB(), false)
		if len(stateCapped.Pending) == 0 || stateCapped.Pending[0].Attempts != maxCoreApplyTries {
			t.Fatalf("pending did not reach bounded attempt cap: %+v", stateCapped.Pending)
		}
		if got := atomic.LoadInt32(&markCalls); got != maxCoreApplyTries {
			t.Fatalf("mark attempts = %d, want %d", got, maxCoreApplyTries)
		}
		coreApplyMarkAppliedHook = nil
		if err := cfg.StartCore(); err == nil {
			t.Fatal("capped pending registration failure was reported as success before retry reset")
		}
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after capped registration failure = %+v err=%v", retried, err)
		}
		if err := cfg.StartCore(); err != nil {
			t.Fatalf("StartCore after recovered registration: %v", err)
		}
		stateRecovered, resultRecovered := latestCoreApplyState(t)
		if resultRecovered.State != "applied" || len(stateRecovered.Pending) != 0 || stateRecovered.Applied != stateRecovered.Version {
			t.Fatalf("state after start recovery = %+v state=%+v", resultRecovered, stateRecovered)
		}
	})
}

func TestCoreApplyRound7ReceiptWeakReleaseAndPrune(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, _, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		oldWeak := makeWeakReceiptBox(t, 10)
		recordCoreApplyReplacementReceipt("r7-keep", 71, 10)
		recordCoreApplyReplacementReceipt("r7-stale", 72, 10)
		if _, ok := coreApplyReplacementReceiptFor("r7-keep"); !ok {
			t.Fatal("keep receipt missing before prune")
		}
		if _, ok := coreApplyReplacementReceiptFor("r7-stale"); !ok {
			t.Fatal("stale receipt missing before prune")
		}
		pruneCoreApplyReplacementReceipts(map[string]bool{"r7-keep": true})
		if _, ok := coreApplyReplacementReceiptFor("r7-keep"); !ok {
			t.Fatal("useful replacement receipt was evicted")
		}
		if _, ok := coreApplyReplacementReceiptFor("r7-stale"); ok {
			t.Fatal("stale replacement receipt was retained")
		}
		if snap, ok := coreApplySnapshotReceiptFor(); !ok || snap != 10 {
			t.Fatalf("snapshot receipt after replacement prune = %d ok=%v", snap, ok)
		}
		clearCoreApplyReceipts()
		recordCoreApplySnapshotReceipt(0)
		recordCoreApplyReplacementReceipt("r7-zero", 73, 0)
		if _, ok := coreApplySnapshotReceiptFor(); ok {
			t.Fatal("version 0 recorded a snapshot receipt")
		}
		if _, ok := coreApplyReplacementReceiptFor("r7-zero"); ok {
			t.Fatal("version 0 recorded a replacement receipt")
		}

		recordCoreApplySnapshotReceipt(11)
		recordCoreApplyReplacementReceipt("r7-stop", 74, 11)
		cfg := &ConfigService{}
		if err := cfg.StopCore(); err != nil {
			t.Fatalf("normal StopCore: %v", err)
		}
		if _, ok := coreApplySnapshotReceiptFor(); ok {
			t.Fatal("snapshot receipt retained after normal StopCore")
		}
		if _, ok := coreApplyReplacementReceiptFor("r7-stop"); ok {
			t.Fatal("replacement receipt retained after normal StopCore")
		}
		waitWeakCollected(t, oldWeak)

		if err := cfg.StartCore(); err != nil {
			t.Fatalf("StartCore new box: %v", err)
		}
		newBox := corePtr.GetInstance()
		if newBox == nil {
			t.Fatal("new core box missing")
		}
		recordCoreApplySnapshotReceipt(12)
		if snap, ok := coreApplySnapshotReceiptFor(); !ok || snap != 12 {
			t.Fatalf("new box snapshot receipt = %d ok=%v", snap, ok)
		}
		if _, ok := coreApplyReplacementReceiptFor("r7-stop"); ok {
			t.Fatal("old box receipt leaked to different box")
		}

		// Force a restart failure after the stop/detach seam: the snapshot loads
		// with an invalid log level, so Start fails after the old Box is stopped.
		newWeak := weak.Make(newBox)
		newBox = nil
		if err := cfg.restartCoreWithConfig(json.RawMessage(`{"log":{"level":"r7-invalid-level"}}`)); err == nil {
			t.Fatal("restart with invalid core config unexpectedly succeeded")
		}
		if corePtr.IsRunning() {
			t.Fatal("core still marked running after failed restart")
		}
		if _, ok := coreApplySnapshotReceiptFor(); ok {
			t.Fatal("snapshot receipt retained after failed restart")
		}
		waitWeakCollected(t, newWeak)

		// Direct core stop bypassing lifecycle cleanup must still not keep the
		// retired Box alive through the receipt state (weak reference).
		if err := cfg.StartCore(); err != nil {
			t.Fatalf("StartCore after failed restart: %v", err)
		}
		directBox := corePtr.GetInstance()
		if directBox == nil {
			t.Fatal("core box missing before direct stop")
		}
		directWeak := weak.Make(directBox)
		recordCoreApplySnapshotReceipt(13)
		if err := corePtr.Stop(); err != nil {
			t.Fatalf("direct corePtr.Stop: %v", err)
		}
		directBox = nil
		waitWeakCollected(t, directWeak)
		_ = port
	})
}

func TestCoreApplyRound7ReloadMarkFailureThenNewRevocationWhileMarkBlocked(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA1 = "61616161-6161-4161-8161-616161616111"
			uuidB1 = "61616161-6161-4161-8161-616161616112"
			uuidB2 = "61616161-6161-4161-8161-616161616113"
		)
		alice := saveVLESSClientMany(t, "alice-r7blocked", uuidA1, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-r7blocked", uuidB1, []uint{inbound.Id})
		baseCfg, err := (&SettingService{}).GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inbound.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		createReplacementInbound(t, inbound.Tag, port, fmt.Sprintf("%d,%d", alice.Id, bob.Id))
		if _, err := (&ConfigService{}).Save("config", "edit", json.RawMessage(baseCfg), "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		coreApplySkipPublishHook = nil
		state, _ := loadCoreApplyStateTx(database.GetDB(), false)
		var reloads int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				atomic.AddInt32(&reloads, 1)
			}
			return nil
		}
		var markCalls int32
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			atomic.AddInt32(&markCalls, 1)
			return fmt.Errorf("injected persistent mark write failure")
		}
		first := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if first.State == "applied" || first.Error == "" {
			t.Fatalf("initial blocked mark failure = %+v", first)
		}
		for i := 0; i < maxCoreApplyTries+2; i++ {
			_ = applyPendingCore()
		}
		stateCapped, _ := loadCoreApplyStateTx(database.GetDB(), false)
		if len(stateCapped.Pending) == 0 {
			t.Fatal("old pending unexpectedly cleared")
		}
		if got := atomic.LoadInt32(&reloads); got != 1 {
			t.Fatalf("reload count after initial bounded failures = %d", got)
		}

		alicePort := startApplySmuxClient(t, port, uuidA1)
		bobPort := startApplySmuxClient(t, port, uuidB1)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-before-blocked-rotation")
		bobConn.exchange(t, "bob-before-blocked-rotation")

		var bobRow model.Client
		if err := database.GetDB().First(&bobRow, bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, bobRow, func(p map[string]any) {
			p["uuid"] = uuidB2
			p["config"] = map[string]any{"vless": map[string]any{"name": "bob-r7blocked", "uuid": uuidB2, "flow": ""}}
		}); err != nil {
			t.Fatalf("new rotation save while old mark remains blocked: %v", err)
		}
		if got := atomic.LoadInt32(&reloads); got != 1 {
			t.Fatalf("old reload replayed while old mark blocked: %d", got)
		}
		aliceConn.exchange(t, "alice-after-blocked-rotation")
		aliceExtra := iv306aOpenSocks(t, alicePort, echoPort)
		aliceExtra.exchange(t, "alice-carrier-new-stream-after-blocked-rotation")
		exchangeOrClosed(t, bobConn, true, "bob-old-generation-after-blocked-rotation")
		if ok, _ := tryOpenSocks(t, bobPort, echoPort); ok {
			t.Fatal("old bob credential remained usable while mark blocked")
		}
		newBobPort := startApplySmuxClient(t, port, uuidB2)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "bob-new-credential-while-old-mark-blocked")
		if calls := atomic.LoadInt32(&markCalls); calls < maxCoreApplyTries {
			t.Fatalf("mark write failures not attempted before new revocation: %d", calls)
		}
		coreApplyMarkAppliedHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after clearing blocked mark = %+v err=%v", retried, err)
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied != stateAfter.Version {
			t.Fatalf("final state after blocked mark recovery = %+v state=%+v", resultAfter, stateAfter)
		}
		newBobConn.exchange(t, "bob-new-after-blocked-mark-recovery")
	})
}

func TestCoreApplyRound7ConcurrentCompactMixedReloadAndRevocation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA1 = "62626262-6262-4262-8262-626262626211"
			uuidB1 = "62626262-6262-4262-8262-626262626212"
			uuidB2 = "62626262-6262-4262-8262-626262626213"
		)
		alice := saveVLESSClientMany(t, "alice-r7compact", uuidA1, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-r7compact", uuidB1, []uint{inbound.Id})
		baseCfg, err := (&SettingService{}).GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		if _, err := (&ConfigService{}).Save("config", "edit", json.RawMessage(baseCfg), "", "admin", "panel.example"); err != nil {
			t.Fatalf("register reload: %v", err)
		}
		stateBefore, _ := loadCoreApplyStateTx(database.GetDB(), false)
		oldVersion := stateBefore.Version
		var bobRow model.Client
		if err := database.GetDB().First(&bobRow, bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		bobPayload := clientEditPayload(t, bobRow, func(p map[string]any) {
			p["uuid"] = uuidB2
			p["config"] = map[string]any{"vless": map[string]any{"name": "bob-r7compact", "uuid": uuidB2, "flow": ""}}
		})

		entered := make(chan struct{})
		release := make(chan struct{})
		var blocked int32
		var reloads int32
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "reload_config" {
				atomic.AddInt32(&reloads, 1)
				if atomic.CompareAndSwapInt32(&blocked, 0, 1) {
					close(entered)
					<-release
				}
			}
			return nil
		}
		var failMark int32 = 1
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			if atomic.LoadInt32(&failMark) == 1 {
				return fmt.Errorf("injected reload mark failure with concurrent commits")
			}
			return nil
		}
		commitErr := make(chan error, 1)
		go func() {
			<-entered
			if _, err := (&ConfigService{}).Save("clients", "edit", json.RawMessage(bobPayload), "", "admin", "panel.example"); err != nil {
				close(release)
				commitErr <- err
				return
			}
			for i := 0; i < maxCoreApplyPending; i++ {
				if _, err := RunCoreApplyTx(CoreApplyRequest{IdentityChanged: true}, nil); err != nil {
					close(release)
					commitErr <- err
					return
				}
			}
			close(release)
			commitErr <- nil
		}()
		first := PublishCoreApply(CoreApplyHandle{Version: oldVersion})
		if err := <-commitErr; err != nil {
			t.Fatalf("concurrent commits during reload: %v", err)
		}
		if first.State == "applied" {
			t.Fatalf("mark failure during concurrent compaction reported applied: %+v", first)
		}
		if got := atomic.LoadInt32(&reloads); got != 1 {
			t.Fatalf("reload count after concurrent first apply = %d", got)
		}
		stateCompact, err := loadCoreApplyStateTx(database.GetDB(), false)
		if err != nil {
			t.Fatal(err)
		}
		if len(stateCompact.Pending) == 0 {
			t.Fatal("expected compacted pending task")
		}
		rawPending, err := json.Marshal(stateCompact.Pending)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawPending), `"parts"`) {
			t.Fatalf("expected compacted multi-part pending task, got %s", rawPending)
		}

		alicePort := startApplySmuxClient(t, port, uuidA1)
		bobPort := startApplySmuxClient(t, port, uuidB1)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-before-compacted-apply")
		bobConn.exchange(t, "bob-before-compacted-apply")

		atomic.StoreInt32(&failMark, 0)
		coreApplyMarkAppliedHook = nil
		coreApplySkipPublishHook = nil
		if err := applyPendingCore(); err != nil {
			t.Fatalf("apply compacted pending: %v", err)
		}
		if got := atomic.LoadInt32(&reloads); got != 1 {
			t.Fatalf("old reload replayed from compacted mixed task: reloads=%d", got)
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied != stateAfter.Version {
			t.Fatalf("state after compacted apply = %+v state=%+v", resultAfter, stateAfter)
		}
		aliceConn.exchange(t, "alice-survives-compacted-apply")
		aliceExtra := iv306aOpenSocks(t, alicePort, echoPort)
		aliceExtra.exchange(t, "alice-extra-after-compacted-apply")
		exchangeOrClosed(t, bobConn, true, "bob-old-generation-after-compacted-apply")
		if ok, _ := tryOpenSocks(t, bobPort, echoPort); ok {
			t.Fatal("old bob credential survived compacted apply")
		}
		newBobPort := startApplySmuxClient(t, port, uuidB2)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "bob-new-after-compacted-apply")
		_ = alice
	})
}
