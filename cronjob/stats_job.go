package cronjob

import (
	"errors"
	"sync"
	"time"

	"github.com/alireza0/s-ui/service"

	"github.com/robfig/cron/v3"
)

// StatsJobFactory builds the single stats job registered for one CronJob
// Start. It receives the real history switch (trafficAge > 0) and bucket width
// from Start. The default nil factory keeps NewStatsJob/SaveStats unchanged.
type StatsJobFactory func(saveTraffic bool, bucketSeconds int64) (cron.Job, error)

// NewCronJobWithStatsJobFactory returns a CronJob whose stats job construction
// is injected by an isolated caller. It changes no other job registration and
// does not enable persistent billing in production constructors.
func NewCronJobWithStatsJobFactory(factory StatsJobFactory) *CronJob {
	return &CronJob{statsJobFactory: factory}
}

func (c *CronJob) buildStatsJob(saveTraffic bool, bucketSeconds int64) (cron.Job, error) {
	if c == nil || c.statsJobFactory == nil {
		return NewStatsJob(saveTraffic, bucketSeconds), nil
	}
	job, err := c.statsJobFactory(saveTraffic, bucketSeconds)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, errors.New("stats job factory returned nil job")
	}
	return job, nil
}

// NewTrafficCycleStatsJob builds the persistent single-consumer StatsJob: Run
// only calls the injected TrafficCycleJob (RunTrafficCycle), never SaveStats.
func NewTrafficCycleStatsJob(saveTraffic bool, bucketSeconds int64, cycleJob *service.TrafficCycleJob) (*StatsJob, error) {
	if cycleJob == nil {
		return nil, errors.New("traffic cycle stats job requires an initialized traffic cycle job")
	}
	return &StatsJob{
		enableTraffic: saveTraffic,
		bucketSeconds: bucketSeconds,
		cycleJob:      cycleJob,
	}, nil
}

// trafficCycleWatchdogSchedule keeps the explicit injected persistent stats
// path from colliding with the core watchdog on the same wall-clock second.
// The default scheduler still uses the original "@every 5s" descriptor; only
// NewCronJobWithStatsJobFactory uses this offset schedule. It anchors once to
// the scheduler's own first tick time, then runs every delay with a fixed
// offset (2s) that cannot equal the 10s stats tick phase.
type trafficCycleWatchdogSchedule struct {
	delay  time.Duration
	offset time.Duration
	mu     sync.Mutex
	next   time.Time
}

func newTrafficCycleWatchdogSchedule() *trafficCycleWatchdogSchedule {
	return &trafficCycleWatchdogSchedule{delay: 5 * time.Second, offset: 2 * time.Second}
}

func (s *trafficCycleWatchdogSchedule) Next(now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next.IsZero() {
		base := now.Add(-time.Duration(now.Nanosecond()) * time.Nanosecond)
		s.next = base.Add(s.delay + s.offset)
		return s.next
	}
	s.next = s.next.Add(s.delay)
	for !s.next.After(now) {
		s.next = s.next.Add(s.delay)
	}
	return s.next
}
