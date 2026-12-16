package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func TestDefaultAppRestartAfterSameHandleRestore240(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		_, _ = appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := appTrafficBoundedCtx(5)
			defer cancel()
			_ = a.cronJob.StopAndWait(ctx)
			_ = a.subServer.StopContext(ctx)
			_ = a.webServer.StopContext(ctx)
		})
		db := database.GetDB()
		old, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
		if !ok || a.core.IsRunning() || a.core.GetInstance() != nil {
			t.Fatalf("old stopped state: generation=%d ok=%v reason=%s", old, ok, reason)
		}
		appCronUpdateSetting(t, "trafficAge", "1")
		path, manifest := appTrafficWriteBackup(t, t.TempDir(), "maintenance.suibak")
		appCronUpdateSetting(t, "trafficAge", "2")

		// Exercise the real default switch admission and replacement order:
		// BeginLegacyStatsDatabaseSwitch holds the existing lifecycle and
		// settlement locks across RestoreBackupConfirmed and publishes its
		// handover proof only from its own release after the generation advances.
		var switchErr error
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatalf("switch: %s", reason)
		}
		func() {
			defer service.DatabaseSwitchFence.EndSwitch()
			release, err := service.BeginLegacyStatsDatabaseSwitch()
			if err != nil {
				switchErr = err
				return
			}
			defer release()
			if _, err := database.RestoreBackupConfirmed(path, manifest); err != nil {
				switchErr = err
				return
			}
			service.DatabaseSwitchFence.InvalidateGeneration()
		}()
		if switchErr != nil {
			t.Fatal(switchErr)
		}
		generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
		if !ok || generation != old+1 || database.GetDB() != db {
			t.Fatalf("restore target generation=%d ok=%v reason=%s same=%v", generation, ok, reason, database.GetDB() == db)
		}
		if age, err := a.SettingService.GetTrafficAge(); err != nil || age != 1 {
			t.Fatalf("backup settings were not restored: age=%d err=%v", age, err)
		}
		// Simulate the restore handler still holding exclusivity when the APP
		// restart arrives. The old scheduler stop must be retryable, not sticky.
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatalf("hold fence for first restart: %s", reason)
		}
		ctx, cancel := appTrafficBoundedCtx(5)
		defer cancel()
		busyErr := a.RestartApp(ctx)
		service.DatabaseSwitchFence.EndSwitch()
		if busyErr == nil || a.coreStopErr != nil || !a.stopPending || a.cronJob.DefaultTrafficStop() == nil {
			t.Fatalf("busy restart lost old owner or became sticky: err=%v sticky=%v pending=%v", busyErr, a.coreStopErr, a.stopPending)
		}
		expired, expire := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer expire()
		if err := a.RestartApp(expired); !errors.Is(err, context.DeadlineExceeded) || a.cronJob.DefaultTrafficStop() == nil {
			t.Fatalf("expired retry consumed the old stop owner: %v", err)
		}
		if err := a.RestartApp(ctx); err != nil {
			t.Fatalf("restart after confirmed same-handle restore: %v", err)
		}
		if a.core.IsRunning() || a.core.GetInstance() != nil || a.trafficCycle != nil || a.coreStopErr != nil || a.stopPending {
			t.Fatal("maintenance APP did not return to clean default lifecycle")
		}
		// A second normal restart must settle against the fresh scheduler generation.
		if err := a.RestartApp(ctx); err != nil {
			t.Fatalf("second restart: %v", err)
		}
		if err := a.Stop(ctx); err != nil {
			t.Fatalf("stop after second restart: %v", err)
		}
		if a.cronJob.DefaultTrafficStop() != nil {
			t.Fatal("completed default stop owner was retained")
		}
		t.Logf("same handle=%v generation=%d->%d maintenance=true busy_and_expired_retry=true second_restart=true", database.GetDB() == db, old, generation)
	})
}

func TestDefaultAppRestartRejectsUnprovedGenerationChange240(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		_, _ = appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		if err := a.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := appTrafficBoundedCtx(5)
			defer cancel()
			_ = a.cronJob.StopAndWait(ctx)
			_ = a.subServer.StopContext(ctx)
			_ = a.webServer.StopContext(ctx)
		})
		if a.core.IsRunning() || a.core.GetInstance() != nil {
			t.Fatal("fixture must start in maintenance without a running core")
		}
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatalf("switch: %s", reason)
		}
		release, err := service.BeginLegacyStatsDatabaseSwitch()
		if err != nil {
			service.DatabaseSwitchFence.EndSwitch()
			t.Fatal(err)
		}
		// Abandon the admitted switch without a replacement and then advance the
		// generation without a successful default handover proof.
		release()
		service.DatabaseSwitchFence.InvalidateGeneration()
		service.DatabaseSwitchFence.EndSwitch()

		ctx, cancel := appTrafficBoundedCtx(5)
		defer cancel()
		if err := a.RestartApp(ctx); err == nil || a.coreStopErr == nil || !a.stopPending || a.cronJob.DefaultTrafficStop() == nil {
			t.Fatalf("unproved restart err=%v sticky=%v pending=%v owner=%v", err, a.coreStopErr, a.stopPending, a.cronJob.DefaultTrafficStop() != nil)
		}
		if err := a.Start(); err == nil || !errors.Is(err, a.coreStopErr) {
			t.Fatalf("start after unproved handover: %v", err)
		}
		t.Log("abandoned_and_unproved=true sticky=true retry_blocked=true")
	})
}
