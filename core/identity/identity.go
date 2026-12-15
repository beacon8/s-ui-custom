// Package identity carries the stable client identity from authentication to
// session accounting.
//
// The client id is the settlement key; the name is display/history metadata
// captured with it. Protocols that can embed a Principal in their auth table
// carry both fields from the credential match itself, so a rename or delete +
// same-name recreate between authentication and routing cannot change which
// id a connection is billed to.
package identity

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// Principal is an authenticated account key. ClientID 0 means the traffic is
// unmanaged/unidentified and must never be billed to a client row; Name is the
// authenticated display name captured at the same moment.
type Principal struct {
	ClientID uint64 `json:"clientId,omitempty"`
	Name     string `json:"name,omitempty"`
	// Index preserves the numeric fallback display name of protocols whose
	// user list is indexed (shadowsocks/snell). It is not part of accounting.
	Index int `json:"-"`
	// authGen is an opaque process-local authentication generation token
	// captured from the protocol auth table at authentication. It is nil for
	// protocols without generation-aware auth (legacy compatibility) and is
	// never serialized, logged, billed or exposed by SessionInfo.
	authGen *AuthGeneration
}

// String keeps internal auth-generation pointers out of ordinary %v/%+v logs.
func (p Principal) String() string {
	return fmt.Sprintf("principal{id=%d,name=%q}", p.ClientID, p.Name)
}

// AuthGeneration is an unforgeable, process-local authentication generation
// token. Only the protocol auth table that created it can retire it; clients
// cannot supply or derive it from a name, UUID, JSON or wire request.
type AuthGeneration struct {
	inbound string
	retired atomic.Bool
}

// NewAuthGeneration allocates a fresh valid generation token scoped to one
// inbound instance. Tokens are compared by pointer identity inside the process.
func NewAuthGeneration(inbound string) *AuthGeneration {
	return &AuthGeneration{inbound: inbound}
}

// Retire permanently invalidates the generation. It returns true only on the
// first valid-to-retired transition so callers can close each token once.
func (g *AuthGeneration) Retire() bool {
	if g == nil {
		return false
	}
	return g.retired.CompareAndSwap(false, true)
}

// Retired reports whether the token has been permanently retired. A nil token
// is not retired (legacy principals have no generation).
func (g *AuthGeneration) Retired() bool {
	return g != nil && g.retired.Load()
}

// Inbound returns the inbound tag captured when the generation was created.
func (g *AuthGeneration) Inbound() string {
	if g == nil {
		return ""
	}
	return g.inbound
}

// WithAuthGeneration returns a copy of p bound to the captured token. It is
// only called by protocol auth code when building its auth table.
func (p Principal) WithAuthGeneration(gen *AuthGeneration) Principal {
	p.authGen = gen
	return p
}

// AuthGeneration returns the captured process-local auth token, or nil.
func (p Principal) AuthGeneration() *AuthGeneration { return p.authGen }

// AuthInbound returns the inbound tag captured with the auth token, if any.
func (p Principal) AuthInbound() string { return p.authGen.Inbound() }

// AuthValidForInbound reports whether this principal may still register or
// route traffic for inbound. Legacy principals without a captured generation
// remain valid. A bound generation is invalid once retired or when checked
// against a different non-empty inbound tag.
func (p Principal) AuthValidForInbound(inbound string) bool {
	if p.authGen == nil {
		return true
	}
	if p.authGen.retired.Load() {
		return false
	}
	if inbound != "" && p.authGen.inbound != "" && inbound != p.authGen.inbound {
		return false
	}
	return true
}

// Managed reports whether this principal has a stable client row.
func (p Principal) Managed() bool { return p.ClientID != 0 }

// Registry maps the current authorized client names to stable ids. Replace is
// a complete authorization snapshot update: removed/renamed names disappear,
// and a recreated same-name client gets its new id. Existing authenticated
// sessions do not consult the registry after authentication.
type Registry struct {
	mu       sync.RWMutex
	byName   map[string]uint64
	revision uint64
}

func NewRegistry() *Registry {
	return &Registry{byName: make(map[string]uint64)}
}

// Replace swaps the complete authorization snapshot.
func (r *Registry) Replace(byName map[string]uint64) {
	if r == nil {
		return
	}
	next := make(map[string]uint64, len(byName))
	for name, id := range byName {
		if name == "" || id == 0 {
			continue
		}
		next[name] = id
	}
	r.mu.Lock()
	r.byName = next
	r.revision++
	r.mu.Unlock()
}

