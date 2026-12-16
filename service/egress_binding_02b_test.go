package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func setupBindingTest(t *testing.T) (*model.Inbound, *gorm.DB) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("settings: %v", err)
	}
	prevApplyImportCore := applyImportCore
	applyImportCore = nil
	t.Cleanup(func() { applyImportCore = prevApplyImportCore })
	port := iv2FreePort(t)
	inbound := &model.Inbound{Type: "mixed", Tag: "mixed-in", Enable: true, Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, port)), Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`)}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("inbound: %v", err)
	}
	return inbound, database.GetDB()
}

// ownBindingTestCore installs a test-owned core for one subtest. Cleanup runs
// after setupBindingTest's cleanups were registered, so it stops only this
// instance (checking the error), restores the original global corePtr, then
// lets the import hook restore and DB close run in that order.
func ownBindingTestCore(t *testing.T) *core.Core {
	t.Helper()
	prevCore := corePtr
	owned := core.NewCore()
	corePtr = owned
	t.Cleanup(func() {
		if err := owned.Stop(); err != nil {
			t.Errorf("stop owned binding test core: %v", err)
		}
		corePtr = prevCore
	})
	return owned
}

func TestImportBindingsDryRunReplayAndApplyFailure(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		req := importTestRequest(inbound.Id, "192.0.2.10:1080:user1:pw1", "192.0.2.11:1080:user2:pw2")
		// Dry run writes no binding/client/outbound/config.
		dry := *req
		dry.DryRun = true
		if res, ierr := (&ImportService{}).Import(&dry, "admin", "dry-key", "panel.example"); ierr != nil || !res.Valid {
			t.Fatalf("dry run: %+v %+v", res, ierr)
		}
		var count int64
		db.Model(&model.ClientEgressBinding{}).Count(&count)
		if count != 0 {
			t.Fatalf("dry run wrote %d bindings", count)
		}
		res, ierr := (&ImportService{}).Import(req, "admin", "idem-1", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		var bindings []model.ClientEgressBinding
		if err := db.Order("client_id").Find(&bindings).Error; err != nil {
			t.Fatal(err)
		}
		if len(bindings) != 2 {
			t.Fatalf("bindings = %d, want 2", len(bindings))
		}
		for i, item := range res.Items {
			if bindings[i].ClientId != item.ClientID {
				t.Errorf("binding %d client = %d, want %d", i, bindings[i].ClientId, item.ClientID)
			}
			var ob model.Outbound
			if err := db.First(&ob, bindings[i].OutboundId).Error; err != nil || ob.Tag != item.OutboundTag {
				t.Errorf("binding %d outbound = %+v %v", i, ob, err)
			}
		}
		// Stored config stays manual-only; effective config gets one rule per binding.
		stored := model.Setting{}
		db.Where("key = ?", "config").First(&stored)
		if strings.Contains(stored.Value, "auth_user") && strings.Contains(stored.Value, "US-001") {
			t.Fatalf("import stored managed rule: %s", stored.Value)
		}
		effectiveRouteCount := func() int {
			raw, err := (&ConfigService{}).GetConfig("")
			if err != nil {
				t.Fatal(err)
			}
			var sb struct {
				Route struct {
					Rules []json.RawMessage `json:"rules"`
				} `json:"route"`
			}
			_ = json.Unmarshal(*raw, &sb)
			return len(sb.Route.Rules)
		}
		baseCount := effectiveRouteCount()
		if baseCount != 4 {
			t.Fatalf("effective rules = %d, want leading 2 + managed 2", baseCount)
		}
		if again := effectiveRouteCount(); again != baseCount {
			t.Fatalf("config build duplicated rules: %d -> %d", baseCount, again)
		}

		// Replay is idempotent and never creates second bindings.
		replayed, ierr := (&ImportService{}).Import(req, "admin", "idem-1", "panel.example")
		if ierr != nil || !replayed.Replayed {
			t.Fatalf("replay: %+v %+v", replayed, ierr)
		}
		db.Model(&model.ClientEgressBinding{}).Count(&count)
		if count != 2 {
			t.Fatalf("bindings after replay = %d", count)
		}
		var clientsCount, outboundsCount int64
		db.Model(&model.Client{}).Count(&clientsCount)
		db.Model(&model.Outbound{}).Count(&outboundsCount)
		if clientsCount != 2 || outboundsCount != 3 { // 2 imported + default direct
			t.Fatalf("clients/outbounds after replay = %d/%d", clientsCount, outboundsCount)
		}

		// A core apply failure leaves exactly one committed batch/binding set;
		// reapply does not create rows again.
		applyImportCore = func() error { return errors.New("core down") }
		req2 := importTestRequest(inbound.Id, "192.0.2.12:1080:user3:pw3")
		req2.Prefix = "EU"
		req2.StartID = intPtr(1)
		_, ierr = (&ImportService{}).Import(req2, "admin", "idem-2", "panel.example")
		if ierr == nil || ierr.Code != "CORE_APPLY_FAILED" || ierr.BatchID == "" {
			t.Fatalf("expected apply failure, got %+v", ierr)
		}
		db.Model(&model.ClientEgressBinding{}).Count(&count)
		if count != 3 {
			t.Fatalf("bindings after apply failure = %d, want 3", count)
		}
		applyImportCore = nil
		reapplied, ierr := (&ImportService{}).Reapply(ierr.BatchID, "admin", "panel.example")
		if ierr != nil {
			t.Fatalf("reapply: %+v", ierr)
		}
		if len(reapplied.Items) != 1 || reapplied.Items[0].OutboundTag != "out-EU-001" {
			t.Fatalf("reapply result = %+v", reapplied)
		}
		db.Model(&model.ClientEgressBinding{}).Count(&count)
		if count != 3 {
			t.Fatalf("bindings after reapply = %d, want 3", count)
		}
	})
}

func TestImportBindingConflictRollsBackWholeTransaction(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, db := setupBindingTest(t)
		clientA := &model.Client{Name: "a", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		clientB := &model.Client{Name: "b", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		out1 := &model.Outbound{Type: "socks", Tag: "out-1", Options: json.RawMessage(`{"server":"203.0.113.1","server_port":1080}`)}
		out2 := &model.Outbound{Type: "socks", Tag: "out-2", Options: json.RawMessage(`{"server":"203.0.113.2","server_port":1080}`)}
		for _, row := range []any{clientA, clientB, out1, out2} {
			if err := db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
		// Existing binding on out2.
		if err := db.Create(&model.ClientEgressBinding{ClientId: clientB.Id, OutboundId: out2.Id}).Error; err != nil {
			t.Fatal(err)
		}
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		err := CreateImportBindings(tx, []*model.Client{clientA}, []*model.Outbound{out2})
		if err == nil || !strings.Contains(err.Error(), "already exclusively bound") {
			tx.Rollback()
			t.Fatalf("expected exclusive conflict, got %v", err)
		}
		// Also fail if the same transaction tries a new binding for out1 then conflict.
		err = CreateImportBindings(tx, []*model.Client{clientA}, []*model.Outbound{out1})
		if err != nil {
			tx.Rollback()
			t.Fatalf("first binding in tx: %v", err)
		}
		err = CreateImportBindings(tx, []*model.Client{clientA}, []*model.Outbound{out2})
		if err == nil {
			tx.Rollback()
			t.Fatal("expected conflict on already bound outbound")
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		var bindings []model.ClientEgressBinding
		db.Order("outbound_id").Find(&bindings)
		if len(bindings) != 1 || bindings[0].OutboundId != out2.Id || bindings[0].ClientId != clientB.Id {
			t.Fatalf("rollback left bindings %+v", bindings)
		}
		// Raw duplicate outbound insert also fails at the DB constraint.
		if err := db.Create(&model.ClientEgressBinding{ClientId: clientA.Id, OutboundId: out2.Id}).Error; err == nil {
			t.Fatal("duplicate outbound binding accepted by DB")
		}
	})
}

func TestBindingRenameReplaceDeleteAndManualPreservation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := setupBindingTest(t)
		ownBindingTestCore(t)
		applyImportCore = func() error { return nil }
		res, ierr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.10:1080:u:p", "203.0.2.11:1080:u:p"), "admin", "rename-key", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		itemA, itemB := res.Items[0], res.Items[1]
		var bindingBefore model.ClientEgressBinding
		if err := db.Where("client_id = ?", itemA.ClientID).First(&bindingBefore).Error; err != nil {
			t.Fatal(err)
		}

		// Rename the client: binding identity stays stable; effective route uses
		// the new name automatically; stored config stays clean.
		var client model.Client
		if err := db.First(&client, itemA.ClientID).Error; err != nil {
			t.Fatal(err)
		}
		inboundMap, err := LoadClientInboundIDsProjection(db, []uint{client.Id})
		if err != nil {
			t.Fatal(err)
		}
		client.Inbounds, _ = json.Marshal(inboundMap[client.Id])
		client.Name = "US-001-renamed"
		payload, _ := json.Marshal(&client)
		tx := db.Begin()
		if _, err := (&ClientService{}).Save(tx, "edit", payload, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("rename: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var bindingAfter model.ClientEgressBinding
		if err := db.Where("client_id = ?", itemA.ClientID).First(&bindingAfter).Error; err != nil || bindingAfter.OutboundId != bindingBefore.OutboundId {
			t.Fatalf("binding changed after rename: %+v vs %+v (%v)", bindingAfter, bindingBefore, err)
		}
		rawCfg, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*rawCfg), `"US-001-renamed"`) || strings.Contains(string(*rawCfg), `"US-001"`) {
			t.Fatalf("effective config does not use renamed auth_user: %s", *rawCfg)
		}
		// Saving the whole effective config (as the admin UI does) must not
		// duplicate managed rules; manual rules survive.
		var sb map[string]json.RawMessage
		if err := json.Unmarshal(*rawCfg, &sb); err != nil {
			t.Fatal(err)
		}
		var route map[string]json.RawMessage
		_ = json.Unmarshal(sb["route"], &route)
		var rules []json.RawMessage
		_ = json.Unmarshal(route["rules"], &rules)
		manualRule := json.RawMessage(`{"domain_suffix":["manual.example"],"action":"route","outbound":"direct"}`)
		rules = append(rules, manualRule)
		route["rules"], _ = json.Marshal(rules)
		sb["route"], _ = json.Marshal(route)
		savedConfig, _ := json.Marshal(sb)
		if _, err := (&ConfigService{}).Save("config", "edit", savedConfig, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save config with managed rules: %v", err)
		}
		for _, name := range []string{"config"} {
			_ = name
		}
		storedCfgRow := model.Setting{}
		db.Where("key = ?", "config").First(&storedCfgRow)
		var storedShape struct {
			Route struct {
				Rules []map[string]any `json:"rules"`
			} `json:"route"`
		}
		_ = json.Unmarshal([]byte(storedCfgRow.Value), &storedShape)
		for _, rule := range storedShape.Route.Rules {
			if _, ok := rule["auth_user"]; ok {
				t.Fatalf("stored config retained managed auth_user rule: %s", storedCfgRow.Value)
			}
		}
		if !strings.Contains(storedCfgRow.Value, "manual.example") {
			t.Fatalf("manual rule lost on config save: %s", storedCfgRow.Value)
		}
		rawCfg2, _ := (&ConfigService{}).GetConfig("")
		var sb2 struct {
			Route struct {
				Rules []json.RawMessage `json:"rules"`
			} `json:"route"`
		}
		_ = json.Unmarshal(*rawCfg2, &sb2)
		authRules := 0
		for _, raw := range sb2.Route.Rules {
			if strings.Contains(string(raw), `"auth_user"`) {
				authRules++
			}
		}
		if authRules != 2 {
			t.Fatalf("effective managed rules = %d, want 2 (no duplicates): %s", authRules, *rawCfg2)
		}

		// Replace IP keeps the same outbound id/binding and the address shortcut shows it.
		// The test-owned core was started by the config Save above; the same
		// managed Replace must first be rejected while it is running, then the
		// test owner stops that core with the normal lifecycle path and retries
		// the exact same request.
		if !corePtr.IsRunning() {
			t.Fatal("owned test core is not running before managed ReplaceServers rejection check")
		}
		replaceItem := ReplaceOutboundItem{Tag: itemA.OutboundTag, Server: "198.51.100.77", ServerPort: 2080}
		if rejected, rejectErr := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{replaceItem}); rejectErr == nil || !strings.Contains(rejectErr.Error(), "core maintenance") {
			t.Fatalf("running owned core managed ReplaceServers err=%v res=%+v, want core maintenance rejection", rejectErr, rejected)
		}
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("StopCore owned test core: %v", err)
		}
		if corePtr.IsRunning() {
			t.Fatal("owned test core still running after StopCore")
		}
		result, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{replaceItem})
		if err != nil {
			t.Fatalf("replace server after StopCore: %v", err)
		}
		if result.Saved != 1 {
			t.Fatalf("replace saved = %d", result.Saved)
		}
		addresses, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{"US-001-renamed"})
		if err != nil {
			t.Fatalf("outbound addresses: %v", err)
		}
		addr := addresses.Users["US-001-renamed"]
		if addr.Status != OutboundAddressStatusOK || addr.Address != "198.51.100.77" || addr.Port != 2080 || addr.Reason != OutboundAddressReasonBinding || addr.Outbound != itemA.OutboundTag {
			t.Fatalf("address after replace = %+v", addr)
		}

		// Client B is referenced by a manual rule: deleting it must remove its
		// binding but keep the outbound and manual rule.
		var storedRow model.Setting
		db.Where("key = ?", "config").First(&storedRow)
		var baseMap map[string]json.RawMessage
		_ = json.Unmarshal([]byte(storedRow.Value), &baseMap)
		var routeMap map[string]json.RawMessage
		_ = json.Unmarshal(baseMap["route"], &routeMap)
		var baseRules []json.RawMessage
		_ = json.Unmarshal(routeMap["rules"], &baseRules)
		manualB, _ := json.Marshal(map[string]any{"domain_suffix": []string{"keep.example"}, "action": "route", "outbound": itemB.OutboundTag})
		baseRules = append(baseRules, manualB)
		routeMap["rules"], _ = json.Marshal(baseRules)
		baseMap["route"], _ = json.Marshal(routeMap)
		encodedBase, _ := json.Marshal(baseMap)
		// Simulate a legacy/manual config row created outside the new save guard:
		// client deletion must still conservatively keep a referenced outbound.
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encodedBase)).Error; err != nil {
			t.Fatal(err)
		}
		tx = db.Begin()
		_, changed, err := (&ClientService{}).DeleteClients(tx, []uint{itemB.ClientID})
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if !changed {
			t.Error("deleting a bound client must report config change")
		}
		var keptOutbound model.Outbound
		if err := db.Where("tag = ?", itemB.OutboundTag).First(&keptOutbound).Error; err != nil {
			t.Fatalf("manually referenced outbound was deleted: %v", err)
		}
		var keptBinding int64
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", itemB.ClientID).Count(&keptBinding)
		if keptBinding != 0 {
			t.Fatal("binding remained after client delete")
		}
		// Deleting client A removes its unreferenced exclusive outbound too.
		tx = db.Begin()
		_, _, err = (&ClientService{}).DeleteClients(tx, []uint{itemA.ClientID})
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var gone int64
		db.Model(&model.Outbound{}).Where("tag = ?", itemA.OutboundTag).Count(&gone)
		if gone != 0 {
			t.Fatal("exclusive outbound was not removed with its client")
		}

	})
}

func TestExplicitOutboundDeleteAndRecreateDoesNotInheritBinding(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := setupBindingTest(t)
		ownBindingTestCore(t)
		applyImportCore = func() error { return nil }
		// Ensure a default/final outbound is available so falling through is a
		// real security outcome rather than an error.
		base := `{"route":{"final":"direct","rules":[{"action":"sniff"},{"protocol":["dns"],"action":"hijack-dns"}]}}`
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", base).Error; err != nil {
			t.Fatal(err)
		}
		res, ierr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.30:1080:u:p"), "admin", "recreate-key", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		item := res.Items[0]
		var outboundBefore model.Outbound
		if err := db.Where("tag = ?", item.OutboundTag).First(&outboundBefore).Error; err != nil {
			t.Fatal(err)
		}
		// Deleting a still-bound managed outbound is refused before any core or
		// DB change; the client keeps its exclusive route and address.
		beforeEffective, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		tx := db.Begin()
		err = (&OutboundService{}).Save(tx, "del", json.RawMessage(`"`+item.OutboundTag+`"`))
		if err == nil || !strings.Contains(err.Error(), "exclusively bound") {
			tx.Rollback()
			t.Fatalf("bound outbound delete err = %v, want refusal", err)
		}
		_ = tx.Rollback().Error
		var stillOutbound model.Outbound
		if err := db.Where("tag = ?", item.OutboundTag).First(&stillOutbound).Error; err != nil || stillOutbound.Id != outboundBefore.Id {
			t.Fatalf("refused delete changed outbound: %+v %v", stillOutbound, err)
		}
		var bindings int64
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", item.ClientID).Count(&bindings)
		if bindings != 1 {
			t.Fatalf("refused delete changed bindings: %d", bindings)
		}
		afterEffective, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*afterEffective), `"outbound":"`+item.OutboundTag+`"`) && !strings.Contains(string(*afterEffective), `"outbound": "`+item.OutboundTag+`"`) {
			t.Fatalf("refused delete removed managed route: %s", *afterEffective)
		}
		if strings.TrimSpace(string(*beforeEffective)) != strings.TrimSpace(string(*afterEffective)) {
			t.Fatalf("effective config changed on refused delete")
		}
		addresses, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{item.ClientName})
		if err != nil {
			t.Fatal(err)
		}
		if addresses.Users[item.ClientName].Outbound != item.OutboundTag || addresses.Users[item.ClientName].Address != "203.0.2.30" {
			t.Fatalf("client lost exclusive exit after refused delete: %+v", addresses.Users[item.ClientName])
		}
		// Deleting the client first is the explicit safe path; it removes the
		// binding and unreferenced outbound, and recreating the same tag gets a
		// new id with no inherited binding or route.
		tx = db.Begin()
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{item.ClientID}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var exist int64
		db.Model(&model.Outbound{}).Where("tag = ?", item.OutboundTag).Count(&exist)
		if exist != 0 {
			t.Fatalf("unreferenced managed outbound survived client deletion")
		}
		tx = db.Begin()
		if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(`{"type":"socks","tag":"`+item.OutboundTag+`","server":"203.0.113.99","server_port":1080}`)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", item.ClientID).Count(&bindings)
		if bindings != 0 {
			t.Fatalf("recreated same-tag outbound inherited binding: %d", bindings)
		}
		// Recreated unbound manual outbound is deletable (unbound manual business
		// is preserved).
		tx = db.Begin()
		if err := (&OutboundService{}).Save(tx, "del", json.RawMessage(`"`+item.OutboundTag+`"`)); err != nil {
			tx.Rollback()
			t.Fatalf("unbound outbound delete failed: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
	})
}

func TestBindingAddressBatchIsBoundedAndIndependentOfRuleCount(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, db := setupBindingTest(t)
		const clientsN = 60
		clients := make([]model.Client, 0, clientsN)
		outbounds := make([]model.Outbound, 0, clientsN)
		bindings := make([]model.ClientEgressBinding, 0, clientsN)
		names := make([]string, 0, clientsN)
		for i := 0; i < clientsN; i++ {
			name := fmt.Sprintf("user-%02d", i)
			names = append(names, name)
			clients = append(clients, model.Client{Id: uint(i + 1), Name: name, Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)})
			tag := fmt.Sprintf("out-%02d", i)
			outbounds = append(outbounds, model.Outbound{Id: uint(100 + i), Type: "socks", Tag: tag, Options: json.RawMessage(fmt.Sprintf(`{"server":"203.0.113.%d","server_port":%d}`, i+1, 10000+i))})
			bindings = append(bindings, model.ClientEgressBinding{ClientId: uint(i + 1), OutboundId: uint(100 + i)})
		}
		if err := db.CreateInBatches(&clients, 50).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.CreateInBatches(&outbounds, 50).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.CreateInBatches(&bindings, 50).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Client{Id: 61, Name: "loose", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		makeRules := func(n int) string {
			rules := make([]map[string]any, 0, n+2)
			rules = append(rules, map[string]any{"action": "sniff"})
			for i := 0; i < n; i++ {
				rules = append(rules, map[string]any{"domain_suffix": []string{fmt.Sprintf("r%d.example", i)}, "action": "route", "outbound": "out-00"})
			}
			encoded, _ := json.Marshal(map[string]any{"route": map[string]any{"rules": rules}})
			return string(encoded)
		}
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", makeRules(10))
		capture := &sqlCaptureLogger{}
		oldLogger := db.Logger
		db.Logger = capture
		page := names[:50]
		res, err := (&OutboundAddressService{}).GetOutboundAddresses(page)
		if err != nil {
			t.Fatal(err)
		}
		queries10 := len(capture.all())
		for _, name := range page {
			addr := res.Users[name]
			if addr.Status != OutboundAddressStatusOK || addr.Reason != OutboundAddressReasonBinding || addr.Address == "" || addr.Port == 0 {
				t.Fatalf("binding address for %s = %+v", name, addr)
			}
		}
		for _, q := range capture.all() {
			lower := strings.ToLower(q)
			if strings.Contains(lower, "from inbounds") || strings.Contains(lower, "from \"inbounds\"") || strings.Contains(lower, "from tls") || strings.Contains(lower, "from services") || strings.Contains(lower, "from endpoints") {
				t.Fatalf("address shortcut built full config: %s", q)
			}
		}
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", makeRules(3000))
		capture.reset()
		res, err = (&OutboundAddressService{}).GetOutboundAddresses(page)
		if err != nil {
			t.Fatal(err)
		}
		queries3000 := len(capture.all())
		if queries3000 != queries10 || queries3000 > 3 {
			t.Fatalf("SQL count grew with rule count: 10 rules=%d, 3000 rules=%d", queries10, queries3000)
		}
		if res.Users[page[0]].Address != "203.0.113.1" {
			t.Fatalf("first address = %+v", res.Users[page[0]])
		}
		// Mixed page: bound user stays on the shortcut; the unbound user goes
		// through the legacy resolver and must not be shown as a certain binding.
		capture.reset()
		mixed, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{page[0], "loose"})
		if err != nil {
			t.Fatal(err)
		}
		if mixed.Users[page[0]].Reason != OutboundAddressReasonBinding {
			t.Fatalf("bound user lost shortcut in mixed page: %+v", mixed.Users[page[0]])
		}
		if mixed.Users["loose"].Reason == OutboundAddressReasonBinding {
			t.Fatalf("unbound user marked as binding: %+v", mixed.Users["loose"])
		}
		db.Logger = oldLogger
	})
}

func TestBindingSurvivesOutboundTagRename(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := setupBindingTest(t)
		ownBindingTestCore(t)
		applyImportCore = func() error { return nil }
		res, ierr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.40:1080:u:p"), "admin", "tag-rename", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		item := res.Items[0]
		var outbound model.Outbound
		if err := db.Where("tag = ?", item.OutboundTag).First(&outbound).Error; err != nil {
			t.Fatal(err)
		}
		edit := fmt.Sprintf(`{"id":%d,"type":"socks","tag":"out-renamed","server":"203.0.2.40","server_port":1080,"username":"u","password":"p"}`, outbound.Id)
		tx := db.Begin()
		if err := (&OutboundService{}).Save(tx, "edit", json.RawMessage(edit)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		binding, err := GetBindingByClientIDs(db, []uint{item.ClientID})
		if err != nil || binding[item.ClientID] != outbound.Id {
			t.Fatalf("binding after outbound rename = %v %v, want outbound %d", binding, err, outbound.Id)
		}
		rawConfig, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*rawConfig), `"out-renamed"`) || strings.Contains(string(*rawConfig), `"`+item.OutboundTag+`"`) {
			t.Fatalf("effective config not regenerated with new outbound tag: %s", *rawConfig)
		}
		addresses, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{item.ClientName})
		if err != nil || addresses.Users[item.ClientName].Outbound != "out-renamed" || addresses.Users[item.ClientName].Address != "203.0.2.40" {
			t.Fatalf("address after tag rename = %+v %v", addresses, err)
		}
	})
}

func TestConfigSaveRejectsManagedRuleChangesAndSharedOutbound(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		applyImportCore = nil
		res, ierr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.50:1080:u:p"), "admin", "config-guard", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		item := res.Items[0]
		// Use manual-only stored config as the starting point; Save("config")
		// stores the base config (managed rules are generated on build).
		stored := model.Setting{}
		db.Where("key = ?", "config").First(&stored)
		baseRaw := stored.Value
		rawEffective, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			t.Fatal(err)
		}

		trySave := func(payload any) error {
			encoded, _ := json.Marshal(payload)
			_, err := (&ConfigService{}).Save("config", "edit", encoded, "", "admin", "panel.example")
			return err
		}
		assertUnchanged := func() {
			row := model.Setting{}
			db.Where("key = ?", "config").First(&row)
			if row.Value != baseRaw {
				t.Fatalf("rejected save changed stored config:\n%s", row.Value)
			}
			eff, err := (&ConfigService{}).GetConfig("")
			if err != nil || string(*eff) != string(*rawEffective) {
				t.Fatalf("rejected save changed effective config: %v", err)
			}
		}

		var cfg map[string]any
		_ = json.Unmarshal([]byte(baseRaw), &cfg)
		route, _ := cfg["route"].(map[string]any)
		rules, _ := route["rules"].([]any)

		// 1) route.final points at the exclusively bound outbound.
		sharedFinal := map[string]any{"route": map[string]any{"final": item.OutboundTag, "rules": rules}}
		if err := trySave(sharedFinal); err == nil || !strings.Contains(err.Error(), "route.final") {
			t.Fatalf("shared final err = %v", err)
		}
		assertUnchanged()

		// 2) another user's manual rule claims the bound outbound tag.
		otherUser := map[string]any{"route": map[string]any{"final": "direct", "rules": append(append([]any{}, rules...), map[string]any{
			"auth_user": []string{"someone-else"}, "action": "route", "outbound": item.OutboundTag,
		})}}
		if err := trySave(otherUser); err == nil || !strings.Contains(err.Error(), "exclusively bound outbound") {
			t.Fatalf("shared outbound rule err = %v", err)
		}
		assertUnchanged()

		// 3) manual rule explicitly names the bound client.
		userRule := map[string]any{"route": map[string]any{"final": "direct", "rules": append(append([]any{}, rules...), map[string]any{
			"auth_user": []string{item.ClientName}, "action": "route", "outbound": "direct",
		})}}
		if err := trySave(userRule); err == nil || !strings.Contains(err.Error(), "targets client") {
			t.Fatalf("bound user manual rule err = %v", err)
		}
		assertUnchanged()

		// 4) Saving the effective config and moving the managed rule after a
		// manual rule must be rejected instead of silently moved back.
		var effectiveMap map[string]any
		_ = json.Unmarshal(*rawEffective, &effectiveMap)
		effRoute := effectiveMap["route"].(map[string]any)
		effRules := effRoute["rules"].([]any)
		manual := map[string]any{"domain_suffix": []string{"moved.example"}, "action": "route", "outbound": "direct"}
		moved := append([]any{}, effRules...)
		// Find the managed rule index and move it to the end.
		managedIdx := -1
		for i, r := range moved {
			rm, _ := r.(map[string]any)
			if rm != nil && rm["outbound"] == item.OutboundTag {
				if _, ok := rm["auth_user"]; ok {
					managedIdx = i
					break
				}
			}
		}
		if managedIdx < 0 {
			t.Fatalf("generated managed rule not found in effective config: %v", effRules)
		}
		rule := moved[managedIdx]
		moved = append(append(append([]any{}, moved[:managedIdx]...), moved[managedIdx+1:]...), manual, rule)
		sharedEffective := map[string]any{"route": map[string]any{"final": "direct", "rules": moved}}
		if err := trySave(sharedEffective); err == nil || !strings.Contains(err.Error(), "moved") && !strings.Contains(err.Error(), "managed route") {
			t.Fatalf("moved managed rule err = %v", err)
		}
		assertUnchanged()

		// 5) Editing the generated managed rule's outbound is also rejected.
		modified := map[string]any{"route": map[string]any{"final": "direct", "rules": append(append([]any{}, rules...), map[string]any{
			"auth_user": []string{item.ClientName}, "action": "route", "outbound": "direct",
		})}}
		if err := trySave(modified); err == nil || !strings.Contains(err.Error(), "targets client") {
			t.Fatalf("modified managed rule err = %v", err)
		}
		assertUnchanged()

		// 6) A valid global manual rule not sharing the bound outbound saves.
		valid := map[string]any{"route": map[string]any{"final": "direct", "rules": append(append([]any{}, rules...), map[string]any{
			"domain_suffix": []string{"valid.example"}, "action": "route", "outbound": "direct",
		})}}
		if err := trySave(valid); err != nil {
			t.Fatalf("valid manual rule rejected: %v", err)
		}
		// Effective config now contains the manual rule and still exactly one
		// managed rule for the client.
		after, _ := (&ConfigService{}).GetConfig("")
		if !strings.Contains(string(*after), "valid.example") {
			t.Fatalf("valid manual rule missing from effective config")
		}
		matches := 0
		for _, line := range strings.Split(string(*after), `"auth_user"`) {
			_ = line
		}
		var afterSB struct {
			Route struct {
				Rules []json.RawMessage `json:"rules"`
			} `json:"route"`
		}
		_ = json.Unmarshal(*after, &afterSB)
		for _, raw := range afterSB.Route.Rules {
			if database.RouteRuleMentionsUser(raw, item.ClientName) {
				matches++
			}
		}
		if matches != 1 {
			t.Fatalf("managed rules for bound client = %d, want 1", matches)
		}
	})
}

func TestManagedOutboundEditAndNewSafety(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := setupBindingTest(t)
		ownBindingTestCore(t)
		applyImportCore = func() error { return nil }
		res, ierr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.60:1080:u:p"), "admin", "outbound-safety", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		item := res.Items[0]
		var outbound model.Outbound
		if err := db.Where("tag = ?", item.OutboundTag).First(&outbound).Error; err != nil {
			t.Fatal(err)
		}
		editJSON := func(typ, tag, server string) json.RawMessage {
			raw, _ := json.Marshal(map[string]any{
				"id": outbound.Id, "type": typ, "tag": tag, "server": server, "server_port": 1080,
				"username": "u", "password": "p",
			})
			return raw
		}
		attemptEdit := func(payload json.RawMessage) error {
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			err := (&OutboundService{}).Save(tx, "edit", payload)
			tx.Rollback()
			return err
		}
		// Direct/block type changes on a managed outbound are rejected before
		// core or DB side effects.
		for _, badType := range []string{"direct", "block"} {
			err := attemptEdit(editJSON(badType, item.OutboundTag, "203.0.2.60"))
			if err == nil || !strings.Contains(err.Error(), "cannot be changed to type") {
				t.Fatalf("bound outbound -> %s err = %v", badType, err)
			}
			var after model.Outbound
			db.First(&after, outbound.Id)
			if after.Type != "socks" || after.Tag != item.OutboundTag {
				t.Fatalf("rejected type change touched row: %+v", after)
			}
		}
		// new with a non-zero id cannot overwrite a bound outbound.
		newWithID, _ := json.Marshal(map[string]any{
			"id": outbound.Id, "type": "direct", "tag": item.OutboundTag,
		})
		tx := db.Begin()
		err := (&OutboundService{}).Save(tx, "new", newWithID)
		tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "must not carry an id") {
			t.Fatalf("new with id err = %v", err)
		}
		var after model.Outbound
		db.First(&after, outbound.Id)
		if after.Type != "socks" {
			t.Fatalf("new with id changed bound outbound: %+v", after)
		}
		// Rename hits a manual reference to the old tag.
		var cfgRow model.Setting
		db.Where("key = ?", "config").First(&cfgRow)
		var baseCfg map[string]json.RawMessage
		_ = json.Unmarshal([]byte(cfgRow.Value), &baseCfg)
		var routeMap map[string]json.RawMessage
		_ = json.Unmarshal(baseCfg["route"], &routeMap)
		var baseRules []json.RawMessage
		_ = json.Unmarshal(routeMap["rules"], &baseRules)
		manualRef, _ := json.Marshal(map[string]any{"domain_suffix": []string{"manual-ref.example"}, "action": "route", "outbound": item.OutboundTag})
		encodedRules, _ := json.Marshal(append(baseRules, manualRef))
		routeMap["rules"] = encodedRules
		baseCfg["route"], _ = json.Marshal(routeMap)
		encodedCfg, _ := json.Marshal(baseCfg)
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encodedCfg)).Error; err != nil {
			t.Fatal(err)
		}
		err = attemptEdit(editJSON("socks", "renamed-blocked", "203.0.2.60"))
		if err == nil || !strings.Contains(err.Error(), "old tag is referenced") {
			t.Fatalf("rename with old manual ref err = %v", err)
		}
		var still model.Outbound
		db.First(&still, outbound.Id)
		if still.Tag != item.OutboundTag {
			t.Fatalf("rejected rename changed tag: %+v", still)
		}
		// Rename hits route.final referencing the new tag.
		baseCfg = map[string]json.RawMessage{}
		_ = json.Unmarshal([]byte(cfgRow.Value), &baseCfg)
		routeMap = map[string]json.RawMessage{}
		_ = json.Unmarshal(baseCfg["route"], &routeMap)
		oldRules := routeMap["rules"]
		routeMap["final"] = json.RawMessage(`"future-tag"`)
		baseCfg["route"], _ = json.Marshal(routeMap)
		encodedCfg, _ = json.Marshal(baseCfg)
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encodedCfg))
		err = attemptEdit(editJSON("socks", "future-tag", "203.0.2.60"))
		if err == nil || !strings.Contains(err.Error(), "new tag is referenced") {
			t.Fatalf("rename to route.final tag err = %v", err)
		}
		// Safe rename with explicit final direct and no manual reference works.
		routeMap = map[string]json.RawMessage{}
		_ = json.Unmarshal(baseCfg["route"], &routeMap)
		routeMap["rules"] = oldRules
		routeMap["final"] = json.RawMessage(`"direct"`)
		baseCfg["route"], _ = json.Marshal(routeMap)
		encodedCfg, _ = json.Marshal(baseCfg)
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encodedCfg))
		tx = db.Begin()
		if err := (&OutboundService{}).Save(tx, "edit", editJSON("socks", "renamed-ok", "203.0.2.60")); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		db.First(&still, outbound.Id)
		if still.Tag != "renamed-ok" {
			t.Fatalf("safe rename failed: %+v", still)
		}
		// Legal address change via OutboundService.Save still works.
		tx = db.Begin()
		if err := (&OutboundService{}).Save(tx, "edit", editJSON("socks", "renamed-ok", "203.0.2.61")); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		addresses, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{item.ClientName})
		if err != nil || addresses.Users[item.ClientName].Address != "203.0.2.61" || addresses.Users[item.ClientName].Outbound != "renamed-ok" {
			t.Fatalf("address after legal edit = %+v %v", addresses, err)
		}
		// Implicit default scenario: remove default direct, clear route.final,
		// so the bound outbound becomes the first outbound/default. Editing it
		// must be rejected until route.final is set explicitly.
		db.Where("tag = ?", "direct").Delete(&model.Outbound{})
		routeMap = map[string]json.RawMessage{}
		_ = json.Unmarshal(baseCfg["route"], &routeMap)
		routeMap["rules"] = oldRules
		delete(routeMap, "final")
		baseCfg["route"], _ = json.Marshal(routeMap)
		encodedCfg, _ = json.Marshal(baseCfg)
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encodedCfg))
		err = attemptEdit(editJSON("socks", "renamed-ok", "203.0.2.62"))
		if err == nil || !strings.Contains(err.Error(), "implicit default") {
			t.Fatalf("implicit default edit err = %v", err)
		}
		var unchanged model.Outbound
		db.First(&unchanged, outbound.Id)
		if unchanged.Options == nil || !strings.Contains(string(unchanged.Options), "203.0.2.61") {
			t.Fatalf("rejected implicit-default edit touched row: %s", unchanged.Options)
		}
		// Setting route.final explicitly makes the address change safe again.
		routeMap["final"] = json.RawMessage(`"direct"`)
		baseCfg["route"], _ = json.Marshal(routeMap)
		encodedCfg, _ = json.Marshal(baseCfg)
		db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encodedCfg))
		tx = db.Begin()
		if err := (&OutboundService{}).Save(tx, "edit", editJSON("socks", "renamed-ok", "203.0.2.62")); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var afterFinal model.Outbound
		db.First(&afterFinal, outbound.Id)
		if !strings.Contains(string(afterFinal.Options), "203.0.2.62") {
			t.Fatalf("explicit-final edit not saved: %s", afterFinal.Options)
		}
	})
}

func TestImportRejectedWhenImplicitDefaultWouldBeBound(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		applyImportCore = nil
		// Remove the default direct outbound and leave route.final unset.
		db.Where("tag = ?", "direct").Delete(&model.Outbound{})
		req := importTestRequest(inbound.Id, "203.0.2.70:1080:u:p")
		// Dry-run must reach the same verdict as the real import.
		dry := *req
		dry.DryRun = true
		dryRes, dryErr := (&ImportService{}).Import(&dry, "admin", "implicit-dry", "panel.example")
		if dryErr != nil || dryRes == nil || dryRes.Valid || len(dryRes.Errors) == 0 || !strings.Contains(dryRes.Errors[0].Message, "route.final") {
			t.Fatalf("dry run should reject implicit default consistently: res=%+v err=%+v", dryRes, dryErr)
		}
		_, ierr := (&ImportService{}).Import(req, "admin", "implicit-key", "panel.example")
		if ierr == nil || !strings.Contains(ierr.Message, "route.final") {
			t.Fatalf("expected implicit-default rejection, got %+v", ierr)
		}
		var clients, outbounds, bindings int64
		db.Model(&model.Client{}).Count(&clients)
		db.Model(&model.Outbound{}).Count(&outbounds)
		db.Model(&model.ClientEgressBinding{}).Count(&bindings)
		if clients != 0 || outbounds != 0 || bindings != 0 {
			t.Fatalf("failed import left rows clients=%d outbounds=%d bindings=%d", clients, outbounds, bindings)
		}
	})
}

func TestDeletingUnboundDefaultCannotMakeBoundOutboundImplicitDefault(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		inbound, db := setupBindingTest(t)
		ownBindingTestCore(t)
		applyImportCore = func() error { return nil }
		// Default config from GetAllSetting has no route.final; InitDB's direct
		// outbound is the first unbound outbound.
		res, ierr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.80:1080:u:p"), "admin", "implicit-delete", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		item := res.Items[0]
		if err := db.Create(&model.Client{Name: "manual-user", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		// Actual effective config/address page before deletion: direct is first
		// and unbound; the manual user must resolve to direct, not the bound exit.
		addrBefore, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{item.ClientName, "manual-user"})
		if err != nil {
			t.Fatal(err)
		}
		if addrBefore.Users[item.ClientName].Reason != OutboundAddressReasonBinding || addrBefore.Users["manual-user"].Outbound != "direct" {
			t.Fatalf("addresses before = %+v", addrBefore.Users)
		}
		// Deleting the unbound first direct outbound would leave the bound
		// outbound first under unset final -> reject before core/DB side effects.
		tx := db.Begin()
		err = (&OutboundService{}).Save(tx, "del", json.RawMessage(`"direct"`))
		tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "implicitly shared default") && !strings.Contains(err.Error(), "route.final is unset") {
			t.Fatalf("delete unbound default err = %v, want implicit default rejection", err)
		}
		var directStill, boundStill model.Outbound
		if err := db.Where("tag = ?", "direct").First(&directStill).Error; err != nil {
			t.Fatalf("direct removed despite rejection: %v", err)
		}
		if err := db.Where("tag = ?", item.OutboundTag).First(&boundStill).Error; err != nil {
			t.Fatalf("bound outbound changed: %v", err)
		}
		rawCfg, err := (&ConfigService{}).GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(*rawCfg), `"tag":"direct"`) && !strings.Contains(string(*rawCfg), `"tag": "direct"`) {
			t.Fatalf("effective config lost direct after rejected delete")
		}
		// Rename path: editing the bound outbound while it is first with unset
		// final is rejected; with direct present first, safe rename works
		// (covered elsewhere). Delete bound itself is also rejected.
		tx = db.Begin()
		err = (&OutboundService{}).Save(tx, "del", json.RawMessage(`"`+item.OutboundTag+`"`))
		tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "exclusively bound") {
			t.Fatalf("delete bound err = %v", err)
		}
		// Explicit route.final to a new unbound outbound makes deleting direct safe.
		tx = db.Begin()
		if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(`{"type":"socks","tag":"manual-default","server":"203.0.2.81","server_port":1080}`)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var cfgRow model.Setting
		db.Where("key = ?", "config").First(&cfgRow)
		var base map[string]json.RawMessage
		_ = json.Unmarshal([]byte(cfgRow.Value), &base)
		var route map[string]json.RawMessage
		_ = json.Unmarshal(base["route"], &route)
		route["final"] = json.RawMessage(`"manual-default"`)
		base["route"], _ = json.Marshal(route)
		encoded, _ := json.Marshal(base)
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encoded)).Error; err != nil {
			t.Fatal(err)
		}
		tx = db.Begin()
		if err := (&OutboundService{}).Save(tx, "del", json.RawMessage(`"direct"`)); err != nil {
			tx.Rollback()
			t.Fatalf("delete direct with explicit final: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		addrAfter, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{item.ClientName, "manual-user"})
		if err != nil {
			t.Fatal(err)
		}
		if addrAfter.Users[item.ClientName].Reason != OutboundAddressReasonBinding || addrAfter.Users["manual-user"].Outbound != "manual-default" {
			t.Fatalf("addresses after explicit-final delete = %+v", addrAfter.Users)
		}
	})
}

func TestConfigSaveWithoutRouteStillRejectsImplicitDefault(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		applyImportCore = nil
		res, ierr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.90:1080:u:p"), "admin", "no-route-guard", "panel.example")
		if ierr != nil {
			t.Fatalf("import: %+v", ierr)
		}
		_ = res
		// Simulate the legacy/DB state where the first outbound is the bound
		// one and route.final is absent or route is missing/null.
		db.Where("tag = ?", "direct").Delete(&model.Outbound{})
		var opts map[string]any
		for _, payload := range []map[string]any{
			{"log": map[string]any{"level": "info"}},
			{"log": map[string]any{"level": "info"}, "route": nil},
			{"log": map[string]any{"level": "info"}, "route": map[string]any{"rules": []any{}}},
		} {
			_ = opts
			// Remember stored config before attempt.
			row := model.Setting{}
			db.Where("key = ?", "config").First(&row)
			before := row.Value
			encoded, _ := json.Marshal(payload)
			if _, err := (&ConfigService{}).Save("config", "edit", encoded, "", "admin", "panel.example"); err == nil || !strings.Contains(err.Error(), "route.final is unset") {
				t.Fatalf("payload %s: expected implicit-default rejection, got %v", string(encoded), err)
			}
			db.Where("key = ?", "config").First(&row)
			if row.Value != before {
				t.Fatalf("rejected config save changed stored config")
			}
		}
	})
}
