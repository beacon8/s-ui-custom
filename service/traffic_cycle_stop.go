package service

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"

	"gorm.io/gorm"
)

// trafficCycleStopCoreCallHook is a test seam only so tests can exercise the
// real ConfigService.stopCoreLocked call followed by an injected failure
// result. Production leaves it nil and always calls the real method.
var trafficCycleStopCoreCallHook func() error

// TrafficCycleStopResult reports one explicit stop/settlement attempt.
// Stopped is true only after ConfigService.stopCoreLocked returned success
// and the old core instance was observed detached. Succeeded is true only when
// the subsequent bounded RunTrafficFinalSettlement completed successfully.
type TrafficCycleStopResult struct {
	Succeeded bool
	Stopped   bool
	Instance  string
	Final     TrafficAccountingFinalSettlementResult
}

// trafficCycleStopBlockState is an immutable snapshot published through
// trafficCycleStopBlock. Writes happen only while holding lifecycleMu; readers
// may atomically load it for lock-free start/apply rejection. Only an explicit
// StopCoreAndSettle on the same holder, target and ledger can clear it.
type trafficCycleStopBlockState struct {
	core           *core.Core
	owner          *ConfigTrafficCycleLifecycle
	defaultOwner   *DefaultTrafficStop
	tracker        *core.SessionTracker
	db             *gorm.DB
	targetIdentity string
	instance       string
	accounting     *TrafficAccounting
	stopConfirmed  bool
	stopErr        error
}

// trafficCycleStopBlock is scoped to the core.Core instance that owned the
// old generation (the same lifecycle corePtr in production). The default
// zero/nil value leaves all existing start/restart behavior unchanged.
var trafficCycleStopBlock atomic.Pointer[trafficCycleStopBlockState]

func trafficCycleStopBlockedForCurrentCore() *trafficCycleStopBlockState {
	block := trafficCycleStopBlock.Load()
	if block == nil || corePtr == nil || block.core != corePtr {
		return nil
	}
	return block
}

// trafficCycleStartBlockedError rejects a new core generation, takeover or
// core-apply restart while the current core lifecycle has an unresolved old
// stop settlement. It performs only an atomic load and never acquires a lock.
func trafficCycleStartBlockedError() error {
	block := trafficCycleStopBlockedForCurrentCore()
	if block == nil {
		return nil
	}
	state := "final settlement pending"
	if !block.stopConfirmed {
		state = "stop result unconfirmed"
	}
	return fmt.Errorf("%w: old traffic stop settlement (%s, instance %s) is unresolved; only the original holder may complete it against the same target", ErrTrafficCycleLifecycleUnproven, state, block.instance)
}

func (l *ConfigTrafficCycleLifecycle) validateStopTargetLocked(db *gorm.DB, expectedIdentity, label string) error {
	current := database.GetDB()
	if current == nil || db == nil || current != l.boundDB || db != l.boundDB || current != db {
		return fmt.Errorf("%w: %s database generation changed; refusing old-generation settlement", ErrTrafficTargetMismatch, label)
	}
	identity, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return fmt.Errorf("%w: %s database target identity unavailable: %v", ErrTrafficCycleLifecycleUnproven, label, err)
	}
	if identity != expectedIdentity || identity != l.boundIdentity {
		return fmt.Errorf("%w: %s database target identity changed; refusing old-generation settlement", ErrTrafficTargetMismatch, label)
	}
	return nil
}

func (s *ConfigService) stopCoreLockedForTrafficCycle() error {
	if trafficCycleStopCoreCallHook != nil {
		return trafficCycleStopCoreCallHook()
	}
	return s.stopCoreLocked()
}

func publishTrafficStopBlock(block *trafficCycleStopBlockState, stopConfirmed bool, stopErr error) *trafficCycleStopBlockState {
	next := *block
	next.stopConfirmed = stopConfirmed
	next.stopErr = stopErr
	trafficCycleStopBlock.Store(&next)
	return &next
}

