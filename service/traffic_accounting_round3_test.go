package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func newResetVlessFixture(t *testing.T, name, uuid string) (*gorm.DB, *model.Client, *iv306aEchoConn, *vlessAccountingFixture) {
	t.Helper()
	db, inbound, inboundPort := iv306aSetupDB(t)
	if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
		t.Fatal(err)
	}
	echoPort := iv306aStartEcho(t)
	client := iv306aCreateVLESSClient(t, db, name, uuid, inbound.Id)
	f := newVlessAccountingFixture(t, db, inbound, inboundPort, echoPort, map[string]uint64{name: uint64(client.Id)})
	conn := f.open(uuid)
	iv306aWaitSession(t, f.server, name, uint64(client.Id))
	return db, &client, conn, f
}

func resetClientUsageTx(db *gorm.DB, clientID uint) func() error {
	return func() error {
		return db.Transaction(func(tx *gorm.DB) error {
			return database.ResetClientUsage(tx, []uint{clientID})
		})
	}
}

func historyUserTotal(t *testing.T, db *gorm.DB, clientID uint) int64 {
	t.Helper()
	var total struct {
		Total int64 `gorm:"column:total"`
	}
	if err := db.Raw("SELECT COALESCE(SUM(traffic),0) AS total FROM stats WHERE resource = ? AND tag = ?", statsClientResource, statsClientTag(uint64(clientID))).Scan(&total).Error; err != nil {
		t.Fatal(err)
	}
	return total.Total
}

func TestTrafficAccountingResetBoundaryMemoryPendingTailBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, client, conn, f := newResetVlessFixture(t, "memreset", "99999999-9999-4999-8999-999999999991")
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1") // A = 3/4
		waitTrackerUserBytes(t, f.tracker, "memreset", 3, 4)

		// A is sampled into the tracker pending batch but the first spool write
		// fails, leaving pending A only in tracker memory.
		prevWrite := trafficAccountingSpoolWriteHook
		trafficAccountingSpoolWriteHook = func() error { return errors.New("injected first spool write failure") }
		if _, err := acc.Sample(f.tracker, db, opts); err == nil || !strings.Contains(err.Error(), "injected first spool write failure") {
			trafficAccountingSpoolWriteHook = prevWrite
			t.Fatalf("first sample write failure err = %v", err)
		}
		pendingA, ok := f.tracker.PendingTrafficBatch()
		if !ok {
			trafficAccountingSpoolWriteHook = prevWrite
			t.Fatal("missing memory-only pending A")
		}
		if u, d := iv306aBatchSum(pendingA, uint64(client.Id)); u != 3 || d != 4 {
			trafficAccountingSpoolWriteHook = prevWrite
			t.Fatalf("pending A = %d/%d, want 3/4", u, d)
		}
		// B arrives and is confirmed after pending A was captured but before
		// the reset boundary. It is unsampled tail, not part of pending A.
		conn.exchange(t, "b1") // B = 3/4 -> cumulative 6/8
		waitTrackerUserBytes(t, f.tracker, "memreset", 6, 8)

		// A boundary call that fails while persisting old pending must not run
		// reset and must retain pending/tail.
		resetCalled := false
		err = acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error {
			resetCalled = true
			return resetClientUsageTx(db, client.Id)()
		})
		if err == nil || !strings.Contains(err.Error(), "injected first spool write failure") {
			trafficAccountingSpoolWriteHook = prevWrite
			t.Fatalf("failed boundary call err = %v", err)
		}
		if resetCalled {
			trafficAccountingSpoolWriteHook = prevWrite
			t.Fatal("reset callback ran after boundary persistence failure")
		}
		if _, ok := f.tracker.PendingTrafficBatch(); !ok {
			trafficAccountingSpoolWriteHook = prevWrite
			t.Fatal("failed boundary cleared pending")
		}
		trafficAccountingSpoolWriteHook = prevWrite

		if err := acc.RunTrafficResetBoundary(f.tracker, db, opts, resetClientUsageTx(db, client.Id)); err != nil {
			t.Fatalf("reset boundary after disk recovery: %v", err)
		}
		usage, _ := database.LoadClientUsage(db, []uint{client.Id})
		u := usage[client.Id]
		if u.TotalUp != 6 || u.TotalDown != 8 || u.BaseUp != 6 || u.BaseDown != 8 || u.Cycle != 1 || (u.TotalUp-u.BaseUp) != 0 || (u.TotalDown-u.BaseDown) != 0 {
			t.Fatalf("after reset usage = %+v, want total=base=6/8 cycle 1 current 0 (A+B once)", u)
		}
		if total := historyUserTotal(t, db, client.Id); total != 14 {
			t.Fatalf("history before C = %d, want A+B=14 once", total)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("reset left spool entries")
		}
		if _, ok := f.tracker.PendingTrafficBatch(); ok {
			t.Fatal("reset left tracker pending")
		}

		// Only C after the cut enters the new period.
		conn.exchange(t, "c1") // C = 3/4 -> cumulative 9/12
		waitTrackerUserBytes(t, f.tracker, "memreset", 9, 12)
		if _, err := acc.Sample(f.tracker, db, opts); err != nil {
			t.Fatalf("sample C: %v", err)
		}
		if _, err := acc.Settle(f.tracker, db); err != nil {
			t.Fatalf("settle C: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		u = usage[client.Id]
		if u.TotalUp != 9 || u.TotalDown != 12 || u.BaseUp != 6 || u.BaseDown != 8 || u.Cycle != 1 || (u.TotalUp-u.BaseUp) != 3 || (u.TotalDown-u.BaseDown) != 4 {
			t.Fatalf("after C usage = %+v, want current 3/4 cycle 1", u)
		}
		if total := historyUserTotal(t, db, client.Id); total != 21 {
			t.Fatalf("history after C = %d, want A+B+C=21 once", total)
		}
	})
}

