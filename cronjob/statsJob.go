package cronjob

import (
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
)

type StatsJob struct {
	service.StatsService
	enableTraffic bool
	bucketSeconds int64
	cycleJob      *service.TrafficCycleJob
}

func NewStatsJob(saveTraffic bool, bucketSeconds int64) *StatsJob {
	return &StatsJob{
		enableTraffic: saveTraffic,
		bucketSeconds: bucketSeconds,
	}
}

func (s *StatsJob) Run() {
	if s.cycleJob != nil {
		// The injected reporter receives every success/failure; never swallow or
		// fall back to SaveStats here.
		s.cycleJob.Run(service.TrafficAccountingSampleOptions{
			EnableTraffic: s.enableTraffic,
			BucketSeconds: s.bucketSeconds,
		})
		return
	}
	err := s.StatsService.SaveStats(s.enableTraffic, s.bucketSeconds)
	if err != nil {
		logger.Warning("Get stats failed: ", err)
		return
	}
}
