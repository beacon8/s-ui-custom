package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFreshStatusExitCodes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))

	// Fresh SQLite (no file) => 0 without creating anything.
	if code, err := freshStatus(); err != nil || code != 0 {
		t.Fatalf("fresh sqlite = %d, %v", code, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "s-ui.db")); !os.IsNotExist(err) {
		t.Fatalf("probe created sqlite file: %v", err)
	}

	// Existing SQLite file => 1.
	if err := os.WriteFile(filepath.Join(dir, "s-ui.db"), []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, err := freshStatus(); err != nil || code != 1 {
		t.Fatalf("existing sqlite = %d, %v", code, err)
	}

	// Readable config with postgres but no DSN => connection/config error => 2.
	pgEnv := filepath.Join(dir, "pg.env")
	if err := os.WriteFile(pgEnv, []byte("SUI_DB_TYPE=postgres\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUI_DB_ENV_FILE", pgEnv)
	if code, err := freshStatus(); err == nil || code != 2 {
		t.Fatalf("postgres missing dsn = %d, %v", code, err)
	}

	// Unreadable config file (directory) must not fall back to SQLite even
	// when a placeholder s-ui.db exists.
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir())
	if code, err := freshStatus(); err == nil || code != 2 {
		t.Fatalf("unreadable config = %d, %v", code, err)
	}
}
