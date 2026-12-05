package service

import (
	"sync"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/util/common"
	"github.com/alireza0/s-ui/util/rateconv"

	"gorm.io/gorm"
)

const (
	// MaxDynamicDownSeconds bounds both duration fields so the conversion to
	// milliseconds cannot overflow an int even on a 32-bit build.
	MaxDynamicDownSeconds = 30 * 24 * 60 * 60

	// dynamicSampleMaxGapMs is the longest interval that still counts as one
	// observation. The scheduler runs every 10 seconds; a longer gap means the
	// panel, the core or the host was interrupted, and the time we did not
	// observe must not be counted as sustained overspeed.
	dynamicSampleMaxGapMs int64 = 60_000
)

// DynamicDownRule is the persisted dynamic download policy of one client.
type DynamicDownRule struct {
	Enabled        bool
	ThresholdMbps  int
	TriggerSeconds int
	LimitMbps      int
	LimitSeconds   int
}

func dynamicRuleOf(client *model.Client) DynamicDownRule {
	return DynamicDownRule{
		Enabled:        client.DynamicDownEnabled,
		ThresholdMbps:  client.DynamicDownThresholdMbps,
		TriggerSeconds: client.DynamicDownTriggerSeconds,
		LimitMbps:      client.DynamicDownLimitMbps,
		LimitSeconds:   client.DynamicDownLimitSeconds,
	}
}

func applyDynamicRule(client *model.Client, rule DynamicDownRule) {
	client.DynamicDownEnabled = rule.Enabled
	client.DynamicDownThresholdMbps = rule.ThresholdMbps
	client.DynamicDownTriggerSeconds = rule.TriggerSeconds
	client.DynamicDownLimitMbps = rule.LimitMbps
	client.DynamicDownLimitSeconds = rule.LimitSeconds
}

// validateDynamicRule is the single validation used by the single-client and
// bulk save paths, and mirrors the client-side checks. The error names the
// exact field so the operator can correct it.
func validateDynamicRule(rule DynamicDownRule) error {
	if !rule.Enabled {
		return nil
	}
	if rule.ThresholdMbps <= 0 {
		return common.NewError("dynamicDownThresholdMbps must be a positive integer")
	}
	if int64(rule.ThresholdMbps) > rateconv.MaxMbps {
		return common.NewErrorf("dynamicDownThresholdMbps must not exceed %d", rateconv.MaxMbps)
	}
	if rule.LimitMbps <= 0 {
		return common.NewError("dynamicDownLimitMbps must be a positive integer")
	}
	if int64(rule.LimitMbps) > rateconv.MaxMbps {
		return common.NewErrorf("dynamicDownLimitMbps must not exceed %d", rateconv.MaxMbps)
	}
	if rule.LimitMbps >= rule.ThresholdMbps {
		return common.NewError("dynamicDownLimitMbps must be less than dynamicDownThresholdMbps")
	}
	if rule.TriggerSeconds <= 0 || rule.TriggerSeconds > MaxDynamicDownSeconds {
		return common.NewErrorf("dynamicDownTriggerSeconds must be between 1 and %d", MaxDynamicDownSeconds)
	}
	if rule.LimitSeconds <= 0 || rule.LimitSeconds > MaxDynamicDownSeconds {
		return common.NewErrorf("dynamicDownLimitSeconds must be between 1 and %d", MaxDynamicDownSeconds)
	}
	return nil
}

// dynamicClientRow is the subset of a client needed by the runtime limiter.
type dynamicClientRow struct {
	ID                        uint
	Name                      string
	UpMbps                    int
	DownMbps                  int
	DynamicDownEnabled        bool
	DynamicDownThresholdMbps  int
	DynamicDownTriggerSeconds int
	DynamicDownLimitMbps      int
	DynamicDownLimitSeconds   int
}

func (row dynamicClientRow) rule() DynamicDownRule {
	return DynamicDownRule{
		Enabled:        row.DynamicDownEnabled,
		ThresholdMbps:  row.DynamicDownThresholdMbps,
		TriggerSeconds: row.DynamicDownTriggerSeconds,
		LimitMbps:      row.DynamicDownLimitMbps,
		LimitSeconds:   row.DynamicDownLimitSeconds,
	}
}

// dynamicObservation is the in-memory state of one account: the sampling
// baseline, the accumulated overspeed window and, once triggered, the
// temporary cap and its deadline. It is keyed by client name, the identity the
// core uses for traffic counters, and carries the database id so a deleted
// client that is later recreated under the same name starts clean.
type dynamicObservation struct {
	clientID uint
	name     string
	rule     DynamicDownRule

	instance    string
	hasBaseline bool
	lastAt      int64
	lastDown    int64
	continuous  int64 // milliseconds above the threshold

	activeUntil int64 // unix milliseconds
	activeLimit int   // Mbps
}

type dynamicLimitManager struct {
	mu     sync.Mutex
	states map[string]*dynamicObservation
}

var dynamicLimits = &dynamicLimitManager{states: make(map[string]*dynamicObservation)}

