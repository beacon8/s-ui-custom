package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/sagernet/sing-box/adapter"
	"gorm.io/gorm"
)

func explicitTrafficFixture261(t *testing.T, db *gorm.DB) (*TrafficAccounting, *core.SessionTracker, model.Client) {
	t.Helper()
	c := model.Client{Name: "same-source-261", Enable: true}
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
	tracker := core.NewSessionTracker()
	seedSameNamedSource256(t, tracker, c.Name, uint64(c.Id))
	return acc, tracker, c
}

func requireTrafficAudit261(t *testing.T, db *gorm.DB, sample TrafficAccountingSampleResult, c model.Client, wantUp, wantDown int64) {
	t.Helper()
	tag := fmt.Sprintf("%s/%d/%d:%q", sample.Instance, sample.BatchID, c.Id, c.Name)
	if up, down := statsRetentionSum(t, db, "traffic_unverified", tag); up != wantUp || down != wantDown {
		t.Fatalf("unverified batch audit %s = %d/%d, want %d/%d", tag, up, down, wantUp, wantDown)
	}
}

func TestExplicitTrafficBatchSettlement261(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, tracker, c := explicitTrafficFixture261(t, db)
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		sample, err := acc.Sample(tracker, db, opts)
		if err != nil || !sample.Persisted || sample.ACKed {
			t.Fatalf("sample = %+v, err = %v", sample, err)
		}
		pending, ok := tracker.PendingTrafficBatch()
		id := uint64(c.Id)
		wantConfirmed := []core.UserTrafficDelta{{ClientID: id, Name: c.Name, Up: 7, Down: 10}}
		wantUnverified := []core.UserTrafficDelta{{ClientID: id, Name: c.Name, Up: 28, Down: 32}}
		unverified, err := unverifiedTrafficUsers(pending)
		if !ok || err != nil || !slices.Equal(pending.ConfirmedUsers(), wantConfirmed) || !slices.Equal(unverified, wantUnverified) ||
			!slices.Equal(pending.Unmanaged, []core.TagTraffic{{Tag: c.Name, Up: 23, Down: 29}}) || trafficBatchDigest(pending) != sample.Digest {
			t.Fatalf("pending = %+v, unverified = %+v, err = %v", pending, unverified, err)
		}
		changed := tracker.ReadTrafficBatch()
		changed.UserSources.Confirmed[0].Up++
		if trafficBatchDigest(changed) == sample.Digest || !reflect.DeepEqual(tracker.ReadTrafficBatch(), pending) {
			t.Fatal("confirmation must be immutable and included in the digest")
		}
		entryPath := acc.spool.entryPath(sample.Instance, sample.BatchID)
		raw, err := os.ReadFile(entryPath)
		if err != nil {
			t.Fatal(err)
		}
		checkpoint := func() database.TrafficCheckpointState {
			t.Helper()
			cp, err := database.LoadTrafficCheckpoint(db, sample.Instance, false)
			if err != nil {
				t.Fatal(err)
			}
			return cp
		}
		before := checkpoint()
		oldBeforeCommit, oldBeforeACK := trafficAccountingBeforeCommitHook, trafficAccountingBeforeACKHook
		t.Cleanup(func() {
			trafficAccountingBeforeCommitHook = oldBeforeCommit
			trafficAccountingBeforeACKHook = oldBeforeACK
		})
		rollback := errors.New("261 force rollback after all writes")
		trafficAccountingBeforeCommitHook = func(tx *gorm.DB) error {
			requireTrafficAudit261(t, tx, sample, c, 28, 32)
			return rollback
		}
		settled, err := acc.Settle(tracker, db)
		trafficAccountingBeforeCommitHook = oldBeforeCommit
		if !errors.Is(err, rollback) || len(settled) != 0 || checkpoint() != before || !reflect.DeepEqual(tracker.ReadTrafficBatch(), pending) {
			t.Fatalf("rollback settlements = %+v, err = %v", settled, err)
		}
		requireUsage(t, db, c.Id, 0, 0, "261 rollback")
		requireTrafficAudit261(t, db, sample, c, 0, 0)
		if count := statsRetentionCount(t, db, "client") + statsRetentionCount(t, db, "user"); count != 0 {
			t.Fatalf("rollback wrote optional history: rows = %d", count)
		}
		repeated, err := acc.Sample(tracker, db, TrafficAccountingSampleOptions{BucketSeconds: 1})
		if err != nil || !repeated.ReusedExisting || repeated.BatchID != sample.BatchID || repeated.Digest != sample.Digest {
			t.Fatalf("repeat sample = %+v, err = %v", repeated, err)
		}
		if repeatedRaw, err := os.ReadFile(entryPath); err != nil || !bytes.Equal(raw, repeatedRaw) {
			t.Fatalf("repeat rewrote the spool file: %v", err)
		}

		ackLost := errors.New("261 lose ACK after commit and spool removal")
		trafficAccountingBeforeACKHook = func(*trafficSpoolEntry) error { return ackLost }
		_, err = acc.Settle(tracker, db)
		trafficAccountingBeforeACKHook = oldBeforeACK
		if !errors.Is(err, ackLost) || spoolEntryCount(t, acc) != 0 || !reflect.DeepEqual(tracker.ReadTrafficBatch(), pending) {
			t.Fatalf("ACK loss did not leave only the in-memory pending batch: %v", err)
		}
		if cp := checkpoint(); cp.LastBatchID != sample.BatchID || cp.LastDigest != sample.Digest {
			t.Fatalf("checkpoint = %+v", cp)
		}
		acc, err = NewTrafficAccounting(acc.spool.dir)
		if err != nil {
			t.Fatal(err)
		}
		recovered, err := acc.Sample(tracker, db, opts)
		if err != nil || !recovered.ACKed || !recovered.AlreadyCommitted || recovered.Digest != sample.Digest {
			t.Fatalf("reopen = %+v, err = %v", recovered, err)
		}
		if replay, err := acc.Settle(tracker, db); err != nil || len(replay) != 0 {
			t.Fatalf("replay = %+v, err = %v", replay, err)
		}
		for round := uint64(1); round <= 2; round++ {
			empty, err := acc.Sample(tracker, db, opts)
			if err != nil || empty.BatchID != sample.BatchID+round {
				t.Fatalf("empty sample %d = %+v, err = %v", round, empty, err)
			}
			if batch, ok := tracker.PendingTrafficBatch(); !ok || batch.UserSources != nil || len(batch.Users)+len(batch.Unmanaged)+len(batch.Inbound)+len(batch.Outbound) != 0 {
				t.Fatalf("empty batch %d = %+v", round, batch)
			}
			if result, err := acc.Settle(tracker, db); err != nil || len(result) != 1 || !result[0].ACKed || result[0].HistoryRows != 0 || result[0].Usage.InputEntries != 0 {
				t.Fatalf("empty settlement %d = %+v, err = %v", round, result, err)
			}
		}
		requireUsage(t, db, c.Id, 7, 10, "261 settled")
		requireTrafficAudit261(t, db, sample, c, 28, 32)
		if count := statsRetentionCount(t, db, "traffic_unverified"); count != 2 {
			t.Fatalf("audit was duplicated: rows = %d", count)
		}
		if up, down := statsRetentionSum(t, db, "client", statsClientTag(id)); up != 7 || down != 10 {
			t.Fatalf("client history = %d/%d", up, down)
		}
		if up, down := statsRetentionSum(t, db, "user", c.Name); up != 23 || down != 29 {
			t.Fatalf("name history = %d/%d", up, down)
		}
		t.Log("confirmed 7/10, unverified audit 28/32, name history 23/29 after rollback, repeat, ACK loss/reopen and two empty rounds")
	})
}

