package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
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

func importSafetySnapshotDiff(before, after importSafetySnapshot) string {
	return fmt.Sprintf("counts old/new clients=%d/%d outbounds=%d/%d bindings=%d/%d batches=%d/%d changes=%d/%d groups=%d/%d members=%d/%d clientInbounds=%d/%d usages=%d/%d configFound=%t/%t configChanged=%t applyStateChanged=%t lastUpdateChanged=%t",
		before.Clients, after.Clients, before.Outbounds, after.Outbounds, before.Bindings, after.Bindings,
		before.Batches, after.Batches, before.Changes, after.Changes, before.Groups, after.Groups,
		before.Members, after.Members, before.ClientInbounds, after.ClientInbounds, before.Usages, after.Usages,
		before.ConfigFound, after.ConfigFound, before.ConfigValue != after.ConfigValue,
		before.ApplyState != after.ApplyState, before.LastUpdate != after.LastUpdate)
}

func importSafetySafeResultSummary(res *ImportResult) string {
	if res == nil {
		return "result=nil"
	}
	linkPresent := res.GroupSubscription.Link != ""
	itemLinkPresent := false
	clientIDPresent := true
	for _, item := range res.Items {
		if item.SubscriptionLink != "" {
			itemLinkPresent = true
		}
		if item.ClientID == 0 {
			clientIDPresent = false
		}
	}
	return fmt.Sprintf("result{batchIdPresent=%t batchStatus=%s valid=%t replayed=%t count=%d items=%d inboundIds=%d coreStatus=%s coreReasonPresent=%t coreErrorPresent=%t applyVersion=%d at=%d linkPresent=%t itemLinkPresent=%t clientIdPresent=%t retryPresent=%t}",
		res.BatchID != "", res.BatchStatus, res.Valid, res.Replayed, res.Count, len(res.Items), len(res.InboundIDs),
		res.Core.Status, res.Core.Reason != "", res.Core.Error != "", res.Core.ApplyVersion, res.Core.At,
		linkPresent, itemLinkPresent, clientIDPresent, res.Retry != "")
}

func importSafetySafeErrorSummary(err *ImportError) string {
	if err == nil {
		return "error=nil"
	}
	return fmt.Sprintf("error{code=%s messageLen=%d batchIdPresent=%t corePresent=%t retryPresent=%t issues=%d}",
		err.Code, len(err.Message), err.BatchID != "", err.Core != nil, err.Retry != "", len(err.Errors))
}

func importSafetySafeBatchSummary(batch *model.ImportBatch) string {
	if batch == nil {
		return "batch=nil"
	}
	return fmt.Sprintf("batch{idPresent=%t batchIdPresent=%t actorPresent=%t groupPresent=%t count=%d status=%s errorPresent=%t resultLen=%d requestLen=%d createdAt=%d appliedAt=%d}",
		batch.Id != 0, batch.BatchId != "", batch.Actor != "", batch.Group != "", batch.Count, batch.Status,
		batch.Error != "", len(batch.Result), len(batch.Request), batch.CreatedAt, batch.AppliedAt)
}

func importSafetySafeViewSummary(view *ImportBatchView) string {
	if view == nil {
		return "view=nil"
	}
	return fmt.Sprintf("view{batchIdPresent=%t actorPresent=%t groupPresent=%t count=%d status=%s coreStatus=%s applyVersion=%d appliedAt=%d requestLen=%d resultPresent=%t}",
		view.BatchID != "", view.Actor != "", view.Group != "", view.Count, view.Status,
		view.Core.Status, view.Core.ApplyVersion, view.AppliedAt, len(view.Request), view.Result != nil)
}

func importSafetySafeStateSummary(state coreApplyState) string {
	pending := make([]string, 0, len(state.Pending))
	for _, task := range state.Pending {
		pending = append(pending, fmt.Sprintf("{version=%d attempts=%d errorPresent=%t}", task.Version, task.Attempts, task.LastError != ""))
	}
	return fmt.Sprintf("state{version=%d applied=%d pending=%v outcomes=%d}", state.Version, state.Applied, pending, len(state.Outcomes))
}

