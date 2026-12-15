package database

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// MigrationBeforeTargetSwitchHook and MigrationAfterSourceCopyHook are test
// seams for controlled migration failure/change injection.
var MigrationBeforeTargetSwitchHook func() error
var MigrationAfterSourceCopyHook func() error
var MigrationBeforeApplyHook func() error

// MigrationConfirmTTL bounds how long a preflight confirmation token stays
// valid. Execute revalidates source/target fingerprints and options.
var MigrationConfirmTTL = 30 * time.Minute

type MigrationSource struct {
	Type string `json:"type"` // auto, sqlite, backup, postgres
	Path string `json:"path,omitempty"`
	DSN  string `json:"-"`
}

type MigrationTarget struct {
	Type string `json:"type"` // sqlite, postgres
	Path string `json:"path,omitempty"`
	DSN  string `json:"-"`
}

type MigrationOptions struct {
	Source    MigrationSource
	Target    MigrationTarget
	Exclude   string // only "stats" is supported for controlled migration
	SafetyDir string
	StateDir  string // directory for short-lived one-time confirmation state (default SUI_MIGRATE_STATE_DIR or db folder)
}

type MigrationPreflight struct {
	SourceKind          string           `json:"sourceKind"` // sqlite-db, suibak, postgres
	SourceDBType        string           `json:"sourceDbType"`
	SourceSchemaVersion string           `json:"sourceSchemaVersion"`
	TargetType          string           `json:"targetType"`
	TargetDisplay       string           `json:"targetDisplay"`
	TargetExists        bool             `json:"targetExists"`
	Overwrite           bool             `json:"overwrite"`
	Excluded            []string         `json:"excluded,omitempty"`
	Tables              map[string]int64 `json:"tables"`
	Conflicts           []DataConflict   `json:"conflicts,omitempty"`
	Valid               bool             `json:"valid"`
	IssuedAt            int64            `json:"issuedAt,omitempty"`
	ExpiresAt           int64            `json:"expiresAt,omitempty"`
	ConfirmToken        string           `json:"confirmToken,omitempty"`
	EstimatedTempBytes  int64            `json:"estimatedTempBytes"`
}

type MigrationResult struct {
	SourceKind              string           `json:"sourceKind"`
	SourceDBType            string           `json:"sourceDbType"`
	TargetType              string           `json:"targetType"`
	TargetDisplay           string           `json:"targetDisplay"`
	Excluded                []string         `json:"excluded,omitempty"`
	Tables                  map[string]int64 `json:"tables"`
	TotalDurationMs         int64            `json:"totalDurationMs"`
	StopWriteDurationMs     int64            `json:"stopWriteDurationMs"`
	TargetSwitchDurationMs  int64            `json:"targetSwitchDurationMs"`
	SourceWriteStopMeasured bool             `json:"sourceWriteStopMeasured"`
	OfflineSwitchRequired   bool             `json:"offlineSwitchRequired"`
	PeakMemoryBytes         uint64           `json:"peakMemoryBytes"`
	TempDiskBytes           int64            `json:"tempDiskBytes"`
	SafetyBackup            string           `json:"safetyBackup,omitempty"`
	Verified                bool             `json:"verified"`
	Verification            []string         `json:"verification"`
	Note                    string           `json:"note"`
}

type tableDigest struct {
	Count int64
	Sum   [4]uint64
}

func (d tableDigest) equal(other tableDigest) bool {
	return d.Count == other.Count && d.Sum == other.Sum
}

type preparedSource struct {
	Kind          string
	DBType        string
	SchemaVersion string
	Digest        string
	TableCounts   map[string]int64
	TableDigests  map[string]tableDigest
	Conflicts     []DataConflict
	Excluded      []string
	Valid         bool
	TempBytes     int64
	workDir       string
	workPath      string
	workDB        *gorm.DB
	cleanup       func()
}

type targetState struct {
	Type          string
	Path          string
	Display       string
	Exists        bool
	Overwrite     bool
	Fingerprint   string
	SafeDir       string
	PresentTables []string
}

func migrationOptionsHash(opts MigrationOptions, stateDir string) string {
	parts := []string{
		strings.ToLower(strings.TrimSpace(opts.Source.Type)), opts.Source.Path, dsnHash(opts.Source.DSN),
		strings.ToLower(strings.TrimSpace(opts.Target.Type)), opts.Target.Path, dsnHash(opts.Target.DSN),
		normalizeMigrationExclude(opts.Exclude), opts.SafetyDir, stateDir,
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

func dsnHash(dsn string) string {
	if dsn == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(dsn))
	return hex.EncodeToString(sum[:])
}

func normalizeMigrationExclude(raw string) string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func parseMigrationExclude(raw string) ([]string, string, error) {
	normalized := normalizeMigrationExclude(raw)
	if normalized == "" {
		return nil, "", nil
	}
	for _, name := range strings.Split(normalized, ",") {
		if name != "stats" {
			return nil, "", fmt.Errorf("controlled migration only allows excluding stats (got %q)", name)
		}
	}
	return []string{"stats"}, "stats", nil
}

type migrationConfirmState struct {
	TokenHash   string `json:"tokenHash"`
	OptionsHash string `json:"optionsHash"`
	SourceHash  string `json:"sourceHash"`
	TargetHash  string `json:"targetHash"`
	IssuedAt    int64  `json:"issuedAt"`
	ExpiresAt   int64  `json:"expiresAt"`
	Status      string `json:"status"` // pending, in_progress, consumed
	ConsumedAt  int64  `json:"consumedAt,omitempty"`
}

func resolveMigrationStateDir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		dir = os.Getenv("SUI_MIGRATE_STATE_DIR")
	}
	if strings.TrimSpace(dir) == "" {
		dir = filepath.Join(config.GetDBFolderPath(), ".migration-state")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", fmt.Errorf("preparing migration confirmation state directory: %w", err)
	}
	if err := os.Chmod(abs, 0o700); err != nil {
		return "", fmt.Errorf("restricting migration confirmation state directory: %w", err)
	}
	return abs, nil
}

func randomTokenPart(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func createMigrationConfirmState(stateDir, optionsHash, sourceHash, targetHash string, issuedAt, expiresAt int64) (string, error) {
	id, err := randomTokenPart(18)
	if err != nil {
		return "", err
	}
	secret, err := randomTokenPart(32)
	if err != nil {
		return "", err
	}
	secretHash := sha256.Sum256([]byte(secret))
	state := migrationConfirmState{
		TokenHash: hex.EncodeToString(secretHash[:]), OptionsHash: optionsHash,
		SourceHash: sourceHash, TargetHash: targetHash,
		IssuedAt: issuedAt, ExpiresAt: expiresAt, Status: "pending",
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(stateDir, id+".json")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return id + "." + secret, nil
}

func stateFilePath(stateDir, token string) (string, string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", errors.New("invalid migration confirmation token")
	}
	for _, r := range parts[0] {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return "", "", errors.New("invalid migration confirmation token")
		}
	}
	return parts[0], filepath.Join(stateDir, parts[0]+".json"), nil
}

func readMigrationConfirmState(path string) (*migrationConfirmState, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.New("migration confirmation token not found; run preflight again")
		}
		return nil, err
	}
	var state migrationConfirmState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errors.New("migration confirmation state is corrupt")
	}
	return &state, nil
}

func writeMigrationConfirmState(path string, state *migrationConfirmState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".confirm-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func redactDSN(dsn string) string {
	if dsn == "" {
		return ""
	}
	if u, err := url.Parse(dsn); err == nil && u.Scheme != "" {
		// Never echo userinfo, query parameters or fragments: they can carry
		// passwords, tokens or driver options.
		return u.Scheme + "://" + u.Host + u.Path
	}
	return "postgres://<redacted>"
}

