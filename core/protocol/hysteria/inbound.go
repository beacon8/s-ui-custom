package hysteria

import (
	"context"
	"net"
	"time"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/quicgrace"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/core/usersession"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	"github.com/sagernet/sing-box/common/tls"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-quic/hysteria"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/auth"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.HysteriaInboundOptions](registry, C.TypeHysteria, NewInbound)
}

type Inbound struct {
	inbound.Adapter
	router     adapter.Router
	logger     log.ContextLogger
	listener   *listener.Listener
	tlsConfig  tls.ServerConfig
	service    *hysteria.Service[identity.Principal]
	identities *identity.Registry
	usage      *usageorigin.Holder
	sessions   *usersession.Registry
	quic       *quicgrace.Sessions
}

func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.HysteriaInboundOptions) (adapter.Inbound, error) {
	if options.TLS == nil || !options.TLS.Enabled {
		return nil, C.ErrTLSRequired
	}
	tlsConfig, err := tls.NewServer(ctx, logger, common.PtrValueOrDefault(options.TLS))
	if err != nil {
		return nil, err
	}
	inbound := &Inbound{
		Adapter: inbound.NewAdapter(C.TypeHysteria, tag),
		router:  router,
		logger:  logger,
		listener: listener.New(listener.Options{
			Context: ctx,
			Logger:  logger,
			Listen:  options.ListenOptions,
		}),
		tlsConfig:  tlsConfig,
		quic:       quicgrace.NewSessions(),
		identities: identity.RegistryFromContext(ctx),
		usage:      usageorigin.NewHolder(ctx, usageorigin.FromContext(ctx)),
	}
	var sendBps, receiveBps uint64
	if options.Up.Value() > 0 {
		sendBps = options.Up.Value()
	} else {
		sendBps = uint64(options.UpMbps) * hysteria.MbpsToBps
	}
	if options.Down.Value() > 0 {
		receiveBps = options.Down.Value()
	} else {
		receiveBps = uint64(options.DownMbps) * hysteria.MbpsToBps
	}
	var udpTimeout time.Duration
	if options.UDPTimeout != 0 {
		udpTimeout = time.Duration(options.UDPTimeout)
	} else {
		udpTimeout = C.UDPTimeout
	}
	service, err := hysteria.NewService[identity.Principal](hysteria.ServiceOptions{
		Context:       ctx,
		Logger:        logger,
		SendBPS:       sendBps,
		ReceiveBPS:    receiveBps,
		XPlusPassword: options.Obfs,
		// quicgrace: see hysteria2 (qtls.Listen's defaults).
		TLSConfig:   quicgrace.Wrap(tlsConfig, quicgrace.Options{Sessions: inbound.quic}),
		QUICOptions: buildInboundQUICOptions(options),
		UDPTimeout:  udpTimeout,
		Handler:     inbound,
	})
	if err != nil {
		return nil, err
	}
	inbound.sessions = usersession.NewRegistry()
	inbound.service = service
	_ = inbound.UpdateUsersWithUsage(options.Users, usageorigin.FromContext(ctx))
	return inbound, nil
}

func (h *Inbound) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	carrier := quicgrace.CarrierFromConn(conn)
	if carrier == nil && !h.sessions.Allowed(source.String()) {
		usersession.Reject(conn, onClose)
		return
	}
	ctx = log.ContextWithNewID(ctx)
	var metadata adapter.InboundContext
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listener.ListenOptions().Detour
	//nolint:staticcheck
	metadata.OriginDestination = h.listener.UDPAddr()
	metadata.Source = source
	metadata.Destination = destination
	h.logger.InfoContext(ctx, "inbound connection from ", metadata.Source)
	if principal, loaded := auth.UserFromContext[identity.Principal](ctx); loaded {
		ctx = identity.WithPrincipal(ctx, principal)
		ctx = h.usage.ApplySlot(ctx, principal.Index, principal.ClientID)
		userName := principal.Name
		if userName != "" || principal.ClientID != 0 {
			metadata.User = userName
			if carrier != nil {
				if _, ok := carrier.EnsureTracked(h.sessions, principal); !ok {
					// The exact QUIC connection carrier was revoked/closed; a
					// late stream must not re-register or fall back to address.
					usersession.Reject(conn, onClose)
					return
				}
			} else {
				// Legacy path: UDP packet conns and inner listener configs that
				// lack ConnContext keep the original source-based behavior.
				h.sessions.TrackIdentity(principal, source.String(), h.quic.Closer(source.String()))
			}
			h.logger.InfoContext(ctx, "[", userName, "] inbound connection to ", metadata.Destination)
		} else {
			h.logger.InfoContext(ctx, "inbound connection to ", metadata.Destination)
		}
	} else {
		h.logger.InfoContext(ctx, "inbound connection to ", metadata.Destination)
	}
	h.router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

func (h *Inbound) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	if !h.sessions.Allowed(source.String()) {
		usersession.Reject(conn, onClose)
		return
	}
	ctx = log.ContextWithNewID(ctx)
	var metadata adapter.InboundContext
	metadata.Inbound = h.Tag()
	metadata.InboundType = h.Type()
	//nolint:staticcheck
	metadata.InboundDetour = h.listener.ListenOptions().Detour
	//nolint:staticcheck
	metadata.OriginDestination = h.listener.UDPAddr()
	metadata.Source = source
	metadata.Destination = destination
	h.logger.InfoContext(ctx, "inbound packet connection from ", metadata.Source)
	if principal, loaded := auth.UserFromContext[identity.Principal](ctx); loaded {
		ctx = identity.WithPrincipal(ctx, principal)
		ctx = h.usage.ApplySlot(ctx, principal.Index, principal.ClientID)
		userName := principal.Name
		if userName != "" || principal.ClientID != 0 {
			metadata.User = userName
			h.sessions.TrackIdentity(principal, source.String(), h.quic.Closer(source.String()))
			h.logger.InfoContext(ctx, "[", userName, "] inbound packet connection to ", metadata.Destination)
		} else {
			h.logger.InfoContext(ctx, "inbound packet connection to ", metadata.Destination)
		}
	} else {
		h.logger.InfoContext(ctx, "inbound packet connection to ", metadata.Destination)
	}
	h.router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

func (h *Inbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	if h.tlsConfig != nil {
		err := h.tlsConfig.Start()
		if err != nil {
			return err
		}
		scope.Add(h.tlsConfig.Close)
	}
	packetConn, err := h.listener.ListenUDP()
	if err != nil {
		return err
	}
	scope.Add(h.listener.Close)
	err = h.service.Start(packetConn)
	if err != nil {
		return err
	}
	scope.Add(h.service.Close)
	return nil
}
