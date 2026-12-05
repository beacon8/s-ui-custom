package service

import (
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
)

func dynamicRows(rule DynamicDownRule) []dynamicClientRow {
	return []dynamicClientRow{{
		ID:                        1,
		Name:                      "dyn",
		DynamicDownEnabled:        rule.Enabled,
		DynamicDownThresholdMbps:  rule.ThresholdMbps,
		DynamicDownTriggerSeconds: rule.TriggerSeconds,
		DynamicDownLimitMbps:      rule.LimitMbps,
		DynamicDownLimitSeconds:   rule.LimitSeconds,
	}}
}

func dynamicSnapshot(instance string, down, at int64) core.UserSpeedSnapshot {
	return core.UserSpeedSnapshot{
		Running:   true,
		Instance:  instance,
		SampledAt: at,
		Users:     map[string]core.UserTraffic{"dyn": {Down: down}},
	}
}

// bytesForMbps returns the byte delta that, observed over intervalMs, is
// exactly the requested average speed.
func bytesForMbps(mbps float64, intervalMs int64) int64 {
	return int64(mbps * 1_000_000 / 8 * (float64(intervalMs) / 1000))
}

func newTestDynamicManager(rule DynamicDownRule, now int64) (*dynamicLimitManager, []dynamicClientRow) {
	rows := dynamicRows(rule)
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	m.reconcileLocked(rows, now)
	return m, rows
}

func TestDynamicLimitTriggersAfterSustainedAggregateSpeed(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	m, rows := newTestDynamicManager(rule, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)

	// Two connections together push 120 Mbps; the snapshot is already the
	// per-account aggregate the tracker exposes.
	down := int64(0)
	activatedAt := int64(0)
	for i := 1; i <= 6; i++ {
		down += bytesForMbps(120, 10_000)
		now += 10_000
		if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
			activatedAt = now
		}
	}
	if activatedAt != now {
		t.Fatalf("not triggered after 60s of 120 Mbps (activatedAt=%d now=%d)", activatedAt, now)
	}
	rates, err := m.buildRatesLocked(rows, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := rates["dyn"].DownMbps; got != 30 {
		t.Fatalf("effective download = %d, want 30", got)
	}
}

func TestDynamicLimitExactThresholdDoesNotAccumulate(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	m, rows := newTestDynamicManager(rule, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
	down := int64(0)
	for i := 1; i <= 12; i++ {
		// Exactly 100 Mbps: the trigger is strictly greater than the threshold.
		down += bytesForMbps(100, 10_000)
		now += 10_000
		if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
			t.Fatalf("triggered on an interval equal to the threshold")
		}
	}
}

func TestDynamicLimitDropResetsContinuousWindow(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	m, rows := newTestDynamicManager(rule, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
	down := int64(0)
	for i := 0; i < 5; i++ {
		down += bytesForMbps(200, 10_000)
		now += 10_000
		if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
			t.Fatal("triggered too early")
		}
	}
	// One interval at 50 Mbps clears the accumulated 50 seconds.
	down += bytesForMbps(50, 10_000)
	now += 10_000
	if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
		t.Fatal("triggered after a drop")
	}
	// It now needs a full 60 seconds again.
	for i := 1; i <= 5; i++ {
		down += bytesForMbps(200, 10_000)
		now += 10_000
		if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
			t.Fatalf("triggered after only %d seconds of the new window", i*10)
		}
	}
	down += bytesForMbps(200, 10_000)
	now += 10_000
	if !m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
		t.Fatal("did not trigger after a full new window")
	}
}

func TestDynamicLimitUsesActualInterval(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 30, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	m, rows := newTestDynamicManager(rule, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
	// Three 20-second intervals, not the nominal 10 seconds. Each delta is
	// exactly 100 Mbps over the real interval: an implementation that assumed
	// 10 seconds would see 200 Mbps and trigger.
	down := int64(0)
	for i := 0; i < 3; i++ {
		down += bytesForMbps(100, 20_000)
		now += 20_000
		if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
			t.Fatalf("triggered on a misread interval")
		}
	}
}

