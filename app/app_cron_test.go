package app

import (
	"context"
	"errors"
	"fmt"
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

func appCronSeedAndStart(t *testing.T) (*APP, int, int) {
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

	a := NewApp()
	if err := a.Init(); err != nil {
		t.Fatalf("APP.Init: %v", err)
	}
	if err := a.Start(); err != nil {
		t.Fatalf("APP.Start: %v", err)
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
