package sub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

type customerViewFixture struct {
	router       *gin.Engine
	groupToken   string
	memberA1     string
	memberA2     string
	memberB1     string
	groupSubID   string
	memberA1Sub  string
	memberA2Sub  string
	groupCode    string
	memberA1Code string
	memberA2Code string
}

func setupCustomerView(t *testing.T) *customerViewFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if err := database.InitDB(filepath.Join(t.TempDir(), "view.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				sqlDB.Close()
			}
		}
	})
	db := database.GetDB()

	mkTls := func(name, server, client string) *model.Tls {
		row := &model.Tls{Name: name, Server: json.RawMessage(server), Client: json.RawMessage(client)}
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	realityTls := mkTls("view-reality",
		`{"enabled":true,"server_name":"1.2.3.4","reality":{"enabled":true,"public_key":"pubkey","short_id":["abcd"]}}`,
		`{"enabled":true,"server_name":"1.2.3.4","reality":{"enabled":true,"public_key":"pubkey","short_id":"abcd"}}`)
	wsTls := mkTls("view-ws",
		`{"enabled":true,"server_name":"vmess.example.com"}`,
		`{"enabled":true,"server_name":"vmess.example.com"}`)

	mkInbound := func(inbound *model.Inbound) *model.Inbound {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		return inbound
	}
	in1 := mkInbound(&model.Inbound{
		Type: "vless", Tag: "in-1", Enable: true, TlsId: realityTls.Id,
		Addrs:   json.RawMessage(`[{"server":"1.2.3.4","server_port":443,"remark":"A-01-in-1"}]`),
		OutJson: json.RawMessage(`{"server":"1.2.3.4"}`), Options: json.RawMessage(`{"listen_port":443}`),
	})
	in2 := mkInbound(&model.Inbound{
		Type: "vmess", Tag: "in-2", Enable: true, TlsId: wsTls.Id,
		Addrs:   json.RawMessage(`[{"server":"vmess.example.com","server_port":8443,"remark":"A-01-in-2"}]`),
		OutJson: json.RawMessage(`{"server":"vmess.example.com"}`),
		Options: json.RawMessage(`{"listen_port":8443,"transport":{"type":"ws","path":"/ws","headers":{"Host":"vmess.example.com"}}}`),
	})
	in3 := mkInbound(&model.Inbound{
		Type: "trojan", Tag: "in-3", Enable: true,
		Addrs:   json.RawMessage(`[{"server":"5.6.7.8","server_port":443,"remark":"A-02"}]`),
		OutJson: json.RawMessage(`{"server":"5.6.7.8"}`), Options: json.RawMessage(`{"listen_port":443}`),
	})
	in4 := mkInbound(&model.Inbound{
		Type: "shadowsocks", Tag: "in-4", Enable: true,
		Addrs:   json.RawMessage(`[{"server":"9.9.9.9","server_port":8388,"remark":"B-01"}]`),
		OutJson: json.RawMessage(`{"server":"9.9.9.9"}`), Options: json.RawMessage(`{"listen_port":8388,"method":"aes-256-gcm"}`),
	})

	mkClient := func(name, config string, inbounds ...*model.Inbound) *model.Client {
		ids := make([]uint, 0, len(inbounds))
		for _, inbound := range inbounds {
			ids = append(ids, inbound.Id)
		}
		inboundsJSON, _ := json.Marshal(ids)
		c := &model.Client{
			Name: name, Enable: true, Expiry: 1_900_000_000, Volume: 50 * 1024 * 1024 * 1024,
			Up: 1 << 30, Down: 2 << 30, OnlineAt: 1_800_000_000,
			Config: json.RawMessage(config), Inbounds: inboundsJSON, Links: json.RawMessage(`[]`),
		}
		if err := db.Create(c).Error; err != nil {
			t.Fatal(err)
		}
		for pos, inbound := range inbounds {
			if err := db.Create(&model.ClientInbound{ClientId: c.Id, InboundId: inbound.Id, Position: pos}).Error; err != nil {
				t.Fatal(err)
			}
		}
		return c
	}
	a1 := mkClient("A-01", `{"vless":{"uuid":"11111111-1111-1111-1111-111111111111"},"vmess":{"uuid":"22222222-2222-2222-2222-222222222222"}}`, in1, in2)
	a2 := mkClient("A-02", `{"trojan":{"password":"pass"}}`, in3)
	b1 := mkClient("B-01", `{"shadowsocks":{"password":"pass"}}`, in4)

	mkGroup := func(subID, name string, clients ...*model.Client) (*model.SubscriptionGroup, []*model.SubscriptionMember) {
		group := &model.SubscriptionGroup{SubID: subID, Name: name}
		if err := db.Create(group).Error; err != nil {
			t.Fatal(err)
		}
		members := make([]*model.SubscriptionMember, 0, len(clients))
		for i, client := range clients {
			member := &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: fmt.Sprintf("mem-%s-%d", subID, i+1)}
			if err := db.Create(member).Error; err != nil {
				t.Fatal(err)
			}
			members = append(members, member)
		}
		return group, members
	}
	groupA, membersA := mkGroup("grp-a", "Customer A", a1, a2)
	_, membersB := mkGroup("grp-b", "Customer B", b1)

	groupToken, err := service.RotateGroupSubscriptionToken(groupA.Id)
	if err != nil {
		t.Fatal(err)
	}
	memberToken := func(id uint) string {
		token, err := service.RotateMemberSubscriptionToken(id)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	f := &customerViewFixture{
		groupToken: groupToken,
		memberA1:   memberToken(membersA[0].Id),
		memberA2:   memberToken(membersA[1].Id),
		memberB1:   memberToken(membersB[0].Id),
		groupSubID: "grp-a", memberA1Sub: membersA[0].SubID, memberA2Sub: membersA[1].SubID,
	}
	if err := db.First(&groupA, groupA.Id).Error; err != nil {
		t.Fatal(err)
	}
	for i := range membersA {
		if err := db.First(membersA[i], membersA[i].Id).Error; err != nil {
			t.Fatal(err)
		}
	}
	f.groupCode = groupA.ShortCode
	f.memberA1Code = membersA[0].ShortCode
	f.memberA2Code = membersA[1].ShortCode
	f.router = gin.New()
	NewSubHandler(f.router.Group("/sub"))
	return f
}

