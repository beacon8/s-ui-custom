package database

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/config"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	gormschema "gorm.io/gorm/schema"
)

// The .suibak container is:
//
//	SUIBAK1\n
//	<one-line JSON manifest>\n
//	<gzip-compressed NDJSON stream of {"table":"...","rows":[{...}]}>
//
// The manifest carries the schema version, the backend type, row counts per
// table, the excluded tables and the SHA256 / byte size of the compressed
// payload. Restore never executes SQL from the file: rows are parsed against
// the program's own table and column whitelist and inserted with bound
// parameters.
const (
	suibakMagic            = "SUIBAK1"
	suibakFormat           = "suibak"
	suibakFormatVersion    = 1
	backupRowChunk         = 500
	maxBackupChunkRows     = 10000
	restoreInsertVarBudget = 30000
)

type BackupTableInfo struct {
	Name string `json:"name"`
	Rows int64  `json:"rows"`
}

type BackupManifest struct {
	Format        string            `json:"format"`
	FormatVersion int               `json:"formatVersion"`
	SchemaVersion string            `json:"schemaVersion"`
	SchemaLayout  string            `json:"schemaLayout,omitempty"`
	DBType        string            `json:"dbType"`
	CreatedAt     string            `json:"createdAt"`
	Excluded      []string          `json:"excluded,omitempty"`
	Tables        []BackupTableInfo `json:"tables"`
	PayloadSHA256 string            `json:"payloadSha256"`
	PayloadBytes  int64             `json:"payloadBytes"`
}

type backupKind int

const (
	kindJSON backupKind = iota
	kindString
	kindBool
	kindInt
	kindUint
)

type backupColumn struct {
	name string
	kind backupKind
}

type backupTableSpec struct {
	name    string
	model   any
	columns []backupColumn
}

func (s backupTableSpec) columnNames() []string {
	names := make([]string, len(s.columns))
	for i, c := range s.columns {
		names[i] = c.name
	}
	return names
}