func redactMigrationError(err error, dsns ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	replacements := make(map[string]bool)
	for _, dsn := range dsns {
		if dsn == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, dsn, redactDSN(dsn))
		if u, parseErr := url.Parse(dsn); parseErr == nil && u.Scheme != "" {
			if u.User != nil {
				if user := u.User.Username(); user != "" {
					replacements[user] = true
				}
				if pw, ok := u.User.Password(); ok && pw != "" {
					replacements[pw] = true
				}
			}
			for _, vals := range u.Query() {
				for _, v := range vals {
					if len(v) >= 4 {
						replacements[v] = true
					}
				}
			}
		} else {
			for _, field := range strings.Fields(dsn) {
				if k, v, ok := strings.Cut(field, "="); ok {
					lowerKey := strings.ToLower(k)
					if strings.Contains(lowerKey, "password") || strings.Contains(lowerKey, "secret") || strings.Contains(lowerKey, "token") || strings.Contains(lowerKey, "pass") {
						if len(v) >= 3 {
							replacements[v] = true
						}
					}
				}
			}
		}
		if u, parseErr := url.Parse(dsn); parseErr == nil && u.Scheme != "" {
			msg = strings.ReplaceAll(msg, u.Scheme+"://"+u.Host+u.Path, redactDSN(dsn))
		}
	}
	for secret := range replacements {
		msg = strings.ReplaceAll(msg, secret, "***")
	}
	return errors.New(msg)
}

func canonicalSQLitePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	parent := filepath.Dir(abs)
	if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(resolvedParent, filepath.Base(abs)), nil
	}
	return abs, nil
}

func pgCurrentSchema(db *gorm.DB) (string, error) {
	var schema string
	if err := db.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil {
		return "", err
	}
	return schema, nil
}

func pgDatabaseIdentity(dsn string) (string, error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.Discard, DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return "", redactMigrationError(err, dsn)
	}
	defer closeGorm(db)
	sqlDB, err := db.DB()
	if err != nil {
		return "", redactMigrationError(err, dsn)
	}
	if err := sqlDB.Ping(); err != nil {
		return "", redactMigrationError(err, dsn)
	}
	var row struct {
		SystemID string `gorm:"column:system_id"`
		DBOID    string `gorm:"column:db_oid"`
		DBName   string `gorm:"column:db_name"`
	}
	if err := db.Raw(`SELECT system_identifier::text AS system_id,
		(SELECT oid::text FROM pg_database WHERE datname = current_database()) AS db_oid,
		current_database() AS db_name
		FROM pg_control_system()`).Scan(&row).Error; err != nil {
		return "", redactMigrationError(fmt.Errorf("cannot determine PostgreSQL target identity: %w", err), dsn)
	}
	if row.SystemID == "" || row.DBOID == "" {
		return "", errors.New("cannot safely determine PostgreSQL database identity")
	}
	return row.SystemID + "/" + row.DBOID, nil
}

func sqliteQuickCheck(path string) error {
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	defer sqlDB.Close()
	var result string
	if err := db.Raw("PRAGMA quick_check").Scan(&result).Error; err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("SQLite integrity check failed: %s", result)
	}
	return nil
}

func createEmptyCurrentSQLite(path string) (*gorm.DB, error) {
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return nil, err
	}
	if err := db.AutoMigrate(schemaModels()...); err != nil {
		closeGorm(db)
		return nil, err
	}
	if err := ensureDataSchema(db); err != nil {
		closeGorm(db)
		return nil, err
	}
	return db, nil
}

func closeGorm(db *gorm.DB) {
	if db == nil {
		return
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func copyFileMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

func syncDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return err
	}
	return nil
}

