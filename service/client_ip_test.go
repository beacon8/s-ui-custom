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

func TestClientIPPageStablePrefixesPaginationIdentityAndReleaseDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		alice := &model.Client{Name: "crp-ip-alice", Enable: true, IPLimit: 7, Config: json.RawMessage(`{}`)}
		bob := &model.Client{Name: "crp-ip-bob", Enable: true, IPLimit: 0, Config: json.RawMessage(`{}`)}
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
		open := func(tr *core.SessionTracker, targetID uint64, user, addr string, p *identity.Principal) crpClientSessionPair {
			pair := crpClientSessionOpen(tr, targetID, user, addr, p, "")
			pairs = append(pairs, pair)
			return pair
		}
		pAlice := identity.Principal{ClientID: uint64(alice.Id), Name: alice.Name}
		pBob := identity.Principal{ClientID: uint64(bob.Id), Name: bob.Name}
		open(tracker, uint64(alice.Id), alice.Name, "192.0.2.10:50000", &pAlice)
		open(tracker, uint64(alice.Id), alice.Name, "192.0.2.10:50001", &pAlice)
		open(tracker, uint64(alice.Id), alice.Name, "192.0.2.11:50000", &pAlice)
		ip6 := open(tracker, uint64(alice.Id), alice.Name, "[2001:db8:1:2::1]:50000", &pAlice)
		open(tracker, uint64(bob.Id), bob.Name, "192.0.2.20:50000", &pBob)
		open(tracker, uint64(bob.Id), bob.Name, "192.0.2.21:50000", &pBob)

		page, ce := svc.ClientIPPage(alice.Id, "", 0)
		if ce != nil || page == nil || page.ClientID != uint64(alice.Id) || page.Count != 3 || page.Limit != 7 || len(page.IPs) != 3 || page.NextCursor != "" || page.SampledAt <= 0 {
			t.Fatalf("initial IP page shape ceNil=%v clientMatch=%v count=%d limit=%d ips=%d nextEmpty=%v", ce == nil, page != nil && page.ClientID == uint64(alice.Id), ipPageCount(page), ipPageLimit(page), len(ipPageIPs(page)), page != nil && page.NextCursor == "")
		}
		if page.IPs[0].IP != "2001:db8:1:2::/64" || page.IPs[1].IP != "192.0.2.11/32" || page.IPs[2].IP != "192.0.2.10/32" || page.IPs[2].Sessions != 2 {
			t.Fatalf("IP prefixes/order/sessions wrong: %s/%d %s/%d %s/%d", page.IPs[0].IP, page.IPs[0].Sessions, page.IPs[1].IP, page.IPs[1].Sessions, page.IPs[2].IP, page.IPs[2].Sessions)
		}
		for _, entry := range page.IPs {
			if entry.Since <= 0 || entry.Since > page.SampledAt/1000+5 {
				t.Fatal("IP since not unix seconds")
			}
		}
		raw, _ := json.Marshal(page)
		for _, forbidden := range []string{`"user"`, `"username"`, `"config"`, `"uuid"`, `"token"`, `"sessionRef"`} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatal("IP page leaked forbidden key")
			}
		}
		if _, ce := svc.ClientIPPage(alice.Id, "", 101); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatal("limit 101 not rejected")
		}
		if _, ce := svc.ClientIPPage(alice.Id, "", -1); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatal("limit -1 not rejected")
		}
		// limit is page size; response limit remains the customer IP limit.
		one, ce := svc.ClientIPPage(alice.Id, "", 1)
		if ce != nil || one == nil || len(one.IPs) != 1 || one.Limit != 7 || one.Count != 3 || one.NextCursor == "" {
			t.Fatal("limit=1 page wrong or response limit confused with page size")
		}
		// Walk all pages with limit=1, no duplicate/lost prefixes.
		seen := map[string]bool{}
		cursor := ""
		for {
			p, e := svc.ClientIPPage(alice.Id, cursor, 1)
			if e != nil || p == nil || p.ClientID != uint64(alice.Id) || p.Count != 3 || p.Limit != 7 {
				t.Fatal("IP cursor walk page invalid")
			}
			for _, entry := range p.IPs {
				if seen[entry.IP] {
					t.Fatal("duplicate IP across pages")
				}
				seen[entry.IP] = true
			}
			if p.NextCursor == "" {
				break
			}
			cursor = p.NextCursor
		}
		if len(seen) != 3 {
			t.Fatalf("IP walk seen=%d want 3", len(seen))
		}
		for _, bad := range []string{"not-a-cursor", strings.Repeat("A", 600), "e30", "eyJ2IjoxfQ"} {
			if _, ce := svc.ClientIPPage(alice.Id, bad, 10); ce == nil || ce.Code != "INVALID_CURSOR" {
				t.Fatal("malformed IP cursor accepted")
			}
		}
		bobPage, ce := svc.ClientIPPage(bob.Id, "", 1)
		if ce != nil || bobPage == nil || bobPage.Limit != 0 || bobPage.Count != 2 || bobPage.NextCursor == "" {
			t.Fatal("bob IP page invalid")
		}
		if _, ce := svc.ClientIPPage(alice.Id, bobPage.NextCursor, 1); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatal("cross-client IP cursor accepted")
		}

		// Rename requires republished authorization; same ID keeps its IPs.
		if err := db.Model(&model.Client{}).Where("id = ?", alice.Id).Update("name", "crp-ip-alice-renamed").Error; err != nil {
			t.Fatal("rename DB identity failed")
		}
		if _, ce := svc.ClientIPPage(alice.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("renamed unpublished IP read not rejected")
		}
		loadAndPublish()
		if renamed, ce := svc.ClientIPPage(alice.Id, "", 10); ce != nil || renamed == nil || renamed.Count != 3 || renamed.Limit != 7 {
			t.Fatal("renamed published IP page wrong")
		}

		// Same-name delete/recreate: new ID cannot see old ID IPs.
		oldID := alice.Id
		if err := db.Delete(&model.Client{}, oldID).Error; err != nil {
			t.Fatal("delete old client failed")
		}
		recreated := &model.Client{Name: "crp-ip-alice-renamed", Enable: true, IPLimit: 5, Config: json.RawMessage(`{}`)}
		if err := db.Create(recreated).Error; err != nil {
			t.Fatal("create recreated client failed")
		}
		if _, ce := svc.ClientIPPage(recreated.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("recreated unpublished ID not rejected")
		}
		loadAndPublish()
		newEmpty, ce := svc.ClientIPPage(recreated.Id, "", 10)
		if ce != nil || newEmpty == nil || newEmpty.Count != 0 || newEmpty.IPs == nil || len(newEmpty.IPs) != 0 || newEmpty.Limit != 5 || newEmpty.NextCursor != "" {
			t.Fatal("recreated ID inherited old IP entries or wrong empty page")
		}
		rawEmpty, _ := json.Marshal(newEmpty)
		if !strings.Contains(string(rawEmpty), `"ips":[]`) {
			t.Fatal("empty IP response not JSON array")
		}
		if _, ce := svc.ClientIPPage(oldID, "", 10); ce == nil || ce.Code != "CLIENT_NOT_FOUND" {
			t.Fatal("deleted old client not CLIENT_NOT_FOUND")
		}
		pNew := identity.Principal{ClientID: uint64(recreated.Id), Name: recreated.Name}
		open(tracker, uint64(recreated.Id), recreated.Name, "198.51.100.44:50000", &pNew)
		newPage, ce := svc.ClientIPPage(recreated.Id, "", 10)
		if ce != nil || newPage == nil || newPage.Count != 1 || len(newPage.IPs) != 1 || newPage.IPs[0].IP != "198.51.100.44/32" {
			t.Fatal("recreated ID IP page wrong")
		}

		// Unmanaged same-name ambiguity rejects only the matching target.
		unmanaged := open(tracker, 0, recreated.Name, "198.51.100.45:50000", nil)
		if _, ce := svc.ClientIPPage(recreated.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unmanaged same-name IP ambiguity not rejected")
		}
		if bobStill, ce := svc.ClientIPPage(bob.Id, "", 10); ce != nil || bobStill == nil || bobStill.Count != 2 {
			t.Fatal("bob IP page affected by alice ambiguity")
		}
		unmanaged.close()
		if pageAfter, ce := svc.ClientIPPage(recreated.Id, "", 10); ce != nil || pageAfter == nil || pageAfter.Count != 1 {
			t.Fatal("cleared unmanaged ambiguity did not recover")
		}

		// Unpublished row and stopped core are unavailable, not empty success.
		ghost := &model.Client{Name: "crp-ip-ghost", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(ghost).Error; err != nil {
			t.Fatal("create ghost client failed")
		}
		if _, ce := svc.ClientIPPage(ghost.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("unpublished ghost IP page not rejected")
		}
		// Offline release removes prefixes and invalidates old cursor anchor.
		cursorPage, ce := svc.ClientIPPage(bob.Id, "", 1)
		if ce != nil || cursorPage == nil || cursorPage.NextCursor == "" {
			t.Fatal("bob cursor fixture missing")
		}
		bobCursor := cursorPage.NextCursor
		if err := server.Stop(); err != nil {
			t.Fatal("stop core failed")
		}
		if _, ce := svc.ClientIPPage(bob.Id, "", 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core IP page not rejected")
		}
		if _, ce := svc.ClientIPPage(bob.Id, bobCursor, 10); ce == nil || ce.Code != "DEPENDENCY_UNAVAILABLE" {
			t.Fatal("stopped core cursor IP page not rejected")
		}
		if err := server.Start([]byte(crpMinimalCoreConfig())); err != nil {
			t.Fatal("restart core failed")
		}
		loadAndPublish()
		newTracker := server.GetInstance().SessionTracker()
		openNew := open(newTracker, uint64(recreated.Id), recreated.Name, "198.51.100.44:50001", &pNew)
		if _, ce := svc.ClientIPPage(bob.Id, bobCursor, 10); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatal("old tracker IP cursor accepted after restart")
		}
		// Close the recreated sessions on new tracker; IP goes empty and stale cursor invalid.
		afterRestart, ce := svc.ClientIPPage(recreated.Id, "", 1)
		if ce != nil || afterRestart == nil || afterRestart.Count != 1 || afterRestart.NextCursor != "" {
			t.Fatal("restarted IP page wrong")
		}
		_ = openNew
		for i := range pairs {
			if pairs[i].tracker == newTracker && !pairs[i].closed {
				pairs[i].close()
			}
		}
		ended, ce := svc.ClientIPPage(recreated.Id, "", 10)
		if ce != nil || ended == nil || ended.Count != 0 || len(ended.IPs) != 0 {
			t.Fatalf("offline IP page not empty count=%d ips=%d", ipPageCount(ended), len(ipPageIPs(ended)))
		}
		_ = ip6
	})
}

