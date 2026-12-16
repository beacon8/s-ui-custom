package cronjob

import (
	"errors"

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
