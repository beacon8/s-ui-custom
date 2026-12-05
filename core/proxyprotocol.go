package core

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/proxyproto"

	sbListener "github.com/sagernet/sing-box/common/listener"
	singbuf "github.com/sagernet/sing/common/buf"
	singbufio "github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
)

// ProxyProtocolMode is how a TCP inbound treats a PROXY header from a trusted
// relay. Off keeps the connection untouched; Strict requires the header;
// Auto accepts both and uses the header only when it is present and valid.
type ProxyProtocolMode string

const (
	ProxyProtocolModeOff    ProxyProtocolMode = "off"
	ProxyProtocolModeStrict ProxyProtocolMode = "strict"
	ProxyProtocolModeAuto   ProxyProtocolMode = "auto"
)

// Enabled reports whether trusted peers are inspected at all.
func (m ProxyProtocolMode) Enabled() bool {
	return m == ProxyProtocolModeStrict || m == ProxyProtocolModeAuto
}

// ProxyProtocolConfig is the panel-side policy for one inbound. It is never
// written to the sing-box config: only connections whose peer is inside
// Trusted are inspected, and only those may supply a client address.
type ProxyProtocolConfig struct {
	Mode          ProxyProtocolMode
	InboundTag    string
	Trusted       []netip.Prefix
	HeaderTimeout time.Duration
}

const defaultProxyHeaderTimeout = 5 * time.Second

// proxyReadBufferSize holds the largest v1 line plus a typical protocol
// handshake that arrives in the same read.
const proxyReadBufferSize = 512

type proxyPolicyStore struct {
	access sync.RWMutex
	byPort map[uint16]ProxyProtocolConfig
}

func newProxyPolicyStore() *proxyPolicyStore {
	return &proxyPolicyStore{byPort: make(map[uint16]ProxyProtocolConfig)}
}

func (s *proxyPolicyStore) Set(policies map[uint16]ProxyProtocolConfig) {
	copied := make(map[uint16]ProxyProtocolConfig, len(policies))
	for port, policy := range policies {
		if port == 0 || !policy.Mode.Enabled() {
			continue
		}
		copied[port] = policy
	}
	s.access.Lock()
	s.byPort = copied
	s.access.Unlock()
}

func (s *proxyPolicyStore) Get(port uint16) (ProxyProtocolConfig, bool) {
	s.access.RLock()
	policy, loaded := s.byPort[port]
	s.access.RUnlock()
	return policy, loaded
}

// proxyPreprocessor reads the PROXY header for inbounds that opted in and
// whose peer is a trusted relay. Everything else is left untouched: a direct
// client's peer address is already the real client address.
type proxyPreprocessor struct {
	policies *proxyPolicyStore
}

func newProxyPreprocessor(policies *proxyPolicyStore) *proxyPreprocessor {
	return &proxyPreprocessor{policies: policies}
}

func portOf(addr net.Addr) uint16 {
	switch value := addr.(type) {
	case *net.TCPAddr:
		if value.Port < 0 || value.Port > 65535 {
			return 0
		}
		return uint16(value.Port)
	}
	if addr == nil {
		return 0
	}
	parsed, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return 0
	}
	return parsed.Port()
}

// policyFor reports whether this connection must be inspected.
func (p *proxyPreprocessor) policyFor(conn net.Conn) (ProxyProtocolConfig, M.Socksaddr, bool) {
	policy, loaded := p.policies.Get(portOf(conn.LocalAddr()))
	if !loaded || !policy.Mode.Enabled() {
		return ProxyProtocolConfig{}, M.Socksaddr{}, false
	}
	peer := M.SocksaddrFromNet(conn.RemoteAddr())
	if !peer.IsValid() {
		return policy, peer, false
	}
	peerAddr := peer.Addr.Unmap()
	for _, prefix := range policy.Trusted {
		if prefix.Contains(peerAddr) {
			return policy, peer, true
		}
	}
	return policy, peer, false
}

// Match implements listener.ConnectionPreprocessorMatcher, so the transport
// listener can skip the wrapper for direct clients.
func (p *proxyPreprocessor) Match(conn net.Conn) bool {
	_, _, trusted := p.policyFor(conn)
	return trusted
}

