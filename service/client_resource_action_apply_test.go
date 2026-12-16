package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func actionRotateBody() json.RawMessage {
	return json.RawMessage(`{"action":"rotateCredential","params":{}}`)
}

func actionResetBody() json.RawMessage {
	return json.RawMessage(`{"action":"resetUsage","params":{}}`)
}

func actionAssertNoLeak(t *testing.T, label string, raw []byte, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s leaked sensitive credential/config value", label)
		}
	}
}

func actionSubscriptionFixture(t *testing.T, db *gorm.DB, clientID uint) (model.SubscriptionGroup, model.SubscriptionMember) {
	t.Helper()
	group := model.SubscriptionGroup{
		SubID: fmt.Sprintf("sub-action-%d", clientID), ShortCode: fmt.Sprintf("sca%d", clientID),
		Name: "action-subscription", CustomerName: "action-customer", BatchId: "action-batch", CreatedAt: time.Now().Unix(),
	}
	if err := db.Create(&group).Error; err != nil {
		t.Fatalf("create subscription group: %v", err)
	}
	member := model.SubscriptionMember{
		GroupId: group.Id, ClientId: clientID,
		SubID: fmt.Sprintf("mem-action-%d", clientID), ShortCode: fmt.Sprintf("scm%d", clientID),
		CustomerName: "action-customer", CreatedAt: time.Now().Unix(),
	}
	if err := db.Create(&member).Error; err != nil {
		t.Fatalf("create subscription member: %v", err)
	}
	return group, member
}

func actionRotationConfig(name, uuid string) map[string]any {
	return map[string]any{
		"vless":  map[string]any{"name": name, "uuid": uuid, "flow": ""},
		"mixed":  map[string]any{"username": name, "password": "old-mixed-action-pass"},
		"custom": map[string]any{"tag": "keep-action-custom"},
	}
}

func actionStoredConfigMap(t *testing.T, raw json.RawMessage) map[string]map[string]any {
	t.Helper()
	var cfg map[string]map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("stored config is not a protocol object map")
	}
	return cfg
}

func actionWaitError(t *testing.T, ch <-chan *ClientResourceError, label string) *ClientResourceError {
	t.Helper()
	select {
	case ce := <-ch:
		return ce
	case <-time.After(10 * time.Second):
		t.Fatalf("%s timed out", label)
		return nil
	}
}

func TestClientResourceActionRotateCredentialCoreLifecycle(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound1, port1 := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inbound2, port2 := addProductionInboundWithOptions(t, "action-in-2", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const (
			uuidBob = "a8000001-0001-4001-8001-000000000001"
			uuidOld = "a8000001-0001-4001-8001-000000000002"
			uuidNew = "a8000001-0001-4001-8001-000000000003"
		)
		_ = uuidNew
		bob := clientApplyCreateVLESS(t, svc, "action-bob", uuidBob, []uint{inbound1.Id}, nil)
		bobVer := clientApplyVersionString(t, bob.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, bobVer)
		alice := clientApplyCreateVLESS(t, svc, "action-alice", uuidOld, []uint{inbound2.Id, inbound1.Id}, map[string]any{
			"config": actionRotationConfig("action-alice", uuidOld),
		})
		aliceVer := clientApplyVersionString(t, alice.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, aliceVer)
		relBefore, err := loadClientInboundIDs(db, []uint{alice.ID})
		if err != nil || fmt.Sprint(relBefore[alice.ID]) != fmt.Sprint([]uint{inbound2.Id, inbound1.Id}) {
			t.Fatalf("initial authoritative relation order = %v err=%v", relBefore[alice.ID], err)
		}
		group, member := actionSubscriptionFixture(t, db, alice.ID)
		beforeStored := v7ReloadClient(t, db, alice.ID)
		beforeCfg := actionStoredConfigMap(t, beforeStored.Config)

		bobLong := func() *iv306aEchoConn {
			c, _ := clientApplyOpenSmuxStream(t, port1, uuidBob, echoPort, "action-bob-init")
			iv306aWaitSession(t, corePtr, "action-bob", uint64(bob.ID))
			return c
		}()
		aliceOldSocks := startApplySmuxClient(t, port1, uuidOld)
		aliceOldLong1 := iv306aOpenSocks(t, aliceOldSocks, echoPort)
		aliceOldLong1.exchange(t, "action-alice-old-smux-1")
		aliceOldLong2, _ := clientApplyOpenSmuxStream(t, port2, uuidOld, echoPort, "action-alice-old-smux-2")
		aliceTCPPort := iv306aStartClientCore(t, port1, uuidOld)
		aliceOldTCP := iv306aOpenSocks(t, aliceTCPPort, echoPort)
		aliceOldTCP.exchange(t, "action-alice-old-tcp")
		iv306aWaitSession(t, corePtr, "action-alice", uint64(alice.ID))
		boxBefore := corePtr.GetInstance()
		stateBefore, _ := clientApplyStateParts(t, db)
		auditBefore := clientApplyAuditCount(t, db, "rotateCredential", "action-alice")
		atomic.StoreInt64(&LastUpdate, 100)

		rotateRes, ce := svc.ClientAction(alice.ID, actionRotateBody(), "admin", "action-rotate-lifecycle")
		if ce != nil || rotateRes == nil {
			t.Fatalf("rotate lifecycle result nil=%v err=%+v", rotateRes == nil, ce)
		}
		rotateVer := clientApplyVersionString(t, rotateRes.Apply, "applied")
		stateAfter, _ := clientApplyStateParts(t, db)
		if rotateVer != stateBefore.Version+1 || stateAfter.Version != rotateVer || stateAfter.Applied != rotateVer || len(stateAfter.Pending) != 0 {
			t.Fatalf("rotate version/state = ver:%d state ver:%d applied:%d pending:%d before:%d", rotateVer, stateAfter.Version, stateAfter.Applied, len(stateAfter.Pending), stateBefore.Version)
		}
		clientApplyExpectResultState(t, rotateVer, "applied")
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after confirmed rotate = %d, want > 100", got)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("credential rotation reloaded/replaced the whole core box")
		}
		if corePtr.ClientIdentities()["action-alice"] != uint64(alice.ID) {
			t.Fatal("credential rotation changed stable identity mapping")
		}
		if n := clientApplyAuditCount(t, db, "rotateCredential", "action-alice"); n != auditBefore+1 {
			t.Fatalf("rotate audit rows = %d, want %d", n, auditBefore+1)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "action-rotate-lifecycle"), "action idempotency row"); n != 1 {
			t.Fatalf("idempotency rows = %d, want 1", n)
		}
		afterStored := v7ReloadClient(t, db, alice.ID)
		if afterStored.Id != alice.ID || afterStored.Name != beforeStored.Name || afterStored.Enable != beforeStored.Enable {
			t.Fatal("credential rotation changed stable ID/name/enable")
		}
		if afterStored.UUID == beforeStored.UUID || afterStored.UUID == "" {
			t.Fatal("credential rotation did not replace UUID")
		}
		if string(afterStored.Config) == string(beforeStored.Config) {
			t.Fatal("credential rotation did not rewrite config")
		}
		relAfter, err := loadClientInboundIDs(db, []uint{alice.ID})
		if err != nil || fmt.Sprint(relAfter[alice.ID]) != fmt.Sprint(relBefore[alice.ID]) {
			t.Fatalf("rotate changed authoritative relations: %v err=%v", relAfter[alice.ID], err)
		}
		afterCfg := actionStoredConfigMap(t, afterStored.Config)
		if fmt.Sprint(afterCfg["custom"]) != fmt.Sprint(beforeCfg["custom"]) || fmt.Sprint(afterCfg["custom"]["tag"]) != "keep-action-custom" {
			t.Fatal("rotate changed unrelated protocol/custom config")
		}
		if fmt.Sprint(afterCfg["vless"]["uuid"]) != afterStored.UUID {
			t.Fatal("rotated vless config does not match new unified UUID")
		}
		oldMixedPass := fmt.Sprint(beforeCfg["mixed"]["password"])
		newMixedPass := fmt.Sprint(afterCfg["mixed"]["password"])
		if oldMixedPass == "" || newMixedPass == "" || newMixedPass == oldMixedPass {
			t.Fatal("rotate did not update mixed password")
		}
		var groupAfter model.SubscriptionGroup
		var memberAfter model.SubscriptionMember
		if err := db.First(&groupAfter, group.Id).Error; err != nil {
			t.Fatalf("subscription group missing after rotate: %v", err)
		}
		if err := db.First(&memberAfter, member.Id).Error; err != nil {
			t.Fatalf("subscription member missing after rotate: %v", err)
		}
		if groupAfter.SubID != group.SubID || groupAfter.Name != group.Name || memberAfter.ClientId != alice.ID || memberAfter.GroupId != group.Id || memberAfter.SubID != member.SubID {
			t.Fatal("rotate changed subscription group/member")
		}

		resJSON, _ := json.Marshal(rotateRes)
		var auditRow model.Changes
		if err := db.Where("key = ? AND action = ? AND obj LIKE ?", "clients", "rotateCredential", "%action-alice%").Order("id desc").First(&auditRow).Error; err != nil {
			t.Fatal(err)
		}
		var idemRow model.ClientIdempotency
		if err := db.Where("idem_key = ?", "action-rotate-lifecycle").First(&idemRow).Error; err != nil {
			t.Fatal(err)
		}
		secrets := []string{beforeStored.UUID, afterStored.UUID, oldMixedPass, newMixedPass, "keep-action-custom"}
		actionAssertNoLeak(t, "rotate response", resJSON, secrets...)
		actionAssertNoLeak(t, "rotate audit", auditRow.Obj, secrets...)
		actionAssertNoLeak(t, "rotate idempotency result", []byte(idemRow.Result), secrets...)
		// Stored idempotency result contains the predicted pending version.
		var storedResult ClientWriteResult
		if err := json.Unmarshal([]byte(idemRow.Result), &storedResult); err != nil {
			t.Fatalf("decode stored rotate result: %v", err)
		}
		if storedResult.Apply.State != "pending" || storedResult.Apply.Version != fmt.Sprint(rotateVer) {
			t.Fatalf("stored rotate apply = %+v, want pending/%d", storedResult.Apply, rotateVer)
		}

		// Old same-ID local mux retry uses the original local port and is strictly rejected.
		clientApplyAssertTargetRejected(t, aliceOldSocks, echoPort, 4*time.Second, "old same-id local mux after rotate")
		clientApplyRejectNewMuxCredential(t, port1, uuidOld, echoPort, "old credential new smux after rotate")
		clientApplyAssertEstablishedStreamClosed(t, aliceOldLong1, "action-alice-old-smux-1-after-rotate", "old smux stream 1 after rotate")
		clientApplyAssertEstablishedStreamClosed(t, aliceOldLong2, "action-alice-old-smux-2-after-rotate", "old smux stream 2 after rotate")
		clientApplyAssertEstablishedStreamClosed(t, aliceOldTCP, "action-alice-old-tcp-after-rotate", "old TCP stream after rotate")
		bobLong.exchange(t, "action-bob-after-alice-rotate")

		newLong1, _ := clientApplyOpenSmuxStream(t, port1, afterStored.UUID, echoPort, "action-alice-new-1")
		defer newLong1.conn.Close()
		newLong2, _ := clientApplyOpenSmuxStream(t, port2, afterStored.UUID, echoPort, "action-alice-new-2")
		defer newLong2.conn.Close()
		newTCPPort := iv306aStartClientCore(t, port1, afterStored.UUID)
		newTCPConn := iv306aOpenSocks(t, newTCPPort, echoPort)
		defer newTCPConn.conn.Close()
		newTCPConn.exchange(t, "action-alice-new-tcp")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("rotated credential changed the core box")
		}
	})
}

