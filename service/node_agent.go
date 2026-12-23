package service

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

// NodeAgentConfig configures the reverse-tunnel agent client.
type NodeAgentConfig struct {
	HubURL          string
	NodeKey         string
	Secret          string
	Mode            string // "panel" | "monitor" | "relay"
	Insecure        bool
	Interval        time.Duration
	LocalAPI        string
	LocalToken      string
	PanelHandler    http.Handler
	NetIface        string
	EgressV4URL     string
	EgressV6URL     string
	EgressDisabled  bool
	AppVersion      string
	CoreVersion     string
	SummaryProvider func() PanelSummary
	// Optional backoff bounds for tests.
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// Optional lifecycle callbacks for live hub-link status reporting.
	OnConnected    func()
	OnDisconnected func(err error)
}

// LoadEmbeddedAgentConfigFromEnv reads optional embedded Hub-link settings.
func LoadEmbeddedAgentConfigFromEnv(panelHandler http.Handler) (*NodeAgentConfig, bool) {
	hubURL := strings.TrimSpace(os.Getenv("SUI_HUB_URL"))
	nodeKey := strings.TrimSpace(os.Getenv("SUI_HUB_NODE_KEY"))
	secret := strings.TrimSpace(os.Getenv("SUI_HUB_SECRET"))
	if hubURL == "" || nodeKey == "" || secret == "" {
		return nil, false
	}
	insecure := strings.EqualFold(strings.TrimSpace(os.Getenv("SUI_HUB_INSECURE")), "true") ||
		strings.TrimSpace(os.Getenv("SUI_HUB_INSECURE")) == "1"
	interval := 5 * time.Second
	if raw := strings.TrimSpace(os.Getenv("SUI_HUB_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= time.Second {
			interval = d
		}
	}
	return &NodeAgentConfig{
		HubURL:          hubURL,
		NodeKey:         nodeKey,
		Secret:          secret,
		Mode:            model.NodeCapabilityPanel,
		Insecure:        insecure,
		Interval:        interval,
		PanelHandler:    panelHandler,
		NetIface:        os.Getenv("SUI_NET_IFACE"),
		EgressV4URL:     os.Getenv("SUI_EGRESS_V4_URL"),
		EgressV6URL:     os.Getenv("SUI_EGRESS_V6_URL"),
		SummaryProvider: DefaultPanelSummaryProvider,
	}, true
}

// NewNodeYamuxConfig returns consistent keepalive yamux settings for hub & agent.
func NewNodeYamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = 15 * time.Second
	cfg.ConnectionWriteTimeout = 10 * time.Second
	cfg.StreamOpenTimeout = 15 * time.Second
	cfg.StreamCloseTimeout = 30 * time.Second
	cfg.LogOutput = io.Discard
	return cfg
}

// BuildAgentWSURL converts a hub base URL (http/https/ws/wss) into <base>/agent/ws.
func BuildAgentWSURL(hubURL string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(hubURL), "/")
	if trimmed == "" {
		return "", errors.New("hub URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported hub URL scheme %q", u.Scheme)
	}
	if !strings.HasSuffix(u.Path, "/agent/ws") {
		u.Path = strings.TrimRight(u.Path, "/") + "/agent/ws"
	}
	return u.String(), nil
}

// NodeAgent connects outbound to the hub over WSS + yamux, reporting heartbeats
// and serving proxied HTTP requests over multiplexed streams.
type NodeAgent struct {
	cfg       NodeAgentConfig
	collector *NodeCollector
	handler   http.Handler
}

