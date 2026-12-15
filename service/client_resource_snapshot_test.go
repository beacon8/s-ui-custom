package service

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func TestSelectionGroupsFreezeUsesSingleSnapshot(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientSelections.mu.Unlock()
		t.Cleanup(InvalidateClientSelections)
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		svc := &ClientResourceService{}
		const groupCount = 1200
		groups := make([]string, 0, groupCount)
		for i := 0; i < groupCount; i++ {
			groups = append(groups, fmt.Sprintf("snap-group-%04d", i))
		}
		groupA, groupB := groups[0], groups[500]
		a := seedBatchClient(t, db, "snap-client-a", groupA, 0, 0, nil)
		b := seedBatchClient(t, db, "snap-client-b", groupB, 0, 0, nil)

		swapped := false
		var swapErr error
		clientSelectionAfterGroupChunk = func(chunkIndex int) {
			if chunkIndex != 0 || swapped {
				return
			}
			swapped = true
			swapErr = db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Model(&model.Client{}).Where("id = ?", a.Id).Update("group", groupB).Error; err != nil {
					return err
				}
				return tx.Model(&model.Client{}).Where("id = ?", b.Id).Update("group", groupA).Error
			})
		}
		t.Cleanup(func() { clientSelectionAfterGroupChunk = nil })
		raw, _ := json.Marshal(map[string]any{"filter": map[string]any{"groups": groups}})
		sel, ce := svc.CreateClientSelection(raw, "admin")
		if swapErr != nil {
			t.Fatalf("swap transaction failed: %v", swapErr)
		}
		if !swapped {
			t.Fatal("sync point after first group chunk was not reached")
		}
		if ce != nil {
			t.Fatalf("selection create: %+v", ce)
		}
		if sel.Count != 2 {
			t.Fatalf("selection froze %d clients after atomic two-client group swap, want 2 (missing or duplicated snapshot)", sel.Count)
		}
		snap, ce := clientSelections.lookup(1, sel.SelectionID)
		if ce != nil {
			t.Fatalf("lookup selection: %+v", ce)
		}
		if len(snap.ids) != 2 || snap.ids[0] != a.Id || snap.ids[1] != b.Id {
			t.Fatalf("frozen ids = %v, want [%d %d]", snap.ids, a.Id, b.Id)
		}
	})
}

func TestSelectionQuotaReclamationUsesExpiredSessions(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_800_100_000, 0))
		svc := &ClientResourceService{}
		for i := 0; i < 2; i++ {
			seedBatchClient(t, db, fmt.Sprintf("quota-client-%d", i), "quota", 0, 0, nil)
		}
		// Fill one actor's 8 selection slots; each selection gets one exported
		// page and is then abandoned.
		for i := 0; i < clientSelectionMaxPer; i++ {
			sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"quota"}}`), "admin")
			if ce != nil {
				t.Fatalf("selection %d: %+v", i, ce)
			}
			page, ce := exportReqWithCursor(t, svc, map[string]any{"selectionId": sel.SelectionID}, "", 1, "admin")
			if ce != nil || page.NextCursor == "" {
				t.Fatalf("first export %d = %+v %+v", i, page, ce)
			}
		}
		// No further export/create trigger occurs before the ninth selection.
		*now = now.Add(310 * time.Second)
		sel9, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"quota"}}`), "admin")
		if ce != nil || sel9.Count != 2 {
			t.Fatalf("ninth selection after abandoned sessions expired = %+v %+v", sel9, ce)
		}
		clientSelections.mu.Lock()
		activeSnapshots := len(clientSelections.byID)
		totalIDs := clientSelections.totalIDs
		clientSelections.mu.Unlock()
		if activeSnapshots != 1 || totalIDs != 2 {
			t.Fatalf("quota reclamation left snapshots=%d totalIDs=%d, want 1/2", activeSnapshots, totalIDs)
		}
	})
}

