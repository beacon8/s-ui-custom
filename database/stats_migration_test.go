package database_test

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func statsSQLiteEnv(t *testing.T) (string, string) {
	t.Helper()
	closeGlobalIfOpen()
	dir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	return dir, config.GetDBPath()
}

func prepareStatsMigrationDB(t *testing.T) (string, string) {
	t.Helper()
	dir, path := statsSQLiteEnv(t)
	if err := database.InitDB(path); err != nil {
		t.Fatalf("create base database: %v", err)
	}
	db := database.GetDB()
	if err := db.Create(&model.Client{Id: 42, Name: "stats-keep-client", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: 42, TotalUp: 555, TotalDown: 666, BaseUp: 444, BaseDown: 333, OnlineAt: 1700000009, Cycle: 3}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientIdempotency{ActorId: 4, IdemKey: "stats-keep-idem", RequestHash: "h", Kind: "batch", Result: `{"clientId":42}`, CreatedAt: 1700000004}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.TrafficCheckpoint{Instance: "stats-keep-cp", LastBatchID: 1700000000555555555, LastDigest: strings.Repeat("a", 64), UpdatedAt: 1700000000555555555}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "stats-keep-setting", Value: "keep-me"}).Error; err != nil {
		t.Fatal(err)
	}
	closeGlobalIfOpen()
	return dir, path
}

func openRawStatsSQLite(t *testing.T, path string) *gorm.DB {
	t.Helper()
	raw, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open raw sqlite %s: %v", path, err)
	}
	return raw
}

func insertStatsRaw(t *testing.T, raw *gorm.DB, rows ...model.Stats) {
	t.Helper()
	for _, row := range rows {
		direction := 0
		if row.Direction {
			direction = 1
		}
		if err := raw.Exec("INSERT INTO stats (id, resource, tag, date_time, direction, traffic) VALUES (?, ?, ?, ?, ?, ?)",
			row.Id, row.Resource, row.Tag, row.DateTime, direction, row.Traffic).Error; err != nil {
			t.Fatalf("insert raw stats %+v: %v", row, err)
		}
	}
}

