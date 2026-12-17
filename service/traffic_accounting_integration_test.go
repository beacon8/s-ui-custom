package service

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type vlessAccountingFixture struct {
	t           *testing.T
	db          *gorm.DB
	inbound     *model.Inbound
	inboundPort int
	echoPort    int
	server      *core.Core
	tracker     *core.SessionTracker
	socks       map[string]int
}

func iv306aUsageOrigins(t *testing.T, db *gorm.DB) map[string][]core.VLESSUsageOrigin {
	t.Helper()
	tx, err := beginSnapshotRead(db)
	if err != nil {
		t.Fatalf("begin snapshot read for usage origins: %v", err)
	}
	origins := make(map[string][]core.VLESSUsageOrigin)
	if _, err := (&ConfigService{}).getConfigFromDB(tx, "", nil, origins, nil); err != nil {
		finishSnapshotRead(tx)
		t.Fatalf("collect VLESS usage origins: %v", err)
	}
	finishSnapshotRead(tx)
	return origins
}

func newVlessAccountingFixture(t *testing.T, db *gorm.DB, inbound *model.Inbound, inboundPort, echoPort int, identities map[string]uint64) *vlessAccountingFixture {
	t.Helper()
	cfgBytes, _ := iv306aEffectiveConfig(t)
	origins := iv306aUsageOrigins(t, db)
	prevCore := corePtr
	server := core.NewCore()
	server.SetClientIdentities(identities)
	// This fixture exercises managed accounting with a caller-supplied registry.
	if err := server.StartWithInboundOrigins(cfgBytes, nil, origins); err != nil {
		t.Fatalf("start VLESS loopback server: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Stop()
		corePtr = prevCore
	})
	corePtr = server
	f := &vlessAccountingFixture{
		t: t, db: db, inbound: inbound, inboundPort: inboundPort, echoPort: echoPort,
		server: server, tracker: server.GetInstance().SessionTracker(), socks: map[string]int{},
	}
	return f
}

func (f *vlessAccountingFixture) open(uuid string) *iv306aEchoConn {
	f.t.Helper()
	port, ok := f.socks[uuid]
	if !ok {
		port = iv306aStartClientCore(f.t, f.inboundPort, uuid)
		f.socks[uuid] = port
	}
	return iv306aOpenSocks(f.t, port, f.echoPort)
}

func (f *vlessAccountingFixture) reapplyIdentities(db *gorm.DB, names ...string) {
	f.t.Helper()
	identity := iv306aIdentityMap(f.t, db, names...)
	f.server.SetClientIdentities(identity)
	origins := iv306aUsageOrigins(f.t, db)
	if handled, err := f.server.UpdateInboundUsersWithOrigins(iv306aInboundJSON(f.t, f.inbound.Tag), origins[f.inbound.Tag]); err != nil || !handled {
		f.t.Fatalf("apply inbound identities: handled=%v err=%v", handled, err)
	}
}

func requireUsage(t *testing.T, db *gorm.DB, id uint, up, down int64, context string) {
	t.Helper()
	usage, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatal(err)
	}
	row, ok := usage[id]
	if !ok {
		t.Fatalf("%s: usage row for client %d missing", context, id)
	}
	if row.TotalUp != up || row.TotalDown != down {
		t.Fatalf("%s: usage for client %d = %d/%d, want %d/%d", context, id, row.TotalUp, row.TotalDown, up, down)
	}
}

