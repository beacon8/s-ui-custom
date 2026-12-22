package web

import (
	"context"
	"crypto/tls"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/api"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/network"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-contrib/gzip"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

//go:embed *
var content embed.FS

// CustomerPage is the Vite-built public subscription page. It is intentionally
// optional: older development checkouts can start the panel before the
// customer entry was built, in which case the server-rendered fallback is used.
func CustomerPage() ([]byte, error) {
	return content.ReadFile("html/customer.html")
}

// StaticAssets returns the built frontend assets. The subscription server
// serves the same immutable files as the panel so the public page needs no
// second origin.
func StaticAssets() (fs.FS, error) {
	return fs.Sub(content, "html/assets")
}

// trustedProxies are the peers whose X-Forwarded-* headers are believed: the
// loopback and private ranges a reverse proxy in front of the panel lives in.
var trustedProxies = []string{
	"127.0.0.0/8", "::1/128",
	"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7",
	"169.254.0.0/16", "fe80::/10",
}

type Server struct {
	mu             sync.Mutex
	httpServer     *http.Server
	listener       net.Listener
	ctx            context.Context
	cancel         context.CancelFunc
	settingService service.SettingService

	trafficRestoreGuard func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)
}

func NewServer() *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		ctx:    ctx,
		cancel: cancel,
	}
}

// SetTrafficRestoreGuard configures the explicit protected restore mode before
// the server starts. The same holder-supplied callback is passed to both the
// cookie and token API handlers. Nil keeps the legacy unprotected behavior.
func (s *Server) SetTrafficRestoreGuard(guard func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.trafficRestoreGuard = guard
	s.mu.Unlock()
}

func (s *Server) initRouter(guard func(context.Context, string, *database.BackupManifest) (database.RestoreResult, error)) (*gin.Engine, error) {
	if config.IsDebug() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
		gin.SetMode(gin.ReleaseMode)
	}

	engine := gin.Default()

	// gin trusts every proxy by default, so any client could set
	// X-Forwarded-For and forge the address written to the login log. Only a
	// loopback or private peer is a plausible reverse proxy; a direct client
	// from the internet is now reported by its real address.
	if err := engine.SetTrustedProxies(trustedProxies); err != nil {
		return nil, err
	}

	// Load the HTML template
	t := template.New("").Funcs(engine.FuncMap)
	template, err := t.ParseFS(content, "html/index.html")
	if err != nil {
		return nil, err
	}
	engine.SetHTMLTemplate(template)

	base_url, err := s.settingService.GetWebPath()
	if err != nil {
		return nil, err
	}

	webDomain, err := s.settingService.GetWebDomain()
	if err != nil {
		return nil, err
	}

	if webDomain != "" {
		engine.Use(middleware.DomainValidator(webDomain))
	}

	// Agent reverse-tunnel WebSocket endpoint MUST bypass gzip (which breaks
	// http.Hijacker), SameOrigin, and browser session middleware.
	agentWSPath := base_url + "agent/ws"
	engine.GET(agentWSPath, api.AgentWSHandler(nil, nil))

	authKey, encKey, err := api.PanelSessionStoreKeys()
	if err != nil {
		return nil, err
	}

	engine.Use(gzip.Gzip(gzip.DefaultCompression, gzip.WithExcludedPaths([]string{agentWSPath})))
	assetsBasePath := base_url + "assets/"

	sessionMaxAge, err := s.settingService.GetSessionMaxAge()
	if err != nil {
		return nil, err
	}

	store := cookie.NewStore(authKey, encKey)
	// The per-session options set at login only reach the cookie the login
	// response writes. Without the same lifetime on the store, every later
	// response rewrote the cookie as a session cookie, so "remember me" lasted
	// until the browser was closed whatever the operator configured.
	store.Options(api.BaseSessionOptions(sessionMaxAge))
	sessionsMW := sessions.Sessions("s-ui", store)
	engine.Use(func(c *gin.Context) {
		if c.Request.URL.Path == agentWSPath {
			c.Next()
			return
		}
		sessionsMW(c)
	})

	// The panel is an admin surface: nothing may frame it, guess its
	// content types, or learn panel URLs from a Referer. A page the
	// operator visits while logged in could otherwise embed the panel
	// and clickjack it -- the SameOrigin middleware does not stop that,
	// because a click inside a frame posts with the panel's own Origin.
	// The CSP is only frame-ancestors on purpose: a fuller policy has to
	// be fitted to the built frontend (its inline BASE_URL script,
	// Vuetify's inline styles) without breaking it, which is a frontend
	// change, not a header change.
	engine.Use(func(c *gin.Context) {
		c.Header("Content-Security-Policy", "frame-ancestors 'none'")
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "same-origin")
		c.Next()
	})

	engine.Use(func(c *gin.Context) {
		uri := c.Request.RequestURI
		if strings.HasPrefix(uri, assetsBasePath) {
			c.Header("Cache-Control", "max-age=31536000")
		}
	})

	// Serve the assets folder
	assetsFS, err := fs.Sub(content, "html/assets")
	if err != nil {
		panic(err)
	}

	engine.StaticFS(assetsBasePath, http.FS(assetsFS))

	group_apiv2 := engine.Group(base_url + "apiv2")
	apiv2 := api.NewAPIv2Handler(group_apiv2, guard)

	// Only the cookie-authenticated group. apiv2 authenticates with a Token
	// header, which a cross-site page cannot set without the panel answering a
	// CORS preflight it never answers.
	group_api := engine.Group(base_url+"api", middleware.SameOrigin())
	api.NewAPIHandler(group_api, apiv2, guard)

	// Serve index.html as the entry point
	// Handle all other routes by serving index.html
	engine.NoRoute(func(c *gin.Context) {
		if c.Request.URL.Path == strings.TrimSuffix(base_url, "/") {
			c.Redirect(http.StatusTemporaryRedirect, base_url)
			return
		}
		if !strings.HasPrefix(c.Request.URL.Path, base_url) {
			c.String(404, "")
			return
		}
		if c.Request.URL.Path != base_url+"login" && !api.IsLogin(c) {
			c.Redirect(http.StatusTemporaryRedirect, base_url+"login")
			return
		}
		if c.Request.URL.Path == base_url+"login" && api.IsLogin(c) {
			c.Redirect(http.StatusTemporaryRedirect, base_url)
			return
		}
		c.HTML(http.StatusOK, "index.html", gin.H{"BASE_URL": base_url})
	})

	return engine, nil
}

