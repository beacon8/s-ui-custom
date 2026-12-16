package service

import (
	"context"
	"errors"
	"fmt"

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

type trafficCycleStopPending struct {
	box            *core.Box
	tracker        *core.SessionTracker
	db             *gorm.DB
	targetIdentity string
	instance       string
	accounting     *TrafficAccounting
	stopConfirmed  bool
	stopErr        error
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

func (l *ConfigTrafficCycleLifecycle) stopCoreLockedForTrafficCycle() error {
	if trafficCycleStopCoreCallHook != nil {
		return trafficCycleStopCoreCallHook()
	}
	return l.configService.stopCoreLocked()
}

// StopCoreAndSettle seals the current active tracker, performs the real
// ConfigService.stopCoreLocked stop while holding the existing lifecycleMu
// (the caller must already have blocked new starts, stopped the scheduler and
// held database-switch exclusivity), verifies the old core detached, then runs
// the existing bounded RunTrafficFinalSettlement on the same released old
// tracker, database handle, target identity and accounting ledger.
//
// It never calls a public locking ConfigService method recursively, manually
// clears counters, fakes drain completion or falls back to SaveStats. On
// settlement failure (or cancellation after a confirmed stop), the sealed old
// tracker/ledger/target credentials are retained for a retry through this same
// method; any changed database/target, different accounting ledger, or active
// new core generation is refused before settlement so an old callback cannot
// charge or acknowledge a new generation. An unconfirmed stop result never
// proceeds to settlement and is retained as blocked state.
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

	if pending := l.pendingStop; pending != nil {
		result.Instance = pending.instance
		result.Stopped = pending.stopConfirmed
		if !pending.stopConfirmed {
			stopErr := pending.stopErr
			if stopErr == nil {
				stopErr = errors.New("core stop result unconfirmed")
			}
			return result, fmt.Errorf("%w: core stop result unconfirmed; refusing final settlement: %w", ErrTrafficCycleLifecycleUnproven, stopErr)
		}
		if pending.accounting != accounting {
			return result, fmt.Errorf("%w: pending stop must reuse the same traffic accounting ledger", ErrTrafficCycleLifecycleUnproven)
		}
		if err := l.validateStopTargetLocked(pending.db, pending.targetIdentity, "pending stop"); err != nil {
			return result, err
		}
		if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
			return result, fmt.Errorf("%w: a new or unsettled core generation is active; refusing old stop settlement", ErrTrafficCycleLifecycleUnproven)
		}
		if err := ctx.Err(); err != nil {
			return result, err
		}
		final, err := accounting.RunTrafficFinalSettlement(ctx, pending.tracker, pending.db, opts)
		result.Final = final
		if err != nil {
			return result, err
		}
		result.Succeeded = true
		l.pendingStop = nil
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

	// Seal before the real stop; the post-stop final settlement waits for the
	// real drain result and refuses unhanded/in-flight/unprovable/UDP paths.
	tracker.SealTrafficDrain()
	pending := &trafficCycleStopPending{
		box:            box,
		tracker:        tracker,
		db:             l.boundDB,
		targetIdentity: l.boundIdentity,
		instance:       instance,
		accounting:     accounting,
	}
	l.pendingStop = pending
	if err := l.stopCoreLockedForTrafficCycle(); err != nil {
		pending.stopErr = err
		pending.stopConfirmed = false
		result.Instance = instance
		result.Stopped = false
		return result, fmt.Errorf("%w: core stop failed or result uncertain; final settlement not attempted: %w", ErrTrafficCycleLifecycleUnproven, err)
	}
	if corePtr == nil || corePtr.IsRunning() || corePtr.GetInstance() != nil {
		pending.stopErr = errors.New("old core instance not detached after stop")
		pending.stopConfirmed = false
		result.Instance = instance
		return result, fmt.Errorf("%w: core stop did not detach old instance; final settlement not attempted", ErrTrafficCycleLifecycleUnproven)
	}
	pending.stopConfirmed = true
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
	l.pendingStop = nil
	return result, nil
}
