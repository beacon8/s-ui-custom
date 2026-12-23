package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestHubLinkHotConnectAndDisconnect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	t.Setenv("SUI_HUB_URL", "")
	t.Setenv("SUI_HUB_NODE_KEY", "")
	t.Setenv("SUI_HUB_SECRET", "")
	t.Setenv("SUI_HUB_ENV_FILE", filepath.Join(t.TempDir(), "nonexistent-hub.env"))
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}

	reg := service.NewNodeRegistry()
	nodeSvc := &service.NodeService{DB: database.GetDB(), Registry: reg}

	hubEngine := gin.New()
	hubEngine.GET("/app/agent/ws", AgentWSHandler(nodeSvc, reg))
	hub := httptest.NewServer(hubEngine)
	defer hub.Close()

	nodeRes, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "Hot-Link-Node",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityPanel,
	}, hub.URL+"/app")
	if err != nil {
		t.Fatal(err)
	}

	// Start manager on secondary side.
	mgrCtx, mgrCancel := context.WithCancel(context.Background())
	defer mgrCancel()
	panelChild := gin.New()
	panelChild.GET("/status", func(c *gin.Context) { c.JSON(http.StatusOK, Msg{Success: true}) })
	service.DefaultEmbeddedAgentManager.Start(mgrCtx, panelChild)
	defer service.DefaultEmbeddedAgentManager.Stop()

	// Mount /hubLink API.
	apiEngine := gin.New()
	registerHubLinkRoutes(apiEngine.Group("/api"))
	apiSrv := httptest.NewServer(apiEngine)
	defer apiSrv.Close()

	// 1. Hot-connect via POST /api/hubLink.
	payload, _ := json.Marshal(map[string]any{
		"enabled":  true,
		"hubUrl":   hub.URL + "/app",
		"nodeKey":  nodeRes.Node.NodeKey,
		"secret":   nodeRes.Secret,
		"insecure": true,
	})
	resp, err := http.Post(apiSrv.URL+"/api/hubLink", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), nodeRes.Secret) {
		t.Fatalf("POST /hubLink unexpected (%d) or leaked secret: %s", resp.StatusCode, string(raw))
	}
	waitForNodeOnline(t, reg, nodeRes.Node.NodeKey, true)

	// GET /api/hubLink reports connected=true, source=db, and never leaks secret.
	gResp, err := http.Get(apiSrv.URL + "/api/hubLink")
	if err != nil {
		t.Fatal(err)
	}
	gRaw, _ := io.ReadAll(gResp.Body)
	_ = gResp.Body.Close()
	if !strings.Contains(string(gRaw), `"source":"db"`) || !strings.Contains(string(gRaw), `"hasSecret":true`) || strings.Contains(string(gRaw), nodeRes.Secret) {
		t.Fatalf("GET /hubLink unexpected: %s", string(gRaw))
	}

	// 2. Hot-disconnect via POST /api/hubLink enabled=false.
	offPayload, _ := json.Marshal(map[string]any{
		"enabled": false,
		"hubUrl":  hub.URL + "/app",
		"nodeKey": nodeRes.Node.NodeKey,
	})
	oResp, err := http.Post(apiSrv.URL+"/api/hubLink", "application/json", bytes.NewReader(offPayload))
	if err != nil {
		t.Fatal(err)
	}
	_ = oResp.Body.Close()
	waitForNodeOnline(t, reg, nodeRes.Node.NodeKey, false)

	// Allow brief settle for status update.
	time.Sleep(50 * time.Millisecond)
	if service.DefaultEmbeddedAgentManager.Status().Connected {
		t.Fatal("expected manager Status().Connected=false after disable")
	}
}
