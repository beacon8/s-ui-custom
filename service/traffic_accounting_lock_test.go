package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

const (
	trafficLockFinalChildEnv = "SUI_TRAFFIC_LOCK_FINAL_CHILD"
	trafficLockOpsChildEnv   = "SUI_TRAFFIC_LOCK_OPS_CHILD"
	trafficLockChildTimeout  = 120 * time.Second
	trafficLockCleanupCode   = 9
)

func trafficLockSubprocessFail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "TRAFFIC_LOCK_CHILD_CLEANUP_FAILURE "+format+"\n", args...)
	os.Exit(trafficLockCleanupCode)
}

func trafficLockBackendName(t *testing.T) string {
	t.Helper()
	backend, err := config.GetDBType()
	if err != nil {
		t.Fatalf("GetDBType: %v", err)
	}
	return backend
}

type trafficLockBackendCounts struct {
	SQLite     int
	Postgres   int
	Unexpected int
}

func trafficLockParseBackendCounts(output []byte, markers []string) map[string]trafficLockBackendCounts {
	counts := make(map[string]trafficLockBackendCounts, len(markers))
	for _, marker := range markers {
		counts[marker] = trafficLockBackendCounts{}
	}
	for _, line := range strings.Split(string(output), "\n") {
		for _, marker := range markers {
			needle := marker + " backend="
			idx := strings.Index(line, needle)
			if idx < 0 {
				continue
			}
			rest := line[idx+len(needle):]
			backend := rest
			if cut := strings.IndexAny(rest, " \t\r\n"); cut >= 0 {
				backend = rest[:cut]
			}
			c := counts[marker]
			switch backend {
			case config.DBSQLite:
				c.SQLite++
			case config.DBPostgres:
				c.Postgres++
			default:
				c.Unexpected++
			}
			counts[marker] = c
			break
		}
	}
	return counts
}

func trafficLockMarkerCountsSummary(counts map[string]trafficLockBackendCounts, markers []string) string {
	parts := make([]string, 0, len(markers))
	for _, marker := range markers {
		c := counts[marker]
		parts = append(parts, fmt.Sprintf("%s{sqlite=%d,postgres=%d,unexpected=%d}", marker, c.SQLite, c.Postgres, c.Unexpected))
	}
	return strings.Join(parts, ",")
}

func trafficLockVerifyChildOutput(output []byte, markers []string, requirePostgres bool) error {
	counts := trafficLockParseBackendCounts(output, markers)
	for _, marker := range markers {
		c := counts[marker]
		wantPostgres := 0
		if requirePostgres {
			wantPostgres = 1
		}
		if c.SQLite != 1 || c.Postgres != wantPostgres || c.Unexpected != 0 {
			return fmt.Errorf("marker %s backend counts sqlite=%d postgres=%d unexpected=%d, want sqlite=1 postgres=%d unexpected=0",
				marker, c.SQLite, c.Postgres, c.Unexpected, wantPostgres)
		}
	}
	for _, line := range strings.Split(string(output), "\n") {
		if !strings.Contains(line, " backend=") || !strings.Contains(line, "TRAFFIC_LOCK_") {
			continue
		}
		known := false
		for _, marker := range markers {
			if strings.Contains(line, marker+" backend=") {
				known = true
				break
			}
		}
		if !known {
			return errors.New("unexpected traffic lock marker line present")
		}
	}
	return nil
}

func trafficLockProcessExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func trafficLockSafeSummary(testName string, timedOut bool, exitCode, outputBytes int, markers []string, output []byte) string {
	counts := trafficLockParseBackendCounts(output, markers)
	return fmt.Sprintf("test=%s timeout=%t exit_code=%d output_bytes=%d marker_counts=[%s]",
		testName, timedOut, exitCode, outputBytes, trafficLockMarkerCountsSummary(counts, markers))
}

