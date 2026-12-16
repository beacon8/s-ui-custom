package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func v7ReloadClient(t *testing.T, db *gorm.DB, id uint) model.Client {
	t.Helper()
	var row model.Client
	if err := db.First(&row, id).Error; err != nil {
		t.Fatalf("load client %d: %v", id, err)
	}
	return row
}

func v7RelationIDs(t *testing.T, db *gorm.DB, clientID uint) []uint {
	t.Helper()
	var rows []model.ClientInbound
	if err := db.Where("client_id = ?", clientID).Order("position ASC").Find(&rows).Error; err != nil {
		t.Fatalf("load relations %d: %v", clientID, err)
	}
	out := make([]uint, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.InboundId)
	}
	return out
}

func v7ChangesCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&model.Changes{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func v7LatestChange(t *testing.T, db *gorm.DB) model.Changes {
	t.Helper()
	var row model.Changes
	if err := db.Order("id DESC").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func v7UnwrittenFields(row model.Client) map[string]any {
	return map[string]any{
		"name": row.Name, "desc": row.Desc, "group": row.Group, "remark": row.Remark,
		"volume": row.Volume, "expiry": row.Expiry, "uuid": row.UUID,
		"config": string(row.Config), "links": string(row.Links),
		"downMbps": row.DownMbps, "createdAt": row.CreatedAt,
	}
}

func v7IdentitySnapshot() map[string]uint64 {
	out := map[string]uint64{}
	for name, id := range corePtr.ClientIdentities() {
		out[name] = id
	}
	return out
}

// TestIntegrationV605LegacyEditBulkPartialApplyLifecycle drives the real
// ConfigService.Save("clients","editbulk",...) set-update branch with a
// production core and real loopback VLESS TCP/smux clients. It verifies
// duplicate target IDs, explicit disable/re-enable, old carrier/stream
// revocation with unrelated streams preserved, field/credential/usage/02A
// relation preservation, revision/pending/applied records, and whole-batch
// rollback on missing target and injected commit failure.
func TestIntegrationV605LegacyEditBulkPartialApplyLifecycle(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound1, port1 := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		inbound2, _ := addProductionInboundWithOptions(t, "apply-in-2", map[string]any{"multiplex": map[string]any{"enabled": true}})
		echoPort := iv306aStartEcho(t)

		const (
			uuidAlice = "e7150505-0505-4050-8050-050505050501"
			uuidBob   = "e7150505-0505-4050-8050-050505050502"
			uuidCarol = "e7150505-0505-4050-8050-050505050503"
		)
		alice := saveVLESSClientMany(t, "v7-alice", uuidAlice, []uint{inbound2.Id, inbound1.Id})
		bob := saveVLESSClientMany(t, "v7-bob", uuidBob, []uint{inbound1.Id, inbound2.Id})
		carol := saveVLESSClientMany(t, "v7-carol", uuidCarol, []uint{inbound1.Id})

		// Establish unwritten fields/credentials/usage and the 02A non-sorted
		// relation order [apply-in-2, apply-in] before the bulk operation.
		if err := saveClientEdit(t, alice, func(p map[string]any) {
			p["desc"] = "keep-desc"
			p["group"] = "keep-group"
			p["remark"] = "keep-remark"
			p["volume"] = 1234
			p["expiry"] = 1900000123
			p["maxConns"] = 4
			p["ipLimit"] = 2
			p["upMbps"] = 1
			p["downMbps"] = 5
		}); err != nil {
			t.Fatalf("seed alice fields: %v", err)
		}
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if err := database.ApplyClientUsageDelta(tx, alice.Id, 17, 23, 1700000600); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := database.ApplyClientUsageDelta(tx, bob.Id, 11, 13, 1700000601); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}

		aliceBefore := v7ReloadClient(t, db, alice.Id)
		bobBefore := v7ReloadClient(t, db, bob.Id)
		carolBefore := v7ReloadClient(t, db, carol.Id)
		if got := fmt.Sprint(v7RelationIDs(t, db, alice.Id)); got != fmt.Sprint([]uint{inbound2.Id, inbound1.Id}) {
			t.Fatalf("alice initial relation order = %v", got)
		}
		usageBefore, err := database.LoadClientUsage(db, []uint{alice.Id, bob.Id, carol.Id})
		if err != nil {
			t.Fatal(err)
		}
		if usageBefore[alice.Id].TotalUp != 17 || usageBefore[alice.Id].TotalDown != 23 || usageBefore[alice.Id].OnlineAt != 1700000600 {
			t.Fatalf("alice initial usage = %+v", usageBefore[alice.Id])
		}
		identityBefore := v7IdentitySnapshot()
		for name, want := range map[string]uint64{"v7-alice": uint64(alice.Id), "v7-bob": uint64(bob.Id), "v7-carol": uint64(carol.Id)} {
			if identityBefore[name] != want {
				t.Fatalf("identity %s = %d, want %d (all=%v)", name, identityBefore[name], want, identityBefore)
			}
		}

		// Real loopback connections: target smux carrier/streams, unrelated
		// user's smux long stream, and unrelated TCP user's long stream.
		aliceSocks := startApplySmuxClient(t, port1, uuidAlice)
		aliceOld := iv306aOpenSocks(t, aliceSocks, echoPort)
		aliceOld.exchange(t, "alice-old-before-disable")
		aliceOld2 := iv306aOpenSocks(t, aliceSocks, echoPort)
		aliceOld2.exchange(t, "alice-old-2-before-disable")

		bobSocks := startApplySmuxClient(t, port1, uuidBob)
		bobLong := iv306aOpenSocks(t, bobSocks, echoPort)
		bobLong.exchange(t, "bob-long-before")

		carolSocks := iv306aStartClientCore(t, port1, uuidCarol)
		carolLong := iv306aOpenSocks(t, carolSocks, echoPort)
		carolLong.exchange(t, "carol-long-before")

		originalLU := atomic.LoadInt64(&LastUpdate)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, originalLU) })
		stateBefore, _ := latestCoreApplyState(t)
		changesBefore := v7ChangesCount(t, db)

		// Explicit disable via duplicate target IDs in the legacy field-level
		// editbulk payload. This is the real set-update branch, not a full-row
		// Save loop.
		disablePayload, _ := json.Marshal(map[string]any{
			"ids": []uint{alice.Id, alice.Id}, "enable": false,
			"maxConns": 0, "ipLimit": 9, "upMbps": 3,
		})
		atomic.StoreInt64(&LastUpdate, 123)
		sqlRec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = sqlRec
		_, err = (&ConfigService{}).Save("clients", "editbulk", disablePayload, "", "admin", "panel.example")
		db.Logger = previousLogger
		if err != nil {
			t.Fatalf("editbulk disable: %v", err)
		}
		t.Logf("full legacy editbulk ConfigService.Save backend=%s statements=%d setUpdateSeen=%v", db.Dialector.Name(), sqlRec.count(), strings.Contains(strings.ToLower(sqlRec.all()), "update clients set"))
		if !strings.Contains(strings.ToLower(sqlRec.all()), "update clients set") {
			t.Fatalf("full legacy editbulk path did not use set UPDATE: %s", sqlRec.all())
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 123 {
			t.Fatalf("LastUpdate after disable = %d, want > 123", got)
		}

		aliceDisabled := v7ReloadClient(t, db, alice.Id)
		if aliceDisabled.Enable || aliceDisabled.MaxConns != 0 || aliceDisabled.IPLimit != 9 || aliceDisabled.UpMbps != 3 {
			t.Fatalf("disabled alice written fields = %+v", aliceDisabled)
		}
		beforeUnwritten := v7UnwrittenFields(aliceBefore)
		afterUnwritten := v7UnwrittenFields(aliceDisabled)
		if !reflect.DeepEqual(beforeUnwritten, afterUnwritten) {
			t.Fatalf("editbulk overwrote unwritten alice fields:\nbefore=%+v\nafter=%+v", beforeUnwritten, afterUnwritten)
		}
		if got := fmt.Sprint(v7RelationIDs(t, db, alice.Id)); got != fmt.Sprint([]uint{inbound2.Id, inbound1.Id}) {
			t.Fatalf("editbulk changed 02A inbound order: %v", got)
		}
		usageAfter, err := database.LoadClientUsage(db, []uint{alice.Id, bob.Id, carol.Id})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(usageBefore[alice.Id], usageAfter[alice.Id]) {
			t.Fatalf("editbulk changed alice usage: before=%+v after=%+v", usageBefore[alice.Id], usageAfter[alice.Id])
		}
		if !reflect.DeepEqual(usageBefore[bob.Id], usageAfter[bob.Id]) || !reflect.DeepEqual(usageBefore[carol.Id], usageAfter[carol.Id]) {
			t.Fatalf("editbulk changed unselected usage: bobAny=%+v->%+v carol=%+v->%+v", usageBefore[bob.Id], usageAfter[bob.Id], usageBefore[carol.Id], usageAfter[carol.Id])
		}
		if gotBob, gotCarol := v7ReloadClient(t, db, bob.Id), v7ReloadClient(t, db, carol.Id); !reflect.DeepEqual(v7UnwrittenFields(bobBefore), v7UnwrittenFields(gotBob)) || gotBob.Enable != bobBefore.Enable || gotBob.MaxConns != bobBefore.MaxConns || gotBob.IPLimit != bobBefore.IPLimit || gotBob.UpMbps != bobBefore.UpMbps || !reflect.DeepEqual(v7UnwrittenFields(carolBefore), v7UnwrittenFields(gotCarol)) || gotCarol.Enable != carolBefore.Enable || gotCarol.MaxConns != carolBefore.MaxConns || gotCarol.IPLimit != carolBefore.IPLimit || gotCarol.UpMbps != carolBefore.UpMbps {
			t.Fatalf("unselected clients changed: bobBefore=%+v bobAfter=%+v carolBefore=%+v carolAfter=%+v", bobBefore, gotBob, carolBefore, gotCarol)
		}

		stateDisabled, resultDisabled := latestCoreApplyState(t)
		if stateDisabled.Version != stateBefore.Version+1 || stateDisabled.Applied != stateDisabled.Version || len(stateDisabled.Pending) != 0 || resultDisabled.State != "applied" {
			t.Fatalf("disabled apply state = version:%d applied:%d pending:%d result:%+v (before=%d)", stateDisabled.Version, stateDisabled.Applied, len(stateDisabled.Pending), resultDisabled, stateBefore.Version)
		}
		if pending, version, applied, err := CoreApplyPending(); err != nil || pending != 0 || version != stateDisabled.Version || applied != stateDisabled.Version {
			t.Fatalf("CoreApplyPending after disable = %d/%d/%d err=%v", pending, version, applied, err)
		}
		if changesAfter := v7ChangesCount(t, db); changesAfter != changesBefore+1 {
			t.Fatalf("audit row count after disable = %d, want %d", changesAfter, changesBefore+1)
		}
		change := v7LatestChange(t, db)
		if change.Actor != "admin" || change.Key != "clients" || change.Action != "editbulk" {
			t.Fatalf("latest audit row = %+v", change)
		}
		var auditObj map[string]any
		if err := json.Unmarshal(change.Obj, &auditObj); err != nil {
			t.Fatalf("latest audit obj %s: %v", change.Obj, err)
		}
		if _, ok := auditObj["ids"]; !ok || auditObj["enable"] != false || auditObj["ipLimit"] != float64(9) || auditObj["maxConns"] != float64(0) {
			t.Fatalf("latest audit obj = %s", change.Obj)
		}

		// Old target streams are cut and the old carrier cannot open new streams;
		// re-authorized TCP is rejected while disabled. Unrelated users stay live.
		exchangeOrClosed(t, aliceOld, true, "alice-old-after-disable")
		exchangeOrClosed(t, aliceOld2, true, "alice-old-2-after-disable")
		if ok, _ := tryOpenSocks(t, aliceSocks, echoPort); ok {
			t.Fatal("old alice smux carrier opened a new stream after editbulk disable")
		}
		disabledAliceSocks := iv306aStartClientCore(t, port1, uuidAlice)
		if ok, _ := tryOpenSocks(t, disabledAliceSocks, echoPort); ok {
			t.Fatal("disabled alice credential authenticated on a new connection")
		}
		bobLong.exchange(t, "bob-long-after-disable")
		bobNew := iv306aOpenSocks(t, bobSocks, echoPort)
		bobNew.exchange(t, "bob-new-stream-original-mux-after-disable")
		carolLong.exchange(t, "carol-long-after-disable")

		// Explicit re-enable with duplicate target IDs; prior written fields remain.
		enablePayload, _ := json.Marshal(map[string]any{"ids": []uint{alice.Id, alice.Id}, "enable": true})
		atomic.StoreInt64(&LastUpdate, 123)
		_, err = (&ConfigService{}).Save("clients", "editbulk", enablePayload, "", "admin", "panel.example")
		if err != nil {
			t.Fatalf("editbulk re-enable: %v", err)
		}
		if got := atomic.LoadInt64(&LastUpdate); got <= 123 {
			t.Fatalf("LastUpdate after re-enable = %d, want > 123", got)
		}
		aliceEnabled := v7ReloadClient(t, db, alice.Id)
		if !aliceEnabled.Enable || aliceEnabled.MaxConns != 0 || aliceEnabled.IPLimit != 9 || aliceEnabled.UpMbps != 3 || aliceEnabled.DownMbps != 5 {
			t.Fatalf("re-enabled alice fields = %+v", aliceEnabled)
		}
		if !reflect.DeepEqual(beforeUnwritten, v7UnwrittenFields(aliceEnabled)) {
			t.Fatalf("re-enable overwrote alice fields:\nbefore=%+v\nafter=%+v", beforeUnwritten, v7UnwrittenFields(aliceEnabled))
		}
		if got := fmt.Sprint(v7RelationIDs(t, db, alice.Id)); got != fmt.Sprint([]uint{inbound2.Id, inbound1.Id}) {
			t.Fatalf("re-enable changed relation order: %v", got)
		}
		stateEnabled, resultEnabled := latestCoreApplyState(t)
		if stateEnabled.Version != stateDisabled.Version+1 || stateEnabled.Applied != stateEnabled.Version || len(stateEnabled.Pending) != 0 || resultEnabled.State != "applied" {
			t.Fatalf("re-enabled apply state = %+v (pending=%d)", resultEnabled, len(stateEnabled.Pending))
		}
		if identity, ok := corePtr.ClientIdentities()["v7-alice"]; !ok || identity != uint64(alice.Id) {
			t.Fatalf("alice identity after re-enable = %d ok=%v all=%v", identity, ok, corePtr.ClientIdentities())
		}
		// Original closed streams must not revive after re-enable; a fresh
		// carrier with the re-authorized credential works.
		exchangeOrClosed(t, aliceOld, true, "alice-old-after-reenable")
		newAliceSocks := startApplySmuxClient(t, port1, uuidAlice)
		newAliceConn := iv306aOpenSocks(t, newAliceSocks, echoPort)
		newAliceConn.exchange(t, "alice-new-after-reenable")
		bobLong.exchange(t, "bob-long-after-reenable")
		carolLong.exchange(t, "carol-long-after-reenable")

		// Missing target: whole legacy editbulk batch fails before any write;
		// row/usage/relations/revision/audit/LastUpdate/authorization unchanged.
		atomic.StoreInt64(&LastUpdate, 123)
		beforeMissingAlice := v7ReloadClient(t, db, alice.Id)
		beforeMissingBob := v7ReloadClient(t, db, bob.Id)
		beforeMissingUsage, err := database.LoadClientUsage(db, []uint{alice.Id, bob.Id})
		if err != nil {
			t.Fatal(err)
		}
		stateBeforeMissing, _ := latestCoreApplyState(t)
		changesBeforeMissing := v7ChangesCount(t, db)
		identityBeforeMissing := v7IdentitySnapshot()
		missingPayload, _ := json.Marshal(map[string]any{"ids": []uint{bob.Id, 999999}, "enable": false, "maxConns": 77})
		_, err = (&ConfigService{}).Save("clients", "editbulk", missingPayload, "", "admin", "panel.example")
		if err == nil || !strings.Contains(err.Error(), "client #999999 no longer exists") {
			t.Fatalf("missing target error = %v", err)
		}
		if gotLU := atomic.LoadInt64(&LastUpdate); gotLU != 123 {
			t.Fatalf("missing target changed LastUpdate to %d", gotLU)
		}
		if got := v7ReloadClient(t, db, bob.Id); !reflect.DeepEqual(v7UnwrittenFields(beforeMissingBob), v7UnwrittenFields(got)) || !got.Enable || got.MaxConns != beforeMissingBob.MaxConns || got.IPLimit != beforeMissingBob.IPLimit {
			t.Fatalf("missing target changed bob: before=%+v after=%+v", beforeMissingBob, got)
		}
		if got := v7ReloadClient(t, db, alice.Id); !reflect.DeepEqual(v7UnwrittenFields(beforeMissingAlice), v7UnwrittenFields(got)) || !got.Enable {
			t.Fatalf("missing target changed alice: before=%+v after=%+v", beforeMissingAlice, got)
		}
		afterMissingUsage, err := database.LoadClientUsage(db, []uint{alice.Id, bob.Id})
		if err != nil || !reflect.DeepEqual(beforeMissingUsage[alice.Id], afterMissingUsage[alice.Id]) || !reflect.DeepEqual(beforeMissingUsage[bob.Id], afterMissingUsage[bob.Id]) {
			t.Fatalf("missing target changed usage: err=%v before=%+v after=%+v", err, beforeMissingUsage, afterMissingUsage)
		}
		if gotRel := fmt.Sprint(v7RelationIDs(t, db, alice.Id)); gotRel != fmt.Sprint([]uint{inbound2.Id, inbound1.Id}) {
			t.Fatalf("missing target changed relations: %v", gotRel)
		}
		stateAfterMissing, _ := latestCoreApplyState(t)
		if stateAfterMissing.Version != stateBeforeMissing.Version || len(stateAfterMissing.Pending) != 0 || v7ChangesCount(t, db) != changesBeforeMissing {
			t.Fatalf("missing target changed state/audit: state=%+v changes=%d before=%d", stateAfterMissing, v7ChangesCount(t, db), changesBeforeMissing)
		}
		if !reflect.DeepEqual(identityBeforeMissing, v7IdentitySnapshot()) {
			t.Fatalf("missing target changed identities: before=%v after=%v", identityBeforeMissing, identityBefore)
		}
		bobLong.exchange(t, "bob-long-after-missing-target")
		carolLong.exchange(t, "carol-long-after-missing-target")
		newAliceConn.exchange(t, "alice-after-missing-target")

		// Injected real commit failure: the legacy editbulk set update and audit
		// roll back; LastUpdate/core version/audit/authorization stay unchanged.
		atomic.StoreInt64(&LastUpdate, 123)
		beforeCommitFailAlice := v7ReloadClient(t, db, alice.Id)
		beforeCommitFailUsage, err := database.LoadClientUsage(db, []uint{alice.Id, bob.Id})
		if err != nil {
			t.Fatal(err)
		}
		stateBeforeCommitFail, _ := latestCoreApplyState(t)
		changesBeforeCommitFail := v7ChangesCount(t, db)
		identityBeforeCommitFail := v7IdentitySnapshot()
		coreApplyCommitHook = func(tx *gorm.DB) error {
			return errors.New("injected legacy editbulk commit failure")
		}
		failPayload, _ := json.Marshal(map[string]any{
			"ids": []uint{alice.Id, alice.Id}, "enable": false, "maxConns": 77, "ipLimit": 7,
		})
		_, err = (&ConfigService{}).Save("clients", "editbulk", failPayload, "", "admin", "panel.example")
		coreApplyCommitHook = nil
		if err == nil || !strings.Contains(err.Error(), "injected legacy editbulk commit failure") {
			t.Fatalf("commit failure error = %v", err)
		}
		if gotLU := atomic.LoadInt64(&LastUpdate); gotLU != 123 {
			t.Fatalf("commit failure changed LastUpdate to %d", gotLU)
		}
		afterCommitFailAlice := v7ReloadClient(t, db, alice.Id)
		if !afterCommitFailAlice.Enable || afterCommitFailAlice.MaxConns != 0 || afterCommitFailAlice.IPLimit != 9 || afterCommitFailAlice.UpMbps != 3 || !reflect.DeepEqual(v7UnwrittenFields(beforeCommitFailAlice), v7UnwrittenFields(afterCommitFailAlice)) {
			t.Fatalf("commit failure partially changed alice: before=%+v after=%+v", beforeCommitFailAlice, afterCommitFailAlice)
		}
		if gotRel := fmt.Sprint(v7RelationIDs(t, db, alice.Id)); gotRel != fmt.Sprint([]uint{inbound2.Id, inbound1.Id}) {
			t.Fatalf("commit failure changed relations: %v", gotRel)
		}
		afterCommitFailUsage, err := database.LoadClientUsage(db, []uint{alice.Id, bob.Id})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(beforeCommitFailUsage[alice.Id], afterCommitFailUsage[alice.Id]) || !reflect.DeepEqual(beforeCommitFailUsage[bob.Id], afterCommitFailUsage[bob.Id]) {
			t.Fatalf("commit failure changed usage: before=%+v after=%+v", beforeCommitFailUsage, afterCommitFailUsage)
		}
		stateAfterCommitFail, _ := latestCoreApplyState(t)
		if stateAfterCommitFail.Version != stateBeforeCommitFail.Version || len(stateAfterCommitFail.Pending) != 0 || v7ChangesCount(t, db) != changesBeforeCommitFail {
			t.Fatalf("commit failure changed state/audit: state=%+v changes=%d before=%d", stateAfterCommitFail, v7ChangesCount(t, db), changesBeforeCommitFail)
		}
		if !reflect.DeepEqual(identityBeforeCommitFail, v7IdentitySnapshot()) {
			t.Fatalf("commit failure changed identities: before=%v after=%v", identityBeforeCommitFail, v7IdentitySnapshot())
		}
		newAliceConn.exchange(t, "alice-after-commit-failure")
		aliceFreshAfterFail := iv306aOpenSocks(t, newAliceSocks, echoPort)
		aliceFreshAfterFail.exchange(t, "alice-new-stream-after-commit-failure")
		bobLong.exchange(t, "bob-long-after-commit-failure")
		carolLong.exchange(t, "carol-long-after-commit-failure")
	})
}

