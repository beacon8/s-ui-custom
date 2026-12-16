package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type importSafetySnapshot struct {
	Clients        int64
	Outbounds      int64
	Bindings       int64
	Batches        int64
	Changes        int64
	Groups         int64
	Members        int64
	ClientInbounds int64
	Usages         int64
	ConfigValue    string
	ConfigFound    bool
	ApplyState     string
	LastUpdate     int64
}

func importSafetySnapshotNow(t *testing.T, db *gorm.DB) importSafetySnapshot {
	t.Helper()
	var snap importSafetySnapshot
	count := func(value interface{}) int64 {
		var n int64
		if err := db.Model(value).Count(&n).Error; err != nil {
			t.Fatalf("snapshot count %T: %v", value, err)
		}
		return n
	}
	snap.Clients = count(&model.Client{})
	snap.Outbounds = count(&model.Outbound{})
	snap.Bindings = count(&model.ClientEgressBinding{})
	snap.Batches = count(&model.ImportBatch{})
	snap.Changes = count(&model.Changes{})
	snap.Groups = count(&model.SubscriptionGroup{})
	snap.Members = count(&model.SubscriptionMember{})
	snap.ClientInbounds = count(&model.ClientInbound{})
	snap.Usages = count(&model.ClientUsage{})
	var configRow model.Setting
	err := db.Where("key = ?", "config").Limit(1).Find(&configRow).Error
	if err != nil {
		t.Fatalf("snapshot config: %v", err)
	}
	if configRow.Id != 0 {
		snap.ConfigFound = true
		snap.ConfigValue = configRow.Value
	}
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatalf("snapshot coreApplyState: %v", err)
	}
	rawState, _ := json.Marshal(state)
	snap.ApplyState = string(rawState)
	snap.LastUpdate = atomic.LoadInt64(&LastUpdate)
	return snap
}

func importSafetyAssertUnchanged(t *testing.T, label string, before, after importSafetySnapshot) {
	t.Helper()
	if before != after {
		t.Fatalf("%s left residue:\nbefore=%+v\nafter=%+v", label, before, after)
	}
}

func importSafetyAssertGuardFree(t *testing.T, label string) {
	t.Helper()
	if !lifecycleMu.TryLock() {
		t.Fatalf("%s leaked lifecycleMu", label)
	}
	lifecycleMu.Unlock()
}

func importSafetyStopCore(t *testing.T, cfg *ConfigService) {
	t.Helper()
	if err := cfg.StopCore(); err != nil {
		t.Fatalf("StopCore: %v", err)
	}
	if corePtr != nil && corePtr.IsRunning() {
		t.Fatal("core still running after StopCore")
	}
}

func importSafetySetLastUpdate(t *testing.T) {
	t.Helper()
	prev := atomic.SwapInt64(&LastUpdate, 123)
	t.Cleanup(func() { atomic.StoreInt64(&LastUpdate, prev) })
}

