package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func defaultStopFixture240(t *testing.T) (*ConfigService, *core.Core, *DefaultTrafficStop) {
	t.Helper()
	DatabaseSwitchFence.ResetForTest()
	t.Cleanup(DatabaseSwitchFence.ResetForTest)
	db := manualResetSimpleDB(t)
	oldCore, oldProof, oldBlock := corePtr, defaultTrafficSwitchProofState, trafficCycleStopBlock.Load()
	oldBinding := currentResetStatsScheduler.Load()
	oldPending, oldUsage, oldUnknown := pendingStats, pendingUsage, uncertainStatsCommit
	oldDrain := afterStatsDrainHook
	t.Cleanup(func() {
		corePtr, defaultTrafficSwitchProofState = oldCore, oldProof
		trafficCycleStopBlock.Store(oldBlock)
		currentResetStatsScheduler.Store(oldBinding)
		pendingStats, pendingUsage, uncertainStatsCommit = oldPending, oldUsage, oldUnknown
		afterStatsDrainHook = oldDrain
	})
	defaultTrafficSwitchProofState = nil
	trafficCycleStopBlock.Store(nil)
	currentResetStatsScheduler.Store(nil)
	appCore := core.NewCore()
	cfg := NewConfigService(appCore)
	stop := NewDefaultTrafficStop(db, 0, true, 60)
	return cfg, appCore, stop
}

func completeDefaultSwitch240(t *testing.T) {
	t.Helper()
	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("exclusive switch: %s", reason)
	}
	defer DatabaseSwitchFence.EndSwitch()
	release, err := BeginLegacyStatsDatabaseSwitch()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	DatabaseSwitchFence.InvalidateGeneration()
}