func importSafetyAssertUnchanged(t *testing.T, label string, before, after importSafetySnapshot) {
	t.Helper()
	if before != after {
		t.Fatalf("%s left residue: %s", label, importSafetySnapshotDiff(before, after))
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

		// Online import applies hot without replacing the Box.
		boxBefore := corePtr.GetInstance()
		res, ierr := (&ImportService{}).Import(req, "admin", "imp-online", "panel.example")
		if ierr != nil || res == nil || !res.Valid || res.Replayed {
			t.Fatalf("online import = %+v / %+v", res, ierr)
		}
		if res.Core.Status != "applied" || res.Core.ApplyVersion == 0 || res.Count != 1 {
			t.Fatalf("online import result = %+v", res)
		}
		if corePtr.GetInstance() != boxBefore {
			t.Fatal("online import replaced the Box")
		}
		afterOnline := importSafetySnapshotNow(t, db)
		if afterOnline.Clients != before.Clients+1 || afterOnline.Outbounds != before.Outbounds+1 || afterOnline.Bindings != before.Bindings+1 || afterOnline.Batches != before.Batches+1 || afterOnline.Changes != before.Changes+1 {
			t.Fatalf("online import created unexpected rows: before=%+v after=%+v", before, afterOnline)
		}
		importSafetyAssertGuardFree(t, "online import")
		if got := routeGuardProbe(t, inboundPort, findImportClient(t, db, res.Items[0].ClientName).UUID, echoPort, "imp-probe"); got != "EXIT-IMP-A" {
			t.Fatalf("online imported client probe = %q, want EXIT-IMP-A", got)
		}

		// A committed import while lifecycleMu is held stays pending and drains later.
		importSafetyStopCore(t, cfg)
		reqBusy := iv2ImportRequest(inbound.Id, "IMPB", fmt.Sprintf("127.0.0.1:%d:imp-user-a:imp-pass-a", exitAPort))
		beforeBusy := importSafetySnapshotNow(t, db)
		lifecycleMu.Lock()
		busyRes, busyErr := func() (*ImportResult, *ImportError) {
			defer lifecycleMu.Unlock()
			return (&ImportService{}).Import(reqBusy, "admin", "imp-busy", "panel.example")
		}()
		if busyErr != nil || busyRes == nil || busyRes.Core.Status != "pending" {
			t.Fatalf("busy import = %+v / %+v, want pending success", busyRes, busyErr)
		}
		afterBusy := importSafetySnapshotNow(t, db)
		if afterBusy.Clients != beforeBusy.Clients+1 || afterBusy.Outbounds != beforeBusy.Outbounds+1 || afterBusy.Bindings != beforeBusy.Bindings+1 || afterBusy.Batches != beforeBusy.Batches+1 || afterBusy.Changes != beforeBusy.Changes+1 {
			t.Fatalf("busy import created unexpected rows: before=%+v after=%+v", beforeBusy, afterBusy)
		}
		importSafetyAssertGuardFree(t, "busy import")

		// Stopped import persists a pending positive-version batch and drains on StartCore.
		beforeStopped := importSafetySnapshotNow(t, db)
		reqStopped := iv2ImportRequest(inbound.Id, "IMPC", fmt.Sprintf("127.0.0.1:%d:imp-user-a:imp-pass-a", exitAPort))
		res, ierr = (&ImportService{}).Import(reqStopped, "admin", "imp-stopped", "panel.example")
		if ierr != nil || res == nil || !res.Valid || res.Replayed {
			t.Fatalf("stopped import = %+v / %+v", res, ierr)
		}
		if res.Core.Status != "pending" || res.Core.ApplyVersion == 0 || res.BatchStatus != "committed" || res.Count != 1 {
			t.Fatalf("stopped import result = %+v", res)
		}
		afterImport := importSafetySnapshotNow(t, db)
		if afterImport.Clients != beforeStopped.Clients+1 || afterImport.Outbounds != beforeStopped.Outbounds+1 || afterImport.Bindings != beforeStopped.Bindings+1 || afterImport.Batches != beforeStopped.Batches+1 || afterImport.Changes != beforeStopped.Changes+1 {
			t.Fatalf("stopped import created unexpected rows: before=%+v after=%+v", beforeStopped, afterImport)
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
		if got := routeGuardProbe(t, inboundPort, findImportClient(t, db, res.Items[0].ClientName).UUID, echoPort, "imp-stopped-probe"); got != "EXIT-IMP-A" {
			t.Fatalf("stopped imported client probe = %q, want EXIT-IMP-A", got)
		}
		if hitsA.Load() == 0 {
			t.Fatal("imported client did not reach mock exit")
		}
		if got := routeGuardProbe(t, inboundPort, bob.UUID, echoPort, "bob"); got != "bob!" {
			t.Fatalf("bob probe = %q, want bob!", got)
		}

		boxBefore = corePtr.GetInstance()
		luBefore := atomic.LoadInt64(&LastUpdate)
		beforeReplay := importSafetySnapshotNow(t, db)
		replayed, replayErr := (&ImportService{}).Import(reqStopped, "admin", "imp-stopped", "panel.example")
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
			if err := corePtr.StartWithInboundOrigins(snapshot.RawConfig, snapshot.ProxyAuthOwners, snapshot.VLESSOrigins); err != nil {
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
			got, reapplyErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if reapplyErr != nil || got == nil || got.Core.Status != "applied" || got.Core.ApplyVersion != version {
				t.Fatalf("online pending Reapply = %+v / %+v, want applied", got, reapplyErr)
			}
			if hookCalls.Load() == 0 || corePtr.GetInstance() != boxBefore || !corePtr.IsRunning() {
				t.Fatalf("online pending Reapply hooks=%d boxChanged=%v running=%v", hookCalls.Load(), corePtr.GetInstance() != boxBefore, corePtr.IsRunning())
			}
			batchAfter, _ := loadImportBatchForSafety(db, res.BatchID)
			stateAfter, _ := loadCoreApplyStateTx(db, false)
			if batchAfter.Status != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied < version {
				t.Fatalf("online pending Reapply batch=%+v state=%+v", batchAfter.Status, stateAfter)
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
			legacyReq := iv2ImportRequest(inbound.Id, "LEG", "127.0.0.1:1080:u:p")
			res, ierr := (&ImportService{}).Import(legacyReq, "admin", "legacy-applied-key", "panel.example")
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
			var legacyBatch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&legacyBatch).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Updates(map[string]any{"status": "applied", "applied_at": 111, "result": string(encoded), "request": importSafetyStripOutboundIDs(t, legacyBatch.Request)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := cfg.StartCore(); err != nil {
				t.Fatalf("StartCore fixture: %v", err)
			}
			// Legitimate legacy applied records without outbound-id evidence remain
			// readable and replayable without side effects.
			legacyReplay, legacyReplayErr := (&ImportService{}).Import(legacyReq, "admin", "legacy-applied-key", "panel.example")
			if legacyReplayErr != nil || legacyReplay == nil || !legacyReplay.Replayed || legacyReplay.Core.Status != "applied" || legacyReplay.Core.ApplyVersion != 0 {
				t.Fatalf("legacy applied replay: %s / %s", importSafetySafeResultSummary(legacyReplay), importSafetySafeErrorSummary(legacyReplayErr))
			}
			if legacyView, legacyViewErr := (&ImportService{}).GetBatch(res.BatchID, "admin", "panel.example"); legacyViewErr != nil || legacyView == nil || legacyView.Result == nil || legacyView.Core.Status != "applied" || legacyView.Core.ApplyVersion != 0 {
				t.Fatalf("legacy applied GetBatch: %s / %s", importSafetySafeViewSummary(legacyView), importSafetySafeErrorSummary(legacyViewErr))
			}
			var hookCalls atomic.Int32
			prevHook := coreApplyApplyHook
			coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
			t.Cleanup(func() { coreApplyApplyHook = prevHook })
			boxBefore := corePtr.GetInstance()
			before := importSafetySnapshotNow(t, db)
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr != nil || got == nil || !got.Replayed {
				t.Fatalf("legacy applied Reapply: %s / %s", importSafetySafeResultSummary(got), importSafetySafeErrorSummary(replayErr))
			}
			if got.Core.Status != "applied" || got.Core.ApplyVersion != 0 || got.Core.At != 111 || got.BatchStatus != "applied" {
				t.Fatalf("legacy applied result: %s", importSafetySafeResultSummary(got))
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
				t.Fatalf("inconsistent legacy applied Reapply = %s, want BATCH_CORRUPT", importSafetySafeErrorSummary(badErr))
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
			var legacyBatch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&legacyBatch).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Updates(map[string]any{"status": "committed", "applied_at": 0, "result": string(encoded), "request": importSafetyStripOutboundIDs(t, legacyBatch.Request)}).Error; err != nil {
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

func importSafetyStoppedSetup(t *testing.T) (*gorm.DB, *model.Inbound, *ConfigService) {
	t.Helper()
	prevApply := applyImportCore
	applyImportCore = nil
	t.Cleanup(func() { applyImportCore = prevApply })
	db, inbound, _ := setupProductionApplyCore(t, nil)
	cfg := &ConfigService{}
	importSafetyStopCore(t, cfg)
	return db, inbound, cfg
}

func importSafetyStripOutboundIDs(t *testing.T, request string) string {
	t.Helper()
	if strings.TrimSpace(request) == "" {
		return request
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(request), &obj); err != nil {
		t.Fatalf("decode batch request: %v", err)
	}
	delete(obj, "outboundIds")
	encoded, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestImportReapplyAppliedRequiresPersistedConfirmationBothBackends(t *testing.T) {
	for _, mode := range []string{"pending", "failed"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				importSafetySetLastUpdate(t)
				db, inbound, _ := importSafetyStoppedSetup(t)
				res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "FALSE", "127.0.0.1:1080:u:p"), "admin", "false-applied-"+mode, "panel.example")
				if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
					t.Fatalf("fixture import = %+v / %+v", res, ierr)
				}
				version := res.Core.ApplyVersion
				state, err := loadCoreApplyStateTx(db, false)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "failed" {
					found := false
					for i := range state.Pending {
						if state.Pending[i].Version == version {
							state.Pending[i].Attempts = 2
							state.Pending[i].LastError = "core apply failed"
							found = true
						}
					}
					if !found {
						t.Fatalf("pending task version %d missing: %+v", version, state.Pending)
					}
					setCoreApplyOutcome(&state, version, "failed", 2, "core apply failed")
					if err := saveCoreApplyStateTx(db, state); err != nil {
						t.Fatal(err)
					}
				}
				var batch model.ImportBatch
				if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
					t.Fatal(err)
				}
				var stored ImportResult
				if err := json.Unmarshal([]byte(batch.Result), &stored); err != nil {
					t.Fatal(err)
				}
				stored.BatchStatus = "applied"
				stored.Core = ImportCoreStatus{Status: "applied", At: 777, ApplyVersion: version}
				encoded, _ := json.Marshal(stored)
				if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
					Updates(map[string]any{"status": "applied", "applied_at": 777, "result": string(encoded)}).Error; err != nil {
					t.Fatal(err)
				}
				var hookCalls atomic.Int32
				prevHook := coreApplyApplyHook
				coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
				t.Cleanup(func() { coreApplyApplyHook = prevHook })
				before := importSafetySnapshotNow(t, db)
				got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
				if got != nil || replayErr == nil || replayErr.Code != "BATCH_CORRUPT" || !strings.Contains(replayErr.Message, "confirm") {
					t.Fatalf("batch self-applied %s Reapply = %+v / %+v, want BATCH_CORRUPT confirmation error", mode, got, replayErr)
				}
				importSafetyAssertUnchanged(t, "self-applied "+mode+" Reapply", before, importSafetySnapshotNow(t, db))
				if hookCalls.Load() != 0 || corePtr.IsRunning() {
					t.Fatalf("self-applied %s Reapply had side effects: hooks=%d running=%v", mode, hookCalls.Load(), corePtr.IsRunning())
				}
				importSafetyAssertGuardFree(t, "self-applied "+mode+" Reapply")
			})
		})
	}
}

