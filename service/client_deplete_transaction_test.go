package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	clientTxnChildEnv     = "SUI_CLIENT_TXN_CHILD"
	clientTxnChildTimeout = 75 * time.Second
	clientTxnCleanupCode  = 9
)

type clientTxnExpectedScenario struct {
	Scenario string
	Backend  string
	Status   string
	Reason   string
}

type clientTxnEvidence struct {
	Scenario        string
	HolderPID       int
	HolderXID       string
	WaiterPID       int
	Blocker         int
	HolderSQL       string
	WaiterSQL       string
	ClientsLockMode string
	WaitEventType   string
	WaitEvent       string
}

func clientTxnValidIdentifier(s string) bool {
	if len(s) == 0 || len(s) > 80 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func clientTxnValidKind(kind string) bool {
	switch kind {
	case "clients_id_lock_for_update", "clients_update", "clients_delete":
		return true
	default:
		return false
	}
}

func clientTxnValidLockMode(mode string) bool {
	return mode == "RowShareLock" || mode == "RowExclusiveLock"
}

func clientTxnRunBackendScenario(t *testing.T, scenario, backend string, fn func(*testing.T)) {
	t.Helper()
	if !clientTxnValidIdentifier(scenario) || (backend != config.DBSQLite && backend != config.DBPostgres) {
		t.Fatalf("invalid client transaction scenario marker arguments")
	}
	if backend == config.DBPostgres && os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Logf("CLIENT_TXN_SCENARIO scenario=%s backend=%s status=skip reason=pg_dsn_unset", scenario, backend)
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	fn(t)
	if t.Failed() {
		return
	}
	t.Logf("CLIENT_TXN_SCENARIO scenario=%s backend=%s status=pass", scenario, backend)
}

func clientTxnDualExpectations(scenarios ...string) []clientTxnExpectedScenario {
	expected := make([]clientTxnExpectedScenario, 0, len(scenarios)*2)
	for _, scenario := range scenarios {
		expected = append(expected, clientTxnExpectedScenario{Scenario: scenario, Backend: config.DBSQLite, Status: "pass"})
		if os.Getenv("SUI_TEST_PG_DSN") != "" {
			expected = append(expected, clientTxnExpectedScenario{Scenario: scenario, Backend: config.DBPostgres, Status: "pass"})
		} else {
			expected = append(expected, clientTxnExpectedScenario{Scenario: scenario, Backend: config.DBPostgres, Status: "skip", Reason: "pg_dsn_unset"})
		}
	}
	return expected
}

func clientTxnPGExpectations(scenarios ...string) []clientTxnExpectedScenario {
	expected := make([]clientTxnExpectedScenario, 0, len(scenarios))
	for _, scenario := range scenarios {
		expected = append(expected, clientTxnExpectedScenario{Scenario: scenario, Backend: config.DBPostgres, Status: "pass"})
	}
	return expected
}

func clientTxnSQLiteExpectations(scenarios ...string) []clientTxnExpectedScenario {
	expected := make([]clientTxnExpectedScenario, 0, len(scenarios))
	for _, scenario := range scenarios {
		expected = append(expected, clientTxnExpectedScenario{Scenario: scenario, Backend: config.DBSQLite, Status: "pass"})
	}
	return expected
}

func clientTxnExpectedSummary(expected []clientTxnExpectedScenario) string {
	parts := make([]string, 0, len(expected))
	for _, e := range expected {
		if e.Reason != "" {
			parts = append(parts, fmt.Sprintf("%s:%s:%s:%s=1", e.Scenario, e.Backend, e.Status, e.Reason))
		} else {
			parts = append(parts, fmt.Sprintf("%s:%s:%s=1", e.Scenario, e.Backend, e.Status))
		}
	}
	return strings.Join(parts, ",")
}

func clientTxnEvidenceSummary(evidence map[string]clientTxnEvidence, order []string) string {
	parts := make([]string, 0, len(order))
	for _, scenario := range order {
		ev, ok := evidence[scenario]
		if !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s{holder_pid=%d,holder_xid=%s,waiter_pid=%d,blocker=%d,holder_sql=%s,waiter_sql=%s,mode=%s}",
			ev.Scenario, ev.HolderPID, ev.HolderXID, ev.WaiterPID, ev.Blocker, ev.HolderSQL, ev.WaiterSQL, ev.ClientsLockMode))
	}
	return strings.Join(parts, ",")
}

func clientTxnParseScenarioFields(rest string) (string, string, string, string, error) {
	fields := strings.Fields(rest)
	if len(fields) != 3 && len(fields) != 4 {
		return "", "", "", "", errors.New("malformed scenario marker")
	}
	if !strings.HasPrefix(fields[0], "scenario=") || !strings.HasPrefix(fields[1], "backend=") || !strings.HasPrefix(fields[2], "status=") {
		return "", "", "", "", errors.New("malformed scenario marker")
	}
	scenario := strings.TrimPrefix(fields[0], "scenario=")
	backend := strings.TrimPrefix(fields[1], "backend=")
	status := strings.TrimPrefix(fields[2], "status=")
	reason := ""
	if !clientTxnValidIdentifier(scenario) || (backend != config.DBSQLite && backend != config.DBPostgres) || (status != "pass" && status != "skip") {
		return "", "", "", "", errors.New("malformed scenario marker")
	}
	if len(fields) == 4 {
		if status != "skip" || !strings.HasPrefix(fields[3], "reason=") {
			return "", "", "", "", errors.New("malformed scenario marker")
		}
		reason = strings.TrimPrefix(fields[3], "reason=")
		if reason != "pg_dsn_unset" {
			return "", "", "", "", errors.New("malformed scenario marker")
		}
	} else if status == "skip" {
		return "", "", "", "", errors.New("malformed scenario marker")
	}
	if status == "skip" && (backend != config.DBPostgres || reason != "pg_dsn_unset") {
		return "", "", "", "", errors.New("malformed scenario marker")
	}
	return scenario, backend, status, reason, nil
}

func clientTxnParseEvidenceFields(rest string) (clientTxnEvidence, error) {
	fields := strings.Fields(rest)
	if len(fields) != 10 {
		return clientTxnEvidence{}, errors.New("malformed evidence marker")
	}
	keys := []string{"scenario=", "holder_pid=", "holder_xid=", "waiter_pid=", "blocker=", "holder_sql=", "waiter_sql=", "clients_lock_mode=", "wait_event_type=", "wait_event="}
	values := make([]string, len(keys))
	for i, key := range keys {
		if !strings.HasPrefix(fields[i], key) || !strings.HasPrefix(fields[i], key) {
			return clientTxnEvidence{}, errors.New("malformed evidence marker")
		}
		values[i] = strings.TrimPrefix(fields[i], key)
		if values[i] == "" {
			return clientTxnEvidence{}, errors.New("malformed evidence marker")
		}
	}
	ev := clientTxnEvidence{
		Scenario: values[0], HolderXID: values[2], HolderSQL: values[5], WaiterSQL: values[6],
		ClientsLockMode: values[7], WaitEventType: values[8], WaitEvent: values[9],
	}
	if !clientTxnValidIdentifier(ev.Scenario) || !clientTxnValidKind(ev.HolderSQL) || !clientTxnValidKind(ev.WaiterSQL) ||
		!clientTxnValidLockMode(ev.ClientsLockMode) || ev.WaitEventType != "Lock" || ev.WaitEvent != "transactionid" {
		return clientTxnEvidence{}, errors.New("malformed evidence marker")
	}
	parsePositive := func(raw string) (int, bool) {
		if raw == "" {
			return 0, false
		}
		for _, r := range raw {
			if r < '0' || r > '9' {
				return 0, false
			}
		}
		v, err := strconv.Atoi(raw)
		return v, err == nil && v > 0
	}
	var ok bool
	if ev.HolderPID, ok = parsePositive(values[1]); !ok {
		return clientTxnEvidence{}, errors.New("malformed evidence marker")
	}
	if ev.WaiterPID, ok = parsePositive(values[3]); !ok {
		return clientTxnEvidence{}, errors.New("malformed evidence marker")
	}
	if ev.Blocker, ok = parsePositive(values[4]); !ok {
		return clientTxnEvidence{}, errors.New("malformed evidence marker")
	}
	if ev.HolderPID == ev.WaiterPID || ev.Blocker != ev.HolderPID {
		return clientTxnEvidence{}, errors.New("malformed evidence marker")
	}
	if _, err := strconv.ParseUint(ev.HolderXID, 10, 64); err != nil {
		return clientTxnEvidence{}, errors.New("malformed evidence marker")
	}
	for _, r := range ev.HolderXID {
		if r < '0' || r > '9' {
			return clientTxnEvidence{}, errors.New("malformed evidence marker")
		}
	}
	return ev, nil
}

func clientTxnVerifyChildOutput(output []byte, expected []clientTxnExpectedScenario, expectedEvidence []string) (map[string]clientTxnEvidence, bool, error) {
	seenScenarios := make(map[string]clientTxnExpectedScenario)
	evidence := make(map[string]clientTxnEvidence)
	cleanupFailed := false
	for _, line := range strings.Split(string(output), "\n") {
		hasScenario := strings.Contains(line, "CLIENT_TXN_SCENARIO ")
		hasEvidence := strings.Contains(line, "CLIENT_TXN_EVIDENCE ")
		if hasScenario && hasEvidence {
			return evidence, cleanupFailed, errors.New("malformed child marker line")
		}
		if strings.Contains(line, "CLIENT_TXN_CHILD_CLEANUP_FAILED") {
			cleanupFailed = true
		}
		if hasScenario {
			idx := strings.Index(line, "CLIENT_TXN_SCENARIO ")
			rest := line[idx+len("CLIENT_TXN_SCENARIO "):]
			scenario, backend, status, reason, err := clientTxnParseScenarioFields(rest)
			if err != nil {
				return evidence, cleanupFailed, err
			}
			key := scenario + "|" + backend
			if _, exists := seenScenarios[key]; exists {
				return evidence, cleanupFailed, errors.New("duplicate scenario marker")
			}
			seenScenarios[key] = clientTxnExpectedScenario{Scenario: scenario, Backend: backend, Status: status, Reason: reason}
			continue
		}
		if hasEvidence {
			idx := strings.Index(line, "CLIENT_TXN_EVIDENCE ")
			rest := line[idx+len("CLIENT_TXN_EVIDENCE "):]
			ev, err := clientTxnParseEvidenceFields(rest)
			if err != nil {
				return evidence, cleanupFailed, err
			}
			if _, exists := evidence[ev.Scenario]; exists {
				return evidence, cleanupFailed, errors.New("duplicate evidence marker")
			}
			evidence[ev.Scenario] = ev
		}
	}
	if cleanupFailed {
		return evidence, cleanupFailed, errors.New("child cleanup failure marker present")
	}
	if len(seenScenarios) != len(expected) {
		return evidence, cleanupFailed, errors.New("scenario marker set mismatch")
	}
	for _, want := range expected {
		key := want.Scenario + "|" + want.Backend
		got, ok := seenScenarios[key]
		if !ok {
			return evidence, cleanupFailed, errors.New("missing scenario marker")
		}
		if got.Status != want.Status || got.Reason != want.Reason {
			return evidence, cleanupFailed, errors.New("scenario marker status mismatch")
		}
	}
	wantEvidence := make(map[string]bool, len(expectedEvidence))
	for _, scenario := range expectedEvidence {
		if !clientTxnValidIdentifier(scenario) || wantEvidence[scenario] {
			return evidence, cleanupFailed, errors.New("invalid expected evidence set")
		}
		wantEvidence[scenario] = true
	}
	if len(evidence) != len(wantEvidence) {
		return evidence, cleanupFailed, errors.New("evidence marker set mismatch")
	}
	for scenario := range wantEvidence {
		if _, ok := evidence[scenario]; !ok {
			return evidence, cleanupFailed, errors.New("missing evidence marker")
		}
	}
	return evidence, cleanupFailed, nil
}

func clientTxnExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func runClientTxnIsolated(t *testing.T, name string, pgOnly bool, expected []clientTxnExpectedScenario, expectedEvidence []string, body func(*testing.T)) {
	t.Helper()
	if os.Getenv(clientTxnChildEnv) == name {
		body(t)
		return
	}
	if pgOnly && os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL-only client transaction test")
	}
	tmp, err := os.MkdirTemp("", "sui-client-txn-")
	if err != nil {
		t.Fatalf("client txn child temp dir failed")
	}
	_ = os.Chmod(tmp, 0o700)
	defer os.RemoveAll(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), clientTxnChildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$", "-test.v=true", "-test.count=1", "-test.shuffle=589")
	env := make([]string, 0, len(os.Environ())+2)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, clientTxnChildEnv+"=") || strings.HasPrefix(item, "TMPDIR=") {
			continue
		}
		env = append(env, item)
	}
	env = append(env, "TMPDIR="+tmp, clientTxnChildEnv+"="+name)
	cmd.Env = env
	out, waitErr := cmd.CombinedOutput()
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	exitCode := clientTxnExitCode(waitErr)
	if timedOut || waitErr != nil {
		t.Logf("CLIENT_TXN_SUBPROCESS test=%s timed_out=%v exit_code=%d output_bytes=%d success=false", name, timedOut, exitCode, len(out))
		t.Fatalf("isolated client transaction test %s failed: timed_out=%v exit_code=%d output_bytes=%d", name, timedOut, exitCode, len(out))
	}
	evidence, cleanupFailed, verifyErr := clientTxnVerifyChildOutput(out, expected, expectedEvidence)
	if verifyErr != nil || cleanupFailed {
		t.Logf("CLIENT_TXN_SUBPROCESS test=%s timed_out=false exit_code=0 output_bytes=%d success=false scenario_counts=[%s] verify_error=%s",
			name, len(out), clientTxnExpectedSummary(expected), verifyErr.Error())
		t.Fatalf("isolated client transaction child marker verification failed: %s", verifyErr.Error())
	}
	t.Logf("CLIENT_TXN_SUBPROCESS test=%s timed_out=false exit_code=0 output_bytes=%d success=true scenario_counts=[%s] evidence_count=%d",
		name, len(out), clientTxnExpectedSummary(expected), len(expectedEvidence))
	for _, scenario := range expectedEvidence {
		ev := evidence[scenario]
		t.Logf("CLIENT_TXN_LOCK_EVIDENCE scenario=%s holder_pid=%d holder_xid=%s waiter_pid=%d blocker=%d holder_sql=%s waiter_sql=%s clients_lock_mode=%s wait_event_type=Lock wait_event=transactionid",
			ev.Scenario, ev.HolderPID, ev.HolderXID, ev.WaiterPID, ev.Blocker, ev.HolderSQL, ev.WaiterSQL, ev.ClientsLockMode)
	}
}

