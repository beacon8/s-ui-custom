package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func createRestoreTestBackup(t *testing.T, marker string) string {
	t.Helper()
	dir := setupSQLiteBackupEnv(t)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	client := &model.Client{
		Name: marker, Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 7, TotalDown: 9}).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	_ = dir
	out := filepath.Join(t.TempDir(), marker+".suibak")
	if err := backupDb(out, ""); err != nil {
		t.Fatalf("create backup %s: %v", marker, err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	return out
}

func setupRestoreTargetEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
	t.Setenv("SUI_DB_FOLDER", dir)
	return dir
}

func fileTreeDigest(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for _, entry := range entries {
		name := entry.Name()
		if name == ".s-ui-locks" || strings.HasPrefix(name, "pre-restore-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(h, "%s:%d:", name, len(data))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func waitRestorePrompt(t *testing.T, stdout io.Reader) (chan struct{}, chan string) {
	t.Helper()
	prompt := make(chan struct{}, 1)
	done := make(chan string, 1)
	go func() {
		buf := make([]byte, 256)
		seen := ""
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				seen += string(buf[:n])
				if strings.Contains(seen, "Restore this backup?") {
					select {
					case prompt <- struct{}{}:
					default:
					}
				}
			}
			if err != nil {
				done <- seen
				return
			}
		}
	}()
	return prompt, done
}

func TestCLIRestoreBusyDoesNotInitializeOrModifyDatabase(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "busy-restore-marker")

	t.Run("busy does not create database files", func(t *testing.T) {
		dir := setupRestoreTargetEnv(t)
		release := holdMaintenanceLock(t)
		defer release()
		cmd := helperCommand("restore-yes", "SUI_CMD_INPUT="+backupPath)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("restore succeeded while lock held: %s", out)
		}
		if !strings.Contains(string(out), "another database operation is in progress") {
			t.Fatalf("busy restore output = %s", out)
		}
		for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
			if _, statErr := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(statErr) {
				t.Fatalf("busy restore created %s: %v", name, statErr)
			}
		}
	})

	t.Run("busy does not migrate empty sqlite file", func(t *testing.T) {
		dir := setupRestoreTargetEnv(t)
		dbPath := config.GetDBPath()
		if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		before := fileTreeDigest(t, dir)
		release := holdMaintenanceLock(t)
		defer release()
		cmd := helperCommand("restore-yes", "SUI_CMD_INPUT="+backupPath)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "another database operation is in progress") {
			t.Fatalf("busy restore on empty file err=%v out=%s", err, out)
		}
		info, statErr := os.Stat(dbPath)
		if statErr != nil || info.Size() != 0 {
			t.Fatalf("busy restore migrated/opened database: size=%d err=%v", info.Size(), statErr)
		}
		if after := fileTreeDigest(t, dir); after != before {
			t.Fatalf("busy restore changed target directory: %s -> %s", before, after)
		}
	})

	t.Run("busy leaves existing data unchanged", func(t *testing.T) {
		dir := setupRestoreTargetEnv(t)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		client := &model.Client{Name: "keep-me", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := database.GetDB().Create(client).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 5}).Error; err != nil {
			t.Fatal(err)
		}
		if sqlDB, err := database.GetDB().DB(); err == nil {
			_ = sqlDB.Close()
		}
		before := fileTreeDigest(t, dir)
		release := holdMaintenanceLock(t)
		defer release()
		cmd := helperCommand("restore-yes", "SUI_CMD_INPUT="+backupPath)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "another database operation is in progress") {
			t.Fatalf("busy restore on existing db err=%v out=%s", err, out)
		}
		if after := fileTreeDigest(t, dir); after != before {
			t.Fatalf("busy restore changed existing database: %s -> %s", before, after)
		}
	})
}

