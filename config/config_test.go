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
	if got := GetDBDSN(); got != "postgres://u:p@127.0.0.1:5432/db?sslmode=require" {
		t.Fatalf("GetDBDSN from file = %q", got)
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