func spoolEntrySnapshot(t *testing.T, acc *TrafficAccounting) []trafficSpoolEntry {
	t.Helper()
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	entries, err := acc.spool.loadEntries()
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestTrafficAccountingRealVlessEndToEndBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := iv306aSetupDB(t)
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		echoPort := iv306aStartEcho(t)
		const uuidAlice = "b831381d-6324-4d53-ad4f-8cda48b30811"
		const uuidBob = "22222222-2222-4222-8222-222222222222"
		const uuidLegacy = "33333333-3333-4333-8333-333333333333"
		const uuidAlice2 = "11111111-2222-3333-4444-555555555555"
		alice := iv306aCreateVLESSClient(t, db, "alice", uuidAlice, inbound.Id)
		bob := iv306aCreateVLESSClient(t, db, "bob", uuidBob, inbound.Id)
		legacy := iv306aCreateVLESSClient(t, db, "legacy", uuidLegacy, inbound.Id)
		f := newVlessAccountingFixture(t, db, inbound, inboundPort, echoPort, map[string]uint64{
			"alice": uint64(alice.Id), "bob": uint64(bob.Id),
		})
		connA1 := f.open(uuidAlice)
		connB1 := f.open(uuidBob)
		connL1 := f.open(uuidLegacy)
		up, down := connA1.exchange(t, "a1")
		if up != 3 || down != 4 {
			t.Fatalf("asymmetric fixture bytes = %d/%d, want 3/4", up, down)
		}
		connB1.exchange(t, "b1")
		connL1.exchange(t, "l1")
		iv306aWaitSession(t, f.server, "alice", uint64(alice.Id))
		iv306aWaitSession(t, f.server, "bob", uint64(bob.Id))
		iv306aWaitSession(t, f.server, "legacy", 0)

		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		res, err := acc.Sample(f.tracker, db, opts)
		if err != nil {
			t.Fatalf("sample batch1: %v", err)
		}
		if !res.Persisted || res.ReusedExisting || res.AlreadyCommitted || res.DBUnavailable || !res.PreviousKnown || !res.CyclesKnown {
			t.Fatalf("sample batch1 result = %+v", res)
		}
		if !f.tracker.TrafficBatchMode() {
			t.Fatal("Sample did not switch tracker into batch mode via ReadTrafficBatch")
		}
		pending1, ok := f.tracker.PendingTrafficBatch()
		if !ok || pending1.Instance != res.Instance || pending1.ID != res.BatchID {
			t.Fatalf("pending after sample = %+v ok=%v, res=%+v", pending1, ok, res)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("sample did not persist exactly one spool entry")
		}
		// Not yet settled: DB usage/history/checkpoint must be untouched and
		// tracker pending is not acknowledged.
		requireUsage(t, db, alice.Id, 0, 0, "before settle alice")
		requireUsage(t, db, bob.Id, 0, 0, "before settle bob")
		requireUsage(t, db, legacy.Id, 0, 0, "before settle legacy")
		var statCount int64
		_ = db.Model(&model.Stats{}).Count(&statCount).Error
		if statCount != 0 {
			t.Fatalf("history rows before settle = %d", statCount)
		}
		cp, err := database.LoadTrafficCheckpoint(db, pending1.Instance, false)
		if err != nil || !cp.Exists || cp.LastBatchID != 0 || cp.LastDigest != "" || cp.Status != model.TrafficCheckpointActive {
			t.Fatalf("zero-watermark checkpoint before settle = %+v err=%v", cp, err)
		}

		// Re-sampling the same pending batch with different options/time reuses
		// the immutable first entry (original options and sample time).
		resAgain, err := acc.Sample(f.tracker, db, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 3600})
		if err != nil || !resAgain.ReusedExisting || resAgain.Digest != res.Digest || spoolEntryCount(t, acc) != 1 {
			t.Fatalf("re-sample result = %+v err=%v entries=%d", resAgain, err, spoolEntryCount(t, acc))
		}
		stored := spoolEntrySnapshot(t, acc)
		if len(stored) != 1 || !stored[0].EnableTraffic || stored[0].BucketSeconds != 60 || stored[0].Batch.SampledAt != pending1.SampledAt {
			t.Fatalf("stored entry options/time changed on replay: %+v", stored)
		}

		results, err := acc.Settle(f.tracker, db)
		if err != nil {
			t.Fatalf("settle batch1: %v", err)
		}
		if len(results) != 1 || !results[0].ACKed || !results[0].RemovedEntry || results[0].AlreadyCommitted {
			t.Fatalf("settle batch1 results = %+v", results)
		}
		if _, ok := f.tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending batch still present after committed ACK")
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry not removed after committed ACK")
		}
		requireUsage(t, db, alice.Id, 3, 4, "after batch1 alice")
		requireUsage(t, db, bob.Id, 3, 4, "after batch1 bob")
		requireUsage(t, db, legacy.Id, 0, 0, "unmanaged legacy must never bill same-name client")
		cp, err = database.LoadTrafficCheckpoint(db, pending1.Instance, false)
		if err != nil || !cp.Exists || cp.LastBatchID != pending1.ID || cp.LastDigest != res.Digest {
			t.Fatalf("checkpoint after batch1 = %+v err=%v", cp, err)
		}
		// History includes inbound/outbound, stable-id managed clients, and
		// display-labeled Unmanaged traffic kept separate.
		var userLegacy model.Stats
		if err := db.Where("resource = ? AND tag = ? AND direction = ?", "user", "legacy", true).First(&userLegacy).Error; err != nil {
			t.Fatalf("unmanaged legacy history row missing: %v", err)
		}
		if userLegacy.Traffic != 3 {
			t.Fatalf("unmanaged legacy history up = %d, want 3", userLegacy.Traffic)
		}
		var bucketRow model.Stats
		if err := db.Where("resource = ? AND tag = ? AND direction = ?", statsClientResource, statsClientTag(uint64(alice.Id)), true).First(&bucketRow).Error; err != nil {
			t.Fatal(err)
		}
		wantBucket := pending1.SampledAt/1000 - (pending1.SampledAt/1000)%60
		if bucketRow.DateTime != wantBucket {
			t.Fatalf("history bucket = %d, want first-sampled bucket %d", bucketRow.DateTime, wantBucket)
		}

		// ---- ACK lost after commit with a real tracker: retry proves committed,
		// removes spool and acknowledges the same pending batch exactly once.
		connA1.exchange(t, "a2")
		if _, err := acc.Sample(f.tracker, db, opts); err != nil {
			t.Fatalf("sample batch2: %v", err)
		}
		pending2, ok := f.tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("missing pending batch2")
		}
		prevHook := trafficAccountingAfterCommitHook
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return errors.New("injected post-commit crash") }
		if _, err := acc.Settle(f.tracker, db); err == nil || !strings.Contains(err.Error(), "injected post-commit crash") {
			trafficAccountingAfterCommitHook = prevHook
			t.Fatalf("post-commit fault err = %v", err)
		}
		trafficAccountingAfterCommitHook = prevHook
		requireUsage(t, db, alice.Id, 6, 8, "committed batch2 despite lost ACK")
		if pending, ok := f.tracker.PendingTrafficBatch(); !ok || pending.ID != pending2.ID {
			t.Fatalf("pending batch2 changed after commit/lost ACK: %+v ok=%v", pending, ok)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("spool entry lost before verification")
		}
		results, err = acc.Settle(f.tracker, db)
		if err != nil || len(results) != 1 || !results[0].AlreadyCommitted || !results[0].ACKed || !results[0].RemovedEntry {
			t.Fatalf("ACK-loss retry results = %+v err=%v", results, err)
		}
		if _, ok := f.tracker.PendingTrafficBatch(); ok {
			t.Fatal("pending batch2 still present after proved ACK")
		}
		requireUsage(t, db, alice.Id, 6, 8, "ACK-loss retry must not double bill")

		// ---- rename keeps stable id; old and new display names merge into the
		// same ID in one batch; Unmanaged stays separate from billing.
		var rawAlice model.Client
		if err := db.First(&rawAlice, alice.Id).Error; err != nil {
			t.Fatal(err)
		}
		renamePayload := map[string]any{
			"id": rawAlice.Id, "name": "alice-renamed", "enable": true, "remark": rawAlice.Remark,
			"uuid": rawAlice.UUID, "config": json.RawMessage(rawAlice.Config),
			"inbounds": []uint{inbound.Id}, "links": []map[string]string{},
		}
		renameData, _ := json.Marshal(renamePayload)
		tx := db.Begin()
		if _, err := (&ClientService{}).Save(tx, "edit", renameData, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("rename alice: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		f.reapplyIdentities(db, "alice-renamed", "bob")
		connA1.exchange(t, "a3") // old session keeps old captured name/id
		connA2 := f.open(uuidAlice)
		connA2.exchange(t, "a3") // new session captures new name, same id
		iv306aWaitSession(t, f.server, "alice-renamed", uint64(alice.Id))
		if _, err := acc.Sample(f.tracker, db, opts); err != nil {
			t.Fatalf("sample rename batch: %v", err)
		}
		results, err = acc.Settle(f.tracker, db)
		if err != nil || len(results) != 1 || !results[0].ACKed {
			t.Fatalf("settle rename batch = %+v err=%v", results, err)
		}
		if results[0].Usage.AssignedUp != 6 || results[0].Usage.AssignedDown != 8 {
			t.Fatalf("rename batch usage = %+v, want 6/8 merged under one id", results[0].Usage)
		}
		requireUsage(t, db, alice.Id, 12, 16, "rename batch merged two names under same id")

		// ---- delete old id, recreate same name with new id; old sessions keep
		// old id and are reported unassigned, new id gets only its own bytes.
		tx = db.Begin()
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{alice.Id}); err != nil {
			tx.Rollback()
			t.Fatalf("delete alice: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		alice2 := iv306aCreateVLESSClient(t, db, "alice-renamed", uuidAlice2, inbound.Id)
		if alice2.Id == alice.Id {
			t.Fatalf("recreated client reused id %d", alice.Id)
		}
		f.reapplyIdentities(db, "alice-renamed", "bob")
		connA3 := f.open(uuidAlice2)
		connA3.exchange(t, "n1")
		iv306aWaitSession(t, f.server, "alice-renamed", uint64(alice2.Id))
		connA1.exchange(t, "o1") // deleted old id session
		connA2.exchange(t, "o2") // deleted old id session
		connA3.exchange(t, "n2") // new id
		if _, err := acc.Sample(f.tracker, db, opts); err != nil {
			t.Fatalf("sample recreate batch: %v", err)
		}
		results, err = acc.Settle(f.tracker, db)
		if err != nil || len(results) != 1 || !results[0].ACKed {
			t.Fatalf("settle recreate batch = %+v err=%v", results, err)
		}
		if results[0].Usage.UnassignedClients != 1 || results[0].Usage.UnassignedUp != 6 || results[0].Usage.UnassignedDown != 8 {
			t.Fatalf("deleted id unassigned report = %+v, want 1 client 6/8", results[0].Usage)
		}
		if _, exists := iv306aUsage(t, db, alice.Id); exists {
			t.Fatalf("deleted id %d gained orphan usage row", alice.Id)
		}
		requireUsage(t, db, alice2.Id, 6, 8, "recreated same name only gets its own bytes")
		var orphan int64
		if err := db.Table("client_usage AS cu").Joins("LEFT JOIN clients AS c ON c.id = cu.client_id").Where("c.id IS NULL").Count(&orphan).Error; err != nil {
			t.Fatal(err)
		}
		if orphan != 0 {
			t.Fatalf("orphan usage rows = %d", orphan)
		}
		requireUsage(t, db, legacy.Id, 0, 0, "legacy stays unbilled")

		// ---- empty batch advances sequence/checkpoint without bytes.
		beforeStats := int64(0)
		_ = db.Model(&model.Stats{}).Count(&beforeStats).Error
		resEmpty, err := acc.Sample(f.tracker, db, opts)
		if err != nil || !resEmpty.Persisted {
			t.Fatalf("sample empty batch = %+v err=%v", resEmpty, err)
		}
		pendingEmpty, ok := f.tracker.PendingTrafficBatch()
		if !ok || pendingEmpty.ID != resEmpty.BatchID {
			t.Fatalf("empty pending batch = %+v ok=%v", pendingEmpty, ok)
		}
		if len(pendingEmpty.Users) != 0 || len(pendingEmpty.Inbound) != 0 || len(pendingEmpty.Outbound) != 0 || len(pendingEmpty.Unmanaged) != 0 {
			t.Fatalf("expected all-empty batch, got %+v", pendingEmpty)
		}
		results, err = acc.Settle(f.tracker, db)
		if err != nil || len(results) != 1 || !results[0].ACKed || results[0].HistoryRows != 0 {
			t.Fatalf("settle empty batch = %+v err=%v", results, err)
		}
		cp, _ = database.LoadTrafficCheckpoint(db, pendingEmpty.Instance, false)
		if cp.LastBatchID != pendingEmpty.ID || cp.LastDigest != resEmpty.Digest {
			t.Fatalf("empty batch checkpoint = %+v", cp)
		}
		afterStats := int64(0)
		_ = db.Model(&model.Stats{}).Count(&afterStats).Error
		if afterStats != beforeStats {
			t.Fatalf("empty batch changed history %d -> %d", beforeStats, afterStats)
		}

		// ---- DB unavailable at sample, new traffic arrives while pending retry,
		// then DB recovers: first batch commits only first window; next batch
		// carries bytes arrived during outage; ACK is only for committed batch.
		connB1.exchange(t, "b2")
		// Use nil db to force DBUnavailable/unknown cycles like a broken database.
		resDown, err := acc.Sample(f.tracker, nil, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60})
		if err != nil || !resDown.Persisted || !resDown.DBUnavailable || resDown.CyclesKnown {
			t.Fatalf("sample with db down = %+v err=%v", resDown, err)
		}
		pendingDown, ok := f.tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("missing pending batch while db down")
		}
		if gotUp, gotDown := iv306aBatchSum(pendingDown, uint64(bob.Id)); gotUp != 3 || gotDown != 4 {
			t.Fatalf("pending down batch bob = %d/%d, want 3/4", gotUp, gotDown)
		}
		connB1.exchange(t, "b3") // arrives while old pending unconfirmed
		rerod, ok := f.tracker.PendingTrafficBatch()
		if !ok || rerod.ID != pendingDown.ID {
			t.Fatalf("pending changed while retrying: %+v ok=%v", rerod, ok)
		}
		results, err = acc.Settle(f.tracker, db)
		if err != nil || len(results) != 1 || !results[0].ACKed {
			t.Fatalf("settle unknown-cycle pending after db recovery = %+v err=%v", results, err)
		}
		requireUsage(t, db, bob.Id, 6, 8, "first outage window committed once")
		if _, err := acc.Sample(f.tracker, db, opts); err != nil {
			t.Fatalf("sample post-outage batch: %v", err)
		}
		results, err = acc.Settle(f.tracker, db)
		if err != nil || len(results) != 1 || !results[0].ACKed {
			t.Fatalf("settle post-outage batch = %+v err=%v", results, err)
		}
		requireUsage(t, db, bob.Id, 9, 12, "bytes arrived during retry committed in next batch")

		// ---- disk write failure at spool persistence: Sample errors, the
		// pending tracker batch is retained (not ACKed/cleared), and a retry
		// persists the same immutable batch before settlement.
		connB1.exchange(t, "b4")
		prevWriteHook := trafficAccountingSpoolWriteHook
		trafficAccountingSpoolWriteHook = func() error { return errors.New("injected disk write failure") }
		_, err = acc.Sample(f.tracker, db, opts)
		trafficAccountingSpoolWriteHook = prevWriteHook
		if err == nil || !strings.Contains(err.Error(), "injected disk write failure") {
			t.Fatalf("spool write failure err = %v", err)
		}
		pendingWriteFail, ok := f.tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("spool write failure cleared tracker pending batch")
		}
		if gotUp, gotDown := iv306aBatchSum(pendingWriteFail, uint64(bob.Id)); gotUp != 3 || gotDown != 4 {
			t.Fatalf("pending batch after write failure = %d/%d, want 3/4", gotUp, gotDown)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool entry persisted despite injected write failure")
		}
		requireUsage(t, db, bob.Id, 9, 12, "write failure must not write or ACK")
		res, err = acc.Sample(f.tracker, db, opts)
		if err != nil || !res.Persisted || res.BatchID != pendingWriteFail.ID || spoolEntryCount(t, acc) != 1 {
			t.Fatalf("retry after write failure = %+v err=%v entries=%d", res, err, spoolEntryCount(t, acc))
		}
		results, err = acc.Settle(f.tracker, db)
		if err != nil || len(results) != 1 || !results[0].ACKed {
			t.Fatalf("settle after write failure retry = %+v err=%v", results, err)
		}
		requireUsage(t, db, bob.Id, 12, 16, "retry after write failure delivers exact bytes once")

		// ---- cross-instance ACK: a different tracker's pending batch is never
		// acknowledged by settling another instance's spool entry.
		otherTracker := newMinimalTracker(t)
		otherPending := otherTracker.ReadTrafficBatch()
		foreign := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "foreign-instance", BatchID: 9001, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, Batch: core.TrafficBatch{Instance: "foreign-instance", ID: 9001, SampledAt: 1700000000000},
		})
		_ = foreign
		results, err = acc.Settle(otherTracker, db)
		if err != nil || len(results) != 1 || results[0].ACKed {
			t.Fatalf("foreign settle results = %+v err=%v (ACKed must be false)", results, err)
		}
		pendingOther, ok := otherTracker.PendingTrafficBatch()
		if !ok || pendingOther.ID != otherPending.ID || pendingOther.Instance != otherPending.Instance {
			t.Fatalf("cross-instance settle acknowledged/cleared other tracker pending: %+v ok=%v", pendingOther, ok)
		}
		var cpForeign model.TrafficCheckpoint
		if err := db.Where("instance = ?", "foreign-instance").First(&cpForeign).Error; err != nil || cpForeign.LastBatchID != 9001 {
			t.Fatalf("foreign checkpoint = %+v err=%v", cpForeign, err)
		}
	})
}

