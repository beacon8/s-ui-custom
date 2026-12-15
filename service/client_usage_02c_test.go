package service

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func createServiceClient(t *testing.T, db *gorm.DB, name string) uint {
	t.Helper()
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	payload, _ := json.Marshal(map[string]any{
		"name": name, "enable": true, "config": map[string]any{},
		"inbounds": []uint{}, "links": []map[string]string{},
	})
	if _, err := (&ClientService{}).Save(tx, "new", payload, "example.com"); err != nil {
		tx.Rollback()
		t.Fatalf("create client %s: %v", name, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	var client model.Client
	if err := db.Where("name = ?", name).First(&client).Error; err != nil {
		t.Fatal(err)
	}
	return client.Id
}

func editServiceClient(t *testing.T, db *gorm.DB, payload map[string]any) {
	t.Helper()
	encoded, _ := json.Marshal(payload)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if _, err := (&ClientService{}).Save(tx, "edit", encoded, "example.com"); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
}

func TestUsageProjectionZeroDoesNotClearAndExplicitResetWorks(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		id := createServiceClient(t, db, "alice")
		// Seed the phase-02C projection example: lifetime 100, baseline 70.
		if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", id).Updates(map[string]any{
			"total_up": 100, "total_down": 120, "base_up": 70, "base_down": 80, "online_at": 1700000000, "cycle": 2,
		}).Error; err != nil {
			t.Fatal(err)
		}
		get := func() model.Client {
			list, err := (&ClientService{}).Get(fmt.Sprint(id))
			if err != nil || len(*list) != 1 {
				t.Fatalf("Get: %v %v", list, err)
			}
			return (*list)[0]
		}
		c := get()
		if c.Up != 30 || c.Down != 40 || c.TotalUp != 70 || c.TotalDown != 80 || c.OnlineAt != 1700000000 {
			t.Fatalf("legacy projection = up=%d down=%d totalUp=%d totalDown=%d online=%d", c.Up, c.Down, c.TotalUp, c.TotalDown, c.OnlineAt)
		}
		// A form edit with zero or omitted counters must not clear usage. The
		// incoming totals equal the baseline (no reset signal).
		editServiceClient(t, db, map[string]any{
			"id": id, "name": "alice", "enable": true, "desc": "edited",
			"up": 0, "down": 0, "totalUp": 70, "totalDown": 80, "inbounds": []uint{},
		})
		c = get()
		if c.Up != 30 || c.Down != 40 || c.Desc != "edited" {
			t.Fatalf("zero form cleared or lost config: up=%d down=%d desc=%q", c.Up, c.Down, c.Desc)
		}
		usage, _ := database.LoadClientUsage(db, []uint{id})
		if usage[id].TotalUp != 100 || usage[id].BaseUp != 70 {
			t.Fatalf("usage changed by ordinary edit: %+v", usage[id])
		}
		// Explicit reset (frontend sends current totals raised by displayed period).
		editServiceClient(t, db, map[string]any{
			"id": id, "name": "alice", "enable": true,
			"up": 0, "down": 0, "totalUp": 100, "totalDown": 120, "inbounds": []uint{},
		})
		usage, _ = database.LoadClientUsage(db, []uint{id})
		if usage[id].TotalUp != 100 || usage[id].BaseUp != 100 || usage[id].TotalDown != 120 || usage[id].BaseDown != 120 || usage[id].Cycle != 3 {
			t.Fatalf("usage after reset = %+v", usage[id])
		}
		c = get()
		if c.Up != 0 || c.Down != 0 || c.TotalUp != 100 || c.TotalDown != 120 {
			t.Fatalf("projection after reset = %+v", c)
		}
		tx := db.Begin()
		if err := database.ApplyClientUsageDelta(tx, id, 7, 0, 1700000100); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{id})
		if usage[id].TotalUp != 107 || usage[id].BaseUp != 100 {
			t.Fatalf("usage after +7 = %+v", usage[id])
		}
		c = get()
		if c.Up != 7 || c.TotalUp != 100 || c.OnlineAt != 1700000100 {
			t.Fatalf("projection after +7 = %+v", c)
		}
		// Subscription batch projection carries the same usage fields.
		sub, err := LoadSubscriptionClientProjection(db, []uint{id})
		if err != nil || len(sub) != 1 || sub[0].Client.Up != 7 || sub[0].Client.TotalUp != 100 {
			t.Fatalf("subscription usage projection = %+v %v", sub, err)
		}
	})
}

