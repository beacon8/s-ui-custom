package database_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	updateBindingClientRefMessage   = "client_egress_bindings: client_id does not exist"
	updateBindingOutboundRefMessage = "client_egress_bindings: outbound_id does not exist"
	updateClientParentRefMessage    = "clients: id is referenced by client_egress_bindings"
	updateOutboundParentRefMessage  = "outbounds: id is referenced by client_egress_bindings"
)

var updateNewSQLiteTriggers = []string{
	"trg_client_egress_bindings_client_update",
	"trg_client_egress_bindings_outbound_update",
	"trg_clients_update_client_egress_bindings",
	"trg_outbounds_update_client_egress_bindings",
}

var updateOldSQLiteTriggers = []string{
	"trg_client_inbounds_client_insert",
	"trg_client_inbounds_inbound_insert",
	"trg_client_inbounds_client_update",
	"trg_client_inbounds_inbound_update",
	"trg_clients_delete_client_inbounds",
	"trg_inbounds_delete_client_inbounds",
	"trg_client_egress_bindings_client_insert",
	"trg_client_egress_bindings_outbound_insert",
	"trg_clients_delete_client_egress_bindings",
	"trg_outbounds_delete_client_egress_bindings",
	"trg_client_usage_client_insert",
	"trg_clients_delete_client_usage",
}

const (
	updateRefBindingClient   = "binding-client"
	updateRefBindingOutbound = "binding-outbound"
	updateRefClientParent    = "client-parent"
	updateRefOutboundParent  = "outbound-parent"
)

type updateState struct {
	Clients   []model.Client
	Outbounds []model.Outbound
	Bindings  []model.ClientEgressBinding
	Usages    []model.ClientUsage
	Settings  []model.Setting
}

type updateOrphanFixture struct {
	client          model.Client
	outbound        model.Outbound
	binding         model.ClientEgressBinding
	missingClientID uint
	missingOutbound uint
}

func updateBackend(t *testing.T) string {
	t.Helper()
	dbType, err := config.GetDBType()
	if err != nil {
		t.Fatal("resolve test database backend failed")
	}
	return dbType
}

func openEgressUpdateDB(t *testing.T) *gorm.DB {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal("InitDB failed")
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	return database.GetDB()
}

func closeEgressUpdateDB(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	if db == nil {
		t.Fatal("database is not open")
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal("database handle unavailable")
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal("close database failed")
	}
}

func withEgressUpdateSQLite(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	fn(t)
}

func seedEgressUpdateRows(t *testing.T, db *gorm.DB, clients, outbounds int) ([]model.Client, []model.Outbound) {
	t.Helper()
	clientRows := make([]model.Client, 0, clients)
	for i := 0; i < clients; i++ {
		row := model.Client{
			Name: fmt.Sprintf("update-client-%d", i+1), Enable: true,
			Config:   json.RawMessage(`{}`),
			Inbounds: json.RawMessage(`[]`),
			Links:    json.RawMessage(`[]`),
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal("seed client failed")
		}
		clientRows = append(clientRows, row)
	}
	outboundRows := make([]model.Outbound, 0, outbounds)
	for i := 0; i < outbounds; i++ {
		row := model.Outbound{
			Type: "socks", Tag: fmt.Sprintf("update-outbound-%d", i+1),
			Options: json.RawMessage(`{}`),
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal("seed outbound failed")
		}
		outboundRows = append(outboundRows, row)
	}
	return clientRows, outboundRows
}

func createEgressUpdateBinding(t *testing.T, db *gorm.DB, clientID, outboundID uint) model.ClientEgressBinding {
	t.Helper()
	row := model.ClientEgressBinding{ClientId: clientID, OutboundId: outboundID, CreatedAt: 0}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal("seed binding failed")
	}
	return row
}

func snapshotEgressUpdateState(t *testing.T, db *gorm.DB) updateState {
	t.Helper()
	var state updateState
	if err := db.Order("id asc").Find(&state.Clients).Error; err != nil {
		t.Fatal("snapshot clients failed")
	}
	if err := db.Order("id asc").Find(&state.Outbounds).Error; err != nil {
		t.Fatal("snapshot outbounds failed")
	}
	if err := db.Order("client_id asc, outbound_id asc").Find(&state.Bindings).Error; err != nil {
		t.Fatal("snapshot bindings failed")
	}
	if err := db.Order("client_id asc").Find(&state.Usages).Error; err != nil {
		t.Fatal("snapshot usages failed")
	}
	if err := db.Order("id asc").Find(&state.Settings).Error; err != nil {
		t.Fatal("snapshot settings failed")
	}
	return state
}

