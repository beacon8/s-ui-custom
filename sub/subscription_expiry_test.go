package sub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

type fakeSubscriptionClock struct {
	unix atomic.Int64
}

func newFakeSubscriptionClock(t *testing.T, start int64) *fakeSubscriptionClock {
	t.Helper()
	clock := &fakeSubscriptionClock{}
	clock.unix.Store(start)
	subscriptionClock.mu.Lock()
	previous := subscriptionClock.fn
	subscriptionClock.fn = func() time.Time {
		return time.Unix(clock.unix.Load(), 0)
	}
	subscriptionClock.mu.Unlock()
	t.Cleanup(func() {
		subscriptionClock.mu.Lock()
		subscriptionClock.fn = previous
		subscriptionClock.mu.Unlock()
	})
	return clock
}

func (c *fakeSubscriptionClock) set(unix int64) {
	c.unix.Store(unix)
}

func (c *fakeSubscriptionClock) now() int64 {
	return c.unix.Load()
}

func expiryRequest(t *testing.T, engine *gin.Engine, method, path, ua string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	engine.ServeHTTP(rec, req)
	return rec
}

func assertNoSubscriptionSecrets(t *testing.T, label string, rec *httptest.ResponseRecorder, banned ...string) {
	t.Helper()
	for _, header := range []string{"Subscription-Userinfo", "Profile-Title"} {
		if value := rec.Header().Get(header); value != "" {
			t.Fatalf("%s leaked %s header: %q", label, header, value)
		}
	}
	body := rec.Body.String()
	for _, marker := range banned {
		if marker != "" && strings.Contains(body, marker) {
			t.Fatalf("%s body leaked %q: %q", label, marker, body)
		}
	}
}

func createExpiryClient(t *testing.T, name string, expiry int64, delayStart, autoReset bool, inbound *model.Inbound) *model.Client {
	t.Helper()
	db := database.GetDB()
	client := &model.Client{
		Name: name, Enable: true, Remark: name + "-remark", Expiry: expiry, DelayStart: delayStart, AutoReset: autoReset,
		Config:   json.RawMessage(`{"vless":{"uuid":"55555555-5555-4555-8555-555555555555","name":"c"}}`),
		Inbounds: json.RawMessage(`[999]`),
		Links:    json.RawMessage(fmt.Sprintf(`[{"type":"external","remark":"ext","uri":"socks://203.0.113.50:1080#%s"}]`, name)),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
		t.Fatal(err)
	}
	return client
}

type expiryGroup struct {
	group  *model.SubscriptionGroup
	code   string
	token  string
	items  []*model.SubscriptionMember
	codes  map[uint]string
	tokens map[uint]string
}

