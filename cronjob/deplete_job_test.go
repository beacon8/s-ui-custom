package cronjob

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestDepleteJobRunSchedulesCoreApplyOnceAndNoRepeat(t *testing.T) {
	resetTrafficJobTestDB(t)
	db := database.GetDB()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	inbound := &model.Inbound{
		Id: 1, Type: "trojan", Tag: "deplete-sched-in", Enable: true,
		Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("seed deplete inbound failed")
	}
	now := time.Now().Unix()
	seed := func(name string, expired bool, over bool) model.Client {
		t.Helper()
		client := model.Client{
			Name: name, Enable: true,
			Config: json.RawMessage(`{"trojan":{"password":"pw"}}`),
			Links:  json.RawMessage(`[]`), Inbounds: json.RawMessage(`[1]`),
		}
		if expired {
			client.Expiry = now - 60
		}
		if over {
			client.Volume = 100
		}
		if err := db.Create(&client).Error; err != nil {
			t.Fatalf("seed deplete client %s failed", name)
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: 1, Position: 0}).Error; err != nil {
			t.Fatalf("seed deplete relation %s failed", name)
		}
		usage := &model.ClientUsage{ClientId: client.Id, TotalUp: 0, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 55, Cycle: 0}
		if over {
			usage.TotalUp = 101
		}
		if err := db.Create(usage).Error; err != nil {
			t.Fatalf("seed deplete usage %s failed", name)
		}
		return client
	}
	expired := seed("deplete-job-expired", true, false)
	over := seed("deplete-job-over", false, true)
	equal := seed("deplete-job-equal", false, false)
	if err := db.Model(&model.Client{}).Where("id = ?", equal.Id).Update("volume", 100).Error; err != nil {
		t.Fatalf("set equal volume failed")
	}
	if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", equal.Id).Update("total_up", 100).Error; err != nil {
		t.Fatalf("set equal usage failed")
	}
	zero := seed("deplete-job-zero", false, false)

	service.LastUpdate = 0
	NewDepleteJob().Run()

	for _, tc := range []struct {
		client  model.Client
		enabled bool
	}{
		{expired, false}, {over, false}, {equal, true}, {zero, true},
	} {
		var got model.Client
		if err := db.Where("id = ?", tc.client.Id).First(&got).Error; err != nil {
			t.Fatalf("reload client %s failed", tc.client.Name)
		}
		if got.Enable != tc.enabled {
			t.Fatalf("client %s enable=%v, want %v", tc.client.Name, got.Enable, tc.enabled)
		}
	}
	var audits []model.Changes
	if err := db.Where("key = ? AND action = ?", "clients", "disable").Order("id ASC").Find(&audits).Error; err != nil || len(audits) != 2 {
		t.Fatalf("deplete job disable audits=%d err=%v", len(audits), err)
	}
	if audits[0].Actor != "DepleteJob" || audits[1].Actor != "DepleteJob" || service.LastUpdate == 0 || service.LastUpdate != audits[0].DateTime {
		t.Fatalf("deplete job publish/audit mismatch last=%d audits=%+v", service.LastUpdate, audits)
	}
	var coreRow model.Setting
	if err := db.Where("key = ?", "coreApplyState").First(&coreRow).Error; err != nil {
		t.Fatalf("deplete job did not persist core apply state: %v", err)
	}
	var state struct {
		Version uint64            `json:"version"`
		Pending []json.RawMessage `json:"pending"`
	}
	if err := json.Unmarshal([]byte(coreRow.Value), &state); err != nil || state.Version != 1 || len(state.Pending) != 1 {
		t.Fatalf("deplete job core state version=%d pending=%d err=%v", state.Version, len(state.Pending), err)
	}
	firstLast := service.LastUpdate
	NewDepleteJob().Run()
	var auditsAfter int64
	if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "disable").Count(&auditsAfter).Error; err != nil || auditsAfter != 2 {
		t.Fatalf("second deplete job tick duplicated audit count=%d err=%v", auditsAfter, err)
	}
	if service.LastUpdate != firstLast {
		t.Fatalf("second deplete job tick changed LastUpdate")
	}
	var coreRow2 model.Setting
	if err := db.Where("key = ?", "coreApplyState").First(&coreRow2).Error; err != nil {
		t.Fatalf("reload core apply state after second tick failed")
	}
	state.Pending = nil
	if err := json.Unmarshal([]byte(coreRow2.Value), &state); err != nil || state.Version != 1 || len(state.Pending) != 1 {
		t.Fatalf("second deplete job tick re-registered core apply version=%d pending=%d err=%v", state.Version, len(state.Pending), err)
	}
}

