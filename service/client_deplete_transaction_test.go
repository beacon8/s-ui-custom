package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const clientTxnChildEnv = "SUI_CLIENT_TXN_CHILD"

// runClientTxnIsolated runs the body in a child of the same test binary so
// global GORM callbacks/commit seams can never leak into sibling tests. The
// parent only logs safe counts/controlled evidence markers, never raw output.
func runClientTxnIsolated(t *testing.T, name string, body func(*testing.T)) {
	t.Helper()
	if os.Getenv(clientTxnChildEnv) == name {
		body(t)
		return
	}
	tmp, err := os.MkdirTemp("", "sui-client-txn-")
	if err != nil {
		t.Fatalf("client txn child temp dir failed")
	}
	_ = os.Chmod(tmp, 0o700)
	defer os.RemoveAll(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$", "-test.v=true", "-test.count=1")
	env := make([]string, 0, len(os.Environ())+2)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, clientTxnChildEnv+"=") || strings.HasPrefix(item, "TMPDIR=") {
			continue
		}
		env = append(env, item)
	}
	env = append(env, "TMPDIR="+tmp, clientTxnChildEnv+"="+name)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		exitCode = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
	}
	timedOut := ctx.Err() == context.DeadlineExceeded
	for _, line := range strings.Split(string(out), "\n") {
		if idx := strings.Index(line, "CLIENT_TXN_EVIDENCE "); idx >= 0 {
			t.Log(line[idx:])
		}
	}
	t.Logf("CLIENT_TXN_SUBPROCESS test=%s timed_out=%v exit_code=%d output_bytes=%d success=%v", name, timedOut, exitCode, len(out), err == nil)
	if err != nil {
		t.Fatalf("isolated client transaction test %s failed: timed_out=%v exit_code=%d output_bytes=%d", name, timedOut, exitCode, len(out))
	}
}

func withClientTxnDualDB(t *testing.T, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("init dual backend test db failed")
		}
		defer closeTestDB(t)
		fn(t, database.GetDB())
	})
}

func withClientTxnPostgres(t *testing.T, fn func(*testing.T, *gorm.DB)) {
	t.Helper()
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("init postgres test db failed")
	}
	defer closeTestDB(t)
	fn(t, database.GetDB())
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

type clientTxnBarrier struct {
	db                    *gorm.DB
	sawRowLock            atomic.Bool
	lockQueryCalls        atomic.Int32
	secondLockAttempt     chan struct{}
	secondLockAttemptOnce sync.Once
	paused                atomic.Bool
	atWrite               chan struct{}
	releaseCh             chan struct{}
	releaseOnce           sync.Once
	wg                    sync.WaitGroup
}

func installClientTxnBarrier(db *gorm.DB) (*clientTxnBarrier, error) {
	b := &clientTxnBarrier{
		db:                db,
		atWrite:           make(chan struct{}),
		releaseCh:         make(chan struct{}),
		secondLockAttempt: make(chan struct{}),
	}
	queryName := "test:client_txn_barrier_query"
	createName := "test:client_txn_barrier_create"
	updateName := "test:client_txn_barrier_update"
	rawName := "test:client_txn_barrier_raw"
	observeQuery := func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		if raw, ok := tx.Statement.Clauses["FOR"]; ok {
			if locking, ok := raw.Expression.(clause.Locking); ok && strings.EqualFold(locking.Strength, clause.LockingStrengthUpdate) {
				b.sawRowLock.Store(true)
				if b.lockQueryCalls.Add(1) >= 2 {
					b.secondLockAttemptOnce.Do(func() { close(b.secondLockAttempt) })
				}
			}
		}
	}
	pauseWrite := func(*gorm.DB) {
		if !b.paused.CompareAndSwap(false, true) {
			return
		}
		close(b.atWrite)
		<-b.releaseCh
	}
	if err := db.Callback().Query().Before("gorm:query").Register(queryName, observeQuery); err != nil {
		return nil, err
	}
	if err := db.Callback().Create().Before("gorm:create").Register(createName, pauseWrite); err != nil {
		return nil, err
	}
	if err := db.Callback().Update().Before("gorm:update").Register(updateName, pauseWrite); err != nil {
		return nil, err
	}
	if err := db.Callback().Raw().Before("gorm:raw").Register(rawName, pauseWrite); err != nil {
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
	_ = b.db.Callback().Query().Remove("test:client_txn_barrier_query")
	_ = b.db.Callback().Create().Remove("test:client_txn_barrier_create")
	_ = b.db.Callback().Update().Remove("test:client_txn_barrier_update")
	_ = b.db.Callback().Raw().Remove("test:client_txn_barrier_raw")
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
			os.Exit(9)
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

func clientTxnEditorTx(db *gorm.DB, editor func(*gorm.DB) error, pidCh chan<- int) error {
	tx := db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	if err := tx.Exec("SET LOCAL lock_timeout = '5000ms'").Error; err != nil {
		_ = tx.Rollback().Error
		return err
	}
	if pidCh != nil {
		var pid int
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
			_ = tx.Rollback().Error
			return err
		}
		pidCh <- pid
	}
	if err := editor(tx); err != nil {
		_ = tx.Rollback().Error
		return err
	}
	if err := tx.Commit().Error; err != nil {
		return err
	}
	return nil
}

