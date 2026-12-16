package database_test

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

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

func createRawCustomStatsDB(t *testing.T, tableDDL string, inserts ...string) (string, string) {
	t.Helper()
	_, path := statsSQLiteEnv(t)
	raw := openRawStatsSQLite(t, path)
	if err := raw.Exec(tableDDL).Error; err != nil {
		t.Fatalf("create custom stats table: %v", err)
	}
	for _, stmt := range inserts {
		if err := raw.Exec(stmt).Error; err != nil {
			t.Fatalf("insert custom stats row %q: %v", stmt, err)
		}
	}
	closeGormTest(raw)
	return filepath.Dir(path), path
}

func snapshotUserSchemaObjects(t *testing.T, raw *gorm.DB) []string {
	t.Helper()
	var rows []struct{ V string }
	if err := raw.Raw(`SELECT type||'|'||name||'|'||tbl_name||'|'||COALESCE(sql,'') AS v FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`).Scan(&rows).Error; err != nil {
		t.Fatalf("snapshot sqlite schema: %v", err)
	}
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = rows[i].V
	}
	return out
}

func assertIndexKeyCollationsBinary(t *testing.T, raw *gorm.DB, indexName string) {
	t.Helper()
	var rows []struct {
		Name string
		Coll string
	}
	if err := raw.Raw(`SELECT name, coll FROM pragma_index_xinfo(?) WHERE key = 1 ORDER BY seqno`, indexName).Scan(&rows).Error; err != nil {
		t.Fatalf("index_xinfo %s: %v", indexName, err)
	}
	if len(rows) != 4 {
		t.Fatalf("index %s key columns = %+v", indexName, rows)
	}
	for _, row := range rows {
		if !strings.EqualFold(row.Coll, "BINARY") {
			t.Fatalf("index %s column %s collation=%q, want BINARY", indexName, row.Name, row.Coll)
		}
	}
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

func seedStatsScaleRowsSQLite(t *testing.T, raw *gorm.DB, total, duplicateGroups int) {
	t.Helper()
	if duplicateGroups < 0 || duplicateGroups > total {
		t.Fatal("invalid duplicateGroups")
	}
	unique := total - duplicateGroups
	const batch = 500
	if err := raw.Transaction(func(tx *gorm.DB) error {
		for start := 0; start < total; start += batch {
			end := start + batch
			if end > total {
				end = total
			}
			var sb strings.Builder
			sb.WriteString("INSERT INTO stats (id, resource, tag, date_time, direction, traffic) VALUES ")
			args := make([]any, 0, (end-start)*6)
			for i := start; i < end; i++ {
				if i > start {
					sb.WriteByte(',')
				}
				sb.WriteString("(?,?,?,?,?,?)")
				keyIndex := i
				traffic := 1
				if i >= unique {
					keyIndex = i - unique
					traffic = 2
				}
				args = append(args, i+1, "user", fmt.Sprintf("tag-%06d", keyIndex), int64(keyIndex), 1, traffic)
			}
			if err := tx.Exec(sb.String(), args...).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sqlite scale stats: %v", err)
	}
}

func logSQLiteQueryPlan(t *testing.T, raw *gorm.DB, label, query string) {
	t.Helper()
	var rows []struct {
		Detail string
	}
	if err := raw.Raw("EXPLAIN QUERY PLAN " + query).Scan(&rows).Error; err != nil {
		t.Fatalf("explain %s: %v", label, err)
	}
	parts := make([]string, 0, len(rows))
	for _, row := range rows {
		parts = append(parts, row.Detail)
	}
	t.Logf("PLAN %s: %s", label, strings.Join(parts, " | "))
}

func TestStatsStartupScaleMetrics(t *testing.T) {
	if os.Getenv("SUI_STATS_SCALE_TEST") != "1" {
		t.Skip("SUI_STATS_SCALE_TEST is not set")
	}
	const total = 100000
	const duplicateGroups = 200

	t.Run("sqlite-valid-index", func(t *testing.T) {
		_, path := statsSQLiteEnv(t)
		if err := database.InitDB(path); err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		seedStatsScaleRowsSQLite(t, raw, total, 0)
		var count int64
		raw.Model(&model.Stats{}).Count(&count)
		if count != total {
			t.Fatalf("seeded sqlite rows=%d", count)
		}
		logSQLiteQueryPlan(t, raw, "historical-dedup-query-with-valid-index", "SELECT COUNT(*) FROM (SELECT 1 FROM stats GROUP BY resource, tag, date_time, direction HAVING COUNT(*) > 1)")
		raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		var pages, pageSize, freePages int64
		raw.Raw("PRAGMA page_count").Scan(&pages)
		raw.Raw("PRAGMA page_size").Scan(&pageSize)
		raw.Raw("PRAGMA freelist_count").Scan(&freePages)
		closeGormTest(raw)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("SQLITE-VALID rows=%d db_bytes=%d pages=%d page_size=%d freelist=%d", total, info.Size(), pages, pageSize, freePages)
		// First InitDB after close is the cold startup; the next two are warm
		// starts on the same valid index/database.
		var durations []time.Duration
		var lastQueries []string
		for run := 1; run <= 3; run++ {
			closeGlobalIfOpen()
			var measured []string
			database.StatsMigrationQueryHook = func(q string) { measured = append(measured, q) }
			begin := time.Now()
			err = database.InitDB(path)
			elapsed := time.Since(begin)
			database.StatsMigrationQueryHook = nil
			if err != nil {
				t.Fatalf("sqlite valid timed startup %d: %v", run, err)
			}
			assertNoStatsHistorySQL(t, measured)
			durations = append(durations, elapsed)
			lastQueries = measured
		}
		if len(lastQueries) == 0 {
			t.Fatal("sqlite valid startup captured no metadata SQL")
		}
		raw = openRawStatsSQLite(t, path)
		raw.Model(&model.Stats{}).Count(&count)
		if count != total {
			t.Fatalf("sqlite valid startup changed rows=%d", count)
		}
		closeGormTest(raw)
		t.Logf("SQLITE-VALID measured_ms cold=%d warm1=%d warm2=%d no_stats_history_sql=true", durations[0].Milliseconds(), durations[1].Milliseconds(), durations[2].Milliseconds())
		closeGlobalIfOpen()
	})

	t.Run("sqlite-old-index-migration-once", func(t *testing.T) {
		_, path := statsSQLiteEnv(t)
		if err := database.InitDB(path); err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		seedStatsScaleRowsSQLite(t, raw, total, duplicateGroups)
		logSQLiteQueryPlan(t, raw, "historical-dedup-query-old-no-index", "SELECT COUNT(*) FROM (SELECT 1 FROM stats GROUP BY resource, tag, date_time, direction HAVING COUNT(*) > 1)")
		closeGormTest(raw)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("SQLITE-OLD-MIGRATION rows=%d dup_groups=%d db_bytes_before=%d", total, duplicateGroups, info.Size())
		closeGlobalIfOpen()
		var queries []string
		database.StatsMigrationQueryHook = func(q string) { queries = append(queries, q) }
		start := time.Now()
		err = database.InitDB(path)
		migrationElapsed := time.Since(start)
		database.StatsMigrationQueryHook = nil
		if err != nil {
			t.Fatalf("sqlite old migration startup: %v", err)
		}
		assertHasStatsHistorySQL(t, queries, true)
		raw = openRawStatsSQLite(t, path)
		var count int64
		raw.Model(&model.Stats{}).Count(&count)
		if count != total-duplicateGroups {
			t.Fatalf("sqlite migrated rows=%d, want %d", count, total-duplicateGroups)
		}
		assertStatsIndexValid(t, raw)
		logSQLiteQueryPlan(t, raw, "historical-dedup-query-after-index", "SELECT COUNT(*) FROM (SELECT 1 FROM stats GROUP BY resource, tag, date_time, direction HAVING COUNT(*) > 1)")
		closeGormTest(raw)
		info, err = os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("SQLITE-OLD-MIGRATION rows=%d rows_after=%d db_bytes_after=%d cold_migration_ms=%d", total, count, info.Size(), migrationElapsed.Milliseconds())
		for run := 1; run <= 2; run++ {
			closeGlobalIfOpen()
			queries, err = captureInitDBQueries(t, path)
			if err != nil {
				t.Fatalf("sqlite old warm %d: %v", run, err)
			}
			assertNoStatsHistorySQL(t, queries)
		}
		t.Logf("SQLITE-OLD-MIGRATION warm_startups=2 no_stats_history_sql=true")
		closeGlobalIfOpen()
	})

	t.Run("postgres-valid-index", func(t *testing.T) {
		closeGlobalIfOpen()
		dsn := newTestPostgres(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		rows := make([]model.Stats, 0, total)
		for i := 0; i < total; i++ {
			rows = append(rows, model.Stats{Resource: "user", Tag: fmt.Sprintf("tag-%06d", i), DateTime: int64(i), Direction: true, Traffic: 1})
		}
		if err := db.CreateInBatches(&rows, 2000).Error; err != nil {
			t.Fatalf("seed pg scale stats: %v", err)
		}
		var count, dbBytes int64
		db.Model(&model.Stats{}).Count(&count)
		if err := db.Raw("SELECT pg_database_size(current_database())").Scan(&dbBytes).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Logf("PG-VALID rows=%d db_bytes=%d", count, dbBytes)
		var durations []time.Duration
		for run := 1; run <= 3; run++ {
			closeGlobalIfOpen()
			var queries []string
			database.StatsMigrationQueryHook = func(q string) { queries = append(queries, q) }
			start := time.Now()
			err := database.InitDB(config.GetDBPath())
			elapsed := time.Since(start)
			database.StatsMigrationQueryHook = nil
			if err != nil {
				t.Fatalf("pg startup %d: %v", run, err)
			}
			if len(queries) != 0 {
				t.Fatalf("pg startup unexpectedly called SQLite stats migration SQL: %v", queries)
			}
			durations = append(durations, elapsed)
		}
		db = database.GetDB()
		db.Model(&model.Stats{}).Count(&count)
		if count != total {
			t.Fatalf("pg startup changed rows=%d", count)
		}
		t.Logf("PG-VALID measured_ms cold=%d warm1=%d warm2=%d sqlite_stats_sql_calls=0", durations[0].Milliseconds(), durations[1].Milliseconds(), durations[2].Milliseconds())
		closeGlobalIfOpen()
	})
}

func TestStatsMigrationRejectsDangerousColumnCollations(t *testing.T) {
	cases := []struct {
		name      string
		ddl       string
		inserts   []string
		wantTerms []string
	}{
		{
			name: "tag-nocase",
			ddl:  "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT COLLATE NOCASE, date_time INTEGER, direction NUMERIC, traffic INTEGER)",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','Alice',100,1,30)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (3,'user','alice',100,1,40)",
			},
			wantTerms: []string{"collation", "nocase"},
		},
		{
			name: "resource-nocase",
			ddl:  "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT COLLATE NOCASE, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'User','Alice',100,1,30)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (3,'USER','Alice',100,1,40)",
			},
			wantTerms: []string{"collation", "nocase"},
		},
		{
			name: "tag-rtrim",
			ddl:  "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT COLLATE RTRIM, date_time INTEGER, direction NUMERIC, traffic INTEGER)",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','Alice ',100,1,30)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (3,'user','Alice  ',100,1,40)",
			},
			wantTerms: []string{"collation", "rtrim"},
		},
		{
			name: "resource-rtrim",
			ddl:  "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT COLLATE RTRIM, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user ','Alice',100,1,30)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (3,'user  ','Alice',100,1,40)",
			},
			wantTerms: []string{"collation", "rtrim"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, path := createRawCustomStatsDB(t, tc.ddl, tc.inserts...)
			raw := openRawStatsSQLite(t, path)
			beforeRows := statsRowsSnapshot(t, raw)
			beforeSchema := snapshotUserSchemaObjects(t, raw)
			closeGormTest(raw)
			queries, err := captureInitDBQueries(t, path)
			if err == nil {
				t.Fatalf("%s dangerous collation was accepted; queries=%v", tc.name, queries)
			}
			lowerErr := strings.ToLower(err.Error())
			for _, term := range tc.wantTerms {
				if !strings.Contains(lowerErr, term) {
					t.Fatalf("%s error = %v, want term %q", tc.name, err, term)
				}
			}
			for _, query := range queries {
				lower := strings.ToLower(query)
				if strings.Contains(lower, "delete from stats") || strings.Contains(lower, "insert into stats") {
					t.Fatalf("%s rewrote stats before rejecting collation: %v", tc.name, queries)
				}
			}
			raw = openRawStatsSQLite(t, path)
			if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
				t.Fatalf("%s changed rows:\nbefore=%v\nafter=%v", tc.name, beforeRows, got)
			}
			if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
				t.Fatalf("%s changed user schema:\nbefore=%v\nafter=%v", tc.name, beforeSchema, got)
			}
			closeGormTest(raw)
		})
	}

	t.Run("binary-control-and-future-upsert", func(t *testing.T) {
		ddl := "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)"
		_, path := createRawCustomStatsDB(t, ddl,
			"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
			"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','Alice',100,1,30)",
			"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (3,'user','alice',100,1,40)",
		)
		if _, err := captureInitDBQueries(t, path); err != nil {
			t.Fatalf("normal BINARY old stats migration: %v", err)
		}
		raw := openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		assertIndexKeyCollationsBinary(t, raw, "idx_stats_bucket")
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join([]string{
			"1|'user'|'Alice'|100|1|50",
			"3|'user'|'alice'|100|1|40",
		}, "\n") {
			t.Fatalf("BINARY migration rows = %v", got)
		}
		if err := raw.Exec(`INSERT INTO stats (resource,tag,date_time,direction,traffic) VALUES ('user','alice',100,1,7)
			ON CONFLICT(resource,tag,date_time,direction) DO UPDATE SET traffic=stats.traffic+excluded.traffic`).Error; err != nil {
			t.Fatalf("future BINARY upsert failed: %v", err)
		}
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join([]string{
			"1|'user'|'Alice'|100|1|50",
			"3|'user'|'alice'|100|1|47",
		}, "\n") {
			t.Fatalf("future BINARY upsert mixed case buckets: %v", got)
		}
		closeGormTest(raw)
	})
}

