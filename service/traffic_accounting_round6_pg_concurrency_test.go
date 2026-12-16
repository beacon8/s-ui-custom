package service

import (
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func setupPGOnlyAccountingDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	db := setupTrafficAccountingDB(t)
	return db, dsn
}

func waitForPGLockWait(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var count int64
		if err := db.Raw(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		if count > 0 {
			return true
		}
		runtime.Gosched()
	}
	return false
}

func seedHistoryRow(t *testing.T, db *gorm.DB, bucket int64, tag string, traffic int64) {
	t.Helper()
	if err := db.Exec(`INSERT INTO stats (date_time, resource, tag, direction, traffic) VALUES (?, 'outbound', ?, true, ?)`, bucket, tag, traffic).Error; err != nil {
		t.Fatal(err)
	}
}

func readOutboundTraffic(t *testing.T, db *gorm.DB, bucket int64) (a, b int64) {
	t.Helper()
	var rows []struct {
		Tag     string
		Traffic int64
	}
	if err := db.Raw(`SELECT tag, traffic FROM stats WHERE date_time = ? AND resource = 'outbound' AND direction = true ORDER BY tag`, bucket).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		switch row.Tag {
		case "a":
			a = row.Traffic
		case "b":
			b = row.Traffic
		}
	}
	return a, b
}

