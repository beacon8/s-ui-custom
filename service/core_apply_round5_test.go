package service

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func inboundEditPayloadMutate(t *testing.T, inboundID uint, mutate func(map[string]any)) json.RawMessage {
	t.Helper()
	var row model.Inbound
	if err := database.GetDB().First(&row, inboundID).Error; err != nil {
		t.Fatalf("load inbound %d: %v", inboundID, err)
	}
	full, err := row.MarshalFull()
	if err != nil {
		t.Fatalf("marshal full inbound: %v", err)
	}
	payload := *full
	if mutate != nil {
		mutate(payload)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCoreApplyStructuralExplicitRestartDisableDeleteAndRename(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inboundB, portB := addProductionInboundWithOptions(t, "apply-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "3a3a3a3a-3a3a-43a3-83a3-3a3a3a3a3a11"
			uuidBob   = "3a3a3a3a-3a3a-43a3-83a3-3a3a3a3a3a12"
		)
		alice := saveVLESSClientMany(t, "alice-struct-explicit", uuidAlice, []uint{inboundA.Id, inboundB.Id})
		saveVLESSClientMany(t, "bob-struct-explicit", uuidBob, []uint{inboundA.Id})
		aliceAPort := startApplySmuxClient(t, portA, uuidAlice)
		aliceBPort := startApplySmuxClient(t, portB, uuidAlice)
		bobAPort := startApplySmuxClient(t, portA, uuidBob)
		aliceAConn := iv306aOpenSocks(t, aliceAPort, echoPort)
		aliceBConn := iv306aOpenSocks(t, aliceBPort, echoPort)
		bobAConn := iv306aOpenSocks(t, bobAPort, echoPort)
		aliceAConn.exchange(t, "a-init")
		aliceBConn.exchange(t, "b-init")
		bobAConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-struct-explicit", uint64(alice.Id))
		var revokeInPlace int32
		coreApplyRevokeResultHook = func(tag string, res core.InboundAuthRevokeResult) {
			if tag == inboundA.Tag {
				revokeInPlace++
			}
		}

		// Explicit TLS-style restart: retire all old A generations, remove, add
		// fresh; other inbound B with same ID keeps its carrier.
		handle, err := RunCoreApplyTx(CoreApplyRequest{RestartInboundIDs: []uint{inboundA.Id}, IdentityChanged: true}, nil)
		if err != nil {
			t.Fatalf("register restart: %v", err)
		}
		if res := PublishCoreApply(handle); res.State != "applied" {
			t.Fatalf("explicit restart result = %+v", res)
		}
		exchangeOrClosed(t, aliceAConn, true, "alice-after-explicit-restart")
		exchangeOrClosed(t, bobAConn, true, "bob-after-explicit-restart")
		aliceBConn.exchange(t, "b-alice-after-restart")
		aliceBExtra := iv306aOpenSocks(t, aliceBPort, echoPort)
		aliceBExtra.exchange(t, "b-alice-new-stream-after-restart")
		aliceAPort2 := startApplySmuxClient(t, portA, uuidAlice)
		aliceAConn2 := iv306aOpenSocks(t, aliceAPort2, echoPort)
		aliceAConn2.exchange(t, "alice-new-after-restart")
		bobAPort2 := startApplySmuxClient(t, portA, uuidBob)
		bobAConn2 := iv306aOpenSocks(t, bobAPort2, echoPort)
		bobAConn2.exchange(t, "bob-new-after-restart")
		if revokeInPlace != 0 {
			t.Fatalf("explicit restart faked in-place revoke receipt: %d", revokeInPlace)
		}

		// Disable inbound A: all A carriers/sessions cut; B same ID survives.
		if _, err := (&ConfigService{}).Save("inbounds", "edit", inboundEditPayloadMutate(t, inboundA.Id, func(p map[string]any) {
			p["enable"] = false
		}), "", "admin", "panel.example"); err != nil {
			t.Fatalf("disable inbound A: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("disable state = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, aliceAConn2, true, "alice-disabled")
		exchangeOrClosed(t, bobAConn2, true, "bob-disabled")
		if conn, err := netDialLoopback(portA); err == nil {
			_ = conn.Close()
			t.Fatal("disabled inbound A listener still up")
		}
		if ok, _ := tryOpenSocks(t, aliceAPort2, echoPort); ok {
			t.Fatal("disabled alice authenticated on A")
		}
		aliceBConn.exchange(t, "b-alice-after-disable")
		aliceBExtra.exchange(t, "b-alice-extra-after-disable")

		// Re-enable A -> fresh generations; B unaffected.
		if _, err := (&ConfigService{}).Save("inbounds", "edit", inboundEditPayloadMutate(t, inboundA.Id, func(p map[string]any) {
			p["enable"] = true
		}), "", "admin", "panel.example"); err != nil {
			t.Fatalf("enable inbound A: %v", err)
		}
		aliceAPort3 := startApplySmuxClient(t, portA, uuidAlice)
		aliceAConn3 := iv306aOpenSocks(t, aliceAPort3, echoPort)
		aliceAConn3.exchange(t, "alice-after-re-enable")
		bobAPort3 := startApplySmuxClient(t, portA, uuidBob)
		bobAConn3 := iv306aOpenSocks(t, bobAPort3, echoPort)
		bobAConn3.exchange(t, "bob-after-re-enable")
		aliceBConn.exchange(t, "b-alice-after-re-enable")
		aliceBExtra.exchange(t, "b-alice-extra-after-re-enable")

		// Rename old tag -> new tag: old entity/gen removed, new tag fresh,
		// B with same stable ID continues.
		if _, err := (&ConfigService{}).Save("inbounds", "edit", inboundEditPayloadMutate(t, inboundA.Id, func(p map[string]any) {
			p["tag"] = "apply-in-renamed"
		}), "", "admin", "panel.example"); err != nil {
			t.Fatalf("rename inbound A: %v", err)
		}
		exchangeOrClosed(t, aliceAConn3, true, "alice-old-tag-removed")
		exchangeOrClosed(t, bobAConn3, true, "bob-old-tag-removed")
		aliceAPort4 := startApplySmuxClient(t, portA, uuidAlice)
		aliceAConn4 := iv306aOpenSocks(t, aliceAPort4, echoPort)
		aliceAConn4.exchange(t, "alice-after-tag-rename")
		bobAPort4 := startApplySmuxClient(t, portA, uuidBob)
		bobAConn4 := iv306aOpenSocks(t, bobAPort4, echoPort)
		bobAConn4.exchange(t, "bob-after-tag-rename")
		aliceBConn.exchange(t, "b-alice-after-tag-rename")
		aliceBExtra.exchange(t, "b-alice-extra-after-tag-rename")

		// Delete renamed inbound: carriers cut, listener gone, B survives.
		tagJSON, _ := json.Marshal("apply-in-renamed")
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete renamed inbound: %v", err)
		}
		exchangeOrClosed(t, aliceAConn4, true, "alice-deleted-inbound")
		exchangeOrClosed(t, bobAConn4, true, "bob-deleted-inbound")
		if conn, err := netDialLoopback(portA); err == nil {
			_ = conn.Close()
			t.Fatal("deleted inbound listener still up")
		}
		aliceBConn.exchange(t, "b-alice-after-delete-a")
		aliceBExtra.exchange(t, "b-alice-extra-after-delete-a")
	})
}

