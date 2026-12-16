package service

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func seedSaveStatsBatch(t *testing.T, db *gorm.DB, n int) ([]model.Client, map[string]uint, []model.Stats) {
	t.Helper()
	clients := make([]model.Client, n)
	for i := range clients {
		clients[i] = model.Client{Name: "batch-" + strconv.Itoa(i), TotalUp: 80, TotalDown: 90, Up: 10, Down: 20}
	}
	if err := db.CreateInBatches(&clients, 20).Error; err != nil {
		t.Fatal(err)
	}
	identity := make(map[string]uint, n)
	var drained []model.Stats
	for i, client := range clients {
		identity[client.Name] = client.Id
		drained = append(drained,
			model.Stats{Resource: "user", Tag: client.Name, Direction: true, Traffic: int64(i + 1)},
			model.Stats{Resource: "user", Tag: client.Name, Traffic: int64(i + 2)},
		)
	}
	return clients, identity, drained
}

func isolateSaveStatsBatch(t *testing.T) {
	t.Helper()
	statsMu.Lock()
	oldStats, oldUsage, oldOnline := pendingStats, pendingUsage, onlineResources
	pendingStats, pendingUsage = nil, nil
	statsMu.Unlock()
	t.Cleanup(func() {
		statsMu.Lock()
		pendingStats, pendingUsage, onlineResources = oldStats, oldUsage, oldOnline
		statsMu.Unlock()
	})
}

func TestSaveStatsBatchSQLCountsAndLegacyProjection(t *testing.T) {
	for _, n := range []int{1, 100, 101, 1000} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := setupTrafficAccountingDB(t)
				isolateSaveStatsBatch(t)
				clients, identity, drained := seedSaveStatsBatch(t, db, n)
				ids := make([]uint, n)
				for i, c := range clients {
					ids[i] = c.Id
				}
				if n > 1 {
					// Existing row has already reset. The first row still needs legacy initialization.
					if err := db.Transaction(func(tx *gorm.DB) error { return database.ResetClientUsage(tx, ids[1:2]) }); err != nil {
						t.Fatal(err)
					}
				}
				const bucketSize = int64(1 << 40) // all attempts land in the same bucket
				counter := &trafficSQLCounter{}
				counted := db.Session(&gorm.Session{Logger: counter})
				tx := counted.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				defer tx.Rollback()
				for i, id := range ids {
					if err := database.ApplyClientUsageDelta(tx, id, drained[i*2].Traffic, drained[i*2+1].Traffic, int64(100+i)); err != nil {
						t.Fatal(err)
					}
				}
				oldUsageSQL := counter.total()
				if err := upsertStats(tx, append([]model.Stats(nil), drained...), 0); err != nil {
					t.Fatal(err)
				}
				oldTotalSQL := counter.total()
				want, err := database.LoadClientUsage(tx, ids)
				if err != nil || len(want) != n {
					t.Fatalf("legacy usage rows=%d n=%d err=%v", len(want), n, err)
				}
				if err := tx.Rollback().Error; err != nil {
					t.Fatal(err)
				}

				// Simulate samples from a previous failed round. The last user also
				// has fresh traffic on retry and gets this round's timestamp.
				pendingStats = drained[:len(drained)-1]
				pendingUsage = make(map[uint]*pendingUserDelta, n)
				for i, id := range ids {
					pendingUsage[id] = &pendingUserDelta{ClientId: id, Up: drained[i*2].Traffic, Down: drained[i*2+1].Traffic, OnlineAt: int64(100 + i)}
				}
				lastID := ids[n-1]
				pendingUsage[lastID].Down = 0
				counter.reset()
				before := time.Now().Unix()
				if err := (&StatsService{}).saveStatsDrained(counted, identity, drained[len(drained)-1:], true, bucketSize); err != nil {
					t.Fatal(err)
				}
				newTotalSQL := counter.total()
				historySQL := (2*n + statsInsertBatch - 1) / statsInsertBatch
				if 2*n > statsInsertBatch {
					historySQL++ // GORM opens a savepoint for the multiple history inserts.
				}
				newUsageSQL := newTotalSQL - historySQL
				if oldUsageSQL != n || oldTotalSQL != n+historySQL || newUsageSQL != (n+99)/100 {
					t.Fatalf("usage SQL=%d→%d total SQL=%d→%d for n=%d", oldUsageSQL, newUsageSQL, oldTotalSQL, newTotalSQL, n)
				}
				t.Logf("users=%d usage_sql=%d→%d save_drained_sql=%d→%d", n, oldUsageSQL, newUsageSQL, oldTotalSQL, newTotalSQL)
				got, err := database.LoadClientUsage(db, ids)
				if err != nil {
					t.Fatal(err)
				}
				if at := got[lastID].OnlineAt; at < before || at > time.Now().Unix() {
					t.Fatalf("fresh sample online_at=%d outside save window", at)
				}
				lastExpected := want[lastID]
				lastExpected.OnlineAt = got[lastID].OnlineAt
				want[lastID] = lastExpected
				if !reflect.DeepEqual(got, want) {
					for _, id := range ids {
						if got[id] != want[id] {
							t.Fatalf("id=%d got=%+v want=%+v", id, got[id], want[id])
						}
					}
					t.Fatal("unexpected usage rows")
				}
				assertSaveStatsBatchHistory(t, db, drained)
				counter.reset()
				if err := (&StatsService{}).saveStatsDrained(counted, identity, nil, true, bucketSize); err != nil || counter.total() != 0 {
					t.Fatalf("empty save SQL=%d err=%v", counter.total(), err)
				}
				assertSaveStatsBatchHistory(t, db, drained)
			})
		})
	}
}