func withClientTxnSQLite(t *testing.T, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_DB_ENV_FILE", fmt.Sprintf("%s/absent.env", t.TempDir()))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("init sqlite test db failed")
	}
	defer closeTestDB(t)
	fn(t, database.GetDB())
}

func withClientTxnPGDB(t *testing.T, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	t.Setenv("SUI_DB_ENV_FILE", fmt.Sprintf("%s/absent.env", t.TempDir()))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("init postgres test db failed")
	}
	defer closeTestDB(t)
	fn(t, database.GetDB())
}

func withClientTxnDualDB(t *testing.T, scenario string, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		clientTxnRunBackendScenario(t, scenario, config.DBSQLite, func(t *testing.T) {
			withClientTxnSQLite(t, fn)
		})
	})
	t.Run("postgres", func(t *testing.T) {
		clientTxnRunBackendScenario(t, scenario, config.DBPostgres, func(t *testing.T) {
			withClientTxnPGDB(t, fn)
		})
	})
}

func withClientTxnPostgres(t *testing.T, scenario string, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	clientTxnRunBackendScenario(t, scenario, config.DBPostgres, func(t *testing.T) {
		withClientTxnPGDB(t, fn)
	})
}

func clientTxnSeedInbound(t *testing.T, db *gorm.DB, id uint) {
	t.Helper()
	inbound := &model.Inbound{
		Id: id, Type: "trojan", Tag: fmt.Sprintf("in-%d", id), Enable: true,
		Addrs: json.RawMessage(`["127.0.0.1"]`), OutJson: json.RawMessage(`{}`),
		Options: json.RawMessage(`{"listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("seed inbound failed")
	}
}

func clientTxnSeedClient(t *testing.T, db *gorm.DB, c *model.Client) *model.Client {
	t.Helper()
	if c.Config == nil {
		c.Config = json.RawMessage(`{}`)
	}
	if c.Inbounds == nil {
		c.Inbounds = json.RawMessage(`[]`)
	}
	if c.Links == nil {
		c.Links = json.RawMessage(`[]`)
	}
	if err := db.Create(c).Error; err != nil {
		t.Fatalf("seed client failed")
	}
	return c
}

func clientTxnReload(t *testing.T, db *gorm.DB, id uint) model.Client {
	t.Helper()
	var got model.Client
	if err := db.Where("id = ?", id).First(&got).Error; err != nil {
		t.Fatalf("reload client failed")
	}
	return got
}

func clientTxnUsage(t *testing.T, db *gorm.DB, id uint) model.ClientUsage {
	t.Helper()
	usage, err := database.LoadClientUsage(db, []uint{id})
	if err != nil {
		t.Fatalf("load usage failed")
	}
	return usage[id]
}

func clientTxnAudits(t *testing.T, db *gorm.DB, action string) []model.Changes {
	t.Helper()
	var rows []model.Changes
	if err := db.Where(&model.Changes{Key: "clients", Action: action}).Order("id ASC").Find(&rows).Error; err != nil {
		t.Fatalf("load audit failed")
	}
	return rows
}

// ---- global test-only barrier and commit seams -----------------------------

type clientTxnPGIdentity struct {
	PID int
	XID string
}

type clientTxnRowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func clientTxnCapturePGIdentity(tx *gorm.DB) (clientTxnPGIdentity, error) {
	if tx == nil || tx.Statement == nil || tx.Statement.ConnPool == nil {
		return clientTxnPGIdentity{}, errors.New("transaction connection unavailable")
	}
	q, ok := tx.Statement.ConnPool.(clientTxnRowQuerier)
	if !ok {
		return clientTxnPGIdentity{}, errors.New("transaction connection is not queryable")
	}
	var pid int
	var xid string
	if err := q.QueryRowContext(context.Background(), "SELECT pg_backend_pid(), pg_current_xact_id()::text").Scan(&pid, &xid); err != nil {
		return clientTxnPGIdentity{}, err
	}
	if pid <= 0 || xid == "" {
		return clientTxnPGIdentity{}, errors.New("invalid transaction identity")
	}
	return clientTxnPGIdentity{PID: pid, XID: xid}, nil
}

func clientTxnCapturePGPID(tx *gorm.DB) (int, error) {
	if tx == nil || tx.Statement == nil || tx.Statement.ConnPool == nil {
		return 0, errors.New("transaction connection unavailable")
	}
	q, ok := tx.Statement.ConnPool.(clientTxnRowQuerier)
	if !ok {
		return 0, errors.New("transaction connection is not queryable")
	}
	var pid int
	if err := q.QueryRowContext(context.Background(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		return 0, err
	}
	if pid <= 0 {
		return 0, errors.New("invalid backend pid")
	}
	return pid, nil
}

type clientTxnBarrierSQLEvent struct {
	PID  int
	Kind string
	Vars []any
}

type clientTxnBarrier struct {
	db             *gorm.DB
	mu             sync.Mutex
	firstLockCh    chan clientTxnPGIdentity
	secondLockCh   chan clientTxnPGIdentity
	lockQueryCalls atomic.Int32
	sqlEvents      []clientTxnBarrierSQLEvent
	captureErr     bool
	armed          atomic.Bool
	paused         atomic.Bool
	atWrite        chan struct{}
	releaseCh      chan struct{}
	releaseOnce    sync.Once
	wg             sync.WaitGroup
}

func (b *clientTxnBarrier) arm() { b.armed.Store(true) }

func (b *clientTxnBarrier) recordCaptureErr() {
	b.mu.Lock()
	b.captureErr = true
	b.mu.Unlock()
}

func (b *clientTxnBarrier) queryBefore(tx *gorm.DB) {
	if tx == nil || tx.Statement == nil {
		return
	}
	raw, ok := tx.Statement.Clauses["FOR"]
	if !ok {
		return
	}
	locking, ok := raw.Expression.(clause.Locking)
	if !ok || !strings.EqualFold(locking.Strength, clause.LockingStrengthUpdate) {
		return
	}
	attempt := b.lockQueryCalls.Add(1)
	identity, err := clientTxnCapturePGIdentity(tx)
	if err != nil {
		b.recordCaptureErr()
	}
	switch attempt {
	case 1:
		select {
		case b.firstLockCh <- identity:
		default:
			b.recordCaptureErr()
		}
	case 2:
		select {
		case b.secondLockCh <- identity:
		default:
			b.recordCaptureErr()
		}
	default:
		b.recordCaptureErr()
	}
}

func (b *clientTxnBarrier) afterSQL(tx *gorm.DB) {
	if tx == nil || tx.Statement == nil {
		return
	}
	sqlText := tx.Statement.SQL.String()
	kind := clientTxnClassifySQL(sqlText)
	if !clientTxnValidKind(kind) {
		return
	}
	pid, err := clientTxnCapturePGPID(tx)
	if err != nil {
		b.recordCaptureErr()
		return
	}
	event := clientTxnBarrierSQLEvent{PID: pid, Kind: kind, Vars: append([]any(nil), tx.Statement.Vars...)}
	b.mu.Lock()
	b.sqlEvents = append(b.sqlEvents, event)
	b.mu.Unlock()
}

func (b *clientTxnBarrier) beforeWrite(*gorm.DB) {
	if !b.armed.Load() {
		return
	}
	if !b.paused.CompareAndSwap(false, true) {
		return
	}
	close(b.atWrite)
	<-b.releaseCh
}

func installClientTxnBarrier(db *gorm.DB) (*clientTxnBarrier, error) {
	b := &clientTxnBarrier{
		db:           db,
		atWrite:      make(chan struct{}),
		releaseCh:    make(chan struct{}),
		firstLockCh:  make(chan clientTxnPGIdentity, 2),
		secondLockCh: make(chan clientTxnPGIdentity, 2),
	}
	if err := db.Callback().Query().Before("gorm:query").Register("test:client_txn_barrier_query_before", b.queryBefore); err != nil {
		return nil, err
	}
	if err := db.Callback().Query().After("gorm:query").Register("test:client_txn_barrier_query_after", b.afterSQL); err != nil {
		return nil, err
	}
	if err := db.Callback().Update().After("gorm:update").Register("test:client_txn_barrier_update_after", b.afterSQL); err != nil {
		return nil, err
	}
	if err := db.Callback().Delete().After("gorm:delete").Register("test:client_txn_barrier_delete_after", b.afterSQL); err != nil {
		return nil, err
	}
	if err := db.Callback().Create().Before("gorm:create").Register("test:client_txn_barrier_create_before", b.beforeWrite); err != nil {
		return nil, err
	}
	if err := db.Callback().Update().Before("gorm:update").Register("test:client_txn_barrier_update_before", b.beforeWrite); err != nil {
		return nil, err
	}
	if err := db.Callback().Raw().Before("gorm:raw").Register("test:client_txn_barrier_raw_before", b.beforeWrite); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *clientTxnBarrier) release() {
	b.releaseOnce.Do(func() { close(b.releaseCh) })
}

func (b *clientTxnBarrier) removeCallbacks() {
	if b == nil || b.db == nil {
		return
	}
	_ = b.db.Callback().Query().Remove("test:client_txn_barrier_query_before")
	_ = b.db.Callback().Query().Remove("test:client_txn_barrier_query_after")
	_ = b.db.Callback().Update().Remove("test:client_txn_barrier_update_after")
	_ = b.db.Callback().Delete().Remove("test:client_txn_barrier_delete_after")
	_ = b.db.Callback().Create().Remove("test:client_txn_barrier_create_before")
	_ = b.db.Callback().Update().Remove("test:client_txn_barrier_update_before")
	_ = b.db.Callback().Raw().Remove("test:client_txn_barrier_raw_before")
}

func withClientTxnBarrier(t *testing.T, db *gorm.DB, fn func(*testing.T, *clientTxnBarrier)) {
	t.Helper()
	b, err := installClientTxnBarrier(db)
	if err != nil {
		t.Fatalf("install client transaction barrier failed")
	}
	defer func() {
		b.release()
		done := make(chan struct{})
		go func() {
			b.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
			b.removeCallbacks()
		case <-time.After(10 * time.Second):
			fmt.Fprintln(os.Stderr, "CLIENT_TXN_CHILD_CLEANUP_FAILED")
			os.Exit(clientTxnCleanupCode)
		}
	}()
	fn(t, b)
}

func clientTxnWaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func clientTxnWaitErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(8 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	return nil
}

func (b *clientTxnBarrier) waitLockIdentity(t *testing.T, second bool) clientTxnPGIdentity {
	t.Helper()
	ch := b.firstLockCh
	what := "production lock identity"
	if second {
		ch = b.secondLockCh
		what = "second production lock identity"
	}
	var identity clientTxnPGIdentity
	select {
	case identity = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	b.mu.Lock()
	captureErr := b.captureErr
	b.mu.Unlock()
	if captureErr || identity.PID <= 0 || identity.XID == "" {
		t.Fatalf("invalid %s capture", what)
	}
	for _, r := range identity.XID {
		if r < '0' || r > '9' {
			t.Fatalf("invalid %s xid", what)
		}
	}
	return identity
}

func (b *clientTxnBarrier) eventsForPID(pid int) []clientTxnBarrierSQLEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]clientTxnBarrierSQLEvent, 0, 2)
	for _, ev := range b.sqlEvents {
		if ev.PID == pid {
			out = append(out, ev)
		}
	}
	return out
}

func (b *clientTxnBarrier) requirePIDKind(t *testing.T, pid int, expected string) string {
	t.Helper()
	for _, ev := range b.eventsForPID(pid) {
		if ev.Kind == expected {
			return ev.Kind
		}
	}
	t.Fatalf("actual SQL event kind missing for expected operation on pid=%d", pid)
	return ""
}

func (b *clientTxnBarrier) captureError() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.captureErr
}

func clientTxnEditorTx(db *gorm.DB, editor func(*gorm.DB) error, pidCh chan<- int) error {
	tx := db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	if pidCh != nil {
		pid, err := clientTxnCapturePGPID(tx)
		if err != nil {
			_ = tx.Rollback().Error
			return err
		}
		pidCh <- pid
	}
	if err := editor(tx); err != nil {
		_ = tx.Rollback().Error
		return err
	}
	return tx.Commit().Error
}

func clientTxnObserveWait(t *testing.T, db *gorm.DB, scenario string, holder clientTxnPGIdentity, waiterPID int, holderKind, expectedWaiterKind, expectedHolderMode string) clientTxnEvidence {
	t.Helper()
	if holder.PID <= 0 || waiterPID <= 0 || holder.PID == waiterPID || !clientTxnValidIdentifier(scenario) ||
		!clientTxnValidKind(holderKind) || !clientTxnValidKind(expectedWaiterKind) || !clientTxnValidLockMode(expectedHolderMode) {
		t.Fatalf("invalid PG wait observer inputs")
	}
	deadline := time.Now().Add(5 * time.Second)
	lastReason := "not_checked"
	for {
		var waiter struct {
			Pid       int
			WaitType  string
			WaitEvent string
			Query     string
			Blockers  string
		}
		err := db.Raw(`SELECT a.pid AS pid,
			COALESCE(a.wait_event_type, '') AS wait_type,
			COALESCE(a.wait_event, '') AS wait_event,
			COALESCE(a.query, '') AS query,
			COALESCE(array_to_string(pg_blocking_pids(a.pid), ','), '') AS blockers
			FROM pg_stat_activity a WHERE a.pid = ? AND a.datname = current_database()`, waiterPID).Scan(&waiter).Error
		switch {
		case err != nil:
			lastReason = "observer_query_failed"
		case waiter.Pid != waiterPID:
			lastReason = "waiter_missing"
		case waiter.WaitType != "Lock" || waiter.WaitEvent != "transactionid":
			lastReason = "wait_event_mismatch"
		default:
			blockers := strings.Split(waiter.Blockers, ",")
			if waiter.Blockers == "" || len(blockers) != 1 || blockers[0] != strconv.Itoa(holder.PID) {
				lastReason = "blockers_mismatch"
				break
			}
			waiterKind := clientTxnClassifySQL(waiter.Query)
			if waiterKind != expectedWaiterKind {
				lastReason = "waiter_sql_mismatch"
				break
			}
			var holderAct struct {
				Pid int
			}
			err = db.Raw(`SELECT a.pid AS pid FROM pg_stat_activity a WHERE a.pid = ? AND a.datname = current_database()`, holder.PID).Scan(&holderAct).Error
			if err != nil || holderAct.Pid != holder.PID {
				lastReason = "holder_missing"
				break
			}
			var holderLocks struct {
				Xid  string
				Mode string
			}
			err = db.Raw(`SELECT
				COALESCE((SELECT l.transactionid::text FROM pg_locks l WHERE l.pid = ? AND l.locktype = 'transactionid' AND l.granted LIMIT 1), '') AS xid,
				COALESCE((SELECT l.mode FROM pg_locks l WHERE l.pid = ? AND l.locktype = 'relation' AND l.relation = ?::regclass AND l.granted AND l.mode = ? LIMIT 1), '') AS mode`,
				holder.PID, holder.PID, "clients", expectedHolderMode).Scan(&holderLocks).Error
			switch {
			case err != nil:
				lastReason = "holder_lock_query_failed"
			case holderLocks.Xid != holder.XID:
				lastReason = "holder_xid_mismatch"
			case holderLocks.Mode != expectedHolderMode:
				lastReason = "holder_clients_mode_mismatch"
			default:
				return clientTxnEvidence{
					Scenario: scenario, HolderPID: holder.PID, HolderXID: holder.XID,
					WaiterPID: waiterPID, Blocker: holder.PID,
					HolderSQL: holderKind, WaiterSQL: waiterKind,
					ClientsLockMode: holderLocks.Mode, WaitEventType: waiter.WaitType, WaitEvent: waiter.WaitEvent,
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("PG wait snapshot for %s did not converge: reason=%s", scenario, lastReason)
		}
	}
}

func clientTxnEmitEvidence(t *testing.T, ev clientTxnEvidence) {
	t.Helper()
	if !clientTxnValidIdentifier(ev.Scenario) || ev.HolderPID <= 0 || ev.WaiterPID <= 0 || ev.HolderPID == ev.WaiterPID ||
		ev.Blocker != ev.HolderPID || !clientTxnValidKind(ev.HolderSQL) || !clientTxnValidKind(ev.WaiterSQL) ||
		!clientTxnValidLockMode(ev.ClientsLockMode) || ev.WaitEventType != "Lock" || ev.WaitEvent != "transactionid" {
		t.Fatalf("invalid evidence record")
	}
	if _, err := strconv.ParseUint(ev.HolderXID, 10, 64); err != nil {
		t.Fatalf("invalid evidence holder xid")
	}
	t.Logf("CLIENT_TXN_EVIDENCE scenario=%s holder_pid=%d holder_xid=%s waiter_pid=%d blocker=%d holder_sql=%s waiter_sql=%s clients_lock_mode=%s wait_event_type=Lock wait_event=transactionid",
		ev.Scenario, ev.HolderPID, ev.HolderXID, ev.WaiterPID, ev.Blocker, ev.HolderSQL, ev.WaiterSQL, ev.ClientsLockMode)
}

func clientTxnRunProductionHolderEditor(
	t *testing.T,
	db *gorm.DB,
	b *clientTxnBarrier,
	scenario string,
	production func() error,
	editor func(*gorm.DB) error,
	expectedEditorKind string,
) (error, error, clientTxnEvidence) {
	t.Helper()
	b.arm()
	prodCh := make(chan error, 1)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		prodCh <- production()
	}()
	defer b.release()
	select {
	case <-b.atWrite:
	case <-prodCh:
		t.Fatalf("production exited before first-write barrier")
	case <-time.After(8 * time.Second):
		t.Fatalf("production did not reach first write barrier")
	}
	holder := b.waitLockIdentity(t, false)
	holderKind := b.requirePIDKind(t, holder.PID, "clients_id_lock_for_update")

	pidCh := make(chan int, 1)
	editorCh := make(chan error, 1)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		editorCh <- clientTxnEditorTx(db, editor, pidCh)
	}()
	var waiterPID int
	select {
	case waiterPID = <-pidCh:
	case editorErr := <-editorCh:
		b.release()
		prodErr := clientTxnWaitErr(t, prodCh, "production after early editor")
		return prodErr, editorErr, clientTxnEvidence{}
	case <-time.After(5 * time.Second):
		t.Fatalf("concurrent editor did not reach lock attempt")
	}
	ev := clientTxnObserveWait(t, db, scenario, holder, waiterPID, holderKind, expectedEditorKind, "RowShareLock")
	b.release()
	prodErr := clientTxnWaitErr(t, prodCh, "production after lock wait snapshot")
	editorErr := clientTxnWaitErr(t, editorCh, "concurrent editor after production commit")
	b.requirePIDKind(t, waiterPID, expectedEditorKind)
	return prodErr, editorErr, ev
}

func withClientTxnFreshReadDB(t *testing.T, db *gorm.DB, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	var fresh *gorm.DB
	var err error
	switch db.Dialector.Name() {
	case config.DBSQLite:
		dsn := config.GetDBPath() + "?mode=ro&_busy_timeout=5000"
		fresh, err = gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Discard})
	case config.DBPostgres:
		var dsn string
		dsn, err = config.GetDBDSN()
		if err == nil && dsn == "" {
			err = errors.New("missing postgres dsn")
		}
		if err == nil {
			fresh, err = gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
		}
		if err == nil {
			err = fresh.Exec("SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY").Error
		}
	default:
		err = errors.New("unsupported backend")
	}
	if err != nil {
		t.Fatalf("open fresh read-only verification connection failed")
	}
	sqlDB, err := fresh.DB()
	if err != nil {
		t.Fatalf("open fresh verification pool failed")
	}
	defer sqlDB.Close()
	fn(t, fresh)
}

func clientTxnAuditObjCount(t *testing.T, db *gorm.DB, action, name string) int {
	t.Helper()
	rows := clientTxnAudits(t, db, action)
	want := string(clientNameJSON(name))
	count := 0
	for _, row := range rows {
		if string(row.Obj) == want {
			count++
		}
	}
	return count
}

// ---- tests -----------------------------------------------------------------

func TestClientDepletionTransactionRollbackAndPublishDualBackend(t *testing.T) {
	runClientTxnIsolated(t, "TestClientDepletionTransactionRollbackAndPublishDualBackend", false,
		clientTxnDualExpectations("transaction_commit_contracts"), nil,
		func(t *testing.T) {
			withClientTxnDualDB(t, "transaction_commit_contracts", func(t *testing.T, db *gorm.DB) {
				prevCommit := clientResourceCommit
				prevLast := LastUpdate
				t.Cleanup(func() {
					clientResourceCommit = prevCommit
					LastUpdate = prevLast
				})
				const dt = int64(1_500_000_000)
				var commitCalls atomic.Int32

				// Public ResetClients(db, dt) must commit before publishing LastUpdate/inbounds.
				clientTxnSeedInbound(t, db, 7)
				client := clientTxnSeedClient(t, db, &model.Client{
					Name: "rollback-reset", Enable: false, AutoReset: true, ResetDays: 5,
					NextReset: dt - 10, Inbounds: json.RawMessage(`[7]`),
				})
				if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: 7, Position: 0}).Error; err != nil {
					t.Fatalf("seed client inbound failed")
				}
				if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 300, TotalDown: 200, BaseUp: 0, BaseDown: 0, Cycle: 0}).Error; err != nil {
					t.Fatalf("seed usage failed")
				}
				LastUpdate = 0
				commitCalls.Store(0)
				clientResourceCommit = func(tx *gorm.DB) error {
					commitCalls.Add(1)
					return errors.New("injected commit failure raw text")
				}
				ids, err := (&ClientService{}).ResetClients(db, dt)
				if err == nil {
					t.Errorf("ResetClients commit failure was not returned")
				} else {
					if err.Error() == "injected commit failure raw text" || strings.Contains(err.Error(), "injected commit failure") {
						t.Errorf("ResetClients returned raw commit error text")
					}
					var ce *ClientResourceError
					if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
						t.Errorf("ResetClients commit failure expected DB_ERROR after real rollback")
					}
				}
				if commitCalls.Load() != 1 {
					t.Errorf("ResetClients commit seam calls=%d want 1", commitCalls.Load())
				}
				if len(ids) != 0 {
					t.Errorf("ResetClients returned inbound ids on failed commit: %d", len(ids))
				}
				if LastUpdate != 0 {
					t.Errorf("ResetClients published LastUpdate before confirmed commit")
				}
				got := clientTxnReload(t, db, client.Id)
				if got.Enable || got.NextReset != dt-10 {
					t.Errorf("ResetClients failed commit left reset applied/enable=%v nextResetChanged=%v", got.Enable, got.NextReset != dt-10)
				}
				usage := clientTxnUsage(t, db, client.Id)
				if usage.BaseUp != 0 || usage.BaseDown != 0 || usage.Cycle != 0 {
					t.Errorf("ResetClients failed commit advanced usage base/cycle")
				}
				if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
					t.Errorf("ResetClients failed commit left %d reset audit rows", len(audits))
				}

				// DepleteClients must not disable or publish anything on commit failure.
				dep := clientTxnSeedClient(t, db, &model.Client{
					Name: "rollback-deplete", Enable: true, Volume: 100,
					Inbounds: json.RawMessage(`[7]`),
				})
				if err := db.Create(&model.ClientInbound{ClientId: dep.Id, InboundId: 7, Position: 1}).Error; err != nil {
					t.Fatalf("seed deplete inbound failed")
				}
				if err := db.Create(&model.ClientUsage{ClientId: dep.Id, TotalUp: 150, TotalDown: 0, BaseUp: 0, BaseDown: 0}).Error; err != nil {
					t.Fatalf("seed deplete usage failed")
				}
				LastUpdate = 0
				commitCalls.Store(0)
				clientResourceCommit = func(tx *gorm.DB) error {
					commitCalls.Add(1)
					return errors.New("injected commit failure raw text")
				}
				depIDs, err := (&ClientService{}).DepleteClients()
				if err == nil {
					t.Errorf("DepleteClients commit failure was not returned")
				} else {
					if strings.Contains(err.Error(), "injected commit failure") {
						t.Errorf("DepleteClients returned raw commit error text")
					}
					var ce *ClientResourceError
					if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
						t.Errorf("DepleteClients commit failure expected DB_ERROR after real rollback")
					}
				}
				if commitCalls.Load() != 1 {
					t.Errorf("DepleteClients commit seam calls=%d want 1", commitCalls.Load())
				}
				if len(depIDs) != 0 {
					t.Errorf("DepleteClients returned inbound ids on failed commit: %d", len(depIDs))
				}
				if LastUpdate != 0 {
					t.Errorf("DepleteClients published LastUpdate before confirmed commit")
				}
				if gotDep := clientTxnReload(t, db, dep.Id); !gotDep.Enable {
					t.Errorf("DepleteClients failed commit disabled the client")
				}
				if audits := clientTxnAudits(t, db, "disable"); len(audits) != 0 {
					t.Errorf("DepleteClients failed commit left %d disable audit rows", len(audits))
				}
				if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
					t.Errorf("DepleteClients failed commit left reset audit rows=%d", len(audits))
				}

				// Rollback failure after a returned commit error: this is rollback
				// uncertainty, not a real committed-ack loss observation.
				clientResourceCommit = func(tx *gorm.DB) error {
					commitCalls.Add(1)
					if rbErr := tx.Rollback().Error; rbErr != nil {
						return rbErr
					}
					return errors.New("injected commit failure raw text")
				}
				LastUpdate = 0
				commitCalls.Store(0)
				_, err = (&ClientService{}).ResetClients(db, dt)
				var uncertain *ClientResourceError
				if !errors.As(err, &uncertain) || uncertain.Code != "COMMIT_UNCERTAIN" {
					t.Errorf("ResetClients rollback failure expected COMMIT_UNCERTAIN")
				}
				if commitCalls.Load() != 1 {
					t.Errorf("ResetClients rollback-failure seam calls=%d want 1", commitCalls.Load())
				}
				if LastUpdate != 0 {
					t.Errorf("ResetClients published LastUpdate on uncertain commit")
				}
				LastUpdate = 0
				commitCalls.Store(0)
				_, err = (&ClientService{}).DepleteClients()
				uncertain = nil
				if !errors.As(err, &uncertain) || uncertain.Code != "COMMIT_UNCERTAIN" {
					t.Errorf("DepleteClients rollback failure expected COMMIT_UNCERTAIN")
				}
				if commitCalls.Load() != 1 {
					t.Errorf("DepleteClients rollback-failure seam calls=%d want 1", commitCalls.Load())
				}
				if LastUpdate != 0 {
					t.Errorf("DepleteClients published LastUpdate on uncertain commit")
				}

				// Real tx.Commit success followed by an injected returned error:
				// storage is committed, the seam fires once, and the entry must
				// classify COMMIT_UNCERTAIN without publishing or blindly retrying.
				lostReset := clientTxnSeedClient(t, db, &model.Client{
					Name: "lost-ack-reset", Enable: false, AutoReset: true, ResetDays: 5,
					NextReset: dt - 10, Inbounds: json.RawMessage(`[7]`),
				})
				if err := db.Create(&model.ClientInbound{ClientId: lostReset.Id, InboundId: 7, Position: 2}).Error; err != nil {
					t.Fatalf("seed lost-ack reset inbound failed")
				}
				if err := db.Create(&model.ClientUsage{ClientId: lostReset.Id, TotalUp: 300, TotalDown: 200, BaseUp: 0, BaseDown: 0, Cycle: 0}).Error; err != nil {
					t.Fatalf("seed lost-ack reset usage failed")
				}
				clientResourceCommit = func(tx *gorm.DB) error {
					commitCalls.Add(1)
					if commitErr := tx.Commit().Error; commitErr != nil {
						return commitErr
					}
					return errors.New("post-commit sentinel raw text")
				}
				LastUpdate = 0
				commitCalls.Store(0)
				ids, err = (&ClientService{}).ResetClients(db, dt)
				var lostCe *ClientResourceError
				if !errors.As(err, &lostCe) || lostCe.Code != "COMMIT_UNCERTAIN" {
					t.Errorf("ResetClients post-commit sentinel expected COMMIT_UNCERTAIN")
				} else if !strings.Contains(err.Error(), "do not repeat") {
					t.Errorf("ResetClients COMMIT_UNCERTAIN lacks explicit non-blind-retry guidance")
				}
				if err == nil || strings.Contains(err.Error(), "post-commit sentinel") || strings.Contains(err.Error(), "raw text") {
					t.Errorf("ResetClients leaked raw post-commit sentinel text")
				}
				if commitCalls.Load() != 1 {
					t.Errorf("ResetClients post-commit seam calls=%d want 1", commitCalls.Load())
				}
				if len(ids) != 0 {
					t.Errorf("ResetClients returned inbound ids on COMMIT_UNCERTAIN: %d", len(ids))
				}
				if LastUpdate != 0 {
					t.Errorf("ResetClients published LastUpdate on COMMIT_UNCERTAIN")
				}
				withClientTxnFreshReadDB(t, db, func(t *testing.T, fresh *gorm.DB) {
					committed := clientTxnReload(t, fresh, lostReset.Id)
					if !committed.Enable || committed.NextReset != dt+5*86400 {
						t.Errorf("ResetClients post-commit storage state was not committed/readable on a fresh connection")
					}
					usage := clientTxnUsage(t, fresh, lostReset.Id)
					if usage.BaseUp != 300 || usage.BaseDown != 200 || usage.Cycle != 1 {
						t.Errorf("ResetClients post-commit usage base/cycle not committed on fresh connection")
					}
					if count := clientTxnAuditObjCount(t, fresh, "reset", "lost-ack-reset"); count != 1 {
						t.Errorf("ResetClients post-commit audit count=%d want 1", count)
					}
				})
				if commitCalls.Load() != 1 {
					t.Errorf("ResetClients post-commit verification triggered seam again")
				}

				lostDeplete := clientTxnSeedClient(t, db, &model.Client{
					Name: "lost-ack-deplete", Enable: true, Volume: 100,
					Inbounds: json.RawMessage(`[7]`),
				})
				if err := db.Create(&model.ClientInbound{ClientId: lostDeplete.Id, InboundId: 7, Position: 3}).Error; err != nil {
					t.Fatalf("seed lost-ack deplete inbound failed")
				}
				if err := db.Create(&model.ClientUsage{ClientId: lostDeplete.Id, TotalUp: 150, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0}).Error; err != nil {
					t.Fatalf("seed lost-ack deplete usage failed")
				}
				clientResourceCommit = func(tx *gorm.DB) error {
					commitCalls.Add(1)
					if commitErr := tx.Commit().Error; commitErr != nil {
						return commitErr
					}
					return errors.New("post-commit sentinel raw text")
				}
				LastUpdate = 0
				commitCalls.Store(0)
				depIDs, err = (&ClientService{}).DepleteClients()
				lostCe = nil
				if !errors.As(err, &lostCe) || lostCe.Code != "COMMIT_UNCERTAIN" {
					t.Errorf("DepleteClients post-commit sentinel expected COMMIT_UNCERTAIN")
				} else if !strings.Contains(err.Error(), "do not repeat") {
					t.Errorf("DepleteClients COMMIT_UNCERTAIN lacks explicit non-blind-retry guidance")
				}
				if err == nil || strings.Contains(err.Error(), "post-commit sentinel") || strings.Contains(err.Error(), "raw text") {
					t.Errorf("DepleteClients leaked raw post-commit sentinel text")
				}
				if commitCalls.Load() != 1 {
					t.Errorf("DepleteClients post-commit seam calls=%d want 1", commitCalls.Load())
				}
				if len(depIDs) != 0 {
					t.Errorf("DepleteClients returned inbound ids on COMMIT_UNCERTAIN: %d", len(depIDs))
				}
				if LastUpdate != 0 {
					t.Errorf("DepleteClients published LastUpdate on COMMIT_UNCERTAIN")
				}
				withClientTxnFreshReadDB(t, db, func(t *testing.T, fresh *gorm.DB) {
					committed := clientTxnReload(t, fresh, lostDeplete.Id)
					if committed.Enable {
						t.Errorf("DepleteClients post-commit storage state was not committed on a fresh connection")
					}
					if count := clientTxnAuditObjCount(t, fresh, "disable", "lost-ack-deplete"); count != 1 {
						t.Errorf("DepleteClients post-commit disable audit count=%d want 1", count)
					}
					if count := clientTxnAuditObjCount(t, fresh, "reset", "lost-ack-deplete"); count != 0 {
						t.Errorf("DepleteClients post-commit unexpectedly reset-audited deplete client")
					}
					usage := clientTxnUsage(t, fresh, lostDeplete.Id)
					if usage.Cycle != 0 || usage.BaseUp != 0 || usage.BaseDown != 0 {
						t.Errorf("DepleteClients post-commit unexpectedly advanced usage")
					}
				})
				if commitCalls.Load() != 1 {
					t.Errorf("DepleteClients post-commit verification triggered seam again")
				}
			})
		})
}

func TestClientDepletionNormalAndBoundaryDualBackend(t *testing.T) {
	runClientTxnIsolated(t, "TestClientDepletionNormalAndBoundaryDualBackend", false,
		clientTxnDualExpectations("normal_boundary_contracts"), nil, func(t *testing.T) {
			withClientTxnDualDB(t, "normal_boundary_contracts", func(t *testing.T, db *gorm.DB) {
				prevLast := LastUpdate
				t.Cleanup(func() { LastUpdate = prevLast })
				dt := time.Now().Unix()
				clientTxnSeedInbound(t, db, 7)

				delayNoPeriodic := clientTxnSeedClient(t, db, &model.Client{
					Name: "delay-no-periodic", Desc: "keep-desc", Remark: "keep-remark",
					Enable: true, DelayStart: true, AutoReset: false, ResetDays: 2,
					Expiry: 111, Volume: 123, NextReset: 222,
				})
				if err := db.Create(&model.ClientUsage{ClientId: delayNoPeriodic.Id, TotalUp: 10, BaseUp: 0}).Error; err != nil {
					t.Fatalf("seed delay usage failed")
				}
				delayPeriodic := clientTxnSeedClient(t, db, &model.Client{
					Name: "delay-periodic", Enable: true, DelayStart: true, AutoReset: true,
					ResetDays: 3, Expiry: 0, NextReset: 444,
				})
				if err := db.Create(&model.ClientUsage{ClientId: delayPeriodic.Id, TotalUp: 20, BaseUp: 0}).Error; err != nil {
					t.Fatalf("seed delay periodic usage failed")
				}
				dueDisabled := clientTxnSeedClient(t, db, &model.Client{
					Name: "due-disabled", Enable: false, DelayStart: false, AutoReset: true,
					ResetDays: 4, NextReset: dt - 1, Inbounds: json.RawMessage(`[7]`),
					Up: 9, Down: 8, TotalUp: 5, TotalDown: 4,
				})
				if err := db.Create(&model.ClientInbound{ClientId: dueDisabled.Id, InboundId: 7, Position: 0}).Error; err != nil {
					t.Fatalf("seed due inbound failed")
				}
				if err := db.Create(&model.ClientUsage{
					ClientId: dueDisabled.Id, TotalUp: 600, TotalDown: 300,
					BaseUp: 100, BaseDown: 50, Cycle: 2,
				}).Error; err != nil {
					t.Fatalf("seed due usage failed")
				}
				zeroDays := clientTxnSeedClient(t, db, &model.Client{
					Name: "zero-days", Enable: false, AutoReset: true, ResetDays: 0, NextReset: dt - 1,
				})

				LastUpdate = 0
				ids, err := (&ClientService{}).ResetClients(db, dt)
				if err != nil {
					t.Errorf("ResetClients normal/boundary call failed")
				}
				if LastUpdate != dt {
					t.Errorf("ResetClients success LastUpdate=%d wanted %d", LastUpdate, dt)
				}
				if len(ids) != 1 || ids[0] != 7 {
					t.Errorf("ResetClients returned inbounds=%v want [7]", ids)
				}
				gotDelay := clientTxnReload(t, db, delayNoPeriodic.Id)
				if gotDelay.Expiry != dt+2*86400 || gotDelay.DelayStart {
					t.Errorf("delay-start non-periodic reset fields wrong expiry=%d delay=%v", gotDelay.Expiry, gotDelay.DelayStart)
				}
				if gotDelay.Desc != "keep-desc" || gotDelay.Remark != "keep-remark" || gotDelay.Volume != 123 || gotDelay.NextReset != 222 || gotDelay.AutoReset {
					t.Errorf("delay-start non-periodic reset touched unrelated fields")
				}
				if u := clientTxnUsage(t, db, delayNoPeriodic.Id); u.BaseUp != 0 || u.Cycle != 0 {
					t.Errorf("delay-start non-periodic reset changed usage")
				}
				gotPeriodic := clientTxnReload(t, db, delayPeriodic.Id)
				if gotPeriodic.NextReset != dt+3*86400 || gotPeriodic.DelayStart || gotPeriodic.Expiry != 0 {
					t.Errorf("delay-start periodic reset fields wrong")
				}
				if u := clientTxnUsage(t, db, delayPeriodic.Id); u.BaseUp != 0 || u.Cycle != 0 {
					t.Errorf("delay-start periodic reset changed usage")
				}
				gotDue := clientTxnReload(t, db, dueDisabled.Id)
				if !gotDue.Enable || gotDue.NextReset != dt+4*86400 {
					t.Errorf("due disabled client not reset/reenabled enable=%v nextResetWrong=%v", gotDue.Enable, gotDue.NextReset != dt+4*86400)
				}
				if gotDue.Up != 9 || gotDue.Down != 8 || gotDue.TotalUp != 5 || gotDue.TotalDown != 4 {
					t.Errorf("reset wrote legacy traffic columns")
				}
				if u := clientTxnUsage(t, db, dueDisabled.Id); u.BaseUp != 600 || u.BaseDown != 300 || u.Cycle != 3 || u.TotalUp != 600 || u.TotalDown != 300 {
					t.Errorf("periodic reset usage mismatch base=%d/%d cycle=%d totals=%d/%d", u.BaseUp, u.BaseDown, u.Cycle, u.TotalUp, u.TotalDown)
				}
				gotZero := clientTxnReload(t, db, zeroDays.Id)
				if gotZero.NextReset != dt-1 || gotZero.Enable {
					t.Errorf("zero reset_days client was modified")
				}
				if audits := clientTxnAudits(t, db, "reset"); len(audits) != 3 {
					t.Errorf("reset audits=%d want 3", len(audits))
				}

				// Caller-owned transactions can still make delay-start changes
				// without publishing before the caller commits.
				LastUpdate = 0
				tx := db.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				if err := tx.Model(&model.Client{}).Where("id = ?", delayNoPeriodic.Id).Update("delay_start", true).Error; err != nil {
					_ = tx.Rollback().Error
					t.Fatal(err)
				}
				if _, err := (&ClientService{}).ResetClients(tx, dt+1); err != nil {
					_ = tx.Rollback().Error
					t.Fatalf("caller-owned delay start: %v", err)
				}
				if got := clientTxnReload(t, tx, delayNoPeriodic.Id); got.DelayStart || got.Expiry != dt+1+2*86400 || LastUpdate != 0 {
					t.Errorf("caller-owned delay start did not stay within its transaction")
				}
				if err := tx.Rollback().Error; err != nil {
					t.Fatal(err)
				}

				// A due rollover needs a settlement lock that lasts through
				// commit. A caller-owned transaction receives a retryable error.
				active := clientTxnSeedClient(t, db, &model.Client{
					Name: "active-tx-reset", Enable: false, AutoReset: true, ResetDays: 6, NextReset: dt - 1,
				})
				tx = db.Begin()
				if tx.Error != nil {
					t.Fatalf("begin active tx failed")
				}
				_, err = (&ClientService{}).ResetClients(tx, dt)
				var resetErr *ClientResourceError
				if !errors.As(err, &resetErr) || resetErr.Code != "DB_BUSY" {
					t.Errorf("ResetClients active tx due rollover error = %v", err)
				}
				if LastUpdate != 0 {
					t.Errorf("ResetClients active tx published LastUpdate before commit")
				}
				if err := tx.Rollback().Error; err != nil {
					t.Fatalf("rollback active tx failed")
				}
				if got := clientTxnReload(t, db, active.Id); got.Enable || got.NextReset != dt-1 {
					t.Errorf("active tx refusal left data changed")
				}
				if LastUpdate != 0 {
					t.Errorf("ResetClients active tx rollback published LastUpdate")
				}

				// Deplete strict > volume, expiry < dt, zero expiry/volume guards.
				over := clientTxnSeedClient(t, db, &model.Client{Name: "over", Enable: true, Volume: 100, Inbounds: json.RawMessage(`[7]`), Remark: "keep"})
				if err := db.Create(&model.ClientInbound{ClientId: over.Id, InboundId: 7, Position: 2}).Error; err != nil {
					t.Fatalf("seed over inbound failed")
				}
				if err := db.Create(&model.ClientUsage{ClientId: over.Id, TotalUp: 101}).Error; err != nil {
					t.Fatalf("seed over usage failed")
				}
				equal := clientTxnSeedClient(t, db, &model.Client{Name: "equal", Enable: true, Volume: 100})
				if err := db.Create(&model.ClientUsage{ClientId: equal.Id, TotalUp: 100}).Error; err != nil {
					t.Fatalf("seed equal usage failed")
				}
				expired := clientTxnSeedClient(t, db, &model.Client{Name: "expired", Enable: true, Expiry: 1, Inbounds: json.RawMessage(`[7]`)})
				if err := db.Create(&model.ClientInbound{ClientId: expired.Id, InboundId: 7, Position: 3}).Error; err != nil {
					t.Fatalf("seed expired inbound failed")
				}
				zeroExpiry := clientTxnSeedClient(t, db, &model.Client{Name: "zero-expiry", Enable: true, Expiry: 0})
				LastUpdate = 0
				depIDs, err := (&ClientService{}).DepleteClients()
				if err != nil {
					t.Errorf("DepleteClients normal call failed")
				}
				if LastUpdate == 0 {
					t.Errorf("DepleteClients success did not publish LastUpdate")
				}
				if got := clientTxnReload(t, db, over.Id); got.Enable || got.Remark != "keep" {
					t.Errorf("volume over client not disabled or field touched")
				}
				if got := clientTxnReload(t, db, equal.Id); !got.Enable {
					t.Errorf("volume equal boundary was disabled")
				}
				if got := clientTxnReload(t, db, expired.Id); got.Enable {
					t.Errorf("expired positive client was not disabled")
				}
				if got := clientTxnReload(t, db, zeroExpiry.Id); !got.Enable {
					t.Errorf("expiry zero client was disabled")
				}
				if len(depIDs) != 1 || depIDs[0] != 7 {
					t.Errorf("DepleteClients inbounds=%v want [7]", depIDs)
				}
				if audits := clientTxnAudits(t, db, "disable"); len(audits) != 2 {
					t.Errorf("disable audits=%d want 2 (over,expired)", len(audits))
				}
			})
		})
}

func TestClientDepletionConcurrentEditsAndDeletePostgres(t *testing.T) {
	scenarios := []string{
		"periodic_edit",
		"delayed_start_edit",
		"delete_not_revived",
		"concurrent_reset_no_duplicate_cycle",
		"deplete_reverse_edit_renewal_skips_deplete",
		"deplete_exact_locked_targets",
		"deplete_scanned_client_renewed",
	}
	evidenceScenarios := []string{
		"periodic_edit",
		"delayed_start_edit",
		"delete_not_revived",
		"concurrent_reset_no_duplicate_cycle",
		"deplete_reverse_edit_renewal_skips_deplete",
		"deplete_scanned_client_renewed",
	}
	runClientTxnIsolated(t, "TestClientDepletionConcurrentEditsAndDeletePostgres", true,
		clientTxnPGExpectations(scenarios...), evidenceScenarios,
		func(t *testing.T) {
			t.Run("periodic_edit", func(t *testing.T) {
				withClientTxnPostgres(t, "periodic_edit", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					const dt = int64(1_700_000_000)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "reset-due", Remark: "before-remark", Desc: "before-desc",
						Enable: true, AutoReset: true, ResetDays: 7, NextReset: dt - 1,
						Expiry: 456789, Volume: 123,
					})
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 500, TotalDown: 300, BaseUp: 0, BaseDown: 0}).Error; err != nil {
						t.Fatalf("seed usage failed")
					}
					LastUpdate = 0
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						prodErr, editorErr, waitEv := clientTxnRunProductionHolderEditor(t, db, b, "periodic_edit",
							func() error {
								_, err := (&ClientService{}).ResetClients(db, dt)
								return err
							},
							func(tx *gorm.DB) error {
								return tx.Model(&model.Client{}).Where("id = ?", c.Id).UpdateColumns(map[string]any{
									"name": "edited-name", "remark": "edited-remark", "desc": "edited-desc",
									"expiry": int64(987654), "volume": int64(999),
								}).Error
							},
							"clients_update")
						ev = waitEv
						if prodErr != nil || editorErr != nil {
							t.Errorf("concurrent reset/edit transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
						}
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					got := clientTxnReload(t, db, c.Id)
					if got.Name != "edited-name" || got.Remark != "edited-remark" || got.Desc != "edited-desc" || got.Expiry != 987654 || got.Volume != 999 {
						t.Errorf("concurrent committed edit was overwritten by reset")
					}
					if got.NextReset != dt+7*86400 || !got.Enable {
						t.Errorf("periodic reset did not advance next_reset")
					}
					usage := clientTxnUsage(t, db, c.Id)
					if usage.BaseUp != 500 || usage.BaseDown != 300 || usage.Cycle != 1 {
						t.Errorf("periodic reset usage/cycle duplicated or wrong base=%d/%d cycle=%d", usage.BaseUp, usage.BaseDown, usage.Cycle)
					}
					if LastUpdate != dt {
						t.Errorf("periodic reset success LastUpdate=%d want %d", LastUpdate, dt)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
						t.Errorf("periodic reset concurrent edit audits=%d want 1", len(audits))
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
			t.Run("delayed_start_edit", func(t *testing.T) {
				withClientTxnPostgres(t, "delayed_start_edit", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					const dt = int64(1_700_000_100)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "delay-original", Remark: "before-remark", Desc: "before-desc",
						Enable: true, DelayStart: true, AutoReset: false, ResetDays: 5,
						Expiry: 111, Volume: 123,
					})
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 10}).Error; err != nil {
						t.Fatalf("seed usage failed")
					}
					LastUpdate = 0
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						prodErr, editorErr, waitEv := clientTxnRunProductionHolderEditor(t, db, b, "delayed_start_edit",
							func() error {
								_, err := (&ClientService{}).ResetClients(db, dt)
								return err
							},
							func(tx *gorm.DB) error {
								return tx.Model(&model.Client{}).Where("id = ?", c.Id).UpdateColumns(map[string]any{
									"name": "edited-name", "remark": "edited-remark", "desc": "edited-desc",
									"expiry": int64(987654), "volume": int64(999),
								}).Error
							},
							"clients_update")
						ev = waitEv
						if prodErr != nil || editorErr != nil {
							t.Errorf("concurrent delayed-start/edit transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
						}
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					got := clientTxnReload(t, db, c.Id)
					if got.Name != "edited-name" || got.Remark != "edited-remark" || got.Desc != "edited-desc" || got.Expiry != 987654 || got.Volume != 999 {
						t.Errorf("concurrent committed edit/renewal was overwritten by delayed-start reset")
					}
					if got.DelayStart {
						t.Errorf("delayed-start flag was not cleared")
					}
					if u := clientTxnUsage(t, db, c.Id); u.BaseUp != 0 || u.Cycle != 0 {
						t.Errorf("delayed-start reset changed usage")
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
						t.Errorf("delayed-start reset audits=%d want 1", len(audits))
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
			t.Run("delete_not_revived", func(t *testing.T) {
				withClientTxnPostgres(t, "delete_not_revived", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					const dt = int64(1_700_000_200)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "delete-due", Enable: true, AutoReset: true, ResetDays: 7, NextReset: dt - 1,
					})
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 500}).Error; err != nil {
						t.Fatalf("seed usage failed")
					}
					LastUpdate = 0
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						prodErr, editorErr, waitEv := clientTxnRunProductionHolderEditor(t, db, b, "delete_not_revived",
							func() error {
								_, err := (&ClientService{}).ResetClients(db, dt)
								return err
							},
							func(tx *gorm.DB) error {
								return tx.Delete(&model.Client{}, c.Id).Error
							},
							"clients_delete")
						ev = waitEv
						if prodErr != nil || editorErr != nil {
							t.Errorf("concurrent reset/delete transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
						}
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					var count int64
					if err := db.Model(&model.Client{}).Where("id = ?", c.Id).Count(&count).Error; err != nil {
						t.Fatalf("count deleted client failed")
					}
					if count != 0 {
						t.Errorf("concurrently deleted client row was revived")
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
			t.Run("concurrent_reset_no_duplicate_cycle", func(t *testing.T) {
				withClientTxnPostgres(t, "concurrent_reset_no_duplicate_cycle", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					dt := time.Now().Unix()
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "double-due", Enable: true, AutoReset: true, ResetDays: 6, NextReset: dt - 1,
					})
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 500, BaseUp: 0, Cycle: 0}).Error; err != nil {
						t.Fatalf("seed usage failed")
					}
					LastUpdate = 0
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						b.arm()
						firstCh := make(chan error, 1)
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							_, err := (&ClientService{}).ResetClients(db, dt)
							firstCh <- err
						}()
						select {
						case <-b.atWrite:
						case <-time.After(8 * time.Second):
							t.Fatalf("first concurrent reset did not reach write barrier")
						}
						holder := b.waitLockIdentity(t, false)
						holderKind := b.requirePIDKind(t, holder.PID, "clients_id_lock_for_update")
						secondCh := make(chan error, 1)
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							_, err := (&ClientService{}).ResetClients(db, dt)
							secondCh <- err
						}()
						waiter := b.waitLockIdentity(t, true)
						ev = clientTxnObserveWait(t, db, "concurrent_reset_no_duplicate_cycle", holder, waiter.PID, holderKind,
							"clients_id_lock_for_update", "RowShareLock")
						b.release()
						if err := clientTxnWaitErr(t, firstCh, "first concurrent reset"); err != nil {
							t.Errorf("first reset failed")
						}
						if err := clientTxnWaitErr(t, secondCh, "second concurrent reset"); err != nil {
							t.Errorf("second reset failed")
						}
						b.requirePIDKind(t, waiter.PID, "clients_id_lock_for_update")
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					got := clientTxnReload(t, db, c.Id)
					if got.NextReset != dt+6*86400 || !got.Enable {
						t.Errorf("concurrent reset left wrong next_reset/enable")
					}
					usage := clientTxnUsage(t, db, c.Id)
					if usage.Cycle != 1 || usage.BaseUp != 500 {
						t.Errorf("concurrent reset duplicated the period: cycle=%d base=%d", usage.Cycle, usage.BaseUp)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
						t.Errorf("concurrent reset wrote duplicate audits=%d", len(audits))
					}
					if LastUpdate != dt {
						t.Errorf("concurrent reset LastUpdate=%d want %d", LastUpdate, dt)
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
			t.Run("deplete_reverse_edit_renewal_skips_deplete", func(t *testing.T) {
				withClientTxnPostgres(t, "deplete_reverse_edit_renewal_skips_deplete", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					clientTxnSeedInbound(t, db, 7)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "reverse-renewal", Enable: true, Volume: 0, Expiry: 1,
						Inbounds: json.RawMessage(`[7]`), Remark: "before",
					})
					if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: 7, Position: 0}).Error; err != nil {
						t.Fatalf("seed reverse inbound failed")
					}
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 0, BaseUp: 0}).Error; err != nil {
						t.Fatalf("seed reverse usage failed")
					}
					LastUpdate = 0
					futureExpiry := time.Now().Unix() + 30*86400
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						editorTx := db.Begin()
						if editorTx.Error != nil {
							t.Fatalf("begin reverse editor tx failed")
						}
						committed := false
						defer func() {
							if !committed {
								_ = editorTx.Rollback().Error
							}
						}()
						if err := editorTx.Model(&model.Client{}).Where("id = ?", c.Id).UpdateColumns(map[string]any{
							"expiry": futureExpiry, "remark": "renewed-first",
						}).Error; err != nil {
							t.Fatalf("reverse editor update failed")
						}
						editorIdent, err := clientTxnCapturePGIdentity(editorTx)
						if err != nil {
							t.Fatalf("capture reverse editor identity failed")
						}
						editorKind := b.requirePIDKind(t, editorIdent.PID, "clients_update")
						type reverseResult struct {
							ids []uint
							err error
						}
						prodCh := make(chan reverseResult, 1)
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							ids, err := (&ClientService{}).DepleteClients()
							prodCh <- reverseResult{ids: ids, err: err}
						}()
						prodIdent := b.waitLockIdentity(t, false)
						ev = clientTxnObserveWait(t, db, "deplete_reverse_edit_renewal_skips_deplete",
							editorIdent, prodIdent.PID, editorKind, "clients_id_lock_for_update", "RowExclusiveLock")
						if err := editorTx.Commit().Error; err != nil {
							t.Errorf("reverse editor commit failed")
						} else {
							committed = true
						}
						var reverseRes reverseResult
						select {
						case reverseRes = <-prodCh:
						case <-time.After(8 * time.Second):
							t.Fatalf("timed out waiting for deplete after reverse renewal commit")
						}
						if reverseRes.err != nil {
							t.Errorf("DepleteClients failed after reverse renewal")
						}
						if len(reverseRes.ids) != 0 {
							t.Errorf("reverse renewal returned inbound ids=%d want 0", len(reverseRes.ids))
						}
						b.requirePIDKind(t, prodIdent.PID, "clients_id_lock_for_update")
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					got := clientTxnReload(t, db, c.Id)
					if !got.Enable || got.Expiry != futureExpiry || got.Remark != "renewed-first" {
						t.Errorf("reverse renewal client was disabled or fields changed")
					}
					if got.Expiry <= time.Now().Unix() {
						t.Errorf("reverse renewal expiry did not remain future")
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
						t.Errorf("reverse renewal wrote reset audits=%d", len(audits))
					}
					if audits := clientTxnAudits(t, db, "disable"); len(audits) != 0 {
						t.Errorf("reverse renewal wrote disable audits=%d", len(audits))
					}
					if LastUpdate != 0 {
						t.Errorf("reverse renewal published LastUpdate=%d", LastUpdate)
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
			t.Run("deplete_exact_locked_targets", func(t *testing.T) {
				withClientTxnPostgres(t, "deplete_exact_locked_targets", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					clientTxnSeedInbound(t, db, 7)
					over := clientTxnSeedClient(t, db, &model.Client{
						Name: "scan-over", Enable: true, Volume: 100, Inbounds: json.RawMessage(`[7]`),
					})
					if err := db.Create(&model.ClientInbound{ClientId: over.Id, InboundId: 7, Position: 0}).Error; err != nil {
						t.Fatalf("seed over inbound failed")
					}
					if err := db.Create(&model.ClientUsage{ClientId: over.Id, TotalUp: 150}).Error; err != nil {
						t.Fatalf("seed over usage failed")
					}
					notYet := clientTxnSeedClient(t, db, &model.Client{
						Name: "new-candidate", Enable: true, Volume: 100,
					})
					if err := db.Create(&model.ClientUsage{ClientId: notYet.Id, TotalUp: 50}).Error; err != nil {
						t.Fatalf("seed notYet usage failed")
					}
					LastUpdate = 0
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						b.arm()
						prodCh := make(chan error, 1)
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							_, err := (&ClientService{}).DepleteClients()
							prodCh <- err
						}()
						select {
						case <-b.atWrite:
						case err := <-prodCh:
							if err != nil {
								t.Errorf("deplete exited before write barrier")
							}
							t.Fatalf("deplete exited before write barrier")
						case <-time.After(8 * time.Second):
							t.Fatalf("deplete write barrier timeout")
						}
						holder := b.waitLockIdentity(t, false)
						b.requirePIDKind(t, holder.PID, "clients_id_lock_for_update")
						lockVarsFound := false
						for _, sqlEv := range b.eventsForPID(holder.PID) {
							if sqlEv.Kind != "clients_id_lock_for_update" {
								continue
							}
							ids := clientTxnUintVars(sqlEv.Vars)
							lockVarsFound = true
							hasOver := false
							hasNotYet := false
							for _, id := range ids {
								if id == over.Id {
									hasOver = true
								}
								if id == notYet.Id {
									hasNotYet = true
								}
							}
							if !hasOver || hasNotYet {
								t.Errorf("ordered lock target set mismatch has_over=%v has_not_yet=%v", hasOver, hasNotYet)
							}
						}
						if !lockVarsFound {
							t.Errorf("ordered lock statement vars not recorded")
						}
						editorCompletedBeforeRelease := false
						if err := db.Transaction(func(tx *gorm.DB) error {
							return tx.Model(&model.Client{}).Where("id = ?", notYet.Id).Update("volume", 1).Error
						}); err != nil {
							t.Errorf("concurrent candidate edit failed")
						} else {
							editorCompletedBeforeRelease = true
						}
						if !editorCompletedBeforeRelease || clientTxnReload(t, db, notYet.Id).Volume != 1 {
							t.Errorf("unlocked candidate editor did not commit while production paused")
						}
						b.release()
						if err := clientTxnWaitErr(t, prodCh, "deplete after candidate edit"); err != nil {
							t.Errorf("DepleteClients failed after concurrent candidate edit")
						}
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					if got := clientTxnReload(t, db, over.Id); got.Enable {
						t.Errorf("scanned over-quota client was not disabled")
					}
					if got := clientTxnReload(t, db, notYet.Id); !got.Enable {
						t.Errorf("unlocked newly-entering candidate was disabled by broad UPDATE")
					}
					audits := clientTxnAudits(t, db, "disable")
					if len(audits) != 1 || string(audits[0].Obj) != `"scan-over"` {
						t.Errorf("disable audit rows=%d want only scan-over", len(audits))
					}
					if LastUpdate == 0 {
						t.Errorf("DepleteClients success did not publish LastUpdate")
					}
				})
			})
			t.Run("deplete_scanned_client_renewed", func(t *testing.T) {
				withClientTxnPostgres(t, "deplete_scanned_client_renewed", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					clientTxnSeedInbound(t, db, 7)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "renewed-over", Enable: true, Volume: 100, Inbounds: json.RawMessage(`[7]`),
					})
					if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: 7, Position: 0}).Error; err != nil {
						t.Fatalf("seed inbound failed")
					}
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 150}).Error; err != nil {
						t.Fatalf("seed usage failed")
					}
					LastUpdate = 0
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						prodErr, editorErr, waitEv := clientTxnRunProductionHolderEditor(t, db, b, "deplete_scanned_client_renewed",
							func() error {
								_, err := (&ClientService{}).DepleteClients()
								return err
							},
							func(tx *gorm.DB) error {
								return tx.Model(&model.Client{}).Where("id = ?", c.Id).UpdateColumns(map[string]any{
									"volume": int64(1000), "remark": "renewed-remark",
								}).Error
							},
							"clients_update")
						ev = waitEv
						if prodErr != nil || editorErr != nil {
							t.Errorf("concurrent deplete/renewal transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
						}
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					got := clientTxnReload(t, db, c.Id)
					if got.Enable {
						t.Errorf("scanned depleting client was silently skipped after concurrent renewal")
					}
					if got.Volume != 1000 || got.Remark != "renewed-remark" {
						t.Errorf("concurrent renewal edit was overwritten")
					}
					audits := clientTxnAudits(t, db, "disable")
					if len(audits) != 1 || string(audits[0].Obj) != `"renewed-over"` {
						t.Errorf("disable audit mismatch with actual changed set rows=%d", len(audits))
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
		})
}

// ---- real SQL recorder and cross-chunk scale coverage ----------------------

type clientTxnSQLEvent struct {
	Op           string
	Kind         string
	SQL          string
	RowsAffected int64
	BatchRows    int
	Vars         []any
	Failed       bool
}

type clientTxnSQLRecorder struct {
	db     *gorm.DB
	mu     sync.Mutex
	events []clientTxnSQLEvent
}

func clientTxnReflectLen(tx *gorm.DB) int {
	if tx == nil || tx.Statement == nil {
		return 0
	}
	values := []reflect.Value{tx.Statement.ReflectValue}
	if tx.Statement.Dest != nil {
		values = append(values, reflect.ValueOf(tx.Statement.Dest))
	}
	for _, v := range values {
		if !v.IsValid() {
			continue
		}
		for v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface {
			if v.IsNil() {
				v = reflect.Value{}
				break
			}
			v = v.Elem()
		}
		if v.IsValid() && (v.Kind() == reflect.Slice || v.Kind() == reflect.Array) {
			return v.Len()
		}
	}
	return 0
}

func clientTxnNormalizeSQL(sql string) string {
	withoutQuotes := strings.Map(func(r rune) rune {
		if r == '`' || r == '"' {
			return -1
		}
		return r
	}, strings.Join(strings.Fields(strings.ToUpper(sql)), " "))
	return strings.TrimSuffix(withoutQuotes, ";")
}

