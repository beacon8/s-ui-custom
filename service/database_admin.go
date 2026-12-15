package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"gorm.io/gorm"
)

// Managed backups are written by this panel only, into its own directory under
// the configured data folder. Uploaded restores and pre-restore safety backups
// never land here, so scheduled rotation can only ever delete files this
// service created.
const (
	managedBackupDirName   = "backups"
	backupKindManual       = "manual"
	backupKindScheduled    = "scheduled"
	managedBackupListLimit = 50

	scheduledEnabledKey         = "scheduledBackupEnabled"
	scheduledTimeKey            = "scheduledBackupTime"
	scheduledTimezoneKey        = "scheduledBackupTimezone"
	scheduledRetentionKey       = "scheduledBackupRetention"
	scheduledIncludeHistoryKey  = "scheduledBackupIncludeHistory"
	scheduledNextRunKey         = "scheduledBackupNextRun"
	scheduledLastRunAtKey       = "scheduledBackupLastRunAt"
	scheduledLastStatusKey      = "scheduledBackupLastStatus"
	scheduledLastErrorKey       = "scheduledBackupLastError"
	scheduledLastSuccessAtKey   = "scheduledBackupLastSuccessAt"
	scheduledLastSuccessFileKey = "scheduledBackupLastSuccessFile"
	lastBackupAtKey             = "databaseAdminLastBackupAt"
	lastBackupStatusKey         = "databaseAdminLastBackupStatus"
	lastBackupErrorKey          = "databaseAdminLastBackupError"
	lastBackupWarningKey        = "databaseAdminLastBackupWarning"
	lastBackupFileKey           = "databaseAdminLastBackupFile"
	lastBackupSizeKey           = "databaseAdminLastBackupSize"
	lastBackupTriggerKey        = "databaseAdminLastBackupTrigger"
	lastBackupIncludeHistoryKey = "databaseAdminLastBackupIncludeHistory"
	lastMigrationKey            = lastMigrationSettingKey
	defaultScheduledBackupTime  = "03:00"
	defaultScheduledRetention   = 7
	minScheduledRetention       = 1
	maxScheduledRetention       = 100
)

var (
	// databaseOperationMu serializes backup creation with restore-confirm. The
	// APIs use TryLock so an overlapping request fails clearly instead of
	// queueing up behind a long backup or restore.
	databaseOperationMu sync.Mutex
	backupSettingsMu    sync.Mutex
)

// ErrDatabaseOperationInProgress is returned when another backup/restore owns
// the database maintenance lock. Scheduled runs treat it as a skip.
var ErrDatabaseOperationInProgress = errors.New("another database operation is in progress")

var managedBackupNameRe = regexp.MustCompile(`^(manual|scheduled)-(\d{1,19})-([0-9a-f]{16})\.suibak$`)

// backupTimeRe matches a strict HH:MM in 24-hour form.
var backupTimeRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

// Test seams. Production always uses the database package functions; tests
// swap these to exercise failure without corrupting a database.
var (
	buildBackupForAdmin   = database.BuildBackup
	inspectBackupForAdmin = database.InspectBackup
)

type DatabaseEngineInfo struct {
	Type                string `json:"type"`
	Connected           bool   `json:"connected"`
	ConnectionError     string `json:"connectionError,omitempty"`
	ServerVersion       string `json:"serverVersion"`
	SchemaVersion       string `json:"schemaVersion"`
	StoredSchemaVersion string `json:"storedSchemaVersion,omitempty"`
	DatabaseName        string `json:"databaseName"`
}

type DatabaseCapacity struct {
	DatabaseBytes      int64 `json:"databaseBytes"`
	DiskBytes          int64 `json:"diskBytes"`
	ManagedBackupBytes int64 `json:"managedBackupBytes"`
	ManagedBackupCount int   `json:"managedBackupCount"`
	Clients            int64 `json:"clients"`
	PanelUsers         int64 `json:"panelUsers"`
	StatsRows          int64 `json:"statsRows"`
}

type MetricsCaliber struct {
	DatabaseBytes  string `json:"databaseBytes"`
	DiskBytes      string `json:"diskBytes"`
	Counts         string `json:"counts"`
	ManagedBackups string `json:"managedBackups"`
}

type ManagedBackupInfo struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	CreatedAt int64  `json:"createdAt"`
	SizeBytes int64  `json:"sizeBytes"`
}

type BackupResult struct {
	At              int64  `json:"at"`
	Status          string `json:"status"`
	Error           string `json:"error,omitempty"`
	Warning         string `json:"warning,omitempty"`
	FileID          string `json:"fileId,omitempty"`
	SizeBytes       int64  `json:"sizeBytes,omitempty"`
	Trigger         string `json:"trigger,omitempty"`
	IncludesHistory bool   `json:"includesHistory"`
}

