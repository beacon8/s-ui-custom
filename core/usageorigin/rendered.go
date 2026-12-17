// Package usageorigin carries statistics metadata for rendered inbound users.
package usageorigin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
)

// State describes the evidence for a row of one inbound configuration.
type State uint8

const (
	Unknown State = iota
	Empty
	Panel
	Static
)

type row struct {
	state State
	id    uint64
}

// Rows is an immutable snapshot in the same order as the decoded options.
// Capture it with the matching authentication generation. A display name or
// principal alone cannot establish which row authenticated a connection.
type Rows struct {
	entries []row
	empty   bool
}

func (r Rows) Len() int { return len(r.entries) }

// At takes an authenticated row index from the matching configuration.
// A missing or ambiguous row is Unknown. An explicit empty list is Empty.
func (r Rows) At(index int) (State, uint64) {
	if r.empty {
		return Empty, 0
	}
	if index < 0 || index >= len(r.entries) {
		return Unknown, 0
	}
	entry := r.entries[index]
	return entry.state, entry.id
}

// Rendered accompanies one panel-rendered inbound. The full config uses the
// same type at each inbound ordinal, including zero entries for other types.
// The zero value means that no metadata was rendered for this inbound.
type Rendered struct {
	inboundID uint
	digest    [32]byte
	ids       []uint64
}

// Capture pairs the IDs from the rendering query with the exact inbound JSON
// that query produced. Only IDs and a digest survive this call.
func Capture(inboundID uint, config []byte, ids []uint64) Rendered {
	digest, ok := configDigest(config)
	if inboundID == 0 || !ok {
		return Rendered{}
	}
	return Rendered{inboundID: inboundID, digest: digest, ids: slices.Clone(ids)}
}

func configDigest(config []byte) ([32]byte, bool) {
	var compact bytes.Buffer
	if json.Compact(&compact, config) != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(compact.Bytes()), true
}

// Config is the resolved metadata to install with an inbound instance.
type Config struct {
	Rows      Rows
	inboundID uint
	structure [32]byte
}

type rowsContextKey struct{}

// WithRows supplies the initial snapshot to this inbound's constructor.
func WithRows(ctx context.Context, rows Rows) context.Context {
	return context.WithValue(ctx, rowsContextKey{}, rows)
}

// FromContext obtains the construction snapshot for this inbound only.
func FromContext(ctx context.Context) Rows {
	rows, _ := ctx.Value(rowsContextKey{}).(Rows)
	return rows
}

// Binding owns the metadata of one installed inbound instance. It retains the
// original panel inbound ID and structural digest across user-only updates.
type Binding struct {
	updateMu  sync.Mutex
	current   atomic.Pointer[Rows]
	inboundID uint
	structure [32]byte
}

func (c Config) NewBinding() *Binding {
	if c.inboundID == 0 && c.Rows.Len() == 0 && !c.Rows.empty {
		return nil
	}
	binding := &Binding{inboundID: c.inboundID, structure: c.structure}
	binding.current.Store(&c.Rows)
	return binding
}

func (b *Binding) Snapshot() Rows {
	if b != nil {
		if rows := b.current.Load(); rows != nil {
			return *rows
		}
	}
	return Rows{}
}

// Update provides the next snapshot at the user table update boundary. The
// read-only lookup fails closed during an update or after a failed update,
// since a protocol updater may fail after changing part of its table.
func (b *Binding) Update(next Config, apply func(Rows) (bool, error)) (bool, error) {
	if b == nil {
		return apply(Rows{})
	}
	b.updateMu.Lock()
	defer b.updateMu.Unlock()

	rows := Rows{}
	if b.inboundID != 0 && b.inboundID == next.inboundID && b.structure == next.structure {
		rows = next.Rows
	}
	previous := b.current.Swap(nil)
	handled, err := apply(rows)
	if err == nil {
		if handled {
			b.current.Store(&rows)
		} else {
			b.current.Store(previous)
		}
	}
	return handled, err
}