func TestDynamicLimitResetsOnInstanceChangeGapAndRegression(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	for _, tc := range []struct {
		name string
		step func(m *dynamicLimitManager, rows []dynamicClientRow, now int64, down int64) (int64, int64)
	}{
		{
			name: "instance",
			step: func(m *dynamicLimitManager, rows []dynamicClientRow, now int64, down int64) (int64, int64) {
				return down, now + 10_000
			},
		},
		{
			name: "gap",
			step: func(m *dynamicLimitManager, rows []dynamicClientRow, now int64, down int64) (int64, int64) {
				return down + bytesForMbps(500, 70_000), now + 70_000
			},
		},
		{
			name: "regression",
			step: func(m *dynamicLimitManager, rows []dynamicClientRow, now int64, down int64) (int64, int64) {
				return down / 2, now + 10_000
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := int64(1_000_000)
			m, rows := newTestDynamicManager(rule, now)
			m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
			down := int64(0)
			for i := 0; i < 5; i++ {
				down += bytesForMbps(200, 10_000)
				now += 10_000
				if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
					t.Fatal("triggered too early")
				}
			}
			down, now = tc.step(m, rows, now, down)
			instance := "core-1"
			if tc.name == "instance" {
				instance = "core-2"
			}
			m.sampleLocked(rows, dynamicSnapshot(instance, down, now), now)
			// The window restarted, so five more 10s intervals must not trigger.
			for i := 0; i < 5; i++ {
				down += bytesForMbps(200, 10_000)
				now += 10_000
				if m.sampleLocked(rows, dynamicSnapshot(instance, down, now), now) {
					t.Fatalf("triggered without a fresh full window")
				}
			}
		})
	}
}

func TestDynamicLimitExpiryRestoresFixedAndAllowsRetrigger(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 10, LimitMbps: 30, LimitSeconds: 60}
	now := int64(1_000_000)
	rows := dynamicRows(rule)
	rows[0].DownMbps = 20 // fixed cap lower than the dynamic one
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	m.reconcileLocked(rows, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)

	down := int64(0)
	down += bytesForMbps(200, 10_000)
	now += 10_000
	if !m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
		t.Fatal("did not trigger")
	}
	rates, _ := m.buildRatesLocked(rows, now)
	if got := rates["dyn"].DownMbps; got != 20 {
		t.Fatalf("smaller fixed cap must win: got %d", got)
	}

	// While limited, no re-trigger and no early release even when speed drops.
	down += bytesForMbps(1, 10_000)
	now += 10_000
	if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
		t.Fatal("re-triggered while a limit is running")
	}
	if !m.states["dyn"].hasBaseline {
		t.Fatal("active limit disappeared early")
	}

	// At the deadline the cap is released and the fixed value is restored.
	now = m.states["dyn"].activeUntil
	m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now)
	if m.states["dyn"].activeUntil != 0 {
		t.Fatal("temporary limit was not released at its deadline")
	}
	rates, _ = m.buildRatesLocked(rows, now)
	if got := rates["dyn"].DownMbps; got != 20 {
		t.Fatalf("after expiry effective = %d, want fixed 20", got)
	}
	// The next window starts from the expiry sample and needs the full time.
	for i := 0; i < 1; i++ {
		down += bytesForMbps(200, 10_000)
		now += 10_000
		if m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
			t.Fatal("retriggered without a fresh window")
		}
	}
	down += bytesForMbps(200, 10_000)
	now += 10_000
	if !m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
		t.Fatal("did not retrigger after a fresh full window")
	}
}

func TestDynamicLimitRuleChangeRebuildsState(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 10, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	rows := dynamicRows(rule)
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	m.reconcileLocked(rows, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
	down := int64(0)
	down += bytesForMbps(200, 10_000)
	now += 10_000
	if !m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now) {
		t.Fatal("did not trigger")
	}

	// Materially changing the policy clears the running cap.
	rows[0].DynamicDownLimitMbps = 40
	if !m.reconcileLocked(rows, now) {
		t.Fatal("rule change did not report a state change")
	}
	rates, _ := m.buildRatesLocked(rows, now)
	if _, ok := rates["dyn"]; ok {
		t.Fatalf("old temporary cap survived the rule change: %+v", rates)
	}
	// A following save with the same rule keeps the new state (no repeat reset).
	if m.reconcileLocked(rows, now) {
		t.Fatal("unchanged rule reset the state again")
	}
}

