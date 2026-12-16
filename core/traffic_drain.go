package core

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/sagernet/sing-box/adapter"
	N "github.com/sagernet/sing/common/network"
)

// Traffic drain is a per-SessionTracker admission/completion gate for a
// future old-tracker stop/drain flow. It is inert unless SealTrafficDrain is
// called: normal Start/Stop, cron, accounting consumers and the existing
// session/counter fast paths are unchanged. Candidate registration happens at
// RoutedConnection/RoutedPacketConnection time under the existing tracker
// access lock; no per-byte lock or diagnostic hook is added.
type trafficDrainNetwork uint8

const (
	trafficDrainNetworkNone trafficDrainNetwork = iota
	trafficDrainNetworkTCP
	trafficDrainNetworkPacket
)

type trafficDrainCandidateState uint8

const (
	trafficDrainCandidateNone trafficDrainCandidateState = iota
	trafficDrainCandidateUnhanded
	trafficDrainCandidateManagedTCP
	trafficDrainCandidateCompletedTCP
	trafficDrainCandidateManagedPacket
	trafficDrainCandidateCompletedPacket
	trafficDrainCandidateRejected
	trafficDrainCandidateUnprovableClosed
	trafficDrainCandidatePacketUnprovable
)

type trafficDrainCandidate struct {
	network trafficDrainNetwork
	state   trafficDrainCandidateState
}

// trafficDrainState is owned by SessionTracker and guarded by SessionTracker.access.
// Counts are aggregate scalars; closed non-manager paths never stay as
// per-connection map entries. All fields are bounded integer counters.
type trafficDrainState struct {
	sealed            bool
	unhanded          int
	inFlightTCP       int
	inFlightPacket    int
	completedPacket   int
	rejected          int
	completedTCP      int
	unprovableClosed  int
	packetUnsupported int
	waitCh            chan struct{}
}

// TrafficDrainStatus is an atomic snapshot of the private drain primitive.
// Sealed is sticky. Unhanded means candidates registered by the tracker but
// not yet taken over by the ConnectionManager wrapper; InFlightTCP means
// taken over and waiting for the original TCP onClose. InFlightPacket tracks
// opted-in packets waiting for both copy directions. Rejected means sealed
// before countable I/O; UnprovableClosed and PacketUnsupported mean the gate
// cannot prove byte-count completion and WaitTrafficDrain will fail closed.
type TrafficDrainStatus struct {
	Sealed            bool
	Unhanded          int
	InFlightTCP       int
	InFlightPacket    int
	CompletedPacket   int
	Rejected          int
	CompletedTCP      int
	UnprovableClosed  int
	PacketUnsupported int
}

var (
	ErrTrafficDrainNotSealed         = errors.New("traffic drain is not sealed")
	ErrTrafficDrainUnprovable        = errors.New("traffic drain has unprovable closed connections")
	ErrTrafficDrainPacketUnsupported = errors.New("traffic drain cannot prove packet connection completion")
	errTrafficDrainSealed            = errors.New("traffic connection admission sealed")
	errTrafficDrainRejected          = errors.New("traffic drain candidate rejected")
	errTrafficDrainAlreadyResolved   = errors.New("traffic drain candidate already resolved")
	errTrafficDrainNetworkMismatch   = errors.New("traffic drain candidate network mismatch")
)

func (t *SessionTracker) trafficDrainIsSealed() bool {
	if t == nil {
		return false
	}
	t.access.Lock()
	defer t.access.Unlock()
	return t.trafficDrain.sealed
}

func (t *SessionTracker) notifyTrafficDrainLocked() {
	if t.trafficDrain.waitCh != nil {
		close(t.trafficDrain.waitCh)
		t.trafficDrain.waitCh = nil
	}
}

