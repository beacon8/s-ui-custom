package sub

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

var batchFixtureSeq uint64

func batchShortCode(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

type batchFixture struct {
	group          *model.SubscriptionGroup
	groupToken     string
	groupCode      string
	member         *model.SubscriptionMember
	memberToken    string
	memberCode     string
	clients        []*model.Client
	inbound        *model.Inbound
	linksPerClient int
}

func newBatchFixture(t *testing.T, size int) *batchFixture {
	t.Helper()
	db := database.GetDB()
	seq := atomic.AddUint64(&batchFixtureSeq, 1)
	unique := fmt.Sprintf("u%04d", seq)
	inbound := &model.Inbound{
		Type: "vless", Tag: "in-" + unique, Enable: true,
		Addrs:   json.RawMessage(`[]`),
		OutJson: json.RawMessage(`{"type":"vless","tag":"vless","server":"sub.example","server_port":443}`),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":2080}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	group := &model.SubscriptionGroup{
		SubID: "grp-" + unique, ShortCode: batchShortCode("grp-" + unique),
		Name: "Group " + unique,
	}
	if err := db.Create(group).Error; err != nil {
		t.Fatal(err)
	}
	clients := make([]*model.Client, 0, size)
	for i := 0; i < size; i++ {
		name := fmt.Sprintf("%s-c%04d", unique, i)
		links := fmt.Sprintf(`[{"type":"local","remark":"%s","uri":"vless://stale-local"}]`, inbound.Tag)
		clients = append(clients, &model.Client{
			Name: name, Enable: true,
			Remark:   fmt.Sprintf("%s-r%04d", unique, i),
			Expiry:   1_900_000_000 + int64(i),
			Config:   json.RawMessage(fmt.Sprintf(`{"vless":{"uuid":"11111111-1111-4111-8111-%012d","name":"c"}}`, i+1)),
			Inbounds: json.RawMessage(`[11,12]`),
			Links:    json.RawMessage(links),
		})
	}
	if err := db.CreateInBatches(clients, 100).Error; err != nil {
		t.Fatal(err)
	}
	relations := make([]model.ClientInbound, 0, size)
	for _, client := range clients {
		relations = append(relations, model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0})
	}
	if err := db.CreateInBatches(relations, 100).Error; err != nil {
		t.Fatal(err)
	}
	members := make([]*model.SubscriptionMember, 0, size)
	for i, client := range clients {
		members = append(members, &model.SubscriptionMember{
			GroupId: group.Id, ClientId: client.Id,
			SubID:     fmt.Sprintf("%s-m%04d", unique, i),
			ShortCode: batchShortCode(fmt.Sprintf("%s-m%04d", unique, i)),
		})
	}
	if err := db.CreateInBatches(members, 100).Error; err != nil {
		t.Fatal(err)
	}
	groupToken, err := service.RotateGroupSubscriptionToken(group.Id)
	if err != nil {
		t.Fatal(err)
	}
	memberToken, err := service.RotateMemberSubscriptionToken(members[0].Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.First(group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(members[0], members[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	return &batchFixture{
		group: group, groupToken: groupToken, groupCode: group.ShortCode,
		member: members[0], memberToken: memberToken, memberCode: members[0].ShortCode,
		clients: clients, inbound: inbound, linksPerClient: 1,
	}
}

func decodeSubBody(t *testing.T, body string) string {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		t.Fatalf("subscription body is not base64: %v", err)
	}
	return string(decoded)
}

type sqlCounter struct {
	count atomic.Int64
	query string
	row   string
}

func startSQLCount(db *gorm.DB) *sqlCounter {
	c := &sqlCounter{query: fmt.Sprintf("count_query_%d", atomic.AddUint64(&batchFixtureSeq, 1))}
	c.row = c.query + "_row"
	_ = db.Callback().Query().Before("gorm:query").Register(c.query, func(tx *gorm.DB) {
		c.count.Add(1)
	})
	_ = db.Callback().Row().Before("gorm:row").Register(c.row, func(tx *gorm.DB) {
		c.count.Add(1)
	})
	return c
}

func (c *sqlCounter) stop(db *gorm.DB) int64 {
	_ = db.Callback().Query().Remove(c.query)
	_ = db.Callback().Row().Remove(c.row)
	return c.count.Load()
}

func measureLatency(samples int, fn func() error) ([]time.Duration, error) {
	durations := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		start := time.Now()
		if err := fn(); err != nil {
			return durations, err
		}
		durations = append(durations, time.Since(start))
	}
	return durations, nil
}

func percentileDuration(durations []time.Duration, p float64) time.Duration {
	if len(durations) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), durations...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func TestSubscriptionBatchMatrixOnBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}()

		groupSQLBySize := map[int]int64{}
		for _, size := range []int{10, 100, 1000} {
			clearSubscriptionCacheForTest()
			fixture := newBatchFixture(t, size)
			svc := &GroupSubService{}
			before := subscriptionCache.stats()

			counter := startSQLCount(db)
			start := time.Now()
			body, headers, err := svc.GroupContent(fixture.groupCode, "", "")
			coldPlain := time.Since(start)
			sqlColdPlain := counter.stop(db)
			if err != nil {
				t.Fatalf("size %d group plain: %v", size, err)
			}
			decoded := decodeSubBody(t, *body)
			lines := strings.Split(strings.TrimSpace(decoded), "\n")
			if len(lines) != size*fixture.linksPerClient {
				t.Fatalf("size %d lines=%d want %d", size, len(lines), size*fixture.linksPerClient)
			}
			for i, line := range lines {
				if !strings.Contains(line, fixture.clients[i].Remark) {
					t.Fatalf("size %d line %d order/content changed: %q", size, i, line)
				}
			}
			if len(headers) < 3 || headers[2] != fixture.group.Name {
				t.Fatalf("size %d headers=%v", size, headers)
			}
			groupSQLBySize[size] = sqlColdPlain

			hotDurations, err := measureLatency(20, func() error {
				_, _, err := svc.GroupContent(fixture.groupCode, "", "")
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			// JSON and Clash are the heavier renderings.
			jsonCounter := startSQLCount(db)
			jsonBody, _, err := svc.GroupContent(fixture.groupCode, "", "json")
			sqlJSON := jsonCounter.stop(db)
			if err != nil {
				t.Fatalf("size %d group json: %v", size, err)
			}
			if !strings.Contains(*jsonBody, `"outbounds"`) {
				t.Fatalf("size %d group json missing outbounds", size)
			}
			clashBody, _, err := svc.GroupContent(fixture.groupCode, "", "clash")
			if err != nil {
				t.Fatalf("size %d group clash: %v", size, err)
			}
			if !strings.Contains(*clashBody, "proxies:") {
				t.Fatalf("size %d group clash missing proxies", size)
			}
			personalCounter := startSQLCount(db)
			_, _, err = svc.PersonalContent(fixture.memberCode, "", "")
			sqlPersonal := personalCounter.stop(db)
			if err != nil {
				t.Fatalf("size %d personal: %v", size, err)
			}
			personalDurations, err := measureLatency(30, func() error {
				pbody, _, err := svc.PersonalContent(fixture.memberCode, "", "")
				if err != nil {
					return err
				}
				if strings.Contains(*pbody, fixture.clients[1].Name) {
					return fmt.Errorf("personal response leaked another member")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			after := subscriptionCache.stats()
			missed := after.Misses - before.Misses
			rendered := after.Renders - before.Renders
			hotP95 := percentileDuration(hotDurations, 0.95)
			personalP95 := percentileDuration(personalDurations, 0.95)
			t.Logf("size=%d cold_plain_ms=%.2f sql_plain=%d sql_json=%d sql_personal=%d lines=%d plain_bytes=%d json_bytes=%d clash_bytes=%d hot_p95_ms=%.2f personal_p95_ms=%.2f cache_hits_delta=%d renders_delta=%d",
				size, float64(coldPlain.Microseconds())/1000, sqlColdPlain, sqlJSON, sqlPersonal, size*fixture.linksPerClient,
				len(decoded), len(*jsonBody), len(*clashBody),
				float64(hotP95.Microseconds())/1000, float64(personalP95.Microseconds())/1000,
				after.Hits-before.Hits, rendered)
			if sqlColdPlain > 20 || sqlJSON > 20 || sqlPersonal > 15 {
				t.Fatalf("size %d SQL not bounded: plain=%d json=%d personal=%d", size, sqlColdPlain, sqlJSON, sqlPersonal)
			}
			if personalP95 > 200*time.Millisecond {
				t.Fatalf("size %d personal hot P95=%v exceeds 200ms", size, personalP95)
			}
			if missed == 0 || after.Hits == before.Hits {
				t.Fatalf("size %d cache did not record miss/hit: %+v", size, after)
			}
		}
		// Exactly three ID-batched reads are chunked at 400 ids:
		// clients, client_inbounds and client_usage. 10/100 use one chunk each,
		// 1000 uses ceil(1000/400)=3 chunks, so the allowed delta is 3*(3-1)=6.
		chunks := func(n int64) int64 { return (n + 399) / 400 }
		allowedDelta := int64(3) * (chunks(1000) - chunks(10))
		if delta := groupSQLBySize[1000] - groupSQLBySize[10]; delta > allowedDelta {
			t.Fatalf("group SQL delta=%d exceeds 3 chunked ID reads delta=%d: 10=%d 1000=%d", delta, allowedDelta, groupSQLBySize[10], groupSQLBySize[1000])
		}
		if groupSQLBySize[100] != groupSQLBySize[10] {
			t.Fatalf("100/10 member groups should use the same one-chunk reads: 10=%d 100=%d", groupSQLBySize[10], groupSQLBySize[100])
		}
		clearSubscriptionCacheForTest()
	})
}

type mockExternalServer struct {
	server *httptest.Server
	mu     sync.Mutex
	body   string
	reqs   atomic.Int64
}

func newMockExternalServer(t *testing.T, body string) *mockExternalServer {
	t.Helper()
	m := &mockExternalServer{body: body}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.reqs.Add(1)
		m.mu.Lock()
		current := m.body
		m.mu.Unlock()
		_, _ = w.Write([]byte(current))
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockExternalServer) setBody(body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.body = body
}

func updateClientLinks(t *testing.T, clientID uint, links string) {
	t.Helper()
	if err := database.GetDB().Model(&model.Client{}).Where("id = ?", clientID).
		Update("links", json.RawMessage(links)).Error; err != nil {
		t.Fatal(err)
	}
}

func TestSubscriptionExternalLinkMemoAndTTL(t *testing.T) {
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
		subscriptionCache.configure(16<<20, 4<<20, 50*time.Millisecond)

		provider := newMockExternalServer(t, "socks://user:pass@192.0.2.50:1080#ProviderA")
		fixture := newBatchFixture(t, 10)
		for _, client := range fixture.clients {
			updateClientLinks(t, client.Id, fmt.Sprintf(`[
			{"type":"local","remark":"%s","uri":"socks://user:pass@192.0.2.10:1080#local"},
			{"type":"sub","uri":"%s"}
		]`, fixture.inbound.Tag, provider.server.URL))
		}
		svc := &GroupSubService{}
		body, _, err := svc.GroupContent(fixture.groupCode, "", "")
		if err != nil {
			t.Fatal(err)
		}
		decoded := decodeSubBody(t, *body)
		if strings.Count(decoded, "ProviderA") != 10 {
			t.Fatalf("external provider body not rendered per member: %q", decoded)
		}
		if got := provider.reqs.Load(); got != 1 {
			t.Fatalf("shared external URL fetched %d times in one group render, want 1", got)
		}
		// Second request is a cache hit: no additional fetch.
		if _, _, err := svc.GroupContent(fixture.groupCode, "", ""); err != nil {
			t.Fatal(err)
		}
		if got := provider.reqs.Load(); got != 1 {
			t.Fatalf("warm cache refetched external URL: %d", got)
		}
		// Cached content remains until TTL expires, then the new upstream body is used.
		provider.setBody("socks://user:pass@192.0.2.51:1080#ProviderB")
		if _, _, err := svc.GroupContent(fixture.groupCode, "", ""); err != nil {
			t.Fatal(err)
		}
		if got := provider.reqs.Load(); got != 1 {
			t.Fatalf("request within TTL refetched external URL: %d", got)
		}
		time.Sleep(80 * time.Millisecond)
		body, _, err = svc.GroupContent(fixture.groupCode, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if got := provider.reqs.Load(); got != 2 {
			t.Fatalf("expired cache did not refetch external URL once: %d", got)
		}
		if !strings.Contains(decodeSubBody(t, *body), "ProviderB") {
			t.Fatal("expired cache served stale external content")
		}

		// JSON rendering also coalesces shared external provider fetches per render.
		before := provider.reqs.Load()
		if _, _, err := svc.GroupContent(fixture.groupCode, "", "json"); err != nil {
			t.Fatal(err)
		}
		if got := provider.reqs.Load() - before; got != 1 {
			t.Fatalf("JSON group render fetched shared external URL %d times, want 1", got)
		}
	})
}

func TestSubscriptionInvalidationAndAuthorizationIsolation(t *testing.T) {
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
		other := newBatchFixture(t, 1)
		svc := &GroupSubService{}

		warmGroup := func() string {
			body, _, err := svc.GroupContent(fixture.groupCode, "", "")
			if err != nil {
				t.Fatal(err)
			}
			return decodeSubBody(t, *body)
		}
		warmPersonal := func() string {
			body, _, err := svc.PersonalContent(fixture.memberCode, "", "")
			if err != nil {
				t.Fatal(err)
			}
			return decodeSubBody(t, *body)
		}
		if got := warmGroup(); !strings.Contains(got, fixture.clients[0].Remark) || !strings.Contains(got, fixture.clients[1].Remark) {
			t.Fatalf("group body missing members: %q", got)
		}
		if got := warmPersonal(); !strings.Contains(got, fixture.clients[0].Remark) || strings.Contains(got, fixture.clients[1].Remark) {
			t.Fatalf("personal body scope wrong: %q", got)
		}
		// Cross-group/cross-personal access must fail even with warm cache entries.
		if _, _, err := svc.GroupContent(other.groupCode, "", ""); err != nil {
			t.Fatal(err)
		}
		otherBody, _, err := svc.GroupContent(other.groupCode, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(decodeSubBody(t, *otherBody), fixture.clients[0].Remark) {
			t.Fatal("other group response leaked first group")
		}
		for _, tc := range []struct {
			code, token string
		}{
			{fixture.groupCode, "wrong-token"},
			{fixture.group.SubID, "wrong-token"},
			{other.groupCode, fixture.memberToken},
			{"missing-code", ""},
		} {
			if _, _, err := svc.GroupContent(tc.code, tc.token, ""); err == nil {
				t.Fatalf("group access %q/%q must fail", tc.code, tc.token)
			}
		}
		if _, _, err := svc.PersonalContent(fixture.member.SubID, fixture.groupToken, ""); err == nil {
			t.Fatal("group token must not unlock personal route")
		}

		// Inbound config edit is visible on the very next request (warm cache has old key).
		if err := db.Model(&model.Inbound{}).Where("id = ?", fixture.inbound.Id).
			Update("addrs", json.RawMessage(`[{"server":"edited.example","server_port":443,"remark":"edited"}]`)).Error; err != nil {
			t.Fatal(err)
		}
		if got := warmGroup(); !strings.Contains(got, "edited.example") {
			t.Fatalf("inbound edit not immediately visible: %q", got)
		}

		// Usage-only counter changes must not evict a body whose headers/body
		// never expose traffic (views are not cached and read fresh usage).
		if err := db.Model(&model.Client{}).Where("id = ?", fixture.clients[0].Id).
			Updates(map[string]any{"up": 1234, "down": 5678}).Error; err != nil {
			t.Fatal(err)
		}
		beforeRenders := subscriptionCache.stats().Renders
		beforeHits := subscriptionCache.stats().Hits
		_ = warmGroup()
		afterStats := subscriptionCache.stats()
		if afterStats.Renders != beforeRenders || afterStats.Hits <= beforeHits {
			t.Fatalf("usage-only update unnecessarily invalidated body cache: before renders=%d hits=%d after=%+v", beforeRenders, beforeHits, afterStats)
		}

		// Disabling an inbound drops its link immediately, enabling restores it.
		if err := db.Model(&model.Inbound{}).Where("id = ?", fixture.inbound.Id).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		if got := warmGroup(); strings.Contains(got, "edited.example") {
			t.Fatalf("disabled inbound link still served: %q", got)
		}
		if err := db.Model(&model.Inbound{}).Where("id = ?", fixture.inbound.Id).Update("enable", true).Error; err != nil {
			t.Fatal(err)
		}
		if got := warmGroup(); !strings.Contains(got, "edited.example") {
			t.Fatalf("re-enabled inbound link not restored: %q", got)
		}

		// Relay plan edit is visible immediately with no version hook.
		plan := &model.RelayPlan{Name: "plan-" + strconv.FormatUint(atomic.AddUint64(&batchFixtureSeq, 1), 10),
			Entries: json.RawMessage(`[{"name":"lineA","server":"198.51.100.10","server_port":443}]`)}
		if err := db.Create(plan).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.SubscriptionRelayBinding{GroupId: fixture.group.Id, InboundId: fixture.inbound.Id, PlanId: plan.Id}).Error; err != nil {
			t.Fatal(err)
		}
		if got := warmGroup(); !strings.Contains(got, "198.51.100.10") {
			t.Fatalf("new relay binding not applied: %q", got)
		}
		if err := db.Model(&model.RelayPlan{}).Where("id = ?", plan.Id).
			Update("entries", json.RawMessage(`[{"name":"lineA","server":"198.51.100.11","server_port":443}]`)).Error; err != nil {
			t.Fatal(err)
		}
		if got := warmGroup(); strings.Contains(got, "198.51.100.10") || !strings.Contains(got, "198.51.100.11") {
			t.Fatalf("relay plan edit not immediately visible: %q", got)
		}

		// Rotation invalidates old short codes and tokens before cache lookup.
		oldGroupCode := fixture.groupCode
		oldMemberCode := fixture.memberCode
		oldMemberToken := fixture.memberToken
		if _, err := service.RotateGroupSubscriptionToken(fixture.group.Id); err != nil {
			t.Fatal(err)
		}
		if _, err := service.RotateMemberSubscriptionToken(fixture.member.Id); err != nil {
			t.Fatal(err)
		}
		if err := db.First(fixture.group, fixture.group.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(fixture.member, fixture.member.Id).Error; err != nil {
			t.Fatal(err)
		}
		fixture.groupCode = fixture.group.ShortCode
		fixture.memberCode = fixture.member.ShortCode
		if _, _, err := svc.GroupContent(oldGroupCode, "", ""); err == nil {
			t.Fatal("old group short code still accepted after rotation")
		}
		if _, _, err := svc.PersonalContent(oldMemberCode, "", ""); err == nil {
			t.Fatal("old member short code still accepted after rotation")
		}
		if _, _, err := svc.PersonalContent(fixture.member.SubID, oldMemberToken, ""); err == nil {
			t.Fatal("old member token still accepted after rotation")
		}
		if _, _, err := svc.GroupContent(fixture.groupCode, "", ""); err != nil {
			t.Fatalf("rotated group code failed: %v", err)
		}
		if _, _, err := svc.PersonalContent(fixture.memberCode, "", ""); err != nil {
			t.Fatalf("rotated member code failed: %v", err)
		}

		// Member revocation disables personal access only; restoring re-enables it.
		if err := service.SetMemberSubscriptionRevoked(fixture.member.Id, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.PersonalContent(fixture.memberCode, "", ""); err == nil {
			t.Fatal("revoked member personal link still served")
		}
		if err := service.SetMemberSubscriptionRevoked(fixture.member.Id, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.PersonalContent(fixture.memberCode, "", ""); err != nil {
			t.Fatalf("restored member personal link failed: %v", err)
		}

		// Group revocation fails closed; restoring works; personal stays independent.
		if err := service.SetGroupSubscriptionRevoked(fixture.group.Id, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.GroupContent(fixture.groupCode, "", ""); err == nil {
			t.Fatal("revoked group still served")
		}
		if _, _, err := svc.PersonalContent(fixture.memberCode, "", ""); err != nil {
			t.Fatalf("revoked group must not revoke personal link: %v", err)
		}
		if err := service.SetGroupSubscriptionRevoked(fixture.group.Id, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.GroupContent(fixture.groupCode, "", ""); err != nil {
			t.Fatalf("restored group failed: %v", err)
		}

		// Disabling a client drops it from group and personal immediately.
		if err := db.Model(&model.Client{}).Where("id = ?", fixture.clients[1].Id).Update("enable", false).Error; err != nil {
			t.Fatal(err)
		}
		groupAfterDisable := warmGroup()
		if len(strings.Split(strings.TrimSpace(groupAfterDisable), "\n")) != 1 {
			t.Fatalf("disabled client still in group body: %q", groupAfterDisable)
		}
		otherMember, err := service.LoadSubscriptionMemberByClientID(db, fixture.clients[1].Id)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.PersonalContent(otherMember.ShortCode, "", ""); err == nil {
			t.Fatal("disabled client personal link still served")
		}
		if err := db.Model(&model.Client{}).Where("id = ?", fixture.clients[1].Id).Update("enable", true).Error; err != nil {
			t.Fatal(err)
		}
		if got := warmGroup(); len(strings.Split(strings.TrimSpace(got), "\n")) != 2 {
			t.Fatalf("re-enabled client missing from group: %q", got)
		}
		if _, _, err := svc.PersonalContent(fixture.memberCode, "", ""); err != nil {
			t.Fatalf("personal link after restore failed: %v", err)
		}

		// Deleting a member row revokes the personal path and removes it from group output.
		if err := service.RemoveSubscriptionMember(fixture.member.Id); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.PersonalContent(fixture.memberCode, "", ""); err == nil {
			t.Fatal("removed member personal link still served")
		}
		if got := warmGroup(); len(strings.Split(strings.TrimSpace(got), "\n")) != 1 {
			t.Fatalf("removed member still rendered in group: %q", got)
		}
	})
}

func TestSubscriptionCacheBoundsAndClientVariants(t *testing.T) {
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
		subscriptionCache.configure(1800, 1500, time.Minute)

		fixtures := make([]*batchFixture, 0, 6)
		for i := 0; i < 6; i++ {
			fixtures = append(fixtures, newBatchFixture(t, 10))
		}
		svc := &GroupSubService{}
		for _, fixture := range fixtures {
			if _, _, err := svc.GroupContent(fixture.groupCode, "", ""); err != nil {
				t.Fatal(err)
			}
		}
		stats := subscriptionCache.stats()
		t.Logf("bounded cache entries=%d bytes=%d evictions=%d skipped=%d", stats.Entries, stats.Bytes, stats.Evictions, stats.Skipped)
		if stats.Bytes > 1800 {
			t.Fatalf("cache bytes=%d exceeds 1800", stats.Bytes)
		}
		if stats.Entries == 0 || stats.Entries > 3 || stats.Evictions == 0 {
			t.Fatalf("cache did not evict under byte cap: %+v", stats)
		}
		// An entry larger than maxEntryBytes is skipped while the response still succeeds.
		subscriptionCache.configure(1800, 100, time.Minute)
		body, _, err := svc.GroupContent(fixtures[0].groupCode, "", "")
		if err != nil || body == nil || len(*body) <= 100 {
			t.Fatalf("oversized response failed: err=%v len=%d", err, len(*body))
		}
		stats = subscriptionCache.stats()
		if stats.Skipped == 0 || stats.Bytes != 0 {
			t.Fatalf("oversized entry was cached: %+v", stats)
		}
		clearSubscriptionCacheForTest()

		// Client variants through the HTTP handler: UA mapping, explicit override,
		// Vary, no-store, legacy token routes and legacy /<name> route.
		engine, err := NewServer().initRouter()
		if err != nil {
			t.Fatal(err)
		}
		router := httptest.NewServer(engine)
		defer router.Close()
		fixture := fixtures[0]
		groupPath := "/sub/g/" + fixture.groupCode
		personalPath := "/sub/c/" + fixture.memberCode

		legacyName := "legacy-" + strconv.FormatUint(atomic.AddUint64(&batchFixtureSeq, 1), 10)
		legacyClient := model.Client{
			Name: legacyName, Enable: true,
			Config:   json.RawMessage(`{"vless":{"uuid":"11111111-1111-4111-8111-111111111111","name":"c"}}`),
			Inbounds: json.RawMessage(`[12]`),
			Links:    json.RawMessage(fmt.Sprintf(`[{"type":"local","remark":"%s","uri":"vless://stale-local"}]`, fixture.inbound.Tag)),
		}
		if err := db.Create(&legacyClient).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: legacyClient.Id, InboundId: fixture.inbound.Id, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name, path, ua string
			wantStatus     int
			wantSubstr     string
			wantVary       bool
		}{
			{"legacy-singbox", "/sub/" + legacyName, "sing-box/1.8.0", 200, `"outbounds"`, true},
			{"legacy-clash", "/sub/" + legacyName, "ClashMetaForAndroid/2.10", 200, "proxies:", true},
			{"legacy-happ", "/sub/" + legacyName, "Happ/3.0", 200, "", true},
			{"legacy-plain", "/sub/" + legacyName, "UnknownClient/1.0", 200, "", true},
			{"legacy-explicit", "/sub/" + legacyName + "?format=json", "ClashMetaForAndroid/2.10", 200, `"outbounds"`, false},
			{"group-singbox", groupPath, "sing-box/1.8.0", 200, `"outbounds"`, true},
			{"group-clash", groupPath, "ClashX/1.7", 200, "proxies:", true},
			{"group-happ", groupPath, "Happ/3.0", 200, "", true},
			{"personal-clash", personalPath, "ClashX/1.7", 200, "proxies:", true},
			{"personal-json", personalPath + "?format=json", "ClashX/1.7", 200, `"outbounds"`, false},
			{"old-group-token", "/sub/g/" + fixture.group.SubID + "?token=" + fixture.groupToken, "Unknown", 200, "", true},
			{"old-personal-token", "/sub/c/" + fixture.member.SubID + "?token=" + fixture.memberToken, "Unknown", 200, "", true},
			{"wrong-group-token", "/sub/g/" + fixture.group.SubID + "?token=wrong", "Unknown", 404, "", false},
			{"blocked-legacy-name", "/sub/" + fixture.clients[0].Name, "Unknown", 400, "", false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req, err := http.NewRequest(http.MethodGet, router.URL+tc.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("User-Agent", tc.ua)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				raw := new(strings.Builder)
				buf := make([]byte, 4096)
				for {
					n, readErr := resp.Body.Read(buf)
					if n > 0 {
						raw.Write(buf[:n])
					}
					if readErr != nil {
						break
					}
				}
				resp.Body.Close()
				if resp.StatusCode != tc.wantStatus {
					t.Fatalf("status=%d want=%d body=%q", resp.StatusCode, tc.wantStatus, raw.String())
				}
				body := raw.String()
				if tc.wantSubstr != "" && !strings.Contains(body, tc.wantSubstr) {
					t.Fatalf("body missing %q: %q", tc.wantSubstr, body)
				}
				if tc.wantVary && !strings.Contains(strings.Join(resp.Header.Values("Vary"), ","), "User-Agent") {
					t.Fatalf("Vary=%q", resp.Header.Values("Vary"))
				}
				if resp.StatusCode == 200 && resp.Header.Get("Cache-Control") != "no-store" {
					t.Fatalf("Cache-Control=%q want no-store", resp.Header.Get("Cache-Control"))
				}
			})
		}
		fetchBody := func(url string) string {
			resp, err := http.Get(url)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("GET %s status=%d", url, resp.StatusCode)
			}
			return string(mustReadAll(t, resp))
		}
		if newBody, oldBody := fetchBody(router.URL+groupPath), fetchBody(router.URL+"/sub/g/"+fixture.group.SubID+"?token="+fixture.groupToken); newBody != oldBody {
			t.Fatal("new group short code and old token response content differ")
		}
		if newBody, oldBody := fetchBody(router.URL+personalPath), fetchBody(router.URL+"/sub/c/"+fixture.member.SubID+"?token="+fixture.memberToken); newBody != oldBody {
			t.Fatal("new member short code and old token response content differ")
		}
	})
}

func TestSubscriptionRenderCacheCoalescesAndIsolatesConcurrentRequests(t *testing.T) {
	subscriptionCache.configure(16<<20, 4<<20, time.Minute)
	t.Cleanup(clearSubscriptionCacheForTest)
	clearSubscriptionCacheForTest()

	var renderCalls atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]string, 20)
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			body, headers, err := subscriptionCache.getOrRender("coalesce-key", func() (*string, []string, error) {
				renderCalls.Add(1)
				time.Sleep(30 * time.Millisecond)
				value := "rendered-body"
				return &value, []string{"userinfo", "12", "title"}, nil
			})
			if err != nil || body == nil || len(headers) != 3 {
				results[idx] = fmt.Sprintf("err=%v", err)
				return
			}
			results[idx] = *body
		}(i)
	}
	close(start)
	wg.Wait()
	if got := renderCalls.Load(); got != 1 {
		t.Fatalf("concurrent identical renders=%d, want 1", got)
	}
	for i, result := range results {
		if result != "rendered-body" {
			t.Fatalf("result[%d]=%q", i, result)
		}
	}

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
		})
		clearSubscriptionCacheForTest()
		groupA := newBatchFixture(t, 8)
		groupB := newBatchFixture(t, 4)
		svc := &GroupSubService{}
		// Prime both groups once, then mix concurrent reads.
		if _, _, err := svc.GroupContent(groupA.groupCode, "", ""); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.GroupContent(groupB.groupCode, "", "json"); err != nil {
			t.Fatal(err)
		}
		var wg2 sync.WaitGroup
		errs := make(chan error, 64)
		for worker := 0; worker < 12; worker++ {
			wg2.Add(1)
			go func(worker int) {
				defer wg2.Done()
				for i := 0; i < 6; i++ {
					switch (worker + i) % 4 {
					case 0:
						body, _, err := svc.GroupContent(groupA.groupCode, "", "")
						if err != nil {
							errs <- err
							return
						}
						decoded := decodeBodyNoT(body)
						if !strings.Contains(decoded, groupA.clients[0].Remark) || strings.Contains(decoded, groupB.clients[0].Remark) {
							errs <- fmt.Errorf("group A isolation broken")
							return
						}
					case 1:
						body, _, err := svc.GroupContent(groupB.groupCode, "", "json")
						if err != nil {
							errs <- err
							return
						}
						if !strings.Contains(*body, groupB.clients[0].Remark) || strings.Contains(*body, groupA.clients[0].Remark) {
							errs <- fmt.Errorf("group B isolation broken")
							return
						}
					case 2:
						body, _, err := svc.PersonalContent(groupA.memberCode, "", "")
						if err != nil {
							errs <- err
							return
						}
						decoded := decodeBodyNoT(body)
						if !strings.Contains(decoded, groupA.clients[0].Remark) || strings.Contains(decoded, groupA.clients[1].Remark) {
							errs <- fmt.Errorf("personal isolation broken")
							return
						}
					case 3:
						if _, _, err := svc.GroupContent(groupA.group.SubID, "bad-token", ""); err == nil {
							errs <- fmt.Errorf("bad token accepted")
							return
						}
					}
				}
			}(worker)
		}
		wg2.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	})
}