func ipPageCount(page *ClientIPPageResponse) int {
	if page == nil {
		return -1
	}
	return page.Count
}
func ipPageLimit(page *ClientIPPageResponse) int {
	if page == nil {
		return -1
	}
	return page.Limit
}
func ipPageIPs(page *ClientIPPageResponse) []ClientIPItem {
	if page == nil {
		return nil
	}
	return page.IPs
}

func TestClientIPPageReadOnlyAccountingDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		client := &model.Client{Name: "crp-ip-account", Enable: true, Config: json.RawMessage(`{}`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatal("create accounting fixture failed")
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
			if page, ce := svc.ClientIPPage(client.Id, "", 50); ce != nil || page == nil || page.Count != 1 {
				t.Fatal("IP read during legacy accounting failed")
			}
		}
		first := tracker.GetStats()
		if up, down, rows := crpSessionPageUserStats(*first, client.Name); up != 7 || down != 3 || rows != 2 {
			t.Fatalf("legacy stats changed up=%d down=%d rows=%d", up, down, rows)
		}
		if second := tracker.GetStats(); len(*second) != 0 {
			t.Fatal("second legacy stats cycle not empty")
		}
		// Batch pending must stay untouched by IP page reads.
		pair2 := crpClientSessionOpen(tracker, uint64(client.Id), client.Name, "192.0.2.71:50000", &p, "")
		t.Cleanup(pair2.close)
		exchangeServiceTraffic(t, pair2.client, pair2.tracked, 5, 2)
		batch := tracker.ReadTrafficBatch()
		pendingBefore, ok := tracker.PendingTrafficBatch()
		if !ok || pendingBefore.ID != batch.ID {
			t.Fatal("batch not pending")
		}
		for i := 0; i < 3; i++ {
			if page, ce := svc.ClientIPPage(client.Id, "", 50); ce != nil || page == nil || page.Count != 2 {
				t.Fatal("IP read during batch accounting failed")
			}
			pending, ok := tracker.PendingTrafficBatch()
			if !ok || pending.ID != batch.ID || pending.Instance != batch.Instance || len(pending.Users) != len(batch.Users) {
				t.Fatal("IP reads disturbed pending batch")
			}
		}
		if !tracker.AckTrafficBatch(batch.ID) {
			t.Fatal("ack batch failed")
		}
	})
}

func TestClientIPPageConcurrentCreateCloseDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		client := &model.Client{Name: "crp-ip-conc", Enable: true, IPLimit: 0, Config: json.RawMessage(`{}`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatal("create concurrent IP fixture failed")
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
					pair := crpClientSessionOpen(tracker, uint64(client.Id), client.Name, fmt.Sprintf("198.51.100.%d:%d", 100+w*25+i, 50000+i), &p, "")
					pair.close()
				}
			}()
		}
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 60; i++ {
					page, ce := svc.ClientIPPage(client.Id, "", 5)
					if ce != nil {
						report("concurrent IP page returned error")
						return
					}
					if page.ClientID != uint64(client.Id) || page.Count < 0 || len(page.IPs) > 5 || page.Limit != 0 {
						report("concurrent IP page shape invalid")
						return
					}
					seen := map[string]bool{}
					for _, entry := range page.IPs {
						if seen[entry.IP] || entry.Sessions <= 0 || entry.Since <= 0 {
							report("concurrent IP page entry invalid")
							return
						}
						seen[entry.IP] = true
					}
					if page.NextCursor != "" {
						if _, ce := svc.ClientIPPage(client.Id, page.NextCursor, 5); ce != nil && ce.Code != "INVALID_CURSOR" && ce.Code != "DEPENDENCY_UNAVAILABLE" {
							report("concurrent IP continuation unexpected code")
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
			t.Error("concurrent IP page test did not finish within bounded wait")
			<-done
			return
		}
		select {
		case msg := <-errCh:
			t.Fatal(msg)
		default:
		}
		ended, ce := svc.ClientIPPage(client.Id, "", 10)
		if ce != nil || ended == nil || ended.Count != 0 || len(ended.IPs) != 0 {
			t.Fatalf("concurrent release left IP residue count=%d ips=%d", ipPageCount(ended), len(ipPageIPs(ended)))
		}
		strict := tracker.ClientIPsStrict(uint64(client.Id), 10, "", "", 0, client.Name)
		if strict.Count != 0 || len(strict.Entries) != 0 {
			t.Fatalf("concurrent release strict residue count=%d entries=%d", strict.Count, len(strict.Entries))
		}
	})
}
