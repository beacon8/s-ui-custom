package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"

	"gorm.io/gorm/logger"
)

type outboundSaveSQLLogger struct {
	mu   sync.Mutex
	sqls []string
}

func (l *outboundSaveSQLLogger) LogMode(logger.LogLevel) logger.Interface { return l }
func (l *outboundSaveSQLLogger) Info(_ context.Context, _ string, _ ...interface{}) {
}
func (l *outboundSaveSQLLogger) Warn(_ context.Context, _ string, _ ...interface{}) {
}
func (l *outboundSaveSQLLogger) Error(_ context.Context, _ string, _ ...interface{}) {
}
func (l *outboundSaveSQLLogger) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	l.mu.Lock()
	l.sqls = append(l.sqls, sql)
	l.mu.Unlock()
}
func (l *outboundSaveSQLLogger) reset() {
	l.mu.Lock()
	l.sqls = nil
	l.mu.Unlock()
}
func (l *outboundSaveSQLLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.sqls...)
}
func (l *outboundSaveSQLLogger) fullOutboundRead() bool {
	for _, sql := range l.all() {
		if isFullOutboundSelect(sql) {
			return true
		}
	}
	return false
}

func isFullOutboundSelect(sql string) bool {
	s := strings.ToLower(strings.TrimSpace(sql))
	s = strings.ReplaceAll(s, `"`, "")
	s = strings.ReplaceAll(s, "`", "")
	if !strings.HasPrefix(s, "select") || !strings.Contains(s, " from outbounds") {
		return false
	}
	// The legacy GetAll response query has no WHERE/LIMIT and returns every
	// row. Bounded internal reads (by id, tag, or LIMIT 1) are not responses.
	if strings.Contains(s, " where ") || strings.Contains(s, " limit ") {
		return false
	}
	return true
}

type outboundSaveEnvelope struct {
	status  int
	raw     []byte
	success bool
	msg     string
	objRaw  json.RawMessage
}

func (e outboundSaveEnvelope) testTopKeys(t *testing.T) []string {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(e.raw, &top); err != nil {
		t.Fatalf("decode envelope keys: %v raw=%s", err, e.raw)
	}
	keys := make([]string, 0, len(top))
	for k := range top {
		keys = append(keys, k)
	}
	return keys
}

func TestOutboundSaveSavedResponseOptInBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		panel := loginClientResource(t, srv)
		rec := &outboundSaveSQLLogger{}
		prevLogger := db.Logger
		db.Logger = rec
		t.Cleanup(func() { db.Logger = prevLogger })

		postSave := func(t *testing.T, useCookie bool, base string, form url.Values) outboundSaveEnvelope {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, srv.URL+base+"/save", strings.NewReader(form.Encode()))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			var resp *http.Response
			if useCookie {
				req.Header.Set("Origin", srv.URL)
				resp, err = panel.Do(req)
			} else {
				req.Header.Set("Token", token)
				resp, err = srv.Client().Do(req)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			var env struct {
				Success bool            `json:"success"`
				Msg     string          `json:"msg"`
				Obj     json.RawMessage `json:"obj"`
			}
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("decode save response status=%d raw=%s err=%v", resp.StatusCode, raw, err)
			}
			return outboundSaveEnvelope{status: resp.StatusCode, raw: raw, success: env.Success, msg: env.Msg, objRaw: env.Obj}
		}
		saveForm := func(obj, act, data string, extra map[string]string) url.Values {
			form := url.Values{"object": {obj}, "action": {act}, "data": {data}}
			for k, v := range extra {
				form.Set(k, v)
			}
			return form
		}
		rowByTag := func(tag string) (model.Outbound, bool) {
			var row model.Outbound
			err := db.Where("tag = ?", tag).First(&row).Error
			if err != nil {
				return row, false
			}
			return row, true
		}
		requireSmallSaved := func(t *testing.T, env outboundSaveEnvelope, forbidden ...string) {
			t.Helper()
			if env.status != http.StatusOK || !env.success {
				t.Fatalf("saved response failed: status=%d success=%v msg=%q raw=%s", env.status, env.success, env.msg, env.raw)
			}
			raw := strings.TrimSpace(string(env.raw))
			want := `{"success":true,"msg":"","obj":{"saved":true}}`
			if raw != want {
				t.Fatalf("saved response not minimal: got %s want %s", raw, want)
			}
			if strings.Contains(raw, "applied") || strings.Contains(raw, "outbounds") {
				t.Fatalf("saved response mixed acknowledgement with data/application: %s", raw)
			}
			for _, word := range append([]string{"password", "username", "server", "secret"}, forbidden...) {
				if word != "" && strings.Contains(raw, word) {
					t.Fatalf("saved response leaked %q: %s", word, raw)
				}
			}
			if rec.fullOutboundRead() {
				t.Fatalf("saved response performed a full outbounds read: %v", rec.all())
			}
		}

		// Old cookie request keeps the full partial-data contract, including
		// the saved credentials in the legacy outbounds list.
		rec.reset()
		legacyCookie := `{"type":"socks","tag":"legacy-cookie","server":"198.51.100.10","server_port":1080,"username":"old-user","password":"legacy-cookie-secret"}`
		env := postSave(t, true, "/api", saveForm("outbounds", "new", legacyCookie, nil))
		if env.status != http.StatusOK || !env.success {
			t.Fatalf("legacy cookie save failed: %+v raw=%s", env, env.raw)
		}
		if !strings.Contains(string(env.raw), `"outbounds"`) || !strings.Contains(string(env.raw), "legacy-cookie-secret") {
			t.Fatalf("legacy cookie response lost full contract: %s", env.raw)
		}
		if !rec.fullOutboundRead() {
			t.Fatalf("legacy cookie response should use the existing full outbounds read: %v", rec.all())
		}
		if _, ok := rowByTag("legacy-cookie"); !ok {
			t.Fatal("legacy cookie save did not write outbound")
		}

		// Old token request keeps the same contract on /apiv2.
		rec.reset()
		legacyToken := `{"type":"http","tag":"legacy-token","server":"198.51.100.11","server_port":8080,"username":"old-http","password":"legacy-token-secret"}`
		env = postSave(t, false, "/apiv2", saveForm("outbounds", "new", legacyToken, nil))
		if env.status != http.StatusOK || !env.success || !strings.Contains(string(env.raw), "legacy-token-secret") {
			t.Fatalf("legacy token save contract changed: status=%d success=%v raw=%s", env.status, env.success, env.raw)
		}
		if !rec.fullOutboundRead() {
			t.Fatalf("legacy token response should use the existing full outbounds read: %v", rec.all())
		}

		// New cookie request opts into saved-only acknowledgement: no table
		// payload, no secrets, no full read.
		rec.reset()
		savedCookie := `{"type":"socks","tag":"saved-cookie","server":"198.51.100.12","server_port":1081,"username":"cookie-user","password":"saved-cookie-secret"}`
		env = postSave(t, true, "/api", saveForm("outbounds", "new", savedCookie, map[string]string{"response": "saved"}))
		requireSmallSaved(t, env, "saved-cookie-secret", "saved-cookie")
		if keys := env.testTopKeys(t); len(keys) != 3 {
			t.Fatalf("saved response top-level keys = %v", keys)
		}
		row, ok := rowByTag("saved-cookie")
		if !ok || !strings.Contains(string(row.Options), "saved-cookie-secret") {
			t.Fatalf("saved cookie outbound not stored: ok=%v row=%+v", ok, row)
		}

		// New token request on /apiv2, followed by a saved-mode edit.
		rec.reset()
		savedToken := `{"type":"socks","tag":"saved-token","server":"198.51.100.13","server_port":1082,"password":"saved-token-secret"}`
		env = postSave(t, false, "/apiv2", saveForm("outbounds", "new", savedToken, map[string]string{"response": "saved"}))
		requireSmallSaved(t, env, "saved-token-secret", "saved-token")
		row, ok = rowByTag("saved-token")
		if !ok || row.Id == 0 {
			t.Fatalf("saved token outbound not stored: ok=%v row=%+v", ok, row)
		}
		rec.reset()
		savedTokenEdit := fmt.Sprintf(`{"id":%d,"type":"socks","tag":"saved-token","server":"198.51.100.14","server_port":1083,"password":"saved-token-edit-secret"}`, row.Id)
		env = postSave(t, false, "/apiv2", saveForm("outbounds", "edit", savedTokenEdit, map[string]string{"response": "saved"}))
		requireSmallSaved(t, env, "saved-token-edit-secret", "saved-token")
		row, _ = rowByTag("saved-token")
		if !strings.Contains(string(row.Options), "saved-token-edit-secret") || strings.Contains(string(row.Options), "saved-token-secret") {
			t.Fatalf("saved edit did not persist: %s", row.Options)
		}

		// Old token edit still returns the full partial payload.
		rec.reset()
		legacyRow, ok := rowByTag("legacy-token")
		if !ok {
			t.Fatal("missing legacy-token row")
		}
		legacyEdit := fmt.Sprintf(`{"id":%d,"type":"http","tag":"legacy-token","server":"198.51.100.15","server_port":8081,"password":"legacy-token-edit-secret"}`, legacyRow.Id)
		env = postSave(t, false, "/apiv2", saveForm("outbounds", "edit", legacyEdit, nil))
		if !env.success || !strings.Contains(string(env.raw), "legacy-token-edit-secret") || !rec.fullOutboundRead() {
			t.Fatalf("legacy token edit contract changed: success=%v raw=%s sql=%v", env.success, env.raw, rec.all())
		}

		// New cookie delete returns the small acknowledgment and no full read.
		rec.reset()
		env = postSave(t, true, "/api", saveForm("outbounds", "del", `"saved-cookie"`, map[string]string{"response": "saved"}))
		requireSmallSaved(t, env)
		if _, ok := rowByTag("saved-cookie"); ok {
			t.Fatal("saved-mode delete did not remove outbound")
		}

		// Old token delete keeps the full partial contract.
		rec.reset()
		env = postSave(t, false, "/apiv2", saveForm("outbounds", "del", `"legacy-cookie"`, nil))
		if !env.success || !strings.Contains(string(env.raw), `"outbounds"`) || !rec.fullOutboundRead() {
			t.Fatalf("legacy delete contract changed: success=%v raw=%s sql=%v", env.success, env.raw, rec.all())
		}
		if _, ok := rowByTag("legacy-cookie"); ok {
			t.Fatal("legacy delete did not remove outbound")
		}
		if strings.Contains(string(env.raw), `"tag":"legacy-cookie"`) {
			t.Fatalf("legacy delete response still contains deleted row: %s", env.raw)
		}

		// Invalid parameters are rejected before any write.
		if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "ep-keep", Options: json.RawMessage(`{"private_key":"ep-secret"}`)}).Error; err != nil {
			t.Fatal(err)
		}
		var beforeOutbounds, beforeChanges int64
		if err := db.Model(&model.Outbound{}).Count(&beforeOutbounds).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Changes{}).Count(&beforeChanges).Error; err != nil {
			t.Fatal(err)
		}
		invalidCases := []struct {
			name  string
			obj   string
			act   string
			data  string
			extra map[string]string
			want  string
		}{
			{"unsupported response", "outbounds", "new", `{"type":"socks","tag":"reject-response-mode","server":"198.51.100.20","server_port":1080}`, map[string]string{"response": "full"}, "unsupported response mode"},
			{"other object", "endpoints", "del", `"ep-keep"`, map[string]string{"response": "saved"}, "only available for outbounds"},
			{"other action", "outbounds", "bogus", `{}`, map[string]string{"response": "saved"}, "not available for this outbound action"},
			{"initUsers", "outbounds", "new", `{"type":"socks","tag":"reject-initusers","server":"198.51.100.21","server_port":1080}`, map[string]string{"response": "saved", "initUsers": "1"}, "initUsers is not supported"},
		}
		for _, tc := range invalidCases {
			rec.reset()
			env = postSave(t, true, "/api", saveForm(tc.obj, tc.act, tc.data, tc.extra))
			if env.status != http.StatusOK || env.success || !strings.Contains(env.msg, tc.want) {
				t.Fatalf("%s should be rejected before write: status=%d success=%v msg=%q", tc.name, env.status, env.success, env.msg)
			}
			if strings.Contains(string(env.raw), `"saved":true`) {
				t.Fatalf("%s failure falsely acknowledged saved: %s", tc.name, env.raw)
			}
			if len(rec.all()) != 0 {
				t.Fatalf("%s wrote/read before parameter rejection: %v", tc.name, rec.all())
			}
		}
		var ep model.Endpoint
		if err := db.Where("tag = ?", "ep-keep").First(&ep).Error; err != nil {
			t.Fatalf("invalid saved delete removed endpoint: %v", err)
		}
		for _, tag := range []string{"reject-response-mode", "reject-initusers"} {
			if _, ok := rowByTag(tag); ok {
				t.Fatalf("invalid %s request wrote outbound %s", tag, tag)
			}
		}
		var afterOutbounds, afterChanges int64
		if err := db.Model(&model.Outbound{}).Count(&afterOutbounds).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.Changes{}).Count(&afterChanges).Error; err != nil {
			t.Fatal(err)
		}
		if afterOutbounds != beforeOutbounds || afterChanges != beforeChanges {
			t.Fatalf("invalid requests changed rows: outbounds %d->%d changes %d->%d", beforeOutbounds, afterOutbounds, beforeChanges, afterChanges)
		}

		// A rejected post-validation save (duplicate tag) is a failure, never a
		// saved acknowledgement and never retried.
		rec.reset()
		dup := `{"type":"socks","tag":"legacy-token","server":"198.51.100.22","server_port":1080,"password":"duplicate-should-not-leak"}`
		env = postSave(t, true, "/api", saveForm("outbounds", "new", dup, map[string]string{"response": "saved"}))
		if env.success || !strings.Contains(env.msg, "already in use") {
			t.Fatalf("duplicate saved request wrong: success=%v msg=%q", env.success, env.msg)
		}
		if strings.Contains(string(env.raw), `"saved":true`) || strings.Contains(string(env.raw), "duplicate-should-not-leak") {
			t.Fatalf("duplicate failure leaked success/secret: %s", env.raw)
		}
		if rec.fullOutboundRead() {
			t.Fatalf("failed saved request did a full outbound read: %v", rec.all())
		}

		// Auth remains enforced for both front doors on the opt-in request.
		anonReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/save", strings.NewReader(saveForm("outbounds", "new", savedToken, map[string]string{"response": "saved"}).Encode()))
		anonReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		anonReq.Header.Set("X-Requested-With", "XMLHttpRequest")
		anonResp, err := srv.Client().Do(anonReq)
		if err != nil {
			t.Fatal(err)
		}
		anonRaw, _ := io.ReadAll(anonResp.Body)
		anonResp.Body.Close()
		if anonResp.StatusCode != http.StatusUnauthorized || strings.Contains(string(anonRaw), `"saved":true`) {
			t.Fatalf("anonymous cookie saved request not rejected: status=%d raw=%s", anonResp.StatusCode, anonRaw)
		}
		tokenReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/apiv2/save", strings.NewReader(saveForm("outbounds", "new", savedToken, map[string]string{"response": "saved"}).Encode()))
		tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		tokenReq.Header.Set("Token", "invalid-token")
		tokenResp, err := srv.Client().Do(tokenReq)
		if err != nil {
			t.Fatal(err)
		}
		tokenRaw, _ := io.ReadAll(tokenResp.Body)
		tokenResp.Body.Close()
		if tokenResp.StatusCode < 400 || strings.Contains(string(tokenRaw), `"saved":true`) {
			t.Fatalf("invalid token saved request not rejected: status=%d raw=%s", tokenResp.StatusCode, tokenRaw)
		}

		// Large synthetic collection: saved-mode response stays tiny while the
		// legacy response still carries the full table.
		padding := strings.Repeat("p", 2048)
		bulk := make([]model.Outbound, 0, 120)
		for i := 0; i < 120; i++ {
			bulk = append(bulk, model.Outbound{
				Type:    "socks",
				Tag:     fmt.Sprintf("bulk-save-%03d", i),
				Options: json.RawMessage(fmt.Sprintf(`{"server":"198.51.100.%d","server_port":1080,"username":"bulk-user","password":"bulk-secret-%s"}`, i%250+1, padding)),
			})
		}
		if err := db.CreateInBatches(bulk, 50).Error; err != nil {
			t.Fatalf("seed large outbound collection: %v", err)
		}
		bulkRow, ok := rowByTag("bulk-save-000")
		if !ok {
			t.Fatal("missing bulk row")
		}
		rec.reset()
		bulkOld := fmt.Sprintf(`{"id":%d,"type":"socks","tag":"bulk-save-000","server":"198.51.100.99","server_port":1080,"username":"bulk-user","password":"bulk-old-secret-%s"}`, bulkRow.Id, padding)
		env = postSave(t, false, "/apiv2", saveForm("outbounds", "edit", bulkOld, nil))
		if !env.success || len(env.raw) < 100_000 || !strings.Contains(string(env.raw), "bulk-secret-") {
			t.Fatalf("legacy large response contract wrong: success=%v bytes=%d", env.success, len(env.raw))
		}
		oldLen := len(env.raw)
		rec.reset()
		bulkNew := fmt.Sprintf(`{"id":%d,"type":"socks","tag":"bulk-save-000","server":"198.51.100.100","server_port":1080,"username":"bulk-user","password":"bulk-new-secret-%s"}`, bulkRow.Id, padding)
		env = postSave(t, true, "/api", saveForm("outbounds", "edit", bulkNew, map[string]string{"response": "saved"}))
		requireSmallSaved(t, env, "bulk-new-secret", "bulk-old-secret", "bulk-secret", "bulk-save-000")
		newLen := len(env.raw)
		if newLen >= 128 || oldLen <= newLen*100 {
			t.Fatalf("large collection response not bounded: old=%d new=%d", oldLen, newLen)
		}
	})
}
