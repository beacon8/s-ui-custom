package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"
)

func crpSessionItemByID(t *testing.T, page *ClientSessionPageResponse, id string) ClientSessionItem {
	t.Helper()
	if page == nil {
		t.Fatal("nil session page")
	}
	for _, item := range page.Items {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("session id=%s missing from page", id)
	return ClientSessionItem{}
}

func TestClientSessionCloseByRefDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		alice := &model.Client{Name: "crp-close-alice", Enable: true, Config: json.RawMessage(`{}`)}
		bob := &model.Client{Name: "crp-close-bob", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(alice).Error; err != nil {
			t.Fatal("create alice fixture failed")
		}
		if err := db.Create(bob).Error; err != nil {
			t.Fatal("create bob fixture failed")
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
				t.Fatal("load identity snapshot failed")
			}
			publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		}
		loadAndPublish()
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("start minimal core failed")
		}
		tracker := server.GetInstance().SessionTracker()
		svc := &ClientResourceService{}
		var pairs []crpClientSessionPair
		t.Cleanup(func() {
			for i := range pairs {
				pairs[i].close()
			}
		})
		open := func(tr *core.SessionTracker, targetID uint64, user, addr string, p *identity.Principal, rule string) crpClientSessionPair {
			pair := crpClientSessionOpen(tr, targetID, user, addr, p, rule)
			pairs = append(pairs, pair)
			return pair
		}
		pAlice := identity.Principal{ClientID: uint64(alice.Id), Name: alice.Name}
		pBob := identity.Principal{ClientID: uint64(bob.Id), Name: bob.Name}
		target := open(tracker, uint64(alice.Id), alice.Name, "192.0.2.10:50000", &pAlice, "")
		sibling := open(tracker, uint64(alice.Id), alice.Name, "192.0.2.11:50000", &pAlice, "")
		bobSession := open(tracker, uint64(bob.Id), bob.Name, "192.0.2.12:50000", &pBob, "")

		page, ce := svc.ClientSessionPage(alice.Id, "", 50)
		if ce != nil || page == nil || len(page.Items) != 2 {
			t.Fatal("alice close fixture page invalid")
		}
		targetItem := crpSessionItemByID(t, page, fmt.Sprintf("%d", target.id))
		siblingItem := crpSessionItemByID(t, page, fmt.Sprintf("%d", sibling.id))
		if targetItem.SessionRef == "" || siblingItem.SessionRef == "" || targetItem.SessionRef == siblingItem.SessionRef {
			t.Fatal("sessionRef missing or not per-session")
		}
		for _, ref := range []string{targetItem.SessionRef, siblingItem.SessionRef} {
			if len(ref) < 1 || len(ref) > 512 {
				t.Fatal("sessionRef length out of bounds")
			}
			for _, r := range ref {
				if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
					t.Fatal("sessionRef not URL-safe")
				}
			}
		}

		// Cross-client, wrong-session and malformed refs never remove target.
		_, ce = svc.CloseClientSession(bob.Id, fmt.Sprintf("%d", target.id), targetItem.SessionRef, "admin")
		if ce == nil || ce.Code != "SESSION_STALE" {
			t.Fatal("cross-client sessionRef accepted")
		}
		_, ce = svc.CloseClientSession(alice.Id, fmt.Sprintf("%d", sibling.id), targetItem.SessionRef, "admin")
		if ce == nil || ce.Code != "SESSION_STALE" {
			t.Fatal("wrong session id with target ref accepted")
		}
		for _, badRef := range []string{"", "not-base64!!", strings.Repeat("A", 513), "e30", "eyJ2IjoxfQ"} {
			if _, ce := svc.CloseClientSession(alice.Id, fmt.Sprintf("%d", target.id), badRef, "admin"); ce == nil || ce.Code != "SESSION_STALE" {
				t.Fatal("malformed sessionRef not rejected as stale")
			}
		}
		for _, badID := range []string{"", "0", "01", "-1", "1x"} {
			if _, ce := svc.CloseClientSession(alice.Id, badID, targetItem.SessionRef, "admin"); ce == nil || ce.Code != "INVALID_ID" {
				t.Fatal("non-canonical session id accepted")
			}
		}
		if _, ce := svc.CloseClientSession(999999, fmt.Sprintf("%d", target.id), targetItem.SessionRef, "admin"); ce == nil || ce.Code != "CLIENT_NOT_FOUND" {
			t.Fatal("missing client close not CLIENT_NOT_FOUND")
		}
		if _, ce := svc.CloseClientSession(alice.Id, fmt.Sprintf("%d", target.id), targetItem.SessionRef, ""); ce == nil || ce.Code != "UNAUTHORIZED" {
			t.Fatal("empty actor close not UNAUTHORIZED")
		}
		if tracker.ClientSessions(uint64(alice.Id), 0, 10).Total != 2 || tracker.ClientSessions(uint64(bob.Id), 0, 10).Total != 1 {
			t.Fatal("rejected close removed a session")
		}

		// Stable close succeeds once, audits canonically, and leaves sibling/bob intact.
		var auditBefore int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "closeSession").Count(&auditBefore).Error; err != nil {
			t.Fatal("count audit failed")
		}
		res, ce := svc.CloseClientSession(alice.Id, fmt.Sprintf("%d", target.id), targetItem.SessionRef, "admin")
		if ce != nil || res == nil || res.ClientID != uint64(alice.Id) || res.ID != fmt.Sprintf("%d", target.id) || !res.Closed {
			t.Fatal("valid close failed")
		}
		if tracker.ClientSessions(uint64(alice.Id), 0, 10).Total != 1 || tracker.ClientSessions(uint64(bob.Id), 0, 10).Total != 1 {
			t.Fatal("close removed sibling or unrelated client session")
		}
		var auditRows []model.Changes
		if err := db.Where("key = ? AND action = ?", "clients", "closeSession").Find(&auditRows).Error; err != nil {
			t.Fatal("load close audit failed")
		}
		if int64(len(auditRows)) != auditBefore+1 {
			t.Fatal("close audit count wrong")
		}
		audit := auditRows[len(auditRows)-1]
		if audit.Actor != "admin" || !strings.Contains(string(audit.Obj), fmt.Sprintf(`"id":%d`, alice.Id)) || strings.Contains(string(audit.Obj), targetItem.SessionRef) {
			t.Fatal("close audit actor/content invalid")
		}
		if again, ce := svc.CloseClientSession(alice.Id, fmt.Sprintf("%d", target.id), targetItem.SessionRef, "admin"); ce == nil || ce.Code != "SESSION_STALE" || again != nil {
			t.Fatal("repeat close not SESSION_STALE")
		}
		var auditAfterRepeat int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "closeSession").Count(&auditAfterRepeat).Error; err != nil {
			t.Fatal("count audit repeat failed")
		}
		if auditAfterRepeat != int64(len(auditRows)) {
			t.Fatal("repeat stale close wrote audit")
		}
		// Bob remains independently closable by his own ref.
		bobPage, ce := svc.ClientSessionPage(bob.Id, "", 10)
		if ce != nil || bobPage == nil || len(bobPage.Items) != 1 {
			t.Fatal("bob close fixture page invalid")
		}
		bobItem := crpSessionItemByID(t, bobPage, fmt.Sprintf("%d", bobSession.id))
		if resBob, ce := svc.CloseClientSession(bob.Id, bobItem.ID, bobItem.SessionRef, "admin"); ce != nil || resBob == nil || !resBob.Closed {
			t.Fatal("bob independent close failed")
		}

		// Unmanaged same-name ambiguity rejects close without removing sibling.
		unmanaged := open(tracker, 0, alice.Name, "192.0.2.13:50000", nil, "")
		if _, ce := svc.CloseClientSession(alice.Id, siblingItem.ID, siblingItem.SessionRef, "admin"); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("ambiguous same-name close not rejected")
		}
		if tracker.ClientSessions(uint64(alice.Id), 0, 10).Total != 1 {
			t.Fatal("ambiguous close removed stable session")
		}
		unmanaged.close()

		// Stopped core, unpublished client and DB identity mismatch are DEPENDENCY_UNAVAILABLE.
		ghost := &model.Client{Name: "crp-close-ghost", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(ghost).Error; err != nil {
			t.Fatal("create ghost failed")
		}
		if _, ce := svc.CloseClientSession(ghost.Id, siblingItem.ID, siblingItem.SessionRef, "admin"); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unpublished client close not rejected")
		}
		if err := db.Model(&model.Client{}).Where("id = ?", alice.Id).Update("name", "crp-close-alice-stale").Error; err != nil {
			t.Fatal("update stale db name failed")
		}
		if _, ce := svc.CloseClientSession(alice.Id, siblingItem.ID, siblingItem.SessionRef, "admin"); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("DB identity mismatch close not rejected")
		}
		if err := db.Model(&model.Client{}).Where("id = ?", alice.Id).Update("name", alice.Name).Error; err != nil {
			t.Fatal("restore db name failed")
		}
		if err := server.Stop(); err != nil {
			t.Fatal("stop core failed")
		}
		if _, ce := svc.CloseClientSession(alice.Id, siblingItem.ID, siblingItem.SessionRef, "admin"); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core close not rejected")
		}
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("restart core failed")
		}
		loadAndPublish()
		newTracker := server.GetInstance().SessionTracker()
		newPair := open(newTracker, uint64(alice.Id), alice.Name, "192.0.2.20:50000", &pAlice, "")
		if _, ce := svc.CloseClientSession(alice.Id, siblingItem.ID, siblingItem.SessionRef, "admin"); ce == nil || ce.Code != "SESSION_STALE" {
			t.Fatal("old tracker ref accepted after restart")
		}
		if newTracker.ClientSessions(uint64(alice.Id), 0, 10).Total != 1 {
			t.Fatal("old tracker ref removed new tracker session")
		}
		if newPair.id == 0 {
			t.Fatal("new tracker fixture session id missing")
		}

		// Concurrent close of the same fresh ref: exactly one success, one stale, one audit.
		newPage, ce := svc.ClientSessionPage(alice.Id, "", 10)
		if ce != nil || newPage == nil || len(newPage.Items) != 1 {
			t.Fatal("new tracker page invalid")
		}
		newItem := newPage.Items[0]
		const workers = 2
		start := make(chan struct{})
		results := make(chan *ClientResourceError, workers)
		var wg sync.WaitGroup
		var auditConcBefore int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "closeSession").Count(&auditConcBefore).Error; err != nil {
			t.Fatal("count audit before concurrent close failed")
		}
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, ce := svc.CloseClientSession(alice.Id, newItem.ID, newItem.SessionRef, "admin")
				results <- ce
			}()
		}
		close(start)
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("concurrent close did not finish within bounded wait")
			<-done
			return
		}
		close(results)
		successes, stales := 0, 0
		for ce := range results {
			if ce == nil {
				successes++
			} else if ce.Code == "SESSION_STALE" {
				stales++
			} else {
				t.Fatalf("concurrent close unexpected code=%s", ce.Code)
			}
		}
		if successes != 1 || stales != 1 {
			t.Fatalf("concurrent close successes=%d stales=%d, want 1/1", successes, stales)
		}
		var auditConcAfter int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "closeSession").Count(&auditConcAfter).Error; err != nil {
			t.Fatal("count audit after concurrent close failed")
		}
		if auditConcAfter != auditConcBefore+1 {
			t.Fatal("concurrent close audit count wrong")
		}
	})
}

func TestClientSessionCloseRealVLESSDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		const name = "crp-close-vless"
		const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := &model.Client{Name: name, Enable: true, Config: json.RawMessage(`{"vless":{"name":"crp-close-vless","uuid":"b831381d-6324-4d53-ad4f-8cda48b30811"}}`)}
		if err := db.Create(alice).Error; err != nil {
			t.Fatal("create real vless close client failed")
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
			t.Fatal("load identity snapshot failed")
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		serverPort := sessionIndexFreePort(t)
		if err := server.StartWithInboundOrigins([]byte(crpVlessServerConfig(serverPort, name, uuid)), nil, nil); err != nil {
			t.Fatal("start vless close server failed")
		}
		tracker := server.GetInstance().SessionTracker()
		socksAddr := crpStartVlessClient(t, serverPort, uuid)
		echo := sessionIndexEchoServer(t)
		conn := sessionIndexSocksConn(t, socksAddr, "u", "p", echo)
		closedByTest := false
		closeConn := func() {
			if closedByTest {
				return
			}
			closedByTest = true
			_ = conn.Close()
		}
		t.Cleanup(closeConn)
		echoThroughProxy(t, conn, "warm")
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 1)
		svc := &ClientResourceService{}
		page, ce := svc.ClientSessionPage(alice.Id, "", 50)
		if ce != nil || page == nil || len(page.Items) != 1 || page.Items[0].SessionRef == "" {
			t.Fatal("real vless close page invalid")
		}
		item := page.Items[0]
		res, ce := svc.CloseClientSession(alice.Id, item.ID, item.SessionRef, "admin")
		if ce != nil || res == nil || !res.Closed || res.ClientID != uint64(alice.Id) || res.ID != item.ID {
			t.Fatal("real vless close failed")
		}
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 0)
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buffer := make([]byte, 1)
		if _, err := conn.Read(buffer); err == nil {
			t.Fatal("real vless connection remained readable after close")
		}
		_ = conn.SetReadDeadline(time.Time{})
		empty, ce := svc.ClientSessionPage(alice.Id, "", 50)
		if ce != nil || empty == nil || empty.Total != 0 || len(empty.Items) != 0 {
			t.Fatal("real vless close left session page non-empty")
		}
		if again, ce := svc.CloseClientSession(alice.Id, item.ID, item.SessionRef, "admin"); ce == nil || ce.Code != "SESSION_STALE" || again != nil {
			t.Fatal("real vless repeat close not stale")
		}
	})
}
