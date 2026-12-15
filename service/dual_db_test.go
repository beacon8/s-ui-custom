package service

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func newTestPostgres(t *testing.T) string {
	t.Helper()
	base := os.Getenv("SUI_TEST_PG_DSN")
	if base == "" {
		t.Skip("SUI_TEST_PG_DSN is not set; skipping PostgreSQL test")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL, got %q", base)
	}
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	name := "sui_test_" + hex.EncodeToString(b[:])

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

func forEachBackend(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		t.Setenv("SUI_DB_FOLDER", t.TempDir())
		fn(t)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := newTestPostgres(t)
		t.Setenv("SUI_DB_TYPE", config.DBPostgres)
		t.Setenv("SUI_DB_DSN", dsn)
		fn(t)
	})
}

func closeTestDB(t *testing.T) {
	t.Helper()
	sqlDB, err := database.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestServiceQueriesOnBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		previousCore := corePtr
		corePtr = core.NewCore()
		defer func() { corePtr = previousCore }()
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}

		inbound := &model.Inbound{
			Type: "trojan", Tag: "in-1", Enable: true,
			Addrs:   json.RawMessage(`["0.0.0.0"]`),
			OutJson: json.RawMessage(`{}`),
			Options: json.RawMessage(`{"listen_port":443}`),
		}
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		alice := &model.Client{
			Name: "alice", Enable: true,
			Config:   json.RawMessage(`{"trojan":{"password":"pw-alice"}}`),
			Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id)),
			Links:    json.RawMessage(`[]`),
			MaxConns: 7, IPLimit: 3, UpMbps: 10, DownMbps: 20,
			DynamicDownEnabled: true, DynamicDownThresholdMbps: 5,
		}
		bob := &model.Client{
			Name: "bob", Enable: false,
			Config:   json.RawMessage(`{"trojan":{"password":"pw-bob"}}`),
			Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id)),
			Links:    json.RawMessage(`[]`),
		}
		for _, c := range []*model.Client{alice, bob} {
			if err := db.Create(c).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range []*model.Client{alice, bob} {
			if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
				t.Fatal(err)
			}
		}

		ids, err := clientIDsByInbound(db, inbound.Id)
		if err != nil || len(ids) != 2 {
			t.Fatalf("clientIDsByInbound = %v, %v", ids, err)
		}
		enabledNames, err := clientNamesByInbound(db, inbound.Id, true)
		if err != nil || len(enabledNames) != 1 || enabledNames[0] != "alice" {
			t.Fatalf("clientNamesByInbound(enabled) = %v, %v", enabledNames, err)
		}
		allNames, err := clientNamesByInbound(db, inbound.Id, false)
		if err != nil || len(allNames) != 2 {
			t.Fatalf("clientNamesByInbound(all) = %v, %v", allNames, err)
		}

		inboundSvc := &InboundService{}
		added, err := inboundSvc.addUsers(db, []byte(`{"type":"trojan","tag":"in-1"}`), inbound.Id, "trojan")
		if err != nil {
			t.Fatalf("addUsers: %v", err)
		}
		var addedObj struct {
			Users []map[string]interface{} `json:"users"`
		}
		if err := json.Unmarshal(added, &addedObj); err != nil {
			t.Fatalf("addUsers result: %v", err)
		}
		if len(addedObj.Users) != 1 || addedObj.Users[0]["password"] != "pw-alice" {
			t.Fatalf("addUsers users = %v, want only alice", addedObj.Users)
		}

		inited, err := inboundSvc.initUsers(db, []byte(`{"type":"trojan","tag":"in-1"}`),
			fmt.Sprintf("%d,%d", alice.Id, bob.Id), "trojan")
		if err != nil {
			t.Fatalf("initUsers: %v", err)
		}
		var initedObj struct {
			Users []map[string]interface{} `json:"users"`
		}
		if err := json.Unmarshal(inited, &initedObj); err != nil {
			t.Fatalf("initUsers result: %v", err)
		}
		if len(initedObj.Users) != 1 || initedObj.Users[0]["password"] != "pw-alice" {
			t.Fatalf("initUsers users = %v, want only alice", initedObj.Users)
		}

		enabled, err := inboundSvc.enabledClientNames(db, inbound.Id)
		if err != nil || len(enabled) != 1 {
			t.Fatalf("enabledClientNames = %v, %v", enabled, err)
		}
		if _, ok := enabled["alice"]; !ok {
			t.Fatalf("enabledClientNames = %v, want alice", enabled)
		}

		endpoint := &model.Endpoint{
			Type: "warp", Tag: "ep-1",
			Ext:     json.RawMessage(`{"license_key":"lic-123"}`),
			Options: json.RawMessage(`{}`),
		}
		if err := db.Create(endpoint).Error; err != nil {
			t.Fatal(err)
		}
		license, err := endpointLicenseKey(db, endpoint.Id)
		if err != nil || license != "lic-123" {
			t.Fatalf("endpointLicenseKey = %q, %v", license, err)
		}

		for _, name := range []string{"Beta", "alpha"} {
			if err := db.Create(&model.RelayPlan{
				Name: name, Entries: json.RawMessage(`[]`), CreatedAt: 1, UpdatedAt: 1,
			}).Error; err != nil {
				t.Fatal(err)
			}
		}
		plans, err := ListRelayPlans(db)
		if err != nil || len(plans) != 2 || plans[0].Name != "alpha" || plans[1].Name != "Beta" {
			t.Fatalf("ListRelayPlans = %+v, %v", plans, err)
		}

		for i := 0; i < 2; i++ {
			if err := db.Create(&model.Changes{
				DateTime: int64(i + 1), Actor: "admin", Key: "clients", Action: "new",
				Obj: json.RawMessage(`"alice"`),
			}).Error; err != nil {
				t.Fatal(err)
			}
		}
		changes := (&ConfigService{}).GetChanges("admin", "clients", "10")
		if len(changes) != 2 || changes[0].Id < changes[1].Id {
			t.Fatalf("GetChanges = %+v", changes)
		}

		if _, err := (&UserService{}).AddToken("admin", 0, "for the test"); err != nil {
			t.Fatalf("AddToken: %v", err)
		}
		tokens, err := (&UserService{}).GetUserTokens("admin")
		if err != nil || len(*tokens) != 1 || (*tokens)[0].Token != "****" {
			t.Fatalf("GetUserTokens = %+v, %v", tokens, err)
		}

		maxConns, err := (&ClientService{}).GetMaxConnsMap(db)
		if err != nil || maxConns["alice"] != 7 {
			t.Fatalf("GetMaxConnsMap = %v, %v", maxConns, err)
		}
		ipLimits, err := (&ClientService{}).GetIPLimitMap(db)
		if err != nil || ipLimits["alice"] != 3 {
			t.Fatalf("GetIPLimitMap = %v, %v", ipLimits, err)
		}
		rates, err := (&ClientService{}).GetRateLimitsMap(db)
		if err != nil || rates["alice"].UpMbps != 10 || rates["alice"].DownMbps != 20 {
			t.Fatalf("GetRateLimitsMap = %v, %v", rates, err)
		}
		if _, err := loadDynamicRows(db); err != nil {
			t.Fatalf("loadDynamicRows: %v", err)
		}

		tx := db.Begin()
		if err := upsertStats(tx, []model.Stats{{Resource: "user", Tag: "alice", Direction: true, Traffic: 10}}, 60); err != nil {
			tx.Rollback()
			t.Fatalf("first stats upsert: %v", err)
		}
		if err := upsertStats(tx, []model.Stats{{Resource: "user", Tag: "alice", Direction: true, Traffic: 5}}, 60); err != nil {
			tx.Rollback()
			t.Fatalf("second stats upsert: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var rows []model.Stats
		if err := db.Where("resource = ? AND tag = ?", "user", "alice").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Traffic != 15 {
			t.Fatalf("stats after two upserts = %+v, want one row with traffic 15", rows)
		}
		if _, err := (&StatsService{}).GetStats("user", "alice", 1, 1, 120); err != nil {
			t.Fatalf("GetStats: %v", err)
		}
	})
}