func clientTxnClassifySQL(sql string) string {
	norm := clientTxnNormalizeSQL(sql)
	switch {
	case strings.HasPrefix(norm, "SELECT ID FROM CLIENTS") && strings.Contains(norm, "WHERE ID IN") &&
		strings.Contains(norm, "ORDER BY ID ASC") && strings.HasSuffix(norm, "FOR UPDATE"):
		return "clients_id_lock_for_update"
	case strings.HasPrefix(norm, "UPDATE CLIENTS SET "):
		return "clients_update"
	case strings.HasPrefix(norm, "DELETE FROM CLIENTS"):
		return "clients_delete"
	case strings.HasPrefix(norm, "INSERT INTO CHANGES "):
		return "changes_insert"
	case strings.Contains(norm, "CLIENT_USAGE"):
		return "client_usage"
	case strings.HasPrefix(norm, "PRAGMA "):
		return "pragma"
	case strings.HasPrefix(norm, "SELECT "):
		return "select"
	default:
		return "other"
	}
}

func (r *clientTxnSQLRecorder) record(op string) func(*gorm.DB) {
	return func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		ev := clientTxnSQLEvent{
			Op:           op,
			SQL:          tx.Statement.SQL.String(),
			RowsAffected: tx.RowsAffected,
			BatchRows:    clientTxnReflectLen(tx),
			Vars:         append([]any(nil), tx.Statement.Vars...),
			Failed:       tx.Error != nil,
		}
		ev.Kind = clientTxnClassifySQL(ev.SQL)
		r.mu.Lock()
		r.events = append(r.events, ev)
		r.mu.Unlock()
	}
}

