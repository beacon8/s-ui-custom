package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func pauseExport(t *testing.T, action func()) func() {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	clientExportBeforeSessionHook = func() {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
	}
	var once sync.Once
	finish := func() {
		once.Do(func() {
			close(release)
			clientExportBeforeSessionHook = nil
		})
	}
	go func() {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			return
		}
		action()
		finish()
	}()
	return func() {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("export did not reach hook")
		}
	}
}

func TestSelectionCreateGenerationRejectsInvalidationDuringFreeze(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_810_000_000, 0))
		svc := &ClientResourceService{}
		_ = now
		const groupCount = 1200
		groups := make([]string, 0, groupCount)
		for i := 0; i < groupCount; i++ {
			groups = append(groups, fmt.Sprintf("gen-group-%04d", i))
		}
		a := seedBatchClient(t, db, "gen-a", groups[0], 0, 0, nil)
		b := seedBatchClient(t, db, "gen-b", groups[500], 0, 0, nil)
		var once sync.Once
		clientSelectionAfterGroupChunk = func(chunkIndex int) {
			if chunkIndex == 0 {
				once.Do(func() { InvalidateClientSelections() })
			}
		}
		t.Cleanup(func() { clientSelectionAfterGroupChunk = nil })
		raw, _ := json.Marshal(map[string]any{"filter": map[string]any{"groups": groups}})
		sel, ce := svc.CreateClientSelection(raw, "admin")
		if ce == nil || sel != nil {
			t.Fatalf("selection created across invalidation = %+v %+v", sel, ce)
		}
		clientSelections.mu.Lock()
		snapshots := len(clientSelections.byID)
		total := clientSelections.totalIDs
		sessions := len(clientExportSessions.byID)
		clientSelections.mu.Unlock()
		if snapshots != 0 || total != 0 || sessions != 0 {
			t.Fatalf("invalidated selection was published: snapshots=%d total=%d sessions=%d", snapshots, total, sessions)
		}
		// A fresh request after invalidation creates a normal selection.
		fresh, ce := svc.CreateClientSelection(raw, "admin")
		if ce != nil || fresh == nil || fresh.Count != 2 {
			t.Fatalf("fresh selection after invalidation = %+v %+v", fresh, ce)
		}
		clientSelections.mu.Lock()
		snap := clientSelections.byID[fresh.SelectionID]
		clientSelections.mu.Unlock()
		if snap == nil || len(snap.ids) != 2 || snap.ids[0] != a.Id || snap.ids[1] != b.Id {
			t.Fatalf("fresh selection snapshot = %+v", snap)
		}
	})
}

