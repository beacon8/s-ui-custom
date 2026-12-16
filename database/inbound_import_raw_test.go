package database

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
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
	liveBytes, err := os.ReadFile(config.GetDBPath())
	must(t, err)
	assertRejected := func(t *testing.T, path, problem string) {
		t.Helper()
		validation := validateImport(path)
		if validation == nil || !strings.Contains(validation.Error(), problem) || strings.Contains(validation.Error(), "payload-marker") {
			t.Fatalf("unsafe or missing upload diagnostic: %v", validation)
		}
		input, err := os.ReadFile(path)
		must(t, err)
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
		current, err := os.ReadFile(config.GetDBPath())
		must(t, err)
		original, err := os.ReadFile(path)
		must(t, err)
		if !bytes.Equal(current, liveBytes) || !bytes.Equal(original, input) {
			t.Fatal("rejected import rewrote the live or uploaded SQLite file")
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
	}

	for _, tc := range []struct {
		name    string
		kind    any
		options any
		problem string
	}{
		{"absent-keys", "mixed", []byte(`{"opaque":"payload-marker"}`), ""},
		{"same-keys", "mixed", []byte(`{"type":"mixed","tag":"fixture"}`), ""},
		{"sql-null", nil, nil, ""},
		{"json-null-options", "mixed", []byte(`null`), ""},
		{"empty-blob", "mixed", []byte{}, "invalid options object"},
		{"empty-text", "mixed", "", "offline conversion"},
		{"valid-text", "mixed", `{"tag":"fixture","opaque":"payload-marker"}`, "offline conversion"},
		{"text-json-null", "mixed", `null`, "offline conversion"},
		{"field-null", "mixed", []byte(`{"tag":null}`), `option "tag"`},
		{"field-number", "mixed", []byte(`{"type":42}`), `option "type"`},
		{"duplicate-conflict", "mixed", []byte(`{"tag":"payload-marker","tag":"fixture"}`), `option "tag"`},
		{"fixed-null", nil, []byte(`{"type":""}`), `option "type"`},
		{"sqlite-not-text", 42, nil, "type column must be text"},
		{"sqlite-options-not-text-or-blob", "mixed", 42, "options column must contain JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "input.db")
			upload, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
			must(t, err)
			must(t, upload.Exec(`CREATE TABLE settings ("key" text, value text)`).Error)
			must(t, upload.Exec(`INSERT INTO settings VALUES ('version', ?)`, config.GetVersion()).Error)
			must(t, upload.Exec(`CREATE TABLE clients (id integer primary key)`).Error)
			must(t, upload.Exec(`CREATE TABLE inbounds (id integer primary key, type, tag, options
				BLOB)`).Error)
			must(t, upload.Exec(`INSERT INTO inbounds VALUES (1, ?, 'fixture', ?)`, tc.kind, tc.options).Error)
			var loaded model.Inbound
			modelErr := upload.Select("type", "tag", "options").First(&loaded, 1).Error
			closeGorm(upload)
			if tc.problem == "" {
				must(t, modelErr)
				must(t, validateImport(path))
				return // Successful live import would schedule a panel restart.
			}
			if _, text := tc.options.(string); text && modelErr == nil {
				t.Fatal("TEXT could be read by model.Inbound; fixture no longer reproduces the scan failure")
			}
			assertRejected(t, path, tc.problem)
		})
	}
	for _, version := range []string{"1.5.2", config.GetVersion()} {
		for _, missing := range []string{"", "type", "tag", "options"} {
			t.Run(version+"/missing-"+missing, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "versioned.db")
				upload, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
				must(t, err)
				must(t, upload.Exec(`CREATE TABLE settings ("key" text, value text)`).Error)
				must(t, upload.Exec(`INSERT INTO settings VALUES ('version', ?)`, version).Error)
				must(t, upload.Exec(`CREATE TABLE clients (id integer primary key)`).Error)
				definition := "id integer primary key"
				for _, column := range []string{"type", "tag", "options"} {
					if column != missing {
						definition += ", " + column + "\n BLOB"
					}
				}
				must(t, upload.Exec(`CREATE TABLE inbounds (`+definition+`)`).Error)
				if missing == "" {
					must(t, upload.Exec(`INSERT INTO inbounds VALUES (1, 'mixed', 'fixture', ?)`, []byte(`{"type":"mixed","tag":"fixture"}`)).Error)
				}
				closeGorm(upload)
				if missing == "" {
					must(t, validateImport(path))
				} else {
					assertRejected(t, path, "versioned SQLite import is missing required inbound column "+missing)
				}
			})
		}
	}
	for _, scenario := range []struct {
		name, schema, rows string
	}{
		{"query-error", `CREATE TABLE settings ("key" text, extra text)`, ""},
		{"missing-key-column", `CREATE TABLE settings (extra text, value text)`, ""},
		{"null-version", `CREATE TABLE settings ("key" text, value)`, `INSERT INTO settings VALUES ('version', NULL)`},
		{"numeric-version", `CREATE TABLE settings ("key" text, value)`, `INSERT INTO settings VALUES ('version', 152)`},
		{"duplicate-version", `CREATE TABLE settings ("key" text, value)`, `INSERT INTO settings VALUES ('version', ''), ('version', 'payload-marker')`},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "metadata.db")
			upload, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
			must(t, err)
			must(t, upload.Exec(scenario.schema).Error)
			if scenario.rows != "" {
				must(t, upload.Exec(scenario.rows).Error)
			}
			must(t, upload.Exec(`CREATE TABLE clients (id integer primary key)`).Error)
			must(t, upload.Exec(`CREATE TABLE inbounds (id integer primary key, type, tag, options)`).Error)
			closeGorm(upload)
			assertRejected(t, path, "unable to read version metadata in SQLite import")
		})
	}
	t.Run("legacy-missing-column-and-inspection-error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "legacy.db")
		upload, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
		must(t, err)
		must(t, upload.Exec(`CREATE TABLE settings ("key" text, value text)`).Error)
		must(t, upload.Exec(`CREATE TABLE clients (id integer primary key)`).Error)
		must(t, upload.Exec(`CREATE TABLE inbounds (id integer primary key, tag text)`).Error)
		must(t, validateImport(path))
		must(t, upload.Exec(`INSERT INTO settings VALUES ('version', '')`).Error)
		must(t, validateImport(path))
		closeGorm(upload)
		if err := checkSQLiteImportInboundIdentities(upload); err == nil || !strings.Contains(err.Error(), "inspect inbound columns") {
			t.Fatalf("schema query failure was treated as missing columns: %v", err)
		}
	})
}

