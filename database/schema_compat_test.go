package database_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func clearDataMigrationMarkers(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Where("key LIKE ?", "migration_02%").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
}

// seedLegacySourceData creates a deterministic current-schema source DB whose
// rows can be filtered into a reproducible historical backup layout.
func seedLegacySourceData(t *testing.T, db *gorm.DB, positiveBinding bool) {
	t.Helper()
	if _, err := (&serviceSettingInit{}).init(db); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"clients", "inbounds", "outbounds", "tls", "stats", "import_batches", "client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "users"} {
		if err := db.Exec("DELETE FROM " + table).Error; err != nil {
			t.Fatalf("clear %s: %v", table, err)
		}
	}
	cfgJSON := `{"route":{"final":"direct","rules":[{"auth_user":["fixture"],"action":"route","outbound":"out-fixture"}]}}`
	if err := db.Create(&model.Setting{Key: "config", Value: cfgJSON}).Error; err != nil {
		t.Fatal(err)
	}
	clearDataMigrationMarkers(t, db)
	// Inbound 11 is disabled; Create's default true must be overridden.
	inbounds := []model.Inbound{
		{Id: 10, Type: "mixed", Tag: "fixture-10", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":31010}`)},
		{Id: 11, Type: "mixed", Tag: "fixture-11", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":31011}`)},
		{Id: 12, Type: "mixed", Tag: "fixture-12", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":31012}`)},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", 11).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	outbounds := []model.Outbound{
		{Id: 1, Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)},
		{Id: 28, Type: "socks", Tag: "out-fixture", Options: json.RawMessage(`{"server":"192.0.2.23","server_port":1080}`)},
	}
	if err := db.Create(&outbounds).Error; err != nil {
		t.Fatal(err)
	}
	client := &model.Client{
		Id: 42, Name: "fixture", Enable: true,
		Config:   json.RawMessage(`{"mixed":{"username":"fixture","password":"synthetic-only"}}`),
		Inbounds: json.RawMessage(`[12,10,11]`),
		Links:    json.RawMessage(`[{"type":"external","uri":"https://example.invalid/fixture"}]`),
		Up:       17, Down: 23, TotalUp: 100, TotalDown: 200, OnlineAt: 1700000001,
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "fixture", DateTime: 60, Direction: true, Traffic: 11}).Error; err != nil {
		t.Fatal(err)
	}
	if positiveBinding {
		batch := &model.ImportBatch{
			BatchId: "imp-legacy-positive", Actor: "admin", IdemKey: "legacy-positive",
			RequestHash: "h", Group: "G", Count: 1, Status: "applied", Request: "{}",
			Result:    `{"items":[{"clientId":42,"clientName":"fixture","outboundTag":"out-fixture"}]}`,
			CreatedAt: 100, AppliedAt: 101,
		}
		if err := db.Create(batch).Error; err != nil {
			t.Fatal(err)
		}
	} else {
		// Clear migration markers in case Batch creation path left any.
		clearDataMigrationMarkers(t, db)
	}
}

type serviceSettingInit struct{}

func (s *serviceSettingInit) init(db *gorm.DB) (int, error) {
	// Ensure a single admin/settings baseline exists without importing service
	// package internals: tests seed explicit rows below.
	if err := db.Create(&model.User{Username: "admin", Password: "admin"}).Error; err != nil {
		return 0, nil
	}
	return 1, nil
}

