package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// V4 cross-layer integration test for 02D controlled migration + 03D admin
// preflight/confirm. It builds one rich business sample with real service
// save/import/subscription/usage APIs, migrates it through
// DatabaseAdminService with independent empty targets (SQLite->PG and
// PG->SQLite, with and without history stats), mutates the live source after
// preflight to prove the frozen snapshot is migrated, and verifies the target
// by actual rows, explicit-db production readers, and an isolated reopened
// child process using production global-db read paths.

type iv4Sample struct {
	AliceID, UnmanagedID         uint
	ImportedAID, ImportedBID     uint
	ImportedAName, ImportedBName string
	ImportedATag, ImportedBTag   string
	AliceName, UnmanagedName     string
	GroupSubID                   string
	GroupShortCode               string
	GroupToken                   string
	MemberASubID, MemberAShort   string
	MemberAToken                 string
	MemberBSubID, MemberBShort   string
	MemberBToken                 string
	AdminID                      uint
	AdminUsername, AdminPassword string
	Secret                       string
	ConfigJSON                   string
	TLS                          model.Tls
	Inbounds                     []model.Inbound
	Clients                      []model.Client
	Relations                    []model.ClientInbound
	Usage                        map[uint]model.ClientUsage
	Stats                        []model.Stats
	Bindings                     []model.ClientEgressBinding
	Outbounds                    []model.Outbound
	Group                        model.SubscriptionGroup
	Members                      []model.SubscriptionMember
	Tokens                       []model.Tokens
}

func iv4AdminID(t *testing.T, db *gorm.DB) uint {
	t.Helper()
	var user model.User
	if err := db.Where("username = ?", "admin").First(&user).Error; err != nil {
		t.Fatalf("load admin: %v", err)
	}
	return user.Id
}

