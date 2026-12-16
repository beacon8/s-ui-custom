package service

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func createReplacementInbound(t *testing.T, tag string, port int, initUsers string) model.Inbound {
	t.Helper()
	payload := map[string]any{
		"type": "vless", "tag": tag, "enable": true,
		"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
		"listen": "127.0.0.1", "listen_port": port,
		"multiplex": map[string]any{"enabled": true},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ConfigService{}).Save("inbounds", "new", data, initUsers, "admin", "panel.example"); err != nil {
		t.Fatalf("create replacement inbound %s: %v", tag, err)
	}
	var row model.Inbound
	if err := database.GetDB().Where("tag = ?", tag).First(&row).Error; err != nil {
		t.Fatalf("load replacement inbound %s: %v", tag, err)
	}
	return row
}

func TestCoreApplyPartialDeferredReplacementReceiptRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inboundB, portB := addProductionInboundWithOptions(t, "apply-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const uuidAlice = "50505050-5050-4050-8050-505050505011"
		alice := saveVLESSClientMany(t, "alice-partial-replace", uuidAlice, []uint{inboundA.Id, inboundB.Id})
		oldAPort := startApplySmuxClient(t, portA, uuidAlice)
		oldBPort := startApplySmuxClient(t, portB, uuidAlice)
		oldAConn := iv306aOpenSocks(t, oldAPort, echoPort)
		oldBConn := iv306aOpenSocks(t, oldBPort, echoPort)
		oldAConn.exchange(t, "old-a-init")
		oldBConn.exchange(t, "old-b-init")
		iv306aWaitSession(t, corePtr, "alice-partial-replace", uint64(alice.Id))

		// Same round: delete both old inbounds and create two new entities under
		// the same tags/credentials, all committed without publish.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		for _, tag := range []string{inboundA.Tag, inboundB.Tag} {
			tagJSON, _ := json.Marshal(tag)
			if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
				t.Fatalf("delete old inbound %s: %v", tag, err)
			}
		}
		newA := createReplacementInbound(t, inboundA.Tag, portA, fmt.Sprint(alice.Id))
		newB := createReplacementInbound(t, inboundB.Tag, portB, fmt.Sprint(alice.Id))
		if newA.Id == inboundA.Id || newB.Id == inboundB.Id {
			t.Fatalf("replacement reused row ids %d/%d", newA.Id, newB.Id)
		}
		coreApplySkipPublishHook = nil

		// Fail the Add of the second replacement only; first replacement Add
		// succeeds, then the round fails and stays pending.
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_add" && target == inboundB.Tag {
				return fmt.Errorf("injected second replacement inbound_add failure")
			}
			return nil
		}
		state, _ := loadCoreApplyStateTx(database.GetDB(), false)
		failed := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if failed.State != "failed" {
			t.Fatalf("partial deferred add result = %+v", failed)
		}
		exchangeOrClosed(t, oldAConn, true, "old-a-after-replacement")
		exchangeOrClosed(t, oldBConn, true, "old-b-after-replacement")
		if conn, err := netDialLoopback(portA); err != nil {
			t.Fatalf("successful replacement A listener missing: %v", err)
		} else {
			_ = conn.Close()
		}
		if conn, err := netDialLoopback(portB); err == nil {
			_ = conn.Close()
			t.Fatal("failed replacement B listener unexpectedly up")
		}
		newAPort := startApplySmuxClient(t, portA, uuidAlice)
		newAConn := iv306aOpenSocks(t, newAPort, echoPort)
		newAConn.exchange(t, "new-a-before-retry")
		// Old mux must not revive on old A/B.
		if probeConnExchange(oldAConn, "old-a-still-dead") {
			t.Fatal("old A mux/connection revoked during replacement")
		}

		// Retry: successful new A entity/carrier/connection must not be
		// mis-closed while failed B completes.
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry partial replacement = %+v err=%v", retried, err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("state after partial retry = %+v pending=%d", result, len(state.Pending))
		}
		newAConn.exchange(t, "new-a-after-retry")
		newAExtra := iv306aOpenSocks(t, newAPort, echoPort)
		newAExtra.exchange(t, "new-a-extra-after-retry")
		newBPort := startApplySmuxClient(t, portB, uuidAlice)
		newBConn := iv306aOpenSocks(t, newBPort, echoPort)
		newBConn.exchange(t, "new-b-after-retry")
		if probeConnExchange(oldAConn, "old-a-after-retry") {
			t.Fatal("old A mux revived after retry")
		}
		if probeConnExchange(oldBConn, "old-b-after-retry") {
			t.Fatal("old B mux revived after retry")
		}
		// Duplicate retry must not mis-kill either new entity.
		if _, err := RetryCoreApply(); err != nil {
			t.Fatalf("duplicate retry: %v", err)
		}
		newAConn.exchange(t, "new-a-after-duplicate-retry")
		newAExtra.exchange(t, "new-a-extra-after-duplicate-retry")
		newBConn.exchange(t, "new-b-after-duplicate-retry")
	})
}

