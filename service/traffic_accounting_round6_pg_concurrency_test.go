package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	pgOverlapAppA        = "cap_settle_a"
	pgOverlapAppB        = "cap_settle_b"
	pgOverlapAppEarlyA   = "cap_settle_early_a"
	pgOverlapAppEarlyB   = "cap_settle_early_b"
	pgOverlapWaitTimeout = 5 * time.Second
)

var errPGRollbackBeforeCommit = errors.New("injected rollback before commit after history write")

func setupPGOnlyAccountingDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	db := setupTrafficAccountingDB(t)
	return db, dsn
}

func openPGNamedHandle(t *testing.T, dsn, appName string) *gorm.DB {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse PG DSN: %v", err)
	}
	q := u.Query()
	q.Set("application_name", appName)
	u.RawQuery = q.Encode()
	db, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open named PG handle %s: %v", appName, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func seedHistoryRow(t *testing.T, db *gorm.DB, bucket int64, tag string, traffic int64) {
	t.Helper()
	if err := db.Exec(`INSERT INTO stats (date_time, resource, tag, direction, traffic) VALUES (?, 'outbound', ?, true, ?)`, bucket, tag, traffic).Error; err != nil {
		t.Fatal(err)
	}
}

func readOutboundTraffic(t *testing.T, db *gorm.DB, bucket int64) (a, b int64) {
	t.Helper()
	a, b, err := readOutboundTrafficErr(db, bucket)
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

func readOutboundTrafficErr(db *gorm.DB, bucket int64) (a, b int64, err error) {
	var rows []struct {
		Tag     string
		Traffic int64
	}
	if err := db.Raw(`SELECT tag, traffic FROM stats WHERE date_time = ? AND resource = 'outbound' AND direction = true ORDER BY tag`, bucket).Scan(&rows).Error; err != nil {
		return 0, 0, err
	}
	for _, row := range rows {
		switch row.Tag {
		case "a":
			a = row.Traffic
		case "b":
			b = row.Traffic
		}
	}
	return a, b, nil
}

func pendingEntryFileCount(dir string) (int, error) {
	items, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, item := range items {
		if strings.HasSuffix(item.Name(), trafficSpoolEntrySuffix) {
			count++
		}
	}
	return count, nil
}

// injectPGTestTraffic creates one routed session on an independent tracker and
// pushes exactly up bytes through it (no socket/network, no goroutine).
func injectPGTestTraffic(t *testing.T, tracker *core.SessionTracker, inbound, outbound string, up int) {
	t.Helper()
	conn := &capacityMemConn{readRemaining: up}
	metadata := adapter.InboundContext{
		Inbound:       inbound,
		RouteOutbound: outbound,
		Source:        M.ParseSocksaddr("10.0.0.1:1234"),
		Destination:   M.ParseSocksaddr("example.com:443"),
	}
	tracked := tracker.RoutedConnection(context.Background(), conn, metadata, nil, nil)
	buf := make([]byte, 1024)
	remaining := up
	for remaining > 0 {
		chunk := buf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Read(chunk)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("inject traffic inbound=%s outbound=%s read: %v", inbound, outbound, err)
		}
		if n <= 0 {
			t.Fatalf("inject traffic inbound=%s outbound=%s returned %d bytes err=%v", inbound, outbound, n, err)
		}
		remaining -= n
	}
	if err := tracked.Close(); err != nil {
		t.Fatalf("inject traffic close: %v", err)
	}
}

type pgSettleOutcome struct {
	results []TrafficAccountingSettlementResult
	err     error
}

type pgSettleOverlapActors struct {
	accA     *TrafficAccounting
	accB     *TrafficAccounting
	trackerA *core.SessionTracker
	trackerB *core.SessionTracker
	batchA   core.TrafficBatch
	batchB   core.TrafficBatch
}

