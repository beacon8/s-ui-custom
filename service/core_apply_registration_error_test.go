package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const registrationMasqueradeSentinel = "INJECTED_DB_SENTINEL configuration rejected: invalid inbound invalid outbound core apply version conflict password=topsecret SELECT * FROM secrets"

func registrationErrSummary(ce *ClientResourceError) string {
	if ce == nil {
		return "clientError=nil"
	}
	msg := strings.TrimSpace(ce.Message)
	return fmt.Sprintf("clientError{code=%s messageLen=%d fixedDBMessage=%t fixedConfigMessage=%t hasVersionConflict=%t hasSentinel=%t}",
		ce.Code, len(msg),
		msg == "database operation failed; no changes were committed",
		msg == "the resulting configuration is invalid; no changes were committed",
		strings.Contains(strings.ToLower(msg), "version conflict"),
		strings.Contains(msg, "INJECTED_DB_SENTINEL"))
}

func registrationImportErrSummary(ie *ImportError) string {
	if ie == nil {
		return "importError=nil"
	}
	msg := strings.TrimSpace(ie.Message)
	return fmt.Sprintf("importError{code=%s messageLen=%d fixedDefault=%t fixedConfig=%t versionConflict=%t hasSentinel=%t}",
		ie.Code, len(msg),
		msg == "the import could not be registered for core apply",
		msg == "the resulting configuration could not be registered for core apply",
		msg == "core apply version conflict; the import was not committed",
		strings.Contains(msg, "INJECTED_DB_SENTINEL"))
}

func registrationErrorText(err error) string {
	if err == nil {
		return "error=nil"
	}
	msg := strings.TrimSpace(err.Error())
	return fmt.Sprintf("error{len=%d hasInvalidOutbound=%t hasVersionConflict=%t hasSentinel=%t}",
		len(msg), strings.Contains(msg, "invalid outbound"), strings.Contains(msg, "version conflict"), strings.Contains(msg, "INJECTED_DB_SENTINEL"))
}

func registrationMixedClientBody(t *testing.T, name string, inboundID uint) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"name": name, "enable": true, "remark": name,
		"config":   map[string]any{"mixed": map[string]any{"username": name, "password": "pw-reg"}},
		"inbounds": []uint{inboundID},
		"links":    []map[string]string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func registrationSetLastUpdate(t *testing.T) {
	t.Helper()
	prev := atomic.SwapInt64(&LastUpdate, 123)
	t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prev) })
}

func registrationAssertGuardFree(t *testing.T, label string) {
	t.Helper()
	if !lifecycleMu.TryLock() {
		t.Fatalf("%s leaked lifecycleMu", label)
	}
	lifecycleMu.Unlock()
}

func registrationInstallQueryFault(t *testing.T, db *gorm.DB, table string, err error) (remove func(), hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	name := fmt.Sprintf("test:registration_query_fault_%d", time.Now().UnixNano())
	if regErr := db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		gotTable := tx.Statement.Table
		if gotTable == "" && tx.Statement.Schema != nil {
			gotTable = tx.Statement.Schema.Table
		}
		if gotTable != table {
			return
		}
		hits.Add(1)
		_ = tx.AddError(err)
	}); regErr != nil {
		t.Fatalf("register query fault: %v", regErr)
	}
	removed := false
	remove = func() {
		if removed {
			return
		}
		removed = true
		_ = db.Callback().Query().Remove(name)
	}
	t.Cleanup(remove)
	return remove, hits
}

func registrationIsCoreStateSettingValue(raw string) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return false
	}
	if _, ok := obj["version"]; !ok {
		return false
	}
	if _, ok := obj["pending"]; !ok {
		return false
	}
	_, outcomes := obj["outcomes"]
	return outcomes
}

func registrationInstallSettingsStateWriteFault(t *testing.T, db *gorm.DB, createOnly bool, err error) (remove func(), hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	name := fmt.Sprintf("test:registration_state_write_fault_%d", time.Now().UnixNano())
	var regErr error
	if createOnly {
		regErr = db.Callback().Create().After("gorm:create").Register(name, func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			table := tx.Statement.Table
			if table == "" && tx.Statement.Schema != nil {
				table = tx.Statement.Schema.Table
			}
			if table != "settings" {
				return
			}
			setting, ok := tx.Statement.Dest.(*model.Setting)
			if !ok || setting.Key != coreApplyStateKey {
				return
			}
			hits.Add(1)
			_ = tx.AddError(err)
		})
	} else {
		regErr = db.Callback().Update().After("gorm:update").Register(name, func(tx *gorm.DB) {
			if tx.Statement == nil {
				return
			}
			table := tx.Statement.Table
			if table == "" && tx.Statement.Schema != nil {
				table = tx.Statement.Schema.Table
			}
			if table != "settings" {
				return
			}
			isState := false
			if dest, ok := tx.Statement.Dest.(map[string]interface{}); ok {
				if raw, ok := dest["value"].(string); ok && registrationIsCoreStateSettingValue(raw) {
					isState = true
				}
			}
			if !isState {
				return
			}
			hits.Add(1)
			_ = tx.AddError(err)
		})
	}
	if regErr != nil {
		t.Fatalf("register state write fault: %v", regErr)
	}
	removed := false
	remove = func() {
		if removed {
			return
		}
		removed = true
		if createOnly {
			_ = db.Callback().Create().Remove(name)
		} else {
			_ = db.Callback().Update().Remove(name)
		}
	}
	t.Cleanup(remove)
	return remove, hits
}

type registrationSQLRecorder struct {
	mu   sync.Mutex
	last string
}

func (r *registrationSQLRecorder) LogMode(logger.LogLevel) logger.Interface { return r }
func (r *registrationSQLRecorder) Info(_ context.Context, _ string, _ ...interface{}) {
}
func (r *registrationSQLRecorder) Warn(_ context.Context, _ string, _ ...interface{}) {
}
func (r *registrationSQLRecorder) Error(_ context.Context, _ string, _ ...interface{}) {
}
func (r *registrationSQLRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	phase := registrationSQLPhase(sql)
	r.mu.Lock()
	r.last = phase
	r.mu.Unlock()
}
func (r *registrationSQLRecorder) reset() {
	r.mu.Lock()
	r.last = ""
	r.mu.Unlock()
}
func (r *registrationSQLRecorder) lastPhase() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

func registrationCleanToken(tok string) string {
	return strings.Trim(tok, "`\"'[](),;")
}

