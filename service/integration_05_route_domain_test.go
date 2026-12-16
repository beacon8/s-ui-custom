package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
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
)

// V8 route-domain regression: real legacy ConfigService.Save/OutboundService.Save
// delete vs real API Create/Patch/ClientBatch against the shared PG route-domain
// advisory lock (1414089025, 6). Every scenario is isolated in a subprocess via
// the existing outboundLockIsolate helper; callbacks only pause real production
// transactions after their write, never modify production behavior.

const (
	routeDomainLockNamespace int64 = 1414089025
	routeDomainLockKey       int64 = 6

	routeDomainClientName  = "r77c-domain-new"
	routeDomainClientUUID  = "f9000001-0001-4001-8001-000000000001"
	routeDomainBatchKey    = "route-domain-batch-key"
	routeDomainBatchUUID   = "f9000001-0001-4001-8001-000000000001"
	routeDomainOrdAUUID    = "f90000a0-0001-4001-8001-000000000001"
	routeDomainOrdB        = "f90000b0-0001-4001-8001-000000000002"
	routeDomainBobUUID     = "f90000b0-0001-4001-8001-000000000001"
	routeDomainTargetTag   = "r77c-domain-target"
	routeDomainImplicitTag = "r77c-next"
	routeDomainMarkerA     = "EXIT-RG-A"
	routeDomainMarkerB     = "EXIT-RG-B"
	routeDomainMarkerC     = "EXIT-RG-C"
	routeDomainMarkerDir   = "DIRECT-ECHO"
)

type routeDomainScenario struct {
	name    string
	kind    string // final|manual-bob|manual-client|implicit-default|patch|batch
	holder  string // old|api
	apiKind string // create|patch|batch
}

func routeDomainScenarios() []routeDomainScenario {
	kinds := []string{"final", "manual-bob", "manual-client", "implicit-default", "patch", "batch"}
	scenarios := make([]routeDomainScenario, 0, len(kinds)*2)
	for _, kind := range kinds {
		apiKind := "create"
		if kind == "patch" {
			apiKind = "patch"
		} else if kind == "batch" {
			apiKind = "batch"
		}
		for _, holder := range []string{"old", "api"} {
			scenarios = append(scenarios, routeDomainScenario{
				name:    kind + "-" + holder + "-first",
				kind:    kind,
				holder:  holder,
				apiKind: apiKind,
			})
		}
	}
	return scenarios
}

type routeDomainEnv struct {
	*routeOutboundEnv
	targetTag        string
	targetID         uint
	clientName       string
	clientUUID       string
	preClientID      uint
	oldConfigPayload json.RawMessage
	implicit         bool
}

type routeDomainOutcome struct {
	side  string
	err   error
	ce    *ClientResourceError
	write *ClientWriteResult
	batch *ClientBatchResult
}

func (o routeDomainOutcome) success() bool {
	return o.err == nil && o.ce == nil && (o.side == "old" || o.write != nil || o.batch != nil)
}

func (o routeDomainOutcome) detail() string {
	parts := []string{"side=" + o.side, fmt.Sprintf("success=%v", o.success())}
	if o.err != nil {
		parts = append(parts, fmt.Sprintf("err=%q", o.err.Error()))
	}
	if o.ce != nil {
		parts = append(parts, fmt.Sprintf("api_code=%s field=%s msg=%q", o.ce.Code, o.ce.Field, o.ce.Message))
	}
	if o.write != nil {
		parts = append(parts, fmt.Sprintf("write_apply=%s/%s", o.write.Apply.State, o.write.Apply.Version))
	}
	if o.batch != nil {
		parts = append(parts, fmt.Sprintf("batch_matched=%d batch_changed=%d batch_apply=%s/%s", o.batch.Matched, o.batch.Changed, o.batch.Apply.State, o.batch.Apply.Version))
	}
	return strings.Join(parts, " ")
}

func routeDomainConfigPayload(t *testing.T, mutate func(route map[string]any)) json.RawMessage {
	t.Helper()
	raw, err := (&SettingService{}).GetConfig()
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode stored config: %v", err)
	}
	route, ok := cfg["route"].(map[string]any)
	if !ok {
		route = map[string]any{}
		cfg["route"] = route
	}
	mutate(route)
	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func routeDomainPayloadFinal(t *testing.T, tag string) json.RawMessage {
	return routeDomainConfigPayload(t, func(route map[string]any) { route["final"] = tag })
}

func routeDomainPayloadUnsetFinal(t *testing.T) json.RawMessage {
	return routeDomainConfigPayload(t, func(route map[string]any) { delete(route, "final") })
}

func routeDomainPayloadManualRule(t *testing.T, user, outbound string) json.RawMessage {
	return routeDomainConfigPayload(t, func(route map[string]any) {
		rules, _ := route["rules"].([]any)
		rules = append(rules, map[string]any{"auth_user": []string{user}, "action": "route", "outbound": outbound})
		route["rules"] = rules
	})
}

func routeDomainStopMaintenance(t *testing.T, env *routeOutboundEnv) {
	t.Helper()
	if err := env.cfg.SetMaintenance(true); err != nil {
		t.Fatalf("enter maintenance: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running under maintenance")
	}
}

func routeDomainSetup(t *testing.T, sc routeDomainScenario) *routeDomainEnv {
	t.Helper()
	if sc.kind == "implicit-default" {
		return routeDomainSetupImplicit(t)
	}
	env := outboundLockSetupPG(t)
	prevLU := atomic.SwapInt64(&LastUpdate, 123)
	t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
	targetID := routeOutboundCreateManual(t, env, routeDomainTargetTag, env.exitCPort, "rg-user-c", "rg-pass-c", true)
	clientUUID := routeDomainClientUUID
	if sc.apiKind == "batch" {
		clientUUID = routeDomainBatchUUID
	}
	var preClientID uint
	if sc.apiKind == "patch" {
		created, ce := (&ClientResourceService{}).CreateClient(
			v77VLESSClientBody(t, routeDomainClientName, clientUUID, env.inbound.Id, nil), "admin")
		if ce != nil || created == nil {
			t.Fatalf("pre-create unbound patch client: res=%v ce=%+v", created, ce)
		}
		preClientID = created.ID
	}
	routeDomainStopMaintenance(t, env)
	var oldPayload json.RawMessage
	switch sc.kind {
	case "final", "patch", "batch":
		oldPayload = routeDomainPayloadFinal(t, routeDomainTargetTag)
	case "manual-bob":
		oldPayload = routeDomainPayloadManualRule(t, "rg-bob", routeDomainTargetTag)
	case "manual-client":
		oldPayload = routeDomainPayloadManualRule(t, routeDomainClientName, "direct")
	default:
		t.Fatalf("unknown scenario kind %q", sc.kind)
	}
	return &routeDomainEnv{
		routeOutboundEnv: env,
		targetTag:        routeDomainTargetTag,
		targetID:         targetID,
		clientName:       routeDomainClientName,
		clientUUID:       clientUUID,
		preClientID:      preClientID,
		oldConfigPayload: oldPayload,
	}
}