func TestImportGuardOnlineBusyDryAndStoppedRealCoreBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		importSafetySetLastUpdate(t)
		prevApply := applyImportCore
		prevApplyHook := coreApplyApplyHook
		applyImportCore = nil
		coreApplyApplyHook = nil
		t.Cleanup(func() {
			applyImportCore = prevApply
			coreApplyApplyHook = prevApplyHook
		})
		db, inbound, inboundPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		cfg := &ConfigService{}
		base := iv2BaseStoredConfig(t)
		base["route"] = map[string]any{"final": "direct"}
		baseJSON, marshalErr := json.Marshal(base)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if _, saveErr := cfg.Save("config", "edit", baseJSON, "", "admin", "panel.example"); saveErr != nil {
			t.Fatalf("save base route config: %v", saveErr)
		}
		exitAPort, hitsA := routeOutboundStartExit(t, "EXIT-IMP-A", "imp-user-a", "imp-pass-a")
		echoPort := iv306aStartEcho(t)
		bob := saveVLESSClientMany(t, "imp-bob", "b2b2b2b2-b2b2-42b2-82b2-b2b2b2b2b222", []uint{inbound.Id})
		req := iv2ImportRequest(inbound.Id, "IMP", fmt.Sprintf("127.0.0.1:%d:imp-user-a:imp-pass-a", exitAPort))

		before := importSafetySnapshotNow(t, db)
		dry := *req
		dry.DryRun = true
		dryRes, dryErr := (&ImportService{}).Import(&dry, "admin", "imp-dry-online", "panel.example")
		if dryErr != nil || dryRes == nil || !dryRes.Valid {
			t.Fatalf("online dry-run = %+v / %+v", dryRes, dryErr)
		}
		importSafetyAssertUnchanged(t, "online dry-run", before, importSafetySnapshotNow(t, db))

		if _, ierr := (&ImportService{}).Import(req, "admin", "imp-online", "panel.example"); ierr == nil || ierr.Code != "DEPENDENCY_UNAVAILABLE" || !strings.Contains(ierr.Message, "stop the core for maintenance") {
			t.Fatalf("online import err = %+v, want DEPENDENCY_UNAVAILABLE maintenance prompt", ierr)
		}
		importSafetyAssertUnchanged(t, "online import rejection", before, importSafetySnapshotNow(t, db))
		importSafetyAssertGuardFree(t, "online import rejection")

		importSafetyStopCore(t, cfg)
		lifecycleMu.Lock()
		busyRes, busyErr := func() (*ImportResult, *ImportError) {
			defer lifecycleMu.Unlock()
			return (&ImportService{}).Import(req, "admin", "imp-busy", "panel.example")
		}()
		if busyRes != nil || busyErr == nil || busyErr.Code != "DEPENDENCY_UNAVAILABLE" || !strings.Contains(busyErr.Message, "lifecycle is busy") {
			t.Fatalf("busy import = %+v / %+v, want DEPENDENCY_UNAVAILABLE lifecycle busy", busyRes, busyErr)
		}
		importSafetyAssertUnchanged(t, "busy import rejection", before, importSafetySnapshotNow(t, db))
		importSafetyAssertGuardFree(t, "busy import rejection")

		res, ierr := (&ImportService{}).Import(req, "admin", "imp-stopped", "panel.example")
		if ierr != nil || res == nil || !res.Valid || res.Replayed {
			t.Fatalf("stopped import = %+v / %+v", res, ierr)
		}
		if res.Core.Status != "pending" || res.Core.ApplyVersion == 0 || res.BatchStatus != "committed" || res.Count != 1 {
			t.Fatalf("stopped import result = %+v", res)
		}
		afterImport := importSafetySnapshotNow(t, db)
		if afterImport.ConfigFound != before.ConfigFound || afterImport.ConfigValue != before.ConfigValue {
			t.Fatalf("import rewrote identical base config: before=%q after=%q", before.ConfigValue, afterImport.ConfigValue)
		}
		if afterImport.Clients != before.Clients+1 || afterImport.Outbounds != before.Outbounds+1 || afterImport.Bindings != before.Bindings+1 || afterImport.Batches != before.Batches+1 || afterImport.Changes != before.Changes+1 {
			t.Fatalf("import created unexpected rows: before=%+v after=%+v", before, afterImport)
		}
		if afterImport.LastUpdate == 123 {
			t.Fatal("confirmed import did not advance LastUpdate")
		}
		importSafetyAssertGuardFree(t, "stopped import")

		if err := cfg.StartCore(); err != nil {
			t.Fatalf("StartCore after stopped import: %v", err)
		}
		if !corePtr.IsRunning() {
			t.Fatal("core not running after real StartCore")
		}
		if got := CoreApplyResultOf(res.Core.ApplyVersion); got.State != "applied" {
			t.Fatalf("core apply state after StartCore = %+v", got)
		}
		if got := routeGuardProbe(t, inboundPort, findImportClient(t, db, res.Items[0].ClientName).UUID, echoPort, "imp-probe"); got != "EXIT-IMP-A" {
			t.Fatalf("imported client probe = %q, want EXIT-IMP-A", got)
		}
		if hitsA.Load() == 0 {
			t.Fatal("imported client did not reach mock exit")
		}
		if got := routeGuardProbe(t, inboundPort, bob.UUID, echoPort, "bob"); got != "bob!" {
			t.Fatalf("bob probe = %q, want bob!", got)
		}

		boxBefore := corePtr.GetInstance()
		luBefore := atomic.LoadInt64(&LastUpdate)
		beforeReplay := importSafetySnapshotNow(t, db)
		replayed, replayErr := (&ImportService{}).Import(req, "admin", "imp-stopped", "panel.example")
		if replayErr != nil || replayed == nil || !replayed.Replayed || replayed.BatchID != res.BatchID {
			t.Fatalf("online same-key replay = %+v / %+v", replayed, replayErr)
		}
		if len(replayed.Items) != 1 || replayed.Items[0].ClientID != res.Items[0].ClientID || replayed.GroupSubscription.SubscriptionID != res.GroupSubscription.SubscriptionID {
			t.Fatalf("replay identities changed: first=%+v replay=%+v", res, replayed)
		}
		importSafetyAssertUnchanged(t, "online import replay", beforeReplay, importSafetySnapshotNow(t, db))
		if atomic.LoadInt64(&LastUpdate) != luBefore || corePtr.GetInstance() != boxBefore {
			t.Fatal("online import replay updated LastUpdate or replaced Box")
		}
		importSafetyAssertGuardFree(t, "online import replay")

		reapplied, reapplyErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if reapplyErr != nil || reapplied == nil || !reapplied.Replayed || reapplied.Core.Status != "applied" || reapplied.Core.ApplyVersion != res.Core.ApplyVersion {
			t.Fatalf("online Reapply applied result = %+v / %+v", reapplied, reapplyErr)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("online Reapply replaced Box")
		}
		importSafetyAssertGuardFree(t, "online Reapply applied")
		var storedBatch model.ImportBatch
		if err := db.Where("batch_id = ?", res.BatchID).First(&storedBatch).Error; err != nil || storedBatch.Status != "applied" {
			t.Fatalf("batch row after online Reapply = %+v err=%v", storedBatch, err)
		}
		beforeSecond := importSafetySnapshotNow(t, db)
		second, secondErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if secondErr != nil || second == nil || second.Core.Status != "applied" {
			t.Fatalf("second online Reapply = %+v / %+v", second, secondErr)
		}
		importSafetyAssertUnchanged(t, "second online Reapply applied", beforeSecond, importSafetySnapshotNow(t, db))
		if got := routeGuardProbe(t, inboundPort, findImportClient(t, db, res.Items[0].ClientName).UUID, echoPort, "imp-after"); got != "EXIT-IMP-A" {
			t.Fatalf("imported client probe after replay/Reapply = %q", got)
		}
		if got := routeGuardProbe(t, inboundPort, bob.UUID, echoPort, "bob2"); got != "bob2!" {
			t.Fatalf("bob probe after replay/Reapply = %q", got)
		}
	})
}

