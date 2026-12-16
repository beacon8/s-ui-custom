package cronjob

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/robfig/cron/v3"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func statsJobNewTestPostgres(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL, got %q", base)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_statsjob_" + hex.EncodeToString(b[:])
	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("connecting to SUI_TEST_PG_DSN: %v", err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatalf("creating test database %s: %v", name, err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Cleanup(func() {
		admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Logf("cleanup connect: %v", err)
			return
		}
		sqlDB, err := admin.DB()
		if err == nil {
			defer sqlDB.Close()
		}
		if err := admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error; err != nil {
			t.Logf("drop test database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

func statsJobForEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := statsJobNewTestPostgres(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		fn(t)
	})
}

func statsJobSetupDB(t *testing.T) (*gorm.DB, model.Client) {
	t.Helper()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	if os.Getenv("SUI_DB_TYPE") == "" {
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	if !db.Migrator().HasTable(&model.TrafficCheckpoint{}) {
		t.Fatal("production schema missing traffic_checkpoints")
	}
	row := model.Client{Name: "stats-job-alice", Enable: true}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: row.Id}).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db, row
}

type statsJobMemConn struct {
	readRemaining int
	closed        bool
}

func (c *statsJobMemConn) Read(p []byte) (int, error) {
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

func (c *statsJobMemConn) Write(p []byte) (int, error) {
	if c.closed {
		return 0, net.ErrClosed
	}
	return len(p), nil
}

func (c *statsJobMemConn) Close() error {
	c.closed = true
	return nil
}

func (c *statsJobMemConn) LocalAddr() net.Addr              { return statsJobMemAddr("local") }
func (c *statsJobMemConn) RemoteAddr() net.Addr             { return statsJobMemAddr("remote") }
func (c *statsJobMemConn) SetDeadline(time.Time) error      { return nil }
func (c *statsJobMemConn) SetReadDeadline(time.Time) error  { return nil }
func (c *statsJobMemConn) SetWriteDeadline(time.Time) error { return nil }

type statsJobMemAddr string

func (a statsJobMemAddr) Network() string { return "mem" }
func (a statsJobMemAddr) String() string  { return string(a) }

func statsJobInjectTraffic(t *testing.T, tracker *core.SessionTracker, clientID uint64, name string, up, down int) {
	t.Helper()
	conn := &statsJobMemConn{readRemaining: up}
	metadata := adapter.InboundContext{
		Inbound:       "job-in",
		User:          name,
		RouteOutbound: "direct",
		Source:        M.ParseSocksaddr("10.0.0.1:1234"),
		Destination:   M.ParseSocksaddr("example.com:443"),
	}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: clientID, Name: name})
	ctx = core.WithTrafficOrigin(ctx, core.TrafficOriginPanel, clientID)
	tracked := tracker.RoutedConnection(ctx, conn, metadata, nil, nil)
	readBuf := make([]byte, 64)
	remaining := up
	for remaining > 0 {
		chunk := readBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Read(chunk)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("inject read: %v", err)
		}
		if n <= 0 {
			t.Fatalf("inject read returned %d err=%v", n, err)
		}
		remaining -= n
	}
	writeBuf := make([]byte, 64)
	for i := range writeBuf {
		writeBuf[i] = 'd'
	}
	remaining = down
	for remaining > 0 {
		chunk := writeBuf
		if len(chunk) > remaining {
			chunk = chunk[:remaining]
		}
		n, err := tracked.Write(chunk)
		if err != nil {
			t.Fatalf("inject write: %v", err)
		}
		if n != len(chunk) {
			t.Fatalf("inject short write %d/%d", n, len(chunk))
		}
		remaining -= n
	}
	if err := tracked.Close(); err != nil {
		t.Fatalf("inject close: %v", err)
	}
}

type statsJobLifecycle struct {
	mu           sync.Mutex
	target       service.TrafficCycleJobTarget
	err          error
	acquireCalls int
	onAcquire    func()
}

func (l *statsJobLifecycle) AcquireTrafficCycleTarget() (service.TrafficCycleJobTarget, error) {
	l.mu.Lock()
	l.acquireCalls++
	onAcquire := l.onAcquire
	l.mu.Unlock()
	if onAcquire != nil {
		onAcquire()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return service.TrafficCycleJobTarget{}, l.err
	}
	return l.target, nil
}

func (l *statsJobLifecycle) setError(err error) {
	l.mu.Lock()
	l.err = err
	l.mu.Unlock()
}

