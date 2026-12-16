package service

import (
	"fmt"
	"testing"
)

func TestInboundPageUsesPublishedInboundTagsBeyondSummaryPreview(t *testing.T) {
	statsMu.Lock()
	old := onlineResources
	statsMu.Unlock()
	t.Cleanup(func() {
		statsMu.Lock()
		onlineResources = old
		statsMu.Unlock()
	})
	published := &onlines{User: []string{"offline-user"}, Outbound: []string{"offline-outbound"}}
	for i := 0; i <= onlineSummaryPreviewLimit; i++ {
		published.Inbound = append(published.Inbound, fmt.Sprintf("in-%d", i))
	}
	published.Inbound = append(published.Inbound, "in-0")
	publishOnlineResources(published)
	rows := []InboundListItem{
		{Tag: "in-0"}, {Tag: fmt.Sprintf("in-%d", onlineSummaryPreviewLimit)}, {Tag: "offline-user"}, {Tag: "offline-outbound"},
	}
	markInboundPageOnlines(rows)
	for i, row := range rows {
		if row.Online != (i < 2) {
			t.Errorf("tag %s online=%v", row.Tag, row.Online)
		}
	}
}
