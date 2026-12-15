package service

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
		// Rename happens between drain and persist; the actual save chain uses
		// the snapshot captured before the drain.
		editServiceClient(t, db, map[string]any{"id": aliceID, "name": "alice-renamed", "enable": true, "config": map[string]any{}, "inbounds": []uint{}})
		statsMu.Lock()
		pendingStats = nil
		pendingUsage = nil
		statsMu.Unlock()
		if err := (&StatsService{}).saveStatsDrained(db, identity, []model.Stats{
			{Resource: "user", Tag: "alice", Direction: true, Traffic: 100},
			{Resource: "user", Tag: "alice", Direction: false, Traffic: 200},
		}, false, 60); err != nil {
			t.Fatalf("save after rename: %v", err)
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
		tx := db.Begin()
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
		if err := (&StatsService{}).saveStatsDrained(db, identity2, []model.Stats{
			{Resource: "user", Tag: "charlie", Direction: true, Traffic: 500},
			{Resource: "user", Tag: "charlie", Direction: false, Traffic: 600},
		}, false, 60); err != nil {
			t.Fatalf("save after same-name recreate: %v", err)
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

func TestOnlineAggregationOrderAndBidirectionalDedup(t *testing.T) {
	batch := []model.Stats{
		{Resource: "inbound", Tag: "in-b", Direction: true, Traffic: 1},
		{Resource: "inbound", Tag: "in-a", Direction: true, Traffic: 1},
		{Resource: "inbound", Tag: "in-b", Direction: false, Traffic: 1},
		{Resource: "outbound", Tag: "out-b", Direction: true, Traffic: 1},
		{Resource: "outbound", Tag: "out-a", Direction: false, Traffic: 1},
		{Resource: "outbound", Tag: "out-b", Direction: false, Traffic: 1},
		{Resource: "user", Tag: "u-b", Direction: true, Traffic: 1},
		{Resource: "user", Tag: "u-a", Direction: false, Traffic: 1},
		{Resource: "user", Tag: "u-b", Direction: false, Traffic: 1},
		{Resource: "user", Tag: "u-a", Direction: true, Traffic: 1},
	}
	online := aggregateOnlineFromStats(batch)
	if fmt.Sprint(online.Inbound) != "[in-b in-a]" || fmt.Sprint(online.Outbound) != "[out-b out-a]" || fmt.Sprint(online.User) != "[u-b u-a]" {
		t.Fatalf("aggregation order/duplicates wrong: %+v", online)
	}
	// The actual save chain exposes the same ordered lists through GetOnlines.
	prevCore := corePtr
	corePtr = nil
	defer func() { corePtr = prevCore }()
	statsMu.Lock()
	pendingStats = nil
	pendingUsage = nil
	onlineResources = &onlines{}
	statsMu.Unlock()
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		if err := (&StatsService{}).saveStatsDrained(db, map[string]uint{}, batch, false, 60); err != nil {
			t.Fatalf("saveStatsDrained: %v", err)
		}
		got, err := (&StatsService{}).GetOnlines()
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(got.Inbound) != "[in-b in-a]" || fmt.Sprint(got.Outbound) != "[out-b out-a]" || fmt.Sprint(got.User) != "[u-b u-a]" {
			t.Fatalf("GetOnlines order = %+v", got)
		}
	})
}

func TestOnlineAggregationScale(t *testing.T) {
	raw := os.Getenv("SUI_STATS_AGG_N")
	if raw == "" {
		t.Skip("SUI_STATS_AGG_N is not set")
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		t.Fatalf("invalid SUI_STATS_AGG_N=%q", raw)
	}
	batch := make([]model.Stats, 0, n*2)
	for i := 0; i < n; i++ {
		tag := fmt.Sprintf("tag-%06d", i)
		batch = append(batch,
			model.Stats{Resource: "user", Tag: tag, Direction: true, Traffic: 1},
			model.Stats{Resource: "outbound", Tag: tag, Direction: false, Traffic: 1},
		)
	}
	start := time.Now()
	online := aggregateOnlineFromStats(batch)
	dur := time.Since(start)
	if len(online.User) != n || len(online.Outbound) != n {
		t.Fatalf("aggregated sizes = user %d outbound %d, want %d", len(online.User), len(online.Outbound), n)
	}
	t.Logf("ONLINE_AGG n=%d rows=%d duration=%s", n, len(batch), dur)
}

