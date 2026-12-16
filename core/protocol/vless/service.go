package vless

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"github.com/alireza0/s-ui/core/identity"

	"github.com/sagernet/sing-box/option"
	vmess "github.com/sagernet/sing-vmess"
	singvless "github.com/sagernet/sing-vmess/vless"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	"github.com/gofrs/uuid/v5"
)

// The wire-facing serverConn/serverPacketConn and request/vision/UDP/mux flow
// reuse the exported pieces of github.com/sagernet/sing-vmess
// v0.2.9-0.20261019223527-a0c58542bd9d/vless (ReadRequest, NewVisionConn,
// vmess.HandleMuxConnection). The upstream Service itself cannot be used as an
// immutable snapshot here: its NewConnection receiver holds the full user map
// across a blocked slow-client ReadRequest, pinning one old full table per hot
// update; this local snapshot is loaded only after ReadRequest completes and
// lookup returns a value copy, so slow handshakes and long-lived mux carriers
// never retain an old full auth table.

// authRecord is one immutable effective VLESS credential binding. It is only
// referenced through the atomically published authSnapshot, never mutated.
type authRecord struct {
	principal identity.Principal
	flow      string
	origin    UsageOrigin
}

type authSnapshot struct {
	byUUID map[[16]byte]authRecord
}

// errVLESSAuthRejected deliberately carries no request UUID, flow or raw auth
// payload, so a rejected old credential cannot leak those values through logs
// or public errors. Non-auth protocol/read errors keep their own diagnostics.
var errVLESSAuthRejected = E.New("vless authentication rejected")

var errVLESSAuthSealed = E.New("vless inbound authentication table is sealed for structural handover")

// updateHooks is unexported test instrumentation for deterministic barriers;
// production UpdateUsers always passes nil and takes no hooks.
type updateHooks struct {
	beforeLock         func()
	afterFirstIdentity func()
}

// service publishes an immutable effective auth table and binds each current
// credential to an opaque process-local generation token. UpdateUsers
// serializes whole-table construction and publication under an in-memory lock
// (never across network I/O); NewConnection reads the request first, then loads
// one snapshot and returns a value copy of the matched record.
type service struct {
	logger     logger.Logger
	handler    singvless.Handler
	inbound    string
	identities *identity.Registry
	bindUsage  func(context.Context, UsageOrigin) context.Context

	mu           sync.Mutex
	snapshot     atomic.Pointer[authSnapshot]
	pendingStale []*identity.AuthGeneration
	sealed       bool
}

func newService(logger logger.Logger, handler singvless.Handler, inbound string, identities *identity.Registry) *service {
	return &service{
		logger:     logger,
		handler:    handler,
		inbound:    inbound,
		identities: identities,
	}
}

// UpdateUsers constructs and publishes the next effective auth table as one
// ordered transaction: the identity registry is captured once with Acquire
// before the first row is resolved, so a concurrent Replace can never mix two
// stable-ID versions inside one table; concurrent UpdateUsers/revoke calls are
// serialized from construction through publication. Entries whose normalized
// UUID, stable ClientID and effective flow are unchanged reuse their existing
// generation token; only tokens actually replaced or removed join pendingStale
// so revoke does not rescan all active/known credentials. Display name is not
// part of credential identity.
func (s *service) UpdateUsers(users []option.VLESSUser) error {
	return s.updateUsers(users, nil)
}

func (s *service) updateUsers(users []option.VLESSUser, hooks *updateHooks) error {
	return s.updateUsersWithOrigins(users, usageOrigins{}, hooks)
}

func (s *service) updateUsersWithOrigins(users []option.VLESSUser, origins usageOrigins, hooks *updateHooks) error {
	if hooks != nil && hooks.beforeLock != nil {
		hooks.beforeLock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return errVLESSAuthSealed
	}
	identities := s.identities.Acquire()
	oldSnapshot := s.snapshot.Load()
	var oldByUUID map[[16]byte]authRecord
	if oldSnapshot != nil {
		oldByUUID = oldSnapshot.byUUID
	}
	var afterFirst func()
	if hooks != nil {
		afterFirst = hooks.afterFirstIdentity
	}
	next, stale := buildTargetSnapshot(users, identities, oldByUUID, s.inbound, afterFirst)
	s.snapshot.Store(origins.attach(next, users, false))
	if len(stale) > 0 {
		s.pendingStale = append(s.pendingStale, stale...)
	}
	return nil
}

