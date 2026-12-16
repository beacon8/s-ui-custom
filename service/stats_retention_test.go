package service

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func statsRetentionSum(t *testing.T, db *gorm.DB, resource, tag string) (int64, int64) {
	t.Helper()
	var rows []model.Stats
	q := db.Where("resource = ? AND tag = ?", resource, tag)
	if err := q.Find(&rows).Error; err != nil {
		t.Fatalf("query %s/%s: %v", resource, tag, err)
	}
	var up, down int64
	for _, row := range rows {
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return up, down
}

func statsRetentionCount(t *testing.T, db *gorm.DB, resource string) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&model.Stats{}).Where("resource = ?", resource).Count(&count).Error; err != nil {
		t.Fatalf("count %s rows: %v", resource, err)
	}
	return count
}

func statsRetentionResponseSum(t *testing.T, raw any) (int64, int64) {
	t.Helper()
	buckets := statsIdentityBuckets(t, raw)
	var up, down int64
	for _, values := range buckets {
		up += values[0]
		down += values[1]
	}
	return up, down
}

func TestStatsClientHistoryRetentionBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		statsWindowSetBucketSeconds(t, db, 60)

		now := time.Now().Unix()
		dayStart := statsHistoryFloor(now, statsHistoryDaySeconds)
		old400d := dayStart - 400*statsHistoryDaySeconds + 2*statsHistoryHourSeconds
		old40d := dayStart - 40*statsHistoryDaySeconds + statsHistoryHourSeconds
		old2d := dayStart - 2*statsHistoryDaySeconds
		old2dNextHour := old2d + statsHistoryHourSeconds
		recent := statsHistoryFloor(now-1800, 60)
		rawBefore := now - 24*3600
		hourlyBefore := now - 30*24*3600
		dailyBefore := now - 365*24*3600
		if hourlyBefore >= rawBefore || dailyBefore >= hourlyBefore {
			t.Fatalf("unexpected cutoff order: daily=%d hourly=%d raw=%d", dailyBefore, hourlyBefore, rawBefore)
		}
		policy := ClientHistoryRetentionPolicy{
			RawBefore: rawBefore, HourlyBefore: hourlyBefore, DailyBefore: dailyBefore, BatchSize: 1,
		}

		rows := []model.Stats{
			{Resource: statsClientResource, Tag: "101", DateTime: old400d, Direction: true, Traffic: 1},
			{Resource: statsClientResource, Tag: "101", DateTime: old400d, Direction: false, Traffic: 2},
			{Resource: statsClientResource, Tag: "101", DateTime: old40d, Direction: true, Traffic: 5},
			{Resource: statsClientResource, Tag: "101", DateTime: old40d, Direction: false, Traffic: 6},
			{Resource: statsClientResource, Tag: "202", DateTime: old40d, Direction: true, Traffic: 9},
			{Resource: statsClientResource, Tag: "202", DateTime: old40d, Direction: false, Traffic: 10},
			{Resource: statsClientResource, Tag: "101", DateTime: old2d, Direction: true, Traffic: 10},
			{Resource: statsClientResource, Tag: "101", DateTime: old2d, Direction: false, Traffic: 20},
			{Resource: statsClientResource, Tag: "202", DateTime: old2d, Direction: true, Traffic: 7},
			{Resource: statsClientResource, Tag: "202", DateTime: old2d, Direction: false, Traffic: 8},
			{Resource: statsClientResource, Tag: "101", DateTime: old2dNextHour, Direction: true, Traffic: 3},
			{Resource: statsClientResource, Tag: "101", DateTime: old2dNextHour, Direction: false, Traffic: 4},
			{Resource: statsClientResource, Tag: "101", DateTime: recent, Direction: true, Traffic: 100},
			{Resource: statsClientResource, Tag: "101", DateTime: recent, Direction: false, Traffic: 200},
			{Resource: "user", Tag: "alice", DateTime: old2d, Direction: true, Traffic: 1000},
			{Resource: "user", Tag: "alice", DateTime: old2d, Direction: false, Traffic: 2000},
			{Resource: "inbound", Tag: "in", DateTime: old2d, Direction: true, Traffic: 11},
			{Resource: "inbound", Tag: "in", DateTime: old2d, Direction: false, Traffic: 12},
		}
		if err := db.Create(&rows).Error; err != nil {
			t.Fatalf("seed stats: %v", err)
		}

		svc := &StatsService{}
		prevHook := statsRetentionBatchHook
		t.Cleanup(func() { statsRetentionBatchHook = prevHook })

		// Force failure on the second single-row batch: the first batch commits,
		// the second rolls back aggregate writes and raw deletion together.
		calls := 0
		statsRetentionBatchHook = func(tx *gorm.DB) error {
			calls++
			if calls == 2 {
				return errors.New("injected retention batch failure")
			}
			return nil
		}
		if _, err := svc.RetainClientHistory(policy); err == nil || !strings.Contains(err.Error(), "injected retention batch failure") {
			t.Fatalf("RetainClientHistory injected error = %v", err)
		}
		statsRetentionBatchHook = nil
		if got := statsRetentionCount(t, db, statsClientResource); got != 13 {
			t.Fatalf("raw client rows after partial failure = %d, want 13", got)
		}
		if got := statsRetentionCount(t, db, statsClientHourResource); got != 1 {
			t.Fatalf("hourly rows after partial failure = %d, want 1", got)
		}
		if got := statsRetentionCount(t, db, statsClientDayResource); got != 1 {
			t.Fatalf("daily rows after partial failure = %d, want 1", got)
		}
		if up, down := statsRetentionSum(t, db, statsClientDayResource, "101"); up != 1 || down != 0 {
			t.Fatalf("daily after partial failure = %d/%d, want 1/0", up, down)
		}

		// Rerun completes the remaining rows exactly once and prunes the
		// candidate 30d/365d tiers; 400d rows expire only at the daily tier.
		res, err := svc.RetainClientHistory(policy)
		if err != nil {
			t.Fatalf("RetainClientHistory rerun: %v", err)
		}
		if res.RawRowsFolded != 11 || res.HourlyRowsPruned == 0 || res.DailyRowsPruned == 0 {
			t.Fatalf("retention result = %+v, want 11 raw folded and both prunes", res)
		}
		if got := statsRetentionCount(t, db, statsClientResource); got != 2 {
			t.Fatalf("remaining raw client rows = %d, want only recent 2", got)
		}
		if up, down := statsRetentionSum(t, db, statsClientResource, "101"); up != 100 || down != 200 {
			t.Fatalf("remaining raw recent = %d/%d, want 100/200", up, down)
		}
		if got := statsRetentionCount(t, db, statsClientHourResource); got != 6 {
			t.Fatalf("remaining hourly rows = %d, want 6 (2d buckets only)", got)
		}
		if up, down := statsRetentionSum(t, db, statsClientHourResource, "101"); up != 13 || down != 24 {
			t.Fatalf("hourly 101 = %d/%d, want 13/24", up, down)
		}
		if up, down := statsRetentionSum(t, db, statsClientHourResource, "202"); up != 7 || down != 8 {
			t.Fatalf("hourly 202 = %d/%d, want 7/8", up, down)
		}
		if got := statsRetentionCount(t, db, statsClientDayResource); got != 8 {
			t.Fatalf("remaining daily rows = %d, want 8 (2d and 40d)", got)
		}
		if up, down := statsRetentionSum(t, db, statsClientDayResource, "101"); up != 18 || down != 30 {
			t.Fatalf("daily 101 = %d/%d, want 18/30 (400d expired)", up, down)
		}
		if up, down := statsRetentionSum(t, db, statsClientDayResource, "202"); up != 16 || down != 18 {
			t.Fatalf("daily 202 = %d/%d, want 16/18", up, down)
		}

		// Legacy name history and non-client resources are never folded or
		// deleted by this internal retention pass.
		if up, down := statsRetentionSum(t, db, "user", "alice"); up != 1000 || down != 2000 {
			t.Fatalf("legacy user history changed: %d/%d", up, down)
		}
		if up, down := statsRetentionSum(t, db, "inbound", "in"); up != 11 || down != 12 {
			t.Fatalf("inbound history changed: %d/%d", up, down)
		}

		// Two-way byte conservation: for every retained age bracket, raw +
		// hourly and raw + daily independently equal the original raw bytes.
		if up, down := statsRetentionResponseSum(t, func() any {
			raw, err := svc.GetStats(statsClientHourResource, "101", 10, old2d-1, old2d+2*statsHistoryHourSeconds)
			if err != nil {
				t.Fatalf("GetStats client_hour: %v", err)
			}
			return raw
		}()); up != 13 || down != 24 {
			t.Fatalf("client_hour GetStats 101 = %d/%d, want 13/24", up, down)
		}
		if up, down := statsRetentionResponseSum(t, func() any {
			raw, err := svc.ClientHistoryTierStats(101, ClientHistoryTierDay, 10, old2d-1, old2d+1)
			if err != nil {
				t.Fatalf("ClientHistoryTierStats day: %v", err)
			}
			return raw
		}()); up != 13 || down != 24 {
			t.Fatalf("client_day tier 101 = %d/%d, want 13/24", up, down)
		}
		if _, err := svc.GetStats(statsClientHourResource, "0101", 10, old2d-1, old2d+3600); err == nil {
			t.Fatal("non-canonical hourly tag was accepted")
		}
		if _, err := svc.GetStats(statsClientDayResource, "alice", 10, old2d-1, old2d+1); err == nil {
			t.Fatal("legacy name was accepted for day tier")
		}
		if _, err := svc.ClientHistoryTierStats(101, ClientHistoryTier("bad"), 10, old2d-1, old2d+1); err == nil {
			t.Fatal("unknown tier was accepted")
		}

		// A late old-cycle raw arrival is folded additively on the next pass,
		// and a repeated pass is a no-op.
		if err := db.Transaction(func(tx *gorm.DB) error {
			return upsertStats(tx, []model.Stats{
				{Resource: statsClientResource, Tag: "101", Direction: true, Traffic: 3},
				{Resource: statsClientResource, Tag: "101", Direction: false, Traffic: 5},
				{Resource: statsClientResource, Tag: "202", Direction: true, Traffic: 1},
			}, old2d)
		}); err != nil {
			t.Fatalf("insert late raw rows: %v", err)
		}
		lateRes, err := svc.RetainClientHistory(ClientHistoryRetentionPolicy{
			RawBefore: rawBefore, HourlyBefore: hourlyBefore, DailyBefore: dailyBefore, BatchSize: 2,
		})
		if err != nil {
			t.Fatalf("late RetainClientHistory: %v", err)
		}
		if lateRes.RawRowsFolded != 3 || lateRes.RawUpFolded != 4 || lateRes.RawDownFolded != 5 {
			t.Fatalf("late retention result = %+v", lateRes)
		}
		if up, down := statsRetentionSum(t, db, statsClientHourResource, "101"); up != 16 || down != 29 {
			t.Fatalf("hourly 101 after late = %d/%d, want 16/29", up, down)
		}
		if up, down := statsRetentionSum(t, db, statsClientHourResource, "202"); up != 8 || down != 8 {
			t.Fatalf("hourly 202 after late = %d/%d, want 8/8", up, down)
		}
		if up, down := statsRetentionSum(t, db, statsClientDayResource, "101"); up != 21 || down != 35 {
			t.Fatalf("daily 101 after late = %d/%d, want 21/35", up, down)
		}
		noop, err := svc.RetainClientHistory(policy)
		if err != nil || noop.RawRowsFolded != 0 || noop.HourlyRowsPruned != 0 || noop.DailyRowsPruned != 0 {
			t.Fatalf("repeated retention = %+v, err=%v", noop, err)
		}
		if up, down := statsRetentionSum(t, db, statsClientDayResource, "101"); up != 21 || down != 35 {
			t.Fatalf("daily 101 after no-op rerun = %d/%d, want 21/35", up, down)
		}
		if _, err := svc.RetainClientHistory(ClientHistoryRetentionPolicy{
			RawBefore: rawBefore, HourlyBefore: rawBefore + 1, DailyBefore: dailyBefore,
		}); err == nil {
			t.Fatal("invalid cutoff ordering was accepted")
		}
	})
}

func TestStatsRetentionDefaultsUnchangedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		settings, err := (&SettingService{}).GetAllSetting()
		if err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		if (*settings)["trafficAge"] != "30" {
			t.Fatalf("default trafficAge = %q, want 30", (*settings)["trafficAge"])
		}
		now := time.Now().Unix()
		oldHour := statsHistoryFloor(now-10*24*3600, statsHistoryHourSeconds)
		newHour := statsHistoryFloor(now-3600, statsHistoryHourSeconds)
		oldDay := statsHistoryFloor(oldHour, statsHistoryDaySeconds)
		newDay := statsHistoryFloor(newHour, statsHistoryDaySeconds)
		rows := []model.Stats{
			{Resource: statsClientResource, Tag: "7", DateTime: oldHour, Direction: true, Traffic: 1},
			{Resource: statsClientResource, Tag: "7", DateTime: newHour, Direction: true, Traffic: 2},
			{Resource: statsClientHourResource, Tag: "7", DateTime: oldHour, Direction: true, Traffic: 3},
			{Resource: statsClientHourResource, Tag: "7", DateTime: newHour, Direction: true, Traffic: 4},
			{Resource: statsClientDayResource, Tag: "7", DateTime: oldDay, Direction: false, Traffic: 5},
			{Resource: statsClientDayResource, Tag: "7", DateTime: newDay, Direction: false, Traffic: 6},
			{Resource: "user", Tag: "alice", DateTime: oldHour, Direction: true, Traffic: 7},
			{Resource: "inbound", Tag: "in", DateTime: oldHour, Direction: true, Traffic: 8},
		}
		if err := db.Create(&rows).Error; err != nil {
			t.Fatalf("seed stats: %v", err)
		}
		svc := &StatsService{}
		if err := svc.DelOldStats(7); err != nil {
			t.Fatalf("DelOldStats(7): %v", err)
		}
		var oldLeft int64
		if err := db.Model(&model.Stats{}).Where("date_time < ?", now-7*24*3600).Count(&oldLeft).Error; err != nil {
			t.Fatal(err)
		}
		if oldLeft != 0 {
			t.Fatalf("DelOldStats left %d old rows across resources", oldLeft)
		}
		// New rows survive across raw, hourly, daily, and legacy resources.
		if up, _ := statsRetentionSum(t, db, statsClientResource, "7"); up != 2 {
			t.Fatalf("new raw client = %d, want 2", up)
		}
		if up, _ := statsRetentionSum(t, db, statsClientHourResource, "7"); up != 4 {
			t.Fatalf("new hourly client = %d, want 4", up)
		}
		if _, down := statsRetentionSum(t, db, statsClientDayResource, "7"); down != 6 {
			t.Fatalf("new daily client = %d, want 6", down)
		}
		// trafficAge=0 keeps the existing delete-all disable behavior.
		if err := db.Transaction(func(tx *gorm.DB) error {
			return (&SettingService{}).Save(tx, json.RawMessage(`{"trafficAge":"0"}`))
		}); err != nil {
			t.Fatalf("disable trafficAge: %v", err)
		}
		var remaining int64
		if err := db.Model(&model.Stats{}).Count(&remaining).Error; err != nil {
			t.Fatal(err)
		}
		if remaining != 0 {
			t.Fatalf("trafficAge=0 left %d stats rows", remaining)
		}
	})
}

