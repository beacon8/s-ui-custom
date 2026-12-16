package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/alireza0/s-ui/core"

	"gorm.io/gorm"
)

var errTrafficFinalPreconditions = errors.New("traffic final settlement preconditions unmet")

// TrafficAccountingCycleResult reports one durable billing cycle. Succeeded is
// true only when the whole cycle completed without error; on error Settlements
// may contain entries already committed before the failure and must not be
// treated as a completed cycle. For a nil tracker (startup/stop reconcile),
// Sampled and OnlineUpdated stay false. For an active tracker, Sampled means
// its new tail cut completed and OnlineUpdated means the legacy GetOnlines
// traffic tags were published from that active tracker instance's settled
// batches after complete success (an empty active window publishes empty tags).
type TrafficAccountingCycleResult struct {
	Succeeded     bool
	Sampled       bool
	OnlineUpdated bool
	Sample        TrafficAccountingSampleResult
	Settlements   []TrafficAccountingSettlementResult
}

// RunTrafficCycle performs one durable billing cycle for an explicit live
// tracker and database, or reconciliation-only replay when tracker is nil.
//
// It shares the reset boundary pipeline with RunTrafficResetBoundary:
//   - acquire the reset/sampling boundary (cycle and reset are mutually
//     exclusive) and the spool operation lock;
//   - settle every persisted pending spool entry, including verified ACK-lost
//     recovery, before touching new traffic;
//   - with a live tracker, finish an entry-time memory-only pending batch first,
//     then make exactly one sampling cut of the unsampled tail, persist and
//     settle it, and require the tracker pending batch to be ACKed;
//   - verify the ledger target, anchor and persistent reconciliation block;
//   - only on complete success for a live tracker, publish GetOnlines traffic
//     tags aggregated from that passed tracker instance's batches settled in
//     this cycle (history switch independent; reset/nil-tracker runs do not
//     build a projection, old-instance batches are not collected, and an
//     empty active window clears tags). Callers remain responsible for
//     passing the current active tracker during lifecycle wiring; this method
//     scopes labels only by the tracker's own instance id. A nil tracker
//     replays old persisted entries and verifies ledger state without
//     sampling or changing the online projection.
//
// No failure falls back to legacy GetStats, resolves clients by name, or treats
// an unprovable pending/checkpoint state as success. The database handle's
// context is used unchanged for all SQL so caller cancellation propagates.
func (a *TrafficAccounting) RunTrafficCycle(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingCycleResult, error) {
	var result TrafficAccountingCycleResult
	if a == nil {
		return result, errors.New("traffic accounting is nil")
	}
	var (
		currentInstance string
		online          *trafficOnlineAccumulator
		observe         func(instance string, batch core.TrafficBatch)
	)
	if tracker != nil {
		// UserRuntimeSnapshot(nil) only reads this tracker's immutable
		// instance id (empty user list does no per-user/per-table scan).
		currentInstance = tracker.UserRuntimeSnapshot(nil).Instance
		if currentInstance == "" {
			return result, errors.New("traffic accounting tracker has no instance id")
		}
		online = &trafficOnlineAccumulator{}
		observe = func(instance string, batch core.TrafficBatch) {
			if instance == currentInstance {
				online.add(batch)
			}
		}
	}
	if err := trafficAccountingResetMu.LockContext(trafficAccountingDBContext(db)); err != nil {
		return result, err
	}
	defer trafficAccountingResetMu.Unlock()

	outcome, err := a.runTrafficBoundaryLocked(tracker, db, opts, observe)
	result.Settlements = outcome.results
	if tracker != nil {
		result.Sampled = outcome.tailSampled
		result.Sample = outcome.tailSample
	}
	if err != nil {
		return result, err
	}
	if tracker != nil {
		if !outcome.tailSampled || outcome.tailSample.Instance == "" {
			return result, errors.New("traffic accounting cycle did not produce an active tail sample")
		}
		if outcome.tailSample.Instance != currentInstance {
			return result, errors.New("traffic accounting tracker instance changed during cycle")
		}
		publishOnlineResources(online.onlines())
		result.OnlineUpdated = true
	}
	result.Succeeded = true
	return result, nil
}

// trafficOnlineAccumulator collects unique display tags for the passed active
// tracker instance in first-appearance order, matching legacy
// aggregateOnlineFromStats without copying tracker sessions or building a
// per-instance map. The accumulator is published once on cycle success without
// an additional slice copy.
type trafficOnlineAccumulator struct {
	online                              onlines
	seenInbound, seenOutbound, seenUser map[string]bool
}

func (a *trafficOnlineAccumulator) add(batch core.TrafficBatch) {
	if a.seenInbound == nil {
		a.seenInbound = make(map[string]bool)
		a.seenOutbound = make(map[string]bool)
		a.seenUser = make(map[string]bool)
	}
	for _, item := range batch.Inbound {
		if !a.seenInbound[item.Tag] {
			a.seenInbound[item.Tag] = true
			a.online.Inbound = append(a.online.Inbound, item.Tag)
		}
	}
	for _, item := range batch.Outbound {
		if !a.seenOutbound[item.Tag] {
			a.seenOutbound[item.Tag] = true
			a.online.Outbound = append(a.online.Outbound, item.Tag)
		}
	}
	for _, item := range batch.Users {
		if !a.seenUser[item.Name] {
			a.seenUser[item.Name] = true
			a.online.User = append(a.online.User, item.Name)
		}
	}
	for _, item := range batch.Unmanaged {
		if !a.seenUser[item.Tag] {
			a.seenUser[item.Tag] = true
			a.online.User = append(a.online.User, item.Tag)
		}
	}
}

