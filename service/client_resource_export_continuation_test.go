package service

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

func setClientResourceTestClock(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	now := start
	previous := clientResourceNow
	clientResourceNow = func() time.Time { return now }
	t.Cleanup(func() {
		clientResourceNow = previous
		InvalidateClientSelections()
	})
	clientSelections.mu.Lock()
	clientSelections.byID = map[string]*clientSelectionSnapshot{}
	clientSelections.totalIDs = 0
	clientSelections.mu.Unlock()
	return &now
}

func exportReqWithCursor(t *testing.T, svc *ClientResourceService, target map[string]any, cursor string, limit int, actor string) (*ClientExportResponse, *ClientResourceError) {
	t.Helper()
	payload := map[string]any{"target": target}
	if cursor != "" {
		payload["cursor"] = cursor
	}
	if limit > 0 {
		payload["limit"] = limit
	}
	raw, _ := json.Marshal(payload)
	return svc.ClientExport(raw, actor, "panel.example")
}

func TestClientExportContinuationTTLIdleReplayForgeryAndRestore(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_800_000_000, 0))
		svc := &ClientResourceService{}
		var cs []model.Client
		for i := 0; i < 5; i++ {
			c := seedBatchClient(t, db, fmt.Sprintf("cont-client-%d", i+1), "cont", 0, 0, nil)
			cs = append(cs, c)
		}
		if err := db.Create(&model.User{Username: "cont-admin2", Password: "pw"}).Error; err != nil {
			t.Fatal(err)
		}
		targetFor := func(sel *ClientSelectionResult, excludes ...uint) map[string]any {
			m := map[string]any{"selectionId": sel.SelectionID}
			if len(excludes) > 0 {
				m["excludeIds"] = excludes
			}
			return m
		}
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"cont"}}`), "admin")
		if ce != nil || sel.Count != 5 {
			t.Fatalf("selection = %+v %+v", sel, ce)
		}
		// Commit one idempotent batch before the write TTL expires; its replay
		// must still work after the selection itself expires.
		replayBody := fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"committed"}}`, sel.SelectionID)
		origBatch, ce := svc.ClientBatch(json.RawMessage(replayBody), "admin", "cont-committed-key")
		if ce != nil || origBatch.Matched != 5 {
			t.Fatalf("pre-expiry batch = %+v %+v", origBatch, ce)
		}
		// First export while the selection is valid (page 1 of 5).
		p1, ce := exportReqWithCursor(t, svc, targetFor(sel), "", 1, "admin")
		if ce != nil || len(p1.Items) != 1 || p1.Total != 5 || p1.NextCursor == "" {
			t.Fatalf("first export = %+v %+v", p1, ce)
		}
		cursor1 := p1.NextCursor
		// Forged base64 JSON cursor must not be accepted or extend anything.
		rawCur, err := base64.RawURLEncoding.DecodeString(cursor1)
		if err != nil {
			t.Fatal(err)
		}
		var tampered map[string]any
		if err := json.Unmarshal(rawCur, &tampered); err != nil {
			t.Fatal(err)
		}
		tampered["l"] = float64(cs[4].Id + 5000)
		tamperedRaw, _ := json.Marshal(tampered)
		forged := base64.RawURLEncoding.EncodeToString(tamperedRaw)
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel), forged, 1, "admin"); ce == nil || !strings.Contains(ce.Code, "CURSOR") && ce.Code != "INVALID_CURSOR" {
			t.Fatalf("forged cursor accepted or wrong error: %+v", ce)
		}
		// Progress before the 300s idle boundary, then advance past the original
		// 300s write TTL: continuation still works with continuous progress.
		*now = now.Add(250 * time.Second)
		p2, ce := exportReqWithCursor(t, svc, targetFor(sel), cursor1, 1, "admin")
		if ce != nil || len(p2.Items) != 1 || p2.Items[0].ID == p1.Items[0].ID || p2.Total != 5 || p2.NextCursor == "" {
			t.Fatalf("continuation p2 = %+v %+v", p2, ce)
		}
		*now = now.Add(70 * time.Second)
		p3, ce := exportReqWithCursor(t, svc, targetFor(sel), p2.NextCursor, 1, "admin")
		if ce != nil || len(p3.Items) != 1 || p3.Items[0].ID == p2.Items[0].ID || p3.Total != 5 || p3.NextCursor == "" {
			t.Fatalf("continuation after write TTL = %+v %+v", p3, ce)
		}
		cursor2 := p3.NextCursor
		// After TTL: new batch, new first export and explicit expiry are blocked.
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"after-ttl"}}`, sel.SelectionID)), "admin", "cont-after-ttl"); ce == nil || ce.Code != "SELECTION_EXPIRED" {
			t.Fatalf("new batch after write TTL = %+v", ce)
		}
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel), "", 10, "admin"); ce == nil || ce.Code != "SELECTION_EXPIRED" {
			t.Fatalf("new first export after write TTL = %+v", ce)
		}
		replayed, ce := svc.ClientBatch(json.RawMessage(replayBody), "admin", "cont-committed-key")
		if ce != nil || replayed.Matched != origBatch.Matched || replayed.Changed != origBatch.Changed {
			t.Fatalf("committed idempotent replay after TTL = %+v %+v", replayed, ce)
		}
		// Other actor / switched excludes / unexcluded delete / restore.
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel), cursor2, 1, "cont-admin2"); ce == nil || ce.Code != "SELECTION_FORBIDDEN" && ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("other actor continuation = %+v", ce)
		}
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel, cs[0].Id), cursor2, 1, "admin"); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("switched excludes continuation = %+v", ce)
		}
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel, 999999), cursor2, 1, "admin"); ce == nil || ce.Code != "EXCLUDE_OUT_OF_RANGE" {
			t.Fatalf("out-of-range exclude continuation = %+v", ce)
		}
		// Delete a later effective member: continuation must abort explicitly.
		if _, ce := svc.DeleteClient(cs[4].Id, "admin"); ce != nil {
			t.Fatalf("delete member: %+v", ce)
		}
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel), cursor2, 1, "admin"); ce == nil || ce.Code != "TARGET_MISSING" {
			t.Fatalf("continuation after effective delete = %+v", ce)
		}
		InvalidateClientSelections()
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel), cursor2, 1, "admin"); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatalf("continuation after restore invalidation = %+v", ce)
		}

		// Idle expiry: repeated reads of the same page must not renew progress.
		*now = time.Unix(1_800_001_000, 0)
		sel2, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"cont"}}`), "admin")
		if ce != nil || sel2.Count != 4 {
			t.Fatalf("idle selection = %+v %+v", sel2, ce)
		}
		idleP1, ce := exportReqWithCursor(t, svc, targetFor(sel2), "", 1, "admin")
		if ce != nil || idleP1.NextCursor == "" {
			t.Fatalf("idle p1 = %+v %+v", idleP1, ce)
		}
		*now = now.Add(100 * time.Second)
		idleP2, ce := exportReqWithCursor(t, svc, targetFor(sel2), idleP1.NextCursor, 1, "admin")
		if ce != nil || idleP2.NextCursor == "" {
			t.Fatalf("idle p2 = %+v %+v", idleP2, ce)
		}
		*now = now.Add(250 * time.Second) // t=350s > original TTL, 250s from progress
		repeat, ce := exportReqWithCursor(t, svc, targetFor(sel2), idleP1.NextCursor, 1, "admin")
		if ce != nil || len(repeat.Items) != 1 || repeat.Items[0].ID != idleP2.Items[0].ID {
			t.Fatalf("repeated old cursor should replay same page without renewing: %+v %+v", repeat, ce)
		}
		*now = now.Add(70 * time.Second) // total idle from last progress = 320s > 300s
		if _, ce := exportReqWithCursor(t, svc, targetFor(sel2), idleP1.NextCursor, 1, "admin"); ce == nil || ce.Code != "SELECTION_EXPIRED" {
			t.Fatalf("idle continuation expiry = %+v", ce)
		}

		// Preview and a fresh first-page download are independent sessions.
		*now = time.Unix(1_800_002_000, 0)
		sel3, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"cont"}}`), "admin")
		if ce != nil {
			t.Fatalf("preview selection: %+v", ce)
		}
		preview, ce := exportReqWithCursor(t, svc, targetFor(sel3), "", 1, "admin")
		if ce != nil || preview.NextCursor == "" {
			t.Fatalf("preview export = %+v %+v", preview, ce)
		}
		redownload, ce := exportReqWithCursor(t, svc, targetFor(sel3), "", 1, "admin")
		if ce != nil || redownload.NextCursor == "" || redownload.NextCursor == preview.NextCursor {
			t.Fatalf("second first-page export = %+v %+v", redownload, ce)
		}
		*now = now.Add(250 * time.Second)
		pv2, ce := exportReqWithCursor(t, svc, targetFor(sel3), preview.NextCursor, 1, "admin")
		if ce != nil || pv2.NextCursor == "" {
			t.Fatalf("preview continuation = %+v %+v", pv2, ce)
		}
		rd2, ce := exportReqWithCursor(t, svc, targetFor(sel3), redownload.NextCursor, 1, "admin")
		if ce != nil || rd2.NextCursor == "" || len(rd2.Items) != 1 || rd2.Items[0].ID == redownload.Items[0].ID || pv2.Items[0].ID == preview.Items[0].ID {
			t.Fatalf("redownload continuation broken by preview: %+v %+v", rd2, ce)
		}
	})
}

func TestClientExport100kSyntheticContinuationCrossesWriteTTL(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_800_010_000, 0))
		svc := &ClientResourceService{}
		const realCount = 300
		const totalIDs = 100000
		for start := 0; start < realCount; start += 100 {
			end := start + 100
			if end > realCount {
				end = realCount
			}
			batch := make([]model.Client, 0, end-start)
			for i := start; i < end; i++ {
				batch = append(batch, model.Client{
					Name: fmt.Sprintf("synth-100k-%04d", i+1), Enable: true,
					Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
				})
			}
			if err := db.CreateInBatches(batch, 100).Error; err != nil {
				t.Fatal(err)
			}
		}
		var rows []model.Client
		if err := db.Order("id ASC").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		ids := make([]uint, 0, totalIDs)
		idSet := make(map[uint]struct{}, totalIDs)
		for _, r := range rows {
			ids = append(ids, r.Id)
			idSet[r.Id] = struct{}{}
		}
		for len(ids) < totalIDs {
			synthetic := uint(5_000_000 + len(ids))
			ids = append(ids, synthetic)
			idSet[synthetic] = struct{}{}
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		actorID, _, ce := clientResourceActor(db, "admin")
		if ce != nil {
			t.Fatal(ce)
		}
		changeID, err := currentClientChangesID(db)
		if err != nil {
			t.Fatal(err)
		}
		snap := &clientSelectionSnapshot{
			id: "sel_synth100k", actorID: actorID, ids: ids, idSet: idSet,
			filterHash: "synthetic", createdAt: now.Unix(), expiresAt: now.Unix() + clientSelectionTTL,
			createdChange: changeID, verifiedOK: true, verifiedChange: changeID,
		}
		clientSelections.mu.Lock()
		clientSelections.byID[snap.id] = snap
		clientSelections.totalIDs += len(ids)
		clientSelections.mu.Unlock()
		target := map[string]any{"selectionId": snap.id}
		seen := map[uint]bool{}
		p1, ce := exportReqWithCursor(t, svc, target, "", 100, "admin")
		if ce != nil || len(p1.Items) != 100 || p1.Total != totalIDs || p1.NextCursor == "" {
			t.Fatalf("100k p1 = %+v %+v", p1, ce)
		}
		for _, it := range p1.Items {
			if seen[it.ID] {
				t.Fatalf("duplicate id %d", it.ID)
			}
			seen[it.ID] = true
		}
		// t=0 p1; t=290 p2 (<300s idle/write TTL), t=320 p3 (>original 300s write TTL but 30s idle)
		*now = now.Add(290 * time.Second)
		p2, ce := exportReqWithCursor(t, svc, target, p1.NextCursor, 100, "admin")
		if ce != nil || len(p2.Items) != 100 || p2.NextCursor == "" {
			t.Fatalf("100k p2 = %+v %+v", p2, ce)
		}
		*now = now.Add(30 * time.Second)
		p3, ce := exportReqWithCursor(t, svc, target, p2.NextCursor, 100, "admin")
		if ce != nil || len(p3.Items) != 100 || p3.NextCursor == "" {
			t.Fatalf("100k p3 across original TTL = %+v %+v", p3, ce)
		}
		for _, item := range p2.Items {
			if seen[item.ID] {
				t.Fatalf("duplicate id %d in p2", item.ID)
			}
			seen[item.ID] = true
		}
		for _, item := range p3.Items {
			if seen[item.ID] {
				t.Fatalf("duplicate id %d in p3", item.ID)
			}
			seen[item.ID] = true
		}
		// Write lookup on the same selection is expired after original 300s.
		if _, ce := svc.ClientBatch(json.RawMessage(fmt.Sprintf(`{"target":{"selectionId":%q},"action":"resetUsage","params":{}}`, snap.id)), "admin", "synth-write-after-ttl"); ce == nil || ce.Code != "SELECTION_EXPIRED" {
			t.Fatalf("write after original TTL = %+v", ce)
		}
		// 2-hour absolute cap from first export, advancing every 250s so idle
		// never trips before the max deadline.
		*now = time.Unix(1_800_020_000, 0)
		InvalidateClientSelections()
		// Seed 30 real clients for the long-running session.
		for i := 0; i < 30; i++ {
			seedBatchClient(t, db, fmt.Sprintf("long-client-%02d", i), "long", 0, 0, nil)
		}
		selLong, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"long"}}`), "admin")
		if ce != nil || selLong.Count != 30 {
			t.Fatalf("long selection real = %+v %+v", selLong, ce)
		}
		longTarget := map[string]any{"selectionId": selLong.SelectionID}
		curPage, ce := exportReqWithCursor(t, svc, longTarget, "", 1, "admin")
		if ce != nil || curPage.NextCursor == "" {
			t.Fatalf("long p1 = %+v %+v", curPage, ce)
		}
		cursor := curPage.NextCursor
		for page := 2; page <= 29; page++ {
			*now = now.Add(250 * time.Second)
			next, ce := exportReqWithCursor(t, svc, longTarget, cursor, 1, "admin")
			if ce != nil || next.NextCursor == "" {
				t.Fatalf("long page %d at +%ds = %+v %+v", page, page*250-250+0, next, ce)
			}
			cursor = next.NextCursor
		}
		// At t=7250s (>2h; idle 250s <300s) the absolute cap must reject.
		*now = now.Add(250 * time.Second)
		if _, ce := exportReqWithCursor(t, svc, longTarget, cursor, 1, "admin"); ce == nil || ce.Code != "SELECTION_EXPIRED" {
			t.Fatalf("2h cap continuation = %+v", ce)
		}
	})
}

