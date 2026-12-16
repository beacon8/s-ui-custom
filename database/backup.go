package database

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/util/common"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// PostgreSQL backups use the native tools instead of the SQLite .db export;
// the strings name the exact replacement command for panel and CLI operators.
// The DSN carries the password. The hints therefore point at the libpq
// environment variables (PGHOST/PGPORT/PGUSER/PGDATABASE/PGPASSWORD) and never
// show a --dbname argument holding the credential.
const (
	PostgresBackupHint = `PostgreSQL mode: back up with pg_dump -Fc -f s-ui.dump using PGHOST/PGPORT/PGUSER/PGDATABASE/PGPASSWORD from /etc/s-ui/database.env (restore: pg_restore --clean --if-exists -d sui s-ui.dump)`
	PostgresImportHint = `PostgreSQL mode cannot import a SQLite .db file: restore with pg_restore --clean --if-exists -d <database> s-ui.dump using the PostgreSQL connection environment`
)

func GetDb(exclude string) ([]byte, error) {
	dbType, err := config.GetDBType()
	if err != nil {
		return nil, err
	}
	if dbType == config.DBPostgres {
		return nil, common.NewError(PostgresBackupHint)
	}
	excluded := make(map[string]bool)
	for _, name := range strings.Split(exclude, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			excluded[name] = true
		}
	}

	// CreateTemp, not a hand-built timestamp: two downloads in the same period
	// used to render the same name and delete the file from under each other.
	dir, err := filepath.Abs(filepath.Dir(os.Args[0]))
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, config.GetName()+"-backup-*.db")
	if err != nil {
		return nil, err
	}
	dbPath := tmp.Name()
	// SQLite opens the path itself; this handle only reserves the name.
	tmp.Close()
	defer os.Remove(dbPath)

	backupDb, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		return nil, err
	}
	backupClosed := false
	closeBackup := func() {
		if backupClosed {
			return
		}
		backupClosed = true
		if sqlDB, e := backupDb.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}
	defer closeBackup()

	// Same list InitDB migrates, so no table can be live but unbacked-up.
	if err = backupDb.AutoMigrate(schemaModels()...); err != nil {
		return nil, err
	}

	for _, t := range schema() {
		if excluded[t.name] {
			continue
		}
		if err := t.copyRows(db, backupDb); err != nil {
			return nil, common.NewErrorf("backing up %s: %v", t.name, err)
		}
	}

	// Fold the WAL in, or the bytes read below miss whatever is still in it.
	if err = backupDb.Exec("PRAGMA wal_checkpoint(TRUNCATE);").Error; err != nil {
		return nil, err
	}
	closeBackup()

	return os.ReadFile(dbPath)
}

// ImportDBStage classifies how far database.ImportDB got before returning an
// error. API callers must not guess whether the live database was touched from
// error text: BeforeWrite is a proven pre-write rejection, RolledBack is a
// proven restoration of the old database, Committed means the target database
// was replaced and InitDB succeeded, and Unknown means live files were touched
// but safe restoration could not be proven.
type ImportDBStage int

const (
	ImportDBStageBeforeWrite ImportDBStage = iota
	ImportDBStageRolledBack
	ImportDBStageCommitted
	ImportDBStageUnknown
)

// ImportDBError preserves the original ImportDB error message while attaching
// the stage needed for restore/import outcome classification.
type ImportDBError struct {
	Stage    ImportDBStage
	Err      error
	rollback *sqliteImportRollback
}

// A rollback receipt is issued only after reopening the same SQLite file.
// A public stage value alone is not evidence that a replacement pool is safe.
type sqliteImportRollback struct {
	original, reopened *gorm.DB
}

func SQLiteImportRollbackPools(err error) (original, reopened *gorm.DB, ok bool) {
	var result *ImportDBError
	if !errors.As(err, &result) || result == nil || result.Stage != ImportDBStageRolledBack || result.rollback == nil {
		return nil, nil, false
	}
	return result.rollback.original, result.rollback.reopened, true
}

