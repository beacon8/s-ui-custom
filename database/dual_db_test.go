package database_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"

	"github.com/op/go-logging"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestMain(m *testing.M) {
	logger.InitLogger(logging.ERROR)
	os.Exit(m.Run())
}

// newTestPostgres creates a uniquely named database beside the one named in
// SUI_TEST_PG_DSN and drops only that database afterwards. The database the
// operator points SUI_TEST_PG_DSN at is never modified or dropped.
func newTestPostgres(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL, got %q", base)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_test_" + hex.EncodeToString(b[:])

	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("connecting to SUI_TEST_PG_DSN: %v", err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatalf("creating test database %s: %v", name, err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Cleanup(func() {
		admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Logf("cleanup connect: %v", err)
			return
		}
		sqlDB, err := admin.DB()
		if err == nil {
			defer sqlDB.Close()
		}
		if err := admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error; err != nil {
			t.Logf("drop test database %s: %v", name, err)
		}
	})

	u.Path = "/" + name
	return u.String()
}

// pgToolEnv builds the libpq environment for pg_dump/pg_restore from a
// postgres:// DSN, so no credential appears on the command line.
func pgToolEnv(dsn string) []string {
	u, err := url.Parse(dsn)
	if err != nil {
		return os.Environ()
	}
	host := u.Hostname()
	if socketHost := u.Query().Get("host"); socketHost != "" {
		host = socketHost
	}
	env := append(os.Environ(),
		"PGHOST="+host,
		"PGDATABASE="+strings.TrimPrefix(u.Path, "/"),
	)
	if port := u.Port(); port != "" {
		env = append(env, "PGPORT="+port)
	}
	if u.User != nil {
		env = append(env, "PGUSER="+u.User.Username())
		if password, ok := u.User.Password(); ok {
			env = append(env, "PGPASSWORD="+password)
		}
	}
	if sslmode := u.Query().Get("sslmode"); sslmode != "" {
		env = append(env, "PGSSLMODE="+sslmode)
	}
	return env
}

func pgToolDatabase(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.Path, "/")
}

// forEachBackend runs fn against a temporary SQLite file and against a fresh
// isolated PostgreSQL database (skipped when SUI_TEST_PG_DSN is unset).
func forEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := newTestPostgres(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		fn(t)
	})
}

func closeDB(t *testing.T) {
	t.Helper()
	sqlDB, err := database.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
}

// applyMigration runs the entry point `sui migrate` uses for the configured
// backend: the legacy chain on SQLite, InitDB on PostgreSQL.
func applyMigration(t *testing.T) {
	t.Helper()
	dbType, err := config.GetDBType()
	if err != nil {
		t.Fatal(err)
	}
	if dbType == config.DBPostgres {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB (postgres migrate): %v", err)
		}
		return
	}
	if err := migration.MigrateDb(); err != nil {
		t.Fatalf("MigrateDb: %v", err)
	}
}

func TestDBTypeAndConnectionFailuresDoNotFallBackToSQLite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	dbPath := config.GetDBPath()

	t.Run("unknown type", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", "mysql")
		if err := database.InitDB(dbPath); err == nil {
			t.Fatal("unknown SUI_DB_TYPE accepted")
		}
	})
	t.Run("postgres without dsn", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", "")
		err := database.InitDB(dbPath)
		if err == nil || !strings.Contains(err.Error(), "SUI_DB_DSN") {
			t.Fatalf("expected missing DSN error, got %v", err)
		}
	})
	t.Run("postgres unreachable", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", "postgres://testuser:supersecret@127.0.0.1:1/nodb?sslmode=disable&connect_timeout=1")
		err := database.InitDB(dbPath)
		if err == nil {
			t.Fatal("unreachable PostgreSQL accepted")
		}
		if strings.Contains(err.Error(), "supersecret") {
			t.Errorf("error leaks the password: %v", err)
		}
	})
	t.Run("legacy migration refuses postgres", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", "postgres://unused@127.0.0.1:1/nodb")
		if err := migration.MigrateDb(); err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
			t.Fatalf("MigrateDb on postgres: %v", err)
		}
	})

	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("SQLite file was created despite failed configuration: %v", err)
	}
}

