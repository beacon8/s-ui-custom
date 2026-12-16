package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

var mainCronInput = bufio.NewReader(os.Stdin)

func mainCronFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func mainCronCheckRuntimeLockHeld() error {
	release, err := service.AcquireDatabaseOfflineRestoreLock()
	if err == nil {
		release()
		return errors.New("runtime/offline lock was not held")
	}
	if err != service.ErrDatabaseRuntimeActive {
		return fmt.Errorf("runtime lock check: %w", err)
	}
	return nil
}

func mainCronRequireRuntimeLockBusy(t *testing.T, label string) {
	t.Helper()
	release, err := service.AcquireDatabaseRuntimeLock()
	if err == nil {
		release()
		t.Fatalf("%s: runtime lock was unexpectedly acquirable", label)
	}
	if err != service.ErrDatabaseRuntimeActive {
		t.Fatalf("%s: runtime lock busy error = %v, want ErrDatabaseRuntimeActive", label, err)
	}
}

func mainCronRequireRuntimeLockFree(t *testing.T, label string) {
	t.Helper()
	release, err := service.AcquireDatabaseRuntimeLock()
	if err != nil {
		t.Fatalf("%s: runtime lock not released: %v", label, err)
	}
	release()
}

type mainCronErrorApp struct {
	restartCalls int
	stopCalls    int
}

func mainCronRequireDeadline(ctx context.Context, label string) error {
	if ctx == nil {
		return fmt.Errorf("%s context is nil", label)
	}
	if _, ok := ctx.Deadline(); !ok {
		return fmt.Errorf("%s context has no bounded deadline", label)
	}
	return nil
}

func (a *mainCronErrorApp) Init() error {
	if err := mainCronCheckRuntimeLockHeld(); err != nil {
		return fmt.Errorf("Init: %w", err)
	}
	fmt.Println("INIT")
	return nil
}

func (a *mainCronErrorApp) Start() error {
	if err := mainCronCheckRuntimeLockHeld(); err != nil {
		return fmt.Errorf("Start: %w", err)
	}
	fmt.Println("STARTED")
	return nil
}

func (a *mainCronErrorApp) RestartApp(ctx context.Context) error {
	if err := mainCronRequireDeadline(ctx, "restart"); err != nil {
		return err
	}
	if err := mainCronCheckRuntimeLockHeld(); err != nil {
		return err
	}
	a.restartCalls++
	fmt.Printf("RESTART_BEGIN %d\n", a.restartCalls)
	line, err := mainCronInput.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read restart control: %w", err)
	}
	if strings.TrimSpace(line) == "fail" {
		fmt.Printf("RESTART_FAIL %d\n", a.restartCalls)
		return errors.New("injected restart failure")
	}
	fmt.Printf("RESTART_DONE %d\n", a.restartCalls)
	return nil
}

func (a *mainCronErrorApp) Stop(ctx context.Context) error {
	if err := mainCronRequireDeadline(ctx, "stop"); err != nil {
		return err
	}
	if err := mainCronCheckRuntimeLockHeld(); err != nil {
		return err
	}
	a.stopCalls++
	fmt.Printf("STOP_BEGIN %d\n", a.stopCalls)
	line, err := mainCronInput.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read stop control: %w", err)
	}
	if strings.TrimSpace(line) == "fail" {
		fmt.Printf("STOP_FAIL %d\n", a.stopCalls)
		return errors.New("injected stop failure")
	}
	fmt.Printf("STOP_DONE %d\n", a.stopCalls)
	return nil
}

func TestMainCronAppHelper(t *testing.T) {
	mode := os.Getenv("SUI_MAIN_CRON_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "error_signals":
		newRuntimeApp = func() runtimeApplication { return &mainCronErrorApp{} }
		runApp()
	case "real_panel":
		runApp()
	default:
		t.Fatalf("unknown main cron helper mode %q", mode)
	}
}

func mainCronChildEnv(t *testing.T, mode, dir string) []string {
	t.Helper()
	base := make([]string, 0, len(os.Environ())+8)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "SUI_") {
			continue
		}
		base = append(base, item)
	}
	return append(base,
		"SUI_MAIN_CRON_HELPER="+mode,
		"SUI_DB_FOLDER="+dir,
		"SUI_DB_TYPE=",
		"SUI_DB_DSN=",
		"SUI_DB_ENV_FILE="+filepath.Join(t.TempDir(), "absent.env"),
	)
}

