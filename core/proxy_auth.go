package core

import (
	"context"
	"crypto/sha256"
	"net"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/auth"
	N "github.com/sagernet/sing/common/network"
)

// ProxyAuthOwner is construction-only provenance from the panel's renderer.
type ProxyAuthOwner struct {
	username string
	password [sha256.Size]byte
	clientID uint64
}

func NewProxyAuthOwner(clientID uint64, user auth.User) ProxyAuthOwner {
	if user.Password == "" {
		return ProxyAuthOwner{}
	}
	return ProxyAuthOwner{username: user.Username, password: sha256.Sum256([]byte(user.Password)), clientID: clientID}
}

// Pass provenance only to the registry constructor. Neither the upstream
// listener nor its router receives this wrapper or a context derived from it.
type proxyAuthBuildRouter struct {
	adapter.Router
	protocol string
	owners   []ProxyAuthOwner
}

func proxyAuthConstructorRouter(router adapter.Router, protocol string, owners []ProxyAuthOwner) adapter.Router {
	if len(owners) > 0 && (protocol == "socks" || protocol == "http" || protocol == "mixed") {
		return &proxyAuthBuildRouter{Router: router, protocol: protocol, owners: owners}
	}
	return router
}

type proxyAuthRouter struct {
	adapter.Router
	tag      string
	protocol string
	owners   map[string]uint64
	gen      *identity.AuthGeneration
}

func (r *proxyAuthRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	// Ordinary HTTP proxy requests and upgrades use an internal pipe in this
	// upstream version. Packet and UoT route through RoutePacketConnectionEx.
	addr := conn.RemoteAddr()
	if metadata.Inbound == r.tag && metadata.LastInbound == "" && metadata.InboundDetour == "" && addr != nil && addr.Network() == "tcp" {
		if r.gen.Retired() {
			N.CloseOnHandshakeFailure(conn, onClose, net.ErrClosed)
			return
		}
		if user, ok := auth.UserFromContext[string](ctx); ok {
			if id := r.owners[user]; id != 0 {
				ctx = identity.WithPrincipal(ctx, identity.Principal{ClientID: id, Name: user}.WithAuthGeneration(r.gen))
				ctx = WithTrafficOrigin(ctx, TrafficOriginPanel, id)
			}
		}
	}
	ctx = r.withHTTPPipeUsageOwner(ctx, metadata, addr)
	r.Router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

// Unlike generic origin evidence, only this authenticated inbound instance
// may supply an HTTP pipe accounting ID without a session principal.
type httpPipeUsageKey struct{}

type httpPipeUsageOwner struct {
	inbound, name string
	clientID      uint64
}

func (r *proxyAuthRouter) withHTTPPipeUsageOwner(ctx context.Context, metadata adapter.InboundContext, addr net.Addr) context.Context {
	if addr == nil || addr.Network() != "pipe" || (r.protocol != "http" && r.protocol != "mixed") ||
		metadata.Inbound != r.tag || metadata.InboundType != r.protocol || metadata.LastInbound != "" || metadata.InboundDetour != "" {
		return ctx
	}
	// These callbacks are reached after the upstream authenticator has
	// verified the request. Resolve only against this instance's frozen table.
	if user, ok := auth.UserFromContext[string](ctx); ok {
		if id := r.owners[user]; id != 0 {
			return context.WithValue(ctx, httpPipeUsageKey{}, httpPipeUsageOwner{inbound: r.tag, name: user, clientID: id})
		}
	}
	return ctx
}

type proxyAuthInbound struct {
	adapter.TCPInjectableInbound
	gen *identity.AuthGeneration
}

func (in *proxyAuthInbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if err := in.TCPInjectableInbound.Start(stage, scope); err != nil {
		return err
	}
	if stage == adapter.StartStateStart {
		// Scope closes in reverse order: retire before closing the listener.
		scope.Add(func() error { in.gen.Retire(); return nil })
	}
	return nil
}

func matchProxyAuthOwners(source []ProxyAuthOwner, credentials []auth.User) map[string]uint64 {
	if len(source) == 0 || len(source) != len(credentials) {
		return nil
	}
	byName := make(map[string]ProxyAuthOwner, len(source))
	for _, row := range source {
		if row.clientID == 0 || row.username == "" || byName[row.username].clientID != 0 {
			return nil
		}
		byName[row.username] = row
	}
	owners := make(map[string]uint64, len(source))
	for _, credential := range credentials {
		row := byName[credential.Username]
		if row.clientID == 0 || row != NewProxyAuthOwner(row.clientID, credential) || owners[credential.Username] != 0 {
			return nil
		}
		owners[credential.Username] = row.clientID
	}
	return owners
}

func bindProxyAuth[O any](users func(O) []auth.User, constructor func(context.Context, adapter.Router, log.ContextLogger, string, O) (adapter.Inbound, error)) func(context.Context, adapter.Router, log.ContextLogger, string, O) (adapter.Inbound, error) {
	return func(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options O) (adapter.Inbound, error) {
		build, ok := router.(*proxyAuthBuildRouter)
		if !ok {
			return constructor(ctx, router, logger, tag, options)
		}
		owners := matchProxyAuthOwners(build.owners, users(options))
		if owners == nil {
			return constructor(ctx, build.Router, logger, tag, options)
		}
		gen := identity.NewAuthGeneration(tag)
		in, err := constructor(ctx, &proxyAuthRouter{Router: build.Router, tag: tag, protocol: build.protocol, owners: owners, gen: gen}, logger, tag, options)
		if err != nil {
			return nil, err
		}
		return &proxyAuthInbound{TCPInjectableInbound: in.(adapter.TCPInjectableInbound), gen: gen}, nil
	}
}
