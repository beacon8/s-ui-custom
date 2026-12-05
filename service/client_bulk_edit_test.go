package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database/model"
)

func bulkClientPayload(rows ...map[string]any) json.RawMessage {
	raw, err := json.Marshal(rows)
	if err != nil {
		panic(err)
	}
	return raw
}

func TestBulkEditAppliesLimitsAndEnableState(t *testing.T) {
	db := clientTestDB(t)
	a := createClient(t, db, &model.Client{Name: "bulk-lim-a", Enable: true, MaxConns: 1, IPLimit: 2, UpMbps: 3, DownMbps: 4})
	b := createClient(t, db, &model.Client{Name: "bulk-lim-b", Enable: false, MaxConns: 5})
	c := createClient(t, db, &model.Client{Name: "bulk-lim-c", Enable: true, MaxConns: 9, IPLimit: 9, UpMbps: 9, DownMbps: 9})

	raw := bulkClientPayload(
		map[string]any{"id": a.Id, "name": a.Name, "maxConns": 20, "ipLimit": 0, "upMbps": 5, "downMbps": 7, "enable": false, "config": map[string]any{}, "inbounds": []uint{}, "links": []any{}},
		map[string]any{"id": b.Id, "name": b.Name, "maxConns": 20, "ipLimit": 0, "upMbps": 5, "downMbps": 7, "enable": false, "config": map[string]any{}, "inbounds": []uint{}, "links": []any{}},
	)
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatalf("bulk edit failed: %v", err)
	}

	var gotA, gotB, gotC model.Client
	for _, tc := range []struct {
		id  uint
		out *model.Client
	}{{a.Id, &gotA}, {b.Id, &gotB}, {c.Id, &gotC}} {
		if err := db.First(tc.out, tc.id).Error; err != nil {
			t.Fatalf("reload %d: %v", tc.id, err)
		}
	}
	if gotA.MaxConns != 20 || gotA.IPLimit != 0 || gotA.UpMbps != 5 || gotA.DownMbps != 7 || gotA.Enable {
		t.Fatalf("unexpected A: %+v", gotA)
	}
	if gotB.MaxConns != 20 || gotB.IPLimit != 0 || gotB.UpMbps != 5 || gotB.DownMbps != 7 || gotB.Enable {
		t.Fatalf("unexpected B: %+v", gotB)
	}
	if gotC.MaxConns != 9 || gotC.IPLimit != 9 || gotC.UpMbps != 9 || gotC.DownMbps != 9 || !gotC.Enable {
		t.Fatalf("C outside the target set changed: %+v", gotC)
	}
}

func TestBulkEditRejectsDeletedClientWithoutResurrectingIt(t *testing.T) {
	db := clientTestDB(t)
	a := createClient(t, db, &model.Client{Name: "bulk-gone-a", MaxConns: 1})
	b := createClient(t, db, &model.Client{Name: "bulk-gone-b", MaxConns: 2})
	if err := db.Delete(&model.Client{}, b.Id).Error; err != nil {
		t.Fatal(err)
	}

	raw := bulkClientPayload(
		map[string]any{"id": a.Id, "name": a.Name, "maxConns": 20, "config": map[string]any{}, "inbounds": []uint{}},
		map[string]any{"id": b.Id, "name": b.Name, "maxConns": 20, "config": map[string]any{}, "inbounds": []uint{}},
	)
	_, err := (&ClientService{}).Save(db, "editbulk", raw, "")
	if err == nil || !strings.Contains(err.Error(), b.Name) || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("expected a missing-client error naming %q, got %v", b.Name, err)
	}

	var count int64
	if err := db.Model(&model.Client{}).Where("id = ?", b.Id).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("deleted client was recreated")
	}
	var gotA model.Client
	if err := db.First(&gotA, a.Id).Error; err != nil {
		t.Fatal(err)
	}
	if gotA.MaxConns != 1 {
		t.Fatalf("partial update leaked into A: %+v", gotA)
	}
}

