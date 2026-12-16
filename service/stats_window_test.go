package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func statsWindowBackendName(t *testing.T) string {
	t.Helper()
	dbType, err := config.GetDBType()
	if err != nil {
		t.Fatalf("GetDBType: %v", err)
	}
	return dbType
}

func statsWindowSetupBackend(t *testing.T, bucketSeconds int64) *gorm.DB {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	statsWindowSetBucketSeconds(t, database.GetDB(), bucketSeconds)
	return database.GetDB()
}

func statsWindowSetBucketSeconds(t *testing.T, db *gorm.DB, bucketSeconds int64) {
	t.Helper()
	want := strconv.FormatInt(bucketSeconds, 10)
	res := db.Model(&model.Setting{}).Where("key = ?", "statsBucketSeconds").Update("value", want)
	if res.Error != nil {
		t.Fatalf("update statsBucketSeconds: %v", res.Error)
	}
	if res.RowsAffected == 0 {
		var current model.Setting
		if err := db.Select("value").Where("key = ?", "statsBucketSeconds").First(&current).Error; err != nil {
			t.Fatalf("read statsBucketSeconds after zero-row update: %v", err)
		}
		if current.Value != want {
			t.Fatalf("update statsBucketSeconds rows=0, current=%q want=%q", current.Value, want)
		}
	}
}

func statsWindowInsert(t *testing.T, db *gorm.DB, rows []model.Stats) {
	t.Helper()
	for start := 0; start < len(rows); start += 500 {
		end := start + 500
		if end > len(rows) {
			end = len(rows)
		}
		chunk := append([]model.Stats(nil), rows[start:end]...)
		if err := db.CreateInBatches(&chunk, 500).Error; err != nil {
			t.Fatalf("insert stats rows [%d:%d]: %v", start, end, err)
		}
	}
}

func statsWindowLegacyNumBuckets(startTime, endTime, bucketSeconds int64) int {
	numBuckets := 360
	if maxBuckets := (endTime - startTime) / bucketSeconds; maxBuckets < int64(numBuckets) {
		numBuckets = int(maxBuckets)
	}
	if numBuckets < 1 {
		numBuckets = 1
	}
	return numBuckets
}

// statsWindowLegacyDownsample is the pre-aggregation production algorithm kept
// only as the test oracle.
func statsWindowLegacyDownsample(stats []model.Stats, startTime, endTime int64, numBuckets int) any {
	result := make(map[int64][]int64)
	bucketSpan := (endTime - startTime) / int64(numBuckets)
	if bucketSpan == 0 {
		bucketSpan = 1
	}
	for _, r := range stats {
		bucket := (r.DateTime - startTime) / bucketSpan
		if bucket < 0 {
			bucket = 0
		}
		if bucket >= int64(numBuckets) {
			bucket = int64(numBuckets) - 1
		}
		if _, ok := result[bucket]; !ok {
			result[bucket] = []int64{0, 0}
		}
		if r.Direction {
			result[bucket][0] += r.Traffic
		} else {
			result[bucket][1] += r.Traffic
		}
	}
	return map[string]any{"stats": result, "startTime": startTime, "bucketSpan": bucketSpan, "numBuckets": numBuckets}
}

func statsWindowLegacyReference(t *testing.T, db *gorm.DB, resource, tag string, bucketSeconds, startTime, endTime int64) any {
	t.Helper()
	resources := []string{resource}
	if resource == "endpoint" {
		resources = []string{"inbound", "outbound"}
	}
	var rows []model.Stats
	if err := db.Model(model.Stats{}).
		Where("resource in ? AND tag = ? AND date_time > ? AND date_time <= ?", resources, tag, startTime, endTime).
		Order("date_time ASC").
		Scan(&rows).Error; err != nil {
		t.Fatalf("legacy reference query: %v", err)
	}
	return statsWindowLegacyDownsample(rows, startTime, endTime, statsWindowLegacyNumBuckets(startTime, endTime, bucketSeconds))
}

type statsWindowDecoded struct {
	Stats      map[int64][]int64
	StartTime  int64
	BucketSpan int64
	NumBuckets int
}

func statsWindowDecode(t *testing.T, got any, label string) statsWindowDecoded {
	t.Helper()
	obj, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("%s: result type %T, want map[string]any", label, got)
	}
	if len(obj) != 4 {
		t.Fatalf("%s: result keys=%v, want stats/startTime/bucketSpan/numBuckets", label, obj)
	}
	stats, ok := obj["stats"].(map[int64][]int64)
	if !ok {
		t.Fatalf("%s: stats type %T, want map[int64][]int64", label, obj["stats"])
	}
	startTime, ok := obj["startTime"].(int64)
	if !ok {
		t.Fatalf("%s: startTime type %T, want int64", label, obj["startTime"])
	}
	bucketSpan, ok := obj["bucketSpan"].(int64)
	if !ok {
		t.Fatalf("%s: bucketSpan type %T, want int64", label, obj["bucketSpan"])
	}
	numBuckets, ok := obj["numBuckets"].(int)
	if !ok {
		t.Fatalf("%s: numBuckets type %T, want int", label, obj["numBuckets"])
	}
	if numBuckets < 1 || numBuckets > 360 {
		t.Fatalf("%s: numBuckets=%d, want 1..360", label, numBuckets)
	}
	for bucket, pair := range stats {
		if bucket < 0 || bucket >= int64(numBuckets) {
			t.Fatalf("%s: bucket key %d outside 0..%d", label, bucket, numBuckets-1)
		}
		if len(pair) != 2 {
			t.Fatalf("%s: bucket %d has %d values, want 2", label, bucket, len(pair))
		}
	}
	return statsWindowDecoded{Stats: stats, StartTime: startTime, BucketSpan: bucketSpan, NumBuckets: numBuckets}
}

func statsWindowTotals(stats map[int64][]int64) (up, down int64) {
	for _, pair := range stats {
		up += pair[0]
		down += pair[1]
	}
	return up, down
}