// runPGHistoryOverlap deterministically reproduces the concurrent-insert
// ordering: a row lock on a blocks transaction A's history write, transaction
// B inserts/adds b and commits, then the lock is released and A finishes.
// With the two-step UPDATE + NOT EXISTS path A's fallback snapshot sees B's b
// and skips A's increment (b stays 20); with atomic upsertStats both additions
// are preserved (b=27).
func runPGHistoryOverlap(t *testing.T, db, db2 *gorm.DB, bucket int64, rollbackA bool) (a, b int64, waited bool) {
	t.Helper()
	seedHistoryRow(t, db, bucket, "a", 100)
	txL := db.Begin()
	if txL.Error != nil {
		t.Fatal(txL.Error)
	}
	var lockedID uint64
	if err := txL.Raw(`SELECT id FROM stats WHERE date_time = ? AND resource = 'outbound' AND tag = 'a' AND direction = true FOR UPDATE`, bucket).Scan(&lockedID).Error; err != nil {
		txL.Rollback()
		t.Fatal(err)
	}
	if lockedID == 0 {
		txL.Rollback()
		t.Fatalf("failed to lock existing row a at bucket %d", bucket)
	}
	rowsA := []model.Stats{
		{Resource: "outbound", Tag: "a", Direction: true, Traffic: 5},
		{Resource: "outbound", Tag: "b", Direction: true, Traffic: 7},
	}
	upsertDone := make(chan error, 1)
	finishDone := make(chan error, 1)
	decision := make(chan bool, 1)
	go func() {
		tx := db2.Begin()
		if tx.Error != nil {
			upsertDone <- tx.Error
			return
		}
		if err := upsertStats(tx, rowsA, bucket); err != nil {
			_ = tx.Rollback().Error
			upsertDone <- err
			return
		}
		upsertDone <- nil
		commit := <-decision
		if commit {
			finishDone <- tx.Commit().Error
		} else {
			finishDone <- tx.Rollback().Error
		}
	}()
	waited = waitForPGLockWait(t, db)
	if !waited {
		txL.Rollback()
		<-upsertDone
		decision <- false
		<-finishDone
		t.Fatalf("transaction A did not enter the target lock-wait interleaving at bucket %d", bucket)
	}
	// Transaction B uses production history write on another independent
	// connection and inserts b=20 while A is blocked on row a.
	txB := db.Begin()
	if txB.Error != nil {
		txL.Rollback()
		<-upsertDone
		decision <- false
		<-finishDone
		t.Fatal(txB.Error)
	}
	bRows := []model.Stats{{Resource: "outbound", Tag: "b", Direction: true, Traffic: 20}}
	if err := upsertStats(txB, bRows, bucket); err != nil {
		_ = txB.Rollback().Error
		txL.Rollback()
		<-upsertDone
		decision <- false
		<-finishDone
		t.Fatalf("transaction B history write: %v", err)
	}
	if err := txB.Commit().Error; err != nil {
		txL.Rollback()
		<-upsertDone
		decision <- false
		<-finishDone
		t.Fatalf("transaction B commit: %v", err)
	}
	if err := txL.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-upsertDone:
		if err != nil {
			decision <- false
			<-finishDone
			t.Fatalf("transaction A history write: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("transaction A history write did not finish after releasing row lock")
	}
	decision <- !rollbackA
	select {
	case err := <-finishDone:
		if err != nil {
			t.Fatalf("transaction A finish rollback=%v: %v", rollbackA, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("transaction A commit/rollback did not finish")
	}
	a, b = readOutboundTraffic(t, db, bucket)
	return a, b, true
}

func TestTrafficAccountingPGHistoryConcurrentInsertAtomicBothDirections(t *testing.T) {
	db, dsn := setupPGOnlyAccountingDB(t)
	db2, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open second independent PG connection: %v", err)
	}
	sqlDB2, err := db2.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB2.Close() })

	const bucketCommit = int64(1893456000)
	a, b, waited := runPGHistoryOverlap(t, db, db2, bucketCommit, false)
	t.Logf("PG_HISTORY_OVERLAP bucket=%d mode=commit traffic_a=%d traffic_b=%d lock_wait_observed=%v expected_a=105 expected_b=27", bucketCommit, a, b, waited)
	if !waited {
		t.Fatal("target interleaving was not entered")
	}
	if a != 105 || b != 27 {
		t.Fatalf("concurrent additive traffic = a:%d b:%d, want a:105 b:27 (silent loss of new-key increment)", a, b)
	}

	// Rollback and replay: B's 20 remains after A rolls back; replaying A in a
	// fresh transaction adds 5/7 exactly once to 100/20.
	const bucketRollback = int64(1893456060)
	seedHistoryRow(t, db, bucketRollback, "a", 100)
	txL := db.Begin()
	if txL.Error != nil {
		t.Fatal(txL.Error)
	}
	var lockedID uint64
	if err := txL.Raw(`SELECT id FROM stats WHERE date_time = ? AND resource = 'outbound' AND tag = 'a' AND direction = true FOR UPDATE`, bucketRollback).Scan(&lockedID).Error; err != nil {
		txL.Rollback()
		t.Fatal(err)
	}
	rowsA := []model.Stats{
		{Resource: "outbound", Tag: "a", Direction: true, Traffic: 5},
		{Resource: "outbound", Tag: "b", Direction: true, Traffic: 7},
	}
	upsertDone := make(chan error, 1)
	finishDone := make(chan error, 1)
	decision := make(chan bool, 1)
	go func() {
		tx := db2.Begin()
		if tx.Error != nil {
			upsertDone <- tx.Error
			return
		}
		if err := upsertStats(tx, rowsA, bucketRollback); err != nil {
			_ = tx.Rollback().Error
			upsertDone <- err
			return
		}
		upsertDone <- nil
		if <-decision {
			finishDone <- tx.Commit().Error
		} else {
			finishDone <- tx.Rollback().Error
		}
	}()
	if !waitForPGLockWait(t, db) {
		txL.Rollback()
		<-upsertDone
		decision <- false
		<-finishDone
		t.Fatal("rollback fixture: A did not enter target lock-wait interleaving")
	}
	txB := db.Begin()
	if txB.Error != nil {
		txL.Rollback()
		t.Fatal(txB.Error)
	}
	if err := upsertStats(txB, []model.Stats{{Resource: "outbound", Tag: "b", Direction: true, Traffic: 20}}, bucketRollback); err != nil {
		txB.Rollback()
		txL.Rollback()
		t.Fatal(err)
	}
	if err := txB.Commit().Error; err != nil {
		txL.Rollback()
		t.Fatal(err)
	}
	if err := txL.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-upsertDone:
		if err != nil {
			decision <- false
			<-finishDone
			t.Fatalf("rollback fixture A write: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rollback fixture A did not finish")
	}
	decision <- false // A rolls back
	select {
	case err := <-finishDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rollback fixture A rollback did not finish")
	}
	rbA, rbB := readOutboundTraffic(t, db, bucketRollback)
	if rbA != 100 || rbB != 20 {
		t.Fatalf("after A rollback traffic = a:%d b:%d, want a:100 b:20", rbA, rbB)
	}
	// Replay A in a new transaction; both additions land once.
	txReplay := db.Begin()
	if txReplay.Error != nil {
		t.Fatal(txReplay.Error)
	}
	if err := upsertStats(txReplay, rowsA, bucketRollback); err != nil {
		txReplay.Rollback()
		t.Fatalf("replay A: %v", err)
	}
	if err := txReplay.Commit().Error; err != nil {
		t.Fatal(err)
	}
	replayA, replayB := readOutboundTraffic(t, db, bucketRollback)
	if replayA != 105 || replayB != 27 {
		t.Fatalf("after replay traffic = a:%d b:%d, want a:105 b:27", replayA, replayB)
	}
	t.Logf("PG_HISTORY_REPLAY bucket=%d after_rollback=%d/%d after_replay=%d/%d", bucketRollback, rbA, rbB, replayA, replayB)
}

