package service

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func initAdminTestDB(t *testing.T) {
	t.Helper()
	// The shared dual-backend helper only sets SUI_DB_FOLDER for SQLite; set it
	// here too so PostgreSQL subtests get their own managed backups directory.
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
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
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
}

func seedAdminTestData(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	for _, name := range []string{"alice", "bob"} {
		c := &model.Client{
			Name: name, Enable: true,
			Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
			Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
		}
		if err := db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := db.Create(&model.Stats{
			Resource: "user", Tag: "alice", DateTime: int64(60 + i), Direction: i%2 == 0, Traffic: int64(10 + i),
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&model.Changes{DateTime: 1, Actor: "admin", Key: "clients", Action: "new", Obj: json.RawMessage(`"alice"`)}).Error; err != nil {
		t.Fatal(err)
	}
}

func countManagedFiles(t *testing.T, kind string) int64 {
	t.Helper()
	files, err := listManagedBackupFiles()
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, f := range files {
		if kind == "" || f.Info.Kind == kind {
			n++
		}
	}
	return n
}

func TestDatabaseAdminStatusAndBackupBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		seedAdminTestData(t)
		dbType, err := config.GetDBType()
		if err != nil {
			t.Fatal(err)
		}

		svc := &DatabaseAdminService{}
		status, err := svc.GetStatus()
		if err != nil {
			t.Fatalf("GetStatus: %v", err)
		}
		if status.Engine.Type != dbType || !status.Engine.Connected {
			t.Fatalf("engine = %+v, want connected %s", status.Engine, dbType)
		}
		if status.Engine.ServerVersion == "" || status.Engine.DatabaseName == "" {
			t.Fatalf("engine missing version/name: %+v", status.Engine)
		}
		if status.Engine.SchemaVersion != config.GetVersion() {
			t.Fatalf("schemaVersion = %q, want %q", status.Engine.SchemaVersion, config.GetVersion())
		}
		if status.Capacity.Clients != 2 || status.Capacity.PanelUsers != 1 || status.Capacity.StatsRows != 3 {
			t.Fatalf("counts = %+v", status.Capacity)
		}
		if status.Capacity.DatabaseBytes <= 0 || status.Capacity.DiskBytes <= 0 {
			t.Fatalf("capacity bytes not measured: %+v", status.Capacity)
		}
		if status.Caliber.DatabaseBytes == "" || status.Caliber.Counts == "" || status.Caliber.ManagedBackups == "" {
			t.Fatalf("caliber missing: %+v", status.Caliber)
		}
		if !status.Restore.SameBackendRestore || !status.Restore.RequiresPreview || !status.Restore.CrossDatabaseMigration || len(status.Restore.MigrationTargets) != 2 {
			t.Fatalf("restore capabilities = %+v", status.Restore)
		}
		if status.Scheduled.Enabled || status.Scheduled.Time != defaultScheduledBackupTime ||
			status.Scheduled.Retention != defaultScheduledRetention || status.Scheduled.LastStatus != "never" {
			t.Fatalf("schedule defaults = %+v", status.Scheduled)
		}
		if status.LastBackup.Status != "never" || len(status.Backups) != 0 {
			t.Fatalf("fresh backup state = %+v backups=%+v", status.LastBackup, status.Backups)
		}

		// Excluding history: stats table is excluded and restoring keeps stats.
		withoutStats, err := svc.BackupNow(false)
		if err != nil {
			t.Fatalf("BackupNow(false): %v", err)
		}
		if withoutStats.Kind != backupKindManual || !managedBackupNameRe.MatchString(withoutStats.ID) || withoutStats.SizeBytes <= 0 {
			t.Fatalf("manual backup info = %+v", withoutStats)
		}
		path, err := svc.ManagedBackupPath(withoutStats.ID)
		if err != nil {
			t.Fatalf("ManagedBackupPath: %v", err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("backup permissions = %o, want 600", st.Mode().Perm())
		}
		manifest, err := database.InspectBackup(path)
		if err != nil {
			t.Fatalf("InspectBackup(manual without stats): %v", err)
		}
		if manifest.DBType != dbType || manifest.SchemaVersion != config.GetVersion() {
			t.Fatalf("manifest = %+v", manifest)
		}
		if len(manifest.Excluded) != 1 || manifest.Excluded[0] != "stats" {
			t.Fatalf("manifest excluded = %v, want [stats]", manifest.Excluded)
		}
		for _, table := range manifest.Tables {
			if table.Name == "stats" {
				t.Fatal("stats table was included despite includeHistory=false")
			}
		}

		// Including history: stats rows are part of the container.
		withStats, err := svc.BackupNow(true)
		if err != nil {
			t.Fatalf("BackupNow(true): %v", err)
		}
		statsPath, err := svc.ManagedBackupPath(withStats.ID)
		if err != nil {
			t.Fatal(err)
		}
		manifest, err = database.InspectBackup(statsPath)
		if err != nil {
			t.Fatalf("InspectBackup(with stats): %v", err)
		}
		if len(manifest.Excluded) != 0 {
			t.Fatalf("manifest excluded = %v, want none", manifest.Excluded)
		}
		var statsRows int64 = -1
		for _, table := range manifest.Tables {
			if table.Name == "stats" {
				statsRows = table.Rows
			}
		}
		if statsRows != 3 {
			t.Fatalf("stats rows in backup = %d, want 3", statsRows)
		}

		status, err = svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Capacity.ManagedBackupCount != 2 || status.Capacity.ManagedBackupBytes <= 0 || len(status.Backups) != 2 {
			t.Fatalf("status after backups = %+v backups=%+v", status.Capacity, status.Backups)
		}
		if status.LastBackup.Status != "success" || status.LastBackup.FileID != withStats.ID || !status.LastBackup.IncludesHistory || status.LastBackup.Trigger != backupKindManual {
			t.Fatalf("last backup = %+v", status.LastBackup)
		}

		// Internal schedule/result rows must not leak into the operator settings form.
		all, err := (&SettingService{}).GetAllSetting()
		if err != nil {
			t.Fatal(err)
		}
		for key := range *all {
			if strings.HasPrefix(key, "scheduledBackup") || strings.HasPrefix(key, "databaseAdmin") {
				t.Fatalf("internal backup row %q leaked into GetAllSetting", key)
			}
		}

		// The same managed .suibak must be directly restorable.
		db := database.GetDB()
		if err := db.Where("name = ?", "alice").Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Client{Name: "mutant", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackup(statsPath); err != nil {
			t.Fatalf("RestoreBackup(managed backup): %v", err)
		}
		var clients, stats int64
		db.Model(&model.Client{}).Count(&clients)
		db.Model(&model.Stats{}).Count(&stats)
		if clients != 2 || stats != 3 {
			t.Fatalf("after restore clients=%d stats=%d, want 2/3", clients, stats)
		}
		var mutant int64
		db.Model(&model.Client{}).Where("name = ?", "mutant").Count(&mutant)
		if mutant != 0 {
			t.Fatal("mutant client survived restore")
		}

		// Status JSON must not include the connection string or database secrets.
		encoded, _ := json.Marshal(status)
		if dsn, e := config.GetDBDSN(); e == nil && dsn != "" && strings.Contains(string(encoded), dsn) {
			t.Fatal("status response leaked the database DSN")
		}
	})
}

func TestSanitizeDatabaseError(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	dsn := "postgres://sui:topsecret@db.example:5432/sui?sslmode=disable"
	t.Setenv("SUI_DB_DSN", dsn)
	msg := SanitizeDatabaseError(errors.New("connect " + dsn + " password=topsecret failed"))
	if strings.Contains(msg, "topsecret") || strings.Contains(msg, dsn) {
		t.Fatalf("secret survived sanitization: %s", msg)
	}
	if !strings.Contains(msg, "[redacted]") {
		t.Fatalf("expected redaction marker, got %q", msg)
	}
}

func TestDatabaseAdminScheduleControlledClockBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		seedAdminTestData(t)

		now := time.Date(2026, 1, 15, 18, 59, 0, 0, time.UTC) // 02:59 Asia/Shanghai
		svc := &DatabaseAdminService{Now: func() time.Time { return now }}

		// Invalid input must be rejected without changing stored config.
		for _, bad := range []ScheduledBackupUpdate{
			{Enabled: true, Time: "24:00", Timezone: "UTC", Retention: 7},
			{Enabled: true, Time: "3:00", Timezone: "UTC", Retention: 7},
			{Enabled: true, Time: "03:00", Timezone: "", Retention: 7},
			{Enabled: true, Time: "03:00", Timezone: "Mars/Phobos", Retention: 7},
			{Enabled: true, Time: "03:00", Timezone: "UTC", Retention: 0},
			{Enabled: true, Time: "03:00", Timezone: "UTC", Retention: 101},
		} {
			if _, err := svc.SaveSchedule(bad); err == nil {
				t.Fatalf("SaveSchedule(%+v) accepted invalid input", bad)
			}
		}

		cfg, err := svc.SaveSchedule(ScheduledBackupUpdate{
			Enabled: true, Time: "03:00", Timezone: "Asia/Shanghai", Retention: 2, IncludeHistory: false,
		})
		if err != nil {
			t.Fatalf("SaveSchedule: %v", err)
		}
		wantRun := time.Date(2026, 1, 15, 19, 0, 0, 0, time.UTC) // 03:00 Jan 16 Shanghai
		if !cfg.Enabled || cfg.Time != "03:00" || cfg.Timezone != "Asia/Shanghai" || cfg.Retention != 2 || cfg.IncludeHistory {
			t.Fatalf("saved config = %+v", cfg)
		}
		if cfg.NextRunAt != wantRun.Unix() {
			t.Fatalf("nextRun = %s, want %s", time.Unix(cfg.NextRunAt, 0).UTC(), wantRun)
		}

		// Persisted values are present in the settings table and hidden from the settings API.
		var row model.Setting
		if err := database.GetDB().Where("key = ?", scheduledTimeKey).First(&row).Error; err != nil || row.Value != "03:00" {
			t.Fatalf("persisted time row = %+v err=%v", row, err)
		}
		all, _ := (&SettingService{}).GetAllSetting()
		if _, leaked := (*all)[scheduledEnabledKey]; leaked {
			t.Fatal("scheduled backup setting leaked into operator settings")
		}

		// Before due: nothing runs.
		now = wantRun.Add(-time.Second)
		ran, info, err := svc.RunScheduledBackup()
		if err != nil || ran || info != nil {
			t.Fatalf("before due: ran=%v info=%+v err=%v", ran, info, err)
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 0 {
			t.Fatalf("backups before due = %d", n)
		}

		// At due: exactly one backup, next run advances one day.
		now = wantRun
		ran, info, err = svc.RunScheduledBackup()
		if err != nil || !ran || info == nil || info.Kind != backupKindScheduled {
			t.Fatalf("at due: ran=%v info=%+v err=%v", ran, info, err)
		}
		status, err := svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Scheduled.LastStatus != "success" || status.Scheduled.LastSuccessFileID != info.ID ||
			status.Scheduled.LastSuccessAt != now.Unix() || status.Scheduled.LastError != "" {
			t.Fatalf("scheduled result = %+v", status.Scheduled)
		}
		wantNext := wantRun.AddDate(0, 0, 1)
		if status.Scheduled.NextRunAt != wantNext.Unix() {
			t.Fatalf("next after run = %s, want %s", time.Unix(status.Scheduled.NextRunAt, 0).UTC(), wantNext)
		}
		if status.LastBackup.Status != "success" || status.LastBackup.Trigger != backupKindScheduled || status.LastBackup.FileID != info.ID {
			t.Fatalf("overall last backup = %+v", status.LastBackup)
		}
		path, err := svc.ManagedBackupPath(info.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.InspectBackup(path); err != nil {
			t.Fatalf("scheduled backup invalid: %v", err)
		}

		// Simulated restart: a new service instance sees persisted config and
		// next run, and does not rerun before it is due.
		svc2 := &DatabaseAdminService{Now: func() time.Time { return now }}
		status2, err := svc2.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status2.Scheduled.NextRunAt != wantNext.Unix() || status2.Scheduled.LastSuccessFileID != info.ID {
			t.Fatalf("after restart schedule = %+v", status2.Scheduled)
		}
		now = wantNext.Add(-time.Minute)
		if ran, _, err := svc2.RunScheduledBackup(); err != nil || ran {
			t.Fatalf("after restart before due ran=%v err=%v", ran, err)
		}

		// Missed periods while stopped: run once and snap forward, no replay storm.
		now = wantRun.Add(72*time.Hour + time.Hour) // Jan 18 20:00 UTC = Jan 19 04:00 Shanghai
		ran, info2, err := svc2.RunScheduledBackup()
		if err != nil || !ran || info2 == nil {
			t.Fatalf("missed-period run: ran=%v info=%+v err=%v", ran, info2, err)
		}
		if info2.CreatedAt != now.Unix() {
			t.Fatalf("createdAt = %d, want %d", info2.CreatedAt, now.Unix())
		}
		status2, _ = svc2.GetStatus()
		wantSnap := time.Date(2026, 1, 19, 19, 0, 0, 0, time.UTC) // Jan 20 03:00 Shanghai
		if status2.Scheduled.NextRunAt != wantSnap.Unix() {
			t.Fatalf("snapped nextRun = %s, want %s", time.Unix(status2.Scheduled.NextRunAt, 0).UTC(), wantSnap)
		}

		// Disabling clears the next run and prevents execution.
		disabled, err := svc2.SaveSchedule(ScheduledBackupUpdate{
			Enabled: false, Time: "03:00", Timezone: "Asia/Shanghai", Retention: 2, IncludeHistory: false,
		})
		if err != nil {
			t.Fatalf("disable schedule: %v", err)
		}
		if disabled.Enabled || disabled.NextRunAt != 0 {
			t.Fatalf("disabled schedule = %+v", disabled)
		}
		if ran, _, err := svc2.RunScheduledBackup(); err != nil || ran {
			t.Fatalf("disabled run ran=%v err=%v", ran, err)
		}
	})
}

