package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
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

func preserveOnlineResources(t *testing.T) func() {
	t.Helper()
	statsMu.Lock()
	old := onlineResources
	statsMu.Unlock()
	return func() {
		statsMu.Lock()
		onlineResources = old
		statsMu.Unlock()
	}
}

func TestOutboundOnlinesPublishedIndexLifecycle(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		rowA := model.Outbound{Type: "socks", Tag: "same-tag", Options: json.RawMessage(`{"server":"198.51.100.1","server_port":1080}`)}
		rowB := model.Outbound{Type: "http", Tag: "other-tag", Options: json.RawMessage(`{"server":"198.51.100.2","server_port":8080}`)}
		if err := db.Create(&rowA).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&rowB).Error; err != nil {
			t.Fatal(err)
		}
		restore := preserveOnlineResources(t)
		defer restore()
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		svc := &OutboundService{}

		// Empty and nil publications clear both the projection and its index.
		publishOnlineResources(&onlines{})
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{rowA.Id, rowB.Id}}); ce != nil || len(res.Online) != 0 {
			t.Fatalf("empty publish online wrong: %+v ce=%+v", res, ce)
		}
		publishOnlineResources(nil)
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{rowA.Id, rowB.Id}}); ce != nil || len(res.Online) != 0 {
			t.Fatalf("nil publish online wrong: %+v ce=%+v", res, ce)
		}

		// Duplicate published tags dedupe in the index but keep GetOnlines slice
		// order and JSON shape unchanged.
		publishOnlineResources(&onlines{
			Inbound:  []string{"in-a"},
			User:     []string{"u-a"},
			Outbound: []string{"same-tag", "other-tag", "same-tag"},
		})
		got, err := (&StatsService{}).GetOnlines()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(got.Outbound, ",") != "same-tag,other-tag,same-tag" || strings.Join(got.Inbound, ",") != "in-a" || strings.Join(got.User, ",") != "u-a" {
			t.Fatalf("GetOnlines changed order/content: %+v", got)
		}
		raw, _ := json.Marshal(got)
		wantJSON := `{"inbound":["in-a"],"user":["u-a"],"outbound":["same-tag","other-tag","same-tag"]}`
		if string(raw) != wantJSON {
			t.Fatalf("GetOnlines JSON changed: got %s want %s", raw, wantJSON)
		}
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{rowA.Id, rowB.Id}}); ce != nil || fmt.Sprint(res.Online) != fmt.Sprint([]uint{rowA.Id, rowB.Id}) {
			t.Fatalf("duplicate publish lookup wrong: %+v ce=%+v", res, ce)
		}

		// Offline/tag removal clears the old online projection.
		publishOnlineResources(&onlines{Outbound: []string{"other-tag"}})
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{rowA.Id, rowB.Id}}); ce != nil || fmt.Sprint(res.Online) != fmt.Sprint([]uint{rowB.Id}) {
			t.Fatalf("offline lookup wrong: %+v ce=%+v", res, ce)
		}

		// Delete + recreate under the same tag: the published tag index marks
		// the new row online while the deleted id is excluded by the DB read.
		publishOnlineResources(&onlines{Outbound: []string{"same-tag"}})
		if err := db.Where("id = ?", rowA.Id).Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		rebuilt := model.Outbound{Type: "socks", Tag: "same-tag", Options: json.RawMessage(`{"server":"198.51.100.3","server_port":1081}`)}
		if err := db.Create(&rebuilt).Error; err != nil {
			t.Fatal(err)
		}
		if rebuilt.Id == rowA.Id {
			t.Fatalf("recreated outbound reused id %d", rowA.Id)
		}
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{rowA.Id, rebuilt.Id, rowB.Id}}); ce != nil || fmt.Sprint(res.Online) != fmt.Sprint([]uint{rebuilt.Id}) {
			t.Fatalf("same-tag rebuild lookup wrong: %+v ce=%+v", res, ce)
		}
	})
}