func TestExplicitTrafficBatchOldSpool261(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		entry := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			EnableTraffic: true, CyclesKnown: true,
			Batch: core.TrafficBatch{
				Instance: "legacy-261", ID: 1, SampledAt: 1700000000123,
				Users:     []core.UserTrafficDelta{{ClientID: 42, Name: "legacy-name", Up: 35, Down: 42}},
				Unmanaged: []core.TagTraffic{{Tag: "legacy-name", Up: 23, Down: 29}},
			},
		})
		const legacyDigest = "ce3160c7434fdee8c05a1252e965fb6c8cc19129553d0145cd000234d767a175"
		if entry.BatchDigest != legacyDigest {
			t.Fatalf("legacy digest changed: %s", entry.BatchDigest)
		}
		path := acc.spool.entryPath(entry.Instance, entry.BatchID)
		raw, err := os.ReadFile(path)
		if err != nil || bytes.Contains(raw, []byte("userSources")) {
			t.Fatalf("legacy spool read/source evidence: %v", err)
		}
		acc, err = NewTrafficAccounting(acc.spool.dir)
		if err != nil {
			t.Fatal(err)
		}
		if result, err := acc.Settle(nil, db); !errors.Is(err, ErrTrafficUserSourcesUnknown) || len(result) != 0 {
			t.Fatalf("ambiguous legacy entry = %+v, err = %v", result, err)
		}
		if cp, err := database.LoadTrafficCheckpoint(db, entry.Instance, false); err != nil || cp.Exists {
			t.Fatalf("ambiguous legacy checkpoint = %+v, err = %v", cp, err)
		}
		if recoveredRaw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, recoveredRaw) {
			t.Fatalf("ambiguous legacy original was modified: %v", err)
		}
		if count := statsRetentionCount(t, db, "traffic_unverified") + statsRetentionCount(t, db, "user"); count != 0 {
			t.Fatalf("ambiguous legacy entry produced stats: %d", count)
		}
		// Emulate recovery where the old binary committed and lost its response.
		if err := database.CreateTrafficCheckpoint(db, entry.Instance, entry.BatchID, legacyDigest, 1700000000); err != nil {
			t.Fatal(err)
		}
		if result, err := acc.Settle(nil, db); err != nil || len(result) != 1 || !result[0].AlreadyCommitted || !result[0].RemovedEntry {
			t.Fatalf("legacy committed replay = %+v, err = %v", result, err)
		}
		if count := statsRetentionCount(t, db, "traffic_unverified") + statsRetentionCount(t, db, "user"); count != 0 {
			t.Fatalf("legacy committed replay produced stats: %d", count)
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			EnableTraffic: true, CyclesKnown: true,
			Batch: core.TrafficBatch{
				Instance: entry.Instance, ID: 2, SampledAt: entry.Batch.SampledAt,
				Unmanaged: entry.Batch.Unmanaged,
			},
		})
		if result, err := acc.Settle(nil, db); err != nil || len(result) != 1 || result[0].AlreadyCommitted || result[0].Usage.InputEntries != 0 {
			t.Fatalf("legacy name-only replay = %+v, err = %v", result, err)
		}
		if up, down := statsRetentionSum(t, db, "user", "legacy-name"); up != 23 || down != 29 {
			t.Fatalf("legacy name-only history = %d/%d", up, down)
		}
		t.Log("legacy digest unchanged, ambiguous pending bytes recoverable, committed replay and name-only entries compatible")
	})
}