func TestDatabaseAdminScheduleFailureAndRotation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		seedAdminTestData(t)

		now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		svc := &DatabaseAdminService{Now: func() time.Time { return now }}
		if _, err := svc.SaveSchedule(ScheduledBackupUpdate{
			Enabled: true, Time: "00:00", Timezone: "UTC", Retention: 2, IncludeHistory: false,
		}); err != nil {
			t.Fatal(err)
		}
		// Saving at exactly 00:00 arms the next day; day 2 and day 3 succeed.
		now = now.AddDate(0, 0, 1)
		for day := 0; day < 2; day++ {
			ran, _, err := svc.RunScheduledBackup()
			if err != nil || !ran {
				t.Fatalf("day %d run ran=%v err=%v", day+1, ran, err)
			}
			now = now.AddDate(0, 0, 1)
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 2 {
			t.Fatalf("scheduled files = %d, want 2", n)
		}
		manual, err := svc.BackupNow(false)
		if err != nil {
			t.Fatalf("manual backup: %v", err)
		}
		// A pre-restore safety backup and an unrelated manual file in the same
		// directory must never be touched by scheduled rotation.
		dir, err := ensureManagedBackupDir()
		if err != nil {
			t.Fatal(err)
		}
		preRestorePath := filepath.Join(dir, "pre-restore-keepme.suibak")
		if err := os.WriteFile(preRestorePath, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Day 3 failure: old backups stay, schedule advances, error is sanitized.
		previousBuild := buildBackupForAdmin
		buildBackupForAdmin = func(w io.Writer, exclude string) (database.BackupManifest, error) {
			return database.BackupManifest{}, errors.New("injected failure postgres://u:topsecret@h/db password=topsecret")
		}
		ran, info, failErr := svc.RunScheduledBackup()
		buildBackupForAdmin = previousBuild
		if !ran || info != nil || failErr == nil {
			t.Fatalf("failed run ran=%v info=%+v err=%v", ran, info, failErr)
		}
		if strings.Contains(failErr.Error(), "topsecret") {
			t.Fatalf("failure leaked secret: %s", failErr.Error())
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 2 {
			t.Fatalf("rotation ran on failure: scheduled files = %d, want 2", n)
		}
		status, err := svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Scheduled.LastStatus != "failed" || status.Scheduled.LastError == "" ||
			strings.Contains(status.Scheduled.LastError, "topsecret") {
			t.Fatalf("failed schedule state = %+v", status.Scheduled)
		}
		if status.Scheduled.LastSuccessFileID == "" {
			t.Fatal("last successful scheduled file was cleared by a failed run")
		}
		if status.LastBackup.Status != "failed" || status.LastBackup.Error == "" || status.LastBackup.Trigger != backupKindScheduled {
			t.Fatalf("overall last backup after failure = %+v", status.LastBackup)
		}
		if status.Scheduled.NextRunAt != now.AddDate(0, 0, 1).Unix() {
			t.Fatalf("nextRun after failure = %d, want %d", status.Scheduled.NextRunAt, now.AddDate(0, 0, 1).Unix())
		}
		if _, err := os.Stat(preRestorePath); err != nil {
			t.Fatalf("pre-restore file was removed by failure: %v", err)
		}

		// Reduce retention to 1; a failed run still must not rotate.
		if _, err := svc.SaveSchedule(ScheduledBackupUpdate{
			Enabled: true, Time: "00:00", Timezone: "UTC", Retention: 1, IncludeHistory: false,
		}); err != nil {
			t.Fatal(err)
		}
		now = now.AddDate(0, 0, 1)
		buildBackupForAdmin = func(w io.Writer, exclude string) (database.BackupManifest, error) {
			return database.BackupManifest{}, errors.New("still failing")
		}
		ran, _, failErr = svc.RunScheduledBackup()
		buildBackupForAdmin = previousBuild
		if !ran || failErr == nil {
			t.Fatalf("second failed run ran=%v err=%v", ran, failErr)
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 2 {
			t.Fatalf("rotation ran on second failure: scheduled files = %d, want 2", n)
		}

		// Next day succeeds: rotation keeps only the newest 1 scheduled file,
		// leaving manual and pre-restore files alone.
		now = now.AddDate(0, 0, 1)
		ran, newest, err := svc.RunScheduledBackup()
		if err != nil || !ran || newest == nil {
			t.Fatalf("successful run ran=%v info=%+v err=%v", ran, newest, err)
		}
		files, err := listManagedBackupFiles()
		if err != nil {
			t.Fatal(err)
		}
		var scheduled []ManagedBackupInfo
		var sawManual bool
		for _, f := range files {
			if f.Info.Kind == backupKindScheduled {
				scheduled = append(scheduled, f.Info)
			}
			if f.Info.ID == manual.ID {
				sawManual = true
			}
		}
		if len(scheduled) != 1 || scheduled[0].ID != newest.ID {
			t.Fatalf("scheduled files after rotation = %+v, want only %s", scheduled, newest.ID)
		}
		if !sawManual {
			t.Fatal("manual backup was removed by scheduled rotation")
		}
		if _, err := os.Stat(preRestorePath); err != nil {
			t.Fatalf("pre-restore file was removed by rotation: %v", err)
		}
	})
}

func TestDatabaseAdminOperationLockBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		seedAdminTestData(t)
		svc := &DatabaseAdminService{}

		first, err := svc.BackupNow(false)
		if err != nil {
			t.Fatalf("initial backup: %v", err)
		}

		// Manual backup while the maintenance lock is held is rejected and
		// does not overwrite the last successful result.
		if err := WithDatabaseOperation(func() error {
			if _, err := svc.BackupNow(true); !errors.Is(err, ErrDatabaseOperationInProgress) {
				t.Fatalf("BackupNow under lock error = %v, want busy", err)
			}
			ran, _, err := svc.RunScheduledBackup()
			if err != nil && !errors.Is(err, ErrDatabaseOperationInProgress) {
				t.Fatalf("RunScheduledBackup under lock error = %v", err)
			}
			if ran {
				t.Fatal("RunScheduledBackup ran while lock was held")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Real overlapping manual backups: block the first in verification,
		// then ensure the second fails with busy instead of writing another file.
		started := make(chan struct{})
		release := make(chan struct{})
		previousInspect := inspectBackupForAdmin
		inspectBackupForAdmin = func(path string) (*database.BackupManifest, error) {
			close(started)
			<-release
			return previousInspect(path)
		}
		done := make(chan error, 1)
		go func() {
			_, err := svc.BackupNow(false)
			done <- err
		}()
		<-started
		if _, err := svc.BackupNow(false); !errors.Is(err, ErrDatabaseOperationInProgress) {
			t.Fatalf("overlapping BackupNow error = %v, want busy", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first concurrent BackupNow failed: %v", err)
		}
		inspectBackupForAdmin = previousInspect

		status, err := svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Capacity.ManagedBackupCount != 2 {
			t.Fatalf("managed backups = %d, want 2 (initial + one concurrent)", status.Capacity.ManagedBackupCount)
		}
		sawFirst := false
		for _, b := range status.Backups {
			if b.ID == first.ID {
				sawFirst = true
			}
		}
		if !sawFirst {
			t.Fatalf("initial backup missing from list: %+v", status.Backups)
		}
	})
}

func TestDatabaseAdminManagedBackupPathValidationBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		svc := &DatabaseAdminService{}
		info, err := svc.BackupNow(false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ManagedBackupPath(info.ID); err != nil {
			t.Fatalf("valid managed id rejected: %v", err)
		}
		for _, id := range []string{
			"", "../s-ui.db", "/etc/passwd", "manual-1-aaaaaaaaaaaaaaaa.suibak/../x",
			"manual-1-zzzzzzzzzzzzzzzz.suibak", "pre-restore-keep.suibak", "scheduled-1-aaaaaaaaaaaaaaaa.suibak",
		} {
			if _, err := svc.ManagedBackupPath(id); err == nil {
				t.Fatalf("ManagedBackupPath(%q) accepted invalid id", id)
			}
		}
		// A symlink with a valid own name must still be rejected.
		dir, err := ensureManagedBackupDir()
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "outside.suibak")
		if err := os.WriteFile(target, []byte("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkName := "manual-1-aaaaaaaaaaaaaaaa.suibak"
		if err := os.Symlink(target, filepath.Join(dir, linkName)); err == nil {
			if _, err := svc.ManagedBackupPath(linkName); err == nil {
				t.Fatal("symlink accepted as managed backup")
			}
		}
	})
}

func TestScheduledBackupSkipsWhileLockedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		seedAdminTestData(t)
		now := time.Date(2026, 3, 1, 2, 59, 0, 0, time.UTC)
		svc := &DatabaseAdminService{Now: func() time.Time { return now }}
		cfg, err := svc.SaveSchedule(ScheduledBackupUpdate{
			Enabled: true, Time: "03:00", Timezone: "UTC", Retention: 2, IncludeHistory: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = time.Unix(cfg.NextRunAt, 0).UTC()

		if err := WithDatabaseOperation(func() error {
			ran, info, err := svc.RunScheduledBackup()
			if ran || info != nil || !errors.Is(err, ErrDatabaseOperationInProgress) {
				t.Fatalf("locked scheduled run ran=%v info=%+v err=%v", ran, info, err)
			}
			status, err := svc.GetStatus()
			if err != nil {
				return err
			}
			if status.Scheduled.NextRunAt != cfg.NextRunAt {
				t.Fatalf("nextRun changed while locked: %d -> %d", cfg.NextRunAt, status.Scheduled.NextRunAt)
			}
			if n := countManagedFiles(t, backupKindScheduled); n != 0 {
				t.Fatalf("scheduled backup ran while lock held: %d files", n)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// On the next tick after the lock is free the still-due schedule runs.
		ran, info, err := svc.RunScheduledBackup()
		if err != nil || !ran || info == nil {
			t.Fatalf("scheduled run after unlock ran=%v info=%+v err=%v", ran, info, err)
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 1 {
			t.Fatalf("scheduled files = %d, want 1", n)
		}
		status, err := svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Scheduled.NextRunAt <= now.Unix() {
			t.Fatalf("nextRun did not advance after success: %d", status.Scheduled.NextRunAt)
		}
	})
}

func TestScheduledBackupVerifyFailureDoesNotRotateBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		initAdminTestDB(t)
		seedAdminTestData(t)
		now := time.Date(2026, 4, 1, 2, 59, 0, 0, time.UTC)
		svc := &DatabaseAdminService{Now: func() time.Time { return now }}
		cfg, err := svc.SaveSchedule(ScheduledBackupUpdate{
			Enabled: true, Time: "03:00", Timezone: "UTC", Retention: 2, IncludeHistory: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		now = time.Unix(cfg.NextRunAt, 0).UTC()
		ran, first, err := svc.RunScheduledBackup()
		if err != nil || !ran || first == nil {
			t.Fatalf("day1 run ran=%v info=%+v err=%v", ran, first, err)
		}

		now = now.AddDate(0, 0, 1)
		previousInspect := inspectBackupForAdmin
		inspectBackupForAdmin = func(path string) (*database.BackupManifest, error) {
			return nil, errors.New("checksum mismatch during verify")
		}
		ran, info, verifyErr := svc.RunScheduledBackup()
		inspectBackupForAdmin = previousInspect
		if !ran || info != nil || verifyErr == nil {
			t.Fatalf("verify failure run ran=%v info=%+v err=%v", ran, info, verifyErr)
		}
		if n := countManagedFiles(t, backupKindScheduled); n != 1 {
			t.Fatalf("scheduled files after verify failure = %d, want 1", n)
		}
		dir, err := ensureManagedBackupDir()
		if err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".tmp-") {
				t.Fatalf("temporary backup left behind: %s", entry.Name())
			}
		}
		status, err := svc.GetStatus()
		if err != nil {
			t.Fatal(err)
		}
		if status.Scheduled.LastStatus != "failed" || status.Scheduled.LastSuccessFileID != first.ID {
			t.Fatalf("scheduled state after verify failure = %+v", status.Scheduled)
		}
	})
}
