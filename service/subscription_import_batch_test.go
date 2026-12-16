package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type importBatchSQLRecorder struct {
	mu   sync.Mutex
	stmt []string
}

func (r *importBatchSQLRecorder) LogMode(gormlogger.LogLevel) gormlogger.Interface { return r }
func (r *importBatchSQLRecorder) Info(context.Context, string, ...interface{})     {}
func (r *importBatchSQLRecorder) Warn(context.Context, string, ...interface{})     {}
func (r *importBatchSQLRecorder) Error(context.Context, string, ...interface{})    {}
func (r *importBatchSQLRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	sql = strings.TrimSpace(sql)
	upper := strings.ToUpper(sql)
	if upper == "" || strings.HasPrefix(upper, "BEGIN") || strings.HasPrefix(upper, "COMMIT") || strings.HasPrefix(upper, "ROLLBACK") || strings.HasPrefix(upper, "SAVEPOINT") || strings.HasPrefix(upper, "RELEASE") {
		return
	}
	r.mu.Lock()
	r.stmt = append(r.stmt, sql)
	r.mu.Unlock()
}
func (r *importBatchSQLRecorder) reset() {
	r.mu.Lock()
	r.stmt = nil
	r.mu.Unlock()
}
func (r *importBatchSQLRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.stmt...)
}

func importBatchForEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	// Reuse the shared dual-DB harness. Keep every example on its own temp
	// SQLite folder and point the env-file override at a non-existent file so
	// no example can read an operator's database configuration.
	forEachBackend(t, func(t *testing.T) {
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		fn(t)
	})
}

