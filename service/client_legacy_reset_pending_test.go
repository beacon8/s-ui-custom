package service

import (
	"encoding/json"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func TestLegacyClientEditResetPending(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientTestDB(t)
		defer closeTestDB(t)
		id := createServiceClient(t, db, "alice")
		oldCore, oldCommit := corePtr, statsCommit
		corePtr = nil
		oldApplyCommit, oldSkipPublish := coreApplyCommitHook, coreApplySkipPublishHook
		oldUpdate := atomic.LoadInt64(&LastUpdate)
		statsMu.Lock()
		oldStats, oldUsage, oldOnline, oldUncertain := pendingStats, pendingUsage, onlineResources, uncertainStatsCommit
		pendingStats, pendingUsage, uncertainStatsCommit = nil, nil, nil
		statsMu.Unlock()
		t.Cleanup(func() {
			corePtr, statsCommit = oldCore, oldCommit
			coreApplyCommitHook, coreApplySkipPublishHook = oldApplyCommit, oldSkipPublish
			atomic.StoreInt64(&LastUpdate, oldUpdate)
			statsMu.Lock()
			pendingStats, pendingUsage, onlineResources, uncertainStatsCommit = oldStats, oldUsage, oldOnline, oldUncertain
			statsMu.Unlock()
		})

		coreApplyCommitHook = func(*gorm.DB) error {
			if legacyStatsSettlementMu.TryLock() {
				legacyStatsSettlementMu.Unlock()
				return errors.New("client edit did not hold the legacy settlement lock through commit")
			}
			return nil
		}
		coreApplySkipPublishHook = func(CoreApplyHandle) bool {
			if !legacyStatsSettlementMu.TryLock() {
				t.Error("client edit still held the legacy settlement lock at publication")
			} else {
				legacyStatsSettlementMu.Unlock()
			}
			return true
		}

		stats := &StatsService{}
		identity := map[string]uint{"alice": id}
		settle := func(batch []model.Stats) error {
			// Exercise the default settlement path without starting a core.
			legacyStatsSettlementMu.Lock()
			defer legacyStatsSettlementMu.Unlock()
			return stats.saveStatsDrained(db, identity, batch, true, 60)
		}
		drain := func(up, down int64) error {
			return settle([]model.Stats{
				{Resource: "user", Tag: "alice", Direction: true, Traffic: up},
				{Resource: "user", Tag: "alice", Traffic: down},
			})
		}
		editData := func(desc string, totalUp, totalDown int64) json.RawMessage {
			t.Helper()
			data, err := json.Marshal(map[string]any{
				"id": id, "name": "alice", "enable": true, "inbounds": []uint{},
				"desc": desc, "up": 0, "down": 0, "totalUp": totalUp, "totalDown": totalDown,
			})
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		edit := func(desc string, totalUp, totalDown int64) error {
			_, err := (&ConfigService{}).Save("clients", "edit", editData(desc, totalUp, totalDown), "", "admin", "example.com")
			return err
		}
		check := func(desc string, up, down, baseUp, baseDown, cycle, audits int64) {
			t.Helper()
			usage := clientTxnUsage(t, db, id)
			if usage.TotalUp != up || usage.TotalDown != down || usage.BaseUp != baseUp || usage.BaseDown != baseDown || usage.Cycle != cycle {
				t.Fatalf("%s: total=%d/%d baseline=%d/%d cycle=%d, want %d/%d baseline=%d/%d cycle=%d", desc, usage.TotalUp, usage.TotalDown, usage.BaseUp, usage.BaseDown, usage.Cycle, up, down, baseUp, baseDown, cycle)
			}
			if client := reload(t, db, id); client.Desc != desc {
				t.Fatalf("saved description=%q, want %q", client.Desc, desc)
			}
			var auditCount int64
			if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "edit").Count(&auditCount).Error; err != nil || auditCount != audits {
				t.Fatalf("%s: audit count=%d, want %d, err=%v", desc, auditCount, audits, err)
			}
		}

		if err := drain(2, 3); err != nil {
			t.Fatal(err)
		}
		fault := errors.New("injected legacy stats commit failure")
		statsCommit = func(*gorm.DB) error { return fault }
		err := drain(70, 40)
		statsCommit = oldCommit
		if !errors.Is(err, fault) {
			t.Fatalf("injected settlement: %v", err)
		}
		if err := edit("ordinary", 0, 0); err != nil {
			t.Fatalf("ordinary edit with pending traffic: %v", err)
		}
		check("ordinary", 2, 3, 0, 0, 0, 1)

		err = edit("reset", 2, 3)
		var busy *ClientResourceError
		if !errors.As(err, &busy) || busy.Code != "DB_BUSY" {
			t.Fatalf("legacy reset with pending traffic: want DB_BUSY, got %v", err)
		}
		check("ordinary", 2, 3, 0, 0, 0, 1)

		statsMu.Lock()
		uncertainStatsCommit = &statsCommitBatch{db: db, err: errStatsCommitUnknown}
		statsMu.Unlock()
		err = edit("unknown", 2, 3)
		var uncertain *ClientResourceError
		if !errors.As(err, &uncertain) || uncertain.Code != "COMMIT_UNCERTAIN" {
			t.Fatalf("legacy reset with an unknown commit: want COMMIT_UNCERTAIN, got %v", err)
		}
		check("ordinary", 2, 3, 0, 0, 0, 1)
		statsMu.Lock()
		uncertainStatsCommit = nil
		statsMu.Unlock()

		if err := settle(nil); err != nil {
			t.Fatal(err)
		}
		check("ordinary", 72, 43, 0, 0, 0, 1)
		// Model a preflight that classified the form as ordinary, followed by
		// an in-transaction decision that the now-current baseline requires a cut.
		func() {
			unlock := lockLegacyStatsReset()
			defer unlock()
			tx := db.Begin()
			if tx.Error != nil {
				t.Fatal(tx.Error)
			}
			defer tx.Rollback()
			_, err := (&ClientService{}).save(tx, "edit", editData("needs retry", 2, 3), "example.com", false)
			var retry *ClientResourceError
			if !errors.As(err, &retry) || retry.Code != "DB_BUSY" {
				t.Fatalf("unprepared legacy reset: want DB_BUSY, got %v", err)
			}
		}()
		check("ordinary", 72, 43, 0, 0, 0, 1)
		if err := edit("reset", 2, 3); err != nil {
			t.Fatalf("legacy reset after settlement: %v", err)
		}
		check("reset", 72, 43, 72, 43, 1, 2)
		if err := drain(4, 6); err != nil {
			t.Fatal(err)
		}
		check("reset", 76, 49, 72, 43, 1, 2)
		projection, err := (&ClientService{}).Get(strconv.FormatUint(uint64(id), 10))
		if err != nil || projection == nil || len(*projection) != 1 {
			t.Fatalf("usage projection: %v %v", projection, err)
		}
		if client := (*projection)[0]; client.Up != 4 || client.Down != 6 {
			t.Fatalf("new cycle usage=%d/%d, want 4/6", client.Up, client.Down)
		}
	})
}
