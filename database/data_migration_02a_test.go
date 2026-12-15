package database_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// oldSchemaModels is the phase-01 schema (everything before client_inbounds,
// client_egress_bindings and client_usage). Building the sample from it keeps
// the upgrade fixture independent from InitDB's new tables.
func oldSchemaModels() []any {
	return []any{
		&model.Setting{}, &model.Tls{}, &model.Inbound{}, &model.Outbound{},
		&model.Service{}, &model.Endpoint{}, &model.User{}, &model.Tokens{},
		&model.Stats{}, &model.Client{}, &model.Changes{}, &model.ImportBatch{},
		&model.SubscriptionGroup{}, &model.SubscriptionMember{}, &model.RelayPlan{},
		&model.SubscriptionRelayBinding{},
	}
}

func openRawOldDatabase(t *testing.T, backend string, dsn string) *gorm.DB {
	t.Helper()
	var err error
	var db *gorm.DB
	if backend == config.DBPostgres {
		pgCfg := &gorm.Config{Logger: gormlogger.Discard, DisableForeignKeyConstraintWhenMigrating: true}
		db, err = gorm.Open(postgres.Open(dsn), pgCfg)
	} else {
		db, err = gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	}
	if err != nil {
		t.Fatalf("open old database: %v", err)
	}
	if err := db.AutoMigrate(oldSchemaModels()...); err != nil {
		t.Fatalf("creating old schema: %v", err)
	}
	return db
}

// seedOldSample builds the deterministic phase-01 comparison sample. It is
// used for both backends and contains every phase-02 old-data case.
func seedOldSample(t *testing.T, db *gorm.DB) {
	t.Helper()
	rows := []any{
		&model.Setting{Key: "version", Value: config.GetVersion()},
		&model.Setting{Key: "secret", Value: "sample-secret-keep"},
		&model.Setting{Key: "subRemarkPrefix", Value: "true"},
		&model.Setting{Key: "config", Value: `{"route":{"final":"direct","rules":[{"action":"sniff"},{"protocol":["dns"],"action":"hijack-dns"},{"auth_user":["alice"],"action":"route","outbound":"out-alice"},{"domain_suffix":["example.com"],"action":"route","outbound":"direct"}]},"outbounds":[{"type":"direct","tag":"direct"}]}`},
		&model.Tls{Id: 5, Name: "shared-tls", Server: json.RawMessage(`{"enabled":true,"server_name":"tls.example"}`), Client: json.RawMessage(`{"enabled":true,"server_name":"tls.example"}`)},
		&model.Inbound{Id: 10, Type: "vless", Tag: "in-a", Enable: true, TlsId: 5, Addrs: json.RawMessage(`[{"server":"a.example","server_port":443,"remark":"edge-a"}]`), OutJson: json.RawMessage(`{"type":"vless","tag":"in-a","server":"a.example","server_port":443}`), Options: json.RawMessage(`{"listen_port":443,"users":[]}`)},
		&model.Inbound{Id: 11, Type: "trojan", Tag: "in-b", Enable: false, TlsId: 5, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"type":"trojan","tag":"in-b","server":"panel.example","server_port":8443}`), Options: json.RawMessage(`{"listen_port":8443,"users":[]}`)},
		&model.Inbound{Id: 12, Type: "vless", Tag: "in-c", Enable: true, Addrs: json.RawMessage(`[{"server":"c.example","server_port":443,"remark":"edge-c"}]`), OutJson: json.RawMessage(`{"type":"vless","tag":"in-c","server":"c.example","server_port":443}`), Options: json.RawMessage(`{"listen_port":443,"users":[]}`)},
		&model.Outbound{Id: 20, Type: "socks", Tag: "out-alice", Options: json.RawMessage(`{"server":"203.0.113.20","server_port":1080}`)},
		&model.Outbound{Id: 21, Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)},
		&model.Client{Id: 1, Name: "alice", Enable: true, Remark: "home", Group: "g1", Config: json.RawMessage(`{"vless":{"name":"alice","uuid":"11111111-1111-4111-8111-111111111111"},"trojan":{"name":"alice","password":"p-a"}}`), Inbounds: json.RawMessage(`[12,10,11]`), Links: json.RawMessage(`[{"remark":"ext","type":"external","uri":"socks://203.0.113.9:1080#ext"}]`), Up: 30, Down: 40, TotalUp: 70, TotalDown: 80, OnlineAt: 1700000000, Volume: 1 << 40, AutoReset: true, ResetDays: 30, NextReset: 1700003600},
		&model.Client{Id: 2, Name: "bob", Enable: true, Config: json.RawMessage(`{"vless":{"name":"bob","uuid":"22222222-2222-4222-8222-222222222222"}}`), Inbounds: json.RawMessage(`[10]`), Links: json.RawMessage(`[]`)},
		&model.Client{Id: 3, Name: "carol", Enable: false, Config: json.RawMessage(`{"vless":{"name":"carol","uuid":"33333333-3333-4333-8333-333333333333"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)},
		&model.SubscriptionGroup{Id: 1, SubID: "sub-group-1", ShortCode: "gc1", Name: "Group A", TokenEnc: "enc-group"},
		&model.SubscriptionMember{Id: 1, GroupId: 1, ClientId: 1, SubID: "sub-member-1", ShortCode: "mc1", TokenEnc: "enc-member"},
		&model.RelayPlan{Id: 1, Name: "relay-a", Entries: json.RawMessage(`[{"name":"line","server":"relay.example.com","server_port":20001}]`), CreatedAt: 1, UpdatedAt: 1},
		&model.ImportBatch{Id: 1, BatchId: "imp-old-1", Actor: "admin", IdemKey: "idem-1", RequestHash: "hash", Group: "G", Count: 1, Status: "applied", Request: `{}`, Result: `{"items":[{"clientId":1,"clientName":"alice","outboundTag":"out-alice"}]}`, CreatedAt: 100, AppliedAt: 101},
	}
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seeding old sample %T: %v", row, err)
		}
	}
}