func TestImportReapplyResultIntegrityAndOutboundIdentityBothBackends(t *testing.T) {
	t.Run("batchid-count-empty-items", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "INT", "127.0.0.1:1080:u:p"), "admin", "integrity-key", "panel.example")
			if ierr != nil || res == nil || res.Count != 1 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			loadStored := func() (model.ImportBatch, ImportResult) {
				t.Helper()
				var batch model.ImportBatch
				if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
					t.Fatal(err)
				}
				var stored ImportResult
				if err := json.Unmarshal([]byte(batch.Result), &stored); err != nil {
					t.Fatal(err)
				}
				return batch, stored
			}
			store := func(stored ImportResult, updates ...map[string]any) {
				t.Helper()
				encoded, _ := json.Marshal(stored)
				vals := map[string]any{"result": string(encoded)}
				for _, u := range updates {
					for k, v := range u {
						vals[k] = v
					}
				}
				if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).Updates(vals).Error; err != nil {
					t.Fatal(err)
				}
			}
			originalBatch, originalResult := loadStored()

			// Empty result BatchID must not bypass identity validation.
			bad := originalResult
			bad.BatchID = ""
			store(bad)
			before := importSafetySnapshotNow(t, db)
			if _, err := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example"); err == nil || err.Code != "BATCH_CORRUPT" {
				t.Fatalf("empty result BatchID Reapply = %+v, want BATCH_CORRUPT", err)
			}
			importSafetyAssertUnchanged(t, "empty result BatchID", before, importSafetySnapshotNow(t, db))

			// Count must agree with both the row and the stored items.
			bad = originalResult
			bad.Count = 2
			store(bad)
			before = importSafetySnapshotNow(t, db)
			if _, err := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example"); err == nil || err.Code != "BATCH_CORRUPT" {
				t.Fatalf("result count mismatch Reapply = %+v, want BATCH_CORRUPT", err)
			}
			importSafetyAssertUnchanged(t, "result count mismatch", before, importSafetySnapshotNow(t, db))

			// Non-empty historical batch with cleared Items must not skip checks.
			empty := originalResult
			empty.Count = 0
			empty.Items = []ImportItem{}
			store(empty, map[string]any{"count": 0})
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).Update("count", originalBatch.Count).Error; err != nil {
				t.Fatal(err)
			}
			before = importSafetySnapshotNow(t, db)
			if _, err := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example"); err == nil || err.Code != "BATCH_CORRUPT" {
				t.Fatalf("nonempty batch empty items Reapply = %+v, want BATCH_CORRUPT", err)
			}
			importSafetyAssertUnchanged(t, "nonempty batch empty items", before, importSafetySnapshotNow(t, db))
			importSafetyAssertGuardFree(t, "result integrity checks")
		})
	})

	t.Run("swapped-outbound-id-same-tag", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "SWAP", "127.0.0.1:1080:u:p"), "admin", "swap-id-key", "panel.example")
			if ierr != nil || res == nil || len(res.Items) != 1 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			item := res.Items[0]
			var binding model.ClientEgressBinding
			if err := db.Where("client_id = ?", item.ClientID).First(&binding).Error; err != nil {
				t.Fatal(err)
			}
			var oldOut model.Outbound
			if err := db.Where("id = ?", binding.OutboundId).First(&oldOut).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Delete(&oldOut).Error; err != nil {
				t.Fatal(err)
			}
			newOut := model.Outbound{Type: oldOut.Type, Tag: oldOut.Tag, Options: oldOut.Options}
			if err := db.Create(&newOut).Error; err != nil {
				t.Fatal(err)
			}
			if newOut.Id == oldOut.Id {
				t.Fatalf("replacement outbound reused id %d", oldOut.Id)
			}
			if err := db.Create(&model.ClientEgressBinding{ClientId: item.ClientID, OutboundId: newOut.Id, CreatedAt: time.Now().Unix()}).Error; err != nil {
				t.Fatal(err)
			}
			var hookCalls atomic.Int32
			prevHook := coreApplyApplyHook
			coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
			t.Cleanup(func() { coreApplyApplyHook = prevHook })
			before := importSafetySnapshotNow(t, db)
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if got != nil || replayErr == nil || replayErr.Code != "BATCH_DATA_MISSING" || !strings.Contains(replayErr.Message, "outbound identity") {
				t.Fatalf("same-tag different-ID Reapply = %+v / %+v, want BATCH_DATA_MISSING outbound identity", got, replayErr)
			}
			importSafetyAssertUnchanged(t, "same-tag different-ID Reapply", before, importSafetySnapshotNow(t, db))
			if hookCalls.Load() != 0 || corePtr.IsRunning() {
				t.Fatal("same-tag different-ID Reapply had core side effects")
			}
			importSafetyAssertGuardFree(t, "same-tag different-ID Reapply")
		})
	})

	t.Run("historical-missing-outbound-evidence", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "HIST", "127.0.0.1:1080:u:p"), "admin", "historical-key", "panel.example")
			if ierr != nil || res == nil {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Update("request", importSafetyStripOutboundIDs(t, batch.Request)).Error; err != nil {
				t.Fatal(err)
			}
			var hookCalls atomic.Int32
			prevHook := coreApplyApplyHook
			coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
			t.Cleanup(func() { coreApplyApplyHook = prevHook })
			before := importSafetySnapshotNow(t, db)
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if got != nil || replayErr == nil || replayErr.Code != "BATCH_DATA_MISSING" || !strings.Contains(replayErr.Message, "outbound identity") || !strings.Contains(replayErr.Message, "manually") {
				t.Fatalf("historical missing outbound evidence Reapply = %+v / %+v, want manual-verification BATCH_DATA_MISSING", got, replayErr)
			}
			importSafetyAssertUnchanged(t, "historical missing outbound evidence", before, importSafetySnapshotNow(t, db))
			if hookCalls.Load() != 0 || corePtr.IsRunning() {
				t.Fatal("historical missing outbound evidence Reapply had side effects")
			}
			importSafetyAssertGuardFree(t, "historical missing outbound evidence")
		})
	})

	t.Run("applied-positive-readonly-missing-id-evidence", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, cfg := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "HRO", "127.0.0.1:1080:u:p"), "admin", "historical-readonly-key", "panel.example")
			if ierr != nil || res == nil {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			version := res.Core.ApplyVersion
			if err := cfg.StartCore(); err != nil {
				t.Fatalf("StartCore fixture: %v", err)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			var stored ImportResult
			if err := json.Unmarshal([]byte(batch.Result), &stored); err != nil {
				t.Fatal(err)
			}
			stored.BatchStatus = "applied"
			stored.Core = ImportCoreStatus{Status: "applied", At: 456, ApplyVersion: version}
			encoded, _ := json.Marshal(stored)
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Updates(map[string]any{"status": "applied", "applied_at": 456, "result": string(encoded), "request": importSafetyStripOutboundIDs(t, batch.Request)}).Error; err != nil {
				t.Fatal(err)
			}
			var hookCalls atomic.Int32
			prevHook := coreApplyApplyHook
			coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
			t.Cleanup(func() { coreApplyApplyHook = prevHook })
			boxBefore := corePtr.GetInstance()
			before := importSafetySnapshotNow(t, db)
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr != nil || got == nil || !got.Replayed || got.Core.Status != "applied" || got.Core.ApplyVersion != version || got.Core.At != 456 {
				t.Fatalf("applied historical missing-ID read-only Reapply = %+v / %+v", got, replayErr)
			}
			importSafetyAssertUnchanged(t, "applied historical missing-ID read-only Reapply", before, importSafetySnapshotNow(t, db))
			if hookCalls.Load() != 0 || corePtr.GetInstance() != boxBefore {
				t.Fatal("applied historical missing-ID Reapply had side effects")
			}
			importSafetyAssertGuardFree(t, "applied historical missing-ID Reapply")
		})
	})
}