func (f *customerViewFixture) get(path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	f.router.ServeHTTP(recorder, request)
	return recorder
}

func TestCustomerGroupViewScopesToItsGroup(t *testing.T) {
	f := setupCustomerView(t)
	recorder := f.get("/sub/view/g/" + f.groupCode)
	if recorder.Code != 200 || !strings.Contains(recorder.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("status=%d type=%s", recorder.Code, recorder.Header().Get("Content-Type"))
	}
	body := recorder.Body.String()
	for _, want := range []string{"Customer A", "A-01", "A-02", "2 个客户端 · 3 条线路", "/sub/g/" + f.groupCode, "/sub/view/c/" + f.memberA1Code, "/sub/c/" + f.memberA2Code, "data:image/png;base64,", "到期", "上次在线", "导入整组订阅", "iOS 苹果", "安卓 Android"} {
		if !strings.Contains(body, want) {
			t.Fatalf("group view missing %q", want)
		}
	}
	for _, banned := range []string{"已用", "总配额", "已上传", "已下载", "流量无限", ">无限<"} {
		if strings.Contains(body, banned) {
			t.Fatalf("group view still exposes traffic marker %q", banned)
		}
	}
	if strings.Index(body, "iOS 苹果") > strings.Index(body, "安卓 Android") {
		t.Fatal("iOS must be the first import tab")
	}
	if !strings.Contains(body, "<details class=\"card\" id=\"apps\">") {
		t.Fatal("group import section must be a collapsed details element")
	}
	if strings.Contains(body, "B-01") || strings.Contains(body, "Customer B") {
		t.Fatal("group view leaked another customer")
	}
	if recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("missing no-store/no-referrer headers")
	}
}

var dataURI = regexp.MustCompile(`data:image/png;base64,[A-Za-z0-9+/=]+`)

func withoutQR(body string) string {
	return dataURI.ReplaceAllString(body, "QR")
}

func TestCustomerClientViewIsSelfContained(t *testing.T) {
	f := setupCustomerView(t)
	recorder := f.get("/sub/view/c/" + f.memberA1Code)
	if recorder.Code != 200 {
		t.Fatalf("status=%d", recorder.Code)
	}
	body := recorder.Body.String()
	for _, want := range []string{"A-01", "个人订阅", "VLESS", "REALITY", "VMess", "WS", "TLS", "复制全部线路配置", "data:image/png;base64,", "到期时间", "上次在线", "iOS 苹果", "安卓 Android"} {
		if !strings.Contains(body, want) {
			t.Fatalf("client view missing %q", want)
		}
	}
	for _, banned := range []string{"已用", "总用量", "总配额", "已上传", "已下载", "流量无限", ">无限<"} {
		if strings.Contains(body, banned) {
			t.Fatalf("client view still exposes traffic marker %q", banned)
		}
	}
	if strings.Index(body, "iOS 苹果") > strings.Index(body, "安卓 Android") {
		t.Fatal("iOS must be the first import tab")
	}
	plain := withoutQR(body)
	if strings.Contains(plain, "/sub/view/g/") || strings.Contains(plain, "?token="+f.groupToken) {
		t.Fatal("personal page leaked the group view")
	}
	if strings.Contains(plain, "A-02") || strings.Contains(plain, "B-01") {
		t.Fatal("personal page leaked another client")
	}
	if strings.Contains(plain, f.groupToken) || strings.Contains(plain, f.memberA2) || strings.Contains(plain, f.memberB1) {
		t.Fatal("personal page leaked another token")
	}
	if strings.Count(body, "/sub/c/"+f.memberA1Code) == 0 {
		t.Fatal("personal page missing its own subscription URL")
	}
}

