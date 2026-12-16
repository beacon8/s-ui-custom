package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func TestSubscriptionImportEnrichSQLOrderAndPrivacyBothBackends(t *testing.T) {
	importBatchForEachBackend(t, func(t *testing.T) {
		db := importBatchOpenDB(t)
		// Use a non-default panel secret so GetSecret does not take the
		// default-secret self-heal write path during SQL counting.
		if err := db.Model(&model.Setting{}).Where("key = ?", "secret").Update("value", "import-enrich-sql-secret").Error; err != nil {
			t.Fatal(err)
		}
		aead, err := subscriptionCipher()
		if err != nil {
			t.Fatal(err)
		}
		base, err := SubscriptionLinkBase("panel.example")
		if err != nil {
			t.Fatal(err)
		}
		rec := &importBatchSQLRecorder{}
		oldLogger := db.Logger
		t.Cleanup(func() { db.Logger = oldLogger })
		svc := &ImportService{}

		for _, n := range []int{1, 100, 1000} {
			clients := importBatchSeedClients(t, db, fmt.Sprintf("enrich-%d", n), n)
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			group, members, err := CreateImportSubscriptions(tx, aead, fmt.Sprintf("enrich-batch-%d", n), fmt.Sprintf("Enrich %d", n), clients)
			if err != nil {
				tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
			// Result item order is deliberately reversed relative to member rows;
			// all items must stay in this order after enrichment.
			ordered := importBatchReverseClients(clients)
			newRes := func() *ImportResult {
				res := &ImportResult{
					BatchID: fmt.Sprintf("enrich-batch-%d", n),
					GroupSubscription: ImportGroupSubscription{
						SubscriptionID: group.SubID, Name: "stale-name", Link: "http://stale.invalid/group", Revoked: true,
					},
					Items: make([]ImportItem, 0, len(ordered)),
				}
				for _, client := range ordered {
					m := members[client.Id]
					res.Items = append(res.Items, ImportItem{
						ClientID: client.Id, SubscriptionID: m.SubID,
						SubscriptionLink: "http://stale.invalid/item", SubscriptionRevoked: true,
					})
				}
				return res
			}
			chunks := (n + subscriptionBatchChunk - 1) / subscriptionBatchChunk

			// includeLinks=false: clear stale links, refresh name/revoked, never
			// read short_code/token_enc columns or key settings.
			res := newRes()
			db.Logger = rec
			rec.reset()
			svc.EnrichImportResult(db, res, "panel.example", false)
			statements := rec.all()
			db.Logger = oldLogger
			total, selects, inserts, settingsSQL := importBatchSQLCounts(statements)
			t.Logf("backend=%s n=%d enrich_no_links_sql_total=%d selects=%d inserts=%d settings=%d chunks=%d", db.Dialector.Name(), n, total, selects, inserts, settingsSQL, chunks)
			if res.GroupSubscription.Name != group.Name || res.GroupSubscription.Revoked {
				t.Fatalf("n=%d group metadata not refreshed: %+v", n, res.GroupSubscription)
			}
			if res.GroupSubscription.Link != "" {
				t.Fatalf("n=%d includeLinks=false kept group link %q", n, res.GroupSubscription.Link)
			}
			if len(res.Items) != n {
				t.Fatalf("n=%d items=%d", n, len(res.Items))
			}
			for i, item := range res.Items {
				if item.ClientID != ordered[i].Id || item.SubscriptionID != members[ordered[i].Id].SubID {
					t.Fatalf("n=%d item %d identity order changed: %+v", n, i, item)
				}
				if item.SubscriptionLink != "" || item.SubscriptionRevoked {
					t.Fatalf("n=%d item %d stale link/revoked kept: %+v", n, i, item)
				}
			}
			if total != 1+chunks || selects != 1+chunks || inserts != 0 || settingsSQL != 0 {
				t.Fatalf("n=%d includeLinks=false SQL not bounded: total=%d selects=%d inserts=%d settings=%d want=%d: %v", n, total, selects, inserts, settingsSQL, 1+chunks, statements)
			}
			for _, sqlText := range statements {
				lower := strings.ToLower(sqlText)
				if strings.Contains(lower, "short_code") || strings.Contains(lower, "token_enc") || strings.Contains(lower, "settings") {
					t.Fatalf("n=%d includeLinks=false SQL read secret columns: %s", n, sqlText)
				}
			}

			// includeLinks=true from all-shortcode rows: one fresh link per item in
			// original order + group link, with only one settings read (base).
			res = newRes()
			db.Logger = rec
			rec.reset()
			svc.EnrichImportResult(db, res, "panel.example", true)
			statements = rec.all()
			db.Logger = oldLogger
			total, selects, inserts, settingsSQL = importBatchSQLCounts(statements)
			t.Logf("backend=%s n=%d enrich_links_sql_total=%d selects=%d inserts=%d settings=%d chunks=%d", db.Dialector.Name(), n, total, selects, inserts, settingsSQL, chunks)
			wantGroupLink, err := GroupSubscriptionLink(base, group)
			if err != nil || wantGroupLink == "" {
				t.Fatalf("n=%d expected group link: %q %v", n, wantGroupLink, err)
			}
			if res.GroupSubscription.Link != wantGroupLink || res.GroupSubscription.Link == "http://stale.invalid/group" ||
				res.GroupSubscription.Name != group.Name || res.GroupSubscription.Revoked {
				t.Fatalf("n=%d group enrich mismatch: %+v want link %q", n, res.GroupSubscription, wantGroupLink)
			}
			for i, item := range res.Items {
				client := ordered[i]
				m := members[client.Id]
				wantLink, err := MemberSubscriptionLink(base, m)
				if err != nil || wantLink == "" {
					t.Fatalf("n=%d member %d expected link: %q %v", n, i, wantLink, err)
				}
				if item.ClientID != client.Id || item.SubscriptionID != m.SubID || item.SubscriptionLink != wantLink || item.SubscriptionRevoked {
					t.Fatalf("n=%d item %d enrich mismatch: %+v want link %q", n, i, item, wantLink)
				}
			}
			if total != 2+chunks || selects != 2+chunks || inserts != 0 || settingsSQL != 1 {
				t.Fatalf("n=%d includeLinks=true SQL not bounded: total=%d selects=%d inserts=%d settings=%d want=%d: %v", n, total, selects, inserts, settingsSQL, 2+chunks, statements)
			}

			// Legacy rows with no short code must use subid+token links after one
			// shared cipher lookup, not one secret query per member.
			if n == 100 {
				if err := db.Model(&model.SubscriptionGroup{}).Where("id = ?", group.Id).Update("short_code", "").Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&model.SubscriptionMember{}).Where("group_id = ?", group.Id).Update("short_code", "").Error; err != nil {
					t.Fatal(err)
				}
				group.ShortCode = ""
				for _, client := range clients {
					members[client.Id].ShortCode = ""
				}
				res = newRes()
				db.Logger = rec
				rec.reset()
				svc.EnrichImportResult(db, res, "panel.example", true)
				statements = rec.all()
				db.Logger = oldLogger
				total, selects, inserts, settingsSQL = importBatchSQLCounts(statements)
				t.Logf("backend=%s n=%d enrich_legacy_token_sql_total=%d selects=%d inserts=%d settings=%d", db.Dialector.Name(), n, total, selects, inserts, settingsSQL)
				if total != 3+chunks || inserts != 0 || settingsSQL != 2 {
					t.Fatalf("legacy token SQL not bounded: total=%d selects=%d inserts=%d settings=%d want_total=%d settings=2: %v", total, selects, inserts, settingsSQL, 3+chunks, statements)
				}
				legacyGroup, err := GroupSubscriptionLink(base, group)
				if err != nil || !strings.Contains(legacyGroup, "?token=") || res.GroupSubscription.Link != legacyGroup {
					t.Fatalf("legacy group link mismatch: got=%q want=%q err=%v", res.GroupSubscription.Link, legacyGroup, err)
				}
				groupToken, _ := DecryptSubscriptionToken(group.TokenEnc)
				if groupToken == "" || !strings.Contains(res.GroupSubscription.Link, groupToken) {
					t.Fatalf("legacy group link missing token")
				}
				for i, item := range res.Items {
					client := ordered[i]
					m := members[client.Id]
					wantLink, err := MemberSubscriptionLink(base, m)
					if err != nil || !strings.Contains(wantLink, "?token=") || item.SubscriptionLink != wantLink {
						t.Fatalf("legacy item %d mismatch: got=%q want=%q err=%v", i, item.SubscriptionLink, wantLink, err)
					}
					token, _ := DecryptSubscriptionToken(m.TokenEnc)
					if token == "" || !strings.Contains(item.SubscriptionLink, token) {
						t.Fatalf("legacy item %d missing token", i)
					}
				}
			}
		}
	})
}