func findImportClient(t *testing.T, db *gorm.DB, name string) model.Client {
	t.Helper()
	var row model.Client
	if err := db.Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatalf("load imported client %q: %v", name, err)
	}
	return row
}

func importSafetySetupPG(t *testing.T) (*gorm.DB, *model.Inbound, *ConfigService) {
	t.Helper()
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN not set")
	}
	dsn := newTestPostgres(t)
	t.Setenv("SUI_DB_TYPE", config.DBPostgres)
	t.Setenv("SUI_DB_DSN", dsn)
	prevApply := applyImportCore
	applyImportCore = nil
	t.Cleanup(func() { applyImportCore = prevApply })
	db, inbound, _ := setupProductionApplyCore(t, nil)
	cfg := &ConfigService{}
	importSafetyStopCore(t, cfg)
	return db, inbound, cfg
}

func TestImportConcurrentBaseConfigChangePG(t *testing.T) {
	importSafetySetLastUpdate(t)
	db, inbound, _ := importSafetySetupPG(t)
	prevHook := importAfterNameCheckHook
	t.Cleanup(func() { importAfterNameCheckHook = prevHook })
	before := importSafetySnapshotNow(t, db)
	concurrent := `{"log":{"level":"debug"},"outbounds":[],"route":{"final":"direct","rules":[{"domain":["concurrent.example"],"action":"route","outbound":"direct"}]}}`
	hookCalls := 0
	var hookErr error
	importAfterNameCheckHook = func() {
		hookCalls++
		res := db.Exec("UPDATE settings SET value = ? WHERE key = ?", concurrent, "config")
		if res.Error != nil {
			hookErr = res.Error
			return
		}
		if res.RowsAffected != 1 {
			hookErr = fmt.Errorf("config update rows=%d", res.RowsAffected)
		}
	}
	res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "CON", "127.0.0.1:1080:u:p"), "admin", "config-change", "panel.example")
	if res != nil || ierr == nil || ierr.Code != "DB_ERROR" || !strings.Contains(ierr.Message, "stored base config changed during import") {
		t.Fatalf("concurrent config import = %+v / %+v, want base config changed rollback", res, ierr)
	}
	if hookCalls != 1 || hookErr != nil {
		t.Fatalf("hook calls=%d err=%v", hookCalls, hookErr)
	}
	if strings.Contains(ierr.Message, "SQLSTATE") || strings.Contains(ierr.Message, "UNIQUE") || strings.Contains(ierr.Message, "duplicate") {
		t.Fatalf("error leaked raw database detail: %q", ierr.Message)
	}
	after := importSafetySnapshotNow(t, db)
	if after.ConfigValue != concurrent {
		t.Fatalf("concurrent config was overwritten: got %q want %q", after.ConfigValue, concurrent)
	}
	after.ConfigValue, after.ConfigFound = before.ConfigValue, before.ConfigFound
	importSafetyAssertUnchanged(t, "concurrent config import rollback", before, after)
	importSafetyAssertGuardFree(t, "concurrent config import rollback")
}

