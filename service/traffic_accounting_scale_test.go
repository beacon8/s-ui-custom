package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type trafficSQLStats struct {
	Total int
}

type trafficSQLCounter struct {
	mu    sync.Mutex
	count int
}

func (c *trafficSQLCounter) LogMode(gormlogger.LogLevel) gormlogger.Interface { return c }
func (c *trafficSQLCounter) Info(context.Context, string, ...interface{})     {}
func (c *trafficSQLCounter) Warn(context.Context, string, ...interface{})     {}
func (c *trafficSQLCounter) Error(context.Context, string, ...interface{})    {}
func (c *trafficSQLCounter) Trace(_ context.Context, _ time.Time, _ func() (string, int64), _ error) {
	// Count statements only; calling the GORM SQL renderer here would format
	// every bind parameter and distort latency measurements.
	c.mu.Lock()
	c.count++
	c.mu.Unlock()
}

func (c *trafficSQLCounter) reset() {
	c.mu.Lock()
	c.count = 0
	c.mu.Unlock()
}

func (c *trafficSQLCounter) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

func (c *trafficSQLCounter) stats() trafficSQLStats {
	return trafficSQLStats{Total: c.total()}
}

type trafficScaleMetrics struct {
	Backend        string
	N              int
	Chunks         int
	PersistDur     time.Duration
	FailureDur     time.Duration
	SettleDur      time.Duration
	SQLCount       int
	AssignedUp     int64
	AssignedDown   int64
	UnassignedUp   int64
	UnassignedDown int64
	Unassigned     int
	HistoryRows    int
	WALBefore      int64
	WALAfter       int64
	WALDelta       int64
}

func TestTrafficAccountingScaleSyntheticBothBackends(t *testing.T) {
	for _, n := range []int{1000, 10000} {
		n := n
		t.Run(fmt.Sprintf("n%d", n), func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				runTrafficAccountingScaleScenario(t, n)
			})
		})
	}
}

// TestTrafficAccountingScaleSyntheticGated is the reproducible 50k/100k gate.
// It stays skipped in the normal suite so this branch does not compete with the
// API scale matrix; run it explicitly with SUI_TRAFFIC_SCALE_N=50000/100000.
func TestTrafficAccountingScaleSyntheticGated(t *testing.T) {
	raw := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_SCALE_N"))
	if raw == "" {
		t.Skip("SUI_TRAFFIC_SCALE_N not set; 50k/100k accounting scale not run in this round")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		t.Fatalf("invalid SUI_TRAFFIC_SCALE_N=%q", raw)
	}
	forEachBackend(t, func(t *testing.T) {
		runTrafficAccountingScaleScenario(t, n)
	})
}

