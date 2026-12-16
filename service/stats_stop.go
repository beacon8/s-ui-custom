package service

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"gorm.io/gorm"
)

// DefaultTrafficStop owns the final legacy window of one started scheduler.
// Its options outlive retirement of the scheduler's reset binding.
type DefaultTrafficStop struct {
	db            *gorm.DB
	generation    uint64
	enableTraffic bool
	bucketSeconds int64
	finished      bool // guarded by lifecycleMu
}

// defaultTrafficSwitchProof is a one-shot handover mark recorded only when a
// default database switch admitted under the exclusive fence actually replaced
// the database and advanced the generation. It lets the old default scheduler
// owner retire without sampling or writing old traffic to the new database.
type defaultTrafficSwitchProof struct {
	fromGeneration uint64
	db             *gorm.DB
	core           *core.Core
}

var defaultTrafficSwitchProofState *defaultTrafficSwitchProof // guarded by lifecycleMu

// The owner remains reachable while cron is stopping, after its reset
// binding has been retired but before APP has finished the final stop.
var scheduledDefaultTrafficStop atomic.Pointer[DefaultTrafficStop]

func (s *DefaultTrafficStop) BindScheduler() func() {
	scheduledDefaultTrafficStop.Store(s)
	return BindResetStatsScheduler(s.db, s.generation, true, s.enableTraffic, s.bucketSeconds)
}

func (s *DefaultTrafficStop) RetireScheduler() {
	scheduledDefaultTrafficStop.CompareAndSwap(s, nil)
}

// recordDefaultTrafficSwitchHandover runs from BeginLegacyStatsDatabaseSwitch's
// release while lifecycleMu, legacyStatsSettlementMu and the exclusive switch
// fence are still held. Only an unblocked completed replacement that advanced
// the generation by exactly one and left the legacy queue and old core clean
// publishes a proof; failures and abandoned switches leave none behind.
func recordDefaultTrafficSwitchHandover(fromGeneration uint64, oldDB *gorm.DB) {
	fence := DatabaseSwitchFence
	fence.mu.Lock()
	completed := fence.switching && !fence.blocked && fence.generation == fromGeneration+1
	fence.mu.Unlock()
	if !completed || oldDB == nil {
		return
	}
	if binding := currentResetStatsScheduler.Load(); binding != nil && !binding.legacy {
		return
	}
	if CheckLegacyStatsBeforeDatabaseSwitch() != nil {
		return
	}
	if trafficCycleStopBlockedForCurrentCore() != nil {
		return
	}
	if corePtr != nil && (corePtr.IsRunning() || corePtr.GetInstance() != nil) {
		return
	}
	defaultTrafficSwitchProofState = &defaultTrafficSwitchProof{fromGeneration: fromGeneration, db: oldDB, core: corePtr}
}

func NewDefaultTrafficStop(db *gorm.DB, generation uint64, enableTraffic bool, bucketSeconds int64) *DefaultTrafficStop {
	return &DefaultTrafficStop{db: db, generation: generation, enableTraffic: enableTraffic, bucketSeconds: bucketSeconds}
}