func TestExportGenerationChecksExplicitAndSelectionPages(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		now := setClientResourceTestClock(t, time.Unix(1_810_100_000, 0))
		svc := &ClientResourceService{}
		var clients []uint
		for i := 0; i < 3; i++ {
			c := seedBatchClient(t, db, fmt.Sprintf("gen-export-%d", i), "gen-exp", 0, 0, nil)
			clients = append(clients, c.Id)
		}
		t.Cleanup(func() {
			clientExportBeforeSessionHook = nil
			InvalidateClientSelections()
		})

		// Explicit IDs multi-page first export crossing invalidation: must not
		// sign a new cursor with the new secret or persist a session.
		wait := pauseExport(t, func() { InvalidateClientSelections() })
		targetMulti := map[string]any{"ids": []uint{clients[0], clients[1]}}
		rawMulti, _ := json.Marshal(map[string]any{"target": targetMulti, "limit": 1})
		type expOut struct {
			res *ClientExportResponse
			ce  *ClientResourceError
		}
		multiCh := make(chan expOut, 1)
		go func() {
			res, ce := svc.ClientExport(rawMulti, "admin", "panel.example")
			multiCh <- expOut{res, ce}
		}()
		wait()
		out := <-multiCh
		if out.ce == nil || out.res != nil {
			t.Fatalf("explicit multi-page export across invalidation = %+v %+v", out.res, out.ce)
		}
		clientSelections.mu.Lock()
		sessions := len(clientExportSessions.byID)
		clientSelections.mu.Unlock()
		if sessions != 0 {
			t.Fatalf("explicit export across invalidation created %d sessions", sessions)
		}
		// New generation explicit export succeeds normally.
		if res, ce := svc.ClientExport(rawMulti, "admin", "panel.example"); ce != nil || res == nil || len(res.Items) != 1 || res.NextCursor == "" {
			t.Fatalf("fresh explicit multi export = %+v %+v", res, ce)
		}

		// Explicit IDs single-page first export crossing invalidation must not
		// return items built from the old generation.
		wait = pauseExport(t, func() { InvalidateClientSelections() })
		targetSingle := map[string]any{"ids": []uint{clients[0]}}
		rawSingle, _ := json.Marshal(map[string]any{"target": targetSingle, "limit": 10})
		singleCh := make(chan expOut, 1)
		go func() {
			res, ce := svc.ClientExport(rawSingle, "admin", "panel.example")
			singleCh <- expOut{res, ce}
		}()
		wait()
		out = <-singleCh
		if out.ce == nil || out.res != nil {
			t.Fatalf("explicit single-page export across invalidation = %+v %+v", out.res, out.ce)
		}
		if res, ce := svc.ClientExport(rawSingle, "admin", "panel.example"); ce != nil || res == nil || len(res.Items) != 1 || res.NextCursor != "" {
			t.Fatalf("fresh explicit single export = %+v %+v", res, ce)
		}

		// Selection single-page first export crossing invalidation.
		selOne, ce := svc.CreateClientSelection(json.RawMessage(fmt.Sprintf(`{"filter":{"q":"gen-export-%d","match":"exact"}}`, 0)), "admin")
		if ce != nil || selOne == nil {
			t.Fatalf("selection one: %+v %+v", selOne, ce)
		}
		wait = pauseExport(t, func() { InvalidateClientSelections() })
		rawSelSingle, _ := json.Marshal(map[string]any{"target": map[string]any{"selectionId": selOne.SelectionID}, "limit": 10})
		selSingleCh := make(chan expOut, 1)
		go func() {
			res, ce := svc.ClientExport(rawSelSingle, "admin", "panel.example")
			selSingleCh <- expOut{res, ce}
		}()
		wait()
		out = <-selSingleCh
		if out.ce == nil || out.res != nil {
			t.Fatalf("selection single-page export across invalidation = %+v %+v", out.res, out.ce)
		}

		// Selection continuation crossing invalidation must fail and return no
		// stale page items; the old cursor stays unusable afterwards.
		sel, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"gen-exp"}}`), "admin")
		if ce != nil || sel.Count != 3 {
			t.Fatalf("selection for continuation: %+v %+v", sel, ce)
		}
		targetSel := map[string]any{"selectionId": sel.SelectionID}
		p1, ce := exportReqWithCursor(t, svc, targetSel, "", 1, "admin")
		if ce != nil || p1.NextCursor == "" {
			t.Fatalf("continuation p1 = %+v %+v", p1, ce)
		}
		wait = pauseExport(t, func() { InvalidateClientSelections() })
		contCh := make(chan expOut, 1)
		go func() {
			res, ce := exportReqWithCursor(t, svc, targetSel, p1.NextCursor, 1, "admin")
			contCh <- expOut{res, ce}
		}()
		wait()
		out = <-contCh
		if out.ce == nil || out.res != nil {
			t.Fatalf("continuation across invalidation = %+v %+v", out.res, out.ce)
		}
		if _, ce := exportReqWithCursor(t, svc, targetSel, p1.NextCursor, 1, "admin"); ce == nil || ce.Code != "INVALID_CURSOR" {
			t.Fatalf("old cursor after invalidation = %+v", ce)
		}

		// Expiry crossing during first-page publication (no other trigger):
		// paused page cannot publish an expired selection or return its data.
		*now = time.Unix(1_810_200_000, 0)
		selExp, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"gen-exp"}}`), "admin")
		if ce != nil {
			t.Fatalf("expiry selection: %+v", ce)
		}
		targetExp := map[string]any{"selectionId": selExp.SelectionID}
		rawExp, _ := json.Marshal(map[string]any{"target": targetExp, "limit": 1})
		wait = pauseExport(t, func() { *now = now.Add(310 * time.Second) })
		expCh := make(chan expOut, 1)
		go func() {
			res, ce := svc.ClientExport(rawExp, "admin", "panel.example")
			expCh <- expOut{res, ce}
		}()
		wait()
		out = <-expCh
		if out.ce == nil || out.res != nil {
			t.Fatalf("first export expiry crossing = %+v %+v", out.res, out.ce)
		}
		// Expiry crossing during continuation finalization.
		*now = time.Unix(1_810_300_000, 0)
		selExp2, ce := svc.CreateClientSelection(json.RawMessage(`{"filter":{"group":"gen-exp"}}`), "admin")
		if ce != nil {
			t.Fatalf("expiry continuation selection: %+v", ce)
		}
		targetExp2 := map[string]any{"selectionId": selExp2.SelectionID}
		ep1, ce := exportReqWithCursor(t, svc, targetExp2, "", 1, "admin")
		if ce != nil || ep1.NextCursor == "" {
			t.Fatalf("expiry continuation p1 = %+v %+v", ep1, ce)
		}
		wait = pauseExport(t, func() { *now = now.Add(310 * time.Second) })
		expContCh := make(chan expOut, 1)
		go func() {
			res, ce := exportReqWithCursor(t, svc, targetExp2, ep1.NextCursor, 1, "admin")
			expContCh <- expOut{res, ce}
		}()
		wait()
		out = <-expContCh
		if out.ce == nil || out.res != nil {
			t.Fatalf("continuation expiry crossing = %+v %+v", out.res, out.ce)
		}
	})
}

