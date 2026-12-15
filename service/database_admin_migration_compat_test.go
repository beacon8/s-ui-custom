package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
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

func sessionForTest(t *testing.T, id string) *migrationSession {
	t.Helper()
	migrationSessionsMu.Lock()
	defer migrationSessionsMu.Unlock()
	return migrationSessions[id]
}

func sessionCountForTest() int {
	migrationSessionsMu.Lock()
	defer migrationSessionsMu.Unlock()
	return len(migrationSessions)
}

func setupMigrationPGCurrent(t *testing.T, sourceDSN string) {
	t.Helper()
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
}

func TestDatabaseAdminMigrationPGSourceToPGTarget(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL same-engine migration")
	}
	sourceDSN := newTestPostgres(t)
	targetDSN := newTestPostgres(t)
	setupMigrationPGCurrent(t, sourceDSN)
	seedMigrationSource(t)
	t.Setenv(MigrationTargetDSNEnv, targetDSN)

	svc := &DatabaseAdminService{}
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("PG->PG preflight: %v", err)
	}
	if !view.Valid || view.SourceType != config.DBPostgres || view.TargetType != "postgres" || view.TargetID == "" {
		t.Fatalf("PG->PG preflight view = %+v", view)
	}
	result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
	if err != nil || result == nil || !result.Verified || result.TargetMayHaveChanged || result.SourceWriteStopMeasured || !result.OfflineSwitchRequired {
		t.Fatalf("PG->PG confirm result=%+v err=%v", result, err)
	}
	targetDB, err := gorm.Open(postgres.Open(targetDSN), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var clients, stats, usage int64
	targetDB.Model(&model.Client{}).Count(&clients)
	targetDB.Model(&model.Stats{}).Count(&stats)
	targetDB.Model(&model.ClientUsage{}).Count(&usage)
	var targetUsage model.ClientUsage
	targetDB.First(&targetUsage)
	if clients != 1 || stats != 1 || usage != 1 || targetUsage.TotalUp != 100 || targetUsage.BaseUp != 70 {
		t.Fatalf("PG->PG target data clients=%d stats=%d usage=%d usageRow=%+v", clients, stats, usage, targetUsage)
	}
	if sqlDB, err := targetDB.DB(); err == nil {
		_ = sqlDB.Close()
	}
	var sourceClients int64
	database.GetDB().Model(&model.Client{}).Count(&sourceClients)
	if sourceClients != 1 {
		t.Fatalf("PG source changed after migration: clients=%d", sourceClients)
	}
}

func TestDatabaseAdminMigrationRejectsActiveNonEmptyAndHeterogeneousTargets(t *testing.T) {
	t.Run("active configured PG target rejected and sanitized", func(t *testing.T) {
		if os.Getenv("SUI_TEST_PG_DSN") == "" {
			t.Skip("SUI_TEST_PG_DSN is not set")
		}
		sourceDSN := newTestPostgres(t)
		setupMigrationPGCurrent(t, sourceDSN)
		seedMigrationSource(t)
		t.Setenv(MigrationTargetDSNEnv, sourceDSN)
		beforeSessions := sessionCountForTest()
		_, err := (&DatabaseAdminService{}).PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: true,
		})
		if err == nil {
			t.Fatal("active configured PG database accepted as migration target")
		}
		if sessionCountForTest() != beforeSessions {
			t.Fatal("rejected active target created a migration session")
		}
		msg := err.Error()
		if strings.Contains(msg, sourceDSN) || strings.Contains(msg, "postgres://") || strings.Contains(msg, os.Getenv("SUI_DB_FOLDER")) {
			t.Fatalf("active target rejection leaked DSN/path: %s", msg)
		}
		var clients int64
		database.GetDB().Model(&model.Client{}).Count(&clients)
		if clients != 1 {
			t.Fatalf("active source changed after rejection: clients=%d", clients)
		}
	})

	t.Run("non-s-ui heterogeneous PG table rejected and sanitized", func(t *testing.T) {
		if os.Getenv("SUI_TEST_PG_DSN") == "" {
			t.Skip("SUI_TEST_PG_DSN is not set")
		}
		targetDSN := newTestPostgres(t)
		targetDB, err := gorm.Open(postgres.Open(targetDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		if err := targetDB.Exec("CREATE TABLE foreign_other_app (id integer)").Error; err != nil {
			t.Fatal(err)
		}
		if sqlDB, err := targetDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		t.Setenv(MigrationTargetDSNEnv, targetDSN)
		beforeSessions := sessionCountForTest()
		_, err = (&DatabaseAdminService{}).PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: true,
		})
		if err == nil {
			t.Fatal("heterogeneous target database accepted")
		}
		if sessionCountForTest() != beforeSessions {
			t.Fatal("rejected heterogeneous target created a migration session")
		}
		msg := err.Error()
		if strings.Contains(msg, targetDSN) || strings.Contains(msg, "postgres://") || strings.Contains(msg, dir) {
			t.Fatalf("heterogeneous target rejection leaked DSN/path: %s", msg)
		}
	})
}