func TestCoreApplyMarkAppliedFailureReceiptRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "51515151-5151-4151-8151-515151515011"
			uuidBob   = "51515151-5151-4151-8151-515151515012"
		)
		alice := saveVLESSClientMany(t, "alice-markfail", uuidAlice, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-markfail", uuidBob, []uint{inbound.Id})
		oldAlicePort := startApplySmuxClient(t, port, uuidAlice)
		oldAliceConn := iv306aOpenSocks(t, oldAlicePort, echoPort)
		oldAliceConn.exchange(t, "old-alice-init")

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inbound.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old inbound: %v", err)
		}
		newRow := createReplacementInbound(t, inbound.Tag, port, fmt.Sprintf("%d,%d", alice.Id, bob.Id))
		if newRow.Id == inbound.Id {
			t.Fatalf("replacement reused id %d", inbound.Id)
		}
		coreApplySkipPublishHook = nil
		state, _ := loadCoreApplyStateTx(db, false)

		var markCalls int32
		var failMark int32 = 1
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			atomic.AddInt32(&markCalls, 1)
			if atomic.LoadInt32(&failMark) == 1 {
				return fmt.Errorf("injected markCoreApplyApplied write failure")
			}
			return nil
		}
		first := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if first.State != "failed" || first.Error == "" {
			t.Errorf("first mark failure must be visible failed, got %+v", first)
		}
		if first.State == "applied" {
			t.Fatal("mark write failure was reported as applied")
		}
		stateDB, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(stateDB.Pending) == 0 {
			t.Fatal("pending lost after markCoreApplyApplied write failure")
		}
		// Replacement is actually running in the core; open a real carrier and
		// long connection through the new entity.
		newAlicePort := startApplySmuxClient(t, port, uuidAlice)
		newAliceConn := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn.exchange(t, "new-alice-after-mark-failure")

		// Persistent mark write failure: bounded automatic replay, visible
		// failed status, and no destructive replay of the delete intent.
		errorsSeen := 0
		for i := 0; i < maxCoreApplyTries+2; i++ {
			if err := applyPendingCore(); err != nil {
				errorsSeen++
			}
		}
		stateNow, resultNow := latestCoreApplyState(t)
		if resultNow.State != "failed" || resultNow.Attempts != maxCoreApplyTries || resultNow.Error == "" || len(stateNow.Pending) == 0 {
			t.Errorf("persistent mark failure not bounded/visible: result=%+v pending=%d", resultNow, len(stateNow.Pending))
		}
		if calls := atomic.LoadInt32(&markCalls); calls != maxCoreApplyTries {
			t.Errorf("mark applied attempts = %d, want %d", calls, maxCoreApplyTries)
		}
		if errorsSeen > maxCoreApplyTries {
			t.Errorf("too many errors during bounded retry: %d", errorsSeen)
		}
		// The already-created new entity connection/carrier must survive all
		// failed registration retries.
		newAliceConn.exchange(t, "new-alice-survives-mark-failures")
		newAliceExtra := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceExtra.exchange(t, "new-alice-extra-after-mark-failures")

		// Clear the write failure: manual retry only records the applied version
		// and must not kill the new entity.
		atomic.StoreInt32(&failMark, 0)
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Errorf("retry after mark failure cleared = %+v err=%v", retried, err)
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 {
			t.Fatalf("state after recovered registration = %+v pending=%d", resultAfter, len(stateAfter.Pending))
		}
		newAliceConn.exchange(t, "new-alice-after-recovered-registration")
		newAliceExtra.exchange(t, "new-alice-extra-after-recovered-registration")
		if probeConnExchange(oldAliceConn, "old-alice-after-mark-recovered") {
			t.Fatal("old alice connection revived after mark recovery")
		}
	})
}

