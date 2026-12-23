package service

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type NodeService struct {
	DB       *gorm.DB
	Registry *NodeRegistry
}

func (s *NodeService) db() *gorm.DB {
	if s != nil && s.DB != nil {
		return s.DB
	}
	return database.GetDB()
}

func (s *NodeService) registry() *NodeRegistry {
	if s != nil && s.Registry != nil {
		return s.Registry
	}
	return DefaultNodeRegistry
}

// NodeView is the sanitized API projection returned by GET /nodes.
type NodeView struct {
	model.ManagedNode
	Role        string               `json:"role"`
	Online      bool                 `json:"online"`
	ConnectedAt int64                `json:"connectedAt"`
	Snapshot    *NodeMetricsSnapshot `json:"snapshot,omitempty"`
	HasSecret   bool                 `json:"hasSecret"`
	HasApiToken bool                 `json:"hasApiToken"`
}

// NodeListResponse bundles managed nodes and the hub's own local snapshot.
type NodeListResponse struct {
	Nodes     []NodeView           `json:"nodes"`
	Local     *NodeMetricsSnapshot `json:"local"`
	LocalRole string               `json:"localRole"`
}

// NodeCreateRequest carries fields allowed when creating a node.
type NodeCreateRequest struct {
	Name            string `json:"name"`
	GroupName       string `json:"groupName"`
	Region          string `json:"region"`
	ConnectMode     string `json:"connectMode"` // agent | pull
	Capability      string `json:"capability"`  // panel | monitor | relay
	ApiUrl          string `json:"apiUrl"`
	ApiToken        string `json:"apiToken"`
	SkipTlsVerify   bool   `json:"skipTlsVerify"`
	DisplayEgressIp string `json:"displayEgressIp"`
	Remark          string `json:"remark"`
	SortOrder       int    `json:"sortOrder"`
	Enabled         *bool  `json:"enabled"`
}

// NodeUpdateRequest carries optional fields for PATCH /nodes/:id.
type NodeUpdateRequest struct {
	Name            *string `json:"name"`
	GroupName       *string `json:"groupName"`
	Region          *string `json:"region"`
	Capability      *string `json:"capability"`
	ApiUrl          *string `json:"apiUrl"`
	ApiToken        *string `json:"apiToken"`
	SkipTlsVerify   *bool   `json:"skipTlsVerify"`
	DisplayEgressIp *string `json:"displayEgressIp"`
	Remark          *string `json:"remark"`
	SortOrder       *int    `json:"sortOrder"`
	Enabled         *bool   `json:"enabled"`
}

// InstallCommands provides copy-paste setup snippets for an agent node.
type InstallCommands struct {
	Monitor        string `json:"monitor"`
	Relay          string `json:"relay"`
	PanelEnv       string `json:"panelEnv"`
	PanelSystemd   string `json:"panelSystemd"`
	MonitorSystemd string `json:"monitorSystemd"`
	UninstallAgent string `json:"uninstallAgent"`
}

// NodeSecretResult is returned ONLY when creating an agent node or rotating its secret.
type NodeSecretResult struct {
	Node            NodeView         `json:"node"`
	Secret          string           `json:"secret,omitempty"`
	InstallCommands *InstallCommands `json:"installCommands,omitempty"`
}

func GenerateNodeKey() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "nd_" + hex.EncodeToString(buf), nil
}

func GenerateNodeSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// shellSingleQuote safely quotes arbitrary strings for POSIX shell commands.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// envSingleQuote formats a systemd EnvironmentFile value safely.
func envSingleQuote(s string) string {
	cleaned := strings.ReplaceAll(strings.ReplaceAll(s, "\r", ""), "\n", "")
	return shellSingleQuote(cleaned)
}

