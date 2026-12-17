package naive

import (
	"context"
	"net"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	upstream "github.com/sagernet/sing-box/protocol/naive"
	N "github.com/sagernet/sing/common/network"
)

func RegisterInbound(registry *inbound.Registry) {
	inbound.Register[option.NaiveInboundOptions](registry, C.TypeNaive, NewInbound)
}

// NewInbound keeps the upstream Naive implementation and only wraps the router
// with this instance's frozen row evidence. Naive authenticates username and
// password at the HTTP layer, so a unique verified username resolves the exact
// rendered row; ambiguous names and unknown rows stay unattributed.
func NewInbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, options option.NaiveInboundOptions) (adapter.Inbound, error) {
	rows := usageorigin.FromContext(ctx)
	names := make([]string, len(options.Users))
	for i, user := range options.Users {
		names[i] = user.Username
	}
	guarded := &usageRouter{
		Router:      router,
		tag:         tag,
		inboundType: C.TypeNaive,
		holder:      usageorigin.NewHolder(ctx, rows),
		lookup:      routeLookup(names, rows, identity.RegistryFromContext(ctx)),
	}
	return upstream.NewInbound(ctx, guarded, logger, tag, options)
}

type routeOrigin struct {
	slot      int
	principal identity.Principal
}

func routeLookup(names []string, rows usageorigin.Rows, identities *identity.Registry) map[string]routeOrigin {
	slots := usageorigin.RowSlots(names)
	snapshot := identities.Acquire()
	lookup := make(map[string]routeOrigin, len(names))
	for index, name := range names {
		slot := slots[index]
		if slot == 0 || name == "" {
			continue
		}
		state, id := rows.At(index)
		principal := snapshot.Principal(name)
		principal.Index = slot
		switch state {
		case usageorigin.Panel:
			if id != 0 && principal.ClientID == id {
				lookup[name] = routeOrigin{slot: slot, principal: principal}
			}
		case usageorigin.Static:
			lookup[name] = routeOrigin{slot: slot, principal: principal}
		}
	}
	return lookup
}

type usageRouter struct {
	adapter.Router
	tag         string
	inboundType string
	holder      *usageorigin.Holder
	lookup      map[string]routeOrigin
}

func (r *usageRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	if metadata.Inbound == r.tag && metadata.InboundType == r.inboundType && metadata.User != "" {
		if route, ok := r.lookup[metadata.User]; ok {
			ctx = identity.WithPrincipal(ctx, route.principal)
			ctx = r.holder.ApplySlot(ctx, route.slot, route.principal.ClientID)
		}
	}
	r.Router.RouteConnectionEx(ctx, conn, metadata, onClose)
}