type ScheduledBackupConfig struct {
	Enabled           bool   `json:"enabled"`
	Time              string `json:"time"`
	Timezone          string `json:"timezone"`
	Retention         int    `json:"retention"`
	IncludeHistory    bool   `json:"includeHistory"`
	NextRunAt         int64  `json:"nextRunAt"`
	LastRunAt         int64  `json:"lastRunAt"`
	LastStatus        string `json:"lastStatus"`
	LastError         string `json:"lastError,omitempty"`
	LastSuccessAt     int64  `json:"lastSuccessAt"`
	LastSuccessFileID string `json:"lastSuccessFileId,omitempty"`
}

type DatabaseRestoreCapabilities struct {
	SameBackendRestore     bool                        `json:"sameBackendRestore"`
	RequiresPreview        bool                        `json:"requiresPreview"`
	CrossDatabaseMigration bool                        `json:"crossDatabaseMigration"`
	CrossDatabaseNote      string                      `json:"crossDatabaseNote"`
	MigrationTargets       []MigrationTargetCapability `json:"migrationTargets,omitempty"`
}

type DatabaseAdminStatus struct {
	At            int64                       `json:"at"`
	Engine        DatabaseEngineInfo          `json:"engine"`
	Capacity      DatabaseCapacity            `json:"capacity"`
	Caliber       MetricsCaliber              `json:"caliber"`
	LastBackup    BackupResult                `json:"lastBackup"`
	Scheduled     ScheduledBackupConfig       `json:"scheduled"`
	Backups       []ManagedBackupInfo         `json:"backups"`
	Restore       DatabaseRestoreCapabilities `json:"restore"`
	LastMigration *MigrationResultView        `json:"lastMigration,omitempty"`
}

// ScheduledBackupUpdate is the validated input for saving the schedule.
type ScheduledBackupUpdate struct {
	Enabled        bool
	Time           string
	Timezone       string
	Retention      int
	IncludeHistory bool
}

// DatabaseAdminService implements the database status, managed backup and
// scheduled backup behaviour. Now is injectable so the scheduler can be tested
// against a controlled clock without sleeping.
type DatabaseAdminService struct {
	Now func() time.Time
}

func (s *DatabaseAdminService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// WithDatabaseOperation runs fn while holding the database maintenance lock,
// or fails immediately with ErrDatabaseOperationInProgress when another
// backup/restore/migration is running. It combines an in-process TryLock with
// the non-blocking flock shared by the panel and CLI processes of the same
// installation.
func WithDatabaseOperation(fn func() error) error {
	release, acquired, err := tryAcquireDatabaseOperation()
	if err != nil {
		return err
	}
	if !acquired {
		return ErrDatabaseOperationInProgress
	}
	defer release()
	return fn()
}

// tryAcquireDatabaseOperation takes the in-process and inter-process
// maintenance lock without blocking. It is shared by normal operations and
// best-effort background cleanup so orphan scanning never runs while another
// operation (for example RunMigration) owns the installation lock.
func tryAcquireDatabaseOperation() (func(), bool, error) {
	if !databaseOperationMu.TryLock() {
		return nil, false, nil
	}
	releaseFile, err := acquireDatabaseOperationFileLock()
	if err != nil {
		databaseOperationMu.Unlock()
		if errors.Is(err, ErrDatabaseOperationInProgress) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		releaseFile()
		databaseOperationMu.Unlock()
	}, true, nil
}

func managedBackupDir() string {
	return filepath.Join(config.GetDBFolderPath(), managedBackupDirName)
}

// managedBackupRootPath validates the panel-owned managed backup directory.
// The parent data folder may be an existing operator directory with its own
// permissions (for example 0750/0755) and is never chmodded. The backup root
// itself must be a real directory owned by this user with mode 0700; symlinks,
// files, foreign owners and unsafe modes are rejected without chmodding them.
// Read operations pass create=false and never create the root.
func managedBackupRootPath(create bool) (string, bool, error) {
	dir := managedBackupDir()
	parent := filepath.Dir(dir)
	parentInfo, err := os.Lstat(parent)
	if os.IsNotExist(err) {
		if !create {
			return "", false, nil
		}
		if mkErr := os.MkdirAll(parent, 0o700); mkErr != nil {
			logger.Warning("unable to prepare managed backup parent: ", mkErr)
			return "", false, errors.New("unable to prepare managed backup directory")
		}
		parentInfo, err = os.Lstat(parent)
	}
	if err != nil {
		logger.Warning("unable to inspect managed backup parent: ", err)
		return "", false, errors.New("unable to inspect managed backup directory")
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return "", false, errors.New("managed backup parent is not a real directory")
	}
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) {
		if !create {
			return "", false, nil
		}
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !os.IsExist(mkErr) {
			logger.Warning("unable to create managed backup directory: ", mkErr)
			return "", false, errors.New("unable to create managed backup directory")
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		logger.Warning("unable to inspect managed backup directory: ", err)
		return "", false, errors.New("unable to inspect managed backup directory")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", false, errors.New("managed backup directory is not a real directory")
	}
	if !fileOwnedByCurrentUser(info) {
		return "", false, errors.New("managed backup directory is not owned by current user")
	}
	if info.Mode().Perm() != 0o700 {
		return "", false, errors.New("managed backup directory has unsafe permissions")
	}
	return dir, true, nil
}

func ensureManagedBackupDir() (string, error) {
	dir, exists, err := managedBackupRootPath(true)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", errors.New("unable to prepare managed backup directory")
	}
	return dir, nil
}

