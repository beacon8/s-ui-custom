package sub

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

// A disabled inbound is not listening, so its links must not be served. #1327
func TestSubsSkipDisabledInbounds(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	inbounds := []model.Inbound{
		{Type: "vless", Tag: "on", Enable: true, Addrs: json.RawMessage(`[{"server":"on.example","server_port":443,"remark":"on"}]`), OutJson: json.RawMessage(`{"server":"on.example"}`), Options: json.RawMessage(`{"listen_port":443}`)},
		{Type: "vless", Tag: "off", Enable: true, Addrs: json.RawMessage(`[{"server":"off.example","server_port":443,"remark":"off"}]`), OutJson: json.RawMessage(`{"server":"off.example"}`), Options: json.RawMessage(`{"listen_port":443}`)},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(model.Inbound{}).Where("tag = ?", "off").Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	client := model.Client{
		Name:     "alice",
		Enable:   true,
		Config:   json.RawMessage(`{"vless":{"uuid":"11111111-1111-4111-8111-111111111111"}}`),
		Inbounds: json.RawMessage(`[2,1]`),
		Links: json.RawMessage(`[
			{"type":"local","remark":"on","uri":"vless://stale-on"},
			{"type":"local","remark":"off","uri":"vless://stale-off"},
			{"type":"external","remark":"off","uri":"socks://ext"}
		]`),
	}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	for pos, inboundID := range []uint{2, 1} {
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inboundID, Position: pos}).Error; err != nil {
			t.Fatal(err)
		}
	}

	result, _, err := (&SubService{}).GetSubs("alice")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(*result)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(decoded), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "on.example") || lines[1] != "socks://ext" {
		t.Fatalf("links = %q, want the enabled local link and the external one", decoded)
	}
	if strings.Contains(string(decoded), "off.example") || strings.Contains(string(decoded), "stale-") {
		t.Fatalf("disabled or residual local link served: %q", decoded)
	}

	_, ins, err := (&JsonService{}).getData("alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(ins) != 1 || ins[0].Tag != "on" {
		t.Fatalf("json/clash subs got inbounds %v, want only the enabled one", ins)
	}
}