func TestImportReapplyColdStartAndBlockedStatesBothBackends(t *testing.T) {
	t.Run("pending-reapply-cold-starts", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "COLD", "127.0.0.1:1080:u:p"), "admin", "cold-key", "panel.example")
			if ierr != nil || res == nil || res.Core.Status != "pending" || res.Core.ApplyVersion == 0 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			if corePtr.IsRunning() {
				t.Fatal("fixture core should be stopped")
			}
			version := res.Core.ApplyVersion
			var reloadCalls atomic.Int32
			prevHook := coreApplyApplyHook
			coreApplyApplyHook = func(version uint64, kind, target string) error {
				if kind == "reload_config" {
					reloadCalls.Add(1)
				}
				return nil
			}
			t.Cleanup(func() { coreApplyApplyHook = prevHook })
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr != nil || got == nil || !got.Replayed || got.Core.Status != "applied" || got.Core.ApplyVersion != version {
				t.Fatalf("pending explicit Reapply = %+v / %+v", got, replayErr)
			}
			if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
				t.Fatal("explicit Reapply did not cold-start real core Box")
			}
			if reloadCalls.Load() != 0 {
				t.Fatalf("cold-start Reapply used reload_config %d times, want 0", reloadCalls.Load())
			}
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil || len(state.Pending) != 0 || state.Applied < version {
				t.Fatalf("state after cold-start Reapply = %+v err=%v", state, err)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil || batch.Status != "applied" {
				t.Fatalf("batch after cold-start Reapply = %+v err=%v", batch, err)
			}
			boxBefore := corePtr.GetInstance()
			beforeRepeat := importSafetySnapshotNow(t, db)
			repeat, repeatErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if repeatErr != nil || repeat == nil || repeat.Core.Status != "applied" || repeat.Core.ApplyVersion != version || corePtr.GetInstance() != boxBefore || reloadCalls.Load() != 0 {
				t.Fatalf("repeat Reapply = %+v err=%+v boxChanged=%v reloads=%d", repeat, repeatErr, corePtr.GetInstance() != boxBefore, reloadCalls.Load())
			}
			importSafetyAssertUnchanged(t, "repeat Reapply", beforeRepeat, importSafetySnapshotNow(t, db))
			importSafetyAssertGuardFree(t, "cold-start Reapply")
		})
	})

	t.Run("failed-reapply-cold-starts", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "FCOLD", "127.0.0.1:1080:u:p"), "admin", "failed-cold-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			version := res.Core.ApplyVersion
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatal(err)
			}
			for i := range state.Pending {
				if state.Pending[i].Version == version {
					state.Pending[i].Attempts = maxCoreApplyTries
					state.Pending[i].LastError = "core apply failed"
				}
			}
			setCoreApplyOutcome(&state, version, "failed", maxCoreApplyTries, "core apply failed")
			if err := saveCoreApplyStateTx(db, state); err != nil {
				t.Fatal(err)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			stored := *res
			stored.BatchStatus = "apply_failed"
			stored.Core = ImportCoreStatus{Status: "failed", Error: "core apply failed", ApplyVersion: version}
			encoded, _ := json.Marshal(stored)
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Updates(map[string]any{"status": "apply_failed", "error": "core apply failed", "result": string(encoded)}).Error; err != nil {
				t.Fatal(err)
			}
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr != nil || got == nil || !got.Replayed || got.Core.Status != "applied" || got.Core.ApplyVersion != version {
				t.Fatalf("failed explicit Reapply = %+v / %+v", got, replayErr)
			}
			if !corePtr.IsRunning() || corePtr.GetInstance() == nil {
				t.Fatal("failed explicit Reapply did not cold-start real core")
			}
			stateAfter, err := loadCoreApplyStateTx(db, false)
			if err != nil || len(stateAfter.Pending) != 0 || stateAfter.Applied < version {
				t.Fatalf("state after failed cold-start Reapply = %+v err=%v", stateAfter, err)
			}
			importSafetyAssertGuardFree(t, "failed cold-start Reapply")
		})
	})

	t.Run("blocked-state-feedback-and-unrelated-budget", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, cfg := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "BLOCK", "127.0.0.1:1080:u:p"), "admin", "blocked-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			version := res.Core.ApplyVersion
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatal(err)
			}
			// Our batch is failed and an unrelated higher task has consumed 2 retries.
			for i := range state.Pending {
				if state.Pending[i].Version == version {
					state.Pending[i].Attempts = 1
					state.Pending[i].LastError = "our failure"
				}
			}
			unrelatedVersion := version + 1
			state.Version = unrelatedVersion
			state.Pending = append(state.Pending, coreApplyTask{
				Version:  unrelatedVersion,
				Req:      CoreApplyRequest{ReloadConfig: true},
				Attempts: 2, LastError: "unrelated failure",
			})
			setCoreApplyOutcome(&state, version, "failed", 1, "our failure")
			setCoreApplyOutcome(&state, unrelatedVersion, "failed", 2, "unrelated failure")
			if err := saveCoreApplyStateTx(db, state); err != nil {
				t.Fatal(err)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			stored := *res
			stored.BatchStatus = "apply_failed"
			stored.Core = ImportCoreStatus{Status: "failed", Error: "our failure", ApplyVersion: version}
			encoded, _ := json.Marshal(stored)
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Updates(map[string]any{"status": "apply_failed", "error": "our failure", "result": string(encoded)}).Error; err != nil {
				t.Fatal(err)
			}
			if err := cfg.SetMaintenance(true); err != nil {
				t.Fatalf("maintenance on: %v", err)
			}
			before := importSafetySnapshotNow(t, db)
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr != nil || got == nil || got.Core.Status != "skipped" || !strings.Contains(got.Core.Reason, "maintenance") {
				t.Fatalf("maintenance Reapply = %+v / %+v, want skipped maintenance", got, replayErr)
			}
			stateAfter, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatal(err)
			}
			if stateAfter.Pending[0].Attempts != 1 || stateAfter.Pending[0].LastError != "our failure" || stateAfter.Pending[1].Attempts != 2 || stateAfter.Pending[1].LastError != "unrelated failure" {
				t.Fatalf("Reapply reset unrelated retry budget: %+v", stateAfter.Pending)
			}
			importSafetyAssertUnchanged(t, "maintenance Reapply skipped state", before, importSafetySnapshotNow(t, db))
			if corePtr.IsRunning() {
				t.Fatal("maintenance Reapply started core")
			}
			// Leave maintenance without starting core; failed tasks remain untouched for the cooldown probe.
			if err := (&SettingService{}).SetMaintenance(false); err != nil {
				t.Fatalf("clear maintenance setting: %v", err)
			}
			// Uninitialized core feedback (guard allowed with nil core and after lifecycle free).
			prevCore := corePtr
			corePtr = nil
			t.Cleanup(func() { corePtr = prevCore })
			got, replayErr = (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr != nil || got == nil || got.Core.Status != "skipped" || !strings.Contains(got.Core.Reason, "not initialized") {
				t.Fatalf("uninitialized Reapply = %+v / %+v, want skipped uninitialized", got, replayErr)
			}
			if corePtr != nil {
				t.Fatal("uninitialized feedback changed core pointer")
			}
			importSafetyAssertGuardFree(t, "blocked-state Reapply")
		})
	})

	t.Run("busy-and-mark-failure-feedback", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "BUSY", "127.0.0.1:1080:u:p"), "admin", "busy-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			version := res.Core.ApplyVersion
			lifecycleMu.Lock()
			busyRes, busyErr := func() (*ImportResult, *ImportError) {
				defer lifecycleMu.Unlock()
				return (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			}()
			if busyRes != nil || busyErr == nil || busyErr.Code != "DEPENDENCY_UNAVAILABLE" || !strings.Contains(busyErr.Message, "lifecycle is busy") {
				t.Fatalf("busy Reapply = %+v / %+v", busyRes, busyErr)
			}
			if corePtr.IsRunning() {
				t.Fatal("busy Reapply started core")
			}
			var hookHits atomic.Int32
			prevMark := coreApplyMarkAppliedHook
			coreApplyMarkAppliedHook = func(tx *gorm.DB) error {
				hookHits.Add(1)
				return errors.New("mark-registration-sentinel")
			}
			t.Cleanup(func() { coreApplyMarkAppliedHook = prevMark })
			before := importSafetySnapshotNow(t, db)
			got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
			if replayErr == nil || replayErr.Code != "CORE_APPLY_FAILED" || strings.Contains(replayErr.Message, "sentinel") {
				t.Fatalf("mark registration failure Reapply = %+v / %+v, want sanitized CORE_APPLY_FAILED", got, replayErr)
			}
			if hookHits.Load() == 0 {
				t.Fatal("coreApplyMarkAppliedHook was not hit by Reapply cold start")
			}
			state, err := loadCoreApplyStateTx(db, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Pending) == 0 || state.Applied >= version {
				t.Fatalf("mark failure fake-applied state = %+v", state)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			if batch.Status == "applied" {
				t.Fatalf("mark failure batch reported applied: %+v", batch)
			}
			_ = before
			if !corePtr.IsRunning() {
				// Core may have been started before registration failed; either truthful state is fine,
				// but no applied claim may be persisted.
				t.Log("mark failure left core stopped after start error")
			}
			importSafetyAssertGuardFree(t, "mark failure Reapply")
		})
	})
}

func TestImportReapplyOnlineRejectedPreservesBoxAndLongStreamBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevApply := applyImportCore
		applyImportCore = nil
		t.Cleanup(func() { applyImportCore = prevApply })
		db, inbound, inboundPort := setupProductionApplyCore(t, map[string]any{"multiplex": map[string]any{"enabled": true}})
		cfg := &ConfigService{}
		base := iv2BaseStoredConfig(t)
		base["route"] = map[string]any{"final": "direct"}
		baseJSON, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		if _, saveErr := cfg.Save("config", "edit", baseJSON, "", "admin", "panel.example"); saveErr != nil {
			t.Fatalf("save base route: %v", saveErr)
		}
		echoPort := iv306aStartEcho(t)
		bob := saveVLESSClientMany(t, "reapply-bob", "c3c3c3c3-c3c3-43c3-83c3-c3c3c3c3c333", []uint{inbound.Id})
		importSafetyStopCore(t, cfg)
		res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "ONL", "127.0.0.1:1080:u:p"), "admin", "online-reapply-key", "panel.example")
		if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
			t.Fatalf("fixture import = %+v / %+v", res, ierr)
		}
		// Start the real Box directly from committed snapshot without applying
		// the pending version, creating an online pending batch.
		snapshot, err := loadStartSnapshot("")
		if err != nil {
			t.Fatal(err)
		}
		clearCoreApplyReceipts()
		publishStartSnapshot(snapshot)
		if err := corePtr.StartWithInboundOrigins(snapshot.RawConfig, snapshot.ProxyAuthOwners, snapshot.VLESSOrigins); err != nil {
			t.Fatalf("manual core start: %v", err)
		}
		t.Cleanup(func() { _ = corePtr.Stop() })
		if !corePtr.IsRunning() {
			t.Fatal("manual core not running")
		}
		socksPort := startApplySmuxClient(t, inboundPort, bob.UUID)
		conn := iv306aOpenSocks(t, socksPort, echoPort)
		if line, err := routeOutboundStreamExchange(t, conn, "before"); err != nil || line != "before!" {
			t.Fatalf("bob long stream before Reapply = %q err=%v", line, err)
		}
		var hookCalls atomic.Int32
		prevHook := coreApplyApplyHook
		coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
		t.Cleanup(func() { coreApplyApplyHook = prevHook })
		boxBefore := corePtr.GetInstance()
		got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if replayErr != nil || got == nil || got.Core.Status != "applied" || got.Core.ApplyVersion != res.Core.ApplyVersion {
			t.Fatalf("online Reapply = %+v / %+v, want hot applied", got, replayErr)
		}
		if corePtr.GetInstance() != boxBefore || !corePtr.IsRunning() {
			t.Fatal("online Reapply replaced or stopped original Box")
		}
		if line, err := routeOutboundStreamExchange(t, conn, "after"); err != nil || line != "after!" {
			t.Fatalf("bob long stream after hot Reapply = %q err=%v", line, err)
		}
		if hookCalls.Load() == 0 {
			t.Fatal("online Reapply executed no apply hooks")
		}
		batchAfter, _ := loadImportBatchForSafety(db, res.BatchID)
		stateAfter, _ := loadCoreApplyStateTx(db, false)
		if batchAfter.Status != "applied" || len(stateAfter.Pending) != 0 || stateAfter.Applied < res.Core.ApplyVersion {
			t.Fatalf("online Reapply batch=%+v state=%+v", batchAfter.Status, stateAfter)
		}
		importSafetyAssertGuardFree(t, "online Reapply")
	})
}