func TestStatsStableIDAcrossRenameAndSameNameReuse(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		aliceID := createServiceClient(t, db, "alice")
		bobID := createServiceClient(t, db, "bob")
		// Collection boundary: stats job snapshots names before draining core.
		identity, err := loadClientIdentitySnapshot(db)
		if err != nil || identity["alice"] != aliceID || identity["bob"] != bobID {
			t.Fatalf("identity snapshot = %v %v", identity, err)
		}
		// Rename happens between drain and persist.
		editServiceClient(t, db, map[string]any{"id": aliceID, "name": "alice-renamed", "enable": true, "config": map[string]any{}, "inbounds": []uint{}})
		tx := db.Begin()
		if err := persistUserTraffic(tx, identity, map[string]*statsTraffic{
			"alice": {up: 100, down: 200},
		}, 1700001000); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		got, _ := (&ClientService{}).Get(fmt.Sprint(aliceID))
		if (*got)[0].Up != 100 || (*got)[0].Down != 200 || (*got)[0].Name != "alice-renamed" {
			t.Fatalf("renamed client usage = %+v", (*got)[0])
		}
		bobGot, _ := (&ClientService{}).Get(fmt.Sprint(bobID))
		if bobGot == nil || len(*bobGot) != 1 || (*bobGot)[0].Up != 0 || (*bobGot)[0].Down != 0 {
			t.Fatalf("unrelated client charged: %+v", bobGot)
		}

		// Delete + same-name recreate between drain and persist: the stale
		// sample must not charge the new id.
		charlieID := createServiceClient(t, db, "charlie")
		identity2, err := loadClientIdentitySnapshot(db)
		if err != nil || identity2["charlie"] != charlieID {
			t.Fatalf("identity2 = %v %v", identity2, err)
		}
		tx = db.Begin()
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{charlieID}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		newCharlieID := createServiceClient(t, db, "charlie")
		if newCharlieID == charlieID {
			t.Fatalf("recreated client reused primary key %d", newCharlieID)
		}
		tx = db.Begin()
		if err := persistUserTraffic(tx, identity2, map[string]*statsTraffic{
			"charlie": {up: 500, down: 600},
		}, 1700002000); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		newGot, _ := (&ClientService{}).Get(fmt.Sprint(newCharlieID))
		if (*newGot)[0].Up != 0 || (*newGot)[0].Down != 0 {
			t.Fatalf("same-name replacement inherited stale traffic: %+v", (*newGot)[0])
		}
		var oldUsage int64
		db.Model(&model.ClientUsage{}).Where("client_id = ?", charlieID).Count(&oldUsage)
		if oldUsage != 0 {
			t.Fatalf("deleted client usage orphan remains: %d", oldUsage)
		}
	})
}

func TestUsageConcurrentAccountingAndReset(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		id := createServiceClient(t, db, "concurrent")
		const workers = 4
		const perWorker = 5
		const resetsPerWorker = 2
		var wg sync.WaitGroup
		errCh := make(chan error, workers*(perWorker+resetsPerWorker))
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				for i := 0; i < perWorker; i++ {
					tx := db.Begin()
					if tx.Error != nil {
						errCh <- tx.Error
						continue
					}
					if err := database.ApplyClientUsageDelta(tx, id, 1, 2, int64(1700000000+worker*100+i)); err != nil {
						tx.Rollback()
						errCh <- err
						continue
					}
					if err := tx.Commit().Error; err != nil {
						errCh <- err
					}
				}
				for i := 0; i < resetsPerWorker; i++ {
					tx := db.Begin()
					if tx.Error != nil {
						errCh <- tx.Error
						continue
					}
					if err := database.ResetClientUsage(tx, []uint{id}); err != nil {
						tx.Rollback()
						errCh <- err
						continue
					}
					if err := tx.Commit().Error; err != nil {
						errCh <- err
					}
				}
			}(w)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("concurrent usage op failed: %v", err)
			}
		}
		usage, err := database.LoadClientUsage(db, []uint{id})
		if err != nil {
			t.Fatal(err)
		}
		row := usage[id]
		wantUp := int64(workers * perWorker)
		wantDown := int64(workers * perWorker * 2)
		if row.TotalUp != wantUp || row.TotalDown != wantDown {
			t.Fatalf("lifetime after concurrency = %d/%d, want %d/%d", row.TotalUp, row.TotalDown, wantUp, wantDown)
		}
		if row.BaseUp > row.TotalUp || row.BaseDown > row.TotalDown || row.BaseUp < 0 {
			t.Fatalf("invalid baseline after concurrency: %+v", row)
		}
		if row.Cycle != workers*resetsPerWorker {
			t.Fatalf("cycle = %d, want %d", row.Cycle, workers*resetsPerWorker)
		}
		// Restart (reopen database) keeps accounting intact.
		closeTestDB(t)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		again, err := database.LoadClientUsage(database.GetDB(), []uint{id})
		if err != nil || again[id].TotalUp != wantUp || again[id].TotalDown != wantDown || again[id].BaseUp != row.BaseUp {
			t.Fatalf("usage after restart = %+v %v, want %+v", again[id], err, row)
		}
	})
}