func iv4SeedRichSample(t *testing.T, db *gorm.DB) *iv4Sample {
	t.Helper()
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	prevCore := corePtr
	prevApply := applyImportCore
	corePtr = nil
	applyImportCore = nil
	t.Cleanup(func() {
		corePtr = prevCore
		applyImportCore = prevApply
	})

	adminID := iv4AdminID(t, db)
	if err := db.Create(&model.Tokens{UserId: adminID, Token: "v4-synthetic-token", Desc: "v4-synthetic", Expiry: 1900000000}).Error; err != nil {
		t.Fatalf("seed synthetic API token: %v", err)
	}
	tls := &model.Tls{
		Id: 5, Name: "v4-tls",
		Server: json.RawMessage(`{"enabled":true,"server_name":"tls-v4.example","alpn":["h2"]}`),
		Client: json.RawMessage(`{"enabled":true,"server_name":"tls-v4.example"}`),
	}
	if err := db.Create(tls).Error; err != nil {
		t.Fatalf("seed tls: %v", err)
	}
	inbounds := []*model.Inbound{
		{Id: 12, Type: "vless", Tag: "in-c", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"c.example","server_port":443,"remark":"edge-c"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"in-c","server":"c.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v4.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`)},
		{Id: 10, Type: "vless", Tag: "in-a", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"a.example","server_port":443,"remark":"edge-a"}]`),
			OutJson: json.RawMessage(`{"type":"vless","tag":"in-a","server":"a.example","server_port":443,"tls":{"enabled":true,"server_name":"tls-v4.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":443}`)},
		{Id: 11, Type: "trojan", Tag: "in-b", Enable: true, TlsId: 5,
			Addrs:   json.RawMessage(`[{"server":"b.example","server_port":8443,"remark":"edge-b"}]`),
			OutJson: json.RawMessage(`{"type":"trojan","tag":"in-b","server":"b.example","server_port":8443,"tls":{"enabled":true,"server_name":"tls-v4.example","alpn":["h2"]}}`),
			Options: json.RawMessage(`{"listen_port":8443}`)},
	}
	for _, inbound := range inbounds {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatalf("seed inbound %d: %v", inbound.Id, err)
		}
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", 11).Update("enable", false).Error; err != nil {
		t.Fatalf("disable inbound 11: %v", err)
	}

	// Real import path for two managed clients, exclusive bindings and group.
	req := iv2ImportRequest(12, "V4", "127.0.0.1:41001:v4u1:v4p1", "127.0.0.1:41002:v4u2:v4p2")
	req.InboundIDs = []uint{10, 12}
	req.ClientDefaults.Links = []ImportLink{{Type: "external", Remark: "import-ext", URI: "socks://203.0.113.40:1080#import-ext"}}
	importRes, ierr := (&ImportService{}).Import(req, "admin", "v4-import", "panel.example")
	if ierr != nil {
		t.Fatalf("import sample: %+v", ierr)
	}
	if importRes.Core.Status != "skipped" || len(importRes.Items) != 2 {
		t.Fatalf("import result = %+v", importRes)
	}
	importedA := importRes.Items[0]
	importedB := importRes.Items[1]

	group, err := LoadSubscriptionGroupBySubID(db, importRes.GroupSubscription.SubscriptionID)
	if err != nil {
		t.Fatalf("load imported group: %v", err)
	}
	members, err := SubscriptionGroupMembers(db, group.Id)
	if err != nil || len(members) != 2 {
		t.Fatalf("load imported members: %v len=%d", err, len(members))
	}
	groupToken, err := RotateGroupSubscriptionToken(group.Id)
	if err != nil {
		t.Fatalf("rotate group token: %v", err)
	}
	if err := db.First(group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	memberTokens := make([]string, len(members))
	for i := range members {
		token, err := RotateMemberSubscriptionToken(members[i].Id)
		if err != nil {
			t.Fatalf("rotate member token: %v", err)
		}
		if err := db.First(&members[i], members[i].Id).Error; err != nil {
			t.Fatal(err)
		}
		memberTokens[i] = token
	}

	// Manual outbound used by a manual conditional rule; shared final=direct.
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := (&OutboundService{}).Save(tx, "new", json.RawMessage(`{"type":"socks","tag":"manual-exit","server":"127.0.0.1","server_port":41003}`)); err != nil {
		tx.Rollback()
		t.Fatalf("create manual outbound: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}

	// Alice via real save with non-sorted relation [12,10,11].
	alice := iv4CreateClient(t, db, "v4-alice", "aaaaaaaa-1111-4111-8111-111111111111", "home", []uint{12, 10, 11}, nil)
	unmanaged := iv4CreateClient(t, db, "v4-unmanaged", "bbbbbbbb-2222-4222-8222-222222222222", "loose", []uint{12, 10, 11}, nil)

	// Deliberately leave stale legacy JSON and stale local links; relation table
	// remains authoritative for online reads and migration.
	staleLinks := `[{"type":"local","remark":"in-a","uri":"vless://stale@stale-old.example:443?security=tls#stale-local"},{"type":"external","remark":"ext1","uri":"socks://203.0.113.9:1080#ext1"},{"type":"external","remark":"ext2","uri":"socks://203.0.113.10:1080#ext2"}]`
	if err := db.Model(&model.Client{}).Where("id = ?", alice.Id).Updates(map[string]any{
		"inbounds": json.RawMessage(`[11]`),
		"links":    json.RawMessage(staleLinks),
		"desc":     "preflight-desc",
	}).Error; err != nil {
		t.Fatalf("seed stale legacy JSON/links: %v", err)
	}

	// Usage lifecycle: total 107/53, baseline 100/50, onlineAt, cycle 1.
	tx = db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := database.ApplyClientUsageDelta(tx, alice.Id, 100, 50, 1700000100); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := database.ResetClientUsage(tx, []uint{alice.Id}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := database.ApplyClientUsageDelta(tx, alice.Id, 7, 3, 1700000200); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := database.ApplyClientUsageDelta(tx, importedA.ClientID, 11, 13, 1700000300); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}

	statsRows := []model.Stats{
		{Resource: "user", Tag: "v4-alice", DateTime: 1700000000, Direction: true, Traffic: 17},
		{Resource: "user", Tag: "v4-alice", DateTime: 1700000000, Direction: false, Traffic: 19},
		{Resource: "inbound", Tag: "in-c", DateTime: 1700000000, Direction: true, Traffic: 5},
	}
	if err := db.Create(&statsRows).Error; err != nil {
		t.Fatalf("seed stats: %v", err)
	}

	// Stored config: shared final=direct + manual rule for unmanaged user.
	cfgRaw, err := (&SettingService{}).GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatalf("default config: %v", err)
	}
	cfg["route"] = map[string]any{
		"final": "direct",
		"rules": []any{
			map[string]any{"action": "sniff"},
			map[string]any{"protocol": []string{"dns"}, "action": "hijack-dns"},
			map[string]any{"auth_user": []string{"v4-unmanaged"}, "domain_suffix": []string{"manual.example"}, "action": "route", "outbound": "manual-exit"},
		},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tx = db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := (&SettingService{}).SaveConfig(tx, cfgBytes); err != nil {
		tx.Rollback()
		t.Fatalf("save sample config: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}

	sample := &iv4Sample{
		AliceID: alice.Id, UnmanagedID: unmanaged.Id,
		ImportedAID: importedA.ClientID, ImportedBID: importedB.ClientID,
		ImportedAName: importedA.ClientName, ImportedBName: importedB.ClientName,
		ImportedATag: importedA.OutboundTag, ImportedBTag: importedB.OutboundTag,
		AliceName: "v4-alice", UnmanagedName: "v4-unmanaged",
		GroupSubID: group.SubID, GroupShortCode: group.ShortCode, GroupToken: groupToken,
		MemberASubID: members[0].SubID, MemberAShort: members[0].ShortCode, MemberAToken: memberTokens[0],
		MemberBSubID: members[1].SubID, MemberBShort: members[1].ShortCode, MemberBToken: memberTokens[1],
		AdminID: adminID,
	}
	var admin model.User
	if err := db.Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	sample.AdminUsername = admin.Username
	sample.AdminPassword = admin.Password
	var secretRow model.Setting
	if err := db.Where("key = ?", "secret").First(&secretRow).Error; err != nil {
		t.Fatal(err)
	}
	sample.Secret = secretRow.Value
	var configRow model.Setting
	if err := db.Where("key = ?", "config").First(&configRow).Error; err != nil {
		t.Fatal(err)
	}
	sample.ConfigJSON = configRow.Value
	if err := db.First(&sample.TLS, 5).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("id").Find(&sample.Inbounds).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("id").Find(&sample.Clients).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("client_id, position").Find(&sample.Relations).Error; err != nil {
		t.Fatal(err)
	}
	ids := make([]uint, 0, len(sample.Clients))
	for _, c := range sample.Clients {
		ids = append(ids, c.Id)
	}
	sample.Usage, err = database.LoadClientUsage(db, ids)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Order("resource, tag, date_time, direction").Find(&sample.Stats).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("client_id").Find(&sample.Bindings).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("id").Find(&sample.Outbounds).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&sample.Group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("id").Find(&sample.Members).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Order("id").Find(&sample.Tokens).Error; err != nil {
		t.Fatal(err)
	}
	return sample
}

func iv4CreateClient(t *testing.T, db *gorm.DB, name, uuid, remark string, inbounds []uint, links []map[string]string) model.Client {
	t.Helper()
	payload := map[string]any{
		"name": name, "enable": true, "remark": remark, "uuid": uuid,
		"config": map[string]any{
			"vless":  map[string]any{"name": name, "uuid": uuid},
			"trojan": map[string]any{"name": name, "password": "pw-" + name},
		},
		"inbounds": inbounds,
		"links":    links,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if _, err := (&ClientService{}).Save(tx, "new", data, "panel.example"); err != nil {
		tx.Rollback()
		t.Fatalf("create client %s: %v", name, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	var row model.Client
	if err := db.Where("name = ?", name).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(uuid) == "" && row.UUID == "" {
		t.Fatalf("client %s has no credential uuid", name)
	}
	return row
}

func iv4MutateSourceAfterPreflight(t *testing.T, db *gorm.DB, sample *iv4Sample) {
	t.Helper()
	// Post-preflight business changes: new client, changed alice desc/usage,
	// and one extra stats row. None may appear in the frozen target.
	iv4CreateClient(t, db, "v4-after-preflight", "cccccccc-3333-4333-8333-333333333333", "after", []uint{10}, nil)
	if err := db.Model(&model.Client{}).Where("id = ?", sample.AliceID).Update("desc", "source-changed-after-preflight").Error; err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := database.ApplyClientUsageDelta(tx, sample.AliceID, 1, 1, 1700000999); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Stats{Resource: "user", Tag: "v4-after-preflight", DateTime: 1700000900, Direction: true, Traffic: 1}).Error; err != nil {
		t.Fatal(err)
	}
}

func iv4JSONEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return strings.TrimSpace(string(a)) == strings.TrimSpace(string(b))
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

func iv4RawJSONEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	if len(bytes.TrimSpace(a)) == 0 || len(bytes.TrimSpace(b)) == 0 {
		return len(bytes.TrimSpace(a)) == 0 && len(bytes.TrimSpace(b)) == 0
	}
	return iv4JSONEqual(t, a, b)
}

func iv4AssertNoMigrationWorkFiles(t *testing.T, dbFolder string) {
	t.Helper()
	root := filepath.Join(dbFolder, migrationWorkDirName)
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("migration staging artifacts left behind: %v", entries)
	}
}

func iv4AssertNoSecrets(t *testing.T, label string, raw []byte, forbidden ...string) {
	t.Helper()
	text := string(raw)
	for _, item := range forbidden {
		if item != "" && strings.Contains(text, item) {
			t.Fatalf("%s leaked %q: %s", label, item, raw)
		}
	}
}

func iv4OpenTarget(t *testing.T, kind, sqlitePath, pgDSN string) *gorm.DB {
	t.Helper()
	var conn *gorm.DB
	var err error
	if kind == "postgres" {
		conn, err = gorm.Open(postgres.Open(pgDSN), &gorm.Config{Logger: gormlogger.Discard})
	} else {
		conn, err = gorm.Open(sqlite.Open(sqlitePath), &gorm.Config{Logger: gormlogger.Discard})
	}
	if err != nil {
		t.Fatalf("open target %s: %v", kind, err)
	}
	return conn
}

func iv4CloseGorm(conn *gorm.DB) {
	if conn == nil {
		return
	}
	if sqlDB, err := conn.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func iv4VerifyTargetState(t *testing.T, targetDB *gorm.DB, sample *iv4Sample, includeHistory bool) {
	t.Helper()
	// clients & IDs/credentials/legacy JSON exact preservation.
	var gotClients []model.Client
	if err := targetDB.Order("id").Find(&gotClients).Error; err != nil {
		t.Fatal(err)
	}
	if len(gotClients) != len(sample.Clients) {
		t.Fatalf("target clients = %d, want preflight %d", len(gotClients), len(sample.Clients))
	}
	for i, exp := range sample.Clients {
		got := gotClients[i]
		if got.Id != exp.Id || got.Name != exp.Name || got.Enable != exp.Enable || got.Remark != exp.Remark ||
			got.Desc != exp.Desc || got.UUID != exp.UUID || got.Volume != exp.Volume || got.Expiry != exp.Expiry ||
			got.MaxConns != exp.MaxConns || got.IPLimit != exp.IPLimit || got.UpMbps != exp.UpMbps || got.DownMbps != exp.DownMbps ||
			got.Up != exp.Up || got.Down != exp.Down || got.TotalUp != exp.TotalUp || got.TotalDown != exp.TotalDown {
			t.Fatalf("target client %d mismatch:\n got=%+v\n exp=%+v", exp.Id, got, exp)
		}
		if !iv4RawJSONEqual(t, got.Config, exp.Config) || !iv4RawJSONEqual(t, got.Links, exp.Links) || !iv4RawJSONEqual(t, got.Inbounds, exp.Inbounds) {
			t.Fatalf("target client %d JSON fields changed: got config=%s links=%s inbounds=%s", exp.Id, got.Config, got.Links, got.Inbounds)
		}
	}
	for _, c := range gotClients {
		if c.Name == "v4-after-preflight" {
			t.Fatal("frozen migration caught up a post-preflight client")
		}
	}

	// Non-sorted relation order and old JSON residue.
	var gotRelations []model.ClientInbound
	if err := targetDB.Order("client_id, position").Find(&gotRelations).Error; err != nil {
		t.Fatal(err)
	}
	if len(gotRelations) != len(sample.Relations) {
		t.Fatalf("target client_inbounds rows = %d, want %d", len(gotRelations), len(sample.Relations))
	}
	for i := range sample.Relations {
		if gotRelations[i] != sample.Relations[i] {
			t.Fatalf("target relation %d = %+v, want %+v", i, gotRelations[i], sample.Relations[i])
		}
	}
	idsOrder, err := LoadClientInboundIDsProjection(targetDB, []uint{sample.AliceID})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(idsOrder[sample.AliceID]) != "[12 10 11]" {
		t.Fatalf("target alice relation projection = %v", idsOrder[sample.AliceID])
	}
	enabled, err := LoadClientInboundProjection(targetDB, []uint{sample.AliceID})
	if err != nil {
		t.Fatal(err)
	}
	enabledIDs := make([]uint, 0, len(enabled[sample.AliceID]))
	for _, in := range enabled[sample.AliceID] {
		enabledIDs = append(enabledIDs, in.Id)
	}
	if fmt.Sprint(enabledIDs) != "[12 10]" {
		t.Fatalf("target enabled inbound projection = %v, want [12 10] (disabled 11 excluded)", enabledIDs)
	}
	proj, err := LoadSubscriptionClientProjection(targetDB, []uint{sample.AliceID})
	if err != nil || len(proj) != 1 {
		t.Fatalf("target subscription projection = %+v %v", proj, err)
	}
	var projectedInboundIDs []uint
	if err := json.Unmarshal(proj[0].Client.Inbounds, &projectedInboundIDs); err != nil || fmt.Sprint(projectedInboundIDs) != "[12 10]" {
		t.Fatalf("target subscription client Inbounds = %s (%v)", proj[0].Client.Inbounds, err)
	}
	if proj[0].Client.Up != 7 || proj[0].Client.Down != 3 || proj[0].Client.TotalUp != 100 || proj[0].Client.TotalDown != 50 || proj[0].Client.OnlineAt != 1700000200 {
		t.Fatalf("target alice projected usage = %+v", proj[0].Client)
	}
	for _, in := range proj[0].Inbounds {
		if in.Id == 11 {
			t.Fatal("disabled inbound 11 appeared in target subscription inbounds")
		}
	}

	// Usage lifecycle values.
	gotUsage, err := database.LoadClientUsage(targetDB, keysOfUsage(sample.Usage))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotUsage, sample.Usage) {
		t.Fatalf("target client_usage = %+v, want %+v", gotUsage, sample.Usage)
	}
	aliceUsage := gotUsage[sample.AliceID]
	if aliceUsage.TotalUp != 107 || aliceUsage.TotalDown != 53 || aliceUsage.BaseUp != 100 || aliceUsage.BaseDown != 50 || aliceUsage.OnlineAt != 1700000200 || aliceUsage.Cycle != 1 {
		t.Fatalf("target alice usage = %+v", aliceUsage)
	}

	// Inbounds/TLS/outbounds/bindings/config/admin credentials.
	var gotInbounds []model.Inbound
	if err := targetDB.Order("id").Find(&gotInbounds).Error; err != nil {
		t.Fatal(err)
	}
	if len(gotInbounds) != len(sample.Inbounds) {
		t.Fatalf("target inbounds = %d, want %d", len(gotInbounds), len(sample.Inbounds))
	}
	for i, exp := range sample.Inbounds {
		got := gotInbounds[i]
		if got.Id != exp.Id || got.Type != exp.Type || got.Tag != exp.Tag || got.Enable != exp.Enable || got.TlsId != exp.TlsId ||
			!iv4RawJSONEqual(t, got.Addrs, exp.Addrs) || !iv4RawJSONEqual(t, got.OutJson, exp.OutJson) || !iv4RawJSONEqual(t, got.Options, exp.Options) {
			t.Fatalf("target inbound %d changed:\n got=%+v\n exp=%+v", exp.Id, got, exp)
		}
	}
	var gotTLS model.Tls
	if err := targetDB.First(&gotTLS, 5).Error; err != nil {
		t.Fatal(err)
	}
	if gotTLS.Id != sample.TLS.Id || gotTLS.Name != sample.TLS.Name ||
		!iv4RawJSONEqual(t, gotTLS.Server, sample.TLS.Server) || !iv4RawJSONEqual(t, gotTLS.Client, sample.TLS.Client) {
		t.Fatalf("target TLS changed: got=%+v want=%+v", gotTLS, sample.TLS)
	}
	var gotOutbounds []model.Outbound
	if err := targetDB.Order("id").Find(&gotOutbounds).Error; err != nil {
		t.Fatal(err)
	}
	if len(gotOutbounds) != len(sample.Outbounds) {
		t.Fatalf("target outbounds = %d, want %d", len(gotOutbounds), len(sample.Outbounds))
	}
	for i, exp := range sample.Outbounds {
		got := gotOutbounds[i]
		if got.Id != exp.Id || got.Type != exp.Type || got.Tag != exp.Tag || !iv4RawJSONEqual(t, got.Options, exp.Options) {
			t.Fatalf("target outbound %d changed: got=%+v want=%+v", exp.Id, got, exp)
		}
	}
	var gotBindings []model.ClientEgressBinding
	if err := targetDB.Order("client_id").Find(&gotBindings).Error; err != nil {
		t.Fatal(err)
	}
	if len(gotBindings) != len(sample.Bindings) {
		t.Fatalf("target bindings = %d, want %d", len(gotBindings), len(sample.Bindings))
	}
	for i := range sample.Bindings {
		if gotBindings[i] != sample.Bindings[i] {
			t.Fatalf("target binding %d = %+v, want %+v", i, gotBindings[i], sample.Bindings[i])
		}
	}
	var cfgRow, secretRow model.Setting
	if err := targetDB.Where("key = ?", "config").First(&cfgRow).Error; err != nil {
		t.Fatal(err)
	}
	if !iv4JSONEqual(t, []byte(cfgRow.Value), []byte(sample.ConfigJSON)) {
		t.Fatalf("target stored config changed:\n got=%s\n want=%s", cfgRow.Value, sample.ConfigJSON)
	}
	if err := targetDB.Where("key = ?", "secret").First(&secretRow).Error; err != nil {
		t.Fatal(err)
	}
	if secretRow.Value != sample.Secret {
		t.Fatal("target settings secret changed; subscription tokens would break")
	}
	var admin model.User
	if err := targetDB.Where("username = ?", sample.AdminUsername).First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if admin.Id != sample.AdminID || admin.Password != sample.AdminPassword {
		t.Fatalf("target admin credentials changed: %+v", admin)
	}
	var gotTokens []model.Tokens
	if err := targetDB.Order("id").Find(&gotTokens).Error; err != nil {
		t.Fatal(err)
	}
	if len(gotTokens) != len(sample.Tokens) {
		t.Fatalf("target synthetic API tokens = %d, want %d", len(gotTokens), len(sample.Tokens))
	}
	for i := range sample.Tokens {
		if gotTokens[i].Id != sample.Tokens[i].Id || gotTokens[i].UserId != sample.Tokens[i].UserId ||
			gotTokens[i].Token != sample.Tokens[i].Token || gotTokens[i].Desc != sample.Tokens[i].Desc || gotTokens[i].Expiry != sample.Tokens[i].Expiry {
			t.Fatalf("target API token %d changed: got=%+v want=%+v", i, gotTokens[i], sample.Tokens[i])
		}
	}

	// Stats include/exclude branches.
	var gotStats []model.Stats
	if err := targetDB.Order("resource, tag, date_time, direction").Find(&gotStats).Error; err != nil {
		t.Fatal(err)
	}
	if includeHistory {
		if len(gotStats) != len(sample.Stats) {
			t.Fatalf("target stats rows = %d, want %d", len(gotStats), len(sample.Stats))
		}
		for i := range sample.Stats {
			if gotStats[i].Resource != sample.Stats[i].Resource || gotStats[i].Tag != sample.Stats[i].Tag ||
				gotStats[i].DateTime != sample.Stats[i].DateTime || gotStats[i].Direction != sample.Stats[i].Direction ||
				gotStats[i].Traffic != sample.Stats[i].Traffic {
				t.Fatalf("target stats %d = %+v, want %+v", i, gotStats[i], sample.Stats[i])
			}
		}
	} else if len(gotStats) != 0 {
		t.Fatalf("exclude-history target stats rows = %d, want 0", len(gotStats))
	}

	// Production explicit-db subscription readers on target.
	targetGroup, err := LoadSubscriptionGroupBySubID(targetDB, sample.GroupSubID)
	if err != nil {
		t.Fatalf("target group missing: %v", err)
	}
	if targetGroup.Id != sample.Group.Id || targetGroup.ShortCode != sample.GroupShortCode || targetGroup.TokenEnc != sample.Group.TokenEnc || targetGroup.Name != sample.Group.Name {
		t.Fatalf("target group changed: %+v", targetGroup)
	}
	if _, err := LoadSubscriptionGroupForAccess(targetDB, sample.GroupShortCode, ""); err != nil {
		t.Fatalf("target group short code access: %v", err)
	}
	if _, err := LoadSubscriptionGroupForAccess(targetDB, sample.GroupSubID, sample.GroupToken); err != nil {
		t.Fatalf("target group legacy token access: %v", err)
	}
	if _, err := LoadSubscriptionGroupForAccess(targetDB, sample.GroupSubID, "bad-token"); err == nil {
		t.Fatal("target group accepted bad token")
	}
	targetMemberA, err := LoadSubscriptionMemberForAccess(targetDB, sample.MemberAShort, "")
	if err != nil {
		t.Fatalf("target member short access: %v", err)
	}
	if targetMemberA.Id != sample.Members[0].Id || targetMemberA.SubID != sample.MemberASubID || targetMemberA.ShortCode != sample.MemberAShort || targetMemberA.TokenEnc != sample.Members[0].TokenEnc {
		t.Fatalf("target member A changed: %+v", targetMemberA)
	}
	if _, err := LoadSubscriptionMemberForAccess(targetDB, sample.MemberASubID, sample.MemberAToken); err != nil {
		t.Fatalf("target member legacy token access: %v", err)
	}
	if _, err := LoadSubscriptionMemberForAccess(targetDB, sample.MemberBShort, ""); err != nil {
		t.Fatalf("target member B short access: %v", err)
	}
	groupBatch, err := LoadSubscriptionGroupBatch(targetDB, targetGroup)
	if err != nil {
		t.Fatalf("target group batch: %v", err)
	}
	if len(groupBatch.Clients) != 2 || groupBatch.Clients[0].Name != sample.ImportedAName || groupBatch.Clients[1].Name != sample.ImportedBName {
		t.Fatalf("target group batch clients = %+v", groupBatch.Clients)
	}
	if groupBatch.Clients[0].Up != 11 || groupBatch.Clients[0].Down != 13 || groupBatch.Clients[0].OnlineAt != 1700000300 {
		t.Fatalf("target group batch imported usage = %+v", groupBatch.Clients[0])
	}
	memberBatch, err := LoadSubscriptionMemberBatch(targetDB, targetMemberA)
	if err != nil || len(memberBatch.Clients) != 1 || memberBatch.Clients[0].Name != sample.ImportedAName {
		t.Fatalf("target member batch = %+v err=%v", memberBatch, err)
	}
	settings, err := LoadSubscriptionSettingsSnapshot(targetDB)
	if err != nil {
		t.Fatal(err)
	}
	aliceLinks := SubscriptionLinksForClient(proj[0].Client, proj[0].Inbounds, settings.ProjectionHostname(), settings.RemarkPrefix)
	var uris []string
	for _, link := range aliceLinks {
		uris = append(uris, link.Uri)
	}
	joinedLinks := strings.Join(uris, "\n")
	if strings.Contains(joinedLinks, "stale-old.example") || strings.Contains(joinedLinks, "b.example") {
		t.Fatalf("target alice links kept stale local/disabled inbound: %s", joinedLinks)
	}
	for _, marker := range []string{"c.example", "a.example", "ext1", "ext2"} {
		if !strings.Contains(joinedLinks, marker) {
			t.Fatalf("target alice links missing %q: %s", marker, joinedLinks)
		}
	}
	if strings.Index(joinedLinks, "c.example") > strings.Index(joinedLinks, "a.example") ||
		strings.Index(joinedLinks, "a.example") > strings.Index(joinedLinks, "ext1") ||
		strings.Index(joinedLinks, "ext1") > strings.Index(joinedLinks, "ext2") {
		t.Fatalf("target alice link order changed: %s", joinedLinks)
	}
	// Imported managed clients keep their disabled-inbound/filtered projection
	// and subscription links usable from target.
	for _, c := range groupBatch.Clients {
		inbounds := groupBatch.InboundsByClient[c.Id]
		if len(inbounds) != 2 || inbounds[0].Id != 10 || inbounds[1].Id != 12 {
			t.Fatalf("target imported client %s inbounds = %+v", c.Name, inbounds)
		}
		links := SubscriptionLinksForClient(c, inbounds, settings.ProjectionHostname(), settings.RemarkPrefix)
		joined := strings.Join(linkURIs(links), "\n")
		if len(links) == 0 || !strings.Contains(joined, "a.example") || !strings.Contains(joined, "import-ext") {
			t.Fatalf("target imported client %s links unusable: %+v", c.Name, links)
		}
	}
}

func keysOfUsage(m map[uint]model.ClientUsage) []uint {
	ids := make([]uint, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func linkURIs(links []SubscriptionLink) []string {
	out := make([]string, 0, len(links))
	for _, l := range links {
		out = append(out, l.Uri)
	}
	return out
}

func iv4VerifySequenceAfterReopen(t *testing.T, targetKind, sqlitePath, pgDSN string, sample *iv4Sample) {
	t.Helper()
	targetDB := iv4OpenTarget(t, targetKind, sqlitePath, pgDSN)
	defer iv4CloseGorm(targetDB)
	maxClient, maxInbound, maxGroup := uint(0), uint(0), uint(0)
	for _, c := range sample.Clients {
		if c.Id > maxClient {
			maxClient = c.Id
		}
	}
	for _, in := range sample.Inbounds {
		if in.Id > maxInbound {
			maxInbound = in.Id
		}
	}
	if sample.Group.Id > maxGroup {
		maxGroup = sample.Group.Id
	}
	probeClient := &model.Client{
		Name: "v4-seq-probe", Enable: true,
		Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
	}
	if err := targetDB.Create(probeClient).Error; err != nil {
		t.Fatalf("target client sequence probe: %v", err)
	}
	if probeClient.Id <= maxClient {
		t.Fatalf("target client sequence reused/rolled back: probe id=%d max=%d", probeClient.Id, maxClient)
	}
	probeInbound := &model.Inbound{
		Type: "socks", Tag: "v4-seq-inbound", Enable: true,
		Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1}`),
	}
	if err := targetDB.Create(probeInbound).Error; err != nil {
		t.Fatalf("target inbound sequence probe: %v", err)
	}
	if probeInbound.Id <= maxInbound {
		t.Fatalf("target inbound sequence reused/rolled back: probe id=%d max=%d", probeInbound.Id, maxInbound)
	}
	probeGroup := &model.SubscriptionGroup{SubID: "v4-seq-group", Name: "seq-probe"}
	if err := targetDB.Create(probeGroup).Error; err != nil {
		t.Fatalf("target subscription group sequence probe: %v", err)
	}
	if probeGroup.Id <= maxGroup {
		t.Fatalf("target subscription group sequence reused/rolled back: probe id=%d max=%d", probeGroup.Id, maxGroup)
	}
}

