package cmd

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var v6b2b2NoArgCommands = []struct {
	name        string
	usageNeedle string
}{
	{name: "uri", usageNeedle: "Usage: s-ui uri"},
	{name: "migrate", usageNeedle: "Usage: s-ui migrate"},
	{name: "healthcheck", usageNeedle: "Usage: s-ui healthcheck"},
}

const v6b2b2SensitiveHelpArg = "SensitiveArgNeverEcho9f3a"

func v6b2b2HelpEnv() string {
	return "SUI_V6B2B2_STUB_PUBLIC_IP=198.51.100.7"
}

func v6b2b2AssertLockDirAbsent(t *testing.T, folder string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(folder, ".s-ui-locks")); !os.IsNotExist(err) {
		t.Errorf("help/parse-error invocation created lock directory: %v", err)
	}
}

func v6b2b2AssertNoSQLiteArtifacts(t *testing.T, folder string) {
	t.Helper()
	for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
		if _, err := os.Lstat(filepath.Join(folder, name)); !os.IsNotExist(err) {
			t.Errorf("help/parse-error invocation created %s: %v", name, err)
		}
	}
}

func v6b2b2AssertNoLoopbackDial(t *testing.T, listener *net.TCPListener) {
	t.Helper()
	_ = listener.SetDeadline(time.Now().Add(120 * time.Millisecond))
	conn, err := listener.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("help/parse-error healthcheck dialed fake loopback listener")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("unexpected accept error while proving no dial: %v", err)
	}
	_ = listener.SetDeadline(time.Time{})
}

func v6b2b2RunHelpSubtest(t *testing.T, name, usageNeedle string, args []string, wantCode int, extraEnv ...string) string {
	t.Helper()
	out, code := v6b2b2RunCLI(t, args, append([]string{v6b2b2HelpEnv()}, extraEnv...)...)
	if code != wantCode {
		t.Errorf("%s %v exit=%d want %d output=%s", name, args, code, wantCode, out)
	}
	if strings.Contains(out, v6b2b2SensitiveHelpArg) {
		t.Errorf("%s echoed arbitrary argument content: %s", name, out)
	}
	for _, forbidden := range []string{"another database operation is in progress", "restore intent", "manual verification"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("%s touched guard/lock/intent path (%q): %s", name, forbidden, out)
		}
	}
	if wantCode == 0 {
		if !strings.Contains(out, usageNeedle) {
			t.Errorf("%s help output missing %q: %s", name, usageNeedle, out)
		}
	}
	return out
}

func TestV6B2b2NoArgCommandsHelpParsePendingSQLite(t *testing.T) {
	folder := t.TempDir()
	v6b2b2SetSQLiteEnv(t, folder)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	tcpListener := listener.(*net.TCPListener)
	port := listener.Addr().(*net.TCPAddr).Port
	v6b2b2Interfaces(t, folder, "", "", "help.invalid", port)
	v6b2b2SetSQLiteEnv(t, folder)
	snap := v6b2b2DBSnapshot(t, folder)
	intent := v6b2b2CreateIntent(t, folder, "pending")
	for _, cmd := range v6b2b2NoArgCommands {
		cmd := cmd
		for _, helpArg := range []string{"-h", "--help"} {
			helpArg := helpArg
			t.Run(cmd.name+"/pending/help/"+helpArg, func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, []string{cmd.name, helpArg}, 0)
				v6b2b2AssertDBSnapshot(t, folder, snap)
				v6b2b2AssertLockDirAbsent(t, folder)
				intent.assertPreserved(t)
				if cmd.name == "healthcheck" {
					v6b2b2AssertNoLoopbackDial(t, tcpListener)
				}
			})
		}
		for _, badArgs := range [][]string{
			{cmd.name, "--" + v6b2b2SensitiveHelpArg},
			{cmd.name, v6b2b2SensitiveHelpArg},
		} {
			badArgs := badArgs
			t.Run(cmd.name+"/pending/parse/"+strings.Join(badArgs[1:], "_"), func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, badArgs, 2)
				v6b2b2AssertDBSnapshot(t, folder, snap)
				v6b2b2AssertLockDirAbsent(t, folder)
				intent.assertPreserved(t)
				if cmd.name == "healthcheck" {
					v6b2b2AssertNoLoopbackDial(t, tcpListener)
				}
			})
		}
	}
}

func TestV6B2b2NoArgCommandsHelpParseBusySQLite(t *testing.T) {
	folder := t.TempDir()
	v6b2b2SetSQLiteEnv(t, folder)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	tcpListener := listener.(*net.TCPListener)
	port := listener.Addr().(*net.TCPAddr).Port
	v6b2b2Interfaces(t, folder, "", "", "busy-help.invalid", port)
	v6b2b2SetSQLiteEnv(t, folder)
	snap := v6b2b2DBSnapshot(t, folder)
	release := holdMaintenanceLock(t)
	defer release()

	for _, cmd := range v6b2b2NoArgCommands {
		cmd := cmd
		for _, helpArg := range []string{"-h", "--help"} {
			helpArg := helpArg
			t.Run(cmd.name+"/busy/help/"+helpArg, func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, []string{cmd.name, helpArg}, 0)
				v6b2b2AssertDBSnapshot(t, folder, snap)
				if cmd.name == "healthcheck" {
					v6b2b2AssertNoLoopbackDial(t, tcpListener)
				}
			})
		}
		for _, badArgs := range [][]string{
			{cmd.name, "--" + v6b2b2SensitiveHelpArg},
			{cmd.name, v6b2b2SensitiveHelpArg},
		} {
			badArgs := badArgs
			t.Run(cmd.name+"/busy/parse/"+strings.Join(badArgs[1:], "_"), func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, badArgs, 2)
				v6b2b2AssertDBSnapshot(t, folder, snap)
				if cmd.name == "healthcheck" {
					v6b2b2AssertNoLoopbackDial(t, tcpListener)
				}
			})
		}
	}
}

