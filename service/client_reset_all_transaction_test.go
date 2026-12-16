package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type resetAllClientExpectation struct {
	id            uint
	name          string
	remark        string
	legacyUp      int64
	legacyDown    int64
	legacyTotalUp int64
	legacyTotalDn int64
	legacyOnline  int64
	initialEnable bool
	hasUsage      bool
	initialUsage  model.ClientUsage
	expectedTotal int64
	expectedDown  int64
	expectedBase  int64
	expectedBaseD int64
	expectedCycle int64
	expectedOnln  int64
	reenabled     bool
	inbounds      []uint
}

type resetAllFixture struct {
	clients          []resetAllClientExpectation
	allIDs           []uint
	reenabledIDs     []uint
	expectedInbounds []uint
	expectedAudit    bool
}

func resetAllSeedInbounds(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		clientTxnSeedInbound(t, db, uint(i))
	}
}

func resetAllAddClient(t *testing.T, db *gorm.DB, c *model.Client, effectiveEnable bool, inbounds []uint) *model.Client {
	t.Helper()
	c.Enable = true
	created := clientTxnSeedClient(t, db, c)
	if !effectiveEnable {
		if err := db.Model(&model.Client{}).Where("id = ?", created.Id).Update("enable", false).Error; err != nil {
			t.Fatalf("disable test client failed")
		}
	}
	for pos, inID := range inbounds {
		if err := db.Create(&model.ClientInbound{ClientId: created.Id, InboundId: inID, Position: pos}).Error; err != nil {
			t.Fatalf("seed reset all inbound relation failed")
		}
	}
	return created
}

func resetAllSeedMixedFixture(t *testing.T, db *gorm.DB, count int) *resetAllFixture {
	t.Helper()
	resetAllSeedInbounds(t, db, 6)
	clients := make([]model.Client, count)
	for i := 0; i < count; i++ {
		c := model.Client{
			Name: fmt.Sprintf("reset-all-%04d", i+1), Remark: fmt.Sprintf("remark-%04d", i+1),
			Enable: true, Config: json.RawMessage(`{}`), Links: json.RawMessage(`[]`),
			Inbounds: json.RawMessage(`[]`),
		}
		switch i % 5 {
		case 0:
			c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt = 7, 8, 9, 10, int64(500+i)
		case 1:
			c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt = 11, 12, 13, 14, int64(600+i)
		case 2:
			c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt = 15, 16, 17, 18, int64(700+i)
		case 3:
			c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt = int64(30+i), int64(40+i), 70, 80, int64(1700000000+i)
		case 4:
			if i%10 == 4 {
				c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt = 5, 3, 9, 10, int64(1800000000+i)
			} else {
				c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt = 0, 0, 50, 60, int64(1900000000+i)
			}
		}
		clients[i] = c
	}
	if err := db.CreateInBatches(clients, 200).Error; err != nil {
		t.Fatalf("seed mixed clients failed")
	}
	if err := db.Order("id ASC").Find(&clients).Error; err != nil {
		t.Fatalf("reload mixed clients failed")
	}
	fixture := &resetAllFixture{expectedAudit: true}
	usages := make([]model.ClientUsage, 0, count)
	relations := make([]model.ClientInbound, 0, count*2)
	for i := range clients {
		c := clients[i]
		exp := resetAllClientExpectation{
			id: c.Id, name: c.Name, remark: c.Remark,
			legacyUp: c.Up, legacyDown: c.Down, legacyTotalUp: c.TotalUp, legacyTotalDn: c.TotalDown, legacyOnline: c.OnlineAt,
			initialEnable: true,
		}
		switch i % 5 {
		case 0:
			exp.initialEnable = false
			exp.hasUsage = true
			exp.initialUsage = model.ClientUsage{ClientId: c.Id, TotalUp: int64(1000 + i), TotalDown: int64(2000 + i), BaseUp: 100, BaseDown: 200, OnlineAt: int64(500 + i), Cycle: 2}
			exp.expectedTotal, exp.expectedDown = exp.initialUsage.TotalUp, exp.initialUsage.TotalDown
			exp.expectedBase, exp.expectedBaseD = exp.expectedTotal, exp.expectedDown
			exp.expectedCycle, exp.expectedOnln = 3, exp.initialUsage.OnlineAt
			usages = append(usages, exp.initialUsage)
		case 1:
			exp.hasUsage = true
			exp.initialUsage = model.ClientUsage{ClientId: c.Id, TotalUp: int64(1000 + i), TotalDown: int64(2000 + i), BaseUp: 100, BaseDown: 200, OnlineAt: int64(600 + i), Cycle: 1}
			exp.expectedTotal, exp.expectedDown = exp.initialUsage.TotalUp, exp.initialUsage.TotalDown
			exp.expectedBase, exp.expectedBaseD = exp.expectedTotal, exp.expectedDown
			exp.expectedCycle, exp.expectedOnln = 2, exp.initialUsage.OnlineAt
			usages = append(usages, exp.initialUsage)
		case 2:
			exp.hasUsage = true
			exp.initialUsage = model.ClientUsage{ClientId: c.Id, TotalUp: int64(500 + i), TotalDown: int64(700 + i), BaseUp: int64(500 + i), BaseDown: int64(700 + i), OnlineAt: int64(700 + i), Cycle: 4}
			exp.expectedTotal, exp.expectedDown = exp.initialUsage.TotalUp, exp.initialUsage.TotalDown
			exp.expectedBase, exp.expectedBaseD = exp.expectedTotal, exp.expectedDown
			exp.expectedCycle, exp.expectedOnln = 5, exp.initialUsage.OnlineAt
			usages = append(usages, exp.initialUsage)
		case 3:
			exp.hasUsage = false
			exp.expectedTotal, exp.expectedDown = c.TotalUp+c.Up, c.TotalDown+c.Down
			exp.expectedBase, exp.expectedBaseD = exp.expectedTotal, exp.expectedDown
			exp.expectedCycle, exp.expectedOnln = 1, c.OnlineAt
		case 4:
			exp.hasUsage = false
			exp.expectedTotal, exp.expectedDown = c.TotalUp+c.Up, c.TotalDown+c.Down
			exp.expectedBase, exp.expectedBaseD = exp.expectedTotal, exp.expectedDown
			exp.expectedCycle, exp.expectedOnln = 1, c.OnlineAt
			if i%10 == 4 {
				exp.initialEnable = false
			}
		}
		if !exp.initialEnable {
			exp.reenabled = true
			var inbounds []uint
			switch i % 3 {
			case 0:
				inbounds = []uint{6, 2, 1}
			case 1:
				inbounds = []uint{5, 3}
			default:
				inbounds = []uint{4, 2, 3}
			}
			exp.inbounds = inbounds
			fixture.reenabledIDs = append(fixture.reenabledIDs, c.Id)
			for pos, inID := range inbounds {
				relations = append(relations, model.ClientInbound{ClientId: c.Id, InboundId: inID, Position: pos})
			}
		} else {
			exp.inbounds = []uint{1}
			relations = append(relations, model.ClientInbound{ClientId: c.Id, InboundId: 1, Position: 0})
		}
		fixture.clients = append(fixture.clients, exp)
		fixture.allIDs = append(fixture.allIDs, c.Id)
	}
	if err := db.CreateInBatches(usages, 200).Error; err != nil {
		t.Fatalf("seed mixed usage failed")
	}
	if err := db.CreateInBatches(relations, 200).Error; err != nil {
		t.Fatalf("seed mixed relations failed")
	}
	if len(fixture.reenabledIDs) > 0 {
		if err := db.Model(&model.Client{}).Where("id IN ?", fixture.reenabledIDs).Update("enable", false).Error; err != nil {
			t.Fatalf("disable mixed clients failed")
		}
	}
	var allSharedInbounds []uint
	for _, exp := range fixture.clients {
		if exp.reenabled {
			allSharedInbounds = append(allSharedInbounds, exp.inbounds...)
		}
	}
	fixture.expectedInbounds = normalizeUintList(allSharedInbounds)
	return fixture
}