// backupTableSpecs derives the table/column whitelist from the models that
// schema() already migrates and backs up, so a new model cannot be restorable
// by an uploaded file without being part of the program's own schema.
func backupTableSpecs(db *gorm.DB) ([]backupTableSpec, error) {
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var specs []backupTableSpec
	for _, t := range schema() {
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(t.model); err != nil {
			return nil, err
		}
		spec := backupTableSpec{name: t.name, model: t.model}
		for _, f := range stmt.Schema.Fields {
			if f.DBName == "" {
				continue
			}
			kind, err := backupKindOf(f)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", t.name, f.DBName, err)
			}
			spec.columns = append(spec.columns, backupColumn{name: f.DBName, kind: kind})
		}
		if len(spec.columns) == 0 {
			return nil, fmt.Errorf("table %s has no columns", t.name)
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

func backupKindOf(f *gormschema.Field) (backupKind, error) {
	switch {
	case f.FieldType == reflect.TypeOf(json.RawMessage{}):
		return kindJSON, nil
	case f.FieldType.Kind() == reflect.Bool:
		return kindBool, nil
	case f.FieldType.Kind() >= reflect.Int && f.FieldType.Kind() <= reflect.Int64:
		return kindInt, nil
	case f.FieldType.Kind() >= reflect.Uint && f.FieldType.Kind() <= reflect.Uint64:
		return kindUint, nil
	case f.FieldType.Kind() == reflect.String:
		return kindString, nil
	}
	return 0, fmt.Errorf("unsupported column type %s", f.FieldType)
}

func parseBackupExclude(exclude string, specs []backupTableSpec) map[string]bool {
	known := make(map[string]bool, len(specs))
	for _, s := range specs {
		known[s.name] = true
	}
	excluded := make(map[string]bool)
	for _, name := range strings.Split(exclude, ",") {
		name = strings.TrimSpace(name)
		if name != "" && known[name] {
			excluded[name] = true
		}
	}
	return excluded
}

// BuildBackup streams a .suibak of the configured database to w. Every table
// except those in exclude is read inside one read-only snapshot transaction so
// concurrent writers cannot make the backup inconsistent.
func BuildBackup(w io.Writer, exclude string) (BackupManifest, error) {
	dbType, err := config.GetDBType()
	if err != nil {
		return BackupManifest{}, err
	}
	return BuildBackupFromDB(GetDB(), dbType, exclude, w)
}

// BuildBackupFromDB writes a .suibak from an explicitly supplied database
// handle. Cross-database migration and tests use it on isolated source handles
// without touching the globally configured database.
func BuildBackupFromDB(db *gorm.DB, dbType, exclude string, w io.Writer) (BackupManifest, error) {
	return buildBackupFromDBTypes(db, dbType, dbType, exclude, w)
}

func buildBackupFromDBTypes(db *gorm.DB, snapshotType, manifestDBType, exclude string, w io.Writer) (BackupManifest, error) {
	specs, err := backupTableSpecs(db)
	if err != nil {
		return BackupManifest{}, err
	}
	excluded := parseBackupExclude(exclude, specs)
	excludedNames := make([]string, 0, len(excluded))
	for name := range excluded {
		excludedNames = append(excludedNames, name)
	}
	sort.Strings(excludedNames)
	if err := validateCurrentBackupExclusions(excludedNames); err != nil {
		return BackupManifest{}, err
	}
	var manifest BackupManifest
	if err := withBackupSnapshot(snapshotType, db, func(tx *gorm.DB) error {
		m, err := buildBackupWithTxManifest(tx, manifestDBType, specs, excluded, w)
		if err != nil {
			return err
		}
		manifest = m
		return nil
	}); err != nil {
		return BackupManifest{}, err
	}
	return manifest, nil
}

// buildBackupWithTx writes the .suibak container reading every included table
// through tx. Restore uses it inside its own locked transaction so the safety
// backup and the data being replaced share one consistency boundary.
func buildBackupWithTx(tx *gorm.DB, dbType string, specs []backupTableSpec, excluded map[string]bool, w io.Writer) (BackupManifest, error) {
	return buildBackupWithTxManifest(tx, dbType, specs, excluded, w)
}

func buildBackupWithTxManifest(tx *gorm.DB, manifestDBType string, specs []backupTableSpec, excluded map[string]bool, w io.Writer) (BackupManifest, error) {
	payload, err := os.CreateTemp("", "s-ui-backup-*.payload")
	if err != nil {
		return BackupManifest{}, err
	}
	payloadPath := payload.Name()
	defer func() {
		payload.Close()
		os.Remove(payloadPath)
	}()

	hasher := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(payload, hasher))

	counts := make(map[string]int64, len(specs))
	for _, spec := range specs {
		if excluded[spec.name] {
			continue
		}
		n, err := exportBackupTable(tx, spec, gz)
		if err != nil {
			gz.Close()
			return BackupManifest{}, fmt.Errorf("backing up %s: %w", spec.name, err)
		}
		counts[spec.name] = n
	}
	if err := gz.Close(); err != nil {
		return BackupManifest{}, err
	}
	info, err := payload.Stat()
	if err != nil {
		return BackupManifest{}, err
	}

	manifest := BackupManifest{
		Format:        suibakFormat,
		FormatVersion: suibakFormatVersion,
		SchemaVersion: config.GetVersion(),
		SchemaLayout:  currentBackupLayout,
		DBType:        manifestDBType,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		Tables:        make([]BackupTableInfo, 0, len(specs)),
		PayloadSHA256: hex.EncodeToString(hasher.Sum(nil)),
		PayloadBytes:  info.Size(),
	}
	for _, spec := range specs {
		if excluded[spec.name] {
			manifest.Excluded = append(manifest.Excluded, spec.name)
			continue
		}
		manifest.Tables = append(manifest.Tables, BackupTableInfo{Name: spec.name, Rows: counts[spec.name]})
	}
	manifestLine, err := json.Marshal(manifest)
	if err != nil {
		return BackupManifest{}, err
	}
	if _, err := w.Write([]byte(suibakMagic + "\n" + string(manifestLine) + "\n")); err != nil {
		return BackupManifest{}, err
	}
	if _, err := payload.Seek(0, io.SeekStart); err != nil {
		return BackupManifest{}, err
	}
	if _, err := io.Copy(w, payload); err != nil {
		return BackupManifest{}, err
	}
	return manifest, nil
}

func withBackupSnapshot(dbType string, db *gorm.DB, fn func(tx *gorm.DB) error) error {
	if dbType == config.DBPostgres {
		tx := db.Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if tx.Error != nil {
			return tx.Error
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Rollback().Error
	}
	// SQLite: a deferred read transaction under WAL sees one consistent
	// snapshot without taking the write lock away from the running panel.
	dsn := sqlitePath(db) + "?_busy_timeout=10000&_journal_mode=WAL&_cache_size=-200&_txlock=deferred"
	snapshotDB, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return err
	}
	if sqlDB, err := snapshotDB.DB(); err == nil {
		defer sqlDB.Close()
	}
	tx := snapshotDB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Rollback().Error
}

// sqlitePath returns the file path of the currently open SQLite database.
func sqlitePath(db *gorm.DB) string {
	if dial, ok := db.Dialector.(*sqlite.Dialector); ok && dial.DSN != "" {
		path := dial.DSN
		if i := strings.Index(path, "?"); i >= 0 {
			path = path[:i]
		}
		if path != "" {
			return path
		}
	}
	return config.GetDBPath()
}

// backupArtifactDir is where safety backups are written: next to the SQLite
// file, or the configured data folder for PostgreSQL.
func backupArtifactDir() string {
	db := GetDB()
	if db != nil {
		if _, ok := db.Dialector.(*sqlite.Dialector); ok {
			return filepath.Dir(sqlitePath(db))
		}
	}
	return config.GetDBFolderPath()
}

func exportBackupTable(tx *gorm.DB, spec backupTableSpec, w io.Writer) (int64, error) {
	rows, err := tx.Model(spec.model).Select(spec.columnNames()).Rows()
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	values := make([]any, len(spec.columns))
	ptrs := make([]any, len(spec.columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	batch := make([]json.RawMessage, 0, backupRowChunk)
	var total int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := enc.Encode(backupChunk{Table: spec.name, Rows: batch}); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return 0, err
		}
		raw, err := encodeBackupRow(spec, values)
		if err != nil {
			return 0, err
		}
		batch = append(batch, raw)
		total++
		if len(batch) == backupRowChunk {
			if err := flush(); err != nil {
				return 0, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := flush(); err != nil {
		return 0, err
	}
	return total, nil
}

type backupChunk struct {
	Table string            `json:"table"`
	Rows  []json.RawMessage `json:"rows"`
}

func encodeBackupRow(spec backupTableSpec, values []any) (json.RawMessage, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, col := range spec.columns {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, _ := json.Marshal(col.name)
		buf.Write(key)
		buf.WriteByte(':')
		if err := writeBackupValue(&buf, col.kind, values[i]); err != nil {
			return nil, fmt.Errorf("column %s: %w", col.name, err)
		}
	}
	buf.WriteByte('}')
	return json.RawMessage(buf.Bytes()), nil
}

func writeBackupValue(buf *bytes.Buffer, kind backupKind, value any) error {
	if value == nil {
		buf.WriteString("null")
		return nil
	}
	switch kind {
	case kindJSON:
		var raw []byte
		switch v := value.(type) {
		case []byte:
			raw = v
		case string:
			raw = []byte(v)
		default:
			return fmt.Errorf("unexpected JSON column type %T", value)
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			buf.WriteString("null")
			return nil
		}
		if !json.Valid(raw) {
			return errors.New("invalid JSON value")
		}
		buf.Write(raw)
	case kindString:
		s, ok := value.(string)
		if !ok {
			if b, okB := value.([]byte); okB {
				s = string(b)
			} else {
				return fmt.Errorf("unexpected string column type %T", value)
			}
		}
		encoded, _ := json.Marshal(s)
		buf.Write(encoded)
	case kindBool:
		var b bool
		switch v := value.(type) {
		case bool:
			b = v
		case int64:
			b = v != 0
		default:
			return fmt.Errorf("unexpected bool column type %T", value)
		}
		if b {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case kindInt:
		n, ok := toInt64(value)
		if !ok {
			return fmt.Errorf("unexpected integer column type %T", value)
		}
		buf.WriteString(strconv.FormatInt(n, 10))
	case kindUint:
		n, ok := toUint64(value)
		if !ok {
			return fmt.Errorf("unexpected unsigned column type %T", value)
		}
		buf.WriteString(strconv.FormatUint(n, 10))
	default:
		return errors.New("unknown column kind")
	}
	return nil
}

func toInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case int64:
		return v, true
	case int32:
		return int64(v), true
	case int:
		return int64(v), true
	case uint64:
		if v > 1<<63-1 {
			return 0, false
		}
		return int64(v), true
	case uint:
		return int64(v), true
	case float64:
		if v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	case []byte:
		n, err := strconv.ParseInt(string(v), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func toUint64(value any) (uint64, bool) {
	if n, ok := toInt64(value); ok {
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	}
	if v, ok := value.(uint64); ok {
		return v, true
	}
	return 0, false
}

func decodeBackupValue(kind backupKind, raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	switch kind {
	case kindJSON:
		if !json.Valid(trimmed) {
			return nil, errors.New("invalid JSON value")
		}
		return []byte(trimmed), nil
	case kindString:
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, errors.New("expected string value")
		}
		return s, nil
	case kindBool:
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return nil, errors.New("expected boolean value")
		}
		return b, nil
	case kindInt:
		n, err := strconv.ParseInt(string(trimmed), 10, 64)
		if err != nil {
			return nil, errors.New("expected integer value")
		}
		return n, nil
	case kindUint:
		u, err := strconv.ParseUint(string(trimmed), 10, 64)
		if err != nil || u > 1<<63-1 {
			return nil, errors.New("expected unsigned integer value")
		}
		return int64(u), nil
	}
	return nil, errors.New("unknown column kind")
}

func decodeBackupRow(spec backupTableSpec, raw json.RawMessage) ([]any, error) {
	var fields map[string]json.RawMessage
	inbound := spec.name == "inbounds"
	if inbound {
		var err error
		fields, err = decodeInboundBackupFields(raw)
		if err != nil {
			return nil, err
		}
	} else if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("row is not a JSON object: %w", err)
	}
	if len(fields) != len(spec.columns) {
		return nil, fmt.Errorf("row has %d columns, want %d", len(fields), len(spec.columns))
	}
	values := make([]any, len(spec.columns))
	var inboundType, inboundTag, inboundOptions any
	for i, col := range spec.columns {
		rawVal, ok := fields[col.name]
		if !ok {
			return nil, fmt.Errorf("row is missing column %q", col.name)
		}
		val, err := decodeBackupValue(col.kind, rawVal)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", col.name, err)
		}
		values[i] = val
		if inbound {
			switch col.name {
			case "type":
				inboundType = val
			case "tag":
				inboundTag = val
			case "options":
				inboundOptions = val
			}
		}
	}
	if inbound {
		if err := validateStoredInboundOptions(inboundType, inboundTag, inboundOptions); err != nil {
			return nil, err
		}
	}
	return values, nil
}

// openBackupPayload opens a .suibak, parses the header and returns a reader
// positioned at the start of the compressed payload.
func openBackupPayload(path string) (*os.File, *BackupManifest, io.Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, err
	}
	br := bufio.NewReader(f)
	magic, err := br.ReadString('\n')
	if err != nil {
		f.Close()
		return nil, nil, nil, errors.New("not an s-ui backup container")
	}
	if strings.TrimRight(magic, "\r\n") != suibakMagic {
		f.Close()
		return nil, nil, nil, errors.New("not an s-ui backup container")
	}
	manifestLine, err := br.ReadBytes('\n')
	if err != nil {
		f.Close()
		return nil, nil, nil, errors.New("backup manifest is truncated")
	}
	var manifest BackupManifest
	if err := json.Unmarshal(bytes.TrimSpace(manifestLine), &manifest); err != nil {
		f.Close()
		return nil, nil, nil, fmt.Errorf("invalid backup manifest: %w", err)
	}
	if manifest.Format != suibakFormat || manifest.FormatVersion != suibakFormatVersion {
		f.Close()
		return nil, nil, nil, fmt.Errorf("unsupported backup format %q version %d", manifest.Format, manifest.FormatVersion)
	}
	if manifest.DBType != config.DBSQLite && manifest.DBType != config.DBPostgres {
		f.Close()
		return nil, nil, nil, fmt.Errorf("unsupported backup database type %q", manifest.DBType)
	}
	if manifest.PayloadBytes < 0 {
		f.Close()
		return nil, nil, nil, errors.New("invalid backup payload size")
	}
	if len(manifest.PayloadSHA256) != 64 {
		f.Close()
		return nil, nil, nil, errors.New("backup manifest has no valid payload checksum")
	}
	if _, err := hex.DecodeString(manifest.PayloadSHA256); err != nil {
		f.Close()
		return nil, nil, nil, errors.New("backup manifest has an invalid payload checksum")
	}
	return f, &manifest, br, nil
}

// compareBackupVersions orders dotted numeric versions, returning -1, 0 or 1.
func compareBackupVersions(a, b string) (int, error) {
	parse := func(raw string) ([]int, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, errors.New("version is empty")
		}
		parts := strings.Split(raw, ".")
		out := make([]int, len(parts))
		for i, part := range parts {
			if part == "" {
				return nil, fmt.Errorf("invalid version %q", raw)
			}
			n, err := strconv.Atoi(part)
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid version %q", raw)
			}
			out[i] = n
		}
		return out, nil
	}
	av, err := parse(a)
	if err != nil {
		return 0, err
	}
	bv, err := parse(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < len(av) || i < len(bv); i++ {
		var ai, bi int
		if i < len(av) {
			ai = av[i]
		}
		if i < len(bv) {
			bi = bv[i]
		}
		if ai < bi {
			return -1, nil
		}
		if ai > bi {
			return 1, nil
		}
	}
	return 0, nil
}

