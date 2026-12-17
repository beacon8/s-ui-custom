package core

import (
	"fmt"

	suiVless "github.com/alireza0/s-ui/core/protocol/vless"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/alireza0/s-ui/logger"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
)

// Each method below takes the live box once via running() and then works from
// that single reference. The managers come off the box rather than from
// package-level vars, so an add cannot be applied to a manager belonging to a
// box that has since been replaced by a restart.

var coreInboundHandoverAfterCreateHook func(tag string)

func (c *Core) AddInbound(config []byte) error {
	return c.AddInboundWithProxyAuthOwners(config, nil)
}

func (c *Core) AddInboundWithProxyAuthOwners(config []byte, owners []ProxyAuthOwner) error {
	return c.AddInboundWithOrigins(config, owners, nil)
}

func (c *Core) AddInboundWithOrigins(config []byte, owners []ProxyAuthOwner, vless []VLESSUsageOrigin) error {
	return c.AddInboundWithArtifact(config, owners, vless, usageorigin.Rendered{})
}

func (c *Core) AddInboundWithArtifact(config []byte, owners []ProxyAuthOwner, vless []VLESSUsageOrigin, usage usageorigin.Rendered) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var inbound_config option.Inbound
	if err = inbound_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}
	tag := inbound_config.Tag
	_, vlessTarget := inbound_config.Options.(*option.VLESSInboundOptions)
	var plan *suiVless.RebuildPlan
	var busyToken uint64
	state := &box.handovers
	if vlessTarget {
		state.mu.Lock()
		if !c.isCurrentBox(box) {
			state.mu.Unlock()
			return coreNotRunningError()
		}
		if _, occupied := state.busy[tag]; occupied {
			state.mu.Unlock()
			return inboundHandoverBusyError(tag)
		}
		plan = state.plans[tag]
		busyToken, _ = state.claimLocked(tag)
		state.mu.Unlock()
	} else {
		// A pending VLESS handover or in-flight VLESS operation for this tag
		// cannot be bypassed by adding another protocol under the same tag.
		state.mu.Lock()
		if _, occupied := state.busy[tag]; occupied {
			state.mu.Unlock()
			return inboundHandoverBusyError(tag)
		}
		if state.plans[tag] != nil {
			state.mu.Unlock()
			return fmt.Errorf("inbound %s has a pending VLESS auth handover but target config is not VLESS", tag)
		}
		state.mu.Unlock()
	}
	createCtx := box.scope.Context()
	if vlessTarget {
		createCtx = withVLESSUsageOrigins(createCtx, vless, false)
	}
	if plan != nil {
		createCtx = suiVless.WithRebuildPlan(createCtx, plan)
	}
	if err = box.inbound.CreateWithUsage(
		createCtx,
		proxyAuthConstructorRouter(box.router, inbound_config.Type, owners),
		box.logFactory.NewLogger("inbound/"+inbound_config.Type+"["+tag+"]"),
		tag,
		inbound_config.Type,
		inbound_config.Options,
		usage.Bind(config, inbound_config)); err != nil {
		if vlessTarget {
			state.mu.Lock()
			if state.busy[tag] == busyToken {
				delete(state.busy, tag)
			}
			state.mu.Unlock()
		}
		// Keep a prepared handover retryable when the replacement cannot be
		// created/started (port, TLS, etc.); no old listener was resumed.
		return err
	}
	if !vlessTarget {
		return nil
	}
	if plan != nil && coreInboundHandoverAfterCreateHook != nil {
		coreInboundHandoverAfterCreateHook(tag)
	}
	state.mu.Lock()
	ownsBusy := state.busy[tag] == busyToken
	currentBox := c.isCurrentBox(box)
	if plan != nil {
		if !ownsBusy || state.plans[tag] != plan || !currentBox {
			if ownsBusy {
				delete(state.busy, tag)
			}
			state.mu.Unlock()
			// Busy ownership prevented another AddInbound for this tag on this
			// box, and a new Box has its own manager/state; removing by tag here
			// only removes the instance this cancelled call created.
			_ = box.inbound.Remove(tag)
			return fmt.Errorf("inbound %s auth handover was cancelled during rebuild", tag)
		}
		delete(state.plans, tag)
	} else if !currentBox {
		if ownsBusy {
			delete(state.busy, tag)
		}
		state.mu.Unlock()
		_ = box.inbound.Remove(tag)
		return coreNotRunningError()
	}
	if ownsBusy {
		delete(state.busy, tag)
	}
	state.mu.Unlock()
	return nil
}

func (c *Core) RemoveInbound(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove inbound: ", tag)
	return box.inbound.Remove(tag)
}

func (c *Core) AddOutbound(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var outbound_config option.Outbound
	if err = outbound_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	outboundCtx := adapter.WithContext(box.scope.Context(), &adapter.InboundContext{
		Outbound: outbound_config.Tag,
	})

	return box.outbound.Create(
		outboundCtx,
		box.router,
		box.logFactory.NewLogger("outbound/"+outbound_config.Type+"["+outbound_config.Tag+"]"),
		outbound_config.Tag,
		outbound_config.Type,
		outbound_config.Options)
}

// UpsertOutbound atomically replaces an existing outbound with the same tag or
// creates a new one. A failed replacement leaves the old instance serving.
func (c *Core) UpsertOutbound(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var outbound_config option.Outbound
	if err = outbound_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}
	outboundCtx := adapter.WithContext(box.scope.Context(), &adapter.InboundContext{
		Outbound: outbound_config.Tag,
	})
	logger := box.logFactory.NewLogger("outbound/" + outbound_config.Type + "[" + outbound_config.Tag + "]")
	if _, loaded := box.outbound.Outbound(outbound_config.Tag); loaded {
		return box.outbound.Replace(outboundCtx, box.router, logger, outbound_config.Tag, outbound_config.Type, outbound_config.Options)
	}
	return box.outbound.Create(outboundCtx, box.router, logger, outbound_config.Tag, outbound_config.Type, outbound_config.Options)
}

func (c *Core) RemoveOutbound(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove outbound: ", tag)
	return box.outbound.Remove(tag)
}

func (c *Core) AddEndpoint(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var endpoint_config option.Endpoint
	if err = endpoint_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	return box.endpoint.Create(
		box.scope.Context(),
		box.router,
		box.logFactory.NewLogger("endpoint/"+endpoint_config.Type+"["+endpoint_config.Tag+"]"),
		endpoint_config.Tag,
		endpoint_config.Type,
		endpoint_config.Options)
}

func (c *Core) RemoveEndpoint(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove endpoint: ", tag)
	return box.endpoint.Remove(tag)
}

func (c *Core) AddService(config []byte) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	var srv_config option.Service
	if err = srv_config.UnmarshalJSONContext(box.scope.Context(), config); err != nil {
		return err
	}

	return box.service.Create(
		box.scope.Context(),
		box.logFactory.NewLogger("service/"+srv_config.Type+"["+srv_config.Tag+"]"),
		srv_config.Tag,
		srv_config.Type,
		srv_config.Options)
}

func (c *Core) RemoveService(tag string) error {
	box, err := c.running()
	if err != nil {
		return err
	}
	logger.Info("remove service: ", tag)
	return box.service.Remove(tag)
}