func randomHex(bytes int) (string, error) {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// SanitizeDatabaseError removes connection strings and password material from
// an error before it can reach the panel, logs or a scheduled result row.
func SanitizeDatabaseError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if dsn, e := config.GetDBDSN(); e == nil && dsn != "" {
		msg = strings.ReplaceAll(msg, dsn, "[redacted]")
	}
	msg = regexp.MustCompile(`(?i)postgres(?:ql)?://[^\s"']+`).ReplaceAllString(msg, "postgres://[redacted]")
	msg = regexp.MustCompile(`(?i)\b(password|pass|pwd)=([^\s&"']+)`).ReplaceAllString(msg, "$1=[redacted]")
	msg = regexp.MustCompile(`\s+`).ReplaceAllString(msg, " ")
	msg = strings.TrimSpace(msg)
	if len(msg) > 400 {
		msg = msg[:400]
	}
	if msg == "" {
		msg = "database operation failed"
	}
	return msg
}

func defaultScheduleTimezone() string {
	if tz, err := (&SettingService{}).getString("timeLocation"); err == nil && tz != "" {
		if _, lerr := time.LoadLocation(tz); lerr == nil {
			return tz
		}
	}
	return "UTC"
}

func backupSettingDefault(key string) string {
	switch key {
	case scheduledEnabledKey:
		return "false"
	case scheduledTimeKey:
		return defaultScheduledBackupTime
	case scheduledTimezoneKey:
		return defaultScheduleTimezone()
	case scheduledRetentionKey:
		return strconv.Itoa(defaultScheduledRetention)
	case scheduledIncludeHistoryKey:
		return "false"
	case scheduledNextRunKey, scheduledLastRunAtKey, scheduledLastSuccessAtKey, lastBackupAtKey, lastBackupSizeKey:
		return "0"
	case scheduledLastStatusKey, lastBackupStatusKey:
		return "never"
	default:
		return ""
	}
}

func loadBackupSettings() (map[string]string, error) {
	keys := []string{
		scheduledEnabledKey, scheduledTimeKey, scheduledTimezoneKey, scheduledRetentionKey,
		scheduledIncludeHistoryKey, scheduledNextRunKey, scheduledLastRunAtKey,
		scheduledLastStatusKey, scheduledLastErrorKey, scheduledLastSuccessAtKey,
		scheduledLastSuccessFileKey, lastBackupAtKey, lastBackupStatusKey,
		lastBackupErrorKey, lastBackupWarningKey, lastBackupFileKey, lastBackupSizeKey,
		lastBackupTriggerKey, lastBackupIncludeHistoryKey, lastMigrationKey,
	}
	backupSettingsMu.Lock()
	defer backupSettingsMu.Unlock()
	db := database.GetDB()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var rows []model.Setting
	if err := db.Model(&model.Setting{}).Where("key IN ?", keys).Find(&rows).Error; err != nil {
		return nil, err
	}
	values := make(map[string]string, len(keys))
	for _, k := range keys {
		values[k] = backupSettingDefault(k)
	}
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return values, nil
}

