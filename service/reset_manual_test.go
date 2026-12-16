package service

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func TestManualResetCoreApplyRecoveryBothBackends(t *testing.T) {
	t.Run("keyed_apply_failure_replay_retry", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := setupProductionApplyCore(t, nil)
			bindLegacyResetTestScheduler(t, db, false, 60)
			prevLast := LastUpdate
			t.Cleanup(func() {
				LastUpdate = prevLast
				coreApplyApplyHook = nil
			})
			client := saveVLESSClientMany(t, "manual-apply-fail", "51515151-5151-4151-8151-515151515099", []uint{inbound.Id})
			if err := db.Where("client_id = ?", client.Id).Delete(&model.ClientUsage{}).Error; err != nil {
				t.Fatalf("replace manual usage failed")
			}
			if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
				t.Fatalf("seed manual usage failed")
			}
			if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
				t.Fatalf("disable manual client failed")
			}
			actorID, _, ce := clientResourceActor(db, "admin")
			if ce != nil {
				t.Fatalf("resolve admin actor failed: %v", ce)
			}
			beforeState, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state before manual reset failed")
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
			key := "manual-apply-failure-key"
			res, err := (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
			var rce *ClientResourceError
			if !errors.As(err, &rce) || rce.Code != "CORE_APPLY_FAILED" {
				t.Fatalf("manual apply failure error = %v", err)
			}
			if !strings.Contains(rce.Message, "committed") || !strings.Contains(rce.Message, "RetryCoreApply") || !strings.Contains(rce.Message, "do not reset") {
				t.Fatalf("manual apply failure message unclear: %q", rce.Message)
			}
			if res == nil || res.Replayed || len(res.InboundIDs) != 1 || res.InboundIDs[0] != inbound.Id ||
				res.CoreApply.Version != beforeState.Version+1 || res.CoreApplyResult.State != "failed" || attempts == 0 {
				t.Fatalf("manual apply failure result mismatch res=%+v attempts=%d", res, attempts)
			}
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil || state.Version != res.CoreApply.Version || len(state.Pending) != 1 || state.Pending[0].Version != res.CoreApply.Version {
				t.Fatalf("manual apply failure pending state mismatch err=%v state=%+v", err, state)
			}
			if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
				t.Fatalf("committed manual reset usage lost after apply failure: %+v", u)
			}
			var idemRows []model.ClientIdempotency
			if err := db.Where("actor_id = ? AND idem_key = ?", actorID, key).Find(&idemRows).Error; err != nil || len(idemRows) != 1 {
				t.Fatalf("manual idempotency row count=%d err=%v", len(idemRows), err)
			}
			var stored manualResetStored
			if err := json.Unmarshal([]byte(idemRows[0].Result), &stored); err != nil || stored.ApplyVersion != res.CoreApply.Version || idemRows[0].Kind != manualResetTrafficKind {
				t.Fatalf("manual idempotency stored result mismatch err=%v stored=%+v rowKind=%q", err, stored, idemRows[0].Kind)
			}
			if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 || LastUpdate == 0 {
				t.Fatalf("manual reset committed publish/audit mismatch audit=%d last=%d", len(audits), LastUpdate)
			}
			tx := db.Begin()
			if err := database.ApplyClientUsageDelta(tx, client.Id, 25, 5, 1700000000); err != nil {
				_ = tx.Rollback().Error
				t.Fatalf("apply new traffic after manual failure failed")
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatalf("commit new traffic after manual failure failed")
			}
			replayApplyCalls := 0
			coreApplyApplyHook = func(version uint64, kind, target string) error {
				replayApplyCalls++
				return nil
			}
			replay, replayErr := (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
			var rrce *ClientResourceError
			if !errors.As(replayErr, &rrce) || rrce.Code != "CORE_APPLY_FAILED" || replay == nil || !replay.Replayed || replayApplyCalls != 0 {
				t.Fatalf("same-key replay after failed apply mismatch replay=%+v err=%v calls=%d", replay, replayErr, replayApplyCalls)
			}
			if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 125 || u.TotalDown != 5 {
				t.Fatalf("same-key replay reset new traffic total=%d/%d base=%d/%d cycle=%d", u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.Cycle)
			}
			coreApplyApplyHook = nil
			retried, retryErr := RetryCoreApply()
			if retryErr != nil || retried.State != "applied" || retried.Version != res.CoreApply.Version {
				t.Fatalf("RetryCoreApply after manual apply failure = %+v err=%v", retried, retryErr)
			}
			coreApplyApplyHook = func(version uint64, kind, target string) error {
				replayApplyCalls++
				return nil
			}
			replay, replayErr = (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
			if replayErr != nil || replay == nil || !replay.Replayed || replayApplyCalls != 0 {
				t.Fatalf("same-key replay after retry mismatch replay=%+v err=%v calls=%d", replay, replayErr, replayApplyCalls)
			}
			if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 125 || u.TotalDown != 5 {
				t.Fatalf("replay after retry re-ran manual reset: %+v", u)
			}
			if len(clientTxnAudits(t, db, "reset")) != 1 {
				t.Fatalf("manual replay/retry duplicated audit")
			}
		})
	})

	t.Run("keyed_lost_ack_replay_retry", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := setupProductionApplyCore(t, nil)
			bindLegacyResetTestScheduler(t, db, false, 60)
			prevLast := LastUpdate
			prevCommit := clientResourceCommit
			t.Cleanup(func() {
				LastUpdate = prevLast
				clientResourceCommit = prevCommit
				coreApplyApplyHook = nil
			})
			client := saveVLESSClientMany(t, "manual-lost-ack", "52525252-5252-4252-8252-525252525099", []uint{inbound.Id})
			if err := db.Where("client_id = ?", client.Id).Delete(&model.ClientUsage{}).Error; err != nil {
				t.Fatalf("replace manual lost ack usage failed")
			}
			if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
				t.Fatalf("seed manual lost ack usage failed")
			}
			if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
				t.Fatalf("disable manual lost ack client failed")
			}
			beforeState, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state before lost ack failed")
			}
			key := "manual-lost-ack-key"
			clientResourceCommit = func(tx *gorm.DB) error {
				if err := tx.Commit().Error; err != nil {
					return err
				}
				return errors.New("post-commit sentinel raw")
			}
			LastUpdate = 0
			res, err := (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
			var rce *ClientResourceError
			if !errors.As(err, &rce) || rce.Code != "COMMIT_UNCERTAIN" || res != nil {
				t.Fatalf("manual lost ack expected COMMIT_UNCERTAIN/no result res=%+v err=%v", res, err)
			}
			if LastUpdate != 0 {
				t.Fatalf("manual lost ack published LastUpdate=%d", LastUpdate)
			}
			clientResourceCommit = prevCommit
			withClientTxnFreshReadDB(t, db, func(t *testing.T, fresh *gorm.DB) {
				got := clientTxnReload(t, fresh, client.Id)
				u := clientTxnUsage(t, fresh, client.Id)
				state, stateErr := loadCoreApplyStateTx(fresh, false)
				var idemRows []model.ClientIdempotency
				_ = fresh.Where("idem_key = ?", key).Find(&idemRows).Error
				if !got.Enable || u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 || stateErr != nil ||
					state.Version != beforeState.Version+1 || len(state.Pending) != 1 || state.Pending[0].Version != state.Version || len(idemRows) != 1 {
					t.Fatalf("lost ack committed manual reset/idempotency not readable on fresh connection")
				}
				var stored manualResetStored
				if err := json.Unmarshal([]byte(idemRows[0].Result), &stored); err != nil || stored.ApplyVersion != state.Version {
					t.Fatalf("lost ack stored idempotency apply version mismatch")
				}
			})
			tx := db.Begin()
			if err := database.ApplyClientUsageDelta(tx, client.Id, 25, 5, 1700000000); err != nil {
				_ = tx.Rollback().Error
				t.Fatalf("apply new traffic after manual lost ack failed")
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatalf("commit new traffic after manual lost ack failed")
			}
			replay, replayErr := (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
			var rrce *ClientResourceError
			if !errors.As(replayErr, &rrce) || rrce.Code != "CORE_APPLY_PENDING" || replay == nil || !replay.Replayed {
				t.Fatalf("same-key replay after lost ack mismatch replay=%+v err=%v", replay, replayErr)
			}
			if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 125 || u.TotalDown != 5 {
				t.Fatalf("lost ack replay re-ran manual reset: %+v", u)
			}
			retried, retryErr := RetryCoreApply()
			if retryErr != nil || retried.State != "applied" || retried.Version != beforeState.Version+1 {
				t.Fatalf("RetryCoreApply after manual lost ack = %+v err=%v", retried, retryErr)
			}
			replay, replayErr = (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
			if replayErr != nil || replay == nil || !replay.Replayed {
				t.Fatalf("same-key replay after lost ack retry = %+v err=%v", replay, replayErr)
			}
			if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 125 || u.TotalDown != 5 {
				t.Fatalf("lost ack replay after retry re-ran manual reset: %+v", u)
			}
			if len(clientTxnAudits(t, db, "reset")) != 1 {
				t.Fatalf("manual lost ack recovery duplicated audit")
			}
		})
	})
}

