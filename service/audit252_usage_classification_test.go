package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
)

func audit252Panel(ctx context.Context, id uint, name string) context.Context {
	ctx = identity.WithPrincipal(ctx, identity.Principal{ClientID: uint64(id), Name: name})
	return core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, uint64(id))
}

func audit252Open(t *testing.T, tracker *core.SessionTracker, ctx context.Context, name, inbound string, up, down int) {
	t.Helper()
	conn := tracker.RoutedConnection(ctx, &capacityMemConn{readRemaining: up}, adapter.InboundContext{
		Inbound: inbound, User: name, RouteOutbound: "audit252-out",
		Source: M.ParseSocksaddr("127.0.0.1:13001"), Destination: M.ParseSocksaddr("127.0.0.1:13002"),
	}, nil, nil)
	if n, err := conn.Read(make([]byte, up)); n != up || err != nil {
		t.Fatalf("audit252 upload %d/%d: %v", n, up, err)
	}
	if n, err := conn.Write(make([]byte, down)); n != down || err != nil {
		t.Fatalf("audit252 download %d/%d: %v", n, down, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
}

func audit252History(t *testing.T, db *gorm.DB, name string) (int64, int64) {
	t.Helper()
	var rows []model.Stats
	if err := db.Where("resource = ? AND tag = ?", "user", name).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var up, down int64
	for _, row := range rows {
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return up, down
}

func audit252RecordPaths(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
	paths, err := filepath.Glob(filepath.Join(dir, "*"+trafficSpoolEntrySuffix))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	return paths
}

func audit252Isolate(t *testing.T) {
	t.Helper()
	oldSync := syncRejectedLegacyStatsDir
	statsMu.Lock()
	oldUnwritten := unwrittenRejectedLegacyStats
	oldPendingStats, oldPendingUsage, oldUncertain := pendingStats, pendingUsage, uncertainStatsCommit
	unwrittenRejectedLegacyStats = nil
	pendingStats, pendingUsage, uncertainStatsCommit = nil, nil, nil
	statsMu.Unlock()
	t.Cleanup(func() {
		syncRejectedLegacyStatsDir = oldSync
		statsMu.Lock()
		unwrittenRejectedLegacyStats = oldUnwritten
		pendingStats, pendingUsage, uncertainStatsCommit = oldPendingStats, oldPendingUsage, oldUncertain
		statsMu.Unlock()
	})
}

func audit252RollbackTrigger(t *testing.T, db *gorm.DB) func() {
	t.Helper()
	exec := func(sql string) {
		t.Helper()
		if err := db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	if db.Dialector.Name() == "sqlite" {
		exec(`CREATE TRIGGER audit252_stop BEFORE INSERT ON stats BEGIN SELECT RAISE(ABORT, 'audit252 confirmed rollback'); END`)
		return func() { exec(`DROP TRIGGER audit252_stop`) }
	}
	exec(`CREATE FUNCTION audit252_stop() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit252 confirmed rollback'; END; $$`)
	exec(`CREATE TRIGGER audit252_stop BEFORE INSERT ON stats FOR EACH ROW EXECUTE FUNCTION audit252_stop()`)
	return func() {
		exec(`DROP TRIGGER audit252_stop ON stats`)
		exec(`DROP FUNCTION audit252_stop()`)
	}
}

func TestAudit252MixedBatchClassification(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		audit252Isolate(t)
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		c := createClient(t, db, &model.Client{Name: "audit252-confirmed", Enable: true})
		b := createClient(t, db, &model.Client{Name: "audit252-second", Enable: true})
		u := createClient(t, db, &model.Client{Name: "audit252-unverified", Enable: true})
		drains := 0
		afterStatsDrainHook = func() { drains++ }

		audit252Open(t, tracker, audit252Panel(context.Background(), c.Id, c.Name), c.Name, "audit252-confirmed-in", 3, 4)
		audit252Open(t, tracker, audit252Panel(context.Background(), b.Id, b.Name), b.Name, "audit252-second-in", 5, 7)
		unverified := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(u.Id), Name: u.Name})
		audit252Open(t, tracker, unverified, u.Name, "audit252-unverified-in", 11, 13)
		audit252Open(t, tracker, context.Background(), c.Name, "audit252-anon-in", 17, 19)
		static := core.WithTrafficOrigin(identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(c.Id), Name: c.Name}), core.TrafficOriginStatic, 0)
		audit252Open(t, tracker, static, c.Name, "audit252-static-in", 23, 29)
		panelPrincipal := core.WithTrafficOrigin(identity.WithPrincipal(context.Background(), identity.Principal{Name: c.Name}), core.TrafficOriginPanel, 0)
		audit252Open(t, tracker, panelPrincipal, c.Name, "audit252-panel-principal-in", 31, 37)
		panelAnon := core.WithTrafficOrigin(context.Background(), core.TrafficOriginPanel, 0)
		audit252Open(t, tracker, panelAnon, c.Name, "audit252-panel-anon-in", 41, 43)

		stats := &StatsService{}
		if err := stats.SaveStats(true, 60); err != nil {
			t.Fatalf("mixed batch save: %v", err)
		}
		if drains != 1 {
			t.Fatalf("mixed batch drained %d times, want 1", drains)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 3 || got.TotalDown != 4 {
			t.Fatalf("confirmed client billed wrong (static/anonymous/panel-no-id must not bill, state changed?): %+v", got)
		}
		if got := clientTxnUsage(t, db, b.Id); got.TotalUp != 5 || got.TotalDown != 7 {
			t.Fatalf("second confirmed client billed wrong: %+v", got)
		}
		if got := clientTxnUsage(t, db, u.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("unverified Users fragment billed to client %d: %+v", u.Id, got)
		}
		if up, down := audit252History(t, db, c.Name); up != 115 || down != 132 {
			t.Fatalf("confirmed-name history=%d/%d want 115/132", up, down)
		}
		if up, down := audit252History(t, db, u.Name); up != 11 || down != 13 {
			t.Fatalf("unverified-name history=%d/%d want 11/13", up, down)
		}
		if up, down := audit252History(t, db, b.Name); up != 5 || down != 7 {
			t.Fatalf("second-name history=%d/%d want 5/7", up, down)
		}

		empty := tracker.DrainLegacyStats()
		if len(empty.Stats)+len(empty.Users)+len(empty.ConfirmedUsers)+len(empty.UnverifiedUsers)+len(empty.Unmanaged)+len(empty.UnmanagedSources) != 0 {
			t.Fatalf("mixed batch did not consume exactly once: %+v", empty)
		}

		paths := audit252RecordPaths(t)
		if len(paths) != 1 {
			t.Fatalf("want one retained reconciliation record, got %v", paths)
		}
		record, err := readRejectedLegacyStats(paths[0])
		if err != nil {
			t.Fatal(err)
		}
		if record.Reason != errUnconfirmedLegacyStats.Error() || record.Target == "" || !record.EnableTraffic || record.BucketSeconds != 60 {
			t.Fatalf("unexpected retained record metadata: %+v", record)
		}
		wantUnverified := core.UserTrafficDelta{ClientID: uint64(u.Id), Name: u.Name, Up: 11, Down: 13}
		if !reflect.DeepEqual(record.Sample.UnverifiedUsers, []core.UserTrafficDelta{wantUnverified}) ||
			!reflect.DeepEqual(record.Sample.Users, []core.UserTrafficDelta{wantUnverified}) ||
			len(record.Sample.ConfirmedUsers) != 0 || len(record.Sample.Stats) != 0 {
			t.Fatalf("retained user partition is wrong: %+v", record.Sample)
		}
		if len(record.Sample.UnmanagedSources) != 2 || len(record.Sample.Unmanaged) != 2 {
			t.Fatalf("retained questionable no-ID sources=%v compat=%v, want two panel sources",
				record.Sample.UnmanagedSources, record.Sample.Unmanaged)
		}
		seen := map[int64]core.UnmanagedTrafficSource{}
		for _, source := range record.Sample.UnmanagedSources {
			if source.SourceID == 0 || source.Tag != c.Name || source.Origin != core.TrafficOriginPanel {
				t.Fatalf("questionable source lost provenance: %+v", source)
			}
			seen[source.Up] = source
		}
		if s, ok := seen[31]; !ok || s.Down != 37 || s.Inbound != "audit252-panel-principal-in" || !s.HasPrincipal {
			t.Fatalf("panel principal source wrong: %+v", seen[31])
		}
		if s, ok := seen[41]; !ok || s.Down != 43 || s.Inbound != "audit252-panel-anon-in" || s.HasPrincipal {
			t.Fatalf("panel anonymous source wrong: %+v", seen[41])
		}
		for _, amount := range []int64{17, 23, 3, 5} {
			if _, ok := seen[amount]; ok {
				t.Fatalf("ordinary anonymous/static/confirmed traffic was retained: %+v", seen)
			}
		}

		for i := 0; i < 2; i++ {
			if err := stats.SaveStats(true, 60); err != nil {
				t.Fatalf("empty round %d: %v", i+1, err)
			}
		}
		if drains != 3 {
			t.Fatalf("two empty rounds changed drain count to %d, want 3", drains)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 3 || got.TotalDown != 4 {
			t.Fatalf("empty rounds changed confirmed usage: %+v", got)
		}
		if got := clientTxnUsage(t, db, u.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("empty rounds billed unverified usage: %+v", got)
		}
		if after := audit252RecordPaths(t); !reflect.DeepEqual(paths, after) {
			t.Fatalf("empty rounds changed retained records: %v -> %v", paths, after)
		}
		if up, down := audit252History(t, db, c.Name); up != 115 || down != 132 {
			t.Fatalf("empty rounds changed history: %d/%d", up, down)
		}
		t.Logf("backend=%s confirmed C=3/4 B=5/7, unverified U=0/0 retained with panel sources, ordinary history conserved", db.Dialector.Name())
	})
}

