package app

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/robfig/cron/v3"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func appTrafficNewTestPostgres(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL, got %q", base)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_app_cycle_" + hex.EncodeToString(b[:])
	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("connect admin PG: %v", err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatalf("create test db: %v", err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Cleanup(func() {
		admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Logf("cleanup connect: %v", err)
			return
		}
		sqlDB, err := admin.DB()
		if err == nil {
			defer sqlDB.Close()
		}
		if err := admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error; err != nil {
			t.Logf("drop test db %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

func appTrafficForEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			service.DatabaseSwitchFence.ResetForTest()
			t.Cleanup(service.DatabaseSwitchFence.ResetForTest)
			if backend == "sqlite" {
				t.Setenv("SUI_DB_TYPE", "")
				t.Setenv("SUI_DB_DSN", "")
				t.Setenv("SUI_DB_FOLDER", t.TempDir())
			} else {
				t.Setenv("SUI_DB_TYPE", config.DBPostgres)
				t.Setenv("SUI_DB_DSN", appTrafficNewTestPostgres(t))
			}
			fn(t)
		})
	}
}

func appTrafficSeedSettings(t *testing.T) (int, int) {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	if os.Getenv("SUI_DB_TYPE") != config.DBPostgres {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	settings := &service.SettingService{}
	if _, err := settings.GetAllSetting(); err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	webPort := appCronFreePort(t)
	subPort := appCronFreePort(t)
	for subPort == webPort {
		subPort = appCronFreePort(t)
	}
	for key, value := range map[string]string{
		"maintenance":  "true",
		"webListen":    "127.0.0.1",
		"webPort":      strconv.Itoa(webPort),
		"subListen":    "127.0.0.1",
		"subPort":      strconv.Itoa(subPort),
		"timeLocation": "UTC",
	} {
		appCronUpdateSetting(t, key, value)
	}
	return webPort, subPort
}

func appTrafficInit(t *testing.T) *APP {
	t.Helper()
	a := NewApp()
	if err := a.Init(); err != nil {
		t.Fatalf("APP.Init: %v", err)
	}
	return a
}

func appTrafficNewAccounting(t *testing.T) (*service.TrafficAccounting, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "spool")
	acc, err := service.NewTrafficAccounting(dir)
	if err != nil {
		t.Fatalf("NewTrafficAccounting: %v", err)
	}
	return acc, dir
}

type appTrafficReporter struct {
	mu   sync.Mutex
	list []service.TrafficCycleJobReport
	ch   chan service.TrafficCycleJobReport
}

func newAppTrafficReporter() *appTrafficReporter {
	return &appTrafficReporter{ch: make(chan service.TrafficCycleJobReport, 16)}
}

func (r *appTrafficReporter) report(rep service.TrafficCycleJobReport) {
	r.mu.Lock()
	r.list = append(r.list, rep)
	r.mu.Unlock()
	select {
	case r.ch <- rep:
	default:
	}
}

func (r *appTrafficReporter) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.list)
}

func appTrafficInject(a *APP, t *testing.T, acc *service.TrafficAccounting, reporter *appTrafficReporter) {
	t.Helper()
	if err := a.InjectTrafficCycle(acc, reporter.report); err != nil {
		t.Fatalf("InjectTrafficCycle: %v", err)
	}
}

func appTrafficEnableCore(t *testing.T, a *APP) {
	t.Helper()
	if err := a.configService.SetMaintenance(false); err != nil {
		t.Fatalf("SetMaintenance(false) to start real core: %v", err)
	}
	if !a.GetCore().IsRunning() || a.GetCore().GetInstance() == nil {
		t.Fatal("real core not running after SetMaintenance(false)")
	}
}

func appTrafficBoundedCtx(seconds int) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second)
}

type appTrafficMemConn struct {
	remaining int
	closed    bool
}

func (c *appTrafficMemConn) Read(p []byte) (int, error) {
	if c.closed {
		return 0, net.ErrClosed
	}
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > c.remaining {
		n = c.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'u'
	}
	c.remaining -= n
	return n, nil
}
func (c *appTrafficMemConn) Write(p []byte) (int, error) {
	if c.closed {
		return 0, net.ErrClosed
	}
	return len(p), nil
}
func (c *appTrafficMemConn) Close() error                     { c.closed = true; return nil }
func (c *appTrafficMemConn) LocalAddr() net.Addr              { return appTrafficAddr("local") }
func (c *appTrafficMemConn) RemoteAddr() net.Addr             { return appTrafficAddr("remote") }
func (c *appTrafficMemConn) SetDeadline(time.Time) error      { return nil }
func (c *appTrafficMemConn) SetReadDeadline(time.Time) error  { return nil }
func (c *appTrafficMemConn) SetWriteDeadline(time.Time) error { return nil }