func clientTxnObserveAnyPGBlocked(t *testing.T, db *gorm.DB) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		var waiters []struct {
			Pid int
		}
		err := db.Raw(`SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND cardinality(pg_blocking_pids(pid)) = 1`).Scan(&waiters).Error
		if err != nil {
			t.Fatalf("observe PG blocked waiter failed")
		}
		if len(waiters) == 1 {
			return clientTxnObservePGBlocked(t, db, waiters[0].Pid)
		}
		if len(waiters) > 1 {
			t.Fatalf("expected one blocked PG waiter, got %d", len(waiters))
		}
		if time.Now().After(deadline) {
			t.Fatalf("concurrent reset did not block on production row lock")
		}
	}
}

func clientTxnObservePGBlocked(t *testing.T, db *gorm.DB, waiterPID int) string {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		var row struct {
			Blockers  string
			WaitType  string
			WaitEvent string
		}
		err := db.Raw(`SELECT COALESCE(array_to_string(pg_blocking_pids(?), ','), '') AS blockers,
			COALESCE(wait_event_type, '') AS wait_type,
			COALESCE(wait_event, '') AS wait_event
			FROM pg_stat_activity WHERE pid = ? AND datname = current_database()`, waiterPID, waiterPID).Scan(&row).Error
		if err != nil {
			t.Fatalf("observe PG lock wait failed")
		}
		if row.Blockers != "" {
			parts := strings.Split(row.Blockers, ",")
			if len(parts) != 1 {
				t.Fatalf("PG waiter expected exactly one blocker, got %d", len(parts))
			}
			holderPID, err := strconv.Atoi(parts[0])
			if err != nil || holderPID <= 0 || holderPID == waiterPID {
				t.Fatalf("invalid PG blocker pid")
			}
			var holder struct {
				Pid          int
				Xid          string
				RelationMode string
			}
			err = db.Raw(`SELECT a.pid AS pid,
				COALESCE((SELECT l.transactionid::text FROM pg_locks l WHERE l.pid = a.pid AND l.locktype = 'transactionid' AND l.granted LIMIT 1),
				         COALESCE(a.backend_xid::text, '')) AS xid,
				COALESCE((SELECT l.mode FROM pg_locks l WHERE l.pid = a.pid AND l.locktype = 'relation' AND l.relation = ?::regclass AND l.mode = 'RowShareLock' AND l.granted LIMIT 1), '') AS relation_mode
				FROM pg_stat_activity a WHERE a.pid = ? AND a.datname = current_database()`, "clients", holderPID).Scan(&holder).Error
			if err != nil {
				t.Fatalf("observe PG lock holder failed")
			}
			if holder.Pid != holderPID || holder.Xid == "" || holder.RelationMode == "" {
				t.Fatalf("PG lock holder evidence incomplete xid=%v relation_mode=%v", holder.Xid != "", holder.RelationMode != "")
			}
			evidence := fmt.Sprintf("CLIENT_TXN_EVIDENCE pg_lock waiter_pid=%d holder_pid=%d holder_xid=%s blockers=1 lock_clause=FOR_UPDATE wait_event_type=%s wait_event=%s clients_lock_mode=%s", waiterPID, holderPID, holder.Xid, row.WaitType, row.WaitEvent, holder.RelationMode)
			t.Log(evidence)
			return evidence
		}
		if time.Now().After(deadline) {
			t.Fatalf("PG locked-path editor did not block on production row lock")
		}
	}
}

