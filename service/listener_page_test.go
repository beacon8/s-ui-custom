package service

import (
	"context"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func TestEndpointPageUsesPublishedInboundAndOutboundOnlinesBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		statsMu.Lock()
		previous := onlineResources
		statsMu.Unlock()
		t.Cleanup(func() {
			statsMu.Lock()
			onlineResources = previous
			statsMu.Unlock()
		})
		rows := []model.Endpoint{{Type: "warp", Tag: "page-endpoint-inbound"}, {Type: "warp", Tag: "page-endpoint-outbound"}, {Type: "warp", Tag: "page-endpoint-user-only"}}
		if err := db.Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		svc := &EndpointService{}
		check := func(want ...bool) {
			t.Helper()
			page, err := svc.EndpointPage(context.Background(), ListenerPageRequest{Q: "page-endpoint"})
			if err != nil || page == nil || len(page.Items) != len(want) {
				t.Fatalf("endpoint page: %+v err=%+v", page, err)
			}
			for i, online := range want {
				if page.Items[i].Tag != rows[i].Tag || page.Items[i].Online != online {
					t.Fatalf("endpoint page row %d: %+v, want online=%v", i, page.Items[i], online)
				}
			}
		}
		publishOnlineResources(&onlines{Inbound: []string{rows[0].Tag}, Outbound: []string{rows[1].Tag}, User: []string{rows[2].Tag}})
		check(true, true, false)
		publishOnlineResources(nil)
		check(false, false, false)
	})
}