func registrationSQLPhase(sql string) string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(sql)))
	if len(fields) == 0 {
		return "unknown.empty"
	}
	op := fields[0]
	if op == "select" && len(fields) > 1 && strings.HasPrefix(fields[1], "pg_advisory_") {
		return "lock.advisory"
	}
	switch op {
	case "insert":
		if len(fields) > 2 && fields[1] == "into" {
			return "insert." + registrationCleanToken(fields[2])
		}
	case "update":
		if len(fields) > 1 {
			return "update." + registrationCleanToken(fields[1])
		}
	case "delete":
		if len(fields) > 2 && fields[1] == "from" {
			return "delete." + registrationCleanToken(fields[2])
		}
	case "select":
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "from" {
				return "select." + registrationCleanToken(fields[i+1])
			}
		}
	case "begin", "commit", "rollback", "savepoint", "release":
		return op + ".transaction"
	}
	return op + ".other"
}

func TestCoreApplyRegistrationClientDBErrorClassificationBothBackends(t *testing.T) {
	t.Run("cold-empty-state-masquerade", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			snapBefore := clientApplySnapshot(t, db)
			stateBefore := batchApplyState(t, db)
			luBefore := atomic.LoadInt64(&LastUpdate)
			auditBefore := clientApplyAuditCount(t, db, "create", "")
			port := iv2FreePort(t)
			inbound := &model.Inbound{Type: "mixed", Tag: "reg-cold-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, port))}
			if err := db.Create(inbound).Error; err != nil {
				t.Fatal(err)
			}
			remove, hits := registrationInstallQueryFault(t, db, "settings", errors.New(registrationMasqueradeSentinel))
			res, ce := (&ClientResourceService{}).CreateClient(registrationMixedClientBody(t, "reg-cold-fail", inbound.Id), "admin")
			remove()
			if res != nil || ce == nil || ce.Code != "DB_ERROR" || strings.TrimSpace(ce.Message) != "database operation failed; no changes were committed" || strings.Contains(ce.Message, "INJECTED_DB_SENTINEL") {
				t.Fatalf("cold client DB fault classified wrong: resNil=%t %s", res == nil, registrationErrSummary(ce))
			}
			if hits.Load() == 0 {
				t.Fatal("cold client DB fault callback did not fire")
			}
			clientApplySnapshotEqual(t, snapBefore, clientApplySnapshot(t, db), "cold client DB fault")
			stateAfter := batchApplyState(t, db)
			if stateAfter.Version != stateBefore.Version || stateAfter.Applied != stateBefore.Applied || len(stateAfter.Pending) != len(stateBefore.Pending) || len(stateAfter.Outcomes) != len(stateBefore.Outcomes) {
				t.Fatalf("cold client DB fault changed core state: before=%s after=%s", registrationStateFingerprint(stateBefore), registrationStateFingerprint(stateAfter))
			}
			if atomic.LoadInt64(&LastUpdate) != luBefore || clientApplyAuditCount(t, db, "create", "") != auditBefore {
				t.Fatal("cold client DB fault changed LastUpdate/audit")
			}
			registrationAssertGuardFree(t, "cold client DB fault")
		})
	})

	t.Run("hot-existing-state-masquerade", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db, inbound, _ := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
			svc := &ClientResourceService{}
			base := clientApplyCreateVLESS(t, svc, "reg-hot-base", "d9000001-0001-4001-8001-000000000001", []uint{inbound.Id}, nil)
			baseVersion := clientApplyVersionString(t, base.Apply, "applied")
			clientApplyExpectIdleApplied(t, db, baseVersion)
			boxBefore := corePtr.GetInstance()
			snapBefore := clientApplySnapshot(t, db)
			stateBefore := batchApplyState(t, db)
			luBefore := atomic.LoadInt64(&LastUpdate)
			auditBefore := clientApplyAuditCount(t, db, "create", "")
			remove, hits := registrationInstallQueryFault(t, db, "settings", errors.New(registrationMasqueradeSentinel))
			res, ce := svc.CreateClient(clientApplyVLESSBody(t, "reg-hot-fail", "d9000001-0001-4001-8001-000000000002", []uint{inbound.Id}, nil), "admin")
			remove()
			if res != nil || ce == nil || ce.Code != "DB_ERROR" || strings.TrimSpace(ce.Message) != "database operation failed; no changes were committed" || strings.Contains(ce.Message, "INJECTED_DB_SENTINEL") {
				t.Fatalf("hot client DB fault classified wrong: resNil=%t %s", res == nil, registrationErrSummary(ce))
			}
			if hits.Load() == 0 {
				t.Fatal("hot client DB fault callback did not fire")
			}
			clientApplySnapshotEqual(t, snapBefore, clientApplySnapshot(t, db), "hot client DB fault")
			stateAfter := batchApplyState(t, db)
			if stateAfter.Version != stateBefore.Version || stateAfter.Applied != stateBefore.Applied || len(stateAfter.Pending) != len(stateBefore.Pending) || len(stateAfter.Outcomes) != len(stateBefore.Outcomes) {
				t.Fatalf("hot client DB fault changed core state: before=%s after=%s", registrationStateFingerprint(stateBefore), registrationStateFingerprint(stateAfter))
			}
			if atomic.LoadInt64(&LastUpdate) != luBefore || clientApplyAuditCount(t, db, "create", "") != auditBefore {
				t.Fatal("hot client DB fault changed LastUpdate/audit")
			}
			if corePtr.GetInstance() != boxBefore {
				t.Fatal("hot client DB fault replaced running core Box")
			}
			registrationAssertGuardFree(t, "hot client DB fault")
		})
	})

	t.Run("invalid-config-control", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			port := iv2FreePort(t)
			inbound := &model.Inbound{Type: "mixed", Tag: "reg-bad-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, port))}
			if err := db.Create(inbound).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Inbound{}).Where("id = ?", inbound.Id).Update("type", "not-a-protocol").Error; err != nil {
				t.Fatal(err)
			}
			snapBefore := clientApplySnapshot(t, db)
			stateBefore := batchApplyState(t, db)
			luBefore := atomic.LoadInt64(&LastUpdate)
			res, ce := (&ClientResourceService{}).CreateClient(registrationMixedClientBody(t, "reg-bad-config", inbound.Id), "admin")
			if res != nil || ce == nil || ce.Code != "CONFIG_INVALID" || strings.TrimSpace(ce.Message) != "the resulting configuration is invalid; no changes were committed" {
				t.Fatalf("invalid config control = resNil=%t %s", res == nil, registrationErrSummary(ce))
			}
			clientApplySnapshotEqual(t, snapBefore, clientApplySnapshot(t, db), "invalid config control")
			stateAfter := batchApplyState(t, db)
			if stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != len(stateBefore.Pending) || atomic.LoadInt64(&LastUpdate) != luBefore {
				t.Fatal("invalid config control changed state/LastUpdate")
			}
			registrationAssertGuardFree(t, "invalid config control")
		})
	})
}

func registrationStateFingerprint(state coreApplyState) string {
	return fmt.Sprintf("version=%d applied=%d pending=%d outcomes=%d", state.Version, state.Applied, len(state.Pending), len(state.Outcomes))
}