func waitTrackerUserBytes(t *testing.T, tracker *core.SessionTracker, user string, up, down int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		snap := tracker.UserSpeedSnapshot([]string{user})
		got := snap.Users[user]
		if got.Up == up && got.Down == down {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracker bytes for %s = %d/%d, want confirmed %d/%d", user, got.Up, got.Down, up, down)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTrafficAccountingResetSamplingInterleavingRealVlessBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := iv306aSetupDB(t)
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		echoPort := iv306aStartEcho(t)
		const uuid = "55555555-5555-4555-8555-555555555555"
		client := iv306aCreateVLESSClient(t, db, "racer", uuid, inbound.Id)
		f := newVlessAccountingFixture(t, db, inbound, inboundPort, echoPort, map[string]uint64{"racer": uint64(client.Id)})
		conn := f.open(uuid)
		conn.exchange(t, "r1")
		iv306aWaitSession(t, f.server, "racer", uint64(client.Id))
		waitTrackerUserBytes(t, f.tracker, "racer", 3, 4)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 30}

		// ---- Part A: an old persisted pending batch + new unsampled tail, both
		// before the reset. The boundary must settle both before allowing reset.
		if res, err := acc.Sample(f.tracker, db, opts); err != nil || !res.Persisted || res.ReusedExisting {
			t.Fatalf("sample old pending = %+v err=%v", res, err)
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatal("expected one old pending spool entry")
		}
		conn.exchange(t, "r2")
		waitTrackerUserBytes(t, f.tracker, "racer", 6, 8)

		resetEntered := make(chan struct{})
		allowResetFinish := make(chan struct{})
		var finishOnce sync.Once
		finishReset := func() { finishOnce.Do(func() { close(allowResetFinish) }) }
		defer finishReset()
		resetDone := make(chan error, 1)
		go func() {
			resetDone <- acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error {
				close(resetEntered)
				<-allowResetFinish
				return db.Transaction(func(tx *gorm.DB) error {
					return database.ResetClientUsage(tx, []uint{client.Id})
				})
			})
		}()
		select {
		case <-resetEntered:
		case <-time.After(5 * time.Second):
			finishReset()
			t.Fatal("reset boundary did not reach reset callback")
		}
		// Before the callback commits the reset, both old pending 3/4 and the
		// new tail 3/4 are settled into the old cycle (base still 0, cycle 0).
		usage, _ := database.LoadClientUsage(db, []uint{client.Id})
		u := usage[client.Id]
		if u.TotalUp != 6 || u.TotalDown != 8 || u.BaseUp != 0 || u.BaseDown != 0 || u.Cycle != 0 || (u.TotalUp-u.BaseUp) != 6 || (u.TotalDown-u.BaseDown) != 8 {
			t.Fatalf("pre-reset boundary state = %+v, want old-cycle total 6/8 base 0 cycle 0", u)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("reset boundary left spool entries before reset callback")
		}
		if _, ok := f.tracker.PendingTrafficBatch(); ok {
			t.Fatal("reset boundary left tracker pending before reset callback")
		}
		// Traffic that arrives while the reset boundary is held is after the
		// sampling cut: it must belong to the next cycle.
		conn.exchange(t, "dr")
		waitTrackerUserBytes(t, f.tracker, "racer", 9, 12)
		sampleDone := make(chan struct {
			res TrafficAccountingSampleResult
			err error
		}, 1)
		go func() {
			res, err := acc.Sample(f.tracker, db, opts)
			sampleDone <- struct {
				res TrafficAccountingSampleResult
				err error
			}{res, err}
		}()
		select {
		case out := <-sampleDone:
			finishReset()
			t.Fatalf("Sample completed while reset boundary was held: %+v err=%v", out.res, out.err)
		case <-time.After(300 * time.Millisecond):
		}
		finishReset()
		select {
		case err := <-resetDone:
			if err != nil {
				t.Fatalf("reset boundary: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("reset boundary did not finish after release")
		}
		var sampleOut struct {
			res TrafficAccountingSampleResult
			err error
		}
		select {
		case sampleOut = <-sampleDone:
		case <-time.After(5 * time.Second):
			t.Fatal("blocked Sample did not finish after reset boundary release")
		}
		if sampleOut.err != nil || !sampleOut.res.Persisted || !sampleOut.res.CyclesKnown {
			t.Fatalf("post-reset sample = %+v err=%v", sampleOut.res, sampleOut.err)
		}
		entries := spoolEntrySnapshot(t, acc)
		if len(entries) != 1 || entries[0].SampleCycles[uint64(client.Id)] != 1 {
			t.Fatalf("sampled cycles after serialized reset = %+v", entries)
		}
		// Old 6/8 is now total=base with current period 0, cycle 1.
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		u = usage[client.Id]
		if u.TotalUp != 6 || u.TotalDown != 8 || u.BaseUp != 6 || u.BaseDown != 8 || u.Cycle != 1 || (u.TotalUp-u.BaseUp) != 0 || (u.TotalDown-u.BaseDown) != 0 {
			t.Fatalf("after reset usage = %+v, want total=base=6/8 cycle 1 current 0", u)
		}
		if _, err := acc.Settle(f.tracker, db); err != nil {
			t.Fatalf("settle during-reset batch: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		u = usage[client.Id]
		if u.TotalUp != 9 || u.TotalDown != 12 || u.BaseUp != 6 || u.BaseDown != 8 || u.Cycle != 1 || (u.TotalUp-u.BaseUp) != 3 || (u.TotalDown-u.BaseDown) != 4 {
			t.Fatalf("after during-reset traffic settle usage = %+v, want current 3/4", u)
		}
		var historyRows []model.Stats
		if err := db.Where("resource = ? AND tag = ?", statsClientResource, statsClientTag(uint64(client.Id))).Find(&historyRows).Error; err != nil {
			t.Fatal(err)
		}
		if len(historyRows) == 0 {
			t.Fatal("history rows missing for reset boundary sample with EnableTraffic=true")
		}
		for _, row := range historyRows {
			if row.DateTime%opts.BucketSeconds != 0 {
				t.Fatalf("history bucket %d not aligned to caller BucketSeconds=%d", row.DateTime, opts.BucketSeconds)
			}
		}

		// ---- Part B: repeated cycles; independent post-reset increment only
		// enters the new period, then repeated reset/empty batch advances cycle
		// without changing totals or writing history when disabled.
		conn.exchange(t, "r3")
		waitTrackerUserBytes(t, f.tracker, "racer", 12, 16)
		if err := acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				return database.ResetClientUsage(tx, []uint{client.Id})
			})
		}); err != nil {
			t.Fatalf("second cycle reset: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		u = usage[client.Id]
		if u.TotalUp != 12 || u.TotalDown != 16 || u.BaseUp != 12 || u.BaseDown != 16 || u.Cycle != 2 || (u.TotalUp-u.BaseUp) != 0 {
			t.Fatalf("second cycle reset usage = %+v, want total=base=12/16 cycle 2 current 0", u)
		}
		var statsBefore int64
		if err := db.Model(&model.Stats{}).Count(&statsBefore).Error; err != nil {
			t.Fatal(err)
		}
		// No new traffic: boundary still performs one explicit empty tail cut and
		// settles it; EnableTraffic=false must not write history.
		if err := acc.RunTrafficResetBoundary(f.tracker, db, TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}, func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				return database.ResetClientUsage(tx, []uint{client.Id})
			})
		}); err != nil {
			t.Fatalf("third empty-cycle reset: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		u = usage[client.Id]
		if u.TotalUp != 12 || u.TotalDown != 16 || u.BaseUp != 12 || u.BaseDown != 16 || u.Cycle != 3 || (u.TotalUp-u.BaseUp) != 0 {
			t.Fatalf("empty-cycle reset usage = %+v, want unchanged totals cycle 3", u)
		}
		var statsAfter int64
		if err := db.Model(&model.Stats{}).Count(&statsAfter).Error; err != nil {
			t.Fatal(err)
		}
		if statsAfter != statsBefore {
			t.Fatalf("EnableTraffic=false reset boundary wrote history %d -> %d", statsBefore, statsAfter)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("repeated reset left pending spool entries")
		}
		if _, ok := f.tracker.PendingTrafficBatch(); ok {
			t.Fatal("repeated reset left tracker pending")
		}
	})
}