func TestDefaultTrafficSwitchHandover240(t *testing.T) {
	scenarios := []string{"clean", "timeout_and_retry", "busy_and_retry", "dirty_after_proof", "abandoned_switch", "quarantined_switch", "skipped_generation", "admission_pending", "admission_unknown", "explicit_binding"}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				cfg, appCore, stop := defaultStopFixture240(t)
				samples := 0
				afterStatsDrainHook = func() { samples++ }
				attempt := func(ctx context.Context) (bool, error) {
					return stop.StopCore(ctx, cfg, appCore)
				}
				bounded := func() (context.Context, context.CancelFunc) {
					return context.WithTimeout(context.Background(), time.Second)
				}
				requireRejected := func(withProof bool) {
					t.Helper()
					ctx, cancel := bounded()
					defer cancel()
					retry, err := attempt(ctx)
					if retry || err == nil || samples != 0 || stop.finished {
						t.Fatalf("rejected handover retry=%t err=%v samples=%d finished=%t", retry, err, samples, stop.finished)
					}
					if withProof && defaultTrafficSwitchProofState == nil {
						t.Fatal("clean admission did not retain its proof after rejection")
					}
				}

				switch scenario {
				case "clean":
					completeDefaultSwitch240(t)
					ctx, cancel := bounded()
					defer cancel()
					if retry, err := attempt(ctx); retry || err != nil || samples != 0 || !stop.finished || defaultTrafficSwitchProofState != nil {
						t.Fatalf("clean handover retry=%t err=%v samples=%d finished=%t proof=%v", retry, err, samples, stop.finished, defaultTrafficSwitchProofState != nil)
					}
					if retry, err := attempt(ctx); retry || err != nil || samples != 0 || !stop.finished {
						t.Fatalf("repeated handover retry=%t err=%v samples=%d", retry, err, samples)
					}
					var usage []model.ClientUsage
					if err := database.GetDB().Find(&usage).Error; err != nil {
						t.Fatal(err)
					}
					for _, row := range usage {
						if row.TotalUp != 0 || row.TotalDown != 0 {
							t.Fatalf("handover wrote old traffic to new database: %+v", row)
						}
					}
					t.Log("CLEAN handover retired old stop without sampling or writing")

				case "timeout_and_retry":
					completeDefaultSwitch240(t)
					expired, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
					defer expire()
					if retry, err := attempt(expired); !retry || !errors.Is(err, context.DeadlineExceeded) || stop.finished || defaultTrafficSwitchProofState == nil || samples != 0 {
						t.Fatalf("expired handover retry=%t err=%v finished=%t proof=%v samples=%d", retry, err, stop.finished, defaultTrafficSwitchProofState != nil, samples)
					}
					ctx, cancel := bounded()
					defer cancel()
					if retry, err := attempt(ctx); retry || err != nil || !stop.finished || defaultTrafficSwitchProofState != nil || samples != 0 {
						t.Fatalf("retry after timeout retry=%t err=%v finished=%t proof=%v samples=%d", retry, err, stop.finished, defaultTrafficSwitchProofState != nil, samples)
					}
					t.Log("TIMEOUT preserved owner/proof, retry retired once")

				case "busy_and_retry":
					completeDefaultSwitch240(t)
					if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
						t.Fatal(reason)
					}
					ctx, cancel := bounded()
					retry, err := attempt(ctx)
					cancel()
					DatabaseSwitchFence.EndSwitch()
					if !retry || err == nil || stop.finished || defaultTrafficSwitchProofState == nil || samples != 0 {
						t.Fatalf("busy handover retry=%t err=%v finished=%t proof=%v samples=%d", retry, err, stop.finished, defaultTrafficSwitchProofState != nil, samples)
					}
					ctx, cancel = bounded()
					defer cancel()
					if retry, err := attempt(ctx); retry || err != nil || !stop.finished || samples != 0 {
						t.Fatalf("retry after busy retry=%t err=%v finished=%t samples=%d", retry, err, stop.finished, samples)
					}

				case "dirty_after_proof":
					completeDefaultSwitch240(t)
					pendingStats = append([]model.Stats(nil), model.Stats{Resource: "user", Tag: "pending-240", Direction: true, Traffic: 9})
					requireRejected(true)
					pendingStats = nil
					uncertainStatsCommit = &statsCommitBatch{err: errStatsCommitUnknown}
					requireRejected(true)
					uncertainStatsCommit = nil
					publishTrafficStopBlock(&trafficCycleStopBlockState{core: appCore, db: database.GetDB()}, true, nil)
					requireRejected(true)
					trafficCycleStopBlock.Store(nil)
					ctx, cancel := bounded()
					defer cancel()
					if retry, err := attempt(ctx); retry || err != nil || !stop.finished || samples != 0 {
						t.Fatalf("clean retry after clearing dirty state retry=%t err=%v finished=%t samples=%d", retry, err, stop.finished, samples)
					}

				case "abandoned_switch":
					if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
						t.Fatal(reason)
					}
					release, err := BeginLegacyStatsDatabaseSwitch()
					if err != nil {
						t.Fatal(err)
					}
					release()
					if defaultTrafficSwitchProofState != nil {
						t.Fatal("abandoned admitted switch published a proof")
					}
					DatabaseSwitchFence.InvalidateGeneration()
					DatabaseSwitchFence.EndSwitch()
					requireRejected(false)

				case "quarantined_switch":
					if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
						t.Fatal(reason)
					}
					release, err := BeginLegacyStatsDatabaseSwitch()
					if err != nil {
						t.Fatal(err)
					}
					DatabaseSwitchFence.InvalidateGeneration()
					DatabaseSwitchFence.Block("fixture quarantine")
					release()
					DatabaseSwitchFence.EndSwitch()
					if defaultTrafficSwitchProofState != nil {
						t.Fatal("quarantined switch published a proof")
					}
					requireRejected(false)

				case "skipped_generation":
					if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
						t.Fatal(reason)
					}
					release, err := BeginLegacyStatsDatabaseSwitch()
					if err != nil {
						t.Fatal(err)
					}
					DatabaseSwitchFence.InvalidateGeneration()
					DatabaseSwitchFence.InvalidateGeneration()
					release()
					DatabaseSwitchFence.EndSwitch()
					if defaultTrafficSwitchProofState != nil {
						t.Fatal("skipped generation published a proof")
					}
					requireRejected(false)

				case "admission_pending", "admission_unknown":
					if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
						t.Fatal(reason)
					}
					if scenario == "admission_pending" {
						pendingStats = append([]model.Stats(nil), model.Stats{Resource: "user", Tag: "pending-240", Direction: true, Traffic: 9})
					} else {
						uncertainStatsCommit = &statsCommitBatch{err: errStatsCommitUnknown}
					}
					release, err := BeginLegacyStatsDatabaseSwitch()
					if release != nil {
						release()
					}
					pendingStats, uncertainStatsCommit = nil, nil
					if err == nil || defaultTrafficSwitchProofState != nil {
						t.Fatalf("dirty admission err=%v proof=%v", err, defaultTrafficSwitchProofState != nil)
					}
					DatabaseSwitchFence.InvalidateGeneration()
					DatabaseSwitchFence.EndSwitch()
					requireRejected(false)

				case "explicit_binding":
					defer BindResetStatsScheduler(database.GetDB(), 0, false, true, 60)()
					completeDefaultSwitch240(t)
					if defaultTrafficSwitchProofState != nil {
						t.Fatal("explicit consumer switch published a default proof")
					}
					ctx, cancel := bounded()
					defer cancel()
					if retry, err := attempt(ctx); retry || !errors.Is(err, ErrTrafficCycleLifecycleUnproven) || stop.finished || samples != 0 || currentResetStatsScheduler.Load() == nil {
						t.Fatalf("explicit consumer handover retry=%t err=%v finished=%t samples=%d", retry, err, stop.finished, samples)
					}
				}
			})
		})
	}
}