func (t *SessionTracker) trafficDrainStatusLocked() TrafficDrainStatus {
	return TrafficDrainStatus{
		Sealed:            t.trafficDrain.sealed,
		Unhanded:          t.trafficDrain.unhanded,
		InFlightTCP:       t.trafficDrain.inFlightTCP,
		InFlightPacket:    t.trafficDrain.inFlightPacket,
		CompletedPacket:   t.trafficDrain.completedPacket,
		Rejected:          t.trafficDrain.rejected,
		CompletedTCP:      t.trafficDrain.completedTCP,
		UnprovableClosed:  t.trafficDrain.unprovableClosed,
		PacketUnsupported: t.trafficDrain.packetUnsupported,
	}
}

// SealTrafficDrain closes the gate for future routes on this tracker. It is
// idempotent and does not call Stop, close sessions, settle accounting or
// wait for anything. Existing admitted/registered candidates remain owned by
// their state machine until resolved or reported by WaitTrafficDrain.
func (t *SessionTracker) SealTrafficDrain() {
	if t == nil {
		return
	}
	t.access.Lock()
	if !t.trafficDrain.sealed {
		t.trafficDrain.sealed = true
		t.notifyTrafficDrainLocked()
	}
	t.access.Unlock()
}

// TrafficDrainStatus returns a snapshot of the gate without modifying it.
func (t *SessionTracker) TrafficDrainStatus() TrafficDrainStatus {
	if t == nil {
		return TrafficDrainStatus{}
	}
	t.access.Lock()
	defer t.access.Unlock()
	return t.trafficDrainStatusLocked()
}

// WaitTrafficDrain waits for registered candidates to resolve. It requires a
// prior SealTrafficDrain. It succeeds only when no unhanded candidate remains,
// no ConnectionManager-taken connection is in flight, and no unprovable
// closed or packet path has made completion unprovable. The TCP and opted-in
// packet completion boundaries leave each source either strongly held or
// already observed, so the final sample can read completed writes even before
// finalizers run.
// Unprovable/packet failures are sticky scalar failures (bounded and immediate,
// not per-connection accumulation). Cancellation and timeout are retryable and
// never release a lease or mark anything drained.
func (t *SessionTracker) WaitTrafficDrain(ctx context.Context) (TrafficDrainStatus, error) {
	if t == nil {
		return TrafficDrainStatus{}, ErrTrafficDrainNotSealed
	}
	for {
		t.access.Lock()
		status := t.trafficDrainStatusLocked()
		if !status.Sealed {
			t.access.Unlock()
			return status, ErrTrafficDrainNotSealed
		}
		if status.UnprovableClosed > 0 || status.PacketUnsupported > 0 {
			t.access.Unlock()
			var errs []error
			if status.UnprovableClosed > 0 {
				errs = append(errs, fmt.Errorf("%w: closed=%d", ErrTrafficDrainUnprovable, status.UnprovableClosed))
			}
			if status.PacketUnsupported > 0 {
				errs = append(errs, fmt.Errorf("%w: packets=%d", ErrTrafficDrainPacketUnsupported, status.PacketUnsupported))
			}
			return status, errors.Join(errs...)
		}
		if status.Unhanded == 0 && status.InFlightTCP == 0 && status.InFlightPacket == 0 {
			t.access.Unlock()
			return status, nil
		}
		if t.trafficDrain.waitCh == nil {
			t.trafficDrain.waitCh = make(chan struct{})
		}
		waitCh := t.trafficDrain.waitCh
		unhanded, tcp, packet := status.Unhanded, status.InFlightTCP, status.InFlightPacket
		t.access.Unlock()
		select {
		case <-ctx.Done():
			t.access.Lock()
			status = t.trafficDrainStatusLocked()
			t.access.Unlock()
			return status, fmt.Errorf("traffic drain incomplete (unhanded=%d in_flight_tcp=%d in_flight_packet=%d): %w", unhanded, tcp, packet, ctx.Err())
		case <-waitCh:
		}
	}
}

