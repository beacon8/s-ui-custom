package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func relayFormPost(t *testing.T, srvURL, action, token string, values url.Values) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srvURL+"/apiv2/"+action, strings.NewReader(values.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if token != "" {
		req.Header.Set("Token", token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestRelayWritesRejectMissingAndSubscriptionTokens(t *testing.T) {
	srv, adminToken, _ := apiv2TestServer(t)
	inbound := &model.Inbound{
		Type: "vless", Tag: "hk-relay", Enable: true,
		Addrs:   json.RawMessage(`[{"server":"default.example.com","server_port":8443,"remark":"default"}]`),
		Options: json.RawMessage(`{"listen_port":443}`), OutJson: json.RawMessage(`{}`),
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	group := &model.SubscriptionGroup{SubID: "relay-group", Name: "客户 A", CreatedAt: 1}
	if err := database.GetDB().Create(group).Error; err != nil {
		t.Fatal(err)
	}
	groupToken, err := service.RotateGroupSubscriptionToken(group.Id)
	if err != nil {
		t.Fatal(err)
	}
	client := &model.Client{Name: "A-01", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[1]`), Links: json.RawMessage(`[]`)}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatal(err)
	}
	member := &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: "relay-member", CreatedAt: 1}
	if err := database.GetDB().Create(member).Error; err != nil {
		t.Fatal(err)
	}
	memberToken, err := service.RotateMemberSubscriptionToken(member.Id)
	if err != nil {
		t.Fatal(err)
	}

	values := url.Values{}
	values.Set("name", "香港双入口")
	values.Set("entries", `[{"name":"香港 01","server":"hk1.example.com","server_port":20001}]`)

	for _, tc := range []struct {
		name  string
		token string
	}{
		{"no authentication", ""},
		{"group subscription token", groupToken},
		{"personal subscription token", memberToken},
		{"wrong token", "not-a-panel-token"},
	} {
		resp := relayFormPost(t, srv.URL, "saveRelayPlan", tc.token, values)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: status=%d, want 401", tc.name, resp.StatusCode)
		}
	}
	var before int64
	_ = database.GetDB().Model(model.RelayPlan{}).Count(&before).Error
	if before != 0 {
		t.Fatalf("rejected requests created %d plans", before)
	}

	resp := relayFormPost(t, srv.URL, "saveRelayPlan", adminToken, values)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin save plan status=%d", resp.StatusCode)
	}
	var plan model.RelayPlan
	if err := database.GetDB().Where("name = ?", "香港双入口").First(&plan).Error; err != nil {
		t.Fatal(err)
	}

	assign := url.Values{}
	assign.Set("groupId", jsonNumber(group.Id))
	assign.Set("inboundId", jsonNumber(uint(inbound.Id)))
	assign.Set("planId", jsonNumber(plan.Id))
	resp = relayFormPost(t, srv.URL, "assignRelayPlan", adminToken, assign)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin assign status=%d", resp.StatusCode)
	}
	var binding model.SubscriptionRelayBinding
	if err := database.GetDB().Where("group_id = ? AND inbound_id = ?", group.Id, inbound.Id).First(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if binding.PlanId != plan.Id {
		t.Fatalf("binding plan = %d, want %d", binding.PlanId, plan.Id)
	}
}

func jsonNumber(n uint) string {
	b, _ := json.Marshal(n)
	return string(b)
}
