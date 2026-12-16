package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func outboundLockSetupPG(t *testing.T) *routeOutboundEnv {
	t.Helper()
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN not set")
	}
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	return routeOutboundSetup(t)
}

type outboundLockHolder struct {
	tx       *gorm.DB
	pid      int
	finished bool
}

func beginOutboundRowLock(t *testing.T, id uint) *outboundLockHolder {
	t.Helper()
	tx := database.GetDB().Begin()
	if tx.Error != nil {
		t.Fatalf("begin holder tx: %v", tx.Error)
	}
	var pid int
	if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("holder backend pid: %v", err)
	}
	var row model.Outbound
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Order("id ASC").First(&row).Error; err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("holder lock outbound %d: %v", id, err)
	}
	return &outboundLockHolder{tx: tx, pid: pid}
}

func (h *outboundLockHolder) commit() error {
	if h == nil || h.finished {
		return nil
	}
	h.finished = true
	return h.tx.Commit().Error
}

func (h *outboundLockHolder) rollback() {
	if h == nil || h.finished {
		return
	}
	h.finished = true
	_ = h.tx.Rollback().Error
}

const (
	outboundLockChildEnv       = "SUI_OUTBOUND_LOCK_ISOLATED_CHILD"
	outboundLockChildTimeout   = 60 * time.Second
	outboundLockCleanupTimeout = 5 * time.Second
	outboundLockObserveTimeout = 10 * time.Second
)

// outboundLockIsolate runs each lock scenario in the same race-instrumented
// test binary as a bounded child process. Parent-side globals, PG pools and
// fixtures stay untouched if the child cannot collect a real task during
// cleanup; the raw child subtest log is retained under the parent test.
func outboundLockIsolate(t *testing.T, fn func(*testing.T)) {
	t.Helper()
	if os.Getenv(outboundLockChildEnv) == "1" {
		fn(t)
		return
	}
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN not set")
	}
	name := t.Name()
	ctx, cancel := context.WithTimeout(context.Background(), outboundLockChildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+regexp.QuoteMeta(name)+"$", "-test.v")
	cmd.Env = append(os.Environ(), outboundLockChildEnv+"=1")
	cmd.WaitDelay = 5 * time.Second
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	raw := output.String()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("isolated test %s killed after %s\n%s", name, outboundLockChildTimeout, raw)
	}
	if err != nil {
		t.Fatalf("isolated test %s failed: %v\n%s", name, err, raw)
	}
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		t.Log(line)
	}
}

type outboundLockCleanup struct {
	label    string
	done     <-chan struct{}
	releases []func()
}

func newOutboundLockCleanup(label string, done <-chan struct{}) *outboundLockCleanup {
	return &outboundLockCleanup{label: label, done: done}
}

func (c *outboundLockCleanup) release(fn func()) {
	if fn != nil {
		c.releases = append(c.releases, fn)
	}
}

// finish first releases the lock holder and all test barriers, then waits for
// the actual operation goroutine. Only after collection does it return so
// deferred t.Cleanup can restore callbacks/hooks/fixtures; if the task cannot
// be collected, the isolated child exits immediately without restoring any
// fixture, while parent bounds and reaps the child.
func (c *outboundLockCleanup) finish(t *testing.T) {
	t.Helper()
	for _, release := range c.releases {
		release()
	}
	if c.done == nil {
		return
	}
	timer := time.NewTimer(outboundLockCleanupTimeout)
	defer timer.Stop()
	select {
	case <-c.done:
		return
	case <-timer.C:
		msg := fmt.Sprintf("CLEANUP TIMEOUT: %s was not collected within %s (failed=%v); callbacks/hooks/fixtures kept", c.label, outboundLockCleanupTimeout, t.Failed())
		if os.Getenv(outboundLockChildEnv) == "1" {
			fmt.Fprintln(os.Stderr, msg)
			os.Exit(2)
		}
		t.Fatalf("%s", msg)
	}
}

type outboundLockWaiter struct {
	pid      int
	waitType string
	waitEvt  string
	query    string
	blockers string
}

func outboundLockWaitBlockedBy(t *testing.T, holderPID, want int, timeout time.Duration) []outboundLockWaiter {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		rows, err := database.GetDB().WithContext(ctx).Raw(`SELECT pid, coalesce(wait_event_type,''), coalesce(wait_event,''), left(query, 220), array_to_string(pg_blocking_pids(pid), ',') FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)) AND wait_event_type = 'Lock' ORDER BY pid`, holderPID).Rows()
		if err != nil {
			if ctx.Err() != nil {
				t.Fatalf("timed out after %s waiting for %d PG lock waiter(s) blocked by holder pid %d (query error: %v)", timeout, want, holderPID, err)
			}
			t.Fatalf("query pg_blocking_pids: %v", err)
		}
		var waiters []outboundLockWaiter
		for rows.Next() {
			var w outboundLockWaiter
			if err := rows.Scan(&w.pid, &w.waitType, &w.waitEvt, &w.query, &w.blockers); err != nil {
				_ = rows.Close()
				t.Fatalf("scan pg_blocking_pids: %v", err)
			}
			waiters = append(waiters, w)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if len(waiters) == want {
			return waiters
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out after %s waiting for %d PG lock waiter(s) blocked by holder pid %d; observed=%+v", timeout, want, holderPID, waiters)
		default:
			runtime.Gosched()
		}
	}
}