func TestClientCreateRejectsNonZeroIDAndEditNeverCreates(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		defer closeTestDB(t)
		db := database.GetDB()
		if _, err := (&SettingService{}).GetAllSetting(); err != nil {
			t.Fatal(err)
		}
		existingID := createServiceClient(t, db, "existing")
		// Seed usage and a binding so an overwrite would corrupt related state.
		if err := db.Create(&model.ClientUsage{ClientId: existingID, TotalUp: 50, TotalDown: 60, BaseUp: 20, BaseDown: 10, OnlineAt: 123}).Error; err != nil {
			// createServiceClient already created a zero usage row; update it.
			if err := db.Model(&model.ClientUsage{}).Where("client_id = ?", existingID).Updates(map[string]any{
				"total_up": 50, "total_down": 60, "base_up": 20, "base_down": 10, "online_at": 123,
			}).Error; err != nil {
				t.Fatal(err)
			}
		}
		out := &model.Outbound{Type: "socks", Tag: "out-existing", Options: json.RawMessage(`{"server":"203.0.113.5","server_port":1080}`)}
		if err := db.Create(out).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientEgressBinding{ClientId: existingID, OutboundId: out.Id}).Error; err != nil {
			t.Fatal(err)
		}
		var before model.Client
		if err := db.First(&before, existingID).Error; err != nil {
			t.Fatal(err)
		}
		// single new with existing ID must not overwrite.
		payload, _ := json.Marshal(map[string]any{
			"id": existingID, "name": "hijacked", "enable": true, "remark": "overwrite",
			"config":   map[string]any{"socks": map[string]any{"password": "evil"}},
			"inbounds": []uint{}, "links": []map[string]string{},
			"up": 1, "down": 2,
		})
		tx := db.Begin()
		_, err := (&ClientService{}).Save(tx, "new", payload, "panel.example")
		tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "must not carry an id") {
			t.Fatalf("new with existing id err = %v", err)
		}
		// single new with unused non-zero ID must also be rejected.
		unused, _ := json.Marshal(map[string]any{
			"id": 999, "name": "unused-id", "enable": true, "config": map[string]any{},
			"inbounds": []uint{}, "links": []map[string]string{},
		})
		tx = db.Begin()
		_, err = (&ClientService{}).Save(tx, "new", unused, "panel.example")
		tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "must not carry an id") {
			t.Fatalf("new with unused id err = %v", err)
		}
		// edit a missing ID returns not-found/cannot read and never creates.
		missingEdit, _ := json.Marshal(map[string]any{
			"id": 777, "name": "edit-missing", "enable": true, "config": map[string]any{},
			"inbounds": []uint{}, "links": []map[string]string{},
		})
		tx = db.Begin()
		_, err = (&ClientService{}).Save(tx, "edit", missingEdit, "panel.example")
		tx.Rollback()
		if err == nil {
			t.Fatal("edit missing id unexpectedly succeeded")
		}
		// addbulk with one bad nonzero id rolls back the whole batch.
		batch, _ := json.Marshal([]map[string]any{
			{"id": 0, "name": "bulk-good", "enable": true, "config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{}},
			{"id": existingID, "name": "bulk-bad", "enable": true, "config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{}},
		})
		tx = db.Begin()
		_, err = (&ClientService{}).Save(tx, "addbulk", batch, "panel.example")
		if err == nil || !strings.Contains(err.Error(), "must not carry an id") {
			tx.Rollback()
			t.Fatalf("addbulk nonzero id err = %v", err)
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
		}
		// Existing client, usage, binding and subscription state unchanged.
		var after model.Client
		if err := db.First(&after, existingID).Error; err != nil {
			t.Fatal(err)
		}
		if after.Name != before.Name || after.Remark != before.Remark || string(after.Config) != string(before.Config) {
			t.Fatalf("existing client overwritten: before=%+v after=%+v", before, after)
		}
		var usage model.ClientUsage
		db.Where("client_id = ?", existingID).First(&usage)
		if usage.TotalUp != 50 || usage.TotalDown != 60 || usage.BaseUp != 20 || usage.OnlineAt != 123 {
			t.Fatalf("existing usage changed: %+v", usage)
		}
		var binding model.ClientEgressBinding
		if err := db.Where("client_id = ?", existingID).First(&binding).Error; err != nil || binding.OutboundId != out.Id {
			t.Fatalf("existing binding changed: %+v %v", binding, err)
		}
		for _, name := range []string{"hijacked", "unused-id", "edit-missing", "bulk-good", "bulk-bad"} {
			var n int64
			db.Model(&model.Client{}).Where("name = ?", name).Count(&n)
			if n != 0 {
				t.Fatalf("rejected operation created client %q", name)
			}
		}
		var total int64
		db.Model(&model.Client{}).Count(&total)
		if total != 1 {
			t.Fatalf("rejected operations changed client count: %d", total)
		}
		// addbulk with a null/empty element returns a business error and writes nothing.
		nullBatch := []byte(`[null,{"name":"bulk-null-mate","enable":true,"config":{},"inbounds":[],"links":[]}]`)
		tx = db.Begin()
		_, err = (&ClientService{}).Save(tx, "addbulk", nullBatch, "panel.example")
		tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "is empty") {
			t.Fatalf("addbulk null element err = %v", err)
		}
		var nullMate int64
		db.Model(&model.Client{}).Where("name = ?", "bulk-null-mate").Count(&nullMate)
		if nullMate != 0 {
			t.Fatal("null-element addbulk wrote a sibling row")
		}
		// Normal addbulk with ID=0 still works.
		okBatch, _ := json.Marshal([]map[string]any{
			{"name": "bulk-ok", "enable": true, "config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{}},
		})
		tx = db.Begin()
		if _, err := (&ClientService{}).Save(tx, "addbulk", okBatch, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("normal addbulk: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		var okCount int64
		db.Model(&model.Client{}).Where("name = ?", "bulk-ok").Count(&okCount)
		if okCount != 1 {
			t.Fatalf("normal addbulk did not create client: %d", okCount)
		}
		// Edit existing ID still works.
		editExisting, _ := json.Marshal(map[string]any{
			"id": existingID, "name": "existing", "enable": true, "remark": "edited",
			"config": map[string]any{}, "inbounds": []uint{}, "links": []map[string]string{},
		})
		tx = db.Begin()
		if _, err := (&ClientService{}).Save(tx, "edit", editExisting, "panel.example"); err != nil {
			tx.Rollback()
			t.Fatalf("edit existing: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		db.First(&after, existingID)
		if after.Remark != "edited" {
			t.Fatalf("edit existing did not apply: %+v", after)
		}
	})
}