func TestImportConfigConditionalUpdateWaitsAndRejectsPG(t *testing.T) {
	outboundLockIsolate(t, testImportConfigConditionalUpdateWaitsAndRejectsPGBody)
}

func testImportConfigConditionalUpdateWaitsAndRejectsPGBody(t *testing.T) {
	importSafetySetLastUpdate(t)
	db, inbound, _ := importSafetySetupPG(t)
	if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", "").Error; err != nil {
		t.Fatalf("empty config row: %v", err)
	}
	beforeConfig := importSafetySnapshotNow(t, db)
	holderTx := db.Begin()
	if holderTx.Error != nil {
		t.Fatal(holderTx.Error)
	}
	var holderPID int
	if err := holderTx.Raw("SELECT pg_backend_pid()").Scan(&holderPID).Error; err != nil {
		_ = holderTx.Rollback().Error
		t.Fatal(err)
	}
	holder := &outboundLockHolder{tx: holderTx, pid: holderPID}
	concurrent := `{"log":{"level":"info"},"route":{"final":"direct","rules":[]}}`
	var configID uint
	if err := holder.tx.Raw("SELECT id FROM settings WHERE key = ?", "config").Scan(&configID).Error; err != nil {
		holder.rollback()
		t.Fatalf("holder locate config row: %v", err)
	}
	if err := holder.tx.Exec("UPDATE settings SET value = ? WHERE id = ?", concurrent, configID).Error; err != nil {
		holder.rollback()
		t.Fatalf("holder config update: %v", err)
	}

	req := iv2ImportRequest(inbound.Id, "WAIT", "127.0.0.1:1080:u:p")
	taskDone := make(chan struct{})
	cleanup := newOutboundLockCleanup("import config conditional update wait", taskDone)
	defer cleanup.finish(t)
	cleanup.release(func() { holder.rollback() })
	resultCh := make(chan struct {
		res *ImportResult
		err *ImportError
	}, 1)
	go func() {
		defer close(taskDone)
		res, ierr := (&ImportService{}).Import(req, "admin", "config-wait", "panel.example")
		resultCh <- struct {
			res *ImportResult
			err *ImportError
		}{res, ierr}
	}()
	waiters := outboundLockWaitBlockedBy(t, holder.pid, 1, 10*time.Second)
	w := waiters[0]
	t.Logf("import blocked on config row update: waiter pid=%d holder pid=%d blockers=[%s] object=settings.id=%d query=%q",
		w.pid, holder.pid, w.blockers, configID, w.query)
	if !strings.Contains(w.blockers, fmt.Sprint(holder.pid)) || !strings.Contains(w.query, "settings") || !strings.Contains(strings.ToUpper(w.query), "UPDATE") {
		t.Fatalf("unexpected config wait evidence: %+v configID=%d", w, configID)
	}
	if err := holder.commit(); err != nil {
		t.Fatalf("commit holder config: %v", err)
	}
	got := outboundLockWaitResult(t, resultCh, "import after config holder commit")
	if got.res != nil || got.err == nil || got.err.Code != "DB_ERROR" || !strings.Contains(got.err.Message, "stored base config changed during import") {
		t.Fatalf("blocked config import = %+v / %+v, want changed-config rollback", got.res, got.err)
	}
	after := importSafetySnapshotNow(t, db)
	if after.ConfigValue != concurrent {
		t.Fatalf("config overwritten: got %q want %q", after.ConfigValue, concurrent)
	}
	after.ConfigValue, after.ConfigFound = beforeConfig.ConfigValue, beforeConfig.ConfigFound
	importSafetyAssertUnchanged(t, "PG config wait rollback", beforeConfig, after)
	importSafetyAssertGuardFree(t, "PG config wait rollback")
}