// BuildInstallCommands renders CLI, env, and persistent systemd snippets pointing at hubBaseURL.
func BuildInstallCommands(hubBaseURL, nodeKey, rawSecret string, insecure bool) InstallCommands {
	base := strings.TrimRight(strings.TrimSpace(hubBaseURL), "/")
	if base == "" {
		base = "https://<hub-host>:2095/app"
	}
	insecureFlag := ""
	insecureEnv := ""
	if insecure {
		insecureFlag = " --insecure"
		insecureEnv = "\nSUI_HUB_INSECURE=true"
	}
	panelEnv := fmt.Sprintf("SUI_HUB_URL=%s\nSUI_HUB_NODE_KEY=%s\nSUI_HUB_SECRET=%s%s",
		base, nodeKey, rawSecret, insecureEnv)
	panelEnvQuoted := fmt.Sprintf("SUI_HUB_URL=%s\nSUI_HUB_NODE_KEY=%s\nSUI_HUB_SECRET=%s%s",
		envSingleQuote(base), envSingleQuote(nodeKey), envSingleQuote(rawSecret), insecureEnv)

	panelSystemd := fmt.Sprintf(`sudo mkdir -p /etc/s-ui && sudo sh -c 'umask 077; cat > /etc/s-ui/hub.env <<'\''EOF'\''
%s
EOF' && sudo systemctl restart s-ui`, panelEnvQuoted)

	agentExec := "/usr/local/s-ui/sui agent"
	if insecure {
		agentExec += " --insecure"
	}
	monitorSystemd := fmt.Sprintf(`sudo mkdir -p /etc/s-ui && sudo sh -c 'umask 077; cat > /etc/s-ui/agent.env <<'\''EOF'\''
%s
EOF
cat > /etc/systemd/system/s-ui-agent.service <<'\''UNIT'\''
[Unit]
Description=S-UI Fleet Monitor Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile=/etc/s-ui/agent.env
ExecStart=%s
Restart=always
RestartSec=5s

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload && systemctl enable --now s-ui-agent'`, panelEnvQuoted, agentExec)

	uninstallAgent := `sudo systemctl disable --now s-ui-agent 2>/dev/null || true; sudo rm -f /etc/systemd/system/s-ui-agent.service /etc/s-ui/agent.env && sudo systemctl daemon-reload`

	return InstallCommands{
		Monitor:        fmt.Sprintf("sui agent --hub %s --node-key %s --secret %s --monitor-only%s", shellSingleQuote(base), shellSingleQuote(nodeKey), shellSingleQuote(rawSecret), insecureFlag),
		Relay:          fmt.Sprintf("sui agent --hub %s --node-key %s --secret %s --local-api http://127.0.0.1:2095/app/apiv2 --local-token <TOKEN>%s", shellSingleQuote(base), shellSingleQuote(nodeKey), shellSingleQuote(rawSecret), insecureFlag),
		PanelEnv:       panelEnv,
		PanelSystemd:   panelSystemd,
		MonitorSystemd: monitorSystemd,
		UninstallAgent: uninstallAgent,
	}
}

func validatePullURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("apiUrl is required for pull mode")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid apiUrl: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("apiUrl scheme must be http or https")
	}
	if u.Host == "" {
		return "", errors.New("apiUrl host is required")
	}
	return trimmed, nil
}

func (s *NodeService) toView(n model.ManagedNode) NodeView {
	st := s.registry().GetState(n.NodeKey)
	lastSeen := n.LastSeenAt
	if st.LastSeenAt > lastSeen {
		lastSeen = st.LastSeenAt
	}
	n.LastSeenAt = lastSeen
	return NodeView{
		ManagedNode: n,
		Role:        model.NodeRoleSecondary,
		Online:      st.Online && n.Enabled,
		ConnectedAt: st.ConnectedAt,
		Snapshot:    st.Snapshot,
		HasSecret:   n.SecretHash != "",
		HasApiToken: n.ApiToken != "",
	}
}

func (s *NodeService) ListNodes() (NodeListResponse, error) {
	db := s.db()
	if db == nil {
		return NodeListResponse{}, errors.New("database is not open")
	}
	var rows []model.ManagedNode
	if err := db.Order("sort_order ASC, id ASC").Find(&rows).Error; err != nil {
		return NodeListResponse{}, err
	}
	views := make([]NodeView, 0, len(rows))
	for _, r := range rows {
		views = append(views, s.toView(r))
	}
	localSnap := LocalNodeSnapshot()
	return NodeListResponse{
		Nodes:     views,
		Local:     &localSnap,
		LocalRole: model.NodeRolePrimary,
	}, nil
}

