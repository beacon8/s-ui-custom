package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func resetScheduleConfigure(t *testing.T, db *gorm.DB, spec string, last int64) {
	t.Helper()
	settings := &SettingService{}
	payload, _ := json.Marshal(map[string]string{"globalReset": spec})
	if err := settings.Save(db, payload); err != nil {
		t.Fatalf("save global reset schedule failed")
	}
	if err := settings.SetGlobalResetLast(last); err != nil {
		t.Fatalf("set armed global reset boundary failed")
	}
}

func resetScheduleSeedClient(t *testing.T, db *gorm.DB, name string, disabled bool) (*model.Client, *model.Inbound) {
	t.Helper()
	inbound := &model.Inbound{
		Type: "trojan", Tag: "sched-" + name, Enable: true,
		Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("seed scheduled reset inbound failed")
	}
	client := &model.Client{
		Name: name, Enable: true, Config: json.RawMessage(`{"trojan":{"password":"pw"}}`), Links: json.RawMessage(`[]`),
		Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id)),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("seed scheduled reset client failed")
	}
	if disabled {
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
			t.Fatalf("disable scheduled reset client failed")
		}
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
		t.Fatalf("seed scheduled reset relation failed")
	}
	if err := db.Create(&model.ClientUsage{
		ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 55, Cycle: 0,
	}).Error; err != nil {
		t.Fatalf("seed scheduled reset usage failed")
	}
	return client, inbound
}

func resetScheduleInstallSettingUpdateTrigger(t *testing.T, db *gorm.DB, mode string) func() {
	t.Helper()
	if db.Dialector.Name() == config.DBPostgres {
		body := "RETURN NULL;"
		if mode == "error" {
			body = "RAISE EXCEPTION 'injected global reset setting failure';"
		}
		if err := db.Exec(fmt.Sprintf(`CREATE OR REPLACE FUNCTION reset_schedule_setting_fail_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.key = 'globalResetLast' THEN
    %s
  END IF;
  RETURN NEW;
END $$`, body)).Error; err != nil {
			t.Fatalf("create reset schedule setting trigger function failed")
		}
		if err := db.Exec(`CREATE TRIGGER reset_schedule_setting_fail BEFORE UPDATE ON settings FOR EACH ROW EXECUTE FUNCTION reset_schedule_setting_fail_fn()`).Error; err != nil {
			t.Fatalf("create reset schedule setting trigger failed")
		}
		return func() {
			_ = db.Exec(`DROP TRIGGER IF EXISTS reset_schedule_setting_fail ON settings`).Error
			_ = db.Exec(`DROP FUNCTION IF EXISTS reset_schedule_setting_fail_fn()`).Error
		}
	}
	body := "SELECT RAISE(IGNORE);"
	if mode == "error" {
		body = "SELECT RAISE(ABORT, 'injected global reset setting failure');"
	}
	if err := db.Exec(fmt.Sprintf(`CREATE TRIGGER reset_schedule_setting_fail BEFORE UPDATE ON settings WHEN OLD.key = 'globalResetLast' BEGIN %s END`, body)).Error; err != nil {
		t.Fatalf("create sqlite reset schedule setting trigger failed")
	}
	return func() { _ = db.Exec(`DROP TRIGGER IF EXISTS reset_schedule_setting_fail`).Error }
}

func resetScheduleInstallCoreApplyFailureTrigger(t *testing.T, db *gorm.DB) func() {
	t.Helper()
	if db.Dialector.Name() == config.DBPostgres {
		if err := db.Exec(`CREATE OR REPLACE FUNCTION reset_schedule_core_fail_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (TG_OP = 'INSERT' AND NEW.key = 'coreApplyState') OR (TG_OP = 'UPDATE' AND OLD.key = 'coreApplyState') THEN
    RAISE EXCEPTION 'injected core apply storage failure';
  END IF;
  RETURN NEW;
END $$`).Error; err != nil {
			t.Fatalf("create core apply failure function failed")
		}
		if err := db.Exec(`CREATE TRIGGER reset_schedule_core_fail BEFORE INSERT OR UPDATE ON settings FOR EACH ROW EXECUTE FUNCTION reset_schedule_core_fail_fn()`).Error; err != nil {
			t.Fatalf("create core apply failure trigger failed")
		}
		return func() {
			_ = db.Exec(`DROP TRIGGER IF EXISTS reset_schedule_core_fail ON settings`).Error
			_ = db.Exec(`DROP FUNCTION IF EXISTS reset_schedule_core_fail_fn()`).Error
		}
	}
	if err := db.Exec(`CREATE TRIGGER reset_schedule_core_fail_insert BEFORE INSERT ON settings WHEN NEW.key = 'coreApplyState' BEGIN SELECT RAISE(ABORT, 'injected core apply storage failure'); END`).Error; err != nil {
		t.Fatalf("create sqlite core insert failure trigger failed")
	}
	if err := db.Exec(`CREATE TRIGGER reset_schedule_core_fail_update BEFORE UPDATE ON settings WHEN OLD.key = 'coreApplyState' BEGIN SELECT RAISE(ABORT, 'injected core apply storage failure'); END`).Error; err != nil {
		t.Fatalf("create sqlite core update failure trigger failed")
	}
	return func() {
		_ = db.Exec(`DROP TRIGGER IF EXISTS reset_schedule_core_fail_insert`).Error
		_ = db.Exec(`DROP TRIGGER IF EXISTS reset_schedule_core_fail_update`).Error
	}
}

