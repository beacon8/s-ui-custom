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
	statsCollationProbe  = "__sui_stats_collation_probe"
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

// sqliteFoldIdentifier implements SQLite's ASCII-only identifier folding
// (sqlite3StrICmp): ASCII A-Z fold to a-z; other bytes are compared exactly.
func sqliteFoldIdentifier(name string) string {
	b := []byte(name)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func escapeSQLiteLiteral(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

func quoteSQLiteIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func querySQLiteRows(db *gorm.DB, query string) ([]map[string]string, error) {
	traceStatsMigrationSQL(query)
	rows, err := db.Raw(query).Rows()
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

// statsTableName finds the real table object matching "stats" under SQLite's
// case-insensitive identifier rules. A case-variant name is returned so the
// caller can refuse it before any rewrite (GORM canonical schema uses exact
// "stats").
func findStatsTableName(db *gorm.DB) (string, bool, error) {
	const query = "SELECT name FROM sqlite_master WHERE type = 'table'"
	rows, err := querySQLiteRows(db, query)
	if err != nil {
		return "", false, err
	}
	matches := make([]string, 0, 1)
	for _, row := range rows {
		if sqliteFoldIdentifier(row["name"]) == sqliteFoldIdentifier(statsTableName) {
			matches = append(matches, row["name"])
		}
	}
	if len(matches) == 0 {
		return "", false, nil
	}
	if len(matches) > 1 {
		return "", false, fmt.Errorf("multiple table objects match stats: %v", matches)
	}
	return matches[0], true, nil
}

func statsBucketIndexColumns(db *gorm.DB, indexName string) (string, error) {
	rows, err := querySQLiteRows(db, fmt.Sprintf("PRAGMA index_xinfo('%s')", escapeSQLiteLiteral(indexName)))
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

// inspectStatsBucketIndex checks real SQLite index semantics and identifier
// conflicts (SQLite folds ASCII identifiers case-insensitively). Canonical
// idx_stats_bucket must be a non-partial unique BINARY index on exactly
// (resource, tag, date_time, direction). Any other equivalent unique non-partial
// BINARY index on stats is sufficient proof that duplicate buckets cannot
// exist, provided no object conflicts with the canonical index identifier.
func inspectStatsBucketIndex(db *gorm.DB, tableName string) (statsIndexState, string, error) {
	const objectQuery = "SELECT type AS object_type, name AS object_name, tbl_name AS table_name FROM sqlite_master"
	objects, err := querySQLiteRows(db, objectQuery)
	if err != nil {
		return statsIndexInvalid, "", err
	}
	var canonicalObject map[string]string
	canonicalFold := sqliteFoldIdentifier(statsBucketIndexName)
	for _, obj := range objects {
		if sqliteFoldIdentifier(obj["object_name"]) != canonicalFold {
			continue
		}
		if canonicalObject != nil {
			return statsIndexInvalid, fmt.Sprintf("multiple sqlite objects conflict with index name %q", statsBucketIndexName), nil
		}
		canonicalObject = obj
	}
	if canonicalObject != nil {
		name := canonicalObject["object_name"]
		typ := canonicalObject["object_type"]
		table := canonicalObject["table_name"]
		if name != statsBucketIndexName {
			return statsIndexInvalid, fmt.Sprintf("sqlite object %q conflicts with canonical index %q (SQLite identifiers are case-insensitive)", name, statsBucketIndexName), nil
		}
		if typ != "index" || sqliteFoldIdentifier(table) != sqliteFoldIdentifier(tableName) {
			return statsIndexInvalid, fmt.Sprintf("sqlite object named %q is a %s on %q, not a unique index on stats", name, typ, table), nil
		}
	}
	indexList, err := querySQLiteRows(db, fmt.Sprintf("PRAGMA index_list('%s')", escapeSQLiteLiteral(tableName)))
	if err != nil {
		return statsIndexInvalid, "", err
	}
	validEquivalent := false
	for _, row := range indexList {
		name := row["name"]
		isCanonical := sqliteFoldIdentifier(name) == canonicalFold
		if isCanonical {
			if name != statsBucketIndexName {
				return statsIndexInvalid, fmt.Sprintf("index %q conflicts with canonical index %q (SQLite identifiers are case-insensitive)", name, statsBucketIndexName), nil
			}
			if canonicalObject == nil {
				return statsIndexInvalid, fmt.Sprintf("index %q is not present as a canonical sqlite index object", name), nil
			}
			if row["unique"] != "1" {
				return statsIndexInvalid, fmt.Sprintf("index %q on stats is not UNIQUE", name), nil
			}
			if row["partial"] != "0" {
				return statsIndexInvalid, fmt.Sprintf("index %q on stats is a PARTIAL unique index", name), nil
			}
			reason, err := statsBucketIndexColumns(db, name)
			if err != nil {
				return statsIndexInvalid, "", err
			}
			if reason != "" {
				return statsIndexInvalid, fmt.Sprintf("index %q on stats %s", name, reason), nil
			}
			return statsIndexValid, "", nil
		}
		if row["unique"] != "1" || row["partial"] != "0" {
			continue
		}
		reason, err := statsBucketIndexColumns(db, name)
		if err != nil {
			return statsIndexInvalid, "", err
		}
		if reason == "" {
			validEquivalent = true
		}
	}
	if canonicalObject != nil {
		return statsIndexInvalid, fmt.Sprintf("sqlite object named %q is a %s on %q, not a valid unique index on stats", canonicalObject["object_name"], canonicalObject["object_type"], canonicalObject["table_name"]), nil
	}
	if validEquivalent {
		return statsIndexValid, "", nil
	}
	return statsIndexAbsent, "", nil
}

func validateStatsTableDefinition(db *gorm.DB, tableName string) error {
	rows, err := querySQLiteRows(db, fmt.Sprintf("PRAGMA table_xinfo('%s')", escapeSQLiteLiteral(tableName)))
	if err != nil {
		return err
	}
	columns := make(map[string]bool, len(rows))
	pkCount := 0
	idPK := 0
	idType := ""
	for _, row := range rows {
		name := row["name"]
		hidden := strings.TrimSpace(row["hidden"])
		if hidden != "" && hidden != "0" {
			return fmt.Errorf("stats table has hidden or generated column %q (hidden=%s); generated/virtual columns are not supported", name, hidden)
		}
		columns[name] = true
		if row["pk"] != "" && row["pk"] != "0" {
			pkCount++
			pk, _ := strconv.Atoi(row["pk"])
			if name == "id" {
				idPK = pk
				idType = row["type"]
			}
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
	if pkCount != 1 || idPK != 1 || !strings.EqualFold(strings.TrimSpace(idType), "INTEGER") {
		return errors.New("stats table id must be the single-column declared INTEGER PRIMARY KEY rowid alias; refusing to merge statistics")
	}
	const rowidQuery = "SELECT rowid FROM stats LIMIT 0"
	traceStatsMigrationSQL(rowidQuery)
	rowidRows, err := db.Raw(rowidQuery).Rows()
	if err != nil {
		return errors.New("stats table is not a rowid table with id as the single-column INTEGER PRIMARY KEY rowid alias; refusing to merge statistics")
	}
	_ = rowidRows.Close()
	indexList, err := querySQLiteRows(db, fmt.Sprintf("PRAGMA index_list('%s')", escapeSQLiteLiteral(tableName)))
	if err != nil {
		return err
	}
	for _, row := range indexList {
		if row["origin"] == "pk" {
			return errors.New("stats table id has a separate primary-key index instead of the single-column INTEGER PRIMARY KEY rowid alias; refusing to merge statistics")
		}
	}
	return nil
}

// validateStatsBucketColumnCollations checks the effective column collations
// by creating a temporary non-unique probe index and reading its real SQLite
// metadata (index_xinfo). Non-BINARY column collations such as NOCASE/RTRIM
// would fold keys during GROUP BY and would also make future GORM/ON CONFLICT
// upserts use wrong semantics, so they are rejected before any data rewrite.
func validateStatsBucketColumnCollations(db *gorm.DB, tableName string) error {
	probeCreate := fmt.Sprintf("CREATE INDEX %s ON %s (%s, %s, %s, %s)",
		quoteSQLiteIdentifier(statsCollationProbe), quoteSQLiteIdentifier(tableName),
		quoteSQLiteIdentifier("resource"), quoteSQLiteIdentifier("tag"), quoteSQLiteIdentifier("date_time"), quoteSQLiteIdentifier("direction"))
	traceStatsMigrationSQL(probeCreate)
	if err := db.Exec(probeCreate).Error; err != nil {
		return fmt.Errorf("creating stats collation probe index: %w", err)
	}
	rows, err := querySQLiteRows(db, fmt.Sprintf("PRAGMA index_xinfo('%s')", escapeSQLiteLiteral(statsCollationProbe)))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row["key"] != "1" {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(row["coll"]), "BINARY") {
			return fmt.Errorf("stats column %q uses collation %s; BINARY collation is required for canonical stats buckets", row["name"], row["coll"])
		}
	}
	dropProbe := fmt.Sprintf("DROP INDEX %s", quoteSQLiteIdentifier(statsCollationProbe))
	traceStatsMigrationSQL(dropProbe)
	if err := db.Exec(dropProbe).Error; err != nil {
		return fmt.Errorf("dropping stats collation probe index: %w", err)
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

// collapseStatsDuplicates runs inside the caller's transaction after table
// validation and under the acquired write lock.
func collapseStatsDuplicates(tx *gorm.DB, groups int64) error {
	log.Printf("stats: collapsing %d duplicate group(s) before adding unique index", groups)
	const dropExistingTempSQL = "DROP TABLE IF EXISTS temp.stats_dedup"
	traceStatsMigrationSQL(dropExistingTempSQL)
	if err := tx.Exec(dropExistingTempSQL).Error; err != nil {
		return err
	}
	const createDedupSQL = `CREATE TEMP TABLE stats_dedup AS
		SELECT MIN(id) AS id, resource, tag, date_time, direction, SUM(traffic) AS traffic
		FROM stats GROUP BY resource COLLATE BINARY, tag COLLATE BINARY, date_time COLLATE BINARY, direction COLLATE BINARY`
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
}

// dedupStats is the SQLite startup stats upgrade path. It performs schema/
// duplicate validation, historical merge and canonical unique-index creation
// inside one write transaction only when no proven complete unique bucket
// constraint exists. Normal startups with a valid constraint read only schema/
// index metadata and never scan or rewrite stats rows. PostgreSQL startup does
// not call this path.
func dedupStats() error {
	if db == nil {
		return errors.New("database is not open")
	}
	if db.Dialector.Name() != "sqlite" {
		return nil
	}
	tableName, exists, err := findStatsTableName(db)
	if err != nil {
		return fmt.Errorf("stats migration: locating stats table: %w", err)
	}
	if !exists {
		return nil
	}
	if tableName != statsTableName {
		return fmt.Errorf("stats migration: table %q conflicts with canonical table %q (SQLite identifiers are case-insensitive); refusing to modify stats", tableName, statsTableName)
	}
	state, reason, err := inspectStatsBucketIndex(db, tableName)
	if err != nil {
		return fmt.Errorf("stats migration: inspecting stats unique constraint: %w", err)
	}
	switch state {
	case statsIndexValid:
		return nil
	case statsIndexInvalid:
		return fmt.Errorf("stats migration: %s; refusing to modify stats or drop existing schema", reason)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		// Re-inspect under the write lock so validation and rewrite cannot be
		// separated by a concurrent schema/index change.
		state, reason, err := inspectStatsBucketIndex(tx, tableName)
		if err != nil {
			return fmt.Errorf("stats migration: re-inspecting stats constraint: %w", err)
		}
		switch state {
		case statsIndexValid:
			return nil
		case statsIndexInvalid:
			return fmt.Errorf("stats migration: %s; refusing to modify stats or drop existing schema", reason)
		}
		if err := validateStatsTableDefinition(tx, tableName); err != nil {
			return fmt.Errorf("stats migration: %w", err)
		}
		if err := validateStatsBucketColumnCollations(tx, tableName); err != nil {
			return fmt.Errorf("stats migration: %w", err)
		}
		if err := validateStatsRowsForRewrite(tx); err != nil {
			return fmt.Errorf("stats migration: %w", err)
		}
		groups, err := countDuplicateStatsBuckets(tx)
		if err != nil {
			return fmt.Errorf("stats migration: counting duplicate stats buckets: %w", err)
		}
		if groups > 0 {
			if err := collapseStatsDuplicates(tx, groups); err != nil {
				return fmt.Errorf("stats migration: %w", err)
			}
		}
		state, reason, err = inspectStatsBucketIndex(tx, tableName)
		if err != nil {
			return fmt.Errorf("stats migration: re-inspecting stats constraint before index creation: %w", err)
		}
		switch state {
		case statsIndexValid:
			return nil
		case statsIndexInvalid:
			return fmt.Errorf("stats migration: %s; refusing to commit inconsistent stats schema", reason)
		}
		const createIndexSQL = `CREATE UNIQUE INDEX "idx_stats_bucket" ON "stats" ("resource", "tag", "date_time", "direction")`
		traceStatsMigrationSQL(createIndexSQL)
		if err := tx.Exec(createIndexSQL).Error; err != nil {
			return fmt.Errorf("stats migration: creating canonical stats unique index: %w", err)
		}
		state, reason, err = inspectStatsBucketIndex(tx, tableName)
		if err != nil {
			return fmt.Errorf("stats migration: verifying canonical stats unique index: %w", err)
		}
		if state != statsIndexValid {
			if reason == "" {
				reason = "canonical stats unique index did not verify"
			}
			return fmt.Errorf("stats migration: verifying canonical stats unique index: %s", reason)
		}
		return nil
	})
}