type mainCronSignalChild struct {
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdoutLines chan string
	stderrLines chan string
	waitCh      chan error
	waitStarted bool
	waited      bool
}

func mainCronPumpLines(reader io.Reader, lines chan<- string) {
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		lines <- scanner.Text()
	}
	close(lines)
}

func mainCronStartSignalChild(t *testing.T, dir string) *mainCronSignalChild {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainCronAppHelper$")
	cmd.Env = mainCronChildEnv(t, "error_signals", dir)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	child := &mainCronSignalChild{
		cmd:         cmd,
		stdin:       stdin,
		stdoutLines: make(chan string, 128),
		stderrLines: make(chan string, 128),
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go mainCronPumpLines(stdout, child.stdoutLines)
	go mainCronPumpLines(stderr, child.stderrLines)
	t.Cleanup(func() { child.cleanup() })
	return child
}

func (c *mainCronSignalChild) cleanup() {
	if c == nil {
		return
	}
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.waited {
		return
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	_ = c.awaitExit(2 * time.Second)
}

func (c *mainCronSignalChild) awaitExit(timeout time.Duration) error {
	if c.waited {
		return nil
	}
	if !c.waitStarted {
		c.waitStarted = true
		c.waitCh = make(chan error, 1)
		go func() { c.waitCh <- c.cmd.Wait() }()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-c.waitCh:
		c.waited = true
		return err
	case <-timer.C:
		return fmt.Errorf("child exit timed out after %s", timeout)
	}
}

func mainCronAwaitLine(t *testing.T, lines <-chan string, stream, wantPrefix string, timeout time.Duration) string {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("%s closed while waiting for %q", stream, wantPrefix)
			}
			if strings.HasPrefix(line, wantPrefix) {
				return line
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s %q", stream, wantPrefix)
		}
	}
}

func mainCronAwaitStderrContains(t *testing.T, lines <-chan string, substr string, timeout time.Duration) string {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("stderr closed while waiting for %q", substr)
			}
			if strings.Contains(line, substr) {
				return line
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for stderr containing %q", substr)
		}
	}
}

func (c *mainCronSignalChild) sendLine(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(c.stdin, line+"\n"); err != nil {
		t.Fatalf("write child stdin %q: %v", line, err)
	}
}

func (c *mainCronSignalChild) signal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if err := c.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal %s: %v", sig, err)
	}
}

func (c *mainCronSignalChild) requireAlive(t *testing.T) {
	t.Helper()
	if err := c.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("child exited while runtime retained: %v", err)
	}
}

func TestMainCronSignalFailuresRetryAndKeepRuntimeLock(t *testing.T) {
	targetDir := t.TempDir()
	envFile := filepath.Join(t.TempDir(), "absent.env")
	t.Setenv("SUI_DB_FOLDER", targetDir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", envFile)

	child := mainCronStartSignalChild(t, targetDir)
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "INIT", 3*time.Second)
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "STARTED", 3*time.Second)
	mainCronRequireRuntimeLockBusy(t, "after initial Start")

	// First SIGHUP fails; main reports error and retains lock/lifecycle.
	child.signal(t, syscall.SIGHUP)
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "RESTART_BEGIN 1", 3*time.Second)
	child.sendLine(t, "fail")
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "RESTART_FAIL 1", 3*time.Second)
	restartErrLine := mainCronAwaitStderrContains(t, child.stderrLines, "restart failed", 3*time.Second)
	child.requireAlive(t)
	mainCronRequireRuntimeLockBusy(t, "after failed SIGHUP")

	// Second SIGHUP retries and succeeds without releasing runtime lock.
	child.signal(t, syscall.SIGHUP)
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "RESTART_BEGIN 2", 3*time.Second)
	child.sendLine(t, "ok")
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "RESTART_DONE 2", 3*time.Second)
	child.requireAlive(t)
	mainCronRequireRuntimeLockBusy(t, "after successful SIGHUP retry")

	// First SIGTERM Stop fails; main reports error and stays alive with lock.
	child.signal(t, syscall.SIGTERM)
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "STOP_BEGIN 1", 3*time.Second)
	child.sendLine(t, "fail")
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "STOP_FAIL 1", 3*time.Second)
	stopErrLine := mainCronAwaitStderrContains(t, child.stderrLines, "stop failed", 3*time.Second)
	child.requireAlive(t)
	mainCronRequireRuntimeLockBusy(t, "after failed SIGTERM")

	// Second SIGTERM retries Stop successfully and exits, releasing the lock.
	child.signal(t, syscall.SIGTERM)
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "STOP_BEGIN 2", 3*time.Second)
	child.sendLine(t, "ok")
	mainCronAwaitLine(t, child.stdoutLines, "stdout", "STOP_DONE 2", 3*time.Second)
	if err := child.awaitExit(5 * time.Second); err != nil {
		t.Fatalf("child did not exit after successful retry SIGTERM: %v", err)
	}
	mainCronRequireRuntimeLockFree(t, "after successful SIGTERM exit")
	t.Logf("MAIN_CRON_SIGNAL_RETRY restart_error_reported=%q stop_error_reported=%q retry_restart=true retry_stop=true runtime_lock_retained_on_failures=true released_after_clean_exit=true sequential_dispatch=true",
		strings.TrimSpace(restartErrLine), strings.TrimSpace(stopErrLine))
}

