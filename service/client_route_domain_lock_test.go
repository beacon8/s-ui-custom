package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type clientRouteDomainResult struct {
	client *ClientWriteResult
	batch  *ClientBatchResult
	objs   []string
	err    error
	ce     *ClientResourceError
}

type clientRouteDomainCall struct {
	done   chan struct{}
	result clientRouteDomainResult
}

func launchClientRouteDomainCall(fn func() clientRouteDomainResult) *clientRouteDomainCall {
	call := &clientRouteDomainCall{done: make(chan struct{})}
	go func() {
		defer close(call.done)
		call.result = fn()
	}()
	return call
}

func (c *clientRouteDomainCall) wait(t *testing.T, label string) clientRouteDomainResult {
	t.Helper()
	select {
	case <-c.done:
		return c.result
	case <-time.After(coordWaitLimit):
		t.Fatalf("timed out waiting for %s", label)
		return clientRouteDomainResult{}
	}
}

func clientRouteDomainSetup(t *testing.T) (*gorm.DB, *model.Inbound, *model.Outbound, *model.Outbound) {
	t.Helper()
	db := clientPageSetup(t)
	prevLU := atomic.LoadInt64(&LastUpdate)
	t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
	in1, _, out1, out2 := seedBatchFixtures(t, db)
	return db, in1, out1, out2
}

func clientRouteDomainSetupPG(t *testing.T) (*gorm.DB, *model.Inbound, *model.Outbound, *model.Outbound) {
	t.Helper()
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL route-domain lock test")
	}
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/absent.env")
	db, isPG := coordSetupBackend(t)
	if !isPG {
		t.Fatal("route-domain PG test requires PostgreSQL")
	}
	prevLU := atomic.LoadInt64(&LastUpdate)
	t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
	in1, _, out1, out2 := seedBatchFixtures(t, db)
	return db, in1, out1, out2
}

func clientRouteDomainNewOutbound(t *testing.T, db *gorm.DB, tag string) model.Outbound {
	t.Helper()
	row := model.Outbound{Type: "socks", Tag: tag, Options: json.RawMessage(`{"server":"203.0.113.9","server_port":1080}`)}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("create outbound %s: %v", tag, err)
	}
	return row
}

func clientRouteDomainClientBody(t *testing.T, name, uuid string, inboundID uint, outboundID *uint) json.RawMessage {
	t.Helper()
	body := map[string]any{
		"name": name, "enable": true, "uuid": uuid,
		"config":   map[string]any{"mixed": map[string]any{"username": name, "password": "pw-" + name}},
		"inbounds": []uint{inboundID},
		"links":    []map[string]string{},
	}
	if outboundID != nil {
		body["outboundId"] = *outboundID
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func clientRouteDomainConfigPayload(t *testing.T, db *gorm.DB, mutate func(route map[string]any)) json.RawMessage {
	t.Helper()
	var setting model.Setting
	if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
		t.Fatal(err)
	}
	value := setting.Value
	if strings.TrimSpace(value) == "" {
		value = defaultConfig
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(value), &cfg); err != nil {
		t.Fatal(err)
	}
	route, ok := cfg["route"].(map[string]any)
	if !ok {
		route = map[string]any{}
		cfg["route"] = route
	}
	mutate(route)
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func clientRouteDomainManualRule(t *testing.T, db *gorm.DB, user, outbound string) json.RawMessage {
	t.Helper()
	return clientRouteDomainConfigPayload(t, db, func(route map[string]any) {
		route["final"] = "direct"
		rules, _ := route["rules"].([]any)
		rules = append(rules, map[string]any{"auth_user": []string{user}, "action": "route", "outbound": outbound})
		route["rules"] = rules
	})
}

func clientRouteDomainCreateBound(t *testing.T, svc *ClientResourceService, db *gorm.DB, name, uuid string, inboundID uint, outboundID uint) model.Client {
	t.Helper()
	res, ce := svc.CreateClient(clientRouteDomainClientBody(t, name, uuid, inboundID, &outboundID), "admin")
	if ce != nil || res == nil {
		t.Fatalf("create bound client %s: res=%v ce=%+v", name, res, ce)
	}
	var row model.Client
	if err := db.First(&row, res.ID).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func clientRouteDomainDirectBinding(t *testing.T, db *gorm.DB, clientID, outboundID uint) {
	t.Helper()
	if err := db.Create(&model.ClientEgressBinding{ClientId: clientID, OutboundId: outboundID, CreatedAt: time.Now().Unix()}).Error; err != nil {
		t.Fatalf("create direct binding: %v", err)
	}
}

func clientRouteDomainHolder(t *testing.T, db *gorm.DB, mode string) (tx *gorm.DB, pid int, xid string) {
	t.Helper()
	tx = db.Begin()
	if tx.Error != nil {
		t.Fatalf("begin route-lock holder: %v", tx.Error)
	}
	if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("holder pid: %v", err)
	}
	if err := tx.Raw("SELECT txid_current()::text").Scan(&xid).Error; err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("holder xid: %v", err)
	}
	var err error
	switch mode {
	case "shared":
		err = lockRouteConfigSharedTx(tx)
	case "exclusive":
		err = lockRouteConfigExclusiveTx(tx)
	default:
		t.Fatalf("unknown route lock mode %q", mode)
	}
	if err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("holder acquire %s: %v", mode, err)
	}
	return tx, pid, xid
}

