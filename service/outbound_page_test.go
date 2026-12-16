package service

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func TestOutboundPagePaginationFilterProjectionBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		seed := []model.Outbound{
			{Type: "direct", Tag: "direct", Options: json.RawMessage(`{"tag":"direct"}`)},
			{Type: "socks", Tag: "US-Node", Options: json.RawMessage(`{"server":"Example.com","server_port":443,"username":"secret-user","password":"secret-pass","tls":{"enabled":true,"server_name":"sni.example"}}`)},
			{Type: "http", Tag: "HK 01", Options: json.RawMessage(`{"server":"hk.example.com","server_port":8443,"password":"hk-secret","tls":{"enabled":false}}`)},
			{Type: "block", Tag: "blocked", Options: json.RawMessage(`{"server":"block.example","server_port":999}`)},
			{Type: "shadowsocks", Tag: "JP-02", Options: json.RawMessage(`{"server":"jp.example.com","server_port":1833,"password":"ss-secret"}`)},
			{Type: "socks", Tag: "US-Alt", Options: json.RawMessage(`{"server":"example.org","server_port":8443,"username":"u2","password":"p2"}`)},
			{Type: "selector", Tag: "proxy-select", Options: json.RawMessage(`{"outbounds":["US-Node"]}`)},
			{Type: "socks", Tag: "us-node-2", Options: json.RawMessage(`{"server":"example.com","server_port":443}`)},
			{Type: "socks", Tag: "100% real", Options: json.RawMessage(`{"server":"pct.example","server_port":1}`)},
			{Type: "socks", Tag: "under_score", Options: json.RawMessage(`{"server":"us.example","server_port":2}`)},
		}
		ids := make(map[string]uint)
		for i := range seed {
			if err := db.Create(&seed[i]).Error; err != nil {
				t.Fatal(err)
			}
			ids[seed[i].Tag] = seed[i].Id
		}

		svc := &OutboundService{}
		first, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Sort: "id", Order: "asc"})
		if ce != nil {
			t.Fatalf("page 1 error: %+v", ce)
		}
		if len(first.Items) != 2 || first.Total != 10 || first.NextCursor == "" || first.Unchanged {
			t.Fatalf("unexpected first page: %+v", first)
		}
		if first.Items[0].Tag != "direct" || first.Items[1].Tag != "US-Node" {
			t.Fatalf("unexpected first page order: %+v", first.Items)
		}
		if first.Items[0].Server != "" || first.Items[0].ServerPort != nil || first.Items[0].TLS != nil {
			t.Fatalf("direct row should not invent address fields: %+v", first.Items[0])
		}
		if first.Items[1].Server != "Example.com" || first.Items[1].ServerPort != int64(443) {
			t.Fatalf("socks row address projection wrong: %+v", first.Items[1])
		}
		if first.Items[1].TLS == nil || !*first.Items[1].TLS {
			t.Fatalf("socks row tls projection wrong: %+v", first.Items[1])
		}
		raw, _ := json.Marshal(first)
		for _, secret := range []string{"secret-user", "secret-pass", "hk-secret", "ss-secret", "password", "username", "sni.example", "outbounds"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("page response leaked %q: %s", secret, raw)
			}
		}
		if first.Counts.Total != 10 || first.Counts.Testable != 9 || first.Counts.Selectable != 6 {
			t.Fatalf("unexpected counts: %+v", first.Counts)
		}
		if first.Counts.FilteredTestable != 9 || first.Counts.FilteredSelectable != 6 {
			t.Fatalf("unfiltered filteredCounts should equal totals: %+v", first.Counts)
		}

		second, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Cursor: first.NextCursor})
		if ce != nil {
			t.Fatalf("cursor page 2 error: %+v", ce)
		}
		if len(second.Items) != 2 || second.Items[0].Tag != "HK 01" || second.Items[1].Tag != "blocked" {
			t.Fatalf("unexpected cursor page 2: %+v", second.Items)
		}
		if second.Items[0].TLS == nil || *second.Items[0].TLS {
			t.Fatalf("tls disabled should project false: %+v", second.Items[0])
		}
		third, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Cursor: second.NextCursor})
		if ce != nil || len(third.Items) != 2 {
			t.Fatalf("cursor page 3 failed: %+v %+v", third, ce)
		}
		fourth, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Cursor: third.NextCursor})
		if ce != nil || len(fourth.Items) != 2 || fourth.Items[0].Tag != "proxy-select" || fourth.NextCursor == "" {
			t.Fatalf("cursor page 4 wrong: %+v ce=%+v", fourth, ce)
		}
		last, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Cursor: fourth.NextCursor})
		if ce != nil {
			t.Fatalf("cursor last page error: %+v", ce)
		}
		if len(last.Items) != 2 || last.Items[0].Tag != "100% real" || last.Items[1].Tag != "under_score" {
			t.Fatalf("unexpected last page: %+v", last.Items)
		}
		if last.NextCursor != "" {
			t.Fatalf("last page must not have next cursor: %q", last.NextCursor)
		}
		// Offset page boundaries and default limit.
		middle, ce := svc.OutboundPage(OutboundPageRequest{Page: 2, Limit: 3})
		if ce != nil || len(middle.Items) != 3 || middle.Items[0].Tag != "blocked" || middle.Items[2].Tag != "US-Alt" {
			t.Fatalf("middle offset page wrong: %+v ce=%+v", middle, ce)
		}
		lastPage, ce := svc.OutboundPage(OutboundPageRequest{Page: 4, Limit: 3})
		if ce != nil || len(lastPage.Items) != 1 || lastPage.Items[0].Tag != "under_score" || lastPage.NextCursor != "" {
			t.Fatalf("last offset page wrong: %+v ce=%+v", lastPage, ce)
		}
		beyond, ce := svc.OutboundPage(OutboundPageRequest{Page: 99, Limit: 3})
		if ce != nil || len(beyond.Items) != 0 || beyond.Total != 10 || beyond.NextCursor != "" {
			t.Fatalf("beyond-last page wrong: %+v ce=%+v", beyond, ce)
		}
		defaulted, ce := svc.OutboundPage(OutboundPageRequest{})
		if ce != nil || len(defaulted.Items) != 10 {
			t.Fatalf("default limit page wrong: %+v ce=%+v", defaulted, ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Limit: 101}); ce == nil || ce.Code != "INVALID_PAGINATION" || ce.Field != "limit" {
			t.Fatalf("limit > max should be INVALID_PAGINATION: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Limit: -1}); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatalf("negative limit should be INVALID_PAGINATION: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Page: -1}); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatalf("negative page should be INVALID_PAGINATION: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Page: 2, Cursor: first.NextCursor}); ce == nil || ce.Code != "INVALID_PAGINATION" {
			t.Fatalf("page+cursor should be INVALID_PAGINATION: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Cursor: "not-a-cursor"}); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatalf("bad cursor should be INVALID_CURSOR: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Cursor: first.NextCursor, Filter: OutboundPageFilter{Q: "us"}}); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("cursor with other filter should be CURSOR_MISMATCH: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Cursor: first.NextCursor, Sort: "tag"}); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("cursor with other sort should be CURSOR_MISMATCH: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Sort: "password"}); ce == nil || ce.Code != "INVALID_SORT" {
			t.Fatalf("unknown sort should be INVALID_SORT: %+v", ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Sort: "id", Order: "sideways"}); ce == nil || ce.Code != "INVALID_SORT" || ce.Field != "order" {
			t.Fatalf("bad order should be INVALID_SORT: %+v", ce)
		}

		// Sort by server_port numerically, tie-broken by id.
		byPort, ce := svc.OutboundPage(OutboundPageRequest{Limit: 100, Sort: "server_port", Order: "asc"})
		if ce != nil || len(byPort.Items) != 10 {
			t.Fatalf("port sort failed: %+v ce=%+v", byPort, ce)
		}
		if byPort.Items[0].Tag != "direct" && byPort.Items[0].Tag != "selector" {
			t.Fatalf("port sort empty ports should be 0 first: %+v", byPort.Items[0])
		}
		if byPort.Items[2].Tag != "100% real" || byPort.Items[3].Tag != "under_score" {
			t.Fatalf("port sort numeric order wrong: %+v", byPort.Items[:5])
		}
		descById, ce := svc.OutboundPage(OutboundPageRequest{Limit: 3, Sort: "id", Order: "desc"})
		if ce != nil || len(descById.Items) != 3 || descById.Items[0].Tag != "under_score" || descById.Items[2].Tag != "us-node-2" {
			t.Fatalf("id desc sort wrong: %+v ce=%+v", descById, ce)
		}
		descNext, ce := svc.OutboundPage(OutboundPageRequest{Limit: 3, Sort: "id", Order: "desc", Cursor: descById.NextCursor})
		if ce != nil || len(descNext.Items) != 3 || descNext.Items[0].Tag != "proxy-select" || descNext.Items[2].Tag != "JP-02" {
			t.Fatalf("id desc cursor wrong: %+v ce=%+v", descNext, ce)
		}

		// Single-line search: terms AND, tag/server/port case-insensitive.
		search, ce := svc.OutboundPage(OutboundPageRequest{Limit: 100, Filter: OutboundPageFilter{Q: "EXAMPLE.COM 443 us"}})
		if ce != nil {
			t.Fatalf("search failed: %+v", ce)
		}
		if search.Total != 2 || len(search.Items) != 2 {
			t.Fatalf("single-line AND search expected 2 rows: %+v", search)
		}
		for _, row := range search.Items {
			if row.Tag != "US-Node" && row.Tag != "us-node-2" {
				t.Fatalf("unexpected search row %+v", row)
			}
		}
		if search.Counts.Total != 10 || search.Counts.FilteredSelectable != 2 || search.Counts.FilteredTestable != 2 {
			t.Fatalf("filtered counts wrong: %+v", search.Counts)
		}

		// Multi-line batch: rows OR, terms AND inside a row; blanks and repeats collapse.
		batch, ce := svc.OutboundPage(OutboundPageRequest{Limit: 100, Filter: OutboundPageFilter{Batch: " us-node \r\n\n jp-02 \nus-node"}})
		if ce != nil {
			t.Fatalf("batch search failed: %+v", ce)
		}
		if batch.Total != 3 || len(batch.Items) != 3 {
			t.Fatalf("batch OR search expected 3 rows: %+v", batch)
		}
		batchAnd, ce := svc.OutboundPage(OutboundPageRequest{Limit: 100, Filter: OutboundPageFilter{Batch: "us 8443\nblock 999"}})
		if ce != nil {
			t.Fatalf("batch AND search failed: %+v", ce)
		}
		if batchAnd.Total != 2 {
			t.Fatalf("batch row terms AND expected 2 rows: %+v", batchAnd)
		}
		// LIKE metacharacters must match literally.
		percent, ce := svc.OutboundPage(OutboundPageRequest{Limit: 100, Filter: OutboundPageFilter{Q: "%"}})
		if ce != nil || percent.Total != 1 || percent.Items[0].Tag != "100% real" {
			t.Fatalf("literal %% search wrong: %+v ce=%+v", percent, ce)
		}
		underscore, ce := svc.OutboundPage(OutboundPageRequest{Limit: 100, Filter: OutboundPageFilter{Q: "_"}})
		if ce != nil || underscore.Total != 1 || underscore.Items[0].Tag != "under_score" {
			t.Fatalf("literal _ search wrong: %+v ce=%+v", underscore, ce)
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Filter: OutboundPageFilter{Q: "us", Batch: "jp"}}); ce == nil || ce.Code != "INVALID_FILTER" {
			t.Fatalf("q+batch should be INVALID_FILTER: %+v", ce)
		}
		tooManyRows := ""
		for i := 0; i <= outboundPageMaxBatchRows; i++ {
			tooManyRows += "row" + strconv.Itoa(i) + "\n"
		}
		if _, ce := svc.OutboundPage(OutboundPageRequest{Filter: OutboundPageFilter{Batch: tooManyRows}}); ce == nil || ce.Code != "INVALID_FILTER" || ce.Field != "batch" {
			t.Fatalf("oversized batch should be INVALID_FILTER: %+v", ce)
		}

		// Selection freezes matching rows with scope filters, and never shrinks to a page.
		selection, ce := svc.OutboundSelection(OutboundSelectionRequest{Scope: "selectable", Q: "US-NODE"})
		if ce != nil {
			t.Fatalf("selection failed: %+v", ce)
		}
		if selection.Total != 2 || len(selection.Items) != 2 {
			t.Fatalf("selectable selection should return all matching rows: %+v", selection)
		}
		if selection.Items[0].Tag != "US-Node" || selection.Items[1].Tag != "us-node-2" {
			t.Fatalf("selection rows wrong: %+v", selection.Items)
		}
		selectionRaw, _ := json.Marshal(selection)
		if strings.Contains(string(selectionRaw), "secret") {
			t.Fatalf("selection leaked credentials: %s", selectionRaw)
		}
		testableSelection, ce := svc.OutboundSelection(OutboundSelectionRequest{Scope: "testable", Batch: "us-node\nblock 999"})
		if ce != nil || testableSelection.Total != 2 {
			t.Fatalf("testable selection should exclude block row: %+v ce=%+v", testableSelection, ce)
		}
		for _, row := range testableSelection.Items {
			if row.Type == "block" {
				t.Fatalf("testable selection included block row: %+v", row)
			}
		}
		if _, ce := svc.OutboundSelection(OutboundSelectionRequest{Scope: "all"}); ce == nil || ce.Code != "INVALID_FILTER" || ce.Field != "scope" {
			t.Fatalf("bad selection scope should be INVALID_FILTER: %+v", ce)
		}

		// Concurrent insert between requests: revision flips, search sees the new
		// match, old cursor pages stay stable, and earlier selection is unchanged.
		cursorPageOne, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Sort: "id", Order: "asc"})
		if ce != nil || cursorPageOne.NextCursor == "" {
			t.Fatalf("pre-insert page one failed: %+v ce=%+v", cursorPageOne, ce)
		}
		sameRev, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Sort: "id", Order: "asc", Rev: cursorPageOne.Revision})
		if ce != nil || !sameRev.Unchanged || len(sameRev.Items) != 0 {
			t.Fatalf("matching revision should short-circuit refresh: %+v ce=%+v", sameRev, ce)
		}
		newcomer := &model.Outbound{Type: "socks", Tag: "us-node-newcomer", Options: json.RawMessage(`{"server":"example.com","server_port":443}`)}
		if err := db.Create(newcomer).Error; err != nil {
			t.Fatal(err)
		}
		ids[newcomer.Tag] = newcomer.Id
		refreshed, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Sort: "id", Order: "asc", Rev: cursorPageOne.Revision})
		if ce != nil || refreshed.Unchanged || refreshed.Total != 11 {
			t.Fatalf("insert should invalidate revision: %+v ce=%+v", refreshed, ce)
		}
		pageTwoAfterInsert, ce := svc.OutboundPage(OutboundPageRequest{Limit: 2, Cursor: cursorPageOne.NextCursor})
		if ce != nil || len(pageTwoAfterInsert.Items) != 2 || pageTwoAfterInsert.Items[0].Tag != "HK 01" || pageTwoAfterInsert.Items[1].Tag != "blocked" {
			t.Fatalf("cursor page after insert shifted: %+v ce=%+v", pageTwoAfterInsert, ce)
		}
		searchAfterInsert, ce := svc.OutboundPage(OutboundPageRequest{Limit: 100, Filter: OutboundPageFilter{Q: "us-node-newcomer 443"}})
		if ce != nil || searchAfterInsert.Total != 1 || searchAfterInsert.Items[0].ID != newcomer.Id {
			t.Fatalf("search after insert wrong: %+v ce=%+v", searchAfterInsert, ce)
		}
		selectionAfterInsert, ce := svc.OutboundSelection(OutboundSelectionRequest{Scope: "selectable", Q: "US-NODE"})
		if ce != nil || selectionAfterInsert.Total != 3 {
			t.Fatalf("selection after insert should include new row on fresh snapshot: %+v ce=%+v", selectionAfterInsert, ce)
		}
		if selection.Total != 2 || len(selection.Items) != 2 {
			t.Fatalf("earlier selection snapshot must not absorb inserts: %+v", selection)
		}

		// On-demand detail returns full options without paging; not-found is explicit.
		detail, ce := svc.OutboundDetail(ids["US-Node"])
		if ce != nil {
			t.Fatalf("detail failed: %+v", ce)
		}
		if detail["tag"] != "US-Node" || detail["type"] != "socks" || detail["password"] == nil || detail["server"] == nil {
			t.Fatalf("detail missing fields: %+v", detail)
		}
		if _, ce := svc.OutboundDetail(999999); ce == nil || ce.Code != "NOT_FOUND" {
			t.Fatalf("missing detail should be NOT_FOUND: %+v", ce)
		}
		if _, ce := svc.OutboundDetail(0); ce == nil || ce.Code != "INVALID_ID" {
			t.Fatalf("zero detail id should be INVALID_ID: %+v", ce)
		}
	})
}