func TestImportRecordStatusRacesAndEnrichmentSafetyBothBackends(t *testing.T) {
	t.Run("late-pending-failed-cannot-downgrade-applied", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "RACE", "127.0.0.1:1080:u:p"), "admin", "record-race-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			version := res.Core.ApplyVersion
			loadSnapshot := func() (model.ImportBatch, ImportResult) {
				t.Helper()
				var b model.ImportBatch
				if err := db.Where("batch_id = ?", res.BatchID).First(&b).Error; err != nil {
					t.Fatal(err)
				}
				var r ImportResult
				if err := json.Unmarshal([]byte(b.Result), &r); err != nil {
					t.Fatal(err)
				}
				return b, r
			}
			// Capture three independent old snapshots before any status write.
			applyBatch, applyRes := loadSnapshot()
			oldPendingBatch, oldPendingRes := loadSnapshot()
			oldFailedBatch, oldFailedRes := loadSnapshot()
			if err := (&ConfigService{}).StartCore(); err != nil {
				t.Fatalf("StartCore fixture: %v", err)
			}
			if recErr := (&ImportService{}).recordImportCoreStatus(&applyBatch, &applyRes, ImportCoreStatus{Status: "applied", At: 888, ApplyVersion: version}); recErr != nil {
				t.Fatalf("record applied: %+v", recErr)
			}
			var appliedRow model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&appliedRow).Error; err != nil {
				t.Fatal(err)
			}
			if appliedRow.Status != "applied" || appliedRow.AppliedAt != 888 {
				t.Fatalf("applied row = %+v", appliedRow)
			}
			// Two independent old snapshots race against the applied row.
			if err := (&ImportService{}).recordImportCoreStatus(&oldPendingBatch, &oldPendingRes, ImportCoreStatus{Status: "pending", Reason: "late pending", ApplyVersion: version}); err != nil {
				t.Fatalf("late pending record status err = %+v", err)
			}
			var afterPending model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&afterPending).Error; err != nil {
				t.Fatal(err)
			}
			if afterPending.Status != "applied" || afterPending.AppliedAt != 888 || afterPending.Result != appliedRow.Result {
				t.Fatalf("late pending downgraded applied row: before=%+v after=%+v", appliedRow, afterPending)
			}
			if err := (&ImportService{}).recordImportCoreStatus(&oldFailedBatch, &oldFailedRes, ImportCoreStatus{Status: "failed", Error: "late failed", ApplyVersion: version}); err != nil {
				t.Fatalf("late failed record status err = %+v", err)
			}
			var afterFailed model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&afterFailed).Error; err != nil {
				t.Fatal(err)
			}
			if afterFailed.Status != "applied" || afterFailed.AppliedAt != 888 || afterFailed.Result != appliedRow.Result || strings.Contains(afterFailed.Result, "late failed") {
				t.Fatalf("late failed downgraded applied row: before=%+v after=%+v", appliedRow, afterFailed)
			}
		})
	})

	t.Run("enriched-links-not-persisted", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "LINK", "127.0.0.1:1080:u:p"), "admin", "enrich-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			var stored ImportResult
			if err := json.Unmarshal([]byte(batch.Result), &stored); err != nil {
				t.Fatal(err)
			}
			stored.GroupSubscription.Link = "https://secret-link.invalid/g/token-secret"
			if len(stored.Items) > 0 {
				stored.Items[0].SubscriptionLink = "https://secret-link.invalid/c/token-secret"
			}
			if recErr := (&ImportService{}).recordImportCoreStatus(&batch, &stored, ImportCoreStatus{Status: "pending", Reason: "still pending", ApplyVersion: res.Core.ApplyVersion}); recErr != nil {
				t.Fatalf("record pending with links: %+v", recErr)
			}
			var after model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&after).Error; err != nil {
				t.Fatal(err)
			}
			if strings.Contains(after.Result, "secret-link.invalid") || strings.Contains(after.Result, "token-secret") || strings.Contains(after.Result, `"link"`) || strings.Contains(after.Result, `"subscriptionLink"`) {
				t.Fatalf("recordImportCoreStatus persisted enriched plaintext links: %s", after.Result)
			}
		})
	})
}

func TestImportRecordStatusCompetingWriteAndPublicRequestBothBackends(t *testing.T) {
	t.Run("competing-nonapplied-write-reports-unsaved", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			importSafetySetLastUpdate(t)
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "COMP", "127.0.0.1:1080:u:p"), "admin", "competing-write-key", "panel.example")
			if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			var oldBatch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&oldBatch).Error; err != nil {
				t.Fatal(err)
			}
			var oldRes ImportResult
			if err := json.Unmarshal([]byte(oldBatch.Result), &oldRes); err != nil {
				t.Fatal(err)
			}
			// Another writer commits a different non-applied result first.
			other := oldRes
			other.Core.Reason = "other writer pending"
			otherEncoded, _ := json.Marshal(other)
			if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
				Update("result", string(otherEncoded)).Error; err != nil {
				t.Fatal(err)
			}
			before := importSafetySnapshotNow(t, db)
			recErr := (&ImportService{}).recordImportCoreStatus(&oldBatch, &oldRes, ImportCoreStatus{Status: "failed", Error: "our late failure", ApplyVersion: res.Core.ApplyVersion})
			if recErr == nil || recErr.Code != "BATCH_STATUS_UNSAVED" {
				t.Fatalf("competing non-applied record = %+v, want BATCH_STATUS_UNSAVED", recErr)
			}
			var current model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&current).Error; err != nil {
				t.Fatal(err)
			}
			if current.Status != "committed" || current.Result != string(otherEncoded) || strings.Contains(current.Result, "our late failure") {
				t.Fatalf("competing write overwritten: %+v", current)
			}
			importSafetyAssertUnchanged(t, "competing non-applied record", before, importSafetySnapshotNow(t, db))
		})
	})
	t.Run("public-request-hides-outbound-ids", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := importSafetyStoppedSetup(t)
			res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "PUB", "127.0.0.1:1080:u:p"), "admin", "public-request-key", "panel.example")
			if ierr != nil || res == nil {
				t.Fatalf("fixture import = %+v / %+v", res, ierr)
			}
			var batch model.ImportBatch
			if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(batch.Request, `"outboundIds"`) {
				t.Fatalf("internal batch request lacks outboundIds evidence: %s", batch.Request)
			}
			view, viewErr := (&ImportService{}).GetBatch(res.BatchID, "admin", "panel.example")
			if viewErr != nil || view == nil {
				t.Fatalf("GetBatch = %+v / %+v", view, viewErr)
			}
			if strings.Contains(string(view.Request), "outboundIds") {
				t.Fatalf("public GetBatch request leaked internal outboundIds: %s", view.Request)
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(view.Request, &obj); err != nil {
				t.Fatalf("public request invalid JSON: %v", err)
			}
			for _, key := range []string{"prefix", "startId", "idWidth", "inboundIds", "count", "group", "nodes"} {
				if _, ok := obj[key]; !ok {
					t.Fatalf("public request missing key %q: %s", key, view.Request)
				}
			}
		})
	})
}