func TestExplicitTrafficBatchOverflow261(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, tracker, c := explicitTrafficFixture261(t, db)
		const bucketSeconds = int64(60)
		sample, err := acc.Sample(tracker, db, TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: bucketSeconds})
		if err != nil {
			t.Fatal(err)
		}
		pending, ok := tracker.PendingTrafficBatch()
		if !ok {
			t.Fatal("missing pending batch")
		}
		sec := pending.SampledAt / 1000
		row := model.Stats{Resource: "client", Tag: statsClientTag(uint64(c.Id)), DateTime: sec - sec%bucketSeconds, Direction: true, Traffic: math.MaxInt64 - 1}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		before, err := database.LoadTrafficCheckpoint(db, sample.Instance, false)
		if err != nil {
			t.Fatal(err)
		}
		result, err := acc.Settle(tracker, db)
		if err == nil || !strings.Contains(err.Error(), "overflows int64") || len(result) != 0 || spoolEntryCount(t, acc) != 1 || !reflect.DeepEqual(tracker.ReadTrafficBatch(), pending) {
			t.Fatalf("overflow result = %+v, err = %v", result, err)
		}
		if after, err := database.LoadTrafficCheckpoint(db, sample.Instance, false); err != nil || after != before {
			t.Fatalf("overflow checkpoint = %+v, err = %v", after, err)
		}
		requireUsage(t, db, c.Id, 0, 0, "261 overflow")
		requireTrafficAudit261(t, db, sample, c, 0, 0)
		if up, down := statsRetentionSum(t, db, "client", row.Tag); up != row.Traffic || down != 0 {
			t.Fatalf("overflow changed stored history to %d/%d", up, down)
		}
	})
}

func TestExplicitTrafficBatchAuditWithoutHistory261(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		acc, tracker, c := explicitTrafficFixture261(t, db)
		anonymous := tracker.RoutedConnection(context.Background(), &capacityMemConn{readRemaining: 2}, adapter.InboundContext{Inbound: "anonymous"}, nil, nil)
		if _, err := io.ReadFull(anonymous, make([]byte, 2)); err != nil {
			t.Fatal(err)
		}
		if _, err := anonymous.Write(make([]byte, 3)); err != nil {
			t.Fatal(err)
		}
		if err := anonymous.Close(); err != nil {
			t.Fatal(err)
		}
		sample, err := acc.Sample(tracker, db, TrafficAccountingSampleOptions{BucketSeconds: 60})
		if err != nil {
			t.Fatal(err)
		}
		if result, err := acc.Settle(tracker, db); err != nil || len(result) != 1 || !result[0].ACKed || result[0].HistoryRows != 0 || result[0].HistoryBucket != 0 {
			t.Fatalf("history disabled: settlement = %+v, err = %v", result, err)
		}
		requireUsage(t, db, c.Id, 7, 10, "261 history disabled")
		requireTrafficAudit261(t, db, sample, c, 28, 32)
		if up, down := statsRetentionSum(t, db, "traffic_anonymous", fmt.Sprintf("%s/%d", sample.Instance, sample.BatchID)); up != 2 || down != 3 {
			t.Fatalf("anonymous audit = %d/%d", up, down)
		}
		if count := statsRetentionCount(t, db, "client") + statsRetentionCount(t, db, "user"); count != 0 {
			t.Fatalf("optional history written: rows = %d", count)
		}
	})
}

func TestExplicitTrafficBatchConfirmationMultiplicity261(t *testing.T) {
	item := core.UserTrafficDelta{ClientID: 42, Name: "equal-fragments", Up: 2, Down: 3}
	batch := core.TrafficBatch{
		Instance: "equal-fragments", ID: 1, Users: []core.UserTrafficDelta{item, item},
		UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{item}},
	}
	if unverified, err := unverifiedTrafficUsers(batch); err != nil || !slices.Equal(unverified, []core.UserTrafficDelta{item}) {
		t.Fatalf("equal unverified fragment = %+v, err = %v", unverified, err)
	}
	batch.UserSources.Confirmed = []core.UserTrafficDelta{item, item, item}
	if err := validateTrafficBatchPayload(batch); err == nil {
		t.Fatal("accepted more confirmations than original fragments")
	}
}
