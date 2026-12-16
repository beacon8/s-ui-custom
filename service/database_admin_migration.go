package service

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
)

// Panel cross-database migration is a controlled snapshot migration built on
// the 02D data APIs. The panel never accepts server paths, DSNs or environment
// variable names from the browser, never returns the data layer's raw reports
// or paths, and never switches service backend configuration automatically.
const (
	MigrationTargetDSNEnv = "SUI_MIGRATE_TARGET_DSN"

	MigrationSourceUploadKind = "upload"

	migrationSourceSnapshot = "snapshot"
	migrationSourceBackup   = "backup"
	migrationSourceUpload   = "upload"

	migrationTargetSQLite   = "sqlite"
	migrationTargetPostgres = "postgres"

	migrationWorkDirName   = "migration-work"
	migrationTargetDirName = "migration-targets"

	lastMigrationSettingKey = "databaseAdminLastMigration"
	maxMigrationUploadBytes = int64(4 << 30)

	migrationPreviewMarkerName  = ".preview-expiry"
	migrationPreviewOrphanGrace = time.Hour
)

var migrationWorkNameRe = regexp.MustCompile(`^work-[0-9a-f]{48}$`)

var migrationConfirmTTL = 15 * time.Minute

const (
	migrationStopWriteText          = "Snapshot migration only: writes made after the snapshot are not included and are never caught up automatically. Source write-stop is not measured or enforced by this migration. For fresh data, stop panel/database writes, run preflight again and confirm a new snapshot before an offline manual switch."
	migrationSwitchText             = "Offline manual switch required: after confirmation, stop the panel and all writes, point the service database configuration at the managed target manually, then start the panel and verify login, API tokens, subscriptions, client bindings and usage. The panel never rewrites service configuration or switches the backend automatically, and target write time is not a measurement of source write-stop."
	migrationRollbackText           = "If preflight refuses a migration the source database is unchanged and no empty target is activated. If a confirmed execution reports an error or an uncertain outcome, the target may already have been written even when confirmation state is incomplete: keep the source untouched, verify the controlled target identifier before any retry or manual switch, do not automatically retry, and roll back a manual switch by pointing configuration back at the untouched source (or its safety backup) only after stopping writes."
	migrationExecutionUncertainText = "Migration execution did not produce a verified result. The target database may have been written or the confirmation state may be incomplete. Verify the controlled target and source before any retry or switch; do not automatically retry this confirmation or switch the service backend."
)

type MigrationTargetCapability struct {
	Type      string `json:"type"`
	Available bool   `json:"available"`
	Hint      string `json:"hint,omitempty"`
}

type MigrationConflictView struct {
	Severity  string `json:"severity"`
	Kind      string `json:"kind"`
	Table     string `json:"table"`
	ObjectID  uint   `json:"objectId,omitempty"`
	RelatedID uint   `json:"relatedId,omitempty"`
	Field     string `json:"field,omitempty"`
	Count     int    `json:"count,omitempty"`
	Message   string `json:"message"`
}

type MigrationPreflightView struct {
	MigrationID             string                  `json:"migrationId"`
	Valid                   bool                    `json:"valid"`
	SourceKind              string                  `json:"sourceKind"`
	SourceType              string                  `json:"sourceType"`
	SourceVersion           string                  `json:"sourceVersion"`
	SourceSizeBytes         int64                   `json:"sourceSizeBytes"`
	TargetType              string                  `json:"targetType"`
	TargetLabel             string                  `json:"targetLabel"`
	TargetID                string                  `json:"targetId,omitempty"`
	TargetExists            bool                    `json:"targetExists"`
	Overwrite               bool                    `json:"overwrite"`
	Excluded                []string                `json:"excluded,omitempty"`
	Tables                  map[string]int64        `json:"tables"`
	Conflicts               []MigrationConflictView `json:"conflicts,omitempty"`
	EstimatedTempBytes      int64                   `json:"estimatedTempBytes"`
	IssuedAt                int64                   `json:"issuedAt,omitempty"`
	ExpiresAt               int64                   `json:"expiresAt,omitempty"`
	SnapshotMigration       bool                    `json:"snapshotMigration"`
	AutoSwitch              bool                    `json:"autoSwitch"`
	AutoCatchUp             bool                    `json:"autoCatchUp"`
	SourceWriteStopMeasured bool                    `json:"sourceWriteStopMeasured"`
	OfflineSwitchRequired   bool                    `json:"offlineSwitchRequired"`
	StopWriteImpact         string                  `json:"stopWriteImpact"`
	SwitchInstructions      string                  `json:"switchInstructions"`
	RollbackInstructions    string                  `json:"rollbackInstructions"`
}