func routeDomainSetupImplicit(t *testing.T) *routeDomainEnv {
	t.Helper()
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	db, inbound, inboundPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
	prevLU := atomic.SwapInt64(&LastUpdate, 123)
	t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
	cfg := &ConfigService{}
	if err := cfg.SetMaintenance(true); err != nil {
		t.Fatalf("enter maintenance: %v", err)
	}
	if corePtr.IsRunning() {
		t.Fatal("core still running under maintenance")
	}
	if _, err := cfg.Save("config", "edit", routeDomainPayloadUnsetFinal(t), "", "admin", "panel.example"); err != nil {
		t.Fatalf("set route.final unset: %v", err)
	}
	exitAPort, hitsA := routeOutboundStartExit(t, routeDomainMarkerA, "rg-user-a", "rg-pass-a")
	exitBPort, hitsB := routeOutboundStartExit(t, routeDomainMarkerB, "rg-user-b", "rg-pass-b")
	exitCPort, hitsC := routeOutboundStartExit(t, routeDomainMarkerC, "rg-user-c", "rg-pass-c")
	echoPort := iv2StartEcho(t)
	env := &routeOutboundEnv{
		routeGuardEnv: &routeGuardEnv{
			db: db, inbound: inbound, inboundPort: inboundPort, echoPort: echoPort,
			exitAPort: exitAPort, exitBPort: exitBPort, hitsA: hitsA, hitsB: hitsB, cfg: cfg,
		},
		exitCPort: exitCPort, hitsC: hitsC,
	}
	nextID := routeOutboundCreateManual(t, env, routeDomainImplicitTag, exitCPort, "rg-user-c", "rg-pass-c", true)
	ordinaryAOut := routeOutboundCreateManual(t, env, "r77c-ordinary-a", exitAPort, "rg-user-a", "rg-pass-a", true)
	ordinaryBOut := routeOutboundCreateManual(t, env, "r77c-ordinary-b", exitBPort, "rg-user-b", "rg-pass-b", true)
	bob := saveVLESSClientNew(t, "rg-bob", routeDomainBobUUID, []uint{inbound.Id})
	ordARes, ce := (&ClientResourceService{}).CreateClient(
		v77VLESSClientBody(t, "ordinary-a", routeDomainOrdAUUID, inbound.Id, &ordinaryAOut), "admin")
	if ce != nil || ordARes == nil {
		t.Fatalf("create ordinary-a client: res=%v ce=%+v", ordARes, ce)
	}
	ordBRes, ce := (&ClientResourceService{}).CreateClient(
		v77VLESSClientBody(t, "ordinary-b", routeDomainOrdB, inbound.Id, &ordinaryBOut), "admin")
	if ce != nil || ordBRes == nil {
		t.Fatalf("create ordinary-b client: res=%v ce=%+v", ordBRes, ce)
	}
	var ordinaryA, ordinaryB model.Client
	if err := db.First(&ordinaryA, ordARes.ID).Error; err != nil {
		t.Fatalf("load ordinary-a: %v", err)
	}
	if err := db.First(&ordinaryB, ordBRes.ID).Error; err != nil {
		t.Fatalf("load ordinary-b: %v", err)
	}
	env.clientA = ordinaryA
	env.clientB = ordinaryB
	env.bob = bob
	env.bobEchoPort = echoPort
	return &routeDomainEnv{
		routeOutboundEnv: env,
		targetTag:        routeDomainImplicitTag,
		targetID:         nextID,
		clientName:       routeDomainClientName,
		clientUUID:       routeDomainClientUUID,
		implicit:         true,
	}
}

func routeDomainOldOp(env *routeDomainEnv) func() routeDomainOutcome {
	if env.implicit {
		payload, _ := json.Marshal("direct")
		return func() routeDomainOutcome {
			_, err := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
			return routeDomainOutcome{side: "old", err: err}
		}
	}
	payload := env.oldConfigPayload
	return func() routeDomainOutcome {
		_, err := env.cfg.Save("config", "edit", payload, "", "admin", "panel.example")
		return routeDomainOutcome{side: "old", err: err}
	}
}

