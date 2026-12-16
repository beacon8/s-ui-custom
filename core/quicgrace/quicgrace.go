// Package quicgrace gives the panel a handle on the QUIC sessions of an
// inbound, which sing-quic otherwise keeps to itself.
//
// sing-quic's services listen through a single-use quic-go Transport, and
// closing it "abruptly terminates all existing connections, without sending a
// CONNECTION_CLOSE to the peers" (quic-go's own words). Each listener also has
// a fresh random stateless-reset key, so the listener that replaces it cannot
// reset the old connections either. A client therefore learns that the server
// is gone only from its idle timeout -- 30 seconds for hysteria -- every time
// the inbound is rebuilt or the core restarts (#1278).
//
// The same missing handle is why a QUIC session could only be muted, never
// closed, when its user was disconnected or removed (#1271).
//
// sing-quic hands listening to the TLS config when it implements its exported
// ServerConfig interface. Wrap returns such a config: it listens exactly as
// sing-quic would and keeps the connections it accepts. Closing the listener
// sends each of them a CONNECTION_CLOSE first, so clients reconnect at once,
// and Sessions closes one client's session on demand. No upstream code is
// copied or reached into.
package quicgrace

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/quic-go"
	"github.com/sagernet/quic-go/http3"
	qtls "github.com/sagernet/sing-quic"
	M "github.com/sagernet/sing/common/metadata"
	aTLS "github.com/sagernet/sing/common/tls"
)

// Options mirror the sing-quic ListenOptions a service would have passed; the
// ServerConfig hook does not carry them, so the inbound states them here.
type Options struct {
	DisableVersionNegotiationPackets bool
	StatelessReset                   bool
	// Sessions, when set, records every accepted connection and injects a
	// per-connection carrier token into quic-go's ConnContext so TCP stream
	// handlers can resolve the exact *quic.Conn carrier without using source
	// addresses or display names.
	Sessions *Sessions
}

// Wrap returns config with QUIC listening taken over. Everything else is
// config's own.
func Wrap(config aTLS.ServerConfig, options Options) aTLS.ServerConfig {
	if config == nil {
		return nil
	}
	return &serverConfig{ServerConfig: config, options: options}
}

type serverConfig struct {
	aTLS.ServerConfig
	options Options
}

var _ qtls.ServerConfig = (*serverConfig)(nil)

func (c *serverConfig) ConfigureHTTP3() {
	if inner, ok := c.ServerConfig.(qtls.ServerConfig); ok {
		inner.ConfigureHTTP3()
		return
	}
	if std, err := c.STDConfig(); err == nil {
		http3.ConfigureTLSConfig(std)
	}
}

func (c *serverConfig) Listen(conn net.PacketConn, config *quic.Config) (qtls.Listener, error) {
	if inner, ok := c.ServerConfig.(qtls.ServerConfig); ok {
		listener, err := inner.Listen(conn, config)
		if err != nil {
			return nil, err
		}
		return c.track(listener), nil
	}
	transport, std, err := c.transport(conn)
	if err != nil {
		return nil, err
	}
	listener, err := transport.Listen(std, config)
	if err != nil {
		return nil, qtls.WrapError(err)
	}
	return c.track(listener), nil
}

func (c *serverConfig) ListenEarly(conn net.PacketConn, config *quic.Config) (qtls.EarlyListener, error) {
	if inner, ok := c.ServerConfig.(qtls.ServerConfig); ok {
		listener, err := inner.ListenEarly(conn, config)
		if err != nil {
			return nil, err
		}
		return c.track(listener), nil
	}
	transport, std, err := c.transport(conn)
	if err != nil {
		return nil, err
	}
	listener, err := transport.ListenEarly(std, config)
	if err != nil {
		return nil, qtls.WrapError(err)
	}
	return c.track(listener), nil
}

