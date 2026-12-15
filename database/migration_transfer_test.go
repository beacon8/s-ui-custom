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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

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
		if _, err := database.RunMigration(opts, pre.ConfirmToken); err == nil || !strings.Contains(err.Error(), "changed after preflight") {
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
	opts := database.MigrationOptions{
		Source: database.MigrationSource{Type: "sqlite", Path: sourcePath},
		Target: database.MigrationTarget{Type: "postgres", DSN: pgDSN},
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
