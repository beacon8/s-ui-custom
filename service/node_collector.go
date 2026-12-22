package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/shirou/gopsutil/v4/mem"
	gnet "github.com/shirou/gopsutil/v4/net"
)

// NodeMetricsSnapshot is the in-memory runtime telemetry for a single node.
type NodeMetricsSnapshot struct {
	Timestamp       int64    `json:"timestamp"`
	Hostname        string   `json:"hostname"`
	Os              string   `json:"os"`
	Arch            string   `json:"arch"`
	AppVersion      string   `json:"appVersion"`
	CoreVersion     string   `json:"coreVersion"`
	CoreRunning     bool     `json:"coreRunning"`
	CoreUptime      uint64   `json:"coreUptime"`
	BootTime        uint64   `json:"bootTime"`
	UptimeSeconds   uint64   `json:"uptimeSeconds"`
	CpuPercent      float64  `json:"cpuPercent"`
	CpuCores        int      `json:"cpuCores"`
	CpuModel        string   `json:"cpuModel"`
	MemUsed         uint64   `json:"memUsed"`
	MemTotal        uint64   `json:"memTotal"`
	DiskUsed        uint64   `json:"diskUsed"`
	DiskTotal       uint64   `json:"diskTotal"`
	NetUpBps        uint64   `json:"netUpBps"`
	NetDownBps      uint64   `json:"netDownBps"`
	NetSentTotal    uint64   `json:"netSentTotal"`
	NetRecvTotal    uint64   `json:"netRecvTotal"`
	EgressIpv4      string   `json:"egressIpv4"`
	EgressIpv6      string   `json:"egressIpv6"`
	EgressUpdatedAt int64    `json:"egressUpdatedAt"`
	LocalIpv4       []string `json:"localIpv4"`
	LocalIpv6       []string `json:"localIpv6"`
	ClientsTotal    int64    `json:"clientsTotal"`
	ClientsOnline   int64    `json:"clientsOnline"`
	InboundsTotal   int64    `json:"inboundsTotal"`
	OutboundsTotal  int64    `json:"outboundsTotal"`
	SessionsActive  int64    `json:"sessionsActive"`
}

// NodeMetricPoint is a single compact sample stored in the 1-hour ring buffer.
type NodeMetricPoint struct {
	Timestamp  int64   `json:"ts"`
	CpuPercent float64 `json:"cpu"`
	MemPercent float64 `json:"mem"`
	NetUpBps   uint64  `json:"upBps"`
	NetDownBps uint64  `json:"downBps"`
}

// PanelSummary holds panel/sing-box metrics reported alongside OS metrics.
type PanelSummary struct {
	AppVersion     string
	CoreVersion    string
	CoreRunning    bool
	CoreUptime     uint64
	ClientsTotal   int64
	ClientsOnline  int64
	InboundsTotal  int64
	OutboundsTotal int64
	SessionsActive int64
}

// CollectorConfig configures a NodeCollector instance.
type CollectorConfig struct {
	SampleInterval  time.Duration
	NetIface        string
	EgressV4URLs    []string
	EgressV6URLs    []string
	EgressDisabled  bool
	EgressTimeout   time.Duration
	EgressInterval  time.Duration
	SummaryProvider func() PanelSummary
	AppVersion      string
	CoreVersion     string
}

var (
	defaultEgressV4URLs = []string{
		"https://api4.ipify.org",
		"https://ipv4.icanhazip.com",
	}
	defaultEgressV6URLs = []string{
		"https://api6.ipify.org",
		"https://ipv6.icanhazip.com",
	}
	virtualIfacePrefixes = []string{
		"lo", "docker", "veth", "br-", "virbr", "cni", "flannel", "calico",
		"tun", "tap", "wg", "tailscale", "utun", "awdl", "llw", "bridge",
	}
)

func isVirtualInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range virtualIfacePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// ParseEgressURLList splits a comma-separated URL override; "disabled" or
// "none" disables probing for that family.
func ParseEgressURLList(raw string) (urls []string, disabled bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}
	if strings.EqualFold(trimmed, "disabled") || strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "off") {
		return nil, true
	}
	for _, part := range strings.Split(trimmed, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			urls = append(urls, p)
		}
	}
	return urls, len(urls) == 0
}

// ParseEgressIP validates a plain-text IP echo response against the expected
// address family, rejecting HTML or garbage responses.
func ParseEgressIP(body []byte, wantV6 bool) string {
	text := strings.TrimSpace(string(body))
	if text == "" || len(text) > 128 || strings.ContainsAny(text, "<> \t\r\n") {
		return ""
	}
	addr, err := netip.ParseAddr(text)
	if err != nil {
		return ""
	}
	addr = addr.Unmap()
	if wantV6 {
		if !addr.Is6() {
			return ""
		}
	} else {
		if !addr.Is4() {
			return ""
		}
	}
	return addr.String()
}

// NodeCollector gathers smoothed OS telemetry, filtered interface bandwidth,
// local addresses, and low-frequency egress IP probes without blocking callers.
type NodeCollector struct {
	cfg CollectorConfig

	mu              sync.RWMutex
	snapshot        NodeMetricsSnapshot
	prevNetSent     uint64
	prevNetRecv     uint64
	prevNetTime     time.Time
	hasPrevNet      bool
	staticLoaded    bool
	hostname        string
	cpuModel        string
	cpuCores        int
	bootTime        uint64
	egressRefreshCh chan struct{}
	lastEgressTry   time.Time
	started         bool
	cancel          context.CancelFunc
	wg              sync.WaitGroup
}

func NewNodeCollector(cfg CollectorConfig) *NodeCollector {
	if cfg.SampleInterval <= 0 {
		cfg.SampleInterval = 3 * time.Second
	}
	if cfg.EgressTimeout <= 0 {
		cfg.EgressTimeout = 4 * time.Second
	}
	if cfg.EgressInterval <= 0 {
		cfg.EgressInterval = 15 * time.Minute
	}
	if len(cfg.EgressV4URLs) == 0 && !cfg.EgressDisabled {
		cfg.EgressV4URLs = append([]string(nil), defaultEgressV4URLs...)
	}
	if len(cfg.EgressV6URLs) == 0 && !cfg.EgressDisabled {
		cfg.EgressV6URLs = append([]string(nil), defaultEgressV6URLs...)
	}
	if cfg.AppVersion == "" {
		cfg.AppVersion = config.GetVersion()
	}
	if cfg.CoreVersion == "" {
		cfg.CoreVersion = singboxVersion
	}
	return &NodeCollector{
		cfg:             cfg,
		egressRefreshCh: make(chan struct{}, 1),
	}
}

func (c *NodeCollector) loadStatic() {
	if c.staticLoaded {
		return
	}
	c.staticLoaded = true
	c.hostname, _ = os.Hostname()
	c.cpuCores = runtime.NumCPU()
	if infos, err := cpu.Info(); err == nil && len(infos) > 0 {
		c.cpuModel = infos[0].ModelName
	}
	if bt, err := host.BootTime(); err == nil {
		c.bootTime = bt
	}
}

// Start launches the background sampling and egress probe loops.
func (c *NodeCollector) Start(parent context.Context) {
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	c.started = true
	c.cancel = cancel
	c.mu.Unlock()

	c.loadStatic()
	// Prime CPU baseline once and take an immediate sample so Snapshot() is populated right away.
	_, _ = cpu.Percent(0, false)
	c.SampleOnce()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ticker := time.NewTicker(c.cfg.SampleInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.SampleOnce()
			}
		}
	}()

	if !c.cfg.EgressDisabled {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.probeEgress(ctx)
			ticker := time.NewTicker(c.cfg.EgressInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					c.probeEgress(ctx)
				case <-c.egressRefreshCh:
					c.probeEgress(ctx)
				}
			}
		}()
	}
}

// Stop halts background loops and waits for them to exit.
func (c *NodeCollector) Stop() {
	c.mu.Lock()
	cancel := c.cancel
	c.cancel = nil
	c.started = false
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.wg.Wait()
}

