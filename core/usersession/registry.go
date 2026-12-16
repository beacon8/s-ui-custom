// Package usersession tracks the client sessions of an inbound, so that the
// sessions of a user who was just removed can actually be cut.
//
// Protocols that authenticate once per session (the QUIC ones and anytls) keep
// serving an already authenticated client after its user is gone from the
// inbound: swapping the auth map only affects new sessions, and closing the
// routed connections is not enough because the client simply opens another
// stream on the same session. The panel therefore has to reach the session
// itself, which is what this registry is for.
package usersession

import (
	"errors"
	"io"
	"sync"
	"time"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	N "github.com/sagernet/sing/common/network"
)

const (
	// A source that has not opened a connection for this long is forgotten;
	// its session is either gone or idle enough to be re-learned on use.
	idleTimeout = 10 * time.Minute
	// Backstop for blocks: a client whose session is really dead stops being
	// blocked, so the address is reusable even if the user is never re-added.
	blockTimeout = 10 * time.Minute
	// A kicked session is muted for this long and no longer. It used to stay
	// muted for as long as it kept trying, but a QUIC client never gives up:
	// its session stays alive on keepalives and it retries on every request,
	// so a disconnect became a lockout of up to blockTimeout (#1271).
	kickMuteWindow = 30 * time.Second
	// How often a new source triggers a sweep of the idle ones. The QUIC
	// inbounds never Untrack, and every port hop or NAT rebind is a new
	// source, so without it the map only shrinks on a user change (#1294).
	sweepInterval = time.Minute
)

// Closer is implemented by the inbounds that own a Registry.
type Closer interface {
	// CloseUserSessions cuts the sessions of users that are gone from the
	// inbound, and lets back in the ones that are still there.
	CloseUserSessions(keep map[string]struct{}) int
	// KickUserSessions cuts the sessions of one user who is still enabled, for
	// a disconnect asked for from the panel.
	KickUserSessions(user string) int
}

// ClientCloser is implemented by inbounds whose protocol carriers bind the
// captured stable ClientID at authentication. CloseClientSessions is a
// permanent authorization revocation (unlocatable sessions are muted until the
// full blockTimeout); KickClientSessions is an active kick of a still-authorized
// user (unlocatable sessions mute only for kickMuteWindow).
type ClientCloser interface {
	CloseClientSessions(clientIDs []uint64) int
	KickClientSessions(clientID uint64) int
}

// AuthGenerationRevoker is implemented by protocol inbounds whose auth table
// binds an opaque process-local authentication generation at authentication.
// RetireInvalidAuth retires generations that are no longer current in the
// inbound's published auth snapshot and returns the newly retired tokens;
// CloseRetiredAuthCarriers closes carriers registered with exactly those
// generations, leaving other generations on the same inbound untouched.
type AuthGenerationRevoker interface {
	RetireInvalidAuth() []*identity.AuthGeneration
	CloseRetiredAuthCarriers(generations []*identity.AuthGeneration) int
}

// ErrNotClosed is returned by a closer that found nothing to close, such as a
// QUIC session that has moved to another address. The address is then muted
// instead, as it would be without a closer.
var ErrNotClosed = E.New("session not found")

// pending is a closer to run outside the lock, and the block to put on its
// address if it closes nothing.
type pending struct {
	source string
	closer io.Closer
	block  block
	exact  bool
}

type entry struct {
	user     string
	clientID uint64
	authGen  *identity.AuthGeneration
	lastSeen time.Time
	closer   io.Closer
	token    uint64
	// exact marks an opaque connection-bound QUIC carrier entry keyed by a
	// non-reusable carrier key instead of a client source address. Its closer
	// failure must not mute any address: late streams check carrier state.
	exact bool
}

// block mutes one client address. A removal keeps it muted until the backstop;
// a kick, which must not lock a still-enabled user out, lifts after
// kickMuteWindow.
type block struct {
	at    time.Time
	kick  bool
	token uint64
}

// Registry maps a client address to the user it authenticated as. One instance
// per inbound.
type Registry struct {
	access    sync.Mutex
	sources   map[string]*entry
	byUser    map[string]map[string]struct{}
	byClient  map[uint64]map[string]struct{}
	byAuthGen map[*identity.AuthGeneration]map[string]struct{}
	blocked   map[string]*block
	swept     time.Time
	nextToken uint64
}

