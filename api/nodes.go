package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/service"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/hashicorp/yamux"
	"gorm.io/gorm"
)

func registerNodeRoutes(g *gin.RouterGroup) {
	svc := &service.NodeService{}
	nodes := g.Group("/nodes")
	{
		nodes.GET("", func(c *gin.Context) {
			resp, err := svc.ListNodes()
			if err != nil {
				jsonMsg(c, "nodes", err)
				return
			}
			jsonObj(c, resp, nil)
		})
		nodes.GET("/:id/history", func(c *gin.Context) {
			id, err := parseNodeIDParam(c)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			points, err := svc.History(id)
			if err != nil {
				handleNodeDBErr(c, err)
				return
			}
			jsonObj(c, points, nil)
		})
		nodes.POST("", func(c *gin.Context) {
			var req service.NodeCreateRequest
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body: " + err.Error()})
				return
			}
			res, err := svc.CreateNode(req, inferHubBaseURL(c, g.BasePath()))
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonMsgObj(c, "save", res, nil)
		})
		nodes.PATCH("/:id", func(c *gin.Context) {
			id, err := parseNodeIDParam(c)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			var req service.NodeUpdateRequest
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid request body: " + err.Error()})
				return
			}
			view, err := svc.UpdateNode(id, req)
			if err != nil {
				handleNodeDBErr(c, err)
				return
			}
			jsonMsgObj(c, "save", view, nil)
		})
		nodes.DELETE("/:id", func(c *gin.Context) {
			id, err := parseNodeIDParam(c)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			if err := svc.DeleteNode(id); err != nil {
				handleNodeDBErr(c, err)
				return
			}
			jsonMsg(c, "del", nil)
		})
		nodes.POST("/:id/rotateSecret", func(c *gin.Context) {
			id, err := parseNodeIDParam(c)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			res, err := svc.RotateSecret(id, inferHubBaseURL(c, g.BasePath()))
			if err != nil {
				handleNodeDBErr(c, err)
				return
			}
			jsonMsgObj(c, "save", res, nil)
		})
		nodes.POST("/:id/refreshEgress", func(c *gin.Context) {
			id, err := parseNodeIDParam(c)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
			defer cancel()
			if err := svc.RefreshEgress(ctx, id); err != nil {
				if errors.Is(err, service.ErrNodeOffline) {
					c.JSON(http.StatusServiceUnavailable, Msg{
						Success: false,
						Msg:     "node offline",
						Obj:     gin.H{"code": "NODE_OFFLINE"},
					})
					return
				}
				handleNodeDBErr(c, err)
				return
			}
			jsonMsg(c, "save", nil)
		})
		nodes.POST("/:id/test", func(c *gin.Context) {
			id, err := parseNodeIDParam(c)
			if err != nil {
				c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
				return
			}
			ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
			defer cancel()
			snap, err := svc.TestPullNode(ctx, id)
			if err != nil {
				c.JSON(http.StatusBadGateway, Msg{Success: false, Msg: err.Error()})
				return
			}
			jsonObj(c, snap, nil)
		})
	}
}

func parseNodeIDParam(c *gin.Context) (uint, error) {
	raw := strings.TrimSpace(c.Param("id"))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errors.New("invalid node id")
	}
	return uint(id), nil
}

func handleNodeDBErr(c *gin.Context, err error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusNotFound, Msg{Success: false, Msg: "node not found"})
		return
	}
	c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: err.Error()})
}

func inferHubBaseURL(c *gin.Context, groupBase string) string {
	scheme := "http"
	if requestIsHTTPS(c) {
		scheme = "https"
	}
	host := c.Request.Host
	base := strings.TrimRight(groupBase, "/")
	base = strings.TrimSuffix(base, "/apiv2")
	base = strings.TrimSuffix(base, "/api")
	return fmt.Sprintf("%s://%s%s", scheme, host, base)
}