func TestCoreApplyStartSnapshotMarkFailureDoesNotReplayDelete(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "52525252-5252-4252-8252-525252525011"
			uuidBob   = "52525252-5252-4252-8252-525252525012"
		)
		alice := saveVLESSClientMany(t, "alice-startmark", uuidAlice, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob-startmark", uuidBob, []uint{inbound.Id})
		oldAlicePort := startApplySmuxClient(t, port, uuidAlice)
		oldAliceConn := iv306aOpenSocks(t, oldAlicePort, echoPort)
		oldAliceConn.exchange(t, "old-alice-start-init")

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inbound.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		newRow := createReplacementInbound(t, inbound.Tag, port, fmt.Sprint(alice.Id))
		_ = newRow
		coreApplySkipPublishHook = nil

		// Stop core and start from committed snapshot: start applies the new
		// entity, then mark-applied write fails. Do not replay old delete.
		cfg := &ConfigService{}
		if err := cfg.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		var markCalls int32
		var failMark int32 = 1
		coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
			atomic.AddInt32(&markCalls, 1)
			if atomic.LoadInt32(&failMark) == 1 {
				return fmt.Errorf("injected startup mark failure")
			}
			return nil
		}
		if err := cfg.SetMaintenance(false); err == nil {
			t.Errorf("startup registration failure was reported as success")
		}
		if !corePtr.IsRunning() {
			t.Fatal("core did not start from committed snapshot")
		}
		newAlicePort := startApplySmuxClient(t, port, uuidAlice)
		newAliceConn := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn.exchange(t, "new-alice-after-startup-mark-failure")
		// Watchdog StartCore while running must retry registration (bounded),
		// never replay destructive delete against the new entity.
		for i := 0; i < maxCoreApplyTries+2; i++ {
			_ = cfg.StartCore()
		}
		newAliceConn.exchange(t, "new-alice-survives-startup-retries")
		newAliceExtra := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceExtra.exchange(t, "new-alice-extra-after-startup-retries")
		if calls := atomic.LoadInt32(&markCalls); calls > maxCoreApplyTries {
			t.Errorf("startup mark retries not bounded: %d", calls)
		}
		atomic.StoreInt32(&failMark, 0)
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Errorf("manual retry after startup mark failure = %+v err=%v", retried, err)
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 {
			t.Fatalf("state after startup registration recovery = %+v pending=%d", resultAfter, len(stateAfter.Pending))
		}
		newAliceConn.exchange(t, "new-alice-after-startup-recovered")
		newAliceExtra.exchange(t, "new-alice-extra-after-startup-recovered")
	})
}

