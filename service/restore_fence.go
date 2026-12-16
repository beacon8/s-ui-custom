package service

import "sync"

// DatabaseSwitchBusyMessage is returned to a caller that cannot enter because
// another database replacement or exclusive operation is already active.
const (
	DatabaseSwitchBusyMessage            = "another database operation is in progress"
	DatabaseSwitchStaleGenerationMessage = "database generation was replaced; task rejected"
)

// DatabaseSwitchFenceState is the single process-local read/write admission
// shared by the API database replacement actions (restoreConfirm/importdb),
// subscription request routes and future cron entry points. Normal requests
// take a shared slot; a database switch takes an exclusive slot without
// waiting. Once an outcome is uncertain or quarantined, every normal and
// switch entry stays rejected until an operator verifies/restarts the process.
type DatabaseSwitchFenceState struct {
	mu             sync.Mutex
	active         int
	switching      bool
	blocked        bool
	blockedMessage string
	generation     uint64
}

// DatabaseSwitchFence is the only process-local fence instance. Do not add a
// second mutex: API, subscriptions and cron must observe the same counters.
var DatabaseSwitchFence = &DatabaseSwitchFenceState{}

// TryEnterNormal takes a shared slot. It never waits: it fails fast while a
// switch is active or the fence is quarantined. Callers must call EndNormal
// (typically via defer) after the protected database work, including panics.
func (f *DatabaseSwitchFenceState) TryEnterNormal() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blocked {
		return false, f.blockedMessage
	}
	if f.switching {
		return false, DatabaseSwitchBusyMessage
	}
	f.active++
	return true, ""
}

// EndNormal releases one shared slot. A stray extra call cannot underflow.
func (f *DatabaseSwitchFenceState) EndNormal() {
	f.mu.Lock()
	if f.active > 0 {
		f.active--
	}
	f.mu.Unlock()
}

// CaptureGeneration returns the current database generation for a caller that
// is about to bind long-lived work (currently CronJob.Start). It fails fast
// while a switch is exclusive or the fence is quarantined, so new work is
// never bound to a generation that is being replaced or unverified.
func (f *DatabaseSwitchFenceState) CaptureGeneration() (uint64, bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blocked {
		return 0, false, f.blockedMessage
	}
	if f.switching {
		return 0, false, DatabaseSwitchBusyMessage
	}
	return f.generation, true, ""
}

// TryEnterNormalForGeneration takes a shared slot only if generation is still
// the current database generation. A task bound to a replaced database is
// rejected before it can query the new database or consume old traffic.
func (f *DatabaseSwitchFenceState) TryEnterNormalForGeneration(generation uint64) (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blocked {
		return false, f.blockedMessage
	}
	if f.switching {
		return false, DatabaseSwitchBusyMessage
	}
	if generation != f.generation {
		return false, DatabaseSwitchStaleGenerationMessage
	}
	f.active++
	return true, ""
}

// InvalidateGeneration advances the generation after the live database has
// been replaced (or may have been replaced). Callers invoke it inside the
// exclusive switch section so every task bound to the previous generation is
// rejected even after the exclusive slot is released and before restart.
func (f *DatabaseSwitchFenceState) InvalidateGeneration() {
	f.mu.Lock()
	f.generation++
	f.mu.Unlock()
}

// TryEnterSwitch takes the exclusive slot. It never waits: it fails busy while
// any normal request is in flight or another switch is active, and returns the
// quarantine message once blocked.
func (f *DatabaseSwitchFenceState) TryEnterSwitch() (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blocked {
		return false, f.blockedMessage
	}
	if f.switching || f.active > 0 {
		return false, DatabaseSwitchBusyMessage
	}
	f.switching = true
	return true, ""
}

// EndSwitch releases the exclusive slot. Callers must invoke it via defer so a
// failed or panicking switch cannot leave the fence permanently exclusive.
func (f *DatabaseSwitchFenceState) EndSwitch() {
	f.mu.Lock()
	f.switching = false
	f.mu.Unlock()
}

// Block quarantines the fence until process restart/manual verification. A
// non-empty message is returned to API callers; subscription routes never echo
// it to clients.
func (f *DatabaseSwitchFenceState) Block(message string) {
	f.mu.Lock()
	f.blocked = true
	if message != "" {
		f.blockedMessage = message
	}
	f.mu.Unlock()
}

// ResetForTest clears process-local state only. It is never called by
// production request paths.
func (f *DatabaseSwitchFenceState) ResetForTest() {
	f.mu.Lock()
	f.active = 0
	f.switching = false
	f.blocked = false
	f.blockedMessage = ""
	f.generation = 0
	f.mu.Unlock()
}