func writeBackupSettings(values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	backupSettingsMu.Lock()
	defer backupSettingsMu.Unlock()
	db := database.GetDB()
	if db == nil {
		return errors.New("database is not open")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for key, value := range values {
			res := tx.Model(&model.Setting{}).Where("key = ?", key).Update("value", value)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				if err := tx.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func parseStoredSchedule(values map[string]string) (ScheduledBackupConfig, error) {
	cfg := ScheduledBackupConfig{
		Enabled:           values[scheduledEnabledKey] == "true",
		Time:              values[scheduledTimeKey],
		Timezone:          values[scheduledTimezoneKey],
		IncludeHistory:    values[scheduledIncludeHistoryKey] == "true",
		LastStatus:        values[scheduledLastStatusKey],
		LastError:         values[scheduledLastErrorKey],
		LastSuccessFileID: values[scheduledLastSuccessFileKey],
	}
	retention, err := strconv.Atoi(values[scheduledRetentionKey])
	if err != nil {
		retention = defaultScheduledRetention
	}
	cfg.Retention = retention
	cfg.NextRunAt, _ = strconv.ParseInt(values[scheduledNextRunKey], 10, 64)
	cfg.LastRunAt, _ = strconv.ParseInt(values[scheduledLastRunAtKey], 10, 64)
	cfg.LastSuccessAt, _ = strconv.ParseInt(values[scheduledLastSuccessAtKey], 10, 64)
	if cfg.Time == "" {
		cfg.Time = defaultScheduledBackupTime
	}
	if cfg.Timezone == "" {
		cfg.Timezone = defaultScheduleTimezone()
	}
	if cfg.Retention < minScheduledRetention || cfg.Retention > maxScheduledRetention {
		cfg.Retention = defaultScheduledRetention
	}
	if cfg.LastStatus == "" {
		cfg.LastStatus = "never"
	}
	return cfg, nil
}

func parseLastBackup(values map[string]string) BackupResult {
	size, _ := strconv.ParseInt(values[lastBackupSizeKey], 10, 64)
	at, _ := strconv.ParseInt(values[lastBackupAtKey], 10, 64)
	status := values[lastBackupStatusKey]
	if status == "" {
		status = "never"
	}
	return BackupResult{
		At:              at,
		Status:          status,
		Error:           values[lastBackupErrorKey],
		Warning:         values[lastBackupWarningKey],
		FileID:          values[lastBackupFileKey],
		SizeBytes:       size,
		Trigger:         values[lastBackupTriggerKey],
		IncludesHistory: values[lastBackupIncludeHistoryKey] == "true",
	}
}

// parseScheduleTime returns the hour/minute pair of a strict HH:MM value.
func parseScheduleTime(value string) (int, int, error) {
	m := backupTimeRe.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return 0, 0, errors.New("time must be HH:MM in 24-hour form")
	}
	hour, _ := strconv.Atoi(m[1])
	minute, _ := strconv.Atoi(m[2])
	return hour, minute, nil
}

// nextScheduledTime returns the next HH:MM strictly after now, in now's
// location. Missing a period while stopped runs once and then snaps forward to
// the next future occurrence rather than replaying each missed day.
func nextScheduledTime(now time.Time, hour, minute int) time.Time {
	loc := now.Location()
	candidate := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, loc)
	if !candidate.After(now) {
		candidate = candidate.AddDate(0, 0, 1)
	}
	return candidate
}

// SaveSchedule validates and persists the scheduled-backup configuration and
// arms the next run from the service clock.
func (s *DatabaseAdminService) SaveSchedule(update ScheduledBackupUpdate) (*ScheduledBackupConfig, error) {
	if _, _, err := parseScheduleTime(update.Time); err != nil {
		return nil, err
	}
	update.Time = strings.TrimSpace(update.Time)
	update.Timezone = strings.TrimSpace(update.Timezone)
	if update.Timezone == "" {
		return nil, errors.New("timezone is required")
	}
	if len(update.Timezone) > 64 {
		return nil, errors.New("timezone is too long")
	}
	loc, err := time.LoadLocation(update.Timezone)
	if err != nil {
		return nil, errors.New("unknown timezone: " + update.Timezone)
	}
	if update.Retention < minScheduledRetention || update.Retention > maxScheduledRetention {
		return nil, fmt.Errorf("retention must be between %d and %d", minScheduledRetention, maxScheduledRetention)
	}

	nextRun := int64(0)
	if update.Enabled {
		hour, minute, _ := parseScheduleTime(update.Time)
		nextRun = nextScheduledTime(s.now().In(loc), hour, minute).Unix()
	}
	values := map[string]string{
		scheduledEnabledKey:        strconv.FormatBool(update.Enabled),
		scheduledTimeKey:           update.Time,
		scheduledTimezoneKey:       update.Timezone,
		scheduledRetentionKey:      strconv.Itoa(update.Retention),
		scheduledIncludeHistoryKey: strconv.FormatBool(update.IncludeHistory),
		scheduledNextRunKey:        strconv.FormatInt(nextRun, 10),
	}
	if err := writeBackupSettings(values); err != nil {
		return nil, errors.New(SanitizeDatabaseError(err))
	}
	return s.loadScheduleConfig()
}

func (s *DatabaseAdminService) loadScheduleConfig() (*ScheduledBackupConfig, error) {
	values, err := loadBackupSettings()
	if err != nil {
		return nil, err
	}
	cfg, err := parseStoredSchedule(values)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}

// listManagedBackupFiles reads only own-named regular files in the managed
// backup directory, newest first by the timestamp embedded in the name.
type managedBackupFile struct {
	Info ManagedBackupInfo
	Nano int64
}

func listManagedBackupFiles() ([]managedBackupFile, error) {
	dir, exists, err := managedBackupRootPath(false)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.New("unable to list managed backups")
	}
	files := make([]managedBackupFile, 0, len(entries))
	for _, entry := range entries {
		m := managedBackupNameRe.FindStringSubmatch(entry.Name())
		if m == nil {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, entry.Name()))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, errors.New("unable to inspect managed backup file")
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
			!fileOwnedByCurrentUser(info) || info.Mode().Perm() != 0o600 {
			continue
		}
		nano, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil || nano <= 0 {
			continue
		}
		files = append(files, managedBackupFile{
			Info: ManagedBackupInfo{
				ID:        entry.Name(),
				Kind:      m[1],
				CreatedAt: nano / int64(time.Second),
				SizeBytes: info.Size(),
			},
			Nano: nano,
		})
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Nano == files[j].Nano {
			return files[i].Info.ID > files[j].Info.ID
		}
		return files[i].Nano > files[j].Nano
	})
	return files, nil
}