func NewNodeAgent(cfg NodeAgentConfig) (*NodeAgent, error) {
	if cfg.NodeKey == "" || cfg.Secret == "" || cfg.HubURL == "" {
		return nil, errors.New("hubURL, nodeKey and secret are required")
	}
	if cfg.Mode == "" {
		if cfg.PanelHandler != nil {
			cfg.Mode = model.NodeCapabilityPanel
		} else if cfg.LocalAPI != "" {
			cfg.Mode = model.NodeCapabilityRelay
		} else {
			cfg.Mode = model.NodeCapabilityMonitor
		}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 30 * time.Second
	}
	if _, err := BuildAgentWSURL(cfg.HubURL); err != nil {
		return nil, err
	}

	var handler http.Handler
	switch cfg.Mode {
	case model.NodeCapabilityPanel:
		if cfg.PanelHandler == nil {
			return nil, errors.New("panel mode requires PanelHandler")
		}
		handler = cfg.PanelHandler
	case model.NodeCapabilityRelay:
		target, err := url.Parse(strings.TrimRight(cfg.LocalAPI, "/"))
		if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
			return nil, errors.New("relay mode requires valid --local-api http(s) URL")
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		origDirector := proxy.Director
		token := cfg.LocalToken
		proxy.Director = func(req *http.Request) {
			origDirector(req)
			req.Host = target.Host
			req.Header.Del("Cookie")
			if token != "" {
				req.Header.Set("Token", token)
			}
		}
		proxy.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // #nosec G402 -- local loopback relay
		}
		handler = proxy
	case model.NodeCapabilityMonitor:
		handler = nil
	default:
		return nil, fmt.Errorf("unsupported agent mode %q", cfg.Mode)
	}

	v4URLs, v4Disabled := ParseEgressURLList(cfg.EgressV4URL)
	v6URLs, v6Disabled := ParseEgressURLList(cfg.EgressV6URL)
	cCfg := CollectorConfig{
		SampleInterval:  3 * time.Second,
		NetIface:        cfg.NetIface,
		EgressV4URLs:    v4URLs,
		EgressV6URLs:    v6URLs,
		EgressDisabled:  cfg.EgressDisabled || (v4Disabled && v6Disabled),
		SummaryProvider: cfg.SummaryProvider,
		AppVersion:      cfg.AppVersion,
		CoreVersion:     cfg.CoreVersion,
	}
	if v4Disabled {
		cCfg.EgressV4URLs = nil
	}
	if v6Disabled {
		cCfg.EgressV6URLs = nil
	}

	return &NodeAgent{
		cfg:       cfg,
		collector: NewNodeCollector(cCfg),
		handler:   handler,
	}, nil
}

// Collector exposes the agent's internal collector (useful for tests/diagnostics).
func (a *NodeAgent) Collector() *NodeCollector {
	return a.collector
}

// Run maintains the reverse tunnel with exponential backoff until ctx is canceled.
func (a *NodeAgent) Run(ctx context.Context) error {
	a.collector.Start(ctx)
	defer a.collector.Stop()

	backoff := a.cfg.MinBackoff
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		started := time.Now()
		err := a.connectOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) >= 10*time.Second {
			backoff = a.cfg.MinBackoff
		}
		logger.Warning("node agent disconnected:", err, "retry in", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > a.cfg.MaxBackoff {
			backoff = a.cfg.MaxBackoff
		}
	}
}

