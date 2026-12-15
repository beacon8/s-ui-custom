package service

import (
	"encoding/json"
	"fmt"
	"testing"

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
