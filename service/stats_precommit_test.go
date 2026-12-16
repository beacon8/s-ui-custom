package service

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestSaveStatsPrecommitPanic(t *testing.T) {
	for _, phase := range []struct{ name, callback string }{
		{"before_history_insert", "before"},
		{"after_history_insert", "after"},
	} {
		t.Run(phase.name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := manualResetSimpleDB(t)
				tracker := legacyResetTestTracker(t)
				client := createClient(t, db, &model.Client{Name: "stats-precommit-panic", Enable: true})
				stats := &StatsService{}
				pool, err := db.DB()
				if err != nil {
					t.Fatal(err)
				}
				const denied = "stats precommit history failure"
				exec := func(query string) {
					t.Helper()
					if err := db.Exec(query).Error; err != nil {
						t.Fatal(err)
					}
				}
				sqlite := db.Dialector.Name() == "sqlite"
				if sqlite {
					exec(`CREATE TRIGGER stats_precommit_abort BEFORE INSERT ON stats BEGIN SELECT RAISE(ABORT, '` + denied + `'); END`)
				} else {
					exec(`CREATE FUNCTION stats_precommit_abort() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION '` + denied + `'; END; $$`)
					exec(`CREATE TRIGGER stats_precommit_abort BEFORE INSERT ON stats FOR EACH ROW EXECUTE FUNCTION stats_precommit_abort()`)
				}
				injectLegacyResetTraffic(t, tracker, client, 3, 4)
				if err := stats.SaveStats(true, 60); err == nil || !strings.Contains(err.Error(), denied) {
					t.Fatalf("real history SQL error: %v", err)
				}
				if sqlite {
					exec(`DROP TRIGGER stats_precommit_abort`)
				} else {
					exec(`DROP TRIGGER stats_precommit_abort ON stats`)
					exec(`DROP FUNCTION stats_precommit_abort()`)
				}
				statsMu.Lock()
				oldDelta := pendingUsage[client.Id]
				oldProjection := onlineResources
				statsMu.Unlock()
				if oldDelta == nil || oldDelta.Up != 3 || oldDelta.Down != 4 {
					t.Fatalf("ordinary rollback lost previous pending: %+v", oldDelta)
				}

				injected := errors.New("stats history callback panic")
				const callback = "stats_precommit_history_panic"
				var active gorm.TxCommitter
				var historyID uint64
				callbacks := db.Callback().Create()
				register := callbacks.Before("gorm:create").Register
				if phase.callback == "after" {
					register = callbacks.After("gorm:create").Register
				}
				if err := register(callback, func(tx *gorm.DB) {
					if tx.Statement.Table == "stats" {
						active, _ = tx.Statement.ConnPool.(gorm.TxCommitter)
						if rows, ok := tx.Statement.Dest.(*[]model.Stats); ok && len(*rows) > 0 {
							historyID = (*rows)[0].Id
						}
						panic(injected)
					}
				}); err != nil {
					t.Fatal(err)
				}
				injectLegacyResetTraffic(t, tracker, client, 5, 7)
				got := func() (value any) {
					defer func() { value = recover() }()
					_ = stats.SaveStats(true, 60)
					return nil
				}()
				inUse := pool.Stats().InUse
				if active != nil && inUse != 0 {
					// Release a leaked transaction in the failing baseline only.
					_ = active.Rollback()
				}
				if err := db.Callback().Create().Remove(callback); err != nil {
					t.Fatal(err)
				}
				if got != injected || active == nil {
					t.Fatalf("history callback panic = %v, want %v", got, injected)
				}
				if inUse != 0 {
					t.Errorf("history panic stranded %d SQL connections", inUse)
				}
				if phase.callback == "after" && historyID == 0 {
					t.Error("post-insert panic occurred before GORM populated history IDs")
				}
				if !legacyStatsSettlementMu.TryLock() {
					t.Fatal("history panic stranded the legacy settlement lock")
				}
				legacyStatsSettlementMu.Unlock()
				statsMu.Lock()
				keptDelta, projection := pendingUsage[client.Id], onlineResources
				for _, row := range pendingStats {
					if row.Id != 0 {
						t.Errorf("retry retained a rolled-back history ID: %d", row.Id)
					}
				}
				statsMu.Unlock()
				if keptDelta == nil || keptDelta.Up != 8 || keptDelta.Down != 11 || projection != oldProjection {
					t.Errorf("lost merged pending or changed projection: pending=%+v", keptDelta)
				}
				if err := statsCommitBarrier(); err != nil {
					t.Fatalf("confirmed rollback blocked retry: %v", err)
				}
				check := func(up, down int64) {
					t.Helper()
					u := clientTxnUsage(t, db, client.Id)
					if u.TotalUp != up || u.TotalDown != down {
						t.Errorf("usage = %d/%d, want %d/%d", u.TotalUp, u.TotalDown, up, down)
					}
					var history int64
					if err := db.Raw("SELECT COALESCE(SUM(traffic), 0) FROM stats WHERE resource = ? AND tag = ?", "user", client.Name).Scan(&history).Error; err != nil {
						t.Fatal(err)
					}
					if history != up+down {
						t.Errorf("history = %d, want %d", history, up+down)
					}
				}
				check(0, 0)
				for range 2 {
					if err := stats.SaveStats(true, 60); err != nil {
						t.Fatal(err)
					}
					check(8, 11)
				}
			})
		})
	}
}

func TestSaveStatsPrecommitUnconfirmedRollback(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		client := createClient(t, db, &model.Client{Name: "stats-precommit-cleanup", Enable: true})
		stats := &StatsService{}
		injected := errors.New("stats history write error")
		const callback = "stats_precommit_rollback_unconfirmed"
		if err := db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Table == "stats" {
				// End the real transaction outside the production cleanup code.
				// The subsequent ErrTxDone cannot serve as rollback proof there.
				if err := tx.Statement.ConnPool.(gorm.TxCommitter).Rollback(); err != nil {
					panic(err)
				}
				_ = tx.AddError(injected)
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Create().Remove(callback) })
		injectLegacyResetTraffic(t, tracker, client, 5, 7)
		if err := stats.SaveStats(true, 60); err != errStatsCommitUnknown {
			t.Fatalf("unconfirmed rollback did not block accounting: %v", err)
		}
		if err := statsCommitBarrier(); !errors.Is(err, injected) || !errors.Is(err, sql.ErrTxDone) {
			t.Fatalf("unconfirmed rollback did not retain its causes: %v", err)
		}
		statsMu.Lock()
		retained, retryCount := uncertainStatsCommit, len(pendingStats)+len(pendingUsage)
		statsMu.Unlock()
		if retained == nil || retained.db != db || retryCount != 0 {
			t.Fatalf("unconfirmed rollback did not retain separate original batch: retained=%+v retryCount=%d", retained, retryCount)
		}
		if d := retained.usage[client.Id]; d == nil || d.Up != 5 || d.Down != 7 {
			t.Fatalf("retained delta = %+v, want 5/7", d)
		}
		if err := stats.SaveStats(true, 60); err != errStatsCommitUnknown {
			t.Fatalf("next sample bypassed the barrier: %v", err)
		}
		if u := clientTxnUsage(t, db, client.Id); u.TotalUp != 0 || u.TotalDown != 0 {
			t.Fatalf("unconfirmed rollback credited usage: %+v", u)
		}
	})
}
