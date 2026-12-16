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
	"sync/atomic"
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
	pgOverlapAppA           = "cap_settle_a"
	pgOverlapAppB           = "cap_settle_b"
	pgOverlapAppEarlyA      = "cap_settle_early_a"
	pgOverlapAppEarlyB      = "cap_settle_early_b"
	pgOverlapWaitTimeout    = 5 * time.Second
	pgOverlapSQLTimeout     = 8 * time.Second
	pgOverlapCleanupTimeout = 5 * time.Second
	pgOverlapBTimeoutSample = 600 * time.Millisecond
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

func readOutboundTrafficErr(db *gorm.DB, bucket int64) (a, b int64, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), pgOverlapSQLTimeout)
	defer cancel()
	var rows []struct {
		Tag     string
		Traffic int64
	}
	if err := db.WithContext(ctx).Raw(`SELECT tag, traffic FROM stats WHERE date_time = ? AND resource = 'outbound' AND direction = true ORDER BY tag`, bucket).Scan(&rows).Error; err != nil {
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
	bWaited               bool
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
	hooksRestored         bool
}

type pgOverlapOptions struct {
	rollbackA bool
	earlyErr  error
	lockB     bool
	bTimeout  time.Duration
}

type pgOverlapHookContextKey struct{}

type pgOverlapHookMarker struct {
	fired atomic.Bool
}

func (m *pgOverlapHookMarker) match(tx *gorm.DB) bool {
	if m == nil || tx == nil || tx.Statement == nil || tx.Statement.Context == nil {
		return false
	}
	marker, _ := tx.Statement.Context.Value(pgOverlapHookContextKey{}).(*pgOverlapHookMarker)
	if marker != m {
		return false
	}
	return m.fired.CompareAndSwap(false, true)
}

func waitPGBlockedOrDone(db *gorm.DB, appName string, blockerPID int, timeout time.Duration, done <-chan pgSettleOutcome) (waited bool, early *pgSettleOutcome, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		select {
		case out := <-done:
			copied := out
			return false, &copied, nil
		default:
		}
		if ctx.Err() != nil {
			select {
			case out := <-done:
				copied := out
				return false, &copied, nil
			default:
			}
			return false, nil, fmt.Errorf("transaction %s did not enter target lock wait on L pid %d within %s: %w", appName, blockerPID, timeout, ctx.Err())
		}
		var count int64
		if queryErr := db.WithContext(ctx).Raw(`SELECT count(*) FROM pg_stat_activity a
			WHERE a.application_name = ? AND a.wait_event_type = 'Lock'
			  AND ? = ANY(pg_blocking_pids(a.pid))`, appName, blockerPID).Scan(&count).Error; queryErr != nil {
			select {
			case out := <-done:
				copied := out
				return false, &copied, nil
			default:
			}
			if ctx.Err() != nil {
				return false, nil, fmt.Errorf("transaction %s did not enter target lock wait on L pid %d within %s: %w", appName, blockerPID, timeout, ctx.Err())
			}
			return false, nil, queryErr
		}
		if count > 0 {
			return true, nil, nil
		}
		runtime.Gosched()
	}
}

func waitPGOutcome(done <-chan pgSettleOutcome, timeout time.Duration, what string) (pgSettleOutcome, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case out := <-done:
		return out, nil
	case <-timer.C:
		return pgSettleOutcome{}, fmt.Errorf("%s did not finish within %s", what, timeout)
	}
}

func boolPending(tracker *core.SessionTracker) bool {
	_, ok := tracker.PendingTrafficBatch()
	return ok
}