func (a *NodeAgent) connectOnce(ctx context.Context) error {
	wsURL, err := BuildAgentWSURL(a.cfg.HubURL)
	if err != nil {
		return err
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceBytes)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	derivedKey := DeriveAgentKey(a.cfg.Secret)
	sig := SignAgentHandshake(derivedKey, a.cfg.NodeKey, ts, nonce, a.cfg.Mode)

	headers := http.Header{}
	headers.Set("X-SUI-Node-Key", a.cfg.NodeKey)
	headers.Set("X-SUI-Agent-Ts", ts)
	headers.Set("X-SUI-Agent-Nonce", nonce)
	headers.Set("X-SUI-Agent-Sig", sig)
	headers.Set("X-SUI-Agent-Mode", a.cfg.Mode)

	httpClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: a.cfg.Insecure, // #nosec G402 -- explicit opt-in for self-signed hub
			},
		},
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, 15*time.Second)
	wsConn, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: headers,
	})
	dialCancel()
	if err != nil {
		if resp != nil {
			return fmt.Errorf("ws dial failed (%s): %w", resp.Status, err)
		}
		return fmt.Errorf("ws dial failed: %w", err)
	}
	wsConn.SetReadLimit(-1)

	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()

	netConn := websocket.NetConn(sessionCtx, wsConn, websocket.MessageBinary)
	session, err := yamux.Server(netConn, NewNodeYamuxConfig())
	if err != nil {
		_ = wsConn.Close(websocket.StatusInternalError, "yamux init failed")
		return err
	}
	defer func() {
		_ = session.Close()
		_ = wsConn.Close(websocket.StatusNormalClosure, "bye")
	}()

	var proxyLn *chanListener
	var httpSrv *http.Server
	if a.handler != nil {
		proxyLn = newChanListener()
		httpSrv = &http.Server{
			Handler:           a.handler,
			ReadHeaderTimeout: 20 * time.Second,
		}
		go func() {
			_ = httpSrv.Serve(proxyLn)
		}()
		defer func() {
			_ = proxyLn.Close()
			_ = httpSrv.Close()
		}()
	}

	ctrlStarted := false
	var ctrlOnce sync.Once
	ctrlDone := make(chan error, 1)
	go func() {
		<-sessionCtx.Done()
		_ = session.Close()
	}()

	unregister := func(err error) {
		if a.cfg.OnDisconnected != nil {
			a.cfg.OnDisconnected(err)
		}
	}
	if a.cfg.OnConnected != nil {
		a.cfg.OnConnected()
	}

	for {
		stream, err := session.AcceptStream()
		if err != nil {
			if sessionCtx.Err() != nil {
				unregister(nil)
				return sessionCtx.Err()
			}
			select {
			case cerr := <-ctrlDone:
				unregister(cerr)
				return cerr
			default:
				unregister(err)
				return err
			}
		}

		// Peek first byte to distinguish Hub's JSON control stream from HTTP/1.1 proxy streams.
		br := bufio.NewReader(stream)
		first, err := br.Peek(1)
		if err != nil {
			_ = stream.Close()
			continue
		}
		if !ctrlStarted && first[0] == '{' {
			ctrlStarted = true
			ctrlOnce.Do(func() {
				go func() {
					err := a.serveControlStream(sessionCtx, stream, br)
					select {
					case ctrlDone <- err:
					default:
					}
					sessionCancel()
				}()
			})
			continue
		}
		if proxyLn == nil {
			_ = stream.Close()
			continue
		}
		if !proxyLn.enqueue(&prefixedConn{Conn: stream, r: br}) {
			_ = stream.Close()
		}
	}
}

func (a *NodeAgent) serveControlStream(ctx context.Context, conn net.Conn, br *bufio.Reader) error {
	defer conn.Close()
	var writeMu sync.Mutex
	sendHeartbeat := func() error {
		snap := a.collector.Snapshot()
		msg := NodeControlMessage{
			Type:     "heartbeat",
			Mode:     a.cfg.Mode,
			Snapshot: &snap,
		}
		payload, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		payload = append(payload, '\n')
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err = conn.Write(payload)
		_ = conn.SetWriteDeadline(time.Time{})
		return err
	}

	// Send initial heartbeat immediately after connection.
	if err := sendHeartbeat(); err != nil {
		return err
	}

	errCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(br)
		scanner.Buffer(make([]byte, 4096), 256*1024)
		for scanner.Scan() {
			var cmd NodeControlMessage
			if err := json.Unmarshal(scanner.Bytes(), &cmd); err != nil {
				continue
			}
			switch cmd.Type {
			case "refresh_egress_ip":
				if a.collector.TriggerEgressRefresh() {
					go func() {
						time.Sleep(1500 * time.Millisecond)
						_ = sendHeartbeat()
					}()
				}
			}
		}
		if err := scanner.Err(); err != nil {
			errCh <- err
			return
		}
		errCh <- io.EOF
	}()

	ticker := time.NewTicker(a.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errCh:
			return err
		case <-ticker.C:
			if err := sendHeartbeat(); err != nil {
				return err
			}
		}
	}
}

type prefixedConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *prefixedConn) Read(b []byte) (int, error) {
	return p.r.Read(b)
}

type chanListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{
		conns:  make(chan net.Conn, 64),
		closed: make(chan struct{}),
	}
}

func (l *chanListener) enqueue(c net.Conn) bool {
	select {
	case <-l.closed:
		return false
	case l.conns <- c:
		return true
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	case c := <-l.conns:
		return c, nil
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *chanListener) Addr() net.Addr {
	return dummyAddr("yamux-tunnel")
}

type dummyAddr string

func (d dummyAddr) Network() string { return "yamux" }
func (d dummyAddr) String() string  { return string(d) }