// CheckRestoreCompatibility reports whether a backup can be restored into the
// currently configured database. Compatibility is decided by the backup's real
// table layout and the existing isolated upgrade path, not by requiring an
// exact application version or matching backend: older known layouts are
// normalized, cross-engine backups convert into the configured target, and
// newer versions or unknown layouts are refused before the caller stops the
// core. It does not look at the file extension.
func CheckRestoreCompatibility(manifest *BackupManifest) error {
	if manifest == nil {
		return errors.New("backup manifest is missing")
	}
	if _, err := config.GetDBType(); err != nil {
		return err
	}
	currentVersion := config.GetVersion()
	cmp, err := compareBackupVersions(manifest.SchemaVersion, currentVersion)
	if err != nil {
		return fmt.Errorf("invalid backup schema version %q: %w", manifest.SchemaVersion, err)
	}
	if cmp > 0 {
		return fmt.Errorf("backup schema version %s is newer than current version %s; downgrade is not supported", manifest.SchemaVersion, currentVersion)
	}
	specs, err := standaloneBackupSpecs()
	if err != nil {
		return err
	}
	if _, err := resolveBackupLayout(manifest, specs); err != nil {
		return err
	}
	return nil
}

func validateManifestTables(manifest *BackupManifest, specs []backupTableSpec) (map[string]backupTableSpec, error) {
	specByName, _, err := validateManifestTablesWithLayout(manifest, specs)
	return specByName, err
}

