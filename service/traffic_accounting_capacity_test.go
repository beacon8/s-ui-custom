package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	capacityDefaultActiveCycles = 3
	capacityDefaultMaxCycleMS   = 120000
	capacityMaxN                = 100000

	capacitySustainedN              = 30000
	capacitySustainedHealthySamples = 100
)

type capacityMemAddr string

func (a capacityMemAddr) Network() string { return "mem" }
func (a capacityMemAddr) String() string  { return string(a) }

// capacityMemConn is a pure in-memory net.Conn replacement: no sockets, no
// goroutines and no real network traffic.
type capacityMemConn struct {
	readRemaining int
	closed        bool
}

func (c *capacityMemConn) Read(p []byte) (int, error) {
	if c.closed {
		return 0, net.ErrClosed
	}
	if c.readRemaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > c.readRemaining {
		n = c.readRemaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'u'
	}
	c.readRemaining -= n
	return n, nil
}

func (c *capacityMemConn) Write(p []byte) (int, error) {
	if c.closed {
		return 0, net.ErrClosed
	}
	return len(p), nil
}

func (c *capacityMemConn) Close() error {
	c.closed = true
	return nil
}

func (c *capacityMemConn) LocalAddr() net.Addr              { return capacityMemAddr("mem-local") }
func (c *capacityMemConn) RemoteAddr() net.Addr             { return capacityMemAddr("mem-remote") }
func (c *capacityMemConn) SetDeadline(time.Time) error      { return nil }
func (c *capacityMemConn) SetReadDeadline(time.Time) error  { return nil }
func (c *capacityMemConn) SetWriteDeadline(time.Time) error { return nil }

type capacitySQLProfile struct {
	SQLCount   int
	Begin      int
	Commit     int
	Rollback   int
	CategoryMs map[string]float64
	CommitMs   float64
}

type capacitySQLProfiler struct {
	mu       sync.Mutex
	sqlCount int
	begin    int
	commit   int
	rollback int
	catDur   map[string]time.Duration
	pretend  func(string) string
}

func newCapacitySQLProfiler() *capacitySQLProfiler {
	return &capacitySQLProfiler{catDur: map[string]time.Duration{}}
}

func capacitySQLCategory(query string) string {
	u := strings.ToUpper(strings.TrimSpace(query))
	switch {
	case strings.HasPrefix(u, "BEGIN"):
		return "tx_begin"
	case strings.HasPrefix(u, "COMMIT"):
		return "tx_commit"
	case strings.HasPrefix(u, "ROLLBACK"):
		return "tx_rollback"
	case strings.Contains(u, "TRAFFIC_CHECKPOINTS"):
		return "checkpoint"
	case strings.Contains(u, "STATS"):
		if strings.HasPrefix(u, "INSERT") {
			return "history_upsert"
		}
		return "history_other"
	case strings.Contains(u, "CLIENT_USAGE"):
		if strings.HasPrefix(u, "UPDATE") {
			return "usage_update"
		}
		if strings.HasPrefix(u, "INSERT") {
			return "usage_insert"
		}
		return "usage_select"
	case strings.Contains(u, "CLIENTS"):
		return "clients_read_lock"
	default:
		return "other"
	}
}

func (p *capacitySQLProfiler) record(query string, dur time.Duration) {
	cat := capacitySQLCategory(query)
	p.mu.Lock()
	p.sqlCount++
	p.catDur[cat] += dur
	p.mu.Unlock()
}

func (p *capacitySQLProfiler) noteBegin() {
	p.mu.Lock()
	p.begin++
	p.mu.Unlock()
}

func (p *capacitySQLProfiler) noteCommit() {
	p.mu.Lock()
	p.commit++
	p.mu.Unlock()
}

func (p *capacitySQLProfiler) noteRollback() {
	p.mu.Lock()
	p.rollback++
	p.mu.Unlock()
}

func (p *capacitySQLProfiler) snapshot() capacitySQLProfile {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := capacitySQLProfile{SQLCount: p.sqlCount, Begin: p.begin, Commit: p.commit, Rollback: p.rollback, CategoryMs: map[string]float64{}}
	for k, v := range p.catDur {
		out.CategoryMs[k] = float64(v) / float64(time.Millisecond)
	}
	out.CommitMs = out.CategoryMs["tx_commit"]
	return out
}

func (p *capacitySQLProfiler) reset() {
	p.mu.Lock()
	p.sqlCount = 0
	p.begin = 0
	p.commit = 0
	p.rollback = 0
	p.catDur = map[string]time.Duration{}
	p.mu.Unlock()
}

type capacityProfiledPool struct {
	inner gorm.ConnPool
	p     *capacitySQLProfiler
}

func (w *capacityProfiledPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return w.inner.PrepareContext(ctx, query)
}

func (w *capacityProfiledPool) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	start := time.Now()
	res, err := w.inner.ExecContext(ctx, query, args...)
	w.p.record(query, time.Since(start))
	return res, err
}

func (w *capacityProfiledPool) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	start := time.Now()
	rows, err := w.inner.QueryContext(ctx, query, args...)
	w.p.record(query, time.Since(start))
	return rows, err
}

func (w *capacityProfiledPool) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	start := time.Now()
	row := w.inner.QueryRowContext(ctx, query, args...)
	w.p.record(query, time.Since(start))
	return row
}

func (w *capacityProfiledPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	type txBeginner interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}
	beginner, ok := w.inner.(txBeginner)
	if !ok {
		if poolBeginner, ok := w.inner.(gorm.ConnPoolBeginner); ok {
			start := time.Now()
			cp, err := poolBeginner.BeginTx(ctx, opts)
			w.p.record("BEGIN", time.Since(start))
			if err != nil {
				return nil, err
			}
			w.p.noteBegin()
			return cp, nil
		}
		return nil, errors.New("capacity profiler: underlying pool cannot begin transaction")
	}
	start := time.Now()
	tx, err := beginner.BeginTx(ctx, opts)
	w.p.record("BEGIN", time.Since(start))
	if err != nil {
		return nil, err
	}
	w.p.noteBegin()
	return &capacityProfiledTx{Tx: tx, p: w.p}, nil
}

type capacityProfiledTx struct {
	*sql.Tx
	p *capacitySQLProfiler
}

func (t *capacityProfiledTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return t.Tx.PrepareContext(ctx, query)
}

func (t *capacityProfiledTx) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	start := time.Now()
	res, err := t.Tx.ExecContext(ctx, query, args...)
	t.p.record(query, time.Since(start))
	return res, err
}

func (t *capacityProfiledTx) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	start := time.Now()
	rows, err := t.Tx.QueryContext(ctx, query, args...)
	t.p.record(query, time.Since(start))
	return rows, err
}

func (t *capacityProfiledTx) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	start := time.Now()
	row := t.Tx.QueryRowContext(ctx, query, args...)
	t.p.record(query, time.Since(start))
	return row
}

func (t *capacityProfiledTx) StmtContext(ctx context.Context, stmt *sql.Stmt) *sql.Stmt {
	return t.Tx.StmtContext(ctx, stmt)
}

func (t *capacityProfiledTx) Commit() error {
	start := time.Now()
	err := t.Tx.Commit()
	t.p.record("COMMIT", time.Since(start))
	if err == nil {
		t.p.noteCommit()
	}
	return err
}

func (t *capacityProfiledTx) Rollback() error {
	start := time.Now()
	err := t.Tx.Rollback()
	t.p.record("ROLLBACK", time.Since(start))
	t.p.noteRollback()
	return err
}

func capacityUp(idx, cycle int) int64 {
	return 100 + int64(idx%97) + int64(cycle)*13
}

func capacityDown(idx, cycle int) int64 {
	return 200 + int64(idx%89) + int64(cycle)*17
}

type capacityCycleTiming struct {
	cycle int
	total time.Duration
}

type capacityLatencyStats struct {
	P50, P95, P99, Max time.Duration
	Over5s, Over10s    int
}

