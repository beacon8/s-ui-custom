package service

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func audit248ClearUnwritten(t *testing.T) {
	t.Helper()
	statsMu.Lock()
	previous := unwrittenRejectedLegacyStats
	unwrittenRejectedLegacyStats = nil
	statsMu.Unlock()
	t.Cleanup(func() {
		statsMu.Lock()
		unwrittenRejectedLegacyStats = previous
		statsMu.Unlock()
	})
}

func audit248RecordPaths(t *testing.T, dir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*"+trafficSpoolEntrySuffix))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func audit248Switch(t *testing.T) error {
	t.Helper()
	if ok, reason := DatabaseSwitchFence.TryEnterSwitch(); !ok {
		t.Fatalf("enter private switch fence: %s", reason)
	}
	defer DatabaseSwitchFence.EndSwitch()
	return CheckLegacyStatsBeforeDatabaseSwitch()
}

func TestAudit248DurableReopenAndIdempotent(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		audit248ClearUnwritten(t)
		dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
		owner := createClient(t, db, &model.Client{Name: "audit248-owner", Enable: true})
		injectLegacyResetTraffic(t, tracker, owner, 3, 4)
		stats := &StatsService{}
		if err := stats.SaveStats(true, 60); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("ordinary sample touched rejected spool: %v", err)
		}
		if err := audit248Switch(t); err != nil {
			t.Fatal(err)
		}
		target, err := database.UsageBatchTargetIdentity(db)
		if err != nil {
			t.Fatal(err)
		}
		base := core.LegacyStatsSample{
			Stats:          []model.Stats{{DateTime: 1700000000, Resource: "user", Tag: owner.Name, Traffic: 5}},
			Users:          []core.UserTrafficDelta{{ClientID: uint64(owner.Id), Name: owner.Name, Up: 5, Down: 7}},
			ConfirmedUsers: []core.UserTrafficDelta{{ClientID: uint64(owner.Id), Name: owner.Name, Up: 5, Down: 7}},
			Unmanaged:      []core.TagTraffic{{Tag: owner.Name, Up: 2, Down: 3}},
		}
		samples := []core.LegacyStatsSample{base, base, base}
		samples[0].HistoryOverflow = true
		samples[1].Users = []core.UserTrafficDelta{{ClientID: uint64(math.MaxInt64) + 1, Name: owner.Name, Up: 5, Down: 7}}
		samples[1].ConfirmedUsers = samples[1].Users
		statsMu.Lock()
		pendingUsage = map[uint]*pendingUserDelta{owner.Id: {ClientId: owner.Id, Up: math.MaxInt64 - 1}}
		statsMu.Unlock()
		for i, sample := range samples {
			err := stats.persistLegacyStatsCut(db, sample, true, 60, nil)
			if !errors.Is(err, errUnrepresentableLegacyStats) || errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
				t.Fatalf("case %d did not durably retain: %v", i, err)
			}
		}
		statsMu.Lock()
		prior := pendingUsage[owner.Id]
		unwritten := unwrittenRejectedLegacyStats
		pendingUsage = nil // Isolate the normal-customer check from the synthetic MaxInt64 pending fixture.
		statsMu.Unlock()
		if prior == nil || prior.Up != math.MaxInt64-1 || unwritten != nil {
			t.Fatalf("invalid cut changed old pending or was not cleared: %v %v", prior, unwritten)
		}
		paths := audit248RecordPaths(t, dir)
		if len(paths) != len(samples) {
			t.Fatalf("want %d records, got %v", len(samples), paths)
		}
		reasons := []string{"user history overflow", "invalid client usage fragment", "usage exceeds int64"}
		seen := make(map[int]bool)
		for _, path := range paths {
			record, err := readRejectedLegacyStats(path)
			if err != nil || record.Target != target || !record.EnableTraffic || record.BucketSeconds != 60 {
				t.Fatalf("reopen %s: %+v %v", path, record, err)
			}
			match := -1
			for i, reason := range reasons {
				if strings.Contains(record.Reason, reason) && reflect.DeepEqual(record.Sample, samples[i]) {
					match = i
				}
			}
			if match == -1 || seen[match] {
				t.Fatalf("record is altered or duplicated: %+v", record)
			}
			seen[match] = true
			// Simulate retry after the final link was visible but directory
			// sync had not been confirmed, reusing the original record ID.
			held := &rejectedLegacyStatsSample{db: db, dir: dir, generationKnown: true, record: record}
			if err := held.persist(db, nil); err != nil {
				t.Fatalf("retry existing %s: %v", path, err)
			}
		}
		if after := audit248RecordPaths(t, dir); !reflect.DeepEqual(paths, after) {
			t.Fatalf("retry duplicated files: %v -> %v", paths, after)
		}
		if err := audit248Switch(t); err == nil || !strings.Contains(err.Error(), "reconciliation") {
			t.Fatalf("durable evidence did not block switch precheck: %v", err)
		}
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command(binary, "-test.run=^TestAudit248ReopenChild$", "-test.v")
		child.Env = []string{
			"SUI_DB_FOLDER=" + config.GetDBFolderPath(),
			"SUI_AUDIT248_REOPEN=" + paths[0],
			"SUI_AUDIT248_TARGET=" + target,
		}
		if output, err := child.CombinedOutput(); err != nil {
			t.Fatalf("fresh process could not reopen: %v\n%s", err, output)
		}
		other := createClient(t, db, &model.Client{Name: "audit248-healthy", Enable: true})
		injectLegacyResetTraffic(t, tracker, other, 11, 13)
		for range 2 {
			if err := stats.SaveStats(true, 60); err != nil {
				t.Fatal(err)
			}
			u := clientTxnUsage(t, db, other.Id)
			a := clientTxnUsage(t, db, owner.Id)
			if u.TotalUp != 11 || u.TotalDown != 13 || a.TotalUp != 3 || a.TotalDown != 4 {
				t.Fatalf("rejected sample blocked ordinary traffic or replayed: A=%+v other=%+v", a, u)
			}
		}
		t.Logf("backend=%s exact owner, history and unmanaged fragments reopened in fresh process; retries idempotent; healthy=11/13", db.Dialector.Name())
	})
}

