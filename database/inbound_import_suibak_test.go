package database_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestBackupInboundOptionsPreviewRestoreAndIndependentTarget(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		if err := db.Exec(`DELETE FROM users`).Error; err != nil {
			t.Fatal(err)
		}
		for _, scenario := range []struct {
			name, options, field string
			legacy               bool
		}{
			{"missing", `{"placeholder":"private-marker"}`, "", false},
			{"exact", `{"type":"mixed","tag":"fixture","placeholder":"private-marker"}`, "", false},
			{"json-null", `null`, "", false},
			{"type-conflict", `{"type":"private-marker","tag":"fixture"}`, "type", false},
			{"tag-conflict", `{"type":"mixed","tag":"private-marker"}`, "tag", false},
			{"duplicate-conflict", `{"tag":"private-marker","tag":"fixture"}`, "tag", false},
			{"explicit-null", `{"type":null}`, "type", false},
			{"legacy-exact", `{"type":"mixed","tag":"fixture"}`, "", true},
			{"legacy-conflict", `{"tag":"private-marker"}`, "tag", true},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				setTag := func(tag string, options json.RawMessage) {
					t.Helper()
					must(db.Exec(`DELETE FROM inbounds`).Error)
					must(db.Create(&model.Inbound{Id: 1, Type: "mixed", Tag: tag, Options: options, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`)}).Error)
				}
				assertInbound := func(target *gorm.DB, tag, options string) {
					t.Helper()
					var rows []model.Inbound
					must(target.Order("id").Find(&rows).Error)
					if len(rows) != 1 || rows[0].Type != "mixed" || rows[0].Tag != tag || string(rows[0].Options) != options {
						t.Fatalf("unexpected inbound identity for %q", tag)
					}
				}
				setTag("fixture", json.RawMessage(scenario.options))
				path, manifest := writeSuibakToFile(t, "")
				if scenario.legacy {
					path = filterBackup(t, path, layout16Tables, nil, "")
				}
				setTag("old-sentinel", json.RawMessage(`{}`))
				var targetDialector gorm.Dialector
				targetPath := filepath.Join(t.TempDir(), "not-created.db")
				target := database.MigrationTarget{Type: "sqlite", Path: targetPath}
				targetDialector = sqlite.Open(targetPath)
				if mustDBType(t) == config.DBPostgres {
					dsn := newTestPostgres(t)
					target = database.MigrationTarget{Type: "postgres", DSN: dsn}
					targetDialector = postgres.Open(dsn)
				}
				opts := database.MigrationOptions{Source: database.MigrationSource{Type: "backup", Path: path}, Target: target, StateDir: filepath.Join(t.TempDir(), "state")}
				if scenario.field != "" {
					check := func(label string, err error) {
						t.Helper()
						if err == nil || !strings.Contains(err.Error(), `option "`+scenario.field+`"`) || strings.Contains(err.Error(), "private-marker") {
							t.Errorf("%s conflict error = %v", label, err)
						}
					}
					_, err := database.InspectBackup(path)
					check("preview", err)
					if scenario.legacy {
						_, err = database.RestoreBackup(path)
					} else {
						_, err = database.RestoreBackupConfirmed(path, &manifest)
					}
					check("restore", err)
					assertInbound(db, "old-sentinel", `{}`)
					if scenario.name == "tag-conflict" {
						setTag("fixture", json.RawMessage(`{}`))
						validPath, confirmed := writeSuibakToFile(t, "")
						setTag("old-sentinel", json.RawMessage(`{}`))
						validBytes, err := os.ReadFile(validPath)
						must(err)
						invalidBytes, err := os.ReadFile(path)
						must(err)
						validParts := bytes.SplitN(validBytes, []byte{'\n'}, 3)
						invalidParts := bytes.SplitN(invalidBytes, []byte{'\n'}, 3)
						if len(validParts) != 3 || len(invalidParts) != 3 {
							t.Fatal("bad test input container")
						}
						changed := bytes.Join([][]byte{validParts[0], validParts[1], invalidParts[2]}, []byte{'\n'})
						previous := database.RestoreBeforeOpenHook
						database.RestoreBeforeOpenHook = func(opened string) { must(os.WriteFile(opened, changed, 0o600)) }
						t.Cleanup(func() { database.RestoreBeforeOpenHook = previous })
						_, err = database.RestoreBackupConfirmed(validPath, &confirmed)
						database.RestoreBeforeOpenHook = previous
						check("transactional reread", err)
						assertInbound(db, "old-sentinel", `{}`)
					}
					_, err = database.PreflightMigration(opts)
					check("new-target preflight", err)
					if target.Type == "sqlite" {
						if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
							t.Fatalf("conflict created SQLite target: %v", err)
						}
					} else {
						pg, err := gorm.Open(targetDialector, &gorm.Config{Logger: gormlogger.Discard})
						must(err)
						pool, err := pg.DB()
						must(err)
						defer pool.Close()
						if pg.Migrator().HasTable("inbounds") {
							t.Fatal("conflict initialized PostgreSQL target")
						}
					}
					return
				}
				inspected, err := database.InspectBackup(path)
				must(err)
				_, err = database.RestoreBackupConfirmed(path, inspected)
				must(err)
				wantOptions := scenario.options
				if wantOptions == "null" {
					wantOptions = "" // The backup wire format encodes absent Options as null.
				}
				assertInbound(db, "fixture", wantOptions)
				runMigrationOK(t, opts)
				restored, err := gorm.Open(targetDialector, &gorm.Config{Logger: gormlogger.Discard})
				must(err)
				pool, err := restored.DB()
				must(err)
				defer pool.Close()
				assertInbound(restored, "fixture", wantOptions)
			})
		}
	})
}
