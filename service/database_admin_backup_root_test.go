package service

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
)

func writePrivateFixture(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	// os.WriteFile applies the process umask; set fixture mode explicitly so
	// assertions are independent of umask.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != mode {
		t.Fatalf("fixture %s mode = %v err=%v, want %o", filepath.Base(path), info, err, mode)
	}
}

func buildManagedBackupSample(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := database.BuildBackup(&buf, ""); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertExternalSamplesUntouched(t *testing.T, dir string, modes map[string]os.FileMode, mode os.FileMode, want map[string][]byte) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != mode {
		t.Fatalf("external directory mode = %v err=%v, want %o", info, err, mode)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Fatalf("external directory entries = %d (%v), want %d", len(entries), entries, len(want))
	}
	for name, content := range want {
		path := filepath.Join(dir, name)
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("external sample %s missing: %v", name, err)
		}
		if !bytes.Equal(got, content) {
			t.Fatalf("external sample %s content changed", name)
		}
		st, err := os.Lstat(path)
		if err != nil || st.Mode().Perm() != modes[name] {
			t.Fatalf("external sample %s mode = %v err=%v, want %o", name, st, err, modes[name])
		}
	}
}

func TestManagedBackupSymlinkRootRejectedWithoutReadingOrDeletingExternalFiles(t *testing.T) {
	for _, externalMode := range []os.FileMode{0o755, 0o700} {
		t.Run(externalMode.String(), func(t *testing.T) {
			dir := setupMigrationSQLiteCurrent(t)
			seedMigrationSource(t)
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			base := t.TempDir()
			outside := filepath.Join(base, "outside-backups")
			if err := os.Mkdir(outside, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(outside, externalMode); err != nil {
				t.Fatal(err)
			}
			sample := buildManagedBackupSample(t)
			manualName := "manual-1768500000000000000-0123456789abcdef.suibak"
			schedOld := "scheduled-1768500000000000001-0123456789abcdef.suibak"
			schedNew := "scheduled-1768500000000000002-0123456789abcdef.suibak"
			modes := map[string]os.FileMode{manualName: 0o600, schedOld: 0o600, schedNew: 0o600}
			contents := map[string][]byte{manualName: sample, schedOld: sample, schedNew: sample}
			for name, data := range contents {
				writePrivateFixture(t, filepath.Join(outside, name), data, 0o600)
			}
			if err := os.Symlink(outside, managedBackupDir()); err != nil {
				t.Skipf("symlink unavailable: %v", err)
			}

			svc := &DatabaseAdminService{}
			if _, err := svc.BackupNow(false); err == nil {
				t.Fatal("manual backup accepted symlinked managed backup root")
			}
			now := time.Date(2026, 7, 1, 2, 59, 0, 0, time.UTC)
			schedSvc := &DatabaseAdminService{Now: func() time.Time { return now }}
			cfg, err := schedSvc.SaveSchedule(ScheduledBackupUpdate{
				Enabled: true, Time: "03:00", Timezone: "UTC", Retention: 1, IncludeHistory: false,
			})
			if err != nil {
				t.Fatal(err)
			}
			now = time.Unix(cfg.NextRunAt, 0).UTC()
			if ran, _, err := schedSvc.RunScheduledBackup(); err == nil || !ran {
				t.Fatalf("scheduled backup through symlink root ran=%v err=%v", ran, err)
			}
			if _, err := listManagedBackupFiles(); err == nil {
				t.Fatal("listing accepted symlinked managed backup root")
			}
			if warning := rotateScheduledBackups(1); warning == "" {
				t.Fatal("rotation did not report unsafe managed backup root")
			}
			if _, err := svc.ManagedBackupPath(manualName); err == nil {
				t.Fatal("ManagedBackupPath accepted symlinked root")
			}
			if f, _, err := svc.OpenManagedBackup(manualName); err == nil {
				f.Close()
				t.Fatal("OpenManagedBackup accepted symlinked root")
			}
			if _, err := svc.PreflightMigration(MigrationPreflightRequest{
				ActorID: migrationAdminID(t), SourceKind: "backup", BackupID: manualName, TargetKind: "sqlite", IncludeHistory: true,
			}); err == nil {
				t.Fatal("migration preflight accepted backup from symlinked root")
			}
			if _, err := svc.GetStatus(); err == nil {
				t.Fatal("status accepted symlinked managed backup root")
			}

			rootInfo, err := os.Lstat(managedBackupDir())
			if err != nil || rootInfo.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("backup root symlink was changed/removed: %v err=%v", rootInfo, err)
			}
			parentInfo, err := os.Stat(dir)
			if err != nil || parentInfo.Mode().Perm() != 0o755 {
				t.Fatalf("parent data folder mode changed: %v err=%v", parentInfo, err)
			}
			assertExternalSamplesUntouched(t, outside, modes, externalMode, contents)
			assertNoMigrationWorkFiles(t, dir)
		})
	}
}

