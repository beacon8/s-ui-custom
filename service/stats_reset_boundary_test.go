package service

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestDefaultResetCutsUnsampledTraffic(t *testing.T) {
	for _, entry := range []string{"manual", "scheduled", "periodic-job", "periodic-direct"} {
		t.Run(entry, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) { testDefaultResetCut(t, entry) })
		})
	}
}

func testDefaultResetCut(t *testing.T, entry string) {
	db := manualResetSimpleDB(t)
	tracker := legacyResetTestTracker(t)
	const oldBucket int64 = 1 << 40
	bindLegacyResetTestScheduler(t, db, true, oldBucket)
	now := time.Now().Truncate(time.Second)
	clients := [2]*model.Client{
		createClient(t, db, &model.Client{Name: "cut-a", Enable: true, Volume: 100}),
		createClient(t, db, &model.Client{Name: "cut-b", Enable: true, Volume: 100}),
	}
	svc, stats := &ClientService{}, &StatsService{}
	key := "default-unsampled-reset"
	if entry == "scheduled" {
		resetScheduleConfigure(t, db, "* * * * *", now.Add(time.Minute).Unix())
	}
	periodic := entry == "periodic-job" || entry == "periodic-direct"
	if periodic {
		if err := db.Model(&model.Client{}).Where("id = ?", clients[0].Id).Updates(map[string]any{"auto_reset": true, "reset_days": 1, "next_reset": now.Add(time.Minute).Unix()}).Error; err != nil {
			t.Fatal(err)
		}
	}
	inject := func(amounts [2][2]int) {
		for i, c := range clients {
			injectLegacyResetTraffic(t, tracker, c, amounts[i][0], amounts[i][1])
		}
	}
	verify := func(i int, totalUp, totalDown, baseUp, baseDown, cycle int64) {
		t.Helper()
		u := clientTxnUsage(t, db, clients[i].Id)
		if u.TotalUp != totalUp || u.TotalDown != totalDown || u.BaseUp != baseUp || u.BaseDown != baseDown || u.Cycle != cycle {
			t.Fatalf("client %d usage=%+v want total=%d/%d base=%d/%d cycle=%d", i, u, totalUp, totalDown, baseUp, baseDown, cycle)
		}
	}
	reset := func(at time.Time) error {
		switch entry {
		case "manual":
			_, err := svc.ResetAllClientsTrafficManual("admin", &key)
			return err
		case "scheduled":
			_, err := svc.RunScheduledGlobalReset(at)
			return err
		case "periodic-direct":
			_, err := svc.ResetClients(db, at.Unix())
			return err
		default:
			_, err := svc.RunScheduledDepleteClients(at)
			return err
		}
	}
	inject([2][2]int{{2, 3}, {5, 7}})
	if err := stats.SaveStats(true, oldBucket); err != nil {
		t.Fatal(err)
	}
	var drains atomic.Int32
	afterStatsDrainHook = func() { drains.Add(1) }
	inject([2][2]int{{70, 40}, {11, 13}})
	if entry != "manual" {
		if err := reset(now); err != nil || drains.Load() != 0 {
			t.Fatalf("non-due tick consumed traffic: drains=%d err=%v", drains.Load(), err)
		}
	}
	verify(0, 2, 3, 0, 0, 0)
	verify(1, 5, 7, 0, 0, 0)

	cutReached, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	blockCut := sync.OnceFunc(func() { close(cutReached); <-release })
	afterStatsDrainHook = func() { drains.Add(1); blockCut() }
	var jobs sync.WaitGroup
	defer func() { unblock(); jobs.Wait() }()
	resetDone := make(chan error, 1)
	jobs.Go(func() { resetDone <- reset(now.Add(2 * time.Minute)) })
	select {
	case <-cutReached:
	case err := <-resetDone:
		t.Fatalf("reset exited before taking the cut: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("reset did not reach the cut")
	}
	inject([2][2]int{{4, 6}, {3, 8}})
	sampleDone := make(chan error, 1)
	sampleStarted := make(chan struct{})
	jobs.Go(func() {
		close(sampleStarted)
		sampleDone <- stats.SaveStats(true, 60)
	})
	<-sampleStarted
	unblock()
	for _, result := range []chan error{resetDone, sampleDone} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cut, reset or competing sample did not finish")
		}
	}
	jobs.Wait()
	if entry == "manual" {
		if res, err := svc.ResetAllClientsTrafficManual("admin", &key); err != nil || res == nil || !res.Replayed {
			t.Fatalf("fast replay = %+v err=%v", res, err)
		}
	}
	if drains.Load() != 2 {
		t.Fatalf("reset and competing tick drained %d windows, want 2", drains.Load())
	}
	verify(0, 76, 49, 72, 43, 1)
	if periodic {
		verify(1, 19, 28, 0, 0, 0)
	} else {
		verify(1, 19, 28, 16, 20, 1)
	}
	for i, c := range clients {
		var rows []model.Stats
		if err := db.Where("resource = ? AND tag = ?", "user", c.Name).Order("date_time, direction DESC").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		old := [2][2]int64{{72, 43}, {16, 20}}[i]
		fresh := [2][2]int64{{4, 6}, {3, 8}}[i]
		if len(rows) != 4 || rows[0].DateTime != 0 || rows[1].DateTime != 0 || rows[2].DateTime <= 0 || rows[2].DateTime != rows[3].DateTime ||
			!rows[0].Direction || rows[1].Direction || !rows[2].Direction || rows[3].Direction ||
			rows[0].Traffic != old[0] || rows[1].Traffic != old[1] || rows[2].Traffic != fresh[0] || rows[3].Traffic != fresh[1] {
			t.Fatalf("client %d history did not use frozen scheduler options: %+v", i, rows)
		}
	}
	t.Logf("%s: two customers, one reset cut, one competing tick, old and new history conserved", entry)
}