func dirBytes(dir string) int64 {
	var total int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		return total
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if info, err := entry.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func digestTable(db *gorm.DB, spec backupTableSpec) (tableDigest, error) {
	d := tableDigest{}
	rows, err := db.Model(spec.model).Select(spec.columnNames()).Rows()
	if err != nil {
		return d, err
	}
	defer rows.Close()
	values := make([]any, len(spec.columns))
	ptrs := make([]any, len(spec.columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return d, err
		}
		raw, err := encodeBackupRow(spec, values)
		if err != nil {
			return d, err
		}
		sum := sha256.Sum256(raw)
		for i := 0; i < 4; i++ {
			d.Sum[i] += binary.LittleEndian.Uint64(sum[i*8 : i*8+8])
		}
		d.Count++
	}
	if err := rows.Err(); err != nil {
		return d, err
	}
	return d, nil
}

func digestTables(db *gorm.DB, specs []backupTableSpec) (map[string]tableDigest, error) {
	out := make(map[string]tableDigest, len(specs))
	for _, spec := range specs {
		d, err := digestTable(db, spec)
		if err != nil {
			return nil, fmt.Errorf("digest table %s: %w", spec.name, err)
		}
		out[spec.name] = d
	}
	return out, nil
}

func digestTablesFingerprint(digests map[string]tableDigest) string {
	names := make([]string, 0, len(digests))
	for name := range digests {
		names = append(names, name)
	}
	sort.Strings(names)
	var sb strings.Builder
	for _, name := range names {
		d := digests[name]
		fmt.Fprintf(&sb, "%s:%d:%d:%d:%d:%d\n", name, d.Count, d.Sum[0], d.Sum[1], d.Sum[2], d.Sum[3])
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

func tableCountsFromDigests(digests map[string]tableDigest) map[string]int64 {
	out := make(map[string]int64, len(digests))
	for name, d := range digests {
		out[name] = d.Count
	}
	return out
}

func sourceTypeName(opts MigrationOptions) (string, error) {
	t := strings.ToLower(strings.TrimSpace(opts.Source.Type))
	switch t {
	case "", "auto":
		if opts.Source.DSN != "" {
			return "postgres", nil
		}
		if strings.HasSuffix(strings.ToLower(opts.Source.Path), ".suibak") {
			return "backup", nil
		}
		if opts.Source.Path != "" {
			if f, err := os.Open(opts.Source.Path); err == nil {
				buf := make([]byte, 8)
				n, _ := f.Read(buf)
				f.Close()
				if strings.HasPrefix(string(buf[:n]), "SUIBAK1") {
					return "backup", nil
				}
			}
			return "sqlite", nil
		}
		return "", errors.New("migration source is required")
	case "sqlite", "sqlite-db", "db":
		return "sqlite", nil
	case "backup", "suibak":
		return "backup", nil
	case "postgres", "postgresql", "pg":
		return "postgres", nil
	}
	return "", fmt.Errorf("unsupported migration source type %q", opts.Source.Type)
}

func targetTypeName(opts MigrationOptions) (string, error) {
	switch strings.ToLower(strings.TrimSpace(opts.Target.Type)) {
	case "sqlite":
		return "sqlite", nil
	case "postgres", "postgresql", "pg":
		return "postgres", nil
	case "":
		return "", errors.New("migration target type is required (sqlite or postgres)")
	}
	return "", fmt.Errorf("unsupported migration target type %q", opts.Target.Type)
}

func isConfiguredActiveTarget(tgtType, path, dsn string) (bool, error) {
	currentType, err := config.GetDBType()
	if err != nil {
		return false, fmt.Errorf("cannot read configured database type: %w", err)
	}
	if tgtType == "sqlite" && currentType == config.DBSQLite {
		active, err := canonicalSQLitePath(config.GetDBPath())
		if err != nil {
			return false, err
		}
		target, err := canonicalSQLitePath(path)
		if err != nil {
			return false, err
		}
		if active == target {
			return true, nil
		}
		if activeInfo, errA := os.Stat(active); errA == nil {
			if targetInfo, errB := os.Stat(target); errB == nil && os.SameFile(activeInfo, targetInfo) {
				return true, nil
			}
		}
	}
	if tgtType == "postgres" && currentType == config.DBPostgres {
		currentDSN, err := config.GetDBDSN()
		if err != nil {
			return false, fmt.Errorf("cannot read configured PostgreSQL DSN: %w", err)
		}
		if currentDSN == dsn {
			return true, nil
		}
		if currentDSN != "" {
			currentID, err := pgDatabaseIdentity(currentDSN)
			if err != nil {
				return false, fmt.Errorf("cannot verify configured PostgreSQL database differs from target: %w", err)
			}
			targetID, err := pgDatabaseIdentity(dsn)
			if err != nil {
				return false, err
			}
			if currentID == targetID {
				return true, nil
			}
		}
	}
	return false, nil
}

func validateTarget(opts MigrationOptions, srcPath string) (*targetState, error) {
	tgtType, err := targetTypeName(opts)
	if err != nil {
		return nil, err
	}
	state := &targetState{Type: tgtType, Display: ""}
	if tgtType == "sqlite" {
		if strings.TrimSpace(opts.Target.Path) == "" {
			return nil, errors.New("sqlite migration target path is required")
		}
		absPath, err := filepath.Abs(opts.Target.Path)
		if err != nil {
			return nil, err
		}
		state.Path = absPath
		state.Display = absPath
		state.SafeDir = filepath.Dir(absPath)
		if opts.SafetyDir != "" {
			state.SafeDir = opts.SafetyDir
		}
		canonicalTarget, err := canonicalSQLitePath(absPath)
		if err != nil {
			return nil, err
		}
		srcKind, _ := sourceTypeName(opts)
		if srcKind == "sqlite" && opts.Source.Path != "" {
			canonicalSource, err := canonicalSQLitePath(opts.Source.Path)
			if err != nil {
				return nil, err
			}
			if canonicalSource == canonicalTarget {
				return nil, errors.New("source and target SQLite paths are the same database")
			}
			if si, errS := os.Stat(canonicalSource); errS == nil {
				if ti, errT := os.Stat(canonicalTarget); errT == nil && os.SameFile(si, ti) {
					return nil, errors.New("source and target SQLite paths are the same database")
				}
			}
		}
		active, err := isConfiguredActiveTarget("sqlite", absPath, "")
		if err != nil {
			return nil, err
		}
		if active {
			return nil, errors.New("target is the currently configured SQLite database; stop the service or choose a separate target")
		}
		info, statErr := os.Stat(absPath)
		if statErr == nil {
			if info.IsDir() {
				return nil, errors.New("sqlite target path is a directory")
			}
			if info, err := os.Stat(absPath + "-wal"); err == nil && info.Size() > 0 {
				return nil, errors.New("sqlite target has a non-empty -wal sidecar; stop the service and checkpoint the target first")
			}
			if info, err := os.Stat(absPath + "-shm"); err == nil && info.Size() > 0 {
				return nil, errors.New("sqlite target has a non-empty -shm sidecar; stop the service and checkpoint the target first")
			}
			state.Exists = true
			state.Overwrite = true
			if info.Size() > 0 {
				if err := sqliteQuickCheck(absPath); err != nil {
					return nil, fmt.Errorf("existing sqlite target is invalid: %w", err)
				}
				targetDB, err := gorm.Open(sqlite.Open(absPath), &gorm.Config{Logger: gormlogger.Discard})
				if err != nil {
					return nil, err
				}
				tables, err := targetDB.Migrator().GetTables()
				closeGorm(targetDB)
				if err != nil {
					return nil, err
				}
				known := make(map[string]bool)
				for _, spec := range schema() {
					known[spec.name] = true
				}
				userTables := 0
				hasSettings, hasClients, hasInbounds := false, false, false
				for _, table := range tables {
					if strings.HasPrefix(table, "sqlite_") {
						continue
					}
					userTables++
					if !known[table] {
						return nil, fmt.Errorf("existing sqlite target contains unknown table %q; refusing to overwrite a non-s-ui or foreign database", table)
					}
					switch table {
					case "settings":
						hasSettings = true
					case "clients":
						hasClients = true
					case "inbounds":
						hasInbounds = true
					}
				}
				if userTables > 0 && !(hasSettings && hasClients && hasInbounds) {
					return nil, errors.New("existing sqlite target is not a complete s-ui database (settings/clients/inbounds required)")
				}
			}
			digest, _, err := hashFile(absPath)
			if err != nil {
				return nil, err
			}
			state.Fingerprint = "sqlite:" + digest
		} else if os.IsNotExist(statErr) {
			state.Exists = false
			state.Overwrite = false
			state.Fingerprint = "sqlite:absent"
		} else {
			return nil, statErr
		}
		return state, nil
	}

	// PostgreSQL target
	if strings.TrimSpace(opts.Target.DSN) == "" {
		return nil, errors.New("postgres migration target DSN is required (use the target DSN environment variable)")
	}
	state.Display = redactDSN(opts.Target.DSN)
	active, err := isConfiguredActiveTarget("postgres", "", opts.Target.DSN)
	if err != nil {
		return nil, err
	}
	if active {
		return nil, errors.New("target is the currently configured PostgreSQL database; choose a separate target")
	}
	tgtDB, err := gorm.Open(postgres.Open(opts.Target.DSN), &gorm.Config{
		Logger: gormlogger.Discard, DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return nil, redactMigrationError(err, opts.Target.DSN)
	}
	defer closeGorm(tgtDB)
	sqlDB, err := tgtDB.DB()
	if err != nil {
		return nil, redactMigrationError(err, opts.Target.DSN)
	}
	if err := sqlDB.Ping(); err != nil {
		return nil, redactMigrationError(err, opts.Target.DSN)
	}
	schemaName, err := pgCurrentSchema(tgtDB)
	if err != nil {
		return nil, redactMigrationError(err, opts.Target.DSN)
	}
	if schemaName != "public" {
		return nil, fmt.Errorf("target PostgreSQL connection uses schema %q; controlled migration only supports the public schema", schemaName)
	}
	srcKind, _ := sourceTypeName(opts)
	if srcKind == "postgres" && opts.Source.DSN != "" {
		targetID, err := pgDatabaseIdentity(opts.Target.DSN)
		if err != nil {
			return nil, err
		}
		sourceID, err := pgDatabaseIdentity(opts.Source.DSN)
		if err != nil {
			return nil, err
		}
		if targetID == sourceID {
			return nil, errors.New("source and target PostgreSQL databases are the same database")
		}
	}
	var tables []string
	if err := tgtDB.Raw(`SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename`).Scan(&tables).Error; err != nil {
		return nil, redactMigrationError(err, opts.Target.DSN)
	}
	known := make(map[string]bool)
	for _, spec := range schema() {
		known[spec.name] = true
	}
	var present []string
	hasBase := false
	for _, table := range tables {
		if !known[table] {
			if !strings.HasPrefix(table, "sui_restore_") {
				return nil, fmt.Errorf("target PostgreSQL database contains non-s-ui table %q", table)
			}
			continue
		}
		present = append(present, table)
		if table == "settings" || table == "clients" || table == "inbounds" {
			hasBase = true
		}
	}
	if len(present) == 0 {
		state.Exists = false
		state.Overwrite = false
		state.Fingerprint = "pg:empty"
		return state, nil
	}
	if !hasBase {
		return nil, errors.New("existing PostgreSQL target is missing base s-ui tables (settings/clients/inbounds)")
	}
	specs, err := backupTableSpecs(tgtDB)
	if err != nil {
		return nil, err
	}
	presentSet := make(map[string]bool, len(present))
	for _, table := range present {
		presentSet[table] = true
	}
	digests := make(map[string]tableDigest, len(present))
	for _, spec := range specs {
		if !presentSet[spec.name] {
			continue
		}
		d, err := digestTable(tgtDB, spec)
		if err != nil {
			return nil, fmt.Errorf("digesting target table %s: %w", spec.name, err)
		}
		digests[spec.name] = d
	}
	state.Exists = true
	state.Overwrite = true
	state.PresentTables = append([]string(nil), present...)
	state.Fingerprint = "pg:" + digestTablesFingerprint(digests)
	return state, nil
}

func prepareSource(opts MigrationOptions, srcPath string) (*preparedSource, error) {
	kind, err := sourceTypeName(opts)
	if err != nil {
		return nil, err
	}
	workDir, err := os.MkdirTemp("", "s-ui-migration-*")
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(workDir, 0o700); err != nil {
		os.RemoveAll(workDir)
		return nil, err
	}
	src := &preparedSource{Kind: kind, Valid: true, workDir: workDir, TableCounts: map[string]int64{}}
	src.cleanup = func() {
		closeGorm(src.workDB)
		src.workDB = nil
		os.RemoveAll(workDir)
	}
	fail := func(err error) (*preparedSource, error) {
		src.cleanup()
		return nil, err
	}

	switch kind {
	case "sqlite":
		if strings.TrimSpace(opts.Source.Path) == "" {
			return fail(errors.New("sqlite source path is required"))
		}
		info, err := os.Stat(opts.Source.Path)
		if err != nil {
			return fail(err)
		}
		if info.IsDir() {
			return fail(errors.New("sqlite source path is a directory"))
		}
		origDigestMain, _, err := hashFile(opts.Source.Path)
		if err != nil {
			return fail(err)
		}
		origDigest := origDigestMain
		walPath := opts.Source.Path + "-wal"
		shmPath := opts.Source.Path + "-shm"
		hasWAL := false
		walHash := ""
		shmHash := ""
		if walInfo, walErr := os.Stat(walPath); walErr == nil && walInfo.Size() > 0 {
			shmInfo, shmErr := os.Stat(shmPath)
			if shmErr != nil || shmInfo.Size() == 0 {
				return fail(errors.New("source SQLite WAL snapshot is incomplete (non-empty -wal without non-empty -shm); stop writers and checkpoint or use a consistent snapshot"))
			}
			var hErr error
			var walSize int64
			walHash, walSize, hErr = hashFile(walPath)
			if hErr != nil {
				return fail(hErr)
			}
			shmHash, _, hErr = hashFile(shmPath)
			if hErr != nil {
				return fail(hErr)
			}
			origDigest = fmt.Sprintf("%s:wal:%s:%d:shm:%s", origDigest, walHash, walSize, shmHash)
			hasWAL = true
		}
		src.DBType = config.DBSQLite
		src.Digest = "file:" + origDigest
		workPath := filepath.Join(workDir, "source-upgraded.db")
		if err := copyFileMode(opts.Source.Path, workPath, 0o600); err != nil {
			return fail(err)
		}
		if hasWAL {
			if err := copyFileMode(walPath, workPath+"-wal", 0o600); err != nil {
				return fail(err)
			}
			if err := copyFileMode(shmPath, workPath+"-shm", 0o600); err != nil {
				return fail(err)
			}
		}
		if MigrationAfterSourceCopyHook != nil {
			if err := MigrationAfterSourceCopyHook(); err != nil {
				return fail(err)
			}
		}
		// Re-hash the source after copying: any write during the copy means the
		// snapshot may mix pages from different commits, so refuse it.
		postMain, _, err := hashFile(opts.Source.Path)
		if err != nil {
			return fail(err)
		}
		if postMain != origDigestMain {
			return fail(errors.New("source SQLite database changed while copying; stop writers and use an offline stable copy or consistent snapshot"))
		}
		if hasWAL {
			postWAL, _, err := hashFile(walPath)
			if err != nil {
				return fail(err)
			}
			postSHM, _, err := hashFile(shmPath)
			if err != nil {
				return fail(err)
			}
			if postWAL != walHash || postSHM != shmHash {
				return fail(errors.New("source SQLite WAL changed while copying; stop writers and copy a stable snapshot"))
			}
		}
		if err := sqliteQuickCheck(workPath); err != nil {
			return fail(fmt.Errorf("source SQLite integrity check failed: %w", err))
		}
		// Read the source schema version before upgrading the isolated copy.
		preDB, err := gorm.Open(sqlite.Open(workPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			return fail(err)
		}
		var version string
		_ = preDB.Raw("SELECT value FROM settings WHERE key = ?", "version").Scan(&version).Error
		src.SchemaVersion = version
		for _, required := range []string{"settings", "clients", "inbounds"} {
			if !preDB.Migrator().HasTable(required) {
				closeGorm(preDB)
				return fail(fmt.Errorf("not an s-ui SQLite database: table %q is missing", required))
			}
		}
		var hasNewTables bool
		if preDB.Migrator().HasTable("client_inbounds") && preDB.Migrator().HasTable("client_egress_bindings") && preDB.Migrator().HasTable("client_usage") {
			hasNewTables = true
		}
		closeGorm(preDB)
		if err := migration.UpgradeSQLitePath(workPath); err != nil {
			var dErr *DataMigrationError
			if errors.As(err, &dErr) && dErr.Report != nil {
				src.Valid = false
				src.Conflicts = append(src.Conflicts, dErr.Report.Conflicts...)
				src.TempBytes = dirBytes(workDir)
				return src, nil
			}
			return fail(fmt.Errorf("upgrading isolated SQLite copy: %w", err))
		}
		workDB, err := gorm.Open(sqlite.Open(workPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			return fail(err)
		}
		src.workDB = workDB
		src.workPath = workPath
		if !hasNewTables {
			// Already upgraded by UpgradeSQLitePath hook; nothing extra.
		}
		if err := ensureDataSchema(workDB); err != nil {
			return fail(err)
		}
		if err := runDataMigration(workDB, config.DBSQLite); err != nil {
			return fail(err)
		}
		src.Kind = "sqlite-db"
		src.DBType = config.DBSQLite

	case "backup":
		if strings.TrimSpace(opts.Source.Path) == "" {
			return fail(errors.New("backup source path is required"))
		}
		fileDigest, fileSize, err := hashFile(opts.Source.Path)
		if err != nil {
			return fail(err)
		}
		src.TempBytes = fileSize
		manifest, err := InspectBackupFile(opts.Source.Path)
		if err != nil {
			return fail(fmt.Errorf("inspecting source backup: %w", err))
		}
		if manifest.SchemaVersion != config.GetVersion() {
			return fail(fmt.Errorf("backup schema version %s is not compatible with current version %s", manifest.SchemaVersion, config.GetVersion()))
		}
		for _, excludedTable := range manifest.Excluded {
			if excludedTable != "stats" {
				return fail(fmt.Errorf("source backup excludes unsupported table %q; controlled migration only supports excluding stats", excludedTable))
			}
			src.Excluded = append(src.Excluded, excludedTable)
		}
		src.SchemaVersion = manifest.SchemaVersion
		src.DBType = manifest.DBType
		src.Kind = "suibak"
		src.Digest = "backup:" + fileDigest + ":" + manifest.PayloadSHA256
		workPath := filepath.Join(workDir, "source-backup.db")
		workDB, err := createEmptyCurrentSQLite(workPath)
		if err != nil {
			return fail(err)
		}
		src.workDB = workDB
		src.workPath = workPath
		specs, err := backupTableSpecs(workDB)
		if err != nil {
			return fail(err)
		}
		if _, err := restoreBackupInTransactionOnDB(workDB, config.DBSQLite, opts.Source.Path, manifest, specs, workDir, false, false, nil, nil, nil); err != nil {
			return fail(fmt.Errorf("staging source backup: %w", err))
		}
		if err := runDataMigration(workDB, config.DBSQLite); err != nil {
			return fail(err)
		}

	case "postgres":
		if strings.TrimSpace(opts.Source.DSN) == "" {
			return fail(errors.New("postgres source DSN is required (use the source DSN environment variable)"))
		}
		src.DBType = config.DBPostgres
		src.Kind = "postgres"
		srcDB, err := gorm.Open(postgres.Open(opts.Source.DSN), &gorm.Config{
			Logger: gormlogger.Discard, DisableForeignKeyConstraintWhenMigrating: true,
		})
		if err != nil {
			return fail(redactMigrationError(err, opts.Source.DSN))
		}
		sqlDB, err := srcDB.DB()
		if err != nil {
			closeGorm(srcDB)
			return fail(redactMigrationError(err, opts.Source.DSN))
		}
		if err := sqlDB.Ping(); err != nil {
			closeGorm(srcDB)
			return fail(redactMigrationError(err, opts.Source.DSN))
		}
		schemaName, err := pgCurrentSchema(srcDB)
		if err != nil {
			closeGorm(srcDB)
			return fail(redactMigrationError(err, opts.Source.DSN))
		}
		if schemaName != "public" {
			closeGorm(srcDB)
			return fail(fmt.Errorf("source PostgreSQL connection uses schema %q; controlled migration only supports the public schema", schemaName))
		}
		for _, required := range []string{"settings", "clients", "inbounds", "client_inbounds", "client_egress_bindings", "client_usage"} {
			if !srcDB.Migrator().HasTable(required) {
				closeGorm(srcDB)
				return fail(fmt.Errorf("source PostgreSQL database is missing table %q; only current phase-02 PostgreSQL sources are supported (old SQLite .db files are upgraded automatically)", required))
			}
		}
		var version string
		_ = srcDB.Raw("SELECT value FROM settings WHERE key = ?", "version").Scan(&version).Error
		src.SchemaVersion = version
		backupPath := filepath.Join(workDir, "source-pg.suibak")
		bf, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			closeGorm(srcDB)
			return fail(err)
		}
		manifest, err := BuildBackupFromDB(srcDB, config.DBPostgres, "", bf)
		closeErr := bf.Close()
		closeGorm(srcDB)
		if err != nil {
			return fail(redactMigrationError(err, opts.Source.DSN))
		}
		if closeErr != nil {
			return fail(closeErr)
		}
		workPath := filepath.Join(workDir, "source-pg.db")
		workDB, err := createEmptyCurrentSQLite(workPath)
		if err != nil {
			return fail(err)
		}
		src.workDB = workDB
		src.workPath = workPath
		specs, err := backupTableSpecs(workDB)
		if err != nil {
			return fail(err)
		}
		if _, err := restoreBackupInTransactionOnDB(workDB, config.DBSQLite, backupPath, &manifest, specs, workDir, false, false, nil, nil, nil); err != nil {
			return fail(fmt.Errorf("staging PostgreSQL source: %w", err))
		}
		if err := runDataMigration(workDB, config.DBSQLite); err != nil {
			return fail(err)
		}
		_ = os.Remove(backupPath)
	}

	// Common source analysis from the current-schema SQLite work copy.
	specs, err := backupTableSpecs(src.workDB)
	if err != nil {
		return fail(err)
	}
	digests, err := digestTables(src.workDB, specs)
	if err != nil {
		return fail(err)
	}
	src.TableDigests = digests
	src.TableCounts = tableCountsFromDigests(digests)
	if src.Kind == "postgres" {
		src.Digest = "pg:" + digestTablesFingerprint(digests)
	}
	reports, err := PreflightDataMigration(src.workDB)
	if err != nil {
		return fail(err)
	}
	for _, report := range reports {
		src.Conflicts = append(src.Conflicts, report.Conflicts...)
		if !report.Valid {
			src.Valid = false
		}
	}
	if src.Valid {
		for _, c := range src.Conflicts {
			if c.Severity == "error" {
				src.Valid = false
				break
			}
		}
	}
	src.TempBytes = dirBytes(workDir)
	_ = srcPath
	return src, nil
}

func PreflightMigration(opts MigrationOptions) (*MigrationPreflight, error) {
	report := &MigrationPreflight{
		SourceKind: "", SourceDBType: "", SourceSchemaVersion: "",
		TargetType: opts.Target.Type, TargetDisplay: redactDSN(opts.Target.DSN),
		Tables: map[string]int64{}, Conflicts: []DataConflict{},
	}
	excluded, excludeStr, err := parseMigrationExclude(opts.Exclude)
	if err != nil {
		return report, err
	}
	report.Excluded = excluded
	_ = excludeStr
	// Cheap target validation first so policy/safety errors fail fast.
	target, err := validateTarget(opts, opts.Source.Path)
	if err != nil {
		return report, err
	}
	report.TargetType = target.Type
	report.TargetDisplay = target.Display
	report.TargetExists = target.Exists
	report.Overwrite = target.Overwrite
	src, err := prepareSource(opts, opts.Source.Path)
	if err != nil {
		return report, err
	}
	if src == nil {
		return report, errors.New("migration source could not be prepared")
	}
	defer src.cleanup()
	report.SourceKind = src.Kind
	report.SourceDBType = src.DBType
	report.SourceSchemaVersion = src.SchemaVersion
	report.Tables = src.TableCounts
	report.Conflicts = src.Conflicts
	report.Valid = src.Valid
	report.EstimatedTempBytes = src.TempBytes
	if !report.Valid {
		return report, nil
	}
	// Merge exclusions already present in a .suibak source with requested ones.
	effectiveExcluded := append([]string(nil), excluded...)
	for _, e := range src.Excluded {
		found := false
		for _, existing := range effectiveExcluded {
			if existing == e {
				found = true
				break
			}
		}
		if !found {
			effectiveExcluded = append(effectiveExcluded, e)
		}
	}
	sort.Strings(effectiveExcluded)
	report.Excluded = effectiveExcluded

	stateDir, err := resolveMigrationStateDir(opts.StateDir)
	if err != nil {
		return report, err
	}
	now := time.Now().Unix()
	issued := now
	expires := now + int64(MigrationConfirmTTL/time.Second)
	token, err := createMigrationConfirmState(stateDir, migrationOptionsHash(opts, stateDir), src.Digest, target.Fingerprint, issued, expires)
	if err != nil {
		return report, err
	}
	report.IssuedAt = issued
	report.ExpiresAt = expires
	report.ConfirmToken = token
	return report, nil
}

func sampleMemPeak(peak *uint64) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.Alloc > *peak {
		*peak = ms.Alloc
	}
}

func RunMigration(opts MigrationOptions, confirmToken string) (*MigrationResult, error) {
	start := time.Now()
	var peak uint64
	sampleMemPeak(&peak)
	excluded, excludeStr, err := parseMigrationExclude(opts.Exclude)
	if err != nil {
		return nil, err
	}
	stateDir, err := resolveMigrationStateDir(opts.StateDir)
	if err != nil {
		return nil, err
	}
	tokenID, statePath, err := stateFilePath(stateDir, confirmToken)
	if err != nil {
		return nil, err
	}
	lockPath := statePath + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, errors.New("migration confirmation token is already in use or was already consumed; run preflight again")
		}
		return nil, err
	}
	_ = lockFile.Close()
	defer os.Remove(lockPath)
	state, err := readMigrationConfirmState(statePath)
	if err != nil {
		return nil, err
	}
	secretPart := strings.SplitN(confirmToken, ".", 2)[1]
	secretHash := sha256.Sum256([]byte(secretPart))
	if hex.EncodeToString(secretHash[:]) != state.TokenHash {
		return nil, errors.New("migration confirmation token is invalid")
	}
	if state.Status != "pending" {
		return nil, fmt.Errorf("migration confirmation token is %s; run preflight again", state.Status)
	}
	now := time.Now().Unix()
	if now > state.ExpiresAt {
		return nil, errors.New("migration confirmation token expired; run preflight again")
	}
	if state.OptionsHash != migrationOptionsHash(opts, stateDir) {
		return nil, errors.New("migration confirmation token does not match the current options")
	}
	target, err := validateTarget(opts, opts.Source.Path)
	if err != nil {
		return nil, err
	}
	if target.Fingerprint != state.TargetHash {
		return nil, errors.New("target database changed after preflight; run preflight again")
	}
	src, err := prepareSource(opts, opts.Source.Path)
	if err != nil {
		return nil, err
	}
	if src == nil {
		return nil, errors.New("migration source could not be prepared")
	}
	defer src.cleanup()
	if !src.Valid {
		merged := append([]DataConflict(nil), src.Conflicts...)
		return nil, &DataMigrationError{Report: &DataMigrationReport{Step: "migration", Valid: false, Conflicts: merged}}
	}
	if src.Digest != state.SourceHash {
		return nil, errors.New("source database changed after preflight; run preflight again")
	}
	// Merge source-backup exclusions; validate all are supported before writes.
	for _, e := range src.Excluded {
		if e != "stats" {
			return nil, fmt.Errorf("source backup excludes unsupported table %q; controlled migration only supports stats", e)
		}
		found := false
		for _, existing := range excluded {
			if existing == e {
				found = true
				break
			}
		}
		if !found {
			excluded = append(excluded, e)
		}
	}
	sort.Strings(excluded)
	if len(excluded) > 0 {
		excludeStr = strings.Join(excluded, ",")
	}
	// Revalidate target immediately before touching it.
	targetNow, err := validateTarget(opts, opts.Source.Path)
	if err != nil {
		return nil, err
	}
	if targetNow.Fingerprint != state.TargetHash {
		return nil, errors.New("target database changed after preflight; run preflight again")
	}
	target = targetNow

	specs, err := backupTableSpecs(src.workDB)
	if err != nil {
		return nil, err
	}
	// Canonical controlled backup of the upgraded source, excluding requested
	// historical tables (stats only). Reuses the .suibak format.
	backupPath := filepath.Join(src.workDir, "transfer.suibak")
	bf, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	manifest, err := BuildBackupFromDB(src.workDB, config.DBSQLite, excludeStr, bf)
	closeErr := bf.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if _, err := InspectBackupFile(backupPath); err != nil {
		return nil, fmt.Errorf("validating transfer backup: %w", err)
	}
	sampleMemPeak(&peak)

	excludedSet := make(map[string]bool, len(excluded))
	for _, name := range excluded {
		excludedSet[name] = true
	}
	includedNames := make([]string, 0, len(specs))
	expected := make(map[string]tableDigest, len(specs))
	for _, spec := range specs {
		if excludedSet[spec.name] {
			continue
		}
		includedNames = append(includedNames, spec.name)
		d, ok := src.TableDigests[spec.name]
		if !ok {
			return nil, fmt.Errorf("missing source digest for table %s", spec.name)
		}
		expected[spec.name] = d
	}
	var verification []string
	verify := func(tx *gorm.DB) error {
		checks, err := verifyMigrationTarget(tx, src.workDB, includedNames, expected, specs, excludedSet)
		if err != nil {
			return err
		}
		verification = checks
		return nil
	}

	if MigrationBeforeApplyHook != nil {
		if err := MigrationBeforeApplyHook(); err != nil {
			return nil, err
		}
	}
	// Consume the confirmation state atomically under the lock before target
	// writes. Failures proven to have left the target unchanged revert to
	// pending so the operator may retry; success marks consumed permanently.
	state.Status = "in_progress"
	if err := writeMigrationConfirmState(statePath, state); err != nil {
		return nil, err
	}
	var safetyBackup string
	var stopDuration time.Duration
	var tempTargetBytes int64
	switch target.Type {
	case "sqlite":
		safetyBackup, stopDuration, tempTargetBytes, err = applySQLiteMigration(opts, target, src, backupPath, &manifest, specs, excludedSet, verify)
	case "postgres":
		safetyBackup, stopDuration, tempTargetBytes, err = applyPostgresMigration(opts, target, src, backupPath, &manifest, specs, verify)
	default:
		err = fmt.Errorf("unsupported target type %q", target.Type)
	}
	if err != nil {
		// Revert to pending only when the target still matches its preflight
		// state, proving this attempt did not switch any data.
		if fresh, vErr := validateTarget(opts, opts.Source.Path); vErr == nil && fresh.Exists == target.Exists && fresh.Fingerprint == target.Fingerprint {
			state.Status = "pending"
			_ = writeMigrationConfirmState(statePath, state)
		}
		return nil, err
	}
	state.Status = "consumed"
	state.ConsumedAt = time.Now().Unix()
	if err := writeMigrationConfirmState(statePath, state); err != nil {
		return nil, fmt.Errorf("migration applied but confirmation state could not be marked consumed: %w", err)
	}
	_ = tokenID
	sampleMemPeak(&peak)
	tempBytes := dirBytes(src.workDir) + tempTargetBytes
	if src.TempBytes > tempBytes {
		tempBytes = src.TempBytes
	}
	result := &MigrationResult{
		SourceKind: src.Kind, SourceDBType: src.DBType,
		TargetType: target.Type, TargetDisplay: target.Display,
		Excluded: excluded, Tables: tableCountsFromDigests(expected),
		TotalDurationMs:         time.Since(start).Milliseconds(),
		StopWriteDurationMs:     stopDuration.Milliseconds(),
		TargetSwitchDurationMs:  stopDuration.Milliseconds(),
		SourceWriteStopMeasured: false,
		OfflineSwitchRequired:   true,
		PeakMemoryBytes:         peak,
		TempDiskBytes:           tempBytes,
		SafetyBackup:            safetyBackup,
		Verified:                true,
		Verification:            verification,
		Note:                    "offline controlled migration: source write-stop was not measured or enforced; stop the panel/writers before switching backend configuration, keep the source database untouched for rollback, and do not treat target write time as proof of source quiescence",
	}
	return result, nil
}

func applySQLiteMigration(opts MigrationOptions, target *targetState, src *preparedSource, backupPath string, manifest *BackupManifest, specs []backupTableSpec, excludedSet map[string]bool, verify func(tx *gorm.DB) error) (string, time.Duration, int64, error) {
	dir := filepath.Dir(target.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, 0, err
	}
	tmpFile, err := os.CreateTemp(dir, ".s-ui-migrate-*.db")
	if err != nil {
		return "", 0, 0, err
	}
	tempPath := tmpFile.Name()
	tmpFile.Close()
	if err := os.Remove(tempPath); err != nil {
		return "", 0, 0, err
	}
	defer func() {
		os.Remove(tempPath)
		os.Remove(tempPath + "-wal")
		os.Remove(tempPath + "-shm")
	}()
	tempDB, err := createEmptyCurrentSQLite(tempPath)
	if err != nil {
		return "", 0, 0, err
	}
	// Excluded tables in an existing target are preserved, matching restore
	// exclude semantics; for a new target they start empty.
	if target.Exists && len(excludedSet) > 0 {
		existingDB, err := gorm.Open(sqlite.Open(target.Path), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			closeGorm(tempDB)
			return "", 0, 0, err
		}
		tableByName := make(map[string]table)
		for _, t := range schema() {
			tableByName[t.name] = t
		}
		for name := range excludedSet {
			if !existingDB.Migrator().HasTable(name) {
				continue
			}
			t, ok := tableByName[name]
			if !ok {
				continue
			}
			if err := t.copyRows(existingDB, tempDB); err != nil {
				closeGorm(existingDB)
				closeGorm(tempDB)
				return "", 0, 0, fmt.Errorf("preserving excluded target table %s: %w", name, err)
			}
		}
		closeGorm(existingDB)
	}
	restoreStart := time.Now()
	_, err = restoreBackupInTransactionOnDB(tempDB, config.DBSQLite, backupPath, manifest, specs, src.workDir, false, false, verify, nil, nil)
	stopDuration := time.Since(restoreStart)
	if err != nil {
		closeGorm(tempDB)
		return "", 0, 0, err
	}
	closeGorm(tempDB)
	os.Remove(tempPath + "-wal")
	os.Remove(tempPath + "-shm")
	if err := os.Chmod(tempPath, 0o600); err != nil {
		return "", 0, 0, err
	}
	info, err := os.Stat(tempPath)
	if err != nil {
		return "", 0, 0, err
	}
	tempTargetBytes := info.Size()
	// Revalidate the actual target right before switching. This catches a
	// target created/changed after preflight or during the staging work.
	fresh, err := validateTarget(opts, opts.Source.Path)
	if err != nil {
		return "", 0, 0, fmt.Errorf("revalidating target before switch: %w", err)
	}
	if fresh.Exists != target.Exists || fresh.Fingerprint != target.Fingerprint || fresh.Type != target.Type {
		return "", 0, 0, errors.New("target database changed during migration; refusing to switch")
	}
	var safetyPath string
	if target.Exists {
		backupDir := target.SafeDir
		if backupDir == "" {
			backupDir = dir
		}
		if err := os.MkdirAll(backupDir, 0o700); err != nil {
			return "", 0, 0, fmt.Errorf("preparing safety backup directory: %w", err)
		}
		safetyPath = filepath.Join(backupDir, filepath.Base(target.Path)+".pre-migrate-"+time.Now().UTC().Format("20060102-150405.000000000"))
		if err := copyFileMode(target.Path, safetyPath, 0o600); err != nil {
			return "", 0, 0, fmt.Errorf("writing safety backup of existing SQLite target: %w", err)
		}
		safetyHash, _, err := hashFile(safetyPath)
		if err != nil {
			os.Remove(safetyPath)
			return "", 0, 0, fmt.Errorf("verifying safety backup: %w", err)
		}
		expectedTargetHash := strings.TrimPrefix(target.Fingerprint, "sqlite:")
		if safetyHash != expectedTargetHash {
			os.Remove(safetyPath)
			return "", 0, 0, errors.New("safety backup checksum does not match the preflight target")
		}
		if err := sqliteQuickCheck(safetyPath); err != nil {
			os.Remove(safetyPath)
			return "", 0, 0, fmt.Errorf("safety backup failed integrity check: %w", err)
		}
	}
	if MigrationBeforeTargetSwitchHook != nil {
		if err := MigrationBeforeTargetSwitchHook(); err != nil {
			if safetyPath != "" {
				os.Remove(safetyPath)
			}
			return "", 0, 0, err
		}
	}
	// Atomic rename replaces the existing target in one directory operation:
	// there is no window where the target path is absent. The persistent safety
	// backup above is the rollback source if the new file later proves bad.
	if err := os.Rename(tempPath, target.Path); err != nil {
		if safetyPath != "" {
			os.Remove(safetyPath)
		}
		return "", 0, 0, fmt.Errorf("activating migrated SQLite target: %w", err)
	}
	_ = os.Chmod(target.Path, 0o600)
	if safetyPath != "" {
		_ = os.Chmod(safetyPath, 0o600)
	}
	if err := syncDirectory(dir); err != nil {
		return "", 0, 0, fmt.Errorf("syncing target directory after switch: %w", err)
	}
	return safetyPath, stopDuration, tempTargetBytes, nil
}

func applyPostgresMigration(opts MigrationOptions, target *targetState, src *preparedSource, backupPath string, manifest *BackupManifest, specs []backupTableSpec, verify func(tx *gorm.DB) error) (string, time.Duration, int64, error) {
	tgtDB, err := gorm.Open(postgres.Open(opts.Target.DSN), &gorm.Config{
		Logger: gormlogger.Discard, DisableForeignKeyConstraintWhenMigrating: true,
	})
	if err != nil {
		return "", 0, 0, redactMigrationError(err, opts.Target.DSN)
	}
	defer closeGorm(tgtDB)

	// Persistent safety backup of an existing target, reusing the 01F .suibak
	// format and validation. It lives outside the temporary work directory.
	var safetyPath string
	if target.Exists {
		safetyDir := opts.SafetyDir
		if safetyDir == "" {
			safetyDir = config.GetDBFolderPath()
		}
		if err := os.MkdirAll(safetyDir, 0o700); err != nil {
			return "", 0, 0, fmt.Errorf("preparing PostgreSQL safety backup directory: %w", err)
		}
		safetyPath = filepath.Join(safetyDir, "pre-migrate-pg-"+time.Now().UTC().Format("20060102-150405.000000000")+".suibak")
		bf, err := os.OpenFile(safetyPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return "", 0, 0, fmt.Errorf("creating PostgreSQL safety backup: %w", err)
		}
		_, buildErr := BuildBackupFromDB(tgtDB, config.DBPostgres, "", bf)
		closeErr := bf.Close()
		if buildErr != nil || closeErr != nil {
			os.Remove(safetyPath)
			if buildErr != nil {
				return "", 0, 0, redactMigrationError(fmt.Errorf("writing PostgreSQL safety backup: %w", buildErr), opts.Target.DSN)
			}
			return "", 0, 0, closeErr
		}
		if _, err := InspectBackupFile(safetyPath); err != nil {
			os.Remove(safetyPath)
			return "", 0, 0, fmt.Errorf("validating PostgreSQL safety backup: %w", err)
		}
		// The target must still match the confirmed preflight state after the
		// backup was written.
		fresh, err := validateTarget(opts, opts.Source.Path)
		if err != nil {
			os.Remove(safetyPath)
			return "", 0, 0, fmt.Errorf("revalidating target after safety backup: %w", err)
		}
		if fresh.Fingerprint != target.Fingerprint {
			os.Remove(safetyPath)
			return "", 0, 0, errors.New("target PostgreSQL database changed during safety backup; refusing to overwrite")
		}
	}

	// Pre-switch verification runs inside the target transaction: first before
	// any DDL, then again after the access-exclusive locks. Any same-count
	// UPDATE or concurrent write is detected before the target data is switched.
	verifyPresent := func(tx *gorm.DB) error {
		return verifyTargetDigestsInTx(tx, target, true)
	}
	verifyLocked := func(tx *gorm.DB) error {
		return verifyTargetDigestsInTx(tx, target, false)
	}
	restoreStart := time.Now()
	_, err = restoreBackupInTransactionOnDB(tgtDB, config.DBPostgres, backupPath, manifest, specs, src.workDir, false, true, verify, verifyPresent, verifyLocked)
	stopDuration := time.Since(restoreStart)
	if err != nil {
		if safetyPath != "" {
			os.Remove(safetyPath)
		}
		return "", 0, 0, redactMigrationError(err, opts.Target.DSN)
	}
	return safetyPath, stopDuration, 0, nil
}

// verifyTargetDigestsInTx revalidates the actual target state inside the
// migration transaction. strictPresence also rejects tables added/dropped after
// preflight; the locked pass only rechecks the pre-existing tables (new schema
// tables may have been created by prepareSchema just before locking).
func verifyTargetDigestsInTx(tx *gorm.DB, target *targetState, strictPresence bool) error {
	var tables []string
	if err := tx.Raw(`SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename`).Scan(&tables).Error; err != nil {
		return err
	}
	known := make(map[string]bool)
	for _, spec := range schema() {
		known[spec.name] = true
	}
	currentKnown := make([]string, 0, len(tables))
	for _, table := range tables {
		if known[table] {
			currentKnown = append(currentKnown, table)
		} else if !strings.HasPrefix(table, "sui_restore_") {
			return fmt.Errorf("target PostgreSQL database gained non-s-ui table %q after preflight", table)
		}
	}
	if target.PresentTables == nil {
		target.PresentTables = []string{}
	}
	if strictPresence {
		if strings.Join(currentKnown, ",") != strings.Join(target.PresentTables, ",") {
			return errors.New("target PostgreSQL tables changed after preflight; refusing to overwrite")
		}
	}
	presentSet := make(map[string]bool, len(target.PresentTables))
	for _, table := range target.PresentTables {
		presentSet[table] = true
	}
	specs, err := backupTableSpecs(tx)
	if err != nil {
		return err
	}
	digests := make(map[string]tableDigest, len(target.PresentTables))
	for _, spec := range specs {
		if !presentSet[spec.name] {
			continue
		}
		if !tx.Migrator().HasTable(spec.name) {
			return fmt.Errorf("target PostgreSQL table %s disappeared after preflight", spec.name)
		}
		d, err := digestTable(tx, spec)
		if err != nil {
			return fmt.Errorf("digesting target table %s: %w", spec.name, err)
		}
		digests[spec.name] = d
	}
	actualFingerprint := "pg:empty"
	if len(target.PresentTables) > 0 {
		actualFingerprint = "pg:" + digestTablesFingerprint(digests)
	}
	if actualFingerprint != target.Fingerprint {
		return errors.New("target PostgreSQL content changed after preflight; refusing to overwrite")
	}
	return nil
}

func verifyMigrationTarget(tx *gorm.DB, sourceDB *gorm.DB, included []string, expected map[string]tableDigest, specs []backupTableSpec, excludedSet map[string]bool) ([]string, error) {
	specByName := make(map[string]backupTableSpec, len(specs))
	for _, spec := range specs {
		specByName[spec.name] = spec
	}
	checks := make([]string, 0, 16)
	for _, name := range included {
		spec, ok := specByName[name]
		if !ok {
			return nil, fmt.Errorf("unknown table %s", name)
		}
		got, err := digestTable(tx, spec)
		if err != nil {
			return nil, fmt.Errorf("verifying table %s: %w", name, err)
		}
		want := expected[name]
		if !got.equal(want) {
			return nil, fmt.Errorf("table %s content mismatch: target count=%d digest=%v, source count=%d digest=%v", name, got.Count, got.Sum, want.Count, want.Sum)
		}
	}
	checks = append(checks, fmt.Sprintf("tables_verified=%d", len(included)))
	if excludedSet["stats"] {
		if _, ok := expected["client_usage"]; !ok {
			return nil, errors.New("excluding stats must still verify client_usage")
		}
		checks = append(checks, "stats_excluded_client_usage_preserved")
	}
	// Referential integrity of phase-02 tables and no orphans.
	integrity := []struct {
		name string
		sql  string
	}{
		{"client_inbounds_orphans", `SELECT COUNT(*) FROM client_inbounds ci LEFT JOIN clients c ON c.id = ci.client_id LEFT JOIN inbounds i ON i.id = ci.inbound_id WHERE c.id IS NULL OR i.id IS NULL`},
		{"client_egress_bindings_orphans", `SELECT COUNT(*) FROM client_egress_bindings b LEFT JOIN clients c ON c.id = b.client_id LEFT JOIN outbounds o ON o.id = b.outbound_id WHERE c.id IS NULL OR o.id IS NULL`},
		{"client_usage_orphans", `SELECT COUNT(*) FROM client_usage u LEFT JOIN clients c ON c.id = u.client_id WHERE c.id IS NULL`},
	}
	for _, check := range integrity {
		var count int64
		if err := tx.Raw(check.sql).Scan(&count).Error; err != nil {
			return nil, fmt.Errorf("%s: %w", check.name, err)
		}
		if count != 0 {
			return nil, fmt.Errorf("%s: %d orphan rows", check.name, count)
		}
		checks = append(checks, check.name+"=0")
	}
	var clientsCount, usageCount int64
	if err := tx.Table("clients").Count(&clientsCount).Error; err != nil {
		return nil, err
	}
	if err := tx.Table("client_usage").Count(&usageCount).Error; err != nil {
		return nil, err
	}
	if clientsCount != usageCount {
		return nil, fmt.Errorf("client_usage rows=%d do not match clients=%d", usageCount, clientsCount)
	}
	checks = append(checks, fmt.Sprintf("clients=%d,usage=%d", clientsCount, usageCount))
	// Admin credentials and API tokens are compared as rows; summarize without secrets.
	var adminCount int64
	if err := tx.Table("users").Count(&adminCount).Error; err != nil {
		return nil, err
	}
	checks = append(checks, fmt.Sprintf("admins=%d", adminCount))
	var tokenCount int64
	if err := tx.Table("tokens").Count(&tokenCount).Error; err != nil {
		return nil, err
	}
	checks = append(checks, fmt.Sprintf("api_tokens=%d", tokenCount))

	// Panel secret equality and real subscription-token decryption check.
	sourceSecret, err := settingRead(sourceDB, "secret")
	if err != nil {
		return nil, err
	}
	targetSecret, err := settingRead(tx, "secret")
	if err != nil {
		return nil, err
	}
	if sourceSecret != targetSecret {
		return nil, errors.New("panel secret mismatch after migration")
	}
	checks = append(checks, "panel_secret_equal")
	decrypted, err := verifySubscriptionTokens(sourceDB, tx, targetSecret)
	if err != nil {
		return nil, err
	}
	checks = append(checks, fmt.Sprintf("subscription_tokens=cipher_equal,decrypted=%d", decrypted))
	// Usage totals across all clients (explicitly independent from stats).
	var upSource, downSource, upTarget, downTarget int64
	if err := sourceDB.Model(&model.ClientUsage{}).Select("COALESCE(SUM(total_up),0)").Scan(&upSource).Error; err != nil {
		return nil, err
	}
	if err := sourceDB.Model(&model.ClientUsage{}).Select("COALESCE(SUM(total_down),0)").Scan(&downSource).Error; err != nil {
		return nil, err
	}
	if err := tx.Model(&model.ClientUsage{}).Select("COALESCE(SUM(total_up),0)").Scan(&upTarget).Error; err != nil {
		return nil, err
	}
	if err := tx.Model(&model.ClientUsage{}).Select("COALESCE(SUM(total_down),0)").Scan(&downTarget).Error; err != nil {
		return nil, err
	}
	if upSource != upTarget || downSource != downTarget {
		return nil, fmt.Errorf("usage totals mismatch: source=%d/%d target=%d/%d", upSource, downSource, upTarget, downTarget)
	}
	checks = append(checks, fmt.Sprintf("usage_totals=%d/%d", upTarget, downTarget))
	return checks, nil
}

func settingRead(db *gorm.DB, key string) (string, error) {
	var row model.Setting
	if err := db.Where("key = ?", key).Limit(1).Find(&row).Error; err != nil {
		return "", err
	}
	return row.Value, nil
}

func decryptSubscriptionTokenValue(secret, encoded string) (string, bool) {
	if strings.TrimSpace(encoded) == "" || secret == "" {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", false
	}
	aead, err := cipher.NewGCM(block)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", false
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], nil)
	if err != nil {
		return "", false
	}
	return string(plain), true
}