type MigrationResultView struct {
	Status                  string           `json:"status"`
	At                      int64            `json:"at"`
	Error                   string           `json:"error,omitempty"`
	Verified                bool             `json:"verified"`
	SourceKind              string           `json:"sourceKind"`
	SourceType              string           `json:"sourceType"`
	SourceVersion           string           `json:"sourceVersion"`
	TargetType              string           `json:"targetType"`
	TargetLabel             string           `json:"targetLabel"`
	TargetID                string           `json:"targetId,omitempty"`
	Excluded                []string         `json:"excluded,omitempty"`
	Tables                  map[string]int64 `json:"tables,omitempty"`
	TotalDurationMs         int64            `json:"totalDurationMs"`
	TargetSwitchDurationMs  int64            `json:"targetSwitchDurationMs"`
	PeakMemoryBytes         uint64           `json:"peakMemoryBytes"`
	TempDiskBytes           int64            `json:"tempDiskBytes"`
	Verification            []string         `json:"verification,omitempty"`
	SnapshotMigration       bool             `json:"snapshotMigration"`
	AutoSwitch              bool             `json:"autoSwitch"`
	AutoCatchUp             bool             `json:"autoCatchUp"`
	SourceWriteStopMeasured bool             `json:"sourceWriteStopMeasured"`
	OfflineSwitchRequired   bool             `json:"offlineSwitchRequired"`
	TargetMayHaveChanged    bool             `json:"targetMayHaveChanged"`
	StopWriteImpact         string           `json:"stopWriteImpact,omitempty"`
	SwitchInstructions      string           `json:"switchInstructions"`
	RollbackInstructions    string           `json:"rollbackInstructions"`
}

// MigrationConfirmBusy is the structured busy response for a confirmation
// request. The UI keeps the current preview on this response instead of
// parsing human-readable error text.
type MigrationConfirmBusy struct {
	Busy      bool `json:"busy"`
	Retryable bool `json:"retryable"`
}

// MigrationPreflightRequest is built by the API layer only from fixed fields
// and a controlled upload stream; no server path, DSN or env name is accepted.
type MigrationPreflightRequest struct {
	ActorID        uint
	SourceKind     string
	BackupID       string
	TargetKind     string
	IncludeHistory bool
	Upload         io.Reader
}

type migrationSession struct {
	ID                 string
	ActorID            uint
	Options            database.MigrationOptions
	DataToken          string
	ExpiresAt          time.Time
	Timer              *time.Timer
	WorkDir            string
	SourceKind         string
	SourceType         string
	SourceVersion      string
	SourceSizeBytes    int64
	TargetType         string
	TargetID           string
	TargetPath         string
	TargetLabel        string
	Tables             map[string]int64
	Excluded           []string
	EstimatedTempBytes int64
}

var (
	migrationSessionsMu sync.Mutex
	migrationSessions   = map[string]*migrationSession{}
)

func migrationWorkRoot() string {
	return filepath.Join(config.GetDBFolderPath(), migrationWorkDirName)
}

func migrationTargetRoot() string {
	return filepath.Join(config.GetDBFolderPath(), migrationTargetDirName)
}

// ensurePrivateDirectory establishes a panel-owned 0700 directory without
// changing the mode or owner of an existing operator directory and without
// following symlinks. Only an absent directory is created; an existing path
// must already be a real directory owned by this user with mode 0700.
func ensurePrivateDirectory(path string) error {
	parent := filepath.Dir(path)
	parentInfo, err := os.Lstat(parent)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if !parentInfo.IsDir() || parentInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("private directory parent is not a real directory")
	}
	if createdParent, err := os.Lstat(parent); err != nil || !createdParent.IsDir() || createdParent.Mode()&os.ModeSymlink != 0 {
		return errors.New("private directory parent is not a real directory")
	}

	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if mkErr := os.Mkdir(path, 0o700); mkErr != nil {
			if !os.IsExist(mkErr) {
				return mkErr
			}
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("private path is not a real directory")
	}
	if !fileOwnedByCurrentUser(info) {
		return errors.New("private directory is not owned by the current user")
	}
	if info.Mode().Perm() != 0o700 {
		return errors.New("private directory has unsafe permissions")
	}
	return nil
}

func newMigrationRandomID() (string, error) {
	suffix, err := randomHex(24)
	if err != nil {
		return "", err
	}
	return suffix, nil
}

// migrationTargetPathForID maps the controlled target identifier returned to
// the operator to the panel-private SQLite target file. The full path is never
// sent over the API.
func migrationTargetPathForID(id string) string {
	return filepath.Join(migrationTargetRoot(), "sqlite-"+id+".db")
}

func removeMigrationWorkDir(dir string) {
	if dir == "" {
		return
	}
	// Only remove a direct child of the panel-owned migration work root when
	// it is a real directory owned by this user (never a symlink or target).
	rootInfo, err := os.Lstat(migrationWorkRoot())
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() || !fileOwnedByCurrentUser(rootInfo) {
		return
	}
	root, err := filepath.Abs(migrationWorkRoot())
	if err != nil {
		return
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return
	}
	if filepath.Dir(abs) != root {
		return
	}
	info, err := os.Lstat(abs)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !fileOwnedByCurrentUser(info) {
		return
	}
	_ = os.RemoveAll(abs)
}

