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

		// Starting a new generation while the old stop settlement is pending
		// must be refused without stopping the new core or charging either.
		if err := (&ConfigService{}).StartCore(); err != nil {
			t.Fatalf("StartCore new generation: %v", err)
		}
		newTracker := corePtr.GetInstance().SessionTracker()
		if newTracker == nil || newTracker == tracker {
			t.Fatal("restart did not create a distinct new tracker generation")
		}
		if _, err := lifecycle.AcquireTrafficCycleTarget(); !errors.Is(err, ErrTrafficCycleLifecycleUnproven) {
			t.Fatalf("new cycle acquisition while stop pending err=%v", err)
		}
		lifecycleRequireLockFree(t, "after pending stop cycle refusal")
		newCtx, newCancel := context.WithTimeout(context.Background(), 5*time.Second)
		newGenResult, newGenErr := lifecycle.StopCoreAndSettle(newCtx, acc, opts)
		newCancel()
		if !errors.Is(newGenErr, ErrTrafficCycleLifecycleUnproven) || !newGenResult.Stopped || newGenResult.Succeeded {
			t.Fatalf("new generation stop result=%+v err=%v", newGenResult, newGenErr)
		}
		if !corePtr.IsRunning() || corePtr.GetInstance() == nil || newTracker.TrafficDrainStatus().Sealed {
			t.Fatalf("old stop callback touched new generation: running=%v instance=%v sealed=%v", corePtr.IsRunning(), corePtr.GetInstance() != nil, newTracker.TrafficDrainStatus().Sealed)
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != pendingBefore.ID {
			t.Fatalf("old pending changed after new generation refusal: %+v ok=%v", pending, ok)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "new generation refusal")
		if err := (&ConfigService{}).StopCore(); err != nil {
			t.Fatalf("StopCore new generation cleanup: %v", err)
		}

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