func TestClientResourceActionRotateCredentialPendingReplayMaintenanceAndRecreate(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const (
			uuidAlice = "b8000001-0001-4001-8001-000000000001"
			uuidCarol = "b8000001-0001-4001-8001-000000000002"
			uuidAgain = "b8000001-0001-4001-8001-000000000003"
		)
		alice := clientApplyCreateVLESS(t, svc, "action-alice", uuidAlice, []uint{inbound.Id}, nil)
		aliceVer := clientApplyVersionString(t, alice.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, aliceVer)
		aliceOldSocks := startApplySmuxClient(t, port, uuidAlice)
		aliceOldLong := iv306aOpenSocks(t, aliceOldSocks, echoPort)
		aliceOldLong.exchange(t, "action-alice-old-before-pending")
		boxBefore := corePtr.GetInstance()

		atomic.StoreInt64(&LastUpdate, 100)
		stateBefore, _ := clientApplyStateParts(t, db)
		auditBefore := clientApplyAuditCount(t, db, "rotateCredential", "action-alice")
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		pendingRes, ce := svc.ClientAction(alice.ID, actionRotateBody(), "admin", "action-rotate-pending")
		if ce != nil || pendingRes == nil {
			coreApplySkipPublishHook = nil
			t.Fatalf("pending rotate result nil=%v err=%+v", pendingRes == nil, ce)
		}
		pendingVer := clientApplyVersionString(t, pendingRes.Apply, "pending")
		statePending, _ := clientApplyStateParts(t, db)
		if statePending.Version != stateBefore.Version+1 || pendingVer != statePending.Version || len(statePending.Pending) != 1 {
			coreApplySkipPublishHook = nil
			t.Fatalf("pending rotate state = ver:%d pending:%d resultVer:%d before:%d", statePending.Version, len(statePending.Pending), pendingVer, stateBefore.Version)
		}
		req := statePending.Pending[0].Req
		if fmt.Sprint(req.InboundIDs) != fmt.Sprint([]uint{inbound.Id}) || !req.IdentityChanged || req.ReloadConfig || req.SyncLimits || len(req.RevokeClientIDs) != 0 || len(req.InboundUpsertIDs) != 0 || len(req.OutboundUpsertIDs) != 0 {
			coreApplySkipPublishHook = nil
			t.Fatalf("rotate minimal CoreApplyRequest = %+v", req)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			coreApplySkipPublishHook = nil
			t.Fatalf("LastUpdate after confirmed pending rotate = %d", got)
		}
		if clientApplyAuditCount(t, db, "rotateCredential", "action-alice") != auditBefore+1 {
			coreApplySkipPublishHook = nil
			t.Fatal("pending rotate audit missing")
		}
		pendingStored := v7ReloadClient(t, db, alice.ID)
		if pendingStored.UUID == uuidAlice {
			coreApplySkipPublishHook = nil
			t.Fatal("pending rotate did not commit new credential")
		}
		coreApplySkipPublishHook = nil
		lastBeforeReplay := atomic.LoadInt64(&LastUpdate)
		aliceOldLong.exchange(t, "action-alice-old-before-skip-reconcile")
		clientApplyRejectNewMuxCredential(t, port, pendingStored.UUID, echoPort, "new credential before skip-publish reconcile")

		replayPending, ce := svc.ClientAction(alice.ID, actionRotateBody(), "admin", "action-rotate-pending")
		if ce != nil || replayPending == nil {
			t.Fatalf("pending replay result nil=%v err=%+v", replayPending == nil, ce)
		}
		if replayVer := clientApplyVersionString(t, replayPending.Apply, "pending"); replayVer != pendingVer {
			t.Fatalf("pending replay version = %d, want %d", replayVer, pendingVer)
		}
		if got := v7ReloadClient(t, db, alice.ID); got.UUID != pendingStored.UUID || string(got.Config) != string(pendingStored.Config) {
			t.Fatal("pending replay rotated credential again")
		}
		stateStillPending, _ := clientApplyStateParts(t, db)
		if stateStillPending.Version != statePending.Version || len(stateStillPending.Pending) != 1 || atomic.LoadInt64(&LastUpdate) != lastBeforeReplay || clientApplyAuditCount(t, db, "rotateCredential", "action-alice") != auditBefore+1 {
			t.Fatal("pending replay wrote audit/version/LastUpdate or changed pending")
		}
		aliceOldLong.exchange(t, "action-alice-old-after-pending-replay")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("pending replay replaced core box or published")
		}

		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore reconcile pending rotate: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, pendingVer)
		clientApplyExpectResultState(t, pendingVer, "applied")
		lastBeforeAppliedReplay := atomic.LoadInt64(&LastUpdate)
		replayApplied, ce := svc.ClientAction(alice.ID, actionRotateBody(), "admin", "action-rotate-pending")
		if ce != nil || replayApplied == nil {
			t.Fatalf("applied replay result nil=%v err=%+v", replayApplied == nil, ce)
		}
		if replayVer := clientApplyVersionString(t, replayApplied.Apply, "applied"); replayVer != pendingVer {
			t.Fatalf("applied replay version = %d, want %d", replayVer, pendingVer)
		}
		if got := v7ReloadClient(t, db, alice.ID); got.UUID != pendingStored.UUID {
			t.Fatal("applied replay rotated credential again")
		}
		if atomic.LoadInt64(&LastUpdate) != lastBeforeAppliedReplay || clientApplyAuditCount(t, db, "rotateCredential", "action-alice") != auditBefore+1 {
			t.Fatal("applied replay wrote audit/LastUpdate")
		}
		clientApplyAssertTargetRejected(t, aliceOldSocks, echoPort, 4*time.Second, "old same-id local mux after pending reconcile")
		clientApplyAssertEstablishedStreamClosed(t, aliceOldLong, "action-alice-old-after-pending-reconcile", "old smux stream after pending reconcile")
		aliceNewLong, _ := clientApplyOpenSmuxStream(t, port, pendingStored.UUID, echoPort, "action-alice-new-after-pending-reconcile")
		defer aliceNewLong.conn.Close()

		// Maintenance/stopped registration with replay.
		carol := clientApplyCreateVLESS(t, svc, "action-carol", uuidCarol, []uint{inbound.Id}, nil)
		carolVer := clientApplyVersionString(t, carol.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, carolVer)
		if err := (&ConfigService{}).SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		atomic.StoreInt64(&LastUpdate, 100)
		maintRes, ce := svc.ClientAction(carol.ID, actionRotateBody(), "admin", "action-rotate-maint")
		if ce != nil || maintRes == nil {
			t.Fatalf("maintenance rotate result nil=%v err=%+v", maintRes == nil, ce)
		}
		maintVer := clientApplyVersionString(t, maintRes.Apply, "pending")
		stateMaint, _ := clientApplyStateParts(t, db)
		if len(stateMaint.Pending) != 1 || stateMaint.Pending[0].Version != maintVer || corePtr.IsRunning() {
			t.Fatalf("maintenance rotate state pending=%d running=%v", len(stateMaint.Pending), corePtr.IsRunning())
		}
		maintStored := v7ReloadClient(t, db, carol.ID)
		if maintStored.UUID == uuidCarol {
			t.Fatal("maintenance rotate did not persist rotated credential")
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after confirmed maintenance rotate = %d", got)
		}
		maintLU := atomic.LoadInt64(&LastUpdate)
		replayMaint, ce := svc.ClientAction(carol.ID, actionRotateBody(), "admin", "action-rotate-maint")
		if ce != nil || replayMaint == nil {
			t.Fatalf("maintenance replay nil=%v err=%+v", replayMaint == nil, ce)
		}
		if v := clientApplyVersionString(t, replayMaint.Apply, "pending"); v != maintVer {
			t.Fatalf("maintenance replay version = %d, want %d", v, maintVer)
		}
		if got := v7ReloadClient(t, db, carol.ID); got.UUID != maintStored.UUID {
			t.Fatal("maintenance replay rotated credential again")
		}
		if atomic.LoadInt64(&LastUpdate) != maintLU {
			t.Fatal("maintenance replay changed LastUpdate")
		}
		if err := (&ConfigService{}).SetMaintenance(false); err != nil {
			t.Fatalf("maintenance off: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core did not start on maintenance off")
		}
		clientApplyExpectIdleApplied(t, db, maintVer)
		replayMaintApplied, ce := svc.ClientAction(carol.ID, actionRotateBody(), "admin", "action-rotate-maint")
		if ce != nil || replayMaintApplied == nil {
			t.Fatalf("maintenance applied replay nil=%v err=%+v", replayMaintApplied == nil, ce)
		}
		if v := clientApplyVersionString(t, replayMaintApplied.Apply, "applied"); v != maintVer {
			t.Fatalf("maintenance applied replay version = %d, want %d", v, maintVer)
		}
		clientApplyRejectNewMuxCredential(t, port, uuidCarol, echoPort, "old credential after maintenance rotate")
		carolNewLong, _ := clientApplyOpenSmuxStream(t, port, maintStored.UUID, echoPort, "action-carol-new-after-maint")
		defer carolNewLong.conn.Close()

		// Persistent old result after delete + same-name recreate must not bind
		// the new ID/credentials or write anything.
		deleteVerRes, ce := svc.DeleteClient(alice.ID, "admin")
		if ce != nil {
			t.Fatalf("delete rotated alice: %+v", ce)
		}
		_ = clientApplyVersionString(t, deleteVerRes.Apply, "applied")
		recreated := clientApplyCreateVLESS(t, svc, "action-alice", uuidAgain, []uint{inbound.Id}, nil)
		if recreated.ID == alice.ID {
			t.Fatalf("same-name recreate reused id %d", alice.ID)
		}
		recreateVer := clientApplyVersionString(t, recreated.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, recreateVer)
		recreatedBefore := v7ReloadClient(t, db, recreated.ID)
		stateBeforeOldReplay, _ := clientApplyStateParts(t, db)
		auditBeforeOldReplay := clientApplyAuditCount(t, db, "rotateCredential", "action-alice")
		lastBeforeOldReplay := atomic.LoadInt64(&LastUpdate)
		oldReplay, ce := svc.ClientAction(alice.ID, actionRotateBody(), "admin", "action-rotate-pending")
		if ce != nil || oldReplay == nil {
			t.Fatalf("old persistent replay nil=%v err=%+v", oldReplay == nil, ce)
		}
		if oldReplay.ID != alice.ID {
			t.Fatalf("old persistent replay id = %d, want %d", oldReplay.ID, alice.ID)
		}
		if v := clientApplyVersionString(t, oldReplay.Apply, "applied"); v != pendingVer {
			t.Fatalf("old persistent replay version = %d, want %d", v, pendingVer)
		}
		recreatedAfter := v7ReloadClient(t, db, recreated.ID)
		if recreatedAfter.UUID != recreatedBefore.UUID || string(recreatedAfter.Config) != string(recreatedBefore.Config) {
			t.Fatal("old persistent replay rotated the recreated client")
		}
		stateAfterOldReplay, _ := clientApplyStateParts(t, db)
		if stateAfterOldReplay.Version != stateBeforeOldReplay.Version || atomic.LoadInt64(&LastUpdate) != lastBeforeOldReplay || clientApplyAuditCount(t, db, "rotateCredential", "action-alice") != auditBeforeOldReplay {
			t.Fatal("old persistent replay wrote version/audit/LastUpdate")
		}
	})
}