func writeMigrationPreviewMarker(dir string, expiry time.Time) error {
	path := filepath.Join(dir, migrationPreviewMarkerName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(strconv.FormatInt(expiry.Unix(), 10)); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// cleanupOrphanMigrationPreviewDirs removes only work directories that prove
// they belong to this installation and are expired past the grace period.
// After a process restart the timer map is gone; these markers let the next
// panel operation clean old snapshots/uploads without touching targets,
// safety backups, active sessions or unrecognized/unsafe entries.
func cleanupOrphanMigrationPreviewDirs(now time.Time) {
	// Orphan scanning reuses the existing installation maintenance lock
	// non-blockingly. While a migration/backup/restore owns that lock (the
	// in-memory map entry is already consumed during RunMigration), scanning
	// skips instead of deleting an in-flight preview workdir. Callers invoke
	// this outside the maintenance lock, so there is no nested acquisition.
	release, acquired, err := tryAcquireDatabaseOperation()
	if err != nil || !acquired {
		return
	}
	defer release()
	root := migrationWorkRoot()
	rootInfo, err := os.Lstat(root)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() || !fileOwnedByCurrentUser(rootInfo) || rootInfo.Mode().Perm() != 0o700 {
		return
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return
	}
	active := map[string]bool{}
	migrationSessionsMu.Lock()
	for _, sess := range migrationSessions {
		if sess.WorkDir != "" {
			if abs, err := filepath.Abs(sess.WorkDir); err == nil {
				active[abs] = true
			}
		}
	}
	migrationSessionsMu.Unlock()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !migrationWorkNameRe.MatchString(entry.Name()) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		abs, err := filepath.Abs(path)
		if err != nil || filepath.Dir(abs) != rootAbs || active[abs] {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !fileOwnedByCurrentUser(info) || info.Mode().Perm() != 0o700 {
			continue
		}
		markerPath := filepath.Join(path, migrationPreviewMarkerName)
		markerInfo, err := os.Lstat(markerPath)
		if err != nil || markerInfo.Mode()&os.ModeSymlink != 0 || !markerInfo.Mode().IsRegular() || !fileOwnedByCurrentUser(markerInfo) || markerInfo.Mode().Perm() != 0o600 || markerInfo.Size() <= 0 || markerInfo.Size() > 32 {
			continue
		}
		raw, err := os.ReadFile(markerPath)
		if err != nil {
			continue
		}
		expiry, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || expiry <= 0 {
			continue
		}
		if now.Unix() > expiry+int64(migrationPreviewOrphanGrace/time.Second) {
			removeMigrationWorkDir(path)
		}
	}
}

func migrationTargetCapabilities() []MigrationTargetCapability {
	pgConfigured := strings.TrimSpace(os.Getenv(MigrationTargetDSNEnv)) != ""
	pgHint := "Set SUI_MIGRATE_TARGET_DSN in the service environment to a dedicated empty PostgreSQL target database and restart the panel. Existing target databases are rejected by the panel."
	if pgConfigured {
		pgHint = "Uses the server-side SUI_MIGRATE_TARGET_DSN target. The panel only accepts an independent empty database as target."
	}
	return []MigrationTargetCapability{
		{Type: migrationTargetSQLite, Available: true, Hint: "Creates a separate managed SQLite target under the panel-private data folder; the active database is never overwritten."},
		{Type: migrationTargetPostgres, Available: pgConfigured, Hint: pgHint},
	}
}

var (
	migrationURLRe      = regexp.MustCompile(`(?i)postgres(?:ql)?://[^\s"']+`)
	migrationPasswordRe = regexp.MustCompile(`(?i)\b(password|pass|pwd)=([^\s&"']+)`)
	migrationUnixPathRe = regexp.MustCompile(`(^|[\s"'(=:>])/([^\s"'<>]+)`)
	migrationWinPathRe  = regexp.MustCompile(`(^|[\s"'(=:>])[A-Za-z]:\\[^\s"'<>]+`)
)

func sanitizeMigrationText(message string, redactions ...string) string {
	message = strings.TrimSpace(message)
	if dsn := strings.TrimSpace(os.Getenv(MigrationTargetDSNEnv)); dsn != "" {
		message = strings.ReplaceAll(message, dsn, "[redacted]")
	}
	if dsn, err := config.GetDBDSN(); err == nil && dsn != "" {
		message = strings.ReplaceAll(message, dsn, "[redacted]")
	}
	// Longest explicit values first so substrings do not leave fragments.
	cleaned := make([]string, 0, len(redactions))
	for _, r := range redactions {
		r = strings.TrimSpace(r)
		if r != "" {
			cleaned = append(cleaned, r)
		}
	}
	for _, r := range cleaned {
		message = strings.ReplaceAll(message, r, "<redacted>")
	}
	message = migrationURLRe.ReplaceAllString(message, "postgres://[redacted]")
	message = migrationPasswordRe.ReplaceAllString(message, "$1=[redacted]")
	message = migrationUnixPathRe.ReplaceAllString(message, "$1<path>")
	message = migrationWinPathRe.ReplaceAllString(message, "$1<path>")
	message = strings.Join(strings.Fields(message), " ")
	if len(message) > 400 {
		message = message[:400]
	}
	if message == "" {
		message = "database migration failed"
	}
	return message
}

func sanitizeMigrationError(err error, opts database.MigrationOptions) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrDatabaseOperationInProgress) {
		return err
	}
	return errors.New(sanitizeMigrationText(err.Error(),
		opts.Source.DSN, opts.Target.DSN, opts.Source.Path, opts.Target.Path, opts.StateDir,
		config.GetDBFolderPath(), config.GetDBPath(), migrationWorkRoot(), migrationTargetRoot(), managedBackupDir()))
}

