package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type clientPageSQLLogger struct {
	mu    sync.Mutex
	query []string
}

func (l *clientPageSQLLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *clientPageSQLLogger) Info(_ context.Context, _ string, _ ...interface{}) {
}
func (l *clientPageSQLLogger) Warn(_ context.Context, _ string, _ ...interface{}) {
}
func (l *clientPageSQLLogger) Error(_ context.Context, _ string, _ ...interface{}) {
}
func (l *clientPageSQLLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.query = append(l.query, sql)
	l.mu.Unlock()
}
func (l *clientPageSQLLogger) reset() {
	l.mu.Lock()
	l.query = nil
	l.mu.Unlock()
}
func (l *clientPageSQLLogger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.query)
}
func (l *clientPageSQLLogger) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.query, "\n")
}

func clientPageSetup(t *testing.T) *gorm.DB {
	t.Helper()
	previousCore := corePtr
	corePtr = nil
	t.Cleanup(func() { corePtr = previousCore })
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	_, _ = (&SettingService{}).GetAllSetting()
	return database.GetDB()
}

func TestClientPagePaginationFilterProjectionAndSQL(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		nowSec := time.Now().Unix()
		in1 := &model.Inbound{Type: "mixed", Tag: "in-alpha", Enable: true, OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1080}`)}
		in2 := &model.Inbound{Type: "mixed", Tag: "in-beta", Enable: true, OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1081}`)}
		if err := db.Create(in1).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(in2).Error; err != nil {
			t.Fatal(err)
		}
		var outbound model.Outbound
		if err := db.Where("tag = ?", "managed-out").FirstOrCreate(&outbound, model.Outbound{
			Type: "socks", Tag: "managed-out", Options: json.RawMessage(`{"server":"198.51.100.10","server_port":1080}`),
		}).Error; err != nil {
			t.Fatal(err)
		}
		if outbound.Id == 0 {
			if err := db.Create(&outbound).Error; err != nil {
				t.Fatal(err)
			}
		}
		baseConfig := `{"route":{"final":"direct","rules":[{"action":"sniff"},{"auth_user":["manual-user"],"action":"route","outbound":"manual-out"}]}}`
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Setting{Key: "config", Value: baseConfig}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("tag = ?", "manual-out").FirstOrCreate(&model.Outbound{Type: "socks", Tag: "manual-out", Options: json.RawMessage(`{"server":"198.51.100.20","server_port":2080}`)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}

		clients := []*model.Client{
			{Name: "managed-user", Enable: true, Group: "g1", Desc: "alpha desc", Remark: "rmk-a", Volume: 1000, Expiry: nowSec + 2*86400, MaxConns: 3, IPLimit: 4, UpMbps: 5, DownMbps: 6, Config: json.RawMessage(`{"trojan":{"password":"secret-a"},"mixed":{"username":"managed-user","password":"pw-test"}}`), UUID: "11111111-1111-1111-1111-111111111111", Inbounds: json.RawMessage(`[1,2]`), Links: json.RawMessage(`[{"type":"external","uri":"https://example.invalid/a"}]`)},
			{Name: "manual-user", Enable: true, Group: "", Desc: "beta", Remark: "", Volume: 0, Expiry: 0, Config: json.RawMessage(`{}`)},
			{Name: "disabled-user", Enable: false, Group: "g2", Desc: "gamma", Volume: 100, Expiry: nowSec - 10, Config: json.RawMessage(`{}`)},
			{Name: "expiring-user", Enable: true, Group: "g1", Desc: "delta", Volume: 1000, Expiry: nowSec + 7*86400, Config: json.RawMessage(`{}`)},
			{Name: "quota-user", Enable: true, Group: "g2", Desc: "epsilon", Volume: 1000, Expiry: nowSec + 30*86400, Config: json.RawMessage(`{}`)},
			{Name: "prefix-exact", Enable: true, Group: "g3", Desc: "zeta", Config: json.RawMessage(`{}`)},
		}
		for _, c := range clients {
			if err := db.Create(c).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Create(&model.ClientInbound{ClientId: clients[0].Id, InboundId: in2.Id, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: clients[0].Id, InboundId: in1.Id, Position: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: clients[0].Id, OutboundId: outbound.Id, CreatedAt: nowSec}).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.EnsureClientUsageForClients(db, []uint{clients[0].Id, clients[3].Id, clients[4].Id}); err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", clients[0].Id).Updates(map[string]any{
			"total_up": 150, "total_down": 250, "base_up": 100, "base_down": 200, "online_at": nowSec - 5,
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", clients[4].Id).Updates(map[string]any{
			"total_up": 950, "total_down": 0, "base_up": 0, "base_down": 0,
		}).Error; err != nil {
			t.Fatal(err)
		}

		rec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previousLogger }()

		svc := &ClientResourceService{}
		first, ce := svc.ClientPage(ClientPageRequest{Limit: 2})
		if ce != nil {
			t.Fatalf("first page: %+v\nSQL:\n%s", ce, rec.all())
		}
		if len(first.Items) != 2 || first.Total != 6 || first.NextCursor == "" {
			t.Fatalf("first page items=%d total=%d next=%q", len(first.Items), first.Total, first.NextCursor)
		}
		if first.SampledAt <= 0 || first.Counts.Expired != 1 || first.Counts.Expiring != 2 || first.Counts.Quota != 1 {
			t.Fatalf("page meta sampledAt=%d counts=%+v", first.SampledAt, first.Counts)
		}
		firstRow := first.Items[0]
		if firstRow.ID != clients[0].Id || firstRow.OutboundID == nil || *firstRow.OutboundID != outbound.Id {
			t.Fatalf("first row identity/binding wrong: %+v", firstRow)
		}
		if len(firstRow.Inbounds) != 2 || firstRow.Inbounds[0] != in2.Id || firstRow.Inbounds[1] != in1.Id {
			t.Fatalf("inbound order = %v", firstRow.Inbounds)
		}
		if firstRow.Up != 50 || firstRow.Down != 50 || firstRow.TotalUp != 100 || firstRow.TotalDown != 200 || firstRow.OnlineAt != nowSec-5 {
			t.Fatalf("usage projection = up %d down %d total %d/%d onlineAt %d", firstRow.Up, firstRow.Down, firstRow.TotalUp, firstRow.TotalDown, firstRow.OnlineAt)
		}
		if firstRow.OutboundAddress.Status != OutboundAddressStatusOK || firstRow.OutboundAddress.Address != "198.51.100.10" || firstRow.OutboundAddress.Reason != OutboundAddressReasonBinding {
			t.Fatalf("managed address = %+v", firstRow.OutboundAddress)
		}
		if firstRow.Runtime != nil {
			t.Fatalf("runtime should be null without a running core: %+v", firstRow.Runtime)
		}
		rawRow, _ := json.Marshal(firstRow)
		for _, forbidden := range []string{"secret-a", "11111111-1111-1111-1111-111111111111", "example.invalid", `"config"`, `"links"`} {
			if strings.Contains(string(rawRow), forbidden) {
				t.Fatalf("list row leaked %q: %s", forbidden, rawRow)
			}
		}

		// Walk remaining pages through the cursor; null runtime stays null.
		seen := map[uint]bool{first.Items[0].ID: true, first.Items[1].ID: true}
		cursor := first.NextCursor
		pages := 1
		for cursor != "" && pages < 10 {
			page, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Cursor: cursor})
			if ce != nil {
				t.Fatalf("cursor page: %+v", ce)
			}
			for _, item := range page.Items {
				if seen[item.ID] {
					t.Fatalf("duplicate id %d across cursor pages", item.ID)
				}
				seen[item.ID] = true
			}
			cursor = page.NextCursor
			pages++
		}
		if len(seen) != 6 {
			t.Fatalf("cursor traversal saw %d clients, want 6", len(seen))
		}

		// Empty page (last page boundary) keeps items:[] not null.
		empty, ce := svc.ClientPage(ClientPageRequest{Limit: 10, Page: 5})
		if ce != nil {
			t.Fatalf("empty page: %+v", ce)
		}
		if empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != "" {
			t.Fatalf("empty page = %+v", empty)
		}

		// Concurrent insert before the cursor position must not duplicate or
		// shift cursor continuation.
		second, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Cursor: first.NextCursor})
		if ce != nil || len(second.Items) == 0 {
			t.Fatalf("second page: %+v %+v", second, ce)
		}
		inserted := &model.Client{Name: "aaa-inserted", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(inserted).Error; err != nil {
			t.Fatal(err)
		}
		third, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Cursor: second.NextCursor})
		if ce != nil || len(third.Items) == 0 {
			t.Fatalf("third page after insert: %+v %+v", third, ce)
		}
		if third.Items[0].ID == inserted.Id {
			t.Fatal("concurrent insert appeared inside an existing cursor continuation")
		}
		if err := db.Delete(&model.Client{}, inserted.Id).Error; err != nil {
			t.Fatal(err)
		}

		// Filters intersect and match was/is exact.
		byQ, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Q: "alpha"}})
		if ce != nil || byQ.Total != 1 || byQ.Items[0].Name != "managed-user" {
			t.Fatalf("q filter = %+v %+v", byQ, ce)
		}
		byPrefix, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Q: "prefix", Match: "prefix"}})
		if ce != nil || byPrefix.Total != 1 || byPrefix.Items[0].Name != "prefix-exact" {
			t.Fatalf("prefix filter = %+v %+v", byPrefix, ce)
		}
		byExact, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Q: "manual-user", Match: "exact"}})
		if ce != nil || byExact.Total != 1 || byExact.Items[0].Name != "manual-user" {
			t.Fatalf("exact filter = %+v %+v", byExact, ce)
		}
		byText, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Text: "rmk-a"}})
		if ce != nil || byText.Total != 1 || byText.Items[0].Name != "managed-user" {
			t.Fatalf("text filter = %+v %+v", byText, ce)
		}
		emptyGroup := ""
		byGroup, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Group: &emptyGroup}})
		if ce != nil || byGroup.Total != 1 || byGroup.Items[0].Name != "manual-user" {
			t.Fatalf("empty group filter = %+v %+v", byGroup, ce)
		}
		disabled, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{State: "disable"}})
		if ce != nil || disabled.Total != 1 || disabled.Items[0].Name != "disabled-user" {
			t.Fatalf("disable filter = %+v %+v", disabled, ce)
		}
		quota, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Usage: "quota"}})
		if ce != nil || quota.Total != 1 || quota.Items[0].Name != "quota-user" {
			t.Fatalf("quota filter = %+v %+v", quota, ce)
		}
		expiring, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{State: "expiring7", Usage: "expiring"}})
		if ce != nil || expiring.Total != 2 {
			t.Fatalf("intersected expiring filter total=%d %+v", expiring.Total, ce)
		}

		// Sorting: volume, inbounds, desc/expiry with stable id tiebreaker.
		byVolume, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Sort: "volume", Order: "desc"})
		if ce != nil || len(byVolume.Items) == 0 || byVolume.Items[0].Name != "quota-user" {
			t.Fatalf("volume sort = %+v %+v", byVolume, ce)
		}
		byInbounds, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Sort: "inbounds", Order: "desc"})
		if ce != nil || len(byInbounds.Items) == 0 || byInbounds.Items[0].Name != "managed-user" {
			t.Fatalf("inbounds sort = %+v %+v", byInbounds, ce)
		}
		byExpiry, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Sort: "expiry", Order: "asc"})
		if ce != nil || len(byExpiry.Items) < 3 || byExpiry.Items[2].Name != "disabled-user" {
			t.Fatalf("expiry sort = %+v %+v", byExpiry, ce)
		}

		// Cursor is bound to sort/filter; changing them rejects.
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Cursor: first.NextCursor, Filter: ClientPageFilter{Q: "x"}}); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("cursor/filter mismatch = %+v", ce)
		}
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Cursor: first.NextCursor, Sort: "name"}); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("cursor/sort mismatch = %+v", ce)
		}
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 2, Page: 2, Cursor: first.NextCursor}); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatalf("page+cursor = %+v", ce)
		}

		// 09-backed state/sort is explicitly unavailable, never faked or full-scanned.
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{State: "online"}}); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("online filter = %+v", ce)
		}
		for _, sort := range []string{"online", "connections", "ips", "speed"} {
			if _, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Sort: sort}); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
				t.Fatalf("runtime sort %s = %+v", sort, ce)
			}
		}

		// Address sort works globally when the whole matched set is managed,
		// and refuses mixed/manual sets explicitly.
		managedOnly := &model.Client{Name: "second-managed", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(managedOnly).Error; err != nil {
			t.Fatal(err)
		}
		secondOutbound := &model.Outbound{Type: "socks", Tag: "managed-out-2", Options: json.RawMessage(`{"server":"198.51.100.5","server_port":1080}`)}
		if err := db.Create(secondOutbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: managedOnly.Id, OutboundId: secondOutbound.Id, CreatedAt: nowSec}).Error; err != nil {
			t.Fatal(err)
		}
		addrPage, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Sort: "address", Order: "asc", Filter: ClientPageFilter{Q: "managed", Match: "contains"}})
		if ce != nil {
			t.Fatalf("all-managed address sort: %+v", ce)
		}
		if addrPage.Total != 2 || addrPage.Items[0].Name != "managed-user" || addrPage.Items[1].Name != "second-managed" {
			t.Fatalf("address sort order = %+v", addrPage.Items)
		}
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Sort: "address"}); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatalf("mixed address sort = %+v", ce)
		}

		// Bound SQL count is independent of row count for the page read.
		rec.reset()
		if _, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Text: "gamma"}}); ce != nil {
			t.Fatal(ce)
		}
		if rec.count() > 12 {
			t.Fatalf("page used %d SQL queries, expected bounded batch queries:\n%s", rec.count(), rec.all())
		}
		if strings.Contains(rec.all(), "FOR UPDATE") {
			t.Fatalf("read page took write locks: %s", rec.all())
		}

		// Runtime request batch: existing only, usage not consumed, missing id
		// omitted (never mapped to same-name account).
		rt, ce := svc.ClientRuntimePage([]uint{clients[0].Id, 999999})
		if ce != nil {
			t.Fatalf("runtime page: %+v", ce)
		}
		if rt.SampledAt <= 0 || len(rt.Items) != 1 || rt.Items[0].ID != clients[0].Id || rt.Items[0].Runtime != nil {
			t.Fatalf("runtime items = %+v", rt)
		}
		if rt.Items[0].Up != 50 || rt.Items[0].Down != 50 || rt.Items[0].TotalUp != 100 || rt.Items[0].TotalDown != 200 {
			t.Fatalf("runtime usage = %+v", rt.Items[0])
		}
		if _, ce := svc.ClientRuntimePage(make([]uint, 0)); ce != nil {
			t.Fatalf("empty runtime ids: %+v", ce)
		}
		tooMany := make([]uint, 101)
		for i := range tooMany {
			tooMany[i] = uint(i + 1)
		}
		if _, ce := svc.ClientRuntimePage(tooMany); ce == nil || ce.Code != "INVALID_IDS" {
			t.Fatalf("101 runtime ids = %+v", ce)
		}

		// Detail is a full editable object with outboundId.
		detail, ce := svc.ClientDetail(clients[0].Id)
		if ce != nil || detail.Id != clients[0].Id || detail.OutboundID == nil || *detail.OutboundID != outbound.Id || len(detail.Inbounds) == 0 {
			t.Fatalf("detail = %+v %+v", detail, ce)
		}
		if _, ce := svc.ClientDetail(999999); ce == nil || ce.Code != "CLIENT_NOT_FOUND" {
			t.Fatalf("missing detail = %+v", ce)
		}

		// Options: identifiers/labels only, cursor paging, explicit ids echo.
		opts, ce := svc.ClientOptions("inbound", "", 1, "", "")
		if ce != nil || len(opts.Items) != 1 || opts.NextCursor == "" {
			t.Fatalf("inbound options page1 = %+v %+v", opts, ce)
		}
		opts2, ce := svc.ClientOptions("inbound", "", 1, opts.NextCursor, "")
		if ce != nil || len(opts2.Items) != 1 || opts2.Items[0].Value == opts.Items[0].Value {
			t.Fatalf("inbound options page2 = %+v %+v", opts2, ce)
		}
		byIDs, ce := svc.ClientOptions("inbound", "", 50, "", fmt.Sprintf("%d,%d", in2.Id, in1.Id))
		if ce != nil || len(byIDs.Items) != 2 || byIDs.Items[0].Value != in2.Id || byIDs.Items[1].Value != in1.Id {
			t.Fatalf("inbound options ids = %+v %+v", byIDs, ce)
		}
		outOpts, ce := svc.ClientOptions("outbound", "managed", 50, "", "")
		if ce != nil || len(outOpts.Items) == 0 {
			t.Fatalf("outbound options = %+v %+v", outOpts, ce)
		}
		rawOpts, _ := json.Marshal(outOpts)
		if strings.Contains(string(rawOpts), "server") || strings.Contains(string(rawOpts), "198.51") {
			t.Fatalf("outbound options leaked credential/options: %s", rawOpts)
		}
		groupOpts, ce := svc.ClientOptions("group", "", 50, "", "")
		if ce != nil || len(groupOpts.Items) == 0 {
			t.Fatalf("group options = %+v %+v", groupOpts, ce)
		}

		// Bootstrap includes revision/settings and no client/outbound arrays.
		boot, ce := svc.ClientBootstrap("panel.example")
		if ce != nil || boot.Revision == "" || boot.OS == "" || boot.SubURI == "" {
			t.Fatalf("bootstrap = %+v %+v", boot, ce)
		}
		if err := db.Create(&model.Changes{Actor: "admin", Key: "clients", Action: "remark", Obj: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}
		boot2, ce := svc.ClientBootstrap("panel.example")
		if ce != nil || boot2.Revision == boot.Revision {
			t.Fatalf("revision did not advance after same-second change: %q -> %q", boot.Revision, boot2.Revision)
		}
		rawBoot, _ := json.Marshal(boot)
		for _, forbidden := range []string{"managed-user", "managed-out", "clients", "outbounds"} {
			if strings.Contains(string(rawBoot), forbidden) {
				t.Fatalf("bootstrap leaked %q: %s", forbidden, rawBoot)
			}
		}
	})
}
