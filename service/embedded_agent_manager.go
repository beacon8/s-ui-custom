package service

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/logger"

	"gorm.io/gorm"
)

const (
	DefaultHubEnvFilePath = "/etc/s-ui/hub.env"

	SettingHubEnabled  = "hubEnabled"
	SettingHubUrl      = "hubUrl"
	SettingHubNodeKey  = "hubNodeKey"
	SettingHubSecret   = "hubSecret"
	SettingHubInsecure = "hubInsecure"

	HubSourceNone = "none"
	HubSourceEnv  = "env"
	HubSourceFile = "file"
	HubSourceDB   = "db"
)

// HubLinkDBConfig holds persisted DB settings for the embedded panel agent.
type HubLinkDBConfig struct {
	Enabled  bool
	HubURL   string
	NodeKey  string
	Secret   string
	Insecure bool
}

// HubLinkStatus is the sanitized response returned by GET/POST /hubLink.
type HubLinkStatus struct {
	Source          string `json:"source"` // env | file | db | none
	EnvControlled   bool   `json:"envControlled"`
	OverriddenByEnv bool   `json:"overriddenByEnv,omitempty"`
	Enabled         bool   `json:"enabled"`
	HubURL          string `json:"hubUrl"`
	NodeKey         string `json:"nodeKey"`
	HasSecret       bool   `json:"hasSecret"`
	Insecure        bool   `json:"insecure"`
	Connected       bool   `json:"connected"`
	ConnectedAt     int64  `json:"connectedAt"`
	LastError       string `json:"lastError"`
}

// HubLinkSaveRequest is posted to POST /hubLink.
type HubLinkSaveRequest struct {
	Enabled     bool   `json:"enabled"`
	HubURL      string `json:"hubUrl"`
	NodeKey     string `json:"nodeKey"`
	Secret      string `json:"secret"`
	Insecure    bool   `json:"insecure"`
	ClearSecret bool   `json:"clearSecret"`
}

