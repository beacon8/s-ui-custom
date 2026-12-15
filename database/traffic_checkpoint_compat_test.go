package database_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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

const (
	v5FixtureFullSHA    = "dafb7b182aac2e3baf2bf5626464303a32d6c764014759d63082b82ab258b77a"
	v5FixtureNoStatsSHA = "870af73092d255d0b1e7241168101420bff8d9812fe5efefb799de94b7978932"
	v5FixtureIdemKey    = "v5-fixture-idem-001"
)

type checkpointBackupRow struct {
	Id          uint   `json:"id"`
	Instance    string `json:"instance"`
	LastBatchID uint64 `json:"last_batch_id"`
	LastDigest  string `json:"last_digest"`
	Status      string `json:"status"`
	UpdatedAt   int64  `json:"updated_at"`
}

func checkpointDigest(ch string) string { return strings.Repeat(ch, 64) }

func newCheckpointFixtures() []model.TrafficCheckpoint {
	return []model.TrafficCheckpoint{
		{Id: 7, Instance: "inst-active", LastBatchID: 1800000000123456789, LastDigest: checkpointDigest("a"), Status: model.TrafficCheckpointActive, UpdatedAt: 1800000000123456789},
		{Id: 19, Instance: "inst-retired", LastBatchID: 9007199254740993, LastDigest: checkpointDigest("b"), Status: model.TrafficCheckpointRetired, UpdatedAt: 1700000000000000002},
		{Id: 3, Instance: "inst-zero", LastBatchID: 0, LastDigest: "", Status: model.TrafficCheckpointActive, UpdatedAt: 0},
	}
}

func insertCheckpointFixtures(t *testing.T, db *gorm.DB) []model.TrafficCheckpoint {
	t.Helper()
	rows := newCheckpointFixtures()
	for i := range rows {
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed checkpoint %s: %v", rows[i].Instance, err)
		}
	}
	return rows
}

func assertTrafficCheckpoints(t *testing.T, db *gorm.DB, want []model.TrafficCheckpoint) {
	t.Helper()
	var got []model.TrafficCheckpoint
	if err := db.Order("id ASC").Find(&got).Error; err != nil {
		t.Fatalf("read traffic_checkpoints: %v", err)
	}
	wantSorted := append([]model.TrafficCheckpoint(nil), want...)
	sort.Slice(wantSorted, func(i, j int) bool { return wantSorted[i].Id < wantSorted[j].Id })
	if len(got) != len(wantSorted) {
		t.Fatalf("traffic_checkpoints rows = %d, want %d: %+v", len(got), len(wantSorted), got)
	}
	for i := range wantSorted {
		if got[i] != wantSorted[i] {
			t.Fatalf("traffic_checkpoints[%d] = %+v, want %+v", i, got[i], wantSorted[i])
		}
	}
}

func checkpointBackupRows(t *testing.T, path string) ([]checkpointBackupRow, map[string]bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	first := bytes.IndexByte(data, '\n')
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	var manifest struct {
		Tables []struct {
			Name string `json:"name"`
		} `json:"tables"`
	}
	if err := json.Unmarshal(rest[:second], &manifest); err != nil {
		t.Fatal(err)
	}
	tables := make(map[string]bool, len(manifest.Tables))
	for _, table := range manifest.Tables {
		tables[table.Name] = true
	}
	gz, err := gzip.NewReader(bytes.NewReader(rest[second+1:]))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	dec := json.NewDecoder(gz)
	var rows []checkpointBackupRow
	for {
		var chunk struct {
			Table string            `json:"table"`
			Rows  []json.RawMessage `json:"rows"`
		}
		err := dec.Decode(&chunk)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode backup %s: %v", path, err)
		}
		if chunk.Table != "traffic_checkpoints" {
			continue
		}
		for _, raw := range chunk.Rows {
			var row checkpointBackupRow
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatalf("decode traffic_checkpoints row: %v raw=%s", err, raw)
			}
			rows = append(rows, row)
		}
	}
	return rows, tables
}

func backupContainsTable(t *testing.T, path, name string) bool {
	t.Helper()
	_, tables := checkpointBackupRows(t, path)
	return tables[name]
}

func assertCheckpointProbeSequence(t *testing.T, db *gorm.DB, minID uint) {
	t.Helper()
	probe := &model.TrafficCheckpoint{Instance: fmt.Sprintf("probe-%d", minID), LastBatchID: 1, LastDigest: checkpointDigest("f"), Status: model.TrafficCheckpointActive, UpdatedAt: 1}
	if err := db.Create(probe).Error; err != nil {
		t.Fatalf("checkpoint sequence probe: %v", err)
	}
	if probe.Id <= minID {
		t.Fatalf("checkpoint sequence reused/rolled back: probe id=%d min=%d", probe.Id, minID)
	}
	if err := db.Delete(probe).Error; err != nil {
		t.Fatal(err)
	}
}

