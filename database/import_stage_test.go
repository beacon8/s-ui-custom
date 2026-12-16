package database_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func sqliteFixtureBytes(t *testing.T, statements ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range statements {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("fixture SQL %q: %v", stmt, err)
		}
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestImportDBStageSignal(t *testing.T) {
	t.Run("postgres-prewrite", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", "postgres://user:pass@127.0.0.1:1/db?sslmode=disable")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		file, err := os.CreateTemp(t.TempDir(), "upload-*.db")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.Write([]byte("SQLite format 3\x00")); err != nil {
			t.Fatal(err)
		}
		_, _ = file.Seek(0, 0)
		err = database.ImportDB(file)
		stage, ok := database.ImportDBErrorStage(err)
		if !ok || stage != database.ImportDBStageBeforeWrite || !strings.Contains(err.Error(), "pg_restore") {
			t.Fatalf("postgres ImportDB err=%v stage=%v ok=%v", err, stage, ok)
		}
	})

	t.Run("sqlite-prewrite-invalid-and-non-sui", func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		invalid, err := os.CreateTemp(t.TempDir(), "invalid-*.db")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := invalid.WriteString("not sqlite"); err != nil {
			t.Fatal(err)
		}
		_, _ = invalid.Seek(0, 0)
		err = database.ImportDB(invalid)
		_ = invalid.Close()
		if stage, ok := database.ImportDBErrorStage(err); !ok || stage != database.ImportDBStageBeforeWrite {
			t.Fatalf("invalid header err=%v stage=%v ok=%v", err, stage, ok)
		}
		nonSui := sqliteFixtureBytes(t, `CREATE TABLE foo (id integer primary key)`)
		file, err := os.CreateTemp(t.TempDir(), "non-sui-*.db")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(nonSui); err != nil {
			t.Fatal(err)
		}
		_, _ = file.Seek(0, 0)
		err = database.ImportDB(file)
		_ = file.Close()
		if stage, ok := database.ImportDBErrorStage(err); !ok || stage != database.ImportDBStageBeforeWrite || !strings.Contains(err.Error(), "Not an s-ui database") {
			t.Fatalf("non-s-ui err=%v stage=%v ok=%v", err, stage, ok)
		}
	})

	t.Run("sqlite-explicit-rollback", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if db := database.GetDB(); db != nil {
				if sqlDB, err := db.DB(); err == nil {
					_ = sqlDB.Close()
				}
			}
		})
		marker := &model.Client{Name: "import-stage-marker", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := database.GetDB().Create(marker).Error; err != nil {
			t.Fatal(err)
		}
		// Valid SQLite with required tables but missing changes -> MigrateDb
		// fails after the live file is touched, then restores/reopens fallback.
		fixture := sqliteFixtureBytes(t,
			`CREATE TABLE settings (key text primary key, value text)`,
			`CREATE TABLE clients (id integer primary key)`,
			`CREATE TABLE inbounds (id integer primary key)`,
		)
		file, err := os.CreateTemp(t.TempDir(), "rollback-*.db")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(fixture); err != nil {
			t.Fatal(err)
		}
		_, _ = file.Seek(0, 0)
		err = database.ImportDB(file)
		_ = file.Close()
		stage, ok := database.ImportDBErrorStage(err)
		if !ok || stage != database.ImportDBStageRolledBack {
			t.Fatalf("rollback fixture err=%v stage=%v ok=%v", err, stage, ok)
		}
		var live model.Client
		if err := database.GetDB().Where("id = ?", marker.Id).First(&live).Error; err != nil || live.Name != "import-stage-marker" {
			t.Fatalf("live marker after rollback = %+v err=%v", live, err)
		}
	})

	t.Run("typed-stage-error", func(t *testing.T) {
		wrapped := &database.ImportDBError{Stage: database.ImportDBStageUnknown, Err: errors.New("wrapped")}
		if !errors.Is(wrapped, wrapped.Err) {
			t.Fatal("ImportDBError does not unwrap")
		}
		if bytes.Equal([]byte(wrapped.Error()), nil) {
			t.Fatal("empty error text")
		}
		stage, ok := database.ImportDBErrorStage(errors.Join(errors.New("outer"), wrapped))
		if !ok || stage != database.ImportDBStageUnknown {
			t.Fatalf("wrapped stage = %v ok=%v", stage, ok)
		}
	})
}