func TestTrafficAccountingResetBoundaryFailureRetryAndPendingBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := iv306aSetupDB(t)
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		echoPort := iv306aStartEcho(t)
		const uuid = "77777777-7777-4777-8777-777777777777"
		client := iv306aCreateVLESSClient(t, db, "retrier", uuid, inbound.Id)
		f := newVlessAccountingFixture(t, db, inbound, inboundPort, echoPort, map[string]uint64{"retrier": uint64(client.Id)})
		conn := f.open(uuid)
		conn.exchange(t, "f1")
		iv306aWaitSession(t, f.server, "retrier", uint64(client.Id))
		waitTrackerUserBytes(t, f.tracker, "retrier", 3, 4)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		resetTx := func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				return database.ResetClientUsage(tx, []uint{client.Id})
			})
		}

		// ---- reset callback failure: tail is settled once into old period,
		// baseline does not advance, retry does not duplicate bytes.
		sentinel := errors.New("injected reset callback failure")
		if err := acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error { return sentinel }); !errors.Is(err, sentinel) {
			t.Fatalf("failing reset callback err = %v", err)
		}
		usage, _ := database.LoadClientUsage(db, []uint{client.Id})
		if u := usage[client.Id]; u.TotalUp != 3 || u.TotalDown != 4 || u.BaseUp != 0 || u.BaseDown != 0 || u.Cycle != 0 {
			t.Fatalf("failed reset callback changed baseline/usage: %+v", u)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("failed reset callback left spool entries")
		}
		if err := acc.RunTrafficResetBoundary(f.tracker, db, opts, resetTx); err != nil {
			t.Fatalf("reset retry after callback failure: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		if u := usage[client.Id]; u.TotalUp != 3 || u.TotalDown != 4 || u.BaseUp != 3 || u.BaseDown != 4 || u.Cycle != 1 || (u.TotalUp-u.BaseUp) != 0 {
			t.Fatalf("reset retry usage = %+v, want total=base=3/4 cycle 1 without duplication", u)
		}

		// ---- disk write failure leaves tracker pending; reset must not run
		// until the pending tail is persisted and settled.
		conn.exchange(t, "f2")
		waitTrackerUserBytes(t, f.tracker, "retrier", 6, 8)
		prevWriteHook := trafficAccountingSpoolWriteHook
		trafficAccountingSpoolWriteHook = func() error { return errors.New("injected reset disk write failure") }
		resetCalled := false
		err = acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error { resetCalled = true; return resetTx() })
		trafficAccountingSpoolWriteHook = prevWriteHook
		if err == nil || !strings.Contains(err.Error(), "injected reset disk write failure") {
			t.Fatalf("reset boundary with disk write failure err = %v", err)
		}
		if resetCalled {
			t.Fatal("reset callback ran despite unpersisted pending tail")
		}
		pending, ok := f.tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("disk write failure during reset boundary cleared tracker pending")
		}
		if gotUp, gotDown := iv306aBatchSum(pending, uint64(client.Id)); gotUp != 3 || gotDown != 4 {
			t.Fatalf("pending reset tail = %d/%d, want 3/4", gotUp, gotDown)
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		if u := usage[client.Id]; u.TotalUp != 3 || u.BaseUp != 3 || u.Cycle != 1 {
			t.Fatalf("disk write failure changed committed state: %+v", u)
		}
		if err := acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error { resetCalled = true; return resetTx() }); err != nil {
			t.Fatalf("reset retry after disk write failure: %v", err)
		}
		if !resetCalled {
			t.Fatal("reset callback did not run on retry")
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		if u := usage[client.Id]; u.TotalUp != 6 || u.TotalDown != 8 || u.BaseUp != 6 || u.BaseDown != 8 || u.Cycle != 2 || (u.TotalUp-u.BaseUp) != 0 {
			t.Fatalf("reset retry after disk failure usage = %+v, want total=base=6/8 cycle 2", u)
		}

		// ---- DB unavailable: boundary persists the tail, cannot settle it, so
		// reset is refused and pending remains; after DB reopen retry settles
		// exactly once then resets.
		conn.exchange(t, "f3")
		waitTrackerUserBytes(t, f.tracker, "retrier", 9, 12)
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		resetCalled = false
		err = acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error { resetCalled = true; return nil })
		if !errors.Is(err, ErrTrafficDatabaseUnavailable) {
			t.Fatalf("reset boundary with closed DB err = %v, want ErrTrafficDatabaseUnavailable", err)
		}
		if resetCalled {
			t.Fatal("reset callback ran while DB unavailable and pending could not settle")
		}
		if spoolEntryCount(t, acc) != 1 {
			t.Fatalf("DB-unavailable reset boundary spool entries = %d, want 1", spoolEntryCount(t, acc))
		}
		if _, ok := f.tracker.PendingTrafficBatch(); !ok {
			t.Fatal("DB-unavailable reset boundary lost tracker pending")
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
		resetCalled = false
		if err := acc.RunTrafficResetBoundary(f.tracker, db, opts, func() error {
			resetCalled = true
			return db.Transaction(func(tx *gorm.DB) error {
				return database.ResetClientUsage(tx, []uint{client.Id})
			})
		}); err != nil {
			t.Fatalf("reset retry after DB reopen: %v", err)
		}
		if !resetCalled {
			t.Fatal("reset callback did not run after DB reopen")
		}
		usage, _ = database.LoadClientUsage(db, []uint{client.Id})
		if u := usage[client.Id]; u.TotalUp != 9 || u.TotalDown != 12 || u.BaseUp != 9 || u.BaseDown != 12 || u.Cycle != 3 || (u.TotalUp-u.BaseUp) != 0 {
			t.Fatalf("reset retry after DB reopen usage = %+v, want total=base=9/12 cycle 3", u)
		}
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("spool still has pending after DB reopen reset")
		}
	})
}