func TestCoreApplyDeleteAndRecreateSameTagFreshEntity(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inboundB, portB := addProductionInboundWithOptions(t, "apply-in-b", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "3b3b3b3b-3b3b-43b3-83b3-3b3b3b3b3b11"
			uuidBob   = "3b3b3b3b-3b3b-43b3-83b3-3b3b3b3b3b12"
		)
		alice := saveVLESSClientMany(t, "alice-recreate", uuidAlice, []uint{inboundA.Id, inboundB.Id})
		bob := saveVLESSClientMany(t, "bob-recreate", uuidBob, []uint{inboundA.Id})
		aliceAPort := startApplySmuxClient(t, portA, uuidAlice)
		aliceBPort := startApplySmuxClient(t, portB, uuidAlice)
		bobAPort := startApplySmuxClient(t, portA, uuidBob)
		aliceAConn := iv306aOpenSocks(t, aliceAPort, echoPort)
		aliceBConn := iv306aOpenSocks(t, aliceBPort, echoPort)
		bobAConn := iv306aOpenSocks(t, bobAPort, echoPort)
		aliceAConn.exchange(t, "a-init")
		aliceBConn.exchange(t, "b-init")
		bobAConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-recreate", uint64(alice.Id))

		// Commit delete of old inbound entity and creation of a new inbound
		// under the SAME tag with the SAME clients/credentials, without publish.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inboundA.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old inbound: %v", err)
		}
		newPayload := map[string]any{
			"type": "vless", "tag": inboundA.Tag, "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": portA,
			"multiplex": map[string]any{"enabled": true},
		}
		data, _ := json.Marshal(newPayload)
		initUsers := fmt.Sprintf("%d,%d", alice.Id, bob.Id)
		if _, err := (&ConfigService{}).Save("inbounds", "new", data, initUsers, "admin", "panel.example"); err != nil {
			t.Fatalf("create replacement inbound same tag: %v", err)
		}
		var oldRow, newRow model.Inbound
		if err := db.Where("tag = ?", inboundA.Tag).First(&newRow).Error; err != nil {
			t.Fatalf("load replacement inbound: %v", err)
		}
		if newRow.Id == inboundA.Id {
			t.Fatalf("replacement inbound reused row id %d", inboundA.Id)
		}
		oldRow.Id = inboundA.Id
		_ = oldRow
		coreApplySkipPublishHook = nil
		state, _ := loadCoreApplyStateTx(db, false)
		if len(state.Pending) == 0 {
			t.Fatal("expected pending delete+recreate tasks")
		}
		res := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if res.State != "applied" {
			t.Fatalf("delete+recreate apply = %+v", res)
		}
		// Old entity connection/carrier must be cut before/at replacement; new
		// entity under same tag must work; another inbound same ID stays.
		exchangeOrClosed(t, aliceAConn, true, "old-entity-alice-after-recreate")
		exchangeOrClosed(t, bobAConn, true, "old-entity-bob-after-recreate")
		aliceBConn.exchange(t, "b-alice-after-recreate")
		aliceBExtra := iv306aOpenSocks(t, aliceBPort, echoPort)
		aliceBExtra.exchange(t, "b-alice-new-after-recreate")
		newAlicePort := startApplySmuxClient(t, portA, uuidAlice)
		newAliceConn := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn.exchange(t, "new-entity-alice")
		newBobPort := startApplySmuxClient(t, portA, uuidBob)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "new-entity-bob")
		iv306aWaitSession(t, corePtr, "alice-recreate", uint64(alice.Id))
		// Duplicate retry/publish must not mis-kill the new entity.
		if retried, err := RetryCoreApply(); err != nil || retried.State != "applied" {
			t.Fatalf("retry after replacement = %+v err=%v", retried, err)
		}
		_ = PublishCoreApply(CoreApplyHandle{Version: state.Version})
		newAliceConn.exchange(t, "new-entity-alice-retry")
		newAliceExtra := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceExtra.exchange(t, "new-entity-alice-extra-retry")
		newBobConn.exchange(t, "new-entity-bob-retry")
	})
}