func TestTrafficAccountingPGHistoryRollbackReplayACK(t *testing.T) {
	db, _ := setupPGOnlyAccountingDB(t)
	c := model.Client{Id: 1, Name: "cap-000000", Enable: true}
	if err := db.Create(&c).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
		t.Fatal(err)
	}
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	tracker := core.NewSessionTracker()
	readBuf := make([]byte, 4096)
	writeBuf := make([]byte, 4096)
	for i := range writeBuf {
		writeBuf[i] = 'd'
	}
	capacityInjectTraffic(t, tracker, 0, 0, "cap-000000", "cap-out-000000", readBuf, writeBuf,
		M.ParseSocksaddr("10.0.0.1:1234"), M.ParseSocksaddr("example.com:443"))
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
	res, err := acc.Sample(tracker, db, opts)
	if err != nil || !res.Persisted {
		t.Fatalf("sample history entry = %+v err=%v", res, err)
	}
	pending, ok := tracker.PendingTrafficBatch()
	if !ok {
		t.Fatal("missing tracker pending")
	}
	prevHook := trafficAccountingBeforeCommitHook
	t.Cleanup(func() { trafficAccountingBeforeCommitHook = prevHook })
	trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error {
		if err := tx.Rollback().Error; err != nil {
			return err
		}
		return errors.New("injected rollback after history write before commit")
	}
	if _, err := acc.Settle(tracker, db); !errors.Is(err, ErrTrafficCommitUncertain) {
		trafficAccountingBeforeCommitHook = prevHook
		t.Fatalf("settle with rollback hook err = %v, want ErrTrafficCommitUncertain", err)
	}
	trafficAccountingBeforeCommitHook = prevHook
	// The rollback must undo both history and usage, keep the spool entry and
	// not ACK the tracker pending batch.
	if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
		t.Fatalf("rollback cleared pending: %+v ok=%v", p, ok)
	}
	if count, _, _ := capacityPendingFiles(t, acc.spool.pendingDir); count != 1 {
		t.Fatalf("rollback removed spool entry: count=%d", count)
	}
	usage, err := database.LoadClientUsage(db, []uint{c.Id})
	if err != nil || usage[c.Id].TotalUp != 0 || usage[c.Id].TotalDown != 0 {
		t.Fatalf("rollback left usage: %+v err=%v", usage[c.Id], err)
	}
	var statRows int64
	if err := db.Model(&model.Stats{}).Count(&statRows).Error; err != nil || statRows != 0 {
		t.Fatalf("rollback left stats rows=%d err=%v", statRows, err)
	}
	results, err := acc.Settle(tracker, db)
	if err != nil || len(results) != 1 || !results[0].ACKed || results[0].AlreadyCommitted || !results[0].RemovedEntry {
		t.Fatalf("replay settle = %+v err=%v", results, err)
	}
	if p, ok := tracker.PendingTrafficBatch(); ok || p.ID != 0 {
		t.Fatalf("pending still present after ACK: %+v ok=%v", p, ok)
	}
	if tracker.AckTrafficBatch(pending.ID) {
		t.Fatal("duplicate ACK succeeded after replay")
	}
	usage, _ = database.LoadClientUsage(db, []uint{c.Id})
	if u := usage[c.Id]; u.TotalUp != 100 || u.TotalDown != 200 {
		t.Fatalf("replayed usage = %+v, want 100/200", u)
	}
	if err := db.Model(&model.Stats{}).Count(&statRows).Error; err != nil || statRows != 6 {
		t.Fatalf("replayed history rows=%d err=%v, want 6", statRows, err)
	}
	var histTotal struct{ Traffic int64 }
	if err := db.Raw(`SELECT COALESCE(SUM(traffic),0) AS traffic FROM stats`).Scan(&histTotal).Error; err != nil {
		t.Fatal(err)
	}
	if histTotal.Traffic != 3*(100+200) {
		t.Fatalf("replayed history traffic = %d, want %d", histTotal.Traffic, 3*(100+200))
	}
	t.Logf("PG_HISTORY_SETTLE rollback_then_replay stats_rows=%d history_total=%d usage=100/200 ack_once=true", statRows, histTotal.Traffic)
}