func trafficLockRunIsolated(t *testing.T, envFlag, testName string, markers []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), trafficLockChildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+testName+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), envFlag+"=1")
	out, waitErr := cmd.CombinedOutput()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if timedOut || waitErr != nil {
		t.Fatalf("isolated traffic-lock child failed: %s",
			trafficLockSafeSummary(testName, timedOut, trafficLockProcessExitCode(waitErr), len(out), markers, out))
	}
	requirePostgres := os.Getenv("SUI_TEST_PG_DSN") != ""
	if err := trafficLockVerifyChildOutput(out, markers, requirePostgres); err != nil {
		t.Fatalf("isolated traffic-lock child verification failed: %s reason=%s",
			trafficLockSafeSummary(testName, false, 0, len(out), markers, out), err.Error())
	}
	counts := trafficLockParseBackendCounts(out, markers)
	t.Logf("TRAFFIC_LOCK_SUBPROCESS test=%s timeout=false exit_code=0 output_bytes=%d marker_counts=[%s] exit_success=true",
		testName, len(out), trafficLockMarkerCountsSummary(counts, markers))
}

type trafficLockControlledContext struct {
	mu          sync.Mutex
	done        chan struct{}
	err         error
	canceled    bool
	doneCalls   int
	barrierAt   int
	observed    chan struct{}
	releaseCh   chan struct{}
	observeOnce sync.Once
	releaseOnce sync.Once
}

func newTrafficLockControlledContext(barrierAt int) *trafficLockControlledContext {
	c := &trafficLockControlledContext{done: make(chan struct{}), barrierAt: barrierAt}
	if barrierAt > 0 {
		c.observed = make(chan struct{})
		c.releaseCh = make(chan struct{})
	}
	return c
}

func (c *trafficLockControlledContext) cancel(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled {
		return
	}
	c.canceled = true
	c.err = err
	close(c.done)
}

func (c *trafficLockControlledContext) release() {
	if c.barrierAt <= 0 {
		return
	}
	c.releaseOnce.Do(func() { close(c.releaseCh) })
}

func (c *trafficLockControlledContext) Done() <-chan struct{} {
	if c.barrierAt > 0 {
		c.mu.Lock()
		c.doneCalls++
		call := c.doneCalls
		c.mu.Unlock()
		if call == c.barrierAt {
			c.observeOnce.Do(func() { close(c.observed) })
			<-c.releaseCh
		}
	}
	return c.done
}

