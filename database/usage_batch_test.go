package database_test

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func openUsageBatchDB(t *testing.T) *gorm.DB {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func mustClientRow(t *testing.T, db *gorm.DB, name string) model.Client {
	t.Helper()
	row := model.Client{Name: name, Enable: true}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("create client %s: %v", name, err)
	}
	return row
}

func TestUsageBatchApplyMergesNamesCyclesAndUnassignedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := openUsageBatchDB(t)

		c1 := mustClientRow(t, db, "c1")
		c2 := mustClientRow(t, db, "c2")
		c3 := mustClientRow(t, db, "c3-legacy-no-usage")
		c4 := mustClientRow(t, db, "c4-unchanged")
		c6 := mustClientRow(t, db, "c6-deleted")
		// Legacy counters used only if client_usage is absent.
		if err := db.Model(&model.Client{}).Where("id = ?", c3.Id).Updates(map[string]any{
			"up": 30, "down": 40, "total_up": 70, "total_down": 80, "online_at": 1500,
		}).Error; err != nil {
			t.Fatal(err)
		}
		seed := []model.ClientUsage{
			{ClientId: c1.Id, TotalUp: 100, TotalDown: 200, BaseUp: 40, BaseDown: 60, OnlineAt: 1000, Cycle: 1},
			{ClientId: c2.Id, TotalUp: 10, TotalDown: 20, BaseUp: 5, BaseDown: 6, OnlineAt: 2000, Cycle: 2},
			{ClientId: c4.Id, TotalUp: 5, TotalDown: 5, BaseUp: 5, BaseDown: 5, OnlineAt: 1800000000, Cycle: 0},
		}
		if err := db.Create(&seed).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("id = ?", c6.Id).Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}

		deltas := []database.UsageBatchDelta{
			{ClientID: uint64(c1.Id), Name: "old-name", Up: 7, Down: 8},
			{ClientID: uint64(c1.Id), Name: "new-name", Up: 5, Down: 6}, // same stable id merges
			{ClientID: uint64(c2.Id), Name: "renamed", Up: 100, Down: 200},
			{ClientID: uint64(c3.Id), Name: "legacy", Up: 3, Down: 4},
			{ClientID: uint64(c4.Id), Name: "same", Up: 0, Down: 0},
			{ClientID: uint64(c6.Id), Name: "deleted", Up: 9, Down: 11},
		}
		cycles := map[uint64]int64{
			uint64(c1.Id): 1, // current cycle
			uint64(c2.Id): 0, // two resets since sample -> old cycle
			uint64(c3.Id): 0,
			uint64(c4.Id): 0,
			uint64(c6.Id): 0,
		}
		res, err := database.ApplyUsageBatch(db, deltas, database.UsageBatchOptions{
			SampledAtMillis: 1700000000123,
			CyclesKnown:     true,
			SampleCycles:    cycles,
		})
		if err != nil {
			t.Fatalf("ApplyUsageBatch: %v", err)
		}
		if res.InputEntries != 6 || res.MergedClients != 5 || res.Chunks != 1 {
			t.Fatalf("result basics = %+v", res)
		}
		if res.ChangedClients != 3 || res.UnchangedClients != 1 || res.UnassignedClients != 1 {
			t.Fatalf("result classification = %+v", res)
		}
		if res.UnassignedUp != 9 || res.UnassignedDown != 11 {
			t.Fatalf("unassigned bytes = %d/%d, want 9/11", res.UnassignedUp, res.UnassignedDown)
		}
		if res.AssignedUp != 115 || res.AssignedDown != 218 {
			t.Fatalf("assigned bytes = %d/%d, want 115/218", res.AssignedUp, res.AssignedDown)
		}
		if res.OldCycleClients != 1 || res.OldCycleUp != 100 || res.OldCycleDown != 200 {
			t.Fatalf("old cycle stats = %+v", res)
		}
		if res.InitializedRows != 1 {
			t.Fatalf("initialized rows = %d, want 1", res.InitializedRows)
		}

		usageByID, err := database.LoadClientUsage(db, []uint{c1.Id, c2.Id, c3.Id, c4.Id, c6.Id})
		if err != nil {
			t.Fatal(err)
		}
		u1 := usageByID[c1.Id]
		if u1.TotalUp != 112 || u1.TotalDown != 214 || u1.BaseUp != 40 || u1.BaseDown != 60 || u1.Cycle != 1 || u1.OnlineAt != 1700000000 {
			t.Fatalf("c1 usage = %+v", u1)
		}
		u2 := usageByID[c2.Id]
		if u2.TotalUp != 110 || u2.TotalDown != 220 || u2.BaseUp != 105 || u2.BaseDown != 206 || u2.Cycle != 2 || u2.OnlineAt != 1700000000 {
			t.Fatalf("c2 old-cycle usage = %+v (current period must stay %d/%d)", u2, 110-105, 220-206)
		}
		if gotCurrent := (u2.TotalUp - u2.BaseUp); gotCurrent != 5 {
			t.Fatalf("c2 current period up = %d, want unchanged 5", gotCurrent)
		}
		if gotCurrent := (u2.TotalDown - u2.BaseDown); gotCurrent != 14 {
			t.Fatalf("c2 current period down = %d, want unchanged 14", gotCurrent)
		}
		u3 := usageByID[c3.Id]
		if u3.TotalUp != 103 || u3.TotalDown != 124 || u3.BaseUp != 70 || u3.BaseDown != 80 || u3.Cycle != 0 || u3.OnlineAt != 1700000000 {
			t.Fatalf("c3 legacy-initialized usage = %+v", u3)
		}
		u4 := usageByID[c4.Id]
		if u4.TotalUp != 5 || u4.TotalDown != 5 || u4.OnlineAt != 1800000000 {
			t.Fatalf("unchanged c4 was modified: %+v", u4)
		}
		if _, exists := usageByID[c6.Id]; exists {
			t.Fatalf("deleted client produced usage row: %+v", usageByID[c6.Id])
		}
		var orphan int64
		if err := db.Table("client_usage AS cu").
			Joins("LEFT JOIN clients AS c ON c.id = cu.client_id").
			Where("c.id IS NULL").Count(&orphan).Error; err != nil {
			t.Fatal(err)
		}
		if orphan != 0 {
			t.Fatalf("orphan client_usage rows = %d", orphan)
		}
		var legacy model.Client
		if err := db.First(&legacy, c3.Id).Error; err != nil {
			t.Fatal(err)
		}
		if legacy.Up != 30 || legacy.Down != 40 || legacy.TotalUp != 70 || legacy.TotalDown != 80 {
			t.Fatalf("legacy clients columns were modified: %+v", legacy)
		}

		// Older SampledAt must not move online_at backwards.
		res, err = database.ApplyUsageBatch(db, []database.UsageBatchDelta{
			{ClientID: uint64(c1.Id), Name: "old-name", Up: 1, Down: 1},
		}, database.UsageBatchOptions{
			SampledAtMillis: 1600000000000,
			CyclesKnown:     true,
			SampleCycles:    map[uint64]int64{uint64(c1.Id): 1},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.ChangedClients != 1 {
			t.Fatalf("second batch result = %+v", res)
		}
		usageByID, _ = database.LoadClientUsage(db, []uint{c1.Id})
		if u := usageByID[c1.Id]; u.TotalUp != 113 || u.TotalDown != 215 || u.OnlineAt != 1700000000 {
			t.Fatalf("non-decreasing online_at failed: %+v", u)
		}
	})
}