// StopCore is entered after the APP has stopped its scheduler and listeners.
// The bool permits retry through the same APP and frozen target only.
func (s *DefaultTrafficStop) StopCore(ctx context.Context, cfg *ConfigService, appCore *core.Core) (bool, error) {
	if ctx == nil {
		return false, errors.New("default traffic stop requires a context")
	}
	if _, ok := ctx.Deadline(); !ok {
		return false, errors.New("default traffic stop requires a deadline")
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		return reason == DatabaseSwitchBusyMessage, fmt.Errorf("default traffic stop target unavailable: %s", reason)
	}
	if generation != s.generation && generation != s.generation+1 {
		return false, fmt.Errorf("default traffic stop target unavailable: %s", DatabaseSwitchStaleGenerationMessage)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormalForGeneration(generation); !ok {
		return reason == DatabaseSwitchBusyMessage, fmt.Errorf("default traffic stop target unavailable: %s", reason)
	}
	defer DatabaseSwitchFence.EndNormal()
	if !lifecycleMu.TryLock() {
		return true, fmt.Errorf("%w: core lifecycle transition in progress", ErrTrafficCycleLifecycleUnproven)
	}
	defer lifecycleMu.Unlock()
	if s.finished {
		return false, nil
	}
	if appCore == nil || appCore != corePtr {
		return false, fmt.Errorf("%w: default traffic stop core changed", ErrTrafficTargetMismatch)
	}
	if currentResetStatsScheduler.Load() != nil {
		return false, fmt.Errorf("%w: a traffic scheduler is still bound", ErrTrafficCycleLifecycleUnproven)
	}
	if !legacyStatsSettlementMu.TryLock() {
		return true, errors.New("default traffic settlement is busy")
	}
	defer legacyStatsSettlementMu.Unlock()
	if err := ctx.Err(); err != nil {
		return true, err
	}

	if generation != s.generation {
		proof := defaultTrafficSwitchProofState
		if proof == nil || proof.fromGeneration != s.generation || proof.db != s.db || proof.core != appCore {
			return false, fmt.Errorf("%w: default traffic stop has no matching proof of settlement before database replacement", ErrTrafficTargetMismatch)
		}
		if appCore.IsRunning() || appCore.GetInstance() != nil || trafficCycleStopBlockedForCurrentCore() != nil {
			return false, fmt.Errorf("%w: old core or traffic settlement is not confirmed stopped", ErrTrafficCycleLifecycleUnproven)
		}
		if err := CheckLegacyStatsBeforeDatabaseSwitch(); err != nil {
			return false, err
		}
		s.finished = true
		defaultTrafficSwitchProofState = nil
		return false, nil
	}
	if s.targetChanged() {
		return false, fmt.Errorf("%w: default traffic stop source changed", ErrTrafficTargetMismatch)
	}
	return s.stopAndSettleLocked(ctx, cfg, appCore)
}

// StopCoreForRestartLocked performs the same default final settlement for a
// panel-triggered core restart while the default scheduler binding is still
// active. The caller must already hold lifecycleMu. Only the exact frozen
// legacy scheduler options and database generation are accepted; explicit or
// mismatched scheduler bindings fall back to the caller's plain stop.
func (s *DefaultTrafficStop) StopCoreForRestartLocked(ctx context.Context, cfg *ConfigService, appCore *core.Core) (bool, error) {
	if ctx == nil {
		return false, errors.New("default traffic stop requires a context")
	}
	if _, ok := ctx.Deadline(); !ok {
		return false, errors.New("default traffic stop requires a deadline")
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		return reason == DatabaseSwitchBusyMessage, fmt.Errorf("default traffic stop target unavailable: %s", reason)
	}
	if generation != s.generation {
		return false, fmt.Errorf("default traffic stop target unavailable: %s", DatabaseSwitchStaleGenerationMessage)
	}
	if ok, reason := DatabaseSwitchFence.TryEnterNormalForGeneration(generation); !ok {
		return reason == DatabaseSwitchBusyMessage, fmt.Errorf("default traffic stop target unavailable: %s", reason)
	}
	defer DatabaseSwitchFence.EndNormal()
	if s.finished {
		return false, nil
	}
	if appCore == nil || appCore != corePtr {
		return false, fmt.Errorf("%w: default traffic stop core changed", ErrTrafficTargetMismatch)
	}
	if !legacyStatsSettlementMu.TryLock() {
		return true, errors.New("default traffic settlement is busy")
	}
	defer legacyStatsSettlementMu.Unlock()
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if s.targetChanged() {
		return false, fmt.Errorf("%w: default traffic stop source changed", ErrTrafficTargetMismatch)
	}
	if binding := currentResetStatsScheduler.Load(); binding != nil {
		if !binding.legacy || binding.db != s.db || binding.generation != s.generation ||
			binding.enableTraffic != s.enableTraffic || binding.bucketSeconds != s.bucketSeconds {
			return false, fmt.Errorf("%w: a non-default traffic scheduler is still bound", ErrTrafficCycleLifecycleUnproven)
		}
	}
	return s.stopAndSettleLocked(ctx, cfg, appCore)
}

func (s *DefaultTrafficStop) stopAndSettleLocked(ctx context.Context, cfg *ConfigService, appCore *core.Core) (bool, error) {
	block := trafficCycleStopBlockedForCurrentCore()
	if block == nil {
		box := appCore.GetInstance()
		if box == nil && !appCore.IsRunning() {
			s.finished = true
			return false, nil
		}
		if box == nil || !appCore.IsRunning() {
			return false, fmt.Errorf("%w: running core instance is inconsistent", ErrTrafficCycleLifecycleUnproven)
		}
		tracker := box.SessionTracker()
		if tracker == nil || tracker.TrafficBatchMode() {
			return false, fmt.Errorf("%w: default traffic tracker is unavailable", ErrTrafficCycleLifecycleUnproven)
		}
		block = publishTrafficStopBlock(&trafficCycleStopBlockState{
			core: appCore, defaultOwner: s, db: s.db, tracker: tracker,
			instance: tracker.UserRuntimeSnapshot(nil).Instance,
		}, false, nil)
		tracker.SealTrafficDrain()
		if err := cfg.stopCoreLockedForTrafficCycle(); err != nil {
			publishTrafficStopBlock(block, false, err)
			return false, err
		}
		if appCore.IsRunning() || appCore.GetInstance() != nil {
			return false, fmt.Errorf("%w: old core did not detach", ErrTrafficCycleLifecycleUnproven)
		}
		block = publishTrafficStopBlock(block, true, nil)
	} else if block.defaultOwner != s || !block.stopConfirmed || appCore.IsRunning() || appCore.GetInstance() != nil {
		return false, fmt.Errorf("%w: default traffic stop ownership or detachment is unconfirmed", ErrTrafficCycleLifecycleUnproven)
	}

	if err := statsCommitBarrier(); err != nil {
		return false, err
	}
	if _, err := block.tracker.WaitTrafficDrain(ctx); err != nil {
		return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded), err
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if s.targetChanged() || block.db != s.db || block.tracker.TrafficBatchMode() {
		return false, fmt.Errorf("%w: default traffic final target or tracker changed", ErrTrafficTargetMismatch)
	}
	if err := (&StatsService{}).saveStatsWindowLocked(block.db, block.tracker, s.enableTraffic, s.bucketSeconds, ctx); err != nil {
		return !errors.Is(err, errStatsCommitUnknown), err
	}
	s.finished = true
	trafficCycleStopBlock.CompareAndSwap(block, nil)
	return false, nil
}

func (s *DefaultTrafficStop) targetChanged() bool {
	generation, ok, _ := DatabaseSwitchFence.CaptureGeneration()
	return !ok || generation != s.generation || s.db == nil || database.GetDB() != s.db
}

const defaultCoreRestartSettlementBudget = 30 * time.Second

// stopCoreForDefaultRestartLocked stops the running core and settles its
// default legacy tracker against the original database/generation before a
// panel restart builds a new generation. The caller holds lifecycleMu.
func (s *ConfigService) stopCoreForDefaultRestartLocked() error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultCoreRestartSettlementBudget)
	defer cancel()
	if s == nil {
		s = &ConfigService{}
	}
	if block := trafficCycleStopBlockedForCurrentCore(); block != nil {
		if block.defaultOwner == nil {
			return trafficCycleStartBlockedError()
		}
		if _, err := block.defaultOwner.StopCoreForRestartLocked(ctx, s, corePtr); err != nil {
			return err
		}
		return nil
	}
	if corePtr == nil {
		return nil
	}
	binding := currentResetStatsScheduler.Load()
	if binding != nil && binding.legacy && binding.db != nil && binding.db == database.GetDB() {
		generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
		if !ok {
			return fmt.Errorf("default traffic stop target unavailable: %s", reason)
		}
		if binding.generation != generation {
			return fmt.Errorf("%w: default traffic scheduler generation is stale", ErrTrafficTargetMismatch)
		}
		box := corePtr.GetInstance()
		if corePtr.IsRunning() && box != nil {
			tracker := box.SessionTracker()
			if tracker != nil && !tracker.TrafficBatchMode() {
				owner := NewDefaultTrafficStop(binding.db, binding.generation, binding.enableTraffic, binding.bucketSeconds)
				if _, err := owner.StopCoreForRestartLocked(ctx, s, corePtr); err != nil {
					return err
				}
				return nil
			}
		}
	}
	return s.stopCoreLocked()
}
