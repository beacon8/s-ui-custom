package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/service"
	subpkg "github.com/alireza0/s-ui/sub"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var fenceSubFixtureSeq uint64

type fenceSubFixture struct {
	tag         string
	group       *model.SubscriptionGroup
	groupToken  string
	groupCode   string
	member      *model.SubscriptionMember
	memberToken string
	memberCode  string
	legacyName  string
}

type fenceSubRoute struct {
	name   string
	method string
	path   string
}

type fenceSubResponse struct {
	status int
	header http.Header
	body   string
	err    error
}

func fenceSubServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db := database.GetDB(); db != nil {
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	var admin model.User
	if err := database.GetDB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	token := "fence-sub-api-token-32chars-0001"
	if err := database.GetDB().Create(&model.Tokens{Token: token, Desc: "fence-sub-test", UserId: admin.Id}).Error; err != nil {
		t.Fatal(err)
	}
	engine := gin.New()
	store := cookie.NewStore([]byte("fence-sub-test-secret"))
	store.Options(BaseSessionOptions(0))
	engine.Use(sessions.Sessions("s-ui", store))
	apiv2 := NewAPIv2Handler(engine.Group("/apiv2"))
	NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiv2)
	subpkg.NewSubHandler(engine.Group("/sub"))
	apiv2.ReloadTokens()
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return srv, token
}

