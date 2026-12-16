package vless

import (
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/sagernet/sing-box/option"
)

func TestUsageOriginFollowsEffectiveCredential252(t *testing.T) {
	const raw = "252a0000-1111-4111-8111-000000000001"
	first := option.VLESSUser{Name: "first", UUID: raw}
	last := option.VLESSUser{Name: "last", UUID: strings.ToUpper(raw)}
	identities := identity.NewRegistry()
	identities.Replace(map[string]uint64{"first": 41, "last": 42})
	for _, tc := range []struct {
		name  string
		users []option.VLESSUser
		panel []PanelUsageOrigin
		want  uint64
	}{
		{"normalized UUID last row wins", []option.VLESSUser{first, last}, []PanelUsageOrigin{NewPanelUsageOrigin(41, first), NewPanelUsageOrigin(42, last)}, 42},
		{"sidecar from another render", []option.VLESSUser{last}, []PanelUsageOrigin{NewPanelUsageOrigin(41, first)}, 0},
		{"same credential claimed by two clients", []option.VLESSUser{last, last}, []PanelUsageOrigin{NewPanelUsageOrigin(42, last), NewPanelUsageOrigin(41, last)}, 0},
		{"principal and renderer disagree", []option.VLESSUser{last}, []PanelUsageOrigin{NewPanelUsageOrigin(41, last)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending, _ := buildTargetSnapshot(tc.users, identities.Acquire(), nil, "vless", nil)
			key := effectiveUserUUID(raw)
			old := pending.byUUID[key]
			adopted := (usageOrigins{panel: tc.panel}).attach(pending, tc.users, true).byUUID[key]
			if adopted.origin != (UsageOrigin{PanelClientID: tc.want}) || adopted.principal != old.principal || pending.byUUID[key].origin != (UsageOrigin{}) {
				t.Fatalf("expected panel ID %d with unchanged principal and plan, got %+v", tc.want, adopted.origin)
			}
		})
	}
}