func mustReadAll(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	var builder strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			builder.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	return []byte(builder.String())
}

func decodeBodyNoT(body *string) string {
	if body == nil {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(*body)
	if err != nil {
		return *body
	}
	return string(decoded)
}

func TestSubscriptionAdminSummariesBatchOnBothBackends(t *testing.T) {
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
		})
		fixture := newBatchFixture(t, 450)
		svc := &GroupSubService{}
		list, err := svc.ListGroups()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, item := range list {
			if item.Id == fixture.group.Id {
				found = true
				if item.MemberCount != 450 {
					t.Fatalf("ListGroups member count=%d want 450", item.MemberCount)
				}
			}
		}
		if !found {
			t.Fatal("group missing from ListGroups")
		}
		counter := startSQLCount(db)
		summary, err := svc.GroupSummary(fixture.group.Id, "sub.example.test")
		sqlCount := counter.stop(db)
		if err != nil {
			t.Fatal(err)
		}
		if len(summary.Members) != 450 || summary.Members[0].ClientName != fixture.clients[0].Name {
			t.Fatalf("GroupSummary members=%d first=%q", len(summary.Members), summary.Members[0].ClientName)
		}
		t.Logf("GroupSummary members=%d sql=%d", len(summary.Members), sqlCount)
		if sqlCount > 12 {
			t.Fatalf("GroupSummary SQL=%d grows per member", sqlCount)
		}
	})
}