// transport is the one sing-quic's ListenWithOptions builds.
func (c *serverConfig) transport(conn net.PacketConn) (*quic.Transport, *tls.Config, error) {
	std, err := c.STDConfig()
	if err != nil {
		return nil, nil, err
	}
	transport := &quic.Transport{Conn: conn, DisableVersionNegotiationPackets: c.options.DisableVersionNegotiationPackets}
	transport.SetSingleUse(true)
	if c.options.Sessions != nil {
		sessions := c.options.Sessions
		transport.ConnContext = func(ctx context.Context, info *quic.ClientInfo) (context.Context, error) {
			carrier := newCarrier(sessions)
			// The context passed to ConnContext is cancelled when the QUIC
			// connection closes or its handshake fails, including connections
			// that never reach Accept. Accepted connections stop this pre-accept
			// callback and are owned by the listener watcher instead, keeping one
			// context-exit cleanup entry per connection.
			carrier.setPreAcceptCleanup(context.AfterFunc(ctx, carrier.onContextDone))
			return context.WithValue(ctx, carrierContextKey{}, carrier), nil
		}
	}
	if c.options.StatelessReset {
		var key quic.StatelessResetKey
		if _, err := rand.Read(key[:]); err != nil {
			return nil, nil, err
		}
		transport.StatelessResetKey = &key
	}
	return transport, std, nil
}

func (c *serverConfig) track(inner acceptor) *listener {
	return &listener{acceptor: inner, sessions: c.options.Sessions, conns: make(map[*quic.Conn]struct{})}
}

type acceptor interface {
	Accept(ctx context.Context) (*quic.Conn, error)
	Close() error
	Addr() net.Addr
}

// listener remembers what it accepted until it is closed or the connection
// ends on its own.
type listener struct {
	acceptor
	sessions *Sessions
	mu       sync.Mutex
	conns    map[*quic.Conn]struct{}
	closed   bool
	accepted sync.WaitGroup
}

func (l *listener) Accept(ctx context.Context) (*quic.Conn, error) {
	for {
		conn, err := l.acceptor.Accept(ctx)
		if err != nil {
			return nil, err
		}
		carrier := carrierFromContext(conn.Context())
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			if carrier != nil {
				carrier.stopPreAcceptCleanup()
				carrier.onContextDone()
			}
			_ = conn.CloseWithError(0, "")
			return nil, quic.ErrServerClosed
		}
		if carrier != nil {
			if !carrier.bind(conn) {
				l.mu.Unlock()
				carrier.stopPreAcceptCleanup()
				carrier.onContextDone()
				_ = conn.CloseWithError(0, "")
				continue
			}
			if !carrier.stopPreAcceptCleanup() {
				// Pre-accept AfterFunc already started (connection context
				// closed concurrently): wait its cleanup, discard this conn.
				l.mu.Unlock()
				carrier.onContextDone()
				_ = conn.CloseWithError(0, "")
				continue
			}
		}
		if l.conns == nil {
			l.conns = make(map[*quic.Conn]struct{})
		}
		l.conns[conn] = struct{}{}
		l.accepted.Add(1)
		l.mu.Unlock()
		l.sessions.add(conn)
		go func(conn *quic.Conn, carrier *Carrier) {
			defer l.accepted.Done()
			<-conn.Context().Done()
			if carrier != nil {
				carrier.onContextDone()
			}
			l.mu.Lock()
			delete(l.conns, conn)
			l.mu.Unlock()
			l.sessions.remove(conn)
		}(conn, carrier)
		return conn, nil
	}
}

// Close sends every accepted connection a CONNECTION_CLOSE (application error
// 0, no reason: nothing for a prober to read), waits for connection watchers
// to release session/carrier/registry state, then closes the listener and its
// transport.
func (l *listener) Close() error {
	l.mu.Lock()
	l.closed = true
	conns := make([]*quic.Conn, 0, len(l.conns))
	for conn := range l.conns {
		conns = append(conns, conn)
	}
	l.mu.Unlock()
	var wg sync.WaitGroup
	for _, conn := range conns {
		wg.Go(func() { _ = conn.CloseWithError(0, "") })
	}
	wg.Wait()
	l.accepted.Wait()
	return l.acceptor.Close()
}