func TestStatsMigrationIdentifierConflictsCaseInsensitive(t *testing.T) {
	t.Run("uppercase-fake-same-name-on-stats", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		insertStatsRaw(t, raw,
			model.Stats{Id: 1, Resource: "user", Tag: "Alice", DateTime: 100, Direction: true, Traffic: 20},
			model.Stats{Id: 2, Resource: "user", Tag: "Alice", DateTime: 100, Direction: true, Traffic: 30},
			model.Stats{Id: 3, Resource: "user", Tag: "alice", DateTime: 100, Direction: true, Traffic: 40},
		)
		if err := raw.Exec("CREATE INDEX IDX_STATS_BUCKET ON stats(tag)").Error; err != nil {
			t.Fatal(err)
		}
		beforeRows := statsRowsSnapshot(t, raw)
		beforeSchema := snapshotUserSchemaObjects(t, raw)
		closeGormTest(raw)
		queries, err := captureInitDBQueries(t, path)
		if err == nil || !strings.Contains(err.Error(), "stats migration") {
			t.Fatalf("uppercase fake index InitDB err=%v queries=%v", err, queries)
		}
		for _, query := range queries {
			lower := strings.ToLower(query)
			if strings.Contains(lower, "delete from stats") || strings.Contains(lower, "insert into stats") {
				t.Fatalf("uppercase fake index rewrote stats before error: %v", queries)
			}
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
			t.Fatalf("uppercase fake index changed rows:\nbefore=%v\nafter=%v", beforeRows, got)
		}
		if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
			t.Fatalf("uppercase fake index changed schema:\nbefore=%v\nafter=%v", beforeSchema, got)
		}
		if err := raw.Exec("DROP INDEX IDX_STATS_BUCKET").Error; err != nil {
			t.Fatal(err)
		}
		closeGormTest(raw)
		if _, err := captureInitDBQueries(t, path); err != nil {
			t.Fatalf("retry after dropping uppercase fake index: %v", err)
		}
		raw = openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join([]string{
			"1|'user'|'Alice'|100|1|50",
			"3|'user'|'alice'|100|1|40",
		}, "\n") {
			t.Fatalf("retry rows = %v", got)
		}
		closeGormTest(raw)
	})

	t.Run("uppercase-other-table-conflict-with-equivalent-index", func(t *testing.T) {
		_, path := prepareStatsMigrationDB(t)
		raw := openRawStatsSQLite(t, path)
		if err := raw.Exec("DROP INDEX idx_stats_bucket").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("DELETE FROM stats").Error; err != nil {
			t.Fatal(err)
		}
		insertStatsRaw(t, raw,
			model.Stats{Id: 1, Resource: "user", Tag: "Alice", DateTime: 100, Direction: true, Traffic: 20},
			model.Stats{Id: 3, Resource: "user", Tag: "alice", DateTime: 100, Direction: true, Traffic: 40},
		)
		if err := raw.Exec("CREATE UNIQUE INDEX custom_stats_bucket ON stats(resource, tag, date_time, direction)").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("CREATE TABLE other_table (id INTEGER PRIMARY KEY)").Error; err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec("CREATE UNIQUE INDEX IDX_STATS_BUCKET ON other_table(id)").Error; err != nil {
			t.Fatal(err)
		}
		beforeRows := statsRowsSnapshot(t, raw)
		beforeSchema := snapshotUserSchemaObjects(t, raw)
		closeGormTest(raw)
		_, err := captureInitDBQueries(t, path)
		if err == nil || !strings.Contains(err.Error(), "stats migration") {
			t.Fatalf("uppercase other-table conflict err=%v", err)
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
			t.Fatalf("uppercase other-table conflict changed rows")
		}
		if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
			t.Fatalf("uppercase other-table conflict changed schema:\nbefore=%v\nafter=%v", beforeSchema, got)
		}
		closeGormTest(raw)
	})

	t.Run("case-variant-stats-table-name", func(t *testing.T) {
		ddl := `CREATE TABLE "Stats" (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)`
		_, path := createRawCustomStatsDB(t, ddl,
			"INSERT INTO Stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
			"INSERT INTO Stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','Alice',100,1,30)",
			"INSERT INTO Stats (id,resource,tag,date_time,direction,traffic) VALUES (3,'user','alice',100,1,40)",
		)
		raw := openRawStatsSQLite(t, path)
		beforeRows := statsRowsSnapshot(t, raw)
		beforeSchema := snapshotUserSchemaObjects(t, raw)
		closeGormTest(raw)
		_, err := captureInitDBQueries(t, path)
		if err == nil || !strings.Contains(err.Error(), "stats migration") {
			t.Fatalf("case-variant stats table InitDB err=%v", err)
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
			t.Fatalf("case-variant stats table changed rows")
		}
		if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
			t.Fatalf("case-variant stats table changed schema:\nbefore=%v\nafter=%v", beforeSchema, got)
		}
		closeGormTest(raw)
	})
}