func TestCoreApplyRegistrationImportDBErrorClassificationBothBackends(t *testing.T) {
	t.Run("cold-create-settings-masquerade", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			prevCore := corePtr
			corePtr = nil
			defer func() { corePtr = prevCore }()
			inbound, db := setupBindingTest(t)
			registrationSetLastUpdate(t)
			req := importTestRequest(inbound.Id, "192.0.2.91:1080:u:p")
			req.Prefix = "REGCOLD"
			before := importSafetySnapshotNow(t, db)
			remove, hits := registrationInstallSettingsStateWriteFault(t, db, true, errors.New(registrationMasqueradeSentinel))
			res, ierr := (&ImportService{}).Import(req, "admin", "reg-import-cold-fault", "panel.example")
			remove()
			if res != nil || ierr == nil || ierr.Code != "DB_ERROR" || strings.TrimSpace(ierr.Message) != "the import could not be registered for core apply" || strings.Contains(ierr.Message, "INJECTED_DB_SENTINEL") || strings.Contains(strings.ToLower(ierr.Message), "version conflict") {
				t.Fatalf("cold import DB fault classified wrong: resNil=%t %s", res == nil, registrationImportErrSummary(ierr))
			}
			if hits.Load() == 0 {
				t.Fatal("cold import state write fault callback did not fire")
			}
			importSafetyAssertUnchanged(t, "cold import DB fault", before, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "cold import DB fault")
		})
	})

	t.Run("hot-update-settings-masquerade", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			prevCore := corePtr
			corePtr = nil
			defer func() { corePtr = prevCore }()
			inbound, db := setupBindingTest(t)
			registrationSetLastUpdate(t)
			baseReq := importTestRequest(inbound.Id, "192.0.2.92:1080:u:p")
			baseReq.Prefix = "REGHOTBASE"
			baseRes, baseErr := (&ImportService{}).Import(baseReq, "admin", "reg-import-hot-base", "panel.example")
			if baseErr != nil || baseRes == nil || !baseRes.Valid {
				t.Fatalf("hot baseline import failed: resNil=%t %s", baseRes == nil, registrationImportErrSummary(baseErr))
			}
			before := importSafetySnapshotNow(t, db)
			req := importTestRequest(inbound.Id, "192.0.2.93:1080:u:p")
			req.Prefix = "REGHOTFAIL"
			remove, hits := registrationInstallSettingsStateWriteFault(t, db, false, errors.New(registrationMasqueradeSentinel))
			res, ierr := (&ImportService{}).Import(req, "admin", "reg-import-hot-fault", "panel.example")
			remove()
			if res != nil || ierr == nil || ierr.Code != "DB_ERROR" || strings.TrimSpace(ierr.Message) != "the import could not be registered for core apply" || strings.Contains(ierr.Message, "INJECTED_DB_SENTINEL") || strings.Contains(strings.ToLower(ierr.Message), "version conflict") {
				t.Fatalf("hot import DB fault classified wrong: resNil=%t %s", res == nil, registrationImportErrSummary(ierr))
			}
			if hits.Load() == 0 {
				t.Fatal("hot import state update fault callback did not fire")
			}
			importSafetyAssertUnchanged(t, "hot import DB fault", before, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "hot import DB fault")
		})
	})

	t.Run("import-original-failure-control", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			prevCore := corePtr
			corePtr = nil
			defer func() { corePtr = prevCore }()
			inbound, db := setupBindingTest(t)
			registrationSetLastUpdate(t)
			if err := db.Where("tag = ?", "direct").Delete(&model.Outbound{}).Error; err != nil {
				t.Fatal(err)
			}
			before := importSafetySnapshotNow(t, db)
			req := importTestRequest(inbound.Id, "192.0.2.94:1080:u:p")
			req.Prefix = "REGORIG"
			res, ierr := (&ImportService{}).Import(req, "admin", "reg-import-original-failure", "panel.example")
			if res != nil || ierr == nil || ierr.Code != "DB_ERROR" || !strings.Contains(ierr.Message, "route.final") || strings.Contains(ierr.Message, "INJECTED_DB_SENTINEL") {
				t.Fatalf("import original failure control = resNil=%t %s", res == nil, registrationImportErrSummary(ierr))
			}
			importSafetyAssertUnchanged(t, "import original failure control", before, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "import original failure control")
		})
	})
}

func TestCoreApplyRegistrationDomainControlAndWrappingBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		registrationSetLastUpdate(t)
		db := clientPageSetup(t)
		bad := &model.Outbound{Type: "not-a-real-protocol", Tag: "reg-bad-out", Options: json.RawMessage(`{"server":"127.0.0.1","server_port":1}`)}
		if err := db.Create(bad).Error; err != nil {
			t.Fatal(err)
		}
		stateBefore := batchApplyState(t, db)
		snapBefore := clientApplySnapshot(t, db)

		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, err := RegisterCoreApplyTx(tx, CoreApplyRequest{OutboundUpsertIDs: []uint{bad.Id}})
		if err == nil || strings.TrimSpace(err.Error()) != fmt.Sprintf("invalid outbound %q: configuration rejected", bad.Tag) {
			_ = tx.Rollback().Error
			t.Fatalf("invalid config error text changed: %s", registrationErrorText(err))
		}
		if rbErr := tx.Rollback().Error; rbErr != nil {
			t.Fatal(rbErr)
		}
		wrappedConfig := fmt.Errorf("outer configuration rejected invalid inbound: %w", err)
		if ie := importRegisterFailure(wrappedConfig); ie == nil || ie.Code != "CONFIG_INVALID" || strings.TrimSpace(ie.Message) != "the resulting configuration could not be registered for core apply" {
			t.Fatalf("wrapped config rejection import classification: %s", registrationImportErrSummary(ie))
		}

		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, clientCE := clientRegisterCoreApplyTx(tx, CoreApplyRequest{OutboundUpsertIDs: []uint{bad.Id}})
		if clientCE == nil || clientCE.Code != "CONFIG_INVALID" || strings.TrimSpace(clientCE.Message) != "the resulting configuration is invalid; no changes were committed" {
			_ = tx.Rollback().Error
			t.Fatalf("client invalid config classification: %s", registrationErrSummary(clientCE))
		}
		if rbErr := tx.Rollback().Error; rbErr != nil {
			t.Fatal(rbErr)
		}
		stateAfterConfig := batchApplyState(t, db)
		clientApplySnapshotEqual(t, snapBefore, clientApplySnapshot(t, db), "invalid config registration controls")
		if stateAfterConfig.Version != stateBefore.Version || len(stateAfterConfig.Pending) != len(stateBefore.Pending) {
			t.Fatal("invalid config registration controls changed state")
		}

		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		expected := stateBefore.Version + 999
		_, conflictErr := RegisterCoreApplyTx(tx, CoreApplyRequest{IdentityChanged: true, ExpectedVersion: &expected})
		if conflictErr == nil || strings.TrimSpace(conflictErr.Error()) != fmt.Sprintf("core apply version conflict: expected %d, current %d", expected, stateBefore.Version) {
			_ = tx.Rollback().Error
			t.Fatalf("version conflict error text changed: %s", registrationErrorText(conflictErr))
		}
		if rbErr := tx.Rollback().Error; rbErr != nil {
			t.Fatal(rbErr)
		}
		wrappedConflict := fmt.Errorf("outer version conflict: %w", conflictErr)
		if ie := importRegisterFailure(wrappedConflict); ie == nil || ie.Code != "DB_ERROR" || strings.TrimSpace(ie.Message) != "core apply version conflict; the import was not committed" {
			t.Fatalf("wrapped version conflict import classification: %s", registrationImportErrSummary(ie))
		}
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, clientConflict := clientRegisterCoreApplyTx(tx, CoreApplyRequest{IdentityChanged: true, ExpectedVersion: &expected})
		if clientConflict == nil || clientConflict.Code != "DB_ERROR" || strings.TrimSpace(clientConflict.Message) != "database operation failed; no changes were committed" {
			_ = tx.Rollback().Error
			t.Fatalf("client version conflict classification: %s", registrationErrSummary(clientConflict))
		}
		if rbErr := tx.Rollback().Error; rbErr != nil {
			t.Fatal(rbErr)
		}
		stateAfterConflict := batchApplyState(t, db)
		if stateAfterConflict.Version != stateBefore.Version || len(stateAfterConflict.Pending) != len(stateBefore.Pending) {
			t.Fatal("version conflict controls changed state")
		}

		fakeWrapped := fmt.Errorf("outer: %w", errors.New(registrationMasqueradeSentinel))
		if ie := importRegisterFailure(fakeWrapped); ie == nil || ie.Code != "DB_ERROR" || strings.TrimSpace(ie.Message) != "the import could not be registered for core apply" {
			t.Fatalf("wrapped masqueraded DB error import classification: %s", registrationImportErrSummary(ie))
		}
		registrationAssertGuardFree(t, "registration domain controls")
	})
}

