package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
)

func appCronFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func appCronUpdateSetting(t *testing.T, key, value string) {
	t.Helper()
	result := database.GetDB().Model(&model.Setting{}).Where("key = ?", key).Update("value", value)
	if result.Error != nil {
		t.Fatalf("update setting %s: %v", key, result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("update setting %s rows=%d, want 1", key, result.RowsAffected)
	}
}

func appCronSeedSettings(t *testing.T, maintenanceWanted bool, mutate func()) (int, int) {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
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
		"maintenance":  strconv.FormatBool(maintenanceWanted),
		"webListen":    "127.0.0.1",
		"webPort":      strconv.Itoa(webPort),
		"subListen":    "127.0.0.1",
		"subPort":      strconv.Itoa(subPort),
		"timeLocation": "UTC",
	} {
		appCronUpdateSetting(t, key, value)
	}
	if mutate != nil {
		mutate()
	}
	maintenance, err := settings.GetMaintenance()
	if err != nil || maintenance != maintenanceWanted {
		t.Fatalf("maintenance = %v err=%v, want %v", maintenance, err, maintenanceWanted)
	}
	if listen, err := settings.GetListen(); err != nil || listen != "127.0.0.1" {
		t.Fatalf("webListen = %q err=%v, want 127.0.0.1", listen, err)
	}
	if got, err := settings.GetPort(); err != nil || got != webPort {
		t.Fatalf("webPort = %d err=%v, want %d", got, err, webPort)
	}
	if listen, err := settings.GetSubListen(); err != nil || listen != "127.0.0.1" {
		t.Fatalf("subListen = %q err=%v, want 127.0.0.1", listen, err)
	}
	if got, err := settings.GetSubPort(); err != nil || got != subPort {
		t.Fatalf("subPort = %d err=%v, want %d", got, err, subPort)
	}
	if webPort == subPort {
		t.Fatalf("web/sub ports equal %d", webPort)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	return webPort, subPort
}

func appCronInitSeeded(t *testing.T) *APP {
	t.Helper()
	a := NewApp()
	if err := a.Init(); err != nil {
		t.Fatalf("APP.Init: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if a.cronJob != nil {
			if err := a.Stop(ctx); err != nil {
				t.Logf("cleanup APP.Stop: %v", err)
			}
		}
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	return a
}

func appCronSeedAndStart(t *testing.T) (*APP, int, int) {
	t.Helper()
	webPort, subPort := appCronSeedSettings(t, true, nil)
	a := appCronInitSeeded(t)
	if err := a.Start(); err != nil {
		t.Fatalf("APP.Start: %v", err)
	}
	return a, webPort, subPort
}

func appCronHTTPStatus(port int, path string) (int, error) {
	client := &http.Client{
		Timeout: 800 * time.Millisecond,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func appCronWaitHTTP(t *testing.T, port int, path, label string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if status, err := appCronHTTPStatus(port, path); err == nil && status > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s HTTP 127.0.0.1:%d%s did not become ready", label, port, path)
		}
		timer := time.NewTimer(10 * time.Millisecond)
		<-timer.C
	}
}

func appCronRequireHTTP(t *testing.T, webPort, subPort int, label string) {
	t.Helper()
	if status, err := appCronHTTPStatus(webPort, "/app/"); err != nil || status <= 0 {
		t.Fatalf("%s panel HTTP status=%d err=%v, want reachable", label, status, err)
	}
	if status, err := appCronHTTPStatus(subPort, "/sub/"); err != nil || status <= 0 {
		t.Fatalf("%s sub HTTP status=%d err=%v, want reachable", label, status, err)
	}
}

func TestAppCronStopAndRestartErrorPaths(t *testing.T) {
	a, webPort, subPort := appCronSeedAndStart(t)
	appCronWaitHTTP(t, webPort, "/app/", "initial panel")
	appCronWaitHTTP(t, subPort, "/sub/", "initial sub")
	t.Logf("APP_CRON_START maintenance=true panel=%d sub=%d", webPort, subPort)

	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expiredCancel()
	if err := a.Stop(expiredCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop with expired deadline err=%v, want DeadlineExceeded", err)
	}
	appCronRequireHTTP(t, webPort, subPort, "after expired Stop")

	canceledCtx, canceled := context.WithCancel(context.Background())
	canceled()
	if err := a.Stop(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop with canceled ctx err=%v, want Canceled", err)
	}
	appCronRequireHTTP(t, webPort, subPort, "after canceled Stop")

	if err := a.RestartApp(expiredCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RestartApp with expired deadline err=%v, want DeadlineExceeded", err)
	}
	appCronRequireHTTP(t, webPort, subPort, "after expired RestartApp")

	restartCtx, restartCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := a.RestartApp(restartCtx)
	restartCancel()
	if err != nil {
		t.Fatalf("valid RestartApp: %v", err)
	}
	appCronRequireHTTP(t, webPort, subPort, "after valid RestartApp")

	// Force the start phase of RestartApp to fail by occupying a different
	// configured web port; APP.RestartApp must report the Start error.
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	newWebPort := occupied.Addr().(*net.TCPAddr).Port
	appCronUpdateSetting(t, "webPort", strconv.Itoa(newWebPort))
	failCtx, failCancel := context.WithTimeout(context.Background(), 5*time.Second)
	failErr := a.RestartApp(failCtx)
	failCancel()
	if failErr == nil || !strings.Contains(failErr.Error(), "start") {
		t.Fatalf("RestartApp with occupied start port err=%v, want reported Start error", failErr)
	}
	t.Logf("APP_CRON_ERROR_PATHS expired_stop_no_service_stop=true canceled_stop_no_service_stop=true expired_restart_no_service_stop=true start_failure_reported=%v", failErr)

	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := a.Stop(cleanupCtx); err != nil {
		t.Fatalf("Stop after failed Start: %v", err)
	}
	cleanupCancel()
	for _, port := range []int{webPort, subPort} {
		if conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			t.Fatalf("port %d still open after final Stop", port)
		}
	}
}

func appCronBlockLogin(t *testing.T, webPort int) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", webPort), 2*time.Second)
	if err != nil {
		t.Fatalf("dial panel for blocking login: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	body := "user=admin&pass=wrong"
	headers := fmt.Sprintf("POST /app/api/login HTTP/1.1\r\nHost: 127.0.0.1\r\nX-Requested-With: XMLHttpRequest\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\nExpect: 100-continue\r\nConnection: close\r\n\r\n", len(body))
	if _, err := io.WriteString(conn, headers); err != nil {
		t.Fatalf("write login headers: %v", err)
	}
	reader := bufio.NewReader(conn)
	statusLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "100 Continue") {
		t.Fatalf("login handler did not enter/expect continue: line=%q err=%v", statusLine, err)
	}
	blank, err := reader.ReadString('\n')
	if err != nil || (blank != "\r\n" && blank != "\n") {
		t.Fatalf("100 Continue terminator = %q err=%v", blank, err)
	}
	return conn, reader, body
}

func appCronReleaseLogin(t *testing.T, conn net.Conn, reader *bufio.Reader, body string) string {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, body); err != nil {
		t.Fatalf("release blocked login body: %v", err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read login response after release: %v", err)
	}
	if len(rest) == 0 {
		t.Fatal("blocked login produced no HTTP response after release")
	}
	return string(rest)
}

func TestAppCoreStartFailureKeepsPanelAndRestartReportsError(t *testing.T) {
	webPort, subPort := appCronSeedSettings(t, false, func() {
		appCronUpdateSetting(t, "config", `{"log":`)
	})
	a := appCronInitSeeded(t)
	if err := a.Start(); err != nil {
		t.Fatalf("initial Start with core failure err=%v, want nil panel-up semantics", err)
	}
	appCronWaitHTTP(t, webPort, "/app/", "initial panel with core error")
	appCronWaitHTTP(t, subPort, "/sub/", "initial sub with core error")
	foundCoreLog := false
	for _, line := range logger.GetLogs(200, "ERROR") {
		if strings.Contains(line, "unexpected end of JSON input") {
			foundCoreLog = true
			break
		}
	}
	if !foundCoreLog {
		t.Fatal("initial core start error was not visible in application logger")
	}
	t.Logf("APP_CORE_FAILURE_INITIAL panel_up=true sub_up=true err_suppressed_for_login=true error_visible_in_logs=true")

	restartCtx, restartCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := a.RestartApp(restartCtx)
	restartCancel()
	if err == nil {
		t.Fatal("RestartApp with core start failure did not report error")
	}
	if !strings.Contains(err.Error(), "core") && !strings.Contains(err.Error(), "sing-box") && !strings.Contains(err.Error(), "start") {
		t.Fatalf("RestartApp core failure error lacks start/core context: %v", err)
	}
	appCronRequireHTTP(t, webPort, subPort, "after SIGHUP core failure restart")
	t.Logf("APP_CORE_FAILURE_RESTART panel_retained=true error_reported=%v", err)
}

func TestAppStopHTTPTimeoutBlocksStartAndRetriesThenNewPort(t *testing.T) {
	a, webPort, subPort := appCronSeedAndStart(t)
	conn, reader, body := appCronBlockLogin(t, webPort)
	t.Cleanup(func() { _ = conn.Close() })

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer shortCancel()
	stopDone := make(chan error, 1)
	go func() { stopDone <- a.Stop(shortCtx) }()
	select {
	case err := <-stopDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stop with blocked HTTP handler err=%v, want DeadlineExceeded", err)
		}
	case <-time.After(400 * time.Millisecond):
		response := appCronReleaseLogin(t, conn, reader, body)
		err := <-stopDone
		t.Fatalf("Stop did not honor shared HTTP timeout while handler blocked (err=%v response_len=%d)", err, len(response))
	}

	if err := a.Start(); err == nil {
		t.Fatal("Start succeeded while stop was incomplete")
	}
	target := fmt.Sprintf("127.0.0.1:%d", webPort)
	if c, err := net.DialTimeout("tcp", target, 150*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("old web listener unexpectedly accepting during incomplete stop")
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", subPort), 150*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("sub port still open after Stop progressed past sub stop before web timeout")
	}
	response := appCronReleaseLogin(t, conn, reader, body)
	if len(response) == 0 {
		t.Fatal("old blocked connection closed without response")
	}

	retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := a.Stop(retryCtx); err != nil {
		retryCancel()
		t.Fatalf("retry Stop after releasing blocked handler: %v", err)
	}
	retryCancel()
	oldPort := webPort
	newWebPort := appCronFreePort(t)
	for newWebPort == oldPort || newWebPort == subPort {
		newWebPort = appCronFreePort(t)
	}
	appCronUpdateSetting(t, "webPort", strconv.Itoa(newWebPort))
	if err := a.Start(); err != nil {
		t.Fatalf("Start after successful Stop retry: %v", err)
	}
	appCronWaitHTTP(t, newWebPort, "/app/", "restarted panel on new port")
	appCronWaitHTTP(t, subPort, "/sub/", "restarted sub")
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", oldPort), 150*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("old web port still open after restart on new port")
	}
	t.Logf("APP_STOP_HTTP_TIMEOUT error_reported=true start_blocked=true old_conn_closed=true old_port=%d new_port=%d retry_after_release=true", oldPort, newWebPort)
}

