package usageorigin

import (
	"context"
	"sync/atomic"
)

// OriginBinder is the statistics context handoff installed by the core
// package. Protocol packages never construct that core-only context directly.
type OriginBinder func(context.Context, State, uint64) context.Context

type originBinderKey struct{}

// WithOriginBinder installs the statistics handoff for inbound constructors.
func WithOriginBinder(ctx context.Context, bind OriginBinder) context.Context {
	return context.WithValue(ctx, originBinderKey{}, bind)
}

func originBinderFromContext(ctx context.Context) OriginBinder {
	if ctx == nil {
		return nil
	}
	bind, _ := ctx.Value(originBinderKey{}).(OriginBinder)
	return bind
}

// Holder owns the Rows snapshot of one live inbound instance and hands the
// authenticated row's provenance to the statistics context. It never changes
// authentication, session identity or config output.
type Holder struct {
	bind OriginBinder
	rows atomic.Pointer[Rows]
}

// NewHolder captures the construction-time binder and initial snapshot.
func NewHolder(ctx context.Context, rows Rows) *Holder {
	holder := &Holder{bind: originBinderFromContext(ctx)}
	holder.Store(rows)
	return holder
}

// Store replaces this instance's snapshot atomically with the table update.
func (h *Holder) Store(rows Rows) {
	if h == nil {
		return
	}
	snapshot := rows
	h.rows.Store(&snapshot)
}

// Rows returns the current snapshot for diagnostics and direct tests.
func (h *Holder) Rows() Rows {
	if h == nil {
		return Rows{}
	}
	if rows := h.rows.Load(); rows != nil {
		return *rows
	}
	return Rows{}
}

// Apply attaches provenance for an authenticated row index. Panel evidence
// requires the row's stable ID to equal the authenticated session client ID;
// static rows never carry an ID. Missing or ambiguous rows stay unchanged.
func (h *Holder) Apply(ctx context.Context, index int, principalID uint64) context.Context {
	if h == nil || h.bind == nil || ctx == nil {
		return ctx
	}
	state, id := h.Rows().At(index)
	switch state {
	case Static:
		return h.bind(ctx, Static, 0)
	case Panel:
		if id != 0 && id == principalID {
			return h.bind(ctx, Panel, id)
		}
	}
	return ctx
}

// ApplySlot is Apply for protocols whose unique row slots are 1-based; zero
// marks a duplicate display name whose row cannot be identified.
func (h *Holder) ApplySlot(ctx context.Context, slot int, principalID uint64) context.Context {
	if slot <= 0 {
		return ctx
	}
	return h.Apply(ctx, slot-1, principalID)
}

// RowSlots returns a 1-based row slot for each user whose display name is
// unique in this table, or zero when duplicate names make the row ambiguous.
func RowSlots(names []string) []int {
	counts := make(map[string]int, len(names))
	for _, name := range names {
		counts[name]++
	}
	slots := make([]int, len(names))
	for i, name := range names {
		if counts[name] == 1 {
			slots[i] = i + 1
		}
	}
	return slots
}
