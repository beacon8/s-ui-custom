package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database/model"

	M "github.com/sagernet/sing/common/metadata"
)

type testTrafficCycleLifecycle struct {
	mu           sync.Mutex
	target       TrafficCycleJobTarget
	err          error
	acquireCalls int
}

func (l *testTrafficCycleLifecycle) AcquireTrafficCycleTarget() (TrafficCycleJobTarget, error) {
	l.mu.Lock()
	l.acquireCalls++
	l.mu.Unlock()
	if l.err != nil {
		return TrafficCycleJobTarget{}, l.err
	}
	return l.target, nil
}

func (l *testTrafficCycleLifecycle) setError(err error) {
	l.mu.Lock()
	l.err = err
	l.mu.Unlock()
}

func (l *testTrafficCycleLifecycle) calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acquireCalls
}

type testCycleReports struct {
	mu   sync.Mutex
	list []TrafficCycleJobReport
}

func (r *testCycleReports) report(report TrafficCycleJobReport) {
	r.mu.Lock()
	r.list = append(r.list, report)
	r.mu.Unlock()
}

func (r *testCycleReports) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.list)
}

func (r *testCycleReports) last(t *testing.T) TrafficCycleJobReport {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.list) == 0 {
		t.Fatal("no traffic cycle job report delivered")
	}
	return r.list[len(r.list)-1]
}