func TestDepleteUsesUsageNotLegacyColumns(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		overID := createServiceClient(t, db, "over")
		if err := db.Model(&model.Client{}).Where("id = ?", overID).Update("volume", 100).Error; err != nil {
			t.Fatal(err)
		}
		tx := db.Begin()
		if err := database.ApplyClientUsageDelta(tx, overID, 60, 60, 10); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		// Legacy columns claim a huge current usage but client_usage says zero:
		// must not be depleted.
		legacy := &model.Client{Name: "legacy-only", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`), Volume: 100, Up: 9999, Down: 9999}
		if err := db.Create(legacy).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := (&ClientService{}).DepleteClients(); err != nil {
			t.Fatal(err)
		}
		var over, legacyRow model.Client
		db.First(&over, overID)
		db.First(&legacyRow, legacy.Id)
		if over.Enable {
			t.Fatalf("usage-over-quota client was not disabled")
		}
		if !legacyRow.Enable {
			t.Fatalf("legacy columns were used to deplete a client with zero client_usage")
		}
	})
}

func TestStatsRetryKeepsFirstStableIDAndPropagatesCommitError(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		statsMu.Lock()
		pendingStats = nil
		pendingUsage = nil
		onlineResources = &onlines{}
		statsMu.Unlock()
		defer func() {
			statsMu.Lock()
			pendingStats = nil
			pendingUsage = nil
			statsMu.Unlock()
			statsCommit = func(tx *gorm.DB) error { return tx.Commit().Error }
		}()

		aliceID := createServiceClient(t, db, "alice")
		bobID := createServiceClient(t, db, "bob")
		identity1, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal(err)
		}
		drained1 := []model.Stats{
			{Resource: "user", Tag: "alice", Direction: true, Traffic: 100},
			{Resource: "user", Tag: "bob", Direction: false, Traffic: 200},
		}
		// First cycle fails at commit: the error must reach the caller and the
		// batch must stay pending with the first snapshot's stable ids.
		statsCommit = func(tx *gorm.DB) error { return fmt.Errorf("injected commit failure") }
		err = (&StatsService{}).saveStatsDrained(db, identity1, drained1, false, 60)
		if err == nil || err.Error() != "injected commit failure" {
			t.Fatalf("expected propagated commit error, got %v", err)
		}
		statsCommit = func(tx *gorm.DB) error { return tx.Commit().Error }
		usage, _ := database.LoadClientUsage(db, []uint{aliceID, bobID})
		if usage[aliceID].TotalUp != 0 || usage[bobID].TotalDown != 0 {
			t.Fatalf("failed commit wrote usage: %+v", usage)
		}
		statsMu.Lock()
		if pendingUsage[aliceID] == nil || pendingUsage[aliceID].Up != 100 || pendingUsage[bobID] == nil || pendingUsage[bobID].Down != 200 {
			statsMu.Unlock()
			t.Fatalf("pending usage not preserved by stable id")
		}
		statsMu.Unlock()

		// Between attempts: alice renamed (same id), old bob deleted and a new
		// bob created with the same name (new id), plus a fresh user charlie.
		editServiceClient(t, db, map[string]any{"id": aliceID, "name": "alice-renamed", "enable": true, "config": map[string]any{}, "inbounds": []uint{}})
		tx := db.Begin()
		if _, _, err := (&ClientService{}).DeleteClients(tx, []uint{bobID}); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		newBobID := createServiceClient(t, db, "bob")
		charlieID := createServiceClient(t, db, "charlie")
		if newBobID == bobID {
			t.Fatalf("new bob reused id %d", bobID)
		}
		identity2, err := loadClientIdentitySnapshot(db)
		if err != nil {
			t.Fatal(err)
		}
		drained2 := []model.Stats{
			{Resource: "user", Tag: "alice-renamed", Direction: true, Traffic: 5},
			{Resource: "user", Tag: "bob", Direction: false, Traffic: 7},
			{Resource: "user", Tag: "charlie", Direction: true, Traffic: 11},
		}
		if err := (&StatsService{}).saveStatsDrained(db, identity2, drained2, false, 60); err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		usage, _ = database.LoadClientUsage(db, []uint{aliceID, newBobID, charlieID, bobID})
		if usage[aliceID].TotalUp != 105 {
			t.Fatalf("renamed user pending+new = %d, want 105 (not lost): %+v", usage[aliceID].TotalUp, usage[aliceID])
		}
		if usage[newBobID].TotalDown != 7 || usage[newBobID].TotalUp != 0 {
			t.Fatalf("same-name new user = %+v, want only new 7/down and no old 200", usage[newBobID])
		}
		if usage[charlieID].TotalUp != 11 {
			t.Fatalf("new user charlie = %+v, want 11", usage[charlieID])
		}
		if _, exists := usage[bobID]; exists {
			t.Fatalf("deleted bob id unexpectedly has usage row")
		}
		statsMu.Lock()
		if len(pendingStats) != 0 || len(pendingUsage) != 0 {
			statsMu.Unlock()
			t.Fatalf("pending not cleared after success")
		}
		statsMu.Unlock()
	})
}