func verifySubscriptionTokens(sourceDB, targetDB *gorm.DB, targetSecret string) (int, error) {
	const chunk = 500
	decrypted := 0
	tables := []string{"subscription_groups", "subscription_members"}
	for _, table := range tables {
		var lastID uint
		for {
			var sourceRows []struct {
				Id       uint
				TokenEnc string
				SubID    string
				Short    string
				Revoked  bool
			}
			if err := sourceDB.Table(table).
				Select("id, token_enc, sub_id, short_code AS short, revoked").
				Where("id > ?", lastID).Order("id ASC").Limit(chunk).Scan(&sourceRows).Error; err != nil {
				return 0, err
			}
			if len(sourceRows) == 0 {
				break
			}
			lastID = sourceRows[len(sourceRows)-1].Id
			ids := make([]uint, 0, len(sourceRows))
			for _, row := range sourceRows {
				ids = append(ids, row.Id)
			}
			var targetRows []struct {
				Id       uint
				TokenEnc string
				SubID    string
				Short    string
				Revoked  bool
			}
			if err := targetDB.Table(table).
				Select("id, token_enc, sub_id, short_code AS short, revoked").
				Where("id IN ?", ids).Order("id ASC").Scan(&targetRows).Error; err != nil {
				return 0, err
			}
			type tokenRow struct {
				TokenEnc string
				SubID    string
				Short    string
				Revoked  bool
			}
			byID := make(map[uint]tokenRow, len(targetRows))
			for _, tr := range targetRows {
				byID[tr.Id] = tokenRow{tr.TokenEnc, tr.SubID, tr.Short, tr.Revoked}
			}
			for _, row := range sourceRows {
				tr, ok := byID[row.Id]
				if !ok {
					return 0, fmt.Errorf("%s row %d missing on target", table, row.Id)
				}
				if row.TokenEnc != "" {
					srcPlain, srcOK := decryptSubscriptionTokenValue(targetSecret, row.TokenEnc)
					if !srcOK {
						return 0, fmt.Errorf("%s row %d source ciphertext cannot be decrypted with the panel secret", table, row.Id)
					}
					tgtPlain, tgtOK := decryptSubscriptionTokenValue(targetSecret, tr.TokenEnc)
					if !tgtOK {
						return 0, fmt.Errorf("%s row %d target ciphertext cannot be decrypted with the panel secret", table, row.Id)
					}
					if srcPlain != tgtPlain {
						return 0, fmt.Errorf("%s row %d subscription token plaintext mismatch", table, row.Id)
					}
					decrypted++
				} else if tr.TokenEnc != "" {
					return 0, fmt.Errorf("%s row %d target has unexpected token ciphertext", table, row.Id)
				}
				if tr.TokenEnc != row.TokenEnc || tr.SubID != row.SubID || tr.Short != row.Short || tr.Revoked != row.Revoked {
					return 0, fmt.Errorf("%s row %d subscription identity changed", table, row.Id)
				}
			}
			if len(sourceRows) < chunk {
				break
			}
		}
	}
	return decrypted, nil
}