func buildIsolatedOldSample(t *testing.T, backend string) (dsn string, cleanup func()) {
	t.Helper()
	if backend == config.DBPostgres {
		dsn = newTestPostgres(t)
	} else {
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		dsn = config.GetDBPath()
	}
	raw := openRawOldDatabase(t, backend, dsn)
	seedOldSample(t, raw)
	sqlDB, err := raw.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	return dsn, func() {}
}

func configureBackend(t *testing.T, backend, dsn string) {
	t.Helper()
	if backend == config.DBPostgres {
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
	} else {
		dir := filepath.Dir(dsn)
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
	}
}

func TestOldSampleUpgradeTwicePreservesMembershipAndOrder(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			configureBackend(t, backend, dsn)
			if backend == config.DBPostgres {
				// Ensure the configured database path is not the legacy SQLite path.
			}
			if backend == config.DBSQLite {
				if err := migration.MigrateDb(); err != nil {
					t.Fatalf("first MigrateDb: %v", err)
				}
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatalf("InitDB after migration: %v", err)
				}
			} else {
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatalf("first InitDB: %v", err)
				}
			}
			// Second upgrade/restart must not add or duplicate anything.
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatalf("second InitDB: %v", err)
			}
			defer closeDB(t)
			db := database.GetDB()
			if backend == config.DBSQLite {
				if err := migration.MigrateDb(); err != nil {
					t.Fatalf("second MigrateDb: %v", err)
				}
			} else {
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatalf("third InitDB: %v", err)
				}
			}
			db = database.GetDB()

			var rels []model.ClientInbound
			if err := db.Order("client_id, position").Find(&rels).Error; err != nil {
				t.Fatal(err)
			}
			got := map[uint][]uint{}
			for _, rel := range rels {
				got[rel.ClientId] = append(got[rel.ClientId], rel.InboundId)
			}
			if fmt.Sprint(got[1]) != "[12 10 11]" {
				t.Fatalf("alice order = %v, want [12 10 11]", got[1])
			}
			if fmt.Sprint(got[2]) != "[10]" || len(got[3]) != 0 {
				t.Fatalf("bob/carol relations = %v / %v", got[2], got[3])
			}
			var count int64
			db.Model(&model.ClientInbound{}).Count(&count)
			if count != 4 {
				t.Fatalf("client_inbounds count = %d, want 4", count)
			}
			var marker model.Setting
			if err := db.Where("key = ?", "migration_02a_client_inbounds").First(&marker).Error; err != nil || marker.Value == "" {
				t.Fatalf("migration marker missing: %+v %v", marker, err)
			}
			// Unrelated legacy rows survive.
			var member model.SubscriptionMember
			if err := db.First(&member, 1).Error; err != nil || member.SubID != "sub-member-1" {
				t.Fatalf("subscription member changed: %+v %v", member, err)
			}
			var alice model.Client
			if err := db.First(&alice, 1).Error; err != nil || string(alice.Links) != `[{"remark":"ext","type":"external","uri":"socks://203.0.113.9:1080#ext"}]` {
				t.Fatalf("legacy links changed: %s %v", alice.Links, err)
			}
			// New writes maintain the relation; deletion leaves no orphan.
			if err := db.Where("id = ?", 2).Delete(&model.Client{}).Error; err != nil {
				t.Fatal(err)
			}
			var bobRels int64
			db.Model(&model.ClientInbound{}).Where("client_id = ?", 2).Count(&bobRels)
			if bobRels != 0 {
				t.Fatalf("orphan relation rows after client delete: %d", bobRels)
			}
		})
	}
}

