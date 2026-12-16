package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/cmd"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

var v6b2aLifecycleInput = bufio.NewReader(os.Stdin)

type v6b2aFakeRuntimeApp struct{}

func v6b2aLockHeldByPanel() error {
	release, err := service.AcquireDatabaseOfflineRestoreLock()
	if err == nil {
		release()
		return fmt.Errorf("runtime/offline lock was not held")
	}
	if err != service.ErrDatabaseRuntimeActive {
		return fmt.Errorf("runtime/offline lock check failed: %v", err)
	}
	return nil
}

func (v6b2aFakeRuntimeApp) Init() error {
	if err := v6b2aLockHeldByPanel(); err != nil {
		return fmt.Errorf("Init: %w", err)
	}
	fmt.Println("INIT")
	return nil
}

func (v6b2aFakeRuntimeApp) Start() error {
	if err := v6b2aLockHeldByPanel(); err != nil {
		return fmt.Errorf("Start: %w", err)
	}
	fmt.Println("STARTED")
	return nil
}

func (v6b2aFakeRuntimeApp) RestartApp(ctx context.Context) error {
	fmt.Println("RESTART_ENTERED")
	if err := v6b2aLockHeldByPanel(); err != nil {
		fmt.Println("LOCK_LOST_RESTART", err)
	} else {
		fmt.Println("LOCK_OK_RESTART")
	}
	_, _ = v6b2aLifecycleInput.ReadString('\n')
	fmt.Println("RESTART_DONE")
	return nil
}

func (v6b2aFakeRuntimeApp) Stop(ctx context.Context) error {
	fmt.Println("STOP_ENTERED")
	if err := v6b2aLockHeldByPanel(); err != nil {
		fmt.Println("LOCK_LOST_STOP", err)
	} else {
		fmt.Println("LOCK_OK_STOP")
	}
	_, _ = v6b2aLifecycleInput.ReadString('\n')
	fmt.Println("STOP_DONE")
	return nil
}

func TestV6B2aLifecycleHelperProcess(t *testing.T) {
	mode := os.Getenv("SUI_V6B2A_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "panel":
		newRuntimeApp = func() runtimeApplication { return v6b2aFakeRuntimeApp{} }
		runApp()
	case "cli-backup":
		os.Args = []string{"s-ui", "backup", "-output", os.Getenv("SUI_V6B2A_CLI_OUTPUT")}
		cmd.ParseCmd()
	case "cli-restore":
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2A_CLI_INPUT"), "-yes"}
		cmd.ParseCmd()

	default:
		os.Exit(2)
	}
}

func v6b2aChildEnv(extra ...string) []string {
	return append(os.Environ(), extra...)
}

func v6b2aWaitLine(t *testing.T, reader *bufio.Reader, want string) string {
	t.Helper()
	lineCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		line, err := reader.ReadString('\n')
		errCh <- err
		lineCh <- strings.TrimSpace(line)
	}()
	select {
	case line := <-lineCh:
		if err := <-errCh; err != nil && line == "" {
			t.Fatalf("read line waiting for %q: %v", want, err)
		}
		if line != want {
			t.Fatalf("panel lifecycle line = %q, want %q", line, want)
		}
		return line
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for panel line %q", want)
		return ""
	}
}

func v6b2aWaitCmdExit(t *testing.T, cmd *exec.Cmd, timeout time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("child process did not exit within %v", timeout)
		return nil
	}
}

func v6b2aRunCLIChild(t *testing.T, mode, input, output, dir string) (string, error) {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestV6B2aLifecycleHelperProcess$")
	child.Env = v6b2aChildEnv(
		"SUI_V6B2A_HELPER_MODE="+mode,
		"SUI_V6B2A_CLI_INPUT="+input,
		"SUI_V6B2A_CLI_OUTPUT="+output,
		"SUI_DB_FOLDER="+dir,
		"SUI_DB_TYPE=",
		"SUI_DB_DSN=",
		"SUI_DB_ENV_FILE="+filepath.Join(t.TempDir(), "absent.env"),
	)
	out, err := child.CombinedOutput()
	return string(out), err
}

type v6b2aPanelChild struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  *bufio.Reader
	stderr *bytes.Buffer
	once   sync.Once
}

func (p *v6b2aPanelChild) cleanup() {
	p.once.Do(func() {
		_ = p.stdin.Close()
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		_ = p.cmd.Wait()
	})
}

func v6b2aStartPanelChild(t *testing.T, dir string) *v6b2aPanelChild {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestV6B2aLifecycleHelperProcess$")
	child.Env = v6b2aChildEnv(
		"SUI_V6B2A_HELPER_MODE=panel",
		"SUI_DB_FOLDER="+dir,
		"SUI_DB_TYPE=",
		"SUI_DB_DSN=",
		"SUI_DB_ENV_FILE="+filepath.Join(t.TempDir(), "absent.env"),
	)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	child.Stderr = stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	panel := &v6b2aPanelChild{cmd: child, stdin: stdin, lines: bufio.NewReader(stdout), stderr: stderr}
	t.Cleanup(panel.cleanup)
	return panel
}

func v6b2aWriteLine(t *testing.T, w interface{ Write([]byte) (int, error) }, line string) {
	t.Helper()
	if _, err := w.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
}

func ensureRuntimeLockBusy(t *testing.T, dir string) {
	t.Helper()
	// Use the exported lock function in this parent process; the panel child is
	// a separate process holding the same kernel flock on dir's runtime lock.
	release, err := service.AcquireDatabaseRuntimeLock()
	if err == nil {
		release()
		t.Fatal("runtime lock was unexpectedly acquirable while panel child was running")
	}
	if err != service.ErrDatabaseRuntimeActive {
		t.Fatalf("runtime lock busy error = %v, want ErrDatabaseRuntimeActive", err)
	}
}

