package cronjob

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"

	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

func cronFenceReset(t *testing.T) {
	t.Helper()
	service.DatabaseSwitchFence.ResetForTest()
	t.Cleanup(service.DatabaseSwitchFence.ResetForTest)
}

func cronFenceStart(t *testing.T) *CronJob {
	t.Helper()
	c := NewCronJob()
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("CronJob.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := c.StopAndWait(ctx); err != nil {
			t.Errorf("cleanup StopAndWait: %v", err)
		}
	})
	return c
}

func cronFenceWaitRuns(t *testing.T, runs *atomic.Int64, want int64, label string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runs.Load() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s runs=%d want %d", label, runs.Load(), want)
}

func TestCronJobStartFenceCaptureAndRejectBusyOrQuarantined(t *testing.T) {
	cronFenceReset(t)

	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("enter switch: %q", reason)
	}
	duringSwitch := NewCronJob()
	if err := duringSwitch.Start(time.UTC, 0, 60); err == nil {
		t.Fatal("Start during exclusive switch unexpectedly succeeded")
	}
	if duringSwitch.cron != nil {
		t.Fatal("Start during exclusive switch left a scheduler reference")
	}
	service.DatabaseSwitchFence.EndSwitch()

	c := cronFenceStart(t)
	if c.cron == nil {
		t.Fatal("Start did not create scheduler")
	}

	service.DatabaseSwitchFence.Block("manual verification required")
	blocked := NewCronJob()
	if err := blocked.Start(time.UTC, 0, 60); err == nil {
		t.Fatal("Start while quarantined unexpectedly succeeded")
	}
	if blocked.cron != nil {
		t.Fatal("Start while quarantined left a scheduler reference")
	}
	service.DatabaseSwitchFence.ResetForTest()
}

func TestCronJobFenceWrapsRegisteredJobsAndSkipsWhenUnavailable(t *testing.T) {
	cronFenceReset(t)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	db := database.GetDB()

	c := NewCronJob()
	if err := c.Start(time.UTC, 7, 60); err != nil {
		t.Fatalf("CronJob.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := c.StopAndWait(ctx); err != nil {
			t.Errorf("cleanup StopAndWait: %v", err)
		}
	})
	entries := c.cron.Entries()
	if len(entries) != 8 {
		t.Fatalf("registered cron entries=%d want 8", len(entries))
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		switch entry.Job.(type) {
		case *StatsJob:
			seen["stats"] = true
		case *DynamicLimitJob:
			seen["dynamic"] = true
		case *DepleteJob:
			seen["deplete"] = true
		case *ResetTrafficJob:
			seen["reset"] = true
		case *DelStatsJob:
			seen["delstats"] = true
		case *CheckCoreJob:
			seen["core"] = true
		case *WALCheckpointJob:
			seen["wal"] = true
		case *ScheduledBackupJob:
			seen["backup"] = true
		default:
			t.Fatalf("unexpected cron job type %T", entry.Job)
		}
	}
	for _, name := range []string{"stats", "dynamic", "deplete", "reset", "delstats", "core", "wal", "backup"} {
		if !seen[name] {
			t.Fatalf("missing cron job %q", name)
		}
	}

	var activity atomic.Int64
	for _, n := range []string{"fence_job_query", "fence_job_raw"} {
		name, kind := n, "query"
		if n == "fence_job_raw" {
			kind = "raw"
		}
		before := "gorm:" + kind
		var err error
		if kind == "query" {
			err = db.Callback().Query().Before(before).Register(name, func(tx *gorm.DB) { activity.Add(1) })
		} else {
			err = db.Callback().Raw().Before(before).Register(name, func(tx *gorm.DB) { activity.Add(1) })
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(n); _ = db.Callback().Raw().Remove(n) })
	}

	runAllRegistered := func() {
		for _, entry := range entries {
			entry.WrappedJob.Run()
		}
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("enter switch: %q", reason)
	}
	runAllRegistered()
	if got := activity.Load(); got != 0 {
		t.Fatalf("registered cron jobs touched DB %d times during switch", got)
	}
	service.DatabaseSwitchFence.EndSwitch()

	service.DatabaseSwitchFence.Block("manual verification required")
	runAllRegistered()
	if got := activity.Load(); got != 0 {
		t.Fatalf("registered cron jobs touched DB %d times while quarantined", got)
	}
	service.DatabaseSwitchFence.ResetForTest()
}

