package database_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func seedConfirmedRestoreTarget(t *testing.T, db *gorm.DB) (markerID uint, staleKey string) {
	t.Helper()
	marker := &model.Client{
		Name: "confirmed-target-marker", Enable: true, Remark: "target-keep",
		Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(marker).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: marker.Id, TotalUp: 13}).Error; err != nil {
		t.Fatal(err)
	}
	staleKey = "confirmed-stale-idem"
	if err := db.Create(&model.ClientIdempotency{
		ActorId: 1, IdemKey: staleKey, RequestHash: "hash", Kind: "batch", Result: `{"clientId":99}`,
	}).Error; err != nil {
		t.Fatal(err)
	}
	return marker.Id, staleKey
}

func assertConfirmedRestoreTargetUnchanged(t *testing.T, db *gorm.DB, markerID uint, staleKey string, safetyBefore int) {
	t.Helper()
	var marker model.Client
	if err := db.Where("id = ?", markerID).First(&marker).Error; err != nil || marker.Name != "confirmed-target-marker" || marker.Remark != "target-keep" {
		t.Fatalf("target changed after rejected confirmed restore: marker=%+v err=%v", marker, err)
	}
	var stale int64
	db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", staleKey).Count(&stale)
	if stale != 1 {
		t.Fatalf("target idempotency changed after rejected confirmed restore: %d", stale)
	}
	pre, _ := filepath.Glob(filepath.Join(config.GetDBFolderPath(), "pre-restore-*.suibak"))
	if len(pre) != safetyBefore {
		t.Fatalf("rejected confirmed restore changed safety backups: before=%d after=%v", safetyBefore, pre)
	}
	probe := &model.Client{
		Name: "confirmed-seq-probe", Enable: true, Remark: "probe",
		Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := db.Create(probe).Error; err != nil {
		t.Fatalf("sequence probe client: %v", err)
	}
	if probe.Id <= markerID {
		t.Fatalf("target sequence regressed after rejection: probe=%d marker=%d", probe.Id, markerID)
	}
	if err := db.Delete(probe).Error; err != nil {
		t.Fatal(err)
	}
}

func TestRestoreBackupConfirmedBindsCurrentAndLegacyManifest(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()
		seedLegacySourceData(t, db, false)
		if err := db.Model(&model.Client{}).Where("id = ?", 42).Update("remark", "state-A").Error; err != nil {
			t.Fatal(err)
		}
		currentA, currentManifestA := writeSuibakToFile(t, "")
		if err := db.Model(&model.Client{}).Where("id = ?", 42).Update("remark", "state-B").Error; err != nil {
			t.Fatal(err)
		}
		currentB, _ := writeSuibakToFile(t, "")
		legacyA := filterBackup(t, currentA, layout16Tables, nil, "")
		legacyB := filterBackup(t, currentB, layout16Tables, nil, "")
		legacyManifestA, err := database.InspectBackup(legacyA)
		if err != nil {
			t.Fatalf("inspect legacy A: %v", err)
		}
		if legacyManifestA.SchemaLayout != "" || len(legacyManifestA.Tables) != 16 {
			t.Fatalf("legacy manifest = layout:%q tables:%d", legacyManifestA.SchemaLayout, len(legacyManifestA.Tables))
		}

		copyToPath := func(t *testing.T, data []byte) string {
			t.Helper()
			path := filepath.Join(t.TempDir(), "working.suibak")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}
		type tc struct {
			name       string
			aBytes     []byte
			bBytes     []byte
			confirmed  *database.BackupManifest
			wantLayout string
			restoreB   func(t *testing.T)
		}
		cases := []tc{
			{
				name: "current", aBytes: backupBytes(t, currentA), bBytes: backupBytes(t, currentB),
				confirmed: &currentManifestA, wantLayout: "s-ui-20",
			},
			{
				name: "legacy16", aBytes: backupBytes(t, legacyA), bBytes: backupBytes(t, legacyB),
				confirmed: legacyManifestA, wantLayout: "s-ui-20",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				markerID, staleKey := seedConfirmedRestoreTarget(t, db)
				preBefore, _ := filepath.Glob(filepath.Join(config.GetDBFolderPath(), "pre-restore-*.suibak"))

				// Swap to another valid package before the wrapper's first Inspect.
				path := copyToPath(t, tc.aBytes)
				if err := os.WriteFile(path, tc.bBytes, 0o600); err != nil {
					t.Fatal(err)
				}
				_, err := database.RestoreBackupConfirmed(path, tc.confirmed)
				if err == nil || !strings.Contains(err.Error(), "changed after confirmation") {
					t.Fatalf("pre-inspect swap err = %v, want changed after confirmation", err)
				}
				assertConfirmedRestoreTargetUnchanged(t, db, markerID, staleKey, len(preBefore))

				// Swap after the wrapper's Inspect but before the inner reopen;
				// the confirmed manifest must still reject B.
				path = copyToPath(t, tc.aBytes)
				database.RestoreBeforeOpenHook = func(p string) {
					if filepath.Clean(p) == filepath.Clean(path) {
						_ = os.WriteFile(path, tc.bBytes, 0o600)
					}
				}
				_, err = database.RestoreBackupConfirmed(path, tc.confirmed)
				database.RestoreBeforeOpenHook = nil
				if err == nil || !strings.Contains(err.Error(), "changed after confirmation") {
					t.Fatalf("post-inspect swap err = %v, want changed after confirmation", err)
				}
				assertConfirmedRestoreTargetUnchanged(t, db, markerID, staleKey, len(preBefore))

				// Unchanged confirmed A restores successfully (legacy normalizes
				// from the original manifest to s-ui-20 internally).
				path = copyToPath(t, tc.aBytes)
				result, err := database.RestoreBackupConfirmed(path, tc.confirmed)
				if err != nil {
					t.Fatalf("confirmed restore A failed: %v", err)
				}
				if result.Manifest.SchemaLayout != tc.wantLayout {
					t.Fatalf("result layout = %q, want %q", result.Manifest.SchemaLayout, tc.wantLayout)
				}
				if result.SafetyBackup == "" {
					t.Fatal("confirmed restore did not create safety backup")
				}
				if _, err := database.InspectBackup(result.SafetyBackup); err != nil {
					t.Fatalf("safety backup invalid: %v", err)
				}
				var got model.Client
				if err := db.Where("id = ?", 42).First(&got).Error; err != nil || got.Remark != "state-A" {
					t.Fatalf("restored A client = %+v err=%v", got, err)
				}
				var marker int64
				db.Model(&model.Client{}).Where("id = ?", markerID).Count(&marker)
				if marker != 0 {
					t.Fatal("successful restore A left target marker behind")
				}
			})
		}
	})
}

func TestRestoreBackupConfirmedRequiresManifest(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		if _, err := database.RestoreBackupConfirmed("does-not-matter.suibak", nil); err == nil {
			t.Fatal("RestoreBackupConfirmed accepted nil confirmed manifest")
		}
	})
}