func TestImportReplayRollbackFailureAndDBErrorSanitizationBothBackends(t *testing.T) {
	t.Run("replay-rollback-failure-no-global-read", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := importSafetyStoppedSetup(t)
			req := iv2ImportRequest(inbound.Id, "RPL", "127.0.0.1:1080:u:p")
			if _, ierr := (&ImportService{}).Import(req, "admin", "replay-rollback-key", "panel.example"); ierr != nil {
				t.Fatalf("fixture import: %+v", ierr)
			}
			prevRollback := importReplayRollback
			var rollbackReturned atomic.Bool
			importReplayRollback = func(tx *gorm.DB) error {
				if err := tx.Rollback().Error; err != nil {
					return err
				}
				rollbackReturned.Store(true)
				return errors.New("replay-rollback-sentinel")
			}
			t.Cleanup(func() { importReplayRollback = prevRollback })
			var postRollbackQueries atomic.Int32
			cbName := fmt.Sprintf("import_replay_after_rollback_%d", time.Now().UnixNano())
			if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
				if rollbackReturned.Load() {
					postRollbackQueries.Add(1)
				}
			}); err != nil {
				t.Fatalf("register query observer: %v", err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })
			got, replayErr := (&ImportService{}).Import(req, "admin", "replay-rollback-key", "panel.example")
			if got != nil || replayErr == nil || replayErr.Code != "DB_ERROR" || strings.Contains(replayErr.Message, "sentinel") {
				t.Fatalf("rollback-failure replay = %+v / %+v, want sanitized DB_ERROR", got, replayErr)
			}
			if postRollbackQueries.Load() != 0 {
				t.Fatalf("replay continued with %d global DB queries after rollback failure", postRollbackQueries.Load())
			}
		})
	})

	t.Run("prepare-db-errors-sanitized", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			db, inbound, _ := importSafetyStoppedSetup(t)
			const sentinel = "RAW-DB-SENTINEL password=topsecret SELECT * FROM secrets"
			cbName := fmt.Sprintf("import_prepare_db_fault_%d", time.Now().UnixNano())
			if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
				if tx.Statement == nil {
					return
				}
				switch tx.Statement.Table {
				case "inbounds", "clients", "outbounds":
					tx.AddError(errors.New(sentinel))
				}
			}); err != nil {
				t.Fatalf("register query fault: %v", err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })

			baseReq := iv2ImportRequest(inbound.Id, "ERR", "127.0.0.1:1080:u:p")
			dry := *baseReq
			dry.DryRun = true
			dryRes, dryErr := (&ImportService{}).Import(&dry, "admin", "db-fault-dry", "panel.example")
			if dryErr != nil || dryRes == nil || dryRes.Valid || len(dryRes.Errors) == 0 {
				t.Fatalf("faulted dry-run = %+v / %+v", dryRes, dryErr)
			}
			dryJSON, _ := json.Marshal(dryRes)
			if strings.Contains(string(dryJSON), sentinel) || strings.Contains(string(dryJSON), "topsecret") || strings.Contains(string(dryJSON), "SELECT *") {
				t.Fatalf("dry-run leaked raw DB error: %s", dryJSON)
			}
			foundSafe := false
			for _, item := range dryRes.Errors {
				if item.Code == "DB_ERROR" && strings.Contains(item.Message, "unable to") {
					foundSafe = true
				}
			}
			if !foundSafe {
				t.Fatalf("dry-run missing fixed safe DB_ERROR issues: %+v", dryRes.Errors)
			}
			realRes, realErr := (&ImportService{}).Import(baseReq, "admin", "db-fault-real", "panel.example")
			if realErr == nil || realErr.Code != "VALIDATION_FAILED" || realRes != nil {
				t.Fatalf("faulted real import = %+v / %+v, want VALIDATION_FAILED", realRes, realErr)
			}
			realJSON, _ := json.Marshal(realErr)
			if strings.Contains(string(realJSON), sentinel) || strings.Contains(string(realJSON), "topsecret") || strings.Contains(string(realJSON), "SELECT *") {
				t.Fatalf("real import leaked raw DB error: %s", realJSON)
			}
			importSafetyAssertGuardFree(t, "faulted prepare")
		})
	})
}

func TestImportConfirmRaceRejectsUnverifiedAppliedRowsBothBackends(t *testing.T) {
	for _, mode := range []string{"mixed-batch-result", "wrong-version", "empty-items", "unconfirmed-core-version", "changed-request-identity"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				importSafetySetLastUpdate(t)
				db, inbound, _ := importSafetyStoppedSetup(t)
				res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "CFRM", "127.0.0.1:1080:u:p"), "admin", "confirm-race-"+mode, "panel.example")
				if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
					t.Fatalf("fixture import: %s / %s", importSafetySafeResultSummary(res), importSafetySafeErrorSummary(ierr))
				}
				version := res.Core.ApplyVersion
				// Capture an old committed snapshot before any applied transition.
				var oldBatch model.ImportBatch
				if err := db.Where("batch_id = ?", res.BatchID).First(&oldBatch).Error; err != nil {
					t.Fatal(err)
				}
				var oldRes ImportResult
				if err := json.Unmarshal([]byte(oldBatch.Result), &oldRes); err != nil {
					t.Fatal(err)
				}
				if mode != "unconfirmed-core-version" {
					if err := (&ConfigService{}).StartCore(); err != nil {
						t.Fatalf("StartCore fixture: %v", err)
					}
				}
				applied := oldRes
				applied.BatchStatus = "applied"
				applied.Core = ImportCoreStatus{Status: "applied", At: 777, ApplyVersion: version}
				updates := map[string]any{"status": "applied", "applied_at": 777}
				switch mode {
				case "mixed-batch-result":
					applied.BatchID = "imp_another_batch"
				case "wrong-version":
					applied.Core.ApplyVersion = version + 7
				case "empty-items":
					applied.Count = 0
					applied.Items = []ImportItem{}
					updates["count"] = 0
				case "changed-request-identity":
					updates["request_hash"] = strings.Repeat("f", 64)
				}
				encoded, _ := json.Marshal(applied)
				updates["result"] = string(encoded)
				if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).Updates(updates).Error; err != nil {
					t.Fatal(err)
				}
				before := importSafetySnapshotNow(t, db)
				// Delayed stale pending write loses conditional update and must
				// validate the persisted applied row before accepting it.
				recErr := (&ImportService{}).recordImportCoreStatus(&oldBatch, &oldRes, ImportCoreStatus{Status: "pending", Reason: "late", ApplyVersion: version})
				if recErr == nil || recErr.Code != "BATCH_STATUS_UNSAVED" {
					t.Fatalf("unverified applied row race = %s, want BATCH_STATUS_UNSAVED", importSafetySafeErrorSummary(recErr))
				}
				var current model.ImportBatch
				if err := db.Where("batch_id = ?", res.BatchID).First(&current).Error; err != nil {
					t.Fatal(err)
				}
				if current.Status != "applied" || current.AppliedAt != 777 || current.Result != string(encoded) {
					t.Fatalf("unverified applied row was rewritten: %s", importSafetySafeBatchSummary(&current))
				}
				wantHash := oldBatch.RequestHash
				if mode == "changed-request-identity" {
					wantHash = strings.Repeat("f", 64)
				}
				if current.RequestHash != wantHash {
					t.Fatalf("unverified applied row hash matched=%t wantMatched=%t", current.RequestHash == wantHash, current.RequestHash == wantHash)
				}
				importSafetyAssertUnchanged(t, "unverified applied row race", before, importSafetySnapshotNow(t, db))
			})
		})
	}
}

