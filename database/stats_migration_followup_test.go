package database_test

import (
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"

	"gorm.io/gorm"
)

func statsSequenceValue(t *testing.T, raw *gorm.DB) int64 {
	t.Helper()
	var seq int64
	if err := raw.Raw("SELECT seq FROM sqlite_sequence WHERE name='stats'").Scan(&seq).Error; err != nil {
		t.Fatalf("read stats sequence: %v", err)
	}
	return seq
}

func TestStatsMigrationDetectsTriggerRewriteMismatch(t *testing.T) {
	ddl := "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)"
	baseInserts := []string{
		"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
		"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (2,'user','Alice',100,1,30)",
		"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (3,'user','alice',100,1,40)",
	}
	cases := []struct {
		name    string
		trigger string
	}{
		{
			name:    "before-insert-raise-ignore-drops-row",
			trigger: "CREATE TRIGGER skip_one BEFORE INSERT ON stats WHEN NEW.id = 3 BEGIN SELECT RAISE(IGNORE); END",
		},
		{
			name:    "after-insert-mutates-value-same-row-count",
			trigger: "CREATE TRIGGER mutate_row AFTER INSERT ON stats WHEN NEW.id = 1 BEGIN UPDATE stats SET traffic = traffic + 100 WHERE id = 1; END",
		},
		{
			name:    "after-insert-adds-unrelated-row",
			trigger: "CREATE TRIGGER add_extra AFTER INSERT ON stats WHEN NEW.id = 1 BEGIN INSERT INTO stats(id,resource,tag,date_time,direction,traffic) VALUES (999,'node','extra',200,0,9); END",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, path := createRawCustomStatsDB(t, ddl, append(append([]string{}, baseInserts...), tc.trigger)...)
			raw := openRawStatsSQLite(t, path)
			beforeRows := statsRowsSnapshot(t, raw)
			beforeSchema := snapshotUserSchemaObjects(t, raw)
			beforeSeq := statsSequenceValue(t, raw)
			closeGormTest(raw)
			queries, err := captureInitDBQueries(t, path)
			if err == nil {
				t.Fatalf("%s silently accepted changed reinserted stats; queries=%v", tc.name, queries)
			}
			if !strings.Contains(err.Error(), "stats migration") {
				t.Fatalf("%s error = %v, want stats migration refusal", tc.name, err)
			}
			raw = openRawStatsSQLite(t, path)
			if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
				t.Fatalf("%s changed original rows:\nbefore=%v\nafter=%v", tc.name, beforeRows, got)
			}
			if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
				t.Fatalf("%s changed original schema/trigger/indexes:\nbefore=%v\nafter=%v", tc.name, beforeSchema, got)
			}
			if got := statsSequenceValue(t, raw); got != beforeSeq {
				t.Fatalf("%s changed stats sequence: before=%d after=%d", tc.name, beforeSeq, got)
			}
			// Remove the malicious trigger and retry: migration must now succeed.
			triggerName := strings.Fields(tc.trigger)[2]
			if err := raw.Exec("DROP TRIGGER " + triggerName).Error; err != nil {
				t.Fatal(err)
			}
			closeGormTest(raw)
			if _, err := captureInitDBQueries(t, path); err != nil {
				t.Fatalf("%s retry after dropping trigger: %v", tc.name, err)
			}
			raw = openRawStatsSQLite(t, path)
			assertStatsIndexValid(t, raw)
			assertIndexKeyCollationsBinary(t, raw, "idx_stats_bucket")
			if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join([]string{
				"1|'user'|'Alice'|100|1|50",
				"3|'user'|'alice'|100|1|40",
			}, "\n") {
				t.Fatalf("%s retry rows = %v", tc.name, got)
			}
			closeGormTest(raw)
		})
	}
}

