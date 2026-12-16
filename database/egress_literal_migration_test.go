package database_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/cmd/migration"
	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

type literalConflictKey struct {
	kind      string
	objectID  uint
	relatedID uint
}

type literalScenario struct {
	name                   string
	final                  string
	rules                  []string
	outbounds              []model.Outbound
	clients                []model.Client
	batches                []model.ImportBatch
	existingBindings       []model.ClientEgressBinding
	wantPlans              []database.EgressBindingPlan
	wantConflicts          []literalConflictKey
	wantBindings           [][2]uint
	wantRules              []string
	wantMarkerRemovedRules int
}

func literalMarshal(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func literalExactRule(t *testing.T, user, outbound string) string {
	t.Helper()
	return string(literalMarshal(t, map[string]any{
		"auth_user": []string{user},
		"action":    "route",
		"outbound":  outbound,
	}))
}

func literalConfigJSON(t *testing.T, final string, rules []string) string {
	t.Helper()
	route := map[string]json.RawMessage{
		"final": literalMarshal(t, final),
		"rules": json.RawMessage("[" + strings.Join(rules, ",") + "]"),
	}
	return string(literalMarshal(t, map[string]json.RawMessage{
		"route":     literalMarshal(t, route),
		"outbounds": json.RawMessage(`[{"type":"direct","tag":"direct"}]`),
	}))
}

func literalOutbound(id uint, outboundType, tag string) model.Outbound {
	return model.Outbound{
		Id: id, Type: outboundType, Tag: tag,
		Options: json.RawMessage(`{"server":"203.0.113.7","server_port":1080}`),
	}
}

func literalClient(id uint, name string) model.Client {
	return model.Client{
		Id: id, Name: name, Enable: true,
		Config:   json.RawMessage(`{}`),
		Inbounds: json.RawMessage(`[]`),
		Links:    json.RawMessage(`[]`),
	}
}

func literalBatch(t *testing.T, id uint, batchID string, clientID uint, clientName, outboundTag string) model.ImportBatch {
	t.Helper()
	result := string(literalMarshal(t, map[string]any{
		"items": []map[string]any{{
			"clientId": clientID, "clientName": clientName, "outboundTag": outboundTag,
		}},
	}))
	return model.ImportBatch{
		Id: id, BatchId: batchID, Actor: "admin", IdemKey: batchID,
		RequestHash: batchID, Group: "G", Count: 1, Status: "applied",
		Request: `{}`, Result: result, CreatedAt: int64(id), AppliedAt: int64(id),
	}
}

func seedLiteralFixture(t *testing.T, raw *gorm.DB, s literalScenario) {
	t.Helper()
	preflightCopy := strings.HasSuffix(s.name, "-preflight-copy")
	rows := []any{
		&model.Setting{Key: "version", Value: config.GetVersion()},
		&model.Setting{Key: "secret", Value: "literal-secret-keep"},
		&model.Setting{Key: "config", Value: literalConfigJSON(t, s.final, s.rules)},
	}
	for i := range s.outbounds {
		rows = append(rows, &s.outbounds[i])
	}
	for i := range s.clients {
		rows = append(rows, &s.clients[i])
	}
	for i := range s.batches {
		rows = append(rows, &s.batches[i])
	}
	for _, row := range rows {
		if err := raw.Create(row).Error; err != nil {
			t.Fatalf("seed literal fixture %T: %v", row, err)
		}
	}
	if len(s.existingBindings) > 0 || preflightCopy {
		if err := raw.AutoMigrate(&model.ClientEgressBinding{}); err != nil {
			t.Fatalf("create client_egress_bindings table: %v", err)
		}
		for i := range s.existingBindings {
			if err := raw.Create(&s.existingBindings[i]).Error; err != nil {
				t.Fatalf("seed existing binding: %v", err)
			}
		}
	}
}

func buildLiteralOldDB(t *testing.T, backend string, s literalScenario) string {
	t.Helper()
	var dsn string
	if backend == config.DBPostgres {
		dsn = newTestPostgres(t)
	} else {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SUI_DB_FOLDER", dir)
		t.Setenv("SUI_DB_TYPE", "")
		t.Setenv("SUI_DB_DSN", "")
		dsn = config.GetDBPath()
	}
	raw := openRawOldDatabase(t, backend, dsn)
	seedLiteralFixture(t, raw, s)
	closeGormTest(raw)
	return dsn
}

func copyLiteralFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

func openLiteralPreflightDB(t *testing.T, backend, originalDSN string, s literalScenario) *gorm.DB {
	t.Helper()
	if backend == config.DBPostgres {
		dsn := newTestPostgres(t)
		raw := openRawOldDatabase(t, backend, dsn)
		seedLiteralFixture(t, raw, s)
		if len(s.existingBindings) == 0 {
			if err := raw.AutoMigrate(&model.ClientEgressBinding{}); err != nil {
				t.Fatalf("create preflight client_egress_bindings table: %v", err)
			}
		}
		return raw
	}
	dsn := filepath.Join(t.TempDir(), "preflight.db")
	copyLiteralFile(t, originalDSN, dsn)
	raw := openRawOldDatabase(t, config.DBSQLite, dsn)
	if len(s.existingBindings) == 0 {
		if err := raw.AutoMigrate(&model.ClientEgressBinding{}); err != nil {
			t.Fatalf("create preflight client_egress_bindings table: %v", err)
		}
	}
	return raw
}

func literalPlanStrings(plans []database.EgressBindingPlan) []string {
	out := make([]string, 0, len(plans))
	for _, p := range plans {
		out = append(out, fmt.Sprintf("client=%d outbound=%d name=%q tag=%q batch=%q remove=%v",
			p.ClientID, p.OutboundID, p.ClientName, p.OutboundTag, p.ImportBatch, p.RemoveRules))
	}
	sort.Strings(out)
	return out
}

func literalConflictStrings(conflicts []database.DataConflict) []string {
	out := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		out = append(out, fmt.Sprintf("%s|%d|%d", c.Kind, c.ObjectID, c.RelatedID))
	}
	sort.Strings(out)
	return out
}