func fenceSeedSubFixture(t *testing.T, marker string) *fenceSubFixture {
	t.Helper()
	db := database.GetDB()
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatal(err)
	}
	seq := atomic.AddUint64(&fenceSubFixtureSeq, 1)
	tag := fmt.Sprintf("fence-%s-%d", marker, seq)
	inbound := &model.Inbound{
		Type: "vless", Tag: "fence-in-" + tag, Enable: true,
		Addrs:   json.RawMessage(`[{"server":"edge.example","server_port":443,"remark":"edge"}]`),
		OutJson: json.RawMessage(`{"type":"vless","tag":"fence-out","server":"edge.example","server_port":443}`),
		Options: json.RawMessage(`{"listen_port":443}`),
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := &model.Client{
		Name: "fence-client-" + tag, Enable: true, Remark: "remark-" + tag, Expiry: 1_900_000_000,
		Config:   json.RawMessage(fmt.Sprintf(`{"vless":{"uuid":"11111111-1111-4111-8111-%012d","name":"c"}}`, seq)),
		Inbounds: json.RawMessage(`[]`),
		Links:    json.RawMessage(fmt.Sprintf(`[{"type":"external","remark":"ext-%s","uri":"socks://203.0.113.9:1080#%s"}]`, tag, tag)),
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
		t.Fatal(err)
	}
	group := &model.SubscriptionGroup{SubID: "grp-" + tag, Name: "Group-" + tag, BatchId: ""}
	if err := db.Create(group).Error; err != nil {
		t.Fatal(err)
	}
	member := &model.SubscriptionMember{GroupId: group.Id, ClientId: client.Id, SubID: "mem-" + tag, CustomerName: "cust-" + tag}
	if err := db.Create(member).Error; err != nil {
		t.Fatal(err)
	}
	legacy := &model.Client{
		Name: "fence-legacy-" + tag, Enable: true, Remark: "legacy-" + tag, Expiry: 1_900_000_000,
		Config:   json.RawMessage(fmt.Sprintf(`{"vless":{"uuid":"22222222-2222-4222-8222-%012d","name":"c"}}`, seq)),
		Inbounds: json.RawMessage(`[]`),
		Links:    json.RawMessage(fmt.Sprintf(`[{"type":"external","remark":"legacy-%s","uri":"socks://203.0.113.10:1080#legacy-%s"}]`, tag, tag)),
	}
	if err := db.Create(legacy).Error; err != nil {
		t.Fatal(err)
	}
	groupToken, err := service.RotateGroupSubscriptionToken(group.Id)
	if err != nil {
		t.Fatal(err)
	}
	memberToken, err := service.RotateMemberSubscriptionToken(member.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.First(group, group.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(member, member.Id).Error; err != nil {
		t.Fatal(err)
	}
	return &fenceSubFixture{
		tag: tag, group: group, groupToken: groupToken, groupCode: group.ShortCode,
		member: member, memberToken: memberToken, memberCode: member.ShortCode,
		legacyName: legacy.Name,
	}
}

func fenceSubRoutes(f *fenceSubFixture) []fenceSubRoute {
	return []fenceSubRoute{
		{name: "legacy-get", method: http.MethodGet, path: "/sub/" + f.legacyName},
		{name: "legacy-head", method: http.MethodHead, path: "/sub/" + f.legacyName},
		{name: "group-short", method: http.MethodGet, path: "/sub/g/" + f.groupCode},
		{name: "group-token", method: http.MethodGet, path: "/sub/g/" + f.group.SubID + "?token=" + f.groupToken},
		{name: "group-head", method: http.MethodHead, path: "/sub/g/" + f.groupCode},
		{name: "member-short", method: http.MethodGet, path: "/sub/c/" + f.memberCode},
		{name: "member-token", method: http.MethodGet, path: "/sub/c/" + f.member.SubID + "?token=" + f.memberToken},
		{name: "member-head", method: http.MethodHead, path: "/sub/c/" + f.memberCode},
		{name: "group-view", method: http.MethodGet, path: "/sub/view/g/" + f.groupCode},
		{name: "member-view", method: http.MethodGet, path: "/sub/view/g/" + f.groupCode + "/member/" + fmt.Sprint(f.member.Id)},
		{name: "client-view", method: http.MethodGet, path: "/sub/view/c/" + f.memberCode},
	}
}

func fenceSubDo(srv *httptest.Server, method, path string) fenceSubResponse {
	client := &http.Client{Transport: srv.Client().Transport, Timeout: 5 * time.Second}
	req, err := http.NewRequest(method, srv.URL+path, nil)
	if err != nil {
		return fenceSubResponse{err: err}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fenceSubResponse{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return fenceSubResponse{status: resp.StatusCode, header: resp.Header.Clone(), body: string(raw), err: err}
}

func fenceSubMust(t *testing.T, srv *httptest.Server, method, path string) fenceSubResponse {
	t.Helper()
	res := fenceSubDo(srv, method, path)
	if res.err != nil {
		t.Fatalf("%s %s: %v", method, path, res.err)
	}
	return res
}

func fenceSubDecodedBody(body string) string {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
	if err != nil {
		return body
	}
	return body + "\n" + string(decoded)
}

func fenceSubMultipartDo(srv *httptest.Server, a fenceAuth, path, field, filename string, data []byte) fenceResult {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(field, filename)
	if err != nil {
		return fenceResult{err: err}
	}
	if _, err := part.Write(data); err != nil {
		return fenceResult{err: err}
	}
	if err := writer.Close(); err != nil {
		return fenceResult{err: err}
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+a.base+path, &body)
	if err != nil {
		return fenceResult{err: err}
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if a.token != "" {
		req.Header.Set("Token", a.token)
	}
	if a.panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Origin", srv.URL)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return fenceResult{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return fenceResult{status: resp.StatusCode, msg: msg, raw: raw, err: err}
}

func fenceSubAssertRejected(t *testing.T, res fenceSubResponse, route fenceSubRoute, leakValues ...string) string {
	t.Helper()
	if res.status != http.StatusServiceUnavailable {
		t.Fatalf("%s: status=%d body=%q, want 503", route.name, res.status, res.body)
	}
	if got := res.header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("%s: Cache-Control=%q, want no-store", route.name, got)
	}
	if got := res.header.Get("Pragma"); got != "no-cache" {
		t.Fatalf("%s: Pragma=%q, want no-cache", route.name, got)
	}
	if got := res.header.Get("Subscription-Userinfo"); got != "" {
		t.Fatalf("%s: leaked subscription header %q", route.name, got)
	}
	if route.method == http.MethodGet {
		if strings.TrimSpace(res.body) == "" {
			t.Fatalf("%s: rejected response body is empty", route.name)
		}
		for _, leak := range append([]string{"manual verification", "another database operation", "subscription"}, leakValues...) {
			if leak != "" && strings.Contains(res.body, leak) {
				t.Fatalf("%s: rejected body leaked %q: %q", route.name, leak, res.body)
			}
		}
	}
	return res.body
}

func fenceSubAssertActive(t *testing.T, srv *httptest.Server, f *fenceSubFixture) {
	t.Helper()
	for _, route := range fenceSubRoutes(f) {
		res := fenceSubMust(t, srv, route.method, route.path)
		if res.status != http.StatusOK {
			t.Fatalf("%s active request status=%d body=%q", route.name, res.status, res.body)
		}
		if route.method == http.MethodGet && !strings.Contains(fenceSubDecodedBody(res.body), f.tag) {
			t.Fatalf("%s active response missing fixture marker %q", route.name, f.tag)
		}
	}
}

func fenceSubAssertOldCredentialRejectedAfterSwitch(t *testing.T, srv *httptest.Server, f *fenceSubFixture) {
	t.Helper()
	for _, route := range fenceSubRoutes(f) {
		res := fenceSubMust(t, srv, route.method, route.path)
		if res.status == http.StatusOK || res.status == http.StatusServiceUnavailable {
			t.Fatalf("%s old credential after switch status=%d body=%q", route.name, res.status, res.body)
		}
		if strings.Contains(fenceSubDecodedBody(res.body), f.tag) || strings.Contains(res.body, f.legacyName) {
			t.Fatalf("%s leaked old cached subscription data after switch", route.name)
		}
	}
}

func TestRestoreFenceSubscriptionRoutesRejectDuringSwitchAndReauthAfterSuccess(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token := fenceSubServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		db := database.GetDB()

		restored := fenceSeedSubFixture(t, "restored")
		backup := buildCurrentBackupForConfirmTest(t)
		old := fenceSeedSubFixture(t, "old")
		fenceSubAssertActive(t, srv, restored)
		fenceSubAssertActive(t, srv, old)
		preview := fencePreview(t, srv, cookie, "fence-subs.suibak", backup)

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var once sync.Once
		afterRestorePreviewRevalidate = func(string) {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		t.Cleanup(func() { afterRestorePreviewRevalidate = nil })

		restoreCh := make(chan fenceResult, 1)
		go func() {
			body, _ := json.Marshal(map[string]string{"uploadId": preview.uploadID})
			restoreCh <- fenceDoAuth(cookie, srv, http.MethodPost, "/restoreConfirm", "", string(body))
		}()
		fenceWaitSignal(t, entered, "restore exclusive section")

		var queries int64
		cbName := "fence_sub_during_switch_query"
		if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
			atomic.AddInt64(&queries, 1)
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })

		var rejectedBody string
		for _, f := range []*fenceSubFixture{restored, old} {
			for _, route := range fenceSubRoutes(f) {
				res := fenceSubMust(t, srv, route.method, route.path)
				body := fenceSubAssertRejected(t, res, route, f.tag, f.groupToken, f.memberToken, f.legacyName, f.member.SubID)
				if route.method == http.MethodGet {
					if rejectedBody == "" {
						rejectedBody = body
					} else if body != rejectedBody {
						t.Fatalf("%s rejected body differs between switch states/credentials: %q vs %q", route.name, body, rejectedBody)
					}
				}
			}
		}
		if got := atomic.LoadInt64(&queries); got != 0 {
			t.Fatalf("subscription requests during switch queried database %d times", got)
		}
		_ = db.Callback().Query().Remove(cbName)
		releaseFn()
		res := fenceWaitResult(t, restoreCh, "restore confirm")
		if res.status != http.StatusOK || !res.msg.Success {
			t.Fatalf("restore confirm failed: status=%d body=%s", res.status, res.raw)
		}

		// After a normal successful switch, the first request from either side
		// must re-authenticate against the restored database. Old warm-cache
		// credentials from the replaced database must fail without serving data.
		dbNow := database.GetDB()
		var reauthQueries int64
		cbAfter := "fence_sub_after_switch_query"
		if err := dbNow.Callback().Query().Before("gorm:query").Register(cbAfter, func(tx *gorm.DB) {
			atomic.AddInt64(&reauthQueries, 1)
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = dbNow.Callback().Query().Remove(cbAfter) })
		fenceSubAssertOldCredentialRejectedAfterSwitch(t, srv, old)
		if atomic.LoadInt64(&reauthQueries) == 0 {
			t.Fatal("old subscription credentials after switch did not re-authenticate against database")
		}
		beforeActive := atomic.LoadInt64(&reauthQueries)
		fenceSubAssertActive(t, srv, restored)
		if atomic.LoadInt64(&reauthQueries) == beforeActive {
			t.Fatal("first restored subscription request after switch did not re-authenticate against database")
		}
		_ = dbNow.Callback().Query().Remove(cbAfter)
	})
}

func TestRestoreFenceInFlightSubscriptionBlocksSwitchAndKeepsPreview(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token := fenceSubServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)
		db := database.GetDB()

		fixture := fenceSeedSubFixture(t, "inflight")
		preview := fencePreview(t, srv, cookie, "inflight-subs.suibak", buildCurrentBackupForConfirmTest(t))

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var once sync.Once
		cbName := "fence_sub_inflight_gate"
		if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement.Table == "subscription_groups" {
				once.Do(func() {
					close(entered)
					<-release
				})
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })

		groupPath := "/sub/g/" + fixture.groupCode
		subCh := make(chan fenceSubResponse, 1)
		go func() { subCh <- fenceSubDo(srv, http.MethodGet, groupPath) }()
		fenceWaitSignal(t, entered, "subscription group query in flight")

		// A second ordinary subscription request still runs in parallel.
		concurrent := fenceSubMust(t, srv, http.MethodGet, "/sub/c/"+fixture.memberCode)
		if concurrent.status != http.StatusOK {
			t.Fatalf("concurrent subscription request status=%d body=%q", concurrent.status, concurrent.body)
		}
		// Switch must fail non-blocking busy and leave the pending preview.
		status, msg, raw := fenceConfirm(t, srv, cookie, preview.uploadID)
		fenceAssertBusy(t, status, msg, raw)
		if fencePendingCount() != 1 {
			t.Fatalf("busy restore consumed pending preview: count=%d", fencePendingCount())
		}
		if _, err := fileExists(preview.path); err != nil {
			t.Fatalf("busy restore removed preview file: %v", err)
		}

		releaseFn()
		select {
		case res := <-subCh:
			if res.err != nil || res.status != http.StatusOK {
				t.Fatalf("in-flight subscription failed: status=%d err=%v body=%q", res.status, res.err, res.body)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for in-flight subscription")
		}
		_ = db.Callback().Query().Remove(cbName)

		status, msg, raw = fenceConfirm(t, srv, cookie, preview.uploadID)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("restore after subscription finished failed: status=%d body=%s", status, raw)
		}
	})
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return true, nil
}

