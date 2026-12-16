package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type trafficRestoreGuard func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)

func restoreTrafficServer(t *testing.T, guard trafficRestoreGuard) (*httptest.Server, string, *APIv2Handler) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	var admin model.User
	if err := database.GetDB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	token := "traffic-restore-api-token-32chars-001"
	if err := database.GetDB().Create(&model.Tokens{Token: token, Desc: "traffic-restore-test", UserId: admin.Id}).Error; err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	store := cookie.NewStore([]byte("traffic-restore-test-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	var apiv2 *APIv2Handler
	if guard != nil {
		apiv2 = NewAPIv2Handler(engine.Group("/apiv2"), guard)
		NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2, guard)
	} else {
		apiv2 = NewAPIv2Handler(engine.Group("/apiv2"))
		NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	}
	apiv2.ReloadTokens()
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv, token, apiv2
}

func restoreTrafficCore(t *testing.T) (*core.Core, *core.SessionTracker) {
	t.Helper()
	c := core.NewCore()
	service.NewConfigService(c)
	t.Cleanup(func() {
		if c.IsRunning() || c.GetInstance() != nil {
			_ = c.Stop()
		}
		service.NewConfigService(nil)
	})
	if err := c.Start([]byte(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`)); err != nil {
		t.Fatalf("start minimal core: %v", err)
	}
	box := c.GetInstance()
	if box == nil || box.SessionTracker() == nil {
		t.Fatal("minimal core has no tracker")
	}
	return c, box.SessionTracker()
}

func TestTrafficRestoreAPIExplicitGuardEmptyTailFreshBackupAndImportReject(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if db := database.GetDB(); db != nil {
				if sqlDB, err := db.DB(); err == nil {
					_ = sqlDB.Close()
				}
			}
		})
		coreInstance, tracker := restoreTrafficCore(t)
		db := database.GetDB()
		acc, err := service.NewTrafficAccounting(filepath.Join(t.TempDir(), "traffic-spool"))
		if err != nil {
			t.Fatal(err)
		}
		opts := service.TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		sample, err := acc.Sample(tracker, db, opts)
		if err != nil || !sample.Persisted {
			t.Fatalf("initial sample = %+v err=%v", sample, err)
		}
		settled, err := acc.Settle(tracker, db)
		if err != nil || len(settled) != 1 || !settled[0].ACKed {
			t.Fatalf("initial settle = %+v err=%v", settled, err)
		}
		instance := sample.Instance
		cpBefore := restoreRequireCheckpoint(t, db, instance, sample.BatchID)
		oldBackupBytes := buildCurrentBackupForConfirmTest(t)

		cron := cronjob.NewCronJob()
		if err := cron.Start(time.UTC, 0, 60); err != nil {
			t.Fatalf("cron Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = cron.StopAndWait(ctx)
		})
		lifecycle, err := service.NewConfigTrafficCycleLifecycle(&service.ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		guard, err := service.NewTrafficRestoreGuard(service.TrafficRestoreGuardConfig{
			Lifecycle: lifecycle, Accounting: acc, SampleOptions: opts,
			ConfirmSchedulerStopped: func(ctx context.Context) error { return cron.StopAndWait(ctx) },
		})
		if err != nil {
			t.Fatalf("NewTrafficRestoreGuard: %v", err)
		}
		srv, token, apiv2 := restoreTrafficServerOnDB(t, guard, "traffic-restore-api-token-32chars-001")
		panel := loginClientResource(t, srv)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)

		// Backup first, then stop a core with no new traffic: the real
		// StopCoreAndSettle still cuts an empty tail and advances the checkpoint,
		// so the pre-stop backup must be rejected (not skipped).
		previewOld := fencePreview(t, srv, cookie, "pre-stop.suibak", oldBackupBytes)
		status, msg, raw := fenceConfirm(t, srv, cookie, previewOld.uploadID)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("pre-stop backup restore unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		if !strings.Contains(msg.Msg, "snapshot verification failed") {
			t.Fatalf("pre-stop backup rejection message=%q", msg.Msg)
		}
		cpAfterStop := restoreRequireCheckpoint(t, db, instance, 0)
		if cpAfterStop.LastBatchID <= cpBefore.LastBatchID {
			t.Fatalf("empty tail did not advance checkpoint: before=%d after=%d", cpBefore.LastBatchID, cpAfterStop.LastBatchID)
		}
		if coreInstance.IsRunning() || coreInstance.GetInstance() != nil {
			t.Fatal("old core not detached after StopCoreAndSettle")
		}
		t.Logf("TRAFFIC_RESTORE_EMPTY_TAIL_REJECTED before_batch=%d after_batch=%d core_stopped=true", cpBefore.LastBatchID, cpAfterStop.LastBatchID)

		// Fresh backup taken after successful stop/settle can be restored while
		// the core stays stopped and the guard proves the prior settlement.
		freshPreview := fencePreview(t, srv, cookie, "fresh-after-settle.suibak", buildCurrentBackupForConfirmTest(t))
		status, msg, raw = fenceConfirm(t, srv, cookie, freshPreview.uploadID)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("fresh backup restore failed: status=%d body=%s", status, raw)
		}
		restoreRequireCheckpoint(t, db, instance, cpAfterStop.LastBatchID)

		// Old backup stays rejected after the fresh restore, now through the
		// Token route using the same injected guard.
		cookie.client = loginClientResource(t, srv)
		apiv2.ReloadTokens()
		oldAgain := fencePreview(t, srv, tokenAuth, "pre-stop-again.suibak", oldBackupBytes)
		status, msg, raw = fenceConfirm(t, srv, tokenAuth, oldAgain.uploadID)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "snapshot verification failed") {
			t.Fatalf("token-route old backup restore: status=%d body=%s", status, raw)
		}
		restoreRequireCheckpoint(t, db, instance, cpAfterStop.LastBatchID)

		// A residual unconfirmed pending entry left after a stopped core rejects
		// the protected restore and leaves the ledger/pending state untouched.
		if err := coreInstance.Start([]byte(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`)); err != nil {
			t.Fatalf("restart minimal core for pending fixture: %v", err)
		}
		box2 := coreInstance.GetInstance()
		if box2 == nil || box2.SessionTracker() == nil {
			t.Fatal("restarted core has no tracker")
		}
		pendingSample, err := acc.Sample(box2.SessionTracker(), db, opts)
		if err != nil || !pendingSample.Persisted {
			t.Fatalf("create real pending spool entry: %+v err=%v", pendingSample, err)
		}
		if err := coreInstance.Stop(); err != nil {
			t.Fatalf("stop core for pending fixture: %v", err)
		}
		pendPreview := fencePreview(t, srv, cookie, "pending.suibak", buildCurrentBackupForConfirmTest(t))
		status, msg, raw = fenceConfirm(t, srv, cookie, pendPreview.uploadID)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "unconfirmed pending entries") {
			t.Fatalf("pending restore: status=%d body=%s", status, raw)
		}
		restoreRequireCheckpoint(t, db, instance, cpAfterStop.LastBatchID)

		// Protection mode rejects raw importdb before any database access.
		var queries int64
		cbName := "traffic_restore_import_blocked_query"
		if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) { atomic.AddInt64(&queries, 1) }); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })
		importRes := fenceSubMultipartDo(srv, cookie, "/importdb", "db", "blocked.db", oldBackupBytes)
		if importRes.err != nil || importRes.status != http.StatusOK || importRes.msg.Success ||
			!strings.Contains(importRes.msg.Msg, "raw database import is disabled") {
			t.Fatalf("raw importdb in protected mode: err=%v status=%d body=%s", importRes.err, importRes.status, importRes.raw)
		}
		if got := atomic.LoadInt64(&queries); got != 0 {
			t.Fatalf("rejected raw importdb touched database %d times", got)
		}
		_ = db.Callback().Query().Remove(cbName)

		// A new guard with no confirmed stop/settlement for the stopped core
		// rejects instead of downgrading to the legacy restore path.
		unconfirmed, err := service.NewTrafficRestoreGuard(service.TrafficRestoreGuardConfig{
			Lifecycle: lifecycle, Accounting: acc, SampleOptions: opts,
			ConfirmSchedulerStopped: func(ctx context.Context) error { return cron.StopAndWait(ctx) },
		})
		if err != nil {
			t.Fatal(err)
		}
		srv2, token2, _ := restoreTrafficServerOnDB(t, unconfirmed, "traffic-restore-api-token-32chars-002")
		panel2 := loginClientResource(t, srv2)
		cookie2, _ := fenceAuthPair(srv2, panel2, token2)
		unconfirmedPreview := fencePreview(t, srv2, cookie2, "unconfirmed.suibak", buildCurrentBackupForConfirmTest(t))
		status, msg, raw = fenceConfirm(t, srv2, cookie2, unconfirmedPreview.uploadID)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "core stop and traffic settlement could not be confirmed") {
			t.Fatalf("unconfirmed guard restore: status=%d body=%s", status, raw)
		}
		restoreRequireCheckpoint(t, db, instance, cpAfterStop.LastBatchID)
	})
}

