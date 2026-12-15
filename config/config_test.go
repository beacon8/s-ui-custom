package config

import "testing"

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