func (s *NodeService) GetNodeByID(id uint) (*model.ManagedNode, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var node model.ManagedNode
	if err := db.First(&node, id).Error; err != nil {
		return nil, err
	}
	return &node, nil
}

func (s *NodeService) GetNodeByKey(nodeKey string) (*model.ManagedNode, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var node model.ManagedNode
	if err := db.Where("node_key = ?", nodeKey).First(&node).Error; err != nil {
		return nil, err
	}
	return &node, nil
}

func (s *NodeService) UpdateLastSeen(nodeKey string, ts int64) {
	db := s.db()
	if db == nil || nodeKey == "" {
		return
	}
	_ = db.Model(&model.ManagedNode{}).Where("node_key = ?", nodeKey).Update("last_seen_at", ts).Error
}

func (s *NodeService) CreateNode(req NodeCreateRequest, hubBaseURL string) (*NodeSecretResult, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, errors.New("node name is required")
	}
	mode := strings.ToLower(strings.TrimSpace(req.ConnectMode))
	if mode == "" {
		mode = model.NodeConnectAgent
	}
	if mode != model.NodeConnectAgent && mode != model.NodeConnectPull {
		return nil, fmt.Errorf("unsupported connectMode %q", mode)
	}
	capVal := strings.ToLower(strings.TrimSpace(req.Capability))
	if capVal == "" {
		capVal = model.NodeCapabilityPanel
	}
	if capVal != model.NodeCapabilityPanel && capVal != model.NodeCapabilityMonitor && capVal != model.NodeCapabilityRelay {
		return nil, fmt.Errorf("unsupported capability %q", capVal)
	}
	if mode == model.NodeConnectPull {
		capVal = model.NodeCapabilityPanel
	}

	nodeKey, err := GenerateNodeKey()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	node := model.ManagedNode{
		NodeKey:         nodeKey,
		Name:            name,
		GroupName:       strings.TrimSpace(req.GroupName),
		Region:          strings.TrimSpace(req.Region),
		ConnectMode:     mode,
		Capability:      capVal,
		SkipTlsVerify:   req.SkipTlsVerify,
		DisplayEgressIp: strings.TrimSpace(req.DisplayEgressIp),
		Remark:          strings.TrimSpace(req.Remark),
		SortOrder:       req.SortOrder,
		Enabled:         enabled,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	var rawSecret string
	var cmds *InstallCommands
	if mode == model.NodeConnectAgent {
		rawSecret, err = GenerateNodeSecret()
		if err != nil {
			return nil, err
		}
		node.SecretHash = DeriveAgentKey(rawSecret)
		c := BuildInstallCommands(hubBaseURL, nodeKey, rawSecret, false)
		cmds = &c
	} else {
		validURL, err := validatePullURL(req.ApiUrl)
		if err != nil {
			return nil, err
		}
		node.ApiUrl = validURL
		node.ApiToken = strings.TrimSpace(req.ApiToken)
		if node.ApiToken == "" {
			return nil, errors.New("apiToken is required for pull mode")
		}
	}

	if err := db.Create(&node).Error; err != nil {
		return nil, err
	}
	return &NodeSecretResult{
		Node:            s.toView(node),
		Secret:          rawSecret,
		InstallCommands: cmds,
	}, nil
}