func literalWantPlans(plans []database.EgressBindingPlan) []string {
	want := make([]string, 0, len(plans))
	for _, p := range plans {
		want = append(want, fmt.Sprintf("client=%d outbound=%d name=%q tag=%q batch=%q remove=%v",
			p.ClientID, p.OutboundID, p.ClientName, p.OutboundTag, p.ImportBatch, p.RemoveRules))
	}
	sort.Strings(want)
	return want
}

func literalWantConflicts(conflicts []literalConflictKey) []string {
	want := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		want = append(want, fmt.Sprintf("%s|%d|%d", c.kind, c.objectID, c.relatedID))
	}
	sort.Strings(want)
	return want
}

func compactLiteralJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatalf("compact stored JSON: %v", err)
	}
	return buf.String()
}

func verifyLiteralState(t *testing.T, db *gorm.DB, s literalScenario, round int, initialConfig string, initialBindings string, initialMarker string) (string, string, string) {
	t.Helper()
	label := fmt.Sprintf("%s/%s/round=%d", s.name, "db", round)

	var bindings []model.ClientEgressBinding
	if err := db.Order("client_id asc, outbound_id asc").Find(&bindings).Error; err != nil {
		t.Fatalf("%s read bindings: %v", label, err)
	}
	gotBindings := make([]string, 0, len(bindings))
	for _, b := range bindings {
		gotBindings = append(gotBindings, fmt.Sprintf("%d->%d", b.ClientId, b.OutboundId))
	}
	gotBindingStr := strings.Join(gotBindings, ",")
	wantBindingParts := make([]string, 0, len(s.wantBindings))
	for _, pair := range s.wantBindings {
		wantBindingParts = append(wantBindingParts, fmt.Sprintf("%d->%d", pair[0], pair[1]))
	}
	wantBindingStr := strings.Join(wantBindingParts, ",")
	t.Logf("%s bindings=%s", label, gotBindingStr)
	if gotBindingStr != wantBindingStr {
		t.Errorf("bindings = %s, want %s", gotBindingStr, wantBindingStr)
	}

	var setting model.Setting
	if err := db.Where("key = ?", "config").First(&setting).Error; err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	var stored struct {
		Route struct {
			Final json.RawMessage   `json:"final"`
			Rules []json.RawMessage `json:"rules"`
		} `json:"route"`
	}
	if err := json.Unmarshal([]byte(setting.Value), &stored); err != nil {
		t.Fatalf("stored config JSON invalid: %v", err)
	}
	var gotFinal string
	if err := json.Unmarshal(stored.Route.Final, &gotFinal); err != nil {
		t.Fatalf("stored route.final invalid: %v", err)
	}
	if gotFinal != s.final {
		t.Errorf("stored route.final = %q, want exact %q", gotFinal, s.final)
	}
	gotRules := make([]string, 0, len(stored.Route.Rules))
	for _, raw := range stored.Route.Rules {
		gotRules = append(gotRules, compactLiteralJSON(t, raw))
	}
	wantRules := make([]string, 0, len(s.wantRules))
	for _, raw := range s.wantRules {
		wantRules = append(wantRules, compactLiteralJSON(t, []byte(raw)))
	}
	t.Logf("%s final=%q rules=%v", label, gotFinal, gotRules)
	if fmt.Sprint(gotRules) != fmt.Sprint(wantRules) {
		t.Errorf("stored rules = %v, want exact order %v", gotRules, wantRules)
	}

	var marker model.Setting
	if err := db.Where("key = ?", "migration_02b_client_egress_bindings").First(&marker).Error; err != nil {
		t.Fatalf("read 02B marker: %v", err)
	}
	wantMarker := fmt.Sprintf("bindings=%d;conflicts=%d;removed_rules=%d",
		len(s.wantPlans), len(s.wantConflicts), s.wantMarkerRemovedRules)
	t.Logf("%s marker=%q", label, marker.Value)
	if marker.Value != wantMarker {
		t.Errorf("02B marker = %q, want %q", marker.Value, wantMarker)
	}

	var outbounds []model.Outbound
	if err := db.Order("id asc").Find(&outbounds).Error; err != nil {
		t.Fatalf("read outbounds: %v", err)
	}
	gotOutbounds := make([]string, 0, len(outbounds))
	for _, o := range outbounds {
		gotOutbounds = append(gotOutbounds, fmt.Sprintf("%d:%s:%q", o.Id, o.Type, o.Tag))
	}
	wantOutboundParts := make([]string, 0, len(s.outbounds))
	for _, o := range s.outbounds {
		wantOutboundParts = append(wantOutboundParts, fmt.Sprintf("%d:%s:%q", o.Id, o.Type, o.Tag))
	}
	sort.Strings(gotOutbounds)
	sort.Strings(wantOutboundParts)
	t.Logf("%s outbounds=%v", label, gotOutbounds)
	if strings.Join(gotOutbounds, ",") != strings.Join(wantOutboundParts, ",") {
		t.Errorf("outbounds changed: got %v want %v", gotOutbounds, wantOutboundParts)
	}

	if round > 0 {
		if setting.Value != initialConfig {
			t.Errorf("config changed on reopen round %d", round)
		}
		if gotBindingStr != initialBindings {
			t.Errorf("bindings changed on reopen round %d: %s vs %s", round, gotBindingStr, initialBindings)
		}
		if marker.Value != initialMarker {
			t.Errorf("marker changed on reopen round %d: %s vs %s", round, marker.Value, initialMarker)
		}
	}
	return setting.Value, gotBindingStr, marker.Value
}