func clientRouteDomainPGKeyLocks(t *testing.T, db *gorm.DB, pid int) []struct {
	Mode     string `gorm:"column:mode"`
	Granted  bool   `gorm:"column:granted"`
	ClassID  int64  `gorm:"column:class_id"`
	ObjID    int64  `gorm:"column:obj_id"`
	ObjSubID int64  `gorm:"column:obj_sub_id"`
} {
	t.Helper()
	var rows []struct {
		Mode     string `gorm:"column:mode"`
		Granted  bool   `gorm:"column:granted"`
		ClassID  int64  `gorm:"column:class_id"`
		ObjID    int64  `gorm:"column:obj_id"`
		ObjSubID int64  `gorm:"column:obj_sub_id"`
	}
	err := db.Raw(`SELECT mode, granted, classid::bigint AS class_id, objid::bigint AS obj_id, objsubid::bigint AS obj_sub_id
FROM pg_locks WHERE pid = ? AND locktype = 'advisory' AND classid::bigint = ? AND objid::bigint = ? AND objsubid = 2
ORDER BY granted DESC, mode`, pid, routeConfigLockNamespace, routeConfigLockKey).Scan(&rows).Error
	if err != nil {
		t.Fatalf("read pg_locks for pid %d: %v", pid, err)
	}
	return rows
}

type clientRouteDomainWaitEvidence struct {
	WaiterPID    int    `gorm:"column:waiter_pid"`
	HolderPID    int    `gorm:"column:holder_pid"`
	WaiterMode   string `gorm:"column:waiter_mode"`
	WaitType     string `gorm:"column:wait_event_type"`
	WaitEvent    string `gorm:"column:wait_event"`
	Query        string `gorm:"column:query"`
	BlockingPIDs string `gorm:"column:blocking_pids"`
}

func clientRouteDomainWaitAdvisory(t *testing.T, db *gorm.DB, holderPID int, holderXID, wantMode, querySubstr string, call *clientRouteDomainCall, label string) clientRouteDomainWaitEvidence {
	t.Helper()
	deadline := time.Now().Add(coordWaitLimit)
	for {
		select {
		case <-call.done:
			t.Fatalf("%s finished before route advisory wait was observed (holder pid=%d xid=%s mode=%s)", label, holderPID, holderXID, wantMode)
		default:
		}
		var rows []clientRouteDomainWaitEvidence
		err := db.Raw(`
SELECT w.pid AS waiter_pid, h.pid AS holder_pid, w.mode AS waiter_mode,
       a.wait_event_type AS wait_event_type, a.wait_event AS wait_event, a.query AS query,
       array_to_string(pg_blocking_pids(w.pid), ',') AS blocking_pids
FROM pg_locks w
JOIN pg_stat_activity a ON a.pid = w.pid
JOIN pg_locks h ON h.pid = ? AND ? = ANY(pg_blocking_pids(w.pid))
  AND h.locktype = 'advisory' AND h.granted
  AND h.classid::bigint = ? AND h.objid::bigint = ? AND h.objsubid = 2
WHERE a.datname = current_database()
  AND w.locktype = 'advisory' AND NOT w.granted
  AND w.classid::bigint = ? AND w.objid::bigint = ? AND w.objsubid = 2
  AND w.mode = ? AND w.pid <> h.pid
  AND ? = ANY(pg_blocking_pids(w.pid))
  AND a.wait_event_type = 'Lock' AND a.wait_event = 'advisory'
  AND a.query ILIKE ?`, holderPID, holderPID, routeConfigLockNamespace, routeConfigLockKey, routeConfigLockNamespace, routeConfigLockKey, wantMode, holderPID, "%"+querySubstr+"%").Scan(&rows).Error
		if err != nil {
			t.Fatalf("%s: observe route advisory wait: %v", label, err)
		}
		if len(rows) > 1 {
			t.Fatalf("%s: route advisory waiters = %d, want 1: %+v", label, len(rows), rows)
		}
		if len(rows) == 1 {
			ev := rows[0]
			if ev.WaiterPID <= 0 || ev.WaiterPID == ev.HolderPID || ev.HolderPID != holderPID || ev.WaiterMode != wantMode ||
				ev.WaitType != "Lock" || ev.WaitEvent != "advisory" ||
				!strings.Contains(ev.Query, querySubstr) ||
				!clientRouteDomainPGBlockedByExactHolder(ev.BlockingPIDs, holderPID) {
				t.Fatalf("%s: unexpected route advisory wait evidence: %+v (holder pid=%d xid=%s)", label, ev, holderPID, holderXID)
			}
			t.Logf("%s: PG route lock wait evidence holder_pid=%d holder_xid=%s waiter_pid=%d waiter_mode=%s wait=%s/%s blockers=[%s] query=%q", label, ev.HolderPID, holderXID, ev.WaiterPID, ev.WaiterMode, ev.WaitType, ev.WaitEvent, ev.BlockingPIDs, strings.TrimSpace(ev.Query))
			return ev
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: timed out waiting for route advisory waiter holder=%d mode=%s", label, holderPID, wantMode)
		}
		runtime.Gosched()
	}
}

func clientRouteDomainPGBlockedByExactHolder(blockingPIDs string, holderPID int) bool {
	want := fmt.Sprintf("%d", holderPID)
	for _, token := range strings.Split(blockingPIDs, ",") {
		if strings.TrimSpace(token) == want {
			return true
		}
	}
	return false
}

func clientRouteDomainAbortUncollected(label string) {
	msg := fmt.Sprintf("CLEANUP TIMEOUT: %s operation was not collected within %s; globals/fixtures kept", label, outboundLockCleanupTimeout)
	if os.Getenv(outboundLockChildEnv) == "1" {
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(2)
	}
	panic(msg)
}