func routeDomainBatchBody(t *testing.T, env *routeDomainEnv) json.RawMessage {
	t.Helper()
	item := map[string]any{
		"name": routeDomainClientName, "enable": true, "uuid": env.clientUUID,
		"config":   map[string]any{"vless": map[string]any{"name": routeDomainClientName, "uuid": env.clientUUID, "flow": ""}},
		"inbounds": []uint{env.inbound.Id}, "outboundId": env.targetID,
	}
	raw, err := json.Marshal(map[string]any{"action": "create", "params": map[string]any{"items": []any{item}}})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func routeDomainAPIOp(t *testing.T, env *routeDomainEnv, sc routeDomainScenario) func() routeDomainOutcome {
	switch sc.apiKind {
	case "patch":
		body := json.RawMessage(fmt.Sprintf(`{"outboundId":%d}`, env.targetID))
		return func() routeDomainOutcome {
			res, ce := (&ClientResourceService{}).PatchClient(env.preClientID, body, "admin")
			return routeDomainOutcome{side: "api", write: res, ce: ce}
		}
	case "batch":
		body := routeDomainBatchBody(t, env)
		return func() routeDomainOutcome {
			res, ce := (&ClientResourceService{}).ClientBatch(body, "admin", routeDomainBatchKey)
			return routeDomainOutcome{side: "api", batch: res, ce: ce}
		}
	default:
		body := v77VLESSClientBody(t, routeDomainClientName, env.clientUUID, env.inbound.Id, &env.targetID)
		return func() routeDomainOutcome {
			res, ce := (&ClientResourceService{}).CreateClient(body, "admin")
			return routeDomainOutcome{side: "api", write: res, ce: ce}
		}
	}
}

type routeDomainPause struct {
	entered <-chan int
	release func()
	remove  func()
	sqlText func() string
}

// routeDomainPauseAfter pauses the first real production write callback after
// the SQL statement has executed (and after the fixed code has acquired its
// route-domain advisory lock), so the holder has a real XID and held lock.
func routeDomainPauseAfter(t *testing.T, db *gorm.DB, kind, table, label string) *routeDomainPause {
	t.Helper()
	entered := make(chan int, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	var mu sync.Mutex
	sqlText := ""
	name := fmt.Sprintf("test:v05-route-domain:%s:%s:%s:%d", label, kind, table, time.Now().UnixNano())
	var matched sync.Once
	cb := func(tx *gorm.DB) {
		if tx == nil || tx.Statement == nil {
			return
		}
		tbl := tx.Statement.Table
		if tbl == "" && tx.Statement.Schema != nil {
			tbl = tx.Statement.Schema.Table
		}
		if tbl != table {
			return
		}
		first := false
		matched.Do(func() { first = true })
		if !first {
			return
		}
		mu.Lock()
		sqlText = tx.Statement.SQL.String()
		mu.Unlock()
		pid := -1
		var got int
		sess := tx.Session(&gorm.Session{NewDB: true})
		if err := sess.Raw("SELECT pg_backend_pid()").Scan(&got).Error; err == nil {
			pid = got
		}
		select {
		case entered <- pid:
		default:
		}
		<-releaseCh
	}
	var regErr error
	switch kind {
	case "update":
		regErr = db.Callback().Update().After("gorm:update").Register(name, cb)
	case "create":
		regErr = db.Callback().Create().After("gorm:create").Register(name, cb)
	case "delete":
		regErr = db.Callback().Delete().After("gorm:delete").Register(name, cb)
	default:
		t.Fatalf("unknown pause callback kind %q", kind)
	}
	if regErr != nil {
		t.Fatalf("register %s/%s pause callback: %v", kind, table, regErr)
	}
	var removeOnce sync.Once
	remove := func() {
		removeOnce.Do(func() {
			switch kind {
			case "update":
				_ = db.Callback().Update().Remove(name)
			case "create":
				_ = db.Callback().Create().Remove(name)
			case "delete":
				_ = db.Callback().Delete().Remove(name)
			}
		})
	}
	t.Cleanup(func() {
		release()
		remove()
	})
	return &routeDomainPause{
		entered: entered, release: release, remove: remove,
		sqlText: func() string {
			mu.Lock()
			defer mu.Unlock()
			return sqlText
		},
	}
}

func routeDomainWaitPause(t *testing.T, p *routeDomainPause, label string) int {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case pid := <-p.entered:
		if pid <= 0 {
			t.Fatalf("%s: pause did not observe backend pid", label)
		}
		t.Logf("ROUTE_DOMAIN_PAUSE=%s holder_pid=%d holder_sql=%q", label, pid, strings.TrimSpace(p.sqlText()))
		return pid
	case <-timer.C:
		t.Fatalf("%s: timed out waiting for holder write pause", label)
		return 0
	}
}

func routeDomainStartOp(wg *sync.WaitGroup, fn func() routeDomainOutcome) <-chan routeDomainOutcome {
	ch := make(chan routeDomainOutcome, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- fn()
	}()
	return ch
}

func routeDomainHolderActivity(t *testing.T, pid int, label string) {
	t.Helper()
	var state, xid, xmin, waitType, waitEvt, blockers string
	err := database.GetDB().Raw(`SELECT coalesce(state,''), coalesce(backend_xid::text,''), coalesce(backend_xmin::text,''), coalesce(wait_event_type,''), coalesce(wait_event,''), array_to_string(pg_blocking_pids(pid), ',') FROM pg_stat_activity WHERE pid = ?`, pid).
		Row().Scan(&state, &xid, &xmin, &waitType, &waitEvt, &blockers)
	if err != nil {
		t.Fatalf("%s: read holder pg_stat_activity pid %d: %v", label, pid, err)
	}
	t.Logf("ROUTE_DOMAIN_HOLDER_ACTIVITY case=%s pid=%d state=%q backend_xid=%q backend_xmin=%q wait=%s/%s blockers=[%s]", label, pid, state, xid, xmin, waitType, waitEvt, blockers)
}

type routeDomainWaitEvidence struct {
	HolderPID      int
	HolderState    string
	HolderWaitType string
	HolderWaitEvt  string
	HolderXID      string
	HolderXmin     string
	HolderBlockers string
	HolderMode     string
	HolderClassID  int64
	HolderObjID    int64
	HolderObjSub   int
	HolderDBOID    int64

	WaiterRows     int
	WaiterPID      int
	WaiterState    string
	WaiterWaitType string
	WaiterWaitEvt  string
	WaiterXID      string
	WaiterXmin     string
	WaiterQuery    string
	WaiterBlockers string
	WaiterMode     string
	WaiterClassID  int64
	WaiterObjID    int64
	WaiterObjSub   int
	WaiterDBOID    int64
}

func routeDomainObserveWait(holderPID int) (*routeDomainWaitEvidence, error) {
	db := database.GetDB()
	rows, err := db.Raw(`SELECT a.pid, coalesce(a.state,''), coalesce(a.wait_event_type,''), coalesce(a.wait_event,''),
		coalesce(a.backend_xid::text,''), coalesce(a.backend_xmin::text,''), a.query,
		array_to_string(pg_blocking_pids(a.pid), ','), l.mode,
		l.classid::bigint, l.objid::bigint, l.objsubid, l.database::bigint
		FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND NOT l.granted
		  AND a.wait_event_type = 'Lock' AND a.wait_event = 'advisory'
		  AND l.classid::bigint = ? AND l.objid::bigint = ? AND l.objsubid = 2
		  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
		ORDER BY a.pid, l.mode`, routeDomainLockNamespace, routeDomainLockKey).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var waiters []routeDomainWaitEvidence
	for rows.Next() {
		var w routeDomainWaitEvidence
		if err := rows.Scan(&w.WaiterPID, &w.WaiterState, &w.WaiterWaitType, &w.WaiterWaitEvt,
			&w.WaiterXID, &w.WaiterXmin, &w.WaiterQuery, &w.WaiterBlockers, &w.WaiterMode,
			&w.WaiterClassID, &w.WaiterObjID, &w.WaiterObjSub, &w.WaiterDBOID); err != nil {
			return nil, err
		}
		waiters = append(waiters, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(waiters) == 0 {
		return nil, nil
	}
	ev := waiters[0]
	ev.WaiterRows = len(waiters)
	ev.HolderPID = holderPID
	err = db.Raw(`SELECT coalesce(a.state,''), coalesce(a.wait_event_type,''), coalesce(a.wait_event,''),
		coalesce(a.backend_xid::text,''), coalesce(a.backend_xmin::text,''),
		array_to_string(pg_blocking_pids(a.pid), ','), l.mode,
		l.classid::bigint, l.objid::bigint, l.objsubid, l.database::bigint
		FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.pid = ? AND l.locktype = 'advisory' AND l.granted
		  AND l.classid::bigint = ? AND l.objid::bigint = ? AND l.objsubid = 2
		  AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
		LIMIT 1`, holderPID, routeDomainLockNamespace, routeDomainLockKey).
		Row().Scan(&ev.HolderState, &ev.HolderWaitType, &ev.HolderWaitEvt, &ev.HolderXID, &ev.HolderXmin,
		&ev.HolderBlockers, &ev.HolderMode, &ev.HolderClassID, &ev.HolderObjID, &ev.HolderObjSub, &ev.HolderDBOID)
	if err != nil {
		return nil, fmt.Errorf("waiter pid %d exists on route lock without readable holder pid %d lock: %w", ev.WaiterPID, holderPID, err)
	}
	return &ev, nil
}

func routeDomainValidateWaitProof(sc routeDomainScenario, pausedPID int, ev *routeDomainWaitEvidence) []string {
	var errs []string
	expectedHolderMode := "ExclusiveLock"
	expectedWaiterMode := "ShareLock"
	expectedWaiterSQL := "pg_advisory_xact_lock_shared"
	if sc.holder == "api" {
		expectedHolderMode = "ShareLock"
		expectedWaiterMode = "ExclusiveLock"
		expectedWaiterSQL = "pg_advisory_xact_lock"
	}
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Sprintf(format, args...))
		}
	}
	check(ev.HolderPID == pausedPID, "holder pid=%d want paused pid=%d", ev.HolderPID, pausedPID)
	check(ev.HolderState == "idle in transaction", "holder state=%q want idle in transaction", ev.HolderState)
	check(ev.HolderXID != "", "holder backend_xid empty, want real write-assigned xid")
	check(ev.HolderBlockers == "", "holder blockers=[%s], want none", ev.HolderBlockers)
	check(ev.HolderMode == expectedHolderMode, "holder lock mode=%q want %q", ev.HolderMode, expectedHolderMode)
	check(ev.HolderClassID == routeDomainLockNamespace && ev.HolderObjID == routeDomainLockKey && ev.HolderObjSub == 2,
		"holder lock key=(%d,%d,sub=%d) want (%d,%d,sub=2)", ev.HolderClassID, ev.HolderObjID, ev.HolderObjSub, routeDomainLockNamespace, routeDomainLockKey)
	check(ev.HolderDBOID > 0, "holder lock database oid=%d want current database oid", ev.HolderDBOID)
	check(ev.WaiterRows == 1, "route lock waiter rows=%d want exactly one", ev.WaiterRows)
	check(ev.WaiterPID > 0 && ev.WaiterPID != pausedPID, "waiter pid=%d must differ from holder pid=%d", ev.WaiterPID, pausedPID)
	wantBlockers := strconv.Itoa(pausedPID)
	check(ev.WaiterBlockers == wantBlockers, "waiter blockers=[%s] want single holder pid [%s]", ev.WaiterBlockers, wantBlockers)
	check(ev.WaiterWaitType == "Lock", "waiter wait_event_type=%q want Lock", ev.WaiterWaitType)
	check(ev.WaiterWaitEvt == "advisory", "waiter wait_event=%q want advisory", ev.WaiterWaitEvt)
	check(ev.WaiterMode == expectedWaiterMode, "waiter requested lock mode=%q want %q", ev.WaiterMode, expectedWaiterMode)
	check(strings.Contains(ev.WaiterQuery, expectedWaiterSQL), "waiter SQL %q missing expected lock call %q", ev.WaiterQuery, expectedWaiterSQL)
	if expectedWaiterSQL == "pg_advisory_xact_lock" {
		check(!strings.Contains(ev.WaiterQuery, "pg_advisory_xact_lock_shared"), "exclusive waiter SQL %q unexpectedly calls shared lock", ev.WaiterQuery)
	}
	check(ev.WaiterClassID == routeDomainLockNamespace && ev.WaiterObjID == routeDomainLockKey && ev.WaiterObjSub == 2,
		"waiter lock key=(%d,%d,sub=%d) want (%d,%d,sub=2)", ev.WaiterClassID, ev.WaiterObjID, ev.WaiterObjSub, routeDomainLockNamespace, routeDomainLockKey)
	check(ev.WaiterDBOID == ev.HolderDBOID, "waiter lock database oid=%d want holder database oid=%d", ev.WaiterDBOID, ev.HolderDBOID)
	return errs
}