func statsWindowAssertMatches(t *testing.T, got, want any, label string) statsWindowDecoded {
	t.Helper()
	gotRes := statsWindowDecode(t, got, label+" got")
	wantRes := statsWindowDecode(t, want, label+" legacy reference")
	if !reflect.DeepEqual(gotRes, wantRes) {
		t.Fatalf("%s: result=%+v, legacy=%+v", label, gotRes, wantRes)
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("%s: marshal got: %v", label, err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("%s: marshal legacy: %v", label, err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s: JSON shape mismatch got=%s legacy=%s", label, gotJSON, wantJSON)
	}
	gotUp, gotDown := statsWindowTotals(gotRes.Stats)
	wantUp, wantDown := statsWindowTotals(wantRes.Stats)
	if gotUp != wantUp || gotDown != wantDown {
		t.Fatalf("%s: totals got=%d/%d legacy=%d/%d", label, gotUp, gotDown, wantUp, wantDown)
	}
	return gotRes
}

func TestStatsWindowMatchesLegacyDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := statsWindowSetupBackend(t, 7)

		// Boundaries (start excluded, end included/clamped), non-divisible
		// window/span, both directions, and a repeat read.
		statsWindowSetBucketSeconds(t, db, 7)
		boundStart, boundEnd := int64(1000), int64(1100)
		statsWindowInsert(t, db, []model.Stats{
			{Resource: "user", Tag: "bound", DateTime: boundStart, Direction: true, Traffic: 111},
			{Resource: "user", Tag: "bound", DateTime: boundStart + 1, Direction: false, Traffic: 7},
			{Resource: "user", Tag: "bound", DateTime: boundStart + 2, Direction: true, Traffic: 5},
			{Resource: "user", Tag: "bound", DateTime: boundStart + 7, Direction: true, Traffic: 11},
			{Resource: "user", Tag: "bound", DateTime: boundStart + 14, Direction: false, Traffic: 13},
			{Resource: "user", Tag: "bound", DateTime: boundEnd, Direction: true, Traffic: 17},
			{Resource: "user", Tag: "bound", DateTime: boundEnd + 1, Direction: true, Traffic: 19},
			{Resource: "user", Tag: "other", DateTime: boundStart + 1, Direction: true, Traffic: 23},
			{Resource: "inbound", Tag: "bound", DateTime: boundStart + 1, Direction: true, Traffic: 29},
		})
		gotBound, err := (&StatsService{}).GetStats("user", "bound", 100, boundStart, boundEnd)
		if err != nil {
			t.Fatalf("boundary GetStats: %v", err)
		}
		wantBound := statsWindowLegacyReference(t, db, "user", "bound", 7, boundStart, boundEnd)
		boundRes := statsWindowAssertMatches(t, gotBound, wantBound, "boundary/non-divisible")
		if boundRes.NumBuckets != 14 || boundRes.BucketSpan != 7 || boundRes.StartTime != boundStart {
			t.Fatalf("boundary metadata=%+v, want start=%d span=7 buckets=14", boundRes, boundStart)
		}
		if !reflect.DeepEqual(boundRes.Stats[0], []int64{5, 7}) ||
			!reflect.DeepEqual(boundRes.Stats[1], []int64{11, 0}) ||
			!reflect.DeepEqual(boundRes.Stats[2], []int64{0, 13}) ||
			!reflect.DeepEqual(boundRes.Stats[13], []int64{17, 0}) {
			t.Fatalf("boundary buckets=%v, want explicit clamped/summed buckets", boundRes.Stats)
		}
		gotBoundAgain, err := (&StatsService{}).GetStats("user", "bound", 100, boundStart, boundEnd)
		if err != nil {
			t.Fatalf("repeat GetStats: %v", err)
		}
		statsWindowAssertMatches(t, gotBoundAgain, gotBound, "repeat read")
		boundUp, boundDown := statsWindowTotals(boundRes.Stats)
		t.Logf("STATS_WINDOW_CASE backend=%s case=boundary buckets=%d total=%d/%d legacy_equal=true repeat_equal=true",
			statsWindowBackendName(t), len(boundRes.Stats), boundUp, boundDown)

		// Narrow window rounds numBuckets to 1, excludes start, includes end.
		statsWindowSetBucketSeconds(t, db, 60)
		narrowStart, narrowEnd := int64(2000), int64(2001)
		statsWindowInsert(t, db, []model.Stats{
			{Resource: "user", Tag: "narrow", DateTime: narrowStart, Direction: true, Traffic: 31},
			{Resource: "user", Tag: "narrow", DateTime: narrowEnd, Direction: true, Traffic: 9},
			{Resource: "user", Tag: "narrow", DateTime: narrowEnd, Direction: false, Traffic: 3},
			{Resource: "user", Tag: "other", DateTime: narrowEnd, Direction: true, Traffic: 37},
		})
		gotNarrow, err := (&StatsService{}).GetStats("user", "narrow", 100, narrowStart, narrowEnd)
		if err != nil {
			t.Fatalf("narrow GetStats: %v", err)
		}
		narrowRes := statsWindowAssertMatches(t, gotNarrow, statsWindowLegacyReference(t, db, "user", "narrow", 60, narrowStart, narrowEnd), "narrow")
		if narrowRes.NumBuckets != 1 || narrowRes.BucketSpan != 1 || !reflect.DeepEqual(narrowRes.Stats, map[int64][]int64{0: {9, 3}}) {
			t.Fatalf("narrow result=%+v", narrowRes)
		}
		gotEmpty, err := (&StatsService{}).GetStats("user", "missing", 100, narrowStart, narrowEnd)
		if err != nil {
			t.Fatalf("empty GetStats: %v", err)
		}
		emptyRes := statsWindowAssertMatches(t, gotEmpty, statsWindowLegacyReference(t, db, "user", "missing", 60, narrowStart, narrowEnd), "empty tag")
		if len(emptyRes.Stats) != 0 {
			t.Fatalf("empty result stats=%v", emptyRes.Stats)
		}
		t.Logf("STATS_WINDOW_CASE backend=%s case=narrow_empty narrow_buckets=%d narrow=%v empty=%d legacy_equal=true",
			statsWindowBackendName(t), narrowRes.NumBuckets, narrowRes.Stats, len(emptyRes.Stats))

		// Same-second different directions, same tag across resources and
		// endpoint merge, out-of-order insertion, unrelated tags/resources.
		statsWindowSetBucketSeconds(t, db, 3)
		epStart, epEnd := int64(3000), int64(3010)
		statsWindowInsert(t, db, []model.Stats{
			{Resource: "inbound", Tag: "ep", DateTime: 3007, Direction: true, Traffic: 10},
			{Resource: "inbound", Tag: "ep", DateTime: 3004, Direction: false, Traffic: 20},
			{Resource: "outbound", Tag: "ep", DateTime: 3004, Direction: true, Traffic: 30},
			{Resource: "outbound", Tag: "ep", DateTime: 3001, Direction: false, Traffic: 40},
			{Resource: "inbound", Tag: "ep", DateTime: 3001, Direction: true, Traffic: 50},
			{Resource: "inbound", Tag: "ep", DateTime: 3001, Direction: false, Traffic: 60},
			{Resource: "user", Tag: "ep", DateTime: 3001, Direction: true, Traffic: 70},
			{Resource: "inbound", Tag: "other", DateTime: 3001, Direction: true, Traffic: 80},
			{Resource: "outbound", Tag: "ep", DateTime: 3007, Direction: true, Traffic: 90},
		})
		gotEndpoint, err := (&StatsService{}).GetStats("endpoint", "ep", 100, epStart, epEnd)
		if err != nil {
			t.Fatalf("endpoint GetStats: %v", err)
		}
		endpointRes := statsWindowAssertMatches(t, gotEndpoint, statsWindowLegacyReference(t, db, "endpoint", "ep", 3, epStart, epEnd), "endpoint")
		if endpointRes.NumBuckets != 3 || endpointRes.BucketSpan != 3 {
			t.Fatalf("endpoint metadata=%+v", endpointRes)
		}
		gotUserEp, err := (&StatsService{}).GetStats("user", "ep", 100, epStart, epEnd)
		if err != nil {
			t.Fatalf("user ep GetStats: %v", err)
		}
		userEpRes := statsWindowAssertMatches(t, gotUserEp, statsWindowLegacyReference(t, db, "user", "ep", 3, epStart, epEnd), "user ep")
		if !reflect.DeepEqual(userEpRes.Stats, map[int64][]int64{0: {70, 0}}) {
			t.Fatalf("user ep stats=%v, want only user resource bucket", userEpRes.Stats)
		}
		endpointUp, endpointDown := statsWindowTotals(endpointRes.Stats)
		userEpUp, userEpDown := statsWindowTotals(userEpRes.Stats)
		t.Logf("STATS_WINDOW_CASE backend=%s case=endpoint_order buckets=%d endpoint_total=%d/%d user_total=%d/%d legacy_equal=true",
			statsWindowBackendName(t), len(endpointRes.Stats), endpointUp, endpointDown, userEpUp, userEpDown)

		// Values above 2^53 remain exact in both timestamp arithmetic and sum.
		statsWindowSetBucketSeconds(t, db, 60)
		bigStart := int64(1) << 53
		bigEnd := bigStart + 3600
		bigA := (int64(1) << 53) + 1
		bigB := (int64(1) << 53) + 5
		bigC := (int64(1) << 53) + 7
		bigD := (int64(1) << 53) + 9
		statsWindowInsert(t, db, []model.Stats{
			{Resource: "user", Tag: "big", DateTime: bigStart + 1, Direction: true, Traffic: bigA},
			{Resource: "user", Tag: "big", DateTime: bigStart + 2, Direction: true, Traffic: bigB},
			{Resource: "user", Tag: "big", DateTime: bigStart + 3, Direction: false, Traffic: bigC},
			{Resource: "user", Tag: "big", DateTime: bigEnd, Direction: true, Traffic: bigD},
		})
		gotBig, err := (&StatsService{}).GetStats("user", "big", 100, bigStart, bigEnd)
		if err != nil {
			t.Fatalf("large integer GetStats: %v", err)
		}
		bigRes := statsWindowAssertMatches(t, gotBig, statsWindowLegacyReference(t, db, "user", "big", 60, bigStart, bigEnd), "large integer")
		wantBig := map[int64][]int64{
			0:  {bigA + bigB, bigC},
			59: {bigD, 0},
		}
		if !reflect.DeepEqual(bigRes.Stats, wantBig) {
			t.Fatalf("large integer stats=%v, want %v", bigRes.Stats, wantBig)
		}
		t.Logf("STATS_WINDOW_CASE backend=%s case=large_integer exact=true bucket0=%v bucket59=%v legacy_equal=true",
			statsWindowBackendName(t), bigRes.Stats[0], bigRes.Stats[59])

		// Rows outside the requested window at int64 extremes must be filtered
		// before timestamp subtraction; valid rows still compare exactly.
		statsWindowSetBucketSeconds(t, db, 5)
		extStart, extEnd := int64(4000), int64(4010)
		statsWindowInsert(t, db, []model.Stats{
			{Resource: "user", Tag: "extreme", DateTime: math.MinInt64, Direction: true, Traffic: 1},
			{Resource: "user", Tag: "extreme", DateTime: math.MaxInt64, Direction: true, Traffic: 1},
			{Resource: "user", Tag: "extreme", DateTime: extStart + 1, Direction: true, Traffic: 3},
			{Resource: "user", Tag: "extreme", DateTime: extEnd, Direction: false, Traffic: 4},
		})
		gotExt, err := (&StatsService{}).GetStats("user", "extreme", 100, extStart, extEnd)
		if err != nil {
			t.Fatalf("extreme GetStats: %v", err)
		}
		extRes := statsWindowAssertMatches(t, gotExt, statsWindowLegacyReference(t, db, "user", "extreme", 5, extStart, extEnd), "extreme range")
		if !reflect.DeepEqual(extRes.Stats, map[int64][]int64{0: {3, 0}, 1: {0, 4}}) {
			t.Fatalf("extreme stats=%v", extRes.Stats)
		}
		t.Logf("STATS_WINDOW_CASE backend=%s case=extreme_filter valid_only=true legacy_equal=true", statsWindowBackendName(t))

		// Default fallback range (last 1 hour) uses the returned window and
		// matches the legacy downsample; limit=0 stays empty with one bucket.
		statsWindowSetBucketSeconds(t, db, 60)
		now := time.Now().Unix()
		statsWindowInsert(t, db, []model.Stats{
			{Resource: "user", Tag: "default", DateTime: now - 1800, Direction: true, Traffic: 11},
			{Resource: "user", Tag: "default", DateTime: now - 1700, Direction: false, Traffic: 13},
			{Resource: "user", Tag: "default", DateTime: now - 100, Direction: true, Traffic: 17},
			{Resource: "user", Tag: "default", DateTime: now - 7200, Direction: true, Traffic: 19},
		})
		gotDefault, err := (&StatsService{}).GetStats("user", "default", 1, 0, 0)
		if err != nil {
			t.Fatalf("default limit GetStats: %v", err)
		}
		defaultRes := statsWindowDecode(t, gotDefault, "default limit")
		wantDefault := statsWindowLegacyReference(t, db, "user", "default", 60, defaultRes.StartTime, defaultRes.StartTime+3600)
		statsWindowAssertMatches(t, gotDefault, wantDefault, "default limit")
		gotLimitZero, err := (&StatsService{}).GetStats("user", "default", 0, 0, 0)
		if err != nil {
			t.Fatalf("limit=0 GetStats: %v", err)
		}
		limitZeroRes := statsWindowDecode(t, gotLimitZero, "limit zero")
		wantLimitZero := statsWindowLegacyReference(t, db, "user", "default", 60, limitZeroRes.StartTime, limitZeroRes.StartTime)
		if len(limitZeroRes.Stats) != 0 {
			t.Fatalf("limit=0 stats=%v, want empty", limitZeroRes.Stats)
		}
		statsWindowAssertMatches(t, gotLimitZero, wantLimitZero, "limit zero")
		defaultUp, defaultDown := statsWindowTotals(defaultRes.Stats)
		t.Logf("STATS_WINDOW_CASE backend=%s case=default_limit limit_buckets=%d limit_total=%d/%d limit_zero_buckets=%d legacy_equal=true",
			statsWindowBackendName(t), defaultRes.NumBuckets, defaultUp, defaultDown, len(limitZeroRes.Stats))
	})
}

func TestStatsWindowOverflowRejectedDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := statsWindowSetupBackend(t, 60)
		start, end := int64(5000), int64(5010)
		statsWindowInsert(t, db, []model.Stats{
			{Resource: "user", Tag: "overflow", DateTime: start + 1, Direction: true, Traffic: math.MaxInt64},
			{Resource: "user", Tag: "overflow", DateTime: start + 2, Direction: true, Traffic: 1},
		})
		got, err := (&StatsService{}).GetStats("user", "overflow", 100, start, end)
		if err == nil {
			t.Fatalf("GetStats aggregate overflow returned nil error and result=%v", got)
		}
		if got != nil {
			t.Fatalf("GetStats aggregate overflow result=%v, want nil", got)
		}
		statsWindowAssertErrorSafe(t, "aggregate overflow", err)
		if statsWindowBackendName(t) == config.DBPostgres {
			if err.Error() != "traffic stats aggregate overflow" || !errors.Is(err, strconv.ErrRange) {
				t.Fatalf("PostgreSQL aggregate overflow err=%v, want exact parse-range classification preserving ErrRange", err)
			}
		} else if err.Error() != "traffic stats query failed" {
			t.Fatalf("SQLite untyped aggregate overflow err=%v, want fixed safe query failure without substring guessing", err)
		}
		t.Logf("STATS_WINDOW_OVERFLOW backend=%s aggregate_rejected=true err=%q", statsWindowBackendName(t), err.Error())

		maxInt := int(^uint(0) >> 1)
		spanFits := int64(maxInt) <= math.MaxInt64/3600
		gotRange, err := (&StatsService{}).GetStats("user", "missing", maxInt, 0, 0)
		if spanFits {
			// 32-bit int max * 3600 fits int64: a valid large-window request
			// must not be misreported as overflow.
			if err != nil {
				t.Fatalf("int-width %d max limit should fit int64 span, got err=%v", strconv.IntSize, err)
			}
			if gotRange == nil {
				t.Fatal("int-width max limit returned nil result")
			}
			statsWindowDecode(t, gotRange, "int-width max limit")
			t.Logf("STATS_WINDOW_OVERFLOW backend=%s int_bits=%d max_limit_fits=true no_overflow_report=true", statsWindowBackendName(t), strconv.IntSize)
		} else {
			if err == nil {
				t.Fatalf("GetStats limit overflow returned nil error and result=%v", gotRange)
			}
			if gotRange != nil {
				t.Fatalf("GetStats limit overflow result=%v, want nil", gotRange)
			}
			if !errors.Is(err, errStatsWindowOverflow) {
				t.Fatalf("GetStats limit overflow err=%v, want errStatsWindowOverflow", err)
			}
			statsWindowAssertErrorSafe(t, "limit overflow", err)
			t.Logf("STATS_WINDOW_OVERFLOW backend=%s int_bits=%d limit_rejected=true err=%q", statsWindowBackendName(t), strconv.IntSize, err.Error())
		}
		if _, err := statsWindowCheckedMul(math.MaxInt64/3600+1, 3600); !errors.Is(err, errStatsWindowOverflow) {
			t.Fatalf("checked int64 multiply overflow err=%v, want errStatsWindowOverflow", err)
		}
		if _, err := statsWindowCheckedMul(math.MinInt64, -1); !errors.Is(err, errStatsWindowOverflow) {
			t.Fatalf("checked MinInt64*-1 err=%v, want errStatsWindowOverflow", err)
		}
		if _, err := statsWindowCheckedSub(math.MinInt64, 1); !errors.Is(err, errStatsWindowOverflow) {
			t.Fatalf("checked MinInt64-1 err=%v, want errStatsWindowOverflow", err)
		}
		if _, err := statsWindowCheckedSub(math.MaxInt64, -1); !errors.Is(err, errStatsWindowOverflow) {
			t.Fatalf("checked MaxInt64-(-1) err=%v, want errStatsWindowOverflow", err)
		}
	})
}