func TestTrafficAccountingResetBoundaryACKLostPendingTailBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, client, conn, f := newResetVlessFixture(t, "ackreset", "99999999-9999-4999-8999-999999999992")
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		conn.exchange(t, "a1") // A = 3/4
		waitTrackerUserBytes(t, f.tracker, "ackreset", 3, 4)
		if res, err := acc.Sample(f.tracker, db, opts); err != nil || !res.Persisted {
			t.Fatalf("sample A = %+v err=%v", res, err)
		}
		// Commit A to DB/ledger and remove its spool entry, but fail before ACK:
		// tracker still has pending A while B arrives afterwards.
		prevHook := trafficAccountingBeforeACKHook
		trafficAccountingBeforeACKHook = func(*trafficSpoolEntry) error { return errors.New("injected ACK loss") }
		if _, err := acc.Settle(f.tracker, db); err == nil || !strings.Contains(err.Error(), "injected ACK loss") {
			trafficAccountingBeforeACKHook = prevHook
			t.Fatalf("settle ACK loss err = %v", err)
		}
		trafficAccountingBeforeACKHook = prevHook
		requireUsage(t, db, client.Id, 3, 4, "A committed before ACK loss")
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry remained after A commit/ledger/remove")
		}
		if p, ok := f.tracker.PendingTrafficBatch(); !ok || p.ID == 0 {
			t.Fatal("tracker pending A was unexpectedly ACKed")
		}
		conn.exchange(t, "b1") // B = 3/4 -> cumulative 6/8, unsampled tail beyond pending A
		waitTrackerUserBytes(t, f.tracker, "ackreset", 6, 8)

		if err := acc.RunTrafficResetBoundary(f.tracker, db, opts, resetClientUsageTx(db, client.Id)); err != nil {
			t.Fatalf("reset boundary with ACK-lost pending + tail B: %v", err)
		}
		usage, _ := database.LoadClientUsage(db, []uint{client.Id})
		u := usage[client.Id]
		if u.TotalUp != 6 || u.TotalDown != 8 || u.BaseUp != 6 || u.BaseDown != 8 || u.Cycle != 1 || (u.TotalUp-u.BaseUp) != 0 || (u.TotalDown-u.BaseDown) != 0 {
			t.Fatalf("after reset usage = %+v, want total=base=6/8 cycle 1 current 0 (A+B once)", u)
		}
		if total := historyUserTotal(t, db, client.Id); total != 14 {
			t.Fatalf("history before C = %d, want A+B=14 once", total)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("reset left spool entries")
		}
		if _, ok := f.tracker.PendingTrafficBatch(); ok {
			t.Fatal("reset left tracker pending")
		}
		conn.exchange(t, "c1")
		waitTrackerUserBytes(t, f.tracker, "ackreset", 9, 12)
		if _, err := acc.Sample(f.tracker, db, opts); err != nil {
			t.Fatalf("sample C: %v", err)
		}
		if _, err := acc.Settle(f.tracker, db); err != nil {
			t.Fatalf("settle C: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		u = usage[client.Id]
		if u.TotalUp != 9 || u.TotalDown != 12 || u.BaseUp != 6 || u.BaseDown != 8 || u.Cycle != 1 || (u.TotalUp-u.BaseUp) != 3 || (u.TotalDown-u.BaseDown) != 4 {
			t.Fatalf("after C usage = %+v, want current 3/4 cycle 1", u)
		}
	})
}

func TestTrafficAccountingResetBoundaryNoEntriesDBAndAnchorChecksBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "boundary-anchor", Enable: true}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "boundary-instance", BatchID: 9101, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0},
			Batch: core.TrafficBatch{
				Instance: "boundary-instance", ID: 9101, SampledAt: 1700000000000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}}},
			},
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle anchor batch: %v", err)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("expected no spool entries before boundary checks")
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}

		// No disk entries, no tracker: DB disconnected must still refuse reset.
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		resetCalled := false
		err = acc.RunTrafficResetBoundary(nil, db, opts, func() error { resetCalled = true; return nil })
		if !errors.Is(err, ErrTrafficDatabaseUnavailable) || resetCalled {
			t.Fatalf("closed DB no-entry boundary err=%v resetCalled=%v, want ErrTrafficDatabaseUnavailable", err, resetCalled)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("reopen DB: %v", err)
		}
		db = database.GetDB()
		t.Cleanup(func() {
			if sqlConn, err := db.DB(); err == nil {
				_ = sqlConn.Close()
			}
		})
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		// Roll back checkpoint anchor with no disk entries/tracker: must refuse.
		if err := db.Where("instance = ?", "boundary-instance").Delete(&model.TrafficCheckpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		resetCalled = false
		err = acc.RunTrafficResetBoundary(nil, db, opts, func() error { resetCalled = true; return nil })
		if !errors.Is(err, ErrTrafficRestoredSnapshot) || resetCalled {
			t.Fatalf("anchor rollback no-entry boundary err=%v resetCalled=%v, want ErrTrafficRestoredSnapshot", err, resetCalled)
		}
		// Restore the checkpoint and confirm reset is allowed once.
		if err := database.CreateTrafficCheckpoint(db, "boundary-instance", 9101, trafficBatchDigest(core.TrafficBatch{
			Instance: "boundary-instance", ID: 9101, SampledAt: 1700000000000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}}},
		}), 1700000000); err != nil {
			t.Fatal(err)
		}
		resetCalled = false
		if err := acc.RunTrafficResetBoundary(nil, db, opts, func() error { resetCalled = true; return nil }); err != nil || !resetCalled {
			t.Fatalf("restored boundary err=%v resetCalled=%v", err, resetCalled)
		}
	})
}
