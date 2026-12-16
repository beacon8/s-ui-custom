package core

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/sagernet/sing/common/auth"
)

func dialProxyUsageTest(t *testing.T, wire string, port int, target *net.TCPAddr, user, password string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if wire == "socks" {
		socksNegotiate(t, conn, user, password)
		if err := socksConnect(t, conn, target); err != nil {
			t.Fatal(err)
		}
	} else {
		credentials := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
		if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, credentials); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT response=%v error=%v", resp, err)
		}
	}
	return conn
}

func TestProxyPanelTrafficOriginOnAuthenticatedWire249(t *testing.T) {
	for _, tc := range []struct{ name, protocol, wire string }{
		{"socks", "socks", "socks"}, {"http-connect", "http", "http"},
		{"mixed-socks", "mixed", "socks"}, {"mixed-connect", "mixed", "http"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				panelTag = "panel-249"
				shared   = "shared-249"
				renamed  = "renamed-249"
				oldID    = 17
				newID    = 29
			)
			target := startEchoServer(t).Addr().(*net.TCPAddr)
			panelPort, staticPort, unknownPort := freeTCPPort(t), freeTCPPort(t), freeTCPPort(t)
			inbound := func(tag string, port int, user, password string) string {
				return fmt.Sprintf(`{"type":%q,"tag":%q,"listen":"127.0.0.1","listen_port":%d,"users":[{"username":%q,"password":%q}]}`, tc.protocol, tag, port, user, password)
			}
			owner := func(id uint64, user, password string) []ProxyAuthOwner {
				return []ProxyAuthOwner{NewProxyAuthOwner(id, auth.User{Username: user, Password: password})}
			}
			server := NewCore()
			t.Cleanup(func() { _ = server.Stop() })
			config := fmt.Sprintf(`{"log":{"level":"error"},"inbounds":[%s,%s,%s],"outbounds":[{"type":"direct","tag":"direct"}]}`,
				inbound(panelTag, panelPort, shared, "old-password"), inbound("static-249", staticPort, shared, "manual-password"), inbound("unknown-249", unknownPort, shared, "actual-password"))
			if err := server.StartWithProxyAuthOwners([]byte(config), map[string][]ProxyAuthOwner{
				panelTag: owner(oldID, shared, "old-password"),
				// Matching the current name and supplying a nonzero ID isn't evidence if the credential disagrees.
				"unknown-249": owner(newID, shared, "different-password"),
			}); err != nil {
				t.Fatal(err)
			}
			server.SetClientIdentities(map[string]uint64{shared: oldID})
			old := dialProxyUsageTest(t, tc.wire, panelPort, target, shared, "old-password")
			echoPayload(t, old, "old")
			oldSession := waitForSessionIdentity(t, server, shared, oldID)
			rebuild := func(id uint64, user, password string) {
				t.Helper()
				if err := server.RemoveInbound(panelTag); err != nil {
					t.Fatal(err)
				}
				if err := server.AddInboundWithProxyAuthOwners([]byte(inbound(panelTag, panelPort, user, password)), owner(id, user, password)); err != nil {
					t.Fatal(err)
				}
			}
			server.SetClientIdentities(map[string]uint64{renamed: oldID})
			rebuild(oldID, renamed, "renamed-password")
			moved := dialProxyUsageTest(t, tc.wire, panelPort, target, renamed, "renamed-password")
			echoPayload(t, moved, "renamed")
			waitForSessionIdentity(t, server, renamed, oldID)
			rebuild(newID, shared, "reused-password")
			server.SetClientIdentities(map[string]uint64{renamed: oldID, shared: newID})
			fresh := dialProxyUsageTest(t, tc.wire, panelPort, target, shared, "reused-password")
			echoPayload(t, fresh, "reused")
			if session := waitForSessionIdentity(t, server, shared, newID); session.ID == oldSession.ID {
				t.Fatal("rebuilt listener reused the original session")
			}
			echoPayload(t, old, "tail")
			for _, control := range []struct {
				port                   int
				password, payload, tag string
			}{{staticPort, "manual-password", "static", "static-249"}, {unknownPort, "actual-password", "unknown", "unknown-249"}} {
				conn := dialProxyUsageTest(t, tc.wire, control.port, target, shared, control.password)
				echoPayload(t, conn, control.payload)
				if session := waitForSessionIdentity(t, server, shared, 0); session.Inbound != control.tag {
					t.Fatalf("unexpected no-ID session: %+v", session)
				}
				_ = conn.Close()
				waitForUserSessionCount(t, server, shared, 2)
			}
			for _, conn := range []net.Conn{old, moved, fresh} {
				_ = conn.Close()
			}
			waitForUserSessionCount(t, server, shared, 0)
			waitForUserSessionCount(t, server, renamed, 0)

			tracker := server.GetInstance().SessionTracker()
			sample := tracker.DrainLegacyStats()
			want := map[UserTrafficDelta]bool{
				{ClientID: oldID, Name: shared, Up: 7, Down: 7}:  true,
				{ClientID: oldID, Name: renamed, Up: 7, Down: 7}: true,
				{ClientID: newID, Name: shared, Up: 6, Down: 6}:  true,
			}
			for projection, deltas := range map[string][]UserTrafficDelta{"Users": sample.Users, "ConfirmedUsers": sample.ConfirmedUsers} {
				got := make(map[UserTrafficDelta]bool)
				for _, delta := range deltas {
					got[delta] = true
				}
				if len(deltas) != len(want) || !maps.Equal(got, want) {
					t.Fatalf("%s=%+v, want=%v", projection, deltas, want)
				}
			}
			if len(sample.UnverifiedUsers) != 0 || sample.HistoryOverflow || len(sample.UnmanagedSources) != 2 || len(sample.Unmanaged) != 2 {
				t.Fatalf("unexpected unconfirmed traffic: %+v", sample)
			}
			sourceBytes := map[string]int64{"static-249": 6, "unknown-249": 7}
			for _, source := range sample.UnmanagedSources {
				if n := sourceBytes[source.Inbound]; n == 0 || source.Origin != TrafficOriginUnknown || source.HasPrincipal || source.Tag != shared || source.Up != n || source.Down != n || !slices.Contains(sample.Unmanaged, source.TagTraffic) {
					t.Fatalf("unproven source was inferred or lost: %+v", source)
				}
				delete(sourceBytes, source.Inbound)
			}
			history := make(map[string]int64)
			for _, stat := range sample.Stats {
				if stat.Resource == "user" {
					history[stat.Tag] += stat.Traffic
				}
			}
			if !maps.Equal(history, map[string]int64{shared: 52, renamed: 14}) {
				t.Fatalf("legacy user history=%v", history)
			}
			t.Logf("confirmed=%v, unmanaged=%v, bidirectional legacy totals=%v", sample.ConfirmedUsers, sample.Unmanaged, history)
			empty := tracker.DrainLegacyStats()
			if len(empty.Users)+len(empty.ConfirmedUsers)+len(empty.UnverifiedUsers)+len(empty.Unmanaged)+len(empty.UnmanagedSources)+len(empty.Stats) != 0 {
				t.Fatalf("duplicate accounting in the next empty round: %+v", empty)
			}
		})
	}
}