func TestCoreApplyRegistrationBatchMissingMixedBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		registrationSetLastUpdate(t)
		db := clientPageSetup(t)
		in1, in2, out1, out2 := seedBatchFixtures(t, db)
		createBody := fmt.Sprintf(`{"action":"create","params":{"items":[{"name":"reg-batch-new-a","enable":true,"group":"g-new","inbounds":[%d],"outboundId":%d,"config":{"mixed":{"username":"reg-batch-new-a","password":"secret-new-a"}}},{"name":"reg-batch-new-b","enable":true,"group":"g-new","inbounds":[%d,%d],"outboundId":%d}]}}`, in1.Id, out1.Id, in2.Id, in1.Id, out2.Id)
		snapBefore := clientApplySnapshot(t, db)
		stateBefore := batchApplyState(t, db)
		luBefore := atomic.LoadInt64(&LastUpdate)
		auditBefore := clientApplyAuditCount(t, db, "create", "")
		res, ce := (&ClientResourceService{}).ClientBatch(json.RawMessage(createBody), "admin", "reg-batch-missing-mixed")
		if res != nil || ce == nil || ce.Code != "CONFIG_INVALID" || strings.TrimSpace(ce.Message) != "the resulting configuration is invalid; no changes were committed" {
			t.Fatalf("batch missing mixed control = resNil=%t %s", res == nil, registrationErrSummary(ce))
		}
		clientApplySnapshotEqual(t, snapBefore, clientApplySnapshot(t, db), "batch missing mixed control")
		stateAfter := batchApplyState(t, db)
		if stateAfter.Version != stateBefore.Version || len(stateAfter.Pending) != len(stateBefore.Pending) {
			t.Fatalf("batch missing mixed changed state: before=%s after=%s", registrationStateFingerprint(stateBefore), registrationStateFingerprint(stateAfter))
		}
		if atomic.LoadInt64(&LastUpdate) != luBefore || clientApplyAuditCount(t, db, "create", "") != auditBefore {
			t.Fatal("batch missing mixed changed LastUpdate/audit")
		}
		if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "reg-batch-missing-mixed"), "batch missing mixed idempotency"); n != 0 {
			t.Fatalf("batch missing mixed left idempotency rows=%d", n)
		}
		if n := clientApplyTableCount(t, db.Model(&model.Client{}).Where("name IN ?", []string{"reg-batch-new-a", "reg-batch-new-b"}), "batch missing mixed clients"); n != 0 {
			t.Fatalf("batch missing mixed left client rows=%d", n)
		}
		registrationAssertGuardFree(t, "batch missing mixed control")
	})
}