func effectiveUserUUID(raw string) uuid.UUID {
	id, err := uuid.FromString(raw)
	if err != nil {
		return uuid.NewV5(uuid.Nil, raw)
	}
	return id
}

// buildEffectiveRecords reproduces the upstream VLESS auth-table semantics
// (UUID normalization with V5 fallback, duplicate UUID last-wins, flow last-wins
// per Principal) without assigning generation tokens.
func buildEffectiveRecords(users []option.VLESSUser, identities *identity.Snapshot, afterFirst func()) map[[16]byte]authRecord {
	nextRecords := make(map[[16]byte]authRecord, len(users))
	flowByPrincipal := make(map[identity.Principal]string, len(users))
	for i, user := range users {
		principal := identities.Principal(user.Name)
		if i == 0 && afterFirst != nil {
			afterFirst()
		}
		nextRecords[effectiveUserUUID(user.UUID)] = authRecord{principal: principal}
		flowByPrincipal[principal] = user.Flow
	}
	for userID, record := range nextRecords {
		record.flow = flowByPrincipal[record.principal]
		nextRecords[userID] = record
	}
	return nextRecords
}

// buildTargetSnapshot builds the next effective auth table from one immutable
// identity snapshot, reusing old generation tokens only for unchanged
// (UUID, ClientID, flow) bindings and returning tokens actually replaced or
// removed. It never publishes or mutates the old snapshot.
func buildTargetSnapshot(users []option.VLESSUser, identities *identity.Snapshot, oldByUUID map[[16]byte]authRecord, inbound string, afterFirst func()) (*authSnapshot, []*identity.AuthGeneration) {
	nextRecords := buildEffectiveRecords(users, identities, afterFirst)
	var stale []*identity.AuthGeneration
	matchedOld := 0
	for userID, record := range nextRecords {
		oldRecord, hadOld := oldByUUID[userID]
		if hadOld {
			matchedOld++
			oldToken := oldRecord.principal.AuthGeneration()
			if oldRecord.principal.ClientID == record.principal.ClientID &&
				oldRecord.flow == record.flow &&
				oldToken != nil && !oldToken.Retired() {
				record.principal = record.principal.WithAuthGeneration(oldToken)
				nextRecords[userID] = record
				continue
			}
			if oldToken != nil {
				stale = append(stale, oldToken)
			}
		}
		token := identity.NewAuthGeneration(inbound)
		record.principal = record.principal.WithAuthGeneration(token)
		nextRecords[userID] = record
	}
	// Only when UUIDs disappeared from the table is one pass over the old
	// snapshot needed to find their tokens; pure same-UUID changes were already
	// collected above.
	if len(oldByUUID) > matchedOld {
		for userID, oldRecord := range oldByUUID {
			if _, still := nextRecords[userID]; still {
				continue
			}
			if token := oldRecord.principal.AuthGeneration(); token != nil {
				stale = append(stale, token)
			}
		}
	}
	return &authSnapshot{byUUID: nextRecords}, stale
}

// prepareRebuild plans a structural rebuild auth table without publishing it
// on the old listener: unchanged bindings reuse tokens, changed/removed tokens
// plus any older pending stale tokens are retired and returned once, and the
// old service auth snapshot is cleared so old listeners reject everything while
// existing carriers keep only their already captured valid tokens.
func (s *service) prepareRebuild(users []option.VLESSUser, identities *identity.Snapshot, afterFirst func()) (*authSnapshot, []*identity.AuthGeneration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sealed {
		return nil, nil
	}
	oldSnapshot := s.snapshot.Load()
	var oldByUUID map[[16]byte]authRecord
	if oldSnapshot != nil {
		oldByUUID = oldSnapshot.byUUID
	}
	next, stale := buildTargetSnapshot(users, identities, oldByUUID, s.inbound, afterFirst)
	retired := make([]*identity.AuthGeneration, 0, len(stale)+len(s.pendingStale))
	for _, token := range stale {
		if token != nil && token.Retire() {
			retired = append(retired, token)
		}
	}
	for _, token := range s.pendingStale {
		if token != nil && token.Retire() {
			retired = append(retired, token)
		}
	}
	s.pendingStale = nil
	s.snapshot.Store(&authSnapshot{byUUID: map[[16]byte]authRecord{}})
	s.sealed = true
	return next, retired
}

