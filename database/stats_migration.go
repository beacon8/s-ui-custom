package database

import (
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// StatsMigrationQueryHook is a test seam that records the SQL issued by the
// SQLite stats upgrade path. Nil in production.
var StatsMigrationQueryHook func(query string)

func traceStatsMigrationSQL(query string) {
	if StatsMigrationQueryHook != nil {
		StatsMigrationQueryHook(query)
	}
}

const (
	statsBucketIndexName = "idx_stats_bucket"
	statsTableName       = "stats"
)

var statsRequiredColumns = map[string]bool{
	"id":        true,
	"resource":  true,
	"tag":       true,
	"date_time": true,
	"direction": true,
	"traffic":   true,
}

var statsBucketColumns = map[string]bool{
	"resource":  true,
	"tag":       true,
	"date_time": true,
	"direction": true,
}

type statsIndexState int

const (
	statsIndexAbsent statsIndexState = iota
	statsIndexValid
	statsIndexInvalid
)

func sqliteValueString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case []byte:
		return string(v)
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

func querySQLitePragma(db *gorm.DB, pragma string) ([]map[string]string, error) {
	traceStatsMigrationSQL(pragma)
	rows, err := db.Raw(pragma).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]string
	for rows.Next() {
		values := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]string, len(columns))
		for i, col := range columns {
			row[strings.ToLower(col)] = sqliteValueString(values[i])
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func statsTableExists(db *gorm.DB) (bool, error) {
	const query = "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'stats'"
	traceStatsMigrationSQL(query)
	var count int64
	if err := db.Raw(query).Scan(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func statsBucketIndexColumns(db *gorm.DB, indexName string) (string, error) {
	escaped := strings.ReplaceAll(indexName, "'", "''")
	rows, err := querySQLitePragma(db, fmt.Sprintf("PRAGMA index_xinfo('%s')", escaped))
	if err != nil {
		return "", err
	}
	seen := make(map[string]bool, len(statsBucketColumns))
	for _, row := range rows {
		if row["key"] != "1" {
			continue
		}
		cid, err := strconv.Atoi(row["cid"])
		if err != nil || cid < 0 || row["name"] == "" {
			return "contains an expression/rowid key instead of plain columns", nil
		}
		if !strings.EqualFold(strings.TrimSpace(row["coll"]), "BINARY") {
			return fmt.Sprintf("uses non-BINARY collation %q", row["coll"]), nil
		}
		name := row["name"]
		if !statsBucketColumns[name] || seen[name] {
			return fmt.Sprintf("has unexpected or duplicate key column %q", name), nil
		}
		seen[name] = true
	}
	if len(seen) != len(statsBucketColumns) {
		var names []string
		for name := range statsBucketColumns {
			names = append(names, name)
		}
		sort.Strings(names)
		return fmt.Sprintf("does not cover exact key columns (%s); got %d key column(s)", strings.Join(names, ", "), len(seen)), nil
	}
	return "", nil
}

// inspectStatsBucketIndex checks the real SQLite index semantics rather than
// the index name alone: canonical idx_stats_bucket must be a non-partial unique
// BINARY index over exactly (resource, tag, date_time, direction). Any other
// equivalent unique non-partial BINARY index on stats is also sufficient proof
// that duplicate buckets cannot exist; GORM AutoMigrate can still add the
// canonical name without reading stats rows. A same-name object on another
// table, partial/non-unique/wrong-column index, or expression/collation index
// is rejected without deleting user schema.
func inspectStatsBucketIndex(db *gorm.DB) (statsIndexState, string, error) {
	const objectQuery = "SELECT type AS object_type, tbl_name AS table_name FROM sqlite_master WHERE name = 'idx_stats_bucket'"
	traceStatsMigrationSQL(objectQuery)
	var objects []struct {
		ObjectType string
		TableName  string
	}
	if err := db.Raw(objectQuery).Scan(&objects).Error; err != nil {
		return statsIndexInvalid, "", err
	}
	indexList, err := querySQLitePragma(db, "PRAGMA index_list('stats')")
	if err != nil {
		return statsIndexInvalid, "", err
	}
	canonicalSeen := false
	validEquivalent := false
	for _, row := range indexList {
		name := row["name"]
		isCanonical := name == statsBucketIndexName
		if isCanonical {
			canonicalSeen = true
		}
		if row["unique"] != "1" {
			if isCanonical {
				return statsIndexInvalid, fmt.Sprintf("index %q on stats is not UNIQUE", name), nil
			}
			continue
		}
		if row["partial"] != "0" {
			if isCanonical {
				return statsIndexInvalid, fmt.Sprintf("index %q on stats is a PARTIAL unique index", name), nil
			}
			continue
		}
		reason, err := statsBucketIndexColumns(db, name)
		if err != nil {
			return statsIndexInvalid, "", err
		}
		if reason != "" {
			if isCanonical {
				return statsIndexInvalid, fmt.Sprintf("index %q on stats %s", name, reason), nil
			}
			continue
		}
		if isCanonical {
			return statsIndexValid, "", nil
		}
		validEquivalent = true
	}
	if len(objects) > 0 {
		// sqlite_master has an object with the canonical name. If it was not the
		// valid stats index handled above, refuse before touching stats.
		typ := ""
		table := ""
		if len(objects) > 0 {
			typ = objects[0].ObjectType
			table = objects[0].TableName
		}
		return statsIndexInvalid, fmt.Sprintf("sqlite object named %q is a %s on %q, not a unique index on stats", statsBucketIndexName, typ, table), nil
	}
	if !canonicalSeen && validEquivalent {
		return statsIndexValid, "", nil
	}
	if canonicalSeen {
		return statsIndexInvalid, fmt.Sprintf("index %q on stats could not be validated", statsBucketIndexName), nil
	}
	return statsIndexAbsent, "", nil
}

func validateStatsTableDefinition(db *gorm.DB) error {
	rows, err := querySQLitePragma(db, "PRAGMA table_info('stats')")
	if err != nil {
		return err
	}
	columns := make(map[string]bool, len(rows))
	idPK := false
	idInteger := false
	for _, row := range rows {
		name := row["name"]
		columns[name] = true
		if name == "id" {
			pk, _ := strconv.Atoi(row["pk"])
			idPK = pk > 0
			idInteger = strings.Contains(strings.ToUpper(strings.TrimSpace(row["type"])), "INT")
		}
	}
	var unexpected []string
	for name := range columns {
		if !statsRequiredColumns[name] {
			unexpected = append(unexpected, name)
		}
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		return fmt.Errorf("stats table has unexpected column(s) %s; refusing to rewrite and lose user columns", strings.Join(unexpected, ", "))
	}
	var missing []string
	for name := range statsRequiredColumns {
		if !columns[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("stats table is missing column(s) %s", strings.Join(missing, ", "))
	}
	if !idPK || !idInteger {
		return errors.New("stats table id column is not an INTEGER primary key; refusing to merge statistics")
	}
	return nil
}

const countDuplicateStatsSQL = `SELECT COUNT(*) FROM (SELECT 1 FROM stats GROUP BY resource, tag, date_time, direction HAVING COUNT(*) > 1)`

func countDuplicateStatsBuckets(db *gorm.DB) (int64, error) {
	traceStatsMigrationSQL(countDuplicateStatsSQL)
	var groups int64
	if err := db.Raw(countDuplicateStatsSQL).Scan(&groups).Error; err != nil {
		return 0, err
	}
	return groups, nil
}

const validateStatsRowsSQL = `SELECT COUNT(*) FROM stats WHERE
	id IS NULL OR typeof(id) <> 'integer' OR
	resource IS NULL OR typeof(resource) <> 'text' OR
	tag IS NULL OR typeof(tag) <> 'text' OR
	date_time IS NULL OR typeof(date_time) <> 'integer' OR
	direction IS NULL OR typeof(direction) <> 'integer' OR direction NOT IN (0, 1) OR
	traffic IS NULL OR typeof(traffic) <> 'integer'`

func validateStatsRowsForRewrite(db *gorm.DB) error {
	traceStatsMigrationSQL(validateStatsRowsSQL)
	var invalid int64
	if err := db.Raw(validateStatsRowsSQL).Scan(&invalid).Error; err != nil {
		return err
	}
	if invalid > 0 {
		return fmt.Errorf("%d stats row(s) contain NULL, wrong-type or invalid-direction values; refusing to merge, coerce or drop historical statistics", invalid)
	}
	return nil
}

func collapseStatsDuplicates(groups int64) error {
	log.Printf("stats: collapsing %d duplicate group(s) before adding unique index", groups)
	return db.Transaction(func(tx *gorm.DB) error {
		const dropExistingTempSQL = "DROP TABLE IF EXISTS temp.stats_dedup"
		traceStatsMigrationSQL(dropExistingTempSQL)
		if err := tx.Exec(dropExistingTempSQL).Error; err != nil {
			return err
		}
		const createDedupSQL = `CREATE TEMP TABLE stats_dedup AS
			SELECT MIN(id) AS id, resource, tag, date_time, direction, SUM(traffic) AS traffic
			FROM stats GROUP BY resource, tag, date_time, direction`
		traceStatsMigrationSQL(createDedupSQL)
		if err := tx.Exec(createDedupSQL).Error; err != nil {
			return fmt.Errorf("aggregating duplicate stats buckets (possible int64 traffic overflow): %w", err)
		}
		traceStatsMigrationSQL("DELETE FROM stats")
		if err := tx.Exec("DELETE FROM stats").Error; err != nil {
			return err
		}
		const insertDedupSQL = `INSERT INTO stats (id, resource, tag, date_time, direction, traffic)
			SELECT id, resource, tag, date_time, direction, traffic FROM temp.stats_dedup`
		traceStatsMigrationSQL(insertDedupSQL)
		if err := tx.Exec(insertDedupSQL).Error; err != nil {
			return err
		}
		traceStatsMigrationSQL("DROP TABLE temp.stats_dedup")
		return tx.Exec("DROP TABLE temp.stats_dedup").Error
	})
}

// dedupStats is the SQLite startup stats upgrade path. It performs the
// historical duplicate-traffic merge/rewrite only when the table does not
// already have a proven complete unique bucket constraint. Normal startups
// (valid index present) read only schema/index metadata and never scan or
// rewrite historical stats rows. PostgreSQL startup does not call this path.
func dedupStats() error {
	if db == nil {
		return errors.New("database is not open")
	}
	if db.Dialector.Name() != "sqlite" {
		return nil
	}
	exists, err := statsTableExists(db)
	if err != nil {
		return fmt.Errorf("stats migration: checking stats table: %w", err)
	}
	if !exists {
		return nil
	}
	state, reason, err := inspectStatsBucketIndex(db)
	if err != nil {
		return fmt.Errorf("stats migration: inspecting stats unique constraint: %w", err)
	}
	switch state {
	case statsIndexValid:
		return nil
	case statsIndexInvalid:
		return fmt.Errorf("stats migration: %s; refusing to modify stats or drop existing schema", reason)
	}
	if err := validateStatsTableDefinition(db); err != nil {
		return fmt.Errorf("stats migration: %w", err)
	}
	// The old no-index table is about to receive a unique constraint. Refuse
	// corrupt rows (NULL/wrong type/invalid direction) before any rewrite so we
	// never coerce or drop historical statistics silently.
	if err := validateStatsRowsForRewrite(db); err != nil {
		return fmt.Errorf("stats migration: %w", err)
	}
	groups, err := countDuplicateStatsBuckets(db)
	if err != nil {
		return fmt.Errorf("stats migration: counting duplicate stats buckets: %w", err)
	}
	if groups == 0 {
		return nil
	}
	if err := collapseStatsDuplicates(groups); err != nil {
		return fmt.Errorf("stats migration: %w", err)
	}
	return nil
}