func TestCoreApplyRegistrationLastSQLBeforeCommitBothBackends(t *testing.T) {
	t.Run("client-single-and-batch", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			in1, _, _, _ := seedBatchFixtures(t, db)
			rec := &registrationSQLRecorder{}
			prevLogger := db.Logger
			db.Logger = rec
			t.Cleanup(func() { db.Logger = prevLogger })
			prevCommit := clientResourceCommit
			t.Cleanup(func() { clientResourceCommit = prevCommit })
			var lastBeforeCommit string
			clientResourceCommit = func(tx *gorm.DB) error {
				lastBeforeCommit = rec.lastPhase()
				return prevCommit(tx)
			}
			svc := &ClientResourceService{}

			rec.reset()
			lastBeforeCommit = ""
			singleRes, ce := svc.CreateClient(registrationMixedClientBody(t, "reg-last-single", in1.Id), "admin")
			if ce != nil || singleRes == nil {
				t.Fatalf("last-sql single create failed: resNil=%t %s", singleRes == nil, registrationErrSummary(ce))
			}
			if lastBeforeCommit != "insert.settings" && lastBeforeCommit != "update.settings" {
				t.Fatalf("single create last SQL before commit phase=%s want settings write", lastBeforeCommit)
			}
			stateAfterSingle := batchApplyState(t, db)
			if stateAfterSingle.Version != 1 {
				t.Fatalf("single create version=%d want 1", stateAfterSingle.Version)
			}

			rec.reset()
			lastBeforeCommit = ""
			batchBody := []byte(fmt.Sprintf(`{"action":"create","params":{"items":[{"name":"reg-last-batch","enable":true,"group":"reg-batch","inbounds":[%d],"config":{"mixed":{"username":"reg-last-batch","password":"pw"}}}]}}`, in1.Id))
			batchRes, batchCE := svc.ClientBatch(batchBody, "admin", "reg-last-batch-key")
			if batchCE != nil || batchRes == nil {
				t.Fatalf("last-sql batch create failed: resNil=%t %s", batchRes == nil, registrationErrSummary(batchCE))
			}
			if lastBeforeCommit != "insert.settings" && lastBeforeCommit != "update.settings" {
				t.Fatalf("batch create last SQL before commit phase=%s want settings write", lastBeforeCommit)
			}
			stateAfterBatch := batchApplyState(t, db)
			if stateAfterBatch.Version != 2 {
				t.Fatalf("batch create version=%d want 2", stateAfterBatch.Version)
			}
			if n := clientApplyTableCount(t, db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", "reg-last-batch-key"), "last-sql batch idempotency"); n != 1 {
				t.Fatalf("last-sql batch idempotency rows=%d", n)
			}
			registrationAssertGuardFree(t, "last-sql client single/batch")
		})
	})

	t.Run("import-cold-and-hot", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			prevCore := corePtr
			corePtr = nil
			defer func() { corePtr = prevCore }()
			inbound, db := setupBindingTest(t)
			registrationSetLastUpdate(t)
			rec := &registrationSQLRecorder{}
			prevLogger := db.Logger
			db.Logger = rec
			t.Cleanup(func() { db.Logger = prevLogger })
			prevCommit := importCommit
			t.Cleanup(func() { importCommit = prevCommit })
			var lastBeforeCommit string
			importCommit = func(tx *gorm.DB) error {
				lastBeforeCommit = rec.lastPhase()
				return prevCommit(tx)
			}
			req := importTestRequest(inbound.Id, "192.0.2.95:1080:u:p")
			req.Prefix = "REGLAST1"
			rec.reset()
			lastBeforeCommit = ""
			res, ierr := (&ImportService{}).Import(req, "admin", "reg-last-import-cold", "panel.example")
			if ierr != nil || res == nil || !res.Valid {
				t.Fatalf("last-sql cold import failed: resNil=%t %s", res == nil, registrationImportErrSummary(ierr))
			}
			if lastBeforeCommit != "insert.settings" && lastBeforeCommit != "update.settings" {
				t.Fatalf("cold import last SQL before commit phase=%s want settings write", lastBeforeCommit)
			}
			stateAfterCold := batchApplyState(t, db)
			if stateAfterCold.Version == 0 {
				t.Fatal("cold import did not record version")
			}
			reqHot := importTestRequest(inbound.Id, "192.0.2.96:1080:u:p")
			reqHot.Prefix = "REGLAST2"
			rec.reset()
			lastBeforeCommit = ""
			resHot, hotErr := (&ImportService{}).Import(reqHot, "admin", "reg-last-import-hot", "panel.example")
			if hotErr != nil || resHot == nil || !resHot.Valid {
				t.Fatalf("last-sql hot import failed: resNil=%t %s", resHot == nil, registrationImportErrSummary(hotErr))
			}
			if lastBeforeCommit != "insert.settings" && lastBeforeCommit != "update.settings" {
				t.Fatalf("hot import last SQL before commit phase=%s want settings write", lastBeforeCommit)
			}
			stateAfterHot := batchApplyState(t, db)
			if stateAfterHot.Version <= stateAfterCold.Version {
				t.Fatalf("hot import version did not advance: cold=%d hot=%d", stateAfterCold.Version, stateAfterHot.Version)
			}
			registrationAssertGuardFree(t, "last-sql import")
		})
	})
}

func registrationInstallRowFault(t *testing.T, db *gorm.DB, err error) (remove func(), hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	name := fmt.Sprintf("test:registration_row_fault_%d", time.Now().UnixNano())
	if regErr := db.Callback().Row().Before("gorm:row").Register(name, func(tx *gorm.DB) {
		hits.Add(1)
		_ = tx.AddError(err)
	}); regErr != nil {
		t.Fatalf("register row fault: %v", regErr)
	}
	removed := false
	remove = func() {
		if removed {
			return
		}
		removed = true
		_ = db.Callback().Row().Remove(name)
	}
	t.Cleanup(remove)
	return remove, hits
}

func registrationInstallTableRowFault(t *testing.T, db *gorm.DB, table string, err error) (remove func(), hits *atomic.Int32) {
	t.Helper()
	hits = &atomic.Int32{}
	name := fmt.Sprintf("test:registration_table_row_fault_%d", time.Now().UnixNano())
	if regErr := db.Callback().Row().After("gorm:row").Register(name, func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		gotTable := tx.Statement.Table
		if gotTable == "" && tx.Statement.Schema != nil {
			gotTable = tx.Statement.Schema.Table
		}
		if gotTable != table {
			return
		}
		if rows, ok := tx.Statement.Dest.(*sql.Rows); ok && rows != nil {
			_ = rows.Close()
		}
		hits.Add(1)
		_ = tx.AddError(err)
	}); regErr != nil {
		t.Fatalf("register table row fault: %v", regErr)
	}
	removed := false
	remove = func() {
		if removed {
			return
		}
		removed = true
		_ = db.Callback().Row().Remove(name)
	}
	t.Cleanup(remove)
	return remove, hits
}

type registrationFaultSQLRecorder struct {
	mu             sync.Mutex
	firstErrSeen   bool
	statements     int
	writes         int
	writesAfterErr int
	errorTraces    int
	afterErr       int
	afterNormal    int
	unknown        int
	lastPhase      string
	writePhases    []string
}

func (r *registrationFaultSQLRecorder) LogMode(logger.LogLevel) logger.Interface { return r }
func (r *registrationFaultSQLRecorder) Info(_ context.Context, _ string, _ ...interface{}) {
}
func (r *registrationFaultSQLRecorder) Warn(_ context.Context, _ string, _ ...interface{}) {
}
func (r *registrationFaultSQLRecorder) Error(_ context.Context, _ string, _ ...interface{}) {
}
func (r *registrationFaultSQLRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), err error) {
	sql, _ := fc()
	phase := registrationSQLPhase(sql)
	r.mu.Lock()
	wasAfterErr := r.isAfterErrLocked()
	if strings.HasPrefix(phase, "unknown.") || strings.HasSuffix(phase, ".other") || phase == "" {
		r.unknown++
	}
	r.statements++
	r.lastPhase = phase
	if err != nil {
		r.errorTraces++
	}
	if wasAfterErr {
		r.afterErr++
		if err == nil {
			r.afterNormal++
		}
	}
	isWrite := strings.HasPrefix(phase, "insert.") || strings.HasPrefix(phase, "update.") || strings.HasPrefix(phase, "delete.")
	if isWrite {
		r.writes++
		if wasAfterErr {
			r.writesAfterErr++
		}
		if len(r.writePhases) < 4 {
			r.writePhases = append(r.writePhases, phase)
		}
	}
	if err != nil {
		r.firstErrSeen = true
	}
	r.mu.Unlock()
}

// firstErrSeen is only read/written under mu; kept as a bool field so the
// recorder remains plain counts/classification state.
func (r *registrationFaultSQLRecorder) isAfterErrLocked() bool {
	return r.firstErrSeen
}

