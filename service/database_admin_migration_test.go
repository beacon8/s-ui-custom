package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func setupMigrationSQLiteCurrent(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
	t.Setenv("SUI_DB_FOLDER", dir)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	return dir
}

func seedMigrationSource(t *testing.T) {
	t.Helper()
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	client := &model.Client{
		Name: "mig-alice", Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
		MaxConns: 5,
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	usage := &model.ClientUsage{
		ClientId: client.Id, TotalUp: 100, TotalDown: 120,
		BaseUp: 70, BaseDown: 80, OnlineAt: 55, Cycle: 2,
	}
	if err := db.Create(usage).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "mig-alice", DateTime: 60, Direction: true, Traffic: 11}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Changes{DateTime: 1, Actor: "admin", Key: "clients", Action: "new", Obj: json.RawMessage(`"mig-alice"`)}).Error; err != nil {
		t.Fatal(err)
	}
}

func migrationAdminID(t *testing.T) uint {
	t.Helper()
	var id uint
	if err := database.GetDB().Model(&model.User{}).Where("username = ?", "admin").Select("id").Scan(&id).Error; err != nil || id == 0 {
		t.Fatalf("finding seeded admin id: id=%d err=%v", id, err)
	}
	return id
}

func sourceSnapshot(t *testing.T) []model.Client {
	t.Helper()
	var clients []model.Client
	if err := database.GetDB().Order("id").Find(&clients).Error; err != nil {
		t.Fatal(err)
	}
	return clients
}

func assertNoMigrationWorkFiles(t *testing.T, dir string) {
	t.Helper()
	root := filepath.Join(dir, migrationWorkDirName)
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Fatalf("migration staging artifact left behind: %s", entry.Name())
	}
}

