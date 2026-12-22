package database_test

import (
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestFleetBackupTablesCRUDAndSuibakRoundtrip(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB: %v", err)
		}
		db := database.GetDB()
		for _, m := range []any{&model.FleetBackupPlan{}, &model.FleetBackup{}, &model.FleetBackupLog{}} {
			if !db.Migrator().HasTable(m) {
				t.Fatalf("missing table for %T", m)
			}
		}

		plan := model.FleetBackupPlan{
			Name:           "daily-all",
			Enabled:        true,
			TargetsJson:    `["local","node:1"]`,
			ScheduleType:   model.FleetScheduleDaily,
			TimeOfDay:      "03:00",
			Retention:      7,
			IncludeHistory: false,
			NextRunAt:      1700010000,
			CreatedAt:      1700000000,
			UpdatedAt:      1700000000,
		}
		if err := db.Create(&plan).Error; err != nil {
			t.Fatalf("create plan: %v", err)
		}
		archive := model.FleetBackup{
			BackupUid:      "arc_test01",
			TargetKey:      "local",
			TargetRole:     model.NodeRolePrimary,
			TargetName:     "hub-main",
			PlanId:         plan.Id,
			Trigger:        model.FleetTriggerScheduled,
			FileName:       "local/scheduled-1-abcd.suibak",
			SizeBytes:      4096,
			PayloadSha256:  "abc123",
			DbType:         config.DBSQLite,
			SchemaVersion:  "1.10.7",
			SchemaLayout:   "s-ui-23",
			IncludeHistory: false,
			TablesSummary:  `[{"name":"clients","rows":2}]`,
			CreatedAt:      1700000005,
		}
		if err := db.Create(&archive).Error; err != nil {
			t.Fatalf("create archive: %v", err)
		}
		logRow := model.FleetBackupLog{
			RunId:      "bk_test01",
			Action:     model.FleetActionBackup,
			Trigger:    model.FleetTriggerScheduled,
			PlanId:     plan.Id,
			PlanName:   plan.Name,
			TargetKey:  "local",
			TargetRole: model.NodeRolePrimary,
			TargetName: "hub-main",
			BackupId:   archive.Id,
			Status:     model.FleetStatusSuccess,
			SizeBytes:  4096,
			DurationMs: 55,
			Actor:      "scheduler",
			StartedAt:  1700000005,
			FinishedAt: 1700000006,
		}
		if err := db.Create(&logRow).Error; err != nil {
			t.Fatalf("create log: %v", err)
		}

		path, manifest := writeSuibakToFile(t, "")
		if manifest.SchemaLayout != "s-ui-23" || len(manifest.Tables) != 25 {
			t.Fatalf("manifest = layout:%q tables:%d, want s-ui-23/25", manifest.SchemaLayout, len(manifest.Tables))
		}
		for _, tbl := range []string{"fleet_backup_plans", "fleet_backups", "fleet_backup_logs"} {
			if !backupManifestHasTable(manifest, tbl) {
				t.Fatalf("manifest missing table %s", tbl)
			}
		}

		_ = db.Where("1 = 1").Delete(&model.FleetBackupLog{}).Error
		_ = db.Where("1 = 1").Delete(&model.FleetBackup{}).Error
		_ = db.Where("1 = 1").Delete(&model.FleetBackupPlan{}).Error

		inspected, err := database.InspectBackup(path)
		if err != nil {
			t.Fatalf("InspectBackup: %v", err)
		}
		if _, err := database.RestoreBackupConfirmed(path, inspected); err != nil {
			t.Fatalf("RestoreBackupConfirmed: %v", err)
		}

		var gotPlans, gotArchives, gotLogs int64
		database.GetDB().Model(&model.FleetBackupPlan{}).Count(&gotPlans)
		database.GetDB().Model(&model.FleetBackup{}).Count(&gotArchives)
		database.GetDB().Model(&model.FleetBackupLog{}).Count(&gotLogs)
		if gotPlans != 1 || gotArchives != 1 || gotLogs != 1 {
			t.Fatalf("restored counts plans=%d archives=%d logs=%d, want 1/1/1", gotPlans, gotArchives, gotLogs)
		}
	})
}

func TestLegacy22And21BackupsUpgradeTo23(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, nil, "", true)
		all22 := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints", "managed_nodes")
		all21 := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints")

		for _, tc := range []struct {
			name   string
			tables []string
			layout string
		}{
			{name: "s-ui-22", tables: all22, layout: "s-ui-22"},
			{name: "s-ui-21", tables: all21, layout: "s-ui-21"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pkg := filterBackup(t, current, tc.tables, nil, tc.layout)
				target := resetAuthoritativeTestTarget(t)
				if err := target.Create(&model.FleetBackupPlan{
					Name: "stale", Enabled: true, TargetsJson: `["local"]`, ScheduleType: model.FleetScheduleDaily, Retention: 3,
				}).Error; err != nil {
					t.Fatal(err)
				}
				manifest, err := database.InspectBackup(pkg)
				if err != nil || manifest.SchemaLayout != tc.layout {
					t.Fatalf("inspect %s: %+v err=%v", tc.layout, manifest, err)
				}
				res, err := database.RestoreBackupConfirmed(pkg, manifest)
				if err != nil {
					t.Fatalf("restore %s: %v", tc.layout, err)
				}
				if res.Manifest.SchemaLayout != "s-ui-23" || len(res.Manifest.Tables) != 25 {
					t.Fatalf("normalized manifest = %q/%d, want s-ui-23/25", res.Manifest.SchemaLayout, len(res.Manifest.Tables))
				}
				var plans int64
				database.GetDB().Model(&model.FleetBackupPlan{}).Count(&plans)
				if plans != 0 {
					t.Fatalf("expected empty fleet_backup_plans after %s restore, got %d", tc.layout, plans)
				}
				verifyAuthoritativeBusiness(t, database.GetDB(), []uint{12, 10})
			})
		}
	})
}