// Sessions holds the live QUIC connections and exact connection carriers of
// one inbound, across every listener it opens.
type Sessions struct {
	mu       sync.Mutex
	conns    map[*quic.Conn]struct{}
	carriers map[*Carrier]struct{}
}

func NewSessions() *Sessions {
	return &Sessions{
		conns:    make(map[*quic.Conn]struct{}),
		carriers: make(map[*Carrier]struct{}),
	}
}

func (s *Sessions) add(conn *quic.Conn) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.conns == nil {
		s.conns = make(map[*quic.Conn]struct{})
	}
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
}

func (s *Sessions) remove(conn *quic.Conn) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
}

func (s *Sessions) addCarrier(c *Carrier) {
	if s == nil || c == nil {
		return
	}
	s.mu.Lock()
	if s.carriers == nil {
		s.carriers = make(map[*Carrier]struct{})
	}
	s.carriers[c] = struct{}{}
	s.mu.Unlock()
}

func (s *Sessions) removeCarrier(c *Carrier) {
	if s == nil || c == nil {
		return
	}
	s.mu.Lock()
	delete(s.carriers, c)
	s.mu.Unlock()
}

// carrierCount returns the number of live pending/bound carrier tokens; test
// and diagnostic helper for handshake-failure/exit cleanup.
func (s *Sessions) carrierCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.carriers)
}

func (s *Sessions) connCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// LiveConnections reports the number of accepted QUIC connections currently
// tracked by this inbound (diagnostics/tests; no billing/identity semantics).
func (s *Sessions) LiveConnections() int { return s.connCount() }

// LiveCarriers reports live pending/bound underlay carrier tokens, including
// handshake-in-progress connections not yet accepted (diagnostics/tests).
func (s *Sessions) LiveCarriers() int { return s.carrierCount() }

// Closer returns a closer for the session of the client at source, in the
// form sing-quic reports it to the inbound. The address is matched when the
// closer runs, not now: a hysteria2 client with port hopping moves its
// session to a new port every few seconds. Finding none, it reports
// usersession.ErrNotClosed so the registry mutes the address instead.
func (s *Sessions) Closer(source string) io.Closer {
	return &sessionCloser{sessions: s, source: source}
}

type sessionCloser struct {
	sessions *Sessions
	source   string
}

func (c *sessionCloser) Close() error {
	c.sessions.mu.Lock()
	var matched []*quic.Conn
	for conn := range c.sessions.conns {
		if M.SocksaddrFromNet(conn.RemoteAddr()).Unwrap().String() != c.source {
			continue
		}
		if carrier := carrierFromContext(conn.Context()); carrier != nil {
			// Claim the irreversible legacy-close disposition atomically against
			// exact carrier registration. Exact-registered carriers are skipped;
			// if legacy wins selection first, later exact registration is rejected.
			if !carrier.claimLegacyClose() {
				continue
			}
		}
		matched = append(matched, conn)
	}
	c.sessions.mu.Unlock()
	if len(matched) == 0 {
		return usersession.ErrNotClosed
	}
	if hook := currentLegacySelectionHook(); hook != nil {
		hook(c.source)
	}
	for _, conn := range matched {
		_ = conn.CloseWithError(0, "")
	}
	return nil
}

var carrierSequence atomic.Uint64

type legacySelectionHookBox struct {
	fn func(source string)
}

type carrierDetachHookBox struct {
	fn func(c *Carrier)
}

var legacySelectionHook atomic.Pointer[legacySelectionHookBox]
var carrierDetachHook atomic.Pointer[carrierDetachHookBox]

func currentLegacySelectionHook() func(source string) {
	if box := legacySelectionHook.Load(); box != nil {
		return box.fn
	}
	return nil
}

func currentCarrierDetachHook() func(c *Carrier) {
	if box := carrierDetachHook.Load(); box != nil {
		return box.fn
	}
	return nil
}

