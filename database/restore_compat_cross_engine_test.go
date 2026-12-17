package database_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

func configureCompatBackend(t *testing.T, backend, dsn, folder string) {
	t.Helper()
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/missing.env")
	t.Setenv("SUI_DB_FOLDER", folder)
	if backend == config.DBPostgres {
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
	} else {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
	}
}

func seedCompatRichSource(t *testing.T, db *gorm.DB, explicitBinding bool) {
	t.Helper()
	seedLegacySourceData(t, db, !explicitBinding)
	if explicitBinding {
		for pos, inboundID := range []uint{12, 10, 11} {
			if err := db.Create(&model.ClientInbound{ClientId: 42, InboundId: inboundID, Position: pos}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Create(&model.ClientUsage{ClientId: 42, TotalUp: 117, TotalDown: 223, BaseUp: 100, BaseDown: 200, OnlineAt: 1700000001, Cycle: 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: 42, OutboundId: 28, CreatedAt: 77}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", `{"route":{"final":"direct","rules":[]}}`).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := (&service.UserService{}).UpdateFirstUser("compat-admin", "compat-pass"); err != nil {
		t.Fatal(err)
	}
	if err := db.Where("key = ?", "secret").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "secret", Value: "compat-secret"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Tokens{UserId: 1, Token: "tok-compat", Desc: "compat", Expiry: 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Changes{DateTime: 5, Actor: "admin", Key: "clients", Action: "new", Obj: json.RawMessage(`"fixture"`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.SubscriptionGroup{SubID: "g-compat", Name: "Compat Group", TokenEnc: "enc-group", ShortCode: "grp", CreatedAt: 101}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.SubscriptionMember{GroupId: 1, ClientId: 42, SubID: "m-compat", TokenEnc: "enc-member", ShortCode: "mbr", CreatedAt: 102}).Error; err != nil {
		t.Fatal(err)
	}
}

func seedCompatTargetSentinel(t *testing.T, db *gorm.DB) {
	t.Helper()
	marker := &model.Client{Name: "target-sentinel", Enable: true, Remark: "target-keep", Config: json.RawMessage(`{"trojan":{"password":"old-target"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(marker).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: marker.Id, TotalUp: 999, TotalDown: 888}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "target-sentinel-stat", DateTime: 999, Direction: true, Traffic: 777}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Changes{DateTime: 999, Actor: "target-sentinel-change", Key: "clients", Action: "custom", Obj: json.RawMessage(`"keep"`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "target-keep-setting", Value: "keep-me"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE unrelated_target_table (id INTEGER PRIMARY KEY, note TEXT)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO unrelated_target_table (id, note) VALUES (7, 'keep')`).Error; err != nil {
		t.Fatal(err)
	}
}

func buildCompatSourceBackup(t *testing.T, backend string, legacy bool, exclude string, version string, explicitBinding bool) string {
	t.Helper()
	folder := t.TempDir()
	var dsn string
	if backend == config.DBPostgres {
		dsn = newTestPostgres(t)
	}
	configureCompatBackend(t, backend, dsn, folder)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("source InitDB %s: %v", backend, err)
	}
	seedCompatRichSource(t, database.GetDB(), explicitBinding)
	path, _ := writeSuibakToFile(t, exclude)
	if legacy {
		var excluded []string
		if strings.TrimSpace(exclude) != "" {
			for _, name := range strings.Split(exclude, ",") {
				if name = strings.TrimSpace(name); name != "" {
					excluded = append(excluded, name)
				}
			}
		}
		path = filterBackup(t, path, layout16Tables, excluded, "")
	}
	if version != "" {
		path = rewriteManifest(t, path, func(m map[string]any) {
			m["schemaVersion"] = version
		})
	}
	closeGlobalIfOpen()
	return path
}

func verifyCompatRestored(t *testing.T, db *gorm.DB, expectBinding bool, expectHistory bool) {
	t.Helper()
	verifyFixtureClientState(t, db, expectBinding)
	if (&service.UserService{}).CheckUser("compat-admin", "compat-pass", "127.0.0.1") == nil {
		t.Fatal("restored admin credentials missing")
	}
	var token int64
	db.Model(&model.Tokens{}).Where("token = ?", "tok-compat").Count(&token)
	if token != 1 {
		t.Fatalf("restored API token count = %d", token)
	}
	var secret model.Setting
	if err := db.Where("key = ?", "secret").First(&secret).Error; err != nil || secret.Value != "compat-secret" {
		t.Fatalf("restored panel secret = %+v err=%v", secret, err)
	}
	var group model.SubscriptionGroup
	if err := db.Where("sub_id = ?", "g-compat").First(&group).Error; err != nil || group.TokenEnc != "enc-group" || group.ShortCode != "grp" {
		t.Fatalf("restored subscription group = %+v err=%v", group, err)
	}
	var member model.SubscriptionMember
	if err := db.Where("sub_id = ?", "m-compat").First(&member).Error; err != nil || member.TokenEnc != "enc-member" || member.ShortCode != "mbr" || member.ClientId != 42 {
		t.Fatalf("restored subscription member = %+v err=%v", member, err)
	}
	var sentinelClient, sentinelUsage, unrelated int64
	db.Model(&model.Client{}).Where("name = ?", "target-sentinel").Count(&sentinelClient)
	db.Model(&model.ClientUsage{}).Where("total_up = ?", 999).Count(&sentinelUsage)
	db.Table("unrelated_target_table").Where("id = ? AND note = ?", 7, "keep").Count(&unrelated)
	if sentinelClient != 0 || sentinelUsage != 0 {
		t.Fatalf("target sentinel business data mixed into restore: client=%d usage=%d", sentinelClient, sentinelUsage)
	}
	if unrelated != 1 {
		t.Fatalf("unrelated target table row lost: %d", unrelated)
	}
	var statsCount, changesCount int64
	db.Model(&model.Stats{}).Count(&statsCount)
	db.Model(&model.Changes{}).Count(&changesCount)
	if expectHistory {
		if statsCount != 1 || changesCount != 1 {
			t.Fatalf("included history stats=%d changes=%d, want 1/1", statsCount, changesCount)
		}
	} else if statsCount != 0 || changesCount != 0 {
		t.Fatalf("excluded stats/changes not cleared: stats=%d changes=%d", statsCount, changesCount)
	}
	var sentinelStats, sentinelChanges, sentinelSetting int64
	db.Model(&model.Stats{}).Where("tag = ?", "target-sentinel-stat").Count(&sentinelStats)
	db.Model(&model.Changes{}).Where("actor = ?", "target-sentinel-change").Count(&sentinelChanges)
	db.Model(&model.Setting{}).Where("key = ?", "target-keep-setting").Count(&sentinelSetting)
	if sentinelStats != 0 || sentinelChanges != 0 || sentinelSetting != 0 {
		t.Fatalf("target excluded sentinel rows leaked: stats=%d changes=%d setting=%d", sentinelStats, sentinelChanges, sentinelSetting)
	}
	var markers []model.Setting
	if err := db.Where("key LIKE ?", "migration_02%").Order("key ASC").Find(&markers).Error; err != nil {
		t.Fatal(err)
	}
	markerKeys := map[string]string{}
	for _, m := range markers {
		markerKeys[m.Key] = m.Value
	}
	for _, key := range []string{"migration_02a_client_inbounds", "migration_02b_client_egress_bindings", "migration_02c_client_usage"} {
		if strings.TrimSpace(markerKeys[key]) == "" {
			t.Fatalf("current structure marker %s missing: %+v", key, markerKeys)
		}
	}
	var version model.Setting
	if err := db.Where("key = ?", "version").First(&version).Error; err != nil || version.Value != config.GetVersion() {
		t.Fatalf("restored structure version = %q err=%v, want %s", version.Value, err, config.GetVersion())
	}
}

func restoreCompatTarget(t *testing.T, targetBackend, backupPath string, expectBinding, expectHistory bool) {
	t.Helper()
	folder := t.TempDir()
	var dsn string
	if targetBackend == config.DBPostgres {
		dsn = newTestPostgres(t)
	}
	configureCompatBackend(t, targetBackend, dsn, folder)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("target InitDB %s: %v", targetBackend, err)
	}
	db := database.GetDB()
	seedCompatTargetSentinel(t, db)
	manifest, err := database.InspectBackup(backupPath)
	if err != nil {
		t.Fatalf("inspect backup on %s target: %v", targetBackend, err)
	}
	result, err := database.RestoreBackupConfirmed(backupPath, manifest)
	if err != nil {
		t.Fatalf("restore into %s target: %v", targetBackend, err)
	}
	if result.SafetyBackup == "" {
		t.Fatal("restore did not create safety backup")
	}
	if result.Manifest.SchemaLayout != "s-ui-21" {
		t.Fatalf("restored layout = %q, want s-ui-21", result.Manifest.SchemaLayout)
	}
	verifyCompatRestored(t, db, expectBinding, expectHistory)
	// Normal startup after restore must reopen and keep everything intact.
	closeGlobalIfOpen()
	configureCompatBackend(t, targetBackend, dsn, folder)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("reopen after restore %s: %v", targetBackend, err)
	}
	verifyCompatRestored(t, database.GetDB(), expectBinding, expectHistory)
	closeGlobalIfOpen()
}

func TestRestoreCompatOldVersionsSameEngine(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			if backend == config.DBPostgres && testing.Short() {
				t.Skip("skip postgres in short mode")
			}
			for _, tc := range []struct {
				name    string
				legacy  bool
				exclude string
				version string
				history bool
			}{
				{name: "1.10.5-default-exclusions", legacy: false, exclude: "stats,changes", version: "1.10.5"},
				{name: "1.10.6-include-history", legacy: false, exclude: "", version: "1.10.6", history: true},
				{name: "1.9.0-legacy16-exclusions", legacy: true, exclude: "stats,changes", version: "1.9.0"},
				{name: "1.9.0-legacy16-include-history", legacy: true, exclude: "", version: "1.9.0", history: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					backupPath := buildCompatSourceBackup(t, backend, tc.legacy, tc.exclude, tc.version, !tc.legacy)
					restoreCompatTarget(t, backend, backupPath, true, tc.history)
				})
			}
		})
	}
}