func installClientTxnSQLRecorder(db *gorm.DB) (*clientTxnSQLRecorder, error) {
	r := &clientTxnSQLRecorder{db: db}
	if err := db.Callback().Query().After("gorm:query").Register("test:client_txn_rec_query", r.record("query")); err != nil {
		return nil, err
	}
	if err := db.Callback().Create().After("gorm:create").Register("test:client_txn_rec_create", r.record("create")); err != nil {
		return nil, err
	}
	if err := db.Callback().Update().After("gorm:update").Register("test:client_txn_rec_update", r.record("update")); err != nil {
		return nil, err
	}
	if err := db.Callback().Delete().After("gorm:delete").Register("test:client_txn_rec_delete", r.record("delete")); err != nil {
		return nil, err
	}
	if err := db.Callback().Raw().After("gorm:raw").Register("test:client_txn_rec_raw", r.record("raw")); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *clientTxnSQLRecorder) remove() {
	if r == nil || r.db == nil {
		return
	}
	_ = r.db.Callback().Query().Remove("test:client_txn_rec_query")
	_ = r.db.Callback().Create().Remove("test:client_txn_rec_create")
	_ = r.db.Callback().Update().Remove("test:client_txn_rec_update")
	_ = r.db.Callback().Delete().Remove("test:client_txn_rec_delete")
	_ = r.db.Callback().Raw().Remove("test:client_txn_rec_raw")
}

