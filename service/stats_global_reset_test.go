package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

func TestLegacyStatsGlobalResetBoundary(t *testing.T) {
	for _, scheduled := range []bool{false, true} {
		name := "manual"
		if scheduled {
			name = "scheduled"
		}
		t.Run(name, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) { testLegacyStatsGlobalReset(t, scheduled) })
		})
	}
}

func bindLegacyResetTestScheduler(t *testing.T, db *gorm.DB, history bool, bucketSeconds int64) {
	t.Helper()
	generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
	if !ok {
		t.Fatalf("capture scheduler generation: %s", reason)
	}
	t.Cleanup(BindResetStatsScheduler(db, generation, true, history, bucketSeconds))
}

func legacyResetTestTracker(t *testing.T) *core.SessionTracker {
	t.Helper()
	bindLegacyResetTestScheduler(t, database.GetDB(), false, 60)
	legacyCore := core.NewCore()
	if err := legacyCore.Start([]byte(`{"log":{"disabled":true}}`)); err != nil {
		t.Fatal(err)
	}
	oldCore, oldCommit, oldDrain := corePtr, statsCommit, afterStatsDrainHook
	oldUpdate := atomic.LoadInt64(&LastUpdate)
	statsMu.Lock()
	oldStats, oldUsage, oldOnline, oldUncertain := pendingStats, pendingUsage, onlineResources, uncertainStatsCommit
	pendingStats, pendingUsage, uncertainStatsCommit = nil, nil, nil
	statsMu.Unlock()
	corePtr = legacyCore
	t.Cleanup(func() {
		_ = legacyCore.Stop()
		corePtr, statsCommit, afterStatsDrainHook = oldCore, oldCommit, oldDrain
		atomic.StoreInt64(&LastUpdate, oldUpdate)
		statsMu.Lock()
		pendingStats, pendingUsage, onlineResources, uncertainStatsCommit = oldStats, oldUsage, oldOnline, oldUncertain
		statsMu.Unlock()
	})
	return legacyCore.GetInstance().SessionTracker()
}