func resetAllAssertFixtureState(t *testing.T, db *gorm.DB, fixture *resetAllFixture, cycleDelta int64) {
	t.Helper()
	var clients []model.Client
	if err := db.Order("id ASC").Find(&clients).Error; err != nil {
		t.Fatalf("reload reset-all clients failed")
	}
	if len(clients) != len(fixture.clients) {
		t.Errorf("client count=%d want %d", len(clients), len(fixture.clients))
		return
	}
	usage, err := database.LoadClientUsage(db, fixture.allIDs)
	if err != nil {
		t.Fatalf("reload reset-all usage failed")
	}
	for i, exp := range fixture.clients {
		got := clients[i]
		if got.Id != exp.id {
			t.Errorf("client order mismatch at %d", i)
			return
		}
		if !got.Enable {
			t.Errorf("client %d was not enabled", got.Id)
		}
		if got.Name != exp.name || got.Remark != exp.remark || got.Up != exp.legacyUp || got.Down != exp.legacyDown ||
			got.TotalUp != exp.legacyTotalUp || got.TotalDown != exp.legacyTotalDn || got.OnlineAt != exp.legacyOnline {
			t.Errorf("client %d concurrent-unrelated fields changed", got.Id)
		}
		u, ok := usage[got.Id]
		if !ok {
			t.Errorf("client %d missing usage after reset", got.Id)
			continue
		}
		wantCycle := exp.expectedCycle + cycleDelta
		if u.TotalUp != exp.expectedTotal || u.TotalDown != exp.expectedDown || u.BaseUp != exp.expectedBase || u.BaseDown != exp.expectedBaseD ||
			u.Cycle != wantCycle || u.OnlineAt != exp.expectedOnln {
			t.Errorf("client %d usage mismatch total=%d/%d base=%d/%d cycle=%d online=%d",
				got.Id, u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.Cycle, u.OnlineAt)
			return
		}
	}
}

func resetAllAssertUpdatesExact(t *testing.T, events []clientTxnSQLEvent, expectedIDs []uint) {
	t.Helper()
	chunks := 0
	for start := 0; start < len(expectedIDs); start += dataQueryChunk {
		chunks++
	}
	var updates []clientTxnSQLEvent
	for _, ev := range events {
		if ev.Kind == "clients_update" {
			updates = append(updates, ev)
		}
	}
	if len(updates) != chunks {
		t.Errorf("client enable update statements=%d want %d", len(updates), chunks)
		return
	}
	offset := 0
	for _, ev := range updates {
		end := offset + dataQueryChunk
		if end > len(expectedIDs) {
			end = len(expectedIDs)
		}
		want := expectedIDs[offset:end]
		if ev.Failed || ev.RowsAffected != int64(len(want)) {
			t.Errorf("client enable update affected=%d want=%d failed=%v", ev.RowsAffected, len(want), ev.Failed)
		}
		ids := clientTxnUintVars(ev.Vars)
		if len(ids) != len(want) {
			t.Errorf("client enable update id count=%d want %d", len(ids), len(want))
		} else {
			for i := range want {
				if ids[i] != want[i] {
					t.Errorf("client enable update id order mismatch at %d", i)
					break
				}
			}
		}
		offset = end
	}
}

func resetAllSeedIdleFixture(t *testing.T, db *gorm.DB) []*model.Client {
	t.Helper()
	resetAllSeedInbounds(t, db, 1)
	c1 := resetAllAddClient(t, db, &model.Client{Name: "idle-existing-1", Up: 5, Down: 6, TotalUp: 7, TotalDown: 8, OnlineAt: 11}, true, []uint{1})
	c2 := resetAllAddClient(t, db, &model.Client{Name: "idle-existing-2", OnlineAt: 12}, true, []uint{1})
	c3 := resetAllAddClient(t, db, &model.Client{Name: "idle-missing", TotalUp: 100, TotalDown: 200, OnlineAt: 13}, true, []uint{1})
	if err := db.Create(&model.ClientUsage{ClientId: c1.Id, TotalUp: 50, TotalDown: 70, BaseUp: 50, BaseDown: 70, OnlineAt: 11, Cycle: 1}).Error; err != nil {
		t.Fatalf("seed idle usage 1 failed")
	}
	if err := db.Create(&model.ClientUsage{ClientId: c2.Id, TotalUp: 0, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 12, Cycle: 0}).Error; err != nil {
		t.Fatalf("seed idle usage 2 failed")
	}
	return []*model.Client{c1, c2, c3}
}