func capacitySummarizeLatencies(samples []capacityCycleTiming) capacityLatencyStats {
	var stats capacityLatencyStats
	if len(samples) == 0 {
		return stats
	}
	ordered := make([]time.Duration, len(samples))
	for i, sample := range samples {
		ordered[i] = sample.total
		if sample.total > 5*time.Second {
			stats.Over5s++
		}
		if sample.total > 10*time.Second {
			stats.Over10s++
		}
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	nearestRank := func(p int) time.Duration {
		return ordered[(p*len(ordered)+99)/100-1]
	}
	stats.P50, stats.P95, stats.P99 = nearestRank(50), nearestRank(95), nearestRank(99)
	stats.Max = ordered[len(ordered)-1]
	return stats
}

func capacityLogLatencyGroup(t *testing.T, backend string, n int, group string, samples []capacityCycleTiming) {
	t.Helper()
	stats := capacitySummarizeLatencies(samples)
	cycles := make([]int, len(samples))
	valuesNS := make([]int64, len(samples))
	for i, sample := range samples {
		cycles[i], valuesNS[i] = sample.cycle, sample.total.Nanoseconds()
	}
	t.Logf("CAPACITY_LATENCY backend=%s n=%d group=%s scheduling=offline_closed_loop timing_scope=sample_plus_all_settle_attempts samples=%d p50=%s p95=%s p99=%s max=%s over_5s=%d over_10s=%d cycles=%v values_ns=%v",
		backend, n, group, len(samples), stats.P50, stats.P95, stats.P99, stats.Max, stats.Over5s, stats.Over10s, cycles, valuesNS)
}

func capacityBackend(t *testing.T, fn func(*testing.T, string)) {
	t.Helper()
	backend := strings.ToLower(strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_BACKEND")))
	switch backend {
	case "", "sqlite", "postgres":
	default:
		t.Fatalf("unsupported SUI_TRAFFIC_CAPACITY_BACKEND=%q (want sqlite, postgres or empty)", backend)
	}
	if backend == "" || backend == "sqlite" {
		t.Run("sqlite", func(t *testing.T) {
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			fn(t, "sqlite")
		})
	}
	if backend == "" || backend == "postgres" {
		t.Run("postgres", func(t *testing.T) {
			dsn := newTestPostgres(t)
			t.Setenv("SUI_DB_TYPE", config.DBPostgres)
			t.Setenv("SUI_DB_DSN", dsn)
			fn(t, "postgres")
		})
	}
}

func capacityPendingFiles(t *testing.T, dir string) (count int, total, largest int64) {
	t.Helper()
	items, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if !strings.HasSuffix(item.Name(), trafficSpoolEntrySuffix) {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, item.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("pending path %s is not regular: %v", item.Name(), info.Mode())
		}
		count++
		total += info.Size()
		if info.Size() > largest {
			largest = info.Size()
		}
	}
	return count, total, largest
}

func capacitySpoolBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

func capacityDirBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".entry.json") {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
	}
	return total
}

func capacityDBBytes(t *testing.T, db *gorm.DB, backend string) int64 {
	t.Helper()
	if backend == "sqlite" {
		var total int64
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if info, err := os.Stat(config.GetDBPath() + suffix); err == nil {
				total += info.Size()
			}
		}
		return total
	}
	var size int64
	if err := db.Raw("SELECT pg_database_size(current_database())").Scan(&size).Error; err != nil {
		t.Fatal(err)
	}
	return size
}

func capacityTimevalSeconds(tv syscall.Timeval) float64 {
	return float64(tv.Sec) + float64(tv.Usec)/1e6
}

func capacityResourceUsage() (maxrss int64, userSec, sysSec float64) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, 0, 0
	}
	return int64(ru.Maxrss), capacityTimevalSeconds(ru.Utime), capacityTimevalSeconds(ru.Stime)
}

func capacityInjectTraffic(t *testing.T, tracker *core.SessionTracker, idx, cycle int, name, outboundTag string, readBuf, writeBuf []byte, source, destination M.Socksaddr) {
	t.Helper()
	up := capacityUp(idx, cycle)
	down := capacityDown(idx, cycle)
	conn := &capacityMemConn{readRemaining: int(up)}
	metadata := adapter.InboundContext{
		Inbound:       "cap-in",
		User:          name,
		RouteOutbound: outboundTag,
		Source:        source,
		Destination:   destination,
	}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: uint64(idx + 1), Name: name})
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, uint64(idx+1))
	tracked := tracker.RoutedConnection(ctx, conn, metadata, nil, nil)
	remaining := int(up)
	for remaining > 0 {
		chunk := readBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Read(chunk)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("inject upload idx=%d cycle=%d read: %v", idx, cycle, err)
		}
		if n <= 0 {
			t.Fatalf("inject upload idx=%d cycle=%d returned %d bytes err=%v", idx, cycle, n, err)
		}
		remaining -= n
	}
	remaining = int(down)
	for remaining > 0 {
		chunk := writeBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Write(chunk)
		if err != nil {
			t.Fatalf("inject download idx=%d cycle=%d write: %v", idx, cycle, err)
		}
		if n != len(chunk) {
			t.Fatalf("inject download idx=%d cycle=%d short write %d/%d", idx, cycle, n, len(chunk))
		}
		remaining -= n
	}
	if err := tracked.Close(); err != nil {
		t.Fatalf("inject close idx=%d cycle=%d: %v", idx, cycle, err)
	}
}

type capacityUsageObservation struct {
	Digest            string
	ObservedRows      int
	UsageRows         int64
	Orphans           int64
	ObservedTotalUp   int64
	ObservedTotalDown int64
	Duration          time.Duration
}