func TestAudit252AnonymousStaticDoNotFillRetention(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		audit252Isolate(t)
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		stats := &StatsService{}
		var anonUp, anonDown, staticUp, staticDown int64
		for i := 1; i <= 9; i++ {
			audit252Open(t, tracker, context.Background(), "audit252-anon", "audit252-anon-in", i, i+1)
			anonUp += int64(i)
			anonDown += int64(i + 1)
			static := core.WithTrafficOrigin(context.Background(), core.TrafficOriginStatic, 0)
			audit252Open(t, tracker, static, "audit252-static", "audit252-static-in", i*2, i*3)
			staticUp += int64(i * 2)
			staticDown += int64(i * 3)
			audit252Open(t, tracker, context.Background(), "", "audit252-unnamed-in", i, i+1)
			if err := stats.SaveStats(true, 60); err != nil {
				t.Fatalf("ordinary round %d: %v", i, err)
			}
			if paths := audit252RecordPaths(t); len(paths) != 0 {
				t.Fatalf("ordinary anonymous/static traffic filled retention at round %d: %v", i, paths)
			}
		}
		if up, down := audit252History(t, db, "audit252-anon"); up != anonUp || down != anonDown {
			t.Fatalf("anonymous history=%d/%d want %d/%d", up, down, anonUp, anonDown)
		}
		if up, down := audit252History(t, db, "audit252-static"); up != staticUp || down != staticDown {
			t.Fatalf("static history=%d/%d want %d/%d", up, down, staticUp, staticDown)
		}
		var unnamed int64
		if err := db.Model(&model.Stats{}).Where("resource = ? AND tag = ?", "user", "").Count(&unnamed).Error; err != nil || unnamed != 0 {
			t.Fatalf("unnamed anonymous traffic created a user history row=%d err=%v", unnamed, err)
		}
		var usage []model.ClientUsage
		if err := db.Find(&usage).Error; err != nil {
			t.Fatal(err)
		}
		for _, row := range usage {
			if row.TotalUp != 0 || row.TotalDown != 0 {
				t.Fatalf("ordinary anonymous/static traffic billed: %+v", row)
			}
		}
		t.Logf("backend=%s 9 anonymous/static rounds history-only, zero retained records", db.Dialector.Name())
	})
}

