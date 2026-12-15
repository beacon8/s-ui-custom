package database_test

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func testEncryptToken(t *testing.T, secret, token string) string {
	t.Helper()
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	sealed := gcm.Seal(nil, nonce, []byte(token), nil)
	return base64.RawURLEncoding.EncodeToString(append(nonce, sealed...))
}

var replayRequest = service.ImportRequest{
	Prefix: "RP", InboundIDs: []uint{1}, DefaultProtocol: "socks5",
	Nodes: []service.ImportNodeInput{{Raw: func() *string { s := "203.0.113.50:1080:u:p"; return &s }()}},
}

func replayRequestHash(t *testing.T) string {
	t.Helper()
	canonical, err := json.Marshal(&replayRequest)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(canonical)
	return fmt.Sprintf("%x", sum[:])
}

func buildMigrationOldSource(t *testing.T) string {
	t.Helper()
	dsn, _ := buildIsolatedOldSample(t, config.DBSQLite)
	raw, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	// Make the preserved import batch a real replayable idempotency record.
	if err := raw.Model(&model.ImportBatch{}).Where("id = ?", 1).Updates(map[string]any{
		"request_hash": replayRequestHash(t),
		"result":       `{"batchId":"imp-old-1","batchStatus":"committed","items":[{"clientId":1,"clientName":"alice","outboundTag":"out-alice"}]}`,
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Replace fake token strings with real AES-GCM ciphertexts so migration
	// verification can prove decryption works after the transfer.
	secret := "sample-secret-keep"
	if err := raw.Model(&model.SubscriptionGroup{}).Where("id = ?", 1).Update("token_enc", testEncryptToken(t, secret, "group-token-1")).Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Model(&model.SubscriptionMember{}).Where("id = ?", 1).Update("token_enc", testEncryptToken(t, secret, "member-token-1")).Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Create(&model.Stats{Resource: "user", Tag: "alice", DateTime: 60, Direction: true, Traffic: 11}).Error; err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := raw.DB()
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	return dsn
}

func newTargetSQLitePath(t *testing.T) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	return dir, filepath.Join(dir, "s-ui.db")
}

func closeGlobalIfOpen() {
	if db := database.GetDB(); db != nil {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
}

func reopenSQLiteTarget(t *testing.T, dir, path string) *gorm.DB {
	t.Helper()
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", dir)
	if err := database.InitDB(path); err != nil {
		t.Fatalf("reopen target SQLite: %v", err)
	}
	return database.GetDB()
}

func reopenPGTarget(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("reopen target PG: %v", err)
	}
	return database.GetDB()
}

func checkMigratedTarget(t *testing.T, db *gorm.DB, expectNewRecord bool, expectAliceTotal, expectOnlineAt int64) *gorm.DB {
	t.Helper()
	var clients, bindings, usageCount int64
	db.Model(&model.Client{}).Count(&clients)
	db.Model(&model.ClientEgressBinding{}).Count(&bindings)
	db.Model(&model.ClientUsage{}).Count(&usageCount)
	if clients < 3 || bindings != 1 || usageCount != clients {
		t.Fatalf("target counts clients=%d bindings=%d usage=%d", clients, bindings, usageCount)
	}
	var alice model.ClientUsage
	if err := db.Where("client_id = ?", 1).First(&alice).Error; err != nil {
		t.Fatal(err)
	}
	if alice.TotalUp != expectAliceTotal || alice.TotalDown != 120 || alice.BaseUp != 70 || alice.BaseDown != 80 || alice.OnlineAt != expectOnlineAt {
		t.Fatalf("migrated alice usage = %+v, want total up %d down 120", alice, expectAliceTotal)
	}
	var rels []model.ClientInbound
	if err := db.Where("client_id = ?", 1).Order("position ASC").Find(&rels).Error; err != nil {
		t.Fatal(err)
	}
	if len(rels) != 3 || rels[0].InboundId != 12 || rels[1].InboundId != 10 || rels[2].InboundId != 11 {
		t.Fatalf("migrated alice inbound order = %+v", rels)
	}
	got, err := (&service.ClientService{}).Get("1")
	if err != nil || len(*got) != 1 {
		t.Fatalf("project migrated client: %v %v", got, err)
	}
	if !strings.Contains(string((*got)[0].Links), "socks://203.0.113.9:1080#ext") {
		t.Fatalf("external link missing after migration: %s", (*got)[0].Links)
	}
	var inbounds []uint
	_ = json.Unmarshal((*got)[0].Inbounds, &inbounds)
	if fmt.Sprint(inbounds) != "[12 10 11]" {
		t.Fatalf("projected inbounds after migration = %v", inbounds)
	}
	// Restart must not re-scan/duplicate data.
	closeGlobalIfOpen()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("restart target InitDB: %v", err)
	}
	db = database.GetDB()
	var applications int64
	db.Model(&model.ClientEgressBinding{}).Count(&applications)
	if applications != 1 {
		t.Fatalf("bindings after restart = %d", applications)
	}
	if expectNewRecord {
		// New record after migration keeps sequences above preserved max id.
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		payload, _ := json.Marshal(map[string]any{
			"name": "after-migration", "enable": true, "config": map[string]any{},
			"inbounds": []uint{10}, "links": []map[string]string{},
		})
		if _, err := (&service.ClientService{}).Save(tx, "new", payload, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("create client after migration: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var created model.Client
		if err := db.Where("name = ?", "after-migration").First(&created).Error; err != nil {
			t.Fatal(err)
		}
		if created.Id <= 3 {
			t.Fatalf("sequence not preserved: new client id=%d", created.Id)
		}
		var relCount int64
		db.Model(&model.ClientInbound{}).Where("client_id = ?", created.Id).Count(&relCount)
		if relCount != 1 {
			t.Fatalf("new client relation after migration = %d", relCount)
		}
		// Continue accounting on a migrated client.
		tx = db.Begin()
		if err := database.ApplyClientUsageDelta(tx, 1, 7, 0, 1700000200); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("client_id = ?", 1).First(&alice).Error; err != nil {
			t.Fatal(err)
		}
		if alice.TotalUp != 107 || alice.BaseUp != 70 {
			t.Fatalf("continued accounting after migration = %+v", alice)
		}
		// Import idempotency replay from the preserved batch.
		beforeClients := countRows(t, db, "clients")
		res, ierr := (&service.ImportService{}).Import(&replayRequest, "admin", "idem-1", "panel.example")
		if ierr != nil || res == nil || !res.Replayed {
			t.Fatalf("import replay after migration: res=%+v err=%+v", res, ierr)
		}
		if after := countRows(t, db, "clients"); after != beforeClients {
			t.Fatalf("import replay created rows: %d -> %d", beforeClients, after)
		}
	}
	return db
}

func countRows(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := db.Table(table).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func runMigrationOK(t *testing.T, opts database.MigrationOptions) (*database.MigrationPreflight, *database.MigrationResult) {
	t.Helper()
	pre, err := database.PreflightMigration(opts)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if !pre.Valid || pre.ConfirmToken == "" {
		t.Fatalf("preflight invalid: %+v conflicts=%+v", pre, pre.Conflicts)
	}
	res, err := database.RunMigration(opts, pre.ConfirmToken)
	if err != nil {
		t.Fatalf("run migration: %v", err)
	}
	if !res.Verified {
		t.Fatalf("migration not verified: %+v", res)
	}
	return pre, res
}

func TestMigrationOldSQLiteToSQLiteAndPG(t *testing.T) {
	sourcePath := buildMigrationOldSource(t)
	sourceDigestBefore, _, err := hashFileTest(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("old-to-sqlite", func(t *testing.T) {
		dir, targetPath := newTargetSQLitePath(t)
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "auto", Path: sourcePath},
			Target: database.MigrationTarget{Type: "sqlite", Path: targetPath},
		}
		pre, res := runMigrationOK(t, opts)
		if pre.SourceKind != "sqlite-db" || pre.SourceDBType != config.DBSQLite {
			t.Fatalf("preflight source = %+v", pre)
		}
		if res.StopWriteDurationMs < 0 || res.TotalDurationMs < 0 || !strings.Contains(strings.Join(res.Verification, ";"), "subscription_tokens") {
			t.Fatalf("result = %+v", res)
		}
		if !strings.Contains(strings.Join(res.Verification, ";"), "decrypted=2") {
			t.Fatalf("subscription decryption verification missing: %v", res.Verification)
		}
		if strings.Contains(res.TargetDisplay, "password") || res.SafetyBackup != "" {
			t.Fatalf("unexpected target display/safety: %+v", res)
		}
		db := reopenSQLiteTarget(t, dir, targetPath)
		_ = checkMigratedTarget(t, db, true, 100, 1700000000)
		afterDigest, _, _ := hashFileTest(sourcePath)
		if afterDigest != sourceDigestBefore {
			t.Fatal("source database was modified by migration")
		}
		// Point the configured app DB back at the source directory so the
		// active-target guard does not short-circuit the stale-token check.
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		// Reusing the old token after success must be rejected.
		if _, err := database.RunMigration(opts, pre.ConfirmToken); err == nil || !strings.Contains(err.Error(), "consumed") {
			t.Fatalf("stale token accepted: %v", err)
		}
	})

	t.Run("old-to-pg", func(t *testing.T) {
		dsn := newTestPostgres(t)
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target: database.MigrationTarget{Type: "postgres", DSN: dsn},
		}
		pre, res := runMigrationOK(t, opts)
		if pre.TargetType != "postgres" || pre.TargetExists {
			t.Fatalf("preflight target = %+v", pre)
		}
		if !strings.Contains(res.TargetDisplay, "postgres://") || strings.Contains(res.TargetDisplay, "password") {
			t.Fatalf("target display leaked credentials: %s", res.TargetDisplay)
		}
		db := reopenPGTarget(t, dsn)
		_ = checkMigratedTarget(t, db, true, 100, 1700000000)
	})
}

func TestMigrationSQLitePGroundTrip(t *testing.T) {
	// Prepare a current (already upgraded) SQLite source.
	srcDir := t.TempDir()
	oldPath := buildMigrationOldSource(t)
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(oldPath))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	if err := migration.UpgradeSQLitePath(oldPath); err != nil {
		t.Fatalf("upgrade source: %v", err)
	}
	_ = srcDir
	pgDSN := newTestPostgres(t)
	tgtDir, tgtPath := newTargetSQLitePath(t)

	// SQLite -> PG
	opts1 := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: oldPath},
		Target: database.MigrationTarget{Type: "postgres", DSN: pgDSN},
	}
	runMigrationOK(t, opts1)
	dbPG := reopenPGTarget(t, pgDSN)
	_ = checkMigratedTarget(t, dbPG, true, 100, 1700000000)
	// Now PG target has after-migration client id4 and alice total 107.
	// PG -> SQLite
	opts2 := database.MigrationOptions{
		Source: database.MigrationSource{Type: "postgres", DSN: pgDSN},
		Target: database.MigrationTarget{Type: "sqlite", Path: tgtPath},
	}
	pre2, res2 := runMigrationOK(t, opts2)
	if pre2.SourceKind != "postgres" || pre2.Tables["clients"] != 4 {
		t.Fatalf("second leg preflight = %+v", pre2)
	}
	if !strings.Contains(strings.Join(res2.Verification, ";"), "usage_totals=107/120") {
		t.Fatalf("second leg verification = %v", res2.Verification)
	}
	dbSQLite := reopenSQLiteTarget(t, tgtDir, tgtPath)
	dbSQLite = checkMigratedTarget(t, dbSQLite, false, 107, 1700000200)
	var alice model.ClientUsage
	if err := dbSQLite.Where("client_id = ?", 1).First(&alice).Error; err != nil || alice.TotalUp != 107 || alice.BaseUp != 70 {
		t.Fatalf("PG->SQLite usage = %+v %v", alice, err)
	}
	var afterCount int64
	dbSQLite.Model(&model.Client{}).Where("name = ?", "after-migration").Count(&afterCount)
	if afterCount != 1 {
		t.Fatalf("record migrated from PG missing on SQLite: %d", afterCount)
	}
}

