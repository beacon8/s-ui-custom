package identity

import "testing"

func TestSnapshotPrincipalCapturesOneImmutableIdentityVersion(t *testing.T) {
	registry := NewRegistry()
	registry.Replace(map[string]uint64{"alice": 42, "bob": 77})
	snapshot := registry.Acquire()
	registry.Replace(map[string]uint64{"alice": 99, "bob": 88})
	alice := snapshot.Principal("alice")
	bob := snapshot.Principal("bob")
	if alice.ClientID != 42 || alice.Name != "alice" || bob.ClientID != 77 || bob.Name != "bob" {
		t.Fatalf("snapshot principals mixed versions: alice=%+v bob=%+v", alice, bob)
	}
	if got := snapshot.Principal("ghost"); got.ClientID != 0 || got.Name != "ghost" || got.Managed() {
		t.Fatalf("missing principal = %+v", got)
	}
	if got := snapshot.Principal(""); got.ClientID != 0 || got.Name != "" {
		t.Fatalf("empty name principal = %+v", got)
	}
	if got := registry.Principal("alice"); got.ClientID != 99 {
		t.Fatalf("live registry principal = %+v", got)
	}
	var nilSnapshot *Snapshot
	if got := nilSnapshot.Principal("alice"); got.ClientID != 0 || got.Name != "alice" {
		t.Fatalf("nil snapshot principal = %+v", got)
	}
}