func assertSaveStatsBatchHistory(t *testing.T, db *gorm.DB, want []model.Stats) {
	t.Helper()
	var got []model.Stats
	if err := db.Find(&got).Error; err != nil {
		t.Fatal(err)
	}
	type key struct {
		tag string
		up  bool
	}
	remaining := make(map[key]int64, len(want))
	for _, row := range want {
		remaining[key{row.Tag, row.Direction}] = row.Traffic
	}
	for _, row := range got {
		k := key{row.Tag, row.Direction}
		if row.Resource != "user" || row.DateTime != 0 || remaining[k] != row.Traffic {
			t.Fatalf("unexpected history row %+v", row)
		}
		delete(remaining, k)
	}
	if len(remaining) != 0 {
		t.Fatalf("%d history rows missing", len(remaining))
	}
}

func TestSaveStatsBatchLateUsageAndHistoryFailureRollback(t *testing.T) {
	for _, table := range []string{"client_usage", "stats"} {
		t.Run(table, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := setupTrafficAccountingDB(t)
				isolateSaveStatsBatch(t)
				const n = 101
				clients, identity, drained := seedSaveStatsBatch(t, db, n)
				condition := "NEW.tag = 'batch-100'"
				if table == "client_usage" {
					condition = fmt.Sprintf("NEW.client_id = %d", clients[n-1].Id)
				}
				trigger := "CREATE TRIGGER fail_stats_batch BEFORE INSERT ON " + table + " FOR EACH ROW WHEN (" + condition + ") "
				drop := "DROP TRIGGER fail_stats_batch"
				if db.Dialector.Name() == "postgres" {
					if err := db.Exec(`CREATE FUNCTION fail_stats_batch() RETURNS trigger LANGUAGE plpgsql AS $$
						BEGIN RAISE EXCEPTION 'batch fault'; END $$`).Error; err != nil {
						t.Fatal(err)
					}
					trigger += "EXECUTE FUNCTION fail_stats_batch()"
					drop += " ON " + table
				} else {
					trigger += "BEGIN SELECT RAISE(ABORT, 'batch fault'); END"
				}
				if err := db.Exec(trigger).Error; err != nil {
					t.Fatal(err)
				}
				counter := &trafficSQLCounter{}
				counted := db.Session(&gorm.Session{Logger: counter})
				service := &StatsService{}
				const bucketSize = int64(1 << 40)
				err := service.saveStatsDrained(counted, identity, drained, true, bucketSize)
				if err == nil || !strings.Contains(err.Error(), "batch fault") {
					t.Fatalf("expected injected failure, got %v", err)
				}
				wantSQL := 2
				if table == "stats" {
					wantSQL++
				}
				if counter.total() != wantSQL || len(pendingUsage) != n || len(pendingStats) != 2*n {
					t.Fatalf("failed save statements=%d pending usage=%d history=%d", counter.total(), len(pendingUsage), len(pendingStats))
				}
				var usageRows int64
				if err := db.Model(&model.ClientUsage{}).Count(&usageRows).Error; err != nil || usageRows != 0 {
					t.Fatalf("usage after failed save: rows=%d err=%v", usageRows, err)
				}
				assertSaveStatsBatchHistory(t, db, nil)
				if err := db.Exec(drop).Error; err != nil {
					t.Fatal(err)
				}
				if err := service.saveStatsDrained(db, nil, nil, true, bucketSize); err != nil {
					t.Fatal(err)
				}
				var rows []model.ClientUsage
				if err := db.Order("client_id").Find(&rows).Error; err != nil || len(rows) != n {
					t.Fatalf("usage after retry: rows=%d err=%v", len(rows), err)
				}
				for i, row := range rows {
					if row.ClientId != clients[i].Id || row.TotalUp != 90+int64(i+1) || row.TotalDown != 110+int64(i+2) || row.OnlineAt <= 0 {
						t.Fatalf("unexpected usage after retry: %+v", row)
					}
				}
				assertSaveStatsBatchHistory(t, db, drained)
				if len(pendingUsage) != 0 || len(pendingStats) != 0 {
					t.Fatal("retry did not clear pending data")
				}
			})
		})
	}
}

