package service

import (
	"errors"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestLegacyStatsPeriodicResetBoundary(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		oldCommit := statsCommit
		stats, clients := &StatsService{}, &ClientService{}
		now := time.Now().Truncate(time.Second)
		dt := now.Unix()
		client := createClient(t, db, &model.Client{Name: "periodic", Enable: true, Volume: 100, AutoReset: true, ResetDays: 1, NextReset: dt - 1})
		oldQuota := createClient(t, db, &model.Client{Name: "old-period-quota", Enable: true, Volume: 100, AutoReset: true, ResetDays: 1, NextReset: dt - 1})
		if err := db.Create(&model.ClientUsage{ClientId: oldQuota.Id, TotalUp: 110}).Error; err != nil {
			t.Fatal(err)
		}
		expired := createClient(t, db, &model.Client{Name: "expiry-only", Enable: true, Expiry: dt - 1})
		ordinary := createClient(t, db, &model.Client{Name: "quota-only", Enable: true, Volume: 100})
		if err := db.Create(&model.ClientUsage{ClientId: ordinary.Id, TotalUp: 110}).Error; err != nil {
			t.Fatal(err)
		}
		injectLegacyResetTraffic(t, tracker, client, 2, 3)
		if err := stats.SaveStats(false, 60); err != nil {
			t.Fatal(err)
		}
		fault := errors.New("synthetic confirmed rollback")
		statsCommit = func(*gorm.DB) error { return fault }
		injectLegacyResetTraffic(t, tracker, client, 70, 40)
		if err := stats.SaveStats(false, 60); !errors.Is(err, fault) {
			t.Fatalf("initial failed settlement: %v", err)
		}
		_, err := clients.ResetClients(db, dt)
		var ce *ClientResourceError
		if !errors.As(err, &ce) || ce.Code != "DB_BUSY" {
			t.Fatalf("direct due reset failed to defer pending traffic: %v", err)
		}
		if _, err := clients.RunScheduledDepleteClients(now); err != nil {
			t.Fatal(err)
		}
		if got := reload(t, db, client.Id); !got.Enable || got.NextReset != dt-1 {
			t.Fatalf("blocked periodic client changed: enabled=%v next_reset=%d", got.Enable, got.NextReset)
		}
		if got := reload(t, db, oldQuota.Id); !got.Enable || got.NextReset != dt-1 {
			t.Fatalf("old-period quota disabled a deferred client: enabled=%v next_reset=%d", got.Enable, got.NextReset)
		}
		if reload(t, db, expired.Id).Enable || reload(t, db, ordinary.Id).Enable {
			t.Fatal("deferring periodic rollovers interrupted unrelated expiration or quota enforcement")
		}
		if u := clientTxnUsage(t, db, client.Id); u.TotalUp != 2 || u.TotalDown != 3 || u.BaseUp != 0 || u.BaseDown != 0 || u.Cycle != 0 {
			t.Fatalf("blocked periodic reset advanced usage: %+v", u)
		}
		statsCommit = oldCommit
		if err := stats.SaveStats(false, 60); err != nil {
			t.Fatal(err)
		}
		if _, err = clients.RunScheduledDepleteClients(now); err != nil {
			t.Fatal(err)
		}
		if got := reload(t, db, client.Id); !got.Enable || got.NextReset != dt+86400 {
			t.Fatalf("periodic retry did not advance due boundary: enabled=%v next_reset=%d", got.Enable, got.NextReset)
		}
		injectLegacyResetTraffic(t, tracker, client, 4, 6)
		if err := stats.SaveStats(false, 60); err != nil {
			t.Fatal(err)
		}
		if _, err := clients.DepleteClients(); err != nil {
			t.Fatal(err)
		}
		u := clientTxnUsage(t, db, client.Id)
		got := reload(t, db, client.Id)
		if u.TotalUp != 76 || u.TotalDown != 49 || u.BaseUp != 72 || u.BaseDown != 43 || u.Cycle != 1 || got.Volume != 100 || !got.Enable {
			t.Fatalf("periodic retry usage=%+v quota=%d enabled=%v", u, got.Volume, got.Enable)
		}
		t.Logf("periodic retry total=76/49 base=72/43 current=4/6 quota=100 enabled=true")
	})
}