func TestWithClientSelectionSnapshotReadRollbackErrorAndPanic(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		seedBatchFixtures(t, db)
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		previousMax := sqlDB.Stats().MaxOpenConnections
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { sqlDB.SetMaxOpenConns(previousMax) })
		sentinel := errors.New("snapshot closure failure")
		err = withClientSelectionSnapshotRead(db, func(tx *gorm.DB) error {
			var count int64
			if err := tx.Model(&model.Client{}).Count(&count).Error; err != nil {
				return err
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("closure error was lost/replaced: %v", err)
		}
		if err := withClientSelectionSnapshotRead(db, func(tx *gorm.DB) error {
			var count int64
			return tx.Model(&model.Client{}).Count(&count).Error
		}); err != nil {
			t.Fatalf("snapshot read after closure error failed: %v", err)
		}
		panicValue := errors.New("snapshot panic")
		func() {
			defer func() {
				if recovered := recover(); recovered != panicValue {
					t.Fatalf("panic was lost/replaced: %v", recovered)
				}
			}()
			_ = withClientSelectionSnapshotRead(db, func(tx *gorm.DB) error {
				var count int64
				_ = tx.Model(&model.Client{}).Count(&count).Error
				panic(panicValue)
			})
		}()
		// Connection must have been rolled back and returned usable. Bounded
		// wait avoids hanging a broken (unrolled) transaction forever.
		afterDone := make(chan error, 1)
		go func() {
			afterDone <- withClientSelectionSnapshotRead(db, func(tx *gorm.DB) error {
				var count int64
				return tx.Model(&model.Client{}).Count(&count).Error
			})
		}()
		select {
		case err := <-afterDone:
			if err != nil {
				t.Fatalf("snapshot read after panic failed (connection left in transaction): %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("snapshot read after panic blocked: connection left in transaction")
		}
	})
}
