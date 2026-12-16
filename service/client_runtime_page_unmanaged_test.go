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

// crpAssertRuntimeNullBoth checks the page row (second return) and the runtime
// response (third return) independently, including explicit JSON null.
func crpAssertRuntimeNullBoth(t *testing.T, svc *ClientResourceService, id uint, label string) {
	t.Helper()
	rt, row, resp := crpFindPageRuntime(t, svc, id)
	if rt != nil || row.Runtime != nil || resp.Items[0].Runtime != nil {
		t.Fatalf("%s runtime nonNull page=%v row=%v response=%v", label, rt != nil, row.Runtime != nil, resp.Items[0].Runtime != nil)
	}
	rawRow, _ := json.Marshal(row)
	rawResp, _ := json.Marshal(resp)
	if !strings.Contains(string(rawRow), `"runtime":null`) {
		t.Fatalf("%s page row JSON missing explicit null", label)
	}
	if !strings.Contains(string(rawResp), `"runtime":null`) {
		t.Fatalf("%s runtime response JSON missing explicit null", label)
	}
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
		identities, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatalf("load identity snapshot: %v", err)
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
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
		const frontPayload = "front-7"
		echoThroughProxy(t, conn, frontPayload)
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
			t.Fatalf("SOCKS session unexpectedly stable attributed: clientIDZero=%v", actual.ClientID == 0)
		}

		svc := &ClientResourceService{}
		crpAssertRuntimeNullBoth(t, svc, alice.Id, "active SOCKS")
		rtBob, rowBob, respBob := crpFindPageRuntime(t, svc, bob.Id)
		if rtBob == nil || rtBob.Online || rtBob.Connections != 0 || rtBob.IPs != 0 || rowBob.Runtime == nil || respBob.Items[0].Runtime == nil {
			t.Fatalf("unrelated bob runtime %s", crpRuntimeFields(rtBob))
		}

		// Mixed known stable session plus unmanaged same-name session: counts
		// would be incomplete, so both page row and runtime response stay null.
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
		crpAssertRuntimeNullBoth(t, svc, alice.Id, "mixed SOCKS+stable")

		// Later completed same-connection echo is the bounded happens-before for
		// the earlier front segment's download aggregate counters. The final
		// segment publication is intentionally not assumed after close.
		echoThroughProxy(t, conn, "still-live")
		closeStable()
		closeConn()
		crpWaitSessions(t, tracker, 0)
		crpAssertRuntimeNullBoth(t, svc, alice.Id, "pre-period SOCKS")

		first := tracker.GetStats()
		up, down, rows := crpUserStats(*first, username)
		if up < int64(len(frontPayload)) || down < int64(len(frontPayload)) || rows != 2 {
			t.Fatalf("first SOCKS period up=%d down=%d rows=%d, want at least front=%d both ways", up, down, rows, len(frontPayload))
		}
		crpAssertRuntimeNullBoth(t, svc, alice.Id, "first-period SOCKS")
	})
}

func TestClientRuntimePageUnmanagedSameNameControlledCycleDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		alice := &model.Client{Name: "crp-ctl-alice", Enable: true, Config: json.RawMessage(`{}`)}
		bob := &model.Client{Name: "crp-ctl-bob", Enable: true, Config: json.RawMessage(`{}`)}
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
		identities, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatalf("load identity snapshot: %v", err)
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("start minimal core failed")
		}
		tracker := server.GetInstance().SessionTracker()
		svc := &ClientResourceService{}

		// Independent fresh tracker: no prior real-SOCKS final counters can leak
		// here. exchangeServiceTraffic returns only after CounterConn increments
		// every read/write aggregate, so the same instance can be strictly checked.
		unmanagedClient, unmanagedTracked := routeServiceSyntheticSession(t, tracker, alice.Name, "192.0.2.90:50000", nil)
		unmanagedClosed := false
		closeUnmanaged := func() {
			if unmanagedClosed {
				return
			}
			unmanagedClosed = true
			_ = unmanagedTracked.Close()
			_ = unmanagedClient.Close()
		}
		t.Cleanup(closeUnmanaged)
		exchangeServiceTraffic(t, unmanagedClient, unmanagedTracked, 9, 4)
		crpAssertRuntimeNullBoth(t, svc, alice.Id, "controlled active unmanaged")
		rtBob, rowBob, respBob := crpFindPageRuntime(t, svc, bob.Id)
		if rtBob == nil || rtBob.Online || rtBob.Connections != 0 || rtBob.IPs != 0 || rowBob.Runtime == nil || respBob.Items[0].Runtime == nil {
			t.Fatalf("controlled unrelated bob nonNull=%v online=%v", rtBob != nil, rtBob != nil && rtBob.Online)
		}

		closeUnmanaged()
		if len(tracker.Sessions()) != 0 {
			t.Fatalf("controlled synthetic session not closed synchronously: count=%d", len(tracker.Sessions()))
		}
		crpAssertRuntimeNullBoth(t, svc, alice.Id, "controlled pre-cycle unmanaged")
		first := tracker.GetStats()
		up, down, rows := crpUserStats(*first, alice.Name)
		if up != 9 || down != 4 || rows != 2 {
			t.Fatalf("controlled first period up=%d down=%d rows=%d, want 9/4 exact", up, down, rows)
		}
		crpAssertRuntimeNullBoth(t, svc, alice.Id, "controlled first-period unmanaged")
		empty := tracker.GetStats()
		if len(*empty) != 0 {
			t.Fatalf("controlled second period rows=%d, want empty", len(*empty))
		}
		rtOffline, rowOffline, respOffline := crpFindPageRuntime(t, svc, alice.Id)
		if rtOffline == nil || rtOffline.Online || rtOffline.Connections != 0 || rtOffline.IPs != 0 ||
			rowOffline.Runtime == nil || respOffline.Items[0].Runtime == nil {
			t.Fatalf("controlled recovered runtime nonNull=%v %s", rtOffline != nil, crpRuntimeFields(rtOffline))
		}

		// Old managed same-name session attributed to another stable ClientID
		// must not make the current id online or ambiguous.
		principalOld := identity.Principal{ClientID: 999999, Name: alice.Name}
		oldClient, oldTracked := routeServiceSyntheticSession(t, tracker, alice.Name, "192.0.2.91:50000", &principalOld)
		oldClosed := false
		closeOld := func() {
			if oldClosed {
				return
			}
			oldClosed = true
			_ = oldTracked.Close()
			_ = oldClient.Close()
		}
		t.Cleanup(closeOld)
		exchangeServiceTraffic(t, oldClient, oldTracked, 1, 1)
		rtOld, rowOld, respOld := crpFindPageRuntime(t, svc, alice.Id)
		if rtOld == nil || rtOld.Online || rtOld.Connections != 0 || rtOld.IPs != 0 ||
			rowOld.Runtime == nil || rowOld.Runtime.Online || respOld.Items[0].Runtime == nil || respOld.Items[0].Runtime.Online {
			t.Fatalf("old other-id same-name affected current runtime nonNull=%v %s", rtOld != nil, crpRuntimeFields(rtOld))
		}
		closeOld()
		if len(tracker.Sessions()) != 0 {
			t.Fatalf("old managed session not closed synchronously: count=%d", len(tracker.Sessions()))
		}
	})
}
