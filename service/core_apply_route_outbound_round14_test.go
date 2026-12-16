package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func initOutboundBackendDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevCore := corePtr
	corePtr = core.NewCore()
	t.Cleanup(func() { corePtr = prevCore })
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("settings: %v", err)
	}
	return db
}

func countRows(t *testing.T, db *gorm.DB, modelValue interface{}) int64 {
	t.Helper()
	var count int64
	if err := db.Model(modelValue).Count(&count).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return count
}

func rawCoreApplyState(t *testing.T, db *gorm.DB) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var row model.Setting
	err := db.WithContext(ctx).Where("key = ?", "coreApplyState").Limit(1).Find(&row).Error
	if err != nil {
		t.Fatalf("load coreApplyState: %v", err)
	}
	return row.Value
}

func TestDeleteClientsLegacyMissingTagInsertedWhileWaiting(t *testing.T) {
	outboundLockIsolate(t, testDeleteClientsLegacyMissingTagInsertedWhileWaitingBody)
}

func testDeleteClientsLegacyMissingTagInsertedWhileWaitingBody(t *testing.T) {
	env := outboundLockSetupPG(t)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	var binding model.ClientEgressBinding
	if err := env.db.Where("client_id = ?", env.clientA.Id).First(&binding).Error; err != nil {
		t.Fatalf("load clientA binding: %v", err)
	}
	oldOutboundID := binding.OutboundId
	oldRow := routeOutboundRow(t, env.db, "out-RG-001")
	if oldOutboundID != oldRow.Id {
		var other model.Outbound
		if err := env.db.Where("id = ?", oldOutboundID).First(&other).Error; err != nil {
			t.Fatalf("load bound outbound %d: %v", oldOutboundID, err)
		}
	}
	const lateTag = "out-legacy-late"
	legacyLockAddRouteRule(t, env, env.clientA.Name, lateTag)
	before := routeGuardSnapshotNow(t)
	if before.BindingCount == 0 {
		t.Fatal("fixture has no bindings")
	}
	var initialLateCount int64
	env.db.Model(&model.Outbound{}).Where("tag = ?", lateTag).Count(&initialLateCount)
	if initialLateCount != 0 {
		t.Fatalf("fixture late tag already exists: %d", initialLateCount)
	}

	idsJSON, _ := json.Marshal(env.clientA.Id)
	holder := beginOutboundRowLock(t, oldOutboundID)
	taskDone := make(chan struct{})
	cleanup := newOutboundLockCleanup("missing-tag delete", taskDone)
	defer cleanup.finish(t)
	cleanup.release(func() { holder.rollback() })
	delDone := make(chan error, 1)
	go func() {
		defer close(taskDone)
		_, delErr := env.cfg.Save("clients", "del", idsJSON, "", "admin", "panel.example")
		delDone <- delErr
	}()
	waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
	t.Logf("client delete waiting while late legacy tag %q is absent: holder=%d waiter=%d blockers=[%s] query=%q",
		lateTag, holder.pid, waiters[0].pid, waiters[0].blockers, waiters[0].query)
	assertOutboundRowLockQuery(t, waiters[0].query)

	lateOptions := json.RawMessage(fmt.Sprintf(`{"server":"127.0.0.1","server_port":%d,"username":"rg-user-c","password":"rg-pass-c"}`, env.exitCPort))
	lateRow := model.Outbound{Type: "socks", Tag: lateTag, Options: lateOptions}
	if err := env.db.Create(&lateRow).Error; err != nil {
		t.Fatalf("insert late legacy tag while deletion waits: %v", err)
	}
	if lateRow.Id == 0 {
		t.Fatal("late outbound insert missing id")
	}
	if err := holder.commit(); err != nil {
		t.Fatalf("commit holder: %v", err)
	}
	delErr := outboundLockWaitResult(t, delDone, "delete after missing tag insertion")
	if delErr != nil {
		t.Fatalf("delete failed after a previously missing legacy tag appeared: %v", delErr)
	}
	after := routeGuardSnapshotNow(t)
	if after.ClientCount != before.ClientCount-1 || after.BindingCount != before.BindingCount-1 {
		t.Fatalf("client/binding not deleted: before=%+v after=%+v", before, after)
	}
	if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 {
		t.Fatalf("delete apply progression unexpected: before=%+v after=%+v", before, after)
	}
	var oldCount int64
	env.db.Model(&model.Outbound{}).Where("id = ?", oldOutboundID).Count(&oldCount)
	if oldCount != 0 {
		t.Fatalf("known bound outbound %d was not cleaned up", oldOutboundID)
	}
	gotLate := routeOutboundRow(t, env.db, lateTag)
	if gotLate.Id != lateRow.Id || string(gotLate.Options) != string(lateOptions) {
		t.Fatalf("late-created outbound was modified or deleted: got=%+v wantID=%d", gotLate, lateRow.Id)
	}
	var bindingCount int64
	env.db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", env.clientA.Id).Count(&bindingCount)
	if bindingCount != 0 {
		t.Fatalf("deleted client still has binding=%d", bindingCount)
	}
	var setting model.Setting
	if err := env.db.Where("key = ?", "config").First(&setting).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(setting.Value, lateTag) {
		t.Fatalf("removed legacy route rule still references %q: %s", lateTag, setting.Value)
	}
}