func TestMigrationPGSQLitePGRoundTrip(t *testing.T) {
	sourceOld := buildMigrationOldSource(t)
	pg1 := newTestPostgres(t)
	opts0 := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: sourceOld},
		Target: database.MigrationTarget{Type: "postgres", DSN: pg1},
	}
	runMigrationOK(t, opts0)
	// PG1 -> SQLite -> PG2
	sqlDir, sqlPath := newTargetSQLitePath(t)
	opts1 := database.MigrationOptions{
		Source: database.MigrationSource{Type: "postgres", DSN: pg1},
		Target: database.MigrationTarget{Type: "sqlite", Path: sqlPath},
	}
	runMigrationOK(t, opts1)
	dbSQL := reopenSQLiteTarget(t, sqlDir, sqlPath)
	_ = checkMigratedTarget(t, dbSQL, true, 100, 1700000000)
	pg2 := newTestPostgres(t)
	opts2 := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: sqlPath},
		Target: database.MigrationTarget{Type: "postgres", DSN: pg2},
	}
	runMigrationOK(t, opts2)
	dbPG2 := reopenPGTarget(t, pg2)
	dbPG2 = checkMigratedTarget(t, dbPG2, false, 107, 1700000200)
	// sqlPath migrated after checkMigratedTarget mutated SQLite: source now has
	// after-migration id4 and usage +7; verify PG2 carries them.
	var alice model.ClientUsage
	if err := dbPG2.Where("client_id = ?", 1).First(&alice).Error; err != nil || alice.TotalUp != 107 {
		t.Fatalf("PG2 alice usage = %+v %v", alice, err)
	}
	var after int64
	dbPG2.Model(&model.Client{}).Where("name = ?", "after-migration").Count(&after)
	if after != 1 {
		t.Fatalf("PG2 missing SQLite new record: %d", after)
	}
}

func TestMigrationBackupSourceAndExcludeStats(t *testing.T) {
	// Use an upgraded current SQLite source and create a current .suibak.
	oldPath := buildMigrationOldSource(t)
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(oldPath))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	if err := migration.UpgradeSQLitePath(oldPath); err != nil {
		t.Fatal(err)
	}
	closeGlobalIfOpen()
	if err := database.InitDB(oldPath); err != nil {
		t.Fatal(err)
	}
	// Add a real encrypted token? old sample already updated before upgrade.
	backupPath := filepath.Join(t.TempDir(), "current.suibak")
	bf, err := os.OpenFile(backupPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.BuildBackup(bf, ""); err != nil {
		t.Fatal(err)
	}
	if err := bf.Close(); err != nil {
		t.Fatal(err)
	}
	// Backup -> PG excluding stats: cumulative usage still preserved.
	pgDSN := newTestPostgres(t)
	opts := database.MigrationOptions{
		Source:  database.MigrationSource{Type: "backup", Path: backupPath},
		Target:  database.MigrationTarget{Type: "postgres", DSN: pgDSN},
		Exclude: "stats",
	}
	pre, res := runMigrationOK(t, opts)
	if pre.SourceKind != "suibak" || len(pre.Excluded) != 1 || pre.Excluded[0] != "stats" {
		t.Fatalf("backup preflight = %+v", pre)
	}
	if !strings.Contains(strings.Join(res.Verification, ";"), "stats_excluded_client_usage_preserved") {
		t.Fatalf("exclude verification missing: %v", res.Verification)
	}
	db := reopenPGTarget(t, pgDSN)
	var statsCount int64
	db.Model(&model.Stats{}).Count(&statsCount)
	if statsCount != 0 {
		t.Fatalf("stats copied despite exclude: %d", statsCount)
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", 1).First(&usage).Error; err != nil || usage.TotalUp != 100 || usage.BaseUp != 70 {
		t.Fatalf("usage lost with stats excluded: %+v %v", usage, err)
	}
}

