package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func clientRouteDomainSaveRuleConfig(t *testing.T, db *gorm.DB, ruleCount int, duplicate bool) {
	t.Helper()
	rules := make([]map[string]any, 0, ruleCount)
	for i := 0; i < ruleCount; i++ {
		index := i
		if duplicate {
			index = 0
		}
		rules = append(rules, map[string]any{
			"auth_user": []string{fmt.Sprintf("rd-sql-user-%d", index)},
			"action":    "route",
			"outbound":  fmt.Sprintf("rd-sql-tag-%d", index),
		})
	}
	cfg := map[string]any{
		"route": map[string]any{
			"final": "direct",
			"rules": rules,
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Setting{Key: "config", Value: string(raw)}).Error; err != nil {
		t.Fatal(err)
	}
}

// TestClientRouteDomainDeleteValidationSQLTrend measures SQL used by
// validateStoredRouteAgainstCurrentBindingsTargeted for 1/100/1000 distinct
// and duplicate route references on both backends. Per-reference queries must
// not grow linearly with references.
func TestClientRouteDomainDeleteValidationSQLTrend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, _, _, _ := clientRouteDomainSetup(t)
		rec := &clientPageSQLLogger{}
		previous := db.Logger
		db.Logger = rec
		t.Cleanup(func() { db.Logger = previous })
		var violations []string
		for _, duplicate := range []bool{false, true} {
			for _, count := range []int{1, 100, 1000} {
				clientRouteDomainSaveRuleConfig(t, db, count, duplicate)
				tx := db.Begin()
				if tx.Error != nil {
					t.Fatal(tx.Error)
				}
				rec.reset()
				start := time.Now()
				err := validateStoredRouteAgainstCurrentBindingsTargeted(tx)
				sqlCount := rec.count()
				elapsed := time.Since(start)
				_ = tx.Rollback().Error
				if err != nil {
					t.Fatalf("backend=%s duplicate=%v refs=%d validate: %v", db.Dialector.Name(), duplicate, count, err)
				}
				t.Logf("route-validation-sql backend=%s duplicate=%v refs=%d sql=%d elapsed=%s", db.Dialector.Name(), duplicate, count, sqlCount, elapsed)
				if duplicate && count == 1000 && sqlCount > 6 {
					violations = append(violations, fmt.Sprintf("duplicate refs=1000 sql=%d want<=6", sqlCount))
				}
				if !duplicate && count == 1000 && sqlCount > 16 {
					violations = append(violations, fmt.Sprintf("distinct refs=1000 sql=%d want<=16", sqlCount))
				}
			}
		}
		if len(violations) > 0 {
			t.Fatalf("per-reference SQL trend: %s", strings.Join(violations, "; "))
		}
	})
}