// filterBackup rewrites a .suibak payload to an exact historical table layout
// (optionally excluding tables) and sets/removes the layout marker.
func filterBackup(t *testing.T, srcPath string, keep []string, excluded []string, layout string) string {
	t.Helper()
	data, err := os.ReadFile(srcPath)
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
	keepSet := make(map[string]bool, len(keep))
	for _, name := range keep {
		keepSet[name] = true
	}
	excludedSet := make(map[string]bool, len(excluded))
	for _, name := range excluded {
		excludedSet[name] = true
	}
	gzIn, err := gzip.NewReader(bytes.NewReader(rest[second+1:]))
	if err != nil {
		t.Fatal(err)
	}
	var payload bytes.Buffer
	gzOut := gzip.NewWriter(&payload)
	dec := json.NewDecoder(gzIn)
	rowCounts := make(map[string]int64)
	for {
		var chunk struct {
			Table string            `json:"table"`
			Rows  []json.RawMessage `json:"rows"`
		}
		err := dec.Decode(&chunk)
		if err != nil {
			break
		}
		if !keepSet[chunk.Table] || excludedSet[chunk.Table] {
			continue
		}
		rowCounts[chunk.Table] += int64(len(chunk.Rows))
		encoded, err := json.Marshal(chunk)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gzOut.Write(append(encoded, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	_ = gzIn.Close()
	if err := gzOut.Close(); err != nil {
		t.Fatal(err)
	}
	var tables []map[string]any
	for _, table := range manifest["tables"].([]any) {
		row := table.(map[string]any)
		name := row["name"].(string)
		if !keepSet[name] || excludedSet[name] {
			continue
		}
		tables = append(tables, map[string]any{"name": name, "rows": rowCounts[name]})
	}
	manifest["tables"] = tables
	if len(excluded) > 0 {
		manifest["excluded"] = excluded
	} else {
		delete(manifest, "excluded")
	}
	if layout == "" {
		delete(manifest, "schemaLayout")
	} else {
		manifest["schemaLayout"] = layout
	}
	manifest["payloadSha256"] = sha256.Sum256(payload.Bytes())
	sum := sha256.Sum256(payload.Bytes())
	manifest["payloadSha256"] = hex.EncodeToString(sum[:])
	manifest["payloadBytes"] = payload.Len()
	line, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.WriteString("SUIBAK1\n")
	out.Write(line)
	out.WriteByte('\n')
	out.Write(payload.Bytes())
	path := filepath.Join(t.TempDir(), fmt.Sprintf("layout-%s.suibak", layout))
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

var layout16Tables = []string{
	"settings", "tls", "inbounds", "outbounds", "services", "endpoints",
	"users", "tokens", "stats", "clients", "changes", "import_batches",
	"subscription_groups", "subscription_members", "relay_plans",
	"subscription_relay_bindings",
}

func layoutTables(extra ...string) []string {
	out := append([]string(nil), layout16Tables...)
	return append(out, extra...)
}

func verifyFixtureClientState(t *testing.T, db *gorm.DB, expectBinding bool) {
	t.Helper()
	var client model.Client
	if err := db.Where("id = ?", 42).First(&client).Error; err != nil {
		t.Fatalf("fixture client 42 missing: %v", err)
	}
	if client.Name != "fixture" || !strings.Contains(string(client.Links), "https://example.invalid/fixture") {
		t.Fatalf("fixture client identity/links changed: %+v links=%s", client, client.Links)
	}
	var rels []model.ClientInbound
	if err := db.Where("client_id = ?", 42).Order("position ASC").Find(&rels).Error; err != nil {
		t.Fatal(err)
	}
	if len(rels) != 3 || rels[0].InboundId != 12 || rels[1].InboundId != 10 || rels[2].InboundId != 11 {
		t.Fatalf("reconstructed inbound order = %+v, want [12,10,11]", rels)
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", 42).First(&usage).Error; err != nil {
		t.Fatalf("reconstructed usage missing: %v", err)
	}
	if usage.TotalUp != 117 || usage.TotalDown != 223 || usage.BaseUp != 100 || usage.BaseDown != 200 || usage.OnlineAt != 1700000001 || usage.Cycle != 0 {
		t.Fatalf("reconstructed usage = %+v", usage)
	}
	var marker model.Inbound
	if err := db.First(&marker, 11).Error; err != nil || marker.Enable {
		t.Fatalf("disabled inbound 11 state changed: %+v %v", marker, err)
	}
	var bindings []model.ClientEgressBinding
	db.Find(&bindings)
	if expectBinding {
		if len(bindings) != 1 || bindings[0].ClientId != 42 || bindings[0].OutboundId != 28 {
			t.Fatalf("expected proven binding 42->28, got %+v", bindings)
		}
	} else if len(bindings) != 0 {
		t.Fatalf("manual route must not create exclusive binding: %+v", bindings)
	}
	var cfgRow model.Setting
	db.Where("key = ?", "config").First(&cfgRow)
	if expectBinding {
		if strings.Contains(cfgRow.Value, `"auth_user"`) && strings.Contains(cfgRow.Value, `"out-fixture"`) {
			t.Fatalf("normalized proven binding left auto rule in stored config: %s", cfgRow.Value)
		}
	} else {
		if !strings.Contains(cfgRow.Value, `"out-fixture"`) || !strings.Contains(cfgRow.Value, `"auth_user"`) {
			t.Fatalf("manual route was not preserved: %s", cfgRow.Value)
		}
	}
}

func TestSchemaCompatLegacyLayoutRestoreAndNormalization(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		currentBackup, manifest := writeSuibakToFile(t, "")
		if manifest.SchemaLayout == "" {
			t.Fatal("new current backup has no layout marker")
		}
		_ = currentBackup
		legacy16 := filterBackup(t, currentBackup, layout16Tables, nil, "")
		legacy16NoStats := filterBackup(t, currentBackup, layout16Tables, []string{"stats"}, "")
		legacy19 := filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_egress_bindings", "client_usage"), nil, "")
		// Build a 19-layout backup with populated relation/usage rows and
		// migration markers, like the planned 02d fixture.
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 12, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 10, Position: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 11, Position: 2}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: 42, TotalUp: 117, TotalDown: 223, BaseUp: 100, BaseDown: 200, OnlineAt: 1700000001, Cycle: 0}).Error; err != nil {
			t.Fatal(err)
		}
		_ = db.Create(&model.Setting{Key: "migration_02a_client_inbounds", Value: "clients=1;relations=3;duplicates=0"}).Error
		_ = db.Create(&model.Setting{Key: "migration_02c_client_usage", Value: "clients=1;usage=1"}).Error
		legacy19 = filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_egress_bindings", "client_usage"), nil, "")
		_ = legacy19

		t.Run("unlabeled-legacy-restore-clears-stale-idempotency", func(t *testing.T) {
			// Pre-populate target with stale rows including old idempotency.
			if err := db.Create(&model.ClientIdempotency{ActorId: 9, IdemKey: "stale-target-key", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.Client{Id: 99, Name: "stale-target", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: 99, InboundId: 10, Position: 0}).Error; err != nil {
				t.Fatal(err)
			}
			restoreResult, err := database.RestoreBackup(legacy16)
			if err != nil {
				t.Fatalf("restore legacy 16 backup: %v", err)
			}
			if restoreResult.Manifest.SchemaLayout != "s-ui-21" || restoreResult.Manifest.DBType != mustDBType(t) || !backupManifestHasTable(restoreResult.Manifest, "traffic_checkpoints") {
				t.Fatalf("normalized restore result manifest = %+v", restoreResult.Manifest)
			}
			verifyFixtureClientState(t, database.GetDB(), false)
			var staleIdem, staleClient int64
			database.GetDB().Model(&model.ClientIdempotency{}).Where("idem_key = ?", "stale-target-key").Count(&staleIdem)
			database.GetDB().Model(&model.Client{}).Where("id = ?", 99).Count(&staleClient)
			if staleIdem != 0 || staleClient != 0 {
				t.Fatalf("stale target rows survived: idem=%d client=%d", staleIdem, staleClient)
			}
			// Sequence advances past restored max id (42), not stale target id.
			next := &model.Client{Name: "after-legacy-restore", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := database.GetDB().Create(next).Error; err != nil {
				t.Fatal(err)
			}
			if next.Id <= 42 {
				t.Fatalf("client sequence after legacy restore = %d, want > 42", next.Id)
			}
		})

		t.Run("legacy-exclude-stats-preserves-target-stats", func(t *testing.T) {
			if err := database.GetDB().Where("resource = ?", "user").Delete(&model.Stats{}).Error; err != nil {
				t.Fatal(err)
			}
			if err := database.GetDB().Create(&model.Stats{Resource: "user", Tag: "keep-target-stat", DateTime: 999, Direction: true, Traffic: 777}).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreBackup(legacy16NoStats); err != nil {
				t.Fatalf("restore legacy no-stats: %v", err)
			}
			verifyFixtureClientState(t, database.GetDB(), false)
			var kept int64
			database.GetDB().Model(&model.Stats{}).Where("tag = ?", "keep-target-stat").Count(&kept)
			if kept != 1 {
				t.Fatalf("excluded stats target row lost: %d", kept)
			}
		})

		t.Run("legacy-19-clears-idempotency-and-keeps-relation-usage", func(t *testing.T) {
			if err := database.GetDB().Create(&model.ClientIdempotency{ActorId: 9, IdemKey: "stale-19", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
				t.Fatal(err)
			}
			// Restore from the 19-table backup that carried relation/usage
			// markers, then ensure idempotency is cleared, not kept.
			legacy19WithMarkers := filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_egress_bindings", "client_usage"), nil, "")
			if _, err := database.RestoreBackup(legacy19WithMarkers); err != nil {
				t.Fatalf("restore legacy 19: %v", err)
			}
			verifyFixtureClientState(t, database.GetDB(), false)
			var stale int64
			database.GetDB().Model(&model.ClientIdempotency{}).Where("idem_key = ?", "stale-19").Count(&stale)
			if stale != 0 {
				t.Fatalf("legacy 19 restore retained target idempotency row")
			}
		})
	})
}

func TestSchemaCompatProvenBindingNormalization(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, true)
		currentBackup, _ := writeSuibakToFile(t, "")
		legacyPositive := filterBackup(t, currentBackup, layout16Tables, nil, "")
		if err := db.Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "stale-positive", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
			t.Fatal(err)
		}
		result, err := database.RestoreBackup(legacyPositive)
		if err != nil {
			t.Fatalf("restore proven-binding legacy backup: %v", err)
		}
		if result.Manifest.SchemaLayout != "s-ui-21" || !backupManifestHasTable(result.Manifest, "traffic_checkpoints") {
			t.Fatalf("restored normalized manifest missing s-ui-21 checkpoint layout: %+v", result.Manifest)
		}
		verifyFixtureClientState(t, database.GetDB(), true)
		var stale int64
		database.GetDB().Model(&model.ClientIdempotency{}).Where("idem_key = ?", "stale-positive").Count(&stale)
		if stale != 0 {
			t.Fatal("legacy restore kept stale idempotency row")
		}
	})
}