func TestSaveStatsBatchSkipsDeletedIDsAndValidatesDeltas(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		clients, _, _ := seedSaveStatsBatch(t, db, 2)
		live, deleted := clients[0].Id, clients[1].Id
		orphan := model.ClientUsage{ClientId: deleted, TotalUp: 10, TotalDown: 20, OnlineAt: 30}
		if err := db.Delete(&clients[1]).Error; err != nil {
			t.Fatal(err)
		}
		// Simulate residual usage in an imported legacy database. Production
		// schemas reject manufacturing this row, so remove the guard only in
		// this disposable fixture after the client has been deleted.
		removeGuard := "DROP TRIGGER trg_client_usage_client_insert"
		if db.Dialector.Name() == "postgres" {
			removeGuard = "ALTER TABLE client_usage DROP CONSTRAINT fk_client_usage_client"
		}
		if err := db.Exec(removeGuard).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&orphan).Error; err != nil {
			t.Fatal(err)
		}
		for _, invalid := range [][]database.ClientUsageDelta{
			{{ClientId: live, Up: math.MaxInt64}, {ClientId: live, Up: 1}},
			{{ClientId: live, Up: 1}, {ClientId: deleted, Down: -1}},
		} {
			count := &trafficSQLCounter{}
			counted := db.Session(&gorm.Session{Logger: count})
			if err := counted.Transaction(func(tx *gorm.DB) error { return database.ApplyClientUsageDeltas(tx, invalid) }); err == nil || count.total() != 0 {
				t.Fatalf("invalid delta wrote %d statements or failed to return error", count.total())
			}
		}
		for _, at := range []int64{-5, 0, 4} {
			deltas := []database.ClientUsageDelta{
				{ClientId: live, Up: 3, Down: 4, OnlineAt: at}, {ClientId: deleted, Up: 90, OnlineAt: 100},
			}
			if err := db.Transaction(func(tx *gorm.DB) error { return database.ApplyClientUsageDeltas(tx, deltas) }); err != nil {
				t.Fatal(err)
			}
			rows, err := database.LoadClientUsage(db, []uint{live, deleted})
			if err != nil {
				t.Fatal(err)
			}
			wantAt := at
			if at == 0 {
				wantAt = -5 // a zero delta timestamp preserves the previous timestamp
			}
			if rows[live].OnlineAt != wantAt || rows[deleted] != orphan {
				t.Fatalf("live timestamp=%d want=%d, residual usage=%+v", rows[live].OnlineAt, wantAt, rows[deleted])
			}
		}
	})
}

