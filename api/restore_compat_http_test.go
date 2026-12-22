package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

func closeAPICompatDB() {
	if db := database.GetDB(); db != nil {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}
}

func rewriteCompatManifestBytes(t *testing.T, data []byte, mutate func(map[string]any)) []byte {
	t.Helper()
	first := bytes.IndexByte(data, '\n')
	if first < 0 {
		t.Fatal("backup missing magic line")
	}
	rest := data[first+1:]
	second := bytes.IndexByte(rest, '\n')
	if second < 0 {
		t.Fatal("backup missing manifest line")
	}
	var manifest map[string]any
	if err := json.Unmarshal(rest[:second], &manifest); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	mutate(manifest)
	line, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 0, len(data)+len(line))
	out = append(out, data[:first+1]...)
	out = append(out, line...)
	out = append(out, '\n')
	out = append(out, rest[second+1:]...)
	return out
}

func buildAPICompatBackup(t *testing.T, sourceBackend, version string) []byte {
	t.Helper()
	closeAPICompatDB()
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	var sourceDSN string
	if sourceBackend == config.DBPostgres {
		sourceDSN = clientResourcePGDSN(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", sourceDSN)
	} else {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
	}
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("source InitDB %s: %v", sourceBackend, err)
	}
	db := database.GetDB()
	client := &model.Client{
		Name: "xengine-alice", Enable: true,
		Config:   json.RawMessage(`{"trojan":{"password":"pw-xengine"}}`),
		Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[{"type":"external","uri":"https://example.invalid/xengine"}]`),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 7, TotalDown: 9, BaseUp: 2, BaseDown: 3, OnlineAt: 1700000010, Cycle: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "xengine-alice", DateTime: 60, Direction: true, Traffic: 11}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Changes{DateTime: 5, Actor: "xengine-admin", Key: "clients", Action: "new", Obj: json.RawMessage(`"xengine-alice"`)}).Error; err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := database.BuildBackup(&buf, "stats,changes"); err != nil {
		t.Fatalf("BuildBackup: %v", err)
	}
	closeAPICompatDB()
	return rewriteCompatManifestBytes(t, buf.Bytes(), func(m map[string]any) {
		m["schemaVersion"] = version
	})
}

func seedAPICompatTargetSentinel(t *testing.T, db *gorm.DB) {
	t.Helper()
	sentinel := &model.Client{Name: "xengine-target-sentinel", Enable: true, Remark: "keep", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(sentinel).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientUsage{ClientId: sentinel.Id, TotalUp: 99, TotalDown: 88}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "xengine-target-sentinel", DateTime: 999, Direction: true, Traffic: 777}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Changes{DateTime: 999, Actor: "xengine-target-sentinel", Key: "clients", Action: "custom", Obj: json.RawMessage(`"keep"`)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TABLE xengine_unrelated_keep (id INTEGER PRIMARY KEY, note TEXT)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO xengine_unrelated_keep (id, note) VALUES (9, 'keep')`).Error; err != nil {
		t.Fatal(err)
	}
}

