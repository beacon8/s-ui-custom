package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database/model"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

type crpClientSessionPair struct {
	tracker *core.SessionTracker
	client  net.Conn
	tracked net.Conn
	id      uint64
	closed  bool
}

func crpClientSessionOpen(tracker *core.SessionTracker, targetID uint64, user, clientAddr string, principal *identity.Principal, rule string) crpClientSessionPair {
	client, server := net.Pipe()
	metadata := adapter.InboundContext{
		Inbound:     "crp-session-in",
		User:        user,
		Source:      M.ParseSocksaddr("198.51.100.10:40000"),
		ClientAddr:  M.ParseSocksaddr(clientAddr),
		Destination: M.ParseSocksaddr("example.com:443"),
	}
	if rule != "" {
		metadata.RouteRule = rule
	}
	ctx := context.Background()
	if principal != nil {
		ctx = identity.WithPrincipal(ctx, *principal)
	}
	tracked := tracker.RoutedConnection(ctx, server, metadata, nil, nil)
	pair := crpClientSessionPair{tracker: tracker, client: client, tracked: tracked}
	page := tracker.ClientSessions(targetID, 0, 10)
	if len(page.Sessions) > 0 {
		if id, err := strconv.ParseUint(page.Sessions[0].ID, 10, 64); err == nil {
			pair.id = id
		}
	}
	return pair
}

func (p *crpClientSessionPair) close() {
	if p == nil || p.closed {
		return
	}
	p.closed = true
	_ = p.tracked.Close()
	_ = p.client.Close()
}

func crpCloseSessionID(t *testing.T, pairs []crpClientSessionPair, tracker *core.SessionTracker, id uint64) {
	t.Helper()
	for i := range pairs {
		if pairs[i].tracker == tracker && pairs[i].id == id && !pairs[i].closed {
			pairs[i].close()
			return
		}
	}
	t.Fatalf("session id=%d not found for close", id)
}

func crpSessionPageUserStats(stats []model.Stats, tag string) (up, down int64, rows int) {
	for _, row := range stats {
		if row.Resource != "user" || row.Tag != tag {
			continue
		}
		rows++
		if row.Direction {
			up += row.Traffic
		} else {
			down += row.Traffic
		}
	}
	return up, down, rows
}

func TestClientSessionPageRealVLESSDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		const name = "crp-session-vless"
		const uuid = "b831381d-6324-4d53-ad4f-8cda48b30811"
		alice := &model.Client{Name: name, Enable: true, Config: json.RawMessage(`{"vless":{"name":"crp-session-vless","uuid":"b831381d-6324-4d53-ad4f-8cda48b30811"}}`)}
		if err := db.Create(alice).Error; err != nil {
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
			t.Fatal("load identity snapshot failed")
		}
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		serverPort := sessionIndexFreePort(t)
		if err := server.StartWithInboundOrigins([]byte(crpVlessServerConfig(serverPort, name, uuid)), nil, nil); err != nil {
			t.Fatal("start vless server failed")
		}
		tracker := server.GetInstance().SessionTracker()
		socksAddr := crpStartVlessClient(t, serverPort, uuid)
		echo := sessionIndexEchoServer(t)
		conn := sessionIndexSocksConn(t, socksAddr, "u", "p", echo)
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
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 1)
		crpAssertClientSessionsStable(t, tracker, uint64(alice.Id))

		svc := &ClientResourceService{}
		page, ce := svc.ClientSessionPage(alice.Id, "", 50)
		if ce != nil || page == nil || page.ClientID != uint64(alice.Id) || page.Total < 1 || len(page.Items) != page.Total || page.NextCursor != "" || page.SampledAt <= 0 {
			t.Fatalf("real vless session page ceNil=%v clientMatch=%v total=%d items=%d nextEmpty=%v sampledPositive=%v", ce == nil, page != nil && page.ClientID == uint64(alice.Id), pageTotal(page), pageItems(page), page != nil && page.NextCursor == "", page != nil && page.SampledAt > 0)
		}
		for _, item := range page.Items {
			if item.ClientID != uint64(alice.Id) {
				t.Fatalf("item clientId mismatch expected=%d gotZero=%v", alice.Id, item.ClientID == 0)
			}
			parsed, err := strconv.ParseUint(item.ID, 10, 64)
			if err != nil || parsed == 0 || strconv.FormatUint(parsed, 10) != item.ID {
				t.Fatal("session id is not canonical decimal string")
			}
			if item.CreatedAt <= 0 || item.CreatedAt > time.Now().Unix()+5 {
				t.Fatalf("createdAt not unix seconds: positive=%v", item.CreatedAt > 0)
			}
		}
		raw, _ := json.Marshal(page)
		for _, forbidden := range []string{`"rule"`, `"config"`, `"uuid"`, `"authGen"`, `"identityName"`, `"token"`, uuid} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatal("session page JSON leaked forbidden key or credential")
			}
		}
		closeConn()
		crpWaitClientSessions(t, tracker, uint64(alice.Id), 0)
		empty, ce := svc.ClientSessionPage(alice.Id, "", 50)
		if ce != nil || empty == nil || empty.Total != 0 || empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != "" {
			t.Fatalf("empty real vless page ceNil=%v itemsNonNil=%v total=%d nextEmpty=%v", ce == nil, empty != nil && empty.Items != nil, pageTotal(empty), empty != nil && empty.NextCursor == "")
		}
		rawEmpty, _ := json.Marshal(empty)
		if !strings.Contains(string(rawEmpty), `"items":[]`) {
			t.Fatal("empty items must encode as JSON array")
		}
		if err := server.Stop(); err != nil {
			t.Fatal("stop core failed")
		}
		if _, ce := svc.ClientSessionPage(alice.Id, "", 50); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core session page did not return DEPENDENCY_UNAVAILABLE")
		}
	})
}

func pageTotal(page *ClientSessionPageResponse) int {
	if page == nil {
		return -1
	}
	return page.Total
}

func pageItems(page *ClientSessionPageResponse) int {
	if page == nil {
		return -1
	}
	return len(page.Items)
}

