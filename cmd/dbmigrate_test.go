package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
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
	if code := runDBMigrate(append([]string{"run"}, runArgs...), &out, &errOut); code == 0 || !strings.Contains(errOut.String(), "changed after preflight") {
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
