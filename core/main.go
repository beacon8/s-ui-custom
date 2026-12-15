package core

import (
	"context"
	"sync"

	"github.com/alireza0/s-ui/core/identity"
	suiVless "github.com/alireza0/s-ui/core/protocol/vless"
	"github.com/alireza0/s-ui/util/common"

	sb "github.com/sagernet/sing-box"
	sbListener "github.com/sagernet/sing-box/common/listener"
	_ "github.com/sagernet/sing-box/experimental/clashapi"
	_ "github.com/sagernet/sing-box/experimental/v2rayapi"
	"github.com/sagernet/sing-box/option"
	_ "github.com/sagernet/sing-box/transport/v2rayquic"
)

// Core owns the running sing-box instance. Everything mutable lives behind mu,
// and the managers are read off the Box rather than cached in package vars, so
// a caller cannot mix managers from one box with an instance from another.
//
// RWMutex because the panel's status poll calls IsRunning on every request and
// must not queue behind a start.
//
// Lock ordering: service.lifecycleMu (outer) before Core.mu (inner).
type Core struct {
	mu         sync.RWMutex
	isRunning  bool
	instance   *Box
	userLimits map[string]int
	userRates  map[string]UserRate

	userIPLimits  map[string]int
	ipv4PrefixLen int
	ipv6PrefixLen int
	ipLimitDryRun bool

	// proxyPolicies is read on every accepted connection, so it lives outside
	// the box and survives restarts. The context installed below holds a
	// pointer to it, not a snapshot.
	proxyPolicies *proxyPolicyStore

	// identities is the current authorization snapshot (client name -> stable
	// client id). Protocols embed the Principal it resolves into their auth
	// tables; sessions capture that key at authentication. It lives on Core so
	// restarting the box keeps the current authorization map.
	identities *identity.Registry

	// authHandovers holds one pending VLESS structural-rebuild auth plan per
	// tag between PrepareInboundRebuild/RemoveInbound and the next successful
	// AddInbound. Guarded separately so no network close/listener bind runs
	// under it.
	authHandoverMu sync.Mutex
	authHandovers  map[string]*suiVless.RebuildPlan

	// Carries the protocol registries. Built once in NewCore and never
	// reassigned, so it needs no lock.
	ctx context.Context
}

func NewCore() *Core {
	policies := newProxyPolicyStore()
	identities := identity.NewRegistry()
	ctx := sb.Context(context.Background(), InboundRegistry(), OutboundRegistry(),
		EndpointRegistry(), DNSTransportRegistry(), ServiceRegistry(), CertificateProviderRegistry())
	ctx = identity.ContextWithRegistry(ctx, identities)
	ctx = sbListener.WithConnectionPreprocessor(ctx, newProxyPreprocessor(policies))
	return &Core{
		ctx:           ctx,
		proxyPolicies: policies,
		identities:    identities,
		authHandovers: make(map[string]*suiVless.RebuildPlan),
		ipv4PrefixLen: 32,
		ipv6PrefixLen: 64,
	}
}

// SetClientIdentities replaces the current name -> stable client id
// authorization snapshot. Complete replacement removes renamed/deleted names
// and gives a recreated same-name client its new id. Existing authenticated
// sessions keep the identity captured in their auth context; protocols whose
// auth tables embed the principal pick up the new snapshot on the next
// UpdateInboundUsers (wired with the authorization apply).
func (c *Core) SetClientIdentities(byName map[string]uint64) {
	if c == nil || c.identities == nil {
		return
	}
	c.identities.Replace(byName)
}

// ClientIdentities returns a copy of the current authorization identity map.
func (c *Core) ClientIdentities() map[string]uint64 {
	if c == nil || c.identities == nil {
		return map[string]uint64{}
	}
	return c.identities.Snapshot()
}

// SetProxyProtocolPolicies replaces the per-listen-port PROXY policy. It takes
// effect on the next accepted connection; existing connections keep the
// address they were admitted with.
func (c *Core) SetProxyProtocolPolicies(policies map[uint16]ProxyProtocolConfig) {
	if c == nil || c.proxyPolicies == nil {
		return
	}
	c.proxyPolicies.Set(policies)
}

func (c *Core) GetCtx() context.Context {
	return c.ctx
}

func (c *Core) GetInstance() *Box {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.instance
}

func (c *Core) IsRunning() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isRunning
}

// running returns the live box, or an error when the core is stopped. One
// RLock, so a caller cannot see isRunning true and then find instance nil.
func (c *Core) running() (*Box, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.isRunning || c.instance == nil {
		return nil, common.NewError("sing-box is not running")
	}
	return c.instance, nil
}

// Start builds a box from the config and publishes it. The build and the start
// run outside the lock -- they bind listeners and take seconds -- and only the
// publish is locked, so a half-built box is never visible.
func (c *Core) Start(sbConfig []byte) error {
	var opt option.Options
	// Returned, not just logged: an empty option set starts a box with zero
	// inbounds that reports itself healthy, so the watchdog never retries.
	if err := opt.UnmarshalJSONContext(c.ctx, sbConfig); err != nil {
		return common.NewErrorf("unmarshal config: %v", err)
	}

	instance, err := NewBox(Options{
		Context: c.ctx,
		Options: opt,
	})
	if err != nil {
		return err
	}

	if err = instance.Start(); err != nil {
		_ = instance.Close()
		return err
	}

	c.mu.Lock()
	if tracker := instance.SessionTracker(); tracker != nil {
		if len(c.userLimits) > 0 {
			tracker.SetUserLimits(c.userLimits)
		}
		if len(c.userRates) > 0 {
			tracker.SetUserRates(c.userRates)
		}
		if len(c.userIPLimits) > 0 {
			tracker.SetUserIPLimits(c.userIPLimits)
		}
		tracker.SetIPPrefixes(c.ipv4PrefixLen, c.ipv6PrefixLen)
		tracker.SetIPLimitDryRun(c.ipLimitDryRun)
	}
	c.instance = instance
	c.isRunning = true
	c.mu.Unlock()
	return nil
}

