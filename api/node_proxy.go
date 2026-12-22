package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

const (
	HeaderNodeID     = "X-SUI-Node-ID"
	HeaderProxyHop   = "X-SUI-Proxy-Hop"
	HeaderHubUser    = "X-SUI-Hub-User"
	HeaderProxyError = "X-SUI-Proxy-Error"
)

// isReservedLocalRoute protects hub-only endpoints from ever being proxied to a remote node.
func isReservedLocalRoute(relPath string) bool {
	if relPath == "" {
		return false
	}
	if !strings.HasPrefix(relPath, "/") {
		relPath = "/" + relPath
	}
	switch relPath {
	case "/login", "/logout", "/nodes", "/fleetBackups", "/users", "/addToken", "/deleteToken", "/changePass":
		return true
	}
	if strings.HasPrefix(relPath, "/nodes/") || strings.HasPrefix(relPath, "/fleetBackups/") {
		return true
	}
	return false
}

// nodeProxyMiddleware transparently forwards authenticated hub API calls carrying
// X-SUI-Node-ID to the target node over yamux (agent) or controlled HTTP (pull).
func nodeProxyMiddleware(groupBase string, actorFn func(*gin.Context) string, nodeSvc *service.NodeService, registry *service.NodeRegistry) gin.HandlerFunc {
	if nodeSvc == nil {
		nodeSvc = &service.NodeService{}
	}
	if registry == nil {
		registry = service.DefaultNodeRegistry
	}
	trimmedBase := strings.TrimSuffix(groupBase, "/")

	return func(c *gin.Context) {
		rawNodeID := strings.TrimSpace(c.GetHeader(HeaderNodeID))
		if rawNodeID == "" || strings.EqualFold(rawNodeID, "local") {
			c.Next()
			return
		}

		relPath := strings.TrimPrefix(c.Request.URL.Path, trimmedBase)
		if isReservedLocalRoute(relPath) {
			c.Next()
			return
		}

		if c.GetHeader(HeaderProxyHop) != "" {
			c.Header(HeaderProxyError, "proxy_loop")
			c.AbortWithStatusJSON(http.StatusBadRequest, Msg{
				Success: false,
				Msg:     "proxy loop detected",
				Obj:     gin.H{"code": "PROXY_LOOP"},
			})
			return
		}

		nodeID, err := strconv.ParseUint(rawNodeID, 10, 64)
		if err != nil || nodeID == 0 {
			c.AbortWithStatusJSON(http.StatusBadRequest, Msg{
				Success: false,
				Msg:     "invalid node id",
				Obj:     gin.H{"code": "INVALID_NODE_ID"},
			})
			return
		}

		node, err := nodeSvc.GetNodeByID(uint(nodeID))
		if err != nil {
			c.AbortWithStatusJSON(http.StatusNotFound, Msg{
				Success: false,
				Msg:     "node not found",
				Obj:     gin.H{"code": "NODE_NOT_FOUND"},
			})
			return
		}
		if !node.Enabled {
			c.AbortWithStatusJSON(http.StatusForbidden, Msg{
				Success: false,
				Msg:     "node disabled",
				Obj:     gin.H{"code": "NODE_DISABLED"},
			})
			return
		}
		if node.ConnectMode == model.NodeConnectAgent && node.Capability == model.NodeCapabilityMonitor {
			c.Header(HeaderProxyError, "node_monitor_only")
			c.AbortWithStatusJSON(http.StatusNotImplemented, Msg{
				Success: false,
				Msg:     "node is monitor-only and cannot be managed remotely",
				Obj:     gin.H{"code": "NODE_MONITOR_ONLY"},
			})
			return
		}

		actor := ""
		if actorFn != nil {
			actor = actorFn(c)
		}

		if !strings.HasPrefix(relPath, "/") {
			relPath = "/" + relPath
		}

		var proxy *httputil.ReverseProxy
		switch node.ConnectMode {
		case model.NodeConnectAgent:
			state := registry.GetState(node.NodeKey)
			if !state.Online {
				writeNodeOffline(c)
				return
			}
			nodeKey := node.NodeKey
			target := &url.URL{Scheme: "http", Host: "node-tunnel"}
			transport := &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
					return registry.OpenStream(nodeKey)
				},
			}
			proxy = newManagedReverseProxy(target, relPath, "", actor, transport)
		case model.NodeConnectPull:
			target, parseErr := url.Parse(strings.TrimRight(node.ApiUrl, "/"))
			if parseErr != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
				c.Header(HeaderProxyError, "invalid_target")
				c.AbortWithStatusJSON(http.StatusBadGateway, Msg{
					Success: false,
					Msg:     "invalid pull target url",
					Obj:     gin.H{"code": "INVALID_TARGET"},
				})
				return
			}
			transport := &http.Transport{
				TLSClientConfig: &tls.Config{
					InsecureSkipVerify: node.SkipTlsVerify, // #nosec G402 -- explicit per-node setting
				},
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     60 * time.Second,
			}
			proxy = newManagedReverseProxy(target, relPath, node.ApiToken, actor, transport)
		default:
			c.AbortWithStatusJSON(http.StatusBadGateway, Msg{
				Success: false,
				Msg:     "unsupported node connect mode",
				Obj:     gin.H{"code": "UNSUPPORTED_MODE"},
			})
			return
		}

		proxy.ServeHTTP(c.Writer, c.Request)
		c.Abort()
	}
}