func (r *clientTxnSQLRecorder) snapshot() []clientTxnSQLEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]clientTxnSQLEvent(nil), r.events...)
}

func (r *clientTxnSQLRecorder) reset() {
	r.mu.Lock()
	r.events = nil
	r.mu.Unlock()
}

func clientTxnUintVars(vars []any) []uint {
	var ids []uint
	for _, raw := range vars {
		switch v := raw.(type) {
		case uint:
			ids = append(ids, v)
		case []uint:
			ids = append(ids, v...)
		case []any:
			ids = append(ids, clientTxnUintVars(v)...)
		}
	}
	return ids
}

type clientTxnScaleFixture struct {
	clientIDs  []uint
	inboundIDs []uint
	dt         int64
}

func clientTxnSeedScaleFixture(t *testing.T, db *gorm.DB, count int, failName string, failIndex int) *clientTxnScaleFixture {
	t.Helper()
	fixture := &clientTxnScaleFixture{dt: time.Now().Unix()}
	inbounds := make([]model.Inbound, count)
	for i := range inbounds {
		inbounds[i] = model.Inbound{
			Type: "trojan", Tag: fmt.Sprintf("scale-in-%d", i+1), Enable: true,
			Addrs: json.RawMessage(`["127.0.0.1"]`), OutJson: json.RawMessage(`{}`),
			Options: json.RawMessage(`{"listen_port":443}`),
		}
	}
	if err := db.CreateInBatches(inbounds, 200).Error; err != nil {
		t.Fatalf("seed scale inbounds failed")
	}
	if err := db.Order("id ASC").Find(&inbounds).Error; err != nil {
		t.Fatalf("reload scale inbounds failed")
	}
	for i := range inbounds {
		fixture.inboundIDs = append(fixture.inboundIDs, inbounds[i].Id)
	}
	clients := make([]model.Client, count)
	for i := range clients {
		name := fmt.Sprintf("scale-c-%04d", i+1)
		if failName != "" && i == failIndex {
			name = failName
		}
		clients[i] = model.Client{
			Name: name, Enable: false, DelayStart: false, AutoReset: true, ResetDays: 7,
			NextReset: fixture.dt - 1000, Expiry: 1, Volume: 0,
			Up: 7, Down: 8, TotalUp: 9, TotalDown: 10,
			Config: json.RawMessage(`{}`), Links: json.RawMessage(`[]`),
			Inbounds: json.RawMessage(fmt.Sprintf("[%d]", fixture.inboundIDs[i])),
		}
	}
	if err := db.CreateInBatches(clients, 200).Error; err != nil {
		t.Fatalf("seed scale clients failed")
	}
	if err := db.Order("id ASC").Find(&clients).Error; err != nil {
		t.Fatalf("reload scale clients failed")
	}
	usages := make([]model.ClientUsage, count)
	relations := make([]model.ClientInbound, count)
	for i := range clients {
		fixture.clientIDs = append(fixture.clientIDs, clients[i].Id)
		usages[i] = model.ClientUsage{
			ClientId: clients[i].Id, TotalUp: int64(1000 + i), TotalDown: int64(2000 + i),
			BaseUp: 0, BaseDown: 0, OnlineAt: int64(i + 1), Cycle: 0,
		}
		relations[i] = model.ClientInbound{ClientId: clients[i].Id, InboundId: fixture.inboundIDs[i], Position: 0}
	}
	if err := db.CreateInBatches(usages, 200).Error; err != nil {
		t.Fatalf("seed scale usage failed")
	}
	if err := db.CreateInBatches(relations, 200).Error; err != nil {
		t.Fatalf("seed scale relations failed")
	}
	return fixture
}

