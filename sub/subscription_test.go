package sub

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func subscriptionTestDB(t *testing.T) *model.Inbound {
	t.Helper()
	if err := database.InitDB(filepath.Join(t.TempDir(), "test.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				sqlDB.Close()
			}
		}
	})
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	inbound := &model.Inbound{
		Type: "mixed", Tag: "sub-in", Enable: true,
		Options: json.RawMessage(`{"listen":"127.0.0.1","listen_port":23080}`),
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	return inbound
}

func createSubscriptionFixture(t *testing.T) (*service.ImportResult, *model.Inbound) {
	t.Helper()
	inbound := subscriptionTestDB(t)
	start, width := 1, 3
	enable := true
	req := &service.ImportRequest{
		Prefix: "SUB", StartID: &start, IDWidth: &width, InboundIDs: []uint{inbound.Id},
		ClientDefaults: &service.ImportClientDefault{Enable: &enable},
		Nodes: []service.ImportNodeInput{
			{Raw: strPtr("192.0.2.10:1080:u:p")},
			{Raw: strPtr("192.0.2.11:1080:u:p")},
		},
	}
	result, err := (&service.ImportService{}).Import(req, "admin", "sub-key", "127.0.0.1")
	if err != nil {
		t.Fatalf("import: %+v", err)
	}
	return result, inbound
}

func strPtr(s string) *string { return &s }

func getSub(t *testing.T, srv *httptest.Server, path string) (int, string, http.Header) {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), resp.Header
}