func (c *trafficLockControlledContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *trafficLockControlledContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
func (c *trafficLockControlledContext) Value(any) any { return nil }

type trafficLockWaiter[T any] struct {
	started bool
	joined  bool
	ch      chan T
	value   T
}

func newTrafficLockWaiter[T any]() *trafficLockWaiter[T] {
	return &trafficLockWaiter[T]{ch: make(chan T, 1)}
}

func (w *trafficLockWaiter[T]) start(fn func() T) {
	w.started = true
	go func() { w.ch <- fn() }()
}

func (w *trafficLockWaiter[T]) await(timeout time.Duration) (T, bool) {
	if !w.started || w.joined {
		return w.value, w.joined
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case v := <-w.ch:
		w.value = v
		w.joined = true
		return v, true
	case <-timer.C:
		var zero T
		return zero, false
	}
}

func (w *trafficLockWaiter[T]) join(timeout time.Duration) error {
	if !w.started || w.joined {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case v := <-w.ch:
		w.value = v
		w.joined = true
		return nil
	case <-timer.C:
		return errors.New("entry goroutine did not join before bounded timeout")
	}
}

type trafficLockHolder struct {
	acc       *TrafficAccounting
	resetHeld bool
	opHeld    bool
	once      sync.Once
}

func (h *trafficLockHolder) hold(lockName string) {
	if lockName == "reset" {
		trafficAccountingResetMu.Lock()
		h.resetHeld = true
		return
	}
	h.acc.opMu.Lock()
	h.opHeld = true
}

func (h *trafficLockHolder) release() {
	h.once.Do(func() {
		if h.opHeld {
			h.acc.opMu.Unlock()
			h.opHeld = false
		}
		if h.resetHeld {
			trafficAccountingResetMu.Unlock()
			h.resetHeld = false
		}
	})
}

func trafficLockAssertHolderAndFreePeer(t *testing.T, label, lockName string, acc *TrafficAccounting) {
	t.Helper()
	if lockName == "reset" {
		if trafficAccountingResetMu.TryLock() {
			trafficAccountingResetMu.Unlock()
			t.Fatalf("%s: reset holder lock unexpectedly free before release", label)
		}
		if !acc.opMu.TryLock() {
			t.Fatalf("%s: canceled caller acquired or left opMu held", label)
		}
		acc.opMu.Unlock()
		return
	}
	if acc.opMu.TryLock() {
		acc.opMu.Unlock()
		t.Fatalf("%s: opMu holder lock unexpectedly free before release", label)
	}
	if !trafficAccountingResetMu.TryLock() {
		t.Fatalf("%s: canceled caller acquired or left resetMu held", label)
	}
	trafficAccountingResetMu.Unlock()
}

func trafficLockAssertBothFree(t *testing.T, label string, acc *TrafficAccounting) {
	t.Helper()
	if !trafficAccountingResetMu.TryLock() {
		t.Fatalf("%s: resetMu not free after holder release", label)
	}
	trafficAccountingResetMu.Unlock()
	if !acc.opMu.TryLock() {
		t.Fatalf("%s: opMu not free after holder release", label)
	}
	acc.opMu.Unlock()
}

type trafficLockFinalOutcome struct {
	res TrafficAccountingFinalSettlementResult
	err error
}

type trafficLockCycleOutcome struct {
	res TrafficAccountingCycleResult
	err error
}

func trafficLockRunFinalCancelWhileHeld(t *testing.T, lockName string, wantErr error) {
	t.Helper()
	restoreOnline := cyclePreserveOnlineProjection(t)
	defer restoreOnline()
	finalSetOnlineSentinel()

	uuid := "f6c2f6c2-06c2-406c-806c-06060606c2a1"
	name := "lock-final-reset"
	if lockName == "op" {
		uuid = "f6c2f6c2-06c2-406c-806c-06060606c2a2"
		name = "lock-final-op"
	}
	db, _, _, tracker, conn, row := finalFixture(t, false, name, uuid)
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
	oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
	conn.exchange(t, "a1")
	cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
	tracker.SealTrafficDrain()
	finalStopCore(t)
	finalWaitSessions(t, tracker, 0)
	finalSetOnlineSentinel()

	base := newTrafficLockControlledContext(0)
	barrierAt := 1
	if lockName == "op" {
		barrierAt = 2
	}
	gate := newFinalGateContext(base, barrierAt)
	holder := &trafficLockHolder{acc: acc}
	waiter := newTrafficLockWaiter[trafficLockFinalOutcome]()
	label := "final-" + lockName + "-lock"
	defer func() {
		base.cancel(wantErr)
		gate.releaseBarrier()
		base.release()
		holder.release()
		if err := waiter.join(3 * time.Second); err != nil {
			trafficLockSubprocessFail("%s cleanup did not collect entry: %v", label, err)
		}
	}()

	holder.hold(lockName)
	waiter.start(func() trafficLockFinalOutcome {
		res, err := acc.RunTrafficFinalSettlement(gate, tracker, db, opts)
		return trafficLockFinalOutcome{res: res, err: err}
	})
	if _, err := cycleAwait(gate.observed, 3*time.Second, label+" boundary observed"); err != nil {
		t.Fatalf("%s entry did not reach controlled lock-wait boundary: %v", label, err)
	}
	if lockName == "op" {
		if trafficAccountingResetMu.TryLock() {
			trafficAccountingResetMu.Unlock()
			t.Fatalf("%s entry did not hold resetMu at pre-op barrier", label)
		}
	}
	base.cancel(wantErr)
	gate.releaseBarrier()
	out, returned := waiter.await(2 * time.Second)
	if !returned {
		t.Fatalf("%s entry did not return while %s holder was still held (want %v before release)", label, lockName, wantErr)
	}
	trafficLockAssertHolderAndFreePeer(t, label, lockName, acc)
	if !errors.Is(out.err, wantErr) || out.res.Succeeded || out.res.Sampled || len(out.res.Settlements) != 0 {
		t.Fatalf("%s canceled result=%+v err=%v, want %v without work", label, out.res, out.err, wantErr)
	}
	finalRequireUntouchedTrackerRejection(t, acc, db, tracker, oldInstance, label)
	holder.release()
	trafficLockAssertBothFree(t, label, acc)

	retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
	retried, err := acc.RunTrafficFinalSettlement(retryCtx, tracker, db, opts)
	retryCancel()
	if err != nil || !retried.Succeeded || !retried.Sampled || retried.Sample.Instance != oldInstance || len(retried.Settlements) != 1 {
		t.Fatalf("%s retry final result=%+v err=%v", label, retried, err)
	}
	cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, label+" retry")
	cycleRequireUsage(t, db, row.Id, 3, 4, label+" retry")
	cycleRequireHistory(t, db, name, 3, 4, label+" retry")
	cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, label+" retry")
	if tracker.AckTrafficBatch(retried.Sample.BatchID) {
		t.Fatalf("%s duplicate ACK succeeded", label)
	}
	finalRequireNoPendingAndLedger(t, acc, tracker, label+" retry")
	finalRequireOnlineSentinel(t, label+" retry")
	marker := "TRAFFIC_LOCK_FINAL_RESET"
	if lockName == "op" {
		marker = "TRAFFIC_LOCK_FINAL_OP"
	}
	t.Logf("%s backend=%s holder_held_on_cancel=true entry_returned_while_held=true canceled_no_work=true retry_final=true retry_batch=%d usage=3/4 history=3/4 acked=true online_sentinel_preserved=true",
		marker, trafficLockBackendName(t), retried.Sample.BatchID)
}