func clientTxnInstallLaterChunkFailure(t *testing.T, db *gorm.DB, action, markerName string) func() {
	t.Helper()
	backend := db.Dialector.Name()
	if backend == "postgres" {
		threshold := 400
		if action == "disable" {
			threshold = 901
		}
		if err := db.Exec(fmt.Sprintf(`CREATE OR REPLACE FUNCTION client_txn_fail_later_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.action = '%s' AND NEW.id > %d THEN
    RAISE EXCEPTION 'injected later chunk failure';
  END IF;
  RETURN NEW;
END $$`, action, threshold)).Error; err != nil {
			t.Fatalf("create scale failure function failed")
		}
		if err := db.Exec(`CREATE TRIGGER client_txn_fail_later BEFORE INSERT ON changes FOR EACH ROW EXECUTE FUNCTION client_txn_fail_later_fn()`).Error; err != nil {
			t.Fatalf("create scale failure trigger failed")
		}
		return func() {
			_ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_fail_later ON changes`).Error
			_ = db.Exec(`DROP FUNCTION IF EXISTS client_txn_fail_later_fn()`).Error
		}
	}
	if err := db.Exec(fmt.Sprintf(`CREATE TRIGGER client_txn_fail_later BEFORE INSERT ON changes
WHEN NEW.action = '%s' AND NEW.obj LIKE '%%%s%%'
BEGIN SELECT RAISE(ABORT, 'injected later chunk failure'); END`, action, markerName)).Error; err != nil {
		t.Fatalf("create sqlite scale failure trigger failed")
	}
	return func() { _ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_fail_later`).Error }
}

func clientTxnInstallUsageUpdateSkipTrigger(t *testing.T, db *gorm.DB, clientID uint) func() {
	t.Helper()
	if db.Dialector.Name() == "postgres" {
		if err := db.Exec(fmt.Sprintf(`CREATE OR REPLACE FUNCTION client_txn_usage_skip_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.client_id = %d THEN
    RETURN NULL;
  END IF;
  RETURN NEW;
END $$`, clientID)).Error; err != nil {
			t.Fatalf("create usage skip function failed")
		}
		if err := db.Exec(`CREATE TRIGGER client_txn_usage_skip BEFORE UPDATE ON client_usage FOR EACH ROW EXECUTE FUNCTION client_txn_usage_skip_fn()`).Error; err != nil {
			t.Fatalf("create usage skip trigger failed")
		}
		return func() {
			_ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_usage_skip ON client_usage`).Error
			_ = db.Exec(`DROP FUNCTION IF EXISTS client_txn_usage_skip_fn()`).Error
		}
	}
	if err := db.Exec(fmt.Sprintf(`CREATE TRIGGER client_txn_usage_skip BEFORE UPDATE ON client_usage WHEN OLD.client_id = %d BEGIN SELECT RAISE(IGNORE); END`, clientID)).Error; err != nil {
		t.Fatalf("create sqlite usage skip trigger failed")
	}
	return func() { _ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_usage_skip`).Error }
}

func clientTxnAssertAuditBatchBounds(t *testing.T, events []clientTxnSQLEvent, expectedEvents, expectedRows int) {
	t.Helper()
	auditEvents := 0
	auditRows := 0
	for _, ev := range events {
		if ev.Kind != "changes_insert" {
			continue
		}
		auditEvents++
		if ev.Failed {
			t.Errorf("audit insert reported an error")
		}
		if ev.BatchRows > dataQueryChunk {
			t.Errorf("audit insert batch rows=%d exceeds existing chunk=%d", ev.BatchRows, dataQueryChunk)
		}
		if ev.RowsAffected != int64(ev.BatchRows) {
			t.Errorf("audit insert rows_affected=%d does not match batch_rows=%d", ev.RowsAffected, ev.BatchRows)
		}
		auditRows += ev.BatchRows
	}
	if auditEvents != expectedEvents || auditRows != expectedRows {
		t.Errorf("audit insert events=%d rows=%d want events=%d rows=%d", auditEvents, auditRows, expectedEvents, expectedRows)
	}
}

func clientTxnAssertOrderedLockEvents(t *testing.T, events []clientTxnSQLEvent, backend string, expectedIDs []uint) {
	t.Helper()
	if backend != "postgres" {
		return
	}
	chunks := (len(expectedIDs) + dataQueryChunk - 1) / dataQueryChunk
	count := 0
	var gotIDs []uint
	for _, ev := range events {
		if ev.Kind != "clients_id_lock_for_update" {
			continue
		}
		count++
		ids := clientTxnUintVars(ev.Vars)
		if len(ids) == 0 || len(ids) > dataQueryChunk {
			t.Errorf("lock chunk rows=%d outside 1..%d", len(ids), dataQueryChunk)
		}
		for i := 1; i < len(ids); i++ {
			if ids[i-1] >= ids[i] {
				t.Errorf("lock chunk ids are not strictly ascending")
			}
		}
		gotIDs = append(gotIDs, ids...)
	}
	if count != chunks {
		t.Errorf("ordered lock statements=%d want %d", count, chunks)
	}
	if len(gotIDs) != len(expectedIDs) {
		t.Errorf("locked id count=%d want %d", len(gotIDs), len(expectedIDs))
		return
	}
	for i := range expectedIDs {
		if gotIDs[i] != expectedIDs[i] {
			t.Errorf("global lock acquisition order mismatch at position %d", i)
			return
		}
	}
}

