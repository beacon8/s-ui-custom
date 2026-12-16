package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/jackc/pgx/v5/pgconn"

	"gorm.io/gorm"
)

const (
	coordWaitLimit = 4 * time.Second
	// Keep cleanup beyond the test database's local SQL waits: PG lock_timeout
	// is capped at 3s by coordSetupBackend and SQLite's test DSN busy_timeout is
	// 10s, so a released barrier cannot leave a driver call blocked forever.
	coordCleanupLimit = 12 * time.Second
)

func coordClearHooks() {
	clientLegacySaveBeforeNameLockHook = nil
	clientLegacySaveAfterNameCheckHook = nil
	clientSingleAfterNameCheckHook = nil
	clientSingleBeforeNameLockHook = nil
	clientSingleBeforeRowLockHook = nil
	clientBatchBeforeNameLockHook = nil
	clientBatchCreateAfterNameCheckHook = nil
	importBeforeNameLockHook = nil
	importAfterNameCheckHook = nil
	coreApplyCommitHook = nil
}

// coordSetupBackend initializes the isolated backend and, for PostgreSQL,
// caps SQL waits on this temporary test database only. Production code keeps
// its own timeouts; these limits keep a failed test from wedging the driver.
func coordSetupBackend(t *testing.T) (*gorm.DB, bool) {
	t.Helper()
	db := clientPageSetup(t)
	if db.Dialector.Name() != "postgres" {
		return db, false
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	var dbName string
	if err := db.Raw("SELECT current_database()").Scan(&dbName).Error; err != nil {
		t.Fatalf("read test database name: %v", err)
	}
	quoted := `"` + strings.ReplaceAll(dbName, `"`, `""`) + `"`
	for _, stmt := range []string{
		fmt.Sprintf(`ALTER DATABASE %s SET statement_timeout = '5s'`, quoted),
		fmt.Sprintf(`ALTER DATABASE %s SET lock_timeout = '3s'`, quoted),
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("configure test database %s: %v", dbName, err)
		}
	}
	// Close idle pool connections so subsequent sessions inherit the limits.
	sqlDB.SetMaxIdleConns(0)
	sqlDB.SetMaxIdleConns(2)
	var statementTimeout, lockTimeout string
	if err := db.Raw("SHOW statement_timeout").Scan(&statementTimeout).Error; err != nil {
		t.Fatalf("read test statement_timeout: %v", err)
	}
	if err := db.Raw("SHOW lock_timeout").Scan(&lockTimeout).Error; err != nil {
		t.Fatalf("read test lock_timeout: %v", err)
	}
	if statementTimeout != "5s" || lockTimeout != "3s" {
		t.Fatalf("temporary PG database timeouts = %q/%q, want 5s/3s", statementTimeout, lockTimeout)
	}
	return db, true
}

// ---- bounded barriers and scenario lifecycle ------------------------------