// runBlockedUnderRouteLock holds one advisory lock mode in a blocker
// transaction, launches the real participant operation, observes the exact
// waiter mode/query/PID evidence, releases the blocker, and collects the
// operation. Any failure first releases the blocker and collects the launched
// operation before returning/restoring test state.
func runBlockedUnderRouteLock(t *testing.T, db *gorm.DB, holderMode, wantWaiterMode, querySubstr, label string, fn func() clientRouteDomainResult) (clientRouteDomainResult, clientRouteDomainWaitEvidence) {
	t.Helper()
	holderTx, holderPID, holderXID := clientRouteDomainHolder(t, db, holderMode)
	holderOpen := true
	var call *clientRouteDomainCall
	collected := false
	defer func() {
		if holderOpen && holderTx != nil {
			_ = holderTx.Rollback().Error
			holderOpen = false
		}
		if call != nil && !collected {
			timer := time.NewTimer(outboundLockCleanupTimeout)
			select {
			case <-call.done:
				timer.Stop()
			case <-timer.C:
				clientRouteDomainAbortUncollected(label)
			}
		}
	}()
	locked := clientRouteDomainPGKeyLocks(t, db, holderPID)
	if len(locked) != 1 || !locked[0].Granted || locked[0].ClassID != int64(routeConfigLockNamespace) || locked[0].ObjID != int64(routeConfigLockKey) || locked[0].ObjSubID != 2 {
		t.Fatalf("%s: holder route lock rows = %+v, want granted key (1414089025,6)", label, locked)
	}
	call = launchClientRouteDomainCall(fn)
	ev := clientRouteDomainWaitAdvisory(t, db, holderPID, holderXID, wantWaiterMode, querySubstr, call, label)
	if err := holderTx.Commit().Error; err != nil {
		t.Fatalf("%s: commit blocker: %v", label, err)
	}
	holderOpen = false
	res := call.wait(t, label+" operation after lock release")
	collected = true
	return res, ev
}

func runUnderExclusiveWithoutBlock(t *testing.T, db *gorm.DB, label string, fn func() clientRouteDomainResult) clientRouteDomainResult {
	t.Helper()
	holderTx, _, _ := clientRouteDomainHolder(t, db, "exclusive")
	holderOpen := true
	call := launchClientRouteDomainCall(fn)
	collected := false
	defer func() {
		if holderOpen && holderTx != nil {
			_ = holderTx.Rollback().Error
			holderOpen = false
		}
		if call != nil && !collected {
			timer := time.NewTimer(outboundLockCleanupTimeout)
			select {
			case <-call.done:
				timer.Stop()
			case <-timer.C:
				clientRouteDomainAbortUncollected(label)
			}
		}
	}()
	select {
	case <-call.done:
		collected = true
	case <-time.After(coordWaitLimit):
		t.Fatalf("%s unexpectedly blocked on route config lock while exclusive lock held", label)
	}
	if err := holderTx.Rollback().Error; err != nil {
		t.Fatalf("%s: rollback blocker: %v", label, err)
	}
	holderOpen = false
	return call.result
}

func clientRouteDomainAPIResult(res *ClientWriteResult, ce *ClientResourceError) clientRouteDomainResult {
	return clientRouteDomainResult{client: res, ce: ce}
}

func clientRouteDomainBatchResult(res *ClientBatchResult, ce *ClientResourceError) clientRouteDomainResult {
	return clientRouteDomainResult{batch: res, ce: ce}
}

func TestClientRouteDomainLockProtocolPG(t *testing.T) {
	outboundLockIsolate(t, testClientRouteDomainLockProtocolPGBody)
}

func testClientRouteDomainLockProtocolPGBody(t *testing.T) {
	if clientRouteDomainPGBlockedByExactHolder("1123, 1234", 123) ||
		!clientRouteDomainPGBlockedByExactHolder("456, 123, 789", 123) {
		t.Fatal("pg_blocking_pids holder match is not exact integer matching")
	}
	db, _, _, _ := clientRouteDomainSetupPG(t)

	// Exclusive key (1414089025,6) is independent from core-apply key (1414089025,5).
	holder, holderPID, _ := clientRouteDomainHolder(t, db, "exclusive")
	rows := clientRouteDomainPGKeyLocks(t, db, holderPID)
	if len(rows) != 1 || !rows[0].Granted || rows[0].Mode != "ExclusiveLock" || rows[0].ClassID != int64(routeConfigLockNamespace) || rows[0].ObjID != int64(routeConfigLockKey) || rows[0].ObjSubID != 2 {
		_ = holder.Rollback().Error
		t.Fatalf("exclusive holder pg_locks = %+v", rows)
	}
	key5Tx := db.Begin()
	if key5Tx.Error != nil {
		_ = holder.Rollback().Error
		t.Fatalf("begin key5 independent probe tx: %v", key5Tx.Error)
	}
	var key5Acquired bool
	key5Err := key5Tx.Raw("SELECT pg_try_advisory_xact_lock_shared(1414089025, 5)").Scan(&key5Acquired).Error
	if rbErr := key5Tx.Rollback().Error; key5Err == nil {
		key5Err = rbErr
	}
	if key5Err != nil || !key5Acquired {
		_ = holder.Rollback().Error
		t.Fatalf("core-apply advisory key 5 conflicted with route key 6: acquired=%v err=%v", key5Acquired, key5Err)
	}
	if err := holder.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if routeConfigLockNamespace == 1414089025 && routeConfigLockKey == 5 {
		t.Fatal("route config lock key collides with core-apply key 5")
	}
	if uint64(routeConfigLockNamespace)<<32|uint64(routeConfigLockKey) == uint64(clientNameWriteLockKey) {
		t.Fatal("route config lock key collides with client-name lock")
	}

	// Two shared holders coexist; each pg_locks row is granted ShareLock on key 6.
	shared1, pid1, _ := clientRouteDomainHolder(t, db, "shared")
	shared2, pid2, _ := clientRouteDomainHolder(t, db, "shared")
	for _, pid := range []int{pid1, pid2} {
		rows := clientRouteDomainPGKeyLocks(t, db, pid)
		if len(rows) != 1 || !rows[0].Granted || rows[0].Mode != "ShareLock" {
			_ = shared1.Rollback().Error
			_ = shared2.Rollback().Error
			t.Fatalf("shared holder pid %d pg_locks = %+v", pid, rows)
		}
	}
	if err := shared1.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := shared2.Rollback().Error; err != nil {
		t.Fatal(err)
	}

	// Rollback releases both shared and exclusive locks immediately.
	rel, relPID, _ := clientRouteDomainHolder(t, db, "shared")
	if err := rel.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if rows := clientRouteDomainPGKeyLocks(t, db, relPID); len(rows) != 0 {
		t.Fatalf("rolled-back shared holder still has pg_locks = %+v", rows)
	}
	excl, _, _ := clientRouteDomainHolder(t, db, "exclusive")
	if err := excl.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	sharedAfter, _, _ := clientRouteDomainHolder(t, db, "shared")
	if err := sharedAfter.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	t.Logf("PG route lock key evidence: namespace=%d key=%d independent from core-apply key 5 and name-lock key %d; shared+shared coexisted; rollback released", routeConfigLockNamespace, routeConfigLockKey, clientNameWriteLockKey)
}

