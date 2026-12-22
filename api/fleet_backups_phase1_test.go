package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func TestFleetBackupPhase1Enhancements(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origRestart := triggerRestart
	triggerRestart = func() error { return nil }
	defer func() { triggerRestart = origRestart }()

	hubDir := t.TempDir()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", hubDir)
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	hubDB := database.GetDB()
	if err := hubDB.Create(&model.User{Username: "root", Password: "pw"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := hubDB.Create(&model.Client{Name: "seed-c1", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}).Error; err != nil {
		t.Fatal(err)
	}

	reg := service.NewNodeRegistry()
	origReg := service.DefaultNodeRegistry
	service.DefaultNodeRegistry = reg
	defer func() { service.DefaultNodeRegistry = origReg }()
	nodeSvc := &service.NodeService{DB: hubDB, Registry: reg}
	fbSvc := &service.FleetBackupService{DB: hubDB, Registry: reg}

	engine := gin.New()
	engine.GET("/app/agent/ws", AgentWSHandler(nodeSvc, reg))
	apiGroup := engine.Group("/app/api")
	apiGroup.Use(func(c *gin.Context) {
		c.Set(tokenUserKey, "root")
		c.Next()
	})
	registerNodeRoutes(apiGroup)
	registerFleetBackupRoutes(apiGroup, &ApiService{})

	srv := httptest.NewServer(engine)
	defer srv.Close()

	// Build a real valid .suibak payload in memory for upload tests.
	var validBuf bytes.Buffer
	if _, err := database.BuildBackupFromDB(hubDB, config.DBSQLite, "stats,changes", &validBuf); err != nil {
		t.Fatal(err)
	}

	uploadMultipart := func(filename string, data []byte, targetKey, remark string) (*http.Response, []byte) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(data)
		if targetKey != "" {
			_ = mw.WriteField("targetKey", targetKey)
		}
		if remark != "" {
			_ = mw.WriteField("remark", remark)
		}
		_ = mw.Close()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/app/api/fleetBackups/archives/upload", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, raw
	}

	// 1a. Invalid .suibak MUST be rejected.
	badResp, badBody := uploadMultipart("bad.suibak", []byte("<html>not a backup</html>"), "external", "bad")
	if badResp.StatusCode == http.StatusOK {
		t.Fatalf("expected invalid upload to fail, got 200: %s", string(badBody))
	}

	// 1b. Valid external .suibak succeeds with trigger="upload".
	okResp, okBody := uploadMultipart("good.suibak", validBuf.Bytes(), "external", "uploaded-note")
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("valid upload failed HTTP %d: %s", okResp.StatusCode, string(okBody))
	}
	var upEnv struct {
		Success bool              `json:"success"`
		Obj     model.FleetBackup `json:"obj"`
	}
	if err := json.Unmarshal(okBody, &upEnv); err != nil || !upEnv.Success || upEnv.Obj.Trigger != model.FleetTriggerUpload || upEnv.Obj.TargetRole != model.NodeRoleExternal {
		t.Fatalf("unexpected upload response: %s", string(okBody))
	}
	uploadedID := upEnv.Obj.Id

	// 2. VerifyArchive: valid -> tampered -> missing.
	verRes, err := fbSvc.VerifyArchive(uploadedID)
	if err != nil || !verRes.Valid || len(verRes.Tables) == 0 {
		t.Fatalf("expected verify valid, got %+v err=%v", verRes, err)
	}
	absPath, err := fbSvc.ResolveArchivePath(&upEnv.Obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absPath, append(validBuf.Bytes(), 'X'), 0o600); err != nil {
		t.Fatal(err)
	}
	tamperRes, err := fbSvc.VerifyArchive(uploadedID)
	if err != nil || tamperRes.Valid {
		t.Fatalf("expected tampered archive verify=false, got %+v err=%v", tamperRes, err)
	}
	_ = os.Remove(absPath)
	missRes, err := fbSvc.VerifyArchive(uploadedID)
	if err != nil || missRes.Valid {
		t.Fatalf("expected missing archive verify=false, got %+v err=%v", missRes, err)
	}

	// 3. allTargets dynamic plan covers newly added secondary node automatically.
	allTrue := true
	pName := "dynamic-all"
	sched := model.FleetScheduleDaily
	ret := 1
	plan, err := fbSvc.CreatePlan(service.FleetBackupPlanInput{
		Name:         &pName,
		AllTargets:   &allTrue,
		ScheduleType: &sched,
		Retention:    &ret,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Connect a brand-new panel secondary AFTER plan creation.
	childEngine := gin.New()
	childEngine.GET("/getdb", func(c *gin.Context) {
		var buf bytes.Buffer
		_, _ = database.BuildBackupFromDB(hubDB, config.DBSQLite, c.Query("exclude"), &buf)
		c.Data(http.StatusOK, "application/octet-stream", buf.Bytes())
	})
	secRes, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "New-SG",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityPanel,
	}, srv.URL+"/app")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	agent, err := service.NewNodeAgent(service.NodeAgentConfig{
		HubURL:         srv.URL + "/app",
		NodeKey:        secRes.Node.NodeKey,
		Secret:         secRes.Secret,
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
		_ = agent.Run(ctx)
	}()
	waitForNodeOnline(t, reg, secRes.Node.NodeKey, true)

	// Coverage before run: both local and New-SG are neverBackedUp, BOTH coveredByPlan=true (due to dynamic allTargets!).
	covBefore, err := fbSvc.GetCoverage()
	if err != nil {
		t.Fatal(err)
	}
	if covBefore.TotalSupported != 2 || covBefore.NeverBackedUp != 2 || covBefore.Uncovered != 0 {
		t.Fatalf("unexpected coverage before run: %+v", covBefore)
	}

	// Run dynamic plan -> must back up both local AND newly added New-SG!
	runRes, err := fbSvc.RunPlanNow(context.Background(), plan.Id, "root")
	if err != nil || runRes.Status != model.FleetStatusSuccess || len(runRes.Results) != 2 {
		t.Fatalf("dynamic allTargets plan failed: %+v err=%v", runRes, err)
	}

	// Coverage after run: neverBackedUp == 0.
	covAfter, err := fbSvc.GetCoverage()
	if err != nil || covAfter.NeverBackedUp != 0 {
		t.Fatalf("expected neverBackedUp=0 after dynamic plan, got %+v err=%v", covAfter, err)
	}

	// 4. Archive lock: prevent DELETE (409), skip in batchDelete, AND protect from scheduled retention!
	var localSched model.FleetBackup
	if err := hubDB.Where("target_key = ? AND trigger = ?", "local", model.FleetTriggerScheduled).First(&localSched).Error; err != nil {
		t.Fatal(err)
	}
	locked := true
	remark := "golden-keep"
	if _, err := fbSvc.UpdateArchive(localSched.Id, &locked, &remark); err != nil {
		t.Fatal(err)
	}
	// HTTP DELETE locked archive -> 409 ARCHIVE_LOCKED.
	dReq, _ := http.NewRequest(http.MethodDelete, fmt.Sprintf("%s/app/api/fleetBackups/archives/%d", srv.URL, localSched.Id), nil)
	dResp, err := http.DefaultClient.Do(dReq)
	if err != nil {
		t.Fatal(err)
	}
	dBody, _ := io.ReadAll(dResp.Body)
	_ = dResp.Body.Close()
	if dResp.StatusCode != http.StatusConflict || !strings.Contains(string(dBody), "ARCHIVE_LOCKED") {
		t.Fatalf("expected 409 ARCHIVE_LOCKED, got %d: %s", dResp.StatusCode, string(dBody))
	}
	// BatchDelete skips locked and deletes unlocked (uploadedID).
	bdPayload, _ := json.Marshal(map[string][]uint{"ids": {localSched.Id, uploadedID, 99999}})
	bdReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/app/api/fleetBackups/archives/batchDelete", bytes.NewReader(bdPayload))
	bdReq.Header.Set("Content-Type", "application/json")
	bdResp, err := http.DefaultClient.Do(bdReq)
	if err != nil {
		t.Fatal(err)
	}
	bdBody, _ := io.ReadAll(bdResp.Body)
	_ = bdResp.Body.Close()
	if bdResp.StatusCode != http.StatusOK || !strings.Contains(string(bdBody), fmt.Sprintf(`"skippedLockedIds":[%d]`, localSched.Id)) || !strings.Contains(string(bdBody), fmt.Sprintf(`"deletedIds":[%d]`, uploadedID)) {
		t.Fatalf("unexpected batchDelete resp (%d): %s", bdResp.StatusCode, string(bdBody))
	}
	// Run plan again with retention=1: locked scheduled archive MUST still exist!
	if _, err := fbSvc.RunPlanNow(context.Background(), plan.Id, "root"); err != nil {
		t.Fatal(err)
	}
	var stillLocked model.FleetBackup
	if err := hubDB.First(&stillLocked, localSched.Id).Error; err != nil || !stillLocked.Locked || stillLocked.Remark != "golden-keep" {
		t.Fatalf("locked scheduled archive was pruned or altered: %+v err=%v", stillLocked, err)
	}

	// 5. Logs trigger filter + runId filter + prune.
	logsUp, err := fbSvc.ListLogs(1, 20, "", "", "", model.FleetTriggerUpload, "")
	if err != nil || logsUp.Total < 2 {
		t.Fatalf("expected >=2 upload logs (1 fail + 1 success), got %+v err=%v", logsUp, err)
	}
	oldLog := model.FleetBackupLog{
		RunId: "bk_old", Action: model.FleetActionBackup, Trigger: model.FleetTriggerManual,
		TargetKey: "local", TargetRole: model.NodeRolePrimary, TargetName: "hub",
		Status: model.FleetStatusSuccess, StartedAt: time.Now().Unix() - 40*86400, FinishedAt: time.Now().Unix() - 40*86400,
	}
	if err := hubDB.Create(&oldLog).Error; err != nil {
		t.Fatal(err)
	}
	byRun, err := fbSvc.ListLogs(1, 10, "", "", "", "", "bk_old")
	if err != nil || byRun.Total != 1 {
		t.Fatalf("expected 1 log for runId=bk_old, got %+v err=%v", byRun, err)
	}
	pruned, err := fbSvc.PruneLogs(30)
	if err != nil || pruned != 1 {
		t.Fatalf("expected pruned=1 log older than 30d, got %d err=%v", pruned, err)
	}
	if _, err := fbSvc.PruneLogs(999); err == nil {
		t.Fatal("expected error for olderThanDays > 365")
	}

	cancel()
	<-agentDone
}
