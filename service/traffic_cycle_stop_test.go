package service

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"

	singbufio "github.com/sagernet/sing/common/bufio"
)

func TestTrafficCycleStopSettlesResidualOnceAndRetriesAfterFailureBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c301"
		const name = "stop-vless-tcp"
		db, _, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance

		// Cycle A is durably settled through the existing periodic entry.
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		cycleA, err := acc.RunTrafficCycle(tracker, db, opts)
		if err != nil || !cycleA.Succeeded || len(cycleA.Settlements) != 1 {
			t.Fatalf("cycle A = %+v err=%v", cycleA, err)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "cycle A")
		cycleRequireHistory(t, db, name, 3, 4, "cycle A")
		cycleRequireNoPending(t, acc, tracker, "cycle A")

		// Residual B arrives after the cycle cut and must be settled once by
		// the explicit stop path.
		conn.exchange(t, "b1")
		cycleWaitTrackerUserBytes(t, tracker, name, 6, 8)
		finalSetOnlineSentinel()

		failSentinel := errors.New("injected stop final settlement failure")
		prevApply := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevApply })
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return failSentinel }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		failed, failErr := lifecycle.StopCoreAndSettle(ctx, acc, opts)
		cancel()
		trafficAccountingAfterApplyHook = prevApply
		if !errors.Is(failErr, failSentinel) || !failed.Stopped || failed.Succeeded || failed.Instance != oldInstance {
			t.Fatalf("failed stop settlement = %+v err=%v", failed, failErr)
		}
		if failed.Final.Succeeded || !failed.Final.Sampled || failed.Final.Sample.Instance != oldInstance || len(failed.Final.Settlements) != 0 {
			t.Fatalf("failed final result = %+v", failed.Final)
		}
		if corePtr.GetInstance() != nil || corePtr.IsRunning() {
			t.Fatal("real stop did not detach old core after settlement failure")
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "failed final rollback")
		cycleRequireHistory(t, db, name, 3, 4, "failed final rollback")
		finalRequireOnlineSentinel(t, "failed final settlement")
		pendingBefore, ok := tracker.PendingTrafficBatch()
		if !ok || pendingBefore.ID != failed.Final.Sample.BatchID {
			t.Fatalf("failed final pending=%+v ok=%v sample=%+v", pendingBefore, ok, failed.Final.Sample)
		}
		lifecycleRequireLockFree(t, "after failed final settlement")

		// A different accounting ledger cannot decide the retained old pending
		// tracker; it must be refused without touching either ledger.
		otherAcc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		wrongLedgerCtx, wrongLedgerCancel := context.WithTimeout(context.Background(), 5*time.Second)
		wrongLedger, wrongLedgerErr := lifecycle.StopCoreAndSettle(wrongLedgerCtx, otherAcc, opts)
		wrongLedgerCancel()
		if !errors.Is(wrongLedgerErr, ErrTrafficCycleLifecycleUnproven) || wrongLedger.Succeeded || !wrongLedger.Stopped {
			t.Fatalf("wrong ledger result=%+v err=%v", wrongLedger, wrongLedgerErr)
		}
		if entries := spoolEntryCount(t, otherAcc); entries != 0 {
			t.Fatalf("wrong ledger wrote spool entries=%d", entries)
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != pendingBefore.ID {
			t.Fatalf("wrong ledger touched old pending: %+v ok=%v", pending, ok)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "wrong ledger refusal")
		lifecycleRequireLockFree(t, "after wrong ledger refusal")

		// Actual cross-instance start and another lifecycle adapter cannot
		// start a new generation or bypass the original holder while pending.
		if err := (&ConfigService{}).StartCore(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("StartCore new generation err=%v, want blocked", err)
		}
		if corePtr.IsRunning() || corePtr.GetInstance() != nil {
			t.Fatal("blocked StartCore created a new core generation")
		}
		if _, err := lifecycle.AcquireTrafficCycleTarget(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("new cycle acquisition while stop pending err=%v", err)
		}
		lifecycleRequireLockFree(t, "after pending stop cycle refusal")
		otherLifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		otherCtx, otherCancel := context.WithTimeout(context.Background(), 5*time.Second)
		otherResult, otherErr := otherLifecycle.StopCoreAndSettle(otherCtx, acc, opts)
		otherCancel()
		if !errors.Is(otherErr, ErrTrafficCycleLifecycleUnproven) || otherResult.Succeeded {
			t.Fatalf("other holder bypass result=%+v err=%v", otherResult, otherErr)
		}
		if _, err := otherLifecycle.AcquireTrafficCycleTarget(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("other adapter Acquire while pending err=%v", err)
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != pendingBefore.ID {
			t.Fatalf("other holder changed old pending: %+v ok=%v", pending, ok)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "cross-instance refusal")
		lifecycleRequireLockFree(t, "after cross-instance refusal")

		// Same old tracker/ledger/target retry after real stop succeeds once.
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, retryErr := lifecycle.StopCoreAndSettle(retryCtx, acc, opts)
		retryCancel()
		if retryErr != nil || !retried.Stopped || !retried.Succeeded || retried.Instance != oldInstance {
			t.Fatalf("retried stop settlement = %+v err=%v", retried, retryErr)
		}
		if !retried.Final.Succeeded || !retried.Final.Sampled || retried.Final.Sample.Instance != oldInstance || len(retried.Final.Settlements) != 2 {
			t.Fatalf("retried final result = %+v", retried.Final)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "retried residual B once")
		cycleRequireHistory(t, db, name, 6, 8, "retried residual B once")
		cycleRequireCheckpoint(t, db, oldInstance, retried.Final.Sample.BatchID, retried.Final.Sample.Digest, "retried residual B")
		cycleRequireNoPending(t, acc, tracker, "retried residual B")
		finalRequireOnlineSentinel(t, "retried final settlement keeps online sentinel")
		lifecycleRequireLockFree(t, "after retried final settlement")

		// Successful settlement clears the shared marker, so the normal start
		// path works again and starts a fresh generation from the same DB.
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore after successful settlement: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil || corePtr.GetInstance().SessionTracker() == tracker {
			t.Fatal("StartCore after settlement did not create a fresh running generation")
		}
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("StopCore after settlement restart: %v", err)
		}

		// A repeated call after success must not write or count again.
		repeatCtx, repeatCancel := context.WithTimeout(context.Background(), 5*time.Second)
		repeated, repeatErr := lifecycle.StopCoreAndSettle(repeatCtx, acc, opts)
		repeatCancel()
		if !errors.Is(repeatErr, ErrTrafficCycleLifecycleUnproven) || repeated.Succeeded {
			t.Fatalf("repeat after success = %+v err=%v", repeated, repeatErr)
		}
		cycleRequireUsage(t, db, row.Id, 6, 8, "repeat after success")
		cycleRequireHistory(t, db, name, 6, 8, "repeat after success")
		if entries := spoolEntryCount(t, acc); entries != 0 {
			t.Fatalf("repeat after success left spool entries=%d", entries)
		}
		lifecycleRequireLockFree(t, "after repeat refusal")
		t.Logf("STOP_SETTLE_RESIDUAL_ONCE old_instance=%s cycleA=%d finalMain=%d finalRetry=%d usage=6/8 history=6/8 online_sentinel=true", oldInstance, cycleA.Sample.BatchID, failed.Final.Sample.BatchID, retried.Final.Sample.BatchID)
	})
}

