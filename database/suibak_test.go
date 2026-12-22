package database_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func writeSuibakToFile(t *testing.T, exclude string) (string, database.BackupManifest) {
	t.Helper()
	path := filepath.Join(t.TempDir(), fmt.Sprintf("backup-%d.suibak", time.Now().UnixNano()))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := database.BuildBackup(f, exclude)
	if err != nil {
		f.Close()
		t.Fatalf("BuildBackup: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path, manifest
}

func seedSuibakData(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	settings := &service.SettingService{}
	if _, err := settings.GetAllSetting(); err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	if err := settings.SetPort(23456); err != nil {
		t.Fatalf("SetPort: %v", err)
	}
	if err := (&service.UserService{}).UpdateFirstUser("root", "s3cret"); err != nil {
		t.Fatalf("UpdateFirstUser: %v", err)
	}
	rows := []any{
		&model.Outbound{Type: "socks", Tag: "out-a", Options: json.RawMessage(`{"server":"203.0.113.1"}`)},
		&model.Inbound{Type: "trojan", Tag: "in-a", Enable: true, Addrs: json.RawMessage(`["0.0.0.0"]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":443}`)},
		&model.Endpoint{Type: "warp", Tag: "ep-a", Ext: json.RawMessage(`{"license_key":"lic-a"}`), Options: json.RawMessage(`{}`)},
		&model.Client{Name: "alice", Enable: true, Config: json.RawMessage(`{"trojan":{"password":"pw-alice"}}`), Inbounds: json.RawMessage(`[1]`), Links: json.RawMessage(`[]`), MaxConns: 5},
		&model.Client{Name: "bob", Enable: false, Config: json.RawMessage(`{"trojan":{"password":"pw-bob"}}`), Inbounds: json.RawMessage(`[1]`), Links: json.RawMessage(`[]`)},
		&model.SubscriptionGroup{SubID: "g-a", Name: "Group A", TokenEnc: "enc-g", CreatedAt: 10},
		&model.SubscriptionMember{GroupId: 1, ClientId: 1, SubID: "m-a", TokenEnc: "enc-m", CreatedAt: 10},
		&model.RelayPlan{Name: "relay-a", Entries: json.RawMessage(`[{"name":"line","server":"relay.example.com","server_port":20001}]`), CreatedAt: 1, UpdatedAt: 1},
		&model.Changes{DateTime: 5, Actor: "admin", Key: "clients", Action: "new", Obj: json.RawMessage(`"alice"`)},
		&model.Tokens{UserId: 1, Token: "tok-a", Desc: "test token", Expiry: 0},
		&model.Stats{Resource: "user", Tag: "alice", DateTime: 60, Direction: true, Traffic: 11},
		&model.Stats{Resource: "user", Tag: "alice", DateTime: 120, Direction: false, Traffic: 22},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seeding %T: %v", row, err)
		}
	}
}

func tableCount(t *testing.T, table string) int64 {
	t.Helper()
	var count int64
	if err := database.GetDB().Table(table).Count(&count).Error; err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func TestSuibakRoundTripBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		seedSuibakData(t)

		backupPath, manifest := writeSuibakToFile(t, "")
		if manifest.DBType != mustDBType(t) {
			t.Fatalf("manifest dbType = %q", manifest.DBType)
		}
		if manifest.SchemaVersion != config.GetVersion() {
			t.Fatalf("manifest schemaVersion = %q", manifest.SchemaVersion)
		}
		if manifest.PayloadSHA256 == "" || manifest.PayloadBytes == 0 {
			t.Fatal("manifest missing payload checksum/size")
		}
		if manifest.SchemaLayout != "s-ui-23" || len(manifest.Tables) != 25 || !backupManifestHasTable(manifest, "traffic_checkpoints") {
			t.Fatalf("current manifest = layout:%q tables:%d checkpoint:%v", manifest.SchemaLayout, len(manifest.Tables), backupManifestHasTable(manifest, "traffic_checkpoints"))
		}
		inspected, err := database.InspectBackup(backupPath)
		if err != nil {
			t.Fatalf("InspectBackup: %v", err)
		}
		if len(inspected.Tables) != len(manifest.Tables) {
			t.Fatalf("inspected tables = %d, want %d", len(inspected.Tables), len(manifest.Tables))
		}
		if inspected.SchemaLayout != "s-ui-23" || !backupManifestHasTable(*inspected, "traffic_checkpoints") {
			t.Fatalf("inspected manifest missing s-ui-23 checkpoint table: %+v", inspected)
		}

		db := database.GetDB()
		// Mutate live data so a successful restore is observable.
		if err := db.Where("name = ?", "alice").Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Client{Name: "mutated", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.UserService{}).UpdateFirstUser("intruder", "wrongpass"); err != nil {
			t.Fatal(err)
		}

		result, err := database.RestoreBackup(backupPath)
		if err != nil {
			t.Fatalf("RestoreBackup: %v", err)
		}
		if _, err := os.Stat(result.SafetyBackup); err != nil {
			t.Fatalf("safety backup missing: %v", err)
		}
		if _, err := database.InspectBackup(result.SafetyBackup); err != nil {
			t.Fatalf("safety backup invalid: %v", err)
		}

		if (&service.UserService{}).CheckUser("root", "s3cret", "127.0.0.1") == nil {
			t.Fatal("admin credentials were not restored")
		}
		if tableCount(t, "clients") != 2 {
			t.Fatalf("clients after restore = %d, want 2", tableCount(t, "clients"))
		}
		var alice model.Client
		if err := db.Where("name = ?", "alice").First(&alice).Error; err != nil {
			t.Fatalf("restored alice: %v", err)
		}
		if !strings.Contains(string(alice.Config), "pw-alice") || alice.MaxConns != 5 {
			t.Fatalf("restored alice = %+v config=%s", alice, alice.Config)
		}
		if tableCount(t, "outbounds") != 2 || tableCount(t, "inbounds") != 1 || tableCount(t, "endpoints") != 1 ||
			tableCount(t, "subscription_groups") != 1 || tableCount(t, "subscription_members") != 1 ||
			tableCount(t, "relay_plans") != 1 || tableCount(t, "changes") != 1 || tableCount(t, "tokens") != 1 ||
			tableCount(t, "stats") != 2 {
			t.Fatal("row counts did not round-trip")
		}
		port, err := (&service.SettingService{}).GetPort()
		if err != nil || port != 23456 {
			t.Fatalf("restored port = %d, %v", port, err)
		}

		// Sequences advance past restored ids.
		next := &model.Client{Name: "after-restore", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(next).Error; err != nil {
			t.Fatalf("insert after restore: %v", err)
		}
		if next.Id <= alice.Id {
			t.Fatalf("sequence not advanced: next id = %d, restored alice id = %d", next.Id, alice.Id)
		}

		// Empty restored tables restart their sequence at 1.
		svc := &model.Service{Type: "derp", Tag: "svc-after", Options: json.RawMessage(`{}`)}
		if err := db.Create(svc).Error; err != nil {
			t.Fatalf("insert into restored empty table: %v", err)
		}
		if svc.Id != 1 {
			t.Fatalf("empty table sequence restarted at %d, want 1", svc.Id)
		}

		// Excluding stats clears the current stats rows while restoring the rest.
		excludePath, excludeManifest := writeSuibakToFile(t, "stats")
		if len(excludeManifest.Excluded) != 1 || excludeManifest.Excluded[0] != "stats" {
			t.Fatalf("excluded = %v", excludeManifest.Excluded)
		}
		if err := db.Create(&model.Stats{Resource: "user", Tag: "after", DateTime: 180, Direction: true, Traffic: 33}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("name = ?", "after-restore").Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackup(excludePath); err != nil {
			t.Fatalf("RestoreBackup exclude stats: %v", err)
		}
		if got := tableCount(t, "stats"); got != 0 {
			t.Fatalf("stats after excluded restore = %d, want 0 (cleared, not mixed)", got)
		}
		// The exclude backup was taken while "after-restore" existed, so the
		// restore brings all three clients back.
		if got := tableCount(t, "clients"); got != 3 {
			t.Fatalf("clients after excluded restore = %d, want 3", got)
		}
	})
}

func mustDBType(t *testing.T) string {
	t.Helper()
	dbType, err := config.GetDBType()
	if err != nil {
		t.Fatal(err)
	}
	return dbType
}

var allBackupTables = []string{
	"settings", "tls", "inbounds", "outbounds", "services", "endpoints",
	"users", "tokens", "stats", "clients", "changes", "import_batches",
	"subscription_groups", "subscription_members", "relay_plans",
	"subscription_relay_bindings", "client_inbounds", "client_egress_bindings", "client_usage",
	"client_idempotencies", "traffic_checkpoints", "managed_nodes",
	"fleet_backup_plans", "fleet_backups", "fleet_backup_logs",
}

func backupManifestHasTable(m database.BackupManifest, name string) bool {
	for _, table := range m.Tables {
		if table.Name == name {
			return true
		}
	}
	return false
}

func writeCraftedBackup(t *testing.T, manifest map[string]any, ndjson string) string {
	t.Helper()
	return writeCraftedBackupOpt(t, manifest, ndjson, true)
}

func writeCraftedBackupRaw(t *testing.T, manifest map[string]any, ndjson string) string {
	t.Helper()
	return writeCraftedBackupOpt(t, manifest, ndjson, false)
}

func writeCraftedBackupOpt(t *testing.T, manifest map[string]any, ndjson string, fillExcluded bool) string {
	t.Helper()
	if fillExcluded {
		// Crafted current-layout fixtures list the requested test tables first
		// (in their original order) and all remaining schema tables as empty
		// included tables, with the independent current layout marker. Explicit
		// manifest["excluded"] entries are preserved for negative tests.
		tables, _ := manifest["tables"].([]map[string]any)
		included := map[string]bool{}
		for _, row := range tables {
			if name, ok := row["name"].(string); ok {
				included[name] = true
			}
		}
		for _, name := range allBackupTables {
			if !included[name] {
				tables = append(tables, map[string]any{"name": name, "rows": 0})
				included[name] = true
			}
		}
		manifest["tables"] = tables
		manifest["schemaLayout"] = "s-ui-23"
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write([]byte(ndjson)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	payload := compressed.Bytes()
	sum := sha256.Sum256(payload)
	manifest["format"] = "suibak"
	manifest["formatVersion"] = 1
	if _, ok := manifest["schemaVersion"]; !ok {
		manifest["schemaVersion"] = config.GetVersion()
	}
	if _, ok := manifest["dbType"]; !ok {
		manifest["dbType"] = mustDBType(t)
	}
	if _, ok := manifest["createdAt"]; !ok {
		manifest["createdAt"] = time.Now().UTC().Format(time.RFC3339)
	}
	manifest["payloadSha256"] = hex.EncodeToString(sum[:])
	manifest["payloadBytes"] = len(payload)
	line, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "crafted.suibak")
	var out bytes.Buffer
	out.WriteString("SUIBAK1\n")
	out.Write(line)
	out.WriteByte('\n')
	out.Write(payload)
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func rewriteManifest(t *testing.T, path string, mutate func(map[string]any)) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	first := bytes.IndexByte(data, '\n')
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	var manifest map[string]any
	if err := json.Unmarshal(rest[:second], &manifest); err != nil {
		t.Fatal(err)
	}
	mutate(manifest)
	line, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.Write(data[:first+1])
	out.Write(line)
	out.WriteByte('\n')
	out.Write(rest[second+1:])
	newPath := filepath.Join(t.TempDir(), "rewritten.suibak")
	if err := os.WriteFile(newPath, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return newPath
}

func TestSuibakRejectsBrokenOrForeignBackups(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		seedSuibakData(t)
		backupPath, _ := writeSuibakToFile(t, "")
		original, err := os.ReadFile(backupPath)
		if err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		clientsBefore := tableCount(t, "clients")
		aliceHash := func() string {
			var c model.Client
			if err := db.Where("name = ?", "alice").First(&c).Error; err != nil {
				t.Fatal(err)
			}
			return string(c.Config)
		}()

		t.Run("not a backup", func(t *testing.T) {
			bad := filepath.Join(t.TempDir(), "plain.db")
			if err := os.WriteFile(bad, []byte("SQLite format 3\x00"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := database.InspectBackup(bad); err == nil {
				t.Fatal("non-suibak file accepted")
			}
		})

		t.Run("truncated", func(t *testing.T) {
			bad := filepath.Join(t.TempDir(), "truncated.suibak")
			if err := os.WriteFile(bad, original[:len(original)/2], 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := database.InspectBackup(bad); err == nil {
				t.Fatal("truncated backup accepted")
			}
		})

		t.Run("corrupt payload", func(t *testing.T) {
			corrupt := append([]byte(nil), original...)
			corrupt[len(corrupt)-5] ^= 0xff
			bad := filepath.Join(t.TempDir(), "corrupt.suibak")
			if err := os.WriteFile(bad, corrupt, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := database.InspectBackup(bad); err == nil {
				t.Fatal("corrupt payload accepted")
			}
		})

		t.Run("newer version rejected", func(t *testing.T) {
			bad := rewriteManifest(t, backupPath, func(m map[string]any) {
				m["schemaVersion"] = "99.0.0"
			})
			if _, err := database.InspectBackup(bad); err != nil {
				t.Fatalf("inspect should pass before compatibility check: %v", err)
			}
			if _, err := database.RestoreBackup(bad); err == nil || !strings.Contains(err.Error(), "newer than current") {
				t.Fatalf("newer version restore: %v", err)
			}
		})

		t.Run("older version accepted by layout", func(t *testing.T) {
			old := rewriteManifest(t, backupPath, func(m map[string]any) {
				m["schemaVersion"] = "1.9.0"
			})
			if _, err := database.InspectBackup(old); err != nil {
				t.Fatalf("inspect old version: %v", err)
			}
			if _, err := database.RestoreBackup(old); err != nil {
				t.Fatalf("older version restore: %v", err)
			}
		})

		t.Run("cross backend manifest converts to configured target", func(t *testing.T) {
			other := config.DBPostgres
			if mustDBType(t) == config.DBPostgres {
				other = config.DBSQLite
			}
			bad := rewriteManifest(t, backupPath, func(m map[string]any) {
				m["dbType"] = other
			})
			if _, err := database.InspectBackup(bad); err != nil {
				t.Fatalf("inspect: %v", err)
			}
			if _, err := database.RestoreBackup(bad); err != nil {
				t.Fatalf("cross-backend restore: %v", err)
			}
			if (&service.UserService{}).CheckUser("root", "s3cret", "127.0.0.1") == nil {
				t.Fatal("cross-backend restore lost admin credentials")
			}
		})

		t.Run("unknown table", func(t *testing.T) {
			bad := writeCraftedBackup(t, map[string]any{
				"tables": []map[string]any{{"name": "sqlite_master; DROP TABLE users", "rows": 1}},
			}, `{"table":"sqlite_master; DROP TABLE users","rows":[{}]}`+"\n")
			if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "unknown table") {
				t.Fatalf("unknown table accepted: %v", err)
			}
		})

		t.Run("unknown column and wrong type", func(t *testing.T) {
			bad := writeCraftedBackup(t, map[string]any{
				"tables": []map[string]any{{"name": "users", "rows": 1}},
			}, `{"table":"users","rows":[{"id":1,"username":"x","password":"y","last_logins":"","evil":"1"}]}`+"\n")
			if _, err := database.InspectBackup(bad); err == nil {
				t.Fatal("row with unknown column accepted")
			}
			badType := writeCraftedBackup(t, map[string]any{
				"tables": []map[string]any{{"name": "users", "rows": 1}},
			}, `{"table":"users","rows":[{"id":"not-a-number","username":"x","password":"y","last_logins":""}]}`+"\n")
			if _, err := database.InspectBackup(badType); err == nil {
				t.Fatal("row with wrong type accepted")
			}
		})

		t.Run("table both excluded and included", func(t *testing.T) {
			bad := writeCraftedBackup(t, map[string]any{
				"tables":   []map[string]any{{"name": "settings", "rows": 0}},
				"excluded": []string{"settings"},
			}, "")
			if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "both included and excluded") {
				t.Fatalf("excluded+included table accepted: %v", err)
			}
		})

		t.Run("manifest missing tables", func(t *testing.T) {
			bad := writeCraftedBackupRaw(t, map[string]any{
				"tables": []map[string]any{{"name": "users", "rows": 0}},
			}, "")
			if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "missing tables") {
				t.Fatalf("manifest with missing tables accepted: %v", err)
			}
		})

		t.Run("failure rolls back live data", func(t *testing.T) {
			// Two rows with the same primary key pass the staging table (no
			// constraints) and fail while switching into users, which must roll
			// the whole restore back and keep the current data usable.
			bad := writeCraftedBackup(t, map[string]any{
				"tables": []map[string]any{{"name": "users", "rows": 2}},
			}, `{"table":"users","rows":[{"id":1,"username":"dup1","password":"x","last_logins":""},{"id":1,"username":"dup2","password":"y","last_logins":""}]}`+"\n")
			if _, err := database.RestoreBackup(bad); err == nil {
				t.Fatal("restore with duplicate primary keys succeeded")
			}
			if (&service.UserService{}).CheckUser("root", "s3cret", "127.0.0.1") == nil {
				t.Fatal("original admin lost after failed restore")
			}
			next := &model.Client{Name: "still-writable", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(next).Error; err != nil {
				t.Fatalf("database not usable after failed restore: %v", err)
			}
			if err := db.Delete(next).Error; err != nil {
				t.Fatal(err)
			}
		})

		if tableCount(t, "clients") != clientsBefore {
			t.Fatalf("clients changed by rejected restores: %d != %d", tableCount(t, "clients"), clientsBefore)
		}
		var alice model.Client
		if err := db.Where("name = ?", "alice").First(&alice).Error; err != nil {
			t.Fatal(err)
		}
		if string(alice.Config) != aliceHash {
			t.Fatalf("alice config changed by rejected restores")
		}
	})
}

func TestSuibakLateFailureRollsBackSequences(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := (&service.UserService{}).UpdateFirstUser("root", "s3cret"); err != nil {
			t.Fatal(err)
		}
		var settingsBefore int64
		var maxSettingID int64
		if err := db.Model(&model.Setting{}).Count(&settingsBefore).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Setting{}).Select("COALESCE(MAX(id),0)").Scan(&maxSettingID).Error; err != nil {
			t.Fatal(err)
		}

		// First table (settings) switches and resets its sequence, then the
		// second table (users) fails while switching on duplicate primary keys.
		// The error must come from the switch stage, the rollback must keep the
		// original settings and users rows, and the settings sequence must be
		// usable immediately for an insert without an explicit id.
		bad := writeCraftedBackup(t, map[string]any{
			"tables": []map[string]any{
				{"name": "settings", "rows": 1},
				{"name": "users", "rows": 2},
			},
		}, `{"table":"settings","rows":[{"id":1,"key":"crafted","value":"x"}]}
{"table":"users","rows":[{"id":1,"username":"dup1","password":"x","last_logins":""},{"id":1,"username":"dup2","password":"y","last_logins":""}]}
`)
		if _, err := database.RestoreBackup(bad); err == nil || !strings.Contains(err.Error(), "switching users") {
			t.Fatalf("late switch failure: %v", err)
		}

		var settingsAfter int64
		if err := db.Model(&model.Setting{}).Count(&settingsAfter).Error; err != nil {
			t.Fatal(err)
		}
		if settingsAfter != settingsBefore {
			t.Fatalf("settings rows after rollback = %d, want %d", settingsAfter, settingsBefore)
		}
		if (&service.UserService{}).CheckUser("root", "s3cret", "127.0.0.1") == nil {
			t.Fatal("original admin lost after late-failure rollback")
		}
		inserted := &model.Setting{Key: "after-failed-restore", Value: "ok"}
		if err := db.Create(inserted).Error; err != nil {
			t.Fatalf("insert after rolled-back restore failed (sequence not rolled back): %v", err)
		}
		if inserted.Id <= uint(maxSettingID) {
			t.Fatalf("inserted setting id = %d, want > %d", inserted.Id, maxSettingID)
		}
	})
}