func TestClientExportExplicitIDsContinuation(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_800_030_000, 0))
		svc := &ClientResourceService{}
		c1 := seedBatchClient(t, db, "expl-1", "expl", 0, 0, nil)
		c2 := seedBatchClient(t, db, "expl-2", "expl", 0, 0, nil)
		target := map[string]any{"ids": []uint{c1.Id, c2.Id}}
		p1, ce := exportReqWithCursor(t, svc, target, "", 1, "admin")
		if ce != nil || len(p1.Items) != 1 || p1.NextCursor == "" || p1.Total != 2 {
			t.Fatalf("explicit p1 = %+v %+v", p1, ce)
		}
		*now = now.Add(250 * time.Second)
		p2, ce := exportReqWithCursor(t, svc, target, p1.NextCursor, 1, "admin")
		if ce != nil || len(p2.Items) != 1 || p2.Items[0].ID == p1.Items[0].ID || p2.NextCursor != "" || p2.Total != 2 {
			t.Fatalf("explicit p2 = %+v %+v", p2, ce)
		}
		// Cursor cannot switch to a different explicit target.
		other := map[string]any{"ids": []uint{c2.Id}}
		if _, ce := exportReqWithCursor(t, svc, other, p1.NextCursor, 1, "admin"); ce == nil || ce.Code != "CURSOR_MISMATCH" {
			t.Fatalf("explicit target switch = %+v", ce)
		}
	})
}