func setLegacySelectionHookForTest(fn func(source string)) {
	if fn == nil {
		legacySelectionHook.Store(nil)
		return
	}
	legacySelectionHook.Store(&legacySelectionHookBox{fn: fn})
}

func setCarrierDetachHookForTest(fn func(c *Carrier)) {
	if fn == nil {
		carrierDetachHook.Store(nil)
		return
	}
	carrierDetachHook.Store(&carrierDetachHookBox{fn: fn})
}

type carrierContextKey struct{}

// Carrier is one exact QUIC connection carrier. Its key is a process-local,
// non-reusable token attached through quic.Transport.ConnContext; protocols
// resolve it from stream.Context() (through bounded transparent Upstream
// wrappers) instead of matching source addresses or display names. The carrier
// is registered once in usersession.Registry and unregistered when the QUIC
// connection exits, not when individual streams close.
type Carrier struct {
	sessions *Sessions
	key      string

	mu            sync.Mutex
	conn          *quic.Conn
	bound         bool
	cleaned       bool
	legacyClosing bool
	registry      *usersession.Registry
	token         uint64
	invalidated   atomic.Bool
	exactTracked  atomic.Bool
	preAcceptStop func() bool
	cleanupOnce   sync.Once
	cleanupConn   *quic.Conn
}

func newCarrier(sessions *Sessions) *Carrier {
	seq := carrierSequence.Add(1)
	carrier := &Carrier{
		sessions: sessions,
		key:      "\x00quic-carrier:" + strconv.FormatUint(seq, 10),
	}
	sessions.addCarrier(carrier)
	return carrier
}

func carrierFromContext(ctx context.Context) *Carrier {
	if ctx == nil {
		return nil
	}
	carrier, _ := ctx.Value(carrierContextKey{}).(*Carrier)
	return carrier
}

// CarrierFromConn resolves the exact QUIC carrier from a stream connection
// exposed by sing-quic. It checks bounded transparent Upstream() wrappers and
// the stream Context() derived from quic.Transport.ConnContext; it never
// matches by address/name/ID and returns nil for UDP packet wrappers or inner
// listener paths without ConnContext.
func CarrierFromConn(conn any) *Carrier {
	for depth := 0; depth < 16 && conn != nil; depth++ {
		if provider, ok := conn.(interface{ Context() context.Context }); ok {
			if carrier := carrierFromContext(provider.Context()); carrier != nil {
				return carrier
			}
		}
		upstream, ok := conn.(interface{ Upstream() any })
		if !ok {
			return nil
		}
		conn = upstream.Upstream()
	}
	return nil
}

func (c *Carrier) setPreAcceptCleanup(stop func() bool) {
	if c == nil {
		if stop != nil {
			stop()
		}
		return
	}
	c.mu.Lock()
	if c.cleaned {
		c.mu.Unlock()
		if stop != nil {
			stop()
		}
		return
	}
	c.preAcceptStop = stop
	c.mu.Unlock()
}

func (c *Carrier) stopPreAcceptCleanup() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	stop := c.preAcceptStop
	c.preAcceptStop = nil
	c.mu.Unlock()
	if stop == nil {
		return true
	}
	return stop()
}

func (c *Carrier) bind(conn *quic.Conn) bool {
	if c == nil || conn == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalidated.Load() || c.cleaned || c.bound {
		return false
	}
	c.conn = conn
	c.bound = true
	return true
}

// InvalidateExactCarrier synchronously makes an exact carrier permanently
// unusable for late stream registration. usersession.Registry calls it under
// its registry lock, only for exact entries, and it performs only an atomic
// store. Legacy source closers are never called this way.
func (c *Carrier) InvalidateExactCarrier() {
	if c != nil {
		c.invalidated.Store(true)
	}
}

// Invalidate is kept as an exact-carrier compatibility alias for
// InvalidateExactCarrier; it also performs only an atomic store.
func (c *Carrier) Invalidate() {
	c.InvalidateExactCarrier()
}