func TestSchemaCompatLayoutRejectsAmbiguousOrNewMissingTables(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		currentBackup, manifest := writeSuibakToFile(t, "")
		_ = manifest

		t.Run("new-layout-missing-last-table-not-downgraded", func(t *testing.T) {
			// Keep explicit current layout marker but drop client_idempotencies
			// from manifest tables and excluded list; must fail missing tables,
			// never reinterpret as a 19-table legacy backup.
			bad := rewriteManifest(t, currentBackup, func(m map[string]any) {
				m["schemaLayout"] = "s-ui-20"
				tables := m["tables"].([]any)
				var kept []any
				for _, row := range tables {
					rowMap := row.(map[string]any)
					if rowMap["name"] == "client_idempotencies" {
						continue
					}
					kept = append(kept, row)
				}
				m["tables"] = kept
			})
			if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "missing tables") {
				t.Fatalf("new-layout missing table err = %v", err)
			}
		})
		t.Run("unknown-layout-marker-rejected", func(t *testing.T) {
			bad := rewriteManifest(t, currentBackup, func(m map[string]any) {
				m["schemaLayout"] = "s-ui-19"
			})
			if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "unsupported backup schema layout") {
				t.Fatalf("unknown layout marker err = %v", err)
			}
		})
		t.Run("unlabeled-incomplete-layout-rejected", func(t *testing.T) {
			// 16 + client_inbounds + client_usage skips bindings and is not any
			// confirmed contiguous historical layout.
			bad := filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_usage"), nil, "")
			if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "missing tables") {
				t.Fatalf("incomplete unlabeled layout err = %v", err)
			}
		})
		t.Run("unlabeled-old-extra-table-rejected", func(t *testing.T) {
			quasi := append(append([]string(nil), layout16Tables...), "client_inbounds", "client_usage")
			bad := filterBackup(t, currentBackup, quasi, nil, "")
			if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "missing tables") {
				t.Fatalf("non-contiguous old layout err = %v", err)
			}
		})
		t.Run("current-layout-without-marker-fast-path-accepted", func(t *testing.T) {
			unlabeledCurrent := filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies"), nil, "")
			inspected, err := database.InspectBackup(unlabeledCurrent)
			if err != nil {
				t.Fatalf("complete 20-table unlabeled backup rejected: %v", err)
			}
			if inspected.SchemaLayout != "" {
				t.Fatalf("fixture unexpectedly had layout marker %q", inspected.SchemaLayout)
			}
			if _, err := database.RestoreBackup(unlabeledCurrent); err != nil {
				t.Fatalf("unlabeled complete 20-table restore failed: %v", err)
			}
			// Current-layout fast path must not silently run legacy backfill:
			// the source current backup carried empty relation/usage tables as-is.
			var client model.Client
			if err := database.GetDB().Where("id = ?", 42).First(&client).Error; err != nil || client.Name != "fixture" {
				t.Fatalf("current-layout restore client = %+v %v", client, err)
			}
		})
		t.Run("legacy-unsafe-exclusion-rejected", func(t *testing.T) {
			excludedClients := filterBackup(t, currentBackup, layout16Tables, []string{"clients"}, "")
			// manifest layout still 16; normalization must refuse because clients
			// feeds relation/usage reconstruction rather than clearing derived data.
			if _, err := database.RestoreBackup(excludedClients); err == nil || !strings.Contains(err.Error(), "required to rebuild") {
				t.Fatalf("legacy clients exclusion err = %v", err)
			}
		})
	})
}