type coordGate struct {
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func newCoordGate() *coordGate {
	return &coordGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *coordGate) Enter() {
	g.enterOnce.Do(func() { close(g.entered) })
	<-g.release
}

func (g *coordGate) Release() {
	g.releaseOnce.Do(func() { close(g.release) })
}

type coordPendingWait struct {
	label string
	done  <-chan struct{}
}

type coordScenario struct {
	t             *testing.T
	db            *gorm.DB
	isPG          bool
	gates         []*coordGate
	pending       []coordPendingWait
	preCleanups   []func() error
	postCleanups  []func() error
	sqliteObs     *coordSQLiteBeginObserver
	sqliteRestore func() error
	finished      bool
}

func newCoordScenario(t *testing.T, db *gorm.DB) (*coordScenario, error) {
	t.Helper()
	coordClearHooks()
	sc := &coordScenario{t: t, db: db, isPG: db.Dialector.Name() == "postgres"}
	if !sc.isPG {
		obs, restore, err := coordInstallSQLiteObserver(db)
		if err != nil {
			return nil, err
		}
		sc.sqliteObs = obs
		sc.sqliteRestore = restore
	}
	return sc, nil
}

func (sc *coordScenario) NewGate() *coordGate {
	g := newCoordGate()
	sc.gates = append(sc.gates, g)
	return g
}

func (sc *coordScenario) AddPreCleanup(fn func() error) {
	sc.preCleanups = append(sc.preCleanups, fn)
}

func (sc *coordScenario) AddPostCleanup(fn func() error) {
	sc.postCleanups = append(sc.postCleanups, fn)
}

func (sc *coordScenario) trackPending(label string, done <-chan struct{}) {
	sc.pending = append(sc.pending, coordPendingWait{label: label, done: done})
}

func (sc *coordScenario) finish() error {
	if sc.finished {
		return nil
	}
	sc.finished = true
	var errs []error
	for _, g := range sc.gates {
		g.Release()
	}
	for _, fn := range sc.preCleanups {
		if err := fn(); err != nil {
			errs = append(errs, fmt.Errorf("pre-cleanup: %w", err))
		}
	}
	deadline := time.Now().Add(coordCleanupLimit)
	for _, p := range sc.pending {
		if err := coordWaitDone(p.done, p.label, deadline); err != nil {
			errs = append(errs, err)
		}
	}
	for i := len(sc.postCleanups) - 1; i >= 0; i-- {
		if err := sc.postCleanups[i](); err != nil {
			errs = append(errs, fmt.Errorf("post-cleanup: %w", err))
		}
	}
	if sc.sqliteRestore != nil {
		if err := sc.sqliteRestore(); err != nil {
			errs = append(errs, fmt.Errorf("restore SQLite observer: %w", err))
		}
	}
	coordClearHooks()
	return errors.Join(errs...)
}

func coordWaitDone(done <-chan struct{}, label string, deadline time.Time) error {
	remaining := time.Until(deadline)
	if remaining < 0 {
		remaining = 0
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("cleanup timed out waiting for %s", label)
	}
}

// coordRunScenarioRaw returns both the scenario failure and any cleanup
// failure without marking the test failed, so the fault sample can assert
// bounded recovery before a normal pair runs in the same process.
func coordRunScenarioRaw(t *testing.T, db *gorm.DB, fn func(*coordScenario) error) (firstErr, cleanupErr error) {
	t.Helper()
	sc, err := newCoordScenario(t, db)
	if err != nil {
		return err, nil
	}
	done := false
	defer func() {
		if done {
			return
		}
		r := recover()
		ce := sc.finish()
		if r != nil {
			if ce != nil {
				panic(fmt.Sprintf("coordination scenario panicked: %v; cleanup failed: %v", r, ce))
			}
			panic(r)
		}
		if ce != nil {
			t.Errorf("coordination cleanup after fatal: %v", ce)
		}
	}()
	firstErr = fn(sc)
	cleanupErr = sc.finish()
	done = true
	return firstErr, cleanupErr
}

func coordRunScenario(t *testing.T, db *gorm.DB, fn func(*coordScenario) error) {
	t.Helper()
	firstErr, cleanupErr := coordRunScenarioRaw(t, db, fn)
	if firstErr != nil && cleanupErr != nil {
		t.Fatalf("scenario failed: %v; cleanup failed: %v", firstErr, cleanupErr)
	}
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	if cleanupErr != nil {
		t.Fatalf("scenario cleanup failed: %v", cleanupErr)
	}
}

func (sc *coordScenario) WaitGate(g *coordGate, done <-chan struct{}, label string) error {
	timer := time.NewTimer(coordWaitLimit)
	defer timer.Stop()
	select {
	case <-g.entered:
		return nil
	case <-done:
		return fmt.Errorf("%s exited before reaching the coordination barrier", label)
	case <-timer.C:
		return fmt.Errorf("timed out waiting for %s to reach the coordination barrier", label)
	}
}

// ---- futures without t.Fatal inside worker goroutines ---------------------

type coordFuture[T any] struct {
	label   string
	done    chan struct{}
	value   T
	waitErr error
}

func coordStart[T any](sc *coordScenario, label string, fn func() (T, error)) *coordFuture[T] {
	f := &coordFuture[T]{label: label, done: make(chan struct{})}
	sc.trackPending(label, f.done)
	go func() {
		defer close(f.done)
		defer func() {
			if r := recover(); r != nil {
				f.waitErr = fmt.Errorf("%s panicked: %v", label, r)
			}
		}()
		f.value, f.waitErr = fn()
	}()
	return f
}

func (f *coordFuture[T]) wait() (T, error) {
	timer := time.NewTimer(coordWaitLimit)
	defer timer.Stop()
	select {
	case <-f.done:
		if f.waitErr != nil {
			var zero T
			return zero, f.waitErr
		}
		return f.value, nil
	case <-timer.C:
		var zero T
		return zero, fmt.Errorf("timed out waiting for %s", f.label)
	}
}

type coordLegacyOutcome struct{ err error }
type coordNewAPIOutcome struct {
	res *ClientWriteResult
	ce  *ClientResourceError
}
type coordImportOutcome struct {
	res *ImportResult
	err *ImportError
}

func (sc *coordScenario) StartLegacy(act string, payload json.RawMessage) *coordFuture[coordLegacyOutcome] {
	return coordStart(sc, "legacy "+act, func() (coordLegacyOutcome, error) {
		_, err := (&ConfigService{}).Save("clients", act, payload, "", "admin", "panel.example")
		return coordLegacyOutcome{err: err}, nil
	})
}

func (sc *coordScenario) StartNewCreate(payload json.RawMessage) *coordFuture[coordNewAPIOutcome] {
	return coordStart(sc, "new API create", func() (coordNewAPIOutcome, error) {
		res, ce := (&ClientResourceService{}).CreateClient(payload, "admin")
		return coordNewAPIOutcome{res: res, ce: ce}, nil
	})
}

func (sc *coordScenario) StartNewDelete(id uint) *coordFuture[coordNewAPIOutcome] {
	return coordStart(sc, "new API delete", func() (coordNewAPIOutcome, error) {
		res, ce := (&ClientResourceService{}).DeleteClient(id, "admin")
		return coordNewAPIOutcome{res: res, ce: ce}, nil
	})
}

func (sc *coordScenario) StartImport(req *ImportRequest, idemKey string) *coordFuture[coordImportOutcome] {
	return coordStart(sc, "import", func() (coordImportOutcome, error) {
		res, ierr := (&ImportService{}).Import(req, "admin", idemKey, "panel.example")
		return coordImportOutcome{res: res, err: ierr}, nil
	})
}

func coordExpectLegacyOK(out coordLegacyOutcome, label string) error {
	if out.err != nil {
		return fmt.Errorf("%s: %v", label, out.err)
	}
	return nil
}

func coordExpectLegacyContains(out coordLegacyOutcome, substr, label string) error {
	if out.err == nil || !strings.Contains(out.err.Error(), substr) {
		return fmt.Errorf("%s = %v, want error containing %q", label, out.err, substr)
	}
	return nil
}

func coordExpectNewOK(out coordNewAPIOutcome, label string) error {
	if out.ce != nil || out.res == nil {
		return fmt.Errorf("%s: res=%+v err=%+v", label, out.res, out.ce)
	}
	return nil
}

func coordExpectNewCode(out coordNewAPIOutcome, code, label string) error {
	if out.ce == nil || out.ce.Code != code {
		return fmt.Errorf("%s = %+v, want code %s", label, out.ce, code)
	}
	return nil
}

func coordExpectImportOK(out coordImportOutcome, label string) error {
	if out.err != nil || out.res == nil {
		return fmt.Errorf("%s: res=%+v err=%+v", label, out.res, out.err)
	}
	return nil
}

func coordExpectImportCode(out coordImportOutcome, code, label string) error {
	if out.err == nil || out.err.Code != code {
		return fmt.Errorf("%s = %+v, want code %s", label, out.err, code)
	}
	return nil
}

// ---- payloads built before goroutines start -------------------------------

func coordJSONRaw(v any) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func coordClientPayload(id uint, name string) (json.RawMessage, error) {
	m := map[string]any{
		"name": name, "enable": true, "remark": "coord",
		"config":   map[string]any{"mixed": map[string]any{"username": name, "password": "pw"}},
		"inbounds": []uint{}, "links": []map[string]string{},
	}
	if id != 0 {
		m["id"] = id
	}
	return coordJSONRaw(m)
}

func coordDeleteEditPayload(id uint, name string) (json.RawMessage, error) {
	return coordJSONRaw(map[string]any{
		"id": id, "name": name, "enable": true, "up": 1, "down": 2,
		"config":   map[string]any{"mixed": map[string]any{"username": name, "password": "pw"}},
		"inbounds": []uint{}, "links": []map[string]string{},
	})
}

func coordNewCreatePayload(name string) (json.RawMessage, error) {
	return coordJSONRaw(map[string]any{
		"name": name, "enable": true, "remark": "new-api",
		"config": map[string]any{"mixed": map[string]any{"username": name, "password": "pw"}},
	})
}

func coordImportRequest(inboundID uint, prefix string) *ImportRequest {
	start, width := 1, 3
	enable := true
	volumeGiB := 1.0
	line := "192.0.2.10:1080:coord-user:coord-pass"
	return &ImportRequest{
		Prefix: prefix, StartID: &start, IDWidth: &width,
		InboundIDs: []uint{inboundID}, DefaultProtocol: "socks5",
		ClientDefaults: &ImportClientDefault{Enable: &enable, VolumeGiB: &volumeGiB},
		Nodes:          []ImportNodeInput{{Raw: &line, Line: intPtr(1)}},
	}
}

func coordCount(db *gorm.DB, table string, where string, args ...any) (int64, error) {
	var n int64
	q := db.Table(table)
	if where != "" {
		q = q.Where(where, args...)
	}
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

func coordRequireCount(db *gorm.DB, table, where string, want int64, label string, args ...any) error {
	got, err := coordCount(db, table, where, args...)
	if err != nil {
		return fmt.Errorf("%s count: %w", label, err)
	}
	if got != want {
		return fmt.Errorf("%s = %d, want %d", label, got, want)
	}
	return nil
}

type coordImportState struct {
	Client      int64
	Outbound    int64
	Binding     int64
	Usage       int64
	Group       int64
	Member      int64
	Batch       int64
	ImportAudit int64
	CreateAudit int64
}

func coordRequireImportState(db *gorm.DB, clientName, outboundTag, groupName, idemKey string, want coordImportState) error {
	like := "%" + clientName + "%"
	checks := []struct {
		table, where string
		args         []any
		want         int64
		label        string
	}{
		{"clients", "name = ?", []any{clientName}, want.Client, "clients " + clientName},
		{"outbounds", "tag = ?", []any{outboundTag}, want.Outbound, "outbounds " + outboundTag},
		{"client_egress_bindings", "client_id IN (SELECT id FROM clients WHERE name = ?)", []any{clientName}, want.Binding, "bindings " + clientName},
		{"client_usage", "client_id IN (SELECT id FROM clients WHERE name = ?)", []any{clientName}, want.Usage, "usage " + clientName},
		{"subscription_groups", "name = ?", []any{groupName}, want.Group, "subscription groups " + groupName},
		{"subscription_members", "client_id IN (SELECT id FROM clients WHERE name = ?)", []any{clientName}, want.Member, "subscription members " + clientName},
		{"changes", "key = ? AND action = ? AND obj LIKE ?", []any{"clients", "import", like}, want.ImportAudit, "import audit " + clientName},
		{"changes", "key = ? AND action = ? AND obj LIKE ?", []any{"clients", "create", like}, want.CreateAudit, "create audit " + clientName},
	}
	if idemKey != "" {
		checks = append(checks, struct {
			table, where string
			args         []any
			want         int64
			label        string
		}{"import_batches", "idem_key = ?", []any{idemKey}, want.Batch, "import batches " + idemKey})
	}
	for _, c := range checks {
		if err := coordRequireCount(db, c.table, c.where, c.want, c.label, c.args...); err != nil {
			return err
		}
	}
	return nil
}

// ---- SQLite BEGIN arrival observer (test-only wrapper) --------------------

type coordSQLiteBeginObserver struct {
	db       *sql.DB
	mu       sync.Mutex
	attempts int
}

func (o *coordSQLiteBeginObserver) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	o.mu.Lock()
	o.attempts++
	o.mu.Unlock()
	return o.db.BeginTx(ctx, opts)
}

func (o *coordSQLiteBeginObserver) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return o.db.PrepareContext(ctx, query)
}