func TestCustomerViewRejectsWrongTokensAndRevokedMembers(t *testing.T) {
	f := setupCustomerView(t)
	db := database.GetDB()
	cases := []struct {
		name string
		path string
	}{
		{"wrong group token", "/sub/view/g/grp-a?token=wrong"},
		{"wrong member token", "/sub/view/c/" + f.memberA1Sub + "?token=wrong"},
		{"member of another group", "/sub/view/c/" + f.memberA1Sub + "?token=" + f.memberA2},
		{"wrong short code", "/sub/view/g/not-a-real-short-code"},
	}
	for _, tc := range cases {
		if recorder := f.get(tc.path); recorder.Code != 404 {
			t.Fatalf("%s: status=%d", tc.name, recorder.Code)
		}
	}

	var member model.SubscriptionMember
	if err := db.Where("sub_id = ?", f.memberA2Sub).First(&member).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.SubscriptionMember{}).Where("id = ?", member.Id).Update("revoked", true).Error; err != nil {
		t.Fatal(err)
	}
	if recorder := f.get("/sub/view/c/" + f.memberA2Code); recorder.Code != 404 {
		t.Fatalf("revoked member status=%d", recorder.Code)
	}

	var client model.Client
	if err := db.Where("name = ?", "A-02").First(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if recorder := f.get("/sub/view/c/" + f.memberA2Code); recorder.Code != 404 {
		t.Fatalf("disabled client status=%d", recorder.Code)
	}
}

func TestLegacySubscriptionRoutesStillWork(t *testing.T) {
	f := setupCustomerView(t)
	group := f.get("/sub/g/" + f.groupCode)
	if group.Code != 200 {
		t.Fatalf("capability group route status=%d", group.Code)
	}
	oldGroup := f.get("/sub/g/grp-a?token=" + f.groupToken)
	if oldGroup.Code != 200 {
		t.Fatalf("legacy group route status=%d", oldGroup.Code)
	}
	decoded, err := base64.StdEncoding.DecodeString(group.Body.String())
	if err != nil || !strings.Contains(string(decoded), "A-01") {
		t.Fatalf("legacy group payload = %q (err %v)", group.Body.String(), err)
	}
	member := f.get("/sub/c/" + f.memberA1Code)
	if member.Code != 200 || member.Body.Len() == 0 {
		t.Fatalf("capability member route status=%d body=%q", member.Code, member.Body.String())
	}
	oldMember := f.get("/sub/c/" + f.memberA1Sub + "?token=" + f.memberA1)
	if oldMember.Code != 200 || oldMember.Body.Len() == 0 {
		t.Fatalf("legacy member route status=%d body=%q", oldMember.Code, oldMember.Body.String())
	}
}