func TestUsageBatchValidationOverflowCycleRegressionAndChunkingBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := openUsageBatchDB(t)
		c := mustClientRow(t, db, "guarded")
		if err := db.Create(&model.ClientUsage{
			ClientId: c.Id, TotalUp: math.MaxInt64 - 5, TotalDown: 10, BaseUp: math.MaxInt64 - 5, BaseDown: 2, Cycle: 2,
		}).Error; err != nil {
			t.Fatal(err)
		}
		applyErr := func(deltas []database.UsageBatchDelta, opts database.UsageBatchOptions) error {
			return db.Transaction(func(tx *gorm.DB) error {
				_, err := database.ApplyUsageBatch(tx, deltas, opts)
				return err
			})
		}
		baseOpts := database.UsageBatchOptions{SampledAtMillis: 1700000000000, CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 2}}

		cases := []struct {
			name   string
			deltas []database.UsageBatchDelta
			opts   database.UsageBatchOptions
		}{
			{"negative up", []database.UsageBatchDelta{{ClientID: uint64(c.Id), Up: -1}}, baseOpts},
			{"negative down", []database.UsageBatchDelta{{ClientID: uint64(c.Id), Down: -1}}, baseOpts},
			{"client id zero", []database.UsageBatchDelta{{ClientID: 0, Up: 1}}, baseOpts},
			{"client id 32bit overflow", []database.UsageBatchDelta{{ClientID: database.MaxStableClientID + 1, Up: 1}}, baseOpts},
			{"total overflow", []database.UsageBatchDelta{{ClientID: uint64(c.Id), Up: 10}}, baseOpts},
			{"merged delta overflow", []database.UsageBatchDelta{
				{ClientID: uint64(c.Id), Up: math.MaxInt64},
				{ClientID: uint64(c.Id), Up: 1},
			}, baseOpts},
			{"cycle regression", []database.UsageBatchDelta{{ClientID: uint64(c.Id), Up: 1}}, database.UsageBatchOptions{
				SampledAtMillis: 1700000000000, CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 3},
			}},
		}
		for _, tc := range cases {
			err := applyErr(tc.deltas, tc.opts)
			if err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
			var validation *database.UsageBatchValidationError
			if !errors.As(err, &validation) {
				t.Fatalf("%s: error type = %T %v, want UsageBatchValidationError", tc.name, err, err)
			}
		}
		usage, _ := database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != math.MaxInt64-5 || u.TotalDown != 10 || u.BaseUp != math.MaxInt64-5 || u.Cycle != 2 {
			t.Fatalf("failed batches changed usage: %+v", u)
		}

		// Bounded chunks: 310 active clients -> 3 chunks of <=150.
		const n = 310
		clients := make([]model.Client, n)
		for i := range clients {
			clients[i] = model.Client{Name: fmt.Sprintf("chunk-%03d", i), Enable: true}
		}
		if err := db.CreateInBatches(&clients, 100).Error; err != nil {
			t.Fatal(err)
		}
		usageRows := make([]model.ClientUsage, n)
		deltas := make([]database.UsageBatchDelta, n)
		cycles := make(map[uint64]int64, n)
		wantUp := make(map[uint32]int64, n)
		for i, row := range clients {
			usageRows[i] = model.ClientUsage{ClientId: row.Id, TotalUp: int64(i), TotalDown: int64(i * 2), BaseUp: int64(i), BaseDown: int64(i * 2), OnlineAt: 100, Cycle: 0}
			deltas[i] = database.UsageBatchDelta{ClientID: uint64(row.Id), Name: row.Name, Up: int64(3 + i%5), Down: int64(7 + i%3)}
			cycles[uint64(row.Id)] = 0
			wantUp[uint32(row.Id)] = int64(3 + i%5)
		}
		if err := db.CreateInBatches(&usageRows, 100).Error; err != nil {
			t.Fatal(err)
		}
		res, err := database.ApplyUsageBatch(db, deltas, database.UsageBatchOptions{
			SampledAtMillis: 1700000000000, CyclesKnown: true, SampleCycles: cycles,
		})
		if err != nil {
			t.Fatal(err)
		}
		wantChunks := (n + database.UsageBatchChunk - 1) / database.UsageBatchChunk
		if res.Chunks != wantChunks || res.ChangedClients != n || res.MergedClients != n {
			t.Fatalf("chunk result = %+v, want chunks=%d changed=%d", res, wantChunks, n)
		}
		ids := make([]uint, n)
		for i, row := range clients {
			ids[i] = row.Id
		}
		loaded, err := database.LoadClientUsage(db, ids)
		if err != nil {
			t.Fatal(err)
		}
		for i, row := range clients {
			u := loaded[row.Id]
			if u.TotalUp != int64(i)+wantUp[uint32(row.Id)] || u.BaseUp != int64(i) || u.OnlineAt != 1700000000 {
				t.Fatalf("chunked client %d usage = %+v", row.Id, u)
			}
		}
	})
}