func TestClientResourceActionRotateCredentialIdempotencyAndConcurrency(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const (
			uuidAlice = "c8000001-0001-4001-8001-000000000001"
			uuidBob   = "c8000001-0001-4001-8001-000000000002"
			uuidDave  = "c8000001-0001-4001-8001-000000000003"
			uuidEve   = "c8000001-0001-4001-8001-000000000004"
			uuidEve2  = "c8000001-0001-4001-8001-000000000005"
		)
		alice := clientApplyCreateVLESS(t, svc, "action-alice", uuidAlice, []uint{inbound.Id}, nil)
		aliceInitVer := clientApplyVersionString(t, alice.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, aliceInitVer)

		// Serialization/replay/conflict/cross-admin/cross-action.
		auditBefore := clientApplyAuditCount(t, db, "rotateCredential", "action-alice")
		res1, ce := svc.ClientAction(alice.ID, actionRotateBody(), "admin", "serial-key")
		if ce != nil || res1 == nil {
			t.Fatalf("serial rotate nil=%v err=%+v", res1 == nil, ce)
		}
		v1 := clientApplyVersionString(t, res1.Apply, "applied")
		stored1 := v7ReloadClient(t, db, alice.ID)
		state1, _ := clientApplyStateParts(t, db)
		last1 := atomic.LoadInt64(&LastUpdate)
		replay1, ce := svc.ClientAction(alice.ID, actionRotateBody(), "admin", "serial-key")
		if ce != nil || replay1 == nil || replay1.ID != alice.ID {
			t.Fatalf("serial replay nil=%v err=%+v", replay1 == nil, ce)
		}
		if rv := clientApplyVersionString(t, replay1.Apply, "applied"); rv != v1 {
			t.Fatalf("serial replay version = %d, want %d", rv, v1)
		}
		if got := v7ReloadClient(t, db, alice.ID); got.UUID != stored1.UUID {
			t.Fatal("serial replay rotated credential again")
		}
		if stateAfterReplay, _ := clientApplyStateParts(t, db); stateAfterReplay.Version != state1.Version || atomic.LoadInt64(&LastUpdate) != last1 || clientApplyAuditCount(t, db, "rotateCredential", "action-alice") != auditBefore+1 {
			t.Fatal("serial replay wrote version/audit/LastUpdate")
		}
		if _, ce := svc.ClientAction(alice.ID, actionResetBody(), "admin", "serial-key"); ce == nil || ce.Code != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("same key different action = %+v", ce)
		}
		if err := db.Create(&model.User{Username: "action-admin2", Password: "x"}).Error; err != nil {
			t.Fatal(err)
		}
		resAdmin2, ce := svc.ClientAction(alice.ID, actionRotateBody(), "action-admin2", "serial-key")
		if ce != nil || resAdmin2 == nil {
			t.Fatalf("cross-admin same key nil=%v err=%+v", resAdmin2 == nil, ce)
		}
		v2 := clientApplyVersionString(t, resAdmin2.Apply, "applied")
		if v2 <= v1 {
			t.Fatalf("cross-admin did not create separate version: %d <= %d", v2, v1)
		}
		stored2 := v7ReloadClient(t, db, alice.ID)
		if stored2.UUID == stored1.UUID {
			t.Fatal("cross-admin same key did not rotate separately")
		}
		if n := clientApplyAuditCount(t, db, "rotateCredential", "action-alice"); n != auditBefore+2 {
			t.Fatalf("cross-admin audit count = %d, want %d", n, auditBefore+2)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "serial-key"), "serial-key idempotency rows"); n != 2 {
			t.Fatalf("serial-key idempotency rows = %d, want 2 (per actor)", n)
		}

		// Concurrent same-key rotate on the same client: one rotation/version/audit;
		// both callers see the same stable version.
		bob := clientApplyCreateVLESS(t, svc, "action-bob", uuidBob, []uint{inbound.Id}, nil)
		bobInitVer := clientApplyVersionString(t, bob.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, bobInitVer)
		bobBefore := v7ReloadClient(t, db, bob.ID)
		bobAuditBefore := clientApplyAuditCount(t, db, "rotateCredential", "action-bob")
		stateBeforeConcurrent, _ := clientApplyStateParts(t, db)
		start := make(chan struct{})
		var ready sync.WaitGroup
		ready.Add(2)
		errs := make(chan *ClientResourceError, 2)
		results := make(chan *ClientWriteResult, 2)
		for i := 0; i < 2; i++ {
			go func() {
				ready.Done()
				<-start
				res, ce := svc.ClientAction(bob.ID, actionRotateBody(), "admin", "concurrent-same-key")
				results <- res
				errs <- ce
			}()
		}
		ready.Wait()
		close(start)
		var concurrentVer uint64
		for i := 0; i < 2; i++ {
			ce := actionWaitError(t, errs, "concurrent same-key rotate")
			if ce != nil {
				t.Fatalf("concurrent same-key rotate error = %+v", ce)
			}
			select {
			case res := <-results:
				if res == nil {
					t.Fatal("concurrent same-key rotate nil result")
				}
				v := actionVersionAnyReconciled(t, res.Apply)
				if v == 0 {
					t.Fatal("concurrent same-key rotate version zero")
				}
				if concurrentVer == 0 {
					concurrentVer = v
				} else if concurrentVer != v {
					t.Fatalf("concurrent same-key versions = %d/%d", concurrentVer, v)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("concurrent same-key rotate result timed out")
			}
		}
		bobAfter := v7ReloadClient(t, db, bob.ID)
		if bobAfter.UUID == bobBefore.UUID {
			t.Fatal("concurrent same-key rotate did not commit rotation")
		}
		if n := clientApplyAuditCount(t, db, "rotateCredential", "action-bob"); n != bobAuditBefore+1 {
			t.Fatalf("concurrent same-key audit count = %d, want %d", n, bobAuditBefore+1)
		}
		stateAfterConcurrent, _ := clientApplyStateParts(t, db)
		if stateAfterConcurrent.Version != stateBeforeConcurrent.Version+1 || concurrentVer != stateAfterConcurrent.Version {
			t.Fatalf("concurrent same-key version state = %d result=%d before=%d", stateAfterConcurrent.Version, concurrentVer, stateBeforeConcurrent.Version)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "concurrent-same-key"), "concurrent-same-key idempotency rows"); n != 1 {
			t.Fatalf("concurrent same-key idempotency rows = %d, want 1", n)
		}
		finalBob, ce := svc.ClientAction(bob.ID, actionRotateBody(), "admin", "concurrent-same-key")
		if ce != nil || finalBob == nil {
			t.Fatalf("post-concurrent replay nil=%v err=%+v", finalBob == nil, ce)
		}
		if v := clientApplyVersionString(t, finalBob.Apply, "applied"); v != concurrentVer {
			t.Fatalf("post-concurrent replay version = %d, want %d", v, concurrentVer)
		}
		if got := v7ReloadClient(t, db, bob.ID); got.UUID != bobAfter.UUID {
			t.Fatal("post-concurrent replay rotated credential")
		}

		// Concurrent same-key on different clients: one winner, one explicit conflict;
		// the loser rotates nothing and cannot leave audit/version/idempotency residue.
		dave := clientApplyCreateVLESS(t, svc, "action-dave", uuidDave, []uint{inbound.Id}, nil)
		eve := clientApplyCreateVLESS(t, svc, "action-eve", uuidEve, []uint{inbound.Id}, nil)
		if v := clientApplyVersionString(t, dave.Apply, "applied"); v == 0 {
			t.Fatal("initial dave version zero")
		}
		if v := clientApplyVersionString(t, eve.Apply, "applied"); v == 0 {
			t.Fatal("initial eve version zero")
		}
		daveBefore := v7ReloadClient(t, db, dave.ID)
		eveBefore := v7ReloadClient(t, db, eve.ID)
		daveAuditBefore := clientApplyAuditCount(t, db, "rotateCredential", "action-dave")
		eveAuditBefore := clientApplyAuditCount(t, db, "rotateCredential", "action-eve")
		stateBeforeConflict, _ := clientApplyStateParts(t, db)
		conflictStart := make(chan struct{})
		var readyConflict sync.WaitGroup
		readyConflict.Add(2)
		type rotateOutcome struct {
			which string
			err   *ClientResourceError
		}
		outcomes := make(chan rotateOutcome, 2)
		go func() {
			readyConflict.Done()
			<-conflictStart
			_, ce := svc.ClientAction(dave.ID, actionRotateBody(), "admin", "concurrent-conflict-key")
			outcomes <- rotateOutcome{"dave", ce}
		}()
		go func() {
			readyConflict.Done()
			<-conflictStart
			_, ce := svc.ClientAction(eve.ID, actionRotateBody(), "admin", "concurrent-conflict-key")
			outcomes <- rotateOutcome{"eve", ce}
		}()
		readyConflict.Wait()
		close(conflictStart)
		var winner, loser string
		for i := 0; i < 2; i++ {
			select {
			case out := <-outcomes:
				if out.err == nil {
					if winner != "" {
						t.Fatalf("both concurrent conflicting clients succeeded: %s and %s", winner, out.which)
					}
					winner = out.which
				} else {
					if out.err.Code != "IDEMPOTENCY_CONFLICT" {
						t.Fatalf("concurrent conflict loser error = %+v", out.err)
					}
					if loser != "" {
						t.Fatal("both concurrent conflicting clients returned conflict")
					}
					loser = out.which
				}
			case <-time.After(10 * time.Second):
				t.Fatal("concurrent conflict timed out")
			}
		}
		if winner == "" || loser == "" {
			t.Fatalf("concurrent conflict outcomes winner=%q loser=%q", winner, loser)
		}
		daveAfter := v7ReloadClient(t, db, dave.ID)
		eveAfter := v7ReloadClient(t, db, eve.ID)
		if winner == "dave" {
			if daveAfter.UUID == daveBefore.UUID || eveAfter.UUID != eveBefore.UUID {
				t.Fatal("concurrent conflict winner/loser credentials wrong")
			}
			if clientApplyAuditCount(t, db, "rotateCredential", "action-dave") != daveAuditBefore+1 || clientApplyAuditCount(t, db, "rotateCredential", "action-eve") != eveAuditBefore {
				t.Fatal("concurrent conflict audit winner/loser wrong")
			}
		} else {
			if eveAfter.UUID == eveBefore.UUID || daveAfter.UUID != daveBefore.UUID {
				t.Fatal("concurrent conflict winner/loser credentials wrong")
			}
			if clientApplyAuditCount(t, db, "rotateCredential", "action-eve") != eveAuditBefore+1 || clientApplyAuditCount(t, db, "rotateCredential", "action-dave") != daveAuditBefore {
				t.Fatal("concurrent conflict audit winner/loser wrong")
			}
		}
		if stateAfterConflict, _ := clientApplyStateParts(t, db); stateAfterConflict.Version != stateBeforeConflict.Version+1 {
			t.Fatalf("concurrent conflict version = %d, want %d", stateAfterConflict.Version, stateBeforeConflict.Version+1)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "concurrent-conflict-key"), "concurrent-conflict-key idempotency rows"); n != 1 {
			t.Fatalf("concurrent conflict idempotency rows = %d, want 1", n)
		}

		// Corrupt versioned stored result is rejected without side effects.
		corruptClient := clientApplyCreateVLESS(t, svc, "action-corrupt", uuidEve2, []uint{inbound.Id}, nil)
		if v := clientApplyVersionString(t, corruptClient.Apply, "applied"); v == 0 {
			t.Fatal("initial corrupt client version zero")
		}
		corruptRes, ce := svc.ClientAction(corruptClient.ID, actionRotateBody(), "admin", "corrupt-key")
		if ce != nil || corruptRes == nil {
			t.Fatalf("corrupt fixture rotate nil=%v err=%+v", corruptRes == nil, ce)
		}
		corruptVer := clientApplyVersionString(t, corruptRes.Apply, "applied")
		corruptStored := v7ReloadClient(t, db, corruptClient.ID)
		auditBeforeCorrupt := clientApplyAuditCount(t, db, "rotateCredential", "action-corrupt")
		stateBeforeCorrupt, _ := clientApplyStateParts(t, db)
		for _, badVersion := range []string{"01", "0", "+5", "abc", "18446744073709551616"} {
			var row model.ClientIdempotency
			if err := db.Where("idem_key = ?", "corrupt-key").First(&row).Error; err != nil {
				t.Fatal(err)
			}
			resultObj := map[string]any{
				"id": corruptClient.ID, "changes": map[string]any{"credentialRotated": true},
				"apply": map[string]any{"state": "pending", "version": badVersion},
			}
			raw, _ := json.Marshal(resultObj)
			if err := db.Model(&model.ClientIdempotency{}).Where("id = ?", row.Id).Update("result", string(raw)).Error; err != nil {
				t.Fatal(err)
			}
			if res, ce := svc.ClientAction(corruptClient.ID, actionRotateBody(), "admin", "corrupt-key"); res != nil || ce == nil || ce.Code != "IDEMPOTENCY_CORRUPT" {
				t.Fatalf("corrupt stored version %q = res:%v ce:%+v", badVersion, res == nil, ce)
			}
			if got := v7ReloadClient(t, db, corruptClient.ID); got.UUID != corruptStored.UUID {
				t.Fatalf("corrupt stored version %q rotated credential", badVersion)
			}
		}
		_ = corruptVer
		stateAfterCorrupt, _ := clientApplyStateParts(t, db)
		if stateAfterCorrupt.Version != stateBeforeCorrupt.Version || clientApplyAuditCount(t, db, "rotateCredential", "action-corrupt") != auditBeforeCorrupt {
			t.Fatal("corrupt replay wrote version/audit")
		}
	})
}