func trafficLockVerifyOutputSamples(t *testing.T) {
	t.Helper()
	markers := []string{"TRAFFIC_LOCK_SAMPLE_A", "TRAFFIC_LOCK_SAMPLE_B"}
	goodBoth := []byte("log TRAFFIC_LOCK_SAMPLE_A backend=sqlite rest\n" +
		"log TRAFFIC_LOCK_SAMPLE_A backend=postgres rest\n" +
		"log TRAFFIC_LOCK_SAMPLE_B backend=sqlite rest\n" +
		"log TRAFFIC_LOCK_SAMPLE_B backend=postgres rest\n")
	if err := trafficLockVerifyChildOutput(goodBoth, markers, true); err != nil {
		t.Fatalf("good both-backend sample rejected: %v", err)
	}
	goodSQLite := []byte("TRAFFIC_LOCK_SAMPLE_A backend=sqlite\nTRAFFIC_LOCK_SAMPLE_B backend=sqlite\n")
	if err := trafficLockVerifyChildOutput(goodSQLite, markers, false); err != nil {
		t.Fatalf("good sqlite-only sample rejected: %v", err)
	}
	if err := trafficLockVerifyChildOutput(goodSQLite, markers, true); err == nil {
		t.Fatal("missing postgres markers unexpectedly passed")
	}
	duplicateSQLite := []byte("TRAFFIC_LOCK_SAMPLE_A backend=sqlite\nTRAFFIC_LOCK_SAMPLE_A backend=sqlite\n" +
		"TRAFFIC_LOCK_SAMPLE_B backend=sqlite\nTRAFFIC_LOCK_SAMPLE_B backend=postgres\n")
	if err := trafficLockVerifyChildOutput(duplicateSQLite, markers, true); err == nil {
		t.Fatal("duplicate sqlite backend masquerading as both backends unexpectedly passed")
	}
	missingMarker := []byte("TRAFFIC_LOCK_SAMPLE_A backend=sqlite\nTRAFFIC_LOCK_SAMPLE_A backend=postgres\n")
	if err := trafficLockVerifyChildOutput(missingMarker, markers, true); err == nil {
		t.Fatal("missing marker unexpectedly passed")
	}
	const sentinel = "SENSITIVE_SENTINEL_SQL_DSN_TOKEN"
	unexpectedBackend := []byte("TRAFFIC_LOCK_SAMPLE_A backend=sqlite\nTRAFFIC_LOCK_SAMPLE_A backend=postgres\n" +
		"TRAFFIC_LOCK_SAMPLE_B backend=" + sentinel + "\nTRAFFIC_LOCK_SAMPLE_B backend=sqlite\n")
	err := trafficLockVerifyChildOutput(unexpectedBackend, markers, true)
	if err == nil {
		t.Fatal("unexpected backend unexpectedly passed")
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Fatalf("unexpected-backend error echoed raw backend/sentinel: %v", err)
	}
	errOutput := append(append([]byte{}, duplicateSQLite...), []byte("\nerror includes "+sentinel+" SELECT secret\n")...)
	summary := trafficLockSafeSummary("TestSampleChild", false, 1, len(errOutput), markers, errOutput)
	if strings.Contains(summary, sentinel) || strings.Contains(summary, "SELECT") || strings.Contains(summary, "TRAFFIC_LOCK_SAMPLE_A backend=") {
		t.Fatalf("safe failure summary leaked raw output/error: %s", summary)
	}
	timeoutSummary := trafficLockSafeSummary("TestSampleChild", true, trafficLockProcessExitCode(errors.New(sentinel)), 0, markers, nil)
	if !strings.Contains(timeoutSummary, "timeout=true") || !strings.Contains(timeoutSummary, "exit_code=-1") || strings.Contains(timeoutSummary, sentinel) {
		t.Fatalf("timeout failure summary unsafe: %s", timeoutSummary)
	}
	if got := trafficLockProcessExitCode(nil); got != 0 {
		t.Fatalf("nil exit code=%d, want 0", got)
	}
	t.Logf("TRAFFIC_LOCK_OUTPUT_CHECKS good_both_pass=true sqlite_only_pass=true missing_postgres_rejected=true duplicate_sqlite_rejected=true missing_marker_rejected=true unexpected_backend_rejected=true sentinel_not_echoed=true timeout_summary_safe=true")
}