// TriggerEgressRefresh schedules a throttled (min 10s interval) egress probe.
func (c *NodeCollector) TriggerEgressRefresh() bool {
	if c.cfg.EgressDisabled {
		return false
	}
	c.mu.Lock()
	now := time.Now()
	if !c.lastEgressTry.IsZero() && now.Sub(c.lastEgressTry) < 10*time.Second {
		c.mu.Unlock()
		return false
	}
	c.lastEgressTry = now
	c.mu.Unlock()
	select {
	case c.egressRefreshCh <- struct{}{}:
		return true
	default:
		return false
	}
}

// ProbeEgressNow performs a synchronous egress IP probe (used by tests and on-demand calls).
func (c *NodeCollector) ProbeEgressNow(ctx context.Context) (v4, v6 string) {
	if c.cfg.EgressDisabled {
		return "", ""
	}
	c.probeEgress(ctx)
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot.EgressIpv4, c.snapshot.EgressIpv6
}

func (c *NodeCollector) probeEgress(ctx context.Context) {
	var v4, v6 string
	if len(c.cfg.EgressV4URLs) > 0 {
		v4 = probeEgressFamily(ctx, c.cfg.EgressV4URLs, false, c.cfg.EgressTimeout)
	}
	if len(c.cfg.EgressV6URLs) > 0 {
		v6 = probeEgressFamily(ctx, c.cfg.EgressV6URLs, true, c.cfg.EgressTimeout)
	}
	c.mu.Lock()
	c.lastEgressTry = time.Now()
	updated := false
	if v4 != "" {
		c.snapshot.EgressIpv4 = v4
		updated = true
	}
	if v6 != "" {
		c.snapshot.EgressIpv6 = v6
		updated = true
	}
	if updated {
		c.snapshot.EgressUpdatedAt = time.Now().Unix()
	}
	c.mu.Unlock()
}

func probeEgressFamily(ctx context.Context, urls []string, wantV6 bool, timeout time.Duration) string {
	network := "tcp4"
	if wantV6 {
		network = "tcp6"
	}
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(dctx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(dctx, network, addr)
		},
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
	defer transport.CloseIdleConnections()

	for _, rawURL := range urls {
		if ctx.Err() != nil {
			return ""
		}
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			continue
		}
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			continue
		}
		req.Header.Set("User-Agent", "s-ui-agent/"+config.GetVersion())
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			continue
		}
		if ip := ParseEgressIP(body, wantV6); ip != "" {
			return ip
		}
	}
	return ""
}