type appTrafficAddr string

func (a appTrafficAddr) Network() string { return "mem" }
func (a appTrafficAddr) String() string  { return string(a) }

func appTrafficCreateClientAndTraffic(t *testing.T, a *APP, name string, up, down int) (model.Client, *core.SessionTracker) {
	t.Helper()
	db := database.GetDB()
	row := model.Client{Name: name, Enable: true}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
		t.Fatal(err)
	}
	tracker := a.GetCore().GetInstance().SessionTracker()
	conn := &appTrafficMemConn{remaining: up}
	metadata := adapter.InboundContext{
		Inbound:       "app-cycle-in",
		User:          name,
		RouteOutbound: "direct",
		Source:        M.ParseSocksaddr("10.0.0.1:1234"),
		Destination:   M.ParseSocksaddr("example.com:443"),
	}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(row.Id), Name: name})
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, uint64(row.Id))
	tracked := tracker.RoutedConnection(ctx, conn, metadata, nil, nil)
	readBuf := make([]byte, 64)
	remaining := up
	for remaining > 0 {
		chunk := readBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Read(chunk)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("inject read: %v", err)
		}
		if n <= 0 {
			t.Fatalf("inject read n=%d err=%v", n, err)
		}
		remaining -= n
	}
	writeBuf := make([]byte, 64)
	for i := range writeBuf {
		writeBuf[i] = 'd'
	}
	remaining = down
	for remaining > 0 {
		chunk := writeBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("inject write n=%d err=%v", n, err)
		}
		remaining -= n
	}
	if err := tracked.Close(); err != nil {
		t.Fatalf("inject close: %v", err)
	}
	return row, tracker
}

func appTrafficRequireUsage(t *testing.T, id uint, up, down int64, label string) {
	t.Helper()
	usage, err := database.LoadClientUsage(database.GetDB(), []uint{id})
	if err != nil {
		t.Fatalf("%s LoadClientUsage: %v", label, err)
	}
	row, ok := usage[id]
	if !ok || row.TotalUp != up || row.TotalDown != down {
		t.Fatalf("%s usage=%+v ok=%v want %d/%d", label, row, ok, up, down)
	}
}

func appTrafficRequireHistory(t *testing.T, id uint, name string, up, down int64, label string) {
	t.Helper()
	tag := fmt.Sprintf("%d", id)
	var rows []struct {
		Direction bool
		Traffic   int64
	}
	if err := database.GetDB().Raw(`SELECT direction, COALESCE(SUM(traffic),0) AS traffic FROM stats WHERE resource = 'client' AND tag = ? GROUP BY direction`, tag).Scan(&rows).Error; err != nil {
		t.Fatalf("%s history: %v", label, err)
	}
	var gotUp, gotDown int64
	for _, row := range rows {
		if row.Direction {
			gotUp = row.Traffic
		} else {
			gotDown = row.Traffic
		}
	}
	if gotUp != up || gotDown != down {
		t.Fatalf("%s client history=%d/%d want %d/%d", label, gotUp, gotDown, up, down)
	}
	var oldRows int64
	if err := database.GetDB().Model(&model.Stats{}).Where("resource = ? AND tag = ?", "user", name).Count(&oldRows).Error; err != nil {
		t.Fatal(err)
	}
	if oldRows != 0 {
		t.Fatalf("%s legacy user rows=%d want 0", label, oldRows)
	}
}

func TestAppTrafficCycleDefaultCompatibilityBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		webPort, subPort := appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		if a.trafficCycle != nil {
			t.Fatal("default APP unexpectedly configured traffic cycle")
		}
		if err := a.Start(); err != nil {
			t.Fatalf("default Start: %v", err)
		}
		appCronWaitHTTP(t, webPort, "/app/", "default panel")
		appCronWaitHTTP(t, subPort, "/sub/", "default sub")
		if a.trafficCycle != nil {
			t.Fatal("default Start enabled traffic cycle")
		}
		ctx, cancel := appTrafficBoundedCtx(5)
		err := a.RestartApp(ctx)
		cancel()
		if err != nil {
			t.Fatalf("default RestartApp: %v", err)
		}
		appCronWaitHTTP(t, webPort, "/app/", "default panel after restart")
		ctx, cancel = appTrafficBoundedCtx(5)
		err = a.Stop(ctx)
		cancel()
		if err != nil {
			t.Fatalf("default Stop: %v", err)
		}
		if a.coreStopErr != nil {
			t.Fatalf("default Stop set coreStopErr: %v", a.coreStopErr)
		}
		t.Logf("APP_CYCLE_DEFAULT_COMPAT start_stop_restart=true traffic_cycle=false")
	})
}