func TestTrafficAccountingLockWaitCancelFinalDualBackend(t *testing.T) {
	if os.Getenv(trafficLockFinalChildEnv) == "" {
		t.Run("controlled_output_checks", trafficLockVerifyOutputSamples)
		trafficLockRunIsolated(t, trafficLockFinalChildEnv, "TestTrafficAccountingLockWaitCancelFinalDualBackend",
			[]string{"TRAFFIC_LOCK_FINAL_RESET", "TRAFFIC_LOCK_FINAL_OP"})
		return
	}
	t.Run("final_reset_lock_cancel", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) { trafficLockRunFinalCancelWhileHeld(t, "reset", context.Canceled) })
	})
	t.Run("final_opmu_lock_deadline", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) { trafficLockRunFinalCancelWhileHeld(t, "op", context.DeadlineExceeded) })
	})
}

func trafficLockRunCycleCancelWhileHeld(t *testing.T, lockName string, wantErr error) {
	t.Helper()
	restoreOnline := cyclePreserveOnlineProjection(t)
	defer restoreOnline()
	finalSetOnlineSentinel()

	uuid := "c6c6c6c6-06c1-406c-806c-06060606c1a1"
	name := "lock-cycle-reset"
	if lockName == "op" {
		uuid = "c6c6c6c6-06c1-406c-806c-06060606c1a2"
		name = "lock-cycle-op"
	}
	db, inbound, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
	var row model.Client
	if err := db.Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
	oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
	conn.exchange(t, "a1")
	cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)

	barrierAt := 1
	if lockName == "op" {
		barrierAt = 3
	}
	ctx := newTrafficLockControlledContext(barrierAt)
	holder := &trafficLockHolder{acc: acc}
	waiter := newTrafficLockWaiter[trafficLockCycleOutcome]()
	label := "cycle-" + lockName + "-lock"
	defer func() {
		ctx.cancel(wantErr)
		ctx.release()
		holder.release()
		if err := waiter.join(3 * time.Second); err != nil {
			trafficLockSubprocessFail("%s cleanup did not collect entry: %v", label, err)
		}
	}()

	holder.hold(lockName)
	waiter.start(func() trafficLockCycleOutcome {
		res, err := acc.RunTrafficCycle(tracker, db.WithContext(ctx), opts)
		return trafficLockCycleOutcome{res: res, err: err}
	})
	if _, err := cycleAwait(ctx.observed, 3*time.Second, label+" Done boundary observed"); err != nil {
		t.Fatalf("%s entry did not reach controlled lock-wait boundary: %v", label, err)
	}
	if lockName == "op" {
		if trafficAccountingResetMu.TryLock() {
			trafficAccountingResetMu.Unlock()
			t.Fatalf("%s entry did not hold resetMu at pre-op boundary", label)
		}
	}
	ctx.cancel(wantErr)
	ctx.release()
	out, returned := waiter.await(2 * time.Second)
	if !returned {
		t.Fatalf("%s entry did not return while %s holder was still held (want %v before release)", label, lockName, wantErr)
	}
	trafficLockAssertHolderAndFreePeer(t, label, lockName, acc)
	if !errors.Is(out.err, wantErr) || out.res.Succeeded || out.res.Sampled || out.res.OnlineUpdated || len(out.res.Settlements) != 0 {
		t.Fatalf("%s canceled result=%+v err=%v, want %v without work", label, out.res, out.err, wantErr)
	}
	finalRequireUntouchedTrackerRejection(t, acc, db, tracker, oldInstance, label)
	holder.release()
	trafficLockAssertBothFree(t, label, acc)

	retried, err := acc.RunTrafficCycle(tracker, db, opts)
	if err != nil || !retried.Succeeded || !retried.Sampled || !retried.OnlineUpdated || len(retried.Settlements) != 1 {
		t.Fatalf("%s retry cycle result=%+v err=%v", label, retried, err)
	}
	cycleRequireSettled(t, retried.Settlements, retried.Sample.BatchID, retried.Sample.Digest, false, label+" retry")
	cycleRequireUsage(t, db, row.Id, 3, 4, label+" retry")
	cycleRequireHistory(t, db, name, 3, 4, label+" retry")
	cycleRequireCheckpoint(t, db, oldInstance, retried.Sample.BatchID, retried.Sample.Digest, label+" retry")
	if tracker.AckTrafficBatch(retried.Sample.BatchID) {
		t.Fatalf("%s duplicate ACK succeeded", label)
	}
	cycleRequireNoPending(t, acc, tracker, label+" retry")
	cycleRequireOnlineTags(t, label+" retry", []string{inbound.Tag}, []string{"direct"}, []string{name})
	marker := "TRAFFIC_LOCK_CYCLE_RESET"
	if lockName == "op" {
		marker = "TRAFFIC_LOCK_CYCLE_OP"
	}
	t.Logf("%s backend=%s holder_held_on_cancel=true entry_returned_while_held=true canceled_no_work=true retry_cycle=true retry_batch=%d usage=3/4 history=3/4 acked=true online_updated=true",
		marker, trafficLockBackendName(t), retried.Sample.BatchID)
}