func TestTrafficAccountingConcurrentConservationRace(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, inbound, inboundPort := iv306aSetupDB(t)
		if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		echoPort := iv306aStartEcho(t)
		const uuid = "66666666-6666-4666-8666-666666666666"
		client := iv306aCreateVLESSClient(t, db, "concurrent", uuid, inbound.Id)
		f := newVlessAccountingFixture(t, db, inbound, inboundPort, echoPort, map[string]uint64{"concurrent": uint64(client.Id)})
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		const workers = 4
		const exchangesPerWorker = 20
		conns := make([]*iv306aEchoConn, workers)
		for i := range conns {
			conns[i] = f.open(uuid)
		}
		workCh := make(chan struct{}, 1)
		stop := make(chan struct{})
		var settleErr atomic.Value
		var settleWG sync.WaitGroup
		for w := 0; w < 2; w++ {
			settleWG.Add(1)
			go func() {
				defer settleWG.Done()
				for {
					select {
					case <-stop:
						return
					case <-workCh:
						if _, err := acc.Sample(f.tracker, db, opts); err != nil {
							settleErr.Store(fmt.Errorf("sample: %w", err))
							return
						}
						if _, err := acc.Settle(f.tracker, db); err != nil {
							settleErr.Store(fmt.Errorf("settle: %w", err))
							return
						}
					}
				}
			}()
		}
		var sendWG sync.WaitGroup
		type bytesPair struct{ up, down int64 }
		pairs := make(chan bytesPair, workers)
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			sendWG.Add(1)
			go func(index int, conn *iv306aEchoConn) {
				defer sendWG.Done()
				var localUp, localDown int64
				reader := bufio.NewReader(conn.conn)
				for j := 0; j < exchangesPerWorker; j++ {
					msg := fmt.Sprintf("w%d-%02d", index, j)
					req := msg + "\n"
					_ = conn.conn.SetDeadline(time.Now().Add(5 * time.Second))
					if _, err := conn.conn.Write([]byte(req)); err != nil {
						errCh <- err
						return
					}
					reply, err := reader.ReadString('\n')
					if err != nil {
						errCh <- err
						return
					}
					if reply != msg+"!\n" {
						errCh <- fmt.Errorf("reply %q want %q", reply, msg+"!\n")
						return
					}
					localUp += int64(len(req))
					localDown += int64(len(reply))
					select {
					case workCh <- struct{}{}:
					default:
					}
				}
				pairs <- bytesPair{localUp, localDown}
			}(i, conns[i])
		}
		sendWG.Wait()
		close(stop)
		settleWG.Wait()
		close(pairs)
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("sender error: %v", err)
			}
		}
		if errVal := settleErr.Load(); errVal != nil {
			t.Fatalf("concurrent settle error: %v", errVal)
		}
		var wantUp, wantDown int64
		for pair := range pairs {
			wantUp += pair.up
			wantDown += pair.down
		}
		if wantUp <= 0 || wantDown <= 0 || wantUp == wantDown {
			t.Fatalf("asymmetric fixture bytes unexpected: %d/%d", wantUp, wantDown)
		}
		// Bounded final drain: settle any outstanding pending batch and then the
		// remainder that arrived after the last pending snapshot.
		for i := 0; i < 8; i++ {
			if _, err := acc.Sample(f.tracker, db, opts); err != nil {
				t.Fatalf("final sample %d: %v", i, err)
			}
			if _, err := acc.Settle(f.tracker, db); err != nil {
				t.Fatalf("final settle %d: %v", i, err)
			}
			usage, err := database.LoadClientUsage(db, []uint{client.Id})
			if err != nil {
				t.Fatal(err)
			}
			u := usage[client.Id]
			if u.TotalUp == wantUp && u.TotalDown == wantDown {
				break
			}
			if u.TotalUp > wantUp || u.TotalDown > wantDown {
				t.Fatalf("over-accounted traffic: got %d/%d want %d/%d", u.TotalUp, u.TotalDown, wantUp, wantDown)
			}
		}
		requireUsage(t, db, client.Id, wantUp, wantDown, "concurrent conservation")
		if spoolEntryCount(t, acc) != 0 {
			t.Fatal("concurrent run left pending spool entries")
		}
		// History totals across all batches must also conserve the same bytes.
		var histUp, histDown int64
		var upRows, downRows []model.Stats
		if err := db.Where("resource = ? AND tag = ? AND direction = ?", statsClientResource, statsClientTag(uint64(client.Id)), true).Find(&upRows).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("resource = ? AND tag = ? AND direction = ?", statsClientResource, statsClientTag(uint64(client.Id)), false).Find(&downRows).Error; err != nil {
			t.Fatal(err)
		}
		for _, row := range upRows {
			histUp += row.Traffic
		}
		for _, row := range downRows {
			histDown += row.Traffic
		}
		if histUp != wantUp || histDown != wantDown {
			t.Fatalf("history conservation = %d/%d, want %d/%d", histUp, histDown, wantUp, wantDown)
		}
	})
}