func TestSelectionQuotaLargeCollectionKeepsActiveSnapshotIDs(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_800_200_000, 0))
		svc := &ClientResourceService{}
		for i := 0; i < 2; i++ {
			seedBatchClient(t, db, fmt.Sprintf("large-quota-%d", i), "lq-small", 0, 0, nil)
		}
		actorID, _, ce := clientResourceActor(db, "admin")
		if ce != nil {
			t.Fatal(ce)
		}
		clientSelections.mu.Lock()
		clientSelections.byID = map[string]*clientSelectionSnapshot{}
		clientSelections.totalIDs = 0
		clientExportSessions.byID = map[string]*clientExportSession{}
		clientSelections.mu.Unlock()
		var snaps []*clientSelectionSnapshot
		for i := 0; i < 5; i++ {
			snap := &clientSelectionSnapshot{
				id: fmt.Sprintf("sel_synthetic_%d", i), actorID: actorID,
				ids: make([]uint, clientSelectionMaxIDs), idSet: map[uint]struct{}{},
				createdAt: now.Unix(), expiresAt: now.Unix() + clientSelectionTTL,
			}
			snaps = append(snaps, snap)
		}
		clientSelections.mu.Lock()
		for _, snap := range snaps {
			clientSelections.byID[snap.id] = snap
			clientSelections.totalIDs += len(snap.ids)
		}
		// Four snapshots only have expired sessions. The first snapshot has one
		// expired and one active session (recent progress).
		for i := 1; i < len(snaps); i++ {
			clientExportSessions.byID[fmt.Sprintf("exp_old_%d", i)] = &clientExportSession{
				ID: fmt.Sprintf("exp_old_%d", i), ActorID: actorID, Snapshot: snaps[i],
				StartedAt: now.Unix(), LastProgressAt: now.Unix(), HighestAnchor: 1,
			}
		}
		clientExportSessions.byID["exp_active_expired"] = &clientExportSession{
			ID: "exp_active_expired", ActorID: actorID, Snapshot: snaps[0],
			StartedAt: now.Unix(), LastProgressAt: now.Unix(), HighestAnchor: 1,
		}
		clientExportSessions.byID["exp_active_live"] = &clientExportSession{
			ID: "exp_active_live", ActorID: actorID, Snapshot: snaps[0],
			StartedAt: now.Unix() + 350, LastProgressAt: now.Unix() + 350, HighestAnchor: 1,
		}
		clientSelections.mu.Unlock()
		*now = now.Add(400 * time.Second)
		// 400k expired IDs must be reclaimed without touching the 100k IDs still
		// referenced by the live session.
		newSel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"lq-small"}}`), "admin")
		if ce != nil || newSel.Count != 2 {
			t.Fatalf("selection after large quota reclamation = %+v %+v", newSel, ce)
		}
		clientSelections.mu.Lock()
		kept := clientSelections.byID["sel_synthetic_0"]
		_, oldGone := clientSelections.byID["sel_synthetic_1"]
		totalIDs := clientSelections.totalIDs
		_, liveSession := clientExportSessions.byID["exp_active_live"]
		clientSelections.mu.Unlock()
		if kept == nil || oldGone || totalIDs != clientSelectionMaxIDs+2 || !liveSession {
			t.Fatalf("large quota reclamation kept=%v oldGone=%v totalIDs=%d live=%v", kept != nil, oldGone, totalIDs, liveSession)
		}
		// Once even the live session idles out, the remaining large snapshot is
		// reclaimed on the next selection without restart.
		*now = now.Add(310 * time.Second)
		newSel2, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"lq-small"}}`), "admin")
		if ce != nil || newSel2.Count != 2 {
			t.Fatalf("selection after live session idle = %+v %+v", newSel2, ce)
		}
		clientSelections.mu.Lock()
		kept = clientSelections.byID["sel_synthetic_0"]
		totalIDs = clientSelections.totalIDs
		clientSelections.mu.Unlock()
		if kept != nil || totalIDs != 2 {
			t.Fatalf("large snapshot not reclaimed after idle: kept=%v totalIDs=%d want 2", kept != nil, totalIDs)
		}
	})
}

