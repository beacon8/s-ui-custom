package cronjob

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"

	"github.com/op/go-logging"
)

func resetTrafficJobTestDB(t *testing.T) string {
	t.Helper()
	logger.InitLogger(logging.CRITICAL)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_DB_ENV_FILE", fmt.Sprintf("%s/absent.env", t.TempDir()))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("init sqlite test db failed")
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return config.GetDBPath()
}

func TestResetTrafficJobSettingFailureRollsBackAndDoesNotRepeat(t *testing.T) {
	resetTrafficJobTestDB(t)
	db := database.GetDB()
	settings := &service.SettingService{}
	payload, _ := json.Marshal(map[string]string{"globalReset": "* * * * *"})
	if err := settings.Save(db, payload); err != nil {
		t.Fatalf("save schedule failed")
	}
	due := time.Now().Unix() - 60
	if err := settings.SetGlobalResetLast(due); err != nil {
		t.Fatalf("arm due boundary failed")
	}
	inbound := &model.Inbound{
		Id: 1, Type: "trojan", Tag: "reset-in", Enable: true,
		Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("seed inbound failed")
	}
	client := &model.Client{
		Name: "reset-client", Enable: true, Config: json.RawMessage(`{"trojan":{"password":"pw"}}`), Links: json.RawMessage(`[]`),
		Inbounds: json.RawMessage(`[1]`),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("seed client failed")
	}
	if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
		t.Fatalf("disable client failed")
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: 1, Position: 0}).Error; err != nil {
		t.Fatalf("seed client inbound failed")
	}
	if err := db.Create(&model.ClientUsage{
		ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 55, Cycle: 0,
	}).Error; err != nil {
		t.Fatalf("seed usage failed")
	}
	if err := db.Exec(`CREATE TRIGGER reset_all_settings_fail BEFORE UPDATE ON settings WHEN OLD.key = 'globalResetLast' BEGIN SELECT RAISE(ABORT, 'injected setting failure'); END`).Error; err != nil {
		t.Fatalf("create setting failure trigger failed")
	}
	service.LastUpdate = 0
	job := NewResetTrafficJob()
	job.Run()

	var gotClient model.Client
	if err := db.Where("id = ?", client.Id).First(&gotClient).Error; err != nil {
		t.Fatalf("reload client failed")
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
		t.Fatalf("reload usage failed")
	}
	var audits int64
	if err := db.Model(&model.Changes{}).Where("actor = ? AND action = ?", "ResetTrafficJob", "reset").Count(&audits).Error; err != nil {
		t.Fatalf("count reset audits failed")
	}
	last, err := settings.GetGlobalResetLast()
	if err != nil {
		t.Fatalf("read armed boundary failed")
	}
	if gotClient.Enable || usage.Cycle != 0 || usage.BaseUp != 0 || usage.TotalUp != 100 || audits != 0 || service.LastUpdate != 0 || last != due {
		t.Errorf("setting write failure did not fully roll back reset: enable=%v cycle=%d base=%d audits=%d lastUpdate=%d armed=%d wantDue=%d",
			gotClient.Enable, usage.Cycle, usage.BaseUp, audits, service.LastUpdate, last, due)
	}
	if err := db.Exec(`DROP TRIGGER reset_all_settings_fail`).Error; err != nil {
		t.Fatalf("drop setting failure trigger failed")
	}

	job.Run()
	if err := db.Where("id = ?", client.Id).First(&gotClient).Error; err != nil {
		t.Fatalf("reload client after retry failed")
	}
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
		t.Fatalf("reload usage after retry failed")
	}
	nextArmed, _ := settings.GetGlobalResetLast()
	if !gotClient.Enable || usage.Cycle != 1 || usage.BaseUp != 100 || usage.TotalUp != 100 || nextArmed <= time.Now().Unix() {
		t.Errorf("retry after setting failure did not commit exactly once: enable=%v cycle=%d base=%d armed=%d", gotClient.Enable, usage.Cycle, usage.BaseUp, nextArmed)
	}
	firstLast := service.LastUpdate
	if err := db.Model(&model.Changes{}).Where("actor = ? AND action = ?", "ResetTrafficJob", "reset").Count(&audits).Error; err != nil || audits != 1 {
		t.Errorf("reset audit count after retry=%d want 1", audits)
	}
	// New traffic after the committed reset must survive later ticks until the
	// next schedule boundary rather than being cleared by a duplicate reset.
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("begin delta tx failed")
	}
	if err := database.ApplyClientUsageDelta(tx, client.Id, 30, 20, 1700000000); err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("apply new traffic failed")
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit new traffic failed")
	}
	job.Run()
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
		t.Fatalf("reload usage after new traffic failed")
	}
	if usage.TotalUp != 130 || usage.TotalDown != 20 || usage.BaseUp != 100 || usage.BaseDown != 0 || usage.Cycle != 1 {
		t.Errorf("new traffic was double-cleared: total=%d/%d base=%d/%d cycle=%d", usage.TotalUp, usage.TotalDown, usage.BaseUp, usage.BaseDown, usage.Cycle)
	}
	if service.LastUpdate != firstLast {
		t.Errorf("no-op tick changed LastUpdate")
	}
}