func newManagedReverseProxy(target *url.URL, relPath, pullToken, actor string, transport http.RoundTripper) *httputil.ReverseProxy {
	targetPathPrefix := strings.TrimRight(target.Path, "/")
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1, // stream downloads/exports immediately without buffering
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.URL.Path = targetPathPrefix + relPath
			req.URL.RawPath = ""
			req.Host = target.Host

			// Strip hub auth & routing headers to prevent credential leak and recursion.
			req.Header.Del("Cookie")
			req.Header.Del("Authorization")
			req.Header.Del(HeaderNodeID)
			req.Header.Del("Origin")
			req.Header.Del("Referer")
			req.Header.Del("Token")

			req.Header.Set(HeaderProxyHop, "1")
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			if actor != "" {
				req.Header.Set(HeaderHubUser, actor)
			}
			if pullToken != "" {
				req.Header.Set("Token", pullToken)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// Map upstream 401/auth errors to 502 so the hub frontend never logs out the admin.
			if resp.StatusCode == http.StatusUnauthorized {
				_ = resp.Body.Close()
				body, _ := json.Marshal(Msg{
					Success: false,
					Msg:     "upstream node authentication failed",
					Obj: map[string]any{
						"code":           "UPSTREAM_AUTH_FAILED",
						"upstreamStatus": resp.StatusCode,
					},
				})
				resp.StatusCode = http.StatusBadGateway
				resp.Status = http.StatusText(http.StatusBadGateway)
				resp.Header.Set("Content-Type", "application/json; charset=utf-8")
				resp.Header.Set(HeaderProxyError, "upstream_auth")
				resp.Header.Del("Set-Cookie")
				resp.Header.Del("Content-Encoding")
				resp.ContentLength = int64(len(body))
				resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
				resp.Body = io.NopCloser(bytes.NewReader(body))
				return nil
			}
			resp.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, service.ErrNodeOffline) {
				rw.Header().Set(HeaderProxyError, "node_offline")
				rw.Header().Set("Content-Type", "application/json; charset=utf-8")
				rw.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(rw).Encode(Msg{
					Success: false,
					Msg:     "node offline",
					Obj:     map[string]any{"code": "NODE_OFFLINE"},
				})
				return
			}
			rw.Header().Set(HeaderProxyError, "upstream_error")
			rw.Header().Set("Content-Type", "application/json; charset=utf-8")
			rw.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(rw).Encode(Msg{
				Success: false,
				Msg:     "upstream node error: " + err.Error(),
				Obj:     map[string]any{"code": "UPSTREAM_ERROR"},
			})
		},
	}
	return proxy
}

func writeNodeOffline(c *gin.Context) {
	c.Header(HeaderProxyError, "node_offline")
	c.AbortWithStatusJSON(http.StatusServiceUnavailable, Msg{
		Success: false,
		Msg:     "node offline",
		Obj:     gin.H{"code": "NODE_OFFLINE"},
	})
}
