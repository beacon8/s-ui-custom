package service

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func lifecycleRequireLockFree(t *testing.T, label string) {
	t.Helper()
	if !lifecycleMu.TryLock() {
		t.Fatalf("%s: lifecycleMu still held", label)
	}
	lifecycleMu.Unlock()
}

func lifecycleRequireBusy(t *testing.T, label string) {
	t.Helper()
	if lifecycleMu.TryLock() {
		lifecycleMu.Unlock()
		t.Fatalf("%s: lifecycleMu unexpectedly free", label)
	}
}

func lifecycleWaitDone[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		var zero T
		t.Fatalf("%s timed out", what)
		return zero
	}
}

func TestConfigTrafficCycleLifecycleActiveFailureReleaseAndSwitchBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		db, _, _ := setupProductionApplyCore(t, nil)
		row := model.Client{Name: "lifecycle-alice", Enable: true}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
			t.Fatal(err)
		}
		tracker := corePtr.GetInstance().SessionTracker()
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance

		configService := &ConfigService{}
		lifecycle, err := NewConfigTrafficCycleLifecycle(configService)
		if err != nil {
			t.Fatalf("NewConfigTrafficCycleLifecycle: %v", err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		reports := &testCycleReports{}
		job, err := NewTrafficCycleJob(acc, lifecycle, reports.report)
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}

		// Direct acquisition uses the actual running tracker and bound DB, holds
		// lifecycleMu until Release, and Release is idempotent.
		target, err := lifecycle.AcquireTrafficCycleTarget()
		if err != nil {
			t.Fatalf("Acquire active target: %v", err)
		}
		if target.Tracker != tracker || target.DB != db {
			t.Fatalf("target tracker/db = %p/%p, want %p/%p", target.Tracker, target.DB, tracker, db)
		}
		lifecycleRequireBusy(t, "while target acquired")
		target.Release()
		target.Release()
		lifecycleRequireLockFree(t, "after target release")

		idx := int(row.Id) - 1
		var wantUp, wantDown int64
		inject := func(tracker *core.SessionTracker, cycle int) (int64, int64) {
			return jobInjectTraffic(t, tracker, idx, cycle, row.Name)
		}

		// Active cycle through the actual core tracker and DB.
		up0, down0 := inject(tracker, 0)
		wantUp, wantDown = up0, down0
		rep := job.Run(opts)
		if rep.Err != nil || !rep.Result.Succeeded || rep.Result.Sample.Instance != oldInstance || len(rep.Result.Settlements) != 1 {
			t.Fatalf("active cycle report = %+v", rep)
		}
		cycleRequireUsage(t, db, row.Id, wantUp, wantDown, "active cycle")
		cycleRequireHistory(t, db, row.Name, wantUp, wantDown, "active cycle")
		cycleRequireNoLegacyUserHistory(t, db, "active cycle", row.Name)
		cycleRequireNoPending(t, acc, tracker, "active cycle")
		lifecycleRequireLockFree(t, "after active cycle")

		// Failure must release lifecycleMu and report; pending survives for retry.
		pendingUp, pendingDown := inject(tracker, 1)
		sentinel := errors.New("injected lifecycle failure")
		prevApply := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevApply })
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return sentinel }
		failed := job.Run(opts)
		trafficAccountingAfterApplyHook = prevApply
		if !errors.Is(failed.Err, sentinel) || failed.Result.Succeeded || reports.last(t).Err == nil {
			t.Fatalf("failed cycle report = %+v", failed)
		}
		cycleRequireUsage(t, db, row.Id, wantUp, wantDown, "failed cycle no double count")
		cycleRequireHistory(t, db, row.Name, wantUp, wantDown, "failed cycle no double count")
		if entries := spoolEntryCount(t, acc); entries != 1 {
			t.Fatalf("failed cycle spool entries = %d, want 1 pending", entries)
		}
		lifecycleRequireLockFree(t, "after failed cycle")
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != failed.Result.Sample.BatchID {
			t.Fatalf("failed cycle pending=%+v ok=%v sample=%+v", pending, ok, failed.Result.Sample)
		}

		// Retry succeeds exactly once for pending A plus new tail B.
		newUp, newDown := inject(tracker, 2)
		wantUp += pendingUp + newUp
		wantDown += pendingDown + newDown
		retried := job.Run(opts)
		if retried.Err != nil || !retried.Result.Succeeded || len(retried.Result.Settlements) != 2 {
			t.Fatalf("retry report = %+v", retried)
		}
		cycleRequireUsage(t, db, row.Id, wantUp, wantDown, "retry")
		cycleRequireHistory(t, db, row.Name, wantUp, wantDown, "retry")
		cycleRequireNoPending(t, acc, tracker, "retry")
		lifecycleRequireLockFree(t, "after retry")

		// A real StopCore must wait for the cycle's lifecycleMu barrier instead
		// of stopping the tracker mid-settlement or deadlocking.
		stopUp, stopDown := inject(tracker, 3)
		wantUp += stopUp
		wantDown += stopDown
		entered := make(chan struct{})
		releaseCycle := make(chan struct{})
		var releaseOnce sync.Once
		releaseRun := func() { releaseOnce.Do(func() { close(releaseCycle) }) }
		t.Cleanup(releaseRun)
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error {
			close(entered)
			<-releaseCycle
			return nil
		}
		runDone := make(chan TrafficCycleJobReport, 1)
		go func() { runDone <- job.Run(opts) }()
		lifecycleWaitDone(t, entered, "blocked cycle entry")
		lifecycleRequireBusy(t, "while cycle holds lifecycleMu")

		stopDone := make(chan error, 1)
		var stopCalls atomic.Int32
		go func() {
			stopCalls.Add(1)
			stopDone <- (&ConfigService{}).StopCore()
		}()
		select {
		case err := <-stopDone:
			t.Fatalf("StopCore returned while cycle still held lifecycleMu: %v", err)
		case <-time.After(80 * time.Millisecond):
		}
		releaseRun()
		blockedReport := lifecycleWaitDone(t, runDone, "blocked cycle completion")
		if blockedReport.Err != nil || !blockedReport.Result.Succeeded {
			t.Fatalf("blocked cycle report = %+v", blockedReport)
		}
		if err := lifecycleWaitDone(t, stopDone, "StopCore after cycle release"); err != nil {
			t.Fatalf("StopCore after release: %v", err)
		}
		trafficAccountingAfterApplyHook = prevApply
		if stopCalls.Load() != 1 {
			t.Fatalf("StopCore calls=%d, want 1", stopCalls.Load())
		}
		cycleRequireUsage(t, db, row.Id, wantUp, wantDown, "stop-wait cycle")
		cycleRequireHistory(t, db, row.Name, wantUp, wantDown, "stop-wait cycle")
		cycleRequireNoPending(t, acc, tracker, "stop-wait cycle")
		lifecycleRequireLockFree(t, "after stop wait")

		// Stopped core refuses consumption before sampling.
		if _, err := lifecycle.AcquireTrafficCycleTarget(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("Acquire while stopped err = %v", err)
		}
		lifecycleRequireLockFree(t, "after stopped refusal")

		// Restart through ConfigService yields a new generation; old tracker is
		// never returned and the new tracker settles exactly once.
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore restart: %v", err)
		}
		newTracker := corePtr.GetInstance().SessionTracker()
		if newTracker == nil || newTracker == tracker || newTracker.UserRuntimeSnapshot(nil).Instance == oldInstance {
			t.Fatalf("restart did not replace tracker generation: old=%p new=%p", tracker, newTracker)
		}
		newUpStart, newDownStart := inject(newTracker, 0)
		wantUp += newUpStart
		wantDown += newDownStart
		switched := job.Run(opts)
		if switched.Err != nil || !switched.Result.Succeeded || switched.Result.Sample.Instance == oldInstance || len(switched.Result.Settlements) != 1 {
			t.Fatalf("switched generation report = %+v", switched)
		}
		cycleRequireUsage(t, db, row.Id, wantUp, wantDown, "switched generation")
		cycleRequireHistory(t, db, row.Name, wantUp, wantDown, "switched generation")
		cycleRequireNoLegacyUserHistory(t, db, "switched generation", row.Name)
		cycleRequireNoPending(t, acc, newTracker, "switched generation")
		lifecycleRequireLockFree(t, "after switched generation")
		t.Logf("CYCLE_LIFECYCLE_CONSERVATION usage=%d/%d old_instance=%s new_instance=%s stop_waited=true releases_free=true", wantUp, wantDown, oldInstance, switched.Result.Sample.Instance)
	})
}

