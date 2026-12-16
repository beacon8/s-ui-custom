package web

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
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"
	"github.com/op/go-logging"
)

func webTestFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func webTestSeed(t *testing.T) int {
	t.Helper()
	logger.InitLogger(logging.INFO)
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
	port := webTestFreePort(t)
	for key, value := range map[string]string{
		"webListen":    "127.0.0.1",
		"webPort":      strconv.Itoa(port),
		"timeLocation": "UTC",
	} {
		res := database.GetDB().Model(&model.Setting{}).Where("key = ?", key).Update("value", value)
		if res.Error != nil || res.RowsAffected != 1 {
			t.Fatalf("update %s: rows=%d err=%v", key, res.RowsAffected, res.Error)
		}
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	return port
}

func TestServerStopContextTimeoutRetriesBlockedHandlerAndClosesOldConn(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
	oldCtx, oldCancel := context.WithCancel(context.Background())
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})}
	s := &Server{httpServer: srv, listener: listener, ctx: oldCtx, cancel: oldCancel}
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = srv.Serve(listener)
	}()
	var conn net.Conn
	t.Cleanup(func() {
		releaseHandler()
		if conn != nil {
			_ = conn.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := s.StopContext(ctx)
		cancel()
		if err != nil {
			t.Errorf("cleanup StopContext: %v", err)
			_ = listener.Close()
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-serveDone:
		case <-timer.C:
			t.Errorf("cleanup Serve did not return")
		}
		timer.Stop()
	})

	conn, err = net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, err := io.WriteString(conn, "GET /blocked HTTP/1.1\r\nHost: test\r\nConnection: keep-alive\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("blocking handler did not start")
	}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	err = s.StopContext(shortCtx)
	shortCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("StopContext err=%v, want DeadlineExceeded", err)
	}
	if s.httpServer != srv || s.listener != listener {
		t.Fatal("failed StopContext cleared same server/listener reference before drain completed")
	}
	if oldCtx.Err() != nil {
		t.Fatalf("failed StopContext canceled old server ctx: %v", oldCtx.Err())
	}
	if err := s.Start(); err == nil || !strings.Contains(err.Error(), "already started or previous stop incomplete") {
		t.Fatalf("Start during incomplete stop err=%v, want rejection", err)
	}

	releaseHandler()
	retryCtx, retryCancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = s.StopContext(retryCtx)
	retryCancel()
	if err != nil {
		t.Fatalf("retry StopContext: %v", err)
	}
	if s.httpServer != nil || s.listener != nil {
		t.Fatal("successful StopContext did not clear server state")
	}
	if oldCtx.Err() != context.Canceled {
		t.Fatalf("old ctx after completed stop=%v, want Canceled", oldCtx.Err())
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	response, err := io.ReadAll(bufio.NewReader(conn))
	if err != nil {
		t.Fatalf("read old connection response: %v", err)
	}
	if !strings.Contains(string(response), "204 No Content") {
		t.Fatalf("old connection response missing 204: %q", response)
	}
	t.Logf("WEB_STOP_CONTEXT timeout_reported=true retained_same_generation=true retry_drained=true old_connection_closed=true")
}

func TestServerStartStopRestartFreshContextAndListener(t *testing.T) {
	oldPort := webTestSeed(t)
	s := NewServer()
	if err := s.Start(); err != nil {
		t.Fatalf("initial Start: %v", err)
	}
	oldCtx := s.GetCtx()
	if oldCtx.Err() != nil {
		t.Fatalf("old ctx at start=%v", oldCtx.Err())
	}
	status, err := webTestGET(oldPort, "/app/")
	if err != nil || status <= 0 {
		t.Fatalf("initial panel GET status=%d err=%v", status, err)
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := s.StopContext(stopCtx); err != nil {
		stopCancel()
		t.Fatalf("StopContext: %v", err)
	}
	stopCancel()
	if oldCtx.Err() != context.Canceled {
		t.Fatalf("old ctx after stop=%v, want Canceled", oldCtx.Err())
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", oldPort), 120*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("old listener still accepts after StopContext")
	}

	newPort := webTestFreePort(t)
	for newPort == oldPort {
		newPort = webTestFreePort(t)
	}
	if res := database.GetDB().Model(&model.Setting{}).Where("key = ?", "webPort").Update("value", strconv.Itoa(newPort)); res.Error != nil || res.RowsAffected != 1 {
		t.Fatalf("update new webPort: rows=%d err=%v", res.RowsAffected, res.Error)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	newCtx := s.GetCtx()
	if newCtx == oldCtx || newCtx.Err() != nil || oldCtx.Err() != context.Canceled {
		t.Fatalf("fresh generation ctx old=%v new=%v err=%v", oldCtx, newCtx, newCtx.Err())
	}
	status, err = webTestGET(newPort, "/app/")
	if err != nil || status <= 0 {
		t.Fatalf("restarted panel GET status=%d err=%v", status, err)
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", oldPort), 120*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("old port accepts after restart on a new port")
	}
	stopCtx, stopCancel = context.WithTimeout(context.Background(), 3*time.Second)
	if err := s.StopContext(stopCtx); err != nil {
		stopCancel()
		t.Fatalf("final StopContext: %v", err)
	}
	stopCancel()
	t.Logf("WEB_RESTART old_port=%d new_port=%d fresh_ctx=true old_ctx_canceled=true", oldPort, newPort)
}

func webTestGET(port int, path string) (int, error) {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}