func TestRestoreFenceSubscriptionRejectsAfterUncertainOutcome(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token := fenceSubServer(t)
		panel := loginClientResource(t, srv)
		cookie, _ := fenceAuthPair(srv, panel, token)

		fixture := fenceSeedSubFixture(t, "uncertain")
		backup := buildCurrentBackupForConfirmTest(t)
		preview := fencePreview(t, srv, cookie, "uncertain-subs.suibak", backup)
		sentinel := errors.New("injected uncertain commit for subscription fence")
		status, msg, raw := fenceConfirmWithUncertainCommit(t, srv, cookie, preview.uploadID, sentinel)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "manual verification") {
			t.Fatalf("uncertain confirm response status=%d body=%s", status, raw)
		}

		dbNow := database.GetDB()
		var queries int64
		cbName := "fence_sub_quarantine_query"
		if err := dbNow.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
			atomic.AddInt64(&queries, 1)
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = dbNow.Callback().Query().Remove(cbName) })
		var bodies []string
		for _, route := range fenceSubRoutes(fixture) {
			res := fenceSubMust(t, srv, route.method, route.path)
			body := fenceSubAssertRejected(t, res, route, fixture.tag, fixture.groupToken, fixture.memberToken, fixture.legacyName)
			if route.method == http.MethodGet {
				bodies = append(bodies, body)
			}
		}
		if got := atomic.LoadInt64(&queries); got != 0 {
			t.Fatalf("quarantined subscription requests queried database %d times", got)
		}
		for _, body := range bodies[1:] {
			if body != bodies[0] {
				t.Fatalf("quarantine response body leaked state: %q vs %q", body, bodies[0])
			}
		}
		_ = dbNow.Callback().Query().Remove(cbName)

		resetDatabaseSwitchFenceForTest()
		active := fenceSubMust(t, srv, http.MethodGet, "/sub/g/"+fixture.groupCode)
		if active.status != http.StatusOK || !strings.Contains(fenceSubDecodedBody(active.body), fixture.tag) {
			t.Fatalf("subscription after verified reset status=%d body=%q", active.status, active.body)
		}
	})
}

