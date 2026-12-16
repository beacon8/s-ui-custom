package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"
	"github.com/jackc/pgx/v5/pgconn"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func outboundLockNOWAIT(db *gorm.DB, id uint) (bool, error) {
	tx := db.Begin()
	if tx.Error != nil {
		return false, tx.Error
	}
	defer func() { _ = tx.Rollback().Error }()
	var got uint
	err := tx.Raw("SELECT id FROM outbounds WHERE id = ? FOR UPDATE NOWAIT", id).Scan(&got).Error
	if err == nil {
		return false, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return true, nil
	}
	return false, err
}

type outboundLockHolder struct {
	tx  *gorm.DB
	pid int
	xid string
}

func outboundLockStartHolder(t *testing.T, db *gorm.DB, targetID uint, mutate func(*gorm.DB) error) *outboundLockHolder {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("begin outbound lock holder: %v", tx.Error)
	}
	h := &outboundLockHolder{tx: tx}
	if err := tx.Raw("SELECT pg_backend_pid()").Scan(&h.pid).Error; err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("read outbound holder pid: %v", err)
	}
	if err := tx.Raw("SELECT txid_current()::text").Scan(&h.xid).Error; err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("read outbound holder xid: %v", err)
	}
	var row model.Outbound
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", targetID).First(&row).Error; err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("lock outbound %d in holder: %v", targetID, err)
	}
	if mutate != nil {
		if err := mutate(tx); err != nil {
			_ = tx.Rollback().Error
			t.Fatalf("mutate locked outbound %d: %v", targetID, err)
		}
	}
	locked, err := outboundLockNOWAIT(db, targetID)
	if err != nil || !locked {
		_ = tx.Rollback().Error
		t.Fatalf("outbound %d NOWAIT locked=%v err=%v, want 55P03 lock held", targetID, locked, err)
	}
	return h
}

func (h *outboundLockHolder) finish(t *testing.T, commit bool) {
	t.Helper()
	if h == nil || h.tx == nil {
		return
	}
	if commit {
		if err := h.tx.Commit().Error; err != nil {
			t.Fatalf("commit outbound lock holder: %v", err)
		}
	} else {
		if err := h.tx.Rollback().Error; err != nil {
			t.Fatalf("rollback outbound lock holder: %v", err)
		}
	}
	h.tx = nil
}