// retireAllGenerations retires every active and pending generation for explicit
// restart/disable/delete/whole-core stop semantics.
func (s *service) retireAllGenerations() []*identity.AuthGeneration {
	s.mu.Lock()
	defer s.mu.Unlock()
	var retired []*identity.AuthGeneration
	if snapshot := s.snapshot.Load(); snapshot != nil {
		for _, record := range snapshot.byUUID {
			if token := record.principal.AuthGeneration(); token != nil && token.Retire() {
				retired = append(retired, token)
			}
		}
	}
	for _, token := range s.pendingStale {
		if token != nil && token.Retire() {
			retired = append(retired, token)
		}
	}
	s.pendingStale = nil
	s.snapshot.Store(&authSnapshot{byUUID: map[[16]byte]authRecord{}})
	s.sealed = true
	return retired
}

func (s *service) adoptSnapshot(snapshot *authSnapshot) {
	s.mu.Lock()
	s.snapshot.Store(snapshot)
	s.pendingStale = nil
	s.sealed = false
	s.mu.Unlock()
}

// retireInvalidGenerations retires only the pending tokens actually replaced
// or removed by successful table switches, returns each once for carrier and
// session closure, and never scans current credentials or other inbounds.
func (s *service) retireInvalidGenerations() []*identity.AuthGeneration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingStale) == 0 {
		return nil
	}
	pending := s.pendingStale
	s.pendingStale = nil
	var retired []*identity.AuthGeneration
	for _, token := range pending {
		if token != nil && token.Retire() {
			retired = append(retired, token)
		}
	}
	return retired
}

func (s *service) lookupAuthRecord(userID [16]byte) (authRecord, bool) {
	snapshot := s.snapshot.Load()
	if snapshot == nil {
		return authRecord{}, false
	}
	record, loaded := snapshot.byUUID[userID]
	return record, loaded
}

func (s *service) NewConnection(ctx context.Context, conn net.Conn, source M.Socksaddr, onClose N.CloseHandlerFunc) error {
	request, err := singvless.ReadRequest(conn)
	if err != nil {
		return err
	}
	record, loaded := s.lookupAuthRecord(request.UUID)
	if !loaded {
		return errVLESSAuthRejected
	}
	ctx = auth.ContextWithUser(ctx, record.principal)
	userFlow := record.flow
	if request.Flow == singvless.FlowVision && request.Command == vmess.NetworkUDP {
		return E.New(singvless.FlowVision, " flow does not support UDP")
	} else if request.Flow != userFlow {
		return errVLESSAuthRejected
	}

	if s.bindUsage != nil && record.origin != (UsageOrigin{}) {
		ctx = s.bindUsage(ctx, record.origin)
	}
	if request.Command == vmess.CommandUDP {
		s.handler.NewPacketConnectionEx(ctx, &serverPacketConn{ExtendedConn: bufio.NewExtendedConn(conn), destination: request.Destination}, source, request.Destination, onClose)
		return nil
	}
	responseConn := &serverConn{ExtendedConn: bufio.NewExtendedConn(conn)}
	switch userFlow {
	case singvless.FlowVision:
		conn, err = singvless.NewVisionConn(responseConn, conn, request.UUID, s.logger)
		if err != nil {
			return E.Cause(err, "initialize vision")
		}
	case "":
		conn = responseConn
	default:
		// Do not echo the authenticated flow string supplied by the client.
		return E.New("unsupported vless flow")
	}
	switch request.Command {
	case vmess.CommandTCP:
		s.handler.NewConnectionEx(ctx, conn, source, request.Destination, onClose)
		return nil
	case vmess.CommandMux:
		return vmess.HandleMuxConnection(ctx, conn, source, s.handler)
	default:
		return E.New("unknown command: ", request.Command)
	}
}