func TestUsageBatchCheckpointHelpersAndTransactionAtomicityBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := openUsageBatchDB(t)
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		target, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			t.Fatalf("target identity: %v", err)
		}
		if strings.Contains(target, "://") || strings.Contains(target, "password") {
			t.Fatalf("target identity looks like a DSN: %q", target)
		}
		if strings.HasPrefix(target, "sqlite:") {
			if !filepath.IsAbs(strings.TrimPrefix(target, "sqlite:")) {
				t.Fatalf("sqlite target identity is not an absolute path: %q", target)
			}
			if !strings.Contains(target, "#") {
				t.Fatalf("sqlite target identity lacks file identity: %q", target)
			}
		} else if strings.HasPrefix(target, "postgres:") {
			var pgRow struct {
				SystemID string `gorm:"column:system_id"`
				DBOID    string `gorm:"column:db_oid"`
			}
			if err := db.Raw(`SELECT system_identifier::text AS system_id,
				(SELECT oid::text FROM pg_database WHERE datname = current_database()) AS db_oid
				FROM pg_control_system()`).Scan(&pgRow).Error; err != nil {
				t.Fatal(err)
			}
			want := "postgres:" + pgRow.SystemID + "/" + pgRow.DBOID + "/public"
			if target != want {
				t.Fatalf("postgres target identity = %q, want cluster identity %q (not sequence/path)", target, want)
			}
		} else {
			t.Fatalf("unexpected target identity %q", target)
		}

		cp, err := database.LoadTrafficCheckpoint(db, "inst-1", false)
		if err != nil || cp.Exists {
			t.Fatalf("missing checkpoint = %+v err=%v", cp, err)
		}
		digest1 := strings.Repeat("a", 64)
		digest2 := strings.Repeat("b", 64)
		if err := database.CreateTrafficCheckpoint(db, "inst-1", 100, digest1, 1000); err != nil {
			t.Fatal(err)
		}
		if err := database.CreateTrafficCheckpoint(db, "inst-1", 101, digest2, 1001); err == nil {
			t.Fatal("duplicate instance create was accepted")
		}
		cp, err = database.LoadTrafficCheckpoint(db, "inst-1", false)
		if err != nil || !cp.Exists || cp.LastBatchID != 100 || cp.LastDigest != digest1 || cp.Status != model.TrafficCheckpointActive {
			t.Fatalf("loaded checkpoint = %+v err=%v", cp, err)
		}
		if ok, err := database.AdvanceTrafficCheckpoint(db, "inst-1", 99, digest1, 100, digest2, 1002); err != nil || ok {
			t.Fatalf("wrong previous advance ok=%v err=%v", ok, err)
		}
		if ok, err := database.AdvanceTrafficCheckpoint(db, "inst-1", 100, digest1, 101, digest2, 1002); err != nil || !ok {
			t.Fatalf("advance failed ok=%v err=%v", ok, err)
		}
		if ok, err := database.AdvanceTrafficCheckpoint(db, "inst-1", 101, digest2, 103, strings.Repeat("c", 64), 1003); err == nil || ok {
			t.Fatalf("gap advance ok=%v err=%v, want error", ok, err)
		}
		if ok, err := database.AdvanceTrafficCheckpoint(db, "inst-1", 101, digest2, 102, "short", 1003); err == nil || ok {
			t.Fatalf("bad digest advance ok=%v err=%v", ok, err)
		}

		// Zero-watermark row can be initialized once.
		if err := db.Create(&model.TrafficCheckpoint{Instance: "inst-zero", Status: model.TrafficCheckpointActive}).Error; err != nil {
			t.Fatal(err)
		}
		if ok, err := database.InitializeTrafficCheckpoint(db, "inst-zero", 7, digest1, 2000); err != nil || !ok {
			t.Fatalf("initialize zero ok=%v err=%v", ok, err)
		}
		if ok, err := database.InitializeTrafficCheckpoint(db, "inst-zero", 8, digest2, 2001); err != nil || ok {
			t.Fatalf("second initialize ok=%v err=%v", ok, err)
		}

		if ok, err := database.RetireTrafficCheckpoint(db, "inst-1", 3000); err != nil || !ok {
			t.Fatalf("retire ok=%v err=%v", ok, err)
		}
		cp, _ = database.LoadTrafficCheckpoint(db, "inst-1", false)
		if cp.Status != model.TrafficCheckpointRetired || cp.LastBatchID != 101 || cp.LastDigest != digest2 {
			t.Fatalf("retired checkpoint = %+v", cp)
		}
		if ok, err := database.RetireTrafficCheckpoint(db, "inst-1", 3001); err != nil || ok {
			t.Fatalf("double retire ok=%v err=%v", ok, err)
		}

		// Usage + checkpoint rollback is atomic.
		c := mustClientRow(t, db, "atomic")
		if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
			t.Fatal(err)
		}
		err = db.Transaction(func(tx *gorm.DB) error {
			if _, err := database.ApplyUsageBatch(tx, []database.UsageBatchDelta{
				{ClientID: uint64(c.Id), Up: 5, Down: 6},
			}, database.UsageBatchOptions{SampledAtMillis: 1700000000000, CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}}); err != nil {
				return err
			}
			if err := database.CreateTrafficCheckpoint(tx, "inst-rollback", 1, digest1, 4000); err != nil {
				return err
			}
			return errors.New("injected rollback")
		})
		if err == nil {
			t.Fatal("rollback fixture returned nil")
		}
		usage, _ := database.LoadClientUsage(db, []uint{c.Id})
		if u := usage[c.Id]; u.TotalUp != 0 || u.TotalDown != 0 {
			t.Fatalf("rolled-back usage was committed: %+v", u)
		}
		cp, _ = database.LoadTrafficCheckpoint(db, "inst-rollback", false)
		if cp.Exists {
			t.Fatalf("rolled-back checkpoint was committed: %+v", cp)
		}
	})
}