type iv4HelperExpect struct {
	AliceID               uint     `json:"aliceId"`
	UnmanagedID           uint     `json:"unmanagedId"`
	ImportedAID           uint     `json:"importedAId"`
	ImportedBID           uint     `json:"importedBId"`
	AliceName             string   `json:"aliceName"`
	UnmanagedName         string   `json:"unmanagedName"`
	ImportedAName         string   `json:"importedAName"`
	ImportedBName         string   `json:"importedBName"`
	ImportedATag          string   `json:"importedATag"`
	ImportedBTag          string   `json:"importedBTag"`
	GroupSubID            string   `json:"groupSubId"`
	GroupShortCode        string   `json:"groupShortCode"`
	GroupToken            string   `json:"groupToken"`
	MemberASubID          string   `json:"memberASubId"`
	MemberAShortCode      string   `json:"memberAShortCode"`
	MemberAToken          string   `json:"memberAToken"`
	MemberBSubID          string   `json:"memberBSubId"`
	MemberBShortCode      string   `json:"memberBShortCode"`
	MemberBToken          string   `json:"memberBToken"`
	IncludeHistory        bool     `json:"includeHistory"`
	ExpectedStats         int64    `json:"expectedStats"`
	ExpectedGroupNames    []string `json:"expectedGroupNames"`
	ExpectedEnabledAlice  []uint   `json:"expectedEnabledAlice"`
	ExpectedRelationAlice []uint   `json:"expectedRelationAlice"`
}