func sqliteImportFileIdentity(db *gorm.DB, path string) (os.FileInfo, error) {
	if db == nil || db.Dialector.Name() != "sqlite" {
		return nil, errors.New("SQLite import has no current SQLite database")
	}
	var main string
	if err := db.Raw(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&main).Error; err != nil || main == "" {
		return nil, errors.New("unable to identify the open SQLite database file")
	}
	configured, configErr := os.Stat(path)
	opened, openErr := os.Stat(main)
	if configErr != nil || openErr != nil || !os.SameFile(configured, opened) {
		return nil, errors.New("SQLite import file does not match the open database")
	}
	return opened, nil
}

func (e *ImportDBError) Error() string {
	if e == nil || e.Err == nil {
		return "database import failed"
	}
	return e.Err.Error()
}

func (e *ImportDBError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func importDBStageError(stage ImportDBStage, err error) error {
	if err == nil {
		return nil
	}
	var existing *ImportDBError
	if errors.As(err, &existing) {
		return err
	}
	return &ImportDBError{Stage: stage, Err: err}
}

// ImportDBErrorStage extracts the stage from an ImportDB error.
func ImportDBErrorStage(err error) (ImportDBStage, bool) {
	var target *ImportDBError
	if !errors.As(err, &target) {
		return 0, false
	}
	return target.Stage, true
}

func ImportDB(file multipart.File) error {
	// Refuse before anything on disk or in the live pool is touched.
	dbType, err := config.GetDBType()
	if err != nil {
		return importDBStageError(ImportDBStageBeforeWrite, err)
	}
	if dbType == config.DBPostgres {
		return importDBStageError(ImportDBStageBeforeWrite, common.NewError(PostgresImportHint))
	}

	// Check if the file is a SQLite database
	isValidDb, err := IsSQLiteDB(file)
	if err != nil {
		return importDBStageError(ImportDBStageBeforeWrite, common.NewErrorf("Error checking db file format: %v", err))
	}
	if !isValidDb {
		return importDBStageError(ImportDBStageBeforeWrite, common.NewError("Invalid db file format"))
	}

	// Reset the file reader to the beginning
	if _, err = file.Seek(0, 0); err != nil {
		return importDBStageError(ImportDBStageBeforeWrite, common.NewErrorf("Error resetting file reader: %v", err))
	}

	dbPath := config.GetDBPath()
	tempPath := fmt.Sprintf("%s.temp", dbPath)
	if err = os.RemoveAll(tempPath); err != nil {
		return importDBStageError(ImportDBStageBeforeWrite, common.NewErrorf("Error removing existing temporary db file: %v", err))
	}

	// Everything up to the rename works on the upload alone, and the live pool
	// stays open: closing it here means a failed import breaks every later
	// query with "sql: database is closed" until someone restarts the service.
	tempFile, err := os.Create(tempPath)
	if err != nil {
		return importDBStageError(ImportDBStageBeforeWrite, common.NewErrorf("Error creating temporary db file: %v", err))
	}
	_, err = io.Copy(tempFile, file)
	tempFile.Close()
	if err != nil {
		os.Remove(tempPath)
		return importDBStageError(ImportDBStageBeforeWrite, common.NewErrorf("Error saving db: %v", err))
	}
	defer os.Remove(tempPath)

	// The header check above passes for any SQLite file at all, including a
	// browser profile. Importing one of those replaces the live database and
	// then crashes the migration, into a systemd restart loop.
	if err = validateImport(tempPath); err != nil {
		return importDBStageError(ImportDBStageBeforeWrite, err)
	}
	original := GetDB()
	originalFile, err := sqliteImportFileIdentity(original, dbPath)
	if err != nil {
		return importDBStageError(ImportDBStageBeforeWrite, err)
	}
	rollbackResult := func(cause error, restored bool) error {
		if restored {
			reopened := GetDB()
			identity, err := sqliteImportFileIdentity(reopened, dbPath)
			if err == nil && reopened != original && os.SameFile(originalFile, identity) {
				return &ImportDBError{Stage: ImportDBStageRolledBack, Err: cause, rollback: &sqliteImportRollback{original: original, reopened: reopened}}
			}
		}
		return importDBStageError(ImportDBStageUnknown, cause)
	}

	// Renaming out from under a -wal/-shm pair leaves those sidecars beside the
	// imported file, and SQLite recovers the wrong database's pages into it.
	if sqlDB, e := db.DB(); e == nil {
		_ = db.Exec("PRAGMA wal_checkpoint(TRUNCATE);").Error
		_ = sqlDB.Close()
	}
	removeSidecars(dbPath)

	// Keep the pre-import database, timestamped, so a bad import is recoverable.
	fallbackPath := fmt.Sprintf("%s.backup-%s", dbPath, time.Now().Format("20060102-150405"))
	if err = os.Rename(dbPath, fallbackPath); err != nil {
		return rollbackResult(common.NewErrorf("Error backing up current db file: %v", err), reopen(dbPath) == nil)
	}

	if err = os.Rename(tempPath, dbPath); err != nil {
		if errRename := os.Rename(fallbackPath, dbPath); errRename != nil {
			return importDBStageError(ImportDBStageUnknown, common.NewErrorf("Error moving db file and restoring fallback: %v", errRename))
		}
		return rollbackResult(common.NewErrorf("Error moving db file: %v", err), reopen(dbPath) == nil)
	}

	if err = migration.MigrateDb(); err != nil {
		return rollbackResult(common.NewErrorf("Error migrating db: %v", err), restoreFallback(dbPath, fallbackPath))
	}
	if err = InitDB(dbPath); err != nil {
		return rollbackResult(common.NewErrorf("Error initialising imported db: %v", err), restoreFallback(dbPath, fallbackPath))
	}

	logger.Info("database imported; previous database kept at ", fallbackPath)

	// Restart app
	if err = SendSighup(); err != nil {
		return importDBStageError(ImportDBStageCommitted, common.NewErrorf("Error restarting app: %v", err))
	}

	return nil
}

// validateImport rejects a SQLite file that is not an s-ui database, before it
// can replace the live one.
func validateImport(path string) error {
	candidate, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		return common.NewErrorf("Error checking db: %v", err)
	}
	defer func() {
		if sqlDB, e := candidate.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()

	// settings carries the schema version and session secret; without clients
	// and inbounds it is not a panel backup whatever else it holds.
	for _, required := range []string{"settings", "clients", "inbounds"} {
		if !candidate.Migrator().HasTable(required) {
			return common.NewErrorf("Not an s-ui database: table %q is missing", required)
		}
	}

	// The file parses and carries the expected tables, but its pages may still
	// be corrupt: quick_check is the cheap integrity scan (a full
	// integrity_check re-validates every index entry, which an upload is not
	// worth while the panel waits on the answer).
	var integrityResult string
	if err := candidate.Raw("PRAGMA quick_check").Scan(&integrityResult).Error; err != nil {
		return common.NewErrorf("Error checking db integrity: %v", err)
	}
	if integrityResult != "ok" {
		return common.NewErrorf("Database integrity check failed: %s", integrityResult)
	}
	return checkSQLiteImportInboundIdentities(candidate)
}

// removeSidecars drops the -wal and -shm files belonging to path; they describe
// the database being replaced, not the one taking its place.
func removeSidecars(path string) {
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			logger.Warning("unable to remove ", path+suffix, ": ", err)
		}
	}
}