func TestAppTrafficCycleSingleConsumerStopAndRestartBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		webPort, subPort := appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, _ := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.InjectTrafficCycle(acc, reporter.report); err == nil {
			t.Fatal("second traffic cycle injection unexpectedly succeeded")
		}
		if err := a.Start(); err != nil {
			t.Fatalf("injected APP.Start: %v", err)
		}
		appCronWaitHTTP(t, webPort, "/app/", "injected panel")
		appCronWaitHTTP(t, subPort, "/sub/", "injected sub")
		appTrafficEnableCore(t, a)

		// Real CronJob.Start invoked the injected factory exactly once with the
		// real history switch/bucket width. Run that registered StatsJob object
		// so only the persistent single consumer can produce a report.
		a.mu.Lock()
		factoryCalls := a.trafficCycle.factoryCalls
		statsJob := a.trafficCycle.statsJob
		enableTraffic := a.trafficCycle.enableTraffic
		bucketSeconds := a.trafficCycle.bucketSeconds
		a.mu.Unlock()
		if factoryCalls != 1 || statsJob == nil || !enableTraffic || bucketSeconds != 60 {
			t.Fatalf("cron stats factory calls=%d job=%T history=%v bucket=%d, want one persistent job with true/60", factoryCalls, statsJob, enableTraffic, bucketSeconds)
		}
		if _, ok := statsJob.(*cronjob.StatsJob); !ok {
			t.Fatalf("injected cron stats job type=%T", statsJob)
		}
		statsJob.Run()
		if reporter.count() != 1 {
			t.Fatalf("single consumer reports=%d want 1", reporter.count())
		}
		rep := reporter.list[0]
		if rep.Err != nil || !rep.Result.Succeeded {
			t.Fatalf("single consumer report=%+v", rep)
		}
		if tracker := a.GetCore().GetInstance().SessionTracker(); tracker == nil || !tracker.TrafficBatchMode() {
			t.Fatal("single persistent consumer did not switch tracker into batch accounting mode")
		}

		ctx, cancel := appTrafficBoundedCtx(10)
		err := a.Stop(ctx)
		cancel()
		if err != nil {
			t.Fatalf("injected Stop after single consumer: %v", err)
		}
		if a.GetCore().IsRunning() || a.GetCore().GetInstance() != nil {
			t.Fatal("injected Stop left core running")
		}
		if a.coreStopErr != nil || a.stopPending {
			t.Fatalf("injected Stop left sticky/pending state: coreStopErr=%v stopPending=%v", a.coreStopErr, a.stopPending)
		}

		// Fresh Start then RestartApp create new generations; Stop inside
		// RestartApp must settle the old core before starting the new one.
		if err := a.Start(); err != nil {
			t.Fatalf("injected second Start: %v", err)
		}
		oldInstance := a.GetCore().GetInstance().SessionTracker().UserRuntimeSnapshot(nil).Instance
		ctx, cancel = appTrafficBoundedCtx(10)
		err = a.RestartApp(ctx)
		cancel()
		if err != nil {
			t.Fatalf("injected RestartApp: %v", err)
		}
		if !a.GetCore().IsRunning() || a.GetCore().GetInstance() == nil {
			t.Fatal("injected RestartApp did not run fresh core")
		}
		newInstance := a.GetCore().GetInstance().SessionTracker().UserRuntimeSnapshot(nil).Instance
		if newInstance == "" || newInstance == oldInstance {
			t.Fatalf("injected RestartApp did not replace tracker generation: old=%s new=%s", oldInstance, newInstance)
		}
		appCronWaitHTTP(t, webPort, "/app/", "injected panel after restart")
		ctx, cancel = appTrafficBoundedCtx(10)
		err = a.Stop(ctx)
		cancel()
		if err != nil {
			t.Fatalf("injected final Stop: %v", err)
		}
		t.Logf("APP_CYCLE_REAL_CRON factory_calls=%d single_consumer_reported=true old_instance=%s new_instance=%s stop_restart_clean=true", factoryCalls, oldInstance, newInstance)
	})
}

