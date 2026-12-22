package service

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func iv5DecodeSuibakRows(t *testing.T, path, table string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read suibak %s: %v", path, err)
	}
	first := bytes.IndexByte(data, '\n')
	if first < 0 {
		t.Fatal("suibak missing header")
	}
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	if second < 0 {
		t.Fatal("suibak missing manifest")
	}
	gz, err := gzip.NewReader(bytes.NewReader(rest[second+1:]))
	if err != nil {
		t.Fatalf("gzip suibak %s: %v", path, err)
	}
	defer gz.Close()
	dec := json.NewDecoder(gz)
	var rows []map[string]any
	for {
		var chunk struct {
			Table string           `json:"table"`
			Rows  []map[string]any `json:"rows"`
		}
		err := dec.Decode(&chunk)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode suibak %s: %v", path, err)
		}
		if chunk.Table == table {
			rows = append(rows, chunk.Rows...)
		}
	}
	return rows
}

func iv5ManifestHasTable(m database.BackupManifest, name string) bool {
	for _, table := range m.Tables {
		if table.Name == name {
			return true
		}
	}
	return false
}

func iv5VerifyTargetIdempotencies(t *testing.T, targetDB *gorm.DB, expected []model.ClientIdempotency) {
	t.Helper()
	var got []model.ClientIdempotency
	if err := targetDB.Order("id").Find(&got).Error; err != nil {
		t.Fatal(err)
	}
	if len(got) != len(expected) {
		t.Fatalf("target client_idempotencies rows = %d, want %d: %+v", len(got), len(expected), got)
	}
	for i := range expected {
		if got[i].Id != expected[i].Id || got[i].ActorId != expected[i].ActorId ||
			got[i].IdemKey != expected[i].IdemKey || got[i].RequestHash != expected[i].RequestHash ||
			got[i].Kind != expected[i].Kind || got[i].Result != expected[i].Result ||
			got[i].CreatedAt != expected[i].CreatedAt {
			t.Fatalf("target idempotency %d = %+v, want %+v", i, got[i], expected[i])
		}
	}
	// Joint uniqueness (actor_id, idem_key) is enforced on the target: the same
	// actor/key fails while another actor with the same key is allowed.
	dup := &model.ClientIdempotency{
		ActorId: expected[0].ActorId, IdemKey: expected[0].IdemKey,
		RequestHash: "duplicate-hash", Kind: "batch", Result: "{}", CreatedAt: 1,
	}
	if err := targetDB.Create(dup).Error; err == nil {
		t.Fatalf("target accepted duplicate (actor_id=%d, idem_key=%q)", expected[0].ActorId, expected[0].IdemKey)
	}
	if dup.Id != 0 {
		t.Fatalf("failed duplicate insert was assigned id %d", dup.Id)
	}
	// Failed create must not alter the existing result.
	var unchanged model.ClientIdempotency
	if err := targetDB.Where("actor_id = ? AND idem_key = ?", expected[0].ActorId, expected[0].IdemKey).First(&unchanged).Error; err != nil {
		t.Fatal(err)
	}
	if unchanged.Id != expected[0].Id || unchanged.Result != expected[0].Result || unchanged.RequestHash != expected[0].RequestHash {
		t.Fatalf("duplicate failure changed existing idempotency: %+v", unchanged)
	}
	// Sequence advances past restored IDs.
	maxID := uint(0)
	for _, row := range expected {
		if row.Id > maxID {
			maxID = row.Id
		}
	}
	probe := &model.ClientIdempotency{
		ActorId: expected[0].ActorId + 5000, IdemKey: "v5-idem-shared-key",
		RequestHash: "probe", Kind: "batch", Result: "{}", CreatedAt: 2,
	}
	if err := targetDB.Create(probe).Error; err != nil {
		t.Fatalf("target sequence probe insert: %v", err)
	}
	if probe.Id <= maxID {
		t.Fatalf("target idempotency sequence reused/rolled back: probe id=%d max=%d", probe.Id, maxID)
	}
	// Same idem_key as an existing row but a different actor must remain allowed.
	shared := &model.ClientIdempotency{
		ActorId: expected[0].ActorId + 6000, IdemKey: expected[1].IdemKey,
		RequestHash: "shared", Kind: "batch", Result: "{}", CreatedAt: 3,
	}
	if err := targetDB.Create(shared).Error; err != nil {
		t.Fatalf("target rejected same idem_key for a different actor: %v", err)
	}
	// Client sequence also stays ahead of the restored maximum.
	var maxClient uint
	for _, c := range []uint{42} {
		if c > maxClient {
			maxClient = c
		}
	}
	// Use the actual restored max from the table rather than a hard-coded sample.
	if err := targetDB.Model(&model.Client{}).Select("COALESCE(MAX(id),0)").Scan(&maxClient).Error; err != nil {
		t.Fatal(err)
	}
	probeClient := &model.Client{
		Name: "v5-idem-seq-client", Enable: true,
		Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := targetDB.Create(probeClient).Error; err != nil {
		t.Fatalf("target client sequence probe: %v", err)
	}
	if probeClient.Id <= maxClient {
		t.Fatalf("target client sequence reused/rolled back: probe id=%d max=%d", probeClient.Id, maxClient)
	}
}

func TestIntegrationV503IdempotencyBackupAndMigration(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping V5 dual-backend idempotency migration test")
	}
	forEachBackend(t, func(t *testing.T) {
		sourceDir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", sourceDir)
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("source InitDB: %v", err)
		}
		sourceDB := database.GetDB()
		t.Cleanup(func() {
			if db := database.GetDB(); db != nil {
				if sqlDB, err := db.DB(); err == nil {
					_ = sqlDB.Close()
				}
			}
		})
		sourceKind, err := config.GetDBType()
		if err != nil {
			t.Fatal(err)
		}
		targetKind := "sqlite"
		if sourceKind == config.DBSQLite {
			targetKind = "postgres"
		}

		sample := iv4SeedRichSample(t, sourceDB)
		// Real 21-table business sample plus committed idempotency results for
		// distinct stable admin actors and a shared key across actors.
		expectedIdem := []model.ClientIdempotency{
			{ActorId: sample.AdminID, IdemKey: "v5-idem-a", RequestHash: "hash-a", Kind: "batch", Result: `{"clientId":42}`, CreatedAt: 1700001000},
			{ActorId: sample.AdminID, IdemKey: "v5-idem-b", RequestHash: "hash-b", Kind: "create", Result: `{"clientId":42,"name":"fixture"}`, CreatedAt: 1700001001},
			{ActorId: sample.AdminID + 500, IdemKey: "v5-idem-a", RequestHash: "hash-c", Kind: "batch", Result: `{"clientId":43}`, CreatedAt: 1700001002},
		}
		for i := range expectedIdem {
			if err := sourceDB.Create(&expectedIdem[i]).Error; err != nil {
				t.Fatalf("seed idempotency %d: %v", i, err)
			}
		}
		dup := &model.ClientIdempotency{
			ActorId: sample.AdminID, IdemKey: "v5-idem-a",
			RequestHash: "dup", Kind: "batch", Result: "{}", CreatedAt: 1,
		}
		if err := sourceDB.Create(dup).Error; err == nil {
			t.Fatal("source accepted duplicate joint (actor_id, idem_key)")
		}

		svc := &DatabaseAdminService{}
		// Panel controlled backups: both include the idempotency table; the
		// exclude-history backup omits only stats.
		includeInfo, err := svc.BackupNow(true)
		if err != nil {
			t.Fatalf("BackupNow(includeHistory=true): %v", err)
		}
		includePath, err := svc.ManagedBackupPath(includeInfo.ID)
		if err != nil {
			t.Fatalf("ManagedBackupPath include: %v", err)
		}
		includeManifest, err := database.InspectBackup(includePath)
		if err != nil {
			t.Fatalf("InspectBackup include: %v", err)
		}
		if includeManifest.SchemaLayout != "s-ui-22" || len(includeManifest.Tables) != 22 || !iv5ManifestHasTable(*includeManifest, "traffic_checkpoints") {
			t.Fatalf("include backup manifest = layout:%q tables:%d checkpoint:%v, want s-ui-22/22 with checkpoint", includeManifest.SchemaLayout, len(includeManifest.Tables), iv5ManifestHasTable(*includeManifest, "traffic_checkpoints"))
		}
		includeIdemRows := iv5DecodeSuibakRows(t, includePath, "client_idempotencies")
		if len(includeIdemRows) != len(expectedIdem) {
			t.Fatalf("include backup idempotency payload rows = %d, want %d", len(includeIdemRows), len(expectedIdem))
		}
		excludeInfo, err := svc.BackupNow(false)
		if err != nil {
			t.Fatalf("BackupNow(includeHistory=false): %v", err)
		}
		excludePath, err := svc.ManagedBackupPath(excludeInfo.ID)
		if err != nil {
			t.Fatalf("ManagedBackupPath exclude: %v", err)
		}
		excludeManifest, err := database.InspectBackup(excludePath)
		if err != nil {
			t.Fatalf("InspectBackup exclude: %v", err)
		}
		if excludeManifest.SchemaLayout != "s-ui-22" || len(excludeManifest.Tables) != 21 || len(excludeManifest.Excluded) != 1 || excludeManifest.Excluded[0] != "stats" || !iv5ManifestHasTable(*excludeManifest, "traffic_checkpoints") {
			t.Fatalf("exclude backup manifest = layout:%q tables:%d excluded=%v checkpoint:%v", excludeManifest.SchemaLayout, len(excludeManifest.Tables), excludeManifest.Excluded, iv5ManifestHasTable(*excludeManifest, "traffic_checkpoints"))
		}
		excludeIdemRows := iv5DecodeSuibakRows(t, excludePath, "client_idempotencies")
		if len(excludeIdemRows) != len(expectedIdem) {
			t.Fatalf("exclude backup idempotency payload rows = %d, want %d", len(excludeIdemRows), len(expectedIdem))
		}

		// Three panel migration branches, each with a fresh empty target:
		//   snapshot include history, snapshot exclude history, managed backup source.
		type migrationCase struct {
			name           string
			sourceKind     string
			backupID       string
			includeHistory bool
		}
		cases := []migrationCase{
			{name: "snapshot_include_history", sourceKind: "snapshot", includeHistory: true},
			{name: "snapshot_exclude_history", sourceKind: "snapshot", includeHistory: false},
			{name: "managed_backup_exclude_history", sourceKind: "backup", backupID: excludeInfo.ID, includeHistory: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				targetDSN := ""
				if targetKind == "postgres" {
					targetDSN = newTestPostgres(t)
					t.Setenv(MigrationTargetDSNEnv, targetDSN)
				} else {
					t.Setenv(MigrationTargetDSNEnv, "")
				}
				view, err := svc.PreflightMigration(MigrationPreflightRequest{
					ActorID: sample.AdminID, SourceKind: tc.sourceKind, BackupID: tc.backupID,
					TargetKind: targetKind, IncludeHistory: tc.includeHistory,
				})
				if err != nil {
					t.Fatalf("PreflightMigration(%s): %v", tc.name, err)
				}
				if !view.Valid || view.TargetID == "" || !view.SnapshotMigration || view.AutoSwitch || view.AutoCatchUp ||
					view.SourceWriteStopMeasured || !view.OfflineSwitchRequired {
					t.Fatalf("preflight view(%s) = %+v", tc.name, view)
				}
				if !tc.includeHistory && (len(view.Excluded) != 1 || view.Excluded[0] != "stats") {
					t.Fatalf("exclude view(%s) excluded=%v, want [stats]", tc.name, view.Excluded)
				}
				result, err := svc.ConfirmMigration(sample.AdminID, view.MigrationID)
				if err != nil || result == nil || !result.Verified || result.TargetMayHaveChanged ||
					result.SourceWriteStopMeasured || !result.OfflineSwitchRequired || result.TargetID != view.TargetID {
					t.Fatalf("confirm(%s) result=%+v err=%v", tc.name, result, err)
				}
				if !tc.includeHistory && (len(result.Excluded) != 1 || result.Excluded[0] != "stats") {
					t.Fatalf("exclude result(%s) excluded=%v", tc.name, result.Excluded)
				}
				targetPath := ""
				if targetKind == "sqlite" {
					targetPath = migrationTargetPathForID(view.TargetID)
				}
				targetDB := iv4OpenTarget(t, targetKind, targetPath, targetDSN)
				defer iv4CloseGorm(targetDB)
				iv4VerifyTargetState(t, targetDB, sample, tc.includeHistory)
				iv5VerifyTargetIdempotencies(t, targetDB, expectedIdem)
				if !tc.includeHistory {
					var stats int64
					if err := targetDB.Model(&model.Stats{}).Count(&stats).Error; err != nil || stats != 0 {
						t.Fatalf("exclude target stats = %d err=%v, want 0", stats, err)
					}
				}
			})
		}
	})
}
