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

// authRecord is one immutable effective VLESS credential binding. It is only
// referenced through the atomically published authSnapshot, never mutated.
type authRecord struct {
	principal identity.Principal
	flow      string
}

type authSnapshot struct {
	byUUID map[[16]byte]authRecord
}

// authBindingKey is the credential content that determines whether an existing
// auth generation can be reused. Display name is deliberately excluded: it is
// not a credential and rename preserves the same authenticated generation.
// Effective normalized UUID is the snapshot map key; ClientID and flow are the
// other effective auth semantics for that credential.
type authBindingKey struct {
	clientID uint64
	flow     string
}

type authActiveEntry struct {
	key   authBindingKey
	token *identity.AuthGeneration
}

// service replaces the upstream vless.Service so the auth map is published as
// an immutable snapshot and each effective credential carries an opaque
// process-local authentication generation. Reading the request happens before
// any auth lookup; UpdateUsers only builds maps under an in-memory mutex and
// never holds a lock across network I/O.
type service struct {
	logger     logger.Logger
	handler    singvless.Handler
	inbound    string
	identities *identity.Registry

	mu       sync.Mutex
	snapshot atomic.Pointer[authSnapshot]
	active   map[[16]byte]authActiveEntry
	known    map[*identity.AuthGeneration]struct{}
}

func newService(logger logger.Logger, handler singvless.Handler, inbound string, identities *identity.Registry) *service {
	return &service{
		logger:     logger,
		handler:    handler,
		inbound:    inbound,
		identities: identities,
		active:     make(map[[16]byte]authActiveEntry),
		known:      make(map[*identity.AuthGeneration]struct{}),
	}
}

// UpdateUsers builds the next effective auth table before publishing. Entries
// whose normalized UUID, stable ClientID and flow are unchanged keep their
// existing generation token; changed, added, removed and delete-then-readded
// UUIDs receive fresh tokens, while removed tokens remain known until the
// explicit post-switch RevokeInvalidAuth call retires them. Replacing the
// snapshot is atomic, so a failed build never exposes partial auth state.
func (s *service) UpdateUsers(users []option.VLESSUser) error {
	userMap := make(map[[16]byte]identity.Principal, len(users))
	userFlow := make(map[identity.Principal]string, len(users))
	for _, user := range users {
		principal := s.identities.Principal(user.Name)
		userID, err := uuid.FromString(user.UUID)
		if err != nil {
			userID = uuid.NewV5(uuid.Nil, user.UUID)
		}
		userMap[userID] = principal
		userFlow[principal] = user.Flow
	}
	effective := make(map[[16]byte]authRecord, len(userMap))
	for userID, principal := range userMap {
		effective[userID] = authRecord{principal: principal, flow: userFlow[principal]}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	nextActive := make(map[[16]byte]authActiveEntry, len(effective))
	nextKnown := make(map[*identity.AuthGeneration]struct{}, len(s.known)+len(effective))
	for token := range s.known {
		nextKnown[token] = struct{}{}
	}
	nextRecords := make(map[[16]byte]authRecord, len(effective))
	for userID, record := range effective {
		key := authBindingKey{clientID: record.principal.ClientID, flow: record.flow}
		var token *identity.AuthGeneration
		if old, loaded := s.active[userID]; loaded && old.key == key && old.token != nil && !old.token.Retired() {
			token = old.token
		} else {
			token = identity.NewAuthGeneration(s.inbound)
			nextKnown[token] = struct{}{}
		}
		nextActive[userID] = authActiveEntry{key: key, token: token}
		nextRecords[userID] = authRecord{
			principal: record.principal.WithAuthGeneration(token),
			flow:      record.flow,
		}
	}
	s.active = nextActive
	s.known = nextKnown
	s.snapshot.Store(&authSnapshot{byUUID: nextRecords})
	return nil
}

// retireInvalidGenerations permanently retires every known token that is not
// the active token of any current effective credential. The first call that
// retires a token returns it for carrier/session closure; repeated calls return
// no token and never disturb current credentials or other inbound instances.
func (s *service) retireInvalidGenerations() []*identity.AuthGeneration {
	s.mu.Lock()
	defer s.mu.Unlock()
	activeTokens := make(map[*identity.AuthGeneration]struct{}, len(s.active))
	for _, entry := range s.active {
		if entry.token != nil {
			activeTokens[entry.token] = struct{}{}
		}
	}
	var retired []*identity.AuthGeneration
	for token := range s.known {
		if _, stillActive := activeTokens[token]; stillActive {
			continue
		}
		if token.Retire() {
			retired = append(retired, token)
		}
		delete(s.known, token)
	}
	return retired
}

func (s *service) NewConnection(ctx context.Context, conn net.Conn, source M.Socksaddr, onClose N.CloseHandlerFunc) error {
	request, err := singvless.ReadRequest(conn)
	if err != nil {
		return err
	}
	snapshot := s.snapshot.Load()
	var record authRecord
	var loaded bool
	if snapshot != nil {
		record, loaded = snapshot.byUUID[request.UUID]
	}
	if !loaded {
		return E.New("unknown UUID: ", uuid.FromBytesOrNil(request.UUID[:]))
	}
	ctx = auth.ContextWithUser(ctx, record.principal)
	userFlow := record.flow
	if request.Flow == singvless.FlowVision && request.Command == vmess.NetworkUDP {
		return E.New(singvless.FlowVision, " flow does not support UDP")
	} else if request.Flow != userFlow {
		return E.New("flow mismatch: expected ", flowName(userFlow), ", but got ", flowName(request.Flow))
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
		return E.New("unknown flow: ", userFlow)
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
