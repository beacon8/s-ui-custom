package core

import (
	"context"
	"encoding/json"

	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
)

// bindInboundUsageOrigin maps same-generation row evidence to the existing
// accounting handoff. Panel IDs only travel with a matching principal ID.
func bindInboundUsageOrigin(ctx context.Context, state usageorigin.State, clientID uint64) context.Context {
	switch state {
	case usageorigin.Static:
		return WithTrafficOrigin(ctx, TrafficOriginStatic, 0)
	case usageorigin.Panel:
		return WithTrafficOrigin(ctx, TrafficOriginPanel, clientID)
	default:
		return ctx
	}
}

// InboundUsageRows returns the read-only snapshot for this exact live inbound
// instance. It is a configuration snapshot for downstream wiring. A connection
// must use the snapshot captured with its own authentication generation.
func (c *Core) InboundUsageRows(inbound adapter.Inbound) usageorigin.Rows {
	box, err := c.running()
	if err != nil {
		return usageorigin.Rows{}
	}
	return box.inbound.UsageBinding(inbound).Snapshot()
}

func resolveInboundUsage(raw []byte, inbounds []option.Inbound, rendered []usageorigin.Rendered, static bool) []usageorigin.Config {
	if static {
		resolved := make([]usageorigin.Config, len(inbounds))
		for i, inbound := range inbounds {
			resolved[i] = usageorigin.BindStatic(inbound)
		}
		return resolved
	}
	if len(rendered) == 0 || len(rendered) != len(inbounds) {
		return nil
	}
	var config struct {
		Inbounds []json.RawMessage `json:"inbounds"`
	}
	if json.Unmarshal(raw, &config) != nil || len(config.Inbounds) != len(rendered) {
		return nil
	}
	resolved := make([]usageorigin.Config, len(inbounds))
	for i, inbound := range inbounds {
		resolved[i] = rendered[i].Bind(config.Inbounds[i], inbound)
	}
	return resolved
}
