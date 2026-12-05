package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func resetDynamicLimitState() {
	dynamicLimits.mu.Lock()
	dynamicLimits.states = make(map[string]*dynamicObservation)
	dynamicLimits.mu.Unlock()
}

func dynamicClient(name string, rule DynamicDownRule) *model.Client {
	return &model.Client{
		Name:                      name,
		Enable:                    true,
		DynamicDownEnabled:        rule.Enabled,
		DynamicDownThresholdMbps:  rule.ThresholdMbps,
		DynamicDownTriggerSeconds: rule.TriggerSeconds,
		DynamicDownLimitMbps:      rule.LimitMbps,
		DynamicDownLimitSeconds:   rule.LimitSeconds,
	}
}

func TestBulkEditPartialKeepLeavesDynamicPolicyAlone(t *testing.T) {
	db := clientTestDB(t)
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	c := createClient(t, db, dynamicClient("dyn-keep", rule))

	raw := bulkPartialPayload(map[string]any{"ids": []uint{c.Id}, "maxConns": 20})
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatalf("partial bulk edit failed: %v", err)
	}
	got := reload(t, db, c.Id)
	if got.MaxConns != 20 {
		t.Fatalf("maxConns = %d, want 20", got.MaxConns)
	}
	if dynamicRuleOf(&got) != rule {
		t.Fatalf("dynamic policy changed: %+v", dynamicRuleOf(&got))
	}
}

func TestBulkEditPartialEnableWritesFullRuleToEveryTarget(t *testing.T) {
	db := clientTestDB(t)
	old := DynamicDownRule{Enabled: true, ThresholdMbps: 50, TriggerSeconds: 5, LimitMbps: 10, LimitSeconds: 60}
	a := createClient(t, db, dynamicClient("dyn-enable-a", old))
	b := createClient(t, db, &model.Client{Name: "dyn-enable-b", Enable: true, DownMbps: 7})
	c := createClient(t, db, dynamicClient("dyn-enable-c", old))

	raw := bulkPartialPayload(map[string]any{
		"ids": []uint{a.Id, b.Id},
		"dynamicDown": map[string]any{
			"enabled":        true,
			"thresholdMbps":  200,
			"triggerSeconds": 30,
			"limitMbps":      50,
			"limitSeconds":   900,
		},
	})
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatalf("partial bulk edit failed: %v", err)
	}
	want := DynamicDownRule{Enabled: true, ThresholdMbps: 200, TriggerSeconds: 30, LimitMbps: 50, LimitSeconds: 900}
	for _, id := range []uint{a.Id, b.Id} {
		if got := dynamicRuleOf(reloadPtr(t, db, id)); got != want {
			t.Fatalf("client %d rule = %+v, want %+v", id, got, want)
		}
	}
	if got := dynamicRuleOf(reloadPtr(t, db, c.Id)); got != old {
		t.Fatalf("unselected client changed: %+v", got)
	}
	if got := reload(t, db, b.Id); got.DownMbps != 7 {
		t.Fatalf("fixed rate changed with the dynamic rule: %d", got.DownMbps)
	}
}

func TestBulkEditPartialDisableKeepsParametersAndReleasesRuntime(t *testing.T) {
	db := clientTestDB(t)
	resetDynamicLimitState()
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	c := createClient(t, db, dynamicClient("dyn-disable", rule))

	// Pretend the rule already triggered and is lowering this account.
	dynamicLimits.mu.Lock()
	dynamicLimits.states[c.Name] = &dynamicObservation{
		clientID:    c.Id,
		name:        c.Name,
		rule:        rule,
		hasBaseline: true,
		activeUntil: 9_999_999_999_999,
		activeLimit: 30,
	}
	dynamicLimits.mu.Unlock()

	raw := bulkPartialPayload(map[string]any{"ids": []uint{c.Id}, "dynamicDown": map[string]any{"enabled": false}})
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatalf("partial bulk edit failed: %v", err)
	}
	got := reload(t, db, c.Id)
	if got.DynamicDownEnabled {
		t.Fatal("dynamic policy is still enabled")
	}
	// Re-enabling later should not need the numbers retyped.
	if got.DynamicDownThresholdMbps != 100 || got.DynamicDownLimitMbps != 30 || got.DynamicDownTriggerSeconds != 60 || got.DynamicDownLimitSeconds != 600 {
		t.Fatalf("parameters were lost on disable: %+v", got)
	}

	rates, err := SyncEffectiveUserRates(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rates[c.Name]; ok {
		t.Fatalf("disabled account still has an effective cap: %+v", rates[c.Name])
	}
	if _, ok := dynamicLimits.states[c.Name]; ok {
		t.Fatal("disabled account kept its runtime observation")
	}
}

