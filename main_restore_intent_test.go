package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/cmd"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type v6b2b1IntentFakeApp struct{}

func (v6b2b1IntentFakeApp) Init() error {
	fmt.Println("INIT")
	return nil
}

func (v6b2b1IntentFakeApp) Start() error {
	fmt.Println("STARTED")
	os.Exit(0)
	return nil
}

func (v6b2b1IntentFakeApp) RestartApp(ctx context.Context) error { return nil }
func (v6b2b1IntentFakeApp) Stop(ctx context.Context) error       { return nil }

func TestV6B2b1MainHelperProcess(t *testing.T) {
	mode := os.Getenv("SUI_V6B2B1_MAIN_MODE")
	switch mode {
	case "":
		return
	case "pending-intent":
		newRuntimeApp = func() runtimeApplication { return v6b2b1IntentFakeApp{} }
		runApp()
	case "cli-commit-error":
		database.MigrationCommitFunc = func(tx *gorm.DB) error {
			if err := tx.Commit().Error; err != nil {
				return err
			}
			return errors.New("simulated lost commit response after real commit")
		}
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_MAIN_INPUT"), "-yes"}
		cmd.ParseCmd()
	case "cli-restore":
		os.Args = []string{"s-ui", "restore", "-input", os.Getenv("SUI_V6B2B1_MAIN_INPUT"), "-yes"}
		cmd.ParseCmd()
	default:
		os.Exit(2)
	}
}

func v6b2b1MainChildEnv(extra ...string) []string {
	base := make([]string, 0, len(os.Environ())+len(extra))
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "SUI_V6B2B1_") {
			continue
		}
		base = append(base, item)
	}
	return append(base, extra...)
}

func v6b2b1MainRunChild(t *testing.T, mode, input string) (string, error) {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestV6B2b1MainHelperProcess$")
	child.Env = v6b2b1MainChildEnv(
		"SUI_V6B2B1_MAIN_MODE="+mode,
		"SUI_V6B2B1_MAIN_INPUT="+input,
	)
	out, err := child.CombinedOutput()
	return string(out), err
}

func v6b2b1MainCloseDB(t *testing.T) {
	t.Helper()
	if db := database.GetDB(); db != nil {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
}

func TestRunAppBlocksPendingRestoreIntentBeforeInitDB(t *testing.T) {
	targetDir := t.TempDir()
	intentDir := filepath.Join(targetDir, ".s-ui-restore")
	if err := os.Mkdir(intentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	intentPath := filepath.Join(intentDir, "intent.json")
	payload := []byte(`{"version":1,"operation":"cli-restore","backupSha256":"` + strings.Repeat("a", 64) + `","createdAtUnix":1700000000}`)
	if err := os.WriteFile(intentPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(t.TempDir(), "absent.env")
	child := exec.Command(os.Args[0], "-test.run=^TestV6B2b1MainHelperProcess$")
	baseEnv := make([]string, 0, len(os.Environ())+5)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "SUI_V6B2B1_") || strings.HasPrefix(item, "SUI_DB_") {
			continue
		}
		baseEnv = append(baseEnv, item)
	}
	child.Env = append(baseEnv,
		"SUI_V6B2B1_MAIN_MODE=pending-intent",
		"SUI_DB_FOLDER="+targetDir,
		"SUI_DB_TYPE=",
		"SUI_DB_DSN=",
		"SUI_DB_ENV_FILE="+envFile,
	)
	out, err := child.CombinedOutput()
	if err == nil {
		t.Fatalf("runApp started despite pending restore intent: %s", out)
	}
	if bytes.Contains(out, []byte("INIT")) || bytes.Contains(out, []byte("STARTED")) {
		t.Fatalf("runApp reached application Init/Start despite pending intent: %s", out)
	}
	if !strings.Contains(string(out), "intent") || !strings.Contains(string(out), "manual verification") {
		t.Fatalf("runApp pending intent output lacks guidance: %s", out)
	}
	if _, err := os.Stat(filepath.Join(targetDir, "s-ui.db")); !os.IsNotExist(err) {
		t.Fatalf("runApp initialized database before blocking on pending intent: %v", err)
	}
	got, err := os.ReadFile(intentPath)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("pending intent file was modified by runApp: %q err=%v", got, err)
	}
}

