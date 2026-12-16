package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/core/identity"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/middleware"
	"github.com/alireza0/s-ui/service"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

func TestExactTagSessionPagesWithBothAuthMethods(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		if err := database.InitDB(config.GetDBPath()); err != nil {
			t.Fatal(err)
		}
		db := database.GetDB()
		t.Cleanup(func() {
			if pool, err := db.DB(); err == nil {
				_ = pool.Close()
			}
		})
		var admin model.User
		if err := db.Where("username = ?", "admin").First(&admin).Error; err != nil {
			t.Fatal(err)
		}
		const token = "isolated-tag-page-fixture-token-001"
		const expiredToken = "isolated-tag-page-expired-token-002"
		const otherToken = "isolated-tag-page-other-token-003"
		if err := db.Create(&model.Tokens{Token: otherToken, UserId: admin.Id}).Error; err != nil {
			t.Fatal(err)
		}
		tokenRow := model.Tokens{Token: token, UserId: admin.Id}
		if err := db.Create(&tokenRow).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Tokens{Token: expiredToken, UserId: admin.Id, Expiry: time.Now().Add(-time.Minute).Unix()}).Error; err != nil {
			t.Fatal(err)
		}
		engine := gin.New()
		store := cookie.NewStore([]byte("tag-session-tests-isolated-secret"))
		store.Options(BaseSessionOptions(0))
		engine.Use(sessions.Sessions("s-ui", store))
		// Issue the same signed session shape that existed before the login nonce.
		engine.GET("/fixture/legacy-cookie", func(c *gin.Context) {
			generation, err := currentPanelSessionGeneration()
			if err != nil {
				t.Fatal(err)
			}
			s := sessions.Default(c)
			s.Set(loginUser, "admin")
			s.Set(loginGeneration, strconv.FormatUint(generation, 10))
			if err := s.Save(); err != nil {
				t.Fatal(err)
			}
			c.Status(http.StatusOK)
		})
		apiV2 := NewAPIv2Handler(engine.Group("/apiv2"))
		NewAPIHandler(engine.Group("/api", middleware.SameOrigin()), apiV2)

		invoke := func(method, path, form, tokenValue string, session *http.Cookie) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, "http://panel.example"+path, strings.NewReader(form))
			if method == http.MethodPost {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("Origin", "http://panel.example")
			}
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			if tokenValue != "" {
				req.Header.Set("Token", tokenValue)
			}
			if session != nil {
				req.AddCookie(session)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			return rec
		}
		login := invoke(http.MethodPost, "/api/login", url.Values{"user": {"admin"}, "pass": {"admin"}}.Encode(), "", nil)
		if login.Code != http.StatusOK {
			t.Fatalf("login status=%d", login.Code)
		}
		sessionCookie := findSessionCookie(t, login.Result())
		c := core.NewCore()
		service.NewConfigService(c)
		t.Cleanup(func() {
			_ = c.Stop()
			service.NewConfigService(nil)
		})
		// No inbounds, endpoints or network listeners. Connections are net.Pipe.
		start := func() {
			t.Helper()
			if err := c.Start([]byte(`{"log":{"disabled":true},"inbounds":[],"outbounds":[]}`)); err != nil {
				t.Fatal(err)
			}
		}
		start()
		var bumpLatest func()
		register := func(user, in, out string) net.Conn {
			t.Helper()
			client, peer := net.Pipe()
			ctx := identity.WithPrincipal(context.Background(), identity.Principal{ClientID: 123, Name: user})
			tracked := c.GetInstance().SessionTracker().RoutedConnection(ctx, peer, adapter.InboundContext{
				Inbound: in, RouteOutbound: out, User: user, RouteRule: "private-rule-marker",
				Source: M.ParseSocksaddr("192.0.2.1:1234"), Destination: M.ParseSocksaddr("203.0.113.1:443"),
			}, nil, nil)
			t.Cleanup(func() { _ = tracked.Close(); _ = client.Close() })
			if user == "latest" {
				deadline := time.Now().Add(2 * time.Second)
				if err := client.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				if err := tracked.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				transfer := func(from, to net.Conn, n int) {
					done := make(chan error, 1)
					go func() { _, err := from.Write(make([]byte, n)); done <- err }()
					_, readErr := io.ReadFull(to, make([]byte, n))
					if writeErr := <-done; readErr != nil || writeErr != nil {
						t.Fatalf("net.Pipe transfer of %d bytes: read=%v write=%v", n, readErr, writeErr)
					}
				}
				transfer(client, tracked, 3)
				transfer(tracked, client, 4)
				bumpLatest = func() { transfer(client, tracked, 8) }
			}
			return tracked
		}
		const tag = " selected "
		register("decoy", "selected", "other")
		register("oldest", tag, "other")
		anchor := register("second", tag, tag)
		register("latest", "other", tag)
		register("space-only", " ", "other")
		queries := func(resource, label, limit, cursor string) string {
			values := url.Values{"resource": {resource}, "tag": {label}}
			if limit != "" {
				values.Set("limit", limit)
			}
			if cursor != "" {
				values.Set("cursor", cursor)
			}
			return "?" + values.Encode()
		}
		type envelope struct {
			Success bool
			Msg     string
			Obj     json.RawMessage
		}
		decode := func(rec *httptest.ResponseRecorder) envelope {
			t.Helper()
			var body envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("response status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
			}
			return body
		}
		decodePage := func(rec *httptest.ResponseRecorder) service.TagSessionPage {
			t.Helper()
			body := decode(rec)
			var page service.TagSessionPage
			if err := json.Unmarshal(body.Obj, &page); err != nil || !body.Success || page.Items == nil || page.SampledAt <= 0 {
				t.Fatalf("invalid page: %s", rec.Body.String())
			}
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(body.Obj, &keys); err != nil || len(keys) != 4 || keys["items"] == nil || keys["total"] == nil || keys["nextCursor"] == nil || keys["sampledAt"] == nil {
				t.Fatalf("invalid page envelope: %s", body.Obj)
			}
			var shape struct{ Items []map[string]json.RawMessage }
			if err := json.Unmarshal(body.Obj, &shape); err != nil {
				t.Fatal(err)
			}
			for _, item := range shape.Items {
				fields := []string{"id", "inbound", "outbound", "user", "network", "source", "client", "destination", "domain", "createdAt", "up", "down"}
				if len(item) != len(fields) || strings.Contains(string(body.Obj), "private-rule-marker") {
					t.Fatalf("tag page exposed fields outside its display contract: %s", body.Obj)
				}
				for _, field := range fields {
					if _, found := item[field]; !found {
						t.Fatalf("missing display field %q", field)
					}
				}
			}
			var previous uint64
			for _, item := range page.Items {
				id, err := strconv.ParseUint(item.ID, 10, 64)
				if err != nil || id == 0 || (previous != 0 && id >= previous) {
					t.Fatalf("items not ordered by descending registration ID: %+v", page.Items)
				}
				previous = id
			}
			return page
		}
		checkUsers := func(page service.TagSessionPage, total int, users ...string) {
			t.Helper()
			got := make([]string, 0, len(page.Items))
			for _, item := range page.Items {
				got = append(got, item.User)
			}
			if page.Total != total || !slices.Equal(got, users) {
				t.Fatalf("page users=%v total=%d want %v total=%d", got, page.Total, users, total)
			}
		}
		checkInvalidCursor := func(rec *httptest.ResponseRecorder) {
			t.Helper()
			body := decode(rec)
			var result service.ClientResourceError
			if err := json.Unmarshal(body.Obj, &result); err != nil || body.Success || result.Code != "INVALID_CURSOR" {
				t.Fatalf("expected INVALID_CURSOR, got %s", rec.Body.String())
			}
		}
		cookieGet := func(query string) *httptest.ResponseRecorder {
			return invoke(http.MethodGet, "/api/sessions/page"+query, "", "", sessionCookie)
		}
		tokenGet := func(query string) *httptest.ResponseRecorder {
			return invoke(http.MethodGet, "/apiv2/sessions/page"+query, "", token, nil)
		}
		for _, base := range []string{"/api", "/apiv2"} {
			if rec := invoke(http.MethodGet, base+"/sessions/page"+queries("endpoint", tag, "", ""), "", "", nil); rec.Code != http.StatusUnauthorized {
				t.Fatalf("anonymous access on %s: status=%d", base, rec.Code)
			}
		}
		if rec := invoke(http.MethodGet, "/apiv2/sessions/page"+queries("endpoint", tag, "", ""), "", expiredToken, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("expired token accepted: status=%d", rec.Code)
		}
		for _, get := range []func(string) *httptest.ResponseRecorder{cookieGet, tokenGet} {
			checkUsers(decodePage(get(queries("inbound", tag, "", ""))), 2, "second", "oldest")
			checkUsers(decodePage(get(queries("outbound", tag, "", ""))), 2, "latest", "second")
			checkUsers(decodePage(get(queries("inbound", " ", "", ""))), 1, "space-only")
			checkUsers(decodePage(get(queries("inbound", "selected", "", ""))), 1, "decoy")
			for _, q := range []string{queries("user", tag, "", ""), queries("inbound", "", "", ""), queries("inbound", tag, "101", ""), queries("inbound", tag, "0", ""), queries("inbound", tag, "1.5", "")} {
				if body := decode(get(q)); body.Success {
					t.Fatalf("invalid parameters accepted: %s", q)
				}
			}
		}
		sortQuery := func(cursor, direction string) string {
			return queries("endpoint", tag, "1", cursor) + "&view=tag&sort=" + direction
		}
		decodeTagView := func(rec *httptest.ResponseRecorder) service.TagSessionPage {
			t.Helper()
			body := decode(rec)
			var page service.TagSessionPage
			var shape struct{ Items []map[string]json.RawMessage }
			if !body.Success || json.Unmarshal(body.Obj, &page) != nil || page.Items == nil || json.Unmarshal(body.Obj, &shape) != nil {
				t.Fatalf("invalid tag view: %s", rec.Body.String())
			}
			for _, item := range shape.Items {
				if len(item) != 14 || item["tagSide"] == nil || string(item["ruleMatched"]) != "true" || strings.Contains(string(body.Obj), "private-rule-marker") {
					t.Fatalf("tag view leaked metadata or omitted safe fields: %s", body.Obj)
				}
			}
			return page
		}
		liveView := decodeTagView(cookieGet(queries("endpoint", tag, "2", "") + "&view=tag"))
		checkUsers(liveView, 3, "latest", "second")
		if liveView.Items[0].TagSide != "outbound" || liveView.Items[1].TagSide != "both" {
			t.Fatalf("incorrect live tag sides: %+v", liveView.Items)
		}
		checkInvalidCursor(cookieGet(queries("endpoint", tag, "2", liveView.NextCursor)))
		sortedCookie := decodeTagView(cookieGet(sortQuery("", "usageDesc")))
		sortedToken := decodeTagView(tokenGet(sortQuery("", "usageAsc")))
		checkUsers(sortedCookie, 3, "latest")
		checkUsers(sortedToken, 3, "second")
		loginAgain := invoke(http.MethodPost, "/api/login", url.Values{"user": {"admin"}, "pass": {"admin"}}.Encode(), "", nil)
		otherSession := findSessionCookie(t, loginAgain.Result())
		checkInvalidCursor(invoke(http.MethodGet, "/api/sessions/page"+sortQuery(sortedCookie.NextCursor, "usageDesc"), "", "", otherSession))
		checkInvalidCursor(invoke(http.MethodGet, "/apiv2/sessions/page"+sortQuery(sortedToken.NextCursor, "usageAsc"), "", otherToken, nil))
		checkInvalidCursor(tokenGet(sortQuery(sortedCookie.NextCursor, "usageDesc")))
		checkInvalidCursor(cookieGet(sortQuery(sortedCookie.NextCursor, "usageAsc")))
		legacyCookie := findSessionCookie(t, invoke(http.MethodGet, "/fixture/legacy-cookie", "", "", nil).Result())
		legacyGet := func(query string) *httptest.ResponseRecorder {
			return invoke(http.MethodGet, "/api/sessions/page"+query, "", "", legacyCookie)
		}
		checkUsers(decodePage(legacyGet(queries("endpoint", tag, "", ""))), 3, "latest", "second", "oldest")
		legacySorted := decodeTagView(legacyGet(sortQuery("", "usageAsc")))
		checkUsers(legacySorted, 3, "second")
		checkUsers(decodeTagView(legacyGet(sortQuery(legacySorted.NextCursor, "usageAsc"))), 3, "oldest")
		checkInvalidCursor(legacyGet(sortQuery(sortedCookie.NextCursor, "usageDesc")))
		checkInvalidCursor(cookieGet(sortQuery(legacySorted.NextCursor, "usageAsc")))
		if rec := invoke(http.MethodGet, "/api/sessions/page"+sortQuery("", "usageAsc"), "", token, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("sort bypassed cookie authentication: %d", rec.Code)
		}
		if body := decode(tokenGet(queries("endpoint", tag, "", "") + "&view=tag&sort=invalid")); body.Success {
			t.Fatal("unknown sort was accepted")
		}
		first := decodePage(cookieGet(queries("endpoint", tag, "2", "")))
		checkUsers(first, 3, "latest", "second")
		if first.NextCursor == "" || first.Items[0].Upload != 3 || first.Items[0].Download != 4 {
			t.Fatalf("unexpected first page cursor or counters: %+v", first)
		}
		check := decodePage(tokenGet(queries("outbound", tag, "1", "")))
		if len(check.Items) != 1 || check.Items[0].Upload != 3 || check.Items[0].Download != 4 {
			t.Fatalf("page read consumed counters: %+v", check)
		}
		register("concurrent-newer", tag, "other")
		last := decodePage(tokenGet(queries("endpoint", tag, "2", first.NextCursor)))
		checkUsers(last, 4, "oldest")
		if last.NextCursor != "" {
			t.Fatal("last page had a cursor")
		}
		checkInvalidCursor(tokenGet(queries("inbound", tag, "2", first.NextCursor)))
		checkInvalidCursor(tokenGet(queries("endpoint", "selected", "2", first.NextCursor)))
		checkInvalidCursor(tokenGet(queries("endpoint", tag, "2", "!bad")))
		checkInvalidCursor(tokenGet(queries("endpoint", tag, "2", strings.Repeat("a", 513))))
		checkInvalidCursor(tokenGet(queries("endpoint", tag, "2", first.NextCursor) + "&cursor="))
		payload, err := base64.RawURLEncoding.DecodeString(first.NextCursor)
		if err != nil {
			t.Fatal(err)
		}
		future := base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(payload), `"v":1`, `"v":2`, 1)))
		checkInvalidCursor(tokenGet(queries("endpoint", tag, "2", future)))
		if err := anchor.Close(); err != nil {
			t.Fatal(err)
		}
		checkInvalidCursor(cookieGet(queries("endpoint", tag, "2", first.NextCursor)))
		sortedNext := decodeTagView(cookieGet(sortQuery(sortedCookie.NextCursor, "usageDesc")))
		checkUsers(sortedNext, 3, "second")
		if sortedNext.SampledAt != sortedCookie.SampledAt || sortedNext.Items[0].TagSide != "both" {
			t.Fatalf("sorted continuation changed frozen metadata: %+v", sortedNext)
		}
		ascendingNext := decodeTagView(tokenGet(sortQuery(sortedToken.NextCursor, "usageAsc")))
		checkUsers(ascendingNext, 3, "oldest")
		bumpLatest()
		ascendingLast := decodeTagView(tokenGet(sortQuery(ascendingNext.NextCursor, "usageAsc")))
		checkUsers(ascendingLast, 3, "latest")
		if ascendingLast.Items[0].Upload != 3 || ascendingLast.SampledAt != sortedToken.SampledAt || ascendingLast.NextCursor != "" {
			t.Fatalf("continuation used live traffic or changed frozen pagination: %+v", ascendingLast)
		}
		fresh := decodeTagView(tokenGet(sortQuery("", "usageDesc")))
		checkUsers(fresh, 3, "latest")
		if fresh.Items[0].Upload != 11 {
			t.Fatalf("refresh did not sample changed traffic: %+v", fresh)
		}
		checkUsers(decodeTagView(tokenGet(sortQuery("", "usageAsc"))), 3, "concurrent-newer")

		legacy := decode(invoke(http.MethodGet, "/api/sessions"+queries("endpoint", tag, "", ""), "", "", sessionCookie))
		var legacyItems []core.SessionInfo
		if !legacy.Success || json.Unmarshal(legacy.Obj, &legacyItems) != nil || len(legacyItems) != 3 || legacyItems[0].Rule != "private-rule-marker" {
			t.Fatalf("legacy sessions contract changed: %s", legacy.Obj)
		}
		stable := decode(invoke(http.MethodGet, "/apiv2/clients/123/sessions", "", token, nil))
		var stableErr service.ClientResourceError
		if stable.Success || json.Unmarshal(stable.Obj, &stableErr) != nil || stableErr.Code != "CLIENT_NOT_FOUND" {
			t.Fatalf("legacy stable-client page contract changed: %s", stable.Obj)
		}
		if closed := decode(invoke(http.MethodPost, "/api/closeSessions", "u=oldest", "", sessionCookie)); !closed.Success {
			t.Fatal("legacy close route failed")
		}
		checkUsers(decodePage(tokenGet(queries("endpoint", tag, "", ""))), 2, "concurrent-newer", "latest")

		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatal(reason)
		}
		func() {
			defer service.DatabaseSwitchFence.EndSwitch()
			for _, get := range []func(string) *httptest.ResponseRecorder{cookieGet, tokenGet} {
				body := decode(get(queries("endpoint", tag, "", "")))
				if body.Success || body.Msg != service.DatabaseSwitchBusyMessage {
					t.Fatalf("pagination bypassed database switch: %+v", body)
				}
			}
		}()
		active := decodePage(tokenGet(queries("endpoint", tag, "1", "")))
		if active.NextCursor == "" {
			t.Fatal("expected an active cursor before core stop")
		}
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		checkUsers(decodePage(tokenGet(queries("endpoint", tag, "", ""))), 0)
		checkInvalidCursor(tokenGet(queries("endpoint", tag, "1", active.NextCursor)))
		checkInvalidCursor(cookieGet(sortQuery(sortedCookie.NextCursor, "usageDesc")))
		checkUsers(decodeTagView(tokenGet(sortQuery("", "usageDesc"))), 0)
		start()
		register("after-restart", tag, tag)
		checkInvalidCursor(cookieGet(sortQuery(sortedCookie.NextCursor, "usageDesc")))
		checkInvalidCursor(tokenGet(queries("endpoint", tag, "1", active.NextCursor)))
		checkUsers(decodePage(tokenGet(queries("endpoint", tag, "", ""))), 1, "after-restart")
		for range 50 {
			register("default-limit", tag, tag)
		}
		defaultPage := decodePage(tokenGet(queries("endpoint", tag, "", "")))
		if defaultPage.Total != 51 || len(defaultPage.Items) != 50 || defaultPage.NextCursor == "" {
			t.Fatalf("default limit returned %d/%d items, cursor=%q", len(defaultPage.Items), defaultPage.Total, defaultPage.NextCursor)
		}
		if p := decodePage(tokenGet(queries("endpoint", tag, "100", ""))); len(p.Items) != 51 || p.NextCursor != "" {
			t.Fatalf("maximum limit returned %d items, cursor=%q", len(p.Items), p.NextCursor)
		}

		generationPage := decodeTagView(tokenGet(sortQuery("", "usageDesc")))
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok {
			t.Fatal(reason)
		}
		service.DatabaseSwitchFence.InvalidateGeneration()
		service.DatabaseSwitchFence.EndSwitch()
		checkInvalidCursor(tokenGet(sortQuery(generationPage.NextCursor, "usageDesc")))
		if fresh := decodeTagView(tokenGet(sortQuery("", "usageDesc"))); fresh.Total != 51 || fresh.NextCursor == "" {
			t.Fatalf("fresh generation could not sort: %+v", fresh)
		}

		revoked := decode(invoke(http.MethodPost, "/apiv2/deleteToken", url.Values{"id": {strconv.FormatUint(uint64(tokenRow.Id), 10)}}.Encode(), token, nil))
		if !revoked.Success {
			t.Fatal("failed to revoke fixture token through the existing API")
		}
		if rec := tokenGet(queries("endpoint", tag, "", "")); rec.Code != http.StatusUnauthorized {
			t.Fatalf("revoked token accepted: status=%d", rec.Code)
		}

		logout := invoke(http.MethodGet, "/api/logout", "", "", sessionCookie)
		if logout.Code != http.StatusOK {
			t.Fatalf("logout status=%d", logout.Code)
		}
		loggedOutCookie := findSessionCookie(t, logout.Result())
		if rec := invoke(http.MethodGet, "/api/sessions/page"+queries("endpoint", tag, "", ""), "", "", loggedOutCookie); rec.Code != http.StatusUnauthorized {
			t.Fatalf("logged-out cookie accepted: status=%d", rec.Code)
		}
	})
}
