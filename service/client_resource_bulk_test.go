package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func bulkPartialUpdate(t *testing.T, db *gorm.DB, ids []uint, extra map[string]any) error {
	t.Helper()
	payload := map[string]any{"ids": ids}
	for k, v := range extra {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		_, err := (&ClientService{}).Save(tx, "editbulk", raw, "")
		return err
	})
}

func TestLegacyBulkEditPartialUsesSetSQLAndPreservesSemantics(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		const total = 1000
		for start := 0; start < total; start += 500 {
			end := start + 500
			if end > total {
				end = total
			}
			batch := make([]model.Client, 0, end-start)
			for i := start; i < end; i++ {
				batch = append(batch, model.Client{
					Name: fmt.Sprintf("bulk-set-%04d", i+1), Enable: true,
					Expiry: 1_900_000_000, Volume: 10 * (1 << 30),
					Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`),
				})
			}
			if err := db.CreateInBatches(batch, 500).Error; err != nil {
				t.Fatal(err)
			}
		}
		var clients []model.Client
		if err := db.Order("id ASC").Find(&clients).Error; err != nil {
			t.Fatal(err)
		}
		ids1000 := make([]uint, 0, 1000)
		for _, c := range clients {
			ids1000 = append(ids1000, c.Id)
		}
		rec := &clientPageSQLLogger{}
		previousLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = previousLogger }()

		counts := map[int]int{}
		for _, size := range []int{1, 100, 1000} {
			ids := append([]uint(nil), ids1000[:size]...)
			rec.reset()
			if err := bulkPartialUpdate(t, db, ids, map[string]any{"maxConns": size, "upMbps": 8}); err != nil {
				t.Fatalf("bulk size %d: %v", size, err)
			}
			counts[size] = rec.count()
			t.Logf("bulk-partial backend=%s size=%d sql=%d", db.Dialector.Name(), size, rec.count())
			if rec.count() > 40 {
				t.Fatalf("bulk size %d used %d SQL statements; expected bounded set update:\n%s", size, rec.count(), rec.all())
			}
		}
		if counts[1000] <= counts[100] {
			t.Fatalf("SQL count did not stay bounded/sublinear: 100=%d 1000=%d", counts[100], counts[1000])
		}
		var updated model.Client
		if err := db.First(&updated, ids1000[0]).Error; err != nil {
			t.Fatal(err)
		}
		if updated.MaxConns != 1000 || updated.UpMbps != 8 {
			t.Fatalf("bulk set update not applied: %+v", updated)
		}
		var untouched model.Client
		if err := db.Create(&model.Client{Name: "bulk-untouched", Enable: true, Config: json.RawMessage(`{}`)}).Error; err != nil {
			t.Fatal(err)
		}
		db.Where("name = ?", "bulk-untouched").First(&untouched)

		// Duplicate ids collapse; missing id fails whole batch without writes.
		before := reload(t, db, ids1000[0])
		dupErr := bulkPartialUpdate(t, db, []uint{ids1000[0], ids1000[0]}, map[string]any{"ipLimit": 6})
		if dupErr != nil {
			t.Fatalf("duplicate ids rejected: %v", dupErr)
		}
		after := reload(t, db, ids1000[0])
		if after.IPLimit != 6 || after.MaxConns != before.MaxConns {
			t.Fatalf("duplicate ids update = %+v", after)
		}
		before = reload(t, db, ids1000[0])
		err := bulkPartialUpdate(t, db, []uint{ids1000[0], 999999}, map[string]any{"maxConns": 123})
		if err == nil || !strings.Contains(err.Error(), "999999") || !strings.Contains(err.Error(), "no longer exists") {
			t.Fatalf("missing id error = %v", err)
		}
		after = reload(t, db, ids1000[0])
		if after.MaxConns != before.MaxConns {
			t.Fatalf("missing-id batch partially updated: %+v", after)
		}
		// Invalid shared rule fails before any write.
		before = reload(t, db, ids1000[0])
		err = bulkPartialUpdate(t, db, []uint{ids1000[0], ids1000[1]}, map[string]any{
			"maxConns":    77,
			"dynamicDown": map[string]any{"enabled": true, "thresholdMbps": 0, "triggerSeconds": 1, "limitMbps": 1, "limitSeconds": 1},
		})
		if err == nil {
			t.Fatal("invalid dynamic rule accepted")
		}
		after = reload(t, db, ids1000[0])
		if after.MaxConns != before.MaxConns {
			t.Fatalf("invalid rule partially updated: %+v", after)
		}
		// Positive renewal/volume increments apply only when existing > 0;
		// explicit zero clears while negative limits clamp to zero.
		if err := bulkPartialUpdate(t, db, []uint{ids1000[1], ids1000[2]}, map[string]any{
			"maxConns": -5, "ipLimit": 0, "addDays": 2, "addVolume": 1,
			"enable": false,
		}); err != nil {
			t.Fatalf("renew partial: %v", err)
		}
		c1 := reload(t, db, ids1000[1])
		if c1.MaxConns != 0 || c1.IPLimit != 0 || c1.Enable || c1.Expiry != 1_900_000_000+2*86400 || c1.Volume != 11*(1<<30) {
			t.Fatalf("renew partial state = %+v", c1)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", ids1000[3]).Updates(map[string]any{"expiry": 0, "volume": 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := bulkPartialUpdate(t, db, []uint{ids1000[3]}, map[string]any{"addDays": 2, "addVolume": 3}); err != nil {
			t.Fatal(err)
		}
		perm := reload(t, db, ids1000[3])
		if perm.Expiry != 0 || perm.Volume != 0 {
			t.Fatalf("permanent client changed by renew: %+v", perm)
		}
		// Concurrent distinct-field writes both survive.
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- bulkPartialUpdate(t, db, []uint{ids1000[4]}, map[string]any{"upMbps": 17})
		}()
		go func() {
			defer wg.Done()
			_, ce := (&ClientResourceService{}).PatchClient(ids1000[4], json.RawMessage(`{"remark":"concurrent-single"}`), "admin")
			if ce != nil {
				errs <- fmt.Errorf("patch: %+v", ce)
				return
			}
			errs <- nil
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent distinct writes: %v", err)
			}
		}
		concurrent := reload(t, db, ids1000[4])
		if concurrent.UpMbps != 17 || concurrent.Remark != "concurrent-single" {
			t.Fatalf("concurrent writes lost a field: %+v", concurrent)
		}
		_ = untouched
	})
}
