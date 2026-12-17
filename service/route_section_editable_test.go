package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

type routeSectionTestShape struct {
	Final string            `json:"final"`
	Rules []json.RawMessage `json:"rules"`
}

func routeSectionRulesFromConfig(t *testing.T, raw []byte) []json.RawMessage {
	t.Helper()
	var root struct {
		Route routeSectionTestShape `json:"route"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("parse route config: %v raw=%s", err, raw)
	}
	return root.Route.Rules
}

func routeSectionRuleMentions(raw json.RawMessage, needle string) bool {
	return strings.Contains(string(raw), needle)
}

func routeSectionRuleUserAndOutbound(raw json.RawMessage) (string, string) {
	var obj struct {
		AuthUser any    `json:"auth_user"`
		Outbound string `json:"outbound"`
	}
	_ = json.Unmarshal(raw, &obj)
	var user string
	switch v := obj.AuthUser.(type) {
	case string:
		user = v
	case []any:
		if len(v) > 0 {
			user, _ = v[0].(string)
		}
	}
	return user, obj.Outbound
}

func TestRouteSectionEditableManagedRowsTwoManualSixImported(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		configSectionSeedDirect(t, db)
		extraOut := model.Outbound{Type: "socks", Tag: "out-edit", Options: json.RawMessage(`{"server":"203.0.113.99","server_port":1080}`)}
		if err := db.Create(&extraOut).Error; err != nil {
			t.Fatalf("create edit outbound: %v", err)
		}
		clients := make([]*model.Client, 0, 6)
		outbounds := make([]*model.Outbound, 0, 6)
		for i := 1; i <= 6; i++ {
			client := &model.Client{
				Name: fmt.Sprintf("US-%03d", i), Enable: true,
				Config:   json.RawMessage(`{"mixed":{"username":"u","password":"p"}}`),
				UUID:     "b1000000-0000-4000-8000-0000000000" + fmt.Sprintf("%02d", i),
				Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
			}
			out := &model.Outbound{Type: "socks", Tag: fmt.Sprintf("out-US-%03d", i), Options: json.RawMessage(`{"server":"203.0.113.10","server_port":1080}`)}
			if err := db.Create(client).Error; err != nil {
				t.Fatalf("create client: %v", err)
			}
			if err := db.Create(out).Error; err != nil {
				t.Fatalf("create outbound: %v", err)
			}
			clients = append(clients, client)
			outbounds = append(outbounds, out)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			return CreateImportBindings(tx, clients, outbounds)
		}); err != nil {
			t.Fatalf("create import bindings: %v", err)
		}
		// An unrelated unbound client must stay untouched.
		otherClient := &model.Client{Name: "unrelated", Enable: true, Config: json.RawMessage(`{"mixed":{"username":"o","password":"p"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(otherClient).Error; err != nil {
			t.Fatalf("create unrelated client: %v", err)
		}
		const base = `{"log":{"level":"info"},"route":{"final":"direct","rules":[{"domain_suffix":["manual-one.example"],"action":"route","outbound":"direct"},{"domain_suffix":["manual-two.example"],"action":"route","outbound":"direct"}]}}`
		configSectionSetStored(t, db, base)
		svc := &ConfigService{}

		// Edit US-001 match conditions and outbound. The old binding must go in
		// the same save so it cannot preempt the explicit rule.
		before, err := svc.GetConfigSection("route")
		if err != nil {
			t.Fatal(err)
		}
		var route routeSectionTestShape
		if err := json.Unmarshal(before.Value, &route); err != nil {
			t.Fatal(err)
		}
		edited := json.RawMessage(`{"auth_user":["US-001"],"domain_suffix":["edited.example"],"action":"route","outbound":"out-edit"}`)
		route.Rules = append(route.Rules, edited)
		next, _ := json.Marshal(route)
		saved, err := svc.SaveConfigSection("route", before.Version, next, "admin", "panel.example")
		if err != nil || saved == nil {
			t.Fatalf("save edited managed route: %+v %v", saved, err)
		}
		var editedBindingCount int64
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", clients[0].Id).Count(&editedBindingCount)
		if editedBindingCount != 0 {
			t.Fatalf("edited binding still present: %d", editedBindingCount)
		}
		var oldOut model.Outbound
		if err := db.First(&oldOut, outbounds[0].Id).Error; err != nil || oldOut.Tag != "out-US-001" {
			t.Fatalf("editing route deleted client outbound: %+v %v", oldOut, err)
		}
		var bindingCount int64
		db.Model(&model.ClientEgressBinding{}).Count(&bindingCount)
		if bindingCount != 5 {
			t.Fatalf("remaining bindings = %d, want 5", bindingCount)
		}
		// Stored config keeps the explicit edited rule, not a generated duplicate.
		stored, err := svc.GetConfigSection("route")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(stored.Value), "edited.example") || strings.Contains(string(stored.Value), "out-US-001") {
			t.Fatalf("stored edited route wrong: %s", stored.Value)
		}
		effectiveOnce, err := svc.GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		effectiveTwice, err := svc.GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		effRules := routeSectionRulesFromConfig(t, *effectiveOnce)
		authCount := map[string]int{}
		editedRuleCount := 0
		for _, raw := range effRules {
			if routeSectionRuleMentions(raw, "edited.example") {
				editedRuleCount++
				if _, out := routeSectionRuleUserAndOutbound(raw); out != "out-edit" {
					t.Fatalf("edited rule outbound = %q", out)
				}
			}
			if user, out := routeSectionRuleUserAndOutbound(raw); user == "US-001" {
				authCount["US-001:"+out]++
			}
		}
		if editedRuleCount != 1 || authCount["US-001:out-edit"] != 1 || authCount["US-001:out-US-001"] != 0 {
			t.Fatalf("effective edited rule wrong count=%d auth=%v rules=%d", editedRuleCount, authCount, len(effRules))
		}
		if len(routeSectionRulesFromConfig(t, *effectiveTwice)) != len(effRules) {
			t.Fatal("effective config duplicated rules on reload")
		}
		// Unrelated client and untouched bindings stay intact and routed.
		var unrelated model.Client
		if err := db.Where("name = ?", "unrelated").First(&unrelated).Error; err != nil {
			t.Fatalf("unrelated client missing: %v", err)
		}
		if !strings.Contains(string(*effectiveOnce), "out-US-006") || !strings.Contains(string(*effectiveOnce), "out-US-005") {
			t.Fatalf("untouched binding routes missing: %s", *effectiveOnce)
		}

		// Move US-002 after the second manual rule and delete US-003.
		// Re-read stored section because the edit save advanced its version.
		moveBefore, err := svc.GetConfigSection("route")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(moveBefore.Value, &route); err != nil {
			t.Fatal(err)
		}
		// Keep edited rule first, move canonical US-002 explicit rule to the end.
		us2Rule := json.RawMessage(`{"auth_user":["US-002"],"action":"route","outbound":"out-US-002"}`)
		route.Rules = append(route.Rules, us2Rule)
		moveValue, _ := json.Marshal(route)
		moved, err := svc.SaveConfigSectionWithOptions("route", moveBefore.Version, moveValue, ConfigSectionSaveOptions{RemovedBindingClientIDs: []uint{clients[1].Id, clients[2].Id}}, "admin", "panel.example")
		if err != nil || moved == nil {
			t.Fatalf("move/delete managed routes: %+v %v", moved, err)
		}
		var us2Binding, us3Binding int64
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", clients[1].Id).Count(&us2Binding)
		db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", clients[2].Id).Count(&us3Binding)
		if us2Binding != 0 || us3Binding != 0 {
			t.Fatalf("moved/deleted bindings remain: us2=%d us3=%d", us2Binding, us3Binding)
		}
		var deletedOut model.Outbound
		if err := db.First(&deletedOut, outbounds[2].Id).Error; err != nil || deletedOut.Tag != "out-US-003" {
			t.Fatalf("deleting route removed outbound: %+v %v", deletedOut, err)
		}
		var deletedClient model.Client
		if err := db.First(&deletedClient, clients[2].Id).Error; err != nil || deletedClient.Name != "US-003" {
			t.Fatalf("deleting route removed client: %+v %v", deletedClient, err)
		}
		storedAfterMove, err := svc.GetConfigSection("route")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(storedAfterMove.Value, &route); err != nil {
			t.Fatal(err)
		}
		last := route.Rules[len(route.Rules)-1]
		if user, out := routeSectionRuleUserAndOutbound(last); user != "US-002" || out != "out-US-002" {
			t.Fatalf("moved rule not last: %s", last)
		}
		effectiveAfter, err := svc.GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(*effectiveAfter), `"US-003"`) {
			t.Fatalf("deleted route still effective: %s", *effectiveAfter)
		}
		if !strings.Contains(string(*effectiveAfter), `"US-006"`) || !strings.Contains(string(*effectiveAfter), "edited.example") {
			t.Fatalf("unrelated routes lost after move/delete: %s", *effectiveAfter)
		}
		// Another reload keeps the same route set without duplication.
		effectiveReload, err := svc.GetConfig("")
		if err != nil {
			t.Fatal(err)
		}
		if len(routeSectionRulesFromConfig(t, *effectiveReload)) != len(routeSectionRulesFromConfig(t, *effectiveAfter)) {
			t.Fatal("effective route count changed on reload")
		}

		// Conflict rollback: a rule for a still-bound outbound must fail and
		// leave bindings, stored config and outbounds unchanged.
		failBefore, err := svc.GetConfigSection("route")
		if err != nil {
			t.Fatal(err)
		}
		storedBeforeFail := configSectionStored(t, db)
		var bindingsBefore []model.ClientEgressBinding
		db.Order("client_id").Find(&bindingsBefore)
		if err := json.Unmarshal(failBefore.Value, &route); err != nil {
			t.Fatal(err)
		}
		route.Rules = append(route.Rules, json.RawMessage(`{"auth_user":["someone-else"],"action":"route","outbound":"out-US-006"}`))
		failValue, _ := json.Marshal(route)
		if _, err := svc.SaveConfigSectionWithOptions("route", failBefore.Version, failValue, ConfigSectionSaveOptions{RemovedBindingClientIDs: []uint{clients[3].Id}}, "admin", "panel.example"); err == nil {
			t.Fatal("conflicting route save unexpectedly succeeded")
		}
		if configSectionStored(t, db) != storedBeforeFail {
			t.Fatal("failed route save changed stored config")
		}
		var bindingsAfter []model.ClientEgressBinding
		db.Order("client_id").Find(&bindingsAfter)
		if fmt.Sprintf("%+v", bindingsAfter) != fmt.Sprintf("%+v", bindingsBefore) {
			t.Fatal("failed route save changed bindings")
		}
	})
}