func trafficLockRunResetBoundaryCancelWhileHeld(t *testing.T, lockName string, wantErr error) {
	t.Helper()
	restoreOnline := cyclePreserveOnlineProjection(t)
	defer restoreOnline()
	finalSetOnlineSentinel()

	uuid := "c6c6c6c6-06c1-406c-806c-06060606c1a3"
	name := "lock-boundary-reset"
	if lockName == "op" {
		uuid = "c6c6c6c6-06c1-406c-806c-06060606c1a4"
		name = "lock-boundary-op"
	}
	db, _, _, tracker, conn, _, _ := cycleProductionFixture(t, name, uuid)
	var row model.Client
	if err := db.Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
	oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
	conn.exchange(t, "a1")
	cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)

	barrierAt := 1
	if lockName == "op" {
		barrierAt = 3
	}
	ctx := newTrafficLockControlledContext(barrierAt)
	holder := &trafficLockHolder{acc: acc}
	waiter := newTrafficLockWaiter[error]()
	var resetCalls atomic.Int64
	resetFn := func() error {
		resetCalls.Add(1)
		return nil
	}
	label := "reset-boundary-" + lockName + "-lock"
	defer func() {
		ctx.cancel(wantErr)
		ctx.release()
		holder.release()
		if err := waiter.join(3 * time.Second); err != nil {
			trafficLockSubprocessFail("%s cleanup did not collect entry: %v", label, err)
		}
	}()

	holder.hold(lockName)
	waiter.start(func() error {
		return acc.RunTrafficResetBoundary(tracker, db.WithContext(ctx), opts, resetFn)
	})
	if _, err := cycleAwait(ctx.observed, 3*time.Second, label+" Done boundary observed"); err != nil {
		t.Fatalf("%s entry did not reach controlled lock-wait boundary: %v", label, err)
	}
	if lockName == "op" {
		if trafficAccountingResetMu.TryLock() {
			trafficAccountingResetMu.Unlock()
			t.Fatalf("%s entry did not hold resetMu at pre-op boundary", label)
		}
	}
	ctx.cancel(wantErr)
	ctx.release()
	outErr, returned := waiter.await(2 * time.Second)
	if !returned {
		t.Fatalf("%s entry did not return while %s holder was still held (want %v before release)", label, lockName, wantErr)
	}
	trafficLockAssertHolderAndFreePeer(t, label, lockName, acc)
	if !errors.Is(outErr, wantErr) || resetCalls.Load() != 0 {
		t.Fatalf("%s canceled err=%v reset_calls=%d, want %v without callback", label, outErr, resetCalls.Load(), wantErr)
	}
	finalRequireUntouchedTrackerRejection(t, acc, db, tracker, oldInstance, label)
	holder.release()
	trafficLockAssertBothFree(t, label, acc)

	if err := acc.RunTrafficResetBoundary(tracker, db, opts, resetFn); err != nil {
		t.Fatalf("%s retry reset boundary: %v", label, err)
	}
	if resetCalls.Load() != 1 {
		t.Fatalf("%s retry reset callback calls=%d, want 1", label, resetCalls.Load())
	}
	if !tracker.TrafficBatchMode() {
		t.Fatalf("%s retry did not switch tracker into batch mode", label)
	}
	cycleRequireUsage(t, db, row.Id, 3, 4, label+" retry")
	cycleRequireHistory(t, db, name, 3, 4, label+" retry")
	cp, err := database.LoadTrafficCheckpoint(db, oldInstance, false)
	if err != nil || !cp.Exists || cp.LastBatchID == 0 || cp.Status != model.TrafficCheckpointActive {
		t.Fatalf("%s retry checkpoint=%+v err=%v, want active non-zero checkpoint", label, cp, err)
	}
	if tracker.AckTrafficBatch(cp.LastBatchID) {
		t.Fatalf("%s duplicate ACK succeeded", label)
	}
	cycleRequireNoPending(t, acc, tracker, label+" retry")
	finalRequireOnlineSentinel(t, label+" retry")
	marker := "TRAFFIC_LOCK_BOUNDARY_RESET"
	if lockName == "op" {
		marker = "TRAFFIC_LOCK_BOUNDARY_OP"
	}
	t.Logf("%s backend=%s holder_held_on_cancel=true entry_returned_while_held=true canceled_no_work=true reset_callback_not_run=true retry_boundary=true callback_calls=%d retry_batch=%d usage=3/4 history=3/4 acked=true online_sentinel_preserved=true",
		marker, trafficLockBackendName(t), resetCalls.Load(), cp.LastBatchID)
}