func TestV6B2b2NoArgCommandsHelpParseEmptySQLite(t *testing.T) {
	folder := t.TempDir()
	v6b2b2SetSQLiteEnv(t, folder)
	for _, cmd := range v6b2b2NoArgCommands {
		cmd := cmd
		for _, helpArg := range []string{"-h", "--help"} {
			helpArg := helpArg
			t.Run(cmd.name+"/empty/help/"+helpArg, func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, []string{cmd.name, helpArg}, 0)
				v6b2b2AssertNoSQLiteArtifacts(t, folder)
				v6b2b2AssertLockDirAbsent(t, folder)
			})
		}
		for _, badArgs := range [][]string{
			{cmd.name, "--" + v6b2b2SensitiveHelpArg},
			{cmd.name, v6b2b2SensitiveHelpArg},
		} {
			badArgs := badArgs
			t.Run(cmd.name+"/empty/parse/"+strings.Join(badArgs[1:], "_"), func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, badArgs, 2)
				v6b2b2AssertNoSQLiteArtifacts(t, folder)
				v6b2b2AssertLockDirAbsent(t, folder)
			})
		}
	}
}

func v6b2b2PGPublicTableCount(t *testing.T, dsn string) int64 {
	t.Helper()
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("connect PostgreSQL for table count: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("PostgreSQL sql.DB: %v", err)
	}
	defer sqlDB.Close()
	var count int64
	if err := db.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'").Scan(&count).Error; err != nil {
		t.Fatalf("query PostgreSQL table count: %v", err)
	}
	return count
}

func TestV6B2b2NoArgCommandsHelpParseEmptyPostgres(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	dsn := v6b2b1PGDSN(t)
	folder := t.TempDir()
	v6b2b2SetBackendEnv(t, folder, config.DBPostgres, dsn)
	if before := v6b2b2PGPublicTableCount(t, dsn); before != 0 {
		t.Fatalf("fresh private PostgreSQL database has %d public tables", before)
	}
	for _, cmd := range v6b2b2NoArgCommands {
		cmd := cmd
		for _, helpArg := range []string{"-h", "--help"} {
			helpArg := helpArg
			t.Run(cmd.name+"/pg-empty/help/"+helpArg, func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, []string{cmd.name, helpArg}, 0)
				v6b2b2AssertNoSQLiteArtifacts(t, folder)
				v6b2b2AssertLockDirAbsent(t, folder)
				if count := v6b2b2PGPublicTableCount(t, dsn); count != 0 {
					t.Errorf("help created %d public tables in PostgreSQL", count)
				}
			})
		}
		for _, badArgs := range [][]string{
			{cmd.name, "--" + v6b2b2SensitiveHelpArg},
			{cmd.name, v6b2b2SensitiveHelpArg},
		} {
			badArgs := badArgs
			t.Run(cmd.name+"/pg-empty/parse/"+strings.Join(badArgs[1:], "_"), func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, badArgs, 2)
				v6b2b2AssertNoSQLiteArtifacts(t, folder)
				v6b2b2AssertLockDirAbsent(t, folder)
				if count := v6b2b2PGPublicTableCount(t, dsn); count != 0 {
					t.Errorf("parse error created %d public tables in PostgreSQL", count)
				}
			})
		}
	}
}

func TestV6B2b2NoArgCommandsHelpParsePendingPostgres(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	dsn := v6b2b1PGDSN(t)
	folder := t.TempDir()
	v6b2b2SetBackendEnv(t, folder, config.DBPostgres, dsn)
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	intent := v6b2b2CreateIntent(t, folder, "pending")
	for _, cmd := range v6b2b2NoArgCommands {
		cmd := cmd
		for _, helpArg := range []string{"-h", "--help"} {
			helpArg := helpArg
			t.Run(cmd.name+"/pg-pending/help/"+helpArg, func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, []string{cmd.name, helpArg}, 0)
				v6b2b2AssertNoSQLiteArtifacts(t, folder)
				v6b2b2AssertLockDirAbsent(t, folder)
				intent.assertPreserved(t)
				if count := v6b2b2PGPublicTableCount(t, dsn); count != 0 {
					t.Errorf("help touched pending PostgreSQL database: %d tables", count)
				}
			})
		}
		for _, badArgs := range [][]string{
			{cmd.name, "--" + v6b2b2SensitiveHelpArg},
			{cmd.name, v6b2b2SensitiveHelpArg},
		} {
			badArgs := badArgs
			t.Run(cmd.name+"/pg-pending/parse/"+strings.Join(badArgs[1:], "_"), func(t *testing.T) {
				v6b2b2RunHelpSubtest(t, cmd.name, cmd.usageNeedle, badArgs, 2)
				v6b2b2AssertNoSQLiteArtifacts(t, folder)
				v6b2b2AssertLockDirAbsent(t, folder)
				intent.assertPreserved(t)
				if count := v6b2b2PGPublicTableCount(t, dsn); count != 0 {
					t.Errorf("parse error touched pending PostgreSQL database: %d tables", count)
				}
			})
		}
	}
}