func routeDomainRace(t *testing.T, env *routeDomainEnv, sc routeDomainScenario, pause *routeDomainPause) (
	oldOut, apiOut routeDomainOutcome, peerWhilePaused bool, waitEv *routeDomainWaitEvidence, raceErrs []string,
) {
	t.Helper()
	oldOp := routeDomainOldOp(env)
	apiOp := routeDomainAPIOp(t, env, sc)
	holderOp, peerOp := oldOp, apiOp
	if sc.holder == "api" {
		holderOp, peerOp = apiOp, oldOp
	}
	var wg sync.WaitGroup
	wg.Add(1)
	allDone := make(chan struct{})
	go func() { wg.Wait(); close(allDone) }()
	var launchOnce sync.Once
	releaseLaunch := func() { launchOnce.Do(func() { wg.Done() }) }
	cleanup := newOutboundLockCleanup(sc.name, allDone)
	defer cleanup.finish(t)
	defer releaseLaunch()
	cleanup.release(pause.release)

	holderCh := routeDomainStartOp(&wg, holderOp)
	holderPID := routeDomainWaitPause(t, pause, sc.name)
	routeDomainHolderActivity(t, holderPID, sc.name)
	peerCh := routeDomainStartOp(&wg, peerOp)
	releaseLaunch()

	var peer *routeDomainOutcome
	deadline := time.Now().Add(12 * time.Second)
	for {
		select {
		case out := <-peerCh:
			peerWhilePaused = true
			peer = &out
			t.Logf("ROUTE_DOMAIN_PEER_COMPLETED_WHILE_HOLDER_PAUSED=true case=%s outcome={%s}", sc.name, out.detail())
			goto collect
		default:
		}
		ev, err := routeDomainObserveWait(holderPID)
		if err != nil {
			raceErrs = append(raceErrs, fmt.Sprintf("observe advisory wait: %v", err))
			break
		}
		if ev != nil {
			waitEv = ev
			t.Logf("ROUTE_DOMAIN_WAITER case=%s waiter_pid=%d wait=%s/%s blockers=[%s] waiter_xid=%q waiter_xmin=%q mode=%s query=%q key=(%d,%d,sub=%d,db=%d) holder_pid=%d holder_mode=%s holder_state=%q holder_xid=%q holder_xmin=%q holder_key=(%d,%d,sub=%d,db=%d)",
				sc.name, ev.WaiterPID, ev.WaiterWaitType, ev.WaiterWaitEvt, ev.WaiterBlockers, ev.WaiterXID, ev.WaiterXmin, ev.WaiterMode, strings.TrimSpace(ev.WaiterQuery),
				ev.WaiterClassID, ev.WaiterObjID, ev.WaiterObjSub, ev.WaiterDBOID,
				ev.HolderPID, ev.HolderMode, ev.HolderState, ev.HolderXID, ev.HolderXmin,
				ev.HolderClassID, ev.HolderObjID, ev.HolderObjSub, ev.HolderDBOID)
			break
		}
		if time.Now().After(deadline) {
			raceErrs = append(raceErrs, fmt.Sprintf("peer neither completed nor waited on PG route lock (%d,%d) while holder pid=%d paused for 12s", routeDomainLockNamespace, routeDomainLockKey, holderPID))
			break
		}
		runtime.Gosched()
	}
collect:
	pause.release()
	holderOut := outboundLockWaitResult(t, holderCh, sc.name+" holder completion")
	if peer == nil {
		peerOut := outboundLockWaitResult(t, peerCh, sc.name+" peer completion")
		peer = &peerOut
	}
	v77WaitClosed(t, allDone, sc.name+" paired operations")
	pause.remove()
	if sc.holder == "old" {
		return holderOut, *peer, peerWhilePaused, waitEv, raceErrs
	}
	return *peer, holderOut, peerWhilePaused, waitEv, raceErrs
}

type routeDomainProbe struct {
	name string
	exit string
	err  error
}

func routeDomainLoadClientByName(t *testing.T, db *gorm.DB, name string) (model.Client, bool) {
	t.Helper()
	var client model.Client
	err := db.Where("name = ?", name).Limit(1).Find(&client).Error
	if err != nil {
		t.Fatalf("load client %q: %v", name, err)
	}
	return client, client.Id != 0
}

func routeDomainBindingCountToTarget(t *testing.T, db *gorm.DB, targetID uint) int64 {
	t.Helper()
	var n int64
	if err := db.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", targetID).Count(&n).Error; err != nil {
		t.Fatalf("count bindings to outbound %d: %v", targetID, err)
	}
	return n
}

func routeDomainStoredRoute(t *testing.T, db *gorm.DB) (string, []json.RawMessage) {
	t.Helper()
	var row model.Setting
	if err := db.Where("key = ?", "config").Limit(1).Find(&row).Error; err != nil {
		t.Fatalf("read stored config row: %v", err)
	}
	if strings.TrimSpace(row.Value) == "" {
		return "", nil
	}
	var cfg struct {
		Route struct {
			Final string            `json:"final"`
			Rules []json.RawMessage `json:"rules"`
		} `json:"route"`
	}
	if err := json.Unmarshal([]byte(row.Value), &cfg); err != nil {
		t.Fatalf("decode stored config: %v", err)
	}
	return strings.TrimSpace(cfg.Route.Final), cfg.Route.Rules
}

