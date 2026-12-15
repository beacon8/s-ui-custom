package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"strings"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var db *gorm.DB

func initUser() error {
	var count int64
	err := db.Model(&model.User{}).Count(&count).Error
	if err != nil {
		return err
	}
	if count == 0 {
		user := &model.User{
			Username: "admin",
			Password: "admin",
		}
		return db.Create(user).Error
	}
	return nil
}

func OpenDB(dbPath string) error {
	dbType, err := config.GetDBType()
	if err != nil {
		return err
	}

	var gormLogger logger.Interface

	if config.IsDebug() {
		gormLogger = logger.Default
	} else {
		gormLogger = logger.Discard
	}

	c := &gorm.Config{
		Logger: gormLogger,
	}

	switch dbType {
	case config.DBSQLite:
		err = openSQLite(dbPath, c)
	case config.DBPostgres:
		err = openPostgres(c)
	}
	if err != nil {
		return err
	}

	if config.IsDebug() {
		db = db.Debug()
	}
	return nil
}

func openSQLite(dbPath string, c *gorm.Config) error {
	dir := path.Dir(dbPath)
	// 0700, not the old 01740: that 01000 bit is not Go's sticky bit
	// (os.ModeSticky is 1<<24) and was dropped, leaving 0740. MkdirAll is a
	// no-op on an existing directory, hence the explicit Chmod.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}

	sep := "?"
	if strings.Contains(dbPath, "?") {
		sep = "&"
	}
	// _cache_size=-200 caps each connection's page cache at ~200 KiB
	// (default is ~2 MiB), reducing memory amplification if a connection
	// escapes the pool.
	// _txlock=immediate makes transactions take the write lock up front.
	// Deferred transactions that read first and then write (e.g. the deplete
	// job) cannot wait on the lock upgrade and fail instantly with "database
	// is locked" whenever another writer (stats job) is active (#1209).
	dsn := dbPath + sep + "_busy_timeout=10000&_journal_mode=WAL&_cache_size=-200&_txlock=immediate"
	var err error
	db, err = gorm.Open(sqlite.Open(dsn), c)
	if err != nil {
		return err
	}

	if err = configurePool(db); err != nil {
		return err
	}

	// SQLite creates the file 0666 & ~umask. The owner-only directory already
	// shields it, but a copied or moved database carries its own mode. The
	// sidecars hold the same pages.
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(p, 0o600); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func openPostgres(c *gorm.Config) error {
	dsn, err := config.GetDBDSN()
	if err != nil {
		return err
	}
	if dsn == "" {
		return errors.New("SUI_DB_DSN is required when SUI_DB_TYPE=postgres")
	}
	// SQLite never enforced the foreign keys GORM declares, so rows with
	// tls_id = 0 (an inbound without TLS) exist there. PostgreSQL would reject
	// them, so the schema keeps the same no-FK behaviour as SQLite.
	pgCfg := *c
	pgCfg.DisableForeignKeyConstraintWhenMigrating = true
	db, err = gorm.Open(postgres.Open(dsn), &pgCfg)
	if err != nil {
		return fmt.Errorf("unable to open PostgreSQL: %w", err)
	}
	return configurePool(db)
}

func configurePool(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(2)
	sqlDB.SetConnMaxLifetime(time.Hour)
	sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	return nil
}

func InitDB(dbPath string) error {
	err := OpenDB(dbPath)
	if err != nil {
		return err
	}

	dbType, err := config.GetDBType()
	if err != nil {
		return err
	}
	if dbType == config.DBPostgres {
		return initPostgres()
	}

	// Default Outbounds
	if !db.Migrator().HasTable(&model.Outbound{}) {
		db.Migrator().CreateTable(&model.Outbound{})
		defaultOutbound := []model.Outbound{
			{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)},
		}
		db.Create(&defaultOutbound)
	}

	if err = dedupStats(); err != nil {
		return err
	}

	err = db.AutoMigrate(schemaModels()...)
	if err != nil {
		return err
	}
	if err = ensureDataSchema(db); err != nil {
		return err
	}
	if err = runDataMigration(db, dbType); err != nil {
		return err
	}
	err = initUser()
	if err != nil {
		return err
	}

	return nil
}

// initPostgres initialises a PostgreSQL database straight at the current
// schema. The legacy 1.x SQLite migrations never run here: there is no older
// PostgreSQL schema to upgrade from, and their SQL is SQLite-only.
func initPostgres() error {
	if err := db.AutoMigrate(schemaModels()...); err != nil {
		return err
	}
	if err := ensureDataSchema(db); err != nil {
		return err
	}
	if err := runDataMigration(db, config.DBPostgres); err != nil {
		return err
	}

	var outboundCount int64
	if err := db.Model(&model.Outbound{}).Count(&outboundCount).Error; err != nil {
		return err
	}
	if outboundCount == 0 {
		defaultOutbound := model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}
		if err := db.Create(&defaultOutbound).Error; err != nil {
			return err
		}
	}

	if err := initUser(); err != nil {
		return err
	}

	version := config.GetVersion()
	res := db.Exec("UPDATE settings SET value = ? WHERE key = ?", version, "version")
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	return db.Exec("INSERT INTO settings (key, value) VALUES (?, ?)", "version", version).Error
}

// IsFresh reports whether the configured database has no admin user yet. The
// SQLite path is checked without opening it, so a probe never creates the file.
func IsFresh() (bool, error) {
	dbType, err := config.GetDBType()
	if err != nil {
		return false, err
	}
	if dbType == config.DBSQLite {
		_, err := os.Stat(config.GetDBPath())
		if os.IsNotExist(err) {
			return true, nil
		}
		return false, err
	}
	if err := OpenDB(config.GetDBPath()); err != nil {
		return false, err
	}
	if sqlDB, err := db.DB(); err == nil {
		defer sqlDB.Close()
	}
	if !db.Migrator().HasTable(&model.User{}) {
		return true, nil
	}
	var count int64
	if err := db.Model(&model.User{}).Count(&count).Error; err != nil {
		return false, err
	}
	return count == 0, nil
}

// dedupStats merges traffic for duplicate groups of (resource, tag, date_time, direction)
func dedupStats() error {
	if !db.Migrator().HasTable(&model.Stats{}) {
		return nil
	}

	var dupGroups int64
	err := db.Raw("SELECT COUNT(*) FROM (SELECT 1 FROM stats GROUP BY resource, tag, date_time, direction HAVING COUNT(*) > 1)").Scan(&dupGroups).Error
	if err != nil {
		return err
	}
	if dupGroups == 0 {
		return nil
	}
	log.Printf("stats: collapsing %d duplicate group(s) before adding unique index", dupGroups)

	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`CREATE TEMP TABLE stats_dedup AS
			SELECT MIN(id) AS id, resource, tag, date_time, direction, SUM(traffic) AS traffic
			FROM stats GROUP BY resource, tag, date_time, direction`).Error; err != nil {
			return err
		}
		if err := tx.Exec("DELETE FROM stats").Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO stats (id, resource, tag, date_time, direction, traffic)
			SELECT id, resource, tag, date_time, direction, traffic FROM stats_dedup`).Error; err != nil {
			return err
		}
		return tx.Exec("DROP TABLE stats_dedup").Error
	})
}

func GetDB() *gorm.DB {
	return db
}

func IsNotFound(err error) bool {
	return err == gorm.ErrRecordNotFound
}