func TestImportCommitFailureClassificationBothBackends(t *testing.T) {
	cases := []string{"rollback-proven", "ack-lost-proven", "unknown-no-proof", "commit-hook-failure"}
	for _, tc := range cases {
		tc := tc
		t.Run(tc, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				importSafetySetLastUpdate(t)
				prevApply := applyImportCore
				prevCommit := importCommit
				prevHook := coreApplyCommitHook
				applyImportCore = nil
				coreApplyCommitHook = nil
				t.Cleanup(func() {
					importCommit = prevCommit
					applyImportCore = prevApply
					coreApplyCommitHook = prevHook
				})
				db, inbound, _ := setupProductionApplyCore(t, nil)
				cfg := &ConfigService{}
				importSafetyStopCore(t, cfg)
				before := importSafetySnapshotNow(t, db)
				req := iv2ImportRequest(inbound.Id, "CMT", "127.0.0.1:1080:u:p")

				switch tc {
				case "rollback-proven":
					importCommit = func(tx *gorm.DB) error { return errors.New("injected-commit-sentinel") }
					_, ierr := (&ImportService{}).Import(req, "admin", "cmt-key", "panel.example")
					if ierr == nil || ierr.Code != "DB_ERROR" || !strings.Contains(ierr.Message, "database commit failed") || strings.Contains(ierr.Message, "sentinel") {
						t.Fatalf("rollback-proven err = %+v", ierr)
					}
					importSafetyAssertUnchanged(t, tc, before, importSafetySnapshotNow(t, db))
				case "ack-lost-proven":
					importCommit = func(tx *gorm.DB) error {
						if err := tx.Commit().Error; err != nil {
							return err
						}
						return errors.New("ack-lost-sentinel")
					}
					res, ierr := (&ImportService{}).Import(req, "admin", "cmt-key", "panel.example")
					if ierr != nil || res == nil || res.Core.ApplyVersion == 0 || res.Core.Status != "pending" {
						t.Fatalf("ack-lost-proven = %+v / %+v", res, ierr)
					}
					after := importSafetySnapshotNow(t, db)
					if after.Clients != before.Clients+1 || after.Batches != before.Batches+1 || after.Bindings != before.Bindings+1 {
						t.Fatalf("ack-lost-proven did not commit exactly one batch: before=%+v after=%+v", before, after)
					}
					if after.LastUpdate == 123 {
						t.Fatal("proven committed import did not advance LastUpdate")
					}
					var batch model.ImportBatch
					if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil || batch.Status != "committed" {
						t.Fatalf("proven batch row = %+v err=%v", batch, err)
					}
					if got := CoreApplyResultOf(res.Core.ApplyVersion); got.State != "pending" {
						t.Fatalf("proven version state = %+v", got)
					}
				case "unknown-no-proof":
					importCommit = func(tx *gorm.DB) error {
						_ = tx.Rollback().Error
						return errors.New("unknown-commit-sentinel")
					}
					_, ierr := (&ImportService{}).Import(req, "admin", "cmt-key", "panel.example")
					if ierr == nil || ierr.Code != "COMMIT_UNCERTAIN" || !strings.Contains(ierr.Message, "could not be confirmed") || strings.Contains(ierr.Message, "sentinel") {
						t.Fatalf("unknown-no-proof err = %+v", ierr)
					}
					importSafetyAssertUnchanged(t, tc, before, importSafetySnapshotNow(t, db))
				case "commit-hook-failure":
					coreApplyCommitHook = func(tx *gorm.DB) error { return errors.New("hook-sentinel password=secret") }
					_, ierr := (&ImportService{}).Import(req, "admin", "cmt-key", "panel.example")
					if ierr == nil || ierr.Code != "DB_ERROR" || strings.Contains(ierr.Message, "secret") || strings.Contains(ierr.Message, "sentinel") {
						t.Fatalf("commit-hook-failure err = %+v", ierr)
					}
					importSafetyAssertUnchanged(t, tc, before, importSafetySnapshotNow(t, db))
				}
				importSafetyAssertGuardFree(t, tc)
			})
		})
	}
}