func newPGSettleOverlapActors(t *testing.T, dbA, dbB *gorm.DB) *pgSettleOverlapActors {
	t.Helper()
	accA, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	accB, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	trackerA := core.NewSessionTracker()
	injectPGTestTraffic(t, trackerA, "pg-in-a", "a", 5)
	injectPGTestTraffic(t, trackerA, "pg-in-a", "b", 7)
	trackerB := core.NewSessionTracker()
	injectPGTestTraffic(t, trackerB, "pg-in-b", "b", 20)
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 1 << 40}
	resA, err := accA.Sample(trackerA, dbA, opts)
	if err != nil || !resA.Persisted {
		t.Fatalf("sample A = %+v err=%v", resA, err)
	}
	resB, err := accB.Sample(trackerB, dbB, opts)
	if err != nil || !resB.Persisted {
		t.Fatalf("sample B = %+v err=%v", resB, err)
	}
	batchA, ok := trackerA.PendingTrafficBatch()
	if !ok {
		t.Fatal("missing A pending batch")
	}
	batchB, ok := trackerB.PendingTrafficBatch()
	if !ok {
		t.Fatal("missing B pending batch")
	}
	return &pgSettleOverlapActors{accA: accA, accB: accB, trackerA: trackerA, trackerB: trackerB, batchA: batchA, batchB: batchB}
}

type pgSettleOverlapResult struct {
	waited                bool
	earlyOutcome          *pgSettleOutcome
	earlyDur              time.Duration
	aOutcome              pgSettleOutcome
	bOutcome              pgSettleOutcome
	bStarted              bool
	aTraffic, bTraffic    int64
	afterRollbackA        int64
	afterRollbackB        int64
	afterReplayA          int64
	afterReplayB          int64
	replayOutcome         pgSettleOutcome
	pendingAfterA         bool
	pendingAfterB         bool
	pendingAfterRollback  bool
	pendingAfterReplay    bool
	spoolAfterA           int
	spoolAfterB           int
	spoolAfterRollback    int
	spoolAfterReplay      int
	duplicateAckARejected bool
	duplicateAckBRejected bool
}

func waitPGTargetWaitOrDone(db *gorm.DB, appName string, blockerPID int, aDone <-chan pgSettleOutcome) (waited bool, early *pgSettleOutcome, err error) {
	deadline := time.Now().Add(pgOverlapWaitTimeout)
	for time.Now().Before(deadline) {
		select {
		case out := <-aDone:
			copied := out
			return false, &copied, nil
		default:
		}
		var count int64
		queryErr := db.Raw(`SELECT count(*) FROM pg_stat_activity a
			WHERE a.application_name = ? AND a.wait_event_type = 'Lock'
			  AND ? = ANY(pg_blocking_pids(a.pid))`, appName, blockerPID).Scan(&count).Error
		if queryErr != nil {
			return false, nil, queryErr
		}
		if count > 0 {
			return true, nil, nil
		}
		runtime.Gosched()
	}
	return false, nil, fmt.Errorf("transaction A (%s) did not enter target lock wait on L pid %d within %s", appName, blockerPID, pgOverlapWaitTimeout)
}

func waitPGOutcome(done <-chan pgSettleOutcome, timeout time.Duration, what string) (pgSettleOutcome, error) {
	select {
	case out := <-done:
		return out, nil
	case <-time.After(timeout):
		return pgSettleOutcome{}, fmt.Errorf("%s did not finish within %s", what, timeout)
	}
}

func boolPending(tracker *core.SessionTracker) bool {
	_, ok := tracker.PendingTrafficBatch()
	return ok
}

