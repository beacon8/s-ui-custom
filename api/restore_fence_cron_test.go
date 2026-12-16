package api

import (
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/cronjob"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

func fenceCronStart(t *testing.T) *cronjob.CronJob {
	t.Helper()
	c := cronjob.NewCronJob()
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("CronJob.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := c.StopAndWait(ctx); err != nil {
			t.Errorf("cleanup CronJob.StopAndWait: %v", err)
		}
	})
	return c
}

func fenceCronRestart(t *testing.T, c *cronjob.CronJob) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.StopAndWait(ctx); err != nil {
		t.Fatalf("StopAndWait: %v", err)
	}
	if err := c.Start(time.UTC, 0, 60); err != nil {
		t.Fatalf("Start after switch: %v", err)
	}
}

func TestRestoreFenceCronGenerationAndResultHandling(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		oldCron := fenceCronStart(t)

		backup := buildCurrentBackupForConfirmTest(t)
		preview := fencePreview(t, srv, cookie, "cron-restore.suibak", backup)
		// A cron task already admitted in the current generation blocks the
		// DB switch without consuming the preview.
		if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(0); !ok || reason != "" {
			t.Fatalf("old cron generation entry: ok=%v reason=%q", ok, reason)
		}
		status, msg, raw := fenceConfirm(t, srv, cookie, preview.uploadID)
		fenceAssertBusy(t, status, msg, raw)
		if fencePendingCount() != 1 {
			t.Fatalf("busy restore consumed preview: count=%d", fencePendingCount())
		}
		service.DatabaseSwitchFence.EndNormal()

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var once sync.Once
		afterRestorePreviewRevalidate = func(string) {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		t.Cleanup(func() { afterRestorePreviewRevalidate = nil })
		restoreCh := make(chan fenceResult, 1)
		go func() {
			body, _ := json.Marshal(map[string]string{"uploadId": preview.uploadID})
			restoreCh <- fenceDoAuth(cookie, srv, http.MethodPost, "/restoreConfirm", "", string(body))
		}()
		fenceWaitSignal(t, entered, "restore switch exclusive")

		duringSwitch := cronjob.NewCronJob()
		if err := duringSwitch.Start(time.UTC, 0, 60); err == nil {
			t.Fatal("CronJob.Start during restore switch unexpected succeeded")
		}
		if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(0); ok || reason != service.DatabaseSwitchBusyMessage {
			t.Fatalf("old cron generation during switch: ok=%v reason=%q", ok, reason)
		}
		releaseFn()
		res := fenceWaitResult(t, restoreCh, "restore confirm")
		if res.status != http.StatusOK || !res.msg.Success {
			t.Fatalf("restore confirm failed: status=%d body=%s", res.status, res.raw)
		}

		generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration()
		if !ok || reason != "" || generation != 1 {
			t.Fatalf("generation after successful restore: generation=%d ok=%v reason=%q", generation, ok, reason)
		}
		if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(0); ok || reason != service.DatabaseSwitchStaleGenerationMessage {
			t.Fatalf("old cron generation after restore: ok=%v reason=%q", ok, reason)
		}
		// Real StopAndWait/Start on the same CronJob continues only at the new
		// generation after the successful replacement.
		fenceCronRestart(t, oldCron)
		cookie.client = loginClientResource(t, srv)

		// Explicit pre-write validation failure never invalidates the current
		// generation or stops the current scheduler.
		badPreview := fencePreview(t, srv, cookie, "cron-bad.suibak", backup)
		if err := os.WriteFile(badPreview.path, []byte("not a valid backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		status, badMsg, badRaw := fenceConfirm(t, srv, cookie, badPreview.uploadID)
		if status != http.StatusOK || badMsg.Success {
			t.Fatalf("corrupt preview restore unexpectedly succeeded: status=%d body=%s", status, badRaw)
		}
		if got, ok, reason := service.DatabaseSwitchFence.CaptureGeneration(); !ok || reason != "" || got != generation {
			t.Fatalf("pre-write failure changed generation: got=%d want=%d ok=%v reason=%q", got, generation, ok, reason)
		}
		probe := cronjob.NewCronJob()
		if err := probe.Start(time.UTC, 0, 60); err != nil {
			t.Fatalf("Start after pre-write failure: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := probe.StopAndWait(ctx); err != nil {
			cancel()
			t.Fatalf("probe StopAndWait: %v", err)
		}
		cancel()

		// Uncertain commit keeps quarantine active: old/new generation entries
		// and a new Start are all rejected until manual verification/restart.
		uncertainPreview := fencePreview(t, srv, cookie, "cron-uncertain.suibak", buildCurrentBackupForConfirmTest(t))
		status, uncertainMsg, uncertainRaw := fenceConfirmWithUncertainCommit(t, srv, cookie, uncertainPreview.uploadID, errors.New("injected uncertain cron restore"))
		if status != http.StatusOK || uncertainMsg.Success || !strings.Contains(uncertainMsg.Msg, "manual verification") {
			t.Fatalf("uncertain restore response status=%d body=%s", status, uncertainRaw)
		}
		if _, ok, _ := service.DatabaseSwitchFence.CaptureGeneration(); ok {
			t.Fatal("fence still capturable after uncertain restore outcome")
		}
		if err := cronjob.NewCronJob().Start(time.UTC, 0, 60); err == nil {
			t.Fatal("CronJob.Start succeeded under quarantine")
		}
	})
}

func TestImportDBSwitchCronGenerationAndResultHandling(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	fenceReset(t)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	srv, token, _ := clientResourceServer(t)
	panel := loginClientResource(t, srv)
	cookie, _ := fenceAuthPair(srv, panel, token)
	db := database.GetDB()
	_ = db
	oldCron := fenceCronStart(t)

	snapshot := fenceSQLiteSnapshot(t)
	preview := fencePreview(t, srv, cookie, "cron-import.suibak", buildCurrentBackupForConfirmTest(t))

	// Explicit pre-write import rejection must not invalidate the generation.
	status, msg, raw := fenceUpload(t, srv, cookie, "/importdb", "db", "invalid.db", []byte("not a sqlite database"))
	if status != http.StatusOK || msg.Success {
		t.Fatalf("invalid import unexpectedly succeeded: status=%d body=%s", status, raw)
	}
	if generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration(); !ok || reason != "" || generation != 0 {
		t.Fatalf("pre-write import changed generation: gen=%d ok=%v reason=%q", generation, ok, reason)
	}

	// Old cron generation admission blocks import busy and preserves preview.
	if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(0); !ok || reason != "" {
		t.Fatalf("old cron generation entry: ok=%v reason=%q", ok, reason)
	}
	busy := fenceSubMultipartDo(srv, cookie, "/importdb", "db", "busy.db", snapshot)
	if busy.err != nil || busy.status != http.StatusOK || busy.msg.Success ||
		!strings.Contains(busy.msg.Msg, "another database operation is in progress") {
		t.Fatalf("busy import: err=%v status=%d body=%s", busy.err, busy.status, busy.raw)
	}
	if fencePendingCount() != 1 {
		t.Fatalf("busy import consumed preview: count=%d", fencePendingCount())
	}
	if _, err := fileExists(preview.path); err != nil {
		t.Fatalf("busy import removed preview file: %v", err)
	}
	service.DatabaseSwitchFence.EndNormal()

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)
	previousImport := importDatabaseFile
	t.Cleanup(func() { importDatabaseFile = previousImport })
	importDatabaseFile = func(file multipart.File) error {
		close(entered)
		<-release
		return previousImport(file)
	}
	importCh := make(chan fenceResult, 1)
	go func() {
		importCh <- fenceSubMultipartDo(srv, cookie, "/importdb", "db", "snapshot.db", snapshot)
	}()
	fenceWaitSignal(t, entered, "import switch exclusive")
	if err := cronjob.NewCronJob().Start(time.UTC, 0, 60); err == nil {
		t.Fatal("CronJob.Start during import switch unexpectedly succeeded")
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(0); ok || reason != service.DatabaseSwitchBusyMessage {
		t.Fatalf("old cron generation during import switch: ok=%v reason=%q", ok, reason)
	}
	releaseFn()
	res := fenceWaitResult(t, importCh, "importdb")
	if res.status != http.StatusOK || !res.msg.Success {
		t.Fatalf("importdb failed: status=%d body=%s", res.status, res.raw)
	}
	importDatabaseFile = previousImport
	if generation, ok, reason := service.DatabaseSwitchFence.CaptureGeneration(); !ok || reason != "" || generation != 1 {
		t.Fatalf("generation after import: gen=%d ok=%v reason=%q", generation, ok, reason)
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterNormalForGeneration(0); ok || reason != service.DatabaseSwitchStaleGenerationMessage {
		t.Fatalf("old cron generation after import: ok=%v reason=%q", ok, reason)
	}
	fenceCronRestart(t, oldCron)
	cookie.client = loginClientResource(t, srv)

	// Committed import with a failed post-import step keeps quarantine and
	// rejects new Start until manual verification.
	previousEnsure := ensureSubscriptionShortCodesAfterImport
	ensureSubscriptionShortCodesAfterImport = func() error { return errors.New("injected ensure failure") }
	ensureRes := fenceSubMultipartDo(srv, cookie, "/importdb", "db", "quarantine.db", snapshot)
	ensureSubscriptionShortCodesAfterImport = previousEnsure
	if ensureRes.err != nil || ensureRes.status != http.StatusOK || ensureRes.msg.Success ||
		!strings.Contains(ensureRes.msg.Msg, "manual verification") {
		t.Fatalf("post-import ensure failure response: err=%v status=%d body=%s", ensureRes.err, ensureRes.status, ensureRes.raw)
	}
	if _, ok, _ := service.DatabaseSwitchFence.CaptureGeneration(); ok {
		t.Fatal("fence still capturable after post-import failure")
	}
	if err := cronjob.NewCronJob().Start(time.UTC, 0, 60); err == nil {
		t.Fatal("CronJob.Start succeeded after post-import quarantine")
	}
}
