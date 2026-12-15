package identity

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestAuthGenerationTokenIsOpaqueAndProcessLocal(t *testing.T) {
	gen := NewAuthGeneration("vless-a")
	if gen.Inbound() != "vless-a" {
		t.Fatalf("inbound = %q", gen.Inbound())
	}
	if gen.Retired() {
		t.Fatal("fresh generation retired")
	}
	principal := Principal{ClientID: 42, Name: "alice"}.WithAuthGeneration(gen)
	if principal.AuthGeneration() != gen || principal.AuthInbound() != "vless-a" {
		t.Fatalf("principal binding = %+v", principal)
	}
	if !principal.AuthValidForInbound("vless-a") {
		t.Fatal("bound principal invalid for own inbound")
	}
	if principal.AuthValidForInbound("vless-b") {
		t.Fatal("bound principal accepted for another inbound")
	}
	raw, err := json.Marshal(principal)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"clientId":42,"name":"alice"}` {
		t.Fatalf("principal JSON leaked internal generation: %s", raw)
	}
	formatted := fmt.Sprintf("%v / %+v", principal, principal)
	if strings.Contains(formatted, "0x") || strings.Contains(formatted, "authGen") {
		t.Fatalf("principal formatting leaked internal generation: %s", formatted)
	}
	if !gen.Retire() {
		t.Fatal("first Retire returned false")
	}
	if gen.Retire() {
		t.Fatal("second Retire returned true")
	}
	if !gen.Retired() || principal.AuthValidForInbound("vless-a") || principal.AuthValidForInbound("") {
		t.Fatal("retired generation still valid")
	}
	// Legacy principals without a captured generation remain valid.
	legacy := Principal{ClientID: 7, Name: "bob"}
	if !legacy.AuthValidForInbound("any") || legacy.AuthGeneration() != nil || legacy.AuthInbound() != "" {
		t.Fatalf("legacy principal changed: %+v", legacy)
	}
	if NewAuthGeneration("x") == NewAuthGeneration("x") {
		t.Fatal("generation tokens are not unique pointers")
	}
}