// outboundLockWaitPG observes the real API waiter blocked on holder's
// transaction row lock, checks pg_blocking_pids + both PIDs + holder XID, and
// verifies the waiting SQL is the ordered outbound lock query itself.
func outboundLockWaitPG(t *testing.T, db *gorm.DB, holder *outboundLockHolder, waiterDone <-chan outboundAPIOutcome, label string) (int, string) {
	t.Helper()
	deadline := time.Now().Add(coordWaitLimit)
	for {
		select {
		case <-waiterDone:
			t.Fatalf("%s finished before PG outbound-lock wait was observed (holder pid=%d xid=%s)", label, holder.pid, holder.xid)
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
		err := db.Raw(`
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
  AND a.query ILIKE '%FROM "outbounds"%'`, holder.pid, holder.xid, holder.xid).Scan(&rows).Error
		if err != nil {
			t.Fatalf("%s: observe PG outbound-lock wait: %v", label, err)
		}
		if len(rows) > 1 {
			t.Fatalf("%s: PG outbound-lock waiters blocked by holder pid %d = %d, want 1", label, holder.pid, len(rows))
		}
		if len(rows) == 1 {
			row := rows[0]
			lowerQuery := strings.ToLower(row.Query)
			if row.WaiterPID <= 0 || row.WaiterPID == row.HolderPID || row.HolderPID != holder.pid || row.HolderXID != holder.xid {
				t.Fatalf("%s: unexpected PG outbound-lock waiter evidence: %+v (holder pid=%d xid=%s)", label, row, holder.pid, holder.xid)
			}
			if row.WaitEventType != "Lock" || row.WaitEvent != "transactionid" {
				t.Fatalf("%s: PG outbound-lock waiter %d wait = %s/%s, want Lock/transactionid", label, row.WaiterPID, row.WaitEventType, row.WaitEvent)
			}
			if !strings.Contains(lowerQuery, `from "outbounds"`) || !strings.Contains(lowerQuery, "order by id asc") || !strings.Contains(lowerQuery, "for update") {
				t.Fatalf("%s: PG outbound-lock waiter query is not the ordered FOR UPDATE lock: %q", label, row.Query)
			}
			t.Logf("%s: PG outbound-lock wait evidence holder pid=%d xid=%s waiter pid=%d wait=%s/%s query=%q", label, row.HolderPID, row.HolderXID, row.WaiterPID, row.WaitEventType, row.WaitEvent, row.Query)
			return row.WaiterPID, row.Query
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: timed out waiting for PG outbound-lock waiter blocked by holder pid=%d xid=%s", label, holder.pid, holder.xid)
		}
		runtime.Gosched()
	}
}

type outboundAPIOutcome struct {
	res   *ClientWriteResult
	batch *ClientBatchResult
	ce    *ClientResourceError
}

func waitOutboundAPIOutcome(t *testing.T, ch <-chan outboundAPIOutcome, label string) outboundAPIOutcome {
	t.Helper()
	select {
	case out := <-ch:
		return out
	case <-time.After(coordWaitLimit):
		t.Fatalf("timed out waiting for %s", label)
		return outboundAPIOutcome{}
	}
}

func outboundLockNewOutbound(t *testing.T, db *gorm.DB, tag string) model.Outbound {
	t.Helper()
	row := model.Outbound{Type: "socks", Tag: tag, Options: json.RawMessage(`{"server":"203.0.113.9","server_port":1080}`)}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("create outbound %s: %v", tag, err)
	}
	return row
}