func NewRegistry() *Registry {
	return &Registry{
		sources:   make(map[string]*entry),
		byUser:    make(map[string]map[string]struct{}),
		byClient:  make(map[uint64]map[string]struct{}),
		byAuthGen: make(map[*identity.AuthGeneration]map[string]struct{}),
		blocked:   make(map[string]*block),
	}
}

func removeFromIndex(index map[string]map[string]struct{}, key, source string) {
	if key == "" {
		return
	}
	if set := index[key]; set != nil {
		delete(set, source)
		if len(set) == 0 {
			delete(index, key)
		}
	}
}

func addToIndex(index map[string]map[string]struct{}, key, source string) {
	if key == "" {
		return
	}
	set := index[key]
	if set == nil {
		set = make(map[string]struct{})
		index[key] = set
	}
	set[source] = struct{}{}
}

// setEntryIdentityLocked moves source to the captured user name, stable
// ClientID and opaque auth-generation indexes. The caller must hold access.
func (r *Registry) setEntryIdentityLocked(e *entry, source string, principal identity.Principal) {
	user := principal.Name
	clientID := principal.ClientID
	authGen := principal.AuthGeneration()
	if e.user != user {
		removeFromIndex(r.byUser, e.user, source)
		e.user = user
		addToIndex(r.byUser, user, source)
	}
	if e.clientID != clientID {
		r.removeClientIndexLocked(source, e.clientID)
		e.clientID = clientID
		if clientID != 0 {
			set := r.byClient[clientID]
			if set == nil {
				set = make(map[string]struct{})
				r.byClient[clientID] = set
			}
			set[source] = struct{}{}
		}
	}
	if e.authGen != authGen {
		r.removeAuthGenIndexLocked(source, e.authGen)
		e.authGen = authGen
		if authGen != nil {
			set := r.byAuthGen[authGen]
			if set == nil {
				set = make(map[string]struct{})
				r.byAuthGen[authGen] = set
			}
			set[source] = struct{}{}
		}
	}
}

func (r *Registry) removeClientIndexLocked(source string, clientID uint64) {
	if clientID == 0 {
		return
	}
	if set := r.byClient[clientID]; set != nil {
		delete(set, source)
		if len(set) == 0 {
			delete(r.byClient, clientID)
		}
	}
}

func (r *Registry) removeAuthGenIndexLocked(source string, authGen *identity.AuthGeneration) {
	if authGen == nil {
		return
	}
	if set := r.byAuthGen[authGen]; set != nil {
		delete(set, source)
		if len(set) == 0 {
			delete(r.byAuthGen, authGen)
		}
	}
}

// removeSourceLocked forgets one source and all its index entries in one step.
func (r *Registry) removeSourceLocked(source string, e *entry) {
	if e != nil {
		removeFromIndex(r.byUser, e.user, source)
		r.removeClientIndexLocked(source, e.clientID)
		r.removeAuthGenIndexLocked(source, e.authGen)
	}
	delete(r.sources, source)
}

func (r *Registry) load(source string) *entry {
	now := time.Now()
	e, loaded := r.sources[source]
	if !loaded {
		if now.Sub(r.swept) >= sweepInterval {
			r.sweep(now)
		}
		e = &entry{}
		r.sources[source] = e
	}
	e.lastSeen = now
	return e
}

// sweep forgets idle sources and expired blocks. A block outlives its source,
// so a muted session that went quiet is still refused until the block expires.
func (r *Registry) sweep(now time.Time) {
	r.swept = now
	for source, e := range r.sources {
		// Never forget a live carrier that still owns a closer; its protocol
		// callback (mux) or explicit revocation/expiry handles it. Untracked
		// name-only sessions still age out.
		if e.closer != nil {
			continue
		}
		if now.Sub(e.lastSeen) > idleTimeout {
			r.removeSourceLocked(source, e)
		}
	}
	for source, b := range r.blocked {
		if now.Sub(b.at) > blockTimeout || (b.kick && now.Sub(b.at) > kickMuteWindow) {
			delete(r.blocked, source)
		}
	}
}