func TestSchemaCompatTargetOlderOrForeignSchemaRefused(t *testing.T) {
	t.Run("older-sqlite-target-refused", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		closeGlobalIfOpen()
		oldPath := filepath.Join(dir, "s-ui.db")
		oldDB, err := gorm.Open(sqlite.Open(oldPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		if err := oldDB.AutoMigrate(oldSchemaModels()...); err != nil {
			t.Fatal(err)
		}
		if err := oldDB.Create(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
			t.Fatal(err)
		}
		if err := oldDB.Create(&model.Client{Id: 7, Name: "old-target", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		closeGormTest(oldDB)
		// Build a legacy backup from a separate current DB.
		buildDir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", buildDir)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		seedLegacySourceData(t, database.GetDB(), false)
		currentBackup, _ := writeSuibakToFile(t, "")
		legacy16 := filterBackup(t, currentBackup, layout16Tables, nil, "")
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_FOLDER", dir)
		if err := database.OpenDB(oldPath); err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackup(legacy16); err == nil || !strings.Contains(err.Error(), "older than current backup layout") && !strings.Contains(err.Error(), "missing tables") {
			t.Fatalf("old target schema restore err = %v", err)
		}
		closeGlobalIfOpen()
		checkDB, err := gorm.Open(sqlite.Open(oldPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		var oldTarget model.Client
		if err := checkDB.Where("id = ?", 7).First(&oldTarget).Error; err != nil || oldTarget.Name != "old-target" {
			closeGormTest(checkDB)
			t.Fatalf("refused restore modified old target rows: %+v %v", oldTarget, err)
		}
		if checkDB.Migrator().HasTable("client_idempotencies") {
			closeGormTest(checkDB)
			t.Fatal("refused restore upgraded old target schema")
		}
		closeGormTest(checkDB)
	})
	t.Run("unknown-target-table-refused", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal(err)
			}
			defer closeDB(t)
			db := database.GetDB()
			seedLegacySourceData(t, db, false)
			currentBackup, _ := writeSuibakToFile(t, "")
			legacy16 := filterBackup(t, currentBackup, layout16Tables, nil, "")
			if err := db.Exec(`CREATE TABLE foreign_target_table (id INTEGER PRIMARY KEY)`).Error; err != nil {
				db.Exec(`CREATE TABLE foreign_target_table (id BIGSERIAL PRIMARY KEY)`)
			}
			if _, err := database.RestoreBackup(legacy16); err == nil || !strings.Contains(err.Error(), "unknown table") {
				t.Fatalf("unknown target table restore err = %v", err)
			}
		})
	})
}

func TestSchemaCompatLegacyBackupCrossDatabaseMigration(t *testing.T) {
	// Build a legacy 16 backup from an isolated SQLite source DB.
	srcDir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", srcDir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	closeGlobalIfOpen()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	seedLegacySourceData(t, database.GetDB(), false)
	currentBackup, _ := writeSuibakToFile(t, "")
	legacy16 := filterBackup(t, currentBackup, layout16Tables, nil, "")
	legacy16NoStats := filterBackup(t, currentBackup, layout16Tables, []string{"stats"}, "")
	closeGlobalIfOpen()

	t.Run("legacy-backup-to-sqlite-target", func(t *testing.T) {
		dir, targetPath := newTargetSQLitePath(t)
		t.Setenv("SUI_DB_FOLDER", srcDir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: legacy16},
			Target:   database.MigrationTarget{Type: "sqlite", Path: targetPath},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if pre.SourceKind != "suibak" || pre.Tables["clients"] != 1 {
			t.Fatalf("preflight legacy backup = %+v", pre)
		}
		if !res.Verified {
			t.Fatalf("migration result not verified: %+v", res)
		}
		db := reopenSQLiteTarget(t, dir, targetPath)
		verifyFixtureClientState(t, db, false)
		var stale int64
		db.Model(&model.ClientIdempotency{}).Count(&stale)
		if stale != 0 {
			t.Fatalf("legacy backup migration retained idempotencies: %d", stale)
		}
		closeGlobalIfOpen()
	})
	t.Run("legacy-backup-to-pg-target-and-existing-stats", func(t *testing.T) {
		pgDSN := newTestPostgres(t)
		// Existing PG target with existing stats row and stale idempotency.
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", pgDSN)
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Stats{Resource: "user", Tag: "pg-keep-stat", DateTime: 777, Direction: true, Traffic: 555}).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "pg-stale", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", srcDir)
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: legacy16NoStats},
			Target:   database.MigrationTarget{Type: "postgres", DSN: pgDSN},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if len(pre.Excluded) != 1 || pre.Excluded[0] != "stats" || !res.Verified {
			t.Fatalf("legacy no-stats PG migration = %+v / %+v", pre, res)
		}
		_, targetDB := func() (string, *gorm.DB) {
			dir, _ := newTargetSQLitePath(t)
			_ = dir
			db, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			return "", db
		}()
		defer closeGormTest(targetDB)
		verifyFixtureClientState(t, targetDB, false)
		var keptStats, staleIdem int64
		targetDB.Model(&model.Stats{}).Where("tag = ?", "pg-keep-stat").Count(&keptStats)
		targetDB.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "pg-stale").Count(&staleIdem)
		if keptStats != 1 || staleIdem != 0 {
			t.Fatalf("PG legacy no-stats restore keptStats=%d staleIdempotency=%d", keptStats, staleIdem)
		}
	})
}

func TestSchemaCompatOldSQLiteDatabaseUpgradeHasCurrentTables(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	closeGlobalIfOpen()
	oldPath := filepath.Join(dir, "s-ui.db")
	raw := openRawOldDatabase(t, config.DBSQLite, oldPath)
	seedOldSample(t, raw)
	closeGormTest(raw)
	if err := database.InitDB(oldPath); err != nil {
		t.Fatalf("InitDB legacy .db: %v", err)
	}
	defer closeDB(t)
	db := database.GetDB()
	for _, table := range []string{"client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies"} {
		if !db.Migrator().HasTable(table) {
			t.Fatalf("legacy .db upgrade missing table %s", table)
		}
	}
	var idem int64
	db.Model(&model.ClientIdempotency{}).Count(&idem)
	if idem != 0 {
		t.Fatalf("legacy .db upgrade seeded idempotency rows: %d", idem)
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", 1).First(&usage).Error; err != nil || usage.TotalUp != 100 || usage.BaseUp != 70 {
		t.Fatalf("legacy .db usage migration = %+v %v", usage, err)
	}
}

const (
	extFixture16SHA     = "f4f5fca00c6e77f0848562d8d83c479e10cc1b3fd58ebe900c09d6437fae81a6"
	extFixture16NoStats = "c2fbb3172a80e40ef9f4c29754e27006cab78832aa5b341a73d25b2cab9d9c20"
	extFixture19SHA     = "105aafe5f68abf14a2bd347c5f39c670d21782a835d4f84a39aa5c6af17f8e6e"
)