func TestRestoreCompatCrossEngineBothDirections(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		target  string
		legacy  bool
		exclude string
		version string
		history bool
	}{
		{name: "sqlite-legacy16-to-postgres", source: config.DBSQLite, target: config.DBPostgres, legacy: true, exclude: "stats,changes", version: "1.9.0", history: false},
		{name: "postgres-legacy16-to-sqlite", source: config.DBPostgres, target: config.DBSQLite, legacy: true, exclude: "stats,changes", version: "1.9.0", history: false},
		{name: "sqlite-1.10.5-to-postgres", source: config.DBSQLite, target: config.DBPostgres, legacy: false, exclude: "stats,changes", version: "1.10.5", history: false},
		{name: "postgres-1.10.6-to-sqlite", source: config.DBPostgres, target: config.DBSQLite, legacy: false, exclude: "stats,changes", version: "1.10.6", history: false},
		{name: "sqlite-history-to-postgres", source: config.DBSQLite, target: config.DBPostgres, legacy: true, exclude: "", version: "1.10.6", history: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backupPath := buildCompatSourceBackup(t, tc.source, tc.legacy, tc.exclude, tc.version, !tc.legacy)
			restoreCompatTarget(t, tc.target, backupPath, true, tc.history)
		})
	}
}

func TestRestoreCompatCrossEngineFailureProtectsOriginalTarget(t *testing.T) {
	for _, targetBackend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(targetBackend, func(t *testing.T) {
			sourceBackend := config.DBPostgres
			if targetBackend == config.DBPostgres {
				sourceBackend = config.DBSQLite
			}
			backupPath := buildCompatSourceBackup(t, sourceBackend, false, "stats,changes", "1.10.6", true)
			folder := t.TempDir()
			var dsn string
			if targetBackend == config.DBPostgres {
				dsn = newTestPostgres(t)
			}
			configureCompatBackend(t, targetBackend, dsn, folder)
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal(err)
			}
			db := database.GetDB()
			seedCompatTargetSentinel(t, db)
			manifest, err := database.InspectBackup(backupPath)
			if err != nil {
				t.Fatal(err)
			}
			previousHook := database.MigrationCommitHook
			database.MigrationCommitHook = func() error { return errors.New("injected cross-engine restore failure") }
			result, err := database.RestoreBackupConfirmed(backupPath, manifest)
			database.MigrationCommitHook = previousHook
			if err == nil || !strings.Contains(err.Error(), "injected cross-engine restore failure") {
				t.Fatalf("injected failure err = %v", err)
			}
			if result.SafetyBackup == "" {
				t.Fatal("failed cross-engine restore did not keep safety backup")
			}
			var marker, statsSentinel, changesSentinel, unrelated int64
			db.Model(&model.Client{}).Where("name = ? AND remark = ?", "target-sentinel", "target-keep").Count(&marker)
			db.Model(&model.Stats{}).Where("tag = ?", "target-sentinel-stat").Count(&statsSentinel)
			db.Model(&model.Changes{}).Where("actor = ?", "target-sentinel-change").Count(&changesSentinel)
			db.Table("unrelated_target_table").Where("id = ?", 7).Count(&unrelated)
			if marker != 1 || statsSentinel != 1 || changesSentinel != 1 || unrelated != 1 {
				t.Fatalf("rolled back target changed: marker=%d stats=%d changes=%d unrelated=%d", marker, statsSentinel, changesSentinel, unrelated)
			}
			if count := countRows(t, db, "stats"); count != 1 {
				t.Fatalf("rolled back target stats count = %d, want original sentinel 1", count)
			}
			if countRows(t, db, "clients") != 1 {
				t.Fatalf("rolled back target clients changed: %d", countRows(t, db, "clients"))
			}
			if _, err := database.InspectBackup(result.SafetyBackup); err != nil {
				t.Fatalf("safety backup invalid: %v", err)
			}
			// The original database remains usable and can complete the same restore.
			closeGlobalIfOpen()
			configureCompatBackend(t, targetBackend, dsn, folder)
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatalf("reopen after failed restore: %v", err)
			}
			if _, err := database.RestoreBackupConfirmed(backupPath, manifest); err != nil {
				t.Fatalf("restore after clearing failure: %v", err)
			}
			verifyCompatRestored(t, database.GetDB(), true, false)
			closeGlobalIfOpen()
		})
	}
}