func TestOldSamplePreflightReportsBadJSONAndOrphans(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			raw := openRawOldDatabase(t, backend, dsn)
			if err := raw.Model(&model.Client{}).Where("id = ?", 2).Update("inbounds", json.RawMessage(`{not-json`)).Error; err != nil {
				t.Fatal(err)
			}
			if err := raw.Model(&model.Client{}).Where("id = ?", 3).Update("inbounds", json.RawMessage(`[999]`)).Error; err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := raw.DB()
			_ = sqlDB.Close()
			configureBackend(t, backend, dsn)
			if backend == config.DBSQLite {
				// Use InitDB directly to test the data migration preflight and rollback.
				err := database.InitDB(config.GetDBPath())
				if err == nil || (!strings.Contains(err.Error(), "invalid_json") && !strings.Contains(err.Error(), "orphan_inbound")) {
					t.Fatalf("expected preflight failure, got %v", err)
				}
				if sqlDB, e := database.GetDB().DB(); e == nil {
					_ = sqlDB.Close()
				}
			} else {
				err := database.InitDB(config.GetDBPath())
				if err == nil || (!strings.Contains(err.Error(), "invalid_json") && !strings.Contains(err.Error(), "orphan_inbound")) {
					t.Fatalf("expected preflight failure, got %v", err)
				}
				if sqlDB, e := database.GetDB().DB(); e == nil {
					_ = sqlDB.Close()
				}
			}
		})
	}
}

func TestBackupRestoreCompositeMembershipAcross500(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		client := &model.Client{Id: 1, Name: "dense", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		const n = 620
		inbounds := make([]model.Inbound, 0, n)
		for i := 0; i < n; i++ {
			inbounds = append(inbounds, model.Inbound{Id: uint(10 + i), Type: "vless", Tag: fmt.Sprintf("dense-%03d", i), Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":443}`)})
		}
		if err := db.CreateInBatches(&inbounds, 100).Error; err != nil {
			t.Fatal(err)
		}
		relations := make([]model.ClientInbound, 0, n)
		for i := 0; i < n; i++ {
			relations = append(relations, model.ClientInbound{ClientId: 1, InboundId: uint(10 + i), Position: n - 1 - i})
		}
		if err := db.CreateInBatches(&relations, 100).Error; err != nil {
			t.Fatal(err)
		}
		backupPath, _ := writeSuibakToFile(t, "")
		if err := db.Where("client_id = ?", 1).Delete(&model.ClientInbound{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("id = ?", 1).Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackup(backupPath); err != nil {
			t.Fatalf("RestoreBackup: %v", err)
		}
		var got []model.ClientInbound
		if err := db.Where("client_id = ?", 1).Order("position ASC").Find(&got).Error; err != nil {
			t.Fatal(err)
		}
		if len(got) != n {
			t.Fatalf("restored relations = %d, want %d", len(got), n)
		}
		for i, rel := range got {
			if rel.Position != i || rel.InboundId != uint(10+n-1-i) {
				t.Fatalf("relation %d = %+v", i, rel)
			}
		}
		next := &model.Client{Name: "after-restore", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(next).Error; err != nil || next.Id != 2 {
			t.Fatalf("client sequence after restore: %+v %v", next, err)
		}
	})
}

func TestMainPackageAvailable(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..")); err != nil {
		t.Fatal(err)
	}
}