func requireSameEgressUpdateState(t *testing.T, before, after updateState, label string) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("database state changed after %s", label)
	}
}

func orphanBindingCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var count int64
	err := db.Raw(`SELECT COUNT(*) FROM client_egress_bindings b LEFT JOIN clients c ON c.id = b.client_id LEFT JOIN outbounds o ON o.id = b.outbound_id WHERE c.id IS NULL OR o.id IS NULL`).Scan(&count).Error
	if err != nil {
		t.Fatal("orphan query failed")
	}
	return count
}

func requireReferenceProtection(t *testing.T, backend string, err error, kind string) {
	t.Helper()
	if err == nil {
		t.Fatal("reference-breaking update was accepted")
	}
	switch backend {
	case config.DBPostgres:
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatal("rejection was not a PostgreSQL protocol error")
		}
		if pgErr.Code != "23503" {
			t.Fatalf("rejection was not PostgreSQL foreign-key protection (sqlstate=%s)", pgErr.Code)
		}
		want := "fk_client_egress_bindings_client"
		if kind == updateRefBindingOutbound || kind == updateRefOutboundParent {
			want = "fk_client_egress_bindings_outbound"
		}
		if pgErr.ConstraintName != want {
			t.Fatalf("foreign-key rejection came from unexpected constraint (constraint=%s)", pgErr.ConstraintName)
		}
	case config.DBSQLite:
		var want string
		switch kind {
		case updateRefBindingClient:
			want = updateBindingClientRefMessage
		case updateRefBindingOutbound:
			want = updateBindingOutboundRefMessage
		case updateRefClientParent:
			want = updateClientParentRefMessage
		case updateRefOutboundParent:
			want = updateOutboundParentRefMessage
		default:
			t.Fatal("unknown reference kind")
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatal("rejection was not the SQLite reference trigger")
		}
	default:
		t.Fatal("unknown test backend")
	}
}

func requireUniqueViolation(t *testing.T, backend string, err error, which string) {
	t.Helper()
	if err == nil {
		t.Fatal("unique-conflict update was accepted")
	}
	switch backend {
	case config.DBPostgres:
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
			t.Fatal("rejection was not PostgreSQL unique protection")
		}
		want := "idx_client_egress_bindings_outbound"
		if which == "client" {
			want = "client_egress_bindings_pkey"
		}
		if pgErr.ConstraintName != want {
			t.Fatal("unique rejection came from unexpected constraint")
		}
	case config.DBSQLite:
		want := "UNIQUE constraint failed: client_egress_bindings.outbound_id"
		if which == "client" {
			want = "UNIQUE constraint failed: client_egress_bindings.client_id"
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatal("rejection was not SQLite unique constraint")
		}
	default:
		t.Fatal("unknown test backend")
	}
}

func setEgressUpdateSetting(t *testing.T, db *gorm.DB, key, value string) {
	t.Helper()
	var row model.Setting
	res := db.Where("key = ?", key).Limit(1).Find(&row)
	if res.Error != nil {
		t.Fatal("read setting failed")
	}
	if res.RowsAffected == 0 {
		if err := db.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
			t.Fatal("create setting failed")
		}
		return
	}
	if err := db.Model(&model.Setting{}).Where("id = ?", row.Id).Update("value", value).Error; err != nil {
		t.Fatal("update setting failed")
	}
}

func seedEgressUpdateOrphanFixture(t *testing.T, db *gorm.DB) updateOrphanFixture {
	t.Helper()
	clients, outbounds := seedEgressUpdateRows(t, db, 1, 1)
	binding := createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)
	return updateOrphanFixture{
		client: clients[0], outbound: outbounds[0], binding: binding,
		missingClientID: clients[0].Id + 1000000,
		missingOutbound: outbounds[0].Id + 1000000,
	}
}