func (r *registrationFaultSQLRecorder) summary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return fmt.Sprintf("statements=%d writes=%d writesAfterErr=%d errorTraces=%d afterErr=%d afterNormal=%d unknown=%d lastPhase=%s",
		r.statements, r.writes, r.writesAfterErr, r.errorTraces, r.afterErr, r.afterNormal, r.unknown, r.lastPhase)
}

func TestCoreApplyRegistrationConfigReadFaultsBothBackends(t *testing.T) {
	t.Run("full-config-resource-reads", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			in1, _, _, _ := seedBatchFixtures(t, db)
			tls := &model.Tls{Name: "reg-tls", Server: json.RawMessage(`{}`), Client: json.RawMessage(`{}`)}
			if err := db.Create(tls).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.Inbound{}).Where("id = ?", in1.Id).Update("tls_id", tls.Id).Error; err != nil {
				t.Fatal(err)
			}
			snapshotBefore := importSafetySnapshotNow(t, db)
			targets := []struct {
				table string
				row   bool
			}{
				{"settings", false}, {"inbounds", false}, {"tls", false}, {"outbounds", true},
				{"services", false}, {"endpoints", false}, {"client_egress_bindings", true},
			}
			for _, target := range targets {
				table := target.table
				var remove func()
				var hits *atomic.Int32
				if target.row {
					remove, hits = registrationInstallTableRowFault(t, db, table, errors.New(registrationMasqueradeSentinel))
				} else {
					remove, hits = registrationInstallQueryFault(t, db, table, errors.New(registrationMasqueradeSentinel))
				}
				if hits.Load() != 0 {
					remove()
					t.Fatalf("query fault for table=%s fired before registration", table)
				}
				rec := &registrationFaultSQLRecorder{}
				prevLogger := db.Logger
				db.Logger = rec
				tx := db.Begin()
				if tx.Error != nil {
					db.Logger = prevLogger
					remove()
					t.Fatal(tx.Error)
				}
				_, ce := clientRegisterCoreApplyTx(tx, CoreApplyRequest{ReloadConfig: true})
				remove()
				rbErr := tx.Rollback().Error
				db.Logger = prevLogger
				if rbErr != nil {
					t.Fatalf("rollback after table=%s fault: %v", table, rbErr)
				}
				if ce == nil || ce.Code != "DB_ERROR" || strings.TrimSpace(ce.Message) != "database operation failed; no changes were committed" || strings.Contains(ce.Message, "INJECTED_DB_SENTINEL") {
					t.Fatalf("full-config storage fault table=%s classified wrong: %s", table, registrationErrSummary(ce))
				}
				if hits.Load() == 0 {
					t.Fatalf("full-config storage fault table=%s did not hit target", table)
				}
				if rec.statements == 0 || rec.errorTraces == 0 || rec.unknown != 0 || rec.writes != 0 || rec.writesAfterErr != 0 {
					t.Fatalf("full-config storage fault table=%s missing positive SQL/error evidence: %s", table, rec.summary())
				}
				if table == "tls" {
					if rec.afterNormal != 0 || rec.afterErr > 1 {
						t.Fatalf("full-config storage fault table=%s nested preload trace exceeded expectation: %s", table, rec.summary())
					}
				} else if rec.afterErr != 0 {
					t.Fatalf("full-config storage fault table=%s issued SQL after fault: %s", table, rec.summary())
				}
				importSafetyAssertUnchanged(t, "full-config storage fault "+table, snapshotBefore, importSafetySnapshotNow(t, db))
			}
			registrationAssertGuardFree(t, "full-config storage read faults")
		})
	})

	t.Run("local-render-fetch-users-read", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			inbound := &model.Inbound{Type: "mixed", Tag: "reg-local-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(`{"listen_port":1081}`)}
			if err := db.Create(inbound).Error; err != nil {
				t.Fatal(err)
			}
			client := &model.Client{Name: "reg-local-client", Enable: true, Config: json.RawMessage(`{"mixed":{"username":"reg-local-client","password":"pw"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(client).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
				t.Fatal(err)
			}
			snapshotBefore := importSafetySnapshotNow(t, db)
			remove, hits := registrationInstallRowFault(t, db, errors.New(registrationMasqueradeSentinel))
			rec := &registrationFaultSQLRecorder{}
			prevLogger := db.Logger
			db.Logger = rec
			tx := db.Begin()
			if tx.Error != nil {
				db.Logger = prevLogger
				remove()
				t.Fatal(tx.Error)
			}
			_, ce := clientRegisterCoreApplyTx(tx, CoreApplyRequest{InboundIDs: []uint{inbound.Id}, IdentityChanged: true})
			remove()
			rbErr := tx.Rollback().Error
			db.Logger = prevLogger
			if rbErr != nil {
				t.Fatal(rbErr)
			}
			if ce == nil || ce.Code != "DB_ERROR" || strings.TrimSpace(ce.Message) != "database operation failed; no changes were committed" || strings.Contains(ce.Message, "INJECTED_DB_SENTINEL") {
				t.Fatalf("local render storage fault classified wrong: %s", registrationErrSummary(ce))
			}
			if hits.Load() == 0 {
				t.Fatal("local render fetchUsers fault did not hit")
			}
			if rec.statements == 0 || rec.errorTraces == 0 || rec.unknown != 0 || rec.writes != 0 || rec.writesAfterErr != 0 || rec.afterErr != 0 {
				t.Fatalf("local render storage fault missing positive SQL/error evidence or issued unexpected SQL: %s", rec.summary())
			}
			importSafetyAssertUnchanged(t, "local render fetchUsers storage fault", snapshotBefore, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "local render fetchUsers storage fault")
		})
	})

	t.Run("bad-base-config-json-control", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", `{not-json`).Error; err != nil {
				t.Fatal(err)
			}
			snapshotBefore := importSafetySnapshotNow(t, db)
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			_, ce := clientRegisterCoreApplyTx(tx, CoreApplyRequest{ReloadConfig: true})
			if rbErr := tx.Rollback().Error; rbErr != nil {
				t.Fatal(rbErr)
			}
			if ce == nil || ce.Code != "CONFIG_INVALID" || strings.TrimSpace(ce.Message) != "the resulting configuration is invalid; no changes were committed" {
				t.Fatalf("bad base config JSON control: %s", registrationErrSummary(ce))
			}
			importSafetyAssertUnchanged(t, "bad base config JSON control", snapshotBefore, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "bad base config JSON control")
		})
	})

	t.Run("config-service-save-direct-boundary", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			seedBatchFixtures(t, db)
			var setting model.Setting
			if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil || setting.Id == 0 {
				t.Fatal("load fixture config failed")
			}
			payload := json.RawMessage(setting.Value)
			snapshotBefore := importSafetySnapshotNow(t, db)
			remove, hits := registrationInstallQueryFault(t, db, "services", errors.New(registrationMasqueradeSentinel))
			rec := &registrationFaultSQLRecorder{}
			prevLogger := db.Logger
			db.Logger = rec
			_, saveErr := (&ConfigService{}).Save("config", "edit", payload, "", "admin", "panel.example")
			remove()
			db.Logger = prevLogger
			if saveErr == nil || strings.TrimSpace(saveErr.Error()) != "core apply database read failed" || strings.Contains(saveErr.Error(), "INJECTED_DB_SENTINEL") || strings.Contains(strings.ToLower(saveErr.Error()), "select") || strings.Contains(strings.ToLower(saveErr.Error()), "configuration rejected") {
				t.Fatalf("ConfigService.Save storage fault boundary: errorSafe=%t sentinel=%t",
					saveErr != nil && !strings.Contains(saveErr.Error(), "INJECTED_DB_SENTINEL"),
					saveErr != nil && strings.Contains(saveErr.Error(), "INJECTED_DB_SENTINEL"))
			}
			if hits.Load() == 0 {
				t.Fatal("ConfigService.Save storage fault did not hit target")
			}
			if rec.statements == 0 || rec.errorTraces == 0 || rec.unknown != 0 || rec.writesAfterErr != 0 || rec.afterErr != 0 {
				t.Fatalf("ConfigService.Save storage fault missing positive SQL/error evidence or issued unexpected SQL: %s", rec.summary())
			}
			importSafetyAssertUnchanged(t, "ConfigService.Save storage fault", snapshotBefore, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "ConfigService.Save storage fault")
		})
	})
}

func TestCoreApplyRegistrationFetchUsersContentAndStorageContrastBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		registrationSetLastUpdate(t)
		db := clientPageSetup(t)
		inbound := &model.Inbound{Type: "mixed", Tag: "reg-fetch-in", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"panel.example"}`), Options: json.RawMessage(`{"listen_port":1081}`)}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		makeClient := func(name, cfg string) *model.Client {
			c := &model.Client{Name: name, Enable: true, Config: []byte(cfg), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(c).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
				t.Fatal(err)
			}
			return c
		}
		removeClient := func(c *model.Client) {
			if c == nil {
				return
			}
			if err := db.Where("client_id = ?", c.Id).Delete(&model.ClientInbound{}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Delete(c).Error; err != nil {
				t.Fatal(err)
			}
		}
		runCase := func(name, cfg string, install func() (func(), *atomic.Int32)) {
			c := makeClient(name, cfg)
			defer removeClient(c)
			snapshotBefore := importSafetySnapshotNow(t, db)
			remove := func() {}
			var hits *atomic.Int32
			if install != nil {
				remove, hits = install()
			}
			rec := &registrationFaultSQLRecorder{}
			prevLogger := db.Logger
			db.Logger = rec
			tx := db.Begin()
			if tx.Error != nil {
				db.Logger = prevLogger
				remove()
				t.Fatal(tx.Error)
			}
			handle, ce := clientRegisterCoreApplyTx(tx, CoreApplyRequest{InboundIDs: []uint{inbound.Id}, IdentityChanged: true})
			remove()
			rbErr := tx.Rollback().Error
			db.Logger = prevLogger
			if rbErr != nil {
				t.Fatal(rbErr)
			}
			if rec.statements == 0 || rec.unknown != 0 || rec.writesAfterErr != 0 || rec.afterErr != 0 {
				t.Fatalf("%s fetchUsers missing positive SQL evidence or observed later SQL: %s", name, rec.summary())
			}
			switch name {
			case "valid":
				if ce != nil || handle.Version != 1 || handle.Noop {
					t.Fatalf("valid fetchUsers config registration failed: handleVersion=%d noop=%t %s", handle.Version, handle.Noop, registrationErrSummary(ce))
				}
				if hits != nil && hits.Load() != 0 {
					t.Fatalf("valid fetchUsers case hit fault")
				}
				if rec.errorTraces != 0 {
					t.Fatalf("valid fetchUsers unexpected error trace: %s", rec.summary())
				}
			case "missing-mixed", "explicit-null":
				if ce == nil || ce.Code != "CONFIG_INVALID" || strings.TrimSpace(ce.Message) != "the resulting configuration is invalid; no changes were committed" {
					t.Fatalf("%s fetchUsers content rejection changed: %s", name, registrationErrSummary(ce))
				}
				if rec.writes != 0 || rec.errorTraces != 0 {
					t.Fatalf("%s fetchUsers unexpected write/error trace: %s", name, rec.summary())
				}
			case "corrupt-json", "read-fault":
				if ce == nil || ce.Code != "DB_ERROR" || strings.TrimSpace(ce.Message) != "database operation failed; no changes were committed" || strings.Contains(ce.Message, "INJECTED_DB_SENTINEL") {
					t.Fatalf("%s fetchUsers DB classification wrong: %s", name, registrationErrSummary(ce))
				}
				if hits != nil && hits.Load() == 0 {
					t.Fatalf("%s fetchUsers fault did not hit", name)
				}
				if rec.writes != 0 || rec.errorTraces == 0 {
					t.Fatalf("%s fetchUsers missing error trace evidence or writes: %s", name, rec.summary())
				}
			}
			importSafetyAssertUnchanged(t, "fetchUsers contrast "+name, snapshotBefore, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "fetchUsers contrast "+name)
		}
		runCase("valid", `{"mixed":{"username":"reg-valid","password":"pw"}}`, nil)
		runCase("missing-mixed", `{}`, nil)
		runCase("explicit-null", `{"mixed":null}`, nil)
		runCase("corrupt-json", `{not-json`, nil)
		runCase("read-fault", `{"mixed":{"username":"reg-fault","password":"pw"}}`, func() (func(), *atomic.Int32) {
			return registrationInstallRowFault(t, db, errors.New(registrationMasqueradeSentinel))
		})
	})
}

func registrationInstallPGKey5Fault(t *testing.T, db *gorm.DB, err error) (remove func(), key5Hits, otherRaw *atomic.Int32) {
	t.Helper()
	key5Hits = &atomic.Int32{}
	otherRaw = &atomic.Int32{}
	name := fmt.Sprintf("test:registration_pg_key5_fault_%d", time.Now().UnixNano())
	const key5SQL = "SELECT pg_advisory_xact_lock(1414089025, 5)"
	if regErr := db.Callback().Raw().Before("gorm:raw").Register(name, func(tx *gorm.DB) {
		if tx.Statement == nil {
			otherRaw.Add(1)
			return
		}
		if strings.TrimSpace(tx.Statement.SQL.String()) == key5SQL {
			key5Hits.Add(1)
			_ = tx.AddError(err)
			return
		}
		otherRaw.Add(1)
	}); regErr != nil {
		t.Fatalf("register pg key5 fault: %v", regErr)
	}
	removed := false
	remove = func() {
		if removed {
			return
		}
		removed = true
		_ = db.Callback().Raw().Remove(name)
	}
	t.Cleanup(remove)
	return remove, key5Hits, otherRaw
}

func TestCoreApplyRegistrationPGStateLockFault(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if os.Getenv("SUI_DB_TYPE") != "postgres" {
			t.Skip("postgres advisory lock fault")
		}
		registrationSetLastUpdate(t)
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		var setting model.Setting
		if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil || setting.Id == 0 {
			t.Fatal("load fixture config failed")
		}
		payload := json.RawMessage(setting.Value)
		sentinel := errors.New(registrationMasqueradeSentinel)
		snapshotBefore := importSafetySnapshotNow(t, db)
		remove, key5Hits, otherRaw := registrationInstallPGKey5Fault(t, db, sentinel)
		rec := &registrationFaultSQLRecorder{}
		prevLogger := db.Logger
		db.Logger = rec
		_, saveErr := (&ConfigService{}).Save("config", "edit", payload, "", "admin", "panel.example")
		remove()
		db.Logger = prevLogger
		if key5Hits.Load() != 1 || otherRaw.Load() == 0 {
			t.Fatalf("PG key5 fault hit=%d otherRaw=%d", key5Hits.Load(), otherRaw.Load())
		}
		if saveErr == nil || strings.TrimSpace(saveErr.Error()) != "core apply database operation failed" || strings.Contains(saveErr.Error(), "INJECTED_DB_SENTINEL") || strings.Contains(strings.ToLower(saveErr.Error()), "select") || strings.Contains(strings.ToLower(saveErr.Error()), "configuration rejected") || strings.Contains(strings.ToLower(saveErr.Error()), "database read failed") {
			t.Fatalf("PG lock fault Save boundary failed: errorPresent=%t sentinel=%t readText=%t",
				saveErr != nil, saveErr != nil && strings.Contains(saveErr.Error(), "INJECTED_DB_SENTINEL"), saveErr != nil && strings.Contains(strings.ToLower(saveErr.Error()), "database read failed"))
		}
		if !errors.Is(saveErr, sentinel) {
			t.Fatal("PG lock fault lost original error chain")
		}
		if rec.statements == 0 || rec.errorTraces == 0 || rec.unknown != 0 || rec.writesAfterErr != 0 || rec.afterErr != 0 {
			t.Fatalf("PG lock fault missing positive SQL/error evidence or later SQL: %s", rec.summary())
		}
		importSafetyAssertUnchanged(t, "PG lock fault Save", snapshotBefore, importSafetySnapshotNow(t, db))
		registrationAssertGuardFree(t, "PG lock fault Save")
	})
}