func TestCoreApplyPartialReceiptThenNewDeleteIntentSameTag(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		addProductionInboundWithOptions(t, "apply-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const uuidAlice = "53535353-5353-4353-8353-535353535011"
		var bRow model.Inbound
		if err := database.GetDB().Where("tag = ?", "apply-in-b").First(&bRow).Error; err != nil {
			t.Fatal(err)
		}
		var bOpts map[string]any
		_ = json.Unmarshal(bRow.Options, &bOpts)
		portB := int(bOpts["listen_port"].(float64))
		alice := saveVLESSClientMany(t, "alice-newintent", uuidAlice, []uint{inboundA.Id, bRow.Id})
		oldAPort := startApplySmuxClient(t, portA, uuidAlice)
		oldBPort := startApplySmuxClient(t, portB, uuidAlice)
		oldAConn := iv306aOpenSocks(t, oldAPort, echoPort)
		oldBConn := iv306aOpenSocks(t, oldBPort, echoPort)
		oldAConn.exchange(t, "old-a-init")
		oldBConn.exchange(t, "old-b-init")
		iv306aWaitSession(t, corePtr, "alice-newintent", uint64(alice.Id))

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		for _, tag := range []string{inboundA.Tag, "apply-in-b"} {
			tagJSON, _ := json.Marshal(tag)
			if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
				t.Fatal(err)
			}
		}
		createReplacementInbound(t, inboundA.Tag, portA, fmt.Sprint(alice.Id))
		createReplacementInbound(t, "apply-in-b", portB, fmt.Sprint(alice.Id))
		coreApplySkipPublishHook = nil
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_add" && target == "apply-in-b" {
				return fmt.Errorf("injected B add failure")
			}
			return nil
		}
		state, _ := loadCoreApplyStateTx(database.GetDB(), false)
		if res := PublishCoreApply(CoreApplyHandle{Version: state.Version}); res.State != "failed" {
			t.Fatalf("first partial replacement = %+v", res)
		}
		exchangeOrClosed(t, oldAConn, true, "initial-old-a")
		exchangeOrClosed(t, oldBConn, true, "initial-old-b")
		firstNewPort := startApplySmuxClient(t, portA, uuidAlice)
		firstNewConn := iv306aOpenSocks(t, firstNewPort, echoPort)
		firstNewConn.exchange(t, "first-new-entity-before-new-delete")
		// A newer delete+recreate intent for tag A commits while old partial
		// tasks are pending; it must win over the old receipt and delete the
		// first replacement entity.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inboundA.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		secondNew := createReplacementInbound(t, inboundA.Tag, portA, fmt.Sprint(alice.Id))
		coreApplySkipPublishHook = nil
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry newer delete intent = %+v err=%v", retried, err)
		}
		// First replacement entity must be gone/cut; newest entity and B work.
		exchangeOrClosed(t, firstNewConn, true, "first-new-entity-after-new-delete")
		secondNewPort := startApplySmuxClient(t, portA, uuidAlice)
		secondNewConn := iv306aOpenSocks(t, secondNewPort, echoPort)
		secondNewConn.exchange(t, "second-new-entity")
		newBPort := startApplySmuxClient(t, portB, uuidAlice)
		newBConn := iv306aOpenSocks(t, newBPort, echoPort)
		newBConn.exchange(t, "new-b-entity")
		_ = secondNew
	})
}

