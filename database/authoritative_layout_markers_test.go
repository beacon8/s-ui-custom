package database_test

import (
	"encoding/json"
	"fmt"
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

const (
	authMarkerKeyA = "migration_02a_client_inbounds"
	authMarkerKeyB = "migration_02b_client_egress_bindings"
	authMarkerKeyC = "migration_02c_client_usage"
)

var authOld20Tables = layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies")
var authCurrent21Tables = layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints")

var authCoupledOld20 = []string{
	"clients", "users", "settings", "tokens", "import_batches",
	"subscription_groups", "subscription_members", "subscription_relay_bindings",
	"client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies",
}

func authMarkerValue(layout string) string { return "authoritative_layout=" + layout }

func resetAuthoritativeTestTarget(t *testing.T) *gorm.DB {
	t.Helper()
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	if strings.EqualFold(os.Getenv("SUI_DB_TYPE"), config.DBPostgres) {
		t.Setenv("SUI_DB_DSN", newTestPostgres(t))
	} else {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("reset authoritative test target InitDB: %v", err)
	}
	return database.GetDB()
}

func insertAuthoritativeJoins(t *testing.T, db *gorm.DB, order []uint) {
	t.Helper()
	if err := db.Where("client_id = ?", 42).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	for pos, inboundID := range order {
		if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: inboundID, Position: pos}).Error; err != nil {
			t.Fatalf("insert relation %d/%d: %v", inboundID, pos, err)
		}
	}
}

func seedAuthoritativeBusiness(t *testing.T, db *gorm.DB, order []uint, markers map[string]string) {
	t.Helper()
	seedLegacySourceData(t, db, false)
	insertAuthoritativeJoins(t, db, order)
	if err := db.Create(&model.ClientUsage{ClientId: 42, TotalUp: 555, TotalDown: 666, BaseUp: 444, BaseDown: 333, OnlineAt: 1700000009, Cycle: 3}).Error; err != nil {
		t.Fatalf("seed authoritative usage: %v", err)
	}
	if err := db.Create(&model.ClientEgressBinding{ClientId: 42, OutboundId: 28, CreatedAt: 77}).Error; err != nil {
		t.Fatalf("seed authoritative binding: %v", err)
	}
	if err := db.Create(&model.ClientIdempotency{ActorId: 4, IdemKey: "old20-idem", RequestHash: "h20", Kind: "batch", Result: `{"clientId":42}`, CreatedAt: 1700000004}).Error; err != nil {
		t.Fatalf("seed authoritative idempotency: %v", err)
	}
	if err := db.Where("key LIKE ?", "migration_02%").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	for key, value := range markers {
		if err := db.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
			t.Fatalf("seed marker %s: %v", key, err)
		}
	}
}

func buildAuthoritativeCurrentBackup(t *testing.T, order []uint, markers map[string]string, exclude string, withCheckpoint bool) (string, database.BackupManifest, []model.TrafficCheckpoint) {
	t.Helper()
	db := resetAuthoritativeTestTarget(t)
	seedAuthoritativeBusiness(t, db, order, markers)
	var cps []model.TrafficCheckpoint
	if withCheckpoint {
		cps = insertCheckpointFixtures(t, db)
	}
	path, manifest := writeSuibakToFile(t, exclude)
	closeGlobalIfOpen()
	return path, manifest, cps
}

func buildAuthoritativeSQLitePackage(t *testing.T, order []uint, markers map[string]string, exclude string, withCheckpoint bool) (string, database.BackupManifest, []model.TrafficCheckpoint) {
	t.Helper()
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB isolated sqlite source: %v", err)
	}
	db := database.GetDB()
	seedAuthoritativeBusiness(t, db, order, markers)
	var cps []model.TrafficCheckpoint
	if withCheckpoint {
		cps = insertCheckpointFixtures(t, db)
	}
	path, manifest := writeSuibakToFile(t, exclude)
	closeGlobalIfOpen()
	return path, manifest, cps
}