func pauseSettingUpdateCallback(t *testing.T, db *gorm.DB) (entered <-chan struct{}, release func()) {
	t.Helper()
	enteredCh := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(releaseCh) }) }
	name := fmt.Sprintf("round14_pause_setting_update_%d", time.Now().UnixNano())
	if err := db.Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Schema == nil || tx.Statement.Schema.Name != "Setting" {
			return
		}
		select {
		case enteredCh <- struct{}{}:
		default:
		}
		<-releaseCh
	}); err != nil {
		t.Fatalf("register setting update pause callback: %v", err)
	}
	t.Cleanup(func() {
		release()
		_ = db.Callback().Update().Remove(name)
	})
	return enteredCh, release
}

func TestDeleteClientsConfigChangeDuringRouteUpdateRolledBack(t *testing.T) {
	outboundLockIsolate(t, testDeleteClientsConfigChangeDuringRouteUpdateRolledBackBody)
}

func testDeleteClientsConfigChangeDuringRouteUpdateRolledBackBody(t *testing.T) {
	env := outboundLockSetupPG(t)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	const legacyTag = "out-legacy-config"
	legacyID := routeOutboundCreateManual(t, env, legacyTag, env.exitCPort, "rg-user-c", "rg-pass-c", true)
	legacyLockAddRouteRule(t, env, env.clientA.Name, legacyTag)
	before := routeGuardSnapshotNow(t)
	beforeState := rawCoreApplyState(t, env.db)
	var beforeConfig model.Setting
	if err := env.db.Where("key = ?", "config").First(&beforeConfig).Error; err != nil {
		t.Fatal(err)
	}

	entered, release := pauseSettingUpdateCallback(t, env.db)
	idsJSON, _ := json.Marshal(env.clientA.Id)
	taskDone := make(chan struct{})
	cleanup := newOutboundLockCleanup("config-change delete", taskDone)
	defer cleanup.finish(t)
	cleanup.release(release)
	delDone := make(chan error, 1)
	go func() {
		defer close(taskDone)
		_, delErr := env.cfg.Save("clients", "del", idsJSON, "", "admin", "panel.example")
		delDone <- delErr
	}()
	select {
	case <-entered:
	case err := <-delDone:
		t.Fatalf("delete returned before config update without waiting: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for delete to reach stored config update")
	}

	// Independent raw connection changes the config while delete is paused
	// immediately before its UPDATE; no GORM update callback is involved.
	sqlDB, err := env.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	var current string
	if err := sqlDB.QueryRow("SELECT value FROM settings WHERE key = $1", "config").Scan(&current); err != nil {
		t.Fatalf("load current config raw: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(current), &cfg); err != nil {
		t.Fatalf("decode current config: %v", err)
	}
	route, _ := cfg["route"].(map[string]any)
	if route == nil {
		route = map[string]any{}
	}
	rules, _ := route["rules"].([]any)
	rules = append(rules, map[string]any{
		"domain_suffix": []string{"concurrent-config.example"},
		"action":        "route",
		"outbound":      "direct",
	})
	route["rules"] = rules
	cfg["route"] = route
	concurrentBytes, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	concurrentValue := string(concurrentBytes)
	if concurrentValue == beforeConfig.Value {
		t.Fatal("fixture concurrent config equals original")
	}
	res, err := sqlDB.Exec("UPDATE settings SET value = $1 WHERE key = $2", concurrentValue, "config")
	if err != nil {
		t.Fatalf("concurrent config update: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("concurrent config update rows=%d", n)
	}
	release()

	delErr := outboundLockWaitResult(t, delDone, "delete after concurrent config update")
	if delErr == nil || !strings.Contains(delErr.Error(), "stored route config changed during client deletion") {
		t.Fatalf("delete after concurrent config change err=%v, want conditional update rollback", delErr)
	}
	after := routeGuardSnapshotNow(t)
	if after.ClientCount != before.ClientCount || after.BindingCount != before.BindingCount || after.AuditCount != before.AuditCount || after.ApplyVersion != before.ApplyVersion || after.ApplyPending != before.ApplyPending {
		t.Fatalf("config-change rollback left state residue: before=%+v after=%+v", before, after)
	}
	if got := rawCoreApplyState(t, env.db); got != beforeState {
		t.Fatalf("coreApplyState changed after rollback: before=%q after=%q", beforeState, got)
	}
	var gotConfig model.Setting
	if err := env.db.Where("key = ?", "config").First(&gotConfig).Error; err != nil {
		t.Fatal(err)
	}
	if gotConfig.Value != concurrentValue {
		t.Fatalf("concurrent config was overwritten:\nwant=%s\ngot=%s", concurrentValue, gotConfig.Value)
	}
	if routeOutboundRow(t, env.db, legacyTag).Id != legacyID {
		t.Fatal("legacy outbound was deleted despite config rollback")
	}
	var clientCount int64
	env.db.Model(&model.Client{}).Where("id = ?", env.clientA.Id).Count(&clientCount)
	if clientCount != 1 {
		t.Fatal("client was deleted despite config rollback")
	}
	var binding model.ClientEgressBinding
	if err := env.db.Where("client_id = ?", env.clientA.Id).First(&binding).Error; err != nil {
		t.Fatalf("client binding lost despite rollback: %v", err)
	}
}

func TestDeleteClientsUnifiedLegacyCleanupBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := initOutboundBackendDB(t)
		configValue := `{
  "outbounds": [],
  "route": {
    "final": "legacy-final",
    "rules": [
      {"auth_user": ["alice"], "action": "route", "outbound": "legacy-provisioned"},
      {"auth_user": ["alice"], "action": "route", "outbound": "bound-primary"},
      {"auth_user": ["alice"], "action": "route", "outbound": "legacy-shared"},
      {"auth_user": ["alice"], "action": "route", "outbound": "legacy-nested"},
      {"auth_user": ["alice"], "action": "route", "outbound": "legacy-final"},
      {"auth_user": ["alice"], "action": "route", "outbound": "direct"},
      {"auth_user": ["alice"], "action": "route", "outbound": "block"},
      {"type": "logical", "mode": "or", "rules": [
        {"domain_suffix": ["nested.example"], "action": "route", "outbound": "legacy-nested"}
      ]}
    ]
  }
}`
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Setting{Key: "config", Value: configValue}).Error; err != nil {
			t.Fatal(err)
		}
		tags := []struct {
			tag, typ string
		}{
			{"legacy-provisioned", "socks"},
			{"bound-primary", "socks"},
			{"legacy-shared", "socks"},
			{"legacy-nested", "socks"},
			{"legacy-final", "socks"},
			{"direct", "direct"},
			{"block", "block"},
		}
		outbounds := map[string]model.Outbound{}
		for _, item := range tags {
			var row model.Outbound
			if err := db.Where("tag = ?", item.tag).First(&row).Error; err == nil {
				outbounds[item.tag] = row
				continue
			}
			row = model.Outbound{Type: item.typ, Tag: item.tag, Options: json.RawMessage(`{"server":"127.0.0.1","server_port":80}`)}
			if err := db.Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			outbounds[item.tag] = row
		}
		alice := createClient(t, db, &model.Client{Name: "alice", Enable: true, Volume: 100})
		bob := createClient(t, db, &model.Client{Name: "bob", Enable: true, Volume: 100})
		if err := db.Create(&model.ClientEgressBinding{ClientId: alice.Id, OutboundId: outbounds["bound-primary"].Id, CreatedAt: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: bob.Id, OutboundId: outbounds["legacy-shared"].Id, CreatedAt: 1}).Error; err != nil {
			t.Fatal(err)
		}
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, changed, err := (&ClientService{}).DeleteClients(tx, []uint{alice.Id})
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if !changed {
			tx.Rollback()
			t.Fatal("changed=false for bound+legacy route deletion")
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if count := countRows(t, db, &model.Client{}); count != 1 {
			t.Fatalf("clients remaining=%d want bob only", count)
		}
		var bobCount int64
		db.Model(&model.Client{}).Where("id = ?", bob.Id).Count(&bobCount)
		if bobCount != 1 {
			t.Fatal("bob was deleted")
		}
		if count := countRows(t, db, &model.ClientEgressBinding{}); count != 1 {
			t.Fatalf("bindings remaining=%d want bob's", count)
		}
		for _, tag := range []string{"legacy-provisioned", "bound-primary"} {
			var c int64
			db.Model(&model.Outbound{}).Where("tag = ?", tag).Count(&c)
			if c != 0 {
				t.Fatalf("%s should be deleted", tag)
			}
		}
		for _, tag := range []string{"legacy-shared", "legacy-nested", "legacy-final", "direct", "block"} {
			var c int64
			if err := db.Model(&model.Outbound{}).Where("tag = ?", tag).Count(&c).Error; err != nil {
				t.Fatal(err)
			}
			if c != 1 {
				t.Fatalf("%s should be preserved, count=%d", tag, c)
			}
		}
		var setting model.Setting
		if err := db.Where("key = ?", "config").First(&setting).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(setting.Value, `"auth_user"`) {
			t.Fatalf("simple alice rules remained in config: %s", setting.Value)
		}
		if !strings.Contains(setting.Value, `"logical"`) || !strings.Contains(setting.Value, `"legacy-nested"`) || !strings.Contains(setting.Value, `"legacy-final"`) {
			t.Fatalf("nested rule or route.final lost from config: %s", setting.Value)
		}
	})
}