func TestTrafficRestoreGuardConfigAndSafeErrors(t *testing.T) {
	if _, err := service.NewTrafficRestoreGuard(service.TrafficRestoreGuardConfig{}); err == nil {
		t.Fatal("guard config without scheduler stop confirmation unexpectedly succeeded")
	}
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		// A guard returning an error with a ledger path must not leak it.
		secretPath := filepath.Join(t.TempDir(), "private-ledger-path")
		guard := func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error) {
			return database.RestoreResult{}, fmt.Errorf("%w: ledger at %s", service.ErrTrafficNeedsReconciliation, secretPath)
		}
		srv, token, _ := restoreTrafficServer(t, guard)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		preview := fencePreview(t, srv, cookie, "safe.suibak", buildCurrentBackupForConfirmTest(t))
		status, msg, raw := fenceConfirm(t, srv, cookie, preview.uploadID)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "manual reconciliation") {
			t.Fatalf("guard error response: status=%d body=%s", status, raw)
		}
		if strings.Contains(string(raw), secretPath) || strings.Contains(msg.Msg, "private-ledger-path") {
			t.Fatalf("guard error leaked ledger path: %s", raw)
		}
	})
}

func restoreTrafficServerOnDB(t *testing.T, guard trafficRestoreGuard, token string) (*httptest.Server, string, *APIv2Handler) {
	t.Helper()
	// Same isolated DB as the current test; only the guard/server instance differs.
	var admin model.User
	if err := database.GetDB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Tokens{Token: token, Desc: "traffic-restore-test-2", UserId: admin.Id}).Error; err != nil {
		// Token may already exist in repeated runs; reuse if present.
		var existing model.Tokens
		if err := database.GetDB().Where("token = ?", token).First(&existing).Error; err != nil {
			t.Fatal(err)
		}
	}
	engine := gin.New()
	store := cookie.NewStore([]byte("traffic-restore-test-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"), guard)
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2, guard)
	apiv2.ReloadTokens()
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv, token, apiv2
}