// runPGSettleOverlap drives production TrafficAccounting.Settle for both
// independent connections. It always releases row lock L and joins A's
// goroutine before returning any error, returning the original operational
// error. earlyErr injects an A failure before history lock wait to exercise the
// early-return cleanup path.
func runPGSettleOverlap(t *testing.T, db, dbA, dbB *gorm.DB, appA, appB string, rollbackA bool, earlyErr error) (res pgSettleOverlapResult, err error) {
	t.Helper()
	actors := newPGSettleOverlapActors(t, dbA, dbB)
	if err := db.Exec("DELETE FROM stats").Error; err != nil {
		return res, err
	}
	if err := db.Exec(`INSERT INTO stats (date_time, resource, tag, direction, traffic) VALUES (0, 'outbound', 'a', true, 100)`).Error; err != nil {
		return res, err
	}
	prevBeforeCommit := trafficAccountingBeforeCommitHook
	prevAfterApply := trafficAccountingAfterApplyHook
	defer func() {
		trafficAccountingBeforeCommitHook = prevBeforeCommit
		trafficAccountingAfterApplyHook = prevAfterApply
	}()
	trafficAccountingBeforeCommitHook = nil
	trafficAccountingAfterApplyHook = nil
	if earlyErr != nil {
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return earlyErr }
	}

	txL := db.Begin()
	if txL.Error != nil {
		return res, txL.Error
	}
	lActive := true
	defer func() {
		if lActive {
			_ = txL.Rollback().Error
		}
	}()
	var blockerPID int
	if err := txL.Raw(`SELECT pg_backend_pid()`).Scan(&blockerPID).Error; err != nil {
		return res, err
	}
	var lockedID uint64
	if err := txL.Raw(`SELECT id FROM stats WHERE date_time = 0 AND resource = 'outbound' AND tag = 'a' AND direction = true FOR UPDATE`).Scan(&lockedID).Error; err != nil {
		return res, err
	}
	if lockedID == 0 {
		return res, errors.New("failed to lock existing row a")
	}

	aDone := make(chan pgSettleOutcome, 1)
	start := time.Now()
	go func() {
		results, settleErr := actors.accA.Settle(actors.trackerA, dbA)
		aDone <- pgSettleOutcome{results: results, err: settleErr}
	}()

	waited, early, waitErr := waitPGTargetWaitOrDone(db, appA, blockerPID, aDone)
	res.waited = waited
	if waitErr != nil {
		_ = txL.Rollback().Error
		lActive = false
		out, collectErr := waitPGOutcome(aDone, pgOverlapWaitTimeout, "transaction A after wait error")
		if collectErr != nil {
			return res, fmt.Errorf("%w; cleanup A failed: %v", waitErr, collectErr)
		}
		res.aOutcome = out
		res.pendingAfterA = boolPending(actors.trackerA)
		return res, waitErr
	}
	if early != nil {
		res.earlyOutcome = early
		res.earlyDur = time.Since(start)
		_ = txL.Rollback().Error
		lActive = false
		res.aOutcome = *early
		res.pendingAfterA = boolPending(actors.trackerA)
		res.spoolAfterA, err = pendingEntryFileCount(actors.accA.spool.pendingDir)
		if err != nil {
			return res, err
		}
		res.aTraffic, res.bTraffic, err = readOutboundTrafficErr(db, 0)
		if err != nil {
			return res, err
		}
		if early.err != nil {
			return res, early.err
		}
		return res, errors.New("transaction A finished before entering target lock wait")
	}

	// B uses production Settle on its own independent connection while A is
	// blocked on row a in L.
	res.bStarted = true
	bResults, bErr := actors.accB.Settle(actors.trackerB, dbB)
	res.bOutcome = pgSettleOutcome{results: bResults, err: bErr}
	res.pendingAfterB = boolPending(actors.trackerB)
	if spoolErr := func() error {
		var e error
		res.spoolAfterB, e = pendingEntryFileCount(actors.accB.spool.pendingDir)
		return e
	}(); spoolErr != nil {
		_ = txL.Rollback().Error
		lActive = false
		out, collectErr := waitPGOutcome(aDone, pgOverlapWaitTimeout, "transaction A after spool error")
		if collectErr == nil {
			res.aOutcome = out
		}
		return res, spoolErr
	}
	if bErr == nil && len(bResults) == 1 && bResults[0].ACKed {
		res.duplicateAckBRejected = !actors.trackerB.AckTrafficBatch(actors.batchB.ID)
	}
	if bErr != nil {
		_ = txL.Rollback().Error
		lActive = false
		out, collectErr := waitPGOutcome(aDone, pgOverlapWaitTimeout, "transaction A after B error")
		if collectErr != nil {
			return res, fmt.Errorf("%w; cleanup A failed: %v", bErr, collectErr)
		}
		res.aOutcome = out
		res.pendingAfterA = boolPending(actors.trackerA)
		return res, bErr
	}

	if rollbackA {
		trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error {
			_ = tx.Rollback().Error
			return errPGRollbackBeforeCommit
		}
	}
	if rbErr := txL.Rollback().Error; rbErr != nil {
		lActive = false
		if out, collectErr := waitPGOutcome(aDone, pgOverlapWaitTimeout, "transaction A after L rollback error"); collectErr == nil {
			res.aOutcome = out
		}
		return res, rbErr
	}
	lActive = false
	aOut, aWaitErr := waitPGOutcome(aDone, pgOverlapWaitTimeout, "transaction A")
	if aWaitErr != nil {
		trafficAccountingBeforeCommitHook = prevBeforeCommit
		return res, aWaitErr
	}
	res.aOutcome = aOut
	res.pendingAfterA = boolPending(actors.trackerA)
	if res.spoolAfterA, err = pendingEntryFileCount(actors.accA.spool.pendingDir); err != nil {
		return res, err
	}
	if res.aTraffic, res.bTraffic, err = readOutboundTrafficErr(db, 0); err != nil {
		return res, err
	}
	if !rollbackA && aOut.err == nil && len(aOut.results) == 1 && aOut.results[0].ACKed {
		res.duplicateAckARejected = !actors.trackerA.AckTrafficBatch(actors.batchA.ID)
	}
	if rollbackA {
		trafficAccountingBeforeCommitHook = prevBeforeCommit
		res.pendingAfterRollback = boolPending(actors.trackerA)
		if res.spoolAfterRollback, err = pendingEntryFileCount(actors.accA.spool.pendingDir); err != nil {
			return res, err
		}
		if res.afterRollbackA, res.afterRollbackB, err = readOutboundTrafficErr(db, 0); err != nil {
			return res, err
		}
		// Only replay when A failed as expected at the commit boundary.
		if aOut.err != nil && errors.Is(aOut.err, ErrTrafficCommitUncertain) {
			replayResults, replayErr := actors.accA.Settle(actors.trackerA, dbA)
			res.replayOutcome = pgSettleOutcome{results: replayResults, err: replayErr}
			res.pendingAfterReplay = boolPending(actors.trackerA)
			if res.spoolAfterReplay, err = pendingEntryFileCount(actors.accA.spool.pendingDir); err != nil {
				return res, err
			}
			if res.afterReplayA, res.afterReplayB, err = readOutboundTrafficErr(db, 0); err != nil {
				return res, err
			}
			if replayErr == nil && len(replayResults) == 1 && replayResults[0].ACKed {
				res.duplicateAckARejected = !actors.trackerA.AckTrafficBatch(actors.batchA.ID)
			}
		}
	}
	return res, nil
}