func TestDatabaseAdminMigrationSQLiteSourceSnapshotToSQLiteTarget(t *testing.T) {
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	before := sourceSnapshot(t)

	svc := &DatabaseAdminService{}
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("PreflightMigration: %v", err)
	}
	if !view.Valid || view.MigrationID == "" || view.TargetID == "" {
		t.Fatalf("preflight view = %+v", view)
	}
	if view.SourceType != config.DBSQLite || view.TargetType != "sqlite" || view.SourceVersion != config.GetVersion() {
		t.Fatalf("engine fields = %+v", view)
	}
	_ = before
	if view.Tables["clients"] != 1 || view.Tables["stats"] != 1 {
		t.Fatalf("preflight table counts = %+v", view.Tables)
	}
	if len(view.Excluded) != 0 {
		t.Fatalf("includeHistory preflight excluded = %v", view.Excluded)
	}
	if view.SourceSizeBytes <= 0 || view.EstimatedTempBytes <= 0 {
		t.Fatalf("preflight sizes = source:%d temp:%d", view.SourceSizeBytes, view.EstimatedTempBytes)
	}
	if !view.SnapshotMigration || view.AutoSwitch || view.AutoCatchUp {
		t.Fatalf("snapshot flags = %+v", view)
	}
	if view.StopWriteImpact == "" || view.SwitchInstructions == "" || view.RollbackInstructions == "" {
		t.Fatal("preflight guidance text missing")
	}
	encoded, _ := json.Marshal(view)
	for _, forbidden := range []string{dir, filepath.Join(dir, migrationWorkDirName), migrationTargetRoot(), "confirmToken", "targetDisplay"} {
		if forbidden != "" && strings.Contains(string(encoded), forbidden) {
			t.Fatalf("preflight response leaked %q: %s", forbidden, encoded)
		}
	}

	// Pending session retains its private staging file with 0600 permissions.
	migrationSessionsMu.Lock()
	sess := migrationSessions[view.MigrationID]
	migrationSessionsMu.Unlock()
	if sess == nil {
		t.Fatal("migration session missing after valid preflight")
	}
	if filepath.Dir(sess.WorkDir) != filepath.Join(dir, migrationWorkDirName) {
		t.Fatalf("work dir %q is not under private migration work root", sess.WorkDir)
	}
	workInfo, err := os.Stat(sess.WorkDir)
	if err != nil || workInfo.Mode().Perm() != 0o700 {
		t.Fatalf("work dir mode = %v err=%v want 0700", workInfo, err)
	}
	snapshotInfo, err := os.Stat(filepath.Join(sess.WorkDir, "source.suibak"))
	if err != nil || snapshotInfo.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot mode = %v err=%v want 0600", snapshotInfo, err)
	}
	targetPath := migrationTargetPathForID(view.TargetID)
	if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
		t.Fatalf("target file exists before confirmation: %v", err)
	}

	// Another administrator cannot confirm; the rightful owner's session stays.
	if _, err := svc.ConfirmMigration(migrationAdminID(t)+100000, view.MigrationID); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("cross-admin confirm = %v", err)
	}
	if _, ok := migrationSessions[view.MigrationID]; !ok {
		t.Fatal("cross-admin attempt consumed the session")
	}

	result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
	if err != nil {
		t.Fatalf("ConfirmMigration: %v (result=%+v)", err, result)
	}
	if result == nil || result.Status != "success" || !result.Verified || !result.SnapshotMigration || result.AutoSwitch || result.AutoCatchUp ||
		result.SourceWriteStopMeasured || !result.OfflineSwitchRequired || result.TargetMayHaveChanged {
		t.Fatalf("confirm result = %+v", result)
	}
	if result.TargetID != view.TargetID || result.TargetType != "sqlite" {
		t.Fatalf("result target = %+v", result)
	}
	resultJSON, _ := json.Marshal(result)
	for _, forbidden := range []string{dir, migrationTargetRoot(), targetPath, "targetDisplay", "safetyBackup", "confirmToken"} {
		if forbidden != "" && strings.Contains(string(resultJSON), forbidden) {
			t.Fatalf("confirm response leaked %q: %s", forbidden, resultJSON)
		}
	}
	assertNoMigrationWorkFiles(t, dir)

	targetInfo, err := os.Stat(targetPath)
	if err != nil {
		t.Fatalf("managed SQLite target missing after confirm: %v", err)
	}
	if targetInfo.Mode().Perm() != 0o600 {
		t.Errorf("SQLite target mode = %o, want 0600", targetInfo.Mode().Perm())
	}
	targetDB, err := gorm.Open(sqlite.Open(targetPath), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var targetClients []model.Client
	if err := targetDB.Order("id").Find(&targetClients).Error; err != nil {
		t.Fatal(err)
	}
	if len(targetClients) != 1 || targetClients[0].Name != "mig-alice" || targetClients[0].MaxConns != 5 {
		t.Fatalf("target clients = %+v", targetClients)
	}
	var targetUsage model.ClientUsage
	if err := targetDB.Where("client_id = ?", targetClients[0].Id).First(&targetUsage).Error; err != nil {
		t.Fatal(err)
	}
	if targetUsage.TotalUp != 100 || targetUsage.TotalDown != 120 || targetUsage.BaseUp != 70 || targetUsage.BaseDown != 80 {
		t.Fatalf("target usage = %+v", targetUsage)
	}
	var targetStats int64
	targetDB.Model(&model.Stats{}).Count(&targetStats)
	if targetStats != 1 {
		t.Fatalf("target stats rows = %d, want 1", targetStats)
	}
	if sqlDB, err := targetDB.DB(); err == nil {
		_ = sqlDB.Close()
	}

	// Source remains intact; confirmation is single-use and cancel after confirm rejects.
	after := sourceSnapshot(t)
	if len(after) != len(before) || after[0].Name != before[0].Name {
		t.Fatalf("source changed after migration: before=%+v after=%+v", before, after)
	}
	if _, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID); err == nil {
		t.Fatal("repeated migration confirmation accepted")
	}
	if err := svc.CancelMigration(migrationAdminID(t), view.MigrationID); err == nil {
		t.Fatal("cancel after confirm accepted")
	}
	status, err := svc.GetStatus()
	if err != nil {
		t.Fatal(err)
	}
	if status.LastMigration == nil || status.LastMigration.Status != "success" || status.LastMigration.TargetID != view.TargetID {
		t.Fatalf("status last migration = %+v", status.LastMigration)
	}
	if !status.Restore.CrossDatabaseMigration || len(status.Restore.MigrationTargets) != 2 {
		t.Fatalf("status migration capabilities = %+v", status.Restore)
	}
}