func injectLegacyResetTraffic(t *testing.T, tracker *core.SessionTracker, client *model.Client, up, down int) {
	t.Helper()
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(client.Id), Name: client.Name})
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, uint64(client.Id))
	conn := tracker.RoutedConnection(ctx, &capacityMemConn{readRemaining: up}, adapter.InboundContext{
		Inbound: "reset-in", User: client.Name, RouteOutbound: "direct",
		Source: M.ParseSocksaddr("127.0.0.1:12001"), Destination: M.ParseSocksaddr("127.0.0.1:12002"),
	}, nil, nil)
	if n, err := conn.Read(make([]byte, up)); n != up || err != nil {
		t.Fatalf("upload bytes=%d err=%v", n, err)
	}
	if n, err := conn.Write(make([]byte, down)); n != down || err != nil {
		t.Fatalf("download bytes=%d err=%v", n, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
}

func testLegacyStatsGlobalReset(t *testing.T, scheduled bool) {
	db := manualResetSimpleDB(t)
	client := createClient(t, db, &model.Client{Name: "legacy-reset-boundary", Enable: true, Volume: 100})
	tracker := legacyResetTestTracker(t)
	oldCommit, oldDrain := statsCommit, afterStatsDrainHook
	inject := func(up, down int) { injectLegacyResetTraffic(t, tracker, client, up, down) }
	stats := &StatsService{}
	clients := &ClientService{}
	settings := &SettingService{}
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	key := "legacy-global-reset-boundary"
	reset := func() (string, error) {
		if scheduled {
			result, err := clients.RunScheduledGlobalReset(now)
			return result.State, err
		}
		result, err := clients.ResetAllClientsTrafficManual("admin", &key)
		if result != nil && result.Replayed {
			return "replayed", err
		}
		return ScheduledGlobalResetReset, err
	}
	requireUsage := func(up, down, baseUp, baseDown, cycle int64) {
		t.Helper()
		u := clientTxnUsage(t, db, client.Id)
		if u.TotalUp != up || u.TotalDown != down || u.BaseUp != baseUp || u.BaseDown != baseDown || u.Cycle != cycle {
			t.Fatalf("usage totals=%d/%d baseline=%d/%d cycle=%d, want %d/%d %d/%d %d", u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.Cycle, up, down, baseUp, baseDown, cycle)
		}
	}
	requireBusy := func(err error) {
		t.Helper()
		var ce *ClientResourceError
		if !errors.As(err, &ce) || ce.Code != "DB_BUSY" {
			t.Fatalf("expected retryable DB_BUSY, got %v", err)
		}
	}

	inject(2, 3)
	if err := stats.SaveStats(false, 60); err != nil {
		t.Fatal(err)
	}
	requireUsage(2, 3, 0, 0, 0)
	fault := errors.New("injected legacy stats commit failure")
	statsCommit = func(*gorm.DB) error { return fault }
	inject(70, 40)
	if err := stats.SaveStats(false, 60); !errors.Is(err, fault) {
		t.Fatalf("failed sample: %v", err)
	}
	requireUsage(2, 3, 0, 0, 0)
	if scheduled {
		for _, want := range []string{ScheduledGlobalResetDisabled, ScheduledGlobalResetArmed, ScheduledGlobalResetWaiting} {
			if want == ScheduledGlobalResetArmed {
				resetScheduleConfigure(t, db, "* * * * *", 0)
			}
			if got, err := reset(); err != nil || got != want {
				t.Fatalf("pending non-reset tick = %s, %v, want %s", got, err, want)
			}
		}
		if err := settings.SetGlobalResetLast(now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	_, err := reset()
	requireBusy(err)
	_, err = clients.ResetAllClientsTraffic()
	requireBusy(err)
	requireUsage(2, 3, 0, 0, 0)
	if scheduled {
		if boundary, err := settings.GetGlobalResetLast(); err != nil || boundary != now.Unix() {
			t.Fatalf("rejected reset changed due boundary: %d, %v", boundary, err)
		}
	}
	var idemCount int64
	if err := db.Model(&model.ClientIdempotency{}).Count(&idemCount).Error; err != nil || idemCount != 0 {
		t.Fatalf("rejected reset idempotency writes=%d err=%v", idemCount, err)
	}
	if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
		t.Fatalf("rejected reset audits=%d", len(audits))
	}
	coreState, err := loadCoreApplyStateTx(db, false)
	if err != nil || coreState.Version != 0 || len(coreState.Pending) != 0 {
		t.Fatalf("rejected reset core state=%+v err=%v", coreState, err)
	}

	// Pause the actual default sampler between draining and retrying SQL.
	// Both the drain window and the commit hook must still exclude reset.
	drained, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	defer func() { unblock(); workers.Wait() }()
	afterStatsDrainHook = sync.OnceFunc(func() { close(drained); <-release })
	statsCommit = func(tx *gorm.DB) error {
		if !statsMu.TryLock() {
			return errors.New("statsMu held during legacy stats commit")
		}
		stillPending := len(pendingStats) != 0 || len(pendingUsage) != 0
		statsMu.Unlock()
		if stillPending {
			return errors.New("expected legacy batch to be in flight at commit")
		}
		if legacyStatsSettlementMu.TryRLock() {
			legacyStatsSettlementMu.RUnlock()
			return errors.New("reset could enter during legacy stats commit")
		}
		return oldCommit(tx)
	}
	sampled := make(chan error, 1)
	workers.Go(func() { sampled <- stats.SaveStats(false, 60) })
	select {
	case <-drained:
	case err := <-sampled:
		t.Fatalf("legacy sampler exited before reaching drain: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("legacy sampler did not reach drain")
	}
	if legacyStatsSettlementMu.TryRLock() {
		legacyStatsSettlementMu.RUnlock()
		t.Fatal("reset could enter between drain and persistence")
	}
	resetStarted := make(chan struct{})
	resetResult := make(chan error, 1)
	workers.Go(func() {
		close(resetStarted)
		state, err := reset()
		if err == nil && state != ScheduledGlobalResetReset {
			err = errors.New("reset did not execute: " + state)
		}
		resetResult <- err
	})
	<-resetStarted
	unblock()
	for _, result := range []chan error{sampled, resetResult} {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("settlement or reset did not finish")
		}
	}
	workers.Wait()
	afterStatsDrainHook, statsCommit = oldDrain, oldCommit
	requireUsage(72, 43, 72, 43, 1)
	if scheduled {
		if boundary, err := settings.GetGlobalResetLast(); err != nil || boundary != now.Add(time.Minute).Unix() {
			t.Fatalf("successful scheduled retry boundary=%d err=%v", boundary, err)
		}
	}
	inject(4, 6)
	if err := stats.SaveStats(false, 60); err != nil {
		t.Fatal(err)
	}
	requireUsage(76, 49, 72, 43, 1)
	if _, err := clients.DepleteClients(); err != nil {
		t.Fatal(err)
	}
	projections, err := LoadSubscriptionClientProjection(db, []uint{client.Id})
	if err != nil || len(projections) != 1 {
		t.Fatalf("enabled quota projection rows=%d err=%v", len(projections), err)
	}
	got := projections[0].Client
	if got.Up != 4 || got.Down != 6 || got.Volume != 100 {
		t.Fatalf("quota projection used=%d/%d volume=%d", got.Up, got.Down, got.Volume)
	}
	t.Logf("lifetime=76/49 baseline=72/43 cycle=1 current=4/6 quota=100 enabled=true")

	if !scheduled {
		// A previously committed key returns its original result even with new pending usage.
		statsCommit = func(*gorm.DB) error { return fault }
		inject(1, 1)
		if err := stats.SaveStats(false, 60); !errors.Is(err, fault) {
			t.Fatalf("failed sample after successful reset: %v", err)
		}
		if state, err := reset(); err != nil || state != "replayed" {
			t.Fatalf("committed key with new pending traffic: %s, %v", state, err)
		}
		requireUsage(76, 49, 72, 43, 1)
	}
}