func statsWindowAssertErrorSafe(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: error is nil", label)
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	for _, forbidden := range []string{"select ", " from ", "postgres://", "sslmode=", "host="} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("%s: error leaked SQL/DSN marker %q in %q", label, forbidden, msg)
		}
	}
}

func TestStatsWindowSQLAndSettingErrorsDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := statsWindowSetupBackend(t, 60)
		if res := db.Model(&model.Setting{}).Where("key = ?", "statsBucketSeconds").Update("value", "not-an-int"); res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("corrupt bucket setting rows=%d err=%v", res.RowsAffected, res.Error)
		}
		got, err := (&StatsService{}).GetStats("user", "x", 100, 6000, 6010)
		if err == nil {
			t.Fatalf("GetStats malformed bucket setting returned nil error result=%v", got)
		}
		if got != nil {
			t.Fatalf("GetStats malformed bucket setting result=%v, want nil", got)
		}
		statsWindowAssertErrorSafe(t, "malformed bucket setting", err)
		t.Logf("STATS_WINDOW_ERROR backend=%s malformed_setting_rejected=true err=%q", statsWindowBackendName(t), err.Error())

		statsWindowSetBucketSeconds(t, db, 60)
		if err := db.Exec("DROP TABLE stats").Error; err != nil {
			t.Fatalf("drop stats table: %v", err)
		}
		got, err = (&StatsService{}).GetStats("user", "x", 100, 6000, 6010)
		if err == nil {
			t.Fatalf("GetStats SQL error returned nil error result=%v", got)
		}
		if got != nil {
			t.Fatalf("GetStats SQL error result=%v, want nil", got)
		}
		statsWindowAssertErrorSafe(t, "sql error", err)
		t.Logf("STATS_WINDOW_ERROR backend=%s sql_error_rejected=true err=%q", statsWindowBackendName(t), err.Error())
	})
}

