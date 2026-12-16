package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestSaveStatsBatchRejectsShortLiveWrites(t *testing.T) {
	for _, action := range []string{"deleted", "INSERT", "UPDATE"} {
		t.Run(action, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := setupTrafficAccountingDB(t)
				isolateSaveStatsBatch(t)
				const n = 102
				clients, identity, drained := seedSaveStatsBatch(t, db, n)
				deleted, target := clients[n-2].Id, clients[n-1].Id
				if err := db.Delete(&clients[n-2]).Error; err != nil {
					t.Fatal(err)
				}
				var existing model.ClientUsage
				if action == "UPDATE" {
					existing = model.ClientUsage{ClientId: target, TotalUp: 90, TotalDown: 110, BaseUp: 80, BaseDown: 90, OnlineAt: 1}
					if err := db.Create(&existing).Error; err != nil {
						t.Fatal(err)
					}
				}
				counter := &trafficSQLCounter{}
				counted := db.Session(&gorm.Session{Logger: counter})
				const bucket = int64(1 << 40)
				s := &StatsService{}
				if action == "deleted" {
					if err := s.saveStatsDrained(counted, identity, drained, true, bucket); err != nil || counter.total() != 4 {
						t.Fatalf("partial deletion: SQL=%d err=%v", counter.total(), err)
					}
				} else {
					drop := installSaveStatsUsageSkip(t, db, action, target)
					err := s.saveStatsDrained(counted, identity, drained, true, bucket)
					if err == nil || !strings.Contains(err.Error(), "affected 0 rows for 1 live clients") || counter.total() != 3 {
						t.Fatalf("short second chunk: SQL=%d err=%v", counter.total(), err)
					}
					if len(pendingUsage) != n || len(pendingStats) != 2*n {
						t.Fatalf("pending usage=%d history=%d", len(pendingUsage), len(pendingStats))
					}
					var rows []model.ClientUsage
					if err := db.Find(&rows).Error; err != nil {
						t.Fatal(err)
					}
					if action == "UPDATE" && (len(rows) != 1 || rows[0] != existing) || action == "INSERT" && len(rows) != 0 {
						t.Fatalf("usage changed after failed write: rows=%d", len(rows))
					}
					assertSaveStatsBatchHistory(t, db, nil)
					at := pendingUsage[target].OnlineAt
					if err := db.Exec(drop).Error; err != nil {
						t.Fatal(err)
					}
					counter.reset()
					if err := s.saveStatsDrained(counted, nil, nil, true, bucket); err != nil || counter.total() != 4 {
						t.Fatalf("empty-input replay: SQL=%d err=%v", counter.total(), err)
					}
					usage, err := database.LoadClientUsage(db, []uint{target})
					if err != nil || usage[target].OnlineAt != at {
						t.Fatalf("replay online_at=%d want=%d err=%v", usage[target].OnlineAt, at, err)
					}
				}
				assertSaveStatsBatchHistory(t, db, drained)
				var final []model.ClientUsage
				if err := db.Order("client_id").Find(&final).Error; err != nil || len(final) != n-1 {
					t.Fatalf("final usage rows=%d err=%v", len(final), err)
				}
				for i, row := range final {
					if clients[i].Id == deleted {
						i++
					}
					if row.ClientId != clients[i].Id || row.TotalUp != 90+drained[2*i].Traffic || row.TotalDown != 110+drained[2*i+1].Traffic {
						t.Fatalf("incorrect usage at index %d: %+v", i, row)
					}
				}
				counter.reset()
				if err := s.saveStatsDrained(counted, nil, nil, true, bucket); err != nil || counter.total() != 0 || len(pendingUsage) != 0 || len(pendingStats) != 0 {
					t.Fatalf("empty follow-up: SQL=%d err=%v", counter.total(), err)
				}
				assertSaveStatsBatchHistory(t, db, drained)
			})
		})
	}
}

func installSaveStatsUsageSkip(t *testing.T, db *gorm.DB, action string, target uint) string {
	t.Helper()
	trigger := fmt.Sprintf("CREATE TRIGGER skip_client_usage BEFORE %s ON client_usage FOR EACH ROW WHEN (NEW.client_id = %d) ", action, target)
	drop := "DROP TRIGGER skip_client_usage"
	if db.Dialector.Name() == "postgres" {
		if err := db.Exec(`CREATE FUNCTION skip_client_usage() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`).Error; err != nil {
			t.Fatal(err)
		}
		trigger += "EXECUTE FUNCTION skip_client_usage()"
		drop += " ON client_usage"
	} else {
		trigger += "BEGIN SELECT RAISE(IGNORE); END"
	}
	if err := db.Exec(trigger).Error; err != nil {
		t.Fatal(err)
	}
	return drop
}
