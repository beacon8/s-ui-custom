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

func trafficLockRunIsolated(t *testing.T, envFlag, testName string, markers []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), trafficLockChildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+testName+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), envFlag+"=1")
	out, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("isolated traffic-lock child %s exceeded hard timeout %s and was killed: %v\n%s", testName, trafficLockChildTimeout, err, out)
	}
	if err != nil {
		t.Fatalf("isolated traffic-lock child %s failed: %v\n%s", testName, err, out)
	}
	expected := 1
	if os.Getenv("SUI_TEST_PG_DSN") != "" {
		expected = 2
	}
	for _, marker := range markers {
		if got := strings.Count(string(out), marker+" backend="); got != expected {
			t.Fatalf("isolated traffic-lock child %s marker %q count=%d, want %d\n%s", testName, marker, got, expected, out)
		}
	}
	t.Logf("TRAFFIC_LOCK_SUBPROCESS test=%s hard_timeout=%s markers=%v backend_markers=%d exit_success=true output_bytes=%d",
		testName, trafficLockChildTimeout, markers, expected, len(out))
}

type trafficLockControlledContext struct {
	mu       sync.Mutex
	done     chan struct{}
	err      error
	canceled bool
}

func newTrafficLockControlledContext() *trafficLockControlledContext {
	return &trafficLockControlledContext{done: make(chan struct{})}
}

func (c *trafficLockControlledContext) cancel(err error) {
	if err == nil {
		err = context.Canceled
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled {
		return
	}
	c.canceled = true
	c.err = err
	close(c.done)
}

func (c *trafficLockControlledContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *trafficLockControlledContext) Done() <-chan struct{}       { return c.done }
func (c *trafficLockControlledContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
func (c *trafficLockControlledContext) Value(any) any { return nil }

// trafficLockDoneBarrierContext blocks the selected Done() call until the test
// releases it after cancellation, giving a deterministic boundary at a lock
// wait select without polling or sleeping.
type trafficLockDoneBarrierContext struct {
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

func newTrafficLockDoneBarrierContext(barrierAt int) *trafficLockDoneBarrierContext {
	return &trafficLockDoneBarrierContext{
		done:      make(chan struct{}),
		barrierAt: barrierAt,
		observed:  make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
}

func (c *trafficLockDoneBarrierContext) cancel(err error) {
	if err == nil {
		err = context.Canceled
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.canceled {
		return
	}
	c.canceled = true
	c.err = err
	close(c.done)
}

func (c *trafficLockDoneBarrierContext) release() {
	c.releaseOnce.Do(func() { close(c.releaseCh) })
}

func (c *trafficLockDoneBarrierContext) Done() <-chan struct{} {
	c.mu.Lock()
	c.doneCalls++
	call := c.doneCalls
	c.mu.Unlock()
	if call == c.barrierAt {
		c.observeOnce.Do(func() { close(c.observed) })
		<-c.releaseCh
	}
	return c.done
}

func (c *trafficLockDoneBarrierContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *trafficLockDoneBarrierContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
func (c *trafficLockDoneBarrierContext) Value(any) any { return nil }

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

	base := newTrafficLockControlledContext()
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

func TestTrafficAccountingLockWaitCancelFinalDualBackend(t *testing.T) {
	if os.Getenv(trafficLockFinalChildEnv) == "" {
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
	ctx := newTrafficLockDoneBarrierContext(barrierAt)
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
	ctx := newTrafficLockDoneBarrierContext(barrierAt)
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
