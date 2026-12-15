package sub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func setUsageRow(t *testing.T, db *gorm.DB, clientID uint, totalUp, totalDown, baseUp, baseDown, onlineAt int64) {
	t.Helper()
	if err := db.Where("client_id = ?", clientID).Delete(&model.ClientUsage{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{
		ClientId: clientID, TotalUp: totalUp, TotalDown: totalDown,
		BaseUp: baseUp, BaseDown: baseDown, OnlineAt: onlineAt, Cycle: 2,
	}).Error; err != nil {
		t.Fatal(err)
	}
}

func applyUsageDelta(t *testing.T, db *gorm.DB, clientID uint, up, down, onlineAt int64) {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := database.ApplyClientUsageDelta(tx, clientID, up, down, onlineAt); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func resetUsage(t *testing.T, db *gorm.DB, clientIDs ...uint) {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := database.ResetClientUsage(tx, clientIDs); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func getRenderView(t *testing.T, engine *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	engine.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	return rec
}

type usageSnapshot struct {
	body    string
	headers []string
}

func captureGroupUsage(t *testing.T, gs *GroupSubService, code, token, format string) usageSnapshot {
	t.Helper()
	body, headers, err := gs.GroupContent(code, token, format)
	if err != nil || body == nil {
		t.Fatalf("GroupContent(%s,%s): body=%v err=%v", code, format, body, err)
	}
	return usageSnapshot{body: *body, headers: append([]string(nil), headers...)}
}

func capturePersonalUsage(t *testing.T, gs *GroupSubService, code, token, format string) usageSnapshot {
	t.Helper()
	body, headers, err := gs.PersonalContent(code, token, format)
	if err != nil || body == nil {
		t.Fatalf("PersonalContent(%s,%s): body=%v err=%v", code, format, body, err)
	}
	return usageSnapshot{body: *body, headers: append([]string(nil), headers...)}
}

func TestSubscription02CUsageProjectionCacheAndInvalidation(t *testing.T) {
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

		fixture := newBatchFixture(t, 2)
		clientA := fixture.clients[0]
		clientB := fixture.clients[1]
		updateClientLinks(t, clientA.Id, `[
			{"type":"external","remark":"ext1","uri":"socks://203.0.113.21:1080#ext1"}
		]`)
		updateClientLinks(t, clientB.Id, `[
			{"type":"external","remark":"ext2","uri":"socks://203.0.113.22:1080#ext2"}
		]`)
		var memberB model.SubscriptionMember
		if err := db.Where("client_id = ?", clientB.Id).First(&memberB).Error; err != nil {
			t.Fatal(err)
		}

		// Standalone legacy /<name> client (no member row) sharing the inbound.
		legacyName := "legacy02c-" + fmt.Sprintf("%d", len(fixture.group.SubID))
		legacyClient := &model.Client{
			Name: legacyName, Enable: true, Remark: legacyName + "-remark", Expiry: 1_900_100_000,
			Config:   json.RawMessage(`{"vless":{"uuid":"44444444-4444-4444-8444-444444444444","name":"c"}}`),
			Inbounds: json.RawMessage(`[999]`),
			Links:    json.RawMessage(`[{"type":"external","uri":"socks://203.0.113.23:1080#legacy"}]`),
		}
		if err := db.Create(legacyClient).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: legacyClient.Id, InboundId: fixture.inbound.Id, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}

		// Relay assignment should not affect usage cache semantics.
		plan, err := service.SaveRelayPlan(0, "relay02c-"+fmt.Sprintf("%d", len(fixture.group.SubID)),
			[]service.RelayEntry{{Name: "lineA", Server: "relay.example", ServerPort: 443}})
		if err != nil {
			t.Fatal(err)
		}
		if err := service.AssignRelayPlan(fixture.group.Id, fixture.inbound.Id, plan.Id); err != nil {
			t.Fatal(err)
		}

		// client_usage is authoritative; legacy columns are deliberately wrong.
		const bigBaseUp = int64(1)<<40 + 70
		const bigTotalUp = int64(1)<<40 + 100
		const bigBaseDown = int64(1)<<35 + 150
		const bigTotalDown = int64(1)<<35 + 200
		setUsageRow(t, db, clientA.Id, 100, 120, 70, 80, 1_800_000_000)
		setUsageRow(t, db, clientB.Id, bigTotalUp, bigTotalDown, bigBaseUp, bigBaseDown, 1_805_000_000)
		setUsageRow(t, db, legacyClient.Id, 55, 66, 5, 6, 1_810_000_000)
		clientA.Expiry = 1_900_000_000
		clientA.Volume = 50 << 30
		clientA.MaxConns = 4
		clientA.IPLimit = 2
		if err := db.Model(&model.Client{}).Where("id = ?", clientA.Id).Updates(map[string]any{
			"expiry": clientA.Expiry, "volume": clientA.Volume, "max_conns": clientA.MaxConns, "ip_limit": clientA.IPLimit,
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Client{}).Where("id IN ?", []uint{clientA.Id, clientB.Id, legacyClient.Id}).Updates(map[string]any{
			"up": 999, "down": 888, "total_up": 5, "total_down": 6, "online_at": 123,
		}).Error; err != nil {
			t.Fatal(err)
		}

		batch, err := service.LoadSubscriptionGroupBatch(db, fixture.group)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch.Clients) != 2 {
			t.Fatalf("batch clients=%d want 2", len(batch.Clients))
		}
		projA := batch.Clients[0]
		if projA.Up != 30 || projA.Down != 40 || projA.TotalUp != 70 || projA.TotalDown != 80 || projA.OnlineAt != 1_800_000_000 {
			t.Fatalf("A projection = up=%d down=%d totalUp=%d totalDown=%d online=%d", projA.Up, projA.Down, projA.TotalUp, projA.TotalDown, projA.OnlineAt)
		}
		if projA.Up+projA.TotalUp != 100 || projA.Down+projA.TotalDown != 120 {
			t.Fatalf("A lifetime mismatch: up=%d totalUp=%d down=%d totalDown=%d", projA.Up, projA.TotalUp, projA.Down, projA.TotalDown)
		}
		projB := batch.Clients[1]
		if projB.Up != 30 || projB.Down != 50 || projB.TotalUp != bigBaseUp || projB.TotalDown != bigBaseDown || projB.OnlineAt != 1_805_000_000 {
			t.Fatalf("B 64-bit projection = %+v", projB)
		}
		if projB.Up+projB.TotalUp != bigTotalUp || projB.Down+projB.TotalDown != bigTotalDown {
			t.Fatalf("B 64-bit lifetime mismatch: %+v", projB)
		}
		legacyProjection, err := service.LoadSubscriptionClientProjection(db, []uint{legacyClient.Id})
		if err != nil || len(legacyProjection) != 1 {
			t.Fatalf("legacy projection=%v err=%v", legacyProjection, err)
		}
		lp := legacyProjection[0].Client
		if lp.Up != 50 || lp.Down != 60 || lp.TotalUp != 5 || lp.TotalDown != 6 || lp.OnlineAt != 1_810_000_000 {
			t.Fatalf("legacy projection = %+v", lp)
		}
		// Admin projection uses the same original business semantics.
		adminList, err := (&service.ClientService{}).Get(fmt.Sprint(clientA.Id))
		if err != nil || adminList == nil || len(*adminList) != 1 {
			t.Fatalf("admin projection=%v err=%v", adminList, err)
		}
		if admin := (*adminList)[0]; admin.Up != 30 || admin.Down != 40 || admin.TotalUp != 70 || admin.TotalDown != 80 || admin.OnlineAt != 1_800_000_000 {
			t.Fatalf("admin projection = %+v", admin)
		}

		// Warm every subscription path and the browser view with a fixed cache.
		gs := &GroupSubService{}
		subSvc, jsonSvc, clashSvc := &SubService{}, &JsonService{}, &ClashService{}
		warm := map[string]usageSnapshot{
			"group-plain":    captureGroupUsage(t, gs, fixture.groupCode, "", ""),
			"group-json":     captureGroupUsage(t, gs, fixture.groupCode, "", "json"),
			"group-clash":    captureGroupUsage(t, gs, fixture.groupCode, "", "clash"),
			"group-happ":     captureGroupUsage(t, gs, fixture.groupCode, "", "happ"),
			"group-token":    captureGroupUsage(t, gs, fixture.group.SubID, fixture.groupToken, ""),
			"personal-plain": capturePersonalUsage(t, gs, fixture.memberCode, "", ""),
			"personal-json":  capturePersonalUsage(t, gs, fixture.memberCode, "", "json"),
			"personal-token": capturePersonalUsage(t, gs, fixture.member.SubID, fixture.memberToken, ""),
		}
		soloPlain, soloHeaders, err := subSvc.GetSubs(legacyName)
		if err != nil || soloPlain == nil {
			t.Fatalf("legacy plain: body=%v err=%v", soloPlain, err)
		}
		warm["legacy-plain"] = usageSnapshot{body: *soloPlain, headers: append([]string(nil), soloHeaders...)}
		soloJSON, _, err := jsonSvc.GetJson(legacyName, "json")
		if err != nil || soloJSON == nil {
			t.Fatalf("legacy json: %v %v", soloJSON, err)
		}
		warm["legacy-json"] = usageSnapshot{body: *soloJSON}
		soloClash, _, err := clashSvc.GetClash(legacyName)
		if err != nil || soloClash == nil {
			t.Fatalf("legacy clash: %v %v", soloClash, err)
		}
		warm["legacy-clash"] = usageSnapshot{body: *soloClash}
		for name, snap := range warm {
			if len(snap.headers) > 0 && snap.headers[0] != "" {
				for _, banned := range []string{"upload=", "download=", "total="} {
					if strings.Contains(snap.headers[0], banned) {
						t.Fatalf("%s header leaks %s: %q", name, banned, snap.headers[0])
					}
				}
			}
			if strings.Contains(snap.body, "TotalUp") || strings.Contains(snap.body, `"upload"`) || strings.Contains(snap.body, `"download"`) {
				t.Fatalf("%s body leaks traffic fields", name)
			}
		}
		if !strings.Contains(decodeSubBody(t, warm["group-plain"].body), "relay.example") {
			t.Fatalf("relay assignment missing from warm group body: %q", decodeSubBody(t, warm["group-plain"].body))
		}
		// Expiry/quota/limits keep the original business values independent of usage.
		if warm["group-plain"].headers[0] != "expire=1900000000" || !strings.HasPrefix(warm["personal-plain"].headers[0], "expire=1900000000") {
			t.Fatalf("expiry headers changed: group=%v personal=%v", warm["group-plain"].headers, warm["personal-plain"].headers)
		}
		if projA.Expiry != 1_900_000_000 || projA.Volume != 50<<30 || projA.MaxConns != 4 || projA.IPLimit != 2 {
			t.Fatalf("limits/expiry projection changed: %+v", projA)
		}
		oldOnlineText := time.Unix(1_800_000_000, 0).Format("2006-01-02 15:04")
		newOnlineText := time.Unix(1_815_000_000, 0).Format("2006-01-02 15:04")
		gin.SetMode(gin.TestMode)
		engine := gin.New()
		NewSubHandler(engine.Group("/sub"))
		viewA := getRenderView(t, engine, "/sub/view/c/"+fixture.memberCode).Body.String()
		if !strings.Contains(viewA, oldOnlineText) {
			t.Fatalf("client view missing usage online_at %q", oldOnlineText)
		}

		before := subscriptionCache.stats()
		// Only client_usage changes; legacy clients columns stay stale.
		applyUsageDelta(t, db, clientA.Id, 5, 7, 1_815_000_000)
		applyUsageDelta(t, db, legacyClient.Id, 5, 7, 1_815_000_000)

		afterA, err := service.LoadSubscriptionGroupBatch(db, fixture.group)
		if err != nil {
			t.Fatal(err)
		}
		if p := afterA.Clients[0]; p.Up != 35 || p.Down != 47 || p.TotalUp != 70 || p.TotalDown != 80 || p.OnlineAt != 1_815_000_000 {
			t.Fatalf("A projection after usage delta = %+v", p)
		}
		legacyAfter, err := service.LoadSubscriptionClientProjection(db, []uint{legacyClient.Id})
		if err != nil || len(legacyAfter) != 1 {
			t.Fatalf("legacy projection after delta: %v %v", legacyAfter, err)
		}
		if p := legacyAfter[0].Client; p.Up != 55 || p.Down != 67 || p.TotalUp != 5 || p.TotalDown != 6 || p.OnlineAt != 1_815_000_000 {
			t.Fatalf("legacy projection after delta = %+v", p)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", clientA.Id).First(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		var raw model.Client
		if err := db.First(&raw, clientA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if raw.Up != 999 || raw.Down != 888 || raw.TotalUp != 5 || raw.OnlineAt != 123 {
			t.Fatalf("legacy columns were unexpectedly maintained: %+v", raw)
		}

		// Usage-only update must not evict bodies/headers and must not leak usage.
		afterGroupPlain := captureGroupUsage(t, gs, fixture.groupCode, "", "")
		if afterGroupPlain.body != warm["group-plain"].body || fmt.Sprint(afterGroupPlain.headers) != fmt.Sprint(warm["group-plain"].headers) {
			t.Fatal("usage-only update changed group plain response")
		}
		if got := captureGroupUsage(t, gs, fixture.groupCode, "", "json"); got.body != warm["group-json"].body {
			t.Fatal("usage-only update changed group json response")
		}
		if got := captureGroupUsage(t, gs, fixture.groupCode, "", "clash"); got.body != warm["group-clash"].body {
			t.Fatal("usage-only update changed group clash response")
		}
		if got := captureGroupUsage(t, gs, fixture.group.SubID, fixture.groupToken, ""); got.body != warm["group-token"].body {
			t.Fatal("usage-only update changed legacy group token response")
		}
		if got := capturePersonalUsage(t, gs, fixture.memberCode, "", ""); got.body != warm["personal-plain"].body || fmt.Sprint(got.headers) != fmt.Sprint(warm["personal-plain"].headers) {
			t.Fatal("usage-only update changed personal plain response")
		}
		if afterA.Clients[0].Expiry != 1_900_000_000 || afterA.Clients[0].Volume != 50<<30 || afterA.Clients[0].MaxConns != 4 || afterA.Clients[0].IPLimit != 2 {
			t.Fatalf("usage update changed limits/expiry: %+v", afterA.Clients[0])
		}
		if got := capturePersonalUsage(t, gs, fixture.member.SubID, fixture.memberToken, ""); got.body != warm["personal-token"].body {
			t.Fatal("usage-only update changed legacy personal token response")
		}
		if body, _, err := subSvc.GetSubs(legacyName); err != nil || *body != warm["legacy-plain"].body {
			t.Fatalf("usage-only update changed legacy name plain: err=%v", err)
		}
		if body, _, err := jsonSvc.GetJson(legacyName, "json"); err != nil || *body != warm["legacy-json"].body {
			t.Fatalf("usage-only update changed legacy name json: err=%v", err)
		}
		if body, _, err := clashSvc.GetClash(legacyName); err != nil || *body != warm["legacy-clash"].body {
			t.Fatalf("usage-only update changed legacy name clash: err=%v", err)
		}
		afterStats := subscriptionCache.stats()
		if afterStats.Renders > before.Renders {
			t.Fatalf("usage-only update evicted body cache: before=%+v after=%+v", before, afterStats)
		}
		if afterStats.Hits <= before.Hits {
			t.Fatalf("usage-only update did not hit warm cache: before=%+v after=%+v", before, afterStats)
		}
		// Views are not cached and must show the fresh online_at from usage.
		viewA = getRenderView(t, engine, "/sub/view/c/"+fixture.memberCode).Body.String()
		if !strings.Contains(viewA, newOnlineText) || strings.Contains(viewA, oldOnlineText) {
			t.Fatalf("client view did not reflect usage online_at: want %q", newOnlineText)
		}

		// Reset then increment: history becomes baseline, new period=7, cached body stays valid.
		resetUsage(t, db, clientA.Id)
		afterReset, err := service.LoadSubscriptionGroupBatch(db, fixture.group)
		if err != nil {
			t.Fatal(err)
		}
		if p := afterReset.Clients[0]; p.Up != 0 || p.Down != 0 || p.TotalUp != 105 || p.TotalDown != 127 || p.OnlineAt != 1_815_000_000 {
			t.Fatalf("projection after reset = %+v", p)
		}
		applyUsageDelta(t, db, clientA.Id, 7, 0, 1_820_000_000)
		afterIncrement, err := service.LoadSubscriptionGroupBatch(db, fixture.group)
		if err != nil {
			t.Fatal(err)
		}
		if p := afterIncrement.Clients[0]; p.Up != 7 || p.Down != 0 || p.TotalUp != 105 || p.TotalDown != 127 || p.OnlineAt != 1_820_000_000 || p.Up+p.TotalUp != 112 {
			t.Fatalf("projection after reset+increment = %+v", p)
		}
		if got := captureGroupUsage(t, gs, fixture.groupCode, "", ""); got.body != warm["group-plain"].body {
			t.Fatal("reset/increment unnecessarily changed cached group body")
		}
		statsAfterReset := subscriptionCache.stats()
		if statsAfterReset.Renders > before.Renders {
			t.Fatalf("reset/increment evicted body cache: before=%+v after=%+v", before, statsAfterReset)
		}

		// Ordinary edit (ClientService.Save) with zero counters must not touch usage.
		payload, _ := json.Marshal(map[string]any{
			"id": clientA.Id, "name": clientA.Name, "enable": true, "remark": clientA.Remark,
			"desc": "edited-desc", "maxConns": 9, "expiry": clientA.Expiry, "volume": clientA.Volume,
			"up": 0, "down": 0, "totalUp": 0, "totalDown": 0,
			"config":   json.RawMessage(clientA.Config),
			"inbounds": []uint{fixture.inbound.Id},
			"links":    []map[string]string{{"type": "external", "remark": "ext1", "uri": "socks://203.0.113.21:1080#ext1"}},
		})
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, err := (&service.ClientService{}).Save(tx, "edit", payload, "request-host.example"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		usageAfterEdit, err := database.LoadClientUsage(db, []uint{clientA.Id})
		if err != nil {
			t.Fatal(err)
		}
		row := usageAfterEdit[clientA.Id]
		if row.TotalUp != 112 || row.BaseUp != 105 || row.TotalDown != 127 || row.BaseDown != 127 || row.OnlineAt != 1_820_000_000 {
			t.Fatalf("ordinary edit changed usage row: %+v", row)
		}
		if got := captureGroupUsage(t, gs, fixture.groupCode, "", ""); got.body != warm["group-plain"].body {
			t.Fatal("ordinary edit of non-render fields unnecessarily changed cached group body")
		}
		// A render-relevant edit (remark) must invalidate body/title but keep usage.
		payload2, _ := json.Marshal(map[string]any{
			"id": clientA.Id, "name": clientA.Name, "enable": true, "remark": clientA.Remark + "-edited",
			"desc": "edited-desc", "maxConns": 9, "expiry": clientA.Expiry, "volume": clientA.Volume,
			"up": 0, "down": 0, "totalUp": 0, "totalDown": 0,
			"config":   json.RawMessage(clientA.Config),
			"inbounds": []uint{fixture.inbound.Id},
			"links":    []map[string]string{{"type": "external", "remark": "ext1", "uri": "socks://203.0.113.21:1080#ext1"}},
		})
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, err := (&service.ClientService{}).Save(tx, "edit", payload2, "request-host.example"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		editedPersonal := capturePersonalUsage(t, gs, fixture.memberCode, "", "")
		if !strings.Contains(editedPersonal.headers[2], "-edited") {
			t.Fatalf("remark edit not reflected in title: %v", editedPersonal.headers)
		}
		usageAfterRemark, _ := database.LoadClientUsage(db, []uint{clientA.Id})
		if usageAfterRemark[clientA.Id].TotalUp != 112 || usageAfterRemark[clientA.Id].BaseUp != 105 {
			t.Fatalf("remark edit changed usage: %+v", usageAfterRemark[clientA.Id])
		}

		// Same-name delete + recreate must not inherit old usage or old cached links.
		oldBID := clientB.Id
		oldBCode := memberB.ShortCode
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, _, err := (&service.ClientService{}).DeleteClients(tx, []uint{oldBID}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.PersonalContent(oldBCode, "", ""); err == nil {
			t.Fatal("deleted member personal link still served from warm cache")
		}
		if used, err := database.LoadClientUsage(db, []uint{oldBID}); err != nil || len(used) != 0 {
			t.Fatalf("deleted client usage row left behind: %v %v", used, err)
		}
		var remainingOld int64
		if err := db.Model(&model.Client{}).Where("id = ?", oldBID).Count(&remainingOld).Error; err != nil {
			t.Fatal(err)
		}
		if remainingOld != 0 {
			t.Fatalf("deleted client %d still present", oldBID)
		}
		// Recreate a client with the same name via the real save path.
		newPayload, _ := json.Marshal(map[string]any{
			"name": clientB.Name, "enable": true, "remark": "recreated",
			"config":   json.RawMessage(clientB.Config),
			"inbounds": []uint{fixture.inbound.Id},
			"links":    []map[string]string{},
		})
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, err := (&service.ClientService{}).Save(tx, "new", newPayload, "request-host.example"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		newB := &model.Client{}
		if err := db.Where("name = ?", clientB.Name).First(newB).Error; err != nil {
			t.Fatal(err)
		}
		if newB.Id == oldBID {
			t.Fatalf("recreated client reused old ID %d", oldBID)
		}
		newProjection, err := service.LoadSubscriptionClientProjection(db, []uint{newB.Id})
		if err != nil || len(newProjection) != 1 {
			t.Fatalf("recreated projection=%v err=%v", newProjection, err)
		}
		if p := newProjection[0].Client; p.Up != 0 || p.Down != 0 || p.TotalUp != 0 || p.TotalDown != 0 || p.OnlineAt != 0 {
			t.Fatalf("recreated client inherited old usage: %+v", p)
		}
		newGroup := &model.SubscriptionGroup{SubID: "grp-new-" + fixture.group.SubID, ShortCode: batchShortCode("grp-new-" + fixture.group.SubID), Name: "New " + fixture.group.Name}
		if err := db.Create(newGroup).Error; err != nil {
			t.Fatal(err)
		}
		newMember := &model.SubscriptionMember{GroupId: newGroup.Id, ClientId: newB.Id, SubID: "mem-new-" + fixture.group.SubID, ShortCode: batchShortCode("mem-new-" + fixture.group.SubID)}
		if err := db.Create(newMember).Error; err != nil {
			t.Fatal(err)
		}
		newPersonal := capturePersonalUsage(t, gs, newMember.ShortCode, "", "")
		if decoded := decodeSubBody(t, newPersonal.body); !strings.Contains(decoded, "recreated") {
			t.Fatalf("recreated subscription wrong: %q", decoded)
		}
		newView := getRenderView(t, engine, "/sub/view/c/"+newMember.ShortCode).Body.String()
		if strings.Contains(newView, newOnlineText) || strings.Contains(newView, oldOnlineText) || !strings.Contains(newView, "暂无记录") {
			t.Fatalf("recreated client view inherited old online_at: %s", newView)
		}

		// Warm-cache rotation/revocation first request still fails closed.
		oldCode := fixture.memberCode
		if _, err := service.RotateMemberSubscriptionToken(fixture.member.Id); err != nil {
			t.Fatal(err)
		}
		if err := db.First(fixture.member, fixture.member.Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.PersonalContent(oldCode, "", ""); err == nil {
			t.Fatal("old member short code served from warm cache after rotation")
		}
		fixture.memberCode = fixture.member.ShortCode
		if _, _, err := gs.PersonalContent(fixture.memberCode, "", ""); err != nil {
			t.Fatalf("rotated member code failed: %v", err)
		}
		if err := service.SetGroupSubscriptionRevoked(fixture.group.Id, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.GroupContent(fixture.groupCode, "", ""); err == nil {
			t.Fatal("revoked group served from warm cache")
		}
		if err := service.SetGroupSubscriptionRevoked(fixture.group.Id, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.GroupContent(fixture.groupCode, "", ""); err != nil {
			t.Fatalf("restored group failed: %v", err)
		}

		// Backup/restore must restore usage rows and render inputs without
		// serving pre-restore usage or stale cached bodies.
		backupPath := filepath.Join(t.TempDir(), "02c.suibak")
		backupFile, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.BuildBackup(backupFile, ""); err != nil {
			backupFile.Close()
			t.Fatal(err)
		}
		backupFile.Close()
		backupGroupBody := captureGroupUsage(t, gs, fixture.groupCode, "", "").body
		backupLegacyBody, _, err := subSvc.GetSubs(legacyName)
		if err != nil || backupLegacyBody == nil {
			t.Fatalf("backup legacy body: %v %v", backupLegacyBody, err)
		}
		backupLegacySnapshot := *backupLegacyBody
		// Mutate after backup: usage of A and legacy, plus render input of legacy.
		applyUsageDelta(t, db, clientA.Id, 700, 800, 1_830_000_000)
		applyUsageDelta(t, db, legacyClient.Id, 900, 1000, 1_830_000_000)
		if err := db.Model(&model.Client{}).Where("id = ?", legacyClient.Id).
			Updates(map[string]any{"expiry": 1_800_999_999, "links": json.RawMessage(`[{"type":"external","uri":"socks://203.0.113.99:1080#mutated"}]`)}).Error; err != nil {
			t.Fatal(err)
		}
		mutatedLegacy, _, err := subSvc.GetSubs(legacyName)
		if err != nil || mutatedLegacy == nil || *mutatedLegacy == backupLegacySnapshot || !strings.Contains(decodeSubBody(t, *mutatedLegacy), "203.0.113.99") {
			t.Fatalf("post-backup mutation not reflected: %v", err)
		}
		if _, err := database.RestoreBackup(backupPath); err != nil {
			t.Fatalf("RestoreBackup: %v", err)
		}
		db = database.GetDB()
		restoredUsage, err := database.LoadClientUsage(db, []uint{clientA.Id, legacyClient.Id})
		if err != nil {
			t.Fatal(err)
		}
		if rowA := restoredUsage[clientA.Id]; rowA.TotalUp != 112 || rowA.BaseUp != 105 || rowA.TotalDown != 127 || rowA.BaseDown != 127 || rowA.OnlineAt != 1_820_000_000 {
			t.Fatalf("restored A usage wrong: %+v", rowA)
		}
		if rowL := restoredUsage[legacyClient.Id]; rowL.TotalUp != 60 || rowL.BaseUp != 5 || rowL.TotalDown != 73 || rowL.BaseDown != 6 || rowL.OnlineAt != 1_815_000_000 {
			t.Fatalf("restored legacy usage wrong: %+v", rowL)
		}
		if got := captureGroupUsage(t, gs, fixture.groupCode, "", ""); got.body != backupGroupBody {
			t.Fatal("post-restore group body did not match backup state")
		}
		restoredLegacy, _, err := subSvc.GetSubs(legacyName)
		if err != nil || restoredLegacy == nil || *restoredLegacy != backupLegacySnapshot {
			t.Fatalf("post-restore legacy body did not match backup state: %v", err)
		}
		restoredProjection, err := service.LoadSubscriptionGroupBatch(db, fixture.group)
		if err != nil {
			t.Fatal(err)
		}
		if p := restoredProjection.Clients[0]; p.Up != 7 || p.Down != 0 || p.TotalUp != 105 || p.TotalDown != 127 || p.OnlineAt != 1_820_000_000 {
			t.Fatalf("post-restore projection wrong: %+v", p)
		}
		restoredView := getRenderView(t, engine, "/sub/view/c/"+fixture.memberCode).Body.String()
		if !strings.Contains(restoredView, time.Unix(1_820_000_000, 0).Format("2006-01-02 15:04")) || strings.Contains(restoredView, time.Unix(1_830_000_000, 0).Format("2006-01-02 15:04")) {
			t.Fatal("post-restore view showed pre-restore usage")
		}
	})
}

func TestSubscription02CGroupColdHotSQLAndUsageOnBothBackends(t *testing.T) {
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
		gs := &GroupSubService{}
		groupColdSQL := map[int]int64{}
		personalColdSQL := map[int]int64{}
		for _, size := range []int{10, 100, 1000} {
			fixture := newBatchFixture(t, size)
			usages := make([]model.ClientUsage, 0, size)
			for i, client := range fixture.clients {
				baseUp := int64(1<<33) + int64(i*10)
				baseDown := int64(1<<34) + int64(i*20)
				usages = append(usages, model.ClientUsage{
					ClientId:  client.Id,
					TotalUp:   baseUp + int64(100+i),
					TotalDown: baseDown + int64(50+i),
					BaseUp:    baseUp, BaseDown: baseDown,
					OnlineAt: 1_800_000_000 + int64(i), Cycle: 3,
				})
			}
			if err := db.CreateInBatches(usages, 100).Error; err != nil {
				t.Fatal(err)
			}
			counter := startSQLCount(db)
			start := time.Now()
			groupBody, headers, err := gs.GroupContent(fixture.groupCode, "", "")
			groupColdDur := time.Since(start)
			sqlCold := counter.stop(db)
			if err != nil || groupBody == nil {
				t.Fatalf("size %d group cold: %v", size, err)
			}
			if lines := strings.Split(decodeSubBody(t, *groupBody), "\n"); len(lines) != size {
				t.Fatalf("size %d group lines=%d", size, len(lines))
			}
			projection, err := service.LoadSubscriptionGroupBatch(db, fixture.group)
			if err != nil {
				t.Fatal(err)
			}
			firstUsage := projection.Clients[0]
			lastUsage := projection.Clients[len(projection.Clients)-1]
			lastIndex := size - 1
			if firstUsage.Up != 100 || firstUsage.Down != 50 || firstUsage.TotalUp != int64(1<<33) || firstUsage.TotalDown != int64(1<<34) {
				t.Fatalf("size %d first projection usage = up=%d down=%d totalUp=%d totalDown=%d", size, firstUsage.Up, firstUsage.Down, firstUsage.TotalUp, firstUsage.TotalDown)
			}
			expectedLastBaseUp := int64(1<<33) + int64(lastIndex*10)
			expectedLastBaseDown := int64(1<<34) + int64(lastIndex*20)
			if lastUsage.Up != int64(100+lastIndex) || lastUsage.Down != int64(50+lastIndex) ||
				lastUsage.TotalUp != expectedLastBaseUp || lastUsage.TotalDown != expectedLastBaseDown ||
				lastUsage.OnlineAt != 1_800_000_000+int64(lastIndex) {
				t.Fatalf("size %d last projection usage = %+v", size, lastUsage)
			}

			counter = startSQLCount(db)
			start = time.Now()
			hotBody, _, err := gs.GroupContent(fixture.groupCode, "", "")
			groupHotDur := time.Since(start)
			sqlHot := counter.stop(db)
			if err != nil || hotBody == nil || *hotBody != *groupBody {
				t.Fatalf("size %d group hot mismatch: %v", size, err)
			}
			groupColdSQL[size] = sqlCold

			counter = startSQLCount(db)
			personalBody, personalHeaders, err := gs.PersonalContent(fixture.memberCode, "", "")
			sqlPersonalCold := counter.stop(db)
			if err != nil || personalBody == nil {
				t.Fatalf("size %d personal cold: %v", size, err)
			}
			counter = startSQLCount(db)
			personalHot, _, err := gs.PersonalContent(fixture.memberCode, "", "")
			sqlPersonalHot := counter.stop(db)
			if err != nil || personalHot == nil || *personalHot != *personalBody {
				t.Fatalf("size %d personal hot mismatch: %v", size, err)
			}
			personalColdSQL[size] = sqlPersonalCold
			if headers[0] != fmt.Sprintf("expire=%d", fixture.clients[0].Expiry) || !strings.HasPrefix(personalHeaders[0], "expire=") {
				t.Fatalf("size %d expiry headers group=%q personal=%q", size, headers[0], personalHeaders[0])
			}
			t.Logf("size=%d group_cold_sql=%d group_hot_sql=%d group_cold_ms=%.2f group_hot_ms=%.2f personal_cold_sql=%d personal_hot_sql=%d bytes=%d usage_up=%d usage_down=%d usage_total_up=%d usage_total_down=%d usage_online_at=%d",
				size, sqlCold, sqlHot, float64(groupColdDur.Microseconds())/1000, float64(groupHotDur.Microseconds())/1000,
				sqlPersonalCold, sqlPersonalHot, len(*groupBody),
				firstUsage.Up, firstUsage.Down, firstUsage.TotalUp, firstUsage.TotalDown, firstUsage.OnlineAt)
			if sqlCold > 35 || sqlHot > sqlCold+1 || sqlPersonalCold > 15 || sqlPersonalHot > sqlPersonalCold+1 {
				t.Fatalf("size %d SQL not bounded: group cold=%d hot=%d personal cold=%d hot=%d", size, sqlCold, sqlHot, sqlPersonalCold, sqlPersonalHot)
			}
		}
		// clients / client_inbounds / client_usage are the three ID-chunked reads
		// (400 ids per chunk): 10 and 100 use one chunk, 1000 uses three -> +6 max.
		chunks := func(n int) int64 { return int64((n + 399) / 400) }
		allowedDelta := 3 * (chunks(1000) - chunks(10))
		if delta := groupColdSQL[1000] - groupColdSQL[10]; delta > allowedDelta {
			t.Fatalf("group SQL delta=%d exceeds chunked reads delta=%d: size10=%d size1000=%d", delta, allowedDelta, groupColdSQL[10], groupColdSQL[1000])
		}
		if groupColdSQL[100] != groupColdSQL[10] {
			t.Fatalf("10/100 groups should share one-chunk SQL: size10=%d size100=%d", groupColdSQL[10], groupColdSQL[100])
		}
		if personalColdSQL[1000] != personalColdSQL[10] || personalColdSQL[100] != personalColdSQL[10] {
			t.Fatalf("personal SQL changed with group size: 10=%d 100=%d 1000=%d", personalColdSQL[10], personalColdSQL[100], personalColdSQL[1000])
		}
	})
}
