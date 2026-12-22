package database

import (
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

// currentBackupLayout identifies the exact 25-table schema written by current
// BuildBackup/BuildBackupFromDB output. It is independent from the release
// version, so a new package missing a table can never be mistaken for a
// historical layout.
const currentBackupLayout = "s-ui-23"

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
		return &backupLayout{Key: key, Tables: tables, Legacy: true}
	}
	return []*backupLayout{
		mk("16"),
		mk("17", "client_inbounds"),
		mk("18", "client_inbounds", "client_egress_bindings"),
		mk("19", "client_inbounds", "client_egress_bindings", "client_usage"),
		mk("20", "client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies"),
		mk("21", "client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints"),
		mk("22", "client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints", "managed_nodes"),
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
// a validated manifest. Explicit current s-ui-22 manifests stay strict;
// s-ui-21 and s-ui-20 manifests are accepted only as exact historical layouts
// (normalized to 22 during restore/migration); old unlabeled manifests are
// accepted only when their included+excluded table set exactly equals one
// confirmed released layout (16/17/18/19/20). Unlabeled 22-table packages are
// never guessed as current.
//
// currentCoupledStateTables are the customer/admin state tables that must stay
// on the same source side as client_idempotencies (and traffic_checkpoints for
// current s-ui-21): restoring idempotency/checkpoint results whose
// actor/customer state was excluded (or preserving target state while replacing
// their high-water marks) would mix two databases. Excluding the whole coupled
// group together is consistent because both sides stay on the target.
var currentCoupledStateTables = []string{
	"clients",
	"users",
	"settings",
	"tokens",
	"import_batches",
	"subscription_groups",
	"subscription_members",
	"subscription_relay_bindings",
	"client_inbounds",
	"client_egress_bindings",
	"client_usage",
}

func currentLayoutCoupledTables(withCheckpoint bool) []string {
	out := append([]string(nil), currentCoupledStateTables...)
	out = append(out, "client_idempotencies")
	if withCheckpoint {
		out = append(out, "traffic_checkpoints")
	}
	return out
}

func validateCurrentLayoutExclusionSet(excluded map[string]bool, withCheckpoint bool) error {
	tables := currentLayoutCoupledTables(withCheckpoint)
	idemExcluded := excluded["client_idempotencies"]
	for _, name := range tables {
		if idemExcluded {
			if !excluded[name] {
				return fmt.Errorf("current layout backup excludes client_idempotencies but includes customer/admin state table %q; refusing to mix restored state with another database's idempotency results", name)
			}
		} else if excluded[name] {
			return fmt.Errorf("current layout backup includes client_idempotencies but excludes customer/admin state table %q; refusing to mix restored idempotency results with another database's state", name)
		}
	}
	return nil
}

func validateCurrentBackupExclusions(excludedNames []string) error {
	excluded := make(map[string]bool, len(excludedNames))
	for _, name := range excludedNames {
		excluded[name] = true
	}
	return validateCurrentLayoutExclusionSet(excluded, true)
}

func legacyLayoutByKey(key string) *backupLayout {
	for _, layout := range legacyLayouts() {
		if layout.Key == key {
			return layout
		}
	}
	return nil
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
	excluded := excludedSetFromManifest(manifest)
	if manifest.SchemaLayout != "" {
		switch manifest.SchemaLayout {
		case currentBackupLayout:
			if !sameTableSet(seen, currentSet) {
				missing := missingTableNames(currentSet, seen)
				if len(missing) > 0 {
					return nil, fmt.Errorf("backup manifest is missing tables: %s", strings.Join(missing, ", "))
				}
				return nil, errors.New("backup manifest table set does not match its schema layout")
			}
			if err := validateCurrentLayoutExclusionSet(excluded, true); err != nil {
				return nil, err
			}
			return &backupLayout{Key: "23", Tables: currentSet, Legacy: false}, nil
		case "s-ui-22":
			layout22 := legacyLayoutByKey("22")
			if !sameTableSet(seen, layout22.Tables) {
				missing := missingTableNames(layout22.Tables, seen)
				if len(missing) > 0 {
					return nil, fmt.Errorf("backup manifest is missing tables: %s", strings.Join(missing, ", "))
				}
				return nil, errors.New("backup manifest table set does not match its schema layout")
			}
			if err := validateCurrentLayoutExclusionSet(excluded, true); err != nil {
				return nil, err
			}
			return layout22, nil
		case "s-ui-21":
			layout21 := legacyLayoutByKey("21")
			if !sameTableSet(seen, layout21.Tables) {
				missing := missingTableNames(layout21.Tables, seen)
				if len(missing) > 0 {
					return nil, fmt.Errorf("backup manifest is missing tables: %s", strings.Join(missing, ", "))
				}
				return nil, errors.New("backup manifest table set does not match its schema layout")
			}
			if err := validateCurrentLayoutExclusionSet(excluded, true); err != nil {
				return nil, err
			}
			return layout21, nil
		case "s-ui-20":
			layout20 := legacyLayoutByKey("20")
			if !sameTableSet(seen, layout20.Tables) {
				missing := missingTableNames(layout20.Tables, seen)
				if len(missing) > 0 {
					return nil, fmt.Errorf("backup manifest is missing tables: %s", strings.Join(missing, ", "))
				}
				return nil, errors.New("backup manifest table set does not match its schema layout")
			}
			if err := validateCurrentLayoutExclusionSet(excluded, false); err != nil {
				return nil, err
			}
			return layout20, nil
		default:
			return nil, fmt.Errorf("unsupported backup schema layout %q", manifest.SchemaLayout)
		}
	}
	// No layout marker: accept only an exact confirmed historical layout.
	for _, layout := range legacyLayouts() {
		if !sameTableSet(seen, layout.Tables) {
			continue
		}
		if layout.Key == "22" {
			return nil, errors.New(`unlabeled 22-table backup is not accepted; schemaLayout "s-ui-22" marker is required`)
		} else if layout.Key == "21" {
			return nil, errors.New(`unlabeled 21-table backup is not accepted; schemaLayout "s-ui-21" marker is required`)
		} else if layout.Key == "20" {
			// An unlabeled 20-table package is old current only when the
			// idempotency table and all required phase-02 tables are really
			// present in payload; otherwise it is indistinguishable from an old
			// layout with a fabricated exclusion.
			for _, required := range []string{"client_idempotencies", "client_inbounds", "client_egress_bindings", "client_usage"} {
				if !included[required] {
					return nil, fmt.Errorf("unlabeled 20-table backup has %q only in excluded, indistinguishable from a legacy layout with a fabricated exclusion; run preflight/upgrade source and create a marked backup", required)
				}
			}
			if err := validateCurrentLayoutExclusionSet(excluded, false); err != nil {
				return nil, err
			}
		} else if err := legacyExclusionsSafeForRebuild(manifest); err != nil {
			return nil, err
		}
		return layout, nil
	}
	if sameTableSet(seen, currentSet) {
		return nil, fmt.Errorf("unlabeled 25-table backup is not accepted; schemaLayout %q marker is required", currentBackupLayout)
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
	if layout.Key != "20" && layout.Key != "21" && layout.Key != "22" {
		if err := legacyExclusionsSafeForRebuild(manifest); err != nil {
			return "", nil, nil, err
		}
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
	stagingClosed := false
	closeStaging := func() {
		if !stagingClosed {
			closeGorm(stagingDB)
			stagingClosed = true
		}
	}
	fail := func(err error) (string, *BackupManifest, func(), error) {
		closeStaging()
		cleanup()
		return "", nil, nil, err
	}
	if _, err := restoreBackupInTransactionOnDB(stagingDB, config.DBSQLite, path, manifest, specs, workDir, false, false, nil, nil, nil, nil, false); err != nil {
		return fail(fmt.Errorf("staging legacy backup for upgrade: %w", err))
	}
	// Layouts 20 and 21 already contain every phase-02 table: upgrading them to
	// layout 22 only adds traffic_checkpoints/managed_nodes and must never rerun
	// 02 business backfills, even if the old package carried no migration markers.
	// Layouts 16-19 continue to clear markers only for tables absent from that
	// historical layout and run the existing controlled backfill.
	if layout.Key != "20" && layout.Key != "21" && layout.Key != "22" {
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
				return fail(fmt.Errorf("clearing legacy migration markers: %w", err))
			}
		}
		if err := ensureDataSchema(stagingDB); err != nil {
			return fail(err)
		}
		if err := runDataMigration(stagingDB, config.DBSQLite); err != nil {
			return fail(fmt.Errorf("upgrading legacy backup in isolated staging: %w", err))
		}
	}
	excludedNames := append([]string(nil), manifest.Excluded...)
	if layout.Key == "20" {
		excludedSet := excludedSetFromManifest(manifest)
		if excludedSet["client_idempotencies"] && !excludedSet["traffic_checkpoints"] {
			// The old package legally excluded the whole coupled customer/admin
			// state group. Keep the target's new checkpoint high-water marks on
			// that same target side instead of clearing them from an empty source.
			excludedNames = append(excludedNames, "traffic_checkpoints")
		}
	}
	exclude := strings.Join(excludedNames, ",")
	manifestDBType := manifest.DBType
	if manifestDBType == "" {
		manifestDBType = config.DBSQLite
	}
	normPath := filepath.Join(workDir, "normalized.suibak")
	f, err := os.OpenFile(normPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return fail(err)
	}
	normManifest, err := buildBackupFromDBTypes(stagingDB, config.DBSQLite, manifestDBType, exclude, f)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		if err != nil {
			return fail(err)
		}
		return fail(closeErr)
	}
	closeStaging()
	// Validate the normalized stream and use its exact manifest for restore.
	inspected, err := InspectBackupFile(normPath)
	if err != nil {
		cleanup()
		return "", nil, nil, fmt.Errorf("validating normalized backup: %w", err)
	}
	if inspected.SchemaLayout != currentBackupLayout {
		cleanup()
		return "", nil, nil, errors.New("normalized backup did not receive the current layout marker")
	}
	normManifest = *inspected
	return normPath, &normManifest, cleanup, nil
}

// verifyRestoreTargetSchema protects same-library restore from writing a
// current-layout backup into an older or unfamiliar target schema. Extra
// tables unrelated to the s-ui schema are ignored and never deleted; every
// current s-ui table/column must exist. Migration targets that explicitly
// prepare/upgrade their schema in one locked transaction skip this check.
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
			// Unrelated target tables are left untouched, not dropped or
			// treated as part of the restore.
			continue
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