func TestStatsClientHistoryRetentionConcurrentWriterBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		now := time.Now().Unix()
		hour := statsHistoryFloor(now-48*3600, statsHistoryHourSeconds)
		policy := ClientHistoryRetentionPolicy{
			RawBefore: now - 24*3600, HourlyBefore: now - 30*24*3600,
			DailyBefore: now - 365*24*3600, BatchSize: 200,
		}
		if err := db.Create(&[]model.Stats{
			{Resource: statsClientResource, Tag: "303", DateTime: hour, Direction: true, Traffic: 10},
			{Resource: statsClientResource, Tag: "303", DateTime: hour, Direction: false, Traffic: 20},
		}).Error; err != nil {
			t.Fatalf("seed raw: %v", err)
		}
		svc := &StatsService{}
		prevHook := statsRetentionBatchHook
		t.Cleanup(func() { statsRetentionBatchHook = prevHook })

		started := make(chan struct{})
		writerDone := make(chan error, 1)
		statsRetentionBatchHook = func(tx *gorm.DB) error {
			statsRetentionBatchHook = nil
			go func() {
				close(started)
				writerDone <- db.Transaction(func(tx *gorm.DB) error {
					return upsertStats(tx, []model.Stats{
						{Resource: statsClientResource, Tag: "303", Direction: true, Traffic: 4},
						{Resource: statsClientResource, Tag: "303", Direction: false, Traffic: 6},
					}, hour)
				})
			}()
			<-started
			time.Sleep(20 * time.Millisecond)
			return nil
		}
		if _, err := svc.RetainClientHistory(policy); err != nil {
			t.Fatalf("RetainClientHistory with concurrent writer: %v", err)
		}
		select {
		case err := <-writerDone:
			if err != nil {
				t.Fatalf("concurrent writer failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent writer did not finish")
		}
		statsRetentionBatchHook = nil

		if up, down := statsRetentionSum(t, db, statsClientResource, "303"); up != 4 || down != 6 {
			t.Fatalf("late concurrent raw = %d/%d, want 4/6", up, down)
		}
		if up, down := statsRetentionSum(t, db, statsClientHourResource, "303"); up != 10 || down != 20 {
			t.Fatalf("first hourly = %d/%d, want 10/20", up, down)
		}
		if _, err := svc.RetainClientHistory(policy); err != nil {
			t.Fatalf("second RetainClientHistory: %v", err)
		}
		if up, down := statsRetentionSum(t, db, statsClientHourResource, "303"); up != 14 || down != 26 {
			t.Fatalf("hourly after folding concurrent late = %d/%d, want 14/26", up, down)
		}
		if up, down := statsRetentionSum(t, db, statsClientDayResource, "303"); up != 14 || down != 26 {
			t.Fatalf("daily after folding concurrent late = %d/%d, want 14/26", up, down)
		}
		if got := statsRetentionCount(t, db, statsClientResource); got != 0 {
			t.Fatalf("raw rows after second fold = %d, want 0", got)
		}
	})
}
