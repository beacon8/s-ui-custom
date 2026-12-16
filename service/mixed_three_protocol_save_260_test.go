package service

import (
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

type accountingRows260 struct {
	usage   map[uint]mixedTrafficPair260
	history map[historyKey260]mixedTrafficPair260
	rows    int
}

func readAccountingRows260(t *testing.T, db *gorm.DB) accountingRows260 {
	t.Helper()
	var usage []model.ClientUsage
	if err := db.Find(&usage).Error; err != nil {
		t.Fatal(err)
	}
	var history []model.Stats
	if err := db.Find(&history).Error; err != nil {
		t.Fatal(err)
	}
	observed := accountingRows260{usage: make(map[uint]mixedTrafficPair260), history: make(map[historyKey260]mixedTrafficPair260), rows: len(history)}
	for _, row := range usage {
		observed.usage[row.ClientId] = mixedTrafficPair260{row.TotalUp, row.TotalDown}
	}
	for _, row := range history {
		key := historyKey260{row.Resource, row.Tag}
		counts := observed.history[key]
		if row.Direction {
			counts[0] += row.Traffic
		} else {
			counts[1] += row.Traffic
		}
		observed.history[key] = counts
	}
	return observed
}

func TestMixedThreeProtocolSaveStats260(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		rollback bool
	}{
		{name: "rename_reuse"},
		{name: "confirmed_rollback_retry", rollback: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				t.Setenv("SUI_DB_FOLDER", t.TempDir())
				fixture := prepareMixedPanel260(t)
				if active := fixture.tracker.Sessions(); len(active) != 0 {
					t.Fatalf("expected all old and new connections closed before settlement: %v", active)
				}
				db := fixture.db
				wantAlice := sumMixed260(mixedTrafficPair260{33, 37}, fixture.httpBefore, fixture.httpAfter)
				wantReused := sumMixed260(mixedTrafficPair260{5, 7}, fixture.httpReuse)
				if wantAlice != (mixedTrafficPair260{229, 176}) || wantReused != (mixedTrafficPair260{103, 81}) || fixture.staticHTTP != (mixedTrafficPair260{98, 73}) {
					t.Fatalf("three-protocol fixture changed: A=%v C=%v static=%v", wantAlice, wantReused, fixture.staticHTTP)
				}
				wantBilled := sumMixed260(wantAlice, wantReused)
				want := fixture.expectedHistory()
				stats := &StatsService{}
				if scenario.rollback {
					const bucketSeconds = 60
					confirmed := errors.New("260 test explicitly rolled back the database transaction")
					saved := statsCommit
					defer func() { statsCommit = saved }()
					statsCommit = func(tx *gorm.DB) error {
						var historyRows int64
						if err := tx.Model(&model.Stats{}).Count(&historyRows).Error; err != nil || historyRows != int64(2*len(want)) {
							return fmt.Errorf("expected pending history writes before rollback: rows=%d err=%v", historyRows, err)
						}
						var totals struct{ Up, Down int64 }
						if err := tx.Model(&model.ClientUsage{}).Select("COALESCE(SUM(total_up),0) AS up, COALESCE(SUM(total_down),0) AS down").Scan(&totals).Error; err != nil || (mixedTrafficPair260{totals.Up, totals.Down}) != wantBilled {
							return fmt.Errorf("expected the full usage write before rollback: totals=%+v err=%v", totals, err)
						}
						if err := tx.Rollback().Error; err != nil {
							return err
						}
						return confirmed
					}
					err := stats.SaveStats(true, bucketSeconds)
					statsCommit = saved
					if !errors.Is(err, confirmed) || statsCommitBarrier() != nil {
						t.Fatalf("expected a confirmed database rollback eligible for retry: %v", err)
					}
					rolledBack := readAccountingRows260(t, db)
					if rolledBack.rows != 0 {
						t.Fatalf("rollback left history: %v", rolledBack.history)
					}
					for id, usage := range rolledBack.usage {
						if usage != (mixedTrafficPair260{}) {
							t.Fatalf("rollback left client %d usage %v", id, usage)
						}
					}
					t.Log("the real transaction rolled back confirmed usage and history writes; database has zero usage and no history before retry")
				}
				if err := stats.SaveStats(true, 60); err != nil {
					t.Fatal(err)
				}
				observed := readAccountingRows260(t, db)
				if !maps.Equal(observed.history, want) || observed.rows != len(want)*2 {
					t.Errorf("committed history=%v (%d rows), want %v", observed.history, observed.rows, want)
				}
				a, b, c := observed.usage[fixture.alice.Id], observed.usage[fixture.idle.Id], observed.usage[fixture.reused.Id]
				t.Logf("actual committed ownership IDs %d/%d/%d up/down A=%v B=%v C=%v; static history only=%v; history=%v", fixture.alice.Id, fixture.idle.Id, fixture.reused.Id, a, b, c, fixture.staticHTTP, observed.history)
				for id := range observed.usage {
					if id != fixture.alice.Id && id != fixture.idle.Id && id != fixture.reused.Id {
						t.Fatalf("unexpected usage row for %d", id)
					}
				}
				if a != wantAlice || b != (mixedTrafficPair260{}) || c != wantReused {
					t.Errorf("wrong stable ownership after commit: A=%v B=%v C=%v, want A=%v B=[0 0] C=%v", a, b, c, wantAlice, wantReused)
				}
				for round := 1; round <= 2; round++ {
					if err := stats.SaveStats(true, 60); err != nil {
						t.Fatal(err)
					}
					quiet := readAccountingRows260(t, db)
					if quiet.rows != observed.rows || !maps.Equal(quiet.usage, observed.usage) || !maps.Equal(quiet.history, observed.history) {
						t.Fatalf("empty round %d changed committed state: old=%+v new=%+v", round, observed, quiet)
					}
				}
				if paths := audit252RecordPaths(t); len(paths) != 0 {
					t.Fatalf("confirmed credentials and static HTTP filled the retention queue: %v", paths)
				}
				t.Log("two empty samples made no additional database changes")
			})
		})
	}
}