func TestStatsMigrationEquivalentIndexCanonicalCollation(t *testing.T) {
	t.Run("nocase-columns-with-aux-binary-rejected-first", func(t *testing.T) {
		ddl := "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT COLLATE NOCASE, date_time INTEGER, direction NUMERIC, traffic INTEGER)"
		_, path := createRawCustomStatsDB(t, ddl,
			"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
			"CREATE UNIQUE INDEX aux_good ON stats(resource, tag COLLATE BINARY, date_time, direction)",
		)
		raw := openRawStatsSQLite(t, path)
		beforeRows := statsRowsSnapshot(t, raw)
		beforeSchema := snapshotUserSchemaObjects(t, raw)
		beforeSeq := statsSequenceValue(t, raw)
		closeGormTest(raw)
		for attempt := 1; attempt <= 2; attempt++ {
			queries, err := captureInitDBQueries(t, path)
			if err == nil {
				t.Fatalf("attempt %d accepted aux_good on NOCASE column; queries=%v", attempt, queries)
			}
			lower := strings.ToLower(err.Error())
			if !strings.Contains(lower, "stats migration") || (!strings.Contains(lower, "collation") && !strings.Contains(lower, "binary")) {
				t.Fatalf("attempt %d error = %v, want first-start collation refusal", attempt, err)
			}
			raw = openRawStatsSQLite(t, path)
			if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
				t.Fatalf("attempt %d changed rows", attempt)
			}
			if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
				t.Fatalf("attempt %d changed schema/aux_good:\nbefore=%v\nafter=%v", attempt, beforeSchema, got)
			}
			if got := statsSequenceValue(t, raw); got != beforeSeq {
				t.Fatalf("attempt %d changed sequence: before=%d after=%d", attempt, beforeSeq, got)
			}
			var canonicalCount int64
			raw.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND lower(name)='idx_stats_bucket'").Scan(&canonicalCount)
			if canonicalCount != 0 {
				t.Fatalf("attempt %d left canonical index behind", attempt)
			}
			closeGormTest(raw)
		}
	})

	t.Run("binary-equivalent-creates-canonical-in-transaction", func(t *testing.T) {
		ddl := "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)"
		_, path := createRawCustomStatsDB(t, ddl,
			"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
			"CREATE UNIQUE INDEX aux_good ON stats(resource, tag COLLATE BINARY, date_time, direction)",
		)
		queries, err := captureInitDBQueries(t, path)
		if err != nil {
			t.Fatalf("equivalent BINARY index migration failed: %v", err)
		}
		assertNoStatsHistorySQL(t, queries)
		hasCreateCanonical := false
		for _, query := range queries {
			if strings.Contains(strings.ToLower(query), `create unique index "idx_stats_bucket" on "stats"`) {
				hasCreateCanonical = true
			}
		}
		if !hasCreateCanonical {
			t.Fatalf("canonical index was not created inside stats migration transaction; queries=%v", queries)
		}
		raw := openRawStatsSQLite(t, path)
		assertStatsIndexValid(t, raw)
		assertIndexKeyCollationsBinary(t, raw, "idx_stats_bucket")
		var auxSQL string
		if err := raw.Raw("SELECT COALESCE(sql,'') FROM sqlite_master WHERE type='index' AND name='aux_good'").Scan(&auxSQL).Error; err != nil || auxSQL == "" {
			t.Fatalf("aux_good lost: %q err=%v", auxSQL, err)
		}
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != "1|'user'|'Alice'|100|1|20" {
			t.Fatalf("equivalent migration changed rows: %v", got)
		}
		if err := raw.Exec(`INSERT INTO stats(resource,tag,date_time,direction,traffic) VALUES('user','alice',100,1,7)
			ON CONFLICT(resource,tag,date_time,direction) DO UPDATE SET traffic=stats.traffic+excluded.traffic`).Error; err != nil {
			t.Fatalf("future upsert failed: %v", err)
		}
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != "1|'user'|'Alice'|100|1|20\n2|'user'|'alice'|100|1|7" {
			t.Fatalf("future upsert mixed case buckets: %v", got)
		}
		closeGormTest(raw)
		for reopen := 0; reopen < 2; reopen++ {
			queries, err = captureInitDBQueries(t, path)
			if err != nil {
				t.Fatalf("reopen %d: %v", reopen+1, err)
			}
			if len(queries) == 0 {
				t.Fatalf("reopen %d captured no metadata SQL", reopen+1)
			}
			assertNoStatsHistorySQL(t, queries)
		}
	})

	t.Run("canonical-valid-with-ambiguous-nonbinary-unique-index-rejected", func(t *testing.T) {
		ddl := "CREATE TABLE stats (id INTEGER PRIMARY KEY AUTOINCREMENT, resource TEXT, tag TEXT, date_time INTEGER, direction NUMERIC, traffic INTEGER)"
		_, path := createRawCustomStatsDB(t, ddl,
			"INSERT INTO stats (id,resource,tag,date_time,direction,traffic) VALUES (1,'user','Alice',100,1,20)",
			"CREATE UNIQUE INDEX idx_stats_bucket ON stats(resource, tag, date_time, direction)",
			"CREATE UNIQUE INDEX aux_nocase ON stats(resource, tag COLLATE NOCASE, date_time, direction)",
		)
		raw := openRawStatsSQLite(t, path)
		beforeRows := statsRowsSnapshot(t, raw)
		beforeSchema := snapshotUserSchemaObjects(t, raw)
		closeGormTest(raw)
		queries, err := captureInitDBQueries(t, path)
		if err == nil {
			t.Fatalf("canonical index with ambiguous non-BINARY unique index was accepted; queries=%v", queries)
		}
		if !strings.Contains(err.Error(), "stats migration") {
			t.Fatalf("ambiguity error=%v, want stats migration refusal", err)
		}
		raw = openRawStatsSQLite(t, path)
		if got := statsRowsSnapshot(t, raw); strings.Join(got, "\n") != strings.Join(beforeRows, "\n") {
			t.Fatalf("ambiguity refusal changed rows")
		}
		if got := snapshotUserSchemaObjects(t, raw); strings.Join(got, "\n") != strings.Join(beforeSchema, "\n") {
			t.Fatalf("ambiguity refusal changed schema/indexes:\nbefore=%v\nafter=%v", beforeSchema, got)
		}
		closeGormTest(raw)
	})
}

var _ = database.StatsMigrationQueryHook