// TestTrafficAccountingSubprocessHelper is the child process entry used by the
// interruption/reopen tests. It does not share any Go memory with the parent.
func TestTrafficAccountingSubprocessHelper(t *testing.T) {
	mode := os.Getenv("SUI_TRAFFIC_HELPER_MODE")
	if mode == "" {
		t.Skip("subprocess helper")
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("child InitDB: %v", err)
	}
	db := database.GetDB()
	if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
		t.Fatalf("child AutoMigrate: %v", err)
	}
	clientID, err := strconv.ParseUint(os.Getenv("SUI_TRAFFIC_HELPER_CLIENT_ID"), 10, 64)
	if err != nil {
		t.Fatalf("child client id: %v", err)
	}
	acc, err := NewTrafficAccounting(os.Getenv("SUI_TRAFFIC_HELPER_SPOOL"))
	if err != nil {
		t.Fatalf("child spool: %v", err)
	}
	bindTrafficTargetForTest(t, acc, db)
	persistSyntheticEntry(t, acc, trafficSpoolEntry{
		Instance: "subprocess-instance", BatchID: 7001, EnableTraffic: true, BucketSeconds: 60,
		CyclesKnown: true, SampleCycles: map[uint64]int64{clientID: 0},
		Batch: core.TrafficBatch{
			Instance: "subprocess-instance", ID: 7001, SampledAt: 1700000000000,
			Inbound:     []core.TagTraffic{{Tag: "sub-in", Up: 11, Down: 12}},
			Users:       []core.UserTrafficDelta{{ClientID: clientID, Name: "subproc", Up: 11, Down: 12}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: clientID, Name: "subproc", Up: 11, Down: 12}}},
		},
	})
	if mode == "sample-only" {
		os.Exit(0)
	}
	if mode == "commit-then-die" {
		trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error {
			os.Exit(0)
			return nil
		}
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("child settle: %v", err)
		}
		os.Exit(2)
	}
	t.Fatalf("unknown helper mode %q", mode)
}

