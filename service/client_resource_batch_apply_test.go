package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func batchApplyJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func batchApplyItems(names []string, inbounds []uint) []map[string]any {
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		items = append(items, map[string]any{
			"name": name, "enable": true,
			"config":   map[string]any{"vless": map[string]any{"name": name, "uuid": "", "flow": ""}},
			"inbounds": inbounds,
		})
	}
	return items
}

func batchApplyState(t *testing.T, db *gorm.DB) coreApplyState {
	t.Helper()
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatalf("load batch apply state: %v", err)
	}
	return state
}

func TestClientBatchApplyLifecycleMinimalAndStopped(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		boxBefore := corePtr.GetInstance()
		atomic.StoreInt64(&LastUpdate, 100)
		stateBefore := batchApplyState(t, db)
		auditBefore := clientApplyAuditCount(t, db, "create", "batch-apply-a")

		createBody := batchApplyJSON(t, map[string]any{
			"action": "create",
			"params": map[string]any{"items": []map[string]any{
				{"name": "batch-apply-a", "enable": true, "group": "batch-apply", "inbounds": []uint{inbound.Id}, "config": map[string]any{"vless": map[string]any{"name": "batch-apply-a", "uuid": "f8000001-0001-4001-8001-000000000001", "flow": ""}}},
				{"name": "batch-apply-b", "enable": true, "group": "batch-apply", "inbounds": []uint{inbound.Id}, "config": map[string]any{"vless": map[string]any{"name": "batch-apply-b", "uuid": "f8000001-0001-4001-8001-000000000002", "flow": ""}}},
			}},
		})
		res, ce := svc.ClientBatch(createBody, "admin", "batch-apply-create")
		if ce != nil || res == nil {
			t.Fatalf("batch apply create nil=%v err=%+v", res == nil, ce)
		}
		ver := clientApplyVersionString(t, res.Apply, "applied")
		stateAfter := batchApplyState(t, db)
		if ver != stateBefore.Version+1 || stateAfter.Version != ver || stateAfter.Applied != ver || len(stateAfter.Pending) != 0 {
			t.Fatalf("batch create version/state = ver:%d state:%d applied:%d pending:%d before:%d", ver, stateAfter.Version, stateAfter.Applied, len(stateAfter.Pending), stateBefore.Version)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 100 {
			t.Fatalf("LastUpdate after batch create = %d", got)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("batch create replaced/reloaded core box")
		}
		if clientApplyAuditCount(t, db, "create", "batch-apply-a") != auditBefore+1 {
			t.Fatal("batch create audit missing")
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-apply-create"), "batch create idempotency"); n != 1 {
			t.Fatalf("batch create idempotency rows = %d", n)
		}
		var clients []model.Client
		if err := db.Where("name IN ?", []string{"batch-apply-a", "batch-apply-b"}).Order("id").Find(&clients).Error; err != nil || len(clients) != 2 {
			t.Fatalf("batch create clients = %d err=%v", len(clients), err)
		}
		for _, c := range clients {
			if c.Id == 0 || c.UUID == "" {
				t.Fatalf("batch create client missing id/credential")
			}
			if n := clientApplyTableCount(t, db.Model(&model.ClientInbound{}).Where("client_id = ?", c.Id), "batch create relation"); n != 1 {
				t.Fatalf("batch create relations = %d", n)
			}
			if n := clientApplyTableCount(t, db.Model(&model.ClientUsage{}).Where("client_id = ?", c.Id), "batch create usage"); n != 1 {
				t.Fatalf("batch create usage = %d", n)
			}
			if corePtr.ClientIdentities()[c.Name] != uint64(c.Id) {
				t.Fatalf("batch create identity missing for %s", c.Name)
			}
		}
		clientUUID := func(raw json.RawMessage) string {
			var cfg map[string]map[string]any
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			uuid, _ := cfg["vless"]["uuid"].(string)
			return uuid
		}
		aliceUUID := clientUUID(clients[0].Config)
		bobUUID := clientUUID(clients[1].Config)
		if aliceUUID == "" || bobUUID == "" {
			t.Fatal("batch create did not generate vless credentials")
		}
		aliceLong, _ := clientApplyOpenSmuxStream(t, port, aliceUUID, echoPort, "batch-apply-alice")
		defer aliceLong.conn.Close()
		bobLong, _ := clientApplyOpenSmuxStream(t, port, bobUUID, echoPort, "batch-apply-bob")
		defer bobLong.conn.Close()

		// Metadata-only patch -> notRequired, no version/apply/disconnect.
		stateMetaBefore := batchApplyState(t, db)
		metaRes, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "patch",
			"params": map[string]any{"remark": "batch-meta-only"},
		}), "admin", "batch-apply-meta")
		if ce != nil || metaRes == nil {
			t.Fatalf("batch metadata patch nil=%v err=%+v", metaRes == nil, ce)
		}
		clientApplyVersionString(t, metaRes.Apply, "notRequired")
		if got := batchApplyState(t, db); got.Version != stateMetaBefore.Version || len(got.Pending) != 0 {
			t.Fatal("batch metadata patch changed core apply state")
		}
		aliceLong.exchange(t, "batch-alice-after-meta")
		bobLong.exchange(t, "batch-bob-after-meta")

		// Core limits patch with skipPublish -> minimal pending request, replay
		// stays pending without republishing, StartCore reconciles.
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		limitRes, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "patch",
			"params": map[string]any{"maxConns": 5, "upMbps": 0, "remark": "limit-meta"},
		}), "admin", "batch-apply-limit")
		if ce != nil || limitRes == nil {
			coreApplySkipPublishHook = nil
			t.Fatalf("batch limit patch nil=%v err=%+v", limitRes == nil, ce)
		}
		limitVer := clientApplyVersionString(t, limitRes.Apply, "pending")
		stateLimit := batchApplyState(t, db)
		if len(stateLimit.Pending) != 1 || stateLimit.Pending[0].Version != limitVer {
			coreApplySkipPublishHook = nil
			t.Fatalf("batch limit pending = %+v", stateLimit.Pending)
		}
		req := stateLimit.Pending[0].Req
		if !req.SyncLimits || len(req.InboundIDs) != 0 || req.IdentityChanged || req.ReloadConfig || len(req.RevokeClientIDs) != 0 {
			coreApplySkipPublishHook = nil
			t.Fatalf("batch limit request not minimal: %+v", req)
		}
		coreApplySkipPublishHook = nil
		replayPending, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "patch",
			"params": map[string]any{"maxConns": 5, "upMbps": 0, "remark": "limit-meta"},
		}), "admin", "batch-apply-limit")
		if ce != nil || replayPending == nil {
			t.Fatalf("batch pending replay nil=%v err=%+v", replayPending == nil, ce)
		}
		if v := clientApplyVersionString(t, replayPending.Apply, "pending"); v != limitVer {
			t.Fatalf("batch pending replay version = %d, want %d", v, limitVer)
		}
		if got := batchApplyState(t, db); len(got.Pending) != 1 || got.Pending[0].Version != limitVer {
			t.Fatal("batch pending replay published or changed pending")
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore batch pending: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, limitVer)
		replayApplied, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "patch",
			"params": map[string]any{"maxConns": 5, "upMbps": 0, "remark": "limit-meta"},
		}), "admin", "batch-apply-limit")
		if ce != nil || replayApplied == nil {
			t.Fatalf("batch applied replay nil=%v err=%+v", replayApplied == nil, ce)
		}
		if v := clientApplyVersionString(t, replayApplied.Apply, "applied"); v != limitVer {
			t.Fatalf("batch applied replay version = %d, want %d", v, limitVer)
		}

		// Batch disable cuts target old stream and rejects old credential while
		// unrelated Bob long stream stays, with a real applied version.
		disableRes, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "patch",
			"params": map[string]any{"enable": false},
		}), "admin", "batch-apply-disable")
		if ce != nil || disableRes == nil {
			t.Fatalf("batch disable nil=%v err=%+v", disableRes == nil, ce)
		}
		disableVer := clientApplyVersionString(t, disableRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, disableVer)
		clientApplyAssertEstablishedStreamClosed(t, aliceLong, "batch-alice-after-disable", "batch-disabled stream")
		clientApplyRejectNewMuxCredential(t, port, aliceUUID, echoPort, "batch disabled credential")
		bobLong.exchange(t, "batch-bob-after-disable")
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("batch disable reloaded core box")
		}

		// Batch enable + inbounds replacement works via real 05 and keeps Bob.
		enableRes, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "patch",
			"params": map[string]any{"enable": true, "inbounds": []uint{inbound.Id}},
		}), "admin", "batch-apply-enable")
		if ce != nil || enableRes == nil {
			t.Fatalf("batch enable nil=%v err=%+v", enableRes == nil, ce)
		}
		enableVer := clientApplyVersionString(t, enableRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, enableVer)
		aliceEnabled, _ := clientApplyOpenSmuxStream(t, port, aliceUUID, echoPort, "batch-alice-reenabled")
		defer aliceEnabled.conn.Close()
		bobLong.exchange(t, "batch-bob-after-enable")

		// Batch renew: addDays/addVolume alone is non-core notRequired; combined
		// limit patch is core and applied.
		var beforeRenew model.Client
		if err := db.First(&beforeRenew, clients[0].Id).Error; err != nil {
			t.Fatal(err)
		}
		updates := map[string]any{}
		if beforeRenew.Expiry == 0 {
			updates["expiry"] = time.Now().Unix() + 86400
		}
		if beforeRenew.Volume == 0 {
			updates["volume"] = int64(2 * (1 << 30))
		}
		if len(updates) > 0 {
			if err := db.Model(&model.Client{}).Where("id = ?", beforeRenew.Id).Updates(updates).Error; err != nil {
				t.Fatal(err)
			}
			db.First(&beforeRenew, clients[0].Id)
		}
		stateRenewBefore := batchApplyState(t, db)
		renewRes, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "renew",
			"params": map[string]any{"addDays": 2, "addVolume": 1},
		}), "admin", "batch-apply-renew-quota")
		if ce != nil || renewRes == nil {
			t.Fatalf("batch renew quota nil=%v err=%+v", renewRes == nil, ce)
		}
		clientApplyVersionString(t, renewRes.Apply, "notRequired")
		if got := batchApplyState(t, db); got.Version != stateRenewBefore.Version || len(got.Pending) != 0 {
			t.Fatal("pure quota/expiry batch renew registered core apply")
		}
		var afterRenew model.Client
		db.First(&afterRenew, clients[0].Id)
		if afterRenew.Expiry != beforeRenew.Expiry+2*86400 || afterRenew.Volume != beforeRenew.Volume+1*(1<<30) {
			t.Fatal("batch quota renew did not update expiry/volume exactly once")
		}
		comboRenew, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "renew",
			"params": map[string]any{"addDays": 1, "patch": map[string]any{"downMbps": 7}},
		}), "admin", "batch-apply-renew-combo")
		if ce != nil || comboRenew == nil {
			t.Fatalf("batch combo renew nil=%v err=%+v", comboRenew == nil, ce)
		}
		comboVer := clientApplyVersionString(t, comboRenew.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, comboVer)
		db.First(&afterRenew, clients[0].Id)
		if afterRenew.DownMbps != 7 {
			t.Fatal("batch combo renew did not apply limit patch")
		}

		// Batch delete cuts old stream/auth, keeps unrelated Bob, and works with
		// idempotent replay after deletion.
		deleteRes, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "delete", "params": map[string]any{},
		}), "admin", "batch-apply-delete")
		if ce != nil || deleteRes == nil {
			t.Fatalf("batch delete nil=%v err=%+v", deleteRes == nil, ce)
		}
		deleteVer := clientApplyVersionString(t, deleteRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, deleteVer)
		clientApplyAssertEstablishedStreamClosed(t, aliceEnabled, "batch-alice-after-delete", "batch-deleted stream")
		clientApplyRejectNewMuxCredential(t, port, aliceUUID, echoPort, "batch deleted credential")
		bobLong.exchange(t, "batch-bob-after-delete")
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("id = ?", clients[0].Id), "batch deleted client"); n != 0 {
			t.Fatal("batch delete left client row")
		}
		deleteReplay, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{clients[0].Id}}, "action": "delete", "params": map[string]any{},
		}), "admin", "batch-apply-delete")
		if ce != nil || deleteReplay == nil {
			t.Fatalf("batch delete replay nil=%v err=%+v", deleteReplay == nil, ce)
		}
		if v := clientApplyVersionString(t, deleteReplay.Apply, "applied"); v != deleteVer || deleteReplay.Matched != deleteRes.Matched || deleteReplay.Changed != deleteRes.Changed {
			t.Fatalf("batch delete replay = %+v, want version %d", deleteReplay, deleteVer)
		}
	})
}