func callReplaceServersNoPanic(t *testing.T, items []ReplaceOutboundItem) (res *ReplaceOutboundsResult, err error, panicked interface{}) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			panicked = r
		}
	}()
	res, err = (&OutboundService{}).ReplaceServers(items)
	return res, err, nil
}

func TestReplaceServersRejectsNullAndCorruptStoredOptionsBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := initOutboundBackendDB(t)
		previousCore := corePtr
		corePtr = nil
		t.Cleanup(func() { corePtr = previousCore })

		valid := model.Outbound{
			Type:    "socks",
			Tag:     "replace-valid-target",
			Options: json.RawMessage(`{"server":"192.0.2.10","server_port":1080,"username":"old-user","password":"old-pass"}`),
		}
		if err := db.Create(&valid).Error; err != nil {
			t.Fatal(err)
		}
		corruptCases := []struct {
			name string
			raw  string
		}{
			{"null", "null"},
			{"array", "[]"},
			{"string", `"not-object"`},
			{"malformed", `{"server":`},
			{"number", "123"},
		}
		for _, tc := range corruptCases {
			t.Run(tc.name, func(t *testing.T) {
				corrupt := model.Outbound{
					Type:    "socks",
					Tag:     "replace-corrupt-" + tc.name,
					Options: json.RawMessage(tc.raw),
				}
				if err := db.Create(&corrupt).Error; err != nil {
					t.Fatalf("create corrupt outbound: %v", err)
				}
				auditBefore := countRows(t, db, &model.Changes{})
				stateBefore := rawCoreApplyState(t, db)
				var validBefore model.Outbound
				if err := db.Where("id = ?", valid.Id).First(&validBefore).Error; err != nil {
					t.Fatal(err)
				}
				res, err, panicked := callReplaceServersNoPanic(t, []ReplaceOutboundItem{
					{Tag: valid.Tag, Server: "192.0.2.99", ServerPort: 9999, Username: "new-user", Password: "new-pass"},
					{Tag: corrupt.Tag, Server: "192.0.2.88", ServerPort: 8888, Username: "new-user", Password: "new-pass"},
				})
				if panicked != nil {
					t.Fatalf("ReplaceServers panicked on corrupt options %q: %v", tc.raw, panicked)
				}
				if err == nil || res != nil {
					t.Fatalf("ReplaceServers on corrupt options %q: res=%+v err=%v, want safe rejection", tc.raw, res, err)
				}
				if !strings.Contains(err.Error(), "invalid options") {
					t.Fatalf("corrupt options err=%v, want invalid options summary", err)
				}
				var validAfter, corruptAfter model.Outbound
				if err := db.Where("id = ?", valid.Id).First(&validAfter).Error; err != nil {
					t.Fatal(err)
				}
				if string(validAfter.Options) != string(validBefore.Options) {
					t.Fatalf("valid target changed in failed batch: before=%s after=%s", validBefore.Options, validAfter.Options)
				}
				if err := db.Where("id = ?", corrupt.Id).First(&corruptAfter).Error; err != nil {
					t.Fatal(err)
				}
				if string(corruptAfter.Options) != tc.raw {
					t.Fatalf("corrupt target options modified: got=%s want=%s", corruptAfter.Options, tc.raw)
				}
				if got := countRows(t, db, &model.Changes{}); got != auditBefore {
					t.Fatalf("audit rows changed on failed batch: before=%d after=%d", auditBefore, got)
				}
				if got := rawCoreApplyState(t, db); got != stateBefore {
					t.Fatalf("coreApplyState changed on failed batch: before=%q after=%q", stateBefore, got)
				}
			})
		}

		precise := model.Outbound{
			Type:    "socks",
			Tag:     "replace-precise",
			Options: json.RawMessage(`{"server":"192.0.2.20","server_port":1080,"username":"","password":"","version":"5","udp_over_tcp":true,"detour":"direct"}`),
		}
		if err := db.Create(&precise).Error; err != nil {
			t.Fatal(err)
		}
		res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
			Tag: precise.Tag, Server: "192.0.2.21", ServerPort: 2080, Username: "", Password: "",
		}})
		if err != nil {
			t.Fatalf("valid ReplaceServers with empty auth failed: %v", err)
		}
		if res == nil || res.Saved != 1 {
			t.Fatalf("valid ReplaceServers result=%+v", res)
		}
		var stored model.Outbound
		if err := db.Where("tag = ?", precise.Tag).First(&stored).Error; err != nil {
			t.Fatal(err)
		}
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(stored.Options, &opts); err != nil {
			t.Fatalf("decode stored precise options: %v (%s)", err, stored.Options)
		}
		if _, ok := opts["username"]; ok {
			t.Fatalf("empty username should retain old no-auth semantics (deleted): %s", stored.Options)
		}
		if _, ok := opts["password"]; ok {
			t.Fatalf("empty password should retain old no-auth semantics (deleted): %s", stored.Options)
		}
		var server string
		_ = json.Unmarshal(opts["server"], &server)
		if server != "192.0.2.21" {
			t.Fatalf("server=%q", server)
		}
		var port uint16
		_ = json.Unmarshal(opts["server_port"], &port)
		if port != 2080 {
			t.Fatalf("port=%d", port)
		}
		var version string
		_ = json.Unmarshal(opts["version"], &version)
		if version != "5" || string(opts["udp_over_tcp"]) != "true" || string(opts["detour"]) != `"direct"` {
			t.Fatalf("legal metadata lost or altered: version=%q udp_over_tcp=%s detour=%s", version, opts["udp_over_tcp"], opts["detour"])
		}
	})
}