func flowName(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

type serverConn struct {
	N.ExtendedConn
	responseWritten bool
}

func (c *serverConn) Read(b []byte) (n int, err error) {
	return c.ExtendedConn.Read(b)
}

func (c *serverConn) Write(b []byte) (n int, err error) {
	if !c.responseWritten {
		buffer := buf.NewSize(2 + len(b))
		buffer.WriteByte(singvless.Version)
		buffer.WriteByte(0)
		buffer.Write(b)
		_, err = c.ExtendedConn.Write(buffer.Bytes())
		buffer.Release()
		if err == nil {
			n = len(b)
		}
		c.responseWritten = true
		return
	}
	return c.ExtendedConn.Write(b)
}

func (c *serverConn) WriteBuffer(buffer *buf.Buffer) error {
	if !c.responseWritten {
		header := buffer.ExtendHeader(2)
		header[0] = singvless.Version
		header[1] = 0
		c.responseWritten = true
	}
	return c.ExtendedConn.WriteBuffer(buffer)
}

func (c *serverConn) FrontHeadroom() int {
	if c.responseWritten {
		return 0
	}
	return 2
}

func (c *serverConn) ReaderReplaceable() bool {
	return true
}

func (c *serverConn) WriterReplaceable() bool {
	return c.responseWritten
}

func (c *serverConn) NeedAdditionalReadDeadline() bool {
	return true
}

func (c *serverConn) Upstream() any {
	return c.ExtendedConn
}

type serverPacketConn struct {
	N.ExtendedConn
	responseWritten bool
	destination     M.Socksaddr
}

func (c *serverPacketConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	var packetLen uint16
	err = binary.Read(c.ExtendedConn, binary.BigEndian, &packetLen)
	if err != nil {
		return
	}
	if len(p) < int(packetLen) {
		err = io.ErrShortBuffer
		return
	}
	n, err = io.ReadFull(c.ExtendedConn, p[:packetLen])
	if err != nil {
		return
	}
	if c.destination.IsFqdn() {
		addr = c.destination
	} else {
		addr = c.destination.UDPAddr()
	}
	return
}

func (c *serverPacketConn) WriteTo(p []byte, addr net.Addr) (n int, err error) {
	if !c.responseWritten {
		_, err = c.ExtendedConn.Write([]byte{singvless.Version, 0})
		if err != nil {
			return
		}
		c.responseWritten = true
	}
	err = binary.Write(c.ExtendedConn, binary.BigEndian, uint16(len(p)))
	if err != nil {
		return
	}
	return c.ExtendedConn.Write(p)
}

func (c *serverPacketConn) ReadPacket(buffer *buf.Buffer) (destination M.Socksaddr, err error) {
	var packetLen uint16
	err = binary.Read(c.ExtendedConn, binary.BigEndian, &packetLen)
	if err != nil {
		return
	}
	_, err = buffer.ReadFullFrom(c.ExtendedConn, int(packetLen))
	if err != nil {
		return
	}
	destination = c.destination
	return
}

func (c *serverPacketConn) WritePacket(buffer *buf.Buffer, destination M.Socksaddr) error {
	if !c.responseWritten {
		_, err := c.ExtendedConn.Write([]byte{singvless.Version, 0})
		if err != nil {
			return err
		}
		c.responseWritten = true
	}
	packetLen := buffer.Len()
	binary.BigEndian.PutUint16(buffer.ExtendHeader(2), uint16(packetLen))
	return c.ExtendedConn.WriteBuffer(buffer)
}

func (c *serverPacketConn) FrontHeadroom() int {
	return 2
}

func (c *serverPacketConn) NeedAdditionalReadDeadline() bool {
	return true
}

func (c *serverPacketConn) Upstream() any {
	return c.ExtendedConn
}