func TestTrafficAccountingPGHistoryConcurrentInsertAtomicBothDirections(t *testing.T) {
	db, dsn := setupPGOnlyAccountingDB(t)
	dbA := openPGNamedHandle(t, dsn, pgOverlapAppA)
	dbB := openPGNamedHandle(t, dsn, pgOverlapAppB)

	commitRes, err := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppA, pgOverlapAppB, false, nil)
	if err != nil {
		t.Fatalf("commit overlap returned error: %v", err)
	}
	t.Logf("PG_SETTLE_OVERLAP mode=commit traffic_a=%d traffic_b=%d lock_wait_observed=%v a_ack=%v b_ack=%v pending_a=%v pending_b=%v spool_a=%d spool_b=%d duplicate_ack_rejected_a=%v duplicate_ack_rejected_b=%v",
		commitRes.aTraffic, commitRes.bTraffic, commitRes.waited, commitRes.aOutcome.err == nil && len(commitRes.aOutcome.results) == 1 && commitRes.aOutcome.results[0].ACKed,
		commitRes.bOutcome.err == nil && len(commitRes.bOutcome.results) == 1 && commitRes.bOutcome.results[0].ACKed,
		commitRes.pendingAfterA, commitRes.pendingAfterB, commitRes.spoolAfterA, commitRes.spoolAfterB,
		commitRes.duplicateAckARejected, commitRes.duplicateAckBRejected)
	if !commitRes.waited {
		t.Fatal("commit overlap did not enter target lock wait")
	}
	if commitRes.aOutcome.err != nil || len(commitRes.aOutcome.results) != 1 || !commitRes.aOutcome.results[0].ACKed || !commitRes.aOutcome.results[0].RemovedEntry {
		t.Fatalf("commit overlap A outcome = %+v", commitRes.aOutcome)
	}
	if commitRes.bOutcome.err != nil || len(commitRes.bOutcome.results) != 1 || !commitRes.bOutcome.results[0].ACKed || !commitRes.bOutcome.results[0].RemovedEntry {
		t.Fatalf("commit overlap B outcome = %+v", commitRes.bOutcome)
	}
	if commitRes.aTraffic != 105 || commitRes.bTraffic != 27 {
		t.Fatalf("concurrent additive traffic = a:%d b:%d, want a:105 b:27 (silent loss of new-key increment)", commitRes.aTraffic, commitRes.bTraffic)
	}
	if commitRes.pendingAfterA || commitRes.pendingAfterB || commitRes.spoolAfterA != 0 || commitRes.spoolAfterB != 0 {
		t.Fatalf("commit overlap pending/spool not cleared: %+v", commitRes)
	}
	if !commitRes.duplicateAckARejected || !commitRes.duplicateAckBRejected {
		t.Fatalf("commit overlap duplicate ACK was not rejected: %+v", commitRes)
	}

	rollbackRes, err := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppA, pgOverlapAppB, true, nil)
	if err != nil {
		t.Fatalf("rollback overlap returned error: %v", err)
	}
	t.Logf("PG_SETTLE_OVERLAP mode=rollback traffic_a=%d traffic_b=%d lock_wait_observed=%v a_err=%v pending_after_rollback=%v spool_after_rollback=%d after_rollback=%d/%d replay_err=%v after_replay=%d/%d pending_after_replay=%v spool_after_replay=%d duplicate_ack_rejected_a=%v duplicate_ack_rejected_b=%v",
		rollbackRes.aTraffic, rollbackRes.bTraffic, rollbackRes.waited, rollbackRes.aOutcome.err,
		rollbackRes.pendingAfterRollback, rollbackRes.spoolAfterRollback, rollbackRes.afterRollbackA, rollbackRes.afterRollbackB,
		rollbackRes.replayOutcome.err, rollbackRes.afterReplayA, rollbackRes.afterReplayB, rollbackRes.pendingAfterReplay, rollbackRes.spoolAfterReplay,
		rollbackRes.duplicateAckARejected, rollbackRes.duplicateAckBRejected)
	if !rollbackRes.waited {
		t.Fatal("rollback overlap did not enter target lock wait")
	}
	if rollbackRes.aOutcome.err == nil || !errors.Is(rollbackRes.aOutcome.err, ErrTrafficCommitUncertain) || !strings.Contains(rollbackRes.aOutcome.err.Error(), errPGRollbackBeforeCommit.Error()) {
		t.Fatalf("rollback overlap A expected commit-uncertain rollback error, got %v", rollbackRes.aOutcome.err)
	}
	if rollbackRes.bOutcome.err != nil || len(rollbackRes.bOutcome.results) != 1 || !rollbackRes.bOutcome.results[0].ACKed {
		t.Fatalf("rollback overlap B outcome = %+v", rollbackRes.bOutcome)
	}
	if !rollbackRes.pendingAfterRollback || rollbackRes.spoolAfterRollback != 1 {
		t.Fatalf("rollback overlap A pending/spool not retained: pending=%v spool=%d", rollbackRes.pendingAfterRollback, rollbackRes.spoolAfterRollback)
	}
	if rollbackRes.afterRollbackA != 100 || rollbackRes.afterRollbackB != 20 {
		t.Fatalf("after A rollback traffic = a:%d b:%d, want a:100 b:20", rollbackRes.afterRollbackA, rollbackRes.afterRollbackB)
	}
	if rollbackRes.replayOutcome.err != nil || len(rollbackRes.replayOutcome.results) != 1 || !rollbackRes.replayOutcome.results[0].ACKed || rollbackRes.pendingAfterReplay || rollbackRes.spoolAfterReplay != 0 {
		t.Fatalf("rollback overlap replay outcome = %+v pending=%v spool=%d", rollbackRes.replayOutcome, rollbackRes.pendingAfterReplay, rollbackRes.spoolAfterReplay)
	}
	if rollbackRes.afterReplayA != 105 || rollbackRes.afterReplayB != 27 {
		t.Fatalf("after replay traffic = a:%d b:%d, want a:105 b:27", rollbackRes.afterReplayA, rollbackRes.afterReplayB)
	}
	if !rollbackRes.duplicateAckARejected || !rollbackRes.duplicateAckBRejected {
		t.Fatalf("rollback overlap duplicate ACK was not rejected: %+v", rollbackRes)
	}
	t.Logf("PG_HISTORY_REPLAY after_rollback=%d/%d after_replay=%d/%d", rollbackRes.afterRollbackA, rollbackRes.afterRollbackB, rollbackRes.afterReplayA, rollbackRes.afterReplayB)
}

