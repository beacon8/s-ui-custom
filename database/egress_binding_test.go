package database_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func upgradeOldSample(t *testing.T, backend, dsn string) {
	t.Helper()
	configureBackend(t, backend, dsn)
	if backend == config.DBSQLite {
		if err := migration.MigrateDb(); err != nil {
			t.Fatalf("MigrateDb: %v", err)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB after migrate: %v", err)
		}
	} else {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB: %v", err)
		}
	}
}

func TestOldSampleEgressBindingMigration(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			upgradeOldSample(t, backend, dsn)
			defer closeDB(t)
			db := database.GetDB()
			var bindings []model.ClientEgressBinding
			if err := db.Find(&bindings).Error; err != nil {
				t.Fatal(err)
			}
			if len(bindings) != 1 || bindings[0].ClientId != 1 || bindings[0].OutboundId != 20 {
				t.Fatalf("bindings = %+v, want alice(1)->out-alice(20)", bindings)
			}
			// Verified auto rule removed from stored config; manual rules stay.
			row := model.Setting{}
			if err := db.Where("key = ?", "config").First(&row).Error; err != nil {
				t.Fatal(err)
			}
			var sb struct {
				Route struct {
					Rules []map[string]any `json:"rules"`
				} `json:"route"`
			}
			if err := json.Unmarshal([]byte(row.Value), &sb); err != nil {
				t.Fatal(err)
			}
			if len(sb.Route.Rules) != 3 {
				t.Fatalf("stored rules = %d, want 3 (sniff,hijack,domain): %s", len(sb.Route.Rules), row.Value)
			}
			for _, rule := range sb.Route.Rules {
				if fmt.Sprint(rule["auth_user"]) == "[alice]" {
					t.Fatalf("verified auto rule remained stored: %s", row.Value)
				}
			}
			// Effective config regenerates one managed rule in the same position.
			raw, err := (&service.ConfigService{}).GetConfig("")
			if err != nil {
				t.Fatal(err)
			}
			var eff struct {
				Route struct {
					Rules []map[string]any `json:"rules"`
				} `json:"route"`
			}
			if err := json.Unmarshal(*raw, &eff); err != nil {
				t.Fatal(err)
			}
			if len(eff.Route.Rules) != 4 || fmt.Sprint(eff.Route.Rules[2]["auth_user"]) != "[alice]" || eff.Route.Rules[2]["outbound"] != "out-alice" {
				t.Fatalf("effective rules = %+v", eff.Route.Rules)
			}
			if eff.Route.Rules[3]["domain_suffix"] == nil {
				t.Fatalf("manual rule moved or lost: %+v", eff.Route.Rules)
			}
			// Second upgrade must not duplicate the binding or the marker report.
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal(err)
			}
			var count int64
			database.GetDB().Model(&model.ClientEgressBinding{}).Count(&count)
			if count != 1 {
				t.Fatalf("bindings after restart = %d", count)
			}
			reports, err := database.PreflightDataMigration(database.GetDB())
			if err != nil {
				t.Fatal(err)
			}
			for _, report := range reports {
				for _, c := range report.Conflicts {
					if c.ObjectID == 1 && c.Kind == "manual_route_preserved" {
						t.Fatalf("migrated binding reported as conflict: %+v", c)
					}
				}
			}
		})
	}
}