func TestV6B2b1RealCLICommitErrorBlocksRunAppAndRetryBeforeInitDB(t *testing.T) {
	folder := t.TempDir()
	envFile := filepath.Join(t.TempDir(), "absent.env")
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", envFile)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	client := &model.Client{
		Name: "main-before-marker", Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatal(err)
	}
	markerID := client.Id
	backupPath := filepath.Join(t.TempDir(), "main-commit-error.suibak")
	f, err := os.OpenFile(backupPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.BuildBackup(f, ""); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.Client{}).Where("id = ?", markerID).Update("name", "main-after-marker").Error; err != nil {
		t.Fatal(err)
	}
	v6b2b1MainCloseDB(t)

	out, err := v6b2b1MainRunChild(t, "cli-commit-error", backupPath)
	if err == nil {
		t.Fatalf("real CLI commit-error exited success: %s", out)
	}
	if !strings.Contains(out, "uncertain") || !strings.Contains(out, "do not retry") || !strings.Contains(out, "safety backup:") {
		t.Fatalf("real CLI commit-error output lacks uncertain guidance: %s", out)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	var marker model.Client
	err = database.GetDB().Where("id = ?", markerID).First(&marker).Error
	if err != nil || marker.Name != "main-before-marker" {
		t.Fatalf("real CLI commit-error did not commit backup restore: %+v err=%v", marker, err)
	}
	if err := database.GetDB().Model(&model.Client{}).Where("id = ?", markerID).Update("name", "main-between-retry-marker").Error; err != nil {
		t.Fatal(err)
	}
	v6b2b1MainCloseDB(t)

	intentPath := filepath.Join(folder, ".s-ui-restore", "intent.json")
	intentBefore, err := os.ReadFile(intentPath)
	if err != nil {
		t.Fatalf("real CLI commit-error did not leave intent: %v", err)
	}
	preRestoreBefore, _ := filepath.Glob(filepath.Join(folder, "pre-restore-*.suibak"))

	// Reopening the real runApp entry must block after the runtime lock and
	// before app.Init/InitDB; no fake app Init/Start output may appear.
	appOut, err := v6b2b1MainRunChild(t, "pending-intent", "")
	if err == nil {
		t.Fatalf("runApp started despite intent left by real CLI: %s", appOut)
	}
	if strings.Contains(appOut, "INIT") || strings.Contains(appOut, "STARTED") {
		t.Fatalf("runApp reached app Init/Start despite real CLI intent: %s", appOut)
	}
	if !strings.Contains(appOut, "intent") || !strings.Contains(appOut, "manual verification") {
		t.Fatalf("runApp blocked output lacks intent guidance: %s", appOut)
	}

	// Repeating the authenticated CLI restore must also block before InitDB and
	// must not write the DB again or create another safety backup.
	retryOut, err := v6b2b1MainRunChild(t, "cli-restore", backupPath)
	if err == nil {
		t.Fatalf("repeated CLI restore succeeded after real commit-error: %s", retryOut)
	}
	if !strings.Contains(retryOut, "intent") || !strings.Contains(retryOut, "manual verification") {
		t.Fatalf("repeated CLI restore output lacks intent guidance: %s", retryOut)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	err = database.GetDB().Where("id = ?", markerID).First(&marker).Error
	v6b2b1MainCloseDB(t)
	if err != nil || marker.Name != "main-between-retry-marker" {
		t.Fatalf("repeated CLI restore wrote database after intent: %+v err=%v", marker, err)
	}
	intentAfter, err := os.ReadFile(intentPath)
	if err != nil || !bytes.Equal(intentBefore, intentAfter) {
		t.Fatalf("repeated CLI restore modified intent: %q err=%v", intentAfter, err)
	}
	preRestoreAfter, _ := filepath.Glob(filepath.Join(folder, "pre-restore-*.suibak"))
	if len(preRestoreAfter) != len(preRestoreBefore) {
		t.Fatalf("repeated CLI restore created new safety backups: %d -> %d", len(preRestoreBefore), len(preRestoreAfter))
	}
	if _, err := os.Stat(filepath.Join(folder, ".s-ui-locks", ".runtime-offline.lock")); err != nil {
		t.Fatalf("runApp pending block did not acquire/release runtime lock path: %v", err)
	}
}