// TestIntegrationV605LastUpdateRaceNewAndLegacyWrites exercises the shared
// LastUpdate marker with the V6 write path and the legacy CheckChanges/Save
// paths concurrently. The barrier is channel-based, every wait has a bounded
// timeout, and no sleep or synthetic atomic access stands in for production.
func TestIntegrationV605LastUpdateRaceNewAndLegacyWrites(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		const (
			uuidNew = "e7150505-0505-4050-8050-050505050511"
			uuidOld = "e7150505-0505-4050-8050-050505050512"
		)
		newClient := saveVLESSClientMany(t, "v7-race-new", uuidNew, []uint{inbound.Id})
		oldClient := saveVLESSClientMany(t, "v7-race-old", uuidOld, []uint{inbound.Id})

		// Precondition: the V6 new write succeeds before the concurrent phase.
		if _, ce := (&ClientResourceService{}).PatchClient(newClient.Id, json.RawMessage(`{"desc":"precondition"}`), "admin"); ce != nil {
			t.Fatalf("precondition V6 PatchClient: %+v", ce)
		}
		if got := v7ReloadClient(t, db, newClient.Id); got.Desc != "precondition" {
			t.Fatalf("precondition V6 write not committed: %+v", got)
		}

		const rounds = 4
		overallDeadline := time.NewTimer(30 * time.Second)
		defer overallDeadline.Stop()
		for round := 0; round < rounds; round++ {
			rowOld := v7ReloadClient(t, db, oldClient.Id)
			oldPayload := clientEditPayload(t, rowOld, func(p map[string]any) {
				p["remark"] = fmt.Sprintf("old-remark-%d", round)
			})
			newDesc := fmt.Sprintf("new-desc-%d", round)
			newPayload, _ := json.Marshal(map[string]any{"desc": newDesc})

			start := make(chan struct{})
			var ready sync.WaitGroup
			ready.Add(3)
			results := make(chan error, 3)
			go func() {
				ready.Done()
				<-start
				for i := 0; i < 64; i++ {
					if _, err := (&ConfigService{}).CheckChanges("1"); err != nil {
						results <- fmt.Errorf("CheckChanges: %w", err)
						return
					}
				}
				results <- nil
			}()
			go func() {
				ready.Done()
				<-start
				if _, err := (&ConfigService{}).Save("clients", "edit", oldPayload, "", "admin", "panel.example"); err != nil {
					results <- fmt.Errorf("old Save: %w", err)
					return
				}
				results <- nil
			}()
			go func() {
				ready.Done()
				<-start
				if _, ce := (&ClientResourceService{}).PatchClient(newClient.Id, newPayload, "admin"); ce != nil {
					results <- fmt.Errorf("new PatchClient: %+v", ce)
					return
				}
				results <- nil
			}()
			ready.Wait()
			close(start)
			var firstErr error
			received := 0
			for received < 3 {
				select {
				case err := <-results:
					received++
					if err != nil && firstErr == nil {
						firstErr = err
					}
				case <-overallDeadline.C:
					t.Fatalf("LastUpdate race timed out in round %d after %d/3 results (first error: %v)", round, received, firstErr)
				}
			}
			if firstErr != nil {
				t.Fatalf("LastUpdate race round %d: %v", round, firstErr)
			}
		}

		if got := v7ReloadClient(t, db, newClient.Id); got.Desc != fmt.Sprintf("new-desc-%d", rounds-1) {
			t.Fatalf("final V6 write desc = %q", got.Desc)
		}
		if got := v7ReloadClient(t, db, oldClient.Id); got.Remark != fmt.Sprintf("old-remark-%d", rounds-1) {
			t.Fatalf("final old Save remark = %q", got.Remark)
		}
		if changed, err := (&ConfigService{}).CheckChanges("0"); err != nil || !changed {
			t.Fatalf("CheckChanges after concurrent writes = %v err=%v", changed, err)
		}
		if pending, version, applied, err := CoreApplyPending(); err != nil || pending != 0 || applied != version || version == 0 {
			t.Fatalf("CoreApplyPending after concurrent writes = pending:%d version:%d applied:%d err=%v", pending, version, applied, err)
		}
	})
}
