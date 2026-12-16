package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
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

func importBatchNewPostgres(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || (u.Host == "" && u.Query().Get("host") == "") {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL (TCP host or ?host= socket), got %q", base)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_import_" + hex.EncodeToString(b[:])
	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}
	if sqlDB, err := admin.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Cleanup(func() {
		admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
		if err != nil {
			t.Logf("cleanup connect: %v", err)
			return
		}
		if sqlDB, err := admin.DB(); err == nil {
			defer sqlDB.Close()
		}
		if err := admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error; err != nil {
			t.Logf("drop database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

func importBatchForEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := importBatchNewPostgres(t)
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
}

func importBatchOpenDB(t *testing.T) *gorm.DB {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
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
		t.Fatalf("seed clients %s: %v", prefix, err)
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
			t.Fatal(err)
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
				t.Fatal(tx.Error)
			}
			rec.reset()
			group, members, err := CreateImportSubscriptions(tx, aead, batchID, name, input)
			statements := rec.all()
			db.Logger = oldLogger
			if err != nil {
				tx.Rollback()
				t.Fatalf("n=%d CreateImportSubscriptions: %v", n, err)
			}
			if err := tx.Commit().Error; err != nil {
				t.Fatalf("n=%d commit: %v", n, err)
			}
			if group == nil || group.BatchId != batchID || group.SubID == "" || len(group.ShortCode) != 22 || group.Id == 0 {
				t.Fatalf("n=%d group=%+v", n, group)
			}
			if len(members) != n {
				t.Fatalf("n=%d members=%d", n, len(members))
			}
			chunks := (n + subscriptionBatchChunk - 1) / subscriptionBatchChunk
			total, selects, inserts, _ := importBatchSQLCounts(statements)
			t.Logf("backend=%s n=%d create_sql_total=%d selects=%d inserts=%d chunks=%d", db.Dialector.Name(), n, total, selects, inserts, chunks)
			wantTotal := 2 + 2*chunks
			if total != wantTotal || selects != 1+chunks || inserts != 1+chunks {
				t.Fatalf("n=%d create SQL total=%d selects=%d inserts=%d want total=%d selects=%d inserts=%d: %v", n, total, selects, inserts, wantTotal, 1+chunks, 1+chunks, statements)
			}
			seenSubID := map[string]bool{}
			seenShort := map[string]bool{}
			for _, client := range input {
				member := members[client.Id]
				if member == nil {
					t.Fatalf("n=%d missing mapping for client %d", n, client.Id)
				}
				if member.ClientId != client.Id || member.GroupId != group.Id || member.Id == 0 {
					t.Fatalf("n=%d member mapping mismatch client=%d member=%+v", n, client.Id, member)
				}
				if member.SubID == "" || len(member.SubID) != 32 || seenSubID[member.SubID] {
					t.Fatalf("n=%d bad/duplicate sub id %q for client %d", n, member.SubID, client.Id)
				}
				seenSubID[member.SubID] = true
				if len(member.ShortCode) != 22 || seenShort[member.ShortCode] {
					t.Fatalf("n=%d bad/duplicate short code %q for client %d", n, member.ShortCode, client.Id)
				}
				if _, err := base64.RawURLEncoding.DecodeString(member.ShortCode); err != nil {
					t.Fatalf("n=%d short code not base64url: %q", n, member.ShortCode)
				}
				seenShort[member.ShortCode] = true
				token, err := decryptSubscriptionTokenWith(aead, member.TokenEnc)
				if err != nil || token == "" {
					t.Fatalf("n=%d member token decrypt: %v", n, err)
				}
			}
			// Verify persisted rows, including the last chunk, and row order.
			var rows []model.SubscriptionMember
			if err := db.Where("group_id = ?", group.Id).Order("id ASC").Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if len(rows) != n {
				t.Fatalf("n=%d persisted members=%d", n, len(rows))
			}
			for i, row := range rows {
				if row.ClientId != input[i].Id {
					t.Fatalf("n=%d persisted order at %d client=%d want %d", n, i, row.ClientId, input[i].Id)
				}
				if row.SubID != members[row.ClientId].SubID || row.ShortCode != members[row.ClientId].ShortCode {
					t.Fatalf("n=%d persisted mapping at %d mismatch", n, i)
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
					t.Fatalf("n=%d fetch member idx=%d: %v", n, idx, err)
				}
				if persisted.ClientId != client.Id || persisted.SubID != row.SubID || persisted.ShortCode != row.ShortCode || persisted.GroupId != group.Id {
					t.Fatalf("n=%d boundary idx=%d mismatch persisted=%+v map=%+v", n, idx, persisted, row)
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
			t.Fatal(err)
		}
		// Duplicate client id across a chunk boundary: chunk 1 writes, chunk 2
		// fails the unique client_id constraint; the helper must return the
		// error and the caller's rollback must remove the whole batch.
		clients := importBatchSeedClients(t, db, "rb", 401)
		tx := db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		cross := append([]*model.Client{}, clients[:401]...)
		cross = append(cross, clients[0]) // chunk 2 duplicate client_id
		group, members, err := CreateImportSubscriptions(tx, aead, "batch-rollback", "Rollback", cross)
		if err == nil || group != nil || members != nil {
			tx.Rollback()
			t.Fatalf("cross-chunk duplicate must fail whole call, got group=%v members=%d err=%v", group, len(members), err)
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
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
			t.Fatal(err)
		}
		if err := first.Commit().Error; err != nil {
			t.Fatal(err)
		}
		second := db.Begin()
		g2, m2, err := CreateImportSubscriptions(second, aead, "batch-second", "Second", clients[:2])
		if err == nil || g2 != nil || m2 != nil {
			second.Rollback()
			t.Fatalf("duplicate client constraint must fail, got g=%v m=%d err=%v", g2, len(m2), err)
		}
		if err := second.Rollback().Error; err != nil {
			t.Fatal(err)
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
			t.Fatal(badTx.Error)
		}
		bg, bm, err := CreateImportSubscriptions(badTx, aead, "batch-nil-client", "Nil", []*model.Client{nil})
		if err == nil || bg != nil || bm != nil {
			badTx.Rollback()
			t.Fatalf("nil client must fail, got g=%v m=%v err=%v", bg, bm, err)
		}
		if err := badTx.Rollback().Error; err != nil {
			t.Fatal(err)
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
		inbound := &model.Inbound{
			Type: "mixed", Tag: "import-mixed-in", Enable: true,
			Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":21080}`),
		}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		req := importBatchClientRequest(inbound.Id,
			"192.0.2.10:1080:user1:pass1",
			"192.0.2.11:1080:user2:pass2",
			"192.0.2.12:1080:user3:pass3",
		)
		svc := &ImportService{}
		res, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || res == nil {
			t.Fatalf("Import: res=%+v err=%+v", res, ierr)
		}
		if res.BatchID == "" || res.Count != 3 || len(res.Items) != 3 {
			t.Fatalf("import result: %+v", res)
		}
		base, err := SubscriptionLinkBase("panel.example")
		if err != nil {
			t.Fatal(err)
		}
		group, err := LoadSubscriptionGroupBySubID(db, res.GroupSubscription.SubscriptionID)
		if err != nil {
			t.Fatal(err)
		}
		members, err := SubscriptionGroupMembers(db, group.Id)
		if err != nil || len(members) != 3 {
			t.Fatalf("members=%d err=%v", len(members), err)
		}
		byClient := map[uint]*model.SubscriptionMember{}
		for _, m := range members {
			byClient[m.ClientId] = m
		}
		wantGroupLink, err := GroupSubscriptionLink(base, group)
		if err != nil || res.GroupSubscription.Link != wantGroupLink || wantGroupLink == "" {
			t.Fatalf("import group link=%q want=%q err=%v", res.GroupSubscription.Link, wantGroupLink, err)
		}
		originalLinks := map[uint]string{}
		for i, item := range res.Items {
			m := byClient[item.ClientID]
			if item.SubscriptionID != m.SubID || item.SubscriptionLink == "" {
				t.Fatalf("import item %d identity/link mismatch: %+v member=%+v", i, item, m)
			}
			want, err := MemberSubscriptionLink(base, m)
			if err != nil || item.SubscriptionLink != want {
				t.Fatalf("import item %d link=%q want=%q err=%v", i, item.SubscriptionLink, want, err)
			}
			originalLinks[item.ClientID] = item.SubscriptionLink
		}

		// GetBatch must enrich names/revocations only; every link stays empty.
		view, ierr := svc.GetBatch(res.BatchID, "admin", "panel.example")
		if ierr != nil || view == nil || view.Result == nil {
			t.Fatalf("GetBatch: view=%+v err=%+v", view, ierr)
		}
		if view.Result.GroupSubscription.Link != "" || view.Result.GroupSubscription.Name != group.Name {
			t.Fatalf("GetBatch group=%+v", view.Result.GroupSubscription)
		}
		for i, item := range view.Result.Items {
			if item.SubscriptionLink != "" || item.SubscriptionRevoked {
				t.Fatalf("GetBatch item %d leaked link/revoked: %+v", i, item)
			}
		}

		// Corrupt the stored result with stale links; GetBatch and replay must
		// clear/replace them from current authorized rows.
		var batch model.ImportBatch
		if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil {
			t.Fatal(err)
		}
		var stored ImportResult
		if err := json.Unmarshal([]byte(batch.Result), &stored); err != nil {
			t.Fatal(err)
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
			t.Fatal(err)
		}
		if err := db.Model(&model.ImportBatch{}).Where("id = ?", batch.Id).Update("result", string(rawStored)).Error; err != nil {
			t.Fatal(err)
		}
		view, ierr = svc.GetBatch(res.BatchID, "admin", "panel.example")
		if ierr != nil || view == nil || view.Result == nil {
			t.Fatalf("GetBatch stale: %+v %+v", view, ierr)
		}
		if view.Result.GroupSubscription.Link != "" || view.Result.GroupSubscription.Name != group.Name || view.Result.GroupSubscription.Revoked {
			t.Fatalf("GetBatch did not clear stale group link: %+v", view.Result.GroupSubscription)
		}
		for i, item := range view.Result.Items {
			if item.SubscriptionLink != "" || item.SubscriptionRevoked {
				t.Fatalf("GetBatch did not clear stale item %d: %+v", i, item)
			}
		}

		// Idempotent replay returns the same own authorized links (not stale).
		replay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || replay == nil || !replay.Replayed {
			t.Fatalf("replay: %+v %+v", replay, ierr)
		}
		if replay.BatchID != res.BatchID || replay.GroupSubscription.SubscriptionID != res.GroupSubscription.SubscriptionID ||
			replay.GroupSubscription.Link != wantGroupLink || strings.Contains(replay.GroupSubscription.Link, "stale") {
			t.Fatalf("replay group mismatch: %+v", replay.GroupSubscription)
		}
		for i, item := range replay.Items {
			if item.SubscriptionLink != originalLinks[item.ClientID] || item.SubscriptionRevoked || strings.Contains(item.SubscriptionLink, "stale") {
				t.Fatalf("replay item %d mismatch: %+v", i, item)
			}
		}

		// Rotate both scopes: replay must return fresh links, not old ones.
		oldGroupLink := replay.GroupSubscription.Link
		oldMemberLink := replay.Items[0].SubscriptionLink
		if _, err := RotateGroupSubscriptionToken(group.Id); err != nil {
			t.Fatal(err)
		}
		if _, err := RotateMemberSubscriptionToken(members[0].Id); err != nil {
			t.Fatal(err)
		}
		if err := db.First(group, group.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(members[0], members[0].Id).Error; err != nil {
			t.Fatal(err)
		}
		rotatedReplay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || rotatedReplay == nil || rotatedReplay.GroupSubscription.Link == oldGroupLink ||
			rotatedReplay.GroupSubscription.Link == "" || strings.Contains(rotatedReplay.GroupSubscription.Link, oldGroupLink) {
			t.Fatalf("rotated replay group link not refreshed: %+v", rotatedReplay)
		}
		newGroupLink, _ := GroupSubscriptionLink(base, group)
		if rotatedReplay.GroupSubscription.Link != newGroupLink {
			t.Fatalf("rotated replay group link=%q want=%q", rotatedReplay.GroupSubscription.Link, newGroupLink)
		}
		newFirstMemberLink, _ := MemberSubscriptionLink(base, members[0])
		if rotatedReplay.Items[0].SubscriptionLink != newFirstMemberLink || rotatedReplay.Items[0].SubscriptionLink == oldMemberLink {
			t.Fatalf("rotated replay member link=%q want=%q old=%q", rotatedReplay.Items[0].SubscriptionLink, newFirstMemberLink, oldMemberLink)
		}

		// Independent revocation remains per identity: member only vs group only.
		if err := SetMemberSubscriptionRevoked(members[0].Id, true); err != nil {
			t.Fatal(err)
		}
		revokedMemberReplay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || revokedMemberReplay == nil {
			t.Fatalf("member revoked replay: %v", ierr)
		}
		if !revokedMemberReplay.Items[0].SubscriptionRevoked || revokedMemberReplay.Items[0].SubscriptionLink != "" {
			t.Fatalf("member revoke not enforced on replay: %+v", revokedMemberReplay.Items[0])
		}
		if revokedMemberReplay.Items[1].SubscriptionLink == "" || revokedMemberReplay.GroupSubscription.Link == "" {
			t.Fatalf("member revoke leaked to sibling/group: %+v", revokedMemberReplay)
		}
		if err := SetMemberSubscriptionRevoked(members[0].Id, false); err != nil {
			t.Fatal(err)
		}
		if err := SetGroupSubscriptionRevoked(group.Id, true); err != nil {
			t.Fatal(err)
		}
		revokedGroupReplay, ierr := svc.Import(req, "admin", "import-key-1", "panel.example")
		if ierr != nil || revokedGroupReplay == nil {
			t.Fatalf("group revoked replay: %v", ierr)
		}
		if !revokedGroupReplay.GroupSubscription.Revoked || revokedGroupReplay.GroupSubscription.Link != "" {
			t.Fatalf("group revoke not enforced on replay: %+v", revokedGroupReplay.GroupSubscription)
		}
		if revokedGroupReplay.Items[0].SubscriptionLink == "" {
			t.Fatalf("group revoke hid personal link: %+v", revokedGroupReplay.Items[0])
		}
		if err := SetGroupSubscriptionRevoked(group.Id, false); err != nil {
			t.Fatal(err)
		}
	})
}