func TestClientRouteDomainLockModesPG(t *testing.T) {
	outboundLockIsolate(t, testClientRouteDomainLockModesPGBody)
}

func testClientRouteDomainLockModesPGBody(t *testing.T) {
	db, in1, _, _ := clientRouteDomainSetupPG(t)
	svc := &ClientResourceService{}
	cfg := &ConfigService{}

	// Shared participants: hold exclusive route lock, prove each blocks as
	// ShareLock on the isolated key and succeeds after release.
	t.Run("shared_create_binding", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-create-out")
		res, _ := runBlockedUnderRouteLock(t, db, "exclusive", "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", "create binding", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.CreateClient(clientRouteDomainClientBody(t, "rd-create-client", "f9000001-0001-4001-8001-000000000001", in1.Id, &out.Id), "admin"))
		})
		if res.ce != nil || res.client == nil {
			t.Fatalf("create binding after shared wait: client=%v ce=%+v", res.client != nil, res.ce)
		}
	})
	t.Run("shared_patch_binding", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-patch-out")
		created, ce := svc.CreateClient(clientRouteDomainClientBody(t, "rd-patch-client", "f9000001-0001-4001-8001-000000000002", in1.Id, nil), "admin")
		if ce != nil || created == nil {
			t.Fatalf("pre-create unbound client: %v %+v", created != nil, ce)
		}
		body := json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, out.Id))
		res, _ := runBlockedUnderRouteLock(t, db, "exclusive", "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", "patch binding", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.PatchClient(created.ID, body, "admin"))
		})
		if res.ce != nil || res.client == nil {
			t.Fatalf("patch binding after shared wait: client=%v ce=%+v", res.client != nil, res.ce)
		}
	})
	t.Run("shared_batch_create_binding", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-batch-out")
		body := batchApplyJSON(t, map[string]any{
			"action": "create", "params": map[string]any{"items": []map[string]any{{
				"name": "rd-batch-client", "enable": true, "inbounds": []uint{in1.Id}, "outboundId": out.Id,
				"config": map[string]any{"mixed": map[string]any{"username": "rd-batch-client", "password": "pw"}},
			}}},
		})
		res, _ := runBlockedUnderRouteLock(t, db, "exclusive", "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", "batch create binding", func() clientRouteDomainResult {
			return clientRouteDomainBatchResult(svc.ClientBatch(body, "admin", "rd-batch-create-key"))
		})
		if res.ce != nil || res.batch == nil {
			t.Fatalf("batch create binding after shared wait: batch=%v ce=%+v", res.batch != nil, res.ce)
		}
	})
	t.Run("shared_bound_patch_rename", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-rename-out")
		bound := clientRouteDomainCreateBound(t, svc, db, "rd-rename-old", "f9000001-0001-4001-8001-000000000003", in1.Id, out.Id)
		res, _ := runBlockedUnderRouteLock(t, db, "exclusive", "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", "bound patch rename", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.PatchClient(bound.Id, json.RawMessage(`{"name":"rd-rename-new"}`), "admin"))
		})
		if res.ce != nil || res.client == nil {
			t.Fatalf("bound rename after shared wait: client=%v ce=%+v", res.client != nil, res.ce)
		}
	})
	t.Run("shared_legacy_bound_rename", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-legacy-rename-out")
		bound := clientRouteDomainCreateBound(t, svc, db, "rd-legacy-old", "f9000001-0001-4001-8001-000000000004", in1.Id, out.Id)
		payload := routeGuardRenamePayload(t, bound, "rd-legacy-new")
		res, _ := runBlockedUnderRouteLock(t, db, "exclusive", "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", "legacy bound rename", func() clientRouteDomainResult {
			objs, err := cfg.Save("clients", "edit", payload, "", "admin", "panel.example")
			return clientRouteDomainResult{objs: objs, err: err}
		})
		if res.err != nil {
			t.Fatalf("legacy bound rename after shared wait: %v", res.err)
		}
	})
	t.Run("shared_outbound_edit_bound", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-out-edit")
		_ = clientRouteDomainCreateBound(t, svc, db, "rd-out-edit-client", "f9000001-0001-4001-8001-000000000005", in1.Id, out.Id)
		payload := json.RawMessage(fmt.Sprintf(`{"id":%d,"type":"socks","tag":%q,"server":"203.0.113.55","server_port":1081}`, out.Id, out.Tag))
		res, _ := runBlockedUnderRouteLock(t, db, "exclusive", "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", "bound outbound edit", func() clientRouteDomainResult {
			objs, err := cfg.Save("outbounds", "edit", payload, "", "admin", "panel.example")
			return clientRouteDomainResult{objs: objs, err: err}
		})
		if res.err != nil {
			t.Fatalf("bound outbound edit after shared wait: %v", res.err)
		}
	})
	t.Run("shared_import_bindings_existing_config", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-import-existing-out")
		client := seedBatchClient(t, db, "rd-import-existing-user", "g", 0, 0, []uint{in1.Id})
		res, _ := runBlockedUnderRouteLock(t, db, "exclusive", "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", "import bindings existing config", func() clientRouteDomainResult {
			tx := db.Begin()
			if tx.Error != nil {
				return clientRouteDomainResult{err: tx.Error}
			}
			err := CreateImportBindings(tx, []*model.Client{&client}, []*model.Outbound{&out})
			if err == nil {
				err = tx.Commit().Error
			} else {
				_ = tx.Rollback().Error
			}
			return clientRouteDomainResult{err: err}
		})
		if res.err != nil {
			t.Fatalf("import bindings with existing config after shared wait: %v", res.err)
		}
	})

	// Exclusive participants: hold shared route lock, prove each blocks as
	// ExclusiveLock and completes after release.
	t.Run("exclusive_config_save", func(t *testing.T) {
		payload := clientRouteDomainConfigPayload(t, db, func(route map[string]any) {
			route["final"] = "direct"
		})
		res, _ := runBlockedUnderRouteLock(t, db, "shared", "ExclusiveLock", "pg_advisory_xact_lock(1414089025, 6)", "config save", func() clientRouteDomainResult {
			objs, err := cfg.Save("config", "edit", payload, "", "admin", "panel.example")
			return clientRouteDomainResult{objs: objs, err: err}
		})
		if res.err != nil {
			t.Fatalf("config save after exclusive wait: %v", res.err)
		}
	})
	t.Run("exclusive_outbound_delete", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-delete-outbound")
		payload, _ := json.Marshal(out.Tag)
		res, _ := runBlockedUnderRouteLock(t, db, "shared", "ExclusiveLock", "pg_advisory_xact_lock(1414089025, 6)", "outbound delete", func() clientRouteDomainResult {
			objs, err := cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
			return clientRouteDomainResult{objs: objs, err: err}
		})
		if res.err != nil {
			t.Fatalf("outbound delete after exclusive wait: %v", res.err)
		}
	})
	t.Run("exclusive_client_delete_bound", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-client-del-out")
		bound := clientRouteDomainCreateBound(t, svc, db, "rd-client-del", "f9000001-0001-4001-8001-000000000006", in1.Id, out.Id)
		res, _ := runBlockedUnderRouteLock(t, db, "shared", "ExclusiveLock", "pg_advisory_xact_lock(1414089025, 6)", "client delete", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.DeleteClient(bound.Id, "admin"))
		})
		if res.ce != nil || res.client == nil {
			t.Fatalf("client delete after exclusive wait: client=%v ce=%+v", res.client != nil, res.ce)
		}
	})
	t.Run("exclusive_batch_delete_bound", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-batch-del-out")
		bound := clientRouteDomainCreateBound(t, svc, db, "rd-batch-del", "f9000001-0001-4001-8001-000000000007", in1.Id, out.Id)
		body := batchApplyJSON(t, map[string]any{"target": map[string]any{"ids": []uint{bound.Id}}, "action": "delete", "params": map[string]any{}})
		res, _ := runBlockedUnderRouteLock(t, db, "shared", "ExclusiveLock", "pg_advisory_xact_lock(1414089025, 6)", "batch delete", func() clientRouteDomainResult {
			return clientRouteDomainBatchResult(svc.ClientBatch(body, "admin", "rd-batch-del-key"))
		})
		if res.ce != nil || res.batch == nil {
			t.Fatalf("batch delete after exclusive wait: batch=%v ce=%+v", res.batch != nil, res.ce)
		}
	})
	t.Run("exclusive_import_missing_config", func(t *testing.T) {
		var savedConfig model.Setting
		hadConfig := db.Where("key = ?", "config").Limit(1).Find(&savedConfig).RowsAffected == 1
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if hadConfig {
				_ = db.Create(&model.Setting{Key: "config", Value: savedConfig.Value}).Error
			}
		})
		out := clientRouteDomainNewOutbound(t, db, "rd-import-missing-out")
		client := seedBatchClient(t, db, "rd-import-missing-user", "g", 0, 0, []uint{in1.Id})
		res, _ := runBlockedUnderRouteLock(t, db, "shared", "ExclusiveLock", "pg_advisory_xact_lock(1414089025, 6)", "import bindings missing config", func() clientRouteDomainResult {
			tx := db.Begin()
			if tx.Error != nil {
				return clientRouteDomainResult{err: tx.Error}
			}
			err := CreateImportBindings(tx, []*model.Client{&client}, []*model.Outbound{&out})
			if err == nil {
				err = tx.Commit().Error
			} else {
				_ = tx.Rollback().Error
			}
			return clientRouteDomainResult{err: err}
		})
		if res.err != nil {
			t.Fatalf("import bindings with missing config after exclusive wait: %v", res.err)
		}
	})

	// Unrelated/read-only/no-op operations must not take the route lock: all
	// complete while an exclusive holder is open.
	t.Run("unrelated_operations_do_not_take_route_lock", func(t *testing.T) {
		out := clientRouteDomainNewOutbound(t, db, "rd-nolock-out")
		otherOut := clientRouteDomainNewOutbound(t, db, "rd-nolock-other")
		bound := clientRouteDomainCreateBound(t, svc, db, "rd-nolock-bound", "f9000001-0001-4001-8001-000000000008", in1.Id, out.Id)
		res := runUnderExclusiveWithoutBlock(t, db, "read-only page", func() clientRouteDomainResult {
			page, ce := svc.ClientPage(ClientPageRequest{Limit: 1})
			return clientRouteDomainResult{err: pageErr(page, ce)}
		})
		if res.err != nil {
			t.Fatalf("read-only page blocked/error: %v", res.err)
		}
		res = runUnderExclusiveWithoutBlock(t, db, "unbound create", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.CreateClient(clientRouteDomainClientBody(t, "rd-nolock-create", "f9000001-0001-4001-8001-000000000009", in1.Id, nil), "admin"))
		})
		if res.ce != nil || res.client == nil {
			t.Fatalf("unbound create failed under exclusive route lock: %v %+v", res.client != nil, res.ce)
		}
		unboundForDelete, ce := svc.CreateClient(clientRouteDomainClientBody(t, "rd-nolock-delete", "f9000001-0001-4001-8001-000000000012", in1.Id, nil), "admin")
		if ce != nil || unboundForDelete == nil {
			t.Fatalf("create unbound client for delete: %v %+v", unboundForDelete != nil, ce)
		}
		res = runUnderExclusiveWithoutBlock(t, db, "unbound delete", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.DeleteClient(unboundForDelete.ID, "admin"))
		})
		if res.ce != nil || res.client == nil {
			t.Fatalf("unbound delete failed under exclusive route lock: %v %+v", res.client != nil, res.ce)
		}
		res = runUnderExclusiveWithoutBlock(t, db, "metadata patch", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.PatchClient(bound.Id, json.RawMessage(`{"remark":"rd-nolock-meta"}`), "admin"))
		})
		if res.ce != nil {
			t.Fatalf("metadata patch failed under exclusive route lock: %+v", res.ce)
		}
		res = runUnderExclusiveWithoutBlock(t, db, "limit patch", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.PatchClient(bound.Id, json.RawMessage(`{"maxConns":7}`), "admin"))
		})
		if res.ce != nil {
			t.Fatalf("limit patch failed under exclusive route lock: %+v", res.ce)
		}
		res = runUnderExclusiveWithoutBlock(t, db, "same binding no-op", func() clientRouteDomainResult {
			return clientRouteDomainAPIResult(svc.PatchClient(bound.Id, json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, out.Id)), "admin"))
		})
		if res.ce != nil {
			t.Fatalf("same-binding no-op failed under exclusive route lock: %+v", res.ce)
		}
		batchBody := batchApplyJSON(t, map[string]any{
			"action": "create", "params": map[string]any{"items": []map[string]any{{
				"name": "rd-nolock-batch", "enable": true, "inbounds": []uint{in1.Id},
				"config": map[string]any{"mixed": map[string]any{"username": "rd-nolock-batch", "password": "pw"}},
			}}},
		})
		res = runUnderExclusiveWithoutBlock(t, db, "unbound batch create", func() clientRouteDomainResult {
			return clientRouteDomainBatchResult(svc.ClientBatch(batchBody, "admin", "rd-nolock-batch-key"))
		})
		if res.ce != nil || res.batch == nil {
			t.Fatalf("unbound batch create failed under exclusive route lock: %v %+v", res.batch != nil, res.ce)
		}
		unboundPayload := json.RawMessage(fmt.Sprintf(`{"id":%d,"type":"socks","tag":%q,"server":"203.0.113.77","server_port":1082}`, otherOut.Id, otherOut.Tag))
		res = runUnderExclusiveWithoutBlock(t, db, "unbound outbound edit", func() clientRouteDomainResult {
			objs, err := cfg.Save("outbounds", "edit", unboundPayload, "", "admin", "panel.example")
			return clientRouteDomainResult{objs: objs, err: err}
		})
		if res.err != nil {
			t.Fatalf("unbound outbound edit failed under exclusive route lock: %v", res.err)
		}
	})
}