func clientTxnAssertClientUpdateChunks(t *testing.T, events []clientTxnSQLEvent, expectedIDs []uint) {
	t.Helper()
	chunks := (len(expectedIDs) + dataQueryChunk - 1) / dataQueryChunk
	updateEvents := 0
	for _, ev := range events {
		if ev.Kind != "clients_update" {
			continue
		}
		updateEvents++
		if ev.RowsAffected <= 0 || ev.RowsAffected > dataQueryChunk {
			t.Errorf("client update rows_affected=%d outside 1..%d", ev.RowsAffected, dataQueryChunk)
		}
		ids := clientTxnUintVars(ev.Vars)
		if len(ids) != int(ev.RowsAffected) {
			t.Errorf("client update id/rows mismatch ids=%d rows=%d", len(ids), ev.RowsAffected)
			continue
		}
		for i := 1; i < len(ids); i++ {
			if ids[i-1] >= ids[i] {
				t.Errorf("client update chunk ids not strictly ascending")
				break
			}
		}
	}
	if updateEvents < chunks {
		t.Errorf("client update statements=%d fewer than chunk count=%d", updateEvents, chunks)
	}
}

func TestClientDepletionBatchBoundsDualBackend(t *testing.T) {
	runClientTxnIsolated(t, "TestClientDepletionBatchBoundsDualBackend", false,
		clientTxnDualExpectations("batch_bounds_scale"), nil, func(t *testing.T) {
			withClientTxnDualDB(t, "batch_bounds_scale", func(t *testing.T, db *gorm.DB) {
				const count = 501
				prevLast := LastUpdate
				t.Cleanup(func() { LastUpdate = prevLast })

				fixture := clientTxnSeedScaleFixture(t, db, count, "", -1)
				expectedIDs := normalizeUintList(append([]uint(nil), fixture.clientIDs...))
				expectedInbounds := normalizeUintList(append([]uint(nil), fixture.inboundIDs...))

				rec, err := installClientTxnSQLRecorder(db)
				if err != nil {
					t.Fatalf("install sql recorder failed")
				}
				defer rec.remove()
				LastUpdate = 0
				inboundIDs, err := (&ClientService{}).DepleteClients()
				if err != nil {
					t.Fatalf("scale DepleteClients failed")
				}
				events := rec.snapshot()
				clientTxnAssertAuditBatchBounds(t, events, 4, 2*count)
				clientTxnAssertOrderedLockEvents(t, events, db.Dialector.Name(), expectedIDs)
				clientTxnAssertClientUpdateChunks(t, events, expectedIDs)
				chunks := (count + dataQueryChunk - 1) / dataQueryChunk
				if len(events) > 20*chunks {
					t.Errorf("total SQL statements=%d exceeds bounded %d", len(events), 20*chunks)
				}
				if len(inboundIDs) != count {
					t.Errorf("first round inbound ids=%d want %d", len(inboundIDs), count)
				} else {
					for i := range expectedInbounds {
						if inboundIDs[i] != expectedInbounds[i] {
							t.Errorf("first round inbound order mismatch at %d", i)
							break
						}
					}
				}
				if LastUpdate == 0 {
					t.Errorf("first round did not publish LastUpdate")
				}
				firstLast := LastUpdate
				var clients []model.Client
				if err := db.Order("id ASC").Find(&clients).Error; err != nil {
					t.Fatalf("reload scale clients failed")
				}
				for i := range clients {
					c := clients[i]
					if c.Enable || c.NextReset <= fixture.dt || c.Expiry != 1 || c.Up != 7 || c.Down != 8 || c.TotalUp != 9 || c.TotalDown != 10 {
						t.Errorf("scale client final state mismatch at index %d enable=%v expiry=%d legacy=%d/%d/%d/%d", i, c.Enable, c.Expiry, c.Up, c.Down, c.TotalUp, c.TotalDown)
						break
					}
				}
				usageRows, err := database.LoadClientUsage(db, fixture.clientIDs)
				if err != nil {
					t.Fatalf("reload scale usage failed")
				}
				for i, id := range fixture.clientIDs {
					u := usageRows[id]
					wantUp := int64(1000 + i)
					wantDown := int64(2000 + i)
					if u.Cycle != 1 || u.BaseUp != u.TotalUp || u.BaseDown != u.TotalDown || u.TotalUp != wantUp || u.TotalDown != wantDown {
						t.Errorf("scale usage mismatch at index %d cycle=%d bases_match=%v", i, u.Cycle, u.BaseUp == u.TotalUp && u.BaseDown == u.TotalDown)
						break
					}
				}
				if audits := clientTxnAudits(t, db, "reset"); len(audits) != count {
					t.Errorf("reset audits=%d want %d", len(audits), count)
				}
				if audits := clientTxnAudits(t, db, "disable"); len(audits) != count {
					t.Errorf("disable audits=%d want %d", len(audits), count)
				}

				// Second round: no residual reset/deplete, no duplicate cycle/audit/LastUpdate.
				rec.reset()
				LastUpdate = 0
				secondInbounds, err := (&ClientService{}).DepleteClients()
				if err != nil {
					t.Errorf("second scale DepleteClients failed")
				}
				secondEvents := rec.snapshot()
				if len(secondInbounds) != 0 {
					t.Errorf("second round returned inbound ids=%d want 0", len(secondInbounds))
				}
				if LastUpdate != 0 {
					t.Errorf("second round published LastUpdate despite no changes")
				}
				for _, ev := range secondEvents {
					if ev.Kind == "changes_insert" || ev.Kind == "clients_update" {
						t.Errorf("second round wrote business rows kind=%s", ev.Kind)
					}
				}
				if audits := clientTxnAudits(t, db, "reset"); len(audits) != count {
					t.Errorf("second round duplicated reset audits=%d", len(audits))
				}
				if audits := clientTxnAudits(t, db, "disable"); len(audits) != count {
					t.Errorf("second round duplicated disable audits=%d", len(audits))
				}
				usageRows2, _ := database.LoadClientUsage(db, fixture.clientIDs)
				for _, id := range fixture.clientIDs {
					if usageRows2[id].Cycle != 1 {
						t.Errorf("second round duplicated cycle=%d", usageRows2[id].Cycle)
						break
					}
				}
				if LastUpdate != 0 || firstLast == 0 {
					t.Errorf("LastUpdate round contract violated")
				}
				auditEventCount := 0
				maxAuditBatch := 0
				for _, ev := range events {
					if ev.Kind == "changes_insert" {
						auditEventCount++
						if ev.BatchRows > maxAuditBatch {
							maxAuditBatch = ev.BatchRows
						}
					}
				}
				t.Logf("CLIENT_TXN_SCALE_METRIC backend=%s clients=%d total_sql=%d audit_events=%d max_audit_batch=%d", db.Dialector.Name(), count, len(events), auditEventCount, maxAuditBatch)
			})
		})
}

func clientTxnRunScaleFailure(t *testing.T, db *gorm.DB, failAction string) {
	t.Helper()
	const count = 501
	prevLast := LastUpdate
	t.Cleanup(func() { LastUpdate = prevLast })
	fixture := clientTxnSeedScaleFixture(t, db, count, "fail-later", 449)
	cleanupTrigger := clientTxnInstallLaterChunkFailure(t, db, failAction, "fail-later")
	defer cleanupTrigger()
	rec, err := installClientTxnSQLRecorder(db)
	if err != nil {
		t.Fatalf("install sql recorder failed")
	}
	defer rec.remove()
	LastUpdate = 0
	ids, err := (&ClientService{}).DepleteClients()
	if err == nil {
		t.Errorf("later chunk failure was not returned")
	} else {
		var ce *ClientResourceError
		if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
			t.Errorf("later chunk failure expected safe DB_ERROR after rollback")
		}
		if strings.Contains(err.Error(), "injected") || strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "postgres://") {
			t.Errorf("later chunk failure leaked raw internal text")
		}
	}
	if len(ids) != 0 {
		t.Errorf("later chunk failure returned inbound ids=%d", len(ids))
	}
	if LastUpdate != 0 {
		t.Errorf("later chunk failure published LastUpdate")
	}
	events := rec.snapshot()
	successAuditBatches := 0
	sawFailedAudit := false
	for _, ev := range events {
		if ev.Kind != "changes_insert" {
			continue
		}
		if ev.Failed {
			sawFailedAudit = true
			continue
		}
		if ev.BatchRows > dataQueryChunk {
			t.Errorf("successful audit insert batch rows=%d exceeds chunk", ev.BatchRows)
		}
		if ev.RowsAffected == int64(ev.BatchRows) && ev.BatchRows > 0 {
			successAuditBatches++
		}
	}
	if !sawFailedAudit {
		t.Errorf("later chunk failure did not hit real audit insert SQL")
	}
	wantSuccess := 1
	if failAction == "disable" {
		wantSuccess = 3
	}
	if successAuditBatches != wantSuccess {
		t.Errorf("audit batches committed before later failure=%d want %d", successAuditBatches, wantSuccess)
	}
	for _, clientID := range fixture.clientIDs[:1] {
		got := clientTxnReload(t, db, clientID)
		if got.Enable || got.NextReset != fixture.dt-1000 || got.Expiry != 1 || got.Up != 7 || got.Down != 8 || got.TotalUp != 9 || got.TotalDown != 10 {
			t.Errorf("later chunk failure left client changed")
		}
	}
	var clientCount int64
	if err := db.Model(&model.Client{}).Where("id IN ? AND (enable = ? OR next_reset <> ?)", fixture.clientIDs, true, fixture.dt-1000).Count(&clientCount).Error; err != nil {
		t.Fatalf("count rolled back clients failed")
	}
	if clientCount != 0 {
		t.Errorf("later chunk failure left %d clients changed", clientCount)
	}
	if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
		t.Errorf("later chunk failure left reset audits=%d", len(audits))
	}
	if audits := clientTxnAudits(t, db, "disable"); len(audits) != 0 {
		t.Errorf("later chunk failure left disable audits=%d", len(audits))
	}
	usageRows, err := database.LoadClientUsage(db, fixture.clientIDs)
	if err != nil {
		t.Fatalf("reload rolled back usage failed")
	}
	for _, id := range fixture.clientIDs {
		if u := usageRows[id]; u.Cycle != 0 || u.BaseUp != 0 || u.BaseDown != 0 {
			t.Errorf("later chunk failure left usage advanced cycle=%d", u.Cycle)
			break
		}
	}
}

func clientTxnRunScaleUsageResetLaterChunk(t *testing.T, db *gorm.DB) {
	t.Helper()
	const count = 501
	prevLast := LastUpdate
	t.Cleanup(func() { LastUpdate = prevLast })
	fixture := clientTxnSeedScaleFixture(t, db, count, "", -1)
	cleanupTrigger := clientTxnInstallUsageUpdateSkipTrigger(t, db, fixture.clientIDs[450])
	defer cleanupTrigger()
	rec, err := installClientTxnSQLRecorder(db)
	if err != nil {
		t.Fatalf("install sql recorder failed")
	}
	defer rec.remove()
	LastUpdate = 0
	ids, err := (&ClientService{}).DepleteClients()
	if err == nil {
		t.Errorf("later client_usage chunk skip was not returned")
	} else {
		var ce *ClientResourceError
		if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
			t.Errorf("later client_usage chunk skip expected safe DB_ERROR")
		}
		if strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "UPDATE") || strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), "RAISE") {
			t.Errorf("later client_usage chunk skip leaked raw internal text")
		}
	}
	if len(ids) != 0 {
		t.Errorf("later client_usage chunk skip returned inbound ids=%d", len(ids))
	}
	if LastUpdate != 0 {
		t.Errorf("later client_usage chunk skip published LastUpdate")
	}
	events := rec.snapshot()
	sawFirstChunk := false
	sawShortSecondChunk := false
	for _, ev := range events {
		if ev.Kind != "client_usage" || ev.Op != "update" {
			continue
		}
		if ev.RowsAffected == 400 {
			sawFirstChunk = true
		}
		if ev.RowsAffected == 100 {
			sawShortSecondChunk = true
		}
	}
	if !sawFirstChunk || !sawShortSecondChunk {
		t.Errorf("expected local first chunk 400 and short second chunk 100 usage updates first=%v second=%v", sawFirstChunk, sawShortSecondChunk)
	}
	var clientCount int64
	if err := db.Model(&model.Client{}).Where("id IN ? AND (enable = ? OR next_reset <> ?)", fixture.clientIDs, true, fixture.dt-1000).Count(&clientCount).Error; err != nil {
		t.Fatalf("count rolled back clients failed")
	}
	if clientCount != 0 {
		t.Errorf("later client_usage chunk skip left %d clients changed", clientCount)
	}
	usageRows, err := database.LoadClientUsage(db, fixture.clientIDs)
	if err != nil {
		t.Fatalf("reload rolled back usage failed")
	}
	for _, id := range fixture.clientIDs {
		u := usageRows[id]
		if u.Cycle != 0 || u.BaseUp != 0 || u.BaseDown != 0 {
			t.Errorf("later client_usage chunk skip left usage changed cycle=%d", u.Cycle)
			break
		}
	}
	if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
		t.Errorf("later client_usage chunk skip left reset audits=%d", len(audits))
	}
	if audits := clientTxnAudits(t, db, "disable"); len(audits) != 0 {
		t.Errorf("later client_usage chunk skip left disable audits=%d", len(audits))
	}
}

func TestClientDepletionBatchFailureRollbackDualBackend(t *testing.T) {
	runClientTxnIsolated(t, "TestClientDepletionBatchFailureRollbackDualBackend", false,
		clientTxnDualExpectations("reset_audit_later_chunk", "disable_audit_later_chunk", "usage_reset_later_chunk"), nil,
		func(t *testing.T) {
			t.Run("reset_audit_later_chunk", func(t *testing.T) {
				withClientTxnDualDB(t, "reset_audit_later_chunk", func(t *testing.T, db *gorm.DB) {
					clientTxnRunScaleFailure(t, db, "reset")
				})
			})
			t.Run("disable_audit_later_chunk", func(t *testing.T) {
				withClientTxnDualDB(t, "disable_audit_later_chunk", func(t *testing.T, db *gorm.DB) {
					clientTxnRunScaleFailure(t, db, "disable")
				})
			})
			t.Run("usage_reset_later_chunk", func(t *testing.T) {
				withClientTxnDualDB(t, "usage_reset_later_chunk", func(t *testing.T, db *gorm.DB) {
					clientTxnRunScaleUsageResetLaterChunk(t, db)
				})
			})
		})
}