func TestGroupAndPersonalSubscriptionLinks(t *testing.T) {
	result, _ := createSubscriptionFixture(t)
	engine, err := NewServer().initRouter()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(engine)
	defer srv.Close()

	if result.GroupSubscription.SubscriptionID == "" || len(result.Items) != 2 {
		t.Fatalf("missing subscription ids: %+v", result)
	}
	groupPath := linkPath(t, result.GroupSubscription.Link)
	personal := result.Items[0]
	personalPath := linkPath(t, personal.SubscriptionLink)
	if !strings.HasPrefix(groupPath, "/sub/g/") || !strings.HasPrefix(personalPath, "/sub/c/") {
		t.Fatalf("unexpected capability paths: %q %q", groupPath, personalPath)
	}
	if strings.Contains(groupPath, "token=") || strings.Contains(personalPath, "token=") {
		t.Fatal("new capability links must not carry the old token")
	}
	if len(strings.TrimPrefix(groupPath, "/sub/g/")) != 22 {
		t.Fatalf("group short code length = %d", len(strings.TrimPrefix(groupPath, "/sub/g/")))
	}

	var stored model.SubscriptionGroup
	if err := database.GetDB().Where("sub_id = ?", result.GroupSubscription.SubscriptionID).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	groupToken, err := service.DecryptSubscriptionToken(stored.TokenEnc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored.TokenEnc, groupToken) {
		t.Error("group token is stored in the clear")
	}
	if len(stored.ShortCode) != 22 {
		t.Fatalf("group short code = %q", stored.ShortCode)
	}

	status, body, headers := getSub(t, srv, groupPath)
	if status != 200 {
		t.Fatalf("group status = %d", status)
	}
	decoded, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(decoded)), "\n"); len(lines) != 4 {
		t.Errorf("group lines = %d, want 4; decoded=%q", len(lines), decoded)
	}
	if headers.Get("Profile-Title") == "" {
		t.Error("group response has no title")
	}
	for _, format := range []string{"json", "clash"} {
		formatPath := groupPath + "?format=" + format
		status, body, _ := getSub(t, srv, formatPath)
		if status != 200 {
			t.Errorf("group %s = %d", format, status)
			continue
		}
		if format == "json" && !strings.Contains(body, `"outbounds"`) {
			t.Errorf("json group has no outbounds")
		}
		if format == "clash" && !strings.Contains(body, "proxies:") {
			t.Errorf("clash group has no proxies")
		}
	}

	// Personal link returns one client only.
	pstatus, pbody, _ := getSub(t, srv, personalPath)
	if pstatus != 200 {
		t.Fatalf("personal status = %d", pstatus)
	}
	pdecoded, _ := base64.StdEncoding.DecodeString(pbody)
	if lines := strings.Split(strings.TrimSpace(string(pdecoded)), "\n"); len(lines) != 2 {
		t.Errorf("personal lines = %d, want 2\n%s", len(lines), pdecoded)
	}
	if strings.Contains(string(pdecoded), result.Items[1].ClientName) {
		t.Error("personal response leaked the other member")
	}

	// The previous /<subid>?token= links keep working.
	oldGroupPath := "/sub/g/" + stored.SubID + "?token=" + groupToken
	if status, _, _ := getSub(t, srv, oldGroupPath); status != 200 {
		t.Errorf("legacy group link = %d, want 200", status)
	}
	var memberA model.SubscriptionMember
	if err := database.GetDB().Where("client_id = ?", personal.ClientID).First(&memberA).Error; err != nil {
		t.Fatal(err)
	}
	personalToken, err := service.DecryptSubscriptionToken(memberA.TokenEnc)
	if err != nil {
		t.Fatal(err)
	}
	oldPersonalPath := "/sub/c/" + memberA.SubID + "?token=" + personalToken
	if status, _, _ := getSub(t, srv, oldPersonalPath); status != 200 {
		t.Errorf("legacy personal link = %d, want 200", status)
	}

	// A bare sub id is not a capability, and tokens do not cross scopes.
	for _, path := range []string{
		"/sub/g/" + stored.SubID,
		"/sub/g/" + stored.SubID + "?token=wrong",
		"/sub/c/" + memberA.SubID + "?token=" + groupToken,
		"/sub/c/" + stored.SubID + "?token=" + personalToken,
	} {
		if status, _, _ := getSub(t, srv, path); status != 404 {
			t.Errorf("%s = %d, want 404", path, status)
		}
	}

	// The old /<name> path is refused once a member row exists, including HEAD.
	if status, _, _ := getSub(t, srv, "/sub/"+result.Items[0].ClientName); status != 400 {
		t.Errorf("legacy path = %d, want 400", status)
	}
	resp, err := http.Head(srv.URL + "/sub/" + result.Items[0].ClientName)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("legacy HEAD = %d, want 400", resp.StatusCode)
	}

	// Disable the second member: group drops it, its personal link stops.
	var memberB model.SubscriptionMember
	if err := database.GetDB().Where("client_id = ?", result.Items[1].ClientID).First(&memberB).Error; err != nil {
		t.Fatal(err)
	}
	secondPath := "/sub/c/" + memberB.ShortCode
	database.GetDB().Model(&model.Client{}).Where("id = ?", result.Items[1].ClientID).Update("enable", false)
	status, body, _ = getSub(t, srv, groupPath)
	if status != 200 {
		t.Fatal(status)
	}
	decoded, _ = base64.StdEncoding.DecodeString(body)
	if lines := strings.Split(strings.TrimSpace(string(decoded)), "\n"); len(lines) != 2 {
		t.Errorf("after disable group lines = %d, want 2", len(lines))
	}
	if status, _, _ := getSub(t, srv, secondPath); status != 404 {
		t.Errorf("disabled personal = %d, want 404", status)
	}

	// Rotating the first member invalidates both its short code and old token.
	oldMemberCode := memberA.ShortCode
	oldMemberToken := personalToken
	if _, err := service.RotateMemberSubscriptionToken(memberA.Id); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&memberA, memberA.Id).Error; err != nil {
		t.Fatal(err)
	}
	if memberA.ShortCode == oldMemberCode {
		t.Fatal("member short code did not rotate")
	}
	if status, _, _ := getSub(t, srv, "/sub/c/"+oldMemberCode); status != 404 {
		t.Errorf("rotated personal old short code = %d, want 404", status)
	}
	if status, _, _ := getSub(t, srv, "/sub/c/"+memberA.SubID+"?token="+oldMemberToken); status != 404 {
		t.Errorf("rotated personal old token = %d, want 404", status)
	}
	currentMemberLink, _ := service.MemberSubscriptionLink("http://127.0.0.1/sub/", &memberA)
	if status, _, _ := getSub(t, srv, linkPath(t, currentMemberLink)); status != 200 {
		t.Errorf("personal after rotation = %d, want 200", status)
	}
	if status, _, _ := getSub(t, srv, groupPath); status != 200 {
		t.Errorf("group after member rotation = %d", status)
	}

	// Rotating the group invalidates its old short code and old token, but
	// leaves the personal capability alone.
	oldGroupCode := stored.ShortCode
	newToken, err := service.RotateGroupSubscriptionToken(stored.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&stored, stored.Id).Error; err != nil {
		t.Fatal(err)
	}
	if status, _, _ := getSub(t, srv, "/sub/g/"+oldGroupCode); status != 404 {
		t.Errorf("old group short code = %d, want 404", status)
	}
	if status, _, _ := getSub(t, srv, "/sub/g/"+stored.SubID+"?token="+groupToken); status != 404 {
		t.Errorf("old group token = %d, want 404", status)
	}
	if status, _, _ := getSub(t, srv, "/sub/g/"+stored.ShortCode); status != 200 {
		t.Errorf("new group short code = %d, want 200", status)
	}
	newGroupLink, _ := service.GroupSubscriptionLink("http://127.0.0.1/sub/", &stored)
	if status, _, _ := getSub(t, srv, linkPath(t, newGroupLink)); status != 200 {
		t.Errorf("new group link = %d, want 200", status)
	}
	_ = newToken

	// Revoking the group leaves the personal link usable.
	if err := service.SetGroupSubscriptionRevoked(stored.Id, true); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := getSub(t, srv, "/sub/g/"+stored.ShortCode); status != 404 {
		t.Errorf("revoked group = %d, want 404", status)
	}
	if status, _, _ := getSub(t, srv, linkPath(t, currentMemberLink)); status != 200 {
		t.Errorf("revoked group must not revoke personal link: status %d", status)
	}
}

func linkPath(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil || u.Path == "" {
		t.Fatalf("invalid link %q: %v", link, err)
	}
	return u.RequestURI()
}

func queryToken(t *testing.T, link string) string {
	t.Helper()
	if i := strings.Index(link, "token="); i >= 0 {
		return link[i+len("token="):]
	}
	t.Fatalf("no token in %q", link)
	return ""
}