// capacityVerifyUsage streams every client row in bounded keyset pages (never
// one SQL query per user) and verifies lifetime totals, base, cycle, current
// period, online_at update and ownership name. It returns the observed row
// counts/totals and a digest of the full table so failed-settlement before/after
// diffs can be compared.
func capacityVerifyUsage(t *testing.T, db *gorm.DB, n int, expectedUp, expectedDown []int64, expectedOnlineAt int64) capacityUsageObservation {
	t.Helper()
	start := time.Now()
	h := sha256.New()
	type usageRow struct {
		ClientId  uint64 `gorm:"column:client_id"`
		Name      string `gorm:"column:name"`
		TotalUp   int64  `gorm:"column:total_up"`
		TotalDown int64  `gorm:"column:total_down"`
		BaseUp    int64  `gorm:"column:base_up"`
		BaseDown  int64  `gorm:"column:base_down"`
		OnlineAt  int64  `gorm:"column:online_at"`
		Cycle     int64  `gorm:"column:cycle"`
	}
	seen := 0
	var lastID uint64
	var observedTotalUp, observedTotalDown int64
	for {
		var rows []usageRow
		err := db.Raw(`SELECT c.id AS client_id, c.name AS name,
			COALESCE(u.total_up,0) AS total_up, COALESCE(u.total_down,0) AS total_down,
			COALESCE(u.base_up,0) AS base_up, COALESCE(u.base_down,0) AS base_down,
			COALESCE(u.online_at,0) AS online_at, COALESCE(u.cycle,0) AS cycle
			FROM clients c LEFT JOIN client_usage u ON u.client_id = c.id
			WHERE c.id > ? ORDER BY c.id ASC LIMIT ?`, lastID, 1000).Scan(&rows).Error
		if err != nil {
			t.Fatalf("verify usage page after id %d: %v", lastID, err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			lastID = row.ClientId
			seen++
			if row.ClientId < 1 || int(row.ClientId) > n {
				t.Fatalf("unexpected client id %d (n=%d)", row.ClientId, n)
			}
			idx := int(row.ClientId) - 1
			wantName := fmt.Sprintf("cap-%06d", idx)
			if row.Name != wantName {
				t.Fatalf("client %d name = %q, want %q", row.ClientId, row.Name, wantName)
			}
			if row.TotalUp != expectedUp[idx] || row.TotalDown != expectedDown[idx] {
				t.Fatalf("client %d totals = %d/%d, want %d/%d", row.ClientId, row.TotalUp, row.TotalDown, expectedUp[idx], expectedDown[idx])
			}
			if row.BaseUp != 0 || row.BaseDown != 0 || row.Cycle != 0 {
				t.Fatalf("client %d base/cycle changed: base=%d/%d cycle=%d", row.ClientId, row.BaseUp, row.BaseDown, row.Cycle)
			}
			if row.TotalUp-row.BaseUp != row.TotalUp || row.TotalDown-row.BaseDown != row.TotalDown {
				t.Fatalf("client %d current period mismatch: %+v", row.ClientId, row)
			}
			if row.OnlineAt != expectedOnlineAt || row.OnlineAt <= 0 {
				t.Fatalf("client %d online_at = %d, want %d", row.ClientId, row.OnlineAt, expectedOnlineAt)
			}
			observedTotalUp += row.TotalUp
			observedTotalDown += row.TotalDown
			fmt.Fprintf(h, "%d:%s:%d:%d:%d:%d:%d:%d;", row.ClientId, row.Name, row.TotalUp, row.TotalDown, row.BaseUp, row.BaseDown, row.OnlineAt, row.Cycle)
		}
		if len(rows) < 1000 {
			break
		}
	}
	if seen != n {
		t.Fatalf("verified usage rows = %d, want %d", seen, n)
	}
	var usageCount, orphan int64
	if err := db.Model(&model.ClientUsage{}).Count(&usageCount).Error; err != nil {
		t.Fatal(err)
	}
	if usageCount != int64(n) {
		t.Fatalf("client_usage rows = %d, want %d", usageCount, n)
	}
	if err := db.Table("client_usage AS cu").Joins("LEFT JOIN clients AS c ON c.id = cu.client_id").Where("c.id IS NULL").Count(&orphan).Error; err != nil {
		t.Fatal(err)
	}
	if orphan != 0 {
		t.Fatalf("orphan client_usage rows = %d", orphan)
	}
	return capacityUsageObservation{
		Digest: hex.EncodeToString(h.Sum(nil)), ObservedRows: seen, UsageRows: usageCount, Orphans: orphan,
		ObservedTotalUp: observedTotalUp, ObservedTotalDown: observedTotalDown, Duration: time.Since(start),
	}
}

type capacityHistoryObservation struct {
	Duration         time.Duration
	RawRows          int64
	Buckets          int64
	RowsPerBucket    int64
	TotalTraffic     int64
	InboundUp        int64
	InboundDown      int64
	InboundDistinct  int
	UserUp           int64
	UserDown         int64
	UserDistinct     int
	OutboundUp       int64
	OutboundDown     int64
	OutboundDistinct int
}

func capacityVerifyHistory(t *testing.T, db *gorm.DB, backend string, n int, cycleBuckets []int64) capacityHistoryObservation {
	t.Helper()
	start := time.Now()
	bucketCycles := map[int64][]int{}
	for cycle, bucket := range cycleBuckets {
		bucketCycles[bucket] = append(bucketCycles[bucket], cycle)
	}
	bucketList := make([]int64, 0, len(bucketCycles))
	for bucket := range bucketCycles {
		bucketList = append(bucketList, bucket)
	}
	sort.Slice(bucketList, func(i, j int) bool { return bucketList[i] < bucketList[j] })
	// Expected inbound totals per bucket, computed from the same formula cycles
	// that actually sampled into that bucket.
	expectedInboundUp := make(map[int64]int64, len(bucketList))
	expectedInboundDown := make(map[int64]int64, len(bucketList))
	for _, bucket := range bucketList {
		for _, cycle := range bucketCycles[bucket] {
			for i := 0; i < n; i++ {
				expectedInboundUp[bucket] += capacityUp(i, cycle)
				expectedInboundDown[bucket] += capacityDown(i, cycle)
			}
		}
	}
	userMasks := make(map[int64][]uint8, len(bucketList))
	outboundMasks := make(map[int64][]uint8, len(bucketList))
	for _, bucket := range bucketList {
		userMasks[bucket] = make([]uint8, n)
		outboundMasks[bucket] = make([]uint8, n)
	}
	inboundMask := make(map[int64]uint8, len(bucketList))
	globalUserSeen := make([]bool, n)
	globalOutboundSeen := make([]bool, n)
	rowsByBucket := make(map[int64]int, len(bucketList))
	bucketUserUp := make(map[int64]int64, len(bucketList))
	bucketUserDown := make(map[int64]int64, len(bucketList))
	bucketOutUp := make(map[int64]int64, len(bucketList))
	bucketOutDown := make(map[int64]int64, len(bucketList))
	bucketInUp := make(map[int64]int64, len(bucketList))
	bucketInDown := make(map[int64]int64, len(bucketList))
	var rawRows int64
	rows, err := db.Raw(`SELECT date_time, resource, tag, direction, traffic
		FROM stats ORDER BY date_time ASC, resource ASC, direction ASC, tag ASC`).Rows()
	if err != nil {
		t.Fatalf("history stream: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var dateTime int64
		var resource, tag string
		var direction bool
		var traffic int64
		if err := rows.Scan(&dateTime, &resource, &tag, &direction, &traffic); err != nil {
			t.Fatalf("scan history row: %v", err)
		}
		cycles, ok := bucketCycles[dateTime]
		if !ok {
			t.Fatalf("unexpected history bucket %d not produced by real sampled cycles", dateTime)
		}
		rawRows++
		rowsByBucket[dateTime]++
		bit := uint8(1)
		if !direction {
			bit = 2
		}
		var expected int64
		switch resource {
		case "inbound":
			if tag != "cap-in" {
				t.Fatalf("bucket %d unexpected inbound tag %q", dateTime, tag)
			}
			if inboundMask[dateTime]&bit != 0 {
				t.Fatalf("bucket %d duplicate inbound direction for %s", dateTime, tag)
			}
			inboundMask[dateTime] |= bit
			if direction {
				expected = expectedInboundUp[dateTime]
				bucketInUp[dateTime] += traffic
			} else {
				expected = expectedInboundDown[dateTime]
				bucketInDown[dateTime] += traffic
			}
		case statsClientResource:
			clientID, parseErr := ParseStatsClientTag(tag)
			if parseErr != nil || clientID < 1 || clientID > uint64(n) {
				t.Fatalf("bucket %d unexpected client history tag %q: %v", dateTime, tag, parseErr)
			}
			idx := int(clientID - 1)
			if userMasks[dateTime][idx]&bit != 0 {
				t.Fatalf("bucket %d duplicate client direction tag=%s dir=%v", dateTime, tag, direction)
			}
			userMasks[dateTime][idx] |= bit
			for _, cycle := range cycles {
				if direction {
					expected += capacityUp(idx, cycle)
				} else {
					expected += capacityDown(idx, cycle)
				}
			}
			if direction {
				bucketUserUp[dateTime] += traffic
			} else {
				bucketUserDown[dateTime] += traffic
			}
		case "outbound":
			var idx int
			if _, err := fmt.Sscanf(tag, "cap-out-%06d", &idx); err != nil || idx < 0 || idx >= n || fmt.Sprintf("cap-out-%06d", idx) != tag {
				t.Fatalf("bucket %d unexpected outbound history tag %q", dateTime, tag)
			}
			if outboundMasks[dateTime][idx]&bit != 0 {
				t.Fatalf("bucket %d duplicate outbound direction tag=%s dir=%v", dateTime, tag, direction)
			}
			outboundMasks[dateTime][idx] |= bit
			for _, cycle := range cycles {
				if direction {
					expected += capacityUp(idx, cycle)
				} else {
					expected += capacityDown(idx, cycle)
				}
			}
			if direction {
				bucketOutUp[dateTime] += traffic
			} else {
				bucketOutDown[dateTime] += traffic
			}
		default:
			t.Fatalf("bucket %d unexpected history resource %q tag=%s", dateTime, resource, tag)
		}
		if traffic != expected {
			t.Fatalf("bucket %d resource=%s tag=%s dir=%v traffic=%d, want per-bucket expected %d (cycles=%v)",
				dateTime, resource, tag, direction, traffic, expected, cycles)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rowsPerBucket := int64(4*n + 2)
	var obs capacityHistoryObservation
	obs.RowsPerBucket = rowsPerBucket
	obs.RawRows = rawRows
	obs.Buckets = int64(len(bucketList))
	if rawRows != rowsPerBucket*int64(len(bucketList)) {
		t.Fatalf("raw stats rows=%d, want rowsPerBucket=%d * buckets=%d", rawRows, rowsPerBucket, len(bucketList))
	}
	for _, bucket := range bucketList {
		if inboundMask[bucket] != 3 || rowsByBucket[bucket] != int(rowsPerBucket) {
			t.Fatalf("bucket %d inbound mask=%d rows=%d want 3/%d cycles=%v", bucket, inboundMask[bucket], rowsByBucket[bucket], rowsPerBucket, bucketCycles[bucket])
		}
		if bucketInUp[bucket] != expectedInboundUp[bucket] || bucketInDown[bucket] != expectedInboundDown[bucket] {
			t.Fatalf("bucket %d inbound observed=%d/%d want=%d/%d", bucket, bucketInUp[bucket], bucketInDown[bucket], expectedInboundUp[bucket], expectedInboundDown[bucket])
		}
		for i := 0; i < n; i++ {
			if userMasks[bucket][i] != 3 {
				t.Fatalf("bucket %d user %d direction mask=%d", bucket, i, userMasks[bucket][i])
			}
			if outboundMasks[bucket][i] != 3 {
				t.Fatalf("bucket %d outbound %d direction mask=%d", bucket, i, outboundMasks[bucket][i])
			}
		}
		obs.TotalTraffic += bucketInUp[bucket] + bucketInDown[bucket] + bucketUserUp[bucket] + bucketUserDown[bucket] + bucketOutUp[bucket] + bucketOutDown[bucket]
		obs.InboundUp += bucketInUp[bucket]
		obs.InboundDown += bucketInDown[bucket]
		obs.UserUp += bucketUserUp[bucket]
		obs.UserDown += bucketUserDown[bucket]
		obs.OutboundUp += bucketOutUp[bucket]
		obs.OutboundDown += bucketOutDown[bucket]
		t.Logf("CAPACITY_HISTORY_BUCKET backend=%s bucket=%d cycles=%v rows=%d inbound_up=%d inbound_down=%d user_up=%d user_down=%d outbound_up=%d outbound_down=%d",
			backend, bucket, bucketCycles[bucket], rowsByBucket[bucket],
			bucketInUp[bucket], bucketInDown[bucket], bucketUserUp[bucket], bucketUserDown[bucket], bucketOutUp[bucket], bucketOutDown[bucket])
		for i, mask := range userMasks[bucket] {
			if mask == 3 && !globalUserSeen[i] {
				globalUserSeen[i] = true
				obs.UserDistinct++
			}
		}
		for i, mask := range outboundMasks[bucket] {
			if mask == 3 && !globalOutboundSeen[i] {
				globalOutboundSeen[i] = true
				obs.OutboundDistinct++
			}
		}
	}
	obs.InboundDistinct = 1
	if obs.UserDistinct != n || obs.OutboundDistinct != n {
		t.Fatalf("observed distinct user=%d outbound=%d want %d", obs.UserDistinct, obs.OutboundDistinct, n)
	}
	if obs.InboundUp != obs.UserUp || obs.UserUp != obs.OutboundUp ||
		obs.InboundDown != obs.UserDown || obs.UserDown != obs.OutboundDown {
		t.Fatalf("resource direction totals differ: inbound=%d/%d user=%d/%d outbound=%d/%d",
			obs.InboundUp, obs.InboundDown, obs.UserUp, obs.UserDown, obs.OutboundUp, obs.OutboundDown)
	}
	if obs.TotalTraffic != 3*(obs.UserUp+obs.UserDown) {
		t.Fatalf("observed total history traffic=%d, want 3*(user up+down)=%d", obs.TotalTraffic, 3*(obs.UserUp+obs.UserDown))
	}
	obs.Duration = time.Since(start)
	t.Logf("CAPACITY_HISTORY backend=%s rows_per_bucket=%d raw_rows=%d buckets=%d traffic_total=%d inbound_up=%d inbound_down=%d inbound_distinct=%d user_up=%d user_down=%d user_distinct=%d outbound_up=%d outbound_down=%d outbound_distinct=%d verify_ms=%.2f",
		backend, obs.RowsPerBucket, obs.RawRows, obs.Buckets, obs.TotalTraffic,
		obs.InboundUp, obs.InboundDown, obs.InboundDistinct,
		obs.UserUp, obs.UserDown, obs.UserDistinct,
		obs.OutboundUp, obs.OutboundDown, obs.OutboundDistinct,
		float64(obs.Duration)/float64(time.Millisecond))
	return obs
}

func capacityValidateSpoolDiagnostic(t *testing.T, acc *TrafficAccounting) time.Duration {
	t.Helper()
	start := time.Now()
	unlock, err := acc.lockOp()
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := acc.spool.loadLedger()
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	entries, err := acc.spool.loadEntriesWithLedger(ledger)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("diagnostic spool validation entries=%d want 1", len(entries))
	}
	return time.Since(start)
}

func capacityPostgresLockWaitSample(t *testing.T, db *gorm.DB, backend string) int64 {
	t.Helper()
	if backend != "postgres" {
		return -1
	}
	var waiting int64
	if err := db.Raw(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'`).Scan(&waiting).Error; err != nil {
		t.Fatal(err)
	}
	return waiting
}

func TestTrafficAccountingCapacitySustainedSmall(t *testing.T) {
	t.Setenv("SUI_TRAFFIC_CAPACITY_BACKEND", "sqlite")
	// Exercise the complete 102-cycle sequence on one database with three clients.
	runTrafficAccountingCapacity(t, 3, capacityDefaultActiveCycles, 120*time.Second, false, true)
}

func TestTrafficAccountingCapacityLatencyStats(t *testing.T) {
	if got := capacitySummarizeLatencies(nil); got != (capacityLatencyStats{}) {
		t.Fatalf("empty group: %+v", got)
	}
	// Reverse chronological values exercise sorting without changing raw sample order.
	samples := make([]capacityCycleTiming, 100)
	for i := range samples {
		samples[i] = capacityCycleTiming{cycle: i, total: time.Duration(100-i) * 100 * time.Millisecond}
	}
	samples[0].total += time.Nanosecond
	want := capacityLatencyStats{
		P50: 5 * time.Second, P95: 9500 * time.Millisecond, P99: 9900 * time.Millisecond,
		Max: 10*time.Second + time.Nanosecond, Over5s: 50, Over10s: 1,
	}
	if got := capacitySummarizeLatencies(samples); got != want || samples[0].total != want.Max {
		t.Fatalf("100 samples: got %+v want %+v, first raw sample %s", got, want, samples[0].total)
	}
	samples[0].total = 10 * time.Second
	if got := capacitySummarizeLatencies(samples[:3]); got.P50 != want.P99 || got.P95 != samples[0].total || got.P99 != samples[0].total || got.Over10s != 0 {
		t.Fatalf("three samples at threshold: %+v", got)
	}
}

// For a scheduled sustained run, select one backend and allow time for all
// 102 cycles, database setup and full verification (for example, -timeout=45m).
// This synchronous fixture has no 10-second scheduler or cadence guarantees.
func TestTrafficAccountingCapacityGated(t *testing.T) {
	rawN := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_N"))
	if rawN == "" {
		t.Skip("SUI_TRAFFIC_CAPACITY_N not set; gated 06B full-chain capacity test not run")
	}
	n, err := strconv.Atoi(rawN)
	if err != nil || (n != 1000 && n != capacitySustainedN && n != 50000 && n != 100000) {
		t.Fatalf("unsupported SUI_TRAFFIC_CAPACITY_N=%q (allowed 1000, 30000, 50000, 100000)", rawN)
	}
	sustained := false
	if raw := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_SUSTAINED")); raw != "" {
		switch raw {
		case "1", "true":
			sustained = true
		case "0", "false":
			sustained = false
		default:
			t.Fatalf("unsupported SUI_TRAFFIC_CAPACITY_SUSTAINED=%q (want 0/1)", raw)
		}
	}
	if sustained && n != capacitySustainedN {
		t.Fatalf("SUI_TRAFFIC_CAPACITY_SUSTAINED=1 requires SUI_TRAFFIC_CAPACITY_N=%d, got %d", capacitySustainedN, n)
	}
	activeCycles := capacityDefaultActiveCycles
	if raw := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_ACTIVE_CYCLES")); raw != "" {
		if sustained {
			t.Fatalf("SUI_TRAFFIC_CAPACITY_ACTIVE_CYCLES=%q conflicts with SUI_TRAFFIC_CAPACITY_SUSTAINED=1 (fixed 1 first-write + 1 fault + %d healthy samples)", raw, capacitySustainedHealthySamples)
		}
		activeCycles, err = strconv.Atoi(raw)
		if err != nil || activeCycles < 3 || activeCycles > 5 {
			t.Fatalf("unsupported SUI_TRAFFIC_CAPACITY_ACTIVE_CYCLES=%q (allowed 3..5)", raw)
		}
	}
	maxCycleMS := capacityDefaultMaxCycleMS
	if raw := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_MAX_CYCLE_MS")); raw != "" {
		maxCycleMS, err = strconv.Atoi(raw)
		if err != nil || maxCycleMS <= 0 || maxCycleMS > 300000 {
			t.Fatalf("unsupported SUI_TRAFFIC_CAPACITY_MAX_CYCLE_MS=%q", raw)
		}
	}
	diagnostic := false
	if raw := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_DIAGNOSTIC")); raw != "" {
		switch raw {
		case "1", "true":
			diagnostic = true
		case "0", "false":
			diagnostic = false
		default:
			t.Fatalf("unsupported SUI_TRAFFIC_CAPACITY_DIAGNOSTIC=%q (want 0/1)", raw)
		}
	}
	runTrafficAccountingCapacity(t, n, activeCycles, time.Duration(maxCycleMS)*time.Millisecond, diagnostic, sustained)
}

