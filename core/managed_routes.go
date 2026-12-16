package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync/atomic"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const (
	managedRouteOutboundTag = "__sui_managed_route__"
	managedRouteHostname    = "__sui_managed_route_source__"
)

// managedRouteTable holds one immutable name -> outbound tag snapshot. Route
// selection and its outbound lookup read the same connection-scoped target, so
// a runtime switch never mixes an old rule with a new outbound in one flow.
type managedRouteTable struct {
	snapshot atomic.Pointer[managedRouteSnapshot]
}

type managedRouteSnapshot struct {
	routes map[string]string
}

func newManagedRouteTable(routes map[string]string) *managedRouteTable {
	table := &managedRouteTable{}
	table.Replace(routes)
	return table
}

func (t *managedRouteTable) Replace(routes map[string]string) {
	copied := make(map[string]string, len(routes))
	for name, tag := range routes {
		if name != "" && tag != "" {
			copied[name] = tag
		}
	}
	t.snapshot.Store(&managedRouteSnapshot{routes: copied})
}

func (t *managedRouteTable) Resolve(user string) (string, bool) {
	if t == nil || user == "" {
		return "", false
	}
	snapshot := t.snapshot.Load()
	if snapshot == nil {
		return "", false
	}
	tag, ok := snapshot.routes[user]
	return tag, ok && tag != ""
}

func (t *managedRouteTable) Snapshot() map[string]string {
	out := map[string]string{}
	if t == nil {
		return out
	}
	snapshot := t.snapshot.Load()
	if snapshot == nil {
		return out
	}
	for name, tag := range snapshot.routes {
		out[name] = tag
	}
	return out
}

type managedRouteTargetContextKey struct{}

func contextWithManagedRouteTarget(ctx context.Context, target string) context.Context {
	return context.WithValue(ctx, managedRouteTargetContextKey{}, target)
}

func managedRouteTargetFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	target, _ := ctx.Value(managedRouteTargetContextKey{}).(string)
	return target
}

// managedRouteRouter keeps the upstream router intact (including sniff,
// hijack-dns, manual rule order and trackers) and only marks connections whose
// authenticated user currently has an exclusive managed binding. The inserted
// sentinel rule follows the leading sniff/hijack-dns rules and precedes manual
// rules, matching the established managed-rule priority.
type managedRouteRouter struct {
	adapter.Router
	table *managedRouteTable
}

func newManagedRouteRouter(base adapter.Router, table *managedRouteTable) adapter.Router {
	return &managedRouteRouter{Router: base, table: table}
}

func (r *managedRouteRouter) prepare(ctx context.Context, metadata *adapter.InboundContext) context.Context {
	if r == nil || metadata == nil {
		return ctx
	}
	if target, ok := r.table.Resolve(metadata.User); ok {
		metadata.SourceHostname = managedRouteHostname
		ctx = contextWithManagedRouteTarget(ctx, target)
	}
	return ctx
}

func (r *managedRouteRouter) prepareMetadata(metadata *adapter.InboundContext) {
	if r == nil || metadata == nil {
		return
	}
	if _, ok := r.table.Resolve(metadata.User); ok {
		metadata.SourceHostname = managedRouteHostname
	}
}

func (r *managedRouteRouter) RouteConnection(ctx context.Context, conn net.Conn, metadata adapter.InboundContext) error {
	ctx = r.prepare(ctx, &metadata)
	return r.Router.RouteConnection(ctx, conn, metadata)
}

func (r *managedRouteRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx = r.prepare(ctx, &metadata)
	r.Router.RouteConnectionEx(ctx, conn, metadata, onClose)
}

func (r *managedRouteRouter) RoutePacketConnection(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext) error {
	ctx = r.prepare(ctx, &metadata)
	return r.Router.RoutePacketConnection(ctx, conn, metadata)
}