func TestEgressBindingUpdateRejectsOrphanUpdates(t *testing.T) {
	type orphanCase struct {
		name       string
		sqliteOnly bool
		kind       string
		query      func(fx updateOrphanFixture) (string, []any)
	}
	cases := []orphanCase{
		{
			name: "binding-client-id-to-missing", kind: updateRefBindingClient,
			query: func(fx updateOrphanFixture) (string, []any) {
				return "UPDATE client_egress_bindings SET client_id = ? WHERE client_id = ?", []any{fx.missingClientID, fx.binding.ClientId}
			},
		},
		{
			name: "binding-outbound-id-to-missing", kind: updateRefBindingOutbound,
			query: func(fx updateOrphanFixture) (string, []any) {
				return "UPDATE client_egress_bindings SET outbound_id = ? WHERE client_id = ?", []any{fx.missingOutbound, fx.binding.ClientId}
			},
		},
		{
			name: "clients-id-bound-parent", kind: updateRefClientParent,
			query: func(fx updateOrphanFixture) (string, []any) {
				return "UPDATE clients SET id = ? WHERE id = ?", []any{fx.missingClientID, fx.client.Id}
			},
		},
		{
			name: "outbounds-id-bound-parent", kind: updateRefOutboundParent,
			query: func(fx updateOrphanFixture) (string, []any) {
				return "UPDATE outbounds SET id = ? WHERE id = ?", []any{fx.missingOutbound, fx.outbound.Id}
			},
		},
	}
	for _, alias := range []string{"rowid", "_rowid_", "oid"} {
		alias := alias
		cases = append(cases,
			orphanCase{
				name: "sqlite-clients-" + alias + "-alias", sqliteOnly: true, kind: updateRefClientParent,
				query: func(fx updateOrphanFixture) (string, []any) {
					return fmt.Sprintf("UPDATE clients SET %s = ? WHERE id = ?", alias), []any{fx.missingClientID, fx.client.Id}
				},
			},
			orphanCase{
				name: "sqlite-outbounds-" + alias + "-alias", sqliteOnly: true, kind: updateRefOutboundParent,
				query: func(fx updateOrphanFixture) (string, []any) {
					return fmt.Sprintf("UPDATE outbounds SET %s = ? WHERE id = ?", alias), []any{fx.missingOutbound, fx.outbound.Id}
				},
			},
			orphanCase{
				name: "sqlite-binding-client-" + alias + "-alias", sqliteOnly: true, kind: updateRefBindingClient,
				query: func(fx updateOrphanFixture) (string, []any) {
					return fmt.Sprintf("UPDATE client_egress_bindings SET %s = ? WHERE client_id = ?", alias), []any{fx.missingClientID, fx.binding.ClientId}
				},
			},
		)
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			runCase := func(t *testing.T) {
				if tc.sqliteOnly {
					withEgressUpdateSQLite(t, func(t *testing.T) {
						runEgressOrphanCase(t, tc.name, tc.kind, tc.query)
					})
					return
				}
				forEachBackend(t, func(t *testing.T) {
					runEgressOrphanCase(t, tc.name, tc.kind, tc.query)
				})
			}
			runCase(t)
		})
	}
}

func runEgressOrphanCase(t *testing.T, name, kind string, buildQuery func(fx updateOrphanFixture) (string, []any)) {
	t.Helper()
	backend := updateBackend(t)
	db := openEgressUpdateDB(t)
	fx := seedEgressUpdateOrphanFixture(t, db)
	before := snapshotEgressUpdateState(t, db)
	beforeOrphans := orphanBindingCount(t, db)
	query, args := buildQuery(fx)
	err := db.Exec(query, args...).Error
	if err == nil {
		after := snapshotEgressUpdateState(t, db)
		afterOrphans := orphanBindingCount(t, db)
		t.Logf("ORPHAN_CHECK backend=%s case=%s rejected=false orphan_count=%d state_changed=%v", backend, name, afterOrphans, !reflect.DeepEqual(before, after))
		t.Errorf("orphan-producing update was accepted")
		return
	}
	requireReferenceProtection(t, backend, err, kind)
	after := snapshotEgressUpdateState(t, db)
	requireSameEgressUpdateState(t, before, after, "rejected orphan update")
	afterOrphans := orphanBindingCount(t, db)
	if afterOrphans != beforeOrphans {
		t.Fatalf("orphan count changed after rejected update: before=%d after=%d", beforeOrphans, afterOrphans)
	}
	t.Logf("ORPHAN_CHECK backend=%s case=%s rejected=true orphan_count=%d state_unchanged=true", backend, name, afterOrphans)
}