func validateManifestTablesWithLayout(manifest *BackupManifest, specs []backupTableSpec) (map[string]backupTableSpec, *backupLayout, error) {
	specByName := make(map[string]backupTableSpec, len(specs))
	for _, s := range specs {
		specByName[s.name] = s
	}
	excluded := make(map[string]bool, len(manifest.Excluded))
	for _, name := range manifest.Excluded {
		if _, ok := specByName[name]; !ok {
			return nil, nil, fmt.Errorf("backup excludes unknown table %q", name)
		}
		if excluded[name] {
			return nil, nil, fmt.Errorf("backup excludes table %q twice", name)
		}
		excluded[name] = true
	}
	included := make(map[string]bool, len(manifest.Tables))
	for _, table := range manifest.Tables {
		if _, ok := specByName[table.Name]; !ok {
			return nil, nil, fmt.Errorf("backup contains unknown table %q", table.Name)
		}
		if included[table.Name] {
			return nil, nil, fmt.Errorf("backup lists table %q twice", table.Name)
		}
		if excluded[table.Name] {
			return nil, nil, fmt.Errorf("backup table %q is both included and excluded", table.Name)
		}
		if table.Rows < 0 {
			return nil, nil, fmt.Errorf("backup lists a negative row count for %q", table.Name)
		}
		included[table.Name] = true
	}
	layout, err := resolveBackupLayout(manifest, specs)
	if err != nil {
		return nil, nil, err
	}
	return specByName, layout, nil
}

// InspectBackup validates the whole .suibak stream: header, manifest, payload
// SHA256 and size, whitelisted tables/columns and value types, and the row
// counts declared in the manifest. It returns the manifest for display before
// the operator confirms a restore.
func InspectBackup(path string) (*BackupManifest, error) {
	db := GetDB()
	specs, err := backupTableSpecs(db)
	if err != nil {
		return nil, err
	}
	return inspectBackupWithSpecs(path, specs)
}

// standaloneBackupSpecs parses the schema models without requiring a live
// configured database (CLI preflight / controlled migration).
func standaloneBackupSpecs() ([]backupTableSpec, error) {
	specDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return nil, err
	}
	if sqlDB, e := specDB.DB(); e == nil {
		defer sqlDB.Close()
	}
	return backupTableSpecs(specDB)
}

// InspectBackupFile validates a .suibak without consulting global DB state.
func InspectBackupFile(path string) (*BackupManifest, error) {
	specs, err := standaloneBackupSpecs()
	if err != nil {
		return nil, err
	}
	return inspectBackupWithSpecs(path, specs)
}