func mainCronUpdateSetting(t *testing.T, key, value string) {
	t.Helper()
	result := database.GetDB().Model(&model.Setting{}).Where("key = ?", key).Update("value", value)
	if result.Error != nil {
		t.Fatalf("update setting %s: %v", key, result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("update setting %s rows=%d, want 1", key, result.RowsAffected)
	}
}

func mainCronSeedRealPanelWith(t *testing.T, maintenanceWanted bool, mutate func()) (string, int, int) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	settings := &service.SettingService{}
	if _, err := settings.GetAllSetting(); err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	webPort := mainCronFreePort(t)
	subPort := mainCronFreePort(t)
	for subPort == webPort {
		subPort = mainCronFreePort(t)
	}
	for key, value := range map[string]string{
		"maintenance":  strconv.FormatBool(maintenanceWanted),
		"webListen":    "127.0.0.1",
		"webPort":      strconv.Itoa(webPort),
		"subListen":    "127.0.0.1",
		"subPort":      strconv.Itoa(subPort),
		"timeLocation": "UTC",
	} {
		mainCronUpdateSetting(t, key, value)
	}
	if mutate != nil {
		mutate()
	}
	maintenance, err := settings.GetMaintenance()
	if err != nil || maintenance != maintenanceWanted {
		t.Fatalf("real panel maintenance = %v err=%v, want %v", maintenance, err, maintenanceWanted)
	}
	if listen, err := settings.GetListen(); err != nil || listen != "127.0.0.1" {
		t.Fatalf("real panel webListen = %q err=%v, want 127.0.0.1", listen, err)
	}
	if got, err := settings.GetPort(); err != nil || got != webPort {
		t.Fatalf("real panel webPort = %d err=%v, want %d", got, err, webPort)
	}
	if listen, err := settings.GetSubListen(); err != nil || listen != "127.0.0.1" {
		t.Fatalf("real panel subListen = %q err=%v, want 127.0.0.1", listen, err)
	}
	if got, err := settings.GetSubPort(); err != nil || got != subPort {
		t.Fatalf("real panel subPort = %d err=%v, want %d", got, err, subPort)
	}
	if webPort == subPort {
		t.Fatalf("real panel ports equal %d", webPort)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Logf("REAL_PANEL_PRECHECK maintenance=%v webListen=127.0.0.1 webPort=%d subListen=127.0.0.1 subPort=%d distinct_ports=true",
		maintenanceWanted, webPort, subPort)
	return dir, webPort, subPort
}

func mainCronSeedRealPanel(t *testing.T) (string, int, int) {
	t.Helper()
	return mainCronSeedRealPanelWith(t, true, nil)
}

func mainCronSeedRealPanelCoreError(t *testing.T) (string, int, int) {
	t.Helper()
	return mainCronSeedRealPanelWith(t, false, func() {
		mainCronUpdateSetting(t, "config", `{"log":`)
	})
}

type mainCronSyncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *mainCronSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *mainCronSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type mainCronRealChild struct {
	cmd         *exec.Cmd
	out         mainCronSyncBuffer
	err         mainCronSyncBuffer
	waitCh      chan error
	waitStarted bool
	waited      bool
}

func mainCronStartRealPanelChild(t *testing.T, dir string) *mainCronRealChild {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainCronAppHelper$")
	cmd.Env = mainCronChildEnv(t, "real_panel", dir)
	child := &mainCronRealChild{cmd: cmd}
	cmd.Stdout = &child.out
	cmd.Stderr = &child.err
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.cleanup(t) })
	return child
}