func pageErr(_ any, ce *ClientResourceError) error {
	if ce != nil {
		return ce
	}
	return nil
}

func TestClientRouteDomainFailureReleasePG(t *testing.T) {
	outboundLockIsolate(t, testClientRouteDomainFailureReleasePGBody)
}

func testClientRouteDomainFailureReleasePGBody(t *testing.T) {
	db, in1, _, _ := clientRouteDomainSetupPG(t)
	svc := &ClientResourceService{}
	cfg := &ConfigService{}

	// Shared lock acquired by a production operation that then fails validation:
	// rollback must release the advisory lock immediately.
	out := clientRouteDomainNewOutbound(t, db, "rd-release-out")
	_ = clientRouteDomainCreateBound(t, svc, db, "rd-release-owner", "f9000001-0001-4001-8001-000000000010", in1.Id, out.Id)
	_, ce := svc.CreateClient(clientRouteDomainClientBody(t, "rd-release-conflict", "f9000001-0001-4001-8001-000000000011", in1.Id, &out.Id), "admin")
	if ce == nil || ce.Code != "OUTBOUND_CONFLICT" {
		t.Fatalf("conflicting bind err=%+v, want OUTBOUND_CONFLICT", ce)
	}
	excl, _, _ := clientRouteDomainHolder(t, db, "exclusive")
	if err := excl.Rollback().Error; err != nil {
		t.Fatalf("release after shared-lock validation failure: %v", err)
	}

	// Exclusive lock acquired by config Save that then fails validation must
	// likewise release on rollback.
	badPayload := clientRouteDomainConfigPayload(t, db, func(route map[string]any) {
		route["final"] = out.Tag
	})
	if _, err := cfg.Save("config", "edit", badPayload, "", "admin", "panel.example"); err == nil {
		t.Fatal("config final referencing bound outbound unexpectedly succeeded")
	}
	shared, _, _ := clientRouteDomainHolder(t, db, "shared")
	if err := shared.Rollback().Error; err != nil {
		t.Fatalf("release after exclusive-lock validation failure: %v", err)
	}
	t.Logf("PG route lock failure release verified for shared validation failure and exclusive config rejection")
}