func inspectBackupWithSpecs(path string, specs []backupTableSpec) (*BackupManifest, error) {
	f, manifest, payloadReader, err := openBackupPayload(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	specByName, err := validateManifestTables(manifest, specs)
	if err != nil {
		return nil, err
	}
	expected := make(map[string]int64, len(manifest.Tables))
	for _, t := range manifest.Tables {
		expected[t.Name] = t.Rows
	}

	counting := &countingReader{r: payloadReader}
	hasher := sha256.New()
	tee := io.TeeReader(counting, hasher)
	gz, err := gzip.NewReader(tee)
	if err != nil {
		return nil, fmt.Errorf("backup payload is corrupt: %w", err)
	}
	dec := json.NewDecoder(gz)
	counts := make(map[string]int64, len(expected))
	for {
		var chunk backupChunk
		err := dec.Decode(&chunk)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("backup payload is corrupt: %w", err)
		}
		spec, ok := specByName[chunk.Table]
		if !ok || !manifestHasTable(manifest, chunk.Table) {
			return nil, fmt.Errorf("backup payload contains unexpected table %q", chunk.Table)
		}
		if len(chunk.Rows) > maxBackupChunkRows {
			return nil, fmt.Errorf("backup payload chunk for %q is too large", chunk.Table)
		}
		counts[chunk.Table] += int64(len(chunk.Rows))
		if counts[chunk.Table] > expected[chunk.Table] {
			return nil, fmt.Errorf("backup payload has more rows than declared for %q", chunk.Table)
		}
		for _, row := range chunk.Rows {
			if _, err := decodeBackupRow(spec, row); err != nil {
				return nil, fmt.Errorf("backup payload row for %q: %w", chunk.Table, err)
			}
		}
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("backup payload is corrupt: %w", err)
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return nil, err
	}
	if counting.n != manifest.PayloadBytes {
		return nil, fmt.Errorf("backup payload size %d does not match manifest %d", counting.n, manifest.PayloadBytes)
	}
	if hex.EncodeToString(hasher.Sum(nil)) != manifest.PayloadSHA256 {
		return nil, errors.New("backup payload checksum does not match manifest")
	}
	for name, want := range expected {
		if counts[name] != want {
			return nil, fmt.Errorf("backup payload has %d rows for %q, manifest says %d", counts[name], name, want)
		}
	}
	return manifest, nil
}