func TestImportReapplyOwnershipVersionAndOnlinePendingBothBackends(t *testing.T) {
	t.Run("mutated-ownership-and-version", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			prevApply := applyImportCore
			applyImportCore = nil
			t.Cleanup(func() { applyImportCore = prevApply })
			db, inbound, _ := setupProductionApplyCore(t, nil)
			cfg := &ConfigService{}
			importSafetyStopCore(t, cfg)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "OWN", "127.0.0.1:1080:u:p"), "admin", "own-key", "panel.example")
			if ierr != nil || res == nil {
				t.Fatalf("import fixture = %+v / %+v", res, ierr)
			}
			item := res.Items[0]

			// Stable-id/name mismatch: old client remains bound under a new
			// name while a different client takes its stored name.
			if err := db.Model(&model.Client{}).Where("id = ?", item.ClientID).Update("name", item.ClientName+"-renamed").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&model.Client{Name: item.ClientName, Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
				t.Fatal(err)
			}
			before := importSafetySnapshotNow(t, db)
			_, reapplyErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if reapplyErr == nil || reapplyErr.Code != "BATCH_DATA_MISSING" {
				t.Fatalf("mutated ownership Reapply = %+v, want BATCH_DATA_MISSING", reapplyErr)
			}
			importSafetyAssertUnchanged(t, "mutated ownership Reapply", before, importSafetySnapshotNow(t, db))

			// Restore stable ownership, then corrupt persisted version.
			if err := db.Model(&model.Client{}).Where("id = ?", item.ClientID).Update("name", item.ClientName).Error; err != nil {
				t.Fatal(err)
			}
			var extra model.Client
			db.Where("name = ? AND id <> ?", item.ClientName, item.ClientID).Delete(&extra)
			var batchRow model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batchRow).Error; err != nil {
				t.Fatal(err)
			}
			var stored ImportResult
			if err := json.Unmarshal([]byte(batchRow.Result), &stored); err != nil {
				t.Fatal(err)
			}
			stored.Core.ApplyVersion = stored.Core.ApplyVersion + 100
			encoded, _ := json.Marshal(stored)
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).Update("result", string(encoded)).Error; err != nil {
				t.Fatal(err)
			}
			beforeVersion := importSafetySnapshotNow(t, db)
			_, versionErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if versionErr == nil || versionErr.Code != "BATCH_CORRUPT" {
				t.Fatalf("corrupt persisted version Reapply = %+v, want BATCH_CORRUPT", versionErr)
			}
			importSafetyAssertUnchanged(t, "corrupt persisted version Reapply", beforeVersion, importSafetySnapshotNow(t, db))
		})
	})

	t.Run("online-pending-rejected-no-reload", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			prevApply := applyImportCore
			prevHook := coreApplyApplyHook
			applyImportCore = nil
			coreApplyApplyHook = nil
			t.Cleanup(func() {
				applyImportCore = prevApply
				coreApplyApplyHook = prevHook
			})
			db, inbound, _ := setupProductionApplyCore(t, nil)
			cfg := &ConfigService{}
			importSafetyStopCore(t, cfg)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "PEND", "127.0.0.1:1080:u:p"), "admin", "pend-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("import pending fixture = %+v / %+v", res, ierr)
			}
			version := res.Core.ApplyVersion
			if got := CoreApplyResultOf(version); got.State != "pending" {
				t.Fatalf("pending fixture state = %+v", got)
			}
			// Start the core directly from the committed snapshot without
			// marking the pending version applied, simulating an online viewer.
			snapshot, err := loadStartSnapshot("")
			if err != nil {
				t.Fatal(err)
			}
			clearCoreApplyReceipts()
			publishStartSnapshot(snapshot)
			if err := corePtr.Start(snapshot.RawConfig); err != nil {
				t.Fatalf("manual core start: %v", err)
			}
			t.Cleanup(func() { _ = corePtr.Stop() })
			if !corePtr.IsRunning() {
				t.Fatal("manual core not running")
			}
			var hookCalls atomic.Int32
			coreApplyApplyHook = func(version uint64, kind, target string) error {
				hookCalls.Add(1)
				return nil
			}
			boxBefore := corePtr.GetInstance()
			batchBefore, _ := loadImportBatchForSafety(db, res.BatchID)
			stateBefore, _ := loadCoreApplyStateTx(db, false)
			_, reapplyErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if reapplyErr == nil || reapplyErr.Code != "DEPENDENCY_UNAVAILABLE" || !strings.Contains(reapplyErr.Message, "stop the core for maintenance") {
				t.Fatalf("online pending Reapply = %+v, want maintenance rejection", reapplyErr)
			}
			if hookCalls.Load() != 0 || corePtr.GetInstance() != boxBefore {
				t.Fatalf("online pending Reapply applied/reloaded core: hooks=%d boxChanged=%v", hookCalls.Load(), corePtr.GetInstance() != boxBefore)
			}
			batchAfter, _ := loadImportBatchForSafety(db, res.BatchID)
			stateAfter, _ := loadCoreApplyStateTx(db, false)
			if string(batchAfter.Result) != string(batchBefore.Result) || batchAfter.Status != batchBefore.Status || fmt.Sprintf("%+v", stateAfter) != fmt.Sprintf("%+v", stateBefore) {
				t.Fatalf("online pending Reapply mutated batch/state: batch %+v->%+v state %+v->%+v", batchBefore, batchAfter, stateBefore, stateAfter)
			}
			importSafetyAssertGuardFree(t, "online pending Reapply")
			_ = cfg
		})
	})

	t.Run("higher-version-does-not-lie", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			prevApply := applyImportCore
			prevHook := coreApplyApplyHook
			applyImportCore = nil
			coreApplyApplyHook = nil
			t.Cleanup(func() {
				applyImportCore = prevApply
				coreApplyApplyHook = prevHook
			})
			db, inbound, _ := setupProductionApplyCore(t, nil)
			cfg := &ConfigService{}
			importSafetyStopCore(t, cfg)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "HIGH", "127.0.0.1:1080:u:p"), "admin", "high-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("import fixture = %+v / %+v", res, ierr)
			}
			version := res.Core.ApplyVersion
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatal(err)
			}
			state.Version = version + 2
			state.Applied = version - 1
			state.Pending = []coreApplyTask{{Version: version + 2, Req: CoreApplyRequest{ReloadConfig: true, IdentityChanged: true}, Attempts: 1, LastError: "core apply failed"}}
			setCoreApplyOutcome(&state, version, "superseded", 0, "")
			setCoreApplyOutcome(&state, version+2, "failed", 1, "core apply failed")
			if err := saveCoreApplyStateTx(db, state); err != nil {
				t.Fatal(err)
			}
			var hookCalls atomic.Int32
			coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
			pendingRes, pendingErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if pendingErr != nil || pendingRes == nil || pendingRes.Core.Status != "pending" {
				t.Fatalf("higher failed version Reapply = %+v / %+v, want pending (not failed)", pendingRes, pendingErr)
			}
			if hookCalls.Load() != 0 {
				t.Fatalf("superseded Reapply published/retried higher version: hook=%d", hookCalls.Load())
			}
			batchRow, _ := loadImportBatchForSafety(db, res.BatchID)
			if batchRow.Status != "committed" {
				t.Fatalf("higher failed batch status = %q, want committed/pending", batchRow.Status)
			}
			state.Applied = version + 2
			state.Pending = nil
			if err := saveCoreApplyStateTx(db, state); err != nil {
				t.Fatal(err)
			}
			appliedRes, appliedErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if appliedErr != nil || appliedRes == nil || appliedRes.Core.Status != "applied" {
				t.Fatalf("higher applied version Reapply = %+v / %+v, want applied", appliedRes, appliedErr)
			}
			if hookCalls.Load() != 0 {
				t.Fatalf("higher applied Reapply published core: hook=%d", hookCalls.Load())
			}
		})
	})
}

