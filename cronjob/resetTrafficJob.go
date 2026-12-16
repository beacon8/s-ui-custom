package cronjob

import (
	"errors"
	"time"

	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
)

type ResetTrafficJob struct {
	service.ClientService
	service.InboundService
	service.SettingService
}

func NewResetTrafficJob() *ResetTrafficJob {
	return &ResetTrafficJob{}
}

// Run reads the schedule and armed boundary inside one DB transaction and
// either arms the first boundary, waits, or resets all clients while advancing
// globalResetLast atomically. Core updates happen only after that commit.
func (s *ResetTrafficJob) Run() {
	_ = s.run()
}

func (s *ResetTrafficJob) run() error {
	loc, err := s.SettingService.GetTimeLocation()
	if err != nil {
		logger.Warning("ResetTrafficJob: get time location failed: ", err)
		return err
	}
	now := time.Now().In(loc)
	result, err := s.ClientService.RunScheduledGlobalReset(now)
	if err != nil {
		logger.Warning("ResetTrafficJob: scheduled reset failed: ", err)
		return err
	}
	switch result.State {
	case service.ScheduledGlobalResetDisabled, service.ScheduledGlobalResetWaiting:
		return nil
	case service.ScheduledGlobalResetInvalid:
		logger.Debug("ResetTrafficJob: invalid cron spec <", result.Spec, ">: ", result.InvalidErr)
		return nil
	case service.ScheduledGlobalResetArmed:
		logger.Info("ResetTrafficJob: next reset at ", time.Unix(result.NextReset, 0).In(loc).Format(time.RFC3339))
		return nil
	case service.ScheduledGlobalResetReset:
		// The reset transaction registered the core apply version atomically.
		// Publish happened after that commit; a failed attempt remains pending
		// for RetryCoreApply instead of running UpdateInboundsUsers again.
		if result.CoreApplyResult.State == "failed" {
			logger.Error("ResetTrafficJob: reset committed; core apply failed; RetryCoreApply reconciliation required: ", result.CoreApplyResult.Error)
			return errors.New("core apply failed after committed reset")
		}
		if result.CoreApply.Version > 0 && result.CoreApplyResult.State == "pending" {
			logger.Warning("ResetTrafficJob: reset committed; core apply pending version ", result.CoreApply.Version, "; RetryCoreApply required")
		}
		logger.Info("ResetTrafficJob: traffic reset for all clients; next reset at ", time.Unix(result.NextReset, 0).In(loc).Format(time.RFC3339))
		return nil
	default:
		logger.Warning("ResetTrafficJob: unknown scheduled reset state")
		return errors.New("unknown scheduled global reset state")
	}
}