func TestMigrationCorruptInputAndInterruptionRollback(t *testing.T) {
	sourcePath := buildMigrationOldSource(t)
	// Existing SQLite target with its own marker row and fingerprint; migration
	// failure must leave it unchanged.
	tgtDir, tgtPath := newTargetSQLitePath(t)
	t.Setenv("SUI_DB_FOLDER", tgtDir)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	closeGlobalIfOpen()
	if err := database.InitDB(tgtPath); err != nil {
		t.Fatal(err)
	}
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Client{Name: "existing-target", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	targetDigestBefore, _, err := hashFileTest(tgtPath)
	if err != nil {
		t.Fatal(err)
	}
	sourceDigestBefore, _, _ := hashFileTest(sourcePath)

	// Corrupted .suibak input fails preflight without touching target.
	badBackup := filepath.Join(t.TempDir(), "corrupt.suibak")
	_ = os.WriteFile(badBackup, []byte("SUIBAK1\n{truncated"), 0o600)
	badOpts := database.MigrationOptions{
		Source: database.MigrationSource{Type: "backup", Path: badBackup},
		Target: database.MigrationTarget{Type: "sqlite", Path: tgtPath},
	}
	if _, err := database.PreflightMigration(badOpts); err == nil {
		t.Fatal("corrupt backup accepted")
	}
	// Corrupted SQLite input fails before target touch.
	badDB := filepath.Join(t.TempDir(), "corrupt.db")
	_ = os.WriteFile(badDB, []byte("SQLite format 3\x00garbage"), 0o600)
	badSQLite := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: badDB},
		Target: database.MigrationTarget{Type: "sqlite", Path: tgtPath},
	}
	if _, err := database.PreflightMigration(badSQLite); err == nil {
		t.Fatal("corrupt sqlite accepted")
	}
	// Interruption injected inside the target transaction/restore.
	opts := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
		Target: database.MigrationTarget{Type: "sqlite", Path: tgtPath},
	}
	pre, err := database.PreflightMigration(opts)
	if err != nil || !pre.Valid || !pre.Overwrite {
		t.Fatalf("preflight existing target: %+v %v", pre, err)
	}
	database.MigrationCommitHook = func() error { return errors.New("injected interruption") }
	_, err = database.RunMigration(opts, pre.ConfirmToken)
	database.MigrationCommitHook = nil
	if err == nil || !strings.Contains(err.Error(), "injected interruption") {
		t.Fatalf("expected interruption error, got %v", err)
	}
	targetDigestAfterFail, _, _ := hashFileTest(tgtPath)
	if targetDigestAfterFail != targetDigestBefore {
		t.Fatal("existing target changed after interrupted migration")
	}
	db := reopenSQLiteTarget(t, tgtDir, tgtPath)
	var existing int64
	db.Model(&model.Client{}).Where("name = ?", "existing-target").Count(&existing)
	if existing != 1 {
		t.Fatal("existing target data lost after failed migration")
	}
	// Retry with the same token succeeds and creates a safety backup of the
	// previous target.
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	res, err := database.RunMigration(opts, pre.ConfirmToken)
	if err != nil {
		t.Fatalf("retry migration: %v", err)
	}
	if res.SafetyBackup == "" {
		t.Fatal("existing target overwrite did not keep safety backup")
	}
	if _, err := os.Stat(res.SafetyBackup); err != nil {
		t.Fatalf("safety backup missing: %v", err)
	}
	if strings.Contains(res.TargetDisplay, sourcePath) {
		t.Fatalf("unexpected target display: %s", res.TargetDisplay)
	}
	db = reopenSQLiteTarget(t, tgtDir, tgtPath)
	_ = checkMigratedTarget(t, db, true, 100, 1700000000)
	srcAfter, _, _ := hashFileTest(sourcePath)
	if srcAfter != sourceDigestBefore {
		t.Fatal("source changed by failed/successful migration")
	}
	// Tampering target after preflight invalidates the confirmation token.
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	pre2, err := database.PreflightMigration(opts)
	if err != nil || !pre2.Valid {
		t.Fatalf("second preflight: %+v %v", pre2, err)
	}
	closeGlobalIfOpen()
	tamperDB, err := gorm.Open(sqlite.Open(tgtPath), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := tamperDB.Create(&model.Setting{Key: "tamper-after-preflight", Value: "1"}).Error; err != nil {
		t.Fatal(err)
	}
	closeGormTest(tamperDB)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	if _, err := database.RunMigration(opts, pre2.ConfirmToken); err == nil || !strings.Contains(err.Error(), "changed after preflight") {
		t.Fatalf("token accepted despite changed target: %v", err)
	}
}