func TestTrafficCheckpointSchemaRegistrationAndStartup(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB empty target: %v", err)
		}
		db := database.GetDB()
		if !db.Migrator().HasTable("traffic_checkpoints") {
			t.Fatal("empty target InitDB did not create traffic_checkpoints")
		}
		var columns []string
		if err := db.Raw("SELECT column_name FROM information_schema.columns WHERE table_name = 'traffic_checkpoints' ORDER BY ordinal_position").Scan(&columns).Error; err != nil && db.Dialector.Name() == "postgres" {
			t.Fatal(err)
		}
		if columns == nil && db.Dialector.Name() == "postgres" {
			t.Fatal("missing traffic_checkpoints columns in postgres")
		}
		if !db.Migrator().HasColumn(&model.TrafficCheckpoint{}, "last_batch_id") || !db.Migrator().HasColumn(&model.TrafficCheckpoint{}, "last_digest") {
			t.Fatal("traffic_checkpoints missing model columns")
		}
		if db.Dialector.Name() == "postgres" {
			var checks int64
			if err := db.Raw(`SELECT COUNT(*) FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid WHERE t.relname='traffic_checkpoints' AND c.conname IN ('chk_traffic_checkpoint_status','chk_traffic_checkpoint_watermark')`).Scan(&checks).Error; err != nil || checks != 2 {
				t.Fatalf("postgres checkpoint check constraints = %d err=%v, want 2", checks, err)
			}
			var uniqueIdx int64
			if err := db.Raw(`SELECT COUNT(*) FROM pg_indexes WHERE tablename='traffic_checkpoints' AND indexname='idx_traffic_checkpoints_instance' AND indexdef LIKE 'CREATE UNIQUE INDEX%'`).Scan(&uniqueIdx).Error; err != nil || uniqueIdx != 1 {
				t.Fatalf("postgres checkpoint unique index = %d err=%v, want 1", uniqueIdx, err)
			}
		} else {
			var uniqueIdx int64
			if err := db.Raw(`SELECT COUNT(*) FROM pragma_index_list('traffic_checkpoints') WHERE name='idx_traffic_checkpoints_instance' AND "unique"=1`).Scan(&uniqueIdx).Error; err != nil || uniqueIdx != 1 {
				t.Fatalf("sqlite checkpoint unique index = %d err=%v, want 1", uniqueIdx, err)
			}
			var ddl string
			if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type='table' AND name='traffic_checkpoints'`).Scan(&ddl).Error; err != nil || !strings.Contains(strings.ToUpper(ddl), "CHECK") {
				t.Fatalf("sqlite checkpoint ddl missing checks: %q err=%v", ddl, err)
			}
		}

		// Empty target has zero rows, then constraints/defaults/precision work.
		rows := insertCheckpointFixtures(t, db)
		if err := db.Create(&model.TrafficCheckpoint{Instance: "inst-default", LastBatchID: 1, LastDigest: checkpointDigest("c"), UpdatedAt: 1}).Error; err != nil {
			t.Fatal(err)
		}
		var defaultRow model.TrafficCheckpoint
		if err := db.Where("instance = ?", "inst-default").First(&defaultRow).Error; err != nil || defaultRow.Status != model.TrafficCheckpointActive {
			t.Fatalf("default status row = %+v err=%v", defaultRow, err)
		}
		if err := db.Delete(&defaultRow).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.TrafficCheckpoint{Instance: "inst-active", LastBatchID: 1, LastDigest: checkpointDigest("d")}).Error; err == nil {
			t.Fatal("duplicate instance accepted")
		}
		if err := db.Create(&model.TrafficCheckpoint{Instance: "bad-status", LastBatchID: 1, LastDigest: checkpointDigest("e"), Status: "paused"}).Error; err == nil {
			t.Fatal("invalid status accepted")
		}
		if err := db.Create(&model.TrafficCheckpoint{Instance: "bad-watermark", LastBatchID: 0, LastDigest: checkpointDigest("e")}).Error; err == nil {
			t.Fatal("invalid watermark/digest accepted")
		}
		if err := db.Create(&model.TrafficCheckpoint{Instance: "bad-digest", LastBatchID: 1, LastDigest: "short"}).Error; err == nil {
			t.Fatal("short digest accepted")
		}

		assertTrafficCheckpoints(t, db, rows)
		// Repeated startup on an existing current database keeps checkpoint
		// rows and constraints intact without duplicate backfill.
		for restart := 0; restart < 2; restart++ {
			closeDB(t)
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatalf("current restart %d InitDB: %v", restart, err)
			}
			db = database.GetDB()
			assertTrafficCheckpoints(t, db, rows)
		}

		// Simulate an existing pre-06B 20-table database missing only the new
		// checkpoint table: startup adds the table twice without losing rows or
		// rerunning 02 backfills (markers present, custom relation preserved).
		seedLegacySourceData(t, db, false)
		if err := db.Where("client_id = ?", 42).Delete(&model.ClientInbound{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 10, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 12, Position: 1}).Error; err != nil {
			t.Fatal(err)
		}
		for _, marker := range []model.Setting{
			{Key: "migration_02a_client_inbounds", Value: "old-marker"},
			{Key: "migration_02b_client_egress_bindings", Value: "old-marker"},
			{Key: "migration_02b_conflicts", Value: "[]"},
			{Key: "migration_02c_client_usage", Value: "old-marker"},
		} {
			if err := db.Where("key = ?", marker.Key).Delete(&model.Setting{}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&marker).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Migrator().DropTable(&model.TrafficCheckpoint{}); err != nil {
			t.Fatalf("drop checkpoint table for old-20 startup: %v", err)
		}
		if db.Dialector.Name() == "sqlite" {
			if err := db.Exec("DELETE FROM sqlite_sequence WHERE name = ?", "traffic_checkpoints").Error; err != nil {
				t.Fatal(err)
			}
		}
		oldClients := countRows(t, db, "clients")
		oldIdem := countRows(t, db, "client_idempotencies")
		closeDB(t)

		for restart := 0; restart < 2; restart++ {
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatalf("restart %d InitDB old20: %v", restart, err)
			}
			db = database.GetDB()
			if !db.Migrator().HasTable("traffic_checkpoints") {
				t.Fatalf("restart %d did not add traffic_checkpoints", restart)
			}
			if countRows(t, db, "clients") != oldClients || countRows(t, db, "client_idempotencies") != oldIdem {
				t.Fatalf("restart %d lost existing rows", restart)
			}
			var rels []model.ClientInbound
			if err := db.Where("client_id = ?", 42).Order("position ASC").Find(&rels).Error; err != nil {
				t.Fatal(err)
			}
			if len(rels) != 2 || rels[0].InboundId != 10 || rels[1].InboundId != 12 {
				t.Fatalf("restart %d reran 02 relation backfill: %+v", restart, rels)
			}
			var marker model.Setting
			if err := db.Where("key = ?", "migration_02a_client_inbounds").First(&marker).Error; err != nil || marker.Value != "old-marker" {
				t.Fatalf("restart %d changed 02 marker: %+v err=%v", restart, marker, err)
			}
			closeDB(t)
		}
	})
}

func TestTrafficCheckpointCurrentBackupRestoreExclusionsAndRollback(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		if err := db.Create(&model.ClientIdempotency{ActorId: 7, IdemKey: "checkpoint-idem", RequestHash: "h", Kind: "batch", Result: `{"clientId":42}`, CreatedAt: 1700000003}).Error; err != nil {
			t.Fatal(err)
		}
		rows := insertCheckpointFixtures(t, db)
		currentPath, manifest := writeSuibakToFile(t, "")
		if manifest.SchemaLayout != "s-ui-21" || len(manifest.Tables) != 21 {
			t.Fatalf("current manifest layout=%q tables=%d, want s-ui-21/21", manifest.SchemaLayout, len(manifest.Tables))
		}
		if !backupContainsTable(t, currentPath, "traffic_checkpoints") {
			t.Fatal("current backup manifest missing explicit traffic_checkpoints table")
		}
		rowSummary, _ := checkpointBackupRows(t, currentPath)
		if len(rowSummary) != 3 {
			t.Fatalf("current backup checkpoint rows = %+v", rowSummary)
		}
		foundPrecise := false
		for _, row := range rowSummary {
			if row.Instance == "inst-active" && row.LastBatchID == 1800000000123456789 && row.UpdatedAt == 1800000000123456789 {
				foundPrecise = true
			}
		}
		if !foundPrecise {
			t.Fatalf("current backup lost precise UnixNano checkpoint value: %+v", rowSummary)
		}
		inspected, err := database.InspectBackup(currentPath)
		if err != nil {
			t.Fatal(err)
		}
		if inspected.SchemaLayout != "s-ui-21" || len(inspected.Tables) != 21 {
			t.Fatalf("inspected manifest = %+v", inspected)
		}

		// Mutate target to a recognizable old checkpoint watermark and marker.
		if err := db.Where("1 = 1").Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		stale := model.TrafficCheckpoint{Id: 100, Instance: "target-stale", LastBatchID: 1700000000777777777, LastDigest: checkpointDigest("9"), Status: model.TrafficCheckpointRetired, UpdatedAt: 1700000000777777777}
		if err := db.Create(&stale).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", 42).Update("remark", "target-before-current-restore").Error; err != nil {
			t.Fatal(err)
		}

		result, err := database.RestoreBackupConfirmed(currentPath, inspected)
		if err != nil {
			t.Fatalf("RestoreBackupConfirmed current: %v", err)
		}
		if result.Manifest.SchemaLayout != "s-ui-21" || result.SafetyBackup == "" {
			t.Fatalf("restore result = %+v", result)
		}
		assertTrafficCheckpoints(t, db, rows)
		assertCheckpointProbeSequence(t, db, 19)
		var staleCount int64
		db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "target-stale").Count(&staleCount)
		if staleCount != 0 {
			t.Fatal("current restore kept target stale checkpoint")
		}
		var restoredClient model.Client
		if err := db.Where("id = ?", 42).First(&restoredClient).Error; err != nil || restoredClient.Remark == "target-before-current-restore" {
			t.Fatalf("current restore did not replace client: %+v err=%v", restoredClient, err)
		}
		safetyManifest, err := database.InspectBackup(result.SafetyBackup)
		if err != nil || safetyManifest.SchemaLayout != "s-ui-21" || len(safetyManifest.Tables) != 21 {
			t.Fatalf("safety manifest = %+v err=%v", safetyManifest, err)
		}
		safetyRows, _ := checkpointBackupRows(t, result.SafetyBackup)
		if len(safetyRows) != 1 || safetyRows[0].Instance != "target-stale" || safetyRows[0].LastBatchID != 1700000000777777777 {
			t.Fatalf("safety backup checkpoint rows = %+v", safetyRows)
		}
		// Safety backup is itself restorable and brings back the old watermark.
		if _, err := database.RestoreBackupConfirmed(result.SafetyBackup, safetyManifest); err != nil {
			t.Fatalf("restore safety backup: %v", err)
		}
		assertTrafficCheckpoints(t, db, []model.TrafficCheckpoint{stale})

		// Restore current again for exclude/failure tests.
		if _, err := database.RestoreBackupConfirmed(currentPath, inspected); err != nil {
			t.Fatal(err)
		}
		assertTrafficCheckpoints(t, db, rows)

		// Exclusions: stats/changes independent; checkpoint included.
		if err := db.Create(&model.Stats{Resource: "user", Tag: "target-keep-stats", DateTime: 999, Direction: true, Traffic: 777}).Error; err != nil {
			t.Fatal(err)
		}
		excludeStatsPath, excludeStatsManifest := writeSuibakToFile(t, "stats")
		if excludeStatsManifest.SchemaLayout != "s-ui-21" || len(excludeStatsManifest.Tables) != 20 || len(excludeStatsManifest.Excluded) != 1 || excludeStatsManifest.Excluded[0] != "stats" {
			t.Fatalf("exclude stats manifest = %+v", excludeStatsManifest)
		}
		if !backupContainsTable(t, excludeStatsPath, "traffic_checkpoints") {
			t.Fatal("stats-excluded current backup missing checkpoint table")
		}
		if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "inst-retired").Update("last_batch_id", 123).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackupConfirmed(excludeStatsPath, &excludeStatsManifest); err != nil {
			t.Fatalf("restore exclude stats: %v", err)
		}
		assertTrafficCheckpoints(t, db, rows)
		var keptStats int64
		db.Model(&model.Stats{}).Where("tag = ?", "target-keep-stats").Count(&keptStats)
		if keptStats != 1 {
			t.Fatalf("excluded stats sentinel lost: %d", keptStats)
		}
		if err := db.Create(&model.Changes{DateTime: 888, Actor: "target-keep-change", Key: "clients", Action: "custom", Obj: json.RawMessage(`"keep"`)}).Error; err != nil {
			t.Fatal(err)
		}
		excludeChangesPath, excludeChangesManifest := writeSuibakToFile(t, "changes")
		if excludeChangesManifest.SchemaLayout != "s-ui-21" || len(excludeChangesManifest.Tables) != 20 || len(excludeChangesManifest.Excluded) != 1 || excludeChangesManifest.Excluded[0] != "changes" {
			t.Fatalf("exclude changes manifest = %+v", excludeChangesManifest)
		}
		if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "inst-retired").Update("last_batch_id", 456).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackupConfirmed(excludeChangesPath, &excludeChangesManifest); err != nil {
			t.Fatalf("restore exclude changes: %v", err)
		}
		assertTrafficCheckpoints(t, db, rows)
		var keptChange int64
		db.Model(&model.Changes{}).Where("actor = ?", "target-keep-change").Count(&keptChange)
		if keptChange != 1 {
			t.Fatalf("excluded changes sentinel lost: %d", keptChange)
		}

		// Writer/read consistency: excluding checkpoint or one coupled table is
		// refused; excluding the whole coupled group is accepted and preserves
		// the target's checkpoint on restore.
		for _, exclude := range []string{"traffic_checkpoints", "clients", "client_idempotencies", "client_usage"} {
			var buf bytes.Buffer
			if _, err := database.BuildBackup(&buf, exclude); err == nil || !strings.Contains(err.Error(), "refusing to mix") {
				t.Fatalf("BuildBackup exclude %q err=%v, want refusal", exclude, err)
			}
		}
		allCoupled := []string{"clients", "users", "settings", "tokens", "import_batches",
			"subscription_groups", "subscription_members", "subscription_relay_bindings",
			"client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies",
			"traffic_checkpoints"}
		var coupledBuf bytes.Buffer
		coupledManifest, err := database.BuildBackup(&coupledBuf, strings.Join(allCoupled, ","))
		if err != nil {
			t.Fatalf("BuildBackup all coupled excluded: %v", err)
		}
		if coupledManifest.SchemaLayout != "s-ui-21" || len(coupledManifest.Excluded) != len(allCoupled) {
			t.Fatalf("coupled manifest = %+v", coupledManifest)
		}
		coupledPath := filepath.Join(t.TempDir(), "coupled-21.suibak")
		if err := os.WriteFile(coupledPath, coupledBuf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "inst-retired").Update("last_batch_id", 789).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "inst-retired").Update("last_digest", checkpointDigest("d")).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.TrafficCheckpoint{Id: 300, Instance: "target-coupled-keep", LastBatchID: 912345678901234567, LastDigest: checkpointDigest("8"), UpdatedAt: 912345678901234567}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackupConfirmed(coupledPath, &coupledManifest); err != nil {
			t.Fatalf("restore all-coupled-excluded: %v", err)
		}
		var coupledKeep model.TrafficCheckpoint
		if err := db.Where("instance = ?", "target-coupled-keep").First(&coupledKeep).Error; err != nil || coupledKeep.LastBatchID != 912345678901234567 {
			t.Fatalf("coupled exclusion did not preserve target checkpoint: %+v err=%v", coupledKeep, err)
		}
		// Restore current rows for failure test.
		if _, err := database.RestoreBackupConfirmed(currentPath, inspected); err != nil {
			t.Fatal(err)
		}
		assertTrafficCheckpoints(t, db, rows)

		// Failure leaves target checkpoint and sequence unchanged and keeps a
		// valid safety backup.
		if err := db.Where("1 = 1").Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		failTarget := model.TrafficCheckpoint{Instance: "target-fail-keep", LastBatchID: 1700000000555555555, LastDigest: checkpointDigest("7"), Status: model.TrafficCheckpointRetired, UpdatedAt: 1700000000555555555}
		if err := db.Create(&failTarget).Error; err != nil {
			t.Fatal(err)
		}
		database.MigrationCommitHook = func() error { return errors.New("injected checkpoint restore failure") }
		failedResult, err := database.RestoreBackupConfirmed(currentPath, inspected)
		database.MigrationCommitHook = nil
		if err == nil || !strings.Contains(err.Error(), "injected checkpoint restore failure") {
			t.Fatalf("injected failure err=%v", err)
		}
		assertTrafficCheckpoints(t, db, []model.TrafficCheckpoint{failTarget})
		assertCheckpointProbeSequence(t, db, failTarget.Id)
		if failedResult.SafetyBackup == "" {
			t.Fatal("failed restore did not expose safety backup")
		}
		if _, err := os.Stat(failedResult.SafetyBackup); err != nil {
			t.Fatalf("failed restore safety backup missing: %v", err)
		}

		// Layout/table-set rejection matrix for traffic_checkpoints.
		all21 := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints")
		old20 := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies")
		unlabeled21 := filterBackup(t, currentPath, all21, nil, "")
		if _, err := database.InspectBackup(unlabeled21); err == nil || !strings.Contains(err.Error(), "unlabeled 21-table") {
			t.Fatalf("unlabeled 21 err=%v", err)
		}
		fakeCheckpoint := filterBackup(t, currentPath, old20, []string{"traffic_checkpoints"}, "")
		if _, err := database.InspectBackup(fakeCheckpoint); err == nil {
			t.Fatal("old 20-table package with excluded traffic_checkpoints accepted")
		}
		fakeCheckpointMarked := filterBackup(t, currentPath, old20, []string{"traffic_checkpoints"}, "s-ui-20")
		if _, err := database.InspectBackup(fakeCheckpointMarked); err == nil {
			t.Fatal("s-ui-20 package with excluded traffic_checkpoints accepted")
		}
		missingCheckpoint := rewriteManifest(t, currentPath, func(m map[string]any) {
			var tables []any
			for _, raw := range m["tables"].([]any) {
				row := raw.(map[string]any)
				if row["name"] == "traffic_checkpoints" {
					continue
				}
				tables = append(tables, row)
			}
			m["tables"] = tables
		})
		if _, err := database.InspectBackup(missingCheckpoint); err == nil || !strings.Contains(err.Error(), "missing tables") || !strings.Contains(err.Error(), "traffic_checkpoints") {
			t.Fatalf("s-ui-21 missing checkpoint err=%v", err)
		}
		excludeCheckpointOnly := filterBackup(t, currentPath, all21, []string{"traffic_checkpoints"}, "s-ui-21")
		if _, err := database.InspectBackup(excludeCheckpointOnly); err == nil || !strings.Contains(err.Error(), "refusing to mix") {
			t.Fatalf("s-ui-21 exclude checkpoint only err=%v", err)
		}
		excludeIdemIncludeCheckpoint := make([]string, 0, len(allCoupled)-1)
		for _, name := range allCoupled {
			if name != "traffic_checkpoints" {
				excludeIdemIncludeCheckpoint = append(excludeIdemIncludeCheckpoint, name)
			}
		}
		badCoupled := filterBackup(t, currentPath, all21, excludeIdemIncludeCheckpoint, "s-ui-21")
		if _, err := database.InspectBackup(badCoupled); err == nil || !strings.Contains(err.Error(), "refusing to mix") {
			t.Fatalf("s-ui-21 idempotency/coupled excluded but checkpoint included err=%v", err)
		}
		duplicateTable := rewriteManifest(t, currentPath, func(m map[string]any) {
			tables := m["tables"].([]any)
			for _, raw := range tables {
				if raw.(map[string]any)["name"] == "traffic_checkpoints" {
					m["tables"] = append(tables, map[string]any{"name": "traffic_checkpoints", "rows": 3})
					break
				}
			}
		})
		if _, err := database.InspectBackup(duplicateTable); err == nil || !strings.Contains(err.Error(), "twice") {
			t.Fatalf("duplicate checkpoint table err=%v", err)
		}
		unknownCol := writeCraftedBackupRaw(t, map[string]any{
			"schemaLayout": "s-ui-21",
			"tables": func() []map[string]any {
				var out []map[string]any
				for _, name := range all21 {
					rows := int64(0)
					if name == "traffic_checkpoints" {
						rows = 1
					}
					out = append(out, map[string]any{"name": name, "rows": rows})
				}
				return out
			}(),
		}, `{"table":"traffic_checkpoints","rows":[{"id":1,"instance":"x","last_batch_id":1,"last_digest":"`+checkpointDigest("a")+`","status":"active","updated_at":1,"evil":1}]}`+"\n")
		if _, err := database.InspectBackup(unknownCol); err == nil {
			t.Fatal("traffic_checkpoints unknown column accepted")
		}
		wrongType := writeCraftedBackupRaw(t, map[string]any{
			"schemaLayout": "s-ui-21",
			"tables": func() []map[string]any {
				var out []map[string]any
				for _, name := range all21 {
					rows := int64(0)
					if name == "traffic_checkpoints" {
						rows = 1
					}
					out = append(out, map[string]any{"name": name, "rows": rows})
				}
				return out
			}(),
		}, `{"table":"traffic_checkpoints","rows":[{"id":1,"instance":"x","last_batch_id":"bad","last_digest":"`+checkpointDigest("a")+`","status":"active","updated_at":1}]}`+"\n")
		if _, err := database.InspectBackup(wrongType); err == nil {
			t.Fatal("traffic_checkpoints wrong column type accepted")
		}
	})
}

func TestTrafficCheckpointLegacy20AndOldLayouts(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		// Deliberately populate only two of the legacy client's three inbounds
		// and no 02 markers: upgrading a layout-20 package must preserve this
		// exact phase-02 state instead of rerunning backfills.
		if err := db.Exec("DELETE FROM client_inbounds WHERE client_id = ?", 42).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 10, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: 12, Position: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: 42, TotalUp: 555, TotalDown: 666, BaseUp: 444, BaseDown: 333, OnlineAt: 1700000009, Cycle: 2}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientIdempotency{ActorId: 4, IdemKey: "old20-idem", RequestHash: "h20", Kind: "batch", Result: `{"clientId":42}`, CreatedAt: 1700000004}).Error; err != nil {
			t.Fatal(err)
		}
		currentPath, _ := writeSuibakToFile(t, "")
		old20Tables := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies")
		old20Marked := filterBackup(t, currentPath, old20Tables, nil, "s-ui-20")
		old20Manifest, err := database.InspectBackup(old20Marked)
		if err != nil {
			t.Fatalf("inspect old20 marked: %v", err)
		}
		if old20Manifest.SchemaLayout != "s-ui-20" || len(old20Manifest.Tables) != 20 {
			t.Fatalf("old20 marked manifest = %+v", old20Manifest)
		}
		staleUpper := model.TrafficCheckpoint{Id: 90, Instance: "target-old20-stale", LastBatchID: 1700000000999999999, LastDigest: checkpointDigest("6"), Status: model.TrafficCheckpointActive, UpdatedAt: 1700000000999999999}
		if err := db.Create(&staleUpper).Error; err != nil {
			t.Fatal(err)
		}
		result, err := database.RestoreBackupConfirmed(old20Marked, old20Manifest)
		if err != nil {
			t.Fatalf("restore s-ui-20 marked: %v", err)
		}
		if result.Manifest.SchemaLayout != "s-ui-21" || len(result.Manifest.Tables) != 21 || len(result.Manifest.Excluded) != 0 {
			t.Fatalf("normalized old20 result = %+v", result.Manifest)
		}
		var cpCount int64
		db.Model(&model.TrafficCheckpoint{}).Count(&cpCount)
		if cpCount != 0 {
			t.Fatalf("old20 restore did not clear target checkpoint: %d", cpCount)
		}
		var rels []model.ClientInbound
		if err := db.Where("client_id = ?", 42).Order("position ASC").Find(&rels).Error; err != nil {
			t.Fatal(err)
		}
		if len(rels) != 2 || rels[0].InboundId != 10 || rels[1].InboundId != 12 {
			t.Fatalf("old20 restore reran 02 relation backfill: %+v", rels)
		}
		var usage model.ClientUsage
		if err := db.Where("client_id = ?", 42).First(&usage).Error; err != nil || usage.TotalUp != 555 || usage.TotalDown != 666 || usage.Cycle != 2 {
			t.Fatalf("old20 restore changed phase-02 usage: %+v err=%v", usage, err)
		}
		var idem model.ClientIdempotency
		if err := db.Where("idem_key = ?", "old20-idem").First(&idem).Error; err != nil || idem.ActorId != 4 || idem.CreatedAt != 1700000004 {
			t.Fatalf("old20 restore changed idempotency: %+v err=%v", idem, err)
		}
		var markers int64
		db.Model(&model.Setting{}).Where("key LIKE ?", "migration_02%").Count(&markers)
		if markers != 0 {
			t.Fatalf("old20 restore reran 02 migration markers: %d", markers)
		}

		// Unlabeled complete old20 package keeps old rules and clears target
		// checkpoint when backed-up business rows are restored.
		old20Unlabeled := filterBackup(t, currentPath, old20Tables, nil, "")
		old20UnlabeledManifest, err := database.InspectBackup(old20Unlabeled)
		if err != nil {
			t.Fatalf("inspect unlabeled old20: %v", err)
		}
		if old20UnlabeledManifest.SchemaLayout != "" || len(old20UnlabeledManifest.Tables) != 20 {
			t.Fatalf("unlabeled old20 manifest = %+v", old20UnlabeledManifest)
		}
		if err := db.Create(&staleUpper).Error; err != nil {
			t.Fatal(err)
		}
		result, err = database.RestoreBackupConfirmed(old20Unlabeled, old20UnlabeledManifest)
		if err != nil {
			t.Fatalf("restore unlabeled old20: %v", err)
		}
		if result.Manifest.SchemaLayout != "s-ui-21" {
			t.Fatalf("unlabeled old20 result layout=%q", result.Manifest.SchemaLayout)
		}
		db.Model(&model.TrafficCheckpoint{}).Count(&cpCount)
		if cpCount != 0 {
			t.Fatalf("unlabeled old20 restore did not clear target checkpoint: %d", cpCount)
		}
		// Cleanup for coupled-excluded restore.
		if err := db.Where("key LIKE ?", "migration_02%").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		// Marked s-ui-20 with all coupled customer/admin state excluded: target
		// checkpoint must be preserved together with the target state.
		coupledExcluded := []string{"clients", "users", "settings", "tokens", "import_batches",
			"subscription_groups", "subscription_members", "subscription_relay_bindings",
			"client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies"}
		old20Coupled := filterBackup(t, currentPath, old20Tables, coupledExcluded, "s-ui-20")
		old20CoupledManifest, err := database.InspectBackup(old20Coupled)
		if err != nil {
			t.Fatalf("inspect coupled old20: %v", err)
		}
		keepTarget := model.TrafficCheckpoint{Id: 130, Instance: "target-coupled-old20", LastBatchID: 1700000000888888888, LastDigest: checkpointDigest("5"), Status: model.TrafficCheckpointRetired, UpdatedAt: 1700000000888888888}
		if err := db.Where("1 = 1").Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&keepTarget).Error; err != nil {
			t.Fatal(err)
		}
		result, err = database.RestoreBackupConfirmed(old20Coupled, old20CoupledManifest)
		if err != nil {
			t.Fatalf("restore coupled old20: %v", err)
		}
		assertTrafficCheckpoints(t, db, []model.TrafficCheckpoint{keepTarget})
		var excludedCheckpoint bool
		for _, name := range result.Manifest.Excluded {
			if name == "traffic_checkpoints" {
				excludedCheckpoint = true
			}
		}
		if !excludedCheckpoint {
			t.Fatalf("coupled old20 normalized manifest did not exclude checkpoint: %+v", result.Manifest)
		}

		// Old20 marker exclusion consistency rejects mixed coupling, and fake
		// checkpoint exclusion is rejected.
		for _, tc := range []struct {
			name     string
			excluded []string
			layout   string
		}{
			{"marked-clients-excluded", []string{"clients"}, "s-ui-20"},
			{"marked-idempotency-excluded", []string{"client_idempotencies"}, "s-ui-20"},
			{"marked-checkpoint-fake", []string{"traffic_checkpoints"}, "s-ui-20"},
			{"unlabeled-checkpoint-fake", []string{"traffic_checkpoints"}, ""},
		} {
			bad := filterBackup(t, currentPath, old20Tables, tc.excluded, tc.layout)
			if _, err := database.InspectBackup(bad); err == nil {
				t.Fatalf("%s unexpectedly accepted", tc.name)
			}
		}

		// Legacy 16-19 still upgrade existing 02 data but clear target checkpoints.
		legacy16 := filterBackup(t, currentPath, layout16Tables, nil, "")
		legacy16Manifest, err := database.InspectBackup(legacy16)
		if err != nil {
			t.Fatal(err)
		}
		staleLegacy := model.TrafficCheckpoint{Id: 150, Instance: "target-legacy16-stale", LastBatchID: 1700000000444444444, LastDigest: checkpointDigest("4"), UpdatedAt: 1700000000444444444}
		if err := db.Where("1 = 1").Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&staleLegacy).Error; err != nil {
			t.Fatal(err)
		}
		result, err = database.RestoreBackupConfirmed(legacy16, legacy16Manifest)
		if err != nil {
			t.Fatalf("restore legacy16 with checkpoint target: %v", err)
		}
		if result.Manifest.SchemaLayout != "s-ui-21" {
			t.Fatalf("legacy16 normalized layout=%q", result.Manifest.SchemaLayout)
		}
		db.Model(&model.TrafficCheckpoint{}).Count(&cpCount)
		if cpCount != 0 {
			t.Fatalf("legacy16 restore did not clear target checkpoint: %d", cpCount)
		}
		verifyFixtureClientState(t, db, false)

		// Failure during an old20 normalized restore keeps checkpoint and
		// sequence intact.
		failKeep := model.TrafficCheckpoint{Instance: "target-old20-fail-keep", LastBatchID: 1700000000444444444, LastDigest: checkpointDigest("4"), UpdatedAt: 1700000000444444444}
		if err := db.Create(&failKeep).Error; err != nil {
			t.Fatal(err)
		}
		database.MigrationCommitHook = func() error { return errors.New("injected old20 failure") }
		_, err = database.RestoreBackupConfirmed(old20Marked, old20Manifest)
		database.MigrationCommitHook = nil
		if err == nil || !strings.Contains(err.Error(), "injected old20 failure") {
			t.Fatalf("old20 injected failure err=%v", err)
		}
		assertTrafficCheckpoints(t, db, []model.TrafficCheckpoint{failKeep})
		assertCheckpointProbeSequence(t, db, failKeep.Id)

		// Migrating an s-ui-20 backup must also add the layout-21 checkpoint
		// table without rerunning 02 business backfills (source had no 02
		// markers, only two relations, and custom usage).
		_, targetPath := newTargetSQLitePath(t)
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: old20Marked},
			Target:   database.MigrationTarget{Type: "sqlite", Path: targetPath},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if pre.SourceKind != "suibak" || !res.Verified {
			t.Fatalf("old20 migration pre=%+v res=%+v", pre, res)
		}
		migrated, err := gorm.Open(sqlite.Open(targetPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		var migratedRels []model.ClientInbound
		if err := migrated.Where("client_id = ?", 42).Order("position ASC").Find(&migratedRels).Error; err != nil {
			t.Fatal(err)
		}
		if len(migratedRels) != 2 || migratedRels[0].InboundId != 10 || migratedRels[1].InboundId != 12 {
			t.Fatalf("old20 migration reran 02 backfill: %+v", migratedRels)
		}
		var migratedUsage model.ClientUsage
		if err := migrated.Where("client_id = ?", 42).First(&migratedUsage).Error; err != nil || migratedUsage.TotalUp != 555 || migratedUsage.TotalDown != 666 {
			t.Fatalf("old20 migration changed usage: %+v err=%v", migratedUsage, err)
		}
		var migratedIdem model.ClientIdempotency
		if err := migrated.Where("idem_key = ?", "old20-idem").First(&migratedIdem).Error; err != nil || migratedIdem.ActorId != 4 {
			t.Fatalf("old20 migration changed idempotency: %+v err=%v", migratedIdem, err)
		}
		var migratedMarkers, migratedCP int64
		migrated.Model(&model.Setting{}).Where("key LIKE ?", "migration_02%").Count(&migratedMarkers)
		migrated.Model(&model.TrafficCheckpoint{}).Count(&migratedCP)
		if migratedMarkers != 0 || migratedCP != 0 {
			t.Fatalf("old20 migration markers=%d checkpoint=%d, want 0/0", migratedMarkers, migratedCP)
		}
		closeGormTest(migrated)
	})
}

func TestTrafficCheckpointLargeNonContiguousBackupRestore(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		rows := make([]model.TrafficCheckpoint, 0, 505)
		for i := 0; i < 505; i++ {
			row := model.TrafficCheckpoint{Id: uint(1000 + i*7), Instance: fmt.Sprintf("inst-large-%03d", i)}
			if i > 0 {
				row.LastBatchID = 1700000000000000000 + uint64(i)
				row.LastDigest = fmt.Sprintf("%064x", i+1)
				row.UpdatedAt = 1700000000000000000 + int64(i)
			}
			if i%2 == 1 {
				row.Status = model.TrafficCheckpointRetired
			} else {
				row.Status = model.TrafficCheckpointActive
			}
			rows = append(rows, row)
		}
		if err := db.CreateInBatches(&rows, 200).Error; err != nil {
			t.Fatalf("seed large checkpoints: %v", err)
		}
		backupPath, manifest := writeSuibakToFile(t, "")
		if manifest.SchemaLayout != "s-ui-21" || len(manifest.Tables) != 21 {
			t.Fatalf("large manifest = %+v", manifest)
		}
		backupRows, _ := checkpointBackupRows(t, backupPath)
		if len(backupRows) != 505 {
			t.Fatalf("large backup checkpoint rows = %d, want 505", len(backupRows))
		}
		if err := db.Where("1 = 1").Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.TrafficCheckpoint{Id: 9999, Instance: "target-large-stale", LastBatchID: 1, LastDigest: checkpointDigest("9")}).Error; err != nil {
			t.Fatal(err)
		}
		inspected, err := database.InspectBackup(backupPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackupConfirmed(backupPath, inspected); err != nil {
			t.Fatalf("restore large noncontiguous checkpoints: %v", err)
		}
		assertTrafficCheckpoints(t, db, rows)
		assertCheckpointProbeSequence(t, db, 4528)
		if mustDBType(t) == config.DBSQLite {
			// The legacy raw SQLite export uses copyRows over schema() and must
			// carry >500 non-contiguous checkpoint rows without truncation.
			contents, err := database.GetDb("")
			if err != nil {
				t.Fatalf("GetDb raw sqlite backup: %v", err)
			}
			rawPath := filepath.Join(t.TempDir(), "raw-backup.db")
			if err := os.WriteFile(rawPath, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			rawDB, err := gorm.Open(sqlite.Open(rawPath), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			assertTrafficCheckpoints(t, rawDB, rows)
			closeGormTest(rawDB)
		}
	})
}

func TestTrafficCheckpointBackupMigrationBothDirectionsAndSafety(t *testing.T) {
	// Build a SQLite current-21 source with checkpoints and an excluded-stats
	// backup, then migrate in both directions.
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
	if err := database.GetDB().Create(&model.ClientUsage{ClientId: 42, TotalUp: 117, TotalDown: 223, BaseUp: 100, BaseDown: 200, OnlineAt: 1700000001}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.Setting{}).Where("key = ?", "version").Update("value", config.GetVersion()).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Where("key = ?", "version").FirstOrCreate(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
		t.Fatal(err)
	}
	rows := insertCheckpointFixtures(t, database.GetDB())
	sourceSQLite := config.GetDBPath()
	statsBackup, statsManifest := writeSuibakToFile(t, "stats")
	if statsManifest.SchemaLayout != "s-ui-21" || len(statsManifest.Tables) != 20 || len(statsManifest.Excluded) != 1 {
		t.Fatalf("source stats backup = %+v", statsManifest)
	}
	fullBackup, _ := writeSuibakToFile(t, "")
	closeGlobalIfOpen()

	t.Run("sqlite-to-pg-empty", func(t *testing.T) {
		pgDSN := newTestPostgres(t)
		t.Setenv("SUI_DB_FOLDER", srcDir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "sqlite", Path: sourceSQLite},
			Target:   database.MigrationTarget{Type: "postgres", DSN: pgDSN},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if pre.SourceKind != "sqlite-db" || pre.Tables["traffic_checkpoints"] != 3 || !res.Verified {
			t.Fatalf("sqlite->pg pre=%+v res=%+v", pre, res)
		}
		target, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		defer closeGormTest(target)
		assertTrafficCheckpoints(t, target, rows)
		assertCheckpointProbeSequence(t, target, 19)
		var clients int64
		target.Model(&model.Client{}).Where("id = ?", 42).Count(&clients)
		if clients != 1 {
			t.Fatalf("sqlite->pg missing client 42: %d", clients)
		}
	})

	t.Run("pg-to-sqlite-empty", func(t *testing.T) {
		sourceDSN := newTestPostgres(t)
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", sourceDSN)
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		seedLegacySourceData(t, database.GetDB(), false)
		if err := database.GetDB().Create(&model.ClientUsage{ClientId: 42, TotalUp: 117, TotalDown: 223, BaseUp: 100, BaseDown: 200, OnlineAt: 1700000001}).Error; err != nil {
			t.Fatal(err)
		}
		insertCheckpointFixtures(t, database.GetDB())
		closeGlobalIfOpen()
		dir, targetPath := newTargetSQLitePath(t)
		// Source is postgres, target sqlite is not the active configured path.
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "postgres", DSN: sourceDSN},
			Target:   database.MigrationTarget{Type: "sqlite", Path: targetPath},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if pre.SourceKind != "postgres" || pre.Tables["traffic_checkpoints"] != 3 || !res.Verified {
			t.Fatalf("pg->sqlite pre=%+v res=%+v", pre, res)
		}
		target := reopenSQLiteTarget(t, dir, targetPath)
		defer closeGormTest(target)
		assertTrafficCheckpoints(t, target, rows)
		assertCheckpointProbeSequence(t, target, 19)
	})

	t.Run("backup-to-empty-sqlite-and-pg", func(t *testing.T) {
		pgDSN := newTestPostgres(t)
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		_, targetPath := newTargetSQLitePath(t)
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: fullBackup},
			Target:   database.MigrationTarget{Type: "sqlite", Path: targetPath},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if pre.SourceKind != "suibak" || pre.Tables["traffic_checkpoints"] != 3 || !res.Verified {
			t.Fatalf("backup->sqlite pre=%+v res=%+v", pre, res)
		}
		dir := filepath.Dir(targetPath)
		target := reopenSQLiteTarget(t, dir, targetPath)
		assertTrafficCheckpoints(t, target, rows)
		assertCheckpointProbeSequence(t, target, 19)
		closeGormTest(target)
		opts2 := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: fullBackup},
			Target:   database.MigrationTarget{Type: "postgres", DSN: pgDSN},
			StateDir: privateStateDir(t),
		}
		pre, res = runMigrationOK(t, opts2)
		if pre.SourceKind != "suibak" || pre.Tables["traffic_checkpoints"] != 3 || !res.Verified {
			t.Fatalf("backup->pg pre=%+v res=%+v", pre, res)
		}
		targetPG, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		defer closeGormTest(targetPG)
		assertTrafficCheckpoints(t, targetPG, rows)
		assertCheckpointProbeSequence(t, targetPG, 19)
	})

	t.Run("existing-target-old-watermark-overwritten-and-safety-backed-up", func(t *testing.T) {
		t.Run("sqlite", func(t *testing.T) {
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			closeGlobalIfOpen()
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal(err)
			}
			targetDB := database.GetDB()
			stale := model.TrafficCheckpoint{Id: 77, Instance: "existing-sqlite-watermark", LastBatchID: 1700000000666666666, LastDigest: checkpointDigest("3"), Status: model.TrafficCheckpointRetired, UpdatedAt: 1700000000666666666}
			if err := targetDB.Create(&stale).Error; err != nil {
				t.Fatal(err)
			}
			if err := targetDB.Create(&model.Stats{Resource: "user", Tag: "existing-sqlite-stat-sentinel", DateTime: 1000, Direction: true, Traffic: 888}).Error; err != nil {
				t.Fatal(err)
			}
			targetPath := config.GetDBPath()
			closeGlobalIfOpen()
			// Make target not the configured active SQLite DB during migration.
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			opts := database.MigrationOptions{
				Source:   database.MigrationSource{Type: "backup", Path: statsBackup},
				Target:   database.MigrationTarget{Type: "sqlite", Path: targetPath},
				StateDir: privateStateDir(t),
			}
			pre, res := runMigrationOK(t, opts)
			if len(pre.Excluded) != 1 || pre.Excluded[0] != "stats" || !res.Verified || res.SafetyBackup == "" {
				t.Fatalf("existing sqlite migration pre=%+v res=%+v", pre, res)
			}
			check, err := gorm.Open(sqlite.Open(targetPath), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			defer closeGormTest(check)
			assertTrafficCheckpoints(t, check, rows)
			var stats int64
			check.Model(&model.Stats{}).Where("tag = ?", "existing-sqlite-stat-sentinel").Count(&stats)
			if stats != 1 {
				t.Fatalf("existing sqlite excluded stats sentinel = %d", stats)
			}
			safetyManifest, err := database.InspectBackup(res.SafetyBackup)
			if err != nil || safetyManifest.SchemaLayout != "s-ui-21" {
				t.Fatalf("existing sqlite safety manifest = %+v err=%v", safetyManifest, err)
			}
			safetyRows, _ := checkpointBackupRows(t, res.SafetyBackup)
			if len(safetyRows) != 1 || safetyRows[0].Instance != stale.Instance || safetyRows[0].LastBatchID != stale.LastBatchID {
				t.Fatalf("existing sqlite safety checkpoint rows = %+v", safetyRows)
			}
		})
		t.Run("postgres", func(t *testing.T) {
			targetDSN := newTestPostgres(t)
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			t.Setenv("SUI_DB_TYPE", config.DBPostgres)
			t.Setenv("SUI_DB_DSN", targetDSN)
			closeGlobalIfOpen()
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal(err)
			}
			targetDB := database.GetDB()
			stale := model.TrafficCheckpoint{Id: 77, Instance: "existing-pg-watermark", LastBatchID: 1700000000666666666, LastDigest: checkpointDigest("3"), Status: model.TrafficCheckpointRetired, UpdatedAt: 1700000000666666666}
			if err := targetDB.Create(&stale).Error; err != nil {
				t.Fatal(err)
			}
			if err := targetDB.Create(&model.Stats{Resource: "user", Tag: "existing-pg-stat-sentinel", DateTime: 1000, Direction: true, Traffic: 888}).Error; err != nil {
				t.Fatal(err)
			}
			closeGlobalIfOpen()
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			opts := database.MigrationOptions{
				Source:   database.MigrationSource{Type: "backup", Path: statsBackup},
				Target:   database.MigrationTarget{Type: "postgres", DSN: targetDSN},
				StateDir: privateStateDir(t),
			}
			pre, res := runMigrationOK(t, opts)
			if len(pre.Excluded) != 1 || pre.Excluded[0] != "stats" || !res.Verified || res.SafetyBackup == "" {
				t.Fatalf("existing pg migration pre=%+v res=%+v", pre, res)
			}
			targetPG, err := gorm.Open(postgres.Open(targetDSN), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			defer closeGormTest(targetPG)
			assertTrafficCheckpoints(t, targetPG, rows)
			var stats int64
			targetPG.Model(&model.Stats{}).Where("tag = ?", "existing-pg-stat-sentinel").Count(&stats)
			if stats != 1 {
				t.Fatalf("existing pg excluded stats sentinel = %d", stats)
			}
			safetyManifest, err := database.InspectBackup(res.SafetyBackup)
			if err != nil || safetyManifest.SchemaLayout != "s-ui-21" {
				t.Fatalf("existing pg safety manifest = %+v err=%v", safetyManifest, err)
			}
			safetyRows, _ := checkpointBackupRows(t, res.SafetyBackup)
			if len(safetyRows) != 1 || safetyRows[0].Instance != stale.Instance || safetyRows[0].LastBatchID != stale.LastBatchID {
				t.Fatalf("existing pg safety checkpoint rows = %+v", safetyRows)
			}
		})
	})
}

func TestTrafficCheckpointV5Fixtures(t *testing.T) {
	fixtureDir := os.Getenv("SUI_SCHEMA_FIXTURE_DIR")
	if fixtureDir == "" {
		t.Skip("SUI_SCHEMA_FIXTURE_DIR is not set")
	}
	prepare := func(t *testing.T, name, sha string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != sha {
			t.Fatalf("%s SHA256=%s, want %s", name, got, sha)
		}
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	setupTarget := func(t *testing.T) *gorm.DB {
		t.Helper()
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		return database.GetDB()
	}
	verifyV5Base := func(t *testing.T, db *gorm.DB) {
		t.Helper()
		verifyFixtureClientState(t, db, false)
		var idem model.ClientIdempotency
		if err := db.Where("idem_key = ?", v5FixtureIdemKey).First(&idem).Error; err != nil {
			t.Fatalf("v5 fixture idempotency missing: %v", err)
		}
		want := model.ClientIdempotency{Id: 1, ActorId: 1, IdemKey: v5FixtureIdemKey, RequestHash: "fixture-hash-v5-001", Kind: "batch", Result: `{"clientId":42,"fixture":"v5"}`, CreatedAt: 1700000002}
		if idem != want {
			t.Fatalf("v5 fixture idempotency = %+v, want %+v", idem, want)
		}
	}
	t.Run("sqlite-full", func(t *testing.T) {
		fixture := prepare(t, "s-ui-20-full.suibak", v5FixtureFullSHA)
		db := setupTarget(t)
		manifest, err := database.InspectBackup(fixture)
		if err != nil || manifest.SchemaLayout != "s-ui-20" || len(manifest.Tables) != 20 {
			t.Fatalf("v5 full manifest = %+v err=%v", manifest, err)
		}
		stale := model.TrafficCheckpoint{Id: 41, Instance: "v5-full-target-stale", LastBatchID: 1700000000111111111, LastDigest: checkpointDigest("2"), UpdatedAt: 1700000000111111111}
		if err := db.Create(&stale).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Stats{Resource: "user", Tag: "v5-target-stats-stale", DateTime: 100, Direction: true, Traffic: 5}).Error; err != nil {
			t.Fatal(err)
		}
		result, err := database.RestoreBackupConfirmed(fixture, manifest)
		if err != nil {
			t.Fatalf("restore v5 full: %v", err)
		}
		if result.Manifest.SchemaLayout != "s-ui-21" || len(result.Manifest.Tables) != 21 {
			t.Fatalf("v5 full normalized manifest = %+v", result.Manifest)
		}
		verifyV5Base(t, db)
		var cp int64
		db.Model(&model.TrafficCheckpoint{}).Count(&cp)
		if cp != 0 {
			t.Fatalf("v5 full old20 restore kept target checkpoint: %d", cp)
		}
		var stats []model.Stats
		if err := db.Order("id ASC").Find(&stats).Error; err != nil {
			t.Fatal(err)
		}
		if len(stats) != 2 || stats[0].Tag != "fixture" || stats[1].Tag != "v5-fixture-marker" {
			t.Fatalf("v5 full stats = %+v", stats)
		}
		var staleStats int64
		db.Model(&model.Stats{}).Where("tag = ?", "v5-target-stats-stale").Count(&staleStats)
		if staleStats != 0 {
			t.Fatal("v5 full included stats kept target stale stats")
		}
		// Old20 overwrote business with an empty checkpoint table: the stale
		// target max ID is gone and the restored empty table restarts at 1.
		probe := &model.TrafficCheckpoint{Instance: "v5-full-probe", LastBatchID: 1, LastDigest: checkpointDigest("a"), UpdatedAt: 1}
		if err := db.Create(probe).Error; err != nil {
			t.Fatal(err)
		}
		if probe.Id != 1 {
			t.Fatalf("old20 restore checkpoint sequence = %d, want 1 after clearing stale target max", probe.Id)
		}
		if err := db.Delete(probe).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
	})
	t.Run("sqlite-no-stats-sentinel-preserved", func(t *testing.T) {
		fixture := prepare(t, "s-ui-20-no-stats.suibak", v5FixtureNoStatsSHA)
		db := setupTarget(t)
		manifest, err := database.InspectBackup(fixture)
		if err != nil || manifest.SchemaLayout != "s-ui-20" || len(manifest.Tables) != 19 || len(manifest.Excluded) != 1 || manifest.Excluded[0] != "stats" {
			t.Fatalf("v5 no-stats manifest = %+v err=%v", manifest, err)
		}
		if err := db.Create(&model.TrafficCheckpoint{Id: 42, Instance: "v5-nostats-target-stale", LastBatchID: 1700000000222222222, LastDigest: checkpointDigest("1")}).Error; err != nil {
			t.Fatal(err)
		}
		sentinel := model.Stats{Id: 77, Resource: "user", Tag: "v5-target-keep-stats", DateTime: 1234, Direction: true, Traffic: 999}
		if err := db.Create(&sentinel).Error; err != nil {
			t.Fatal(err)
		}
		result, err := database.RestoreBackupConfirmed(fixture, manifest)
		if err != nil {
			t.Fatalf("restore v5 no-stats: %v", err)
		}
		if result.Manifest.SchemaLayout != "s-ui-21" || len(result.Manifest.Excluded) != 1 || result.Manifest.Excluded[0] != "stats" {
			t.Fatalf("v5 no-stats normalized manifest = %+v", result.Manifest)
		}
		verifyV5Base(t, db)
		var cp int64
		db.Model(&model.TrafficCheckpoint{}).Count(&cp)
		if cp != 0 {
			t.Fatalf("v5 no-stats old20 restore kept target checkpoint: %d", cp)
		}
		var stats []model.Stats
		if err := db.Find(&stats).Error; err != nil {
			t.Fatal(err)
		}
		if len(stats) != 1 || stats[0].Id != 77 || stats[0].Tag != "v5-target-keep-stats" || stats[0].Traffic != 999 {
			t.Fatalf("v5 no-stats did not preserve target sentinel stats: %+v", stats)
		}
		closeGlobalIfOpen()
	})
	t.Run("pg-existing-target-migration-no-stats", func(t *testing.T) {
		if os.Getenv("SUI_TEST_PG_DSN") == "" {
			t.Skip("SUI_TEST_PG_DSN is not set")
		}
		fixture := prepare(t, "s-ui-20-no-stats.suibak", v5FixtureNoStatsSHA)
		pgDSN := newTestPostgres(t)
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", pgDSN)
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		targetDB := database.GetDB()
		if err := targetDB.Create(&model.TrafficCheckpoint{Id: 51, Instance: "v5-pg-target-stale", LastBatchID: 1700000000333333333, LastDigest: checkpointDigest("0")}).Error; err != nil {
			t.Fatal(err)
		}
		if err := targetDB.Create(&model.Stats{Resource: "user", Tag: "v5-pg-target-keep-stats", DateTime: 1234, Direction: true, Traffic: 777}).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "backup", Path: fixture},
			Target:   database.MigrationTarget{Type: "postgres", DSN: pgDSN},
			StateDir: privateStateDir(t),
		}
		pre, res := runMigrationOK(t, opts)
		if len(pre.Excluded) != 1 || pre.Excluded[0] != "stats" || !res.Verified {
			t.Fatalf("v5 pg migration pre=%+v res=%+v", pre, res)
		}
		targetPG, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		defer closeGormTest(targetPG)
		verifyV5Base(t, targetPG)
		var cp, keptStats int64
		targetPG.Model(&model.TrafficCheckpoint{}).Count(&cp)
		targetPG.Model(&model.Stats{}).Where("tag = ?", "v5-pg-target-keep-stats").Count(&keptStats)
		if cp != 0 || keptStats != 1 {
			t.Fatalf("v5 pg migration checkpoint=%d sentinelStats=%d, want 0/1", cp, keptStats)
		}
	})
}