// readProxyHeader reports whether the connection starts with a PROXY header.
// In Auto mode a plain connection is released as soon as the bytes cannot be a
// header, and a candidate prefix that never completes before the deadline is
// passed through instead of being treated as a bad header.
func readProxyHeader(reader *bufio.Reader, mode ProxyProtocolMode) (proxyproto.Header, bool, error) {
	if mode != ProxyProtocolModeAuto {
		header, err := proxyproto.ReadHeader(reader)
		if err != nil {
			return proxyproto.Header{}, true, err
		}
		return header, true, nil
	}
	possible, complete, err := proxyproto.PeekHeaderPrefix(reader)
	if !possible {
		return proxyproto.Header{}, false, nil
	}
	if !complete {
		return proxyproto.Header{}, false, nil
	}
	header, err := proxyproto.ReadHeader(reader)
	if err != nil {
		return proxyproto.Header{}, true, err
	}
	return header, true, nil
}

// connWithBuffered returns a connection that first replays the bytes the
// preprocessor read while looking for a header.
func connWithBuffered(reader *bufio.Reader, conn net.Conn) (net.Conn, error) {
	buffered := reader.Buffered()
	if buffered == 0 {
		return conn, nil
	}
	buffer := singbuf.NewSize(buffered)
	if _, err := buffer.ReadFullFrom(reader, buffered); err != nil {
		buffer.Release()
		return nil, err
	}
	return singbufio.NewCachedConn(conn, buffer), nil
}

// Process consumes the PROXY header when one is required or present. A direct
// client, or an Auto-mode connection without a header, is handed back with all
// bytes preserved so the node handshake reads exactly what the peer sent.
func (p *proxyPreprocessor) Process(ctx context.Context, conn net.Conn) (context.Context, net.Conn, M.Socksaddr, error) {
	policy, peer, trusted := p.policyFor(conn)
	if !trusted {
		return ctx, conn, M.Socksaddr{}, nil
	}
	timeout := policy.HeaderTimeout
	if timeout <= 0 {
		timeout = defaultProxyHeaderTimeout
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	reader := bufio.NewReaderSize(conn, proxyReadBufferSize)
	// The deadline only bounds header detection; it must never leak into the
	// long-lived connection.
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	header, hasHeader, err := readProxyHeader(reader, policy.Mode)
	if err != nil {
		return ctx, conn, M.Socksaddr{}, fmt.Errorf("inbound %q: PROXY header from %s: %w", policy.InboundTag, peer, err)
	}
	if !hasHeader {
		wrapped, wrapErr := connWithBuffered(reader, conn)
		if wrapErr != nil {
			return ctx, conn, M.Socksaddr{}, fmt.Errorf("inbound %q: buffer bytes before handshake: %w", policy.InboundTag, wrapErr)
		}
		return ctx, wrapped, M.Socksaddr{}, nil
	}
	var clientAddr M.Socksaddr
	if header.Command == proxyproto.CommandLocal {
		// A relay health check carries no client. Attribute it to the relay
		// itself; it never authenticates as a user, so it is not counted.
		clientAddr = peer
	} else {
		if !header.Source.IsValid() {
			return ctx, conn, M.Socksaddr{}, fmt.Errorf("inbound %q: PROXY header from %s has no client address", policy.InboundTag, peer)
		}
		clientAddr = M.SocksaddrFrom(header.Source.Unmap(), header.SourcePort)
	}
	if policy.Mode == ProxyProtocolModeAuto {
		logger.Debug("inbound ", policy.InboundTag, ": PROXY header from relay ", peer, ", client ", clientAddr)
	} else {
		logger.Debug("inbound ", policy.InboundTag, ": client ", clientAddr, " via relay ", peer)
	}
	wrapped, err := connWithBuffered(reader, conn)
	if err != nil {
		return ctx, conn, M.Socksaddr{}, fmt.Errorf("inbound %q: buffer bytes after PROXY header: %w", policy.InboundTag, err)
	}
	return sbListener.ContextWithClientAddr(ctx, clientAddr), wrapped, clientAddr, nil
}
