package database_test

import (
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestResetClientUsageBackfillsExistingAndRejectsShortChunks(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := openUsageBatchDB(t)

		missingUsage := mustClientRow(t, db, "reset-missing-usage")
		if err := db.Model(&model.Client{}).Where("id = ?", missingUsage.Id).Updates(map[string]any{
			"up": 30, "down": 40, "total_up": 70, "total_down": 80, "online_at": 1700000000,
		}).Error; err != nil {
			t.Fatalf("seed legacy counters failed")
		}
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatalf("begin backfill tx failed")
		}
		if err := database.ResetClientUsage(tx, []uint{missingUsage.Id}); err != nil {
			_ = tx.Rollback().Error
			t.Errorf("ResetClientUsage missing usage backfill failed")
		} else if err := tx.Commit().Error; err != nil {
			t.Errorf("commit missing usage backfill failed")
		}
		usage, err := database.LoadClientUsage(db, []uint{missingUsage.Id})
		if err != nil {
			t.Fatalf("load backfilled usage failed")
		}
		row := usage[missingUsage.Id]
		if row.TotalUp != 100 || row.TotalDown != 120 || row.BaseUp != 100 || row.BaseDown != 120 || row.Cycle != 1 || row.OnlineAt != 1700000000 {
			t.Errorf("backfilled usage mismatch total/base/cycle/online")
		}

		existing := mustClientRow(t, db, "reset-guard-existing")
		if err := db.Create(&model.ClientUsage{
			ClientId: existing.Id, TotalUp: 50, TotalDown: 20, BaseUp: 10, BaseDown: 5,
			OnlineAt: 1700000010, Cycle: 2,
		}).Error; err != nil {
			t.Fatalf("seed guard usage failed")
		}

		missingID := existing.Id + 1000
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatalf("begin missing target tx failed")
		}
		err = database.ResetClientUsage(tx, []uint{existing.Id, missingID})
		if err == nil {
			t.Errorf("missing client_usage target was accepted")
		} else if err.Error() != "client usage reset affected unexpected row count" {
			t.Errorf("missing client_usage target returned unexpected safe error")
		}
		if err != nil && (strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "UPDATE") || strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), "RAISE")) {
			t.Errorf("missing client_usage target leaked raw internal text")
		}
		_ = tx.Rollback().Error
		usage, _ = database.LoadClientUsage(db, []uint{existing.Id})
		if u := usage[existing.Id]; u.Cycle != 2 || u.BaseUp != 10 || u.BaseDown != 5 || u.TotalUp != 50 || u.TotalDown != 20 {
			t.Errorf("rolled back missing target changed usage cycle=%d", u.Cycle)
		}

		tx = db.Begin()
		if tx.Error != nil {
			t.Fatalf("begin duplicate target tx failed")
		}
		err = database.ResetClientUsage(tx, []uint{existing.Id, existing.Id})
		if err == nil || err.Error() != "client usage reset affected unexpected row count" {
			t.Errorf("duplicate target within chunk was not rejected safely")
		}
		_ = tx.Rollback().Error
		usage, _ = database.LoadClientUsage(db, []uint{existing.Id})
		if u := usage[existing.Id]; u.Cycle != 2 || u.BaseUp != 10 || u.BaseDown != 5 {
			t.Errorf("rolled back duplicate target changed usage cycle=%d", u.Cycle)
		}

		tx = db.Begin()
		if tx.Error != nil {
			t.Fatalf("begin normal reset tx failed")
		}
		if err := database.ResetClientUsage(tx, []uint{existing.Id}); err != nil {
			_ = tx.Rollback().Error
			t.Errorf("normal ResetClientUsage failed")
		} else if err := tx.Commit().Error; err != nil {
			t.Errorf("commit normal ResetClientUsage failed")
		}
		usage, _ = database.LoadClientUsage(db, []uint{existing.Id})
		if u := usage[existing.Id]; u.Cycle != 3 || u.BaseUp != 50 || u.BaseDown != 20 || u.TotalUp != 50 || u.TotalDown != 20 {
			t.Errorf("normal reset usage mismatch cycle=%d", u.Cycle)
		}
	})
}