func TestAudit252RollbackRetryConservation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		audit252Isolate(t)
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		c := createClient(t, db, &model.Client{Name: "audit252-rollback-confirmed", Enable: true})
		u := createClient(t, db, &model.Client{Name: "audit252-rollback-unverified", Enable: true})
		drains := 0
		afterStatsDrainHook = func() { drains++ }
		removeFailure := audit252RollbackTrigger(t, db)

		audit252Open(t, tracker, audit252Panel(context.Background(), c.Id, c.Name), c.Name, "audit252-rollback-in", 3, 4)
		audit252Open(t, tracker, identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(u.Id), Name: u.Name}), u.Name, "audit252-rollback-unverified-in", 5, 6)
		audit252Open(t, tracker, context.Background(), c.Name, "audit252-rollback-anon-in", 7, 8)

		stats := &StatsService{}
		if err := stats.SaveStats(true, 60); err == nil || !strings.Contains(err.Error(), "audit252 confirmed rollback") {
			t.Fatalf("expected history write rollback, got %v", err)
		}
		if drains != 1 {
			t.Fatalf("rollback cut drained %d times, want 1", drains)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("rollback left confirmed usage: %+v", got)
		}
		if got := clientTxnUsage(t, db, u.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("rollback left unverified usage: %+v", got)
		}
		var historyCount int64
		if err := db.Model(&model.Stats{}).Count(&historyCount).Error; err != nil || historyCount != 0 {
			t.Fatalf("rollback left history rows=%d err=%v", historyCount, err)
		}
		statsMu.Lock()
		pendingCount := len(pendingUsage)
		pending := pendingCount == 1 && pendingUsage[c.Id] != nil && pendingUsage[c.Id].Up == 3 && pendingUsage[c.Id].Down == 4
		pendingRows := len(pendingStats)
		unwrittenNil := unwrittenRejectedLegacyStats == nil
		statsMu.Unlock()
		if !pending || pendingRows == 0 || !unwrittenNil {
			t.Fatalf("rollback did not restore confirmed pending or left retention unwritten: count=%d usage=%v rows=%d unwritten=%v",
				pendingCount, pending, pendingRows, !unwrittenNil)
		}
		paths := audit252RecordPaths(t)
		if len(paths) != 1 {
			t.Fatalf("rollback lost unverified retention: %v", paths)
		}
		record, err := readRejectedLegacyStats(paths[0])
		if err != nil {
			t.Fatal(err)
		}
		wantUnverified := core.UserTrafficDelta{ClientID: uint64(u.Id), Name: u.Name, Up: 5, Down: 6}
		if !reflect.DeepEqual(record.Sample.UnverifiedUsers, []core.UserTrafficDelta{wantUnverified}) {
			t.Fatalf("rollback retained wrong fragment: %+v", record.Sample)
		}

		removeFailure()
		if err := stats.SaveStats(true, 60); err != nil {
			t.Fatalf("retry after rollback: %v", err)
		}
		if drains != 2 {
			t.Fatalf("retry drained %d times, want 2 total (one empty)", drains)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 3 || got.TotalDown != 4 {
			t.Fatalf("retry confirmed usage=%+v want 3/4", got)
		}
		if got := clientTxnUsage(t, db, u.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("retry billed unverified usage: %+v", got)
		}
		if up, down := audit252History(t, db, c.Name); up != 10 || down != 12 {
			t.Fatalf("retry confirmed-name history=%d/%d want 10/12", up, down)
		}
		if up, down := audit252History(t, db, u.Name); up != 5 || down != 6 {
			t.Fatalf("retry unverified-name history=%d/%d want 5/6", up, down)
		}
		if after := audit252RecordPaths(t); !reflect.DeepEqual(paths, after) {
			t.Fatalf("retry duplicated retained record: %v -> %v", paths, after)
		}

		for i := 0; i < 2; i++ {
			if err := stats.SaveStats(true, 60); err != nil {
				t.Fatalf("empty round %d: %v", i+1, err)
			}
		}
		if drains != 4 {
			t.Fatalf("two empty rounds drain count=%d want 4", drains)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 3 || got.TotalDown != 4 {
			t.Fatalf("empty rounds changed confirmed usage: %+v", got)
		}
		if up, down := audit252History(t, db, c.Name); up != 10 || down != 12 {
			t.Fatalf("empty rounds changed history: %d/%d", up, down)
		}
		if after := audit252RecordPaths(t); !reflect.DeepEqual(paths, after) {
			t.Fatalf("empty rounds changed records: %v -> %v", paths, after)
		}
		t.Logf("backend=%s rollback restored pending and retained unverified once; retry billed 3/4 once; empties conserved", db.Dialector.Name())
	})
}

