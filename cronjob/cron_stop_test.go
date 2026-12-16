package cronjob

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

type cronOneShotSchedule struct {
	fired atomic.Bool
}

func (s *cronOneShotSchedule) Next(now time.Time) time.Time {
	if s.fired.CompareAndSwap(false, true) {
		return now
	}
	return time.Time{}
}

func cronAwaitSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, what string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("%s timed out after %s", what, timeout)
	}
}

func cronWaitEnteredAndHold(t *testing.T, c *CronJob) (release func(), done <-chan struct{}, entered <-chan struct{}) {
	t.Helper()
	enteredCh := make(chan struct{})
	doneCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var releaseOnce atomic.Bool
	release = func() {
		if releaseOnce.CompareAndSwap(false, true) {
			close(releaseCh)
		}
	}
	if c == nil || c.cron == nil {
		t.Fatal("cronjob has no scheduler")
	}
	c.cron.Schedule(&cronOneShotSchedule{}, cron.FuncJob(func() {
		close(enteredCh)
		<-releaseCh
		close(doneCh)
	}))
	return release, doneCh, enteredCh
}

// TestCronJobStartWhilePreviousStopPendingRejected is the red-first contract
// for retaining the old scheduler/completion while an already-entered job is
// still running. The old Stop discarded its completion context and Start
// overwrote the scheduler with a second one.
func TestCronJobStartWhilePreviousStopPendingRejected(t *testing.T) {
	c := NewCronJob()
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("initial Start: %v", err)
	}
	oldCron := c.cron
	release, jobDone, entered := cronWaitEnteredAndHold(t, c)
	t.Cleanup(func() {
		release()
		c.Stop()
		select {
		case <-jobDone:
		case <-time.After(3 * time.Second):
			t.Errorf("cron job cleanup did not finish")
		}
	})
	cronAwaitSignal(t, entered, 3*time.Second, "job Run entry")
	c.Stop()
	select {
	case <-jobDone:
		t.Fatal("job finished before release; stop test not pending")
	default:
	}
	if err := c.Start(time.UTC, 0, 60); err == nil {
		t.Fatalf("Start while previous stopped job still running unexpectedly succeeded; old cron preserved=%v", c.cron == oldCron)
	}
	if c.cron != oldCron {
		t.Fatalf("old cron reference was lost while stop pending")
	}
	release()
	cronAwaitSignal(t, jobDone, 3*time.Second, "held job finish")
}

type cronSignalContext struct {
	context.Context
	started chan struct{}
	once    sync.Once
}

func newCronSignalContext(ctx context.Context) *cronSignalContext {
	return &cronSignalContext{Context: ctx, started: make(chan struct{})}
}

func (c *cronSignalContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.started) })
	return c.Context.Done()
}

func cronCleanupJob(t *testing.T, c *CronJob, release func(), jobDone <-chan struct{}) {
	t.Helper()
	if release != nil {
		release()
	}
	if jobDone != nil {
		select {
		case <-jobDone:
		case <-time.After(3 * time.Second):
			t.Errorf("held cron job did not finish in cleanup")
		}
	}
	if c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := c.StopAndWait(ctx)
		cancel()
		if err != nil {
			t.Errorf("cleanup StopAndWait did not complete: %v", err)
		}
	}
}

func TestCronJobStopAndWaitCancellationRetryAndRestart(t *testing.T) {
	c := NewCronJob()
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("initial Start: %v", err)
	}
	oldCron := c.cron
	release, jobDone, entered := cronWaitEnteredAndHold(t, c)
	t.Cleanup(func() { cronCleanupJob(t, c, release, jobDone) })
	cronAwaitSignal(t, entered, 3*time.Second, "held job Run entry")

	baseCtx, baseCancel := context.WithCancel(context.Background())
	defer baseCancel()
	waitCtx := newCronSignalContext(baseCtx)
	waitDone := make(chan error, 1)
	go func() { waitDone <- c.StopAndWait(waitCtx) }()
	cronAwaitSignal(t, waitCtx.started, 2*time.Second, "StopAndWait native wait entry")

	// StopAndWait must have called robfig cron.Stop and released the CronJob
	// mutex while waiting for the already-entered Run to finish.
	if c.cron != oldCron {
		t.Fatal("old cron reference was lost while StopAndWait pending")
	}
	secondEntered := make(chan struct{})
	oldCron.Schedule(&cronOneShotSchedule{}, cron.FuncJob(func() { close(secondEntered) }))
	select {
	case <-secondEntered:
		t.Fatal("old scheduler still dispatched a newly added job after Stop")
	case <-time.After(40 * time.Millisecond):
	}
	startErrCh := make(chan error, 1)
	go func() { startErrCh <- c.Start(time.UTC, 0, 60) }()
	select {
	case err := <-startErrCh:
		if err == nil {
			t.Fatal("Start succeeded while previous stopped job still running")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Start blocked while StopAndWait waited (mutex held during wait)")
	}
	if c.cron != oldCron {
		t.Fatal("old cron reference was overwritten after rejected Start")
	}
	select {
	case <-jobDone:
		t.Fatal("held job finished before release")
	default:
	}

	// Cancellation and timeout both return errors, retain the old reference and
	// native completion waiter, and do not mark the old job drained.
	baseCancel()
	if err := <-waitDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled StopAndWait error = %v, want context.Canceled", err)
	}
	if c.cron != oldCron {
		t.Fatal("canceled StopAndWait lost old cron reference")
	}
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	shortErr := c.StopAndWait(shortCtx)
	shortCancel()
	if !errors.Is(shortErr, context.DeadlineExceeded) {
		t.Fatalf("timed-out StopAndWait error = %v, want DeadlineExceeded", shortErr)
	}
	if c.cron != oldCron {
		t.Fatal("timed-out StopAndWait lost old cron reference")
	}

	// Releasing Run lets the original native completion finish; the first
	// valid retry succeeds, repeated wait is idempotent, and Start may now
	// create a fresh scheduler on the same CronJob.
	release()
	cronAwaitSignal(t, jobDone, 3*time.Second, "held job completion")
	retryCtx, retryCancel := context.WithTimeout(context.Background(), 3*time.Second)
	retryErr := c.StopAndWait(retryCtx)
	retryCancel()
	if retryErr != nil {
		t.Fatalf("retry StopAndWait after job completion: %v", retryErr)
	}
	if c.cron != nil || c.stopCtx != nil {
		t.Fatalf("completed StopAndWait did not clear old cron state: cron=%v stopCtx=%v", c.cron != nil, c.stopCtx != nil)
	}
	if err := c.StopAndWait(context.Background()); err != nil {
		t.Fatalf("idempotent StopAndWait: %v", err)
	}
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("restart after completed StopAndWait: %v", err)
	}
	if c.cron == nil || c.cron == oldCron {
		t.Fatal("restart did not create a fresh scheduler on the same CronJob")
	}
	t.Logf("CRON_STOP_WAIT cancellation_retries=true old_cron_retained=true scheduler_stopped_before_job_done=true start_rejected_until_done=true restart_after_done=true")
}

