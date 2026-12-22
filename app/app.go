package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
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

	mu          sync.Mutex
	started     bool
	stopping    bool
	stopPending bool
	// coreStopErr is sticky for this APP generation: Core.Stop detaches its
	// instance before Close, so a later empty Stop returning nil cannot prove
	// the failed Close succeeded. In-process only; never cleared.
	coreStopErr error

	// Instance-only failure seams used by same-package tests. Production
	// leaves them nil and calls the real settings/service/core methods below.
	settingsLoadHook func() error
	coreStartHook    func() error
	coreStopHook     func() error

	// trafficCycle is populated only by the explicit isolated
	// InjectTrafficCycle call. Default NewApp/Init leaves it nil so cron keeps
	// the legacy SaveStats consumer and all stop/restart paths are unchanged.
	trafficCycle *appTrafficCycleState

	agentCancel context.CancelFunc
	agentWG     sync.WaitGroup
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
	if err := a.loadSettingsForInit(); err != nil {
		return fmt.Errorf("init app: settings: %w", err)
	}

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
	coreErr, err := a.start()
	if err != nil {
		return err
	}
	// Initial startup intentionally leaves a panel/subscription service up when
	// only the core failed, so the operator can repair configuration instead of
	// hitting log.Fatal on a panel that never came up. The error is already
	// logged and RestartApp still returns it to the signal loop.
	_ = coreErr
	return nil
}

func (a *APP) start() (coreErr error, err error) {
	if a == nil {
		return nil, errors.New("start app: app is nil")
	}
	a.mu.Lock()
	if a.coreStopErr != nil {
		sticky := a.coreStopErr
		a.mu.Unlock()
		return nil, fmt.Errorf("start app: blocked until manual reconciliation: %w", sticky)
	}
	if a.stopping || a.stopPending {
		a.mu.Unlock()
		return nil, errors.New("start app: previous stop incomplete")
	}
	if a.started {
		a.mu.Unlock()
		return nil, errors.New("start app: already started")
	}
	defaultTraffic := a.trafficCycle == nil
	a.mu.Unlock()
	if a.cronJob == nil || a.webServer == nil || a.subServer == nil || a.configService == nil {
		return nil, errors.New("start app: app is not initialized")
	}
	// Read startup settings, bind the default cron and start the core under
	// one database generation. Restore/import can only proceed after it returns.
	if defaultTraffic {
		if ok, reason := service.DatabaseSwitchFence.TryEnterNormal(); !ok {
			return nil, fmt.Errorf("start app: database unavailable: %s", reason)
		}
		defer service.DatabaseSwitchFence.EndNormal()
	}
	loc, err := a.SettingService.GetTimeLocation()
	if err != nil {
		return nil, fmt.Errorf("start app: time location: %w", err)
	}
	trafficAge, err := a.SettingService.GetTrafficAge()
	if err != nil {
		return nil, fmt.Errorf("start app: traffic age: %w", err)
	}
	statsBucketSeconds, err := a.SettingService.GetStatsBucketSeconds()
	if err != nil {
		return nil, fmt.Errorf("start app: stats bucket: %w", err)
	}
	finishTrafficCycleFence, err := a.beginTrafficCycleStart(trafficAge, statsBucketSeconds)
	if err != nil {
		return nil, fmt.Errorf("start app: traffic cycle: %w", err)
	}
	defer finishTrafficCycleFence()

	// Start listener-facing servers before scheduling cron so a bind/config
	// failure leaves no fresh cron/watchdog behind. On later failure, roll back
	// only the services started in this attempt, preserving both errors.
	webStarted := false
	subStarted := false
	if err := a.webServer.Start(); err != nil {
		return nil, fmt.Errorf("start app: web server: %w", err)
	}
	webStarted = true
	if err := a.subServer.Start(); err != nil {
		cleanupErr := a.rollbackStarted(webStarted, subStarted)
		return nil, a.startFailure(fmt.Errorf("start app: sub server: %w", err), cleanupErr)
	}
	subStarted = true
	if err := a.cronJob.Start(loc, trafficAge, statsBucketSeconds); err != nil {
		cleanupErr := a.rollbackStarted(webStarted, subStarted)
		return nil, a.startFailure(fmt.Errorf("start app: cron: %w", err), cleanupErr)
	}
	a.mu.Lock()
	a.started = true
	a.mu.Unlock()

	// Start multi-node hub telemetry collector, pull poller, and optional
	// embedded reverse-tunnel agent (when SUI_HUB_* env vars are configured).
	fleetCtx := a.webServer.GetCtx()
	service.EnsureLocalNodeCollector(fleetCtx)
	service.StartPullPoller(fleetCtx, 10*time.Second)
	service.StartFleetBackupScheduler(fleetCtx, 30*time.Second)
	a.startEmbeddedAgent(fleetCtx)

	// StartCore does nothing while maintenance is on, so say why rather than
	// leave the operator looking at a panel that came up with no core.
	if err := a.startCorePhase(); err != nil {
		logger.Error(err)
		coreErr = err
	}
	return coreErr, nil
}

func (a *APP) loadSettingsForInit() error {
	if a.settingsLoadHook != nil {
		return a.settingsLoadHook()
	}
	_, err := a.SettingService.GetAllSetting()
	return err
}

// startCorePhase holds the actual maintenance decision and StartCore call so a
// same-package test can inject a stage error on this instance without starting
// a real core or touching any production maintenance/config bypass.
func (a *APP) startCorePhase() error {
	if a.coreStartHook != nil {
		return a.coreStartHook()
	}
	if maintenance, mErr := a.SettingService.GetMaintenance(); mErr == nil && maintenance {
		logger.Warning("maintenance mode is on: core not started, clients cannot connect")
		return nil
	}
	return a.configService.StartCore()
}

