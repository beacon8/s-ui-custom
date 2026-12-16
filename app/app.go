package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/sub"
	"github.com/alireza0/s-ui/web"

	"github.com/op/go-logging"
)

type APP struct {
	service.SettingService
	configService *service.ConfigService
	webServer     *web.Server
	subServer     *sub.Server
	cronJob       *cronjob.CronJob
	logger        *logging.Logger
	core          *core.Core
}

func NewApp() *APP {
	return &APP{}
}

func (a *APP) Init() error {
	log.Printf("%v %v", config.GetName(), config.GetVersion())

	a.initLog()

	err := database.InitDB(config.GetDBPath())
	if err != nil {
		return err
	}

	// Init Setting
	a.SettingService.GetAllSetting()

	// Older subscription rows predate the 22-character capability URL. Fill
	// their short codes once, before any page or subscription link is served.
	if err := service.EnsureSubscriptionShortCodes(); err != nil {
		return err
	}

	a.core = core.NewCore()

	a.cronJob = cronjob.NewCronJob()
	a.webServer = web.NewServer()
	a.subServer = sub.NewServer()
	if page, err := web.CustomerPage(); err == nil {
		if assets, err := web.StaticAssets(); err == nil {
			a.subServer.SetCustomerAssets(page, assets)
		}
	}

	a.configService = service.NewConfigService(a.core)

	return nil
}

func (a *APP) Start() error {
	loc, err := a.SettingService.GetTimeLocation()
	if err != nil {
		return err
	}

	trafficAge, err := a.SettingService.GetTrafficAge()
	if err != nil {
		return err
	}

	statsBucketSeconds, err := a.SettingService.GetStatsBucketSeconds()
	if err != nil {
		return err
	}

	err = a.cronJob.Start(loc, trafficAge, statsBucketSeconds)
	if err != nil {
		return err
	}

	err = a.webServer.Start()
	if err != nil {
		return err
	}

	err = a.subServer.Start()
	if err != nil {
		return err
	}

	// StartCore does nothing while maintenance is on, so say why rather than
	// leave the operator looking at a panel that came up with no core.
	if maintenance, mErr := a.SettingService.GetMaintenance(); mErr == nil && maintenance {
		logger.Warning("maintenance mode is on: core not started, clients cannot connect")
	} else {
		if err = a.configService.StartCore(); err != nil {
			logger.Error(err)
			return err
		}
	}

	return nil
}

var appCronStopWaitBudget = 30 * time.Second

func appBoundedStopContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if ctx == nil {
		return nil, nil, errors.New("context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}, nil
	}
	bounded, cancel := context.WithTimeout(ctx, appCronStopWaitBudget)
	return bounded, cancel, nil
}

// Stop waits for the cron scheduler's already-entered jobs inside the caller's
// bounded context before touching sub/web/core. If the wait fails, it returns
// an error without stopping services or releasing the caller's runtime lock,
// leaving the same CronJob stop state retryable by the next signal.
func (a *APP) Stop(ctx context.Context) error {
	if a == nil {
		return errors.New("stop app: app is nil")
	}
	stopCtx, cancel, err := appBoundedStopContext(ctx)
	if err != nil {
		return fmt.Errorf("stop app: cron wait context: %w", err)
	}
	defer cancel()
	if a.cronJob == nil {
		return errors.New("stop app: cronjob is not initialized")
	}
	if err := a.cronJob.StopAndWait(stopCtx); err != nil {
		return fmt.Errorf("stop app: cronjob wait: %w", err)
	}
	if err := stopCtx.Err(); err != nil {
		return fmt.Errorf("stop app: cronjob wait budget exhausted: %w", err)
	}
	if a.subServer != nil {
		if err := a.subServer.Stop(); err != nil {
			logger.Warning("stop Sub Server err:", err)
		}
	}
	if a.webServer != nil {
		if err := a.webServer.Stop(); err != nil {
			logger.Warning("stop Web Server err:", err)
		}
	}
	if a.configService != nil {
		if err := a.configService.StopCore(); err != nil {
			logger.Warning("stop Core err:", err)
		}
	}
	return nil
}

func (a *APP) initLog() {
	switch config.GetLogLevel() {
	case config.Debug:
		logger.InitLogger(logging.DEBUG)
	case config.Info:
		logger.InitLogger(logging.INFO)
	case config.Warn:
		logger.InitLogger(logging.WARNING)
	case config.Error:
		logger.InitLogger(logging.ERROR)
	default:
		log.Fatal("unknown log level:", config.GetLogLevel())
	}
}

// RestartApp stops cron/services/core with the same bounded wait budget and
// only starts a fresh lifecycle after that stop succeeds. A Start error is
// returned to the caller/main loop rather than discarded.
func (a *APP) RestartApp(ctx context.Context) error {
	if err := a.Stop(ctx); err != nil {
		return fmt.Errorf("restart app: %w", err)
	}
	if err := a.Start(); err != nil {
		return fmt.Errorf("restart app: start: %w", err)
	}
	return nil
}

func (a *APP) GetCore() *core.Core {
	return a.core
}