func TestAudit252RetentionWriteFailureRetriesWithoutRebilling(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		audit252Isolate(t)
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		c := createClient(t, db, &model.Client{Name: "audit252-retry-confirmed", Enable: true})
		u := createClient(t, db, &model.Client{Name: "audit252-retry-unverified", Enable: true})
		dir := filepath.Join(config.GetDBFolderPath(), rejectedLegacyStatsDir)
		if err := os.WriteFile(dir, []byte("fixture prevents spool creation"), 0o600); err != nil {
			t.Fatal(err)
		}
		drains := 0
		afterStatsDrainHook = func() { drains++ }
		audit252Open(t, tracker, audit252Panel(context.Background(), c.Id, c.Name), c.Name, "audit252-retry-panel-in", 3, 4)
		audit252Open(t, tracker, identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(u.Id), Name: u.Name}), u.Name, "audit252-retry-unverified-in", 5, 6)

		stats := &StatsService{}
		if err := stats.SaveStats(true, 60); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
			t.Fatalf("blocked retention was not reported: %v", err)
		}
		if drains != 1 {
			t.Fatalf("first cut drained %d times, want 1", drains)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 3 || got.TotalDown != 4 {
			t.Fatalf("confirmed customer did not settle before retention failure: %+v", got)
		}
		if got := clientTxnUsage(t, db, u.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("unverified customer billed during retention failure: %+v", got)
		}
		statsMu.Lock()
		held := unwrittenRejectedLegacyStats
		statsMu.Unlock()
		wantUnverified := core.UserTrafficDelta{ClientID: uint64(u.Id), Name: u.Name, Up: 5, Down: 6}
		if held == nil || !reflect.DeepEqual(held.record.Sample.UnverifiedUsers, []core.UserTrafficDelta{wantUnverified}) {
			t.Fatalf("failed retention lost original unverified sample: %+v", held)
		}
		if err := stats.SaveStats(true, 60); !errors.Is(err, errLegacyStatsRetentionUnconfirmed) || drains != 1 {
			t.Fatalf("retry while blocked drained again or lost error: err=%v drains=%d", err, drains)
		}
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := stats.SaveStats(true, 60); err != nil {
			t.Fatalf("retry after storage recovery: %v", err)
		}
		if drains != 2 {
			t.Fatalf("recovery drained %d times, want 2 (one empty)", drains)
		}
		paths := audit252RecordPaths(t)
		if len(paths) != 1 {
			t.Fatalf("original cut persisted %v, want one record", paths)
		}
		record, err := readRejectedLegacyStats(paths[0])
		if err != nil || !reflect.DeepEqual(record.Sample.UnverifiedUsers, []core.UserTrafficDelta{wantUnverified}) {
			t.Fatalf("recovered record wrong: %+v %v", record, err)
		}
		for i := 0; i < 2; i++ {
			if err := stats.SaveStats(true, 60); err != nil {
				t.Fatalf("empty round %d: %v", i+1, err)
			}
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 3 || got.TotalDown != 4 {
			t.Fatalf("recovery or empty rounds rebilled confirmed customer: %+v", got)
		}
		if got := clientTxnUsage(t, db, u.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("recovery or empty rounds billed unverified customer: %+v", got)
		}
		if after := audit252RecordPaths(t); !reflect.DeepEqual(paths, after) {
			t.Fatalf("empty rounds changed retained records: %v -> %v", paths, after)
		}
		t.Logf("backend=%s confirmed settled while retention blocked; retry persisted original cut once without rebilling", db.Dialector.Name())
	})
}

