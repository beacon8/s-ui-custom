package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestLegacyStatsClientResourceResetBoundary(t *testing.T) {
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "database.env"))
	for _, mode := range []string{"single", "ids", "selection"} {
		t.Run(mode, func(t *testing.T) {
			for _, state := range []string{"pending", "unsampled"} {
				t.Run(state, func(t *testing.T) {
					forEachBackend(t, func(t *testing.T) { testLegacyStatsClientResourceReset(t, mode, state == "pending") })
				})
			}
		})
	}
}

func testLegacyStatsClientResourceReset(t *testing.T, mode string, pending bool) {
	t.Helper()
	db := clientPageSetup(t)
	target := createClient(t, db, &model.Client{Name: "reset-target", Enable: true})
	excluded := createClient(t, db, &model.Client{Name: "reset-excluded", Enable: true})
	tracker := legacyResetTestTracker(t)
	oldStatsCommit, oldDrain := statsCommit, afterStatsDrainHook
	oldResourceCommit := clientResourceCommit
	t.Cleanup(func() {
		clientResourceCommit = oldResourceCommit
		InvalidateClientSelections()
	})

	const key = "reset-legacy-stats"
	svc := &ClientResourceService{}
	var reset func() (any, *ClientResourceError)
	if mode == "single" {
		reset = func() (any, *ClientResourceError) {
			return svc.ClientAction(target.Id, json.RawMessage(`{"action":"resetUsage","params":{}}`), "admin", key)
		}
	} else {
		scope := fmt.Sprintf(`{"ids":[%d]}`, target.Id)
		if mode == "selection" {
			sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{}}`), "admin")
			if ce != nil || sel == nil || sel.Count != 2 {
				t.Fatalf("selection=%+v error=%+v", sel, ce)
			}
			scope = fmt.Sprintf(`{"selectionId":%q,"excludeIds":[%d]}`, sel.SelectionID, excluded.Id)
		}
		body := json.RawMessage(fmt.Sprintf(`{"target":%s,"action":"resetUsage","params":{}}`, scope))
		reset = func() (any, *ClientResourceError) { return svc.ClientBatch(body, "admin", key) }
	}

	inject := func(client *model.Client, up, down int) {
		t.Helper()
		injectLegacyResetTraffic(t, tracker, client, up, down)
	}
	sample := func() error { return (&StatsService{}).SaveStats(false, 60) }
	requireUsage := func(client *model.Client, up, down, baseUp, baseDown, cycle int64) {
		t.Helper()
		got := clientTxnUsage(t, db, client.Id)
		if got.TotalUp != up || got.TotalDown != down || got.BaseUp != baseUp || got.BaseDown != baseDown || got.Cycle != cycle {
			t.Fatalf("%s usage=%+v want total %d/%d, baseline %d/%d, cycle %d", client.Name, got, up, down, baseUp, baseDown, cycle)
		}
	}
	requireResetWrites := func(want int64) {
		t.Helper()
		idempotency := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", key), "reset idempotency")
		if audits := clientTxnAudits(t, db, "resetUsage"); int64(len(audits)) != want || idempotency != want {
			t.Fatalf("reset audits=%d idempotency=%d want %d each", len(audits), idempotency, want)
		}
		state, err := loadCoreApplyStateTx(db, false)
		if err != nil || state.Version != 0 || len(state.Pending) != 0 {
			t.Fatalf("unexpected core changes: state=%+v error=%v", state, err)
		}
	}

	inject(target, 2, 3)
	inject(excluded, 5, 7)
	if err := sample(); err != nil {
		t.Fatal(err)
	}
	fault := errors.New("injected stats commit failure")
	inject(target, 70, 40)
	inject(excluded, 11, 13)
	if pending {
		statsCommit = func(*gorm.DB) error { return fault }
		if err := sample(); !errors.Is(err, fault) {
			t.Fatalf("failed sample: %v", err)
		}
		statsCommit = oldStatsCommit
		if result, ce := reset(); ce == nil || ce.Code != "DB_BUSY" {
			t.Fatalf("old usage pending: result=%+v error=%+v, want DB_BUSY", result, ce)
		}
	} else {
		generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
		if !ok {
			t.Fatal(reason)
		}
		retire := BindResetStatsScheduler(db, generation, false, false, 60)
		statsMu.Lock()
		uncertainStatsCommit = &statsCommitBatch{err: errStatsCommitUnknown}
		statsMu.Unlock()
		if result, ce := reset(); ce == nil || ce.Code != "COMMIT_UNCERTAIN" {
			t.Fatalf("unknown settlement: result=%+v error=%+v", result, ce)
		}
		statsMu.Lock()
		uncertainStatsCommit = nil
		statsMu.Unlock()
		if result, ce := reset(); ce == nil || ce.Code != "DB_BUSY" {
			t.Fatalf("explicit consumer: result=%+v error=%+v, want DB_BUSY", result, ce)
		}
		retire()
		bindLegacyResetTestScheduler(t, db, false, 60)
	}
	requireUsage(target, 2, 3, 0, 0, 0)
	requireUsage(excluded, 5, 7, 0, 0, 0)
	requireResetWrites(0)

	// Pause after the drain to exercise both a pending retry owned by the
	// ordinary sampler and the cut owned by the reset itself.
	drained, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	defer func() { unblock(); workers.Wait() }()
	afterStatsDrainHook = sync.OnceFunc(func() { close(drained); <-release })
	lockedAtResetCommit := false
	clientResourceCommit = func(*gorm.DB) error {
		if legacyStatsSettlementMu.TryLock() {
			legacyStatsSettlementMu.Unlock()
		} else {
			lockedAtResetCommit = true
		}
		return errors.New("injected reset pre-commit failure")
	}
	sampled := make(chan error, 1)
	started, resetDone := make(chan struct{}), make(chan *ClientResourceError, 1)
	startReset := func() {
		workers.Go(func() {
			close(started)
			_, ce := reset()
			resetDone <- ce
		})
		<-started
	}
	if pending {
		workers.Go(func() { sampled <- sample() })
	} else {
		startReset()
	}
	select {
	case <-drained:
	case err := <-sampled:
		t.Fatalf("sampler exited before drain: %v", err)
	case ce := <-resetDone:
		t.Fatalf("reset exited before its unsampled cut: %+v", ce)
	case <-time.After(5 * time.Second):
		t.Fatal("expected a drain before reset")
	}
	if pending {
		startReset()
		select {
		case ce := <-resetDone:
			t.Fatalf("reset returned during in-flight sample: %+v", ce)
		case <-time.After(50 * time.Millisecond):
		}
	} else {
		requireUsage(target, 2, 3, 0, 0, 0)
		requireUsage(excluded, 5, 7, 0, 0, 0)
		if legacyStatsSettlementMu.TryRLock() {
			legacyStatsSettlementMu.RUnlock()
			t.Fatal("unsampled cut did not hold the exclusive lock")
		}
	}
	unblock()
	if pending {
		select {
		case err := <-sampled:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("sampler did not finish")
		}
	}
	select {
	case ce := <-resetDone:
		if ce == nil || ce.Code != "DB_ERROR" {
			t.Fatalf("expected reset rollback error, got %+v", ce)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reset did not finish")
	}
	workers.Wait()
	afterStatsDrainHook = oldDrain
	if !lockedAtResetCommit || !legacyStatsSettlementMu.TryLock() {
		t.Fatal("settlement lock did not cover reset commit and release after rollback")
	}
	legacyStatsSettlementMu.Unlock()
	requireUsage(target, 72, 43, 0, 0, 0)
	requireUsage(excluded, 16, 20, 0, 0, 0)
	requireResetWrites(0)

	// Lose the successful commit acknowledgement. Recovery must answer from
	// the stored result, preserving the baseline and the single cycle advance.
	clientResourceCommit = func(tx *gorm.DB) error {
		if err := oldResourceCommit(tx); err != nil {
			return err
		}
		return errors.New("injected lost reset acknowledgement")
	}
	firstResult, ce := reset()
	clientResourceCommit = oldResourceCommit
	if ce != nil {
		t.Fatalf("reset retry did not recover its committed result: %+v", ce)
	}
	switch result := firstResult.(type) {
	case *ClientWriteResult:
		if result == nil || result.ID != target.Id || result.Changes["resetUsage"] != true || result.Apply.State != "notRequired" {
			t.Fatalf("single reset result=%+v", result)
		}
	case *ClientBatchResult:
		if result == nil || result.Matched != 1 || result.Changed != 1 || result.Apply.State != "notRequired" {
			t.Fatalf("batch reset result=%+v", result)
		}
	default:
		t.Fatalf("unexpected reset result %T", result)
	}
	requireUsage(target, 72, 43, 72, 43, 1)
	inject(target, 4, 6)
	inject(excluded, 17, 19)
	if err := sample(); err != nil {
		t.Fatal(err)
	}
	requireUsage(target, 76, 49, 72, 43, 1)
	requireUsage(excluded, 33, 39, 0, 0, 0)

	statsCommit = func(*gorm.DB) error { return fault }
	inject(target, 1, 1)
	if err := sample(); !errors.Is(err, fault) {
		t.Fatalf("failed sample after reset: %v", err)
	}
	InvalidateClientSelections()
	// Same-key replay and unrelated actions must complete even while the
	// sampler owns the exclusive settlement lock.
	legacyStatsSettlementMu.Lock()
	compatible := make(chan error, 1)
	workers.Go(func() {
		replayed, replayErr := reset()
		if replayErr != nil || !reflect.DeepEqual(replayed, firstResult) {
			compatible <- fmt.Errorf("replay=%+v error=%+v first=%+v", replayed, replayErr, firstResult)
			return
		}
		if _, ce := svc.ClientAction(target.Id, json.RawMessage(`{"action":"kickSessions","params":{}}`), "admin", "reset-test-kick"); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			compatible <- fmt.Errorf("unrelated action result: %+v", ce)
			return
		}
		body := json.RawMessage(fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"compatible"}}`, excluded.Id))
		if result, ce := svc.ClientBatch(body, "admin", "reset-test-patch"); ce != nil || result == nil || result.Changed != 1 {
			compatible <- fmt.Errorf("unrelated batch result=%+v error=%+v", result, ce)
			return
		}
		compatible <- nil
	})
	select {
	case err := <-compatible:
		legacyStatsSettlementMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		legacyStatsSettlementMu.Unlock()
		t.Fatal("same-key replay or unrelated action waited for the settlement lock")
	}
	workers.Wait()
	requireUsage(target, 76, 49, 72, 43, 1)
	requireUsage(excluded, 33, 39, 0, 0, 0)
	requireResetWrites(1)
	clients, err := (&ClientService{}).Get(fmt.Sprint(target.Id))
	if err != nil || clients == nil || len(*clients) != 1 || (*clients)[0].Up != 4 || (*clients)[0].Down != 6 {
		t.Fatalf("current period projection=%+v error=%v, want 4/6", clients, err)
	}
	t.Log("target current=4/6 lifetime=76/49 baseline=72/43 cycle=1, excluded current=33/39 cycle=0")
}
