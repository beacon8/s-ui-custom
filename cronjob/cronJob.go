package cronjob

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"

	"github.com/robfig/cron/v3"
)

type CronJob struct {
	mu               sync.Mutex
	cron             *cron.Cron
	stopCtx          context.Context
	statsJobFactory  StatsJobFactory
	retireResetStats func()
}

func NewCronJob() *CronJob {
	return &CronJob{}
}

func cronContextDone(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

func (c *CronJob) Start(loc *time.Location, trafficAge int, statsBucketSeconds int64) error {
	if c == nil {
		return errors.New("cronjob is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopCtx != nil {
		if !cronContextDone(c.stopCtx) {
			return errors.New("cronjob previous stop still running")
		}
		c.stopCtx = nil
		c.cron = nil
	}
	if c.cron != nil {
		return errors.New("cronjob already started")
	}
	// Bind this scheduler to the current database generation before building
	// its jobs. A switch in progress or a quarantined fence must not start a
	// scheduler, and jobs from a replaced generation must not run against the
	// new database while SIGHUP restart is still pending.
	generation, fenceOK, fenceReason := service.DatabaseSwitchFence.CaptureGeneration()
	if !fenceOK {
		return errors.New("cronjob start rejected: " + fenceReason)
	}
	fenceGate := func(job cron.Job) cron.Job {
		return cron.FuncJob(func() {
			if ok, _ := service.DatabaseSwitchFence.TryEnterNormalForGeneration(generation); !ok {
				return
			}
			defer service.DatabaseSwitchFence.EndNormal()
			job.Run()
		})
	}

	// Recover: robfig/cron does not recover panics by default, and gin only
	// covers the HTTP side. SkipIfStillRunning: the stats job fires every 10s,
	// can block that long on the write lock, and overlapping runs each drain
	// the core's traffic counters. fenceGate is innermost so skipped ticks do
	// not take a shared slot and every admitted job releases it via defer even
	// on panic or error before Recover catches it.
	nextCron := cron.New(
		cron.WithLocation(loc),
		cron.WithParser(service.CronParser),
		cron.WithChain(
			cron.Recover(cron.DefaultLogger),
			cron.SkipIfStillRunning(cron.DefaultLogger),
			fenceGate,
		),
	)

	// Registered before Start, not from a goroutine racing it.
	addJob := func(spec string, job cron.Job, name string) {
		if _, err := nextCron.AddJob(spec, job); err != nil {
			logger.Warning("unable to schedule ", name, " <", spec, ">: ", err)
		}
	}

	// Start stats job
	statsJob, err := c.buildStatsJob(trafficAge > 0, statsBucketSeconds)
	if err != nil {
		return err
	}
	addJob("@every 10s", statsJob, "stats job")
	// Sample dynamic download policies on the same rhythm. Runs even when
	// historical traffic storage is off: it only reads the live counters.
	addJob("@every 10s", NewDynamicLimitJob(), "dynamic download limit job")
	// Start expiry job
	addJob("@every 1m", NewDepleteJob(), "deplete job")
	// Periodic global traffic reset. Polled rather than scheduled on the spec
	// itself: the spec was read once at start, so a saved change did nothing
	// until the panel was restarted.
	addJob("@every 1m", NewResetTrafficJob(), "traffic reset job")
	// Start deleting old stats
	if trafficAge > 0 {
		addJob("@daily", NewDelStatsJob(trafficAge), "old stats cleanup")
	}
	// Start core if it is not running. The default path keeps the original
	// 5s descriptor; the explicit injected stats path offsets the watchdog from
	// the 10s stats tick so the watchdog's core start does not steal
	// lifecycleMu on every stats tick.
	if c.statsJobFactory != nil {
		nextCron.Schedule(newTrafficCycleWatchdogSchedule(), NewCheckCoreJob())
	} else {
		addJob("@every 5s", NewCheckCoreJob(), "core watchdog")
	}
	// database WAL checkpoint
	addJob("@every 10m", NewWALCheckpointJob(), "WAL checkpoint")
	// Persistent scheduled .suibak backups; the job reads its saved settings
	// on every tick and uses a short interval so a 03:00 schedule is not late
	// by a full minute after startup.
	addJob("@every 30s", NewScheduledBackupJob(), "scheduled backup job")

	// Revalidate and hold a shared slot across publication/start so a switch
	// that raced the setup cannot leave this CronJob bound to an old or
	// uncertain generation. The slot is released immediately after Start.
	if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(generation); !ok {
		return errors.New("cronjob start rejected: " + reason)
	}
	defer service.DatabaseSwitchFence.EndNormal()
	c.retireResetStats = service.BindResetStatsScheduler(database.GetDB(), generation, c.statsJobFactory == nil, trafficAge > 0, statsBucketSeconds)
	c.cron = nextCron
	nextCron.Start()
	return nil
}

// Stop keeps the historical asynchronous behavior: it stops the scheduler
// and returns without waiting for already-entered jobs. The stop completion
// context and old scheduler reference are retained for StopAndWait/retry.
func (c *CronJob) Stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.stopLocked()
	c.mu.Unlock()
}

func (c *CronJob) stopLocked() {
	if c.cron == nil {
		if c.stopCtx != nil && cronContextDone(c.stopCtx) {
			c.stopCtx = nil
		}
		return
	}
	if c.stopCtx != nil {
		return
	}
	if c.retireResetStats != nil {
		c.retireResetStats()
		c.retireResetStats = nil
	}
	c.stopCtx = c.cron.Stop()
}

// StopAndWait stops the scheduler if not already stopped and waits on the
// native robfig cron completion context for every already-entered job to
// return. It is a narrow bounded/cancellable entry for future lifecycle
// callers; the existing Stop()/APP API is unchanged. On ctx cancellation or
// timeout the old cron reference and its completion context are retained, so
// a later StopAndWait can wait again and Start refuses to create a second
// scheduler until completion is observed. Completion clears the old reference
// so the same CronJob can be started again.
func (c *CronJob) StopAndWait(ctx context.Context) error {
	if c == nil {
		return errors.New("cronjob is nil")
	}
	if ctx == nil {
		return errors.New("cronjob stop wait context is nil")
	}
	c.mu.Lock()
	c.stopLocked()
	stopCtx := c.stopCtx
	c.mu.Unlock()
	if stopCtx == nil {
		return nil
	}
	for {
		select {
		case <-stopCtx.Done():
			c.finishStopWait(stopCtx)
			return nil
		default:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-stopCtx.Done():
		case <-ctx.Done():
		}
	}
}

func (c *CronJob) finishStopWait(stopCtx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopCtx == stopCtx && cronContextDone(stopCtx) {
		c.stopCtx = nil
		c.cron = nil
	}
}
