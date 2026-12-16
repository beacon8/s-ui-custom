package service

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/alireza0/s-ui/database"
	"gorm.io/gorm"
)

type resetStatsScheduler struct {
	db            *gorm.DB
	generation    uint64
	legacy        bool
	enableTraffic bool
	bucketSeconds int64
}

var currentResetStatsScheduler atomic.Pointer[resetStatsScheduler]

// BindResetStatsScheduler publishes the active scheduler's frozen stats
// options. Explicit schedulers publish a non-legacy binding so a reset cannot
// take over their tracker even before their first tick. The returned function
// retires only this binding and can run under the scheduler's lifecycle lock.
func BindResetStatsScheduler(db *gorm.DB, generation uint64, legacy, enableTraffic bool, bucketSeconds int64) func() {
	binding := &resetStatsScheduler{db, generation, legacy, enableTraffic, bucketSeconds}
	currentResetStatsScheduler.Store(binding)
	return func() { currentResetStatsScheduler.CompareAndSwap(binding, nil) }
}

// beginDefaultTrafficReset takes the legacy sample cut before any caller SQL
// transaction. Keep the returned unlock through commit or rollback and call
// it before publishing core changes. An error never transfers lock ownership.
func beginDefaultTrafficReset(db *gorm.DB) (func(), *ClientResourceError) {
	unlock, _, ce := beginDefaultTrafficResetIf(db, nil)
	return unlock, ce
}

// The read-only preflight can skip a sample for non-due ticks or a replay. A
// transaction that subsequently finds a due reset must require the cut flag.
func beginDefaultTrafficResetIf(db *gorm.DB, due func() (bool, *ClientResourceError)) (func(), bool, *ClientResourceError) {
	if db == nil {
		return nil, false, clientErr("DB_ERROR", "database is unavailable")
	}
	if due == nil {
		due = func() (bool, *ClientResourceError) { return true, nil }
	}
	unlock := lockLegacyStatsReset()
	keepLock := false
	defer func() {
		if !keepLock {
			unlock()
		}
	}()
	ready, ce := due()
	if ce != nil {
		return nil, false, ce
	}
	if !ready {
		keepLock = true
		return unlock, false, nil
	}
	if ce := checkLegacyStatsReset(); ce != nil {
		return nil, false, ce
	}
	if _, running := legacyStatsTracker(); !running {
		keepLock = true
		return unlock, true, nil
	}

	unlock()
	legacyStatsSettlementMu.Lock()
	unlock = sync.OnceFunc(legacyStatsSettlementMu.Unlock)
	ready, ce = due()
	if ce != nil {
		return nil, false, ce
	}
	if !ready {
		keepLock = true
		return unlock, false, nil
	}
	if ce := checkLegacyStatsReset(); ce != nil {
		return nil, false, ce
	}
	tracker, running := legacyStatsTracker()
	if !running {
		keepLock = true
		return unlock, true, nil
	}
	binding := currentResetStatsScheduler.Load()
	unavailable := func() *ClientResourceError {
		return clientErr("DB_BUSY", "active default traffic accounting cannot be verified; retry the reset when available")
	}
	if tracker == nil || tracker.TrafficBatchMode() || binding == nil || !binding.legacy || binding.db != db {
		return nil, false, unavailable()
	}
	if ok, _ := DatabaseSwitchFence.TryEnterNormalForGeneration(binding.generation); !ok {
		return nil, false, unavailable()
	}
	releaseSettlement := unlock
	unlock = sync.OnceFunc(func() {
		releaseSettlement()
		DatabaseSwitchFence.EndNormal()
	})
	if database.GetDB() != db || currentResetStatsScheduler.Load() != binding {
		return nil, false, unavailable()
	}
	if err := (&StatsService{}).saveStatsWindowLocked(db, tracker, binding.enableTraffic, binding.bucketSeconds, nil); err != nil {
		if errors.Is(err, errStatsCommitUnknown) {
			return nil, false, uncertainLegacyStatsResetError()
		}
		return nil, false, clientErr("DB_BUSY", "traffic could not be settled before the reset; retry after settlement succeeds")
	}
	if latest, _ := legacyStatsTracker(); latest != tracker || tracker.TrafficBatchMode() || currentResetStatsScheduler.Load() != binding {
		return nil, false, unavailable()
	}
	keepLock = true
	return unlock, true, nil
}