// runPGSettleOverlap drives production TrafficAccounting.Settle for both
// independent connections under bounded SQL contexts. L is always released and
// A/B goroutines are joined before hooks are restored; cleanup failures are
// returned together with the original error via errors.Join.
func runPGSettleOverlap(t *testing.T, db, dbA, dbB *gorm.DB, appA, appB string, opts pgOverlapOptions) (res pgSettleOverlapResult, retErr error) {
	t.Helper()
	actors := newPGSettleOverlapActors(t, dbA, dbB)

	seedCtx, cancelSeed := context.WithTimeout(context.Background(), pgOverlapSQLTimeout)
	seedErr := func() error {
		defer cancelSeed()
		seedDB := db.WithContext(seedCtx)
		if err := seedDB.Exec("DELETE FROM stats").Error; err != nil {
			return err
		}
		if err := seedDB.Exec(`INSERT INTO stats (date_time, resource, tag, direction, traffic) VALUES (0, 'outbound', 'a', true, 100)`).Error; err != nil {
			return err
		}
		if opts.lockB {
			if err := seedDB.Exec(`INSERT INTO stats (date_time, resource, tag, direction, traffic) VALUES (0, 'outbound', 'b', true, 0)`).Error; err != nil {
				return err
			}
		}
		return nil
	}()
	if seedErr != nil {
		return res, seedErr
	}

	prevBeforeCommit := trafficAccountingBeforeCommitHook
	prevAfterApply := trafficAccountingAfterApplyHook

	var (
		txL                 *gorm.DB
		lActive             bool
		aStarted, aFinished bool
		bStarted, bFinished bool
		aDone, bDone        chan pgSettleOutcome
		hooksRestored       bool
	)
	restoreHooks := func() {
		if hooksRestored || (aStarted && !aFinished) || (bStarted && !bFinished) {
			return
		}
		trafficAccountingBeforeCommitHook = prevBeforeCommit
		trafficAccountingAfterApplyHook = prevAfterApply
		hooksRestored = true
		res.hooksRestored = true
	}
	releaseL := func() error {
		if !lActive {
			return nil
		}
		rbErr := txL.Rollback().Error
		lActive = false
		if rbErr != nil {
			return fmt.Errorf("rollback lock transaction L: %w", rbErr)
		}
		return nil
	}
	cleanup := func() error {
		var errs []error
		if err := releaseL(); err != nil {
			errs = append(errs, err)
		}
		if aStarted && !aFinished {
			out, waitErr := waitPGOutcome(aDone, pgOverlapCleanupTimeout, "transaction A cleanup")
			if waitErr != nil {
				errs = append(errs, waitErr)
			} else {
				res.aOutcome = out
				aFinished = true
				res.pendingAfterA = boolPending(actors.trackerA)
			}
		}
		if bStarted && !bFinished {
			out, waitErr := waitPGOutcome(bDone, pgOverlapCleanupTimeout, "transaction B cleanup")
			if waitErr != nil {
				errs = append(errs, waitErr)
			} else {
				res.bOutcome = out
				bFinished = true
				res.pendingAfterB = boolPending(actors.trackerB)
			}
		}
		restoreHooks()
		if !hooksRestored {
			errs = append(errs, errors.New("active Settle goroutine was not joined; global hooks left untouched"))
		}
		return errors.Join(errs...)
	}
	defer func() {
		if cleanupErr := cleanup(); cleanupErr != nil {
			if retErr == nil {
				retErr = cleanupErr
			} else {
				retErr = errors.Join(retErr, cleanupErr)
			}
		}
	}()

	// Install scenario hooks before A starts. No global hook is rewritten while
	// A or B is active; restoreHooks runs only after both are confirmed done.
	var rollbackMarker *pgOverlapHookMarker
	ctxA, cancelA := context.WithTimeout(context.Background(), pgOverlapSQLTimeout)
	defer cancelA()
	if opts.rollbackA {
		rollbackMarker = &pgOverlapHookMarker{}
		ctxA = context.WithValue(ctxA, pgOverlapHookContextKey{}, rollbackMarker)
	}
	switch {
	case opts.earlyErr != nil:
		trafficAccountingBeforeCommitHook = nil
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return opts.earlyErr }
	case opts.rollbackA:
		trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error {
			if !rollbackMarker.match(tx) {
				return nil
			}
			if err := tx.Rollback().Error; err != nil {
				return err
			}
			return errPGRollbackBeforeCommit
		}
		trafficAccountingAfterApplyHook = nil
	default:
		trafficAccountingBeforeCommitHook = nil
		trafficAccountingAfterApplyHook = nil
	}

	txL = db.Begin()
	if txL.Error != nil {
		return res, txL.Error
	}
	lActive = true
	lockCtx, cancelLock := context.WithTimeout(context.Background(), pgOverlapSQLTimeout)
	defer cancelLock()
	txLq := txL.WithContext(lockCtx)
	if err := txLq.Exec(`SET LOCAL lock_timeout = '2s'`).Error; err != nil {
		return res, err
	}
	var blockerPID int
	if err := txLq.Raw(`SELECT pg_backend_pid()`).Scan(&blockerPID).Error; err != nil {
		return res, err
	}
	var lockedID uint64
	if err := txLq.Raw(`SELECT id FROM stats WHERE date_time = 0 AND resource = 'outbound' AND tag = 'a' AND direction = true FOR UPDATE`).Scan(&lockedID).Error; err != nil {
		return res, err
	}
	if lockedID == 0 {
		return res, errors.New("failed to lock existing row a")
	}
	if opts.lockB {
		var lockedBID uint64
		if err := txLq.Raw(`SELECT id FROM stats WHERE date_time = 0 AND resource = 'outbound' AND tag = 'b' AND direction = true FOR UPDATE`).Scan(&lockedBID).Error; err != nil {
			return res, err
		}
		if lockedBID == 0 {
			return res, errors.New("failed to lock existing row b")
		}
	}

	aDone = make(chan pgSettleOutcome, 1)
	aStarted = true
	start := time.Now()
	go func() {
		results, settleErr := actors.accA.Settle(actors.trackerA, dbA.WithContext(ctxA))
		aDone <- pgSettleOutcome{results: results, err: settleErr}
	}()

	waited, early, waitErr := waitPGBlockedOrDone(db, appA, blockerPID, pgOverlapWaitTimeout, aDone)
	res.waited = waited
	if waitErr != nil {
		return res, waitErr
	}
	if early != nil {
		res.earlyDur = time.Since(start)
		res.aOutcome = *early
		aFinished = true
		res.pendingAfterA = boolPending(actors.trackerA)
		if res.spoolAfterA, retErr = pendingEntryFileCount(actors.accA.spool.pendingDir); retErr != nil {
			return res, retErr
		}
		if res.aTraffic, res.bTraffic, retErr = readOutboundTrafficErr(db, 0); retErr != nil {
			return res, retErr
		}
		restoreHooks()
		if early.err != nil {
			return res, early.err
		}
		return res, errors.New("transaction A finished before entering target lock wait")
	}

	bTimeout := opts.bTimeout
	if bTimeout <= 0 {
		bTimeout = pgOverlapSQLTimeout
	}
	ctxB, cancelB := context.WithTimeout(context.Background(), bTimeout)
	defer cancelB()
	bDone = make(chan pgSettleOutcome, 1)
	bStarted = true
	res.bStarted = true
	go func() {
		results, settleErr := actors.accB.Settle(actors.trackerB, dbB.WithContext(ctxB))
		bDone <- pgSettleOutcome{results: results, err: settleErr}
	}()
	if opts.lockB {
		bWaited, bEarly, bWaitErr := waitPGBlockedOrDone(db, appB, blockerPID, pgOverlapWaitTimeout, bDone)
		res.bWaited = bWaited
		if bWaitErr != nil {
			return res, bWaitErr
		}
		if bEarly != nil {
			res.bOutcome = *bEarly
			bFinished = true
			if bEarly.err != nil {
				return res, bEarly.err
			}
			return res, errors.New("transaction B finished before entering target lock wait")
		}
	}
	bOut, bWaitErr := waitPGOutcome(bDone, pgOverlapWaitTimeout, "transaction B")
	if bWaitErr != nil {
		return res, bWaitErr
	}
	res.bOutcome = bOut
	bFinished = true
	res.pendingAfterB = boolPending(actors.trackerB)
	if res.spoolAfterB, retErr = pendingEntryFileCount(actors.accB.spool.pendingDir); retErr != nil {
		return res, retErr
	}
	if bOut.err == nil && len(bOut.results) == 1 && bOut.results[0].ACKed {
		res.duplicateAckBRejected = !actors.trackerB.AckTrafficBatch(actors.batchB.ID)
	}

	if rbErr := releaseL(); rbErr != nil {
		if bOut.err != nil {
			return res, errors.Join(bOut.err, rbErr)
		}
		return res, rbErr
	}
	aOut, aWaitErr := waitPGOutcome(aDone, pgOverlapWaitTimeout, "transaction A")
	if aWaitErr != nil {
		if bOut.err != nil {
			return res, errors.Join(bOut.err, aWaitErr)
		}
		return res, aWaitErr
	}
	res.aOutcome = aOut
	aFinished = true
	res.pendingAfterA = boolPending(actors.trackerA)
	if res.spoolAfterA, retErr = pendingEntryFileCount(actors.accA.spool.pendingDir); retErr != nil {
		if bOut.err != nil {
			return res, errors.Join(bOut.err, retErr)
		}
		return res, retErr
	}
	if res.aTraffic, res.bTraffic, retErr = readOutboundTrafficErr(db, 0); retErr != nil {
		if bOut.err != nil {
			return res, errors.Join(bOut.err, retErr)
		}
		return res, retErr
	}
	restoreHooks()
	if bOut.err != nil && aOut.err != nil {
		return res, errors.Join(bOut.err, aOut.err)
	}
	if bOut.err != nil {
		return res, bOut.err
	}
	if !opts.rollbackA && aOut.err != nil {
		return res, aOut.err
	}
	if !opts.rollbackA && len(aOut.results) == 1 && aOut.results[0].ACKed {
		res.duplicateAckARejected = !actors.trackerA.AckTrafficBatch(actors.batchA.ID)
	}
	if opts.rollbackA {
		res.pendingAfterRollback = boolPending(actors.trackerA)
		if res.spoolAfterRollback, retErr = pendingEntryFileCount(actors.accA.spool.pendingDir); retErr != nil {
			return res, retErr
		}
		if res.afterRollbackA, res.afterRollbackB, retErr = readOutboundTrafficErr(db, 0); retErr != nil {
			return res, retErr
		}
		if aOut.err != nil && errors.Is(aOut.err, ErrTrafficCommitUncertain) {
			replayCtx, cancelReplay := context.WithTimeout(context.Background(), pgOverlapSQLTimeout)
			defer cancelReplay()
			replayResults, replayErr := actors.accA.Settle(actors.trackerA, dbA.WithContext(replayCtx))
			res.replayOutcome = pgSettleOutcome{results: replayResults, err: replayErr}
			res.pendingAfterReplay = boolPending(actors.trackerA)
			if res.spoolAfterReplay, retErr = pendingEntryFileCount(actors.accA.spool.pendingDir); retErr != nil {
				return res, retErr
			}
			if res.afterReplayA, res.afterReplayB, retErr = readOutboundTrafficErr(db, 0); retErr != nil {
				return res, retErr
			}
			if replayErr == nil && len(replayResults) == 1 && replayResults[0].ACKed {
				res.duplicateAckARejected = !actors.trackerA.AckTrafficBatch(actors.batchA.ID)
			}
		}
	}
	return res, nil
}