func loadImportBatchForSafety(db *gorm.DB, batchID string) (model.ImportBatch, error) {
	var row model.ImportBatch
	err := db.Where("batch_id = ?", batchID).First(&row).Error
	return row, err
}

func TestImportLegacyVersionZeroReapplyBothBackends(t *testing.T) {
	t.Run("applied-version-zero-read-only", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			prevApply := applyImportCore
			applyImportCore = nil
			t.Cleanup(func() { applyImportCore = prevApply })
			db, inbound, _ := setupProductionApplyCore(t, nil)
			cfg := &ConfigService{}
			importSafetyStopCore(t, cfg)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "LEG", "127.0.0.1:1080:u:p"), "admin", "legacy-applied-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("legacy applied fixture import = %+v / %+v", res, ierr)
			}
			stored := *res
			stored.BatchStatus = "applied"
			stored.Core = ImportCoreStatus{Status: "applied", At: 111, ApplyVersion: 0}
			encoded, err := json.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Updates(map[string]any{"status": "applied", "applied_at": 111, "result": string(encoded)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := cfg.StartCore(); err != nil {
				t.Fatalf("StartCore fixture: %v", err)
			}
			var hookCalls atomic.Int32
			prevHook := coreApplyApplyHook
			coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
			t.Cleanup(func() { coreApplyApplyHook = prevHook })
			boxBefore := corePtr.GetInstance()
			before := importSafetySnapshotNow(t, db)
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr != nil || got == nil || !got.Replayed {
				t.Fatalf("legacy applied Reapply = %+v / %+v", got, replayErr)
			}
			if got.Core.Status != "applied" || got.Core.ApplyVersion != 0 || got.Core.At != 111 || got.BatchStatus != "applied" {
				t.Fatalf("legacy applied result = %+v", got)
			}
			importSafetyAssertUnchanged(t, "legacy applied read-only Reapply", before, importSafetySnapshotNow(t, db))
			if hookCalls.Load() != 0 || corePtr.GetInstance() != boxBefore {
				t.Fatalf("legacy applied Reapply published/replaced Box: hooks=%d boxChanged=%v", hookCalls.Load(), corePtr.GetInstance() != boxBefore)
			}
			importSafetyAssertGuardFree(t, "legacy applied Reapply")

			// Inconsistent historical status must be rejected, not fabricated as applied.
			stored.Core = ImportCoreStatus{Status: "pending", At: 111, ApplyVersion: 0}
			encoded, _ = json.Marshal(stored)
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).Update("result", string(encoded)).Error; err != nil {
				t.Fatal(err)
			}
			beforeInconsistent := importSafetySnapshotNow(t, db)
			_, badErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if badErr == nil || badErr.Code != "BATCH_CORRUPT" || !strings.Contains(badErr.Message, "inconsistent") {
				t.Fatalf("inconsistent legacy applied Reapply = %+v, want BATCH_CORRUPT", badErr)
			}
			importSafetyAssertUnchanged(t, "inconsistent legacy applied Reapply", beforeInconsistent, importSafetySnapshotNow(t, db))
			if hookCalls.Load() != 0 || corePtr.GetInstance() != boxBefore {
				t.Fatal("inconsistent legacy applied Reapply had side effects")
			}
			importSafetyAssertGuardFree(t, "inconsistent legacy applied Reapply")
		})
	})

	t.Run("non-applied-version-zero-rejected-readonly", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			prevApply := applyImportCore
			applyImportCore = nil
			t.Cleanup(func() { applyImportCore = prevApply })
			db, inbound, _ := setupProductionApplyCore(t, nil)
			cfg := &ConfigService{}
			importSafetyStopCore(t, cfg)
			req := iv2ImportRequest(inbound.Id, "LEG0", "127.0.0.1:1080:u:p")
			res, ierr := (&ImportService{}).Import(req, "admin", "legacy-zero-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("legacy zero fixture import = %+v / %+v", res, ierr)
			}
			stored := *res
			stored.BatchStatus = "committed"
			stored.Core = ImportCoreStatus{Status: "pending", ApplyVersion: 0}
			encoded, err := json.Marshal(stored)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Updates(map[string]any{"status": "committed", "applied_at": 0, "result": string(encoded)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := cfg.StartCore(); err != nil {
				t.Fatalf("StartCore fixture: %v", err)
			}
			var hookCalls atomic.Int32
			prevHook := coreApplyApplyHook
			coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
			t.Cleanup(func() { coreApplyApplyHook = prevHook })
			boxBefore := corePtr.GetInstance()
			before := importSafetySnapshotNow(t, db)
			_, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr == nil || replayErr.Code != "BATCH_CORRUPT" || !strings.Contains(replayErr.Message, "legacy batch has no recorded core apply version") || !strings.Contains(replayErr.Message, "do not retry") {
				t.Fatalf("legacy non-applied Reapply = %+v, want BATCH_CORRUPT historical explanation", replayErr)
			}
			importSafetyAssertUnchanged(t, "legacy non-applied Reapply", before, importSafetySnapshotNow(t, db))
			if hookCalls.Load() != 0 || corePtr.GetInstance() != boxBefore {
				t.Fatal("legacy non-applied Reapply published/replaced Box")
			}
			importSafetyAssertGuardFree(t, "legacy non-applied Reapply")

			replayed, replayImportErr := (&ImportService{}).Import(req, "admin", "legacy-zero-key", "panel.example")
			if replayImportErr != nil || replayed == nil || !replayed.Replayed || replayed.BatchID != res.BatchID || replayed.Core.ApplyVersion != 0 {
				t.Fatalf("legacy same-key read-only replay = %+v / %+v", replayed, replayImportErr)
			}
			importSafetyAssertUnchanged(t, "legacy same-key replay", before, importSafetySnapshotNow(t, db))
			if hookCalls.Load() != 0 || corePtr.GetInstance() != boxBefore {
				t.Fatal("legacy same-key replay had side effects")
			}
			if _, forbidden := (&ImportService{}).GetBatch(res.BatchID, "other-admin", "panel.example"); forbidden == nil || forbidden.Code != "BATCH_FORBIDDEN" {
				t.Fatalf("legacy GetBatch cross-actor = %+v, want BATCH_FORBIDDEN", forbidden)
			}
			if _, forbidden := (&ImportService{}).Reapply(res.BatchID, "other-admin", "panel.example"); forbidden == nil || forbidden.Code != "BATCH_FORBIDDEN" {
				t.Fatalf("legacy Reapply cross-actor = %+v, want BATCH_FORBIDDEN", forbidden)
			}
			view, viewErr := (&ImportService{}).GetBatch(res.BatchID, "admin", "panel.example")
			if viewErr != nil || view == nil || view.Status != "committed" || view.Core.ApplyVersion != 0 {
				t.Fatalf("legacy authorized GetBatch = %+v / %+v", view, viewErr)
			}
		})
	})
}
