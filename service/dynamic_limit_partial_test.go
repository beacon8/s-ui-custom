package service

import (
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
)

func TestDynamicManagerReportsOnlyChangedNames(t *testing.T) {
	rows := []dynamicClientRow{
		{ID: 1, Name: "dyn-a", DynamicDownEnabled: true, DynamicDownThresholdMbps: 100, DynamicDownTriggerSeconds: 60, DynamicDownLimitMbps: 30, DynamicDownLimitSeconds: 60},
		{ID: 2, Name: "dyn-b", DynamicDownEnabled: true, DynamicDownThresholdMbps: 100, DynamicDownTriggerSeconds: 60, DynamicDownLimitMbps: 30, DynamicDownLimitSeconds: 60},
	}
	now := int64(1_000_000)
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	if got := m.reconcileChangedLocked(rows, now); len(got) != 2 {
		t.Fatalf("initial reconcile changed = %v, want both names", got)
	}
	if got := m.reconcileChangedLocked(rows, now); len(got) != 0 {
		t.Fatalf("second reconcile changed = %v, want none", got)
	}
	if got := m.sampleChangedLocked(rows, core.UserSpeedSnapshot{
		Running: true, Instance: "core-1", SampledAt: now,
		Users: map[string]core.UserTraffic{"dyn-a": {}, "dyn-b": {}},
	}, now); len(got) != 0 {
		t.Fatalf("baseline sample changed = %v", got)
	}

	downA, downB := int64(0), int64(0)
	step := bytesForMbps(200, 10_000)
	for i := 1; i <= 6; i++ {
		downA += step
		downB += bytesForMbps(1, 10_000)
		now += 10_000
		snapshot := core.UserSpeedSnapshot{
			Running: true, Instance: "core-1", SampledAt: now,
			Users: map[string]core.UserTraffic{
				"dyn-a": {Down: downA},
				"dyn-b": {Down: downB},
			},
		}
		changed := m.sampleChangedLocked(rows, snapshot, now)
		if i < 6 {
			if len(changed) != 0 {
				t.Fatalf("tick %d changed %v too early", i, changed)
			}
			continue
		}
		if len(changed) != 1 || changed[0] != "dyn-a" {
			t.Fatalf("trigger changed = %v, want [dyn-a]", changed)
		}
	}
	rates, err := m.buildRatesLocked(rows, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := rates["dyn-a"].DownMbps; got != 30 {
		t.Fatalf("dyn-a effective = %d, want 30", got)
	}
	if _, ok := rates["dyn-b"]; ok {
		t.Fatalf("dyn-b was limited: %+v", rates["dyn-b"])
	}

	// Only the expired account is reported at its deadline.
	expiry := m.states["dyn-a"].activeUntil
	snapshot := core.UserSpeedSnapshot{
		Running: true, Instance: "core-1", SampledAt: expiry,
		Users: map[string]core.UserTraffic{
			"dyn-a": {Down: downA},
			"dyn-b": {Down: downB},
		},
	}
	changed := m.sampleChangedLocked(rows, snapshot, expiry)
	if len(changed) != 1 || changed[0] != "dyn-a" {
		t.Fatalf("expiry changed = %v, want [dyn-a]", changed)
	}
	if got := m.states["dyn-a"].activeUntil; got != 0 {
		t.Fatalf("activeUntil = %d, want 0", got)
	}
	if m.states["dyn-b"] == nil || m.states["dyn-b"].instance != "core-1" {
		t.Fatalf("dyn-b state was disturbed: %+v", m.states["dyn-b"])
	}
}

func TestDynamicReconcileReportsRemovedDisabledRenamedAndExpiry(t *testing.T) {
	rows := []dynamicClientRow{{
		ID: 1, Name: "dyn", DynamicDownEnabled: true, DynamicDownThresholdMbps: 100,
		DynamicDownTriggerSeconds: 10, DynamicDownLimitMbps: 30, DynamicDownLimitSeconds: 60,
	}}
	now := int64(1_000_000)
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	m.reconcileChangedLocked(rows, now)
	m.reconcileChangedLocked(rows, now)

	// Expiring deadline is reported and released.
	m.states["dyn"].activeUntil = now + 5000
	m.states["dyn"].activeLimit = 30
	if got := m.reconcileChangedLocked(rows, now+5000); len(got) != 1 || got[0] != "dyn" {
		t.Fatalf("expiry reconcile = %v", got)
	}
	if m.states["dyn"].activeUntil != 0 {
		t.Fatal("expired deadline not cleared")
	}

	// Rename reports both the old and the new name.
	renamed := []dynamicClientRow{{
		ID: 1, Name: "renamed", DynamicDownEnabled: true, DynamicDownThresholdMbps: 100,
		DynamicDownTriggerSeconds: 10, DynamicDownLimitMbps: 30, DynamicDownLimitSeconds: 60,
	}}
	got := m.reconcileChangedLocked(renamed, now)
	if len(got) != 2 || got[0] != "dyn" || got[1] != "renamed" {
		t.Fatalf("rename reconcile = %v", got)
	}

	// Disabling drops the observation and reports the name.
	disabled := []dynamicClientRow{{ID: 1, Name: "renamed", DynamicDownEnabled: false}}
	if got := m.reconcileChangedLocked(disabled, now); len(got) != 1 || got[0] != "renamed" {
		t.Fatalf("disable reconcile = %v", got)
	}
	if _, ok := m.states["renamed"]; ok {
		t.Fatal("disabled policy kept state")
	}
}

func TestDynamicDBQueriesAreScoped(t *testing.T) {
	db := clientTestDB(t)
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	createClient(t, db, &model.Client{Name: "fixed", Enable: true, DownMbps: 10})
	createClient(t, db, dynamicClient("dyn", rule))
	createClient(t, db, &model.Client{Name: "off", Enable: true, UpMbps: 5})

	enabled, err := loadDynamicEnabledRows(db)
	if err != nil {
		t.Fatal(err)
	}
	if len(enabled) != 1 || enabled[0].Name != "dyn" {
		t.Fatalf("enabled rows = %+v, want only dyn", enabled)
	}

	byName, err := loadDynamicRowsByNames(db, []string{"off", "missing", "dyn"})
	if err != nil {
		t.Fatal(err)
	}
	if len(byName) != 2 {
		t.Fatalf("byName rows = %+v, want off and dyn", byName)
	}
	seen := map[string]dynamicClientRow{}
	for _, row := range byName {
		seen[row.Name] = row
	}
	if seen["off"].UpMbps != 5 || seen["dyn"].DynamicDownEnabled != true {
		t.Fatalf("byName rows = %+v", seen)
	}
	if _, ok := seen["missing"]; ok {
		t.Fatal("missing row returned")
	}
}

func TestApplyChangedRatesReconcilesFreshRows(t *testing.T) {
	db := clientTestDB(t)
	prev := corePtr
	corePtr = nil
	t.Cleanup(func() { corePtr = prev })
	resetDynamicLimitState()

	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 10, LimitMbps: 30, LimitSeconds: 600}
	dyn := createClient(t, db, dynamicClient("dyn", rule))
	off := createClient(t, db, &model.Client{Name: "off", Enable: true, DownMbps: 20, DynamicDownEnabled: false})
	future := int64(9_999_999_999_999)
	dynamicLimits.mu.Lock()
	dynamicLimits.states["dyn"] = &dynamicObservation{
		clientID: dyn.Id, name: "dyn", rule: rule,
		hasBaseline: true, activeUntil: future, activeLimit: 30,
	}
	dynamicLimits.states["off"] = &dynamicObservation{
		clientID: off.Id, name: "off", rule: rule,
		hasBaseline: true, activeUntil: future, activeLimit: 5,
	}
	dynamicLimits.states["gone"] = &dynamicObservation{
		clientID: 999, name: "gone", rule: rule,
		hasBaseline: true, activeUntil: future, activeLimit: 7,
	}
	dynamicLimits.mu.Unlock()

	if err := applyChangedRates([]string{"dyn", "off", "gone", "dyn"}); err != nil {
		t.Fatal(err)
	}
	dynamicLimits.mu.Lock()
	if state := dynamicLimits.states["dyn"]; state == nil || state.activeUntil != future || state.activeLimit != 30 {
		t.Fatalf("affected active state changed unexpectedly: %+v", state)
	}
	if _, ok := dynamicLimits.states["off"]; ok {
		t.Fatal("disabled row kept a stale active state")
	}
	if _, ok := dynamicLimits.states["gone"]; ok {
		t.Fatal("deleted row kept a stale active state")
	}
	dynamicLimits.mu.Unlock()

	rates, err := SyncEffectiveUserRates(db)
	if err != nil {
		t.Fatal(err)
	}
	if got := rates["dyn"].DownMbps; got != 30 {
		t.Fatalf("dyn effective = %d, want 30", got)
	}
	if got := rates["off"].DownMbps; got != 20 {
		t.Fatalf("off effective = %d, want fixed 20", got)
	}
	if _, ok := rates["gone"]; ok {
		t.Fatal("deleted client still has an effective rate")
	}
}