func (s *NodeService) UpdateNode(id uint, req NodeUpdateRequest) (*NodeView, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var node model.ManagedNode
	if err := db.First(&node, id).Error; err != nil {
		return nil, err
	}
	updates := map[string]any{
		"updated_at": time.Now().Unix(),
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			return nil, errors.New("node name cannot be empty")
		}
		updates["name"] = name
		node.Name = name
	}
	if req.GroupName != nil {
		v := strings.TrimSpace(*req.GroupName)
		updates["group_name"] = v
		node.GroupName = v
	}
	if req.Region != nil {
		v := strings.TrimSpace(*req.Region)
		updates["region"] = v
		node.Region = v
	}
	if req.Capability != nil && node.ConnectMode == model.NodeConnectAgent {
		v := strings.ToLower(strings.TrimSpace(*req.Capability))
		if v != model.NodeCapabilityPanel && v != model.NodeCapabilityMonitor && v != model.NodeCapabilityRelay {
			return nil, fmt.Errorf("unsupported capability %q", v)
		}
		updates["capability"] = v
		node.Capability = v
	}
	if req.ApiUrl != nil && node.ConnectMode == model.NodeConnectPull {
		validURL, err := validatePullURL(*req.ApiUrl)
		if err != nil {
			return nil, err
		}
		updates["api_url"] = validURL
		node.ApiUrl = validURL
	}
	if req.ApiToken != nil && node.ConnectMode == model.NodeConnectPull {
		tok := strings.TrimSpace(*req.ApiToken)
		if tok != "" {
			updates["api_token"] = tok
			node.ApiToken = tok
		}
	}
	if req.SkipTlsVerify != nil {
		updates["skip_tls_verify"] = *req.SkipTlsVerify
		node.SkipTlsVerify = *req.SkipTlsVerify
	}
	if req.DisplayEgressIp != nil {
		v := strings.TrimSpace(*req.DisplayEgressIp)
		updates["display_egress_ip"] = v
		node.DisplayEgressIp = v
	}
	if req.Remark != nil {
		v := strings.TrimSpace(*req.Remark)
		updates["remark"] = v
		node.Remark = v
	}
	if req.SortOrder != nil {
		updates["sort_order"] = *req.SortOrder
		node.SortOrder = *req.SortOrder
	}
	wasEnabled := node.Enabled
	if req.Enabled != nil {
		updates["enabled"] = *req.Enabled
		node.Enabled = *req.Enabled
	}

	if err := db.Model(&model.ManagedNode{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		return nil, err
	}
	if wasEnabled && !node.Enabled {
		s.registry().Disconnect(node.NodeKey)
	}
	view := s.toView(node)
	return &view, nil
}

func (s *NodeService) DeleteNode(id uint) error {
	db := s.db()
	if db == nil {
		return errors.New("database is not open")
	}
	var node model.ManagedNode
	if err := db.First(&node, id).Error; err != nil {
		return err
	}
	if err := db.Delete(&model.ManagedNode{}, id).Error; err != nil {
		return err
	}
	s.registry().Delete(node.NodeKey)
	return nil
}

func (s *NodeService) RotateSecret(id uint, hubBaseURL string) (*NodeSecretResult, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("database is not open")
	}
	var node model.ManagedNode
	if err := db.First(&node, id).Error; err != nil {
		return nil, err
	}
	if node.ConnectMode != model.NodeConnectAgent {
		return nil, errors.New("secret rotation is only supported for agent nodes")
	}
	rawSecret, err := GenerateNodeSecret()
	if err != nil {
		return nil, err
	}
	hash := DeriveAgentKey(rawSecret)
	now := time.Now().Unix()
	if err := db.Model(&model.ManagedNode{}).Where("id = ?", id).Updates(map[string]any{
		"secret_hash": hash,
		"updated_at":  now,
	}).Error; err != nil {
		return nil, err
	}
	node.SecretHash = hash
	node.UpdatedAt = now
	s.registry().Disconnect(node.NodeKey)
	cmds := BuildInstallCommands(hubBaseURL, node.NodeKey, rawSecret, false)
	return &NodeSecretResult{
		Node:            s.toView(node),
		Secret:          rawSecret,
		InstallCommands: &cmds,
	}, nil
}

func (s *NodeService) RefreshEgress(ctx context.Context, id uint) error {
	node, err := s.GetNodeByID(id)
	if err != nil {
		return err
	}
	if node.ConnectMode == model.NodeConnectPull {
		_, err := s.PullNodeOnce(ctx, node)
		return err
	}
	return s.registry().SendControl(node.NodeKey, NodeControlMessage{Type: "refresh_egress_ip"})
}

func (s *NodeService) History(id uint) ([]NodeMetricPoint, error) {
	node, err := s.GetNodeByID(id)
	if err != nil {
		return nil, err
	}
	return s.registry().History(node.NodeKey), nil
}