func TestStatsMigrationRejectsNonRowidAndGeneratedColumns(t *testing.T) {
	cases := []struct {
		name     string
		ddl      string
		inserts  []string
		wantTerm string
	}{
		{
			name: "int-declared-type-not-integer",
			ddl:  "CREATE TABLE stats (id INT PRIMARY KEY, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','dup',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','dup',100,1,30)",
			},
			wantTerm: "integer primary key",
		},
		{
			name: "composite-primary-key",
			ddl:  "CREATE TABLE stats (id INTEGER, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER, PRIMARY KEY(id, tag))",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','dup',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','dup',100,1,30)",
			},
			wantTerm: "integer primary key",
		},
		{
			name: "generated-hidden-column",
			ddl:  "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER, gen TEXT GENERATED ALWAYS AS (tag || 'x') VIRTUAL)",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','dup',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','dup',100,1,30)",
			},
			wantTerm: "generated",
		},
		{
			name: "without-rowid",
			ddl:  "CREATE TABLE stats (id INTEGER PRIMARY KEY, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER) WITHOUT ROWID",
			inserts: []string{
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','dup',100,1,20)",
				"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','dup',100,1,30)",
			},
			wantTerm: "rowid",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, path := createRawCustomStatsDB(t, tc.ddl, tc.inserts...)
			raw := openRawStatsSQLite(t, path)
			beforeRows := statsRowsSnapshot(t, raw)
			beforeSchema := snapshotUserSchemaObjects(t, raw)
			closeGormTest(raw)
			queries, err := captureInitDBQueries(t, path)
			if err == nil {
				t.Fatalf("%s was accepted; queries=%v", tc.name, queries)
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.wantTerm) {
				t.Fatalf("%s error=%v, want term %q", tc.name, err, tc.wantTerm)
			}
			for _, query := range queries {
				lower := strings.ToLower(query)
				if strings.Contains(lower, "delete from stats") || strings.Contains(lower, "insert into stats") {
					t.Fatalf("%s rewrote stats before rejecting structure: %v", tc.name, queries)
				}
			}
			raw = openRawStatsSQLite(t, path)
			if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
				t.Fatalf("%s changed rows:\nbefore=%v\nafter=%v", tc.name, beforeRows, got)
			}
			if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
				t.Fatalf("%s changed schema:\nbefore=%v\nafter=%v", tc.name, beforeSchema, got)
			}
			closeGormTest(raw)
		})
	}
}