func TestAudit252FailureKeepsOriginalSampleAndNoReplay(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		audit252Isolate(t)
		db := manualResetSimpleDB(t)
		tracker := legacyResetTestTracker(t)
		p := createClient(t, db, &model.Client{Name: "audit252-pending", Enable: true})
		c := createClient(t, db, &model.Client{Name: "audit252-rejected", Enable: true})
		stats := &StatsService{}
		statsMu.Lock()
		pendingUsage = map[uint]*pendingUserDelta{p.Id: {ClientId: p.Id, Up: 2, Down: 3}}
		pendingStats = []model.Stats{
			{Resource: "user", Tag: p.Name, Direction: true, Traffic: 2},
			{Resource: "user", Tag: p.Name, Direction: false, Traffic: 3},
		}
		statsMu.Unlock()

		confirmedFragment := core.UserTrafficDelta{ClientID: uint64(c.Id), Name: c.Name, Up: 5, Down: 7}
		source := core.UnmanagedTrafficSource{
			TagTraffic: core.TagTraffic{Tag: c.Name, Up: 2, Down: 3},
			SourceID:   7, Origin: core.TrafficOriginPanel, Inbound: "audit252-rejected-in",
		}
		sample := core.LegacyStatsSample{
			HistoryOverflow:  true,
			Stats:            []model.Stats{{Resource: "user", Tag: c.Name, Direction: true, Traffic: 5}},
			Users:            []core.UserTrafficDelta{confirmedFragment},
			ConfirmedUsers:   []core.UserTrafficDelta{confirmedFragment},
			Unmanaged:        []core.TagTraffic{{Tag: c.Name, Up: 2, Down: 3}},
			UnmanagedSources: []core.UnmanagedTrafficSource{source},
		}
		err := stats.persistLegacyStatsCut(db, sample, true, 60, nil)
		if !errors.Is(err, errUnrepresentableLegacyStats) || errors.Is(err, errLegacyStatsRetentionUnconfirmed) {
			t.Fatalf("unrepresentable cut not retained: %v", err)
		}
		statsMu.Lock()
		keptPending := len(pendingUsage) == 1 && pendingUsage[p.Id] != nil && pendingUsage[p.Id].Up == 2 && pendingUsage[p.Id].Down == 3
		keptRows := len(pendingStats) == 2 && pendingStats[0].Traffic == 2 && pendingStats[1].Traffic == 3
		unwrittenNil := unwrittenRejectedLegacyStats == nil
		statsMu.Unlock()
		if !keptPending || !keptRows || !unwrittenNil {
			t.Fatalf("failed cut changed prior pending or left unwritten retention: pending=%v rows=%v unwrittenNil=%v", keptPending, keptRows, unwrittenNil)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("failed cut partially charged client: %+v", got)
		}
		paths := audit252RecordPaths(t)
		if len(paths) != 1 {
			t.Fatalf("want one failed original record, got %v", paths)
		}
		record, err := readRejectedLegacyStats(paths[0])
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(record.Sample, sample) || !strings.Contains(record.Reason, "user history overflow") {
			t.Fatalf("failed original sample altered: reason=%q sample=%+v", record.Reason, record.Sample)
		}

		audit252Open(t, tracker, audit252Panel(context.Background(), p.Id, p.Name), p.Name, "audit252-retry-in", 7, 8)
		if err := stats.SaveStats(true, 60); err != nil {
			t.Fatalf("normal cut after rejection: %v", err)
		}
		if got := clientTxnUsage(t, db, p.Id); got.TotalUp != 9 || got.TotalDown != 11 {
			t.Fatalf("prior pending plus new confirmed=%+v want 9/11", got)
		}
		if got := clientTxnUsage(t, db, c.Id); got.TotalUp != 0 || got.TotalDown != 0 {
			t.Fatalf("rejected traffic replayed to client: %+v", got)
		}
		if up, down := audit252History(t, db, p.Name); up != 9 || down != 11 {
			t.Fatalf("normal history=%d/%d want 9/11", up, down)
		}
		if up, down := audit252History(t, db, c.Name); up != 0 || down != 0 {
			t.Fatalf("rejected sample history replayed: %d/%d", up, down)
		}
		for i := 0; i < 2; i++ {
			if err := stats.SaveStats(true, 60); err != nil {
				t.Fatalf("empty round %d: %v", i+1, err)
			}
		}
		if got := clientTxnUsage(t, db, p.Id); got.TotalUp != 9 || got.TotalDown != 11 {
			t.Fatalf("empty rounds changed usage: %+v", got)
		}
		if after := audit252RecordPaths(t); !reflect.DeepEqual(paths, after) {
			t.Fatalf("empty rounds changed retained records: %v -> %v", paths, after)
		}
		t.Logf("backend=%s failed original sample retained byte-for-byte, prior pending preserved to 9/11 without replay", db.Dialector.Name())
	})
}