// reopen restores the connection pool after an import gave up. It reports
// whether the old database could be reopened so ImportDB can distinguish an
// explicit rollback from an unknown live state.
func reopen(path string) error {
	if err := InitDB(path); err != nil {
		logger.Error("unable to reopen the database after a failed import: ", err)
		return err
	}
	return nil
}

func restoreFallback(dbPath, fallbackPath string) bool {
	removeSidecars(dbPath)
	if err := os.Rename(fallbackPath, dbPath); err != nil {
		logger.Error("unable to restore the database after a failed import: ", err)
		return false
	}
	return reopen(dbPath) == nil
}

func IsSQLiteDB(file io.Reader) (bool, error) {
	signature := []byte("SQLite format 3\x00")
	buf := make([]byte, len(signature))
	// ReadFull: a single Read may return short and compare a partial buffer.
	if _, err := io.ReadFull(file, buf); err != nil {
		return false, err
	}
	return bytes.Equal(buf, signature), nil
}

func SendSighup() error {
	// Get the current process
	process, err := os.FindProcess(os.Getpid())
	if err != nil {
		return err
	}

	// Send SIGHUP to the current process
	go func() {
		time.Sleep(3 * time.Second)
		if runtime.GOOS == "windows" {
			err = process.Kill()
		} else {
			err = process.Signal(syscall.SIGHUP)
		}
		if err != nil {
			logger.Error("send signal SIGHUP failed:", err)
		}
	}()
	return nil
}