// registerTrafficDrainCandidateLocked records the route candidate under the
// same tracker lock that publishes the session/counters.
func (t *SessionTracker) registerTrafficDrainCandidateLocked(session *Session, network string) {
	candidate := trafficDrainCandidate{state: trafficDrainCandidateUnhanded}
	if network == N.NetworkUDP {
		candidate.network = trafficDrainNetworkPacket
	} else {
		candidate.network = trafficDrainNetworkTCP
	}
	session.trafficDrain = candidate
	t.trafficDrain.unhanded++
}

func (t *SessionTracker) rejectUnhandedTrafficDrainCandidate(session *Session) {
	if t == nil || session == nil {
		return
	}
	t.access.Lock()
	defer t.access.Unlock()
	candidate := &session.trafficDrain
	if candidate.network != trafficDrainNetworkNone && candidate.state == trafficDrainCandidateUnhanded {
		candidate.state = trafficDrainCandidateRejected
		t.trafficDrain.unhanded--
		t.trafficDrain.rejected++
		t.notifyTrafficDrainLocked()
	}
}

// leaveTrafficDrainCandidateLocked records a closed/unlinked session. A
// connection taken over by the TCP manager keeps its lease until wrapped
// onClose; an unhanded connection closed outside the manager is sticky
// unprovable (it may have been a bypass handler), never silently drained.
func (t *SessionTracker) leaveTrafficDrainCandidateLocked(session *Session) {
	candidate := &session.trafficDrain
	if candidate.network == trafficDrainNetworkNone {
		return
	}
	switch candidate.state {
	case trafficDrainCandidateUnhanded:
		t.trafficDrain.unhanded--
		if candidate.network == trafficDrainNetworkPacket {
			candidate.state = trafficDrainCandidatePacketUnprovable
			t.trafficDrain.packetUnsupported++
		} else {
			candidate.state = trafficDrainCandidateUnprovableClosed
			t.trafficDrain.unprovableClosed++
		}
		t.notifyTrafficDrainLocked()
	case trafficDrainCandidateManagedTCP, trafficDrainCandidateManagedPacket:
		// Keep the lease. Closing the original connection is not completion.
	}
}

func (t *SessionTracker) takeOverTrafficDrainTCP(session *Session) error {
	if t == nil || session == nil {
		return errTrafficDrainNetworkMismatch
	}
	t.access.Lock()
	defer t.access.Unlock()
	candidate := &session.trafficDrain
	if candidate.network != trafficDrainNetworkTCP {
		return errTrafficDrainNetworkMismatch
	}
	switch candidate.state {
	case trafficDrainCandidateUnhanded:
		if t.trafficDrain.sealed {
			candidate.state = trafficDrainCandidateRejected
			t.trafficDrain.unhanded--
			t.trafficDrain.rejected++
			t.notifyTrafficDrainLocked()
			return errTrafficDrainSealed
		}
		candidate.state = trafficDrainCandidateManagedTCP
		t.trafficDrain.unhanded--
		t.trafficDrain.inFlightTCP++
		t.notifyTrafficDrainLocked()
		return nil
	case trafficDrainCandidateRejected:
		return errTrafficDrainSealed
	case trafficDrainCandidateUnprovableClosed:
		return ErrTrafficDrainUnprovable
	default:
		return errTrafficDrainAlreadyResolved
	}
}

func (t *SessionTracker) completeTrafficDrainTCP(session *Session) {
	if t == nil || session == nil {
		return
	}
	t.access.Lock()
	defer t.access.Unlock()
	candidate := &session.trafficDrain
	if candidate.network == trafficDrainNetworkTCP && candidate.state == trafficDrainCandidateManagedTCP {
		// Unlink may precede the last write. If this drops the final source
		// reference, fold the atomics before making the completion visible.
		if t.sessions[session.ID] != session {
			session.releaseUsageSourceLocked()
		}
		candidate.state = trafficDrainCandidateCompletedTCP
		t.trafficDrain.inFlightTCP--
		t.trafficDrain.completedTCP++
		t.notifyTrafficDrainLocked()
	}
}

