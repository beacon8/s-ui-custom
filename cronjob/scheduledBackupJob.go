package cronjob

import (
	"errors"

	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
)

type ScheduledBackupJob struct {
	service *service.DatabaseAdminService
}

func NewScheduledBackupJob() *ScheduledBackupJob {
	return &ScheduledBackupJob{service: &service.DatabaseAdminService{}}
}

func (j *ScheduledBackupJob) Run() {
	ran, info, err := j.service.RunScheduledBackup()
	if err != nil {
		if errors.Is(err, service.ErrDatabaseOperationInProgress) {
			logger.Warning("ScheduledBackupJob: skipped, ", err)
			return
		}
		logger.Warning("ScheduledBackupJob: ", err)
		return
	}
	if ran && info != nil {
		logger.Info("ScheduledBackupJob: backup created ", info.ID)
	}
}