func (c *NodeCollector) SampleOnce() NodeMetricsSnapshot {
	c.loadStatic()
	now := time.Now()

	var cpuPct float64
	if percents, err := cpu.Percent(0, false); err == nil && len(percents) > 0 {
		cpuPct = percents[0]
		if cpuPct < 0 {
			cpuPct = 0
		} else if cpuPct > 100 {
			cpuPct = 100
		}
	}

	var memUsed, memTotal uint64
	if vm, err := mem.VirtualMemory(); err == nil && vm != nil {
		memUsed = vm.Used
		memTotal = vm.Total
	}

	var diskUsed, diskTotal uint64
	if du, err := disk.Usage("/"); err == nil && du != nil {
		diskUsed = du.Used
		diskTotal = du.Total
	}

	sentTotal, recvTotal := readFilteredNetCounters(c.cfg.NetIface)
	localV4, localV6 := readLocalAddresses()

	uptime := uint64(0)
	if c.bootTime > 0 && now.Unix() > int64(c.bootTime) {
		uptime = uint64(now.Unix()) - c.bootTime
	}

	c.mu.Lock()
	var upBps, downBps uint64
	if c.hasPrevNet {
		dt := now.Sub(c.prevNetTime).Seconds()
		if dt > 0 {
			if sentTotal >= c.prevNetSent {
				upBps = uint64(float64(sentTotal-c.prevNetSent) / dt)
			}
			if recvTotal >= c.prevNetRecv {
				downBps = uint64(float64(recvTotal-c.prevNetRecv) / dt)
			}
		}
	}
	c.prevNetSent = sentTotal
	c.prevNetRecv = recvTotal
	c.prevNetTime = now
	c.hasPrevNet = true

	snap := NodeMetricsSnapshot{
		Timestamp:       now.Unix(),
		Hostname:        c.hostname,
		Os:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		AppVersion:      c.cfg.AppVersion,
		CoreVersion:     c.cfg.CoreVersion,
		BootTime:        c.bootTime,
		UptimeSeconds:   uptime,
		CpuPercent:      cpuPct,
		CpuCores:        c.cpuCores,
		CpuModel:        c.cpuModel,
		MemUsed:         memUsed,
		MemTotal:        memTotal,
		DiskUsed:        diskUsed,
		DiskTotal:       diskTotal,
		NetUpBps:        upBps,
		NetDownBps:      downBps,
		NetSentTotal:    sentTotal,
		NetRecvTotal:    recvTotal,
		EgressIpv4:      c.snapshot.EgressIpv4,
		EgressIpv6:      c.snapshot.EgressIpv6,
		EgressUpdatedAt: c.snapshot.EgressUpdatedAt,
		LocalIpv4:       localV4,
		LocalIpv6:       localV6,
	}
	c.snapshot = snap
	c.mu.Unlock()

	if c.cfg.SummaryProvider != nil {
		summary := c.cfg.SummaryProvider()
		applyPanelSummary(&snap, summary)
		c.mu.Lock()
		c.snapshot.AppVersion = snap.AppVersion
		c.snapshot.CoreVersion = snap.CoreVersion
		c.snapshot.CoreRunning = snap.CoreRunning
		c.snapshot.CoreUptime = snap.CoreUptime
		c.snapshot.ClientsTotal = snap.ClientsTotal
		c.snapshot.ClientsOnline = snap.ClientsOnline
		c.snapshot.InboundsTotal = snap.InboundsTotal
		c.snapshot.OutboundsTotal = snap.OutboundsTotal
		c.snapshot.SessionsActive = snap.SessionsActive
		c.mu.Unlock()
	}

	return snap
}

func applyPanelSummary(snap *NodeMetricsSnapshot, summary PanelSummary) {
	if summary.AppVersion != "" {
		snap.AppVersion = summary.AppVersion
	}
	if summary.CoreVersion != "" {
		snap.CoreVersion = summary.CoreVersion
	}
	snap.CoreRunning = summary.CoreRunning
	snap.CoreUptime = summary.CoreUptime
	snap.ClientsTotal = summary.ClientsTotal
	snap.ClientsOnline = summary.ClientsOnline
	snap.InboundsTotal = summary.InboundsTotal
	snap.OutboundsTotal = summary.OutboundsTotal
	snap.SessionsActive = summary.SessionsActive
}

// Snapshot returns the most recent sampled metrics merged with fresh panel summary.
func (c *NodeCollector) Snapshot() NodeMetricsSnapshot {
	c.mu.RLock()
	snap := c.snapshot
	c.mu.RUnlock()
	if snap.Timestamp == 0 {
		snap = c.SampleOnce()
	} else if c.cfg.SummaryProvider != nil {
		applyPanelSummary(&snap, c.cfg.SummaryProvider())
	}
	if snap.BootTime > 0 && time.Now().Unix() > int64(snap.BootTime) {
		snap.UptimeSeconds = uint64(time.Now().Unix()) - snap.BootTime
	}
	return snap
}

func readFilteredNetCounters(targetIface string) (sent, recv uint64) {
	targetIface = strings.TrimSpace(targetIface)
	stats, err := gnet.IOCounters(true)
	if err == nil && len(stats) > 0 {
		matched := false
		for _, st := range stats {
			if targetIface != "" {
				if st.Name != targetIface {
					continue
				}
			} else if isVirtualInterface(st.Name) {
				continue
			}
			sent += st.BytesSent
			recv += st.BytesRecv
			matched = true
		}
		if matched {
			return sent, recv
		}
	}
	if targetIface == "" {
		if total, err := gnet.IOCounters(false); err == nil && len(total) > 0 {
			return total[0].BytesSent, total[0].BytesRecv
		}
	}
	return 0, 0
}

