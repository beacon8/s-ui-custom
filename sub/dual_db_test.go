package sub

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"testing"

	"github.com/alireza0/s-ui/config"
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
	if err != nil || u.Scheme == "" || (u.Host == "" && u.Query().Get("host") == "") {
		t.Fatalf("SUI_TEST_PG_DSN must be a postgres:// URL (TCP host or ?host= socket), got %q", base)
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

func TestSearchMembersOnBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		defer func() {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}()

		client := &model.Client{
			Name: "Alice-User", Enable: true,
			Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
		}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		disabled := &model.Client{
			Name: "Disabled-User", Enable: false,
			Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
		}
		if err := db.Create(disabled).Error; err != nil {
			t.Fatal(err)
		}
		group := &model.SubscriptionGroup{SubID: "g-1", Name: "Group", BatchId: ""}
		if err := db.Create(group).Error; err != nil {
			t.Fatal(err)
		}
		for i, c := range []*model.Client{client, disabled} {
			if err := db.Create(&model.SubscriptionMember{
				GroupId: group.Id, ClientId: c.Id, SubID: fmt.Sprintf("m-%d", i),
			}).Error; err != nil {
				t.Fatal(err)
			}
		}

		svc := &GroupSubService{}
		items, total, err := svc.SearchMembers("alice", "active", 1, 10)
		if err != nil || total != 1 || len(items) != 1 || items[0].GroupName != "Group" {
			t.Fatalf("active search: total=%d items=%+v err=%v", total, items, err)
		}
		_, disabledTotal, err := svc.SearchMembers("", "user_disabled", 1, 10)
		if err != nil || disabledTotal != 1 {
			t.Fatalf("user_disabled total=%d err=%v", disabledTotal, err)
		}
	})
}
