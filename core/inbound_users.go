package core

import (
	"github.com/alireza0/s-ui/core/identity"
	suiAnytls "github.com/alireza0/s-ui/core/protocol/anytls"
	suiHysteria "github.com/alireza0/s-ui/core/protocol/hysteria"
	suiHysteria2 "github.com/alireza0/s-ui/core/protocol/hysteria2"
	suiShadowsocks "github.com/alireza0/s-ui/core/protocol/shadowsocks"
	suiSnell "github.com/alireza0/s-ui/core/protocol/snell"
	suiTrojan "github.com/alireza0/s-ui/core/protocol/trojan"
	suiTuic "github.com/alireza0/s-ui/core/protocol/tuic"
	suiVless "github.com/alireza0/s-ui/core/protocol/vless"
	suiVmess "github.com/alireza0/s-ui/core/protocol/vmess"

	"github.com/alireza0/s-ui/core/usersession"
	"github.com/alireza0/s-ui/util/common"

	"github.com/sagernet/sing-box/option"
	sbCommon "github.com/sagernet/sing/common"
)

func (c *Core) UpdateInboundUsers(config []byte) (bool, error) {
	box, err := c.running()
	if err != nil {
		return false, err
	}
	var inboundConfig option.Inbound
	if err = inboundConfig.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return false, err
	}
	inb, found := box.inbound.Get(inboundConfig.Tag)
	if !found {
		return false, nil
	}
	switch options := inboundConfig.Options.(type) {
	case *option.VLESSInboundOptions:
		if in, ok := inb.(*suiVless.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.VMessInboundOptions:
		if in, ok := inb.(*suiVmess.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.TrojanInboundOptions:
		if in, ok := inb.(*suiTrojan.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.TUICInboundOptions:
		if in, ok := inb.(*suiTuic.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.HysteriaInboundOptions:
		if in, ok := inb.(*suiHysteria.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.Hysteria2InboundOptions:
		if in, ok := inb.(*suiHysteria2.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.AnyTLSInboundOptions:
		if in, ok := inb.(*suiAnytls.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.SnellInboundOptions:
		if len(options.Users) == 0 {
			return false, nil
		}
		if in, ok := inb.(*suiSnell.Inbound); ok {
			return true, in.UpdateUsers(options.Users)
		}
	case *option.ShadowsocksInboundOptions:
		if options.Managed || len(options.Users) == 0 {
			return false, nil
		}
		if in, ok := inb.(*suiShadowsocks.MultiInbound); ok {
			return true, in.UpdateUsers(sbCommon.Map(options.Users, func(it option.ShadowsocksUser) string {
				return it.Name
			}), sbCommon.Map(options.Users, func(it option.ShadowsocksUser) string {
				return it.Password
			}))
		}
	}
	return false, nil
}

// CloseInboundUserSessions cuts the sessions of users that are no longer
// enabled on the inbound. Protocols that authenticate once per session keep
// serving a removed user until the session itself is cut, so closing the routed
// connections is not enough for them.
func (c *Core) CloseInboundUserSessions(tag string, keep map[string]struct{}) int {
	box, err := c.running()
	if err != nil {
		return 0
	}
	inb, found := box.inbound.Get(tag)
	if !found {
		return 0
	}
	closer, ok := inb.(usersession.Closer)
	if !ok {
		return 0
	}
	return closer.CloseUserSessions(keep)
}

// KickUserSessions cuts the protocol-level sessions of one user across every
// inbound that has them, for a disconnect asked for from the panel. Unlike a
// removal, nothing is blocked afterwards: the client may connect again.
func (c *Core) KickUserSessions(user string) int {
	box, err := c.running()
	if err != nil {
		return 0
	}
	kicked := 0
	for _, inb := range box.inbound.Inbounds() {
		if closer, ok := inb.(usersession.Closer); ok {
			kicked += closer.KickUserSessions(user)
		}
	}
	return kicked
}

// ValidateInboundConfig decodes an inbound config with the same registries the
// running core uses without mutating any listener. Service saves call it inside
// the business transaction so a config the core would reject rolls back before
// commit.
func (c *Core) ValidateInboundConfig(config []byte) error {
	var inbound option.Inbound
	return inbound.UnmarshalJSONContext(c.ctx, config)
}

// ValidateEndpointConfig decodes one endpoint config without creating it.
func (c *Core) ValidateEndpointConfig(config []byte) error {
	var endpoint option.Endpoint
	return endpoint.UnmarshalJSONContext(c.ctx, config)
}

// ValidateServiceConfig decodes one service config without starting it.
func (c *Core) ValidateServiceConfig(config []byte) error {
	var service option.Service
	return service.UnmarshalJSONContext(c.ctx, config)
}

// CloseClientCarriers permanently revokes protocol-level carriers of the listed
// stable captured ClientIDs across every inbound that indexes identities by ID.
// One pass over inbounds uses each protocol registry's byClient index; ClientID
// 0/unmanaged and name-only protocols (e.g. AnyTLS) are never matched. Closers
// run outside registry locks. Returns the number of protocol carrier entries
// matched (closed or muted). This is permanent revocation semantics, not an
// active-user kick.
func (c *Core) CloseClientCarriers(clientIDs []uint64) int {
	ids := make([]uint64, 0, len(clientIDs))
	seen := make(map[uint64]struct{}, len(clientIDs))
	for _, id := range clientIDs {
		if id == 0 {
			continue
		}
		if _, loaded := seen[id]; loaded {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return 0
	}
	box, err := c.running()
	if err != nil {
		return 0
	}
	total := 0
	for _, inb := range box.inbound.Inbounds() {
		if closer, ok := inb.(usersession.ClientCloser); ok {
			total += closer.CloseClientSessions(ids)
		}
	}
	return total
}

// KickClientCarriers actively disconnects the protocol-level carriers of one
// still-authorized stable ClientID across all ID-indexed inbounds. Fallback
// mutes lift after kickMuteWindow; ClientID 0 is ignored. This preserves the
// existing active-kick semantics rather than permanent revocation.
func (c *Core) KickClientCarriers(clientID uint64) int {
	if clientID == 0 {
		return 0
	}
	box, err := c.running()
	if err != nil {
		return 0
	}
	total := 0
	for _, inb := range box.inbound.Inbounds() {
		if closer, ok := inb.(usersession.ClientCloser); ok {
			total += closer.KickClientSessions(clientID)
		}
	}
	return total
}

// InboundAuthRevokeResult reports what one post-switch invalid-auth revocation
// pass covered on an inbound. Supported is false for inbounds/protocols whose
// auth table does not yet bind per-credential generations (they are left
// untouched rather than approximated by name/ID-wide kicks).
type InboundAuthRevokeResult struct {
	Supported bool
	Carriers  int
	Sessions  int
}

// RevokeInvalidInboundAuth is the narrow post-switch entry for 05: after a
// successful in-place auth-table switch for tag (UpdateInboundUsers returned
// handled=true and err=nil), call this to retire the inbound's invalidated
// credential generations and close exactly the protocol carriers and routed
// sessions captured with those generations. Current-generation carriers and
// sessions on the same inbound, other inbounds, same-name new IDs and
// unmanaged traffic are untouched. Retiring tokens precedes both close passes
// and registration rejects retired tokens under the same locks, so a late
// authenticated connection cannot slip between switch and revocation. Repeated
// calls are no-ops because each generation retires only once.
func (c *Core) RevokeInvalidInboundAuth(tag string) (InboundAuthRevokeResult, error) {
	var result InboundAuthRevokeResult
	box, err := c.running()
	if err != nil {
		return result, err
	}
	inbound, found := box.inbound.Get(tag)
	if !found {
		return result, nil
	}
	revoker, ok := inbound.(usersession.AuthGenerationRevoker)
	if !ok {
		return result, nil
	}
	result.Supported = true
	generations := revoker.RetireInvalidAuth()
	if tracker := box.SessionTracker(); tracker != nil {
		result.Sessions = tracker.CloseByAuthGenerations(generations)
	}
	result.Carriers = revoker.CloseRetiredAuthCarriers(generations)
	return result, nil
}

func (c *Core) isCurrentBox(box *Box) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isRunning && c.instance == box
}

func coreNotRunningError() error {
	return common.NewError("sing-box is not running")
}

func (c *Core) pendingInboundHandover(tag string) *suiVless.RebuildPlan {
	c.authHandoverMu.Lock()
	defer c.authHandoverMu.Unlock()
	return c.authHandovers[tag]
}

func (c *Core) completeInboundHandover(tag string, plan *suiVless.RebuildPlan) bool {
	c.authHandoverMu.Lock()
	defer c.authHandoverMu.Unlock()
	if c.authHandovers[tag] != plan {
		return false
	}
	delete(c.authHandovers, tag)
	return true
}

func (c *Core) closeRetiredAuthGenerations(tracker *SessionTracker, generations []*identity.AuthGeneration, closeCarriers func([]*identity.AuthGeneration) int) (sessions int, carriers int) {
	if len(generations) == 0 {
		return 0, 0
	}
	if tracker != nil {
		sessions = tracker.CloseByAuthGenerations(generations)
	}
	if closeCarriers != nil {
		carriers = closeCarriers(generations)
	}
	return sessions, carriers
}

// PrepareInboundRebuild is the narrow pre-remove handover entry for 05
// structural fallback/upsert of a VLESS inbound. Call it while the old inbound
// for config's tag is still locatable (or while a previous handover for that
// tag is pending after failed rebuild), using the already committed target
// inbound config:
//   - it captures one immutable identity snapshot and plans the target auth
//     table without letting the old listener accept target-only credentials;
//   - it retires and closes only changed/removed/stale generations on the old
//     instance, preserving unchanged tokens/carriers/sessions (e.g. bob);
//   - it clears the old auth lookup table and stores one pending plan per tag;
//     unchanged carriers stay in the shared usersession registry.
//
// Then RemoveInbound(tag) drops the old object/listener and AddInbound(config)
// adopts the pending plan atomically before starting the new listener. If Add
// fails, the plan remains retryable (call PrepareInboundRebuild again with the
// latest committed config to diff from the previous plan). Repeated calls with
// the same content are no-ops. Unsupported protocols/non-VLESS targets return
// Supported=false without changing anything; use RetireInboundAuthGenerations
// for explicit restart, disable, delete, type change or cancelling a pending
// rebuild.
func (c *Core) PrepareInboundRebuild(config []byte) (InboundAuthRevokeResult, error) {
	var result InboundAuthRevokeResult
	box, err := c.running()
	if err != nil {
		return result, err
	}
	var inboundConfig option.Inbound
	if err = inboundConfig.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return result, err
	}
	vlessOptions, ok := inboundConfig.Options.(*option.VLESSInboundOptions)
	if !ok {
		return result, nil
	}
	identities := c.identities.Acquire()
	tag := inboundConfig.Tag
	c.authHandoverMu.Lock()
	if !c.isCurrentBox(box) {
		c.authHandoverMu.Unlock()
		return result, coreNotRunningError()
	}
	existing := c.authHandovers[tag]
	if existing != nil {
		retired := existing.Replan(vlessOptions.Users, identities)
		c.authHandoverMu.Unlock()
		result.Supported = true
		result.Sessions, result.Carriers = c.closeRetiredAuthGenerations(box.SessionTracker(), retired, existing.CloseRetiredAuthCarriers)
		return result, nil
	}
	inbound, found := box.inbound.Get(tag)
	if !found {
		c.authHandoverMu.Unlock()
		return result, nil
	}
	vlessInbound, ok := inbound.(*suiVless.Inbound)
	if !ok {
		c.authHandoverMu.Unlock()
		return result, nil
	}
	plan, retired := vlessInbound.PrepareRebuild(vlessOptions.Users, identities)
	c.authHandovers[tag] = plan
	c.authHandoverMu.Unlock()
	result.Supported = true
	result.Sessions, result.Carriers = c.closeRetiredAuthGenerations(box.SessionTracker(), retired, vlessInbound.CloseRetiredAuthCarriers)
	return result, nil
}

// RetireInboundAuthGenerations retires every generation of the located VLESS
// inbound tag and/or its pending rebuild plan, closes their carriers and routed
// sessions, and discards the pending plan. Call it before RemoveInbound for
// explicit restart/disable/delete/type change (or to cancel a failed pending
// rebuild) so all old carriers are gone; it never scans other inbounds and
// never touches a newly added instance once its plan has been consumed.
func (c *Core) RetireInboundAuthGenerations(tag string) (InboundAuthRevokeResult, error) {
	var result InboundAuthRevokeResult
	box, err := c.running()
	if err != nil {
		return result, err
	}
	c.authHandoverMu.Lock()
	plan := c.authHandovers[tag]
	if plan != nil {
		delete(c.authHandovers, tag)
	}
	c.authHandoverMu.Unlock()
	if plan != nil {
		result.Supported = true
		retired := plan.RetireAll()
		sessions, carriers := c.closeRetiredAuthGenerations(box.SessionTracker(), retired, plan.CloseRetiredAuthCarriers)
		result.Sessions += sessions
		result.Carriers += carriers
	}
	if inbound, found := box.inbound.Get(tag); found {
		if vlessInbound, ok := inbound.(*suiVless.Inbound); ok {
			result.Supported = true
			retired := vlessInbound.RetireAllAuth()
			sessions, carriers := c.closeRetiredAuthGenerations(box.SessionTracker(), retired, vlessInbound.CloseRetiredAuthCarriers)
			result.Sessions += sessions
			result.Carriers += carriers
		}
	}
	return result, nil
}

func (c *Core) retireInboundAuthForBox(box *Box, plans map[string]*suiVless.RebuildPlan) {
	var tracker *SessionTracker
	if box != nil {
		tracker = box.SessionTracker()
	}
	for _, plan := range plans {
		if plan == nil {
			continue
		}
		retired := plan.RetireAll()
		c.closeRetiredAuthGenerations(tracker, retired, plan.CloseRetiredAuthCarriers)
	}
	if box == nil {
		return
	}
	for _, inbound := range box.inbound.Inbounds() {
		vlessInbound, ok := inbound.(*suiVless.Inbound)
		if !ok {
			continue
		}
		retired := vlessInbound.RetireAllAuth()
		c.closeRetiredAuthGenerations(tracker, retired, vlessInbound.CloseRetiredAuthCarriers)
	}
}
