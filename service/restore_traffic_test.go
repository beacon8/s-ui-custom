package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func protectedWriteBackup(t *testing.T, dir, name string) (string, *database.BackupManifest) {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.BuildBackup(f, ""); err != nil {
		_ = f.Close()
		t.Fatalf("BuildBackup: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	manifest, err := database.InspectBackup(path)
	if err != nil {
		t.Fatalf("InspectBackup: %v", err)
	}
	return path, manifest
}

func protectedReadLedgerBytes(t *testing.T, acc *TrafficAccounting) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(acc.spool.dir, trafficSpoolLedgerFile))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func protectedSeedBatch(t *testing.T, acc *TrafficAccounting, db *gorm.DB, client *model.Client, instance string, batchID uint64, deltas []core.UserTrafficDelta) *trafficSpoolEntry {
	t.Helper()
	entry := persistSyntheticEntry(t, acc, trafficSpoolEntry{
		Instance: instance, BatchID: batchID,
		CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(client.Id): 0},
		Batch: core.TrafficBatch{Instance: instance, ID: batchID, SampledAt: int64(batchID), Users: deltas,
			UserSources: &core.TrafficBatchUserSources{Confirmed: deltas}},
	})
	if _, err := acc.Settle(nil, db); err != nil {
		t.Fatalf("settle batch %d: %v", batchID, err)
	}
	return entry
}

func protectedSyntheticEntryFor(t *testing.T, acc *TrafficAccounting, client *model.Client, instance string, batchID uint64) trafficSpoolEntry {
	t.Helper()
	return trafficSpoolEntry{
		Instance: instance, BatchID: batchID,
		CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(client.Id): 0},
		Batch: core.TrafficBatch{Instance: instance, ID: batchID, SampledAt: int64(batchID),
			Users:       []core.UserTrafficDelta{{ClientID: uint64(client.Id), Name: client.Name, Up: 1, Down: 1}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(client.Id), Name: client.Name, Up: 1, Down: 1}}}},
	}
}

func TestTrafficProtectedRestoreRejectsOldBackupAndPassesFreshBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		client := model.Client{Name: "protected-restore-client", Enable: true}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: client.Id}).Error; err != nil {
			t.Fatal(err)
		}
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, acc, db)
		const instance = "protected-restore-instance"
		entry1 := protectedSeedBatch(t, acc, db, &client, instance, 9601,
			[]core.UserTrafficDelta{{ClientID: uint64(client.Id), Name: client.Name, Up: 5, Down: 6}})
		requireUsage(t, db, client.Id, 5, 6, "batch1 before old backup")
		backupDir := t.TempDir()
		oldPath, oldManifest := protectedWriteBackup(t, backupDir, "old.suibak")

		post := model.Client{Name: "protected-post-backup", Enable: true}
		if err := db.Create(&post).Error; err != nil {
			t.Fatal(err)
		}
		entry2 := persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: instance, BatchID: 9602,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(client.Id): 0},
			PreviousKnown: true, PreviousBatchID: 9601, PreviousDigest: entry1.BatchDigest,
			Batch: core.TrafficBatch{Instance: instance, ID: 9602, SampledAt: 9602,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(client.Id), Name: client.Name, Up: 7, Down: 8}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(client.Id), Name: client.Name, Up: 7, Down: 8}}}},
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle batch2: %v", err)
		}
		requireUsage(t, db, client.Id, 12, 14, "batch2 current")
		freshPath, freshManifest := protectedWriteBackup(t, backupDir, "fresh.suibak")
		ledgerBefore := protectedReadLedgerBytes(t, acc)

		res, err := RestoreTrafficProtectedBackupConfirmed(acc, oldPath, oldManifest)
		if err == nil {
			t.Fatal("protected restore accepted an old backup with backward checkpoints")
		}
		if !errors.Is(err, ErrTrafficRestoredSnapshot) {
			t.Fatalf("old backup restore err = %v, want ErrTrafficRestoredSnapshot", err)
		}
		if res.SafetyBackup == "" {
			t.Fatal("failed protected restore did not preserve safety backup result path")
		}
		if safetyManifest, inspectErr := database.InspectBackup(res.SafetyBackup); inspectErr != nil || safetyManifest.SchemaLayout != "s-ui-21" {
			t.Fatalf("safety backup after failed restore = %+v err=%v", safetyManifest, inspectErr)
		}
		requireUsage(t, db, client.Id, 12, 14, "old backup rollback")
		cycleRequireCheckpoint(t, db, instance, 9602, entry2.BatchDigest, "old backup rollback")
		var postCount int64
		if err := db.Model(&model.Client{}).Where("id = ?", post.Id).Count(&postCount).Error; err != nil || postCount != 1 {
			t.Fatalf("post-backup client after rollback count=%d err=%v", postCount, err)
		}
		if ledgerAfter := protectedReadLedgerBytes(t, acc); string(ledgerAfter) != string(ledgerBefore) {
			t.Fatal("failed protected restore changed traffic ledger")
		}
		// Sequence must be usable after rollback on both SQLite and PG.
		sequenceProbe := model.Client{Name: "protected-sequence-probe", Enable: true}
		if err := db.Create(&sequenceProbe).Error; err != nil {
			t.Fatalf("insert after rollback: %v", err)
		}
		if sequenceProbe.Id <= post.Id {
			t.Fatalf("sequence after rollback produced id=%d, want > %d", sequenceProbe.Id, post.Id)
		}

		okRes, err := RestoreTrafficProtectedBackupConfirmed(acc, freshPath, freshManifest)
		if err != nil {
			t.Fatalf("fresh protected restore failed: %v", err)
		}
		if okRes.SafetyBackup == "" {
			t.Fatal("fresh protected restore returned no safety backup")
		}
		if safetyManifest, inspectErr := database.InspectBackup(okRes.SafetyBackup); inspectErr != nil || safetyManifest.SchemaLayout != "s-ui-21" {
			t.Fatalf("fresh safety backup = %+v err=%v", safetyManifest, inspectErr)
		}
		requireUsage(t, db, client.Id, 12, 14, "fresh protected restore")
		cycleRequireCheckpoint(t, db, instance, 9602, entry2.BatchDigest, "fresh protected restore")
		if ledgerAfter := protectedReadLedgerBytes(t, acc); string(ledgerAfter) != string(ledgerBefore) {
			t.Fatal("successful protected restore changed traffic ledger")
		}
	})
}