func TestSelectionExportInvalidateAndExpiryInterleaving(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_800_300_000, 0))
		svc := &ClientResourceService{}
		for i := 0; i < 2; i++ {
			seedBatchClient(t, db, fmt.Sprintf("interleave-%d", i), "il", 0, 0, nil)
		}
		// Invalidate while a first export has built its page but not yet
		// inserted the continuation session: old export must fail, no old
		// snapshot/session may be republished under the new generation.
		oldSel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"il"}}`), "admin")
		if ce != nil {
			t.Fatalf("old selection: %+v", ce)
		}
		oldTarget := map[string]any{"selectionId": oldSel.SelectionID}
		oldCursorPage, ce := exportReqWithCursor(t, svc, oldTarget, "", 1, "admin")
		if ce != nil || oldCursorPage.NextCursor == "" {
			t.Fatalf("old cursor page: %+v %+v", oldCursorPage, ce)
		}
		paused := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		clientExportBeforeSessionHook = func() {
			once.Do(func() {
				close(paused)
				<-release
			})
		}
		t.Cleanup(func() { clientExportBeforeSessionHook = nil })
		expCh := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := exportReqWithCursor(t, svc, oldTarget, "", 1, "admin")
			expCh <- ce
		}()
		select {
		case <-paused:
		case <-time.After(2 * time.Second):
			t.Fatal("first export did not reach pre-session sync point")
		}
		InvalidateClientSelections()
		newSel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"il"}}`), "admin")
		if ce != nil {
			t.Fatalf("new generation selection: %+v", ce)
		}
		close(release)
		ce = <-expCh
		if ce == nil {
			t.Fatal("first export succeeded after concurrent invalidation")
		}
		newTarget := map[string]any{"selectionId": newSel.SelectionID}
		if _, ce := exportReqWithCursor(t, svc, newTarget, "", 1, "admin"); ce != nil {
			t.Fatalf("new generation first export: %+v", ce)
		}
		if _, ce := exportReqWithCursor(t, svc, oldTarget, oldCursorPage.NextCursor, 1, "admin"); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatalf("old cursor after invalidation = %+v", ce)
		}
		if _, ce := exportReqWithCursor(t, svc, oldTarget, "", 1, "admin"); ce == nil {
			t.Fatal("old selection re-initiated after invalidation")
		}
		// Expired snapshot while a first export is paused: new selection
		// creation must reclaim it and the paused export must not publish it.
		clientExportBeforeSessionHook = nil
		expSel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"il"}}`), "admin")
		if ce != nil {
			t.Fatalf("exp selection: %+v", ce)
		}
		expTarget := map[string]any{"selectionId": expSel.SelectionID}
		paused2 := make(chan struct{})
		release2 := make(chan struct{})
		var once2 sync.Once
		clientExportBeforeSessionHook = func() {
			once2.Do(func() {
				close(paused2)
				<-release2
			})
		}
		expCh2 := make(chan *ClientResourceError, 1)
		go func() {
			_, ce := exportReqWithCursor(t, svc, expTarget, "", 1, "admin")
			expCh2 <- ce
		}()
		select {
		case <-paused2:
		case <-time.After(2 * time.Second):
			t.Fatal("second paused export did not reach sync point")
		}
		*now = now.Add(310 * time.Second)
		fresh, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"il"}}`), "admin")
		if ce != nil {
			t.Fatalf("fresh selection after expired paused snapshot: %+v", ce)
		}
		close(release2)
		if ce := <-expCh2; ce == nil {
			t.Fatal("paused export republished expired snapshot")
		}
		clientSelections.mu.Lock()
		_, oldStill := clientSelections.byID[expSel.SelectionID]
		sessions := len(clientExportSessions.byID)
		clientSelections.mu.Unlock()
		if oldStill {
			t.Fatal("expired paused snapshot was re-published")
		}
		if sessions != 0 {
			t.Fatalf("expired paused export left %d sessions", sessions)
		}
		if _, ce := exportReqWithCursor(t, svc, map[string]any{"selectionId": fresh.SelectionID}, "", 1, "admin"); ce != nil {
			t.Fatalf("fresh selection export after interleave: %+v", ce)
		}
	})
}