// SetUserRates updates per-user bandwidth caps both in Core state (so restarts
// keep them) and on the live SessionTracker immediately. A user missing from
// rates becomes unlimited.
func (c *Core) SetUserRates(rates map[string]UserRate) {
	copied := make(map[string]UserRate, len(rates))
	for user, caps := range rates {
		if user != "" && (caps.UpMbps > 0 || caps.DownMbps > 0) {
			copied[user] = caps
		}
	}
	c.mu.Lock()
	c.userRates = copied
	instance := c.instance
	running := c.isRunning
	c.mu.Unlock()
	if running && instance != nil {
		if tracker := instance.SessionTracker(); tracker != nil {
			tracker.SetUserRates(copied)
		}
	}
}

// SetUserRateChanges applies caps only for the listed users in both Core state
// and the live SessionTracker. It is the narrow path for dynamic policy
// transitions so unrelated users' limiters and tokens are not rebuilt.
func (c *Core) SetUserRateChanges(changes map[string]UserRate) {
	if len(changes) == 0 {
		return
	}
	copied := make(map[string]UserRate, len(changes))
	for user, caps := range changes {
		if user == "" {
			continue
		}
		if caps.UpMbps > 0 || caps.DownMbps > 0 {
			copied[user] = caps
		} else {
			copied[user] = UserRate{}
		}
	}
	c.mu.Lock()
	if c.userRates == nil {
		c.userRates = make(map[string]UserRate)
	}
	for user, caps := range copied {
		if caps.UpMbps > 0 || caps.DownMbps > 0 {
			c.userRates[user] = caps
		} else {
			delete(c.userRates, user)
		}
	}
	instance := c.instance
	running := c.isRunning
	c.mu.Unlock()
	if running && instance != nil {
		if tracker := instance.SessionTracker(); tracker != nil {
			tracker.SetUserRateChanges(copied)
		}
	}
}

// SetUserLimits updates per-user concurrent connection limits both in Core
// state (so restarts keep them) and on the live SessionTracker immediately.
func (c *Core) SetUserLimits(limits map[string]int) {
	copied := make(map[string]int, len(limits))
	for user, limit := range limits {
		if user != "" && limit > 0 {
			copied[user] = limit
		}
	}
	c.mu.Lock()
	c.userLimits = copied
	instance := c.instance
	running := c.isRunning
	c.mu.Unlock()

	if running && instance != nil && instance.SessionTracker() != nil {
		instance.SessionTracker().SetUserLimits(copied)
	}
}

// SetUserIPLimits updates per-user distinct-IP limits both in Core state (so
// restarts keep them) and on the live SessionTracker immediately.
func (c *Core) SetUserIPLimits(limits map[string]int) {
	copied := make(map[string]int, len(limits))
	for user, limit := range limits {
		if user != "" && limit > 0 {
			copied[user] = limit
		}
	}
	c.mu.Lock()
	c.userIPLimits = copied
	instance := c.instance
	running := c.isRunning
	c.mu.Unlock()
	if running && instance != nil {
		if tracker := instance.SessionTracker(); tracker != nil {
			tracker.SetUserIPLimits(copied)
		}
	}
}

// SetIPOptions updates how IPv4/IPv6 addresses are grouped and whether the IP
// limit is a dry run. Existing sessions keep the key they were admitted with.
func (c *Core) SetIPOptions(ipv4PrefixLen, ipv6PrefixLen int, dryRun bool) {
	c.mu.Lock()
	c.ipv4PrefixLen = ipv4PrefixLen
	c.ipv6PrefixLen = ipv6PrefixLen
	c.ipLimitDryRun = dryRun
	instance := c.instance
	running := c.isRunning
	c.mu.Unlock()
	if running && instance != nil {
		if tracker := instance.SessionTracker(); tracker != nil {
			tracker.SetIPPrefixes(ipv4PrefixLen, ipv6PrefixLen)
			tracker.SetIPLimitDryRun(dryRun)
		}
	}
}

// Stop detaches the instance under the lock and closes it outside, since
// Box.Close shuts down ten manager subsystems in sequence.
func (c *Core) Stop() error {
	c.mu.Lock()
	instance := c.instance
	c.instance = nil
	c.isRunning = false
	c.mu.Unlock()

	c.authHandoverMu.Lock()
	handovers := c.authHandovers
	c.authHandovers = make(map[string]*suiVless.RebuildPlan)
	c.authHandoverMu.Unlock()

	if instance == nil {
		if len(handovers) > 0 {
			c.retireInboundAuthForBox(nil, handovers)
		}
		return nil
	}
	// Retire all VLESS instance generations and close their carriers/sessions
	// before closing the box listener scopes; old late auth/registration can no
	// longer traverse a stopped instance, while a future Core.Start gets fresh
	// tokens and a fresh box.
	c.retireInboundAuthForBox(instance, handovers)
	return instance.Close()
}