type iv4ObservedClient struct {
	ID        uint            `json:"id"`
	Name      string          `json:"name"`
	Remark    string          `json:"remark"`
	Desc      string          `json:"desc"`
	Up        int64           `json:"up"`
	Down      int64           `json:"down"`
	TotalUp   int64           `json:"totalUp"`
	TotalDown int64           `json:"totalDown"`
	OnlineAt  int64           `json:"onlineAt"`
	Inbounds  json.RawMessage `json:"inbounds"`
	Links     json.RawMessage `json:"links"`
	Config    json.RawMessage `json:"config"`
}

type iv4HelperObserved struct {
	Alice                  iv4ObservedClient            `json:"alice"`
	Unmanaged              iv4ObservedClient            `json:"unmanaged"`
	ImportedA              iv4ObservedClient            `json:"importedA"`
	ImportedB              iv4ObservedClient            `json:"importedB"`
	EffectiveConfig        string                       `json:"effectiveConfig"`
	Addresses              map[string]OutboundAddress   `json:"addresses"`
	AliceInboundIDs        []uint                       `json:"aliceInboundIds"`
	AliceEnabledInboundIDs []uint                       `json:"aliceEnabledInboundIds"`
	AliceLinks             []SubscriptionLink           `json:"aliceLinks"`
	GroupShortAccess       bool                         `json:"groupShortAccess"`
	GroupLegacyAccess      bool                         `json:"groupLegacyAccess"`
	MemberShortAccess      bool                         `json:"memberShortAccess"`
	MemberLegacyAccess     bool                         `json:"memberLegacyAccess"`
	GroupBatchNames        []string                     `json:"groupBatchNames"`
	GroupBatchInbounds     map[uint][]uint              `json:"groupBatchInbounds"`
	GroupBatchUsage        map[string]iv4ObservedClient `json:"groupBatchUsage"`
	MemberBatchName        string                       `json:"memberBatchName"`
	StatsCount             int64                        `json:"statsCount"`
}

