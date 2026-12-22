package database_test

import (
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestManagedNodesCRUDAndSuibakRoundtrip(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB: %v", err)
		}
		db := database.GetDB()
		if !db.Migrator().HasTable(&model.ManagedNode{}) {
			t.Fatal("managed_nodes table missing after InitDB")
		}

		agent := &model.ManagedNode{
			NodeKey:         "nd_agent01",
			Name:            "SG-1",
			GroupName:       "Asia",
			Region:          "SG",
			ConnectMode:     model.NodeConnectAgent,
			Capability:      model.NodeCapabilityPanel,
			SecretHash:      "deadbeef01",
			DisplayEgressIp: "203.0.113.10",
			Remark:          "primary edge",
			SortOrder:       1,
			Enabled:         true,
			CreatedAt:       1700000001,
			UpdatedAt:       1700000002,
			LastSeenAt:      1700000003,
		}
		pull := &model.ManagedNode{
			NodeKey:       "nd_pull01",
			Name:          "US-1",
			GroupName:     "Americas",
			Region:        "US",
			ConnectMode:   model.NodeConnectPull,
			Capability:    model.NodeCapabilityPanel,
			ApiUrl:        "https://198.51.100.2:2095/app/apiv2",
			ApiToken:      "tok-secret-value",
			SkipTlsVerify: true,
			Enabled:       true,
			CreatedAt:     1700000010,
			UpdatedAt:     1700000011,
		}
		if err := db.Create(agent).Error; err != nil {
			t.Fatalf("create agent node: %v", err)
		}
		if err := db.Create(pull).Error; err != nil {
			t.Fatalf("create pull node: %v", err)
		}

		// Unique constraint on node_key.
		dup := *agent
		dup.Id = 0
		dup.Name = "SG-dup"
		if err := db.Create(&dup).Error; err == nil {
			t.Fatal("expected unique violation on node_key")
		}

		path, manifest := writeSuibakToFile(t, "")
		if manifest.SchemaLayout != "s-ui-23" || len(manifest.Tables) != 25 {
			t.Fatalf("unexpected manifest: layout=%q tables=%d", manifest.SchemaLayout, len(manifest.Tables))
		}
		if !backupManifestHasTable(manifest, "managed_nodes") {
			t.Fatal("backup manifest missing managed_nodes")
		}

		// Mutate and wipe before restore.
		if err := db.Where("1 = 1").Delete(&model.ManagedNode{}).Error; err != nil {
			t.Fatal(err)
		}
		inspected, err := database.InspectBackup(path)
		if err != nil {
			t.Fatalf("InspectBackup: %v", err)
		}
		if _, err := database.RestoreBackupConfirmed(path, inspected); err != nil {
			t.Fatalf("RestoreBackupConfirmed: %v", err)
		}

		var got []model.ManagedNode
		if err := database.GetDB().Order("id ASC").Find(&got).Error; err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 {
			t.Fatalf("restored managed_nodes count = %d, want 2", len(got))
		}
		if got[0].NodeKey != "nd_agent01" || got[0].SecretHash != "deadbeef01" || got[0].DisplayEgressIp != "203.0.113.10" {
			t.Fatalf("restored agent node mismatch: %+v", got[0])
		}
		if got[1].NodeKey != "nd_pull01" || got[1].ApiToken != "tok-secret-value" || !got[1].SkipTlsVerify {
			t.Fatalf("restored pull node mismatch: %+v", got[1])
		}
	})
}

func TestLegacy21BackupRestoresInto22WithEmptyManagedNodes(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		current, _, _ := buildAuthoritativeCurrentBackup(t, []uint{12, 10}, nil, "", true)
		all21 := layoutTables("client_inbounds", "client_egress_bindings", "client_usage", "client_idempotencies", "traffic_checkpoints")
		pkg21 := filterBackup(t, current, all21, nil, "s-ui-21")

		target := resetAuthoritativeTestTarget(t)
		if err := target.Create(&model.ManagedNode{
			NodeKey:     "nd_stale",
			Name:        "Stale",
			ConnectMode: model.NodeConnectAgent,
			Capability:  model.NodeCapabilityMonitor,
			SecretHash:  "stale",
			Enabled:     true,
		}).Error; err != nil {
			t.Fatal(err)
		}

		manifest, err := database.InspectBackup(pkg21)
		if err != nil || manifest.SchemaLayout != "s-ui-21" || len(manifest.Tables) != 21 {
			t.Fatalf("legacy s-ui-21 inspect = %+v err=%v", manifest, err)
		}
		res, err := database.RestoreBackupConfirmed(pkg21, manifest)
		if err != nil {
			t.Fatalf("restore legacy s-ui-21: %v", err)
		}
		if res.Manifest.SchemaLayout != "s-ui-23" || len(res.Manifest.Tables) != 25 {
			t.Fatalf("normalized manifest = layout:%q tables:%d, want s-ui-23/22", res.Manifest.SchemaLayout, len(res.Manifest.Tables))
		}
		var count int64
		database.GetDB().Model(&model.ManagedNode{}).Count(&count)
		if count != 0 {
			t.Fatalf("expected empty managed_nodes after s-ui-21 restore, got %d", count)
		}
		verifyAuthoritativeBusiness(t, database.GetDB(), []uint{12, 10})
	})
}
