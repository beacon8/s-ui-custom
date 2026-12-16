package cronjob

import (
	"time"

	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
)

type DepleteJob struct {
	service.ClientService
	service.InboundService
}

func NewDepleteJob() *DepleteJob {
	return new(DepleteJob)
}

func (s *DepleteJob) Run() {
	result, err := s.ClientService.RunScheduledDepleteClients(time.Now())
	if err != nil {
		logger.Warning("Disable depleted users failed: ", err)
		return
	}
	if result.CoreApply.Version > 0 {
		switch result.CoreApplyResult.State {
		case "failed":
			logger.Error("DepleteJob: depletion committed; core apply failed; RetryCoreApply reconciliation required: ", result.CoreApplyResult.Error)
			return
		case "pending":
			logger.Warning("DepleteJob: depletion committed; core apply pending version ", result.CoreApply.Version, "; RetryCoreApply required")
		}
	}
}
