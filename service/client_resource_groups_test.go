package service

import (
	"encoding/json"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

func TestClientSelectionGroupsAndOptionsGroupCursor(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		groups := []string{"", "-", "a,b", "g1", "g2", "g3"}
		for i, g := range groups {
			seedBatchClient(t, db, fmt.Sprintf("grp-client-%d", i), g, 0, 0, nil)
		}

		// Empty string, literal '-' and comma are exact group values, not
		// control characters. Absent group means all; group "" means ungrouped.
		absent, ce := svc.ClientPage(ClientPageRequest{Limit: 50})
		if ce != nil || absent.Total != int64(len(groups)) {
			t.Fatalf("absent group page total=%d %+v", absent.Total, ce)
		}
		empty := ""
		ungrouped, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Group: &empty}})
		if ce != nil || ungrouped.Total != 1 || ungrouped.Items[0].Group != "" {
			t.Fatalf("group=\"\" page = %+v %+v", ungrouped, ce)
		}
		literalDash := "-"
		dash, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Group: &literalDash}})
		if ce != nil || dash.Total != 1 || dash.Items[0].Group != "-" {
			t.Fatalf("group=\"-\" page = %+v %+v", dash, ce)
		}
		literalComma := "a,b"
		comma, ce := svc.ClientPage(ClientPageRequest{Limit: 50, Filter: ClientPageFilter{Group: &literalComma}})
		if ce != nil || comma.Total != 1 || comma.Items[0].Group != "a,b" {
			t.Fatalf("group=\"a,b\" page = %+v %+v", comma, ce)
		}

		// groups is OR within itself and AND with other filters.
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"groups":["g1","g2"]}}`), "admin")
		if ce != nil || sel.Count != 2 {
			t.Fatalf("groups g1/g2 selection = %+v %+v", sel, ce)
		}
		special, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"groups":["","-","a,b"]}}`), "admin")
		if ce != nil || special.Count != 3 {
			t.Fatalf("special groups selection = %+v %+v", special, ce)
		}
		inter, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"groups":["g1","g2"],"q":"grp-client"}}`), "admin")
		if ce != nil || inter.Count != 2 {
			t.Fatalf("groups AND q selection = %+v %+v", inter, ce)
		}
		// Invalid groups forms must never degrade to all clients.
		for _, body := range []string{
			`{"filter":{"groups":[]}}`,
			`{"filter":{"groups":null}}`,
			`{"filter":{"groups":["g1",1]}}`,
			`{"filter":{"groups":["g1","g1"]}}`,
			`{"filter":{"group":"g1","groups":["g1","g2"]}}`,
		} {
			_, ce := svc.CreateClientSelection(json.RawMessage(body), "admin")
			if ce == nil {
				t.Fatalf("invalid selection groups accepted: %s", body)
			}
		}
		// Large group list crosses SQLite/PostgreSQL parameter chunk limits.
		bigGroups := make([]string, 0, 1200)
		for i := 0; i < 1199; i++ {
			bigGroups = append(bigGroups, fmt.Sprintf("ghost-group-%04d", i))
		}
		bigGroups = append(bigGroups, "g1")
		bigRaw, _ := json.Marshal(map[string]any{"filter": map[string]any{"groups": bigGroups}})
		bigSel, ce := svc.CreateClientSelection(bigRaw, "admin")
		if ce != nil || bigSel.Count != 1 {
			t.Fatalf("large groups selection = %+v %+v", bigSel, ce)
		}
		frozen, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"group-frozen"}}`, sel.SelectionID)), "admin", "groups-frozen-1")
		if ce != nil || frozen.Matched != 2 || frozen.Changed != 2 {
			t.Fatalf("groups frozen batch = %+v %+v", frozen, ce)
		}
		var paged []string
		cursor := ""
		seen := map[string]bool{}
		for i := 0; i < 10; i++ {
			req := "kind=group&limit=1"
			if cursor != "" {
				req += "&cursor=" + url.QueryEscape(cursor)
			}
			opts, ce := svc.ClientOptions("group", "", 1, cursor, "")
			if ce != nil {
				t.Fatalf("group options page %d: %+v", i, ce)
			}
			for _, item := range opts.Items {
				v, ok := item.Value.(string)
				if !ok {
					t.Fatalf("group option value type = %T", item.Value)
				}
				if seen[v] {
					t.Fatalf("group options duplicate %q", v)
				}
				seen[v] = true
				paged = append(paged, v)
				if item.Label != v {
					t.Fatalf("group option label %q != value %q", item.Label, v)
				}
			}
			if cursor != "" {
				// keep request deterministic even though API parsing is via params
				_ = req
			}
			cursor = opts.NextCursor
			if cursor == "" {
				break
			}
		}
		if len(paged) != len(groups) {
			t.Fatalf("group options paged %v, want %v", paged, groups)
		}
		for _, want := range []string{"", "-", "a,b"} {
			if !seen[want] {
				t.Fatalf("group options missing exact value %q in %v", want, paged)
			}
		}
	})
}