func TestCoreApplyDeleteAndRecreateSameTagRetryAfterAddFailure(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const uuidAlice = "3c3c3c3c-3c3c-43c3-83c3-3c3c3c3c3c11"
		alice := saveVLESSClientMany(t, "alice-recreate-fail", uuidAlice, []uint{inboundA.Id})
		oldPort := startApplySmuxClient(t, portA, uuidAlice)
		oldConn := iv306aOpenSocks(t, oldPort, echoPort)
		oldConn.exchange(t, "old-init")
		iv306aWaitSession(t, corePtr, "alice-recreate-fail", uint64(alice.Id))

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inboundA.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatalf("delete old inbound: %v", err)
		}
		newPayload := map[string]any{
			"type": "vless", "tag": inboundA.Tag, "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": portA,
			"multiplex": map[string]any{"enabled": true},
		}
		data, _ := json.Marshal(newPayload)
		if _, err := (&ConfigService{}).Save("inbounds", "new", data, fmt.Sprint(alice.Id), "admin", "panel.example"); err != nil {
			t.Fatalf("create replacement inbound: %v", err)
		}
		var newRow model.Inbound
		if err := db.Where("tag = ?", inboundA.Tag).First(&newRow).Error; err != nil {
			t.Fatal(err)
		}
		if newRow.Id == inboundA.Id {
			t.Fatalf("replacement row reused id %d", inboundA.Id)
		}
		coreApplySkipPublishHook = nil
		failAdd := int32(1)
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "inbound_add" && target == inboundA.Tag && failAdd == 1 {
				return fmt.Errorf("injected replacement inbound_add failure")
			}
			return nil
		}
		state, _ := loadCoreApplyStateTx(db, false)
		failed := PublishCoreApply(CoreApplyHandle{Version: state.Version})
		if failed.State != "failed" {
			t.Fatalf("replacement add failure result = %+v", failed)
		}
		exchangeOrClosed(t, oldConn, true, "old-after-replacement-add-failure")
		if conn, err := netDialLoopback(portA); err == nil {
			_ = conn.Close()
			t.Fatal("replacement listener unexpectedly up after add failure")
		}
		// Retry: old entity gone, no new entity exists; fresh Add must succeed and
		// be protected from any further retry.
		failAdd = 0
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("retry after replacement add failure = %+v err=%v", retried, err)
		}
		newAlicePort := startApplySmuxClient(t, portA, uuidAlice)
		newAliceConn := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn.exchange(t, "new-after-add-retry")
		if _, err := RetryCoreApply(); err != nil {
			t.Fatal(err)
		}
		_ = PublishCoreApply(CoreApplyHandle{Version: state.Version})
		newAliceConn.exchange(t, "new-after-duplicate-retry")
	})
}