func TestClientExportNavigationForwardBackwardAndCompletedSession(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_800_040_000, 0))
		svc := &ClientResourceService{}
		for i := 0; i < 3; i++ {
			seedBatchClient(t, db, fmt.Sprintf("nav-client-%d", i+1), "nav", 0, 0, nil)
		}
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"nav"}}`), "admin")
		if ce != nil || sel.Count != 3 {
			t.Fatalf("nav selection = %+v %+v", sel, ce)
		}
		target := map[string]any{"selectionId": sel.SelectionID}
		p1, ce := exportReqWithCursor(t, svc, target, "", 1, "admin")
		if ce != nil || len(p1.Items) != 1 || p1.NextCursor == "" {
			t.Fatalf("p1 = %+v %+v", p1, ce)
		}
		p2, ce := exportReqWithCursor(t, svc, target, p1.NextCursor, 1, "admin")
		if ce != nil || len(p2.Items) != 1 || p2.NextCursor == "" || p2.Items[0].ID == p1.Items[0].ID {
			t.Fatalf("p2 = %+v %+v", p2, ce)
		}
		p3, ce := exportReqWithCursor(t, svc, target, p2.NextCursor, 1, "admin")
		if ce != nil || len(p3.Items) != 1 || p3.NextCursor != "" || p3.Items[0].ID == p2.Items[0].ID || !(p1.Items[0].ID < p2.Items[0].ID && p2.Items[0].ID < p3.Items[0].ID) {
			t.Fatalf("p3 terminal = %+v %+v", p3, ce)
		}
		// Lost terminal response: re-requesting the final page cursor must
		// return the same final page, not INVALID_CURSOR.
		p3Retry, ce := exportReqWithCursor(t, svc, target, p2.NextCursor, 1, "admin")
		if ce != nil || len(p3Retry.Items) != 1 || p3Retry.Items[0].ID != p3.Items[0].ID || p3Retry.NextCursor != "" || p3Retry.Total != 3 {
			t.Fatalf("p3 retry = %+v %+v", p3Retry, ce)
		}
		// UI prev: historical cursor for page 2 must still serve page 2 and
		// then page 3 again without creating a new session.
		*now = now.Add(200 * time.Second) // crosses original write TTL, under continuation idle
		p2Again, ce := exportReqWithCursor(t, svc, target, p1.NextCursor, 1, "admin")
		if ce != nil || len(p2Again.Items) != 1 || p2Again.Items[0].ID != p2.Items[0].ID || p2Again.NextCursor == "" {
			t.Fatalf("p2 prev replay after terminal = %+v %+v", p2Again, ce)
		}
		p3Again, ce := exportReqWithCursor(t, svc, target, p2Again.NextCursor, 1, "admin")
		if ce != nil || len(p3Again.Items) != 1 || p3Again.Items[0].ID != p3.Items[0].ID || p3Again.NextCursor != "" {
			t.Fatalf("p3 after prev = %+v %+v", p3Again, ce)
		}
		// Repeated prev/next cycles (20 rounds) stay on the same session and do
		// not exhaust the export-session capacity.
		for round := 0; round < 20; round++ {
			back, ce := exportReqWithCursor(t, svc, target, p1.NextCursor, 1, "admin")
			if ce != nil || back.Items[0].ID != p2.Items[0].ID {
				t.Fatalf("round %d prev = %+v %+v", round, back, ce)
			}
			fwd, ce := exportReqWithCursor(t, svc, target, back.NextCursor, 1, "admin")
			if ce != nil || fwd.Items[0].ID != p3.Items[0].ID || fwd.NextCursor != "" {
				t.Fatalf("round %d next = %+v %+v", round, fwd, ce)
			}
		}
		// Normal completed sessions must not block capacity: complete 17 short
		// exports while keeping the previous completed cursors alive.
		sel2, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"nav"}}`), "admin")
		if ce != nil {
			t.Fatalf("capacity selection: %+v", ce)
		}
		target2 := map[string]any{"selectionId": sel2.SelectionID}
		var firstCursor string
		for i := 0; i < clientExportSessionMaxPerActor+1; i++ {
			c1, ce := exportReqWithCursor(t, svc, target2, "", 1, "admin")
			if ce != nil || c1.NextCursor == "" {
				t.Fatalf("capacity export %d page1 = %+v %+v", i, c1, ce)
			}
			if i == 0 {
				firstCursor = c1.NextCursor
			}
			c2, ce := exportReqWithCursor(t, svc, target2, c1.NextCursor, 1, "admin")
			if ce != nil || len(c2.Items) != 1 || c2.NextCursor == "" {
				t.Fatalf("capacity export %d page2 = %+v %+v", i, c2, ce)
			}
			c3, ce := exportReqWithCursor(t, svc, target2, c2.NextCursor, 1, "admin")
			if ce != nil || c3.NextCursor != "" {
				t.Fatalf("capacity export %d terminal = %+v %+v", i, c3, ce)
			}
		}
		// Old completed sessions may be evicted under capacity pressure, but
		// capacity itself must never deadlock new previews.
		if _, ce := exportReqWithCursor(t, svc, target2, firstCursor, 1, "admin"); ce != nil && ce.Code != "INVALID_CURSOR" {
			t.Fatalf("evicted completed cursor returned unexpected error: %+v", ce)
		}
	})
}

