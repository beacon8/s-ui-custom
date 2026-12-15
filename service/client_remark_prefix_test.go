package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestSubRemarkPrefixRebuildsLinks(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	inbound := model.Inbound{Type: "vless", Tag: "vl", Options: json.RawMessage(`{"listen_port": 443}`), Addrs: json.RawMessage(`[]`), OutJson: json.RawMessage(`{"server":"example.com"}`)}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := model.Client{
		Enable:   true,
		Name:     "c1",
		Remark:   "alice",
		Config:   json.RawMessage(`{"vless": {"name": "c1", "uuid": "8b5e6d3c-3f3e-4c1a-9b1e-2b8a4f6f0a11"}}`),
		Inbounds: json.RawMessage(fmt.Sprintf("[%d]", inbound.Id)),
		Links:    json.RawMessage(`[]`),
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}

	// Persist the legacy JSON membership once; online reads use the relation.
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
		t.Fatal(err)
	}
	links := func(prefix string) string {
		t.Helper()
		tx := db.Begin()
		if err := (&SettingService{}).Save(tx, json.RawMessage(`{"subRemarkPrefix": "`+prefix+`"}`)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatal(err)
		}
		inbounds := []model.Inbound{inbound}
		if err := (&ClientService{}).UpdateLinksByInboundChange(db, &inbounds, "example.com", ""); err != nil {
			t.Fatal(err)
		}
		got, err := (&ClientService{}).Get(strconv.Itoa(int(client.Id)))
		if err != nil || len(*got) != 1 {
			t.Fatalf("load client: %v %v", got, err)
		}
		return string((*got)[0].Links)
	}

	if got := links("false"); strings.Contains(got, "alice") || !strings.Contains(got, "vless://") {
		t.Errorf("prefix off: links still carry the remark or are missing: %s", got)
	}
	if got := links("true"); !strings.Contains(got, "alice-vl") {
		t.Errorf("prefix on: links lack the remark: %s", got)
	}
}