func TestTrafficAccountingLockWaitCancelOperationsDualBackend(t *testing.T) {
	if os.Getenv(trafficLockOpsChildEnv) == "" {
		trafficLockRunIsolated(t, trafficLockOpsChildEnv, "TestTrafficAccountingLockWaitCancelOperationsDualBackend",
			[]string{
				"TRAFFIC_LOCK_CYCLE_RESET",
				"TRAFFIC_LOCK_CYCLE_OP",
				"TRAFFIC_LOCK_BOUNDARY_RESET",
				"TRAFFIC_LOCK_BOUNDARY_OP",
			})
		return
	}
	t.Run("cycle_reset_lock_cancel", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) { trafficLockRunCycleCancelWhileHeld(t, "reset", context.Canceled) })
	})
	t.Run("cycle_opmu_lock_deadline", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) { trafficLockRunCycleCancelWhileHeld(t, "op", context.DeadlineExceeded) })
	})
	t.Run("reset_boundary_reset_lock_cancel", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) { trafficLockRunResetBoundaryCancelWhileHeld(t, "reset", context.Canceled) })
	})
	t.Run("reset_boundary_opmu_lock_deadline", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) { trafficLockRunResetBoundaryCancelWhileHeld(t, "op", context.DeadlineExceeded) })
	})
}