func TestDatabaseAdminMigrationTargetReplacedOccupiedOrSnapshotTampered(t *testing.T) {
	t.Run("occupied SQLite target after preflight rejected", func(t *testing.T) {
		setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		svc := &DatabaseAdminService{}
		view, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		targetPath := migrationTargetPathForID(view.TargetID)
		sentinel := []byte("occupied-by-another-writer")
		if err := os.WriteFile(targetPath, sentinel, 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
		if err == nil || result == nil || result.Status != "failed" || !result.TargetMayHaveChanged || result.TargetID != view.TargetID {
			t.Fatalf("occupied target confirm result=%+v err=%v", result, err)
		}
		raw, _ := json.Marshal(result)
		for _, forbidden := range []string{string(sentinel), targetPath, config.GetDBFolderPath(), "another database operation"} {
			if forbidden != "" && strings.Contains(string(raw), forbidden) {
				t.Fatalf("occupied target failure leaked %q: %s", forbidden, raw)
			}
		}
		got, err := os.ReadFile(targetPath)
		if err != nil || !bytes.Equal(got, sentinel) {
			t.Fatalf("occupied target was modified: %q err=%v", got, err)
		}
		if len(sourceSnapshot(t)) != 1 {
			t.Fatal("source changed after rejected occupied target")
		}
		assertNoMigrationWorkFiles(t, config.GetDBFolderPath())
	})

	t.Run("snapshot tampered after preflight rejected", func(t *testing.T) {
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		svc := &DatabaseAdminService{}
		view, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sess := sessionForTest(t, view.MigrationID)
		if sess == nil {
			t.Fatal("pending session missing")
		}
		// Replace the previewed snapshot with a different valid .suibak while
		// the live source has moved on to two clients.
		db := database.GetDB()
		extra := &model.Client{Name: "mig-bob", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(extra).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: extra.Id, TotalUp: 5}).Error; err != nil {
			t.Fatal(err)
		}
		var replacement bytes.Buffer
		if _, err := database.BuildBackup(&replacement, ""); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sess.WorkDir, "source.suibak"), replacement.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
		if err == nil || result == nil || result.Status != "failed" || !result.TargetMayHaveChanged || result.TargetID != view.TargetID {
			t.Fatalf("tampered snapshot confirm result=%+v err=%v", result, err)
		}
		if _, statErr := os.Stat(migrationTargetPathForID(view.TargetID)); !os.IsNotExist(statErr) {
			t.Fatalf("tampered snapshot activated a target: %v", statErr)
		}
		raw, _ := json.Marshal(result)
		for _, forbidden := range []string{sess.WorkDir, dir, "source.suibak", "after preflight"} {
			if forbidden != "" && strings.Contains(string(raw), forbidden) {
				t.Fatalf("tampered snapshot failure leaked %q: %s", forbidden, raw)
			}
		}
		if len(sourceSnapshot(t)) != 2 {
			t.Fatal("live source changed after tampered snapshot failure")
		}
		assertNoMigrationWorkFiles(t, dir)
	})

	t.Run("PG target recreated with same DSN after preflight rejected", func(t *testing.T) {
		if os.Getenv("SUI_TEST_PG_DSN") == "" {
			t.Skip("SUI_TEST_PG_DSN is not set")
		}
		setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		targetDSN := newTestPostgres(t)
		t.Setenv(MigrationTargetDSNEnv, targetDSN)
		svc := &DatabaseAdminService{}
		view, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := url.Parse(targetDSN)
		if err != nil {
			t.Fatal(err)
		}
		dbName := strings.TrimPrefix(parsed.Path, "/")
		admin, err := gorm.Open(postgres.Open(os.Getenv("SUI_TEST_PG_DSN")), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		if err := admin.Exec(`DROP DATABASE IF EXISTS "` + dbName + `" WITH (FORCE)`).Error; err != nil {
			t.Fatal(err)
		}
		if err := admin.Exec(`CREATE DATABASE "` + dbName + `"`).Error; err != nil {
			t.Fatal(err)
		}
		if sqlDB, err := admin.DB(); err == nil {
			_ = sqlDB.Close()
		}
		result, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
		if err == nil || result == nil || result.Status != "failed" || !result.TargetMayHaveChanged || result.TargetID != view.TargetID {
			t.Fatalf("recreated PG target confirm result=%+v err=%v", result, err)
		}
		raw, _ := json.Marshal(result)
		if strings.Contains(string(raw), targetDSN) || strings.Contains(string(raw), "postgres://") {
			t.Fatalf("recreated target failure leaked DSN: %s", raw)
		}
		check, err := gorm.Open(postgres.Open(targetDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		var tableCount int64
		check.Raw(`SELECT COUNT(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&tableCount)
		if sqlDB, err := check.DB(); err == nil {
			_ = sqlDB.Close()
		}
		if tableCount != 0 {
			t.Fatalf("recreated PG target gained %d tables after rejected confirmation", tableCount)
		}
		if len(sourceSnapshot(t)) != 1 {
			t.Fatal("source changed after recreated target rejection")
		}
	})
}

func TestDatabaseAdminMigrationExecutionFailuresAreConservative(t *testing.T) {
	t.Run("PG commit response lost leaves applied target but warns verify", func(t *testing.T) {
		if os.Getenv("SUI_TEST_PG_DSN") == "" {
			t.Skip("SUI_TEST_PG_DSN is not set")
		}
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		targetDSN := newTestPostgres(t)
		t.Setenv(MigrationTargetDSNEnv, targetDSN)
		svc := &DatabaseAdminService{}
		view, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "postgres", IncludeHistory: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		previousCommit := database.MigrationCommitFunc
		database.MigrationCommitFunc = func(tx *gorm.DB) error {
			if err := tx.Commit().Error; err != nil {
				return err
			}
			if tx.Dialector.Name() != "postgres" {
				return nil
			}
			return errors.New("SENTINEL_COMMIT_RESPONSE_LOST /tmp/secret-target password=topsecret")
		}
		result, runErr := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
		database.MigrationCommitFunc = previousCommit
		if runErr == nil || result == nil || result.Status != "failed" || result.Verified || !result.TargetMayHaveChanged || result.TargetID != view.TargetID {
			t.Fatalf("lost commit response result=%+v err=%v", result, runErr)
		}
		for _, blob := range []string{string(mustMigrationJSON(t, result)), runErr.Error()} {
			for _, forbidden := range []string{"SENTINEL_COMMIT_RESPONSE_LOST", "/tmp/secret-target", "topsecret", targetDSN, dir, config.GetDBFolderPath()} {
				if forbidden != "" && strings.Contains(blob, forbidden) {
					t.Fatalf("lost commit failure leaked %q: %s", forbidden, blob)
				}
			}
		}
		// The commit actually succeeded before the simulated lost response.
		targetDB, err := gorm.Open(postgres.Open(targetDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		var clients int64
		targetDB.Model(&model.Client{}).Count(&clients)
		if sqlDB, err := targetDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		if clients != 1 {
			t.Fatalf("PG target should contain applied data despite uncertain error, clients=%d", clients)
		}
		if len(sourceSnapshot(t)) != 1 {
			t.Fatal("source changed after uncertain PG outcome")
		}
		if _, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID); err == nil {
			t.Fatal("ambiguous PG confirmation id was replayable")
		}
		status, err := svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.LastMigration == nil || status.LastMigration.Status != "failed" || !status.LastMigration.TargetMayHaveChanged || status.LastMigration.TargetID != view.TargetID {
			t.Fatalf("status lastMigration did not preserve uncertain target id: %+v", status.LastMigration)
		}
		assertNoMigrationWorkFiles(t, dir)
	})

	t.Run("SQLite consumed state write failure after applied warns verify", func(t *testing.T) {
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		svc := &DatabaseAdminService{}
		view, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		sess := sessionForTest(t, view.MigrationID)
		if sess == nil {
			t.Fatal("pending session missing")
		}
		stateDir := sess.Options.StateDir
		previousHook := database.MigrationBeforeTargetSwitchHook
		database.MigrationBeforeTargetSwitchHook = func() error { return os.Chmod(stateDir, 0o500) }
		result, runErr := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID)
		database.MigrationBeforeTargetSwitchHook = previousHook
		if runErr == nil || result == nil || result.Status != "failed" || !result.TargetMayHaveChanged || result.TargetID != view.TargetID {
			t.Fatalf("consumed state write failure result=%+v err=%v", result, runErr)
		}
		for _, blob := range []string{string(mustMigrationJSON(t, result)), runErr.Error()} {
			for _, forbidden := range []string{stateDir, sess.WorkDir, dir, "consumed", "could not be marked"} {
				if forbidden != "" && strings.Contains(blob, forbidden) {
					t.Fatalf("consumed write failure leaked %q: %s", forbidden, blob)
				}
			}
		}
		targetPath := migrationTargetPathForID(view.TargetID)
		targetDB, err := gorm.Open(sqlite.Open(targetPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatalf("target should be applied despite consumed-write failure: %v", err)
		}
		var clients int64
		targetDB.Model(&model.Client{}).Count(&clients)
		if sqlDB, err := targetDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		if clients != 1 {
			t.Fatalf("SQLite target should contain migrated data, clients=%d", clients)
		}
		if len(sourceSnapshot(t)) != 1 {
			t.Fatal("source changed after consumed-write failure")
		}
		if _, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID); err == nil {
			t.Fatal("failed confirmation id was replayable")
		}
		_ = os.Chmod(stateDir, 0o700)
		removeMigrationWorkDir(sess.WorkDir)
	})
}

func mustMigrationJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDatabaseAdminMigrationBindsStableAdminIDAcrossSameNameRebuild(t *testing.T) {
	setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	svc := &DatabaseAdminService{}
	oldID := migrationAdminID(t)
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: oldID, SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := sessionForTest(t, view.MigrationID)
	if sess == nil {
		t.Fatal("pending session missing")
	}
	db := database.GetDB()
	if err := db.Where("username = ?", "admin").Delete(&model.User{}).Error; err != nil {
		t.Fatal(err)
	}
	rebuilt := &model.User{Username: "admin", Password: "rebuilt-password"}
	if err := db.Create(rebuilt).Error; err != nil {
		t.Fatal(err)
	}
	if rebuilt.Id == oldID || rebuilt.Id == 0 {
		t.Fatalf("same-name rebuild did not produce a new stable id: old=%d new=%d", oldID, rebuilt.Id)
	}
	if _, err := svc.ConfirmMigration(rebuilt.Id, view.MigrationID); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("same-name rebuilt user confirmed old preview: %v", err)
	}
	if err := svc.CancelMigration(rebuilt.Id, view.MigrationID); err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("same-name rebuilt user cancelled old preview: %v", err)
	}
	if sessionForTest(t, view.MigrationID) == nil {
		t.Fatal("rebuilt user attempt consumed the original admin's pending preview")
	}
	if _, err := os.Stat(sess.WorkDir); err != nil {
		t.Fatalf("rebuilt user attempt removed original workdir: %v", err)
	}
	if _, err := os.Stat(migrationTargetPathForID(view.TargetID)); !os.IsNotExist(err) {
		t.Fatalf("rebuilt user attempt created target: %v", err)
	}
	if err := svc.CancelMigration(oldID, view.MigrationID); err != nil {
		t.Fatalf("original stable id cancel failed: %v", err)
	}
	assertNoMigrationWorkFiles(t, config.GetDBFolderPath())
}

func TestDatabaseAdminMigrationPrivateDirectories(t *testing.T) {
	t.Run("existing parent and private roots preserve modes", func(t *testing.T) {
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		svc := &DatabaseAdminService{}
		view, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
		})
		if err != nil {
			t.Fatalf("preflight with 0755 data folder: %v", err)
		}
		parentInfo, err := os.Stat(dir)
		if err != nil || parentInfo.Mode().Perm() != 0o755 {
			t.Fatalf("parent data folder mode changed: %v err=%v", parentInfo.Mode().Perm(), err)
		}
		for _, path := range []string{migrationWorkRoot(), migrationTargetRoot()} {
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o700 {
				t.Fatalf("private root %s mode = %v err=%v, want 0700", filepath.Base(path), info.Mode().Perm(), err)
			}
		}
		sess := sessionForTest(t, view.MigrationID)
		if sess == nil {
			t.Fatal("pending session missing")
		}
		if info, err := os.Stat(sess.WorkDir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("workdir mode = %v err=%v, want 0700", info.Mode().Perm(), err)
		}
		if info, err := os.Stat(filepath.Join(sess.WorkDir, migrationPreviewMarkerName)); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("preview marker mode = %v err=%v, want 0600", info.Mode().Perm(), err)
		}
		if info, err := os.Stat(sess.Options.StateDir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("data state dir mode = %v err=%v, want 0700", info.Mode().Perm(), err)
		}
		if _, err := svc.ConfirmMigration(migrationAdminID(t), view.MigrationID); err != nil {
			t.Fatal(err)
		}
		parentInfo, _ = os.Stat(dir)
		if parentInfo.Mode().Perm() != 0o755 {
			t.Fatalf("parent mode changed after confirm: %o", parentInfo.Mode().Perm())
		}
		targetInfo, err := os.Stat(migrationTargetPathForID(view.TargetID))
		if err != nil || targetInfo.Mode().Perm() != 0o600 {
			t.Fatalf("target mode = %v err=%v, want 0600", targetInfo.Mode().Perm(), err)
		}
		if len(migrationWorkEntriesForTest(t)) != 0 {
			t.Fatal("workdir/state remained after confirm")
		}
	})

	t.Run("pre-existing 0755 work root rejected without chmod", func(t *testing.T) {
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(migrationWorkRoot(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(migrationWorkRoot(), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := (&DatabaseAdminService{}).PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
		}); err == nil {
			t.Fatal("pre-existing 0755 work root accepted")
		}
		rootInfo, _ := os.Stat(migrationWorkRoot())
		if rootInfo.Mode().Perm() != 0o755 {
			t.Fatalf("unsafe work root was chmodded to %o", rootInfo.Mode().Perm())
		}
		parentInfo, _ := os.Stat(dir)
		if parentInfo.Mode().Perm() != 0o755 {
			t.Fatalf("parent mode changed to %o", parentInfo.Mode().Perm())
		}
		if entries, err := os.ReadDir(migrationWorkRoot()); err != nil || len(entries) != 0 {
			t.Fatalf("workdir created under unsafe root: entries=%d err=%v", len(entries), err)
		}
	})

	t.Run("symlinked work and target roots rejected without following", func(t *testing.T) {
		for _, targetKind := range []string{"work", "target"} {
			t.Run(targetKind, func(t *testing.T) {
				dir := setupMigrationSQLiteCurrent(t)
				seedMigrationSource(t)
				outside := t.TempDir()
				if err := os.Chmod(outside, 0o755); err != nil {
					t.Fatal(err)
				}
				link := migrationWorkRoot()
				if targetKind == "target" {
					link = migrationTargetRoot()
				}
				if err := os.Symlink(outside, link); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
				if _, err := (&DatabaseAdminService{}).PreflightMigration(MigrationPreflightRequest{
					ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
				}); err == nil {
					t.Fatalf("symlinked %s root accepted", targetKind)
				}
				linkInfo, err := os.Lstat(link)
				if err != nil || linkInfo.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("symlink was replaced: %v err=%v", linkInfo, err)
				}
				outInfo, _ := os.Stat(outside)
				if outInfo.Mode().Perm() != 0o755 {
					t.Fatalf("outside symlink target mode changed to %o", outInfo.Mode().Perm())
				}
				entries, _ := os.ReadDir(outside)
				if len(entries) != 0 {
					t.Fatalf("files were created through symlink: %v", entries)
				}
				_ = dir
			})
		}
	})

	t.Run("pre-existing 0755 target root rejected without chmod", func(t *testing.T) {
		setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		if err := os.Mkdir(migrationTargetRoot(), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(migrationTargetRoot(), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := (&DatabaseAdminService{}).PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
		}); err == nil {
			t.Fatal("pre-existing 0755 target root accepted")
		}
		info, _ := os.Stat(migrationTargetRoot())
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("unsafe target root was chmodded to %o", info.Mode().Perm())
		}
		assertNoMigrationWorkFiles(t, config.GetDBFolderPath())
	})
}

func migrationWorkEntriesForTest(t *testing.T) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(migrationWorkRoot())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	return entries
}

func TestDatabaseAdminMigrationOrphanCleanupOnlyExpiredOwnedPreviews(t *testing.T) {
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	svc := &DatabaseAdminService{Now: func() time.Time { return now }}
	view, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := sessionForTest(t, view.MigrationID)
	if sess == nil {
		t.Fatal("pending session missing")
	}
	expiredWork := sess.WorkDir
	markerPath := filepath.Join(expiredWork, migrationPreviewMarkerName)
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("expiry marker missing: %v", err)
	}

	// Simulate a process restart: timers and in-memory session are lost but
	// the private workdir remains with its expiry marker.
	migrationSessionsMu.Lock()
	delete(migrationSessions, view.MigrationID)
	if sess.Timer != nil {
		sess.Timer.Stop()
	}
	migrationSessionsMu.Unlock()

	// Build protected entries that cleanup must never touch.
	if err := os.MkdirAll(migrationTargetRoot(), 0o700); err != nil {
		t.Fatal(err)
	}
	keepTarget := migrationTargetPathForID("keep-target")
	if err := os.WriteFile(keepTarget, []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	keepSafety := filepath.Join(dir, "pre-restore-keep.suibak")
	if err := os.WriteFile(keepSafety, []byte("safety"), 0o600); err != nil {
		t.Fatal(err)
	}
	keepUnrelated := filepath.Join(migrationWorkRoot(), "not-a-workdir.txt")
	if err := os.WriteFile(keepUnrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Unix(now.Unix()-int64(2*migrationPreviewOrphanGrace/time.Second), 0)
	for _, path := range []string{keepTarget, keepSafety, keepUnrelated} {
		if err := os.Chtimes(path, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}
	// Expired workdir without a valid marker stays untouched (cannot prove expiry).
	noMarker := filepath.Join(migrationWorkRoot(), "work-"+strings.Repeat("a", 48))
	if err := os.Mkdir(noMarker, 0o700); err != nil {
		t.Fatal(err)
	}
	corruptMarker := filepath.Join(migrationWorkRoot(), "work-"+strings.Repeat("b", 48))
	if err := os.Mkdir(corruptMarker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptMarker, migrationPreviewMarkerName), []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	unsafeMarkerMode := filepath.Join(migrationWorkRoot(), "work-"+strings.Repeat("c", 48))
	if err := os.Mkdir(unsafeMarkerMode, 0o700); err != nil {
		t.Fatal(err)
	}
	unsafeMarkerPath := filepath.Join(unsafeMarkerMode, migrationPreviewMarkerName)
	if err := os.WriteFile(unsafeMarkerPath, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// umask (e.g. 077) may mask os.WriteFile's mode; set the fixture mode
	// explicitly so the unsafe-marker branch is exercised under any umask.
	if err := os.Chmod(unsafeMarkerPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(unsafeMarkerPath); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("unsafe marker fixture mode = %v err=%v, want 0644", info, err)
	}
	outsideMarker := filepath.Join(t.TempDir(), "outside-marker")
	if err := os.WriteFile(outsideMarker, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkMarkerDir := filepath.Join(migrationWorkRoot(), "work-"+strings.Repeat("d", 48))
	if err := os.Mkdir(symlinkMarkerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideMarker, filepath.Join(symlinkMarkerDir, migrationPreviewMarkerName)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	for _, path := range []string{noMarker, corruptMarker, unsafeMarkerMode, symlinkMarkerDir} {
		_ = os.Chtimes(path, oldTime, oldTime)
	}

	// Advance clock beyond preview expiry + orphan grace; status triggers cleanup.
	now = time.Unix(sess.ExpiresAt.Unix()+int64(migrationPreviewOrphanGrace/time.Second)+60, 0)
	if _, err := svc.GetStatus(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(expiredWork); !os.IsNotExist(err) {
		t.Fatalf("expired orphan preview workdir was not removed: %v", err)
	}
	for _, path := range []string{keepTarget, keepSafety, keepUnrelated, noMarker, corruptMarker, unsafeMarkerMode, symlinkMarkerDir} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("orphan cleanup removed protected entry %s: %v", path, err)
		}
	}
	if data, err := os.ReadFile(outsideMarker); err != nil || string(data) != "1" {
		t.Fatalf("symlink marker target was modified: %q err=%v", data, err)
	}

	// Active session workdir is never removed even if its marker looks old.
	now = time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	view2, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "snapshot", TargetKind: "sqlite", IncludeHistory: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess2 := sessionForTest(t, view2.MigrationID)
	if sess2 == nil {
		t.Fatal("second pending session missing")
	}
	oldMarker := filepath.Join(sess2.WorkDir, migrationPreviewMarkerName)
	if err := os.WriteFile(oldMarker, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(int64(2*migrationPreviewOrphanGrace/time.Second)+100, 0)
	if _, err := svc.GetStatus(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sess2.WorkDir); err != nil {
		t.Fatalf("active preview workdir removed by orphan cleanup: %v", err)
	}
	if err := svc.CancelMigration(migrationAdminID(t), view2.MigrationID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sess2.WorkDir); !os.IsNotExist(err) {
		t.Fatalf("cancelled preview workdir remained: %v", err)
	}
	if _, err := os.Stat(keepUnrelated); err != nil {
		t.Fatalf("protected unrelated work-root entry was removed: %v", err)
	}
	_ = dir
}
