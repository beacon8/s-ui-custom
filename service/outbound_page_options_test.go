package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func TestOutboundOnlinesBoundedPageIDs(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		seed := []model.Outbound{
			{Type: "socks", Tag: "online-1", Options: json.RawMessage(`{"server":"198.51.100.1","server_port":1080,"password":"secret-1"}`)},
			{Type: "http", Tag: "offline-2", Options: json.RawMessage(`{"server":"198.51.100.2","server_port":8080}`)},
			{Type: "socks", Tag: "online-3", Options: json.RawMessage(`{"server":"198.51.100.3","server_port":1081}`)},
			{Type: "block", Tag: "online-4", Options: json.RawMessage(`{}`)},
		}
		for i := range seed {
			if err := db.Create(&seed[i]).Error; err != nil {
				t.Fatal(err)
			}
		}
		old := onlineResources
		defer func() {
			statsMu.Lock()
			onlineResources = old
			statsMu.Unlock()
		}()
		publishOnlineResources(&onlines{
			Outbound: []string{"online-1", "online-3", "online-4", "not-in-page"},
			User:     []string{"all-users-must-not-be-enumerated"},
		})
		svc := &OutboundService{}

		res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{seed[1].Id, seed[0].Id, seed[3].Id, seed[0].Id, 999}})
		if ce != nil {
			t.Fatalf("onlines failed: %+v", ce)
		}
		if len(res.Online) != 2 || res.Online[0] != seed[0].Id || res.Online[1] != seed[3].Id {
			t.Fatalf("bounded online ids wrong: %+v", res.Online)
		}
		raw, _ := json.Marshal(res)
		for _, leaked := range []string{"online-1", "offline-2", "all-users-must-not-be-enumerated", "secret-1"} {
			if strings.Contains(string(raw), leaked) {
				t.Fatalf("onlines response leaked %q: %s", leaked, raw)
			}
		}
		empty, ce := svc.OutboundOnlines(OutboundOnlineRequest{})
		if ce != nil || len(empty.Online) != 0 {
			t.Fatalf("empty request wrong: %+v ce=%+v", empty, ce)
		}
		if _, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{0}}); ce == nil || ce.Code != "INVALID_IDS" {
			t.Fatalf("zero id should be INVALID_IDS: %+v", ce)
		}
		tooMany := make([]uint, outboundOnlineMaxIDs+1)
		for i := range tooMany {
			tooMany[i] = uint(i + 1)
		}
		if _, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: tooMany}); ce == nil || ce.Code != "INVALID_IDS" || ce.Field != "ids" {
			t.Fatalf("oversized ids should be INVALID_IDS: %+v", ce)
		}
	})
}