func outboundLockActivity(t *testing.T, pid int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var state, waitType, waitEvt, blockers string
	err := database.GetDB().WithContext(ctx).Raw(`SELECT coalesce(state,''), coalesce(wait_event_type,''), coalesce(wait_event,''), array_to_string(pg_blocking_pids(pid), ',') FROM pg_stat_activity WHERE pid = ?`, pid).Row().Scan(&state, &waitType, &waitEvt, &blockers)
	return fmt.Sprintf("pid=%d state=%s wait=%s/%s blockers=[%s] err=%v", pid, state, waitType, waitEvt, blockers, err)
}

func outboundLockWaitResult[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(outboundLockObserveTimeout)
	defer timer.Stop()
	select {
	case value := <-ch:
		return value
	case <-timer.C:
		var zero T
		t.Fatalf("timed out after %s waiting for %s", outboundLockObserveTimeout, what)
		return zero
	}
}

func tryOutboundRowNowait(id uint) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx := database.GetDB().WithContext(ctx).Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer func() { _ = tx.Rollback().Error }()
	var row struct{ Id uint }
	err := tx.Raw("SELECT id FROM outbounds WHERE id = ? FOR UPDATE NOWAIT", id).Scan(&row).Error
	if err == nil && row.Id != id {
		return fmt.Errorf("outbound %d not found for NOWAIT probe", id)
	}
	return err
}

func isPG55P03(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "55P03")
}

func outboundLockBindingCount(t *testing.T, clientID uint) int64 {
	t.Helper()
	var count int64
	if err := database.GetDB().Model(&model.ClientEgressBinding{}).Where("client_id = ?", clientID).Count(&count).Error; err != nil {
		t.Fatalf("binding count client %d: %v", clientID, err)
	}
	return count
}

func assertOutboundRowLockQuery(t *testing.T, query string) {
	t.Helper()
	upper := strings.ToUpper(query)
	if !strings.Contains(upper, "SELECT") || !strings.Contains(query, `FROM "outbounds"`) || !strings.Contains(upper, "FOR UPDATE") || !strings.Contains(upper, "ORDER BY ID ASC") {
		t.Fatalf("waiter is not blocked on ordered outbound row lock query: %q", query)
	}
}

func TestOutboundRowLockWaitsAndSeesCommittedBinding(t *testing.T) {
	outboundLockIsolate(t, testOutboundRowLockWaitsAndSeesCommittedBindingBody)
}

func testOutboundRowLockWaitsAndSeesCommittedBindingBody(t *testing.T) {
	for _, kind := range []string{"save-edit", "replace-servers", "outbound-delete"} {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			env := outboundLockSetupPG(t)
			prevLU := atomic.SwapInt64(&LastUpdate, 123)
			t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
			targetID := routeOutboundCreateManual(t, env, "lock-target", env.exitCPort, "rg-user-c", "rg-pass-c", true)
			const lockUUID = "16161616-1616-4616-8616-161616161611"
			client := saveVLESSClientMany(t, "lock-target-client", lockUUID, []uint{env.inbound.Id})
			targetRow := routeOutboundRow(t, env.db, "lock-target")
			before := routeGuardSnapshotNow(t)
			boxBefore := corePtr.GetInstance()

			var payload []byte
			if kind == "save-edit" {
				payload = routeOutboundEditPayload(t, targetRow, func(p map[string]any) {
					p["tag"] = "lock-target-renamed"
				})
			} else if kind == "outbound-delete" {
				payload, _ = json.Marshal("lock-target")
			}

			holder := beginOutboundRowLock(t, targetID)
			taskDone := make(chan struct{})
			cleanup := newOutboundLockCleanup(kind+" operation", taskDone)
			defer cleanup.finish(t)
			cleanup.release(func() { holder.rollback() })
			opDone := make(chan error, 1)
			go func() {
				defer close(taskDone)
				switch kind {
				case "save-edit":
					_, opErr := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
					opDone <- opErr
				case "replace-servers":
					_, opErr := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
						Tag: "lock-target", Server: "127.0.0.1", ServerPort: uint16(env.exitAPort), Username: "rg-user-a", Password: "rg-pass-a",
					}})
					opDone <- opErr
				case "outbound-delete":
					_, opErr := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
					opDone <- opErr
				}
			}()

			waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
			w := waiters[0]
			t.Logf("%s waiter pid=%d blocked by holder pid=%d wait=%s/%s blockers=[%s] query=%q; holder=%s",
				kind, w.pid, holder.pid, w.waitType, w.waitEvt, w.blockers, w.query, outboundLockActivity(t, holder.pid))
			if !strings.Contains(w.blockers, fmt.Sprint(holder.pid)) || w.waitType != "Lock" {
				t.Fatalf("waiter lock evidence wrong: %+v holderPid=%d", w, holder.pid)
			}
			assertOutboundRowLockQuery(t, w.query)
			if err := holder.tx.Create(&model.ClientEgressBinding{ClientId: client.Id, OutboundId: targetID, CreatedAt: time.Now().Unix()}).Error; err != nil {
				t.Fatalf("holder bind outbound while locked: %v", err)
			}
			if err := holder.commit(); err != nil {
				t.Fatalf("holder commit binding: %v", err)
			}
			opErr := outboundLockWaitResult(t, opDone, kind+" completion")
			if opErr == nil {
				t.Fatalf("%s succeeded after binding became committed while waiting; want maintenance/bound rejection", kind)
			}
			if kind == "outbound-delete" {
				if !strings.Contains(opErr.Error(), "exclusively bound") {
					t.Fatalf("outbound-delete err=%v, want exclusively bound rejection", opErr)
				}
			} else {
				routeGuardAssertError(t, opErr)
			}
			after := routeGuardSnapshotNow(t)
			if after.AuditCount != before.AuditCount || after.ApplyVersion != before.ApplyVersion || after.ApplyPending != before.ApplyPending {
				t.Fatalf("%s wrote audit/version/pending after lock: before=%+v after=%+v", kind, before, after)
			}
			for tag, digest := range before.OutboundDigests {
				if after.OutboundDigests[tag] != digest {
					t.Fatalf("%s changed outbound digest for %s", kind, tag)
				}
			}
			if after.BindingCount != before.BindingCount+1 || outboundLockBindingCount(t, client.Id) != 1 {
				t.Fatalf("%s residue binding count before=%d after=%d client=%d", kind, before.BindingCount, after.BindingCount, outboundLockBindingCount(t, client.Id))
			}
			rowAfter := routeOutboundRow(t, env.db, "lock-target")
			if rowAfter.Id != targetID || rowAfter.Options == nil {
				t.Fatalf("%s changed locked outbound identity/options", kind)
			}
			if corePtr.GetInstance() != boxBefore || !corePtr.IsRunning() {
				t.Fatalf("%s changed running Box state", kind)
			}
		})
	}
}