func TestImportDBSwitchFencesSubscriptionRoutesAndRetainsPreviewOnBusy(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	fenceReset(t)
	fenceSwapRestart(t, func() error { return nil })
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	srv, token := fenceSubServer(t)
	panel := loginClientResource(t, srv)
	cookie, _ := fenceAuthPair(srv, panel, token)
	db := database.GetDB()

	restored := fenceSeedSubFixture(t, "import-restored")
	snapshot := fenceSQLiteSnapshot(t)
	old := fenceSeedSubFixture(t, "import-old")
	fenceSubAssertActive(t, srv, restored)
	fenceSubAssertActive(t, srv, old)
	preview := fencePreview(t, srv, cookie, "import-stale.suibak", buildCurrentBackupForConfirmTest(t))

	// In-flight subscription request makes raw import busy non-blocking and
	// leaves the preview intact.
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)
	var blockOnce sync.Once
	cbName := "fence_sub_import_inflight_gate"
	if err := db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement.Table == "subscription_groups" {
			blockOnce.Do(func() {
				close(entered)
				<-release
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })
	subCh := make(chan fenceSubResponse, 1)
	go func() { subCh <- fenceSubDo(srv, http.MethodGet, "/sub/g/"+old.groupCode) }()
	fenceWaitSignal(t, entered, "subscription request before import")

	busyImport := fenceSubMultipartDo(srv, cookie, "/importdb", "db", "busy.db", snapshot)
	if busyImport.err != nil || busyImport.status != http.StatusOK || busyImport.msg.Success ||
		!strings.Contains(busyImport.msg.Msg, "another database operation is in progress") {
		t.Fatalf("import during in-flight subscription: err=%v status=%d body=%s", busyImport.err, busyImport.status, busyImport.raw)
	}
	if fencePendingCount() != 1 {
		t.Fatalf("busy import consumed pending preview: count=%d", fencePendingCount())
	}
	if _, err := fileExists(preview.path); err != nil {
		t.Fatalf("busy import removed preview file: %v", err)
	}
	releaseFn()
	select {
	case res := <-subCh:
		if res.err != nil || res.status != http.StatusOK {
			t.Fatalf("in-flight subscription before import failed: status=%d err=%v body=%q", res.status, res.err, res.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for subscription before import")
	}
	_ = db.Callback().Query().Remove(cbName)

	// A definite pre-write import failure releases the switch, keeps previews
	// and keeps subscription routes served normally.
	invalid := fenceSubMultipartDo(srv, cookie, "/importdb", "db", "invalid.db", []byte("not a sqlite database"))
	if invalid.err != nil || invalid.status != http.StatusOK || invalid.msg.Success {
		t.Fatalf("invalid import unexpectedly succeeded: err=%v status=%d body=%s", invalid.err, invalid.status, invalid.raw)
	}
	if fencePendingCount() != 1 {
		t.Fatalf("pre-write import failure cleared preview: count=%d", fencePendingCount())
	}
	fenceSubAssertActive(t, srv, old)

	// Actual import switch: while inside the exclusive section, subscription
	// routes reject before DB/cache access; after success, old warm-cache
	// credentials fail and the restored database credentials work immediately.
	entered = make(chan struct{})
	release = make(chan struct{})
	releaseOnce = sync.Once{}
	releaseFn = func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseFn)
	previousImport := importDatabaseFile
	importDatabaseFile = func(file multipart.File) error {
		close(entered)
		<-release
		return previousImport(file)
	}
	t.Cleanup(func() { importDatabaseFile = previousImport })

	importCh := make(chan fenceResult, 1)
	go func() {
		importCh <- fenceSubMultipartDo(srv, cookie, "/importdb", "db", "restore.db", snapshot)
	}()
	fenceWaitSignal(t, entered, "import exclusive section")

	var queries int64
	cbActive := "fence_sub_import_switch_query"
	dbActive := database.GetDB()
	if err := dbActive.Callback().Query().Before("gorm:query").Register(cbActive, func(tx *gorm.DB) {
		atomic.AddInt64(&queries, 1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbActive.Callback().Query().Remove(cbActive) })
	var rejectedBody string
	for _, f := range []*fenceSubFixture{restored, old} {
		for _, route := range fenceSubRoutes(f) {
			res := fenceSubMust(t, srv, route.method, route.path)
			body := fenceSubAssertRejected(t, res, route, f.tag, f.groupToken, f.memberToken, f.legacyName)
			if route.method == http.MethodGet {
				if rejectedBody == "" {
					rejectedBody = body
				} else if body != rejectedBody {
					t.Fatalf("%s import switch body differs: %q vs %q", route.name, body, rejectedBody)
				}
			}
		}
	}
	if got := atomic.LoadInt64(&queries); got != 0 {
		t.Fatalf("subscription requests during import switch queried database %d times", got)
	}
	_ = dbActive.Callback().Query().Remove(cbActive)
	releaseFn()
	res := fenceWaitResult(t, importCh, "importdb confirm")
	if res.status != http.StatusOK || !res.msg.Success {
		t.Fatalf("importdb failed: status=%d body=%s", res.status, res.raw)
	}

	dbNow := database.GetDB()
	var reauthQueries int64
	cbAfter := "fence_sub_import_after_query"
	if err := dbNow.Callback().Query().Before("gorm:query").Register(cbAfter, func(tx *gorm.DB) {
		atomic.AddInt64(&reauthQueries, 1)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbNow.Callback().Query().Remove(cbAfter) })
	fenceSubAssertOldCredentialRejectedAfterSwitch(t, srv, old)
	if atomic.LoadInt64(&reauthQueries) == 0 {
		t.Fatal("old subscription credentials after import did not re-authenticate against database")
	}
	beforeActive := atomic.LoadInt64(&reauthQueries)
	fenceSubAssertActive(t, srv, restored)
	if atomic.LoadInt64(&reauthQueries) == beforeActive {
		t.Fatal("first restored subscription request after import did not re-authenticate against database")
	}
	_ = dbNow.Callback().Query().Remove(cbAfter)
}

func TestDatabaseSwitchFenceMiddlewareReleasesOnPanic(t *testing.T) {
	fenceReset(t)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(gin.Recovery())
	group := engine.Group("/api")
	group.Use(databaseSwitchFenceMiddleware("/api"))
	group.POST("/:postAction", func(c *gin.Context) {
		panic("injected api fence panic")
	})
	for _, action := range []string{"normalAction", "restoreConfirm"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/"+action, nil)
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s panic response status=%d", action, rec.Code)
		}
	}
	if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok || reason != "" {
		t.Fatalf("API middleware panic left normal slot active: ok=%v reason=%q", ok, reason)
	}
	service.DatabaseSwitchFence.EndSwitch()
	if ok, reason := service.DatabaseSwitchFence.TryEnterNormal(); !ok || reason != "" {
		t.Fatalf("API switch panic left switching set: ok=%v reason=%q", ok, reason)
	}
	service.DatabaseSwitchFence.EndNormal()
}
