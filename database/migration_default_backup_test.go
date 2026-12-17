package database_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func TestDefaultBackupPassesPreflightAndOldChangesExclusionExplainsChineseReexport(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeGlobalIfOpen)
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}

	buildBackup := func(exclude string) string {
		t.Helper()
		file, err := os.CreateTemp(t.TempDir(), "backup-*.suibak")
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := database.BuildBackup(file, exclude)
		if err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		if exclude == "stats" && (len(manifest.Excluded) != 1 || manifest.Excluded[0] != "stats") {
			t.Fatalf("default backup excluded = %v, want [stats]", manifest.Excluded)
		}
		return file.Name()
	}
	preflight := func(source string) (*database.MigrationPreflight, error, string) {
		t.Helper()
		targetDir, targetPath := newTargetSQLitePath(t)
		opts := database.MigrationOptions{
			Source:    database.MigrationSource{Type: "backup", Path: source},
			Target:    database.MigrationTarget{Type: "sqlite", Path: targetPath},
			SafetyDir: targetDir,
			StateDir:  privateStateDir(t),
		}
		report, err := database.PreflightMigration(opts)
		return report, err, targetPath
	}

	defaultBackup := buildBackup("stats")
	report, err, targetPath := preflight(defaultBackup)
	if err != nil || report == nil || !report.Valid {
		t.Fatalf("new default (stats-only excluded) backup preflight failed: report=%+v err=%v", report, err)
	}
	if len(report.Excluded) != 1 || report.Excluded[0] != "stats" {
		t.Fatalf("preflight excluded=%v, want [stats]", report.Excluded)
	}
	if _, err := os.Stat(targetPath); !os.IsNotExist(err) {
		t.Fatalf("preflight created target without confirmation: %v", err)
	}

	oldBackup := buildBackup("stats,changes")
	report, err, targetPath = preflight(oldBackup)
	if err == nil {
		t.Fatalf("old changes-excluded backup unexpectedly passed preflight: report=%+v", report)
	}
	for _, want := range []string{"unsupported table", "重新导出", "排除变更数据", "仅供同库恢复"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("old backup preflight error missing %q: %v", want, err)
		}
	}
	if _, statErr := os.Stat(targetPath); !os.IsNotExist(statErr) {
		t.Fatalf("rejected old backup touched target: %v", statErr)
	}
}