func TestAppTrafficCycleTimeoutRetryAndErrorRestartBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		webPort, _ := appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, _ := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.Start(); err != nil {
			t.Fatalf("injected Start: %v", err)
		}
		appCronWaitHTTP(t, webPort, "/app/", "timeout panel")
		appTrafficEnableCore(t, a)
		blocked := appCronBlockLogin(t, webPort)

		shortCtx, shortCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		err := a.Stop(shortCtx)
		shortCancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("injected short Stop err=%v want DeadlineExceeded", err)
		}
		if a.coreStopErr != nil {
			t.Fatalf("retryable HTTP timeout marked sticky coreStopErr: %v", a.coreStopErr)
		}
		if !a.stopPending {
			t.Fatal("injected short Stop did not mark stopPending")
		}
		if !a.GetCore().IsRunning() {
			t.Fatal("injected short Stop stopped core before web timeout completed")
		}
		if err := a.Start(); err == nil {
			t.Fatal("Start succeeded while injected stop incomplete")
		}
		response := blocked.release(t)
		if len(response) == 0 {
			t.Fatal("blocked login produced no response")
		}

		retryCtx, retryCancel := appTrafficBoundedCtx(10)
		err = a.Stop(retryCtx)
		retryCancel()
		if err != nil {
			t.Fatalf("injected Stop retry: %v", err)
		}
		if a.GetCore().IsRunning() || a.GetCore().GetInstance() != nil {
			t.Fatal("core still running after injected Stop retry")
		}
		if a.coreStopErr != nil || a.stopPending {
			t.Fatalf("after injected retry coreStopErr=%v stopPending=%v", a.coreStopErr, a.stopPending)
		}

		// Error restart: Stop succeeds, then fresh Start fails on occupied port;
		// no core/new generation is left running and a later Start can recover.
		if err := a.Start(); err != nil {
			t.Fatalf("injected Start before error restart: %v", err)
		}
		appCronWaitHTTP(t, webPort, "/app/", "before error restart")
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		occupiedPort := occupied.Addr().(*net.TCPAddr).Port
		appCronUpdateSetting(t, "webPort", strconv.Itoa(occupiedPort))
		failCtx, failCancel := appTrafficBoundedCtx(10)
		restartErr := a.RestartApp(failCtx)
		failCancel()
		if restartErr == nil || !strings.Contains(restartErr.Error(), "start app: web server") {
			_ = occupied.Close()
			t.Fatalf("injected error restart err=%v want web server start failure", restartErr)
		}
		if a.coreStopErr != nil {
			_ = occupied.Close()
			t.Fatalf("successful stop during error restart set sticky coreStopErr: %v", a.coreStopErr)
		}
		if a.GetCore().IsRunning() || a.GetCore().GetInstance() != nil {
			_ = occupied.Close()
			t.Fatal("error restart left core running")
		}
		_ = occupied.Close()
		if err := a.Start(); err != nil {
			t.Fatalf("injected Start recovery after failed restart: %v", err)
		}
		appCronWaitHTTP(t, occupiedPort, "/app/", "recovered panel after error restart")
		ctx, cancel := appTrafficBoundedCtx(10)
		err = a.Stop(ctx)
		cancel()
		if err != nil {
			t.Fatalf("injected final Stop after recovery: %v", err)
		}
		t.Logf("APP_CYCLE_TIMEOUT_RETRY coreStopErr=nil retry_stopped=true error_restart_reported=true recovery_started=true")
	})
}

func TestAppTrafficCycleSettlementFailureRetryBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		webPort, _ := appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, spoolDir := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.Start(); err != nil {
			t.Fatalf("injected Start: %v", err)
		}
		appTrafficEnableCore(t, a)
		t.Cleanup(func() { _ = os.Chmod(spoolDir, 0o700) })
		if err := os.Chmod(spoolDir, 0o500); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := appTrafficBoundedCtx(10)
		err := a.Stop(ctx)
		cancel()
		if !errors.Is(err, service.ErrTrafficSpoolUnsafe) {
			t.Fatalf("settlement failure Stop err=%v want ErrTrafficSpoolUnsafe", err)
		}
		if a.coreStopErr != nil {
			t.Fatalf("confirmed-stop settlement failure set sticky coreStopErr: %v", a.coreStopErr)
		}
		if !a.stopPending {
			t.Fatal("settlement failure did not keep stopPending")
		}
		if a.GetCore().IsRunning() || a.GetCore().GetInstance() != nil {
			t.Fatal("settlement failure expected confirmed core stop")
		}
		if err := a.Start(); err == nil {
			t.Fatal("Start succeeded while tail settlement pending")
		}
		if err := os.Chmod(spoolDir, 0o700); err != nil {
			t.Fatal(err)
		}
		restartCtx, restartCancel := appTrafficBoundedCtx(10)
		err = a.RestartApp(restartCtx)
		restartCancel()
		if err != nil {
			t.Fatalf("RestartApp retry after settlement failure: %v", err)
		}
		if !a.GetCore().IsRunning() || a.GetCore().GetInstance() == nil {
			t.Fatal("RestartApp after settlement retry did not start fresh core")
		}
		appCronWaitHTTP(t, webPort, "/app/", "after settlement retry restart")
		ctx, cancel = appTrafficBoundedCtx(10)
		err = a.Stop(ctx)
		cancel()
		if err != nil {
			t.Fatalf("final Stop after settlement retry: %v", err)
		}
		t.Logf("APP_CYCLE_SETTLEMENT_RETRY retryable=true coreStopErr=nil restart_started=true")
	})
}

