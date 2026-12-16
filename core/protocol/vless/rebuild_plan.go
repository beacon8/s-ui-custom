package vless

import (
	"context"
	"sync"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
)

type rebuildPlanContextKey struct{}

type rebuildPlanHolder struct {
	mu   sync.Mutex
	plan *RebuildPlan
}

func (h *rebuildPlanHolder) take() *RebuildPlan {
	h.mu.Lock()
	defer h.mu.Unlock()
	plan := h.plan
	h.plan = nil
	return plan
}

// WithRebuildPlan attaches a prepared structural rebuild auth plan to the
// inbound construction context via a one-shot holder. Core.AddInbound uses it
// only for a pending handover of the same tag; NewInbound takes the plan once,
// validates the target users, and does not retain the plan or its identity
// snapshot in the new Inbound's context after adoption.
func WithRebuildPlan(ctx context.Context, plan *RebuildPlan) context.Context {
	if plan == nil {
		return ctx
	}
	return context.WithValue(ctx, rebuildPlanContextKey{}, &rebuildPlanHolder{plan: plan})
}

func takeRebuildPlanFromContext(ctx context.Context) *RebuildPlan {
	if ctx == nil {
		return nil
	}
	holder, _ := ctx.Value(rebuildPlanContextKey{}).(*rebuildPlanHolder)
	if holder == nil {
		return nil
	}
	return holder.take()
}

// RebuildPlan is an opaque, process-local auth handover prepared on an old
// VLESS Inbound before it is removed. It holds only the planned immutable auth
// snapshot (current target table with reused/new tokens), the shared carrier
// registry, and the immutable identity snapshot used to build it. The old
// inbound's full auth table is cleared at prepare; this target table is handed
// to the replacement Inbound before it starts listening and the plan is dropped
// after a successful AddInbound.
type RebuildPlan struct {
	mu         sync.Mutex
	tag        string
	snapshot   *authSnapshot
	sessions   *usersession.Registry
	identities *identity.Snapshot
	retired    bool
}

// PrepareRebuild plans a same-protocol structural rebuild for this Inbound
// using the committed target user rows and one immutable identity snapshot. It
// retires/returns changed/removed/pending-stale old generations immediately and
// clears this old Inbound's auth lookup table; unchanged tokens (and their
// existing carriers) remain valid for handover.
func (h *Inbound) PrepareRebuild(users []option.VLESSUser, identities *identity.Snapshot) (*RebuildPlan, []*identity.AuthGeneration) {
	if identities == nil {
		identities = h.identities.Acquire()
	}
	next, retired := h.service.prepareRebuild(users, identities, nil)
	if next == nil {
		return nil, nil
	}
	return &RebuildPlan{
		tag:        h.Tag(),
		snapshot:   next,
		sessions:   h.sessions,
		identities: identities,
	}, retired
}

// RetireAllAuth retires every active and pending generation of this Inbound
// instance and clears its auth lookup table, for explicit restart/disable/
// delete and whole-core stop retirement.
func (h *Inbound) RetireAllAuth() []*identity.AuthGeneration {
	return h.service.retireAllGenerations()
}

// Replan updates a pending plan whose old Inbound has already been removed.
// Unchanged current target bindings keep their tokens (including a previous
// bob token/carrier); changed/removed ones are retired and returned.
func (p *RebuildPlan) Replan(users []option.VLESSUser, identities *identity.Snapshot) []*identity.AuthGeneration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retired || p.snapshot == nil {
		return nil
	}
	next, stale := buildTargetSnapshot(users, identities, p.snapshot.byUUID, p.tag, nil)
	var retired []*identity.AuthGeneration
	for _, token := range stale {
		if token != nil && token.Retire() {
			retired = append(retired, token)
		}
	}
	p.snapshot = next
	p.identities = identities
	return retired
}

// RetireAll retires all tokens of a pending plan and clears its auth snapshot.
// The shared carrier registry remains usable for closing returned tokens.
func (p *RebuildPlan) RetireAll() []*identity.AuthGeneration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retired {
		return nil
	}
	p.retired = true
	var retired []*identity.AuthGeneration
	if p.snapshot != nil {
		for _, record := range p.snapshot.byUUID {
			if token := record.principal.AuthGeneration(); token != nil && token.Retire() {
				retired = append(retired, token)
			}
		}
	}
	p.snapshot = &authSnapshot{byUUID: map[[16]byte]authRecord{}}
	p.identities = nil
	return retired
}

// CloseRetiredAuthCarriers closes carriers registered in the shared registry
// for exactly the listed retired generations.
func (p *RebuildPlan) CloseRetiredAuthCarriers(generations []*identity.AuthGeneration) int {
	p.mu.Lock()
	sessions := p.sessions
	p.mu.Unlock()
	if sessions == nil {
		return 0
	}
	return sessions.CloseAuthGenerations(generations)
}

// adoptSnapshot validates the target users against the plan's prepared table
// and returns the planned immutable snapshot and shared carrier registry. It
// does not mutate or consume the plan, so a failed inbound add can retry.
func (p *RebuildPlan) adoptSnapshot(tag string, users []option.VLESSUser) (*authSnapshot, *usersession.Registry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retired || p.tag != tag {
		return nil, nil, E.New("vless rebuild auth handover is no longer valid")
	}
	if !effectiveMatchesSnapshot(users, p.identities, p.snapshot) {
		return nil, nil, E.New("vless rebuild config does not match prepared auth handover")
	}
	return p.snapshot, p.sessions, nil
}

func effectiveMatchesSnapshot(users []option.VLESSUser, identities *identity.Snapshot, snapshot *authSnapshot) bool {
	if snapshot == nil {
		return len(users) == 0
	}
	expected := buildEffectiveRecords(users, identities, nil)
	if len(expected) != len(snapshot.byUUID) {
		return false
	}
	for userID, record := range expected {
		existing, loaded := snapshot.byUUID[userID]
		if !loaded ||
			existing.principal.ClientID != record.principal.ClientID ||
			existing.principal.Name != record.principal.Name ||
			existing.flow != record.flow {
			return false
		}
	}
	return true
}
