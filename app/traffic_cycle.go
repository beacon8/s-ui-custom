package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"

	"github.com/robfig/cron/v3"
	"gorm.io/gorm"
)

type appTrafficRestoreProof struct {
	fromGeneration uint64
	db             *gorm.DB
	targetIdentity string
	accounting     *service.TrafficAccounting
	reporter       service.TrafficCycleJobReporter
	opts           service.TrafficAccountingSampleOptions
}

type appTrafficCycleState struct {
	accounting     *service.TrafficAccounting
	reporter       service.TrafficCycleJobReporter
	lifecycle      *service.ConfigTrafficCycleLifecycle
	job            *service.TrafficCycleJob
	generation     uint64
	opts           service.TrafficAccountingSampleOptions
	db             *gorm.DB
	targetIdentity string
	restoreProof   *appTrafficRestoreProof

	// Observability for same-package tests of the real CronJob.Start factory
	// callback; production never exposes or mutates these after start.
	factoryCalls  int
	statsJob      cron.Job
	enableTraffic bool
	bucketSeconds int64
	restoreGuard  func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)
}

// InjectTrafficCycle explicitly wires one isolated accounting ledger and
// failure reporter into this APP generation. It is never called by production
// NewApp/Init: default applications keep the legacy SaveStats stats job. The
// caller must stop using the provided accounting/reporter elsewhere and pass
// the same initialized accounting object to every stop/retry.
func (a *APP) InjectTrafficCycle(accounting *service.TrafficAccounting, reporter service.TrafficCycleJobReporter) error {
	if a == nil {
		return errors.New("traffic cycle injection: app is nil")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.configService == nil || a.cronJob == nil || a.core == nil {
		return errors.New("traffic cycle injection: app is not initialized")
	}
	if a.trafficCycle != nil {
		return errors.New("traffic cycle injection: already configured")
	}
	if a.started || a.stopping || a.stopPending {
		return errors.New("traffic cycle injection: app must be idle before injection")
	}
	generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		return fmt.Errorf("traffic cycle injection: database switch fence unavailable: %s", reason)
	}
	lifecycle, err := service.NewConfigTrafficCycleLifecycle(a.configService)
	if err != nil {
		return fmt.Errorf("traffic cycle injection: %w", err)
	}
	cycleJob, err := service.NewTrafficCycleJob(accounting, lifecycle, reporter)
	if err != nil {
		return fmt.Errorf("traffic cycle injection: %w", err)
	}
	db := database.GetDB()
	if db == nil {
		return errors.New("traffic cycle injection: database is not initialized")
	}
	targetIdentity, err := database.UsageBatchTargetIdentity(db)
	if err != nil {
		return fmt.Errorf("traffic cycle injection: database target identity: %w", err)
	}
	state := &appTrafficCycleState{
		accounting:     accounting,
		reporter:       reporter,
		lifecycle:      lifecycle,
		job:            cycleJob,
		generation:     generation,
		db:             db,
		targetIdentity: targetIdentity,
	}
	trafficAge, err := a.SettingService.GetTrafficAge()
	if err != nil {
		return fmt.Errorf("traffic cycle injection: traffic age: %w", err)
	}
	bucketSeconds, err := a.SettingService.GetStatsBucketSeconds()
	if err != nil {
		return fmt.Errorf("traffic cycle injection: stats bucket: %w", err)
	}
	initialOpts := service.TrafficAccountingSampleOptions{
		EnableTraffic: trafficAge > 0,
		BucketSeconds: bucketSeconds,
	}
	newCron := cronjob.NewCronJobWithStatsJobFactory(func(saveTraffic bool, bucketSeconds int64) (cron.Job, error) {
		statsJob, err := cronjob.NewTrafficCycleStatsJob(saveTraffic, bucketSeconds, cycleJob)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		if a.trafficCycle == state {
			state.factoryCalls++
			state.statsJob = statsJob
			state.enableTraffic = saveTraffic
			state.bucketSeconds = bucketSeconds
		}
		a.mu.Unlock()
		return statsJob, nil
	})
	guard, err := a.buildTrafficRestoreGuard(state, newCron, initialOpts)
	if err != nil {
		return fmt.Errorf("traffic cycle injection: restore guard: %w", err)
	}
	a.cronJob = newCron
	a.trafficCycle = state
	state.restoreGuard = guard
	if a.webServer == nil {
		return errors.New("traffic cycle injection: web server is not initialized")
	}
	a.webServer.SetTrafficRestoreGuard(guard)
	return nil
}