func TestAppTrafficCycleNoTrackerNotSettledStickyBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		_, _ = appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, _ := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.Start(); err != nil {
			t.Fatalf("injected maintenance Start: %v", err)
		}
		if a.GetCore().IsRunning() {
			t.Fatal("maintenance=true fixture unexpectedly running core")
		}
		ctx, cancel := appTrafficBoundedCtx(5)
		err := a.Stop(ctx)
		cancel()
		if err == nil || !errors.Is(err, service.ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("no-tracker Stop err=%v want ErrTrafficCycleLifecycleUnproven", err)
		}
		if a.coreStopErr == nil || !a.stopPending {
			t.Fatalf("no-tracker stop coreStopErr=%v stopPending=%v", a.coreStopErr, a.stopPending)
		}
		secondCtx, secondCancel := appTrafficBoundedCtx(5)
		secondErr := a.Stop(secondCtx)
		secondCancel()
		if secondErr == nil || secondErr.Error() != err.Error() {
			t.Fatalf("second Stop self-healed/changed sticky error: first=%v second=%v", err, secondErr)
		}
		restartCtx, restartCancel := appTrafficBoundedCtx(5)
		restartErr := a.RestartApp(restartCtx)
		restartCancel()
		if restartErr == nil || !errors.Is(restartErr, service.ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("RestartApp after no-tracker stop err=%v", restartErr)
		}
		if a.GetCore().IsRunning() {
			t.Fatal("no-tracker sticky restart started core")
		}
		t.Logf("APP_CYCLE_NO_TRACKER sticky=true second_stop_no_duplicate=true restart_blocked=true")
	})
}

func TestAppTrafficCycleRejectsStaleGenerationBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		_, _ = appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, _ := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.Start(); err != nil {
			t.Fatalf("injected Start: %v", err)
		}
		appTrafficEnableCore(t, a)
		service.DatabaseSwitchFence.InvalidateGeneration()
		ctx, cancel := appTrafficBoundedCtx(5)
		err := a.Stop(ctx)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("stale generation Stop err=%v want stale rejection", err)
		}
		if a.coreStopErr == nil {
			t.Fatal("stale generation stop did not set sticky coreStopErr")
		}
		if !a.GetCore().IsRunning() {
			t.Fatal("stale generation stop stopped old core without proof")
		}
		if err := a.Start(); err == nil {
			t.Fatal("Start succeeded after stale stop rejection")
		}
		if err := a.GetCore().Stop(); err != nil {
			t.Fatalf("cleanup direct stop old core: %v", err)
		}
		t.Logf("APP_CYCLE_STALE_GENERATION rejected=true old_core_untouched_for_cleanup=true start_blocked=true")
	})
}

func TestAppTrafficCycleRejectsWrongDatabaseBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		_, _ = appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, _ := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.Start(); err != nil {
			t.Fatalf("injected Start: %v", err)
		}
		appTrafficEnableCore(t, a)
		oldDB := database.GetDB()
		if oldDB.Dialector.Name() == "postgres" {
			t.Setenv("SUI_DB_TYPE", config.DBPostgres)
			t.Setenv("SUI_DB_DSN", appTrafficNewTestPostgres(t))
		} else {
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("open wrong target database: %v", err)
		}
		newDB := database.GetDB()
		if newDB == nil || newDB == oldDB {
			t.Fatal("wrong target DB did not replace process handle")
		}
		t.Cleanup(func() {
			if sqlDB, err := newDB.DB(); err == nil {
				_ = sqlDB.Close()
			}
		})
		ctx, cancel := appTrafficBoundedCtx(5)
		err := a.Stop(ctx)
		cancel()
		if err == nil || !errors.Is(err, service.ErrTrafficTargetMismatch) {
			t.Fatalf("wrong database Stop err=%v want ErrTrafficTargetMismatch", err)
		}
		if a.coreStopErr == nil {
			t.Fatal("wrong database stop did not set sticky coreStopErr")
		}
		if !a.GetCore().IsRunning() {
			t.Fatal("wrong database refusal stopped old core without target proof")
		}
		if err := a.GetCore().Stop(); err != nil {
			t.Fatalf("cleanup stop old core after wrong DB: %v", err)
		}
		t.Logf("APP_CYCLE_WRONG_DB rejected=true old_core_untouched_for_cleanup=true")
	})
}

