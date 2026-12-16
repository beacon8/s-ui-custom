package cronjob

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/op/go-logging"
	"github.com/robfig/cron/v3"
)

func TestLegacyResetStatsSchedulerBindingLifecycle(t *testing.T) {
	logger.InitLogger(logging.ERROR)
	statsJobForEachBackend(t, func(t *testing.T) {
		db, client := statsJobSetupDB(t)
		legacyCore := core.NewCore()
		if err := legacyCore.Start([]byte(`{"log":{"disabled":true}}`)); err != nil {
			t.Fatal(err)
		}
		service.NewConfigService(legacyCore)
		t.Cleanup(func() {
			_ = legacyCore.Stop()
			service.NewConfigService(nil)
		})
		tracker := legacyCore.GetInstance().SessionTracker()
		start := func(job *CronJob, age int, bucket int64) {
			t.Helper()
			if err := job.Start(time.UTC, age, bucket); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { statsJobStop(t, job) })
		}
		old, current := NewCronJob(), NewCronJob()
		start(old, 0, 60)
		start(current, 30, 1<<40)
		broken := NewCronJobWithStatsJobFactory(func(bool, int64) (cron.Job, error) { return nil, errors.New("synthetic start failure") })
		if err := broken.Start(time.UTC, 0, 1); err == nil {
			t.Fatal("invalid stats factory started")
		}
		statsJobStop(t, old)
		clients := &service.ClientService{}
		statsJobInjectTraffic(t, tracker, uint64(client.Id), client.Name, 3, 4)
		if _, err := clients.ResetAllClientsTraffic(); err != nil {
			t.Fatalf("current default binding lost after failed start or old stop: %v", err)
		}
		var history []model.Stats
		if err := db.Where("resource = ? AND tag = ?", "user", client.Name).Find(&history).Error; err != nil || len(history) != 2 || history[0].DateTime != 0 || history[1].DateTime != 0 {
			t.Fatalf("cut did not use current scheduled history options: %+v, %v", history, err)
		}
		statsJobStop(t, current)
		statsJobInjectTraffic(t, tracker, uint64(client.Id), client.Name, 4, 6)
		mustBlock := func() {
			t.Helper()
			_, err := clients.ResetAllClientsTraffic()
			var ce *service.ClientResourceError
			if !errors.As(err, &ce) || ce.Code != "DB_BUSY" {
				t.Fatalf("unbound or explicit scheduler allowed a default cut: %v", err)
			}
		}
		mustBlock()
		start(current, 30, 1<<40)
		accounting, err := service.NewTrafficAccounting(filepath.Join(t.TempDir(), "spool"))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle := &statsJobLifecycle{target: service.TrafficCycleJobTarget{Tracker: tracker, DB: db}}
		cycleJob, err := service.NewTrafficCycleJob(accounting, lifecycle, (&statsJobReports{}).report)
		if err != nil {
			t.Fatal(err)
		}
		explicit := NewCronJobWithStatsJobFactory(func(saveTraffic bool, bucketSeconds int64) (cron.Job, error) {
			return NewTrafficCycleStatsJob(saveTraffic, bucketSeconds, cycleJob)
		})
		start(explicit, 0, 60)
		mustBlock()
		if lifecycle.calls() != 0 || tracker.TrafficBatchMode() {
			t.Fatal("test did not check the explicit path before its first batch")
		}
		statsJobStop(t, current)
		mustBlock()
		statsJobStop(t, explicit)
		start(current, 0, 60)
		if _, err := clients.ResetAllClientsTraffic(); err != nil {
			t.Fatalf("default reset after scheduler restart: %v", err)
		}
		var usage model.ClientUsage
		if err := db.First(&usage, "client_id = ?", client.Id).Error; err != nil || usage.TotalUp != 7 || usage.TotalDown != 10 || usage.BaseUp != 7 || usage.BaseDown != 10 || usage.Cycle != 2 {
			t.Fatalf("restart double-counted or lost traffic: %+v err=%v", usage, err)
		}
		if err := db.Where("resource = ? AND tag = ?", "user", client.Name).Find(&history).Error; err != nil || len(history) != 2 {
			t.Fatalf("history disabled on restart but history changed: %+v, %v", history, err)
		}
	})
}