func TestCoreApplyPartialReceiptThenCompatibleRotation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		addProductionInboundWithOptions(t, "apply-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		var bRow model.Inbound
		if err := db.Where("tag = ?", "apply-in-b").First(&bRow).Error; err != nil {
			t.Fatal(err)
		}
		var bOpts map[string]any
		_ = json.Unmarshal(bRow.Options, &bOpts)
		portB := int(bOpts["listen_port"].(float64))
		echoPort := iv306aStartEcho(t)
		const (
			uuidA1 = "54545454-5454-4454-8454-545454545011"
			uuidB1 = "54545454-5454-4454-8454-545454545012"
			uuidB2 = "54545454-5454-4454-8454-545454545013"
		)
		alice := saveVLESSClientMany(t, "alice-compatrot", uuidA1, []uint{inboundA.Id, bRow.Id})
		bob := saveVLESSClientMany(t, "bob-compatrot", uuidB1, []uint{inboundA.Id, bRow.Id})
		// Partial delete+recreate of A/B, fail B Add so A replacement gets a
		// replacement receipt while B stays pending.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		for _, tag := range []string{inboundA.Tag, "apply-in-b"} {
			tagJSON, _ := json.Marshal(tag)
			if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
				t.Fatal(err)
			}
		}
		initUsers := fmt.Sprintf("%d,%d", alice.Id, bob.Id)
		createReplacementInbound(t, inboundA.Tag, portA, initUsers)
		createReplacementInbound(t, "apply-in-b", portB, initUsers)
		coreApplySkipPublishHook = nil
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_add" && target == "apply-in-b" {
				return fmt.Errorf("injected B add failure")
			}
			return nil
		}
		state, _ := loadCoreApplyStateTx(db, false)
		if res := PublishCoreApply(CoreApplyHandle{Version: state.Version}); res.State != "failed" {
			t.Fatalf("first partial replacement = %+v", res)
		}
		// New A entity has fresh carriers for alice and bob.
		newAPort := startApplySmuxClient(t, portA, uuidA1)
		newABobPort := startApplySmuxClient(t, portA, uuidB1)
		aliceConn := iv306aOpenSocks(t, newAPort, echoPort)
		bobConn := iv306aOpenSocks(t, newABobPort, echoPort)
		aliceConn.exchange(t, "alice-new-entity-before-rotation")
		bobConn.exchange(t, "bob-new-entity-before-rotation")

		// While old partial tasks remain pending, rotate bob credential on the
		// receipt-covered new A entity. Compatible update must run (not delete
		// the entity), revoke old bob carrier, preserve unchanged alice carrier.
		var bobRow model.Client
		if err := db.First(&bobRow, bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, bobRow, func(p map[string]any) {
			p["uuid"] = uuidB2
			p["config"] = map[string]any{"vless": map[string]any{"name": "bob-compatrot", "uuid": uuidB2, "flow": ""}}
		}); err != nil {
			t.Fatalf("bob rotation while partial pending: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("state after rotation with B still failing = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, bobConn, true, "bob-old-carrier-after-compatible-rotation")
		if ok, _ := tryOpenSocks(t, newABobPort, echoPort); ok {
			t.Fatal("old bob mux opened new stream after compatible rotation")
		}
		aliceConn.exchange(t, "alice-unchanged-after-bob-rotation")
		aliceExtra := iv306aOpenSocks(t, newAPort, echoPort)
		aliceExtra.exchange(t, "alice-extra-after-bob-rotation")
		newBobPort := startApplySmuxClient(t, portA, uuidB2)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "bob-new-credential")

		// Clear B Add failure and retry: receipt-covered A must stay as a
		// compatible update (alice/bob carriers survive), and B gets built.
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after compatible rotation = %+v err=%v", retried, err)
		}
		aliceConn.exchange(t, "alice-after-final-retry")
		aliceExtra.exchange(t, "alice-extra-after-final-retry")
		newBobConn.exchange(t, "bob-new-after-final-retry")
		newBAlicePort := startApplySmuxClient(t, portB, uuidA1)
		newBAliceConn := iv306aOpenSocks(t, newBAlicePort, echoPort)
		newBAliceConn.exchange(t, "b-alice-new")
		newBBobPort := startApplySmuxClient(t, portB, uuidB2)
		newBBobConn := iv306aOpenSocks(t, newBBobPort, echoPort)
		newBBobConn.exchange(t, "b-bob-new")
	})
}

func TestCoreApplyReloadSnapshotMarkFailureDoesNotReplayDelete(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const uuidAlice = "55555555-5555-4555-8555-555555555011"
		alice := saveVLESSClientMany(t, "alice-reloadmark", uuidAlice, []uint{inbound.Id})
		oldPort := startApplySmuxClient(t, port, uuidAlice)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		oldConn.exchange(t, "old-alice-reload-init")

		baseCfg, err := (&SettingService{}).GetConfig()
		if err != nil {
			t.Fatal(err)
		}
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inbound.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		createReplacementInbound(t, inbound.Tag, port, fmt.Sprint(alice.Id))
		if _, err := (&ConfigService{}).Save("config", "edit", json.RawMessage(baseCfg), "", "admin", "panel.example"); err != nil {
			t.Fatalf("config reload save: %v", err)
		}
		coreApplySkipPublishHook = nil
		// Add another compatible client task? Not needed; reload config combined
		// with delete/recreate tasks in one pending round.
		state, _ := loadCoreApplyStateTx(db, false)
		if len(state.Pending) < 2 {
			t.Fatalf("expected merged reload+delete/recreate pending, got %+v", state.Pending)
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
		first := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if first.State != "failed" || first.Error == "" {
			t.Errorf("reload mark failure not visible failed: %+v", first)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core not running after reload")
		}
		exchangeOrClosed(t, oldConn, true, "old-after-reload")
		newAPort := startApplySmuxClient(t, port, uuidAlice)
		newConn := iv306aOpenSocks(t, newAPort, echoPort)
		newConn.exchange(t, "new-alice-after-reload-mark-failure")
		for i := 0; i < maxCoreApplyTries+2; i++ {
			_ = applyPendingCore()
		}
		newConn.exchange(t, "new-alice-survives-reload-mark-retries")
		if calls := atomic.LoadInt32(&markCalls); calls > maxCoreApplyTries {
			t.Errorf("reload mark retries not bounded: %d", calls)
		}
		atomic.StoreInt32(&failMark, 0)
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Errorf("retry after reload mark failure = %+v err=%v", retried, err)
		}
		stateAfter, resultAfter := latestCoreApplyState(t)
		if resultAfter.State != "applied" || len(stateAfter.Pending) != 0 {
			t.Fatalf("state after reload mark recovery = %+v pending=%d", resultAfter, len(stateAfter.Pending))
		}
		newConn.exchange(t, "new-alice-after-reload-recovered")
	})
}