func routeDomainRuleExists(rules []json.RawMessage, action, outbound, user string) bool {
	for _, raw := range rules {
		a, tag, ok := database.RouteRuleSummary(raw)
		if !ok {
			continue
		}
		if action != "" && a != action {
			continue
		}
		if outbound != "" && tag != outbound {
			continue
		}
		if user != "" {
			found := false
			for _, u := range database.RouteRuleAuthUsers(raw) {
				if u == user {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		return true
	}
	return false
}

func routeDomainStartCore(t *testing.T, env *routeOutboundEnv) error {
	t.Helper()
	if err := env.cfg.SettingService.SetMaintenance(false); err != nil {
		return err
	}
	if err := env.cfg.StartCore(); err != nil {
		return err
	}
	if corePtr == nil || !corePtr.IsRunning() {
		return fmt.Errorf("core not running after StartCore")
	}
	t.Logf("ROUTE_DOMAIN_CORE_STARTED=true identities=%v", corePtr.ClientIdentities())
	return nil
}

func routeDomainProbeExit(t *testing.T, env *routeOutboundEnv, name, uuid string) routeDomainProbe {
	t.Helper()
	exit, err := routeOutboundTryMarker(t, env, uuid)
	t.Logf("ROUTE_DOMAIN_PROBE user=%s exit=%q err=%v", name, exit, err)
	return routeDomainProbe{name: name, exit: exit, err: err}
}

func routeDomainExpectedAPIRejection(sc routeDomainScenario) (code, field string, msgParts []string) {
	code = "OUTBOUND_CONFLICT"
	field = "outboundId"
	if sc.apiKind == "batch" {
		field = "items[0].outboundId"
	}
	switch sc.apiKind {
	case "batch":
		switch sc.kind {
		case "manual-bob", "manual-client":
			msgParts = []string{"manual route rule already references"}
		default:
			msgParts = []string{"shared final or implicit default"}
		}
	case "patch":
		msgParts = []string{"shared route.final"}
	default:
		switch sc.kind {
		case "final":
			msgParts = []string{"shared route.final"}
		case "manual-bob":
			msgParts = []string{"manual route rule", "references this outbound"}
		case "manual-client":
			msgParts = []string{"manual route rule", "targets this client"}
		case "implicit-default":
			msgParts = []string{"implicit shared default"}
		default:
			msgParts = []string{"OUTBOUND_CONFLICT"}
		}
	}
	return code, field, msgParts
}

func routeDomainExpectedOldRejection(sc routeDomainScenario, env *routeDomainEnv) []string {
	switch sc.kind {
	case "manual-bob":
		return []string{"manual rule", "exclusively bound outbound"}
	case "manual-client":
		return []string{"manual rule", "targets client", "exclusively bound"}
	case "implicit-default":
		return []string{"implicitly shared default", env.targetTag, env.clientName}
	default:
		return []string{"route.final", "exclusively bound"}
	}
}

func routeDomainContainsAll(err error, parts []string) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, p := range parts {
		if !strings.Contains(lower, strings.ToLower(p)) {
			return false
		}
	}
	return true
}

func routeDomainPersistentKeyEqual(a, b routeGuardSnapshot) bool {
	if a.ClientCount != b.ClientCount || a.BindingCount != b.BindingCount || a.AuditCount != b.AuditCount || a.ApplyVersion != b.ApplyVersion {
		return false
	}
	if !reflect.DeepEqual(a.OutboundTags, b.OutboundTags) || !reflect.DeepEqual(a.Bindings, b.Bindings) {
		return false
	}
	return true
}

func routeDomainAssertScenario(t *testing.T, env *routeDomainEnv, sc routeDomainScenario, before, after routeGuardSnapshot,
	oldOut, apiOut routeDomainOutcome, peerWhilePaused bool, waitEv *routeDomainWaitEvidence, raceErrs []string,
	startErr error, probes []routeDomainProbe, post routeGuardSnapshot) {

	t.Helper()
	oldWon := sc.holder == "old"
	oldSuccess := oldOut.success()
	apiSuccess := apiOut.success()
	bothSuccess := oldSuccess && apiSuccess

	// Baseline diagnostics must fail on the business race (dual commit and
	// broken invariants), not on a missing observer helper. lock waits are
	// asserted only when the peer actually waited, i.e. on serialized runs.
	if peerWhilePaused {
		t.Logf("ROUTE_DOMAIN_WAIT=peer_completed_while_holder_paused case=%s (no wait-proof assertion; business assertions must fail if both committed)", sc.name)
	} else {
		if waitEv == nil {
			if len(raceErrs) == 0 {
				raceErrs = append(raceErrs, "peer did not complete while holder paused and no advisory wait evidence was collected")
			}
		} else {
			proofErrs := routeDomainValidateWaitProof(sc, waitEv.HolderPID, waitEv)
			if len(proofErrs) == 0 {
				t.Logf("ROUTE_DOMAIN_ADVISORY_WAIT_PROOF=PASS case=%s holder_pid=%d waiter_pid=%d holder_mode=%s waiter_mode=%s holder_xid=%q waiter_xid=%q waiter_xmin=%q blockers=[%s] key=(%d,%d,sub=%d,db=%d) waiter_sql=%q",
					sc.name, waitEv.HolderPID, waitEv.WaiterPID, waitEv.HolderMode, waitEv.WaiterMode, waitEv.HolderXID, waitEv.WaiterXID, waitEv.WaiterXmin,
					waitEv.WaiterBlockers, waitEv.WaiterClassID, waitEv.WaiterObjID, waitEv.WaiterObjSub, waitEv.WaiterDBOID, strings.TrimSpace(waitEv.WaiterQuery))
			}
			for _, pe := range proofErrs {
				raceErrs = append(raceErrs, "wait proof: "+pe)
			}
		}
		for _, re := range raceErrs {
			t.Errorf("case=%s advisory lock observation: %s", sc.name, re)
		}
	}

	if bothSuccess {
		t.Errorf("case=%s DUAL COMMIT: real old Save and real API both succeeded; old={%s} api={%s}", sc.name, oldOut.detail(), apiOut.detail())
	}
	if oldSuccess != oldWon {
		t.Errorf("case=%s old Save success=%v want %v; outcome={%s}", sc.name, oldSuccess, oldWon, oldOut.detail())
	}
	if apiSuccess != !oldWon {
		t.Errorf("case=%s API success=%v want %v; outcome={%s}", sc.name, apiSuccess, !oldWon, apiOut.detail())
	}
	if oldWon {
		if !apiSuccess {
			if apiOut.ce == nil {
				t.Errorf("case=%s expected API business rejection, got ce=nil err=%v", sc.name, apiOut.err)
			} else {
				wantCode, wantField, wantMsg := routeDomainExpectedAPIRejection(sc)
				if apiOut.ce.Code != wantCode || apiOut.ce.Field != wantField || !routeDomainContainsAll(fmt.Errorf("%s", apiOut.ce.Message), wantMsg) {
					t.Errorf("case=%s API rejection got code=%q field=%q msg=%q; want code=%q field=%q msg parts=%v", sc.name, apiOut.ce.Code, apiOut.ce.Field, apiOut.ce.Message, wantCode, wantField, wantMsg)
				}
			}
		}
	} else {
		if !oldSuccess {
			// Expected rejection of the legacy Save branch.
			want := routeDomainExpectedOldRejection(sc, env)
			if oldOut.err == nil || !routeDomainContainsAll(oldOut.err, want) {
				t.Errorf("case=%s old Save rejection err=%v; want parts=%v", sc.name, oldOut.err, want)
			}
		}
		if apiSuccess && apiOut.write != nil && apiOut.write.Apply.State != "pending" {
			t.Errorf("case=%s API write apply=%+v want pending under maintenance", sc.name, apiOut.write.Apply)
		}
		if apiSuccess && apiOut.batch != nil && apiOut.batch.Apply.State != "pending" {
			t.Errorf("case=%s API batch apply=%+v want pending under maintenance", sc.name, apiOut.batch.Apply)
		}
	}

	// Version, pending, applied, audit watermark.
	if after.ApplyVersion != before.ApplyVersion+1 {
		t.Errorf("case=%s apply_version=%d want %d (single commit watermark)", sc.name, after.ApplyVersion, before.ApplyVersion+1)
	}
	if after.ApplyPending != before.ApplyPending+1 {
		t.Errorf("case=%s pending=%d want %d", sc.name, after.ApplyPending, before.ApplyPending+1)
	}
	if after.ApplyApplied != before.ApplyApplied {
		t.Errorf("case=%s applied=%d changed while core stopped; want %d", sc.name, after.ApplyApplied, before.ApplyApplied)
	}
	if after.AuditCount != before.AuditCount+1 {
		t.Errorf("case=%s audit_count=%d want %d", sc.name, after.AuditCount, before.AuditCount+1)
	}
	var latest model.Changes
	if err := env.db.Order("id DESC").Limit(1).Find(&latest).Error; err != nil {
		t.Fatalf("load latest audit: %v", err)
	}
	wantAuditKey, wantAuditAction := "config", "edit"
	if oldWon && sc.kind == "implicit-default" {
		wantAuditKey, wantAuditAction = "outbounds", "del"
	}
	if !oldWon {
		wantAuditKey = "clients"
		wantAuditAction = "create"
		if sc.apiKind == "patch" {
			wantAuditAction = "patch"
		}
	}
	if latest.Key != wantAuditKey || latest.Action != wantAuditAction {
		t.Errorf("case=%s latest audit key/action=%q/%q want %q/%q", sc.name, latest.Key, latest.Action, wantAuditKey, wantAuditAction)
	}

	// Outbound/config/binding/client state.
	expectedBindingDelta := int64(0)
	if !oldWon {
		expectedBindingDelta = 1
	}
	if after.BindingCount != before.BindingCount+expectedBindingDelta {
		t.Errorf("case=%s binding_count=%d want %d", sc.name, after.BindingCount, before.BindingCount+expectedBindingDelta)
	}
	if got := routeDomainBindingCountToTarget(t, env.db, env.targetID); got != expectedBindingDelta {
		t.Errorf("case=%s target_bindings=%d want %d", sc.name, got, expectedBindingDelta)
	}
	if oldWon && sc.kind == "implicit-default" {
		if v77OutboundTagCount(t, env.db, "direct") != 0 {
			t.Errorf("case=%s old delete first winner left direct outbound", sc.name)
		}
	} else if v77OutboundTagCount(t, env.db, "direct") != 1 {
		t.Errorf("case=%s direct outbound count=%d want 1", sc.name, v77OutboundTagCount(t, env.db, "direct"))
	}
	if v77OutboundTagCount(t, env.db, env.targetTag) != 1 {
		t.Errorf("case=%s target outbound %q missing/duplicated", sc.name, env.targetTag)
	}
	if oldWon && sc.kind == "implicit-default" {
		wantTags := make([]string, 0, len(before.OutboundTags))
		for _, tag := range before.OutboundTags {
			if tag != "direct" {
				wantTags = append(wantTags, tag)
			}
		}
		if !reflect.DeepEqual(after.OutboundTags, wantTags) {
			t.Errorf("case=%s outbound_tags=%v want %v (direct deleted, next kept)", sc.name, after.OutboundTags, wantTags)
		}
	} else if !reflect.DeepEqual(after.OutboundTags, before.OutboundTags) {
		t.Errorf("case=%s outbound_tags=%v want unchanged %v", sc.name, after.OutboundTags, before.OutboundTags)
	}

	final, rules := routeDomainStoredRoute(t, env.db)
	switch sc.kind {
	case "final", "patch", "batch":
		wantFinal := "direct"
		if oldWon {
			wantFinal = env.targetTag
		}
		if final != wantFinal {
			t.Errorf("case=%s stored route.final=%q want %q", sc.name, final, wantFinal)
		}
	case "manual-bob":
		if final != "direct" {
			t.Errorf("case=%s stored route.final=%q want direct", sc.name, final)
		}
		has := routeDomainRuleExists(rules, "route", env.targetTag, "rg-bob")
		if has != oldWon {
			t.Errorf("case=%s stored manual rule rg-bob->%s exists=%v want %v", sc.name, env.targetTag, has, oldWon)
		}
	case "manual-client":
		if final != "direct" {
			t.Errorf("case=%s stored route.final=%q want direct", sc.name, final)
		}
		has := routeDomainRuleExists(rules, "route", "direct", env.clientName)
		if has != oldWon {
			t.Errorf("case=%s stored manual rule %s->direct exists=%v want %v", sc.name, env.clientName, has, oldWon)
		}
	case "implicit-default":
		if final != "" {
			t.Errorf("case=%s stored route.final=%q want unset", sc.name, final)
		}
		if has := routeDomainRuleExists(rules, "route", "direct", env.clientName); has {
			t.Errorf("case=%s unexpected manual rule saved for implicit-default", sc.name)
		}
	}

	client, clientExists := routeDomainLoadClientByName(t, env.db, env.clientName)
	expectedClientDelta := int64(0)
	if !oldWon && sc.apiKind != "patch" {
		expectedClientDelta = 1
	}
	if after.ClientCount != before.ClientCount+expectedClientDelta {
		t.Errorf("case=%s client_count=%d want %d", sc.name, after.ClientCount, before.ClientCount+expectedClientDelta)
	}
	if oldWon {
		if sc.apiKind == "patch" {
			if !clientExists || client.Id != env.preClientID {
				t.Errorf("case=%s old winner patch pre-created client missing/changed id=%d want %d", sc.name, client.Id, env.preClientID)
			}
			if n := outboundLockBindingCount(t, client.Id); n != 0 {
				t.Errorf("case=%s old winner patch client bindings=%d want 0", sc.name, n)
			}
		} else if clientExists {
			t.Errorf("case=%s old winner left rejected API client %q id=%d", sc.name, client.Name, client.Id)
		}
		if sc.apiKind == "batch" {
			var n int64
			if err := env.db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", routeDomainBatchKey).Count(&n).Error; err != nil {
				t.Fatalf("count batch idempotency: %v", err)
			}
			if n != 0 {
				t.Errorf("case=%s old winner left rejected batch idempotency rows=%d want 0", sc.name, n)
			}
		}
		if got := routeDomainBindingCountToTarget(t, env.db, env.targetID); got != 0 {
			t.Errorf("case=%s old winner target exclusive bindings=%d want 0", sc.name, got)
		}
	} else {
		if !clientExists {
			t.Errorf("case=%s API winner client %q missing", sc.name, env.clientName)
		} else {
			if sc.apiKind == "patch" && client.Id != env.preClientID {
				t.Errorf("case=%s API patch client id=%d want pre-created %d", sc.name, client.Id, env.preClientID)
			}
			if n := outboundLockBindingCount(t, client.Id); n != 1 {
				t.Errorf("case=%s API winner client bindings=%d want 1", sc.name, n)
			}
			if got := after.Bindings[client.Id]; got != env.targetID {
				t.Errorf("case=%s API winner binding snapshot client%d->out%d want out%d", sc.name, client.Id, got, env.targetID)
			}
			if got := routeDomainBindingCountToTarget(t, env.db, env.targetID); got != 1 {
				t.Errorf("case=%s API winner target exclusive bindings=%d want 1", sc.name, got)
			}
		}
		if sc.apiKind == "batch" {
			var n int64
			if err := env.db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", routeDomainBatchKey).Count(&n).Error; err != nil {
				t.Fatalf("count batch idempotency: %v", err)
			}
			if n != 1 {
				t.Errorf("case=%s API winner batch idempotency rows=%d want 1", sc.name, n)
			}
		}
	}

	// Verify pending/apply version matches the single winner's apply result.
	if !oldWon && apiSuccess {
		wantVersion := strconv.FormatUint(after.ApplyVersion, 10)
		gotVersion := ""
		if apiOut.write != nil {
			gotVersion = apiOut.write.Apply.Version
		}
		if apiOut.batch != nil {
			gotVersion = apiOut.batch.Apply.Version
		}
		if gotVersion != wantVersion {
			t.Errorf("case=%s API result apply.version=%q want %q", sc.name, gotVersion, wantVersion)
		}
	}

	// Batch idempotent replay must be unchanged and not advance state. Replay
	// is run after StartCore here, so its reconciled apply must match the
	// current applied watermark while surrounding DB state stays identical.
	if !oldWon && sc.apiKind == "batch" && apiSuccess {
		beforeReplay := routeGuardSnapshotNow(t)
		body := routeDomainBatchBody(t, env)
		replay, ce := (&ClientResourceService{}).ClientBatch(body, "admin", routeDomainBatchKey)
		if ce != nil || replay == nil || replay.Matched != 1 || replay.Changed != 1 {
			t.Errorf("case=%s batch idempotent replay failed: res=%v ce=%+v", sc.name, replay, ce)
		} else {
			if got, want := replay.Apply.Version, strconv.FormatUint(after.ApplyVersion, 10); got != want {
				t.Errorf("case=%s batch replay apply.version=%q want %q", sc.name, got, want)
			}
			if startErr == nil && replay.Apply.State != "applied" {
				t.Errorf("case=%s batch replay apply.state=%q want applied after StartCore", sc.name, replay.Apply.State)
			}
		}
		afterReplay := routeGuardSnapshotNow(t)
		if !reflect.DeepEqual(beforeReplay, afterReplay) {
			t.Errorf("case=%s batch replay changed persisted state: before=%+v after=%+v", sc.name, beforeReplay, afterReplay)
		}
	}

	// StartCore + real VLESS probes.
	if startErr != nil {
		t.Errorf("case=%s StartCore failed: %v", sc.name, startErr)
	}
	if !routeDomainPersistentKeyEqual(after, post) {
		t.Errorf("case=%s StartCore changed persistent counts/apply version: before=%+v after=%+v", sc.name, after, post)
	}
	if startErr == nil {
		if post.ApplyPending != 0 || post.ApplyApplied != after.ApplyVersion || post.ApplyVersion != after.ApplyVersion {
			t.Errorf("case=%s post-start apply watermark version=%d pending=%d applied=%d; want version=%d pending=0 applied=%d",
				sc.name, post.ApplyVersion, post.ApplyPending, post.ApplyApplied, after.ApplyVersion, after.ApplyVersion)
		}
	}

	probeMap := map[string]routeDomainProbe{}
	for _, p := range probes {
		probeMap[p.name] = p
	}
	expected := map[string]string{
		"ordinary-a": routeDomainMarkerA,
		"ordinary-b": routeDomainMarkerB,
	}
	switch sc.kind {
	case "final":
		if oldWon {
			expected["bob"] = routeDomainMarkerC
		} else {
			expected["bob"] = routeDomainMarkerDir
			expected["exclusive"] = routeDomainMarkerC
		}
	case "manual-bob":
		if oldWon {
			expected["bob"] = routeDomainMarkerC
		} else {
			expected["bob"] = routeDomainMarkerDir
			expected["exclusive"] = routeDomainMarkerC
		}
	case "manual-client":
		expected["bob"] = routeDomainMarkerDir
		if !oldWon {
			expected["exclusive"] = routeDomainMarkerC
		}
	case "implicit-default":
		if oldWon {
			expected["bob"] = routeDomainMarkerC
		} else {
			expected["bob"] = routeDomainMarkerDir
			expected["exclusive"] = routeDomainMarkerC
		}
	case "patch":
		if oldWon {
			expected["bob"] = routeDomainMarkerC
			expected["exclusive"] = routeDomainMarkerC // pre-created client stays unbound; C is public final
		} else {
			expected["bob"] = routeDomainMarkerDir
			expected["exclusive"] = routeDomainMarkerC
		}
	case "batch":
		if oldWon {
			expected["bob"] = routeDomainMarkerC
		} else {
			expected["bob"] = routeDomainMarkerDir
			expected["exclusive"] = routeDomainMarkerC
		}
	}
	if startErr == nil {
		for name, wantExit := range expected {
			p, ok := probeMap[name]
			if !ok {
				t.Errorf("case=%s missing probe %q", sc.name, name)
				continue
			}
			if p.err != nil || p.exit != wantExit {
				t.Errorf("case=%s probe %s exit=%q err=%v; want exit=%q", sc.name, name, p.exit, p.err, wantExit)
			}
		}
		if oldWon {
			if p, ok := probeMap["exclusive"]; ok && sc.apiKind != "patch" && p.err == nil && p.exit == routeDomainMarkerC {
				t.Logf("case=%s unexpected extra exclusive probe C on old winner (already reported client existence)", sc.name)
			}
		}
	}
}