func TestEgressBindingUpdateAllowsLegitimateChangesAndCascades(t *testing.T) {
	t.Run("legal-rebind", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			backend := updateBackend(t)
			db := openEgressUpdateDB(t)
			clients, outbounds := seedEgressUpdateRows(t, db, 2, 2)
			createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)
			if err := db.Exec("UPDATE client_egress_bindings SET client_id = ? WHERE client_id = ?", clients[1].Id, clients[0].Id).Error; err != nil {
				t.Fatal("legal client rebind was rejected")
			}
			var rebound model.ClientEgressBinding
			if err := db.Where("client_id = ?", clients[1].Id).First(&rebound).Error; err != nil || rebound.OutboundId != outbounds[0].Id {
				t.Fatal("legal client rebind state mismatch")
			}
			if err := db.Exec("UPDATE client_egress_bindings SET outbound_id = ? WHERE client_id = ?", outbounds[1].Id, clients[1].Id).Error; err != nil {
				t.Fatal("legal outbound rebind was rejected")
			}
			var straggler int64
			db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", clients[0].Id).Count(&straggler)
			if straggler != 0 {
				t.Fatal("old client binding remained after rebind")
			}
			if err := db.Where("client_id = ?", clients[1].Id).First(&rebound).Error; err != nil || rebound.OutboundId != outbounds[1].Id {
				t.Fatal("legal outbound rebind state mismatch")
			}
			if orphanBindingCount(t, db) != 0 {
				t.Fatal("legal rebind produced orphan binding")
			}
			t.Logf("REBIND_CHECK backend=%s client_rebind=true outbound_rebind=true orphan_count=0", backend)
		})
	})

	t.Run("unique-conflict", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			backend := updateBackend(t)
			db := openEgressUpdateDB(t)
			clients, outbounds := seedEgressUpdateRows(t, db, 2, 2)
			createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)
			createEgressUpdateBinding(t, db, clients[1].Id, outbounds[1].Id)
			before := snapshotEgressUpdateState(t, db)
			err := db.Exec("UPDATE client_egress_bindings SET outbound_id = ? WHERE client_id = ?", outbounds[1].Id, clients[0].Id).Error
			requireUniqueViolation(t, backend, err, "outbound")
			requireSameEgressUpdateState(t, before, snapshotEgressUpdateState(t, db), "outbound unique conflict")
			err = db.Exec("UPDATE client_egress_bindings SET client_id = ? WHERE client_id = ?", clients[1].Id, clients[0].Id).Error
			requireUniqueViolation(t, backend, err, "client")
			requireSameEgressUpdateState(t, before, snapshotEgressUpdateState(t, db), "client primary-key conflict")
			t.Logf("UNIQUE_CHECK backend=%s outbound_conflict=true client_conflict=true state_unchanged=true", backend)
		})
	})

	t.Run("unrelated-fields", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			backend := updateBackend(t)
			db := openEgressUpdateDB(t)
			clients, outbounds := seedEgressUpdateRows(t, db, 1, 1)
			createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)
			if err := db.Create(&model.ClientUsage{ClientId: clients[0].Id}).Error; err != nil {
				t.Fatal("seed client usage failed")
			}
			setEgressUpdateSetting(t, db, "config", `{"route":{"final":"direct","rules":[]}}`)
			if err := db.Exec("UPDATE clients SET remark = ?, total_up = ? WHERE id = ?", "update-remark", 42, clients[0].Id).Error; err != nil {
				t.Fatal("client remark/count update was rejected")
			}
			if err := db.Exec("UPDATE client_usage SET total_up = ?, total_down = ? WHERE client_id = ?", 111, 222, clients[0].Id).Error; err != nil {
				t.Fatal("client usage count update was rejected")
			}
			if err := db.Exec("UPDATE settings SET value = ? WHERE key = ?", `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`, "config").Error; err != nil {
				t.Fatal("settings config update was rejected")
			}
			if err := db.Exec("UPDATE outbounds SET tag = ? WHERE id = ?", "update-outbound-renamed", outbounds[0].Id).Error; err != nil {
				t.Fatal("outbound non-id update was rejected")
			}
			if err := db.Exec("UPDATE clients SET id = id WHERE id = ?", clients[0].Id).Error; err != nil {
				t.Fatal("clients id=id update was rejected")
			}
			if err := db.Exec("UPDATE outbounds SET id = id WHERE id = ?", outbounds[0].Id).Error; err != nil {
				t.Fatal("outbounds id=id update was rejected")
			}
			if err := db.Exec("UPDATE client_egress_bindings SET client_id = client_id, outbound_id = outbound_id, created_at = created_at + 1 WHERE client_id = ?", clients[0].Id).Error; err != nil {
				t.Fatal("binding id=id update was rejected")
			}
			var storedClient model.Client
			if err := db.First(&storedClient, clients[0].Id).Error; err != nil || storedClient.Remark != "update-remark" || storedClient.TotalUp != 42 {
				t.Fatal("client unrelated fields not stored")
			}
			var storedUsage model.ClientUsage
			if err := db.Where("client_id = ?", clients[0].Id).First(&storedUsage).Error; err != nil || storedUsage.TotalUp != 111 || storedUsage.TotalDown != 222 {
				t.Fatal("usage count fields not stored")
			}
			var storedSetting model.Setting
			if err := db.Where("key = ?", "config").First(&storedSetting).Error; err != nil || !strings.Contains(storedSetting.Value, `"sniff"`) {
				t.Fatal("settings config update not stored")
			}
			var storedOutbound model.Outbound
			if err := db.First(&storedOutbound, outbounds[0].Id).Error; err != nil || storedOutbound.Tag != "update-outbound-renamed" {
				t.Fatal("outbound tag update not stored")
			}
			var storedBinding model.ClientEgressBinding
			if err := db.Where("client_id = ?", clients[0].Id).First(&storedBinding).Error; err != nil || storedBinding.OutboundId != outbounds[0].Id {
				t.Fatal("binding identity changed on unrelated update")
			}
			if orphanBindingCount(t, db) != 0 {
				t.Fatal("unrelated update produced orphan binding")
			}
			t.Logf("UNRELATED_CHECK backend=%s remark=true usage=true settings=true outbound_tag=true id_eq=true binding_preserved=true", backend)
		})
	})

	t.Run("delete-cascade", func(t *testing.T) {
		forEachBackend(t, func(t *testing.T) {
			backend := updateBackend(t)
			db := openEgressUpdateDB(t)
			clients, outbounds := seedEgressUpdateRows(t, db, 2, 2)
			createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)
			if err := db.Exec("DELETE FROM clients WHERE id = ?", clients[0].Id).Error; err != nil {
				t.Fatal("delete bound client failed")
			}
			var count int64
			db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", clients[0].Id).Count(&count)
			if count != 0 {
				t.Fatal("client delete did not cascade binding")
			}
			db.Model(&model.Outbound{}).Where("id = ?", outbounds[0].Id).Count(&count)
			if count != 1 {
				t.Fatal("client delete unexpectedly removed outbound")
			}
			createEgressUpdateBinding(t, db, clients[1].Id, outbounds[1].Id)
			if err := db.Exec("DELETE FROM outbounds WHERE id = ?", outbounds[1].Id).Error; err != nil {
				t.Fatal("delete bound outbound failed")
			}
			db.Model(&model.ClientEgressBinding{}).Where("client_id = ?", clients[1].Id).Count(&count)
			if count != 0 {
				t.Fatal("outbound delete did not cascade binding")
			}
			db.Model(&model.Client{}).Where("id = ?", clients[1].Id).Count(&count)
			if count != 1 {
				t.Fatal("outbound delete unexpectedly removed client")
			}
			t.Logf("DELETE_CASCADE_CHECK backend=%s client_cascade=true outbound_cascade=true", backend)
		})
	})
}