func TestAudit248ReopenChild(t *testing.T) {
	path := os.Getenv("SUI_AUDIT248_REOPEN")
	if path == "" {
		t.Skip("only invoked in reopen subprocess")
	}
	record, err := readRejectedLegacyStats(path)
	if err != nil || record.Target != os.Getenv("SUI_AUDIT248_TARGET") || len(record.Sample.Users) != 1 || len(record.Sample.Unmanaged) != 1 {
		t.Fatalf("reopen failed: %+v %v", record, err)
	}
	if err := audit248Switch(t); err == nil || !strings.Contains(err.Error(), "reconciliation") {
		t.Fatalf("fresh process did not see existing retained cut: %v", err)
	}
}

func TestAudit248WriteFailureRetriesBeforeNextDrain(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		audit248ClearUnwritten(t)
		dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
		if err := os.WriteFile(dir, []byte("fixture prevents queue creation"), 0o600); err != nil {
			t.Fatal(err)
		}
		stats := &StatsService{}
		drains := 0
		afterStatsDrainHook = func() {
			drains++
		}
		// A genuine call to the shared live path destructively samples a
		// synthetic stable ID outside the database's signed 64-bit ID range.
		invalidID := uint64(math.MaxInt64) + 1
		if uint64(uint(invalidID)) != invalidID {
			t.Skip("fixture requires a 64-bit unsigned in-memory ID")
		}
		injectLegacyResetTraffic(t, tracker, &model.Client{Id: uint(invalidID), Name: "audit248-bad"}, 3, 4)
		if err := stats.SaveStats(true, 60); !errors.Is(err, errUnrepresentableLegacyStats) || !errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
			t.Fatalf("failed disk persistence was not reported: %v", err)
		}
		statsMu.Lock()
		held := unwrittenRejectedLegacyStats
		statsMu.Unlock()
		if held == nil || len(held.record.Sample.Users) != 1 || held.record.Sample.Users[0].ClientID != invalidID || held.record.Sample.Users[0].Up != 3 {
			t.Fatalf("failed disk persistence lost the cut: %+v", held)
		}
		if err := audit248Switch(t); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
			t.Fatalf("volatile evidence did not block the switch precheck: %v", err)
		}
		otherDB := db.Session(&gorm.Session{NewDB: true})
		if err := retryRejectedLegacyStats(otherDB, nil); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || !strings.Contains(err.Error(), "different database handle") {
			t.Fatalf("retry did not reject a different handle: %v", err)
		}
		healthy := createClient(t, db, &model.Client{Name: "audit248-new", Enable: true})
		injectLegacyResetTraffic(t, tracker, healthy, 7, 8)
		for range 2 {
			if err := stats.SaveStats(true, 60); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || drains != 1 {
				t.Fatalf("retry failed or drained again during outage: %v drains=%d", err, drains)
			}
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := stats.SaveStats(true, 60); err != nil {
				t.Fatal(err)
			}
			if delta := clientTxnUsage(t, db, healthy.Id); delta.TotalUp != 7 || delta.TotalDown != 8 {
				t.Fatalf("healthy traffic was lost or duplicated: %+v", delta)
			}
		}
		paths := audit248RecordPaths(t, dir)
		if len(paths) != 1 || drains != 3 || filepath.Base(paths[0]) != held.record.ID+trafficSpoolEntrySuffix {
			t.Fatalf("recovery did not persist exactly the original cut: paths=%v drains=%d", paths, drains)
		}
		t.Logf("backend=%s failed write kept one cut, blocked retries before drain; original record persisted once; healthy=7/8", db.Dialector.Name())
	})
}