func TestResetTrafficJobCoreApplyRegistrationFailureRollsBackAndRecovers(t *testing.T) {
	resetTrafficJobTestDB(t)
	db := database.GetDB()
	settings := &service.SettingService{}
	payload, _ := json.Marshal(map[string]string{"globalReset": "* * * * *"})
	if err := settings.Save(db, payload); err != nil {
		t.Fatalf("save schedule failed")
	}
	due := time.Now().Unix() - 60
	if err := settings.SetGlobalResetLast(due); err != nil {
		t.Fatalf("arm due boundary failed")
	}
	inbound := &model.Inbound{
		Id: 1, Type: "trojan", Tag: "reset-core-fail-in", Enable: true,
		Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("seed inbound failed")
	}
	client := &model.Client{
		Name: "core-fail-client", Enable: true, Config: json.RawMessage(`{"trojan":{"password":"pw"}}`), Links: json.RawMessage(`[]`),
		Inbounds: json.RawMessage(`[1]`),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("seed client failed")
	}
	if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
		t.Fatalf("disable client failed")
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: 1, Position: 0}).Error; err != nil {
		t.Fatalf("seed client inbound failed")
	}
	if err := db.Create(&model.ClientUsage{
		ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 55, Cycle: 0,
	}).Error; err != nil {
		t.Fatalf("seed usage failed")
	}
	if err := db.Exec(`CREATE TRIGGER reset_core_apply_fail_insert BEFORE INSERT ON settings WHEN NEW.key = 'coreApplyState' BEGIN SELECT RAISE(ABORT, 'injected core apply registration failure'); END`).Error; err != nil {
		t.Fatalf("create core insert failure trigger failed")
	}
	if err := db.Exec(`CREATE TRIGGER reset_core_apply_fail_update BEFORE UPDATE ON settings WHEN OLD.key = 'coreApplyState' BEGIN SELECT RAISE(ABORT, 'injected core apply registration failure'); END`).Error; err != nil {
		t.Fatalf("create core update failure trigger failed")
	}
	dropTriggers := func() {
		_ = db.Exec(`DROP TRIGGER IF EXISTS reset_core_apply_fail_insert`).Error
		_ = db.Exec(`DROP TRIGGER IF EXISTS reset_core_apply_fail_update`).Error
	}
	defer dropTriggers()
	service.LastUpdate = 0
	job := NewResetTrafficJob()
	if err := job.run(); err == nil {
		t.Errorf("core apply registration failure was not reported")
	}
	var gotClient model.Client
	if err := db.Where("id = ?", client.Id).First(&gotClient).Error; err != nil {
		t.Fatalf("reload client failed")
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
		t.Fatalf("reload usage failed")
	}
	var audits int64
	if err := db.Model(&model.Changes{}).Where("actor = ? AND action = ?", "ResetTrafficJob", "reset").Count(&audits).Error; err != nil {
		t.Fatalf("count reset audits failed")
	}
	next, _ := settings.GetGlobalResetLast()
	if gotClient.Enable || usage.Cycle != 0 || usage.BaseUp != 0 || audits != 0 || service.LastUpdate != 0 || next != due {
		t.Errorf("core apply registration failure did not roll back reset atomically")
	}
	dropTriggers()
	job = NewResetTrafficJob()
	if err := job.run(); err != nil {
		t.Errorf("retry after core registration failure errored")
	}
	if err := db.Where("id = ?", client.Id).First(&gotClient).Error; err != nil {
		t.Fatalf("reload client after retry failed")
	}
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
		t.Fatalf("reload usage after retry failed")
	}
	next, _ = settings.GetGlobalResetLast()
	if !gotClient.Enable || usage.Cycle != 1 || usage.BaseUp != 100 || service.LastUpdate == 0 || next <= time.Now().Unix() {
		t.Errorf("retry reset did not commit exactly once")
	}
	var coreRow model.Setting
	if err := db.Where("key = ?", "coreApplyState").First(&coreRow).Error; err != nil {
		t.Errorf("core apply state row missing after committed reset")
	} else {
		var state struct {
			Pending []json.RawMessage `json:"pending"`
		}
		if json.Unmarshal([]byte(coreRow.Value), &state) != nil || len(state.Pending) != 1 {
			t.Errorf("committed reset did not persist one pending core apply version")
		}
	}
	secondLast := service.LastUpdate
	if err := NewResetTrafficJob().run(); err != nil {
		t.Errorf("next tick after committed reset errored")
	}
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
		t.Fatalf("reload usage after next tick failed")
	}
	if usage.Cycle != 1 || service.LastUpdate != secondLast {
		t.Errorf("restart/next tick repeated reset cycle=%d", usage.Cycle)
	}
	tx := db.Begin()
	if err := database.ApplyClientUsageDelta(tx, client.Id, 25, 5, 1700000000); err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("apply new traffic failed")
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit new traffic failed")
	}
	if err := NewResetTrafficJob().run(); err != nil {
		t.Errorf("later no-op tick failed")
	}
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
		t.Fatalf("reload usage after new traffic failed")
	}
	if usage.TotalUp != 125 || usage.TotalDown != 5 || usage.BaseUp != 100 || usage.BaseDown != 0 || usage.Cycle != 1 {
		t.Errorf("new traffic after committed reset was cleared: total=%d/%d base=%d/%d cycle=%d", usage.TotalUp, usage.TotalDown, usage.BaseUp, usage.BaseDown, usage.Cycle)
	}
}
