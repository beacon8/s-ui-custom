package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
)

func writeRejectedTrafficFixture(t *testing.T, dir string, record rejectedLegacyStatsRecord) (string, []byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(rejectedLegacyStatsFile{Record: payload, Checksum: rejectedLegacyStatsChecksum(payload)})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, record.ID+trafficSpoolEntrySuffix)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func TestRejectedTrafficReconciliationSafety(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		previousCore := corePtr
		corePtr = core.NewCore()
		t.Cleanup(func() { corePtr = previousCore })
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { closeTestDB(t) })
		statsMu.Lock()
		previousPendingStats, previousPendingUsage := pendingStats, pendingUsage
		previousUnwritten, previousUncertain := unwrittenRejectedLegacyStats, uncertainStatsCommit
		pendingStats, pendingUsage, unwrittenRejectedLegacyStats, uncertainStatsCommit = nil, nil, nil, nil
		statsMu.Unlock()
		t.Cleanup(func() {
			statsMu.Lock()
			pendingStats, pendingUsage = previousPendingStats, previousPendingUsage
			unwrittenRejectedLegacyStats, uncertainStatsCommit = previousUnwritten, previousUncertain
			statsMu.Unlock()
		})

		target, err := database.UsageBatchTargetIdentity(database.GetDB())
		if err != nil {
			t.Fatal(err)
		}
		generation, ok, reason := DatabaseSwitchFence.CaptureGeneration()
		if !ok {
			t.Fatal(reason)
		}
		dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
		record := rejectedLegacyStatsRecord{
			Version: trafficSpoolVersion, ID: "RECORDONE", Target: target, Generation: generation,
			CapturedAt: time.Now().UTC(), Reason: "synthetic rejected traffic",
			EnableTraffic: true, BucketSeconds: 60,
			Sample: core.LegacyStatsSample{
				Users: []core.UserTrafficDelta{{ClientID: 42, Name: "secret-owner-name", Up: 10, Down: 20}},
				UnmanagedSources: []core.UnmanagedTrafficSource{{
					TagTraffic: core.TagTraffic{Tag: "secret-inbound-tag", Up: 3, Down: 5},
					Origin:     core.TrafficOriginUnknown, Inbound: "secret-in", HasPrincipal: true,
				}},
			},
		}
		recordPath, recordBytes := writeRejectedTrafficFixture(t, dir, record)

		view, err := ListRejectedTraffic()
		if err != nil || len(view.Records) != 1 || view.PendingCount != 1 || !view.Blocked {
			t.Fatalf("initial list = %+v err=%v", view, err)
		}
		encoded, _ := json.Marshal(view)
		for _, secret := range []string{"secret-owner-name", "secret-inbound-tag", "secret-in", target} {
			if strings.Contains(string(encoded), secret) {
				t.Fatalf("view leaked %q: %s", secret, encoded)
			}
		}
		got := view.Records[0]
		if got.Status != "pending" || !got.TargetMatches || got.Usage.Up != 13 || got.Usage.Down != 25 ||
			got.Attributions[0].NameMasked != "s***" || got.Attributions[0].ClientID != 42 {
			t.Fatalf("redacted record = %+v", got)
		}
		if err := CheckLegacyStatsBeforeDatabaseSwitch(); err == nil || !strings.Contains(err.Error(), "rejected traffic requires reconciliation") {
			t.Fatalf("recovery protection = %v", err)
		}

		if _, err := ConfirmRejectedTraffic(record.ID, "admin", "yes", ""); !errors.Is(err, errRejectedTrafficConfirm) {
			t.Fatalf("missing explicit confirmation err = %v", err)
		}
		if _, err := ConfirmRejectedTraffic(record.ID, "admin", rejectedTrafficConfirmation, "reviewed"); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(recordPath)
		if err != nil || !bytes.Equal(after, recordBytes) {
			t.Fatalf("original evidence changed: err=%v", err)
		}
		ackBytes, err := os.ReadFile(rejectedTrafficAckPath(dir, record.ID))
		if err != nil || len(ackBytes) == 0 {
			t.Fatalf("missing audit proof: %v", err)
		}
		ackInfo, err := os.Stat(rejectedTrafficAckPath(dir, record.ID))
		if err != nil || ackInfo.Mode().Perm() != 0o600 {
			t.Fatalf("audit proof mode = %v err=%v", ackInfo, err)
		}
		if err := CheckLegacyStatsBeforeDatabaseSwitch(); err != nil {
			t.Fatalf("last confirmed record still blocks recovery: %v", err)
		}
		// Duplicate confirmation is an idempotent no-op: no second audit file
		// or other side effect.
		dup, err := ConfirmRejectedTraffic(record.ID, "admin", rejectedTrafficConfirmation, "reviewed")
		if err != nil || !dup.AlreadyAcknowledged || dup.PendingCount != 0 || dup.Blocked {
			t.Fatalf("duplicate confirm = %+v err=%v", dup, err)
		}
		ackAfter, _ := os.ReadFile(rejectedTrafficAckPath(dir, record.ID))
		if !bytes.Equal(ackAfter, ackBytes) {
			t.Fatal("duplicate confirmation rewrote audit proof")
		}
		entries, _ := os.ReadDir(dir)
		ackCount := 0
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), rejectedLegacyStatsAckSuffix) {
				ackCount++
			}
		}
		if ackCount != 1 {
			t.Fatalf("audit proofs = %d want 1", ackCount)
		}

		// Wrong target is rejected and its original record stays pending.
		wrong := record
		wrong.ID = "WRONGTARGETONE"
		wrong.Target = "sqlite:/another-database#deadbeef"
		wrongPath, wrongBytes := writeRejectedTrafficFixture(t, dir, wrong)
		if _, err := ConfirmRejectedTraffic(wrong.ID, "admin", rejectedTrafficConfirmation, ""); !errors.Is(err, errRejectedTrafficWrongTarget) {
			t.Fatalf("wrong target confirm err = %v", err)
		}
		if current, _ := os.ReadFile(wrongPath); !bytes.Equal(current, wrongBytes) {
			t.Fatal("wrong target confirmation changed evidence")
		}
		if err := CheckLegacyStatsBeforeDatabaseSwitch(); err == nil {
			t.Fatal("unconfirmed wrong target record did not keep recovery protected")
		}
		_ = os.Remove(wrongPath)

		// A temp-only/unresolved record cannot be confirmed.
		tempPath := filepath.Join(dir, trafficSpoolTempPrefix+"rejected-TEMPONLY-123"+trafficSpoolEntrySuffix)
		if err := os.WriteFile(tempPath, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ConfirmRejectedTraffic("TEMPONLY", "admin", rejectedTrafficConfirmation, ""); !errors.Is(err, errRejectedTrafficUnresolved) {
			t.Fatalf("temp unresolved confirm err = %v", err)
		}
		_ = os.Remove(tempPath)

		// An in-memory cut that has not reached disk is visible but rejected.
		statsMu.Lock()
		unwrittenRejectedLegacyStats = &rejectedLegacyStatsSample{
			dir: dir, generationKnown: true,
			record: rejectedLegacyStatsRecord{
				Version: trafficSpoolVersion, ID: "UNWRITTENTWO", Generation: generation,
				CapturedAt: time.Now().UTC(), Reason: "in-memory only",
				Sample: core.LegacyStatsSample{Users: []core.UserTrafficDelta{{ClientID: 9, Name: "memory-owner", Up: 1, Down: 2}}},
			},
		}
		statsMu.Unlock()
		if _, err := ConfirmRejectedTraffic("UNWRITTENTWO", "admin", rejectedTrafficConfirmation, ""); !errors.Is(err, errRejectedTrafficNotDurable) {
			t.Fatalf("unwritten confirm err = %v", err)
		}
		unwrittenView, err := ListRejectedTraffic()
		if err != nil || unwrittenView.PendingCount != 1 || !unwrittenView.Blocked {
			t.Fatalf("unwritten list = %+v err=%v", unwrittenView, err)
		}
		if err := CheckLegacyStatsBeforeDatabaseSwitch(); err == nil {
			t.Fatal("unwritten cut did not keep recovery protected")
		}
		statsMu.Lock()
		unwrittenRejectedLegacyStats = nil
		statsMu.Unlock()
	})
}