func TestAudit248UnconfirmedDirSyncIsRetriedWithoutDuplicate(t *testing.T) {
	db := manualResetSimpleDB(t)
	tracker := legacyResetTestTracker(t)
	audit248ClearUnwritten(t)
	oldSync := syncRejectedLegacyStatsDir
	t.Cleanup(func() { syncRejectedLegacyStatsDir = oldSync })
	fault := errors.New("fixture directory sync failure after link")
	attempts := 0
	syncRejectedLegacyStatsDir = func(dir string) error {
		attempts++
		if attempts < 3 {
			return fault
		}
		return oldSync(dir)
	}
	dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
	sample := core.LegacyStatsSample{HistoryOverflow: true, Unmanaged: []core.TagTraffic{{Tag: "audit248-sync", Up: 17}}}
	stats := &StatsService{}
	if err := stats.persistLegacyStatsCut(db, sample, true, 60, nil); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || !errors.Is(err, fault) {
		t.Fatalf("failed sync was falsely acknowledged: %v", err)
	}
	files := audit248RecordPaths(t, dir)
	if len(files) != 1 {
		t.Fatalf("expected one linked file after sync error: %v", files)
	}
	if err := stats.saveStatsWindowLocked(db, tracker, true, 60, nil); !errors.Is(err, fault) {
		t.Fatalf("retry failed to retry directory sync: %v", err)
	}
	if err := stats.saveStatsWindowLocked(db, tracker, true, 60, nil); err != nil {
		t.Fatal(err)
	}
	if after := audit248RecordPaths(t, dir); !reflect.DeepEqual(files, after) || attempts != 3 {
		t.Fatalf("sync retry created a duplicate or skipped the sync: files=%v attempts=%d", after, attempts)
	}
	record, err := readRejectedLegacyStats(files[0])
	if err != nil || !reflect.DeepEqual(sample, record.Sample) {
		t.Fatalf("sync retry did not preserve the exact record: %+v err=%v", record, err)
	}
}

func TestAudit248QueueCapacityKeepsExistingEvidence(t *testing.T) {
	db := manualResetSimpleDB(t)
	tracker := legacyResetTestTracker(t)
	audit248ClearUnwritten(t)
	dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
	stats := &StatsService{}
	for i := range TrafficAccountingMaxPendingEntries + 1 {
		if i == TrafficAccountingMaxPendingEntries {
			// Model a fully written staging file left before publication by
			// a process crash. It must count and remain inspectable.
			path := audit248RecordPaths(t, dir)[0]
			id := strings.TrimSuffix(filepath.Base(path), trafficSpoolEntrySuffix)
			staged := filepath.Join(dir, trafficSpoolTempPrefix+"rejected-"+id+"-crash"+trafficSpoolEntrySuffix)
			if err := os.Rename(path, staged); err != nil {
				t.Fatal(err)
			}
		}
		sample := core.LegacyStatsSample{HistoryOverflow: true, Unmanaged: []core.TagTraffic{{Tag: fmt.Sprint(i), Up: 1}}}
		err := stats.persistLegacyStatsCut(db, sample, true, 60, nil)
		if i < TrafficAccountingMaxPendingEntries {
			if !errors.Is(err, errUnrepresentableLegacyStats) || errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
				t.Fatalf("could not store record %d: %v", i, err)
			}
		} else if !errors.Is(err, ErrTrafficSpoolFull) || !errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
			t.Fatalf("queue did not surface capacity failure: %v", err)
		}
	}
	paths := audit248RecordPaths(t, dir)
	seen := make(map[string]bool)
	for _, path := range paths {
		record, err := readRejectedLegacyStats(path)
		if err != nil || len(record.Sample.Unmanaged) != 1 {
			t.Fatalf("capacity retry altered %s: %v", path, err)
		}
		seen[record.Sample.Unmanaged[0].Tag] = true
	}
	for i := range TrafficAccountingMaxPendingEntries {
		if !seen[fmt.Sprint(i)] {
			t.Fatalf("capacity silently removed record %d", i)
		}
	}
	if err := stats.saveStatsWindowLocked(db, tracker, true, 60, nil); !errors.Is(err, ErrTrafficSpoolFull) {
		t.Fatalf("full queue consumed another tracker sample: %v", err)
	}
}