func createExpiryGroup(t *testing.T, subID string, clients ...*model.Client) *expiryGroup {
	t.Helper()
	db := database.GetDB()
	group := &model.SubscriptionGroup{SubID: subID, ShortCode: batchShortCode("grp-" + subID), Name: "Group " + subID}
	if err := db.Create(group).Error; err != nil {
		t.Fatal(err)
	}
	out := &expiryGroup{group: group, codes: map[uint]string{}, tokens: map[uint]string{}}
	groupToken, err := service.RotateGroupSubscriptionToken(group.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.First(group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	out.code, out.token = group.ShortCode, groupToken
	for i, client := range clients {
		member := &model.SubscriptionMember{
			GroupId: group.Id, ClientId: client.Id,
			SubID:     fmt.Sprintf("%s-m%04d", subID, i),
			ShortCode: batchShortCode(fmt.Sprintf("%s-m%04d", subID, i)),
		}
		if err := db.Create(member).Error; err != nil {
			t.Fatal(err)
		}
		token, err := service.RotateMemberSubscriptionToken(member.Id)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.First(member, member.Id).Error; err != nil {
			t.Fatal(err)
		}
		out.items = append(out.items, member)
		out.codes[client.Id] = member.ShortCode
		out.tokens[client.Id] = token
	}
	return out
}

func TestSubscriptionExpiryAvailabilityOnBothBackends(t *testing.T) {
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
		// Fixed midday epoch so short clock advances stay in the same day bucket.
		base := (int64(1_800_000_000)/86400)*86400 + 43200
		clock := newFakeSubscriptionClock(t, base)

		fixture := newBatchFixture(t, 4)
		active1, delayedExpired, expired1, active2 := fixture.clients[0], fixture.clients[1], fixture.clients[2], fixture.clients[3]
		if err := db.Model(&model.Client{}).Where("id = ?", active1.Id).Update("expiry", base+3600).Error; err != nil {
			t.Fatal(err)
		}
		// delayStart && autoReset keeps an independent positive expiry; with no
		// usage yet and enable=true it must still expire once expiry < now.
		if err := db.Model(&model.Client{}).Where("id = ?", delayedExpired.Id).Updates(map[string]any{
			"delay_start": true, "auto_reset": true, "expiry": base - 10,
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", expired1.Id).Update("expiry", base-10).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", active2.Id).Update("expiry", base+7200).Error; err != nil {
			t.Fatal(err)
		}
		active1.Expiry = base + 3600
		delayedExpired.Expiry, delayedExpired.DelayStart, delayedExpired.AutoReset = base-10, true, true
		expired1.Expiry = base - 10
		active2.Expiry = base + 7200
		var members []model.SubscriptionMember
		if err := db.Where("group_id = ?", fixture.group.Id).Order("id").Find(&members).Error; err != nil {
			t.Fatal(err)
		}
		if len(members) != 4 {
			t.Fatalf("members=%d", len(members))
		}
		memberByClient := map[uint]*model.SubscriptionMember{}
		memberToken := map[uint]string{}
		for i := range members {
			token, err := service.RotateMemberSubscriptionToken(members[i].Id)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.First(&members[i], members[i].Id).Error; err != nil {
				t.Fatal(err)
			}
			memberByClient[members[i].ClientId] = &members[i]
			memberToken[members[i].ClientId] = token
		}
		expiredMember := memberByClient[expired1.Id]
		delayedMember := memberByClient[delayedExpired.Id]

		// Standalone legacy /<name> clients for expired, delayed-start,
		// permanent, delay-start expiry=0 and exact boundary (expiry==now).
		legacyExpired := createExpiryClient(t, "legacy-expired", base-10, false, false, fixture.inbound)
		legacyDelayedExpired := createExpiryClient(t, "legacy-delayed-expired", base-10, true, true, fixture.inbound)
		legacyPermanent := createExpiryClient(t, "legacy-permanent", 0, false, false, fixture.inbound)
		legacyDelayZero := createExpiryClient(t, "legacy-delay-zero", 0, true, false, fixture.inbound)
		legacyDelayAutoZero := createExpiryClient(t, "legacy-delay-auto-zero", 0, true, true, fixture.inbound)
		legacyBoundary := createExpiryClient(t, "legacy-boundary", base, false, false, fixture.inbound)
		legacyDelayedBoundary := createExpiryClient(t, "legacy-delayed-boundary", base, true, true, fixture.inbound)
		usedRows, err := database.LoadClientUsage(db, []uint{delayedExpired.Id, legacyDelayedExpired.Id})
		if err != nil {
			t.Fatal(err)
		}
		if len(usedRows) != 0 {
			t.Fatalf("delayed expired fixtures unexpectedly have usage rows: %+v", usedRows)
		}

		// Group whose members are all expired.
		allExpiredA := createExpiryClient(t, "all-expired-a", base-10, false, false, fixture.inbound)
		allExpiredB := createExpiryClient(t, "all-expired-b", base-20, false, false, fixture.inbound)
		expiredGroup := createExpiryGroup(t, "grp-all-expired-"+fixture.group.SubID, allExpiredA, allExpiredB)

		gin.SetMode(gin.TestMode)
		engine := gin.New()
		NewSubHandler(engine.Group("/sub"))

		// Expired legacy names (normal and delayStart+autoReset with positive
		// expired expiry): GET/HEAD and every format fail closed with 400.
		for _, legacyClient := range []*model.Client{legacyExpired, legacyDelayedExpired} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				for _, path := range []string{
					"/sub/" + legacyClient.Name,
					"/sub/" + legacyClient.Name + "?format=json",
					"/sub/" + legacyClient.Name + "?format=clash",
					"/sub/" + legacyClient.Name + "?format=happ",
				} {
					rec := expiryRequest(t, engine, method, path, "sing-box/1.8")
					if rec.Code != 400 {
						t.Fatalf("expired legacy %s %s status=%d want 400 body=%q", method, path, rec.Code, rec.Body.String())
					}
					assertNoSubscriptionSecrets(t, "expired legacy "+path, rec, "vless://", legacyClient.Name, "203.0.113.50")
				}
			}
		}

		// Expired personal short code and old subid+token across GET/HEAD/formats/UA,
		// including a delayStart+autoReset client with a positive expired expiry
		// and no usage row.
		for _, tc := range []struct {
			client *model.Client
			member *model.SubscriptionMember
			token  string
		}{
			{expired1, expiredMember, memberToken[expired1.Id]},
			{delayedExpired, delayedMember, memberToken[delayedExpired.Id]},
		} {
			for _, format := range []string{"", "?format=json", "?format=clash", "?format=happ"} {
				for _, path := range []string{
					"/sub/c/" + tc.member.ShortCode + format,
					"/sub/c/" + tc.member.SubID + "?token=" + tc.token + strings.Replace(format, "?", "&", 1),
				} {
					for _, method := range []string{http.MethodGet, http.MethodHead} {
						rec := expiryRequest(t, engine, method, path, "ClashMetaForAndroid/2.10")
						if rec.Code != 404 {
							t.Fatalf("expired personal %s %s status=%d want 404 body=%q", method, path, rec.Code, rec.Body.String())
						}
						assertNoSubscriptionSecrets(t, "expired personal "+path, rec, "vless://", "ext1", tc.member.ShortCode, tc.token)
					}
				}
			}
			// Expired personal views reject and expose no credentials.
			viewRec := expiryRequest(t, engine, http.MethodGet, "/sub/view/c/"+tc.member.ShortCode, "")
			if viewRec.Code != 404 {
				t.Fatalf("expired client view status=%d want 404", viewRec.Code)
			}
			assertNoSubscriptionSecrets(t, "expired client view", viewRec, "vless://", "data:image/png;base64", "/sub/c/"+tc.member.ShortCode, tc.token)
		}

		// Mixed group keeps active1 then active2 in order, drops expired1, and never leaks it.
		mixedPlain := expiryRequest(t, engine, http.MethodGet, "/sub/g/"+fixture.groupCode, "")
		if mixedPlain.Code != 200 {
			t.Fatalf("mixed group plain status=%d body=%q", mixedPlain.Code, mixedPlain.Body.String())
		}
		decodedMixed := decodeSubBody(t, mixedPlain.Body.String())
		if strings.Contains(decodedMixed, expired1.Remark) || strings.Contains(decodedMixed, delayedExpired.Remark) || strings.Contains(decodedMixed, "stale-local") {
			t.Fatalf("mixed group served expired member: %q", decodedMixed)
		}
		pos1 := strings.Index(decodedMixed, active1.Remark)
		pos2 := strings.Index(decodedMixed, active2.Remark)
		if pos1 < 0 || pos2 < 0 || pos1 >= pos2 {
			t.Fatalf("mixed group member order wrong: %q", decodedMixed)
		}
		if userinfo := mixedPlain.Header().Get("Subscription-Userinfo"); userinfo != fmt.Sprintf("expire=%d", base+3600) {
			t.Fatalf("mixed group expiry header=%q want expire=%d", userinfo, base+3600)
		}
		// Short code and legacy token produce the same valid mixed content.
		legacyGroup := expiryRequest(t, engine, http.MethodGet, "/sub/g/"+fixture.group.SubID+"?token="+fixture.groupToken, "")
		if legacyGroup.Code != 200 || legacyGroup.Body.String() != mixedPlain.Body.String() {
			t.Fatalf("mixed group legacy token differs: status=%d", legacyGroup.Code)
		}
		headMixed := expiryRequest(t, engine, http.MethodHead, "/sub/g/"+fixture.groupCode, "")
		if headMixed.Code != 200 || headMixed.Header().Get("Subscription-Userinfo") != fmt.Sprintf("expire=%d", base+3600) {
			t.Fatalf("mixed group HEAD status=%d header=%q", headMixed.Code, headMixed.Header().Get("Subscription-Userinfo"))
		}
		for _, format := range []string{"json", "clash"} {
			rec := expiryRequest(t, engine, http.MethodGet, "/sub/g/"+fixture.groupCode+"?format="+format, "")
			if rec.Code != 200 {
				t.Fatalf("mixed group %s status=%d", format, rec.Code)
			}
			body := rec.Body.String()
			if strings.Contains(body, expired1.Remark) || strings.Contains(body, delayedExpired.Remark) || strings.Contains(body, "stale-local") {
				t.Fatalf("mixed group %s leaked expired member", format)
			}
			if !strings.Contains(body, active1.Remark) || !strings.Contains(body, active2.Remark) ||
				strings.Index(body, active1.Remark) >= strings.Index(body, active2.Remark) {
				t.Fatalf("mixed group %s order/content wrong", format)
			}
		}
		// Mixed group views only expose valid members; expired member detail is 404.
		mixedView := expiryRequest(t, engine, http.MethodGet, "/sub/view/g/"+fixture.groupCode, "")
		if mixedView.Code != 200 {
			t.Fatalf("mixed group view status=%d", mixedView.Code)
		}
		viewBody := mixedView.Body.String()
		for _, banned := range []string{expired1.Name, expiredMember.ShortCode, delayedExpired.Name, delayedMember.ShortCode} {
			if strings.Contains(viewBody, banned) {
				t.Fatalf("mixed group view leaked expired member %q: %s", banned, viewBody)
			}
		}
		if !strings.Contains(viewBody, active1.Name) || !strings.Contains(viewBody, active2.Name) ||
			strings.Index(viewBody, active1.Name) >= strings.Index(viewBody, active2.Name) {
			t.Fatal("mixed group view missing active members/order")
		}
		activeMember := memberByClient[active1.Id]
		detailActive := expiryRequest(t, engine, http.MethodGet, fmt.Sprintf("/sub/view/g/%s/member/%d", fixture.groupCode, activeMember.Id), "")
		if detailActive.Code != 200 || !strings.Contains(detailActive.Body.String(), "vless://") {
			t.Fatalf("active member detail failed: status=%d body=%q", detailActive.Code, detailActive.Body.String())
		}
		for _, tc := range []struct {
			client *model.Client
			member *model.SubscriptionMember
		}{
			{expired1, expiredMember},
			{delayedExpired, delayedMember},
		} {
			for _, path := range []string{
				fmt.Sprintf("/sub/view/g/%s/member/%d", fixture.groupCode, tc.member.Id),
				"/sub/g/" + tc.member.ShortCode,
			} {
				rec := expiryRequest(t, engine, http.MethodGet, path, "")
				if rec.Code != 404 {
					t.Fatalf("expired member %s status=%d want 404", path, rec.Code)
				}
				assertNoSubscriptionSecrets(t, "expired member "+path, rec, "vless://", "data:image/png;base64", tc.member.ShortCode)
			}
		}

		// All-expired group: GET/HEAD/old token/view/member detail all fail closed without old headers.
		for _, path := range []string{
			"/sub/g/" + expiredGroup.code,
			"/sub/g/" + expiredGroup.group.SubID + "?token=" + expiredGroup.token,
		} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := expiryRequest(t, engine, method, path, "")
				if rec.Code != 404 {
					t.Fatalf("all-expired group %s %s status=%d want 404 body=%q", method, path, rec.Code, rec.Body.String())
				}
				assertNoSubscriptionSecrets(t, "all-expired group "+path, rec, "vless://", expiredGroup.codes[allExpiredA.Id])
			}
		}
		expiredView := expiryRequest(t, engine, http.MethodGet, "/sub/view/g/"+expiredGroup.code, "")
		if expiredView.Code != 404 {
			t.Fatalf("all-expired group view status=%d want 404", expiredView.Code)
		}
		assertNoSubscriptionSecrets(t, "all-expired group view", expiredView, "vless://", "data:image/png;base64", expiredGroup.codes[allExpiredA.Id])
		expiredDetail := expiryRequest(t, engine, http.MethodGet, fmt.Sprintf("/sub/view/g/%s/member/%d", expiredGroup.code, expiredGroup.items[0].Id), "")
		if expiredDetail.Code != 404 {
			t.Fatalf("all-expired member detail status=%d want 404", expiredDetail.Code)
		}

		// 0 expiry (permanent and legitimate delayed-start with expiry=0) and
		// exact boundary expiry==now are NOT expired.
		for _, client := range []*model.Client{legacyPermanent, legacyDelayZero, legacyDelayAutoZero, legacyBoundary, legacyDelayedBoundary} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := expiryRequest(t, engine, method, "/sub/"+client.Name, "UnknownClient/1.0")
				if rec.Code != 200 {
					t.Fatalf("%s (expiry=%d delay=%v autoReset=%v) status=%d want 200 body=%q", client.Name, client.Expiry, client.DelayStart, client.AutoReset, rec.Code, rec.Body.String())
				}
				if method == http.MethodGet {
					decoded := decodeSubBody(t, rec.Body.String())
					if !strings.Contains(decoded, client.Remark) {
						t.Fatalf("%s body missing links: %q", client.Name, decoded)
					}
				}
			}
		}
		// Advance 1 second: exact-boundary expiry becomes expired (< now) for
		// both normal and delayStart+autoReset clients.
		clock.set(base + 1)
		for _, client := range []*model.Client{legacyBoundary, legacyDelayedBoundary} {
			rec := expiryRequest(t, engine, http.MethodGet, "/sub/"+client.Name, "UnknownClient/1.0")
			if rec.Code != 400 {
				t.Fatalf("boundary client %s after +1s status=%d want 400", client.Name, rec.Code)
			}
			assertNoSubscriptionSecrets(t, "boundary +1s "+client.Name, rec, "vless://", client.Remark)
		}
		// Zero-expiry clients (including delayed-start) remain available after time passes.
		for _, client := range []*model.Client{legacyPermanent, legacyDelayZero, legacyDelayAutoZero} {
			rec := expiryRequest(t, engine, http.MethodGet, "/sub/"+client.Name, "UnknownClient/1.0")
			if rec.Code != 200 {
				t.Fatalf("%s should remain available: status=%d", client.Name, rec.Code)
			}
		}
	})
}