func TestClientBatchCreateMissingMixedRejected(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		in1, in2, out1, out2 := seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		// Restore the original 34fe094 fixture input verbatim: batch-new-b has no
		// config.mixed for a mixed inbound.
		createBody := fmt.Sprintf(`{"action":"create","params":{"items":[{"name":"batch-new-a","enable":true,"group":"g-new","inbounds":[%d],"outboundId":%d,"config":{"mixed":{"username":"batch-new-a","password":"secret-new-a"}}},{"name":"batch-new-b","enable":true,"group":"g-new","inbounds":[%d,%d],"outboundId":%d}]}}`, in1.Id, out1.Id, in2.Id, in1.Id, out2.Id)
		snapBefore := clientApplySnapshot(t, db)
		stateBefore := batchApplyState(t, db)
		atomic.StoreInt64(&LastUpdate, 100)
		original := atomic.LoadInt64(&LastUpdate)
		_ = original
		res, ce := svc.ClientBatch(json.RawMessage(createBody), "admin", "batch-missing-mixed")
		if res != nil || ce == nil || ce.Code != "CONFIG_INVALID" {
			t.Fatalf("missing mixed batch create = res:%v ce:%+v, want CONFIG_INVALID", res == nil, ce)
		}
		clientApplySnapshotEqual(t, snapBefore, clientApplySnapshot(t, db), "missing mixed batch create")
		stateAfter := batchApplyState(t, db)
		if stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != 0 {
			t.Fatalf("missing mixed batch create changed core state: before=%+v after=%+v", stateBefore, stateAfter)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-missing-mixed"), "missing mixed idempotency"); n != 0 {
			t.Fatal("missing mixed batch create left idempotency row")
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name IN ?", []string{"batch-new-a", "batch-new-b"}), "missing mixed clients"); n != 0 {
			t.Fatal("missing mixed batch create left client rows")
		}
		if n := clientApplyTableCount(t, db.Model(&model.Changes{}).Where("action = ?", "create"), "missing mixed audit"); n != 0 {
			t.Fatal("missing mixed batch create left audit rows")
		}
		if !lifecycleMu.TryLock() {
			t.Fatal("missing mixed batch create leaked lifecycle guard")
		}
		lifecycleMu.Unlock()
	})
}