func copyMigrationSourceTables(tables map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(tables))
	for name, rows := range tables {
		out[name] = rows
	}
	return out
}

func copyMigrationExcluded(excluded []string, excludeOption string) []string {
	out := append([]string(nil), excluded...)
	if excludeOption == "stats" {
		found := false
		for _, name := range out {
			if name == "stats" {
				found = true
				break
			}
		}
		if !found {
			out = append(out, "stats")
		}
	}
	return out
}

func buildMigrationPreflightView(report *database.MigrationPreflight, sourceKind string, sourceBytes int64, targetKind, targetID, targetLabel, excludeOption string) *MigrationPreflightView {
	conflicts := make([]MigrationConflictView, 0, len(report.Conflicts))
	for _, c := range report.Conflicts {
		conflicts = append(conflicts, MigrationConflictView{
			Severity:  c.Severity,
			Kind:      c.Kind,
			Table:     c.Table,
			ObjectID:  c.ObjectID,
			RelatedID: c.RelatedID,
			Field:     c.Field,
			Count:     c.Count,
			Message:   sanitizeMigrationText(c.Message),
		})
	}
	targetType := report.TargetType
	if targetType == "" {
		targetType = targetKind
	}
	return &MigrationPreflightView{
		Valid:                   report.Valid && !report.TargetExists && !report.Overwrite,
		SourceKind:              sourceKind,
		SourceType:              report.SourceDBType,
		SourceVersion:           report.SourceSchemaVersion,
		SourceSizeBytes:         sourceBytes,
		TargetType:              targetType,
		TargetLabel:             targetLabel,
		TargetID:                targetID,
		TargetExists:            report.TargetExists,
		Overwrite:               report.Overwrite,
		Excluded:                copyMigrationExcluded(report.Excluded, excludeOption),
		Tables:                  copyMigrationSourceTables(report.Tables),
		Conflicts:               conflicts,
		EstimatedTempBytes:      report.EstimatedTempBytes,
		IssuedAt:                report.IssuedAt,
		ExpiresAt:               report.ExpiresAt,
		SnapshotMigration:       true,
		AutoSwitch:              false,
		AutoCatchUp:             false,
		SourceWriteStopMeasured: false,
		OfflineSwitchRequired:   true,
		StopWriteImpact:         migrationStopWriteText,
		SwitchInstructions:      migrationSwitchText,
		RollbackInstructions:    migrationRollbackText,
	}
}

func buildMigrationResultView(sess *migrationSession, raw *database.MigrationResult, at int64) *MigrationResultView {
	verification := make([]string, 0, len(raw.Verification))
	for _, check := range raw.Verification {
		verification = append(verification, sanitizeMigrationText(check,
			sess.Options.Source.DSN, sess.Options.Target.DSN, sess.Options.Source.Path, sess.Options.Target.Path,
			config.GetDBFolderPath(), config.GetDBPath()))
	}
	tables := raw.Tables
	if tables == nil {
		tables = sess.Tables
	}
	excluded := raw.Excluded
	if excluded == nil {
		excluded = sess.Excluded
	}
	targetType := raw.TargetType
	if targetType == "" {
		targetType = sess.TargetType
	}
	return &MigrationResultView{
		Status:                  "success",
		At:                      at,
		Verified:                raw.Verified,
		SourceKind:              sess.SourceKind,
		SourceType:              sess.SourceType,
		SourceVersion:           sess.SourceVersion,
		TargetType:              targetType,
		TargetLabel:             sess.TargetLabel,
		TargetID:                sess.TargetID,
		Excluded:                copyMigrationExcluded(excluded, ""),
		Tables:                  copyMigrationSourceTables(tables),
		TotalDurationMs:         raw.TotalDurationMs,
		TargetSwitchDurationMs:  raw.TargetSwitchDurationMs,
		PeakMemoryBytes:         raw.PeakMemoryBytes,
		TempDiskBytes:           raw.TempDiskBytes,
		Verification:            verification,
		SnapshotMigration:       true,
		AutoSwitch:              false,
		AutoCatchUp:             false,
		SourceWriteStopMeasured: raw.SourceWriteStopMeasured,
		OfflineSwitchRequired:   true,
		TargetMayHaveChanged:    false,
		StopWriteImpact:         migrationStopWriteText,
		SwitchInstructions:      migrationSwitchText,
		RollbackInstructions:    migrationRollbackText,
	}
}

