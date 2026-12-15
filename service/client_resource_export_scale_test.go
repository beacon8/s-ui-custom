package service

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

// TestClientExportScaleRealRows is the gated real-DB export traversal probe:
//
//	SUI_CLIENT_EXPORT_SCALE=50000 SUI_TEST_PG_DSN=... \
//	  go test ./service -run TestClientExportScaleRealRows -v -count=1 -timeout 30m
//
// It inserts real client rows in batches (no links), creates a real selection
// through CreateClientSelection (no verifiedOK injection), walks every page
// through the signed export cursor, checks strict ascending order and no gaps,
// and reports first/mid/last page SQL counts, elapsed time and collection
// occupancy. Only this synthetic export chain is exercised.
func TestClientExportScaleRealRows(t *testing.T) {
	rawN := os.Getenv("SUI_CLIENT_EXPORT_SCALE")
	if rawN == "" {
		t.Skip("SUI_CLIENT_EXPORT_SCALE is not set; skipping gated real-row export traversal")
	}
	n, err := strconv.Atoi(rawN)
	if err != nil || n <= 0 || n > clientSelectionMaxIDs {
		t.Fatalf("invalid SUI_CLIENT_EXPORT_SCALE=%q", rawN)
	}
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientExportSessions.byID = map[string]*clientExportSession{}
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		svc := &ClientResourceService{}
		expected := make([]uint, 0, n)
		seedStart := time.Now()
		const batchSize = 1000
		for start := 0; start < n; start += batchSize {
			end := start + batchSize
			if end > n {
				end = n
			}
			batch := make([]model.Client, 0, end-start)
			for i := start; i < end; i++ {
				batch = append(batch, model.Client{
					Name: fmt.Sprintf("exp-scale-%06d", i+1), Enable: true,
					Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
				})
			}
			if err := db.CreateInBatches(batch, batchSize).Error; err != nil {
				t.Fatalf("seed batch at %d: %v", start, err)
			}
			for i := range batch {
				expected = append(expected, batch[i].Id)
			}
		}
		sort.Slice(expected, func(i, j int) bool { return expected[i] < expected[j] })
		seedDur := time.Since(seedStart)

		selStart := time.Now()
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{}}`), "admin")
		if ce != nil || sel.Count != n {
			t.Fatalf("selection create scale=%d: %+v %+v", n, sel, ce)
		}
		selDur := time.Since(selStart)
		target := map[string]any{"selectionId": sel.SelectionID}
		rec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previousLogger }()

		const limit = 100
		cursor := ""
		pages := 0
		seenCount := 0
		firstSQL, midSQL, lastSQL := 0, 0, 0
		totalSQL := 0
		var firstDur, midDur, lastDur time.Duration
		startAll := time.Now()
		expectedPages := (n + limit - 1) / limit
		for {
			rec.reset()
			pageStart := time.Now()
			page, ce := exportReqWithCursor(t, svc, target, cursor, limit, "admin")
			pageDur := time.Since(pageStart)
			sqlCount := rec.count()
			totalSQL += sqlCount
			if ce != nil {
				t.Fatalf("scale=%d page %d: %+v", n, pages+1, ce)
			}
			if page.Total != n {
				t.Fatalf("scale=%d page %d total=%d want %d", n, pages+1, page.Total, n)
			}
			if len(page.Items) == 0 && cursor == "" && n > 0 {
				t.Fatalf("scale=%d first page unexpectedly empty", n)
			}
			for _, item := range page.Items {
				if seenCount >= len(expected) {
					t.Fatalf("scale=%d returned more than %d items", n, n)
				}
				if item.ID != expected[seenCount] {
					t.Fatalf("scale=%d item #%d id=%d want=%d (order/gap)", n, seenCount, item.ID, expected[seenCount])
				}
				seenCount++
			}
			pages++
			if pages == 1 {
				firstSQL, firstDur = sqlCount, pageDur
			}
			if pages == expectedPages/2 || (expectedPages == 1 && pages == 1) {
				midSQL, midDur = sqlCount, pageDur
			}
			if page.NextCursor == "" {
				lastSQL, lastDur = sqlCount, pageDur
				break
			}
			cursor = page.NextCursor
			if pages > expectedPages+2 {
				t.Fatalf("scale=%d exceeded expected pages", n)
			}
		}
		elapsed := time.Since(startAll)
		if seenCount != len(expected) || pages != expectedPages {
			t.Fatalf("scale=%d seen=%d pages=%d want %d/%d", n, seenCount, pages, len(expected), expectedPages)
		}
		clientSelections.mu.Lock()
		snapshots := len(clientSelections.byID)
		totalIDs := clientSelections.totalIDs
		sessions := len(clientExportSessions.byID)
		clientSelections.mu.Unlock()
		if snapshots != 1 || totalIDs != n {
			t.Fatalf("scale=%d collection occupancy snapshots=%d totalIDs=%d want 1/%d", n, snapshots, totalIDs, n)
		}
		t.Logf("export-scale=%d backend=%s seed=%s selection=%s pages=%d items=%d elapsed=%s firstSQL=%d(%s) midSQL=%d(%s) lastSQL=%d(%s) totalSQL=%d snapshots=%d totalIDs=%d sessions=%d",
			n, db.Dialector.Name(), seedDur, selDur, pages, seenCount, elapsed,
			firstSQL, firstDur, midSQL, midDur, lastSQL, lastDur, totalSQL, snapshots, totalIDs, sessions)
	})
}
