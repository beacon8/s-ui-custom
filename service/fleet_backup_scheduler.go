package service

import (
	"context"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

var (
	fleetSchedMu     sync.Mutex
	fleetSchedCancel context.CancelFunc
	fleetSchedWG     sync.WaitGroup
	fleetPlanRunning = map[uint]bool{}
)

// StartFleetBackupScheduler launches the singleton background scheduler that
// evaluates due fleet_backup_plans every 30s.
func StartFleetBackupScheduler(parent context.Context, tickInterval time.Duration) {
	fleetSchedMu.Lock()
	defer fleetSchedMu.Unlock()
	if fleetSchedCancel != nil {
		return
	}
	if tickInterval <= 0 {
		tickInterval = 30 * time.Second
	}
	ctx, cancel := context.WithCancel(parent)
	fleetSchedCancel = cancel
	fleetSchedWG.Add(1)
	go func() {
		defer fleetSchedWG.Done()
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				RunDueFleetBackupPlans(ctx, &FleetBackupService{}, time.Now())
			}
		}
	}()
}

// StopFleetBackupScheduler stops the scheduler and waits for completion.
func StopFleetBackupScheduler() {
	fleetSchedMu.Lock()
	cancel := fleetSchedCancel
	fleetSchedCancel = nil
	fleetSchedMu.Unlock()
	if cancel != nil {
		cancel()
	}
	fleetSchedWG.Wait()
}

// RunDueFleetBackupPlans executes every enabled plan with NextRunAt <= now.
// Exposed for deterministic testing without waiting on a ticker.
func RunDueFleetBackupPlans(ctx context.Context, svc *FleetBackupService, now time.Time) {
	if svc == nil {
		svc = &FleetBackupService{}
	}
	db := svc.db()
	if db == nil {
		return
	}
	var plans []model.FleetBackupPlan
	if err := db.Where("enabled = ? AND next_run_at > 0 AND next_run_at <= ?", true, now.Unix()).Find(&plans).Error; err != nil {
		return
	}
	for i := range plans {
		plan := plans[i]
		fleetSchedMu.Lock()
		if fleetPlanRunning[plan.Id] {
			fleetSchedMu.Unlock()
			continue
		}
		fleetPlanRunning[plan.Id] = true
		fleetSchedMu.Unlock()

		// Advance next_run_at immediately so a slow run cannot double-trigger.
		next := ComputeNextRunAt(&plan, now)
		_ = db.Model(&model.FleetBackupPlan{}).Where("id = ?", plan.Id).Update("next_run_at", next).Error

		go func(p model.FleetBackupPlan) {
			defer func() {
				fleetSchedMu.Lock()
				delete(fleetPlanRunning, p.Id)
				fleetSchedMu.Unlock()
			}()
			runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
			defer cancel()
			_, _ = svc.RunPlanNow(runCtx, p.Id, "scheduler")
		}(plan)
	}
}
