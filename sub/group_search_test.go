package sub

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
)

func TestSearchMembersFiltersAndPages(t *testing.T) {
	if err := database.InitDB(filepath.Join(t.TempDir(), "search.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})

	mkClient := func(name string, enable bool) *model.Client {
		c := &model.Client{Name: name, Enable: enable, Config: json.RawMessage(`{}`),
			Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
		return c
	}
	group := func(name string, revoked bool) *model.SubscriptionGroup {
		g := &model.SubscriptionGroup{SubID: "g-" + name, Name: name, Revoked: revoked}
		if err := db.Create(g).Error; err != nil {
			t.Fatal(err)
		}
		return g
	}
	member := func(g *model.SubscriptionGroup, c *model.Client, revoked bool) {
		if err := db.Create(&model.SubscriptionMember{
			GroupId: g.Id, ClientId: c.Id, SubID: fmt.Sprintf("m-%d", c.Id), Revoked: revoked,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}

	groups := make([]*model.SubscriptionGroup, 12)
	for i := range groups {
		groups[i] = group(fmt.Sprintf("Group-%02d", i+1), i == 11)
	}
	for i := 0; i < 24; i++ {
		c := mkClient(fmt.Sprintf("Sub-%02d", i+1), true)
		member(groups[i/2], c, false)
	}
	target := mkClient("Target-User", true)
	member(groups[1], target, false)
	disabled := mkClient("Disabled-User", false)
	member(groups[9], disabled, false)
	revokedMember := mkClient("MemberRevoked-User", true)
	member(groups[10], revokedMember, true)

	svc := &GroupSubService{}
	items, total, err := svc.SearchMembers("Target", "", 1, 10)
	if err != nil || total != 1 || len(items) != 1 || items[0].GroupName != "Group-02" {
		t.Fatalf("target search: total=%d items=%+v err=%v", total, items, err)
	}

	_, activeTotal, err := svc.SearchMembers("", "active", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if activeTotal != 23 {
		t.Fatalf("active total = %d, want 23", activeTotal)
	}
	page1, _, _ := svc.SearchMembers("", "active", 1, 10)
	page2, _, _ := svc.SearchMembers("", "active", 2, 10)
	if len(page1) != 10 || len(page2) != 10 || page1[0].MemberID == page2[0].MemberID {
		t.Fatalf("pagination broken: page1=%d page2=%d", len(page1), len(page2))
	}

	revoked, revokedTotal, _ := svc.SearchMembers("", "group_revoked", 1, 10)
	if revokedTotal != 2 || revoked[0].Status != "group_revoked" {
		t.Fatalf("group revoked: total=%d items=%+v", revokedTotal, revoked)
	}
	memRevoked, memTotal, _ := svc.SearchMembers("", "member_revoked", 1, 10)
	if memTotal != 1 || memRevoked[0].ClientName != "MemberRevoked-User" {
		t.Fatalf("member revoked: total=%d items=%+v", memTotal, memRevoked)
	}
	off, offTotal, _ := svc.SearchMembers("", "user_disabled", 1, 10)
	if offTotal != 1 || off[0].ClientName != "Disabled-User" {
		t.Fatalf("user disabled: total=%d items=%+v", offTotal, off)
	}
}
