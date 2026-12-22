package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func setupFleetTestHub(t *testing.T) (*httptest.Server, *service.NodeService, *service.NodeRegistry) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	if err := database.InitDB(filepath.Join(t.TempDir(), "hub.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}

	reg := service.NewNodeRegistry()
	nodeSvc := &service.NodeService{DB: database.GetDB(), Registry: reg}

	engine := gin.New()
	engine.GET("/app/agent/ws", AgentWSHandler(nodeSvc, reg))

	apiGroup := engine.Group("/app/api")
	// Simulated authenticated hub admin session.
	apiGroup.Use(func(c *gin.Context) {
		c.Set("test_user", "hub-root")
		c.Next()
	})
	apiGroup.Use(nodeProxyMiddleware("/app/api", func(c *gin.Context) string {
		return c.GetString("test_user")
	}, nodeSvc, reg))
	registerNodeRoutes(apiGroup)
	apiGroup.GET("/status", func(c *gin.Context) {
		c.JSON(http.StatusOK, Msg{Success: true, Msg: "local-hub", Obj: gin.H{"source": "hub"}})
	})
	apiGroup.GET("/users", func(c *gin.Context) {
		c.JSON(http.StatusOK, Msg{Success: true, Msg: "local-users", Obj: gin.H{"source": "hub"}})
	})
	apiGroup.GET("/clients", func(c *gin.Context) {
		c.JSON(http.StatusOK, Msg{Success: true, Msg: "local-clients", Obj: gin.H{"source": "hub"}})
	})
	apiGroup.POST("/clients", func(c *gin.Context) {
		c.JSON(http.StatusOK, Msg{Success: true, Msg: "local-clients-post", Obj: gin.H{"source": "hub"}})
	})
	apiGroup.GET("/stream-big", func(c *gin.Context) {
		c.String(http.StatusOK, "local-stream")
	})

	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv, nodeSvc, reg
}

func waitForNodeOnline(t *testing.T, reg *service.NodeRegistry, nodeKey string, want bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if reg.GetState(nodeKey).Online == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for node %s online=%v (got %v)", nodeKey, want, reg.GetState(nodeKey).Online)
}

func TestFleetAgentTunnelEndToEnd(t *testing.T) {
	hub, nodeSvc, reg := setupFleetTestHub(t)

	// Child panel handler (simulates InternalAPIv2Handler in-process).
	var childWrites atomic.Int64
	childEngine := gin.New()
	childEngine.GET("/status", func(c *gin.Context) {
		c.JSON(http.StatusOK, Msg{
			Success: true,
			Msg:     "child-ok",
			Obj: gin.H{
				"source":   "child-panel",
				"hubUser":  c.GetHeader(HeaderHubUser),
				"proxyHop": c.GetHeader(HeaderProxyHop),
				"cookie":   c.GetHeader("Cookie"),
				"nodeHdr":  c.GetHeader(HeaderNodeID),
			},
		})
	})
	childEngine.POST("/clients", func(c *gin.Context) {
		childWrites.Add(1)
		body, _ := io.ReadAll(c.Request.Body)
		c.JSON(http.StatusOK, Msg{
			Success: true,
			Msg:     "created",
			Obj: gin.H{
				"hubUser": c.GetHeader(HeaderHubUser),
				"body":    string(body),
			},
		})
	})
	childEngine.GET("/stream-big", func(c *gin.Context) {
		c.Data(http.StatusOK, "application/octet-stream", bytes.Repeat([]byte("A"), 256*1024))
	})

	// Create panel agent node & monitor-only agent node.
	panelRes, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "Edge-Panel",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityPanel,
	}, hub.URL+"/app")
	if err != nil {
		t.Fatalf("CreateNode panel: %v", err)
	}
	monRes, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "Edge-Monitor",
		ConnectMode: model.NodeConnectAgent,
		Capability:  model.NodeCapabilityMonitor,
	}, hub.URL+"/app")
	if err != nil {
		t.Fatalf("CreateNode monitor: %v", err)
	}

	// Start panel agent.
	agentCtx, agentCancel := context.WithCancel(context.Background())
	agent, err := service.NewNodeAgent(service.NodeAgentConfig{
		HubURL:         hub.URL + "/app",
		NodeKey:        panelRes.Node.NodeKey,
		Secret:         panelRes.Secret,
		Mode:           model.NodeCapabilityPanel,
		Interval:       200 * time.Millisecond,
		PanelHandler:   childEngine,
		EgressDisabled: true,
		MinBackoff:     50 * time.Millisecond,
		MaxBackoff:     150 * time.Millisecond,
		SummaryProvider: func() service.PanelSummary {
			return service.PanelSummary{
				AppVersion:    "1.10.7",
				CoreRunning:   true,
				ClientsTotal:  12,
				ClientsOnline: 5,
			}
		},
	})
	if err != nil {
		t.Fatalf("NewNodeAgent panel: %v", err)
	}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = agent.Run(agentCtx)
	}()

	waitForNodeOnline(t, reg, panelRes.Node.NodeKey, true)
	// Wait for first heartbeat snapshot.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap := reg.GetState(panelRes.Node.NodeKey).Snapshot; snap != nil && snap.ClientsTotal == 12 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if snap := reg.GetState(panelRes.Node.NodeKey).Snapshot; snap == nil || snap.ClientsTotal != 12 || snap.ClientsOnline != 5 || !snap.CoreRunning {
		t.Fatalf("heartbeat snapshot not recorded properly: %+v", snap)
	}
	if len(reg.History(panelRes.Node.NodeKey)) == 0 {
		t.Fatal("expected at least 1 ring buffer history point")
	}

	// 1. Proxied GET /status through WSS + yamux tunnel.
	req, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/status", nil)
	req.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(panelRes.Node.Id), 10))
	req.Header.Set("Cookie", "s-ui=hub-secret-cookie")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxied GET status: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxied GET status HTTP %d: %s", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), `"source":"child-panel"`) || !strings.Contains(string(body), `"hubUser":"hub-root"`) || !strings.Contains(string(body), `"cookie":""`) || !strings.Contains(string(body), `"nodeHdr":""`) {
		t.Fatalf("unexpected proxied response: %s", string(body))
	}

	// 2. Proxied POST write through tunnel.
	wReq, _ := http.NewRequest(http.MethodPost, hub.URL+"/app/api/clients", strings.NewReader(`{"name":"alice"}`))
	wReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(panelRes.Node.Id), 10))
	wReq.Header.Set("Content-Type", "application/json")
	wResp, err := http.DefaultClient.Do(wReq)
	if err != nil {
		t.Fatalf("proxied POST clients: %v", err)
	}
	_ = wResp.Body.Close()
	if wResp.StatusCode != http.StatusOK || childWrites.Load() != 1 {
		t.Fatalf("proxied POST failed: status=%d writes=%d", wResp.StatusCode, childWrites.Load())
	}

	// 3. Large streaming GET over tunnel.
	sReq, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/stream-big", nil)
	sReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(panelRes.Node.Id), 10))
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatalf("proxied stream GET: %v", err)
	}
	sBody, _ := io.ReadAll(sResp.Body)
	_ = sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK || len(sBody) != 256*1024 {
		t.Fatalf("stream response mismatch: status=%d len=%d", sResp.StatusCode, len(sBody))
	}

	// 4. Reserved routes (/nodes, /users) stay on hub even when X-SUI-Node-ID is set.
	uReq, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/users", nil)
	uReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(panelRes.Node.Id), 10))
	uResp, err := http.DefaultClient.Do(uReq)
	if err != nil {
		t.Fatalf("reserved route GET: %v", err)
	}
	uBody, _ := io.ReadAll(uResp.Body)
	_ = uResp.Body.Close()
	if !strings.Contains(string(uBody), `"source":"hub"`) {
		t.Fatalf("reserved route /users was incorrectly proxied: %s", string(uBody))
	}

	// 5. Anti-loop check.
	lReq, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/status", nil)
	lReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(panelRes.Node.Id), 10))
	lReq.Header.Set(HeaderProxyHop, "1")
	lResp, _ := http.DefaultClient.Do(lReq)
	_ = lResp.Body.Close()
	if lResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 PROXY_LOOP, got %d", lResp.StatusCode)
	}

	// 6. Monitor-only node returns 501.
	mReq, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/status", nil)
	mReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(monRes.Node.Id), 10))
	mResp, _ := http.DefaultClient.Do(mReq)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("expected 501 NODE_MONITOR_ONLY, got %d", mResp.StatusCode)
	}

	// 7. Disconnect marks offline -> 503 NODE_OFFLINE; reconnect restores online.
	agentCancel()
	<-agentDone
	waitForNodeOnline(t, reg, panelRes.Node.NodeKey, false)

	offReq, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/status", nil)
	offReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(panelRes.Node.Id), 10))
	offResp, _ := http.DefaultClient.Do(offReq)
	offBody, _ := io.ReadAll(offResp.Body)
	_ = offResp.Body.Close()
	if offResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(offBody), "NODE_OFFLINE") {
		t.Fatalf("expected 503 NODE_OFFLINE, got %d: %s", offResp.StatusCode, string(offBody))
	}

	// Reconnect.
	reCtx, reCancel := context.WithCancel(context.Background())
	defer reCancel()
	reDone := make(chan struct{})
	go func() {
		defer close(reDone)
		_ = agent.Run(reCtx)
	}()
	waitForNodeOnline(t, reg, panelRes.Node.NodeKey, true)
	reCancel()
	<-reDone
}