func TestClientExportExplicitLimitAndExcludedDeletion(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		c1 := seedBatchClient(t, db, "exp-a", "grp", 0, 0, nil)
		c2 := seedBatchClient(t, db, "exp-b", "grp", 0, 0, nil)
		c3 := seedBatchClient(t, db, "exp-c", "grp", 0, 0, nil)

		// Explicit export ids are limited to 100 per batch; batch target total
		// is not subject to this limit.
		ids101 := make([]uint, 101)
		for i := range ids101 {
			ids101[i] = uint(i + 1)
		}
		tooManyRaw, _ := json.Marshal(map[string]any{"target": map[string]any{"ids": ids101}})
		if _, ce := svc.ClientExport(tooManyRaw, "admin", "panel.example"); ce == nil || ce.Code != "EXPORT_LIMIT" {
			t.Fatalf("101 explicit export ids = %+v", ce)
		}
		ids100 := append([]uint{uint(999999)}, make([]uint, 99)...)
		for i := 1; i < 100; i++ {
			ids100[i] = c1.Id
		}
		// duplicates rejected before limit/no silent skip
		raw100, _ := json.Marshal(map[string]any{"target": map[string]any{"ids": ids100}})
		if _, ce := svc.ClientExport(raw100, "admin", "panel.example"); ce == nil {
			t.Fatal("duplicate explicit export ids accepted")
		}
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"grp"}}`), "admin")
		if ce != nil || sel.Count != 3 {
			t.Fatalf("export selection = %+v %+v", sel, ce)
		}
		// Excluded member deletion must not block the effective target.
		if err := db.Where("id = ?", c2.Id).Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		exclReq, _ := json.Marshal(map[string]any{"target": map[string]any{"selectionId": sel.SelectionID, "excludeIds": []uint{c2.Id}}})
		expExcl, ce := svc.ClientExport(exclReq, "admin", "panel.example")
		if ce != nil || expExcl.Total != 2 || len(expExcl.Items) != 2 {
			t.Fatalf("export with deleted excluded member = %+v %+v", expExcl, ce)
		}
		// Deleting an effective member must abort explicitly.
		before := time.Now()
		if err := db.Where("id = ?", c3.Id).Delete(&model.Client{}).Error; err != nil {
			t.Fatal(err)
		}
		if _, ce := svc.ClientExport(exclReq, "admin", "panel.example"); ce == nil || ce.Code != "TARGET_MISSING" {
			t.Fatalf("export effective deletion = %+v (elapsed %s)", ce, time.Since(before))
		}
		if _, ce := svc.ClientExport(exclReq, "admin", "panel.example"); ce == nil || ce.Code != "TARGET_MISSING" {
			t.Fatalf("export effective deletion repeat = %+v", ce)
		}
	})
}
