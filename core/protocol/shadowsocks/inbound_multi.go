package shadowsocks

import (
	"context"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/common/mux"
	"github.com/sagernet/sing-box/common/uot"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	singmux "github.com/sagernet/sing-mux"
	"github.com/sagernet/sing-shadowsocks"
	"github.com/sagernet/sing-shadowsocks/shadowaead"
	"github.com/sagernet/sing-shadowsocks/shadowaead_2022"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	F "github.com/sagernet/sing/common/format"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/ntp"
)

var (
	_ adapter.TCPInjectableInbound = (*MultiInbound)(nil)
	_ adapter.ManagedSSMServer     = (*MultiInbound)(nil)
	_ usersession.Closer           = (*MultiInbound)(nil)
)

type MultiInbound struct {
	inbound.Adapter
	ctx        context.Context
	router     adapter.ConnectionRouterEx
	logger     logger.ContextLogger
	listener   *listener.Listener
	service    shadowsocks.MultiService[identity.Principal]
	identities *identity.Registry
	// usage keeps the row metadata of this exact inbound instance.
	usage *usageorigin.Holder
	// users is replaced wholesale by UpdateUsers while connections read it.
	users    atomic.Pointer[[]option.ShadowsocksUser]
	tracker  adapter.SSMTracker
	sessions *usersession.Registry
}

func newMultiInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.ShadowsocksInboundOptions) (*MultiInbound, error) {
	inbound := &MultiInbound{
		Adapter:    inbound.NewAdapter(C.TypeShadowsocks, tag),
		ctx:        ctx,
		router:     uot.NewRouter(router, logger),
		logger:     logger,
		identities: identity.RegistryFromContext(ctx),
		usage:      usageorigin.NewHolder(ctx, usageorigin.FromContext(ctx)),
	}
	var err error
	inbound.router, err = mux.NewRouterWithOptions(inbound.router, logger, common.PtrValueOrDefault(options.Multiplex))
	if err != nil {
		return nil, err
	}
	var udpTimeout time.Duration
	if options.UDPTimeout != 0 {
		udpTimeout = time.Duration(options.UDPTimeout)
	} else {
		udpTimeout = C.UDPTimeout
	}
	var service shadowsocks.MultiService[identity.Principal]
	if common.Contains(shadowaead_2022.List, options.Method) {
		service, err = shadowaead_2022.NewMultiServiceWithPassword[identity.Principal](
			options.Method,
			options.Password,
			int64(udpTimeout.Seconds()),
			adapter.NewLegacyUpstreamHandler(adapter.InboundContext{}, inbound.newConnection, inbound.newPacketConnection, inbound),
			ntp.TimeFuncFromContext(ctx),
		)
	} else if common.Contains(shadowaead.List, options.Method) {
		service, err = shadowaead.NewMultiService[identity.Principal](
			options.Method,
			int64(udpTimeout.Seconds()),
			adapter.NewLegacyUpstreamHandler(adapter.InboundContext{}, inbound.newConnection, inbound.newPacketConnection, inbound),
		)
	} else {
		return nil, E.New("unsupported method: " + options.Method)
	}
	if err != nil {
		return nil, err
	}
	if len(options.Users) > 0 {
		err = service.UpdateUsersWithPasswords(common.MapIndexed(options.Users, func(index int, user option.ShadowsocksUser) identity.Principal {
			return inbound.principalAt(index, user.Name)
		}), common.Map(options.Users, func(user option.ShadowsocksUser) string {
			return user.Password
		}))
		if err != nil {
			return nil, err
		}
	}
	inbound.service = service
	inbound.users.Store(&options.Users)
	inbound.sessions = usersession.NewRegistry()
	inbound.listener = listener.New(listener.Options{
		Context:                  ctx,
		Logger:                   logger,
		Network:                  options.Network.Build(),
		Listen:                   options.ListenOptions,
		ConnectionHandler:        inbound,
		PacketHandler:            inbound,
		ThreadUnsafePacketWriter: true,
	})
	return inbound, err
}

func (h *MultiInbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	err := h.listener.Start()
	if err != nil {
		return err
	}
	scope.Add(h.listener.Close)
	return nil
}

func (h *MultiInbound) SetTracker(tracker adapter.SSMTracker) {
	h.tracker = tracker
}

func (h *MultiInbound) principalAt(index int, name string) identity.Principal {
	principal := h.identities.Principal(name)
	principal.Index = index
	return principal
}

func (h *MultiInbound) UpdateUsers(users []string, uPSKs []string) error {
	return h.UpdateUsersWithUsage(users, uPSKs, usageorigin.Rows{})
}

