package cronjob

import (
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
)

// DynamicLimitJob runs the dynamic download sampler on the same ten-second
// rhythm as the stats job. It only reads cumulative counters, so disabling
// historical traffic storage does not affect it.
type DynamicLimitJob struct{}

func NewDynamicLimitJob() *DynamicLimitJob {
	return &DynamicLimitJob{}
}

func (j *DynamicLimitJob) Run() {
	if err := service.RunDynamicLimitTick(); err != nil {
		logger.Warning("dynamic download limit tick failed: ", err)
	}
}