func runLiteralScenario(t *testing.T, backend string, s literalScenario) {
	t.Helper()
	originalDSN := buildLiteralOldDB(t, backend, s)

	preflightCopy := s
	preflightCopy.name = s.name + "-preflight-copy"
	preDB := openLiteralPreflightDB(t, backend, originalDSN, preflightCopy)
	report, plans, err := database.PreflightEgressBindings(preDB)
	closeGormTest(preDB)
	if err != nil {
		t.Fatalf("PreflightEgressBindings: %v", err)
	}
	t.Logf("PREFLIGHT scenario=%s backend=%s valid=%v counts=%v plans=%v conflicts=%v",
		s.name, backend, report.Valid, report.Counts, literalPlanStrings(plans), literalConflictStrings(report.Conflicts))
	if !report.Valid {
		t.Errorf("preflight report invalid: %+v", report)
	}
	if got, want := literalPlanStrings(plans), literalWantPlans(s.wantPlans); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("preflight plans = %v, want %v", got, want)
	}
	if got, want := literalConflictStrings(report.Conflicts), literalWantConflicts(s.wantConflicts); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("preflight conflicts = %v, want %v", got, want)
	}

	configureBackend(t, backend, originalDSN)
	if backend == config.DBSQLite {
		if err := migration.MigrateDb(); err != nil {
			t.Fatalf("MigrateDb: %v", err)
		}
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB after MigrateDb: %v", err)
		}
	} else {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("InitDB: %v", err)
		}
	}
	defer closeDB(t)
	db := database.GetDB()
	initialConfig, initialBindings, initialMarker := verifyLiteralState(t, db, s, 0, "", "", "")
	for round := 1; round <= 2; round++ {
		closeDB(t)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatalf("reopen round %d InitDB: %v", round, err)
		}
		db = database.GetDB()
		verifyLiteralState(t, db, s, round, initialConfig, initialBindings, initialMarker)
	}
}

