package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupSQLiteBackupEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
	t.Setenv("SUI_DB_FOLDER", dir)
	return dir
}

func assertNoBackupTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".s-ui-backup-") {
			t.Fatalf("backup left temporary file behind: %s", entry.Name())
		}
	}
}

func TestBackupDbErrorsAndSuccess(t *testing.T) {
	t.Run("missing output", func(t *testing.T) {
		setupSQLiteBackupEnv(t)
		if err := backupDb("", ""); err == nil {
			t.Fatal("missing -output accepted")
		}
	})

	t.Run("config error keeps existing output", func(t *testing.T) {
		dir := setupSQLiteBackupEnv(t)
		t.Setenv("SUI_DB_TYPE", "postgres") // no DSN in env or missing env file
		out := filepath.Join(dir, "existing.suibak")
		sentinel := []byte("keep-me")
		if err := os.WriteFile(out, sentinel, 0o600); err != nil {
			t.Fatal(err)
		}
		err := backupDb(out, "")
		if err == nil || !strings.Contains(err.Error(), "SUI_DB_DSN") {
			t.Fatalf("config error not reported: %v", err)
		}
		data, err := os.ReadFile(out)
		if err != nil || !bytes.Equal(data, sentinel) {
			t.Fatalf("existing output overwritten on failure: %q, %v", data, err)
		}
		assertNoBackupTemps(t, dir)
	})

	t.Run("unreadable config fails", func(t *testing.T) {
		dir := setupSQLiteBackupEnv(t)
		t.Setenv("SUI_DB_ENV_FILE", t.TempDir())
		out := filepath.Join(dir, "b.suibak")
		if err := backupDb(out, ""); err == nil {
			t.Fatal("unreadable config accepted")
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("output created on config failure: %v", err)
		}
	})

	t.Run("output path error", func(t *testing.T) {
		dir := setupSQLiteBackupEnv(t)
		out := filepath.Join(dir, "missing-dir", "b.suibak")
		if err := backupDb(out, ""); err == nil {
			t.Fatal("unwritable output path accepted")
		}
	})

	t.Run("success writes 0600 suibak", func(t *testing.T) {
		dir := setupSQLiteBackupEnv(t)
		out := filepath.Join(dir, "b.suibak")
		if err := os.WriteFile(out, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := backupDb(out, "stats,changes"); err != nil {
			t.Fatalf("backupDb: %v", err)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(data, []byte("SUIBAK1\n")) {
			t.Fatalf("backup does not start with SUIBAK1 header: %q", data[:min(len(data), 20)])
		}
		info, err := os.Stat(out)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("backup mode = %o, want 0600", info.Mode().Perm())
		}
		assertNoBackupTemps(t, dir)
	})
}
