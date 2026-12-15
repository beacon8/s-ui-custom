package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

// currentBackupLayout identifies the exact 20-table schema written by current
// BuildBackup/BuildBackupFromDB output. It is independent from the release
// version (which intentionally stayed 1.9.0 across phases 02/03), so a new
// package missing a table can never be mistaken for a historical layout.
const currentBackupLayout = "s-ui-20"

// legacyBaseTables is the confirmed 01F/16-table layout (before client_inbounds).
var legacyBaseTables = []string{
	"settings", "tls", "inbounds", "outbounds", "services", "endpoints",
	"users", "tokens", "stats", "clients", "changes", "import_batches",
	"subscription_groups", "subscription_members", "relay_plans",
	"subscription_relay_bindings",
}

type backupLayout struct {
	Key    string
	Tables map[string]bool
	Legacy bool
}

func (l *backupLayout) has(table string) bool { return l.Tables[table] }

func legacyLayouts() []*backupLayout {
	base := append([]string(nil), legacyBaseTables...)
	mk := func(key string, extra ...string) *backupLayout {
		tables := make(map[string]bool, len(base)+len(extra))
		for _, t := range base {
			tables[t] = true
		}
		for _, t := range extra {
			tables[t] = true
		}
		return &backupLayout{Key: key, Tables: tables, Legacy: key != "20"}
	}
	return []*backupLayout{
		mk("16"),
		mk("17", "client_inbounds"),
		mk("18", "client_inbounds", "client_egress_bindings"),
		mk("19", "client_inbounds", "client_egress_bindings", "client_usage"),
		mk("20", "client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies"),
	}
}

func tableSetFromSpecs(specs []backupTableSpec) map[string]bool {
	out := make(map[string]bool, len(specs))
	for _, spec := range specs {
		out[spec.name] = true
	}
	return out
}

func sameTableSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for name := range a {
		if !b[name] {
			return false
		}
	}
	return true
}