func TestDefaultResetRejectsUnsafeCut(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		client := createClient(t, db, &model.Client{Name: "cut-denied", Enable: true})
		generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
		if !ok {
			t.Fatal(reason)
		}
		svc := &ClientService{}
		injectLegacyResetTraffic(t, tracker, client, 7, 11)
		var drains int
		afterStatsDrainHook = func() { drains++ }
		for _, c := range []struct {
			db         *gorm.DB
			generation uint64
			legacy     bool
		}{{db, generation + 1, true}, {db.Session(&gorm.Session{}), generation, true}, {db, generation, false}} {
			retire := BindResetStatsScheduler(c.db, c.generation, c.legacy, false, 60)
			_, err := svc.ResetAllClientsTraffic()
			retire()
			var ce *ClientResourceError
			if !errors.As(err, &ce) || ce.Code != "DB_BUSY" || drains != 0 {
				t.Fatalf("unsafe binding consumed traffic or allowed reset: drains=%d err=%v", drains, err)
			}
		}
		bindLegacyResetTestScheduler(t, db, false, 60)
		oldCommit := statsCommit
		statsCommit = func(*gorm.DB) error { return errors.New("synthetic cut failure") }
		if _, err := svc.ResetAllClientsTraffic(); err == nil {
			t.Fatal("failed cut allowed reset")
		}
		if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
			t.Fatalf("failed cuts wrote %d reset audits", len(audits))
		}
		statsCommit = oldCommit
		if _, err := svc.ResetAllClientsTraffic(); err == nil || drains != 1 {
			t.Fatalf("pending cut was sampled again by reset, drains=%d err=%v", drains, err)
		}
		if err := (&StatsService{}).SaveStats(false, 60); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ResetAllClientsTraffic(); err != nil {
			t.Fatal(err)
		}
		if u := clientTxnUsage(t, db, client.Id); u.TotalUp != 7 || u.TotalDown != 11 || u.BaseUp != 7 || u.BaseDown != 11 || u.Cycle != 1 {
			t.Fatalf("retry after failed cut: %+v", u)
		}
		if err := corePtr.Stop(); err != nil {
			t.Fatal(err)
		}
		retire := BindResetStatsScheduler(db, generation, false, false, 60)
		t.Cleanup(retire)
		if _, err := svc.ResetAllClientsTraffic(); err != nil || drains != 3 {
			t.Fatalf("stopped core reset changed sampling: drains=%d err=%v", drains, err)
		}
	})
}