func verifyAPICompatTarget(t *testing.T, db *gorm.DB, targetBackend string) {
	t.Helper()
	var client model.Client
	if err := db.Where("name = ?", "xengine-alice").First(&client).Error; err != nil {
		t.Fatalf("restored client missing: %v", err)
	}
	if !strings.Contains(string(client.Config), "pw-xengine") || !strings.Contains(string(client.Links), "https://example.invalid/xengine") {
		t.Fatalf("restored client credentials/links changed: %+v links=%s", client, client.Links)
	}
	var usage model.ClientUsage
	if err := db.Where("client_id = ?", client.Id).First(&usage).Error; err != nil || usage.TotalUp != 7 || usage.TotalDown != 9 || usage.BaseUp != 2 || usage.BaseDown != 3 || usage.Cycle != 1 {
		t.Fatalf("restored client usage = %+v err=%v", usage, err)
	}
	var sentinel, sentinelUsage, unrelated, stats, changes int64
	db.Model(&model.Client{}).Where("name = ?", "xengine-target-sentinel").Count(&sentinel)
	db.Model(&model.ClientUsage{}).Where("total_up = ?", 99).Count(&sentinelUsage)
	db.Table("xengine_unrelated_keep").Where("id = ? AND note = ?", 9, "keep").Count(&unrelated)
	db.Model(&model.Stats{}).Count(&stats)
	db.Model(&model.Changes{}).Count(&changes)
	if sentinel != 0 || sentinelUsage != 0 {
		t.Fatalf("target sentinel mixed into restored data: client=%d usage=%d", sentinel, sentinelUsage)
	}
	if unrelated != 1 {
		t.Fatalf("unrelated target table lost: %d", unrelated)
	}
	if stats != 0 || changes != 0 {
		t.Fatalf("excluded stats/changes not cleared: stats=%d changes=%d", stats, changes)
	}
	var version model.Setting
	if err := db.Where("key = ?", "version").First(&version).Error; err != nil || version.Value != config.GetVersion() {
		t.Fatalf("stored structure version = %q err=%v, want %s", version.Value, err, config.GetVersion())
	}
	var markers []model.Setting
	if err := db.Where("key LIKE ?", "migration_02%").Find(&markers).Error; err != nil || len(markers) < 3 {
		t.Fatalf("current structure markers missing: %+v err=%v", markers, err)
	}
	gotType, err := config.GetDBType()
	if err != nil || gotType != targetBackend {
		t.Fatalf("database connection type changed: %q err=%v want %s", gotType, err, targetBackend)
	}
}

func TestRestorePreviewConfirmOldVersionExcludedClearHTTP(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restarts atomic.Int32
		fenceSwapRestart(t, func() error { restarts.Add(1); return nil })
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		db := database.GetDB()

		// Build a 1.10.5 package from this same backend first.
		source := &model.Client{Name: "old-source-client", Enable: true, Config: json.RawMessage(`{"trojan":{"password":"pw-old-source"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(source).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: source.Id, TotalUp: 13, TotalDown: 17, BaseUp: 3, BaseDown: 4}).Error; err != nil {
			t.Fatal(err)
		}
		if err := (&service.UserService{}).UpdateFirstUser("admin", "old-source-pass"); err != nil {
			t.Fatal(err)
		}
		var backupBuf bytes.Buffer
		if _, err := database.BuildBackup(&backupBuf, "stats,changes"); err != nil {
			t.Fatal(err)
		}
		backupData := rewriteCompatManifestBytes(t, backupBuf.Bytes(), func(m map[string]any) {
			m["schemaVersion"] = "1.10.5"
		})
		// Mutate the live target and add sentinels after taking the backup.
		if err := db.Where("name = ?", "old-source-client").Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Client{Name: "http-target-sentinel", Enable: true, Remark: "keep", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Stats{Resource: "user", Tag: "http-target-sentinel-stat", DateTime: 999, Direction: true, Traffic: 777}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Changes{DateTime: 999, Actor: "http-target-sentinel-change", Key: "clients", Action: "custom", Obj: json.RawMessage(`"keep"`)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`CREATE TABLE http_unrelated_keep (id INTEGER PRIMARY KEY)`).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO http_unrelated_keep (id) VALUES (5)`).Error; err != nil {
			t.Fatal(err)
		}

		status, msg, raw := fenceUpload(t, srv, cookie, "/restorePreview", "backup", "old-1.10.5.suibak", backupData)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("preview old version status=%d body=%s", status, raw)
		}
		var preview struct {
			UploadID      string                  `json:"uploadId"`
			Compatible    bool                    `json:"compatible"`
			CurrentDBType string                  `json:"currentDbType"`
			Manifest      database.BackupManifest `json:"manifest"`
		}
		iv5DecodeObj(t, msg, &preview)
		if preview.UploadID == "" || !preview.Compatible || preview.CurrentDBType != mustCurrentDBType(t) {
			t.Fatalf("old version preview = %+v raw=%s", preview, raw)
		}
		if preview.Manifest.SchemaVersion != "1.10.5" || preview.Manifest.SchemaLayout != "s-ui-23" || len(preview.Manifest.Excluded) != 2 {
			t.Fatalf("old version preview manifest = %+v", preview.Manifest)
		}
		var sentinelBefore int64
		db.Model(&model.Client{}).Where("name = ?", "http-target-sentinel").Count(&sentinelBefore)
		if sentinelBefore != 1 {
			t.Fatal("preview modified live target")
		}

		status, confirmMsg, confirmRaw := fenceReq(t, srv, cookie, http.MethodPost, "/restoreConfirm", "", confirmedRestoreBody(preview.UploadID))
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("confirm old version status=%d body=%s", status, confirmRaw)
		}
		if restarts.Load() != 1 {
			t.Fatalf("restart calls = %d want 1", restarts.Load())
		}
		var result struct {
			SafetyBackup string `json:"safetyBackup"`
		}
		iv5DecodeObj(t, confirmMsg, &result)
		if result.SafetyBackup == "" {
			t.Fatal("confirm did not return safety backup")
		}
		if _, err := database.InspectBackup(result.SafetyBackup); err != nil {
			t.Fatalf("safety backup invalid: %v", err)
		}
		var restored model.Client
		if err := db.Where("name = ?", "old-source-client").First(&restored).Error; err != nil || !strings.Contains(string(restored.Config), "pw-old-source") {
			t.Fatalf("restored old source client = %+v err=%v", restored, err)
		}
		var sentinelAfter, unrelated, statsCount, changesCount int64
		db.Model(&model.Client{}).Where("name = ?", "http-target-sentinel").Count(&sentinelAfter)
		db.Table("http_unrelated_keep").Where("id = ?", 5).Count(&unrelated)
		db.Model(&model.Stats{}).Count(&statsCount)
		db.Model(&model.Changes{}).Count(&changesCount)
		if sentinelAfter != 0 || unrelated != 1 || statsCount != 0 || changesCount != 0 {
			t.Fatalf("restored target sentinel=%d unrelated=%d stats=%d changes=%d", sentinelAfter, unrelated, statsCount, changesCount)
		}
		if (&service.UserService{}).CheckUser("admin", "old-source-pass", "127.0.0.1") == nil {
			t.Fatal("restored admin credentials missing")
		}
		// Fresh login works after the switch; old cookie is not relied on.
		freshJar, _ := cookiejar.New(nil)
		freshClient := srv.Client()
		freshClient.Jar = freshJar
		iv5LoginReal(t, srv, freshClient, "admin", "old-source-pass")
	})
}