func TestCoreApplyStructuralHandoverTargetChangesDuringRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA1 = "3d3d3d3d-3d3d-43d3-83d3-3d3d3d3d3d11"
			uuidA2 = "3d3d3d3d-3d3d-43d3-83d3-3d3d3d3d3d12"
			uuidB1 = "3d3d3d3d-3d3d-43d3-83d3-3d3d3d3d3d13"
			uuidB2 = "3d3d3d3d-3d3d-43d3-83d3-3d3d3d3d3d14"
		)
		alice := saveVLESSClientMany(t, "alice-tgtchange", uuidA1, []uint{inbound.Id})
		bob := saveVLESSClientMany(t, "bob-tgtchange", uuidB1, []uint{inbound.Id})
		alicePort := startApplySmuxClient(t, port, uuidA1)
		bobPort := startApplySmuxClient(t, port, uuidB1)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-tgtchange", uint64(alice.Id))
		iv306aWaitSession(t, corePtr, "bob-tgtchange", uint64(bob.Id))

		// First rotation fails both in-place and Add, leaving pending plan with
		// target: alice=uuidA2, bob=uuidB1.
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if target == inbound.Tag && (kind == "inbound_users" || kind == "inbound_rebuild_add") {
				return fmt.Errorf("injected %s failure", kind)
			}
			return nil
		}
		var aliceRow model.Client
		if err := db.First(&aliceRow, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, aliceRow, func(p map[string]any) {
			p["uuid"] = uuidA2
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-tgtchange", "uuid": uuidA2, "flow": ""}}
		}); err != nil {
			t.Fatalf("first rotation save: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "failed" || len(state.Pending) == 0 {
			t.Fatalf("first failure state = %+v pending=%d", result, len(state.Pending))
		}
		// Old alice is revoked/cut; unchanged bob old carrier survives and can open.
		if probeConnExchange(aliceConn, "alice-during-target-failure") {
			t.Fatal("old alice answered while rebuild plan pending")
		}
		if probeConnExchange(bobConn, "bob-during-target-failure") == false {
			t.Fatal("bob old carrier dropped while rebuild plan pending")
		}
		bobExtra := iv306aOpenSocks(t, bobPort, echoPort)
		bobExtra.exchange(t, "bob-extra-during-target-failure")

		// Target changes while old plan pending: bob rotates uuidB1->uuidB2.
		// Replan must retire/close the old bob generation in the pending plan.
		coreApplyApplyHook = nil
		var bobRow model.Client
		if err := db.First(&bobRow, bob.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, bobRow, func(p map[string]any) {
			p["uuid"] = uuidB2
			p["config"] = map[string]any{"vless": map[string]any{"name": "bob-tgtchange", "uuid": uuidB2, "flow": ""}}
		}); err != nil {
			t.Fatalf("second bob rotation save: %v", err)
		}
		state, result = latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("target change recovery state = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, bobConn, true, "bob-old-after-target-change")
		exchangeOrClosed(t, bobExtra, true, "bob-extra-after-target-change")
		if ok, _ := tryOpenSocks(t, bobPort, echoPort); ok {
			t.Fatal("old bob mux opened new stream after target change replan")
		}
		freshOldAlice := startApplySmuxClient(t, port, uuidA1)
		if ok, _ := tryOpenSocks(t, freshOldAlice, echoPort); ok {
			t.Fatal("old alice credential authenticated after target change recovery")
		}
		newAlicePort := startApplySmuxClient(t, port, uuidA2)
		newAliceConn := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn.exchange(t, "alice-new-after-target-change")
		newBobPort := startApplySmuxClient(t, port, uuidB2)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "bob-new-after-target-change")
		newAliceConn2 := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn2.exchange(t, "alice-new-extra")
	})
}