func (c *mainCronRealChild) cleanup(t *testing.T) {
	if c == nil || c.waited {
		return
	}
	if c.cmd != nil && c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	if err := c.awaitExit(3 * time.Second); err != nil {
		t.Errorf("real panel child cleanup wait: %v", err)
	}
	t.Logf("REAL_PANEL_CHILD_CLEANUP stdout=%q stderr=%q", c.out.String(), c.err.String())
}

func (c *mainCronRealChild) awaitExit(timeout time.Duration) error {
	if c.waited {
		return nil
	}
	if !c.waitStarted {
		c.waitStarted = true
		c.waitCh = make(chan error, 1)
		go func() { c.waitCh <- c.cmd.Wait() }()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-c.waitCh:
		c.waited = true
		return err
	case <-timer.C:
		return fmt.Errorf("real panel child exit timed out after %s", timeout)
	}
}

func mainCronAwaitRealLogContains(t *testing.T, child *mainCronRealChild, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		text := child.err.String()
		if idx := strings.Index(text, substr); idx >= 0 {
			start := strings.LastIndex(text[:idx], "\n") + 1
			end := strings.Index(text[idx:], "\n")
			if end < 0 {
				return text[start:]
			}
			return text[start : idx+end]
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for real panel stderr %q; stdout=%q stderr=%q", substr, child.out.String(), text)
		}
		timer := time.NewTimer(10 * time.Millisecond)
		<-timer.C
	}
}

func mainCronPanelHTTPStatus(port int, path string) (int, error) {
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
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func mainCronWaitPanelHTTP(t *testing.T, port int, path, label string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if status, err := mainCronPanelHTTPStatus(port, path); err == nil && status > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s HTTP 127.0.0.1:%d%s did not become reachable", label, port, path)
		}
		timer := time.NewTimer(10 * time.Millisecond)
		<-timer.C
	}
}

func TestMainCronRealPanelCoreStartErrorRetainsPanelAndLock(t *testing.T) {
	// Force the logger backend to stderr in this isolated child so the initial
	// core error visibility can be asserted without host syslog.
	t.Setenv("container", "1")
	dir, webPort, subPort := mainCronSeedRealPanelCoreError(t)
	child := mainCronStartRealPanelChild(t, dir)

	// Initial core start error must not exit runApp; panel/sub stay reachable
	// for operator repair and the runtime lock remains held.
	mainCronWaitPanelHTTP(t, webPort, "/app/", "core-error initial panel", 8*time.Second)
	mainCronWaitPanelHTTP(t, subPort, "/sub/", "core-error initial sub", 8*time.Second)
	initialFailureLine := mainCronAwaitRealLogContains(t, child, "unexpected end of JSON input", 5*time.Second)
	mainCronRequireRuntimeLockBusy(t, "core-error initial panel")
	t.Logf("REAL_PANEL_CORE_ERROR_INITIAL log=%q", strings.TrimSpace(initialFailureLine))

	// SIGHUP restart reports the core failure to the main loop/log instead of
	// exiting or leaving no repairable panel; lock stays held for next signal.
	if err := child.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("send core-error SIGHUP: %v", err)
	}
	failureLine := mainCronAwaitRealLogContains(t, child, "restart failed", 8*time.Second)
	if !strings.Contains(failureLine, "core") && !strings.Contains(failureLine, "unexpected end") {
		t.Fatalf("core-error restart log lacks core failure detail: %q", failureLine)
	}
	mainCronWaitPanelHTTP(t, webPort, "/app/", "core-error post-SIGHUP panel", 5*time.Second)
	mainCronWaitPanelHTTP(t, subPort, "/sub/", "core-error post-SIGHUP sub", 5*time.Second)
	mainCronRequireRuntimeLockBusy(t, "core-error after SIGHUP")
	if err := child.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("real panel process exited after core SIGHUP failure: %v", err)
	}
	t.Logf("REAL_PANEL_CORE_ERROR initial_panel_up=true sighup_error_logged=%q panel_retained=true runtime_lock_held=true process_alive=true",
		strings.TrimSpace(failureLine))

	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send core-error SIGTERM: %v", err)
	}
	if err := child.awaitExit(8 * time.Second); err != nil {
		t.Fatalf("core-error real panel did not exit after SIGTERM: %v stdout=%s stderr=%s", err, child.out.String(), child.err.String())
	}
	mainCronRequireRuntimeLockFree(t, "core-error real panel after SIGTERM")
	for _, port := range []int{webPort, subPort} {
		if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 250*time.Millisecond); err == nil {
			_ = conn.Close()
			t.Fatalf("core-error real panel port %d still open after SIGTERM", port)
		}
	}
	t.Logf("REAL_PANEL_CORE_ERROR_SIGTERM clean_exit=true lock_released=true ports_closed=true")
}

