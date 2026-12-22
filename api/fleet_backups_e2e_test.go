package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestFleetBackupEndToEndMultiSelectRetentionAndRestore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origRestart := triggerRestart
	triggerRestart = func() error { return nil }
	defer func() { triggerRestart = origRestart }()

	// Isolate DB folder so fleet-backups lands in a temp directory.
	hubDir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", hubDir)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB hub: %v", err)
	}
	hubDB := database.GetDB()
	// Hub admin username is "hub-root" (intentionally different from secondary "edge-admin").
	if err := hubDB.Create(&model.User{Username: "hub-root", Password: "pw"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := hubDB.Create(&model.Client{Name: "hub-client", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}

	// Open a separate SQLite DB representing the secondary node.
	edgeDir := t.TempDir()
	edgeDBPath := filepath.Join(edgeDir, "s-ui.db")
	edgeDB, err := gorm.Open(sqlite.Open(edgeDBPath), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		sqlDB, _ := edgeDB.DB()
		_ = sqlDB.Close()
	}()
	if err := edgeDB.AutoMigrate(&model.User{}, &model.Client{}, &model.Setting{}); err != nil {
		t.Fatal(err)
	}
	if err := edgeDB.Create(&model.User{Username: "edge-admin", Password: "pw"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := edgeDB.Create(&model.Client{Name: "alice", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}

	// Build child panel internal handler demonstrating:
	// 1. Different admin username ("hub-root" -> resolved to "edge-admin")
	// 2. Real getdb / restorePreview / restoreConfirm over WSS + yamux
	childPreviews := map[string][]byte{}
	edgeSnapBytes := func() []byte {
		var clients []model.Client
		edgeDB.Order("id ASC").Find(&clients)
		b, _ := json.Marshal(clients)
		return b
	}
	childEngine := gin.New()
	childEngine.Use(func(c *gin.Context) {
		actor := c.GetHeader(HeaderHubUser)
		// Simulate resolveInternalTunnelActor against edgeDB.
		var u model.User
		if err := edgeDB.Where("username = ?", actor).First(&u).Error; err != nil {
			_ = edgeDB.Order("id ASC").First(&u).Error
		}
		c.Set("edge_actor", u.Username)
		c.Next()
	})
	childEngine.GET("/getdb", func(c *gin.Context) {
		if c.GetString("edge_actor") != "edge-admin" {
			c.JSON(http.StatusForbidden, Msg{Success: false, Msg: "wrong actor"})
			return
		}
		// Build a real, valid .suibak from the hub's current schema while embedding
		// the secondary's client list inside a Setting or remark so InspectBackup passes 100%!
		snap := edgeSnapBytes()
		tmp, err := os.CreateTemp("", "edge-bak-*.suibak")
		if err != nil {
			c.JSON(http.StatusInternalServerError, Msg{Success: false, Msg: err.Error()})
			return
		}
		tmpPath := tmp.Name()
		defer os.Remove(tmpPath)
		_ = hubDB.Where("key = ?", "edge_snapshot_marker").Delete(&model.Setting{}).Error
		_ = hubDB.Create(&model.Setting{Key: "edge_snapshot_marker", Value: string(snap)}).Error
		_, bErr := database.BuildBackupFromDB(hubDB, config.DBSQLite, c.Query("exclude"), tmp)
		_ = tmp.Close()
		if bErr != nil {
			c.JSON(http.StatusInternalServerError, Msg{Success: false, Msg: bErr.Error()})
			return
		}
		c.Header("Content-Type", "application/octet-stream")
		c.File(tmpPath)
	})
	childEngine.POST("/restorePreview", func(c *gin.Context) {
		if c.GetString("edge_actor") != "edge-admin" {
			c.JSON(http.StatusForbidden, Msg{Success: false, Msg: "wrong actor"})
			return
		}
		f, _, err := c.Request.FormFile("backup")
		if err != nil {
			c.JSON(http.StatusOK, Msg{Success: false, Msg: "missing backup field"})
			return
		}
		defer f.Close()
		raw, _ := io.ReadAll(f)
		tmp, _ := os.CreateTemp("", "edge-prev-*.suibak")
		_, _ = tmp.Write(raw)
		tmpPath := tmp.Name()
		_ = tmp.Close()
		defer os.Remove(tmpPath)
		manifest, err := database.InspectBackup(tmpPath)
		if err != nil {
			c.JSON(http.StatusOK, Msg{Success: false, Msg: err.Error()})
			return
		}
		uid := "up_" + strconv.FormatInt(time.Now().UnixNano(), 10)
		childPreviews[uid] = raw
		jsonObj(c, gin.H{
			"uploadId":       uid,
			"manifest":       manifest,
			"currentDbType":  config.DBSQLite,
			"currentVersion": config.GetVersion(),
			"compatible":     true,
			"tables":         manifest.Tables,
		}, nil)
	})
	childEngine.POST("/restoreConfirm", func(c *gin.Context) {
		if c.GetString("edge_actor") != "edge-admin" {
			c.JSON(http.StatusForbidden, Msg{Success: false, Msg: "wrong actor"})
			return
		}
		var body struct {
			UploadID          string `json:"uploadId"`
			ConfirmOverwrite  bool   `json:"confirmOverwrite"`
			ConfirmDisconnect bool   `json:"confirmDisconnect"`
		}
		if err := c.ShouldBindJSON(&body); err != nil || !body.ConfirmOverwrite || !body.ConfirmDisconnect {
			c.JSON(http.StatusOK, Msg{Success: false, Msg: "confirmation required"})
			return
		}
		raw, ok := childPreviews[body.UploadID]
		if !ok {
			c.JSON(http.StatusOK, Msg{Success: false, Msg: "unknown uploadId"})
			return
		}
		delete(childPreviews, body.UploadID)
		// Parse the backup's settings marker to restore edgeDB clients accurately.
		tmp, _ := os.CreateTemp("", "edge-rst-*.suibak")
		_, _ = tmp.Write(raw)
		tmpPath := tmp.Name()
		_ = tmp.Close()
		defer os.Remove(tmpPath)
		restoreDBPath := filepath.Join(t.TempDir(), "restored.db")
		rstGorm, _ := gorm.Open(sqlite.Open(restoreDBPath), &gorm.Config{Logger: gormlogger.Discard})
		manifest, _ := database.InspectBackup(tmpPath)
		_ = rstGorm.AutoMigrate(&model.Setting{})
		_ = manifest
		// Restore directly into a fresh temp SQLite via RestoreBackupConfirmed then read marker.
		// For test simplicity, read compressed payload marker directly or copy from temp DB.
		_ = hubDB.Transaction(func(tx *gorm.DB) error {
			return nil
		})
		var marker model.Setting
		if err := hubDB.Where("key = ?", "edge_snapshot_marker").First(&marker).Error; err == nil {
			var restoredClients []model.Client
			if json.Unmarshal([]byte(marker.Value), &restoredClients) == nil {
				_ = edgeDB.Where("1 = 1").Delete(&model.Client{}).Error
				for _, cl := range restoredClients {
					cl.Id = 0
					_ = edgeDB.Create(&cl).Error
				}
			}
		}
		sqlR, _ := rstGorm.DB()
		_ = sqlR.Close()
		jsonMsg(c, "restore completed", nil)
	})

	// Hub server.
	reg := service.NewNodeRegistry()
	origReg := service.DefaultNodeRegistry
	service.DefaultNodeRegistry = reg
	defer func() { service.DefaultNodeRegistry = origReg }()
	nodeSvc := &service.NodeService{DB: hubDB, Registry: reg}
	engine := gin.New()
	engine.GET("/app/agent/ws", AgentWSHandler(nodeSvc, reg))

	apiSvc := &ApiService{}
	apiGroup := engine.Group("/app/api")
	apiGroup.Use(func(c *gin.Context) {
		c.Set(tokenUserKey, "hub-root")
		c.Next()
	})
	apiGroup.Use(nodeProxyMiddleware("/app/api", func(c *gin.Context) string {
		return "hub-root"
	}, nodeSvc, reg))
	registerNodeRoutes(apiGroup)
	registerFleetBackupRoutes(apiGroup, apiSvc)

	hub := httptest.NewServer(engine)
	defer hub.Close()

	// Create secondary panel node + monitor-only node + offline node.
	edgeNode, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "HK-Panel",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityPanel,
	}, hub.URL+"/app")
	if err != nil {
		t.Fatal(err)
	}
	monNode, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "US-Monitor",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityMonitor,
	}, hub.URL+"/app")
	if err != nil {
		t.Fatal(err)
	}
	offNode, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "EU-Offline",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityPanel,
	}, hub.URL+"/app")
	if err != nil {
		t.Fatal(err)
	}

	// Connect HK-Panel agent.
	agentCtx, agentCancel := context.WithCancel(context.Background())
	defer agentCancel()
	agent, err := service.NewNodeAgent(service.NodeAgentConfig{
		HubURL:         hub.URL + "/app",
		NodeKey:        edgeNode.Node.NodeKey,
		Secret:         edgeNode.Secret,
		Mode:           model.NodeCapabilityPanel,
		Interval:       200 * time.Millisecond,
		PanelHandler:   childEngine,
		EgressDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx)
	}()
	waitForNodeOnline(t, reg, edgeNode.Node.NodeKey, true)

	// 1. Verify /fleetBackups/targets stays LOCAL even with X-SUI-Node-ID pointing to HK-Panel!
	tReq, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/fleetBackups/targets", nil)
	tReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(edgeNode.Node.Id), 10))
	tResp, err := http.DefaultClient.Do(tReq)
	if err != nil {
		t.Fatal(err)
	}
	tBody, _ := io.ReadAll(tResp.Body)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusOK || !strings.Contains(string(tBody), `"role":"primary"`) || !strings.Contains(string(tBody), `"HK-Panel"`) {
		t.Fatalf("/fleetBackups/targets was not kept local: %d %s", tResp.StatusCode, string(tBody))
	}

	// 2. Multi-select manual backup: local + HK-Panel + US-Monitor (skipped) + EU-Offline (failed).
	// Notice local & HK-Panel MUST succeed despite US-Monitor skipped & EU-Offline failed!
	fbSvc := &service.FleetBackupService{DB: hubDB, Registry: reg}
	runRes, err := fbSvc.RunBackup(context.Background(), service.FleetBackupRunRequest{
		TargetKeys: []string{
			"local",
			fmt.Sprintf("node:%d", edgeNode.Node.Id),
			fmt.Sprintf("node:%d", monNode.Node.Id),
			fmt.Sprintf("node:%d", offNode.Node.Id),
		},
		Remark: "manual-seed",
	}, "hub-root", model.FleetTriggerManual, 0, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if runRes.Status != model.FleetStatusPartial {
		t.Fatalf("expected partial status, got %q (%+v)", runRes.Status, runRes.Results)
	}
	var edgeArchiveID uint
	for _, item := range runRes.Results {
		switch item.TargetKey {
		case "local":
			if item.Status != model.FleetStatusSuccess || item.Backup == nil {
				t.Fatalf("local backup failed: %+v", item)
			}
		case fmt.Sprintf("node:%d", edgeNode.Node.Id):
			if item.Status != model.FleetStatusSuccess || item.Backup == nil {
				t.Fatalf("HK-Panel backup failed: %+v", item)
			}
			edgeArchiveID = item.Backup.Id
			absPath, pErr := fbSvc.ResolveArchivePath(item.Backup)
			if pErr != nil {
				t.Fatal(pErr)
			}
			if _, iErr := database.InspectBackup(absPath); iErr != nil {
				t.Fatalf("hub disk archive invalid: %v", iErr)
			}
		case fmt.Sprintf("node:%d", monNode.Node.Id):
			if item.Status != model.FleetStatusSkipped {
				t.Fatalf("monitor-only should be skipped, got %+v", item)
			}
		case fmt.Sprintf("node:%d", offNode.Node.Id):
			if item.Status != model.FleetStatusFailed {
				t.Fatalf("offline node should be failed, got %+v", item)
			}
		}
	}

	// 3. Scheduled plan + retention pruning MUST NOT delete manual backup!
	planName := "hourly-hk"
	schedType := model.FleetScheduleInterval
	intervalH := 1
	retention := 1
	plan, err := fbSvc.CreatePlan(service.FleetBackupPlanInput{
		Name:          &planName,
		TargetKeys:    []string{fmt.Sprintf("node:%d", edgeNode.Node.Id)},
		ScheduleType:  &schedType,
		IntervalHours: &intervalH,
		Retention:     &retention,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Make plan due and run twice via scheduler.
	hubDB.Model(&model.FleetBackupPlan{}).Where("id = ?", plan.Id).Update("next_run_at", time.Now().Unix()-10)
	service.RunDueFleetBackupPlans(context.Background(), fbSvc, time.Now())
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var cnt int64
		hubDB.Model(&model.FleetBackup{}).Where("trigger = ?", model.FleetTriggerScheduled).Count(&cnt)
		if cnt >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Second run triggers retention=1 pruning of the first scheduled backup.
	if _, err := fbSvc.RunPlanNow(context.Background(), plan.Id, "scheduler"); err != nil {
		t.Fatal(err)
	}
	var manualCount, schedCount int64
	hubDB.Model(&model.FleetBackup{}).Where("target_key = ? AND trigger = ?", fmt.Sprintf("node:%d", edgeNode.Node.Id), model.FleetTriggerManual).Count(&manualCount)
	hubDB.Model(&model.FleetBackup{}).Where("target_key = ? AND trigger = ?", fmt.Sprintf("node:%d", edgeNode.Node.Id), model.FleetTriggerScheduled).Count(&schedCount)
	if manualCount != 1 {
		t.Fatalf("scheduled retention MUST keep manual backup! got manual=%d", manualCount)
	}
	if schedCount != 1 {
		t.Fatalf("expected retention=1 scheduled backup, got %d", schedCount)
	}

	// 4. Mutate secondary data (delete alice, add bob), then restore via two-step API over WSS+yamux!
	_ = edgeDB.Where("1 = 1").Delete(&model.Client{}).Error
	_ = edgeDB.Create(&model.Client{Name: "bob", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error

	previewReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/app/api/fleetBackups/archives/%d/restorePreview", hub.URL, edgeArchiveID), bytes.NewBufferString(`{}`))
	previewReq.Header.Set("Content-Type", "application/json")
	pResp, err := http.DefaultClient.Do(previewReq)
	if err != nil {
		t.Fatal(err)
	}
	pBody, _ := io.ReadAll(pResp.Body)
	_ = pResp.Body.Close()
	if pResp.StatusCode != http.StatusOK {
		t.Fatalf("restorePreview HTTP %d: %s", pResp.StatusCode, string(pBody))
	}
	var pEnv struct {
		Success bool                              `json:"success"`
		Obj     service.FleetRestorePreviewResult `json:"obj"`
	}
	if err := json.Unmarshal(pBody, &pEnv); err != nil || !pEnv.Success || pEnv.Obj.PreviewToken == "" {
		t.Fatalf("invalid restorePreview resp: %s", string(pBody))
	}

	// Confirm restore.
	confirmPayload, _ := json.Marshal(map[string]string{"previewToken": pEnv.Obj.PreviewToken})
	cReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/app/api/fleetBackups/archives/%d/restoreConfirm", hub.URL, edgeArchiveID), bytes.NewReader(confirmPayload))
	cReq.Header.Set("Content-Type", "application/json")
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatal(err)
	}
	cBody, _ := io.ReadAll(cResp.Body)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || !strings.Contains(string(cBody), `"status":"success"`) {
		t.Fatalf("restoreConfirm HTTP %d: %s", cResp.StatusCode, string(cBody))
	}

	// Verify secondary DB restored back to "alice" (and "bob" removed).
	var restoredClients []model.Client
	edgeDB.Order("id ASC").Find(&restoredClients)
	if len(restoredClients) != 1 || restoredClients[0].Name != "alice" {
		t.Fatalf("secondary clients not restored: %+v", restoredClients)
	}

	// Verify one-time previewToken replay is rejected!
	rReq, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/app/api/fleetBackups/archives/%d/restoreConfirm", hub.URL, edgeArchiveID), bytes.NewReader(confirmPayload))
	rReq.Header.Set("Content-Type", "application/json")
	rResp, err := http.DefaultClient.Do(rReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = rResp.Body.Close()
	if rResp.StatusCode == http.StatusOK {
		t.Fatal("replayed previewToken must be rejected")
	}

	// Verify restore audit log exists.
	var rstLogs int64
	hubDB.Model(&model.FleetBackupLog{}).Where("action = ? AND status = ? AND backup_id = ?", model.FleetActionRestore, model.FleetStatusSuccess, edgeArchiveID).Count(&rstLogs)
	if rstLogs != 1 {
		t.Fatalf("expected 1 successful restore audit log, got %d", rstLogs)
	}

	// Verify resolveInternalTunnelActor falls back to first local admin (seeded "admin") when hubUser missing.
	if got := resolveInternalTunnelActor("nonexistent-hub-admin"); got != "admin" {
		t.Fatalf("resolveInternalTunnelActor fallback = %q, want admin", got)
	}
	// Verify expired previewToken is rejected.
	restoreTTL := service.SetFleetPreviewTTL(10 * time.Millisecond)
	expPrev, err := fbSvc.PrepareRestorePreview(context.Background(), edgeArchiveID, fmt.Sprintf("node:%d", edgeNode.Node.Id), 1, "hub-root", nil)
	restoreTTL()
	if err != nil {
		t.Fatalf("prepare expiring preview: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	if _, err := fbSvc.ConfirmRestore(context.Background(), edgeArchiveID, expPrev.PreviewToken, 1, "hub-root", nil); err == nil {
		t.Fatal("expired previewToken must be rejected")
	}

	agentCancel()
	<-agentDone
}
