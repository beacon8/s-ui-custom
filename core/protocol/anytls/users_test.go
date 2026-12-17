package anytls

import (
	"testing"

	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/sagernet/sing-box/option"
)

func TestAnyTLSServiceUsersEvidence(t *testing.T) {
	users := []option.AnyTLSUser{
		{Name: "alice", Password: "pw-a"},
		{Name: "bob", Password: "pw-b"},
	}
	raw := []byte(`{"type":"anytls","users":[{"name":"alice","password":"pw-a"},{"name":"bob","password":"pw-b"}]}`)
	decoded := option.Inbound{Type: "anytls", Options: &option.AnyTLSInboundOptions{Users: users}}
	reg := identity.NewRegistry()
	reg.Replace(map[string]uint64{"alice": 11, "bob": 22})
	in := &Inbound{identities: reg}

	panel := usageorigin.Capture(1, raw, []uint64{11, 22}).Bind(raw, decoded).Rows
	got := in.serviceUsers(users, panel)
	if len(got) != 2 || !got[0].Verified || got[0].Slot != 1 || got[0].Principal.ClientID != 11 ||
		!got[1].Verified || got[1].Slot != 2 || got[1].Principal.ClientID != 22 {
		t.Fatalf("panel users=%+v", got)
	}

	stale := identity.NewRegistry()
	stale.Replace(map[string]uint64{"alice": 99, "bob": 22})
	got = (&Inbound{identities: stale}).serviceUsers(users, panel)
	if got[0].Verified || !got[1].Verified {
		t.Fatalf("stale users=%+v", got)
	}

	got = in.serviceUsers([]option.AnyTLSUser{
		{Name: "same", Password: "pw-a"}, {Name: "same", Password: "pw-b"},
	}, panel)
	if got[0].Verified || got[1].Verified {
		t.Fatalf("duplicate names verified: %+v", got)
	}
	got = in.serviceUsers(users, usageorigin.Rows{})
	if got[0].Verified || got[1].Verified {
		t.Fatalf("unknown rows verified: %+v", got)
	}

	static := usageorigin.BindStatic(decoded).Rows
	got = in.serviceUsers(users, static)
	if !got[0].Verified || got[0].Slot != 1 || got[0].Principal.ClientID != 11 {
		t.Fatalf("static users=%+v", got)
	}

	dupRaw := []byte(`{"type":"anytls","users":[{"name":"alice","password":"pw-a"},{"name":"bob","password":"pw-a"}]}`)
	dupDecoded := option.Inbound{Type: "anytls", Options: &option.AnyTLSInboundOptions{Users: []option.AnyTLSUser{
		{Name: "alice", Password: "pw-a"}, {Name: "bob", Password: "pw-a"},
	}}}
	dupRows := usageorigin.Capture(2, dupRaw, []uint64{11, 22}).Bind(dupRaw, dupDecoded).Rows
	got = in.serviceUsers(users, dupRows)
	if got[0].Verified || got[1].Verified {
		t.Fatalf("duplicate credential rows verified: %+v", got)
	}
}
