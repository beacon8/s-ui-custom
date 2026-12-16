package app

import (
	"context"
	"errors"
	"fmt"

	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/service"

	"github.com/robfig/cron/v3"
)

type appTrafficCycleState struct {
	accounting *service.TrafficAccounting
	lifecycle  *service.ConfigTrafficCycleLifecycle
	job        *service.TrafficCycleJob
	generation uint64
	opts       service.TrafficAccountingSampleOptions

	// Observability for same-package tests of the real CronJob.Start factory
	// callback; production never exposes or mutates these after start.
	factoryCalls  int
	statsJob      cron.Job
	enableTraffic bool
	bucketSeconds int64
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
	state := &appTrafficCycleState{
		accounting: accounting,
		lifecycle:  lifecycle,
		job:        cycleJob,
		generation: generation,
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
	a.cronJob = newCron
	a.trafficCycle = state
	return nil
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
	state.opts = service.TrafficAccountingSampleOptions{
		EnableTraffic: trafficAge > 0,
		BucketSeconds: statsBucketSeconds,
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