func TestDatabaseAdminMigrationExcludeHistoryAndBackupSource(t *testing.T) {
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	svc := &DatabaseAdminService{}

	// Manual managed backup excludes history; migrating from it keeps stats empty.
	backupInfo, err := svc.BackupNow(false)
	if err != nil {
		t.Fatal(err)
	}
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "backup", BackupID: backupInfo.ID, TargetKind: "sqlite", IncludeHistory: false,
	})
	if err != nil {
		t.Fatalf("preflight from backup: %v", err)
	}
	if !view.Valid || view.SourceKind != "backup" || len(view.Excluded) != 1 || view.Excluded[0] != "stats" {
		t.Fatalf("backup preflight view = %+v", view)
	}
	result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
	if err != nil || result == nil || !result.Verified {
		t.Fatalf("confirm from backup: result=%+v err=%v", result, err)
	}
	targetDB, err := gorm.Open(sqlite.Open(migrationTargetPathForID(view.TargetID)), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var targetClients, targetStats, targetUsage int64
	targetDB.Model(&model.Client{}).Count(&targetClients)
	targetDB.Model(&model.Stats{}).Count(&targetStats)
	targetDB.Model(&model.ClientUsage{}).Count(&targetUsage)
	if targetClients != 1 || targetUsage != 1 || targetStats != 0 {
		t.Fatalf("exclude-history target counts clients=%d usage=%d stats=%d", targetClients, targetUsage, targetStats)
	}
	var usage model.ClientUsage
	targetDB.First(&usage)
	if usage.TotalUp != 100 || usage.BaseUp != 70 {
		t.Fatalf("exclude-history usage lost: %+v", usage)
	}
	if sqlDB, err := targetDB.DB(); err == nil {
		_ = sqlDB.Close()
	}
	if err := svc.CancelMigration(migrationAdminID(t), view.MigrationID); err == nil {
		t.Fatal("cancel after confirm accepted")
	}

	// Invalid controlled backup id / path traversal is refused before staging.
	for _, badID := range []string{"", "../s-ui.db", "/etc/passwd", "pre-restore-x.suibak", "scheduled-1-aaaaaaaaaaaaaaaa.suibak"} {
		if _, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "backup", BackupID: badID, TargetKind: "sqlite",
		}); err == nil {
			t.Fatalf("invalid backup id %q accepted", badID)
		}
	}
	assertNoMigrationWorkFiles(t, dir)
}

func TestDatabaseAdminMigrationUploadRestrictionsAndCancel(t *testing.T) {
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	svc := &DatabaseAdminService{}

	// Build a controlled .suibak for upload.
	var buf bytes.Buffer
	if _, err := database.BuildBackup(&buf, ""); err != nil {
		t.Fatal(err)
	}
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "upload", TargetKind: "sqlite", IncludeHistory: true,
		Upload: bytes.NewReader(buf.Bytes()),
	})
	if err != nil {
		t.Fatalf("upload preflight: %v", err)
	}
	if !view.Valid || view.SourceKind != "upload" || view.SourceSizeBytes != int64(buf.Len()) {
		t.Fatalf("upload preflight view = %+v (buf=%d)", view, buf.Len())
	}
	// Upload staging file must be private while pending.
	migrationSessionsMu.Lock()
	sess := migrationSessions[view.MigrationID]
	migrationSessionsMu.Unlock()
	if sess == nil {
		t.Fatal("upload session missing")
	}
	uploadInfo, err := os.Stat(filepath.Join(sess.WorkDir, "source.suibak"))
	if err != nil || uploadInfo.Mode().Perm() != 0o600 {
		t.Fatalf("upload staging mode = %v err=%v want 0600", uploadInfo, err)
	}

	// Cancel by another admin is rejected and leaves the session intact.
	if err := svc.CancelMigration(migrationAdminID(t)+100000, view.MigrationID); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("cross-admin cancel = %v", err)
	}
	if _, ok := migrationSessions[view.MigrationID]; !ok {
		t.Fatal("cross-admin cancel removed session")
	}
	if err := svc.CancelMigration(migrationAdminID(t), view.MigrationID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	assertNoMigrationWorkFiles(t, dir)
	if _, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID); err == nil {
		t.Fatal("confirm after cancel accepted")
	}

	// Old .db / SQL uploads and corrupt .suibak are refused; no session and no artifacts.
	sqliteHeader := append([]byte("SQLite format 3\x00"), make([]byte, 1024)...)
	for _, payload := range [][]byte{sqliteHeader, []byte("CREATE TABLE evil(x);"), []byte("SUIBAK1\nnot-json")} {
		if _, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "upload", TargetKind: "sqlite", IncludeHistory: true,
			Upload: bytes.NewReader(payload),
		}); err == nil {
			t.Fatal("non-.suibak or corrupt upload accepted")
		}
	}
	assertNoMigrationWorkFiles(t, dir)
}