func TestClientBatchRouteGuardRunningAndStopped(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		mockAPort, hitsA := clientApplyStartMockSocks(t, "A", "ru", "rp")
		outA := clientApplyCreateOutbound(t, "batch-apply-out-a", mockAPort, "ru", "rp")
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		// Keep a baseline unbound client so rollback can prove unrelated auth stays.
		base := clientApplyCreateVLESS(t, svc, "batch-guard-base", "f9000001-0001-4001-8001-000000000001", []uint{inbound.Id}, nil)
		if v := clientApplyVersionString(t, base.Apply, "applied"); v == 0 {
			t.Fatal("initial base version zero")
		}
		baseLong, _ := clientApplyOpenSmuxStream(t, port, "f9000001-0001-4001-8001-000000000001", echoPort, "batch-guard-base-init")
		stateBefore := batchApplyState(t, db)
		snapBefore := clientApplySnapshot(t, db)
		auditBefore := clientApplyAuditCount(t, db, "create", "")
		atomic.StoreInt64(&LastUpdate, 100)
		createBound := batchApplyJSON(t, map[string]any{
			"action": "create", "params": map[string]any{"items": []map[string]any{{
				"name": "batch-guard-bound", "enable": true, "group": "batch-guard", "inbounds": []uint{inbound.Id}, "outboundId": outA,
				"config": map[string]any{"vless": map[string]any{"name": "batch-guard-bound", "uuid": "f9000001-0001-4001-8001-000000000002", "flow": ""}},
			}}},
		})
		if res, ce := svc.ClientBatch(createBound, "admin", "batch-guard-create"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running bound batch create = res:%v ce:%+v, want DEPENDENCY_UNAVAILABLE", res == nil, ce)
		}
		clientApplySnapshotEqual(t, snapBefore, clientApplySnapshot(t, db), "running bound batch create rollback")
		stateAfter := batchApplyState(t, db)
		if stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != 0 || atomic.LoadInt64(&LastUpdate) != 100 || clientApplyAuditCount(t, db, "create", "") != auditBefore {
			t.Fatal("running bound batch create changed state/LastUpdate/audit")
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-guard-create"), "running bound batch create idempotency"); n != 0 {
			t.Fatal("running bound batch create left idempotency")
		}
		baseLong.exchange(t, "batch-guard-base-after-reject")

		// Stopped bound create persists ReloadConfig pending and startup loads
		// the target managed route; base box is replaced by restart but auth works.
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop before bound batch create: %v", err)
		}
		atomic.StoreInt64(&LastUpdate, 100)
		boundRes, ce := svc.ClientBatch(createBound, "admin", "batch-guard-create")
		if ce != nil || boundRes == nil {
			t.Fatalf("stopped bound batch create nil=%v err=%+v", boundRes == nil, ce)
		}
		boundVer := clientApplyVersionString(t, boundRes.Apply, "pending")
		stateStop := batchApplyState(t, db)
		if len(stateStop.Pending) != 1 || stateStop.Pending[0].Version != boundVer || !stateStop.Pending[0].Req.ReloadConfig || !stateStop.Pending[0].Req.IdentityChanged || !stateStop.Pending[0].Req.SyncLimits {
			t.Fatalf("stopped bound batch create pending = %+v", stateStop.Pending)
		}
		if corePtr.IsRunning() {
			t.Fatal("stopped bound batch create started core")
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start after bound batch create: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, boundVer)
		if rule, ok := clientApplyEffectiveRuleOutbound(t, "batch-guard-bound"); !ok || rule != "batch-apply-out-a" {
			t.Fatalf("bound batch create managed rule = %q ok=%v", rule, ok)
		}
		if got := clientApplyProbeLine(t, port, "f9000001-0001-4001-8001-000000000002", echoPort, "bound-batch-probe"); got != "EXIT-A" {
			t.Fatalf("bound batch create route reply = %q", got)
		}
		if hitsA.Load() != 1 {
			t.Fatalf("mock A hits after bound batch create = %d, want 1", hitsA.Load())
		}
		var boundRow model.Client
		if err := db.Where("name = ?", "batch-guard-bound").First(&boundRow).Error; err != nil {
			t.Fatal(err)
		}

		// Running bound batch delete is rejected and rolled back; stopped delete
		// persists ReloadConfig and cleans route/outbound on restart.
		snapBeforeDel := clientApplySnapshot(t, db)
		stateBeforeDel := batchApplyState(t, db)
		atomic.StoreInt64(&LastUpdate, 100)
		delBody := batchApplyJSON(t, map[string]any{"target": map[string]any{"ids": []uint{boundRow.Id}}, "action": "delete", "params": map[string]any{}})
		if res, ce := svc.ClientBatch(delBody, "admin", "batch-guard-delete"); res != nil || ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("running bound batch delete = res:%v ce:%+v, want DEPENDENCY_UNAVAILABLE", res == nil, ce)
		}
		clientApplySnapshotEqual(t, snapBeforeDel, clientApplySnapshot(t, db), "running bound batch delete rollback")
		if got := batchApplyState(t, db); got.Version != stateBeforeDel.Version || len(got.Pending) != 0 || atomic.LoadInt64(&LastUpdate) != 100 {
			t.Fatal("running bound batch delete changed state/LastUpdate")
		}
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("stop before bound batch delete: %v", err)
		}
		delRes, ce := svc.ClientBatch(delBody, "admin", "batch-guard-delete")
		if ce != nil || delRes == nil {
			t.Fatalf("stopped bound batch delete nil=%v err=%+v", delRes == nil, ce)
		}
		delVer := clientApplyVersionString(t, delRes.Apply, "pending")
		if got := batchApplyState(t, db); len(got.Pending) != 1 || !got.Pending[0].Req.ReloadConfig || got.Pending[0].Version != delVer {
			t.Fatalf("stopped bound batch delete pending = %+v", got.Pending)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", boundRow.Id), "bound batch delete binding"); n != 0 {
			t.Fatalf("stopped bound batch delete left bindings = %d", n)
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("start after bound batch delete: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, delVer)
		if _, ok := clientApplyEffectiveRuleOutbound(t, "batch-guard-bound"); ok {
			t.Fatal("bound batch delete managed rule survived restart")
		}
		clientApplyRejectNewMuxCredential(t, port, "f9000001-0001-4001-8001-000000000002", echoPort, "deleted bound batch credential")
	})
}