func TestSchemaCompatPlannedFixtures(t *testing.T) {
	fixtureDir := os.Getenv("SUI_SCHEMA_FIXTURE_DIR")
	if fixtureDir == "" {
		t.Skip("SUI_SCHEMA_FIXTURE_DIR is not set")
	}
	prepareFixture := func(t *testing.T, name, wantSHA string) string {
		t.Helper()
		src := filepath.Join(fixtureDir, name)
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != wantSHA {
			t.Fatalf("%s checksum = %s, want %s", name, got, wantSHA)
		}
		copyPath := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(copyPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return copyPath
	}
	t.Run("sqlite-same-library-restores", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			sha      string
			excluded bool
			stats    int64
		}{
			{"01f-16.suibak", extFixture16SHA, false, 1},
			{"01f-16-no-stats.suibak", extFixture16NoStats, true, 0},
			{"02d-19.suibak", extFixture19SHA, false, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fixture := prepareFixture(t, tc.name, tc.sha)
				dir := t.TempDir()
				t.Setenv("SUI_DB_FOLDER", dir)
				t.Setenv("SUI_DB_TYPE", "")
				t.Setenv("SUI_DB_DSN", "")
				t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
				closeGlobalIfOpen()
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatal(err)
				}
				db := database.GetDB()
				if err := db.Create(&model.ClientIdempotency{ActorId: 5, IdemKey: "fixture-stale", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.Stats{Resource: "user", Tag: "fixture-keep-stats", DateTime: 123, Direction: true, Traffic: 456}).Error; err != nil {
					t.Fatal(err)
				}
				// Remove source-like config/table rows to ensure restore replaces them.
				restoreResult, err := database.RestoreBackup(fixture)
				if err != nil {
					t.Fatalf("restore %s: %v", tc.name, err)
				}
				if restoreResult.Manifest.SchemaLayout != "s-ui-21" || !backupManifestHasTable(restoreResult.Manifest, "traffic_checkpoints") {
					t.Fatalf("normalized fixture manifest missing s-ui-21 checkpoint layout: %+v", restoreResult.Manifest)
				}
				verifyFixtureClientState(t, database.GetDB(), false)
				var stale int64
				database.GetDB().Model(&model.ClientIdempotency{}).Where("idem_key = ?", "fixture-stale").Count(&stale)
				if stale != 0 {
					t.Fatal("fixture restore kept stale idempotency row")
				}
				var keptStats int64
				database.GetDB().Model(&model.Stats{}).Where("tag = ?", "fixture-keep-stats").Count(&keptStats)
				if tc.excluded {
					if keptStats != 1 {
						t.Fatalf("excluded stats fixture did not preserve target stats: %d", keptStats)
					}
				}
				var totalStats int64
				database.GetDB().Model(&model.Stats{}).Count(&totalStats)
				if !tc.excluded && totalStats != 1 {
					t.Fatalf("included stats fixture did not replace target stats: %d", totalStats)
				}
				// Restart/InitDB keeps reconstructed data/markers stable.
				closeGlobalIfOpen()
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatalf("reopen after restore: %v", err)
				}
				verifyFixtureClientState(t, database.GetDB(), false)
				closeGlobalIfOpen()
			})
		}
	})
	t.Run("02d-19-fabricated-excluded-idempotency-rejected", func(t *testing.T) {
		fixture := prepareFixture(t, "02d-19.suibak", extFixture19SHA)
		ambiguous := rewriteManifest(t, fixture, func(m map[string]any) {
			m["excluded"] = []string{"client_idempotencies"}
		})
		if _, err := database.InspectBackup(ambiguous); err == nil || !strings.Contains(err.Error(), "indistinguishable") {
			t.Fatalf("reported red-light fixture preview err = %v", err)
		}
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		if err := db.Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "check-stale", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackup(ambiguous); err == nil || !strings.Contains(err.Error(), "indistinguishable") {
			t.Fatalf("reported red-light fixture restore err = %v", err)
		}
		var stale int64
		db.Model(&model.ClientIdempotency{}).Where("actor_id = ? AND idem_key = ?", 1, "check-stale").Count(&stale)
		if stale != 1 {
			t.Fatalf("rejected fixture restore modified target idempotency: %d", stale)
		}
		if _, err := database.PreflightMigration(database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: ambiguous},
			Target:   database.MigrationTarget{Type: "sqlite", Path: filepath.Join(t.TempDir(), "target.db")},
			StateDir: privateStateDir(t),
		}); err == nil || !strings.Contains(err.Error(), "indistinguishable") {
			t.Fatalf("reported red-light fixture migration preflight err = %v", err)
		}
		closeGlobalIfOpen()
	})
	t.Run("pg-cross-database-migration-of-legacy-fixture", func(t *testing.T) {
		fixture := prepareFixture(t, "01f-16-no-stats.suibak", extFixture16NoStats)
		pgDSN := newTestPostgres(t)
		srcDir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", srcDir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
		closeGlobalIfOpen()
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: fixture},
			Target:   database.MigrationTarget{Type: "postgres", DSN: pgDSN},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if len(pre.Excluded) != 1 || pre.Excluded[0] != "stats" || !res.Verified {
			t.Fatalf("fixture PG migration = %+v / %+v", pre, res)
		}
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", pgDSN)
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("open migrated PG: %v", err)
		}
		verifyFixtureClientState(t, database.GetDB(), false)
		var stats, idem int64
		database.GetDB().Model(&model.Stats{}).Count(&stats)
		database.GetDB().Model(&model.ClientIdempotency{}).Count(&idem)
		if stats != 0 || idem != 0 {
			t.Fatalf("legacy fixture PG stats=%d idempotencies=%d, want 0/0", stats, idem)
		}
		closeGlobalIfOpen()
	})
	_ = time.Now
}