func TestDatabaseAdminMigrationExpiryBusyAndFailureKeepSource(t *testing.T) {
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	now := time.Now()
	svc := &DatabaseAdminService{Now: func() time.Time { return now }}

	// Failure after preflight leaves source unchanged and consumes the single-use id.
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	before := sourceSnapshot(t)
	database.MigrationCommitHook = func() error { return errors.New("injected migration interruption") }
	failed, failErr := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
	database.MigrationCommitHook = nil
	if failErr == nil || failed == nil || failed.Status != "failed" || failed.Verified {
		t.Fatalf("injected failure result=%+v err=%v", failed, failErr)
	}
	if strings.Contains(failed.Error, dir) {
		t.Fatalf("failed result leaked path: %s", failed.Error)
	}
	if _, err := os.Stat(migrationTargetPathForID(view.TargetID)); !os.IsNotExist(err) {
		t.Fatalf("failed migration left an activated SQLite target: %v", err)
	}
	after := sourceSnapshot(t)
	if len(after) != len(before) || after[0].Name != before[0].Name {
		t.Fatalf("source changed after failed migration: %+v -> %+v", before, after)
	}
	assertNoMigrationWorkFiles(t, dir)
	if _, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID); err == nil {
		t.Fatal("failed one-time confirmation id was reusable")
	}

	// Busy lock must not consume a pending confirmation; retrying after release succeeds.
	view2, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	releaseLock := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- WithDatabaseOperation(func() error {
			close(started)
			<-releaseLock
			return nil
		})
	}()
	<-started
	if _, err := svc.ConfirmMigration(migrationAdminID(t), view2.MigrationID); !errors.Is(err, ErrDatabaseOperationInProgress) {
		t.Fatalf("busy confirm error = %v, want busy", err)
	}
	if _, ok := migrationSessions[view2.MigrationID]; !ok {
		t.Fatal("busy confirm consumed pending session")
	}
	close(releaseLock)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	result, err := svc.ConfirmMigration(migrationAdminID(t), view2.MigrationID)
	if err != nil || result == nil || !result.Verified {
		t.Fatalf("confirm after busy release result=%+v err=%v", result, err)
	}

	// Expiry cleans staging artifacts and rejects the id.
	view3, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	migrationSessionsMu.Lock()
	expiredSess := migrationSessions[view3.MigrationID]
	migrationSessionsMu.Unlock()
	if expiredSess == nil {
		t.Fatal("pending session missing before expiry")
	}
	now = time.Unix(expiredSess.ExpiresAt.Unix()+1, 0)
	if _, err := svc.ConfirmMigration(migrationAdminID(t), view3.MigrationID); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired confirm error = %v", err)
	}
	if _, err := os.Stat(expiredSess.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("expired staging directory still exists: %v", err)
	}
	assertNoMigrationWorkFiles(t, dir)
}

