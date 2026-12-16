package service

import (
	"errors"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func seedScheduledDepleteClient(t *testing.T, db *gorm.DB, inboundID uint, name, uuid string, expire bool, over bool, now time.Time) model.Client {
	t.Helper()
	client := saveVLESSClientMany(t, name, uuid, []uint{inboundID})
	if err := db.Where("client_id = ?", client.Id).Delete(&model.ClientUsage{}).Error; err != nil {
		t.Fatalf("replace scheduled deplete usage failed")
	}
	usage := &model.ClientUsage{ClientId: client.Id, TotalUp: 0, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}
	if over {
		usage.TotalUp = 101
	}
	if err := db.Create(usage).Error; err != nil {
		t.Fatalf("seed scheduled deplete usage failed")
	}
	updates := map[string]any{}
	if expire {
		updates["expiry"] = now.Unix() - 60
	}
	if over {
		updates["volume"] = 100
	}
	if len(updates) > 0 {
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Updates(updates).Error; err != nil {
			t.Fatalf("update scheduled deplete client failed")
		}
	}
	return clientTxnReload(t, db, client.Id)
}

func TestScheduledDepleteCoreApplyRecoveryBothBackends(t *testing.T) {
	t.Run("expired_and_quota_apply_failure_then_retry", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := setupProductionApplyCore(t, nil)
			prevLast := LastUpdate
			t.Cleanup(func() {
				LastUpdate = prevLast
				coreApplyApplyHook = nil
			})
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			expired := seedScheduledDepleteClient(t, db, inbound.Id, "sched-deplete-expired", "71717171-7171-4171-8171-717171717099", true, false, now)
			over := seedScheduledDepleteClient(t, db, inbound.Id, "sched-deplete-over", "72727272-7272-4272-8272-727272727099", false, true, now)
			beforeState, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state before scheduled deplete failed")
			}
			attempts := 0
			coreApplyApplyHook = func(version uint64, kind, target string) error {
				if target == inbound.Tag && (kind == "inbound_users" || kind == "inbound_rebuild_add" || kind == "inbound_add" || kind == "revoke_invalid_auth") {
					attempts++
					return errors.New("injected core apply failure")
				}
				return nil
			}
			LastUpdate = 0
			res, err := (&ClientService{}).RunScheduledDepleteClients(now)
			if err != nil {
				t.Fatalf("scheduled deplete apply failure returned pre-commit error: %v", err)
			}
			if !res.Changed || len(res.InboundIDs) != 1 || res.InboundIDs[0] != inbound.Id ||
				res.CoreApply.Version != beforeState.Version+1 || res.CoreApplyResult.State != "failed" || attempts == 0 {
				t.Fatalf("scheduled deplete apply failure result mismatch res=%+v attempts=%d", res, attempts)
			}
			if got := clientTxnReload(t, db, expired.Id); got.Enable {
				t.Fatalf("expired client was not disabled after committed depletion")
			}
			if got := clientTxnReload(t, db, over.Id); got.Enable {
				t.Fatalf("quota-exceeded client was not disabled after committed depletion")
			}
			if audits := clientTxnAudits(t, db, "disable"); len(audits) != 2 || audits[0].Actor != "DepleteJob" || audits[1].Actor != "DepleteJob" {
				t.Fatalf("scheduled deplete disable audits = %+v", audits)
			}
			if LastUpdate != now.Unix() {
				t.Fatalf("scheduled deplete did not publish LastUpdate: got=%d want=%d", LastUpdate, now.Unix())
			}
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil || state.Version != res.CoreApply.Version || len(state.Pending) != 1 || state.Pending[0].Version != res.CoreApply.Version {
				t.Fatalf("scheduled deplete pending core state mismatch err=%v state=%+v", err, state)
			}
			// A subsequent tick must not re-disable, re-audit or register a new
			// version while the original pending version waits for retry.
			lastAfterFirst := LastUpdate
			second, err := (&ClientService{}).RunScheduledDepleteClients(now.Add(time.Second))
			if err != nil || second.Changed || len(second.InboundIDs) != 0 || second.CoreApply.Version != 0 {
				t.Fatalf("no-op tick after committed depletion = %+v err=%v", second, err)
			}
			if LastUpdate != lastAfterFirst || len(clientTxnAudits(t, db, "disable")) != 2 {
				t.Fatalf("no-op tick repeated deplete publish/audit")
			}
			state2, _ := loadCoreApplyStateTx(db, false)
			if state2.Version != res.CoreApply.Version || len(state2.Pending) != 1 {
				t.Fatalf("no-op tick registered/repeated core apply: %+v", state2)
			}
			coreApplyApplyHook = nil
			retried, err := RetryCoreApply()
			if err != nil || retried.State != "applied" || retried.Version != res.CoreApply.Version {
				t.Fatalf("RetryCoreApply after scheduled deplete failure = %+v err=%v", retried, err)
			}
			state3, _ := loadCoreApplyStateTx(db, false)
			if state3.Version != res.CoreApply.Version || len(state3.Pending) != 0 || state3.Applied != res.CoreApply.Version {
				t.Fatalf("RetryCoreApply did not apply pending depletion version once: %+v", state3)
			}
			if got := clientTxnReload(t, db, expired.Id); got.Enable {
				t.Fatalf("RetryCoreApply re-enabled expired client")
			}
			if got := clientTxnReload(t, db, over.Id); got.Enable {
				t.Fatalf("RetryCoreApply re-enabled quota-exceeded client")
			}
			third, err := (&ClientService{}).RunScheduledDepleteClients(now.Add(2 * time.Second))
			if err != nil || third.Changed || third.CoreApply.Version != 0 || LastUpdate != lastAfterFirst {
				t.Fatalf("tick after RetryCoreApply repeated depletion = %+v err=%v last=%d", third, err, LastUpdate)
			}
			if len(clientTxnAudits(t, db, "disable")) != 2 {
				t.Fatalf("tick after RetryCoreApply duplicated disable audit")
			}
		})
	})

	t.Run("lost_commit_ack_no_publish_then_retry", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := setupProductionApplyCore(t, nil)
			prevLast := LastUpdate
			prevCommit := clientResourceCommit
			t.Cleanup(func() {
				LastUpdate = prevLast
				clientResourceCommit = prevCommit
			})
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			expired := seedScheduledDepleteClient(t, db, inbound.Id, "sched-deplete-lost-ack", "73737373-7373-4373-8373-737373737099", true, false, now)
			beforeState, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state before deplete lost ack failed")
			}
			clientResourceCommit = func(tx *gorm.DB) error {
				if err := tx.Commit().Error; err != nil {
					return err
				}
				return errors.New("post-commit sentinel raw")
			}
			LastUpdate = 0
			res, err := (&ClientService{}).RunScheduledDepleteClients(now)
			var ce *ClientResourceError
			if !errors.As(err, &ce) || ce.Code != "COMMIT_UNCERTAIN" || res.Changed || len(res.InboundIDs) != 0 || res.CoreApply.Version != 0 {
				t.Fatalf("deplete lost ack expected COMMIT_UNCERTAIN/no result res=%+v err=%v", res, err)
			}
			if LastUpdate != 0 {
				t.Fatalf("deplete lost ack published LastUpdate")
			}
			clientResourceCommit = prevCommit
			withClientTxnFreshReadDB(t, db, func(t *testing.T, fresh *gorm.DB) {
				got := clientTxnReload(t, fresh, expired.Id)
				state, stateErr := loadCoreApplyStateTx(fresh, false)
				if got.Enable || stateErr != nil || state.Version != beforeState.Version+1 || len(state.Pending) != 1 || state.Pending[0].Version != state.Version {
					t.Fatalf("deplete lost ack committed state not readable fresh enable=%v err=%v state=%+v", got.Enable, stateErr, state)
				}
				if audits := clientTxnAudits(t, fresh, "disable"); len(audits) != 1 {
					t.Fatalf("deplete lost ack committed audit count=%d", len(audits))
				}
			})
			second, err := (&ClientService{}).RunScheduledDepleteClients(now.Add(time.Second))
			if err != nil || second.Changed || second.CoreApply.Version != 0 || LastUpdate != 0 {
				t.Fatalf("tick after lost ack repeated deplete: %+v err=%v last=%d", second, err, LastUpdate)
			}
			state2, _ := loadCoreApplyStateTx(db, false)
			if state2.Version != beforeState.Version+1 || len(state2.Pending) != 1 {
				t.Fatalf("tick after lost ack re-registered core apply: %+v", state2)
			}
			retried, err := RetryCoreApply()
			if err != nil || retried.State != "applied" || retried.Version != beforeState.Version+1 {
				t.Fatalf("RetryCoreApply after deplete lost ack = %+v err=%v", retried, err)
			}
			if len(clientTxnAudits(t, db, "disable")) != 1 {
				t.Fatalf("lost ack recovery duplicated audit")
			}
			if got := clientTxnReload(t, db, expired.Id); got.Enable {
				t.Fatalf("lost ack recovery re-enabled expired client")
			}
		})
	})

	t.Run("registration_failure_rolls_back", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := setupProductionApplyCore(t, nil)
			prevLast := LastUpdate
			t.Cleanup(func() { LastUpdate = prevLast })
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			expired := seedScheduledDepleteClient(t, db, inbound.Id, "sched-deplete-reg-fail-expired", "74747474-7474-4474-8474-747474747099", true, false, now)
			over := seedScheduledDepleteClient(t, db, inbound.Id, "sched-deplete-reg-fail-over", "75757575-7575-4575-8575-757575757099", false, true, now)
			beforeState, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state before registration failure failed")
			}
			cleanup := resetScheduleInstallCoreApplyFailureTrigger(t, db)
			LastUpdate = 0
			res, err := (&ClientService{}).RunScheduledDepleteClients(now)
			cleanup()
			var ce *ClientResourceError
			if !errors.As(err, &ce) || ce.Code != "DB_ERROR" || res.Changed || len(res.InboundIDs) != 0 || res.CoreApply.Version != 0 {
				t.Fatalf("deplete registration failure expected safe DB_ERROR/no result res=%+v err=%v", res, err)
			}
			if got := clientTxnReload(t, db, expired.Id); !got.Enable {
				t.Fatalf("registration failure did not roll back expired client")
			}
			if got := clientTxnReload(t, db, over.Id); !got.Enable {
				t.Fatalf("registration failure did not roll back quota client")
			}
			if audits := clientTxnAudits(t, db, "disable"); len(audits) != 0 || LastUpdate != 0 {
				t.Fatalf("registration failure left audit=%d LastUpdate=%d", len(audits), LastUpdate)
			}
			afterState, err := loadCoreApplyStateTx(db, false)
			if err != nil || afterState.Version != beforeState.Version || len(afterState.Pending) != len(beforeState.Pending) {
				t.Fatalf("registration failure changed core state before=%+v after=%+v err=%v", beforeState, afterState, err)
			}
			retry, err := (&ClientService{}).RunScheduledDepleteClients(now)
			if err != nil || !retry.Changed || len(retry.InboundIDs) != 1 || retry.CoreApply.Version != beforeState.Version+1 || retry.CoreApplyResult.State != "applied" {
				t.Fatalf("deplete retry after registration rollback = %+v err=%v", retry, err)
			}
			if got := clientTxnReload(t, db, expired.Id); got.Enable {
				t.Fatalf("retry did not disable expired client")
			}
			if got := clientTxnReload(t, db, over.Id); got.Enable {
				t.Fatalf("retry did not disable quota client")
			}
			if len(clientTxnAudits(t, db, "disable")) != 2 || LastUpdate == 0 {
				t.Fatalf("retry after registration rollback audit/LastUpdate mismatch")
			}
			second, err := (&ClientService{}).RunScheduledDepleteClients(now.Add(time.Second))
			if err != nil || second.Changed || second.CoreApply.Version != 0 {
				t.Fatalf("tick after retry repeated depletion = %+v err=%v", second, err)
			}
		})
	})

	t.Run("no_changes_no_registration", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, _, _ := setupProductionApplyCore(t, nil)
			prevLast := LastUpdate
			t.Cleanup(func() { LastUpdate = prevLast })
			beforeState, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state before no-op deplete failed")
			}
			LastUpdate = 0
			res, err := (&ClientService{}).RunScheduledDepleteClients(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))
			if err != nil || res.Changed || len(res.InboundIDs) != 0 || res.CoreApply.Version != 0 || res.CoreApplyResult.State != "" {
				t.Fatalf("no-op scheduled deplete = %+v err=%v", res, err)
			}
			afterState, err := loadCoreApplyStateTx(db, false)
			if err != nil || afterState.Version != beforeState.Version || len(afterState.Pending) != len(beforeState.Pending) {
				t.Fatalf("no-op scheduled deplete changed core state before=%+v after=%+v err=%v", beforeState, afterState, err)
			}
			if LastUpdate != 0 || len(clientTxnAudits(t, db, "disable")) != 0 || len(clientTxnAudits(t, db, "reset")) != 0 {
				t.Fatalf("no-op scheduled deplete published/audited changes")
			}
		})
	})
}