func manualResetSimpleDB(t *testing.T) *gorm.DB {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "database.env"))
	if os.Getenv("SUI_DB_TYPE") != config.DBPostgres {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("init manual reset simple db failed")
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed manual reset settings failed")
	}
	return db
}

func seedManualResetSimpleClient(t *testing.T, db *gorm.DB) model.Client {
	t.Helper()
	client := &model.Client{Name: "manual-simple-client", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("seed manual simple client failed")
	}
	if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
		t.Fatalf("seed manual simple usage failed")
	}
	return *client
}

func TestManualResetKeylessAndKeyValidationBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := manualResetSimpleDB(t)
		prevLast := LastUpdate
		t.Cleanup(func() { LastUpdate = prevLast })
		client := seedManualResetSimpleClient(t, db)
		svc := &ClientService{}

		res, err := svc.ResetAllClientsTrafficManual("admin", nil)
		if err != nil || res == nil || res.Replayed || res.CoreApply.Version != 0 {
			t.Fatalf("keyless manual reset = %+v err=%v", res, err)
		}
		if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
			t.Fatalf("keyless first reset usage = %+v", u)
		}
		tx := db.Begin()
		if err := database.ApplyClientUsageDelta(tx, client.Id, 25, 0, 1700000000); err != nil {
			_ = tx.Rollback().Error
			t.Fatalf("add traffic between keyless resets failed")
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatalf("commit traffic between keyless resets failed")
		}
		res, err = svc.ResetAllClientsTrafficManual("", nil)
		if err != nil || res == nil || res.Replayed {
			t.Fatalf("second keyless manual reset = %+v err=%v", res, err)
		}
		if u := clientTxnUsage(t, db, client.Id); u.Cycle != 2 || u.BaseUp != 125 || u.TotalUp != 125 {
			t.Fatalf("second keyless reset usage = %+v", u)
		}
		var idemCount int64
		if err := db.Model(&model.ClientIdempotency{}).Count(&idemCount).Error; err != nil || idemCount != 0 {
			t.Fatalf("keyless reset wrote idempotency rows=%d err=%v", idemCount, err)
		}

		empty := ""
		_, err = svc.ResetAllClientsTrafficManual("admin", &empty)
		var ce *ClientResourceError
		if !errors.As(err, &ce) || ce.Code != "IDEMPOTENCY_KEY_REQUIRED" {
			t.Fatalf("empty explicit key error = %v", err)
		}
		long := strings.Repeat("k", clientIdempotencyMaxKey+1)
		_, err = svc.ResetAllClientsTrafficManual("admin", &long)
		if !errors.As(err, &ce) || ce.Code != "INVALID_IDEMPOTENCY_KEY" {
			t.Fatalf("oversized explicit key error = %v", err)
		}
		ghostKey := "ghost-operator-key"
		_, err = svc.ResetAllClientsTrafficManual("missing-operator", &ghostKey)
		if !errors.As(err, &ce) || ce.Code != "UNAUTHORIZED" {
			t.Fatalf("missing identity keyed reset error = %v", err)
		}
		if u := clientTxnUsage(t, db, client.Id); u.Cycle != 2 || u.BaseUp != 125 || u.TotalUp != 125 {
			t.Fatalf("invalid/ghost keyed reset fell back to resetting traffic: %+v", u)
		}
		if err := db.Model(&model.ClientIdempotency{}).Count(&idemCount).Error; err != nil || idemCount != 0 {
			t.Fatalf("invalid/ghost keyed reset wrote idempotency rows=%d err=%v", idemCount, err)
		}
	})
}