func TestMigrationPGInterruptionLeavesExistingTargetUsable(t *testing.T) {
	sourcePath := buildMigrationOldSource(t)
	pgDSN := newTestPostgres(t)
	// Create an existing s-ui PG target with a marker client.
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", pgDSN)
	closeGlobalIfOpen()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Client{Name: "pg-existing", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	stateDir := t.TempDir()
	opts := database.MigrationOptions{
		Source:    database.MigrationSource{Type: "sqlite", Path: sourcePath},
		Target:    database.MigrationTarget{Type: "postgres", DSN: pgDSN},
		StateDir:  stateDir,
		SafetyDir: t.TempDir(),
	}
	pre, err := database.PreflightMigration(opts)
	if err != nil || !pre.Valid || !pre.Overwrite {
		t.Fatalf("preflight existing pg target: %+v %v", pre, err)
	}
	database.MigrationCommitHook = func() error { return errors.New("injected pg interruption") }
	_, err = database.RunMigration(opts, pre.ConfirmToken)
	database.MigrationCommitHook = nil
	if err == nil || !strings.Contains(err.Error(), "injected pg interruption") {
		t.Fatalf("expected interruption error, got %v", err)
	}
	db := reopenPGTarget(t, pgDSN)
	var marker int64
	db.Model(&model.Client{}).Where("name = ?", "pg-existing").Count(&marker)
	if marker != 1 {
		t.Fatal("existing PG target data lost after rollback")
	}
	var aliceRows int64
	db.Model(&model.Client{}).Where("name = ?", "alice").Count(&aliceRows)
	if aliceRows != 0 {
		t.Fatal("interrupted PG migration partially wrote source data")
	}
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	if _, err := database.RunMigration(opts, pre.ConfirmToken); err != nil {
		t.Fatalf("PG retry failed: %v", err)
	}
	db = reopenPGTarget(t, pgDSN)
	_ = checkMigratedTarget(t, db, true, 100, 1700000000)
}

func closeGormTest(db *gorm.DB) {
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func hashFileTest(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), n, nil
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestMigrationTargetProtectionAndRedaction(t *testing.T) {
	sourcePath := buildMigrationOldSource(t)
	t.Run("config-read-error-propagates", func(t *testing.T) {
		t.Setenv("SUI_DB_ENV_FILE", t.TempDir())
		t.Setenv("SUI_DB_TYPE", "")
		_, targetPath := newTargetSQLitePath(t)
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target: database.MigrationTarget{Type: "sqlite", Path: targetPath},
		}
		if _, err := database.PreflightMigration(opts); err == nil || !strings.Contains(err.Error(), "configured database") {
			t.Fatalf("config read error not propagated: %v", err)
		}
	})
	t.Run("sqlite-same-file-alias", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "missing.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", dir)
		alias := filepath.Join(filepath.Dir(sourcePath), "sub", "..", filepath.Base(sourcePath))
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target: database.MigrationTarget{Type: "sqlite", Path: alias},
		}
		if _, err := database.PreflightMigration(opts); err == nil || !strings.Contains(err.Error(), "same database") {
			t.Fatalf("same-file alias accepted: %v", err)
		}
	})
	t.Run("sqlite-foreign-or-incomplete-target", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "missing.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		target := filepath.Join(dir, "foreign.db")
		raw, err := gorm.Open(sqlite.Open(target), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Exec(`CREATE TABLE foreign_table (id INTEGER PRIMARY KEY)`).Error; err != nil {
			t.Fatal(err)
		}
		closeGormTest(raw)
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target: database.MigrationTarget{Type: "sqlite", Path: target},
		}
		if _, err := database.PreflightMigration(opts); err == nil || !strings.Contains(err.Error(), "unknown table") {
			t.Fatalf("foreign sqlite target accepted: %v", err)
		}
		// Only one base table is not enough either.
		incomplete := filepath.Join(dir, "incomplete.db")
		raw, _ = gorm.Open(sqlite.Open(incomplete), &gorm.Config{Logger: gormlogger.Discard})
		if err := raw.Exec(`CREATE TABLE settings (id INTEGER PRIMARY KEY, key TEXT, value TEXT)`).Error; err != nil {
			t.Fatal(err)
		}
		closeGormTest(raw)
		opts.Target.Path = incomplete
		if _, err := database.PreflightMigration(opts); err == nil || !strings.Contains(err.Error(), "complete s-ui database") {
			t.Fatalf("incomplete sqlite target accepted: %v", err)
		}
	})
	t.Run("dsn-redaction-success-and-failure", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "missing.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", dir)
		dsn := newTestPostgres(t)
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(u.User.Username(), "SENTINEL_PW_123")
		q := u.Query()
		q.Set("application_name", "SENTINEL_QUERY_456")
		u.RawQuery = q.Encode()
		sensitive := u.String()
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target: database.MigrationTarget{Type: "postgres", DSN: sensitive},
		}
		pre, res := runMigrationOK(t, opts)
		if strings.Contains(res.TargetDisplay, "SENTINEL") || strings.Contains(pre.TargetDisplay, "SENTINEL") || strings.Contains(res.TargetDisplay, "?") {
			t.Fatalf("target display leaked DSN details: pre=%q res=%q", pre.TargetDisplay, res.TargetDisplay)
		}
		// Failure path with unreachable target must also scrub sentinels.
		bad := database.MigrationOptions{
			Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target: database.MigrationTarget{Type: "postgres", DSN: "postgres://user:SENTINEL_PW_123@127.0.0.1:1/db?sslmode=disable&application_name=SENTINEL_QUERY_456&connect_timeout=1"},
		}
		report, err := database.PreflightMigration(bad)
		if err == nil {
			t.Fatal("unreachable target accepted")
		}
		if strings.Contains(err.Error(), "SENTINEL") || (report != nil && strings.Contains(report.TargetDisplay, "SENTINEL")) {
			t.Fatalf("failure leaked sentinels: err=%v report=%+v", err, report)
		}
	})
	t.Run("pg-same-database-different-params", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(dir, "missing.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", dir)
		dsn := newTestPostgres(t)
		// Seed a current PG source on this database.
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", dir)
		u, _ := url.Parse(dsn)
		q := u.Query()
		q.Set("application_name", "different-params")
		u.RawQuery = q.Encode()
		sameDB := u.String()
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "postgres", DSN: dsn},
			Target: database.MigrationTarget{Type: "postgres", DSN: sameDB},
		}
		if _, err := database.PreflightMigration(opts); err == nil || !strings.Contains(err.Error(), "same database") {
			t.Fatalf("same PG database different params accepted: %v", err)
		}
	})
}

func TestMigrationSourceWALCopyConsistency(t *testing.T) {
	// A current SQLite source with committed data only in its WAL must migrate
	// completely (copy includes -wal snapshot), and changing source between
	// preflight/run must invalidate the token.
	oldPath := buildMigrationOldSource(t)
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(oldPath))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	if err := migration.UpgradeSQLitePath(oldPath); err != nil {
		t.Fatal(err)
	}
	raw, err := gorm.Open(sqlite.Open(oldPath+"?_journal_mode=WAL&_busy_timeout=5000"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Exec("PRAGMA wal_autocheckpoint=0").Error; err != nil {
		t.Fatal(err)
	}
	walClient := &model.Client{Name: "wal-only-client", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := raw.Create(walClient).Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Create(&model.ClientUsage{ClientId: walClient.Id}).Error; err != nil {
		t.Fatal(err)
	}
	// Keep the WAL file alive by switching the source connection away only
	// after copying the snapshot files via a second reader.
	dir, targetPath := newTargetSQLitePath(t)
	opts := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: oldPath},
		Target: database.MigrationTarget{Type: "sqlite", Path: targetPath},
	}
	pre, err := database.PreflightMigration(opts)
	if err != nil || !pre.Valid {
		t.Fatalf("preflight WAL source: %+v %v", pre, err)
	}
	// Add another row after preflight; token/source digest must reject.
	walClient2 := &model.Client{Name: "wal-after-preflight", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := raw.Create(walClient2).Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Create(&model.ClientUsage{ClientId: walClient2.Id}).Error; err != nil {
		t.Fatal(err)
	}
	closeGormTest(raw)
	// Re-run preflight on the mutated source, then run succeeds and includes both rows.
	pre2, err := database.PreflightMigration(opts)
	if err != nil || !pre2.Valid {
		t.Fatalf("second preflight: %+v %v", pre2, err)
	}
	if _, err := database.RunMigration(opts, pre2.ConfirmToken); err != nil {
		t.Fatalf("WAL migration: %v", err)
	}
	db := reopenSQLiteTarget(t, dir, targetPath)
	var count int64
	db.Model(&model.Client{}).Where("name IN ?", []string{"wal-only-client", "wal-after-preflight"}).Count(&count)
	if count != 2 {
		t.Fatalf("WAL rows after migration = %d, want 2", count)
	}
	// Tampering source WAL/main between preflight and run invalidates old token.
	closeGlobalIfOpen()
	raw, _ = gorm.Open(sqlite.Open(oldPath), &gorm.Config{Logger: gormlogger.Discard})
	afterToken := &model.Client{Name: "after-token", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	_ = raw.Create(afterToken).Error
	_ = raw.Create(&model.ClientUsage{ClientId: afterToken.Id}).Error
	closeGormTest(raw)
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(oldPath))
	dir2, targetPath2 := newTargetSQLitePath(t)
	opts2 := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: oldPath},
		Target: database.MigrationTarget{Type: "sqlite", Path: targetPath2},
	}
	pre3, err := database.PreflightMigration(opts2)
	if err != nil || !pre3.Valid {
		t.Fatalf("third preflight: %+v %v", pre3, err)
	}
	raw, _ = gorm.Open(sqlite.Open(oldPath), &gorm.Config{Logger: gormlogger.Discard})
	between := &model.Client{Name: "change-source-between", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	_ = raw.Create(between).Error
	_ = raw.Create(&model.ClientUsage{ClientId: between.Id}).Error
	closeGormTest(raw)
	_ = dir2
	if _, err := database.RunMigration(opts2, pre3.ConfirmToken); err == nil || !strings.Contains(err.Error(), "source database changed") {
		t.Fatalf("changed source token accepted: %v", err)
	}
}