func importBatchOpenDB(t *testing.T) *gorm.DB {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal("InitDB failed")
	}
	db := database.GetDB()
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatal("seed settings failed")
	}
	t.Cleanup(func() {
		if db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	return db
}

func importBatchSeedClients(t *testing.T, db *gorm.DB, prefix string, n int) []*model.Client {
	t.Helper()
	clients := make([]*model.Client, 0, n)
	for i := 0; i < n; i++ {
		clients = append(clients, &model.Client{
			Name: fmt.Sprintf("%s-%04d", prefix, i), Enable: true,
			Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
		})
	}
	if err := db.CreateInBatches(clients, 100).Error; err != nil {
		t.Fatalf("seed clients failed at prefix %s", prefix)
	}
	return clients
}

func importBatchReverseClients(clients []*model.Client) []*model.Client {
	out := make([]*model.Client, len(clients))
	for i := range clients {
		out[i] = clients[len(clients)-1-i]
	}
	return out
}

func importBatchSQLCounts(statements []string) (total, selects, inserts, settings int) {
	for _, sql := range statements {
		upper := strings.ToUpper(strings.TrimSpace(sql))
		total++
		if strings.HasPrefix(upper, "SELECT") {
			selects++
		}
		if strings.HasPrefix(upper, "INSERT") {
			inserts++
		}
		lower := strings.ToLower(sql)
		if strings.Contains(lower, "settings") {
			settings++
		}
	}
	return
}

func TestSubscriptionImportCreateBatchBothBackends(t *testing.T) {
	importBatchForEachBackend(t, func(t *testing.T) {
		db := importBatchOpenDB(t)
		aead, err := subscriptionCipher()
		if err != nil {
			t.Fatal("unexpected test operation error")
		}
		rec := &importBatchSQLRecorder{}
		oldLogger := db.Logger
		t.Cleanup(func() { db.Logger = oldLogger })

		for _, n := range []int{1, 100, 1000} {
			clients := importBatchSeedClients(t, db, fmt.Sprintf("imp-%d", n), n)
			input := importBatchReverseClients(clients)
			batchID := fmt.Sprintf("batch-create-%d", n)
			name := fmt.Sprintf("Group %d", n)
			db.Logger = rec
			tx := db.Begin()
			if tx.Error != nil {
				db.Logger = oldLogger
				t.Fatal("transaction start failed")
			}
			rec.reset()
			group, members, err := CreateImportSubscriptions(tx, aead, batchID, name, input)
			statements := rec.all()
			db.Logger = oldLogger
			if err != nil {
				tx.Rollback()
				t.Fatalf("n=%d CreateImportSubscriptions failed", n)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatalf("n=%d commit failed", n)
			}
			if group == nil || group.BatchId != batchID || group.SubID == "" || len(group.ShortCode) != 22 || group.Id == 0 {
				t.Fatalf("n=%d group fields invalid (nil=%v batchMatch=%v subIDEmpty=%v shortCodeLen=%d idZero=%v)",
					n, group == nil, group != nil && group.BatchId == batchID, group != nil && group.SubID == "",
					func() int {
						if group == nil {
							return 0
						}
						return len(group.ShortCode)
					}(), group == nil || group.Id == 0)
			}
			if len(members) != n {
				t.Fatalf("n=%d members=%d want %d", n, len(members), n)
			}
			chunks := (n + subscriptionBatchChunk - 1) / subscriptionBatchChunk
			total, selects, inserts, _ := importBatchSQLCounts(statements)
			t.Logf("backend=%s n=%d create_sql_total=%d selects=%d inserts=%d chunks=%d", db.Dialector.Name(), n, total, selects, inserts, chunks)
			wantTotal := 2 + 2*chunks
			if total != wantTotal || selects != 1+chunks || inserts != 1+chunks {
				t.Fatalf("n=%d create SQL total=%d selects=%d inserts=%d want total=%d selects=%d inserts=%d", n, total, selects, inserts, wantTotal, 1+chunks, 1+chunks)
			}
			seenSubID := map[string]bool{}
			seenShort := map[string]bool{}
			for _, client := range input {
				member := members[client.Id]
				if member == nil {
					t.Fatalf("n=%d missing mapping for client %d", n, client.Id)
				}
				if member.ClientId != client.Id || member.GroupId != group.Id || member.Id == 0 {
					t.Fatalf("n=%d member mapping mismatch at clientID=%d (clientMatch=%v groupMatch=%v idZero=%v)",
						n, client.Id, member.ClientId == client.Id, member.GroupId == group.Id, member.Id == 0)
				}
				if member.SubID == "" || len(member.SubID) != 32 || seenSubID[member.SubID] {
					t.Fatalf("n=%d bad/duplicate sub id at clientID=%d (empty=%v len=%d duplicate=%v)",
						n, client.Id, member.SubID == "", len(member.SubID), seenSubID[member.SubID])
				}
				seenSubID[member.SubID] = true
				if len(member.ShortCode) != 22 || seenShort[member.ShortCode] {
					t.Fatalf("n=%d bad/duplicate short code at clientID=%d (len=%d duplicate=%v)",
						n, client.Id, len(member.ShortCode), seenShort[member.ShortCode])
				}
				if _, err := base64.RawURLEncoding.DecodeString(member.ShortCode); err != nil {
					t.Fatalf("n=%d short code not base64url at clientID=%d", n, client.Id)
				}
				seenShort[member.ShortCode] = true
				token, err := decryptSubscriptionTokenWith(aead, member.TokenEnc)
				if err != nil || token == "" {
					t.Fatalf("n=%d member token decrypt failed at clientID=%d (err=%v empty=%v)", n, client.Id, err != nil, token == "")
				}
			}
			// Verify persisted rows, including the last chunk, and row order.
			var rows []model.SubscriptionMember
			if err := db.Where("group_id = ?", group.Id).Order("id ASC").Find(&rows).Error; err != nil {
				t.Fatal("persisted member query failed")
			}
			if len(rows) != n {
				t.Fatalf("n=%d persisted members=%d want %d", n, len(rows), n)
			}
			for i, row := range rows {
				if row.ClientId != input[i].Id {
					t.Fatalf("n=%d persisted order at index %d client=%d want %d", n, i, row.ClientId, input[i].Id)
				}
				if row.SubID != members[row.ClientId].SubID || row.ShortCode != members[row.ClientId].ShortCode {
					t.Fatalf("n=%d persisted mapping mismatch at index %d (subIDMatch=%v shortCodeMatch=%v)",
						n, i, row.SubID == members[row.ClientId].SubID, row.ShortCode == members[row.ClientId].ShortCode)
				}
			}
			// Explicitly inspect boundary/last chunks.
			for _, idx := range []int{0, n - 1, subscriptionBatchChunk - 1, subscriptionBatchChunk, 2 * subscriptionBatchChunk} {
				if idx < 0 || idx >= n {
					continue
				}
				client := input[idx]
				row := members[client.Id]
				var persisted model.SubscriptionMember
				if err := db.Where("id = ?", row.Id).First(&persisted).Error; err != nil {
					t.Fatalf("n=%d fetch member idx=%d failed", n, idx)
				}
				if persisted.ClientId != client.Id || persisted.SubID != row.SubID || persisted.ShortCode != row.ShortCode || persisted.GroupId != group.Id {
					t.Fatalf("n=%d boundary idx=%d mismatch (clientMatch=%v subIDMatch=%v shortCodeMatch=%v groupMatch=%v)",
						n, idx, persisted.ClientId == client.Id, persisted.SubID == row.SubID,
						persisted.ShortCode == row.ShortCode, persisted.GroupId == group.Id)
				}
			}
		}
	})
}

func TestSubscriptionImportCreateRollbackOnErrorBothBackends(t *testing.T) {
	importBatchForEachBackend(t, func(t *testing.T) {
		db := importBatchOpenDB(t)
		aead, err := subscriptionCipher()
		if err != nil {
			t.Fatal("unexpected test operation error")
		}
		// Duplicate client id across a chunk boundary: chunk 1 writes, chunk 2
		// fails the unique client_id constraint; the helper must return the
		// error and the caller's rollback must remove the whole batch.
		clients := importBatchSeedClients(t, db, "rb", 401)
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal("transaction start failed")
		}
		cross := append([]*model.Client{}, clients[:401]...)
		cross = append(cross, clients[0]) // chunk 2 duplicate client_id
		group, members, err := CreateImportSubscriptions(tx, aead, "batch-rollback", "Rollback", cross)
		if err == nil || group != nil || members != nil {
			tx.Rollback()
			t.Fatalf("cross-chunk duplicate must fail whole call (errNil=%v groupNil=%v memberCount=%d)", err == nil, group == nil, len(members))
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatal("rollback failed")
		}
		var groupCount, memberCount int64
		db.Model(&model.SubscriptionGroup{}).Where("batch_id = ?", "batch-rollback").Count(&groupCount)
		db.Model(&model.SubscriptionMember{}).Where("client_id IN ?", []uint{clients[0].Id, clients[400].Id}).Count(&memberCount)
		if groupCount != 0 || memberCount != 0 {
			t.Fatalf("rollback left group=%d members=%d", groupCount, memberCount)
		}

		// A second transaction reusing an existing member client id must fail
		// on the unique constraint and roll back only its own group/members.
		first := db.Begin()
		g1, m1, err := CreateImportSubscriptions(first, aead, "batch-first", "First", clients[:2])
		if err != nil {
			first.Rollback()
			t.Fatal("first CreateImportSubscriptions failed")
		}
		if err := first.Commit().Error; err != nil {
			t.Fatal("first commit failed")
		}
		second := db.Begin()
		g2, m2, err := CreateImportSubscriptions(second, aead, "batch-second", "Second", clients[:2])
		if err == nil || g2 != nil || m2 != nil {
			second.Rollback()
			t.Fatalf("duplicate client constraint must fail (errNil=%v groupNil=%v memberCount=%d)", err == nil, g2 == nil, len(m2))
		}
		if err := second.Rollback().Error; err != nil {
			t.Fatal("second rollback failed")
		}
		var groupsAfter, membersAfter int64
		db.Model(&model.SubscriptionGroup{}).Where("batch_id IN ?", []string{"batch-first", "batch-second"}).Count(&groupsAfter)
		db.Model(&model.SubscriptionMember{}).Where("group_id = ?", g1.Id).Count(&membersAfter)
		if groupsAfter != 1 || membersAfter != 2 {
			t.Fatalf("partial batch after rollback: groups=%d members=%d", groupsAfter, membersAfter)
		}
		if len(m1) != 2 {
			t.Fatalf("first members=%d", len(m1))
		}

		// Missing client inside a chunk returns an error and leaves no rows.
		badTx := db.Begin()
		if badTx.Error != nil {
			t.Fatal("transaction start failed")
		}
		bg, bm, err := CreateImportSubscriptions(badTx, aead, "batch-nil-client", "Nil", []*model.Client{nil})
		if err == nil || bg != nil || bm != nil {
			badTx.Rollback()
			t.Fatalf("nil client must fail (errNil=%v groupNil=%v membersNil=%v)", err == nil, bg == nil, bm == nil)
		}
		if err := badTx.Rollback().Error; err != nil {
			t.Fatal("nil-client rollback failed")
		}
		var nilGroups int64
		db.Model(&model.SubscriptionGroup{}).Where("batch_id = ?", "batch-nil-client").Count(&nilGroups)
		if nilGroups != 0 {
			t.Fatalf("nil client batch left group count=%d", nilGroups)
		}
	})
}

