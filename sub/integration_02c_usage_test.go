package sub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func iv3DecodeBody(t *testing.T, body *string) string {
	t.Helper()
	if body == nil {
		t.Fatal("nil subscription body")
	}
	if decoded, err := base64.StdEncoding.DecodeString(*body); err == nil {
		return string(decoded)
	}
	return *body
}

func iv3Setup(t *testing.T) (*gorm.DB, *model.Inbound, model.Client, *model.SubscriptionGroup, *model.SubscriptionMember) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("settings: %v", err)
	}
	inbound := &model.Inbound{
		Id: 10, Type: "socks", Tag: "v3-in", Enable: true,
		Addrs:   json.RawMessage(`[{"server":"v3.example","server_port":443,"remark":"edge-v3"}]`),
		OutJson: json.RawMessage(`{"type":"socks","tag":"v3-in","server":"v3.example","server_port":443}`),
		Options: json.RawMessage(`{"listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	links := []map[string]string{{"type": "external", "remark": "v3ext", "uri": "socks://203.0.113.9:1080#v3ext"}}
	payload := iv3ClientPayload(0, "v3-user", "v3", []uint{inbound.Id}, links)
	data, _ := json.Marshal(payload)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if _, err := (&service.ClientService{}).Save(tx, "new", data, "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("create client: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	var client model.Client
	if err := db.Where("name = ?", "v3-user").First(&client).Error; err != nil {
		t.Fatal(err)
	}
	group := &model.SubscriptionGroup{SubID: "v3-group-sub", Name: "V3 Group"}
	if err := db.Create(group).Error; err != nil {
		t.Fatal(err)
	}
	member := &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: "v3-member-sub"}
	if err := db.Create(member).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.RotateGroupSubscriptionToken(group.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RotateMemberSubscriptionToken(member.Id); err != nil {
		t.Fatal(err)
	}
	if err := db.First(group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(member, member.Id).Error; err != nil {
		t.Fatal(err)
	}
	return db, inbound, client, group, member
}

func iv3ClientPayload(id uint, name, remark string, inbounds []uint, links []map[string]string) map[string]any {
	return map[string]any{
		"id": id, "name": name, "enable": true, "remark": remark,
		"config": map[string]any{
			"socks": map[string]any{"username": name, "password": "v3-pass"},
		},
		"inbounds": inbounds, "links": links,
	}
}

func iv3AdminClient(t *testing.T, db *gorm.DB, id uint) model.Client {
	t.Helper()
	list, err := (&service.ClientService{}).Get(strconv.FormatUint(uint64(id), 10))
	if err != nil || list == nil || len(*list) != 1 {
		t.Fatalf("ClientService.Get(%d): %v %v", id, list, err)
	}
	return (*list)[0]
}

func iv3BatchUsage(t *testing.T, db *gorm.DB, group *model.SubscriptionGroup, member *model.SubscriptionMember, clientID uint) (model.Client, model.Client) {
	t.Helper()
	groupBatch, err := service.LoadSubscriptionGroupBatch(db, group)
	if err != nil {
		t.Fatalf("LoadSubscriptionGroupBatch: %v", err)
	}
	var groupClient model.Client
	found := false
	for _, c := range groupBatch.Clients {
		if c != nil && c.Id == clientID {
			groupClient = *c
			found = true
		}
	}
	if !found {
		t.Fatalf("group batch missing client %d", clientID)
	}
	memberBatch, err := service.LoadSubscriptionMemberBatch(db, member)
	if err != nil {
		t.Fatalf("LoadSubscriptionMemberBatch: %v", err)
	}
	if len(memberBatch.Clients) != 1 || memberBatch.Clients[0] == nil {
		t.Fatalf("member batch clients = %+v", memberBatch.Clients)
	}
	return groupClient, *memberBatch.Clients[0]
}

func iv3FetchPlain(t *testing.T, gs *GroupSubService, credential, token string, personal bool) (string, []string) {
	t.Helper()
	var body *string
	var headers []string
	var err error
	if personal {
		body, headers, err = gs.PersonalContent(credential, token, "")
	} else {
		body, headers, err = gs.GroupContent(credential, token, "")
	}
	if err != nil {
		t.Fatalf("subscription request (personal=%v): %v", personal, err)
	}
	return iv3DecodeBody(t, body), headers
}

func iv3AssertNoUsageDisplay(t *testing.T, label string, headers []string) {
	t.Helper()
	joined := strings.Join(headers, " ")
	for _, banned := range []string{"upload=", "download=", "total=", "used=", "quota="} {
		if strings.Contains(joined, banned) {
			t.Fatalf("%s headers leaked usage marker %q: %v", label, banned, headers)
		}
	}
	if len(headers) > 0 && headers[0] != "" {
		t.Fatalf("%s userinfo header must only carry explicit expiry (none set), got %q", label, headers[0])
	}
}

func TestIntegrationV3SubscriptionUsageCoherence(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		// Cache isolation only at scenario start; never cleared between a warm
		// request and usage mutation.
		clearSubscriptionCacheForTest()
		t.Cleanup(clearSubscriptionCacheForTest)

		db, inbound, client, group, member := iv3Setup(t)
		gs := &GroupSubService{}
		groupPlainBefore, groupHeadersBefore := iv3FetchPlain(t, gs, group.ShortCode, "", false)
		personalPlainBefore, personalHeadersBefore := iv3FetchPlain(t, gs, member.ShortCode, "", true)
		if !strings.Contains(groupPlainBefore, "v3.example") || !strings.Contains(groupPlainBefore, "v3ext") {
			t.Fatalf("warm group plain = %q", groupPlainBefore)
		}
		if !strings.Contains(personalPlainBefore, "v3.example") || !strings.Contains(personalPlainBefore, "v3ext") {
			t.Fatalf("warm personal plain = %q", personalPlainBefore)
		}
		iv3AssertNoUsageDisplay(t, "warm group", groupHeadersBefore)
		iv3AssertNoUsageDisplay(t, "warm personal", personalHeadersBefore)

		// Old-value projection: legacy total 70/80 + current 30/40 = lifetime
		// 100/120, baseline 70/80. Both admin and subscription service
		// projections must agree.
		if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", client.Id).Updates(map[string]any{
			"total_up": 100, "total_down": 120, "base_up": 70, "base_down": 80, "online_at": 1700000300, "cycle": 0,
		}).Error; err != nil {
			t.Fatal(err)
		}
		admin := iv3AdminClient(t, db, client.Id)
		if admin.Up != 30 || admin.Down != 40 || admin.TotalUp != 70 || admin.TotalDown != 80 || admin.OnlineAt != 1700000300 {
			t.Fatalf("admin old-value projection = up/down %d/%d total %d/%d online %d", admin.Up, admin.Down, admin.TotalUp, admin.TotalDown, admin.OnlineAt)
		}
		groupClient, memberClient := iv3BatchUsage(t, db, group, member, client.Id)
		for label, c := range map[string]model.Client{"group": groupClient, "member": memberClient} {
			if c.Up != admin.Up || c.Down != admin.Down || c.TotalUp != admin.TotalUp || c.TotalDown != admin.TotalDown || c.OnlineAt != admin.OnlineAt {
				t.Fatalf("%s projection usage = %d/%d %d/%d online %d, admin = %d/%d %d/%d online %d",
					label, c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt, admin.Up, admin.Down, admin.TotalUp, admin.TotalDown, admin.OnlineAt)
			}
		}
		directProj, err := service.LoadSubscriptionClientProjection(db, []uint{client.Id})
		if err != nil || len(directProj) != 1 || directProj[0].Client.Up != 30 || directProj[0].Client.TotalUp != 70 {
			t.Fatalf("LoadSubscriptionClientProjection old usage = %+v %v", directProj, err)
		}

		// Real subscription requests after a usage-only change must keep the
		// unchanged protocol body/header from the warm cache: Hits increase,
		// Renders do not increase (usage is not part of the subscription
		// contract, so evicting the body would be wasted work). Admin/group/
		// personal projections and the uncached view still read the fresh
		// client_usage row.
		statsBefore := subscriptionCache.stats()
		groupPlain, groupHeaders := iv3FetchPlain(t, gs, group.ShortCode, "", false)
		personalPlain, personalHeaders := iv3FetchPlain(t, gs, member.ShortCode, "", true)
		statsAfter := subscriptionCache.stats()
		if groupPlain != groupPlainBefore || personalPlain != personalPlainBefore {
			t.Fatalf("subscription body changed when only usage changed:\nold=%q\nnew=%q", groupPlainBefore, groupPlain)
		}
		iv3AssertNoUsageDisplay(t, "usage-changed group", groupHeaders)
		iv3AssertNoUsageDisplay(t, "usage-changed personal", personalHeaders)
		t.Logf("usage-old-value-only: hits %d->%d renders %d->%d", statsBefore.Hits, statsAfter.Hits, statsBefore.Renders, statsAfter.Renders)
		if statsAfter.Hits <= statsBefore.Hits {
			t.Fatalf("usage-only change did not serve warm cache hits: hits %d -> %d", statsBefore.Hits, statsAfter.Hits)
		}
		if statsAfter.Renders != statsBefore.Renders {
			t.Fatalf("usage-only change forced unnecessary re-render: renders %d -> %d", statsBefore.Renders, statsAfter.Renders)
		}

		// View page online_at must come from client_usage.
		gin.SetMode(gin.TestMode)
		engine := gin.New()
		NewSubHandler(engine.Group("/sub"))
		viewOnline := func() string {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/sub/view/c/"+member.ShortCode, nil)
			engine.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatalf("client view status=%d body=%s", rec.Code, rec.Body.String())
			}
			return rec.Body.String()
		}
		wantOnlineOld := time.Unix(1700000300, 0).Format("2006-01-02 15:04")
		if html := viewOnline(); !strings.Contains(html, wantOnlineOld) {
			t.Fatalf("client view missing usage online_at %q", wantOnlineOld)
		}

		// Real frontend reset signal through ClientService.Save; then poison
		// legacy usage columns. Old columns must not override client_usage in
		// admin, projection or view.
		links := []map[string]string{{"type": "external", "remark": "v3ext", "uri": "socks://203.0.113.9:1080#v3ext"}}
		resetPayload := iv3ClientPayload(client.Id, "v3-user", "v3", []uint{inbound.Id}, links)
		resetPayload["up"] = 0
		resetPayload["down"] = 0
		resetPayload["totalUp"] = 100
		resetPayload["totalDown"] = 120
		resetData, _ := json.Marshal(resetPayload)
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if _, err := (&service.ClientService{}).Save(tx, "edit", resetData, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("reset edit: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		usage, err := database.LoadClientUsage(db, []uint{client.Id})
		if err != nil {
			t.Fatal(err)
		}
		if row := usage[client.Id]; row.TotalUp != 100 || row.BaseUp != 100 || row.TotalDown != 120 || row.BaseDown != 120 || row.Cycle != 1 {
			t.Fatalf("usage after reset = %+v", row)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Updates(map[string]any{
			"up": 555, "down": 666, "total_up": 777, "total_down": 888, "online_at": 999,
		}).Error; err != nil {
			t.Fatal(err)
		}
		admin = iv3AdminClient(t, db, client.Id)
		if admin.Up != 0 || admin.Down != 0 || admin.TotalUp != 100 || admin.TotalDown != 120 || admin.OnlineAt != 1700000300 {
			t.Fatalf("admin projection after reset/poison = %+v", admin)
		}
		groupClient, memberClient = iv3BatchUsage(t, db, group, member, client.Id)
		for label, c := range map[string]model.Client{"group": groupClient, "member": memberClient} {
			if c.Up != 0 || c.Down != 0 || c.TotalUp != 100 || c.TotalDown != 120 || c.OnlineAt != 1700000300 {
				t.Fatalf("%s projection after reset/poison = up=%d down=%d total=%d/%d online=%d",
					label, c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt)
			}
		}
		if html := viewOnline(); !strings.Contains(html, wantOnlineOld) {
			t.Fatalf("client view after reset/poison lost usage online_at %q", wantOnlineOld)
		}
		groupPlain, groupHeaders = iv3FetchPlain(t, gs, group.ShortCode, "", false)
		personalPlain, personalHeaders = iv3FetchPlain(t, gs, member.ShortCode, "", true)
		if groupPlain != groupPlainBefore || personalPlain != personalPlainBefore {
			t.Fatalf("legacy column poison changed subscription body: group=%q personal=%q", groupPlain, personalPlain)
		}
		iv3AssertNoUsageDisplay(t, "reset/poison group", groupHeaders)
		iv3AssertNoUsageDisplay(t, "reset/poison personal", personalHeaders)

		// Growth after reset via production DB usage increment.
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if err := database.ApplyClientUsageDelta(tx, client.Id, 7, 9, 1700000600); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		if row := usage[client.Id]; row.TotalUp != 107 || row.BaseUp != 100 || row.TotalDown != 129 || row.BaseDown != 120 || row.Cycle != 1 || row.OnlineAt != 1700000600 {
			t.Fatalf("usage after growth = %+v", row)
		}
		admin = iv3AdminClient(t, db, client.Id)
		if admin.Up != 7 || admin.Down != 9 || admin.TotalUp != 100 || admin.TotalDown != 120 || admin.OnlineAt != 1700000600 {
			t.Fatalf("admin projection after growth = %+v", admin)
		}
		groupClient, memberClient = iv3BatchUsage(t, db, group, member, client.Id)
		for label, c := range map[string]model.Client{"group": groupClient, "member": memberClient} {
			if c.Up != 7 || c.Down != 9 || c.TotalUp != 100 || c.TotalDown != 120 || c.OnlineAt != 1700000600 {
				t.Fatalf("%s projection after growth = up=%d down=%d total=%d/%d online=%d",
					label, c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt)
			}
		}
		wantOnlineNew := time.Unix(1700000600, 0).Format("2006-01-02 15:04")
		if html := viewOnline(); !strings.Contains(html, wantOnlineNew) {
			t.Fatalf("client view missing updated usage online_at %q", wantOnlineNew)
		}
		statsBefore = subscriptionCache.stats()
		groupPlain, groupHeaders = iv3FetchPlain(t, gs, group.ShortCode, "", false)
		personalPlain, personalHeaders = iv3FetchPlain(t, gs, member.ShortCode, "", true)
		statsAfter = subscriptionCache.stats()
		if groupPlain != groupPlainBefore || personalPlain != personalPlainBefore {
			t.Fatalf("growth changed subscription body: group=%q personal=%q", groupPlain, personalPlain)
		}
		iv3AssertNoUsageDisplay(t, "growth group", groupHeaders)
		iv3AssertNoUsageDisplay(t, "growth personal", personalHeaders)
		t.Logf("usage-growth-only: hits %d->%d renders %d->%d", statsBefore.Hits, statsAfter.Hits, statsBefore.Renders, statsAfter.Renders)
		if statsAfter.Hits <= statsBefore.Hits {
			t.Fatalf("usage growth did not serve warm cache hits: hits %d -> %d", statsBefore.Hits, statsAfter.Hits)
		}
		if statsAfter.Renders != statsBefore.Renders {
			t.Fatalf("usage growth forced unnecessary re-render: renders %d -> %d", statsBefore.Renders, statsAfter.Renders)
		}
		// Legacy columns remain untouched by usage accounting and must not be
		// consulted by any projection.
		raw := model.Client{}
		if err := db.First(&raw, client.Id).Error; err != nil {
			t.Fatal(err)
		}
		if raw.Up != 555 || raw.Down != 666 || raw.TotalUp != 777 || raw.TotalDown != 888 {
			t.Fatalf("usage growth wrote legacy columns: %+v", raw)
		}

		// A real render dependency change must still invalidate the warm cache
		// on the very first request and update the body.
		statsBefore = subscriptionCache.stats()
		if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("addrs",
			json.RawMessage(`[{"server":"v3b.example","server_port":443,"remark":"edge-v3b"}]`)).Error; err != nil {
			t.Fatal(err)
		}
		groupPlain, groupHeaders = iv3FetchPlain(t, gs, group.ShortCode, "", false)
		statsAfter = subscriptionCache.stats()
		if !strings.Contains(groupPlain, "v3b.example") || strings.Contains(groupPlain, "v3.example") {
			t.Fatalf("inbound dependency change not applied on first request: %q", groupPlain)
		}
		if statsAfter.Renders <= statsBefore.Renders {
			t.Fatalf("real dependency change did not re-render: renders %d -> %d", statsBefore.Renders, statsAfter.Renders)
		}
		iv3AssertNoUsageDisplay(t, "dependency-changed group", groupHeaders)

		// Revocation remains first-request effective even with a warm cache.
		if err := service.SetGroupSubscriptionRevoked(group.Id, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.GroupContent(group.ShortCode, "", ""); err == nil {
			t.Fatal("revoked group served from warm cache")
		}
		if _, headers := iv3FetchPlain(t, gs, member.ShortCode, "", true); len(headers) == 0 {
			t.Fatal("group revocation affected personal content")
		}
		if err := service.SetGroupSubscriptionRevoked(group.Id, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.GroupContent(group.ShortCode, "", ""); err != nil {
			t.Fatalf("restored group failed: %v", err)
		}
		_ = fmt.Sprint(raw.Id)
	})
}