func TestResetAllClientsTrafficSemanticsDualBackend(t *testing.T) {
	scenarios := []string{"reset_all_scale_mixed", "reset_all_all_idle", "reset_all_zero_clients"}
	runClientTxnIsolated(t, "TestResetAllClientsTrafficSemanticsDualBackend", false,
		clientTxnDualExpectations(scenarios...), nil, func(t *testing.T) {
			t.Run("reset_all_scale_mixed", func(t *testing.T) {
				withClientTxnDualDB(t, "reset_all_scale_mixed", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					const count = 501
					fixture := resetAllSeedMixedFixture(t, db, count)
					rec, err := installClientTxnSQLRecorder(db)
					if err != nil {
						t.Fatalf("install reset-all sql recorder failed")
					}
					defer rec.remove()
					var relationsBefore int64
					if err := db.Model(&model.ClientInbound{}).Count(&relationsBefore).Error; err != nil {
						t.Fatalf("count relations before reset failed")
					}
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					if err != nil {
						t.Errorf("ResetAllClientsTraffic mixed fixture failed")
					}
					events := rec.snapshot()
					if len(ids) != len(fixture.expectedInbounds) {
						t.Errorf("reset-all returned inbound count=%d want %d", len(ids), len(fixture.expectedInbounds))
					} else {
						for i := range ids {
							if ids[i] != fixture.expectedInbounds[i] {
								t.Errorf("reset-all returned inbound order mismatch at %d", i)
								break
							}
						}
					}
					resetAllAssertFixtureState(t, db, fixture, 0)
					resetAllAssertUpdatesExact(t, events, fixture.reenabledIDs)
					clientTxnAssertOrderedLockEvents(t, events, db.Dialector.Name(), fixture.allIDs)
					clientTxnAssertAuditBatchBounds(t, events, 1, 1)
					if len(events) > 25 {
						t.Errorf("reset-all total SQL statements=%d exceeded bounded 25", len(events))
					}
					audits := clientTxnAudits(t, db, "reset")
					if len(audits) != 1 || audits[0].Actor != "ResetTrafficJob" || string(audits[0].Obj) != `"all"` {
						t.Errorf("reset-all audit count/fields mismatch count=%d", len(audits))
					} else if LastUpdate != audits[0].DateTime || LastUpdate == 0 {
						t.Errorf("reset-all LastUpdate did not match committed audit timestamp")
					}
					var relationsAfter int64
					if err := db.Model(&model.ClientInbound{}).Count(&relationsAfter).Error; err != nil {
						t.Fatalf("count preserved relations failed")
					}
					if relationsAfter != relationsBefore {
						t.Errorf("reset-all changed inbound relation count before=%d after=%d", relationsBefore, relationsAfter)
					}
					// Second round: all surviving targets are idle/enabled now;
					// cycles must advance once more, with no audit/LastUpdate/ids.
					LastUpdate = 0
					ids2, err := (&ClientService{}).ResetAllClientsTraffic()
					if err != nil {
						t.Errorf("second ResetAllClientsTraffic failed")
					}
					if len(ids2) != 0 {
						t.Errorf("second reset-all returned inbound ids=%d", len(ids2))
					}
					if LastUpdate != 0 {
						t.Errorf("second reset-all published LastUpdate for idle round")
					}
					if audits2 := clientTxnAudits(t, db, "reset"); len(audits2) != 1 {
						t.Errorf("second reset-all duplicated audit count=%d", len(audits2))
					}
					resetAllAssertFixtureState(t, db, fixture, 1)
				})
			})
			t.Run("reset_all_all_idle", func(t *testing.T) {
				withClientTxnDualDB(t, "reset_all_all_idle", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					clients := resetAllSeedIdleFixture(t, db)
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					if err != nil {
						t.Errorf("ResetAllClientsTraffic all-idle failed")
					}
					if len(ids) != 0 {
						t.Errorf("all-idle reset returned inbound ids=%d", len(ids))
					}
					if LastUpdate != 0 {
						t.Errorf("all-idle reset published LastUpdate")
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
						t.Errorf("all-idle reset fabricated %d audit rows", len(audits))
					}
					usage, err := database.LoadClientUsage(db, []uint{clients[0].Id, clients[1].Id, clients[2].Id})
					if err != nil {
						t.Fatalf("reload all-idle usage failed")
					}
					u1, u2, u3 := usage[clients[0].Id], usage[clients[1].Id], usage[clients[2].Id]
					if u1.Cycle != 2 || u1.BaseUp != 50 || u1.BaseDown != 70 || u1.TotalUp != 50 || u1.TotalDown != 70 || u1.OnlineAt != 11 {
						t.Errorf("all-idle existing usage 1 mismatch cycle=%d", u1.Cycle)
					}
					if u2.Cycle != 1 || u2.BaseUp != 0 || u2.BaseDown != 0 || u2.TotalUp != 0 || u2.TotalDown != 0 || u2.OnlineAt != 12 {
						t.Errorf("all-idle existing usage 2 mismatch cycle=%d", u2.Cycle)
					}
					if u3.Cycle != 1 || u3.BaseUp != 100 || u3.BaseDown != 200 || u3.TotalUp != 100 || u3.TotalDown != 200 || u3.OnlineAt != 13 {
						t.Errorf("all-idle missing usage backfill mismatch cycle=%d", u3.Cycle)
					}
					for _, c := range clients {
						if got := clientTxnReload(t, db, c.Id); !got.Enable {
							t.Errorf("all-idle client %d was disabled", c.Id)
						}
					}
				})
			})
			t.Run("reset_all_zero_clients", func(t *testing.T) {
				withClientTxnDualDB(t, "reset_all_zero_clients", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					if err != nil || len(ids) != 0 || LastUpdate != 0 {
						t.Errorf("zero-client reset returned error/ids/LastUpdate unexpectedly")
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
						t.Errorf("zero-client reset fabricated audit rows=%d", len(audits))
					}
					var usageCount int64
					if err := db.Model(&model.ClientUsage{}).Count(&usageCount).Error; err != nil {
						t.Fatalf("count usage after zero reset failed")
					}
					if usageCount != 0 {
						t.Errorf("zero-client reset created usage rows=%d", usageCount)
					}
				})
			})
		})
}

