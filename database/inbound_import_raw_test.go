package database

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestSQLiteImportChecksInboundOptionsBeforeClosingPool(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "sqlite")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(t, InitDB(config.GetDBPath()))
	live := GetDB()
	t.Cleanup(func() { closeGorm(live) })
	must(t, live.Create(&model.Inbound{Type: "mixed", Tag: "live-sentinel"}).Error)
	before, err := os.Stat(config.GetDBPath())
	must(t, err)

	for _, tc := range []struct {
		name    string
		kind    any
		options any
		problem string
	}{
		{"absent-keys", "mixed", `{"opaque":"payload-marker"}`, ""},
		{"same-keys", "mixed", `{"type":"mixed","tag":"fixture"}`, ""},
		{"sql-null", nil, nil, ""},
		{"json-null-options", "mixed", `null`, ""},
		{"empty-blob", "mixed", []byte{}, "invalid options object"},
		{"empty-text", "mixed", "", "invalid options object"},
		{"field-null", "mixed", `{"tag":null}`, `option "tag"`},
		{"field-number", "mixed", `{"type":42}`, `option "type"`},
		{"duplicate-conflict", "mixed", `{"tag":"payload-marker","tag":"fixture"}`, `option "tag"`},
		{"fixed-null", nil, `{"type":""}`, `option "type"`},
		{"sqlite-not-text", 42, nil, "type column must be text"},
		{"sqlite-options-not-text-or-blob", "mixed", 42, "options column must contain JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "input.db")
			upload, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
			must(t, err)
			must(t, upload.Exec(`CREATE TABLE settings (id integer primary key)`).Error)
			must(t, upload.Exec(`CREATE TABLE clients (id integer primary key)`).Error)
			must(t, upload.Exec(`CREATE TABLE inbounds (id integer primary key, type, tag, options)`).Error)
			must(t, upload.Exec(`INSERT INTO inbounds VALUES (1, ?, 'fixture', ?)`, tc.kind, tc.options).Error)
			closeGorm(upload)
			validation := validateImport(path)
			if tc.problem == "" {
				must(t, validation)
				return // Successful live import would schedule a panel restart.
			}
			if validation == nil || !strings.Contains(validation.Error(), tc.problem) || strings.Contains(validation.Error(), "payload-marker") {
				t.Fatalf("unsafe or missing upload diagnostic: %v", validation)
			}
			file, err := os.Open(path)
			must(t, err)
			defer file.Close()
			err = ImportDB(file)
			stage, ok := ImportDBErrorStage(err)
			if !ok || stage != ImportDBStageBeforeWrite || err.Error() != validation.Error() {
				t.Fatalf("import stage=%v err=%v", stage, err)
			}
			after, err := os.Stat(config.GetDBPath())
			must(t, err)
			if GetDB() != live || !os.SameFile(before, after) {
				t.Fatal("rejected import replaced the live pool or SQLite file")
			}
			var tag string
			must(t, live.Raw(`SELECT tag FROM inbounds`).Scan(&tag).Error)
			if tag != "live-sentinel" {
				t.Fatal("rejected import changed live data")
			}
			artifacts, err := filepath.Glob(config.GetDBPath() + ".backup-*")
			must(t, err)
			if len(artifacts) != 0 {
				t.Fatal("rejected import wrote a backup artifact")
			}
		})
	}
	t.Run("legacy-missing-column-and-inspection-error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "legacy.db")
		upload, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
		must(t, err)
		must(t, upload.Exec(`CREATE TABLE settings (id integer primary key)`).Error)
		must(t, upload.Exec(`CREATE TABLE clients (id integer primary key)`).Error)
		must(t, upload.Exec(`CREATE TABLE inbounds (id integer primary key, tag text)`).Error)
		must(t, validateImport(path))
		closeGorm(upload)
		if err := checkSQLiteImportInboundIdentities(upload); err == nil || !strings.Contains(err.Error(), "inspect inbound columns") {
			t.Fatalf("schema query failure was treated as missing columns: %v", err)
		}
	})
}

func TestInboundBackupRejectsDuplicateColumns(t *testing.T) {
	spec := backupTableSpec{name: "inbounds", columns: []backupColumn{{name: "type", kind: kindString}, {name: "tag", kind: kindString}, {name: "options", kind: kindJSON}}}
	for _, raw := range []string{
		`{"type":"marker","type":"mixed","tag":"fixture","options":{}}`,
		`{"type":"mixed","tag":"fixture","options":{"type":"marker"},"options":{}}`,
	} {
		if values, err := decodeBackupRow(spec, []byte(raw)); values != nil || err == nil || !strings.Contains(err.Error(), "duplicate column") || strings.Contains(err.Error(), "marker") {
			t.Fatalf("unsafe duplicate-column result: %v", err)
		}
	}
}