func (a *APP) stopCorePhase() error {
	if a.coreStopHook != nil {
		return a.coreStopHook()
	}
	if a.configService == nil {
		return nil
	}
	return a.configService.StopCore()
}

// rollbackStarted reverses services started by this Start attempt using the
// shared bounded stop budget. It does not touch cron because cron is only
// started after both listener-facing servers succeed.
func (a *APP) rollbackStarted(webStarted, subStarted bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), appCronStopWaitBudget)
	defer cancel()
	var errs []error
	if subStarted && a.subServer != nil {
		if err := a.subServer.StopContext(ctx); err != nil {
			errs = append(errs, fmt.Errorf("sub server: %w", err))
		}
	}
	if webStarted && a.webServer != nil {
		if err := a.webServer.StopContext(ctx); err != nil {
			errs = append(errs, fmt.Errorf("web server: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (a *APP) startFailure(startErr, cleanupErr error) error {
	if cleanupErr == nil {
		return startErr
	}
	// A failed rollback leaves partially-stopped services in place. Block any
	// new generation until a later Stop retries and clears this state.
	a.mu.Lock()
	a.stopPending = true
	a.mu.Unlock()
	return errors.Join(startErr, fmt.Errorf("start rollback: %w", cleanupErr))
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

func coreStopUnconfirmedError(err error) error {
	return fmt.Errorf("stop app: core: old core stop unconfirmed (old core and billing state is not proven safe; manual reconciliation required before retry or restart): %w", err)
}

// Stop waits for cron inside the caller's context, then drains sub/web using
// the same shared budget, and finally stops core. A failure is reported with
// its phase so the caller keeps the runtime lock and can retry the same old
// services; Start rejects new generations while a stop is incomplete. Core.Stop
// has no context parameter and is not claimed to honor this deadline.
func (a *APP) Stop(ctx context.Context) error {
	if a == nil {
		return errors.New("stop app: app is nil")
	}
	a.mu.Lock()
	if a.coreStopErr != nil {
		sticky := a.coreStopErr
		a.mu.Unlock()
		return sticky
	}
	if a.stopping {
		a.mu.Unlock()
		return errors.New("stop app: stop already in progress")
	}
	a.stopping = true
	a.mu.Unlock()
	stopCtx, cancel, err := appBoundedStopContext(ctx)
	if err != nil {
		a.mu.Lock()
		a.stopping = false
		a.mu.Unlock()
		return fmt.Errorf("stop app: context: %w", err)
	}
	defer cancel()
	finish := func(err error) error {
		a.mu.Lock()
		a.stopping = false
		if err != nil {
			a.stopPending = true
		} else {
			a.stopPending = false
			a.started = false
		}
		a.mu.Unlock()
		return err
	}
	if a.cronJob == nil {
		return finish(errors.New("stop app: cronjob is not initialized"))
	}
	a.stopEmbeddedAgent()
	service.StopFleetBackupScheduler()
	service.StopPullPoller()
	service.StopLocalNodeCollector()
	if err := a.cronJob.StopAndWait(stopCtx); err != nil {
		return finish(fmt.Errorf("stop app: cron: %w", err))
	}
	if err := stopCtx.Err(); err != nil {
		return finish(fmt.Errorf("stop app: cron: wait budget exhausted: %w", err))
	}
	if a.subServer != nil {
		if err := a.subServer.StopContext(stopCtx); err != nil {
			return finish(fmt.Errorf("stop app: sub server: %w", err))
		}
	}
	if a.webServer != nil {
		if err := a.webServer.StopContext(stopCtx); err != nil {
			return finish(fmt.Errorf("stop app: web server: %w", err))
		}
	}
	if a.configService != nil {
		retryable, stopErr := a.stopCorePhaseWithTrafficCycle(stopCtx)
		if stopErr != nil {
			if retryable {
				// Core stop was confirmed but durable tail settlement failed or
				// timed out. Keep stopPending so no new generation starts, and
				// allow a later Stop/RestartApp to retry without repeating the
				// already-confirmed core stop.
				return finish(fmt.Errorf("stop app: traffic settlement: %w", stopErr))
			}
			sticky := coreStopUnconfirmedError(stopErr)
			a.mu.Lock()
			if a.coreStopErr == nil {
				a.coreStopErr = sticky
			} else {
				sticky = a.coreStopErr
			}
			a.mu.Unlock()
			return finish(sticky)
		}
	}
	return finish(nil)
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
	coreErr, err := a.start()
	if err != nil {
		return fmt.Errorf("restart app: %w", err)
	}
	if coreErr != nil {
		return fmt.Errorf("restart app: core: %w", coreErr)
	}
	return nil
}

func (a *APP) GetCore() *core.Core {
	return a.core
}

func (a *APP) startEmbeddedAgent(parent context.Context) {
	if a.webServer == nil {
		return
	}
	cfg, ok := service.LoadEmbeddedAgentConfigFromEnv(a.webServer.InternalAPIv2Handler())
	if !ok {
		return
	}
	agent, err := service.NewNodeAgent(*cfg)
	if err != nil {
		logger.Warning("embedded node agent init failed:", err)
		return
	}
	ctx, cancel := context.WithCancel(parent)
	a.mu.Lock()
	a.agentCancel = cancel
	a.mu.Unlock()
	a.agentWG.Add(1)
	go func() {
		defer a.agentWG.Done()
		logger.Infof("starting embedded node agent (nodeKey=%s, hub=%s)", cfg.NodeKey, cfg.HubURL)
		_ = agent.Run(ctx)
	}()
}

func (a *APP) stopEmbeddedAgent() {
	a.mu.Lock()
	cancel := a.agentCancel
	a.agentCancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.agentWG.Wait()
}
