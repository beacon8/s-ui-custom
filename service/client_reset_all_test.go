package service

import (
	"encoding/json"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// The global reset now updates users in place instead of restarting the core,
// so it must report the inbounds whose user lists changed: those of the
// clients it re-enabled, and only those. #1278
func TestResetAllClientsTrafficReturnsReenabledInbounds(t *testing.T) {
	db := settingTestDB(t)
	clients := []model.Client{
		{Name: "depleted", Enable: true, Up: 10, Down: 10, Inbounds: json.RawMessage(`[1,2]`)},
		{Name: "active", Enable: true, Up: 5, Inbounds: json.RawMessage(`[3]`)},
		{Name: "idle", Enable: true, Inbounds: json.RawMessage(`[4]`)},
	}
	for i := 1; i <= 4; i++ {
		if err := db.Create(&model.Inbound{Id: uint(i), Type: "trojan", Tag: "in-" + string(rune('0'+i)), Enable: true, Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":443}`)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i := range clients {
		clients[i].Config = json.RawMessage(`{}`)
		clients[i].Links = json.RawMessage(`[]`)
		if err := db.Create(&clients[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	relations := []model.ClientInbound{
		{ClientId: 1, InboundId: 1, Position: 0}, {ClientId: 1, InboundId: 2, Position: 1},
		{ClientId: 2, InboundId: 3, Position: 0},
		{ClientId: 3, InboundId: 4, Position: 0},
	}
	if err := db.Create(&relations).Error; err != nil {
		t.Fatal(err)
	}
	// Created enabled, then disabled: a false bool is GORM's zero value and
	// would be replaced by the column default on create.
	if err := db.Model(model.Client{}).Where("name = ?", "depleted").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}

	ids, err := (&ClientService{}).ResetAllClientsTraffic()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0]+ids[1] != 3 {
		t.Errorf("expected inbounds [1 2] of the re-enabled client, got %v", ids)
	}

	projected, err := (&ClientService{}).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range *projected {
		if !c.Enable || c.Up+c.Down != 0 {
			t.Errorf("%s: expected enabled with zero traffic, got enable=%v up=%d down=%d", c.Name, c.Enable, c.Up, c.Down)
		}
	}
	usage, err := database.LoadClientUsage(db, []uint{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	if usage[1].TotalUp != 10 || usage[1].TotalDown != 10 || usage[1].BaseUp != 10 || usage[1].BaseDown != 10 || usage[1].Cycle != 1 {
		t.Errorf("depleted usage = %+v, want lifetime/base 10/10 cycle 1", usage[1])
	}
	if usage[2].BaseUp != 5 || usage[3].BaseUp != 0 {
		t.Errorf("other usage baselines = %+v %+v", usage[2], usage[3])
	}
}
