package service

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func round25ParseRules(t *testing.T, raw json.RawMessage) []map[string]interface{} {
	t.Helper()
	var obj struct {
		Rules []map[string]interface{} `json:"rules"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("stage=parse-route-rules errPresent=true type=%T", err)
	}
	return obj.Rules
}

func TestManagedRouteBindingNULPairBoundarySQLite(t *testing.T) {
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	t.Setenv("SUI_DB_ENV_FILE", t.TempDir()+"/database.env")
	db := clientPageSetup(t)
	round25CreateBindingDB(t, db, "a\x00b", "c")
	const manualUser = "a"
	const manualTag = "b\x00c"
	manualRule, err := json.Marshal(map[string]any{"auth_user": manualUser, "action": "route", "outbound": manualTag})
	if err != nil {
		t.Fatalf("stage=manual-rule-marshal errPresent=true")
	}
	routeRaw, err := json.Marshal(map[string]any{"final": "direct", "rules": []json.RawMessage{json.RawMessage(`{"action":"sniff"}`), manualRule}})
	if err != nil {
		t.Fatalf("stage=route-marshal errPresent=true")
	}
	injected, injectErr := injectManagedRouteRules(db, routeRaw)
	if injectErr != nil {
		t.Fatalf("stage=inject errPresent=true")
	}
	injectedRules := round25ParseRules(t, injected)
	manualPreserved := false
	generatedPreserved := false
	ruleHasUser := func(rule map[string]interface{}, want string) bool {
		if got, ok := rule["auth_user"].(string); ok {
			return got == want
		}
		if list, ok := rule["auth_user"].([]interface{}); ok && len(list) == 1 {
			got, ok := list[0].(string)
			return ok && got == want
		}
		return false
	}
	for _, rule := range injectedRules {
		if rule["auth_user"] == manualUser && rule["outbound"] == manualTag {
			manualPreserved = true
		}
		if ruleHasUser(rule, "a\x00b") && rule["outbound"] == "c" {
			generatedPreserved = true
		}
	}
	t.Logf("ROUND25_NUL_INJECT rules=%d manualPreserved=%t generatedPreserved=%t", len(injectedRules), manualPreserved, generatedPreserved)
	if !manualPreserved {
		t.Errorf("inject dropped a distinct manual rule whose literal pair collides under NUL concatenation")
	}
	if !generatedPreserved || len(injectedRules) != 3 {
		t.Errorf("inject generated/rule count mismatch rules=%d generated=%t", len(injectedRules), generatedPreserved)
	}

	genPairRule, err := json.Marshal(map[string]any{"auth_user": "a\x00b", "action": "route", "outbound": "c"})
	if err != nil {
		t.Fatalf("stage=gen-rule-marshal errPresent=true")
	}
	canonicalRoute, err := json.Marshal(map[string]any{"final": "direct", "rules": []json.RawMessage{json.RawMessage(`{"action":"sniff"}`), genPairRule, manualRule}})
	if err != nil {
		t.Fatalf("stage=canonical-marshal errPresent=true")
	}
	configRaw, err := json.Marshal(map[string]json.RawMessage{"route": canonicalRoute, "log": json.RawMessage(`{"level":"warn"}`)})
	if err != nil {
		t.Fatalf("stage=config-marshal errPresent=true")
	}
	stripped, stripErr := stripManagedRouteRules(db, configRaw)
	stripOK := stripErr == nil
	stripManualPreserved := false
	stripGeneratedGone := true
	strippedCount := 0
	if stripOK {
		var conf struct {
			Route struct {
				Rules []map[string]interface{} `json:"rules"`
			} `json:"route"`
		}
		if err := json.Unmarshal(stripped, &conf); err != nil {
			t.Fatalf("stage=parse-stripped errPresent=true")
		}
		strippedCount = len(conf.Route.Rules)
		for _, rule := range conf.Route.Rules {
			if rule["auth_user"] == manualUser && rule["outbound"] == manualTag {
				stripManualPreserved = true
			}
			if ruleHasUser(rule, "a\x00b") && rule["outbound"] == "c" {
				stripGeneratedGone = false
			}
		}
	}
	t.Logf("ROUND25_NUL_STRIP stripOK=%t rules=%d manualPreserved=%t generatedGone=%t", stripOK, strippedCount, stripManualPreserved, stripGeneratedGone)
	if !stripOK {
		t.Errorf("strip rejected a valid canonical route because a distinct manual rule collides under NUL concatenation")
	} else if !stripManualPreserved || strippedCount != 2 {
		t.Errorf("strip did not preserve exactly the distinct manual rule: manual=%t rules=%d", stripManualPreserved, strippedCount)
	}
}

func round25CreateBindingDB(t *testing.T, db *gorm.DB, clientName, outboundTag string) (uint, uint) {
	t.Helper()
	client := &model.Client{Name: clientName, Enable: true, Config: json.RawMessage(`{"mixed":{"username":"round25","password":"pw"}}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
	if err := db.Create(client).Error; err != nil {
		t.Fatalf("stage=create-client errPresent=true")
	}
	outbound := &model.Outbound{Type: "socks", Tag: outboundTag, Options: json.RawMessage(`{"server":"203.0.113.5","server_port":1080}`)}
	if err := db.Create(outbound).Error; err != nil {
		t.Fatalf("stage=create-outbound errPresent=true")
	}
	if err := db.Create(&model.ClientEgressBinding{ClientId: client.Id, OutboundId: outbound.Id, CreatedAt: 1}).Error; err != nil {
		t.Fatalf("stage=create-binding errPresent=true")
	}
	return client.Id, outbound.Id
}

func TestManagedRouteRuleBlockBehaviorBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		round25CreateBindingDB(t, db, "block-a", " out-block-a ")
		round25CreateBindingDB(t, db, "block-b", "out-block-b")
		sniff := json.RawMessage(`{"action":"sniff"}`)
		hijack := json.RawMessage(`{"action":"hijack-dns"}`)
		manualDomain := json.RawMessage(`{"domain":["adjacent.invalid"],"outbound":"direct"}`)
		manualReject := json.RawMessage(`{"auth_user":"block-a","action":"reject","outbound":" out-block-a "}`)
		manualExtra := json.RawMessage(`{"auth_user":"block-a","action":"route","outbound":" out-block-a ","domain":["extra.invalid"]}`)
		manualScalar := json.RawMessage(`"rule-scalar"`)
		genA, err := json.Marshal(map[string]any{"auth_user": "block-a", "action": "route", "outbound": " out-block-a "})
		if err != nil {
			t.Fatalf("stage=gen-a-marshal errPresent=true")
		}
		genB, err := json.Marshal(map[string]any{"auth_user": "block-b", "action": "route", "outbound": "out-block-b"})
		if err != nil {
			t.Fatalf("stage=gen-b-marshal errPresent=true")
		}
		makeConfig := func(rules ...json.RawMessage) json.RawMessage {
			t.Helper()
			routeRaw, err := json.Marshal(map[string]any{"final": "direct", "rules": rules})
			if err != nil {
				t.Fatalf("stage=behavior-route-marshal errPresent=true")
			}
			cfg, err := json.Marshal(map[string]json.RawMessage{"route": routeRaw, "log": json.RawMessage(`{"level":"warn"}`)})
			if err != nil {
				t.Fatalf("stage=behavior-config-marshal errPresent=true")
			}
			return cfg
		}
		baseRoute, err := json.Marshal(map[string]any{"final": "direct", "rules": []json.RawMessage{sniff, hijack, manualDomain, manualReject, manualExtra, manualScalar}})
		if err != nil {
			t.Fatalf("stage=behavior-base-route-marshal errPresent=true")
		}
		injected, err := injectManagedRouteRules(db, baseRoute)
		if err != nil {
			t.Fatalf("stage=behavior-inject errPresent=true")
		}
		asMap := func(value interface{}) map[string]interface{} {
			m, _ := value.(map[string]interface{})
			return m
		}
		rules := round25ParseRulesAny(t, injected, false)
		if len(rules) != 8 {
			t.Fatalf("behavior inject complete/manual/order mismatch rules=%d", len(rules))
		}
		injectChecks := []bool{
			asMap(rules[0])["action"] == "sniff",
			asMap(rules[1])["action"] == "hijack-dns",
			asMap(rules[2])["outbound"] == " out-block-a ",
			asMap(rules[3])["outbound"] == "out-block-b",
			asMap(rules[4])["domain"] != nil,
			asMap(rules[5])["action"] == "reject",
			asMap(rules[6])["domain"] != nil,
			rules[7] == "rule-scalar",
		}
		for i, ok := range injectChecks {
			if !ok {
				t.Fatalf("behavior inject rule order/content mismatch index=%d", i)
			}
		}
		stripped, err := stripManagedRouteRules(db, makeConfig(sniff, hijack, genA, genB, manualDomain, manualReject, manualExtra, manualScalar))
		if err != nil {
			t.Fatalf("stage=behavior-strip-complete errPresent=true")
		}
		strippedRules := round25ParseRulesAny(t, stripped, true)
		if len(strippedRules) != 6 {
			t.Fatalf("behavior strip complete/manual/order mismatch rules=%d", len(strippedRules))
		}
		stripChecks := []bool{
			asMap(strippedRules[0])["action"] == "sniff",
			asMap(strippedRules[1])["action"] == "hijack-dns",
			asMap(strippedRules[2])["domain"] != nil,
			asMap(strippedRules[3])["action"] == "reject",
			asMap(strippedRules[4])["domain"] != nil,
			strippedRules[5] == "rule-scalar",
		}
		for i, ok := range stripChecks {
			if !ok {
				t.Fatalf("behavior strip rule order/content mismatch index=%d", i)
			}
		}
		noManagedPath, err := stripManagedRouteRules(db, makeConfig(sniff, manualDomain, manualReject, manualExtra, manualScalar))
		if err != nil {
			t.Fatalf("stage=behavior-strip-no-managed errPresent=true")
		}
		var originalObj, returnedObj interface{}
		_ = json.Unmarshal(makeConfig(sniff, manualDomain, manualReject, manualExtra, manualScalar), &originalObj)
		_ = json.Unmarshal(noManagedPath, &returnedObj)
		if !reflect.DeepEqual(originalObj, returnedObj) {
			t.Fatal("behavior strip no-managed changed input config")
		}
		type errCase struct {
			name  string
			rules []json.RawMessage
			want  string
		}
		errCases := []errCase{
			{"duplicate", []json.RawMessage{sniff, genA, genA, genB}, "duplicate managed route rule at rule #3"},
			{"shifted", []json.RawMessage{sniff, manualDomain, genA, genB}, "managed route rules were moved or modified at rule #2; rebind through the exclusive binding instead of editing generated rules"},
			{"missing", []json.RawMessage{sniff, genA}, "the managed route block is incomplete or was moved; keep the generated auth_user rules together after sniff/hijack-dns"},
			{"moved-tail", []json.RawMessage{sniff, genA, genB, manualDomain, genA}, "managed route rule was moved after manual rules (rule #5); update the binding instead"},
		}
		for _, tc := range errCases {
			_, err := stripManagedRouteRules(db, makeConfig(tc.rules...))
			if err == nil || strings.TrimSpace(err.Error()) != tc.want {
				t.Fatalf("behavior strip %s error mismatch present=%t", tc.name, err != nil)
			}
		}
		t.Logf("ROUND25_BLOCK_BEHAVIOR backend=%s completeInject=8 completeStrip=6 noManagedUnchanged=true duplicateShiftMissingTailExact=true", db.Dialector.Name())
	})
}

func round25ParseRulesAny(t *testing.T, raw json.RawMessage, wrapped bool) []interface{} {
	t.Helper()
	var rules []json.RawMessage
	if wrapped {
		var obj struct {
			Route struct {
				Rules []json.RawMessage `json:"rules"`
			} `json:"route"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("stage=parse-wrapped-rules errPresent=true type=%T", err)
		}
		rules = obj.Route.Rules
	} else {
		var obj struct {
			Rules []json.RawMessage `json:"rules"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatalf("stage=parse-rules errPresent=true type=%T", err)
		}
		rules = obj.Rules
	}
	out := make([]interface{}, 0, len(rules))
	for _, rule := range rules {
		var value interface{}
		if err := json.Unmarshal(rule, &value); err != nil {
			t.Fatalf("stage=parse-rule-value errPresent=true type=%T", err)
		}
		out = append(out, value)
	}
	return out
}
