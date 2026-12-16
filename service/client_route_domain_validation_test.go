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