// ParseEnvFileContent parses KEY=VALUE lines, ignoring blanks and # comments.
func ParseEnvFileContent(raw string) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:idx])
		v := strings.TrimSpace(line[idx+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

func readEnvFileMap(path string) map[string]string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return ParseEnvFileContent(string(data))
}

func parseBoolEnv(v string) bool {
	s := strings.TrimSpace(v)
	return strings.EqualFold(s, "true") || s == "1" || strings.EqualFold(s, "yes")
}

func configFromKV(get func(string) string, panelHandler http.Handler) (*NodeAgentConfig, bool) {
	hubURL := strings.TrimSpace(get("SUI_HUB_URL"))
	nodeKey := strings.TrimSpace(get("SUI_HUB_NODE_KEY"))
	secret := strings.TrimSpace(get("SUI_HUB_SECRET"))
	if hubURL == "" || nodeKey == "" || secret == "" {
		return nil, false
	}
	interval := 5 * time.Second
	if raw := strings.TrimSpace(get("SUI_HUB_INTERVAL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d >= time.Second {
			interval = d
		}
	}
	netIface := strings.TrimSpace(get("SUI_HUB_NET_IFACE"))
	if netIface == "" {
		netIface = strings.TrimSpace(get("SUI_NET_IFACE"))
	}
	v4 := strings.TrimSpace(get("SUI_HUB_EGRESS_V4_URL"))
	if v4 == "" {
		v4 = strings.TrimSpace(get("SUI_EGRESS_V4_URL"))
	}
	v6 := strings.TrimSpace(get("SUI_HUB_EGRESS_V6_URL"))
	if v6 == "" {
		v6 = strings.TrimSpace(get("SUI_EGRESS_V6_URL"))
	}
	return &NodeAgentConfig{
		HubURL:          hubURL,
		NodeKey:         nodeKey,
		Secret:          secret,
		Mode:            model.NodeCapabilityPanel,
		Insecure:        parseBoolEnv(get("SUI_HUB_INSECURE")),
		Interval:        interval,
		PanelHandler:    panelHandler,
		NetIface:        netIface,
		EgressV4URL:     v4,
		EgressV6URL:     v6,
		SummaryProvider: DefaultPanelSummaryProvider,
	}, true
}

// ResolveHubLinkConfig evaluates priority: env > file > db.
func ResolveHubLinkConfig(getenv func(string) string, envFilePath string, dbCfg HubLinkDBConfig, panelHandler http.Handler) (cfg *NodeAgentConfig, source string) {
	if getenv == nil {
		getenv = os.Getenv
	}
	// 1. Explicit process env vars
	if c, ok := configFromKV(getenv, panelHandler); ok {
		return c, HubSourceEnv
	}
	// 2. Environment file (SUI_HUB_ENV_FILE or /etc/s-ui/hub.env)
	if envFilePath == "" {
		envFilePath = strings.TrimSpace(getenv("SUI_HUB_ENV_FILE"))
	}
	if envFilePath == "" {
		envFilePath = DefaultHubEnvFilePath
	}
	if fileMap := readEnvFileMap(envFilePath); len(fileMap) > 0 {
		if c, ok := configFromKV(func(k string) string { return fileMap[k] }, panelHandler); ok {
			return c, HubSourceFile
		}
	}
	// 3. Database settings
	if dbCfg.Enabled && strings.TrimSpace(dbCfg.HubURL) != "" && strings.TrimSpace(dbCfg.NodeKey) != "" && strings.TrimSpace(dbCfg.Secret) != "" {
		return &NodeAgentConfig{
			HubURL:          strings.TrimSpace(dbCfg.HubURL),
			NodeKey:         strings.TrimSpace(dbCfg.NodeKey),
			Secret:          strings.TrimSpace(dbCfg.Secret),
			Mode:            model.NodeCapabilityPanel,
			Insecure:        dbCfg.Insecure,
			Interval:        5 * time.Second,
			PanelHandler:    panelHandler,
			SummaryProvider: DefaultPanelSummaryProvider,
		}, HubSourceDB
	}
	return nil, HubSourceNone
}

func LoadHubLinkDBConfig(db *gorm.DB) HubLinkDBConfig {
	if db == nil {
		db = database.GetDB()
	}
	if db == nil {
		return HubLinkDBConfig{}
	}
	keys := []string{SettingHubEnabled, SettingHubUrl, SettingHubNodeKey, SettingHubSecret, SettingHubInsecure}
	var rows []model.Setting
	if err := db.Where("key IN ?", keys).Find(&rows).Error; err != nil {
		return HubLinkDBConfig{}
	}
	kv := make(map[string]string, len(rows))
	for _, r := range rows {
		kv[r.Key] = r.Value
	}
	return HubLinkDBConfig{
		Enabled:  parseBoolEnv(kv[SettingHubEnabled]),
		HubURL:   strings.TrimSpace(kv[SettingHubUrl]),
		NodeKey:  strings.TrimSpace(kv[SettingHubNodeKey]),
		Secret:   strings.TrimSpace(kv[SettingHubSecret]),
		Insecure: parseBoolEnv(kv[SettingHubInsecure]),
	}
}

func upsertSettingKey(tx *gorm.DB, key, value string) error {
	var row model.Setting
	err := tx.Where("key = ?", key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return tx.Create(&model.Setting{Key: key, Value: value}).Error
	}
	if err != nil {
		return err
	}
	return tx.Model(&model.Setting{}).Where("id = ?", row.Id).Update("value", value).Error
}

func ValidateHubLinkSave(req HubLinkSaveRequest, existing HubLinkDBConfig) (HubLinkDBConfig, error) {
	out := HubLinkDBConfig{
		Enabled:  req.Enabled,
		HubURL:   strings.TrimRight(strings.TrimSpace(req.HubURL), "/"),
		NodeKey:  strings.TrimSpace(req.NodeKey),
		Insecure: req.Insecure,
	}
	if req.ClearSecret {
		out.Secret = ""
	} else if s := strings.TrimSpace(req.Secret); s != "" {
		out.Secret = s
	} else {
		out.Secret = existing.Secret
	}
	if out.Enabled {
		if out.HubURL == "" {
			return HubLinkDBConfig{}, errors.New("hubUrl is required when enabled")
		}
		u, err := url.Parse(out.HubURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return HubLinkDBConfig{}, errors.New("hubUrl must be a valid http(s) URL")
		}
		if out.NodeKey == "" {
			return HubLinkDBConfig{}, errors.New("nodeKey is required when enabled")
		}
		if out.Secret == "" {
			return HubLinkDBConfig{}, errors.New("secret is required when enabled")
		}
	}
	return out, nil
}

func SaveHubLinkDBConfig(db *gorm.DB, req HubLinkSaveRequest) (HubLinkDBConfig, error) {
	if db == nil {
		db = database.GetDB()
	}
	if db == nil {
		return HubLinkDBConfig{}, errors.New("database is not open")
	}
	existing := LoadHubLinkDBConfig(db)
	next, err := ValidateHubLinkSave(req, existing)
	if err != nil {
		return HubLinkDBConfig{}, err
	}
	boolStr := func(b bool) string {
		if b {
			return "true"
		}
		return "false"
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		pairs := [][2]string{
			{SettingHubEnabled, boolStr(next.Enabled)},
			{SettingHubUrl, next.HubURL},
			{SettingHubNodeKey, next.NodeKey},
			{SettingHubSecret, next.Secret},
			{SettingHubInsecure, boolStr(next.Insecure)},
		}
		for _, p := range pairs {
			if err := upsertSettingKey(tx, p[0], p[1]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return HubLinkDBConfig{}, err
	}
	return next, nil
}

// EmbeddedAgentManager manages live hot-reloading of the panel's embedded reverse tunnel.
type EmbeddedAgentManager struct {
	mu           sync.Mutex
	parentCtx    context.Context
	panelHandler http.Handler
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	gen          uint64

	source      string
	activeURL   string
	activeKey   string
	hasSecret   bool
	insecure    bool
	connected   bool
	connectedAt int64
	lastError   string
	// Test seams
	getenv      func(string) string
	envFilePath string
	db          *gorm.DB
	minBackoff  time.Duration
	maxBackoff  time.Duration
}

func NewEmbeddedAgentManager() *EmbeddedAgentManager {
	return &EmbeddedAgentManager{source: HubSourceNone}
}

var DefaultEmbeddedAgentManager = NewEmbeddedAgentManager()

func (m *EmbeddedAgentManager) Start(parent context.Context, panelHandler http.Handler) {
	m.mu.Lock()
	m.parentCtx = parent
	m.panelHandler = panelHandler
	m.mu.Unlock()
	m.Reload()
}

func (m *EmbeddedAgentManager) stopLocked() (context.CancelFunc, *sync.WaitGroup) {
	cancel := m.cancel
	m.cancel = nil
	m.connected = false
	m.connectedAt = 0
	return cancel, &m.wg
}

func (m *EmbeddedAgentManager) Stop() {
	m.mu.Lock()
	cancel, wg := m.stopLocked()
	m.gen++
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	wg.Wait()
}

func (m *EmbeddedAgentManager) Reload() {
	m.mu.Lock()
	parent := m.parentCtx
	handler := m.panelHandler
	getenv := m.getenv
	envFile := m.envFilePath
	db := m.db
	minBO := m.minBackoff
	maxBO := m.maxBackoff
	oldCancel, wg := m.stopLocked()
	m.gen++
	myGen := m.gen
	m.mu.Unlock()

	if oldCancel != nil {
		oldCancel()
		wg.Wait()
	}

	if parent == nil || handler == nil || parent.Err() != nil {
		return
	}

	dbCfg := LoadHubLinkDBConfig(db)
	cfg, source := ResolveHubLinkConfig(getenv, envFile, dbCfg, handler)

	m.mu.Lock()
	if myGen != m.gen {
		m.mu.Unlock()
		return
	}
	m.source = source
	m.lastError = ""
	if cfg == nil {
		m.activeURL = dbCfg.HubURL
		m.activeKey = dbCfg.NodeKey
		m.hasSecret = dbCfg.Secret != ""
		m.insecure = dbCfg.Insecure
		m.mu.Unlock()
		return
	}
	if minBO > 0 {
		cfg.MinBackoff = minBO
	}
	if maxBO > 0 {
		cfg.MaxBackoff = maxBO
	}
	m.activeURL = cfg.HubURL
	m.activeKey = cfg.NodeKey
	m.hasSecret = cfg.Secret != ""
	m.insecure = cfg.Insecure
	cfg.OnConnected = func() {
		m.mu.Lock()
		if myGen == m.gen {
			m.connected = true
			m.connectedAt = time.Now().Unix()
			m.lastError = ""
		}
		m.mu.Unlock()
	}
	cfg.OnDisconnected = func(err error) {
		m.mu.Lock()
		if myGen == m.gen {
			m.connected = false
			if err != nil {
				m.lastError = err.Error()
			}
		}
		m.mu.Unlock()
	}

	agent, err := NewNodeAgent(*cfg)
	if err != nil {
		m.lastError = err.Error()
		m.mu.Unlock()
		logger.Warning("embedded node agent init failed:", err)
		return
	}
	ctx, cancel := context.WithCancel(parent)
	m.cancel = cancel
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		logger.Infof("starting embedded node agent (source=%s, nodeKey=%s, hub=%s)", source, cfg.NodeKey, cfg.HubURL)
		_ = agent.Run(ctx)
	}()
}

// Status returns sanitized HubLink status without ever exposing raw secrets.
func (m *EmbeddedAgentManager) Status() HubLinkStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	dbCfg := LoadHubLinkDBConfig(m.db)
	envControlled := m.source == HubSourceEnv || m.source == HubSourceFile
	enabled := dbCfg.Enabled
	hubURL := dbCfg.HubURL
	nodeKey := dbCfg.NodeKey
	hasSecret := dbCfg.Secret != ""
	insecure := dbCfg.Insecure
	if envControlled {
		enabled = true
		hubURL = m.activeURL
		nodeKey = m.activeKey
		hasSecret = m.hasSecret
		insecure = m.insecure
	}
	return HubLinkStatus{
		Source:        m.source,
		EnvControlled: envControlled,
		Enabled:       enabled,
		HubURL:        hubURL,
		NodeKey:       nodeKey,
		HasSecret:     hasSecret,
		Insecure:      insecure,
		Connected:     m.connected,
		ConnectedAt:   m.connectedAt,
		LastError:     m.lastError,
	}
}