// handlePacketDrainEntry is a single atomic critical section for sealed
// admission versus packet-unprovable marking; unlike the round-2 diagnostic
// isSealed + markPacketUnsupported sequence there is no split lock.
func (t *SessionTracker) handlePacketDrainEntry(session *Session, managed bool) error {
	if t == nil || session == nil {
		return errTrafficDrainNetworkMismatch
	}
	t.access.Lock()
	defer t.access.Unlock()
	candidate := &session.trafficDrain
	if candidate.network != trafficDrainNetworkPacket {
		return errTrafficDrainNetworkMismatch
	}
	switch candidate.state {
	case trafficDrainCandidateUnhanded:
		if t.trafficDrain.sealed {
			candidate.state = trafficDrainCandidateRejected
			t.trafficDrain.unhanded--
			t.trafficDrain.rejected++
			t.notifyTrafficDrainLocked()
			return errTrafficDrainSealed
		}
		t.trafficDrain.unhanded--
		if managed {
			candidate.state = trafficDrainCandidateManagedPacket
			t.trafficDrain.inFlightPacket++
		} else {
			candidate.state = trafficDrainCandidatePacketUnprovable
			t.trafficDrain.packetUnsupported++
		}
		t.notifyTrafficDrainLocked()
		return nil
	case trafficDrainCandidatePacketUnprovable:
		if managed {
			return ErrTrafficDrainPacketUnsupported
		}
		if t.trafficDrain.sealed {
			return errTrafficDrainSealed
		}
		return nil
	default:
		return errTrafficDrainRejected
	}
}

type trafficDrainRejectedConn struct {
	net.Conn
	tracker *SessionTracker
}

func (c *trafficDrainRejectedConn) Upstream() any { return c.Conn }

type trafficDrainRejectedPacketConn struct {
	N.PacketConn
	tracker *SessionTracker
}

func (c *trafficDrainRejectedPacketConn) Upstream() any { return c.PacketConn }

type trafficDrainLookup struct {
	tracker        *SessionTracker
	session        *Session
	network        trafficDrainNetwork
	rejectedMarker bool
}

// lookupTrafficDrainConn follows only core-owned wrapper types and public
// Upstream() methods; it does not use reflection, unsafe or private fields.
// An opaque wrapper that hides sessionConn/sessionPacketConn returns !ok and
// the candidate stays unhanded (never silently drained).
func lookupTrafficDrainConn(conn any) (trafficDrainLookup, bool) {
	current := conn
	for depth := 0; depth < 64 && current != nil; depth++ {
		switch typed := current.(type) {
		case *sessionConn:
			if typed.tracker != nil && typed.session != nil {
				return trafficDrainLookup{tracker: typed.tracker, session: typed.session, network: trafficDrainNetworkTCP}, true
			}
			return trafficDrainLookup{}, false
		case *sessionPacketConn:
			if typed.tracker != nil && typed.session != nil {
				return trafficDrainLookup{tracker: typed.tracker, session: typed.session, network: trafficDrainNetworkPacket}, true
			}
			return trafficDrainLookup{}, false
		case *trafficDrainRejectedConn:
			if typed.tracker != nil {
				return trafficDrainLookup{tracker: typed.tracker, rejectedMarker: true}, true
			}
			return trafficDrainLookup{}, false
		case *trafficDrainRejectedPacketConn:
			if typed.tracker != nil {
				return trafficDrainLookup{tracker: typed.tracker, rejectedMarker: true}, true
			}
			return trafficDrainLookup{}, false
		}
		upstream, ok := current.(interface{ Upstream() any })
		if !ok {
			return trafficDrainLookup{}, false
		}
		current = upstream.Upstream()
	}
	return trafficDrainLookup{}, false
}

func trafficDrainOnceCallback(onClose N.CloseHandlerFunc) N.CloseHandlerFunc {
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			if onClose != nil {
				onClose(err)
			}
		})
	}
}