// createManagedBackup writes, closes and fully validates a .suibak before
// atomically publishing it under its final own name. Callers must hold the
// database operation lock.
func createManagedBackup(kind string, includeHistory bool, now time.Time) (*ManagedBackupInfo, error) {
	dir, err := ensureManagedBackupDir()
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-"+kind+"-*.suibak")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		tmp.Close()
		if !keep {
			os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return nil, err
	}
	exclude := ""
	if !includeHistory {
		exclude = "stats"
	}
	if _, err := buildBackupForAdmin(tmp, exclude); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if _, err := inspectBackupForAdmin(tmpPath); err != nil {
		return nil, fmt.Errorf("backup verification failed: %w", err)
	}
	suffix, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s-%d-%s.suibak", kind, now.UnixNano(), suffix)
	finalPath := filepath.Join(dir, name)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, err
	}
	keep = true
	if err := os.Chmod(finalPath, 0o600); err != nil {
		os.Remove(finalPath)
		return nil, err
	}
	st, err := os.Stat(finalPath)
	if err != nil {
		os.Remove(finalPath)
		return nil, err
	}
	return &ManagedBackupInfo{
		ID:        name,
		Kind:      kind,
		CreatedAt: now.Unix(),
		SizeBytes: st.Size(),
	}, nil
}

// rotateScheduledBackups deletes only excess scheduled-* files after a new
// scheduled backup has been verified. Manual and pre-restore backups are never
// candidates. Returns a warning when a deletion fails, without undoing the new
// backup.
func rotateScheduledBackups(retention int) string {
	dir, exists, err := managedBackupRootPath(false)
	if err != nil {
		return "listing managed backups for rotation failed: " + SanitizeDatabaseError(err)
	}
	if !exists {
		return ""
	}
	files, err := listManagedBackupFiles()
	if err != nil {
		return "listing managed backups for rotation failed: " + SanitizeDatabaseError(err)
	}
	var scheduled []managedBackupFile
	for _, f := range files {
		if f.Info.Kind == backupKindScheduled {
			scheduled = append(scheduled, f)
		}
	}
	if len(scheduled) <= retention {
		return ""
	}
	var failed []string
	for _, f := range scheduled[retention:] {
		// Revalidate the root and leaf immediately before deleting; never
		// follow a swapped root or symlink into an external file.
		currentDir, currentExists, rootErr := managedBackupRootPath(false)
		if rootErr != nil || !currentExists || currentDir != dir {
			return "unable to rotate old scheduled backups: managed backup directory changed"
		}
		path := filepath.Join(dir, f.Info.ID)
		info, statErr := os.Lstat(path)
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
			!fileOwnedByCurrentUser(info) || info.Mode().Perm() != 0o600 {
			failed = append(failed, f.Info.ID)
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			failed = append(failed, f.Info.ID)
		}
	}
	if len(failed) > 0 {
		return "unable to rotate old scheduled backups: " + strings.Join(failed, ", ")
	}
	return ""
}