func TestCoreApplyPendingCompactionPreservesDeleteIntentTokens(t *testing.T) {
	state := coreApplyState{Version: 60}
	state.Pending = append(state.Pending, coreApplyTask{
		Version: 11,
		Req:     CoreApplyRequest{InboundDeleteTags: []string{"tag-a"}, InboundDeleteIntentTokens: map[string]uint64{"tag-a": 11}},
	})
	for i := 1; i <= maxCoreApplyPending; i++ {
		state.Pending = append(state.Pending, coreApplyTask{
			Version: uint64(20 + i),
			Req:     CoreApplyRequest{IdentityChanged: true},
		})
	}
	state.Pending = append(state.Pending, coreApplyTask{
		Version: 55,
		Req: CoreApplyRequest{
			InboundDeleteTags:         []string{"tag-a", "tag-b"},
			InboundDeleteIntentTokens: map[string]uint64{"tag-a": 55, "tag-b": 55},
		},
	})
	// Also a legacy pending delete task without explicit token: compaction must
	// infer and preserve its original version token.
	state.Pending = append(state.Pending, coreApplyTask{
		Version: 12,
		Req:     CoreApplyRequest{InboundRemovals: []string{"legacy-a"}, InboundDeleteTags: []string{"legacy-a"}},
	})
	compactPendingLocked(&state, 61)
	if len(state.Pending) != 1 || state.Pending[0].Version != 61 {
		t.Fatalf("compacted pending = %+v", state.Pending)
	}
	req := state.Pending[0].Req
	if req.InboundDeleteIntentTokens["tag-a"] != 55 || req.InboundDeleteIntentTokens["tag-b"] != 55 {
		t.Fatalf("compaction changed newer delete tokens: %+v", req.InboundDeleteIntentTokens)
	}
	if req.InboundDeleteIntentTokens["legacy-a"] != 12 {
		t.Fatalf("compaction lost legacy delete token: %+v", req.InboundDeleteIntentTokens)
	}
	// An older consumed delete intent token survives compaction unchanged when
	// no newer delete for that tag exists.
	state2 := coreApplyState{Version: 70}
	state2.Pending = append(state2.Pending, coreApplyTask{
		Version: 5,
		Req:     CoreApplyRequest{InboundDeleteTags: []string{"old-consumed"}, InboundDeleteIntentTokens: map[string]uint64{"old-consumed": 5}},
	})
	for i := 1; i <= maxCoreApplyPending; i++ {
		state2.Pending = append(state2.Pending, coreApplyTask{Version: uint64(20 + i), Req: CoreApplyRequest{IdentityChanged: true}})
	}
	compactPendingLocked(&state2, 71)
	if got := state2.Pending[0].Req.InboundDeleteIntentTokens["old-consumed"]; got != 5 {
		t.Fatalf("old consumed delete token after compaction = %d, want 5", got)
	}
}