func missingTableNames(current map[string]bool, seen map[string]bool) []string {
	var missing []string
	for name := range current {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return missing
}

// resolveBackupLayout determines the exact historical/current schema layout of
// a validated manifest. Explicit current-layout manifests stay strict; old
// (unlabeled) manifests are accepted only when their included+excluded table
// set exactly equals one confirmed released layout (16/17/18/19), plus the
// complete current 20-table set for pre-marker current backups.
// currentCriticalStateTables must stay on the same source side as
// client_idempotencies in a current-layout backup: restoring idempotency
// results whose actor/customer state was excluded (or preserving target
// idempotency keys while replacing actor/customer state) would mix two
// databases. Excluding idempotency together with all of these tables is
// consistent because both sides stay on the target.
var currentCriticalStateTables = map[string]bool{
	"clients":                     true,
	"users":                       true,
	"settings":                    true,
	"tokens":                      true,
	"import_batches":              true,
	"subscription_groups":         true,
	"subscription_members":        true,
	"subscription_relay_bindings": true,
	"client_inbounds":             true,
	"client_egress_bindings":      true,
	"client_usage":                true,
}

func validateCurrentLayoutExclusionSet(excluded map[string]bool) error {
	idemExcluded := excluded["client_idempotencies"]
	if !idemExcluded {
		for name := range currentCriticalStateTables {
			if excluded[name] {
				return fmt.Errorf("current layout backup includes client_idempotencies but excludes customer/admin state table %q; refusing to mix restored idempotency results with another database's state", name)
			}
		}
		return nil
	}
	for name := range currentCriticalStateTables {
		if !excluded[name] {
			return fmt.Errorf("current layout backup excludes client_idempotencies but includes customer/admin state table %q; refusing to mix restored state with another database's idempotency results", name)
		}
	}
	return nil
}

func validateCurrentBackupExclusions(excludedNames []string) error {
	excluded := make(map[string]bool, len(excludedNames))
	for _, name := range excludedNames {
		excluded[name] = true
	}
	return validateCurrentLayoutExclusionSet(excluded)
}

func resolveBackupLayout(manifest *BackupManifest, specs []backupTableSpec) (*backupLayout, error) {
	if manifest == nil {
		return nil, errors.New("backup manifest is missing")
	}
	currentSet := tableSetFromSpecs(specs)
	included := make(map[string]bool)
	seen := make(map[string]bool)
	for _, t := range manifest.Tables {
		included[t.Name] = true
		seen[t.Name] = true
	}
	for _, name := range manifest.Excluded {
		seen[name] = true
	}
	if manifest.SchemaLayout != "" {
		if manifest.SchemaLayout != currentBackupLayout {
			return nil, fmt.Errorf("unsupported backup schema layout %q", manifest.SchemaLayout)
		}
		if !sameTableSet(seen, currentSet) {
			missing := missingTableNames(currentSet, seen)
			if len(missing) > 0 {
				return nil, fmt.Errorf("backup manifest is missing tables: %s", strings.Join(missing, ", "))
			}
			return nil, errors.New("backup manifest table set does not match its schema layout")
		}
		if err := validateCurrentLayoutExclusionSet(excludedSetFromManifest(manifest)); err != nil {
			return nil, err
		}
		return &backupLayout{Key: "20", Tables: currentSet, Legacy: false}, nil
	}
	// No layout marker: accept only an exact confirmed layout.
	for _, layout := range legacyLayouts() {
		if sameTableSet(seen, layout.Tables) {
			if layout.Key == "20" {
				// An unlabeled 20-table package is current only when the
				// idempotency table and all required phase-02 tables are really
				// present in payload; otherwise it is indistinguishable from
				// an old layout with a fabricated exclusion.
				for _, required := range []string{"client_idempotencies", "client_inbounds", "client_egress_bindings", "client_usage"} {
					if !included[required] {
						return nil, fmt.Errorf("unlabeled 20-table backup has %q only in excluded, indistinguishable from a legacy layout with a fabricated exclusion; run preflight/upgrade source and create a marked backup", required)
					}
				}
				if err := validateCurrentLayoutExclusionSet(excludedSetFromManifest(manifest)); err != nil {
					return nil, err
				}
			} else if err := legacyExclusionsSafeForRebuild(manifest); err != nil {
				return nil, err
			}
			return layout, nil
		}
	}
	missing := missingTableNames(currentSet, seen)
	if len(missing) > 0 {
		return nil, fmt.Errorf("backup manifest is missing tables: %s", strings.Join(missing, ", "))
	}
	return nil, errors.New("backup manifest table set does not match any confirmed schema layout")
}

// legacyExclusionsSafeForRebuild rejects legacy backups that exclude tables
// used as inputs to the controlled upgrade/backfill; otherwise normalization
// would treat preserved target rows as absent and derive empty dependent tables.
func excludedSetFromManifest(manifest *BackupManifest) map[string]bool {
	out := make(map[string]bool, len(manifest.Excluded))
	for _, name := range manifest.Excluded {
		out[name] = true
	}
	return out
}

func legacyExclusionsSafeForRebuild(manifest *BackupManifest) error {
	for _, name := range manifest.Excluded {
		switch name {
		case "clients", "inbounds", "outbounds", "import_batches", "settings":
			return fmt.Errorf("legacy backup excludes table %q which is required to rebuild current relations/bindings/usage; upgrade the source and create a current backup instead", name)
		case "client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies":
			return fmt.Errorf("legacy backup excludes derived table %q; preserving target rows would be ambiguous and inconsistent with restored legacy data; upgrade the source and create a current backup instead", name)
		}
	}
	return nil
}

// normalizeLegacyBackup restores an old-layout backup into an isolated current
// SQLite staging database, runs the existing marker-based data migration
// (rebuilding client_inbounds/client_egress_bindings/client_usage from the old
// data where the layout lacked those tables), and emits a current-layout
// .suibak. The source backup file is never modified. Current-layout backups
// take the original fast path with no temporary copy.
func normalizeLegacyBackup(path string, manifest *BackupManifest, specs []backupTableSpec) (string, *BackupManifest, func(), error) {
	layout, err := resolveBackupLayout(manifest, specs)
	if err != nil {
		return "", nil, nil, err
	}
	if !layout.Legacy {
		return path, manifest, nil, nil
	}
	if err := legacyExclusionsSafeForRebuild(manifest); err != nil {
		return "", nil, nil, err
	}
	workDir, err := os.MkdirTemp("", "s-ui-schema-compat-*")
	if err != nil {
		return "", nil, nil, err
	}
	if err := os.Chmod(workDir, 0o700); err != nil {
		os.RemoveAll(workDir)
		return "", nil, nil, err
	}
	cleanup := func() { os.RemoveAll(workDir) }
	stagingPath := filepath.Join(workDir, "normalize.db")
	stagingDB, err := createEmptyCurrentSQLite(stagingPath)
	if err != nil {
		cleanup()
		return "", nil, nil, err
	}
	defer closeGorm(stagingDB)
	if _, err := restoreBackupInTransactionOnDB(stagingDB, config.DBSQLite, path, manifest, specs, workDir, false, false, nil, nil, nil, nil); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("staging legacy backup for upgrade: %w", err)
	}
	// Clear markers for steps whose table did not exist in the legacy layout so
	// the existing controlled backfill runs; markers for present tables remain
	// authoritative.
	var clearMarkers []string
	if !layout.has("client_inbounds") {
		clearMarkers = append(clearMarkers, dataMarker02A)
	}
	if !layout.has("client_egress_bindings") {
		clearMarkers = append(clearMarkers, dataMarker02B, "migration_02b_conflicts")
	}
	if !layout.has("client_usage") {
		clearMarkers = append(clearMarkers, dataMarker02C)
	}
	if len(clearMarkers) > 0 {
		if err := stagingDB.Where("key IN ?", clearMarkers).Delete(&model.Setting{}).Error; err != nil {
			cleanup()
			return "", nil, nil, fmt.Errorf("clearing legacy migration markers: %w", err)
		}
	}
	if err := ensureDataSchema(stagingDB); err != nil {
		cleanup()
		return "", nil, nil, err
	}
	if err := runDataMigration(stagingDB, config.DBSQLite); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("upgrading legacy backup in isolated staging: %w", err)
	}
	exclude := strings.Join(manifest.Excluded, ",")
	normPath := filepath.Join(workDir, "normalized.suibak")
	f, err := os.OpenFile(normPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		cleanup()
		return "", nil, nil, err
	}
	normManifest, err := BuildBackupFromDB(stagingDB, config.DBSQLite, exclude, f)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		cleanup()
		if err != nil {
			return "", nil, nil, err
		}
		return "", nil, nil, closeErr
	}
	// Preserve the original backup backend tag in the normalized container.
	if manifest.DBType != "" && manifest.DBType != normManifest.DBType {
		if err := setBackupManifestField(normPath, "dbType", manifest.DBType); err != nil {
			cleanup()
			return "", nil, nil, err
		}
		normManifest.DBType = manifest.DBType
	}
	// Validate the normalized stream and ensure it is a current-layout backup.
	if _, err := InspectBackupFile(normPath); err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("validating normalized backup: %w", err)
	}
	closeGorm(stagingDB)
	stagingDB = nil
	if normManifest.SchemaLayout != currentBackupLayout {
		cleanup()
		return "", nil, nil, errors.New("normalized backup did not receive the current layout marker")
	}
	return normPath, &normManifest, cleanup, nil
}