// InternalAPIv2Handler builds an in-process HTTP handler exposing all apiv2
// endpoints at "/" for the embedded panel-mode reverse-tunnel agent.
func (s *Server) InternalAPIv2Handler() http.Handler {
	s.mu.Lock()
	guard := s.trafficRestoreGuard
	s.mu.Unlock()

	engine := gin.New()
	engine.Use(gin.Recovery())
	api.NewInternalAPIv2Handler(engine.Group("/"), guard)
	return engine
}

func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpServer != nil {
		return errors.New("web server already started or previous stop incomplete")
	}
	// Start already holds s.mu; read the configured guard once under that lock
	// and pass it into route construction so SetTrafficRestoreGuard cannot
	// deadlock against a running startup.
	guard := s.trafficRestoreGuard
	engine, err := s.initRouter(guard)
	if err != nil {
		return err
	}

	certFile, err := s.settingService.GetCertFile()
	if err != nil {
		return err
	}
	keyFile, err := s.settingService.GetKeyFile()
	if err != nil {
		return err
	}
	listen, err := s.settingService.GetListen()
	if err != nil {
		return err
	}
	port, err := s.settingService.GetPort()
	if err != nil {
		return err
	}
	listenAddr := net.JoinHostPort(listen, strconv.Itoa(port))
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	// Both or neither. This was an OR, so setting only one of the two put the
	// server into TLS mode with half a configuration and failed to start with
	// an error that named neither setting.
	switch {
	case certFile != "" && keyFile != "":
		webDomain, err := s.settingService.GetWebDomain()
		if err != nil {
			listener.Close()
			return err
		}
		c, err := network.NewTLSConfig(certFile, keyFile, webDomain)
		if err != nil {
			listener.Close()
			return err
		}
		listener = network.NewAutoHttpsListener(listener)
		listener = tls.NewListener(listener, c)
		logger.Info("web server run https on", listener.Addr())
	case certFile != "" || keyFile != "":
		listener.Close()
		missing, set := "webKeyFile", "webCertFile"
		if certFile == "" {
			missing, set = "webCertFile", "webKeyFile"
		}
		return common.NewError("TLS needs both a certificate and a key: ", set,
			" is set but ", missing, " is empty. Set both to serve HTTPS, or clear both to serve HTTP.")
	default:
		logger.Info("web server run http on", listener.Addr())
	}

	ctx, cancel := context.WithCancel(context.Background())
	httpServer := &http.Server{
		Handler: engine,
		// Without a header deadline a connection that never finishes its
		// request headers holds a goroutine and a file descriptor for good.
		// The body and response limits are deliberately generous: a database
		// import uploads a file, and checkOutbound runs a 15s probe.
		ReadHeaderTimeout: 20 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	s.listener = listener
	s.httpServer = httpServer
	s.ctx = ctx
	s.cancel = cancel
	go func() {
		_ = httpServer.Serve(listener)
	}()
	return nil
}

// StopContext drains active requests within ctx. On timeout/error it keeps the
// same server reference and uncanceled server context so a later StopContext
// retries the same active connections; it never pretends a listener close is a
// completed drain. Only a successful Shutdown clears/cancels this generation.
func (s *Server) StopContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("web server stop: nil context")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("web server stop: %w", err)
	}
	s.mu.Lock()
	httpServer := s.httpServer
	s.mu.Unlock()
	if httpServer == nil {
		return nil
	}
	if err := httpServer.Shutdown(ctx); err != nil {
		return fmt.Errorf("web server stop: %w", err)
	}
	s.mu.Lock()
	if s.httpServer == httpServer {
		cancel := s.cancel
		s.httpServer = nil
		s.listener = nil
		s.cancel = nil
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		return nil
	}
	s.mu.Unlock()
	return nil
}

func (s *Server) Stop() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.StopContext(ctx)
}

func (s *Server) GetCtx() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}