func assertPGRowUnlocked(t *testing.T, db *gorm.DB, tag string) {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	closed := false
	defer func() {
		if !closed {
			_ = tx.Rollback().Error
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), pgOverlapSQLTimeout)
	defer cancel()
	var id uint64
	if err := tx.WithContext(ctx).Raw(`SELECT id FROM stats WHERE date_time = 0 AND resource = 'outbound' AND tag = ? AND direction = true FOR UPDATE NOWAIT`, tag).Scan(&id).Error; err != nil {
		t.Fatalf("row %s lock was not released: %v", tag, err)
	}
	if id == 0 {
		t.Fatalf("row %s missing", tag)
	}
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	closed = true
}

func TestTrafficAccountingPGHistoryConcurrentInsertAtomicBothDirections(t *testing.T) {
	db, dsn := setupPGOnlyAccountingDB(t)
	dbA := openPGNamedHandle(t, dsn, pgOverlapAppA)
	dbB := openPGNamedHandle(t, dsn, pgOverlapAppB)

	commitRes, err := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppA, pgOverlapAppB, pgOverlapOptions{})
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

	rollbackRes, err := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppA, pgOverlapAppB, pgOverlapOptions{rollbackA: true})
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
	res, err := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppEarlyA, pgOverlapAppEarlyB, pgOverlapOptions{earlyErr: sentinel})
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
	if !res.hooksRestored || trafficAccountingBeforeCommitHook != nil || trafficAccountingAfterApplyHook != nil {
		t.Fatalf("global hooks not restored after early A error: restored=%v before=%v after=%v", res.hooksRestored, trafficAccountingBeforeCommitHook != nil, trafficAccountingAfterApplyHook != nil)
	}
	// L's row lock must have been released by cleanup.
	assertPGRowUnlocked(t, db, "a")
	t.Logf("PG_OVERLAP_EARLY_ERROR original_error_preserved=true elapsed_ms=%.2f early_cleanup_ms=%.2f lock_released=true hooks_restored=true pending_retained=true b_started=false",
		float64(elapsed)/float64(time.Millisecond), float64(res.earlyDur)/float64(time.Millisecond))
}