func TestCronJobConcurrentStopAndWaitAndRepeatedStop(t *testing.T) {
	c := NewCronJob()
	if err := c.StopAndWait(context.Background()); err != nil {
		t.Fatalf("StopAndWait before Start: %v", err)
	}
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("Start: %v", err)
	}
	oldCron := c.cron
	release, jobDone, entered := cronWaitEnteredAndHold(t, c)
	t.Cleanup(func() { cronCleanupJob(t, c, release, jobDone) })
	cronAwaitSignal(t, entered, 3*time.Second, "concurrent held job entry")

	// Existing async Stop remains nonblocking/idempotent and retains the wait.
	c.Stop()
	c.Stop()
	if c.cron != oldCron {
		t.Fatal("async Stop lost old cron reference")
	}
	select {
	case <-jobDone:
		t.Fatal("async Stop unexpectedly waited for held job")
	default:
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	waitA := newCronSignalContext(ctxA)
	waitB := newCronSignalContext(ctxB)
	defer cancelA()
	defer cancelB()
	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	go func() { doneA <- c.StopAndWait(waitA) }()
	cronAwaitSignal(t, waitA.started, 2*time.Second, "first concurrent StopAndWait wait")
	go func() { doneB <- c.StopAndWait(waitB) }()
	cronAwaitSignal(t, waitB.started, 2*time.Second, "second concurrent StopAndWait wait")

	cancelA()
	if err := <-doneA; !errors.Is(err, context.Canceled) {
		t.Fatalf("first concurrent wait error = %v, want Canceled", err)
	}
	select {
	case err := <-doneB:
		t.Fatalf("second concurrent wait returned before job release: %v", err)
	default:
	}
	if c.cron != oldCron {
		t.Fatal("concurrent waits lost old cron reference")
	}
	cancelB()
	if err := <-doneB; !errors.Is(err, context.Canceled) {
		t.Fatalf("second concurrent wait error = %v, want Canceled", err)
	}
	if c.cron != oldCron {
		t.Fatal("canceled concurrent waits lost old cron reference")
	}

	release()
	cronAwaitSignal(t, jobDone, 3*time.Second, "concurrent held job finish")
	// Native completion can be observed by either a fresh wait or a retry.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 3*time.Second)
	if err := c.StopAndWait(waitCtx); err != nil {
		cancelWait()
		t.Fatalf("final StopAndWait after release: %v", err)
	}
	cancelWait()
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("Start after concurrent stop wait complete: %v", err)
	}
	if c.cron == oldCron || c.cron == nil {
		t.Fatal("restart after concurrent wait used old/missing scheduler")
	}
	t.Logf("CRON_STOP_CONCURRENT repeated_stop_idempotent=true concurrent_waits_cancelable=true old_cron_retained=true restart_after_completion=true")
}

func TestCronJobStopAndWaitInvalidInputs(t *testing.T) {
	var nilJob *CronJob
	if err := nilJob.StopAndWait(context.Background()); err == nil {
		t.Fatal("nil CronJob StopAndWait unexpectedly succeeded")
	}
	c := NewCronJob()
	if err := c.StopAndWait(nil); err == nil {
		t.Fatal("nil context StopAndWait unexpectedly succeeded")
	}
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("Start after invalid waits: %v", err)
	}
	t.Cleanup(func() { _ = c.StopAndWait(context.Background()) })
	if err := c.Start(time.UTC, 0, 60); err == nil {
		t.Fatal("duplicate Start on running CronJob unexpectedly succeeded")
	}
}