func TestClientSessionPageIdentityPaginationCursorAndIsolationDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		alice := &model.Client{Name: "crp-session-alice", Enable: true, Config: json.RawMessage(`{}`)}
		bob := &model.Client{Name: "crp-session-bob", Enable: true, Config: json.RawMessage(`{}`)}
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
		open := func(tracker *core.SessionTracker, targetID uint64, user, addr string, p *identity.Principal, rule string) crpClientSessionPair {
			pair := crpClientSessionOpen(tracker, targetID, user, addr, p, rule)
			pairs = append(pairs, pair)
			return pair
		}
		pAlice := identity.Principal{ClientID: uint64(alice.Id), Name: alice.Name}
		pBob := identity.Principal{ClientID: uint64(bob.Id), Name: bob.Name}
		for i := 0; i < 5; i++ {
			open(tracker, uint64(alice.Id), alice.Name, fmt.Sprintf("192.0.2.%d:50000", 10+i), &pAlice, "raw-rule-secret-config")
		}
		open(tracker, uint64(bob.Id), bob.Name, "192.0.2.30:50000", &pBob, "")
		open(tracker, uint64(bob.Id), bob.Name, "192.0.2.31:50000", &pBob, "")

		page, ce := svc.ClientSessionPage(alice.Id, "", 0)
		if ce != nil || page == nil || page.ClientID != uint64(alice.Id) || page.Total != 5 || len(page.Items) != 5 || page.NextCursor != "" || page.SampledAt <= 0 {
			t.Fatal("default session page shape invalid")
		}
		for _, item := range page.Items {
			if item.ClientID != uint64(alice.Id) {
				t.Fatal("default page item clientId mismatch")
			}
			if _, err := strconv.ParseUint(item.ID, 10, 64); err != nil {
				t.Fatal("session id not decimal")
			}
			if item.Source == "" || item.Client == "" || item.Destination == "" {
				t.Fatal("display address fields missing")
			}
		}
		raw, _ := json.Marshal(page)
		for _, forbidden := range []string{`"rule"`, "raw-rule-secret-config", `"config"`, `"uuid"`, `"authGen"`, `"identityName"`, `"token"`} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatal("session page leaked rule/config/internal field")
			}
		}
		var decoded struct {
			ClientID uint64 `json:"clientId"`
			Items    []struct {
				ID          string          `json:"id"`
				ClientID    uint64          `json:"clientId"`
				Source      json.RawMessage `json:"source"`
				Client      json.RawMessage `json:"client"`
				Destination json.RawMessage `json:"destination"`
				Domain      json.RawMessage `json:"domain"`
				CreatedAt   int64           `json:"createdAt"`
			} `json:"items"`
			Total      int    `json:"total"`
			NextCursor string `json:"nextCursor"`
			SampledAt  int64  `json:"sampledAt"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal("session page JSON decode failed")
		}
		for _, item := range decoded.Items {
			for _, field := range []json.RawMessage{item.Source, item.Client, item.Destination} {
				if len(field) == 0 || field[0] != '"' {
					t.Fatal("address/domain field not string JSON")
				}
			}
		}

		if _, ce := svc.ClientSessionPage(alice.Id, "", 101); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatal("limit 101 not rejected")
		}
		if _, ce := svc.ClientSessionPage(alice.Id, "", -1); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatal("limit -1 not rejected")
		}
		for _, badCursor := range []string{"not-base64!!", strings.Repeat("A", 600), "e30", "eyJ2IjoxfQ"} {
			if _, ce := svc.ClientSessionPage(alice.Id, badCursor, 10); ce == nil || ce.Code != "INVALID_CURSOR" {
				t.Fatal("malformed cursor not rejected")
			}
		}

		// Strict walk with limit=2 and no duplicate/lost sessions.
		seen := map[string]bool{}
		cursor := ""
		pages := 0
		for {
			p, e := svc.ClientSessionPage(alice.Id, cursor, 2)
			if e != nil || p == nil || p.ClientID != uint64(alice.Id) || p.Total != 5 {
				t.Fatal("strict walk page invalid")
			}
			for _, item := range p.Items {
				if seen[item.ID] {
					t.Fatal("duplicate session across strict pages")
				}
				seen[item.ID] = true
			}
			pages++
			if p.NextCursor == "" {
				break
			}
			cursor = p.NextCursor
			if pages > 10 {
				t.Fatal("strict walk did not terminate")
			}
		}
		if len(seen) != 5 || pages != 3 {
			t.Fatalf("strict walk seen=%d pages=%d", len(seen), pages)
		}

		// Cross-client cursor is rejected.
		bobFirst, ce := svc.ClientSessionPage(bob.Id, "", 1)
		if ce != nil || bobFirst == nil || bobFirst.NextCursor == "" {
			t.Fatal("bob first page missing cursor")
		}
		if _, ce := svc.ClientSessionPage(alice.Id, bobFirst.NextCursor, 1); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatal("cross-client cursor accepted")
		}
		// Tail anchor: delete all bob sessions except the anchor; valid empty page.
		var bobPageIDs []uint64
		bp, ce := svc.ClientSessionPage(bob.Id, "", 10)
		if ce != nil || bp == nil || len(bp.Items) != 2 {
			t.Fatal("bob full page invalid")
		}
		for _, item := range bp.Items {
			parsed, _ := strconv.ParseUint(item.ID, 10, 64)
			bobPageIDs = append(bobPageIDs, parsed)
		}
		// Query limit 1 to obtain a cursor anchored on newest session.
		bobOne, ce := svc.ClientSessionPage(bob.Id, "", 1)
		if ce != nil || bobOne == nil || bobOne.NextCursor == "" || len(bobOne.Items) != 1 {
			t.Fatal("bob limit1 page missing cursor")
		}
		anchorID, _ := strconv.ParseUint(bobOne.Items[0].ID, 10, 64)
		for _, id := range bobPageIDs {
			if id != anchorID {
				crpCloseSessionID(t, pairs, tracker, id)
			}
		}
		bobTail, ce := svc.ClientSessionPage(bob.Id, bobOne.NextCursor, 1)
		if ce != nil || bobTail == nil || bobTail.Total != 1 || len(bobTail.Items) != 0 || bobTail.NextCursor != "" {
			t.Fatal("tail anchor did not return valid empty page")
		}

		// Deleted anchor must be INVALID_CURSOR (not fallback/empty).
		aliceOne, ce := svc.ClientSessionPage(alice.Id, "", 1)
		if ce != nil || aliceOne == nil || aliceOne.NextCursor == "" || len(aliceOne.Items) != 1 {
			t.Fatal("alice limit1 page missing cursor")
		}
		aliceAnchorID, _ := strconv.ParseUint(aliceOne.Items[0].ID, 10, 64)
		crpCloseSessionID(t, pairs, tracker, aliceAnchorID)
		if _, ce := svc.ClientSessionPage(alice.Id, aliceOne.NextCursor, 1); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatal("deleted anchor cursor accepted")
		}

		// Rename without republishing => DB current identity mismatch.
		if err := db.Model(&model.Client{}).Where("id = ?", alice.Id).Update("name", "crp-session-alice-renamed").Error; err != nil {
			t.Fatal(err)
		}
		if _, ce := svc.ClientSessionPage(alice.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("renamed unpublished DB identity not rejected")
		}
		loadAndPublish()
		if page, ce := svc.ClientSessionPage(alice.Id, "", 10); ce != nil || page == nil || page.Total != 4 {
			t.Fatal("renamed published session page invalid")
		}

		// Same-name delete/recreate: new ID cannot see old ID sessions.
		oldID := alice.Id
		if err := db.Delete(&model.Client{}, oldID).Error; err != nil {
			t.Fatal(err)
		}
		recreated := &model.Client{Name: "crp-session-alice-renamed", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(recreated).Error; err != nil {
			t.Fatal(err)
		}
		if _, ce := svc.ClientSessionPage(recreated.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("recreated ID with old authorization snapshot not rejected")
		}
		loadAndPublish()
		newPage, ce := svc.ClientSessionPage(recreated.Id, "", 10)
		if ce != nil || newPage == nil || newPage.Total != 0 || len(newPage.Items) != 0 {
			t.Fatal("recreated ID inherited old stable-id sessions")
		}
		if _, ce := svc.ClientSessionPage(oldID, "", 10); ce == nil || ce.Code != "CLIENT_NOT_FOUND" {
			t.Fatal("deleted old client did not return CLIENT_NOT_FOUND")
		}
		pNew := identity.Principal{ClientID: uint64(recreated.Id), Name: recreated.Name}
		open(tracker, uint64(recreated.Id), recreated.Name, "192.0.2.40:50000", &pNew, "")
		newPage, ce = svc.ClientSessionPage(recreated.Id, "", 10)
		if ce != nil || newPage == nil || newPage.Total != 1 || len(newPage.Items) != 1 || newPage.Items[0].ClientID != uint64(recreated.Id) {
			t.Fatal("recreated ID session page invalid")
		}

		// No Principal same-name activity vetoes via ambiguity, without affecting bob.
		unmanaged := open(tracker, 0, recreated.Name, "192.0.2.50:50000", nil, "")
		if _, ce := svc.ClientSessionPage(recreated.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unmanaged same-name ambiguity not rejected")
		}
		if bobStill, ce := svc.ClientSessionPage(bob.Id, "", 10); ce != nil || bobStill == nil || bobStill.ClientID != uint64(bob.Id) {
			t.Fatal("unmanaged same-name activity leaked to unrelated bob")
		}
		unmanaged.close()
		if pageAfter, ce := svc.ClientSessionPage(recreated.Id, "", 10); ce != nil || pageAfter == nil || pageAfter.Total != 1 {
			t.Fatal("cleared unmanaged ambiguity did not recover")
		}

		// Unpublished client row.
		ghost := &model.Client{Name: "crp-session-ghost", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(ghost).Error; err != nil {
			t.Fatal(err)
		}
		if _, ce := svc.ClientSessionPage(ghost.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unpublished client session page not rejected")
		}

		// Cursor from before core restart must be INVALID_CURSOR even if new
		// tracker session IDs restart from 1; stopped core is DEPENDENCY_UNAVAILABLE.
		open(tracker, uint64(recreated.Id), recreated.Name, "192.0.2.41:50000", &pNew, "")
		oldPage, ce := svc.ClientSessionPage(recreated.Id, "", 1)
		if ce != nil || oldPage == nil || oldPage.NextCursor == "" {
			t.Fatal("old tracker cursor missing")
		}
		oldCursor := oldPage.NextCursor
		if err := server.Stop(); err != nil {
			t.Fatal("stop core failed")
		}
		if _, ce := svc.ClientSessionPage(recreated.Id, oldCursor, 1); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core cursor request not DEPENDENCY_UNAVAILABLE")
		}
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("restart core failed")
		}
		loadAndPublish()
		newTracker := server.GetInstance().SessionTracker()
		open(newTracker, uint64(recreated.Id), recreated.Name, "192.0.2.60:50000", &pNew, "")
		open(newTracker, uint64(recreated.Id), recreated.Name, "192.0.2.61:50000", &pNew, "")
		if _, ce := svc.ClientSessionPage(recreated.Id, oldCursor, 1); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatal("old tracker cursor accepted after core restart")
		}
		restarted, ce := svc.ClientSessionPage(recreated.Id, "", 10)
		if ce != nil || restarted == nil || restarted.Total != 2 || len(restarted.Items) != 2 {
			t.Fatal("restarted tracker session page invalid")
		}
	})
}

func TestClientSessionPageConcurrentCreateDeleteDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		client := &model.Client{Name: "crp-session-conc", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		identities, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal("load identity snapshot failed")
		}
		server := core.NewCore()
		previousCore := corePtr
		corePtr = server
		t.Cleanup(func() {
			corePtr = previousCore
			_ = server.Stop()
		})
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("start minimal core failed")
		}
		tracker := server.GetInstance().SessionTracker()
		svc := &ClientResourceService{}
		p := identity.Principal{ClientID: uint64(client.Id), Name: client.Name}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan string, 8)
		report := func(msg string) {
			select {
			case errCh <- msg:
			default:
			}
		}
		for w := 0; w < 4; w++ {
			w := w
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 25; i++ {
					pair := crpClientSessionOpen(tracker, uint64(client.Id), client.Name, fmt.Sprintf("192.0.2.%d:%d", 100+w, 50000+i), &p, "")
					_ = pair.tracked.Close()
					_ = pair.client.Close()
				}
			}()
		}
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 60; i++ {
					page, ce := svc.ClientSessionPage(client.Id, "", 5)
					if ce != nil {
						report("concurrent page returned error")
						return
					}
					if page.ClientID != uint64(client.Id) || page.Total < 0 || len(page.Items) > 5 {
						report("concurrent page shape invalid")
						return
					}
					for _, item := range page.Items {
						if item.ClientID != uint64(client.Id) {
							report("concurrent page item clientId mismatch")
							return
						}
					}
					if page.NextCursor != "" {
						next, ce := svc.ClientSessionPage(client.Id, page.NextCursor, 5)
						if ce != nil && ce.Code != "INVALID_CURSOR" && ce.Code != "DEPENDENCY_UNAVAILABLE" {
							report("concurrent continuation unexpected error code")
							return
						}
						if ce == nil && next.ClientID != uint64(client.Id) {
							report("concurrent continuation client mismatch")
							return
						}
					}
				}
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
		case <-time.After(20 * time.Second):
			t.Error("concurrent session page test did not finish within bounded wait")
			<-done
			return
		}
		select {
		case msg := <-errCh:
			t.Fatal(msg)
		default:
		}
	})
}

func TestClientSessionPageReadOnlyLegacyStatsDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		client := &model.Client{Name: "crp-session-legacy", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		identities, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal("load identity snapshot failed")
		}
		server := core.NewCore()
		previousCore := corePtr
		corePtr = server
		t.Cleanup(func() {
			corePtr = previousCore
			_ = server.Stop()
		})
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("start minimal core failed")
		}
		tracker := server.GetInstance().SessionTracker()
		p := identity.Principal{ClientID: uint64(client.Id), Name: client.Name}
		pair := crpClientSessionOpen(tracker, uint64(client.Id), client.Name, "192.0.2.70:50000", &p, "")
		t.Cleanup(pair.close)
		exchangeServiceTraffic(t, pair.client, pair.tracked, 7, 3)
		svc := &ClientResourceService{}
		for i := 0; i < 3; i++ {
			page, ce := svc.ClientSessionPage(client.Id, "", 50)
			if ce != nil || page == nil || page.Total != 1 {
				t.Fatal("legacy read page failed")
			}
		}
		first := tracker.GetStats()
		if up, down, rows := crpSessionPageUserStats(*first, client.Name); up != 7 || down != 3 || rows != 2 {
			t.Fatalf("legacy stats changed up=%d down=%d rows=%d", up, down, rows)
		}
		if second := tracker.GetStats(); len(*second) != 0 {
			t.Fatalf("second legacy stats rows=%d, want 0", len(*second))
		}
	})
}

func TestClientSessionPageReadOnlyBatchPendingDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		client := &model.Client{Name: "crp-session-batch", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		identities, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal("load identity snapshot failed")
		}
		server := core.NewCore()
		previousCore := corePtr
		corePtr = server
		t.Cleanup(func() {
			corePtr = previousCore
			_ = server.Stop()
		})
		publishStartSnapshot(&coreStartSnapshot{Identities: crpUint64Identities(identities)})
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("start minimal core failed")
		}
		tracker := server.GetInstance().SessionTracker()
		p := identity.Principal{ClientID: uint64(client.Id), Name: client.Name}
		pair := crpClientSessionOpen(tracker, uint64(client.Id), client.Name, "192.0.2.71:50000", &p, "")
		t.Cleanup(pair.close)
		exchangeServiceTraffic(t, pair.client, pair.tracked, 5, 2)
		batch := tracker.ReadTrafficBatch()
		pendingBefore, ok := tracker.PendingTrafficBatch()
		if !ok || pendingBefore.ID != batch.ID || pendingBefore.Instance != batch.Instance || len(pendingBefore.Users) != len(batch.Users) {
			t.Fatal("batch not pending before session reads")
		}
		svc := &ClientResourceService{}
		for i := 0; i < 3; i++ {
			if page, ce := svc.ClientSessionPage(client.Id, "", 50); ce != nil || page == nil || page.Total != 1 {
				t.Fatal("batch read page failed")
			}
			pending, ok := tracker.PendingTrafficBatch()
			if !ok || pending.ID != batch.ID || pending.Instance != batch.Instance || len(pending.Users) != len(batch.Users) {
				t.Fatal("session reads disturbed pending batch")
			}
		}
		if !tracker.AckTrafficBatch(batch.ID) {
			t.Fatal("ack batch failed")
		}
		if pendingAfter, ok := tracker.PendingTrafficBatch(); ok || pendingAfter.ID != 0 {
			t.Fatal("batch remained pending after ack")
		}
	})
}