func mustCurrentDBType(t *testing.T) string {
	t.Helper()
	dbType, err := config.GetDBType()
	if err != nil {
		t.Fatal(err)
	}
	return dbType
}

func TestRestoreConfirmRejectsNewerVersionBeforeStoppingCore(t *testing.T) {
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
		sentinel := &model.Client{Name: "newer-version-sentinel", Enable: true, Remark: "before", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(sentinel).Error; err != nil {
			t.Fatal(err)
		}
		var backupBuf bytes.Buffer
		if _, err := database.BuildBackup(&backupBuf, ""); err != nil {
			t.Fatal(err)
		}
		newer := rewriteCompatManifestBytes(t, backupBuf.Bytes(), func(m map[string]any) {
			m["schemaVersion"] = "99.0.0"
		})
		coreInstance, _ := restoreTrafficCore(t)
		status, msg, raw := fenceUpload(t, srv, cookie, "/restorePreview", "backup", "newer.suibak", newer)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("newer preview status=%d body=%s", status, raw)
		}
		var preview struct {
			UploadID   string `json:"uploadId"`
			Compatible bool   `json:"compatible"`
			Reason     string `json:"reason"`
		}
		iv5DecodeObj(t, msg, &preview)
		if preview.UploadID == "" || preview.Compatible || !strings.Contains(preview.Reason, "newer than current") {
			t.Fatalf("newer preview = %+v raw=%s", preview, raw)
		}
		status, confirmMsg, confirmRaw := fenceReq(t, srv, cookie, http.MethodPost, "/restoreConfirm", "", confirmedRestoreBody(preview.UploadID))
		if status != http.StatusOK || confirmMsg.Success {
			t.Fatalf("newer confirm unexpectedly succeeded: status=%d body=%s", status, confirmRaw)
		}
		if !coreInstance.IsRunning() || coreInstance.GetInstance() == nil {
			t.Fatal("incompatible/newer backup stopped the running core")
		}
		if restarts.Load() != 0 {
			t.Fatal("rejected newer backup scheduled a restart")
		}
		var live model.Client
		if err := db.First(&live, sentinel.Id).Error; err != nil || live.Remark != "before" {
			t.Fatalf("rejected newer backup changed target: %+v err=%v", live, err)
		}
		// Unknown structure is rejected at preview without touching the core.
		unknown := rewriteCompatManifestBytes(t, backupBuf.Bytes(), func(m map[string]any) {
			m["schemaLayout"] = "s-ui-99"
		})
		status, unknownMsg, unknownRaw := fenceUpload(t, srv, cookie, "/restorePreview", "backup", "unknown.suibak", unknown)
		if status != http.StatusOK || unknownMsg.Success {
			t.Fatalf("unknown layout preview unexpectedly succeeded: status=%d body=%s", status, unknownRaw)
		}
		if !coreInstance.IsRunning() || restarts.Load() != 0 {
			t.Fatal("unknown structure preview stopped the core or restarted")
		}
	})
}

