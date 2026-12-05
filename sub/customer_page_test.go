package sub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

const testCustomerPage = `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"></head><body><div id="customer-app"></div><script id="customer-boot" type="application/json">__CUSTOMER_BOOT__</script></body></html>`

func customerPageEngine() *gin.Engine {
	engine := gin.New()
	NewSubHandler(engine.Group("/sub"), CustomerAssets{Page: []byte(testCustomerPage)})
	return engine
}

func getCustomerPage(t *testing.T, engine *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	engine.ServeHTTP(rec, req)
	return rec
}

func extractCustomerBoot(t *testing.T, body string) customerGroupBoot {
	t.Helper()
	start := strings.Index(body, `<script id="customer-boot" type="application/json">`)
	if start < 0 {
		t.Fatal("customer boot script missing")
	}
	start += len(`<script id="customer-boot" type="application/json">`)
	end := strings.Index(body[start:], "</script>")
	if end < 0 {
		t.Fatal("customer boot script end missing")
	}
	var boot customerGroupBoot
	if err := json.Unmarshal([]byte(body[start:start+end]), &boot); err != nil {
		t.Fatalf("boot JSON: %v", err)
	}
	return boot
}

func TestCustomerPageBootScopesDataAndUsesShortLinks(t *testing.T) {
	f := setupCustomerView(t)
	db := database.GetDB()
	var group model.SubscriptionGroup
	if err := db.Where("sub_id = ?", "grp-a").First(&group).Error; err != nil {
		t.Fatal(err)
	}
	if err := service.SetSubscriptionGroupCustomerName(group.Id, "香港办公专线"); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.SubscriptionMember{}).Where("sub_id = ?", f.memberA1Sub).
		Update("customer_name", "办公室主线").Error; err != nil {
		t.Fatal(err)
	}

	engine := customerPageEngine()
	rec := getCustomerPage(t, engine, "/sub/view/g/"+f.groupCode)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("status=%d type=%s", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<base href="/sub/">`) {
		t.Fatal("customer page missing subscription base")
	}
	if strings.Contains(body, "#ZgotmplZ") {
		t.Fatal("customer page contains escaped template URL")
	}
	boot := extractCustomerBoot(t, body)
	if boot.Title != "香港办公专线" {
		t.Fatalf("title = %q", boot.Title)
	}
	if boot.Subtitle != "2 个客户端 · 3 条线路" {
		t.Fatalf("subtitle = %q", boot.Subtitle)
	}
	if len(boot.Members) != 2 {
		t.Fatalf("members = %d", len(boot.Members))
	}
	if len(boot.MemberBaseURL) == 0 || !strings.HasPrefix(boot.MemberBaseURL, "/sub/view/g/") {
		t.Fatalf("member endpoint = %q", boot.MemberBaseURL)
	}
	if !strings.Contains(boot.GroupSubURL, "/sub/g/"+group.ShortCode) || strings.Contains(boot.GroupSubURL, "token=") {
		t.Fatalf("group sub URL = %q", boot.GroupSubURL)
	}
	if !strings.HasPrefix(boot.GroupQR, "data:image/png;base64,") {
		t.Fatal("group QR is not a local PNG data URI")
	}
	for _, member := range boot.Members {
		if strings.Contains(member.SubURL, f.groupToken) || strings.Contains(member.SubURL, "token=") {
			t.Fatalf("member boot link leaked a token: %s", member.SubURL)
		}
	}
	if boot.Members[0].CustomerName != "办公室主线" || boot.Members[0].LineCount != 2 {
		t.Fatalf("A-01 boot row = %+v", boot.Members[0])
	}
	if boot.Members[1].LineCount != 1 {
		t.Fatalf("A-02 line count = %d", boot.Members[1].LineCount)
	}
	for _, banned := range []string{"已用", "总配额", "upload=", "download=", "total="} {
		if strings.Contains(body, banned) {
			t.Fatalf("customer boot leaked traffic marker %q", banned)
		}
	}
}

func TestCustomerMemberDataIsScopedAndLazy(t *testing.T) {
	f := setupCustomerView(t)
	db := database.GetDB()
	var memberA1 model.SubscriptionMember
	if err := db.Where("sub_id = ?", f.memberA1Sub).First(&memberA1).Error; err != nil {
		t.Fatal(err)
	}
	engine := customerPageEngine()
	path := "/sub/view/g/" + f.groupCode + "/member/" + jsonUint(memberA1.Id)
	rec := getCustomerPage(t, engine, path)
	if rec.Code != 200 {
		t.Fatalf("member data status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("member data is cacheable")
	}
	var detail customerMemberDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ClientName != "A-01" || detail.LineCount != 2 || len(detail.Lines) != 2 {
		t.Fatalf("detail = %+v", detail)
	}
	if !strings.HasPrefix(detail.SubURL, "/") && !strings.Contains(detail.SubURL, "/sub/c/") {
		t.Fatalf("personal sub URL = %q", detail.SubURL)
	}
	if !strings.HasPrefix(detail.SubQR, "data:image/png;base64,") {
		t.Fatal("personal QR missing")
	}
	for _, line := range detail.Lines {
		if line.URL == "" || line.QRCode == "" || line.Host == "" || line.Port == 0 {
			t.Fatalf("incomplete line = %+v", line)
		}
	}
	if strings.Contains(rec.Body.String(), "A-02") || strings.Contains(rec.Body.String(), "B-01") {
		t.Fatal("member data leaked a sibling")
	}

	// A member from another group cannot be fetched through this group code.
	var other model.SubscriptionMember
	if err := db.Where("group_id = ?", 2).First(&other).Error; err != nil {
		t.Fatal(err)
	}
	bad := getCustomerPage(t, engine, "/sub/view/g/"+f.groupCode+"/member/"+jsonUint(other.Id))
	if bad.Code != 404 {
		t.Fatalf("cross-group member data status=%d", bad.Code)
	}

	// A later 404 for a different member must not erase the previous data in
	// the server response contract; the client resets it by request sequence.
}

func jsonUint(value uint) string {
	b, _ := json.Marshal(value)
	return string(b)
}

func TestPersonalPageUsesSafeImportSchemes(t *testing.T) {
	f := setupCustomerView(t)
	body := f.get("/sub/view/c/" + f.memberA1Code).Body.String()
	if strings.Contains(body, "#ZgotmplZ") {
		t.Fatal("personal page rendered #ZgotmplZ for an app import link")
	}
	for _, scheme := range []string{"sing-box://", "stash://"} {
		if !strings.Contains(body, scheme) {
			t.Fatalf("personal page missing supported %s import link", scheme)
		}
	}
	if !regexp.MustCompile(`href="(sing-box|stash)://`).MatchString(body) {
		t.Fatal("import href was not rendered as an app scheme")
	}
}