func TestEgressBindingUpdateTransactionIsAtomic(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		backend := updateBackend(t)
		db := openEgressUpdateDB(t)
		clients, outbounds := seedEgressUpdateRows(t, db, 3, 3)
		createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)
		createEgressUpdateBinding(t, db, clients[1].Id, outbounds[1].Id)
		before := snapshotEgressUpdateState(t, db)

		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("UPDATE client_egress_bindings SET outbound_id = ? WHERE client_id = ?", outbounds[2].Id, clients[0].Id).Error; err != nil {
				return err
			}
			return tx.Exec("UPDATE client_egress_bindings SET client_id = ? WHERE client_id = ?", clients[2].Id+1000000, clients[1].Id).Error
		})
		if err == nil {
			t.Fatal("transaction with reference-breaking second update unexpectedly succeeded")
		}
		requireReferenceProtection(t, backend, err, updateRefBindingClient)
		requireSameEgressUpdateState(t, before, snapshotEgressUpdateState(t, db), "failed multi-row transaction")

		err = db.Exec(
			"UPDATE client_egress_bindings SET client_id = CASE WHEN client_id = CAST(? AS INTEGER) THEN CAST(? AS INTEGER) ELSE CAST(? AS INTEGER) END WHERE client_id IN (CAST(? AS INTEGER), CAST(? AS INTEGER))",
			clients[0].Id, clients[2].Id, clients[2].Id+1000000, clients[0].Id, clients[1].Id,
		).Error
		if err == nil {
			t.Fatal("multi-row statement with reference-breaking row unexpectedly succeeded")
		}
		requireReferenceProtection(t, backend, err, updateRefBindingClient)
		requireSameEgressUpdateState(t, before, snapshotEgressUpdateState(t, db), "failed multi-row statement")
		t.Logf("MULTI_ROW_CHECK backend=%s tx_rollback=true stmt_atomic=true state_unchanged=true", backend)
	})
}