func createLegacyTagDeleteFixture(t *testing.T, db *gorm.DB, outboundTags ...string) (uint, map[string]model.Outbound) {
	t.Helper()
	configValue := `{
  "outbounds": [],
  "route": {
    "final": "direct",
    "rules": [
      {"auth_user": ["alice"], "action": "route", "outbound": " exit-A "}
    ]
  }
}`
	if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "config", Value: configValue}).Error; err != nil {
		t.Fatal(err)
	}
	rows := map[string]model.Outbound{}
	for _, tag := range outboundTags {
		row := model.Outbound{
			Type:    "socks",
			Tag:     tag,
			Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1080}`),
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("create outbound %q: %v", tag, err)
		}
		rows[tag] = row
	}
	alice := createClient(t, db, &model.Client{Name: "alice", Enable: true, Volume: 100})
	return alice.Id, rows
}

func TestDeleteClientsLegacyExactWhitespaceTagMissingPaddedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := initOutboundBackendDB(t)
		aliceID, rows := createLegacyTagDeleteFixture(t, db, "exit-A")
		unpaddedBefore := rows["exit-A"]
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, changed, err := (&ClientService{}).DeleteClients(tx, []uint{aliceID})
		if err != nil {
			tx.Rollback()
			t.Fatalf("DeleteClients: %v", err)
		}
		if !changed {
			tx.Rollback()
			t.Fatal("changed=false for removed legacy route rule")
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var unpadded model.Outbound
		if err := db.Where("tag = ?", "exit-A").First(&unpadded).Error; err != nil {
			t.Fatalf("unpadded row was deleted via trimmed legacy tag: %v", err)
		}
		if unpadded.Id != unpaddedBefore.Id || string(unpadded.Options) != string(unpaddedBefore.Options) {
			t.Fatalf("unpadded row changed: got=%+v want=%+v", unpadded, unpaddedBefore)
		}
		var setting model.Setting
		if err := db.Where("key = ?", "config").First(&setting).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(setting.Value, `"auth_user"`) {
			t.Fatalf("legacy rule was not removed: %s", setting.Value)
		}
		var clientCount int64
		db.Model(&model.Client{}).Where("id = ?", aliceID).Count(&clientCount)
		if clientCount != 0 {
			t.Fatal("client was not deleted")
		}
	})
}

func TestDeleteClientsLegacyExactWhitespaceTagDeletesOnlyExactBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := initOutboundBackendDB(t)
		aliceID, rows := createLegacyTagDeleteFixture(t, db, " exit-A ", "exit-A")
		padded := rows[" exit-A "]
		unpadded := rows["exit-A"]
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, _, err := (&ClientService{}).DeleteClients(tx, []uint{aliceID})
		if err != nil {
			tx.Rollback()
			t.Fatalf("DeleteClients: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var paddedCount int64
		db.Model(&model.Outbound{}).Where("id = ?", padded.Id).Count(&paddedCount)
		if paddedCount != 0 {
			t.Fatal("exact padded tag row was not deleted")
		}
		var kept model.Outbound
		if err := db.Where("id = ?", unpadded.Id).First(&kept).Error; err != nil {
			t.Fatalf("unpadded row was deleted by padded legacy tag: %v", err)
		}
		if kept.Tag != "exit-A" {
			t.Fatalf("unpadded row tag changed: %q", kept.Tag)
		}
	})
}

func TestDeleteClientsMalformedStoredConfigReferenceRolledBack(t *testing.T) {
	outboundLockIsolate(t, testDeleteClientsMalformedStoredConfigReferenceRolledBack)
}

func testDeleteClientsMalformedStoredConfigReferenceRolledBack(t *testing.T) {
	env := outboundLockSetupPG(t)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	var binding model.ClientEgressBinding
	if err := env.db.Where("client_id = ?", env.clientA.Id).First(&binding).Error; err != nil {
		t.Fatalf("load clientA binding: %v", err)
	}
	boundOutboundID := binding.OutboundId
	boundTag := routeOutboundTagByID(t, env.db, boundOutboundID)
	before := routeGuardSnapshotNow(t)
	beforeState := rawCoreApplyState(t, env.db)
	beforeConfig := loadStoredConfigValue(t, env.db)

	holder := beginOutboundRowLock(t, boundOutboundID)
	taskDone := make(chan struct{})
	cleanup := newOutboundLockCleanup("malformed stored config reference", taskDone)
	defer cleanup.finish(t)
	cleanup.release(func() { holder.rollback() })
	delDone := make(chan error, 1)
	go func() {
		defer close(taskDone)
		tx := env.db.Begin()
		if tx.Error != nil {
			delDone <- tx.Error
			return
		}
		_, _, delErr := (&ClientService{}).DeleteClients(tx, []uint{env.clientA.Id})
		if delErr != nil {
			_ = tx.Rollback().Error
			delDone <- delErr
			return
		}
		delDone <- tx.Commit().Error
	}()
	waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, outboundLockObserveTimeout)
	assertOutboundRowLockQuery(t, waiters[0].query)
	sqlDB, err := env.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	malformed := `{"route":`
	res, err := sqlDB.Exec("UPDATE settings SET value = $1 WHERE key = $2", malformed, "config")
	if err != nil {
		t.Fatalf("concurrent malformed config update: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("malformed config update rows=%d", n)
	}
	if err := holder.commit(); err != nil {
		t.Fatalf("commit holder: %v", err)
	}
	delErr := outboundLockWaitResult(t, delDone, "delete after malformed config")
	if delErr == nil || !strings.Contains(delErr.Error(), "cannot read stored route config") {
		t.Fatalf("delete with malformed stored config err=%v, want reference-read rollback", delErr)
	}
	after := routeGuardSnapshotNow(t)
	if after.ClientCount != before.ClientCount || after.BindingCount != before.BindingCount || after.OutboundDigests[boundTag] != before.OutboundDigests[boundTag] || after.AuditCount != before.AuditCount || after.ApplyVersion != before.ApplyVersion || after.ApplyPending != before.ApplyPending {
		t.Fatalf("malformed-config rollback left residue: before=%+v after=%+v", before, after)
	}
	if got := rawCoreApplyState(t, env.db); got != beforeState {
		t.Fatalf("coreApplyState changed after rollback: before=%q after=%q", beforeState, got)
	}
	if got := loadStoredConfigValue(t, env.db); got != malformed {
		t.Fatalf("malformed config overwritten: got=%q want=%q (original=%q)", got, malformed, beforeConfig)
	}
	var outCount, clientCount, bindingCount int64
	env.db.Model(&model.Outbound{}).Where("id = ?", boundOutboundID).Count(&outCount)
	env.db.Model(&model.Client{}).Where("id = ?", env.clientA.Id).Count(&clientCount)
	env.db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", env.clientA.Id).Count(&bindingCount)
	if outCount != 1 || clientCount != 1 || bindingCount != 1 {
		t.Fatalf("rollback state wrong out=%d client=%d binding=%d", outCount, clientCount, bindingCount)
	}
}

func loadStoredConfigValue(t *testing.T, db *gorm.DB) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var setting model.Setting
	if err := db.WithContext(ctx).Where("key = ?", "config").First(&setting).Error; err != nil {
		t.Fatal(err)
	}
	return setting.Value
}

func routeOutboundTagByID(t *testing.T, db *gorm.DB, id uint) string {
	t.Helper()
	var row model.Outbound
	if err := db.Where("id = ?", id).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Tag
}
