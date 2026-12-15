package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm"
)

func clientTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	return database.GetDB()
}

func createClient(t *testing.T, db *gorm.DB, c *model.Client) *model.Client {
	t.Helper()
	if c.Config == nil {
		c.Config = json.RawMessage(`{}`)
	}
	if c.Inbounds == nil {
		c.Inbounds = json.RawMessage(`[]`)
	}
	if c.Links == nil {
		c.Links = json.RawMessage(`[]`)
	}
	if err := db.Create(c).Error; err != nil {
		t.Fatalf("creating client: %v", err)
	}
	return c
}

func reload(t *testing.T, db *gorm.DB, id uint) model.Client {
	t.Helper()
	var got model.Client
	if err := db.Model(model.Client{}).Where("id = ?", id).First(&got).Error; err != nil {
		t.Fatalf("reloading client: %v", err)
	}
	return got
}

// With reset_days zero, NextReset became dt + 0 == dt, so the row matched again
// every minute and a quota-limited account became effectively unlimited.
func TestPeriodicResetSkipsZeroResetDays(t *testing.T) {
	db := clientTestDB(t)
	s := &ClientService{}

	const now = int64(1_000_000)
	c := createClient(t, db, &model.Client{
		Name:      "zero-days",
		Enable:    true,
		AutoReset: true,
		ResetDays: 0,
		NextReset: now - 1, // already due
		Up:        500,
		Down:      700,
	})

	if _, err := s.ResetClients(db, now); err != nil {
		t.Fatalf("ResetClients: %v", err)
	}

	got := reload(t, db, c.Id)
	if got.Up != 500 || got.Down != 700 {
		t.Errorf("traffic was reset for a client with reset_days = 0: up=%d down=%d", got.Up, got.Down)
	}
	if got.TotalUp != 0 || got.TotalDown != 0 {
		t.Errorf("traffic was folded into the totals: total_up=%d total_down=%d", got.TotalUp, got.TotalDown)
	}
}

// The normal path: a due client is reset and its boundary moved forward.
func TestPeriodicResetRollsTrafficForward(t *testing.T) {
	db := clientTestDB(t)
	s := &ClientService{}

	const now = int64(1_000_000)
	c := createClient(t, db, &model.Client{
		Name:      "monthly",
		Enable:    true,
		AutoReset: true,
		ResetDays: 30,
		NextReset: now - 1,
		Up:        500,
		Down:      700,
		TotalUp:   100,
		TotalDown: 200,
	})

	if _, err := s.ResetClients(db, now); err != nil {
		t.Fatalf("ResetClients: %v", err)
	}

	got := reload(t, db, c.Id)
	if want := now + 30*86400; got.NextReset != want {
		t.Errorf("next_reset = %d, want %d", got.NextReset, want)
	}
	projected, err := (&ClientService{}).Get(fmt.Sprint(c.Id))
	if err != nil || len(*projected) != 1 {
		t.Fatalf("load projected client: %v %v", projected, err)
	}
	p := (*projected)[0]
	if p.Up != 0 || p.Down != 0 {
		t.Errorf("period traffic was not cleared: up=%d down=%d", p.Up, p.Down)
	}
	if p.TotalUp != 600 || p.TotalDown != 900 {
		t.Errorf("history totals = %d/%d, want 600/900", p.TotalUp, p.TotalDown)
	}
	usage, err := database.LoadClientUsage(db, []uint{c.Id})
	if err != nil || usage[c.Id].TotalUp != 600 || usage[c.Id].BaseUp != 600 || usage[c.Id].TotalDown != 900 || usage[c.Id].BaseDown != 900 {
		t.Errorf("usage after reset = %+v %v", usage[c.Id], err)
	}
}

// A client whose boundary is still in the future must be left alone.
func TestPeriodicResetLeavesFutureBoundariesAlone(t *testing.T) {
	db := clientTestDB(t)
	s := &ClientService{}

	const now = int64(1_000_000)
	c := createClient(t, db, &model.Client{
		Name:      "not-due",
		Enable:    true,
		AutoReset: true,
		ResetDays: 30,
		NextReset: now + 86400,
		Up:        500,
	})

	if _, err := s.ResetClients(db, now); err != nil {
		t.Fatalf("ResetClients: %v", err)
	}

	if got := reload(t, db, c.Id); got.Up != 500 {
		t.Errorf("a client that was not due had its traffic reset: up=%d", got.Up)
	}
}

// A stale editor form must not roll back usage written by the stats job.
func TestEditDoesNotRollBackTraffic(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientTestDB(t)
		cf := createClient(t, db, &model.Client{Name: "someone", Enable: true})
		tx := db.Begin()
		if err := database.ApplyClientUsageDelta(tx, cf.Id, 1500, 2500, 100); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		// The form posts back stale counters from when it opened.
		stale := map[string]any{
			"id": cf.Id, "name": "someone", "enable": true, "desc": "edited",
			"up": 100, "down": 200, "totalUp": 0, "totalDown": 0, "inbounds": []uint{},
		}
		payload, _ := json.Marshal(stale)
		tx = db.Begin()
		if _, err := (&ClientService{}).Save(tx, "edit", payload, "example.com"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		got, err := (&ClientService{}).Get(fmt.Sprint(cf.Id))
		if err != nil || len(*got) != 1 {
			t.Fatalf("load client: %v %v", got, err)
		}
		if (*got)[0].Up != 1500 || (*got)[0].Down != 2500 {
			t.Errorf("stale form values were not ignored: up=%d down=%d, want 1500/2500", (*got)[0].Up, (*got)[0].Down)
		}
		if (*got)[0].Desc != "edited" {
			t.Errorf("configuration edit was lost: desc=%q", (*got)[0].Desc)
		}
	})
}