func routeDomainRunScenario(t *testing.T, sc routeDomainScenario) {
	t.Helper()
	env := routeDomainSetup(t, sc)
	pauseKind, pauseTable := "update", "settings"
	if sc.holder == "api" {
		pauseKind, pauseTable = "create", "clients"
		if sc.apiKind == "patch" {
			pauseTable = "client_egress_bindings"
		}
	} else if sc.kind == "implicit-default" {
		pauseKind, pauseTable = "delete", "outbounds"
	}
	pause := routeDomainPauseAfter(t, env.db, pauseKind, pauseTable, sc.name)
	before := routeGuardSnapshotNow(t)
	if got := routeDomainBindingCountToTarget(t, env.db, env.targetID); got != 0 {
		t.Fatalf("setup target %q already bound (%d)", env.targetTag, got)
	}
	oldOut, apiOut, peerWhilePaused, waitEv, raceErrs := routeDomainRace(t, env, sc, pause)
	after := routeGuardSnapshotNow(t)

	// Collect probes based on actual persisted client existence.
	probeSpecs := []struct{ name, uuid string }{
		{"ordinary-a", env.clientA.UUID},
		{"ordinary-b", env.clientB.UUID},
		{"bob", env.bob.UUID},
	}
	if client, exists := routeDomainLoadClientByName(t, env.db, env.clientName); exists && client.Id != 0 {
		probeSpecs = append(probeSpecs, struct{ name, uuid string }{"exclusive", client.UUID})
	}
	startErr := routeDomainStartCore(t, env.routeOutboundEnv)
	var probes []routeDomainProbe
	if startErr == nil {
		for _, spec := range probeSpecs {
			probes = append(probes, routeDomainProbeExit(t, env.routeOutboundEnv, spec.name, spec.uuid))
		}
	}
	post := routeGuardSnapshotNow(t)
	t.Logf("ROUTE_DOMAIN_SNAPSHOT case=%s before_clients=%d after_clients=%d before_bindings=%d after_bindings=%d before_audit=%d after_audit=%d before_ver=%d after_ver=%d before_pending=%d after_pending=%d after_applied=%d post_pending=%d post_applied=%d old={%s} api={%s}",
		sc.name, before.ClientCount, after.ClientCount, before.BindingCount, after.BindingCount, before.AuditCount, after.AuditCount,
		before.ApplyVersion, after.ApplyVersion, before.ApplyPending, after.ApplyPending, after.ApplyApplied, post.ApplyPending, post.ApplyApplied,
		oldOut.detail(), apiOut.detail())
	routeDomainAssertScenario(t, env, sc, before, after, oldOut, apiOut, peerWhilePaused, waitEv, raceErrs, startErr, probes, post)
}