func jobRunningTracker(t *testing.T) *core.SessionTracker {
	t.Helper()
	coreInstance := core.NewCore()
	if err := coreInstance.Start([]byte(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`)); err != nil {
		t.Fatalf("start minimal core: %v", err)
	}
	previous := corePtr
	corePtr = coreInstance
	t.Cleanup(func() {
		corePtr = previous
		_ = coreInstance.Stop()
	})
	box := coreInstance.GetInstance()
	if box == nil || box.SessionTracker() == nil {
		t.Fatal("minimal core has no session tracker")
	}
	return box.SessionTracker()
}

func jobInjectTraffic(t *testing.T, tracker *core.SessionTracker, idx, cycle int, name string) (up, down int64) {
	t.Helper()
	readBuf := make([]byte, 4096)
	writeBuf := make([]byte, 4096)
	for i := range writeBuf {
		writeBuf[i] = 'd'
	}
	capacityInjectTraffic(t, tracker, idx, cycle, name, "direct", readBuf, writeBuf,
		M.ParseSocksaddr("10.0.0.1:1234"), M.ParseSocksaddr("example.com:443"))
	return capacityUp(idx, cycle), capacityDown(idx, cycle)
}

func TestTrafficCycleJobActiveHistoryFailureRetryAndACKLossBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		db := setupTrafficAccountingDB(t)
		row := model.Client{Name: "job-alice", Enable: true}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := core.NewSessionTracker()
		var releases int32
		lifecycle := &testTrafficCycleLifecycle{target: TrafficCycleJobTarget{
			Tracker: tracker,
			DB:      db,
			Release: func() { atomic.AddInt32(&releases, 1) },
		}}
		reports := &testCycleReports{}
		job, err := NewTrafficCycleJob(acc, lifecycle, reports.report)
		if err != nil {
			t.Fatal(err)
		}
		idx := int(row.Id) - 1
		optsHistory := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 30}
		optsNoHistory := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 45}

		var wantUsageUp, wantUsageDown, wantHistoryUp, wantHistoryDown int64

		// Cycle 1: active cycle through the job with real history and bucket width.
		up1, down1 := jobInjectTraffic(t, tracker, idx, 0, row.Name)
		wantUsageUp, wantUsageDown = up1, down1
		wantHistoryUp, wantHistoryDown = up1, down1
		rep := job.Run(optsHistory)
		if rep.Err != nil || !rep.Result.Succeeded || !rep.Result.Sampled || !rep.Result.OnlineUpdated || len(rep.Result.Settlements) != 1 {
			t.Fatalf("cycle1 report = %+v", rep)
		}
		if rep.Result.Settlements[0].HistoryRows == 0 || rep.Result.Settlements[0].HistoryBucket%optsHistory.BucketSeconds != 0 || rep.Result.Settlements[0].HistoryBucket == 0 {
			t.Fatalf("cycle1 settlement history = %+v bucket=%d", rep.Result.Settlements[0], optsHistory.BucketSeconds)
		}
		cycleRequireUsage(t, db, row.Id, wantUsageUp, wantUsageDown, "cycle1")
		cycleRequireHistory(t, db, row.Name, wantHistoryUp, wantHistoryDown, "cycle1")
		cycleRequireCheckpoint(t, db, rep.Result.Sample.Instance, rep.Result.Sample.BatchID, rep.Result.Sample.Digest, "cycle1")
		cycleRequireNoPending(t, acc, tracker, "cycle1")
		cycleRequireOnlineTags(t, "cycle1", []string{"cap-in"}, []string{"direct"}, []string{row.Name})
		if reports.count() != 1 || reports.last(t).Err != nil || atomic.LoadInt32(&releases) != 1 {
			t.Fatalf("cycle1 reports=%d releases=%d", reports.count(), atomic.LoadInt32(&releases))
		}

		// Cycle 2: settlement failure is reported and never falls back; the
		// pending batch survives for retry exactly once.
		pendingAUp, pendingADown := jobInjectTraffic(t, tracker, idx, 1, row.Name)
		failSentinel := errors.New("injected job cycle after-apply failure")
		prevApplyHook := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevApplyHook })
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return failSentinel }
		failed := job.Run(optsHistory)
		trafficAccountingAfterApplyHook = prevApplyHook
		if !errors.Is(failed.Err, failSentinel) || failed.Result.Succeeded || failed.Result.OnlineUpdated || !failed.Result.Sampled {
			t.Fatalf("failed cycle report = %+v", failed)
		}
		if reports.count() != 2 || !errors.Is(reports.last(t).Err, failSentinel) || atomic.LoadInt32(&releases) != 2 {
			t.Fatalf("failed cycle reports=%d lastErr=%v releases=%d", reports.count(), reports.last(t).Err, atomic.LoadInt32(&releases))
		}
		cycleRequireUsage(t, db, row.Id, wantUsageUp, wantUsageDown, "failed cycle no usage")
		cycleRequireHistory(t, db, row.Name, wantHistoryUp, wantHistoryDown, "failed cycle no history")
		cycleRequireOnlineTags(t, "failed cycle keeps previous online projection", []string{"cap-in"}, []string{"direct"}, []string{row.Name})
		if _, ok := tracker.PendingTrafficBatch(); !ok {
			t.Fatal("failed cycle lost tracker pending batch")
		}

		newBUp, newBDown := jobInjectTraffic(t, tracker, idx, 2, row.Name)
		recovered := job.Run(optsHistory)
		if recovered.Err != nil || !recovered.Result.Succeeded || !recovered.Result.Sampled || !recovered.Result.OnlineUpdated || len(recovered.Result.Settlements) != 2 {
			t.Fatalf("recovery report = %+v", recovered)
		}
		wantUsageUp += pendingAUp + newBUp
		wantUsageDown += pendingADown + newBDown
		wantHistoryUp += pendingAUp + newBUp
		wantHistoryDown += pendingADown + newBDown
		cycleRequireUsage(t, db, row.Id, wantUsageUp, wantUsageDown, "recovery")
		cycleRequireHistory(t, db, row.Name, wantHistoryUp, wantHistoryDown, "recovery")
		cycleRequireCheckpoint(t, db, recovered.Result.Sample.Instance, recovered.Result.Sample.BatchID, recovered.Result.Sample.Digest, "recovery")
		cycleRequireNoPending(t, acc, tracker, "recovery")
		cycleRequireOnlineTags(t, "recovery", []string{"cap-in"}, []string{"direct"}, []string{row.Name})

		// Cycle 3: committed transaction then lost confirmation/reporting.
		lossUp, lossDown := jobInjectTraffic(t, tracker, idx, 3, row.Name)
		wantUsageUp += lossUp
		wantUsageDown += lossDown
		wantHistoryUp += lossUp
		wantHistoryDown += lossDown
		lossSentinel := errors.New("injected job post-commit report loss")
		prevCommitHook := trafficAccountingAfterCommitHook
		t.Cleanup(func() { trafficAccountingAfterCommitHook = prevCommitHook })
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return lossSentinel }
		lost := job.Run(optsHistory)
		trafficAccountingAfterCommitHook = prevCommitHook
		if !errors.Is(lost.Err, lossSentinel) || lost.Result.Succeeded || lost.Result.OnlineUpdated || !lost.Result.Sampled {
			t.Fatalf("post-commit loss report = %+v", lost)
		}
		if reports.count() != 4 || !errors.Is(reports.last(t).Err, lossSentinel) {
			t.Fatalf("post-commit loss reports=%d lastErr=%v", reports.count(), reports.last(t).Err)
		}
		cycleRequireUsage(t, db, row.Id, wantUsageUp, wantUsageDown, "post-commit loss committed once")
		cycleRequireHistory(t, db, row.Name, wantHistoryUp, wantHistoryDown, "post-commit loss committed once")
		cycleRequireOnlineTags(t, "failed post-commit keeps previous online", []string{"cap-in"}, []string{"direct"}, []string{row.Name})
		if _, ok := tracker.PendingTrafficBatch(); !ok {
			t.Fatal("post-commit loss dropped tracker pending before ACK")
		}

		retry := job.Run(optsHistory)
		if retry.Err != nil || !retry.Result.Succeeded || !retry.Result.Sampled || !retry.Result.OnlineUpdated {
			t.Fatalf("post-commit retry report = %+v", retry)
		}
		if len(retry.Result.Settlements) != 2 || !retry.Result.Settlements[0].AlreadyCommitted {
			t.Fatalf("post-commit retry settlements = %+v, want already-committed recovery plus empty tail", retry.Result.Settlements)
		}
		cycleRequireUsage(t, db, row.Id, wantUsageUp, wantUsageDown, "post-commit retry no double count")
		cycleRequireHistory(t, db, row.Name, wantHistoryUp, wantHistoryDown, "post-commit retry no double count")
		cycleRequireNoPending(t, acc, tracker, "post-commit retry")
		cycleRequireOnlineTags(t, "post-commit retry recovered active batch", []string{"cap-in"}, []string{"direct"}, []string{row.Name})

		// Repeat with no new traffic: one empty tail advances the checkpoint
		// without recounting bytes and clears traffic-active labels once.
		empty := job.Run(optsHistory)
		if empty.Err != nil || !empty.Result.Succeeded || !empty.Result.Sampled || !empty.Result.OnlineUpdated || len(empty.Result.Settlements) != 1 || empty.Result.Settlements[0].HistoryRows != 0 {
			t.Fatalf("empty repeat report = %+v", empty)
		}
		cycleRequireUsage(t, db, row.Id, wantUsageUp, wantUsageDown, "empty repeat")
		cycleRequireHistory(t, db, row.Name, wantHistoryUp, wantHistoryDown, "empty repeat")
		cycleRequireNoPending(t, acc, tracker, "empty repeat")
		cycleRequireOnlineTags(t, "empty repeat", nil, nil, nil)

		// Cycle 4: real history switch off still settles usage and tags.
		noHistUp, noHistDown := jobInjectTraffic(t, tracker, idx, 4, row.Name)
		wantUsageUp += noHistUp
		wantUsageDown += noHistDown
		noHistory := job.Run(optsNoHistory)
		if noHistory.Err != nil || !noHistory.Result.Succeeded || !noHistory.Result.Sampled || !noHistory.Result.OnlineUpdated || len(noHistory.Result.Settlements) != 1 {
			t.Fatalf("history-disabled report = %+v", noHistory)
		}
		if noHistory.Result.Settlements[0].EnableTraffic || noHistory.Result.Settlements[0].HistoryRows != 0 {
			t.Fatalf("history-disabled settlement = %+v", noHistory.Result.Settlements[0])
		}
		cycleRequireUsage(t, db, row.Id, wantUsageUp, wantUsageDown, "history disabled")
		cycleRequireHistory(t, db, row.Name, wantHistoryUp, wantHistoryDown, "history disabled")
		cycleRequireCheckpoint(t, db, noHistory.Result.Sample.Instance, noHistory.Result.Sample.BatchID, noHistory.Result.Sample.Digest, "history disabled")
		cycleRequireNoPending(t, acc, tracker, "history disabled")
		cycleRequireOnlineTags(t, "history disabled", []string{"cap-in"}, []string{"direct"}, []string{row.Name})

		if reports.count() != 7 || atomic.LoadInt32(&releases) != 7 || lifecycle.calls() != 7 {
			t.Fatalf("final reports=%d releases=%d acquires=%d, want 7 each", reports.count(), atomic.LoadInt32(&releases), lifecycle.calls())
		}
		t.Logf("TRAFFIC_CYCLE_JOB_CONSERVATION usage=%d/%d history=%d/%d cycles=7 releases=%d", wantUsageUp, wantUsageDown, wantHistoryUp, wantHistoryDown, atomic.LoadInt32(&releases))
	})
}

func TestTrafficCycleJobLifecycleRefusalSwitchAndBlockedLedgerBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		db := setupTrafficAccountingDB(t)
		row := model.Client{Name: "job-refusal", Enable: true}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := jobRunningTracker(t)
		idx := int(row.Id) - 1
		jobInjectTraffic(t, tracker, idx, 0, row.Name)

		var drained int32
		prevDrainHook := afterStatsDrainHook
		t.Cleanup(func() { afterStatsDrainHook = prevDrainHook })
		afterStatsDrainHook = func() { atomic.AddInt32(&drained, 1) }

		var releases int32
		lifecycle := &testTrafficCycleLifecycle{}
		reports := &testCycleReports{}
		job, err := NewTrafficCycleJob(acc, lifecycle, reports.report)
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}

		assertRefused := func(label string, wantRelease int32, wantAcquire int) {
			t.Helper()
			rep := job.Run(opts)
			if !errors.Is(rep.Err, ErrTrafficCycleLifecycleUnproven) || rep.Result.Succeeded || rep.Result.Sampled {
				t.Fatalf("%s report = %+v", label, rep)
			}
			if atomic.LoadInt32(&releases) != wantRelease || lifecycle.calls() != wantAcquire {
				t.Fatalf("%s releases=%d acquires=%d, want %d/%d", label, atomic.LoadInt32(&releases), lifecycle.calls(), wantRelease, wantAcquire)
			}
			if reports.last(t).Err == nil || !errors.Is(reports.last(t).Err, ErrTrafficCycleLifecycleUnproven) {
				t.Fatalf("%s last report err = %v", label, reports.last(t).Err)
			}
			if tracker.TrafficBatchMode() || atomic.LoadInt32(&drained) != 0 {
				t.Fatalf("%s tracker batchMode=%v drained=%d, want untouched legacy tracker", label, tracker.TrafficBatchMode(), atomic.LoadInt32(&drained))
			}
			cycleRequireUsage(t, db, row.Id, 0, 0, label)
			cycleRequireHistory(t, db, row.Name, 0, 0, label)
			if spoolEntryCount(t, acc) != 0 {
				t.Fatalf("%s wrote spool entries=%d", label, spoolEntryCount(t, acc))
			}
		}

		// Lifecycle cannot prove current generation (e.g. switch in progress).
		lifecycle.setError(fmt.Errorf("%w: core switch barrier active", ErrTrafficCycleLifecycleUnproven))
		assertRefused("switch unproven", 0, 1)
		// Returned nil tracker or nil database is a partial unproven target.
		lifecycle.setError(nil)
		lifecycle.target = TrafficCycleJobTarget{Tracker: nil, DB: db, Release: func() { atomic.AddInt32(&releases, 1) }}
		assertRefused("nil tracker", 1, 2)
		lifecycle.target = TrafficCycleJobTarget{Tracker: tracker, DB: nil, Release: func() { atomic.AddInt32(&releases, 1) }}
		assertRefused("nil database", 2, 3)

		// A generation switch after a valid target must also refuse and must
		// not consume the new tracker through any global lookup.
		newTracker := core.NewSessionTracker()
		jobInjectTraffic(t, newTracker, idx, 0, row.Name)
		lifecycle.setError(fmt.Errorf("%w: generation changed before acquisition", ErrTrafficCycleLifecycleUnproven))
		rep := job.Run(opts)
		if !errors.Is(rep.Err, ErrTrafficCycleLifecycleUnproven) || newTracker.TrafficBatchMode() || tracker.TrafficBatchMode() {
			t.Fatalf("generation switch report = %+v oldBatch=%v newBatch=%v", rep, tracker.TrafficBatchMode(), newTracker.TrafficBatchMode())
		}
		if atomic.LoadInt32(&drained) != 0 {
			t.Fatalf("generation switch fell back to legacy drain count=%d", drained)
		}
		// New tracker legacy traffic is still present (not consumed).
		if stats := newTracker.GetStats(); len(*stats) == 0 {
			t.Fatal("generation switch consumed new tracker legacy stats")
		}

		// A persistent reconciliation block refuses before sampling and reports.
		// Need an unblocked current tracker for this check: use a fresh tracker.
		blockedTracker := core.NewSessionTracker()
		jobInjectTraffic(t, blockedTracker, idx, 0, row.Name)
		release, err := acc.spool.lock()
		if err != nil {
			t.Fatal(err)
		}
		ledger, err := acc.spool.loadLedger()
		if err != nil {
			release()
			t.Fatal(err)
		}
		ledger.BlockedReason = "synthetic reconciliation block"
		ledger.BlockedInstance = "synthetic"
		ledger.BlockedBatchID = 1
		ledger.BlockedAt = 1
		err = acc.spool.saveLedger(ledger)
		release()
		if err != nil {
			t.Fatal(err)
		}
		lifecycle.target = TrafficCycleJobTarget{Tracker: blockedTracker, DB: db, Release: func() { atomic.AddInt32(&releases, 1) }}
		lifecycle.setError(nil)
		rep = job.Run(opts)
		if !errors.Is(rep.Err, ErrTrafficNeedsReconciliation) || rep.Result.Succeeded || rep.Result.Sampled {
			t.Fatalf("blocked ledger report = %+v", rep)
		}
		if reports.last(t).Err == nil || !errors.Is(reports.last(t).Err, ErrTrafficNeedsReconciliation) {
			t.Fatalf("blocked ledger reporter err = %v", reports.last(t).Err)
		}
		if blockedTracker.TrafficBatchMode() || atomic.LoadInt32(&drained) != 0 {
			t.Fatalf("blocked ledger batchMode=%v drained=%d", blockedTracker.TrafficBatchMode(), atomic.LoadInt32(&drained))
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "blocked ledger")
		cycleRequireHistory(t, db, row.Name, 0, 0, "blocked ledger")
		if spoolEntryCount(t, acc) != 0 {
			t.Fatalf("blocked ledger spool entries=%d, want 0", spoolEntryCount(t, acc))
		}
		if atomic.LoadInt32(&releases) != 3 {
			t.Fatalf("blocked ledger release count=%d, want 3", releases)
		}
		t.Logf("TRAFFIC_CYCLE_JOB_REFUSAL switch_unproven=true nil_tracker=true nil_db=true generation_untouched=true blocked_ledger=true reported=%d", reports.count())
	})
}

func TestTrafficCycleJobDBUnavailableReportsNoFallbackBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		row := model.Client{Name: "job-dbdown", Enable: true}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		tracker := core.NewSessionTracker()
		jobInjectTraffic(t, tracker, int(row.Id)-1, 0, row.Name)
		var releases int32
		lifecycle := &testTrafficCycleLifecycle{target: TrafficCycleJobTarget{
			Tracker: tracker,
			DB:      db,
			Release: func() { atomic.AddInt32(&releases, 1) },
		}}
		reports := &testCycleReports{}
		job, err := NewTrafficCycleJob(acc, lifecycle, reports.report)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		lifecycle.target.DB = db.WithContext(ctx)
		rep := job.Run(TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60})
		if !errors.Is(rep.Err, context.Canceled) || rep.Result.Succeeded || tracker.TrafficBatchMode() {
			t.Fatalf("canceled db report = %+v batchMode=%v", rep, tracker.TrafficBatchMode())
		}
		if reports.last(t).Err == nil || !errors.Is(reports.last(t).Err, context.Canceled) || atomic.LoadInt32(&releases) != 1 {
			t.Fatalf("canceled db reporter err=%v releases=%d", reports.last(t).Err, releases)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "canceled db")
		if spoolEntryCount(t, acc) != 0 {
			t.Fatalf("canceled db spool entries=%d", spoolEntryCount(t, acc))
		}

		// Closed database handle: fail, report, release, never fall back.
		lifecycle.target.DB = db
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		closedRep := job.Run(TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60})
		if closedRep.Err == nil || closedRep.Result.Succeeded || reports.last(t).Err == nil || atomic.LoadInt32(&releases) != 2 {
			t.Fatalf("closed db report=%+v lastErr=%v releases=%d", closedRep, reports.last(t).Err, releases)
		}
		// The explicit tracker was attempted once (no silent legacy fallback),
		// but no completed cycle was reported.
		if !strings.Contains(closedRep.Err.Error(), "sql: database is closed") && !errors.Is(closedRep.Err, ErrTrafficDatabaseUnavailable) {
			t.Fatalf("closed db error = %v, want database unavailable/closed", closedRep.Err)
		}
		t.Logf("TRAFFIC_CYCLE_JOB_DB_UNAVAILABLE canceled_reported=true closed_reported=true no_success=true releases=%d", atomic.LoadInt32(&releases))
	})
}

func TestTrafficCycleJobInvalidConfiguration(t *testing.T) {
	reporter := func(TrafficCycleJobReport) {}
	if _, err := NewTrafficCycleJob(nil, &testTrafficCycleLifecycle{}, reporter); !errors.Is(err, ErrTrafficCycleJobInvalid) {
		t.Fatalf("nil accounting err = %v", err)
	}
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTrafficCycleJob(acc, nil, reporter); !errors.Is(err, ErrTrafficCycleJobInvalid) {
		t.Fatalf("nil lifecycle err = %v", err)
	}
	if _, err := NewTrafficCycleJob(acc, &testTrafficCycleLifecycle{}, nil); !errors.Is(err, ErrTrafficCycleJobInvalid) {
		t.Fatalf("nil reporter err = %v", err)
	}
	var nilJob *TrafficCycleJob
	rep := nilJob.Run(TrafficAccountingSampleOptions{})
	if !errors.Is(rep.Err, ErrTrafficCycleJobInvalid) {
		t.Fatalf("nil job report = %+v", rep)
	}
}