func (o *coordSQLiteBeginObserver) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return o.db.ExecContext(ctx, query, args...)
}

func (o *coordSQLiteBeginObserver) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return o.db.QueryContext(ctx, query, args...)
}

func (o *coordSQLiteBeginObserver) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return o.db.QueryRowContext(ctx, query, args...)
}

func (o *coordSQLiteBeginObserver) GetDBConn() (*sql.DB, error) { return o.db, nil }
func (o *coordSQLiteBeginObserver) Ping() error                 { return o.db.Ping() }

func (o *coordSQLiteBeginObserver) Attempts() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.attempts
}

func coordInstallSQLiteObserver(db *gorm.DB) (*coordSQLiteBeginObserver, func() error, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return nil, nil, err
	}
	gdb := database.GetDB()
	if gdb == nil || gdb.Config == nil || gdb.Statement == nil {
		return nil, nil, errors.New("database is not initialized")
	}
	obs := &coordSQLiteBeginObserver{db: sqlDB}
	prevConnPool := gdb.ConnPool
	prevConfigPool := gdb.Config.ConnPool
	prevStmtPool := gdb.Statement.ConnPool
	gdb.ConnPool = obs
	gdb.Config.ConnPool = obs
	gdb.Statement.ConnPool = obs
	restore := func() error {
		gdb.ConnPool = prevConnPool
		gdb.Config.ConnPool = prevConfigPool
		gdb.Statement.ConnPool = prevStmtPool
		return nil
	}
	return obs, restore, nil
}

type coordSQLiteProbe struct {
	sc       *coordScenario
	attempts int
	inUse    int
}

func (sc *coordScenario) newSQLiteProbe() (*coordSQLiteProbe, error) {
	if sc.sqliteObs == nil {
		return nil, errors.New("SQLite BEGIN observer is not installed")
	}
	stats, err := coordSQLStats(sc.db)
	if err != nil {
		return nil, err
	}
	return &coordSQLiteProbe{sc: sc, attempts: sc.sqliteObs.Attempts(), inUse: stats.InUse}, nil
}

func (p *coordSQLiteProbe) waitBlocked(done <-chan struct{}, label string) error {
	deadline := time.Now().Add(coordWaitLimit)
	var lastAttempts int
	var lastInUse int
	for {
		lastAttempts = p.sc.sqliteObs.Attempts()
		stats, err := coordSQLStats(p.sc.db)
		if err != nil {
			return err
		}
		lastInUse = stats.InUse
		if lastAttempts > p.attempts && lastInUse > p.inUse {
			select {
			case <-done:
				return fmt.Errorf("%s finished before the SQLite BEGIN barrier", label)
			default:
				p.sc.t.Logf("SQLite BEGIN arrival barrier: %s begin attempts %d->%d inUse %d->%d (claims BEGIN write serialization and final business state only)", label, p.attempts, lastAttempts, p.inUse, lastInUse)
				return nil
			}
		}
		select {
		case <-done:
			return fmt.Errorf("%s finished before reaching the SQLite BEGIN barrier", label)
		default:
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s to enter SQLite BEGIN (attempts=%d/%d inUse=%d/%d)", label, lastAttempts, p.attempts, lastInUse, p.inUse)
		}
		runtime.Gosched()
	}
}

func coordSQLStats(db *gorm.DB) (sql.DBStats, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return sql.DBStats{}, err
	}
	return sqlDB.Stats(), nil
}

// ---- PostgreSQL exact lock wait evidence ----------------------------------

func coordNameLockSQL() string {
	return fmt.Sprintf("pg_advisory_xact_lock(%d)", clientNameWriteLockKey)
}

func coordPGNameLockHolders(db *gorm.DB) ([]int, error) {
	var rows []struct {
		PID int `gorm:"column:pid"`
	}
	err := db.Raw(`
SELECT l.pid AS pid
FROM pg_locks l
JOIN pg_stat_activity a ON a.pid = l.pid
WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
  AND ((l.classid::bigint << 32) | l.objid::bigint) = ?
  AND a.datname = current_database()`, clientNameWriteLockKey).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("observe PG name lock holders: %w", err)
	}
	out := make([]int, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.PID)
	}
	return out, nil
}

func coordPGNameLockHolder(db *gorm.DB) (int, error) {
	pids, err := coordPGNameLockHolders(db)
	if err != nil {
		return 0, err
	}
	if len(pids) != 1 {
		return 0, fmt.Errorf("PG name lock key %d holders = %v, want exactly 1", clientNameWriteLockKey, pids)
	}
	return pids[0], nil
}

type coordPGNameLockWait struct {
	WaiterPID     int    `gorm:"column:waiter_pid"`
	HolderPID     int    `gorm:"column:holder_pid"`
	WaitEventType string `gorm:"column:wait_event_type"`
	WaitEvent     string `gorm:"column:wait_event"`
	Query         string `gorm:"column:query"`
}

func coordPGWaitNameLockWait(db *gorm.DB, holderPID int, waiterDone <-chan struct{}) (coordPGNameLockWait, error) {
	var ev coordPGNameLockWait
	deadline := time.Now().Add(coordWaitLimit)
	for {
		select {
		case <-waiterDone:
			return ev, fmt.Errorf("waiter finished before PG name-lock wait was observed (holder pid=%d key=%d)", holderPID, clientNameWriteLockKey)
		default:
		}
		var rows []coordPGNameLockWait
		err := db.Raw(`
SELECT w.pid AS waiter_pid, h.pid AS holder_pid,
       a.wait_event_type AS wait_event_type, a.wait_event AS wait_event, a.query AS query
FROM pg_locks w
JOIN pg_stat_activity a ON a.pid = w.pid
JOIN pg_locks h ON h.locktype = 'advisory' AND h.granted AND h.objsubid = 1
  AND ((h.classid::bigint << 32) | h.objid::bigint) = ?
  AND h.pid = ?
  AND h.pid = ANY(pg_blocking_pids(w.pid))
WHERE a.datname = current_database()
  AND a.wait_event_type = 'Lock' AND a.wait_event = 'advisory'
  AND w.pid <> h.pid
  AND w.locktype = 'advisory' AND NOT w.granted AND w.objsubid = 1
  AND ((w.classid::bigint << 32) | w.objid::bigint) = ?
  AND a.query ILIKE '%pg_advisory_xact_lock%'`,
			clientNameWriteLockKey, holderPID, clientNameWriteLockKey).Scan(&rows).Error
		if err != nil {
			return ev, fmt.Errorf("observe PG name-lock wait: %w", err)
		}
		if len(rows) > 1 {
			return ev, fmt.Errorf("PG name-lock waiters blocked by pid %d = %d, want 1", holderPID, len(rows))
		}
		if len(rows) == 1 {
			ev = rows[0]
			if ev.WaiterPID <= 0 || ev.WaiterPID == ev.HolderPID || ev.HolderPID != holderPID {
				return ev, fmt.Errorf("unexpected PG name-lock waiter evidence: %+v (expected holder pid %d)", ev, holderPID)
			}
			if ev.WaitEventType != "Lock" || ev.WaitEvent != "advisory" {
				return ev, fmt.Errorf("PG name-lock waiter %d wait = %s/%s, want Lock/advisory", ev.WaiterPID, ev.WaitEventType, ev.WaitEvent)
			}
			if !strings.Contains(strings.ToLower(ev.Query), "pg_advisory_xact_lock") {
				return ev, fmt.Errorf("PG name-lock waiter %d query is not an advisory lock: %q", ev.WaiterPID, ev.Query)
			}
			return ev, nil
		}
		if time.Now().After(deadline) {
			return ev, fmt.Errorf("timed out waiting for PG name-lock waiter blocked by holder pid=%d key=%d", holderPID, clientNameWriteLockKey)
		}
		runtime.Gosched()
	}
}