func sqliteTriggerSQL(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	type triggerRow struct {
		Name string
		SQL  string
	}
	var rows []triggerRow
	if err := db.Raw("SELECT name, sql FROM sqlite_master WHERE type = 'trigger' ORDER BY name ASC").Scan(&rows).Error; err != nil {
		t.Fatal("read sqlite triggers failed")
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.Name] = row.SQL
	}
	return out
}

func requireTriggerSet(t *testing.T, got map[string]string, names []string, label string) {
	t.Helper()
	for _, name := range names {
		if strings.TrimSpace(got[name]) == "" {
			t.Fatalf("missing SQLite trigger %s (%s)", name, label)
		}
	}
}

func pgBindingFKNames(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var names []string
	err := db.Raw(`SELECT conname FROM pg_constraint WHERE conrelid = 'client_egress_bindings'::regclass AND contype = 'f' ORDER BY conname ASC`).Scan(&names).Error
	if err != nil {
		t.Fatal("read PostgreSQL binding constraints failed")
	}
	return names
}

func TestEgressBindingUpdateInitDBReopenAndAuthoritativeMarkers(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		backend := updateBackend(t)
		db := openEgressUpdateDB(t)
		clients, outbounds := seedEgressUpdateRows(t, db, 2, 2)
		createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)
		for _, key := range []string{"migration_02a_client_inbounds", "migration_02b_client_egress_bindings", "migration_02c_client_usage"} {
			setEgressUpdateSetting(t, db, key, "authoritative_layout=s-ui-23")
		}
		setEgressUpdateSetting(t, db, "migration_02b_conflicts", `[{"kind":"fixture"}]`)

		before := snapshotEgressUpdateState(t, db)
		var initialOldTriggers map[string]string
		var round1Triggers map[string]string
		var initialPGConstraints []string
		if backend == config.DBSQLite {
			initialOldTriggers = sqliteTriggerSQL(t, db)
			requireTriggerSet(t, initialOldTriggers, updateOldSQLiteTriggers, "before reopen")
			for _, name := range updateNewSQLiteTriggers {
				if err := db.Exec("DROP TRIGGER IF EXISTS " + name).Error; err != nil {
					t.Fatal("simulate pre-install old database failed")
				}
			}
		} else {
			initialPGConstraints = pgBindingFKNames(t, db)
			want := []string{"fk_client_egress_bindings_client", "fk_client_egress_bindings_outbound"}
			if !reflect.DeepEqual(initialPGConstraints, want) {
				t.Fatal("unexpected PostgreSQL binding FK constraints before reopen")
			}
		}
		closeEgressUpdateDB(t)

		for round := 1; round <= 2; round++ {
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal("InitDB reopen failed")
			}
			db = database.GetDB()
			after := snapshotEgressUpdateState(t, db)
			requireSameEgressUpdateState(t, before, after, fmt.Sprintf("InitDB reopen round %d", round))
			if orphanBindingCount(t, db) != 0 {
				t.Fatal("InitDB reopen changed valid bindings into orphans")
			}
			if backend == config.DBSQLite {
				gotOld := sqliteTriggerSQL(t, db)
				for _, name := range updateOldSQLiteTriggers {
					if gotOld[name] != initialOldTriggers[name] {
						t.Fatalf("existing SQLite trigger %s changed on reopen round %d", name, round)
					}
				}
				requireTriggerSet(t, gotOld, updateNewSQLiteTriggers, fmt.Sprintf("round %d", round))
				if round == 1 {
					round1Triggers = gotOld
				} else if !reflect.DeepEqual(gotOld, round1Triggers) {
					t.Fatal("SQLite trigger definitions changed across repeated reopen")
				}
				t.Logf("REOPEN_CHECK backend=%s round=%d markers_preserved=true data_preserved=true old_triggers_unchanged=true new_triggers_installed=true", backend, round)
			} else {
				gotConstraints := pgBindingFKNames(t, db)
				if !reflect.DeepEqual(gotConstraints, initialPGConstraints) {
					t.Fatalf("PostgreSQL binding constraints changed on reopen round %d", round)
				}
				t.Logf("REOPEN_CHECK backend=%s round=%d markers_preserved=true data_preserved=true constraints_preserved=true", backend, round)
			}
			if round == 1 {
				closeEgressUpdateDB(t)
			}
		}
	})
}

