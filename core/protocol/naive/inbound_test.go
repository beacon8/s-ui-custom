package naive

import (
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/auth"
)

func TestNaiveRouteLookupEvidence(t *testing.T) {
	users := []auth.User{
		{Username: "alice", Password: "pw-a"},
		{Username: "bob", Password: "pw-b"},
	}
	names := []string{"alice", "bob"}
	raw := []byte(`{"type":"naive","users":[{"username":"alice","password":"pw-a"},{"username":"bob","password":"pw-b"}]}`)
	decoded := option.Inbound{Type: "naive", Options: &option.NaiveInboundOptions{Users: users}}
	reg := identity.NewRegistry()
	reg.Replace(map[string]uint64{"alice": 11, "bob": 22})

	panel := usageorigin.Capture(1, raw, []uint64{11, 22}).Bind(raw, decoded).Rows
	lookup := routeLookup(names, panel, reg)
	if len(lookup) != 2 || lookup["alice"].slot != 1 || lookup["alice"].principal.ClientID != 11 || lookup["bob"].slot != 2 || lookup["bob"].principal.ClientID != 22 {
		t.Fatalf("panel lookup=%+v", lookup)
	}

	// Stale identity snapshot fails closed for that row only.
	stale := identity.NewRegistry()
	stale.Replace(map[string]uint64{"alice": 99, "bob": 22})
	lookup = routeLookup(names, panel, stale)
	if _, ok := lookup["alice"]; ok || lookup["bob"].principal.ClientID != 22 {
		t.Fatalf("stale lookup=%+v", lookup)
	}

	// Duplicate names are ambiguous and unknown rows carry no proof.
	if lookup = routeLookup([]string{"same", "same"}, panel, reg); len(lookup) != 0 {
		t.Fatalf("duplicate names resolved: %+v", lookup)
	}
	if lookup = routeLookup(names, usageorigin.Rows{}, reg); len(lookup) != 0 {
		t.Fatalf("unknown rows resolved: %+v", lookup)
	}

	// Static start evidence stays static even for a same-name identity.
	static := usageorigin.BindStatic(decoded).Rows
	lookup = routeLookup(names, static, reg)
	if lookup["alice"].slot != 1 || lookup["alice"].principal.ClientID != 11 {
		t.Fatalf("static lookup=%+v", lookup)
	}

	// Naive's authentication key is username+password, so a shared password
	// remains unambiguous per unique username; identical usernames stay ambiguous.
	sharedRaw := []byte(`{"type":"naive","users":[{"username":"alice","password":"pw-a"},{"username":"bob","password":"pw-a"}]}`)
	sharedOptions := option.Inbound{Type: "naive", Options: &option.NaiveInboundOptions{Users: []auth.User{
		{Username: "alice", Password: "pw-a"}, {Username: "bob", Password: "pw-a"},
	}}}
	sharedRows := usageorigin.Capture(2, sharedRaw, []uint64{11, 22}).Bind(sharedRaw, sharedOptions).Rows
	if lookup = routeLookup(names, sharedRows, reg); len(lookup) != 2 {
		t.Fatalf("unique username shared password lookup=%+v", lookup)
	}
	dupRaw := []byte(`{"type":"naive","users":[{"username":"alice","password":"pw-a"},{"username":"alice","password":"pw-a"}]}`)
	dupOptions := option.Inbound{Type: "naive", Options: &option.NaiveInboundOptions{Users: []auth.User{
		{Username: "alice", Password: "pw-a"}, {Username: "alice", Password: "pw-a"},
	}}}
	dupRows := usageorigin.Capture(3, dupRaw, []uint64{11, 22}).Bind(dupRaw, dupOptions).Rows
	if lookup = routeLookup(names, dupRows, reg); len(lookup) != 0 {
		t.Fatalf("duplicate credential rows resolved: %+v", lookup)
	}
}