func TestOutboundOnlinesSaveStatsPublishedPaths(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		oldRow := model.Outbound{Type: "socks", Tag: "old-online", Options: json.RawMessage(`{"server":"198.51.100.1","server_port":1080}`)}
		saveA := model.Outbound{Type: "socks", Tag: "save-a", Options: json.RawMessage(`{"server":"198.51.100.2","server_port":1080}`)}
		saveB := model.Outbound{Type: "socks", Tag: "save-b", Options: json.RawMessage(`{"server":"198.51.100.3","server_port":1080}`)}
		for _, row := range []*model.Outbound{&oldRow, &saveA, &saveB} {
			if err := db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
		restore := preserveOnlineResources(t)
		defer restore()
		statsMu.Lock()
		prevPendingStats := pendingStats
		prevPendingUsage := pendingUsage
		pendingStats = nil
		pendingUsage = nil
		statsMu.Unlock()
		prevCommit := statsCommit
		defer func() {
			statsCommit = prevCommit
			statsMu.Lock()
			pendingStats = prevPendingStats
			pendingUsage = prevPendingUsage
			statsMu.Unlock()
		}()
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		svc := &OutboundService{}

		// Empty SaveStats path uses the same publisher and clears the index.
		publishOnlineResources(&onlines{Outbound: []string{"old-online"}})
		if err := (&StatsService{}).saveStatsDrained(db, map[string]uint{}, nil, false, 60); err != nil {
			t.Fatalf("empty saveStatsDrained: %v", err)
		}
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{oldRow.Id}}); ce != nil || len(res.Online) != 0 {
			t.Fatalf("empty SaveStats left online rows: %+v ce=%+v", res, ce)
		}

		// Normal SaveStats path publishes the deduped first-appearance list and
		// its index together.
		batch := []model.Stats{
			{Resource: "outbound", Tag: "save-a", Direction: true, Traffic: 1},
			{Resource: "outbound", Tag: "save-b", Direction: false, Traffic: 1},
			{Resource: "outbound", Tag: "save-a", Direction: false, Traffic: 1},
		}
		if err := (&StatsService{}).saveStatsDrained(db, map[string]uint{}, batch, false, 60); err != nil {
			t.Fatalf("normal saveStatsDrained: %v", err)
		}
		got, err := (&StatsService{}).GetOnlines()
		if err != nil || strings.Join(got.Outbound, ",") != "save-a,save-b" {
			t.Fatalf("normal SaveStats GetOnlines wrong: %+v err=%v", got, err)
		}
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{saveB.Id, saveA.Id, oldRow.Id}}); ce != nil || fmt.Sprint(res.Online) != fmt.Sprint([]uint{saveB.Id, saveA.Id}) {
			t.Fatalf("normal SaveStats online lookup wrong: %+v ce=%+v", res, ce)
		}

		// A failed commit must leave the previous projection and index intact.
		publishOnlineResources(&onlines{Outbound: []string{"old-online"}})
		statsCommit = func(tx *gorm.DB) error { return fmt.Errorf("injected outbound online commit failure") }
		if err := (&StatsService{}).saveStatsDrained(db, map[string]uint{}, []model.Stats{
			{Resource: "outbound", Tag: "save-b", Direction: true, Traffic: 1},
		}, false, 60); err == nil {
			t.Fatal("expected injected commit failure")
		}
		statsCommit = func(tx *gorm.DB) error { return tx.Commit().Error }
		got, err = (&StatsService{}).GetOnlines()
		if err != nil || strings.Join(got.Outbound, ",") != "old-online" {
			t.Fatalf("failed commit changed GetOnlines: %+v err=%v", got, err)
		}
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{oldRow.Id, saveB.Id}}); ce != nil || fmt.Sprint(res.Online) != fmt.Sprint([]uint{oldRow.Id}) {
			t.Fatalf("failed commit changed online index: %+v ce=%+v", res, ce)
		}
		statsMu.Lock()
		pendingStats = nil
		pendingUsage = nil
		statsMu.Unlock()
	})
}