func setLastBackup(values map[string]string, now time.Time, status, errMsg, warning, fileID string, size int64, trigger string, includeHistory bool) {
	values[lastBackupAtKey] = strconv.FormatInt(now.Unix(), 10)
	values[lastBackupStatusKey] = status
	values[lastBackupErrorKey] = errMsg
	values[lastBackupWarningKey] = warning
	values[lastBackupFileKey] = fileID
	values[lastBackupSizeKey] = strconv.FormatInt(size, 10)
	values[lastBackupTriggerKey] = trigger
	values[lastBackupIncludeHistoryKey] = strconv.FormatBool(includeHistory)
}

func recordLastBackup(values map[string]string, now time.Time, status, errMsg, warning, fileID string, size int64, trigger string, includeHistory bool) error {
	setLastBackup(values, now, status, errMsg, warning, fileID, size, trigger, includeHistory)
	return writeBackupSettings(values)
}

// BackupNow creates a managed manual backup, records its result and returns
// its controlled identifier. A busy database returns ErrDatabaseOperationInProgress
// without touching the last successful result.
func (s *DatabaseAdminService) BackupNow(includeHistory bool) (*ManagedBackupInfo, error) {
	var info *ManagedBackupInfo
	now := s.now()
	err := WithDatabaseOperation(func() error {
		var createErr error
		info, createErr = createManagedBackup(backupKindManual, includeHistory, now)
		values := map[string]string{}
		if createErr != nil {
			safe := SanitizeDatabaseError(createErr)
			if recErr := recordLastBackup(values, now, "failed", safe, "", "", 0, backupKindManual, includeHistory); recErr != nil {
				return fmt.Errorf("%s (and recording result failed: %s)", safe, SanitizeDatabaseError(recErr))
			}
			return errors.New(safe)
		}
		if recErr := recordLastBackup(values, now, "success", "", "", info.ID, info.SizeBytes, backupKindManual, includeHistory); recErr != nil {
			// The verified file is already on disk; report the bookkeeping
			// failure as a warning rather than pretending the backup failed.
			infoWarning := "recording last backup status failed: " + SanitizeDatabaseError(recErr)
			if wErr := writeBackupSettings(map[string]string{lastBackupWarningKey: infoWarning}); wErr != nil {
				return errors.New(infoWarning)
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrDatabaseOperationInProgress) {
			return nil, err
		}
		return nil, errors.New(SanitizeDatabaseError(err))
	}
	return info, nil
}

// RunScheduledBackup checks the persisted schedule against the service clock
// and runs at most one backup per due tick. It does not run when disabled, not
// yet due, or when another backup/restore holds the operation lock.
func (s *DatabaseAdminService) RunScheduledBackup() (bool, *ManagedBackupInfo, error) {
	values, err := loadBackupSettings()
	if err != nil {
		return false, nil, errors.New(SanitizeDatabaseError(err))
	}
	cfg, err := parseStoredSchedule(values)
	if err != nil {
		return false, nil, errors.New(SanitizeDatabaseError(err))
	}
	if !cfg.Enabled {
		return false, nil, nil
	}
	hour, minute, err := parseScheduleTime(cfg.Time)
	if err != nil {
		return false, nil, err
	}
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return false, nil, errors.New("unknown timezone in saved schedule")
	}
	now := s.now()
	if cfg.NextRunAt == 0 {
		next := nextScheduledTime(now.In(loc), hour, minute)
		if err := writeBackupSettings(map[string]string{scheduledNextRunKey: strconv.FormatInt(next.Unix(), 10)}); err != nil {
			return false, nil, errors.New(SanitizeDatabaseError(err))
		}
		return false, nil, nil
	}
	if now.Unix() < cfg.NextRunAt {
		return false, nil, nil
	}

	var info *ManagedBackupInfo
	attempted := false
	err = WithDatabaseOperation(func() error {
		attempted = true
		// Re-read the schedule inside the lock: an operator may have disabled
		// or changed it while this tick waited for the DB. The lock is
		// non-blocking, so a concurrent save is the only thing that can race;
		// reading again avoids acting on a disabled schedule.
		fresh, fErr := loadBackupSettings()
		if fErr != nil {
			return fErr
		}
		freshCfg, fErr := parseStoredSchedule(fresh)
		if fErr != nil {
			return fErr
		}
		if !freshCfg.Enabled {
			return nil
		}
		if freshCfg.NextRunAt != 0 && now.Unix() < freshCfg.NextRunAt {
			return nil
		}
		freshHour, freshMinute, fErr := parseScheduleTime(freshCfg.Time)
		if fErr != nil {
			return fErr
		}
		freshLoc, fErr := time.LoadLocation(freshCfg.Timezone)
		if fErr != nil {
			return errors.New("unknown timezone in saved schedule")
		}
		nextRun := nextScheduledTime(now.In(freshLoc), freshHour, freshMinute).Unix()

		var createErr error
		info, createErr = createManagedBackup(backupKindScheduled, freshCfg.IncludeHistory, now)
		updates := map[string]string{
			scheduledNextRunKey:   strconv.FormatInt(nextRun, 10),
			scheduledLastRunAtKey: strconv.FormatInt(now.Unix(), 10),
		}
		if createErr != nil {
			safe := SanitizeDatabaseError(createErr)
			updates[scheduledLastStatusKey] = "failed"
			updates[scheduledLastErrorKey] = safe
			setLastBackup(updates, now, "failed", safe, "", "", 0, backupKindScheduled, freshCfg.IncludeHistory)
			if wErr := writeBackupSettings(updates); wErr != nil {
				return errors.New(safe + "; recording failure failed: " + SanitizeDatabaseError(wErr))
			}
			return errors.New(safe)
		}
		warning := rotateScheduledBackups(freshCfg.Retention)
		updates[scheduledLastStatusKey] = "success"
		updates[scheduledLastErrorKey] = ""
		updates[scheduledLastSuccessAtKey] = strconv.FormatInt(now.Unix(), 10)
		updates[scheduledLastSuccessFileKey] = info.ID
		setLastBackup(updates, now, "success", "", warning, info.ID, info.SizeBytes, backupKindScheduled, freshCfg.IncludeHistory)
		if recErr := writeBackupSettings(updates); recErr != nil {
			// The verified backup exists; a bookkeeping write failure must not
			// pretend the backup failed or trigger another attempt.
			logger.Warning("scheduled backup recorded with warning: ", SanitizeDatabaseError(recErr))
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrDatabaseOperationInProgress) {
			return false, nil, err
		}
		return attempted, info, errors.New(SanitizeDatabaseError(err))
	}
	return attempted && info != nil, info, nil
}

// ManagedBackupPath validates a controlled backup identifier and returns its
// path only when it names a regular own-managed file inside the backup dir.
func (s *DatabaseAdminService) ManagedBackupPath(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || filepath.Base(id) != id || !managedBackupNameRe.MatchString(id) {
		return "", errors.New("invalid backup identifier")
	}
	dir, exists, err := managedBackupRootPath(false)
	if err != nil {
		return "", errors.New(SanitizeDatabaseError(err))
	}
	if !exists {
		return "", errors.New("backup not found")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", errors.New("invalid backup location")
	}
	path := filepath.Join(absDir, id)
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", errors.New("backup not found")
		}
		return "", errors.New("invalid backup file")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
		!fileOwnedByCurrentUser(info) || info.Mode().Perm() != 0o600 {
		return "", errors.New("invalid backup file")
	}
	return path, nil
}

// OpenManagedBackup opens a controlled backup for download. The caller must
// close the returned file.
func (s *DatabaseAdminService) OpenManagedBackup(id string) (*os.File, string, error) {
	path, err := s.ManagedBackupPath(id)
	if err != nil {
		return nil, "", err
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", errors.New("backup not found")
		}
		return nil, "", errors.New(SanitizeDatabaseError(err))
	}
	return f, path, nil
}