func TestStatsMigrationAtomicIndexFailureRollsBack(t *testing.T) {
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
	if err := raw.Exec(`CREATE TRIGGER duplicate_on_insert AFTER INSERT ON stats WHEN NEW.tag='tx'
		BEGIN INSERT INTO stats(id,resource,tag,date_time,direction,traffic) VALUES(999,'user','tx',1,1,99); END`).Error; err != nil {
		t.Fatal(err)
	}
	beforeRows := statsRowsSnapshot(t, raw)
	var seqBefore int64
	raw.Raw("SELECT seq FROM sqlite_sequence WHERE name='stats'").Scan(&seqBefore)
	beforeSchema := snapshotUserSchemaObjects(t, raw)
	closeGormTest(raw)
	queries, err := captureInitDBQueries(t, path)
	if err == nil {
		t.Fatalf("duplicate-trigger index creation unexpectedly succeeded; queries=%v", queries)
	}
	raw = openRawStatsSQLite(t, path)
	if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
		t.Fatalf("failed atomic migration did not roll back rows:\nbefore=%v\nafter=%v", beforeRows, got)
	}
	var seqAfter int64
	raw.Raw("SELECT seq FROM sqlite_sequence WHERE name='stats'").Scan(&seqAfter)
	if seqAfter != seqBefore {
		t.Fatalf("failed atomic migration changed sequence: before=%d after=%d", seqBefore, seqAfter)
	}
	if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
		t.Fatalf("failed atomic migration changed user schema:\nbefore=%v\nafter=%v", beforeSchema, got)
	}
	var indexCount int
	raw.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND lower(name)='idx_stats_bucket'").Scan(&indexCount)
	if indexCount != 0 {
		t.Fatal("failed atomic migration left stats index behind")
	}
	if err := raw.Exec("DROP TRIGGER duplicate_on_insert").Error; err != nil {
		t.Fatal(err)
	}
	closeGormTest(raw)
	if _, err := captureInitDBQueries(t, path); err != nil {
		t.Fatalf("retry after dropping duplicate trigger: %v", err)
	}
	raw = openRawStatsSQLite(t, path)
	assertStatsIndexValid(t, raw)
	if got := rawStatsBuckets(t, raw); got["user|tx|1|true"].ID != 10 || got["user|tx|1|true"].Traffic != 12 {
		t.Fatalf("retry atomic migration result = %+v", got)
	}
	closeGormTest(raw)
}