func TestCustomerViewFollowsRotationAndRevocation(t *testing.T) {
	f := setupCustomerView(t)
	db := database.GetDB()
	var group model.SubscriptionGroup
	if err := db.Where("sub_id = ?", "grp-a").First(&group).Error; err != nil {
		t.Fatal(err)
	}
	newToken, err := service.RotateGroupSubscriptionToken(group.Id)
	if err != nil {
		t.Fatal(err)
	}
	oldCode := group.ShortCode
	if recorder := f.get("/sub/view/g/" + oldCode); recorder.Code != 404 {
		t.Fatalf("old group short code still works: %d", recorder.Code)
	}
	if recorder := f.get("/sub/view/g/grp-a?token=" + f.groupToken); recorder.Code != 404 {
		t.Fatalf("old group token still works: %d", recorder.Code)
	}
	if err := db.First(&group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if len(group.ShortCode) != 22 || group.ShortCode == oldCode {
		t.Fatalf("rotated short code = %q", group.ShortCode)
	}
	if recorder := f.get("/sub/view/g/" + group.ShortCode); recorder.Code != 200 {
		t.Fatalf("rotated short code failed: %d", recorder.Code)
	}
	if recorder := f.get("/sub/view/g/grp-a?token=" + newToken); recorder.Code != 200 {
		t.Fatalf("rotated legacy token failed: %d", recorder.Code)
	}
	if err := service.SetGroupSubscriptionRevoked(group.Id, true); err != nil {
		t.Fatal(err)
	}
	if recorder := f.get("/sub/view/g/" + group.ShortCode); recorder.Code != 404 {
		t.Fatalf("revoked group still served: %d", recorder.Code)
	}
}

func TestCustomerViewEmptyGroup(t *testing.T) {
	f := setupCustomerView(t)
	db := database.GetDB()
	group := &model.SubscriptionGroup{SubID: "grp-empty", Name: "Empty"}
	if err := db.Create(group).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.RotateGroupSubscriptionToken(group.Id); err != nil {
		t.Fatal(err)
	}
	var stored model.SubscriptionGroup
	if err := db.First(&stored, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	recorder := f.get("/sub/view/g/" + stored.ShortCode)
	if recorder.Code != 200 {
		t.Fatalf("status=%d", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "暂无可用客户端") {
		t.Fatal("empty group state missing")
	}
}

func TestCustomerViewUsesPermanentAndNoOnlineLabels(t *testing.T) {
	f := setupCustomerView(t)
	db := database.GetDB()
	if err := db.Model(&model.Client{}).Where("name = ?", "A-01").
		Updates(map[string]any{"expiry": 0, "online_at": 0}).Error; err != nil {
		t.Fatal(err)
	}
	body := f.get("/sub/view/c/" + f.memberA1Code).Body.String()
	if !strings.Contains(body, "无到期") {
		t.Fatal("permanent client should show 无到期")
	}
	if !strings.Contains(body, "暂无记录") {
		t.Fatal("client without an online record should show 暂无记录")
	}
}

func TestCustomerSubscriptionsHideTrafficInGetHeadAndFormats(t *testing.T) {
	f := setupCustomerView(t)
	if err := database.GetDB().Model(&model.Setting{}).Where("key = ?", "subShowInfo").Update("value", "true").Error; err != nil {
		t.Fatal(err)
	}
	paths := []string{
		"/sub/g/" + f.groupCode,
		"/sub/c/" + f.memberA1Code,
	}
	for _, path := range paths {
		recorder := f.get(path)
		if recorder.Code != 200 {
			t.Fatalf("%s status=%d", path, recorder.Code)
		}
		userinfo := recorder.Header().Get("Subscription-Userinfo")
		for _, banned := range []string{"upload=", "download=", "total="} {
			if strings.Contains(userinfo, banned) {
				t.Fatalf("%s leaks %s in Subscription-Userinfo: %q", path, banned, userinfo)
			}
		}
		if !strings.Contains(userinfo, "expire=1900000000") {
			t.Fatalf("%s should still carry the explicit expiry: %q", path, userinfo)
		}
		decoded, err := base64.StdEncoding.DecodeString(recorder.Body.String())
		if err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		body := string(decoded)
		for _, banned := range []string{"📊", "♾", "已用", "总配额", "upload=", "download=", "total="} {
			if strings.Contains(body, banned) {
				t.Fatalf("%s leaks traffic marker %q", path, banned)
			}
		}

		// HEAD follows the same path and must not add the removed fields.
		head := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodHead, path, nil)
		f.router.ServeHTTP(head, req)
		if head.Code != 200 {
			t.Fatalf("%s HEAD status=%d", path, head.Code)
		}
		for _, banned := range []string{"upload=", "download=", "total="} {
			if strings.Contains(head.Header().Get("Subscription-Userinfo"), banned) {
				t.Fatalf("%s HEAD leaks %s", path, banned)
			}
		}
	}

	jsonBody := f.get("/sub/g/" + f.groupCode + "?format=json").Body.String()
	for _, banned := range []string{`"upload"`, `"download"`, `"total"`} {
		if strings.Contains(jsonBody, banned) {
			t.Fatalf("group JSON leaks %s", banned)
		}
	}
	clashBody := f.get("/sub/c/" + f.memberA1Code + "?format=clash").Body.String()
	for _, banned := range []string{"upload:", "download:", "total:"} {
		if strings.Contains(clashBody, banned) {
			t.Fatalf("personal Clash leaks %s", banned)
		}
	}
}

func TestSubscriptionTokensCannotWriteRelayConfig(t *testing.T) {
	f := setupCustomerView(t)
	for _, path := range []string{
		"/sub/g/grp-a?token=" + f.groupToken,
		"/sub/c/" + f.memberA1Sub + "?token=" + f.memberA1,
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("name=x"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, req)
		if recorder.Code != http.StatusNotFound && recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d, want 404/405", path, recorder.Code)
		}
	}
}