func restoreRequireCheckpoint(t *testing.T, db *gorm.DB, instance string, wantBatch uint64) database.TrafficCheckpointState {
	t.Helper()
	cp, err := database.LoadTrafficCheckpoint(db, instance, false)
	if err != nil {
		t.Fatal(err)
	}
	if !cp.Exists || cp.Status != model.TrafficCheckpointActive {
		t.Fatalf("checkpoint = %+v, want active", cp)
	}
	if wantBatch != 0 && cp.LastBatchID != wantBatch {
		t.Fatalf("checkpoint batch=%d want %d", cp.LastBatchID, wantBatch)
	}
	return cp
}

func TestTrafficRestoreGuardErrorJSONShape(t *testing.T) {
	var msg Msg
	if err := json.Unmarshal([]byte(`{"success":false,"msg":"protected restore rejected"}`), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Success || !strings.Contains(msg.Msg, "protected restore rejected") {
		t.Fatalf("unexpected msg=%+v", msg)
	}
}

func restoreTrafficInstallSettleFailureTrigger(t *testing.T, db *gorm.DB) func() {
	t.Helper()
	dropped := false
	var drop func() error
	if db.Dialector.Name() == "postgres" {
		if err := db.Exec(`CREATE OR REPLACE FUNCTION traffic_restore_fail_settle_fn() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected settle failure'; END $$`).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`DROP TRIGGER IF EXISTS traffic_restore_fail_settle ON traffic_checkpoints`).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`CREATE TRIGGER traffic_restore_fail_settle BEFORE UPDATE ON traffic_checkpoints FOR EACH ROW EXECUTE FUNCTION traffic_restore_fail_settle_fn()`).Error; err != nil {
			t.Fatal(err)
		}
		drop = func() error {
			if err := db.Exec(`DROP TRIGGER IF EXISTS traffic_restore_fail_settle ON traffic_checkpoints`).Error; err != nil {
				return err
			}
			return db.Exec(`DROP FUNCTION IF EXISTS traffic_restore_fail_settle_fn()`).Error
		}
	} else {
		if err := db.Exec(`DROP TRIGGER IF EXISTS traffic_restore_fail_settle`).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`CREATE TRIGGER traffic_restore_fail_settle BEFORE UPDATE ON traffic_checkpoints BEGIN SELECT RAISE(ABORT, 'injected settle failure'); END`).Error; err != nil {
			t.Fatal(err)
		}
		drop = func() error { return db.Exec(`DROP TRIGGER IF EXISTS traffic_restore_fail_settle`).Error }
	}
	remove := func() {
		if dropped {
			return
		}
		dropped = true
		if err := drop(); err != nil {
			t.Errorf("drop settle failure trigger: %v", err)
		}
	}
	t.Cleanup(remove)
	return remove
}