func setBackupManifestField(path, key string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	first := bytes.IndexByte(data, '\n')
	if first < 0 {
		return errors.New("invalid backup container")
	}
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	if second < 0 {
		return errors.New("invalid backup manifest")
	}
	var manifest map[string]any
	if err := json.Unmarshal(rest[:second], &manifest); err != nil {
		return err
	}
	manifest[key] = value
	line, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	out.Write(data[:first+1])
	out.Write(line)
	out.WriteByte('\n')
	out.Write(rest[second+1:])
	return os.WriteFile(path, out.Bytes(), 0o600)
}

// verifyRestoreTargetSchema protects same-library restore from writing a
// current-layout backup into an older or unfamiliar target schema. Migration
// targets that explicitly prepare/upgrade their schema in one locked
// transaction skip this check.
func verifyRestoreTargetSchema(tx *gorm.DB, specs []backupTableSpec) error {
	known := make(map[string]bool, len(specs))
	for _, spec := range specs {
		known[spec.name] = true
	}
	tables, err := tx.Migrator().GetTables()
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(tables))
	for _, table := range tables {
		if strings.HasPrefix(table, "sqlite_") || strings.HasPrefix(table, "pg_") {
			continue
		}
		if !known[table] {
			return fmt.Errorf("target database contains unknown table %q; refusing to restore into an unfamiliar schema", table)
		}
		present[table] = true
	}
	var missing []string
	for _, spec := range specs {
		if !present[spec.name] {
			missing = append(missing, spec.name)
			continue
		}
		columnTypes, err := tx.Migrator().ColumnTypes(spec.model)
		if err != nil {
			return fmt.Errorf("reading target schema for %s: %w", spec.name, err)
		}
		cols := make(map[string]bool, len(columnTypes))
		for _, ct := range columnTypes {
			cols[ct.Name()] = true
		}
		for _, col := range spec.columns {
			if !cols[col.name] {
				return fmt.Errorf("target database table %s is missing column %s; upgrade the target schema before restoring", spec.name, col.name)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("target database schema is older than current backup layout (missing tables: %s); upgrade the target before restoring", strings.Join(missing, ", "))
	}
	return nil
}