// ExactTracked reports whether this carrier was registered through the exact
// connection-bound path in a usersession Registry.
func (c *Carrier) ExactTracked() bool {
	return c != nil && c.exactTracked.Load()
}

// claimLegacyClose atomically decides between legacy source-close disposition
// and exact carrier registration while holding the carrier mutex. If legacy
// claimed first (legacyClosing/invalidated set), EnsureTracked cannot publish
// a later registry entry; if exact registration already committed, this
// returns false and the legacy source closer must skip the connection.
func (c *Carrier) claimLegacyClose() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cleaned || c.invalidated.Load() || c.exactTracked.Load() || c.registry != nil {
		return false
	}
	c.legacyClosing = true
	c.invalidated.Store(true)
	return true
}

// EnsureTracked registers this carrier once with registry under its unique key
// and returns the registry token for every stream of the same carrier. A
// revoked/closed/legacy-closing carrier rejects late streams and can never be
// re-registered; connection exit unregisters the carrier independently of
// stream closes.
func (c *Carrier) EnsureTracked(registry *usersession.Registry, principal identity.Principal) (uint64, bool) {
	if c == nil || registry == nil || c.invalidated.Load() {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invalidated.Load() || c.cleaned || c.legacyClosing || !c.bound || c.conn == nil {
		return 0, false
	}
	if c.registry != nil {
		if c.registry != registry {
			return 0, false
		}
		return c.token, c.token != 0 && !c.invalidated.Load()
	}
	token := registry.TrackCarrier(principal, c.key, c, func() bool {
		return !c.invalidated.Load()
	})
	if token == 0 {
		return 0, false
	}
	c.registry = registry
	c.token = token
	c.exactTracked.Store(true)
	return token, true
}

// Close permanently invalidates and closes this exact QUIC connection outside
// all registry/session locks. It is idempotent and returns nil even when the
// connection already exited, so a stale close never mutes a reused address;
// it never closes any other carrier.
func (c *Carrier) Close() error {
	if c == nil {
		return nil
	}
	c.invalidated.Store(true)
	if conn, owner := c.cleanup(); owner && conn != nil {
		_ = conn.CloseWithError(0, "")
	}
	return nil
}

// onContextDone runs when quic-go cancels the connection context (natural
// exit, CloseWithError, listener Close, or handshake failure before Accept).
func (c *Carrier) onContextDone() {
	if c == nil {
		return
	}
	c.cleanup()
}

// cleanup detaches carrier state, unregisters the registry entry and removes
// session/carrier indexes exactly once. It returns the bound connection and
// whether this caller owned the cleanup. Network CloseWithError is performed
// only by the owning Carrier.Close after cleanupOnce returns, outside all locks,
// so context callbacks and explicit closes can never wait on each other. Any
// concurrent cleanup path waits inside sync.Once until the first owner finishes
// the actual index release before returning.
func (c *Carrier) cleanup() (conn *quic.Conn, owner bool) {
	if c == nil {
		return nil, false
	}
	c.cleanupOnce.Do(func() {
		owner = true
		c.invalidated.Store(true)
		c.mu.Lock()
		conn = c.conn
		registry := c.registry
		token := c.token
		c.conn = nil
		c.registry = nil
		c.token = 0
		c.bound = false
		c.cleaned = true
		c.preAcceptStop = nil
		c.mu.Unlock()
		if hook := currentCarrierDetachHook(); hook != nil {
			hook(c)
		}
		if registry != nil && token != 0 {
			registry.UnregisterCarrier(c.key, token)
		}
		if c.sessions != nil {
			c.sessions.removeCarrier(c)
			if conn != nil {
				c.sessions.remove(conn)
			}
		}
		c.mu.Lock()
		c.cleanupConn = conn
		c.mu.Unlock()
	})
	c.mu.Lock()
	conn = c.cleanupConn
	c.mu.Unlock()
	return conn, owner
}
