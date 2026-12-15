package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGetDBType(t *testing.T) {
	cases := []struct {
		env     string
		want    string
		wantErr bool
	}{
		{"", DBSQLite, false},
		{"sqlite", DBSQLite, false},
		{"SQLite", DBSQLite, false},
		{"postgres", DBPostgres, false},
		{"postgresql", "", true},
		{"mysql", "", true},
	}
	for _, c := range cases {
		t.Setenv("SUI_DB_TYPE", c.env)
		got, err := GetDBType()
		if c.wantErr {
			if err == nil {
				t.Errorf("SUI_DB_TYPE=%q: expected error, got %q", c.env, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("SUI_DB_TYPE=%q: %v", c.env, err)
			continue
		}
		if got != c.want {
			t.Errorf("SUI_DB_TYPE=%q: got %q, want %q", c.env, got, c.want)
		}
	}
}

func TestDBSettingFromEnvFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "database.env")
	if err := os.WriteFile(path, []byte("# comment\nSUI_DB_TYPE=postgres\nSUI_DB_DSN=postgres://u:p@127.0.0.1:5432/db?sslmode=require\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUI_DB_ENV_FILE", path)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")

	dbType, err := GetDBType()
	if err != nil || dbType != DBPostgres {
		t.Fatalf("GetDBType from file = %q, %v", dbType, err)
	}
	if got, err := GetDBDSN(); err != nil || got != "postgres://u:p@127.0.0.1:5432/db?sslmode=require" {
		t.Fatalf("GetDBDSN from file = %q, %v", got, err)
	}

	// An explicit environment variable overrides the file.
	t.Setenv("SUI_DB_TYPE", "sqlite")
	if dbType, err := GetDBType(); err != nil || dbType != DBSQLite {
		t.Fatalf("GetDBType env override = %q, %v", dbType, err)
	}

	// Missing file behaves like an unset variable (SQLite default).
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
	t.Setenv("SUI_DB_TYPE", "")
	if dbType, err := GetDBType(); err != nil || dbType != DBSQLite {
		t.Fatalf("GetDBType missing file = %q, %v", dbType, err)
	}
}

func TestDBConfigReadErrorsArePropagated(t *testing.T) {
	dir := t.TempDir()
	// A directory is unreadable as a file even when tests run as root.
	t.Setenv("SUI_DB_ENV_FILE", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	if _, err := GetDBType(); err == nil {
		t.Fatal("GetDBType swallowed a configuration read error")
	}
	if _, err := GetDBDSN(); err == nil {
		t.Fatal("GetDBDSN swallowed a configuration read error")
	}

	// Explicit environment wins even when the file is unreadable.
	t.Setenv("SUI_DB_TYPE", DBPostgres)
	t.Setenv("SUI_DB_DSN", "postgres://u:p@127.0.0.1:5432/db?sslmode=disable")
	if dbType, err := GetDBType(); err != nil || dbType != DBPostgres {
		t.Fatalf("explicit env type = %q, %v", dbType, err)
	}
	if dsn, err := GetDBDSN(); err != nil || dsn == "" {
		t.Fatalf("explicit env dsn = %q, %v", dsn, err)
	}

	if os.Geteuid() != 0 {
		path := filepath.Join(dir, "unreadable.env")
		if err := os.WriteFile(path, []byte("SUI_DB_TYPE=postgres\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SUI_DB_ENV_FILE", path)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		if _, err := GetDBType(); err == nil {
			t.Fatal("GetDBType ignored an unreadable file (chmod 000)")
		}
	}
}

func TestDBConfigFileCaseQuotesAndExplicitOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "database.env")
	if err := os.WriteFile(path, []byte("SUI_DB_TYPE = \"Postgres\"\nSUI_DB_DSN='postgres://u:p@h:5432/db'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUI_DB_ENV_FILE", path)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	if dbType, err := GetDBType(); err != nil || dbType != DBPostgres {
		t.Fatalf("file type = %q, %v", dbType, err)
	}
	if dsn, err := GetDBDSN(); err != nil || dsn != "postgres://u:p@h:5432/db" {
		t.Fatalf("file dsn = %q, %v", dsn, err)
	}
	t.Setenv("SUI_DB_TYPE", DBSQLite)
	if dbType, err := GetDBType(); err != nil || dbType != DBSQLite {
		t.Fatalf("explicit override = %q, %v", dbType, err)
	}
}