func TestMainCronRealPanelSIGHUPPortsAndLock(t *testing.T) {
	dir, webPort, subPort := mainCronSeedRealPanel(t)
	child := mainCronStartRealPanelChild(t, dir)

	mainCronWaitPanelHTTP(t, webPort, "/app/", "initial panel", 8*time.Second)
	mainCronWaitPanelHTTP(t, subPort, "/sub/", "initial sub", 8*time.Second)
	mainCronRequireRuntimeLockBusy(t, "real panel running before SIGHUP")

	// Keep one idle HTTP connection to the panel. SIGHUP restart must stop the
	// old listener/server (closing that idle connection) and start a new one;
	// observe the first request that is not reusing the old connection.
	transport := &http.Transport{MaxIdleConnsPerHost: 1, MaxConnsPerHost: 1, IdleConnTimeout: time.Minute}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   2 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	panelGet := func() (int, bool, error) {
		reused := false
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace),
			"GET", fmt.Sprintf("http://127.0.0.1:%d/app/", webPort), nil)
		if err != nil {
			return 0, false, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, false, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, reused, nil
	}
	if status, _, err := panelGet(); err != nil || status <= 0 {
		t.Fatalf("initial keepalive panel GET status=%d err=%v", status, err)
	}
	if status, reused, err := panelGet(); err != nil || status <= 0 || !reused {
		t.Fatalf("pre-SIGHUP keepalive GET status=%d reused=%v err=%v, want reused connection", status, reused, err)
	}

	if err := child.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}
	startedRestart := time.Now()
	restartDeadline := startedRestart.Add(8 * time.Second)
	for {
		status, reused, err := panelGet()
		if err == nil && status > 0 && !reused {
			break
		}
		if time.Now().After(restartDeadline) {
			t.Fatalf("SIGHUP did not restart panel onto a fresh connection (last status=%d reused=%v err=%v) stdout=%s stderr=%s",
				status, reused, err, child.out.String(), child.err.String())
		}
		timer := time.NewTimer(10 * time.Millisecond)
		<-timer.C
	}
	restartDuration := time.Since(startedRestart)
	mainCronWaitPanelHTTP(t, webPort, "/app/", "post-SIGHUP panel", 5*time.Second)
	mainCronWaitPanelHTTP(t, subPort, "/sub/", "post-SIGHUP sub", 5*time.Second)
	mainCronRequireRuntimeLockBusy(t, "real panel running after SIGHUP")
	if err := child.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("real panel process not alive after SIGHUP: %v", err)
	}
	t.Logf("REAL_PANEL_SIGHUP fresh_connection=true reload_ms=%d panel_port=%d sub_port=%d runtime_lock_held=true process_alive=true",
		restartDuration.Milliseconds(), webPort, subPort)

	if err := child.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	if err := child.awaitExit(8 * time.Second); err != nil {
		t.Fatalf("real panel did not exit after SIGTERM: %v stdout=%s stderr=%s", err, child.out.String(), child.err.String())
	}
	mainCronRequireRuntimeLockFree(t, "real panel after SIGTERM")
	for _, port := range []int{webPort, subPort} {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			t.Fatalf("real panel port %d still open after SIGTERM exit", port)
		}
	}
	t.Logf("REAL_PANEL_SIGTERM clean_exit=true runtime_lock_released=true panel_port_closed=true sub_port_closed=true stdout=%q stderr=%q",
		child.out.String(), child.err.String())
}