// GetStatus collects engine state, capacity, counts, schedule and managed
// backup metadata. Connection secrets and full server paths never leave here.
func (s *DatabaseAdminService) GetStatus() (*DatabaseAdminStatus, error) {
	cleanupExpiredMigrationSessions(s.now())
	dbType, err := config.GetDBType()
	if err != nil {
		return nil, errors.New(SanitizeDatabaseError(err))
	}
	status := &DatabaseAdminStatus{
		At: s.now().Unix(),
		Engine: DatabaseEngineInfo{
			Type:          dbType,
			SchemaVersion: config.GetVersion(),
		},
		Caliber: MetricsCaliber{
			DatabaseBytes:  "engine-reported logical database size at request time (SQLite page_count*page_size; PostgreSQL pg_database_size)",
			DiskBytes:      "SQLite database file plus -wal and -shm on disk; PostgreSQL server-reported database size",
			Counts:         "exact COUNT(*) of clients, panel users and stats rows at request time",
			ManagedBackups: "only manual-*/scheduled-* .suibak files in the panel-managed backups directory; excludes pre-restore safety backups",
		},
		Restore: DatabaseRestoreCapabilities{
			SameBackendRestore:     true,
			RequiresPreview:        true,
			CrossDatabaseMigration: true,
			CrossDatabaseNote:      "Controlled snapshot migration is available for SQLite and PostgreSQL. It migrates a frozen snapshot only, never catches up later writes and never switches the service backend automatically; stop writes and run preflight again for fresh data.",
			MigrationTargets:       migrationTargetCapabilities(),
		},
	}
	db := database.GetDB()
	if db == nil {
		status.Engine.Connected = false
		status.Engine.ConnectionError = "database is not open"
	} else {
		sqlDB, sqlErr := db.DB()
		if sqlErr != nil {
			status.Engine.ConnectionError = SanitizeDatabaseError(sqlErr)
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			pingErr := sqlDB.PingContext(ctx)
			cancel()
			if pingErr != nil {
				status.Engine.ConnectionError = SanitizeDatabaseError(pingErr)
			} else {
				status.Engine.Connected = true
			}
		}
	}
	if status.Engine.Connected {
		switch dbType {
		case config.DBSQLite:
			if err := s.collectSQLiteStatus(db, status); err != nil {
				return nil, errors.New(SanitizeDatabaseError(err))
			}
		case config.DBPostgres:
			if err := s.collectPostgresStatus(db, status); err != nil {
				return nil, errors.New(SanitizeDatabaseError(err))
			}
		}
		var storedVersion string
		if err := db.Model(&model.Setting{}).Where("key = ?", "version").Select("value").Scan(&storedVersion).Error; err == nil {
			status.Engine.StoredSchemaVersion = storedVersion
		}
		if err := db.Model(&model.Client{}).Count(&status.Capacity.Clients).Error; err != nil {
			return nil, errors.New(SanitizeDatabaseError(err))
		}
		if err := db.Model(&model.User{}).Count(&status.Capacity.PanelUsers).Error; err != nil {
			return nil, errors.New(SanitizeDatabaseError(err))
		}
		if err := db.Model(&model.Stats{}).Count(&status.Capacity.StatsRows).Error; err != nil {
			return nil, errors.New(SanitizeDatabaseError(err))
		}
	}

	files, err := listManagedBackupFiles()
	if err != nil {
		return nil, errors.New(SanitizeDatabaseError(err))
	}
	var totalBytes int64
	for _, f := range files {
		totalBytes += f.Info.SizeBytes
	}
	status.Capacity.ManagedBackupBytes = totalBytes
	status.Capacity.ManagedBackupCount = len(files)
	limit := len(files)
	if limit > managedBackupListLimit {
		limit = managedBackupListLimit
	}
	status.Backups = make([]ManagedBackupInfo, 0, limit)
	for _, f := range files[:limit] {
		status.Backups = append(status.Backups, f.Info)
	}

	values, err := loadBackupSettings()
	if err != nil {
		return nil, errors.New(SanitizeDatabaseError(err))
	}
	cfg, err := parseStoredSchedule(values)
	if err != nil {
		return nil, err
	}
	status.Scheduled = cfg
	status.LastBackup = parseLastBackup(values)
	status.LastMigration = parseLastMigration(values)
	return status, nil
}

