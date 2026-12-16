package service

import (
	"errors"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestLegacyStatsUnknownCommitBlocksSamplingAndGlobalReset(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := manualResetSimpleDB(t)
		client := createClient(t, db, &model.Client{Name: "unknown-stats-commit", Enable: true})
		tracker := legacyResetTestTracker(t)
		clients, stats := &ClientService{}, &StatsService{}
		committedKey := "committed-before-unknown"
		if _, err := clients.ResetAllClientsTrafficManual("admin", &committedKey); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		resetScheduleConfigure(t, db, "* * * * *", now.Unix()+60)
		publishOnlineResources(&onlines{User: []string{"last-confirmed"}})
		statsMu.Lock()
		oldProjection := onlineResources
		statsMu.Unlock()
		lost := errors.New("synthetic private driver detail")
		statsCommit = func(tx *gorm.DB) error {
			receipt := tx.Statement.ConnPool.(*statsCommitReceipt)
			receipt.TxCommitter = statsLostDriverACK{TxCommitter: receipt.TxCommitter, lost: lost}
			return tx.Commit().Error
		}
		injectLegacyResetTraffic(t, tracker, client, 3, 4)
		if err := stats.SaveStats(true, 60); err != errStatsCommitUnknown {
			t.Fatalf("unknown driver outcome must expose only the fixed error, got %v", err)
		}
		barrier := statsCommitBarrier()
		if !errors.Is(barrier, lost) {
			t.Fatalf("private driver detail was not retained: %v", barrier)
		}
		injectLegacyResetTraffic(t, tracker, client, 4, 6)
		afterStatsDrainHook = func() { t.Error("blocked SaveStats drained tracker traffic") }
		if err := stats.SaveStats(true, 60); err != errStatsCommitUnknown {
			t.Fatalf("next SaveStats escaped the barrier: %v", err)
		}
		if res, err := clients.ResetAllClientsTrafficManual("admin", &committedKey); err != nil || res == nil || !res.Replayed {
			t.Fatalf("committed idempotency replay = %+v, %v", res, err)
		}
		if tick, err := clients.RunScheduledGlobalReset(now); err != nil || tick.State != ScheduledGlobalResetWaiting {
			t.Fatalf("non-due scheduled tick = %+v, %v", tick, err)
		}
		requireBlocked := func(err error) {
			t.Helper()
			var ce *ClientResourceError
			if !errors.As(err, &ce) || ce.Code != "COMMIT_UNCERTAIN" || ce.Message != "traffic settlement outcome is unknown; reset is blocked" {
				t.Fatalf("reset did not return the fixed blocked outcome: %v", err)
			}
		}
		unusedKey := "must-not-be-registered"
		_, err := clients.ResetAllClientsTrafficManual("admin", &unusedKey)
		requireBlocked(err)
		_, err = clients.ResetAllClientsTraffic()
		requireBlocked(err)
		_, err = clients.RunScheduledGlobalReset(now.Add(time.Minute))
		requireBlocked(err)
		if boundary, err := (&SettingService{}).GetGlobalResetLast(); err != nil || boundary != now.Unix()+60 {
			t.Fatalf("blocked due tick moved boundary: %d, %v", boundary, err)
		}
		if u := clientTxnUsage(t, db, client.Id); u.TotalUp != 3 || u.TotalDown != 4 || u.BaseUp != 0 || u.BaseDown != 0 || u.Cycle != 1 {
			t.Fatalf("blocked entries modified committed usage: %+v", u)
		}
		var keys int64
		if err := db.Model(&model.ClientIdempotency{}).Count(&keys).Error; err != nil || keys != 1 {
			t.Fatalf("manual reset keys=%d err=%v", keys, err)
		}
		statsMu.Lock()
		retained, projection := uncertainStatsCommit, onlineResources
		pending := len(pendingStats) + len(pendingUsage)
		statsMu.Unlock()
		if retained == nil || retained.err != barrier || retained.db != db || projection != oldProjection || pending != 0 {
			t.Fatal("blocked entries modified the uncertain batch or the last confirmed projection")
		}
		if u := retained.usage[client.Id]; u == nil || u.Up != 3 || u.Down != 4 {
			t.Fatalf("retained original batch usage = %+v", u)
		}
		var up, down int64
		for _, row := range *tracker.GetStats() {
			if row.Resource == "user" && row.Tag == client.Name {
				if row.Direction {
					up += row.Traffic
				} else {
					down += row.Traffic
				}
			}
		}
		if up != 4 || down != 6 {
			t.Fatalf("unsampled next batch = %d/%d, want 4/6", up, down)
		}
	})
}
