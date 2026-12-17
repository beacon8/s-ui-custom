package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core/usageorigin"
	"github.com/sagernet/sing-box/adapter"
)

func TestInboundUsage260InstanceAndArtifacts(t *testing.T) {
	c := NewCore()
	t.Cleanup(func() { _ = c.Stop() })
	c.SetClientIdentities(map[string]uint64{"same-name": 999})
	const first = `{"type":"vmess","tag":"instance-a","listen":"127.0.0.1","users":[{"name":"same-name","uuid":"aaaaaaaa-1111-4111-8111-111111111111"}]}`
	const second = `{"type":"vmess","tag":"instance-b","listen":"127.0.0.1","users":[{"name":"same-name","uuid":"aaaaaaaa-1111-4111-8111-111111111111"}]}`
	full := func(inbounds ...string) []byte {
		return []byte(`{"log":{"disabled":true},"inbounds":[` + strings.Join(inbounds, ",") + `],"outbounds":[{"type":"direct"}]}`)
	}
	artifact := func(inboundID uint, raw string, ids ...uint64) usageorigin.Rendered {
		return usageorigin.Capture(inboundID, []byte(raw), ids)
	}
	byTag := func(tag string) adapter.Inbound {
		t.Helper()
		in, ok := c.GetInstance().Inbound().Get(tag)
		if !ok {
			t.Fatalf("missing inbound %s", tag)
		}
		return in
	}
	check := func(in adapter.Inbound, slot int, wantState usageorigin.State, wantID uint64) {
		t.Helper()
		if state, id := c.InboundUsageRows(in).At(slot); state != wantState || id != wantID {
			t.Fatalf("slot %d got state=%d id=%d, want state=%d id=%d", slot, state, id, wantState, wantID)
		}
	}
	update := func(raw string, rendered usageorigin.Rendered) {
		t.Helper()
		if handled, err := c.UpdateInboundUsersWithArtifact([]byte(raw), nil, rendered); !handled || err != nil {
			t.Fatalf("update handled=%v err=%v", handled, err)
		}
	}
	stop := func() {
		t.Helper()
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
	}
	firstPanel := artifact(1, first, 11)
	secondPanel := artifact(2, second, 22)
	indented, err := json.MarshalIndent(json.RawMessage(full(first, second)), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StartWithInboundArtifacts(indented, nil, nil, []usageorigin.Rendered{firstPanel, secondPanel}); err != nil {
		t.Fatal(err)
	}
	a, b := byTag("instance-a"), byTag("instance-b")
	check(a, 0, usageorigin.Panel, 11)
	check(b, 0, usageorigin.Panel, 22)
	check(a, 1, usageorigin.Unknown, 0)

	changed := strings.Replace(first, "aaaaaaaa-", "cccccccc-", 1)
	update(changed, firstPanel) // Stale bytes, even though the tag and ID match.
	check(a, 0, usageorigin.Unknown, 0)
	update(changed, artifact(8, changed, 88)) // Different panel entity under this tag.
	check(a, 0, usageorigin.Unknown, 0)
	update(changed, artifact(1, changed, 33))
	check(a, 0, usageorigin.Panel, 33)
	check(b, 0, usageorigin.Panel, 22)
	wrongShape := strings.Replace(changed, `"users":`, `"tcp_fast_open":true,"users":`, 1)
	update(wrongShape, artifact(1, wrongShape, 33))
	check(a, 0, usageorigin.Unknown, 0)
	update(changed, artifact(1, changed)) // No corresponding ID slot.
	check(a, 0, usageorigin.Unknown, 0)
	update(changed, artifact(1, changed, 0))
	check(a, 0, usageorigin.Unknown, 0)
	update(changed, artifact(1, changed, 33))
	check(a, 0, usageorigin.Panel, 33)

	duplicate := strings.Replace(changed, `}]`, `},{"name":"different","uuid":"CCCCCCCC-1111-4111-8111-111111111111"}]`, 1)
	update(duplicate, artifact(1, duplicate, 33, 0))
	check(a, 0, usageorigin.Unknown, 0)
	check(a, 1, usageorigin.Unknown, 0)
	empty := changed[:strings.Index(changed, `"users":`)] + `"users":null}`
	update(empty, artifact(1, empty))
	check(a, 0, usageorigin.Empty, 0)
	update(changed, artifact(1, changed, 33))
	if err := c.AddInboundWithArtifact([]byte(changed), nil, nil, artifact(1, changed, 44)); err == nil {
		t.Fatal("duplicate tag unexpectedly installed a second instance")
	}
	check(a, 0, usageorigin.Panel, 33)
	if err := c.RemoveInbound("instance-a"); err != nil {
		t.Fatal(err)
	}
	if err := c.AddInboundWithArtifact([]byte(changed), nil, nil, artifact(8, changed, 44)); err != nil {
		t.Fatal(err)
	}
	replacement := byTag("instance-a")
	check(a, 0, usageorigin.Unknown, 0)
	check(replacement, 0, usageorigin.Panel, 44)

	stop()
	check(replacement, 0, usageorigin.Unknown, 0)
	if err := c.StartWithInboundArtifacts(full(second, first), nil, nil, []usageorigin.Rendered{firstPanel, secondPanel}); err != nil {
		t.Fatal(err)
	}
	check(byTag("instance-a"), 0, usageorigin.Unknown, 0)
	check(byTag("instance-b"), 0, usageorigin.Unknown, 0)
	stop()
	if err := c.Start(full(first)); err != nil {
		t.Fatal(err)
	}
	static := byTag("instance-a")
	check(static, 0, usageorigin.Static, 0)
	update(first, firstPanel) // A panel artifact cannot claim this static instance.
	check(static, 0, usageorigin.Unknown, 0)
	stop()
	if err := c.StartWithInboundOrigins(full(first), nil, nil); err != nil {
		t.Fatal(err)
	}
	unknown := byTag("instance-a")
	check(unknown, 0, usageorigin.Unknown, 0)
	update(first, firstPanel) // An instance with missing initial evidence stays unknown.
	check(unknown, 0, usageorigin.Unknown, 0)
}
