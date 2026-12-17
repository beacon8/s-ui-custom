package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func confirmedRestoreBody(uploadID string) string {
	return fmt.Sprintf(`{"uploadId":%q,"confirmOverwrite":true,"confirmDisconnect":true}`, uploadID)
}

func TestConfirmedDefaultRestoreStopsRunningCoreAndRestarts(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restarts atomic.Int32
		fenceSwapRestart(t, func() error { restarts.Add(1); return nil })
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		if err := (&service.SettingService{}).SetConfig(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`); err != nil {
			t.Fatal(err)
		}
		sentinel := &model.Client{Name: "default-confirmed-restore", Enable: true, Remark: "before-backup", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(sentinel).Error; err != nil {
			t.Fatal(err)
		}
		backup := buildCurrentBackupForConfirmTest(t)
		if err := db.Model(sentinel).Update("remark", "live-after-backup").Error; err != nil {
			t.Fatal(err)
		}
		coreInstance, _ := restoreTrafficCore(t)
		preview := fencePreview(t, srv, cookie, "confirmed-default.suibak", backup)

		status, msg, raw := fenceConfirm(t, srv, cookie, preview.uploadID)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "明确确认覆盖") || !strings.Contains(msg.Msg, "old tracker can still hold traffic") {
			t.Fatalf("unconfirmed restore with running core: status=%d body=%s", status, raw)
		}
		if !coreInstance.IsRunning() || coreInstance.GetInstance() == nil || fencePendingCount() != 1 {
			t.Fatal("unconfirmed restore stopped core or consumed preview")
		}
		status, msg, raw = fenceReq(t, srv, cookie, http.MethodPost, "/restoreConfirm", "", confirmedRestoreBody(preview.uploadID))
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("confirmed restore: status=%d body=%s", status, raw)
		}
		if coreInstance.IsRunning() || coreInstance.GetInstance() != nil {
			t.Fatal("confirmed restore did not stop old core")
		}
		var restored model.Client
		if err := db.First(&restored, sentinel.Id).Error; err != nil || restored.Name != "default-confirmed-restore" || restored.Remark != "before-backup" {
			t.Fatalf("restored client=%+v err=%v", restored, err)
		}
		if restarts.Load() != 1 {
			t.Fatalf("restart calls=%d want 1", restarts.Load())
		}
	})
}

func TestConfirmedDefaultRestoreRollbackRestoresCoreService(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restarts atomic.Int32
		fenceSwapRestart(t, func() error { restarts.Add(1); return nil })
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		if err := (&service.SettingService{}).SetConfig(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`); err != nil {
			t.Fatal(err)
		}
		sentinel := &model.Client{Name: "default-confirmed-rollback", Enable: true, Remark: "before-backup", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(sentinel).Error; err != nil {
			t.Fatal(err)
		}
		backup := buildCurrentBackupForConfirmTest(t)
		if err := db.Model(sentinel).Update("remark", "live-after-backup").Error; err != nil {
			t.Fatal(err)
		}
		coreInstance, _ := restoreTrafficCore(t)
		oldBox := coreInstance.GetInstance()
		previousHook := database.MigrationCommitHook
		database.MigrationCommitHook = func() error { return errRollback248 }
		defer func() { database.MigrationCommitHook = previousHook }()
		preview := fencePreview(t, srv, cookie, "confirmed-default-rollback.suibak", backup)
		status, msg, raw := fenceReq(t, srv, cookie, http.MethodPost, "/restoreConfirm", "", confirmedRestoreBody(preview.uploadID))
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "原数据库保持安全") || !strings.Contains(msg.Msg, "核心服务已恢复") {
			t.Fatalf("confirmed rollback response: status=%d body=%s", status, raw)
		}
		var live model.Client
		if err := db.First(&live, sentinel.Id).Error; err != nil || live.Remark != "live-after-backup" {
			t.Fatalf("rollback changed original database: %+v err=%v", live, err)
		}
		if !coreInstance.IsRunning() || coreInstance.GetInstance() == nil || coreInstance.GetInstance() == oldBox {
			t.Fatal("definite restore failure did not restore core service")
		}
		if restarts.Load() != 0 {
			t.Fatalf("failed restore scheduled a full restart: %d", restarts.Load())
		}
	})
}

func TestConfirmedDefaultRestoreBlocksGenerationMismatch(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restarts atomic.Int32
		fenceSwapRestart(t, func() error { restarts.Add(1); return nil })
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		if err := (&service.SettingService{}).SetConfig(`{"log":{"level":"error"},"inbounds":[],"outbounds":[]}`); err != nil {
			t.Fatal(err)
		}
		sentinel := &model.Client{Name: "default-confirmed-stale", Enable: true, Remark: "before-backup", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(sentinel).Error; err != nil {
			t.Fatal(err)
		}
		backup := buildCurrentBackupForConfirmTest(t)
		if err := db.Model(sentinel).Update("remark", "live-after-backup").Error; err != nil {
			t.Fatal(err)
		}
		coreInstance, _ := restoreTrafficCore(t)
		retire := service.BindResetStatsScheduler(db, 99, true, true, 60)
		t.Cleanup(retire)
		preview := fencePreview(t, srv, cookie, "confirmed-default-stale.suibak", backup)
		status, msg, raw := fenceReq(t, srv, cookie, http.MethodPost, "/restoreConfirm", "", confirmedRestoreBody(preview.uploadID))
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "代次或目标已变化") {
			t.Fatalf("stale generation response: status=%d body=%s", status, raw)
		}
		if !coreInstance.IsRunning() || coreInstance.GetInstance() == nil {
			t.Fatal("generation mismatch stopped the old core")
		}
		var live model.Client
		if err := db.First(&live, sentinel.Id).Error; err != nil || live.Remark != "live-after-backup" {
			t.Fatalf("generation mismatch changed original database: %+v err=%v", live, err)
		}
		if restarts.Load() != 0 {
			t.Fatalf("blocked restore scheduled restart: %d", restarts.Load())
		}
	})
}
