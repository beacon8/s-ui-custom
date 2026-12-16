package sub

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/logger"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/network"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"golang.org/x/net/http/httpguts"
)

type Server struct {
	mu         sync.Mutex
	httpServer *http.Server
	listener   net.Listener
	ctx        context.Context
	cancel     context.CancelFunc

	customerPage   []byte
	customerAssets fs.FS

	service.SettingService
}

func NewServer() *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		ctx:    ctx,
		cancel: cancel,
	}
}

// SetCustomerAssets installs the Vite-built public page. The page is optional
// so `go test ./sub` and a source-only run still work; production builds call
// this from app.Init.
func (s *Server) SetCustomerAssets(page []byte, assets fs.FS) {
	s.customerPage = page
	s.customerAssets = assets
}

func (s *Server) initRouter() (*gin.Engine, error) {
	if config.IsDebug() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
		gin.SetMode(gin.ReleaseMode)
	}

	engine := gin.New()
	engine.Use(gin.Recovery())
	engine.Use(subscriptionLogger())
	engine.Use(gzip.Gzip(gzip.DefaultCompression))

	customHeadersStr, err := s.SettingService.GetSubCustomHeaders()
	if err != nil {
		return nil, err
	}
	if customHeaders := parseCustomHeaders(customHeadersStr); len(customHeaders) > 0 {
		engine.Use(func(c *gin.Context) {
			for _, h := range customHeaders {
				c.Writer.Header().Set(h.key, h.value)
			}
			c.Next()
		})
	}

	subPath, err := s.SettingService.GetSubPath()
	if err != nil {
		return nil, err
	}

	subDomain, err := s.SettingService.GetSubDomain()
	if err != nil {
		return nil, err
	}

	if subDomain != "" {
		engine.Use(middleware.DomainValidator(subDomain))
	}

	if s.customerAssets != nil {
		engine.StaticFS(strings.TrimRight(subPath, "/")+"/assets", http.FS(s.customerAssets))
	}

	g := engine.Group(subPath)
	if s.customerPage != nil && s.customerAssets != nil {
		NewSubHandler(g, CustomerAssets{Page: s.customerPage, Assets: s.customerAssets})
	} else {
		NewSubHandler(g)
	}

	return engine, nil
}

type customHeader struct {
	key   string
	value string
}

func parseCustomHeaders(raw string) []customHeader {
	var headers []customHeader
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if value == "" || !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) {
			continue
		}
		headers = append(headers, customHeader{key: key, value: value})
	}
	return headers
}

func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpServer != nil {
		return errors.New("sub server already started or previous stop incomplete")
	}
	engine, err := s.initRouter()
	if err != nil {
		return err
	}

	certFile, err := s.SettingService.GetSubCertFile()
	if err != nil {
		return err
	}
	keyFile, err := s.SettingService.GetSubKeyFile()
	if err != nil {
		return err
	}
	listen, err := s.SettingService.GetSubListen()
	if err != nil {
		return err
	}
	port, err := s.SettingService.GetSubPort()
	if err != nil {
		return err
	}
	listenAddr := net.JoinHostPort(listen, strconv.Itoa(port))
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}

	// Both or neither, same as the panel: an OR here started TLS with half a
	// configuration and failed with an error that named neither setting.
	switch {
	case certFile != "" && keyFile != "":
		subDomain, err := s.SettingService.GetSubDomain()
		if err != nil {
			listener.Close()
			return err
		}
		c, err := network.NewTLSConfig(certFile, keyFile, subDomain)
		if err != nil {
			listener.Close()
			return err
		}
		listener = network.NewAutoHttpsListener(listener)
		listener = tls.NewListener(listener, c)
		logger.Info("Sub server run https on", listener.Addr())
	case certFile != "" || keyFile != "":
		listener.Close()
		missing, set := "subKeyFile", "subCertFile"
		if certFile == "" {
			missing, set = "subCertFile", "subKeyFile"
		}
		return common.NewError("TLS needs both a certificate and a key: ", set,
			" is set but ", missing, " is empty. Set both to serve HTTPS, or clear both to serve HTTP.")
	default:
		logger.Info("Sub server run http on", listener.Addr())
	}

	ctx, cancel := context.WithCancel(context.Background())
	httpServer := &http.Server{
		Handler: engine,
		// This port faces every client of the panel, not just the operator.
		ReadHeaderTimeout: 20 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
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
		return errors.New("sub server stop: nil context")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("sub server stop: %w", err)
	}
	s.mu.Lock()
	httpServer := s.httpServer
	s.mu.Unlock()
	if httpServer == nil {
		return nil
	}
	if err := httpServer.Shutdown(ctx); err != nil {
		return fmt.Errorf("sub server stop: %w", err)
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