func runTrafficAccountingCapacity(t *testing.T, n, activeCycles int, maxCycleDuration time.Duration, diagnostic, sustained bool) {
	t.Helper()
	loggingMode := "production_discard"
	if diagnostic {
		loggingMode = "diagnostic_profiled"
	}
	if sustained {
		activeCycles = 1 + capacitySustainedHealthySamples // fault cycle + healthy samples
	}
	totalCycles := 1 + activeCycles // first-write warmup + active cycles (fault + healthy)
	const faultCycle = 1

	capacityBackend(t, func(t *testing.T, backend string) {
		if n > capacityMaxN {
			t.Fatalf("capacity N=%d exceeds safety limit %d", n, capacityMaxN)
		}
		if sustained {
			t.Logf("CAPACITY_MODE backend=%s n=%d mode=sustained scheduling=offline_closed_loop real_10s_scheduler=false logging_mode=%s total_cycles=%d healthy_samples=%d max_cycle=%s", backend, n, loggingMode, totalCycles, capacitySustainedHealthySamples, maxCycleDuration)
			if deadline, ok := t.Deadline(); ok {
				t.Logf("CAPACITY_TEST_BUDGET backend=%s n=%d remaining=%s", backend, n, time.Until(deadline))
			}
		}
		db := setupTrafficAccountingDB(t)
		// Production uses logger.Discard when debug is off; never render SQL
		// parameters during timed Sample/Settle in either mode.
		db.Logger = gormlogger.Discard

		// ---- isolated schema + seed data (timed separately from cycles)
		seedStart := time.Now()
		clients := make([]model.Client, n)
		for i := range clients {
			clients[i] = model.Client{Id: uint(i + 1), Name: fmt.Sprintf("cap-%06d", i), Enable: true}
		}
		if err := db.CreateInBatches(&clients, 1000).Error; err != nil {
			t.Fatalf("seed clients n=%d: %v", n, err)
		}
		usageRows := make([]model.ClientUsage, n)
		for i := range usageRows {
			usageRows[i] = model.ClientUsage{ClientId: uint(i + 1)}
		}
		if err := db.CreateInBatches(&usageRows, 1000).Error; err != nil {
			t.Fatalf("seed client_usage n=%d: %v", n, err)
		}
		seedDur := time.Since(seedStart)
		clients = nil
		usageRows = nil

		names := make([]string, n)
		outboundTags := make([]string, n)
		for i := 0; i < n; i++ {
			names[i] = fmt.Sprintf("cap-%06d", i)
			outboundTags[i] = fmt.Sprintf("cap-out-%06d", i)
		}
		expectedUp := make([]int64, n)
		expectedDown := make([]int64, n)
		var expectedGrandUp, expectedGrandDown int64
		var expectedOnlineAt int64
		tracker := core.NewSessionTracker()
		acc, err := NewTrafficAccounting(trafficSpoolTestDir(t))
		if err != nil {
			t.Fatal(err)
		}
		opts := TrafficAccountingSampleOptions{EnableTraffic: true, BucketSeconds: 60}
		source := M.ParseSocksaddr("10.0.0.1:1234")
		destination := M.ParseSocksaddr("example.com:443")
		readBuf := make([]byte, 32*1024)
		writeBuf := make([]byte, 32*1024)
		for i := range writeBuf {
			writeBuf[i] = 'd'
		}

		var profiler *capacitySQLProfiler
		if diagnostic {
			profiler = newCapacitySQLProfiler()
			prevPool := db.ConnPool
			prevStmtPool := db.Statement.ConnPool
			wrapped := &capacityProfiledPool{inner: prevPool, p: profiler}
			db.ConnPool = wrapped
			db.Statement.ConnPool = wrapped
			t.Cleanup(func() {
				db.ConnPool = prevPool
				db.Statement.ConnPool = prevStmtPool
			})
		}

		walBefore := trafficWALLSN(t, db, backend)
		dbBytesBefore := capacityDBBytes(t, db, backend)
		maxrssBefore, cpuUserBefore, cpuSysBefore := capacityResourceUsage()
		var totalInject, totalVerify, totalDiagnostic time.Duration
		var maxSample, maxSettle, maxCycle, maxSuccessCycle, maxFailedSettle time.Duration
		var maxHealthyMaxSuccessCycle time.Duration
		var warmupSuccessCycle, faultSuccessCycle, faultTotalCycle time.Duration
		var maxHistoryRows, maxChunks int
		var maxEntryBytes, minEntryMargin int64
		var pendingDepthPeak int
		var firstWriteCycles, sameBucketCycles, crossBucketCycles int
		var previousBatchID, firstBatchID, lastConfirmedBatchID uint64
		var faultDiffZero, faultRecoveryVerified bool
		var faultBeforeUsage, faultAfterUsage capacityUsageObservation
		var ackObservedCycles int
		var duplicateAckRejectedAll = true
		var observedUsageRowsFinal, observedOrphansFinal int64
		var observedGrandUpFinal, observedGrandDownFinal int64
		var observedTotalUnassigned int
		var lockWaitSamples []int64
		var prevBucket int64 = -1
		var prevObservedGrandUp, prevObservedGrandDown int64
		cycleBuckets := make([]int64, 0, totalCycles)
		var allTimings, crossBucketTimings []capacityCycleTiming
		bucketExpectedTraffic := map[int64]int64{}
		// Diagnostic aggregates for per-stage and per-bucket-write-kind timing.
		type diagAgg struct {
			Count int
			Total time.Duration
			Max   time.Duration
		}
		historyByKind := map[string]diagAgg{}
		var diagSampleSQLMax, diagSettleSQLMax, diagFailedSQLMax int
		var diagUsageMs, diagCheckpointMs, diagCommitMs, diagAckMs, diagSpoolValidateMs, diagSampleSQLMs, diagFailedSQLMs time.Duration
		diagTxs := map[string]int{}
		addDiag := func(kind string, d time.Duration) {
			a := historyByKind[kind]
			a.Count++
			a.Total += d
			if d > a.Max {
				a.Max = d
			}
			historyByKind[kind] = a
		}
		catSum := func(p capacitySQLProfile, cats ...string) time.Duration {
			var total time.Duration
			for _, cat := range cats {
				total += time.Duration(p.CategoryMs[cat] * float64(time.Millisecond))
			}
			return total
		}

		prevApplyHook := trafficAccountingAfterApplyHook
		prevCommitHook := trafficAccountingAfterCommitHook
		prevAckHook := trafficAccountingBeforeACKHook
		t.Cleanup(func() {
			trafficAccountingAfterApplyHook = prevApplyHook
			trafficAccountingAfterCommitHook = prevCommitHook
			trafficAccountingBeforeACKHook = prevAckHook
		})
		trafficAccountingAfterApplyHook = nil
		trafficAccountingAfterCommitHook = nil
		trafficAccountingBeforeACKHook = nil

		for cycle := 0; cycle < totalCycles; cycle++ {
			warmup := cycle == 0
			isFaultCycle := cycle == faultCycle
			phaseClass := "active_healthy"
			if warmup {
				phaseClass = "warmup_first_write"
			} else if isFaultCycle {
				phaseClass = "active_fault_replay"
			}
			// ---- inject real tracker traffic via pure in-memory net.Conn
			injectStart := time.Now()
			var cycleUp, cycleDown int64
			for i := 0; i < n; i++ {
				capacityInjectTraffic(t, tracker, i, cycle, names[i], outboundTags[i], readBuf, writeBuf, source, destination)
				cycleUp += capacityUp(i, cycle)
				cycleDown += capacityDown(i, cycle)
			}
			injectDur := time.Since(injectStart)
			totalInject += injectDur

			if diagnostic {
				profiler.reset()
			}
			walCycleStart := trafficWALLSN(t, db, backend)
			// ---- production Sample: tracker ReadTrafficBatch + cycle SQL + serialization + spool fsync
			sampleStart := time.Now()
			sampleRes, err := acc.Sample(tracker, db, opts)
			sampleDur := time.Since(sampleStart)
			var sampleProf capacitySQLProfile
			if diagnostic {
				sampleProf = profiler.snapshot()
			}
			if err != nil {
				t.Fatalf("stage=Sample backend=%s n=%d cycle=%d: %v", backend, n, cycle, err)
			}
			if !sampleRes.Persisted || sampleRes.ReusedExisting || sampleRes.AlreadyCommitted {
				t.Fatalf("stage=Sample backend=%s n=%d cycle=%d unexpected result=%+v", backend, n, cycle, sampleRes)
			}
			pending, ok := tracker.PendingTrafficBatch()
			if !ok || pending.ID != sampleRes.BatchID || pending.Instance != sampleRes.Instance {
				t.Fatalf("stage=Sample backend=%s n=%d cycle=%d pending mismatch: pending=%+v ok=%v res=%+v", backend, n, cycle, pending, ok, sampleRes)
			}
			if cycle == 0 {
				firstBatchID = pending.ID
			}
			if previousBatchID != 0 && pending.ID != previousBatchID+1 {
				t.Fatalf("stage=Sample backend=%s n=%d cycle=%d batch id %d not contiguous after %d", backend, n, cycle, pending.ID, previousBatchID)
			}
			pendingCount, pendingTotal, largestEntry := capacityPendingFiles(t, acc.spool.pendingDir)
			if pendingCount != 1 {
				t.Fatalf("stage=Sample backend=%s n=%d cycle=%d pending files=%d want 1", backend, n, cycle, pendingCount)
			}
			margin := TrafficAccountingMaxEntryBytes - largestEntry
			if margin < 0 {
				t.Fatalf("stage=Sample backend=%s n=%d cycle=%d entry bytes %d exceed 32MiB limit %d", backend, n, cycle, largestEntry, TrafficAccountingMaxEntryBytes)
			}
			if pendingCount > pendingDepthPeak {
				pendingDepthPeak = pendingCount
			}
			if largestEntry > maxEntryBytes {
				maxEntryBytes = largestEntry
			}
			if minEntryMargin == 0 || margin < minEntryMargin {
				minEntryMargin = margin
			}
			_ = pendingTotal

			// Actual sample time bucket and write-kind classification.
			sampledSec := pending.SampledAt / 1000
			bucketStart := sampledSec - sampledSec%opts.BucketSeconds
			var bucketRowsBefore int64
			if err := db.Model(&model.Stats{}).Where("date_time = ?", bucketStart).Count(&bucketRowsBefore).Error; err != nil {
				t.Fatal(err)
			}
			var writeKind string
			switch {
			case cycle == 0:
				if bucketRowsBefore != 0 {
					t.Fatalf("first cycle bucket %d already had %d history rows", bucketStart, bucketRowsBefore)
				}
				writeKind = "first_write"
				firstWriteCycles++
			case bucketStart == prevBucket:
				if bucketRowsBefore == 0 {
					t.Fatalf("same-bucket cycle %d bucket %d has no prior rows", cycle, bucketStart)
				}
				writeKind = "same_bucket_update"
				sameBucketCycles++
			case bucketStart > prevBucket:
				if bucketRowsBefore != 0 {
					t.Fatalf("cross-bucket cycle %d new bucket %d unexpectedly has %d rows", cycle, bucketStart, bucketRowsBefore)
				}
				writeKind = "cross_bucket_insert"
				crossBucketCycles++
			default:
				t.Fatalf("sample bucket moved backwards: cycle=%d bucket=%d prev=%d", cycle, bucketStart, prevBucket)
			}
			prevBucket = bucketStart
			cycleBuckets = append(cycleBuckets, bucketStart)
			bucketExpectedTraffic[bucketStart] += 3 * (cycleUp + cycleDown)

			var spoolValidateDur time.Duration
			if diagnostic {
				spoolValidateDur = capacityValidateSpoolDiagnostic(t, acc)
				totalDiagnostic += spoolValidateDur
			}

			// ---- Settle (healthy or intentionally failed once + replay)
			var settleDur time.Duration
			var results []TrafficAccountingSettlementResult
			var failedDur, lostAckDur time.Duration
			var failedProf, settleProf capacitySQLProfile
			var ackDur time.Duration
			var digestBeforeFailure, digestAfterFailure string
			loseACK := sustained && isFaultCycle
			if isFaultCycle {
				faultBeforeUsage = capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
				totalVerify += faultBeforeUsage.Duration
				digestBeforeFailure = faultBeforeUsage.Digest
				trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error {
					return errors.New("injected capacity pre-commit failure")
				}
				if diagnostic {
					profiler.reset()
				}
				failStart := time.Now()
				_, failErr := acc.Settle(tracker, db)
				failedDur = time.Since(failStart)
				if diagnostic {
					failedProf = profiler.snapshot()
				}
				trafficAccountingAfterApplyHook = prevApplyHook
				if failErr == nil || !strings.Contains(failErr.Error(), "injected capacity pre-commit failure") {
					t.Fatalf("stage=Settle-fault backend=%s n=%d cycle=%d err=%v", backend, n, cycle, failErr)
				}
				if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID {
					t.Fatalf("stage=Settle-fault backend=%s n=%d cycle=%d cleared/changed pending: %+v ok=%v", backend, n, cycle, p, ok)
				}
				if count, _, _ := capacityPendingFiles(t, acc.spool.pendingDir); count != 1 {
					t.Fatalf("stage=Settle-fault backend=%s n=%d cycle=%d pending files=%d want 1", backend, n, cycle, count)
				}
				cpAfterFail, err := database.LoadTrafficCheckpoint(db, pending.Instance, false)
				if err != nil || cpAfterFail.LastBatchID != lastConfirmedBatchID {
					t.Fatalf("stage=Settle-fault backend=%s n=%d cycle=%d checkpoint moved on pre-commit rollback: %+v err=%v", backend, n, cycle, cpAfterFail, err)
				}
				faultAfterUsage = capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
				totalVerify += faultAfterUsage.Duration
				digestAfterFailure = faultAfterUsage.Digest
				faultDiffZero = digestBeforeFailure == digestAfterFailure &&
					faultBeforeUsage.ObservedRows == faultAfterUsage.ObservedRows &&
					faultBeforeUsage.UsageRows == faultAfterUsage.UsageRows &&
					faultBeforeUsage.Orphans == faultAfterUsage.Orphans &&
					faultBeforeUsage.ObservedTotalUp == faultAfterUsage.ObservedTotalUp &&
					faultBeforeUsage.ObservedTotalDown == faultAfterUsage.ObservedTotalDown
				if !faultDiffZero {
					t.Fatalf("stage=Settle-fault backend=%s n=%d cycle=%d per-client usage changed across pre-commit failure: before=%+v after=%+v", backend, n, cycle, faultBeforeUsage, faultAfterUsage)
				}
				if failedDur > maxFailedSettle {
					maxFailedSettle = failedDur
				}
			}

			if loseACK {
				// Commit the replay of the rolled-back batch, then lose its ACK.
				lostACK := errors.New("injected capacity post-commit ACK loss")
				trafficAccountingAfterCommitHook = func(*trafficSpoolEntry) error { return lostACK }
				if diagnostic {
					profiler.reset()
				}
				start := time.Now()
				_, lossErr := acc.Settle(tracker, db)
				lostAckDur = time.Since(start)
				trafficAccountingAfterCommitHook = nil
				if !errors.Is(lossErr, lostACK) {
					t.Fatalf("stage=Settle-lost-ACK backend=%s cycle=%d err=%v", backend, cycle, lossErr)
				}
				if p, ok := tracker.PendingTrafficBatch(); !ok || p.ID != pending.ID || p.Instance != pending.Instance {
					t.Fatalf("stage=Settle-lost-ACK backend=%s cycle=%d pending changed", backend, cycle)
				}
				if count, _, _ := capacityPendingFiles(t, acc.spool.pendingDir); count != 1 {
					t.Fatalf("stage=Settle-lost-ACK backend=%s cycle=%d pending files=%d want 1", backend, cycle, count)
				}
				cp, err := database.LoadTrafficCheckpoint(db, pending.Instance, false)
				if err != nil || !cp.Exists || cp.LastBatchID != pending.ID || cp.LastDigest != sampleRes.Digest {
					t.Fatalf("stage=Settle-lost-ACK backend=%s cycle=%d checkpoint=%+v err=%v", backend, cycle, cp, err)
				}
			}

			if diagnostic {
				if !loseACK {
					profiler.reset()
				}
				var ackStart time.Time
				trafficAccountingBeforeACKHook = func(*trafficSpoolEntry) error {
					ackStart = time.Now()
					return nil
				}
				settleStart := time.Now()
				results, err = acc.Settle(tracker, db)
				settleDur = time.Since(settleStart)
				trafficAccountingBeforeACKHook = prevAckHook
				settleProf = profiler.snapshot()
				if !ackStart.IsZero() {
					ackDur = time.Since(ackStart)
				}
			} else {
				settleStart := time.Now()
				results, err = acc.Settle(tracker, db)
				settleDur = time.Since(settleStart)
			}
			if err != nil {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d fault=%v: %v", backend, n, cycle, isFaultCycle, err)
			}
			if len(results) != 1 || results[0].AlreadyCommitted != loseACK || !results[0].ACKed || !results[0].RemovedEntry ||
				results[0].BatchID != pending.ID || results[0].BatchDigest != sampleRes.Digest {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d results=%+v", backend, n, cycle, results)
			}
			usageRes := results[0].Usage
			var duplicateAckRejected bool
			if _, pendingLeft := tracker.PendingTrafficBatch(); pendingLeft {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d pending still present after ACK", backend, n, cycle)
			}
			if tracker.AckTrafficBatch(pending.ID) {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d duplicate ACK of batch %d succeeded", backend, n, cycle, pending.ID)
			}
			duplicateAckRejected = true
			ackObserved := results[0].ACKed && duplicateAckRejected
			if ackObserved {
				ackObservedCycles++
			} else {
				duplicateAckRejectedAll = false
			}
			pendingAfter, _, _ := capacityPendingFiles(t, acc.spool.pendingDir)
			if pendingAfter != 0 {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d pending spool files=%d after settle", backend, n, cycle, pendingAfter)
			}
			wantChunks := (n + database.UsageBatchChunk - 1) / database.UsageBatchChunk
			wantHistoryRows := 4*n + 2
			if loseACK {
				if usageRes != (database.UsageBatchResult{}) || results[0].HistoryRows != 0 {
					t.Fatalf("stage=Settle-ACK-replay backend=%s n=%d cycle=%d reapplied accounting: %+v", backend, n, cycle, results[0])
				}
			} else {
				if usageRes.AssignedUp != cycleUp || usageRes.AssignedDown != cycleDown || usageRes.ChangedClients != n || usageRes.UnassignedClients != 0 || usageRes.MergedClients != n || usageRes.Chunks != wantChunks {
					t.Fatalf("stage=Settle backend=%s n=%d cycle=%d usage classification=%+v want chunks=%d up/down=%d/%d", backend, n, cycle, usageRes, wantChunks, cycleUp, cycleDown)
				}
				if results[0].HistoryRows != wantHistoryRows {
					t.Fatalf("stage=Settle backend=%s n=%d cycle=%d history rows=%d want %d", backend, n, cycle, results[0].HistoryRows, wantHistoryRows)
				}
			}
			observedTotalUnassigned += usageRes.UnassignedClients
			cp, err := database.LoadTrafficCheckpoint(db, pending.Instance, false)
			if err != nil || !cp.Exists || cp.LastBatchID != pending.ID || cp.LastDigest != sampleRes.Digest {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d checkpoint=%+v err=%v want id=%d digest=%s", backend, n, cycle, cp, err, pending.ID, sampleRes.Digest)
			}
			var cpRows int64
			if err := db.Model(&model.TrafficCheckpoint{}).Where("instance = ?", pending.Instance).Count(&cpRows).Error; err != nil {
				t.Fatal(err)
			}
			if cpRows != 1 {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d checkpoint rows=%d want 1", backend, n, cycle, cpRows)
			}
			previousBatchID = pending.ID
			lastConfirmedBatchID = pending.ID
			expectedOnlineAt = sampledSec
			for i := 0; i < n; i++ {
				expectedUp[i] += capacityUp(i, cycle)
				expectedDown[i] += capacityDown(i, cycle)
			}
			expectedGrandUp += cycleUp
			expectedGrandDown += cycleDown

			// Per-cycle verification observations (timed as verification, not settle).
			verifyStart := time.Now()
			var aggUsage struct {
				TotalUp   int64 `gorm:"column:total_up"`
				TotalDown int64 `gorm:"column:total_down"`
				Rows      int64 `gorm:"column:rows"`
			}
			if err := db.Raw(`SELECT COALESCE(SUM(total_up),0) AS total_up, COALESCE(SUM(total_down),0) AS total_down, COUNT(*) AS rows FROM client_usage`).Scan(&aggUsage).Error; err != nil {
				t.Fatal(err)
			}
			if aggUsage.Rows != int64(n) || aggUsage.TotalUp != expectedGrandUp || aggUsage.TotalDown != expectedGrandDown {
				t.Fatalf("stage=Verify backend=%s n=%d cycle=%d observed usage rows=%d totals=%d/%d want rows=%d totals=%d/%d", backend, n, cycle, aggUsage.Rows, aggUsage.TotalUp, aggUsage.TotalDown, n, expectedGrandUp, expectedGrandDown)
			}
			observedCycleUp := aggUsage.TotalUp - prevObservedGrandUp
			observedCycleDown := aggUsage.TotalDown - prevObservedGrandDown
			if observedCycleUp != cycleUp || observedCycleDown != cycleDown {
				t.Fatalf("stage=Verify backend=%s n=%d cycle=%d observed cycle delta=%d/%d want %d/%d", backend, n, cycle, observedCycleUp, observedCycleDown, cycleUp, cycleDown)
			}
			var observedBucketTraffic int64
			if err := db.Raw(`SELECT COALESCE(SUM(traffic),0) FROM stats WHERE date_time = ?`, bucketStart).Scan(&observedBucketTraffic).Error; err != nil {
				t.Fatal(err)
			}
			if observedBucketTraffic != bucketExpectedTraffic[bucketStart] {
				t.Fatalf("stage=Verify backend=%s n=%d cycle=%d bucket %d observed traffic=%d want %d", backend, n, cycle, bucketStart, observedBucketTraffic, bucketExpectedTraffic[bucketStart])
			}
			prevObservedGrandUp = aggUsage.TotalUp
			prevObservedGrandDown = aggUsage.TotalDown
			if isFaultCycle {
				var recovered capacityUsageObservation
				recovered = capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
				totalVerify += recovered.Duration
				if recovered.Digest == digestBeforeFailure {
					t.Fatalf("stage=Settle-recovery backend=%s n=%d cycle=%d usage digest unchanged after recovery", backend, n, cycle)
				}
				faultRecoveryVerified = true
				_ = recovered
			}
			verifyDur := time.Since(verifyStart)
			totalVerify += verifyDur
			lastCycleWAL := trafficWALLSN(t, db, backend) - walCycleStart
			if w := capacityPostgresLockWaitSample(t, db, backend); w >= 0 {
				lockWaitSamples = append(lockWaitSamples, w)
			}

			successCycle := sampleDur + settleDur + lostAckDur
			combined := successCycle + failedDur
			if sustained {
				timing := capacityCycleTiming{cycle: cycle, total: combined}
				allTimings = append(allTimings, timing)
				if writeKind == "cross_bucket_insert" {
					crossBucketTimings = append(crossBucketTimings, timing)
				}
			}
			if loseACK {
				t.Logf("CAPACITY_ACK_LOSS backend=%s n=%d cycle=%d committed_attempt=%s ack_replay=%s already_committed=true", backend, n, cycle, lostAckDur, settleDur)
			}
			if sampleDur > maxSample {
				maxSample = sampleDur
			}
			if settleDur > maxSettle {
				maxSettle = settleDur
			}
			if successCycle > maxSuccessCycle {
				maxSuccessCycle = successCycle
			}
			if combined > maxCycle {
				maxCycle = combined
			}
			if warmup {
				warmupSuccessCycle = successCycle
			} else if isFaultCycle {
				faultSuccessCycle = successCycle
				faultTotalCycle = combined
			} else if successCycle > maxHealthyMaxSuccessCycle {
				maxHealthyMaxSuccessCycle = successCycle
			}
			if results[0].HistoryRows > maxHistoryRows {
				maxHistoryRows = results[0].HistoryRows
			}
			if usageRes.Chunks > maxChunks {
				maxChunks = usageRes.Chunks
			}

			t.Logf("CAPACITY_CYCLE backend=%s n=%d cycle=%d phase=%s inject_ms=%.2f sample_ms=%.2f settle_ms=%.2f success_cycle_ms=%.2f total_cycle_ms=%.2f entry_bytes=%d entry_margin=%d pending_before=%d pending_after=%d bucket=%d write_kind=%s bucket_rows_before=%d expected_cycle_up=%d expected_cycle_down=%d observed_total_up=%d observed_total_down=%d observed_cycle_up=%d observed_cycle_down=%d observed_usage_rows=%d expected_bucket_traffic=%d observed_bucket_traffic=%d batch_id=%d first_batch_id=%d first_big_id_ok=%v checkpoint_last=%d ack_observed=%v duplicate_ack_rejected=%v failed_settle_ms=%.2f history_rows=%d chunks=%d wal_delta_cycle=%d",
				backend, n, cycle, phaseClass, float64(injectDur)/float64(time.Millisecond),
				float64(sampleDur)/float64(time.Millisecond), float64(settleDur)/float64(time.Millisecond), float64(successCycle)/float64(time.Millisecond), float64(combined)/float64(time.Millisecond),
				largestEntry, margin, pendingCount, pendingAfter, bucketStart, writeKind, bucketRowsBefore,
				cycleUp, cycleDown, aggUsage.TotalUp, aggUsage.TotalDown, observedCycleUp, observedCycleDown, aggUsage.Rows,
				bucketExpectedTraffic[bucketStart], observedBucketTraffic, pending.ID, firstBatchID, firstBatchID > 1<<60, cp.LastBatchID,
				ackObserved, duplicateAckRejected, float64(failedDur)/float64(time.Millisecond), results[0].HistoryRows, usageRes.Chunks, lastCycleWAL)

			if diagnostic {
				usageMs := catSum(settleProf, "usage_update", "usage_select", "usage_insert", "clients_read_lock")
				historyMs := catSum(settleProf, "history_upsert", "history_other")
				checkpointMs := catSum(settleProf, "checkpoint")
				commitMs := catSum(settleProf, "tx_commit")
				beginMs := catSum(settleProf, "tx_begin", "tx_rollback")
				allMs := time.Duration(0)
				for _, v := range settleProf.CategoryMs {
					allMs += time.Duration(v * float64(time.Millisecond))
				}
				otherMs := allMs - usageMs - historyMs - checkpointMs - commitMs - beginMs
				if otherMs < 0 {
					otherMs = 0
				}
				sampleAllMs := time.Duration(0)
				for _, v := range sampleProf.CategoryMs {
					sampleAllMs += time.Duration(v * float64(time.Millisecond))
				}
				failedAllMs := time.Duration(0)
				for _, v := range failedProf.CategoryMs {
					failedAllMs += time.Duration(v * float64(time.Millisecond))
				}
				if sampleProf.SQLCount > diagSampleSQLMax {
					diagSampleSQLMax = sampleProf.SQLCount
				}
				if settleProf.SQLCount > diagSettleSQLMax {
					diagSettleSQLMax = settleProf.SQLCount
				}
				if failedProf.SQLCount > diagFailedSQLMax {
					diagFailedSQLMax = failedProf.SQLCount
				}
				diagUsageMs += usageMs
				diagCheckpointMs += checkpointMs
				diagCommitMs += commitMs
				diagAckMs += ackDur
				diagSpoolValidateMs += spoolValidateDur
				diagSampleSQLMs += sampleAllMs
				diagFailedSQLMs += failedAllMs
				addDiag(writeKind, historyMs)
				diagTxs["sample_begin"] += sampleProf.Begin
				diagTxs["sample_commit"] += sampleProf.Commit
				diagTxs["sample_rollback"] += sampleProf.Rollback
				diagTxs["settle_begin"] += settleProf.Begin
				diagTxs["settle_commit"] += settleProf.Commit
				diagTxs["settle_rollback"] += settleProf.Rollback
				diagTxs["failed_begin"] += failedProf.Begin
				diagTxs["failed_commit"] += failedProf.Commit
				diagTxs["failed_rollback"] += failedProf.Rollback
				t.Logf("CAPACITY_DIAGNOSTIC_CYCLE backend=%s n=%d cycle=%d phase=%s write_kind=%s sample_sql=%d settle_sql=%d failed_sql=%d sample_tx_begin=%d sample_tx_commit=%d sample_tx_rollback=%d settle_tx_begin=%d settle_tx_commit=%d settle_tx_rollback=%d failed_tx_begin=%d failed_tx_commit=%d failed_tx_rollback=%d sample_sql_ms=%.2f settle_sql_ms=%.2f failed_sql_ms=%.2f usage_sql_ms=%.2f history_upsert_ms=%.2f checkpoint_sql_ms=%.2f commit_ms=%.2f begin_rollback_ms=%.2f other_sql_ms=%.2f ack_ms=%.2f spool_validate_ms=%.2f",
					backend, n, cycle, phaseClass, writeKind,
					sampleProf.SQLCount, settleProf.SQLCount, failedProf.SQLCount,
					sampleProf.Begin, sampleProf.Commit, sampleProf.Rollback,
					settleProf.Begin, settleProf.Commit, settleProf.Rollback,
					failedProf.Begin, failedProf.Commit, failedProf.Rollback,
					float64(sampleAllMs)/float64(time.Millisecond), float64(allMs)/float64(time.Millisecond), float64(failedAllMs)/float64(time.Millisecond),
					float64(usageMs)/float64(time.Millisecond), float64(historyMs)/float64(time.Millisecond), float64(checkpointMs)/float64(time.Millisecond),
					float64(commitMs)/float64(time.Millisecond), float64(beginMs)/float64(time.Millisecond), float64(otherMs)/float64(time.Millisecond),
					float64(ackDur)/float64(time.Millisecond), float64(spoolValidateDur)/float64(time.Millisecond))
			}
			if combined > maxCycleDuration {
				t.Fatalf("stage=Settle-timeout backend=%s n=%d cycle=%d combined=%s exceeds safety bound %s (sample=%s settle=%s); stopping without next cycle",
					backend, n, cycle, combined, maxCycleDuration, sampleDur, settleDur)
			}
		}

		// ---- final full verification (usage + per-bucket history) timed separately
		if sustained && n == capacitySustainedN {
			// Independent totals for 30,000 clients over cycles 0 through 101.
			const wantUp, wantDown int64 = 2461673610, 3373620726
			if expectedGrandUp != wantUp || expectedGrandDown != wantDown {
				t.Fatalf("sustained traffic totals=%d/%d, want %d/%d", expectedGrandUp, expectedGrandDown, wantUp, wantDown)
			}
		}
		finalUsage := capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
		totalVerify += finalUsage.Duration
		finalDigest := finalUsage.Digest
		observedUsageRowsFinal = finalUsage.UsageRows
		observedOrphansFinal = finalUsage.Orphans
		observedGrandUpFinal = finalUsage.ObservedTotalUp
		observedGrandDownFinal = finalUsage.ObservedTotalDown
		histObs := capacityVerifyHistory(t, db, backend, n, cycleBuckets)
		totalVerify += histObs.Duration
		if histObs.UserUp != observedGrandUpFinal || histObs.UserDown != observedGrandDownFinal {
			t.Fatalf("history totals=%d/%d differ from usage=%d/%d", histObs.UserUp, histObs.UserDown, observedGrandUpFinal, observedGrandDownFinal)
		}

		walAfter := trafficWALLSN(t, db, backend)
		dbBytesAfter := capacityDBBytes(t, db, backend)
		spoolBytesAfter := capacitySpoolBytes(t, acc.spool.dir)
		maxrssAfter, cpuUserAfter, cpuSysAfter := capacityResourceUsage()
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		elapsed := time.Since(seedStart)
		if !faultDiffZero || !faultRecoveryVerified {
			t.Fatalf("fault replay verification incomplete diffZero=%v recovery=%v", faultDiffZero, faultRecoveryVerified)
		}
		if sustained {
			capacityLogLatencyGroup(t, backend, n, "healthy", allTimings[faultCycle+1:])
			capacityLogLatencyGroup(t, backend, n, "overall", allTimings)
			capacityLogLatencyGroup(t, backend, n, "first_write", allTimings[:faultCycle])
			capacityLogLatencyGroup(t, backend, n, "fault", allTimings[faultCycle:faultCycle+1])
			capacityLogLatencyGroup(t, backend, n, "cross_bucket", crossBucketTimings)
		}
		maxLockWait := int64(-1)
		for _, w := range lockWaitSamples {
			if w > maxLockWait {
				maxLockWait = w
			}
		}
		firstBigOK := firstBatchID > 1<<60
		t.Logf("CAPACITY_SUMMARY backend=%s n=%d logging_mode=%s warmup=1 active_cycles=%d completed_cycles=%d total_cycles=%d seed_ms=%.2f inject_ms=%.2f verify_ms=%.2f elapsed_ms=%.2f max_sample_ms=%.2f max_settle_ms=%.2f max_success_cycle_ms=%.2f warmup_success_cycle_ms=%.2f healthy_max_success_cycle_ms=%.2f fault_recovery_success_cycle_ms=%.2f fault_total_cycle_ms=%.2f max_cycle_ms=%.2f max_failed_settle_ms=%.2f max_chunks=%d history_rows_per_cycle=%d max_entry_bytes=%d min_entry_margin=%d pending_depth_peak=%d wal_before=%d wal_after=%d wal_delta=%d db_bytes_before=%d db_bytes_after=%d db_delta=%d spool_bytes_after=%d maxrss_raw_before=%d maxrss_raw_after=%d cpu_user_s=%.4f cpu_sys_s=%.4f heap_alloc_after=%d heap_sys_after=%d first_batch_id=%d last_batch_id=%d first_big_id_ok=%v checkpoint_last=%d first_write_cycles=%d same_bucket_update_cycles=%d cross_bucket_insert_cycles=%d observed_usage_rows=%d observed_orphans=%d observed_total_up=%d observed_total_down=%d observed_history_raw_rows=%d observed_history_buckets=%d observed_inbound_distinct=%d observed_user_distinct=%d observed_outbound_distinct=%d observed_unassigned=%d ack_observed_cycles=%d duplicate_ack_rejected_all=%v fault_cycle=%d fault_diff_zero=%v fault_recovery_verified=%v fault_before_total_up=%d fault_before_total_down=%d fault_after_total_up=%d fault_after_total_down=%d final_usage_digest=%s lock_wait_pg_sampled_max=%d",
			backend, n, loggingMode, activeCycles, totalCycles, totalCycles,
			float64(seedDur)/float64(time.Millisecond), float64(totalInject)/float64(time.Millisecond), float64(totalVerify)/float64(time.Millisecond), float64(elapsed)/float64(time.Millisecond),
			float64(maxSample)/float64(time.Millisecond), float64(maxSettle)/float64(time.Millisecond), float64(maxSuccessCycle)/float64(time.Millisecond),
			float64(warmupSuccessCycle)/float64(time.Millisecond), float64(maxHealthyMaxSuccessCycle)/float64(time.Millisecond),
			float64(faultSuccessCycle)/float64(time.Millisecond), float64(faultTotalCycle)/float64(time.Millisecond),
			float64(maxCycle)/float64(time.Millisecond), float64(maxFailedSettle)/float64(time.Millisecond),
			maxChunks, maxHistoryRows, maxEntryBytes, minEntryMargin, pendingDepthPeak,
			walBefore, walAfter, walAfter-walBefore, dbBytesBefore, dbBytesAfter, dbBytesAfter-dbBytesBefore, spoolBytesAfter,
			maxrssBefore, maxrssAfter, cpuUserAfter-cpuUserBefore, cpuSysAfter-cpuSysBefore, mem.HeapAlloc, mem.Sys,
			firstBatchID, lastConfirmedBatchID, firstBigOK, lastConfirmedBatchID,
			firstWriteCycles, sameBucketCycles, crossBucketCycles,
			observedUsageRowsFinal, observedOrphansFinal, observedGrandUpFinal, observedGrandDownFinal,
			histObs.RawRows, histObs.Buckets, histObs.InboundDistinct, histObs.UserDistinct, histObs.OutboundDistinct,
			observedTotalUnassigned, ackObservedCycles, duplicateAckRejectedAll, faultCycle, faultDiffZero, faultRecoveryVerified,
			faultBeforeUsage.ObservedTotalUp, faultBeforeUsage.ObservedTotalDown, faultAfterUsage.ObservedTotalUp, faultAfterUsage.ObservedTotalDown,
			finalDigest[:16], maxLockWait)
		if diagnostic {
			usageAvg := func(a diagAgg) float64 {
				if a.Count == 0 {
					return 0
				}
				return float64(a.Total) / float64(a.Count) / float64(time.Millisecond)
			}
			t.Logf("CAPACITY_DIAGNOSTIC_SUMMARY backend=%s n=%d logging_mode=%s diagnostic_ms=%.2f max_sample_sql=%d max_settle_sql=%d max_failed_sql=%d tx_sample_begin=%d tx_sample_commit=%d tx_sample_rollback=%d tx_settle_begin=%d tx_settle_commit=%d tx_settle_rollback=%d tx_failed_begin=%d tx_failed_commit=%d tx_failed_rollback=%d usage_sql_ms_total=%.2f checkpoint_sql_ms_total=%.2f commit_ms_total=%.2f ack_ms_total=%.2f spool_validate_ms_total=%.2f sample_sql_ms_total=%.2f failed_sql_ms_total=%.2f history_first_write_ms_total=%.2f history_first_write_ms_avg=%.2f history_same_bucket_update_ms_total=%.2f history_same_bucket_update_ms_avg=%.2f history_cross_bucket_insert_ms_total=%.2f history_cross_bucket_insert_ms_avg=%.2f",
				backend, n, loggingMode, float64(totalDiagnostic)/float64(time.Millisecond),
				diagSampleSQLMax, diagSettleSQLMax, diagFailedSQLMax,
				diagTxs["sample_begin"], diagTxs["sample_commit"], diagTxs["sample_rollback"],
				diagTxs["settle_begin"], diagTxs["settle_commit"], diagTxs["settle_rollback"],
				diagTxs["failed_begin"], diagTxs["failed_commit"], diagTxs["failed_rollback"],
				float64(diagUsageMs)/float64(time.Millisecond), float64(diagCheckpointMs)/float64(time.Millisecond), float64(diagCommitMs)/float64(time.Millisecond),
				float64(diagAckMs)/float64(time.Millisecond), float64(diagSpoolValidateMs)/float64(time.Millisecond),
				float64(diagSampleSQLMs)/float64(time.Millisecond), float64(diagFailedSQLMs)/float64(time.Millisecond),
				float64(historyByKind["first_write"].Total)/float64(time.Millisecond), usageAvg(historyByKind["first_write"]),
				float64(historyByKind["same_bucket_update"].Total)/float64(time.Millisecond), usageAvg(historyByKind["same_bucket_update"]),
				float64(historyByKind["cross_bucket_insert"].Total)/float64(time.Millisecond), usageAvg(historyByKind["cross_bucket_insert"]))
		}
	})
}