func TestCronJobFenceInFlightStaleGenerationPanicSkipAndRestart(t *testing.T) {
	cronFenceReset(t)
	c := cronFenceStart(t)
	oldCron := c.cron

	// In-flight real cron job holds the shared slot until its own completion.
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	c.cron.Schedule(&cronOneShotSchedule{}, cron.FuncJob(func() {
		close(entered)
		<-release
		close(done)
	}))
	cronAwaitSignal(t, entered, 2*time.Second, "in-flight cron entry")
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); ok || reason != service.DatabaseSwitchBusyMessage {
		t.Fatalf("switch while cron job in flight: ok=%v reason=%q", ok, reason)
	}
	close(release)
	cronAwaitSignal(t, done, 2*time.Second, "in-flight cron completion")

	// Successful replacement invalidates old generation inside the exclusive
	// section. Queued ticks on the old scheduler must reject even after the
	// exclusive slot is released and before any restart.
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("enter switch after job: %q", reason)
	}
	service.DatabaseSwitchFence.InvalidateGeneration()
	var duringRuns atomic.Int64
	c.cron.Schedule(&cronOneShotSchedule{}, cron.FuncJob(func() { duringRuns.Add(1) }))
	time.Sleep(150 * time.Millisecond)
	if got := duringRuns.Load(); got != 0 {
		t.Fatalf("old cron tick ran during switch: %d", got)
	}
	service.DatabaseSwitchFence.EndSwitch()

	var staleRuns atomic.Int64
	c.cron.Schedule(&cronOneShotSchedule{}, cron.FuncJob(func() { staleRuns.Add(1) }))
	time.Sleep(150 * time.Millisecond)
	if got := staleRuns.Load(); got != 0 {
		t.Fatalf("stale old-generation cron tick ran after switch: %d", got)
	}

	// Real StopAndWait drains the stale scheduler; Start re-binds to the new
	// generation and a fresh tick runs normally.
	stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := c.StopAndWait(stopCtx); err != nil {
		cancel()
		t.Fatalf("StopAndWait stale scheduler: %v", err)
	}
	cancel()
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("Start after successful switch: %v", err)
	}
	if c.cron == nil || c.cron == oldCron {
		t.Fatal("Start after switch did not create a fresh scheduler")
	}
	var freshRuns atomic.Int64
	c.cron.Schedule(&cronOneShotSchedule{}, cron.FuncJob(func() { freshRuns.Add(1) }))
	cronFenceWaitRuns(t, &freshRuns, 1, "fresh generation tick")

	// Run the same wrapped entry twice, with a panic on its first call. The
	// fence slot and the SkipIfStillRunning token must both be returned.
	panicRuns := 0
	panicID, err := c.cron.AddFunc("@every 1h", func() {
		panicRuns++
		if panicRuns == 1 {
			panic("injected cron panic")
		}
	})
	if err != nil {
		t.Fatalf("register panicking job: %v", err)
	}
	panicJob := c.cron.Entry(panicID).WrappedJob
	panicJob.Run()
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("panic did not release cron fence slot: %q", reason)
	}
	service.DatabaseSwitchFence.EndSwitch()
	panicJob.Run()
	if panicRuns != 2 {
		t.Fatalf("panicking cron entry ran %d times, want 2", panicRuns)
	}

	// SkipIfStillRunning remains effective with the fence wrapper and the
	// in-flight job still blocks a switch until it truly ends.
	var burstRuns atomic.Int64
	burstEntered := make(chan struct{})
	burstRelease := make(chan struct{})
	burstDone := make(chan struct{})
	var enteredOnce sync.Once
	c.cron.Schedule(&cronBurstSchedule{remaining: 2, delay: 20 * time.Millisecond}, cron.FuncJob(func() {
		burstRuns.Add(1)
		enteredOnce.Do(func() { close(burstEntered) })
		<-burstRelease
		close(burstDone)
	}))
	cronAwaitSignal(t, burstEntered, 2*time.Second, "burst first tick")
	time.Sleep(120 * time.Millisecond)
	if got := burstRuns.Load(); got != 1 {
		t.Fatalf("overlapping burst ticks ran %d times, want 1", got)
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); ok || reason != service.DatabaseSwitchBusyMessage {
		t.Fatalf("switch during held burst job: ok=%v reason=%q", ok, reason)
	}
	close(burstRelease)
	cronAwaitSignal(t, burstDone, 2*time.Second, "burst job completion")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); ok {
			service.DatabaseSwitchFence.EndSwitch()
			break
		} else if reason != service.DatabaseSwitchBusyMessage {
			t.Fatalf("unexpected switch release reason: %q", reason)
		}
		if time.Now().After(deadline) {
			t.Fatal("completed burst job did not release cron fence slot")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// A failed pre-write switch (exclusive released without generation change)
	// must not stop the current scheduler generation.
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("enter no-op exclusive: %q", reason)
	}
	service.DatabaseSwitchFence.EndSwitch()
	var afterNoop atomic.Int64
	c.cron.Schedule(&cronOneShotSchedule{}, cron.FuncJob(func() { afterNoop.Add(1) }))
	cronFenceWaitRuns(t, &afterNoop, 1, "tick after no-op exclusive")
}

type cronBurstSchedule struct {
	mu        sync.Mutex
	remaining int
	delay     time.Duration
}

func (s *cronBurstSchedule) Next(now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remaining <= 0 {
		return time.Time{}
	}
	s.remaining--
	return now.Add(s.delay)
}
