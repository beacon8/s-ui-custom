package service

import (
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestLegacyClientEditCutsUnsampledTraffic(t *testing.T) {
	for _, withRollback := range []bool{false, true} {
		name := "competing-tick"
		if withRollback {
			name = "rollback-retry"
		}
		t.Run(name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) { testLegacyClientEditCut(t, withRollback) })
		})
	}
}

func testLegacyClientEditCut(t *testing.T, withRollback bool) {
	db := manualResetSimpleDB(t)
	tracker := legacyResetTestTracker(t)
	bindLegacyResetTestScheduler(t, db, true, 1<<40)
	client := createClient(t, db, &model.Client{Name: "legacy-edit-cut", Enable: true})
	stats := &StatsService{}
	oldApplyCommit := coreApplyCommitHook
	t.Cleanup(func() { coreApplyCommitHook = oldApplyCommit })
	edit := func(desc string, up, down int64) error {
		data, err := json.Marshal(map[string]any{
			"id": client.Id, "name": client.Name, "desc": desc, "enable": true, "inbounds": []uint{},
			"up": 0, "down": 0, "totalUp": up, "totalDown": down,
		})
		if err != nil {
			return err
		}
		_, err = (&ConfigService{}).Save("clients", "edit", data, "", "admin", "example.com")
		return err
	}
	assertUsage := func(totalUp, totalDown, baseUp, baseDown, cycle int64) {
		t.Helper()
		u := clientTxnUsage(t, db, client.Id)
		if u.TotalUp != totalUp || u.TotalDown != totalDown || u.BaseUp != baseUp || u.BaseDown != baseDown || u.Cycle != cycle {
			t.Fatalf("usage=%+v, want total=%d/%d base=%d/%d cycle=%d", u, totalUp, totalDown, baseUp, baseDown, cycle)
		}
	}
	injectLegacyResetTraffic(t, tracker, client, 2, 3)
	if err := stats.SaveStats(true, 1<<40); err != nil {
		t.Fatal(err)
	}
	injectLegacyResetTraffic(t, tracker, client, 70, 40)
	var drains atomic.Int32
	afterStatsDrainHook = func() { drains.Add(1) }
	if err := edit("ordinary", 0, 0); err != nil || drains.Load() != 0 {
		t.Fatalf("ordinary edit: drains=%d err=%v", drains.Load(), err)
	}
	assertUsage(2, 3, 0, 0, 0)

	if withRollback {
		generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
		if !ok {
			t.Fatal(reason)
		}
		retire := BindResetStatsScheduler(db, generation, false, true, 60)
		err := edit("explicit", 2, 3)
		retire()
		var busy *ClientResourceError
		if !errors.As(err, &busy) || busy.Code != "DB_BUSY" || drains.Load() != 0 {
			t.Fatalf("edit with an explicit consumer: drains=%d err=%v", drains.Load(), err)
		}
		assertUsage(2, 3, 0, 0, 0)
		bindLegacyResetTestScheduler(t, db, true, 1<<40)

		rollback := errors.New("injected legacy customer edit rollback")
		coreApplyCommitHook = func(*gorm.DB) error { return rollback }
		err = edit("rolled back", 2, 3)
		coreApplyCommitHook = oldApplyCommit
		if !errors.Is(err, rollback) || drains.Load() != 1 {
			t.Fatalf("reset transaction fault: drains=%d err=%v", drains.Load(), err)
		}
		assertUsage(72, 43, 0, 0, 0)
		if got := reload(t, db, client.Id); got.Desc != "ordinary" {
			t.Fatalf("rollback leaked config: %q", got.Desc)
		}
		if got := clientTxnAudits(t, db, "edit"); len(got) != 1 {
			t.Fatalf("rollback leaked an audit row: %d", len(got))
		}
		if err := edit("reset", 2, 3); err != nil || drains.Load() != 2 {
			t.Fatalf("retry: drains=%d err=%v", drains.Load(), err)
		}
		assertUsage(72, 43, 72, 43, 1)
		injectLegacyResetTraffic(t, tracker, client, 4, 6)
		if err := stats.SaveStats(true, 60); err != nil {
			t.Fatal(err)
		}
	} else {
		cut, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		blockCut := sync.OnceFunc(func() { close(cut); <-release })
		afterStatsDrainHook = func() { drains.Add(1); blockCut() }
		var jobs sync.WaitGroup
		defer func() { unblock(); jobs.Wait() }()
		editDone := make(chan error, 1)
		jobs.Go(func() { editDone <- edit("reset", 2, 3) })
		select {
		case <-cut:
		case err := <-editDone:
			t.Fatalf("edit exited before the sample cut: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("edit did not reach the sample cut")
		}
		injectLegacyResetTraffic(t, tracker, client, 4, 6)
		tickStarted, tickDone := make(chan struct{}), make(chan error, 1)
		jobs.Go(func() { close(tickStarted); tickDone <- stats.SaveStats(true, 60) })
		<-tickStarted
		unblock()
		for _, done := range []chan error{editDone, tickDone} {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("edit or competing tick did not finish")
			}
		}
		if drains.Load() != 2 {
			t.Fatalf("edit and competing tick took %d samples, want 2", drains.Load())
		}
	}
	assertUsage(76, 49, 72, 43, 1)
	clients, err := (&ClientService{}).Get(strconv.FormatUint(uint64(client.Id), 10))
	if err != nil || clients == nil || len(*clients) != 1 {
		t.Fatalf("usage projection: %v %v", clients, err)
	}
	if got := (*clients)[0]; got.Up != 4 || got.Down != 6 || got.Desc != "reset" {
		t.Fatalf("new period=%d/%d desc=%q, want 4/6 and reset", got.Up, got.Down, got.Desc)
	}
	before := drains.Load()
	if err := edit("ordinary with baseline", 72, 43); err != nil || drains.Load() != before {
		t.Fatalf("ordinary edit with matching baseline sampled traffic: before=%d after=%d err=%v", before, drains.Load(), err)
	}
	assertUsage(76, 49, 72, 43, 1)
}