func TestClientResourceActionRotateCredentialLegacyResultReplay(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		// Legacy result without a version keeps its old contract and is not bound to
		// any current/latest core apply version.
		db, inbound, _ := setupProductionApplyCore(t, nil)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const uuidLegacy = "c8000001-0001-4001-8001-000000000006"
		legacy := clientApplyCreateVLESS(t, svc, "action-legacy", uuidLegacy, []uint{inbound.Id}, nil)
		if v := clientApplyVersionString(t, legacy.Apply, "applied"); v == 0 {
			t.Fatal("initial legacy version zero")
		}
		dbFirst := v7ReloadClient(t, db, legacy.ID)
		stateBeforeLegacy, _ := clientApplyStateParts(t, db)
		auditBeforeLegacy := clientApplyAuditCount(t, db, "rotateCredential", "action-legacy")
		var admin model.User
		if err := db.Where("username = ?", "admin").First(&admin).Error; err != nil {
			t.Fatal(err)
		}
		legacyResult := fmt.Sprintf(`{"id":%d,"changes":{"credentialRotated":true},"apply":{"state":"pending"}}`, legacy.ID)
		legacyHash := clientRequestHash("action", legacy.ID, "rotateCredential", nil, map[string]any{})
		if err := db.Create(&model.ClientIdempotency{
			ActorId: admin.Id, IdemKey: "legacy-action-key", RequestHash: legacyHash, Kind: "action", Result: legacyResult, CreatedAt: time.Now().Unix(),
		}).Error; err != nil {
			t.Fatalf("create legacy result fixture: %v", err)
		}
		lastBeforeLegacy := atomic.LoadInt64(&LastUpdate)
		legacyReplay, ce := svc.ClientAction(legacy.ID, actionRotateBody(), "admin", "legacy-action-key")
		if ce != nil || legacyReplay == nil {
			t.Fatalf("legacy replay nil=%v err=%+v", legacyReplay == nil, ce)
		}
		if legacyReplay.Apply.State != "pending" || legacyReplay.Apply.Version != "" {
			t.Fatalf("legacy result apply = %+v, want legacy pending without version", legacyReplay.Apply)
		}
		if got := v7ReloadClient(t, db, legacy.ID); got.UUID != dbFirst.UUID {
			t.Fatal("legacy replay rotated credential")
		}
		if stateAfterLegacy, _ := clientApplyStateParts(t, db); stateAfterLegacy.Version != stateBeforeLegacy.Version || atomic.LoadInt64(&LastUpdate) != lastBeforeLegacy || clientApplyAuditCount(t, db, "rotateCredential", "action-legacy") != auditBeforeLegacy {
			t.Fatal("legacy replay wrote version/LastUpdate/audit")
		}
	})
}