func TestClientExportRepeatedFirstPagePreviewBounded(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_810_400_000, 0))
		svc := &ClientResourceService{}
		for i := 0; i < 3; i++ {
			seedBatchClient(t, db, fmt.Sprintf("preview-nav-%d", i+1), "pnav", 0, 0, nil)
		}
		for i := 0; i < 2; i++ {
			seedBatchClient(t, db, fmt.Sprintf("other-nav-%d", i+1), "pnav-other", 0, 0, nil)
		}
		selA, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"pnav"}}`), "admin")
		if ce != nil || selA.Count != 3 {
			t.Fatalf("selection A = %+v %+v", selA, ce)
		}
		selB, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"pnav-other"}}`), "admin")
		if ce != nil || selB.Count != 2 {
			t.Fatalf("selection B = %+v %+v", selB, ce)
		}
		targetA := map[string]any{"selectionId": selA.SelectionID}
		targetB := map[string]any{"selectionId": selB.SelectionID}
		var firstPageID, secondPageID uint
		var oldCursorPage2, oldCursorPage3 string
		for round := 0; round < 20; round++ {
			// UI previewPrev returns to page 1 with empty cursor, then advances
			// to page 2 (never reaching the terminal page).
			p1, ce := exportReqWithCursor(t, svc, targetA, "", 1, "admin")
			if ce != nil || len(p1.Items) != 1 || p1.NextCursor == "" || p1.Total != 3 {
				t.Fatalf("round %d preview p1 = %+v %+v", round, p1, ce)
			}
			if round == 0 {
				firstPageID = p1.Items[0].ID
				oldCursorPage2 = p1.NextCursor
			} else if p1.Items[0].ID != firstPageID {
				t.Fatalf("round %d preview p1 id=%d want=%d", round, p1.Items[0].ID, firstPageID)
			}
			p2, ce := exportReqWithCursor(t, svc, targetA, p1.NextCursor, 1, "admin")
			if ce != nil || len(p2.Items) != 1 || p2.NextCursor == "" || p2.Items[0].ID == p1.Items[0].ID {
				t.Fatalf("round %d preview p2 = %+v %+v", round, p2, ce)
			}
			if round == 0 {
				secondPageID = p2.Items[0].ID
				oldCursorPage3 = p2.NextCursor
			} else if p2.Items[0].ID != secondPageID {
				t.Fatalf("round %d preview p2 id=%d want=%d", round, p2.Items[0].ID, secondPageID)
			}
		}
		clientSelections.mu.Lock()
		sessionCount := len(clientExportSessions.byID)
		clientSelections.mu.Unlock()
		if sessionCount > clientExportSessionMaxPerActor {
			t.Fatalf("repeated preview created %d sessions, limit %d", sessionCount, clientExportSessionMaxPerActor)
		}
		// All 16 sessions are incomplete (never reached page 3). A different
		// target must not steal/kick them or reuse a wrong-target cursor.
		if _, ce := exportReqWithCursor(t, svc, targetB, "", 1, "admin"); ce == nil || ce.Code != "EXPORT_SESSION_LIMIT" {
			t.Fatalf("different target under full incomplete capacity = %+v", ce)
		}
		// Full download from first page completes the target A flow.
		var downloaded []uint
		cursor := ""
		for i := 0; i < 5; i++ {
			page, ce := exportReqWithCursor(t, svc, targetA, cursor, 1, "admin")
			if ce != nil {
				t.Fatalf("full download page %d = %+v", i+1, ce)
			}
			for _, it := range page.Items {
				downloaded = append(downloaded, it.ID)
			}
			cursor = page.NextCursor
			if cursor == "" {
				break
			}
		}
		if len(downloaded) != 3 || downloaded[0] != firstPageID || downloaded[1] != secondPageID || !(downloaded[0] < downloaded[1] && downloaded[1] < downloaded[2]) {
			t.Fatalf("full download ids = %v", downloaded)
		}
		// Old valid cursors remain usable after the full download.
		oldPage2, ce := exportReqWithCursor(t, svc, targetA, oldCursorPage2, 1, "admin")
		if ce != nil || len(oldPage2.Items) != 1 || oldPage2.Items[0].ID != secondPageID {
			t.Fatalf("old page2 cursor after full download = %+v %+v", oldPage2, ce)
		}
		oldPage3, ce := exportReqWithCursor(t, svc, targetA, oldCursorPage3, 1, "admin")
		if ce != nil || len(oldPage3.Items) != 1 || oldPage3.Items[0].ID != downloaded[2] || oldPage3.NextCursor != "" {
			t.Fatalf("old page3 cursor after full download = %+v %+v", oldPage3, ce)
		}
		// Now one completed A session can be reclaimed for a different target.
		b1, ce := exportReqWithCursor(t, svc, targetB, "", 1, "admin")
		if ce != nil || len(b1.Items) != 1 || b1.NextCursor == "" || b1.Total != 2 {
			t.Fatalf("different target after completed capacity = %+v %+v", b1, ce)
		}
		b2, ce := exportReqWithCursor(t, svc, targetB, b1.NextCursor, 1, "admin")
		if ce != nil || len(b2.Items) != 1 || b2.NextCursor != "" {
			t.Fatalf("different target continuation = %+v %+v", b2, ce)
		}
		// Original selection write TTL still blocks new first-page exports and
		// expired cursors without rebuilding the selection.
		*now = now.Add(310 * time.Second)
		if _, ce := exportReqWithCursor(t, svc, targetA, "", 1, "admin"); ce == nil || ce.Code != "SELECTION_EXPIRED" {
			t.Fatalf("new first page after original TTL = %+v", ce)
		}
		if _, ce := exportReqWithCursor(t, svc, targetB, b1.NextCursor, 1, "admin"); ce == nil || ce.Code != "SELECTION_EXPIRED" && ce.Code != "INVALID_CURSOR" {
			t.Fatalf("idle expired cursor after original TTL = %+v", ce)
		}
	})
}