func TestAppStartListenFailureRollsBackAndRetries(t *testing.T) {
	a, webPort, subPort := appCronSeedAndStart(t)
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := a.Stop(stopCtx); err != nil {
		stopCancel()
		t.Fatalf("initial Stop: %v", err)
	}
	stopCancel()

	// Direct web listener failure: no cron/watchdog may start, and sub/web
	// are not left half-started; retry after freeing listener must work.
	occupiedWeb, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", webPort))
	if err != nil {
		t.Fatalf("occupy web port: %v", err)
	}
	if err := a.Start(); err == nil {
		occupiedWeb.Close()
		t.Fatal("Start with occupied web port unexpectedly succeeded")
	}
	appCronRequireCronNotStarted(t, a)
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", subPort), 120*time.Millisecond); err == nil {
		_ = c.Close()
		_ = occupiedWeb.Close()
		t.Fatal("sub port left running after web Start failure")
	}
	_ = occupiedWeb.Close()
	if err := a.Start(); err != nil {
		t.Fatalf("retry Start after freeing web port: %v", err)
	}
	appCronWaitHTTP(t, webPort, "/app/", "panel after web retry")
	appCronWaitHTTP(t, subPort, "/sub/", "sub after web retry")
	stopCtx, stopCancel = context.WithTimeout(context.Background(), 5*time.Second)
	if err := a.Stop(stopCtx); err != nil {
		stopCancel()
		t.Fatalf("Stop after web retry: %v", err)
	}
	stopCancel()

	// Sub listener failure after web succeeds must roll back web and never
	// leave cron running; next Start after freeing sub must work.
	newWebPort := appCronFreePort(t)
	for newWebPort == webPort || newWebPort == subPort {
		newWebPort = appCronFreePort(t)
	}
	appCronUpdateSetting(t, "webPort", strconv.Itoa(newWebPort))
	occupiedSub, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", subPort))
	if err != nil {
		t.Fatalf("occupy sub port: %v", err)
	}
	if err := a.Start(); err == nil {
		occupiedSub.Close()
		t.Fatal("Start with occupied sub port unexpectedly succeeded")
	}
	appCronRequireCronNotStarted(t, a)
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", newWebPort), 120*time.Millisecond); err == nil {
		_ = c.Close()
		_ = occupiedSub.Close()
		t.Fatal("web listener left running after sub Start failure")
	}
	_ = occupiedSub.Close()
	if err := a.Start(); err != nil {
		t.Fatalf("retry Start after freeing sub port: %v", err)
	}
	appCronWaitHTTP(t, newWebPort, "/app/", "panel after sub retry")
	appCronWaitHTTP(t, subPort, "/sub/", "sub after sub retry")
	t.Logf("APP_START_ROLLBACK web_failure_no_cron=true sub_failure_web_rolled_back=true retries_succeeded=true")
}

func appCronRequireCronNotStarted(t *testing.T, a *APP) {
	t.Helper()
	if a == nil || a.cronJob == nil {
		t.Fatal("APP has no cronJob")
	}
	if err := a.cronJob.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("cron was left running after failed Start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.cronJob.StopAndWait(ctx); err != nil {
		t.Fatalf("cleanup probe cron StopAndWait: %v", err)
	}
}