// trafficDrainConnectionManager embeds and delegates the original public
// adapter.ConnectionManager. Only the two public connection entrypoints are
// intercepted: NewConnection admits/releases protected TCP candidates around
// the original copy/onClose. The optional managed packet path admits a lease
// only for the fixed route manager and a directly owned session wrapper.
// All copying, counting, and lifecycle callbacks stay in the original manager.
type trafficDrainConnectionManager struct {
	adapter.ConnectionManager
	tracker          *SessionTracker
	localPacketDrain bool
}

func newTrafficDrainConnectionManager(base adapter.ConnectionManager, tracker *SessionTracker) *trafficDrainConnectionManager {
	return &trafficDrainConnectionManager{ConnectionManager: base, tracker: tracker}
}

func (m *trafficDrainConnectionManager) NewConnection(ctx context.Context, this N.Dialer, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if m == nil || m.ConnectionManager == nil || m.tracker == nil || conn == nil {
		if m != nil && m.ConnectionManager != nil {
			m.ConnectionManager.NewConnection(ctx, this, conn, metadata, onClose)
		}
		return
	}
	lookup, ok := lookupTrafficDrainConn(conn)
	if !ok || lookup.tracker != m.tracker {
		m.ConnectionManager.NewConnection(ctx, this, conn, metadata, onClose)
		return
	}
	if lookup.rejectedMarker {
		_ = N.CloseOnHandshakeFailure(conn, trafficDrainOnceCallback(onClose), errTrafficDrainSealed)
		return
	}
	if lookup.network != trafficDrainNetworkTCP {
		_ = N.CloseOnHandshakeFailure(conn, trafficDrainOnceCallback(onClose), errTrafficDrainNetworkMismatch)
		return
	}
	if err := m.tracker.takeOverTrafficDrainTCP(lookup.session); err != nil {
		_ = N.CloseOnHandshakeFailure(conn, trafficDrainOnceCallback(onClose), err)
		return
	}
	var once sync.Once
	originalOnClose := onClose
	wrappedOnClose := func(copyErr error) {
		once.Do(func() {
			m.tracker.completeTrafficDrainTCP(lookup.session)
			if originalOnClose != nil {
				originalOnClose(copyErr)
			}
		})
	}
	m.ConnectionManager.NewConnection(ctx, this, conn, metadata, wrappedOnClose)
}

func (m *trafficDrainConnectionManager) NewPacketConnection(ctx context.Context, this N.Dialer, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if m == nil || m.ConnectionManager == nil || m.tracker == nil || conn == nil {
		if m != nil && m.ConnectionManager != nil {
			m.ConnectionManager.NewPacketConnection(ctx, this, conn, metadata, onClose)
		}
		return
	}
	lookup, ok := lookupTrafficDrainConn(conn)
	if !ok || lookup.tracker != m.tracker {
		m.ConnectionManager.NewPacketConnection(ctx, this, conn, metadata, onClose)
		return
	}
	if lookup.rejectedMarker {
		_ = N.CloseOnHandshakeFailure(conn, trafficDrainOnceCallback(onClose), errTrafficDrainSealed)
		return
	}
	if lookup.network != trafficDrainNetworkPacket {
		_ = N.CloseOnHandshakeFailure(conn, trafficDrainOnceCallback(onClose), errTrafficDrainNetworkMismatch)
		return
	}
	managed := m.canDrainLocalPacket(conn)
	if err := m.tracker.handlePacketDrainEntry(lookup.session, managed); err != nil {
		_ = N.CloseOnHandshakeFailure(conn, trafficDrainOnceCallback(onClose), err)
		return
	}
	if !managed {
		m.ConnectionManager.NewPacketConnection(ctx, this, conn, metadata, onClose)
		return
	}
	witness := &trafficDrainPacketConn{PacketConn: conn, tracker: m.tracker, session: lookup.session}
	m.ConnectionManager.NewPacketConnection(ctx, this, witness, metadata, onClose)
	if !witness.copyStarted.Load() {
		// The manager returned from setup failure before starting either copy.
		m.tracker.completeLocalPacketDrain(lookup.session)
	}
}