func clientTxnRunSilentWriteCase(t *testing.T, mode, target string) {
	t.Helper()
	withClientTxnSQLite(t, func(t *testing.T, db *gorm.DB) {
		prevLast := LastUpdate
		t.Cleanup(func() { LastUpdate = prevLast })
		clientTxnSeedInbound(t, db, 7)
		dt := time.Now().Unix()
		var client *model.Client
		if mode == "reset" {
			client = clientTxnSeedClient(t, db, &model.Client{
				Name: "silent-audit-reset", Enable: false, AutoReset: true, ResetDays: 5,
				NextReset: dt - 1, Inbounds: json.RawMessage(`[7]`),
			})
			if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 300, TotalDown: 200, BaseUp: 0, BaseDown: 0, Cycle: 0}).Error; err != nil {
				t.Fatalf("seed silent reset usage failed")
			}
		} else {
			client = clientTxnSeedClient(t, db, &model.Client{
				Name: "silent-audit-deplete", Enable: true, Volume: 100, Inbounds: json.RawMessage(`[7]`),
			})
			if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 150, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0}).Error; err != nil {
				t.Fatalf("seed silent deplete usage failed")
			}
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: 7, Position: 0}).Error; err != nil {
			t.Fatalf("seed silent inbound failed")
		}
		var triggerSQL string
		switch target {
		case "client_update":
			triggerSQL = fmt.Sprintf(`CREATE TRIGGER client_txn_silent_ignore BEFORE UPDATE ON clients WHEN OLD.id = %d BEGIN SELECT RAISE(IGNORE); END`, client.Id)
		case "audit_insert":
			action := "reset"
			if mode == "deplete" {
				action = "disable"
			}
			triggerSQL = fmt.Sprintf(`CREATE TRIGGER client_txn_silent_ignore BEFORE INSERT ON changes WHEN NEW.action = '%s' AND NEW.obj LIKE '%%silent-audit-%s%%' BEGIN SELECT RAISE(IGNORE); END`, action, mode)
		default:
			t.Fatalf("unknown silent write target")
		}
		if err := db.Exec(triggerSQL).Error; err != nil {
			t.Fatalf("create silent write trigger failed")
		}
		defer func() { _ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_silent_ignore`).Error }()

		LastUpdate = 0
		var ids []uint
		var err error
		if mode == "reset" {
			ids, err = (&ClientService{}).ResetClients(db, dt)
		} else {
			ids, err = (&ClientService{}).DepleteClients()
		}
		if err == nil {
			t.Errorf("silent write (%s/%s) was not rejected", mode, target)
		} else {
			var ce *ClientResourceError
			if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
				t.Errorf("silent write (%s/%s) expected safe DB_ERROR", mode, target)
			}
			if strings.Contains(err.Error(), "RAISE") || strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "postgres://") {
				t.Errorf("silent write (%s/%s) leaked raw DB text", mode, target)
			}
		}
		if len(ids) != 0 {
			t.Errorf("silent write (%s/%s) returned inbound ids=%d", mode, target, len(ids))
		}
		if LastUpdate != 0 {
			t.Errorf("silent write (%s/%s) published LastUpdate", mode, target)
		}
		got := clientTxnReload(t, db, client.Id)
		if mode == "reset" {
			if got.Enable || got.NextReset != dt-1 {
				t.Errorf("silent write reset left client changed enable=%v", got.Enable)
			}
		} else if !got.Enable {
			t.Errorf("silent write deplete left client disabled")
		}
		u := clientTxnUsage(t, db, client.Id)
		if u.Cycle != 0 || u.BaseUp != 0 {
			t.Errorf("silent write (%s/%s) left usage advanced cycle=%d base_up=%d", mode, target, u.Cycle, u.BaseUp)
		}
		if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
			t.Errorf("silent write (%s/%s) left reset audits=%d", mode, target, len(audits))
		}
		if audits := clientTxnAudits(t, db, "disable"); len(audits) != 0 {
			t.Errorf("silent write (%s/%s) left disable audits=%d", mode, target, len(audits))
		}
	})
}

func TestClientDepletionSQLiteSilentWriteGuards(t *testing.T) {
	runClientTxnIsolated(t, "TestClientDepletionSQLiteSilentWriteGuards", false,
		clientTxnSQLiteExpectations(
			"reset_client_update_raise_ignore", "reset_audit_insert_raise_ignore",
			"deplete_client_update_raise_ignore", "deplete_audit_insert_raise_ignore",
		), nil, func(t *testing.T) {
			t.Run("reset_client_update_raise_ignore", func(t *testing.T) {
				clientTxnRunBackendScenario(t, "reset_client_update_raise_ignore", config.DBSQLite, func(t *testing.T) {
					clientTxnRunSilentWriteCase(t, "reset", "client_update")
				})
			})
			t.Run("reset_audit_insert_raise_ignore", func(t *testing.T) {
				clientTxnRunBackendScenario(t, "reset_audit_insert_raise_ignore", config.DBSQLite, func(t *testing.T) {
					clientTxnRunSilentWriteCase(t, "reset", "audit_insert")
				})
			})
			t.Run("deplete_client_update_raise_ignore", func(t *testing.T) {
				clientTxnRunBackendScenario(t, "deplete_client_update_raise_ignore", config.DBSQLite, func(t *testing.T) {
					clientTxnRunSilentWriteCase(t, "deplete", "client_update")
				})
			})
			t.Run("deplete_audit_insert_raise_ignore", func(t *testing.T) {
				clientTxnRunBackendScenario(t, "deplete_audit_insert_raise_ignore", config.DBSQLite, func(t *testing.T) {
					clientTxnRunSilentWriteCase(t, "deplete", "audit_insert")
				})
			})
		})
}

func clientTxnAssertSafeUsageResetError(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s was accepted without error", label)
		return
	}
	var ce *ClientResourceError
	if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
		t.Errorf("%s expected safe DB_ERROR", label)
	}
	if strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "UPDATE") || strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), "RAISE") {
		t.Errorf("%s leaked raw internal text", label)
	}
}

func TestClientDepletionUsageResetAffectedDualBackend(t *testing.T) {
	scenarios := []string{"reset_usage_skip_rejected", "deplete_usage_skip_rejected", "reset_missing_usage_backfilled"}
	runClientTxnIsolated(t, "TestClientDepletionUsageResetAffectedDualBackend", false,
		clientTxnDualExpectations(scenarios...), nil, func(t *testing.T) {
			t.Run("reset_usage_skip_rejected", func(t *testing.T) {
				withClientTxnDualDB(t, "reset_usage_skip_rejected", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					const dt = int64(1_700_000_000)
					clientTxnSeedInbound(t, db, 7)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "usage-skip-reset", Enable: false, AutoReset: true, ResetDays: 5,
						NextReset: dt - 10, Inbounds: json.RawMessage(`[7]`),
					})
					if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: 7, Position: 0}).Error; err != nil {
						t.Fatalf("seed inbound relation failed")
					}
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 300, TotalDown: 200, BaseUp: 0, BaseDown: 0, Cycle: 0}).Error; err != nil {
						t.Fatalf("seed usage failed")
					}
					cleanupTrigger := clientTxnInstallUsageUpdateSkipTrigger(t, db, c.Id)
					defer cleanupTrigger()
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetClients(db, dt)
					clientTxnAssertSafeUsageResetError(t, err, "ResetClients skipped client_usage update")
					if len(ids) != 0 {
						t.Errorf("ResetClients skipped usage returned inbound ids=%d", len(ids))
					}
					if LastUpdate != 0 {
						t.Errorf("ResetClients skipped usage published LastUpdate")
					}
					got := clientTxnReload(t, db, c.Id)
					if got.Enable || got.NextReset != dt-10 {
						t.Errorf("ResetClients skipped usage left client committed")
					}
					if u := clientTxnUsage(t, db, c.Id); u.Cycle != 0 || u.BaseUp != 0 || u.BaseDown != 0 {
						t.Errorf("ResetClients skipped usage left usage changed cycle=%d", u.Cycle)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
						t.Errorf("ResetClients skipped usage left reset audits=%d", len(audits))
					}
				})
			})
			t.Run("deplete_usage_skip_rejected", func(t *testing.T) {
				withClientTxnDualDB(t, "deplete_usage_skip_rejected", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					dt := time.Now().Unix()
					clientTxnSeedInbound(t, db, 7)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "usage-skip-deplete", Enable: false, AutoReset: true, ResetDays: 5,
						NextReset: dt - 10, Expiry: 1, Inbounds: json.RawMessage(`[7]`),
					})
					if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: 7, Position: 0}).Error; err != nil {
						t.Fatalf("seed deplete inbound failed")
					}
					if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 300, TotalDown: 200, BaseUp: 0, BaseDown: 0, Cycle: 0}).Error; err != nil {
						t.Fatalf("seed deplete usage failed")
					}
					cleanupTrigger := clientTxnInstallUsageUpdateSkipTrigger(t, db, c.Id)
					defer cleanupTrigger()
					LastUpdate = 0
					ids, err := (&ClientService{}).DepleteClients()
					clientTxnAssertSafeUsageResetError(t, err, "DepleteClients skipped client_usage update")
					if len(ids) != 0 {
						t.Errorf("DepleteClients skipped usage returned inbound ids=%d", len(ids))
					}
					if LastUpdate != 0 {
						t.Errorf("DepleteClients skipped usage published LastUpdate")
					}
					got := clientTxnReload(t, db, c.Id)
					if got.Enable || got.NextReset != dt-10 || got.Expiry != 1 {
						t.Errorf("DepleteClients skipped usage left client committed")
					}
					if u := clientTxnUsage(t, db, c.Id); u.Cycle != 0 || u.BaseUp != 0 || u.BaseDown != 0 {
						t.Errorf("DepleteClients skipped usage left usage changed cycle=%d", u.Cycle)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
						t.Errorf("DepleteClients skipped usage left reset audits=%d", len(audits))
					}
					if audits := clientTxnAudits(t, db, "disable"); len(audits) != 0 {
						t.Errorf("DepleteClients skipped usage left disable audits=%d", len(audits))
					}
				})
			})
			t.Run("reset_missing_usage_backfilled", func(t *testing.T) {
				withClientTxnDualDB(t, "reset_missing_usage_backfilled", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					const dt = int64(1_700_000_000)
					clientTxnSeedInbound(t, db, 7)
					c := clientTxnSeedClient(t, db, &model.Client{
						Name: "missing-usage-reset", Enable: false, AutoReset: true, ResetDays: 5,
						NextReset: dt - 10, Inbounds: json.RawMessage(`[7]`),
						Up: 30, Down: 40, TotalUp: 70, TotalDown: 80, OnlineAt: 1700000000,
					})
					if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: 7, Position: 0}).Error; err != nil {
						t.Fatalf("seed missing usage inbound failed")
					}
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetClients(db, dt)
					if err != nil {
						t.Errorf("ResetClients missing usage backfill failed")
					}
					if LastUpdate != dt {
						t.Errorf("ResetClients missing usage LastUpdate=%d want %d", LastUpdate, dt)
					}
					if len(ids) != 1 || ids[0] != 7 {
						t.Errorf("ResetClients missing usage inbound ids=%d want 1", len(ids))
					}
					got := clientTxnReload(t, db, c.Id)
					if !got.Enable || got.NextReset != dt+5*86400 {
						t.Errorf("ResetClients missing usage client not reset")
					}
					u := clientTxnUsage(t, db, c.Id)
					if u.TotalUp != 100 || u.TotalDown != 120 || u.BaseUp != 100 || u.BaseDown != 120 || u.Cycle != 1 || u.OnlineAt != 1700000000 {
						t.Errorf("ResetClients missing usage backfill wrong total/base/cycle/online")
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 {
						t.Errorf("ResetClients missing usage audits=%d want 1", len(audits))
					}
				})
			})
		})
}

func TestClientDepletionMarkerVerification(t *testing.T) {
	expected := []clientTxnExpectedScenario{
		{Scenario: "scenario_a", Backend: config.DBSQLite, Status: "pass"},
		{Scenario: "scenario_a", Backend: config.DBPostgres, Status: "skip", Reason: "pg_dsn_unset"},
	}
	good := []byte("--- PASS: something\n    fake.go:1: CLIENT_TXN_SCENARIO scenario=scenario_a backend=sqlite status=pass\n    fake.go:2: CLIENT_TXN_SCENARIO scenario=scenario_a backend=postgres status=skip reason=pg_dsn_unset\n")
	if _, cleanup, err := clientTxnVerifyChildOutput(good, expected, nil); err != nil || cleanup {
		t.Errorf("good dual marker output was rejected")
	}
	cases := []struct {
		name     string
		output   string
		expected []clientTxnExpectedScenario
	}{
		{"duplicate", string(good) + "    fake.go:3: CLIENT_TXN_SCENARIO scenario=scenario_a backend=sqlite status=pass\n", expected},
		{"missing_postgres", "    fake.go:1: CLIENT_TXN_SCENARIO scenario=scenario_a backend=sqlite status=pass\n", expected},
		{"unexpected_backend", string(good) + "    fake.go:3: CLIENT_TXN_SCENARIO scenario=scenario_a backend=postgres status=pass\n", []clientTxnExpectedScenario{expected[0]}},
		{"wrong_status", "    fake.go:1: CLIENT_TXN_SCENARIO scenario=scenario_a backend=sqlite status=pass\n    fake.go:2: CLIENT_TXN_SCENARIO scenario=scenario_a backend=postgres status=pass\n", expected},
		{"malformed_sentinel", "CLIENT_TXN_SCENARIO scenario=scenario_a backend=sqlite status=pass sentinel-value\n", expected},
		{"malformed_evidence_sentinel", "CLIENT_TXN_EVIDENCE scenario=scenario_a sentinel-value\n", expected},
		{"cleanup_marker", string(good) + "CLIENT_TXN_CHILD_CLEANUP_FAILED sentinel-value\n", expected},
	}
	for _, tc := range cases {
		_, cleanup, err := clientTxnVerifyChildOutput([]byte(tc.output), tc.expected, nil)
		if err == nil && !cleanup {
			t.Errorf("bad marker case %s was accepted", tc.name)
			continue
		}
		if err != nil && strings.Contains(err.Error(), "sentinel-value") {
			t.Errorf("bad marker case %s echoed raw sentinel", tc.name)
		}
	}
	if _, _, err := clientTxnVerifyChildOutput(good, expected, []string{"scenario_a"}); err == nil {
		t.Errorf("missing expected evidence was accepted")
	}
	goodEvidence := []byte("CLIENT_TXN_EVIDENCE scenario=scenario_a holder_pid=101 holder_xid=55 waiter_pid=102 blocker=101 holder_sql=clients_id_lock_for_update waiter_sql=clients_update clients_lock_mode=RowShareLock wait_event_type=Lock wait_event=transactionid\n")
	if ev, _, err := clientTxnVerifyChildOutput(goodEvidence, nil, []string{"scenario_a"}); err != nil || ev["scenario_a"].WaiterPID != 102 {
		t.Errorf("good evidence marker was rejected")
	}
	badEvidence := []byte("CLIENT_TXN_EVIDENCE scenario=scenario_a holder_pid=101 holder_xid=55 waiter_pid=102 blocker=102 holder_sql=clients_id_lock_for_update waiter_sql=clients_update clients_lock_mode=RowShareLock wait_event_type=Lock wait_event=transactionid\n")
	if _, _, err := clientTxnVerifyChildOutput(badEvidence, nil, []string{"scenario_a"}); err == nil {
		t.Errorf("blocker mismatch evidence was accepted")
	}
}