func TestSubscriptionImportEnrichAuthorizationRotationRevocationBothBackends(t *testing.T) {
	importBatchForEachBackend(t, func(t *testing.T) {
		db := importBatchOpenDB(t)
		aead, err := subscriptionCipher()
		if err != nil {
			t.Fatal(err)
		}
		base, err := SubscriptionLinkBase("panel.example")
		if err != nil {
			t.Fatal(err)
		}
		svc := &ImportService{}

		clients := importBatchSeedClients(t, db, "auth", 2)
		clientA, clientB := clients[0], clients[1]
		tx := db.Begin()
		group, members, err := CreateImportSubscriptions(tx, aead, "batch-auth", "Auth Group", clients)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		memberA, memberB := members[clientA.Id], members[clientB.Id]

		// A second batch/group and a same-name non-member must never lend links.
		otherClients := importBatchSeedClients(t, db, "auth-other", 1)
		otherClient := otherClients[0]
		tx = db.Begin()
		otherGroup, otherMembers, err := CreateImportSubscriptions(tx, aead, "batch-other", "Other Group", []*model.Client{otherClient})
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		otherMember := otherMembers[otherClient.Id]
		sameName := &model.Client{Name: clientA.Name, Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(sameName).Error; err != nil {
			t.Fatal(err)
		}

		// Rename group and rotate both identities: stale stored links must be
		// replaced with current links, not returned as-is.
		if err := RenameSubscriptionGroup(group.Id, "Auth Group Renamed"); err != nil {
			t.Fatal(err)
		}
		if _, err := RotateGroupSubscriptionToken(group.Id); err != nil {
			t.Fatal(err)
		}
		if _, err := RotateMemberSubscriptionToken(memberA.Id); err != nil {
			t.Fatal(err)
		}
		if err := db.First(group, group.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(memberA, memberA.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(memberB, memberB.Id).Error; err != nil {
			t.Fatal(err)
		}
		oldGroupLink, _ := GroupSubscriptionLink(base, &model.SubscriptionGroup{SubID: group.SubID, ShortCode: "old-code", Name: group.Name})
		oldMemberLink, _ := MemberSubscriptionLink(base, &model.SubscriptionMember{SubID: memberA.SubID, ShortCode: "old-member-code"})
		res := &ImportResult{
			BatchID: "batch-auth",
			GroupSubscription: ImportGroupSubscription{
				SubscriptionID: group.SubID, Name: "stale", Link: oldGroupLink, Revoked: true,
			},
			Items: []ImportItem{
				{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink, SubscriptionRevoked: true},
				{ClientID: clientB.Id, SubscriptionID: memberB.SubID, SubscriptionLink: oldMemberLink, SubscriptionRevoked: true},
				{ClientID: clientA.Id, SubscriptionID: otherMember.SubID, SubscriptionLink: oldMemberLink},
				{ClientID: clientB.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink},
				{ClientID: sameName.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink},
				{ClientID: clientA.Id, SubscriptionID: "", SubscriptionLink: oldMemberLink},
				{ClientID: 0, SubscriptionID: memberB.SubID, SubscriptionLink: oldMemberLink},
				{ClientID: clientB.Id, SubscriptionID: "missing-member-sub", SubscriptionLink: oldMemberLink},
			},
		}
		svc.EnrichImportResult(db, res, "panel.example", true)
		if res.GroupSubscription.Name != "Auth Group Renamed" || res.GroupSubscription.Revoked {
			t.Fatalf("group metadata stale: %+v", res.GroupSubscription)
		}
		wantGroup, _ := GroupSubscriptionLink(base, group)
		if res.GroupSubscription.Link != wantGroup || strings.Contains(res.GroupSubscription.Link, "old-code") {
			t.Fatalf("group rotated link not refreshed: %q want %q", res.GroupSubscription.Link, wantGroup)
		}
		wantA, _ := MemberSubscriptionLink(base, memberA)
		wantB, _ := MemberSubscriptionLink(base, memberB)
		if res.Items[0].SubscriptionLink != wantA || strings.Contains(res.Items[0].SubscriptionLink, "old-member-code") || res.Items[0].SubscriptionRevoked {
			t.Fatalf("valid A item not refreshed: %+v want=%q", res.Items[0], wantA)
		}
		if res.Items[1].SubscriptionLink != wantB || res.Items[1].SubscriptionRevoked {
			t.Fatalf("valid B item not refreshed: %+v want=%q", res.Items[1], wantB)
		}
		for _, idx := range []int{2, 3, 4, 5, 6, 7} {
			if res.Items[idx].SubscriptionLink != "" || res.Items[idx].SubscriptionRevoked {
				t.Fatalf("forged/cross/wrong item %d leaked link/state: %+v", idx, res.Items[idx])
			}
		}

		// includeLinks=false must also clear stored stale links and never query secret columns.
		res.Items[0].SubscriptionLink = oldMemberLink
		res.GroupSubscription.Link = oldGroupLink
		svc.EnrichImportResult(db, res, "panel.example", false)
		if res.GroupSubscription.Link != "" || res.Items[0].SubscriptionLink != "" || res.Items[1].SubscriptionLink != "" {
			t.Fatalf("includeLinks=false left stale links: group=%q item0=%q item1=%q", res.GroupSubscription.Link, res.Items[0].SubscriptionLink, res.Items[1].SubscriptionLink)
		}
		if res.Items[0].SubscriptionRevoked || res.Items[1].SubscriptionRevoked {
			t.Fatalf("includeLinks=false kept stale revoked flags: %+v", res.Items)
		}

		// Wrong batch id, empty identity and missing group clear every link and derived status.
		for _, bad := range []*ImportResult{
			{BatchID: "wrong-batch", GroupSubscription: ImportGroupSubscription{SubscriptionID: group.SubID, Name: "stale", Link: oldGroupLink, Revoked: true},
				Items: []ImportItem{{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink, SubscriptionRevoked: true}}},
			{BatchID: "batch-auth", GroupSubscription: ImportGroupSubscription{SubscriptionID: "", Name: "stale", Link: oldGroupLink, Revoked: true},
				Items: []ImportItem{{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink, SubscriptionRevoked: true}}},
			{BatchID: "", GroupSubscription: ImportGroupSubscription{SubscriptionID: group.SubID, Name: "stale", Link: oldGroupLink, Revoked: true},
				Items: []ImportItem{{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink, SubscriptionRevoked: true}}},
			{BatchID: "batch-auth", GroupSubscription: ImportGroupSubscription{SubscriptionID: "missing-group-sub", Name: "stale", Link: oldGroupLink, Revoked: true},
				Items: []ImportItem{{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink, SubscriptionRevoked: true}}},
		} {
			svc.EnrichImportResult(db, bad, "panel.example", true)
			if bad.GroupSubscription.Name != "" || bad.GroupSubscription.Revoked || bad.GroupSubscription.Link != "" || bad.Items[0].SubscriptionLink != "" || bad.Items[0].SubscriptionRevoked {
				t.Fatalf("bad identity did not fail closed: %+v", bad)
			}
		}
		svc.EnrichImportResult(db, nil, "panel.example", true) // must not panic

		// Empty group still enriches the group itself, but no member can borrow a link.
		emptyGroup := &model.SubscriptionGroup{SubID: "empty-group-sub", ShortCode: "empty-group-code", Name: "Empty", BatchId: "batch-empty"}
		if err := db.Create(emptyGroup).Error; err != nil {
			t.Fatal(err)
		}
		emptyRes := &ImportResult{
			BatchID:           "batch-empty",
			GroupSubscription: ImportGroupSubscription{SubscriptionID: emptyGroup.SubID, Link: oldGroupLink, Name: "stale", Revoked: true},
			Items:             []ImportItem{{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink, SubscriptionRevoked: true}},
		}
		svc.EnrichImportResult(db, emptyRes, "panel.example", true)
		wantEmpty, _ := GroupSubscriptionLink(base, emptyGroup)
		if emptyRes.GroupSubscription.Name != "Empty" || emptyRes.GroupSubscription.Revoked || emptyRes.GroupSubscription.Link != wantEmpty ||
			emptyRes.Items[0].SubscriptionLink != "" || emptyRes.Items[0].SubscriptionRevoked {
			t.Fatalf("empty group mismatch: %+v want=%q", emptyRes, wantEmpty)
		}
		_ = otherGroup

		// Member revocation blanks only that member; group link and sibling stay.
		if err := SetMemberSubscriptionRevoked(memberA.Id, true); err != nil {
			t.Fatal(err)
		}
		revokedRes := &ImportResult{BatchID: "batch-auth", GroupSubscription: ImportGroupSubscription{SubscriptionID: group.SubID, Link: oldGroupLink, Revoked: true},
			Items: []ImportItem{
				{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink},
				{ClientID: clientB.Id, SubscriptionID: memberB.SubID, SubscriptionLink: oldMemberLink},
			}}
		svc.EnrichImportResult(db, revokedRes, "panel.example", true)
		if revokedRes.GroupSubscription.Link != wantGroup || revokedRes.GroupSubscription.Revoked {
			t.Fatalf("member revoke affected group: %+v", revokedRes.GroupSubscription)
		}
		if revokedRes.Items[0].SubscriptionLink != "" || !revokedRes.Items[0].SubscriptionRevoked {
			t.Fatalf("revoked member leaked link: %+v", revokedRes.Items[0])
		}
		if revokedRes.Items[1].SubscriptionLink != wantB || revokedRes.Items[1].SubscriptionRevoked {
			t.Fatalf("sibling member affected: %+v", revokedRes.Items[1])
		}
		if err := SetMemberSubscriptionRevoked(memberA.Id, false); err != nil {
			t.Fatal(err)
		}

		// Group revocation blanks group link, but independent personal links stay available.
		if err := SetGroupSubscriptionRevoked(group.Id, true); err != nil {
			t.Fatal(err)
		}
		groupRevoked := &ImportResult{BatchID: "batch-auth", GroupSubscription: ImportGroupSubscription{SubscriptionID: group.SubID, Link: oldGroupLink},
			Items: []ImportItem{
				{ClientID: clientA.Id, SubscriptionID: memberA.SubID, SubscriptionLink: oldMemberLink},
				{ClientID: clientB.Id, SubscriptionID: memberB.SubID, SubscriptionLink: oldMemberLink},
			}}
		svc.EnrichImportResult(db, groupRevoked, "panel.example", true)
		if groupRevoked.GroupSubscription.Link != "" || !groupRevoked.GroupSubscription.Revoked {
			t.Fatalf("revoked group link leaked: %+v", groupRevoked.GroupSubscription)
		}
		if groupRevoked.Items[0].SubscriptionLink != wantA || groupRevoked.Items[1].SubscriptionLink != wantB {
			t.Fatalf("group revocation hid independent personal links: %+v", groupRevoked.Items)
		}
		if err := SetGroupSubscriptionRevoked(group.Id, false); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSubscriptionImportEnrichReadErrorFailClosedBothBackends(t *testing.T) {
	importBatchForEachBackend(t, func(t *testing.T) {
		db := importBatchOpenDB(t)
		aead, err := subscriptionCipher()
		if err != nil {
			t.Fatal(err)
		}
		clients := importBatchSeedClients(t, db, "readerr", 2)
		tx := db.Begin()
		group, members, err := CreateImportSubscriptions(tx, aead, "batch-readerr", "Read Error", clients)
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		base, _ := SubscriptionLinkBase("panel.example")
		wantGroup, _ := GroupSubscriptionLink(base, group)
		oldMember, _ := MemberSubscriptionLink(base, members[clients[0].Id])
		newRes := func() *ImportResult {
			return &ImportResult{
				BatchID:           "batch-readerr",
				GroupSubscription: ImportGroupSubscription{SubscriptionID: group.SubID, Name: "stale", Link: "http://stale.invalid/g", Revoked: true},
				Items: []ImportItem{
					{ClientID: clients[0].Id, SubscriptionID: members[clients[0].Id].SubID, SubscriptionLink: oldMember, SubscriptionRevoked: true},
					{ClientID: clients[1].Id, SubscriptionID: members[clients[1].Id].SubID, SubscriptionLink: "http://stale.invalid/i"},
				},
			}
		}
		svc := &ImportService{}

		// Group query failure: every link and derived metadata clears.
		if err := db.Exec("ALTER TABLE subscription_groups RENAME TO subscription_groups_hidden").Error; err != nil {
			t.Fatal(err)
		}
		res := newRes()
		svc.EnrichImportResult(db, res, "panel.example", true)
		if res.GroupSubscription.Link != "" || res.GroupSubscription.Name != "" || res.GroupSubscription.Revoked ||
			res.Items[0].SubscriptionLink != "" || res.Items[0].SubscriptionRevoked || res.Items[1].SubscriptionLink != "" {
			t.Fatalf("group read error leaked stale state: %+v", res)
		}
		if err := db.Exec("ALTER TABLE subscription_groups_hidden RENAME TO subscription_groups").Error; err != nil {
			t.Fatal(err)
		}

		// Member query failure: group link is freshly derived, but member links
		// from storage are cleared, never returned stale.
		if err := db.Exec("ALTER TABLE subscription_members RENAME TO subscription_members_hidden").Error; err != nil {
			t.Fatal(err)
		}
		res = newRes()
		svc.EnrichImportResult(db, res, "panel.example", true)
		if res.GroupSubscription.Name != group.Name || res.GroupSubscription.Revoked || res.GroupSubscription.Link != wantGroup {
			t.Fatalf("member read error group state wrong: %+v want=%q", res.GroupSubscription, wantGroup)
		}
		for i, item := range res.Items {
			if item.SubscriptionLink != "" || item.SubscriptionRevoked {
				t.Fatalf("member read error leaked stale item %d: %+v", i, item)
			}
		}
		if res.Items[0].SubscriptionLink == oldMember {
			t.Fatal("member read error returned stored link")
		}
		if err := db.Exec("ALTER TABLE subscription_members_hidden RENAME TO subscription_members").Error; err != nil {
			t.Fatal(err)
		}

		// All queries failing (closed SQL handle) also fail closed.
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatal(err)
		}
		res = newRes()
		svc.EnrichImportResult(db, res, "panel.example", true)
		if res.GroupSubscription.Link != "" || res.GroupSubscription.Name != "" || res.GroupSubscription.Revoked ||
			res.Items[0].SubscriptionLink != "" || res.Items[0].SubscriptionRevoked {
			t.Fatalf("closed DB leaked stale state: %+v", res)
		}
	})
}