func (l *statsJobLifecycle) calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.acquireCalls
}

type statsJobReports struct {
	mu   sync.Mutex
	list []service.TrafficCycleJobReport
}

func (r *statsJobReports) report(report service.TrafficCycleJobReport) {
	r.mu.Lock()
	r.list = append(r.list, report)
	r.mu.Unlock()
}

func (r *statsJobReports) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.list)
}

func (r *statsJobReports) last(t *testing.T) service.TrafficCycleJobReport {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.list) == 0 {
		t.Fatal("no report delivered")
	}
	return r.list[len(r.list)-1]
}

func statsJobEntry(t *testing.T, c *CronJob) (cron.Entry, *StatsJob) {
	t.Helper()
	c.mu.Lock()
	scheduler := c.cron
	c.mu.Unlock()
	if scheduler == nil {
		t.Fatal("cronjob has no scheduler")
	}
	var found cron.Entry
	var stats *StatsJob
	for _, entry := range scheduler.Entries() {
		job, ok := entry.Job.(*StatsJob)
		if !ok {
			continue
		}
		if stats != nil {
			t.Fatalf("multiple stats jobs registered: first=%p second=%p", stats, job)
		}
		found = entry
		stats = job
	}
	if stats == nil {
		t.Fatal("stats job not registered in cron")
	}
	return found, stats
}

func statsJobStop(t *testing.T, c *CronJob) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := c.StopAndWait(ctx)
	cancel()
	if err != nil {
		t.Fatalf("StopAndWait: %v", err)
	}
}

func TestCronJobDefaultStatsJobPathUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name          string
		trafficAge    int
		bucketSeconds int64
		wantTraffic   bool
	}{
		{name: "ages-off", trafficAge: 0, bucketSeconds: 60, wantTraffic: false},
		{name: "ages-on", trafficAge: 14, bucketSeconds: 45, wantTraffic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCronJob()
			if c.statsJobFactory != nil {
				t.Fatal("default NewCronJob unexpectedly configured stats job factory")
			}
			if err := c.Start(time.UTC, tc.trafficAge, tc.bucketSeconds); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() { statsJobStop(t, c) })
			_, job := statsJobEntry(t, c)
			if job.cycleJob != nil {
				t.Fatal("default stats job unexpectedly wired to persistent cycle job")
			}
			if job.enableTraffic != tc.wantTraffic || job.bucketSeconds != tc.bucketSeconds {
				t.Fatalf("default stats job traffic=%v bucket=%d, want %v/%d", job.enableTraffic, job.bucketSeconds, tc.wantTraffic, tc.bucketSeconds)
			}
		})
	}
}

func TestCronJobInvalidStatsJobFactoryRejectedBeforeSchedulerStart(t *testing.T) {
	c := NewCronJobWithStatsJobFactory(func(bool, int64) (cron.Job, error) {
		return nil, errors.New("injected factory failure")
	})
	if err := c.Start(time.UTC, 0, 60); err == nil || err.Error() != "injected factory failure" {
		t.Fatalf("Start with failing factory err = %v", err)
	}
	if c.cron != nil || c.stopCtx != nil {
		t.Fatal("failed stats factory left scheduler/stop state")
	}
	cNil := NewCronJobWithStatsJobFactory(func(bool, int64) (cron.Job, error) { return nil, nil })
	if err := cNil.Start(time.UTC, 0, 60); err == nil {
		t.Fatal("Start with nil stats job unexpectedly succeeded")
	}
	if _, err := NewTrafficCycleStatsJob(true, 60, nil); err == nil {
		t.Fatal("NewTrafficCycleStatsJob with nil cycle job unexpectedly succeeded")
	}
}

