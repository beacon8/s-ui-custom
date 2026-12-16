package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

func appCronSeedSettings(t *testing.T, mutate func()) (int, int) {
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
		"maintenance":  "true",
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
	if err != nil || !maintenance {
		t.Fatalf("maintenance = %v err=%v, want true", maintenance, err)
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

func appCronCloseDB() {
	if db := database.GetDB(); db != nil {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
}

func appCronInitSeededRaw(t *testing.T) *APP {
	t.Helper()
	a := NewApp()
	if err := a.Init(); err != nil {
		t.Fatalf("APP.Init: %v", err)
	}
	// Legacy maintenance=true fixtures no longer suppress StartCore. Panel
	// lifecycle tests keep the real core down explicitly unless they replace
	// this hook with their own injected start phase.
	a.coreStartHook = func() error { return nil }
	return a
}

func appCronInitSeeded(t *testing.T) *APP {
	t.Helper()
	a := appCronInitSeededRaw(t)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := a.Stop(ctx)
		cancel()
		if err != nil {
			t.Errorf("cleanup APP.Stop: %v; leaving DB open because services may still be active", err)
			return
		}
		appCronCloseDB()
	})
	return a
}

func appCronSeedAndStart(t *testing.T) (*APP, int, int) {
	t.Helper()
	webPort, subPort := appCronSeedSettings(t, nil)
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

type appBlockedLogin struct {
	conn        net.Conn
	reader      *bufio.Reader
	body        string
	releaseOnce sync.Once
	closeOnce   sync.Once
	writeErr    error
	readErr     error
	response    string
}

func appCronBlockLogin(t *testing.T, webPort int) *appBlockedLogin {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", webPort), 2*time.Second)
	if err != nil {
		t.Fatalf("dial panel for blocking login: %v", err)
	}
	blocked := &appBlockedLogin{conn: conn}
	t.Cleanup(blocked.cleanup)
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
	blocked.reader = reader
	blocked.body = body
	return blocked
}

func (b *appBlockedLogin) cleanup() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		if b.conn != nil {
			_ = b.conn.Close()
		}
	})
}

func (b *appBlockedLogin) release(t *testing.T) string {
	t.Helper()
	b.releaseOnce.Do(func() {
		_ = b.conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(b.conn, b.body); err != nil {
			b.writeErr = err
			return
		}
		rest, err := io.ReadAll(b.reader)
		b.response = string(rest)
		b.readErr = err
	})
	if b.writeErr != nil {
		t.Fatalf("release blocked login body: %v", b.writeErr)
	}
	if b.readErr != nil {
		t.Fatalf("read login response after release: %v", b.readErr)
	}
	if len(b.response) == 0 {
		t.Fatal("blocked login produced no HTTP response after release")
	}
	return b.response
}