func manifestHasTable(manifest *BackupManifest, name string) bool {
	for _, t := range manifest.Tables {
		if t.Name == name {
			return true
		}
	}
	return false
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

type RestoreResult struct {
	Manifest     BackupManifest
	SafetyBackup string
}

// RestoreBackup validates the file, checks it belongs to the configured
// backend and version, writes a safety backup of the current database, then
// restores inside one transaction through temporary staging tables. Any error
// rolls the transaction back, leaving the live data untouched.
func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// afterSafetyBackupHook is a test seam used to verify that concurrent writes
// are blocked between the safety backup and the switch. Nil in production.
var afterSafetyBackupHook func()

// RestoreBeforeOpenHook is a test seam invoked immediately before a restore
// reopens the backup file (after validation/confirmation), to inject a
// post-validation file swap or payload rewrite in tests. Nil in production.
var RestoreBeforeOpenHook func(path string)

// MigrationCommitHook is a test seam for controlled cross-database migration:
// it runs after all target validations but before the target transaction
// commits, so an injected error proves rollback leaves source/target intact.
var MigrationCommitHook func() error

// MigrationCommitFunc wraps tx.Commit so tests can simulate a lost/uncertain
// commit response while the database may have committed. Default commits.
var MigrationCommitFunc = func(tx *gorm.DB) error { return tx.Commit().Error }

// RestoreBackup validates the file, checks it belongs to the configured
// backend and version, then restores inside one transaction. The restored
// tables are locked before the safety backup is written, so the safety backup
// and the data being replaced share one consistency boundary: every committed
// write is either in the safety backup or executed after the restore commits,
// never silently overwritten. Any error rolls the transaction back and keeps
// the live data untouched.
//
// This legacy entry point has no externally confirmed manifest; callers that
// previewed/confirmed one specific file must use RestoreBackupConfirmed so a
// file swapped after the outer confirmation cannot be restored instead.
func RestoreBackup(path string) (RestoreResult, error) {
	return restoreBackup(path, nil, nil)
}

// RestoreBackupConfirmed restores path only if the current file still matches
// the exact immutable manifest the operator previewed and confirmed. For
// legacy 16-20 table packages (unlabeled or s-ui-20) confirmed must be the
// original historical manifest, not the normalized s-ui-21 manifest generated
// internally after upgrade. The confirmed manifest
// is cloned and carried through normalization and the existing reopened-stream
// validation/import checks, so the single inner validation protects the
// confirmed content even if the path changes again.
func RestoreBackupConfirmed(path string, confirmed *BackupManifest) (RestoreResult, error) {
	if confirmed == nil {
		return RestoreResult{}, errors.New("confirmed backup manifest is required")
	}
	return restoreBackup(path, confirmed, nil)
}

// RestoreVerifyCallbacks are explicit verification hooks for callers that
// must guard a restore with their own transactional invariants. Nil fields
// preserve the existing restore behavior. PreSwitchVerify/AfterLockVerify run
// before the target tables are replaced; AfterSafetyVerify runs after the
// safety backup is written; Verify runs after the backup rows are installed
// and before the transaction commits. Any error rolls the transaction back.
type RestoreVerifyCallbacks struct {
	PreSwitchVerify   func(tx *gorm.DB) error
	AfterLockVerify   func(tx *gorm.DB) error
	AfterSafetyVerify func(tx *gorm.DB) error
	Verify            func(tx *gorm.DB) error
}

// RestoreBackupConfirmedWithVerify is the explicit-manifest restore path with
// caller-supplied transaction verification callbacks. The default
// RestoreBackupConfirmed entry point keeps its original behavior.
func RestoreBackupConfirmedWithVerify(path string, confirmed *BackupManifest, callbacks RestoreVerifyCallbacks) (RestoreResult, error) {
	if confirmed == nil {
		return RestoreResult{}, errors.New("confirmed backup manifest is required")
	}
	return restoreBackup(path, confirmed, &callbacks)
}

func cloneBackupManifestForRestore(confirmed *BackupManifest) *BackupManifest {
	if confirmed == nil {
		return nil
	}
	copied := *confirmed
	// slices.Clone preserves nil vs non-nil zero-length slices exactly; an
	// explicit "excluded":[] in a valid backup must not become nil and fail
	// DeepEqual against the freshly parsed manifest.
	copied.Excluded = slices.Clone(confirmed.Excluded)
	copied.Tables = slices.Clone(confirmed.Tables)
	return &copied
}

func restoreBackup(path string, confirmed *BackupManifest, callbacks *RestoreVerifyCallbacks) (RestoreResult, error) {
	expected := cloneBackupManifestForRestore(confirmed)
	manifest, err := InspectBackup(path)
	if err != nil {
		return RestoreResult{}, err
	}
	if expected != nil && !reflect.DeepEqual(manifest, expected) {
		return RestoreResult{Manifest: *expected}, errors.New("backup file changed after confirmation; refusing to restore")
	}
	if expected == nil {
		expected = manifest
	}
	if err := CheckRestoreCompatibility(expected); err != nil {
		return RestoreResult{}, err
	}
	db := GetDB()
	specs, err := backupTableSpecs(db)
	if err != nil {
		return RestoreResult{}, err
	}
	normPath, normManifest, cleanup, err := normalizeLegacyBackup(path, expected, specs)
	if err != nil {
		return RestoreResult{Manifest: *expected}, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	safety, err := restoreBackupInTransaction(normPath, normManifest, callbacks)
	resultManifest := *normManifest
	// The restored rows now live in the configured target backend; report that
	// backend in the result even when the uploaded package came from the other
	// engine (the confirmed/preview manifest remains the source package).
	if currentType, typeErr := config.GetDBType(); typeErr == nil {
		resultManifest.DBType = currentType
	}
	if err != nil {
		return RestoreResult{Manifest: resultManifest, SafetyBackup: safety}, err
	}
	return RestoreResult{Manifest: resultManifest, SafetyBackup: safety}, nil
}

func writeSafetyBackupWithTx(tx *gorm.DB, dbType string, specs []backupTableSpec) (string, error) {
	return writeSafetyBackupWithTxDir(tx, dbType, specs, backupArtifactDir())
}

func writeSafetyBackupWithTxDir(tx *gorm.DB, dbType string, specs []backupTableSpec, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "pre-restore-*.suibak")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if _, err := buildBackupWithTx(tx, dbType, specs, map[string]bool{}, f); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	if err := syncDirectory(dir); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

func restoreBackupInTransaction(path string, manifest *BackupManifest, callbacks *RestoreVerifyCallbacks) (string, error) {
	db := GetDB()
	dbType, err := config.GetDBType()
	if err != nil {
		return "", err
	}
	specs, err := backupTableSpecs(db)
	if err != nil {
		return "", err
	}
	var preSwitch, afterLock, afterSafety, verify func(tx *gorm.DB) error
	if callbacks != nil {
		preSwitch = callbacks.PreSwitchVerify
		afterLock = callbacks.AfterLockVerify
		afterSafety = callbacks.AfterSafetyVerify
		verify = callbacks.Verify
	}
	return restoreBackupInTransactionOnDB(db, dbType, path, manifest, specs, backupArtifactDir(), true, false, verify, preSwitch, afterLock, afterSafety, true)
}

// restoreBackupInTransactionOnDB restores one validated .suibak into an
// explicit target handle inside one transaction. "postgres" selects PostgreSQL
// locking/sequence behaviour; SQLite handles composite tables without an id.
// clearExcluded is set for direct restore so tables omitted from the backup are
// emptied instead of leaving the target's old rows mixed with restored data;
// controlled migration keeps its explicit preserve semantics.
func restoreBackupInTransactionOnDB(db *gorm.DB, targetType, path string, manifest *BackupManifest, specs []backupTableSpec, safetyDir string, writeSafety bool, prepareSchema bool, verify func(tx *gorm.DB) error, preSwitchVerify func(tx *gorm.DB) error, afterLockVerify func(tx *gorm.DB) error, afterSafetyVerify func(tx *gorm.DB) error, clearExcluded bool) (string, error) {
	specByName, layout, err := validateManifestTablesWithLayout(manifest, specs)
	if err != nil {
		return "", err
	}
	expected := make(map[string]int64, len(manifest.Tables))
	for _, t := range manifest.Tables {
		expected[t.Name] = t.Rows
	}

	if RestoreBeforeOpenHook != nil {
		RestoreBeforeOpenHook(path)
	}
	f, openedManifest, payloadReader, err := openBackupPayload(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if manifest == nil || !reflect.DeepEqual(*openedManifest, *manifest) {
		return "", errors.New("backup file changed after confirmation; refusing to restore")
	}

	tx := db.Begin()
	if tx.Error != nil {
		return "", tx.Error
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()
	if targetType == config.DBPostgres {
		if err := tx.Exec("SET LOCAL search_path TO public").Error; err != nil {
			return "", fmt.Errorf("setting target search_path: %w", err)
		}
	}
	if !prepareSchema {
		if err := verifyRestoreTargetSchema(tx, specs); err != nil {
			return "", err
		}
	}
	if preSwitchVerify != nil {
		if err := preSwitchVerify(tx); err != nil {
			return "", err
		}
	}
	if prepareSchema {
		if err := tx.AutoMigrate(schemaModels()...); err != nil {
			return "", fmt.Errorf("preparing target schema: %w", err)
		}
		if err := ensureDataSchema(tx); err != nil {
			return "", fmt.Errorf("preparing target constraints: %w", err)
		}
	}

	postgres := targetType == config.DBPostgres
	// Lock the tables being replaced before the safety backup is written.
	// SQLite already holds the write lock from BEGIN IMMEDIATE in this
	// transaction; PostgreSQL needs the explicit lock here.
	if postgres {
		for _, table := range manifest.Tables {
			if err := tx.Exec("LOCK TABLE " + quoteIdentifier(table.Name) + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
				return "", fmt.Errorf("locking %s: %w", table.Name, err)
			}
		}
	}
	if afterLockVerify != nil {
		if err := afterLockVerify(tx); err != nil {
			return "", err
		}
	}

	safetyPath := ""
	if writeSafety {
		safetyPath, err = writeSafetyBackupWithTxDir(tx, targetType, specs, safetyDir)
		if err != nil {
			return "", fmt.Errorf("writing safety backup: %w", err)
		}
		if _, err := inspectBackupWithSpecs(safetyPath, specs); err != nil {
			os.Remove(safetyPath)
			return "", fmt.Errorf("validating safety backup: %w", err)
		}
	}
	if afterSafetyBackupHook != nil {
		afterSafetyBackupHook()
	}
	if afterSafetyVerify != nil {
		if err := afterSafetyVerify(tx); err != nil {
			return safetyPath, err
		}
	}

	suffix := strconv.FormatInt(time.Now().UnixNano()&0xffffff, 16)
	staging := make(map[string]string, len(manifest.Tables))
	for _, table := range manifest.Tables {
		spec := specByName[table.Name]
		tmp := "sui_restore_" + suffix + "_" + spec.name
		staging[spec.name] = tmp
		cols := make([]string, len(spec.columns))
		for i, c := range spec.columns {
			cols[i] = quoteIdentifier(c.name)
		}
		colList := strings.Join(cols, ",")
		createSQL := fmt.Sprintf("CREATE TEMP TABLE %s AS SELECT %s FROM %s WHERE 1=0",
			quoteIdentifier(tmp), colList, quoteIdentifier(spec.name))
		if err := tx.Exec(createSQL).Error; err != nil {
			return safetyPath, fmt.Errorf("creating staging table for %s: %w", spec.name, err)
		}
	}

	counting := &countingReader{r: payloadReader}
	hasher := sha256.New()
	tee := io.TeeReader(counting, hasher)
	gz, err := gzip.NewReader(tee)
	if err != nil {
		return safetyPath, fmt.Errorf("backup payload is corrupt: %w", err)
	}
	dec := json.NewDecoder(gz)
	imported := make(map[string]int64, len(manifest.Tables))
	for {
		var chunk backupChunk
		err := dec.Decode(&chunk)
		if err == io.EOF {
			break
		}
		if err != nil {
			return safetyPath, fmt.Errorf("backup payload is corrupt: %w", err)
		}
		if !manifestHasTable(manifest, chunk.Table) {
			return safetyPath, fmt.Errorf("backup payload contains unexpected table %q", chunk.Table)
		}
		if len(chunk.Rows) > maxBackupChunkRows {
			return safetyPath, fmt.Errorf("backup payload chunk for %q is too large", chunk.Table)
		}
		spec := specByName[chunk.Table]
		imported[chunk.Table] += int64(len(chunk.Rows))
		if imported[chunk.Table] > expected[chunk.Table] {
			return safetyPath, fmt.Errorf("backup payload has more rows than declared for %q", chunk.Table)
		}
		rows := make([][]any, 0, len(chunk.Rows))
		for _, rawRow := range chunk.Rows {
			vals, err := decodeBackupRow(spec, rawRow)
			if err != nil {
				return safetyPath, fmt.Errorf("backup payload row for %q: %w", chunk.Table, err)
			}
			rows = append(rows, vals)
		}
		if err := insertBackupRows(tx, staging[spec.name], spec, rows); err != nil {
			return safetyPath, fmt.Errorf("importing %s: %w", chunk.Table, err)
		}
	}
	if err := gz.Close(); err != nil {
		return safetyPath, fmt.Errorf("backup payload is corrupt: %w", err)
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return safetyPath, fmt.Errorf("backup payload is corrupt: %w", err)
	}
	if counting.n != manifest.PayloadBytes {
		return safetyPath, fmt.Errorf("backup payload size %d does not match confirmed manifest %d; backup file changed after confirmation", counting.n, manifest.PayloadBytes)
	}
	if hex.EncodeToString(hasher.Sum(nil)) != manifest.PayloadSHA256 {
		return safetyPath, errors.New("backup payload checksum does not match confirmed manifest; backup file changed after confirmation")
	}
	for name, want := range expected {
		if imported[name] != want {
			return safetyPath, fmt.Errorf("backup payload has %d rows for %q, manifest says %d", imported[name], name, want)
		}
	}

	// Verify every staged table before touching the live tables.
	for _, table := range manifest.Tables {
		var count int64
		if err := tx.Raw("SELECT COUNT(*) FROM " + quoteIdentifier(staging[table.Name])).Scan(&count).Error; err != nil {
			return safetyPath, err
		}
		if count != expected[table.Name] {
			return safetyPath, fmt.Errorf("staged %s has %d rows, wrote %d", table.Name, count, expected[table.Name])
		}
	}

	touched := make([]backupTableSpec, 0, len(manifest.Tables)+len(manifest.Excluded))
	for _, table := range manifest.Tables {
		spec := specByName[table.Name]
		touched = append(touched, spec)
		cols := make([]string, len(spec.columns))
		for i, c := range spec.columns {
			cols[i] = quoteIdentifier(c.name)
		}
		colList := strings.Join(cols, ",")
		tableName := quoteIdentifier(spec.name)
		tmpName := quoteIdentifier(staging[spec.name])
		if err := tx.Exec("DELETE FROM " + tableName).Error; err != nil {
			return safetyPath, fmt.Errorf("clearing %s: %w", spec.name, err)
		}
		if err := tx.Exec(fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM %s", tableName, colList, colList, tmpName)).Error; err != nil {
			return safetyPath, fmt.Errorf("switching %s: %w", spec.name, err)
		}
	}
	if clearExcluded {
		for _, name := range manifest.Excluded {
			spec := specByName[name]
			touched = append(touched, spec)
			if err := tx.Exec("DELETE FROM " + quoteIdentifier(spec.name)).Error; err != nil {
				return safetyPath, fmt.Errorf("clearing excluded %s: %w", spec.name, err)
			}
		}
	}
	for _, spec := range touched {
		if !backupSpecHasColumn(spec, "id") {
			// Composite-key tables have no sequence entry.
			continue
		}
		if postgres {
			if err := resetPostgresSequence(tx, spec.name); err != nil {
				return safetyPath, fmt.Errorf("resetting sequence for %s: %w", spec.name, err)
			}
			continue
		}
		var maxID sql.NullInt64
		if err := tx.Raw("SELECT MAX(\"id\") FROM " + quoteIdentifier(spec.name)).Row().Scan(&maxID); err != nil {
			return safetyPath, err
		}
		if !maxID.Valid {
			if err := tx.Exec("DELETE FROM sqlite_sequence WHERE name = ?", spec.name).Error; err != nil {
				return safetyPath, err
			}
			continue
		}
		if err := tx.Exec("UPDATE sqlite_sequence SET seq = ? WHERE name = ?", maxID.Int64, spec.name).Error; err != nil {
			return safetyPath, err
		}
		if err := tx.Exec("INSERT INTO sqlite_sequence (name, seq) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = ?)", spec.name, maxID.Int64, spec.name).Error; err != nil {
			return safetyPath, err
		}
	}

	for _, table := range manifest.Tables {
		var count int64
		if err := tx.Raw("SELECT COUNT(*) FROM " + quoteIdentifier(table.Name)).Scan(&count).Error; err != nil {
			return safetyPath, err
		}
		if count != expected[table.Name] {
			return safetyPath, fmt.Errorf("restored %s has %d rows, manifest says %d", table.Name, count, expected[table.Name])
		}
	}
	if clearExcluded {
		for _, name := range manifest.Excluded {
			var count int64
			if err := tx.Raw("SELECT COUNT(*) FROM " + quoteIdentifier(name)).Scan(&count).Error; err != nil {
				return safetyPath, err
			}
			if count != 0 {
				return safetyPath, fmt.Errorf("excluded %s still has %d rows after clearing", name, count)
			}
		}
	}

	for _, tmp := range staging {
		if err := tx.Exec("DROP TABLE " + quoteIdentifier(tmp)).Error; err != nil {
			return safetyPath, err
		}
	}
	// A verified layout-20/21 package carries authoritative relation/binding/
	// usage tables even when historical markers are absent (for example an old
	// package whose marker row was removed). Record the missing minimal layout
	// state inside this same transaction after the original manifest row-count
	// verification, so a later InitDB does not re-authorize old JSON/columns.
	if err := ensureAuthoritativeLayoutMarkers(tx, layout.Key, manifest.Excluded, clearExcluded); err != nil {
		return safetyPath, err
	}
	if clearExcluded {
		if err := setDataMarker(tx, "version", config.GetVersion()); err != nil {
			return safetyPath, fmt.Errorf("recording current schema version: %w", err)
		}
	}
	if verify != nil {
		if err := verify(tx); err != nil {
			return safetyPath, err
		}
	}
	if MigrationCommitHook != nil {
		if err := MigrationCommitHook(); err != nil {
			return safetyPath, err
		}
	}
	if err := MigrationCommitFunc(tx); err != nil {
		return safetyPath, &migrationCommitUncertainError{err: err}
	}
	committed = true
	return safetyPath, nil
}

type migrationCommitUncertainError struct{ err error }

func (e *migrationCommitUncertainError) Error() string { return e.err.Error() }
func (e *migrationCommitUncertainError) Unwrap() error { return e.err }

func insertBackupRows(tx *gorm.DB, stagingTable string, spec backupTableSpec, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	cols := make([]string, len(spec.columns))
	for i, c := range spec.columns {
		cols[i] = quoteIdentifier(c.name)
	}
	colList := strings.Join(cols, ",")
	placeholders := "(" + strings.TrimSuffix(strings.Repeat("?,", len(spec.columns)), ",") + ")"
	maxRows := restoreInsertVarBudget / len(spec.columns)
	if maxRows < 1 {
		maxRows = 1
	}
	tableName := quoteIdentifier(stagingTable)
	for start := 0; start < len(rows); start += maxRows {
		end := start + maxRows
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		var sb strings.Builder
		sb.WriteString("INSERT INTO ")
		sb.WriteString(tableName)
		sb.WriteString(" (")
		sb.WriteString(colList)
		sb.WriteString(") VALUES ")
		args := make([]any, 0, len(batch)*len(spec.columns))
		for i, row := range batch {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(placeholders)
			args = append(args, row...)
		}
		if err := tx.Exec(sb.String(), args...).Error; err != nil {
			return err
		}
	}
	return nil
}

func backupSpecHasColumn(spec backupTableSpec, name string) bool {
	for _, c := range spec.columns {
		if c.name == name {
			return true
		}
	}
	return false
}

// resetPostgresSequence makes the next generated id follow the restored rows.
// setval() is not transactional in PostgreSQL (a later rollback would leave the
// sequence ahead or behind the real rows); ALTER SEQUENCE ... RESTART WITH is
// transactional and rolls back with the restore.
func resetPostgresSequence(tx *gorm.DB, table string) error {
	qualified := `public.` + quoteIdentifier(table)
	var nsp, seq string
	err := tx.Raw(`SELECT n.nspname, c.relname
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = pg_get_serial_sequence(?, 'id')::regclass`, qualified).Row().Scan(&nsp, &seq)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	var maxID sql.NullInt64
	if err := tx.Raw("SELECT MAX(\"id\") FROM " + quoteIdentifier(table)).Row().Scan(&maxID); err != nil {
		return err
	}
	next := int64(1)
	if maxID.Valid {
		next = maxID.Int64 + 1
	}
	return tx.Exec("ALTER SEQUENCE " + quoteIdentifier(nsp) + "." + quoteIdentifier(seq) + " RESTART WITH " + strconv.FormatInt(next, 10)).Error
}