func TestIntegrationV05RouteDomainLocks(t *testing.T) {
	for _, sc := range routeDomainScenarios() {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			outboundLockIsolate(t, func(t *testing.T) { routeDomainRunScenario(t, sc) })
		})
	}
}

func routeDomainAssertSnapshotUnchanged(t *testing.T, before, after routeGuardSnapshot, label string) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Errorf("%s changed state: before=%+v after=%+v", label, before, after)
	}
}

func TestIntegrationV05RouteDomainSerialConfigAllowsUnbound(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		routeOutboundCreateManual(t, env, routeDomainTargetTag, env.exitCPort, "rg-user-c", "rg-pass-c", true)
		routeDomainStopMaintenance(t, env)
		before := routeGuardSnapshotNow(t)
		if _, err := env.cfg.Save("config", "edit", routeDomainPayloadFinal(t, routeDomainTargetTag), "", "admin", "panel.example"); err != nil {
			t.Fatalf("serial unbound route.final save rejected: %v", err)
		}
		if _, err := env.cfg.Save("config", "edit", routeDomainPayloadFinal(t, "direct"), "", "admin", "panel.example"); err != nil {
			t.Fatalf("serial reset final direct rejected: %v", err)
		}
		if _, err := env.cfg.Save("config", "edit", routeDomainPayloadManualRule(t, "rg-bob", routeDomainTargetTag), "", "admin", "panel.example"); err != nil {
			t.Fatalf("serial unbound manual rule rg-bob rejected: %v", err)
		}
		if _, err := env.cfg.Save("config", "edit", routeDomainPayloadManualRule(t, routeDomainClientName, "direct"), "", "admin", "panel.example"); err != nil {
			t.Fatalf("serial unbound manual rule future client rejected: %v", err)
		}
		after := routeGuardSnapshotNow(t)
		if after.ClientCount != before.ClientCount || after.BindingCount != before.BindingCount || after.AuditCount != before.AuditCount+4 || after.ApplyVersion != before.ApplyVersion+4 {
			t.Errorf("serial unbound saves state mismatch before=%+v after=%+v", before, after)
		}
		if got := routeDomainBindingCountToTarget(t, env.db, routeOutboundRow(t, env.db, routeDomainTargetTag).Id); got != 0 {
			t.Errorf("serial unbound saves target binding=%d want 0", got)
		}
		final, rules := routeDomainStoredRoute(t, env.db)
		if final != "direct" || !routeDomainRuleExists(rules, "route", routeDomainTargetTag, "rg-bob") || !routeDomainRuleExists(rules, "route", "direct", routeDomainClientName) {
			t.Errorf("serial unbound stored config final=%q rules=%v unexpected", final, rules)
		}
		if err := routeDomainStartCore(t, env); err != nil {
			t.Fatalf("serial unbound StartCore: %v", err)
		}
		probes := []routeDomainProbe{
			routeDomainProbeExit(t, env, "ordinary-a", env.clientA.UUID),
			routeDomainProbeExit(t, env, "ordinary-b", env.clientB.UUID),
			routeDomainProbeExit(t, env, "bob", env.bob.UUID),
		}
		for _, p := range probes {
			want := map[string]string{"ordinary-a": routeDomainMarkerA, "ordinary-b": routeDomainMarkerB, "bob": routeDomainMarkerC}[p.name]
			if p.err != nil || p.exit != want {
				t.Errorf("serial unbound probe %s exit=%q err=%v want %q", p.name, p.exit, p.err, want)
			}
		}
	})
}