func (a *trafficOnlineAccumulator) onlines() *onlines {
	if a == nil {
		return &onlines{}
	}
	return &a.online
}

// TrafficAccountingFinalSettlementResult describes one explicit final
// settlement pass for a sealed, stopped old tracker. OnlineUpdated is
// intentionally absent: this path must never publish old tracker labels over
// the current online projection. Settlements and Sample are returned even on
// error so callers can observe durable progress already committed before a
// retryable failure.
type TrafficAccountingFinalSettlementResult struct {
	Succeeded   bool
	Sampled     bool
	Sample      TrafficAccountingSampleResult
	Settlements []TrafficAccountingSettlementResult
	Drain       core.TrafficDrainStatus
}

// RunTrafficFinalSettlement performs one minimal durable tail settlement for
// an old SessionTracker that the lifecycle owner has already sealed and whose
// real Core.Stop completed with the old instance detached. That stopped-core
// state is a caller precondition: this entry never stops or starts a core and
// cannot itself claim a core was stopped. nil tracker/db/context, an unsealed
// or still-draining tracker, cancellation/timeout, unhanded/in-flight,
// unprovable closed paths and packet paths are rejected before any sampling,
// ACK, retirement or online projection change.
//
// It first waits for tracker.WaitTrafficDrain(ctx) without holding any spool
// or database lock. Only after a clean drain does it take the existing
// trafficAccountingResetMu boundary and call runTrafficBoundaryLocked with a
// nil observer (never RunTrafficCycle, a fake reset, or a second settlement
// pipeline). That reused pipeline settles persisted entries and verified
// ACK-lost pending batches, finishes any memory-only pending batch, takes
// exactly one new tail sampling cut for the old tracker, and verifies the
// durable target/anchor with no pending batch. Repeated calls may advance to a
// new empty batch checkpoint but never add bytes. Failures retain committed
// progress and leave retryable pending/ledger state; this entry never retires
// an instance. The caller must provide a bounded, cancellable ctx. The reset
// boundary and per-accounting operation mutex waits are context-cancellable
// through LockContext; the spool flock is non-blocking LOCK_NB (a conflicting
// holder returns ErrTrafficSpoolLocked immediately and is never waited for or
// retried), and DB operations use db.WithContext(ctx). Filesystem IO and
// non-cancellable database work are not claimed to have a hard deadline.
func (a *TrafficAccounting) RunTrafficFinalSettlement(ctx context.Context, tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingFinalSettlementResult, error) {
	var result TrafficAccountingFinalSettlementResult
	if a == nil {
		return result, errors.New("traffic accounting is nil")
	}
	if tracker == nil {
		return result, errors.New("traffic final settlement tracker is nil")
	}
	if ctx == nil {
		return result, errors.New("traffic final settlement context is nil")
	}
	if db == nil {
		return result, fmt.Errorf("%w: database handle is nil", ErrTrafficDatabaseUnavailable)
	}
	drainStatus, err := tracker.WaitTrafficDrain(ctx)
	result.Drain = drainStatus
	if err != nil {
		return result, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result, ctxErr
	}
	if !drainStatus.Sealed || drainStatus.Unhanded != 0 || drainStatus.InFlightTCP != 0 ||
		drainStatus.UnprovableClosed != 0 || drainStatus.PacketUnsupported != 0 {
		return result, fmt.Errorf("%w: sealed=%v unhanded=%d in_flight_tcp=%d unprovable_closed=%d packet_unsupported=%d",
			errTrafficFinalPreconditions, drainStatus.Sealed, drainStatus.Unhanded, drainStatus.InFlightTCP, drainStatus.UnprovableClosed, drainStatus.PacketUnsupported)
	}
	expectedInstance := tracker.UserRuntimeSnapshot(nil).Instance
	if expectedInstance == "" {
		return result, errors.New("traffic final settlement tracker has no instance id")
	}

	if err := trafficAccountingResetMu.LockContext(ctx); err != nil {
		return result, err
	}
	defer trafficAccountingResetMu.Unlock()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return result, ctxErr
	}

	outcome, err := a.runTrafficBoundaryLocked(tracker, db.WithContext(ctx), opts, nil)
	result.Settlements = outcome.results
	result.Sampled = outcome.tailSampled
	result.Sample = outcome.tailSample
	if err != nil {
		return result, err
	}
	if !outcome.tailSampled || outcome.tailSample.Instance == "" {
		return result, errors.New("traffic final settlement did not produce a tail sample")
	}
	if outcome.tailSample.Instance != expectedInstance {
		return result, fmt.Errorf("traffic final settlement tracker instance changed: got=%s want=%s", outcome.tailSample.Instance, expectedInstance)
	}
	if pending, ok := tracker.PendingTrafficBatch(); ok {
		return result, fmt.Errorf("%w: pending batch %d remained after final settlement", ErrTrafficSpoolReplayRequired, pending.ID)
	}
	result.Succeeded = true
	return result, nil
}
