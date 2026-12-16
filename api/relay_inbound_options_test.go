package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestRelayInboundOptionsBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		resetDatabaseSwitchFenceForTest()
		t.Cleanup(resetDatabaseSwitchFenceForTest)
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		db := database.GetDB()
		groups := []model.SubscriptionGroup{{SubID: "bound"}, {SubID: "unbound"}, {SubID: "other"}, {SubID: "many"}}
		inbounds := []model.Inbound{
			{Tag: "Alpha"}, {Tag: "beta_1"}, {Tag: "betaX1"}, {Tag: "other-only"},
		}
		for i := range inbounds {
			inbounds[i].Type = "vless"
			inbounds[i].Addrs = json.RawMessage(`[{"server":"not-an-option-field.example"}]`)
		}
		for _, fixture := range []any{&groups, &inbounds} {
			if err := db.Create(fixture).Error; err != nil {
				t.Fatal(err)
			}
		}
		makeClient := func(name string, ids ...uint) uint {
			t.Helper()
			client := model.Client{Name: name, Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbounds[3].Id))}
			if err := db.Create(&client).Error; err != nil {
				t.Fatal(err)
			}
			for index, id := range ids {
				if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: id, Position: index}).Error; err != nil {
					t.Fatal(err)
				}
			}
			return client.Id
		}
		first := makeClient("first-client-id", inbounds[1].Id, inbounds[2].Id)
		second := makeClient("first-member", inbounds[0].Id, inbounds[1].Id)
		other := makeClient("not-in-this-group", inbounds[3].Id)
		unbound := makeClient("legacy-json-only")
		members := []model.SubscriptionMember{
			{GroupId: groups[0].Id, ClientId: second, SubID: "first"},
			{GroupId: groups[0].Id, ClientId: first, SubID: "second", Revoked: true},
			{GroupId: groups[1].Id, ClientId: unbound, SubID: "unbound"},
			{GroupId: groups[2].Id, ClientId: other, SubID: "other"},
		}
		var orderedNames []string
		for i := 55; i > 0; i-- {
			name := fmt.Sprintf("preview-member-%02d", i)
			orderedNames = append(orderedNames, name)
			members = append(members, model.SubscriptionMember{
				GroupId: groups[3].Id, ClientId: makeClient(name, inbounds[0].Id), SubID: name,
			})
		}
		for _, member := range members {
			if err := db.Create(&member).Error; err != nil {
				t.Fatal(err)
			}
		}
		publicToken, err := service.RotateGroupSubscriptionToken(groups[0].Id)
		if err != nil {
			t.Fatal(err)
		}

		log := &outboundSaveSQLLogger{}
		previous := db.Logger
		db.Logger = log
		t.Cleanup(func() { db.Logger = previous })
		path := "/relayInboundOptions?groupId="
		groupPath := path + strconv.FormatUint(uint64(groups[0].Id), 10)
		for _, auth := range []struct {
			base   string
			client *http.Client
			token  string
		}{
			{"/api", panel, ""},
			{"/apiv2", srv.Client(), token},
		} {
			get := func(path string) relayInboundOptions {
				t.Helper()
				log.reset()
				status, _, msg, raw := iv6Req(t, auth.client, http.MethodGet, srv.URL+auth.base+path, auth.token, "", "", auth.token == "")
				var envelope struct{ Obj relayInboundOptions }
				if status != http.StatusOK || !msg.Success || json.Unmarshal(raw, &envelope) != nil {
					t.Fatalf("%s returned %d %s", path, status, raw)
				}
				if strings.Contains(string(raw), "not-an-option-field") || strings.Contains(string(raw), publicToken) {
					t.Fatal("options carried unrelated details")
				}
				if n := len(log.all()); n < 3 || n > 4 {
					t.Fatalf("options issued %d statements, want fixed query count", n)
				}
				return envelope.Obj
			}
			firstPage := get(groupPath + "&limit=1")
			if len(firstPage.Items) != 1 || firstPage.Items[0].ID != inbounds[0].Id || firstPage.NextAfter != inbounds[0].Id || firstPage.Unbound {
				t.Fatalf("first page: %+v", firstPage)
			}
			secondPage := get(groupPath + fmt.Sprintf("&limit=2&after=%d", firstPage.NextAfter))
			if len(secondPage.Items) != 2 || secondPage.Items[0].ID != inbounds[1].Id || secondPage.Items[1].ID != inbounds[2].Id || secondPage.NextAfter != 0 {
				t.Fatalf("second page: %+v", secondPage)
			}
			search := get(groupPath + "&q=" + url.QueryEscape("BETA_1"))
			if len(search.Items) != 1 || search.Items[0].ID != inbounds[1].Id || search.Unbound {
				t.Fatalf("literal tag search: %+v", search)
			}
			if missing := get(groupPath + "&q=other"); len(missing.Items) != 0 || missing.Unbound {
				t.Fatalf("empty search incorrectly used fallback: %+v", missing)
			}
			selected := get(groupPath + fmt.Sprintf("&inboundId=%d", inbounds[1].Id))
			if len(selected.Items) != 1 || !reflect.DeepEqual(selected.MemberNames, []string{"first-member", "first-client-id"}) {
				t.Fatalf("backfill and member order: %+v", selected)
			}
			previewPath := path + fmt.Sprintf("%d&inboundId=%d", groups[3].Id, inbounds[0].Id)
			preview := get(previewPath)
			if !reflect.DeepEqual(preview.MemberNames, orderedNames[:20]) || preview.NextMemberAfter == 0 {
				t.Fatalf("first preview page includes %d names and cursor %d", len(preview.MemberNames), preview.NextMemberAfter)
			}
			queries := log.all()
			memberSQL := queries[len(queries)-1]
			if !strings.Contains(memberSQL, "sm.group_id =") || !strings.Contains(memberSQL, "ci.inbound_id =") ||
				!strings.Contains(memberSQL, "sm.id >") || !strings.Contains(memberSQL, "LIMIT 21") {
				t.Fatalf("preview query is not a scoped keyset page: %s", memberSQL)
			}
			preview2 := get(previewPath + fmt.Sprintf("&memberAfter=%d", preview.NextMemberAfter))
			if !reflect.DeepEqual(preview2.MemberNames, orderedNames[20:40]) || preview2.NextMemberAfter <= preview.NextMemberAfter {
				t.Fatalf("second preview page: %+v", preview2)
			}
			preview3 := get(previewPath + fmt.Sprintf("&memberAfter=%d", preview2.NextMemberAfter))
			if !reflect.DeepEqual(preview3.MemberNames, orderedNames[40:]) || preview3.NextMemberAfter != 0 {
				t.Fatalf("last preview page: %+v", preview3)
			}
			largest := get(previewPath + "&limit=50")
			if !reflect.DeepEqual(largest.MemberNames, orderedNames[:50]) || largest.NextMemberAfter <= preview2.NextMemberAfter {
				t.Fatalf("50-member page: count=%d cursor=%d", len(largest.MemberNames), largest.NextMemberAfter)
			}
			if other := get(groupPath + fmt.Sprintf("&inboundId=%d", inbounds[3].Id)); len(other.Items) != 0 || len(other.MemberNames) != 0 {
				t.Fatalf("other group backfill: %+v", other)
			}
			fallback := get(path + fmt.Sprintf("%d&limit=1", groups[1].Id))
			if !fallback.Unbound || len(fallback.Items) != 1 || fallback.Items[0].ID != inbounds[0].Id || fallback.NextAfter == 0 {
				t.Fatalf("unbound group fallback: %+v", fallback)
			}
			for _, bad := range []string{
				path + "999999", groupPath + "&limit=51", groupPath + "&after=-1",
				previewPath + "&limit=51", previewPath + "&memberAfter=-1", groupPath + "&memberAfter=1",
			} {
				_, _, msg, _ := iv6Req(t, auth.client, http.MethodGet, srv.URL+auth.base+bad, auth.token, "", "", auth.token == "")
				if msg.Success || msg.Obj != nil {
					t.Fatalf("invalid options request fell back: %s", bad)
				}
			}
		}

		for _, auth := range []struct{ base, token string }{{"/api", ""}, {"/apiv2", ""}, {"/apiv2", publicToken}} {
			status, _, _, _ := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+auth.base+groupPath, auth.token, "", "", true)
			if status != http.StatusUnauthorized {
				t.Fatalf("%s accepted non-admin credentials: %d", auth.base, status)
			}
		}
		if entered, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !entered {
			t.Fatal(reason)
		}
		t.Cleanup(service.DatabaseSwitchFence.EndSwitch)
		log.reset()
		_, _, cookieMsg, _ := iv6Req(t, panel, http.MethodGet, srv.URL+"/api"+groupPath, "", "", "", true)
		_, _, tokenMsg, _ := iv6Req(t, srv.Client(), http.MethodGet, srv.URL+"/apiv2"+groupPath, token, "", "", false)
		if cookieMsg.Success || tokenMsg.Success || cookieMsg.Obj != nil || tokenMsg.Obj != nil || len(log.all()) != 0 {
			t.Fatal("database switch failed to fence relay option reads")
		}
	})
}