func TestImportReplayAndGetBatchRejectSwappedOrCorruptResultBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		importSafetySetLastUpdate(t)
		db, inbound, _ := importSafetyStoppedSetup(t)
		req1 := iv2ImportRequest(inbound.Id, "SWPA", "127.0.0.1:1080:u:p")
		res1, err1 := (&ImportService{}).Import(req1, "admin", "swap-key-a", "panel.example")
		if err1 != nil || res1 == nil {
			t.Fatalf("fixture import1: %s / %s", importSafetySafeResultSummary(res1), importSafetySafeErrorSummary(err1))
		}
		req2 := iv2ImportRequest(inbound.Id, "SWPB", "127.0.0.1:1080:u:p")
		res2, err2 := (&ImportService{}).Import(req2, "admin", "swap-key-b", "panel.example")
		if err2 != nil || res2 == nil {
			t.Fatalf("fixture import2: %s / %s", importSafetySafeResultSummary(res2), importSafetySafeErrorSummary(err2))
		}
		var batch1, batch2 model.ImportBatch
		if err := db.Where("batch_id = ?", res1.BatchID).First(&batch1).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("batch_id = ?", res2.BatchID).First(&batch2).Error; err != nil {
			t.Fatal(err)
		}
		// Swap batch1's Result to batch2's stored result: identity mismatch must
		// stop replay and batch view enrichment from using the other batch's subscriptions.
		if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res1.BatchID).Update("result", batch2.Result).Error; err != nil {
			t.Fatal(err)
		}
		if got, replayErr := (&ImportService{}).Import(req1, "admin", "swap-key-a", "panel.example"); got != nil || replayErr == nil || replayErr.Code != "BATCH_CORRUPT" {
			t.Fatalf("swapped-result replay: %s / %s, want BATCH_CORRUPT", importSafetySafeResultSummary(got), importSafetySafeErrorSummary(replayErr))
		}
		if view, viewErr := (&ImportService{}).GetBatch(res1.BatchID, "admin", "panel.example"); view != nil || viewErr == nil || viewErr.Code != "BATCH_CORRUPT" {
			t.Fatalf("swapped-result GetBatch: %s / %s, want BATCH_CORRUPT", importSafetySafeViewSummary(view), importSafetySafeErrorSummary(viewErr))
		}
		// Restore batch1, then corrupt Count/Items identity inconsistency.
		if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res1.BatchID).Update("result", batch1.Result).Error; err != nil {
			t.Fatal(err)
		}
		var corrupt ImportResult
		if err := json.Unmarshal([]byte(batch1.Result), &corrupt); err != nil {
			t.Fatal(err)
		}
		corrupt.Count = 2
		corruptEncoded, _ := json.Marshal(corrupt)
		if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res1.BatchID).Update("result", string(corruptEncoded)).Error; err != nil {
			t.Fatal(err)
		}
		if got, replayErr := (&ImportService{}).Import(req1, "admin", "swap-key-a", "panel.example"); got != nil || replayErr == nil || replayErr.Code != "BATCH_CORRUPT" {
			t.Fatalf("count-corrupt replay: %s / %s, want BATCH_CORRUPT", importSafetySafeResultSummary(got), importSafetySafeErrorSummary(replayErr))
		}
		if view, viewErr := (&ImportService{}).GetBatch(res1.BatchID, "admin", "panel.example"); view != nil || viewErr == nil || viewErr.Code != "BATCH_CORRUPT" {
			t.Fatalf("count-corrupt GetBatch: %s / %s, want BATCH_CORRUPT", importSafetySafeViewSummary(view), importSafetySafeErrorSummary(viewErr))
		}
	})
}

func TestImportReapplyEmptyResultDoesNotColdStartBothBackends(t *testing.T) {
	for _, idsLiteral := range []string{"[]", "null"} {
		idsLiteral := idsLiteral
		t.Run("outboundIds-"+idsLiteral, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				importSafetySetLastUpdate(t)
				db, inbound, _ := importSafetyStoppedSetup(t)
				res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "EMPTY", "127.0.0.1:1080:u:p"), "admin", "empty-result-"+idsLiteral, "panel.example")
				if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
					t.Fatalf("fixture import: %s / %s", importSafetySafeResultSummary(res), importSafetySafeErrorSummary(ierr))
				}
				var batch model.ImportBatch
				if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
					t.Fatal(err)
				}
				corrupt := *res
				corrupt.BatchStatus = "committed"
				corrupt.Count = 0
				corrupt.Items = []ImportItem{}
				corrupt.Core = ImportCoreStatus{Status: "pending", ApplyVersion: res.Core.ApplyVersion}
				encoded, _ := json.Marshal(corrupt)
				var reqObj map[string]json.RawMessage
				if err := json.Unmarshal([]byte(batch.Request), &reqObj); err != nil {
					t.Fatal(err)
				}
				reqObj["outboundIds"] = json.RawMessage(idsLiteral)
				reqEncoded, _ := json.MarshalIndent(reqObj, "", "  ")
				if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
					Updates(map[string]any{"count": 0, "result": string(encoded), "request": string(reqEncoded)}).Error; err != nil {
					t.Fatal(err)
				}
				var hookCalls atomic.Int32
				prevHook := coreApplyApplyHook
				coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
				t.Cleanup(func() { coreApplyApplyHook = prevHook })
				before := importSafetySnapshotNow(t, db)
				got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
				if got != nil || replayErr == nil || replayErr.Code != "BATCH_CORRUPT" {
					t.Fatalf("empty corrupt result Reapply: %s / %s, want BATCH_CORRUPT", importSafetySafeResultSummary(got), importSafetySafeErrorSummary(replayErr))
				}
				if corePtr.IsRunning() || corePtr.GetInstance() != nil || hookCalls.Load() != 0 {
					t.Fatal("empty corrupt result triggered real core start/apply")
				}
				importSafetyAssertUnchanged(t, "empty corrupt result Reapply", before, importSafetySnapshotNow(t, db))
				importSafetyAssertGuardFree(t, "empty corrupt result Reapply")
			})
		})
	}
}

func TestImportReapplyMaintenanceReadErrorBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		importSafetySetLastUpdate(t)
		db, inbound, _ := importSafetyStoppedSetup(t)
		res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "MERR", "127.0.0.1:1080:u:p"), "admin", "maint-read-error", "panel.example")
		if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
			t.Fatalf("fixture import: %s / %s", importSafetySafeResultSummary(res), importSafetySafeErrorSummary(ierr))
		}
		const badValue = "not-a-bool-sentinel"
		upd := db.Model(&model.Setting{}).Where("key = ?", "maintenance").Update("value", badValue)
		if upd.Error != nil {
			t.Fatal(upd.Error)
		}
		if upd.RowsAffected == 0 {
			if err := db.Create(&model.Setting{Key: "maintenance", Value: badValue}).Error; err != nil {
				t.Fatal(err)
			}
		}
		var hookCalls atomic.Int32
		prevHook := coreApplyApplyHook
		coreApplyApplyHook = func(version uint64, kind, target string) error { hookCalls.Add(1); return nil }
		t.Cleanup(func() { coreApplyApplyHook = prevHook })
		before := importSafetySnapshotNow(t, db)
		got, replayErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if got != nil || replayErr == nil || replayErr.Code != "DB_ERROR" || !strings.Contains(replayErr.Message, "unable to read the core maintenance setting") || strings.Contains(replayErr.Message, badValue) || strings.Contains(replayErr.Message, "strconv") {
			t.Fatalf("maintenance read error Reapply: %s / %s, want fixed sanitized DB_ERROR", importSafetySafeResultSummary(got), importSafetySafeErrorSummary(replayErr))
		}
		if corePtr.IsRunning() || corePtr.GetInstance() != nil || hookCalls.Load() != 0 {
			t.Fatal("maintenance read error triggered core start/apply")
		}
		importSafetyAssertUnchanged(t, "maintenance read error Reapply", before, importSafetySnapshotNow(t, db))
		importSafetyAssertGuardFree(t, "maintenance read error Reapply")
	})
}