// runClientTxnBarrierConcurrent starts production until its first write
// barrier. If the production path has locked rows (PostgreSQL), the editor is
// run in a real concurrent transaction and must wait on the production row
// lock until production commits; otherwise (old/unlocked path) the editor
// commits first while production is paused. All waits are bounded and all
// goroutines are registered for cleanup before callbacks are removed.
func runClientTxnBarrierConcurrent(
	t *testing.T,
	db *gorm.DB,
	b *clientTxnBarrier,
	production func() error,
	editor func(*gorm.DB) error,
) (prodErr error, editorErr error) {
	t.Helper()
	prodCh := make(chan error, 1)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		prodCh <- production()
	}()
	select {
	case <-b.atWrite:
	case err := <-prodCh:
		return err, nil
	case <-time.After(8 * time.Second):
		t.Fatalf("production did not reach first-write barrier")
	}
	defer b.release()
	if !b.sawRowLock.Load() {
		editorErr = db.Transaction(func(tx *gorm.DB) error { return editor(tx) })
		b.release()
		prodErr = clientTxnWaitErr(t, prodCh, "production after unlocked editor")
		return prodErr, editorErr
	}
	pidCh := make(chan int, 1)
	editorCh := make(chan error, 1)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		editorCh <- clientTxnEditorTx(db, editor, pidCh)
	}()
	var pid int
	select {
	case pid = <-pidCh:
	case err := <-editorCh:
		editorErr = err
		b.release()
		prodErr = clientTxnWaitErr(t, prodCh, "production after early editor")
		return prodErr, editorErr
	case <-time.After(5 * time.Second):
		t.Fatalf("concurrent editor did not reach lock attempt")
	}
	clientTxnObservePGBlocked(t, db, pid)
	b.release()
	prodErr = clientTxnWaitErr(t, prodCh, "production after locked editor")
	editorErr = clientTxnWaitErr(t, editorCh, "concurrent editor after production commit")
	return prodErr, editorErr
}

// ---- tests -----------------------------------------------------------------

func TestClientDepletionTransactionRollbackAndPublishDualBackend(t *testing.T) {
	runClientTxnIsolated(t, "TestClientDepletionTransactionRollbackAndPublishDualBackend", func(t *testing.T) {
		withClientTxnDualDB(t, func(t *testing.T, db *gorm.DB) {
			prevCommit := clientResourceCommit
			prevLast := LastUpdate
			t.Cleanup(func() {
				clientResourceCommit = prevCommit
				LastUpdate = prevLast
			})
			const dt = int64(1_500_000_000)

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
			clientResourceCommit = func(tx *gorm.DB) error { return errors.New("injected commit failure raw text") }
			ids, err := (&ClientService{}).ResetClients(db, dt)
			if err == nil {
				t.Errorf("ResetClients commit failure was not returned")
			} else {
				if err.Error() == "injected commit failure raw text" || strings.Contains(err.Error(), "injected commit failure") {
					t.Errorf("ResetClients returned raw commit error text")
				}
				var ce *ClientResourceError
				if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
					t.Errorf("ResetClients commit failure expected DB_ERROR after real rollback, got code=%v", ce != nil && ce.Code == "DB_ERROR")
				}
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
			depIDs, err := (&ClientService{}).DepleteClients()
			if err == nil {
				t.Errorf("DepleteClients commit failure was not returned")
			} else {
				if strings.Contains(err.Error(), "injected commit failure") {
					t.Errorf("DepleteClients returned raw commit error text")
				}
				var ce *ClientResourceError
				if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
					t.Errorf("DepleteClients commit failure expected DB_ERROR after real rollback, got code=%v", ce != nil && ce.Code == "DB_ERROR")
				}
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

			// A rollback failure after a commit error must classify COMMIT_UNCERTAIN.
			clientResourceCommit = func(tx *gorm.DB) error {
				if rbErr := tx.Rollback().Error; rbErr != nil {
					return rbErr
				}
				return errors.New("injected commit failure raw text")
			}
			LastUpdate = 0
			_, err = (&ClientService{}).ResetClients(db, dt)
			var uncertain *ClientResourceError
			if !errors.As(err, &uncertain) || uncertain.Code != "COMMIT_UNCERTAIN" {
				t.Errorf("ResetClients commit+rollback failure expected COMMIT_UNCERTAIN, got code=%v", uncertain != nil && uncertain.Code == "COMMIT_UNCERTAIN")
			}
			if LastUpdate != 0 {
				t.Errorf("ResetClients published LastUpdate on uncertain commit")
			}
			clientResourceCommit = func(tx *gorm.DB) error {
				if rbErr := tx.Rollback().Error; rbErr != nil {
					return rbErr
				}
				return errors.New("injected commit failure raw text")
			}
			LastUpdate = 0
			_, err = (&ClientService{}).DepleteClients()
			uncertain = nil
			if !errors.As(err, &uncertain) || uncertain.Code != "COMMIT_UNCERTAIN" {
				t.Errorf("DepleteClients commit+rollback failure expected COMMIT_UNCERTAIN, got code=%v", uncertain != nil && uncertain.Code == "COMMIT_UNCERTAIN")
			}
			if LastUpdate != 0 {
				t.Errorf("DepleteClients published LastUpdate on uncertain commit")
			}
		})
	})
}

