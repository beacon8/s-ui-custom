package vless

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"maps"

	"github.com/sagernet/sing-box/option"
)

// PanelUsageOrigin ties a stable client ID to the exact rendered user row.
// The sidecar follows the config in memory without retaining credential text.
type PanelUsageOrigin struct {
	clientID uint64
	row      [32]byte
}

func NewPanelUsageOrigin(clientID uint64, user option.VLESSUser) PanelUsageOrigin {
	return PanelUsageOrigin{clientID: clientID, row: usageRowDigest(user)}
}

func usageRowDigest(user option.VLESSUser) [32]byte {
	encoded, _ := json.Marshal(user) // VLESSUser contains only strings.
	return sha256.Sum256(encoded)
}

type UsageOrigin struct {
	PanelClientID uint64
	Static        bool
}

type usageOriginsKey struct{}

type usageOrigins struct {
	panel  []PanelUsageOrigin
	static bool
	bind   func(context.Context, UsageOrigin) context.Context
}

// WithUsageOrigins is scoped to one inbound construction. The constructor
// consumes the row sidecar before saving the context on the listener.
func WithUsageOrigins(ctx context.Context, panel []PanelUsageOrigin, static bool, bind func(context.Context, UsageOrigin) context.Context) context.Context {
	return context.WithValue(ctx, usageOriginsKey{}, &usageOrigins{panel: panel, static: static, bind: bind})
}

func takeUsageOrigins(ctx context.Context) usageOrigins {
	pending, _ := ctx.Value(usageOriginsKey{}).(*usageOrigins)
	if pending == nil {
		return usageOrigins{}
	}
	origins := *pending
	*pending = usageOrigins{}
	return origins
}

// attach applies evidence to the auth snapshot about to be published. Rebuild
// adoption copies the plan's map, preserving its immutable auth tokens for
// retry. Prior generations and already-authenticated contexts keep their data.
func (o usageOrigins) attach(snapshot *authSnapshot, users []option.VLESSUser, shared bool) *authSnapshot {
	if !o.static && len(o.panel) == 0 {
		return snapshot
	}
	if !o.static {
		if len(o.panel) != len(users) {
			return snapshot
		}
		ids := make(map[[32]byte]uint64, len(users))
		for i, user := range users {
			row := o.panel[i]
			id, seen := ids[row.row]
			if row.row != usageRowDigest(user) || (seen && id != row.clientID) {
				return snapshot
			}
			ids[row.row] = row.clientID
		}
	}
	if shared {
		snapshot = &authSnapshot{byUUID: maps.Clone(snapshot.byUUID)}
	}
	for i, user := range users {
		key := effectiveUserUUID(user.UUID)
		record := snapshot.byUUID[key]
		origin := UsageOrigin{Static: o.static}
		if !o.static {
			if id := o.panel[i].clientID; id == record.principal.ClientID {
				origin.PanelClientID = id
			}
		}
		// Iterate in auth-table order so duplicate normalized UUIDs have the
		// same last-row winner, including when that row has no trusted ID.
		record.origin = origin
		snapshot.byUUID[key] = record
	}
	return snapshot
}
