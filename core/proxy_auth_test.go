package core

import (
	"context"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/auth"
)

type ownershipTestInbound struct{ adapter.TCPInjectableInbound }

func TestProxyAuthConstructionReleasesProvenance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	baseRouter := &struct{ adapter.Router }{}
	credential := auth.User{Username: "local-client", Password: "local-only-password"}
	for _, test := range []struct {
		name   string
		source []ProxyAuthOwner
		bound  bool
	}{
		{"exact", []ProxyAuthOwner{NewProxyAuthOwner(17, credential)}, true},
		{"mismatched", []ProxyAuthOwner{NewProxyAuthOwner(17, auth.User{Username: credential.Username, Password: "stale-password"})}, false},
		{"missing", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var savedCtx context.Context
			var savedRouter adapter.Router
			constructor := func(ctx context.Context, router adapter.Router, _ log.ContextLogger, _ string, _ []auth.User) (adapter.Inbound, error) {
				savedCtx, savedRouter = ctx, router
				return &ownershipTestInbound{}, nil
			}
			build := bindProxyAuth(func(users []auth.User) []auth.User { return users }, constructor)
			if _, err := build(ctx, proxyAuthConstructorRouter(baseRouter, "socks", test.source), nil, "local-in", []auth.User{credential}); err != nil {
				t.Fatal(err)
			}
			if savedCtx != ctx {
				t.Fatal("listener constructor received a derived context")
			}
			if !test.bound {
				if savedRouter != baseRouter {
					t.Fatal("fallback listener retained a construction router")
				}
				return
			}
			bound, ok := savedRouter.(*proxyAuthRouter)
			if !ok || bound.Router != baseRouter || len(bound.owners) != 1 || bound.owners[credential.Username] != 17 {
				t.Fatal("listener retained a construction router or lost its frozen ID")
			}
			// The only long-lived owner entries are IDs; mutation of the
			// construction slice cannot affect any later authenticated callback.
			test.source[0] = ProxyAuthOwner{}
			if bound.owners[credential.Username] != 17 {
				t.Fatal("runtime router still depends on construction provenance")
			}
		})
	}
}