func TestTrafficCycleStopRefusesSwappedTargetAndDoesNotWriteBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c302"
		const name = "stop-target"
		db, _, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		finalSetOnlineSentinel()

		sentinel := errors.New("injected stop failure before target swap")
		prevApply := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevApply })
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return sentinel }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		failed, failErr := lifecycle.StopCoreAndSettle(ctx, acc, opts)
		cancel()
		trafficAccountingAfterApplyHook = prevApply
		if !errors.Is(failErr, sentinel) || !failed.Stopped || failed.Succeeded {
			t.Fatalf("pre-swap failed result=%+v err=%v", failed, failErr)
		}
		if _, ok := tracker.PendingTrafficBatch(); !ok {
			t.Fatal("pre-swap failed stop lost old tracker pending")
		}
		if entries := spoolEntryCount(t, acc); entries != 1 {
			t.Fatalf("pre-swap spool entries=%d, want 1", entries)
		}

		// Switch the process-global target to another real 21-table database.
		otherDB := cycleOpenOtherDatabase(t)
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		swapped, swappedErr := lifecycle.StopCoreAndSettle(retryCtx, acc, opts)
		retryCancel()
		if !errors.Is(swappedErr, ErrTrafficTargetMismatch) || swapped.Succeeded {
			t.Fatalf("swapped target result=%+v err=%v, want ErrTrafficTargetMismatch", swapped, swappedErr)
		}
		if swapped.Stopped != true || swapped.Instance != failed.Instance || len(swapped.Final.Settlements) != 0 || swapped.Final.Succeeded {
			t.Fatalf("swapped target result mutated settlement: %+v", swapped)
		}
		finalRequireDBEmpty(t, otherDB, "swapped target must not be written")
		cycleRequireUsage(t, db, row.Id, 0, 0, "old target untouched after swap refusal")
		cycleRequireHistory(t, db, name, 0, 0, "old target untouched after swap refusal")
		if entries := spoolEntryCount(t, acc); entries != 1 {
			t.Fatalf("swapped refusal spool entries=%d, want 1 retained", entries)
		}
		if _, ok := tracker.PendingTrafficBatch(); !ok {
			t.Fatal("swapped refusal lost old tracker pending")
		}
		finalRequireOnlineSentinel(t, "swapped target refusal")
		lifecycleRequireLockFree(t, "after swapped target refusal")
		t.Logf("STOP_SETTLE_SWAPPED_TARGET refused=true new_target_written=false old_pending_retained=true")
	})
}