func TestTrafficAccountingPGHistoryBTimeoutCleanupThenNormal(t *testing.T) {
	db, dsn := setupPGOnlyAccountingDB(t)
	dbA := openPGNamedHandle(t, dsn, pgOverlapAppA)
	dbB := openPGNamedHandle(t, dsn, pgOverlapAppB)

	timeoutRes, timeoutErr := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppA, pgOverlapAppB, pgOverlapOptions{
		lockB:    true,
		bTimeout: pgOverlapBTimeoutSample,
	})
	t.Logf("PG_OVERLAP_B_TIMEOUT err=%q waited_a=%v waited_b=%v a_err=%v b_err=%v hooks_restored=%v pending_a=%v pending_b=%v spool_a=%d spool_b=%d traffic=%d/%d",
		timeoutErr, timeoutRes.waited, timeoutRes.bWaited, timeoutRes.aOutcome.err, timeoutRes.bOutcome.err, timeoutRes.hooksRestored,
		timeoutRes.pendingAfterA, timeoutRes.pendingAfterB, timeoutRes.spoolAfterA, timeoutRes.spoolAfterB, timeoutRes.aTraffic, timeoutRes.bTraffic)
	if timeoutErr == nil {
		t.Fatal("B local timeout was not returned")
	}
	if !errors.Is(timeoutErr, ErrTrafficDatabaseUnavailable) {
		t.Fatalf("B timeout error not identifiable as traffic DB error: %v", timeoutErr)
	}
	if !errors.Is(timeoutErr, context.DeadlineExceeded) && !strings.Contains(timeoutErr.Error(), context.DeadlineExceeded.Error()) &&
		!strings.Contains(timeoutErr.Error(), "context canceled") {
		t.Fatalf("B timeout error lost its context timeout cause: %v", timeoutErr)
	}
	if !timeoutRes.waited || !timeoutRes.bWaited {
		t.Fatalf("expected both A and B to wait on L: a_waited=%v b_waited=%v", timeoutRes.waited, timeoutRes.bWaited)
	}
	if timeoutRes.bOutcome.err == nil || !errors.Is(timeoutRes.bOutcome.err, ErrTrafficDatabaseUnavailable) {
		t.Fatalf("B outcome err = %v, want original timeout error", timeoutRes.bOutcome.err)
	}
	if timeoutRes.aOutcome.err != nil || len(timeoutRes.aOutcome.results) != 1 || !timeoutRes.aOutcome.results[0].ACKed || !timeoutRes.aOutcome.results[0].RemovedEntry {
		t.Fatalf("A was not collected cleanly after B timeout: %+v", timeoutRes.aOutcome)
	}
	if timeoutRes.pendingAfterA || timeoutRes.spoolAfterA != 0 {
		t.Fatalf("A pending/spool not cleared after L release: pending=%v spool=%d", timeoutRes.pendingAfterA, timeoutRes.spoolAfterA)
	}
	if !timeoutRes.pendingAfterB || timeoutRes.spoolAfterB != 1 {
		t.Fatalf("B timeout should retain pending/spool: pending=%v spool=%d", timeoutRes.pendingAfterB, timeoutRes.spoolAfterB)
	}
	if timeoutRes.aTraffic != 105 || timeoutRes.bTraffic != 7 {
		t.Fatalf("traffic after B timeout rollback = a:%d b:%d, want a:105 b:7", timeoutRes.aTraffic, timeoutRes.bTraffic)
	}
	if !timeoutRes.hooksRestored || trafficAccountingBeforeCommitHook != nil || trafficAccountingAfterApplyHook != nil {
		t.Fatalf("global hooks not restored after B timeout cleanup: restored=%v before=%v after=%v", timeoutRes.hooksRestored, trafficAccountingBeforeCommitHook != nil, trafficAccountingAfterApplyHook != nil)
	}
	assertPGRowUnlocked(t, db, "a")
	assertPGRowUnlocked(t, db, "b")

	normalRes, normalErr := runPGSettleOverlap(t, db, dbA, dbB, pgOverlapAppA, pgOverlapAppB, pgOverlapOptions{})
	if normalErr != nil {
		t.Fatalf("normal overlap after B timeout returned error: %v", normalErr)
	}
	if !normalRes.waited || normalRes.aOutcome.err != nil || normalRes.bOutcome.err != nil || len(normalRes.aOutcome.results) != 1 || len(normalRes.bOutcome.results) != 1 ||
		!normalRes.aOutcome.results[0].ACKed || !normalRes.bOutcome.results[0].ACKed {
		t.Fatalf("normal overlap after B timeout failed: %+v", normalRes)
	}
	if normalRes.aTraffic != 105 || normalRes.bTraffic != 27 || normalRes.pendingAfterA || normalRes.pendingAfterB ||
		normalRes.spoolAfterA != 0 || normalRes.spoolAfterB != 0 || !normalRes.hooksRestored ||
		!normalRes.duplicateAckARejected || !normalRes.duplicateAckBRejected {
		t.Fatalf("normal overlap after B timeout business assertions failed: %+v", normalRes)
	}
	t.Logf("PG_OVERLAP_B_TIMEOUT_THEN_NORMAL original_error_preserved=true a_collected=true lock_released=true hooks_restored=true normal_traffic=%d/%d normal_ack=true",
		normalRes.aTraffic, normalRes.bTraffic)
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