func TestOutboundOptionsBoundedProjectionAndEndpoints(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("1 = 1").Delete(&model.Endpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		outbounds := []model.Outbound{
			{Type: "socks", Tag: "hk-1", Options: json.RawMessage(`{"server":"198.51.100.1","server_port":1080,"username":"u","password":"outbound-secret"}`)},
			{Type: "http", Tag: "jp-1", Options: json.RawMessage(`{"server":"198.51.100.2","server_port":8080,"password":"outbound-secret-2"}`)},
			{Type: "selector", Tag: "selector-1", Options: json.RawMessage(`{"outbounds":["hk-1"]}`)},
		}
		for i := range outbounds {
			if err := db.Create(&outbounds[i]).Error; err != nil {
				t.Fatal(err)
			}
		}
		endpoints := []model.Endpoint{
			{Type: "wireguard", Tag: "ep-hk", Options: json.RawMessage(`{"private_key":"endpoint-secret","peers":[{"public_key":"peer-secret"}]}`), Ext: json.RawMessage(`{"keys":[{"private_key":"ext-secret"}]}`)},
			{Type: "warp", Tag: "ep-jp", Options: json.RawMessage(`{"access_token":"warp-secret"}`)},
		}
		for i := range endpoints {
			if err := db.Create(&endpoints[i]).Error; err != nil {
				t.Fatal(err)
			}
		}
		svc := &OutboundService{}

		first, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Limit: 2})
		if ce != nil {
			t.Fatalf("options first page failed: %+v", ce)
		}
		if len(first.Items) != 2 || first.NextCursor == "" {
			t.Fatalf("options first page unexpected: %+v", first)
		}
		if first.Items[0].Kind != "outbound" || first.Items[0].Tag != "hk-1" || first.Items[0].Type != "socks" {
			t.Fatalf("first outbound option wrong: %+v", first.Items[0])
		}
		second, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Limit: 2, Cursor: first.NextCursor})
		if ce != nil {
			t.Fatalf("options second page failed: %+v", ce)
		}
		if len(second.Items) != 2 || second.Items[0].Tag != "selector-1" || second.Items[1].Kind != "endpoint" || second.Items[1].Tag != "ep-hk" {
			t.Fatalf("options second page wrong: %+v", second.Items)
		}
		if second.NextCursor == "" {
			t.Fatalf("options second page should have next cursor: %+v", second)
		}
		last, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Limit: 2, Cursor: second.NextCursor})
		if ce != nil || len(last.Items) != 1 || last.Items[0].Kind != "endpoint" || last.Items[0].Tag != "ep-jp" || last.NextCursor != "" {
			t.Fatalf("options last page wrong: %+v ce=%+v", last, ce)
		}
		raw, _ := json.Marshal(first)
		secondRaw, _ := json.Marshal(second)
		lastRaw, _ := json.Marshal(last)
		allRaw := string(raw) + string(secondRaw) + string(lastRaw)
		for _, secret := range []string{"outbound-secret", "endpoint-secret", "peer-secret", "ext-secret", "warp-secret", "private_key", "access_token", "password", "server"} {
			if strings.Contains(allRaw, secret) {
				t.Fatalf("options response leaked %q: %s", secret, allRaw)
			}
		}

		outboundOnly, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "outbound", Limit: 100})
		if ce != nil || len(outboundOnly.Items) != 3 {
			t.Fatalf("outbound kind should exclude endpoints: %+v ce=%+v", outboundOnly, ce)
		}
		for _, item := range outboundOnly.Items {
			if item.Kind != "outbound" {
				t.Fatalf("outbound kind returned %q: %+v", item.Kind, item)
			}
		}
		endpointOnly, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "endpoint", Limit: 100})
		if ce != nil || len(endpointOnly.Items) != 2 {
			t.Fatalf("endpoint kind wrong: %+v ce=%+v", endpointOnly, ce)
		}
		for _, item := range endpointOnly.Items {
			if item.Kind != "endpoint" {
				t.Fatalf("endpoint kind returned %q: %+v", item.Kind, item)
			}
		}

		filtered, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Q: "HK", Limit: 100})
		if ce != nil || len(filtered.Items) != 2 || filtered.Items[0].Tag != "hk-1" || filtered.Items[1].Kind != "endpoint" || filtered.Items[1].Tag != "ep-hk" {
			t.Fatalf("options search wrong: %+v ce=%+v", filtered, ce)
		}
		backfill, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Tags: []string{"ep-jp", "hk-1", "missing", "hk-1"}, IDs: []uint{outbounds[1].Id}, Limit: 100})
		if ce != nil {
			t.Fatalf("options backfill failed: %+v", ce)
		}
		if len(backfill.Items) != 3 || backfill.Items[0].ID != outbounds[1].Id || backfill.Items[1].Tag != "ep-jp" || backfill.Items[2].Tag != "hk-1" {
			t.Fatalf("options backfill wrong: %+v", backfill.Items)
		}
		if backfill.NextCursor != "" {
			t.Fatalf("backfill must not page: %+v", backfill)
		}

		if _, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "other"}); ce == nil || ce.Code != "INVALID_FILTER" {
			t.Fatalf("bad kind should be INVALID_FILTER: %+v", ce)
		}
		if _, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Cursor: "bad"}); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatalf("bad cursor should be INVALID_CURSOR: %+v", ce)
		}
		if _, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Limit: 101}); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatalf("oversized limit should be INVALID_PAGINATION: %+v", ce)
		}
		if _, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "outbound", Cursor: first.NextCursor}); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("cursor wrong kind should be CURSOR_MISMATCH: %+v", ce)
		}
		tooManyTags := make([]string, outboundOptionsMaxSelect+1)
		for i := range tooManyTags {
			tooManyTags[i] = "tag"
		}
		if _, ce := svc.OutboundOptions(OutboundOptionsRequest{Kind: "all", Tags: tooManyTags}); ce == nil || ce.Code != "INVALID_FILTER" || ce.Field != "tags" {
			t.Fatalf("oversized tags should be INVALID_FILTER: %+v", ce)
		}
	})
}