func TestCronJobPersistentStatsRegisteredEntryBothBackends(t *testing.T) {
	statsJobForEachBackend(t, func(t *testing.T) {
		db, row := statsJobSetupDB(t)
		acc, err := service.NewTrafficAccounting(filepath.Join(t.TempDir(), "spool"))
		if err != nil {
			t.Fatal(err)
		}
		tracker := core.NewSessionTracker()
		var releases int32
		lifecycle := &statsJobLifecycle{target: service.TrafficCycleJobTarget{
			Tracker: tracker,
			DB:      db,
			Release: func() { atomic.AddInt32(&releases, 1) },
		}}
		reports := &statsJobReports{}
		cycleJob, err := service.NewTrafficCycleJob(acc, lifecycle, reports.report)
		if err != nil {
			t.Fatal(err)
		}
		type factoryCall struct {
			saveTraffic bool
			bucket      int64
		}
		var factoryCalls []factoryCall
		c := NewCronJobWithStatsJobFactory(func(saveTraffic bool, bucketSeconds int64) (cron.Job, error) {
			factoryCalls = append(factoryCalls, factoryCall{saveTraffic: saveTraffic, bucket: bucketSeconds})
			return NewTrafficCycleStatsJob(saveTraffic, bucketSeconds, cycleJob)
		})
		t.Cleanup(func() { statsJobStop(t, c) })

		// Start passes the real historical switch and bucket width to the
		// injected stats job; only one stats job exists at the same position.
		if err := c.Start(time.UTC, 7, 30); err != nil {
			t.Fatalf("Start history on: %v", err)
		}
		if len(factoryCalls) != 1 || !factoryCalls[0].saveTraffic || factoryCalls[0].bucket != 30 {
			t.Fatalf("factory calls = %+v, want history=true bucket=30", factoryCalls)
		}
		entry, job := statsJobEntry(t, c)
		if job.cycleJob == nil || !job.enableTraffic || job.bucketSeconds != 30 {
			t.Fatalf("persistent stats job = %+v", job)
		}
		statsJobInjectTraffic(t, tracker, uint64(row.Id), row.Name, 5, 7)
		// Run through the registered wrapped entry (SkipIfStillRunning chain).
		entry.WrappedJob.Run()
		if reports.count() != 1 || reports.last(t).Err != nil || !reports.last(t).Result.Succeeded || !reports.last(t).Result.OnlineUpdated || len(reports.last(t).Result.Settlements) != 1 {
			t.Fatalf("cycle1 report = %+v count=%d", reports.last(t), reports.count())
		}
		if len(reports.last(t).Result.Settlements) != 1 || reports.last(t).Result.Settlements[0].HistoryBucket%30 != 0 || reports.last(t).Result.Settlements[0].HistoryRows == 0 {
			t.Fatalf("cycle1 settlements = %+v", reports.last(t).Result.Settlements)
		}
		if atomic.LoadInt32(&releases) != 1 || lifecycle.calls() != 1 {
			t.Fatalf("cycle1 releases=%d acquires=%d", releases, lifecycle.calls())
		}
		statsJobRequireUsage(t, db, row.Id, 5, 7, "history on")
		statsJobRequireHistory(t, db, row.Id, row.Name, 5, 7, "history on")
		statsJobRequireOnline(t, "history on", []string{"job-in"}, []string{"direct"}, []string{row.Name})
		if pending, ok := tracker.PendingTrafficBatch(); ok {
			t.Fatalf("cycle1 left pending %+v", pending)
		}

		// StopAndWait completes, then the same CronJob restart passes the real
		// disabled historical switch and a different bucket width.
		statsJobStop(t, c)
		if err := c.Start(time.UTC, 0, 15); err != nil {
			t.Fatalf("Start history off: %v", err)
		}
		if len(factoryCalls) != 2 || factoryCalls[1].saveTraffic || factoryCalls[1].bucket != 15 {
			t.Fatalf("factory calls after restart = %+v, want history=false bucket=15", factoryCalls)
		}
		entry, job = statsJobEntry(t, c)
		if job.cycleJob == nil || job.enableTraffic || job.bucketSeconds != 15 {
			t.Fatalf("restarted persistent stats job = %+v", job)
		}
		statsJobInjectTraffic(t, tracker, uint64(row.Id), row.Name, 3, 4)
		entry.WrappedJob.Run()
		if reports.count() != 2 || reports.last(t).Err != nil || !reports.last(t).Result.Succeeded || len(reports.last(t).Result.Settlements) != 1 {
			t.Fatalf("cycle2 report = %+v count=%d", reports.last(t), reports.count())
		}
		if reports.last(t).Result.Settlements[0].EnableTraffic || reports.last(t).Result.Settlements[0].HistoryRows != 0 {
			t.Fatalf("history-disabled settlement = %+v", reports.last(t).Result.Settlements[0])
		}
		statsJobRequireUsage(t, db, row.Id, 8, 11, "history off")
		statsJobRequireHistory(t, db, row.Id, row.Name, 5, 7, "history off")
		statsJobRequireOnline(t, "history off", []string{"job-in"}, []string{"direct"}, []string{row.Name})
		if atomic.LoadInt32(&releases) != 2 || lifecycle.calls() != 2 {
			t.Fatalf("cycle2 releases=%d acquires=%d", releases, lifecycle.calls())
		}
		statsJobStop(t, c)
		t.Logf("CRON_PERSISTENT_STATS_ENTRY factory_history=true/false factory_buckets=30/15 usage=8/11 history=5/7 releases=%d", atomic.LoadInt32(&releases))
	})
}