func appTrafficOpenClient(t *testing.T, a *APP, name string) (model.Client, net.Conn) {
	t.Helper()
	db := database.GetDB()
	row := model.Client{Name: name, Enable: true}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
		t.Fatal(err)
	}
	tracker := a.GetCore().GetInstance().SessionTracker()
	conn := &appTrafficMemConn{remaining: 1 << 20}
	metadata := adapter.InboundContext{
		Inbound:       "app-tick-in",
		User:          name,
		RouteOutbound: "direct",
		Source:        M.ParseSocksaddr("10.0.0.1:1234"),
		Destination:   M.ParseSocksaddr("example.com:443"),
	}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(row.Id), Name: name})
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, uint64(row.Id))
	return row, tracker.RoutedConnection(ctx, conn, metadata, nil, nil)
}

func appTrafficPump(t *testing.T, tracked net.Conn, up, down int) {
	t.Helper()
	readBuf := make([]byte, 64)
	remaining := up
	for remaining > 0 {
		chunk := readBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Read(chunk)
		if err != nil || n <= 0 {
			t.Fatalf("pump read n=%d err=%v", n, err)
		}
		remaining -= n
	}
	writeBuf := make([]byte, 64)
	for i := range writeBuf {
		writeBuf[i] = 'd'
	}
	remaining = down
	for remaining > 0 {
		chunk := writeBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("pump write n=%d err=%v", n, err)
		}
		remaining -= n
	}
}

func TestAppTrafficCycleRealSchedulerTwoTicksBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		webPort, subPort := appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, _ := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.Start(); err != nil {
			t.Fatalf("injected APP.Start: %v", err)
		}
		appCronWaitHTTP(t, webPort, "/app/", "tick panel")
		appCronWaitHTTP(t, subPort, "/sub/", "tick sub")
		appTrafficEnableCore(t, a)
		row, tracked := appTrafficOpenClient(t, a, "app-real-tick")
		t.Cleanup(func() { _ = tracked.Close() })
		cleanupDone := false
		t.Cleanup(func() {
			if cleanupDone {
				return
			}
			ctx, cancel := appTrafficBoundedCtx(5)
			_ = a.cronJob.StopAndWait(ctx)
			_ = a.GetCore().Stop()
			if a.subServer != nil {
				_ = a.subServer.StopContext(ctx)
			}
			if a.webServer != nil {
				_ = a.webServer.StopContext(ctx)
			}
			cancel()
		})

		// Real scheduler tick #1 (>=10s): initial traffic 3/4 settles once.
		appTrafficPump(t, tracked, 3, 4)
		first := appTrafficWaitSuccessReport(t, reporter, 16*time.Second)
		if first.Err != nil || !first.Result.Succeeded {
			t.Fatalf("real tick #1 report=%+v", first)
		}
		appTrafficRequireUsage(t, row.Id, 3, 4, "real tick #1")
		appTrafficRequireHistory(t, row.Id, row.Name, 3, 4, "real tick #1")
		if reporter.count() != 1 {
			t.Fatalf("unexpected report count after tick #1 = %d", reporter.count())
		}

		// New traffic arrives after tick #1; real tick #2 must settle only once.
		appTrafficPump(t, tracked, 2, 4)
		second := appTrafficWaitSuccessReport(t, reporter, 16*time.Second)
		if second.Err != nil || !second.Result.Succeeded {
			t.Fatalf("real tick #2 report=%+v", second)
		}
		if second.Result.Sample.BatchID <= first.Result.Sample.BatchID {
			t.Fatalf("real tick #2 batch did not advance: first=%+v second=%+v", first.Result.Sample, second.Result.Sample)
		}
		appTrafficRequireUsage(t, row.Id, 5, 8, "real tick #2")
		appTrafficRequireHistory(t, row.Id, row.Name, 5, 8, "real tick #2")
		if reporter.count() != 2 {
			t.Fatalf("unexpected report count after tick #2 = %d", reporter.count())
		}
		if tracker := a.GetCore().GetInstance().SessionTracker(); tracker == nil || !tracker.TrafficBatchMode() {
			t.Fatal("real ticks did not use persistent batch consumer")
		}

		// Stop scheduling converges; no further cycle report arrives.
		stopCtx, stopCancel := appTrafficBoundedCtx(5)
		if err := a.cronJob.StopAndWait(stopCtx); err != nil {
			stopCancel()
			t.Fatalf("real scheduler StopAndWait: %v", err)
		}
		stopCancel()
		if reporter.count() != 2 {
			t.Fatalf("stop scheduling report count=%d want 2", reporter.count())
		}

		// Old database generation is rejected before any seal/stop changes.
		service.DatabaseSwitchFence.InvalidateGeneration()
		oldCtx, oldCancel := appTrafficBoundedCtx(5)
		oldErr := a.Stop(oldCtx)
		oldCancel()
		if oldErr == nil || !strings.Contains(oldErr.Error(), "stale") {
			t.Fatalf("real tick old generation Stop err=%v want stale rejection", oldErr)
		}
		if !a.GetCore().IsRunning() {
			t.Fatal("stale generation rejection stopped old core")
		}

		cleanupCtx, cleanupCancel := appTrafficBoundedCtx(5)
		if err := a.GetCore().Stop(); err != nil {
			t.Fatalf("cleanup direct Stop core: %v", err)
		}
		if a.subServer != nil {
			_ = a.subServer.StopContext(cleanupCtx)
		}
		if a.webServer != nil {
			_ = a.webServer.StopContext(cleanupCtx)
		}
		cleanupCancel()
		_ = tracked.Close()
		cleanupDone = true
		t.Logf("APP_CYCLE_REAL_TIMER_TWO_TICKS tick1_batch=%d tick2_batch=%d usage=5/8 history=5/8 reports=2 stop_converged=true stale_gen_rejected=true",
			first.Result.Sample.BatchID, second.Result.Sample.BatchID)
	})
}