type coordRowProbe struct {
	sc          *coordScenario
	pgHolderPID int
	pgHolderXID string
	rowID       uint
	sqlite      *coordSQLiteProbe
}

func coordPGHolderXID(db *gorm.DB, holderPID int) (string, error) {
	var rows []struct {
		XID string `gorm:"column:xid"`
	}
	err := db.Raw(`
SELECT transactionid::text AS xid
FROM pg_locks
WHERE pid = ? AND locktype = 'transactionid' AND granted AND mode = 'ExclusiveLock'`, holderPID).Scan(&rows).Error
	if err != nil {
		return "", fmt.Errorf("observe holder pid %d transaction id: %w", holderPID, err)
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("holder pid %d transaction locks = %d, want 1", holderPID, len(rows))
	}
	return rows[0].XID, nil
}

func (sc *coordScenario) ProbeRowHolder(rowID uint, holderTx *gorm.DB) (*coordRowProbe, error) {
	p := &coordRowProbe{sc: sc, rowID: rowID}
	if !sc.isPG {
		probe, err := sc.newSQLiteProbe()
		if err != nil {
			return nil, err
		}
		p.sqlite = probe
		return p, nil
	}
	if holderTx != nil {
		var pid int
		if err := holderTx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			return nil, fmt.Errorf("read holder transaction backend pid: %w", err)
		}
		var xid string
		if err := holderTx.Raw("SELECT txid_current()::text").Scan(&xid).Error; err != nil {
			return nil, fmt.Errorf("read holder transaction id: %w", err)
		}
		p.pgHolderPID = pid
		p.pgHolderXID = xid
	} else {
		pid, err := coordPGNameLockHolder(sc.db)
		if err != nil {
			return nil, err
		}
		xid, err := coordPGHolderXID(sc.db, pid)
		if err != nil {
			return nil, err
		}
		p.pgHolderPID = pid
		p.pgHolderXID = xid
	}
	locked, err := coordRowLocked(sc.db, rowID)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, fmt.Errorf("holder pid %d does not hold client row %d", p.pgHolderPID, rowID)
	}
	sc.t.Logf("PG row lock evidence: holder pid=%d xid=%s row=%d blocked NOWAIT with SQLSTATE 55P03", p.pgHolderPID, p.pgHolderXID, rowID)
	return p, nil
}

func (p *coordRowProbe) WaitBlocked(waiterDone <-chan struct{}, label string) error {
	if !p.sc.isPG {
		return p.sqlite.waitBlocked(waiterDone, label)
	}
	deadline := time.Now().Add(coordWaitLimit)
	for {
		select {
		case <-waiterDone:
			return fmt.Errorf("%s finished before PG row-lock wait was observed (holder pid=%d row=%d)", label, p.pgHolderPID, p.rowID)
		default:
		}
		var rows []struct {
			WaiterPID     int    `gorm:"column:waiter_pid"`
			HolderPID     int    `gorm:"column:holder_pid"`
			HolderXID     string `gorm:"column:holder_xid"`
			WaitEventType string `gorm:"column:wait_event_type"`
			WaitEvent     string `gorm:"column:wait_event"`
			Query         string `gorm:"column:query"`
		}
		err := p.sc.db.Raw(`
SELECT w.pid AS waiter_pid, h.pid AS holder_pid, w.transactionid::text AS holder_xid,
       a.wait_event_type AS wait_event_type, a.wait_event AS wait_event, a.query AS query
FROM pg_locks w
JOIN pg_stat_activity a ON a.pid = w.pid
JOIN pg_locks h ON h.pid = ? AND h.locktype = 'transactionid' AND h.granted AND h.mode = 'ExclusiveLock'
  AND h.transactionid::text = ?
  AND h.pid = ANY(pg_blocking_pids(w.pid))
WHERE a.datname = current_database()
  AND a.wait_event_type = 'Lock' AND a.wait_event = 'transactionid'
  AND w.locktype = 'transactionid' AND NOT w.granted AND w.mode = 'ShareLock'
  AND w.transactionid::text = ?
  AND w.pid <> h.pid
  AND a.query ILIKE '%FROM "clients"%' AND a.query ILIKE '%FOR UPDATE%'`,
			p.pgHolderPID, p.pgHolderXID, p.pgHolderXID).Scan(&rows).Error
		if err != nil {
			return fmt.Errorf("%s: observe PG row-lock wait: %w", label, err)
		}
		if len(rows) > 1 {
			return fmt.Errorf("%s: PG row-lock waiters blocked by pid %d = %d, want 1", label, p.pgHolderPID, len(rows))
		}
		if len(rows) == 1 {
			row := rows[0]
			if row.WaiterPID <= 0 || row.WaiterPID == row.HolderPID || row.HolderPID != p.pgHolderPID || row.HolderXID != p.pgHolderXID {
				return fmt.Errorf("%s: unexpected PG row-lock waiter evidence: %+v", label, row)
			}
			if row.WaitEventType != "Lock" || row.WaitEvent != "transactionid" {
				return fmt.Errorf("%s: PG row-lock waiter %d wait = %s/%s, want Lock/transactionid", label, row.WaiterPID, row.WaitEventType, row.WaitEvent)
			}
			if !strings.Contains(row.Query, `"clients"`) || !strings.Contains(strings.ToUpper(row.Query), "FOR UPDATE") {
				return fmt.Errorf("%s: PG row-lock waiter %d query is not a client row lock: %q", label, row.WaiterPID, row.Query)
			}
			p.sc.t.Logf("%s: PG row-lock wait evidence holder pid=%d xid=%s waiter pid=%d row=%d wait=%s/%s", label, row.HolderPID, row.HolderXID, row.WaiterPID, p.rowID, row.WaitEventType, row.WaitEvent)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s: timed out waiting for PG row-lock waiter blocked by holder pid=%d xid=%s row=%d", label, p.pgHolderPID, p.pgHolderXID, p.rowID)
		}
		runtime.Gosched()
	}
}

func coordRowLocked(db *gorm.DB, id uint) (bool, error) {
	tx := db.Begin()
	if tx.Error != nil {
		return false, fmt.Errorf("begin NOWAIT lock observation: %w", tx.Error)
	}
	defer tx.Rollback()
	var got uint
	err := tx.Raw("SELECT id FROM clients WHERE id = ? FOR UPDATE NOWAIT", id).Scan(&got).Error
	if err == nil {
		return false, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return true, nil
	}
	return false, fmt.Errorf("client row %d NOWAIT observation: unexpected error (only SQLSTATE 55P03 counts as locked): %w", id, err)
}

func coordRequireRowLocked(db *gorm.DB, id uint) error {
	locked, err := coordRowLocked(db, id)
	if err != nil {
		return err
	}
	if !locked {
		return fmt.Errorf("client row %d is not locked (NOWAIT succeeded)", id)
	}
	return nil
}

// ---- probes shared by name-lock and row-lock scenarios --------------------

type coordNameProbe struct {
	sc          *coordScenario
	pgHolderPID int
	sqlite      *coordSQLiteProbe
}

func (sc *coordScenario) ProbeNameHolder() (*coordNameProbe, error) {
	p := &coordNameProbe{sc: sc}
	if sc.isPG {
		pid, err := coordPGNameLockHolder(sc.db)
		if err != nil {
			return nil, err
		}
		p.pgHolderPID = pid
		sc.t.Logf("PG name-lock holder evidence: key=%d pid=%d", clientNameWriteLockKey, pid)
		return p, nil
	}
	sqlite, err := sc.newSQLiteProbe()
	if err != nil {
		return nil, err
	}
	p.sqlite = sqlite
	return p, nil
}

func (p *coordNameProbe) WaitBlocked(waiterDone <-chan struct{}, label string) error {
	if !p.sc.isPG {
		return p.sqlite.waitBlocked(waiterDone, label)
	}
	ev, err := coordPGWaitNameLockWait(p.sc.db, p.pgHolderPID, waiterDone)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	p.sc.t.Logf("%s: PG name-lock wait evidence key=%d holder pid=%d waiter pid=%d wait=%s/%s", label, clientNameWriteLockKey, ev.HolderPID, ev.WaiterPID, ev.WaitEventType, ev.WaitEvent)
	return nil
}