func TestClientOutboundRowLockingPG(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL outbound row-lock test")
	}
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", newTestPostgres(t))
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/absent.env")
	db, isPG := coordSetupBackend(t)
	if !isPG {
		t.Fatal("outbound row-lock test requires PostgreSQL")
	}
	coordClearHooks()
	t.Cleanup(coordClearHooks)
	in1, _, out1, out2 := seedBatchFixtures(t, db)

	t.Run("create_waits_for_type_change_and_rejects_without_residue", func(t *testing.T) {
		t.Cleanup(func() {
			_ = db.Model(&model.Outbound{}).Where("id = ?", out1.Id).Update("type", "socks").Error
		})
		client := &model.Client{}
		_ = client
		var clientsBefore, bindingsBefore, usageBefore, relBefore, auditBefore int64
		db.Model(&model.Client{}).Count(&clientsBefore)
		db.Model(&model.ClientEgressBinding{}).Count(&bindingsBefore)
		db.Model(&model.ClientUsage{}).Count(&usageBefore)
		db.Model(&model.ClientInbound{}).Count(&relBefore)
		auditBefore = clientApplyAuditCount(t, db, "create", "")
		stateBefore := batchApplyState(t, db)
		atomicStoreLastUpdateForTest(100)
		holder := outboundLockStartHolder(t, db, out1.Id, func(tx *gorm.DB) error {
			return tx.Model(&model.Outbound{}).Where("id = ?", out1.Id).Update("type", "direct").Error
		})
		unrelatedLocked, err := outboundLockNOWAIT(db, out2.Id)
		if err != nil || unrelatedLocked {
			holder.finish(t, false)
			t.Fatalf("unrelated outbound %d NOWAIT locked=%v err=%v, want unlocked", out2.Id, unrelatedLocked, err)
		}
		done := make(chan outboundAPIOutcome, 1)
		svc := &ClientResourceService{}
		go func() {
			res, ce := svc.CreateClient(json.RawMessage(fmt.Sprintf(`{"name":"out-lock-create","enable":true,"outboundId":%d}`, out1.Id)), "admin")
			done <- outboundAPIOutcome{res: res, ce: ce}
		}()
		finished := false
		defer func() {
			if holder.tx != nil {
				_ = holder.tx.Rollback().Error
				holder.tx = nil
			}
			if !finished {
				select {
				case <-done:
				case <-time.After(coordWaitLimit):
					t.Errorf("create waiter did not finish after holder rollback")
				}
			}
		}()
		outboundLockWaitPG(t, db, holder, done, "create outbound lock")
		holder.finish(t, true)
		out := waitOutboundAPIOutcome(t, done, "create result after holder commit")
		finished = true
		if out.res != nil || out.ce == nil || out.ce.Code != "OUTBOUND_NOT_EXCLUSIVE" ||
			!strings.Contains(out.ce.Message, "direct/block") {
			t.Fatalf("create after outbound type change = res:%v ce:%+v, want OUTBOUND_NOT_EXCLUSIVE", out.res == nil, out.ce)
		}
		var clientsAfter, bindingsAfter, usageAfter, relAfter int64
		db.Model(&model.Client{}).Count(&clientsAfter)
		db.Model(&model.ClientEgressBinding{}).Count(&bindingsAfter)
		db.Model(&model.ClientUsage{}).Count(&usageAfter)
		db.Model(&model.ClientInbound{}).Count(&relAfter)
		stateAfter := batchApplyState(t, db)
		if clientsAfter != clientsBefore || bindingsAfter != bindingsBefore || usageAfter != usageBefore || relAfter != relBefore ||
			clientApplyAuditCount(t, db, "create", "") != auditBefore ||
			stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != len(stateBefore.Pending) ||
			atomicLoadLastUpdateForTest() != 100 ||
			clientApplyTableCount(t, db.Model(&model.Client{}).Where("name = ?", "out-lock-create"), "rejected create client") != 0 {
			t.Fatal("rejected locked-outbound create left business/relation/usage/audit/version/LastUpdate residue")
		}
		if !lifecycleMu.TryLock() {
			t.Fatal("rejected locked-outbound create leaked lifecycle guard")
		}
		lifecycleMu.Unlock()
	})

	t.Run("patch_rebind_locks_old_and_new_with_unrelated_control", func(t *testing.T) {
		outOld := outboundLockNewOutbound(t, db, "out-lock-old")
		outNew := outboundLockNewOutbound(t, db, "out-lock-new")
		outOther := outboundLockNewOutbound(t, db, "out-lock-other")
		svc := &ClientResourceService{}
		clientRes, ce := svc.CreateClient(json.RawMessage(fmt.Sprintf(`{"name":"out-lock-rebind","enable":true,"inbounds":[%d],"config":{"mixed":{"username":"out-lock-rebind","password":"pw-secret"}},"outboundId":%d}`, in1.Id, outOld.Id)), "admin")
		if ce != nil || clientRes == nil {
			t.Fatalf("create rebind client nil=%v err=%+v", clientRes == nil, ce)
		}
		controlRes, ce := svc.CreateClient(json.RawMessage(fmt.Sprintf(`{"name":"out-lock-control","enable":true,"inbounds":[%d],"config":{"mixed":{"username":"out-lock-control","password":"pw-secret"}}}`, in1.Id)), "admin")
		if ce != nil || controlRes == nil {
			t.Fatalf("create control client nil=%v err=%+v", controlRes == nil, ce)
		}
		stateBefore := batchApplyState(t, db)
		holder := outboundLockStartHolder(t, db, outOld.Id, func(tx *gorm.DB) error {
			return tx.Model(&model.Outbound{}).Where("id = ?", outOld.Id).Update("tag", "out-lock-old-renamed").Error
		})
		unrelatedLocked, err := outboundLockNOWAIT(db, outNew.Id)
		if err != nil || unrelatedLocked {
			holder.finish(t, false)
			t.Fatalf("new outbound %d NOWAIT locked=%v err=%v, want unlocked", outNew.Id, unrelatedLocked, err)
		}
		done := make(chan outboundAPIOutcome, 1)
		go func() {
			res, ce := svc.PatchClient(clientRes.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d,"remark":"rebind-after-lock"}`, outNew.Id)), "admin")
			done <- outboundAPIOutcome{res: res, ce: ce}
		}()
		finished := false
		defer func() {
			if holder.tx != nil {
				_ = holder.tx.Rollback().Error
				holder.tx = nil
			}
			if !finished {
				select {
				case <-done:
				case <-time.After(coordWaitLimit):
					t.Errorf("patch waiter did not finish after holder rollback")
				}
			}
		}()
		_, waitQuery := outboundLockWaitPG(t, db, holder, done, "patch old outbound lock")
		if !strings.Contains(strings.ToLower(waitQuery), `from "outbounds"`) {
			t.Fatalf("patch waiter query = %q", waitQuery)
		}
		controlOut := make(chan outboundAPIOutcome, 1)
		go func() {
			res, ce := svc.PatchClient(controlRes.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, outOther.Id)), "admin")
			controlOut <- outboundAPIOutcome{res: res, ce: ce}
		}()
		control := waitOutboundAPIOutcome(t, controlOut, "unrelated outbound control patch while rebind waits")
		if control.ce != nil || control.res == nil {
			holder.finish(t, false)
			t.Fatalf("unrelated outbound control patch failed while rebind waited: res:%v ce:%+v", control.res == nil, control.ce)
		}
		var controlBinding model.ClientEgressBinding
		if err := db.Where("client_id = ?", controlRes.ID).First(&controlBinding).Error; err != nil || controlBinding.OutboundId != outOther.Id {
			holder.finish(t, false)
			t.Fatalf("unrelated control binding = %+v err=%v, want outbound %d", controlBinding, err, outOther.Id)
		}
		holder.finish(t, true)
		out := waitOutboundAPIOutcome(t, done, "rebind result after holder commit")
		finished = true
		if out.ce != nil || out.res == nil {
			t.Fatalf("rebind after old outbound lock = res:%v ce:%+v", out.res == nil, out.ce)
		}
		var binding model.ClientEgressBinding
		if err := db.Where("client_id = ?", clientRes.ID).First(&binding).Error; err != nil || binding.OutboundId != outNew.Id {
			t.Fatalf("rebind binding = %+v err=%v, want outbound %d", binding, err, outNew.Id)
		}
		var oldRow, otherRow model.Outbound
		if err := db.First(&oldRow, outOld.Id).Error; err != nil || oldRow.Tag != "out-lock-old-renamed" {
			t.Fatalf("old outbound after rebind = %+v err=%v", oldRow, err)
		}
		if err := db.First(&otherRow, outOther.Id).Error; err != nil || otherRow.Tag != "out-lock-other" {
			t.Fatalf("control outbound = %+v err=%v", otherRow, err)
		}
		var rebound model.Client
		db.First(&rebound, clientRes.ID)
		if rebound.Remark != "rebind-after-lock" {
			t.Fatalf("rebind patch remark = %q", rebound.Remark)
		}
		stateAfter := batchApplyState(t, db)
		if stateAfter.Version != stateBefore.Version+2 || len(stateAfter.Pending) != len(stateBefore.Pending)+2 {
			t.Fatalf("rebind+control state version=%d pending=%d, before=%d/%d", stateAfter.Version, len(stateAfter.Pending), stateBefore.Version, len(stateBefore.Pending))
		}
		lastTask := stateAfter.Pending[len(stateAfter.Pending)-1]
		if !lastTask.Req.ReloadConfig || !lastTask.Req.IdentityChanged {
			t.Fatalf("rebind pending task = %+v, want ReloadConfig/IdentityChanged", lastTask.Req)
		}
	})

	t.Run("patch_rebind_deleted_new_target_rejects_and_keeps_old_binding", func(t *testing.T) {
		outOld := outboundLockNewOutbound(t, db, "out-lock-keep-old")
		outNew := outboundLockNewOutbound(t, db, "out-lock-delete-new")
		svc := &ClientResourceService{}
		clientRes, ce := svc.CreateClient(json.RawMessage(fmt.Sprintf(`{"name":"out-lock-missing","enable":true,"inbounds":[%d],"config":{"mixed":{"username":"out-lock-missing","password":"pw-secret"}},"outboundId":%d}`, in1.Id, outOld.Id)), "admin")
		if ce != nil || clientRes == nil {
			t.Fatalf("create missing-rebind client nil=%v err=%+v", clientRes == nil, ce)
		}
		var beforeClient model.Client
		db.First(&beforeClient, clientRes.ID)
		var beforeBinding model.ClientEgressBinding
		db.Where("client_id = ?", clientRes.ID).First(&beforeBinding)
		configBefore, _ := readClientStoredRoute(db)
		stateBefore := batchApplyState(t, db)
		auditBefore := clientApplyAuditCount(t, db, "patch", "")
		atomicStoreLastUpdateForTest(100)
		holder := outboundLockStartHolder(t, db, outNew.Id, func(tx *gorm.DB) error {
			return tx.Where("id = ?", outNew.Id).Delete(&model.Outbound{}).Error
		})
		done := make(chan outboundAPIOutcome, 1)
		go func() {
			res, ce := svc.PatchClient(clientRes.ID, json.RawMessage(fmt.Sprintf(`{"outboundId":%d,"remark":"must-not-commit"}`, outNew.Id)), "admin")
			done <- outboundAPIOutcome{res: res, ce: ce}
		}()
		finished := false
		defer func() {
			if holder.tx != nil {
				_ = holder.tx.Rollback().Error
				holder.tx = nil
			}
			if !finished {
				select {
				case <-done:
				case <-time.After(coordWaitLimit):
					t.Errorf("deleted-target patch waiter did not finish after holder rollback")
				}
			}
		}()
		outboundLockWaitPG(t, db, holder, done, "patch deleted new outbound lock")
		holder.finish(t, true)
		out := waitOutboundAPIOutcome(t, done, "deleted-target patch result")
		finished = true
		if out.res != nil || out.ce == nil || out.ce.Code != "OUTBOUND_NOT_FOUND" {
			t.Fatalf("patch to deleted outbound = res:%v ce:%+v, want OUTBOUND_NOT_FOUND", out.res == nil, out.ce)
		}
		var afterClient model.Client
		db.First(&afterClient, clientRes.ID)
		var afterBinding model.ClientEgressBinding
		db.Where("client_id = ?", clientRes.ID).First(&afterBinding)
		configAfter, _ := readClientStoredRoute(db)
		stateAfter := batchApplyState(t, db)
		if afterClient.Remark != beforeClient.Remark || afterBinding.OutboundId != beforeBinding.OutboundId ||
			beforeBinding.OutboundId != outOld.Id ||
			fmt.Sprint(configAfter) != fmt.Sprint(configBefore) ||
			stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != len(stateBefore.Pending) ||
			clientApplyAuditCount(t, db, "patch", "") != auditBefore ||
			atomicLoadLastUpdateForTest() != 100 ||
			clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id = ?", outNew.Id), "deleted outbound") != 0 {
			t.Fatal("deleted-target patch left client/binding/route/audit/state/LastUpdate residue or mutated target")
		}
	})

	t.Run("batch_create_locks_sorted_targets_keeps_input_error_index_on_delete", func(t *testing.T) {
		outFirst := outboundLockNewOutbound(t, db, "batch-lock-first")
		outSecond := outboundLockNewOutbound(t, db, "batch-lock-second")
		// Ensure input order differs from ascending ID lock order.
		var clientsBefore, bindingsBefore, usageBefore, relBefore int64
		db.Model(&model.Client{}).Count(&clientsBefore)
		db.Model(&model.ClientEgressBinding{}).Count(&bindingsBefore)
		db.Model(&model.ClientUsage{}).Count(&usageBefore)
		db.Model(&model.ClientInbound{}).Count(&relBefore)
		auditBefore := clientApplyAuditCount(t, db, "create", "")
		stateBefore := batchApplyState(t, db)
		atomicStoreLastUpdateForTest(100)
		holder := outboundLockStartHolder(t, db, outFirst.Id, func(tx *gorm.DB) error {
			return tx.Where("id = ?", outFirst.Id).Delete(&model.Outbound{}).Error
		})
		body := batchApplyJSON(t, map[string]any{
			"action": "create",
			"params": map[string]any{"items": []map[string]any{
				{"name": "batch-lock-item-0", "enable": true, "outboundId": outSecond.Id},
				{"name": "batch-lock-item-1", "enable": true, "outboundId": outFirst.Id},
			}},
		})
		done := make(chan outboundAPIOutcome, 1)
		svc := &ClientResourceService{}
		go func() {
			res, ce := svc.ClientBatch(body, "admin", "batch-outbound-lock")
			done <- outboundAPIOutcome{batch: res, ce: ce}
		}()
		finished := false
		defer func() {
			if holder.tx != nil {
				_ = holder.tx.Rollback().Error
				holder.tx = nil
			}
			if !finished {
				select {
				case <-done:
				case <-time.After(coordWaitLimit):
					t.Errorf("batch waiter did not finish after holder rollback")
				}
			}
		}()
		outboundLockWaitPG(t, db, holder, done, "batch create outbound lock")
		holder.finish(t, true)
		out := waitOutboundAPIOutcome(t, done, "batch create result after holder commit")
		finished = true
		if out.batch != nil || out.ce == nil || out.ce.Code != "OUTBOUND_NOT_FOUND" || out.ce.Field != "items[1].outboundId" {
			t.Fatalf("batch create after target delete = batch:%v ce:%+v, want OUTBOUND_NOT_FOUND items[1].outboundId", out.batch == nil, out.ce)
		}
		var clientsAfter, bindingsAfter, usageAfter, relAfter int64
		db.Model(&model.Client{}).Count(&clientsAfter)
		db.Model(&model.ClientEgressBinding{}).Count(&bindingsAfter)
		db.Model(&model.ClientUsage{}).Count(&usageAfter)
		db.Model(&model.ClientInbound{}).Count(&relAfter)
		stateAfter := batchApplyState(t, db)
		if clientsAfter != clientsBefore || bindingsAfter != bindingsBefore || usageAfter != usageBefore || relAfter != relBefore ||
			clientApplyAuditCount(t, db, "create", "") != auditBefore ||
			stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != len(stateBefore.Pending) ||
			atomicLoadLastUpdateForTest() != 100 ||
			clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "batch-outbound-lock"), "batch lock idempotency") != 0 {
			t.Fatal("rejected locked-outbound batch create left business/relation/usage/audit/version/LastUpdate/idempotency residue")
		}
		if n := clientApplyTableCount(t, db.Model(&model.Outbound{}).Where("id IN ?", []uint{outFirst.Id, outSecond.Id}), "batch lock outbound residue"); n != 1 {
			t.Fatalf("batch lock outbounds remaining = %d, want the undeleted one", n)
		}
	})
}

func atomicStoreLastUpdateForTest(v int64) { atomic.StoreInt64(&LastUpdate, v) }
func atomicLoadLastUpdateForTest() int64   { return atomic.LoadInt64(&LastUpdate) }
