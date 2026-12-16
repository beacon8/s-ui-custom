package core

import (
	"context"

	"github.com/alireza0/s-ui/core/protocol/vless"
)

type VLESSUsageOrigin = vless.PanelUsageOrigin

func withVLESSUsageOrigins(ctx context.Context, panel []VLESSUsageOrigin, static bool) context.Context {
	return vless.WithUsageOrigins(ctx, panel, static, func(ctx context.Context, origin vless.UsageOrigin) context.Context {
		if origin.Static {
			return WithTrafficOrigin(ctx, TrafficOriginStatic, 0)
		}
		return WithTrafficOrigin(ctx, TrafficOriginPanel, origin.PanelClientID)
	})
}
