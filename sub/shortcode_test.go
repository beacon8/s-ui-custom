package sub

import (
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func TestSubscriptionShortCodesAreStableAndRotate(t *testing.T) {
	result, _ := createSubscriptionFixture(t)
	var group model.SubscriptionGroup
	if err := database.GetDB().Where("sub_id = ?", result.GroupSubscription.SubscriptionID).First(&group).Error; err != nil {
		t.Fatal(err)
	}
	if len(group.ShortCode) != 22 {
		t.Fatalf("group short code length = %d (%q)", len(group.ShortCode), group.ShortCode)
	}
	if strings.ContainsAny(group.ShortCode, "+/=") {
		t.Fatalf("short code is not unpadded base64url: %q", group.ShortCode)
	}
	var member model.SubscriptionMember
	if err := database.GetDB().Where("client_id = ?", result.Items[0].ClientID).First(&member).Error; err != nil {
		t.Fatal(err)
	}
	if len(member.ShortCode) != 22 {
		t.Fatalf("member short code length = %d", len(member.ShortCode))
	}
	if member.ShortCode == group.ShortCode {
		t.Fatal("member and group short codes must be independent")
	}

	oldGroupCode := group.ShortCode
	oldMemberCode := member.ShortCode
	if err := service.SetSubscriptionGroupCustomerName(group.Id, "客户 A"); err != nil {
		t.Fatal(err)
	}
	if err := service.SetSubscriptionMemberCustomerName(member.Id, "办公室主线"); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&member, member.Id).Error; err != nil {
		t.Fatal(err)
	}
	if group.ShortCode != oldGroupCode || member.ShortCode != oldMemberCode {
		t.Fatal("editing public names must not rotate short codes")
	}

	if _, err := service.RotateGroupSubscriptionToken(group.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RotateMemberSubscriptionToken(member.Id); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&member, member.Id).Error; err != nil {
		t.Fatal(err)
	}
	if group.ShortCode == oldGroupCode || member.ShortCode == oldMemberCode {
		t.Fatal("rotation must replace both short codes")
	}
	if len(group.ShortCode) != 22 || len(member.ShortCode) != 22 {
		t.Fatal("rotated short codes must keep 22 characters")
	}
}

func TestEnsureSubscriptionShortCodesBackfillsLegacyRows(t *testing.T) {
	result, _ := createSubscriptionFixture(t)
	db := database.GetDB()
	if err := db.Model(&model.SubscriptionGroup{}).Where("sub_id = ?", result.GroupSubscription.SubscriptionID).Update("short_code", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.SubscriptionMember{}).Where("client_id = ?", result.Items[0].ClientID).Update("short_code", "").Error; err != nil {
		t.Fatal(err)
	}
	if err := service.EnsureSubscriptionShortCodes(); err != nil {
		t.Fatal(err)
	}
	var group model.SubscriptionGroup
	if err := db.Where("sub_id = ?", result.GroupSubscription.SubscriptionID).First(&group).Error; err != nil {
		t.Fatal(err)
	}
	var member model.SubscriptionMember
	if err := db.Where("client_id = ?", result.Items[0].ClientID).First(&member).Error; err != nil {
		t.Fatal(err)
	}
	if len(group.ShortCode) != 22 || len(member.ShortCode) != 22 {
		t.Fatalf("backfill lengths = %d/%d", len(group.ShortCode), len(member.ShortCode))
	}
	// Running again must not rotate an already-backfilled code.
	if err := service.EnsureSubscriptionShortCodes(); err != nil {
		t.Fatal(err)
	}
	var again model.SubscriptionGroup
	if err := db.First(&again, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if again.ShortCode != group.ShortCode {
		t.Fatal("idempotent backfill changed an existing code")
	}
}

func TestSubscriptionAccessLogRedactsCapabilities(t *testing.T) {
	cases := map[string]string{
		"/sub/g/abcdefghijklmnopqrstuv":                "/sub/g/[redacted]",
		"/sub/c/abcdefghijklmnopqrstuv":                "/sub/c/[redacted]",
		"/sub/view/g/abcdefghijklmnopqrstuv":           "/sub/view/g/[redacted]",
		"/sub/view/c/abcdefghijklmnopqrstuv":           "/sub/view/c/[redacted]",
		"/sub/view/g/abcdefghijklmnopqrstuv/member/12": "/sub/view/g/[redacted]/member/12",
		"/sub/assets/app.js":                           "/sub/assets/app.js",
	}
	for input, want := range cases {
		if got := redactSubscriptionPath(input); got != want {
			t.Errorf("redact(%q) = %q, want %q", input, got, want)
		}
	}
}