// loadDynamicRows reads the clients whose fixed caps or dynamic policy are set.
// A disabled policy with no fixed cap is deliberately absent: its runtime state
// is stale and must be dropped.
func loadDynamicRows(db *gorm.DB) ([]dynamicClientRow, error) {
	if db == nil {
		db = database.GetDB()
	}
	var rows []dynamicClientRow
	err := db.Model(&model.Client{}).
		Select("`id`, `name`, `up_mbps`, `down_mbps`, `dynamic_down_enabled`, `dynamic_down_threshold_mbps`, `dynamic_down_trigger_seconds`, `dynamic_down_limit_mbps`, `dynamic_down_limit_seconds`").
		Where("`up_mbps` > 0 OR `down_mbps` > 0 OR `dynamic_down_enabled` = ?", true).
		Order("`id`").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// reconcileLocked drops state for deleted, renamed, disabled or materially
// changed clients, and creates a fresh observation for newly enabled ones.
// Keeping an unchanged account's state is what preserves its observation
// progress and running countdown across unrelated saves.
func (m *dynamicLimitManager) reconcileLocked(rows []dynamicClientRow, nowMs int64) bool {
	byName := make(map[string]dynamicClientRow, len(rows))
	for _, row := range rows {
		byName[row.Name] = row
	}
	changed := false
	for name, state := range m.states {
		row, ok := byName[name]
		if !ok || row.ID != state.clientID || !row.DynamicDownEnabled || row.rule() != state.rule {
			delete(m.states, name)
			changed = true
			continue
		}
		if state.activeUntil > 0 && nowMs >= state.activeUntil {
			state.activeUntil = 0
			state.activeLimit = 0
			state.hasBaseline = false
			state.continuous = 0
			changed = true
		}
	}
	for _, row := range rows {
		if !row.DynamicDownEnabled {
			continue
		}
		if _, ok := m.states[row.Name]; !ok {
			m.states[row.Name] = &dynamicObservation{
				clientID: row.ID,
				name:     row.Name,
				rule:     row.rule(),
			}
		}
	}
	return changed
}

// observeLocked folds one sample into an account's window. The interval is the
// real time between two snapshots, never an assumed 10 seconds. onTrigger is
// returned so the caller can apply the effective rate map once per tick.
func (m *dynamicLimitManager) observeLocked(state *dynamicObservation, instance string, down, sampledAtMs int64) bool {
	// A new core instance, a count that went backwards or a missed sampling
	// window makes the old baseline meaningless.
	if !state.hasBaseline || state.instance != instance || down < state.lastDown ||
		sampledAtMs <= state.lastAt || sampledAtMs-state.lastAt > dynamicSampleMaxGapMs {
		// Missing observations are not evidence of sustained overspeed: the
		// accumulated window always restarts with the new baseline.
		state.continuous = 0
		state.instance = instance
		state.hasBaseline = true
		state.lastAt = sampledAtMs
		state.lastDown = down
		return false
	}

	interval := sampledAtMs - state.lastAt
	delta := down - state.lastDown
	state.lastAt = sampledAtMs
	state.lastDown = down
	if interval <= 0 {
		return false
	}
	mbps := float64(delta) * 8 / (float64(interval) / 1000) / 1_000_000
	if mbps > float64(state.rule.ThresholdMbps) {
		state.continuous += interval
		if state.continuous >= int64(state.rule.TriggerSeconds)*1000 {
			state.activeUntil = sampledAtMs + int64(state.rule.LimitSeconds)*1000
			state.activeLimit = state.rule.LimitMbps
			state.continuous = 0
			return true
		}
		return false
	}
	state.continuous = 0
	return false
}

// sampleLocked updates every enabled account from one tracker snapshot. A
// running limit is never extended or removed early: it is only carried forward
// until its deadline, and expiry clears the observation window.
func (m *dynamicLimitManager) sampleLocked(rows []dynamicClientRow, snapshot core.UserSpeedSnapshot, nowMs int64) bool {
	changed := false
	for _, row := range rows {
		if !row.DynamicDownEnabled {
			continue
		}
		state := m.states[row.Name]
		if state == nil {
			continue
		}
		down := snapshot.Users[row.Name].Down
		if state.activeUntil > 0 {
			if nowMs >= state.activeUntil {
				state.activeUntil = 0
				state.activeLimit = 0
				state.hasBaseline = false
				state.continuous = 0
				changed = true
				continue
			}
			// Keep the baseline moving while limited, so the first interval
			// after expiry starts from a fresh observation.
			state.instance = snapshot.Instance
			state.hasBaseline = true
			state.lastAt = nowMs
			state.lastDown = down
			continue
		}
		if m.observeLocked(state, snapshot.Instance, down, nowMs) {
			changed = true
		}
	}
	return changed
}

// buildRatesLocked produces the complete per-user rate map that is pushed to
// the core. It always contains every client with a fixed cap, so a dynamic
// trigger for one account cannot drop the limits of all the others.
func (m *dynamicLimitManager) buildRatesLocked(rows []dynamicClientRow, nowMs int64) (map[string]core.UserRate, error) {
	rates := make(map[string]core.UserRate, len(rows))
	for _, row := range rows {
		if int64(row.UpMbps) > rateconv.MaxMbps || int64(row.DownMbps) > rateconv.MaxMbps {
			return nil, common.NewErrorf("client %q rate exceeds the maximum of %d Mbps", row.Name, rateconv.MaxMbps)
		}
		down := row.DownMbps
		if state := m.states[row.Name]; state != nil && state.activeUntil > nowMs && state.activeLimit > 0 {
			if down == 0 || state.activeLimit < down {
				down = state.activeLimit
			}
		}
		if row.UpMbps > 0 || down > 0 {
			rates[row.Name] = core.UserRate{UpMbps: row.UpMbps, DownMbps: down}
		}
	}
	return rates, nil
}

// sync reconciles the runtime state with the database and returns the complete
// effective rate map. It is called after every client save and by the 10-second
// sampler.
func (m *dynamicLimitManager) sync(db *gorm.DB) (map[string]core.UserRate, error) {
	rows, err := loadDynamicRows(db)
	if err != nil {
		return nil, err
	}
	nowMs := time.Now().UnixMilli()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reconcileLocked(rows, nowMs)
	return m.buildRatesLocked(rows, nowMs)
}

// SyncEffectiveUserRates loads fixed caps and overlays any running dynamic
// limit. The result is a full replacement for the tracker's rate map.
func SyncEffectiveUserRates(db *gorm.DB) (map[string]core.UserRate, error) {
	return dynamicLimits.sync(db)
}

// DynamicDownStatus reports the running temporary cap of one account. It also
// clears a deadline that passed without a tick, so a long panel pause cannot
// leave a stale "limited" badge.
func DynamicDownStatus(name string, clientID uint, nowMs int64) (active bool, limitMbps int, remainingSeconds int64) {
	dynamicLimits.mu.Lock()
	defer dynamicLimits.mu.Unlock()
	state := dynamicLimits.states[name]
	if state == nil || (clientID > 0 && state.clientID != clientID) {
		return false, 0, 0
	}
	if state.activeUntil > 0 && nowMs >= state.activeUntil {
		state.activeUntil = 0
		state.activeLimit = 0
		state.hasBaseline = false
		state.continuous = 0
		return false, 0, 0
	}
	if state.activeUntil <= nowMs {
		return false, 0, 0
	}
	remaining := (state.activeUntil - nowMs + 999) / 1000
	return true, state.activeLimit, remaining
}

// RunDynamicLimitTick samples every account with a dynamic policy in one
// read-only tracker snapshot and applies the resulting effective limits. It
// never drains counters and therefore keeps working when historical traffic
// storage is disabled.
func RunDynamicLimitTick() error {
	if corePtr == nil {
		return nil
	}
	rows, err := loadDynamicRows(database.GetDB())
	if err != nil {
		return err
	}
	nowMs := time.Now().UnixMilli()

	dynamicLimits.mu.Lock()
	changed := dynamicLimits.reconcileLocked(rows, nowMs)
	enabled := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.DynamicDownEnabled {
			enabled = append(enabled, row.Name)
		}
	}
	dynamicLimits.mu.Unlock()

	if len(enabled) == 0 {
		if changed {
			return applyEffectiveRates()
		}
		return nil
	}

	if !corePtr.IsRunning() {
		// No observations while the core is down; deadlines still advance.
		if changed {
			return applyEffectiveRates()
		}
		return nil
	}

	snapshot := (&StatsService{}).GetUserRates(enabled)
	if !snapshot.Running {
		return nil
	}

	sampleNow := snapshot.SampledAt
	if sampleNow <= 0 {
		sampleNow = nowMs
	}
	dynamicLimits.mu.Lock()
	if dynamicLimits.sampleLocked(rows, snapshot, sampleNow) {
		changed = true
	}
	dynamicLimits.mu.Unlock()
	if !changed {
		return nil
	}
	return applyEffectiveRates()
}

// applyEffectiveRates reloads the clients and pushes the complete map after a
// state change (trigger, expiry, disable). Reloading matters: a save committed
// between this tick's first query and the push must not be overwritten with
// the pre-save fixed caps.
func applyEffectiveRates() error {
	rates, err := SyncEffectiveUserRates(database.GetDB())
	if err != nil {
		return err
	}
	corePtr.SetUserRates(rates)
	return nil
}

// enrichClientRuntime fills the read-only limit fields returned by the client
// list and edit endpoints.
func enrichClientRuntime(clients []model.Client) {
	nowMs := time.Now().UnixMilli()
	for i := range clients {
		client := &clients[i]
		client.DynamicDownActive = false
		client.DynamicDownRemaining = 0
		client.EffectiveDownMbps = client.DownMbps
		active, limit, remaining := DynamicDownStatus(client.Name, client.Id, nowMs)
		if !active {
			continue
		}
		client.DynamicDownActive = true
		client.DynamicDownRemaining = remaining
		if client.DownMbps == 0 || limit < client.DownMbps {
			client.EffectiveDownMbps = limit
		}
	}
}
