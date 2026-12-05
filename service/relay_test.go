package service

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func relayTestDB(t *testing.T) *model.Inbound {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "relay.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	inbound := &model.Inbound{
		Type: "vless", Tag: "hk", Enable: true,
		Addrs:   json.RawMessage(`[{"server":"old.example.com","server_port":8443,"remark":"旧线路","tls":{"enabled":true,"server_name":"sni.example.com"}}]`),
		Options: json.RawMessage(`{"listen_port":443}`), OutJson: json.RawMessage(`{}`),
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	return inbound
}

func TestRelayPlanValidationAndDeletionGuard(t *testing.T) {
	relayTestDB(t)
	if _, err := SaveRelayPlan(0, "empty", nil); err == nil {
		t.Fatal("empty plan must be rejected")
	}
	if _, err := SaveRelayPlan(0, "bad port", []RelayEntry{{Name: "a", Server: "a.example.com", ServerPort: 70000}}); err == nil {
		t.Fatal("invalid port must be rejected")
	}
	if _, err := SaveRelayPlan(0, "bad host", []RelayEntry{{Name: "a", Server: "ftp://a.example.com", ServerPort: 20001}}); err == nil {
		t.Fatal("URL must not be accepted as a relay address")
	}
	before := model.Inbound{}
	if err := database.GetDB().First(&before, 1).Error; err != nil {
		t.Fatal(err)
	}
	plan, err := SaveRelayPlan(0, "香港双入口", []RelayEntry{{Name: "香港 01", Server: "hk1.example.com", ServerPort: 20001}})
	if err != nil {
		t.Fatal(err)
	}
	after := model.Inbound{}
	if err := database.GetDB().First(&after, 1).Error; err != nil {
		t.Fatal(err)
	}
	if string(before.Addrs) != string(after.Addrs) {
		t.Fatalf("saving a plan changed the inbound default: %s -> %s", before.Addrs, after.Addrs)
	}
	group := &model.SubscriptionGroup{SubID: "g", Name: "客户 A", CreatedAt: 1}
	if err := database.GetDB().Create(group).Error; err != nil {
		t.Fatal(err)
	}
	if err := AssignRelayPlan(group.Id, 1, plan.Id); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRelayPlan(plan.Id); err == nil || !strings.Contains(err.Error(), "still assigned") {
		t.Fatalf("delete in-use plan = %v, want assignment guard", err)
	}
	if err := AssignRelayPlan(group.Id, 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := DeleteRelayPlan(plan.Id); err != nil {
		t.Fatal(err)
	}
}

func TestSaveInboundRelayAddrsValidatesAndPreservesTLS(t *testing.T) {
	inbound := relayTestDB(t)
	bad := json.RawMessage(`[{"server":"bad host","server_port":20001,"remark":"x"}]`)
	if err := SaveInboundRelayAddrs(inbound.Id, bad, "panel.example"); err == nil {
		t.Fatal("invalid host must be rejected")
	}
	good := json.RawMessage(`[{"server":"hk1.example.com","server_port":21001,"remark":"香港 01","tls":{"enabled":true,"server_name":"new.example.com"}}]`)
	if err := SaveInboundRelayAddrs(inbound.Id, good, "panel.example"); err != nil {
		t.Fatal(err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, inbound.Id).Error; err != nil {
		t.Fatal(err)
	}
	var addrs []map[string]any
	if err := json.Unmarshal(stored.Addrs, &addrs); err != nil {
		t.Fatal(err)
	}
	if len(addrs) != 1 || addrs[0]["server"] != "hk1.example.com" {
		t.Fatalf("addrs = %s", stored.Addrs)
	}
	tls, ok := addrs[0]["tls"].(map[string]any)
	if !ok || tls["server_name"] != "new.example.com" {
		t.Fatalf("TLS override was lost: %s", stored.Addrs)
	}
}