// StopCoreAndSettle seals the current active tracker, performs the real
// ConfigService.stopCoreLocked stop while holding the existing lifecycleMu
// (the caller must already have blocked new starts, stopped the scheduler and
// held database-switch exclusivity), verifies the old core detached, then runs
// the existing bounded RunTrafficFinalSettlement on the same released old
// tracker, database handle, target identity and accounting ledger.
//
// Before setting SealTrafficDrain it publishes a core-lifecycle-scoped
// unresolved marker. The marker stays active after stop failure, unconfirmed
// detach, tail timeout/failure or unknown residual state, blocking all core
// start/restart/apply entry points and bypass takeover even from another
// ConfigService or lifecycle adapter. Only a successful settlement through this
// same holder/lifecycle with the same accounting ledger and target clears it;
// there is no timed expiry or force-clear path. It never calls a public locking
// ConfigService method recursively, manually clears counters, fakes drain
// completion or falls back to SaveStats.
func (l *ConfigTrafficCycleLifecycle) StopCoreAndSettle(ctx context.Context, accounting *TrafficAccounting, opts TrafficAccountingSampleOptions) (TrafficCycleStopResult, error) {
	var result TrafficCycleStopResult
	if l == nil || l.configService == nil || l.boundDB == nil {
		return result, fmt.Errorf("%w: lifecycle adapter is not initialized", ErrTrafficCycleLifecycleUnproven)
	}
	if accounting == nil {
		return result, errors.New("traffic accounting is nil")
	}
	if ctx == nil {
		return result, errors.New("traffic final settlement context is nil")
	}
	if _, ok := ctx.Deadline(); !ok {
		return result, errors.New("traffic stop settlement requires a bounded context with deadline")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !lifecycleMu.TryLock() {
		return result, fmt.Errorf("%w: core lifecycle transition in progress; stop new starts/scheduler and hold switch exclusivity before retrying", ErrTrafficCycleLifecycleUnproven)
	}
	defer lifecycleMu.Unlock()

	if block := trafficCycleStopBlock.Load(); block != nil && block.core == corePtr {
		if block.owner != l {
			return result, fmt.Errorf("%w: old stop settlement for instance %s belongs to another lifecycle holder; refusing bypass or takeover", ErrTrafficCycleLifecycleUnproven, block.instance)
		}
		result.Instance = block.instance
		result.Stopped = block.stopConfirmed
		if !block.stopConfirmed {
			stopErr := block.stopErr
			if stopErr == nil {
				stopErr = errors.New("core stop result unconfirmed")
			}
			return result, fmt.Errorf("%w: core stop result unconfirmed; refusing final settlement: %w", ErrTrafficCycleLifecycleUnproven, stopErr)
		}
		if block.accounting != accounting {
			return result, fmt.Errorf("%w: pending stop must reuse the same traffic accounting ledger", ErrTrafficCycleLifecycleUnproven)
		}
		if err := l.validateStopTargetLocked(block.db, block.targetIdentity, "pending stop"); err != nil {
			return result, err
		}
		if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
			return result, fmt.Errorf("%w: a new or unsettled core generation is active; refusing old stop settlement", ErrTrafficCycleLifecycleUnproven)
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		final, err := accounting.RunTrafficFinalSettlement(ctx, block.tracker, block.db, opts)
		result.Final = final
		if err != nil {
			return result, err
		}
		result.Succeeded = true
		trafficCycleStopBlock.CompareAndSwap(block, nil)
		return result, nil
	}

	coreInstance := corePtr
	if coreInstance == nil || !coreInstance.IsRunning() {
		return result, fmt.Errorf("%w: core is not running", ErrTrafficCycleLifecycleUnproven)
	}
	box := coreInstance.GetInstance()
	if box == nil || !coreInstance.IsRunning() || coreInstance.GetInstance() != box {
		return result, fmt.Errorf("%w: core instance changed during stop acquisition", ErrTrafficCycleLifecycleUnproven)
	}
	tracker := box.SessionTracker()
	if tracker == nil {
		return result, fmt.Errorf("%w: active tracker is nil", ErrTrafficCycleLifecycleUnproven)
	}
	instance := tracker.UserRuntimeSnapshot(nil).Instance
	if instance == "" {
		return result, fmt.Errorf("%w: active tracker has no instance id", ErrTrafficCycleLifecycleUnproven)
	}
	if err := l.validateStopTargetLocked(l.boundDB, l.boundIdentity, "stop"); err != nil {
		return result, err
	}

	block := publishTrafficStopBlock(&trafficCycleStopBlockState{
		core:           coreInstance,
		owner:          l,
		tracker:        tracker,
		db:             l.boundDB,
		targetIdentity: l.boundIdentity,
		instance:       instance,
		accounting:     accounting,
	}, false, nil)
	// Seal before the real stop; the post-stop final settlement waits for the
	// real drain result and refuses unhanded/in-flight/unprovable/UDP paths.
	tracker.SealTrafficDrain()
	if err := l.configService.stopCoreLockedForTrafficCycle(); err != nil {
		publishTrafficStopBlock(block, false, err)
		result.Instance = instance
		result.Stopped = false
		return result, fmt.Errorf("%w: core stop failed or result uncertain; final settlement not attempted: %w", ErrTrafficCycleLifecycleUnproven, err)
	}
	if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
		detachErr := errors.New("old core instance not detached after stop")
		publishTrafficStopBlock(block, false, detachErr)
		result.Instance = instance
		return result, fmt.Errorf("%w: core stop did not detach old instance; final settlement not attempted", ErrTrafficCycleLifecycleUnproven)
	}
	block = publishTrafficStopBlock(block, true, nil)
	result.Stopped = true
	result.Instance = instance
	if err := ctx.Err(); err != nil {
		return result, err
	}
	final, err := accounting.RunTrafficFinalSettlement(ctx, tracker, l.boundDB, opts)
	result.Final = final
	if err != nil {
		return result, err
	}
	result.Succeeded = true
	trafficCycleStopBlock.CompareAndSwap(block, nil)
	return result, nil
}