func iv4ObserveClient(t *testing.T, id uint) iv4ObservedClient {
	t.Helper()
	list, err := (&ClientService{}).Get(strconv.FormatUint(uint64(id), 10))
	if err != nil || len(*list) != 1 {
		t.Fatalf("ClientService.Get(%d): %v %v", id, list, err)
	}
	c := (*list)[0]
	return iv4ObservedClient{
		ID: c.Id, Name: c.Name, Remark: c.Remark, Desc: c.Desc,
		Up: c.Up, Down: c.Down, TotalUp: c.TotalUp, TotalDown: c.TotalDown, OnlineAt: c.OnlineAt,
		Inbounds: c.Inbounds, Links: c.Links, Config: c.Config,
	}
}

// TestIntegrationV402DTargetReopenHelper is the isolated-process reopen reader
// used by TestIntegrationV402DMigrationCrossLayer. It only runs when invoked
// by the parent test with SUI_V4_TARGET_HELPER=1.
func TestIntegrationV402DTargetReopenHelper(t *testing.T) {
	if os.Getenv("SUI_V4_TARGET_HELPER") != "1" {
		return
	}
	expectPath := os.Getenv("SUI_V4_TARGET_EXPECT")
	outPath := os.Getenv("SUI_V4_TARGET_OUT")
	expectBytes, err := os.ReadFile(expectPath)
	if err != nil {
		t.Fatalf("read expectation: %v", err)
	}
	var expect iv4HelperExpect
	if err := json.Unmarshal(expectBytes, &expect); err != nil {
		t.Fatalf("parse expectation: %v", err)
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("reopen target InitDB: %v", err)
	}
	if _, err := (&SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("reopen GetAllSetting: %v", err)
	}
	db := database.GetDB()
	obs := iv4HelperObserved{
		Alice:     iv4ObserveClient(t, expect.AliceID),
		Unmanaged: iv4ObserveClient(t, expect.UnmanagedID),
		ImportedA: iv4ObserveClient(t, expect.ImportedAID),
		ImportedB: iv4ObserveClient(t, expect.ImportedBID),
	}
	rawCfg, err := (&ConfigService{}).GetConfig("")
	if err != nil {
		t.Fatalf("reopen GetConfig: %v", err)
	}
	obs.EffectiveConfig = string(*rawCfg)
	addrResp, err := (&OutboundAddressService{}).GetOutboundAddresses([]string{expect.UnmanagedName, expect.ImportedAName, expect.ImportedBName})
	if err != nil {
		t.Fatalf("reopen GetOutboundAddresses: %v", err)
	}
	obs.Addresses = addrResp.Users
	order, err := LoadClientInboundIDsProjection(db, []uint{expect.AliceID})
	if err != nil {
		t.Fatal(err)
	}
	obs.AliceInboundIDs = order[expect.AliceID]
	enabled, err := LoadClientInboundProjection(db, []uint{expect.AliceID})
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range enabled[expect.AliceID] {
		obs.AliceEnabledInboundIDs = append(obs.AliceEnabledInboundIDs, in.Id)
	}
	settings, err := LoadSubscriptionSettingsSnapshot(db)
	if err != nil {
		t.Fatal(err)
	}
	aliceProj, err := LoadSubscriptionClientProjection(db, []uint{expect.AliceID})
	if err != nil || len(aliceProj) != 1 {
		t.Fatalf("reopen alice projection = %+v %v", aliceProj, err)
	}
	obs.AliceLinks = SubscriptionLinksForClient(aliceProj[0].Client, aliceProj[0].Inbounds, settings.ProjectionHostname(), settings.RemarkPrefix)
	group, err := LoadSubscriptionGroupForAccess(db, expect.GroupShortCode, "")
	obs.GroupShortAccess = err == nil && group != nil && group.SubID == expect.GroupSubID
	legacyGroup, err := LoadSubscriptionGroupForAccess(db, expect.GroupSubID, expect.GroupToken)
	obs.GroupLegacyAccess = err == nil && legacyGroup != nil && legacyGroup.SubID == expect.GroupSubID
	member, err := LoadSubscriptionMemberForAccess(db, expect.MemberAShortCode, "")
	obs.MemberShortAccess = err == nil && member != nil && member.SubID == expect.MemberASubID
	legacyMember, err := LoadSubscriptionMemberForAccess(db, expect.MemberASubID, expect.MemberAToken)
	obs.MemberLegacyAccess = err == nil && legacyMember != nil && legacyMember.SubID == expect.MemberASubID
	if group == nil {
		t.Fatal("reopen group access failed")
	}
	batch, err := LoadSubscriptionGroupBatch(db, group)
	if err != nil {
		t.Fatalf("reopen LoadSubscriptionGroupBatch: %v", err)
	}
	obs.GroupBatchInbounds = map[uint][]uint{}
	obs.GroupBatchUsage = map[string]iv4ObservedClient{}
	for _, c := range batch.Clients {
		obs.GroupBatchNames = append(obs.GroupBatchNames, c.Name)
		ids := make([]uint, 0)
		for _, in := range batch.InboundsByClient[c.Id] {
			ids = append(ids, in.Id)
		}
		obs.GroupBatchInbounds[c.Id] = ids
		obs.GroupBatchUsage[c.Name] = iv4ObservedClient{
			ID: c.Id, Name: c.Name, Up: c.Up, Down: c.Down, TotalUp: c.TotalUp, TotalDown: c.TotalDown, OnlineAt: c.OnlineAt,
			Inbounds: c.Inbounds, Links: c.Links, Config: c.Config,
		}
	}
	if member != nil {
		mbatch, err := LoadSubscriptionMemberBatch(db, member)
		if err != nil || len(mbatch.Clients) != 1 {
			t.Fatalf("reopen member batch = %+v err=%v", mbatch, err)
		}
		obs.MemberBatchName = mbatch.Clients[0].Name
	}
	var statsCount int64
	if err := db.Model(&model.Stats{}).Count(&statsCount).Error; err != nil {
		t.Fatal(err)
	}
	obs.StatsCount = statsCount
	encoded, err := json.Marshal(obs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func iv4CommandEnv(overrides map[string]string) []string {
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, item := range os.Environ() {
		key := item
		if idx := strings.IndexByte(item, '='); idx >= 0 {
			key = item[:idx]
		}
		if _, replaced := overrides[key]; replaced {
			continue
		}
		env = append(env, item)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

func iv4RunReopenHelper(t *testing.T, targetKind, sqlitePath, pgDSN string, sample *iv4Sample, includeHistory bool) iv4HelperObserved {
	t.Helper()
	helperDir := t.TempDir()
	outPath := filepath.Join(helperDir, "observed.json")
	expectPath := filepath.Join(helperDir, "expect.json")
	expect := iv4HelperExpect{
		AliceID: sample.AliceID, UnmanagedID: sample.UnmanagedID,
		ImportedAID: sample.ImportedAID, ImportedBID: sample.ImportedBID,
		AliceName: sample.AliceName, UnmanagedName: sample.UnmanagedName,
		ImportedAName: sample.ImportedAName, ImportedBName: sample.ImportedBName,
		ImportedATag: sample.ImportedATag, ImportedBTag: sample.ImportedBTag,
		GroupSubID: sample.GroupSubID, GroupShortCode: sample.GroupShortCode, GroupToken: sample.GroupToken,
		MemberASubID: sample.MemberASubID, MemberAShortCode: sample.MemberAShort, MemberAToken: sample.MemberAToken,
		MemberBSubID: sample.MemberBSubID, MemberBShortCode: sample.MemberBShort, MemberBToken: sample.MemberBToken,
		IncludeHistory: includeHistory, ExpectedGroupNames: []string{sample.ImportedAName, sample.ImportedBName},
		ExpectedRelationAlice: []uint{12, 10, 11}, ExpectedEnabledAlice: []uint{12, 10},
	}
	if includeHistory {
		expect.ExpectedStats = int64(len(sample.Stats))
	}
	expectBytes, _ := json.Marshal(expect)
	if err := os.WriteFile(expectPath, expectBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	overrides := map[string]string{
		"SUI_V4_TARGET_HELPER": "1",
		"SUI_V4_TARGET_EXPECT": expectPath,
		"SUI_V4_TARGET_OUT":    outPath,
		"SUI_DB_FOLDER":        helperDir,
		"SUI_DB_ENV_FILE":      filepath.Join(helperDir, "absent.env"),
	}
	if targetKind == "postgres" {
		overrides["SUI_DB_TYPE"] = config.DBPostgres
		overrides["SUI_DB_DSN"] = pgDSN
	} else {
		overrides["SUI_DB_TYPE"] = ""
		overrides["SUI_DB_DSN"] = ""
		data, err := os.ReadFile(sqlitePath)
		if err != nil {
			t.Fatalf("copy SQLite target for reopen: %v", err)
		}
		copyPath := filepath.Join(helperDir, config.GetName()+".db")
		if err := os.WriteFile(copyPath, data, 0o600); err != nil {
			t.Fatalf("write SQLite target copy: %v", err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestIntegrationV402DTargetReopenHelper$")
	cmd.Env = iv4CommandEnv(overrides)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("target reopen helper failed: %v\n%s", err, output)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read reopen helper output: %v", err)
	}
	var obs iv4HelperObserved
	if err := json.Unmarshal(raw, &obs); err != nil {
		t.Fatalf("parse reopen helper output: %v\n%s", err, raw)
	}
	return obs
}

func iv4AssertReopenObserved(t *testing.T, obs iv4HelperObserved, sample *iv4Sample, includeHistory bool) {
	t.Helper()
	if obs.Alice.ID != sample.AliceID || obs.Alice.Name != sample.AliceName || obs.Alice.Desc != "preflight-desc" ||
		obs.Alice.Up != 7 || obs.Alice.Down != 3 || obs.Alice.TotalUp != 100 || obs.Alice.TotalDown != 50 || obs.Alice.OnlineAt != 1700000200 {
		t.Fatalf("reopened alice projection = %+v", obs.Alice)
	}
	var aliceInbounds []uint
	if err := json.Unmarshal(obs.Alice.Inbounds, &aliceInbounds); err != nil || fmt.Sprint(aliceInbounds) != "[12 10 11]" {
		t.Fatalf("reopened admin alice inbounds = %s (%v), want all relation order [12 10 11] (old JSON ignored)", obs.Alice.Inbounds, err)
	}
	if fmt.Sprint(obs.AliceInboundIDs) != "[12 10 11]" || fmt.Sprint(obs.AliceEnabledInboundIDs) != "[12 10]" {
		t.Fatalf("reopened alice relation/enabled = %v / %v", obs.AliceInboundIDs, obs.AliceEnabledInboundIDs)
	}
	if obs.ImportedA.ID != sample.ImportedAID || obs.ImportedA.Name != sample.ImportedAName ||
		obs.ImportedA.Up != 11 || obs.ImportedA.Down != 13 || obs.ImportedA.OnlineAt != 1700000300 {
		t.Fatalf("reopened imported A projection = %+v", obs.ImportedA)
	}
	if obs.ImportedB.ID != sample.ImportedBID || obs.ImportedB.Name != sample.ImportedBName || obs.ImportedB.Up != 0 || obs.ImportedB.Down != 0 {
		t.Fatalf("reopened imported B projection = %+v", obs.ImportedB)
	}
	if obs.Unmanaged.ID != sample.UnmanagedID || obs.Unmanaged.Up != 0 || obs.Unmanaged.Down != 0 {
		t.Fatalf("reopened unmanaged projection = %+v", obs.Unmanaged)
	}
	// Effective config and routing/address behavior on the reopened target.
	var eff map[string]any
	if err := json.Unmarshal([]byte(obs.EffectiveConfig), &eff); err != nil {
		t.Fatalf("reopened effective config JSON: %v", err)
	}
	route, _ := eff["route"].(map[string]any)
	if final, _ := route["final"].(string); final != "direct" {
		t.Fatalf("reopened effective final = %q, want direct", final)
	}
	rulesAny, _ := route["rules"].([]any)
	manualFound := false
	for _, rawRule := range rulesAny {
		rule, _ := rawRule.(map[string]any)
		if rule == nil {
			continue
		}
		if rule["outbound"] == "manual-exit" && fmt.Sprint(rule["auth_user"]) == "[v4-unmanaged]" {
			manualFound = true
		}
	}
	if !manualFound {
		t.Fatalf("reopened effective route lost manual rule: %+v", rulesAny)
	}
	outboundsAny, _ := eff["outbounds"].([]any)
	outTags := map[string]bool{}
	for _, rawOut := range outboundsAny {
		out, _ := rawOut.(map[string]any)
		if out == nil {
			continue
		}
		tag, _ := out["tag"].(string)
		outTags[tag] = true
	}
	for _, tag := range []string{"direct", sample.ImportedATag, sample.ImportedBTag, "manual-exit"} {
		if !outTags[tag] {
			t.Fatalf("reopened effective outbounds missing %q: %v", tag, outTags)
		}
	}
	unmanagedAddr := obs.Addresses[sample.UnmanagedName]
	if unmanagedAddr.Status != OutboundAddressStatusSplit || len(unmanagedAddr.Candidates) != 2 ||
		unmanagedAddr.Candidates[0].Outbound != "manual-exit" || unmanagedAddr.Candidates[1].Outbound != "direct" {
		t.Fatalf("reopened unmanaged address = %+v, want split manual-exit/direct", unmanagedAddr)
	}
	if a := obs.Addresses[sample.ImportedAName]; a.Status != OutboundAddressStatusOK || a.Reason != OutboundAddressReasonBinding || a.Outbound != sample.ImportedATag || a.Address != "127.0.0.1" {
		t.Fatalf("reopened imported A address = %+v", a)
	}
	if b := obs.Addresses[sample.ImportedBName]; b.Status != OutboundAddressStatusOK || b.Reason != OutboundAddressReasonBinding || b.Outbound != sample.ImportedBTag || b.Address != "127.0.0.1" {
		t.Fatalf("reopened imported B address = %+v", b)
	}
	// Subscription credentials, member access and group batch.
	if !obs.GroupShortAccess || !obs.GroupLegacyAccess || !obs.MemberShortAccess || !obs.MemberLegacyAccess {
		t.Fatalf("reopened subscription access flags = shortG:%v legacyG:%v shortM:%v legacyM:%v",
			obs.GroupShortAccess, obs.GroupLegacyAccess, obs.MemberShortAccess, obs.MemberLegacyAccess)
	}
	if fmt.Sprint(obs.GroupBatchNames) != fmt.Sprint([]string{sample.ImportedAName, sample.ImportedBName}) {
		t.Fatalf("reopened group batch names = %v", obs.GroupBatchNames)
	}
	if obs.MemberBatchName != sample.ImportedAName {
		t.Fatalf("reopened member batch name = %q", obs.MemberBatchName)
	}
	usageA := obs.GroupBatchUsage[sample.ImportedAName]
	if usageA.Up != 11 || usageA.Down != 13 || usageA.OnlineAt != 1700000300 {
		t.Fatalf("reopened group batch imported A usage = %+v", usageA)
	}
	if ids := obs.GroupBatchInbounds[sample.ImportedAID]; fmt.Sprint(ids) != "[10 12]" {
		t.Fatalf("reopened group batch imported A inbounds = %v, want [10 12]", ids)
	}
	var aliceLinkURIs []string
	for _, l := range obs.AliceLinks {
		aliceLinkURIs = append(aliceLinkURIs, l.Uri)
	}
	joinedLinks := strings.Join(aliceLinkURIs, "\n")
	for _, marker := range []string{"c.example", "a.example", "ext1", "ext2"} {
		if !strings.Contains(joinedLinks, marker) {
			t.Fatalf("reopened alice links missing %q: %s", marker, joinedLinks)
		}
	}
	if strings.Contains(joinedLinks, "stale-old.example") || strings.Contains(joinedLinks, "b.example") {
		t.Fatalf("reopened alice links leaked stale/disabled entries: %s", joinedLinks)
	}
	if strings.Index(joinedLinks, "c.example") > strings.Index(joinedLinks, "a.example") ||
		strings.Index(joinedLinks, "a.example") > strings.Index(joinedLinks, "ext1") ||
		strings.Index(joinedLinks, "ext1") > strings.Index(joinedLinks, "ext2") {
		t.Fatalf("reopened alice link order wrong: %s", joinedLinks)
	}
	expectedStats := int64(0)
	if includeHistory {
		expectedStats = int64(len(sample.Stats))
	}
	if obs.StatsCount != expectedStats {
		t.Fatalf("reopened stats count = %d, want %d", obs.StatsCount, expectedStats)
	}
}

func TestIntegrationV402DMigrationCrossLayer(t *testing.T) {
	if os.Getenv("SUI_TEST_PG_DSN") == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping V4 PG/SQLite cross-layer migration")
	}
	for _, direction := range []string{"sqlite_to_postgres", "postgres_to_sqlite"} {
		for _, includeHistory := range []bool{true, false} {
			name := fmt.Sprintf("%s_history_%t", direction, includeHistory)
			t.Run(name, func(t *testing.T) {
				var sourceDir string
				var sourceDB *gorm.DB
				var sourceKind, sourceDSN string
				var targetKind, targetDSN string
				targetDir := t.TempDir()

				if direction == "sqlite_to_postgres" {
					sourceDir = t.TempDir()
					t.Setenv("SUI_DB_TYPE", "")
					t.Setenv("SUI_DB_DSN", "")
					t.Setenv("SUI_DB_ENV_FILE", filepath.Join(sourceDir, "absent.env"))
					t.Setenv("SUI_DB_FOLDER", sourceDir)
					sourceKind = config.DBSQLite
					sourceDSN = ""
					targetKind = "postgres"
					targetDSN = newTestPostgres(t)
					t.Setenv(MigrationTargetDSNEnv, targetDSN)
				} else {
					sourceDSN = newTestPostgres(t)
					sourceDir = t.TempDir()
					t.Setenv("SUI_DB_TYPE", config.DBPostgres)
					t.Setenv("SUI_DB_DSN", sourceDSN)
					t.Setenv("SUI_DB_ENV_FILE", filepath.Join(sourceDir, "absent.env"))
					t.Setenv("SUI_DB_FOLDER", sourceDir)
					sourceKind = config.DBPostgres
					targetKind = "sqlite"
					t.Setenv(MigrationTargetDSNEnv, "")
				}
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatalf("source InitDB: %v", err)
				}
				sourceDB = database.GetDB()
				t.Cleanup(func() {
					if db := database.GetDB(); db != nil {
						if sqlDB, err := db.DB(); err == nil {
							_ = sqlDB.Close()
						}
					}
				})

				sample := iv4SeedRichSample(t, sourceDB)
				preflightActionID := sample.AdminID
				svc := &DatabaseAdminService{}

				// Preflight on the frozen source snapshot; target must be absent/empty.
				view, err := svc.PreflightMigration(MigrationPreflightRequest{
					ActorID: preflightActionID, SourceKind: "snapshot", TargetKind: targetKind, IncludeHistory: includeHistory,
				})
				if err != nil {
					t.Fatalf("PreflightMigration: %v", err)
				}
				if !view.Valid || view.MigrationID == "" || view.TargetID == "" {
					t.Fatalf("preflight view = %+v", view)
				}
				if !view.SnapshotMigration || view.AutoSwitch || view.AutoCatchUp || view.SourceWriteStopMeasured || !view.OfflineSwitchRequired {
					t.Fatalf("preflight flags = %+v", view)
				}
				if view.SourceType != sourceKind || view.TargetType != targetKind {
					t.Fatalf("preflight engines = %s -> %s, want %s -> %s", view.SourceType, view.TargetType, sourceKind, targetKind)
				}
				if includeHistory {
					if len(view.Excluded) != 0 {
						t.Fatalf("include-history excluded = %v", view.Excluded)
					}
				} else if len(view.Excluded) != 1 || view.Excluded[0] != "stats" {
					t.Fatalf("exclude-history excluded = %v, want [stats]", view.Excluded)
				}
				viewRaw, _ := json.Marshal(view)
				iv4AssertNoSecrets(t, "preflight", viewRaw,
					sourceDir, targetDir, migrationTargetRoot(), migrationWorkRoot(), targetDSN, "postgres://", "confirmToken", "targetDisplay")

				targetSQLitePath := ""
				if targetKind == "sqlite" {
					targetSQLitePath = migrationTargetPathForID(view.TargetID)
					if _, statErr := os.Stat(targetSQLitePath); !os.IsNotExist(statErr) {
						t.Fatalf("SQLite target exists before confirmation: %v", statErr)
					}
				} else {
					emptyDB := iv4OpenTarget(t, "postgres", "", targetDSN)
					var tableCount int64
					if err := emptyDB.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public'").Scan(&tableCount).Error; err != nil {
						iv4CloseGorm(emptyDB)
						t.Fatal(err)
					}
					iv4CloseGorm(emptyDB)
					if tableCount != 0 {
						t.Fatalf("PG target not empty before confirmation: %d tables", tableCount)
					}
				}

				// Source changes after preflight must not be caught up by confirm.
				iv4MutateSourceAfterPreflight(t, sourceDB, sample)
				var sourceClientsAfterMutation int64
				sourceDB.Model(&model.Client{}).Count(&sourceClientsAfterMutation)
				if sourceClientsAfterMutation != int64(len(sample.Clients)+1) {
					t.Fatalf("source post-preflight client count = %d", sourceClientsAfterMutation)
				}
				var sourceStatsAfterMutation int64
				sourceDB.Model(&model.Stats{}).Count(&sourceStatsAfterMutation)
				if sourceStatsAfterMutation != int64(len(sample.Stats)+1) {
					t.Fatalf("source post-preflight stats count = %d", sourceStatsAfterMutation)
				}

				result, err := svc.ConfirmMigration(preflightActionID, view.MigrationID)
				if err != nil {
					t.Fatalf("ConfirmMigration: %v (result=%+v)", err, result)
				}
				if result == nil || result.Status != "success" || !result.Verified || result.TargetMayHaveChanged ||
					result.SourceWriteStopMeasured || !result.OfflineSwitchRequired || result.AutoSwitch || result.AutoCatchUp ||
					result.TargetID != view.TargetID || result.TargetType != targetKind {
					t.Fatalf("confirm result = %+v", result)
				}
				if !includeHistory && (len(result.Excluded) != 1 || result.Excluded[0] != "stats") {
					t.Fatalf("exclude-history result excluded = %v", result.Excluded)
				}
				resultRaw, _ := json.Marshal(result)
				iv4AssertNoSecrets(t, "result", resultRaw,
					sourceDir, targetDir, targetSQLitePath, targetDSN, "postgres://", "confirmToken", "targetDisplay", "safetyBackup", migrationWorkRoot(), migrationTargetRoot())
				iv4AssertNoMigrationWorkFiles(t, sourceDir)
				if _, err := svc.ConfirmMigration(preflightActionID, view.MigrationID); err == nil {
					t.Fatal("repeated confirmation accepted")
				}
				if err := svc.CancelMigration(preflightActionID, view.MigrationID); err == nil {
					t.Fatal("cancel after confirm accepted")
				}

				// Active DB/env unchanged; source still holds the post-preflight change.
				if gotType, err := config.GetDBType(); err != nil || gotType != sourceKind {
					t.Fatalf("active DB type switched/changed: %q err=%v", gotType, err)
				}
				if gotDSN, err := config.GetDBDSN(); err != nil || gotDSN != sourceDSN {
					t.Fatalf("active DB DSN switched/changed: err=%v", err)
				}
				if database.GetDB() != sourceDB {
					t.Fatal("active database connection was replaced by migration")
				}
				var afterPreflightOnSource int64
				sourceDB.Model(&model.Client{}).Where("name = ?", "v4-after-preflight").Count(&afterPreflightOnSource)
				if afterPreflightOnSource != 1 {
					t.Fatalf("active source lost post-preflight client: count=%d", afterPreflightOnSource)
				}
				var sourceAlice model.Client
				if err := sourceDB.First(&sourceAlice, sample.AliceID).Error; err != nil || sourceAlice.Desc != "source-changed-after-preflight" {
					t.Fatalf("active source alice desc = %q err=%v", sourceAlice.Desc, err)
				}
				var sourceStatsAfterConfirm int64
				sourceDB.Model(&model.Stats{}).Count(&sourceStatsAfterConfirm)
				if sourceStatsAfterConfirm != int64(len(sample.Stats)+1) {
					t.Fatalf("source stats changed during migration: %d", sourceStatsAfterConfirm)
				}

				// SQLite target file mode and actual target content.
				if targetKind == "sqlite" {
					info, err := os.Stat(targetSQLitePath)
					if err != nil {
						t.Fatalf("managed SQLite target missing: %v", err)
					}
					if info.Mode().Perm() != 0o600 {
						t.Fatalf("managed SQLite target mode = %o, want 0600", info.Mode().Perm())
					}
				}
				targetDB := iv4OpenTarget(t, targetKind, targetSQLitePath, targetDSN)
				iv4VerifyTargetState(t, targetDB, sample, includeHistory)
				iv4CloseGorm(targetDB)

				// Reopen target in an independent child process and read with
				// production global-db service paths.
				obs := iv4RunReopenHelper(t, targetKind, targetSQLitePath, targetDSN, sample, includeHistory)
				iv4AssertReopenObserved(t, obs, sample, includeHistory)

				// IDs/sequences survive target reopen and advance for new rows.
				iv4VerifySequenceAfterReopen(t, targetKind, targetSQLitePath, targetDSN, sample)
			})
		}
	}
}
