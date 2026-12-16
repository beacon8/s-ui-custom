package service

import (
	"errors"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

// The real transaction commits before the injected panic reaches the receipt.
// This leaves the caller without a definitive result from its committer.
type statsPanicCommitter struct {
	gorm.TxCommitter
	panicValue    error
	rollbackPanic error
}

func (tx statsPanicCommitter) Commit() error {
	if err := tx.TxCommitter.Commit(); err != nil {
		return err
	}
	panic(tx.panicValue)
}

func (tx statsPanicCommitter) Rollback() error {
	err := tx.TxCommitter.Rollback()
	if tx.rollbackPanic != nil {
		panic(tx.rollbackPanic)
	}
	return err
}

func TestSaveStatsCommitPanic(t *testing.T) {
	for _, phase := range []string{"before_commit", "after_commit", "unknown_commit", "cleanup_panic"} {
		t.Run(phase, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := setupTrafficAccountingDB(t)
				pool, err := db.DB()
				if err != nil {
					t.Fatal(err)
				}
				client := model.Client{Name: "stats-panic", Enable: true}
				if err := db.Create(&client).Error; err != nil {
					t.Fatal(err)
				}
				previousCommit := statsCommit
				statsMu.Lock()
				previousStats, previousUsage := pendingStats, pendingUsage
				previousOnline, previousUncertain := onlineResources, uncertainStatsCommit
				oldProjection := &onlines{User: []string{"previous-snapshot"}}
				pendingStats, pendingUsage, onlineResources, uncertainStatsCommit = nil, nil, oldProjection, nil
				statsMu.Unlock()
				t.Cleanup(func() {
					statsCommit = previousCommit
					statsMu.Lock()
					pendingStats, pendingUsage = previousStats, previousUsage
					onlineResources, uncertainStatsCommit = previousOnline, previousUncertain
					statsMu.Unlock()
				})

				var tx *gorm.DB
				var original gorm.ConnPool
				injected := errors.New("injected commit panic")
				statsCommit = func(openTx *gorm.DB) error {
					tx = openTx
					receipt := tx.Statement.ConnPool.(*statsCommitReceipt)
					original = receipt.ConnPool
					switch phase {
					case "after_commit":
						if err := tx.Commit().Error; err != nil {
							return err
						}
					case "unknown_commit", "cleanup_panic":
						committer := statsPanicCommitter{TxCommitter: receipt.TxCommitter, panicValue: injected}
						if phase == "cleanup_panic" {
							committer.rollbackPanic = errors.New("injected cleanup panic")
						}
						receipt.TxCommitter = committer
						return tx.Commit().Error
					}
					panic(injected)
				}
				identity := map[string]uint{client.Name: client.Id}
				save := func(batch []model.Stats) error {
					return (&StatsService{}).saveStatsDrained(db, identity, batch, true, 60)
				}
				var gotPanic any
				func() {
					defer func() { gotPanic = recover() }()
					if err := save([]model.Stats{
						{Resource: "user", Tag: client.Name, Direction: true, Traffic: 3},
						{Resource: "user", Tag: client.Name, Direction: false, Traffic: 4},
					}); err != nil {
						t.Errorf("expected a panic, returned %v", err)
					}
				}()
				if original != nil {
					// Release a leaked transaction after the failing baseline assertion.
					t.Cleanup(func() { _ = original.(gorm.TxCommitter).Rollback() })
				}
				if gotPanic != injected || tx == nil {
					t.Fatalf("recovered panic = %v, want %v", gotPanic, injected)
				}
				if tx.Statement.ConnPool != original {
					t.Error("transaction connection pool was not restored")
				}
				if inUse := pool.Stats().InUse; inUse != 0 {
					t.Errorf("%d underlying SQL connections still checked out", inUse)
				}
				statsMu.Lock()
				retained, projection := uncertainStatsCommit, onlineResources
				retryRows, retryUsage := len(pendingStats), pendingUsage[client.Id]
				statsMu.Unlock()
				barrierErr := statsCommitBarrier()
				switch phase {
				case "before_commit":
					if barrierErr != nil || retryRows != 2 || retryUsage == nil || retryUsage.Up != 3 || retryUsage.Down != 4 || projection != oldProjection {
						t.Fatalf("pre-commit panic failed to preserve retry and projection: barrier=%v rows=%d usage=%+v", barrierErr, retryRows, retryUsage)
					}
				case "after_commit":
					if barrierErr != nil || retryRows != 0 || retryUsage != nil || projection == oldProjection || len(projection.User) != 1 || projection.User[0] != client.Name {
						t.Fatalf("confirmed commit lost its projection or queued a retry: barrier=%v rows=%d usage=%+v", barrierErr, retryRows, retryUsage)
					}
				case "unknown_commit", "cleanup_panic":
					if !errors.Is(barrierErr, errStatsCommitUnknown) || retryRows != 0 || retryUsage != nil || projection != oldProjection ||
						retained == nil || retained.db != db || len(retained.stats) != 2 || !retained.writeHistory || retained.historyBucket <= 0 {
						t.Fatalf("unknown commit did not fence the original batch: barrier=%v retained=%+v", barrierErr, retained)
					}
					if delta := retained.usage[client.Id]; delta == nil || delta.Up != 3 || delta.Down != 4 {
						t.Fatalf("unknown commit retained wrong usage: %+v", delta)
					}
				}

				if phase == "before_commit" || phase == "after_commit" {
					statsCommit = previousCommit
					// Both the confirmed rollback retry and the already committed
					// zero-increment poll must end with exactly one application.
					if err := save(nil); err != nil {
						t.Fatal(err)
					}
				}
				var usage model.ClientUsage
				if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil {
					t.Fatal(err)
				}
				var history int64
				if err := db.Raw("SELECT COALESCE(SUM(traffic), 0) FROM stats WHERE resource = ? AND tag = ?", "user", client.Name).Scan(&history).Error; err != nil {
					t.Fatal(err)
				}
				if usage.TotalUp != 3 || usage.TotalDown != 4 || history != 7 {
					t.Fatalf("usage = %d/%d history = %d, want 3/4 and history 7", usage.TotalUp, usage.TotalDown, history)
				}
			})
		})
	}
}