func runTrafficAccountingScaleScenario(t *testing.T, n int) trafficScaleMetrics {
	t.Helper()
	backend := "sqlite"
	if config.DBPostgres == os.Getenv("SUI_DB_TYPE") {
		backend = "postgres"
	}
	db := setupTrafficAccountingDB(t)
	counter := &trafficSQLCounter{}
	prevLogger := db.Logger
	db.Logger = counter
	t.Cleanup(func() { db.Logger = prevLogger })

	clients := make([]model.Client, n)
	for i := range clients {
		clients[i] = model.Client{Name: fmt.Sprintf("scale-%06d", i), Enable: true}
	}
	if err := db.CreateInBatches(&clients, 1000).Error; err != nil {
		t.Fatalf("create %d clients: %v", n, err)
	}
	usageRows := make([]model.ClientUsage, n)
	var initialUp, initialDown int64
	for i, c := range clients {
		up := int64(i % 7)
		down := int64(i % 11)
		initialUp += up
		initialDown += down
		usageRows[i] = model.ClientUsage{
			ClientId: c.Id, TotalUp: up, TotalDown: down, BaseUp: 0, BaseDown: 0,
			OnlineAt: 100, Cycle: 0,
		}
	}
	if err := db.CreateInBatches(&usageRows, 1000).Error; err != nil {
		t.Fatalf("create %d usage rows: %v", n, err)
	}
	// Two deleted clients whose deltas must be reported as unassigned.
	deletedIDs := make([]uint64, 0, 2)
	for i := 0; i < 2; i++ {
		row := model.Client{Name: fmt.Sprintf("scale-deleted-%d", i), Enable: true}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		deletedIDs = append(deletedIDs, uint64(row.Id))
		if err := db.Where("id = ?", row.Id).Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
	}
	users := make([]core.UserTrafficDelta, 0, n+2)
	cycles := make(map[uint64]int64, n+2)
	var sumUp, sumDown int64
	for i, c := range clients {
		up := int64(10 + i%7)
		down := int64(20 + i%5)
		sumUp += up
		sumDown += down
		users = append(users, core.UserTrafficDelta{ClientID: uint64(c.Id), Name: c.Name, Up: up, Down: down})
		cycles[uint64(c.Id)] = 0
	}
	var deletedUp, deletedDown int64
	for i, id := range deletedIDs {
		up := int64(31 + i)
		down := int64(41 + i)
		deletedUp += up
		deletedDown += down
		users = append(users, core.UserTrafficDelta{ClientID: id, Name: fmt.Sprintf("scale-deleted-%d", i), Up: up, Down: down})
		cycles[id] = 0
	}
	batchID := uint64(8000)
	instance := fmt.Sprintf("scale-%s-%d", backend, n)
	batch := core.TrafficBatch{
		Instance:    instance,
		ID:          batchID,
		SampledAt:   1700000000123,
		Inbound:     []core.TagTraffic{{Tag: "scale-in", Up: sumUp, Down: sumDown}},
		Outbound:    []core.TagTraffic{{Tag: "scale-out", Up: sumUp, Down: sumDown}},
		Users:       users,
		UserSources: &core.TrafficBatchUserSources{Confirmed: users},
		Unmanaged:   []core.TagTraffic{{Tag: "scale-unmanaged", Up: 5, Down: 6}},
	}

	acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
	if err != nil {
		t.Fatal(err)
	}
	bindTrafficTargetForTest(t, acc, db)
	persistStart := time.Now()
	persistSyntheticEntry(t, acc, trafficSpoolEntry{
		Instance: instance, BatchID: batchID, EnableTraffic: true, BucketSeconds: 60,
		CyclesKnown: true, SampleCycles: cycles, Batch: batch,
	})
	persistDur := time.Since(persistStart)

	if backend == "sqlite" {
		if err := db.Exec("PRAGMA wal_autocheckpoint=0").Error; err != nil {
			t.Fatal(err)
		}
	}
	walBefore := trafficWALLSN(t, db, backend)

	// Failure before commit, then replay: DB/spool must be unchanged and no
	// partial batch rows remain.
	prevHook := trafficAccountingAfterApplyHook
	t.Cleanup(func() { trafficAccountingAfterApplyHook = prevHook })
	trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error { return errors.New("scale injected pre-commit failure") }
	counter.reset()
	failStart := time.Now()
	if _, err := acc.Settle(nil, db); err == nil || !strings.Contains(err.Error(), "scale injected pre-commit failure") {
		t.Fatalf("injected scale failure err = %v", err)
	}
	failureDur := time.Since(failStart)
	failureSQL := counter.total()
	_ = failureSQL
	trafficAccountingAfterApplyHook = nil
	if spoolEntryCount(t, acc) != 1 {
		t.Fatalf("spool entry lost after failed scale settle")
	}
	var unchangedSum struct{ Up, Down int64 }
	if err := db.Raw("SELECT COALESCE(SUM(total_up),0) AS up, COALESCE(SUM(total_down),0) AS down FROM client_usage").Scan(&unchangedSum).Error; err != nil {
		t.Fatal(err)
	}
	if unchangedSum.Up != initialUp || unchangedSum.Down != initialDown {
		t.Fatalf("failed scale settle changed totals: got %d/%d want %d/%d", unchangedSum.Up, unchangedSum.Down, initialUp, initialDown)
	}
	var cpCount int64
	_ = db.Model(&model.TrafficCheckpoint{}).Count(&cpCount).Error
	if cpCount != 0 {
		t.Fatalf("failed scale settle created %d checkpoints", cpCount)
	}
	var statsBefore int64
	_ = db.Model(&model.Stats{}).Count(&statsBefore).Error
	if statsBefore != 0 {
		t.Fatalf("failed scale settle wrote %d history rows", statsBefore)
	}

	counter.reset()
	settleStart := time.Now()
	results, err := acc.Settle(nil, db)
	settleDur := time.Since(settleStart)
	sqlCount := counter.total()
	if err != nil {
		t.Fatalf("scale replay settle failed: %v", err)
	}
	if len(results) != 1 || results[0].AlreadyCommitted || !results[0].RemovedEntry {
		t.Fatalf("scale settle results = %+v", results)
	}
	usage := results[0].Usage
	wantChunks := (n + 2 + database.UsageBatchChunk - 1) / database.UsageBatchChunk
	if usage.MergedClients != n+2 || usage.ChangedClients != n || usage.Chunks != wantChunks {
		t.Fatalf("scale usage classification = %+v, want merged=%d changed=%d chunks=%d", usage, n+2, n, wantChunks)
	}
	if usage.UnassignedClients != 2 || usage.UnassignedUp != deletedUp || usage.UnassignedDown != deletedDown {
		t.Fatalf("scale unassigned = %+v, want 2 clients %d/%d", usage, deletedUp, deletedDown)
	}
	if usage.AssignedUp != sumUp || usage.AssignedDown != sumDown {
		t.Fatalf("scale assigned = %d/%d, want %d/%d", usage.AssignedUp, usage.AssignedDown, sumUp, sumDown)
	}
	wantHistoryRows := 2*(n+2) + 6
	if results[0].HistoryRows != wantHistoryRows {
		t.Fatalf("scale history rows = %d, want %d", results[0].HistoryRows, wantHistoryRows)
	}
	var afterSum struct{ Up, Down int64 }
	if err := db.Raw("SELECT COALESCE(SUM(total_up),0) AS up, COALESCE(SUM(total_down),0) AS down FROM client_usage").Scan(&afterSum).Error; err != nil {
		t.Fatal(err)
	}
	if afterSum.Up != initialUp+sumUp || afterSum.Down != initialDown+sumDown {
		t.Fatalf("scale totals after replay = %d/%d, want %d/%d", afterSum.Up, afterSum.Down, initialUp+sumUp, initialDown+sumDown)
	}
	var histByResource []struct {
		Resource string
		Total    int64
	}
	if err := db.Raw("SELECT resource, COALESCE(SUM(traffic),0) AS total FROM stats GROUP BY resource").Scan(&histByResource).Error; err != nil {
		t.Fatal(err)
	}
	gotHist := make(map[string]int64, len(histByResource))
	for _, row := range histByResource {
		gotHist[row.Resource] = row.Total
	}
	if len(gotHist) != 4 {
		t.Fatalf("scale history resources = %v, want inbound/outbound/client/user", gotHist)
	}
	if gotHist["user"] != 11 {
		t.Fatalf("scale unmanaged user history total = %d, want 5+6=11 (all=%v)", gotHist["user"], gotHist)
	}
	if wantClient := sumUp + sumDown + deletedUp + deletedDown; gotHist[statsClientResource] != wantClient {
		t.Fatalf("scale client history total = %d, want %d (all=%v)", gotHist[statsClientResource], wantClient, gotHist)
	}
	if gotHist["inbound"] != sumUp+sumDown || gotHist["outbound"] != sumUp+sumDown {
		t.Fatalf("scale inbound/outbound history = %d/%d, want %d/%d", gotHist["inbound"], gotHist["outbound"], sumUp+sumDown, sumUp+sumDown)
	}
	// Spot check first/middle/last active clients and no orphan rows.
	for _, idx := range []int{0, n / 2, n - 1} {
		c := clients[idx]
		wantUp := int64(idx%7) + int64(10+idx%7)
		wantDown := int64(idx%11) + int64(20+idx%5)
		loaded, err := database.LoadClientUsage(db, []uint{c.Id})
		if err != nil {
			t.Fatal(err)
		}
		u := loaded[c.Id]
		if u.TotalUp != wantUp || u.TotalDown != wantDown || u.OnlineAt != 1700000000 || u.Cycle != 0 || u.BaseUp != 0 {
			t.Fatalf("scale client %d usage = %+v, want %d/%d online 1700000000", c.Id, u, wantUp, wantDown)
		}
	}
	var orphans int64
	if err := db.Table("client_usage AS cu").Joins("LEFT JOIN clients AS c ON c.id = cu.client_id").Where("c.id IS NULL").Count(&orphans).Error; err != nil {
		t.Fatal(err)
	}
	if orphans != 0 {
		t.Fatalf("scale orphans = %d", orphans)
	}
	var cp model.TrafficCheckpoint
	if err := db.Where("instance = ?", instance).First(&cp).Error; err != nil {
		t.Fatal(err)
	}
	if cp.LastBatchID != batchID || cp.LastDigest != results[0].BatchDigest || cp.Status != model.TrafficCheckpointActive {
		t.Fatalf("scale checkpoint = %+v", cp)
	}
	if spoolEntryCount(t, acc) != 0 {
		t.Fatal("scale spool entry not removed")
	}
	maxSQL := 4*usage.Chunks + (wantHistoryRows+statsInsertBatch-1)/statsInsertBatch + 30
	if sqlCount > maxSQL {
		t.Fatalf("scale SQL count %d exceeds bounded expectation %d (chunks=%d)", sqlCount, maxSQL, usage.Chunks)
	}
	walAfter := trafficWALLSN(t, db, backend)
	metrics := trafficScaleMetrics{
		Backend: backend, N: n, Chunks: usage.Chunks,
		PersistDur: persistDur, FailureDur: failureDur, SettleDur: settleDur, SQLCount: sqlCount,
		AssignedUp: usage.AssignedUp, AssignedDown: usage.AssignedDown,
		UnassignedUp: usage.UnassignedUp, UnassignedDown: usage.UnassignedDown, Unassigned: usage.UnassignedClients,
		HistoryRows: results[0].HistoryRows, WALBefore: walBefore, WALAfter: walAfter, WALDelta: walAfter - walBefore,
	}
	t.Logf("TRAFFIC_SCALE backend=%s n=%d chunks=%d chunk_size=%d persist=%s failure_settle=%s replay_settle=%s sql=%d history_rows=%d history_bucket=%d assigned_up=%d assigned_down=%d unassigned_clients=%d unassigned_up=%d unassigned_down=%d initial_total=%d/%d failure_after_total=%d/%d replay_total=%d/%d wal_before=%d wal_after=%d wal_delta=%d",
		metrics.Backend, metrics.N, metrics.Chunks, database.UsageBatchChunk,
		metrics.PersistDur, metrics.FailureDur, metrics.SettleDur, metrics.SQLCount,
		metrics.HistoryRows, results[0].HistoryBucket, metrics.AssignedUp, metrics.AssignedDown,
		metrics.Unassigned, metrics.UnassignedUp, metrics.UnassignedDown,
		initialUp, initialDown, unchangedSum.Up, unchangedSum.Down, afterSum.Up, afterSum.Down,
		metrics.WALBefore, metrics.WALAfter, metrics.WALDelta)
	return metrics
}

func trafficWALLSN(t *testing.T, db *gorm.DB, backend string) int64 {
	t.Helper()
	if backend == "sqlite" {
		path := config.GetDBPath() + "-wal"
		if info, err := os.Stat(path); err == nil {
			return info.Size()
		}
		return 0
	}
	var lsn string
	if err := db.Raw("SELECT pg_current_wal_lsn()::text").Scan(&lsn).Error; err != nil {
		return -1
	}
	var bytes int64
	if err := db.Raw("SELECT pg_wal_lsn_diff(?::pg_lsn, '0/0'::pg_lsn)", lsn).Scan(&bytes).Error; err != nil {
		return -1
	}
	return bytes
}
