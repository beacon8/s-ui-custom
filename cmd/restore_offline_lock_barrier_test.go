package cmd

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestV6B2aRestoreBarrierHelperProcess(t *testing.T) {
	if os.Getenv("SUI_V6B2A_BARRIER_HELPER") != "1" {
		return
	}
	beforeRestoreExecutionHook = func() {
		fmt.Println("LOCKS_HELD")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	}
	restoreDb(os.Getenv("SUI_V6B2A_BARRIER_INPUT"), true)
}

func v6b2aWaitBarrierLine(t *testing.T, reader *bufio.Reader, want string, timeout time.Duration) string {
	t.Helper()
	deadline := time.After(timeout)
	linesCh := make(chan string)
	go func() {
		for {
			line, err := reader.ReadString('\n')
			if line != "" {
				select {
				case linesCh <- strings.TrimSpace(line):
				case <-time.After(5 * time.Second):
					return
				}
			}
			if err != nil {
				close(linesCh)
				return
			}
		}
	}()
	var seen []string
	for {
		select {
		case line, ok := <-linesCh:
			if !ok {
				t.Fatalf("CLI stdout closed before %q; saw=%v", want, seen)
			}
			seen = append(seen, line)
			if line == want {
				return line
			}
		case <-deadline:
			t.Fatalf("timed out waiting for CLI barrier line %q; saw=%v", want, seen)
			return ""
		}
	}
}

func TestV6B2aCLIRestoreHoldsBothLocksBeforeInitDBBarrier(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "barrier-restore-marker")
	targetDir := setupRestoreTargetEnv(t)

	child := exec.Command(os.Args[0], "-test.run=^TestV6B2aRestoreBarrierHelperProcess$")
	child.Env = append(os.Environ(),
		"SUI_V6B2A_BARRIER_HELPER=1",
		"SUI_V6B2A_BARRIER_INPUT="+backupPath,
	)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	child.Stderr = &stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = stdin.Close()
			if child.Process != nil {
				_ = child.Process.Kill()
			}
			_ = child.Wait()
		}
	})
	reader := bufio.NewReader(stdout)
	v6b2aWaitBarrierLine(t, reader, "LOCKS_HELD", 5*time.Second)
	// Barrier is after acquiring offline + maintenance locks and before revalidate/InitDB.
	for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
		if _, statErr := os.Stat(filepath.Join(targetDir, name)); !os.IsNotExist(statErr) {
			t.Fatalf("CLI created %s before InitDB barrier: %v", name, statErr)
		}
	}
	if release, err := service.AcquireDatabaseRuntimeLock(); err == nil {
		release()
		t.Fatal("runtime/offline lock was not held by confirmed CLI restore at InitDB barrier")
	} else if !errors.Is(err, service.ErrDatabaseRuntimeActive) {
		t.Fatalf("runtime/offline lock busy error = %v", err)
	}
	if err := service.WithDatabaseOperation(func() error { return nil }); !errors.Is(err, service.ErrDatabaseOperationInProgress) {
		t.Fatalf("maintenance lock not held by confirmed CLI restore at barrier: %v", err)
	}
	_, _ = stdin.Write([]byte("release\n"))
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	var waitErr error
	select {
	case waitErr = <-done:
		waited = true
	case <-time.After(5 * time.Second):
		t.Fatal("CLI restore did not finish after barrier release")
	}
	if waitErr != nil {
		t.Fatalf("CLI restore at barrier failed: %v stderr=%s", waitErr, stderr.String())
	}
	// Lock released after restore; target DB restored.
	release, err := service.AcquireDatabaseRuntimeLock()
	if err != nil {
		t.Fatalf("runtime/offline lock not released after CLI restore: %v", err)
	}
	release()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	var restored model.Client
	if err := database.GetDB().Where("name = ?", "barrier-restore-marker").First(&restored).Error; err != nil {
		t.Fatalf("CLI restore after barrier did not restore marker: %v", err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func TestV6B2aCLIRestoreMaintenanceBusyReleasesOfflineLock(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "maintenance-busy-marker")
	targetDir := setupRestoreTargetEnv(t)
	releaseMaintenance := holdMaintenanceLock(t)
	defer releaseMaintenance()
	cmd := helperCommand("restore-yes", "SUI_CMD_INPUT="+backupPath)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("CLI restore succeeded while maintenance lock held: %s", out)
	}
	if !strings.Contains(string(out), "another database operation is in progress") {
		t.Fatalf("CLI maintenance busy output = %s", out)
	}
	for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
		if _, statErr := os.Stat(filepath.Join(targetDir, name)); !os.IsNotExist(statErr) {
			t.Fatalf("maintenance-busy CLI restore created %s: %v", name, statErr)
		}
	}
	releaseMaintenance()
	// Maintenance-busy exit must not leave this invocation's offline lock held.
	releaseOffline, err := service.AcquireDatabaseOfflineRestoreLock()
	if err != nil {
		t.Fatalf("offline lock leaked after maintenance busy: %v", err)
	}
	releaseOffline()
}