// NewPullHTTPClient builds a bounded HTTP client for Pull-mode nodes.
func NewPullHTTPClient(skipTLS bool, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 6 * time.Second
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: skipTLS, // #nosec G402 -- explicit per-node setting for self-signed child panels
		},
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Prevent open-redirect SSRF across hosts.
			if len(via) > 0 && req.URL.Host != via[0].URL.Host {
				return http.ErrUseLastResponse
			}
			if len(via) >= 3 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

type pullEnvelope struct {
	Success bool            `json:"success"`
	Msg     string          `json:"msg"`
	Obj     json.RawMessage `json:"obj"`
}

func (s *NodeService) PullNodeOnce(ctx context.Context, node *model.ManagedNode) (*NodeMetricsSnapshot, error) {
	if node == nil || node.ConnectMode != model.NodeConnectPull {
		return nil, errors.New("node is not configured for pull mode")
	}
	client := NewPullHTTPClient(node.SkipTlsVerify, 6*time.Second)
	defer client.CloseIdleConnections()

	base := strings.TrimRight(node.ApiUrl, "/")
	statusURL := base + "/status?r=cpu,mem,dsk,net,sys,sbd,db"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Token", node.ApiToken)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("X-SUI-Proxy-Hop", "1")

	resp, err := client.Do(req)
	if err != nil {
		s.registry().MarkOffline(node.NodeKey, nil)
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	if readErr != nil {
		s.registry().MarkOffline(node.NodeKey, nil)
		return nil, readErr
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		s.registry().MarkOffline(node.NodeKey, nil)
		return nil, fmt.Errorf("pull node auth failed: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.registry().MarkOffline(node.NodeKey, nil)
		return nil, fmt.Errorf("pull node status HTTP %d", resp.StatusCode)
	}
	var env pullEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("invalid status JSON: %w", err)
	}
	if !env.Success {
		return nil, fmt.Errorf("pull node error: %s", env.Msg)
	}
	var raw map[string]any
	if err := json.Unmarshal(env.Obj, &raw); err != nil {
		return nil, fmt.Errorf("invalid status payload: %w", err)
	}

	now := time.Now()
	snap := parsePullStatus(raw, now)
	upBps, downBps := s.registry().RecordPullBandwidth(node.NodeKey, snap.NetSentTotal, snap.NetRecvTotal, now)
	snap.NetUpBps = upBps
	snap.NetDownBps = downBps

	// Optional onlineSummary fetch (best-effort).
	summaryURL := base + "/onlineSummary"
	if sReq, err := http.NewRequestWithContext(ctx, http.MethodGet, summaryURL, nil); err == nil {
		sReq.Header.Set("Token", node.ApiToken)
		sReq.Header.Set("X-Requested-With", "XMLHttpRequest")
		sReq.Header.Set("X-SUI-Proxy-Hop", "1")
		if sResp, err := client.Do(sReq); err == nil {
			sBody, _ := io.ReadAll(io.LimitReader(sResp.Body, 256<<10))
			_ = sResp.Body.Close()
			if sResp.StatusCode == http.StatusOK {
				var sEnv pullEnvelope
				if json.Unmarshal(sBody, &sEnv) == nil && sEnv.Success {
					var osum OnlineSummary
					if json.Unmarshal(sEnv.Obj, &osum) == nil {
						snap.ClientsOnline = int64(osum.User.Count)
					}
				}
			}
		}
	}

	s.registry().RecordSnapshot(node.NodeKey, snap, true)
	s.UpdateLastSeen(node.NodeKey, snap.Timestamp)
	return &snap, nil
}

func parsePullStatus(raw map[string]any, now time.Time) NodeMetricsSnapshot {
	snap := NodeMetricsSnapshot{
		Timestamp: now.Unix(),
		LocalIpv4: []string{},
		LocalIpv6: []string{},
	}
	if v, ok := raw["cpu"].(float64); ok {
		snap.CpuPercent = v
	}
	if m, ok := raw["mem"].(map[string]any); ok {
		snap.MemUsed = toUint64(m["current"])
		snap.MemTotal = toUint64(m["total"])
	}
	if m, ok := raw["dsk"].(map[string]any); ok {
		snap.DiskUsed = toUint64(m["current"])
		snap.DiskTotal = toUint64(m["total"])
	}
	if m, ok := raw["net"].(map[string]any); ok {
		snap.NetSentTotal = toUint64(m["sent"])
		snap.NetRecvTotal = toUint64(m["recv"])
	}
	if m, ok := raw["sys"].(map[string]any); ok {
		if s, ok := m["hostName"].(string); ok {
			snap.Hostname = s
		}
		if s, ok := m["appVersion"].(string); ok {
			snap.AppVersion = s
		}
		if s, ok := m["coreVersion"].(string); ok {
			snap.CoreVersion = s
		}
		if s, ok := m["cpuType"].(string); ok {
			snap.CpuModel = s
		}
		snap.CpuCores = int(toUint64(m["cpuCount"]))
		snap.BootTime = toUint64(m["bootTime"])
		if snap.BootTime > 0 && now.Unix() > int64(snap.BootTime) {
			snap.UptimeSeconds = uint64(now.Unix()) - snap.BootTime
		}
		snap.LocalIpv4 = toStringSlice(m["ipv4"])
		snap.LocalIpv6 = toStringSlice(m["ipv6"])
	}
	if m, ok := raw["sbd"].(map[string]any); ok {
		if b, ok := m["running"].(bool); ok {
			snap.CoreRunning = b
		}
		if st, ok := m["stats"].(map[string]any); ok {
			snap.CoreUptime = toUint64(st["Uptime"])
		}
	}
	if m, ok := raw["db"].(map[string]any); ok {
		snap.ClientsTotal = int64(toUint64(m["clients"]))
		snap.InboundsTotal = int64(toUint64(m["inbounds"]))
		snap.OutboundsTotal = int64(toUint64(m["outbounds"]))
	}
	return snap
}

func toUint64(v any) uint64 {
	switch n := v.(type) {
	case float64:
		if n < 0 {
			return 0
		}
		return uint64(n)
	case int64:
		if n < 0 {
			return 0
		}
		return uint64(n)
	case int:
		if n < 0 {
			return 0
		}
		return uint64(n)
	case uint64:
		return n
	default:
		return 0
	}
}

func toStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// TestPullNode verifies connectivity and credentials for a stored Pull node.
func (s *NodeService) TestPullNode(ctx context.Context, id uint) (*NodeMetricsSnapshot, error) {
	node, err := s.GetNodeByID(id)
	if err != nil {
		return nil, err
	}
	if node.ConnectMode != model.NodeConnectPull {
		return nil, errors.New("test is only supported for pull mode nodes")
	}
	return s.PullNodeOnce(ctx, node)
}

var (
	pullPollerMu     sync.Mutex
	pullPollerCancel context.CancelFunc
	pullPollerWG     sync.WaitGroup
)

// StartPullPoller starts the singleton background poller for enabled Pull nodes.
func StartPullPoller(parent context.Context, interval time.Duration) {
	pullPollerMu.Lock()
	defer pullPollerMu.Unlock()
	if pullPollerCancel != nil {
		return
	}
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ctx, cancel := context.WithCancel(parent)
	pullPollerCancel = cancel
	pullPollerWG.Add(1)
	go func() {
		defer pullPollerWG.Done()
		svc := &NodeService{}
		poll := func() {
			db := svc.db()
			if db == nil {
				return
			}
			var nodes []model.ManagedNode
			if err := db.Where("connect_mode = ? AND enabled = ?", model.NodeConnectPull, true).Find(&nodes).Error; err != nil {
				return
			}
			for i := range nodes {
				if ctx.Err() != nil {
					return
				}
				node := nodes[i]
				pctx, pcancel := context.WithTimeout(ctx, 7*time.Second)
				_, _ = svc.PullNodeOnce(pctx, &node)
				pcancel()
			}
		}
		poll()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				poll()
			}
		}
	}()
}

// StopPullPoller stops the singleton Pull poller and waits for it to exit.
func StopPullPoller() {
	pullPollerMu.Lock()
	cancel := pullPollerCancel
	pullPollerCancel = nil
	pullPollerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	pullPollerWG.Wait()
}
