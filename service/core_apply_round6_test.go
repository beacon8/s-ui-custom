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