func readLocalAddresses() (ipv4, ipv6 []string) {
	ipv4 = []string{}
	ipv6 = []string{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ipv4, ipv6
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
				continue
			}
			if v4 := ipNet.IP.To4(); v4 != nil {
				ipv4 = append(ipv4, v4.String())
			} else {
				ipv6 = append(ipv6, ipNet.IP.String())
			}
		}
	}
	return ipv4, ipv6
}

// DefaultPanelSummaryProvider reads live sing-box and database counts in-process.
func DefaultPanelSummaryProvider() PanelSummary {
	out := PanelSummary{
		AppVersion:  config.GetVersion(),
		CoreVersion: singboxVersion,
	}
	if corePtr != nil {
		if box := corePtr.GetInstance(); box != nil {
			out.CoreRunning = true
			out.CoreUptime = uint64(box.Uptime())
			if tracker := box.SessionTracker(); tracker != nil {
				var total int64
				for _, n := range tracker.ActiveConnections() {
					total += int64(n)
				}
				out.SessionsActive = total
			}
		}
	}
	if db := database.GetDB(); db != nil {
		var clients, inbounds, outbounds int64
		db.Model(&model.Client{}).Count(&clients)
		db.Model(&model.Inbound{}).Count(&inbounds)
		db.Model(&model.Outbound{}).Count(&outbounds)
		out.ClientsTotal = clients
		out.InboundsTotal = inbounds
		out.OutboundsTotal = outbounds
	}
	var statsSvc StatsService
	if summary, err := statsSvc.GetOnlineSummary(); err == nil {
		out.ClientsOnline = int64(summary.User.Count)
	}
	return out
}

var (
	localCollectorMu sync.Mutex
	localCollector   *NodeCollector
)

// EnsureLocalNodeCollector starts (idempotently) the hub's own local collector.
func EnsureLocalNodeCollector(ctx context.Context) *NodeCollector {
	localCollectorMu.Lock()
	defer localCollectorMu.Unlock()
	if localCollector != nil {
		return localCollector
	}
	v4URLs, v4Disabled := ParseEgressURLList(os.Getenv("SUI_EGRESS_V4_URL"))
	v6URLs, v6Disabled := ParseEgressURLList(os.Getenv("SUI_EGRESS_V6_URL"))
	cfg := CollectorConfig{
		SampleInterval:  3 * time.Second,
		NetIface:        os.Getenv("SUI_NET_IFACE"),
		EgressV4URLs:    v4URLs,
		EgressV6URLs:    v6URLs,
		EgressDisabled:  v4Disabled && v6Disabled,
		SummaryProvider: DefaultPanelSummaryProvider,
	}
	if v4Disabled {
		cfg.EgressV4URLs = nil
	}
	if v6Disabled {
		cfg.EgressV6URLs = nil
	}
	c := NewNodeCollector(cfg)
	c.Start(ctx)
	localCollector = c
	return c
}

// StopLocalNodeCollector stops the hub's local collector if running.
func StopLocalNodeCollector() {
	localCollectorMu.Lock()
	c := localCollector
	localCollector = nil
	localCollectorMu.Unlock()
	if c != nil {
		c.Stop()
	}
}

// LocalNodeSnapshot returns the current host's node telemetry snapshot.
func LocalNodeSnapshot() NodeMetricsSnapshot {
	localCollectorMu.Lock()
	c := localCollector
	localCollectorMu.Unlock()
	if c != nil {
		return c.Snapshot()
	}
	// Fallback single-shot sample when collector hasn't been started yet.
	tmp := NewNodeCollector(CollectorConfig{
		EgressDisabled:  true,
		SummaryProvider: DefaultPanelSummaryProvider,
	})
	return tmp.SampleOnce()
}