func TestTrafficCycleStopUnconfirmedStopFailureBlocksRetryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c303"
		const name = "stop-unconfirmed"
		db, _, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		oldInstance := tracker.UserRuntimeSnapshot(nil).Instance
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		finalSetOnlineSentinel()

		stopSentinel := errors.New("injected stopCoreLocked failure after real detach")
		prevHook := trafficCycleStopCoreCallHook
		t.Cleanup(func() { trafficCycleStopCoreCallHook = prevHook })
		trafficCycleStopCoreCallHook = func() error {
			if err := (&ConfigService{}).stopCoreLocked(); err != nil {
				return err
			}
			return stopSentinel
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		failed, failErr := lifecycle.StopCoreAndSettle(ctx, acc, opts)
		cancel()
		trafficCycleStopCoreCallHook = prevHook
		if !errors.Is(failErr, ErrTrafficCycleLifecycleUnproven) || !errors.Is(failErr, stopSentinel) || failed.Stopped || failed.Succeeded || failed.Instance != oldInstance {
			t.Fatalf("unconfirmed stop result=%+v err=%v", failed, failErr)
		}
		if corePtr.GetInstance() != nil || corePtr.IsRunning() {
			t.Fatal("injected stop path did not perform real detach")
		}
		if !tracker.TrafficDrainStatus().Sealed || tracker.TrafficBatchMode() {
			t.Fatalf("unconfirmed stop tracker status sealed=%v batchMode=%v", tracker.TrafficDrainStatus().Sealed, tracker.TrafficBatchMode())
		}
		if pending, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatalf("unconfirmed stop unexpectedly sampled pending=%+v", pending)
		}
		if entries := spoolEntryCount(t, acc); entries != 0 {
			t.Fatalf("unconfirmed stop wrote spool entries=%d", entries)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "unconfirmed stop")
		cycleRequireHistory(t, db, name, 0, 0, "unconfirmed stop")
		finalRequireOnlineSentinel(t, "unconfirmed stop")
		lifecycleRequireLockFree(t, "after unconfirmed stop")

		// Retry cannot infer stop success or settle the old tracker.
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		retried, retryErr := lifecycle.StopCoreAndSettle(retryCtx, acc, opts)
		retryCancel()
		if !errors.Is(retryErr, ErrTrafficCycleLifecycleUnproven) || !errors.Is(retryErr, stopSentinel) || retried.Stopped || retried.Succeeded {
			t.Fatalf("unconfirmed retry result=%+v err=%v", retried, retryErr)
		}
		if tracker.TrafficBatchMode() || spoolEntryCount(t, acc) != 0 {
			t.Fatalf("unconfirmed retry consumed tracker/spool: batchMode=%v entries=%d", tracker.TrafficBatchMode(), spoolEntryCount(t, acc))
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "unconfirmed retry")
		cycleRequireHistory(t, db, name, 0, 0, "unconfirmed retry")
		finalRequireOnlineSentinel(t, "unconfirmed retry")
		lifecycleRequireLockFree(t, "after unconfirmed retry refusal")
		t.Logf("STOP_SETTLE_STOP_UNCONFIRMED failed_without_settlement=true retry_blocked=true db_untouched=true")
	})
}