func resetAllInstallClientUpdateSkipTrigger(t *testing.T, db *gorm.DB, clientID uint) func() {
	t.Helper()
	if db.Dialector.Name() == config.DBPostgres {
		if err := db.Exec(fmt.Sprintf(`CREATE OR REPLACE FUNCTION client_txn_reset_all_client_skip_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.id = %d THEN
    RETURN NULL;
  END IF;
  RETURN NEW;
END $$`, clientID)).Error; err != nil {
			t.Fatalf("create reset-all client skip function failed")
		}
		if err := db.Exec(`CREATE TRIGGER client_txn_reset_all_client_skip BEFORE UPDATE ON clients FOR EACH ROW EXECUTE FUNCTION client_txn_reset_all_client_skip_fn()`).Error; err != nil {
			t.Fatalf("create reset-all client skip trigger failed")
		}
		return func() {
			_ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_reset_all_client_skip ON clients`).Error
			_ = db.Exec(`DROP FUNCTION IF EXISTS client_txn_reset_all_client_skip_fn()`).Error
		}
	}
	if err := db.Exec(fmt.Sprintf(`CREATE TRIGGER client_txn_reset_all_client_skip BEFORE UPDATE ON clients WHEN OLD.id = %d BEGIN SELECT RAISE(IGNORE); END`, clientID)).Error; err != nil {
		t.Fatalf("create sqlite reset-all client skip trigger failed")
	}
	return func() { _ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_reset_all_client_skip`).Error }
}