// Built by string concatenation, a name with a quote or backslash produced a
// changes-log row no reader could parse.
func TestClientNameJSONIsValid(t *testing.T) {
	for _, name := range []string{
		`plain`,
		`he"llo`,
		`back\slash`,
		`both"and\`,
		"new\nline",
		`emoji 🎈`,
	} {
		raw := clientNameJSON(name)
		var decoded string
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Errorf("name %q produced invalid JSON %s: %v", name, raw, err)
			continue
		}
		if decoded != name {
			t.Errorf("round trip of %q gave %q", name, decoded)
		}
	}
}

// The existing frontend reset button posts up=0, down=0 and total totals
// raised by the displayed current period; the server advances the cycle
// baseline atomically and never writes the legacy columns.
func TestResetUsageThroughTheClientForm(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientTestDB(t)
		c := createClient(t, db, &model.Client{Name: "someone", Enable: true})
		if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 14_000, TotalDown: 26_000, BaseUp: 10_000, BaseDown: 20_000, OnlineAt: 5}).Error; err != nil {
			t.Fatal(err)
		}
		reset := map[string]any{
			"id": c.Id, "name": "someone", "enable": true,
			"up": 0, "down": 0, "totalUp": 14_000, "totalDown": 26_000, "inbounds": []uint{},
		}
		payload, _ := json.Marshal(reset)
		tx := db.Begin()
		if _, err := (&ClientService{}).Save(tx, "edit", payload, "example.com"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		usage, err := database.LoadClientUsage(db, []uint{c.Id})
		if err != nil {
			t.Fatal(err)
		}
		row := usage[c.Id]
		if row.TotalUp != 14_000 || row.BaseUp != 14_000 || row.TotalDown != 26_000 || row.BaseDown != 26_000 || row.Cycle != 1 {
			t.Fatalf("usage after reset = %+v", row)
		}
		got, _ := (&ClientService{}).Get(fmt.Sprint(c.Id))
		if (*got)[0].Up != 0 || (*got)[0].Down != 0 || (*got)[0].TotalUp != 14_000 || (*got)[0].TotalDown != 26_000 {
			t.Fatalf("projected after reset = %+v", (*got)[0])
		}
	})
}

// Traffic that arrives while the form is open is folded into the reset
// baseline, not lost and never overwritten by the stale form values.
func TestResetUsageCountsTrafficArrivingWhileOpen(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientTestDB(t)
		c := createClient(t, db, &model.Client{Name: "someone", Enable: true})
		if err := db.Create(&model.ClientUsage{ClientId: c.Id, TotalUp: 1500, TotalDown: 1000, BaseUp: 500, BaseDown: 0}).Error; err != nil {
			t.Fatal(err)
		}
		tx := db.Begin()
		if err := database.ApplyClientUsageDelta(tx, c.Id, 2000, 8000, 10); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		// A form rendered before that, with totals computed from what it saw.
		reset := map[string]any{
			"id": c.Id, "name": "someone", "enable": true,
			"up": 0, "down": 0, "totalUp": 1500, "totalDown": 1000, "inbounds": []uint{},
		}
		payload, _ := json.Marshal(reset)
		tx = db.Begin()
		if _, err := (&ClientService{}).Save(tx, "edit", payload, "example.com"); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		usage, err := database.LoadClientUsage(db, []uint{c.Id})
		if err != nil {
			t.Fatal(err)
		}
		row := usage[c.Id]
		if row.TotalUp != 3500 || row.TotalDown != 9000 || row.BaseUp != 3500 || row.BaseDown != 9000 {
			t.Fatalf("usage after concurrent reset = %+v, want lifetime/base 3500/9000", row)
		}
	})
}

// A periodic reset that re-enables a depleted client must move LastUpdate, or
// the panel never reloads and keeps showing the client as disabled (#1287).
func TestPeriodicResetReenablesAndAnnounces(t *testing.T) {
	db := clientTestDB(t)
	s := &ClientService{}

	const now = int64(1_000_000)
	if err := db.Create(&model.Inbound{Id: 7, Type: "trojan", Tag: "in-7", Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":443}`)}).Error; err != nil {
		t.Fatal(err)
	}
	c := createClient(t, db, &model.Client{
		Name:      "depleted",
		Enable:    true,
		AutoReset: true,
		ResetDays: 30,
		NextReset: now - 1,
		Volume:    100,
		Up:        200,
		Inbounds:  json.RawMessage(`[7]`),
	})
	if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: 7, Position: 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(model.Client{}).Where("id = ?", c.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	LastUpdate = 0

	ids, err := s.ResetClients(db, now)
	if err != nil {
		t.Fatal(err)
	}
	got := reload(t, db, c.Id)
	if !got.Enable {
		t.Errorf("expected enabled after periodic reset")
	}
	projected, err := (&ClientService{}).Get(fmt.Sprint(c.Id))
	if err != nil || len(*projected) != 1 {
		t.Fatalf("load projected client: %v %v", projected, err)
	}
	if (*projected)[0].Up != 0 || (*projected)[0].TotalUp != 200 {
		t.Errorf("expected reset current 0 / history 200, got up=%d totalUp=%d", (*projected)[0].Up, (*projected)[0].TotalUp)
	}
	if len(ids) != 1 || ids[0] != 7 {
		t.Errorf("expected its inbound to be updated, got %v", ids)
	}
	if LastUpdate != now {
		t.Errorf("LastUpdate = %d, want %d so the panel reloads", LastUpdate, now)
	}
}