func importBatchIntPtr(v int) *int { return &v }

func importBatchClientRequest(inboundID uint, lines ...string) *ImportRequest {
	nodes := make([]ImportNodeInput, 0, len(lines))
	for i := range lines {
		line := lines[i]
		nodes = append(nodes, ImportNodeInput{Raw: &line, Line: importBatchIntPtr(i + 1)})
	}
	start, width := 1, 3
	enable := true
	return &ImportRequest{
		Prefix:          "SIM",
		StartID:         &start,
		IDWidth:         &width,
		InboundIDs:      []uint{inboundID},
		DefaultProtocol: "socks5",
		ClientDefaults:  &ImportClientDefault{Enable: &enable},
		Nodes:           nodes,
	}
}

func TestSubscriptionImportRealImportReplayGetBatchBothBackends(t *testing.T) {
	importBatchForEachBackend(t, func(t *testing.T) {
		db := importBatchOpenDB(t)
		// Own this case's core and resources; never touch or stop a core left
		// by another test. Restore both globals after stopping our instance.
		prevCore := corePtr
		prevApply := applyImportCore
		ownedCore := core.NewCore()
		corePtr = ownedCore
		applyImportCore = nil
		t.Cleanup(func() {
			_ = ownedCore.Stop()
			corePtr = prevCore
			applyImportCore = prevApply
		})
		listenPort := iv2FreePort(t)
		inbound := &model.Inbound{
			Type: "mixed", Tag: "import-mixed-in", Enable: true,
			Options: json.RawMessage(fmt.Sprintf(`{"listen":"127.0.0.1","listen_port":%d}`, listenPort)),
		}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal("unexpected test operation error")
		}
		req := importBatchClientRequest(inbound.Id,
			"192.0.2.10:1080:user1:pass1",
			"192.0.2.11:1080:user2:pass2",
			"192.0.2.12:1080:user3:pass3",
		)
		svc := &ImportService{}
		res, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || res == nil {
			t.Fatalf("Import failed (errNil=%v resultNil=%v)", ierr == nil, res == nil)
		}
		if res.BatchID == "" || res.Count != 3 || len(res.Items) != 3 {
			t.Fatalf("import result fields wrong (batchIDEmpty=%v count=%d items=%d)", res.BatchID == "", res.Count, len(res.Items))
		}
		base, err := SubscriptionLinkBase("panel.example")
		if err != nil {
			t.Fatal("unexpected test operation error")
		}
		group, err := LoadSubscriptionGroupBySubID(db, res.GroupSubscription.SubscriptionID)
		if err != nil {
			t.Fatal("unexpected test operation error")
		}
		members, err := SubscriptionGroupMembers(db, group.Id)
		if err != nil || len(members) != 3 {
			t.Fatalf("group members wrong (err=%v count=%d want=3)", err != nil, len(members))
		}
		byClient := map[uint]*model.SubscriptionMember{}
		for _, m := range members {
			byClient[m.ClientId] = m
		}
		wantGroupLink, err := GroupSubscriptionLink(base, group)
		if err != nil || res.GroupSubscription.Link != wantGroupLink || wantGroupLink == "" {
			t.Fatalf("import group link mismatch (err=%v linkEmpty=%v expectedEmpty=%v expectedMatch=%v)", err != nil, res.GroupSubscription.Link == "", wantGroupLink == "", res.GroupSubscription.Link == wantGroupLink)
		}
		originalLinks := map[uint]string{}
		for i, item := range res.Items {
			m := byClient[item.ClientID]
			if item.SubscriptionID != m.SubID || item.SubscriptionLink == "" {
				t.Fatalf("import item %d identity/link mismatch (subIDMatch=%v linkEmpty=%v)", i, item.SubscriptionID == m.SubID, item.SubscriptionLink == "")
			}
			want, err := MemberSubscriptionLink(base, m)
			if err != nil || item.SubscriptionLink != want {
				t.Fatalf("import item %d link mismatch (err=%v linkEmpty=%v expectedEmpty=%v match=%v)", i, err != nil, item.SubscriptionLink == "", want == "", item.SubscriptionLink == want)
			}
			originalLinks[item.ClientID] = item.SubscriptionLink
		}

		// GetBatch must enrich names/revocations only; every link stays empty.
		view, ierr := svc.GetBatch(res.BatchID, "admin", "panel.example")
		if ierr != nil || view == nil || view.Result == nil {
			t.Fatalf("GetBatch failed (errNil=%v viewNil=%v resultNil=%v)", ierr == nil, view == nil, view != nil && view.Result == nil)
		}
		if view.Result.GroupSubscription.Link != "" || view.Result.GroupSubscription.Name != group.Name {
			t.Fatalf("GetBatch group fields wrong (linkEmpty=%v nameMatch=%v)", view.Result.GroupSubscription.Link == "", view.Result.GroupSubscription.Name == group.Name)
		}
		for i, item := range view.Result.Items {
			if item.SubscriptionLink != "" || item.SubscriptionRevoked {
				t.Fatalf("GetBatch item %d leaked state (linkEmpty=%v revoked=%v)", i, item.SubscriptionLink == "", item.SubscriptionRevoked)
			}
		}

		// Corrupt the stored result with stale links; GetBatch and replay must
		// clear/replace them from current authorized rows.
		var batch model.ImportBatch
		if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
			t.Fatal("unexpected test operation error")
		}
		var stored ImportResult
		if err := json.Unmarshal([]byte(batch.Result), &stored); err != nil {
			t.Fatal("unexpected test operation error")
		}
		stored.GroupSubscription.Name = "stale-name"
		stored.GroupSubscription.Link = "http://stale.invalid/group"
		stored.GroupSubscription.Revoked = true
		for i := range stored.Items {
			stored.Items[i].SubscriptionLink = "http://stale.invalid/item"
			stored.Items[i].SubscriptionRevoked = true
		}
		rawStored, err := json.Marshal(stored)
		if err != nil {
			t.Fatal("unexpected test operation error")
		}
		if err := db.Model(&model.ImportBatch{}).Where("id = ?", batch.Id).Update("result", string(rawStored)).Error; err != nil {
			t.Fatal("unexpected test operation error")
		}
		view, ierr = svc.GetBatch(res.BatchID, "admin", "panel.example")
		if ierr != nil || view == nil || view.Result == nil {
			t.Fatalf("GetBatch stale failed (errNil=%v viewNil=%v resultNil=%v)", ierr == nil, view == nil, view != nil && view.Result == nil)
		}
		if view.Result.GroupSubscription.Link != "" || view.Result.GroupSubscription.Name != group.Name || view.Result.GroupSubscription.Revoked {
			t.Fatalf("GetBatch stale group not cleared (linkEmpty=%v nameMatch=%v revoked=%v)", view.Result.GroupSubscription.Link == "", view.Result.GroupSubscription.Name == group.Name, view.Result.GroupSubscription.Revoked)
		}
		for i, item := range view.Result.Items {
			if item.SubscriptionLink != "" || item.SubscriptionRevoked {
				t.Fatalf("GetBatch stale item %d not cleared (linkEmpty=%v revoked=%v)", i, item.SubscriptionLink == "", item.SubscriptionRevoked)
			}
		}

		// Idempotent replay returns the same own authorized links (not stale).
		replay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || replay == nil || !replay.Replayed {
			t.Fatalf("replay failed (errNil=%v resultNil=%v replayed=%v)", ierr == nil, replay == nil, replay != nil && replay.Replayed)
		}
		if replay.BatchID != res.BatchID || replay.GroupSubscription.SubscriptionID != res.GroupSubscription.SubscriptionID ||
			replay.GroupSubscription.Link != wantGroupLink || strings.Contains(replay.GroupSubscription.Link, "stale") {
			t.Fatalf("replay group mismatch (batchMatch=%v subIDMatch=%v linkMatch=%v staleMarker=%v)",
				replay.BatchID == res.BatchID, replay.GroupSubscription.SubscriptionID == res.GroupSubscription.SubscriptionID,
				replay.GroupSubscription.Link == wantGroupLink, strings.Contains(replay.GroupSubscription.Link, "stale"))
		}
		for i, item := range replay.Items {
			if item.SubscriptionLink != originalLinks[item.ClientID] || item.SubscriptionRevoked || strings.Contains(item.SubscriptionLink, "stale") {
				t.Fatalf("replay item %d mismatch (linkMatch=%v revoked=%v staleMarker=%v)", i, item.SubscriptionLink == originalLinks[item.ClientID], item.SubscriptionRevoked, strings.Contains(item.SubscriptionLink, "stale"))
			}
		}

		// Rotate both scopes: replay must return fresh links, not old ones.
		oldGroupLink := replay.GroupSubscription.Link
		oldMemberLink := replay.Items[0].SubscriptionLink
		if _, err := RotateGroupSubscriptionToken(group.Id); err != nil {
			t.Fatal("unexpected test operation error")
		}
		if _, err := RotateMemberSubscriptionToken(members[0].Id); err != nil {
			t.Fatal("unexpected test operation error")
		}
		if err := db.First(group, group.Id).Error; err != nil {
			t.Fatal("unexpected test operation error")
		}
		if err := db.First(members[0], members[0].Id).Error; err != nil {
			t.Fatal("unexpected test operation error")
		}
		rotatedReplay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || rotatedReplay == nil || rotatedReplay.GroupSubscription.Link == oldGroupLink ||
			rotatedReplay.GroupSubscription.Link == "" || strings.Contains(rotatedReplay.GroupSubscription.Link, oldGroupLink) {
			t.Fatalf("rotated replay group link not refreshed (errNil=%v resultNil=%v unchanged=%v empty=%v oldMarker=%v)",
				ierr == nil, rotatedReplay == nil, rotatedReplay != nil && rotatedReplay.GroupSubscription.Link == oldGroupLink,
				rotatedReplay != nil && rotatedReplay.GroupSubscription.Link == "",
				rotatedReplay != nil && strings.Contains(rotatedReplay.GroupSubscription.Link, oldGroupLink))
		}
		newGroupLink, _ := GroupSubscriptionLink(base, group)
		if rotatedReplay.GroupSubscription.Link != newGroupLink {
			t.Fatalf("rotated replay group link mismatch (matchesCurrent=%v expectedEmpty=%v)", rotatedReplay.GroupSubscription.Link == newGroupLink, newGroupLink == "")
		}
		newFirstMemberLink, _ := MemberSubscriptionLink(base, members[0])
		if rotatedReplay.Items[0].SubscriptionLink != newFirstMemberLink || rotatedReplay.Items[0].SubscriptionLink == oldMemberLink {
			t.Fatalf("rotated replay member link mismatch (matchesCurrent=%v unchanged=%v expectedEmpty=%v)",
				rotatedReplay.Items[0].SubscriptionLink == newFirstMemberLink, rotatedReplay.Items[0].SubscriptionLink == oldMemberLink, newFirstMemberLink == "")
		}

		// Independent revocation remains per identity: member only vs group only.
		if err := SetMemberSubscriptionRevoked(members[0].Id, true); err != nil {
			t.Fatal("unexpected test operation error")
		}
		revokedMemberReplay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || revokedMemberReplay == nil {
			t.Fatalf("member revoked replay failed (errNil=%v resultNil=%v)", ierr == nil, revokedMemberReplay == nil)
		}
		if !revokedMemberReplay.Items[0].SubscriptionRevoked || revokedMemberReplay.Items[0].SubscriptionLink != "" {
			t.Fatalf("member revoke not enforced on replay (revoked=%v linkEmpty=%v)", revokedMemberReplay.Items[0].SubscriptionRevoked, revokedMemberReplay.Items[0].SubscriptionLink == "")
		}
		if revokedMemberReplay.Items[1].SubscriptionLink == "" || revokedMemberReplay.GroupSubscription.Link == "" {
			t.Fatalf("member revoke leaked to sibling/group (siblingEmpty=%v groupEmpty=%v)", revokedMemberReplay.Items[1].SubscriptionLink == "", revokedMemberReplay.GroupSubscription.Link == "")
		}
		if err := SetMemberSubscriptionRevoked(members[0].Id, false); err != nil {
			t.Fatal("unexpected test operation error")
		}
		if err := SetGroupSubscriptionRevoked(group.Id, true); err != nil {
			t.Fatal("unexpected test operation error")
		}
		revokedGroupReplay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || revokedGroupReplay == nil {
			t.Fatalf("group revoked replay failed (errNil=%v resultNil=%v)", ierr == nil, revokedGroupReplay == nil)
		}
		if !revokedGroupReplay.GroupSubscription.Revoked || revokedGroupReplay.GroupSubscription.Link != "" {
			t.Fatalf("group revoke not enforced on replay (revoked=%v linkEmpty=%v)", revokedGroupReplay.GroupSubscription.Revoked, revokedGroupReplay.GroupSubscription.Link == "")
		}
		if revokedGroupReplay.Items[0].SubscriptionLink == "" {
			t.Fatalf("group revoke hid personal link (linkEmpty=%v)", revokedGroupReplay.Items[0].SubscriptionLink == "")
		}
		if err := SetGroupSubscriptionRevoked(group.Id, false); err != nil {
			t.Fatal("unexpected test operation error")
		}
	})
}