func TestDualDBInitAdminSettingsRestart(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("first InitDB: %v", err)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("second InitDB: %v", err)
		}

		userService := service.UserService{}
		users, err := userService.GetUsers()
		if err != nil {
			t.Fatal(err)
		}
		if len(*users) != 1 {
			t.Fatalf("users after double init = %d, want 1", len(*users))
		}
		if err := userService.UpdateFirstUser("root", "s3cret"); err != nil {
			t.Fatalf("UpdateFirstUser: %v", err)
		}
		if userService.CheckUser("root", "s3cret", "127.0.0.1") == nil {
			t.Fatal("admin credentials were not updated")
		}

		settings := service.SettingService{}
		if err := settings.SetPort(12345); err != nil {
			t.Fatalf("SetPort: %v", err)
		}
		if err := settings.SetSubPath("/s/"); err != nil {
			t.Fatalf("SetSubPath: %v", err)
		}

		closeDB(t)
		applyMigration(t)
		applyMigration(t)

		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("restart InitDB: %v", err)
		}
		defer closeDB(t)

		userService = service.UserService{}
		if userService.CheckUser("root", "s3cret", "127.0.0.1") == nil {
			t.Fatal("admin was reset by migration/restart")
		}
		users, err = userService.GetUsers()
		if err != nil || len(*users) != 1 {
			t.Fatalf("users after restart = %v, %v", users, err)
		}

		settings = service.SettingService{}
		if port, err := settings.GetPort(); err != nil || port != 12345 {
			t.Fatalf("port after restart = %d, %v", port, err)
		}
		if subPath, err := settings.GetSubPath(); err != nil || subPath != "/s/" {
			t.Fatalf("sub path after restart = %q, %v", subPath, err)
		}

		var version string
		if err := database.GetDB().Raw("SELECT value FROM settings WHERE key = ?", "version").Scan(&version).Error; err != nil {
			t.Fatal(err)
		}
		if version != config.GetVersion() {
			t.Fatalf("version = %q, want %q", version, config.GetVersion())
		}

		var outbounds int64
		if err := database.GetDB().Model(&model.Outbound{}).Count(&outbounds).Error; err != nil {
			t.Fatal(err)
		}
		if outbounds != 1 {
			t.Fatalf("outbounds after restart = %d, want 1", outbounds)
		}
	})
}