func TestCoreApplyCancelPendingRebuildPlanOnDisable(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidA = "3e3e3e3e-3e3e-43e3-83e3-3e3e3e3e3e11"
			uuidB = "3e3e3e3e-3e3e-43e3-83e3-3e3e3e3e3e12"
		)
		alice := saveVLESSClientMany(t, "alice-cancelplan", uuidA, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob-cancelplan", uuidB, []uint{inbound.Id})
		alicePort := startApplySmuxClient(t, port, uuidA)
		bobPort := startApplySmuxClient(t, port, uuidB)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-cancelplan", uint64(alice.Id))
		// Fail in-place and Add to leave a pending rebuild plan preserving bob.
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if target == inbound.Tag && (kind == "inbound_users" || kind == "inbound_rebuild_add") {
				return fmt.Errorf("injected %s failure", kind)
			}
			return nil
		}
		var row model.Client
		if err := db.First(&row, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, row, func(p map[string]any) {
			p["uuid"] = "3e3e3e3e-3e3e-43e3-83e3-3e3e3e3e3e13"
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-cancelplan", "uuid": "3e3e3e3e-3e3e-43e3-83e3-3e3e3e3e3e13", "flow": ""}}
		}); err != nil {
			t.Fatalf("failing rebuild save: %v", err)
		}
		if !probeConnExchange(bobConn, "bob-during-plan") {
			t.Fatal("bob carrier lost during pending rebuild plan")
		}
		// Cancel the pending plan by disabling the inbound: RetireInboundAuthGenerations
		// must retire the plan's bob token and close the preserved old carrier.
		coreApplyApplyHook = nil
		if _, err := (&ConfigService{}).Save("inbounds", "edit", inboundEditPayloadMutate(t, inbound.Id, func(p map[string]any) {
			p["enable"] = false
		}), "", "admin", "panel.example"); err != nil {
			t.Fatalf("disable with pending plan: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("canceled plan state = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, bobConn, true, "bob-after-cancel-plan")
		exchangeOrClosed(t, aliceConn, true, "alice-after-cancel-plan")
		if ok, _ := tryOpenSocks(t, bobPort, echoPort); ok {
			t.Fatal("old bob mux opened new stream after pending plan cancellation")
		}
		if conn, err := netDialLoopback(port); err == nil {
			_ = conn.Close()
			t.Fatal("listener still up after cancel+disable")
		}
		if _, err := RetryCoreApply(); err != nil {
			t.Fatal(err)
		}
		if conn, err := netDialLoopback(port); err == nil {
			_ = conn.Close()
			t.Fatal("retry resurrected canceled pending plan")
		}
	})
}