func TestClientResourceActionRotateCredentialFailuresAndUncertainCommit(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		previousCommit := clientResourceCommit
		t.Cleanup(func() { clientResourceCommit = previousCommit; coreApplyApplyHook = nil })
		const (
			uuidPreval = "d8000001-0001-4001-8001-000000000001"
			uuidCommit = "d8000001-0001-4001-8001-000000000002"
			uuidAck    = "d8000001-0001-4001-8001-000000000003"
			uuidUnc    = "d8000001-0001-4001-8001-000000000004"
			uuidApply  = "d8000001-0001-4001-8001-000000000005"
		)

		// Real 05 prevalidation failure rolls back rotation, audit, idempotency,
		// version and LastUpdate; restoring the fixture lets the same key retry.
		preval := clientApplyCreateVLESS(t, svc, "action-preval", uuidPreval, []uint{inbound.Id}, nil)
		prevalInit := clientApplyVersionString(t, preval.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, prevalInit)
		var originalInbound model.Inbound
		if err := db.First(&originalInbound, inbound.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("type", "not-a-protocol").Error; err != nil {
			t.Fatal(err)
		}
		prevalBefore := v7ReloadClient(t, db, preval.ID)
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforePreval, _ := clientApplyStateParts(t, db)
		auditBeforePreval := clientApplyAuditCount(t, db, "rotateCredential", "action-preval")
		if res, ce := svc.ClientAction(preval.ID, actionRotateBody(), "admin", "action-preval-key"); res != nil || ce == nil || ce.Code != "CONFIG_INVALID" {
			_ = db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("type", originalInbound.Type).Error
			t.Fatalf("prevalidation rotate = res:%v ce:%+v, want CONFIG_INVALID", res == nil, ce)
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("type", originalInbound.Type).Error; err != nil {
			t.Fatal(err)
		}
		prevalAfter := v7ReloadClient(t, db, preval.ID)
		if prevalAfter.UUID != prevalBefore.UUID || string(prevalAfter.Config) != string(prevalBefore.Config) {
			t.Fatal("prevalidation failure left rotated credential in client row")
		}
		stateAfterPreval, _ := clientApplyStateParts(t, db)
		if stateAfterPreval.Version != stateBeforePreval.Version || len(stateAfterPreval.Pending) != 0 || atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "rotateCredential", "action-preval") != auditBeforePreval ||
			clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "action-preval-key"), "preval idempotency row") != 0 {
			t.Fatal("prevalidation failure changed version/LastUpdate/audit/idempotency")
		}
		prevalOldLong, _ := clientApplyOpenSmuxStream(t, port, uuidPreval, echoPort, "action-preval-old-still-works")
		defer prevalOldLong.conn.Close()
		prevalRetry, ce := svc.ClientAction(preval.ID, actionRotateBody(), "admin", "action-preval-key")
		if ce != nil || prevalRetry == nil {
			t.Fatalf("prevalidation retry nil=%v err=%+v", prevalRetry == nil, ce)
		}
		prevalVer := clientApplyVersionString(t, prevalRetry.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, prevalVer)
		prevalStored := v7ReloadClient(t, db, preval.ID)
		if prevalStored.UUID == uuidPreval {
			t.Fatal("prevalidation retry did not rotate credential")
		}
		clientApplyRejectNewMuxCredential(t, port, uuidPreval, echoPort, "old credential after preval retry")
		prevalNewLong, _ := clientApplyOpenSmuxStream(t, port, prevalStored.UUID, echoPort, "action-preval-new")
		defer prevalNewLong.conn.Close()

		// Explicit pre-commit failure (rollback proven) returns DB_ERROR and leaves
		// no business/idempotency/audit/version/LastUpdate residue.
		commitFail := clientApplyCreateVLESS(t, svc, "action-commitfail", uuidCommit, []uint{inbound.Id}, nil)
		commitInit := clientApplyVersionString(t, commitFail.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, commitInit)
		commitBefore := v7ReloadClient(t, db, commitFail.ID)
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeCommit, _ := clientApplyStateParts(t, db)
		auditBeforeCommit := clientApplyAuditCount(t, db, "rotateCredential", "action-commitfail")
		clientResourceCommit = func(tx *gorm.DB) error { return errors.New("injected pre-commit action failure") }
		if res, ce := svc.ClientAction(commitFail.ID, actionRotateBody(), "admin", "action-commitfail-key"); res != nil || ce == nil || ce.Code != "DB_ERROR" {
			clientResourceCommit = previousCommit
			t.Fatalf("pre-commit rotate failure = res:%v ce:%+v, want DB_ERROR", res == nil, ce)
		}
		clientResourceCommit = previousCommit
		commitAfter := v7ReloadClient(t, db, commitFail.ID)
		stateAfterCommit, _ := clientApplyStateParts(t, db)
		if commitAfter.UUID != commitBefore.UUID || string(commitAfter.Config) != string(commitBefore.Config) ||
			stateAfterCommit.Version != stateBeforeCommit.Version || len(stateAfterCommit.Pending) != 0 ||
			atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "rotateCredential", "action-commitfail") != auditBeforeCommit ||
			clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "action-commitfail-key"), "commitfail idempotency row") != 0 {
			t.Fatal("pre-commit failure left business/audit/version/idempotency/LastUpdate residue")
		}
		commitRetry, ce := svc.ClientAction(commitFail.ID, actionRotateBody(), "admin", "action-commitfail-key")
		if ce != nil || commitRetry == nil {
			t.Fatalf("pre-commit retry nil=%v err=%+v", commitRetry == nil, ce)
		}
		commitVer := clientApplyVersionString(t, commitRetry.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, commitVer)
		commitStored := v7ReloadClient(t, db, commitFail.ID)
		clientApplyRejectNewMuxCredential(t, port, uuidCommit, echoPort, "old credential after commit-failure retry")
		commitNewLong, _ := clientApplyOpenSmuxStream(t, port, commitStored.UUID, echoPort, "action-commitfail-new")
		defer commitNewLong.conn.Close()

		// Real commit succeeded but the commit acknowledgement was lost. The
		// persisted matching result confirms the commit without publishing or
		// touching LastUpdate; watchdog StartCore applies it later and replays
		// reconcile from CoreApplyResultOf without writing again.
		ackLost := clientApplyCreateVLESS(t, svc, "action-acklost", uuidAck, []uint{inbound.Id}, nil)
		ackInit := clientApplyVersionString(t, ackLost.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, ackInit)
		ackOldSocks := startApplySmuxClient(t, port, uuidAck)
		ackOldLong := iv306aOpenSocks(t, ackOldSocks, echoPort)
		ackOldLong.exchange(t, "action-acklost-old-before")
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeAck, _ := clientApplyStateParts(t, db)
		auditBeforeAck := clientApplyAuditCount(t, db, "rotateCredential", "action-acklost")
		clientResourceCommit = func(tx *gorm.DB) error {
			if err := tx.Commit().Error; err != nil {
				return err
			}
			return errors.New("injected lost action commit acknowledgement")
		}
		ackRes, ce := svc.ClientAction(ackLost.ID, actionRotateBody(), "admin", "action-acklost-key")
		clientResourceCommit = previousCommit
		if ce != nil || ackRes == nil {
			t.Fatalf("lost-ack rotate verification nil=%v err=%+v", ackRes == nil, ce)
		}
		ackVer := clientApplyVersionString(t, ackRes.Apply, "pending")
		stateAck, _ := clientApplyStateParts(t, db)
		if stateAck.Version != stateBeforeAck.Version+1 || len(stateAck.Pending) != 1 || stateAck.Pending[0].Version != ackVer {
			t.Fatalf("lost-ack rotate state ver:%d pending:%d resultVer:%d before:%d", stateAck.Version, len(stateAck.Pending), ackVer, stateBeforeAck.Version)
		}
		ackStored := v7ReloadClient(t, db, ackLost.ID)
		if ackStored.UUID == uuidAck {
			t.Fatal("lost-ack rotate did not commit rotated credential")
		}
		if clientApplyAuditCount(t, db, "rotateCredential", "action-acklost") != auditBeforeAck+1 {
			t.Fatal("lost-ack rotate audit mismatch")
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "action-acklost-key"), "acklost idempotency row"); n != 1 {
			t.Fatal("lost-ack rotate idempotency row missing")
		}
		if got := atomic.LoadInt64(&LastUpdate); got != 100 {
			t.Fatalf("lost-ack rotate forged LastUpdate = %d, want 100", got)
		}
		ackOldLong.exchange(t, "action-acklost-old-before-reconcile")
		clientApplyRejectNewMuxCredential(t, port, ackStored.UUID, echoPort, "new credential before lost-ack reconcile")
		lastBeforeAckReplay := atomic.LoadInt64(&LastUpdate)
		ackReplayPending, ce := svc.ClientAction(ackLost.ID, actionRotateBody(), "admin", "action-acklost-key")
		if ce != nil || ackReplayPending == nil {
			t.Fatalf("lost-ack pending replay nil=%v err=%+v", ackReplayPending == nil, ce)
		}
		if v := clientApplyVersionString(t, ackReplayPending.Apply, "pending"); v != ackVer {
			t.Fatalf("lost-ack pending replay version = %d, want %d", v, ackVer)
		}
		if got := v7ReloadClient(t, db, ackLost.ID); got.UUID != ackStored.UUID {
			t.Fatal("lost-ack pending replay rotated credential")
		}
		if atomic.LoadInt64(&LastUpdate) != lastBeforeAckReplay || clientApplyAuditCount(t, db, "rotateCredential", "action-acklost") != auditBeforeAck+1 {
			t.Fatal("lost-ack pending replay wrote LastUpdate/audit")
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore after lost-ack rotate: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, ackVer)
		clientApplyExpectResultState(t, ackVer, "applied")
		ackReplayApplied, ce := svc.ClientAction(ackLost.ID, actionRotateBody(), "admin", "action-acklost-key")
		if ce != nil || ackReplayApplied == nil {
			t.Fatalf("lost-ack applied replay nil=%v err=%+v", ackReplayApplied == nil, ce)
		}
		if v := clientApplyVersionString(t, ackReplayApplied.Apply, "applied"); v != ackVer {
			t.Fatalf("lost-ack applied replay version = %d, want %d", v, ackVer)
		}
		if atomic.LoadInt64(&LastUpdate) != 100 {
			t.Fatalf("lost-ack replay forged LastUpdate = %d, want 100", atomic.LoadInt64(&LastUpdate))
		}
		clientApplyAssertTargetRejected(t, ackOldSocks, echoPort, 4*time.Second, "old same-id local mux after lost-ack reconcile")
		clientApplyAssertEstablishedStreamClosed(t, ackOldLong, "action-acklost-old-after-reconcile", "old smux stream after lost-ack reconcile")
		ackNewLong, _ := clientApplyOpenSmuxStream(t, port, ackStored.UUID, echoPort, "action-acklost-new")
		defer ackNewLong.conn.Close()

		// Commit outcome unknown and no verifiable persisted row must be
		// COMMIT_UNCERTAIN rather than DB_ERROR/no-changes or blind re-execution.
		unc := clientApplyCreateVLESS(t, svc, "action-uncertain", uuidUnc, []uint{inbound.Id}, nil)
		if v := clientApplyVersionString(t, unc.Apply, "applied"); v == 0 {
			t.Fatal("initial uncertain version zero")
		}
		uncBefore := v7ReloadClient(t, db, unc.ID)
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeUnc, _ := clientApplyStateParts(t, db)
		auditBeforeUnc := clientApplyAuditCount(t, db, "rotateCredential", "action-uncertain")
		clientResourceCommit = func(tx *gorm.DB) error {
			_ = tx.Rollback()
			return errors.New("injected uncertain action commit")
		}
		uncRes, ce := svc.ClientAction(unc.ID, actionRotateBody(), "admin", "action-uncertain-key")
		clientResourceCommit = previousCommit
		if uncRes != nil || ce == nil || ce.Code != "COMMIT_UNCERTAIN" {
			t.Fatalf("uncertain commit rotate = res:%v ce:%+v, want COMMIT_UNCERTAIN", uncRes == nil, ce)
		}
		if strings.Contains(strings.ToLower(ce.Message), "no changes were committed") || strings.Contains(ce.Message, "injected") {
			t.Fatalf("uncertain commit message is unsafe or leaks internals: %q", ce.Message)
		}
		uncAfter := v7ReloadClient(t, db, unc.ID)
		stateAfterUnc, _ := clientApplyStateParts(t, db)
		if uncAfter.UUID != uncBefore.UUID || string(uncAfter.Config) != string(uncBefore.Config) ||
			stateAfterUnc.Version != stateBeforeUnc.Version || len(stateAfterUnc.Pending) != 0 ||
			atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "rotateCredential", "action-uncertain") != auditBeforeUnc ||
			clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "action-uncertain-key"), "uncertain idempotency row") != 0 {
			t.Fatal("uncertain commit left business/version/audit/LastUpdate/idempotency residue")
		}
		uncOldLong, _ := clientApplyOpenSmuxStream(t, port, uuidUnc, echoPort, "action-uncertain-old-still-works")
		defer uncOldLong.conn.Close()

		// Post-commit apply failure keeps committed business/version/idempotency,
		// reports failed with the real version, replay does not publish/retry/write,
		// and RetryCoreApply reconciles to applied for later replays.
		applyFail := clientApplyCreateVLESS(t, svc, "action-applyfail", uuidApply, []uint{inbound.Id}, nil)
		if v := clientApplyVersionString(t, applyFail.Apply, "applied"); v == 0 {
			t.Fatal("initial applyfail version zero")
		}
		applyOldLong, _ := clientApplyOpenSmuxStream(t, port, uuidApply, echoPort, "action-applyfail-old-before")
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeApply, _ := clientApplyStateParts(t, db)
		auditBeforeApply := clientApplyAuditCount(t, db, "rotateCredential", "action-applyfail")
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_invalid_auth" && target == inbound.Tag {
				return errors.New("injected rotate revoke failure")
			}
			return nil
		}
		applyRes, ce := svc.ClientAction(applyFail.ID, actionRotateBody(), "admin", "action-applyfail-key")
		if ce != nil || applyRes == nil {
			coreApplyApplyHook = nil
			t.Fatalf("apply-failure rotate returned business error nil=%v err=%+v", applyRes == nil, ce)
		}
		applyVer := clientApplyVersionString(t, applyRes.Apply, "failed")
		if applyVer != stateBeforeApply.Version+1 {
			coreApplyApplyHook = nil
			t.Fatalf("apply-failure rotate version = %d, want %d", applyVer, stateBeforeApply.Version+1)
		}
		clientApplyExpectResultState(t, applyVer, "failed")
		applyStored := v7ReloadClient(t, db, applyFail.ID)
		if applyStored.UUID == uuidApply {
			coreApplyApplyHook = nil
			t.Fatal("apply-failure rotate did not commit business credential")
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			coreApplyApplyHook = nil
			t.Fatalf("apply-failure rotate did not update LastUpdate after confirmed commit: %d", got)
		}
		if clientApplyAuditCount(t, db, "rotateCredential", "action-applyfail") != auditBeforeApply+1 {
			coreApplyApplyHook = nil
			t.Fatal("apply-failure rotate audit mismatch")
		}
		applyLU := atomic.LoadInt64(&LastUpdate)
		replayFailed, ce := svc.ClientAction(applyFail.ID, actionRotateBody(), "admin", "action-applyfail-key")
		if ce != nil || replayFailed == nil {
			coreApplyApplyHook = nil
			t.Fatalf("apply-failure failed replay nil=%v err=%+v", replayFailed == nil, ce)
		}
		if v := clientApplyVersionString(t, replayFailed.Apply, "failed"); v != applyVer {
			coreApplyApplyHook = nil
			t.Fatalf("apply-failure replay version = %d, want %d", v, applyVer)
		}
		if got := v7ReloadClient(t, db, applyFail.ID); got.UUID != applyStored.UUID {
			coreApplyApplyHook = nil
			t.Fatal("apply-failure replay rotated credential")
		}
		stateDuringFailure, _ := clientApplyStateParts(t, db)
		if len(stateDuringFailure.Pending) != 1 || atomic.LoadInt64(&LastUpdate) != applyLU || clientApplyAuditCount(t, db, "rotateCredential", "action-applyfail") != auditBeforeApply+1 {
			coreApplyApplyHook = nil
			t.Fatal("apply-failure replay published/retried or wrote LastUpdate/audit")
		}
		coreApplyApplyHook = nil
		retried, err := RetryCoreApply()
		if err != nil || retried.State != "applied" {
			t.Fatalf("RetryCoreApply after rotate failure = %+v err=%v", retried, err)
		}
		clientApplyExpectIdleApplied(t, db, applyVer)
		replayApplied, ce := svc.ClientAction(applyFail.ID, actionRotateBody(), "admin", "action-applyfail-key")
		if ce != nil || replayApplied == nil {
			t.Fatalf("apply-failure applied replay nil=%v err=%+v", replayApplied == nil, ce)
		}
		if v := clientApplyVersionString(t, replayApplied.Apply, "applied"); v != applyVer {
			t.Fatalf("apply-failure applied replay version = %d, want %d", v, applyVer)
		}
		if got := v7ReloadClient(t, db, applyFail.ID); got.UUID != applyStored.UUID {
			t.Fatal("apply-failure applied replay rotated credential")
		}
		if atomic.LoadInt64(&LastUpdate) != applyLU || clientApplyAuditCount(t, db, "rotateCredential", "action-applyfail") != auditBeforeApply+1 {
			t.Fatal("apply-failure applied replay wrote LastUpdate/audit")
		}
		clientApplyAssertEstablishedStreamClosed(t, applyOldLong, "action-applyfail-old-after-retry", "old smux stream after rotate apply retry")
		clientApplyRejectNewMuxCredential(t, port, uuidApply, echoPort, "old credential after rotate apply retry")
		applyNewLong, _ := clientApplyOpenSmuxStream(t, port, applyStored.UUID, echoPort, "action-applyfail-new")
		defer applyNewLong.conn.Close()
	})
}