func statsJobRequireUsage(t *testing.T, db *gorm.DB, id uint, wantUp, wantDown int64, label string) {
	t.Helper()
	usage, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatalf("%s LoadClientUsage: %v", label, err)
	}
	row, ok := usage[id]
	if !ok || row.TotalUp != wantUp || row.TotalDown != wantDown {
		t.Fatalf("%s usage = %+v ok=%v, want %d/%d", label, row, ok, wantUp, wantDown)
	}
}

func statsJobRequireHistory(t *testing.T, db *gorm.DB, clientID uint, name string, wantUp, wantDown int64, label string) {
	t.Helper()
	tag := fmt.Sprintf("%d", clientID)
	var rows []struct {
		Direction bool
		Traffic   int64
	}
	if err := db.Raw(`SELECT direction, COALESCE(SUM(traffic),0) AS traffic FROM stats WHERE resource = 'client' AND tag = ? GROUP BY direction`, tag).Scan(&rows).Error; err != nil {
		t.Fatalf("%s client history: %v", label, err)
	}
	var up, down int64
	for _, row := range rows {
		if row.Direction {
			up = row.Traffic
		} else {
			down = row.Traffic
		}
	}
	if up != wantUp || down != wantDown {
		t.Fatalf("%s client history id=%s = %d/%d, want %d/%d", label, tag, up, down, wantUp, wantDown)
	}
	var oldRows int64
	if err := db.Model(&model.Stats{}).Where("resource = ? AND tag = ?", "user", name).Count(&oldRows).Error; err != nil {
		t.Fatalf("%s legacy user history count: %v", label, err)
	}
	if oldRows != 0 {
		t.Fatalf("%s legacy managed user history rows for %q = %d, want 0", label, name, oldRows)
	}
	var duplicateBuckets int64
	if err := db.Raw(`SELECT COUNT(*) FROM (SELECT date_time, direction, COUNT(*) AS c FROM stats WHERE resource = 'client' AND tag = ? GROUP BY date_time, direction HAVING COUNT(*) > 1) dup`, tag).Scan(&duplicateBuckets).Error; err != nil {
		t.Fatalf("%s client history duplicate query: %v", label, err)
	}
	if duplicateBuckets != 0 {
		t.Fatalf("%s client history duplicate bucket rows = %d, want 0", label, duplicateBuckets)
	}
}

func statsJobRequireOnline(t *testing.T, label string, wantInbound, wantOutbound, wantUser []string) {
	t.Helper()
	got, err := (&service.StatsService{}).GetOnlines()
	if err != nil {
		t.Fatalf("%s GetOnlines: %v", label, err)
	}
	if !slices.Equal(got.Inbound, wantInbound) || !slices.Equal(got.Outbound, wantOutbound) || !slices.Equal(got.User, wantUser) {
		t.Fatalf("%s online = in:%v out:%v user:%v, want in:%v out:%v user:%v", label, got.Inbound, got.Outbound, got.User, wantInbound, wantOutbound, wantUser)
	}
}

