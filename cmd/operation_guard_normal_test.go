package cmd

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func v6b2b2SetSQLiteEnv(t *testing.T, folder string) {
	t.Helper()
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
}

func v6b2b2SetBackendEnv(t *testing.T, folder, dbType, dsn string) {
	t.Helper()
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", dbType)
	t.Setenv("SUI_DB_DSN", dsn)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
}

func TestV6B2b2AdminFreshThreeStatesDual(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		dbType := os.Getenv("SUI_DB_TYPE")
		dsn := os.Getenv("SUI_DB_DSN")
		folder := t.TempDir()
		v6b2b2SetBackendEnv(t, folder, dbType, dsn)

		// Fresh state: exit 0 and no SQLite database artifacts.
		out, code := v6b2b2RunCLI(t, []string{"admin", "-fresh"})
		if code != 0 {
			t.Fatalf("fresh admin -fresh exit=%d output=%s", code, out)
		}
		for _, name := range []string{"s-ui.db", "s-ui.db-wal", "s-ui.db-shm"} {
			if _, err := os.Stat(filepath.Join(folder, name)); !os.IsNotExist(err) {
				t.Fatalf("fresh admin -fresh created %s: %v", name, err)
			}
		}

		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		v6b2b2CloseDB(t)
		snap := v6b2b2DBSnapshot(t, folder)
		out, code = v6b2b2RunCLI(t, []string{"admin", "-fresh"})
		if code != 1 {
			t.Fatalf("initialized admin -fresh exit=%d want 1 output=%s", code, out)
		}
		v6b2b2AssertDBSnapshot(t, folder, snap)

		// Connection/configuration error state: exit 2 and no secret output.
		v6b2b2SetBackendEnv(t, folder, config.DBPostgres, "")
		out, code = v6b2b2RunCLI(t, []string{"admin", "-fresh"})
		if code != 2 {
			t.Fatalf("error admin -fresh exit=%d want 2 output=%s", code, out)
		}
		if !strings.Contains(out, "admin -fresh:") {
			t.Fatalf("error admin -fresh output missing prefix: %s", out)
		}
	})
}