// TestClientBatchReplayLockRecheckReleasesTxBeforeStateRead uses a two-connection
// pool and a committed-result replay after waiting on the target row lock. A
// third connection is held by a blocker transaction, so decoding the versioned
// result inside the replay transaction would deadlock; the tx must roll back
// before CoreApplyResultOf reads the pool.
func TestClientBatchReplayLockRecheckReleasesTxBeforeStateRead(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		client := seedBatchClient(t, db, "batch-pool-replay", "g", 0, 0, []uint{1})
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		prevMaxOpen := sqlDB.Stats().MaxOpenConnections
		sqlDB.SetMaxOpenConns(2)
		t.Cleanup(func() { sqlDB.SetMaxOpenConns(prevMaxOpen) })
		var sqliteObs *coordSQLiteBeginObserver
		if db.Dialector.Name() == "sqlite" {
			obs, restore, obsErr := coordInstallSQLiteObserver(db)
			if obsErr != nil {
				t.Fatal(obsErr)
			}
			sqliteObs = obs
			t.Cleanup(func() {
				if err := restore(); err != nil {
					t.Errorf("restore SQLite BEGIN observer: %v", err)
				}
			})
		}
		previousCommit := clientResourceCommit
		previousSkipPublish := coreApplySkipPublishHook
		coreApplySkipPublishHook = func(handle CoreApplyHandle) bool { return true }
		t.Cleanup(func() {
			clientResourceCommit = previousCommit
			coreApplySkipPublishHook = previousSkipPublish
			coordClearHooks()
		})
		body := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{client.Id}}, "action": "patch",
			"params": map[string]any{"maxConns": 4},
		})
		firstLocked := make(chan struct{})
		releaseFirst := make(chan struct{})
		var hookCount int32
		clientBatchAfterVerifyHook = func() {
			if atomic.AddInt32(&hookCount, 1) == 1 {
				close(firstLocked)
				<-releaseFirst
			}
		}
		var blockerMu sync.Mutex
		var blockerConn *sql.Conn
		var commitCount int32
		clientResourceCommit = func(tx *gorm.DB) error {
			if err := tx.Commit().Error; err != nil {
				return err
			}
			if atomic.AddInt32(&commitCount, 1) == 1 {
				// Occupy the other pool connection without starting a transaction
				// (SQLite deferred/immediate begin would itself serialize on writes).
				c, err := sqlDB.Conn(context.Background())
				if err != nil {
					return err
				}
				blockerMu.Lock()
				blockerConn = c
				blockerMu.Unlock()
			}
			return nil
		}
		closeBlocker := func() error {
			blockerMu.Lock()
			c := blockerConn
			blockerConn = nil
			blockerMu.Unlock()
			if c == nil {
				return nil
			}
			return c.Close()
		}
		t.Cleanup(func() { _ = closeBlocker() })
		firstDone := make(chan batchPoolOutcome, 1)
		go func() {
			res, ce := svc.ClientBatch(body, "admin", "batch-pool-key")
			firstDone <- batchPoolOutcome{res, ce}
		}()
		waitTestSignal(t, firstLocked, "first batch target lock")
		secondSecond := make(chan struct{})
		var secondHookOnce sync.Once
		clientTargetVerifyBeforeQueryHook = func() {
			secondHookOnce.Do(func() { close(secondSecond) })
		}
		attemptsBeforeSecond := 0
		if sqliteObs != nil {
			attemptsBeforeSecond = sqliteObs.Attempts()
		}
		secondDone := make(chan batchPoolOutcome, 1)
		go func() {
			res, ce := svc.ClientBatch(body, "admin", "batch-pool-key")
			secondDone <- batchPoolOutcome{res, ce}
		}()
		if db.Dialector.Name() == "postgres" {
			// First call is first request; second call is second request at target lock.
			waitTestSignal(t, secondSecond, "second batch at target lock")
		} else {
			deadline := time.Now().Add(3 * time.Second)
			for {
				select {
				case v := <-secondDone:
					secondDone <- v
					close(releaseFirst)
					t.Fatalf("second batch completed before first commit: %+v", v.err)
				default:
				}
				if sqliteObs.Attempts() > attemptsBeforeSecond && sqlDB.Stats().InUse >= 2 {
					break
				}
				if time.Now().After(deadline) {
					close(releaseFirst)
					t.Fatal("second batch did not enter SQLite BEGIN wait")
				}
				runtime.Gosched()
			}
		}
		close(releaseFirst)
		first := waitBatchPoolOutcome(t, firstDone, "first batch result")
		if first.err != nil || first.res == nil {
			t.Fatalf("first batch failed: res:%v err=%+v", first.res == nil, first.err)
		}
		firstVer := clientApplyVersionString(t, first.res.Apply, "pending")
		select {
		case second := <-secondDone:
			if second.err != nil || second.res == nil {
				t.Fatalf("second batch replay failed: res:%v err=%+v", second.res == nil, second.err)
			}
			if v := clientApplyVersionString(t, second.res.Apply, "pending"); v != firstVer {
				t.Fatalf("second batch replay version = %d, want %d", v, firstVer)
			}
		case <-time.After(5 * time.Second):
			_ = closeBlocker()
			select {
			case <-secondDone:
			case <-time.After(time.Second):
			}
			t.Fatal("second batch replay blocked in state read while transaction held its pool connection")
		}
		if err := closeBlocker(); err != nil {
			t.Fatalf("close blocker connection: %v", err)
		}
		if n := clientApplyAuditCount(t, db, "patch", ""); n != 1 {
			t.Fatalf("same-key concurrent batch audit = %d, want 1", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-pool-key"), "batch-pool idempotency"); n != 1 {
			t.Fatalf("same-key concurrent batch idempotency = %d, want 1", n)
		}
	})
}

