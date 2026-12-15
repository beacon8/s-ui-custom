package service

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database/model"
)

func TestLegacyGetAllAndLoadTokensPortableDialect(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		in1 := &model.Inbound{Type: "mixed", Tag: "legacy-in-1", Enable: true, OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1080}`)}
		in2 := &model.Inbound{Type: "mixed", Tag: "legacy-in-2", Enable: true, OutJson: json.RawMessage(`{}`), Options: json.RawMessage(`{"listen_port":1081}`)}
		if err := db.Create(in1).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(in2).Error; err != nil {
			t.Fatal(err)
		}
		c1 := &model.Client{
			Name: "legacy-a", Enable: true, Desc: "da", Group: "g-a", Remark: "ra",
			Volume: 1000, Expiry: 123456, MaxConns: 4, IPLimit: 5, UpMbps: 6, DownMbps: 7,
			UUID:               "66666666-6666-6666-6666-666666666666",
			DynamicDownEnabled: true, DynamicDownThresholdMbps: 10, DynamicDownTriggerSeconds: 11,
			DynamicDownLimitMbps: 8, DynamicDownLimitSeconds: 12,
			Config:   json.RawMessage(`{"mixed":{"username":"legacy-a","password":"pw"}}`),
			Inbounds: json.RawMessage(`[1,2]`), Links: json.RawMessage(`[]`),
		}
		c2 := &model.Client{Name: "legacy-b", Enable: false, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(c1).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(c2).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: c1.Id, InboundId: in2.Id, Position: 0}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: c1.Id, InboundId: in1.Id, Position: 1}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: c1.Id, TotalUp: 150, TotalDown: 260, BaseUp: 100, BaseDown: 200, OnlineAt: 99}).Error; err != nil {
			t.Fatal(err)
		}

		all, err := (&ClientService{}).GetAll()
		if err != nil {
			t.Fatalf("GetAll portable dialect failed: %v", err)
		}
		if all == nil || len(*all) != 2 {
			t.Fatalf("GetAll rows = %v, want 2", all)
		}
		byName := map[string]model.Client{}
		for _, c := range *all {
			byName[c.Name] = c
		}
		gotA := byName["legacy-a"]
		if gotA.Id != c1.Id || !gotA.Enable || gotA.Desc != "da" || gotA.Group != "g-a" || gotA.Remark != "ra" ||
			gotA.Volume != 1000 || gotA.Expiry != 123456 || gotA.MaxConns != 4 || gotA.IPLimit != 5 ||
			gotA.UpMbps != 6 || gotA.DownMbps != 7 || gotA.UUID != c1.UUID ||
			!gotA.DynamicDownEnabled || gotA.DynamicDownThresholdMbps != 10 || gotA.DynamicDownTriggerSeconds != 11 ||
			gotA.DynamicDownLimitMbps != 8 || gotA.DynamicDownLimitSeconds != 12 {
			t.Fatalf("GetAll lost selected columns: %+v", gotA)
		}
		if gotA.Up != 50 || gotA.Down != 60 || gotA.TotalUp != 100 || gotA.TotalDown != 200 || gotA.OnlineAt != 99 {
			t.Fatalf("GetAll usage projection = %+v", gotA)
		}
		var inbounds []uint
		if err := json.Unmarshal(gotA.Inbounds, &inbounds); err != nil || len(inbounds) != 2 || inbounds[0] != in2.Id || inbounds[1] != in1.Id {
			t.Fatalf("GetAll inbounds order = %s err=%v", gotA.Inbounds, err)
		}
		if gotB := byName["legacy-b"]; gotB.Id != c2.Id || gotB.Enable {
			t.Fatalf("GetAll second row = %+v", gotB)
		}

		// LoadTokens real query: permanent and future tokens for existing users
		// load; expired tokens and tokens of deleted/missing users do not.
		u1 := &model.User{Username: "token-user-1", Password: "x"}
		u2 := &model.User{Username: "token-user-2", Password: "x"}
		if err := db.Create(u1).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(u2).Error; err != nil {
			t.Fatal(err)
		}
		now := time.Now().Unix()
		rows := []model.Tokens{
			{Token: "tok-perm", Expiry: 0, UserId: u1.Id},
			{Token: "tok-future", Expiry: now + 3600, UserId: u2.Id},
			{Token: "tok-expired", Expiry: now - 1, UserId: u1.Id},
			{Token: "tok-orphan", Expiry: 0, UserId: 999999},
		}
		for i := range rows {
			if err := db.Create(&rows[i]).Error; err != nil {
				t.Fatal(err)
			}
		}
		raw, err := (&UserService{}).LoadTokens()
		if err != nil {
			t.Fatalf("LoadTokens portable dialect failed: %v", err)
		}
		var loaded []map[string]interface{}
		if err := json.Unmarshal(raw, &loaded); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, entry := range loaded {
			tok, _ := entry["token"].(string)
			user, _ := entry["username"].(string)
			got[tok] = user
		}
		var keys []string
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(got) != 2 || got["tok-perm"] != "token-user-1" || got["tok-future"] != "token-user-2" {
			t.Fatalf("LoadTokens rows = %v keys=%v", got, keys)
		}
		if _, ok := got["tok-expired"]; ok {
			t.Fatal("expired token loaded")
		}
		if _, ok := got["tok-orphan"]; ok {
			t.Fatal("orphan token loaded")
		}
	})
}