func TestOutboundOnlinesConcurrentPublishReplace(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		rowA := model.Outbound{Type: "socks", Tag: "conc-a", Options: json.RawMessage(`{"server":"198.51.100.1","server_port":1080}`)}
		rowB := model.Outbound{Type: "socks", Tag: "conc-b", Options: json.RawMessage(`{"server":"198.51.100.2","server_port":1080}`)}
		if err := db.Create(&rowA).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&rowB).Error; err != nil {
			t.Fatal(err)
		}
		restore := preserveOnlineResources(t)
		defer restore()
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		publishOnlineResources(&onlines{Outbound: []string{"conc-a"}})

		snapshots := []*onlines{
			{},
			nil,
			{Outbound: []string{"conc-a"}},
			{Outbound: []string{"conc-b"}},
			{Outbound: []string{"conc-a", "conc-b", "conc-a"}},
		}
		svc := &OutboundService{}
		var wg sync.WaitGroup
		errs := make(chan string, 8)
		stop := make(chan struct{})
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				publishOnlineResources(snapshots[i%len(snapshots)])
			}
			close(stop)
		}()
		for reader := 0; reader < 2; reader++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					if _, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{rowA.Id, rowB.Id}}); ce != nil {
						select {
						case errs <- fmt.Sprintf("onlines error: %+v", ce):
						default:
						}
						return
					}
					got, err := (&StatsService{}).GetOnlines()
					if err != nil {
						select {
						case errs <- fmt.Sprintf("getonlines error: %v", err):
						default:
						}
						return
					}
					tags := strings.Join(got.Outbound, ",")
					if tags != "" && tags != "conc-a" && tags != "conc-b" && tags != "conc-a,conc-b,conc-a" {
						select {
						case errs <- fmt.Sprintf("corrupt concurrent GetOnlines: %q", tags):
						default:
						}
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for msg := range errs {
			t.Fatal(msg)
		}
		// Verify both variants remain visible and coherent after replacement.
		publishOnlineResources(&onlines{Outbound: []string{"conc-a", "conc-b"}})
		if res, ce := svc.OutboundOnlines(OutboundOnlineRequest{IDs: []uint{rowA.Id, rowB.Id}}); ce != nil || fmt.Sprint(res.Online) != fmt.Sprint([]uint{rowA.Id, rowB.Id}) {
			t.Fatalf("final concurrent publish lookup wrong: %+v ce=%+v", res, ce)
		}
	})
}

func TestOutboundOnlineLookupFixedPageIndependentOfLabelTotal(t *testing.T) {
	restore := preserveOnlineResources(t)
	defer restore()
	ids := []uint{1, 2, 3, 4}
	byID := map[uint]string{1: "page-a", 2: "page-b", 3: "missing", 4: "page-c"}
	makeTags := func(n int) []string {
		tags := []string{"page-a", "page-b", "page-c"}
		for len(tags) < n {
			tags = append(tags, fmt.Sprintf("filler-%06d", len(tags)+1))
		}
		return tags[:n]
	}
	small := &onlines{Outbound: makeTags(10)}
	big := &onlines{Outbound: makeTags(100000)}
	smallSnapshot := &onlines{Outbound: small.Outbound, outboundIndex: newOnlineOutboundIndex(small)}
	bigSnapshot := &onlines{Outbound: big.Outbound, outboundIndex: newOnlineOutboundIndex(big)}
	if len(smallSnapshot.outboundIndex) != 10 || len(bigSnapshot.outboundIndex) != 100000 {
		t.Fatalf("published index sizes wrong: small=%d big=%d", len(smallSnapshot.outboundIndex), len(bigSnapshot.outboundIndex))
	}
	smallResult := outboundOnlineIDs(ids, byID, smallSnapshot.outboundIndex)
	bigResult := outboundOnlineIDs(ids, byID, bigSnapshot.outboundIndex)
	if fmt.Sprint(smallResult) != fmt.Sprint([]uint{1, 2, 4}) || fmt.Sprint(bigResult) != fmt.Sprint([]uint{1, 2, 4}) {
		t.Fatalf("fixed page lookup results wrong: small=%v big=%v", smallResult, bigResult)
	}
	// A fixed page does one lookup per id regardless of the published total.
	fixedIDs := []uint{1, 2, 4}
	smallAllocs := testing.AllocsPerRun(200, func() {
		_ = outboundOnlineIDs(fixedIDs, byID, smallSnapshot.outboundIndex)
	})
	bigAllocs := testing.AllocsPerRun(200, func() {
		_ = outboundOnlineIDs(fixedIDs, byID, bigSnapshot.outboundIndex)
	})
	if smallAllocs != bigAllocs {
		t.Fatalf("fixed page allocations depend on label total: small=%v big=%v", smallAllocs, bigAllocs)
	}
	t.Logf("ONLINE_INDEX_EVIDENCE fixed_page_ids=%d small_tags=%d big_tags=%d small_allocs=%.0f big_allocs=%.0f",
		len(fixedIDs), len(smallSnapshot.outboundIndex), len(bigSnapshot.outboundIndex), smallAllocs, bigAllocs)
}

func BenchmarkOutboundOnlineLookupFixedPage(b *testing.B) {
	ids := []uint{1, 2, 4}
	byID := map[uint]string{1: "tag-000001", 2: "tag-050000", 4: "tag-100000"}
	for _, n := range []int{10, 100000} {
		tags := make([]string, n)
		for i := range tags {
			tags[i] = fmt.Sprintf("tag-%06d", i+1)
		}
		index := newOnlineOutboundIndex(&onlines{Outbound: tags})
		b.Run(fmt.Sprintf("tags-%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = outboundOnlineIDs(ids, byID, index)
			}
		})
	}
}
