package database

import (
	"reflect"
	"testing"
)

func TestCloneBackupManifestPreservesNilAndEmptySlices(t *testing.T) {
	if cloneBackupManifestForRestore(nil) != nil {
		t.Fatal("nil manifest did not stay nil")
	}
	for _, tc := range []struct {
		name     string
		excluded []string
		tables   []BackupTableInfo
	}{
		{name: "nil-both", excluded: nil, tables: nil},
		{name: "empty-both", excluded: []string{}, tables: []BackupTableInfo{}},
		{name: "nonempty-both", excluded: []string{"stats"}, tables: []BackupTableInfo{{Name: "clients", Rows: 1}}},
		{name: "nil-excluded-empty-tables", excluded: nil, tables: []BackupTableInfo{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := &BackupManifest{
				Format: "suibak", FormatVersion: 1, SchemaVersion: "1.9.0", DBType: "sqlite",
				CreatedAt: "2026-01-01T00:00:00Z", Excluded: tc.excluded, Tables: tc.tables,
				PayloadSHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", PayloadBytes: 12,
			}
			cloned := cloneBackupManifestForRestore(input)
			if cloned == nil {
				t.Fatal("non-nil manifest was lost")
			}
			if (cloned.Excluded == nil) != (tc.excluded == nil) {
				t.Fatalf("Excluded nilness changed: in=%#v out=%#v", tc.excluded, cloned.Excluded)
			}
			if (cloned.Tables == nil) != (tc.tables == nil) {
				t.Fatalf("Tables nilness changed: in=%#v out=%#v", tc.tables, cloned.Tables)
			}
			if !reflect.DeepEqual(cloned, input) {
				t.Fatalf("clone differs from input: %#v vs %#v", cloned, input)
			}
			if len(cloned.Excluded) > 0 {
				cloned.Excluded[0] = "mutated"
				if input.Excluded[0] != "stats" {
					t.Fatal("clone shares Excluded backing array with input")
				}
			}
			if len(cloned.Tables) > 0 {
				cloned.Tables[0].Rows = 999
				if input.Tables[0].Rows == 999 {
					t.Fatal("clone shares Tables backing array with input")
				}
			}
		})
	}
}