func TestClientResourceActionRotateNoInboundAndNullConfig(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, _, _ := setupProductionApplyCore(t, nil)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		const (
			uuidNoInbound = "e8000001-0001-4001-8001-000000000001"
			uuidNull      = "e8000001-0001-4001-8001-000000000002"
		)
		noInbound := clientApplyCreateVLESS(t, svc, "action-no-inbound", uuidNoInbound, []uint{}, map[string]any{
			"config": actionRotationConfig("action-no-inbound", uuidNoInbound),
		})
		if v := clientApplyVersionString(t, noInbound.Apply, "applied"); v == 0 {
			t.Fatal("initial no-inbound version zero")
		}
		stateBefore, _ := clientApplyStateParts(t, db)
		auditBefore := clientApplyAuditCount(t, db, "rotateCredential", "action-no-inbound")
		atomic.StoreInt64(&LastUpdate, 100)
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		res, ce := svc.ClientAction(noInbound.ID, actionRotateBody(), "admin", "action-no-inbound-key")
		if ce != nil || res == nil {
			coreApplySkipPublishHook = nil
			t.Fatalf("no-inbound rotate nil=%v err=%+v", res == nil, ce)
		}
		pendingVer := clientApplyVersionString(t, res.Apply, "pending")
		statePending, _ := clientApplyStateParts(t, db)
		if pendingVer != stateBefore.Version+1 || statePending.Version != pendingVer || len(statePending.Pending) != 1 {
			coreApplySkipPublishHook = nil
			t.Fatalf("no-inbound rotate state ver:%d pending:%d resultVer:%d before:%d", statePending.Version, len(statePending.Pending), pendingVer, stateBefore.Version)
		}
		req := statePending.Pending[0].Req
		if len(req.InboundIDs) != 0 || !req.IdentityChanged || req.ReloadConfig || req.SyncLimits || len(req.RevokeClientIDs) != 0 {
			coreApplySkipPublishHook = nil
			t.Fatalf("no-inbound rotate request = %+v, want identity-only pending", req)
		}
		noInboundStored := v7ReloadClient(t, db, noInbound.ID)
		if noInboundStored.UUID == uuidNoInbound {
			coreApplySkipPublishHook = nil
			t.Fatal("no-inbound rotate did not rotate credential")
		}
		if atomic.LoadInt64(&LastUpdate) <= 100 || clientApplyAuditCount(t, db, "rotateCredential", "action-no-inbound") != auditBefore+1 {
			coreApplySkipPublishHook = nil
			t.Fatal("no-inbound rotate audit/LastUpdate missing")
		}
		coreApplySkipPublishHook = nil
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore no-inbound rotate: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, pendingVer)
		replay, ce := svc.ClientAction(noInbound.ID, actionRotateBody(), "admin", "action-no-inbound-key")
		if ce != nil || replay == nil {
			t.Fatalf("no-inbound replay nil=%v err=%+v", replay == nil, ce)
		}
		if v := clientApplyVersionString(t, replay.Apply, "applied"); v != pendingVer {
			t.Fatalf("no-inbound replay version = %d, want %d", v, pendingVer)
		}
		if got := v7ReloadClient(t, db, noInbound.ID); got.UUID != noInboundStored.UUID {
			t.Fatal("no-inbound replay rotated credential")
		}

		// A reachable null optional protocol config must return an error, never
		// panic or silently report a fake success.
		nullBody := clientApplyVLESSBody(t, "action-null-config", uuidNull, []uint{}, map[string]any{
			"config": map[string]any{
				"vless": map[string]any{"name": "action-null-config", "uuid": uuidNull, "flow": ""},
				"mixed": nil,
			},
		})
		nullRes, ce := svc.CreateClient(nullBody, "admin")
		if ce != nil || nullRes == nil {
			t.Fatalf("null-config fixture create nil=%v err=%+v", nullRes == nil, ce)
		}
		if v := clientApplyVersionString(t, nullRes.Apply, "applied"); v == 0 {
			t.Fatal("null-config fixture create version zero")
		}
		nullBefore := v7ReloadClient(t, db, nullRes.ID)
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeNull, _ := clientApplyStateParts(t, db)
		auditBeforeNull := clientApplyAuditCount(t, db, "rotateCredential", "action-null-config")
		nullAction, ce := svc.ClientAction(nullRes.ID, actionRotateBody(), "admin", "action-null-config-key")
		if nullAction != nil || ce == nil || ce.Code != "CONFIG_INVALID" {
			t.Fatalf("null protocol rotate = res:%v ce:%+v, want CONFIG_INVALID", nullAction == nil, ce)
		}
		if strings.Contains(strings.ToLower(ce.Message), "null") {
			t.Fatal("null protocol error message should be generic/config field error without raw config")
		}
		nullAfter := v7ReloadClient(t, db, nullRes.ID)
		stateAfterNull, _ := clientApplyStateParts(t, db)
		if nullAfter.UUID != nullBefore.UUID || string(nullAfter.Config) != string(nullBefore.Config) ||
			stateAfterNull.Version != stateBeforeNull.Version || len(stateAfterNull.Pending) != 0 ||
			atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "rotateCredential", "action-null-config") != auditBeforeNull ||
			clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "action-null-config-key"), "null-config idempotency row") != 0 {
			t.Fatal("null protocol rejection changed client/audit/version/LastUpdate/idempotency")
		}
	})
}