func TestCLIRestoreRejectsFileChangedDuringConfirmation(t *testing.T) {
	backupA := createRestoreTestBackup(t, "backup-A")
	backupB := createRestoreTestBackup(t, "backup-B")
	sizeB, err := os.Stat(backupB)
	if err != nil || sizeB.Size() == 0 {
		t.Fatalf("backup B missing: %v", err)
	}

	targetDir := setupRestoreTargetEnv(t)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	client := &model.Client{Name: "current-data", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 11}).Error; err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	before := fileTreeDigest(t, targetDir)

	cmd := helperCommand("restore-wait", "SUI_CMD_INPUT="+backupA)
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
	prompt, readerDone := waitRestorePrompt(t, stdout)
	select {
	case <-prompt:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("restore prompt not reached; stderr=%s", stderr.String())
	}
	// Replace the previewed file with a different valid backup during the
	// interactive wait; confirmation must not restore unconfirmed bytes.
	replacement, err := os.ReadFile(backupB)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupA, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(stdin, "y\n")
	_ = stdin.Close()
	waitErr := cmd.Wait()
	stdoutText := <-readerDone
	if waitErr == nil {
		t.Fatal("restore accepted a file changed after confirmation")
	}
	if !strings.Contains(stdoutText+stderr.String(), "changed") {
		t.Fatalf("changed-file failure not reported: stdout=%s stderr=%s", stdoutText, stderr.String())
	}
	if after := fileTreeDigest(t, targetDir); after != before {
		t.Fatalf("rejected restore changed target database: %s -> %s", before, after)
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "pre-restore-") {
			t.Fatalf("rejected restore created safety backup: %s", entry.Name())
		}
	}
	// Target still contains the original record.
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	var keep int64
	database.GetDB().Model(&model.Client{}).Where("name = ?", "current-data").Count(&keep)
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	if keep != 1 {
		t.Fatalf("target data changed after rejected restore: current-data count=%d", keep)
	}
}

func TestCLIRestoreCancelDoesNotInitializeDatabase(t *testing.T) {
	backupPath := createRestoreTestBackup(t, "cancel-restore-marker")
	t.Run("cancel with absent database creates nothing", func(t *testing.T) {
		dir := setupRestoreTargetEnv(t)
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
		prompt, readerDone := waitRestorePrompt(t, stdout)
		select {
		case <-prompt:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatalf("restore prompt not reached; stderr=%s", stderr.String())
		}
		_, _ = io.WriteString(stdin, "n\n")
		_ = stdin.Close()
		waitErr := cmd.Wait()
		stdoutText := <-readerDone
		if waitErr != nil {
			t.Fatalf("cancelled restore exited non-zero: %v stdout=%s stderr=%s", waitErr, stdoutText, stderr.String())
		}
		if !strings.Contains(stdoutText, "cancelled") {
			t.Fatalf("cancelled restore output = %s", stdoutText)
		}
		for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
			if _, statErr := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(statErr) {
				t.Fatalf("cancelled restore created %s: %v", name, statErr)
			}
		}
	})

	t.Run("cancel leaves existing database unchanged", func(t *testing.T) {
		dir := setupRestoreTargetEnv(t)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		client := &model.Client{Name: "cancel-keep", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := database.GetDB().Create(client).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 3}).Error; err != nil {
			t.Fatal(err)
		}
		if sqlDB, err := database.GetDB().DB(); err == nil {
			_ = sqlDB.Close()
		}
		before := fileTreeDigest(t, dir)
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
		prompt, readerDone := waitRestorePrompt(t, stdout)
		select {
		case <-prompt:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatalf("restore prompt not reached; stderr=%s", stderr.String())
		}
		_, _ = io.WriteString(stdin, "n\n")
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			<-readerDone
			t.Fatalf("cancelled restore failed: %v stderr=%s", err, stderr.String())
		}
		<-readerDone
		if after := fileTreeDigest(t, dir); after != before {
			t.Fatalf("cancelled restore changed database: %s -> %s", before, after)
		}
	})
}