func (a *APP) buildTrafficRestoreGuard(state *appTrafficCycleState, cronJob *cronjob.CronJob, opts service.TrafficAccountingSampleOptions) (func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error), error) {
	generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		return nil, fmt.Errorf("database switch fence unavailable: %s", reason)
	}
	if generation != state.generation {
		return nil, fmt.Errorf("database generation changed: have %d want %d", generation, state.generation)
	}
	if cronJob == nil {
		return nil, errors.New("cronjob is nil")
	}
	baseGuard, err := service.NewTrafficRestoreGuard(service.TrafficRestoreGuardConfig{
		Lifecycle:     state.lifecycle,
		Accounting:    state.accounting,
		SampleOptions: opts,
		ConfirmSchedulerStopped: func(ctx context.Context) error {
			// Runs inside the API's existing switch-exclusive section: only
			// stop the same scheduler within the guard's bounded context. Do
			// not stop web/sub, reacquire the exclusive, or call APP.Stop.
			return cronJob.StopAndWait(ctx)
		},
	})
	if err != nil {
		return nil, err
	}
	// Observe only the explicit protected restore's successful return. This is
	// not a generic retry token: RestartApp later requires the fence to show
	// exactly the next unblocked generation for the same database target and
	// ledger, with the old core detached, before rebuilding a fresh state.
	wrapped := func(ctx context.Context, path string, manifest *database.BackupManifest) (database.RestoreResult, error) {
		result, restoreErr := baseGuard(ctx, path, manifest)
		if restoreErr == nil {
			a.mu.Lock()
			if a.trafficCycle == state {
				state.restoreProof = &appTrafficRestoreProof{
					fromGeneration: state.generation,
					db:             state.db,
					targetIdentity: state.targetIdentity,
					accounting:     state.accounting,
					reporter:       state.reporter,
					opts:           state.opts,
				}
			}
			a.mu.Unlock()
		}
		return result, restoreErr
	}
	return wrapped, nil
}

// promoteProtectedRestoreState consumes an observed protected-restore success
// only when the actual API switch order has advanced the fence to exactly the
// next unblocked generation for the same DB target/ledger and the old core is
// fully detached. It rebuilds a fresh lifecycle/job/cron state so the old
// tracker/generation can never be reused, and refuses stale/blocked/wrong
// target/mismatch states so the previous sticky safety block is preserved.
func (a *APP) promoteProtectedRestoreState(old *appTrafficCycleState) (bool, error) {
	if old == nil {
		return false, nil
	}
	a.mu.Lock()
	proof := old.restoreProof
	a.mu.Unlock()
	if proof == nil || proof.fromGeneration != old.generation || proof.db != old.db ||
		proof.targetIdentity != old.targetIdentity || proof.accounting != old.accounting ||
		a.configService == nil || a.core == nil {
		return false, nil
	}
	generation, ok, _ := service.DatabaseSwitchFence.CaptureGeneration()
	if !ok || generation != old.generation+1 {
		return false, nil
	}
	db := database.GetDB()
	if db == nil || db != proof.db {
		return false, nil
	}
	target, err := database.UsageBatchTargetIdentity(db)
	if err != nil || target != proof.targetIdentity {
		return false, nil
	}
	if a.core.IsRunning() || a.core.GetInstance() != nil {
		return false, nil
	}
	if status, err := proof.accounting.ReconciliationStatus(); err != nil || status.Blocked {
		return false, nil
	}
	lifecycle, err := service.NewConfigTrafficCycleLifecycle(a.configService)
	if err != nil {
		return false, err
	}
	cycleJob, err := service.NewTrafficCycleJob(proof.accounting, lifecycle, proof.reporter)
	if err != nil {
		return false, err
	}
	newState := &appTrafficCycleState{
		accounting:     proof.accounting,
		reporter:       proof.reporter,
		lifecycle:      lifecycle,
		job:            cycleJob,
		generation:     generation,
		opts:           proof.opts,
		db:             db,
		targetIdentity: target,
	}
	newCron := cronjob.NewCronJobWithStatsJobFactory(func(saveTraffic bool, bucketSeconds int64) (cron.Job, error) {
		statsJob, err := cronjob.NewTrafficCycleStatsJob(saveTraffic, bucketSeconds, cycleJob)
		if err != nil {
			return nil, err
		}
		a.mu.Lock()
		if a.trafficCycle == newState {
			newState.factoryCalls++
			newState.statsJob = statsJob
			newState.enableTraffic = saveTraffic
			newState.bucketSeconds = bucketSeconds
		}
		a.mu.Unlock()
		return statsJob, nil
	})
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.trafficCycle != old || old.restoreProof != proof {
		return false, nil
	}
	a.cronJob = newCron
	a.trafficCycle = newState
	return true, nil
}