const clientRouteDomainCleanupFailureEnv = "SUI_CLIENT_ROUTE_DOMAIN_CLEANUP_FAILURE_HELPER"

// TestClientRouteDomainCleanupFailureHelperProcess intentionally drives a real
// production participant into the route advisory wait, then lets cleanup
// release the route holder while a second real production lock (core-apply key
// 5) keeps the operation blocked. Collection times out in the race child and
// exits immediately without running deferred global/fixture cleanups.
func TestClientRouteDomainCleanupFailureHelperProcess(t *testing.T) {
	if os.Getenv(clientRouteDomainCleanupFailureEnv) != "1" {
		t.Skip("subprocess helper")
	}
	env := outboundLockSetupPG(t)
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("maintenance for cleanup failure helper: %v", err)
	}
	db, in1 := env.db, env.inbound
	svc := &ClientResourceService{}
	out := clientRouteDomainNewOutbound(t, db, "rd-cleanup-fail-out")
	routeHolderTx, holderPID, holderXID := clientRouteDomainHolder(t, db, "exclusive")
	key5Tx := db.Begin()
	if key5Tx.Error != nil {
		t.Fatalf("begin key5 blocker: %v", key5Tx.Error)
	}
	if err := key5Tx.Exec("SELECT pg_advisory_xact_lock(1414089025, 5)").Error; err != nil {
		t.Fatalf("lock key5 blocker: %v", err)
	}
	call := launchClientRouteDomainCall(func() clientRouteDomainResult {
		return clientRouteDomainAPIResult(svc.CreateClient(clientRouteDomainClientBody(t, "rd-cleanup-fail-client", "f9b00001-0001-4001-8001-000000000001", in1.Id, &out.Id), "admin"))
	})
	ev := clientRouteDomainWaitAdvisory(t, db, holderPID, holderXID, "ShareLock", "pg_advisory_xact_lock_shared(1414089025, 6)", call, "cleanup failure real business")
	fmt.Fprintf(os.Stderr, "ROUTE_DOMAIN_CLEANUP_FAILURE real business waiter_pid=%d holder_pid=%d query=%q\n", ev.WaiterPID, ev.HolderPID, strings.TrimSpace(ev.Query))
	cleanup := newOutboundLockCleanup("route-domain real business", call.done)
	cleanup.release(func() {
		fmt.Fprintln(os.Stderr, "ROUTE_DOMAIN_CLEANUP_FAILURE release route holder called")
		if err := routeHolderTx.Rollback().Error; err != nil {
			fmt.Fprintf(os.Stderr, "ROUTE_DOMAIN_CLEANUP_FAILURE release route holder error=%v\n", err)
		}
	})
	cleanup.finish(t)
	t.Fatal("route-domain failure helper executor was unexpectedly collected")
}