// clientApplyStateFromResultEvidence checks evidence rules independent of a
// fabricated full task state: only applied/superseded watermark proves applied;
// a higher task failure never retroactively marks an older superseded version failed.
func TestClientApplyStateFromResultEvidence(t *testing.T) {
	cases := []struct {
		name    string
		result  CoreApplyResult
		version uint64
		want    string
	}{
		{"applied", CoreApplyResult{State: "applied", AppliedVersion: 5}, 5, "applied"},
		{"failed exact", CoreApplyResult{State: "failed", AppliedVersion: 4}, 5, "failed"},
		{"pending", CoreApplyResult{State: "pending", AppliedVersion: 4}, 5, "pending"},
		{"pending covered watermark", CoreApplyResult{State: "pending", AppliedVersion: 5}, 5, "applied"},
		{"superseded not failed by higher", CoreApplyResult{State: "superseded", AppliedVersion: 4}, 5, "pending"},
		{"superseded covered watermark", CoreApplyResult{State: "superseded", AppliedVersion: 5}, 5, "applied"},
		{"unknown", CoreApplyResult{State: "unknown", AppliedVersion: 4}, 5, "pending"},
		{"noop", CoreApplyResult{State: "noop", AppliedVersion: 5}, 5, "notRequired"},
	}
	for _, tc := range cases {
		if got := clientApplyStateFromResult(tc.result, tc.version); got != tc.want {
			t.Fatalf("%s: state = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func actionVersionAnyReconciled(t *testing.T, apply ClientApply) uint64 {
	t.Helper()
	if apply.State != "pending" && apply.State != "applied" {
		t.Fatalf("concurrent/reconciled apply.state = %q, want pending or applied", apply.State)
	}
	v, err := strconv.ParseUint(apply.Version, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != apply.Version {
		t.Fatalf("apply.version = %q, want canonical positive decimal", apply.Version)
	}
	return v
}
