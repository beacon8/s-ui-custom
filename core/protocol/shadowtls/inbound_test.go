package shadowtls

import (
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/sagernet/sing-box/option"
)

func TestShadowTLSRouteLookupEvidence(t *testing.T) {
	users := []option.ShadowTLSUser{
		{Name: "alice", Password: "pw-a"},
		{Name: "bob", Password: "pw-b"},
	}
	names := []string{"alice", "bob"}
	raw := []byte(`{"type":"shadowtls","version":3,"users":[{"name":"alice","password":"pw-a"},{"name":"bob","password":"pw-b"}]}`)
	decoded := option.Inbound{Type: "shadowtls", Options: &option.ShadowTLSInboundOptions{Version: 3, Users: users}}
	reg := identity.NewRegistry()
	reg.Replace(map[string]uint64{"alice": 11, "bob": 22})

	panel := usageorigin.Capture(1, raw, []uint64{11, 22}).Bind(raw, decoded).Rows
	lookup := routeLookup(names, panel, reg)
	if len(lookup) != 2 || lookup["alice"].slot != 1 || lookup["alice"].principal.ClientID != 11 || lookup["bob"].slot != 2 || lookup["bob"].principal.ClientID != 22 {
		t.Fatalf("panel lookup=%+v", lookup)
	}
	stale := identity.NewRegistry()
	stale.Replace(map[string]uint64{"alice": 99, "bob": 22})
	lookup = routeLookup(names, panel, stale)
	if _, ok := lookup["alice"]; ok || lookup["bob"].principal.ClientID != 22 {
		t.Fatalf("stale lookup=%+v", lookup)
	}
	if lookup = routeLookup([]string{"same", "same"}, panel, reg); len(lookup) != 0 {
		t.Fatalf("duplicate names resolved: %+v", lookup)
	}
	if lookup = routeLookup(names, usageorigin.Rows{}, reg); len(lookup) != 0 {
		t.Fatalf("unknown rows resolved: %+v", lookup)
	}
	static := usageorigin.BindStatic(decoded).Rows
	lookup = routeLookup(names, static, reg)
	if lookup["alice"].slot != 1 || lookup["alice"].principal.ClientID != 11 {
		t.Fatalf("static lookup=%+v", lookup)
	}

	dupRaw := []byte(`{"type":"shadowtls","version":3,"users":[{"name":"alice","password":"pw-a"},{"name":"bob","password":"pw-a"}]}`)
	dupOptions := option.Inbound{Type: "shadowtls", Options: &option.ShadowTLSInboundOptions{Version: 3, Users: []option.ShadowTLSUser{
		{Name: "alice", Password: "pw-a"}, {Name: "bob", Password: "pw-a"},
	}}}
	dupRows := usageorigin.Capture(2, dupRaw, []uint64{11, 22}).Bind(dupRaw, dupOptions).Rows
	if lookup = routeLookup(names, dupRows, reg); len(lookup) != 0 {
		t.Fatalf("duplicate credential rows resolved: %+v", lookup)
	}
	// Version 2 has no users and never carries per-row evidence.
	v2 := option.Inbound{Type: "shadowtls", Options: &option.ShadowTLSInboundOptions{Version: 2, Password: "global"}}
	if rows := usageorigin.BindStatic(v2).Rows; rows.Len() != 0 {
		t.Fatalf("v2 static rows=%d", rows.Len())
	}
}