func buildFailedMigrationResultView(sess *migrationSession, at int64, safeError string) *MigrationResultView {
	return &MigrationResultView{
		Status:                  "failed",
		At:                      at,
		Error:                   safeError,
		Verified:                false,
		SourceKind:              sess.SourceKind,
		SourceType:              sess.SourceType,
		SourceVersion:           sess.SourceVersion,
		TargetType:              sess.TargetType,
		TargetLabel:             sess.TargetLabel,
		TargetID:                sess.TargetID,
		Excluded:                append([]string(nil), sess.Excluded...),
		Tables:                  copyMigrationSourceTables(sess.Tables),
		SnapshotMigration:       true,
		AutoSwitch:              false,
		AutoCatchUp:             false,
		SourceWriteStopMeasured: false,
		OfflineSwitchRequired:   true,
		TargetMayHaveChanged:    true,
		StopWriteImpact:         migrationStopWriteText,
		SwitchInstructions:      migrationSwitchText,
		RollbackInstructions:    migrationRollbackText,
	}
}

func (s *DatabaseAdminService) persistLastMigration(view *MigrationResultView) error {
	raw, err := json.Marshal(view)
	if err != nil {
		return err
	}
	return writeBackupSettings(map[string]string{lastMigrationSettingKey: string(raw)})
}

func parseLastMigration(values map[string]string) *MigrationResultView {
	raw := strings.TrimSpace(values[lastMigrationSettingKey])
	if raw == "" {
		return nil
	}
	var view MigrationResultView
	if err := json.Unmarshal([]byte(raw), &view); err != nil || view.Status == "" {
		return nil
	}
	view.OfflineSwitchRequired = true
	if view.Status == "failed" {
		view.TargetMayHaveChanged = true
	}
	return &view
}

func conflictContainsStats(excluded []string) bool {
	for _, name := range excluded {
		if name == "stats" {
			return true
		}
	}
	return false
}