func TestTrafficRestoreAPIGuardRetriesConfirmedStopSettlementFailure(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if db := database.GetDB(); db != nil {
				if sqlDB, err := db.DB(); err == nil {
					_ = sqlDB.Close()
				}
			}
		})
		coreInstance, tracker := restoreTrafficCore(t)
		db := database.GetDB()
		acc, err := service.NewTrafficAccounting(filepath.Join(t.TempDir(), "traffic-spool-retry"))
		if err != nil {
			t.Fatal(err)
		}
		opts := service.TrafficAccountingSampleOptions{EnableTraffic: false, BucketSeconds: 60}
		sample, err := acc.Sample(tracker, db, opts)
		if err != nil || !sample.Persisted {
			t.Fatalf("initial sample = %+v err=%v", sample, err)
		}
		if settled, err := acc.Settle(tracker, db); err != nil || len(settled) != 1 || !settled[0].ACKed {
			t.Fatalf("initial settle = %+v err=%v", settled, err)
		}
		instance := sample.Instance
		cpBefore := restoreRequireCheckpoint(t, db, instance, sample.BatchID)
		oldBackupBytes := buildCurrentBackupForConfirmTest(t)

		cron := cronjob.NewCronJob()
		if err := cron.Start(time.UTC, 0, 60); err != nil {
			t.Fatalf("cron Start: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = cron.StopAndWait(ctx)
		})
		lifecycle, err := service.NewConfigTrafficCycleLifecycle(&service.ConfigService{})
		if err != nil {
			t.Fatal(err)
		}
		guard, err := service.NewTrafficRestoreGuard(service.TrafficRestoreGuardConfig{
			Lifecycle: lifecycle, Accounting: acc, SampleOptions: opts,
			ConfirmSchedulerStopped: func(ctx context.Context) error { return cron.StopAndWait(ctx) },
		})
		if err != nil {
			t.Fatalf("NewTrafficRestoreGuard: %v", err)
		}
		srv, token, _ := restoreTrafficServerOnDB(t, guard, "traffic-restore-api-token-32chars-010")
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)

		removeTrigger := restoreTrafficInstallSettleFailureTrigger(t, db)
		firstPreview := fencePreview(t, srv, cookie, "retry-first.suibak", oldBackupBytes)
		status, msg, raw := fenceConfirm(t, srv, cookie, firstPreview.uploadID)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("first restore with settle failure unexpectedly succeeded: status=%d body=%s", status, raw)
		}
		if strings.Contains(msg.Msg, "private-ledger") || strings.Contains(msg.Msg, "traffic-spool-retry") {
			t.Fatalf("first settle failure leaked path: %q", msg.Msg)
		}
		if coreInstance.IsRunning() || coreInstance.GetInstance() != nil {
			t.Fatal("confirmed stop did not detach old core before settlement failure")
		}
		cpFailed := restoreRequireCheckpoint(t, db, instance, cpBefore.LastBatchID)
		if cpFailed.LastBatchID != cpBefore.LastBatchID {
			t.Fatalf("failed settlement advanced checkpoint: %d -> %d", cpBefore.LastBatchID, cpFailed.LastBatchID)
		}
		t.Logf("TRAFFIC_RESTORE_STOP_OK_SETTLE_FAILED checkpoint=%d core_stopped=true pending_block_retained=true", cpFailed.LastBatchID)
		removeTrigger()

		// Second call retries only the same confirmed stop's settlement on the
		// same holder/database/ledger; the old pre-failure backup is then rejected
		// because the empty tail advanced the checkpoint.
		secondPreview := fencePreview(t, srv, cookie, "retry-second.suibak", oldBackupBytes)
		status, msg, raw = fenceConfirm(t, srv, cookie, secondPreview.uploadID)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "snapshot verification failed") {
			t.Fatalf("second restore after settle retry: status=%d body=%s", status, raw)
		}
		cpRetried := restoreRequireCheckpoint(t, db, instance, 0)
		if cpRetried.LastBatchID <= cpFailed.LastBatchID {
			t.Fatalf("settlement retry did not advance checkpoint: %d -> %d", cpFailed.LastBatchID, cpRetried.LastBatchID)
		}
		if coreInstance.IsRunning() || coreInstance.GetInstance() != nil {
			t.Fatal("settlement retry restarted or reattached core")
		}
		t.Logf("TRAFFIC_RESTORE_STOP_SETTLE_RETRIED checkpoint=%d old_backup_rejected=true core_stopped=true", cpRetried.LastBatchID)

		// Fresh backup after the successful retry restores without repeating the
		// stop or advancing the checkpoint again.
		freshPreview := fencePreview(t, srv, cookie, "retry-fresh.suibak", buildCurrentBackupForConfirmTest(t))
		status, msg, raw = fenceConfirm(t, srv, cookie, freshPreview.uploadID)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("fresh restore after retry failed: status=%d body=%s", status, raw)
		}
		cpFresh := restoreRequireCheckpoint(t, db, instance, cpRetried.LastBatchID)
		if cpFresh.LastBatchID != cpRetried.LastBatchID {
			t.Fatalf("fresh restore changed checkpoint: %d -> %d", cpRetried.LastBatchID, cpFresh.LastBatchID)
		}
		if coreInstance.IsRunning() || coreInstance.GetInstance() != nil {
			t.Fatal("fresh restore started core inside HTTP handler")
		}
		t.Logf("TRAFFIC_RESTORE_FRESH_AFTER_RETRY checkpoint=%d no_duplicate_stop=true scheduler_stopped=true core_stopped=true", cpFresh.LastBatchID)
	})
}