func TestV6B2aRealRunAppLifecycleAndCLIRestoreExclusion(t *testing.T) {
	targetDir := t.TempDir()
	envFile := filepath.Join(t.TempDir(), "absent.env")
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", envFile)
	t.Setenv("SUI_DB_FOLDER", targetDir)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	marker := &model.Client{Name: "before-panel", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := database.GetDB().Create(marker).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}

	panel := v6b2aStartPanelChild(t, targetDir)
	v6b2aWaitLine(t, panel.lines, "INIT")
	v6b2aWaitLine(t, panel.lines, "STARTED")
	ensureRuntimeLockBusy(t, targetDir)

	// Runtime maintenance backup still takes the independent maintenance lock
	// and succeeds while the panel runtime lock is held.
	backupPath := filepath.Join(t.TempDir(), "panel-runtime-backup.suibak")
	out, err := v6b2aRunCLIChild(t, "cli-backup", "", backupPath, targetDir)
	if err != nil {
		t.Fatalf("CLI backup while panel holds runtime lock failed: %v output=%s", err, out)
	}
	if !strings.Contains(out, "backup saved to "+backupPath) {
		t.Fatalf("CLI backup while panel running output = %s", out)
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("CLI backup file missing while panel running: %v", err)
	}
	// Maintenance lock is independently acquirable in this process while the
	// panel runtime lock remains held (no maintenance lock held for runtime).
	if err := service.WithDatabaseOperation(func() error { return nil }); err != nil {
		t.Fatalf("maintenance lock unavailable while panel runtime lock held: %v", err)
	}

	// Mutate live data so a successful restore is observable, then prove CLI
	// restore is blocked by the running panel's runtime lock without touching DB.
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.Client{}).Where("id = ?", marker.Id).Update("name", "after-panel").Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	out, err = v6b2aRunCLIChild(t, "cli-restore", backupPath, "", targetDir)
	if err == nil {
		t.Fatalf("CLI restore succeeded while runApp panel lock held: %s", out)
	}
	if !strings.Contains(out, "stop the running panel") || !strings.Contains(out, "offline restore") {
		t.Fatalf("CLI restore busy output lacks hint: %s", out)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	var named model.Client
	if err := database.GetDB().Where("id = ?", marker.Id).First(&named).Error; err != nil || named.Name != "after-panel" {
		t.Fatalf("blocked CLI restore modified DB: %+v err=%v", named, err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}

	// SIGHUP RestartApp gap keeps the runtime lock held.
	if err := panel.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	v6b2aWaitLine(t, panel.lines, "RESTART_ENTERED")
	v6b2aWaitLine(t, panel.lines, "LOCK_OK_RESTART")
	ensureRuntimeLockBusy(t, targetDir)
	v6b2aWriteLine(t, panel.stdin, "release-restart")
	v6b2aWaitLine(t, panel.lines, "RESTART_DONE")
	ensureRuntimeLockBusy(t, targetDir)

	// SIGTERM Stop path keeps the runtime lock until Stop returns and runApp exits.
	if err := panel.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	v6b2aWaitLine(t, panel.lines, "STOP_ENTERED")
	v6b2aWaitLine(t, panel.lines, "LOCK_OK_STOP")
	ensureRuntimeLockBusy(t, targetDir)
	v6b2aWriteLine(t, panel.stdin, "release-stop")
	v6b2aWaitLine(t, panel.lines, "STOP_DONE")
	if err := v6b2aWaitCmdExit(t, panel.cmd, 5*time.Second); err != nil {
		t.Fatalf("panel child exit failed: %v stderr=%s", err, panel.stderr.String())
	}
	panel.once.Do(func() {}) // mark waited process so Cleanup does not Wait again

	// After normal exit, the real CLI restore succeeds and restores marker data.
	out, err = v6b2aRunCLIChild(t, "cli-restore", backupPath, "", targetDir)
	if err != nil {
		t.Fatalf("CLI restore after panel exit failed: %v output=%s", err, out)
	}
	if !strings.Contains(out, "restore completed") || !strings.Contains(out, "safety backup:") {
		t.Fatalf("CLI restore after panel exit output = %s", out)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Where("id = ?", marker.Id).First(&named).Error; err != nil || named.Name != "before-panel" {
		t.Fatalf("CLI restore after panel exit did not restore marker: %+v err=%v", named, err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}

	// Abnormal panel exit releases the kernel lock; a real restore can run again.
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.Client{}).Where("id = ?", marker.Id).Update("name", "abnormal-after").Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	panel2 := v6b2aStartPanelChild(t, targetDir)
	v6b2aWaitLine(t, panel2.lines, "INIT")
	v6b2aWaitLine(t, panel2.lines, "STARTED")
	if err := panel2.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := v6b2aWaitCmdExit(t, panel2.cmd, 5*time.Second); err == nil {
		t.Fatal("killed panel child exited success unexpectedly")
	}
	panel2.once.Do(func() {})
	out, err = v6b2aRunCLIChild(t, "cli-restore", backupPath, "", targetDir)
	if err != nil {
		t.Fatalf("CLI restore after abnormal panel exit failed: %v output=%s", err, out)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Where("id = ?", marker.Id).First(&named).Error; err != nil || named.Name != "before-panel" {
		t.Fatalf("CLI restore after abnormal panel exit did not restore marker: %+v err=%v", named, err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
}
