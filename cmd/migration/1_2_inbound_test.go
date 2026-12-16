package migration

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func legacyInboundFixture(t *testing.T, rawConfig string) (string, *gorm.DB) {
	t.Helper()
	executable, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	oldArg := os.Args[0]
	os.Args[0] = executable
	t.Cleanup(func() { os.Args[0] = oldArg })
	cfg, err := os.MkdirTemp(filepath.Dir(executable), "legacy-inbound-config-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(cfg); err != nil {
			t.Error(err)
		}
	})
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Chdir(root)
	t.Setenv("SUI_BIN_FOLDER", filepath.Base(cfg))
	t.Setenv("SUI_DB_FOLDER", filepath.Join(root, "inactive"))
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(root, "absent.env"))
	t.Setenv("SUI_DB_TYPE", "sqlite")
	t.Setenv("SUI_DB_DSN", "")
	if rawConfig != "" {
		if err := os.WriteFile(filepath.Join(cfg, "config.json"), []byte(rawConfig), 0600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "synthetic.db")
	db := openLegacyInboundFixture(t, path)
	if err := db.AutoMigrate(&model.Setting{}, &model.Inbound{}, &model.Outbound{}, &model.Endpoint{}, &model.Tls{}, &model.Changes{}, &model.Client{}, &model.User{}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO settings (key,value) VALUES ('version',''), ('webSecret','fixture-placeholder'), ('config','{}')`,
		`INSERT INTO inbounds (id,type,tag,addrs,out_json,options) VALUES (41,'mixed','old-placeholder',x'5b5d',x'7b7d',x'7b7d')`,
		`ALTER TABLE tls ADD COLUMN inbounds BLOB`,
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	return path, db
}

func openLegacyInboundFixture(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

const legacyInboundConfig = `{"inbounds":[{"type":"mixed","tag":"first","listen":"127.0.0.1"},{"type":"mixed","tag":"second","tls":{"enabled":true}}],"outbounds":[],"experimental":{}}`
const legacyInboundAddr = `[{"server":"fixture.invalid","tls":true,"insecure":false,"server_name":"sni.fixture.invalid","extension":900719925474099312345}]`
const legacyInboundOut = `{"extension":{"number":900719925474099312345}}`

func TestUpgradeLegacyInboundExtensions(t *testing.T) {
	path, db := legacyInboundFixture(t, `{"inbounds":[{"type":"mixed","tag":"first"},{"type":"mixed","tag":"second","tls":{"enabled":true}},{"type":"mixed","tag":"absent"}],"outbounds":[],"experimental":{}}`)
	if err := db.Exec(`CREATE TABLE inbound_data (id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB)`).Error; err != nil {
		t.Fatal(err)
	}
	const blobAddrs = `[ {"server":"blob.fixture.invalid"} ]`
	const blobOut = `{ "extension":"blob" }`
	if err := db.Exec(`INSERT INTO inbound_data VALUES (1,'first',?,?), (2,'second',?,?)`, []byte(blobAddrs), []byte(blobOut), legacyInboundAddr, legacyInboundOut).Error; err != nil {
		t.Fatal(err)
	}
	closeDB(t, db)
	if err := UpgradeSQLitePath(path); err != nil {
		t.Fatal(err)
	}
	db = openLegacyInboundFixture(t, path)
	defer closeDB(t, db)
	var rows []model.Inbound
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].Tag != "first" || rows[1].Tag != "second" || rows[2].Tag != "absent" {
		t.Fatalf("expected three reconstructed inbounds in configuration order, got %d", len(rows))
	}
	if string(rows[0].Addrs) != blobAddrs || string(rows[0].OutJson) != blobOut || string(rows[1].OutJson) != legacyInboundOut {
		t.Errorf("legacy BLOB/TEXT data changed: first address=%s output=%s second address=%s output=%s", rows[0].Addrs, rows[0].OutJson, rows[1].Addrs, rows[1].OutJson)
	}
	var addresses []map[string]json.RawMessage
	if err := json.Unmarshal(rows[1].Addrs, &addresses); err != nil || len(addresses) != 1 || rows[1].TlsId == 0 {
		t.Fatalf("expected one converted address and TLS record: %v", err)
	}
	var tls struct {
		Enabled    bool   `json:"enabled"`
		Insecure   *bool  `json:"insecure"`
		ServerName string `json:"server_name"`
	}
	if err := json.Unmarshal(addresses[0]["tls"], &tls); err != nil || !tls.Enabled || tls.Insecure == nil || *tls.Insecure || tls.ServerName != "sni.fixture.invalid" || addresses[0]["insecure"] != nil || addresses[0]["server_name"] != nil || string(addresses[0]["extension"]) != "900719925474099312345" || string(addresses[0]["server"]) != `"fixture.invalid"` {
		t.Fatalf("incorrect address TLS conversion: %s", rows[1].Addrs)
	}
	if string(rows[2].Addrs) != "[]" || string(rows[2].OutJson) != "{}" || db.Migrator().HasTable("inbound_data") {
		t.Fatal("missing association should have the legacy defaults and the old table should be removed")
	}
	if version, _, err := readSetting(db, "version"); err != nil || version != config.GetVersion() {
		t.Fatalf("version = %q, err=%v", version, err)
	}
}

func TestUpgradeLegacyInboundsWithoutConfig(t *testing.T) {
	for _, tc := range []struct {
		name, version            string
		legacyRows, wantRollback bool
	}{
		{"unversioned with legacy data", "", true, true},
		{"unversioned with empty legacy table", "", false, false},
		{"versioned with legacy data", "1.5.2", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := legacyInboundFixture(t, "")
			seedLegacyInboundTable(t, db, tc.legacyRows)
			if err := db.Exec(`UPDATE settings SET value = ? WHERE key = 'version'`, tc.version).Error; err != nil {
				t.Fatal(err)
			}
			closeDB(t, db)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			upgradeErr := UpgradeSQLitePath(path)
			db = openLegacyInboundFixture(t, path)
			version, _, err := readSetting(db, "version")
			if err != nil {
				t.Fatal(err)
			}
			oldTable := db.Migrator().HasTable("inbound_data")
			if tc.wantRollback {
				if upgradeErr == nil || !strings.Contains(upgradeErr.Error(), "config.json") || strings.Contains(upgradeErr.Error(), "fixture-only-address") {
					t.Errorf("missing configuration must return a safe configuration error, got %v", upgradeErr)
				}
				if version != "" || !oldTable {
					t.Errorf("missing configuration changed database version or table: version=%q oldTable=%v", version, oldTable)
				}
				closeDB(t, db)
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Errorf("missing configuration changed the SQLite file: %v", err)
				}
				return
			}
			defer closeDB(t, db)
			if upgradeErr != nil || version != config.GetVersion() || oldTable != tc.legacyRows {
				t.Fatalf("unexpected compatible upgrade: error=%v version=%q oldTable=%v", upgradeErr, version, oldTable)
			}
		})
	}
}

func TestUpgradeLegacyInboundOrphanWithCompanionConfig(t *testing.T) {
	path, db := legacyInboundFixture(t, `{"inbounds":[{"type":"mixed","tag":"new-fixture-tag"}],"outbounds":[],"experimental":{}}`)
	seedLegacyInboundTable(t, db, true)
	closeDB(t, db)

	if err := UpgradeSQLitePath(path); err != nil {
		t.Fatal(err)
	}
	db = openLegacyInboundFixture(t, path)
	defer closeDB(t, db)
	var got model.Inbound
	if err := db.First(&got).Error; err != nil || got.Tag != "new-fixture-tag" || string(got.Addrs) != "[]" || string(got.OutJson) != "{}" {
		t.Fatalf("unmatched legacy row affected the configured inbound: tag=%q error=%v", got.Tag, err)
	}
	if version, _, err := readSetting(db, "version"); err != nil || version != config.GetVersion() || db.Migrator().HasTable("inbound_data") {
		t.Fatalf("expected legacy orphan handling to remain compatible: version=%q error=%v", version, err)
	}
}

func seedLegacyInboundTable(t *testing.T, db *gorm.DB, withData bool) {
	t.Helper()
	if err := db.Exec(`CREATE TABLE inbound_data (id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB)`).Error; err != nil {
		t.Fatal(err)
	}
	if withData {
		if err := db.Exec(`INSERT INTO inbound_data VALUES (1,'old-fixture-tag',?,?)`, []byte(`[{"server":"fixture-only-address.invalid"}]`), []byte(`{"extension":"fixture-only-extension"}`)).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpgradeLegacyInboundErrorsRollBack(t *testing.T) {
	for _, tc := range []struct {
		name, schema, second, want string
		rebuildFailure             bool
	}{
		{"missing column", `id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB`, `INSERT INTO inbound_data VALUES (1,'second','[{"server":"fixture.invalid"}]')`, "query", false},
		{"unreadable field", `id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB`, `INSERT INTO inbound_data VALUES (1,'first','[]','{}'), (2,'second','[]',123)`, "scan", false},
		{"malformed address", `id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB`, `INSERT INTO inbound_data VALUES (1,'first','[]','{}'), (2,'second','["fixture-secret-address"]','{}')`, "addresses", false},
		{"malformed extension", `id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB`, `INSERT INTO inbound_data VALUES (1,'first','[]','{}'), (2,'second','[]','fixture-secret-output')`, "output", false},
		{"non UTF-8 extension", `id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB`, `INSERT INTO inbound_data VALUES (1,'first','[]','{}'), (2,'second','[]',x'7b226b223a22ff227d')`, "output", false},
		{"duplicate associations", `id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB`, `INSERT INTO inbound_data VALUES (1,'first','[]','{}'), (2,'second','[]','{}'), (3,'second','[]','{}')`, "multiple legacy inbound rows", false},
		{"table rebuild fails", `id INTEGER PRIMARY KEY, tag TEXT, addrs BLOB, out_json BLOB`, `INSERT INTO inbound_data VALUES (1,'first','[]','{}')`, "dropping legacy inbounds table", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := legacyInboundFixture(t, legacyInboundConfig)
			if err := db.Exec(`CREATE TABLE inbound_data (` + tc.schema + `)`).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec(tc.second).Error; err != nil {
				t.Fatal(err)
			}
			if tc.rebuildFailure {
				if err := db.Exec(`ALTER TABLE inbounds RENAME TO retained_inbounds`).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Exec(`CREATE VIEW inbounds AS SELECT * FROM retained_inbounds`).Error; err != nil {
					t.Fatal(err)
				}
			}
			closeDB(t, db)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			err = UpgradeSQLitePath(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "fixture-secret-") {
				t.Errorf("migration error = %v, want a safe %s error", err, tc.want)
			}
			db = openLegacyInboundFixture(t, path)
			if !db.Migrator().HasTable("inbound_data") {
				t.Error("old extension table was removed")
			}
			if version, _, err := readSetting(db, "version"); err != nil || version != "" {
				t.Errorf("version changed: %q, error=%v", version, err)
			}
			if secret, _, err := readSetting(db, "webSecret"); err != nil || secret != "fixture-placeholder" {
				t.Errorf("preceding migration writes were not rolled back: %q, error=%v", secret, err)
			}
			var row model.Inbound
			if err := db.First(&row).Error; err != nil || row.Id != 41 || row.Tag != "old-placeholder" {
				t.Errorf("placeholder was not preserved: id=%d tag=%q, error=%v", row.Id, row.Tag, err)
			}
			closeDB(t, db)
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("failed migration changed the SQLite file: %v", err)
			}
		})
	}
}