func TestCoreApplyProtocolChangeRetiresOldVlessGenerations(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const uuidA = "3f3f3f3f-3f3f-43f3-83f3-3f3f3f3f3f11"
		alice := saveVLESSClientMany(t, "alice-protocol", uuidA, []uint{inbound.Id})
		// Add a VMess credential on the same client so the target protocol has
		// a valid user when the inbound type changes VLESS -> VMess.
		var row model.Client
		if err := database.GetDB().First(&row, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, row, func(p map[string]any) {
			p["config"] = map[string]any{
				"vless": map[string]any{"name": "alice-protocol", "uuid": uuidA, "flow": ""},
				"vmess": map[string]any{"name": "alice-protocol", "uuid": uuidA, "alterId": 0},
			}
		}); err != nil {
			t.Fatalf("prepare dual-protocol client: %v", err)
		}
		alicePort := startApplySmuxClient(t, port, uuidA)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		aliceConn.exchange(t, "old-vless-init")
		iv306aWaitSession(t, corePtr, "alice-protocol", uint64(alice.Id))

		if _, err := (&ConfigService{}).Save("inbounds", "edit", inboundEditPayloadMutate(t, inbound.Id, func(p map[string]any) {
			p["type"] = "vmess"
			delete(p, "multiplex")
		}), "", "admin", "panel.example"); err != nil {
			t.Fatalf("protocol change save: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("protocol change state = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, aliceConn, true, "old-vless-after-protocol-change")
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("old VLESS carrier opened new stream after protocol change")
		}
		// The replacement protocol listener is up on the same port.
		if conn, err := netDialLoopback(port); err != nil {
			t.Fatalf("replacement protocol listener not up: %v", err)
		} else {
			_ = conn.Close()
		}
	})
}

func TestCoreApplyDeleteRecreateSameTagLegacyPendingWithoutMarker(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inboundA, portA := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidAlice = "40404040-4040-4040-8040-404040404011"
			uuidBob   = "40404040-4040-4040-8040-404040404012"
		)
		alice := saveVLESSClientMany(t, "alice-legacypending", uuidAlice, []uint{inboundA.Id})
		bob := saveVLESSClientMany(t, "bob-legacypending", uuidBob, []uint{inboundA.Id})
		oldAlicePort := startApplySmuxClient(t, portA, uuidAlice)
		oldBobPort := startApplySmuxClient(t, portA, uuidBob)
		oldAliceConn := iv306aOpenSocks(t, oldAlicePort, echoPort)
		oldBobConn := iv306aOpenSocks(t, oldBobPort, echoPort)
		oldAliceConn.exchange(t, "alice-init")
		oldBobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-legacypending", uint64(alice.Id))

		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		tagJSON, _ := json.Marshal(inboundA.Tag)
		if _, err := (&ConfigService{}).Save("inbounds", "del", json.RawMessage(tagJSON), "", "admin", "panel.example"); err != nil {
			t.Fatal(err)
		}
		newPayload := map[string]any{
			"type": "vless", "tag": inboundA.Tag, "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": portA,
			"multiplex": map[string]any{"enabled": true},
		}
		data, _ := json.Marshal(newPayload)
		if _, err := (&ConfigService{}).Save("inbounds", "new", data, fmt.Sprintf("%d,%d", alice.Id, bob.Id), "admin", "panel.example"); err != nil {
			t.Fatalf("create new same tag: %v", err)
		}
		coreApplySkipPublishHook = nil

		// Strip the new explicit delete marker to emulate pending state written
		// by the previous version (delete task has removals only, no upsert id).
		var settingRow model.Setting
		if err := db.Where("key = ?", coreApplyStateKey).First(&settingRow).Error; err != nil {
			t.Fatal(err)
		}
		var st coreApplyState
		if err := json.Unmarshal([]byte(settingRow.Value), &st); err != nil {
			t.Fatal(err)
		}
		for i := range st.Pending {
			st.Pending[i].Req.InboundDeleteTags = nil
		}
		encoded, _ := json.Marshal(st)
		if err := db.Model(&model.Setting{}).Where("id = ?", settingRow.Id).Update("value", string(encoded)).Error; err != nil {
			t.Fatal(err)
		}
		res := PublishCoreApply(CoreApplyHandle{Version: st.Version})
		if res.State != "applied" {
			t.Fatalf("legacy pending delete+recreate result = %+v", res)
		}
		exchangeOrClosed(t, oldAliceConn, true, "legacy-pending-old-alice")
		exchangeOrClosed(t, oldBobConn, true, "legacy-pending-old-bob")
		newAlicePort := startApplySmuxClient(t, portA, uuidAlice)
		newAliceConn := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn.exchange(t, "legacy-pending-new-alice")
		newBobPort := startApplySmuxClient(t, portA, uuidBob)
		newBobConn := iv306aOpenSocks(t, newBobPort, echoPort)
		newBobConn.exchange(t, "legacy-pending-new-bob")
		if _, err := RetryCoreApply(); err != nil {
			t.Fatal(err)
		}
		newAliceConn.exchange(t, "legacy-pending-new-alice-retry")
		newBobConn.exchange(t, "legacy-pending-new-bob-retry")
	})
}