func TestV6B2b2NormalAdminSettingUriMigrateBackupDual(t *testing.T) {
	v6b2b1ForEachBackend(t, func(t *testing.T) {
		dbType := os.Getenv("SUI_DB_TYPE")
		dsn := os.Getenv("SUI_DB_DSN")
		folder := t.TempDir()
		v6b2b2SetBackendEnv(t, folder, dbType, dsn)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		v6b2b2CloseDB(t)

		out, code := v6b2b2RunCLI(t, []string{"admin", "-show"})
		if code != 0 || !strings.Contains(out, "First admin credentials:") || !strings.Contains(out, "admin") {
			t.Fatalf("normal admin -show code=%d out=%s", code, out)
		}
		out, code = v6b2b2RunCLI(t, []string{"admin", "-username", "opsuser", "-password", "opspass"})
		if code != 0 || !strings.Contains(out, "reset admin credentials success") || !strings.Contains(out, "opsuser") {
			t.Fatalf("normal admin update default code=%d out=%s", code, out)
		}
		if strings.Contains(out, "opspass") {
			t.Fatalf("admin default output echoed plaintext password: %s", out)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		user, err := (&service.UserService{}).GetFirstUser()
		v6b2b2CloseDB(t)
		if err != nil || user.Username != "opsuser" {
			t.Fatalf("admin update did not persist: user=%+v err=%v", user, err)
		}
		out, code = v6b2b2RunCLI(t, []string{"admin", "-reset", "-yes"})
		if code != 0 || !strings.Contains(out, "reset admin credentials success") {
			t.Fatalf("normal admin reset code=%d out=%s", code, out)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		user, err = (&service.UserService{}).GetFirstUser()
		v6b2b2CloseDB(t)
		if err != nil || user.Username != "admin" {
			t.Fatalf("admin reset did not persist: user=%+v err=%v", user, err)
		}

		out, code = v6b2b2RunCLI(t, []string{"setting", "-show"})
		if code != 0 || !strings.Contains(out, "Current panel settings:") {
			t.Fatalf("normal setting -show code=%d out=%s", code, out)
		}
		out, code = v6b2b2RunCLI(t, []string{"setting", "-port", "24443", "-path", "/ops", "-subPort", "24444", "-subPath", "/sub-ops"})
		if code != 0 || !strings.Contains(out, "set port success") || !strings.Contains(out, "set path success") ||
			!strings.Contains(out, "Current panel settings:") || !strings.Contains(out, "24443") || !strings.Contains(out, "/ops") {
			t.Fatalf("normal setting update default code=%d out=%s", code, out)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		v6b2b2UpsertSetting(t, "webDomain", "panel.example.test")
		v6b2b2CloseDB(t)
		out, code = v6b2b2RunCLI(t, []string{"uri"})
		if code != 0 || !strings.Contains(out, "http://panel.example.test:24443/ops/") {
			t.Fatalf("normal uri code=%d out=%s", code, out)
		}
		backupDir := t.TempDir()
		backupPath := filepath.Join(backupDir, "normal.suibak")
		out, code = v6b2b2RunCLI(t, []string{"backup", "-output", backupPath})
		if code != 0 || !strings.Contains(out, "backup saved to") {
			t.Fatalf("normal backup code=%d out=%s", code, out)
		}
		backupData, err := os.ReadFile(backupPath)
		if err != nil || !bytes.HasPrefix(backupData, []byte("SUIBAK1\n")) {
			t.Fatalf("normal backup file missing/invalid: %v", err)
		}
		info, err := os.Stat(backupPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("normal backup permissions wrong: info=%v err=%v", info, err)
		}
		entries, _ := os.ReadDir(backupDir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".s-ui-backup-") {
				t.Errorf("normal backup left temp file: %s", e.Name())
			}
		}
		out, code = v6b2b2RunCLI(t, []string{"migrate"})
		if code != 0 {
			t.Fatalf("normal migrate code=%d out=%s", code, out)
		}
		out, code = v6b2b2RunCLI(t, []string{"setting", "-reset"})
		if code != 0 || !strings.Contains(out, "reset setting success") {
			t.Fatalf("normal setting reset code=%d out=%s", code, out)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		all, err := (&service.SettingService{}).GetAllSetting()
		v6b2b2CloseDB(t)
		if err != nil {
			t.Fatal(err)
		}
		if (*all)["webDomain"] != "" || (*all)["webPort"] != "2095" {
			t.Fatalf("setting reset did not restore defaults: domain=%q port=%q", (*all)["webDomain"], (*all)["webPort"])
		}
	})
}

func TestV6B2b2MigrateNormalFreshAndInitializedDual(t *testing.T) {
	t.Run("sqlite fresh", func(t *testing.T) {
		folder := t.TempDir()
		v6b2b2SetSQLiteEnv(t, folder)
		out, code := v6b2b2RunCLI(t, []string{"migrate"})
		if code != 0 || !strings.Contains(out, "Database not found") {
			t.Fatalf("fresh sqlite migrate code=%d out=%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
			t.Fatalf("fresh sqlite migrate created db: %v", err)
		}
	})
	t.Run("sqlite initialized", func(t *testing.T) {
		folder := t.TempDir()
		v6b2b2SetSQLiteEnv(t, folder)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		v6b2b2CloseDB(t)
		out, code := v6b2b2RunCLI(t, []string{"migrate"})
		if code != 0 || !strings.Contains(out, "Current version:") {
			t.Fatalf("initialized sqlite migrate code=%d out=%s", code, out)
		}
	})
	t.Run("postgres fresh then initialized", func(t *testing.T) {
		if os.Getenv("SUI_TEST_PG_DSN") == "" {
			t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
		}
		folder := t.TempDir()
		v6b2b2SetBackendEnv(t, folder, config.DBPostgres, v6b2b1PGDSN(t))
		out, code := v6b2b2RunCLI(t, []string{"migrate"})
		if code != 0 {
			t.Fatalf("fresh postgres migrate code=%d out=%s", code, out)
		}
		out, code = v6b2b2RunCLI(t, []string{"admin", "-fresh"})
		if code != 1 {
			t.Fatalf("postgres migrate did not initialize schema/admin: admin -fresh code=%d out=%s", code, out)
		}
		out, code = v6b2b2RunCLI(t, []string{"migrate"})
		if code != 0 {
			t.Fatalf("initialized postgres migrate code=%d out=%s", code, out)
		}
	})
}

func TestV6B2b2HealthcheckAndBackupBarrierCoexist(t *testing.T) {
	folder := t.TempDir()
	v6b2b2SetSQLiteEnv(t, folder)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	v6b2b2Interfaces(t, folder, "", "", "health.invalid", port)
	v6b2b2SetSQLiteEnv(t, folder)

	out, code := v6b2b2RunCLI(t, []string{"healthcheck"})
	if code != 0 || !strings.Contains(out, "panel is listening on 127.0.0.1:"+strconv.Itoa(port)) {
		t.Fatalf("normal healthcheck code=%d out=%s", code, out)
	}
	release := holdMaintenanceLock(t)
	out, code = v6b2b2RunCLI(t, []string{"healthcheck"})
	release()
	if code != 0 || !strings.Contains(out, "panel is listening on 127.0.0.1:"+strconv.Itoa(port)) {
		t.Fatalf("healthcheck blocked by maintenance lock: code=%d out=%s", code, out)
	}

	backupPath := filepath.Join(t.TempDir(), "coexist.suibak")
	backup := v6b2b2StartInteractiveCLI(t, []string{"backup", "-output", backupPath}, "SUI_V6B2B2_BARRIER=after-intent")
	backup.waitContains(t, "LOCK_HELD", 5*time.Second)
	if err := service.WithDatabaseOperation(func() error { return nil }); !errors.Is(err, service.ErrDatabaseOperationInProgress) {
		t.Errorf("backup barrier did not hold maintenance lock: %v", err)
	}
	out, code = v6b2b2RunCLI(t, []string{"healthcheck"})
	if code != 0 || !strings.Contains(out, "panel is listening on 127.0.0.1:"+strconv.Itoa(port)) {
		t.Errorf("healthcheck failed while backup held maintenance lock: code=%d out=%s", code, out)
	}
	if _, err := backup.stdin.Write([]byte("release\n")); err != nil {
		t.Fatal(err)
	}
	backupCode, backupOut := backup.waitExit(t, 5*time.Second)
	if backupCode != 0 || !strings.Contains(backupOut, "backup saved to") {
		t.Errorf("backup after barrier failed: code=%d out=%s", backupCode, backupOut)
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Errorf("backup output missing after barrier: %v", err)
	}
	if err := service.WithDatabaseOperation(func() error { return nil }); err != nil {
		t.Errorf("maintenance lock not released after backup exit: %v", err)
	}

	killedPath := filepath.Join(t.TempDir(), "killed.suibak")
	killed := v6b2b2StartInteractiveCLI(t, []string{"backup", "-output", killedPath}, "SUI_V6B2B2_BARRIER=after-intent")
	killed.waitContains(t, "LOCK_HELD", 5*time.Second)
	if err := killed.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = killed.waitExit(t, 5*time.Second)
	_ = killed.stdin.Close()
	if err := service.WithDatabaseOperation(func() error { return nil }); err != nil {
		t.Errorf("maintenance lock not released after killed backup CLI: %v", err)
	}
	if _, err := os.Stat(killedPath); !os.IsNotExist(err) {
		t.Errorf("killed backup before InitDB created output: %v", err)
	}
}

func TestV6B2b2HealthcheckBlockedPGDoesNotDialOrLeak(t *testing.T) {
	folder := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", folder)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	intent := v6b2b2CreateIntent(t, folder, "pending")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	secretPass := "HealthSecretPassV6B2b2"
	secretToken := "HealthSecretTokenV6B2b2"
	dsn := "postgres://healthuser:" + secretPass + "@" + listener.Addr().String() + "/healthdb?sslmode=disable&application_name=" + secretToken
	t.Setenv("SUI_DB_DSN", dsn)
	out, code := v6b2b2RunCLI(t, []string{"healthcheck"})
	v6b2b2ExpectIntentRejection(t, "healthcheck", out, code, -1, secretPass, secretToken, "healthuser", "healthdb", dsn)
	intent.assertPreserved(t)
	if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
		t.Errorf("blocked healthcheck created sqlite db: %v", err)
	}
	tcpListener := listener.(*net.TCPListener)
	_ = tcpListener.SetDeadline(time.Now().Add(150 * time.Millisecond))
	conn, err := tcpListener.Accept()
	if err == nil {
		_ = conn.Close()
		t.Fatal("blocked healthcheck dialed unreachable PostgreSQL listener")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("unexpected accept error while proving no dial: %v", err)
	}
}

func TestV6B2b2NonDatabaseCLICommandsDoNotLockOrCheckIntent(t *testing.T) {
	folder := t.TempDir()
	v6b2b2SetSQLiteEnv(t, folder)
	intent := v6b2b2CreateIntent(t, folder, "pending")
	release := holdMaintenanceLock(t)
	defer release()

	cases := []struct {
		name        string
		args        []string
		wantCode    int
		mustContain string
	}{
		{name: "top-level version", args: []string{"-v"}, wantCode: 0, mustContain: "S-UI Panel"},
		{name: "top-level help", args: []string{"-h"}, wantCode: 0, mustContain: "Commands:"},
		{name: "dbtype", args: []string{"dbtype"}, wantCode: 0, mustContain: "sqlite"},
		{name: "admin help", args: []string{"admin", "-h"}, wantCode: 0, mustContain: "-fresh"},
		{name: "setting help", args: []string{"setting", "-h"}, wantCode: 0, mustContain: "-show"},
		{name: "backup help", args: []string{"backup", "-h"}, wantCode: 0, mustContain: "-output"},
		{name: "admin parse error", args: []string{"admin", "-badflag"}, wantCode: 2, mustContain: "flag provided but not defined"},
		{name: "setting parse error", args: []string{"setting", "-badflag"}, wantCode: 2, mustContain: "flag provided but not defined"},
		{name: "backup parse error", args: []string{"backup", "-badflag"}, wantCode: 2, mustContain: "flag provided but not defined"},
		{name: "dbmigrate help", args: []string{"dbmigrate", "preflight", "-h"}, wantCode: 2, mustContain: "flag: help requested"},
		{name: "dbmigrate parse error", args: []string{"dbmigrate", "preflight", "-badflag"}, wantCode: 2, mustContain: "flag provided but not defined"},
		{name: "dbmigrate run missing confirm", args: []string{"dbmigrate", "run", "--source-type", "sqlite", "--source", filepath.Join(folder, "src.db"), "--target-type", "sqlite", "--target", filepath.Join(folder, "dst.db")}, wantCode: 2, mustContain: "requires --confirm"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, code := v6b2b2RunCLI(t, tc.args)
			if code != tc.wantCode {
				t.Errorf("%s exit=%d want %d output=%s", tc.name, code, tc.wantCode, out)
			}
			if !strings.Contains(out, tc.mustContain) {
				t.Errorf("%s output missing %q: %s", tc.name, tc.mustContain, out)
			}
			if strings.Contains(out, "another database operation is in progress") || strings.Contains(out, "restore intent") || strings.Contains(out, "manual verification") {
				t.Errorf("%s surprisingly checked intent/lock: %s", tc.name, out)
			}
			if _, err := os.Stat(filepath.Join(folder, "s-ui.db")); !os.IsNotExist(err) {
				t.Errorf("%s created database: %v", tc.name, err)
			}
		})
	}
	intent.assertPreserved(t)
}

func TestV6B2b2UriReleasesMaintenanceLockBeforePublicIP(t *testing.T) {
	folder := t.TempDir()
	v6b2b2SetSQLiteEnv(t, folder)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	v6b2b2CloseDB(t)
	oldFetch := getPanelPublicIP
	t.Cleanup(func() { getPanelPublicIP = oldFetch })
	called := false
	var lockErr error
	getPanelPublicIP = func() string {
		called = true
		lockErr = service.WithDatabaseOperation(func() error { return nil })
		return "198.51.100.7"
	}
	oldStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	func() {
		defer func() { os.Stdout = oldStdout }()
		getPanelURI()
	}()
	_ = w.Close()
	raw, _ := io.ReadAll(r)
	_ = r.Close()
	if !called {
		t.Fatalf("uri did not reach local public-IP stub; output=%s", raw)
	}
	if lockErr != nil {
		t.Fatalf("uri held maintenance lock during public-IP lookup: %v output=%s", lockErr, raw)
	}
	if !strings.Contains(string(raw), "198.51.100.7") {
		t.Fatalf("uri output missing stubbed public IP: %s", raw)
	}
}

func TestV6B2b2OnlineCommandsNotBlockedByRuntimeLock(t *testing.T) {
	folder := t.TempDir()
	v6b2b2SetSQLiteEnv(t, folder)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	v6b2b2Interfaces(t, folder, "", "", "online.invalid", port)
	v6b2b2SetSQLiteEnv(t, folder)

	runtimeRelease, err := service.AcquireDatabaseRuntimeLock()
	if err != nil {
		t.Fatalf("acquire runtime lock for online command test: %v", err)
	}
	defer runtimeRelease()
	// The runtime/offline lock belongs to a running panel; online CLI
	// maintenance/admin operations must still be allowed.
	backupPath := filepath.Join(t.TempDir(), "online.suibak")
	cases := [][]string{
		{"backup", "-output", backupPath},
		{"admin", "-show"},
		{"setting", "-show"},
		{"uri"},
		{"migrate"},
		{"healthcheck"},
	}
	for _, args := range cases {
		out, code := v6b2b2RunCLI(t, args)
		if code != 0 {
			t.Errorf("online command %v blocked/failed under runtime lock: code=%d out=%s", args, code, out)
		}
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Errorf("online backup output missing: %v", err)
	}
}