func TestOutboundRowLockReplaceSortedAndRevalidatesStaleTarget(t *testing.T) {
	outboundLockIsolate(t, testOutboundRowLockReplaceSortedAndRevalidatesStaleTargetBody)
}

func testOutboundRowLockReplaceSortedAndRevalidatesStaleTargetBody(t *testing.T) {
	t.Run("global-id-lock-order", func(t *testing.T) {
		env := outboundLockSetupPG(t)
		firstID := routeOutboundCreateManual(t, env, "lock-order-a", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		secondID := routeOutboundCreateManual(t, env, "lock-order-b", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		otherID := routeOutboundCreateManual(t, env, "lock-order-other", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		lowID, highID := firstID, secondID
		lowTag, highTag := "lock-order-a", "lock-order-b"
		if lowID > highID {
			lowID, highID = highID, lowID
			lowTag, highTag = highTag, lowTag
		}
		holder := beginOutboundRowLock(t, lowID)
		taskDone := make(chan struct{})
		cleanup := newOutboundLockCleanup("ReplaceServers", taskDone)
		defer cleanup.finish(t)
		cleanup.release(func() { holder.rollback() })
		before := routeGuardSnapshotNow(t)
		doneCh := make(chan struct {
			res *ReplaceOutboundsResult
			err error
		}, 1)
		go func() {
			defer close(taskDone)
			// Input order intentionally high-id first; implementation must lock
			// both candidates in global ascending ID order before writing.
			res, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{
				{Tag: highTag, Server: "127.0.0.1", ServerPort: uint16(env.exitAPort), Username: "rg-user-a", Password: "rg-pass-a"},
				{Tag: lowTag, Server: "127.0.0.1", ServerPort: uint16(env.exitAPort), Username: "rg-user-a", Password: "rg-pass-a"},
			})
			doneCh <- struct {
				res *ReplaceOutboundsResult
				err error
			}{res, err}
		}()
		waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
		t.Logf("ReplaceServers reversed input waiting on low outbound id=%d via waiter pid=%d holder pid=%d query=%q blockers=[%s]",
			lowID, waiters[0].pid, holder.pid, waiters[0].query, waiters[0].blockers)
		if !strings.Contains(waiters[0].blockers, fmt.Sprint(holder.pid)) {
			t.Fatalf("Replace waiter blockers=%q missing holder %d", waiters[0].blockers, holder.pid)
		}
		assertOutboundRowLockQuery(t, waiters[0].query)
		if err := tryOutboundRowNowait(highID); err != nil {
			if isPG55P03(err) {
				t.Fatalf("ReplaceServers locked high id=%d before low id=%d (55P03=%v)", highID, lowID, err)
			}
			t.Fatalf("high row NOWAIT control error: %v", err)
		}
		t.Logf("unrelated high outbound id=%d remained lock-free (NOWAIT success) while low id=%d was blocked", highID, lowID)
		if err := tryOutboundRowNowait(otherID); err != nil {
			t.Fatalf("unrelated outbound id=%d NOWAIT control error: %v", otherID, err)
		}
		if err := holder.commit(); err != nil {
			t.Fatalf("commit holder: %v", err)
		}
		got := outboundLockWaitResult(t, doneCh, "ReplaceServers completion")
		if got.err != nil || got.res == nil || got.res.Saved != 2 {
			t.Fatalf("ReplaceServers after lock release res=%+v err=%v", got.res, got.err)
		}
		for _, tag := range []string{lowTag, highTag} {
			if port := routeOutboundServerPort(t, routeOutboundRow(t, env.db, tag)); port != env.exitAPort {
				t.Fatalf("outbound %s port=%d after replace, want %d", tag, port, env.exitAPort)
			}
		}
		after := routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 {
			t.Fatalf("ReplaceServers progression before=%+v after=%+v", before, after)
		}
	})

	for _, stale := range []string{"renamed-while-waiting", "deleted-and-recreated-same-tag"} {
		stale := stale
		t.Run(stale, func(t *testing.T) {
			env := outboundLockSetupPG(t)
			targetID := routeOutboundCreateManual(t, env, "lock-stale", env.exitCPort, "rg-user-c", "rg-pass-c", true)
			before := routeGuardSnapshotNow(t)
			holder := beginOutboundRowLock(t, targetID)
			taskDone := make(chan struct{})
			cleanup := newOutboundLockCleanup("stale ReplaceServers", taskDone)
			defer cleanup.finish(t)
			cleanup.release(func() { holder.rollback() })
			doneCh := make(chan error, 1)
			go func() {
				defer close(taskDone)
				_, err := (&OutboundService{}).ReplaceServers([]ReplaceOutboundItem{{
					Tag: "lock-stale", Server: "127.0.0.1", ServerPort: uint16(env.exitAPort), Username: "rg-user-a", Password: "rg-pass-a",
				}})
				doneCh <- err
			}()
			waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
			t.Logf("ReplaceServers stale target wait: waiter=%d holder=%d blockers=[%s] query=%q", waiters[0].pid, holder.pid, waiters[0].blockers, waiters[0].query)
			assertOutboundRowLockQuery(t, waiters[0].query)
			switch stale {
			case "renamed-while-waiting":
				if err := holder.tx.Model(&model.Outbound{}).Where("id = ?", targetID).Update("tag", "lock-stale-renamed").Error; err != nil {
					t.Fatalf("holder rename: %v", err)
				}
			case "deleted-and-recreated-same-tag":
				if err := holder.tx.Where("id = ?", targetID).Delete(&model.Outbound{}).Error; err != nil {
					t.Fatalf("holder delete: %v", err)
				}
				recreated := &model.Outbound{
					Type: "socks", Tag: "lock-stale",
					Options: json.RawMessage(fmt.Sprintf(`{"server":"127.0.0.1","server_port":%d,"username":"rg-user-c","password":"rg-pass-c"}`, env.exitCPort)),
				}
				if err := holder.tx.Create(recreated).Error; err != nil {
					t.Fatalf("holder recreate same tag: %v", err)
				}
			}
			if err := holder.commit(); err != nil {
				t.Fatalf("commit holder: %v", err)
			}
			err := outboundLockWaitResult(t, doneCh, "stale ReplaceServers completion")
			if err == nil || !strings.Contains(err.Error(), "record not found") {
				t.Fatalf("stale ReplaceServers err=%v, want record not found", err)
			}
			after := routeGuardSnapshotNow(t)
			if after.AuditCount != before.AuditCount || after.ApplyVersion != before.ApplyVersion || after.ApplyPending != before.ApplyPending {
				t.Fatalf("stale ReplaceServers wrote audit/version/pending: before=%+v after=%+v", before, after)
			}
			switch stale {
			case "renamed-while-waiting":
				row := routeOutboundRow(t, env.db, "lock-stale-renamed")
				if row.Id != targetID || routeOutboundServerPort(t, row) != env.exitCPort {
					t.Fatalf("stale ReplaceServers modified renamed row: %+v", row)
				}
				var oldCount int64
				env.db.Model(&model.Outbound{}).Where("tag = ?", "lock-stale").Count(&oldCount)
				if oldCount != 0 {
					t.Fatal("stale ReplaceServers recreated old tag")
				}
			case "deleted-and-recreated-same-tag":
				row := routeOutboundRow(t, env.db, "lock-stale")
				if row.Id == targetID || routeOutboundServerPort(t, row) != env.exitCPort {
					t.Fatalf("stale ReplaceServers updated wrong recreated row: %+v", row)
				}
			}
		})
	}
}

func TestDeleteClientsLocksOutboundRowsInOrder(t *testing.T) {
	outboundLockIsolate(t, testDeleteClientsLocksOutboundRowsInOrderBody)
}

func testDeleteClientsLocksOutboundRowsInOrderBody(t *testing.T) {
	for _, holdLow := range []bool{true, false} {
		holdLow := holdLow
		name := "holder-locks-low"
		if !holdLow {
			name = "holder-locks-high"
		}
		t.Run(name, func(t *testing.T) {
			env := outboundLockSetupPG(t)
			if err := env.cfg.SetMaintenance(true); err != nil {
				t.Fatalf("maintenance on: %v", err)
			}
			rowA := routeOutboundRow(t, env.db, "out-RG-001")
			rowB := routeOutboundRow(t, env.db, "out-RG-002")
			lowID, highID := rowA.Id, rowB.Id
			if lowID > highID {
				lowID, highID = highID, lowID
			}
			unrelatedID := routeOutboundCreateManual(t, env, "lock-delete-unrelated", env.exitCPort, "rg-user-c", "rg-pass-c", true)
			holderID := lowID
			if !holdLow {
				holderID = highID
			}
			before := routeGuardSnapshotNow(t)
			if before.BindingCount != 2 {
				t.Fatalf("fixture binding count=%d, want 2", before.BindingCount)
			}
			idsJSON, err := json.Marshal([]uint{env.clientB.Id, env.clientA.Id})
			if err != nil {
				t.Fatal(err)
			}
			holder := beginOutboundRowLock(t, holderID)
			taskDone := make(chan struct{})
			cleanup := newOutboundLockCleanup("client deletion", taskDone)
			defer cleanup.finish(t)
			cleanup.release(func() { holder.rollback() })
			delDone := make(chan error, 1)
			go func() {
				defer close(taskDone)
				_, delErr := env.cfg.Save("clients", "delbulk", idsJSON, "", "admin", "panel.example")
				delDone <- delErr
			}()
			waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
			t.Logf("client delbulk waiting on outbound id=%d holder pid=%d waiter pid=%d blockers=[%s] query=%q",
				holderID, holder.pid, waiters[0].pid, waiters[0].blockers, waiters[0].query)
			if !strings.Contains(waiters[0].blockers, fmt.Sprint(holder.pid)) {
				t.Fatalf("client delete waiter blockers=%q missing holder %d", waiters[0].blockers, holder.pid)
			}
			assertOutboundRowLockQuery(t, waiters[0].query)
			if count := routeGuardSnapshotNow(t).BindingCount; count != 2 {
				t.Fatalf("client deletion removed bindings before obtaining outbound locks: count=%d", count)
			}
			noWaitUnrelated := tryOutboundRowNowait(unrelatedID)
			if noWaitUnrelated != nil {
				t.Fatalf("unrelated outbound %d was locked by client deletion: %v", unrelatedID, noWaitUnrelated)
			}
			if holdLow {
				if err := tryOutboundRowNowait(highID); err != nil {
					if isPG55P03(err) {
						t.Fatalf("client deletion locked high id=%d before low held id=%d: %v", highID, lowID, err)
					}
					t.Fatalf("control high NOWAIT error: %v", err)
				}
				t.Logf("with low id=%d held, high id=%d NOWAIT succeeded (not locked out of order)", lowID, highID)
			} else {
				errLow := tryOutboundRowNowait(lowID)
				if errLow == nil {
					t.Fatalf("with high id=%d held, low id=%d was not yet locked by deletion", highID, lowID)
				}
				if !isPG55P03(errLow) {
					t.Fatalf("low id=%d NOWAIT error=%v, want PostgreSQL 55P03", lowID, errLow)
				}
				t.Logf("with high id=%d held, deletion already holds low id=%d: NOWAIT returned expected 55P03 (%v)", highID, lowID, errLow)
			}
			if err := holder.commit(); err != nil {
				t.Fatalf("commit holder: %v", err)
			}
			delErr := outboundLockWaitResult(t, delDone, "client delbulk completion")
			if delErr != nil {
				t.Fatalf("client delbulk after lock release: %v", delErr)
			}
			after := routeGuardSnapshotNow(t)
			if after.ClientCount != before.ClientCount-2 || after.BindingCount != 0 {
				t.Fatalf("clients/bindings not deleted: before=%+v after=%+v", before, after)
			}
			if after.AuditCount != before.AuditCount+1 || after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending == 0 {
				t.Fatalf("delete progression unexpected: before=%+v after=%+v", before, after)
			}
			var count int64
			env.db.Model(&model.Outbound{}).Where("id IN ?", []uint{lowID, highID}).Count(&count)
			if count != 0 {
				t.Fatalf("bound outbounds low=%d high=%d were not cleaned up: count=%d", lowID, highID, count)
			}
			if routeOutboundRow(t, env.db, "lock-delete-unrelated").Id != unrelatedID {
				t.Fatal("unrelated outbound was removed by client deletion")
			}
		})
	}
}

func TestOutboundSaveLocksRejectStaleDeleteAndEditAfterWait(t *testing.T) {
	outboundLockIsolate(t, testOutboundSaveLocksRejectStaleDeleteAndEditAfterWaitBody)
}

func testOutboundSaveLocksRejectStaleDeleteAndEditAfterWaitBody(t *testing.T) {
	t.Run("delete-waits-tag-rename", func(t *testing.T) {
		env := outboundLockSetupPG(t)
		targetID := routeOutboundCreateManual(t, env, "lock-del-rename", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		before := routeGuardSnapshotNow(t)
		payload, _ := json.Marshal("lock-del-rename")
		holder := beginOutboundRowLock(t, targetID)
		taskDone := make(chan struct{})
		cleanup := newOutboundLockCleanup("delete-rename", taskDone)
		defer cleanup.finish(t)
		cleanup.release(func() { holder.rollback() })
		delDone := make(chan error, 1)
		go func() {
			defer close(taskDone)
			_, delErr := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
			delDone <- delErr
		}()
		waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
		t.Logf("Save del waiting by old tag before rename: waiter=%d holder=%d blockers=[%s] query=%q", waiters[0].pid, holder.pid, waiters[0].blockers, waiters[0].query)
		assertOutboundRowLockQuery(t, waiters[0].query)
		if err := holder.tx.Model(&model.Outbound{}).Where("id = ?", targetID).Update("tag", "lock-del-renamed").Error; err != nil {
			t.Fatalf("holder rename: %v", err)
		}
		if err := holder.commit(); err != nil {
			t.Fatalf("commit holder rename: %v", err)
		}
		delErr := outboundLockWaitResult(t, delDone, "Save del after tag rename")
		if delErr != nil {
			t.Fatalf("Save del after stale tag: %v", delErr)
		}
		row := routeOutboundRow(t, env.db, "lock-del-renamed")
		if row.Id != targetID || routeOutboundServerPort(t, row) != env.exitCPort {
			t.Fatalf("Save del deleted/modified renamed row: %+v", row)
		}
		after := routeGuardSnapshotNow(t)
		if after.ApplyVersion != before.ApplyVersion+1 || after.ApplyPending != 0 {
			t.Fatalf("Save del stale target did not stay no-op core apply: before=%+v after=%+v", before, after)
		}
	})

	t.Run("delete-waits-delete-recreate-same-tag", func(t *testing.T) {
		env := outboundLockSetupPG(t)
		targetID := routeOutboundCreateManual(t, env, "lock-del-recreate", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		payload, _ := json.Marshal("lock-del-recreate")
		holder := beginOutboundRowLock(t, targetID)
		taskDone := make(chan struct{})
		cleanup := newOutboundLockCleanup("delete-recreate", taskDone)
		defer cleanup.finish(t)
		cleanup.release(func() { holder.rollback() })
		delDone := make(chan error, 1)
		go func() {
			defer close(taskDone)
			_, delErr := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
			delDone <- delErr
		}()
		waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
		t.Logf("Save del waiting by tag while old row will be deleted/recreated: waiter=%d holder=%d blockers=[%s] query=%q", waiters[0].pid, holder.pid, waiters[0].blockers, waiters[0].query)
		assertOutboundRowLockQuery(t, waiters[0].query)
		if err := holder.tx.Where("id = ?", targetID).Delete(&model.Outbound{}).Error; err != nil {
			t.Fatalf("holder delete old: %v", err)
		}
		newTagPort := env.exitAPort
		recreated := &model.Outbound{
			Type: "socks", Tag: "lock-del-recreate",
			Options: json.RawMessage(fmt.Sprintf(`{"server":"127.0.0.1","server_port":%d,"username":"rg-user-a","password":"rg-pass-a"}`, newTagPort)),
		}
		if err := holder.tx.Create(recreated).Error; err != nil {
			t.Fatalf("holder recreate same tag: %v", err)
		}
		if err := holder.commit(); err != nil {
			t.Fatalf("commit holder recreate: %v", err)
		}
		delErr := outboundLockWaitResult(t, delDone, "Save del after delete/recreate")
		if delErr != nil {
			t.Fatalf("Save del after stale tag delete/recreate: %v", delErr)
		}
		row := routeOutboundRow(t, env.db, "lock-del-recreate")
		if row.Id == targetID || routeOutboundServerPort(t, row) != newTagPort {
			t.Fatalf("Save del deleted/modified newly recreated same-tag row: %+v", row)
		}
	})

	t.Run("edit-waits-delete-recreate-same-tag", func(t *testing.T) {
		env := outboundLockSetupPG(t)
		targetID := routeOutboundCreateManual(t, env, "lock-edit-recreate", env.exitCPort, "rg-user-c", "rg-pass-c", true)
		row := routeOutboundRow(t, env.db, "lock-edit-recreate")
		payload := routeOutboundEditPayload(t, row, func(p map[string]any) {
			p["tag"] = "lock-edit-renamed"
		})
		before := routeGuardSnapshotNow(t)
		holder := beginOutboundRowLock(t, targetID)
		taskDone := make(chan struct{})
		cleanup := newOutboundLockCleanup("edit-recreate", taskDone)
		defer cleanup.finish(t)
		cleanup.release(func() { holder.rollback() })
		editDone := make(chan error, 1)
		go func() {
			defer close(taskDone)
			_, editErr := env.cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
			editDone <- editErr
		}()
		waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
		t.Logf("Save edit waiting by old id while old row deleted/recreated: waiter=%d holder=%d blockers=[%s] query=%q", waiters[0].pid, holder.pid, waiters[0].blockers, waiters[0].query)
		assertOutboundRowLockQuery(t, waiters[0].query)
		if err := holder.tx.Where("id = ?", targetID).Delete(&model.Outbound{}).Error; err != nil {
			t.Fatalf("holder delete old for edit: %v", err)
		}
		recreated := &model.Outbound{
			Type: "socks", Tag: "lock-edit-recreate",
			Options: json.RawMessage(fmt.Sprintf(`{"server":"127.0.0.1","server_port":%d,"username":"rg-user-c","password":"rg-pass-c"}`, env.exitCPort)),
		}
		if err := holder.tx.Create(recreated).Error; err != nil {
			t.Fatalf("holder recreate for edit: %v", err)
		}
		if err := holder.commit(); err != nil {
			t.Fatalf("commit holder for edit: %v", err)
		}
		editErr := outboundLockWaitResult(t, editDone, "Save edit after delete/recreate")
		if editErr == nil || !strings.Contains(editErr.Error(), "not found") {
			t.Fatalf("Save edit after target deleted err=%v, want not found and no resurrection", editErr)
		}
		newRow := routeOutboundRow(t, env.db, "lock-edit-recreate")
		if newRow.Id == targetID || routeOutboundServerPort(t, newRow) != env.exitCPort {
			t.Fatalf("Save edit resurrected/modified recreated row: %+v", newRow)
		}
		var oldCount int64
		env.db.Model(&model.Outbound{}).Where("id = ?", targetID).Count(&oldCount)
		if oldCount != 0 {
			t.Fatal("Save edit resurrected deleted outbound id")
		}
		after := routeGuardSnapshotNow(t)
		if after.AuditCount != before.AuditCount || after.ApplyVersion != before.ApplyVersion || after.ApplyPending != before.ApplyPending {
			t.Fatalf("stale Save edit wrote audit/version/pending: before=%+v after=%+v", before, after)
		}
	})
}

func legacyLockAddRouteRule(t *testing.T, env *routeOutboundEnv, userName, tag string) {
	t.Helper()
	var setting model.Setting
	if err := env.db.Where("key = ?", "config").First(&setting).Error; err != nil {
		t.Fatalf("load stored config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(setting.Value), &cfg); err != nil {
		t.Fatalf("decode stored config: %v", err)
	}
	route, _ := cfg["route"].(map[string]any)
	if route == nil {
		route = map[string]any{"final": "direct"}
	}
	rules, _ := route["rules"].([]any)
	rules = append(rules, map[string]any{
		"auth_user": []string{userName},
		"action":    "route",
		"outbound":  tag,
	})
	route["rules"] = rules
	cfg["route"] = route
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encoded)).Error; err != nil {
		t.Fatalf("save stored config rule: %v", err)
	}
}

func TestDeleteClientsLocksLegacyRouteOutboundRows(t *testing.T) {
	outboundLockIsolate(t, testDeleteClientsLocksLegacyRouteOutboundRowsBody)
}

func testDeleteClientsLocksLegacyRouteOutboundRowsBody(t *testing.T) {
	for _, mode := range []string{"unchanged", "renamed-while-waiting"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			env := outboundLockSetupPG(t)
			if err := env.cfg.SetMaintenance(true); err != nil {
				t.Fatalf("maintenance on: %v", err)
			}
			const legacyTag = "out-legacy-lock"
			const legacyName = "legacy-lock"
			legacyID := routeOutboundCreateManual(t, env, legacyTag, env.exitCPort, "rg-user-c", "rg-pass-c", true)
			client := saveVLESSClientMany(t, legacyName, "18181818-1818-4818-8818-181818181814", []uint{env.inbound.Id})
			legacyLockAddRouteRule(t, env, legacyName, legacyTag)
			unrelatedID := routeOutboundCreateManual(t, env, "lock-legacy-unrelated", env.exitCPort, "rg-user-c", "rg-pass-c", true)

			idsJSON, _ := json.Marshal(client.Id)
			holder := beginOutboundRowLock(t, legacyID)
			taskDone := make(chan struct{})
			cleanup := newOutboundLockCleanup("legacy delete", taskDone)
			defer cleanup.finish(t)
			cleanup.release(func() { holder.rollback() })
			delDone := make(chan error, 1)
			go func() {
				defer close(taskDone)
				_, delErr := env.cfg.Save("clients", "del", idsJSON, "", "admin", "panel.example")
				delDone <- delErr
			}()
			waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
			t.Logf("legacy route delete waiting on outbound id=%d holder=%d waiter=%d blockers=[%s] query=%q",
				legacyID, holder.pid, waiters[0].pid, waiters[0].blockers, waiters[0].query)
			if !strings.Contains(waiters[0].blockers, fmt.Sprint(holder.pid)) {
				t.Fatalf("legacy delete waiter blockers=%q missing holder %d", waiters[0].blockers, holder.pid)
			}
			assertOutboundRowLockQuery(t, waiters[0].query)
			if err := tryOutboundRowNowait(unrelatedID); err != nil {
				t.Fatalf("unrelated outbound %d locked by legacy route delete: %v", unrelatedID, err)
			}
			if mode == "renamed-while-waiting" {
				if err := holder.tx.Model(&model.Outbound{}).Where("id = ?", legacyID).Update("tag", "out-legacy-renamed").Error; err != nil {
					t.Fatalf("holder rename legacy: %v", err)
				}
			}
			if err := holder.commit(); err != nil {
				t.Fatalf("commit holder: %v", err)
			}
			delErr := outboundLockWaitResult(t, delDone, "legacy route delete completion")
			switch mode {
			case "unchanged":
				if delErr != nil {
					t.Fatalf("legacy route delete: %v", delErr)
				}
				var clientCount, outCount int64
				env.db.Model(&model.Client{}).Where("id = ?", client.Id).Count(&clientCount)
				if clientCount != 0 {
					t.Fatal("legacy client not deleted")
				}
				env.db.Model(&model.Outbound{}).Where("id = ?", legacyID).Count(&outCount)
				if outCount != 0 {
					t.Fatal("legacy route outbound not deleted")
				}
			case "renamed-while-waiting":
				if delErr == nil || !strings.Contains(delErr.Error(), "changed during client deletion") {
					t.Fatalf("legacy delete after rename err=%v, want rollback rejection", delErr)
				}
				row := routeOutboundRow(t, env.db, "out-legacy-renamed")
				if row.Id != legacyID {
					t.Fatal("renamed legacy outbound lost after rejected delete")
				}
				var clientCount int64
				env.db.Model(&model.Client{}).Where("id = ?", client.Id).Count(&clientCount)
				if clientCount != 1 {
					t.Fatal("legacy client deleted despite stale outbound rejection")
				}
			}
			if routeOutboundRow(t, env.db, "lock-legacy-unrelated").Id != unrelatedID {
				t.Fatal("unrelated outbound changed while legacy delete waited")
			}
		})
	}
}

func TestDeleteClientsRechecksBindingsAfterOutboundLockWait(t *testing.T) {
	outboundLockIsolate(t, testDeleteClientsRechecksBindingsAfterOutboundLockWaitBody)
}

func testDeleteClientsRechecksBindingsAfterOutboundLockWaitBody(t *testing.T) {
	env := outboundLockSetupPG(t)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	newOutboundID := routeOutboundCreateManual(t, env, "lock-rebind-target", env.exitCPort, "rg-user-c", "rg-pass-c", true)
	var oldBinding model.ClientEgressBinding
	if err := env.db.Where("client_id = ?", env.clientA.Id).First(&oldBinding).Error; err != nil {
		t.Fatalf("load clientA binding: %v", err)
	}
	oldOutboundID := oldBinding.OutboundId
	rowA := routeOutboundRow(t, env.db, "out-RG-001")
	rowB := routeOutboundRow(t, env.db, "out-RG-002")
	if oldOutboundID != rowA.Id && oldOutboundID != rowB.Id {
		t.Fatalf("clientA binding outbound=%d, want RG outbound", oldOutboundID)
	}
	before := routeGuardSnapshotNow(t)
	idsJSON, _ := json.Marshal(env.clientA.Id)
	holder := beginOutboundRowLock(t, oldOutboundID)
	taskDone := make(chan struct{})
	cleanup := newOutboundLockCleanup("rebinding delete", taskDone)
	defer cleanup.finish(t)
	cleanup.release(func() { holder.rollback() })
	delDone := make(chan error, 1)
	go func() {
		defer close(taskDone)
		_, delErr := env.cfg.Save("clients", "del", idsJSON, "", "admin", "panel.example")
		delDone <- delErr
	}()
	waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
	t.Logf("client delete waiting on bound outbound id=%d holder=%d waiter=%d blockers=[%s] query=%q",
		oldOutboundID, holder.pid, waiters[0].pid, waiters[0].blockers, waiters[0].query)
	assertOutboundRowLockQuery(t, waiters[0].query)
	if err := holder.tx.Model(&model.ClientEgressBinding{}).
		Where("client_id = ?", env.clientA.Id).
		Update("outbound_id", newOutboundID).Error; err != nil {
		t.Fatalf("holder rebind client: %v", err)
	}
	if err := holder.commit(); err != nil {
		t.Fatalf("commit holder rebind: %v", err)
	}
	delErr := outboundLockWaitResult(t, delDone, "client delete after rebind")
	if delErr == nil || !strings.Contains(delErr.Error(), "bindings changed during client deletion") {
		t.Fatalf("delete after rebind err=%v, want binding recheck rejection", delErr)
	}
	after := routeGuardSnapshotNow(t)
	if after.ClientCount != before.ClientCount || after.BindingCount != before.BindingCount || after.AuditCount != before.AuditCount || after.ApplyVersion != before.ApplyVersion || after.ApplyPending != before.ApplyPending {
		t.Fatalf("rebinding delete left residue: before=%+v after=%+v", before, after)
	}
	var binding model.ClientEgressBinding
	if err := env.db.Where("client_id = ?", env.clientA.Id).First(&binding).Error; err != nil {
		t.Fatalf("load rebound binding: %v", err)
	}
	if binding.OutboundId != newOutboundID {
		t.Fatalf("rebound binding outbound=%d want %d", binding.OutboundId, newOutboundID)
	}
	if routeOutboundRow(t, env.db, "out-RG-001").Id != rowA.Id || routeOutboundRow(t, env.db, "out-RG-002").Id != rowB.Id || routeOutboundRow(t, env.db, "lock-rebind-target").Id != newOutboundID {
		t.Fatal("rebinding delete removed unrelated outbound rows")
	}
}

func TestOutboundLockCleanupFailureHelperProcess(t *testing.T) {
	if os.Getenv("SUI_OUTBOUND_LOCK_FAILURE_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	env := outboundLockSetupPG(t)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance on: %v", err)
	}
	targetID := routeOutboundCreateManual(t, env, "lock-failure-stuck", env.exitCPort, "rg-user-c", "rg-pass-c", true)
	holder := beginOutboundRowLock(t, targetID)
	taskDone := make(chan struct{})
	cleanup := newOutboundLockCleanup("failure-isolation real Save del", taskDone)
	cleanup.release(func() {
		fmt.Fprintln(os.Stderr, "FAILURE ISOLATION release-hook called")
	})
	defer cleanup.finish(t)

	payload, _ := json.Marshal("lock-failure-stuck")
	opDone := make(chan error, 1)
	go func() {
		defer close(taskDone)
		_, delErr := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
		opDone <- delErr
	}()
	waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, outboundLockObserveTimeout)
	fmt.Fprintf(os.Stderr, "FAILURE ISOLATION real task blocked waiter=%d holder=%d blockers=[%s] query=%q\n",
		waiters[0].pid, holder.pid, waiters[0].blockers, waiters[0].query)
	t.Errorf("failure-isolation original scenario failure marker")
}

func TestOutboundLockCleanupFailureIsolation(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN not set")
	}
	if os.Getenv("SUI_OUTBOUND_LOCK_FAILURE_HELPER") == "1" {
		t.Skip("inside failure helper child")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOutboundLockCleanupFailureHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), outboundLockChildEnv+"=1", "SUI_OUTBOUND_LOCK_FAILURE_HELPER=1")
	cmd.WaitDelay = 5 * time.Second
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	raw := output.String()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("failure isolation child did not exit bounded and was killed\n%s", raw)
	}
	if err == nil {
		t.Fatalf("failure isolation child unexpectedly exited zero despite cleanup timeout\n%s", raw)
	}
	for _, marker := range []string{
		"FAILURE ISOLATION release-hook called",
		"FAILURE ISOLATION real task blocked",
		"failure-isolation original scenario failure marker",
		"CLEANUP TIMEOUT: failure-isolation real Save del",
	} {
		if !strings.Contains(raw, marker) {
			t.Fatalf("failure isolation child output missing %q (err=%v)\n%s", marker, err, raw)
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		t.Log(line)
	}
}