func (r *managedRouteRouter) RoutePacketConnectionEx(ctx context.Context, conn N.PacketConn, metadata adapter.InboundContext, onClose N.CloseHandlerFunc) {
	ctx = r.prepare(ctx, &metadata)
	r.Router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

func (r *managedRouteRouter) PreMatch(metadata adapter.InboundContext, firstPacket []byte) adapter.PreMatchResult {
	r.prepareMetadata(&metadata)
	return r.Router.PreMatch(metadata, firstPacket)
}

// managedRouteOutbound is the internal outbound named by the sentinel rule.
// It resolves the connection-scoped target captured at route entry so the
// selected route and dialed outbound stay consistent across runtime switches.
type managedRouteOutbound struct {
	tag     string
	manager adapter.OutboundManager
}

func newManagedRouteOutbound(tag string, manager adapter.OutboundManager) adapter.Outbound {
	return &managedRouteOutbound{tag: tag, manager: manager}
}

func (o *managedRouteOutbound) Type() string           { return "sui-managed-route" }
func (o *managedRouteOutbound) Tag() string            { return o.tag }
func (o *managedRouteOutbound) Dependencies() []string { return nil }
func (o *managedRouteOutbound) Network() []string      { return []string{N.NetworkTCP, N.NetworkUDP} }

func (o *managedRouteOutbound) resolveTarget(ctx context.Context) (adapter.Outbound, error) {
	target := managedRouteTargetFromContext(ctx)
	if target == "" {
		return nil, errors.New("managed route target missing")
	}
	outbound, loaded := o.manager.Outbound(target)
	if !loaded {
		return nil, errors.New("managed route outbound not found: " + target)
	}
	return outbound, nil
}

func (o *managedRouteOutbound) DialContext(ctx context.Context, network string, destination metadata.Socksaddr) (net.Conn, error) {
	target, err := o.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return target.DialContext(ctx, network, destination)
}

func (o *managedRouteOutbound) ListenPacket(ctx context.Context, destination metadata.Socksaddr) (net.PacketConn, error) {
	target, err := o.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return target.ListenPacket(ctx, destination)
}

type managedRouteConfig struct {
	RawConfig []byte
	RouteTag  string
}

func isExactManagedRoutePairRule(raw json.RawMessage) (string, string, bool) {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return "", "", false
	}
	action := ""
	if value, ok := object["action"]; ok {
		if json.Unmarshal(value, &action) != nil {
			return "", "", false
		}
	}
	action = strings.TrimSpace(action)
	if action != "" && action != "route" {
		return "", "", false
	}
	var ruleType string
	if value, ok := object["type"]; ok {
		if json.Unmarshal(value, &ruleType) != nil {
			return "", "", false
		}
	}
	if ruleType == "logical" {
		return "", "", false
	}
	var invert bool
	if value, ok := object["invert"]; ok {
		if json.Unmarshal(value, &invert) == nil && invert {
			return "", "", false
		}
	}
	for key := range object {
		if key != "auth_user" && key != "action" && key != "outbound" {
			return "", "", false
		}
	}
	var users []string
	if value, ok := object["auth_user"]; ok {
		if json.Unmarshal(value, &users) != nil {
			var single string
			if json.Unmarshal(value, &single) != nil {
				return "", "", false
			}
			users = []string{single}
		}
	}
	if len(users) != 1 || users[0] == "" {
		return "", "", false
	}
	var tag string
	if value, ok := object["outbound"]; ok {
		if json.Unmarshal(value, &tag) != nil {
			return "", "", false
		}
	}
	if tag == "" {
		return "", "", false
	}
	return users[0], tag, true
}

// prepareManagedRouteConfig strips startup-generated managed auth_user rules
// for the same binding snapshot (core now owns them through the runtime table)
// and inserts one sentinel route after leading sniff/hijack-dns rules. Manual
// rules keep their original content and relative order.
func prepareManagedRouteConfig(rawConfig []byte, routes map[string]string) (*managedRouteConfig, error) {
	if routes == nil {
		return &managedRouteConfig{RawConfig: rawConfig}, nil
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(rawConfig, &config); err != nil {
		return nil, err
	}
	route := map[string]json.RawMessage{}
	if rawRoute, ok := config["route"]; ok && len(bytes.TrimSpace(rawRoute)) > 0 && !bytes.Equal(bytes.TrimSpace(rawRoute), []byte("null")) {
		if err := json.Unmarshal(rawRoute, &route); err != nil {
			return nil, err
		}
	}
	var rules []json.RawMessage
	if rawRules, ok := route["rules"]; ok && len(bytes.TrimSpace(rawRules)) > 0 && !bytes.Equal(bytes.TrimSpace(rawRules), []byte("null")) {
		if err := json.Unmarshal(rawRules, &rules); err != nil {
			return nil, err
		}
	}
	filtered := make([]json.RawMessage, 0, len(rules)+1)
	for _, rule := range rules {
		if user, tag, ok := isExactManagedRoutePairRule(rule); ok {
			if boundTag, bound := routes[user]; bound && boundTag == tag {
				continue
			}
		}
		filtered = append(filtered, rule)
	}
	insertAt := 0
	for insertAt < len(filtered) {
		var probe struct {
			Action string `json:"action"`
		}
		if json.Unmarshal(filtered[insertAt], &probe) != nil {
			break
		}
		if probe.Action == "sniff" || probe.Action == "hijack-dns" {
			insertAt++
			continue
		}
		break
	}
	sentinel, err := json.Marshal(map[string]any{
		"source_hostname": []string{managedRouteHostname},
		"action":          "route",
		"outbound":        managedRouteOutboundTag,
	})
	if err != nil {
		return nil, err
	}
	merged := make([]json.RawMessage, 0, len(filtered)+1)
	merged = append(merged, filtered[:insertAt]...)
	merged = append(merged, sentinel)
	merged = append(merged, filtered[insertAt:]...)
	encodedRules, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	route["rules"] = encodedRules
	encodedRoute, err := json.Marshal(route)
	if err != nil {
		return nil, err
	}
	config["route"] = encodedRoute
	encoded, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	return &managedRouteConfig{RawConfig: encoded, RouteTag: managedRouteOutboundTag}, nil
}