func TestEgressLiteralOldDBMigrationScenarios(t *testing.T) {
	direct := literalOutbound(22, "direct", "direct")
	plainA := literalOutbound(21, "socks", "exit-A")
	paddedA := literalOutbound(20, "socks", " exit-A ")
	sniff := `{"action":"sniff"}`
	hijack := `{"protocol":["dns"],"action":"hijack-dns"}`

	scenarios := []func(t *testing.T) literalScenario{
		func(t *testing.T) literalScenario {
			// Historical batch claims plain exit-A, but the stored rule is
			// literally " exit-A ". It must not bind plain or strip padded.
			rules := []string{sniff, hijack, literalExactRule(t, "alice", " exit-A ")}
			return literalScenario{
				name: "padded-rule-vs-plain-batch", final: "direct", rules: rules,
				outbounds: []model.Outbound{paddedA, plainA, direct},
				clients:   []model.Client{literalClient(1, "alice")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-padded-plain", 1, "alice", "exit-A")},
				wantPlans: nil,
				wantConflicts: []literalConflictKey{
					{kind: "route_override", objectID: 1, relatedID: 21},
				},
				wantBindings:           [][2]uint{},
				wantRules:              rules,
				wantMarkerRemovedRules: 0,
			}
		},
		func(t *testing.T) literalScenario {
			// Reverse: batch claims padded " exit-A ", rule is plain exit-A.
			rules := []string{sniff, hijack, literalExactRule(t, "bob", "exit-A")}
			return literalScenario{
				name: "reverse-plain-rule-vs-padded-batch", final: "direct", rules: rules,
				outbounds: []model.Outbound{paddedA, plainA, direct},
				clients:   []model.Client{literalClient(1, "bob")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-reverse", 1, "bob", " exit-A ")},
				wantPlans: nil,
				wantConflicts: []literalConflictKey{
					{kind: "route_override", objectID: 1, relatedID: 20},
				},
				wantBindings:           [][2]uint{},
				wantRules:              rules,
				wantMarkerRemovedRules: 0,
			}
		},
		func(t *testing.T) literalScenario {
			// route.final is the padded sibling, not the plain candidate tag.
			// The exact plain managed rule is still exclusive and removable.
			rules := []string{sniff, hijack, literalExactRule(t, "carol", "exit-A")}
			return literalScenario{
				name: "padded-final-does-not-hit-plain-candidate", final: " exit-A ", rules: rules,
				outbounds: []model.Outbound{paddedA, plainA, direct},
				clients:   []model.Client{literalClient(1, "carol")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-final-plain", 1, "carol", "exit-A")},
				wantPlans: []database.EgressBindingPlan{{
					ClientID: 1, OutboundID: 21, ClientName: "carol", OutboundTag: "exit-A",
					ImportBatch: "batch-final-plain", RemoveRules: []int{2},
				}},
				wantConflicts:          nil,
				wantBindings:           [][2]uint{{1, 21}},
				wantRules:              []string{sniff, hijack},
				wantMarkerRemovedRules: 1,
			}
		},
		func(t *testing.T) literalScenario {
			// route.final is literally the padded candidate tag; it is shared,
			// so even the exact padded rule must be preserved with outbound_shared.
			rules := []string{sniff, hijack, literalExactRule(t, "frank", " exit-A ")}
			return literalScenario{
				name: "padded-final-shared-with-padded-candidate", final: " exit-A ", rules: rules,
				outbounds: []model.Outbound{paddedA, plainA, direct},
				clients:   []model.Client{literalClient(1, "frank")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-final-padded", 1, "frank", " exit-A ")},
				wantPlans: nil,
				wantConflicts: []literalConflictKey{
					{kind: "outbound_shared", objectID: 1, relatedID: 20},
				},
				wantBindings:           [][2]uint{},
				wantRules:              rules,
				wantMarkerRemovedRules: 0,
			}
		},
		func(t *testing.T) literalScenario {
			// Another client's manual rule uses a different literal tag. It
			// must not be collapsed into the same outbound tag and must stay.
			rules := []string{
				sniff, hijack,
				literalExactRule(t, "dave", "exit-A"),
				literalExactRule(t, "erin", " exit-A "),
			}
			return literalScenario{
				name: "other-client-different-literal-rule", final: "direct", rules: rules,
				outbounds: []model.Outbound{paddedA, plainA, direct},
				clients:   []model.Client{literalClient(1, "dave"), literalClient(2, "erin")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-dave-plain", 1, "dave", "exit-A")},
				wantPlans: []database.EgressBindingPlan{{
					ClientID: 1, OutboundID: 21, ClientName: "dave", OutboundTag: "exit-A",
					ImportBatch: "batch-dave-plain", RemoveRules: []int{2},
				}},
				wantConflicts: []literalConflictKey{
					{kind: "manual_route_preserved", objectID: 2, relatedID: 0},
				},
				wantBindings:           [][2]uint{{1, 21}},
				wantRules:              []string{sniff, hijack, literalExactRule(t, "erin", " exit-A ")},
				wantMarkerRemovedRules: 1,
			}
		},
		func(t *testing.T) literalScenario {
			// Another client's manual rule genuinely uses the same literal
			// plain tag, so plain is shared and must not be bound or stripped.
			rules := []string{
				sniff, hijack,
				literalExactRule(t, "dave", "exit-A"),
				literalExactRule(t, "erin", "exit-A"),
			}
			return literalScenario{
				name: "other-client-same-literal-shared", final: "direct", rules: rules,
				outbounds: []model.Outbound{paddedA, plainA, direct},
				clients:   []model.Client{literalClient(1, "dave"), literalClient(2, "erin")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-dave-shared", 1, "dave", "exit-A")},
				wantPlans: nil,
				wantConflicts: []literalConflictKey{
					{kind: "outbound_shared", objectID: 1, relatedID: 21},
					{kind: "manual_route_preserved", objectID: 2, relatedID: 0},
				},
				wantBindings:           [][2]uint{},
				wantRules:              rules,
				wantMarkerRemovedRules: 0,
			}
		},
		func(t *testing.T) literalScenario {
			// Existing plain binding is topped up during backfill. A padded rule
			// for the same client is a different literal and must not be removed.
			rules := []string{sniff, hijack, literalExactRule(t, "gina", " exit-A ")}
			return literalScenario{
				name: "existing-binding-keeps-different-literal-rule", final: "direct", rules: rules,
				outbounds:        []model.Outbound{paddedA, plainA, direct},
				clients:          []model.Client{literalClient(1, "gina")},
				batches:          []model.ImportBatch{literalBatch(t, 1, "batch-gina-existing", 1, "gina", "exit-A")},
				existingBindings: []model.ClientEgressBinding{{ClientId: 1, OutboundId: 21}},
				wantPlans: []database.EgressBindingPlan{{
					ClientID: 1, OutboundID: 21, ClientName: "gina", OutboundTag: "exit-A",
					ImportBatch: "batch-gina-existing", RemoveRules: nil,
				}},
				wantConflicts:          nil,
				wantBindings:           [][2]uint{{1, 21}},
				wantRules:              rules,
				wantMarkerRemovedRules: 0,
			}
		},
		func(t *testing.T) literalScenario {
			// Independent valid control on another literal padded tag.
			paddedB := literalOutbound(24, "socks", " exit-B ")
			plainB := literalOutbound(25, "socks", "exit-B")
			rules := []string{sniff, hijack, literalExactRule(t, "kate", " exit-B ")}
			return literalScenario{
				name: "control-valid-padded-literal", final: "direct", rules: rules,
				outbounds: []model.Outbound{paddedB, plainB, direct},
				clients:   []model.Client{literalClient(1, "kate")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-kate-padded-b", 1, "kate", " exit-B ")},
				wantPlans: []database.EgressBindingPlan{{
					ClientID: 1, OutboundID: 24, ClientName: "kate", OutboundTag: " exit-B ",
					ImportBatch: "batch-kate-padded-b", RemoveRules: []int{2},
				}},
				wantConflicts:          nil,
				wantBindings:           [][2]uint{{1, 24}},
				wantRules:              []string{sniff, hijack},
				wantMarkerRemovedRules: 1,
			}
		},
		func(t *testing.T) literalScenario {
			// Independent valid plain control: only the generated signature is
			// stripped; a later nested manual rule and its order stay intact.
			paddedC := literalOutbound(27, "socks", " exit-C ")
			plainC := literalOutbound(26, "socks", "exit-C")
			nested := `{"type":"logical","mode":"and","rules":[{"auth_user":["liam"],"domain":["example.org"]}],"action":"route","outbound":" exit-C "}`
			rules := []string{sniff, hijack, literalExactRule(t, "liam", "exit-C"), nested}
			return literalScenario{
				name: "control-valid-plain-literal-preserves-nested", final: "direct", rules: rules,
				outbounds: []model.Outbound{plainC, paddedC, direct},
				clients:   []model.Client{literalClient(1, "liam")},
				batches:   []model.ImportBatch{literalBatch(t, 1, "batch-liam-plain-c", 1, "liam", "exit-C")},
				wantPlans: []database.EgressBindingPlan{{
					ClientID: 1, OutboundID: 26, ClientName: "liam", OutboundTag: "exit-C",
					ImportBatch: "batch-liam-plain-c", RemoveRules: []int{2},
				}},
				wantConflicts:          nil,
				wantBindings:           [][2]uint{{1, 26}},
				wantRules:              []string{sniff, hijack, nested},
				wantMarkerRemovedRules: 1,
			}
		},
	}

	for _, makeScenario := range scenarios {
		s := makeScenario(t)
		t.Run(s.name, func(t *testing.T) {
			for _, backend := range []string{config.DBSQLite, config.DBPostgres} {
				t.Run(backend, func(t *testing.T) {
					runLiteralScenario(t, backend, s)
				})
			}
		})
	}
}

func TestEgressLiteralRuleHelpersExactTags(t *testing.T) {
	padded := json.RawMessage(`{"auth_user":["alice"],"action":"route","outbound":" exit-A "}`)
	plain := json.RawMessage(`{"auth_user":["alice"],"action":"route","outbound":"exit-A"}`)
	actionSpaced := json.RawMessage(`{"auth_user":"alice","action":" route ","outbound":" exit-A "}`)
	nested := json.RawMessage(`{"type":"logical","mode":"and","rules":[{"auth_user":["alice"],"domain":["example.org"]}],"action":"route","outbound":" exit-A "}`)
	nestedOther := json.RawMessage(`{"type":"logical","mode":"and","rules":[{"auth_user":["alice"],"domain":["example.org"]}],"action":"route","outbound":" exit-D "}`)

	if user, tag, ok := database.ExactManagedRulePair(padded); !ok || user != "alice" || tag != " exit-A " {
		t.Fatalf("padded ExactManagedRulePair = %q %q %v", user, tag, ok)
	}
	if user, tag, ok := database.ExactManagedRulePair(actionSpaced); !ok || user != "alice" || tag != " exit-A " {
		t.Fatalf("actionSpaced ExactManagedRulePair = %q %q %v", user, tag, ok)
	}
	if user, tag, ok := database.ExactManagedRulePair(plain); !ok || user != "alice" || tag != "exit-A" {
		t.Fatalf("plain ExactManagedRulePair = %q %q %v", user, tag, ok)
	}
	if _, _, ok := database.ExactManagedRulePair(nested); ok {
		t.Fatal("nested logical rule accepted as exact managed pair")
	}
	if action, tag, ok := database.RouteRuleSummary(actionSpaced); !ok || action != "route" || tag != " exit-A " {
		t.Fatalf("actionSpaced RouteRuleSummary = %q %q %v", action, tag, ok)
	}
	if action, tag, ok := database.RouteRuleSummary(nested); !ok || action != "route" || tag != " exit-A " {
		t.Fatalf("nested RouteRuleSummary = %q %q %v", action, tag, ok)
	}
	if !database.IsExactManagedRule(padded, "alice", " exit-A ") || database.IsExactManagedRule(padded, "alice", "exit-A") {
		t.Fatal("IsExactManagedRule collapsed literal padded/plain tags")
	}
	if !database.IsExactManagedRule(plain, "alice", "exit-A") || database.IsExactManagedRule(plain, "alice", " exit-A ") {
		t.Fatal("IsExactManagedRule collapsed plain/padded tags")
	}

	rules := []json.RawMessage{
		json.RawMessage(`{"action":"sniff"}`),
		json.RawMessage(`{"protocol":["dns"],"action":"hijack-dns"}`),
		padded,
		plain,
	}
	idx := database.BuildRouteIndex(rules, "direct")
	if _, reason, ok := idx.Exclusive("alice", "exit-A"); ok || reason != "route_override" {
		t.Fatalf("Exclusive(plain) = reason=%q ok=%v, want route_override", reason, ok)
	}
	if first, reason, ok := idx.Exclusive("alice", " exit-A "); !ok || reason != "" || first != 2 {
		t.Fatalf("Exclusive(padded) = first=%d reason=%q ok=%v, want index 2", first, reason, ok)
	}
	if removed := idx.RemoveIndices("alice", "exit-A"); fmt.Sprint(removed) != "[3]" {
		t.Fatalf("RemoveIndices(plain) = %v, want [3]", removed)
	}
	if removed := idx.RemoveIndices("alice", " exit-A "); fmt.Sprint(removed) != "[2]" {
		t.Fatalf("RemoveIndices(padded) = %v, want [2]", removed)
	}
	withNested := append(append([]json.RawMessage{}, rules...), nestedOther)
	idxNested := database.BuildRouteIndex(withNested, "direct")
	if first, reason, ok := idxNested.Exclusive("alice", " exit-A "); !ok || reason != "" || first != 2 {
		t.Fatalf("Exclusive(padded with later nested rule) = first=%d reason=%q ok=%v, want index 2", first, reason, ok)
	}
	if _, reason, ok := idxNested.Exclusive("alice", "exit-A"); ok || reason != "route_override" {
		t.Fatalf("Exclusive(plain with later nested rule) = reason=%q ok=%v, want route_override", reason, ok)
	}
	shared := database.BuildRouteIndex(append(rules, nested), "direct")
	if _, reason, ok := shared.Exclusive("alice", " exit-A "); ok || reason != "outbound_shared" {
		t.Fatalf("Exclusive(padded with shared complex tag) = reason=%q ok=%v, want outbound_shared", reason, ok)
	}
	if managed := database.ManagedRuleIndices(withNested, "alice", " exit-A "); fmt.Sprint(managed) != "[2]" {
		t.Fatalf("ManagedRuleIndices(padded) = %v, want [2]", managed)
	}
	if managed := database.ManagedRuleIndices(withNested, "alice", "exit-A"); fmt.Sprint(managed) != "[3]" {
		t.Fatalf("ManagedRuleIndices(plain) = %v, want [3]", managed)
	}
}