func TestEgressBindingPreflightListsAmbiguitiesAndKeepsManualRoutes(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			raw := openRawOldDatabase(t, backend, dsn)
			// alice was renamed; the route already names the new user, so the
			// stable import ClientID still proves the binding.
			if err := raw.Model(&model.Client{}).Where("id = ?", 1).Update("name", "alice-renamed").Error; err != nil {
				t.Fatal(err)
			}
			// Rewrite the config with: renamed alice exclusive route, a manual
			// route for a non-import client, a conditional route for bob's
			// import, and a shared outbound used by carol + dave.
			// Keep the baseline sample's explicit final=direct: without it the
			// first outbound (out-alice, id=20) would become the implicit default
			// for unbound users, contradicting this positive case's expectation
			// that alice remains exclusively bound.
			cfg := `{"route":{"final":"direct","rules":[
				{"action":"sniff"},
				{"protocol":["dns"],"action":"hijack-dns"},
				{"auth_user":["alice-renamed"],"action":"route","outbound":"out-alice"},
				{"auth_user":["carol"],"action":"route","outbound":"out-shared"},
				{"auth_user":["dave"],"action":"route","outbound":"out-shared"},
				{"auth_user":["manual-user"],"action":"route","outbound":"out-manual"},
				{"domain_suffix":["split.example"],"action":"route","outbound":"out-bob"}
			]}}`
			if err := raw.Model(&model.Setting{}).Where("key = ?", "config").Update("value", cfg).Error; err != nil {
				t.Fatal(err)
			}
			// client/outbound fixtures
			rows := []any{
				&model.Client{Id: 4, Name: "manual-user", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)},
				&model.Client{Id: 5, Name: "carol", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)},
				&model.Client{Id: 6, Name: "dave", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)},
				&model.Outbound{Id: 22, Type: "socks", Tag: "out-manual", Options: json.RawMessage(`{"server":"203.0.113.22"}`)},
				&model.Outbound{Id: 23, Type: "socks", Tag: "out-bob", Options: json.RawMessage(`{"server":"203.0.113.23"}`)},
				&model.Outbound{Id: 24, Type: "socks", Tag: "out-shared", Options: json.RawMessage(`{"server":"203.0.113.24"}`)},
			}
			for _, row := range rows {
				if err := raw.Create(row).Error; err != nil {
					t.Fatalf("seed %T: %v", row, err)
				}
			}
			// Import batches: bob conditional, carol shared, ghost deleted/reused.
			batches := []*model.ImportBatch{
				{Id: 2, BatchId: "imp-bob", Actor: "admin", IdemKey: "idem-bob", RequestHash: "h", Count: 1, Status: "applied", Request: "{}", Result: `{"items":[{"clientId":2,"clientName":"bob","outboundTag":"out-bob"}]}`},
				{Id: 3, BatchId: "imp-carol", Actor: "admin", IdemKey: "idem-carol", RequestHash: "h", Count: 1, Status: "applied", Request: "{}", Result: `{"items":[{"clientId":5,"clientName":"carol","outboundTag":"out-shared"}]}`},
				{Id: 4, BatchId: "imp-ghost", Actor: "admin", IdemKey: "idem-ghost", RequestHash: "h", Count: 1, Status: "applied", Request: "{}", Result: `{"items":[{"clientId":77,"clientName":"ghost","outboundTag":"out-ghost"}]}`},
			}
			for _, b := range batches {
				if err := raw.Create(b).Error; err != nil {
					t.Fatal(err)
				}
			}
			sqlDB, _ := raw.DB()
			_ = sqlDB.Close()

			configureBackend(t, backend, dsn)
			// Preflight before upgrade on the raw old database needs schema
			// tables; open directly for a report before InitDB migrates.
			rawCheck := openRawOldDatabase(t, backend, dsn)
			// Add the new table only for preflight read by using InitDB? Instead
			// run upgrade and inspect stored conflict list in settings.
			sqlDB, _ = rawCheck.DB()
			_ = sqlDB.Close()
			if backend == config.DBSQLite {
				if err := migration.MigrateDb(); err != nil {
					t.Fatalf("MigrateDb: %v", err)
				}
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatalf("InitDB: %v", err)
				}
			} else {
				if err := database.InitDB(config.GetDBPath()); err != nil {
					t.Fatalf("InitDB: %v", err)
				}
			}
			defer closeDB(t)
			db := database.GetDB()
			var bindings []model.ClientEgressBinding
			if err := db.Find(&bindings).Error; err != nil {
				t.Fatal(err)
			}
			if len(bindings) != 1 || bindings[0].ClientId != 1 || bindings[0].OutboundId != 20 {
				t.Fatalf("only renamed alice should be bound, got %+v", bindings)
			}
			var conflictRow model.Setting
			if err := db.Where("key = ?", "migration_02b_conflicts").First(&conflictRow).Error; err != nil {
				t.Fatalf("conflict list missing: %v", err)
			}
			var conflicts []database.DataConflict
			if err := json.Unmarshal([]byte(conflictRow.Value), &conflicts); err != nil {
				t.Fatalf("conflict list invalid: %v", err)
			}
			kinds := map[string]bool{}
			for _, c := range conflicts {
				kinds[c.Kind] = true
				if c.ObjectID == 0 && c.Kind != "manual_route_preserved" {
					t.Errorf("conflict missing object id: %+v", c)
				}
			}
			for _, want := range []string{"manual_route_preserved", "conditional_or_priority_conflict", "outbound_shared", "client_missing_or_reused"} {
				if !kinds[want] {
					t.Errorf("missing conflict kind %q in %+v", want, conflicts)
				}
			}
			// Manual/conditional/shared rules remain stored byte-equivalent in order.
			row := model.Setting{}
			db.Where("key = ?", "config").First(&row)
			if !strings.Contains(row.Value, `"out-manual"`) || !strings.Contains(row.Value, `"out-shared"`) || !strings.Contains(row.Value, `"out-bob"`) {
				t.Fatalf("manual/ambiguous rules were dropped: %s", row.Value)
			}
			if strings.Contains(row.Value, `"alice-renamed"`) {
				t.Fatalf("verified renamed auto rule not removed: %s", row.Value)
			}
			// Effective config regenerates alice under the new name.
			rawCfg, err := (&service.ConfigService{}).GetConfig("")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(*rawCfg), `"alice-renamed"`) {
				t.Fatalf("renamed managed rule absent from effective config")
			}
		})
	}
}