func TestCronJobPersistentStatsSkipIfStillRunningAndStopAndWait(t *testing.T) {
	db, row := statsJobSetupDB(t)
	acc, err := service.NewTrafficAccounting(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	tracker := core.NewSessionTracker()
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRun)
	var enteredOnce sync.Once
	lifecycle := &statsJobLifecycle{
		target: service.TrafficCycleJobTarget{Tracker: tracker, DB: db},
		onAcquire: func() {
			enteredOnce.Do(func() { close(entered) })
			<-release
		},
	}
	reports := &statsJobReports{}
	cycleJob, err := service.NewTrafficCycleJob(acc, lifecycle, reports.report)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCronJobWithStatsJobFactory(func(saveTraffic bool, bucketSeconds int64) (cron.Job, error) {
		return NewTrafficCycleStatsJob(saveTraffic, bucketSeconds, cycleJob)
	})
	t.Cleanup(func() { statsJobStop(t, c) })
	if err := c.Start(time.UTC, 7, 30); err != nil {
		t.Fatalf("Start: %v", err)
	}
	entry, _ := statsJobEntry(t, c)

	// Launch the registered wrapped stats job through the real cron scheduler
	// (one-shot test schedule) so StopAndWait tracks its job waiter.
	c.mu.Lock()
	scheduler := c.cron
	c.mu.Unlock()
	if scheduler == nil {
		t.Fatal("missing scheduler")
	}
	scheduler.Schedule(&cronOneShotSchedule{}, entry.WrappedJob)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first persistent stats run did not enter lifecycle acquisition")
	}
	statsJobInjectTraffic(t, tracker, uint64(row.Id), row.Name, 4, 6)

	secondDone := make(chan struct{})
	go func() {
		entry.WrappedJob.Run()
		close(secondDone)
	}()
	select {
	case <-secondDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("second run was not skipped while first run active")
	}
	if lifecycle.calls() != 1 {
		t.Fatalf("acquire calls while first active = %d, want 1", lifecycle.calls())
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	waitErr := c.StopAndWait(waitCtx)
	cancel()
	if !errors.Is(waitErr, context.DeadlineExceeded) {
		t.Fatalf("StopAndWait while cycle held err=%v, want DeadlineExceeded", waitErr)
	}
	c.mu.Lock()
	cronStillHeld := c.cron != nil && c.stopCtx != nil
	c.mu.Unlock()
	if !cronStillHeld {
		t.Fatal("timed-out StopAndWait discarded old scheduler/completion state")
	}
	if reports.count() != 0 {
		t.Fatalf("reports delivered before blocked cycle released: %d", reports.count())
	}

	releaseRun()
	statsJobStop(t, c)
	if reports.count() != 1 || reports.last(t).Err != nil || !reports.last(t).Result.Succeeded {
		t.Fatalf("released cycle report=%+v count=%d", reports.last(t), reports.count())
	}
	if reports.last(t).Result.Settlements[0].Usage.ChangedClients != 1 || reports.last(t).Result.Settlements[0].Usage.AssignedUp != 4 || reports.last(t).Result.Settlements[0].Usage.AssignedDown != 6 {
		t.Fatalf("released cycle usage = %+v", reports.last(t).Result.Settlements[0].Usage)
	}
	t.Logf("CRON_PERSISTENT_STATS_SKIP_STOP skipped_second=true acquire_calls=1 stop_timeout_preserved=true stop_after_release=true usage=4/6")
}

func TestCronJobPersistentStatsFailureReportedNotFallback(t *testing.T) {
	db, row := statsJobSetupDB(t)
	acc, err := service.NewTrafficAccounting(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	tracker := core.NewSessionTracker()
	statsJobInjectTraffic(t, tracker, uint64(row.Id), row.Name, 9, 13)
	lifecycle := &statsJobLifecycle{
		target: service.TrafficCycleJobTarget{Tracker: tracker, DB: db},
		err:    fmt.Errorf("%w: switch in progress", service.ErrTrafficCycleLifecycleUnproven),
	}
	reports := &statsJobReports{}
	cycleJob, err := service.NewTrafficCycleJob(acc, lifecycle, reports.report)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCronJobWithStatsJobFactory(func(saveTraffic bool, bucketSeconds int64) (cron.Job, error) {
		return NewTrafficCycleStatsJob(saveTraffic, bucketSeconds, cycleJob)
	})
	t.Cleanup(func() { statsJobStop(t, c) })
	if err := c.Start(time.UTC, 7, 30); err != nil {
		t.Fatalf("Start: %v", err)
	}
	entry, _ := statsJobEntry(t, c)
	entry.WrappedJob.Run()
	if reports.count() != 1 || !errors.Is(reports.last(t).Err, service.ErrTrafficCycleLifecycleUnproven) || reports.last(t).Result.Succeeded {
		t.Fatalf("refusal report = %+v count=%d", reports.last(t), reports.count())
	}
	statsJobRequireUsage(t, db, row.Id, 0, 0, "refusal no usage")
	statsJobRequireHistory(t, db, row.Id, row.Name, 0, 0, "refusal no history")
	if tracker.TrafficBatchMode() {
		t.Fatal("refusal switched tracker into batch mode")
	}
	if stats := tracker.GetStats(); len(*stats) == 0 {
		t.Fatal("refusal drained legacy tracker counters")
	}
	t.Logf("CRON_PERSISTENT_STATS_REFUSAL reported=true legacy_drain=false usage=0/0")
}