func TestRestoreCompatRejectsNewerVersionAndUnknownLayoutWithoutWrites(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedCompatRichSource(t, db, false)
		currentPath, _ := writeSuibakToFile(t, "")
		newer := rewriteManifest(t, currentPath, func(m map[string]any) { m["schemaVersion"] = "99.0.0" })
		if _, err := database.InspectBackup(newer); err != nil {
			t.Fatalf("inspect newer: %v", err)
		}
		if err := database.CheckRestoreCompatibility(mustInspectCompat(t, newer)); err == nil || !strings.Contains(err.Error(), "newer than current") {
			t.Fatalf("newer compatibility err = %v", err)
		}
		unknown := rewriteManifest(t, currentPath, func(m map[string]any) { m["schemaLayout"] = "s-ui-99" })
		if _, err := database.InspectBackup(unknown); err == nil || !strings.Contains(err.Error(), "unsupported backup schema layout") {
			t.Fatalf("unknown layout inspect err = %v", err)
		}
		beforeClients := countRows(t, db, "clients")
		if _, err := database.RestoreBackup(newer); err == nil {
			t.Fatal("newer version restore succeeded")
		}
		if countRows(t, db, "clients") != beforeClients {
			t.Fatal("rejected newer version changed target data")
		}
	})
}

func mustInspectCompat(t *testing.T, path string) *database.BackupManifest {
	t.Helper()
	m, err := database.InspectBackup(path)
	if err != nil {
		t.Fatalf("inspect backup: %v", err)
	}
	return m
}