func TestCoreApplyRegistrationStateWriteOperationMessageBothBackends(t *testing.T) {
	t.Run("save-state-create", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			seedBatchFixtures(t, db)
			var setting model.Setting
			if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil || setting.Id == 0 {
				t.Fatal("load fixture config failed")
			}
			payload := json.RawMessage(setting.Value)
			sentinel := errors.New(registrationMasqueradeSentinel)
			snapshotBefore := importSafetySnapshotNow(t, db)
			remove, hits := registrationInstallSettingsStateWriteFault(t, db, true, sentinel)
			rec := &registrationFaultSQLRecorder{}
			prevLogger := db.Logger
			db.Logger = rec
			_, saveErr := (&ConfigService{}).Save("config", "edit", payload, "", "admin", "panel.example")
			remove()
			db.Logger = prevLogger
			if hits.Load() == 0 {
				t.Fatal("state create fault did not hit")
			}
			if saveErr == nil || strings.TrimSpace(saveErr.Error()) != "core apply database operation failed" || strings.Contains(strings.ToLower(saveErr.Error()), "database read failed") || strings.Contains(saveErr.Error(), "INJECTED_DB_SENTINEL") {
				t.Fatalf("state create Save boundary message wrong: errorPresent=%t readText=%t sentinel=%t",
					saveErr != nil, saveErr != nil && strings.Contains(strings.ToLower(saveErr.Error()), "database read failed"), saveErr != nil && strings.Contains(saveErr.Error(), "INJECTED_DB_SENTINEL"))
			}
			if !errors.Is(saveErr, sentinel) {
				t.Fatal("state create fault lost original error chain")
			}
			if rec.statements == 0 || rec.errorTraces == 0 || rec.unknown != 0 || rec.writesAfterErr != 0 {
				t.Fatalf("state create fault missing positive SQL/error evidence or later write: %s", rec.summary())
			}
			importSafetyAssertUnchanged(t, "state create Save", snapshotBefore, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "state create Save")
		})
	})
	t.Run("direct-state-update", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			registrationSetLastUpdate(t)
			db := clientPageSetup(t)
			if err := saveCoreApplyStateTx(db, coreApplyState{Version: 7, Applied: 7}); err != nil {
				t.Fatal(err)
			}
			sentinel := errors.New(registrationMasqueradeSentinel)
			snapshotBefore := importSafetySnapshotNow(t, db)
			remove, hits := registrationInstallSettingsStateWriteFault(t, db, false, sentinel)
			rec := &registrationFaultSQLRecorder{}
			prevLogger := db.Logger
			db.Logger = rec
			tx := db.Begin()
			if tx.Error != nil {
				db.Logger = prevLogger
				remove()
				t.Fatal(tx.Error)
			}
			_, err := RegisterCoreApplyTx(tx, CoreApplyRequest{IdentityChanged: true})
			remove()
			rbErr := tx.Rollback().Error
			db.Logger = prevLogger
			if rbErr != nil {
				t.Fatal(rbErr)
			}
			if hits.Load() == 0 {
				t.Fatal("state update fault did not hit")
			}
			if err == nil || strings.TrimSpace(err.Error()) != "core apply database operation failed" || strings.Contains(strings.ToLower(err.Error()), "database read failed") || strings.Contains(err.Error(), "INJECTED_DB_SENTINEL") {
				t.Fatalf("state update Register message wrong: errorPresent=%t readText=%t sentinel=%t",
					err != nil, err != nil && strings.Contains(strings.ToLower(err.Error()), "database read failed"), err != nil && strings.Contains(err.Error(), "INJECTED_DB_SENTINEL"))
			}
			if !errors.Is(err, sentinel) {
				t.Fatal("state update fault lost original error chain")
			}
			if rec.statements == 0 || rec.errorTraces == 0 || rec.unknown != 0 || rec.writesAfterErr != 0 {
				t.Fatalf("state update fault missing positive SQL/error evidence or later write: %s", rec.summary())
			}
			importSafetyAssertUnchanged(t, "state update Register", snapshotBefore, importSafetySnapshotNow(t, db))
			registrationAssertGuardFree(t, "state update Register")
		})
	})
}