func TestDatabaseAdminMigrationPGTargetConfiguredEmptyOnly(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL target test")
	}
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	svc := &DatabaseAdminService{}

	// Missing SUI_MIGRATE_TARGET_DSN gives an actionable hint naming the env.
	t.Setenv(MigrationTargetDSNEnv, "")
	_, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: false,
	})
	if err == nil || !strings.Contains(err.Error(), "SUI_MIGRATE_TARGET_DSN") {
		t.Fatalf("missing PG target error = %v", err)
	}

	// Unreachable target errors must not leak DSN credentials or paths.
	t.Setenv(MigrationTargetDSNEnv, "postgres://sui:topsecret@127.0.0.1:1/sui_target?sslmode=disable")
	_, err = svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: false,
	})
	if err == nil {
		t.Fatal("unreachable PG target accepted")
	}
	if strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), filepath.Join(dir, migrationWorkDirName)) {
		t.Fatalf("PG target error leaked sensitive material: %s", err.Error())
	}

	// Independent empty PG target succeeds, preserves usage and excludes stats.
	targetDSN := newTestPostgres(t)
	t.Setenv(MigrationTargetDSNEnv, targetDSN)
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: false,
	})
	if err != nil {
		t.Fatalf("PG target preflight: %v", err)
	}
	if !view.Valid || view.TargetType != "postgres" || view.TargetID == "" || len(view.Excluded) != 1 || view.Excluded[0] != "stats" || view.SourceWriteStopMeasured || !view.OfflineSwitchRequired {
		t.Fatalf("PG target preflight view = %+v", view)
	}
	viewRaw, _ := json.Marshal(view)
	if strings.Contains(string(viewRaw), "postgres://") || strings.Contains(string(viewRaw), targetDSN) || strings.Contains(string(viewRaw), filepath.Join(dir, migrationWorkDirName)) {
		t.Fatalf("PG preflight leaked target display/DSN: %s", viewRaw)
	}
	result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
	if err != nil || result == nil || !result.Verified || result.TargetType != "postgres" {
		t.Fatalf("PG target confirm result=%+v err=%v", result, err)
	}
	targetDB, err := gorm.Open(postgres.Open(targetDSN), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var clients, stats, usage int64
	targetDB.Model(&model.Client{}).Count(&clients)
	targetDB.Model(&model.Stats{}).Count(&stats)
	targetDB.Model(&model.ClientUsage{}).Count(&usage)
	if clients != 1 || usage != 1 || stats != 0 {
		t.Fatalf("PG target counts clients=%d usage=%d stats=%d", clients, usage, stats)
	}
	var targetUsage model.ClientUsage
	targetDB.First(&targetUsage)
	if targetUsage.TotalUp != 100 || targetUsage.TotalDown != 120 || targetUsage.BaseUp != 70 {
		t.Fatalf("PG target usage = %+v", targetUsage)
	}
	// The source snapshot's stats remain intact in the live source.
	var sourceStats int64
	database.GetDB().Model(&model.Stats{}).Count(&sourceStats)
	if sourceStats != 1 {
		t.Fatalf("source stats changed: %d", sourceStats)
	}
	if sqlDB, err := targetDB.DB(); err == nil {
		_ = sqlDB.Close()
	}

	// Existing non-empty PG targets are refused by the panel itself.
	_, err = svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: false,
	})
	if err == nil || !strings.Contains(err.Error(), "independent empty database") {
		t.Fatalf("existing PG target error = %v", err)
	}
	if len(migrationSessions) != 0 {
		t.Fatalf("rejected existing target created a session")
	}
}

func TestDatabaseAdminMigrationPGSourceToSQLiteTarget(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL source test")
	}
	sourceDSN := newTestPostgres(t)
	dir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", sourceDSN)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "absent.env"))
	t.Setenv("SUI_DB_FOLDER", dir)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	seedMigrationSource(t)
	sourceDB := database.GetDB()
	var sourceClients int64
	sourceDB.Model(&model.Client{}).Count(&sourceClients)

	svc := &DatabaseAdminService{}
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("PG source preflight: %v", err)
	}
	if !view.Valid || view.SourceType != config.DBPostgres || view.TargetType != "sqlite" || view.Tables["clients"] != 1 || view.Tables["stats"] != 1 {
		t.Fatalf("PG source preflight view = %+v", view)
	}
	result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
	if err != nil || result == nil || !result.Verified {
		t.Fatalf("PG source confirm result=%+v err=%v", result, err)
	}
	targetDB, err := gorm.Open(sqlite.Open(migrationTargetPathForID(view.TargetID)), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var targetClients, targetStats int64
	targetDB.Model(&model.Client{}).Count(&targetClients)
	targetDB.Model(&model.Stats{}).Count(&targetStats)
	var targetUsage model.ClientUsage
	targetDB.First(&targetUsage)
	if targetClients != 1 || targetStats != 1 || targetUsage.TotalUp != 100 {
		t.Fatalf("PG->SQLite target clients=%d stats=%d usage=%+v", targetClients, targetStats, targetUsage)
	}
	if sqlDB, err := targetDB.DB(); err == nil {
		_ = sqlDB.Close()
	}
	var afterClients int64
	sourceDB.Model(&model.Client{}).Count(&afterClients)
	if afterClients != sourceClients {
		t.Fatalf("PG source changed: %d -> %d", sourceClients, afterClients)
	}
}

func TestDatabaseAdminMigrationConcurrentConfirmOnlyOnce(t *testing.T) {
	setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	svc := &DatabaseAdminService{}
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		result *MigrationResultView
		err    error
	}
	start := make(chan struct{})
	done := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			r, e := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
			done <- outcome{r, e}
		}()
	}
	close(start)
	successes := 0
	for i := 0; i < 2; i++ {
		out := <-done
		if out.err == nil && out.result != nil && out.result.Verified {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent confirm successes = %d, want exactly 1", successes)
	}
	if targetPath := migrationTargetPathForID(view.TargetID); targetPath == "" {
		t.Fatal("target id missing")
	} else if info, err := os.Stat(targetPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("concurrent confirm target missing/mode: %v %v", info, err)
	}
}