func appTrafficWaitSuccessReport(t *testing.T, reporter *appTrafficReporter, timeout time.Duration) service.TrafficCycleJobReport {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case rep := <-reporter.ch:
			if rep.Err != nil || !rep.Result.Succeeded {
				t.Fatalf("real scheduler tick failure visible: %+v", rep)
			}
			return rep
		case <-deadline:
			t.Fatalf("real scheduler timed out waiting for successful tick (reports=%d)", reporter.count())
			return service.TrafficCycleJobReport{}
		}
	}
}

func appTrafficWriteBackup(t *testing.T, dir, name string) (string, *database.BackupManifest) {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.BuildBackup(f, ""); err != nil {
		_ = f.Close()
		t.Fatalf("BuildBackup: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	manifest, err := database.InspectBackup(path)
	if err != nil {
		t.Fatalf("InspectBackup: %v", err)
	}
	return path, manifest
}

func TestAppTrafficCycleInjectedRestoreGuardBothBackends(t *testing.T) {
	appTrafficForEachBackend(t, func(t *testing.T) {
		webPort, subPort := appTrafficSeedSettings(t)
		a := appTrafficInit(t)
		acc, _ := appTrafficNewAccounting(t)
		reporter := newAppTrafficReporter()
		appTrafficInject(a, t, acc, reporter)
		if err := a.Start(); err != nil {
			t.Fatalf("injected Start: %v", err)
		}
		appCronWaitHTTP(t, webPort, "/app/", "guard panel")
		appCronWaitHTTP(t, subPort, "/sub/", "guard sub")
		appTrafficEnableCore(t, a)
		a.mu.Lock()
		guard := a.trafficCycle.restoreGuard
		a.mu.Unlock()
		if guard == nil {
			t.Fatal("injected APP did not install restore guard before web start")
		}

		oldInstance := a.GetCore().GetInstance().SessionTracker().UserRuntimeSnapshot(nil).Instance
		a.mu.Lock()
		oldGeneration := a.trafficCycle.generation
		a.mu.Unlock()
		backupDir := t.TempDir()
		oldPath, oldManifest := appTrafficWriteBackup(t, backupDir, "old.suibak")
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatalf("enter exclusive for old backup: %s", reason)
		}
		oldResult, oldErr := guard(context.Background(), oldPath, oldManifest)
		service.DatabaseSwitchFence.EndSwitch()
		if oldErr == nil || !errors.Is(oldErr, service.ErrTrafficRestoredSnapshot) {
			t.Fatalf("old backup guard result=%+v err=%v want ErrTrafficRestoredSnapshot", oldResult, oldErr)
		}
		if a.GetCore().IsRunning() || a.GetCore().GetInstance() != nil {
			t.Fatal("guard old-backup failure expected confirmed old core stop")
		}

		stopCtx, stopCancel := appTrafficBoundedCtx(5)
		if err := a.cronJob.StopAndWait(stopCtx); err != nil {
			stopCancel()
			t.Fatalf("guard did not stop real cron scheduler: %v", err)
		}
		stopCancel()

		freshPath, freshManifest := appTrafficWriteBackup(t, backupDir, "fresh.suibak")
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatalf("enter exclusive for fresh backup: %s", reason)
		}
		freshResult, freshErr := guard(context.Background(), freshPath, freshManifest)
		if freshErr != nil || freshResult.SafetyBackup == "" {
			service.DatabaseSwitchFence.EndSwitch()
			t.Fatalf("fresh backup guard result=%+v err=%v", freshResult, freshErr)
		}
		service.DatabaseSwitchFence.InvalidateGeneration()
		service.DatabaseSwitchFence.EndSwitch()

		// Restore success invalidated the old scheduler generation. RestartApp
		// must rebuild a fresh state only for the observed protected restore +
		// exact next unblocked generation, detach old listener/tracker and start
		// a new generation whose single consumer bills new traffic exactly once.
		var newTracked net.Conn
		t.Cleanup(func() {
			if newTracked != nil {
				_ = newTracked.Close()
			}
			cleanupCtx, cleanupCancel := appTrafficBoundedCtx(5)
			_ = a.cronJob.StopAndWait(cleanupCtx)
			if a.GetCore() != nil {
				_ = a.GetCore().Stop()
			}
			if a.subServer != nil {
				_ = a.subServer.StopContext(cleanupCtx)
			}
			if a.webServer != nil {
				_ = a.webServer.StopContext(cleanupCtx)
			}
			cleanupCancel()
		})
		restartCtx, restartCancel := appTrafficBoundedCtx(10)
		restartErr := a.RestartApp(restartCtx)
		restartCancel()
		if restartErr != nil {
			t.Fatalf("RestartApp after protected restore err=%v", restartErr)
		}
		if !a.GetCore().IsRunning() || a.GetCore().GetInstance() == nil {
			t.Fatal("RestartApp after protected restore did not start new core")
		}
		if a.coreStopErr != nil {
			t.Fatalf("protected restore restart leaked sticky error: %v", a.coreStopErr)
		}
		a.mu.Lock()
		newState := a.trafficCycle
		var newStatsJob cron.Job
		factoryCalls := 0
		if newState != nil {
			newStatsJob = newState.statsJob
			factoryCalls = newState.factoryCalls
		}
		a.mu.Unlock()
		if newState == nil || newState.generation != oldGeneration+1 || factoryCalls != 1 || newStatsJob == nil {
			t.Fatalf("new restored state generation/factory invalid: state=%+v calls=%d job=%T", newState, factoryCalls, newStatsJob)
		}
		newInstance := a.GetCore().GetInstance().SessionTracker().UserRuntimeSnapshot(nil).Instance
		if newInstance == "" || newInstance == oldInstance {
			t.Fatalf("new restored core reused old tracker: old=%s new=%s", oldInstance, newInstance)
		}
		appCronWaitHTTP(t, webPort, "/app/", "restored panel")
		appCronWaitHTTP(t, subPort, "/sub/", "restored sub")
		row, tracked := appTrafficOpenClient(t, a, "restored-new-client")
		newTracked = tracked
		appTrafficPump(t, tracked, 3, 4)
		// Use the real factory-created StatsJob registered by new CronJob.Start.
		runJob := newStatsJob.(interface{ Run() })
		runJob.Run()
		if reporter.count() != 1 || reporter.list[0].Err != nil || !reporter.list[0].Result.Succeeded ||
			reporter.list[0].Result.Sample.Instance != newInstance {
			t.Fatalf("new generation first cycle report=%+v count=%d", reporter.list, reporter.count())
		}
		firstBatch := reporter.list[0].Result.Sample.BatchID
		appTrafficRequireUsage(t, row.Id, 3, 4, "new generation first cycle")
		appTrafficRequireHistory(t, row.Id, row.Name, 3, 4, "new generation first cycle")
		runJob.Run()
		if reporter.count() != 2 || reporter.list[1].Err != nil || !reporter.list[1].Result.Succeeded ||
			reporter.list[1].Result.Sample.Instance != newInstance || reporter.list[1].Result.Sample.BatchID <= firstBatch {
			t.Fatalf("new generation second cycle report=%+v count=%d", reporter.list, reporter.count())
		}
		appTrafficRequireUsage(t, row.Id, 3, 4, "new generation no double count")
		appTrafficRequireHistory(t, row.Id, row.Name, 3, 4, "new generation no double count")
		t.Logf("APP_CYCLE_RESTORE_GUARD old_backup_rejected=true core_stopped=true cron_stopped=true fresh_backup_ok=true new_gen=%d new_instance=%s old_instance=%s usage=3/4 history=3/4 copies=1", newState.generation, newInstance, oldInstance)
	})
}