// ---- tests ----------------------------------------------------------------

func TestLegacySaveNewAndNewAPICreateNameCoordination(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, _ := coordSetupBackend(t)
		seedBatchFixtures(t, db)
		t.Cleanup(coordClearHooks)

		// Direction 1: new API holds the name lock (paused after validation);
		// legacy ConfigService.Save("clients","new") must wait, then reject.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			apiPayload, err := coordNewCreatePayload("coord-old-new-1")
			if err != nil {
				return err
			}
			legacyPayload, err := coordClientPayload(0, "coord-old-new-1")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientSingleAfterNameCheckHook = func() { gate.Enter() }
			holder := sc.StartNewCreate(apiPayload)
			if err := sc.WaitGate(gate, holder.done, "new API create after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartLegacy("new", legacyPayload)
			if err := probe.WaitBlocked(waiter.done, "legacy new"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewOK(holderOut, "new API create"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyContains(waiterOut, "already in use", "legacy new against existing new-API name"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "clients named coord-old-new-1", "coord-old-new-1"); err != nil {
				return err
			}
			return coordRequireImportState(db, "coord-old-new-1", "out-coord-old-new-1", "coord-old-new-1", "", coordImportState{
				Client: 1, Usage: 1, CreateAudit: 1,
			})
		})

		// Direction 2: legacy Save holds the lock (paused after validation);
		// new API create must wait, then get NAME_CONFLICT.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			legacyPayload, err := coordClientPayload(0, "coord-new-old-2")
			if err != nil {
				return err
			}
			apiPayload, err := coordNewCreatePayload("coord-new-old-2")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientLegacySaveAfterNameCheckHook = func(act string) {
				if act == "new" {
					gate.Enter()
				}
			}
			holder := sc.StartLegacy("new", legacyPayload)
			if err := sc.WaitGate(gate, holder.done, "legacy new after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartNewCreate(apiPayload)
			if err := probe.WaitBlocked(waiter.done, "new API create"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyOK(holderOut, "legacy new"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewCode(waiterOut, "NAME_CONFLICT", "new API against legacy name"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "clients named coord-new-old-2", "coord-new-old-2"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 1, "legacy new audit", "clients", "new", "%coord-new-old-2%"); err != nil {
				return err
			}
			return coordRequireImportState(db, "coord-new-old-2", "out-coord-new-old-2", "coord-new-old-2", "", coordImportState{Client: 1, Usage: 1})
		})
	})
}

func TestLegacySaveRenameDeleteAndRollbackCoordination(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, _ := coordSetupBackend(t)
		seedBatchFixtures(t, db)
		t.Cleanup(coordClearHooks)

		// Legacy edit rename paused after validation; new API create target name
		// must wait and conflict.
		a := seedBatchClient(t, db, "coord-rename-old-a", "rcx", 0, 0, nil)
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			editPayload, err := coordClientPayload(a.Id, "coord-rename-target-a")
			if err != nil {
				return err
			}
			newPayload, err := coordNewCreatePayload("coord-rename-target-a")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientLegacySaveAfterNameCheckHook = func(act string) {
				if act == "edit" {
					gate.Enter()
				}
			}
			holder := sc.StartLegacy("edit", editPayload)
			if err := sc.WaitGate(gate, holder.done, "legacy edit after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			if sc.isPG {
				if err := coordRequireRowLocked(db, a.Id); err != nil {
					return err
				}
			}
			waiter := sc.StartNewCreate(newPayload)
			if err := probe.WaitBlocked(waiter.done, "new API create against legacy rename"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyOK(holderOut, "legacy rename"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewCode(waiterOut, "NAME_CONFLICT", "new API create against renamed target"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "clients named coord-rename-target-a", "coord-rename-target-a"); err != nil {
				return err
			}
			return coordRequireCount(db, "clients", "id = ? AND name = ?", 1, "renamed source row a", a.Id, "coord-rename-target-a")
		})

		// New API create holds name lock; legacy edit rename must wait then fail
		// and leave the source row intact.
		b := seedBatchClient(t, db, "coord-rename-old-b", "rcx", 0, 0, nil)
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			newPayload, err := coordNewCreatePayload("coord-rename-target-b")
			if err != nil {
				return err
			}
			editPayload, err := coordClientPayload(b.Id, "coord-rename-target-b")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientSingleAfterNameCheckHook = func() { gate.Enter() }
			holder := sc.StartNewCreate(newPayload)
			if err := sc.WaitGate(gate, holder.done, "new API create after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartLegacy("edit", editPayload)
			if err := probe.WaitBlocked(waiter.done, "legacy edit rename"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewOK(holderOut, "new API create"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyContains(waiterOut, "already in use", "legacy rename conflict error"); err != nil {
				return err
			}
			var bAfter model.Client
			if err := db.First(&bAfter, b.Id).Error; err != nil || bAfter.Name != "coord-rename-old-b" {
				return fmt.Errorf("legacy rename rollback left b=%+v err=%v", bAfter, err)
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "clients named coord-rename-target-b", "coord-rename-target-b"); err != nil {
				return err
			}
			return coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 0, "failed legacy rename audit", "clients", "edit", "%coord-rename-target-b%")
		})

		// Legacy edit missing/concurrently deleted row must not resurrect even
		// when payload carries nonzero traffic counters (old GORM Save path).
		c := seedBatchClient(t, db, "coord-deleted", "rcx", 0, 0, nil)
		deletePayload, deletePayloadErr := coordDeleteEditPayload(c.Id, "coord-deleted")
		if deletePayloadErr != nil {
			t.Fatal(deletePayloadErr)
		}
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			delTx := db.Begin()
			if delTx.Error != nil {
				return delTx.Error
			}
			delCommitted := false
			sc.AddPreCleanup(func() error {
				if delCommitted {
					return nil
				}
				if err := delTx.Rollback().Error; err != nil && !errors.Is(err, sql.ErrTxDone) {
					return err
				}
				return nil
			})
			if err := delTx.Where("id = ?", c.Id).Delete(&model.Client{}).Error; err != nil {
				return err
			}
			probe, err := sc.ProbeRowHolder(c.Id, delTx)
			if err != nil {
				return err
			}
			waiter := sc.StartLegacy("edit", deletePayload)
			if err := probe.WaitBlocked(waiter.done, "legacy edit after concurrent delete"); err != nil {
				return err
			}
			if err := delTx.Commit().Error; err != nil {
				return err
			}
			delCommitted = true
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if waiterOut.err == nil {
				return errors.New("legacy edit on concurrently deleted client succeeded")
			}
			if err := coordRequireCount(db, "clients", "id = ?", 0, "deleted client rows", c.Id); err != nil {
				return err
			}
			if err := coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 0, "failed legacy edit audit", "clients", "edit", "%coord-deleted%"); err != nil {
				return err
			}
			return coordRequireCount(db, "client_usage", "client_id = ?", 0, "deleted client usage rows", c.Id)
		})

		// Rolling back the lock holder releases the name lock for a waiting
		// writer; neither old row nor audit changes leak.
		e := seedBatchClient(t, db, "coord-rollback-source", "rcx", 0, 0, nil)
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			editPayload, err := coordClientPayload(e.Id, "coord-rollback-target")
			if err != nil {
				return err
			}
			newPayload, err := coordNewCreatePayload("coord-rollback-target")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientLegacySaveAfterNameCheckHook = func(act string) {
				if act == "edit" {
					gate.Enter()
				}
			}
			holder := sc.StartLegacy("edit", editPayload)
			if err := sc.WaitGate(gate, holder.done, "legacy rollback edit after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartNewCreate(newPayload)
			if err := probe.WaitBlocked(waiter.done, "new API create against rollback holder"); err != nil {
				return err
			}
			coreApplyCommitHook = func(tx *gorm.DB) error {
				return fmt.Errorf("injected legacy coordination commit failure")
			}
			sc.AddPostCleanup(func() error { coreApplyCommitHook = nil; return nil })
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyContains(holderOut, "injected legacy coordination commit failure", "legacy rollback edit"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewOK(waiterOut, "new API create after lock holder rollback"); err != nil {
				return err
			}
			var eAfter model.Client
			if err := db.First(&eAfter, e.Id).Error; err != nil || eAfter.Name != "coord-rollback-source" {
				return fmt.Errorf("rolled-back rename changed source: %+v err=%v", eAfter, err)
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "clients named coord-rollback-target", "coord-rollback-target"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 0, "rolled-back edit audit", "clients", "edit", "%coord-rollback-target%"); err != nil {
				return err
			}
			return coordRequireImportState(db, "coord-rollback-target", "out-coord-rollback-target", "coord-rollback-target", "", coordImportState{
				Client: 1, Usage: 1, CreateAudit: 1,
			})
		})

		// Legacy edit rename vs new API delete: row lock serializes; final
		// state is deleted, never resurrected after GORM Save.
		f := seedBatchClient(t, db, "coord-rename-delete", "rcx", 0, 0, nil)
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			editPayload, err := coordClientPayload(f.Id, "coord-rename-deleted")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientLegacySaveAfterNameCheckHook = func(act string) {
				if act == "edit" {
					gate.Enter()
				}
			}
			holder := sc.StartLegacy("edit", editPayload)
			if err := sc.WaitGate(gate, holder.done, "legacy edit/delete pause"); err != nil {
				return err
			}
			probe, err := sc.ProbeRowHolder(f.Id, nil)
			if err != nil {
				return err
			}
			waiter := sc.StartNewDelete(f.Id)
			if err := probe.WaitBlocked(waiter.done, "new API delete"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyOK(holderOut, "legacy edit rename before delete"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewOK(waiterOut, "new API delete"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "clients", "id = ? OR name = ?", 0, "resurrected client after edit/delete", f.Id, "coord-rename-deleted"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "client_usage", "client_id = ?", 0, "deleted client usage", f.Id); err != nil {
				return err
			}
			if err := coordRequireCount(db, "client_egress_bindings", "client_id = ?", 0, "deleted client bindings", f.Id); err != nil {
				return err
			}
			if err := coordRequireCount(db, "subscription_members", "client_id = ?", 0, "deleted client subscription members", f.Id); err != nil {
				return err
			}
			if err := coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 1, "legacy rename audit", "clients", "edit", "%coord-rename-deleted%"); err != nil {
				return err
			}
			return coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 1, "delete audit", "clients", "delete", "%coord-rename-deleted%")
		})
	})
}