// beginTrafficCycleStart reserves one shared database-switch slot for the
// original generation across the whole start attempt. The slot is acquired
// non-blockingly before listeners/core start; no switch is waited for while a
// normal slot is held. Default apps return a no-op release.
func (a *APP) beginTrafficCycleStart(trafficAge int, statsBucketSeconds int64) (func(), error) {
	a.mu.Lock()
	state := a.trafficCycle
	a.mu.Unlock()
	if state == nil {
		return func() {}, nil
	}
	current, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		return nil, fmt.Errorf("database switch fence unavailable: %s", reason)
	}
	if current != state.generation {
		return nil, fmt.Errorf("database generation changed: have %d want %d", current, state.generation)
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(state.generation); !ok {
		return nil, fmt.Errorf("database switch fence rejected start: %s", reason)
	}
	release := func() { service.DatabaseSwitchFence.EndNormal() }
	current, ok, reason = service.DatabaseSwitchFence.CaptureGeneration()
	if !ok || current != state.generation {
		release()
		if !ok {
			return nil, fmt.Errorf("database generation recheck unavailable: %s", reason)
		}
		return nil, fmt.Errorf("database generation changed during start: have %d want %d", current, state.generation)
	}
	a.mu.Lock()
	if a.trafficCycle != state {
		a.mu.Unlock()
		release()
		return nil, errors.New("traffic cycle configuration changed during start")
	}
	opts := service.TrafficAccountingSampleOptions{
		EnableTraffic: trafficAge > 0,
		BucketSeconds: statsBucketSeconds,
	}
	state.opts = opts
	a.mu.Unlock()
	guard, err := a.buildTrafficRestoreGuard(state, a.cronJob, opts)
	if err != nil {
		release()
		return nil, fmt.Errorf("restore guard: %w", err)
	}
	if a.webServer == nil {
		release()
		return nil, errors.New("restore guard: web server is not initialized")
	}
	// Install the fresh guard bound to this start's real history options before
	// web.Server initializes routes/listeners; failure leaves the APP stopped
	// rather than starting an unprotected panel.
	a.webServer.SetTrafficRestoreGuard(guard)
	a.mu.Lock()
	if a.trafficCycle == state {
		state.restoreGuard = guard
	}
	a.mu.Unlock()
	return release, nil
}

// stopCorePhaseWithTrafficCycle stops the injected old core and settles its
// residual traffic under the existing stop budget. It returns retryable=true
// only when stopCoreLocked was confirmed and the remaining failure is durable
// settlement (or the stop budget expired before core stop started); an
// unconfirmed stop/validation failure stays false and remains sticky in Stop.
func (a *APP) stopCorePhaseWithTrafficCycle(stopCtx context.Context) (bool, error) {
	a.mu.Lock()
	state := a.trafficCycle
	var opts service.TrafficAccountingSampleOptions
	if state != nil {
		opts = state.opts
	}
	a.mu.Unlock()
	if state == nil {
		stop := a.cronJob.DefaultTrafficStop()
		if stop != nil && a.coreStopHook == nil {
			retry, err := stop.StopCore(stopCtx, a.configService, a.core)
			if err == nil {
				a.cronJob.RetireDefaultTrafficStop(stop)
			}
			return retry, err
		}
		return false, a.stopCorePhase()
	}
	if err := stopCtx.Err(); err != nil {
		return true, err
	}
	// Acquire the normal fence slot only after cron and listener services have
	// been drained. It is non-blocking: if a database switch is active/blocked
	// we report the rejection without waiting while holding a normal slot.
	if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(state.generation); !ok {
		switch reason {
		case service.DatabaseSwitchBusyMessage:
			return true, fmt.Errorf("database switch in progress: %s", reason)
		case service.DatabaseSwitchStaleGenerationMessage:
			promoted, promoteErr := a.promoteProtectedRestoreState(state)
			if promoteErr != nil {
				return false, promoteErr
			}
			if promoted {
				return false, nil
			}
			return false, fmt.Errorf("database generation is stale: %s", reason)
		default:
			return false, fmt.Errorf("database switch fence unavailable: %s", reason)
		}
	}
	defer service.DatabaseSwitchFence.EndNormal()
	current, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
	if !ok || current != state.generation {
		if !ok {
			return false, fmt.Errorf("database generation recheck unavailable: %s", reason)
		}
		return false, fmt.Errorf("database generation changed before stop settlement: have %d want %d", current, state.generation)
	}
	result, err := state.lifecycle.StopCoreAndSettle(stopCtx, state.accounting, opts)
	if err != nil {
		if result.Stopped {
			return true, err
		}
		return false, err
	}
	if !result.Succeeded || !result.Stopped {
		return false, errors.New("traffic cycle stop did not confirm both core stop and final settlement")
	}
	return false, nil
}