func TestSchemaCompatAllLegacyLayoutsRestoreAndRollback(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		currentBackup, _ := writeSuibakToFile(t, "")
		fixtures := map[string]string{
			"16": filterBackup(t, currentBackup, layoutTables(), nil, ""),
			"17": filterBackup(t, currentBackup, layoutTables("client_inbounds"), nil, ""),
			"18": filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_egress_bindings"), nil, ""),
			"19": filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_egress_bindings", "client_usage"), nil, ""),
		}
		for key, fixture := range fixtures {
			t.Run("layout-"+key, func(t *testing.T) {
				if err := database.GetDB().Create(&model.ClientIdempotency{ActorId: 3, IdemKey: "stale-" + key, RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
					t.Fatal(err)
				}
				if _, err := database.RestoreBackup(fixture); err != nil {
					t.Fatalf("restore legacy layout %s: %v", key, err)
				}
				verifyFixtureClientState(t, database.GetDB(), false)
				var stale int64
				database.GetDB().Model(&model.ClientIdempotency{}).Where("idem_key = ?", "stale-"+key).Count(&stale)
				if stale != 0 {
					t.Fatalf("layout %s kept target stale idempotency", key)
				}
			})
		}
		t.Run("legacy-normalized-restore-failure-rolls-back", func(t *testing.T) {
			// Seed a recognizable target state and sequence.
			if err := database.GetDB().Where("1 = 1").Delete(&model.Client{}).Error; err != nil {
				t.Fatal(err)
			}
			marker := &model.Client{Name: "pre-legacy-restore", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := database.GetDB().Create(marker).Error; err != nil {
				t.Fatal(err)
			}
			markerID := marker.Id
			if err := database.GetDB().Create(&model.ClientIdempotency{ActorId: 4, IdemKey: "pre-fail-key", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
				t.Fatal(err)
			}
			beforeClients := countRows(t, database.GetDB(), "clients")
			beforeIdem := countRows(t, database.GetDB(), "client_idempotencies")
			database.MigrationCommitHook = func() error { return errors.New("injected legacy restore failure") }
			_, err := database.RestoreBackup(fixtures["16"])
			database.MigrationCommitHook = nil
			if err == nil || !strings.Contains(err.Error(), "injected legacy restore failure") {
				t.Fatalf("expected injected restore failure, got %v", err)
			}
			if countRows(t, database.GetDB(), "clients") != beforeClients || countRows(t, database.GetDB(), "client_idempotencies") != beforeIdem {
				t.Fatal("failed legacy restore changed target row counts")
			}
			var markerAfter model.Client
			if err := database.GetDB().Where("id = ?", markerID).First(&markerAfter).Error; err != nil || markerAfter.Name != "pre-legacy-restore" {
				t.Fatalf("failed legacy restore lost target client: %+v %v", markerAfter, err)
			}
			next := &model.Client{Name: "after-rollback", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := database.GetDB().Create(next).Error; err != nil {
				t.Fatal(err)
			}
			if next.Id <= markerID {
				t.Fatalf("client sequence regressed after failed legacy restore: %d <= %d", next.Id, markerID)
			}
			if _, err := database.RestoreBackup(fixtures["16"]); err != nil {
				t.Fatalf("retry legacy restore after rollback: %v", err)
			}
			verifyFixtureClientState(t, database.GetDB(), false)
		})
	})
}

func TestSchemaCompatPGOlderTargetSchemaRestoreRefused(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set")
	}
	// Build a legacy SQLite fixture from a separate SQLite DB.
	srcDir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", srcDir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	closeGlobalIfOpen()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	seedLegacySourceData(t, database.GetDB(), false)
	currentBackup, _ := writeSuibakToFile(t, "")
	legacy16 := filterBackup(t, currentBackup, layoutTables(), nil, "")
	closeGlobalIfOpen()
	// Build an old 16-table PG target database and open it without InitDB.
	pgDSN := newTestPostgres(t)
	oldRaw, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard, DisableForeignKeyConstraintWhenMigrating: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := oldRaw.AutoMigrate(oldSchemaModels()...); err != nil {
		t.Fatal(err)
	}
	if err := oldRaw.Create(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := oldRaw.Create(&model.Client{Id: 7, Name: "pg-old-target", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}
	closeGormTest(oldRaw)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", pgDSN)
	closeGlobalIfOpen()
	if err := database.OpenDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	// Compatibility requires DBType match; rewrite fixture manifest dbType to
	// postgres (payload checksum unchanged) for same-library restore attempt.
	pgFixture := rewriteManifest(t, legacy16, func(m map[string]any) {
		m["dbType"] = config.DBPostgres
	})
	if _, err := database.RestoreBackup(pgFixture); err == nil || !strings.Contains(err.Error(), "older than current backup layout") && !strings.Contains(err.Error(), "missing tables") {
		t.Fatalf("old PG target schema restore err = %v", err)
	}
	closeGlobalIfOpen()
	check, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	defer closeGormTest(check)
	var oldClient model.Client
	if err := check.Where("id = ?", 7).First(&oldClient).Error; err != nil || oldClient.Name != "pg-old-target" {
		t.Fatalf("refused PG restore changed old target: %+v %v", oldClient, err)
	}
	if check.Migrator().HasTable("client_idempotencies") {
		t.Fatal("refused PG restore upgraded old target schema")
	}
}

func backupBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func splitBackupPayload(t *testing.T, data []byte) (header []byte, payload []byte) {
	t.Helper()
	first := bytes.IndexByte(data, '\n')
	if first < 0 {
		t.Fatal("invalid backup header")
	}
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	if second < 0 {
		t.Fatal("invalid backup manifest")
	}
	cut := first + 1 + second + 1
	return data[:cut], data[cut:]
}

func TestSchemaCompatExclusionPolicyAndWriteSide(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		currentBackup, _ := writeSuibakToFile(t, "")

		t.Run("cli-reported-old19-fabricated-last-exclusion", func(t *testing.T) {
			// Simulate the confirmed red-light case: 19-table legacy manifest
			// with excluded=["client_idempotencies"], no layout marker.
			ambiguous := filterBackup(t, currentBackup, layoutTables("client_inbounds", "client_egress_bindings", "client_usage"), []string{"client_idempotencies"}, "")
			if _, err := database.InspectBackup(ambiguous); err == nil || !strings.Contains(err.Error(), "indistinguishable") {
				t.Fatalf("ambiguous 19+excluded idempotencies inspect err = %v", err)
			}
			// Target has stale idempotency; restore must fail before touching it.
			if err := database.GetDB().Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "check-stale", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
				t.Fatal(err)
			}
			beforeClients := countRows(t, database.GetDB(), "clients")
			if _, err := database.RestoreBackup(ambiguous); err == nil || !strings.Contains(err.Error(), "indistinguishable") {
				t.Fatalf("ambiguous restore err = %v", err)
			}
			if countRows(t, database.GetDB(), "clients") != beforeClients {
				t.Fatal("rejected ambiguous restore changed clients")
			}
			var stale int64
			database.GetDB().Model(&model.ClientIdempotency{}).Where("idem_key = ?", "check-stale").Count(&stale)
			if stale != 1 {
				t.Fatalf("rejected ambiguous restore changed idempotency rows: %d", stale)
			}
			if _, err := database.PreflightMigration(database.MigrationOptions{
				Source:   database.MigrationSource{Type: "backup", Path: ambiguous},
				Target:   database.MigrationTarget{Type: "sqlite", Path: filepath.Join(t.TempDir(), "target.db")},
				StateDir: privateStateDir(t),
			}); err == nil || !strings.Contains(err.Error(), "indistinguishable") {
				t.Fatalf("migration preflight inconsistent for ambiguous backup: %v", err)
			}
		})

		t.Run("unlabeled20-requires-included-idempotency-and-phase-tables", func(t *testing.T) {
			base20 := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies")
			required := []string{"client_idempotencies", "client_inbounds", "client_egress_bindings", "client_usage"}
			for _, omitted := range required {
				keep := make([]string, 0, len(base20))
				for _, name := range base20 {
					if name != omitted {
						keep = append(keep, name)
					}
				}
				bad := filterBackup(t, currentBackup, keep, []string{omitted}, "")
				if _, err := database.InspectBackup(bad); err == nil || !strings.Contains(err.Error(), "indistinguishable") && !strings.Contains(err.Error(), "cannot be distinguished") && !strings.Contains(err.Error(), "indistinguishable from a legacy layout") {
					// currentCritical table excluded with idempotency included may hit mixing error
					if !strings.Contains(err.Error(), "refusing to mix") {
						t.Fatalf("unlabeled20 with %s excluded err = %v", omitted, err)
					}
				}
			}
		})

		t.Run("current-marked-mixing-exclusions-rejected-on-read-and-write", func(t *testing.T) {
			// Current marker with clients excluded but idempotencies included.
			baseline := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies")
			keepNoClients := make([]string, 0, len(baseline))
			for _, name := range baseline {
				if name != "clients" {
					keepNoClients = append(keepNoClients, name)
				}
			}
			badClients := filterBackup(t, currentBackup, keepNoClients, []string{"clients"}, "s-ui-20")
			if _, err := database.InspectBackup(badClients); err == nil || !strings.Contains(err.Error(), "refusing to mix") {
				t.Fatalf("marked current backup excluding clients err = %v", err)
			}
			// Writer must not create a package it would reject: excluding clients
			// or client_idempotencies alone is refused, while stats/changes pass.
			for _, exclude := range []string{"clients", "client_idempotencies", "users", "settings"} {
				var buf bytes.Buffer
				if _, err := database.BuildBackup(&buf, exclude); err == nil || !strings.Contains(err.Error(), "refusing to mix") {
					t.Fatalf("BuildBackup exclude %q err = %v, want rejection", exclude, err)
				}
			}
			for _, exclude := range []string{"stats", "changes", "stats,changes"} {
				var buf bytes.Buffer
				manifest, err := database.BuildBackup(&buf, exclude)
				if err != nil {
					t.Fatalf("BuildBackup exclude %q failed: %v", exclude, err)
				}
				if manifest.SchemaLayout != "s-ui-21" || !backupManifestHasTable(manifest, "traffic_checkpoints") {
					t.Fatalf("writer s-ui-21 checkpoint layout missing for exclude %q: %+v", exclude, manifest)
				}
				// Generated package must round-trip preview compatibility.
				path := filepath.Join(t.TempDir(), "writer-ok.suibak")
				if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := database.InspectBackup(path); err != nil {
					t.Fatalf("writer package exclude %q rejected by InspectBackup: %v", exclude, err)
				}
			}
			// Consistent all-or-nothing exclusion of the coupled state is legal
			// for both writer and reader: target clients and idempotency rows
			// remain together on the target side.
			allCoupled := []string{"clients", "users", "settings", "tokens", "import_batches",
				"subscription_groups", "subscription_members", "subscription_relay_bindings",
				"client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints"}
			var coupledBuf bytes.Buffer
			if _, err := database.BuildBackup(&coupledBuf, strings.Join(allCoupled, ",")); err != nil {
				t.Fatalf("BuildBackup coupled exclusion failed: %v", err)
			}
			coupledPath := filepath.Join(t.TempDir(), "coupled.suibak")
			if err := os.WriteFile(coupledPath, coupledBuf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := database.InspectBackup(coupledPath); err != nil {
				t.Fatalf("coupled writer package rejected: %v", err)
			}
			if err := database.GetDB().Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "coupled-keep", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := database.GetDB().Create(&model.TrafficCheckpoint{Instance: "coupled-checkpoint-keep", LastBatchID: 1700000000123456789, LastDigest: strings.Repeat("e", 64), UpdatedAt: 1700000000123456789}).Error; err != nil {
				t.Fatal(err)
			}
			clientsBefore := countRows(t, database.GetDB(), "clients")
			if _, err := database.RestoreBackup(coupledPath); err != nil {
				t.Fatalf("coupled marked backup restore failed: %v", err)
			}
			var coupledCheckpoint int64
			database.GetDB().Model(&model.TrafficCheckpoint{}).Where("instance = ? AND last_batch_id = ?", "coupled-checkpoint-keep", uint64(1700000000123456789)).Count(&coupledCheckpoint)
			if coupledCheckpoint != 1 {
				t.Fatalf("coupled exclusion did not preserve target checkpoint: %d", coupledCheckpoint)
			}
			if countRows(t, database.GetDB(), "clients") != clientsBefore {
				t.Fatal("coupled exclusion did not preserve target clients")
			}
			var coupledKeep int64
			database.GetDB().Model(&model.ClientIdempotency{}).Where("idem_key = ?", "coupled-keep").Count(&coupledKeep)
			if coupledKeep != 1 {
				t.Fatalf("coupled exclusion did not preserve target idempotency: %d", coupledKeep)
			}
		})

		t.Run("legacy-does-not-guess-or-clear-stats-with-stats-excluded", func(t *testing.T) {
			// Legacy layout 16 excluding changes is a legal historical exclusion:
			// target changes stay, relation/usage are upgraded, stats included.
			legacyNoChanges := filterBackup(t, currentBackup, layout16Tables, []string{"changes"}, "")
			if err := database.GetDB().Create(&model.Changes{DateTime: 999, Actor: "target-keep", Key: "clients", Action: "custom", Obj: json.RawMessage(`"keep"`)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := database.GetDB().Where("key = ?", "norway-noop").Delete(&model.Changes{}).Error; err != nil {
				t.Fatal(err)
			}
			var changesBefore int64
			database.GetDB().Model(&model.Changes{}).Where("actor = ?", "target-keep").Count(&changesBefore)
			if _, err := database.RestoreBackup(legacyNoChanges); err != nil {
				t.Fatalf("restore legacy excluding changes: %v", err)
			}
			verifyFixtureClientState(t, database.GetDB(), false)
			var targetKeep int64
			database.GetDB().Model(&model.Changes{}).Where("actor = ?", "target-keep").Count(&targetKeep)
			if targetKeep != 1 {
				t.Fatalf("excluded legacy changes target row lost: %d", targetKeep)
			}
		})
	})
}

func TestSchemaCompatRestoreTOCTOUAfterValidation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		if err := db.Model(&model.Client{}).Where("id = ?", 42).Update("remark", "state-A").Error; err != nil {
			t.Fatal(err)
		}
		backupA, _ := writeSuibakToFile(t, "")
		if err := db.Model(&model.Client{}).Where("id = ?", 42).Update("remark", "state-B").Error; err != nil {
			t.Fatal(err)
		}
		backupB, _ := writeSuibakToFile(t, "")
		legacyA := filterBackup(t, backupA, layout16Tables, nil, "")
		legacyB := filterBackup(t, backupB, layout16Tables, nil, "")

		// Put target into a recognizable state with idempotency + auto sequence.
		if err := db.Where("1 = 1").Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		marker := &model.Client{Name: "target-before-restore", Enable: true, Remark: "target", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(marker).Error; err != nil {
			t.Fatal(err)
		}
		markerID := marker.Id
		if err := db.Create(&model.ClientIdempotency{ActorId: 1, IdemKey: "target-stale", RequestHash: "h", Kind: "batch", Result: "{}"}).Error; err != nil {
			t.Fatal(err)
		}
		assertTargetUnchanged := func(t *testing.T) {
			t.Helper()
			var got model.Client
			if err := db.Where("id = ?", markerID).First(&got).Error; err != nil || got.Name != "target-before-restore" || got.Remark != "target" {
				t.Fatalf("target changed after rejected TOCTOU restore: %+v %v", got, err)
			}
			var idem int64
			db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "target-stale").Count(&idem)
			if idem != 1 {
				t.Fatalf("target idempotency changed after rejected restore: %d", idem)
			}
			next := &model.Client{Name: "after-toctou-failure", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(next).Error; err != nil {
				t.Fatal(err)
			}
			if next.Id <= markerID {
				t.Fatalf("target sequence changed after rejected restore: %d <= %d", next.Id, markerID)
			}
			if err := db.Delete(next).Error; err != nil {
				t.Fatal(err)
			}
		}

		for _, tc := range []struct {
			name     string
			original string
			swapWith string
			old      bool
			want     string
		}{
			{"current-swap-valid-b", backupA, backupB, false, "changed after confirmation"},
			{"current-payload-rewrite-same-manifest", backupA, "", false, "backup payload"},
			{"legacy-swap-valid-b", legacyA, legacyB, true, "changed after confirmation"},
			{"legacy-payload-rewrite-same-manifest", legacyA, "", true, "backup payload"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "restore-target.suibak")
				dataA := backupBytes(t, tc.original)
				if tc.swapWith != "" {
					if err := os.WriteFile(path, dataA, 0o600); err != nil {
						t.Fatal(err)
					}
					swapBytes := backupBytes(t, tc.swapWith)
					database.RestoreBeforeOpenHook = func(p string) {
						if filepath.Clean(p) == filepath.Clean(path) {
							_ = os.WriteFile(path, swapBytes, 0o600)
						}
					}
				} else {
					// Keep A's manifest header but replace payload with B's
					// same-layout payload (or a flipped byte if lengths differ).
					var refB string
					if tc.old {
						refB = legacyB
					} else {
						refB = backupB
					}
					headerA, payloadA := splitBackupPayload(t, dataA)
					_, payloadB := splitBackupPayload(t, backupBytes(t, refB))
					tamperedPayload := append([]byte(nil), payloadB...)
					if len(tamperedPayload) != len(payloadA) {
						tamperedPayload = append([]byte(nil), payloadA...)
						tamperedPayload[len(tamperedPayload)-1] ^= 0x55
					}
					tampered := append(append([]byte(nil), headerA...), tamperedPayload...)
					if err := os.WriteFile(path, tampered, 0o600); err != nil {
						t.Fatal(err)
					}
					database.RestoreBeforeOpenHook = func(p string) {
						if filepath.Clean(p) == filepath.Clean(path) {
							_ = os.WriteFile(path, tampered, 0o600)
						}
					}
				}
				defer func() { database.RestoreBeforeOpenHook = nil }()
				_, err := database.RestoreBackup(path)
				database.RestoreBeforeOpenHook = nil
				if err == nil || !strings.Contains(err.Error(), tc.want) && !strings.Contains(err.Error(), "corrupt") && !strings.Contains(err.Error(), "checksum") && !strings.Contains(err.Error(), "size") {
					t.Fatalf("TOCTOU %s restore err = %v, want %q", tc.name, err, tc.want)
				}
				assertTargetUnchanged(t)
			})
		}
	})
}