// Revision is bumped by every Replace, for diagnostics/tests.
func (r *Registry) Revision() uint64 {
	if r == nil {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.revision
}

// Principal builds the auth key for name from the current snapshot. A missing
// name is an unmanaged principal with ClientID 0.
func (r *Registry) Principal(name string) Principal {
	if r == nil || name == "" {
		return Principal{Name: name}
	}
	r.mu.RLock()
	id := r.byName[name]
	r.mu.RUnlock()
	return Principal{ClientID: id, Name: name}
}

// Lookup reports the stable id currently authorized for name.
func (r *Registry) Lookup(name string) (uint64, bool) {
	if r == nil || name == "" {
		return 0, false
	}
	r.mu.RLock()
	id, ok := r.byName[name]
	r.mu.RUnlock()
	return id, ok && id != 0
}

// ForEachName visits the current name -> id authorization snapshot without
// allocating a copy. The callback must not mutate the registry.
func (r *Registry) ForEachName(fn func(name string, id uint64)) {
	if r == nil || fn == nil {
		return
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for name, id := range r.byName {
		fn(name, id)
	}
}

// Snapshot returns a copy of the current name->id authorization map.
func (r *Registry) Snapshot() map[string]uint64 {
	if r == nil {
		return map[string]uint64{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]uint64, len(r.byName))
	for name, id := range r.byName {
		out[name] = id
	}
	return out
}

type registryKey struct{}
type principalKey struct{}

// ContextWithRegistry attaches the per-core identity registry to ctx. Inbound
// constructors read it from their lifecycle context.
func ContextWithRegistry(ctx context.Context, registry *Registry) context.Context {
	return context.WithValue(ctx, registryKey{}, registry)
}

func RegistryFromContext(ctx context.Context) *Registry {
	if ctx == nil {
		return nil
	}
	registry, _ := ctx.Value(registryKey{}).(*Registry)
	return registry
}

// WithPrincipal captures an authenticated identity on the connection/session
// context. It must be attached at authentication, before routing.
func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, principal)
}

// PrincipalFromContext returns the identity captured at authentication. A
// missing value means the connection was never authenticated via a binding
// protocol (external/name-only protocols stay unmanaged).
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	principal, ok := ctx.Value(principalKey{}).(Principal)
	return principal, ok
}

// Snapshot is an immutable view of one authorization registry version. A
// panel/page read that resolves several names must take one Snapshot and use it
// for every Lookup and ForEachName in that read; mixing live Registry calls
// across a Replace can attribute one page to two different authorization
// versions.
type Snapshot struct {
	byName   map[string]uint64
	revision uint64
}

// Acquire returns the current immutable authorization snapshot. The returned
// value stays valid across later Replace calls and is safe for concurrent use.
func (r *Registry) Acquire() *Snapshot {
	if r == nil {
		return &Snapshot{byName: map[string]uint64{}}
	}
	r.mu.RLock()
	snap := &Snapshot{byName: r.byName, revision: r.revision}
	r.mu.RUnlock()
	return snap
}

// Revision is the registry revision this snapshot observed.
func (s *Snapshot) Revision() uint64 {
	if s == nil {
		return 0
	}
	return s.revision
}

// Lookup reports the stable id authorized for name in this snapshot.
func (s *Snapshot) Lookup(name string) (uint64, bool) {
	if s == nil || name == "" {
		return 0, false
	}
	id, ok := s.byName[name]
	return id, ok && id != 0
}

// Principal builds the auth key for name from this immutable snapshot, using
// the same semantics as Registry.Principal without consulting later Replace
// calls. Protocols that resolve a whole user table must Acquire once and use
// this method for every row so one table never mixes two identity versions.
func (s *Snapshot) Principal(name string) Principal {
	if s == nil || name == "" {
		return Principal{Name: name}
	}
	return Principal{ClientID: s.byName[name], Name: name}
}

// ForEachName visits every authorized name in this snapshot without locking
// the live registry.
func (s *Snapshot) ForEachName(fn func(name string, id uint64)) {
	if s == nil || fn == nil {
		return
	}
	for name, id := range s.byName {
		if name == "" || id == 0 {
			continue
		}
		fn(name, id)
	}
}

// Snapshot returns the snapshot view (same immutable map, no copy).
func (s *Snapshot) Snapshot() map[string]uint64 {
	out := make(map[string]uint64)
	if s == nil {
		return out
	}
	for name, id := range s.byName {
		out[name] = id
	}
	return out
}