func TestBulkEditPartialInvalidRuleFailsWholeBatch(t *testing.T) {
	db := clientTestDB(t)
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	a := createClient(t, db, dynamicClient("dyn-invalid-a", rule))
	b := createClient(t, db, dynamicClient("dyn-invalid-b", rule))

	raw := bulkPartialPayload(map[string]any{
		"ids":      []uint{a.Id, b.Id},
		"maxConns": 20,
		"dynamicDown": map[string]any{
			"enabled":        true,
			"thresholdMbps":  100,
			"triggerSeconds": 60,
			"limitMbps":      100, // equal to the threshold: invalid
			"limitSeconds":   600,
		},
	})
	_, err := (&ClientService{}).Save(db, "editbulk", raw, "")
	if err == nil || !strings.Contains(err.Error(), "dynamicDownLimitMbps") {
		t.Fatalf("expected a field-specific validation error, got %v", err)
	}
	for _, id := range []uint{a.Id, b.Id} {
		got := reload(t, db, id)
		if got.MaxConns == 20 || dynamicRuleOf(&got) != rule {
			t.Fatalf("invalid batch partially applied to client %d: %+v", id, got)
		}
	}
}

func TestBulkEditArrayWithoutDynamicFieldsKeepsStoredRule(t *testing.T) {
	db := clientTestDB(t)
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	c := createClient(t, db, dynamicClient("dyn-legacy-array", rule))

	// An older caller sends the full array but has never heard of the dynamic
	// policy; the stored rule (and its running countdown state) must survive.
	raw := bulkClientPayload(map[string]any{
		"id": c.Id, "name": c.Name, "maxConns": 12,
		"config": map[string]any{}, "inbounds": []uint{}, "links": []any{},
	})
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatalf("legacy bulk edit failed: %v", err)
	}
	got := reload(t, db, c.Id)
	if got.MaxConns != 12 || dynamicRuleOf(&got) != rule {
		t.Fatalf("legacy bulk edit changed the rule: %+v", got)
	}
}

func TestSingleEditWithoutDynamicFieldsKeepsStoredRule(t *testing.T) {
	db := clientTestDB(t)
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	c := createClient(t, db, dynamicClient("dyn-legacy-single", rule))

	raw := singleClientPayload(map[string]any{
		"id": c.Id, "name": c.Name, "maxConns": 5, "desc": "legacy",
		"config": map[string]any{}, "inbounds": []uint{}, "links": []any{},
	})
	if _, err := (&ClientService{}).Save(db, "edit", raw, ""); err != nil {
		t.Fatalf("legacy edit failed: %v", err)
	}
	got := reload(t, db, c.Id)
	if got.MaxConns != 5 || got.Desc != "legacy" || dynamicRuleOf(&got) != rule {
		t.Fatalf("legacy edit changed the dynamic rule: %+v", got)
	}
}

func TestSingleEditExplicitDynamicRuleIsValidated(t *testing.T) {
	db := clientTestDB(t)
	c := createClient(t, db, &model.Client{Name: "dyn-single-invalid", Enable: true})
	raw := singleClientPayload(map[string]any{
		"id": c.Id, "name": c.Name,
		"dynamicDownEnabled":        true,
		"dynamicDownThresholdMbps":  50,
		"dynamicDownTriggerSeconds": 10,
		"dynamicDownLimitMbps":      0,
		"dynamicDownLimitSeconds":   60,
		"config":                    map[string]any{}, "inbounds": []uint{}, "links": []any{},
	})
	_, err := (&ClientService{}).Save(db, "edit", raw, "")
	if err == nil || !strings.Contains(err.Error(), "dynamicDownLimitMbps") {
		t.Fatalf("expected a field-specific error, got %v", err)
	}
	if got := reload(t, db, c.Id); got.DynamicDownEnabled {
		t.Fatal("invalid rule was persisted")
	}
}

func singleClientPayload(v map[string]any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func reloadPtr(t *testing.T, db *gorm.DB, id uint) *model.Client {
	t.Helper()
	got := reload(t, db, id)
	return &got
}
