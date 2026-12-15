package sub

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

// Minimal 02A subscription regression: ordered client_inbounds is authoritative,
// local links are generated on demand (legacy JSON / residual local links are
// ignored), external links survive in order, and cache keys follow the
// assembled dependencies.
func TestSubscription02AOrderedRelationsAndCacheInvalidation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
			clearSubscriptionCacheForTest()
		})
		clearSubscriptionCacheForTest()
		seq := atomic.AddUint64(&batchFixtureSeq, 1)
		unique := fmt.Sprintf("a02a%04d", seq)

		tls := &model.Tls{
			Name:   "tls-" + unique,
			Server: json.RawMessage(`{"enabled":true,"server_name":"tls1.example"}`),
			Client: json.RawMessage(`{"enabled":true,"server_name":"tls1.example"}`),
		}
		if err := db.Create(tls).Error; err != nil {
			t.Fatal(err)
		}
		// 12 uses address override, 10 uses a stored TLS row, 11 falls back to
		// the configured subscription domain.
		in12 := &model.Inbound{Id: 12, Type: "vless", Tag: "in-12-" + unique, Enable: true,
			Addrs:   json.RawMessage(`[{"server":"12.example","server_port":443,"remark":"edge-12"}]`),
			OutJson: json.RawMessage(`{"server":"12.example"}`), Options: json.RawMessage(`{"listen_port":443}`)}
		in10 := &model.Inbound{Id: 10, Type: "vless", Tag: "in-10-" + unique, Enable: true, TlsId: tls.Id,
			Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"10.example"}`), Options: json.RawMessage(`{"listen_port":8443}`)}
		in11 := &model.Inbound{Id: 11, Type: "vless", Tag: "in-11-" + unique, Enable: true,
			Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":2080}`)}
		for _, inbound := range []*model.Inbound{in12, in10, in11} {
			if err := db.Create(inbound).Error; err != nil {
				t.Fatal(err)
			}
		}
		// Legacy JSON intentionally disagrees with the relation table and has
		// no valid local link; residual old local links must be stripped.
		client := &model.Client{
			Name: unique + "-client", Enable: true, Remark: unique + "-remark",
			Expiry:   1_900_000_000,
			Config:   json.RawMessage(`{"vless":{"uuid":"11111111-1111-4111-8111-111111111111","name":"c"}}`),
			Inbounds: json.RawMessage(`[11,12]`),
			Links: json.RawMessage(`[
				{"type":"external","remark":"ext1","uri":"socks://203.0.113.1:1080#ext1"},
				{"type":"local","remark":"` + in12.Tag + `","uri":"vless://stale-local"},
				{"type":"external","remark":"ext2","uri":"socks://203.0.113.2:1080#ext2"}
			]`),
		}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		for pos, inboundID := range []uint{12, 10, 11} {
			if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inboundID, Position: pos}).Error; err != nil {
				t.Fatal(err)
			}
		}
		group := &model.SubscriptionGroup{SubID: "grp-" + unique, ShortCode: batchShortCode("grp-" + unique), Name: "Group " + unique}
		if err := db.Create(group).Error; err != nil {
			t.Fatal(err)
		}
		member := &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: "mem-" + unique, ShortCode: batchShortCode("mem-" + unique)}
		if err := db.Create(member).Error; err != nil {
			t.Fatal(err)
		}

		svc := &GroupSubService{}
		lines := func() []string {
			body, _, err := svc.GroupContent(group.ShortCode, "", "")
			if err != nil {
				t.Fatalf("group content: %v", err)
			}
			decoded := decodeSubBody(t, *body)
			if strings.TrimSpace(decoded) == "" {
				return nil
			}
			return strings.Split(decoded, "\n")
		}
		wantOrder := func(lines []string, wantInbounds ...string) {
			t.Helper()
			if len(lines) != len(wantInbounds)+2 {
				t.Fatalf("lines=%d want %d: %q", len(lines), len(wantInbounds)+2, lines)
			}
			for i, markers := range wantInbounds {
				for _, marker := range strings.Split(markers, "|") {
					if marker != "" && !strings.Contains(lines[i], marker) {
						t.Fatalf("line %d=%q missing %q (all=%q)", i, lines[i], marker, lines)
					}
				}
			}
			if lines[len(lines)-2] != "socks://203.0.113.1:1080#ext1" || lines[len(lines)-1] != "socks://203.0.113.2:1080#ext2" {
				t.Fatalf("external link order/content changed: %q", lines)
			}
			if strings.Contains(strings.Join(lines, "\n"), "stale-local") {
				t.Fatalf("residual legacy local link was served: %q", lines)
			}
		}

		// [12,10,11] all enabled in stored position order, external after local.
		got := lines()
		wantOrder(got, "12.example", "10.example|tls1.example", ":2080")
		// Disable 11: [12,10]; re-enable restores [12,10,11].
		if err := db.Model(&model.Inbound{}).Where("id = ?", 11).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		wantOrder(lines(), "12.example", "10.example|tls1.example")
		// Admin projection keeps disabled associations; subscription projection
		// above only returned the two enabled inbounds and must not be mixed.
		adminClient, err := (&service.ClientService{}).Get(fmt.Sprint(client.Id))
		if err != nil || adminClient == nil || len(*adminClient) != 1 {
			t.Fatalf("admin client projection: %v %v", adminClient, err)
		}
		var adminLinks []map[string]string
		if err := json.Unmarshal((*adminClient)[0].Links, &adminLinks); err != nil {
			t.Fatal(err)
		}
		localCount := 0
		for _, link := range adminLinks {
			if link["type"] == "local" {
				localCount++
			}
		}
		if localCount != 3 {
			t.Fatalf("admin projection local links=%d want 3 (includes disabled inbound 11)", localCount)
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", 11).Update("enable", true).Error; err != nil {
			t.Fatal(err)
		}
		wantOrder(lines(), "12.example", "10.example|tls1.example", ":2080")

		// Warm cache, then edits to inbound, TLS, credential and configured domain
		// must be reflected by the very next request.
		if err := db.Model(&model.Inbound{}).Where("id = ?", 10).Update("addrs", json.RawMessage(`[{"server":"10b.example","server_port":8443,"remark":"edge-10"}]`)).Error; err != nil {
			t.Fatal(err)
		}
		wantOrder(lines(), "12.example", "10b.example|tls1.example", ":2080")
		if err := db.Model(&model.Tls{}).Where("id = ?", tls.Id).Updates(map[string]any{
			"server": json.RawMessage(`{"enabled":true,"server_name":"tls2.example"}`),
			"client": json.RawMessage(`{"enabled":true,"server_name":"tls2.example"}`),
		}).Error; err != nil {
			t.Fatal(err)
		}
		wantOrder(lines(), "12.example", "10b.example|tls2.example", ":2080")
		if got := lines(); !strings.Contains(got[1], "tls2.example") || strings.Contains(got[1], "tls1.example") {
			t.Fatalf("TLS edit not visible on next request: %q", got)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).
			Update("config", json.RawMessage(`{"vless":{"uuid":"22222222-2222-4222-8222-222222222222","name":"c"}}`)).Error; err != nil {
			t.Fatal(err)
		}
		if got := lines(); !strings.Contains(strings.Join(got, "\n"), "22222222-2222-4222-8222-222222222222") ||
			strings.Contains(strings.Join(got, "\n"), "11111111-1111-4111-8111-111111111111") {
			t.Fatalf("credential edit not visible on next request: %q", got)
		}

		// Configured domain fallback for the inbound without an address override.
		for _, row := range []model.Setting{{Key: "webDomain", Value: "panel-domain.example"}, {Key: "subDomain", Value: "sub-domain.example"}} {
			if err := db.Where("key = ?", row.Key).Assign(model.Setting{Value: row.Value}).FirstOrCreate(&model.Setting{}, model.Setting{Key: row.Key}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Model(&model.Setting{}).Where("key = ?", "webDomain").Update("value", "panel-domain.example").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Setting{}).Where("key = ?", "subDomain").Update("value", "sub-domain.example").Error; err != nil {
			t.Fatal(err)
		}
		got = lines()
		if !strings.Contains(got[2], "panel-domain.example") {
			t.Fatalf("configured domain fallback not applied: %q", got)
		}
		if err := db.Model(&model.Setting{}).Where("key = ?", "webDomain").Update("value", "").Error; err != nil {
			t.Fatal(err)
		}
		got = lines()
		if !strings.Contains(got[2], "sub-domain.example") || strings.Contains(got[2], "panel-domain.example") {
			t.Fatalf("subDomain fallback not applied on next request: %q", got)
		}

		// A client with no legacy local links (and stale legacy inbounds JSON) still
		// receives generated local links from its relation rows only.
		bare := &model.Client{
			Name: unique + "-bare", Enable: true, Remark: unique + "-bare-r", Expiry: 1_900_000_000,
			Config:   json.RawMessage(`{"vless":{"uuid":"33333333-3333-4333-8333-333333333333","name":"c"}}`),
			Inbounds: json.RawMessage(`[999,998]`),
			Links:    json.RawMessage(`[]`),
		}
		if err := db.Create(bare).Error; err != nil {
			t.Fatal(err)
		}
		for pos, inboundID := range []uint{10, 12} {
			if err := db.Create(&model.ClientInbound{ClientId: bare.Id, InboundId: inboundID, Position: pos}).Error; err != nil {
				t.Fatal(err)
			}
		}
		bareGroup := &model.SubscriptionGroup{SubID: "grp-" + unique + "-bare", ShortCode: batchShortCode("grp-" + unique + "-bare"), Name: "Bare " + unique}
		if err := db.Create(bareGroup).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.SubscriptionMember{GroupId: bareGroup.Id, ClientId: bare.Id, SubID: "mem-" + unique + "-bare", ShortCode: batchShortCode("mem-" + unique + "-bare")}).Error; err != nil {
			t.Fatal(err)
		}
		bareBody, _, err := svc.GroupContent(bareGroup.ShortCode, "", "")
		if err != nil {
			t.Fatalf("bare group content: %v", err)
		}
		bareLines := strings.Split(decodeSubBody(t, *bareBody), "\n")
		if len(bareLines) != 2 || !strings.Contains(bareLines[0], "10b.example") || !strings.Contains(bareLines[1], "12.example") {
			t.Fatalf("relation-only projection wrong: %q", bareLines)
		}

		// Revocation rejects the first request even with a warm cache entry.
		if err := service.SetGroupSubscriptionRevoked(group.Id, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.GroupContent(group.ShortCode, "", ""); err == nil {
			t.Fatal("revoked group accepted after warm cache")
		}
		if err := service.SetGroupSubscriptionRevoked(group.Id, false); err != nil {
			t.Fatal(err)
		}
		wantOrder(lines(), "12.example", "10b.example|tls2.example", "sub-domain.example")

		// Personal shortcode also follows the relation projection.
		pbody, _, err := svc.PersonalContent(member.ShortCode, "", "")
		if err != nil {
			t.Fatalf("personal content: %v", err)
		}
		pdecoded := decodeSubBody(t, *pbody)
		if !strings.Contains(pdecoded, "12.example") || !strings.Contains(pdecoded, "10b.example") || !strings.Contains(pdecoded, "sub-domain.example") {
			t.Fatalf("personal projection wrong: %q", pdecoded)
		}
	})
}

