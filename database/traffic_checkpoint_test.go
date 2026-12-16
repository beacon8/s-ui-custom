package database_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// openCheckpointFixtureDB opens an isolated temporary SQLite or PostgreSQL
// database and explicitly AutoMigrates ONLY TrafficCheckpoint. It deliberately
// does not call InitDB or modify the production schema list: production
// registration, backup layout and upgrade wiring are owned by the data branch.
func openCheckpointFixtureDB(t *testing.T) *gorm.DB {
	t.Helper()
	var db *gorm.DB
	var err error
	if config.DBPostgres == os.Getenv("SUI_DB_TYPE") {
		db, err = gorm.Open(postgres.Open(os.Getenv("SUI_DB_DSN")), &gorm.Config{Logger: gormlogger.Discard})
	} else {
		path := filepath.Join(t.TempDir(), "checkpoint.db")
		db, err = gorm.Open(sqlite.Open(path+"?_busy_timeout=10000&_journal_mode=WAL"), &gorm.Config{Logger: gormlogger.Discard})
	}
	if err != nil {
		t.Fatalf("open isolated fixture db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
		t.Fatalf("AutoMigrate traffic_checkpoints: %v", err)
	}
	if db.Migrator().HasTable("clients") {
		t.Fatal("fixture database unexpectedly has production tables")
	}
	return db
}

// TestTrafficCheckpointSchemaConstraintsBothBackends exercises the standalone
// traffic_checkpoints model on real SQLite and PostgreSQL 17 (private Unix
// socket when SUI_TEST_PG_DSN is pointed at it).
func TestTrafficCheckpointSchemaConstraintsBothBackends(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		runTrafficCheckpointConstraintChecks(t)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := newTestPostgres(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		runTrafficCheckpointConstraintChecks(t)
	})
}

func runTrafficCheckpointConstraintChecks(t *testing.T) {
	db := openCheckpointFixtureDB(t)

	// Numeric auto-increment primary key, default active status and high
	// watermark update in place (one row per stable instance).
	first := model.TrafficCheckpoint{
		Instance:    "inst-a",
		LastBatchID: 1700000000001,
		LastDigest:  strings.Repeat("a", 64),
		UpdatedAt:   100,
	}
	if err := db.Create(&first).Error; err != nil {
		t.Fatalf("create checkpoint: %v", err)
	}
	if first.Id == 0 || first.Status != model.TrafficCheckpointActive {
		t.Fatalf("created checkpoint = %+v, want numeric id and default active status", first)
	}
	var count int64
	if err := db.Model(&model.TrafficCheckpoint{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("checkpoint rows = %d err=%v, want 1", count, err)
	}
	res := db.Model(&model.TrafficCheckpoint{}).
		Where("instance = ? AND last_batch_id = ? AND last_digest = ? AND status = ?",
			"inst-a", first.LastBatchID, first.LastDigest, model.TrafficCheckpointActive).
		Updates(map[string]any{
			"last_batch_id": first.LastBatchID + 1,
			"last_digest":   strings.Repeat("b", 64),
			"updated_at":    200,
		})
	if res.Error != nil || res.RowsAffected != 1 {
		t.Fatalf("advance watermark rows=%d err=%v, want 1", res.RowsAffected, res.Error)
	}
	var rows []model.TrafficCheckpoint
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Id != first.Id || rows[0].LastBatchID != first.LastBatchID+1 || rows[0].LastDigest != strings.Repeat("b", 64) {
		t.Fatalf("in-place update rows = %+v, want one row with advanced watermark", rows)
	}

	// Unique stable instance key: a second row with the same instance fails.
	dup := model.TrafficCheckpoint{Instance: "inst-a", LastBatchID: 5, LastDigest: strings.Repeat("c", 64)}
	if err := db.Create(&dup).Error; err == nil {
		t.Fatal("duplicate instance key was accepted")
	}

	// Another instance gets its own numeric row.
	second := model.TrafficCheckpoint{Instance: "inst-b", LastBatchID: 1, LastDigest: strings.Repeat("d", 64), UpdatedAt: 200}
	if err := db.Create(&second).Error; err != nil {
		t.Fatalf("create second instance: %v", err)
	}
	if second.Id == 0 || second.Id == first.Id {
		t.Fatalf("second instance id = %d (first=%d)", second.Id, first.Id)
	}

	// Status constraint rejects unknown values, including on update.
	if err := db.Create(&model.TrafficCheckpoint{
		Instance: "inst-bad-status", LastBatchID: 1, LastDigest: strings.Repeat("e", 64), Status: "paused",
	}).Error; err == nil {
		t.Fatal("invalid status was accepted")
	}
	if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "inst-b").Update("status", "deleted").Error; err == nil {
		t.Fatal("invalid status update was accepted")
	}
	// Retirement is an allowed in-place transition that retains the row.
	if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "inst-b").Update("status", model.TrafficCheckpointRetired).Error; err != nil {
		t.Fatalf("retire status: %v", err)
	}

	// Digest / watermark consistency constraint.
	badFixtures := []model.TrafficCheckpoint{
		{Instance: "inst-bad-digest-len", LastBatchID: 1, LastDigest: "short"},
		{Instance: "inst-bad-digest-empty", LastBatchID: 1, LastDigest: ""},
		{Instance: "inst-bad-watermark", LastBatchID: 0, LastDigest: strings.Repeat("f", 64)},
	}
	for _, fixture := range badFixtures {
		if err := db.Create(&fixture).Error; err == nil {
			t.Fatalf("invalid checkpoint fixture %+v was accepted", fixture)
		}
	}

	// Rolled-back transaction leaves no checkpoint row.
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&model.TrafficCheckpoint{
			Instance: "inst-rollback", LastBatchID: 9, LastDigest: strings.Repeat("9", 64),
		}).Error; err != nil {
			return err
		}
		return os.ErrClosed
	})
	if err == nil {
		t.Fatal("rollback fixture returned nil")
	}
	var rolled int64
	if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", "inst-rollback").Count(&rolled).Error; err != nil {
		t.Fatal(err)
	}
	if rolled != 0 {
		t.Fatalf("rolled-back checkpoint rows = %d, want 0", rolled)
	}

	// Concurrent inserts of the same stable instance: exactly one commits.
	var wg sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := db.Create(&model.TrafficCheckpoint{
				Instance: "inst-concurrent", LastBatchID: 1, LastDigest: strings.Repeat("7", 64),
			}).Error
			mu.Lock()
			if e == nil {
				successes++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if successes != 1 {
		t.Fatalf("concurrent same-instance inserts succeeded %d times, want 1", successes)
	}
}
