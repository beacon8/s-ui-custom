package service

import (
	"errors"

	"github.com/alireza0/s-ui/core"

	"gorm.io/gorm"
)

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
//     tags aggregated from that active tracker instance's batches settled in
//     this cycle (history switch independent; old-instance batches are
//     excluded and an empty active window clears tags). A nil tracker replays
//     old persisted entries and verifies ledger state without sampling or
//     changing the online projection.
//
// No failure falls back to legacy GetStats, resolves clients by name, or treats
// an unprovable pending/checkpoint state as success. The database handle's
// context is used unchanged for all SQL so caller cancellation propagates.
func (a *TrafficAccounting) RunTrafficCycle(tracker *core.SessionTracker, db *gorm.DB, opts TrafficAccountingSampleOptions) (TrafficAccountingCycleResult, error) {
	var result TrafficAccountingCycleResult
	if a == nil {
		return result, errors.New("traffic accounting is nil")
	}
	trafficAccountingResetMu.Lock()
	defer trafficAccountingResetMu.Unlock()

	outcome, err := a.runTrafficBoundaryLocked(tracker, db, opts)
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
		publishOnlineResources(outcome.online.project(outcome.tailSample.Instance))
		result.OnlineUpdated = true
	}
	result.Succeeded = true
	return result, nil
}

// trafficOnlineAccumulator collects unique display tags per resource for one
// tracker instance in first-appearance order, matching the legacy
// aggregateOnlineFromStats ordering without copying tracker sessions.
type trafficOnlineAccumulator struct {
	inbound, outbound, user             []string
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
			a.inbound = append(a.inbound, item.Tag)
		}
	}
	for _, item := range batch.Outbound {
		if !a.seenOutbound[item.Tag] {
			a.seenOutbound[item.Tag] = true
			a.outbound = append(a.outbound, item.Tag)
		}
	}
	for _, item := range batch.Users {
		if !a.seenUser[item.Name] {
			a.seenUser[item.Name] = true
			a.user = append(a.user, item.Name)
		}
	}
	for _, item := range batch.Unmanaged {
		if !a.seenUser[item.Tag] {
			a.seenUser[item.Tag] = true
			a.user = append(a.user, item.Tag)
		}
	}
}

func (a *trafficOnlineAccumulator) snapshot() *onlines {
	if a == nil {
		return &onlines{}
	}
	return &onlines{
		Inbound:  append([]string(nil), a.inbound...),
		Outbound: append([]string(nil), a.outbound...),
		User:     append([]string(nil), a.user...),
	}
}

// trafficOnlineCollector accumulates settled batches by instance so the cycle
// can publish only the current active tracker's traffic and never let an old
// instance replay forge online labels. It reads already captured batch values,
// never rescans tracker sessions or maps display names to client ids.
type trafficOnlineCollector struct {
	byInstance map[string]*trafficOnlineAccumulator
}

func newTrafficOnlineCollector() *trafficOnlineCollector {
	return &trafficOnlineCollector{byInstance: make(map[string]*trafficOnlineAccumulator)}
}

func (c *trafficOnlineCollector) observe(instance string, batch core.TrafficBatch) {
	if c == nil {
		return
	}
	acc := c.byInstance[instance]
	if acc == nil {
		acc = &trafficOnlineAccumulator{}
		c.byInstance[instance] = acc
	}
	acc.add(batch)
}

func (c *trafficOnlineCollector) project(instance string) *onlines {
	if c == nil {
		return &onlines{}
	}
	return c.byInstance[instance].snapshot()
}