func TestTrafficAccountingTrafficMutex(t *testing.T) {
	m := newTrafficMutex()

	if err := m.LockContext(nil); err != nil {
		t.Fatalf("nil-context LockContext: %v", err)
	}
	if m.TryLock() {
		m.Unlock()
		t.Fatal("TryLock succeeded while held")
	}
	m.Unlock()

	bg := context.Background()
	if err := m.LockContext(bg); err != nil {
		t.Fatalf("background LockContext: %v", err)
	}
	if m.TryLock() {
		m.Unlock()
		t.Fatal("TryLock succeeded while background lock held")
	}
	m.Unlock()

	// A holder stays held when a canceled/deadline waiter is rejected; the
	// waiter must not steal or leave the lock held.
	if !m.TryLock() {
		t.Fatal("TryLock failed on free mutex")
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.LockContext(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled LockContext err=%v, want Canceled", err)
	}
	deadlineCtx, deadlineCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	if err := m.LockContext(deadlineCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pre-expired LockContext err=%v, want DeadlineExceeded", err)
	}
	deadlineCancel()
	if m.TryLock() {
		m.Unlock()
		t.Fatal("holder lock unexpectedly became free after canceled waiters")
	}
	m.Unlock()

	// Acquisition and cancellation both ready: if select wins the token, the
	// post-acquire recheck must release it and return the context error.
	for i := 0; i < 1000; i++ {
		ctx, cancelOne := context.WithCancel(context.Background())
		cancelOne()
		if err := m.LockContext(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("race iteration %d LockContext err=%v, want Canceled", i, err)
		}
		if !m.TryLock() {
			t.Fatalf("race iteration %d canceled LockContext left mutex held", i)
		}
		m.Unlock()
	}
	t.Logf("TRAFFIC_LOCK_PRIMITIVE capacity=1 lock_unlock_trylock=true nil_ctx_blocking=true background_ctx=true canceled_deadline_rejected=true race_acquire_cancel_released=true")
}