type batchPoolOutcome struct {
	res *ClientBatchResult
	err *ClientResourceError
}

func batchApplyVersionState(t *testing.T, apply ClientApply) (uint64, string) {
	t.Helper()
	if apply.Version == "" {
		t.Fatalf("concurrent batch apply missing version: %+v", apply)
	}
	v, err := strconv.ParseUint(apply.Version, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != apply.Version {
		t.Fatalf("concurrent batch apply version = %q, want canonical positive decimal", apply.Version)
	}
	return v, apply.State
}

func waitBatchPoolOutcome(t *testing.T, ch <-chan batchPoolOutcome, label string) batchPoolOutcome {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return batchPoolOutcome{}
	}
}

var _ = errors.Is
var _ = strings.Contains

func TestClientBatchApplyIdempotencyConcurrencyFailuresAndReplay(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, port := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)
		svc := &ClientResourceService{}
		originalLU := atomic.LoadInt64(&LastUpdate)
		previousCommit := clientResourceCommit
		t.Cleanup(func() {
			clientResourceCommit = previousCommit
			coreApplyApplyHook = nil
			coreApplySkipPublishHook = nil
			atomic.StoreInt64(&LastUpdate, originalLU)
		})
		auditCreateBefore := clientApplyAuditCount(t, db, "create", "")
		stateBeforeCreate := batchApplyState(t, db)
		atomic.StoreInt64(&LastUpdate, 100)
		createBody := batchApplyJSON(t, map[string]any{
			"action": "create", "params": map[string]any{"items": []map[string]any{
				{"name": "batch-conc-a", "enable": true, "group": "conc", "inbounds": []uint{inbound.Id}, "config": map[string]any{"vless": map[string]any{"name": "batch-conc-a", "uuid": "f8100001-0001-4001-8001-000000000001", "flow": ""}}},
				{"name": "batch-conc-b", "enable": true, "group": "conc", "inbounds": []uint{inbound.Id}, "config": map[string]any{"vless": map[string]any{"name": "batch-conc-b", "uuid": "f8100001-0001-4001-8001-000000000002", "flow": ""}}},
			}},
		})
		start := make(chan struct{})
		createOut := make(chan batchPoolOutcome, 2)
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				res, ce := svc.ClientBatch(createBody, "admin", "batch-conc-create")
				createOut <- batchPoolOutcome{res, ce}
			}()
		}
		close(start)
		firstCreate := waitBatchPoolOutcome(t, createOut, "concurrent create 1")
		secondCreate := waitBatchPoolOutcome(t, createOut, "concurrent create 2")
		if firstCreate.err != nil || secondCreate.err != nil || firstCreate.res == nil || secondCreate.res == nil {
			t.Fatalf("concurrent batch create errors: %+v / %+v", firstCreate.err, secondCreate.err)
		}
		createVer, firstState := batchApplyVersionState(t, firstCreate.res.Apply)
		secondVer, secondState := batchApplyVersionState(t, secondCreate.res.Apply)
		if secondVer != createVer {
			t.Fatalf("concurrent create versions differ: %d vs %d", createVer, secondVer)
		}
		if firstState != "applied" && secondState != "applied" {
			t.Fatalf("concurrent create neither caller confirmed applied: %s / %s", firstState, secondState)
		}
		if firstState != "applied" && firstState != "pending" || secondState != "applied" && secondState != "pending" {
			t.Fatalf("concurrent create unexpected states: %s / %s", firstState, secondState)
		}
		stateAfterCreate := batchApplyState(t, db)
		if stateAfterCreate.Version != stateBeforeCreate.Version+1 || len(stateAfterCreate.Pending) != 0 {
			t.Fatalf("concurrent create state version=%d pending=%d, before=%d", stateAfterCreate.Version, len(stateAfterCreate.Pending), stateBeforeCreate.Version)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name LIKE ?", "batch-conc-%"), "concurrent create clients"); n != 2 {
			t.Fatalf("concurrent create clients = %d, want 2", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientUsage{}).Where("client_id IN (SELECT id FROM clients WHERE name LIKE ?)", "batch-conc-%"), "concurrent create usage"); n != 2 {
			t.Fatalf("concurrent create usage = %d, want 2", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientInbound{}).Where("client_id IN (SELECT id FROM clients WHERE name LIKE ?)", "batch-conc-%"), "concurrent create relations"); n != 2 {
			t.Fatalf("concurrent create relations = %d, want 2", n)
		}
		if clientApplyAuditCount(t, db, "create", "") != auditCreateBefore+1 {
			t.Fatal("concurrent batch create audit duplicated")
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-conc-create"), "concurrent create idempotency"); n != 1 {
			t.Fatal("concurrent batch create idempotency duplicated")
		}
		replayLU := atomic.LoadInt64(&LastUpdate)
		replayCreate, ce := svc.ClientBatch(createBody, "admin", "batch-conc-create")
		if ce != nil || replayCreate == nil {
			t.Fatalf("batch create replay nil=%v err=%+v", replayCreate == nil, ce)
		}
		if v := clientApplyVersionString(t, replayCreate.Apply, "applied"); v != createVer || atomic.LoadInt64(&LastUpdate) != replayLU {
			t.Fatal("batch create replay changed version/LastUpdate")
		}
		var concRaw []model.Client
		if err := db.Where("name IN ?", []string{"batch-conc-a", "batch-conc-b"}).Order("name").Find(&concRaw).Error; err != nil || len(concRaw) != 2 {
			t.Fatalf("load concurrent clients = %d err=%v", len(concRaw), err)
		}
		concA, concB := concRaw[0], concRaw[1]
		var concACfg map[string]map[string]any
		if err := json.Unmarshal(concA.Config, &concACfg); err != nil {
			t.Fatal(err)
		}
		concAUUID, _ := concACfg["vless"]["uuid"].(string)
		concLong, _ := clientApplyOpenSmuxStream(t, port, concAUUID, echoPort, "batch-conc-a-long")
		defer concLong.conn.Close()

		// Concurrent same-key renew must add expiry exactly once.
		if err := db.Model(&model.Client{}).Where("id = ?", concA.Id).Updates(map[string]any{"expiry": time.Now().Unix() + 86400, "volume": int64(2 * (1 << 30))}).Error; err != nil {
			t.Fatal(err)
		}
		var renewBefore model.Client
		db.First(&renewBefore, concA.Id)
		stateRenewBefore := batchApplyState(t, db)
		auditRenewBefore := clientApplyAuditCount(t, db, "renew", "")
		renewBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concA.Id}}, "action": "renew", "params": map[string]any{"addDays": 1},
		})
		start = make(chan struct{})
		renewOut := make(chan batchPoolOutcome, 2)
		for i := 0; i < 2; i++ {
			go func() {
				<-start
				res, ce := svc.ClientBatch(renewBody, "admin", "batch-conc-renew")
				renewOut <- batchPoolOutcome{res, ce}
			}()
		}
		close(start)
		r1 := waitBatchPoolOutcome(t, renewOut, "concurrent renew 1")
		r2 := waitBatchPoolOutcome(t, renewOut, "concurrent renew 2")
		if r1.err != nil || r2.err != nil || r1.res == nil || r2.res == nil {
			t.Fatalf("concurrent batch renew errors: %+v / %+v", r1.err, r2.err)
		}
		clientApplyVersionString(t, r1.res.Apply, "notRequired")
		clientApplyVersionString(t, r2.res.Apply, "notRequired")
		var renewAfter model.Client
		db.First(&renewAfter, concA.Id)
		if renewAfter.Expiry != renewBefore.Expiry+86400 {
			t.Fatalf("concurrent renew expiry=%d, want %d", renewAfter.Expiry, renewBefore.Expiry+86400)
		}
		if clientApplyAuditCount(t, db, "renew", "") != auditRenewBefore+1 {
			t.Fatal("concurrent renew audit duplicated")
		}
		if got := batchApplyState(t, db); got.Version != stateRenewBefore.Version || len(got.Pending) != 0 {
			t.Fatal("pure concurrent renew changed core state")
		}

		// Actor+key space is shared by batch and action, and differing payloads conflict.
		sharedBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concB.Id}}, "action": "patch", "params": map[string]any{"remark": "shared-batch"},
		})
		sharedRes, ce := svc.ClientBatch(sharedBody, "admin", "batch-action-shared")
		if ce != nil || sharedRes == nil {
			t.Fatalf("shared batch write nil=%v err=%+v", sharedRes == nil, ce)
		}
		if res, ce := svc.ClientAction(concB.Id, actionRotateBody(), "admin", "batch-action-shared"); res != nil || ce == nil || ce.Code != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("action reusing batch key = res:%v ce:%+v, want IDEMPOTENCY_CONFLICT", res == nil, ce)
		}
		rotRes, ce := svc.ClientAction(concB.Id, actionRotateBody(), "admin", "action-shared-key")
		if ce != nil || rotRes == nil {
			t.Fatalf("action shared rotate nil=%v err=%+v", rotRes == nil, ce)
		}
		rotVer := clientApplyVersionString(t, rotRes.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, rotVer)
		if res, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concB.Id}}, "action": "patch", "params": map[string]any{"remark": "shared-action"},
		}), "admin", "action-shared-key"); res != nil || ce == nil || ce.Code != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("batch reusing action key = res:%v ce:%+v, want IDEMPOTENCY_CONFLICT", res == nil, ce)
		}
		if res, ce := svc.ClientBatch(batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concB.Id}}, "action": "patch", "params": map[string]any{"remark": "different-payload"},
		}), "admin", "batch-action-shared"); res != nil || ce == nil || ce.Code != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("batch same key different payload = res:%v ce:%+v, want IDEMPOTENCY_CONFLICT", res == nil, ce)
		}
		if corePtr.ClientIdentities()[concB.Name] == 0 {
			t.Fatal("batch/action shared-key conflict changed identity")
		}

		// Explicit pre-commit failure proves rollback, leaves no residue, and retry succeeds.
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeFail := batchApplyState(t, db)
		auditFailBefore := clientApplyAuditCount(t, db, "patch", "")
		clientResourceCommit = func(tx *gorm.DB) error { return errors.New("injected batch pre-commit failure") }
		failBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concB.Id}}, "action": "patch", "params": map[string]any{"maxConns": 9},
		})
		if res, ce := svc.ClientBatch(failBody, "admin", "batch-commit-fail"); res != nil || ce == nil || ce.Code != "DB_ERROR" {
			clientResourceCommit = previousCommit
			t.Fatalf("pre-commit batch failure = res:%v ce:%+v, want DB_ERROR", res == nil, ce)
		}
		clientResourceCommit = previousCommit
		var failClient model.Client
		db.First(&failClient, concB.Id)
		if failClient.MaxConns != 0 || batchApplyState(t, db).Version != stateBeforeFail.Version ||
			atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "patch", "") != auditFailBefore ||
			clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-commit-fail"), "batch fail idempotency") != 0 {
			t.Fatal("pre-commit batch failure left business/state/LastUpdate/audit/idempotency residue")
		}
		retryFail, ce := svc.ClientBatch(failBody, "admin", "batch-commit-fail")
		if ce != nil || retryFail == nil {
			t.Fatalf("batch pre-commit retry nil=%v err=%+v", retryFail == nil, ce)
		}
		failVer := clientApplyVersionString(t, retryFail.Apply, "applied")
		clientApplyExpectIdleApplied(t, db, failVer)
		db.First(&failClient, concB.Id)
		if failClient.MaxConns != 9 {
			t.Fatal("batch pre-commit retry did not apply maxConns")
		}

		// Lost commit acknowledgement verified by persisted result: pending until
		// StartCore; replay does not publish or touch LastUpdate.
		victim := clientApplyCreateVLESS(t, svc, "batch-ack-victim", "f8100001-0001-4001-8001-000000000003", []uint{inbound.Id}, nil)
		_ = victim
		var ackRow model.Client
		if err := db.Where("name = ?", "batch-ack-victim").First(&ackRow).Error; err != nil {
			t.Fatal(err)
		}
		victimOldSocks := startApplySmuxClient(t, port, ackRow.UUID)
		victimOldLong := iv306aOpenSocks(t, victimOldSocks, echoPort)
		victimOldLong.exchange(t, "batch-ack-victim-before")
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeAck := batchApplyState(t, db)
		auditAckBefore := clientApplyAuditCount(t, db, "patch", "")
		clientResourceCommit = func(tx *gorm.DB) error {
			if err := tx.Commit().Error; err != nil {
				return err
			}
			return errors.New("injected lost batch commit acknowledgement")
		}
		ackBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{ackRow.Id}}, "action": "patch", "params": map[string]any{"enable": false},
		})
		ackRes, ce := svc.ClientBatch(ackBody, "admin", "batch-ack-lost")
		clientResourceCommit = previousCommit
		if ce != nil || ackRes == nil {
			t.Fatalf("lost-ack batch result nil=%v err=%+v", ackRes == nil, ce)
		}
		ackVer := clientApplyVersionString(t, ackRes.Apply, "pending")
		stateAck := batchApplyState(t, db)
		if stateAck.Version != stateBeforeAck.Version+1 || len(stateAck.Pending) != 1 || stateAck.Pending[0].Version != ackVer ||
			atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "patch", "") != auditAckBefore+1 {
			t.Fatalf("lost-ack batch state/LastUpdate/audit mismatch: state=%+v LU=%d", stateAck, atomic.LoadInt64(&LastUpdate))
		}
		var ackAfter model.Client
		db.First(&ackAfter, ackRow.Id)
		if ackAfter.Enable {
			t.Fatal("lost-ack batch disable did not commit business row")
		}
		victimOldLong.exchange(t, "batch-ack-victim-before-reconcile")
		ackReplay, ce := svc.ClientBatch(ackBody, "admin", "batch-ack-lost")
		if ce != nil || ackReplay == nil {
			t.Fatalf("lost-ack batch pending replay nil=%v err=%+v", ackReplay == nil, ce)
		}
		if v := clientApplyVersionString(t, ackReplay.Apply, "pending"); v != ackVer || atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "patch", "") != auditAckBefore+1 {
			t.Fatal("lost-ack batch pending replay published/wrote")
		}
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore after lost-ack batch: %v", err)
		}
		clientApplyExpectIdleApplied(t, db, ackVer)
		ackAppliedReplay, ce := svc.ClientBatch(ackBody, "admin", "batch-ack-lost")
		if ce != nil || ackAppliedReplay == nil {
			t.Fatalf("lost-ack batch applied replay nil=%v err=%+v", ackAppliedReplay == nil, ce)
		}
		if v := clientApplyVersionString(t, ackAppliedReplay.Apply, "applied"); v != ackVer || atomic.LoadInt64(&LastUpdate) != 100 {
			t.Fatal("lost-ack batch applied replay changed version/LastUpdate")
		}
		clientApplyAssertTargetRejected(t, victimOldSocks, echoPort, 4*time.Second, "lost-ack batch old mux")
		clientApplyAssertEstablishedStreamClosed(t, victimOldLong, "batch-ack-victim-after-reconcile", "lost-ack batch old stream")

		// Commit outcome unknown with no persisted row stays COMMIT_UNCERTAIN.
		uncBefore := clientApplySnapshot(t, db)
		stateBeforeUnc := batchApplyState(t, db)
		auditUncBefore := clientApplyAuditCount(t, db, "patch", "")
		atomic.StoreInt64(&LastUpdate, 100)
		clientResourceCommit = func(tx *gorm.DB) error {
			_ = tx.Rollback()
			return errors.New("injected uncertain batch commit")
		}
		uncBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concB.Id}}, "action": "patch", "params": map[string]any{"remark": "uncertain"},
		})
		uncRes, ce := svc.ClientBatch(uncBody, "admin", "batch-uncertain")
		clientResourceCommit = previousCommit
		if uncRes != nil || ce == nil || ce.Code != "COMMIT_UNCERTAIN" ||
			strings.Contains(strings.ToLower(ce.Message), "no changes were committed") || strings.Contains(ce.Message, "injected") {
			t.Fatalf("uncertain batch = res:%v ce:%+v, want sanitized COMMIT_UNCERTAIN", uncRes == nil, ce)
		}
		clientApplySnapshotEqual(t, uncBefore, clientApplySnapshot(t, db), "uncertain batch rollback")
		if batchApplyState(t, db).Version != stateBeforeUnc.Version || atomic.LoadInt64(&LastUpdate) != 100 ||
			clientApplyAuditCount(t, db, "patch", "") != auditUncBefore ||
			clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-uncertain"), "uncertain batch idempotency") != 0 {
			t.Fatal("uncertain batch left state/LastUpdate/audit/idempotency residue")
		}
		uncRetry, ce := svc.ClientBatch(uncBody, "admin", "batch-uncertain")
		if ce != nil || uncRetry == nil {
			t.Fatalf("uncertain batch retry nil=%v err=%+v", uncRetry == nil, ce)
		}
		clientApplyVersionString(t, uncRetry.Apply, "notRequired")

		// Post-commit apply failure keeps committed delete and version; replay is
		// failed without retrying, RetryCoreApply reconciles to applied.
		failDelete := clientApplyCreateVLESS(t, svc, "batch-applyfail", "f8100001-0001-4001-8001-000000000004", []uint{inbound.Id}, nil)
		_ = failDelete
		var failDelRow model.Client
		if err := db.Where("name = ?", "batch-applyfail").First(&failDelRow).Error; err != nil {
			t.Fatal(err)
		}
		failDelLong, _ := clientApplyOpenSmuxStream(t, port, failDelRow.UUID, echoPort, "batch-applyfail-old")
		defer failDelLong.conn.Close()
		atomic.StoreInt64(&LastUpdate, 100)
		stateBeforeApplyFail := batchApplyState(t, db)
		auditApplyFailBefore := clientApplyAuditCount(t, db, "delete", "")
		coreApplyApplyHook = func(version uint64, kind, target string) error {
			if kind == "revoke_invalid_auth" && target == inbound.Tag {
				return errors.New("injected batch revoke failure")
			}
			return nil
		}
		delBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{failDelRow.Id}}, "action": "delete", "params": map[string]any{},
		})
		delRes, ce := svc.ClientBatch(delBody, "admin", "batch-applyfail-key")
		if ce != nil || delRes == nil {
			coreApplyApplyHook = nil
			t.Fatalf("batch apply failure result nil=%v err=%+v", delRes == nil, ce)
		}
		applyVer := clientApplyVersionString(t, delRes.Apply, "failed")
		if applyVer != stateBeforeApplyFail.Version+1 {
			coreApplyApplyHook = nil
			t.Fatalf("batch apply failure version=%d, want %d", applyVer, stateBeforeApplyFail.Version+1)
		}
		clientApplyExpectResultState(t, applyVer, "failed")
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("id = ?", failDelRow.Id), "batch applyfail deleted client"); n != 0 {
			coreApplyApplyHook = nil
			t.Fatal("batch apply failure did not commit delete business row")
		}
		if clientApplyAuditCount(t, db, "delete", "") != auditApplyFailBefore+1 || atomic.LoadInt64(&LastUpdate) <= 100 {
			coreApplyApplyHook = nil
			t.Fatal("batch apply failure commit audit/LastUpdate mismatch")
		}
		applyLU := atomic.LoadInt64(&LastUpdate)
		failedReplay, ce := svc.ClientBatch(delBody, "admin", "batch-applyfail-key")
		if ce != nil || failedReplay == nil {
			coreApplyApplyHook = nil
			t.Fatalf("batch failed replay nil=%v err=%+v", failedReplay == nil, ce)
		}
		if v := clientApplyVersionString(t, failedReplay.Apply, "failed"); v != applyVer || atomic.LoadInt64(&LastUpdate) != applyLU ||
			clientApplyAuditCount(t, db, "delete", "") != auditApplyFailBefore+1 {
			coreApplyApplyHook = nil
			t.Fatal("batch failed replay published/retried/wrote")
		}
		coreApplyApplyHook = nil
		if retried, err := RetryCoreApply(); err != nil || retried.State != "applied" {
			t.Fatalf("RetryCoreApply after batch failure = %+v err=%v", retried, err)
		}
		clientApplyExpectIdleApplied(t, db, applyVer)
		clientApplyAssertEstablishedStreamClosed(t, failDelLong, "batch-applyfail-after-retry", "batch apply failure retry stream")
		appliedReplay, ce := svc.ClientBatch(delBody, "admin", "batch-applyfail-key")
		if ce != nil || appliedReplay == nil {
			t.Fatalf("batch apply failure applied replay nil=%v err=%+v", appliedReplay == nil, ce)
		}
		if v := clientApplyVersionString(t, appliedReplay.Apply, "applied"); v != applyVer || atomic.LoadInt64(&LastUpdate) != applyLU {
			t.Fatal("batch apply failure applied replay changed version/LastUpdate")
		}

		// Corrupt version and legacy unversioned stored results have distinct handling.
		corruptBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concB.Id}}, "action": "patch", "params": map[string]any{"remark": "corrupt-seed"},
		})
		seedRes, ce := svc.ClientBatch(corruptBody, "admin", "batch-corrupt-key")
		if ce != nil || seedRes == nil {
			t.Fatalf("corrupt seed batch nil=%v err=%+v", seedRes == nil, ce)
		}
		var storedRow model.ClientIdempotency
		if err := db.Where("idem_key = ?", "batch-corrupt-key").First(&storedRow).Error; err != nil {
			t.Fatal(err)
		}
		var storedMap map[string]any
		if err := json.Unmarshal([]byte(storedRow.Result), &storedMap); err != nil {
			t.Fatal(err)
		}
		applyMap, _ := storedMap["apply"].(map[string]any)
		applyMap["version"] = "01"
		rawCorrupt, _ := json.Marshal(storedMap)
		if err := db.Model(&model.ClientIdempotency{}).Where("id = ?", storedRow.Id).Update("result", string(rawCorrupt)).Error; err != nil {
			t.Fatal(err)
		}
		var beforeCorrupt model.Client
		db.First(&beforeCorrupt, concB.Id)
		if res, ce := svc.ClientBatch(corruptBody, "admin", "batch-corrupt-key"); res != nil || ce == nil || ce.Code != "IDEMPOTENCY_CORRUPT" {
			t.Fatalf("corrupt version replay = res:%v ce:%+v, want IDEMPOTENCY_CORRUPT", res == nil, ce)
		}
		var afterCorrupt model.Client
		db.First(&afterCorrupt, concB.Id)
		if afterCorrupt.Remark != beforeCorrupt.Remark {
			t.Fatal("corrupt version replay mutated business row")
		}
		legacyBody := batchApplyJSON(t, map[string]any{
			"target": map[string]any{"ids": []uint{concB.Id}}, "action": "patch", "params": map[string]any{"remark": "legacy-seed"},
		})
		if res, ce := svc.ClientBatch(legacyBody, "admin", "batch-legacy-key"); ce != nil || res == nil {
			t.Fatalf("legacy seed batch nil=%v err=%+v", res == nil, ce)
		}
		var legacyRow model.ClientIdempotency
		if err := db.Where("idem_key = ?", "batch-legacy-key").First(&legacyRow).Error; err != nil {
			t.Fatal(err)
		}
		var legacyMap map[string]any
		if err := json.Unmarshal([]byte(legacyRow.Result), &legacyMap); err != nil {
			t.Fatal(err)
		}
		legacyMap["apply"] = map[string]any{"state": "pending"}
		rawLegacy, _ := json.Marshal(legacyMap)
		if err := db.Model(&model.ClientIdempotency{}).Where("id = ?", legacyRow.Id).Update("result", string(rawLegacy)).Error; err != nil {
			t.Fatal(err)
		}
		legacyLU := atomic.LoadInt64(&LastUpdate)
		legacyStateBefore := batchApplyState(t, db)
		legacyRes, ce := svc.ClientBatch(legacyBody, "admin", "batch-legacy-key")
		if ce != nil || legacyRes == nil {
			t.Fatalf("legacy replay nil=%v err=%+v", legacyRes == nil, ce)
		}
		if legacyRes.Apply.State != "pending" || legacyRes.Apply.Version != "" ||
			atomic.LoadInt64(&LastUpdate) != legacyLU || batchApplyState(t, db).Version != legacyStateBefore.Version {
			t.Fatalf("legacy replay changed contract/state: %+v LU=%d", legacyRes.Apply, atomic.LoadInt64(&LastUpdate))
		}
	})
}