func (h *MultiInbound) UpdateUsersWithUsage(users []string, uPSKs []string, rows usageorigin.Rows) error {
	// Store first: the service is what hands out the indexes read from this
	// list, so it must never point past the list a connection can see.
	userList := common.Map(users, func(user string) option.ShadowsocksUser {
		return option.ShadowsocksUser{
			Name: user,
		}
	})
	h.users.Store(&userList)
	err := h.service.UpdateUsersWithPasswords(common.MapIndexed(users, func(index int, user string) identity.Principal {
		return h.principalAt(index, user)
	}), uPSKs)
	if err != nil {
		h.usage.Store(usageorigin.Rows{})
		return err
	}
	h.usage.Store(rows)
	return nil
}

//nolint:staticcheck
func (h *MultiInbound) NewConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	err := h.service.NewConnection(ctx, conn, adapter.UpstreamMetadata(metadata))
	N.CloseOnHandshakeFailure(conn, onClose, err)
	if err != nil {
		if E.IsClosedOrCanceled(err) {
			h.logger.DebugContext(ctx, "connection closed: ", err)
		} else {
			h.logger.ErrorContext(ctx, E.Cause(err, "process connection from ", metadata.Source))
		}
	}
}

//nolint:staticcheck
func (h *MultiInbound) NewPacket(buffer *buf.Buffer, source M.Socksaddr) {
	err := h.service.NewPacket(h.ctx, &stubPacketConn{h.listener.PacketWriter()}, buffer, M.Metadata{Source: source})
	if err != nil {
		h.logger.Error(E.Cause(err, "process packet from ", source))
	}
}

func (h *MultiInbound) newConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	principal, loaded := auth.UserFromContext[identity.Principal](ctx)
	if !loaded {
		return os.ErrInvalid
	}
	ctx = identity.WithPrincipal(ctx, principal)
	ctx = h.usage.Apply(ctx, principal.Index, principal.ClientID)
	user := principal.Name
	if user == "" {
		user = F.ToString(principal.Index)
	} else {
		metadata.User = user
	}
	h.logger.InfoContext(ctx, "[", user, "] inbound connection to ", metadata.Destination)
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listener.ListenOptions().Detour
	//nolint:staticcheck
	if metadata.Destination == singmux.Destination {
		// The multiplex carrier never reaches the session tracker: the mux
		// router takes it before the real router, and the streams it carries
		// are never authenticated again. Cutting a removed user therefore means
		// closing this connection. RouteConnection below blocks for as long as
		// the multiplex session lives, so the deferred untrack is not early.
		source := metadata.Source.String()
		effective := principal
		if effective.Name == "" {
			effective.Name = user
		}
		token := h.sessions.TrackIdentity(effective, source, conn)
		defer h.sessions.Unregister(source, token)
	}
	if h.tracker != nil {
		conn = h.tracker.TrackConnection(conn, metadata)
	}
	return h.router.RouteConnection(ctx, conn, metadata)
}

func (h *MultiInbound) newPacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	principal, loaded := auth.UserFromContext[identity.Principal](ctx)
	if !loaded {
		return os.ErrInvalid
	}
	ctx = identity.WithPrincipal(ctx, principal)
	ctx = h.usage.Apply(ctx, principal.Index, principal.ClientID)
	user := principal.Name
	if user == "" {
		user = F.ToString(principal.Index)
	} else {
		metadata.User = user
	}
	ctx = log.ContextWithNewID(ctx)
	h.logger.InfoContext(ctx, "[", user, "] inbound packet connection from ", metadata.Source)
	h.logger.InfoContext(ctx, "[", user, "] inbound packet connection to ", metadata.Destination)
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listener.ListenOptions().Detour
	//nolint:staticcheck
	if h.tracker != nil {
		conn = h.tracker.TrackPacketConnection(conn, metadata)
	}
	return h.router.RoutePacketConnection(ctx, conn, metadata)
}

// CloseUserSessions cuts the multiplex sessions of users no longer enabled on
// this inbound. Updating the user list only rejects new sessions: the streams
// of an already authenticated multiplex session are never re-checked.
func (h *MultiInbound) CloseUserSessions(keep map[string]struct{}) int {
	return h.sessions.CloseUsers(keep)
}

// KickUserSessions cuts the sessions of one user on demand, without locking the
// user out: they may connect again immediately.
func (h *MultiInbound) KickUserSessions(user string) int {
	return h.sessions.KickUserSessions(user)
}

// CloseClientSessions permanently revokes protocol carriers by captured stable
// ClientID (permanent blockTimeout fallback when a carrier cannot be located).
func (h *MultiInbound) CloseClientSessions(clientIDs []uint64) int {
	return h.sessions.CloseClients(clientIDs)
}

// KickClientSessions actively disconnects one still-authorized stable ClientID
// (temporary kickMuteWindow fallback), preserving active-kick semantics.
func (h *MultiInbound) KickClientSessions(clientID uint64) int {
	return h.sessions.KickClient(clientID)
}

var _ usersession.ClientCloser = (*MultiInbound)(nil)

//nolint:staticcheck
func (h *MultiInbound) NewError(ctx context.Context, err error) {
	NewError(h.logger, ctx, err)
}