func TestFleetPullNodeProxyAndUpstreamAuthMapping(t *testing.T) {
	hub, nodeSvc, _ := setupFleetTestHub(t)

	var return401 atomic.Bool
	childSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if return401.Load() || r.Header.Get("Token") != "child-tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(Msg{Success: false, Msg: "invalid token"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/status") {
			_ = json.NewEncoder(w).Encode(Msg{
				Success: true,
				Obj: gin.H{
					"cpu": 18.5,
					"mem": gin.H{"current": 1000, "total": 4000},
					"net": gin.H{"sent": 5000, "recv": 9000},
					"sys": gin.H{"hostName": "pull-box", "appVersion": "1.10.7", "cpuCount": 2},
					"sbd": gin.H{"running": true, "stats": gin.H{"Uptime": 120}},
					"db":  gin.H{"clients": 7, "inbounds": 2, "outbounds": 3},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(Msg{Success: true, Obj: gin.H{"cookie": r.Header.Get("Cookie"), "tok": r.Header.Get("Token")}})
	}))
	defer childSrv.Close()

	pullRes, err := nodeSvc.CreateNode(service.NodeCreateRequest{
		Name:        "Pull-Box",
		ConnectMode: model.NodeConnectPull,
		ApiUrl:      childSrv.URL + "/child/apiv2",
		ApiToken:    "child-tok-123",
	}, hub.URL+"/app")
	if err != nil {
		t.Fatalf("CreateNode pull: %v", err)
	}

	// Test pull status fetch.
	snap, err := nodeSvc.TestPullNode(context.Background(), pullRes.Node.Id)
	if err != nil {
		t.Fatalf("TestPullNode: %v", err)
	}
	if snap.Hostname != "pull-box" || snap.ClientsTotal != 7 || !snap.CoreRunning {
		t.Fatalf("unexpected pull snapshot: %+v", snap)
	}

	// Proxied call injects Token & strips Cookie.
	req, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/clients", nil)
	req.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(pullRes.Node.Id), 10))
	req.Header.Set("Cookie", "s-ui=hub-cookie")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("pull proxy GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"cookie":""`) || !strings.Contains(string(body), `"tok":"child-tok-123"`) {
		t.Fatalf("unexpected pull proxy resp (%d): %s", resp.StatusCode, string(body))
	}

	// Upstream 401 MUST map to 502 + X-SUI-Proxy-Error: upstream_auth (never 401).
	return401.Store(true)
	aReq, _ := http.NewRequest(http.MethodGet, hub.URL+"/app/api/clients", nil)
	aReq.Header.Set(HeaderNodeID, strconv.FormatUint(uint64(pullRes.Node.Id), 10))
	aResp, err := http.DefaultClient.Do(aReq)
	if err != nil {
		t.Fatalf("pull proxy 401 test: %v", err)
	}
	aBody, _ := io.ReadAll(aResp.Body)
	_ = aResp.Body.Close()
	if aResp.StatusCode != http.StatusBadGateway || aResp.Header.Get(HeaderProxyError) != "upstream_auth" || !strings.Contains(string(aBody), "UPSTREAM_AUTH_FAILED") {
		t.Fatalf("upstream 401 not mapped safely: status=%d hdr=%q body=%s", aResp.StatusCode, aResp.Header.Get(HeaderProxyError), string(aBody))
	}
}