func verifyAuthoritativeBusiness(t *testing.T, db *gorm.DB, order []uint) {
	t.Helper()
	var clients int64
	db.Model(&model.Client{}).Where("id = ? AND name = ?", 42, "fixture").Count(&clients)
	if clients != 1 {
		t.Fatalf("authoritative client 42 missing: %d", clients)
	}
	var rels []model.ClientInbound
	if err := db.Where("client_id = ?", 42).Order("position ASC").Find(&rels).Error; err != nil {
		t.Fatal(err)
	}
	if len(rels) != len(order) {
		t.Fatalf("authoritative client_inbounds = %+v, want order %v", rels, order)
	}
	for i, inboundID := range order {
		if rels[i].ClientId != 42 || rels[i].InboundId != inboundID || rels[i].Position != i {
			t.Fatalf("authoritative relation[%d] = %+v, want inbound=%d pos=%d", i, rels[i], inboundID, i)
		}
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", 42).First(&usage).Error; err != nil {
		t.Fatalf("authoritative usage missing: %v", err)
	}
	if usage.TotalUp != 555 || usage.TotalDown != 666 || usage.BaseUp != 444 || usage.BaseDown != 333 || usage.OnlineAt != 1700000009 || usage.Cycle != 3 {
		t.Fatalf("authoritative usage changed: %+v", usage)
	}
	var bindings []model.ClientEgressBinding
	if err := db.Order("client_id ASC").Find(&bindings).Error; err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings[0].ClientId != 42 || bindings[0].OutboundId != 28 || bindings[0].CreatedAt != 77 {
		t.Fatalf("authoritative binding changed: %+v", bindings)
	}
	var idem model.ClientIdempotency
	if err := db.Where("idem_key = ?", "old20-idem").First(&idem).Error; err != nil {
		t.Fatalf("authoritative idempotency missing: %v", err)
	}
	if idem.ActorId != 4 || idem.RequestHash != "h20" || idem.Kind != "batch" || idem.Result != `{"clientId":42}` || idem.CreatedAt != 1700000004 {
		t.Fatalf("authoritative idempotency changed: %+v", idem)
	}
	var cfg model.Setting
	if err := db.Where("key = ?", "config").First(&cfg).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg.Value, `"auth_user"`) || !strings.Contains(cfg.Value, `"out-fixture"`) || !strings.Contains(cfg.Value, `"final"`) {
		t.Fatalf("manual route config changed: %s", cfg.Value)
	}
	// Marker insertion must leave the settings auto-increment sequence usable.
	var maxSettingID uint
	if err := db.Model(&model.Setting{}).Select("COALESCE(MAX(id),0)").Scan(&maxSettingID).Error; err != nil {
		t.Fatal(err)
	}
	probe := &model.Setting{Key: "auth-seq-probe", Value: "probe"}
	if err := db.Create(probe).Error; err != nil {
		t.Fatalf("settings sequence unusable after marker insertion: %v", err)
	}
	if probe.Id <= maxSettingID {
		t.Fatalf("settings sequence regressed: probe id=%d max=%d", probe.Id, maxSettingID)
	}
	if err := db.Delete(probe).Error; err != nil {
		t.Fatal(err)
	}
}

func queryAuthMarkers(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []model.Setting
	if err := db.Where("key LIKE ?", "migration_02%").Order("key ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		if _, exists := out[row.Key]; exists {
			t.Fatalf("duplicate marker row %s", row.Key)
		}
		out[row.Key] = row.Value
	}
	return out
}

func assertAuthoritativeMarkers(t *testing.T, db *gorm.DB, layout string, existing map[string]string) {
	t.Helper()
	want := make(map[string]string, len(existing)+3)
	for k, v := range existing {
		want[k] = v
	}
	for _, key := range []string{authMarkerKeyA, authMarkerKeyB, authMarkerKeyC} {
		if strings.TrimSpace(want[key]) == "" {
			want[key] = authMarkerValue(layout)
		}
	}
	got := queryAuthMarkers(t, db)
	if len(got) != len(want) {
		t.Fatalf("migration markers = %+v, want %+v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("migration marker %s = %q, want %q (all=%+v)", k, got[k], v, got)
		}
	}
	for _, key := range []string{authMarkerKeyA, authMarkerKeyB, authMarkerKeyC} {
		if strings.HasPrefix(got[key], "clients=") || strings.Contains(got[key], "relations=") || strings.Contains(got[key], "usage=") {
			t.Fatalf("authoritative marker %s fabricated business counts: %q", key, got[key])
		}
	}
}

func snapshotAllSettings(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []model.Setting
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%d|%s|%s", row.Id, row.Key, row.Value))
	}
	return out
}

func reopenAuthoritativeTwice(t *testing.T, check func(*gorm.DB)) {
	t.Helper()
	for i := 0; i < 2; i++ {
		closeDB(t)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("independent reopen %d InitDB: %v", i+1, err)
		}
		check(database.GetDB())
	}
}