func resetAllInstallAuditTrigger(t *testing.T, db *gorm.DB, fail bool) func() {
	t.Helper()
	if db.Dialector.Name() == config.DBPostgres {
		behavior := "RETURN NULL;"
		if fail {
			behavior = "RAISE EXCEPTION 'injected reset-all audit failure';"
		}
		if err := db.Exec(fmt.Sprintf(`CREATE OR REPLACE FUNCTION client_txn_reset_all_audit_trigger_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.actor = 'ResetTrafficJob' AND NEW.action = 'reset' THEN
    %s
  END IF;
  RETURN NEW;
END $$`, behavior)).Error; err != nil {
			t.Fatalf("create reset-all audit trigger function failed")
		}
		if err := db.Exec(`CREATE TRIGGER client_txn_reset_all_audit_skip BEFORE INSERT ON changes FOR EACH ROW EXECUTE FUNCTION client_txn_reset_all_audit_trigger_fn()`).Error; err != nil {
			t.Fatalf("create reset-all audit trigger failed")
		}
		return func() {
			_ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_reset_all_audit_skip ON changes`).Error
			_ = db.Exec(`DROP FUNCTION IF EXISTS client_txn_reset_all_audit_trigger_fn()`).Error
		}
	}
	body := "SELECT RAISE(IGNORE);"
	if fail {
		body = "SELECT RAISE(ABORT, 'injected reset-all audit failure');"
	}
	if err := db.Exec(fmt.Sprintf(`CREATE TRIGGER client_txn_reset_all_audit_skip BEFORE INSERT ON changes
WHEN NEW.actor = 'ResetTrafficJob' AND NEW.action = 'reset'
BEGIN %s END`, body)).Error; err != nil {
		t.Fatalf("create sqlite reset-all audit trigger failed")
	}
	return func() { _ = db.Exec(`DROP TRIGGER IF EXISTS client_txn_reset_all_audit_skip`).Error }
}

func resetAllSeedGuardFixture(t *testing.T, db *gorm.DB) (*model.Client, *model.Client) {
	t.Helper()
	resetAllSeedInbounds(t, db, 2)
	a := resetAllAddClient(t, db, &model.Client{
		Name: "guard-disabled", Up: 7, Down: 8, TotalUp: 9, TotalDown: 10, OnlineAt: 700,
	}, false, []uint{2, 1})
	if err := db.Create(&model.ClientUsage{
		ClientId: a.Id, TotalUp: 100, TotalDown: 50, BaseUp: 10, BaseDown: 5, OnlineAt: 700, Cycle: 2,
	}).Error; err != nil {
		t.Fatalf("seed guard disabled usage failed")
	}
	b := resetAllAddClient(t, db, &model.Client{
		Name: "guard-active", Up: 3, Down: 4, TotalUp: 5, TotalDown: 6, OnlineAt: 800,
	}, true, []uint{2})
	if err := db.Create(&model.ClientUsage{
		ClientId: b.Id, TotalUp: 200, TotalDown: 100, BaseUp: 20, BaseDown: 10, OnlineAt: 800, Cycle: 1,
	}).Error; err != nil {
		t.Fatalf("seed guard active usage failed")
	}
	return a, b
}

func resetAllAssertSafeDBError(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s was accepted without error", label)
		return
	}
	var ce *ClientResourceError
	if !errors.As(err, &ce) || ce.Code != "DB_ERROR" {
		t.Errorf("%s expected safe DB_ERROR", label)
	}
	if strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "UPDATE") || strings.Contains(err.Error(), "postgres://") || strings.Contains(err.Error(), "injected") {
		t.Errorf("%s leaked raw internal text", label)
	}
}

func resetAllAssertGuardRollback(t *testing.T, db *gorm.DB, a, b *model.Client, aTotalUp, aTotalDown int64, aBaseUp, aBaseDown, aCycle int64) {
	t.Helper()
	gotA := clientTxnReload(t, db, a.Id)
	if gotA.Enable || gotA.Up != 7 || gotA.Down != 8 || gotA.TotalUp != 9 || gotA.TotalDown != 10 || gotA.OnlineAt != 700 {
		t.Errorf("guard rollback changed disabled client state enable=%v", gotA.Enable)
	}
	if b != nil {
		gotB := clientTxnReload(t, db, b.Id)
		if !gotB.Enable || gotB.Up != 3 || gotB.Down != 4 || gotB.TotalUp != 5 || gotB.TotalDown != 6 || gotB.OnlineAt != 800 {
			t.Errorf("guard rollback changed active client state enable=%v", gotB.Enable)
		}
	}
	u := clientTxnUsage(t, db, a.Id)
	if u.TotalUp != aTotalUp || u.TotalDown != aTotalDown || u.BaseUp != aBaseUp || u.BaseDown != aBaseDown || u.Cycle != aCycle || u.OnlineAt != 700 {
		t.Errorf("guard rollback changed disabled usage total=%d/%d base=%d/%d cycle=%d", u.TotalUp, u.TotalDown, u.BaseUp, u.BaseDown, u.Cycle)
	}
	if b != nil {
		ub := clientTxnUsage(t, db, b.Id)
		if ub.TotalUp != 200 || ub.TotalDown != 100 || ub.BaseUp != 20 || ub.BaseDown != 10 || ub.Cycle != 1 || ub.OnlineAt != 800 {
			t.Errorf("guard rollback changed active usage cycle=%d", ub.Cycle)
		}
	}
	if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
		t.Errorf("guard rollback left reset audits=%d", len(audits))
	}
}

func TestResetAllClientsTrafficGuardsDualBackend(t *testing.T) {
	scenarios := []string{
		"usage_later_chunk_rollback",
		"enable_update_skip_rejected",
		"audit_insert_skip_rejected",
		"audit_insert_error_rolls_back",
		"commit_error_rollback",
		"commit_ack_lost",
	}
	runClientTxnIsolated(t, "TestResetAllClientsTrafficGuardsDualBackend", false,
		clientTxnDualExpectations(scenarios...), nil, func(t *testing.T) {
			t.Run("usage_later_chunk_rollback", func(t *testing.T) {
				withClientTxnDualDB(t, "usage_later_chunk_rollback", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					fixture := clientTxnSeedScaleFixture(t, db, 501, "", -1)
					cleanupTrigger := clientTxnInstallUsageUpdateSkipTrigger(t, db, fixture.clientIDs[450])
					defer cleanupTrigger()
					rec, err := installClientTxnSQLRecorder(db)
					if err != nil {
						t.Fatalf("install sql recorder failed")
					}
					defer rec.remove()
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					resetAllAssertSafeDBError(t, err, "reset-all usage later chunk skip")
					if len(ids) != 0 {
						t.Errorf("reset-all usage later skip returned inbound ids=%d", len(ids))
					}
					if LastUpdate != 0 {
						t.Errorf("reset-all usage later skip published LastUpdate")
					}
					events := rec.snapshot()
					sawFirst, sawShort := false, false
					for _, ev := range events {
						if ev.Kind == "changes_insert" {
							t.Errorf("unexpected audit insert before usage reset completed")
						}
						if ev.Kind == "client_usage" && ev.Op == "update" {
							if ev.RowsAffected == 400 {
								sawFirst = true
							}
							if ev.RowsAffected == 100 {
								sawShort = true
							}
						}
					}
					if !sawFirst || !sawShort {
						t.Errorf("expected local first chunk 400 and short second chunk 100 usage updates first=%v short=%v", sawFirst, sawShort)
					}
					resetAllAssertUpdatesExact(t, events, fixture.clientIDs)
					var clientsChanged int64
					if err := db.Model(&model.Client{}).Where("id IN ? AND (enable = ? OR next_reset <> ? OR up <> ? OR down <> ?)", fixture.clientIDs, true, fixture.dt-1000, 7, 8).Count(&clientsChanged).Error; err != nil {
						t.Fatalf("count rolled back reset-all clients failed")
					}
					if clientsChanged != 0 {
						t.Errorf("later usage chunk failure left %d clients changed", clientsChanged)
					}
					usage, err := database.LoadClientUsage(db, fixture.clientIDs)
					if err != nil {
						t.Fatalf("reload rolled back reset-all usage failed")
					}
					for _, id := range fixture.clientIDs {
						u := usage[id]
						if u.Cycle != 0 || u.BaseUp != 0 || u.BaseDown != 0 || u.TotalUp == 0 {
							t.Errorf("later usage chunk failure left usage changed cycle=%d", u.Cycle)
							break
						}
					}
					if u := clientTxnUsage(t, db, fixture.clientIDs[450]); u.Cycle != 0 || u.BaseUp != 0 {
						t.Errorf("later skipped usage row was changed")
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 0 {
						t.Errorf("later usage chunk failure left reset audits=%d", len(audits))
					}
				})
			})
			t.Run("enable_update_skip_rejected", func(t *testing.T) {
				withClientTxnDualDB(t, "enable_update_skip_rejected", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					a, b := resetAllSeedGuardFixture(t, db)
					cleanupTrigger := resetAllInstallClientUpdateSkipTrigger(t, db, a.Id)
					defer cleanupTrigger()
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					resetAllAssertSafeDBError(t, err, "reset-all enable update skip")
					if len(ids) != 0 {
						t.Errorf("enable update skip returned inbound ids=%d", len(ids))
					}
					if LastUpdate != 0 {
						t.Errorf("enable update skip published LastUpdate")
					}
					resetAllAssertGuardRollback(t, db, a, b, 100, 50, 10, 5, 2)
				})
			})
			t.Run("audit_insert_skip_rejected", func(t *testing.T) {
				withClientTxnDualDB(t, "audit_insert_skip_rejected", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					a, b := resetAllSeedGuardFixture(t, db)
					cleanupTrigger := resetAllInstallAuditTrigger(t, db, false)
					defer cleanupTrigger()
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					resetAllAssertSafeDBError(t, err, "reset-all audit insert skip")
					if len(ids) != 0 {
						t.Errorf("audit insert skip returned inbound ids=%d", len(ids))
					}
					if LastUpdate != 0 {
						t.Errorf("audit insert skip published LastUpdate")
					}
					resetAllAssertGuardRollback(t, db, a, b, 100, 50, 10, 5, 2)
				})
			})
			t.Run("audit_insert_error_rolls_back", func(t *testing.T) {
				withClientTxnDualDB(t, "audit_insert_error_rolls_back", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					a, b := resetAllSeedGuardFixture(t, db)
					cleanupTrigger := resetAllInstallAuditTrigger(t, db, true)
					defer cleanupTrigger()
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					resetAllAssertSafeDBError(t, err, "reset-all audit insert error")
					if len(ids) != 0 {
						t.Errorf("audit insert error returned inbound ids=%d", len(ids))
					}
					if LastUpdate != 0 {
						t.Errorf("audit insert error published LastUpdate")
					}
					resetAllAssertGuardRollback(t, db, a, b, 100, 50, 10, 5, 2)
				})
			})
			t.Run("commit_error_rollback", func(t *testing.T) {
				withClientTxnDualDB(t, "commit_error_rollback", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					prevCommit := clientResourceCommit
					t.Cleanup(func() {
						LastUpdate = prevLast
						clientResourceCommit = prevCommit
					})
					a, b := resetAllSeedGuardFixture(t, db)
					var calls atomic.Int32
					clientResourceCommit = func(tx *gorm.DB) error {
						calls.Add(1)
						return errors.New("injected commit failure raw text")
					}
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					resetAllAssertSafeDBError(t, err, "reset-all commit error")
					if calls.Load() != 1 {
						t.Errorf("reset-all commit error seam calls=%d want 1", calls.Load())
					}
					if len(ids) != 0 || LastUpdate != 0 {
						t.Errorf("reset-all commit error published ids=%d or LastUpdate", len(ids))
					}
					resetAllAssertGuardRollback(t, db, a, b, 100, 50, 10, 5, 2)
				})
			})
			t.Run("commit_ack_lost", func(t *testing.T) {
				withClientTxnDualDB(t, "commit_ack_lost", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					prevCommit := clientResourceCommit
					t.Cleanup(func() {
						LastUpdate = prevLast
						clientResourceCommit = prevCommit
					})
					resetAllSeedInbounds(t, db, 1)
					a := resetAllAddClient(t, db, &model.Client{
						Name: "ack-lost-disabled", Up: 7, Down: 8, TotalUp: 9, TotalDown: 10, OnlineAt: 700,
					}, false, []uint{1})
					if err := db.Create(&model.ClientUsage{
						ClientId: a.Id, TotalUp: 300, TotalDown: 200, BaseUp: 100, BaseDown: 50, OnlineAt: 1700, Cycle: 2,
					}).Error; err != nil {
						t.Fatalf("seed ack-lost usage failed")
					}
					var calls atomic.Int32
					clientResourceCommit = func(tx *gorm.DB) error {
						calls.Add(1)
						if commitErr := tx.Commit().Error; commitErr != nil {
							return commitErr
						}
						return errors.New("post-commit sentinel raw text")
					}
					LastUpdate = 0
					ids, err := (&ClientService{}).ResetAllClientsTraffic()
					var ce *ClientResourceError
					if !errors.As(err, &ce) || ce.Code != "COMMIT_UNCERTAIN" {
						t.Errorf("reset-all post-commit sentinel expected COMMIT_UNCERTAIN")
					} else if !strings.Contains(err.Error(), "do not repeat") {
						t.Errorf("reset-all COMMIT_UNCERTAIN lacks explicit non-blind-retry guidance")
					}
					if err == nil || strings.Contains(err.Error(), "post-commit sentinel") || strings.Contains(err.Error(), "raw text") {
						t.Errorf("reset-all leaked raw post-commit sentinel text")
					}
					if calls.Load() != 1 {
						t.Errorf("reset-all post-commit seam calls=%d want 1", calls.Load())
					}
					if len(ids) != 0 || LastUpdate != 0 {
						t.Errorf("reset-all post-commit published ids=%d or LastUpdate", len(ids))
					}
					withClientTxnFreshReadDB(t, db, func(t *testing.T, fresh *gorm.DB) {
						got := clientTxnReload(t, fresh, a.Id)
						if !got.Enable || got.Up != 7 || got.Down != 8 || got.TotalUp != 9 || got.TotalDown != 10 {
							t.Errorf("reset-all post-commit client state not committed on fresh connection")
						}
						u := clientTxnUsage(t, fresh, a.Id)
						if u.TotalUp != 300 || u.TotalDown != 200 || u.BaseUp != 300 || u.BaseDown != 200 || u.Cycle != 3 || u.OnlineAt != 1700 {
							t.Errorf("reset-all post-commit usage not committed on fresh connection cycle=%d", u.Cycle)
						}
						audits := clientTxnAudits(t, fresh, "reset")
						if len(audits) != 1 || audits[0].Actor != "ResetTrafficJob" || string(audits[0].Obj) != `"all"` {
							t.Errorf("reset-all post-commit audit count=%d want 1", len(audits))
						}
					})
					if calls.Load() != 1 {
						t.Errorf("reset-all post-commit verification triggered seam again")
					}
				})
			})
		})
}

type resetAllRunResult struct {
	ids []uint
	err error
}

func TestResetAllClientsTrafficConcurrentPostgres(t *testing.T) {
	scenarios := []string{"new_client_untouched", "disable_editor_waits", "delete_editor_waits", "reverse_disable_revalidated"}
	evidenceScenarios := []string{"reset_all_disable_editor", "reset_all_delete_editor", "reset_all_reverse_disable"}
	runClientTxnIsolated(t, "TestResetAllClientsTrafficConcurrentPostgres", true,
		clientTxnPGExpectations(scenarios...), evidenceScenarios, func(t *testing.T) {
			t.Run("new_client_untouched", func(t *testing.T) {
				withClientTxnPostgres(t, "new_client_untouched", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					resetAllSeedInbounds(t, db, 3)
					existing := resetAllAddClient(t, db, &model.Client{
						Name: "existing-disabled", Up: 7, Down: 8, TotalUp: 9, TotalDown: 10, OnlineAt: 500,
					}, false, []uint{1})
					if err := db.Create(&model.ClientUsage{ClientId: existing.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0, OnlineAt: 500}).Error; err != nil {
						t.Fatalf("seed existing usage failed")
					}
					LastUpdate = 0
					var newClientID uint
					var result resetAllRunResult
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						b.arm()
						prodCh := make(chan resetAllRunResult, 1)
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							ids, err := (&ClientService{}).ResetAllClientsTraffic()
							prodCh <- resetAllRunResult{ids: ids, err: err}
						}()
						select {
						case <-b.atWrite:
						case res := <-prodCh:
							if res.err == nil {
								t.Errorf("new-client reset finished before write barrier")
							}
							t.Fatalf("new-client reset exited before write barrier")
						case <-time.After(8 * time.Second):
							t.Fatalf("new-client reset write barrier timeout")
						}
						var holder clientTxnPGIdentity
						select {
						case holder = <-b.firstLockCh:
						default:
							t.Errorf("ResetAllClientsTraffic did not acquire ordered clients lock before first write")
						}
						if holder.PID > 0 {
							found := false
							for _, ev := range b.eventsForPID(holder.PID) {
								if ev.Kind == "clients_id_lock_for_update" {
									found = true
								}
							}
							if !found || holder.XID == "" {
								t.Errorf("ordered clients lock identity/SQL missing")
							}
						}
						newClient := clientTxnSeedClient(t, db, &model.Client{
							Name: "new-after-freeze", Enable: true, Up: 20, Down: 3, TotalUp: 30, TotalDown: 40, OnlineAt: 123,
							Inbounds: json.RawMessage(`[3]`),
						})
						newClientID = newClient.Id
						if err := db.Model(&model.Client{}).Where("id = ?", newClient.Id).Update("enable", false).Error; err != nil {
							t.Errorf("insert new client disable failed")
						}
						if err := db.Create(&model.ClientInbound{ClientId: newClient.Id, InboundId: 3, Position: 0}).Error; err != nil {
							t.Errorf("insert new client relation failed")
						}
						if got := clientTxnReload(t, db, newClient.Id); got.Enable {
							t.Errorf("new client insert did not commit disabled during pause")
						}
						b.release()
						result = prodChDuringTimeout(t, prodCh)
					})
					if result.err != nil {
						t.Errorf("ResetAllClientsTraffic failed")
					}
					if len(result.ids) != 1 || result.ids[0] != 1 {
						t.Errorf("reset-all returned inbound ids=%v want [1]", result.ids)
					}
					gotExisting := clientTxnReload(t, db, existing.Id)
					if !gotExisting.Enable {
						t.Errorf("existing disabled client was not enabled")
					}
					if u := clientTxnUsage(t, db, existing.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
						t.Errorf("existing usage was not reset cycle=%d", u.Cycle)
					}
					if newClientID == 0 {
						t.Fatalf("new client id was not recorded")
					}
					gotNew := clientTxnReload(t, db, newClientID)
					if gotNew.Enable || gotNew.Up != 20 || gotNew.Down != 3 || gotNew.TotalUp != 30 || gotNew.TotalDown != 40 {
						t.Errorf("new client inserted after freeze was modified by reset")
					}
					usageNew, err := database.LoadClientUsage(db, []uint{newClientID})
					if err != nil {
						t.Fatalf("load new client usage failed")
					}
					if _, exists := usageNew[newClientID]; exists {
						t.Errorf("new client inserted after freeze got usage created/reset")
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 || string(audits[0].Obj) != `"all"` {
						t.Errorf("reset-all audit count mismatch count=%d", len(audits))
					}
					if LastUpdate == 0 {
						t.Errorf("reset-all did not publish LastUpdate")
					}
				})
			})
			t.Run("disable_editor_waits", func(t *testing.T) {
				withClientTxnPostgres(t, "disable_editor_waits", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					resetAllSeedInbounds(t, db, 2)
					a := resetAllAddClient(t, db, &model.Client{Name: "disable-wait-disabled"}, false, []uint{1})
					if err := db.Create(&model.ClientUsage{ClientId: a.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0, OnlineAt: 500}).Error; err != nil {
						t.Fatalf("seed disable wait disabled usage failed")
					}
					bClient := resetAllAddClient(t, db, &model.Client{Name: "disable-wait-active"}, true, []uint{2})
					if err := db.Create(&model.ClientUsage{ClientId: bClient.Id, TotalUp: 200, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0, OnlineAt: 600}).Error; err != nil {
						t.Fatalf("seed disable wait active usage failed")
					}
					LastUpdate = 0
					var gotIDs []uint
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						prodErr, editorErr, waitEv := clientTxnRunProductionHolderEditor(t, db, b, "reset_all_disable_editor",
							func() error {
								ids, err := (&ClientService{}).ResetAllClientsTraffic()
								gotIDs = ids
								return err
							},
							func(tx *gorm.DB) error {
								return tx.Model(&model.Client{}).Where("id = ?", bClient.Id).UpdateColumns(map[string]any{"enable": false}).Error
							},
							"clients_update")
						ev = waitEv
						if prodErr != nil || editorErr != nil {
							t.Errorf("reset-all disable editor transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
						}
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					if len(gotIDs) != 1 || gotIDs[0] != 1 {
						t.Errorf("disable waiter reset returned inbound ids=%v want [1]", gotIDs)
					}
					if !clientTxnReload(t, db, a.Id).Enable {
						t.Errorf("disable waiter existing disabled client not enabled")
					}
					if clientTxnReload(t, db, bClient.Id).Enable {
						t.Errorf("concurrent disable edit was overwritten by reset")
					}
					uA := clientTxnUsage(t, db, a.Id)
					uB := clientTxnUsage(t, db, bClient.Id)
					if uA.Cycle != 1 || uA.BaseUp != 100 || uB.Cycle != 1 || uB.BaseUp != 200 {
						t.Errorf("disable waiter usage cycles/base mismatch cycles=%d/%d", uA.Cycle, uB.Cycle)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 || string(audits[0].Obj) != `"all"` {
						t.Errorf("disable waiter audit count mismatch count=%d", len(audits))
					}
					if LastUpdate == 0 {
						t.Errorf("disable waiter did not publish LastUpdate")
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
			t.Run("delete_editor_waits", func(t *testing.T) {
				withClientTxnPostgres(t, "delete_editor_waits", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					resetAllSeedInbounds(t, db, 2)
					a := resetAllAddClient(t, db, &model.Client{Name: "delete-wait-disabled"}, false, []uint{1})
					if err := db.Create(&model.ClientUsage{ClientId: a.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0, OnlineAt: 500}).Error; err != nil {
						t.Fatalf("seed delete wait disabled usage failed")
					}
					bClient := resetAllAddClient(t, db, &model.Client{Name: "delete-wait-active"}, true, []uint{2})
					if err := db.Create(&model.ClientUsage{ClientId: bClient.Id, TotalUp: 200, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0, OnlineAt: 600}).Error; err != nil {
						t.Fatalf("seed delete wait active usage failed")
					}
					LastUpdate = 0
					var gotIDs []uint
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						prodErr, editorErr, waitEv := clientTxnRunProductionHolderEditor(t, db, b, "reset_all_delete_editor",
							func() error {
								ids, err := (&ClientService{}).ResetAllClientsTraffic()
								gotIDs = ids
								return err
							},
							func(tx *gorm.DB) error {
								return tx.Delete(&model.Client{}, bClient.Id).Error
							},
							"clients_delete")
						ev = waitEv
						if prodErr != nil || editorErr != nil {
							t.Errorf("reset-all delete editor transaction failed prod=%v editor=%v", prodErr != nil, editorErr != nil)
						}
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					if len(gotIDs) != 1 || gotIDs[0] != 1 {
						t.Errorf("delete waiter reset returned inbound ids=%v want [1]", gotIDs)
					}
					if !clientTxnReload(t, db, a.Id).Enable {
						t.Errorf("delete waiter existing disabled client not enabled")
					}
					var deletedCount int64
					if err := db.Model(&model.Client{}).Where("id = ?", bClient.Id).Count(&deletedCount).Error; err != nil {
						t.Fatalf("count deleted reset-all client failed")
					}
					if deletedCount != 0 {
						t.Errorf("concurrently deleted client was revived")
					}
					uA := clientTxnUsage(t, db, a.Id)
					if uA.Cycle != 1 || uA.BaseUp != 100 {
						t.Errorf("delete waiter surviving client usage mismatch cycle=%d", uA.Cycle)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 || string(audits[0].Obj) != `"all"` {
						t.Errorf("delete waiter audit count mismatch count=%d", len(audits))
					}
					if LastUpdate == 0 {
						t.Errorf("delete waiter did not publish LastUpdate")
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
			t.Run("reverse_disable_revalidated", func(t *testing.T) {
				withClientTxnPostgres(t, "reverse_disable_revalidated", func(t *testing.T, db *gorm.DB) {
					prevLast := LastUpdate
					t.Cleanup(func() { LastUpdate = prevLast })
					resetAllSeedInbounds(t, db, 1)
					bClient := resetAllAddClient(t, db, &model.Client{Name: "reverse-disable-client"}, true, []uint{1})
					if err := db.Create(&model.ClientUsage{ClientId: bClient.Id, TotalUp: 200, TotalDown: 0, BaseUp: 0, BaseDown: 0, Cycle: 0, OnlineAt: 600}).Error; err != nil {
						t.Fatalf("seed reverse reset-all usage failed")
					}
					LastUpdate = 0
					var gotIDs []uint
					var ev clientTxnEvidence
					withClientTxnBarrier(t, db, func(t *testing.T, b *clientTxnBarrier) {
						editorTx := db.Begin()
						if editorTx.Error != nil {
							t.Fatalf("begin reverse reset-all editor tx failed")
						}
						committed := false
						defer func() {
							if !committed {
								_ = editorTx.Rollback().Error
							}
						}()
						if err := editorTx.Model(&model.Client{}).Where("id = ?", bClient.Id).UpdateColumns(map[string]any{"enable": false}).Error; err != nil {
							t.Fatalf("reverse reset-all editor update failed")
						}
						editorIdent, err := clientTxnCapturePGIdentity(editorTx)
						if err != nil {
							t.Fatalf("capture reverse reset-all editor identity failed")
						}
						editorKind := b.requirePIDKind(t, editorIdent.PID, "clients_update")
						prodCh := make(chan resetAllRunResult, 1)
						b.wg.Add(1)
						go func() {
							defer b.wg.Done()
							ids, err := (&ClientService{}).ResetAllClientsTraffic()
							prodCh <- resetAllRunResult{ids: ids, err: err}
						}()
						prodIdent := b.waitLockIdentity(t, false)
						ev = clientTxnObserveWait(t, db, "reset_all_reverse_disable",
							editorIdent, prodIdent.PID, editorKind, "clients_id_lock_for_update", "RowExclusiveLock")
						if err := editorTx.Commit().Error; err != nil {
							t.Errorf("reverse reset-all editor commit failed")
						} else {
							committed = true
						}
						var result resetAllRunResult
						select {
						case result = <-prodCh:
						case <-time.After(8 * time.Second):
							t.Fatalf("timed out waiting for reset-all after reverse editor commit")
						}
						gotIDs = result.ids
						if result.err != nil {
							t.Errorf("ResetAllClientsTraffic failed after reverse disable commit")
						}
						b.requirePIDKind(t, prodIdent.PID, "clients_id_lock_for_update")
						if b.captureError() {
							t.Errorf("lock barrier captured unexpected SQL/tx error")
						}
					})
					if len(gotIDs) != 1 || gotIDs[0] != 1 {
						t.Errorf("reverse reset-all returned inbound ids=%v want [1]", gotIDs)
					}
					if !clientTxnReload(t, db, bClient.Id).Enable {
						t.Errorf("reverse disabled client was not re-enabled after lock revalidation")
					}
					if u := clientTxnUsage(t, db, bClient.Id); u.Cycle != 1 || u.BaseUp != 200 || u.TotalUp != 200 {
						t.Errorf("reverse reset-all usage not reset cycle=%d", u.Cycle)
					}
					if audits := clientTxnAudits(t, db, "reset"); len(audits) != 1 || string(audits[0].Obj) != `"all"` {
						t.Errorf("reverse reset-all audit count mismatch count=%d", len(audits))
					}
					if LastUpdate == 0 {
						t.Errorf("reverse reset-all did not publish LastUpdate")
					}
					if !t.Failed() {
						clientTxnEmitEvidence(t, ev)
					}
				})
			})
		})
}

func prodChDuringTimeout(t *testing.T, ch <-chan resetAllRunResult) resetAllRunResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(8 * time.Second):
		t.Fatalf("timed out waiting for reset-all result")
	}
	return resetAllRunResult{}
}