func TestClientDepletionNormalAndBoundaryDualBackend(t *testing.T) {
	runClientTxnIsolated(t, "TestClientDepletionNormalAndBoundaryDualBackend", func(t *testing.T) {
		withClientTxnDualDB(t, func(t *testing.T, db *gorm.DB) {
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

			// Active transaction caller: ResetClients must not publish early;
			// caller rollback leaves LastUpdate and data untouched.
			LastUpdate = 0
			active := clientTxnSeedClient(t, db, &model.Client{
				Name: "active-tx-reset", Enable: false, AutoReset: true, ResetDays: 6, NextReset: dt - 1,
			})
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatalf("begin active tx failed")
			}
			if _, err := (&ClientService{}).ResetClients(tx, dt); err != nil {
				_ = tx.Rollback()
				t.Errorf("ResetClients active tx failed")
			}
			if LastUpdate != 0 {
				t.Errorf("ResetClients active tx published LastUpdate before commit")
			}
			if err := tx.Rollback().Error; err != nil {
				t.Fatalf("rollback active tx failed")
			}
			if got := clientTxnReload(t, db, active.Id); got.Enable || got.NextReset != dt-1 {
				t.Errorf("ResetClients active tx rollback left data changed")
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
	runClientTxnIsolated(t, "TestClientDepletionConcurrentEditsAndDeletePostgres", func(t *testing.T) {
		t.Run("periodic_edit", func(t *testing.T) {
			withClientTxnPostgres(t, func(t *testing.T, db *gorm.DB) {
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
				withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
					prodErr, editorErr := runClientTxnBarrierConcurrent(t, db, b,
						func() error {
							_, err := (&ClientService{}).ResetClients(db, dt)
							return err
						},
						func(tx *gorm.DB) error {
							return tx.Model(&model.Client{}).Where("id = ?", c.Id).UpdateColumns(map[string]any{
								"name": "edited-name", "remark": "edited-remark", "desc": "edited-desc",
								"expiry": int64(987654), "volume": int64(999),
							}).Error
						})
					if prodErr != nil || editorErr != nil {
						t.Errorf("concurrent reset/edit transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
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
			})
		})
		t.Run("delayed_start_edit", func(t *testing.T) {
			withClientTxnPostgres(t, func(t *testing.T, db *gorm.DB) {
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
				withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
					prodErr, editorErr := runClientTxnBarrierConcurrent(t, db, b,
						func() error {
							_, err := (&ClientService{}).ResetClients(db, dt)
							return err
						},
						func(tx *gorm.DB) error {
							return tx.Model(&model.Client{}).Where("id = ?", c.Id).UpdateColumns(map[string]any{
								"name": "edited-name", "remark": "edited-remark", "desc": "edited-desc",
								"expiry": int64(987654), "volume": int64(999),
							}).Error
						})
					if prodErr != nil || editorErr != nil {
						t.Errorf("concurrent delayed-start/edit transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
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
			})
		})
		t.Run("delete_not_revived", func(t *testing.T) {
			withClientTxnPostgres(t, func(t *testing.T, db *gorm.DB) {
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
				withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
					prodErr, editorErr := runClientTxnBarrierConcurrent(t, db, b,
						func() error {
							_, err := (&ClientService{}).ResetClients(db, dt)
							return err
						},
						func(tx *gorm.DB) error {
							return tx.Delete(&model.Client{}, c.Id).Error
						})
					if prodErr != nil || editorErr != nil {
						t.Errorf("concurrent reset/delete transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
					}
				})
				var count int64
				if err := db.Model(&model.Client{}).Where("id = ?", c.Id).Count(&count).Error; err != nil {
					t.Fatalf("count deleted client failed")
				}
				if count != 0 {
					t.Errorf("concurrently deleted client row was revived")
				}
			})
		})
		t.Run("concurrent_reset_no_duplicate_cycle", func(t *testing.T) {
			withClientTxnPostgres(t, func(t *testing.T, db *gorm.DB) {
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
				withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
					firstCh := make(chan error, 1)
					b.wg.Add(1)
					go func() {
						defer b.wg.Done()
						_, err := (&ClientService{}).ResetClients(db, dt)
						firstCh <- err
					}()
					clientTxnWaitSignal(t, b.atWrite, "first concurrent reset write")
					secondCh := make(chan error, 1)
					b.wg.Add(1)
					go func() {
						defer b.wg.Done()
						_, err := (&ClientService{}).ResetClients(db, dt)
						secondCh <- err
					}()
					var secondErr error
					secondDone := false
					select {
					case <-b.secondLockAttempt:
						// New locked path: the second caller read candidates then
						// waits on the row lock before its own write.
						clientTxnObserveAnyPGBlocked(t, db)
					case secondErr = <-secondCh:
						secondDone = true
						if secondErr != nil {
							t.Errorf("second reset failed before barrier release")
						}
					case <-time.After(8 * time.Second):
						t.Fatalf("second concurrent reset neither completed nor reached row lock")
					}
					b.release()
					if err := clientTxnWaitErr(t, firstCh, "first concurrent reset"); err != nil {
						t.Errorf("first reset failed")
					}
					if !secondDone {
						secondErr = clientTxnWaitErr(t, secondCh, "second concurrent reset")
						if secondErr != nil {
							t.Errorf("second reset failed")
						}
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
			})
		})
		t.Run("deplete_exact_locked_targets", func(t *testing.T) {
			withClientTxnPostgres(t, func(t *testing.T, db *gorm.DB) {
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
					prodCh := make(chan error, 1)
					b.wg.Add(1)
					go func() {
						defer b.wg.Done()
						_, err := (&ClientService{}).DepleteClients()
						prodCh <- err
					}()
					clientTxnWaitSignal(t, b.atWrite, "deplete write barrier")
					// This row was not in the pre-lock candidate set; a later
					// edit makes it over-quota while production is paused.
					if err := db.Transaction(func(tx *gorm.DB) error {
						return tx.Model(&model.Client{}).Where("id = ?", notYet.Id).Update("volume", 1).Error
					}); err != nil {
						b.release()
						t.Fatalf("concurrent candidate edit failed")
					}
					b.release()
					if err := clientTxnWaitErr(t, prodCh, "deplete after candidate edit"); err != nil {
						t.Errorf("DepleteClients failed after concurrent candidate edit")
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
			withClientTxnPostgres(t, func(t *testing.T, db *gorm.DB) {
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
				withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
					prodErr, editorErr := runClientTxnBarrierConcurrent(t, db, b,
						func() error {
							_, err := (&ClientService{}).DepleteClients()
							return err
						},
						func(tx *gorm.DB) error {
							return tx.Model(&model.Client{}).Where("id = ?", c.Id).UpdateColumns(map[string]any{
								"volume": int64(1000), "remark": "renewed-remark",
							}).Error
						})
					if prodErr != nil || editorErr != nil {
						t.Errorf("concurrent deplete/renewal transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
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
			})
		})
	})
}
