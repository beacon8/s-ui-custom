package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
)

func crpSocksServerConfig(port int, username, password string) string {
	return fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{
			"type": "socks",
			"tag": "crp-socks-in",
			"listen": "127.0.0.1",
			"listen_port": %d,
			"users": [{"username": %q, "password": %q}]
		}],
		"outbounds": [{"type": "direct", "tag": "direct"}]
	}`, port, username, password)
}

func crpWaitSessionUser(t *testing.T, tracker *core.SessionTracker, username string, want int) []core.SessionInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var sessions []core.SessionInfo
	for time.Now().Before(deadline) {
		sessions = tracker.Sessions()
		count := 0
		for _, session := range sessions {
			if session.User == username {
				count++
			}
		}
		if count == want {
			return sessions
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("sessions for user match count did not reach want=%d (total=%d)", want, len(sessions))
	return nil
}

func TestClientRuntimePageUnmanagedSameNameSOCKSIsNullDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		const username = "crp-socks-alice"
		alice := &model.Client{Name: username, Enable: true, Config: json.RawMessage(`{}`)}
		bob := &model.Client{Name: "crp-socks-bob", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(alice).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(bob).Error; err != nil {
			t.Fatal(err)
		}

		server := core.NewCore()
		previousCore := corePtr
		corePtr = server
		t.Cleanup(func() {
			corePtr = previousCore
			_ = server.Stop()
		})
		loadAndPublish := func() {
			t.Helper()
			identities, err := loadClientIdentitySnapshot(db)
			if err != nil {
				t.Fatalf("load identity snapshot: %v", err)
			}
			publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		}
		loadAndPublish()
		port := sessionIndexFreePort(t)
		if err := server.Start([]byte(crpSocksServerConfig(port, username, "crp-pass"))); err != nil {
			t.Fatal("start socks server failed")
		}
		tracker := server.GetInstance().SessionTracker()
		echo := sessionIndexEchoServer(t)
		addr := fmt.Sprintf("127.0.0.1:%d", port)

		conn := sessionIndexSocksConn(t, addr, username, "crp-pass", echo)
		closed := false
		closeConn := func() {
			if closed {
				return
			}
			closed = true
			_ = conn.Close()
		}
		t.Cleanup(closeConn)
		echoThroughProxy(t, conn, "warm")
		sessions := crpWaitSessionUser(t, tracker, username, 1)
		var actual *core.SessionInfo
		for i := range sessions {
			if sessions[i].User == username {
				actual = &sessions[i]
				break
			}
		}
		if actual == nil {
			t.Fatal("SOCKS session match missing")
		}
		if actual.ClientID != 0 {
			t.Fatalf("SOCKS session unexpectedly stable attributed: clientIDZero=%v identityNameMatch=%v", actual.ClientID == 0, actual.User == username)
		}

		svc := &ClientResourceService{}
		rtAlice, _, fullAlice := crpFindPageRuntime(t, svc, alice.Id)
		if rtAlice != nil {
			t.Fatalf("active unmanaged same-name runtime nonNull=%v", rtAlice != nil)
		}
		if fullAlice.Items[0].Runtime != nil {
			t.Fatalf("active unmanaged same-name page runtime nonNull=%v", fullAlice.Items[0].Runtime != nil)
		}
		rawRow, _ := json.Marshal(fullAlice.Items[0])
		if !strings.Contains(string(rawRow), `"runtime":null`) {
			t.Fatal("active unmanaged same-name page JSON missing explicit null")
		}
		rawRuntime, _ := json.Marshal(fullAlice)
		if !strings.Contains(string(rawRuntime), `"runtime":null`) {
			t.Fatal("active unmanaged same-name runtime JSON missing explicit null")
		}
		rtBob, _, _ := crpFindPageRuntime(t, svc, bob.Id)
		if rtBob == nil || rtBob.Online || rtBob.Connections != 0 || rtBob.IPs != 0 {
			t.Fatalf("unrelated published client runtime %s", crpRuntimeFields(rtBob))
		}

		// Mixed known stable session plus unmanaged same-name session: counts
		// would be incomplete, so the target still must be unknown null.
		principalAlice := identity.Principal{ClientID: uint64(alice.Id), Name: alice.Name}
		stableClient, stableTracked := routeServiceSyntheticSession(t, tracker, alice.Name, "192.0.2.80:50000", &principalAlice)
		stableClosed := false
		closeStable := func() {
			if stableClosed {
				return
			}
			stableClosed = true
			_ = stableClient.Close()
			_ = stableTracked.Close()
		}
		t.Cleanup(closeStable)
		exchangeServiceTraffic(t, stableClient, stableTracked, 3, 2)
		rtMixed, _, fullMixed := crpFindPageRuntime(t, svc, alice.Id)
		if rtMixed != nil || fullMixed.Items[0].Runtime != nil {
			t.Fatalf("mixed known+unmanaged same-name runtime nonNull=%v responseNonNull=%v", rtMixed != nil, fullMixed.Items[0].Runtime != nil)
		}
		echoThroughProxy(t, conn, "still-live")

		closeStable()
		closeConn()
		crpWaitSessions(t, tracker, 0)
		drained := tracker.GetStats()
		if up, down, rows := crpUserStats(*drained, username); up <= 0 || down <= 0 || rows != 2 {
			t.Fatalf("unmanaged+stable GetStats exact-shape failed upPositive=%v downPositive=%v rows=%d", up > 0, down > 0, rows)
		}
		rtPeriod, _, fullPeriod := crpFindPageRuntime(t, svc, alice.Id)
		if rtPeriod != nil || fullPeriod.Items[0].Runtime != nil {
			t.Fatalf("recent unmanaged period runtime nonNull=%v responseNonNull=%v", rtPeriod != nil, fullPeriod.Items[0].Runtime != nil)
		}
		empty := tracker.GetStats()
		if up, down, rows := crpUserStats(*empty, username); up != 0 || down != 0 || rows != 0 {
			t.Fatalf("next empty period user rows=%d", rows)
		}
		rtOffline, _, _ := crpFindPageRuntime(t, svc, alice.Id)
		if rtOffline == nil || rtOffline.Online || rtOffline.Connections != 0 || rtOffline.IPs != 0 {
			t.Fatalf("cleared same-name ambiguity runtime %s", crpRuntimeFields(rtOffline))
		}

		// An old managed session that belongs to another stable ClientID with the
		// same display name must not be counted as this current client active.
		principalOld := identity.Principal{ClientID: 999999, Name: alice.Name}
		oldClient, oldTracked := routeServiceSyntheticSession(t, tracker, alice.Name, "192.0.2.81:50000", &principalOld)
		oldClosed := false
		closeOld := func() {
			if oldClosed {
				return
			}
			oldClosed = true
			_ = oldClient.Close()
			_ = oldTracked.Close()
		}
		t.Cleanup(closeOld)
		exchangeServiceTraffic(t, oldClient, oldTracked, 1, 1)
		rtOld, _, _ := crpFindPageRuntime(t, svc, alice.Id)
		if rtOld == nil || rtOld.Online || rtOld.Connections != 0 || rtOld.IPs != 0 {
			t.Fatalf("old other-id same-name session marked current runtime %s", crpRuntimeFields(rtOld))
		}
		closeOld()
	})
}