func TestEgressBindingPreflightRejectsSharedFinalAndEarlierReject(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			raw := openRawOldDatabase(t, backend, dsn)
			cfg := `{"route":{"final":"out-alice","rules":[
				{"action":"sniff"},
				{"protocol":["dns"],"action":"hijack-dns"},
				{"auth_user":["alice"],"action":"route","outbound":"out-alice"},
				{"auth_user":["bob"],"action":"reject"}
			]}}`
			if err := raw.Model(&model.Setting{}).Where("key = ?", "config").Update("value", cfg).Error; err != nil {
				t.Fatal(err)
			}
			// Also add an import for bob whose earlier rule is a reject.
			bobOut := &model.Outbound{Id: 23, Type: "socks", Tag: "out-bob", Options: json.RawMessage(`{"server":"203.0.113.23"}`)}
			if err := raw.Create(bobOut).Error; err != nil {
				t.Fatal(err)
			}
			bobBatch := &model.ImportBatch{Id: 2, BatchId: "imp-bob", Actor: "admin", IdemKey: "idem-bob", RequestHash: "h", Count: 1, Status: "applied", Request: "{}", Result: `{"items":[{"clientId":2,"clientName":"bob","outboundTag":"out-bob"}]}`}
			if err := raw.Create(bobBatch).Error; err != nil {
				t.Fatal(err)
			}
			// Bob's earlier rule is reject, not route to out-bob; exclusive route
			// cannot be proven because the reject applies first.
			sqlDB, _ := raw.DB()
			_ = sqlDB.Close()
			upgradeOldSample(t, backend, dsn)
			defer closeDB(t)
			db := database.GetDB()
			var bindings []model.ClientEgressBinding
			db.Find(&bindings)
			if len(bindings) != 0 {
				t.Fatalf("shared final / earlier reject must not bind: %+v", bindings)
			}
			var row model.Setting
			db.Where("key = ?", "migration_02b_conflicts").First(&row)
			var conflicts []database.DataConflict
			_ = json.Unmarshal([]byte(row.Value), &conflicts)
			kinds := map[string]bool{}
			for _, c := range conflicts {
				kinds[c.Kind] = true
			}
			if !kinds["outbound_shared"] || !kinds["route_override"] {
				t.Fatalf("conflicts = %+v, want outbound_shared and route_override", conflicts)
			}
			var cfgRow model.Setting
			db.Where("key = ?", "config").First(&cfgRow)
			if !strings.Contains(cfgRow.Value, `"out-alice"`) || !strings.Contains(cfgRow.Value, `"reject"`) {
				t.Fatalf("manual/final rules changed: %s", cfgRow.Value)
			}
		})
	}
}

func TestEgressBindingPreflightRejectsImplicitDefaultOutbound(t *testing.T) {
	for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
		t.Run(backend, func(t *testing.T) {
			dsn, _ := buildIsolatedOldSample(t, backend)
			raw := openRawOldDatabase(t, backend, dsn)
			// Remove route.final; out-alice (id 20) is scanned before direct
			// (id 21), so it would become the implicit default.
			cfg := `{"route":{"rules":[
				{"action":"sniff"},
				{"protocol":["dns"],"action":"hijack-dns"},
				{"auth_user":["alice"],"action":"route","outbound":"out-alice"}
			]}}`
			if err := raw.Model(&model.Setting{}).Where("key = ?", "config").Update("value", cfg).Error; err != nil {
				t.Fatal(err)
			}
			sqlDB, _ := raw.DB()
			_ = sqlDB.Close()
			upgradeOldSample(t, backend, dsn)
			defer closeDB(t)
			db := database.GetDB()
			var bindings []model.ClientEgressBinding
			db.Find(&bindings)
			if len(bindings) != 0 {
				t.Fatalf("implicit default bound outbound should not be claimed: %+v", bindings)
			}
			var row model.Setting
			db.Where("key = ?", "migration_02b_conflicts").First(&row)
			var conflicts []database.DataConflict
			_ = json.Unmarshal([]byte(row.Value), &conflicts)
			found := false
			for _, c := range conflicts {
				if c.Kind == "outbound_shared" && c.ObjectID == 1 {
					found = true
				}
			}
			if !found {
				t.Fatalf("implicit default conflict missing: %+v", conflicts)
			}
			var cfgRow model.Setting
			db.Where("key = ?", "config").First(&cfgRow)
			if !strings.Contains(cfgRow.Value, `"out-alice"`) {
				t.Fatalf("auto rule was removed despite implicit default conflict: %s", cfgRow.Value)
			}
		})
	}
}