func appCronRequireLogin(t *testing.T, webPort int) {
	t.Helper()
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", webPort)
	form := url.Values{"user": {"admin"}, "pass": {"admin"}}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/app/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("create login request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read login response: %v", err)
	}
	var msg struct {
		Success bool   `json:"success"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("decode login response %q: %v", raw, err)
	}
	if resp.StatusCode != http.StatusOK || !msg.Success {
		t.Fatalf("panel login failed: status=%d body=%s", resp.StatusCode, raw)
	}
	foundCookie := false
	for _, cookie := range resp.Cookies() {
		if cookie.Name == "s-ui" {
			foundCookie = true
			break
		}
	}
	if !foundCookie {
		t.Fatalf("panel login response lacks s-ui session cookie: body=%s cookies=%v", raw, resp.Cookies())
	}
}

func appCronPortListening(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 120*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func TestAppCoreStartFailureKeepsPanelAndRestartReportsError(t *testing.T) {
	webPort, subPort := appCronSeedSettings(t, nil)
	a := appCronInitSeeded(t)
	injected := errors.New("injected core start phase failure (not a real StartCore call)")
	var startCalls int
	a.coreStartHook = func() error {
		startCalls++
		return injected
	}
	if a.GetCore() == nil || a.GetCore().IsRunning() {
		t.Fatal("maintenance=true fixture unexpectedly has a running real core")
	}
	if err := a.Start(); err != nil {
		t.Fatalf("initial Start with injected core phase error err=%v, want nil panel-up semantics", err)
	}
	if startCalls != 1 {
		t.Fatalf("injected core start phase calls=%d, want 1", startCalls)
	}
	if a.GetCore().IsRunning() {
		t.Fatal("controlled phase injection must not start a real core")
	}
	appCronWaitHTTP(t, webPort, "/app/", "initial panel with injected core error")
	appCronWaitHTTP(t, subPort, "/sub/", "initial sub with injected core error")
	appCronRequireLogin(t, webPort)
	foundCoreLog := false
	for _, line := range logger.GetLogs(200, "ERROR") {
		if strings.Contains(line, injected.Error()) {
			foundCoreLog = true
			break
		}
	}
	if !foundCoreLog {
		t.Fatal("initial injected core start error was not visible in application logger")
	}
	t.Logf("APP_CORE_PHASE_ERROR_INITIAL maintenance=true panel_up=true sub_up=true initial_login=true error_visible_in_logs=true real_core_started=false")

	restartCtx, restartCancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := a.RestartApp(restartCtx)
	restartCancel()
	if err == nil || !errors.Is(err, injected) {
		t.Fatalf("RestartApp with injected core phase error err=%v, want error wrapping injected sentinel", err)
	}
	if !strings.Contains(err.Error(), "core") || !strings.Contains(err.Error(), "start") {
		t.Fatalf("RestartApp core phase error lacks start/core context: %v", err)
	}
	if startCalls != 2 {
		t.Fatalf("injected core start phase calls after restart=%d, want 2", startCalls)
	}
	if a.GetCore().IsRunning() {
		t.Fatal("controlled phase injection started a real core during restart")
	}
	appCronRequireHTTP(t, webPort, subPort, "after SIGHUP core phase error restart")
	appCronRequireLogin(t, webPort)
	t.Logf("APP_CORE_PHASE_ERROR_RESTART maintenance=true panel_retained=true login_retained=true error_reported=%v", err)
}

func TestAppStopHTTPTimeoutBlocksStartAndRetriesThenNewPort(t *testing.T) {
	a, webPort, subPort := appCronSeedAndStart(t)
	blocked := appCronBlockLogin(t, webPort)

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	err := a.Stop(shortCtx)
	shortCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop with blocked HTTP handler err=%v, want DeadlineExceeded", err)
	}
	if a.coreStopErr != nil {
		t.Fatalf("retryable HTTP timeout incorrectly marked core stop sticky: %v", a.coreStopErr)
	}
	if err := a.Start(); err == nil {
		t.Fatal("Start succeeded while stop was incomplete")
	}
	if appCronPortListening(webPort) {
		t.Fatal("old web listener unexpectedly accepting during incomplete stop")
	}
	if appCronPortListening(subPort) {
		t.Fatal("sub port still open after Stop progressed past sub stop before web timeout")
	}
	response := blocked.release(t)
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
	appCronRequireLogin(t, newWebPort)
	appCronWaitHTTP(t, subPort, "/sub/", "restarted sub")
	if appCronPortListening(oldPort) {
		t.Fatal("old web port still open after restart on new port")
	}
	t.Logf("APP_STOP_HTTP_TIMEOUT error_reported=true start_blocked=true old_conn_closed=true old_port=%d new_port=%d retry_after_release=true", oldPort, newWebPort)
}

func TestAppCoreStopFailureRemainsStickyAndBlocksRestart(t *testing.T) {
	webPort, subPort := appCronSeedSettings(t, nil)
	a := appCronInitSeededRaw(t)
	injected := errors.New("injected core stop phase failure (simulates failed Close, not real Core.Stop)")
	var stopCalls int
	a.coreStopHook = func() error {
		stopCalls++
		if stopCalls == 1 {
			return injected
		}
		// A real second Core.Stop after instance.clear would be an empty nil
		// no-op; APP must never rely on that to self-heal this generation.
		return nil
	}
	if a.GetCore() == nil || a.GetCore().IsRunning() {
		t.Fatal("maintenance=true fixture unexpectedly has a running real core")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := a.Stop(ctx)
		cancel()
		if err != nil && !errors.Is(err, injected) {
			t.Errorf("cleanup sticky APP.Stop: %v; leaving DB open because services may still be active", err)
			return
		}
		if appCronPortListening(webPort) || appCronPortListening(subPort) {
			t.Errorf("cleanup after sticky core stop still has active listeners; leaving DB open")
			return
		}
		if a.GetCore() != nil && a.GetCore().IsRunning() {
			t.Errorf("cleanup after sticky core stop found running core; leaving DB open")
			return
		}
		appCronCloseDB()
	})
	if err := a.Start(); err != nil {
		t.Fatalf("Start maintenance=true APP: %v", err)
	}
	appCronWaitHTTP(t, webPort, "/app/", "initial maintenance panel")
	appCronWaitHTTP(t, subPort, "/sub/", "initial maintenance sub")

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	firstErr := a.Stop(stopCtx)
	stopCancel()
	if firstErr == nil || !errors.Is(firstErr, injected) {
		t.Fatalf("first Stop with injected core failure err=%v, want error wrapping injected sentinel", firstErr)
	}
	if stopCalls != 1 {
		t.Fatalf("core stop phase calls after first Stop=%d, want 1", stopCalls)
	}
	if appCronPortListening(webPort) || appCronPortListening(subPort) {
		t.Fatal("web/sub listeners still active after Stop reached core")
	}
	if a.GetCore().IsRunning() {
		t.Fatal("controlled stop phase injection unexpectedly has running real core")
	}

	secondStopCtx, secondStopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	secondErr := a.Stop(secondStopCtx)
	secondStopCancel()
	if secondErr == nil || !errors.Is(secondErr, injected) {
		t.Fatalf("second Stop self-healed/unexpected err=%v, want retained injected error", secondErr)
	}
	if secondErr.Error() != firstErr.Error() {
		t.Fatalf("second Stop overwrote original error: first=%q second=%q", firstErr, secondErr)
	}
	if stopCalls != 1 {
		t.Fatalf("second Stop called core stop phase again (calls=%d), must not rely on empty Stop nil", stopCalls)
	}
	if !strings.Contains(firstErr.Error(), "core") || !strings.Contains(firstErr.Error(), "manual reconciliation") {
		t.Fatalf("first Stop core error lacks core/manual reconciliation context: %v", firstErr)
	}

	startErr := a.Start()
	if startErr == nil || !errors.Is(startErr, injected) || !strings.Contains(startErr.Error(), "manual reconciliation") {
		t.Fatalf("Start after unconfirmed core stop err=%v, want blocked error wrapping injected sentinel", startErr)
	}
	if stopCalls != 1 {
		t.Fatalf("blocked Start invoked core stop phase (calls=%d)", stopCalls)
	}
	if appCronPortListening(webPort) || appCronPortListening(subPort) {
		t.Fatal("blocked Start opened new listeners")
	}

	restartCtx, restartCancel := context.WithTimeout(context.Background(), 3*time.Second)
	restartErr := a.RestartApp(restartCtx)
	restartCancel()
	if restartErr == nil || !errors.Is(restartErr, injected) || !strings.Contains(restartErr.Error(), "manual reconciliation") {
		t.Fatalf("RestartApp after unconfirmed core stop err=%v, want blocked error wrapping injected sentinel", restartErr)
	}
	if stopCalls != 1 {
		t.Fatalf("blocked RestartApp invoked core stop phase (calls=%d)", stopCalls)
	}
	if appCronPortListening(webPort) || appCronPortListening(subPort) {
		t.Fatal("blocked RestartApp opened new listeners")
	}
	appCronRequireCronNotStarted(t, a)
	t.Logf("APP_CORE_STOP_STICKY maintenance=true stop_calls=%d second_stop_preserved_error=true start_blocked=true restart_blocked=true no_new_listeners=true no_new_cron=true original_error_preserved=true manual_reconciliation_required=true simulated_failure_not_real_close=true",
		stopCalls)
}

func TestAppInitSettingsErrorPropagatesBeforeListeners(t *testing.T) {
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	a := NewApp()
	t.Cleanup(appCronCloseDB)
	injected := errors.New("injected settings load failure")
	var calls int
	a.settingsLoadHook = func() error {
		calls++
		return injected
	}
	err := a.Init()
	if !errors.Is(err, injected) {
		t.Fatalf("APP.Init with injected settings error err=%v, want error wrapping injected sentinel", err)
	}
	if calls != 1 {
		t.Fatalf("settings loader calls=%d, want 1", calls)
	}
	if a.core != nil || a.cronJob != nil || a.webServer != nil || a.subServer != nil {
		t.Fatalf("APP.Init continued creating services after settings failure: core=%v cron=%v web=%v sub=%v",
			a.core != nil, a.cronJob != nil, a.webServer != nil, a.subServer != nil)
	}
	if err := a.Start(); err == nil {
		t.Fatal("Start succeeded after Init settings failure")
	}
	t.Logf("APP_INIT_SETTINGS_FAILURE propagated=true calls=%d no_services_created=true no_listeners_started=true", calls)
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

const (
	appStopClaimChildEnv     = "SUI_APP_STOP_CLAIM_CHILD"
	appStopClaimChildTimeout = 20 * time.Second
)

type appStopDeadlineBarrierContext struct {
	once            sync.Once
	onFirstDeadline func()
}

func (c *appStopDeadlineBarrierContext) Deadline() (time.Time, bool) {
	c.once.Do(func() {
		if c.onFirstDeadline != nil {
			c.onFirstDeadline()
		}
	})
	return time.Time{}, false
}

func (c *appStopDeadlineBarrierContext) Done() <-chan struct{} { return nil }
func (c *appStopDeadlineBarrierContext) Err() error            { return nil }
func (c *appStopDeadlineBarrierContext) Value(key any) any     { return nil }

func appStopClaimChildEnvironment(workDir string) []string {
	base := make([]string, 0, len(os.Environ())+6)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "SUI_") || strings.HasPrefix(item, "TMPDIR=") {
			continue
		}
		base = append(base, item)
	}
	return append(base,
		appStopClaimChildEnv+"=1",
		"TMPDIR="+workDir,
		"SUI_DB_FOLDER="+filepath.Join(workDir, "db"),
		"SUI_DB_TYPE=",
		"SUI_DB_DSN=",
		"SUI_DB_ENV_FILE="+filepath.Join(workDir, "absent.env"),
	)
}

// appStopClaimChildExit terminates the isolated child non-zero without running
// any remaining test/global cleanup when its own services/DB cannot be proven
// stopped and collected.
func appStopClaimChildExit(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "APP_STOP_CLAIM_CHILD_CLEANUP_FAILED "+format+"\n", args...)
	os.Exit(91)
}

func TestAppStopDelayedContextCannotBypassCoreStopFailure(t *testing.T) {
	if os.Getenv(appStopClaimChildEnv) == "" {
		workDir := t.TempDir()
		if err := os.Chmod(workDir, 0o700); err != nil {
			t.Fatalf("chmod isolated stop-claim workdir: %v", err)
		}
		timeoutCtx, cancel := context.WithTimeout(context.Background(), appStopClaimChildTimeout)
		defer cancel()
		cmd := exec.CommandContext(timeoutCtx, os.Args[0],
			"-test.run=^TestAppStopDelayedContextCannotBypassCoreStopFailure$",
			"-test.v=true",
			"-test.count=1",
		)
		cmd.Env = appStopClaimChildEnvironment(workDir)
		out, err := cmd.CombinedOutput()
		if timeoutCtx.Err() != nil {
			t.Fatalf("isolated stop-claim child exceeded hard timeout and was killed: %v; output=%s", timeoutCtx.Err(), out)
		}
		if err != nil {
			t.Fatalf("isolated stop-claim child failed: %v; output=%s", err, out)
		}
		marker := `APP_STOP_CLAIM_RACE delayed_stop_err_preserves_injected=true concurrent_err="stop app: stop already in progress" stop_calls=1 later_delayed_stop_preserved=true start_blocked=true restart_blocked=true no_new_listeners=true no_new_cron=true`
		if !strings.Contains(string(out), marker) {
			t.Fatalf("isolated stop-claim child lacks business success marker: output=%s", out)
		}
		t.Logf("APP_STOP_CLAIM_PARENT_CHILD isolated=true business_marker=true exit_success=true hard_timeout_ms=%d", appStopClaimChildTimeout.Milliseconds())
		return
	}

	// Child business path: this same test binary executes only this test with
	// race instrumentation and a dedicated environment flag.
	webPort, subPort := appCronSeedSettings(t, nil)
	a := appCronInitSeededRaw(t)
	injected := errors.New("injected core stop failure during delayed-context claim race")
	var stopCalls int
	a.coreStopHook = func() error {
		stopCalls++
		if stopCalls == 1 {
			return injected
		}
		return nil
	}
	if a.GetCore() == nil || a.GetCore().IsRunning() {
		t.Fatal("maintenance=true fixture unexpectedly has a running real core")
	}
	// Register cleanup before Start/HTTP waits. The first core stop failure is
	// expected and sticky; a nil/empty-stop success or uncollected services
	// exits this child directly without further cleanup.
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := a.Stop(stopCtx)
		cancel()
		if err == nil || !errors.Is(err, injected) {
			appStopClaimChildExit("cleanup Stop err=%v, want expected sticky injected failure without empty Stop whitewash", err)
		}
		if stopCalls != 1 {
			appStopClaimChildExit("core stop phase calls=%d, want 1", stopCalls)
		}
		if appCronPortListening(webPort) || appCronPortListening(subPort) {
			appStopClaimChildExit("web/sub listener remains active after cleanup")
		}
		if a.GetCore() != nil && a.GetCore().IsRunning() {
			appStopClaimChildExit("real core remains running after cleanup")
		}
		db := database.GetDB()
		if db == nil {
			return
		}
		sqlDB, err := db.DB()
		if err != nil {
			appStopClaimChildExit("get SQLite DB for cleanup: %v", err)
		}
		if err := sqlDB.Close(); err != nil {
			appStopClaimChildExit("close SQLite DB: %v", err)
		}
	})

	if err := a.Start(); err != nil {
		t.Fatalf("Start maintenance=true APP: %v", err)
	}
	appCronWaitHTTP(t, webPort, "/app/", "delayed-stop panel")
	appCronWaitHTTP(t, subPort, "/sub/", "delayed-stop sub")

	var bErr error
	nestedRan := false
	barrierCtx := &appStopDeadlineBarrierContext{
		onFirstDeadline: func() {
			nestedRan = true
			bCtx, bCancel := context.WithTimeout(context.Background(), 3*time.Second)
			bErr = a.Stop(bCtx)
			bCancel()
		},
	}
	aErr := a.Stop(barrierCtx)
	if !nestedRan {
		t.Fatal("Stop did not enter context Deadline seam")
	}
	if aErr == nil || !errors.Is(aErr, injected) {
		t.Fatalf("delayed Stop err=%v, want retained injected failure; concurrent Stop err=%v, stop_calls=%d", aErr, bErr, stopCalls)
	}
	if bErr == nil || !strings.Contains(bErr.Error(), "already in progress") {
		t.Fatalf("concurrent Stop while delayed claim held err=%v, want stop already in progress", bErr)
	}
	if stopCalls != 1 {
		t.Fatalf("core stop phase calls=%d, want 1", stopCalls)
	}
	if !strings.Contains(aErr.Error(), "core") || !strings.Contains(aErr.Error(), "manual reconciliation") {
		t.Fatalf("delayed Stop core error lacks core/manual reconciliation context: %v", aErr)
	}

	expiredCtx, expiredCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	expiredErr := a.Stop(expiredCtx)
	expiredCancel()
	if expiredErr == nil || !errors.Is(expiredErr, injected) || expiredErr.Error() != aErr.Error() {
		t.Fatalf("expired-context Stop after sticky error err=%v, want original sticky error %v", expiredErr, aErr)
	}
	delayedStopCtx, delayedStopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	delayedErr := a.Stop(delayedStopCtx)
	delayedStopCancel()
	if delayedErr == nil || !errors.Is(delayedErr, injected) || delayedErr.Error() != aErr.Error() {
		t.Fatalf("later delayed Stop err=%v, want original sticky error %v", delayedErr, aErr)
	}
	startErr := a.Start()
	if startErr == nil || !errors.Is(startErr, injected) || !strings.Contains(startErr.Error(), "manual reconciliation") {
		t.Fatalf("Start after sticky failure err=%v, want blocked error wrapping injected sentinel", startErr)
	}
	restartCtx, restartCancel := context.WithTimeout(context.Background(), 3*time.Second)
	restartErr := a.RestartApp(restartCtx)
	restartCancel()
	if restartErr == nil || !errors.Is(restartErr, injected) || !strings.Contains(restartErr.Error(), "manual reconciliation") {
		t.Fatalf("RestartApp after sticky failure err=%v, want blocked error wrapping injected sentinel", restartErr)
	}
	if stopCalls != 1 {
		t.Fatalf("core stop phase calls after blocked Start/Restart=%d, want 1", stopCalls)
	}
	if appCronPortListening(webPort) || appCronPortListening(subPort) {
		t.Fatal("blocked Start/Restart after sticky failure opened listeners")
	}
	appCronRequireCronNotStarted(t, a)
	t.Logf("APP_STOP_CLAIM_RACE delayed_stop_err_preserves_injected=true concurrent_err=%q stop_calls=%d later_delayed_stop_preserved=true start_blocked=true restart_blocked=true no_new_listeners=true no_new_cron=true",
		bErr, stopCalls)
}