func TestEgressBindingUpdateSQLiteLegacyOrphansSurviveInstallAndCanBeRepaired(t *testing.T) {
	withEgressUpdateSQLite(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal("first InitDB failed")
		}
		t.Cleanup(func() {
			if db := database.GetDB(); db != nil {
				if sqlDB, err := db.DB(); err == nil {
					_ = sqlDB.Close()
				}
			}
		})
		db := database.GetDB()
		clients, outbounds := seedEgressUpdateRows(t, db, 2, 2)
		for _, key := range []string{"migration_02a_client_inbounds", "migration_02b_client_egress_bindings", "migration_02c_client_usage"} {
			setEgressUpdateSetting(t, db, key, "authoritative_layout=s-ui-23")
		}
		setEgressUpdateSetting(t, db, "migration_02b_conflicts", `[{"kind":"legacy"}]`)
		initialOldTriggers := sqliteTriggerSQL(t, db)
		requireTriggerSet(t, initialOldTriggers, updateOldSQLiteTriggers, "before legacy insert")

		for _, name := range []string{"trg_client_egress_bindings_client_insert", "trg_client_egress_bindings_outbound_insert"} {
			if err := db.Exec("DROP TRIGGER IF EXISTS " + name).Error; err != nil {
				t.Fatal("simulate earlier permissive insert failed")
			}
		}
		missingClient := clients[0].Id + 2000000
		missingOutbound := outbounds[0].Id + 2000000
		if err := db.Exec("INSERT INTO client_egress_bindings (client_id, outbound_id, created_at) VALUES (?, ?, ?)", missingClient, outbounds[0].Id, 11).Error; err != nil {
			t.Fatal("seed legacy orphan client failed")
		}
		if err := db.Exec("INSERT INTO client_egress_bindings (client_id, outbound_id, created_at) VALUES (?, ?, ?)", clients[0].Id, missingOutbound, 12).Error; err != nil {
			t.Fatal("seed legacy orphan outbound failed")
		}
		if got := orphanBindingCount(t, db); got != 2 {
			t.Fatalf("legacy fixture orphan count = %d, want 2", got)
		}
		before := snapshotEgressUpdateState(t, db)
		closeEgressUpdateDB(t)

		for round := 1; round <= 2; round++ {
			if err := database.InitDB(config.GetDBPath()); err != nil {
				t.Fatal("InitDB legacy reopen failed")
			}
			db = database.GetDB()
			requireSameEgressUpdateState(t, before, snapshotEgressUpdateState(t, db), fmt.Sprintf("legacy orphan reopen round %d", round))
			if got := orphanBindingCount(t, db); got != 2 {
				t.Fatalf("InitDB auto-repaired or deleted legacy orphans: got %d want 2", got)
			}
			gotTriggers := sqliteTriggerSQL(t, db)
			for _, name := range updateOldSQLiteTriggers {
				if gotTriggers[name] != initialOldTriggers[name] {
					t.Fatalf("existing trigger %s changed after legacy install round %d", name, round)
				}
			}
			requireTriggerSet(t, gotTriggers, updateNewSQLiteTriggers, fmt.Sprintf("legacy round %d", round))
			t.Logf("LEGACY_ORPHAN_CHECK round=%d orphan_count=2 unchanged=true triggers_installed=true", round)
			if round == 1 {
				closeEgressUpdateDB(t)
			}
		}

		if err := db.Exec("UPDATE client_egress_bindings SET client_id = ? WHERE client_id = ?", clients[1].Id, missingClient).Error; err != nil {
			t.Fatal("repair historic client reference was rejected")
		}
		if err := db.Exec("UPDATE client_egress_bindings SET outbound_id = ? WHERE outbound_id = ?", outbounds[1].Id, missingOutbound).Error; err != nil {
			t.Fatal("repair historic outbound reference was rejected")
		}
		if got := orphanBindingCount(t, db); got != 0 {
			t.Fatalf("orphan count after repair = %d, want 0", got)
		}
		var repaired []model.ClientEgressBinding
		if err := db.Order("client_id asc").Find(&repaired).Error; err != nil || len(repaired) != 2 {
			t.Fatal("repaired binding rows unavailable")
		}
		if repaired[0].ClientId != clients[0].Id || repaired[0].OutboundId != outbounds[1].Id ||
			repaired[1].ClientId != clients[1].Id || repaired[1].OutboundId != outbounds[0].Id {
			t.Fatal("repaired binding pairs mismatch")
		}
		t.Logf("LEGACY_REPAIR_CHECK orphan_count=0 repaired_rows=2")
	})
}