// Bind records which user the session at source authenticated as (legacy
// name-only binding, stable ClientID 0). Called for every connection the
// session opens, which doubles as a liveness ping.
func (r *Registry) Bind(user string, source string) {
	if source == "" {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	e := r.load(source)
	if user != "" {
		r.setEntryIdentityLocked(e, source, identity.Principal{Name: user})
	}
}

// BindIdentity records the principal fixed at authentication, including its
// stable ClientID and optional opaque auth generation, without changing the
// lifecycle token or closer.
func (r *Registry) BindIdentity(principal identity.Principal, source string) {
	if source == "" {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	if !principal.AuthValidForInbound(principal.AuthInbound()) {
		return
	}
	e := r.load(source)
	if principal.Name != "" || principal.ClientID != 0 || principal.AuthGeneration() != nil {
		r.setEntryIdentityLocked(e, source, principal)
	}
}

// Track stores the session transport, for protocols whose session has a closer
// of its own. Without one the session can only be muted, not closed.
func (r *Registry) Track(source string, closer io.Closer) {
	if source == "" {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	e := r.load(source)
	r.removeAuthGenIndexLocked(source, e.authGen)
	e.authGen = nil
	r.nextToken++
	e.closer = closer
	e.token = r.nextToken
}

// TrackIdentity atomically publishes the captured authentication principal and
// the carrier closer, returning a registration token. A new registration on a
// reused source clears an old mute and invalidates earlier tokens, so a delayed
// Unregister from the previous carrier cannot delete or re-block this one.
func (r *Registry) TrackIdentity(principal identity.Principal, source string, closer io.Closer) uint64 {
	if source == "" {
		return 0
	}
	r.access.Lock()
	defer r.access.Unlock()
	// Check validity under the same lock that revocation uses to remove
	// carriers: a token retired before registration is rejected, while a
	// registration that wins the lock before retirement is visible to the
	// revoke pass that runs after retirement.
	if !principal.AuthValidForInbound(principal.AuthInbound()) {
		return 0
	}
	e := r.load(source)
	if principal.Name != "" || principal.ClientID != 0 || principal.AuthGeneration() != nil {
		r.setEntryIdentityLocked(e, source, principal)
	}
	r.nextToken++
	e.token = r.nextToken
	e.closer = closer
	delete(r.blocked, source)
	return e.token
}

// Unregister removes source only if its current registration token matches.
// It deliberately leaves blocks untouched: a delayed callback from a revoked
// carrier must not lift a revocation mute; a new registration owns/clears its
// own block.
func (r *Registry) Unregister(source string, token uint64) {
	if source == "" || token == 0 {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	e := r.sources[source]
	if e == nil || e.token != token {
		return
	}
	r.removeSourceLocked(source, e)
}

// TrackCarrier registers one exact connection-bound carrier under a
// non-reusable key rather than a source address, so multiple carriers from the
// same source never overwrite each other and an old carrier's unregister cannot
// remove a new one. valid, when non-nil, is checked under the registry lock so
// a carrier invalidated by revocation cannot be re-registered by a late stream.
// The returned token matches UnregisterCarrier.
func (r *Registry) TrackCarrier(principal identity.Principal, key string, closer io.Closer, valid func() bool) uint64 {
	if key == "" || closer == nil {
		return 0
	}
	r.access.Lock()
	defer r.access.Unlock()
	if valid != nil && !valid() {
		return 0
	}
	if !principal.AuthValidForInbound(principal.AuthInbound()) {
		return 0
	}
	if _, exists := r.sources[key]; exists {
		return 0
	}
	e := r.load(key)
	e.exact = true
	if principal.Name != "" || principal.ClientID != 0 || principal.AuthGeneration() != nil {
		r.setEntryIdentityLocked(e, key, principal)
	}
	r.nextToken++
	e.token = r.nextToken
	e.closer = closer
	delete(r.blocked, key)
	return e.token
}

// UnregisterCarrier removes an exact carrier entry by its non-reusable key and
// token. It never touches address blocks or legacy source entries.
func (r *Registry) UnregisterCarrier(key string, token uint64) {
	if key == "" || token == 0 {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	e := r.sources[key]
	if e == nil || !e.exact || e.token != token {
		return
	}
	r.removeSourceLocked(key, e)
}

func (r *Registry) Untrack(source string) {
	if source == "" {
		return
	}
	r.access.Lock()
	defer r.access.Unlock()
	r.removeSourceLocked(source, r.sources[source])
	delete(r.blocked, source)
}

// Allowed reports whether connections from source may still be routed. A
// session that cannot be closed is muted here instead: nothing it opens is
// routed any more, so the removed user's traffic stops.
func (r *Registry) Allowed(source string) bool {
	if source == "" {
		return true
	}
	r.access.Lock()
	defer r.access.Unlock()
	b, blocked := r.blocked[source]
	if !blocked {
		return true
	}
	now := time.Now()
	if now.Sub(b.at) > blockTimeout {
		delete(r.blocked, source)
		return true
	}
	if b.kick && now.Sub(b.at) > kickMuteWindow {
		delete(r.blocked, source)
		return true
	}
	return false
}

// CloseUsers cuts the sessions of every user not in keep and lifts the block on
// the sessions of users that are in keep, so re-enabling a user takes effect
// without waiting for their session to die. Returns the number of sessions cut.
func (r *Registry) CloseUsers(keep map[string]struct{}) int {
	now := time.Now()

	r.access.Lock()
	var closers []pending
	cut := 0
	for source, e := range r.sources {
		if e.closer == nil && now.Sub(e.lastSeen) > idleTimeout {
			r.removeSourceLocked(source, e)
			delete(r.blocked, source)
			continue
		}
		if e.user == "" {
			continue
		}
		if _, ok := keep[e.user]; ok {
			delete(r.blocked, source)
			continue
		}
		cut++
		if e.closer != nil {
			invalidateExactCarrierBeforeUnlock(e)
			closers = append(closers, pending{source, e.closer, block{at: now, token: e.token}, e.exact})
			r.removeSourceLocked(source, e)
			delete(r.blocked, source)
			continue
		}
		r.blocked[source] = &block{at: now, token: e.token}
	}
	for source, b := range r.blocked {
		if now.Sub(b.at) > blockTimeout {
			delete(r.blocked, source)
		}
	}
	r.access.Unlock()

	// Outside the lock: closing a tracked session runs the inbound's own close
	// handler, which comes back through Untrack.
	r.runClosers(closers)
	return cut
}

// ExactCarrierInvalidator is implemented only by exact connection-bound
// carrier closers (quicgrace.Carrier). Registry calls it under the registry
// lock before removing an exact entry so a late stream sees the revoked state
// before close runs outside. Implementations must only perform an atomic
// invalidation and must never block or perform I/O. Legacy source closers are
// never called through this interface.
type ExactCarrierInvalidator interface {
	InvalidateExactCarrier()
}

func invalidateExactCarrierBeforeUnlock(e *entry) {
	if e == nil || !e.exact || e.closer == nil {
		return
	}
	if invalidator, ok := e.closer.(ExactCarrierInvalidator); ok {
		invalidator.InvalidateExactCarrier()
	}
}

func (r *Registry) runClosers(closers []pending) {
	for _, p := range closers {
		if err := p.closer.Close(); errors.Is(err, ErrNotClosed) {
			if p.exact {
				continue
			}
			r.access.Lock()
			// A reused source that registered a newer generation must not be
			// blocked by this old callback.
			if e := r.sources[p.source]; e == nil || e.token == p.block.token {
				b := p.block
				r.blocked[p.source] = &b
			}
			r.access.Unlock()
		}
	}
}

// ErrRemoved is reported to the close handler of a connection that a muted
// session tried to open.
var ErrRemoved = E.New("user removed from inbound")

// Reject drops a connection opened by a session whose user is gone.
func Reject(conn io.Closer, onClose N.CloseHandlerFunc) {
	common.Close(conn)
	if onClose != nil {
		onClose(ErrRemoved)
	}
}

// KickUserSessions disconnects a user who is still enabled. A session with a
// closer is cut outright; one without, or whose closer finds nothing, is muted
// instead. The mute lifts after kickMuteWindow, and that same session is then
// served again.
func (r *Registry) KickUserSessions(user string) int {
	if user == "" {
		return 0
	}
	now := time.Now()

	r.access.Lock()
	var closers []pending
	kicked := 0
	// Only this user's sources are visited; other users are never touched.
	indexed := r.byUser[user]
	sources := make([]string, 0, len(indexed))
	for source := range indexed {
		sources = append(sources, source)
	}
	for _, source := range sources {
		e := r.sources[source]
		if e == nil || e.user != user {
			continue
		}
		kicked++
		if e.closer != nil {
			invalidateExactCarrierBeforeUnlock(e)
			r.removeSourceLocked(source, e)
			delete(r.blocked, source)
			closers = append(closers, pending{source, e.closer, block{at: now, kick: true, token: e.token}, e.exact})
			continue
		}
		r.blocked[source] = &block{at: now, kick: true, token: e.token}
	}
	r.access.Unlock()

	r.runClosers(closers)
	return kicked
}

// CloseClients permanently revokes the protocol carriers of every listed
// stable ClientID using only the byClient index. ClientID 0/unmanaged entries
// are never matched. A carrier with a closer is removed and closed outside the
// lock; a carrier without one, or one whose closer cannot locate it
// (ErrNotClosed), is muted with permanent blockTimeout semantics.
func (r *Registry) CloseClients(clientIDs []uint64) int {
	return r.closeClients(clientIDs, false)
}

// KickClient actively disconnects one still-authorized stable ClientID using
// only the byClient index. Fallback mutes lift after kickMuteWindow; this is
// intentionally not permanent revocation semantics.
func (r *Registry) KickClient(clientID uint64) int {
	if clientID == 0 {
		return 0
	}
	return r.closeClients([]uint64{clientID}, true)
}

func (r *Registry) closeClients(clientIDs []uint64, kick bool) int {
	wanted := make(map[uint64]struct{}, len(clientIDs))
	for _, id := range clientIDs {
		if id != 0 {
			wanted[id] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return 0
	}
	now := time.Now()
	r.access.Lock()
	var closers []pending
	cut := 0
	for id := range wanted {
		indexed := r.byClient[id]
		if len(indexed) == 0 {
			continue
		}
		sources := make([]string, 0, len(indexed))
		for source := range indexed {
			sources = append(sources, source)
		}
		for _, source := range sources {
			e := r.sources[source]
			if e == nil || e.clientID != id {
				continue
			}
			cut++
			if e.closer != nil {
				invalidateExactCarrierBeforeUnlock(e)
				closers = append(closers, pending{source, e.closer, block{at: now, kick: kick, token: e.token}, e.exact})
				r.removeSourceLocked(source, e)
				delete(r.blocked, source)
				continue
			}
			r.blocked[source] = &block{at: now, kick: kick, token: e.token}
		}
	}
	r.access.Unlock()
	r.runClosers(closers)
	return cut
}

// CloseAuthGenerations closes carriers registered with exactly the retired
// authentication generations passed in. It uses the per-generation index, so
// other credentials/generations on the same inbound (and other inbounds) are
// never scanned or touched. Tokens must already be retired before calling:
// TrackIdentity rejects a retired token under the same lock, so a late
// registration cannot slip past this pass. Closers run outside the lock.
func (r *Registry) CloseAuthGenerations(generations []*identity.AuthGeneration) int {
	wanted := make(map[*identity.AuthGeneration]struct{}, len(generations))
	for _, gen := range generations {
		if gen != nil {
			wanted[gen] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return 0
	}
	now := time.Now()
	r.access.Lock()
	var closers []pending
	cut := 0
	for gen := range wanted {
		indexed := r.byAuthGen[gen]
		if len(indexed) == 0 {
			continue
		}
		sources := make([]string, 0, len(indexed))
		for source := range indexed {
			sources = append(sources, source)
		}
		for _, source := range sources {
			e := r.sources[source]
			if e == nil || e.authGen != gen {
				continue
			}
			cut++
			if e.closer != nil {
				invalidateExactCarrierBeforeUnlock(e)
				closers = append(closers, pending{source, e.closer, block{at: now, token: e.token}, e.exact})
				r.removeSourceLocked(source, e)
				delete(r.blocked, source)
				continue
			}
			r.blocked[source] = &block{at: now, token: e.token}
		}
	}
	r.access.Unlock()
	r.runClosers(closers)
	return cut
}