func bulkPartialPayload(v map[string]any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

func TestBulkEditPartialKeepsConcurrentRenewal(t *testing.T) {
	db := clientTestDB(t)
	c := createClient(t, db, &model.Client{Name: "bulk-partial-a", UpMbps: 5, DownMbps: 9, MaxConns: 3})

	// Window B renews the client after window A opened the dialog.
	renewed := c.Expiry + 30*86400
	if err := db.Model(&model.Client{}).Where("id = ?", c.Id).Update("expiry", renewed).Error; err != nil {
		t.Fatal(err)
	}

	raw := bulkPartialPayload(map[string]any{"ids": []uint{c.Id}, "upMbps": 8})
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatalf("partial bulk edit failed: %v", err)
	}
	var got model.Client
	if err := db.First(&got, c.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.UpMbps != 8 || got.DownMbps != 9 {
		t.Fatalf("rates wrong: up=%d down=%d", got.UpMbps, got.DownMbps)
	}
	if got.Expiry != renewed {
		t.Fatalf("concurrent renewal was overwritten: expiry=%d want %d", got.Expiry, renewed)
	}
	if got.MaxConns != 3 {
		t.Fatalf("untouched field changed: maxConns=%d", got.MaxConns)
	}
}

func TestBulkEditPartialExplicitZeroAndDeltas(t *testing.T) {
	db := clientTestDB(t)
	c := createClient(t, db, &model.Client{Name: "bulk-partial-b", IPLimit: 5, Expiry: 1_800_000_000, Volume: 10 * 1024 * 1024 * 1024})
	raw := bulkPartialPayload(map[string]any{
		"ids": []uint{c.Id}, "ipLimit": 0, "addDays": 2, "addVolume": 1,
	})
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatalf("partial bulk edit failed: %v", err)
	}
	var got model.Client
	if err := db.First(&got, c.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.IPLimit != 0 {
		t.Fatalf("explicit zero did not clear ipLimit: %d", got.IPLimit)
	}
	if got.Expiry != 1_800_000_000+2*86400 {
		t.Fatalf("addDays not applied from the stored value: %d", got.Expiry)
	}
	if got.Volume != 11*1024*1024*1024 {
		t.Fatalf("addVolume not applied in GB: %d", got.Volume)
	}
}

func TestBulkEditPartialEnableOnly(t *testing.T) {
	db := clientTestDB(t)
	c := createClient(t, db, &model.Client{Name: "bulk-partial-c", Enable: true, MaxConns: 4})
	raw := bulkPartialPayload(map[string]any{"ids": []uint{c.Id}, "enable": false})
	if _, err := (&ClientService{}).Save(db, "editbulk", raw, ""); err != nil {
		t.Fatal(err)
	}
	var got model.Client
	if err := db.First(&got, c.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.Enable || got.MaxConns != 4 {
		t.Fatalf("unexpected state: enable=%v maxConns=%d", got.Enable, got.MaxConns)
	}
}

func TestBulkEditPartialRejectsEmptyOrMissingTargets(t *testing.T) {
	db := clientTestDB(t)
	c := createClient(t, db, &model.Client{Name: "bulk-partial-d", MaxConns: 1})

	if _, err := (&ClientService{}).Save(db, "editbulk", bulkPartialPayload(map[string]any{"ids": []uint{}, "maxConns": 9}), ""); err == nil {
		t.Fatal("empty target list must be rejected")
	}
	raw := bulkPartialPayload(map[string]any{"ids": []uint{c.Id, 999999}, "maxConns": 9})
	_, err := (&ClientService{}).Save(db, "editbulk", raw, "")
	if err == nil || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("expected missing-client error, got %v", err)
	}
	var got model.Client
	if err := db.First(&got, c.Id).Error; err != nil {
		t.Fatal(err)
	}
	if got.MaxConns != 1 {
		t.Fatalf("partial update leaked: maxConns=%d", got.MaxConns)
	}
}