func (s *DatabaseAdminService) collectSQLiteStatus(db *gorm.DB, status *DatabaseAdminStatus) error {
	var serverVersion string
	if err := db.Raw("SELECT sqlite_version()").Scan(&serverVersion).Error; err != nil {
		return err
	}
	status.Engine.ServerVersion = serverVersion
	var file string
	if err := db.Raw("SELECT COALESCE(file, '') FROM pragma_database_list WHERE name = 'main'").Scan(&file).Error; err != nil {
		return err
	}
	if file != "" {
		status.Engine.DatabaseName = filepath.Base(file)
	} else {
		status.Engine.DatabaseName = "memory"
	}
	var pageCount, pageSize int64
	if err := db.Raw("PRAGMA page_count").Row().Scan(&pageCount); err != nil {
		return err
	}
	if err := db.Raw("PRAGMA page_size").Row().Scan(&pageSize); err != nil {
		return err
	}
	status.Capacity.DatabaseBytes = pageCount * pageSize
	diskBytes := int64(0)
	if file != "" {
		for _, p := range []string{file, file + "-wal", file + "-shm"} {
			if st, err := os.Stat(p); err == nil {
				diskBytes += st.Size()
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	status.Capacity.DiskBytes = diskBytes
	return nil
}

func (s *DatabaseAdminService) collectPostgresStatus(db *gorm.DB, status *DatabaseAdminStatus) error {
	if err := db.Raw("SELECT current_database()").Scan(&status.Engine.DatabaseName).Error; err != nil {
		return err
	}
	if err := db.Raw("SELECT current_setting('server_version')").Scan(&status.Engine.ServerVersion).Error; err != nil {
		return err
	}
	var size int64
	if err := db.Raw("SELECT pg_database_size(current_database())").Scan(&size).Error; err != nil {
		return err
	}
	status.Capacity.DatabaseBytes = size
	status.Capacity.DiskBytes = size
	return nil
}