func TestDualDBDataFlow(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		service.NewConfigService(core.NewCore())
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeDB(t)
		db := database.GetDB()

		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}

		// Outbounds: create, edit, list, delete.
		outboundSvc := &service.OutboundService{}
		if err := outboundSvc.Save(db, "new", json.RawMessage(`{"type":"socks","tag":"out-1","server":"203.0.113.10","server_port":1080}`)); err != nil {
			t.Fatalf("outbound new: %v", err)
		}
		var outbound model.Outbound
		if err := db.Where("tag = ?", "out-1").First(&outbound).Error; err != nil {
			t.Fatalf("load outbound: %v", err)
		}
		if err := outboundSvc.Save(db, "edit", json.RawMessage(fmt.Sprintf(`{"id":%d,"type":"socks","tag":"out-2","server":"203.0.113.10","server_port":1080}`, outbound.Id))); err != nil {
			t.Fatalf("outbound edit: %v", err)
		}
		outbounds, err := outboundSvc.GetAll()
		if err != nil || len(*outbounds) != 2 {
			t.Fatalf("outbounds after edit = %v, %v", outbounds, err)
		}
		if err := outboundSvc.Save(db, "del", json.RawMessage(`"out-2"`)); err != nil {
			t.Fatalf("outbound del: %v", err)
		}

		inbound := &model.Inbound{
			Type:    "trojan",
			Tag:     "in-1",
			Enable:  true,
			Addrs:   json.RawMessage(`["0.0.0.0"]`),
			OutJson: json.RawMessage(`{}`),
			Options: json.RawMessage(`{"listen":"0.0.0.0","listen_port":443}`),
		}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatalf("create inbound: %v", err)
		}
		alice := &model.Client{
			Name:     "alice",
			Enable:   true,
			Config:   json.RawMessage(`{"trojan":{"password":"pw-alice"}}`),
			Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id)),
			Links:    json.RawMessage(`[]`),
		}
		bob := &model.Client{
			Name:     "bob",
			Enable:   false,
			Config:   json.RawMessage(`{"trojan":{"password":"pw-bob"}}`),
			Inbounds: json.RawMessage(`[]`),
			Links:    json.RawMessage(`[]`),
		}
		expired := &model.Client{
			Name:     "expired",
			Enable:   true,
			Config:   json.RawMessage(`{}`),
			Inbounds: json.RawMessage(`[]`),
			Links:    json.RawMessage(`[]`),
			Expiry:   time.Now().Unix() - 60,
		}
		for _, c := range []*model.Client{alice, bob, expired} {
			if err := db.Create(c).Error; err != nil {
				t.Fatalf("create client %s: %v", c.Name, err)
			}
		}
		if err := db.Create(&model.ClientInbound{ClientId: alice.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
			t.Fatalf("create alice membership: %v", err)
		}

		// Inbound listing joins clients through client_inbounds.
		inbounds, err := (&service.InboundService{}).GetAll()
		if err != nil {
			t.Fatalf("InboundService.GetAll: %v", err)
		}
		if len(*inbounds) != 1 {
			t.Fatalf("inbounds = %d, want 1", len(*inbounds))
		}
		users, _ := (*inbounds)[0]["users"].([]string)
		if len(users) != 1 || users[0] != "alice" {
			t.Fatalf("inbound users = %v, want [alice]", (*inbounds)[0]["users"])
		}

		// Subscriptions: member/group creation, short codes, group clients.
		member, group, err := service.EnsureClientSubscription(alice.Id)
		if err != nil {
			t.Fatalf("EnsureClientSubscription: %v", err)
		}
		if member.ClientId != alice.Id || group.Id != member.GroupId {
			t.Fatalf("unexpected subscription member/group: %+v %+v", member, group)
		}
		if err := service.EnsureSubscriptionShortCodes(); err != nil {
			t.Fatalf("EnsureSubscriptionShortCodes: %v", err)
		}
		loaded, err := service.LoadSubscriptionMemberByClientID(db, alice.Id)
		if err != nil || loaded.Id != member.Id {
			t.Fatalf("LoadSubscriptionMemberByClientID: %+v, %v", loaded, err)
		}
		members, err := service.SubscriptionGroupMembers(db, group.Id)
		if err != nil || len(members) != 1 {
			t.Fatalf("SubscriptionGroupMembers: %v, %v", members, err)
		}
		groupClients, err := service.SubscriptionGroupClients(db, group.Id)
		if err != nil || len(groupClients) != 1 || groupClients[0].Name != "alice" {
			t.Fatalf("SubscriptionGroupClients: %v, %v", groupClients, err)
		}

		// Expiry job disables the depleted client and records a change.
		cronjob.NewDepleteJob().Run()
		var after model.Client
		if err := db.Where("name = ?", "expired").First(&after).Error; err != nil {
			t.Fatal(err)
		}
		if after.Enable {
			t.Fatal("expired client is still enabled after deplete job")
		}
		var changes int64
		if err := db.Model(&model.Changes{}).Where("actor = ?", "DepleteJob").Count(&changes).Error; err != nil {
			t.Fatal(err)
		}
		if changes != 1 {
			t.Fatalf("DepleteJob changes = %d, want 1", changes)
		}
		for _, line := range logger.GetLogs(500, "ERROR") {
			if strings.Contains(line, "Error checkpointing WAL") {
				t.Fatalf("WAL checkpoint ran on this backend: %s", line)
			}
		}

		// Removing the inbound drops its membership rows.
		if err := (&service.ClientService{}).UpdateClientsOnInboundDelete(db, inbound.Id, inbound.Tag); err != nil {
			t.Fatalf("UpdateClientsOnInboundDelete: %v", err)
		}
		var relationsAfter int64
		db.Model(&model.ClientInbound{}).Where("inbound_id = ?", inbound.Id).Count(&relationsAfter)
		if relationsAfter != 0 {
			t.Fatalf("memberships after inbound delete = %d", relationsAfter)
		}
	})
}