// PreflightMigration creates a frozen snapshot or accepts a controlled
// backup/upload, runs database.PreflightMigration against a server-chosen
// empty target, and stores an unpredictable one-time confirmation session.
func (s *DatabaseAdminService) PreflightMigration(req MigrationPreflightRequest) (*MigrationPreflightView, error) {
	actorID := req.ActorID
	if actorID == 0 {
		return nil, errors.New("not authorized")
	}
	sourceKind := strings.ToLower(strings.TrimSpace(req.SourceKind))
	if sourceKind == "" {
		sourceKind = migrationSourceSnapshot
	}
	switch sourceKind {
	case migrationSourceSnapshot, migrationSourceBackup, migrationSourceUpload:
	default:
		return nil, errors.New("unsupported migration source")
	}
	targetKind := strings.ToLower(strings.TrimSpace(req.TargetKind))
	switch targetKind {
	case migrationTargetSQLite, migrationTargetPostgres:
	default:
		return nil, errors.New("migration target must be sqlite or postgres")
	}
	if targetKind == migrationTargetPostgres && strings.TrimSpace(os.Getenv(MigrationTargetDSNEnv)) == "" {
		return nil, errors.New("PostgreSQL migration target is not configured on the server; set SUI_MIGRATE_TARGET_DSN to a dedicated empty target database and restart the panel")
	}

	now := s.now()
	cleanupExpiredMigrationSessions(now)
	var workDir string
	cleanupWork := true
	defer func() {
		if cleanupWork && workDir != "" {
			removeMigrationWorkDir(workDir)
		}
	}()
	var sourcePath string
	// Every preview owns a private work directory (source snapshot/upload,
	// data-layer confirmation state and expiry marker) removed on confirm,
	// cancel, expiry or proven orphan cleanup.
	if err := ensurePrivateDirectory(migrationWorkRoot()); err != nil {
		return nil, errors.New("unable to prepare private migration staging directory")
	}
	workID, err := newMigrationRandomID()
	if err != nil {
		return nil, errors.New("unable to create migration staging identifier")
	}
	workDir = filepath.Join(migrationWorkRoot(), "work-"+workID)
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return nil, errors.New("unable to prepare private migration staging directory")
	}
	if err := ensurePrivateDirectory(workDir); err != nil {
		removeMigrationWorkDir(workDir)
		return nil, errors.New("unable to prepare private migration staging directory")
	}

	var excludeOption string
	switch sourceKind {
	case migrationSourceBackup:
		path, err := s.ManagedBackupPath(req.BackupID)
		if err != nil {
			return nil, errors.New(sanitizeMigrationText(err.Error()))
		}
		sourcePath = path
		manifest, err := database.InspectBackupFile(sourcePath)
		if err != nil {
			return nil, errors.New("source backup is not a valid .suibak backup: " + sanitizeMigrationText(err.Error()))
		}
		if !req.IncludeHistory || conflictContainsStats(manifest.Excluded) {
			excludeOption = "stats"
		}
	case migrationSourceUpload:
		if req.Upload == nil {
			return nil, errors.New("missing .suibak upload")
		}
		sourcePath = filepath.Join(workDir, "source.suibak")
		f, err := os.OpenFile(sourcePath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			return nil, errors.New("unable to prepare private migration upload")
		}
		_ = f.Chmod(0o600)
		n, copyErr := io.Copy(f, io.LimitReader(req.Upload, maxMigrationUploadBytes+1))
		closeErr := f.Close()
		if copyErr != nil {
			return nil, errors.New("unable to store uploaded .suibak backup")
		}
		if closeErr != nil {
			return nil, errors.New("unable to store uploaded .suibak backup")
		}
		if n > maxMigrationUploadBytes {
			return nil, errors.New("uploaded backup is too large")
		}
		manifest, err := database.InspectBackupFile(sourcePath)
		if err != nil {
			return nil, errors.New("uploaded file is not a valid .suibak backup: " + sanitizeMigrationText(err.Error()))
		}
		if !req.IncludeHistory || conflictContainsStats(manifest.Excluded) {
			excludeOption = "stats"
		}
	case migrationSourceSnapshot:
		if !req.IncludeHistory {
			excludeOption = "stats"
		}
	}

	var view *MigrationPreflightView
	var opts database.MigrationOptions
	lockErr := WithDatabaseOperation(func() error {
		var sourceBytes int64
		if sourceKind == migrationSourceSnapshot {
			sourcePath = filepath.Join(workDir, "source.suibak")
			f, err := os.OpenFile(sourcePath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_ = f.Chmod(0o600)
			_, buildErr := database.BuildBackup(f, excludeOption)
			closeErr := f.Close()
			if buildErr != nil {
				return buildErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
		st, err := os.Stat(sourcePath)
		if err != nil {
			return err
		}
		sourceBytes = st.Size()

		targetID, err := newMigrationRandomID()
		if err != nil {
			return err
		}
		targetLabel := "Panel-managed SQLite target"
		targetPath := ""
		if targetKind == migrationTargetSQLite {
			if err := ensurePrivateDirectory(migrationTargetRoot()); err != nil {
				return err
			}
			targetPath = migrationTargetPathForID(targetID)
			if _, statErr := os.Stat(targetPath); !os.IsNotExist(statErr) {
				return errors.New("managed SQLite migration target already exists")
			}
			opts = database.MigrationOptions{
				Source:    database.MigrationSource{Type: "backup", Path: sourcePath},
				Target:    database.MigrationTarget{Type: migrationTargetSQLite, Path: targetPath},
				Exclude:   excludeOption,
				SafetyDir: migrationTargetRoot(),
			}
		} else {
			targetLabel = "Configured PostgreSQL target (SUI_MIGRATE_TARGET_DSN)"
			opts = database.MigrationOptions{
				Source:  database.MigrationSource{Type: "backup", Path: sourcePath},
				Target:  database.MigrationTarget{Type: migrationTargetPostgres, DSN: os.Getenv(MigrationTargetDSNEnv)},
				Exclude: excludeOption,
			}
		}
		opts.StateDir = filepath.Join(workDir, "state")
		report, err := database.PreflightMigration(opts)
		if err != nil {
			return sanitizeMigrationError(err, opts)
		}
		if report == nil {
			return errors.New("migration preflight returned no report")
		}
		if report.TargetExists || report.Overwrite {
			return errors.New("migration target must be an independent empty database; existing targets are not allowed from the panel")
		}
		view = buildMigrationPreflightView(report, sourceKind, sourceBytes, targetKind, targetID, targetLabel, excludeOption)
		if !report.Valid {
			return nil
		}
		sessionID, err := newMigrationRandomID()
		if err != nil {
			return err
		}
		ttl := migrationConfirmTTL
		if report.ExpiresAt > 0 {
			tokenTTL := time.Unix(report.ExpiresAt, 0).Sub(now)
			if tokenTTL > 0 && tokenTTL < ttl {
				ttl = tokenTTL
			}
		}
		expires := now.Add(ttl)
		sess := &migrationSession{
			ID:                 sessionID,
			ActorID:            actorID,
			Options:            opts,
			DataToken:          report.ConfirmToken,
			ExpiresAt:          expires,
			WorkDir:            workDir,
			SourceKind:         sourceKind,
			SourceType:         view.SourceType,
			SourceVersion:      view.SourceVersion,
			SourceSizeBytes:    view.SourceSizeBytes,
			TargetType:         view.TargetType,
			TargetID:           view.TargetID,
			TargetPath:         targetPath,
			TargetLabel:        view.TargetLabel,
			Tables:             copyMigrationSourceTables(view.Tables),
			Excluded:           append([]string(nil), view.Excluded...),
			EstimatedTempBytes: view.EstimatedTempBytes,
		}
		if err := writeMigrationPreviewMarker(workDir, expires); err != nil {
			return errors.New("unable to record private migration preview expiry")
		}
		sess.Timer = time.AfterFunc(ttl, func() { expireMigrationSession(sessionID) })
		migrationSessionsMu.Lock()
		migrationSessions[sessionID] = sess
		migrationSessionsMu.Unlock()
		view.MigrationID = sessionID
		view.IssuedAt = now.Unix()
		view.ExpiresAt = expires.Unix()
		cleanupWork = false
		return nil
	})
	if lockErr != nil {
		if errors.Is(lockErr, ErrDatabaseOperationInProgress) {
			return nil, lockErr
		}
		return nil, sanitizeMigrationError(lockErr, opts)
	}
	return view, nil
}

func migrationSessionPrecheck(actorID uint, id string, now time.Time) error {
	migrationSessionsMu.Lock()
	sess := migrationSessions[id]
	if sess == nil {
		migrationSessionsMu.Unlock()
		return errors.New("unknown or expired migration request")
	}
	if sess.ActorID != actorID {
		migrationSessionsMu.Unlock()
		return errors.New("not authorized for this migration request")
	}
	if now.After(sess.ExpiresAt) {
		delete(migrationSessions, id)
		if sess.Timer != nil {
			sess.Timer.Stop()
		}
		migrationSessionsMu.Unlock()
		removeMigrationWorkDir(sess.WorkDir)
		return errors.New("migration confirmation expired; run preflight again")
	}
	migrationSessionsMu.Unlock()
	return nil
}

func consumeMigrationSession(actorID uint, id string, now time.Time) (*migrationSession, error) {
	migrationSessionsMu.Lock()
	sess := migrationSessions[id]
	if sess == nil {
		migrationSessionsMu.Unlock()
		return nil, errors.New("unknown or expired migration request")
	}
	if sess.ActorID != actorID {
		migrationSessionsMu.Unlock()
		return nil, errors.New("not authorized for this migration request")
	}
	if now.After(sess.ExpiresAt) {
		delete(migrationSessions, id)
		if sess.Timer != nil {
			sess.Timer.Stop()
		}
		migrationSessionsMu.Unlock()
		removeMigrationWorkDir(sess.WorkDir)
		return nil, errors.New("migration confirmation expired; run preflight again")
	}
	if sess.Timer != nil {
		sess.Timer.Stop()
	}
	delete(migrationSessions, id)
	migrationSessionsMu.Unlock()
	return sess, nil
}

func expireMigrationSession(id string) {
	migrationSessionsMu.Lock()
	sess := migrationSessions[id]
	if sess != nil {
		delete(migrationSessions, id)
		if sess.Timer != nil {
			sess.Timer.Stop()
		}
	}
	migrationSessionsMu.Unlock()
	if sess != nil {
		removeMigrationWorkDir(sess.WorkDir)
	}
}

// InvalidateMigrationPreviewsAfterDatabaseSwitch clears every pending panel
// migration preview after a successful or uncertain database switch. Callers
// invoke it inside the same exclusive switch section as the client-selection
// invalidation. It stops timers, drops confirmation tokens/sessions and removes
// only the sessions' own panel-private work directories; safety backups, user
// source files, managed targets and unrelated/CLI directories are untouched.
func InvalidateMigrationPreviewsAfterDatabaseSwitch() int {
	migrationSessionsMu.Lock()
	sessions := make([]*migrationSession, 0, len(migrationSessions))
	for id, sess := range migrationSessions {
		delete(migrationSessions, id)
		if sess != nil {
			if sess.Timer != nil {
				sess.Timer.Stop()
			}
			sessions = append(sessions, sess)
		}
	}
	migrationSessionsMu.Unlock()
	for _, sess := range sessions {
		removeMigrationWorkDir(sess.WorkDir)
		sess.DataToken = ""
		sess.WorkDir = ""
	}
	return len(sessions)
}

// ConfirmMigration executes the stored snapshot migration once for the same
// administrator. Busy lock contention leaves the session available for retry;
// success, failure, cancellation, expiry or a different administrator consume
// or reject it according to the one-time confirmation rules.
func (s *DatabaseAdminService) ConfirmMigration(actorID uint, migrationID string) (*MigrationResultView, error) {
	migrationID = strings.TrimSpace(migrationID)
	if actorID == 0 {
		return nil, errors.New("not authorized")
	}
	if migrationID == "" {
		return nil, errors.New("missing migration confirmation id")
	}
	cleanupExpiredMigrationSessions(s.now())
	if err := migrationSessionPrecheck(actorID, migrationID, s.now()); err != nil {
		return nil, err
	}
	var result *MigrationResultView
	lockErr := WithDatabaseOperation(func() error {
		sess, err := consumeMigrationSession(actorID, migrationID, s.now())
		if err != nil {
			return err
		}
		defer removeMigrationWorkDir(sess.WorkDir)
		raw, runErr := database.RunMigration(sess.Options, sess.DataToken)
		at := s.now().Unix()
		if runErr != nil {
			// The data layer's error classification is internal; treat any
			// execution error conservatively as possibly having changed the
			// target. Never return raw internal errors to the browser.
			logger.Warning("migration confirmation execution failed; target must be verified: ",
				sanitizeMigrationText(runErr.Error(),
					sess.Options.Source.DSN, sess.Options.Target.DSN, sess.Options.Source.Path, sess.Options.Target.Path, sess.Options.StateDir,
					config.GetDBFolderPath(), config.GetDBPath(), migrationWorkRoot(), migrationTargetRoot(), managedBackupDir()))
			failed := buildFailedMigrationResultView(sess, at, migrationExecutionUncertainText)
			result = failed
			if pErr := s.persistLastMigration(failed); pErr != nil {
				logger.Warning("unable to record failed migration result: ", SanitizeDatabaseError(pErr))
			}
			return errors.New(migrationExecutionUncertainText)
		}
		if raw == nil || !raw.Verified {
			failed := buildFailedMigrationResultView(sess, at, migrationExecutionUncertainText)
			result = failed
			if pErr := s.persistLastMigration(failed); pErr != nil {
				logger.Warning("unable to record failed migration result: ", SanitizeDatabaseError(pErr))
			}
			return errors.New(migrationExecutionUncertainText)
		}
		success := buildMigrationResultView(sess, raw, at)
		result = success
		if pErr := s.persistLastMigration(success); pErr != nil {
			logger.Warning("unable to record migration result: ", SanitizeDatabaseError(pErr))
		}
		return nil
	})
	if lockErr != nil {
		if errors.Is(lockErr, ErrDatabaseOperationInProgress) {
			return nil, lockErr
		}
		if result != nil {
			return result, lockErr
		}
		return nil, sanitizeMigrationError(lockErr, database.MigrationOptions{})
	}
	return result, nil
}

// CancelMigration removes a pending preflight session, deletes its temporary
// snapshot/upload artifacts and invalidates the one-time confirmation id.
func (s *DatabaseAdminService) CancelMigration(actorID uint, migrationID string) error {
	migrationID = strings.TrimSpace(migrationID)
	if actorID == 0 {
		return errors.New("not authorized")
	}
	if migrationID == "" {
		return errors.New("missing migration confirmation id")
	}
	now := s.now()
	cleanupExpiredMigrationSessions(now)
	migrationSessionsMu.Lock()
	sess := migrationSessions[migrationID]
	if sess == nil {
		migrationSessionsMu.Unlock()
		return errors.New("unknown or expired migration request")
	}
	if sess.ActorID != actorID {
		migrationSessionsMu.Unlock()
		return errors.New("not authorized for this migration request")
	}
	if now.After(sess.ExpiresAt) {
		delete(migrationSessions, migrationID)
		if sess.Timer != nil {
			sess.Timer.Stop()
		}
		migrationSessionsMu.Unlock()
		removeMigrationWorkDir(sess.WorkDir)
		return errors.New("migration confirmation expired; run preflight again")
	}
	if sess.Timer != nil {
		sess.Timer.Stop()
	}
	delete(migrationSessions, migrationID)
	migrationSessionsMu.Unlock()
	removeMigrationWorkDir(sess.WorkDir)
	return nil
}

// cleanupExpiredMigrationSessions is called on writes to release workdirs for
// sessions whose timer has not run yet or whose process restarted. The timer
// also removes them promptly; this keeps status checks bounded.
func cleanupExpiredMigrationSessions(now time.Time) {
	migrationSessionsMu.Lock()
	var expired []*migrationSession
	for id, sess := range migrationSessions {
		if now.After(sess.ExpiresAt) {
			delete(migrationSessions, id)
			if sess.Timer != nil {
				sess.Timer.Stop()
			}
			expired = append(expired, sess)
		}
	}
	migrationSessionsMu.Unlock()
	for _, sess := range expired {
		removeMigrationWorkDir(sess.WorkDir)
	}
	cleanupOrphanMigrationPreviewDirs(now)
}
