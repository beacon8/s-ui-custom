package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func statsIdentityBuckets(t *testing.T, raw any) map[int64][2]int64 {
	t.Helper()
	payload, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("stats response type %T, want map[string]any", raw)
	}
	stats, ok := payload["stats"].(map[int64][]int64)
	if !ok {
		t.Fatalf("stats payload = %T, want map[int64][]int64", payload["stats"])
	}
	out := make(map[int64][2]int64, len(stats))
	for bucket, values := range stats {
		if len(values) != 2 {
			t.Fatalf("bucket %d values = %v, want [up down]", bucket, values)
		}
		out[bucket] = [2]int64{values[0], values[1]}
	}
	return out
}

func TestStatsIdentityStableClientHistoryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		statsWindowSetBucketSeconds(t, db, 60)

		createClient := func(c *model.Client) {
			t.Helper()
			c.Enable = true
			if err := db.Create(c).Error; err != nil {
				t.Fatalf("create client %s: %v", c.Name, err)
			}
			if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
				t.Fatalf("create usage for client %d: %v", c.Id, err)
			}
		}
		cRename := &model.Client{Name: "stable-old"}
		cDup := &model.Client{Name: "same-name"}
		cDup2 := &model.Client{Name: "same-name"}
		cRecreateOld := &model.Client{Name: "recreated"}
		for _, c := range []*model.Client{cRename, cDup, cDup2, cRecreateOld} {
			createClient(c)
		}
		if cDup.Id == cDup2.Id || cRecreateOld.Id == cRename.Id {
			t.Fatalf("client ids were not unique: %+v", []*model.Client{cRename, cDup, cDup2, cRecreateOld})
		}

		const legacyBucket = int64(1699999980)
		const bucketA = int64(1700000040)
		const bucketB = int64(1700000100)
		const bucketC = int64(1700000160)
		const bucketD = int64(1700000220)
		legacyRows := []model.Stats{
			{Resource: "user", Tag: "stable-old", DateTime: legacyBucket, Direction: true, Traffic: 9001},
			{Resource: "user", Tag: "stable-new", DateTime: legacyBucket, Direction: false, Traffic: 9002},
			{Resource: "user", Tag: "recreated", DateTime: legacyBucket, Direction: true, Traffic: 9003},
			{Resource: "user", Tag: "same-name", DateTime: legacyBucket, Direction: true, Traffic: 9004},
		}
		if err := db.Create(&legacyRows).Error; err != nil {
			t.Fatalf("seed legacy user history: %v", err)
		}

		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		const instance = "identity-instance"
		var prevEntry *trafficSpoolEntry
		settleBatch := func(batch core.TrafficBatch, enableHistory bool) ([]TrafficAccountingSettlementResult, *trafficSpoolEntry) {
			t.Helper()
			entry := trafficSpoolEntry{
				Instance: instance, BatchID: batch.ID, EnableTraffic: enableHistory,
				BucketSeconds: 60, CyclesKnown: true, Batch: batch,
			}
			if prevEntry != nil {
				entry.PreviousKnown = true
				entry.PreviousBatchID = prevEntry.BatchID
				entry.PreviousDigest = prevEntry.BatchDigest
			}
			persisted := persistSyntheticEntry(t, acc, entry)
			results, err := acc.Settle(nil, db)
			if err != nil {
				t.Fatalf("settle batch %d: %v", batch.ID, err)
			}
			if len(results) != 1 || results[0].AlreadyCommitted || !results[0].RemovedEntry {
				t.Fatalf("settle batch %d results = %+v", batch.ID, results)
			}
			prevEntry = persisted
			return results, persisted
		}

		batch1 := core.TrafficBatch{
			Instance: instance, ID: 7701, SampledAt: bucketA*1000 + 123,
			Inbound:  []core.TagTraffic{{Tag: "in", Up: 4, Down: 5}},
			Outbound: []core.TagTraffic{{Tag: "direct", Up: 4, Down: 5}},
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-old", Up: 10, Down: 20},
				{ClientID: uint64(cDup.Id), Name: "same-name", Up: 3, Down: 4},
				{ClientID: uint64(cDup2.Id), Name: "same-name", Up: 4, Down: 5},
				{ClientID: uint64(cRecreateOld.Id), Name: "recreated", Up: 1, Down: 2},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-old", Up: 10, Down: 20},
				{ClientID: uint64(cDup.Id), Name: "same-name", Up: 3, Down: 4},
				{ClientID: uint64(cDup2.Id), Name: "same-name", Up: 4, Down: 5},
				{ClientID: uint64(cRecreateOld.Id), Name: "recreated", Up: 1, Down: 2},
			}},
			Unmanaged: []core.TagTraffic{{Tag: "same-name", Up: 7, Down: 8}, {Tag: "guest", Up: 1, Down: 2}},
		}
		results, _ := settleBatch(batch1, true)
		if results[0].HistoryBucket != bucketA || results[0].HistoryRows != 16 {
			t.Fatalf("batch1 history = bucket %d rows %d, want %d/16", results[0].HistoryBucket, results[0].HistoryRows, bucketA)
		}

		// Rename one client and delete/recreate another with the same display
		// name as the deleted client. History must stay on the stable ids.
		if err := db.Model(&model.Client{}).Where("id = ?", cRename.Id).Update("name", "stable-new").Error; err != nil {
			t.Fatalf("rename client: %v", err)
		}
		if err := db.Delete(&model.Client{}, cRecreateOld.Id).Error; err != nil {
			t.Fatalf("delete old recreated client: %v", err)
		}
		cRecreateNew := &model.Client{Name: "recreated"}
		createClient(cRecreateNew)
		if cRecreateNew.Id == cRecreateOld.Id {
			t.Fatalf("recreated client reused id %d", cRecreateNew.Id)
		}

		batch2 := core.TrafficBatch{
			Instance: instance, ID: 7702, SampledAt: bucketB*1000 + 789,
			Inbound:  []core.TagTraffic{{Tag: "in", Up: 1, Down: 1}},
			Outbound: []core.TagTraffic{{Tag: "direct", Up: 1, Down: 1}},
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 5, Down: 6},
				{ClientID: uint64(cRecreateNew.Id), Name: "recreated", Up: 2, Down: 4},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 5, Down: 6},
				{ClientID: uint64(cRecreateNew.Id), Name: "recreated", Up: 2, Down: 4},
			}},
			Unmanaged: []core.TagTraffic{{Tag: "stable-new", Up: 2, Down: 3}, {Tag: "recreated", Up: 1, Down: 1}},
		}
		settleBatch(batch2, true)

		// A late batch in the same bucket must add to the existing id rows.
		batch3 := core.TrafficBatch{
			Instance: instance, ID: 7703, SampledAt: bucketB*1000 + 999,
			Inbound: []core.TagTraffic{{Tag: "in", Up: 2, Down: 2}},
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 7, Down: 8},
				{ClientID: uint64(cRecreateNew.Id), Name: "recreated", Up: 3, Down: 5},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 7, Down: 8},
				{ClientID: uint64(cRecreateNew.Id), Name: "recreated", Up: 3, Down: 5},
			}},
			Unmanaged: []core.TagTraffic{{Tag: "stable-new", Up: 1, Down: 1}},
		}
		settleBatch(batch3, true)

		// History switch off: usage is credited, no history rows are written.
		var rowsBeforeOff []model.Stats
		if err := db.Find(&rowsBeforeOff).Error; err != nil {
			t.Fatal(err)
		}
		batch4 := core.TrafficBatch{
			Instance: instance, ID: 7704, SampledAt: bucketC*1000 + 123,
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 9, Down: 9},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 9, Down: 9},
			}},
		}
		results, _ = settleBatch(batch4, false)
		if results[0].HistoryRows != 0 {
			t.Fatalf("history-off batch wrote %d rows", results[0].HistoryRows)
		}
		var rowsAfterOff []model.Stats
		if err := db.Find(&rowsAfterOff).Error; err != nil {
			t.Fatal(err)
		}
		if len(rowsAfterOff) != len(rowsBeforeOff) {
			t.Fatalf("history-off batch changed stats rows %d -> %d", len(rowsBeforeOff), len(rowsAfterOff))
		}
		var bucketCRows int64
		if err := db.Model(&model.Stats{}).Where("date_time = ?", bucketC).Count(&bucketCRows).Error; err != nil {
			t.Fatal(err)
		}
		if bucketCRows != 0 {
			t.Fatalf("history-off batch wrote %d rows at bucket %d", bucketCRows, bucketC)
		}
		usageAfterOff, err := database.LoadClientUsage(db, []uint{cRename.Id})
		if err != nil {
			t.Fatal(err)
		}
		if u := usageAfterOff[cRename.Id]; u.TotalUp != 31 || u.TotalDown != 43 {
			t.Fatalf("client usage after history-off batch = %+v, want 31/43", u)
		}

		// History switch on again, with a lost commit ACK: the committed batch
		// must be replayed as a no-op, never double-crediting usage or history.
		batch5 := core.TrafficBatch{
			Instance: instance, ID: 7705, SampledAt: bucketD*1000 + 123,
			Users: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 1, Down: 2},
			},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{
				{ClientID: uint64(cRename.Id), Name: "stable-new", Up: 1, Down: 2},
			}},
			Unmanaged: []core.TagTraffic{{Tag: "stable-new", Up: 2, Down: 2}},
		}
		prevAfterCommit := trafficAccountingAfterCommitHook
		t.Cleanup(func() { trafficAccountingAfterCommitHook = prevAfterCommit })
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: batch5.ID, EnableTraffic: true,
			BucketSeconds: 60, CyclesKnown: true,
			PreviousKnown: true, PreviousBatchID: prevEntry.BatchID, PreviousDigest: prevEntry.BatchDigest,
			Batch: batch5,
		})
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error {
			return errors.New("identity injected commit ack loss")
		}
		if _, err := acc.Settle(nil, db); err == nil || !strings.Contains(err.Error(), "identity injected commit ack loss") {
			t.Fatalf("injected commit ack loss err = %v", err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("spool entry lost after commit ack loss")
		}
		trafficAccountingAfterCommitHook = nil
		results, err = acc.Settle(nil, db)
		if err != nil {
			t.Fatalf("retry committed batch: %v", err)
		}
		if len(results) != 1 || !results[0].AlreadyCommitted || !results[0].RemovedEntry {
			t.Fatalf("committed retry results = %+v", results)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry not removed after already-committed retry")
		}

		svc := &StatsService{}
		// Chart window covers buckets A and B (2 buckets of span 70).
		const chartStart, chartEnd = int64(1700000030), int64(1700000170)
		checks := []struct {
			name string
			get  func() (any, error)
			want map[int64][2]int64
		}{
			{
				name: "renamed client by id",
				get:  func() (any, error) { return svc.ClientHistoryStats(uint64(cRename.Id), 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {10, 20}, 1: {12, 14}},
			},
			{
				name: "renamed client via GetStats resource client",
				get: func() (any, error) {
					return svc.GetStats(statsClientResource, statsClientTag(uint64(cRename.Id)), 10, chartStart, chartEnd)
				},
				want: map[int64][2]int64{0: {10, 20}, 1: {12, 14}},
			},
			{
				name: "same display name first id",
				get:  func() (any, error) { return svc.ClientHistoryStats(uint64(cDup.Id), 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {3, 4}},
			},
			{
				name: "same display name second id",
				get:  func() (any, error) { return svc.ClientHistoryStats(uint64(cDup2.Id), 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {4, 5}},
			},
			{
				name: "deleted client keeps its own history",
				get:  func() (any, error) { return svc.ClientHistoryStats(uint64(cRecreateOld.Id), 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {1, 2}},
			},
			{
				name: "recreated same-name client starts fresh",
				get:  func() (any, error) { return svc.ClientHistoryStats(uint64(cRecreateNew.Id), 10, chartStart, chartEnd) },
				want: map[int64][2]int64{1: {5, 9}},
			},
			{
				name: "unknown client history is unattributed",
				get:  func() (any, error) { return svc.ClientHistoryStats(999999, 10, chartStart, chartEnd) },
				want: map[int64][2]int64{},
			},
			{
				name: "inbound history unchanged",
				get:  func() (any, error) { return svc.GetStats("inbound", "in", 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {4, 5}, 1: {3, 3}},
			},
			{
				name: "outbound history unchanged",
				get:  func() (any, error) { return svc.GetStats("outbound", "direct", 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {4, 5}, 1: {1, 1}},
			},
			{
				name: "unmanaged same-name stays on user resource",
				get:  func() (any, error) { return svc.GetStats("user", "same-name", 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {7, 8}},
			},
			{
				name: "unmanaged guest stays on user resource",
				get:  func() (any, error) { return svc.GetStats("user", "guest", 10, chartStart, chartEnd) },
				want: map[int64][2]int64{0: {1, 2}},
			},
			{
				name: "unmanaged renamed label adds only unmanaged bytes",
				get:  func() (any, error) { return svc.GetStats("user", "stable-new", 10, chartStart, chartEnd) },
				want: map[int64][2]int64{1: {3, 4}},
			},
			{
				name: "user old name does not receive managed history",
				get:  func() (any, error) { return svc.GetStats("user", "stable-old", 10, chartStart, chartEnd) },
				want: map[int64][2]int64{},
			},
			{
				name: "user recreated name has only unmanaged history",
				get:  func() (any, error) { return svc.GetStats("user", "recreated", 10, chartStart, chartEnd) },
				want: map[int64][2]int64{1: {1, 1}},
			},
		}
		for _, check := range checks {
			raw, err := check.get()
			if err != nil {
				t.Fatalf("%s: %v", check.name, err)
			}
			if got := statsIdentityBuckets(t, raw); !reflect.DeepEqual(got, check.want) {
				t.Fatalf("%s = %v, want %v", check.name, got, check.want)
			}
		}

		// Legacy user-name history stays readable at its original bucket and
		// is never rewritten into or added to client history.
		const legacyStart, legacyEnd = int64(1699999970), int64(1700000010)
		legacyChecks := []struct {
			tag  string
			want map[int64][2]int64
		}{
			{"stable-old", map[int64][2]int64{0: {9001, 0}}},
			{"stable-new", map[int64][2]int64{0: {0, 9002}}},
			{"recreated", map[int64][2]int64{0: {9003, 0}}},
			{"same-name", map[int64][2]int64{0: {9004, 0}}},
		}
		for _, check := range legacyChecks {
			raw, err := svc.GetStats("user", check.tag, 10, legacyStart, legacyEnd)
			if err != nil {
				t.Fatalf("legacy user %s: %v", check.tag, err)
			}
			if got := statsIdentityBuckets(t, raw); !reflect.DeepEqual(got, check.want) {
				t.Fatalf("legacy user %s = %v, want %v", check.tag, got, check.want)
			}
		}

		// Toggle back on writes bucket D for the same stable id.
		const dStart, dEnd = int64(1700000200), int64(1700000260)
		raw, err := svc.ClientHistoryStats(uint64(cRename.Id), 10, dStart, dEnd)
		if err != nil {
			t.Fatalf("client D window: %v", err)
		}
		if got := statsIdentityBuckets(t, raw); !reflect.DeepEqual(got, map[int64][2]int64{0: {1, 2}}) {
			t.Fatalf("client D window = %v, want {0:[1 2]}", got)
		}
		raw, err = svc.GetStats("user", "stable-new", 10, dStart, dEnd)
		if err != nil {
			t.Fatalf("unmanaged D window: %v", err)
		}
		if got := statsIdentityBuckets(t, raw); !reflect.DeepEqual(got, map[int64][2]int64{0: {2, 2}}) {
			t.Fatalf("unmanaged D window = %v, want {0:[2 2]}", got)
		}

		// Canonical id input is enforced on both the service method and the
		// existing GetStats path; non-canonical tags never alias a client id.
		for _, bad := range []string{"", "0", "0" + statsClientTag(uint64(cRename.Id)), "+" + statsClientTag(uint64(cRename.Id)), "alice", "1 "} {
			if _, err := ParseStatsClientTag(bad); err == nil {
				t.Fatalf("ParseStatsClientTag(%q) succeeded", bad)
			}
		}
		maxID := strconv.FormatUint(database.MaxStableClientID, 10)
		if id, err := ParseStatsClientTag(maxID); err != nil || id != database.MaxStableClientID {
			t.Fatalf("ParseStatsClientTag(max) = %d/%v", id, err)
		}
		if _, err := ParseStatsClientTag(strconv.FormatUint(database.MaxStableClientID+1, 10)); err == nil {
			t.Fatal("ParseStatsClientTag(overflow) succeeded")
		}
		for _, tag := range []string{"0", "0" + statsClientTag(uint64(cRename.Id)), "alice", "+1", strconv.FormatUint(database.MaxStableClientID+1, 10)} {
			if _, err := svc.GetStats(statsClientResource, tag, 10, chartStart, chartEnd); err == nil {
				t.Fatalf("GetStats(client, %q) succeeded", tag)
			}
		}
		if _, err := svc.ClientHistoryStats(0, 10, chartStart, chartEnd); err == nil {
			t.Fatal("ClientHistoryStats(0) succeeded")
		}
		if _, err := svc.ClientHistoryStats(database.MaxStableClientID+1, 10, chartStart, chartEnd); err == nil {
			t.Fatal("ClientHistoryStats(overflow) succeeded")
		}

		// Online publication still uses batch display labels and is independent
		// of the stable-id history encoding.
		var onlineAcc trafficOnlineAccumulator
		onlineAcc.add(batch1)
		if got := onlineAcc.onlines(); !reflect.DeepEqual(got.Inbound, []string{"in"}) ||
			!reflect.DeepEqual(got.Outbound, []string{"direct"}) ||
			!reflect.DeepEqual(got.User, []string{"stable-old", "same-name", "recreated", "guest"}) {
			t.Fatalf("online projection changed = %+v", got)
		}

		// Usage and history byte conservation: client history holds every
		// managed byte except the history-off batch; inbound/outbound,
		// unmanaged and legacy rows are not merged into client history.
		usage, err := database.LoadClientUsage(db, []uint{cRename.Id, cDup.Id, cDup2.Id, cRecreateOld.Id, cRecreateNew.Id})
		if err != nil {
			t.Fatal(err)
		}
		// Deleting a client cascades its client_usage row; its history rows
		// remain on the old id and are never reassigned to the recreated id.
		wantUsage := map[uint][2]int64{
			cRename.Id:      {32, 45},
			cDup.Id:         {3, 4},
			cDup2.Id:        {4, 5},
			cRecreateOld.Id: {0, 0},
			cRecreateNew.Id: {5, 9},
		}
		var usageUp, usageDown int64
		for id, want := range wantUsage {
			u := usage[id]
			if u.TotalUp != want[0] || u.TotalDown != want[1] {
				t.Fatalf("client %d usage = %d/%d, want %d/%d", id, u.TotalUp, u.TotalDown, want[0], want[1])
			}
			usageUp += u.TotalUp
			usageDown += u.TotalDown
		}
		var clientRows []model.Stats
		if err := db.Where("resource = ?", statsClientResource).Find(&clientRows).Error; err != nil {
			t.Fatal(err)
		}
		var historyUp, historyDown int64
		for _, row := range clientRows {
			if row.Direction {
				historyUp += row.Traffic
			} else {
				historyDown += row.Traffic
			}
		}
		if historyUp != 36 || historyDown != 56 {
			t.Fatalf("client history sum = %d/%d, want 36/56", historyUp, historyDown)
		}
		// Byte conservation: surviving usage + deleted client's removed usage
		// equals client history + history-off batch (9/9).
		const deletedUp, deletedDown = int64(1), int64(2)
		const offUp, offDown = int64(9), int64(9)
		if usageUp != 44 || usageDown != 63 {
			t.Fatalf("live usage sum = %d/%d, want 44/63", usageUp, usageDown)
		}
		if usageUp+deletedUp != historyUp+offUp || usageDown+deletedDown != historyDown+offDown {
			t.Fatalf("byte conservation failed: usage+deleted=%d/%d history+off=%d/%d",
				usageUp+deletedUp, usageDown+deletedDown, historyUp+offUp, historyDown+offDown)
		}
		if usageUp-historyUp != offUp-deletedUp || usageDown-historyDown != offDown-deletedDown {
			t.Fatalf("usage-history delta = %d/%d, want %d/%d (usage %d/%d history %d/%d)",
				usageUp-historyUp, usageDown-historyDown, offUp-deletedUp, offDown-deletedDown, usageUp, usageDown, historyUp, historyDown)
		}

		// Raw stats table: exact rows, no duplicate keys, no legacy rewrite,
		// no rows at the history-off bucket.
		type statRow struct {
			DateTime  int64
			Resource  string
			Tag       string
			Direction bool
			Traffic   int64
		}
		var rows []statRow
		if err := db.Model(&model.Stats{}).Select("date_time, resource, tag, direction, traffic").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		got := make(map[string]int64, len(rows))
		for _, row := range rows {
			dir := "down"
			if row.Direction {
				dir = "up"
			}
			key := fmt.Sprintf("%d/%s/%s/%s", row.DateTime, row.Resource, row.Tag, dir)
			if _, dup := got[key]; dup {
				t.Fatalf("duplicate stats row for %s", key)
			}
			got[key] = row.Traffic
		}
		renameTag := statsClientTag(uint64(cRename.Id))
		dupTag := statsClientTag(uint64(cDup.Id))
		dup2Tag := statsClientTag(uint64(cDup2.Id))
		oldTag := statsClientTag(uint64(cRecreateOld.Id))
		newTag := statsClientTag(uint64(cRecreateNew.Id))
		wantRows := map[string]int64{
			fmt.Sprintf("%d/user/stable-old/up", legacyBucket):   9001,
			fmt.Sprintf("%d/user/stable-new/down", legacyBucket): 9002,
			fmt.Sprintf("%d/user/recreated/up", legacyBucket):    9003,
			fmt.Sprintf("%d/user/same-name/up", legacyBucket):    9004,

			fmt.Sprintf("%d/inbound/in/up", bucketA):             4,
			fmt.Sprintf("%d/inbound/in/down", bucketA):           5,
			fmt.Sprintf("%d/outbound/direct/up", bucketA):        4,
			fmt.Sprintf("%d/outbound/direct/down", bucketA):      5,
			fmt.Sprintf("%d/client/%s/up", bucketA, renameTag):   10,
			fmt.Sprintf("%d/client/%s/down", bucketA, renameTag): 20,
			fmt.Sprintf("%d/client/%s/up", bucketA, dupTag):      3,
			fmt.Sprintf("%d/client/%s/down", bucketA, dupTag):    4,
			fmt.Sprintf("%d/client/%s/up", bucketA, dup2Tag):     4,
			fmt.Sprintf("%d/client/%s/down", bucketA, dup2Tag):   5,
			fmt.Sprintf("%d/client/%s/up", bucketA, oldTag):      1,
			fmt.Sprintf("%d/client/%s/down", bucketA, oldTag):    2,
			fmt.Sprintf("%d/user/same-name/up", bucketA):         7,
			fmt.Sprintf("%d/user/same-name/down", bucketA):       8,
			fmt.Sprintf("%d/user/guest/up", bucketA):             1,
			fmt.Sprintf("%d/user/guest/down", bucketA):           2,

			fmt.Sprintf("%d/inbound/in/up", bucketB):             3,
			fmt.Sprintf("%d/inbound/in/down", bucketB):           3,
			fmt.Sprintf("%d/outbound/direct/up", bucketB):        1,
			fmt.Sprintf("%d/outbound/direct/down", bucketB):      1,
			fmt.Sprintf("%d/client/%s/up", bucketB, renameTag):   12,
			fmt.Sprintf("%d/client/%s/down", bucketB, renameTag): 14,
			fmt.Sprintf("%d/client/%s/up", bucketB, newTag):      5,
			fmt.Sprintf("%d/client/%s/down", bucketB, newTag):    9,
			fmt.Sprintf("%d/user/stable-new/up", bucketB):        3,
			fmt.Sprintf("%d/user/stable-new/down", bucketB):      4,
			fmt.Sprintf("%d/user/recreated/up", bucketB):         1,
			fmt.Sprintf("%d/user/recreated/down", bucketB):       1,

			fmt.Sprintf("%d/client/%s/up", bucketD, renameTag):   1,
			fmt.Sprintf("%d/client/%s/down", bucketD, renameTag): 2,
			fmt.Sprintf("%d/user/stable-new/up", bucketD):        2,
			fmt.Sprintf("%d/user/stable-new/down", bucketD):      2,
		}
		if len(rows) != len(wantRows) {
			t.Fatalf("stats rows = %d, want %d: %+v", len(rows), len(wantRows), got)
		}
		for key, want := range wantRows {
			if got[key] != want {
				t.Fatalf("stats %s = %d, want %d (all=%+v)", key, got[key], want, got)
			}
		}

		// An empty replay after all batches must not change history or usage.
		if results, err := acc.Settle(nil, db); err != nil || len(results) != 0 {
			t.Fatalf("empty replay results = %+v err=%v", results, err)
		}
		var afterRows int64
		if err := db.Model(&model.Stats{}).Count(&afterRows).Error; err != nil {
			t.Fatal(err)
		}
		if afterRows != int64(len(wantRows)) {
			t.Fatalf("stats rows after empty replay = %d, want %d", afterRows, len(wantRows))
		}

		// SQLite backup copy preserves the new resource rows verbatim; schema
		// layout and backup format stay unchanged on both backends.
		if db.Dialector.Name() == "sqlite" {
			contents, err := database.GetDb("")
			if err != nil {
				t.Fatalf("GetDb backup: %v", err)
			}
			backupPath := filepath.Join(t.TempDir(), "identity-backup.db")
			if err := os.WriteFile(backupPath, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			backupDB, err := gorm.Open(sqlite.Open(backupPath), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatalf("open backup: %v", err)
			}
			if sqlDB, err := backupDB.DB(); err == nil {
				defer sqlDB.Close()
			}
			var backupRows []model.Stats
			if err := backupDB.Find(&backupRows).Error; err != nil {
				t.Fatal(err)
			}
			if len(backupRows) != len(wantRows) {
				t.Fatalf("backup stats rows = %d, want %d", len(backupRows), len(wantRows))
			}
			var backupClientUp, backupClientDown int64
			var backupClientRows int
			for _, row := range backupRows {
				if row.Resource != statsClientResource {
					continue
				}
				backupClientRows++
				if row.Direction {
					backupClientUp += row.Traffic
				} else {
					backupClientDown += row.Traffic
				}
			}
			if backupClientRows != 14 || backupClientUp != 36 || backupClientDown != 56 {
				t.Fatalf("backup client rows/sum = %d %d/%d, want 14 36/56", backupClientRows, backupClientUp, backupClientDown)
			}
		}
	})
}
