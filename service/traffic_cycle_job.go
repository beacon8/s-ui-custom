package service

import (
	"errors"
	"fmt"

	"github.com/alireza0/s-ui/core"

	"gorm.io/gorm"
)

// ErrTrafficCycleLifecycleUnproven is returned before any sampling when the
// lifecycle owner cannot prove it captured the current active tracker/database
// pair. Callers must not retry against a guessed tracker or fall back to
// SaveStats; the isolated owner reports the error to its holder and resolves
// the lifecycle first.
var ErrTrafficCycleLifecycleUnproven = errors.New("traffic cycle lifecycle cannot be proven current")

// ErrTrafficCycleJobInvalid reports a missing explicit job dependency.
var ErrTrafficCycleJobInvalid = errors.New("traffic cycle job configuration is invalid")

// TrafficCycleJobTarget is an explicit snapshot supplied by the lifecycle
// owner that owns the running core/tracker and database handle. Release must
// end the owner's switch/stop barrier for this capture and is always called
// after the cycle attempt (nil-only when the owner has no barrier to release).
type TrafficCycleJobTarget struct {
	Tracker *core.SessionTracker
	DB      *gorm.DB
	Release func()
}

// TrafficCycleJobLifecycle is implemented by the isolated caller that owns
// the current core/tracker, database generation and any switch/restore
// barrier. AcquireTrafficCycleTarget must fail closed (wrapping
// ErrTrafficCycleLifecycleUnproven) whenever the core is stopped/starting,
// switching instances, draining a retired tracker, or the database handle is
// unavailable/replaced; it must not return a stale or newly guessed tracker.
type TrafficCycleJobLifecycle interface {
	AcquireTrafficCycleTarget() (TrafficCycleJobTarget, error)
}

// TrafficCycleJobReport is delivered once per Run to the injected holder.
// On failure Result may still contain durable progress committed before the
// error, but must never be treated as a completed cycle.
type TrafficCycleJobReport struct {
	Result TrafficAccountingCycleResult
	Err    error
}

// TrafficCycleJobReporter receives every cycle attempt outcome, including
// lifecycle refusals before RunTrafficCycle is called. It is required so
// failures are never silently swallowed by a scheduler callback.
type TrafficCycleJobReporter func(TrafficCycleJobReport)

// TrafficCycleJob is the injected persistent consumer for the scheduled stats
// job. It only calls TrafficAccounting.RunTrafficCycle with the lifecycle
// owner's explicit tracker/database and the real history switch/bucket width
// passed by the scheduler caller. It has no global switch, never calls
// SaveStats or activeSessionTracker, and never stops or fakes stopping core.
type TrafficCycleJob struct {
	accounting *TrafficAccounting
	lifecycle  TrafficCycleJobLifecycle
	reporter   TrafficCycleJobReporter
}

func NewTrafficCycleJob(accounting *TrafficAccounting, lifecycle TrafficCycleJobLifecycle, reporter TrafficCycleJobReporter) (*TrafficCycleJob, error) {
	if accounting == nil {
		return nil, fmt.Errorf("%w: traffic accounting is nil", ErrTrafficCycleJobInvalid)
	}
	if lifecycle == nil {
		return nil, fmt.Errorf("%w: lifecycle source is nil", ErrTrafficCycleJobInvalid)
	}
	if reporter == nil {
		return nil, fmt.Errorf("%w: failure reporter is nil", ErrTrafficCycleJobInvalid)
	}
	return &TrafficCycleJob{accounting: accounting, lifecycle: lifecycle, reporter: reporter}, nil
}

// Run executes at most one RunTrafficCycle for the currently acquired
// tracker/database and reports the result to the holder. A nil/partial target,
// lifecycle error, unavailable database or cycle failure is returned with its
// original error chain and never falls back to legacy SaveStats.
func (j *TrafficCycleJob) Run(opts TrafficAccountingSampleOptions) TrafficCycleJobReport {
	if j == nil || j.accounting == nil || j.lifecycle == nil || j.reporter == nil {
		report := TrafficCycleJobReport{Err: fmt.Errorf("%w: traffic cycle job is not initialized", ErrTrafficCycleJobInvalid)}
		if j != nil && j.reporter != nil {
			j.reporter(report)
		}
		return report
	}
	report := j.execute(opts)
	j.reporter(report)
	return report
}

func (j *TrafficCycleJob) execute(opts TrafficAccountingSampleOptions) (report TrafficCycleJobReport) {
	target, err := j.lifecycle.AcquireTrafficCycleTarget()
	if err != nil {
		report.Err = err
		return report
	}
	if target.Release != nil {
		defer target.Release()
	}
	if target.Tracker == nil || target.DB == nil {
		report.Err = fmt.Errorf("%w: lifecycle returned nil tracker or database (wiring point: run under the owner's active tracker/db acquisition, not the global core or database lookup)", ErrTrafficCycleLifecycleUnproven)
		return report
	}
	report.Result, report.Err = j.accounting.RunTrafficCycle(target.Tracker, target.DB, opts)
	return report
}