func TestAuthoritativeMarkersLegacy20RestoreAndReopen(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Run("marked-missing-one-and-existing-markers-preserved", func(t *testing.T) {
			existing := map[string]string{
				authMarkerKeyB:            "legacy-b=5",
				authMarkerKeyC:            "legacy-c=7",
				"migration_02b_conflicts": "legacy-conflicts-kept",
			}
			current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, existing, "", false)
			pkg := filterBackup(t, current, authOld20Tables, nil, "s-ui-20")
			target := resetAuthoritativeTestTarget(t)
			if err := target.Create(&model.TrafficCheckpoint{Id: 81, Instance: "target-old20-stale", LastBatchID: 1700000000111111111, LastDigest: checkpointDigest("1"), UpdatedAt: 1700000000111111111}).Error; err != nil {
				t.Fatal(err)
			}
			manifest, err := database.InspectBackup(pkg)
			if err != nil || manifest.SchemaLayout != "s-ui-20" || len(manifest.Tables) != 20 {
				t.Fatalf("old20 marked manifest = %+v err=%v", manifest, err)
			}
			if _, err := database.RestoreBackupConfirmed(pkg, manifest); err != nil {
				t.Fatalf("restore old20 marked: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, []uint{12, 10})
				assertAuthoritativeMarkers(t, db, "s-ui-20", existing)
				var cp int64
				db.Model(&model.TrafficCheckpoint{}).Count(&cp)
				if cp != 0 {
					t.Fatalf("old20 normal restore retained target checkpoint: %d", cp)
				}
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("unlabeled-all-missing-reverse-order", func(t *testing.T) {
			current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{10, 12}, nil, "", false)
			pkg := filterBackup(t, current, authOld20Tables, nil, "")
			target := resetAuthoritativeTestTarget(t)
			manifest, err := database.InspectBackup(pkg)
			if err != nil || manifest.SchemaLayout != "" || len(manifest.Tables) != 20 {
				t.Fatalf("old20 unlabeled manifest = %+v err=%v", manifest, err)
			}
			if _, err := database.RestoreBackupConfirmed(pkg, manifest); err != nil {
				t.Fatalf("restore old20 unlabeled: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, []uint{10, 12})
				assertAuthoritativeMarkers(t, db, "s-ui-20", nil)
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("authoritative-empty-relations-stay-empty", func(t *testing.T) {
			current, _, _ := buildAuthoritativeCurrentBackup(t, nil, nil, "", false)
			pkg := filterBackup(t, current, authOld20Tables, nil, "s-ui-20")
			target := resetAuthoritativeTestTarget(t)
			manifest, err := database.InspectBackup(pkg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreBackupConfirmed(pkg, manifest); err != nil {
				t.Fatalf("restore empty old20: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, nil)
				assertAuthoritativeMarkers(t, db, "s-ui-20", nil)
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("stats-excluded-sentinel-preserved-and-reopened", func(t *testing.T) {
			existing := map[string]string{authMarkerKeyB: "legacy-b-excl", authMarkerKeyC: "legacy-c-excl"}
			current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, existing, "stats", false)
			pkg := filterBackup(t, current, authOld20Tables, []string{"stats"}, "s-ui-20")
			target := resetAuthoritativeTestTarget(t)
			if err := target.Create(&model.Stats{Resource: "user", Tag: "old20-sentinel", DateTime: 1234, Direction: true, Traffic: 777}).Error; err != nil {
				t.Fatal(err)
			}
			manifest, err := database.InspectBackup(pkg)
			if err != nil || fmt.Sprint(manifest.Excluded) != "[stats]" {
				t.Fatalf("old20 excluded stats manifest = %+v err=%v", manifest, err)
			}
			if _, err := database.RestoreBackupConfirmed(pkg, manifest); err != nil {
				t.Fatalf("restore old20 stats excluded: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, []uint{12, 10})
				assertAuthoritativeMarkers(t, db, "s-ui-20", existing)
				var stats []model.Stats
				if err := db.Find(&stats).Error; err != nil {
					t.Fatal(err)
				}
				if len(stats) != 0 {
					t.Fatalf("old20 excluded stats was not cleared: %+v", stats)
				}
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("marked-coupled-excluded-preserves-target-settings-checkpoint", func(t *testing.T) {
			current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, nil, "", false)
			pkg := filterBackup(t, current, authOld20Tables, authCoupledOld20, "s-ui-20")
			target := resetAuthoritativeTestTarget(t)
			targetSettings := map[string]string{
				authMarkerKeyA:             "target-existing-a",
				authMarkerKeyB:             "target-existing-b",
				authMarkerKeyC:             "target-existing-c",
				"target-settings-sentinel": "keep-me",
			}
			if err := target.Where("key LIKE ?", "migration_02%").Delete(&model.Setting{}).Error; err != nil {
				t.Fatal(err)
			}
			for k, v := range targetSettings {
				if err := target.Create(&model.Setting{Key: k, Value: v}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := target.Create(&model.TrafficCheckpoint{Id: 90, Instance: "target-coupled-old20-keep", LastBatchID: 1700000000222222222, LastDigest: checkpointDigest("2"), UpdatedAt: 1700000000222222222}).Error; err != nil {
				t.Fatal(err)
			}
			settingsBefore := snapshotAllSettings(t, target)
			manifest, err := database.InspectBackup(pkg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreBackupConfirmed(pkg, manifest); err != nil {
				t.Fatalf("restore coupled excluded old20: %v", err)
			}
			check := func(db *gorm.DB) {
				got := snapshotAllSettings(t, db)
				joined := strings.Join(got, "\n")
				if len(got) != 4 ||
					!strings.Contains(joined, authMarkerValue("s-ui-21")) ||
					!strings.Contains(joined, "version|"+config.GetVersion()) ||
					strings.Contains(joined, "target-settings-sentinel") {
					t.Fatalf("coupled excluded old20 did not clear target settings or maintain current structure markers:\nbefore=%v\nafter=%v", settingsBefore, got)
				}
				var cp int64
				db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "target-coupled-old20-keep").Count(&cp)
				if cp != 0 {
					t.Fatalf("coupled excluded old20 did not clear target checkpoint: %d", cp)
				}
				var rels int64
				db.Model(&model.ClientInbound{}).Where("client_id = ?", 42).Count(&rels)
				if rels != 0 {
					t.Fatalf("coupled excluded old20 added target relations: %d", rels)
				}
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})
	})
}

func TestAuthoritativeMarkersCurrent21RestoreAndExcludedSettings(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Run("current21-all-missing-stats-excluded-checkpoint-restored", func(t *testing.T) {
			backup, manifest, cps := buildAuthoritativeCurrentBackup(t, []uint{10, 12}, nil, "stats", true)
			if manifest.SchemaLayout != "s-ui-21" || len(manifest.Excluded) != 1 || manifest.Excluded[0] != "stats" {
				t.Fatalf("current21 stats-excluded manifest = %+v", manifest)
			}
			target := resetAuthoritativeTestTarget(t)
			if err := target.Create(&model.TrafficCheckpoint{Id: 95, Instance: "target-current21-stale", LastBatchID: 1700000000333333333, LastDigest: checkpointDigest("3"), UpdatedAt: 1700000000333333333}).Error; err != nil {
				t.Fatal(err)
			}
			if err := target.Create(&model.Stats{Resource: "user", Tag: "current21-sentinel", DateTime: 1234, Direction: true, Traffic: 888}).Error; err != nil {
				t.Fatal(err)
			}
			inspected, err := database.InspectBackup(backup)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreBackupConfirmed(backup, inspected); err != nil {
				t.Fatalf("restore current21 missing markers: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, []uint{10, 12})
				assertAuthoritativeMarkers(t, db, "s-ui-21", nil)
				assertTrafficCheckpoints(t, db, cps)
				var stats []model.Stats
				if err := db.Find(&stats).Error; err != nil {
					t.Fatal(err)
				}
				if len(stats) != 0 {
					t.Fatalf("current21 excluded stats was not cleared: %+v", stats)
				}
				assertCheckpointProbeSequence(t, db, 19)
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("current21-missing-one-preserves-existing-markers", func(t *testing.T) {
			existing := map[string]string{
				authMarkerKeyA:            "legacy-a=1",
				authMarkerKeyB:            "legacy-b=2",
				"migration_02b_conflicts": "keep-conflicts",
			}
			backup, _, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, existing, "", false)
			target := resetAuthoritativeTestTarget(t)
			inspected, err := database.InspectBackup(backup)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreBackupConfirmed(backup, inspected); err != nil {
				t.Fatalf("restore current21 missing one: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, []uint{12, 10})
				assertAuthoritativeMarkers(t, db, "s-ui-21", existing)
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("current21-coupled-excluded-settings-checkpoint-preserved", func(t *testing.T) {
			allCoupled := append(append([]string(nil), authCoupledOld20...), "traffic_checkpoints")
			backup, manifest, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, nil, strings.Join(allCoupled, ","), true)
			if manifest.SchemaLayout != "s-ui-21" || len(manifest.Excluded) != 13 {
				t.Fatalf("current21 coupled excluded manifest = %+v", manifest)
			}
			target := resetAuthoritativeTestTarget(t)
			targetMarkers := map[string]string{
				authMarkerKeyA:            "target-a=1",
				authMarkerKeyB:            "target-b=2",
				authMarkerKeyC:            "target-c=3",
				"target-coupled-settings": "keep",
			}
			if err := target.Where("key LIKE ?", "migration_02%").Delete(&model.Setting{}).Error; err != nil {
				t.Fatal(err)
			}
			for k, v := range targetMarkers {
				if err := target.Create(&model.Setting{Key: k, Value: v}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := target.Create(&model.TrafficCheckpoint{Id: 96, Instance: "target-coupled-current21", LastBatchID: 1700000000444444444, LastDigest: checkpointDigest("4"), UpdatedAt: 1700000000444444444}).Error; err != nil {
				t.Fatal(err)
			}
			settingsBefore := snapshotAllSettings(t, target)
			inspected, err := database.InspectBackup(backup)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreBackupConfirmed(backup, inspected); err != nil {
				t.Fatalf("restore current21 coupled excluded: %v", err)
			}
			check := func(db *gorm.DB) {
				got := snapshotAllSettings(t, db)
				joined := strings.Join(got, "\n")
				if len(got) != 4 ||
					!strings.Contains(joined, authMarkerValue("s-ui-21")) ||
					!strings.Contains(joined, "version|"+config.GetVersion()) ||
					strings.Contains(joined, "target-coupled-settings") {
					t.Fatalf("coupled excluded current21 did not clear target settings or maintain current structure markers:\nbefore=%v\nafter=%v", settingsBefore, got)
				}
				var cp int64
				db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "target-coupled-current21").Count(&cp)
				if cp != 0 {
					t.Fatalf("coupled excluded current21 did not clear target checkpoint: %d", cp)
				}
				var rels int64
				db.Model(&model.ClientInbound{}).Where("client_id = ?", 42).Count(&rels)
				if rels != 0 {
					t.Fatalf("coupled excluded current21 added target relations: %d", rels)
				}
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})
	})
}

func verifyMigratedAuthoritative(t *testing.T, db *gorm.DB, order []uint, markerLayout string, existing map[string]string, wantCheckpoint []model.TrafficCheckpoint, wantStatsSentinel bool) {
	t.Helper()
	verifyAuthoritativeBusiness(t, db, order)
	assertAuthoritativeMarkers(t, db, markerLayout, existing)
	if wantCheckpoint != nil {
		assertTrafficCheckpoints(t, db, wantCheckpoint)
		assertCheckpointProbeSequence(t, db, 19)
	} else {
		var cp int64
		db.Model(&model.TrafficCheckpoint{}).Count(&cp)
		if cp != 0 {
			t.Fatalf("migrated old20 checkpoint count=%d, want 0", cp)
		}
	}
	if wantStatsSentinel {
		var stats []model.Stats
		if err := db.Find(&stats).Error; err != nil {
			t.Fatal(err)
		}
		if len(stats) != 1 || stats[0].Tag != "migration-target-sentinel" || stats[0].Traffic != 888 {
			t.Fatalf("migration excluded stats sentinel changed: %+v", stats)
		}
	}
}

func TestAuthoritativeMarkersMigrationReopenBothTargets(t *testing.T) {
	type pkgCase struct {
		name              string
		old20             bool
		marked            bool
		order             []uint
		markers           map[string]string
		exclude           string
		withCheckpoint    bool
		existingTarget    bool
		wantStatsSentinel bool
	}
	existingMarkers := map[string]string{
		authMarkerKeyB:            "mig-legacy-b=4",
		authMarkerKeyC:            "mig-legacy-c=5",
		"migration_02b_conflicts": "mig-conflicts",
	}
	cases := []pkgCase{
		{name: "old20-marked-missing-one-reverse", old20: true, marked: true, order: []uint{10, 12}, markers: existingMarkers},
		{name: "old20-unlabeled-all-missing", old20: true, marked: false, order: []uint{12, 10}},
		{name: "old20-marked-empty-relations", old20: true, marked: true, order: nil},
		{name: "current21-missing-all-checkpoints-stats-excluded", old20: false, order: []uint{10, 12}, exclude: "stats", withCheckpoint: true, existingTarget: true, wantStatsSentinel: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			current, _, cps := buildAuthoritativeSQLitePackage(t, tc.order, tc.markers, tc.exclude, tc.withCheckpoint)
			pkg := current
			if tc.old20 {
				layout := ""
				if tc.marked {
					layout = "s-ui-20"
				}
				excl := []string(nil)
				if tc.exclude != "" {
					excl = []string{tc.exclude}
				}
				pkg = filterBackup(t, current, authOld20Tables, excl, layout)
			}
			markerLayout := "s-ui-21"
			wantCP := cps
			if tc.old20 {
				markerLayout = "s-ui-20"
				wantCP = nil
			}
			t.Run("sqlite-target", func(t *testing.T) {
				dir, targetPath := newTargetSQLitePath(t)
				if tc.existingTarget {
					closeGlobalIfOpen()
					t.Setenv("SUI_DB_TYPE", "")
					t.Setenv("SUI_DB_DSN", "")
					t.Setenv("SUI_DB_FOLDER", dir)
					t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
					if err := database.InitDB(targetPath); err != nil {
						t.Fatal(err)
					}
					if err := database.GetDB().Create(&model.TrafficCheckpoint{Id: 97, Instance: "migration-stale-target", LastBatchID: 1700000000555555555, LastDigest: checkpointDigest("5"), UpdatedAt: 1700000000555555555}).Error; err != nil {
						t.Fatal(err)
					}
					if err := database.GetDB().Create(&model.Stats{Resource: "user", Tag: "migration-target-sentinel", DateTime: 1234, Direction: true, Traffic: 888}).Error; err != nil {
						t.Fatal(err)
					}
					closeGlobalIfOpen()
				}
				t.Setenv("SUI_DB_TYPE", "")
				t.Setenv("SUI_DB_DSN", "")
				t.Setenv("SUI_DB_FOLDER", t.TempDir())
				opts := database.MigrationOptions{
					Source:   database.MigrationSource{Type: "backup", Path: pkg},
					Target:   database.MigrationTarget{Type: "sqlite", Path: targetPath},
					StateDir: privateStateDir(t),
				}
				pre, res := runMigrationOK(t, opts)
				if pre.SourceKind != "suibak" || !res.Verified {
					t.Fatalf("sqlite migration pre=%+v res=%+v", pre, res)
				}
				for reopen := 0; reopen < 2; reopen++ {
					closeGlobalIfOpen()
					t.Setenv("SUI_DB_TYPE", "")
					t.Setenv("SUI_DB_DSN", "")
					t.Setenv("SUI_DB_FOLDER", dir)
					if err := database.InitDB(targetPath); err != nil {
						t.Fatalf("sqlite target reopen %d: %v", reopen+1, err)
					}
					verifyMigratedAuthoritative(t, database.GetDB(), tc.order, markerLayout, tc.markers, wantCP, tc.wantStatsSentinel)
					closeGlobalIfOpen()
				}
			})

			t.Run("postgres-target", func(t *testing.T) {
				dsn := newTestPostgres(t)
				if tc.existingTarget {
					closeGlobalIfOpen()
					t.Setenv("SUI_DB_TYPE", config.DBPostgres)
					t.Setenv("SUI_DB_DSN", dsn)
					t.Setenv("SUI_DB_FOLDER", t.TempDir())
					t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
					if err := database.InitDB(config.GetDBPath()); err != nil {
						t.Fatal(err)
					}
					if err := database.GetDB().Create(&model.TrafficCheckpoint{Id: 98, Instance: "migration-stale-pg-target", LastBatchID: 1700000000666666666, LastDigest: checkpointDigest("6"), UpdatedAt: 1700000000666666666}).Error; err != nil {
						t.Fatal(err)
					}
					if err := database.GetDB().Create(&model.Stats{Resource: "user", Tag: "migration-target-sentinel", DateTime: 1234, Direction: true, Traffic: 888}).Error; err != nil {
						t.Fatal(err)
					}
					closeGlobalIfOpen()
				}
				t.Setenv("SUI_DB_TYPE", "")
				t.Setenv("SUI_DB_DSN", "")
				t.Setenv("SUI_DB_FOLDER", t.TempDir())
				opts := database.MigrationOptions{
					Source:   database.MigrationSource{Type: "backup", Path: pkg},
					Target:   database.MigrationTarget{Type: "postgres", DSN: dsn},
					StateDir: privateStateDir(t),
				}
				pre, res := runMigrationOK(t, opts)
				if pre.SourceKind != "suibak" || !res.Verified {
					t.Fatalf("pg migration pre=%+v res=%+v", pre, res)
				}
				for reopen := 0; reopen < 2; reopen++ {
					closeGlobalIfOpen()
					t.Setenv("SUI_DB_TYPE", config.DBPostgres)
					t.Setenv("SUI_DB_DSN", dsn)
					t.Setenv("SUI_DB_FOLDER", t.TempDir())
					if err := database.InitDB(config.GetDBPath()); err != nil {
						t.Fatalf("pg target reopen %d: %v", reopen+1, err)
					}
					verifyMigratedAuthoritative(t, database.GetDB(), tc.order, markerLayout, tc.markers, wantCP, tc.wantStatsSentinel)
					closeGlobalIfOpen()
				}
			})
		})
	}
}

func TestAuthoritativeMarkersLateFailureAndLegacyBackfillRegression(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Run("late failure rolls back markers then retry succeeds", func(t *testing.T) {
			current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, nil, "", false)
			target := resetAuthoritativeTestTarget(t)
			if err := target.Where("key LIKE ?", "migration_02%").Delete(&model.Setting{}).Error; err != nil {
				t.Fatal(err)
			}
			if err := target.Create(&model.Setting{Key: "target-sentinel", Value: "keep-before-failure"}).Error; err != nil {
				t.Fatal(err)
			}
			settingsBefore := snapshotAllSettings(t, target)
			inspected, err := database.InspectBackup(current)
			if err != nil {
				t.Fatal(err)
			}
			database.MigrationCommitHook = func() error { return fmt.Errorf("injected authoritative marker late failure") }
			if _, err := database.RestoreBackupConfirmed(current, inspected); err == nil || !strings.Contains(err.Error(), "injected authoritative marker late failure") {
				t.Fatalf("injected late failure err=%v", err)
			}
			database.MigrationCommitHook = nil
			if got := snapshotAllSettings(t, target); strings.Join(got, "\n") != strings.Join(settingsBefore, "\n") {
				t.Fatalf("late failure left markers/settings behind:\nbefore=%v\nafter=%v", settingsBefore, got)
			}
			var markers int64
			target.Model(&model.Setting{}).Where("key LIKE ?", "migration_02%").Count(&markers)
			if markers != 0 {
				t.Fatalf("late failure left %d migration markers", markers)
			}
			if _, err := database.RestoreBackupConfirmed(current, inspected); err != nil {
				t.Fatalf("retry restore after late failure: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, []uint{12, 10})
				assertAuthoritativeMarkers(t, db, "s-ui-21", nil)
			}
			check(database.GetDB())
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("old20 late failure leaves no markers and retry succeeds", func(t *testing.T) {
			current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{10, 12}, nil, "", false)
			pkg := filterBackup(t, current, authOld20Tables, nil, "s-ui-20")
			target := resetAuthoritativeTestTarget(t)
			if err := target.Where("key LIKE ?", "migration_02%").Delete(&model.Setting{}).Error; err != nil {
				t.Fatal(err)
			}
			if err := target.Create(&model.Setting{Key: "old20-target-sentinel", Value: "keep"}).Error; err != nil {
				t.Fatal(err)
			}
			settingsBefore := snapshotAllSettings(t, target)
			inspected, err := database.InspectBackup(pkg)
			if err != nil {
				t.Fatal(err)
			}
			database.MigrationCommitHook = func() error { return fmt.Errorf("injected old20 marker late failure") }
			if _, err := database.RestoreBackupConfirmed(pkg, inspected); err == nil || !strings.Contains(err.Error(), "injected old20 marker late failure") {
				t.Fatalf("old20 injected failure err=%v", err)
			}
			database.MigrationCommitHook = nil
			if got := snapshotAllSettings(t, target); strings.Join(got, "\n") != strings.Join(settingsBefore, "\n") {
				t.Fatalf("old20 late failure left settings markers behind:\nbefore=%v\nafter=%v", settingsBefore, got)
			}
			if _, err := database.RestoreBackupConfirmed(pkg, inspected); err != nil {
				t.Fatalf("old20 retry after failure: %v", err)
			}
			check := func(db *gorm.DB) {
				verifyAuthoritativeBusiness(t, db, []uint{10, 12})
				assertAuthoritativeMarkers(t, db, "s-ui-20", nil)
			}
			check(database.GetDB())
			reopenAuthoritativeTwice(t, check)
		})

		t.Run("legacy16 still backfills actual markers and stays stable after reopen", func(t *testing.T) {
			current, _, _ := buildAuthoritativeCurrentBackup(t, nil, nil, "", false)
			legacy16 := filterBackup(t, current, layout16Tables, nil, "")
			target := resetAuthoritativeTestTarget(t)
			inspected, err := database.InspectBackup(legacy16)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreBackupConfirmed(legacy16, inspected); err != nil {
				t.Fatalf("restore legacy16: %v", err)
			}
			check := func(db *gorm.DB) {
				// seedLegacySourceData client 42 carries legacy [12,10,11];
				// legacy16 must still backfill it because layout16 lacks tables.
				verifyFixtureClientState(t, db, false)
				markers := queryAuthMarkers(t, db)
				if !strings.HasPrefix(markers[authMarkerKeyA], "clients=1;relations=3;duplicates=0") {
					t.Fatalf("legacy16 marker A did not record actual backfill: %+v", markers)
				}
				if strings.HasPrefix(markers[authMarkerKeyA], "authoritative_layout=") || strings.HasPrefix(markers[authMarkerKeyC], "authoritative_layout=") {
					t.Fatalf("legacy16 incorrectly treated as authoritative: %+v", markers)
				}
				var rels []model.ClientInbound
				if err := db.Where("client_id = ?", 42).Order("position ASC").Find(&rels).Error; err != nil {
					t.Fatal(err)
				}
				if len(rels) != 3 || rels[0].InboundId != 12 || rels[1].InboundId != 10 || rels[2].InboundId != 11 {
					t.Fatalf("legacy16 relations = %+v, want [12,10,11]", rels)
				}
			}
			check(target)
			reopenAuthoritativeTwice(t, check)
		})
	})
}

func TestAuthoritativeMarkersPartialUpgradeAndFailedBackfillRetry(t *testing.T) {
	closeGlobalIfOpen()
	dir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	path := config.GetDBPath()
	raw, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.AutoMigrate(oldSchemaModels()...); err != nil {
		t.Fatal(err)
	}
	// Partial table already exists (e.g. prior AutoMigrate attempt) without
	// markers/backfill; this must not disable legacy backfill.
	if err := raw.AutoMigrate(&model.ClientInbound{}); err != nil {
		t.Fatal(err)
	}
	if err := raw.Create(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
		t.Fatal(err)
	}
	for _, in := range []model.Inbound{
		{Id: 10, Type: "mixed", Tag: "in-10", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{}`)},
		{Id: 11, Type: "mixed", Tag: "in-11", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{}`)},
		{Id: 12, Type: "mixed", Tag: "in-12", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{}`)},
	} {
		if err := raw.Create(&in).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := raw.Create(&model.Client{Id: 42, Name: "partial", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[12,`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}
	closeGormTest(raw)
	if err := database.InitDB(path); err == nil {
		t.Fatal("InitDB accepted invalid legacy clients.inbounds with partial table present")
	}
	closeGlobalIfOpen()
	raw, err = gorm.Open(sqlite.Open(path), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var markers int64
	raw.Model(&model.Setting{}).Where("key LIKE ?", "migration_02%").Count(&markers)
	if markers != 0 {
		t.Fatalf("failed backfill left markers: %d", markers)
	}
	if err := raw.Model(&model.Client{}).Where("id = ?", 42).Update("inbounds", json.RawMessage(`[12,10,11]`)).Error; err != nil {
		t.Fatal(err)
	}
	closeGormTest(raw)
	for restart := 0; restart < 2; restart++ {
		if err := database.InitDB(path); err != nil {
			t.Fatalf("recover InitDB restart %d: %v", restart+1, err)
		}
		db := database.GetDB()
		var rels []model.ClientInbound
		if err := db.Where("client_id = ?", 42).Order("position ASC").Find(&rels).Error; err != nil {
			t.Fatal(err)
		}
		if len(rels) != 3 || rels[0].InboundId != 12 || rels[1].InboundId != 10 || rels[2].InboundId != 11 {
			t.Fatalf("partial-upgrade recovery relations = %+v, want [12,10,11]", rels)
		}
		marker := queryAuthMarkers(t, db)
		if !strings.HasPrefix(marker[authMarkerKeyA], "clients=1;relations=3;duplicates=0") {
			t.Fatalf("partial-upgrade recovery marker = %+v", marker)
		}
		closeDB(t)
	}
}
