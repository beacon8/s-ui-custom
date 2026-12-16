package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func v7b6ProductionTableCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var count int64
	var err error
	if db.Dialector.Name() == "postgres" {
		err = db.Raw(`SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&count).Error
	} else {
		err = db.Raw(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&count).Error
	}
	if err != nil {
		t.Fatalf("count production tables: %v", err)
	}
	return count
}

func v7b6UserStatTraffic(t *testing.T, db *gorm.DB, clientID uint, direction bool) int64 {
	t.Helper()
	var total int64
	tag := statsClientTag(uint64(clientID))
	if err := db.Model(&model.Stats{}).
		Where("resource = ? AND tag = ? AND direction = ?", statsClientResource, tag, direction).
		Select("COALESCE(SUM(traffic), 0)").Scan(&total).Error; err != nil {
		t.Fatalf("sum client stats %d/%v: %v", clientID, direction, err)
	}
	return total
}

func v7b6LegacyUserNameHistoryCount(t *testing.T, db *gorm.DB, names ...string) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&model.Stats{}).
		Where("resource = ? AND tag IN ?", "user", names).
		Count(&count).Error; err != nil {
		t.Fatalf("count legacy user-name stats %v: %v", names, err)
	}
	return count
}

func v7b6UserDeltas(t *testing.T, batch core.TrafficBatch, clientID uint64) []core.UserTrafficDelta {
	t.Helper()
	var out []core.UserTrafficDelta
	for _, entry := range batch.Users {
		if entry.ClientID == clientID {
			out = append(out, entry)
		}
	}
	return out
}

// TestIntegrationV706BProductionTrackerSampleRenameSettle exercises the 06B
// single-consumer settlement seam on top of the production 05 core from
// setupProductionApplyCore: the client identity comes only from production
// ConfigService.Save (no test identity injection, no manufactured batch, no
// AutoMigrate), and traffic is counted by the real Box.SessionTracker through a
// local VLESS TCP connection to an asymmetric loopback echo server.
//
// Batch 1 is sampled and persisted to the real spool before an in-place rename
// of the same stable client ID; it must settle history to that stable ID while
// no name-keyed rows are forged. Batch 2 uses the renamed connection; its
// commit succeeds while the post-commit ACK is lost, so replay must prove the
// committed checkpoint and ACK without counting the bytes twice. This is only
// the new accounting consumer seam; the legacy SaveStats/GetStats consumer is
// intentionally not run on this tracker.
func TestIntegrationV706BProductionTrackerSampleRenameSettle(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := setupProductionApplyCore(t, nil)
		if !db.Migrator().HasTable(&model.TrafficCheckpoint{}) {
			t.Fatal("production InitDB is missing traffic_checkpoints")
		}
		if count := v7b6ProductionTableCount(t, db); count != 21 {
			t.Fatalf("production InitDB tables = %d, want 21", count)
		}
		echoPort := iv306aStartEcho(t)

		const (
			uuid    = "c6060606-0606-4060-8060-060606060601"
			oldName = "alice-06b-production"
			newName = "alice-06b-renamed"
		)
		alice := saveVLESSClientNew(t, oldName, uuid, []uint{inbound.Id})
		box := corePtr.GetInstance()
		if box == nil || box.SessionTracker() == nil {
			t.Fatal("production Save did not publish a running Box/SessionTracker")
		}
		tracker := box.SessionTracker()
		if got := corePtr.ClientIdentities()[oldName]; got != uint64(alice.Id) {
			t.Fatalf("production identity %s = %d, want %d", oldName, got, alice.Id)
		}

		// Real local VLESS TCP traffic (asymmetric echo: request 3 bytes,
		// response 4 bytes) counted by the production Box tracker.
		oldSocks := iv306aStartClientCore(t, inboundPort, uuid)
		oldConn := iv306aOpenSocks(t, oldSocks, echoPort)
		up1, down1 := oldConn.exchange(t, "a1")
		if up1 != 3 || down1 != 4 {
			t.Fatalf("asymmetric echo bytes = %d/%d, want 3/4", up1, down1)
		}
		iv306aWaitSession(t, corePtr, oldName, uint64(alice.Id))

		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		sample1, err := acc.Sample(tracker, db, opts)
		if err != nil {
			t.Fatalf("sample batch1: %v", err)
		}
		if !sample1.Persisted || sample1.ReusedExisting || sample1.AlreadyCommitted || sample1.DBUnavailable {
			t.Fatalf("sample batch1 result = %+v", sample1)
		}
		if !tracker.TrafficBatchMode() {
			t.Fatal("Sample did not switch the production tracker into batch mode")
		}
		pending1, ok := tracker.PendingTrafficBatch()
		if !ok || pending1.Instance != sample1.Instance || pending1.ID != sample1.BatchID {
			t.Fatalf("batch1 pending = %+v ok=%v sample=%+v", pending1, ok, sample1)
		}
		deltas1 := v7b6UserDeltas(t, pending1, uint64(alice.Id))
		if len(deltas1) != 1 || deltas1[0].Name != oldName || deltas1[0].Up != 3 || deltas1[0].Down != 4 {
			t.Fatalf("batch1 sampled user deltas = %+v, want one old-name 3/4", deltas1)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("sample batch1 did not persist exactly one spool entry")
		}
		usageBefore, err := database.LoadClientUsage(db, []uint{alice.Id})
		if err != nil || usageBefore[alice.Id].TotalUp != 0 || usageBefore[alice.Id].TotalDown != 0 {
			t.Fatalf("batch1 Sample wrote usage before Settle: usage=%+v err=%v", usageBefore[alice.Id], err)
		}
		var statsBefore int64
		if err := db.Model(&model.Stats{}).Count(&statsBefore).Error; err != nil || statsBefore != 0 {
			t.Fatalf("batch1 Sample wrote history before Settle: count=%d err=%v", statsBefore, err)
		}

		// Rename the same stable client ID in place via production Save while
		// the sampled batch is still only in the spool. The Box must not be
		// replaced, and pending/spool state must survive the rename.
		var rowBefore model.Client
		if err := db.First(&rowBefore, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := saveClientEdit(t, rowBefore, func(p map[string]any) {
			p["name"] = newName
			p["config"] = map[string]any{"vless": map[string]any{"name": newName, "uuid": rowBefore.UUID, "flow": ""}}
		}); err != nil {
			t.Fatalf("rename client in place: %v", err)
		}
		if corePtr.GetInstance() != box {
			t.Fatal("in-place rename replaced the running Box")
		}
		if got := corePtr.ClientIdentities()[newName]; got != uint64(alice.Id) {
			t.Fatalf("renamed identity %s = %d, want stable id %d", newName, got, alice.Id)
		}
		pendingAfterRename, ok := tracker.PendingTrafficBatch()
		if !ok || pendingAfterRename.ID != pending1.ID || pendingAfterRename.Instance != pending1.Instance {
			t.Fatalf("rename changed pending batch: %+v ok=%v", pendingAfterRename, ok)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("rename changed the persisted spool entry")
		}

		// Settle batch1 after the rename: still credits the same stable ID in
		// usage and history without name-keyed rows.
		settled1, err := acc.Settle(tracker, db)
		requireSettled := func(context string, results []TrafficAccountingSettlementResult, wantPending core.TrafficBatch, wantDigest string, settleErr error, wantAlready bool) {
			t.Helper()
			if settleErr != nil {
				t.Fatalf("%s Settle error: %v", context, settleErr)
			}
			if len(results) != 1 || results[0].BatchID != wantPending.ID || results[0].BatchDigest != wantDigest ||
				results[0].AlreadyCommitted != wantAlready || !results[0].ACKed || !results[0].RemovedEntry {
				t.Fatalf("%s Settle results = %+v", context, results)
			}
		}
		requireSettled("batch1", settled1, pending1, sample1.Digest, err, false)
		if settled1[0].Usage.AssignedUp != 3 || settled1[0].Usage.AssignedDown != 4 || settled1[0].Usage.ChangedClients != 1 || settled1[0].Usage.UnassignedClients != 0 {
			t.Fatalf("batch1 usage result = %+v, want one 3/4 client", settled1[0].Usage)
		}
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("batch1 pending batch remained after ACK")
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("batch1 spool entry remained after ACK")
		}
		usage1, err := database.LoadClientUsage(db, []uint{alice.Id})
		if err != nil || usage1[alice.Id].TotalUp != 3 || usage1[alice.Id].TotalDown != 4 || usage1[alice.Id].BaseUp != 0 || usage1[alice.Id].BaseDown != 0 {
			t.Fatalf("batch1 usage = %+v err=%v, want total 3/4 base 0/0", usage1[alice.Id], err)
		}
		if got := v7b6UserStatTraffic(t, db, alice.Id, true); got != 3 {
			t.Fatalf("batch1 stable-id up history = %d, want 3", got)
		}
		if got := v7b6UserStatTraffic(t, db, alice.Id, false); got != 4 {
			t.Fatalf("batch1 stable-id down history = %d, want 4", got)
		}
		if got := v7b6LegacyUserNameHistoryCount(t, db, oldName, newName); got != 0 {
			t.Fatalf("batch1 wrote name-keyed user history rows: %d", got)
		}
		cp1, err := database.LoadTrafficCheckpoint(db, pending1.Instance, false)
		if err != nil || !cp1.Exists || cp1.LastBatchID != pending1.ID || cp1.LastDigest != sample1.Digest || cp1.Status != model.TrafficCheckpointActive {
			t.Fatalf("batch1 checkpoint = %+v err=%v", cp1, err)
		}
		var clientCount int64
		if err := db.Model(&model.Client{}).Count(&clientCount).Error; err != nil || clientCount != 1 {
			t.Fatalf("batch1 settle changed client rows: count=%d err=%v", clientCount, err)
		}

		// New connection with the renamed same stable ID; Sample batch2 must
		// capture the new name and the same ID, then commit while ACK is lost.
		newSocks := iv306aStartClientCore(t, inboundPort, uuid)
		newConn := iv306aOpenSocks(t, newSocks, echoPort)
		up2, down2 := newConn.exchange(t, "b2")
		if up2 != 3 || down2 != 4 {
			t.Fatalf("batch2 asymmetric echo bytes = %d/%d, want 3/4", up2, down2)
		}
		iv306aWaitSession(t, corePtr, newName, uint64(alice.Id))
		sample2, err := acc.Sample(tracker, db, opts)
		if err != nil {
			t.Fatalf("sample batch2: %v", err)
		}
		if !sample2.Persisted || sample2.ReusedExisting || sample2.AlreadyCommitted || sample2.DBUnavailable {
			t.Fatalf("sample batch2 result = %+v", sample2)
		}
		pending2, ok := tracker.PendingTrafficBatch()
		if !ok || pending2.Instance != pending1.Instance || pending2.ID != sample2.BatchID || pending2.ID <= pending1.ID {
			t.Fatalf("batch2 pending = %+v ok=%v sample=%+v", pending2, ok, sample2)
		}
		deltas2 := v7b6UserDeltas(t, pending2, uint64(alice.Id))
		if len(deltas2) != 1 || deltas2[0].Name != newName || deltas2[0].Up != 3 || deltas2[0].Down != 4 {
			t.Fatalf("batch2 sampled user deltas = %+v, want one new-name 3/4", deltas2)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("sample batch2 did not persist exactly one spool entry")
		}

		// Commit succeeds, then the post-commit ACK/cleanup path is lost.
		prevHook := trafficAccountingAfterCommitHook
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error {
			return errors.New("injected post-commit ACK loss")
		}
		lostResults, lostErr := acc.Settle(tracker, db)
		trafficAccountingAfterCommitHook = prevHook
		if lostErr == nil || !strings.Contains(lostErr.Error(), "injected post-commit ACK loss") {
			t.Fatalf("post-commit ACK-loss Settle = results:%+v err:%v", lostResults, lostErr)
		}
		usageAfterCommit, err := database.LoadClientUsage(db, []uint{alice.Id})
		if err != nil || usageAfterCommit[alice.Id].TotalUp != 6 || usageAfterCommit[alice.Id].TotalDown != 8 {
			t.Fatalf("committed-but-ACK-lost usage = %+v err=%v, want total 6/8", usageAfterCommit[alice.Id], err)
		}
		if pending, ok := tracker.PendingTrafficBatch(); !ok || pending.ID != pending2.ID {
			t.Fatalf("pending batch after lost ACK = %+v ok=%v, want batch %d", pending, ok, pending2.ID)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("spool entry removed despite lost ACK")
		}
		cp2, err := database.LoadTrafficCheckpoint(db, pending2.Instance, false)
		if err != nil || !cp2.Exists || cp2.LastBatchID != pending2.ID || cp2.LastDigest != sample2.Digest || cp2.Status != model.TrafficCheckpointActive {
			t.Fatalf("batch2 committed watermark = %+v err=%v", cp2, err)
		}
		if got := v7b6UserStatTraffic(t, db, alice.Id, true); got != 6 {
			t.Fatalf("stable-id up history after batch2 commit = %d, want 3+3=6", got)
		}
		if got := v7b6UserStatTraffic(t, db, alice.Id, false); got != 8 {
			t.Fatalf("stable-id down history after batch2 commit = %d, want 4+4=8", got)
		}
		if got := v7b6LegacyUserNameHistoryCount(t, db, oldName, newName); got != 0 {
			t.Fatalf("post-commit wrote name-keyed user history rows: %d", got)
		}

		// Replay proves the committed watermark/digest, ACKs exactly once, and
		// never double counts usage or history.
		replayed, err := acc.Settle(tracker, db)
		requireSettled("batch2 replay", replayed, pending2, sample2.Digest, err, true)
		if _, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending batch still present after replayed ACK")
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry still present after replayed ACK")
		}
		if tracker.AckTrafficBatch(pending2.ID) {
			t.Fatal("duplicate ACK after replayed ACK unexpectedly returned true")
		}
		usageFinal, err := database.LoadClientUsage(db, []uint{alice.Id})
		if err != nil || usageFinal[alice.Id].TotalUp != 6 || usageFinal[alice.Id].TotalDown != 8 || usageFinal[alice.Id].BaseUp != 0 || usageFinal[alice.Id].BaseDown != 0 {
			t.Fatalf("final usage = %+v err=%v, want total 6/8 base 0/0", usageFinal[alice.Id], err)
		}
		if got := v7b6UserStatTraffic(t, db, alice.Id, true); got != 6 {
			t.Fatalf("stable-id up history after replay = %d, want 6", got)
		}
		if got := v7b6UserStatTraffic(t, db, alice.Id, false); got != 8 {
			t.Fatalf("stable-id down history after replay = %d, want 8", got)
		}
		if got := v7b6LegacyUserNameHistoryCount(t, db, oldName, newName); got != 0 {
			t.Fatalf("replay wrote name-keyed user history rows: %d", got)
		}
		cpFinal, err := database.LoadTrafficCheckpoint(db, pending2.Instance, false)
		if err != nil || !cpFinal.Exists || cpFinal.LastBatchID != pending2.ID || cpFinal.LastDigest != sample2.Digest {
			t.Fatalf("final checkpoint = %+v err=%v", cpFinal, err)
		}
		var finalClient model.Client
		if err := db.First(&finalClient, alice.Id).Error; err != nil || finalClient.Name != newName || finalClient.Id != alice.Id {
			t.Fatalf("stable client after rename/settle = %+v err=%v, want id=%d name=%s", finalClient, err, alice.Id, newName)
		}
	})
}
