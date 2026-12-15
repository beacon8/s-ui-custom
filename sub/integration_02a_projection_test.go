package sub

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// V1 integration cases across phase-02A data projections and the
// subscription layer. Every scenario drives the real save/upgrade/backup
// paths: no hand-written client_inbounds rows, no legacy JSON dual writes and
// no cache clearing between a warm request and the mutation being checked.

var iv1SQLSeq atomic.Uint64

func iv1NewTestPostgres(t *testing.T) string {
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
	name := "sui_iv1_" + hex.EncodeToString(b[:])
	admin, err := gorm.Open(postgres.Open(base), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("connecting to SUI_TEST_PG_DSN: %v", err)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatalf("creating test database %s: %v", name, err)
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
		sqlDB, err := admin.DB()
		if err == nil {
			defer sqlDB.Close()
		}
		if err := admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error; err != nil {
			t.Logf("drop test database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	return u.String()
}

func iv1ForEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := iv1NewTestPostgres(t)
		t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
}

func iv1CloseDB(t *testing.T, db *gorm.DB) {
	t.Helper()
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
}

func iv1OpenDB(t *testing.T) *gorm.DB {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	db := database.GetDB()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	return db
}

func iv1SeedInbounds(t *testing.T, db *gorm.DB) {
	t.Helper()
	tls := &model.Tls{
		Id: 5, Name: "shared-tls",
		Server: json.RawMessage(`{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}`),
		Client: json.RawMessage(`{"enabled":true,"server_name":"tls-v1.example"}`),
	}
	if err := db.Create(tls).Error; err != nil {
		t.Fatalf("seed tls: %v", err)
	}
	inbounds := []*model.Inbound{
		{
			Id: 12, Type: "vless", Tag: "in-c", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"c.example","server_port":443,"remark":"edge-c"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"in-c","server":"c.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`),
		},
		{
			Id: 10, Type: "vless", Tag: "in-a", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"a.example","server_port":443,"remark":"edge-a"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"in-a","server":"a.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`),
		},
		{
			Id: 11, Type: "trojan", Tag: "in-b", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"b.example","server_port":8443,"remark":"edge-b"}]`),
			OutJson: json.RawMessage(`{"type":"trojan","tag":"in-b","server":"b.example","server_port":8443,"tls":{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":8443}`),
		},
	}
	for _, inbound := range inbounds {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatalf("seed inbound %d: %v", inbound.Id, err)
		}
	}
}

func iv1ExternalLinks() []map[string]string {
	return []map[string]string{
		{"type": "external", "remark": "ext1", "uri": "socks://203.0.113.9:1080#ext1"},
		{"type": "external", "remark": "ext2", "uri": "socks://203.0.113.10:1080#ext2"},
	}
}

func iv1UUID(seed int) string {
	return fmt.Sprintf("11111111-1111-4111-8111-%012d", seed)
}

func iv1ClientPayload(seed int, id uint, name, remark string, inbounds []uint, links []map[string]string) map[string]any {
	uuid := iv1UUID(seed)
	return map[string]any{
		"id": id, "name": name, "enable": true, "remark": remark, "uuid": uuid,
		"config": map[string]any{
			"vless":  map[string]any{"name": name, "uuid": uuid},
			"trojan": map[string]any{"name": name, "password": "pw-" + name},
		},
		"inbounds": inbounds,
		"links":    links,
	}
}

func iv1SaveClient(t *testing.T, act string, payload map[string]any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	tx := database.GetDB().Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if _, err := (&service.ClientService{}).Save(tx, act, data, "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("ClientService.Save(%s): %v", act, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func iv1SaveClientsBulk(t *testing.T, payloads []map[string]any) {
	t.Helper()
	data, err := json.Marshal(payloads)
	if err != nil {
		t.Fatal(err)
	}
	tx := database.GetDB().Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if _, err := (&service.ClientService{}).Save(tx, "addbulk", data, "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("ClientService.Save(addbulk): %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func iv1LoadClient(t *testing.T, name string) model.Client {
	t.Helper()
	var client model.Client
	if err := database.GetDB().Where("name = ?", name).First(&client).Error; err != nil {
		t.Fatalf("load client %q: %v", name, err)
	}
	return client
}

func iv1RelationOrder(t *testing.T, clientID uint) []uint {
	t.Helper()
	var rows []model.ClientInbound
	if err := database.GetDB().Where("client_id = ?", clientID).Order("position ASC, inbound_id ASC").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.InboundId)
	}
	return ids
}

// iv1EditInbound edits an inbound through the production InboundService.Save
// inside a transaction. The core is replaced with an idle instance only for
// the duration of the call because InboundService checks corePtr.IsRunning.
func iv1EditInbound(t *testing.T, payload map[string]any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	service.NewConfigService(core.NewCore())
	defer service.NewConfigService(nil)
	tx := database.GetDB().Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := (&service.InboundService{}).Save(tx, "edit", data, "", "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("InboundService.Save(edit): %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func iv1EditTLS(t *testing.T, payload map[string]any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	service.NewConfigService(core.NewCore())
	defer service.NewConfigService(nil)
	tx := database.GetDB().Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := (&service.TlsService{}).Save(tx, "edit", data, "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("TlsService.Save(edit): %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func iv1InboundPayload(id uint, inboundType, tag string, enable bool, addrs []map[string]any, listenPort int) map[string]any {
	return map[string]any{
		"id": id, "type": inboundType, "tag": tag, "enable": enable,
		"tls_id": 5, "addrs": addrs, "out_json": map[string]any{},
		"listen_port": listenPort,
	}
}

type iv1GroupFixture struct {
	group        *model.SubscriptionGroup
	groupCode    string
	groupToken   string
	members      []*model.SubscriptionMember
	memberCodes  map[uint]string
	memberTokens map[uint]string
}

func iv1CreateGroup(t *testing.T, subID, name string, clients ...*model.Client) *iv1GroupFixture {
	t.Helper()
	db := database.GetDB()
	group := &model.SubscriptionGroup{SubID: subID, Name: name}
	if err := db.Create(group).Error; err != nil {
		t.Fatal(err)
	}
	members := make([]*model.SubscriptionMember, 0, len(clients))
	for i, client := range clients {
		member := &model.SubscriptionMember{
			GroupId: group.Id, ClientId: client.Id,
			SubID: fmt.Sprintf("%s-m%04d", subID, i),
		}
		if err := db.Create(member).Error; err != nil {
			t.Fatal(err)
		}
		members = append(members, member)
	}
	groupToken, err := service.RotateGroupSubscriptionToken(group.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.First(group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	fixture := &iv1GroupFixture{
		group: group, groupCode: group.ShortCode, groupToken: groupToken,
		members: members, memberCodes: map[uint]string{}, memberTokens: map[uint]string{},
	}
	for _, member := range members {
		token, err := service.RotateMemberSubscriptionToken(member.Id)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.First(member, member.Id).Error; err != nil {
			t.Fatal(err)
		}
		fixture.memberCodes[member.ClientId] = member.ShortCode
		fixture.memberTokens[member.ClientId] = token
	}
	return fixture
}

func iv1DecodePlain(t *testing.T, body *string) string {
	t.Helper()
	if body == nil {
		t.Fatal("nil subscription body")
	}
	if decoded, err := base64.StdEncoding.DecodeString(*body); err == nil {
		return string(decoded)
	}
	return *body
}

func iv1NonEmptyLines(body string) []string {
	out := make([]string, 0)
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

func iv1AssertOrdered(t *testing.T, label, body string, markers []string) {
	t.Helper()
	prev := -1
	for _, marker := range markers {
		idx := strings.Index(body, marker)
		if idx < 0 {
			t.Fatalf("%s: missing %q in body:\n%s", label, marker, body)
		}
		if idx <= prev {
			t.Fatalf("%s: %q is out of order in body:\n%s", label, marker, body)
		}
		prev = idx
	}
}

func iv1AssertAbsent(t *testing.T, label, body string, markers ...string) {
	t.Helper()
	for _, marker := range markers {
		if strings.Contains(body, marker) {
			t.Fatalf("%s: unexpected %q in body:\n%s", label, marker, body)
		}
	}
}

func iv1AssertExternalPreserved(t *testing.T, label, body string) {
	t.Helper()
	first := strings.Index(body, "ext1")
	second := strings.Index(body, "ext2")
	if first < 0 || second < 0 {
		t.Fatalf("%s: external links not preserved in body:\n%s", label, body)
	}
	if first >= second {
		t.Fatalf("%s: external link order changed in body:\n%s", label, body)
	}
}

func iv1GroupPlain(t *testing.T, gs *GroupSubService, credential, token string) string {
	t.Helper()
	body, _, err := gs.GroupContent(credential, token, "")
	if err != nil {
		t.Fatalf("GroupContent(%q, token=%t, plain): %v", credential, token != "", err)
	}
	return iv1DecodePlain(t, body)
}

func iv1PersonalPlain(t *testing.T, gs *GroupSubService, credential, token string) string {
	t.Helper()
	body, _, err := gs.PersonalContent(credential, token, "")
	if err != nil {
		t.Fatalf("PersonalContent(%q, token=%t, plain): %v", credential, token != "", err)
	}
	return iv1DecodePlain(t, body)
}

func iv1GroupDirect(t *testing.T, gs *GroupSubService, credential, token, format string) string {
	t.Helper()
	body, _, err := gs.GroupContent(credential, token, format)
	if err != nil || body == nil {
		t.Fatalf("GroupContent(%q, token=%t, %s): body=%v err=%v", credential, token != "", format, body, err)
	}
	return *body
}

func iv1PersonalDirect(t *testing.T, gs *GroupSubService, credential, token, format string) string {
	t.Helper()
	body, _, err := gs.PersonalContent(credential, token, format)
	if err != nil || body == nil {
		t.Fatalf("PersonalContent(%q, token=%t, %s): body=%v err=%v", credential, token != "", format, body, err)
	}
	return *body
}

type iv1SQLCounter struct {
	query string
	row   string
	count atomic.Int64
}

func iv1StartSQLCount(db *gorm.DB) *iv1SQLCounter {
	seq := iv1SQLSeq.Add(1)
	c := &iv1SQLCounter{query: fmt.Sprintf("iv1_query_%d", seq), row: fmt.Sprintf("iv1_row_%d", seq)}
	_ = db.Callback().Query().Before("gorm:query").Register(c.query, func(*gorm.DB) { c.count.Add(1) })
	_ = db.Callback().Row().Before("gorm:row").Register(c.row, func(*gorm.DB) { c.count.Add(1) })
	return c
}

func (c *iv1SQLCounter) stop(db *gorm.DB) int64 {
	_ = db.Callback().Query().Remove(c.query)
	_ = db.Callback().Row().Remove(c.row)
	return c.count.Load()
}

func iv1WriteBackup(t *testing.T) (string, database.BackupManifest) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v1.suibak")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := database.BuildBackup(f, "")
	if err != nil {
		f.Close()
		t.Fatalf("BuildBackup: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path, manifest
}

func iv1ManifestRows(manifest database.BackupManifest, table string) (int64, bool) {
	for _, info := range manifest.Tables {
		if info.Name == table {
			return info.Rows, true
		}
	}
	return 0, false
}

func TestV1IntegrationNewSaveProjectionChain(t *testing.T) {
	iv1ForEachBackend(t, func(t *testing.T) {
		// Cache isolation only: reset once before the scenario starts and never
		// between a warm request and the mutation it is meant to observe.
		clearSubscriptionCacheForTest()
		t.Cleanup(clearSubscriptionCacheForTest)

		db := iv1OpenDB(t)
		defer iv1CloseDB(t, db)
		iv1SeedInbounds(t, db)

		// Standalone client (no subscription member row) covers the legacy
		// /<name> plain, JSON and Clash entry points.
		soloPayload := iv1ClientPayload(1, 0, "solo-user", "solo", []uint{12, 10, 11}, iv1ExternalLinks())
		iv1SaveClient(t, "new", soloPayload)
		solo := iv1LoadClient(t, "solo-user")
		if got := fmt.Sprint(iv1RelationOrder(t, solo.Id)); got != "[12 10 11]" {
			t.Fatalf("solo saved relations = %s, want [12 10 11]", got)
		}
		// The admin detail projection must already agree with the subscription
		// projection, including the request-independent host and external links.
		detail, err := (&service.ClientService{}).Get(strconv.FormatUint(uint64(solo.Id), 10))
		if err != nil || detail == nil || len(*detail) != 1 {
			t.Fatalf("ClientService.Get: detail=%v err=%v", detail, err)
		}
		var detailInbounds []uint
		if err := json.Unmarshal((*detail)[0].Inbounds, &detailInbounds); err != nil || fmt.Sprint(detailInbounds) != "[12 10 11]" {
			t.Fatalf("detail inbounds = %s (%v)", (*detail)[0].Inbounds, err)
		}
		iv1AssertOrdered(t, "admin detail links", string((*detail)[0].Links), []string{"c.example", "a.example", "b.example"})
		iv1AssertExternalPreserved(t, "admin detail links", string((*detail)[0].Links))
		if strings.Contains(string((*detail)[0].Links), "panel.example") {
			t.Fatalf("request hostname leaked into projected links: %s", (*detail)[0].Links)
		}
		subSvc, jsonSvc, clashSvc := &SubService{}, &JsonService{}, &ClashService{}

		soloPlainBody, _, err := subSvc.GetSubs("solo-user")
		if err != nil {
			t.Fatalf("legacy GetSubs plain: %v", err)
		}
		soloPlain := iv1DecodePlain(t, soloPlainBody)
		if lines := iv1NonEmptyLines(soloPlain); len(lines) != 5 {
			t.Fatalf("legacy plain lines=%d want 5 (3 local + 2 external):\n%s", len(lines), soloPlain)
		}
		iv1AssertOrdered(t, "legacy plain", soloPlain, []string{"c.example", "a.example", "b.example"})
		iv1AssertExternalPreserved(t, "legacy plain", soloPlain)

		soloJSONBody, _, err := jsonSvc.GetJson("solo-user", "json")
		if err != nil || soloJSONBody == nil {
			t.Fatalf("legacy GetJson: body=%v err=%v", soloJSONBody, err)
		}
		iv1AssertOrdered(t, "legacy json", *soloJSONBody, []string{"c.example", "a.example", "b.example"})
		if !strings.Contains(*soloJSONBody, "203.0.113.9") {
			t.Fatalf("legacy json dropped external outbound:\n%s", *soloJSONBody)
		}
		soloClashBody, _, err := clashSvc.GetClash("solo-user")
		if err != nil || soloClashBody == nil {
			t.Fatalf("legacy GetClash: body=%v err=%v", soloClashBody, err)
		}
		iv1AssertOrdered(t, "legacy clash", *soloClashBody, []string{"c.example", "a.example", "b.example"})
		if !strings.Contains(*soloClashBody, "203.0.113.9") {
			t.Fatalf("legacy clash dropped external outbound:\n%s", *soloClashBody)
		}

		// Group member created through the real save path.
		alicePayload := iv1ClientPayload(2, 0, "alice-group", "home", []uint{12, 10, 11}, iv1ExternalLinks())
		iv1SaveClient(t, "new", alicePayload)
		alice := iv1LoadClient(t, "alice-group")
		if got := fmt.Sprint(iv1RelationOrder(t, alice.Id)); got != "[12 10 11]" {
			t.Fatalf("alice saved relations = %s, want [12 10 11]", got)
		}
		fixture := iv1CreateGroup(t, "grp-alice", "Group Alice", &alice)
		gs := &GroupSubService{}

		groupPlain := iv1GroupPlain(t, gs, fixture.groupCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 5 {
			t.Fatalf("group plain lines=%d want 5:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "group plain", groupPlain, []string{"c.example", "a.example", "b.example"})
		iv1AssertExternalPreserved(t, "group plain", groupPlain)

		// Short code and legacy SubID+token routes must serve identical content.
		if legacy := iv1GroupPlain(t, gs, fixture.group.SubID, fixture.groupToken); legacy != groupPlain {
			t.Fatalf("legacy group token route differs from short code:\nnew=%q\nold=%q", groupPlain, legacy)
		}
		personalCode := fixture.memberCodes[alice.Id]
		personalToken := fixture.memberTokens[alice.Id]
		personalPlain := iv1PersonalPlain(t, gs, personalCode, "")
		iv1AssertOrdered(t, "personal plain", personalPlain, []string{"c.example", "a.example", "b.example"})
		iv1AssertExternalPreserved(t, "personal plain", personalPlain)
		if legacy := iv1PersonalPlain(t, gs, fixture.members[0].SubID, personalToken); legacy != personalPlain {
			t.Fatalf("legacy personal token route differs from short code:\nnew=%q\nold=%q", personalPlain, legacy)
		}

		groupJSON := iv1GroupDirect(t, gs, fixture.groupCode, "", "json")
		clashJSON := iv1GroupDirect(t, gs, fixture.groupCode, "", "clash")
		personalJSON := iv1PersonalDirect(t, gs, personalCode, "", "json")
		personalClash := iv1PersonalDirect(t, gs, personalCode, "", "clash")
		for label, body := range map[string]string{
			"group json": groupJSON, "group clash": clashJSON,
			"personal json": personalJSON, "personal clash": personalClash,
		} {
			iv1AssertOrdered(t, label, body, []string{"c.example", "a.example", "b.example"})
		}

		// Disable inbound 11 through the real inbound save while caches are warm.
		iv1EditInbound(t, iv1InboundPayload(11, "trojan", "in-b", false,
			[]map[string]any{{"server": "b.example", "server_port": 8443, "remark": "edge-b"}}, 8443))
		groupPlain = iv1GroupPlain(t, gs, fixture.groupCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 4 {
			t.Fatalf("disabled-11 group plain lines=%d want 4:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "disabled-11 group plain", groupPlain, []string{"c.example", "a.example"})
		iv1AssertAbsent(t, "disabled-11 group plain", groupPlain, "b.example")
		iv1AssertExternalPreserved(t, "disabled-11 group plain", groupPlain)
		for label, body := range map[string]string{
			"disabled-11 group json":     iv1GroupDirect(t, gs, fixture.groupCode, "", "json"),
			"disabled-11 group clash":    iv1GroupDirect(t, gs, fixture.groupCode, "", "clash"),
			"disabled-11 personal plain": iv1PersonalPlain(t, gs, personalCode, ""),
			"disabled-11 personal json":  iv1PersonalDirect(t, gs, personalCode, "", "json"),
		} {
			iv1AssertOrdered(t, label, body, []string{"c.example", "a.example"})
			iv1AssertAbsent(t, label, body, "b.example")
		}

		// Re-enable 11 and the original order must return on the next request.
		iv1EditInbound(t, iv1InboundPayload(11, "trojan", "in-b", true,
			[]map[string]any{{"server": "b.example", "server_port": 8443, "remark": "edge-b"}}, 8443))
		groupPlain = iv1GroupPlain(t, gs, fixture.groupCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 5 {
			t.Fatalf("re-enabled group plain lines=%d want 5:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "re-enabled group plain", groupPlain, []string{"c.example", "a.example", "b.example"})

		// Residual legacy JSON must not override client_inbounds. Deliberately
		// poison the old column, then rely only on the relation table.
		if err := db.Model(&model.Client{}).Where("id = ?", alice.Id).
			Update("inbounds", json.RawMessage(`[11]`)).Error; err != nil {
			t.Fatal(err)
		}
		groupPlain = iv1GroupPlain(t, gs, fixture.groupCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 5 {
			t.Fatalf("stale legacy JSON changed relation projection, lines=%d:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "stale legacy JSON", groupPlain, []string{"c.example", "a.example", "b.example"})
		iv1AssertOrdered(t, "stale legacy JSON json", iv1GroupDirect(t, gs, fixture.groupCode, "", "json"),
			[]string{"c.example", "a.example", "b.example"})

		// Edit membership through the real full-form save while the stale JSON
		// column stays behind; only [10] must be projected afterwards.
		iv1SaveClient(t, "edit", iv1ClientPayload(2, alice.Id, "alice-group", "home", []uint{10}, iv1ExternalLinks()))
		if got := fmt.Sprint(iv1RelationOrder(t, alice.Id)); got != "[10]" {
			t.Fatalf("alice edited relations = %s, want [10]", got)
		}
		groupPlain = iv1GroupPlain(t, gs, fixture.groupCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 3 {
			t.Fatalf("edited [10] group plain lines=%d want 3:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "edited [10] group plain", groupPlain, []string{"a.example"})
		iv1AssertAbsent(t, "edited [10] group plain", groupPlain, "c.example", "b.example")
		for label, body := range map[string]string{
			"edited [10] group json":     iv1GroupDirect(t, gs, fixture.groupCode, "", "json"),
			"edited [10] group clash":    iv1GroupDirect(t, gs, fixture.groupCode, "", "clash"),
			"edited [10] personal plain": iv1PersonalPlain(t, gs, personalCode, ""),
		} {
			iv1AssertOrdered(t, label, body, []string{"a.example"})
			iv1AssertAbsent(t, label, body, "c.example", "b.example")
		}
		// Restore [12,10,11] for the remaining checks through the real save path.
		iv1SaveClient(t, "edit", iv1ClientPayload(2, alice.Id, "alice-group", "home", []uint{12, 10, 11}, iv1ExternalLinks()))
		groupPlain = iv1GroupPlain(t, gs, fixture.groupCode, "")
		iv1AssertOrdered(t, "restored relations group plain", groupPlain, []string{"c.example", "a.example", "b.example"})

		// Warm caches, then edit inbound addrs and TLS; the very next request
		// must reflect both without clearing the cache.
		_ = iv1GroupDirect(t, gs, fixture.groupCode, "", "json")
		_ = iv1GroupDirect(t, gs, fixture.groupCode, "", "clash")
		_ = iv1GroupPlain(t, gs, fixture.groupCode, "")
		iv1EditInbound(t, iv1InboundPayload(12, "vless", "in-c", true,
			[]map[string]any{{"server": "c2.example", "server_port": 443, "remark": "edge-c"}}, 443))
		groupJSON = iv1GroupDirect(t, gs, fixture.groupCode, "", "json")
		iv1AssertOrdered(t, "inbound edit group json", groupJSON, []string{"c2.example", "a.example", "b.example"})
		iv1AssertAbsent(t, "inbound edit group json", groupJSON, "c.example")
		iv1AssertOrdered(t, "inbound edit group clash", iv1GroupDirect(t, gs, fixture.groupCode, "", "clash"),
			[]string{"c2.example", "a.example", "b.example"})
		groupPlain = iv1GroupPlain(t, gs, fixture.groupCode, "")
		iv1AssertOrdered(t, "inbound edit group plain", groupPlain, []string{"c2.example", "a.example", "b.example"})
		iv1AssertAbsent(t, "inbound edit group plain", groupPlain, "c.example")

		// TLS server_name edit must invalidate the warm cache immediately.
		if !strings.Contains(iv1GroupDirect(t, gs, fixture.groupCode, "", "json"), "tls-v1.example") {
			t.Fatal("warmed group json missing tls-v1.example before TLS edit")
		}
		iv1EditTLS(t, map[string]any{
			"id": 5, "name": "shared-tls",
			"server": map[string]any{"enabled": true, "server_name": "tls-v2.example", "alpn": []string{"h2"}},
			"client": map[string]any{"enabled": true, "server_name": "tls-v2.example"},
		})
		groupJSON = iv1GroupDirect(t, gs, fixture.groupCode, "", "json")
		if !strings.Contains(groupJSON, "tls-v2.example") {
			t.Fatalf("TLS edit not reflected in warm group json:\n%s", groupJSON)
		}
		if strings.Contains(groupJSON, "tls-v1.example") {
			t.Fatalf("stale tls-v1.example left in warm group json:\n%s", groupJSON)
		}
		groupClash := iv1GroupDirect(t, gs, fixture.groupCode, "", "clash")
		if !strings.Contains(groupClash, "tls-v2.example") || strings.Contains(groupClash, "tls-v1.example") {
			t.Fatalf("TLS edit not reflected in warm group clash:\n%s", groupClash)
		}
		groupPlain = iv1GroupPlain(t, gs, fixture.groupCode, "")
		if !strings.Contains(groupPlain, "tls-v2.example") || strings.Contains(groupPlain, "tls-v1.example") {
			t.Fatalf("TLS edit not reflected in warm group plain:\n%s", groupPlain)
		}

		// Rotation and revocation take effect on the first request after warm cache.
		oldGroupCode, oldGroupToken := fixture.groupCode, fixture.groupToken
		oldMemberCode, oldMemberToken := fixture.memberCodes[alice.Id], fixture.memberTokens[alice.Id]
		newGroupToken, err := service.RotateGroupSubscriptionToken(fixture.group.Id)
		if err != nil {
			t.Fatal(err)
		}
		newMemberToken, err := service.RotateMemberSubscriptionToken(fixture.members[0].Id)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.First(fixture.group, fixture.group.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(fixture.members[0], fixture.members[0].Id).Error; err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.GroupContent(oldGroupCode, "", ""); err == nil {
			t.Fatal("old group short code still accepted after rotation")
		}
		if _, _, err := gs.GroupContent(fixture.group.SubID, oldGroupToken, ""); err == nil {
			t.Fatal("old group token still accepted after rotation")
		}
		if _, _, err := gs.GroupContent(fixture.group.ShortCode, "", ""); err != nil {
			t.Fatalf("new group short code failed after rotation: %v", err)
		}
		if _, _, err := gs.GroupContent(fixture.group.SubID, newGroupToken, ""); err != nil {
			t.Fatalf("new group token failed after rotation: %v", err)
		}
		if _, _, err := gs.PersonalContent(oldMemberCode, "", ""); err == nil {
			t.Fatal("old member short code still accepted after rotation")
		}
		if _, _, err := gs.PersonalContent(fixture.members[0].SubID, oldMemberToken, ""); err == nil {
			t.Fatal("old member token still accepted after rotation")
		}
		if _, _, err := gs.PersonalContent(fixture.members[0].ShortCode, "", ""); err != nil {
			t.Fatalf("new member short code failed after rotation: %v", err)
		}
		if _, _, err := gs.PersonalContent(fixture.members[0].SubID, newMemberToken, ""); err != nil {
			t.Fatalf("new member token failed after rotation: %v", err)
		}

		if err := service.SetMemberSubscriptionRevoked(fixture.members[0].Id, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.PersonalContent(fixture.members[0].ShortCode, "", ""); err == nil {
			t.Fatal("revoked member was still served from warm cache")
		}
		if _, _, err := gs.GroupContent(fixture.group.ShortCode, "", ""); err != nil {
			t.Fatalf("member revocation affected group content: %v", err)
		}
		if err := service.SetMemberSubscriptionRevoked(fixture.members[0].Id, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.PersonalContent(fixture.members[0].ShortCode, "", ""); err != nil {
			t.Fatalf("restored member personal content failed: %v", err)
		}

		if err := service.SetGroupSubscriptionRevoked(fixture.group.Id, true); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.GroupContent(fixture.group.ShortCode, "", ""); err == nil {
			t.Fatal("revoked group was still served from warm cache")
		}
		if _, _, err := gs.PersonalContent(fixture.members[0].ShortCode, "", ""); err != nil {
			t.Fatalf("group revocation affected personal content: %v", err)
		}
		if err := service.SetGroupSubscriptionRevoked(fixture.group.Id, false); err != nil {
			t.Fatal(err)
		}
		if _, _, err := gs.GroupContent(fixture.group.ShortCode, "", ""); err != nil {
			t.Fatalf("restored group failed: %v", err)
		}

		// Backup + same-backend restore of the ordered relations, then a new
		// save after restore to verify both relation projection and sequences.
		backupPath, manifest := iv1WriteBackup(t)
		rows, ok := iv1ManifestRows(manifest, "client_inbounds")
		if !ok || rows < 6 {
			t.Fatalf("backup manifest client_inbounds rows=%d ok=%v, want >=6", rows, ok)
		}
		if _, err := database.InspectBackup(backupPath); err != nil {
			t.Fatalf("InspectBackup: %v", err)
		}
		iv1SaveClient(t, "edit", iv1ClientPayload(2, alice.Id, "alice-group", "home", []uint{12}, iv1ExternalLinks()))
		iv1AssertAbsent(t, "pre-restore group plain", iv1GroupPlain(t, gs, fixture.group.ShortCode, ""), "a.example", "b.example")
		if _, err := database.RestoreBackup(backupPath); err != nil {
			t.Fatalf("RestoreBackup: %v", err)
		}
		if got := fmt.Sprint(iv1RelationOrder(t, alice.Id)); got != "[12 10 11]" {
			t.Fatalf("relations after restore = %s, want [12 10 11]", got)
		}
		groupPlain = iv1GroupPlain(t, gs, fixture.group.ShortCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 5 {
			t.Fatalf("post-restore group plain lines=%d want 5:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "post-restore group plain", groupPlain, []string{"c2.example", "a.example", "b.example"})
		iv1AssertExternalPreserved(t, "post-restore group plain", groupPlain)

		iv1SaveClient(t, "new", iv1ClientPayload(3, 0, "after-restore", "after", []uint{12, 10, 11}, nil))
		after := iv1LoadClient(t, "after-restore")
		if after.Id <= alice.Id {
			t.Fatalf("client sequence after restore: new id=%d, restored max=%d", after.Id, alice.Id)
		}
		afterBody, _, err := subSvc.GetSubs("after-restore")
		if err != nil {
			t.Fatalf("post-restore new client legacy plain: %v", err)
		}
		afterPlain := iv1DecodePlain(t, afterBody)
		if lines := iv1NonEmptyLines(afterPlain); len(lines) != 3 {
			t.Fatalf("post-restore new client lines=%d want 3:\n%s", len(lines), afterPlain)
		}
		iv1AssertOrdered(t, "post-restore new client", afterPlain, []string{"c2.example", "a.example", "b.example"})
	})
}

func iv1OldSchemaModels() []any {
	return []any{
		&model.Setting{}, &model.Tls{}, &model.Inbound{}, &model.Outbound{},
		&model.Service{}, &model.Endpoint{}, &model.User{}, &model.Tokens{},
		&model.Stats{}, &model.Client{}, &model.Changes{}, &model.ImportBatch{},
		&model.SubscriptionGroup{}, &model.SubscriptionMember{}, &model.RelayPlan{},
		&model.SubscriptionRelayBinding{},
	}
}

func iv1SeedOldSample(t *testing.T, raw *gorm.DB) {
	t.Helper()
	if err := raw.Create(&model.Setting{Key: "version", Value: config.GetVersion()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Create(&model.Setting{Key: "secret", Value: "iv1-old-secret"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Create(&model.Setting{Key: "subRemarkPrefix", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := raw.Create(&model.Tls{
		Id: 5, Name: "shared-tls",
		Server: json.RawMessage(`{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}`),
		Client: json.RawMessage(`{"enabled":true,"server_name":"tls-v1.example"}`),
	}).Error; err != nil {
		t.Fatal(err)
	}
	oldInbounds := []*model.Inbound{
		{Id: 10, Type: "vless", Tag: "in-a", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"a.example","server_port":443,"remark":"edge-a"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"in-a","server":"a.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`)},
		{Id: 11, Type: "trojan", Tag: "in-b", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"b.example","server_port":8443,"remark":"edge-b"}]`),
			OutJson: json.RawMessage(`{"type":"trojan","tag":"in-b","server":"b.example","server_port":8443,"tls":{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":8443}`)},
		{Id: 12, Type: "vless", Tag: "in-c", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"c.example","server_port":443,"remark":"edge-c"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"in-c","server":"c.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v1.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`)},
	}
	for _, inbound := range oldInbounds {
		if err := raw.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
	}
	uuid := iv1UUID(11)
	oldLinks := []map[string]string{
		{"type": "local", "remark": "in-a", "uri": "vless://stale@stale-old.example:443?security=tls#stale-local"},
		{"type": "external", "remark": "ext1", "uri": "socks://203.0.113.9:1080#ext1"},
		{"type": "external", "remark": "ext2", "uri": "socks://203.0.113.10:1080#ext2"},
	}
	linksJSON, _ := json.Marshal(oldLinks)
	client := &model.Client{
		Id: 1, Name: "alice", Enable: true, Remark: "home",
		Config:   json.RawMessage(`{"vless":{"name":"alice","uuid":"` + uuid + `"},"trojan":{"name":"alice","password":"pw-alice"}}`),
		UUID:     uuid,
		Inbounds: json.RawMessage(`[12,10,11]`),
		Links:    linksJSON,
	}
	if err := raw.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	group := &model.SubscriptionGroup{Id: 1, SubID: "old-group", ShortCode: batchShortCode("old-group"), Name: "Legacy Group"}
	if err := raw.Create(group).Error; err != nil {
		t.Fatal(err)
	}
	member := &model.SubscriptionMember{
		Id: 1, GroupId: 1, ClientId: 1, SubID: "old-member",
		ShortCode: batchShortCode("old-member"),
	}
	if err := raw.Create(member).Error; err != nil {
		t.Fatal(err)
	}
}

func iv1BuildOldSQLite(t *testing.T, dbPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.AutoMigrate(iv1OldSchemaModels()...); err != nil {
		t.Fatalf("old sqlite schema: %v", err)
	}
	iv1SeedOldSample(t, raw)
	sqlDB, err := raw.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestV1IntegrationOldDatabaseUpgradeTwice(t *testing.T) {
	iv1ForEachBackend(t, func(t *testing.T) {
		clearSubscriptionCacheForTest()
		t.Cleanup(clearSubscriptionCacheForTest)

		dbType, err := config.GetDBType()
		if err != nil {
			t.Fatal(err)
		}
		if dbType == config.DBSQLite {
			iv1BuildOldSQLite(t, config.GetDBPath())
		} else {
			raw, err := gorm.Open(postgres.Open(os.Getenv("SUI_DB_DSN")), &gorm.Config{
				Logger: gormlogger.Discard, DisableForeignKeyConstraintWhenMigrating: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := raw.AutoMigrate(iv1OldSchemaModels()...); err != nil {
				t.Fatalf("old postgres schema: %v", err)
			}
			iv1SeedOldSample(t, raw)
			iv1CloseDB(t, raw)
		}

		// First upgrade.
		if dbType == config.DBSQLite {
			if err := migration.MigrateDb(); err != nil {
				t.Fatalf("first MigrateDb: %v", err)
			}
		}
		db := iv1OpenDB(t)
		iv1CloseDB(t, db)

		// Second upgrade/restart must not duplicate relations or replay backfill.
		if dbType == config.DBSQLite {
			if err := migration.MigrateDb(); err != nil {
				t.Fatalf("second MigrateDb: %v", err)
			}
		}
		db = iv1OpenDB(t)
		defer iv1CloseDB(t, db)

		if got := fmt.Sprint(iv1RelationOrder(t, 1)); got != "[12 10 11]" {
			t.Fatalf("old DB relations after two upgrades = %s, want [12 10 11]", got)
		}
		var relationCount int64
		db.Model(&model.ClientInbound{}).Count(&relationCount)
		if relationCount != 3 {
			t.Fatalf("old DB relation rows after two upgrades = %d, want 3", relationCount)
		}
		var marker model.Setting
		if err := db.Where("key = ?", "migration_02a_client_inbounds").First(&marker).Error; err != nil || marker.Value == "" {
			t.Fatalf("02A migration marker missing after upgrade: %+v %v", marker, err)
		}

		groupToken, err := service.RotateGroupSubscriptionToken(1)
		if err != nil {
			t.Fatal(err)
		}
		memberToken, err := service.RotateMemberSubscriptionToken(1)
		if err != nil {
			t.Fatal(err)
		}
		var group model.SubscriptionGroup
		if err := db.First(&group, 1).Error; err != nil {
			t.Fatal(err)
		}
		var member model.SubscriptionMember
		if err := db.First(&member, 1).Error; err != nil {
			t.Fatal(err)
		}
		gs := &GroupSubService{}

		groupPlain := iv1GroupPlain(t, gs, group.ShortCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 5 {
			t.Fatalf("old DB group plain lines=%d want 5 (stale local must be replaced):\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "old DB group plain", groupPlain, []string{"c.example", "a.example", "b.example"})
		iv1AssertAbsent(t, "old DB group plain", groupPlain, "stale-old.example")
		iv1AssertExternalPreserved(t, "old DB group plain", groupPlain)
		if legacy := iv1GroupPlain(t, gs, group.SubID, groupToken); legacy != groupPlain {
			t.Fatalf("old DB legacy group token differs:\nnew=%q\nold=%q", groupPlain, legacy)
		}
		personalPlain := iv1PersonalPlain(t, gs, member.ShortCode, "")
		iv1AssertOrdered(t, "old DB personal plain", personalPlain, []string{"c.example", "a.example", "b.example"})
		iv1AssertAbsent(t, "old DB personal plain", personalPlain, "stale-old.example")
		if legacy := iv1PersonalPlain(t, gs, member.SubID, memberToken); legacy != personalPlain {
			t.Fatalf("old DB legacy personal token differs:\nnew=%q\nold=%q", personalPlain, legacy)
		}
		for label, body := range map[string]string{
			"old DB group json":     iv1GroupDirect(t, gs, group.ShortCode, "", "json"),
			"old DB group clash":    iv1GroupDirect(t, gs, group.ShortCode, "", "clash"),
			"old DB personal json":  iv1PersonalDirect(t, gs, member.ShortCode, "", "json"),
			"old DB personal clash": iv1PersonalDirect(t, gs, member.ShortCode, "", "clash"),
		} {
			iv1AssertOrdered(t, label, body, []string{"c.example", "a.example", "b.example"})
			iv1AssertAbsent(t, label, body, "stale-old.example")
		}

		backupPath, manifest := iv1WriteBackup(t)
		rows, ok := iv1ManifestRows(manifest, "client_inbounds")
		if !ok || rows != 3 {
			t.Fatalf("old DB backup client_inbounds rows=%d ok=%v, want 3", rows, ok)
		}

		// Real edit leaves legacy JSON [12,10,11] behind; the subscription must
		// follow the new relation [10] alone.
		iv1SaveClient(t, "edit", iv1ClientPayload(11, 1, "alice", "home", []uint{10}, iv1ExternalLinks()))
		if got := fmt.Sprint(iv1RelationOrder(t, 1)); got != "[10]" {
			t.Fatalf("edited old DB relations = %s, want [10]", got)
		}
		groupPlain = iv1GroupPlain(t, gs, group.ShortCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 3 {
			t.Fatalf("old DB edited group plain lines=%d want 3:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "old DB edited group plain", groupPlain, []string{"a.example"})
		iv1AssertAbsent(t, "old DB edited group plain", groupPlain, "c.example", "b.example", "stale-old.example")
		iv1AssertOrdered(t, "old DB edited group json", iv1GroupDirect(t, gs, group.ShortCode, "", "json"), []string{"a.example"})
		iv1AssertAbsent(t, "old DB edited group json", iv1GroupDirect(t, gs, group.ShortCode, "", "json"), "c.example", "b.example")

		// Restart after the edit: migration marker must prevent a backfill from
		// resurrecting the old JSON membership.
		iv1CloseDB(t, db)
		db = iv1OpenDB(t)
		if got := fmt.Sprint(iv1RelationOrder(t, 1)); got != "[10]" {
			t.Fatalf("relations after restart = %s, want [10]", got)
		}
		if lines := iv1NonEmptyLines(iv1GroupPlain(t, gs, group.ShortCode, "")); len(lines) != 3 {
			t.Fatalf("restart resurrected legacy JSON membership:\n%s", iv1GroupPlain(t, gs, group.ShortCode, ""))
		}

		// Restore the pre-edit backup: relations and subscription projection
		// must both come back with the original order.
		if _, err := database.RestoreBackup(backupPath); err != nil {
			t.Fatalf("RestoreBackup old DB: %v", err)
		}
		if got := fmt.Sprint(iv1RelationOrder(t, 1)); got != "[12 10 11]" {
			t.Fatalf("old DB relations after restore = %s, want [12 10 11]", got)
		}
		groupPlain = iv1GroupPlain(t, gs, group.ShortCode, "")
		if lines := iv1NonEmptyLines(groupPlain); len(lines) != 5 {
			t.Fatalf("old DB post-restore group plain lines=%d want 5:\n%s", len(lines), groupPlain)
		}
		iv1AssertOrdered(t, "old DB post-restore group plain", groupPlain, []string{"c.example", "a.example", "b.example"})
		iv1AssertAbsent(t, "old DB post-restore group plain", groupPlain, "stale-old.example")
		iv1AssertExternalPreserved(t, "old DB post-restore group plain", groupPlain)

		iv1SaveClient(t, "new", iv1ClientPayload(12, 0, "old-db-after-restore", "after", []uint{12, 10, 11}, nil))
		after := iv1LoadClient(t, "old-db-after-restore")
		if after.Id <= 1 {
			t.Fatalf("old DB sequence after restore: new id=%d", after.Id)
		}
		afterPlainBody, _, err := (&SubService{}).GetSubs("old-db-after-restore")
		if err != nil {
			t.Fatalf("old DB post-restore new client plain: %v", err)
		}
		afterPlain := iv1DecodePlain(t, afterPlainBody)
		if lines := iv1NonEmptyLines(afterPlain); len(lines) != 3 {
			t.Fatalf("old DB post-restore new client lines=%d want 3:\n%s", len(lines), afterPlain)
		}
		iv1AssertOrdered(t, "old DB post-restore new client", afterPlain, []string{"c.example", "a.example", "b.example"})
	})
}

func TestV1IntegrationGroupSQLAndProjection(t *testing.T) {
	iv1ForEachBackend(t, func(t *testing.T) {
		clearSubscriptionCacheForTest()
		t.Cleanup(clearSubscriptionCacheForTest)

		db := iv1OpenDB(t)
		defer iv1CloseDB(t, db)
		iv1SeedInbounds(t, db)

		sizes := []int{8, 40}
		renderSQL := map[int]int64{}
		for _, size := range sizes {
			payloads := make([]map[string]any, 0, size)
			for i := 0; i < size; i++ {
				name := fmt.Sprintf("bulk-%d-%04d", size, i)
				payloads = append(payloads, iv1ClientPayload(1000+size*100+i, 0, name, name, []uint{12, 10, 11}, nil))
			}
			iv1SaveClientsBulk(t, payloads)
			clients := make([]*model.Client, 0, size)
			for i := 0; i < size; i++ {
				clients = append(clients, func() *model.Client {
					c := iv1LoadClient(t, fmt.Sprintf("bulk-%d-%04d", size, i))
					return &c
				}())
			}
			fixture := iv1CreateGroup(t, fmt.Sprintf("grp-bulk-%d", size), fmt.Sprintf("Group Bulk %d", size), clients...)
			gs := &GroupSubService{}
			counter := iv1StartSQLCount(db)
			body, _, err := gs.GroupContent(fixture.groupCode, "", "")
			sqlCount := counter.stop(db)
			if err != nil {
				t.Fatalf("size %d group plain: %v", size, err)
			}
			decoded := iv1DecodePlain(t, body)
			lines := iv1NonEmptyLines(decoded)
			if len(lines) != size*3 {
				t.Fatalf("size %d group plain lines=%d want %d", size, len(lines), size*3)
			}
			if !strings.Contains(lines[0], "c.example") || !strings.Contains(lines[len(lines)-1], "b.example") {
				t.Fatalf("size %d member/order mismatch: first=%q last=%q", size, lines[0], lines[len(lines)-1])
			}
			renderSQL[size] = sqlCount
			t.Logf("size=%d cold_plain_sql=%d lines=%d", size, sqlCount, len(lines))
		}
		if renderSQL[40] > renderSQL[8]+5 {
			t.Fatalf("group render SQL grows per member: size8=%d size40=%d", renderSQL[8], renderSQL[40])
		}
		if renderSQL[40] > 30 {
			t.Fatalf("group render SQL not bounded: size40=%d", renderSQL[40])
		}
	})
}