func TestDepleteJobNoChangesDoesNotRegisterCoreApply(t *testing.T) {
	resetTrafficJobTestDB(t)
	db := database.GetDB()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	service.LastUpdate = 0
	NewDepleteJob().Run()
	var coreRows, audits int64
	if err := db.Model(&model.Setting{}).Where("key = ?", "coreApplyState").Count(&coreRows).Error; err != nil || coreRows != 0 {
		t.Fatalf("no-op deplete job created core apply state rows=%d err=%v", coreRows, err)
	}
	if err := db.Model(&model.Changes{}).Count(&audits).Error; err != nil || audits != 0 || service.LastUpdate != 0 {
		t.Fatalf("no-op deplete job wrote changes audits=%d last=%d err=%v", audits, service.LastUpdate, err)
	}
}

func TestDepleteJobCoreApplyRegistrationFailureRollsBack(t *testing.T) {
	resetTrafficJobTestDB(t)
	db := database.GetDB()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	inbound := &model.Inbound{
		Id: 1, Type: "trojan", Tag: "deplete-rollback-in", Enable: true,
		Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("seed rollback inbound failed")
	}
	client := model.Client{
		Name: "deplete-job-rollback", Enable: true, Expiry: time.Now().Unix() - 60,
		Config: json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Links:  json.RawMessage(`[]`), Inbounds: json.RawMessage(`[1]`),
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatalf("seed rollback client failed")
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: 1, Position: 0}).Error; err != nil {
		t.Fatalf("seed rollback relation failed")
	}
	if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 0, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 55}).Error; err != nil {
		t.Fatalf("seed rollback usage failed")
	}
	if err := db.Exec(`CREATE TRIGGER deplete_core_apply_fail_insert BEFORE INSERT ON settings WHEN NEW.key = 'coreApplyState' BEGIN SELECT RAISE(ABORT, 'injected core apply registration failure'); END`).Error; err != nil {
		t.Fatalf("create core insert failure trigger failed")
	}
	if err := db.Exec(`CREATE TRIGGER deplete_core_apply_fail_update BEFORE UPDATE ON settings WHEN OLD.key = 'coreApplyState' BEGIN SELECT RAISE(ABORT, 'injected core apply registration failure'); END`).Error; err != nil {
		t.Fatalf("create core update failure trigger failed")
	}
	dropTriggers := func() {
		_ = db.Exec(`DROP TRIGGER IF EXISTS deplete_core_apply_fail_insert`).Error
		_ = db.Exec(`DROP TRIGGER IF EXISTS deplete_core_apply_fail_update`).Error
	}
	defer dropTriggers()
	service.LastUpdate = 0
	NewDepleteJob().Run()
	var got model.Client
	if err := db.Where("id = ?", client.Id).First(&got).Error; err != nil || !got.Enable {
		t.Fatalf("registration failure did not roll back client enable=%v err=%v", got.Enable, err)
	}
	var audits, coreRows int64
	if err := db.Model(&model.Changes{}).Count(&audits).Error; err != nil || audits != 0 || service.LastUpdate != 0 {
		t.Fatalf("registration failure left audits=%d LastUpdate=%d err=%v", audits, service.LastUpdate, err)
	}
	if err := db.Model(&model.Setting{}).Where("key = ?", "coreApplyState").Count(&coreRows).Error; err != nil || coreRows != 0 {
		t.Fatalf("registration failure left core state rows=%d err=%v", coreRows, err)
	}
	dropTriggers()
	NewDepleteJob().Run()
	if err := db.Where("id = ?", client.Id).First(&got).Error; err != nil || got.Enable {
		t.Fatalf("retry after rollback did not disable client enable=%v err=%v", got.Enable, err)
	}
	if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "disable").Count(&audits).Error; err != nil || audits != 1 || service.LastUpdate == 0 {
		t.Fatalf("retry after rollback audits=%d LastUpdate=%d err=%v", audits, service.LastUpdate, err)
	}
	var coreRow model.Setting
	if err := db.Where("key = ?", "coreApplyState").First(&coreRow).Error; err != nil {
		t.Fatalf("retry did not persist core state: %v", err)
	}
	var state struct {
		Version uint64            `json:"version"`
		Pending []json.RawMessage `json:"pending"`
	}
	if err := json.Unmarshal([]byte(coreRow.Value), &state); err != nil || state.Version != 1 || len(state.Pending) != 1 {
		t.Fatalf("retry core state version=%d pending=%d err=%v", state.Version, len(state.Pending), err)
	}
	firstLast := service.LastUpdate
	NewDepleteJob().Run()
	if service.LastUpdate != firstLast {
		t.Fatalf("post-retry tick changed LastUpdate")
	}
	if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "disable").Count(&audits).Error; err != nil || audits != 1 {
		t.Fatalf("post-retry tick duplicated audit=%d err=%v", audits, err)
	}
}
