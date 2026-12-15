package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
)

func TestDBMigrateCLIPreflightConfirmAndReplay(t *testing.T) {
	srcDir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", srcDir)
	srcPath := config.GetDBPath()
	if err := database.InitDB(srcPath); err != nil {
		t.Fatalf("source InitDB: %v", err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	if err := migration.MigrateDb(); err != nil {
		t.Fatalf("source migrate: %v", err)
	}
	tgtDir := t.TempDir()
	tgtPath := filepath.Join(tgtDir, "migrated.db")
	// Keep the configured app DB away from the target so active-target guard
	// does not reject the test target.
	t.Setenv("SUI_DB_FOLDER", t.TempDir())

	var out, errOut bytes.Buffer
	args := []string{"preflight", "--source-type", "sqlite", "--source", srcPath, "--target-type", "sqlite", "--target", tgtPath}
	if code := runDBMigrate(args, &out, &errOut); code != 0 {
		t.Fatalf("preflight code=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}
	var report struct {
		Valid        bool   `json:"valid"`
		ConfirmToken string `json:"confirmToken"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("parse preflight json: %v\n%s", err, out.String())
	}
	if !report.Valid || report.ConfirmToken == "" {
		t.Fatalf("preflight report = %+v", report)
	}
	runArgs := append(append([]string{}, args[1:]...), "--confirm", report.ConfirmToken)
	out.Reset()
	errOut.Reset()
	if code := runDBMigrate(append([]string{"run"}, runArgs...), &out, &errOut); code != 0 {
		t.Fatalf("run code=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}
	if _, err := os.Stat(tgtPath); err != nil {
		t.Fatalf("target missing after CLI run: %v", err)
	}
	var result struct {
		Verified bool `json:"verified"`
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil || !result.Verified {
		t.Fatalf("run result invalid: %v\n%s", err, out.String())
	}
	// Replaying the same token must fail.
	out.Reset()
	errOut.Reset()
	if code := runDBMigrate(append([]string{"run"}, runArgs...), &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "consumed") {
		t.Fatalf("replayed token accepted: code=%d stderr=%s", code, errOut.String())
	}
	// JSON output failures must propagate as a non-zero exit.
	errOut.Reset()
	if code := runDBMigrate([]string{"preflight", "--source-type", "sqlite", "--source", srcPath, "--target-type", "sqlite", "--target", filepath.Join(tgtDir, "other.db")}, failingWriter{}, &errOut); code == 0 || !strings.Contains(errOut.String(), "JSON output failed") {
		t.Fatalf("JSON encode failure not propagated: code=%d stderr=%s", code, errOut.String())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("sink failed") }

func TestDBMigrateCLICrossProcessState(t *testing.T) {
	srcDir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	t.Setenv("SUI_DB_FOLDER", srcDir)
	srcPath := config.GetDBPath()
	if err := database.InitDB(srcPath); err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := database.GetDB().DB(); err == nil {
		_ = sqlDB.Close()
	}
	if err := migration.MigrateDb(); err != nil {
		t.Fatal(err)
	}
	_, tgtPath := func() (string, string) {
		d := t.TempDir()
		return d, filepath.Join(d, "migrated.db")
	}()
	stateDir := t.TempDir()
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	activeDir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", activeDir)
	srcHashBefore, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	args := []string{"preflight", "--source-type", "sqlite", "--source", srcPath, "--target-type", "sqlite", "--target", tgtPath, "--state-dir", stateDir}
	if code := runDBMigrate(args, &out, &errOut); code != 0 {
		t.Fatalf("preflight code=%d stderr=%s", code, errOut.String())
	}
	var report struct {
		Valid        bool   `json:"valid"`
		ConfirmToken string `json:"confirmToken"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || !report.Valid || report.ConfirmToken == "" {
		t.Fatalf("preflight report invalid: %v %s", err, out.String())
	}
	runInChild := func() ([]byte, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDBMigrateCLIHelperProcess$")
		cmd.Env = append(os.Environ(),
			"GO_WANT_DBMIGRATE_HELPER=1",
			"DBMIGRATE_SOURCE="+srcPath,
			"DBMIGRATE_TARGET="+tgtPath,
			"DBMIGRATE_STATE_DIR="+stateDir,
			"DBMIGRATE_CONFIRM="+report.ConfirmToken,
			"SUI_DB_TYPE=",
			"SUI_DB_DSN=",
			"SUI_DB_FOLDER="+activeDir,
			"SUI_DB_ENV_FILE="+filepath.Join(t.TempDir(), "missing.env"),
		)
		return cmd.CombinedOutput()
	}
	if childOut, err := runInChild(); err != nil {
		t.Fatalf("child run failed: %v\n%s", err, childOut)
	}
	if _, err := os.Stat(tgtPath); err != nil {
		t.Fatalf("target missing after child process run: %v", err)
	}
	// A second process replaying the consumed token must fail.
	childOut, err := runInChild()
	if err == nil || !strings.Contains(string(childOut), "consumed") {
		t.Fatalf("cross-process replay accepted: err=%v out=%s", err, childOut)
	}
	srcHashAfter, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(srcHashBefore, srcHashAfter) {
		t.Fatal("cross-process migration modified source")
	}
}

func TestDBMigrateCLIHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DBMIGRATE_HELPER") != "1" {
		return
	}
	args := []string{
		"run",
		"--source-type", "sqlite", "--source", os.Getenv("DBMIGRATE_SOURCE"),
		"--target-type", "sqlite", "--target", os.Getenv("DBMIGRATE_TARGET"),
		"--state-dir", os.Getenv("DBMIGRATE_STATE_DIR"),
		"--confirm", os.Getenv("DBMIGRATE_CONFIRM"),
	}
	code := runDBMigrate(args, os.Stdout, os.Stderr)
	os.Exit(code)
}