func TestTrafficProtectedRestoreRejectsPendingBlockedMismatchAndMissingLedgerBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		client := model.Client{Name: "protected-reject-client", Enable: true}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: client.Id}).Error; err != nil {
			t.Fatal(err)
		}
		accMain, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, accMain, db)
		const instance = "protected-reject-instance"
		entry := protectedSeedBatch(t, accMain, db, &client, instance, 9701,
			[]core.UserTrafficDelta{{ClientID: uint64(client.Id), Name: client.Name, Up: 3, Down: 4}})
		requireUsage(t, db, client.Id, 3, 4, "reject fixture settled")
		backupPath, manifest := protectedWriteBackup(t, t.TempDir(), "current.suibak")
		target, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			t.Fatal(err)
		}
		assertUnchanged := func(label string) {
			t.Helper()
			requireUsage(t, db, client.Id, 3, 4, label)
			cycleRequireCheckpoint(t, db, instance, 9701, entry.BatchDigest, label)
		}

		// Residual pending entry rejects without touching the ledger or file.
		accPending, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, accPending, db)
		pendingEntry := protectedSyntheticEntryFor(t, accPending, &client, instance, 9702)
		persistSyntheticEntry(t, accPending, pendingEntry)
		pendingLedger := protectedReadLedgerBytes(t, accPending)
		pendingCount := spoolEntryCount(t, accPending)
		_, err = RestoreTrafficProtectedBackupConfirmed(accPending, backupPath, manifest)
		if !errors.Is(err, ErrTrafficSpoolReplayRequired) {
			t.Fatalf("residual pending restore err = %v, want ErrTrafficSpoolReplayRequired", err)
		}
		assertUnchanged("residual pending rejection")
		if got := spoolEntryCount(t, accPending); got != pendingCount {
			t.Fatalf("residual pending restore changed spool entries: %d -> %d", pendingCount, got)
		}
		if got := protectedReadLedgerBytes(t, accPending); string(got) != string(pendingLedger) {
			t.Fatal("residual pending restore changed pending spool ledger")
		}

		// Quarantined/blocked ledger rejects without clearing the block.
		accBlocked, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		bindTrafficTargetForTest(t, accBlocked, db)
		release, err := accBlocked.spool.lock()
		if err != nil {
			t.Fatal(err)
		}
		blockedLedger, err := accBlocked.spool.loadLedger()
		if err != nil {
			release()
			t.Fatal(err)
		}
		setTrafficLedgerBlock(blockedLedger, "restored_snapshot", instance, 9701, entry.BatchDigest, "")
		if err := accBlocked.spool.saveLedger(blockedLedger); err != nil {
			release()
			t.Fatal(err)
		}
		release()
		blockedBytes := protectedReadLedgerBytes(t, accBlocked)
		_, err = RestoreTrafficProtectedBackupConfirmed(accBlocked, backupPath, manifest)
		if !errors.Is(err, ErrTrafficNeedsReconciliation) {
			t.Fatalf("quarantined restore err = %v, want ErrTrafficNeedsReconciliation", err)
		}
		assertUnchanged("quarantined rejection")
		if got := protectedReadLedgerBytes(t, accBlocked); string(got) != string(blockedBytes) {
			t.Fatal("quarantined restore changed ledger")
		}

		// Target identity mismatch and unbound empty ledger reject.
		for _, tc := range []struct {
			name   string
			bind   bool
			target string
		}{
			{name: "target-mismatch", bind: true, target: func() string {
				if strings.HasPrefix(target, "sqlite:") {
					return "sqlite:/other/database.db#1:1"
				}
				return "postgres:other-cluster/other-schema"
			}()},
			{name: "unbound-ledger", bind: false},
		} {
			accTarget, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			if tc.bind {
				release, err := accTarget.spool.lock()
				if err != nil {
					t.Fatal(err)
				}
				ledger, err := accTarget.spool.loadLedger()
				if err != nil {
					release()
					t.Fatal(err)
				}
				ledger.Target = tc.target
				if err := accTarget.spool.saveLedger(ledger); err != nil {
					release()
					t.Fatal(err)
				}
				release()
			}
			before := protectedReadLedgerBytes(t, accTarget)
			_, err = RestoreTrafficProtectedBackupConfirmed(accTarget, backupPath, manifest)
			if !errors.Is(err, ErrTrafficTargetMismatch) {
				t.Fatalf("%s restore err = %v, want ErrTrafficTargetMismatch", tc.name, err)
			}
			assertUnchanged(tc.name)
			if got := protectedReadLedgerBytes(t, accTarget); string(got) != string(before) {
				t.Fatalf("%s changed ledger", tc.name)
			}
		}

		// Retired-state and digest conflicts against a matching instance.
		for _, tc := range []struct {
			name   string
			digest string
			retire bool
			want   error
		}{
			{name: "retired-mismatch", digest: entry.BatchDigest, retire: true, want: ErrTrafficRestoredSnapshot},
			{name: "digest-conflict", digest: strings.Repeat("e", 64), retire: false, want: ErrTrafficBatchConflict},
		} {
			accLedger, err := NewTrafficAccounting(trafficSpoolTestDir(t))
			if err != nil {
				t.Fatal(err)
			}
			release, err := accLedger.spool.lock()
			if err != nil {
				t.Fatal(err)
			}
			ledger, err := accLedger.spool.loadLedger()
			if err != nil {
				release()
				t.Fatal(err)
			}
			ledger.Target = target
			ledger.LastInstance = instance
			ledger.LastBatchID = 9701
			ledger.LastDigest = tc.digest
			ledger.Instances = map[string]trafficLedgerInstance{
				instance: {LastBatchID: 9701, LastDigest: tc.digest, Retired: tc.retire, UpdatedAt: 1},
			}
			if err := accLedger.spool.saveLedger(ledger); err != nil {
				release()
				t.Fatal(err)
			}
			release()
			before := protectedReadLedgerBytes(t, accLedger)
			_, err = RestoreTrafficProtectedBackupConfirmed(accLedger, backupPath, manifest)
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s restore err = %v, want %v", tc.name, err, tc.want)
			}
			assertUnchanged(tc.name)
			if got := protectedReadLedgerBytes(t, accLedger); string(got) != string(before) {
				t.Fatalf("%s changed ledger", tc.name)
			}
		}

		// Missing ledger rejects and is not silently recreated.
		accMissing, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		ledgerPath := filepath.Join(accMissing.spool.dir, trafficSpoolLedgerFile)
		if err := os.Remove(ledgerPath); err != nil {
			t.Fatal(err)
		}
		_, err = RestoreTrafficProtectedBackupConfirmed(accMissing, backupPath, manifest)
		if !errors.Is(err, ErrTrafficRestoredSnapshot) {
			t.Fatalf("missing ledger restore err = %v, want ErrTrafficRestoredSnapshot", err)
		}
		if _, statErr := os.Stat(ledgerPath); !os.IsNotExist(statErr) {
			t.Fatalf("missing ledger restore recreated or changed ledger: %v", statErr)
		}
		assertUnchanged("missing ledger rejection")
	})
}