type statsWindowTraceLogger struct {
	gormlogger.Interface
	mu           sync.Mutex
	statsQueries int
	otherQueries int
	statsRows    int64
}

func (l *statsWindowTraceLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	sql, rows := fc()
	norm := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(sql, "`", ""), "\"", ""))
	isStats := strings.Contains(norm, "from stats")
	l.mu.Lock()
	if isStats {
		l.statsQueries++
		l.statsRows += rows
	} else {
		l.otherQueries++
	}
	l.mu.Unlock()
}

func (l *statsWindowTraceLogger) snapshot() (statsQueries int, statsRows int64, totalQueries int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.statsQueries, l.statsRows, l.statsQueries + l.otherQueries
}

func statsWindowExplainPlan(t *testing.T, db *gorm.DB, backend string, start, end int64) []string {
	t.Helper()
	const numBuckets = int64(360)
	const bucketSpan = int64(10)
	threshold := numBuckets * bucketSpan
	query := statsWindowAggregateSQL(backend == config.DBSQLite)
	args := []any{start, threshold, numBuckets - 1, start, bucketSpan, []string{"user"}, "measure", start, end}
	var prefix string
	if backend == config.DBPostgres {
		prefix = "EXPLAIN (FORMAT TEXT) "
	} else {
		prefix = "EXPLAIN QUERY PLAN "
	}
	rows, err := db.Raw(prefix+query, args...).Rows()
	if err != nil {
		t.Fatalf("explain stats query: %v", err)
	}
	defer rows.Close()
	var lines []string
	if backend == config.DBPostgres {
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("scan postgres explain row: %v", err)
			}
			lines = append(lines, line)
		}
	} else {
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatalf("scan sqlite explain row: %v", err)
			}
			lines = append(lines, detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows: %v", err)
	}
	if len(lines) == 0 {
		t.Fatalf("explain returned no plan lines")
	}
	return lines
}

func TestStatsWindowRowBoundMeasurementDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := statsWindowSetupBackend(t, 10)
		start, end := int64(100000), int64(103600)
		const rowCount = 5000
		rows := make([]model.Stats, 0, rowCount)
		for i := 0; i < rowCount; i++ {
			sec := start + 1 + int64(i%3600)
			direction := i < 3600
			traffic := int64((i*37)%100000 + 1)
			rows = append(rows, model.Stats{
				Resource: "user", Tag: "measure", DateTime: sec, Direction: direction, Traffic: traffic,
			})
		}
		statsWindowInsert(t, db, rows)

		oldLogger := db.Logger
		trace := &statsWindowTraceLogger{Interface: oldLogger}
		db.Logger = trace
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		begin := time.Now()
		got, err := (&StatsService{}).GetStats("user", "measure", 100, start, end)
		elapsed := time.Since(begin)
		runtime.ReadMemStats(&after)
		db.Logger = oldLogger
		if err != nil {
			t.Fatalf("measurement GetStats: %v", err)
		}
		statsQueries, statsRows, totalQueries := trace.snapshot()
		res := statsWindowDecode(t, got, "measurement")
		outputJSON, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("marshal measurement output: %v", err)
		}
		up, down := statsWindowTotals(res.Stats)
		t.Logf("STATS_WINDOW_MEASURE backend=%s rows_inserted=%d stats_queries=%d total_queries=%d stats_rows_returned=%d num_buckets=%d buckets_present=%d output_json_bytes=%d alloc_bytes=%d duration_ms=%.3f total_up=%d total_down=%d",
			statsWindowBackendName(t), len(rows), statsQueries, totalQueries, statsRows, res.NumBuckets, len(res.Stats), len(outputJSON), after.TotalAlloc-before.TotalAlloc, float64(elapsed.Microseconds())/1000.0, up, down)
		if res.NumBuckets != 360 || res.BucketSpan != 10 {
			t.Fatalf("measurement metadata numBuckets=%d bucketSpan=%d, want 360/10", res.NumBuckets, res.BucketSpan)
		}
		if statsQueries != 1 {
			t.Fatalf("stats query count=%d, want 1 aggregate query regardless of bucket count", statsQueries)
		}
		if totalQueries > 2 {
			t.Fatalf("total DB queries=%d, want settings + stats at most 2", totalQueries)
		}
		if statsRows > int64(res.NumBuckets) {
			t.Fatalf("stats DB returned %d rows to application, want bounded <= numBuckets %d", statsRows, res.NumBuckets)
		}
		backend := statsWindowBackendName(t)
		planLines := statsWindowExplainPlan(t, db, backend, start, end)
		t.Logf("STATS_WINDOW_PLAN backend=%s plan=%s", backend, strings.Join(planLines, " | "))

		// Narrow range with one bucket must still use one bounded query.
		trace2 := &statsWindowTraceLogger{Interface: oldLogger}
		db.Logger = trace2
		narrowGot, err := (&StatsService{}).GetStats("user", "measure", 100, start, start+1)
		db.Logger = oldLogger
		if err != nil {
			t.Fatalf("narrow measurement GetStats: %v", err)
		}
		narrowRes := statsWindowDecode(t, narrowGot, "narrow measurement")
		narrowQueries, narrowRows, narrowTotal := trace2.snapshot()
		if narrowRes.NumBuckets != 1 {
			t.Fatalf("narrow measurement numBuckets=%d, want 1", narrowRes.NumBuckets)
		}
		if narrowQueries != 1 || narrowTotal > 2 || narrowRows > 1 {
			t.Fatalf("narrow measurement queries=%d total=%d rows=%d, want stats=1 total<=2 rows<=1", narrowQueries, narrowTotal, narrowRows)
		}
		t.Logf("STATS_WINDOW_MEASURE_NARROW backend=%s stats_queries=%d total_queries=%d stats_rows_returned=%d num_buckets=%d buckets_present=%d",
			statsWindowBackendName(t), narrowQueries, narrowTotal, narrowRows, narrowRes.NumBuckets, len(narrowRes.Stats))
	})
}

func statsWindowRawInsert(t *testing.T, db *gorm.DB, resource, tag string, dateTime, direction, traffic any) {
	t.Helper()
	if err := db.Exec("INSERT INTO stats (resource, tag, date_time, direction, traffic) VALUES (?, ?, ?, ?, ?)",
		resource, tag, dateTime, direction, traffic).Error; err != nil {
		t.Fatalf("raw insert stats row: %v", err)
	}
}

func statsWindowRawInsertNullDirection(t *testing.T, db *gorm.DB, resource, tag string, dateTime int64, traffic int64) {
	t.Helper()
	if err := db.Exec("INSERT INTO stats (resource, tag, date_time, direction, traffic) VALUES (?, ?, ?, NULL, ?)",
		resource, tag, dateTime, traffic).Error; err != nil {
		t.Fatalf("raw insert NULL direction stats row: %v", err)
	}
}

func statsWindowRawInsertNullTraffic(t *testing.T, db *gorm.DB, resource, tag string, dateTime int64, direction bool) {
	t.Helper()
	if err := db.Exec("INSERT INTO stats (resource, tag, date_time, direction, traffic) VALUES (?, ?, ?, ?, NULL)",
		resource, tag, dateTime, direction).Error; err != nil {
		t.Fatalf("raw insert NULL traffic stats row: %v", err)
	}
}

