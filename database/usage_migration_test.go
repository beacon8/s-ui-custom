package database_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestOldSampleUsageBackfillProjectionAndIdempotentReplay(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			upgradeOldSample(t, backend, dsn)
			defer closeDB(t)
			db := database.GetDB()
			usage, err := database.LoadClientUsage(db, []uint{1, 2, 3})
			if err != nil {
				t.Fatal(err)
			}
			alice := usage[1]
			if alice.TotalUp != 100 || alice.TotalDown != 120 || alice.BaseUp != 70 || alice.BaseDown != 80 || alice.OnlineAt != 1700000000 {
				t.Fatalf("migrated alice usage = %+v, want total 100/120 base 70/80", alice)
			}
			if _, ok := usage[2]; !ok {
				t.Fatalf("bob has no usage row")
			}
			if _, ok := usage[3]; !ok {
				t.Fatalf("carol has no usage row")
			}
			// Old API projection: current 30/40, history 70/80.
			got, err := (&service.ClientService{}).Get("1")
			if err != nil || len(*got) != 1 {
				t.Fatalf("projected client: %v %v", got, err)
			}
			c := (*got)[0]
			if c.Up != 30 || c.Down != 40 || c.TotalUp != 70 || c.TotalDown != 80 || c.OnlineAt != 1700000000 {
				t.Fatalf("projection = up=%d down=%d totalUp=%d totalDown=%d online=%d", c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt)
			}
			info := (&service.ServerService{}).GetDatabaseInfo()
			if info["clientUp"] != 100 || info["clientDown"] != 120 {
				t.Fatalf("summary totals = %d/%d, want 100/120", info["clientUp"], info["clientDown"])
			}
			// Reset keeps lifetime, advances baseline; +7 becomes 107 / current 7.
			if err := database.ResetClientUsage(db, []uint{1}); err != nil {
				t.Fatal(err)
			}
			tx := db.Begin()
			if err := database.ApplyClientUsageDelta(tx, 1, 7, 0, 1700000100); err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
			usage, _ = database.LoadClientUsage(db, []uint{1})
			if usage[1].TotalUp != 107 || usage[1].BaseUp != 100 || usage[1].Cycle != 1 {
				t.Fatalf("usage after reset+7 = %+v", usage[1])
			}
			got, _ = (&service.ClientService{}).Get("1")
			if (*got)[0].Up != 7 || (*got)[0].TotalUp != 100 {
				t.Fatalf("projection after reset+7 = %+v", (*got)[0])
			}
			// Simulate a lost migration marker: the backfill must see the
			// existing row and never add the legacy history again.
			if err := db.Where("key = ?", "migration_02c_client_usage").Delete(&model.Setting{}).Error; err != nil {
				t.Fatal(err)
			}
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatalf("re-run backfill: %v", err)
			}
			db = database.GetDB()
			usage, _ = database.LoadClientUsage(db, []uint{1})
			if usage[1].TotalUp != 107 || usage[1].BaseUp != 100 || usage[1].Cycle != 1 {
				t.Fatalf("repeated migration changed usage: %+v", usage[1])
			}
		})
	}
}

func TestUsagePreflightRejectsNegativeAndOverflowCounters(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend+"/negative", func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			raw := openRawOldDatabase(t, backend, dsn)
			if err := raw.Model(&model.Client{}).Where("id = ?", 2).Update("up", -5).Error; err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := raw.DB()
			_ = sqlDB.Close()
			configureBackend(t, backend, dsn)
			err := database.InitDB(config.GetDBPath())
			if err == nil || !strings.Contains(err.Error(), "negative_counter") {
				t.Fatalf("expected negative_counter preflight error, got %v", err)
			}
			db := database.GetDB()
			if db != nil {
				if sqlDB, e := db.DB(); e == nil {
					defer sqlDB.Close()
				}
				var markers int64
				db.Model(&model.Setting{}).Where("key = ?", "migration_02c_client_usage").Count(&markers)
				if markers != 0 {
					t.Fatalf("migration marker written after failed preflight")
				}
			}
		})
		t.Run(backend+"/overflow", func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			raw := openRawOldDatabase(t, backend, dsn)
			if err := raw.Model(&model.Client{}).Where("id = ?", 2).Updates(map[string]any{"up": int64(1) << 62, "total_up": int64(1) << 62}).Error; err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := raw.DB()
			_ = sqlDB.Close()
			configureBackend(t, backend, dsn)
			err := database.InitDB(config.GetDBPath())
			if err == nil || !strings.Contains(err.Error(), "counter_overflow") {
				t.Fatalf("expected counter_overflow preflight error, got %v", err)
			}
			db := database.GetDB()
			if db != nil {
				if sqlDB, e := db.DB(); e == nil {
					defer sqlDB.Close()
				}
				var markers int64
				db.Model(&model.Setting{}).Where("key = ?", "migration_02c_client_usage").Count(&markers)
				if markers != 0 {
					t.Fatalf("migration marker written after failed overflow preflight")
				}
			}
		})
	}
	_ = fmt.Sprint
	_ = json.Valid
}
