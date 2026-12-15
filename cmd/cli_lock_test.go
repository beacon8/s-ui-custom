package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestCmdLockHelperProcess(t *testing.T) {
	mode := os.Getenv("SUI_CMD_LOCK_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "backup":
		if err := backupDb(os.Getenv("SUI_CMD_OUTPUT"), ""); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	case "dbmigrate":
		action := os.Getenv("SUI_CMD_MIGRATE_ACTION")
		args := []string{action,
			"--source-type", "sqlite", "--source", os.Getenv("SUI_CMD_SOURCE"),
			"--target-type", "sqlite", "--target", os.Getenv("SUI_CMD_TARGET"),
		}
		if action == "run" {
			args = append(args, "--confirm", os.Getenv("SUI_CMD_CONFIRM"))
		}
		os.Exit(runDBMigrateLocked(args, os.Stdout, os.Stderr))
	case "restore-wait":
		restoreDb(os.Getenv("SUI_CMD_INPUT"), false)
		os.Exit(0)
	case "restore-yes":
		restoreDb(os.Getenv("SUI_CMD_INPUT"), true)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func helperCommand(mode string, extraEnv ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestCmdLockHelperProcess$")
	cmd.Env = append(os.Environ(), "SUI_CMD_LOCK_HELPER="+mode)
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

func holdMaintenanceLock(t *testing.T) (release func()) {
	t.Helper()
	started := make(chan struct{})
	releaseCh := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- service.WithDatabaseOperation(func() error {
			close(started)
			<-releaseCh
			return nil
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for maintenance lock")
	}
	var once bool
	return func() {
		if once {
			return
		}
		once = true
		close(releaseCh)
		if err := <-done; err != nil {
			t.Fatalf("lock holder failed: %v", err)
		}
	}
}

func TestCLIBackupRespectsInterprocessLock(t *testing.T) {
	dir := setupSQLiteBackupEnv(t)
	out := filepath.Join(dir, "cli-lock.suibak")
	release := holdMaintenanceLock(t)
	defer release()

	cmd := helperCommand("backup", "SUI_CMD_OUTPUT="+out)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		t.Fatal("CLI backup succeeded while another process held the maintenance lock")
	}
	if !strings.Contains(stderr.String(), "another database operation is in progress") {
		t.Fatalf("CLI backup failure did not report busy: %v stderr=%s", err, stderr.String())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("busy CLI backup created output: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "s-ui.db")); !os.IsNotExist(err) {
		t.Fatalf("busy CLI backup initialized database before acquiring lock: %v", err)
	}

	release()
	cmd = helperCommand("backup", "SUI_CMD_OUTPUT="+out)
	stderr.Reset()
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("CLI backup failed after lock release: %v stderr=%s", err, stderr.String())
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("CLI backup output missing: %v", err)
	}
}

func TestCLIRestoreWaitsWithoutHoldingLockThenRestores(t *testing.T) {
	setupSQLiteBackupEnv(t)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Client{
		Name: "restore-wait-marker", Enable: true,
		Config:   []byte(`{}`),
		Inbounds: []byte(`[]`),
		Links:    []byte(`[]`),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	backupPath := filepath.Join(t.TempDir(), "restore-wait.suibak")
	if err := backupDb(backupPath, ""); err != nil {
		t.Fatalf("prepare backup: %v", err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Where("name = ?", "restore-wait-marker").Delete(&model.Client{}).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}

	release := holdMaintenanceLock(t)
	defer release()

	cmd := helperCommand("restore-wait", "SUI_CMD_INPUT="+backupPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	promptSeen := make(chan struct{}, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 256)
		seen := ""
		for {
			n, readErr := stdout.Read(buf)
			if n > 0 {
				seen += string(buf[:n])
				if strings.Contains(seen, "Restore this backup?") {
					select {
					case promptSeen <- struct{}{}:
					default:
					}
				}
			}
			if readErr != nil {
				return
			}
		}
	}()
	// The child must reach the confirmation prompt while the lock is still
	// held: waiting for a human is not an execution window.
	select {
	case <-promptSeen:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("restore prompt not reached while lock held; stderr=%s", stderr.String())
	}
	release()
	_, _ = io.WriteString(stdin, "y\n")
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("restore child failed: %v stderr=%s", err, stderr.String())
	}
	<-readerDone

	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := database.GetDB().Model(&model.Client{}).Where("name = ?", "restore-wait-marker").Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	if count != 1 {
		t.Fatalf("restore did not restore marker client: count=%d", count)
	}
}

func TestCLIDBMigrateRespectsInterprocessLock(t *testing.T) {
	srcDir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(srcDir, "absent.env"))
	t.Setenv("SUI_DB_FOLDER", srcDir)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if err := migration.MigrateDb(); err != nil {
		t.Fatal(err)
	}
	srcPath := config.GetDBPath()
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	activeDir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", activeDir)
	tgtPath := filepath.Join(t.TempDir(), "target.db")

	release := holdMaintenanceLock(t)
	defer release()
	cmd := helperCommand("dbmigrate",
		"SUI_CMD_MIGRATE_ACTION=preflight",
		"SUI_CMD_SOURCE="+srcPath,
		"SUI_CMD_TARGET="+tgtPath,
	)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	if err == nil {
		t.Fatal("CLI dbmigrate preflight succeeded while lock was held")
	}
	if !strings.Contains(errOut.String(), "another database operation is in progress") {
		t.Fatalf("CLI dbmigrate busy error missing: %v stderr=%s", err, errOut.String())
	}

	release()
	out.Reset()
	errOut.Reset()
	cmd = helperCommand("dbmigrate",
		"SUI_CMD_MIGRATE_ACTION=preflight",
		"SUI_CMD_SOURCE="+srcPath,
		"SUI_CMD_TARGET="+tgtPath,
	)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("CLI dbmigrate preflight failed after unlock: %v stderr=%s stdout=%s", err, errOut.String(), out.String())
	}
	var report struct {
		Valid        bool   `json:"valid"`
		ConfirmToken string `json:"confirmToken"`
	}
	preflightOut := out.String()
	if idx := strings.Index(preflightOut, "{"); idx >= 0 {
		preflightOut = preflightOut[idx:]
	}
	if err := json.Unmarshal([]byte(preflightOut), &report); err != nil || !report.Valid || report.ConfirmToken == "" {
		t.Fatalf("CLI dbmigrate preflight output invalid: %v stdout=%s", err, out.String())
	}

	release2 := holdMaintenanceLock(t)
	cmd = helperCommand("dbmigrate",
		"SUI_CMD_MIGRATE_ACTION=run",
		"SUI_CMD_SOURCE="+srcPath,
		"SUI_CMD_TARGET="+tgtPath,
		"SUI_CMD_CONFIRM="+report.ConfirmToken,
	)
	out.Reset()
	errOut.Reset()
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err == nil || !strings.Contains(errOut.String(), "another database operation is in progress") {
		t.Fatalf("CLI dbmigrate run not refused while locked: err=%v stderr=%s", err, errOut.String())
	}
	if _, err := os.Stat(tgtPath); !os.IsNotExist(err) {
		t.Fatalf("locked CLI dbmigrate created target: %v", err)
	}
	if _, err := os.Stat(filepath.Join(activeDir, "s-ui.db")); !os.IsNotExist(err) {
		t.Fatalf("locked CLI dbmigrate initialized active database before lock: %v", err)
	}
	release2()
	out.Reset()
	errOut.Reset()
	cmd = helperCommand("dbmigrate",
		"SUI_CMD_MIGRATE_ACTION=run",
		"SUI_CMD_SOURCE="+srcPath,
		"SUI_CMD_TARGET="+tgtPath,
		"SUI_CMD_CONFIRM="+report.ConfirmToken,
	)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("CLI dbmigrate run failed after unlock: %v stderr=%s stdout=%s", err, errOut.String(), out.String())
	}
	if _, err := os.Stat(tgtPath); err != nil {
		t.Fatalf("CLI dbmigrate target missing: %v", err)
	}
}