func TestImportReapplyColdStartCooldownHelperProcess(t *testing.T) {
	backend := os.Getenv("SUI_IMPORT_COOLDOWN_BACKEND")
	if os.Getenv("SUI_IMPORT_COOLDOWN_HELPER") != "1" || backend == "" {
		t.Skip("subprocess helper")
	}
	t.Run(backend, func(t *testing.T) {
		switch backend {
		case "sqlite":
			t.Setenv("SUI_DB_TYPE", "")
			t.Setenv("SUI_DB_DSN", "")
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
		case "postgres":
			dsn := newTestPostgres(t)
			t.Setenv("SUI_DB_TYPE", config.DBPostgres)
			t.Setenv("SUI_DB_DSN", dsn)
		default:
			t.Fatalf("unknown cooldown helper backend %q", backend)
		}
		importSafetySetLastUpdate(t)
		prevApply := applyImportCore
		applyImportCore = nil
		t.Cleanup(func() { applyImportCore = prevApply })
		db, inbound, inboundPort := setupProductionApplyCore(t, nil)
		cfg := &ConfigService{}
		importSafetyStopCore(t, cfg)
		res, ierr := (&ImportService{}).Import(iv2ImportRequest(inbound.Id, "COOLDN", "127.0.0.1:1080:u:p"), "admin", "cooldown-helper-key", "panel.example")
		if ierr != nil || res == nil || res.Core.ApplyVersion == 0 {
			t.Fatalf("fixture import: %s / %s", importSafetySafeResultSummary(res), importSafetySafeErrorSummary(ierr))
		}
		version := res.Core.ApplyVersion
		state, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		for i := range state.Pending {
			if state.Pending[i].Version == version {
				state.Pending[i].Attempts = 1
				state.Pending[i].LastError = "our failure"
			}
		}
		unrelatedVersion := version + 1
		state.Version = unrelatedVersion
		state.Pending = append(state.Pending, coreApplyTask{
			Version:  unrelatedVersion,
			Req:      CoreApplyRequest{ReloadConfig: true},
			Attempts: 2, LastError: "unrelated failure",
		})
		setCoreApplyOutcome(&state, version, "failed", 1, "our failure")
		setCoreApplyOutcome(&state, unrelatedVersion, "failed", 2, "unrelated failure")
		if err := saveCoreApplyStateTx(db, state); err != nil {
			t.Fatal(err)
		}
		var batch model.ImportBatch
		if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
			t.Fatal(err)
		}
		stored := *res
		stored.BatchStatus = "apply_failed"
		stored.Core = ImportCoreStatus{Status: "failed", Error: "our failure", ApplyVersion: version}
		encoded, _ := json.Marshal(stored)
		if err := db.Model(&model.ImportBatch{}).Where("batch_id = ?", res.BatchID).
			Updates(map[string]any{"status": "apply_failed", "error": "our failure", "result": string(encoded)}).Error; err != nil {
			t.Fatal(err)
		}
		conflict, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", inboundPort))
		if err != nil {
			t.Fatalf("occupy inbound port %d: %v", inboundPort, err)
		}
		conflictOpen := true
		t.Cleanup(func() {
			if conflictOpen {
				_ = conflict.Close()
			}
		})
		firstRes, firstErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if firstRes != nil || firstErr == nil || firstErr.Code != "CORE_APPLY_FAILED" || strings.Contains(strings.ToLower(firstErr.Message), "address already in use") || strings.Contains(strings.ToLower(firstErr.Message), "bind") {
			t.Fatalf("first Reapply with real port conflict: %s / %s, want sanitized CORE_APPLY_FAILED", importSafetySafeResultSummary(firstRes), importSafetySafeErrorSummary(firstErr))
		}
		if corePtr.IsRunning() {
			t.Fatal("first Reapply left core running despite port conflict")
		}
		importSafetyAssertGuardFree(t, "first port-conflict Reapply")
		stateAfterFail, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if stateAfterFail.Pending[0].Attempts != 1 || stateAfterFail.Pending[0].LastError != "our failure" || stateAfterFail.Pending[1].Attempts != 2 || stateAfterFail.Pending[1].LastError != "unrelated failure" {
			t.Fatalf("real start failure reset retry budget: %s", importSafetySafeStateSummary(stateAfterFail))
		}
		fmt.Fprintf(os.Stderr, "IMPORT_COOLDOWN_SAFE_FIRST_CONFLICT=%s\n", backend)
		var batchAfterFail model.ImportBatch
		if err := db.Where("batch_id = ?", res.BatchID).First(&batchAfterFail).Error; err != nil {
			t.Fatal(err)
		}
		if batchAfterFail.Status == "applied" {
			t.Fatalf("port-conflict Reapply reported batch applied: %s", importSafetySafeBatchSummary(&batchAfterFail))
		}
		if err := conflict.Close(); err != nil {
			t.Fatalf("release occupied port: %v", err)
		}
		conflictOpen = false
		// Immediate retry after releasing the port must remain in real cooldown.
		secondRes, secondErr := (&ImportService{}).Reapply(res.BatchID, "admin", "panel.example")
		if secondErr != nil || secondRes == nil || secondRes.Core.Status != "skipped" || !strings.Contains(strings.ToLower(secondRes.Core.Reason), "cool") {
			t.Fatalf("immediate cooldown Reapply: %s / %s, want skipped cooldown", importSafetySafeResultSummary(secondRes), importSafetySafeErrorSummary(secondErr))
		}
		if corePtr.IsRunning() {
			t.Fatal("cooldown Reapply started core")
		}
		stateAfterCooldown, err := loadCoreApplyStateTx(db, false)
		if err != nil {
			t.Fatal(err)
		}
		if stateAfterCooldown.Pending[0].Attempts != 1 || stateAfterCooldown.Pending[1].Attempts != 2 || stateAfterCooldown.Pending[1].LastError != "unrelated failure" {
			t.Fatalf("cooldown Reapply reset retry budget: %s", importSafetySafeStateSummary(stateAfterCooldown))
		}
		importSafetyAssertGuardFree(t, "cooldown Reapply")
		fmt.Fprintf(os.Stderr, "IMPORT_COOLDOWN_SAFE_COOLDOWN=%s\n", backend)
		fmt.Fprintf(os.Stderr, "IMPORT_COOLDOWN_BACKEND_MARKER=%s\n", backend)
	})
}

func TestImportReapplyColdStartCooldownSubprocessBothBackends(t *testing.T) {
	if os.Getenv("SUI_IMPORT_COOLDOWN_HELPER") == "1" {
		t.Skip("inside cooldown helper")
	}
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN required")
	}
	for _, backend := range []string{"sqlite", "postgres"} {
		backend := backend
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImportReapplyColdStartCooldownHelperProcess$", "-test.v")
		cmd.Env = append(os.Environ(), "SUI_IMPORT_COOLDOWN_HELPER=1", "SUI_IMPORT_COOLDOWN_BACKEND="+backend)
		cmd.WaitDelay = 5 * time.Second
		rawBytes, err := cmd.CombinedOutput()
		cancel()
		raw := string(rawBytes)
		marker := "IMPORT_COOLDOWN_BACKEND_MARKER=" + backend
		firstConflictMarker := "IMPORT_COOLDOWN_SAFE_FIRST_CONFLICT=" + backend
		cooldownMarker := "IMPORT_COOLDOWN_SAFE_COOLDOWN=" + backend
		passMarker := "--- PASS: TestImportReapplyColdStartCooldownHelperProcess/" + backend
		markerPresent := strings.Contains(raw, marker)
		firstConflictPresent := strings.Contains(raw, firstConflictMarker)
		cooldownPresent := strings.Contains(raw, cooldownMarker)
		passMarkerPresent := strings.Contains(raw, passMarker)
		if ctx.Err() == context.DeadlineExceeded {
			t.Fatalf("cooldown helper subprocess %s timed out/killed marker=%t firstConflict=%t cooldown=%t pass=%t",
				backend, markerPresent, firstConflictPresent, cooldownPresent, passMarkerPresent)
		}
		if err != nil {
			t.Fatalf("cooldown helper subprocess %s failed marker=%t firstConflict=%t cooldown=%t pass=%t",
				backend, markerPresent, firstConflictPresent, cooldownPresent, passMarkerPresent)
		}
		if !markerPresent || !firstConflictPresent || !cooldownPresent || !passMarkerPresent {
			t.Fatalf("cooldown helper %s output missing safe evidence marker=%t firstConflict=%t cooldown=%t pass=%t",
				backend, markerPresent, firstConflictPresent, cooldownPresent, passMarkerPresent)
		}
		t.Logf("cooldown helper backend=%s markerPresent=true firstConflictPresent=true cooldownPresent=true passMarkerPresent=true", backend)
	}
}

func TestImportImplicitDefaultConflictKeepsDomainReasonBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		if err := db.Where("tag = ?", "direct").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatalf("remove default direct outbound: %v", err)
		}
		before := importSafetySnapshotNow(t, db)
		req := importTestRequest(inbound.Id, "203.0.2.71:1080:u:p")

		dry := *req
		dry.DryRun = true
		dryRes, dryErr := (&ImportService{}).Import(&dry, "admin", "implicit-domain-dry", "panel.example")
		if dryErr != nil || dryRes == nil || dryRes.Valid || len(dryRes.Errors) == 0 || !strings.Contains(dryRes.Errors[0].Message, "route.final") {
			t.Fatalf("implicit-default dry run: %s / %s", importSafetySafeResultSummary(dryRes), importSafetySafeErrorSummary(dryErr))
		}
		if dryErr == nil && dryRes != nil {
			if afterDry := importSafetySnapshotNow(t, db); afterDry != before {
				t.Fatalf("implicit-default dry run left residue: %s", importSafetySnapshotDiff(before, afterDry))
			}
		}

		res, ierr := (&ImportService{}).Import(req, "admin", "implicit-domain-key", "panel.example")
		if res != nil || ierr == nil || ierr.Code != "DB_ERROR" || !strings.Contains(ierr.Message, "route.final") ||
			strings.Contains(ierr.Message, "unable to create imported bindings") || strings.Contains(strings.ToLower(ierr.Message), "sql") {
			t.Fatalf("implicit-default real import: %s / %s messageHasRouteFinal=%t messageHasBindingWrapper=%t messageHasSQL=%t",
				importSafetySafeResultSummary(res), importSafetySafeErrorSummary(ierr),
				ierr != nil && strings.Contains(ierr.Message, "route.final"),
				ierr != nil && strings.Contains(ierr.Message, "unable to create imported bindings"),
				ierr != nil && strings.Contains(strings.ToLower(ierr.Message), "sql"))
		}
		if after := importSafetySnapshotNow(t, db); after != before {
			t.Fatalf("implicit-default real import left residue: %s", importSafetySnapshotDiff(before, after))
		}
		importSafetyAssertGuardFree(t, "implicit-default rejection")
	})
}