func TestLegacyBulkNameCoordinationAndLockOrder(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, isPG := coordSetupBackend(t)
		seedBatchFixtures(t, db)
		t.Cleanup(coordClearHooks)

		// Legacy addbulk paused after validation holds the name lock; new API
		// create same name must wait and conflict.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			batchPayload, err := coordJSONRaw([]map[string]any{
				{"name": "coord-addbulk-name", "enable": true, "config": map[string]any{"mixed": map[string]any{"username": "coord-addbulk-name", "password": "pw"}}, "inbounds": []uint{}, "links": []map[string]string{}},
			})
			if err != nil {
				return err
			}
			newPayload, err := coordNewCreatePayload("coord-addbulk-name")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientLegacySaveAfterNameCheckHook = func(act string) {
				if act == "addbulk" {
					gate.Enter()
				}
			}
			holder := sc.StartLegacy("addbulk", batchPayload)
			if err := sc.WaitGate(gate, holder.done, "legacy addbulk after validation"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartNewCreate(newPayload)
			if err := probe.WaitBlocked(waiter.done, "new API create against legacy addbulk"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyOK(holderOut, "legacy addbulk"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewCode(waiterOut, "NAME_CONFLICT", "new API against addbulk"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "clients named coord-addbulk-name", "coord-addbulk-name"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 1, "legacy addbulk audit", "clients", "addbulk", "%coord-addbulk-name%"); err != nil {
				return err
			}
			return coordRequireImportState(db, "coord-addbulk-name", "out-coord-addbulk-name", "coord-addbulk-name", "", coordImportState{
				Client: 1, Usage: 1,
			})
		})

		// Legacy full-array editbulk rename paused after validation; new API
		// create target name must wait and conflict.
		row := seedBatchClient(t, db, "coord-bulk-old", "rcx", 0, 0, nil)
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			editBulkPayload, err := coordJSONRaw([]map[string]any{{
				"id": row.Id, "name": "coord-bulk-target", "enable": true,
				"config":   map[string]any{"mixed": map[string]any{"username": "coord-bulk-target", "password": "pw"}},
				"inbounds": []uint{}, "links": []map[string]string{},
			}})
			if err != nil {
				return err
			}
			newPayload, err := coordNewCreatePayload("coord-bulk-target")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientLegacySaveAfterNameCheckHook = func(act string) {
				if act == "editbulk" {
					gate.Enter()
				}
			}
			holder := sc.StartLegacy("editbulk", editBulkPayload)
			if err := sc.WaitGate(gate, holder.done, "legacy editbulk after validation"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartNewCreate(newPayload)
			if err := probe.WaitBlocked(waiter.done, "new API create against legacy editbulk"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyOK(holderOut, "legacy editbulk"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewCode(waiterOut, "NAME_CONFLICT", "new API against editbulk"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "clients named coord-bulk-target", "coord-bulk-target"); err != nil {
				return err
			}
			return coordRequireCount(db, "clients", "id = ? AND name = ?", 1, "bulk edited row", row.Id, "coord-bulk-target")
		})

		// Field-object editbulk (limits only) must not take the name lock.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			rec := &clientPageSQLLogger{}
			prevLogger := db.Logger
			db.Logger = rec
			sc.AddPostCleanup(func() error { db.Logger = prevLogger; return nil })
			partialPayload, err := coordJSONRaw(map[string]any{"ids": []uint{row.Id}, "maxConns": 7})
			if err != nil {
				return err
			}
			if _, err := (&ConfigService{}).Save("clients", "editbulk", partialPayload, "", "admin", "panel.example"); err != nil {
				return fmt.Errorf("partial editbulk: %w", err)
			}
			if strings.Contains(rec.all(), coordNameLockSQL()) {
				return fmt.Errorf("field-only editbulk took the name lock:\n%s", rec.all())
			}
			var got model.Client
			if err := db.First(&got, row.Id).Error; err != nil {
				return err
			}
			if got.MaxConns != 7 {
				return fmt.Errorf("partial editbulk maxConns = %d, want 7", got.MaxConns)
			}
			return nil
		})

		// Full editbulk/row edit: lock target rows in stable ID order before the
		// single name lock and name validation (PG SQL order/lock count).
		if isPG {
			x := seedBatchClient(t, db, "coord-lock-x", "rcx", 0, 0, nil)
			y := seedBatchClient(t, db, "coord-lock-y", "rcx", 0, 0, nil)
			coordRunScenario(t, db, func(sc *coordScenario) error {
				coordClearHooks()
				rec := &clientPageSQLLogger{}
				prev := db.Logger
				db.Logger = rec
				sc.AddPostCleanup(func() error { db.Logger = prev; return nil })
				fullPayload, err := coordJSONRaw([]map[string]any{
					{"id": y.Id, "name": "coord-lock-y", "enable": true, "config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{}},
					{"id": x.Id, "name": "coord-lock-x", "enable": false, "config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{}},
				})
				if err != nil {
					return err
				}
				if _, err := (&ConfigService{}).Save("clients", "editbulk", fullPayload, "", "admin", "panel.example"); err != nil {
					return fmt.Errorf("lock order editbulk: %w", err)
				}
				all := rec.all()
				if n := strings.Count(all, coordNameLockSQL()); n != 1 {
					return fmt.Errorf("full editbulk advisory locks = %d, want 1:\n%s", n, all)
				}
				lockIdx := strings.Index(all, "FOR UPDATE")
				nameIdx := strings.Index(all, coordNameLockSQL())
				if lockIdx < 0 || nameIdx < 0 || lockIdx > nameIdx {
					return fmt.Errorf("row lock must precede name lock: lock=%d name=%d:\n%s", lockIdx, nameIdx, all)
				}
				firstLock := all[:lockIdx]
				lowID, highID := x.Id, y.Id
				if lowID > highID {
					lowID, highID = highID, lowID
				}
				if !strings.Contains(firstLock, fmt.Sprintf("IN (%d,%d)", lowID, highID)) && !strings.Contains(firstLock, fmt.Sprintf("IN (%d, %d)", lowID, highID)) {
					return fmt.Errorf("row lock did not use sorted stable IDs (%d,%d):\n%s", lowID, highID, all)
				}
				singlePayload, err := coordClientPayload(y.Id, "coord-lock-y")
				if err != nil {
					return err
				}
				rec.reset()
				if _, err := (&ConfigService{}).Save("clients", "edit", singlePayload, "", "admin", "panel.example"); err != nil {
					return fmt.Errorf("single edit lock order: %w", err)
				}
				all = rec.all()
				if n := strings.Count(all, coordNameLockSQL()); n != 1 {
					return fmt.Errorf("single edit advisory locks = %d, want 1:\n%s", n, all)
				}
				if strings.Index(all, "FOR UPDATE") < 0 || strings.Index(all, "FOR UPDATE") > strings.Index(all, coordNameLockSQL()) {
					return fmt.Errorf("single edit row lock/name lock order wrong:\n%s", all)
				}
				return nil
			})
		}
	})
}

