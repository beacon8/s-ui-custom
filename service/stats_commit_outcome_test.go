package service

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

type statsLostDriverACK struct {
	gorm.TxCommitter
	lost error
}

func (tx statsLostDriverACK) Commit() error {
	if err := tx.TxCommitter.Commit(); err != nil {
		return err
	}
	return tx.lost
}

func TestSaveStatsCommitOutcome(t *testing.T) {
	for _, history := range []bool{false, true} {
		t.Run(fmt.Sprintf("history_%t", history), func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := setupTrafficAccountingDB(t)
				client := model.Client{Name: "stats-commit", Enable: true}
				if err := db.Create(&client).Error; err != nil {
					t.Fatal(err)
				}
				previousCommit := statsCommit
				statsMu.Lock()
				previousStats, previousUsage, previousOnline := pendingStats, pendingUsage, onlineResources
				previousUncertain := uncertainStatsCommit
				pendingStats, pendingUsage, onlineResources, uncertainStatsCommit = nil, nil, &onlines{}, nil
				statsMu.Unlock()
				t.Cleanup(func() {
					statsCommit = previousCommit
					statsMu.Lock()
					pendingStats, pendingUsage, onlineResources = previousStats, previousUsage, previousOnline
					uncertainStatsCommit = previousUncertain
					statsMu.Unlock()
				})

				identity := map[string]uint{client.Name: client.Id}
				save := func(batch []model.Stats) error {
					return (&StatsService{}).saveStatsDrained(db, identity, batch, history, 60)
				}
				traffic := func(up, down int64) []model.Stats {
					return []model.Stats{
						{Resource: "user", Tag: client.Name, Direction: true, Traffic: up},
						{Resource: "user", Tag: client.Name, Direction: false, Traffic: down},
					}
				}
				check := func(up, down int64) {
					t.Helper()
					var usage model.ClientUsage
					if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
						t.Fatal(err)
					}
					if usage.TotalUp != up || usage.TotalDown != down {
						t.Fatalf("usage = %d/%d, want %d/%d", usage.TotalUp, usage.TotalDown, up, down)
					}
					var rows []model.Stats
					if err := db.Where("resource = ? AND tag = ?", "user", client.Name).Find(&rows).Error; err != nil {
						t.Fatal(err)
					}
					var historyUp, historyDown int64
					for _, row := range rows {
						if row.Direction {
							historyUp += row.Traffic
						} else {
							historyDown += row.Traffic
						}
					}
					if !history {
						up, down = 0, 0
					}
					if historyUp != up || historyDown != down || (!history && len(rows) != 0) {
						t.Fatalf("history = %d/%d (%d rows), want %d/%d", historyUp, historyDown, len(rows), up, down)
					}
				}

				lost := errors.New("commit confirmation lost")
				statsCommit = func(tx *gorm.DB) error {
					if err := tx.Commit().Error; err != nil {
						t.Fatal(err)
					}
					return lost
				}
				if err := save(traffic(3, 4)); !errors.Is(err, lost) {
					t.Fatalf("lost commit confirmation: %v", err)
				}
				check(3, 4)
				if err := statsCommitBarrier(); err != nil {
					t.Fatalf("successful commit blocked accounting: %v", err)
				}
				statsCommit = previousCommit
				if err := save(nil); err != nil {
					t.Fatal(err)
				}
				check(3, 4)

				rolledBack := errors.New("commit was not attempted")
				statsCommit = func(*gorm.DB) error { return rolledBack }
				if err := save(traffic(5, 6)); !errors.Is(err, rolledBack) {
					t.Fatalf("expected rollback error, got %v", err)
				}
				check(3, 4)
				if err := statsCommitBarrier(); err != nil {
					t.Fatalf("confirmed rollback blocked accounting: %v", err)
				}
				statsCommit = previousCommit
				if err := save(nil); err != nil {
					t.Fatal(err)
				}
				check(8, 10)
				if err := save(traffic(7, 8)); err != nil {
					t.Fatal(err)
				}
				check(15, 18)

				publishOnlineResources(&onlines{User: []string{"previous-snapshot"}})
				statsMu.Lock()
				oldProjection := onlineResources
				statsMu.Unlock()
				statsCommit = func(tx *gorm.DB) error {
					receipt := tx.Statement.ConnPool.(*statsCommitReceipt)
					receipt.TxCommitter = statsLostDriverACK{TxCommitter: receipt.TxCommitter, lost: lost}
					return tx.Commit().Error
				}
				err := save(traffic(9, 10))
				if !errors.Is(err, errStatsCommitUnknown) || !errors.Is(err, lost) || !errors.Is(err, sql.ErrTxDone) {
					t.Fatalf("uncertain commit error = %v", err)
				}
				check(24, 28)
				if gateErr := statsCommitBarrier(); gateErr != err {
					t.Fatalf("uncertain commit barrier = %v, want %v", gateErr, err)
				}
				statsMu.Lock()
				retained, projection := uncertainStatsCommit, onlineResources
				pendingCount := len(pendingStats) + len(pendingUsage)
				statsMu.Unlock()
				if projection != oldProjection || pendingCount != 0 {
					t.Fatalf("uncertain commit changed projection or enqueued replay: projection=%+v pending=%d", projection, pendingCount)
				}
				if retained == nil || retained.db != db || retained.writeHistory != history ||
					len(retained.stats) != 2 || len(retained.usage) != 1 ||
					(history && (retained.historyBucket <= 0 || retained.historyBucket%60 != 0)) ||
					(!history && retained.historyBucket != 0) {
					t.Fatalf("original batch not retained with target and history options: %+v", retained)
				}
				if delta := retained.usage[client.Id]; delta == nil || delta.Up != 9 || delta.Down != 10 || delta.OnlineAt <= 0 {
					t.Fatalf("retained usage = %+v", delta)
				}
				for _, stat := range retained.stats {
					want := int64(10)
					if stat.Direction {
						want = 9
					}
					if stat.Resource != "user" || stat.Tag != client.Name || stat.Traffic != want {
						t.Fatalf("retained history input = %+v", stat)
					}
				}
			})
		})
	}
}