func statsWindowRawTypes(t *testing.T, db *gorm.DB, resource, tag string) []string {
	t.Helper()
	rows, err := db.Raw("SELECT date_time, direction, traffic, typeof(date_time), typeof(direction), typeof(traffic) FROM stats WHERE resource = ? AND tag = ? ORDER BY id", resource, tag).Rows()
	if err != nil {
		t.Fatalf("raw typeof query: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var dt, direction, traffic any
		var td, tdir, ttr string
		if err := rows.Scan(&dt, &direction, &traffic, &td, &tdir, &ttr); err != nil {
			t.Fatalf("scan raw typeof row: %v", err)
		}
		out = append(out, fmt.Sprintf("date=%v(%T,typeof=%s) direction=%v(%T,typeof=%s) traffic=%v(%T,typeof=%s)", dt, dt, td, direction, direction, tdir, traffic, traffic, ttr))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("raw typeof rows: %v", err)
	}
	return out
}

func statsWindowRawMatchedCount(t *testing.T, db *gorm.DB, resource, tag string, start, end int64) int64 {
	t.Helper()
	var count int64
	if err := db.Raw("SELECT COUNT(*) FROM stats WHERE resource = ? AND tag = ? AND date_time > ? AND date_time <= ?",
		resource, tag, start, end).Scan(&count).Error; err != nil {
		t.Fatalf("raw matched count: %v", err)
	}
	return count
}

func statsWindowTraceGetStats(t *testing.T, db *gorm.DB, resource, tag string, start, end int64) (any, error, int64, int) {
	t.Helper()
	oldLogger := db.Logger
	trace := &statsWindowTraceLogger{Interface: oldLogger}
	db.Logger = trace
	var got any
	var err error
	func() {
		defer func() { db.Logger = oldLogger }()
		got, err = (&StatsService{}).GetStats(resource, tag, 100, start, end)
	}()
	_, statsRows, totalQueries := trace.snapshot()
	return got, err, statsRows, totalQueries
}

func TestStatsWindowAggregateErrorClassification(t *testing.T) {
	rangeErr := &strconv.NumError{Func: "ParseInt", Num: "9223372036854775808", Err: strconv.ErrRange}
	got := statsWindowAggregateError(rangeErr)
	if got == nil || got.Error() != "traffic stats aggregate overflow" || !errors.Is(got, strconv.ErrRange) {
		t.Fatalf("range classification err=%v, want safe overflow preserving ErrRange", got)
	}
	syntaxErr := &strconv.NumError{Func: "ParseInt", Num: "1.5", Err: strconv.ErrSyntax}
	got = statsWindowAggregateError(syntaxErr)
	if got == nil || got.Error() != "invalid traffic stats aggregate result" || !errors.Is(got, strconv.ErrSyntax) {
		t.Fatalf("syntax classification err=%v, want safe invalid result preserving ErrSyntax", got)
	}
	raw := errors.New("server text mentions integer overflow and out of range")
	got = statsWindowAggregateError(raw)
	if got == nil || got.Error() != "traffic stats query failed" {
		t.Fatalf("untyped error classification err=%v, want fixed query failure without substring guessing", got)
	}
	if !errors.Is(got, raw) {
		t.Fatalf("untyped error classification lost cause: %v", got)
	}
	statsWindowAssertErrorSafe(t, "classification", got)
	t.Logf("STATS_WINDOW_ERROR_CLASSIFY range=true syntax=true untyped_text_not_guessed=true sanitized=true")
}

func TestStatsWindowAbnormalRowsDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		backend := statsWindowBackendName(t)
		db := statsWindowSetupBackend(t, 60)

		// Legal normalized layout: GORM bool and raw integer 0/1 are accepted.
		if backend == config.DBSQLite {
			statsWindowInsert(t, db, []model.Stats{{Resource: "user", Tag: "legalgorm", DateTime: 15001, Direction: true, Traffic: 7}})
			legalTypes := statsWindowRawTypes(t, db, "user", "legalgorm")
			if len(legalTypes) != 1 || !strings.Contains(legalTypes[0], "typeof=integer") {
				t.Fatalf("legal GORM sqlite types=%v, want integer", legalTypes)
			}
			statsWindowRawInsert(t, db, "user", "legalraw", int64(15001), int64(1), int64(7))
			statsWindowRawInsert(t, db, "user", "legalraw", int64(15002), int64(0), int64(3))
			rawTypes := statsWindowRawTypes(t, db, "user", "legalraw")
			for _, line := range rawTypes {
				if !strings.Contains(line, "typeof=integer") {
					t.Fatalf("legal raw sqlite types=%v, want all integer", rawTypes)
				}
			}
			gotLegal, errLegal, rowsLegal, _ := statsWindowTraceGetStats(t, db, "user", "legalraw", 15000, 15100)
			if errLegal != nil || gotLegal == nil || rowsLegal > 1 {
				t.Fatalf("legal raw integer layout err=%v rows=%d got=%v", errLegal, rowsLegal, gotLegal)
			}
			t.Logf("STATS_WINDOW_SQLITE_LEGAL_TYPES gorm=%v raw=%v accepted=true", legalTypes, rawTypes)
		}

		// NULL direction and NULL traffic are matched abnormal rows on both
		// SQLite and PostgreSQL; they must reject without silently counting.
		statsWindowInsert(t, db, []model.Stats{{Resource: "user", Tag: "null_dir", DateTime: 16001, Direction: true, Traffic: 5}})
		statsWindowRawInsertNullDirection(t, db, "user", "null_dir", 16002, 7)
		got, err, rows, totalQueries := statsWindowTraceGetStats(t, db, "user", "null_dir", 16000, 16100)
		if err == nil || got != nil || !errors.Is(err, errStatsInvalidAggregation) {
			t.Fatalf("%s NULL direction err=%v got=%v, want errStatsInvalidAggregation", backend, err, got)
		}
		statsWindowAssertErrorSafe(t, "NULL direction", err)
		if rows > 1 || totalQueries > 2 {
			t.Fatalf("%s NULL direction rows=%d totalQueries=%d, want bounded <=1/<=2", backend, rows, totalQueries)
		}
		t.Logf("STATS_WINDOW_NULL backend=%s null_direction_rejected=true err=%q rows_returned=%d total_queries=%d", backend, err.Error(), rows, totalQueries)

		statsWindowInsert(t, db, []model.Stats{{Resource: "user", Tag: "null_traffic", DateTime: 16001, Direction: true, Traffic: 5}})
		statsWindowRawInsertNullTraffic(t, db, "user", "null_traffic", 16002, true)
		got, err, rows, totalQueries = statsWindowTraceGetStats(t, db, "user", "null_traffic", 16000, 16100)
		if err == nil || got != nil || !errors.Is(err, errStatsInvalidAggregation) {
			t.Fatalf("%s NULL traffic err=%v got=%v, want errStatsInvalidAggregation", backend, err, got)
		}
		statsWindowAssertErrorSafe(t, "NULL traffic", err)
		if rows > 1 || totalQueries > 2 {
			t.Fatalf("%s NULL traffic rows=%d totalQueries=%d, want bounded <=1/<=2", backend, rows, totalQueries)
		}
		t.Logf("STATS_WINDOW_NULL backend=%s null_traffic_rejected=true err=%q rows_returned=%d total_queries=%d", backend, err.Error(), rows, totalQueries)

		if backend != config.DBSQLite {
			return
		}

		// SQLite REAL date_time inside the range creates many floating-point
		// buckets before the old post-scan check; narrow window has 1 bucket,
		// so the guard must collapse 400 abnormal rows into one bounded invalid
		// group and reject instead of returning unbounded floating groups.
		statsWindowSetBucketSeconds(t, db, 60)
		const realStart, realEnd = int64(20000), int64(20100)
		const realNumBuckets = 1
		for i := 0; i < 400; i++ {
			statsWindowRawInsert(t, db, "user", "realtime", float64(realStart)+0.5+float64(i)*0.2, int64(1), int64(1))
		}
		realTypes := statsWindowRawTypes(t, db, "user", "realtime")
		matched := statsWindowRawMatchedCount(t, db, "user", "realtime", realStart, realEnd)
		got, err, rows, totalQueries = statsWindowTraceGetStats(t, db, "user", "realtime", realStart, realEnd)
		t.Logf("STATS_WINDOW_SQLITE_DYNAMIC case=real_date matched=%d rows_returned=%d num_buckets=%d stats_queries_total=%d first_types=%s err=%v", matched, rows, realNumBuckets, totalQueries, realTypes[0], err)
		if rows > realNumBuckets {
			t.Errorf("SQLite REAL date_time stats query returned %d rows > numBuckets %d (unbounded floating groups)", rows, realNumBuckets)
		}
		if err == nil || got != nil || !errors.Is(err, errStatsInvalidAggregation) {
			t.Errorf("SQLite REAL date_time err=%v got=%v, want guarded errStatsInvalidAggregation", err, got)
		} else {
			statsWindowAssertErrorSafe(t, "SQLite REAL date_time", err)
		}

		// Abnormal direction integer 2 and text must not silently count in
		// either direction.
		statsWindowSetBucketSeconds(t, db, 60)
		for _, tc := range []struct {
			name     string
			tag      string
			abnormal any
			dateTime any
		}{
			{name: "dir_two", tag: "dir_two", abnormal: int64(2), dateTime: int64(30002)},
			{name: "dir_text", tag: "dir_text", abnormal: "not-a-bool", dateTime: int64(30002)},
		} {
			statsWindowRawInsert(t, db, "user", tc.tag, int64(30001), false, int64(5))
			statsWindowRawInsert(t, db, "user", tc.tag, tc.dateTime, tc.abnormal, int64(7))
			types := statsWindowRawTypes(t, db, "user", tc.tag)
			got, err, rows, totalQueries = statsWindowTraceGetStats(t, db, "user", tc.tag, 30000, 30100)
			t.Logf("STATS_WINDOW_SQLITE_DYNAMIC case=%s types=%v rows_returned=%d err=%v", tc.name, types, rows, err)
			if err == nil || got != nil || !errors.Is(err, errStatsInvalidAggregation) {
				t.Errorf("SQLite abnormal direction %s err=%v got=%v, want guarded errStatsInvalidAggregation", tc.name, err, got)
			} else {
				statsWindowAssertErrorSafe(t, "SQLite abnormal direction "+tc.name, err)
			}
			if rows > 1 || totalQueries > 2 {
				t.Errorf("SQLite abnormal direction %s rows=%d totalQueries=%d, want bounded <=1/<=2", tc.name, rows, totalQueries)
			}
		}

		// Invalid traffic text/REAL must not silently sum zero/float or be
		// dropped.
		for _, tc := range []struct {
			name    string
			tag     string
			traffic any
		}{
			{name: "traffic_text", tag: "traffic_text", traffic: "not-a-number"},
			{name: "traffic_real", tag: "traffic_real", traffic: 1.5},
		} {
			statsWindowRawInsert(t, db, "user", tc.tag, int64(31001), true, int64(5))
			statsWindowRawInsert(t, db, "user", tc.tag, int64(31002), true, tc.traffic)
			types := statsWindowRawTypes(t, db, "user", tc.tag)
			got, err, rows, totalQueries = statsWindowTraceGetStats(t, db, "user", tc.tag, 31000, 31100)
			t.Logf("STATS_WINDOW_SQLITE_DYNAMIC case=%s types=%v rows_returned=%d err=%v", tc.name, types, rows, err)
			if err == nil || got != nil || !errors.Is(err, errStatsInvalidAggregation) {
				t.Errorf("SQLite invalid traffic %s err=%v got=%v, want guarded errStatsInvalidAggregation", tc.name, err, got)
			} else {
				statsWindowAssertErrorSafe(t, "SQLite invalid traffic "+tc.name, err)
			}
			if rows > 1 || totalQueries > 2 {
				t.Errorf("SQLite invalid traffic %s rows=%d totalQueries=%d, want bounded <=1/<=2", tc.name, rows, totalQueries)
			}
		}

		// Abnormal rows outside the requested range must not pollute or fail
		// this window; only the valid in-range row is counted.
		statsWindowSetBucketSeconds(t, db, 60)
		statsWindowRawInsert(t, db, "user", "outside_dirty", int64(32001), int64(1), int64(9))
		statsWindowRawInsert(t, db, "user", "outside_dirty", float64(31999.5), int64(1), int64(999))
		statsWindowRawInsert(t, db, "user", "outside_dirty", float64(32200.5), int64(1), int64(888))
		statsWindowRawInsert(t, db, "user", "outside_dirty", int64(31999), int64(2), int64(777))
		statsWindowRawInsert(t, db, "user", "outside_dirty", int64(32201), int64(1), "not-a-number")
		statsWindowRawInsertNullDirection(t, db, "user", "outside_dirty", 31950, 666)
		statsWindowRawInsert(t, db, "user", "outside_dirty", "not-a-time", int64(1), int64(555))
		got, err, rows, totalQueries = statsWindowTraceGetStats(t, db, "user", "outside_dirty", 32000, 32100)
		if err != nil || got == nil {
			t.Fatalf("out-of-range abnormal rows polluted valid window: err=%v got=%v", err, got)
		}
		outRes := statsWindowDecode(t, got, "outside_dirty")
		if !reflect.DeepEqual(outRes.Stats, map[int64][]int64{0: {9, 0}}) {
			t.Fatalf("out-of-range abnormal rows result=%v, want only valid row {0:[9,0]}", outRes.Stats)
		}
		if rows > 1 || totalQueries > 2 {
			t.Fatalf("out-of-range query rows=%d totalQueries=%d, want bounded <=1/<=2", rows, totalQueries)
		}
		t.Logf("STATS_WINDOW_SQLITE_DYNAMIC case=outside_dirty valid_only=true rows_returned=%d total_queries=%d", rows, totalQueries)
	})
}