func TestTrafficAccountingPGHistoryOverlapEarlyErrorCleanup(t *testing.T) {
	db, dsn := setupPGOnlyAccountingDB(t)
	dbA := openPGNamedHandle(t, dsn, pgOverlapAppEarlyA)
	dbB := openPGNamedHandle(t, dsn, pgOverlapAppEarlyB)
	sentinel := errors.New("injected A error before history lock wait")
	start := time.Now()
	res, err := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppEarlyA, pgOverlapAppEarlyB, false, sentinel)
	elapsed := time.Since(start)
	if !errors.Is(err, sentinel) {
		t.Fatalf("early A error = %v, want original injected sentinel", err)
	}
	if res.waited || res.bStarted {
		t.Fatalf("early error unexpectedly entered wait/B: waited=%v bStarted=%v", res.waited, res.bStarted)
	}
	if res.earlyDur > 3*time.Second {
		t.Fatalf("early error cleanup took %s, want fast cleanup", res.earlyDur)
	}
	if !res.pendingAfterA || res.spoolAfterA != 1 {
		t.Fatalf("early error should retain A pending/spool: pending=%v spool=%d", res.pendingAfterA, res.spoolAfterA)
	}
	if res.aTraffic != 100 || res.bTraffic != 0 {
		t.Fatalf("early error changed history: a=%d b=%d want a=100 b=0", res.aTraffic, res.bTraffic)
	}
	// L's row lock must have been released by cleanup.
	verifyTx := db.Begin()
	if verifyTx.Error != nil {
		t.Fatal(verifyTx.Error)
	}
	var id uint64
	if err := verifyTx.Raw(`SELECT id FROM stats WHERE date_time = 0 AND resource = 'outbound' AND tag = 'a' AND direction = true FOR UPDATE NOWAIT`).Scan(&id).Error; err != nil {
		_ = verifyTx.Rollback().Error
		t.Fatalf("row lock L was not released after early A error: %v", err)
	}
	if err := verifyTx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("PG_OVERLAP_EARLY_ERROR original_error_preserved=true elapsed_ms=%.2f early_cleanup_ms=%.2f lock_released=true pending_retained=true b_started=false",
		float64(elapsed)/float64(time.Millisecond), float64(res.earlyDur)/float64(time.Millisecond))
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
		return errPGRollbackBeforeCommit
	}
	if _, err := acc.Settle(tracker, db); !errors.Is(err, ErrTrafficCommitUncertain) {
		trafficAccountingBeforeCommitHook = prevHook
		t.Fatalf("settle with rollback hook err = %v, want ErrTrafficCommitUncertain", err)
	}
	trafficAccountingBeforeCommitHook = prevHook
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