func resetScheduleWaitAdvisory(t *testing.T, db *gorm.DB, holderPID, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var count int64
		err := db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'
			  AND ? = ANY(pg_blocking_pids(pid))`, holderPID).Scan(&count).Error
		if err == nil && int(count) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d PostgreSQL advisory waiter(s), observed=%d", want, count)
		}
	}
}

func TestScheduledGlobalResetSemanticsDualBackend(t *testing.T) {
	scenarios := []string{
		"schedule_arm_due_restart_new_traffic",
		"missed_periods_disabled_change_manual",
		"settings_write_failure_rollback",
		"commit_error_and_lost_ack",
		"core_apply_registration_failure_rolls_back",
		"settings_change_clear_failure_rolls_back",
		"concurrent_ticks_serialized",
	}
	runClientTxnIsolated(t, "TestScheduledGlobalResetSemanticsDualBackend", false,
		clientTxnDualExpectations(scenarios...), nil, func(t *testing.T) {
			t.Run("schedule_arm_due_restart_new_traffic", func(t *testing.T) {
				withClientTxnDualDB(t, "schedule_arm_due_restart_new_traffic", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, _ := resetScheduleSeedClient(t, db, "arm-due", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "0 0 1 * *", 0)
					svc := &ClientService{}
					res, err := svc.RunScheduledGlobalReset(now)
					if err != nil || res.State != ScheduledGlobalResetArmed || res.NextReset <= now.Unix() {
						t.Fatalf("initial arm failed state=%s err=%v", res.State, err)
					}
					armed, _ := (&SettingService{}).GetGlobalResetLast()
					if armed != res.NextReset {
						t.Errorf("armed boundary not persisted: got=%d want=%d", armed, res.NextReset)
					}
					if LastUpdate != 0 {
						t.Errorf("initial arm published LastUpdate")
					}
					wait, err := svc.RunScheduledGlobalReset(now.Add(time.Second))
					if err != nil || wait.State != ScheduledGlobalResetWaiting || wait.NextReset != res.NextReset {
						t.Errorf("pre-boundary tick was not waiting state=%s err=%v", wait.State, err)
					}
					if err := (&SettingService{}).SetGlobalResetLast(now.Unix() - 1); err != nil {
						t.Fatalf("arm due boundary failed")
					}
					LastUpdate = 0
					due, err := svc.RunScheduledGlobalReset(now)
					if err != nil || due.State != ScheduledGlobalResetReset || due.NextReset <= now.Unix() || len(due.InboundIDs) != 1 {
						t.Errorf("due reset failed state=%s next=%d inbound=%d err=%v", due.State, due.NextReset, len(due.InboundIDs), err)
					}
					got := clientTxnReload(t, db, client.Id)
					u := clientTxnUsage(t, db, client.Id)
					if !got.Enable || u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
						t.Errorf("due reset client/usage mismatch enable=%v cycle=%d base=%d", got.Enable, u.Cycle, u.BaseUp)
					}
					if LastUpdate != now.Unix() {
						t.Errorf("due reset did not publish LastUpdate=%d want=%d", LastUpdate, now.Unix())
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 || string(audits[0].Obj) != `"all"` {
						t.Errorf("due reset audit count=%d want 1", len(audits))
					}
					// New process/service instance after restart must see the
					// committed next boundary and not repeat the reset.
					restarted := &ClientService{}
					again, err := restarted.RunScheduledGlobalReset(now.Add(time.Second))
					if err != nil || again.State != ScheduledGlobalResetWaiting || again.NextReset != due.NextReset {
						t.Errorf("restart duplicate prevention failed state=%s err=%v", again.State, err)
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 {
						t.Errorf("restart repeated cycle=%d", u.Cycle)
					}
					tx := db.Begin()
					if err := database.ApplyClientUsageDelta(tx, client.Id, 30, 20, 1700000000); err != nil {
						_ = tx.Rollback().Error
						t.Fatalf("apply new traffic failed")
					}
					if err := tx.Commit().Error; err != nil {
						t.Fatalf("commit new traffic failed")
					}
					if tick, err := restarted.RunScheduledGlobalReset(now.Add(2 * time.Second)); err != nil || tick.State != ScheduledGlobalResetWaiting {
						t.Errorf("post-reset tick did not wait state=%s err=%v", tick.State, err)
					}
					if u := clientTxnUsage(t, db, client.Id); u.TotalUp != 130 || u.TotalDown != 20 || u.BaseUp != 100 || u.BaseDown != 0 || u.Cycle != 1 {
						t.Errorf("new traffic was double-cleared total=%d/%d base=%d/%d cycle=%d", u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.Cycle)
					}
				})
			})
			t.Run("missed_periods_disabled_change_manual", func(t *testing.T) {
				withClientTxnDualDB(t, "missed_periods_disabled_change_manual", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, _ := resetScheduleSeedClient(t, db, "missed", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "* * * * *", now.Unix()-10*86400)
					svc := &ClientService{}
					res, err := svc.RunScheduledGlobalReset(now)
					if err != nil || res.State != ScheduledGlobalResetReset || res.NextReset <= now.Unix() {
						t.Fatalf("missed periods tick failed state=%s err=%v", res.State, err)
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 {
						t.Errorf("missed periods repeated reset cycle=%d", u.Cycle)
					}
					if next, _ := svc.RunScheduledGlobalReset(now.Add(time.Second)); next.State != ScheduledGlobalResetWaiting {
						t.Errorf("missed-period next tick not waiting state=%s", next.State)
					}
					// Save schedule change clears old boundary; disable avoids reset.
					resetScheduleConfigure(t, db, "0 0 1 * *", now.Unix()+3600)
					settings := &SettingService{}
					change, _ := json.Marshal(map[string]string{"globalReset": "0 0 * * *"})
					if err := settings.Save(db, change); err != nil {
						t.Fatalf("change schedule failed")
					}
					if last, _ := settings.GetGlobalResetLast(); last != 0 {
						t.Errorf("schedule change did not clear armed boundary=%d", last)
					}
					armed, err := svc.RunScheduledGlobalReset(now)
					if err != nil || armed.State != ScheduledGlobalResetArmed || armed.NextReset <= now.Unix() {
						t.Errorf("new schedule did not arm state=%s err=%v", armed.State, err)
					}
					off, _ := json.Marshal(map[string]string{"globalReset": "off"})
					if err := settings.Save(db, off); err != nil {
						t.Fatalf("disable schedule failed")
					}
					if last, _ := settings.GetGlobalResetLast(); last != 0 {
						t.Errorf("disable schedule did not clear boundary=%d", last)
					}
					disabled, err := svc.RunScheduledGlobalReset(now)
					if err != nil || disabled.State != ScheduledGlobalResetDisabled {
						t.Errorf("disabled schedule ran state=%s err=%v", disabled.State, err)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
						t.Errorf("disabled schedule changed audits=%d", len(audits))
					}
					// Manual reset still acts immediately without moving armed boundary.
					resetScheduleConfigure(t, db, "0 0 1 * *", 0)
					manualNow := now.Add(30 * time.Second)
					manualArmed, _ := svc.RunScheduledGlobalReset(manualNow)
					if manualArmed.State != ScheduledGlobalResetArmed {
						t.Fatalf("manual setup arm failed")
					}
					armedBefore, _ := settings.GetGlobalResetLast()
					if _, err := svc.ResetAllClientsTraffic(); err != nil {
						t.Fatalf("manual ResetAllClientsTraffic failed")
					}
					armedAfter, _ := settings.GetGlobalResetLast()
					if armedAfter != armedBefore {
						t.Errorf("manual reset changed armed boundary before=%d after=%d", armedBefore, armedAfter)
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 2 {
						t.Errorf("manual reset cycle=%d want 2", u.Cycle)
					}
				})
			})
			t.Run("settings_write_failure_rollback", func(t *testing.T) {
				withClientTxnDualDB(t, "settings_write_failure_rollback", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, _ := resetScheduleSeedClient(t, db, "setting-fail", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					svc := &ClientService{}
					for _, mode := range []string{"skip", "error"} {
						resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
						LastUpdate = 0
						cleanup := resetScheduleInstallSettingUpdateTrigger(t, db, mode)
						res, err := svc.RunScheduledGlobalReset(now)
						cleanup()
						if err == nil || len(res.InboundIDs) != 0 || res.State == ScheduledGlobalResetReset {
							t.Errorf("setting %s failure was accepted state=%s err=%v", mode, res.State, err)
						} else {
							var ce *ClientResourceError
							if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
								t.Errorf("setting %s failure expected safe DB_ERROR", mode)
							}
							if strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "UPDATE") || strings.Contains(err.Error(), "injected") {
								t.Errorf("setting %s failure leaked raw error", mode)
							}
						}
						if got := clientTxnReload(t, db, client.Id); got.Enable {
							t.Errorf("setting %s failure left client enabled", mode)
						}
						if u := clientTxnUsage(t, db, client.Id); u.Cycle != 0 || u.BaseUp != 0 || u.TotalUp != 100 {
							t.Errorf("setting %s failure left usage changed cycle=%d", mode, u.Cycle)
						}
						if LastUpdate != 0 || len(clientTxnAudits(t, db, "reset")) != 0 {
							t.Errorf("setting %s failure published LastUpdate/audit", mode)
						}
						if last, _ := (&SettingService{}).GetGlobalResetLast(); last != now.Unix()-60 {
							t.Errorf("setting %s failure advanced boundary=%d", mode, last)
						}
					}
					// After removing the trigger the same due tick resets once.
					res, err := svc.RunScheduledGlobalReset(now)
					if err != nil || res.State != ScheduledGlobalResetReset {
						t.Errorf("retry after setting failures failed state=%s err=%v", res.State, err)
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 {
						t.Errorf("retry reset usage mismatch cycle=%d", u.Cycle)
					}
				})
			})
			t.Run("commit_error_and_lost_ack", func(t *testing.T) {
				withClientTxnDualDB(t, "commit_error_and_lost_ack", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					prevCommit := clientResourceCommit
					t.Cleanup(func() {
						LastUpdate = prevLast
						clientResourceCommit = prevCommit
					})
					client, _ := resetScheduleSeedClient(t, db, "commit-fault", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
					svc := &ClientService{}
					var calls int
					clientResourceCommit = func(tx *gorm.DB) error {
						calls++
						return errors.New("injected commit error raw")
					}
					LastUpdate = 0
					res, err := svc.RunScheduledGlobalReset(now)
					var ce *ClientResourceError
					if !errors.As(err, &ce) || ce.Code != "DB_ERROR" || len(res.InboundIDs) != 0 {
						t.Errorf("scheduled commit error expected DB_ERROR/no inbounds")
					}
					if calls != 1 || LastUpdate != 0 {
						t.Errorf("scheduled commit error seam calls=%d or published LastUpdate", calls)
					}
					if got := clientTxnReload(t, db, client.Id); got.Enable {
						t.Errorf("scheduled commit error left client enabled")
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 0 {
						t.Errorf("scheduled commit error left cycle=%d", u.Cycle)
					}
					// Real commit success then sentinel: committed schedule/reset,
					// but COMMIT_UNCERTAIN, no inbounds, no LastUpdate.
					calls = 0
					clientResourceCommit = func(tx *gorm.DB) error {
						calls++
						if err := tx.Commit().Error; err != nil {
							return err
						}
						return errors.New("post-commit sentinel raw")
					}
					LastUpdate = 0
					res, err = svc.RunScheduledGlobalReset(now)
					ce = nil
					if !errors.As(err, &ce) || ce.Code != "COMMIT_UNCERTAIN" || len(res.InboundIDs) != 0 {
						t.Errorf("scheduled lost ack expected COMMIT_UNCERTAIN/no inbounds")
					}
					if err != nil && (strings.Contains(err.Error(), "sentinel") || strings.Contains(err.Error(), "do not repeat") == false) {
						t.Errorf("scheduled lost ack message unsafe or missing guidance")
					}
					if calls != 1 || LastUpdate != 0 {
						t.Errorf("scheduled lost ack seam calls=%d or published LastUpdate", calls)
					}
					withClientTxnFreshReadDB(t, db, func(t *testing.T, fresh *gorm.DB) {
						got := clientTxnReload(t, fresh, client.Id)
						u := clientTxnUsage(t, fresh, client.Id)
						next, _ := (&SettingService{}).GetGlobalResetLast()
						if !got.Enable || u.Cycle != 1 || u.BaseUp != 100 || next <= now.Unix() {
							t.Errorf("lost-ack committed reset/schedule not readable on fresh connection")
						}
					})
					if calls != 1 {
						t.Errorf("lost-ack fresh verification retriggered seam")
					}
				})
			})
			t.Run("core_apply_registration_failure_rolls_back", func(t *testing.T) {
				withClientTxnDualDB(t, "core_apply_registration_failure_rolls_back", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, inbound := resetScheduleSeedClient(t, db, "core-fail", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
					cleanup := resetScheduleInstallCoreApplyFailureTrigger(t, db)
					svc := &ClientService{}
					LastUpdate = 0
					res, err := svc.RunScheduledGlobalReset(now)
					cleanup()
					if err == nil || len(res.InboundIDs) != 0 || res.State == ScheduledGlobalResetReset {
						t.Errorf("core apply registration failure was accepted state=%s err=%v", res.State, err)
					}
					if got := clientTxnReload(t, db, client.Id); got.Enable {
						t.Errorf("core apply registration failure left client enabled")
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 0 || u.BaseUp != 0 {
						t.Errorf("core apply registration failure left usage changed cycle=%d", u.Cycle)
					}
					if LastUpdate != 0 || len(clientTxnAudits(t, db, "reset")) != 0 {
						t.Errorf("core apply registration failure published LastUpdate/audit")
					}
					if last, _ := (&SettingService{}).GetGlobalResetLast(); last != now.Unix()-60 {
						t.Errorf("core apply registration failure advanced boundary=%d", last)
					}
					res, err = svc.RunScheduledGlobalReset(now)
					if err != nil || res.State != ScheduledGlobalResetReset || res.CoreApply.Version == 0 || len(res.InboundIDs) != 1 {
						t.Errorf("retry after core registration failure failed state=%s version=%d err=%v", res.State, res.CoreApply.Version, err)
					}
					state, stateErr := loadCoreApplyStateTx(db, false)
					if stateErr != nil || len(state.Pending) != 1 || state.Pending[0].Version != res.CoreApply.Version {
						t.Errorf("committed reset core apply pending version missing/mismatched")
					} else if inboundIDs := normalizeUintList(state.Pending[0].Req.InboundIDs); len(inboundIDs) != 1 || inboundIDs[0] != inbound.Id {
						t.Errorf("committed reset core apply pending inbound target mismatch")
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 {
						t.Errorf("retry reset usage mismatch cycle=%d", u.Cycle)
					}
					wait, err := svc.RunScheduledGlobalReset(now.Add(time.Second))
					if err != nil || wait.State != ScheduledGlobalResetWaiting {
						t.Errorf("tick after committed core apply registration did not wait state=%s err=%v", wait.State, err)
					}
				})
			})
			t.Run("settings_change_clear_failure_rolls_back", func(t *testing.T) {
				withClientTxnDualDB(t, "settings_change_clear_failure_rolls_back", func(t *testing.T, db *gorm.DB) {
					settings := &SettingService{}
					payload, _ := json.Marshal(map[string]string{"globalReset": "0 0 1 * *"})
					if err := settings.Save(db, payload); err != nil {
						t.Fatalf("save initial schedule failed")
					}
					if err := settings.SetGlobalResetLast(4102444800); err != nil {
						t.Fatalf("set initial boundary failed")
					}
					cleanup := resetScheduleInstallSettingUpdateTrigger(t, db, "skip")
					newPayload, _ := json.Marshal(map[string]string{"globalReset": "0 0 * * *"})
					err := settings.Save(db, newPayload)
					cleanup()
					if err == nil {
						t.Errorf("schedule change with silently skipped boundary clear was accepted")
					}
					if spec, _ := settings.GetGlobalReset(); spec != "0 0 1 * *" {
						t.Errorf("failed schedule change did not roll back schedule: %q", spec)
					}
					if last, _ := settings.GetGlobalResetLast(); last != 4102444800 {
						t.Errorf("failed schedule change changed boundary=%d", last)
					}
					if err := settings.Save(db, newPayload); err != nil {
						t.Errorf("schedule change after trigger cleanup failed")
					}
					if spec, _ := settings.GetGlobalReset(); spec != "0 0 * * *" {
						t.Errorf("new schedule not stored after retry: %q", spec)
					}
					if last, _ := settings.GetGlobalResetLast(); last != 0 {
						t.Errorf("schedule change did not clear boundary after retry=%d", last)
					}
				})
			})
			t.Run("concurrent_ticks_serialized", func(t *testing.T) {
				withClientTxnDualDB(t, "concurrent_ticks_serialized", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, _ := resetScheduleSeedClient(t, db, "concurrent-tick", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
					type tickRes struct {
						res ScheduledGlobalResetResult
						err error
					}
					ch1 := make(chan tickRes, 1)
					ch2 := make(chan tickRes, 1)
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						b.arm()
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							res, err := (&ClientService{}).RunScheduledGlobalReset(now)
							ch1 <- tickRes{res: res, err: err}
						}()
						select {
						case <-b.atWrite:
						case <-time.After(8 * time.Second):
							t.Fatalf("concurrent tick barrier timeout")
						}
						started := make(chan struct{})
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							close(started)
							res, err := (&ClientService{}).RunScheduledGlobalReset(now)
							ch2 <- tickRes{res: res, err: err}
						}()
						select {
						case <-started:
						case <-time.After(3 * time.Second):
							t.Fatalf("second tick did not start")
						}
						select {
						case <-ch2:
							t.Errorf("second concurrent tick finished before first committed")
						default:
						}
						b.release()
						select {
						case r1 := <-ch1:
							if r1.err != nil {
								t.Errorf("first concurrent tick failed")
							}
						case <-time.After(8 * time.Second):
							t.Fatalf("first concurrent tick did not finish")
						}
						select {
						case r2 := <-ch2:
							if r2.err != nil {
								t.Errorf("second concurrent tick failed")
							}
						case <-time.After(8 * time.Second):
							t.Fatalf("second concurrent tick did not finish")
						}
					})
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 {
						t.Errorf("concurrent ticks advanced cycle=%d want 1", u.Cycle)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
						t.Errorf("concurrent ticks wrote audits=%d want 1", len(audits))
					}
				})
			})
		})
}

func TestScheduledGlobalResetConcurrentPostgres(t *testing.T) {
	scenarios := []string{"advisory_waiter_ticks_single_reset", "schedule_change_waits_for_tick", "reset_settings_waits_for_tick"}
	runClientTxnIsolated(t, "TestScheduledGlobalResetConcurrentPostgres", true,
		clientTxnPGExpectations(scenarios...), nil, func(t *testing.T) {
			t.Run("advisory_waiter_ticks_single_reset", func(t *testing.T) {
				withClientTxnPostgres(t, "advisory_waiter_ticks_single_reset", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, _ := resetScheduleSeedClient(t, db, "advisory-ticks", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
					holder := db.Begin()
					if holder.Error != nil {
						t.Fatalf("begin advisory holder failed")
					}
					if err := lockGlobalResetScheduleTx(holder); err != nil {
						_ = holder.Rollback().Error
						t.Fatalf("acquire advisory holder failed")
					}
					holderPID, err := clientTxnCapturePGPID(holder)
					if err != nil {
						_ = holder.Rollback().Error
						t.Fatalf("capture advisory holder pid failed")
					}
					type tickRes struct {
						res ScheduledGlobalResetResult
						err error
					}
					ch1 := make(chan tickRes, 1)
					ch2 := make(chan tickRes, 1)
					var wg sync.WaitGroup
					wg.Add(2)
					go func() {
						defer wg.Done()
						res, err := (&ClientService{}).RunScheduledGlobalReset(now)
						ch1 <- tickRes{res, err}
					}()
					go func() {
						defer wg.Done()
						res, err := (&ClientService{}).RunScheduledGlobalReset(now)
						ch2 <- tickRes{res, err}
					}()
					resetScheduleWaitAdvisory(t, db, holderPID, 2)
					_ = holder.Rollback().Error
					var r1, r2 tickRes
					select {
					case r1 = <-ch1:
					case <-time.After(8 * time.Second):
						t.Fatalf("first advisory tick timeout")
					}
					select {
					case r2 = <-ch2:
					case <-time.After(8 * time.Second):
						t.Fatalf("second advisory tick timeout")
					}
					wg.Wait()
					if r1.err != nil || r2.err != nil {
						t.Errorf("concurrent advisory ticks errored")
					}
					resetCode := 0
					waitCode := 0
					for _, r := range []tickRes{r1, r2} {
						switch r.res.State {
						case ScheduledGlobalResetReset:
							resetCode++
						case ScheduledGlobalResetWaiting:
							waitCode++
						}
					}
					if resetCode != 1 || waitCode != 1 {
						t.Errorf("concurrent ticks states reset=%d waiting=%d want 1/1", resetCode, waitCode)
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 {
						t.Errorf("concurrent advisory ticks cycle=%d", u.Cycle)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
						t.Errorf("concurrent advisory ticks audit=%d", len(audits))
					}
				})
			})
			t.Run("schedule_change_waits_for_tick", func(t *testing.T) {
				withClientTxnPostgres(t, "schedule_change_waits_for_tick", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, _ := resetScheduleSeedClient(t, db, "schedule-change", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "0 0 1 * *", now.Unix()-60)
					rowHolder := db.Begin()
					if rowHolder.Error != nil {
						t.Fatalf("begin row holder failed")
					}
					var heldID uint
					if err := rowHolder.Raw("SELECT id FROM clients WHERE id = ? FOR UPDATE", client.Id).Scan(&heldID).Error; err != nil || heldID != client.Id {
						_ = rowHolder.Rollback().Error
						t.Fatalf("acquire client row holder failed")
					}
					type tickRes struct {
						res ScheduledGlobalResetResult
						err error
					}
					tickCh := make(chan tickRes, 1)
					saveCh := make(chan error, 1)
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						var releaseOnce sync.Once
						releaseRow := func() { releaseOnce.Do(func() { _ = rowHolder.Rollback().Error }) }
						defer releaseRow()
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							res, err := (&ClientService{}).RunScheduledGlobalReset(now)
							tickCh <- tickRes{res, err}
						}()
						holder := b.waitLockIdentity(t, false)
						saveStarted := make(chan struct{})
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							close(saveStarted)
							payload, _ := json.Marshal(map[string]string{"globalReset": "0 0 * * *"})
							saveCh <- (&SettingService{}).Save(db, payload)
						}()
						select {
						case <-saveStarted:
						case <-time.After(3 * time.Second):
							t.Fatalf("schedule save did not start")
						}
						resetScheduleWaitAdvisory(t, db, holder.PID, 1)
						releaseRow()
						select {
						case r := <-tickCh:
							if r.err != nil || r.res.State != ScheduledGlobalResetReset {
								t.Errorf("tick during schedule change failed state=%s err=%v", r.res.State, r.err)
							}
						case <-time.After(8 * time.Second):
							t.Fatalf("tick during schedule change timeout")
						}
						select {
						case err := <-saveCh:
							if err != nil {
								t.Errorf("schedule change failed")
							}
						case <-time.After(8 * time.Second):
							t.Fatalf("schedule change timeout")
						}
					})
					settings := &SettingService{}
					spec, err := settings.GetGlobalReset()
					if err != nil || spec != "0 0 * * *" {
						t.Errorf("new schedule was not stored spec=%q err=%v", spec, err)
					}
					if last, _ := settings.GetGlobalResetLast(); last != 0 {
						t.Errorf("old tick overwrote new schedule boundary=%d", last)
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 {
						t.Errorf("schedule change tick reset cycle=%d", u.Cycle)
					}
					armed, err := (&ClientService{}).RunScheduledGlobalReset(now.Add(time.Second))
					if err != nil || armed.State != ScheduledGlobalResetArmed || armed.NextReset <= now.Unix() {
						t.Errorf("new schedule did not arm after change state=%s err=%v", armed.State, err)
					}
				})
			})
			t.Run("reset_settings_waits_for_tick", func(t *testing.T) {
				withClientTxnPostgres(t, "reset_settings_waits_for_tick", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					client, _ := resetScheduleSeedClient(t, db, "reset-settings-wait", true)
					now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
					resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
					rowHolder := db.Begin()
					if rowHolder.Error != nil {
						t.Fatalf("begin reset settings row holder failed")
					}
					var heldID uint
					if err := rowHolder.Raw("SELECT id FROM clients WHERE id = ? FOR UPDATE", client.Id).Scan(&heldID).Error; err != nil || heldID != client.Id {
						_ = rowHolder.Rollback().Error
						t.Fatalf("lock reset settings client row failed")
					}
					type tickRes struct {
						res ScheduledGlobalResetResult
						err error
					}
					tickCh := make(chan tickRes, 1)
					resetCh := make(chan error, 1)
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						var releaseOnce sync.Once
						releaseRow := func() { releaseOnce.Do(func() { _ = rowHolder.Rollback().Error }) }
						defer releaseRow()
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							res, err := (&ClientService{}).RunScheduledGlobalReset(now)
							tickCh <- tickRes{res, err}
						}()
						holder := b.waitLockIdentity(t, false)
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							resetCh <- (&SettingService{}).ResetSettings()
						}()
						resetScheduleWaitAdvisory(t, db, holder.PID, 1)
						releaseRow()
						select {
						case r := <-tickCh:
							if r.err != nil || r.res.State != ScheduledGlobalResetReset {
								t.Errorf("tick during ResetSettings failed state=%s err=%v", r.res.State, r.err)
							}
						case <-time.After(8 * time.Second):
							t.Fatalf("tick during ResetSettings timeout")
						}
						select {
						case err := <-resetCh:
							if err != nil {
								t.Errorf("ResetSettings failed")
							}
						case <-time.After(8 * time.Second):
							t.Fatalf("ResetSettings timeout")
						}
					})
					var scheduleRows int64
					if err := db.Model(&model.Setting{}).Where("key IN ?", []string{"globalReset", "globalResetLast"}).Count(&scheduleRows).Error; err != nil || scheduleRows != 0 {
						t.Errorf("ResetSettings did not clear schedule rows after tick: rows=%d", scheduleRows)
					}
					state, _ := loadCoreApplyStateTx(db, false)
					if len(state.Pending) != 1 {
						t.Errorf("ResetSettings concurrent tick did not retain pending core apply")
					}
					if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 {
						t.Errorf("ResetSettings concurrent tick reset cycle=%d", u.Cycle)
					}
				})
			})
		})
}

func TestScheduledGlobalResetCoreApplyRecoveryBothBackends(t *testing.T) {
	t.Run("apply_failure_then_retry", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := setupProductionApplyCore(t, nil)
			bindLegacyResetTestScheduler(t, db, false, 60)
			prevLast := LastUpdate
			t.Cleanup(func() { LastUpdate = prevLast })
			client := saveVLESSClientMany(t, "reset-core-recovery", "41414141-4141-4141-8141-414141414099", []uint{inbound.Id})
			if err := db.Where("client_id = ?", client.Id).Delete(&model.ClientUsage{}).Error; err != nil {
				t.Fatalf("replace core recovery usage failed")
			}
			if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
				t.Fatalf("seed core recovery usage failed")
			}
			if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
				t.Fatalf("disable core recovery client failed")
			}
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
			beforeState, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatalf("load core apply state before reset failed")
			}
			attempts := 0
			failApply := true
			coreApplyApplyHook = func(version uint64, kind, target string) error {
				if failApply && target == inbound.Tag && (kind == "inbound_users" || kind == "inbound_rebuild_add" || kind == "inbound_add" || kind == "revoke_invalid_auth") {
					attempts++
					return errors.New("injected core apply failure")
				}
				return nil
			}
			LastUpdate = 0
			res, err := (&ClientService{}).RunScheduledGlobalReset(now)
			if err != nil || res.State != ScheduledGlobalResetReset || len(res.InboundIDs) != 1 {
				t.Fatalf("scheduled reset core apply failure setup failed state=%s err=%v", res.State, err)
			}
			if res.CoreApply.Version != beforeState.Version+1 || res.CoreApplyResult.State != "failed" || attempts == 0 {
				t.Errorf("core apply failure result mismatch version=%d want=%d state=%s attempts=%d", res.CoreApply.Version, beforeState.Version+1, res.CoreApplyResult.State, attempts)
			}
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil || state.Version != res.CoreApply.Version || len(state.Pending) != 1 || state.Pending[0].Version != res.CoreApply.Version {
				t.Errorf("failed core apply pending state missing")
			}
			if u := clientTxnUsage(t, db, client.Id); u.Cycle != 1 || u.BaseUp != 100 {
				t.Errorf("committed reset usage lost after core apply failure cycle=%d", u.Cycle)
			}
			if LastUpdate != now.Unix() || len(clientTxnAudits(t, db, "reset")) != 1 {
				t.Errorf("committed reset publish/audit mismatch after core apply failure")
			}
			wait, err := (&ClientService{}).RunScheduledGlobalReset(now.Add(time.Second))
			if err != nil || wait.State != ScheduledGlobalResetWaiting {
				t.Errorf("next tick after failed core apply did not wait state=%s err=%v", wait.State, err)
			}
			state2, _ := loadCoreApplyStateTx(db, false)
			if state2.Version != res.CoreApply.Version || len(state2.Pending) != 1 {
				t.Errorf("next tick re-registered reset/core apply version=%d want=%d", state2.Version, res.CoreApply.Version)
			}
			tx := db.Begin()
			if err := database.ApplyClientUsageDelta(tx, client.Id, 25, 5, 1700000000); err != nil {
				_ = tx.Rollback().Error
				t.Fatalf("apply new traffic after core failure failed")
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatalf("commit new traffic after core failure failed")
			}
			failApply = false
			coreApplyApplyHook = nil
			retried, err := RetryCoreApply()
			if err != nil || retried.State != "applied" || retried.Version != res.CoreApply.Version {
				t.Errorf("RetryCoreApply after apply failure = %+v err=%v", retried, err)
			}
			state3, _ := loadCoreApplyStateTx(db, false)
			if state3.Version != res.CoreApply.Version || len(state3.Pending) != 0 || state3.Applied != res.CoreApply.Version {
				t.Errorf("core apply retry did not apply pending version only")
			}
			if u := clientTxnUsage(t, db, client.Id); u.TotalUp != 125 || u.TotalDown != 5 || u.BaseUp != 100 || u.BaseDown != 0 || u.Cycle != 1 {
				t.Errorf("core apply retry re-ran reset or lost new traffic total=%d/%d base=%d/%d cycle=%d", u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.Cycle)
			}
			if len(clientTxnAudits(t, db, "reset")) != 1 {
				t.Errorf("core apply retry duplicated reset audit")
			}
		})
	})
	t.Run("lost_commit_ack_pending_retry", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := setupProductionApplyCore(t, nil)
			bindLegacyResetTestScheduler(t, db, false, 60)
			prevLast := LastUpdate
			prevCommit := clientResourceCommit
			t.Cleanup(func() {
				LastUpdate = prevLast
				clientResourceCommit = prevCommit
			})
			client := saveVLESSClientMany(t, "reset-lost-ack-core", "42424242-4242-4242-8242-424242424099", []uint{inbound.Id})
			if err := db.Where("client_id = ?", client.Id).Delete(&model.ClientUsage{}).Error; err != nil {
				t.Fatalf("replace lost ack core usage failed")
			}
			if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
				t.Fatalf("seed lost ack core usage failed")
			}
			if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
				t.Fatalf("disable lost ack client failed")
			}
			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			resetScheduleConfigure(t, db, "* * * * *", now.Unix()-60)
			beforeState, _ := loadCoreApplyStateTx(db, false)
			clientResourceCommit = func(tx *gorm.DB) error {
				if err := tx.Commit().Error; err != nil {
					return err
				}
				return errors.New("post-commit sentinel raw")
			}
			LastUpdate = 0
			res, err := (&ClientService{}).RunScheduledGlobalReset(now)
			var ce *ClientResourceError
			if !errors.As(err, &ce) || ce.Code != "COMMIT_UNCERTAIN" || len(res.InboundIDs) != 0 || res.CoreApply.Version != 0 {
				t.Errorf("lost ack expected COMMIT_UNCERTAIN/no published result")
			}
			if LastUpdate != 0 {
				t.Errorf("lost ack published LastUpdate")
			}
			clientResourceCommit = prevCommit
			withClientTxnFreshReadDB(t, db, func(t *testing.T, fresh *gorm.DB) {
				got := clientTxnReload(t, fresh, client.Id)
				u := clientTxnUsage(t, fresh, client.Id)
				next, _ := (&SettingService{}).GetGlobalResetLast()
				state, stateErr := loadCoreApplyStateTx(fresh, false)
				if !got.Enable || u.Cycle != 1 || u.BaseUp != 100 || next <= now.Unix() || stateErr != nil ||
					state.Version != beforeState.Version+1 || len(state.Pending) != 1 || state.Pending[0].Version != state.Version {
					t.Errorf("lost ack committed reset/pending core apply not readable on fresh connection")
				}
			})
			tx := db.Begin()
			if err := database.ApplyClientUsageDelta(tx, client.Id, 25, 5, 1700000000); err != nil {
				_ = tx.Rollback().Error
				t.Fatalf("apply new traffic after lost ack failed")
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatalf("commit new traffic after lost ack failed")
			}
			wait, err := (&ClientService{}).RunScheduledGlobalReset(now.Add(time.Second))
			if err != nil || wait.State != ScheduledGlobalResetWaiting {
				t.Errorf("tick after lost ack committed boundary did not wait state=%s err=%v", wait.State, err)
			}
			retried, err := RetryCoreApply()
			if err != nil || retried.State != "applied" || retried.Version != beforeState.Version+1 {
				t.Errorf("RetryCoreApply after lost ack = %+v err=%v", retried, err)
			}
			state, _ := loadCoreApplyStateTx(db, false)
			if state.Version != beforeState.Version+1 || len(state.Pending) != 0 || state.Applied != state.Version {
				t.Errorf("lost ack pending core apply not applied once")
			}
			if u := clientTxnUsage(t, db, client.Id); u.TotalUp != 125 || u.TotalDown != 5 || u.BaseUp != 100 || u.BaseDown != 0 || u.Cycle != 1 {
				t.Errorf("lost ack recovery re-ran reset or lost new traffic total=%d/%d base=%d/%d cycle=%d", u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.Cycle)
			}
			if len(clientTxnAudits(t, db, "reset")) != 1 {
				t.Errorf("lost ack recovery duplicated audit")
			}
		})
	})
}