// AgentWSHandler terminates incoming agent reverse-tunnel WebSocket connections.
// It must be mounted OUTSIDE gzip, SameOrigin, and session middleware.
func AgentWSHandler(nodeSvc *service.NodeService, registry *service.NodeRegistry) gin.HandlerFunc {
	if nodeSvc == nil {
		nodeSvc = &service.NodeService{}
	}
	if registry == nil {
		registry = service.DefaultNodeRegistry
	}
	return func(c *gin.Context) {
		nodeKey := strings.TrimSpace(c.GetHeader("X-SUI-Node-Key"))
		tsStr := strings.TrimSpace(c.GetHeader("X-SUI-Agent-Ts"))
		nonce := strings.TrimSpace(c.GetHeader("X-SUI-Agent-Nonce"))
		sig := strings.TrimSpace(c.GetHeader("X-SUI-Agent-Sig"))
		mode := strings.ToLower(strings.TrimSpace(c.GetHeader("X-SUI-Agent-Mode")))

		if nodeKey == "" || tsStr == "" || nonce == "" || sig == "" || mode == "" {
			c.JSON(http.StatusUnauthorized, Msg{Success: false, Msg: "missing handshake headers"})
			return
		}
		if mode != model.NodeCapabilityPanel && mode != model.NodeCapabilityMonitor && mode != model.NodeCapabilityRelay {
			c.JSON(http.StatusBadRequest, Msg{Success: false, Msg: "invalid agent mode"})
			return
		}

		node, err := nodeSvc.GetNodeByKey(nodeKey)
		if err != nil {
			c.JSON(http.StatusUnauthorized, Msg{Success: false, Msg: "unknown node"})
			return
		}
		if !node.Enabled || node.ConnectMode != model.NodeConnectAgent {
			c.JSON(http.StatusForbidden, Msg{Success: false, Msg: "node disabled or not agent mode"})
			return
		}
		if err := registry.VerifyAgentHandshake(node.SecretHash, nodeKey, tsStr, nonce, mode, sig, time.Now()); err != nil {
			c.JSON(http.StatusUnauthorized, Msg{Success: false, Msg: err.Error()})
			return
		}

		// Clear http.Server initial read/write deadlines before hijacking so long-lived
		// tunnels are never killed at ReadTimeout/WriteTimeout (5m default).
		rc := http.NewResponseController(c.Writer)
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Time{})

		wsConn, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{
			InsecureSkipVerify: true, // Authenticated by HMAC-SHA256 handshake above
		})
		if err != nil {
			logger.Warning("agent ws accept failed:", err)
			return
		}
		wsConn.SetReadLimit(-1)

		ctx, cancel := context.WithCancel(c.Request.Context())
		defer cancel()

		netConn := websocket.NetConn(ctx, wsConn, websocket.MessageBinary)
		session, err := yamux.Client(netConn, service.NewNodeYamuxConfig())
		if err != nil {
			_ = wsConn.Close(websocket.StatusInternalError, "yamux failed")
			return
		}

		// Open control stream synchronously before registering session so Stream 1
		// is guaranteed to be the control stream.
		ctrlConn, err := session.OpenStream()
		if err != nil {
			_ = session.Close()
			_ = wsConn.Close(websocket.StatusInternalError, "control stream failed")
			return
		}
		initMsg, _ := json.Marshal(service.NodeControlMessage{Type: "hello_ack"})
		initMsg = append(initMsg, '\n')
		_ = ctrlConn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := ctrlConn.Write(initMsg); err != nil {
			_ = ctrlConn.Close()
			_ = session.Close()
			_ = wsConn.Close(websocket.StatusInternalError, "control init failed")
			return
		}
		_ = ctrlConn.SetWriteDeadline(time.Time{})

		unregister := registry.RegisterAgentSession(nodeKey, mode, session, ctrlConn)
		now := time.Now().Unix()
		nodeSvc.UpdateLastSeen(nodeKey, now)
		defer func() {
			unregister()
			nodeSvc.UpdateLastSeen(nodeKey, time.Now().Unix())
			_ = ctrlConn.Close()
			_ = session.Close()
			_ = wsConn.Close(websocket.StatusNormalClosure, "closed")
		}()

		scanner := bufio.NewScanner(ctrlConn)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		for scanner.Scan() {
			var msg service.NodeControlMessage
			if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
				continue
			}
			switch msg.Type {
			case "heartbeat":
				if msg.Snapshot != nil {
					registry.RecordSnapshot(nodeKey, *msg.Snapshot, true)
				}
			}
		}
	}
}
