package database_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func TestClientIdempotencySchemaUniqueRollbackAndBackup(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()

		if !db.Migrator().HasTable("client_idempotencies") {
			t.Fatal("client_idempotencies table was not migrated")
		}

		row := &model.ClientIdempotency{
			ActorId: 7, IdemKey: "key-1", RequestHash: "hash-a",
			Kind: "batch", Result: `{"matched":1,"changed":1,"apply":{"state":"pending"}}`,
			CreatedAt: 100,
		}
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("create idempotency row: %v", err)
		}
		if row.Id == 0 {
			t.Fatal("numeric primary key was not allocated")
		}
		if err := db.Create(&model.ClientIdempotency{
			ActorId: 7, IdemKey: "key-1", RequestHash: "hash-b", Kind: "batch", Result: "{}",
		}).Error; err == nil {
			t.Fatal("duplicate actor/key was accepted")
		}
		if err := db.Create(&model.ClientIdempotency{
			ActorId: 8, IdemKey: "key-1", RequestHash: "hash-b", Kind: "batch", Result: "{}",
		}).Error; err != nil {
			t.Fatalf("another actor reusing the same key must be allowed: %v", err)
		}

		// Rolled-back business transaction must not leave a replayable row.
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&model.ClientIdempotency{
				ActorId: 7, IdemKey: "rolled-back", RequestHash: "h", Kind: "action", Result: "{}",
			}).Error; err != nil {
				return err
			}
			return os.ErrClosed
		})
		if err == nil {
			t.Fatal("rollback fixture returned nil error")
		}
		var rolled int64
		if err := db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "rolled-back").Count(&rolled).Error; err != nil {
			t.Fatal(err)
		}
		if rolled != 0 {
			t.Fatalf("rolled-back idempotency rows = %d", rolled)
		}

		// Concurrent inserts with one key: exactly one commits.
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		var okCount int
		var mu sync.Mutex
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e := db.Create(&model.ClientIdempotency{
					ActorId: 9, IdemKey: "concurrent-key", RequestHash: "same", Kind: "batch", Result: "{}",
				}).Error
				mu.Lock()
				if e == nil {
					okCount++
				}
				mu.Unlock()
				errs <- e
			}()
		}
		wg.Wait()
		close(errs)
		if okCount != 1 {
			t.Fatalf("concurrent same-key inserts succeeded %d times, want 1", okCount)
		}

		// Backup/restore must include the schema-managed table.
		backupPath := filepath.Join(t.TempDir(), "idempotency.suibak")
		f, err := os.Create(backupPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.BuildBackup(f, ""); err != nil {
			f.Close()
			t.Fatalf("BuildBackup: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if err := db.Where("1 = 1").Delete(&model.ClientIdempotency{}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackup(backupPath); err != nil {
			t.Fatalf("RestoreBackup: %v", err)
		}
		var restored int64
		if err := database.GetDB().Model(&model.ClientIdempotency{}).Where("actor_id = ? AND idem_key = ?", 7, "key-1").Count(&restored).Error; err != nil {
			t.Fatal(err)
		}
		if restored != 1 {
			t.Fatalf("restored idempotency rows = %d, want 1", restored)
		}
	})
}