func TestSubscriptionHotCacheCrossesExpiryAndRenewalOnBothBackends(t *testing.T) {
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
		base := (int64(1_800_000_000)/86400)*86400 + 43200
		clock := newFakeSubscriptionClock(t, base)

		fixture := newBatchFixture(t, 2)
		shortLived, longLived := fixture.clients[0], fixture.clients[1]
		if err := db.Model(&model.Client{}).Where("id = ?", shortLived.Id).Update("expiry", base+10).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", longLived.Id).Update("expiry", base+7200).Error; err != nil {
			t.Fatal(err)
		}
		shortLived.Expiry, longLived.Expiry = base+10, base+7200
		var shortMember, longMember model.SubscriptionMember
		if err := db.Where("group_id = ? AND client_id = ?", fixture.group.Id, shortLived.Id).First(&shortMember).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("group_id = ? AND client_id = ?", fixture.group.Id, longLived.Id).First(&longMember).Error; err != nil {
			t.Fatal(err)
		}
		shortToken, err := service.RotateMemberSubscriptionToken(shortMember.Id)
		if err != nil {
			t.Fatal(err)
		}
		longToken, err := service.RotateMemberSubscriptionToken(longMember.Id)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.First(&shortMember, shortMember.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&longMember, longMember.Id).Error; err != nil {
			t.Fatal(err)
		}
		legacy := createExpiryClient(t, "hot-legacy", base+10, false, false, fixture.inbound)
		shortGroupClient := createExpiryClient(t, "hot-solo-expired", base+10, false, false, fixture.inbound)
		shortGroup := createExpiryGroup(t, "grp-hot-solo-"+fixture.group.SubID, shortGroupClient)

		gin.SetMode(gin.TestMode)
		engine := gin.New()
		NewSubHandler(engine.Group("/sub"))

		// Warm every cache entry while both clients are valid.
		warmGroup := map[string]string{}
		for _, format := range []string{"", "?format=json", "?format=clash", "?format=happ"} {
			rec := expiryRequest(t, engine, http.MethodGet, "/sub/g/"+fixture.groupCode+format, "")
			if rec.Code != 200 {
				t.Fatalf("warm group %s status=%d", format, rec.Code)
			}
			warmGroup[format] = rec.Body.String()
			if format == "" && rec.Header().Get("Subscription-Userinfo") != fmt.Sprintf("expire=%d", base+10) {
				t.Fatalf("warm group header=%q", rec.Header().Get("Subscription-Userinfo"))
			}
		}
		for _, path := range []string{
			"/sub/c/" + shortMember.ShortCode,
			"/sub/c/" + shortMember.ShortCode + "?format=json",
			"/sub/c/" + shortMember.ShortCode + "?format=clash",
			"/sub/c/" + shortMember.SubID + "?token=" + shortToken,
			"/sub/c/" + longMember.ShortCode,
		} {
			if rec := expiryRequest(t, engine, http.MethodGet, path, ""); rec.Code != 200 {
				t.Fatalf("warm personal %s status=%d", path, rec.Code)
			}
		}
		for _, path := range []string{
			"/sub/" + legacy.Name,
			"/sub/" + legacy.Name + "?format=json",
			"/sub/" + legacy.Name + "?format=clash",
		} {
			if rec := expiryRequest(t, engine, http.MethodGet, path, ""); rec.Code != 200 {
				t.Fatalf("warm legacy %s status=%d", path, rec.Code)
			}
		}
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/view/g/"+fixture.groupCode, ""); rec.Code != 200 {
			t.Fatalf("warm group view status=%d", rec.Code)
		}
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/view/c/"+shortMember.ShortCode, ""); rec.Code != 200 {
			t.Fatalf("warm client view status=%d", rec.Code)
		}
		warmSoloGroup := expiryRequest(t, engine, http.MethodGet, "/sub/g/"+shortGroup.code, "")
		if warmSoloGroup.Code != 200 || !strings.Contains(decodeSubBody(t, warmSoloGroup.Body.String()), shortGroupClient.Remark) {
			t.Fatalf("warm solo group status=%d body=%q", warmSoloGroup.Code, warmSoloGroup.Body.String())
		}
		warmRenders := subscriptionCache.stats().Renders

		// Cross the expiry boundary with the clock only: DB row unchanged, same day bucket, no manual cache clear.
		clock.set(base + 11)
		if subscriptionNowUnix()/86400 != base/86400 {
			t.Fatalf("test advanced across day bucket: base=%d now=%d", base, subscriptionNowUnix())
		}

		// Expired authorization/availability checks must fail before any render/cache reuse.
		for _, check := range []struct {
			path string
			code int
		}{
			{"/sub/c/" + shortMember.ShortCode, 404},
			{"/sub/g/" + shortGroup.code, 404},
			{"/sub/" + legacy.Name, 400},
			{"/sub/view/c/" + shortMember.ShortCode, 404},
			{"/sub/view/g/" + shortGroup.code, 404},
		} {
			rec := expiryRequest(t, engine, http.MethodGet, check.path, "")
			if rec.Code != check.code {
				t.Fatalf("post-boundary failed path %s status=%d want %d", check.path, rec.Code, check.code)
			}
		}
		if got := subscriptionCache.stats().Renders; got != warmRenders {
			t.Fatalf("expired requests rendered/cached content: warm=%d after=%d", warmRenders, got)
		}
		// All-expired group HEAD/GET and view reject without old headers or links.
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := expiryRequest(t, engine, method, "/sub/g/"+shortGroup.code, "")
			if rec.Code != 404 {
				t.Fatalf("post-boundary all-expired group %s status=%d want 404", method, rec.Code)
			}
			assertNoSubscriptionSecrets(t, "post-boundary all-expired group", rec, "vless://", shortGroupClient.Remark, shortGroup.codes[shortGroupClient.Id])
			if method == http.MethodGet && rec.Body.String() == warmSoloGroup.Body.String() {
				t.Fatal("post-boundary all-expired group served warm cached body")
			}
		}

		for _, format := range []string{"", "?format=json", "?format=clash", "?format=happ"} {
			rec := expiryRequest(t, engine, http.MethodGet, "/sub/g/"+fixture.groupCode+format, "")
			if rec.Code != 200 {
				t.Fatalf("post-boundary mixed group %s status=%d", format, rec.Code)
			}
			if rec.Body.String() == warmGroup[format] {
				t.Fatalf("post-boundary group %s served warm cached expired content", format)
			}
			body := rec.Body.String()
			inspect := body
			if format == "" || format == "?format=happ" {
				inspect = decodeSubBody(t, body)
			}
			if strings.Contains(inspect, shortLived.Remark) {
				t.Fatalf("post-boundary group %s still contains expired member", format)
			}
			if !strings.Contains(inspect, longLived.Remark) {
				t.Fatalf("post-boundary group %s missing long-lived member", format)
			}
		}
		headGroup := expiryRequest(t, engine, http.MethodHead, "/sub/g/"+fixture.groupCode, "")
		if headGroup.Code != 200 || headGroup.Header().Get("Subscription-Userinfo") != fmt.Sprintf("expire=%d", base+7200) {
			t.Fatalf("post-boundary mixed HEAD status=%d header=%q", headGroup.Code, headGroup.Header().Get("Subscription-Userinfo"))
		}
		// Expired personal/short/token/legacy first request fails closed without old headers.
		for _, path := range []string{
			"/sub/c/" + shortMember.ShortCode,
			"/sub/c/" + shortMember.ShortCode + "?format=json",
			"/sub/c/" + shortMember.ShortCode + "?format=clash",
			"/sub/c/" + shortMember.SubID + "?token=" + shortToken,
			"/sub/view/c/" + shortMember.ShortCode,
		} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := expiryRequest(t, engine, method, path, "ClashMetaForAndroid/2.10")
				want := 404
				if strings.HasPrefix(path, "/sub/view/") && method == http.MethodHead {
					continue
				}
				if rec.Code != want {
					t.Fatalf("post-boundary %s %s status=%d want %d body=%q", method, path, rec.Code, want, rec.Body.String())
				}
				assertNoSubscriptionSecrets(t, "post-boundary "+path, rec, "vless://", shortMember.ShortCode, shortToken)
			}
		}
		for _, path := range []string{
			"/sub/" + legacy.Name,
			"/sub/" + legacy.Name + "?format=json",
			"/sub/" + legacy.Name + "?format=clash",
		} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := expiryRequest(t, engine, method, path, "UnknownClient/1.0")
				if rec.Code != 400 {
					t.Fatalf("post-boundary legacy %s %s status=%d want 400", method, path, rec.Code)
				}
				assertNoSubscriptionSecrets(t, "post-boundary legacy "+path, rec, "vless://", legacy.Name)
			}
		}
		// Long-lived personal remains valid under the same warm cache.
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/c/"+longMember.ShortCode, ""); rec.Code != 200 {
			t.Fatalf("post-boundary long-lived personal status=%d", rec.Code)
		}
		postGroupView := expiryRequest(t, engine, http.MethodGet, "/sub/view/g/"+fixture.groupCode, "")
		if postGroupView.Code != 200 || strings.Contains(postGroupView.Body.String(), shortMember.ShortCode) || !strings.Contains(postGroupView.Body.String(), longLived.Name) {
			t.Fatalf("post-boundary group view status=%d", postGroupView.Code)
		}
		if rec := expiryRequest(t, engine, http.MethodGet, fmt.Sprintf("/sub/view/g/%s/member/%d", fixture.groupCode, shortMember.Id), ""); rec.Code != 404 {
			t.Fatalf("post-boundary expired member detail status=%d", rec.Code)
		}
		if rec := expiryRequest(t, engine, http.MethodGet, fmt.Sprintf("/sub/view/g/%s/member/%d", fixture.groupCode, longMember.Id), ""); rec.Code != 200 {
			t.Fatalf("post-boundary active member detail status=%d", rec.Code)
		}
		// Only the valid mixed-group keys should have rendered after the clock move;
		// the still-valid long-lived personal key stays a warm hit.
		rendersBeforeLongPersonal := subscriptionCache.stats().Renders
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/c/"+longMember.ShortCode, ""); rec.Code != 200 {
			t.Fatalf("post-boundary long personal cache-hit request status=%d", rec.Code)
		}
		if got := subscriptionCache.stats().Renders; got != rendersBeforeLongPersonal {
			t.Fatalf("still-valid long-lived personal key was unnecessarily re-rendered: before=%d after=%d", rendersBeforeLongPersonal, got)
		}

		// Renewal (DB expiry change) must restore the first request without manual cache clear.
		if err := db.Model(&model.Client{}).Where("id = ?", shortLived.Id).Update("expiry", base+3600).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", legacy.Id).Update("expiry", base+3600).Error; err != nil {
			t.Fatal(err)
		}
		renewedGroup := expiryRequest(t, engine, http.MethodGet, "/sub/g/"+fixture.groupCode, "")
		if renewedGroup.Code != 200 || renewedGroup.Header().Get("Subscription-Userinfo") != fmt.Sprintf("expire=%d", base+3600) {
			t.Fatalf("renewed group status=%d header=%q", renewedGroup.Code, renewedGroup.Header().Get("Subscription-Userinfo"))
		}
		renewedBody := decodeSubBody(t, renewedGroup.Body.String())
		if !strings.Contains(renewedBody, shortLived.Remark) || !strings.Contains(renewedBody, longLived.Remark) ||
			strings.Index(renewedBody, shortLived.Remark) >= strings.Index(renewedBody, longLived.Remark) {
			t.Fatalf("renewed group body wrong: %q", renewedBody)
		}
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/c/"+shortMember.ShortCode, ""); rec.Code != 200 {
			t.Fatalf("renewed personal status=%d", rec.Code)
		}
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/c/"+shortMember.SubID+"?token="+shortToken, ""); rec.Code != 200 {
			t.Fatalf("renewed legacy personal token status=%d", rec.Code)
		}
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/view/c/"+shortMember.ShortCode, ""); rec.Code != 200 {
			t.Fatalf("renewed client view status=%d", rec.Code)
		}
		if rec := expiryRequest(t, engine, http.MethodGet, "/sub/"+legacy.Name, "UnknownClient/1.0"); rec.Code != 200 {
			t.Fatalf("renewed legacy name status=%d", rec.Code)
		}
		longTokenRec := expiryRequest(t, engine, http.MethodGet, "/sub/c/"+longMember.SubID+"?token="+longToken, "")
		if longTokenRec.Code != 200 {
			t.Fatalf("long-lived legacy token status=%d", longTokenRec.Code)
		}
	})
}