func sqliteExplainRows(t *testing.T, db *gorm.DB, query string) []string {
	t.Helper()
	rows, err := db.Raw(query).Rows()
	if err != nil {
		t.Fatal("EXPLAIN query failed")
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal("EXPLAIN columns failed")
	}
	var out []string
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal("EXPLAIN scan failed")
		}
		parts := make([]string, 0, len(values))
		for _, value := range values {
			switch typed := value.(type) {
			case nil:
				parts = append(parts, "")
			case string:
				parts = append(parts, typed)
			case []byte:
				parts = append(parts, string(typed))
			default:
				parts = append(parts, fmt.Sprint(typed))
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal("EXPLAIN iteration failed")
	}
	return out
}

func triggerSkipsBindingReadBeforeOpen(t *testing.T, explain []string, triggerName string) bool {
	t.Helper()
	start := -1
	for i, line := range explain {
		if strings.Contains(line, "TRIGGER "+triggerName) {
			start = i
			break
		}
	}
	if start < 0 {
		return false
	}
	openAt := -1
	guardBefore := false
	for i := start + 1; i < len(explain); i++ {
		parts := strings.Split(explain[i], "|")
		if len(parts) < 4 {
			continue
		}
		opcode := strings.TrimSpace(parts[1])
		jumpTarget := strings.TrimSpace(parts[3])
		if !guardBefore && (opcode == "Eq" || opcode == "Ne" || opcode == "Is") && jumpTarget != "" && jumpTarget != "0" {
			guardBefore = true
		}
		if opcode == "OpenRead" {
			openAt = i
			break
		}
	}
	return openAt > 0 && guardBefore && openAt > start
}

func TestEgressBindingUpdateSQLitePlansAndEarlyShortCircuit(t *testing.T) {
	withEgressUpdateSQLite(t, func(t *testing.T) {
		db := openEgressUpdateDB(t)
		clients, outbounds := seedEgressUpdateRows(t, db, 1, 1)
		createEgressUpdateBinding(t, db, clients[0].Id, outbounds[0].Id)

		clientPlan := strings.Join(sqliteExplainRows(t, db, "EXPLAIN QUERY PLAN SELECT 1 FROM client_egress_bindings WHERE client_id = 1"), "\n")
		if !strings.Contains(clientPlan, "INTEGER PRIMARY KEY") || strings.Contains(clientPlan, "SCAN client_egress_bindings") {
			t.Fatal("client_id lookup does not use primary-key rowid lookup")
		}
		outboundPlan := strings.Join(sqliteExplainRows(t, db, "EXPLAIN QUERY PLAN SELECT 1 FROM client_egress_bindings WHERE outbound_id = 1"), "\n")
		if !strings.Contains(outboundPlan, "idx_client_egress_bindings_outbound") || strings.Contains(outboundPlan, "SCAN client_egress_bindings") {
			t.Fatal("outbound_id lookup does not use unique index")
		}

		checks := []struct {
			label   string
			query   string
			trigger string
		}{
			{"client-remark-update", "EXPLAIN UPDATE clients SET remark = 'probe' WHERE id = 1", "trg_clients_update_client_egress_bindings"},
			{"client-id-eq-update", "EXPLAIN UPDATE clients SET id = id WHERE id = 1", "trg_clients_update_client_egress_bindings"},
			{"outbound-tag-update", "EXPLAIN UPDATE outbounds SET tag = 'probe' WHERE id = 1", "trg_outbounds_update_client_egress_bindings"},
			{"outbound-id-eq-update", "EXPLAIN UPDATE outbounds SET id = id WHERE id = 1", "trg_outbounds_update_client_egress_bindings"},
		}
		for _, check := range checks {
			rows := sqliteExplainRows(t, db, check.query)
			if !triggerSkipsBindingReadBeforeOpen(t, rows, check.trigger) {
				t.Fatalf("%s trigger does not guard binding table read behind id-change check", check.label)
			}
		}
		for _, query := range []string{
			"EXPLAIN UPDATE client_usage SET total_up = 1 WHERE client_id = 1",
			"EXPLAIN UPDATE settings SET value = 'probe' WHERE key = 'probe'",
		} {
			rows := sqliteExplainRows(t, db, query)
			if strings.Contains(strings.Join(rows, "\n"), "client_egress_bindings") {
				t.Fatal("counts/config update unexpectedly accesses binding table")
			}
		}
		t.Logf("PLAN_CHECK backend=sqlite client_lookup=INTEGER_PRIMARY_KEY outbound_lookup=UNIQUE_INDEX remark_short_circuits=true id_eq_short_circuits=true counts_config_no_binding_access=true")
	})
}