func TestIntegrationV05RouteDomainSerialAfterBindingRejects(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := outboundLockSetupPG(t)
		prevLU := atomic.SwapInt64(&LastUpdate, 123)
		t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prevLU) })
		targetID := routeOutboundCreateManual(t, env, routeDomainTargetTag, env.exitCPort, "rg-user-c", "rg-pass-c", true)
		routeDomainStopMaintenance(t, env)
		created, ce := (&ClientResourceService{}).CreateClient(
			v77VLESSClientBody(t, routeDomainClientName, routeDomainClientUUID, env.inbound.Id, &targetID), "admin")
		if ce != nil || created == nil {
			t.Fatalf("serial API binding target failed: res=%v ce=%+v", created, ce)
		}
		afterBind := routeGuardSnapshotNow(t)
		cases := []struct {
			name    string
			payload json.RawMessage
			want    []string
		}{
			{"route.final target", routeDomainPayloadFinal(t, routeDomainTargetTag), []string{"route.final", "exclusively bound"}},
			{"manual bob target", routeDomainPayloadManualRule(t, "rg-bob", routeDomainTargetTag), []string{"manual rule", "exclusively bound outbound"}},
			{"manual bound client", routeDomainPayloadManualRule(t, routeDomainClientName, "direct"), []string{"manual rule", "targets client", "exclusively bound"}},
		}
		for _, tc := range cases {
			_, err := env.cfg.Save("config", "edit", tc.payload, "", "admin", "panel.example")
			t.Logf("ROUTE_DOMAIN_SERIAL_REJECT case=%q err=%v", tc.name, err)
			if !routeDomainContainsAll(err, tc.want) {
				t.Errorf("serial reject %q err=%v want parts=%v", tc.name, err, tc.want)
			}
			routeDomainAssertSnapshotUnchanged(t, afterBind, routeGuardSnapshotNow(t), "serial reject "+tc.name)
		}
		if err := routeDomainStartCore(t, env); err != nil {
			t.Fatalf("serial after-binding StartCore: %v", err)
		}
		probes := []routeDomainProbe{
			routeDomainProbeExit(t, env, "exclusive", routeDomainClientUUID),
			routeDomainProbeExit(t, env, "ordinary-a", env.clientA.UUID),
			routeDomainProbeExit(t, env, "ordinary-b", env.clientB.UUID),
			routeDomainProbeExit(t, env, "bob", env.bob.UUID),
		}
		want := map[string]string{"exclusive": routeDomainMarkerC, "ordinary-a": routeDomainMarkerA, "ordinary-b": routeDomainMarkerB, "bob": routeDomainMarkerDir}
		for _, p := range probes {
			if p.err != nil || p.exit != want[p.name] {
				t.Errorf("serial after-binding probe %s exit=%q err=%v want %q", p.name, p.exit, p.err, want[p.name])
			}
		}
	})
}

func TestIntegrationV05RouteDomainSerialImplicitAfterBindRejectsDelete(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := routeDomainSetupImplicit(t)
		created, ce := (&ClientResourceService{}).CreateClient(
			v77VLESSClientBody(t, routeDomainClientName, routeDomainClientUUID, env.inbound.Id, &env.targetID), "admin")
		if ce != nil || created == nil {
			t.Fatalf("serial implicit API bind next failed: res=%v ce=%+v", created, ce)
		}
		payload, _ := json.Marshal("direct")
		_, err := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example")
		want := []string{"implicitly shared default", routeDomainImplicitTag, routeDomainClientName}
		t.Logf("ROUTE_DOMAIN_SERIAL_IMPLICIT_AFTER_BIND err=%v", err)
		if !routeDomainContainsAll(err, want) {
			t.Errorf("serial delete first after next binding err=%v want parts=%v", err, want)
		}
		if v77OutboundTagCount(t, env.db, "direct") != 1 {
			t.Errorf("serial implicit after-bind rejected delete removed direct")
		}
		if err := routeDomainStartCore(t, env.routeOutboundEnv); err != nil {
			t.Fatalf("serial implicit after-bind StartCore: %v", err)
		}
		probes := []routeDomainProbe{
			routeDomainProbeExit(t, env.routeOutboundEnv, "exclusive", routeDomainClientUUID),
			routeDomainProbeExit(t, env.routeOutboundEnv, "ordinary-a", env.clientA.UUID),
			routeDomainProbeExit(t, env.routeOutboundEnv, "ordinary-b", env.clientB.UUID),
			routeDomainProbeExit(t, env.routeOutboundEnv, "bob", env.bob.UUID),
		}
		wantExits := map[string]string{"exclusive": routeDomainMarkerC, "ordinary-a": routeDomainMarkerA, "ordinary-b": routeDomainMarkerB, "bob": routeDomainMarkerDir}
		for _, p := range probes {
			if p.err != nil || p.exit != wantExits[p.name] {
				t.Errorf("serial implicit after-bind probe %s exit=%q err=%v want %q", p.name, p.exit, p.err, wantExits[p.name])
			}
		}
	})
}

func TestIntegrationV05RouteDomainSerialImplicitAfterDeleteRejectsBind(t *testing.T) {
	outboundLockIsolate(t, func(t *testing.T) {
		env := routeDomainSetupImplicit(t)
		payload, _ := json.Marshal("direct")
		if _, err := env.cfg.Save("outbounds", "del", payload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("serial implicit delete first failed: %v", err)
		}
		created, ce := (&ClientResourceService{}).CreateClient(
			v77VLESSClientBody(t, routeDomainClientName, routeDomainClientUUID, env.inbound.Id, &env.targetID), "admin")
		t.Logf("ROUTE_DOMAIN_SERIAL_IMPLICIT_AFTER_DELETE res=%v ce=%+v", created, ce)
		if ce == nil || ce.Code != "OUTBOUND_CONFLICT" || !strings.Contains(ce.Message, "implicit shared default") {
			t.Errorf("serial bind next after delete first got res=%v ce=%+v want OUTBOUND_CONFLICT implicit shared default", created, ce)
		}
		if v77OutboundTagCount(t, env.db, "direct") != 0 {
			t.Errorf("serial implicit delete first did not remove direct")
		}
		if got := routeDomainBindingCountToTarget(t, env.db, env.targetID); got != 0 {
			t.Errorf("serial implicit after-delete rejected bind left target bindings=%d", got)
		}
		if _, exists := routeDomainLoadClientByName(t, env.db, routeDomainClientName); exists {
			t.Errorf("serial implicit after-delete rejected bind left client row")
		}
		if err := routeDomainStartCore(t, env.routeOutboundEnv); err != nil {
			t.Fatalf("serial implicit after-delete StartCore: %v", err)
		}
		probes := []routeDomainProbe{
			routeDomainProbeExit(t, env.routeOutboundEnv, "ordinary-a", env.clientA.UUID),
			routeDomainProbeExit(t, env.routeOutboundEnv, "ordinary-b", env.clientB.UUID),
			routeDomainProbeExit(t, env.routeOutboundEnv, "bob", env.bob.UUID),
		}
		wantExits := map[string]string{"ordinary-a": routeDomainMarkerA, "ordinary-b": routeDomainMarkerB, "bob": routeDomainMarkerC}
		for _, p := range probes {
			if p.err != nil || p.exit != wantExits[p.name] {
				t.Errorf("serial implicit after-delete probe %s exit=%q err=%v want %q", p.name, p.exit, p.err, wantExits[p.name])
			}
		}
	})
}
