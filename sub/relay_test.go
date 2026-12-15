package sub

import (
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util"
)

type relayFixture struct {
	groupA   *model.SubscriptionGroup
	groupB   *model.SubscriptionGroup
	memberA1 *model.SubscriptionMember
	memberA2 *model.SubscriptionMember
	memberB1 *model.SubscriptionMember
	hk       *model.Inbound
	jp       *model.Inbound
	plan     *service.RelayPlanView
	a1       *model.Client
}

func makeRelayInbound(t *testing.T, tag string, port int, addrs string) *model.Inbound {
	t.Helper()
	inbound := &model.Inbound{
		Type: "vless", Tag: tag, Enable: true,
		Addrs:   json.RawMessage(addrs),
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":` + jsonNumber(port) + `}`),
		OutJson: json.RawMessage(`{"type":"vless","tag":"` + tag + `"}`),
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	return inbound
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func makeRelayClient(t *testing.T, name string, inbounds []*model.Inbound) *model.Client {
	t.Helper()
	ids := make([]uint, 0, len(inbounds))
	links := make([]map[string]string, 0, len(inbounds))
	for _, inbound := range inbounds {
		ids = append(ids, inbound.Id)
		generated := util.LinkGenerator(json.RawMessage(`{"vless":{"uuid":"11111111-1111-1111-1111-111111111111"}}`), inbound, "panel.example", "")
		for _, uri := range generated {
			links = append(links, map[string]string{"type": "local", "remark": inbound.Tag, "uri": uri})
		}
	}
	inboundsJSON, _ := json.Marshal(ids)
	linksJSON, _ := json.Marshal(links)
	client := &model.Client{
		Name: name, Enable: true, Expiry: 1_900_000_000, Volume: 50 << 30,
		Up: 1 << 30, Down: 2 << 30, OnlineAt: 1_800_000_000,
		Config:   json.RawMessage(`{"vless":{"uuid":"11111111-1111-1111-1111-111111111111"}}`),
		Inbounds: inboundsJSON, Links: linksJSON,
	}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatal(err)
	}
	for pos, inbound := range inbounds {
		if err := database.GetDB().Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: pos}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return client
}

func setupRelayFixture(t *testing.T) *relayFixture {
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
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	hk := makeRelayInbound(t, "hk", 443, `[{"server":"default-hk.example.com","server_port":8443,"remark":"-默认"}]`)
	jp := makeRelayInbound(t, "jp", 8443, `[{"server":"default-jp.example.com","server_port":9443,"remark":"-默认"}]`)
	a1 := makeRelayClient(t, "A-01", []*model.Inbound{hk})
	a2 := makeRelayClient(t, "A-02", []*model.Inbound{hk})
	b1 := makeRelayClient(t, "B-01", []*model.Inbound{hk})

	mkGroup := func(subID, name string, clients ...*model.Client) (*model.SubscriptionGroup, []*model.SubscriptionMember) {
		group := &model.SubscriptionGroup{SubID: subID, Name: name, CreatedAt: 1}
		if err := database.GetDB().Create(group).Error; err != nil {
			t.Fatal(err)
		}
		members := make([]*model.SubscriptionMember, 0, len(clients))
		for i, client := range clients {
			member := &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: subID + "-m" + jsonNumber(i+1), CreatedAt: 1}
			if err := database.GetDB().Create(member).Error; err != nil {
				t.Fatal(err)
			}
			members = append(members, member)
		}
		return group, members
	}
	ga, ma := mkGroup("grp-a", "客户 A", a1, a2)
	gb, mb := mkGroup("grp-b", "客户 B", b1)
	plan, err := service.SaveRelayPlan(0, "香港双入口", []service.RelayEntry{
		{Name: "香港 01", Server: "hk1.example.com", ServerPort: 20001},
		{Name: "香港 02", Server: "hk2.example.com", ServerPort: 20002},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AssignRelayPlan(ga.Id, hk.Id, plan.Id); err != nil {
		t.Fatal(err)
	}
	return &relayFixture{
		groupA: ga, groupB: gb,
		memberA1: ma[0], memberA2: ma[1], memberB1: mb[0],
		hk: hk, jp: jp, plan: plan, a1: a1,
	}
}

func relayToken(t *testing.T, member *model.SubscriptionMember) string {
	t.Helper()
	token, err := service.RotateMemberSubscriptionToken(member.Id)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func decodeRelayBody(t *testing.T, body *string) string {
	t.Helper()
	if body == nil {
		t.Fatal("nil body")
	}
	decoded, err := base64.StdEncoding.DecodeString(*body)
	if err != nil {
		t.Fatalf("decode subscription: %v", err)
	}
	return string(decoded)
}

func TestRelayAssignmentScopesGroupAndKeepsOtherInboundsIndependent(t *testing.T) {
	f := setupRelayFixture(t)
	groupToken, err := service.RotateGroupSubscriptionToken(f.groupA.Id)
	if err != nil {
		t.Fatal(err)
	}
	content, _, err := (&GroupSubService{}).GroupContent(f.groupA.SubID, groupToken, "")
	if err != nil {
		t.Fatal(err)
	}
	body := decodeRelayBody(t, content)
	for _, want := range []string{"hk1.example.com:20001", "hk2.example.com:20002"} {
		if !strings.Contains(body, want) {
			t.Fatalf("group A missing assigned entry %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "default-hk.example.com") {
		t.Fatal("group A still exposes the inbound default")
	}
	if strings.Count(body, "hk1.example.com:20001") != 2 {
		t.Fatalf("group A should use the plan for both members, got %d hk1 links", strings.Count(body, "hk1.example.com:20001"))
	}

	a2Token := relayToken(t, f.memberA2)
	personal, _, err := (&GroupSubService{}).PersonalContent(f.memberA2.SubID, a2Token, "")
	if err != nil {
		t.Fatal(err)
	}
	personalBody := decodeRelayBody(t, personal)
	if !strings.Contains(personalBody, "hk1.example.com:20001") || strings.Contains(personalBody, "default-hk") {
		t.Fatalf("personal subscription did not use the plan: %s", personalBody)
	}

	groupBToken, _ := service.RotateGroupSubscriptionToken(f.groupB.Id)
	groupB, _, err := (&GroupSubService{}).GroupContent(f.groupB.SubID, groupBToken, "")
	if err != nil {
		t.Fatal(err)
	}
	bBody := decodeRelayBody(t, groupB)
	if !strings.Contains(bBody, "default-hk.example.com:8443") || strings.Contains(bBody, "hk1.example.com") {
		t.Fatalf("group B should keep the inbound default: %s", bBody)
	}

	// A-01 also binds the Japan inbound. It must keep the Japan default while
	// still receiving the Hong Kong plan.
	links := []map[string]string{}
	for _, inbound := range []*model.Inbound{f.hk, f.jp} {
		for _, uri := range util.LinkGenerator(f.a1.Config, inbound, "panel.example", "") {
			links = append(links, map[string]string{"type": "local", "remark": inbound.Tag, "uri": uri})
		}
	}
	linksJSON, _ := json.Marshal(links)
	inboundsJSON, _ := json.Marshal([]uint{f.hk.Id, f.jp.Id})
	if err := database.GetDB().Model(&model.Client{}).Where("id = ?", f.a1.Id).Updates(map[string]any{
		"links": linksJSON, "inbounds": inboundsJSON,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.ClientInbound{ClientId: f.a1.Id, InboundId: f.jp.Id, Position: 1}).Error; err != nil {
		t.Fatal(err)
	}
	f.a1.Links = linksJSON
	f.a1.Inbounds = inboundsJSON
	a1Token := relayToken(t, f.memberA1)
	a1Content, _, err := (&GroupSubService{}).PersonalContent(f.memberA1.SubID, a1Token, "")
	if err != nil {
		t.Fatal(err)
	}
	a1Body := decodeRelayBody(t, a1Content)
	if !strings.Contains(a1Body, "hk1.example.com:20001") || !strings.Contains(a1Body, "default-jp.example.com:9443") {
		t.Fatalf("A-01 must use HK plan and keep JP default: %s", a1Body)
	}
	if strings.Contains(a1Body, "default-hk.example.com") {
		t.Fatal("A-01 still uses the HK default")
	}
}

func TestRelayPlanReuseUpdateAndInherit(t *testing.T) {
	f := setupRelayFixture(t)
	if err := service.AssignRelayPlan(f.groupB.Id, f.hk.Id, f.plan.Id); err != nil {
		t.Fatal(err)
	}
	updated, err := service.SaveRelayPlan(f.plan.Id, f.plan.Name, []service.RelayEntry{
		{Name: "香港 01", Server: "hk1.example.com", ServerPort: 21001},
		{Name: "香港 02", Server: "hk2.example.com", ServerPort: 21002},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.UsedBy) != 2 {
		t.Fatalf("plan should be used by both groups, got %+v", updated.UsedBy)
	}
	tokenA, _ := service.RotateGroupSubscriptionToken(f.groupA.Id)
	bodyA, _, err := (&GroupSubService{}).GroupContent(f.groupA.SubID, tokenA, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decodeRelayBody(t, bodyA), "hk1.example.com:21001") {
		t.Fatal("group A did not pick up the shared plan update")
	}
	tokenB, _ := service.RotateGroupSubscriptionToken(f.groupB.Id)
	bodyB, _, err := (&GroupSubService{}).GroupContent(f.groupB.SubID, tokenB, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decodeRelayBody(t, bodyB), "hk2.example.com:21002") {
		t.Fatal("group B did not pick up the shared plan update")
	}
	if err := service.AssignRelayPlan(f.groupA.Id, f.hk.Id, 0); err != nil {
		t.Fatal(err)
	}
	bodyA, _, err = (&GroupSubService{}).GroupContent(f.groupA.SubID, tokenA, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decodeRelayBody(t, bodyA), "default-hk.example.com:8443") {
		t.Fatal("group A did not restore the inbound default")
	}
	bodyB, _, err = (&GroupSubService{}).GroupContent(f.groupB.SubID, tokenB, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decodeRelayBody(t, bodyB), "hk1.example.com:21001") {
		t.Fatal("group B lost the plan when group A inherited")
	}
}

func TestRelayFormatsShareEffectiveEntries(t *testing.T) {
	f := setupRelayFixture(t)
	token, _ := service.RotateGroupSubscriptionToken(f.groupA.Id)
	jsonBody, _, err := (&GroupSubService{}).GroupContent(f.groupA.SubID, token, "json")
	if err != nil || jsonBody == nil {
		t.Fatalf("json: %v", err)
	}
	if !strings.Contains(*jsonBody, `"server": "hk1.example.com"`) || !strings.Contains(*jsonBody, `"server_port": 20001`) {
		t.Fatalf("json did not use the plan: %s", *jsonBody)
	}
	clashBody, _, err := (&GroupSubService{}).GroupContent(f.groupA.SubID, token, "clash")
	if err != nil || clashBody == nil {
		t.Fatalf("clash: %v", err)
	}
	if !strings.Contains(*clashBody, "server: hk1.example.com") || !strings.Contains(*clashBody, "port: 20001") {
		t.Fatalf("clash did not use the plan: %s", *clashBody)
	}
}

func TestRelayPlanPreservesTLSAndSNI(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "relay-tls.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	tlsRow := &model.Tls{
		Name:   "relay-tls",
		Server: json.RawMessage(`{"enabled":true,"server_name":"sni.example.com"}`),
		Client: json.RawMessage(`{"enabled":true,"server_name":"sni.example.com"}`),
	}
	if err := database.GetDB().Create(tlsRow).Error; err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{
		Type: "vless", Tag: "tls-in", Enable: true, TlsId: tlsRow.Id,
		Addrs:   json.RawMessage(`[{"server":"default.example.com","server_port":443,"remark":"默认"}]`),
		Options: json.RawMessage(`{"listen_port":443}`),
		OutJson: json.RawMessage(`{"type":"vless","tag":"tls-in","tls":{"enabled":true,"server_name":"sni.example.com"}}`),
	}
	inbound.Tls = tlsRow
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := makeRelayClient(t, "TLS-01", []*model.Inbound{inbound})
	group := &model.SubscriptionGroup{SubID: "tls-group", Name: "TLS 客户", CreatedAt: 1}
	if err := database.GetDB().Create(group).Error; err != nil {
		t.Fatal(err)
	}
	member := &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: "tls-member", CreatedAt: 1}
	if err := database.GetDB().Create(member).Error; err != nil {
		t.Fatal(err)
	}
	plan, err := service.SaveRelayPlan(0, "TLS 方案", []service.RelayEntry{{Name: "中转 01", Server: "relay.example.com", ServerPort: 2443}})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AssignRelayPlan(group.Id, inbound.Id, plan.Id); err != nil {
		t.Fatal(err)
	}
	token := relayToken(t, member)
	content, _, err := (&GroupSubService{}).PersonalContent(member.SubID, token, "")
	if err != nil {
		t.Fatal(err)
	}
	body := decodeRelayBody(t, content)
	if !strings.Contains(body, "relay.example.com:2443") || !strings.Contains(body, "security=tls") || !strings.Contains(body, "sni=sni.example.com") {
		t.Fatalf("relay link lost TLS/SNI semantics: %s", body)
	}
	jsonBody, _, err := (&GroupSubService{}).PersonalContent(member.SubID, token, "json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(*jsonBody, `"server": "relay.example.com"`) || !strings.Contains(*jsonBody, `"server_name": "sni.example.com"`) {
		t.Fatalf("relay JSON lost TLS/SNI semantics: %s", *jsonBody)
	}
}
