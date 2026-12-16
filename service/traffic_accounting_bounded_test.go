package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestTrafficAccountingLedgerBoundedPrunePreservesAnchorAndRetiredReplay(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := setupTrafficAccountingDB(t)
		c := model.Client{Name: "ledger-bounded", Enable: true}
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
		anchorBatch := core.TrafficBatch{
			Instance: "anchor-instance", ID: 9001, SampledAt: 1700000000000,
			Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}},
			UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 1, Down: 1}}},
		}
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "anchor-instance", BatchID: 9001, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, SampleCycles: map[uint64]int64{uint64(c.Id): 0}, Batch: anchorBatch,
		})
		if _, err := acc.Settle(nil, db); err != nil {
			t.Fatalf("settle anchor: %v", err)
		}
		retiredDigest := strings.Repeat("d", 64)
		if err := database.CreateTrafficCheckpoint(db, "retired-old", 700, retiredDigest, time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		if ok, err := database.RetireTrafficCheckpoint(db, "retired-old", time.Now().Unix()); err != nil || !ok {
			t.Fatalf("retire old checkpoint ok=%v err=%v", ok, err)
		}
		release, err := acc.spool.lock()
		if err != nil {
			t.Fatal(err)
		}
		ledger, err := acc.spool.loadLedger()
		if err != nil {
			release()
			t.Fatal(err)
		}
		for i := 0; i < 15000; i++ {
			ledger.Instances[fmt.Sprintf("old-instance-%05d", i)] = trafficLedgerInstance{
				LastBatchID: uint64(i + 1), LastDigest: strings.Repeat("e", 64), UpdatedAt: int64(1000 + i),
			}
		}
		saveErr := acc.spool.saveLedger(ledger)
		release()
		if saveErr != nil {
			t.Fatalf("save large ledger: %v", saveErr)
		}
		path := filepath.Join(acc.spool.dir, trafficSpoolLedgerFile)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > 1<<20 {
			t.Fatalf("saved ledger size %d exceeds read limit %d", info.Size(), 1<<20)
		}
		loaded, err := acc.spool.loadLedger()
		if err != nil {
			t.Fatalf("saved ledger is unreadable: %v", err)
		}
		if loaded.LastInstance != "anchor-instance" || loaded.LastBatchID != 9001 {
			t.Fatalf("anchor regressed/lost after pruning: %+v", loaded)
		}
		if len(loaded.Instances) > 64 {
			t.Fatalf("ledger instances not bounded: %d", len(loaded.Instances))
		}
		if _, ok := loaded.Instances["old-instance-14999"]; !ok {
			t.Fatalf("most recent instance was not retained in bounded ledger")
		}
		// A pending-entry instance is mandatory even if its UpdatedAt is old.
		pendingInst := loaded
		pendingInst.Instances["pending-old"] = trafficLedgerInstance{LastBatchID: 555, LastDigest: strings.Repeat("f", 64), UpdatedAt: 1}
		if err := acc.spool.saveLedgerKeep(pendingInst, map[string]bool{"pending-old": true}); err != nil {
			t.Fatalf("save ledger keeping pending instance: %v", err)
		}
		loadedPending, err := acc.spool.loadLedger()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := loadedPending.Instances["pending-old"]; !ok {
			t.Fatal("pending-entry instance was pruned from ledger")
		}
		// If mandatory state cannot fit the read limit, save must fail
		// explicitly and leave the previous valid ledger intact.
		mandatoryNames := map[string]bool{}
		huge := &trafficSpoolLedger{
			Version: trafficSpoolVersion, InstallationID: acc.spool.installationID, Target: loadedPending.Target,
			LastInstance: "anchor-instance", LastBatchID: 9001, LastDigest: loadedPending.LastDigest,
			Instances: map[string]trafficLedgerInstance{},
		}
		huge.Instances["anchor-instance"] = loadedPending.Instances["anchor-instance"]
		for i := 0; i < 15000; i++ {
			name := fmt.Sprintf("mandatory-%05d", i)
			mandatoryNames[name] = true
			huge.Instances[name] = trafficLedgerInstance{LastBatchID: uint64(i + 1), LastDigest: strings.Repeat("a", 64), UpdatedAt: int64(i)}
		}
		if err := acc.spool.saveLedgerKeep(huge, mandatoryNames); !errors.Is(err, ErrTrafficLedgerFull) {
			t.Fatalf("oversized mandatory ledger err = %v, want ErrTrafficLedgerFull", err)
		}
		stillValid, err := acc.spool.loadLedger()
		if err != nil || stillValid.LastInstance != "anchor-instance" || stillValid.LastBatchID != 9001 {
			t.Fatalf("failed ledger save corrupted previous ledger: %+v err=%v", stillValid, err)
		}
		// Retired old instance was not kept in ledger, but its DB checkpoint row
		// still protects the old replay boundary.
		persistSyntheticEntry(t, acc, trafficSpoolEntry{
			Instance: "retired-old", BatchID: 701, EnableTraffic: false, BucketSeconds: 60,
			CyclesKnown: true, Batch: core.TrafficBatch{
				Instance: "retired-old", ID: 701, SampledAt: 1700000001000,
				Users:       []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 9, Down: 9}},
				UserSources: &core.TrafficBatchUserSources{Confirmed: []core.UserTrafficDelta{{ClientID: uint64(c.Id), Name: c.Name, Up: 9, Down: 9}}},
			},
		})
		if _, err := acc.Settle(nil, db); !errors.Is(err, ErrTrafficInstanceRetired) {
			t.Fatalf("retired old replay after pruning err = %v", err)
		}
	})
}

func TestTrafficAccountingQuarantineRepeatedFailureIdempotent(t *testing.T) {
	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	release, err := acc.spool.lock()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := acc.spool.validate(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(acc.spool.pendingDir, "dup.entry.json")
	writeDup := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeDup("same-corrupt-bytes")
	q1, err := acc.spool.quarantineFile(path, "corrupt")
	if err != nil {
		t.Fatal(err)
	}
	writeDup("same-corrupt-bytes")
	q2, err := acc.spool.quarantineFile(path, "corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if q2 != q1 {
		t.Fatalf("same quarantined evidence created a new file: %s vs %s", q1, q2)
	}
	if count := quarantineCount(t, acc.spool.quarantineDir); count != 1 {
		t.Fatalf("repeated same quarantine files = %d, want 1", count)
	}
	if raw, err := os.ReadFile(q1); err != nil || string(raw) != "same-corrupt-bytes" {
		t.Fatalf("original quarantine evidence lost: raw=%q err=%v", raw, err)
	}
	writeDup("different-corrupt-bytes")
	q3, err := acc.spool.quarantineFile(path, "corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if q3 == q1 {
		t.Fatal("different corrupt content overwrote preserved evidence")
	}
	if count := quarantineCount(t, acc.spool.quarantineDir); count != 2 {
		t.Fatalf("distinct quarantine evidence files = %d, want 2", count)
	}
}
