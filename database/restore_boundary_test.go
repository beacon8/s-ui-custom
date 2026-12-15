package database

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func newBoundaryPostgres(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL, got %q", base)
	}
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_test_" + hex.EncodeToString(raw[:])
	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Cleanup(func() {
		admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			return
		}
		sqlDB, err := admin.DB()
		if err == nil {
			defer sqlDB.Close()
		}
		_ = admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error
	})
	u.Path = "/" + name
	return u.String()
}

func TestRestoreBlocksConcurrentWritesFromSafetyBackup(t *testing.T) {
	backends := []struct {
		name  string
		setup func(t *testing.T)
	}{
		{"sqlite", func(t *testing.T) {
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
		}},
		{"postgres", func(t *testing.T) {
			dsn := newBoundaryPostgres(t)
			t.Setenv("SUI_DB_TYPE", config.DBPostgres)
			t.Setenv("SUI_DB_DSN", dsn)
			t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
		}},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			backend.setup(t)
			if err := InitDB(config.GetDBPath()); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if sqlDB, err := GetDB().DB(); err == nil {
					_ = sqlDB.Close()
				}
			}()
			seed := &model.Client{
				Name: "original", Enable: true,
				Config:   json.RawMessage(`{"trojan":{"password":"pw-original"}}`),
				Inbounds: json.RawMessage(`[]`),
				Links:    json.RawMessage(`[]`),
			}
			if err := GetDB().Create(seed).Error; err != nil {
				t.Fatal(err)
			}
			backupPath := filepath.Join(t.TempDir(), "backup.suibak")
			f, err := os.Create(backupPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := BuildBackup(f, ""); err != nil {
				f.Close()
				t.Fatalf("BuildBackup: %v", err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}

			previousHook := afterSafetyBackupHook
			var hookErr error
			var writerDone chan error
			afterSafetyBackupHook = func() {
				done := make(chan error, 1)
				writerDone = done
				go func() {
					done <- GetDB().Create(&model.Client{
						Name: "concurrent", Enable: true,
						Config:   json.RawMessage(`{}`),
						Inbounds: json.RawMessage(`[]`),
						Links:    json.RawMessage(`[]`),
					}).Error
				}()
				select {
				case err := <-done:
					hookErr = fmt.Errorf("concurrent write completed inside the restore boundary: %v", err)
				case <-time.After(250 * time.Millisecond):
				}
			}
			defer func() { afterSafetyBackupHook = previousHook }()

			result, err := RestoreBackup(backupPath)
			if err != nil {
				t.Fatalf("RestoreBackup: %v", err)
			}
			if hookErr != nil {
				t.Fatal(hookErr)
			}
			if writerDone == nil {
				t.Fatal("safety-backup hook was not called")
			}
			select {
			case err := <-writerDone:
				if err != nil {
					t.Fatalf("concurrent write failed after restore committed: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("concurrent write did not finish after restore committed")
			}

			// The safety backup contains only the committed pre-restore state;
			// the concurrent write waited for the commit and landed afterwards.
			safety, err := InspectBackup(result.SafetyBackup)
			if err != nil {
				t.Fatalf("InspectBackup(safety): %v", err)
			}
			safetyClients := int64(-1)
			for _, table := range safety.Tables {
				if table.Name == "clients" {
					safetyClients = table.Rows
				}
			}
			if safetyClients != 1 {
				t.Fatalf("safety backup clients rows = %d, want 1", safetyClients)
			}
			var live int64
			if err := GetDB().Model(&model.Client{}).Where("name = ?", "concurrent").Count(&live).Error; err != nil {
				t.Fatal(err)
			}
			if live != 1 {
				t.Fatalf("concurrent write missing after restore: count=%d", live)
			}
		})
	}
}
