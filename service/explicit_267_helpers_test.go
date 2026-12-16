package service

import (
	"context"
	"io"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/sagernet/sing-box/adapter"
)

func seedSameNamedSource256(t *testing.T, tracker *core.SessionTracker, name string, id uint64) {
	t.Helper()
	principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: id, Name: name})
	confirmed := core.WithTrafficOrigin(principal, core.TrafficOriginPanel, id)
	for _, flow := range []struct {
		ctx      context.Context
		inbound  string
		up, down int
	}{
		{confirmed, "confirmed-a", 2, 3}, {confirmed, "confirmed-b", 5, 7},
		{principal, "unverified-a", 11, 13}, {core.WithTrafficOrigin(principal, core.TrafficOriginPanel, id+1), "unverified-b", 17, 19},
		{context.Background(), "same-name-unmanaged", 23, 29},
	} {
		conn := tracker.RoutedConnection(flow.ctx, &capacityMemConn{readRemaining: flow.up}, adapter.InboundContext{
			User: name, Inbound: name + "-" + flow.inbound, RouteOutbound: "direct",
		}, nil, nil)
		if _, err := io.ReadFull(conn, make([]byte, flow.up)); err != nil {
			t.Fatal(err)
		}
		if n, err := conn.Write(make([]byte, flow.down)); err != nil || n != flow.down {
			t.Fatalf("produce synthetic download: n=%d err=%v", n, err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