func TestTrafficCycleStopRefusesUnhandedTimeoutBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		_, _, _ = setupProductionApplyCore(t, nil)
		tracker := corePtr.GetInstance().SessionTracker()
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		client, server := net.Pipe()
		t.Cleanup(func() {
			_ = client.Close()
			_ = server.Close()
		})
		tracked := tracker.RoutedConnection(finalStandaloneCtx(), server, finalTCPMetadata(), nil, nil)
		t.Cleanup(func() { _ = tracked.Close() })
		finalSetOnlineSentinel()

		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		res, err := lifecycle.StopCoreAndSettle(ctx, acc, opts)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || !res.Stopped || res.Succeeded || res.Final.Succeeded {
			t.Fatalf("unhanded stop settlement result=%+v err=%v", res, err)
		}
		if !res.Final.Drain.Sealed || res.Final.Drain.Unhanded != 1 || res.Final.Drain.InFlightTCP != 0 {
			t.Fatalf("unhanded drain status=%+v", res.Final.Drain)
		}
		if corePtr.GetInstance() != nil || corePtr.IsRunning() {
			t.Fatal("unhanded stop left core attached")
		}
		if tracker.TrafficBatchMode() || spoolEntryCount(t, acc) != 0 {
			t.Fatalf("unhanded timeout consumed tracker/spool: batchMode=%v entries=%d", tracker.TrafficBatchMode(), spoolEntryCount(t, acc))
		}
		if pending, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatalf("unhanded timeout sampled pending=%+v", pending)
		}
		finalRequireOnlineSentinel(t, "unhanded timeout")
		lifecycleRequireLockFree(t, "after unhanded timeout")
		t.Logf("STOP_SETTLE_UNHANDED_TIMEOUT stopped=true succeeded=false unhanded=1 no_consumption=true")
	})
}

func TestTrafficCycleStopRefusesUDPUnprovableBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		_, _, _ = setupProductionApplyCore(t, nil)
		tracker := corePtr.GetInstance().SessionTracker()
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen packet: %v", err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		tracked := tracker.RoutedPacketConnection(finalStandaloneCtx(), singbufio.NewPacketConn(raw), finalUDPMetadata(), nil, nil)
		if err := tracked.Close(); err != nil {
			t.Fatalf("close packet tracked: %v", err)
		}
		finalSetOnlineSentinel()

		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res, err := lifecycle.StopCoreAndSettle(ctx, acc, opts)
		cancel()
		if !errors.Is(err, core.ErrTrafficDrainPacketUnsupported) || !res.Stopped || res.Succeeded || res.Final.Succeeded {
			t.Fatalf("udp stop settlement result=%+v err=%v", res, err)
		}
		if !res.Final.Drain.Sealed || res.Final.Drain.PacketUnsupported != 1 {
			t.Fatalf("udp drain status=%+v", res.Final.Drain)
		}
		if corePtr.GetInstance() != nil || corePtr.IsRunning() {
			t.Fatal("udp stop left core attached")
		}
		if tracker.TrafficBatchMode() || spoolEntryCount(t, acc) != 0 {
			t.Fatalf("udp stop consumed tracker/spool: batchMode=%v entries=%d", tracker.TrafficBatchMode(), spoolEntryCount(t, acc))
		}
		finalRequireOnlineSentinel(t, "udp unprovable")
		lifecycleRequireLockFree(t, "after udp unprovable")
		t.Logf("STOP_SETTLE_UDP_UNPROVABLE stopped=true succeeded=false packet_unsupported=1 no_consumption=true")
	})
}