func TestClientRouteDomainRouteValidationGuardsDualBackend(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db, in1, _, _ := clientRouteDomainSetup(t)
		out := clientExactTagCreateOutbound(t, db, "rd-guard-out", 1080, "u", "p")
		bound := seedBatchClient(t, db, "rd-guard-user", "g", 0, 0, []uint{in1.Id})
		clientRouteDomainDirectBinding(t, db, bound.Id, out.Id)

		// Residual manual auth_user (exact bound client name) keeps its rule index.
		clientExactTagSetRoute(t, db, "direct", []map[string]any{
			{"auth_user": []string{bound.Name}, "action": "route", "outbound": "direct"},
		})
		tx := db.Begin()
		err := validateStoredRouteAgainstCurrentBindingsTargeted(tx)
		_ = tx.Rollback().Error
		if err == nil || !strings.Contains(err.Error(), "manual rule #1 targets client") {
			t.Fatalf("residual manual auth_user err=%v, want rule #1 client conflict", err)
		}

		// Residual nested logical auth_user keeps the outer rule index.
		clientExactTagSetRoute(t, db, "direct", []map[string]any{
			{"action": "sniff"},
			{"type": "logical", "mode": "or", "rules": []any{
				map[string]any{"auth_user": []string{bound.Name}, "action": "route", "outbound": "direct"},
			}},
		})
		tx = db.Begin()
		err = validateStoredRouteAgainstCurrentBindingsTargeted(tx)
		_ = tx.Rollback().Error
		if err == nil || !strings.Contains(err.Error(), "manual rule #2 targets client") {
			t.Fatalf("residual nested auth_user err=%v, want rule #2 client conflict", err)
		}

		// Manual outbound tag reference to bound outbound.
		clientExactTagSetRoute(t, db, "direct", []map[string]any{
			{"auth_user": []string{"someone-unbound"}, "action": "route", "outbound": out.Tag},
		})
		tx = db.Begin()
		err = validateStoredRouteAgainstCurrentBindingsTargeted(tx)
		_ = tx.Rollback().Error
		if err == nil || !strings.Contains(err.Error(), "references exclusively bound outbound") {
			t.Fatalf("residual manual outbound err=%v, want outbound conflict", err)
		}

		// Incomplete owner state (bound client with empty stored name) remains
		// present via LEFT JOIN as an empty owner and must reject, not skip.
		orphanOut := clientExactTagCreateOutbound(t, db, "rd-orphan-out", 1080, "u", "p")
		emptyName := model.Client{Name: "", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(&emptyName).Error; err != nil {
			t.Fatalf("create empty-name client fixture: %v", err)
		}
		clientRouteDomainDirectBinding(t, db, emptyName.Id, orphanOut.Id)
		clientExactTagSetRoute(t, db, "direct", []map[string]any{
			{"auth_user": []string{"someone-unbound"}, "action": "route", "outbound": orphanOut.Tag},
		})
		tx = db.Begin()
		err = validateStoredRouteAgainstCurrentBindingsTargeted(tx)
		_ = tx.Rollback().Error
		if err == nil || !strings.Contains(err.Error(), "references exclusively bound outbound") {
			t.Fatalf("incomplete owner state err=%v, want incomplete-state rejection", err)
		}
		// Malformed rule state must reject with the rule index, not be skipped.
		if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", `{"route":{"final":"direct","rules":[123]}}`).Error; err != nil {
			t.Fatal(err)
		}
		tx = db.Begin()
		err = validateStoredRouteAgainstCurrentBindingsTargeted(tx)
		_ = tx.Rollback().Error
		if err == nil || !strings.Contains(err.Error(), "manual rule #1 is not a JSON object") {
			t.Fatalf("malformed rule state err=%v, want indexed incomplete-rule rejection", err)
		}

		// Delete cleanup deleting the first candidate outbound must not leave a
		// later bound outbound as implicit default; whole deletion rolls back.
		if err := db.Exec("DELETE FROM client_egress_bindings").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("DELETE FROM outbounds").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		first := clientExactTagCreateOutbound(t, db, "rd-del-first", 1080, "u", "p")
		second := clientExactTagCreateOutbound(t, db, "rd-del-second", 1080, "u", "p")
		// A third existing bound client keeps second bound after first deletion.
		other := seedBatchClient(t, db, "rd-del-other", "g", 0, 0, []uint{in1.Id})
		clientRouteDomainDirectBinding(t, db, other.Id, second.Id)
		victim := seedBatchClient(t, db, "rd-del-victim", "g", 0, 0, []uint{in1.Id})
		clientExactTagSetRoute(t, db, "", []map[string]any{
			{"auth_user": []string{victim.Name}, "action": "route", "outbound": first.Tag},
		})
		tx = db.Begin()
		if tx.Error != nil {
			t.Fatal(tx.Error)
		}
		_, _, delErr := (&ClientService{}).DeleteClients(tx, []uint{victim.Id})
		_ = tx.Rollback().Error
		if delErr == nil || !strings.Contains(delErr.Error(), "route.final is unset and the first outbound") {
			t.Fatalf("multi-candidate implicit default delete err=%v, want post-delete rejection", delErr)
		}
		var victimCount, firstCount int64
		db.Model(&model.Client{}).Where("id = ?", victim.Id).Count(&victimCount)
		db.Model(&model.Outbound{}).Where("id = ?", first.Id).Count(&firstCount)
		if victimCount != 1 || firstCount != 1 {
			t.Fatalf("rejected implicit-default delete escaped rollback: victim=%d first=%d", victimCount, firstCount)
		}
	})
}