func TestSaveStatsBatchPGDeleteAndResetInterleaving(t *testing.T) {
	for _, op := range []string{"delete", "reset"} {
		t.Run(op, func(t *testing.T) {
			withClientTxnPGDB(t, func(t *testing.T, db *gorm.DB) {
				clients, _, _ := seedSaveStatsBatch(t, db, 2)
				first, second := clients[0].Id, clients[1].Id
				if op == "reset" {
					if err := db.Create(&model.ClientUsage{ClientId: first, TotalUp: 100, TotalDown: 200}).Error; err != nil {
						t.Fatal(err)
					}
				}
				holder := db.Begin()
				if holder.Error != nil {
					t.Fatal(holder.Error)
				}
				defer holder.Rollback()
				holderPID, err := clientTxnCapturePGPID(holder)
				if err != nil {
					t.Fatal(err)
				}
				if op == "delete" {
					err = lockClientResourceRows(holder, []uint{first})
				} else {
					err = database.ResetClientUsage(holder, []uint{first})
				}
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				waiter := db.WithContext(ctx).Begin()
				if waiter.Error != nil {
					t.Fatal(waiter.Error)
				}
				waiterPID, err := clientTxnCapturePGPID(waiter)
				if err != nil {
					waiter.Rollback()
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					defer waiter.Rollback()
					err := database.ApplyClientUsageDeltas(waiter, []database.ClientUsageDelta{
						{ClientId: second, Up: 7, OnlineAt: 300}, {ClientId: first, Up: 5, Down: 6, OnlineAt: 200},
					})
					if err == nil {
						err = waiter.Commit().Error
					}
					done <- err
				}()
				for {
					var blocked bool
					if err := db.WithContext(ctx).Raw(`SELECT pg_blocking_pids(?) = ARRAY[CAST(? AS INTEGER)]`, waiterPID, holderPID).Scan(&blocked).Error; err != nil {
						t.Fatalf("no observed wait on %s holder: %v", op, err)
					}
					if blocked {
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				if op == "delete" {
					// The reverse input order must not lock the higher id first.
					var locked uint
					if err := db.WithContext(ctx).Raw("SELECT id FROM clients WHERE id = ? FOR UPDATE NOWAIT", second).Scan(&locked).Error; err != nil || locked != second {
						t.Fatalf("higher client id was locked before lower id: %v", err)
					}
					if _, _, err := (&ClientService{}).DeleteClients(holder, []uint{first}); err != nil {
						t.Fatal(err)
					}
				}
				if err := holder.Commit().Error; err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				rows, err := database.LoadClientUsage(db, []uint{first, second})
				if err != nil || rows[second].TotalUp != 97 || rows[second].OnlineAt != 300 {
					t.Fatalf("usage for independent client=%+v err=%v", rows[second], err)
				}
				if op == "delete" {
					if _, exists := rows[first]; exists {
						t.Fatal("deleted client left an orphan usage row")
					}
				} else if got := rows[first]; got != (model.ClientUsage{ClientId: first, TotalUp: 105, TotalDown: 206, BaseUp: 100, BaseDown: 200, OnlineAt: 200, Cycle: 1}) {
					t.Fatalf("usage after reset and accounting: %+v", got)
				}
				t.Logf("postgres verified %s holder blocks usage batch and final usage is consistent", op)
			})
		})
	}
}