func TestPostgresBackupAndImportRefused(t *testing.T) {
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	defer closeDB(t)

	file, err := os.CreateTemp(t.TempDir(), "upload-*.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("SQLite format 3\x00"); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := database.GetDb(""); err == nil || !strings.Contains(err.Error(), "pg_dump") {
		t.Fatalf("GetDb on postgres: %v", err)
	}
	if err := database.ImportDB(file); err == nil || !strings.Contains(err.Error(), "pg_restore") {
		t.Fatalf("ImportDB on postgres: %v", err)
	}
	file.Close()

	var users int64
	if err := database.GetDB().Model(&model.User{}).Count(&users).Error; err != nil {
		t.Fatal(err)
	}
	if users != 1 {
		t.Fatalf("users after refused import = %d, want 1", users)
	}
}

func TestPostgresNativeBackupRestore(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	pgDump, err := exec.LookPath("pg_dump")
	if err != nil {
		t.Skip("pg_dump is not installed")
	}
	pgRestore, err := exec.LookPath("pg_restore")
	if err != nil {
		t.Skip("pg_restore is not installed")
	}

	srcDSN := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", srcDSN)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("source InitDB: %v", err)
	}
	if err := (&service.UserService{}).UpdateFirstUser("root", "s3cret"); err != nil {
		t.Fatalf("UpdateFirstUser: %v", err)
	}
	seed := &model.Client{
		Name: "alice", Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw"}}`),
		Inbounds: json.RawMessage(`[1]`),
		Links:    json.RawMessage(`[]`),
	}
	if err := database.GetDB().Create(seed).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	closeDB(t)

	dumpPath := filepath.Join(t.TempDir(), "s-ui.dump")
	dumpCmd := exec.Command(pgDump, "-Fc", "-f", dumpPath)
	dumpCmd.Env = pgToolEnv(srcDSN)
	if out, err := dumpCmd.CombinedOutput(); err != nil {
		t.Fatalf("pg_dump: %v: %s", err, out)
	}

	dstDSN := newTestPostgres(t)
	restoreCmd := exec.Command(pgRestore, "--no-owner", "-d", pgToolDatabase(dstDSN), dumpPath)
	restoreCmd.Env = pgToolEnv(dstDSN)
	if out, err := restoreCmd.CombinedOutput(); err != nil {
		t.Fatalf("pg_restore: %v: %s", err, out)
	}

	t.Setenv("SUI_DB_DSN", dstDSN)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB on restored database: %v", err)
	}
	defer closeDB(t)

	if (&service.UserService{}).CheckUser("root", "s3cret", "127.0.0.1") == nil {
		t.Fatal("admin credentials lost in restore")
	}
	var restored model.Client
	if err := database.GetDB().Where("name = ?", "alice").First(&restored).Error; err != nil {
		t.Fatalf("restored client: %v", err)
	}
	if string(restored.Inbounds) != "[1]" {
		t.Fatalf("restored inbounds = %q", restored.Inbounds)
	}
	var outbounds int64
	if err := database.GetDB().Model(&model.Outbound{}).Count(&outbounds).Error; err != nil {
		t.Fatal(err)
	}
	if outbounds != 1 {
		t.Fatalf("restored outbounds = %d, want 1", outbounds)
	}
}

func TestDBConfigReadErrorNeverFallsBackToSQLite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SUI_DB_FOLDER", dir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	dbPath := config.GetDBPath()
	if err := os.WriteFile(dbPath, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A directory as the env file yields EISDIR on every platform, even root.
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir())
	if err := database.InitDB(dbPath); err == nil {
		t.Fatal("InitDB fell back to SQLite when the config file was unreadable")
	}
	if fresh, err := database.IsFresh(); err == nil || fresh {
		t.Fatalf("IsFresh = %v, %v; want error", fresh, err)
	}

	// Readable file with postgres but no DSN must fail too, not open SQLite.
	pgEnv := filepath.Join(dir, "pg.env")
	if err := os.WriteFile(pgEnv, []byte("SUI_DB_TYPE=postgres\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUI_DB_ENV_FILE", pgEnv)
	err := database.InitDB(dbPath)
	if err == nil || !strings.Contains(err.Error(), "SUI_DB_DSN") {
		t.Fatalf("missing DSN from file: %v", err)
	}
	if fresh, err := database.IsFresh(); err == nil || fresh {
		t.Fatalf("IsFresh with missing DSN = %v, %v; want error", fresh, err)
	}
}