func TestConfigTrafficCycleLifecycleRefusesTransitionClosedAndReboundDBBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, _, _ := setupProductionApplyCore(t, nil)
		configService := &ConfigService{}
		if _, err := NewConfigTrafficCycleLifecycle(nil); !errors.Is(err, ErrTrafficCycleJobInvalid) {
			t.Fatalf("nil ConfigService err = %v", err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(configService)
		if err != nil {
			t.Fatal(err)
		}

		// Busy lifecycle transition refuses non-blockingly and leaves lock free.
		lifecycleMu.Lock()
		_, err = lifecycle.AcquireTrafficCycleTarget()
		lifecycleMu.Unlock()
		if !errors.Is(err, ErrTrafficCycleLifecycleUnproven) || !strings.Contains(err.Error(), "transition in progress") {
			t.Fatalf("busy transition err = %v", err)
		}
		lifecycleRequireLockFree(t, "after busy refusal")

		// Healthy target still acquires after busy refusal.
		target, err := lifecycle.AcquireTrafficCycleTarget()
		if err != nil {
			t.Fatalf("Acquire healthy target: %v", err)
		}
		if target.Tracker != corePtr.GetInstance().SessionTracker() || target.DB != db {
			t.Fatal("healthy target did not use current tracker/db")
		}
		target.Release()
		lifecycleRequireLockFree(t, "after healthy release")

		// A closed database fails target identity proof and releases lifecycleMu.
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := lifecycle.AcquireTrafficCycleTarget(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("closed DB err = %v", err)
		}
		lifecycleRequireLockFree(t, "after closed DB refusal")

		// Re-opening/rebinding through the production InitDB creates a new DB
		// generation; the old lifecycle binding must refuse even though the
		// process-global handle is live again. This is isolated pointer-swap
		// detection, not restore admission proof.
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("rebind InitDB: %v", err)
		}
		rebound := database.GetDB()
		if rebound == nil || rebound == db {
			t.Fatal("InitDB did not produce a new database handle")
		}
		t.Cleanup(func() {
			if sqlNew, err := rebound.DB(); err == nil {
				_ = sqlNew.Close()
			}
		})
		_, err = lifecycle.AcquireTrafficCycleTarget()
		if !errors.Is(err, ErrTrafficCycleLifecycleUnproven) || !strings.Contains(err.Error(), "database generation changed") {
			t.Fatalf("rebound DB err = %v", err)
		}
		lifecycleRequireLockFree(t, "after rebound DB refusal")
		t.Logf("CYCLE_LIFECYCLE_REFUSALS busy=true closed_db=true rebound_db=true lock_free=true")
	})
}