func TestImportNameCoordinationAndIdempotentRetry(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, isPG := coordSetupBackend(t)
		inbound, _, _, _ := seedBatchFixtures(t, db)
		t.Cleanup(coordClearHooks)

		// New API create holds name lock; import same name must wait and then
		// fail validation without creating outbounds/subscriptions/usage extras.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			apiPayload, err := coordNewCreatePayload("IC-001")
			if err != nil {
				return err
			}
			req := coordImportRequest(inbound.Id, "IC")
			gate := sc.NewGate()
			clientSingleAfterNameCheckHook = func() { gate.Enter() }
			holder := sc.StartNewCreate(apiPayload)
			if err := sc.WaitGate(gate, holder.done, "new API create after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartImport(req, "imp-vs-new-1")
			if err := probe.WaitBlocked(waiter.done, "import against new API create"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewOK(holderOut, "new API create"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectImportCode(waiterOut, "VALIDATION_FAILED", "import against new-API name"); err != nil {
				return err
			}
			return coordRequireImportState(db, "IC-001", "out-IC-001", "IC-1-1", "imp-vs-new-1", coordImportState{
				Client: 1, Usage: 1, CreateAudit: 1,
			})
		})

		// Import paused after prepare (holding name lock); new API create same
		// name must wait, then NAME_CONFLICT.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			req := coordImportRequest(inbound.Id, "IC2")
			newPayload, err := coordNewCreatePayload("IC2-001")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			importAfterNameCheckHook = func() { gate.Enter() }
			holder := sc.StartImport(req, "imp-hold-2")
			if err := sc.WaitGate(gate, holder.done, "import after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartNewCreate(newPayload)
			if err := probe.WaitBlocked(waiter.done, "new API create against import"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectImportOK(holderOut, "import hold"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewCode(waiterOut, "NAME_CONFLICT", "new API against import name"); err != nil {
				return err
			}
			return coordRequireImportState(db, "IC2-001", "out-IC2-001", "IC2-1-1", "imp-hold-2", coordImportState{
				Client: 1, Outbound: 1, Binding: 1, Usage: 1, Group: 1, Member: 1, Batch: 1, ImportAudit: 1,
			})
		})

		// Legacy Save new holds name lock; import prefix colliding with it waits
		// then validation-fails.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			legacyPayload, err := coordClientPayload(0, "IC3-001")
			if err != nil {
				return err
			}
			req := coordImportRequest(inbound.Id, "IC3")
			gate := sc.NewGate()
			clientLegacySaveAfterNameCheckHook = func(act string) {
				if act == "new" {
					gate.Enter()
				}
			}
			holder := sc.StartLegacy("new", legacyPayload)
			if err := sc.WaitGate(gate, holder.done, "legacy new after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartImport(req, "imp-vs-legacy-3")
			if err := probe.WaitBlocked(waiter.done, "import against legacy Save"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyOK(holderOut, "legacy new"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectImportCode(waiterOut, "VALIDATION_FAILED", "import against legacy name"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 1, "legacy new audit IC3", "clients", "new", "%IC3-001%"); err != nil {
				return err
			}
			return coordRequireImportState(db, "IC3-001", "out-IC3-001", "IC3-1-1", "imp-vs-legacy-3", coordImportState{
				Client: 1, Usage: 1,
			})
		})

		// Concurrent same-key import retry: first holds name lock after prepare;
		// second must wait, then recheck idempotency and replay the same batch.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			reqSame := coordImportRequest(inbound.Id, "IC4")
			gate := sc.NewGate()
			importAfterNameCheckHook = func() { gate.Enter() }
			first := sc.StartImport(reqSame, "coord-same-key")
			if err := sc.WaitGate(gate, first.done, "first import after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			second := sc.StartImport(reqSame, "coord-same-key")
			if err := probe.WaitBlocked(second.done, "second same-key import"); err != nil {
				return err
			}
			gate.Release()
			firstOut, err := first.wait()
			if err != nil {
				return err
			}
			secondOut, err := second.wait()
			if err != nil {
				return err
			}
			if err := coordExpectImportOK(firstOut, "first same-key import"); err != nil {
				return err
			}
			if err := coordExpectImportOK(secondOut, "second same-key import"); err != nil {
				return err
			}
			if firstOut.res.BatchID == "" || secondOut.res.BatchID != firstOut.res.BatchID {
				return fmt.Errorf("same-key batch ids: first=%+v second=%+v", firstOut.res, secondOut.res)
			}
			if firstOut.res.Replayed || !secondOut.res.Replayed {
				return fmt.Errorf("replay flags: first=%v second=%v", firstOut.res.Replayed, secondOut.res.Replayed)
			}
			if len(firstOut.res.Items) != 1 || len(secondOut.res.Items) != 1 ||
				firstOut.res.Items[0].SubscriptionID != secondOut.res.Items[0].SubscriptionID ||
				firstOut.res.Items[0].ClientID != secondOut.res.Items[0].ClientID ||
				firstOut.res.GroupSubscription.SubscriptionID != secondOut.res.GroupSubscription.SubscriptionID {
				return fmt.Errorf("same-key replay identities differ: first=%+v second=%+v", firstOut.res, secondOut.res)
			}
			return coordRequireImportState(db, "IC4-001", "out-IC4-001", "IC4-1-1", "coord-same-key", coordImportState{
				Client: 1, Outbound: 1, Binding: 1, Usage: 1, Group: 1, Member: 1, Batch: 1, ImportAudit: 1,
			})
		})

		// Dry-run and already-hit replay must not call import hooks or take the
		// advisory name lock. A real successful import takes it exactly once.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			rec := &clientPageSQLLogger{}
			prev := db.Logger
			db.Logger = rec
			sc.AddPostCleanup(func() error { db.Logger = prev; return nil })
			hookCalled := false
			importBeforeNameLockHook = func() { hookCalled = true }
			importAfterNameCheckHook = func() { hookCalled = true }
			dry := coordImportRequest(inbound.Id, "IC5")
			dry.DryRun = true
			res, ierr := (&ImportService{}).Import(dry, "admin", "dry-key", "panel.example")
			if ierr != nil || res == nil || !res.Valid {
				return fmt.Errorf("dry-run import = %+v %+v", res, ierr)
			}
			if hookCalled || (isPG && strings.Contains(rec.all(), coordNameLockSQL())) {
				return fmt.Errorf("dry-run import took coordination locks/hooks: hook=%v sql=%s", hookCalled, rec.all())
			}
			coordClearHooks()
			rec.reset()
			realReq := coordImportRequest(inbound.Id, "IC5")
			res, ierr = (&ImportService{}).Import(realReq, "admin", "real-key-5", "panel.example")
			if ierr != nil || res == nil {
				return fmt.Errorf("real import = %+v %+v", res, ierr)
			}
			if isPG {
				if n := strings.Count(rec.all(), coordNameLockSQL()); n != 1 {
					return fmt.Errorf("real import advisory locks = %d, want 1:\n%s", n, rec.all())
				}
			}
			if err := coordRequireImportState(db, "IC5-001", "out-IC5-001", "IC5-1-1", "real-key-5", coordImportState{
				Client: 1, Outbound: 1, Binding: 1, Usage: 1, Group: 1, Member: 1, Batch: 1, ImportAudit: 1,
			}); err != nil {
				return err
			}
			replayCalled := false
			importBeforeNameLockHook = func() { replayCalled = true }
			importAfterNameCheckHook = func() { replayCalled = true }
			rec.reset()
			replay, ierr := (&ImportService{}).Import(coordImportRequest(inbound.Id, "IC5"), "admin", "real-key-5", "panel.example")
			if ierr != nil || replay == nil || !replay.Replayed {
				return fmt.Errorf("import replay = %+v %+v", replay, ierr)
			}
			if replayCalled || (isPG && strings.Contains(rec.all(), coordNameLockSQL())) {
				return fmt.Errorf("replay import took coordination locks/hooks: hook=%v sql=%s", replayCalled, rec.all())
			}
			if replay.BatchID != res.BatchID || len(replay.Items) != 1 || len(res.Items) != 1 ||
				replay.Items[0].SubscriptionID != res.Items[0].SubscriptionID ||
				replay.GroupSubscription.SubscriptionID != res.GroupSubscription.SubscriptionID {
				return fmt.Errorf("IC5 replay result mismatch: original=%+v replay=%+v", res, replay)
			}
			if err := coordRequireImportState(db, "IC5-001", "out-IC5-001", "IC5-1-1", "real-key-5", coordImportState{
				Client: 1, Outbound: 1, Binding: 1, Usage: 1, Group: 1, Member: 1, Batch: 1, ImportAudit: 1,
			}); err != nil {
				return err
			}
			coordClearHooks()

			// Existing same-name rejection: new API, legacy Save and import
			// prefix all reject without creating siblings/audit.
			existingPayload, err := coordNewCreatePayload("IC5-001")
			if err != nil {
				return err
			}
			if _, ce := (&ClientResourceService{}).CreateClient(existingPayload, "admin"); ce == nil || ce.Code != "NAME_CONFLICT" {
				return fmt.Errorf("new API existing name = %+v", ce)
			}
			legacyExisting, err := coordClientPayload(0, "IC5-001")
			if err != nil {
				return err
			}
			if _, err := (&ConfigService{}).Save("clients", "new", legacyExisting, "", "admin", "panel.example"); err == nil || !strings.Contains(err.Error(), "already in use") {
				return fmt.Errorf("legacy existing name = %v", err)
			}
			if _, ierr := (&ImportService{}).Import(coordImportRequest(inbound.Id, "IC5"), "admin", "existing-name-key", "panel.example"); ierr == nil || ierr.Code != "VALIDATION_FAILED" {
				return fmt.Errorf("import existing name = %+v", ierr)
			}
			if err := coordRequireImportState(db, "IC5-001", "out-IC5-001", "IC5-1-1", "existing-name-key", coordImportState{
				Client: 1, Outbound: 1, Binding: 1, Usage: 1, Group: 1, Member: 1, Batch: 0, ImportAudit: 1,
			}); err != nil {
				return err
			}
			if err := coordRequireCount(db, "changes", "key = ? AND action = ? AND obj LIKE ?", 0, "failed legacy existing-name audit", "clients", "new", "%IC5-001%"); err != nil {
				return err
			}
			return nil
		})
	})
}