func TestRestoreCompatCrossEngineHTTPBothDirections(t *testing.T) {
	cases := []struct {
		name          string
		sourceBackend string
		targetBackend string
		version       string
	}{
		{name: "sqlite-to-postgres", sourceBackend: config.DBSQLite, targetBackend: config.DBPostgres, version: "1.10.5"},
		{name: "postgres-to-sqlite", sourceBackend: config.DBPostgres, targetBackend: config.DBSQLite, version: "1.10.6"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backupData := buildAPICompatBackup(t, tc.sourceBackend, tc.version)
			closeAPICompatDB()
			t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
			t.Setenv("SUI_DB_FOLDER", t.TempDir())
			var targetDSN string
			if tc.targetBackend == config.DBPostgres {
				targetDSN = clientResourcePGDSN(t)
				t.Setenv("SUI_DB_TYPE", config.DBPostgres)
				t.Setenv("SUI_DB_DSN", targetDSN)
			} else {
				t.Setenv("SUI_DB_TYPE", "")
				t.Setenv("SUI_DB_DSN", "")
			}
			fenceReset(t)
			var restarts atomic.Int32
			fenceSwapRestart(t, func() error { restarts.Add(1); return nil })
			srv, token, _ := clientResourceServer(t)
			panel := loginClientResource(t, srv)
			cookie, _ := fenceAuthPair(srv, panel, token)
			db := database.GetDB()
			seedAPICompatTargetSentinel(t, db)
			status, msg, raw := fenceUpload(t, srv, cookie, "/restorePreview", "backup", "cross-engine.suibak", backupData)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("cross-engine preview status=%d body=%s", status, raw)
			}
			var preview struct {
				UploadID      string                  `json:"uploadId"`
				Compatible    bool                    `json:"compatible"`
				CurrentDBType string                  `json:"currentDbType"`
				Manifest      database.BackupManifest `json:"manifest"`
			}
			iv5DecodeObj(t, msg, &preview)
			if preview.UploadID == "" || !preview.Compatible || preview.CurrentDBType != tc.targetBackend || preview.Manifest.DBType != tc.sourceBackend {
				t.Fatalf("cross-engine preview = %+v raw=%s", preview, raw)
			}
			if len(preview.Manifest.Excluded) != 2 || preview.Manifest.Excluded[0] != "stats" || preview.Manifest.Excluded[1] != "changes" {
				t.Fatalf("cross-engine preview excluded = %v", preview.Manifest.Excluded)
			}
			status, confirmMsg, confirmRaw := fenceReq(t, srv, cookie, http.MethodPost, "/restoreConfirm", "", confirmedRestoreBody(preview.UploadID))
			if status != http.StatusOK || !confirmMsg.Success {
				t.Fatalf("cross-engine confirm status=%d body=%s", status, confirmRaw)
			}
			if restarts.Load() != 1 {
				t.Fatalf("cross-engine restart calls = %d want 1", restarts.Load())
			}
			verifyAPICompatTarget(t, db, tc.targetBackend)
			if tc.targetBackend == config.DBPostgres {
				if dsn, err := config.GetDBDSN(); err != nil || dsn != targetDSN {
					t.Fatalf("postgres connection config changed: err=%v", err)
				}
			} else if _, err := os.Stat(config.GetDBPath()); err != nil {
				t.Fatalf("sqlite target path changed: %v", err)
			}
		})
	}
}
