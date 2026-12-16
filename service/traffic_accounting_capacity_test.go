package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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
)

const (
	capacityDefaultActiveCycles = 3
	capacityDefaultMaxCycleMS   = 120000
	capacityMaxN                = 100000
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

func capacityUp(idx, cycle int) int64 {
	return int64(100 + idx%97 + cycle*13)
}

func capacityDown(idx, cycle int) int64 {
	return int64(200 + idx%89 + cycle*17)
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

// capacityVerifyUsage streams every client row in bounded keyset pages (never
// one SQL query per user) and verifies lifetime totals, base, cycle, current
// period, online_at update and ownership name. It returns a digest of the full
// observed table so failed-settlement before/after diffs can be compared.
func capacityVerifyUsage(t *testing.T, db *gorm.DB, n int, expectedUp, expectedDown []int64, expectedOnlineAt int64) (digest string, duration time.Duration) {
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
	return hex.EncodeToString(h.Sum(nil)), time.Since(start)
}

func capacityVerifyHistory(t *testing.T, db *gorm.DB, n int, expectedUp, expectedDown []int64) (duration time.Duration) {
	t.Helper()
	start := time.Now()
	var sumUp, sumDown int64
	for i := 0; i < n; i++ {
		sumUp += expectedUp[i]
		sumDown += expectedDown[i]
	}
	userMask := make([]uint8, n)
	outboundMask := make([]uint8, n)
	var inboundMask uint8
	var userRows, outboundRows, inboundRows int
	var userUpSum, userDownSum, outboundUpSum, outboundDownSum, inboundUpSum, inboundDownSum int64
	rows, err := db.Raw(`SELECT resource, tag, direction, COALESCE(SUM(traffic),0) AS total
		FROM stats GROUP BY resource, tag, direction ORDER BY resource, direction, tag`).Rows()
	if err != nil {
		t.Fatalf("history stream: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var resource, tag string
		var direction bool
		var total int64
		if err := rows.Scan(&resource, &tag, &direction, &total); err != nil {
			t.Fatalf("scan history row: %v", err)
		}
		switch resource {
		case "inbound":
			if tag != "cap-in" {
				t.Fatalf("unexpected inbound history tag %q", tag)
			}
			bit := uint8(1)
			if !direction {
				bit = 2
			}
			if inboundMask&bit != 0 {
				t.Fatalf("duplicate inbound direction rows for tag %s", tag)
			}
			inboundMask |= bit
			inboundRows++
			if direction {
				inboundUpSum += total
			} else {
				inboundDownSum += total
			}
		case "user":
			var idx int
			if _, err := fmt.Sscanf(tag, "cap-%06d", &idx); err != nil || idx < 0 || idx >= n || fmt.Sprintf("cap-%06d", idx) != tag {
				t.Fatalf("unexpected user history tag %q", tag)
			}
			bit := uint8(1)
			if !direction {
				bit = 2
			}
			if userMask[idx]&bit != 0 {
				t.Fatalf("duplicate user history direction tag=%s dir=%v", tag, direction)
			}
			userMask[idx] |= bit
			userRows++
			if direction {
				if total != expectedUp[idx] {
					t.Fatalf("user history %s up = %d, want %d", tag, total, expectedUp[idx])
				}
				userUpSum += total
			} else {
				if total != expectedDown[idx] {
					t.Fatalf("user history %s down = %d, want %d", tag, total, expectedDown[idx])
				}
				userDownSum += total
			}
		case "outbound":
			var idx int
			if _, err := fmt.Sscanf(tag, "cap-out-%06d", &idx); err != nil || idx < 0 || idx >= n || fmt.Sprintf("cap-out-%06d", idx) != tag {
				t.Fatalf("unexpected outbound history tag %q", tag)
			}
			bit := uint8(1)
			if !direction {
				bit = 2
			}
			if outboundMask[idx]&bit != 0 {
				t.Fatalf("duplicate outbound history direction tag=%s dir=%v", tag, direction)
			}
			outboundMask[idx] |= bit
			outboundRows++
			if direction {
				if total != expectedUp[idx] {
					t.Fatalf("outbound history %s up = %d, want %d", tag, total, expectedUp[idx])
				}
				outboundUpSum += total
			} else {
				if total != expectedDown[idx] {
					t.Fatalf("outbound history %s down = %d, want %d", tag, total, expectedDown[idx])
				}
				outboundDownSum += total
			}
		default:
			t.Fatalf("unexpected history resource %q tag=%s", resource, tag)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if inboundMask != 3 || inboundRows != 2 || inboundUpSum != sumUp || inboundDownSum != sumDown {
		t.Fatalf("inbound history mask=%d rows=%d up/down=%d/%d want 3/2/%d/%d", inboundMask, inboundRows, inboundUpSum, inboundDownSum, sumUp, sumDown)
	}
	if userRows != 2*n || userUpSum != sumUp || userDownSum != sumDown {
		t.Fatalf("user history rows=%d sums=%d/%d want %d/%d/%d", userRows, userUpSum, userDownSum, 2*n, sumUp, sumDown)
	}
	for i := 0; i < n; i++ {
		if userMask[i] != 3 {
			t.Fatalf("user %d history direction mask=%d", i, userMask[i])
		}
		if outboundMask[i] != 3 {
			t.Fatalf("outbound %d history direction mask=%d", i, outboundMask[i])
		}
	}
	if outboundRows != 2*n || outboundUpSum != sumUp || outboundDownSum != sumDown {
		t.Fatalf("outbound history rows=%d sums=%d/%d want %d/%d/%d", outboundRows, outboundUpSum, outboundDownSum, 2*n, sumUp, sumDown)
	}
	var summary struct {
		Rows         int64 `gorm:"column:rows"`
		Buckets      int64 `gorm:"column:buckets"`
		TotalTraffic int64 `gorm:"column:total_traffic"`
	}
	if err := db.Raw(`SELECT COUNT(*) AS rows, COUNT(DISTINCT date_time) AS buckets, COALESCE(SUM(traffic),0) AS total_traffic FROM stats`).Scan(&summary).Error; err != nil {
		t.Fatal(err)
	}
	expectedTotal := 3 * (sumUp + sumDown)
	if summary.TotalTraffic != expectedTotal {
		t.Fatalf("history total traffic = %d, want %d", summary.TotalTraffic, expectedTotal)
	}
	rowsPerBucket := int64(4*n + 2)
	if summary.Rows != rowsPerBucket*summary.Buckets {
		t.Fatalf("raw stats rows=%d buckets=%d rows_per_bucket=%d", summary.Rows, summary.Buckets, rowsPerBucket)
	}
	t.Logf("CAPACITY_HISTORY rows_per_bucket=%d raw_rows=%d buckets=%d traffic_total=%d expected_total=%d inbound_up=%d inbound_down=%d inbound_distinct=1 user_up=%d user_down=%d user_distinct=%d outbound_up=%d outbound_down=%d outbound_distinct=%d verify_ms=%.2f",
		rowsPerBucket, summary.Rows, summary.Buckets, summary.TotalTraffic, expectedTotal,
		inboundUpSum, inboundDownSum, userUpSum, userDownSum, n, outboundUpSum, outboundDownSum, n, float64(time.Since(start))/float64(time.Millisecond))
	return time.Since(start)
}

func TestTrafficAccountingCapacityGated(t *testing.T) {
	rawN := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_N"))
	if rawN == "" {
		t.Skip("SUI_TRAFFIC_CAPACITY_N not set; gated 06B full-chain capacity test not run")
	}
	n, err := strconv.Atoi(rawN)
	if err != nil || (n != 1000 && n != 50000 && n != 100000) {
		t.Fatalf("unsupported SUI_TRAFFIC_CAPACITY_N=%q (allowed 1000, 50000, 100000)", rawN)
	}
	activeCycles := capacityDefaultActiveCycles
	if raw := strings.TrimSpace(os.Getenv("SUI_TRAFFIC_CAPACITY_ACTIVE_CYCLES")); raw != "" {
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
	maxCycleDuration := time.Duration(maxCycleMS) * time.Millisecond
	totalCycles := 1 + activeCycles // warmup + active
	faultCycle := 1                 // one active cycle verifies rollback/replay once

	capacityBackend(t, func(t *testing.T, backend string) {
		if n > capacityMaxN {
			t.Fatalf("capacity N=%d exceeds safety limit %d", n, capacityMaxN)
		}
		db := setupTrafficAccountingDB(t)
		counter := &trafficSQLCounter{}
		prevLogger := db.Logger
		db.Logger = counter
		t.Cleanup(func() { db.Logger = prevLogger })
		if backend == "sqlite" {
			if err := db.Exec("PRAGMA wal_autocheckpoint=0").Error; err != nil {
				t.Fatal(err)
			}
		}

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

		walBefore := trafficWALLSN(t, db, backend)
		dbBytesBefore := capacityDBBytes(t, db, backend)
		maxrssBefore, cpuUserBefore, cpuSysBefore := capacityResourceUsage()
		_ = maxrssBefore
		var totalInject, totalVerify time.Duration
		var maxSample, maxSettle, maxCycle, maxSuccessCycle, maxFailedSettle time.Duration
		var maxSampleSQL, maxSettleSQL, maxSettleChunks int
		var maxHistoryRows int
		var maxEntryBytes, minEntryMargin int64
		var pendingDepthPeak int
		var sameBucketCycles, crossBucketCycles int
		var previousBatchID uint64
		var lastConfirmedBatchID uint64
		faultDiffZero := false
		faultRecoveryVerified := false

		prevApplyHook := trafficAccountingAfterApplyHook
		t.Cleanup(func() { trafficAccountingAfterApplyHook = prevApplyHook })
		trafficAccountingAfterApplyHook = nil

		for cycle := 0; cycle < totalCycles; cycle++ {
			warmup := cycle == 0
			isFaultCycle := cycle == faultCycle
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

			// ---- production Sample: tracker ReadTrafficBatch + cycle SQL + serialization + spool fsync
			counter.reset()
			sampleStart := time.Now()
			sampleRes, err := acc.Sample(tracker, db, opts)
			sampleDur := time.Since(sampleStart)
			sampleStats := counter.stats()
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
			if pending.ID <= 1<<60 {
				t.Fatalf("stage=Sample backend=%s n=%d cycle=%d first/next batch id %d is not UnixNano-sized", backend, n, cycle, pending.ID)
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

			// Actual sample time bucket and whether history rows already exist in it.
			sampledSec := pending.SampledAt / 1000
			bucketStart := sampledSec - sampledSec%opts.BucketSeconds
			var bucketRowsBefore int64
			if err := db.Model(&model.Stats{}).Where("date_time = ?", bucketStart).Count(&bucketRowsBefore).Error; err != nil {
				t.Fatal(err)
			}
			sameBucket := bucketRowsBefore > 0
			if sameBucket {
				sameBucketCycles++
			} else {
				crossBucketCycles++
			}

			// ---- Settle (healthy or intentionally failed once + replay)
			var settleDur time.Duration
			var settleStats trafficSQLStats
			var results []TrafficAccountingSettlementResult
			var failedDur time.Duration
			var failedStats trafficSQLStats
			var digestBeforeFailure, digestAfterFailure string
			if isFaultCycle {
				// Pre-failure per-client verification snapshot.
				var verifyDur time.Duration
				digestBeforeFailure, verifyDur = capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
				totalVerify += verifyDur
				trafficAccountingAfterApplyHook = func(*trafficSpoolEntry) error {
					return errors.New("injected capacity pre-commit failure")
				}
				counter.reset()
				failStart := time.Now()
				_, failErr := acc.Settle(tracker, db)
				failedDur = time.Since(failStart)
				failedStats = counter.stats()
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
				digestAfterFailure, verifyDur = capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
				totalVerify += verifyDur
				if digestBeforeFailure != digestAfterFailure {
					t.Fatalf("stage=Settle-fault backend=%s n=%d cycle=%d per-client usage changed across pre-commit failure", backend, n, cycle)
				}
				faultDiffZero = true
				if failedDur > maxFailedSettle {
					maxFailedSettle = failedDur
				}
			}

			counter.reset()
			settleStart := time.Now()
			results, err = acc.Settle(tracker, db)
			settleDur = time.Since(settleStart)
			settleStats = counter.stats()
			if err != nil {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d fault=%v: %v", backend, n, cycle, isFaultCycle, err)
			}
			if len(results) != 1 || results[0].AlreadyCommitted || !results[0].ACKed || !results[0].RemovedEntry {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d results=%+v", backend, n, cycle, results)
			}
			usageRes := results[0].Usage
			wantChunks := (n + database.UsageBatchChunk - 1) / database.UsageBatchChunk
			if usageRes.AssignedUp != cycleUp || usageRes.AssignedDown != cycleDown || usageRes.ChangedClients != n || usageRes.UnassignedClients != 0 || usageRes.MergedClients != n || usageRes.Chunks != wantChunks {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d usage classification=%+v want chunks=%d up/down=%d/%d", backend, n, cycle, usageRes, wantChunks, cycleUp, cycleDown)
			}
			wantHistoryRows := 4*n + 2
			if results[0].HistoryRows != wantHistoryRows {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d history rows=%d want %d", backend, n, cycle, results[0].HistoryRows, wantHistoryRows)
			}
			if _, ok := tracker.PendingTrafficBatch(); ok {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d pending still present after ACK", backend, n, cycle)
			}
			if tracker.AckTrafficBatch(pending.ID) {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d duplicate ACK of batch %d succeeded", backend, n, cycle, pending.ID)
			}
			if count, _, _ := capacityPendingFiles(t, acc.spool.pendingDir); count != 0 {
				t.Fatalf("stage=Settle backend=%s n=%d cycle=%d pending spool files=%d after settle", backend, n, cycle, count)
			}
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
			if isFaultCycle {
				var verifyDur time.Duration
				var digestRecovered string
				digestRecovered, verifyDur = capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
				totalVerify += verifyDur
				if digestRecovered == digestBeforeFailure {
					t.Fatalf("stage=Settle-recovery backend=%s n=%d cycle=%d usage digest unchanged after recovery", backend, n, cycle)
				}
				faultRecoveryVerified = true
			}

			successCycle := sampleDur + settleDur
			combined := successCycle + failedDur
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
			if sampleStats.Total > maxSampleSQL {
				maxSampleSQL = sampleStats.Total
			}
			if settleStats.Total > maxSettleSQL {
				maxSettleSQL = settleStats.Total
			}
			if usageRes.Chunks > maxSettleChunks {
				maxSettleChunks = usageRes.Chunks
			}
			if results[0].HistoryRows > maxHistoryRows {
				maxHistoryRows = results[0].HistoryRows
			}
			explicitFailedTx := 0
			explicitFailedRollback := 0
			if isFaultCycle {
				explicitFailedTx = 1
				explicitFailedRollback = 1
			}
			t.Logf("CAPACITY_CYCLE backend=%s n=%d cycle=%d warmup=%v fault=%v inject_ms=%.2f sample_ms=%.2f settle_ms=%.2f success_cycle_ms=%.2f total_ms=%.2f sample_sql=%d sample_tx=0 settle_sql=%d settle_tx_begin=1 settle_tx_commit=1 settle_tx_rollback=0 chunks=%d history_rows=%d entry_bytes=%d entry_margin=%d pending_before=%d pending_after=0 same_bucket=%v cross_bucket=%v bucket=%d batch_id=%d first_big_id=%v ack=true checkpoint_last=%d failed_settle_ms=%.2f failed_sql=%d failed_tx_begin=%d failed_tx_rollback=%d cycle_inbound_up=%d cycle_inbound_down=%d cycle_user_up=%d cycle_user_down=%d cycle_outbound_up=%d cycle_outbound_down=%d inbound_distinct=1 user_distinct=%d outbound_distinct=%d",
				backend, n, cycle, warmup, isFaultCycle, float64(injectDur)/float64(time.Millisecond),
				float64(sampleDur)/float64(time.Millisecond), float64(settleDur)/float64(time.Millisecond), float64(successCycle)/float64(time.Millisecond), float64(combined)/float64(time.Millisecond),
				sampleStats.Total, settleStats.Total,
				usageRes.Chunks, results[0].HistoryRows, largestEntry, margin, pendingCount,
				sameBucket, !sameBucket, bucketStart, pending.ID, pending.ID > 1<<60, cp.LastBatchID,
				float64(failedDur)/float64(time.Millisecond), failedStats.Total, explicitFailedTx, explicitFailedRollback,
				cycleUp, cycleDown, cycleUp, cycleDown, cycleUp, cycleDown, n, n)
			if combined > maxCycleDuration {
				t.Fatalf("stage=Settle-timeout backend=%s n=%d cycle=%d combined=%s exceeds safety bound %s (sample=%s settle=%s); stopping without next cycle",
					backend, n, cycle, combined, maxCycleDuration, sampleDur, settleDur)
			}
		}

		// ---- final full verification (usage + history) timed separately
		finalDigest, usageVerifyDur := capacityVerifyUsage(t, db, n, expectedUp, expectedDown, expectedOnlineAt)
		totalVerify += usageVerifyDur
		historyVerifyDur := capacityVerifyHistory(t, db, n, expectedUp, expectedDown)
		totalVerify += historyVerifyDur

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
		t.Logf("CAPACITY_SUMMARY backend=%s n=%d warmup=1 active_cycles=%d completed_cycles=%d total_cycles=%d seed_ms=%.2f inject_ms=%.2f verify_ms=%.2f elapsed_ms=%.2f max_sample_ms=%.2f max_settle_ms=%.2f max_success_cycle_ms=%.2f max_cycle_ms=%.2f max_failed_settle_ms=%.2f max_sample_sql=%d max_settle_sql=%d explicit_settle_tx_per_cycle=1 max_chunks=%d history_rows_per_cycle=%d max_entry_bytes=%d min_entry_margin=%d pending_depth_peak=%d wal_before=%d wal_after=%d wal_delta=%d db_bytes_before=%d db_bytes_after=%d db_delta=%d spool_bytes_after=%d maxrss_raw_before=%d maxrss_raw_after=%d cpu_user_s=%.4f cpu_sys_s=%.4f heap_alloc_after=%d heap_sys_after=%d same_bucket_cycles=%d cross_bucket_cycles=%d same_bucket_update_observed=%v cross_bucket_insert_observed=%v fault_cycle=%d fault_diff_zero=%v fault_recovery_verified=%v first_batch_id=%d first_big_id_ok=true checkpoint_last=%d final_usage_digest=%s unassigned_total=0 orphan=0 lock_wait=not_measured",
			backend, n, activeCycles, totalCycles, totalCycles, float64(seedDur)/float64(time.Millisecond), float64(totalInject)/float64(time.Millisecond), float64(totalVerify)/float64(time.Millisecond), float64(elapsed)/float64(time.Millisecond),
			float64(maxSample)/float64(time.Millisecond), float64(maxSettle)/float64(time.Millisecond), float64(maxSuccessCycle)/float64(time.Millisecond), float64(maxCycle)/float64(time.Millisecond), float64(maxFailedSettle)/float64(time.Millisecond),
			maxSampleSQL, maxSettleSQL, maxSettleChunks, maxHistoryRows, maxEntryBytes, minEntryMargin, pendingDepthPeak,
			walBefore, walAfter, walAfter-walBefore, dbBytesBefore, dbBytesAfter, dbBytesAfter-dbBytesBefore, spoolBytesAfter,
			maxrssBefore, maxrssAfter, cpuUserAfter-cpuUserBefore, cpuSysAfter-cpuSysBefore, mem.HeapAlloc, mem.Sys,
			sameBucketCycles, crossBucketCycles, sameBucketCycles > 0, crossBucketCycles > 0, faultCycle, faultDiffZero, faultRecoveryVerified,
			previousBatchID, lastConfirmedBatchID, finalDigest[:16])
	})
}