func TestLegacyCoordinationFaultCleanupAndRecovery(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, isPG := coordSetupBackend(t)
		seedBatchFixtures(t, db)
		t.Cleanup(coordClearHooks)

		// Fault sample: return early after both sides reached the lock/BEGIN
		// barrier while the holder still owns the lock. cleanup must release
		// barriers, drain both operations within its deadline, and clear hooks.
		faultReached := false
		firstErr, cleanupErr := coordRunScenarioRaw(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			apiPayload, err := coordNewCreatePayload("coord-fault-hold")
			if err != nil {
				return err
			}
			legacyPayload, err := coordClientPayload(0, "coord-fault-hold")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientSingleAfterNameCheckHook = func() { gate.Enter() }
			holder := sc.StartNewCreate(apiPayload)
			if err := sc.WaitGate(gate, holder.done, "fault holder after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartLegacy("new", legacyPayload)
			if err := probe.WaitBlocked(waiter.done, "fault waiter"); err != nil {
				return err
			}
			faultReached = true
			return errors.New("injected fault after holder acquired lock and waiter reached barrier")
		})
		if !faultReached {
			t.Fatalf("fault sample did not reach the lock/BEGIN barrier: firstErr=%v cleanupErr=%v", firstErr, cleanupErr)
		}
		if firstErr == nil || !strings.Contains(firstErr.Error(), "injected fault") {
			t.Fatalf("fault first error = %v, want injected fault", firstErr)
		}
		if cleanupErr != nil {
			t.Fatalf("fault cleanup = %v, want bounded clean drain", cleanupErr)
		}
		if isPG {
			pids, err := coordPGNameLockHolders(db)
			if err != nil {
				t.Fatalf("observe name lock after fault cleanup: %v", err)
			}
			if len(pids) != 0 {
				t.Fatalf("name lock holders after fault cleanup = %v, want none", pids)
			}
			locked, err := coordRowLocked(db, 999999)
			if err != nil || locked {
				t.Fatalf("NOWAIT absent-row check = locked:%v err:%v, want false/nil", locked, err)
			}
		}
		if n, err := coordCount(db, "clients", "name = ?", "coord-fault-hold"); err != nil || n != 1 {
			t.Fatalf("fault holder result clients = %d err=%v, want 1", n, err)
		}

		// First error and cleanup error are both preserved without leaking locks.
		firstErr, cleanupErr = coordRunScenarioRaw(t, db, func(sc *coordScenario) error {
			sc.AddPostCleanup(func() error { return errors.New("cleanup sentinel") })
			return errors.New("first error sentinel")
		})
		if firstErr == nil || !strings.Contains(firstErr.Error(), "first error sentinel") {
			t.Fatalf("cleanup-preservation first error = %v", firstErr)
		}
		if cleanupErr == nil || !strings.Contains(cleanupErr.Error(), "cleanup sentinel") {
			t.Fatalf("cleanup-preservation cleanup error = %v", cleanupErr)
		}

		// A normal pair in the same process must still run after the fault sample.
		coordRunScenario(t, db, func(sc *coordScenario) error {
			coordClearHooks()
			apiPayload, err := coordNewCreatePayload("coord-fault-next")
			if err != nil {
				return err
			}
			legacyPayload, err := coordClientPayload(0, "coord-fault-next")
			if err != nil {
				return err
			}
			gate := sc.NewGate()
			clientSingleAfterNameCheckHook = func() { gate.Enter() }
			holder := sc.StartNewCreate(apiPayload)
			if err := sc.WaitGate(gate, holder.done, "recovery holder after name check"); err != nil {
				return err
			}
			probe, err := sc.ProbeNameHolder()
			if err != nil {
				return err
			}
			waiter := sc.StartLegacy("new", legacyPayload)
			if err := probe.WaitBlocked(waiter.done, "recovery legacy new"); err != nil {
				return err
			}
			gate.Release()
			holderOut, err := holder.wait()
			if err != nil {
				return err
			}
			if err := coordExpectNewOK(holderOut, "recovery new API create"); err != nil {
				return err
			}
			waiterOut, err := waiter.wait()
			if err != nil {
				return err
			}
			if err := coordExpectLegacyContains(waiterOut, "already in use", "recovery legacy new"); err != nil {
				return err
			}
			if err := coordRequireCount(db, "clients", "name = ?", 1, "recovery clients", "coord-fault-next"); err != nil {
				return err
			}
			return coordRequireImportState(db, "coord-fault-next", "out-coord-fault-next", "coord-fault-next", "", coordImportState{
				Client: 1, Usage: 1, CreateAudit: 1,
			})
		})
	})
}
