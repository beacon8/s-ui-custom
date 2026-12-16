package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

func requireThreeDimHistory(t *testing.T, db *gorm.DB, name string, wantUp, wantDown int64, label string) {
	t.Helper()
	for _, dim := range []struct {
		resource, tag string
	}{{"user", name}, {"inbound", "reset-in"}, {"outbound", "direct"}} {
		var h struct{ Up, Down int64 }
		if err := db.Model(&model.Stats{}).Where("resource = ? AND tag = ?", dim.resource, dim.tag).
			Select("COALESCE(SUM(CASE WHEN direction THEN traffic ELSE 0 END), 0) AS up, COALESCE(SUM(CASE WHEN NOT direction THEN traffic ELSE 0 END), 0) AS down").
			Scan(&h).Error; err != nil {
			t.Fatal(err)
		}
		if h.Up != wantUp || h.Down != wantDown {
			t.Fatalf("%s history %s/%s=%d/%d want %d/%d", label, dim.resource, dim.tag, h.Up, h.Down, wantUp, wantDown)
		}
	}
}

// TestDefaultRestartCoreSettlementRetryBothBackends verifies the panel
// RestartCore path settles the old default tracker once on the original
// database/generation, keeps the failure retryable without re-sampling lost
// bytes, and never double-bills on retry or repeated restarts.
func TestDefaultRestartCoreSettlementRetryBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		DatabaseSwitchFence.ResetForTest()
		t.Cleanup(DatabaseSwitchFence.ResetForTest)
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		db := manualResetSimpleDB(t)
		row := createClient(t, db, &model.Client{Name: "restart-core-retry", Enable: true})
		if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
			t.Fatal(err)
		}
		tracker := legacyResetTestTracker(t)
		t.Cleanup(func() {
			if corePtr != nil {
				_ = corePtr.Stop()
			}
		})
		bindLegacyResetTestScheduler(t, db, true, 60)
		oldBox := corePtr.GetInstance()
		if oldBox == nil || oldBox.SessionTracker() != tracker {
			t.Fatal("legacy reset fixture did not publish its tracker")
		}
		corePtr.SetClientIdentities(map[string]uint64{row.Name: uint64(row.Id)})
		// Route real loopback TCP bytes through the live Box router so the
		// default tracker and drain primitive see a managed connection.
		echo := iv306aStartEcho(t)
		client, server := finalLoopbackPair(t)
		meta := finalTCPMetadata()
		meta.Inbound = "reset-in"
		meta.User = row.Name
		meta.Destination = M.ParseSocksaddr(fmt.Sprintf("127.0.0.1:%d", echo))
		principal := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(row.Id), Name: row.Name})
		principal = core.WithTrafficOrigin(principal, core.TrafficOriginPanel, uint64(row.Id))
		closed := make(chan error, 1)
		corePtr.GetInstance().Router().RouteConnectionEx(principal, server, meta, func(err error) { closed <- err })
		if _, err := io.WriteString(client, "a1\n"); err != nil {
			t.Fatal(err)
		}
		if reply := make([]byte, 4); true {
			if _, err := io.ReadFull(client, reply); err != nil || string(reply) != "a1!\n" {
				t.Fatalf("echo reply=%q err=%v", reply, err)
			}
		}
		waitTrackerUserBytes(t, tracker, row.Name, 3, 4)
		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := cycleAwait(closed, 3*time.Second, "old TCP connection closed"); err != nil {
			t.Fatal(err)
		}

		prevCommit := statsCommit
		t.Cleanup(func() { statsCommit = prevCommit })
		rollbackErr := errors.New("injected rollback during default core restart settlement")
		statsCommit = func(*gorm.DB) error { return rollbackErr }
		if err := (&ConfigService{}).RestartCore(); !errors.Is(err, rollbackErr) {
			t.Fatalf("first RestartCore err=%v want %v", err, rollbackErr)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "failed core restart")
		block := trafficCycleStopBlockedForCurrentCore()
		if block == nil || block.defaultOwner == nil || !block.stopConfirmed || corePtr.IsRunning() || corePtr.GetInstance() != nil {
			t.Fatalf("failed restart block=%+v running=%t instance=%v", block, corePtr.IsRunning(), corePtr.GetInstance())
		}
		// A second failure retries the same cut without losing or duplicating it.
		if err := (&ConfigService{}).RestartCore(); !errors.Is(err, rollbackErr) {
			t.Fatalf("second failed RestartCore err=%v want %v", err, rollbackErr)
		}
		cycleRequireUsage(t, db, row.Id, 0, 0, "second failed core restart")
		statsCommit = func(tx *gorm.DB) error { return tx.Commit().Error }
		if err := (&ConfigService{}).RestartCore(); err != nil {
			t.Fatalf("retry RestartCore: %v", err)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "retried core restart")
		requireThreeDimHistory(t, db, row.Name, 3, 4, "retried core restart")
		if block := trafficCycleStopBlockedForCurrentCore(); block != nil {
			t.Fatalf("successful settlement left block: %+v", block)
		}
		freshBox := corePtr.GetInstance()
		if freshBox == nil || freshBox == oldBox || freshBox.SessionTracker() == tracker || !corePtr.IsRunning() {
			t.Fatal("retried RestartCore did not publish a fresh core generation")
		}
		oldRuntime := tracker.ClientRuntimeSummarySnapshot([]uint64{uint64(row.Id)})
		if len(oldRuntime.Clients) != 1 || oldRuntime.Clients[0].Up != 3 || oldRuntime.Clients[0].Down != 4 {
			t.Fatalf("old tracker runtime changed after settlement: %+v", oldRuntime)
		}

		// Repeated panel restart with no new traffic leaves ledger and history
		// unchanged (no duplicate final settlement).
		if err := (&ConfigService{}).RestartCore(); err != nil {
			t.Fatalf("repeated empty RestartCore: %v", err)
		}
		cycleRequireUsage(t, db, row.Id, 3, 4, "repeated empty core restart")
		requireThreeDimHistory(t, db, row.Name, 3, 4, "repeated empty core restart")
		t.Logf("CORE_RESTART_RETRY backend=%s usage=3/4 history3d=3/4 repeated_empty_noop=true first_retry_no_bill=true final_retry_once=true",
			db.Dialector.Name())
	})
}