func TestDynamicLimitDeleteAndRecreateNameStartsClean(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 10, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	rows := dynamicRows(rule)
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	m.reconcileLocked(rows, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
	down := int64(0)
	down += bytesForMbps(200, 10_000)
	now += 10_000
	m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now)
	if m.states["dyn"] == nil || m.states["dyn"].activeUntil == 0 {
		t.Fatal("expected an active limit")
	}

	recreated := dynamicRows(rule)
	recreated[0].ID = 2 // same name, new row
	m.reconcileLocked(recreated, now)
	if state := m.states["dyn"]; state == nil {
		t.Fatal("new client lost its fresh state")
	} else if state.activeUntil != 0 || state.hasBaseline {
		t.Fatalf("new client inherited the old limit: %+v", state)
	}
}

func TestValidateDynamicRuleFields(t *testing.T) {
	base := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 60, LimitMbps: 30, LimitSeconds: 600}
	if err := validateDynamicRule(base); err != nil {
		t.Fatalf("valid rule rejected: %v", err)
	}
	for _, tc := range []struct {
		name string
		rule DynamicDownRule
		want string
	}{
		{"threshold", func() DynamicDownRule { r := base; r.ThresholdMbps = 0; return r }(), "dynamicDownThresholdMbps"},
		{"limit", func() DynamicDownRule { r := base; r.LimitMbps = 0; return r }(), "dynamicDownLimitMbps"},
		{"order", func() DynamicDownRule { r := base; r.LimitMbps = 100; return r }(), "dynamicDownLimitMbps"},
		{"trigger", func() DynamicDownRule { r := base; r.TriggerSeconds = 0; return r }(), "dynamicDownTriggerSeconds"},
		{"duration", func() DynamicDownRule { r := base; r.LimitSeconds = MaxDynamicDownSeconds + 1; return r }(), "dynamicDownLimitSeconds"},
	} {
		err := validateDynamicRule(tc.rule)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: error = %v, want mention of %s", tc.name, err, tc.want)
		}
	}
	// Disabled policies are not validated: the values may be leftovers.
	disabled := DynamicDownRule{Enabled: false}
	if err := validateDynamicRule(disabled); err != nil {
		t.Fatalf("disabled rule rejected: %v", err)
	}
}

func TestDynamicLimitRenameDropsOldState(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 10, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	rows := dynamicRows(rule)
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	m.reconcileLocked(rows, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
	down := int64(0)
	down += bytesForMbps(200, 10_000)
	now += 10_000
	m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now)

	renamed := dynamicRows(rule)
	renamed[0].Name = "renamed"
	m.reconcileLocked(renamed, now)
	if _, ok := m.states["dyn"]; ok {
		t.Fatal("old name kept its limit after a rename")
	}
	state := m.states["renamed"]
	if state == nil || state.activeUntil != 0 || state.hasBaseline {
		t.Fatalf("renamed client did not start clean: %+v", state)
	}
}

func TestDynamicLimitActiveWindowUsesNewFixedCapImmediately(t *testing.T) {
	rule := DynamicDownRule{Enabled: true, ThresholdMbps: 100, TriggerSeconds: 10, LimitMbps: 30, LimitSeconds: 600}
	now := int64(1_000_000)
	rows := dynamicRows(rule)
	m := &dynamicLimitManager{states: make(map[string]*dynamicObservation)}
	m.reconcileLocked(rows, now)
	m.sampleLocked(rows, dynamicSnapshot("core-1", 0, now), now)
	down := int64(0)
	down += bytesForMbps(200, 10_000)
	now += 10_000
	m.sampleLocked(rows, dynamicSnapshot("core-1", down, now), now)

	// The administrator lowers the fixed cap without touching the policy.
	rows[0].DownMbps = 20
	if m.reconcileLocked(rows, now) {
		t.Fatal("an unrelated fixed-rate change reset the observation")
	}
	rates, _ := m.buildRatesLocked(rows, now)
	if got := rates["dyn"].DownMbps; got != 20 {
		t.Fatalf("running window ignored the new fixed cap: %d", got)
	}
	// Raising the fixed cap above the dynamic one still applies the dynamic one.
	rows[0].DownMbps = 40
	rates, _ = m.buildRatesLocked(rows, now)
	if got := rates["dyn"].DownMbps; got != 30 {
		t.Fatalf("dynamic cap should win below fixed: %d", got)
	}
}