func TestSQLiteImportVersionedControlSurvivesOfflineUpgrade(t *testing.T) {
	t.Setenv("SUI_BIN_FOLDER", t.TempDir())
	for _, version := range []string{"1.5.2", config.GetVersion()} {
		t.Run(version, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "source.db")
			db, err := createEmptyCurrentSQLite(path)
			if err != nil {
				t.Fatal(err)
			}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			const options = `{"type":"mixed","tag":"fixture"}`
			must(db.Create(&model.Setting{Key: "version", Value: version}).Error)
			must(db.Create(&model.Inbound{Type: "mixed", Tag: "fixture", Options: []byte(options)}).Error)
			closeGorm(db)
			input, err := os.ReadFile(path)
			must(err)
			must(validateImport(path))
			staged := filepath.Join(dir, "copy.db")
			must(os.WriteFile(staged, input, 0o600))
			must(migration.UpgradeSQLitePath(staged))
			must(validateImport(staged))
			upgraded, err := gorm.Open(sqlite.Open(staged), &gorm.Config{Logger: gormlogger.Discard})
			must(err)
			defer closeGorm(upgraded)
			var row model.Inbound
			must(upgraded.First(&row).Error)
			original, err := os.ReadFile(path)
			must(err)
			if row.Type != "mixed" || row.Tag != "fixture" || string(row.Options) != options || !bytes.Equal(original, input) {
				t.Fatal("offline upgrade did not preserve the inbound identity and source bytes")
			}
		})
	}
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