func TestLegacyNamePathUses02AProjectionOnBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
			clearSubscriptionCacheForTest()
		})
		tls := &model.Tls{Name: "legacy-tls", Server: json.RawMessage(`{"enabled":true,"server_name":"tls.example"}`), Client: json.RawMessage(`{"enabled":true,"server_name":"tls.example"}`)}
		if err := db.Create(tls).Error; err != nil {
			t.Fatal(err)
		}
		inbounds := []*model.Inbound{
			{Id: 12, Type: "vless", Tag: "in-c", Enable: true, TlsId: tls.Id, Addrs: json.RawMessage(`[{"server":"c.example","server_port":443,"remark":"edge-c"}]`), OutJson: json.RawMessage(`{"type":"vless","tag":"in-c","server":"c.example","server_port":443,"tls":{"enabled":true,"server_name":"tls.example"}}`), Options: json.RawMessage(`{"listen_port":443}`)},
			{Id: 10, Type: "vless", Tag: "in-a", Enable: true, TlsId: tls.Id, Addrs: json.RawMessage(`[{"server":"a.example","server_port":443,"remark":"edge-a"}]`), OutJson: json.RawMessage(`{"type":"vless","tag":"in-a","server":"a.example","server_port":443,"tls":{"enabled":true,"server_name":"tls.example"}}`), Options: json.RawMessage(`{"listen_port":443}`)},
			{Id: 11, Type: "trojan", Tag: "in-b", Enable: true, TlsId: tls.Id, Addrs: json.RawMessage(`[{"server":"b.example","server_port":8443,"remark":"edge-b"}]`), OutJson: json.RawMessage(`{"type":"trojan","tag":"in-b","server":"b.example","server_port":8443,"tls":{"enabled":true,"server_name":"tls.example"}}`), Options: json.RawMessage(`{"listen_port":8443}`)},
		}
		for _, inbound := range inbounds {
			if err := db.Create(inbound).Error; err != nil {
				t.Fatal(err)
			}
		}
		payload, _ := json.Marshal(map[string]any{
			"name": "legacy-save-user", "enable": true, "remark": "solo",
			"config": map[string]any{
				"vless":  map[string]any{"uuid": "11111111-1111-4111-8111-111111111111"},
				"trojan": map[string]any{"password": "pw"},
			},
			"inbounds": []uint{12, 10, 11},
			"links": []map[string]string{
				{"type": "local", "remark": "in-c", "uri": "vless://stale@stale.example:443#stale"},
				{"type": "external", "remark": "ext1", "uri": "socks://203.0.113.9:1080#ext1"},
				{"type": "external", "remark": "ext2", "uri": "socks://203.0.113.10:1080#ext2"},
			},
		})
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, err := (&service.ClientService{}).Save(tx, "new", payload, "evil-request-host.example"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		subBody, _, err := (&SubService{}).GetSubs("legacy-save-user")
		if err != nil {
			t.Fatalf("legacy GetSubs: %v", err)
		}
		lines := strings.Split(decodeSubBody(t, *subBody), "\n")
		if len(lines) != 5 {
			t.Fatalf("legacy plain lines=%d want 5: %q", len(lines), lines)
		}
		for i, marker := range []string{"c.example", "a.example", "b.example", "ext1", "ext2"} {
			if !strings.Contains(lines[i], marker) {
				t.Fatalf("legacy line %d=%q missing %q", i, lines[i], marker)
			}
		}
		if strings.Contains(strings.Join(lines, "\n"), "stale.example") || strings.Contains(strings.Join(lines, "\n"), "evil-request-host") {
			t.Fatalf("legacy path used stale local/host: %q", lines)
		}
		jsonBody, _, err := (&JsonService{}).GetJson("legacy-save-user", "json")
		if err != nil || jsonBody == nil {
			t.Fatalf("legacy GetJson: body=%v err=%v", jsonBody, err)
		}
		if !strings.Contains(*jsonBody, "c.example") || !strings.Contains(*jsonBody, "203.0.113.9") {
			t.Fatalf("legacy json missing projected outbound/external: %s", *jsonBody)
		}
		clashBody, _, err := (&ClashService{}).GetClash("legacy-save-user")
		if err != nil || clashBody == nil {
			t.Fatalf("legacy GetClash: body=%v err=%v", clashBody, err)
		}
		if !strings.Contains(*clashBody, "c.example") || !strings.Contains(*clashBody, "203.0.113.9") {
			t.Fatalf("legacy clash missing projected proxy/external: %s", *clashBody)
		}
	})
}