func TestTrafficAccountingSubprocessRecoverySQLite(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	spoolDir := trafficSpoolTestDir(t)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	if err := db.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
		t.Fatal(err)
	}
	client := model.Client{Name: "subproc", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: client.Id}).Error; err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	runChild := func(mode string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestTrafficAccountingSubprocessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"SUI_TRAFFIC_HELPER_MODE="+mode,
			"SUI_TRAFFIC_HELPER_SPOOL="+spoolDir,
			"SUI_TRAFFIC_HELPER_CLIENT_ID="+strconv.FormatUint(uint64(client.Id), 10),
		)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("child mode %s failed: %v\n%s", mode, err, output)
		}
	}
	reopen := func() (*gorm.DB, *TrafficAccounting) {
		t.Helper()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("reopen InitDB: %v", err)
		}
		rdb := database.GetDB()
		if err := rdb.AutoMigrate(&model.TrafficCheckpoint{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if sqlConn, err := rdb.DB(); err == nil {
				_ = sqlConn.Close()
			}
		})
		acc, err := NewTrafficAccounting(spoolDir)
		if err != nil {
			t.Fatal(err)
		}
		return rdb, acc
	}

	// ---- case 1: child samples and persists, then exits without touching DB
	runChild("sample-only")
	db, acc := reopen()
	requireUsage(t, db, client.Id, 0, 0, "child sample-only must not write DB")
	if spoolEntryCount(t, acc) != 1 {
		t.Fatalf("spool entries after child sample = %d, want 1", spoolEntryCount(t, acc))
	}
	results, err := acc.Settle(nil, db)
	if err != nil || len(results) != 1 || results[0].AlreadyCommitted || !results[0].RemovedEntry {
		t.Fatalf("parent settle after child sample = %+v err=%v", results, err)
	}
	requireUsage(t, db, client.Id, 11, 12, "parent settle after child sample")
	if spoolEntryCount(t, acc) != 0 {
		t.Fatal("spool entry left after parent settle")
	}

	// ---- case 2: child commits then dies before ledger/remove/ACK; parent
	// reopens DB and proves already committed without double billing.
	// Reset the test fixture usage and checkpoint, keep a fresh spool dir.
	spoolDir = trafficSpoolTestDir(t)
	if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", client.Id).Updates(map[string]any{
		"total_up": 0, "total_down": 0, "base_up": 0, "base_down": 0, "online_at": 0, "cycle": 0,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("instance = ?", "subprocess-instance").Delete(&model.TrafficCheckpoint{}).Error; err != nil {
		t.Fatal(err)
	}
	if sqlConn, err := db.DB(); err == nil {
		_ = sqlConn.Close()
	}
	runChild("commit-then-die")
	db, acc = reopen()
	requireUsage(t, db, client.Id, 11, 12, "child committed once before dying")
	if spoolEntryCount(t, acc) != 1 {
		t.Fatalf("spool entries after child commit-then-die = %d, want 1", spoolEntryCount(t, acc))
	}
	results, err = acc.Settle(nil, db)
	if err != nil || len(results) != 1 || !results[0].AlreadyCommitted || !results[0].RemovedEntry {
		t.Fatalf("parent recover after commit-then-die = %+v err=%v", results, err)
	}
	requireUsage(t, db, client.Id, 11, 12, "commit-then-die recovery must not double bill")
	if spoolEntryCount(t, acc) != 0 {
		t.Fatal("spool entry left after commit-then-die recovery")
	}
}