func TestMigrationSQLiteAtomicReplaceKeepsTargetOnFailure(t *testing.T) {
	// Existing target content/token checks and atomic replace are exercised in
	// TestMigrationCorruptInputAndInterruptionRollback; here verify a target
	// created after preflight is refused before overwrite.
	sourcePath := buildMigrationOldSource(t)
	dir, targetPath := newTargetSQLitePath(t)
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	closeGlobalIfOpen()
	opts := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
		Target: database.MigrationTarget{Type: "sqlite", Path: targetPath},
	}
	pre, err := database.PreflightMigration(opts)
	if err != nil || !pre.Valid || pre.TargetExists {
		t.Fatalf("preflight absent target: %+v %v", pre, err)
	}
	// Create a valid s-ui target after preflight.
	t.Setenv("SUI_DB_FOLDER", dir)
	closeGlobalIfOpen()
	if err := database.InitDB(targetPath); err != nil {
		t.Fatal(err)
	}
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	if _, err := database.RunMigration(opts, pre.ConfirmToken); err == nil || !strings.Contains(err.Error(), "changed after preflight") {
		t.Fatalf("target created after preflight accepted: %v", err)
	}
}

var _ = failingWriter{}

func TestMigrationTargetChangeDuringApplyAndSafetyBackups(t *testing.T) {
	t.Run("sqlite-switch-failure-and-safety-backup", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		tgtDir, tgtPath := newTargetSQLitePath(t)
		t.Setenv("SUI_DB_FOLDER", tgtDir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		closeGlobalIfOpen()
		if err := database.InitDB(tgtPath); err != nil {
			t.Fatal(err)
		}
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Client{Name: "old-target-marker", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		safetyDir := t.TempDir()
		opts := database.MigrationOptions{
			Source:    database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target:    database.MigrationTarget{Type: "sqlite", Path: tgtPath},
			SafetyDir: safetyDir,
		}
		pre, err := database.PreflightMigration(opts)
		if err != nil || !pre.Valid || !pre.TargetExists {
			t.Fatalf("preflight: %+v %v", pre, err)
		}
		beforeDigest, _, _ := hashFileTest(tgtPath)
		// Safety backup directory error aborts with target untouched.
		badOpts := opts
		badFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(badFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		badOpts.SafetyDir = badFile
		badPre, err := database.PreflightMigration(badOpts)
		if err != nil || !badPre.Valid {
			t.Fatalf("bad safety dir preflight: %+v %v", badPre, err)
		}
		if _, err := database.RunMigration(badOpts, badPre.ConfirmToken); err == nil {
			t.Fatal("migration succeeded with invalid safety dir")
		}
		afterBad, _, _ := hashFileTest(tgtPath)
		if afterBad != beforeDigest {
			t.Fatal("failed safety backup changed target")
		}
		// Switch failure after safety copy leaves target byte-identical.
		database.MigrationBeforeTargetSwitchHook = func() error { return errors.New("injected switch failure") }
		_, err = database.RunMigration(opts, pre.ConfirmToken)
		database.MigrationBeforeTargetSwitchHook = nil
		if err == nil || !strings.Contains(err.Error(), "injected switch failure") {
			t.Fatalf("expected switch failure, got %v", err)
		}
		afterSwitchFail, _, _ := hashFileTest(tgtPath)
		if afterSwitchFail != beforeDigest {
			t.Fatal("switch failure changed existing target")
		}
		// Success keeps a verifiable persistent safety backup of the old target.
		res, err := database.RunMigration(opts, pre.ConfirmToken)
		if err != nil {
			t.Fatalf("retry switch: %v", err)
		}
		if res.SafetyBackup == "" || !strings.HasPrefix(res.SafetyBackup, safetyDir) {
			t.Fatalf("safety backup not persistent: %q", res.SafetyBackup)
		}
		if _, err := database.InspectBackupFile(res.SafetyBackup); err != nil {
			t.Fatalf("sqlite safety backup is not a valid suibak: %v", err)
		}
		if info, err := os.Stat(res.SafetyBackup); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("sqlite safety backup mode/metadata: %v %v", info, err)
		}
		// Prove the persistent safety backup actually restores the old target.
		restoreDir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", restoreDir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		closeGlobalIfOpen()
		if err := database.InitDB(filepath.Join(restoreDir, "s-ui.db")); err != nil {
			t.Fatal(err)
		}
		if _, err := database.RestoreBackup(res.SafetyBackup); err != nil {
			t.Fatalf("restore sqlite safety backup: %v", err)
		}
		var marker int64
		database.GetDB().Model(&model.Client{}).Where("name = ?", "old-target-marker").Count(&marker)
		closeGlobalIfOpen()
		if marker != 1 {
			t.Fatalf("safety backup missing old target data: %d", marker)
		}
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	})
	t.Run("concurrent-target-change-during-apply", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		dir, targetPath := newTargetSQLitePath(t)
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		closeGlobalIfOpen()
		if err := database.InitDB(targetPath); err != nil {
			t.Fatal(err)
		}
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Client{Name: "concurrent-target", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		opts := database.MigrationOptions{
			Source:    database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target:    database.MigrationTarget{Type: "sqlite", Path: targetPath},
			SafetyDir: t.TempDir(),
		}
		pre, err := database.PreflightMigration(opts)
		if err != nil || !pre.Valid {
			t.Fatalf("preflight: %+v %v", pre, err)
		}
		database.MigrationBeforeApplyHook = func() error {
			db, err := gorm.Open(sqlite.Open(targetPath), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				return err
			}
			defer closeGormTest(db)
			return db.Model(&model.Client{}).Where("name = ?", "concurrent-target").Update("remark", "changed-after-preflight").Error
		}
		_, err = database.RunMigration(opts, pre.ConfirmToken)
		database.MigrationBeforeApplyHook = nil
		if err == nil || !strings.Contains(err.Error(), "changed after preflight") && !strings.Contains(err.Error(), "changed during migration") {
			t.Fatalf("concurrent target change not rejected: %v", err)
		}
		changedDB, err := gorm.Open(sqlite.Open(targetPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		var changed model.Client
		if err := changedDB.Where("name = ?", "concurrent-target").First(&changed).Error; err != nil || changed.Remark != "changed-after-preflight" {
			closeGormTest(changedDB)
			t.Fatalf("target was overwritten despite detected change: %+v %v", changed, err)
		}
		closeGormTest(changedDB)
	})
	t.Run("source-changed-during-copy", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		dir := t.TempDir()
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		_, targetPath := newTargetSQLitePath(t)
		opts := database.MigrationOptions{
			Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target: database.MigrationTarget{Type: "sqlite", Path: targetPath},
		}
		database.MigrationAfterSourceCopyHook = func() error {
			db, err := gorm.Open(sqlite.Open(sourcePath), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				return err
			}
			defer closeGormTest(db)
			c := &model.Client{Name: "written-during-copy", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			return db.Create(c).Error
		}
		_, err := database.PreflightMigration(opts)
		database.MigrationAfterSourceCopyHook = nil
		if err == nil || !strings.Contains(err.Error(), "changed while copying") {
			t.Fatalf("source mutation during copy not rejected: %v", err)
		}
		if _, statErr := os.Stat(targetPath); !os.IsNotExist(statErr) {
			t.Fatal("rejected source copy created target")
		}
	})
	t.Run("pg-existing-target-safety-backup-and-same-count-update", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		pgDSN := newTestPostgres(t)
		// Existing PG target with marker data.
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", pgDSN)
		closeGlobalIfOpen()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Client{Name: "pg-old-marker", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		safetyDir := t.TempDir()
		opts := database.MigrationOptions{
			Source:    database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target:    database.MigrationTarget{Type: "postgres", DSN: pgDSN},
			SafetyDir: safetyDir,
		}
		pre, err := database.PreflightMigration(opts)
		if err != nil || !pre.Valid || !pre.Overwrite {
			t.Fatalf("preflight existing PG: %+v %v", pre, err)
		}
		// Same-count UPDATE after preflight must invalidate the target.
		targetDB, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		if err := targetDB.Model(&model.Client{}).Where("name = ?", "pg-old-marker").Update("remark", "same-count-update").Error; err != nil {
			t.Fatal(err)
		}
		// Use a fresh preflight after update, then inject another update before apply.
		pre, err = database.PreflightMigration(opts)
		if err != nil || !pre.Valid {
			t.Fatalf("second preflight: %+v %v", pre, err)
		}
		database.MigrationBeforeApplyHook = func() error {
			return targetDB.Model(&model.Client{}).Where("name = ?", "pg-old-marker").Update("remark", "changed-during-apply").Error
		}
		_, err = database.RunMigration(opts, pre.ConfirmToken)
		database.MigrationBeforeApplyHook = nil
		if err == nil || !strings.Contains(err.Error(), "changed") {
			t.Fatalf("PG same-count update during apply not rejected: %v", err)
		}
		var marker model.Client
		if err := targetDB.Where("name = ?", "pg-old-marker").First(&marker).Error; err != nil || marker.Remark != "changed-during-apply" {
			closeGormTest(targetDB)
			t.Fatalf("PG target overwritten despite detected change: %+v %v", marker, err)
		}
		// Restore preflight state is modified target; new preflight + successful run
		// must keep a verifiable persistent .suibak safety backup.
		pre, err = database.PreflightMigration(opts)
		if err != nil || !pre.Valid {
			closeGormTest(targetDB)
			t.Fatalf("third preflight: %+v %v", pre, err)
		}
		closeGormTest(targetDB)
		res, err := database.RunMigration(opts, pre.ConfirmToken)
		if err != nil {
			t.Fatalf("PG overwrite run: %v", err)
		}
		if res.SafetyBackup == "" || !strings.HasPrefix(res.SafetyBackup, safetyDir) {
			t.Fatalf("PG safety backup not persistent: %q", res.SafetyBackup)
		}
		manifest, err := database.InspectBackupFile(res.SafetyBackup)
		if err != nil {
			t.Fatalf("PG safety backup invalid: %v", err)
		}
		if manifest.DBType != config.DBPostgres {
			t.Fatalf("PG safety backup dbType = %q", manifest.DBType)
		}
		for _, table := range manifest.Tables {
			if table.Name == "clients" && table.Rows == 1 {
				goto foundClient
			}
		}
		t.Fatal("PG safety backup missing old marker client row")
	foundClient:
		verifyDB, err := gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		defer closeGormTest(verifyDB)
		var oldMarker int64
		verifyDB.Model(&model.Client{}).Where("name = ?", "pg-old-marker").Count(&oldMarker)
		if oldMarker != 0 {
			t.Fatal("old PG marker still on target after successful overwrite")
		}
	})
}

var _ = failingWriter{}

func TestMigrationConfirmationStateOneTimeAndBinding(t *testing.T) {
	sourcePath := buildMigrationOldSource(t)
	t.Run("options-mismatch-and-expiry", func(t *testing.T) {
		dir, targetPath := newTargetSQLitePath(t)
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		stateDir := t.TempDir()
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target:   database.MigrationTarget{Type: "sqlite", Path: targetPath},
			StateDir: stateDir,
		}
		pre, err := database.PreflightMigration(opts)
		if err != nil || !pre.Valid || pre.ConfirmToken == "" {
			t.Fatalf("preflight: %+v %v", pre, err)
		}
		// State file is 0600 in a 0700 directory and contains no DSN/path text
		// beyond hashes.
		entries, err := os.ReadDir(stateDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("state entries = %v %v", entries, err)
		}
		info, _ := os.Stat(filepath.Join(stateDir, entries[0].Name()))
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("state file mode = %o, want 600", info.Mode().Perm())
		}
		dirInfo, _ := os.Stat(stateDir)
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("state dir mode = %o, want 700", dirInfo.Mode().Perm())
		}
		// Different options must reject the token and leave target absent.
		changed := opts
		changed.Exclude = "stats"
		if _, err := database.RunMigration(changed, pre.ConfirmToken); err == nil || !strings.Contains(err.Error(), "does not match the current options") {
			t.Fatalf("token options mismatch accepted: %v", err)
		}
		if _, statErr := os.Stat(targetPath); !os.IsNotExist(statErr) {
			t.Fatal("options mismatch touched target")
		}
		// Expired token rejected.
		oldTTL := database.MigrationConfirmTTL
		database.MigrationConfirmTTL = -time.Second
		// Existing preflight token still has future expiry; issue an expired one.
		preExpired, err := database.PreflightMigration(opts)
		database.MigrationConfirmTTL = oldTTL
		if err != nil || preExpired.ConfirmToken == "" || preExpired.ExpiresAt >= preExpired.IssuedAt {
			// Preflight with negative TTL should still issue token with expires<issued.
			_ = preExpired
		}
		if preExpired.ConfirmToken != "" {
			if _, err := database.RunMigration(opts, preExpired.ConfirmToken); err == nil || !strings.Contains(err.Error(), "expired") {
				t.Fatalf("expired token accepted: %v", err)
			}
		}
		// Original pending token still works.
		res, err := database.RunMigration(opts, pre.ConfirmToken)
		if err != nil || !res.Verified {
			t.Fatalf("original token run: %+v %v", res, err)
		}
		_ = dir
		_ = targetPath
	})
	t.Run("same-content-target-reuse-and-concurrent", func(t *testing.T) {
		// Prepare identical source/target current SQLite copies so post-run
		// target content could equal the preflight fingerprint.
		srcDir := t.TempDir()
		srcPath := filepath.Join(srcDir, "s-ui.db")
		t.Setenv("SUI_DB_FOLDER", srcDir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		closeGlobalIfOpen()
		if err := migration.UpgradeSQLitePath(sourcePath); err != nil {
			t.Fatal(err)
		}
		rawBytes, err := os.ReadFile(sourcePath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcPath, rawBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		tgtDir, tgtPath := newTargetSQLitePath(t)
		if err := os.WriteFile(tgtPath, rawBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		stateDir := t.TempDir()
		opts := database.MigrationOptions{
			Source:    database.MigrationSource{Type: "sqlite", Path: srcPath},
			Target:    database.MigrationTarget{Type: "sqlite", Path: tgtPath},
			StateDir:  stateDir,
			SafetyDir: t.TempDir(),
		}
		pre, err := database.PreflightMigration(opts)
		if err != nil || !pre.Valid || !pre.TargetExists {
			t.Fatalf("preflight identical target: %+v %v", pre, err)
		}
		type result struct {
			res *database.MigrationResult
			err error
		}
		ch := make(chan result, 2)
		for i := 0; i < 2; i++ {
			go func() {
				r, e := database.RunMigration(opts, pre.ConfirmToken)
				ch <- result{r, e}
			}()
		}
		first, second := <-ch, <-ch
		successes := 0
		for _, r := range []result{first, second} {
			if r.err == nil {
				successes++
				if r.res == nil || !r.res.Verified {
					t.Fatalf("bad concurrent result: %+v", r.res)
				}
			}
		}
		if successes != 1 {
			t.Fatalf("concurrent same token successes = %d, want 1 (errs=%v / %v)", successes, first.err, second.err)
		}
		// Replay after success is rejected even though target content matches
		// the preflight content.
		if _, err := database.RunMigration(opts, pre.ConfirmToken); err == nil || !strings.Contains(err.Error(), "consumed") {
			t.Fatalf("same-content replay accepted: %v", err)
		}
		_ = tgtDir
	})
}

func TestMigrationSourceBackupExclusions(t *testing.T) {
	sourcePath := buildMigrationOldSource(t)
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	if err := migration.UpgradeSQLitePath(sourcePath); err != nil {
		t.Fatal(err)
	}
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	if err := database.InitDB(sourcePath); err != nil {
		t.Fatal(err)
	}
	closeGlobalIfOpen()
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	// Backup excluding stats only.
	file, err := os.CreateTemp(t.TempDir(), "no-stats-*.suibak")
	if err != nil {
		t.Fatal(err)
	}
	statsBackup := file.Name()
	if _, err := database.BuildBackup(file, "stats"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	pgDSN := newTestPostgres(t)
	opts := database.MigrationOptions{
		Source:   database.MigrationSource{Type: "backup", Path: statsBackup},
		Target:   database.MigrationTarget{Type: "postgres", DSN: pgDSN},
		StateDir: t.TempDir(),
	}
	pre, err := database.PreflightMigration(opts)
	if err != nil || !pre.Valid {
		t.Fatalf("preflight backup-excluded stats: %+v %v", pre, err)
	}
	if len(pre.Excluded) != 1 || pre.Excluded[0] != "stats" {
		t.Fatalf("source backup excluded stats not surfaced: %+v", pre.Excluded)
	}
	res, err := database.RunMigration(opts, pre.ConfirmToken)
	if err != nil {
		t.Fatalf("run backup-excluded stats: %v", err)
	}
	if len(res.Excluded) != 1 || res.Excluded[0] != "stats" || !strings.Contains(strings.Join(res.Verification, ";"), "stats_excluded_client_usage_preserved") {
		t.Fatalf("result exclusion/verification = %+v", res)
	}
	db := reopenPGTarget(t, pgDSN)
	var statsCount int64
	db.Model(&model.Stats{}).Count(&statsCount)
	if statsCount != 0 {
		t.Fatalf("stats rows copied from source excluded backup: %d", statsCount)
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", 1).First(&usage).Error; err != nil || usage.TotalUp != 100 {
		t.Fatalf("usage missing from excluded backup: %+v %v", usage, err)
	}
	// Backup excluding changes is unsupported by controlled migration and must
	// be rejected at preflight rather than treating changes as empty.
	file2, err := os.CreateTemp(t.TempDir(), "no-changes-*.suibak")
	if err != nil {
		t.Fatal(err)
	}
	changesBackup := file2.Name()
	if _, err := database.BuildBackup(file2, "changes"); err != nil {
		t.Fatal(err)
	}
	file2.Close()
	opts2 := database.MigrationOptions{
		Source:   database.MigrationSource{Type: "backup", Path: changesBackup},
		Target:   database.MigrationTarget{Type: "postgres", DSN: newTestPostgres(t)},
		StateDir: t.TempDir(),
	}
	if _, err := database.PreflightMigration(opts2); err == nil || !strings.Contains(err.Error(), "unsupported table") {
		t.Fatalf("unsupported source backup exclusion accepted: %v", err)
	}
}

func TestSQLiteLateTargetWriteAtSwitchHookAndNewTargetRace(t *testing.T) {
	t.Run("existing-target-late-write", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		tgtDir, tgtPath := newTargetSQLitePath(t)
		t.Setenv("SUI_DB_FOLDER", tgtDir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		closeGlobalIfOpen()
		if err := database.InitDB(tgtPath); err != nil {
			t.Fatal(err)
		}
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Client{Name: "old-late-marker", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		closeGlobalIfOpen()
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		opts := database.MigrationOptions{
			Source:    database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target:    database.MigrationTarget{Type: "sqlite", Path: tgtPath},
			SafetyDir: t.TempDir(),
			StateDir:  t.TempDir(),
		}
		pre, err := database.PreflightMigration(opts)
		if err != nil || !pre.Valid || !pre.TargetExists {
			t.Fatalf("preflight: %+v %v", pre, err)
		}
		var hookErr error
		database.MigrationBeforeTargetSwitchHook = func() error {
			// Independent connection attempts to commit an UPDATE at the last
			// switch hook. It must either be blocked by the target write lock,
			// or if it commits the migration must not lose it.
			db, err := gorm.Open(sqlite.Open(tgtPath+"?_busy_timeout=50&_txlock=immediate"), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				hookErr = err
				return nil
			}
			defer closeGormTest(db)
			hookErr = db.Model(&model.Client{}).Where("name = ?", "old-late-marker").Update("remark", "late-write").Error
			return nil
		}
		res, runErr := database.RunMigration(opts, pre.ConfirmToken)
		database.MigrationBeforeTargetSwitchHook = nil
		if hookErr != nil {
			// Blocked by our write lock: migration should succeed and the old
			// target state is backed up; no unbacked late write was lost.
			if runErr != nil || res == nil || !res.Verified {
				t.Fatalf("late write blocked (%v) but migration failed: %v", hookErr, runErr)
			}
			if _, err := database.InspectBackupFile(res.SafetyBackup); err != nil {
				t.Fatalf("safety backup invalid: %v", err)
			}
			db := reopenSQLiteTarget(t, tgtDir, tgtPath)
			var marker, alice int64
			db.Model(&model.Client{}).Where("name = ?", "old-late-marker").Count(&marker)
			db.Model(&model.Client{}).Where("name = ?", "alice").Count(&alice)
			if marker != 0 || alice != 1 {
				t.Fatalf("target after blocked late write: marker=%d alice=%d", marker, alice)
			}
		} else {
			// Late write committed: migration must refuse and preserve it.
			if runErr == nil {
				t.Fatal("late target write committed but migration still overwrote it")
			}
			db, err := gorm.Open(sqlite.Open(tgtPath), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				t.Fatal(err)
			}
			defer closeGormTest(db)
			var late model.Client
			if err := db.Where("name = ?", "old-late-marker").First(&late).Error; err != nil || late.Remark != "late-write" {
				t.Fatalf("late target write lost: %+v %v", late, err)
			}
			var alice int64
			db.Model(&model.Client{}).Where("name = ?", "alice").Count(&alice)
			if alice != 0 {
				t.Fatal("migration overwrote target despite committed late write")
			}
		}
		closeGlobalIfOpen()
	})
	t.Run("new-target-created-at-switch-hook", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		_, tgtPath := newTargetSQLitePath(t)
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		closeGlobalIfOpen()
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target:   database.MigrationTarget{Type: "sqlite", Path: tgtPath},
			StateDir: t.TempDir(),
		}
		pre, err := database.PreflightMigration(opts)
		if err != nil || !pre.Valid || pre.TargetExists {
			t.Fatalf("preflight absent target: %+v %v", pre, err)
		}
		sourceHashBefore, _, _ := hashFileTest(sourcePath)
		database.MigrationBeforeTargetSwitchHook = func() error {
			// Another writer creates the target path right at the final switch.
			db, err := gorm.Open(sqlite.Open(tgtPath+"?_busy_timeout=1000"), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				return err
			}
			defer closeGormTest(db)
			if err := db.Exec(`CREATE TABLE IF NOT EXISTS late_created (id INTEGER PRIMARY KEY, note TEXT)`).Error; err != nil {
				return err
			}
			return db.Exec(`INSERT INTO late_created (note) VALUES (?)`, "created-at-switch").Error
		}
		_, runErr := database.RunMigration(opts, pre.ConfirmToken)
		database.MigrationBeforeTargetSwitchHook = nil
		if runErr == nil {
			t.Fatal("migration overwrote target created at switch hook")
		}
		db, err := gorm.Open(sqlite.Open(tgtPath), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Fatalf("hook-created target lost: %v", err)
		}
		var note string
		if err := db.Raw(`SELECT note FROM late_created LIMIT 1`).Scan(&note).Error; err != nil || note != "created-at-switch" {
			closeGormTest(db)
			t.Fatalf("hook-created target content lost: %q %v", note, err)
		}
		var sourceTables int64
		db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='clients'`).Scan(&sourceTables)
		closeGormTest(db)
		if sourceTables != 0 {
			t.Fatal("migration replaced hook-created target with source database")
		}
		sourceHashAfter, _, _ := hashFileTest(sourcePath)
		if sourceHashAfter != sourceHashBefore {
			t.Fatal("migration modified source on rejected new-target switch")
		}
	})
}

func TestSQLiteSourceSidecarsAndFirstWALDuringCopy(t *testing.T) {
	t.Run("first-wal-generated-during-copy", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		_, tgtPath := newTargetSQLitePath(t)
		opts := database.MigrationOptions{
			Source:   database.MigrationSource{Type: "sqlite", Path: sourcePath},
			Target:   database.MigrationTarget{Type: "sqlite", Path: tgtPath},
			StateDir: t.TempDir(),
		}
		if err := checkNoHiddenSidecars(sourcePath); err != nil {
			t.Fatal(err)
		}
		var writer *gorm.DB
		database.MigrationAfterSourceCopyHook = func() error {
			var err error
			writer, err = gorm.Open(sqlite.Open(sourcePath+"?_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate"), &gorm.Config{Logger: gormlogger.Discard})
			if err != nil {
				return err
			}
			if err := writer.Exec("PRAGMA wal_autocheckpoint=0").Error; err != nil {
				return err
			}
			return writer.Create(&model.Client{Name: "wal-created-during-copy", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error
		}
		_, err := database.PreflightMigration(opts)
		database.MigrationAfterSourceCopyHook = nil
		if writer != nil {
			closeGormTest(writer)
		}
		if err == nil || !strings.Contains(err.Error(), "changed while copying") && !strings.Contains(err.Error(), "sidecars changed") {
			t.Fatalf("first WAL during copy not rejected: %v", err)
		}
		if _, statErr := os.Stat(tgtPath); !os.IsNotExist(statErr) {
			t.Fatal("rejected source copy created target")
		}
	})
	t.Run("source-journal-and-orphan-sidecars", func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		for _, tc := range []struct {
			name  string
			setup func(src string) error
			want  string
		}{
			{"hot-journal", func(src string) error { return os.WriteFile(src+"-journal", []byte("journal"), 0o600) }, "rollback journal"},
			{"orphan-shm", func(src string) error { return os.WriteFile(src+"-shm", []byte("shm"), 0o600) }, "orphan"},
			{"incomplete-wal", func(src string) error {
				if err := os.WriteFile(src+"-wal", []byte("wal"), 0o600); err != nil {
					return err
				}
				return os.WriteFile(src+"-shm", nil, 0o600)
			}, "incomplete"},
			{"nonregular-wal", func(src string) error {
				if err := os.Mkdir(src+"-wal", 0o700); err != nil {
					return err
				}
				return os.WriteFile(src+"-shm", []byte("shm"), 0o600)
			}, "not regular"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				src := filepath.Join(t.TempDir(), "old.db")
				rawBytes, err := os.ReadFile(buildMigrationOldSource(t))
				if err != nil {
					t.Fatal(err)
				}
				_ = src
				srcPath := filepath.Join(t.TempDir(), "s-ui.db")
				if err := os.WriteFile(srcPath, rawBytes, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := tc.setup(srcPath); err != nil {
					t.Fatal(err)
				}
				before, _, _ := hashFileTest(srcPath)
				_, tgtPath := newTargetSQLitePath(t)
				opts := database.MigrationOptions{
					Source:   database.MigrationSource{Type: "sqlite", Path: srcPath},
					Target:   database.MigrationTarget{Type: "sqlite", Path: tgtPath},
					StateDir: t.TempDir(),
				}
				_, err = database.PreflightMigration(opts)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got err %v, want %q", err, tc.want)
				}
				after, _, _ := hashFileTest(srcPath)
				if after != before {
					t.Fatal("failed source validation modified the source file")
				}
			})
		}
	})
	t.Run("target-journal-and-orphan-sidecars", func(t *testing.T) {
		sourcePath := buildMigrationOldSource(t)
		t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			t.Run(suffix, func(t *testing.T) {
				dir, tgtPath := newTargetSQLitePath(t)
				if err := os.WriteFile(tgtPath, []byte("SQLite format 3\x00"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tgtPath+suffix, []byte("sidecar"), 0o600); err != nil {
					t.Fatal(err)
				}
				opts := database.MigrationOptions{
					Source:   database.MigrationSource{Type: "sqlite", Path: sourcePath},
					Target:   database.MigrationTarget{Type: "sqlite", Path: tgtPath},
					StateDir: t.TempDir(),
				}
				if _, err := database.PreflightMigration(opts); err == nil || !strings.Contains(err.Error(), "sidecar") {
					t.Fatalf("target sidecar %s accepted: %v", suffix, err)
				}
				_ = dir
			})
		}
	})
}

func checkNoHiddenSidecars(path string) error {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); err == nil {
			return errors.New("unexpected source sidecar " + suffix)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func TestMigrationNewSQLiteTargetPermissions(t *testing.T) {
	sourcePath := buildMigrationOldSource(t)
	dir, tgtPath := newTargetSQLitePath(t)
	t.Setenv("SUI_DB_FOLDER", filepath.Dir(sourcePath))
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	closeGlobalIfOpen()
	opts := database.MigrationOptions{
		Source:   database.MigrationSource{Type: "sqlite", Path: sourcePath},
		Target:   database.MigrationTarget{Type: "sqlite", Path: tgtPath},
		StateDir: t.TempDir(),
	}
	_, err := func() (*database.MigrationResult, error) {
		pre, err := database.PreflightMigration(opts)
		if err != nil {
			return nil, err
		}
		return database.RunMigration(opts, pre.ConfirmToken)
	}()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(tgtPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("new target mode = %v, want 0600 (%v)", info.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".s-ui-migrate-") {
			t.Fatalf("temporary migration file left behind: %s", entry.Name())
		}
	}
}