func TestManagedBackupUnsafeRealRootRejectedWithoutChmod(t *testing.T) {
	t.Run("0755 root", func(t *testing.T) {
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(managedBackupDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(managedBackupDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		sample := buildManagedBackupSample(t)
		manualName := "manual-1768500000000000000-0123456789abcdef.suibak"
		writePrivateFixture(t, filepath.Join(managedBackupDir(), manualName), sample, 0o600)
		svc := &DatabaseAdminService{}
		if _, err := svc.BackupNow(false); err == nil {
			t.Fatal("manual backup accepted 0755 backup root")
		}
		if _, err := listManagedBackupFiles(); err == nil {
			t.Fatal("list accepted 0755 backup root")
		}
		if warning := rotateScheduledBackups(1); warning == "" {
			t.Fatal("rotation accepted 0755 backup root")
		}
		if _, err := svc.ManagedBackupPath(manualName); err == nil {
			t.Fatal("ManagedBackupPath accepted 0755 backup root")
		}
		if _, _, err := svc.OpenManagedBackup(manualName); err == nil {
			t.Fatal("OpenManagedBackup accepted 0755 backup root")
		}
		if _, err := svc.PreflightMigration(MigrationPreflightRequest{
			ActorID: migrationAdminID(t), SourceKind: "backup", BackupID: manualName, TargetKind: "sqlite", IncludeHistory: true,
		}); err == nil {
			t.Fatal("preflight accepted backup from 0755 root")
		}
		rootInfo, _ := os.Stat(managedBackupDir())
		if rootInfo.Mode().Perm() != 0o755 {
			t.Fatalf("unsafe backup root was chmodded to %o", rootInfo.Mode().Perm())
		}
		parentInfo, _ := os.Stat(dir)
		if parentInfo.Mode().Perm() != 0o755 {
			t.Fatalf("parent data folder mode changed to %o", parentInfo.Mode().Perm())
		}
		got, err := os.ReadFile(filepath.Join(managedBackupDir(), manualName))
		if err != nil || !bytes.Equal(got, sample) {
			t.Fatalf("sample inside unsafe root was modified/removed: err=%v", err)
		}
		assertNoMigrationWorkFiles(t, dir)
	})

	t.Run("regular file root", func(t *testing.T) {
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		writePrivateFixture(t, managedBackupDir(), []byte("not-a-directory"), 0o644)
		svc := &DatabaseAdminService{}
		if _, err := svc.BackupNow(false); err == nil {
			t.Fatal("manual backup accepted file at backup root")
		}
		if _, err := listManagedBackupFiles(); err == nil {
			t.Fatal("list accepted file at backup root")
		}
		if _, err := svc.ManagedBackupPath("manual-1768500000000000000-0123456789abcdef.suibak"); err == nil {
			t.Fatal("ManagedBackupPath accepted file at backup root")
		}
		info, err := os.Lstat(managedBackupDir())
		if err != nil || info.Mode().Perm() != 0o644 || !info.Mode().IsRegular() {
			t.Fatalf("file at backup root was changed: %v err=%v", info, err)
		}
		_ = dir
	})
}

func TestManagedBackupSymlinkFileSkippedNeverReadOrDeleted(t *testing.T) {
	dir := setupMigrationSQLiteCurrent(t)
	seedMigrationSource(t)
	if err := os.Mkdir(managedBackupDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside-sample.suibak")
	sample := buildManagedBackupSample(t)
	writePrivateFixture(t, outside, sample, 0o600)
	sampleName := "manual-1768500000000000000-0123456789abcdef.suibak"
	schedName := "scheduled-1768500000000000001-0123456789abcdef.suibak"
	if err := os.Symlink(outside, filepath.Join(managedBackupDir(), sampleName)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(managedBackupDir(), schedName)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	files, err := listManagedBackupFiles()
	if err != nil {
		t.Fatalf("list with symlink entries: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("symlink backup files were listed: %+v", files)
	}
	svc := &DatabaseAdminService{}
	if _, err := svc.ManagedBackupPath(sampleName); err == nil {
		t.Fatal("ManagedBackupPath accepted symlink file")
	}
	if f, _, err := svc.OpenManagedBackup(sampleName); err == nil {
		f.Close()
		t.Fatal("OpenManagedBackup accepted symlink file")
	}
	if _, err := svc.PreflightMigration(MigrationPreflightRequest{
		ActorID: migrationAdminID(t), SourceKind: "backup", BackupID: sampleName, TargetKind: "sqlite", IncludeHistory: true,
	}); err == nil {
		t.Fatal("preflight accepted symlink backup file")
	}
	if warning := rotateScheduledBackups(0); warning != "" {
		t.Fatalf("rotation warning for symlink-only root: %s", warning)
	}
	for _, name := range []string{sampleName, schedName} {
		info, err := os.Lstat(filepath.Join(managedBackupDir(), name))
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink backup entry %s was removed/changed: %v err=%v", name, info, err)
		}
	}
	assertExternalSamplesUntouched(t, filepath.Dir(outside), map[string]os.FileMode{filepath.Base(outside): 0o600}, 0o700, map[string][]byte{filepath.Base(outside): sample})
	assertNoMigrationWorkFiles(t, dir)

	// Normal manual backup inside the valid private root still works and does
	// not touch the symlink or its external target.
	info, err := svc.BackupNow(false)
	if err != nil {
		t.Fatalf("normal backup with symlink entries present: %v", err)
	}
	if _, err := svc.ManagedBackupPath(info.ID); err != nil {
		t.Fatalf("new normal backup not readable: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(managedBackupDir(), sampleName)); err != nil {
		t.Fatalf("symlink entry changed after normal backup: %v", err)
	}
	assertExternalSamplesUntouched(t, filepath.Dir(outside), map[string]os.FileMode{filepath.Base(outside): 0o600}, 0o700, map[string][]byte{filepath.Base(outside): sample})
}

func TestManagedBackupReadDoesNotCreateRootAndParentModesPreserved(t *testing.T) {
	t.Run("read operations do not create root", func(t *testing.T) {
		dir := setupMigrationSQLiteCurrent(t)
		seedMigrationSource(t)
		if _, err := os.Stat(managedBackupDir()); !os.IsNotExist(err) {
			t.Fatalf("backup root exists before backup: %v", err)
		}
		if files, err := listManagedBackupFiles(); err != nil || len(files) != 0 {
			t.Fatalf("list on absent root files=%v err=%v", files, err)
		}
		if _, err := os.Stat(managedBackupDir()); !os.IsNotExist(err) {
			t.Fatalf("list created backup root: %v", err)
		}
		svc := &DatabaseAdminService{}
		if _, err := svc.ManagedBackupPath("manual-1768500000000000000-0123456789abcdef.suibak"); err == nil {
			t.Fatal("ManagedBackupPath accepted missing root")
		}
		if _, err := svc.GetStatus(); err != nil {
			t.Fatalf("GetStatus on absent root: %v", err)
		}
		if _, err := os.Stat(managedBackupDir()); !os.IsNotExist(err) {
			t.Fatalf("read operations created backup root: %v", err)
		}
		_ = dir
	})

	for _, parentMode := range []os.FileMode{0o750, 0o755} {
		t.Run("parent "+parentMode.String(), func(t *testing.T) {
			dir := setupMigrationSQLiteCurrent(t)
			seedMigrationSource(t)
			if err := os.Chmod(dir, parentMode); err != nil {
				t.Fatal(err)
			}
			svc := &DatabaseAdminService{}
			info, err := svc.BackupNow(false)
			if err != nil {
				t.Fatalf("BackupNow with parent %o: %v", parentMode, err)
			}
			parentInfo, err := os.Stat(dir)
			if err != nil || parentInfo.Mode().Perm() != parentMode {
				t.Fatalf("parent data folder mode = %v err=%v, want %o", parentInfo, err, parentMode)
			}
			rootInfo, err := os.Stat(managedBackupDir())
			if err != nil || rootInfo.Mode().Perm() != 0o700 {
				t.Fatalf("new backup root mode = %v err=%v, want 0700", rootInfo, err)
			}
			path, err := svc.ManagedBackupPath(info.ID)
			if err != nil {
				t.Fatal(err)
			}
			fileInfo, err := os.Stat(path)
			if err != nil || fileInfo.Mode().Perm() != 0o600 {
				t.Fatalf("new backup file mode = %v err=%v, want 0600", fileInfo, err)
			}
			if !strings.HasPrefix(fileInfo.Name(), "manual-") {
				t.Fatalf("unexpected backup name %s", fileInfo.Name())
			}
		})
	}
}