func statsRowsSnapshot(t *testing.T, raw *gorm.DB) []string {
	t.Helper()
	var rows []struct{ V string }
	if err := raw.Raw(`SELECT quote(id)||'|'||quote(resource)||'|'||quote(tag)||'|'||quote(date_time)||'|'||quote(direction)||'|'||quote(traffic) AS v FROM stats ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatalf("snapshot stats: %v", err)
	}
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = rows[i].V
	}
	return out
}

func rawStatsBuckets(t *testing.T, raw *gorm.DB) map[string]struct {
	ID      uint64
	Traffic int64
} {
	t.Helper()
	var rows []model.Stats
	if err := raw.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("read stats: %v", err)
	}
	out := make(map[string]struct {
		ID      uint64
		Traffic int64
	}, len(rows))
	for _, row := range rows {
		key := fmt.Sprintf("%s|%s|%d|%t", row.Resource, row.Tag, row.DateTime, row.Direction)
		if _, exists := out[key]; exists {
			t.Fatalf("duplicate bucket survived migration: %s", key)
		}
		out[key] = struct {
			ID      uint64
			Traffic int64
		}{row.Id, row.Traffic}
	}
	return out
}

func captureInitDBQueries(t *testing.T, path string) ([]string, error) {
	t.Helper()
	closeGlobalIfOpen()
	var queries []string
	database.StatsMigrationQueryHook = func(query string) { queries = append(queries, query) }
	defer func() { database.StatsMigrationQueryHook = nil }()
	err := database.InitDB(path)
	return queries, err
}

var forbiddenStatsSQL = regexp.MustCompile(`(?is)\bfrom\s+"?stats"?\b|\bdelete\s+from\s+"?stats"?\b|\binsert\s+into\s+"?stats"?\b|\bupdate\s+"?stats"?\b|\bgroup\s+by\b|\bsum\s*\(`)

func assertNoStatsHistorySQL(t *testing.T, queries []string) {
	t.Helper()
	for _, query := range queries {
		if forbiddenStatsSQL.MatchString(query) {
			t.Fatalf("startup executed historical stats SQL: %q (all=%v)", query, queries)
		}
	}
}

func assertHasStatsHistorySQL(t *testing.T, queries []string, wantDelete bool) {
	t.Helper()
	foundGroup := false
	foundDelete := false
	foundInsert := false
	for _, query := range queries {
		lower := strings.ToLower(query)
		if strings.Contains(lower, "group by resource, tag, date_time, direction") {
			foundGroup = true
		}
		if strings.Contains(lower, "delete from stats") {
			foundDelete = true
		}
		if strings.Contains(lower, "insert into stats") {
			foundInsert = true
		}
	}
	if !foundGroup {
		t.Fatalf("old-index migration did not capture duplicate GROUP BY SQL: %v", queries)
	}
	if wantDelete && (!foundDelete || !foundInsert) {
		t.Fatalf("old-index migration did not capture rewrite SQL: delete=%v insert=%v queries=%v", foundDelete, foundInsert, queries)
	}
}

func assertStatsIndexValid(t *testing.T, raw *gorm.DB) {
	t.Helper()
	var ddl string
	if err := raw.Raw(`SELECT sql FROM sqlite_master WHERE type='index' AND name='idx_stats_bucket'`).Scan(&ddl).Error; err != nil {
		t.Fatal(err)
	}
	upper := strings.ToUpper(ddl)
	if !strings.Contains(upper, "CREATE UNIQUE INDEX") || !strings.Contains(upper, "RESOURCE") || !strings.Contains(upper, "TAG") || !strings.Contains(upper, "DATE_TIME") || !strings.Contains(upper, "DIRECTION") {
		t.Fatalf("idx_stats_bucket DDL not complete unique key: %q", ddl)
	}
	var unique, partial int
	if err := raw.Raw(`SELECT "unique", partial FROM pragma_index_list('stats') WHERE name='idx_stats_bucket'`).Row().Scan(&unique, &partial); err != nil {
		t.Fatalf("index_list: %v", err)
	}
	if unique != 1 || partial != 0 {
		t.Fatalf("idx_stats_bucket unique=%d partial=%d, want 1/0", unique, partial)
	}
}

func snapshotStatsProtectedRows(t *testing.T, raw *gorm.DB) []string {
	t.Helper()
	var rows []struct{ V string }
	query := `SELECT 'usage:'||quote(client_id)||'|'||quote(total_up)||'|'||quote(total_down)||'|'||quote(base_up)||'|'||quote(base_down)||'|'||quote(online_at)||'|'||quote(cycle) AS v FROM client_usage WHERE client_id=42
		UNION ALL SELECT 'idem:'||quote(actor_id)||'|'||quote(idem_key)||'|'||quote(created_at) FROM client_idempotencies WHERE idem_key='stats-keep-idem'
		UNION ALL SELECT 'cp:'||quote(instance)||'|'||quote(last_batch_id)||'|'||quote(last_digest) FROM traffic_checkpoints WHERE instance='stats-keep-cp'
		UNION ALL SELECT 'setting:'||quote(key)||'|'||quote(value) FROM settings WHERE key='stats-keep-setting'`
	if err := raw.Raw(query).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = rows[i].V
	}
	return out
}

func TestStatsStartupSkipsFullDedupAfterMigrationAndOnValidIndex(t *testing.T) {
	_, path := prepareStatsMigrationDB(t)
	raw := openRawStatsSQLite(t, path)
	if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Exec("DELETE FROM stats").Error; err != nil {
		t.Fatal(err)
	}
	insertStatsRaw(t, raw,
		model.Stats{Id: 10, Resource: "user", Tag: "alice", DateTime: 100, Direction: true, Traffic: 5},
		model.Stats{Id: 25, Resource: "user", Tag: "alice", DateTime: 100, Direction: true, Traffic: 7},
		model.Stats{Id: 4, Resource: "user", Tag: "alice", DateTime: 100, Direction: true, Traffic: 11},
		model.Stats{Id: 3000, Resource: "user", Tag: "alice", DateTime: 100, Direction: true, Traffic: 2},
		model.Stats{Id: 30, Resource: "user", Tag: "alice", DateTime: 100, Direction: false, Traffic: 9},
		model.Stats{Id: 2, Resource: "user", Tag: "alice", DateTime: 100, Direction: false, Traffic: 4},
		model.Stats{Id: 40, Resource: "user", Tag: "alice", DateTime: 101, Direction: true, Traffic: 8},
		model.Stats{Id: 50, Resource: "node", Tag: "alice", DateTime: 100, Direction: true, Traffic: 6},
		model.Stats{Id: 60, Resource: "node", Tag: "alice", DateTime: 100, Direction: true, Traffic: 1},
		model.Stats{Id: 70, Resource: "user", Tag: "bob", DateTime: 100, Direction: true, Traffic: 12},
	)
	protectedBefore := snapshotStatsProtectedRows(t, raw)
	closeGormTest(raw)

	queries, err := captureInitDBQueries(t, path)
	if err != nil {
		t.Fatalf("first InitDB old stats migration: %v", err)
	}
	assertHasStatsHistorySQL(t, queries, true)
	raw = openRawStatsSQLite(t, path)
	assertStatsIndexValid(t, raw)
	got := rawStatsBuckets(t, raw)
	wants := map[string]struct {
		ID      uint64
		Traffic int64
	}{
		"user|alice|100|true":  {4, 25},
		"user|alice|100|false": {2, 13},
		"user|alice|101|true":  {40, 8},
		"node|alice|100|true":  {50, 7},
		"user|bob|100|true":    {70, 12},
	}
	if len(got) != len(wants) {
		t.Fatalf("migrated buckets = %+v, want %+v", got, wants)
	}
	for key, want := range wants {
		if got[key] != want {
			t.Fatalf("bucket %s = %+v, want %+v", key, got[key], want)
		}
	}
	if err := raw.Exec("INSERT INTO stats (resource, tag, date_time, direction, traffic) VALUES ('user','alice',100,1,1)").Error; err == nil {
		t.Fatal("unique stats bucket accepted duplicate after migration")
	}
	if after := snapshotStatsProtectedRows(t, raw); strings.Join(after, "\n") != strings.Join(protectedBefore, "\n") {
		t.Fatalf("stats migration changed protected rows:\nbefore=%v\nafter=%v", protectedBefore, after)
	}
	var seqBefore int64
	if err := raw.Raw("SELECT seq FROM sqlite_sequence WHERE name='stats'").Scan(&seqBefore).Error; err != nil {
		t.Fatal(err)
	}
	if seqBefore < 3000 {
		t.Fatalf("stats sequence regressed: %d < 3000", seqBefore)
	}
	probe := model.Stats{Resource: "user", Tag: "probe", DateTime: 1, Direction: true, Traffic: 1}
	if err := raw.Create(&probe).Error; err != nil {
		t.Fatalf("insert after stats migration: %v", err)
	}
	if probe.Id <= 3000 {
		t.Fatalf("stats auto id reused old max: %d", probe.Id)
	}
	if err := raw.Delete(&probe).Error; err != nil {
		t.Fatal(err)
	}
	rowsAfterFirst := statsRowsSnapshot(t, raw)
	closeGormTest(raw)

	for reopen := 0; reopen < 2; reopen++ {
		queries, err = captureInitDBQueries(t, path)
		if err != nil {
			t.Fatalf("reopen %d InitDB: %v", reopen+1, err)
		}
		if len(queries) == 0 {
			t.Fatalf("reopen %d captured no stats metadata SQL", reopen+1)
		}
		assertNoStatsHistorySQL(t, queries)
		raw = openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(rowsAfterFirst, "\n") {
			t.Fatalf("reopen %d changed stats rows:\nbefore=%v\nafter=%v", reopen+1, rowsAfterFirst, got)
		}
		closeGormTest(raw)
	}
}

func TestStatsMigrationOldNoIndexNoDuplicatesAndNewDB(t *testing.T) {
	t.Run("old-no-index-no-duplicates", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		insertStatsRaw(t, raw,
			model.Stats{Id: 7, Resource: "user", Tag: "a", DateTime: 1, Direction: true, Traffic: 10},
			model.Stats{Id: 9, Resource: "user", Tag: "b", DateTime: 1, Direction: true, Traffic: 20},
		)
		before := statsRowsSnapshot(t, raw)
		closeGormTest(raw)
		queries, err := captureInitDBQueries(t, path)
		if err != nil {
			t.Fatal(err)
		}
		assertHasStatsHistorySQL(t, queries, false)
		for _, query := range queries {
			lower := strings.ToLower(query)
			if strings.Contains(lower, "delete from stats") || strings.Contains(lower, "insert into stats") {
				t.Fatalf("no-duplicate old DB was rewritten: %v", queries)
			}
		}
		raw = openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
			t.Fatalf("no-duplicate rows changed: before=%v after=%v", before, got)
		}
		closeGormTest(raw)
		for reopen := 0; reopen < 2; reopen++ {
			queries, err = captureInitDBQueries(t, path)
			if err != nil {
				t.Fatal(err)
			}
			if len(queries) == 0 {
				t.Fatalf("reopen %d captured no metadata SQL", reopen+1)
			}
			assertNoStatsHistorySQL(t, queries)
		}
	})

	t.Run("fresh-database", func(t *testing.T) {
		_, path := statsSQLiteEnv(t)
		queries, err := captureInitDBQueries(t, path)
		if err != nil {
			t.Fatal(err)
		}
		for _, query := range queries {
			if forbiddenStatsSQL.MatchString(query) {
				t.Fatalf("fresh InitDB scanned stats rows: %q", query)
			}
		}
		raw := openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		closeGormTest(raw)
		for reopen := 0; reopen < 2; reopen++ {
			queries, err = captureInitDBQueries(t, path)
			if err != nil {
				t.Fatal(err)
			}
			assertNoStatsHistorySQL(t, queries)
		}
	})
}

func TestStatsMigrationRejectsFakeOrMismatchedIndexWithoutMutation(t *testing.T) {
	type indexCase struct {
		name      string
		rows      []model.Stats
		setup     func(t *testing.T, raw *gorm.DB)
		wantError string
	}
	dupRows := []model.Stats{
		{Id: 11, Resource: "user", Tag: "fake", DateTime: 100, Direction: false, Traffic: 5},
		{Id: 19, Resource: "user", Tag: "fake", DateTime: 100, Direction: false, Traffic: 7},
		{Id: 12, Resource: "user", Tag: "fake", DateTime: 100, Direction: true, Traffic: 3},
	}
	cases := []indexCase{
		{
			name: "non-unique-same-name",
			rows: dupRows,
			setup: func(t *testing.T, raw *gorm.DB) {
				if err := raw.Exec("CREATE INDEX idx_stats_bucket ON stats(resource, tag, date_time, direction)").Error; err != nil {
					t.Fatal(err)
				}
			},
			wantError: "stats migration",
		},
		{
			name: "partial-unique-same-name",
			rows: dupRows,
			setup: func(t *testing.T, raw *gorm.DB) {
				if err := raw.Exec("CREATE UNIQUE INDEX idx_stats_bucket ON stats(resource, tag, date_time, direction) WHERE direction = 1").Error; err != nil {
					t.Fatal(err)
				}
			},
			wantError: "stats migration",
		},
		{
			name: "wrong-columns-same-name",
			rows: []model.Stats{
				{Id: 11, Resource: "user", Tag: "fake", DateTime: 100, Direction: false, Traffic: 5},
				{Id: 12, Resource: "user", Tag: "fake", DateTime: 101, Direction: false, Traffic: 7},
			},
			setup: func(t *testing.T, raw *gorm.DB) {
				if err := raw.Exec("CREATE UNIQUE INDEX idx_stats_bucket ON stats(resource, tag, date_time)").Error; err != nil {
					t.Fatal(err)
				}
			},
			wantError: "stats migration",
		},
		{
			name: "case-insensitive-collation-same-name",
			rows: []model.Stats{
				{Id: 11, Resource: "User", Tag: "fake-a", DateTime: 100, Direction: false, Traffic: 5},
				{Id: 12, Resource: "user", Tag: "fake-b", DateTime: 100, Direction: false, Traffic: 7},
			},
			setup: func(t *testing.T, raw *gorm.DB) {
				if err := raw.Exec("CREATE UNIQUE INDEX idx_stats_bucket ON stats(resource COLLATE NOCASE, tag, date_time, direction)").Error; err != nil {
					t.Fatal(err)
				}
			},
			wantError: "stats migration",
		},
		{
			name: "same-name-index-on-other-table",
			rows: dupRows,
			setup: func(t *testing.T, raw *gorm.DB) {
				if err := raw.Exec("CREATE TABLE other_table (id INTEGER PRIMARY KEY)").Error; err != nil {
					t.Fatal(err)
				}
				if err := raw.Exec("CREATE UNIQUE INDEX idx_stats_bucket ON other_table(id)").Error; err != nil {
					t.Fatal(err)
				}
			},
			wantError: "stats migration",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, path := prepareStatsMigrationDB(t)
			raw := openRawStatsSQLite(t, path)
			if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
				t.Fatal(err)
			}
			if err := raw.Exec("DELETE FROM stats").Error; err != nil {
				t.Fatal(err)
			}
			insertStatsRaw(t, raw, tc.rows...)
			tc.setup(t, raw)
			before := statsRowsSnapshot(t, raw)
			var ddlBefore string
			if err := raw.Raw("SELECT COALESCE(group_concat(sql, ';'), '') FROM sqlite_master WHERE type='index' AND name='idx_stats_bucket'").Scan(&ddlBefore).Error; err != nil {
				t.Fatal(err)
			}
			closeGormTest(raw)
			queries, err := captureInitDBQueries(t, path)
			if err == nil {
				t.Fatalf("InitDB accepted %s index: queries=%v", tc.name, queries)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("%s InitDB err = %v, want %q", tc.name, err, tc.wantError)
			}
			for _, query := range queries {
				lower := strings.ToLower(query)
				if strings.Contains(lower, "delete from stats") || strings.Contains(lower, "insert into stats") || strings.Contains(lower, "group by resource, tag, date_time, direction") {
					t.Fatalf("%s performed stats rewrite before rejecting index: %v", tc.name, queries)
				}
			}
			raw = openRawStatsSQLite(t, path)
			if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
				t.Fatalf("%s changed stats before rejecting index:\nbefore=%v\nafter=%v", tc.name, before, got)
			}
			var ddlAfter string
			if err := raw.Raw("SELECT COALESCE(group_concat(sql, ';'), '') FROM sqlite_master WHERE type='index' AND name='idx_stats_bucket'").Scan(&ddlAfter).Error; err != nil {
				t.Fatal(err)
			}
			if ddlAfter != ddlBefore {
				t.Fatalf("%s modified existing index structure:\nbefore=%q\nafter=%q", tc.name, ddlBefore, ddlAfter)
			}
			if tc.name == "non-unique-same-name" {
				// Fix the fake structure explicitly; retry must succeed.
				if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
					t.Fatal(err)
				}
				closeGormTest(raw)
				if _, err := captureInitDBQueries(t, path); err != nil {
					t.Fatalf("retry after explicit index fix: %v", err)
				}
				raw = openRawStatsSQLite(t, path)
				assertStatsIndexValid(t, raw)
				got := rawStatsBuckets(t, raw)
				if len(got) != 2 || got["user|fake|100|false"].Traffic != 12 || got["user|fake|100|false"].ID != 11 {
					t.Fatalf("retry migration result = %+v", got)
				}
			}
			closeGormTest(raw)
		})
	}

	t.Run("equivalent-different-name-unique-index-skips-scan", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		insertStatsRaw(t, raw,
			model.Stats{Id: 1, Resource: "user", Tag: "a", DateTime: 1, Direction: true, Traffic: 10},
			model.Stats{Id: 2, Resource: "user", Tag: "b", DateTime: 1, Direction: true, Traffic: 20},
		)
		if err := raw.Exec("CREATE UNIQUE INDEX custom_stats_bucket ON stats(resource, tag, date_time, direction)").Error; err != nil {
			t.Fatal(err)
		}
		before := statsRowsSnapshot(t, raw)
		closeGormTest(raw)
		queries, err := captureInitDBQueries(t, path)
		if err != nil {
			t.Fatal(err)
		}
		assertNoStatsHistorySQL(t, queries)
		raw = openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
			t.Fatalf("equivalent unique index startup changed stats: before=%v after=%v", before, got)
		}
		closeGormTest(raw)
	})
}

func TestStatsMigrationRejectsNullCorruptOverflowAndRollsBack(t *testing.T) {
	t.Run("null-value-duplicate-group", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("INSERT INTO stats (id, resource, tag, date_time, direction, traffic) VALUES (1, NULL, 'a', 1, 1, 10)").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("INSERT INTO stats (id, resource, tag, date_time, direction, traffic) VALUES (2, NULL, 'a', 1, 1, 20)").Error; err != nil {
			t.Fatal(err)
		}
		before := statsRowsSnapshot(t, raw)
		closeGormTest(raw)
		queries, err := captureInitDBQueries(t, path)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "null") {
			t.Fatalf("NULL old stats migration err=%v queries=%v", err, queries)
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
			t.Fatalf("NULL rejection changed stats: before=%v after=%v", before, got)
		}
		raw.Exec("UPDATE stats SET resource='user' WHERE resource IS NULL")
		closeGormTest(raw)
		if _, err := captureInitDBQueries(t, path); err != nil {
			t.Fatalf("retry after NULL fix: %v", err)
		}
		raw = openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		if got := rawStatsBuckets(t, raw); got["user|a|1|true"].ID != 1 || got["user|a|1|true"].Traffic != 30 {
			t.Fatalf("retry merged NULL group incorrectly: %+v", got)
		}
		closeGormTest(raw)
	})

	t.Run("int64-traffic-overflow", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		insertStatsRaw(t, raw,
			model.Stats{Id: 1, Resource: "user", Tag: "overflow", DateTime: 1, Direction: true, Traffic: math.MaxInt64},
			model.Stats{Id: 2, Resource: "user", Tag: "overflow", DateTime: 1, Direction: true, Traffic: 1},
		)
		before := statsRowsSnapshot(t, raw)
		closeGormTest(raw)
		_, err := captureInitDBQueries(t, path)
		if err == nil {
			t.Fatal("overflowing duplicate traffic merge succeeded")
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
			t.Fatalf("overflow failure changed stats: before=%v after=%v", before, got)
		}
		var indexCount int
		raw.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_stats_bucket'").Scan(&indexCount)
		if indexCount != 0 {
			t.Fatal("overflow failure created idx_stats_bucket")
		}
		raw.Exec("UPDATE stats SET traffic = 0 WHERE id = 2")
		closeGormTest(raw)
		if _, err := captureInitDBQueries(t, path); err != nil {
			t.Fatalf("retry after overflow fix: %v", err)
		}
		raw = openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		if got := rawStatsBuckets(t, raw); got["user|overflow|1|true"].Traffic != math.MaxInt64 {
			t.Fatalf("retry overflow merge traffic = %+v", got["user|overflow|1|true"])
		}
		closeGormTest(raw)
	})

	t.Run("corrupt-extra-column-and-wrong-type", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("ALTER TABLE stats ADD COLUMN extra TEXT DEFAULT 'keep-extra'").Error; err != nil {
			t.Fatal(err)
		}
		insertStatsRaw(t, raw,
			model.Stats{Id: 1, Resource: "user", Tag: "extra", DateTime: 1, Direction: true, Traffic: 3},
			model.Stats{Id: 2, Resource: "user", Tag: "extra", DateTime: 1, Direction: true, Traffic: 4},
		)
		before := statsRowsSnapshot(t, raw)
		closeGormTest(raw)
		_, err := captureInitDBQueries(t, path)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "column") {
			t.Fatalf("extra-column stats migration err=%v", err)
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
			t.Fatalf("extra-column rejection changed stats: before=%v after=%v", before, got)
		}
		closeGormTest(raw)
	})

	t.Run("wrong-type-rejected", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("INSERT INTO stats (id, resource, tag, date_time, direction, traffic) VALUES (1, 'user', 'bad', 1, 1, 'not-int')").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("INSERT INTO stats (id, resource, tag, date_time, direction, traffic) VALUES (2, 'user', 'bad', 1, 1, 5)").Error; err != nil {
			t.Fatal(err)
		}
		before := statsRowsSnapshot(t, raw)
		closeGormTest(raw)
		_, err := captureInitDBQueries(t, path)
		if err == nil {
			t.Fatal("wrong-type stats migration accepted")
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
			t.Fatalf("wrong-type rejection changed stats: before=%v after=%v", before, got)
		}
		closeGormTest(raw)
	})

	t.Run("trigger-failure-rolls-back-and-retries", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		insertStatsRaw(t, raw,
			model.Stats{Id: 10, Resource: "user", Tag: "tx", DateTime: 1, Direction: true, Traffic: 5},
			model.Stats{Id: 20, Resource: "user", Tag: "tx", DateTime: 1, Direction: true, Traffic: 7},
		)
		if err := raw.Exec("CREATE TRIGGER fail_stats_insert BEFORE INSERT ON stats BEGIN SELECT RAISE(ABORT, 'injected stats insert failure'); END").Error; err != nil {
			t.Fatal(err)
		}
		before := statsRowsSnapshot(t, raw)
		var seqBefore int64
		raw.Raw("SELECT seq FROM sqlite_sequence WHERE name='stats'").Scan(&seqBefore)
		closeGormTest(raw)
		_, err := captureInitDBQueries(t, path)
		if err == nil || !strings.Contains(err.Error(), "injected stats insert failure") {
			t.Fatalf("trigger failure InitDB err=%v", err)
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(before, "\n") {
			t.Fatalf("failed dedup transaction did not roll back stats:\nbefore=%v\nafter=%v", before, got)
		}
		var seqAfter int64
		raw.Raw("SELECT seq FROM sqlite_sequence WHERE name='stats'").Scan(&seqAfter)
		if seqAfter != seqBefore {
			t.Fatalf("failed dedup changed stats sequence: before=%d after=%d", seqBefore, seqAfter)
		}
		var indexCount int
		raw.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_stats_bucket'").Scan(&indexCount)
		if indexCount != 0 {
			t.Fatal("failed dedup created index")
		}
		if err := raw.Exec("DROP TRIGGER fail_stats_insert").Error; err != nil {
			t.Fatal(err)
		}
		closeGormTest(raw)
		if _, err := captureInitDBQueries(t, path); err != nil {
			t.Fatalf("retry after trigger removal: %v", err)
		}
		raw = openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		if got := rawStatsBuckets(t, raw); got["user|tx|1|true"].ID != 10 || got["user|tx|1|true"].Traffic != 12 {
			t.Fatalf("retry merge result = %+v", got)
		}
		closeGormTest(raw)
	})
}