func TestCoreApplyDirectUpdateInboundsUsersStillRevokesVless(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		const (
			uuidOld = "41414141-4141-4141-8141-414141414011"
			uuidNew = "41414141-4141-4141-8141-414141414012"
			uuidBob = "41414141-4141-4141-8141-414141414013"
		)
		alice := saveVLESSClientMany(t, "alice-direct", uuidOld, []uint{inbound.Id})
		saveVLESSClientMany(t, "bob-direct", uuidBob, []uint{inbound.Id})
		alicePort := startApplySmuxClient(t, port, uuidOld)
		bobPort := startApplySmuxClient(t, port, uuidBob)
		aliceConn := iv306aOpenSocks(t, alicePort, echoPort)
		bobConn := iv306aOpenSocks(t, bobPort, echoPort)
		aliceConn.exchange(t, "alice-init")
		bobConn.exchange(t, "bob-init")
		iv306aWaitSession(t, corePtr, "alice-direct", uint64(alice.Id))

		// Commit a credential update through the low-level client save (no
		// ConfigService plan), then call the direct production entry used by
		// cron/reset handlers: InboundService.UpdateInboundsUsers(db, ids).
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		var row model.Client
		if err := tx.First(&row, alice.Id).Error; err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		data := clientEditPayload(t, row, func(p map[string]any) {
			p["uuid"] = uuidNew
			p["config"] = map[string]any{"vless": map[string]any{"name": "alice-direct", "uuid": uuidNew, "flow": ""}}
		})
		if _, err := (&ClientService{}).Save(tx, "edit", data, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("direct client edit: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if err := (&InboundService{}).UpdateInboundsUsers(db, []uint{inbound.Id}); err != nil {
			t.Fatalf("direct UpdateInboundsUsers: %v", err)
		}
		state, result := latestCoreApplyState(t)
		if result.State != "applied" || len(state.Pending) != 0 {
			t.Fatalf("direct update state = %+v pending=%d", result, len(state.Pending))
		}
		exchangeOrClosed(t, aliceConn, true, "direct-old-alice")
		if ok, _ := tryOpenSocks(t, alicePort, echoPort); ok {
			t.Fatal("old alice mux opened new stream after direct UpdateInboundsUsers")
		}
		bobConn.exchange(t, "bob-direct-after")
		newAlicePort := startApplySmuxClient(t, port, uuidNew)
		newAliceConn := iv306aOpenSocks(t, newAlicePort, echoPort)
		newAliceConn.exchange(t, "alice-direct-new")
	})
}