func TestUsageBatchTargetIdentitySQLiteFileIdentityStableAcrossReopenAndReplacement(t *testing.T) {
	open := func(path string) (*gorm.DB, string) {
		db, err := gorm.Open(sqlite.Open(path+"?_busy_timeout=10000"), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatalf("open sqlite %s: %v", path, err)
		}
		id, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			t.Fatalf("target identity: %v", err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		return db, id
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "same-path.db")
	_, id1 := open(path)
	if !strings.HasPrefix(id1, "sqlite:") || !strings.Contains(id1, "#") {
		t.Fatalf("unexpected sqlite identity %q", id1)
	}
	orig := path + ".orig"
	if err := os.Rename(path, orig); err != nil {
		t.Fatal(err)
	}
	_, id2 := open(path)
	if id2 == id1 {
		t.Fatalf("same-path replacement kept identical target identity %q", id2)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(orig, path); err != nil {
		t.Fatal(err)
	}
	_, id3 := open(path)
	if id3 != id1 {
		t.Fatalf("reopening same sqlite file changed identity: %q != %q", id3, id1)
	}
}

func TestUsageBatchPGConcurrentDeleteMissingUsageInterleaving(t *testing.T) {
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	for _, seedUsage := range []bool{false, true} {
		name := "pg-race-missing-usage"
		if seedUsage {
			name = "pg-race-existing-usage"
		}
		t.Run(name, func(t *testing.T) {
			// Client exists; usage row is either absent (legacy/uninitialized)
			// or already present.
			c := model.Client{Name: name, Enable: true}
			if err := db.Create(&c).Error; err != nil {
				t.Fatal(err)
			}
			if seedUsage {
				if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 1, TotalDown: 2}).Error; err != nil {
					t.Fatal(err)
				}
			}
			// Hold the client row lock in tx1 so ApplyUsageBatch's ordered
			// client existence/lock query must wait; then delete the client and
			// commit.
			tx1 := db.Begin()
			if tx1.Error != nil {
				t.Fatal(tx1.Error)
			}
			var lockedID uint
			if err := tx1.Raw("SELECT id FROM clients WHERE id = ? FOR UPDATE", c.Id).Scan(&lockedID).Error; err != nil {
				tx1.Rollback()
				t.Fatal(err)
			}
			if lockedID != c.Id {
				tx1.Rollback()
				t.Fatalf("locked id = %d, want %d", lockedID, c.Id)
			}
			type applyOutcome struct {
				res database.UsageBatchResult
				err error
			}
			done := make(chan applyOutcome, 1)
			go func() {
				tx := db.Begin()
				if tx.Error != nil {
					done <- applyOutcome{err: tx.Error}
					return
				}
				res, err := database.ApplyUsageBatch(tx, []database.UsageBatchDelta{
					{ClientID: uint64(c.Id), Name: c.Name, Up: 5, Down: 6},
				}, database.UsageBatchOptions{
					SampledAtMillis: 1700000000123, CyclesKnown: true,
					SampleCycles: map[uint64]int64{uint64(c.Id): 0},
				})
				if err == nil {
					err = tx.Commit().Error
				} else {
					_ = tx.Rollback().Error
				}
				done <- applyOutcome{res: res, err: err}
			}()
			// Wait (bounded) until ApplyUsageBatch is actually waiting on the client row lock.
			deadline := time.Now().Add(5 * time.Second)
			waiting := false
			for time.Now().Before(deadline) {
				var count int64
				if err := db.Raw(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'`).Scan(&count).Error; err != nil {
					t.Fatal(err)
				}
				if count > 0 {
					waiting = true
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if !waiting {
				tx1.Rollback()
				t.Fatalf("ApplyUsageBatch did not wait on client row lock; outcome=%+v", <-done)
			}
			if err := tx1.Exec("DELETE FROM clients WHERE id = ?", c.Id).Error; err != nil {
				tx1.Rollback()
				t.Fatal(err)
			}
			if err := tx1.Commit().Error; err != nil {
				t.Fatal(err)
			}
			var outcome applyOutcome
			select {
			case outcome = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("ApplyUsageBatch did not finish after client delete")
			}
			if outcome.err != nil {
				t.Fatalf("ApplyUsageBatch after concurrent delete err = %v", outcome.err)
			}
			if outcome.res.UnassignedClients != 1 || outcome.res.UnassignedUp != 5 || outcome.res.UnassignedDown != 6 || outcome.res.ChangedClients != 0 {
				t.Fatalf("concurrent delete classification = %+v, want unassigned 1 client 5/6", outcome.res)
			}
			var usageRows int64
			if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", c.Id).Count(&usageRows).Error; err != nil {
				t.Fatal(err)
			}
			if usageRows != 0 {
				t.Fatalf("concurrent delete left %d usage rows", usageRows)
			}
			var orphan int64
			if err := db.Table("client_usage AS cu").Joins("LEFT JOIN clients AS c ON c.id = cu.client_id").Where("c.id IS NULL").Count(&orphan).Error; err != nil {
				t.Fatal(err)
			}
			if orphan != 0 {
				t.Fatalf("orphan usage rows = %d", orphan)
			}
		})
	}
}