func TestClientRouteDomainCleanupFailureIsolation(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN not set")
	}
	if os.Getenv(clientRouteDomainCleanupFailureEnv) == "1" {
		t.Skip("inside failure helper child")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClientRouteDomainCleanupFailureHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), outboundLockChildEnv+"=1", clientRouteDomainCleanupFailureEnv+"=1")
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
		"ROUTE_DOMAIN_CLEANUP_FAILURE real business waiter_pid=",
		"pg_advisory_xact_lock_shared(1414089025, 6)",
		"ROUTE_DOMAIN_CLEANUP_FAILURE release route holder called",
		"CLEANUP TIMEOUT: route-domain real business",
	} {
		if !strings.Contains(raw, marker) {
			t.Fatalf("failure isolation child output missing %q (err=%v)\n%s", marker, err, raw)
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		t.Log(line)
	}
}

func TestClientRouteDomainSerialInvariantsDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, in1, out1, out2 := clientRouteDomainSetup(t)
		svc := &ClientResourceService{}
		cfg := &ConfigService{}

		// API binding first, then config route.final pointing at it must reject.
		bound := clientRouteDomainCreateBound(t, svc, db, "rd-serial-bound", "f9000002-0001-4001-8001-000000000001", in1.Id, out1.Id)
		finalOut1 := clientRouteDomainConfigPayload(t, db, func(route map[string]any) { route["final"] = out1.Tag })
		if _, err := cfg.Save("config", "edit", finalOut1, "", "admin", "panel.example"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "exclusively bound") {
			t.Fatalf("config final bound target should reject, got %v", err)
		}

		// Config route.final unbound target first, then API binding must reject.
		finalOut2 := clientRouteDomainConfigPayload(t, db, func(route map[string]any) { route["final"] = out2.Tag })
		if _, err := cfg.Save("config", "edit", finalOut2, "", "admin", "panel.example"); err != nil {
			t.Fatalf("config final unbound target save: %v", err)
		}
		if res, ce := svc.CreateClient(clientRouteDomainClientBody(t, "rd-serial-final-conflict", "f9000002-0001-4001-8001-000000000002", in1.Id, &out2.Id), "admin"); res != nil || ce == nil || ce.Code != "OUTBOUND_CONFLICT" {
			t.Fatalf("API bind route.final outbound = res:%v ce:%+v, want OUTBOUND_CONFLICT", res != nil, ce)
		}

		// Manual auth_user rule naming a future bound-client name blocks both
		// API bound rename and legacy client save rename.
		if _, err := cfg.Save("config", "edit", clientRouteDomainManualRule(t, db, "rd-serial-manual-name", "direct"), "", "admin", "panel.example"); err != nil {
			t.Fatalf("save manual rule for unbound name: %v", err)
		}
		out3 := clientRouteDomainNewOutbound(t, db, "rd-serial-out3")
		renameBound := clientRouteDomainCreateBound(t, svc, db, "rd-serial-old-name", "f9000002-0001-4001-8001-000000000003", in1.Id, out3.Id)
		if res, ce := svc.PatchClient(renameBound.Id, json.RawMessage(`{"name":"rd-serial-manual-name"}`), "admin"); res != nil || ce == nil || ce.Code != "OUTBOUND_CONFLICT" {
			t.Fatalf("API rename bound client to manual-rule name = res:%v ce:%+v, want OUTBOUND_CONFLICT", res != nil, ce)
		}
		var afterRename model.Client
		if err := db.First(&afterRename, renameBound.Id).Error; err != nil || afterRename.Name != "rd-serial-old-name" {
			t.Fatalf("failed API rename mutated client: %+v err=%v", afterRename, err)
		}
		legacyPayload := routeGuardRenamePayload(t, renameBound, "rd-serial-manual-name")
		if _, err := cfg.Save("clients", "edit", legacyPayload, "", "admin", "panel.example"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "targets client") {
			t.Fatalf("legacy bound rename to manual-rule name should reject, got %v", err)
		}

		// Import bindings validate stored route constraints and leave no binding
		// or partial rows on rejection (manual client/tag/final rules).
		impOut1 := clientRouteDomainNewOutbound(t, db, "rd-import-out1")
		impClient1 := seedBatchClient(t, db, "rd-import-user1", "g", 0, 0, []uint{in1.Id})
		if _, err := cfg.Save("config", "edit", clientRouteDomainManualRule(t, db, "rd-import-user1", "direct"), "", "admin", "panel.example"); err != nil {
			t.Fatalf("save import manual client rule: %v", err)
		}
		tx := db.Begin()
		if err := CreateImportBindings(tx, []*model.Client{&impClient1}, []*model.Outbound{&impOut1}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "targets client") {
			_ = tx.Rollback().Error
			t.Fatalf("import binding manual client conflict got %v", err)
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", impOut1.Id), "rejected import binding"); n != 0 {
			t.Fatal("rejected import left binding row")
		}
		out4 := clientRouteDomainNewOutbound(t, db, "rd-serial-out4")
		if _, err := cfg.Save("config", "edit", clientRouteDomainManualRule(t, db, "rd-import-user1", out4.Tag), "", "admin", "panel.example"); err != nil {
			t.Fatalf("save import manual outbound rule: %v", err)
		}
		impClient2 := seedBatchClient(t, db, "rd-import-user2", "g", 0, 0, []uint{in1.Id})
		tx = db.Begin()
		if err := CreateImportBindings(tx, []*model.Client{&impClient2}, []*model.Outbound{&out4}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "references exclusively bound outbound") {
			_ = tx.Rollback().Error
			t.Fatalf("import binding manual outbound conflict got %v", err)
		}
		_ = tx.Rollback().Error
		out5 := clientRouteDomainNewOutbound(t, db, "rd-import-out3")
		finalImport := clientRouteDomainConfigPayload(t, db, func(route map[string]any) { route["final"] = out5.Tag })
		if _, err := cfg.Save("config", "edit", finalImport, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save import final outbound: %v", err)
		}
		impClient3 := seedBatchClient(t, db, "rd-import-user3", "g", 0, 0, []uint{in1.Id})
		tx = db.Begin()
		if err := CreateImportBindings(tx, []*model.Client{&impClient3}, []*model.Outbound{&out5}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "route.final") {
			_ = tx.Rollback().Error
			t.Fatalf("import binding route.final conflict got %v", err)
		}
		_ = tx.Rollback().Error
		if n := clientApplyTableCount(t, db.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", out5.Id), "rejected import final binding"); n != 0 {
			t.Fatal("rejected import final left binding row")
		}
		// Serial valid import binding still works.
		impOut4 := clientRouteDomainNewOutbound(t, db, "rd-import-valid-out")
		impClient4 := seedBatchClient(t, db, "rd-import-valid-user", "g", 0, 0, []uint{in1.Id})
		if _, err := cfg.Save("config", "edit", clientRouteDomainConfigPayload(t, db, func(route map[string]any) { route["final"] = "direct" }), "", "admin", "panel.example"); err != nil {
			t.Fatalf("reset final direct for import: %v", err)
		}
		tx = db.Begin()
		if err := CreateImportBindings(tx, []*model.Client{&impClient4}, []*model.Outbound{&impOut4}); err != nil {
			_ = tx.Rollback().Error
			t.Fatalf("valid serial import binding: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientEgressBinding{}).Where("client_id = ? AND outbound_id = ?", impClient4.Id, impOut4.Id), "valid import binding"); n != 1 {
			t.Fatal("valid serial import binding missing")
		}
		if bound.Id == 0 || out3.Id == 0 {
			t.Fatal("fixture sanity failed")
		}
	})
}
