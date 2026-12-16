package service

import (
	"errors"
	"testing"

	"github.com/alireza0/s-ui/core"
)

func TestLegacyStatsSwitch240Admission(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		DatabaseSwitchFence.ResetForTest()
		t.Cleanup(DatabaseSwitchFence.ResetForTest)
		db := manualResetSimpleDB(t)
		originalCore, originalBlock := corePtr, trafficCycleStopBlock.Load()
		t.Cleanup(func() { corePtr = originalCore; trafficCycleStopBlock.Store(originalBlock) })
		corePtr = core.NewCore()
		trafficCycleStopBlock.Store(nil)
		if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatalf("exclusive switch: %s", reason)
		}
		defer DatabaseSwitchFence.EndSwitch()
		want := func(expected error) {
			t.Helper()
			release, err := BeginLegacyStatsDatabaseSwitch()
			if release != nil {
				release()
			}
			if release != nil || !errors.Is(err, expected) {
				t.Fatalf("admission want %v, got %v", expected, err)
			}
		}
		assertBusy := func(lock, unlock func()) {
			lock()
			defer unlock()
			want(errLegacySwitchBusy)
		}
		assertBusy(lifecycleMu.Lock, lifecycleMu.Unlock)
		assertBusy(legacyStatsSettlementMu.Lock, legacyStatsSettlementMu.Unlock)

		block := &trafficCycleStopBlockState{core: corePtr, db: db, defaultOwner: NewDefaultTrafficStop(db, 0, true, 60), tracker: core.NewSessionTracker()}
		trafficCycleStopBlock.Store(block)
		want(errLegacySwitchStopUnconfirmed)
		if trafficCycleStopBlock.Load() != block {
			t.Fatal("unconfirmed stop marker changed")
		}
		confirmed := *block
		confirmed.stopConfirmed = true
		trafficCycleStopBlock.Store(&confirmed)
		want(errLegacySwitchPending)
		if trafficCycleStopBlock.Load() != &confirmed {
			t.Fatal("pending old tracker changed")
		}
		trafficCycleStopBlock.Store(nil)

		release, err := BeginLegacyStatsDatabaseSwitch()
		if err != nil {
			t.Fatal(err)
		}
		tookLifecycle := lifecycleMu.TryLock()
		if tookLifecycle {
			lifecycleMu.Unlock()
		}
		tookSettlement := legacyStatsSettlementMu.TryLock()
		if tookSettlement {
			legacyStatsSettlementMu.Unlock()
		}
		release()
		if tookLifecycle || tookSettlement {
			t.Fatal("admission did not keep protected interval")
		}
		if err := CheckLegacyStatsBeforeDatabaseSwitch(); err != nil {
			t.Fatalf("clean stop: %v", err)
		}
		t.Log("240 switch admission busy, unconfirmed stop, pending tracker and clean stopped states verified")
	})
}