func TestManualResetSameKeyConcurrentPostgres(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL concurrent manual reset test")
	}
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	db := manualResetSimpleDB(t)
	prevLast := LastUpdate
	t.Cleanup(func() { LastUpdate = prevLast })
	client := seedManualResetSimpleClient(t, db)

	key := "manual-concurrent-key"
	start := make(chan struct{})
	type outcome struct {
		res *ManualResetResult
		err error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
			results <- outcome{res: res, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	replayed := 0
	for got := range results {
		if got.err != nil || got.res == nil {
			t.Fatalf("concurrent same-key manual reset = %+v err=%v", got.res, got.err)
		}
		if got.res.Replayed {
			replayed++
		}
	}
	if replayed != 1 {
		t.Fatalf("concurrent same-key manual reset replayed=%d, want exactly 1", replayed)
	}
	if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
		t.Fatalf("concurrent same-key manual reset ran more than once: %+v", u)
	}
	if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
		t.Fatalf("concurrent same-key manual reset audits=%d, want 1", len(audits))
	}
	var rows int64
	if err := db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", key).Count(&rows).Error; err != nil || rows != 1 {
		t.Fatalf("concurrent same-key idempotency rows=%d err=%v", rows, err)
	}
}

func TestManualResetRegistrationFailureRollsBackBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, _ := setupProductionApplyCore(t, nil)
		bindLegacyResetTestScheduler(t, db, false, 60)
		prevLast := LastUpdate
		t.Cleanup(func() { LastUpdate = prevLast })
		client := saveVLESSClientMany(t, "manual-reg-fail", "62626262-6262-4262-8262-626262626099", []uint{inbound.Id})
		if err := db.Where("client_id = ?", client.Id).Delete(&model.ClientUsage{}).Error; err != nil {
			t.Fatalf("replace manual registration failure usage failed")
		}
		if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
			t.Fatalf("seed manual registration failure usage failed")
		}
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
			t.Fatalf("disable manual registration failure client failed")
		}
		beforeState, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatalf("load core apply state before registration failure failed")
		}
		cleanup := resetScheduleInstallCoreApplyFailureTrigger(t, db)
		LastUpdate = 0
		key := "manual-registration-failure-key"
		res, err := (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
		cleanup()
		var ce *ClientResourceError
		if !errors.As(err, &ce) || ce.Code != "DB_ERROR" || res != nil {
			t.Fatalf("manual registration failure expected DB_ERROR/no result res=%+v err=%v", res, err)
		}
		if got := clientTxnReload(t, db, client.Id); got.Enable {
			t.Fatalf("manual registration failure did not roll back client enable")
		}
		if u := clientTxnUsage(t, db, client.Id); u.Cycle != 0 || u.BaseUp != 0 || u.TotalUp != 100 {
			t.Fatalf("manual registration failure did not roll back usage: %+v", u)
		}
		if len(clientTxnAudits(t, db, "reset")) != 0 || LastUpdate != 0 {
			t.Fatalf("manual registration failure fabricated audit/LastUpdate")
		}
		var idemCount int64
		if err := db.Model(&model.ClientIdempotency{}).Count(&idemCount).Error; err != nil || idemCount != 0 {
			t.Fatalf("manual registration failure retained idempotency rows=%d err=%v", idemCount, err)
		}
		afterState, err := loadCoreApplyStateTx(db, false)
		if err != nil || afterState.Version != beforeState.Version || len(afterState.Pending) != len(beforeState.Pending) {
			t.Fatalf("manual registration failure moved core apply state before=%+v after=%+v err=%v", beforeState, afterState, err)
		}
		retry, err := (&ClientService{}).ResetAllClientsTrafficManual("admin", &key)
		if err != nil || retry == nil || retry.Replayed || retry.CoreApply.Version != beforeState.Version+1 {
			t.Fatalf("manual registration retry after rollback = %+v err=%v", retry, err)
		}
		if got := clientTxnReload(t, db, client.Id); !got.Enable {
			t.Fatalf("manual registration retry did not re-enable client")
		}
		if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 {
			t.Fatalf("manual registration retry usage = %+v", u)
		}
		if len(clientTxnAudits(t, db, "reset")) != 1 || LastUpdate == 0 {
			t.Fatalf("manual registration retry audit/LastUpdate mismatch")
		}
		if err := db.Model(&model.ClientIdempotency{}).Count(&idemCount).Error; err != nil || idemCount != 1 {
			t.Fatalf("manual registration retry idempotency rows=%d err=%v", idemCount, err)
		}
	})
}