func TestTrafficCycleStopRejectsUnboundedContextBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, _, _ = setupProductionApplyCore(t, nil)
		tracker := corePtr.GetInstance().SessionTracker()
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		for _, tc := range []struct {
			name string
			ctx  context.Context
		}{
			{name: "nil_context", ctx: nil},
			{name: "unbounded_context", ctx: context.Background()},
		} {
			res, err := lifecycle.StopCoreAndSettle(tc.ctx, acc, opts)
			if err == nil || res.Succeeded || res.Stopped || res.Final.Succeeded {
				t.Fatalf("%s result=%+v err=%v, want rejection", tc.name, res, err)
			}
			if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
				t.Fatalf("%s stopped core unexpectedly", tc.name)
			}
			if tracker.TrafficDrainStatus().Sealed {
				t.Fatalf("%s sealed tracker unexpectedly", tc.name)
			}
			lifecycleRequireLockFree(t, tc.name)
		}
		t.Logf("STOP_SETTLE_UNBOUNDED_REJECTED nil=true background=true core_kept=true unsealed=true")
	})
}

func TestTrafficCycleStopOldCallbackRefusesSimulatedNewGenerationBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c304"
		const name = "stop-sim-newgen"
		db, _, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		finalSetOnlineSentinel()

		sentinel := errors.New("injected old stop final failure")
		prevApply := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevApply })
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return sentinel }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		failed, failErr := lifecycle.StopCoreAndSettle(ctx, acc, opts)
		cancel()
		trafficAccountingAfterApplyHook = prevApply
		if !errors.Is(failErr, sentinel) || !failed.Stopped || failed.Succeeded {
			t.Fatalf("failed old stop result=%+v err=%v", failed, failErr)
		}
		pendingBefore, ok := tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("failed old stop lost old pending")
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "failed old stop")
		cycleRequireHistory(t, db, name, 0, 0, "failed old stop")

		// Isolated simulation of a new generation that already appeared by
		// bypassing ConfigService.StartCore. The old callback must refuse
		// without stopping/touching/charging the new tracker.
		if err := corePtr.Start([]byte(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`)); err != nil {
			t.Fatalf("simulate direct new generation: %v", err)
		}
		newTracker := corePtr.GetInstance().SessionTracker()
		if newTracker == nil || newTracker == tracker {
			t.Fatal("direct simulated start did not produce a distinct new tracker")
		}
		retryCtx, retryCancel := context.WithTimeout(context.Background(), 5*time.Second)
		refused, refusedErr := lifecycle.StopCoreAndSettle(retryCtx, acc, opts)
		retryCancel()
		if !errors.Is(refusedErr, ErrTrafficCycleLifecycleUnproven) || !refused.Stopped || refused.Succeeded {
			t.Fatalf("old callback with new gen result=%+v err=%v", refused, refusedErr)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil || corePtr.GetInstance().SessionTracker() != newTracker {
			t.Fatal("old callback stopped or replaced simulated new generation")
		}
		if newTracker.TrafficDrainStatus().Sealed || newTracker.TrafficBatchMode() {
			t.Fatalf("old callback sealed/consumed new tracker: drain=%+v batchMode=%v", newTracker.TrafficDrainStatus(), newTracker.TrafficBatchMode())
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != pendingBefore.ID {
			t.Fatalf("old callback changed old pending: %+v ok=%v", pending, ok)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "simulated new gen refusal")
		finalRequireOnlineSentinel(t, "simulated new gen refusal")
		lifecycleRequireLockFree(t, "after simulated new gen refusal")

		// Remove the simulated generation, then the original holder can retry
		// same target/ledger and clear the marker via real settlement.
		if err := corePtr.Stop(); err != nil {
			t.Fatalf("stop simulated new generation: %v", err)
		}
		okCtx, okCancel := context.WithTimeout(context.Background(), 5*time.Second)
		settled, settledErr := lifecycle.StopCoreAndSettle(okCtx, acc, opts)
		okCancel()
		if settledErr != nil || !settled.Stopped || !settled.Succeeded {
			t.Fatalf("old holder retry result=%+v err=%v", settled, settledErr)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "old holder retry")
		cycleRequireHistory(t, db, name, 3, 4, "old holder retry")
		cycleRequireNoPending(t, acc, tracker, "old holder retry")
		finalRequireOnlineSentinel(t, "old holder retry")
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore after old holder cleared marker: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("StartCore after cleared marker did not run")
		}
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("StopCore cleanup: %v", err)
		}
		lifecycleRequireLockFree(t, "after simulated new gen recovery")
		t.Logf("STOP_SETTLE_OLD_CALLBACK_NEWGEN new_running_preserved=true old_pending_retained=true retry_usage=3/4 marker_cleared=true")
	})
}

func TestTrafficCycleStopBlocksStartRestartAndApplyEntriesBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		restoreOnline := cyclePreserveOnlineProjection(t)
		defer restoreOnline()
		publishOnlineResources(&onlines{})

		const uuid = "f6c2f6c2-06c2-406c-806c-06060606c305"
		const name = "stop-block-entries"
		db, _, _, tracker, conn, row := finalFixture(t, false, name, uuid)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		lifecycle, err := NewConfigTrafficCycleLifecycle(&ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1")
		cycleWaitTrackerUserBytes(t, tracker, name, 3, 4)
		finalSetOnlineSentinel()

		// Seed a real pending core-apply task to prove blocked publication/retry
		// neither marks it applied nor mutates its persisted state.
		baseState, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		applyVersion := baseState.Version + 1
		seeded := baseState
		seeded.Version = applyVersion
		seeded.Pending = append(append([]coreApplyTask(nil), baseState.Pending...), coreApplyTask{
			Version: applyVersion,
			Req:     CoreApplyRequest{SyncLimits: true},
		})
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		if err := saveCoreApplyStateTx(tx, seeded); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		handle := CoreApplyHandle{Version: applyVersion}

		sentinel := errors.New("injected blocked-entry final failure")
		prevApply := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevApply })
		trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return sentinel }
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		failed, failErr := lifecycle.StopCoreAndSettle(stopCtx, acc, opts)
		stopCancel()
		trafficAccountingAfterApplyHook = prevApply
		if !errors.Is(failErr, sentinel) || !failed.Stopped || failed.Succeeded {
			t.Fatalf("block setup result=%+v err=%v", failed, failErr)
		}

		// All existing start/restart paths must refuse, without starting core.
		if err := (&ConfigService{}).StartCore(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("StartCore/watchdog path err=%v", err)
		}
		lifecycleMu.Lock()
		directStartErr := (&ConfigService{}).startCoreLocked(false)
		lifecycleMu.Unlock()
		if !errors.Is(directStartErr, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("startCoreLocked direct/watchdog/import path err=%v", directStartErr)
		}
		if err := (&ConfigService{}).RestartCore(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("RestartCore err=%v", err)
		}
		if err := (&ConfigService{}).restartCoreWithConfig(nil); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("restartCoreWithConfig err=%v", err)
		}
		if err := restartCoreFromPrepared(nil); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("restartCoreFromPrepared err=%v", err)
		}
		if err := applyPendingCore(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("applyPendingCore err=%v", err)
		}
		if corePtr.IsRunning() || corePtr.GetInstance() != nil {
			t.Fatal("blocked start/restart entries started core")
		}

		// PublishCoreApply must return non-applied state and write nothing.
		published := PublishCoreApply(handle)
		if published.State == "applied" {
			t.Fatalf("blocked PublishCoreApply reported applied: %+v", published)
		}
		resultOf := CoreApplyResultOf(applyVersion)
		if resultOf.State == "applied" {
			t.Fatalf("blocked core apply state marked applied: %+v", resultOf)
		}
		retriedResult, retryErr := RetryCoreApply()
		if !errors.Is(retryErr, ErrTrafficCycleLifecycleUnproven) || retriedResult.State == "applied" {
			t.Fatalf("blocked RetryCoreApply result=%+v err=%v", retriedResult, retryErr)
		}
		afterBlockedState, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if afterBlockedState.Applied != baseState.Applied || afterBlockedState.Version != applyVersion {
			t.Fatalf("blocked apply changed applied/version: got %+v base %+v", afterBlockedState, baseState)
		}
		foundPending := false
		for _, task := range afterBlockedState.Pending {
			if task.Version == applyVersion {
				foundPending = true
				if task.Attempts != 0 || task.LastError != "" {
					t.Fatalf("blocked apply mutated pending task: %+v", task)
				}
			}
		}
		if !foundPending {
			t.Fatalf("blocked apply lost seeded pending task: %+v", afterBlockedState.Pending)
		}
		for _, outcome := range afterBlockedState.Outcomes {
			if outcome.Version == applyVersion && outcome.State == "applied" {
				t.Fatalf("blocked apply recorded applied outcome: %+v", outcome)
			}
		}
		if corePtr.IsRunning() || corePtr.GetInstance() != nil {
			t.Fatal("blocked core apply restarted core")
		}

		// SetMaintenance(false) rejects before writing maintenance=false.
		if err := (&ConfigService{}).SetMaintenance(true); err != nil {
			t.Fatalf("SetMaintenance(true) while blocked: %v", err)
		}
		if err := (&ConfigService{}).SetMaintenance(false); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("SetMaintenance(false) while blocked err=%v", err)
		}
		maintenance, err := (&SettingService{}).GetMaintenance()
		if err != nil || !maintenance {
			t.Fatalf("blocked SetMaintenance(false) wrote setting: maintenance=%v err=%v", maintenance, err)
		}
		if corePtr.IsRunning() || corePtr.GetInstance() != nil {
			t.Fatal("blocked SetMaintenance(false) started core")
		}

		// Same holder/target/ledger settlement clears the marker and normal
		// start path resumes; no state was poisoned while blocked.
		settleCtx, settleCancel := context.WithTimeout(context.Background(), 5*time.Second)
		settled, settleErr := lifecycle.StopCoreAndSettle(settleCtx, acc, opts)
		settleCancel()
		if settleErr != nil || !settled.Stopped || !settled.Succeeded {
			t.Fatalf("same holder settle result=%+v err=%v", settled, settleErr)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "blocked entries settle")
		cycleRequireHistory(t, db, name, 3, 4, "blocked entries settle")
		cycleRequireNoPending(t, acc, tracker, "blocked entries settle")
		if err := (&ConfigService{}).SetMaintenance(false); err != nil {
			t.Fatalf("SetMaintenance(false) after settlement: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("SetMaintenance(false) after settlement did not start core")
		}
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("StopCore cleanup: %v", err)
		}
		lifecycleRequireLockFree(t, "after blocked entries recovery")
		t.Logf("STOP_SETTLE_BLOCK_ENTRIES start_blocked=true watchdog_import_path_blocked=true restart_blocked=true setmaintenance_no_write=true publish_pending_not_applied=true retry_blocked_no_write=true normal_start_after_clear=true")
	})
}

func TestTrafficCycleStopDefaultStartPathsCompatibleBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		_, _, _ = setupProductionApplyCore(t, nil)
		cfg := &ConfigService{}
		if err := cfg.StopCore(); err != nil {
			t.Fatalf("default StopCore: %v", err)
		}
		if err := cfg.StartCore(); err != nil {
			t.Fatalf("default StartCore: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("default StartCore did not run without stop marker")
		}
		if err := cfg.RestartCore(); err != nil {
			t.Fatalf("default RestartCore: %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("default RestartCore did not run without stop marker")
		}
		if err := cfg.SetMaintenance(true); err != nil {
			t.Fatalf("default SetMaintenance(true): %v", err)
		}
		if err := cfg.SetMaintenance(false); err != nil {
			t.Fatalf("default SetMaintenance(false): %v", err)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
			t.Fatal("default SetMaintenance(false) did not run without stop marker")
		}
		if err := cfg.StopCore(); err != nil {
			t.Fatalf("default StopCore cleanup: %v", err)
		}
		lifecycleRequireLockFree(t, "after default compatibility")
	})
}
