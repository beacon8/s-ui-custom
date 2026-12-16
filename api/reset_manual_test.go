package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

func resetManualHTTP(t *testing.T, client *http.Client, srvURL, path, token string, key *string, panel bool) (int, Msg, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srvURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	if key != nil {
		req.Header.Set("Idempotency-Key", *key)
	}
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("decode reset response: %v", err)
		}
	}
	return resp.StatusCode, msg, raw
}

func resetManualFindClient(t *testing.T, id uint) model.Client {
	t.Helper()
	var row model.Client
	if err := database.GetDB().Where("id = ?", id).First(&row).Error; err != nil {
		t.Fatalf("reload reset client failed")
	}
	return row
}

func resetManualUsage(t *testing.T, clientID uint) model.ClientUsage {
	t.Helper()
	usage, err := database.LoadClientUsage(database.GetDB(), []uint{clientID})
	if err != nil {
		t.Fatalf("load reset usage failed")
	}
	return usage[clientID]
}

func resetManualAddTraffic(t *testing.T, clientID uint, up int64) {
	t.Helper()
	tx := database.GetDB().Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	if err := database.ApplyClientUsageDelta(tx, clientID, up, 0, 1700000000); err != nil {
		_ = tx.Rollback().Error
		t.Fatalf("add reset traffic failed")
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit reset traffic failed")
	}
}

func TestResetTrafficManualAuthKeylessAndIdempotency(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, adminToken, apiv2 := clientResourceServer(t)
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()
		prevLast := service.LastUpdate
		t.Cleanup(func() { service.LastUpdate = prevLast })

		operator2 := &model.User{Username: "operator2", Password: "unused-test-hash"}
		if err := db.Create(operator2).Error; err != nil {
			t.Fatalf("seed second operator: %v", err)
		}
		const operator2Token = "reset-manual-operator2-token-32chars"
		if err := db.Create(&model.Tokens{Token: operator2Token, Desc: "reset test operator2", UserId: operator2.Id}).Error; err != nil {
			t.Fatalf("seed second operator token: %v", err)
		}
		apiv2.ReloadTokens()

		client := &model.Client{Name: "reset-manual-api-client", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatalf("seed reset client: %v", err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
			t.Fatalf("seed reset usage: %v", err)
		}
		panel := loginClientResource(t, srv)

		// Keyless compatibility through both existing authentication paths:
		// each request resets once and there is no cross-request deduplication.
		status, msg, raw := resetManualHTTP(t, panel, srv.URL, "/api/resetTraffic", "", nil, true)
		if status != http.StatusOK || !msg.Success || msg.Msg != "resetTraffic" || msg.Obj != nil {
			t.Fatalf("panel keyless reset response status=%d success=%v msg=%q obj=%v raw=%s", status, msg.Success, msg.Msg, msg.Obj, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
			t.Fatalf("panel keyless reset usage = %+v", u)
		}
		resetManualAddTraffic(t, client.Id, 25)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, nil, false)
		if status != http.StatusOK || !msg.Success || msg.Msg != "resetTraffic" || msg.Obj != nil {
			t.Fatalf("token keyless reset response status=%d success=%v msg=%q obj=%v raw=%s", status, msg.Success, msg.Msg, msg.Obj, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 2 || u.BaseUp != 125 || u.TotalUp != 125 {
			t.Fatalf("token keyless reset usage = %+v", u)
		}

		// The same explicit key is bound to the real operator across both auth
		// mechanisms for admin: cookie then token replays the stored result.
		resetManualAddTraffic(t, client.Id, 5)
		dualKey := "dual-auth-shared-key"
		status, msg, raw = resetManualHTTP(t, panel, srv.URL, "/api/resetTraffic", "", &dualKey, true)
		if status != http.StatusOK || !msg.Success || msg.Msg != "resetTraffic" || msg.Obj != nil {
			t.Fatalf("panel keyed reset response status=%d success=%v msg=%q obj=%v raw=%s", status, msg.Success, msg.Msg, msg.Obj, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 3 || u.BaseUp != 130 || u.TotalUp != 130 {
			t.Fatalf("panel keyed reset usage = %+v", u)
		}
		resetManualAddTraffic(t, client.Id, 7)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &dualKey, false)
		if status != http.StatusOK || !msg.Success || msg.Msg != "resetTraffic" || msg.Obj != nil {
			t.Fatalf("token same-key replay response status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 3 || u.BaseUp != 130 || u.TotalUp != 137 {
			t.Fatalf("same-operator replay reset new traffic: %+v", u)
		}

		// A different operator using the same key has an isolated namespace and
		// executes its own reset; admin replaying afterwards still does nothing.
		sharedKey := "cross-operator-shared-key"
		resetManualAddTraffic(t, client.Id, 11)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &sharedKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("admin shared-key reset status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 4 || u.BaseUp != 148 || u.TotalUp != 148 {
			t.Fatalf("admin shared-key usage = %+v", u)
		}
		resetManualAddTraffic(t, client.Id, 19)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", operator2Token, &sharedKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("operator2 shared-key reset status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 5 || u.BaseUp != 167 || u.TotalUp != 167 {
			t.Fatalf("operator2 shared-key usage = %+v", u)
		}
		resetManualAddTraffic(t, client.Id, 23)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &sharedKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("admin shared-key replay status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 5 || u.BaseUp != 167 || u.TotalUp != 190 {
			t.Fatalf("cross-operator admin replay reset new traffic: %+v", u)
		}
		var rows []model.ClientIdempotency
		if err := db.Where("idem_key = ?", sharedKey).Order("actor_id ASC").Find(&rows).Error; err != nil {
			t.Fatalf("load cross-operator idempotency rows: %v", err)
		}
		if len(rows) != 2 || rows[0].ActorId == rows[1].ActorId || rows[0].Kind != "resetTraffic" || rows[1].Kind != "resetTraffic" {
			t.Fatalf("cross-operator idempotency isolation rows = %+v", rows)
		}

		// An explicitly supplied bad/empty key must fail, never fall back to a
		// keyless reset.
		emptyKey := ""
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &emptyKey, false)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "Idempotency-Key") {
			t.Fatalf("explicit empty key response status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 5 || u.BaseUp != 167 || u.TotalUp != 190 {
			t.Fatalf("explicit empty key fell back to reset: %+v", u)
		}

		// Cross-action isolation: a key committed for a client action cannot be
		// reused as a reset, and a reset key cannot be reused as a client action.
		clientActionKey := "cross-action-client-key"
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/"+strings.TrimSpace(resetManualIDText(client.Id))+"/actions", adminToken, clientActionKey, `{"action":"resetUsage","params":{}}`, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("client action setup status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 6 || u.BaseUp != 190 || u.TotalUp != 190 {
			t.Fatalf("client action setup usage = %+v", u)
		}
		resetManualAddTraffic(t, client.Id, 29)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &clientActionKey, false)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "already used with a different request") {
			t.Fatalf("reset with client-action key status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 6 || u.BaseUp != 190 || u.TotalUp != 219 {
			t.Fatalf("client-action key reused by reset mutated traffic: %+v", u)
		}

		resetKey := "cross-action-reset-key"
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &resetKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("reset setup for cross-action status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		resetManualAddTraffic(t, client.Id, 31)
		status, _, msg, raw = iv6Req(t, srv.Client(), http.MethodPost, srv.URL+"/apiv2/clients/"+strings.TrimSpace(resetManualIDText(client.Id))+"/actions", adminToken, resetKey, `{"action":"resetUsage","params":{}}`, false)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "already used with a different request") {
			t.Fatalf("client action with reset key status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 7 || u.BaseUp != 219 || u.TotalUp != 250 {
			t.Fatalf("reset key reused by client action mutated traffic: %+v", u)
		}
		var actionRows int64
		if err := db.Model(&model.ClientIdempotency{}).Where("actor_id = ? AND idem_key IN ?", clientResourceAdminID(t), []string{clientActionKey, resetKey}).Count(&actionRows).Error; err != nil {
			t.Fatalf("count cross-action idempotency rows: %v", err)
		}
		if actionRows != 2 {
			t.Fatalf("cross-action idempotency rows=%d, want 2", actionRows)
		}
	})
}

func resetManualIDText(v uint) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func clientResourceAdminID(t *testing.T) uint {
	t.Helper()
	var admin model.User
	if err := database.GetDB().Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatalf("load admin user: %v", err)
	}
	return admin.Id
}

func TestResetTrafficManualCommittedApplyFailureEnvelope(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, adminToken, apiv2 := clientResourceServer(t)
		apiv2.ReloadTokens()
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()
		prevLast := service.LastUpdate
		diagCore := core.NewCore()
		cfgSvc := service.NewConfigService(diagCore)
		t.Cleanup(func() {
			service.LastUpdate = prevLast
			if diagCore.IsRunning() {
				_ = cfgSvc.StopCore()
			}
			service.NewConfigService(nil)
		})
		if err := cfgSvc.SetMaintenance(true); err != nil {
			t.Fatalf("maintenance on: %v", err)
		}
		port := crpHTTPFreePort(t)
		payload, err := json.Marshal(map[string]any{
			"type": "vless", "tag": "manual-reset-fail-in", "enable": true,
			"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
			"listen": "127.0.0.1", "listen_port": port,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfgSvc.Save("inbounds", "new", payload, "", "admin", "panel.example"); err != nil {
			t.Fatalf("save valid reset inbound: %v", err)
		}
		var inbound model.Inbound
		if err := db.Where("tag = ?", "manual-reset-fail-in").First(&inbound).Error; err != nil {
			t.Fatalf("load reset inbound: %v", err)
		}
		const uuid = "61616161-6161-4161-8161-616161616099"
		client := &model.Client{
			Name: "reset-api-committed-fail", Enable: true,
			Config:   json.RawMessage(fmt.Sprintf(`{"vless":{"name":"reset-api-committed-fail","uuid":%q,"flow":""}}`, uuid)),
			Inbounds: json.RawMessage(fmt.Sprintf(`[%d]`, inbound.Id)),
			Links:    json.RawMessage(`[]`),
		}
		if err := db.Create(client).Error; err != nil {
			t.Fatalf("seed reset apply client: %v", err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id, Position: 0}).Error; err != nil {
			t.Fatalf("seed reset apply relation: %v", err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
			t.Fatalf("seed reset apply usage: %v", err)
		}
		if err := db.Model(&model.Client{}).Where("id = ?", client.Id).Update("enable", false).Error; err != nil {
			t.Fatalf("disable reset apply client: %v", err)
		}

		key := "reset-committed-apply-fail-key"
		status, msg, raw := resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &key, false)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "traffic reset committed") || !strings.Contains(msg.Msg, "RetryCoreApply") || !strings.Contains(msg.Msg, "do not reset") {
			t.Fatalf("committed apply failure reset envelope status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
			t.Fatalf("committed apply failure reset did not persist reset: %+v", u)
		}
		if got := resetManualFindClient(t, client.Id); !got.Enable {
			t.Fatalf("committed apply failure reset did not re-enable client")
		}
		var audits int64
		if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "reset").Count(&audits).Error; err != nil || audits != 1 {
			t.Fatalf("committed apply failure reset audits=%d err=%v", audits, err)
		}
		var idemRows int64
		if err := db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", key).Count(&idemRows).Error; err != nil || idemRows != 1 {
			t.Fatalf("committed apply failure reset idempotency rows=%d err=%v", idemRows, err)
		}

		resetManualAddTraffic(t, client.Id, 25)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &key, false)
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "traffic reset committed") || !strings.Contains(msg.Msg, "RetryCoreApply") {
			t.Fatalf("committed apply failure same-key replay envelope status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 125 {
			t.Fatalf("same-key replay after committed apply failure reset new traffic: %+v", u)
		}
	})
}

func resetManualHTTPKeys(t *testing.T, client *http.Client, srvURL, path, token string, keys []string, panel bool) (int, Msg, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srvURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	for _, key := range keys {
		req.Header.Add("Idempotency-Key", key)
	}
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s with keys: %v", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatalf("decode multi-key reset response: %v", err)
		}
	}
	return resp.StatusCode, msg, raw
}

func resetManualSeedSecondOperator(t *testing.T, db *gorm.DB, username, token string) *model.User {
	t.Helper()
	user := &model.User{Username: username, Password: "unused-test-hash"}
	if err := db.Create(user).Error; err != nil {
		t.Fatalf("seed reset operator %s: %v", username, err)
	}
	if err := db.Create(&model.Tokens{Token: token, Desc: "reset test " + username, UserId: user.Id}).Error; err != nil {
		t.Fatalf("seed reset operator token %s: %v", username, err)
	}
	return user
}

func TestResetTrafficManualMixedCredentialsUseRouteActor(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, adminToken, apiv2 := clientResourceServer(t)
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()
		prevLast := service.LastUpdate
		t.Cleanup(func() { service.LastUpdate = prevLast })
		adminID := clientResourceAdminID(t)
		const op2Token = "reset-mixed-operator2-token-32chars"
		op2 := resetManualSeedSecondOperator(t, db, "mixed-operator2", op2Token)
		apiv2.ReloadTokens()

		client := &model.Client{Name: "reset-mixed-auth-client", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatalf("seed mixed auth client: %v", err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
			t.Fatalf("seed mixed auth usage: %v", err)
		}
		panel := loginClientResource(t, srv)

		// APIv2 with a valid admin Cookie plus a different operator's valid Token
		// must bind the key to the Token subject verified by checkToken.
		mixedKey := "mixed-cookie-token-key"
		status, msg, raw := resetManualHTTP(t, panel, srv.URL, "/apiv2/resetTraffic", op2Token, &mixedKey, false)
		if status != http.StatusOK || !msg.Success || msg.Msg != "resetTraffic" {
			t.Fatalf("mixed-credential reset status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 100 {
			t.Fatalf("mixed-credential reset usage = %+v", u)
		}
		var rows []model.ClientIdempotency
		if err := db.Where("idem_key = ?", mixedKey).Find(&rows).Error; err != nil {
			t.Fatalf("load mixed-credential idempotency rows: %v", err)
		}
		if len(rows) != 1 || rows[0].ActorId != op2.Id || rows[0].ActorId == adminID {
			t.Fatalf("mixed-credential idempotency actor rows=%+v want actor=%d not admin=%d", rows, op2.Id, adminID)
		}

		// Admin's same key is a different operator namespace and must execute a
		// fresh reset, not replay the mixed request's stored result.
		resetManualAddTraffic(t, client.Id, 25)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &mixedKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("admin same-key after mixed reset status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 2 || u.BaseUp != 125 || u.TotalUp != 125 {
			t.Fatalf("admin same-key after mixed reset usage = %+v", u)
		}

		// Operator2's same key replays the original result and must not reset
		// traffic accumulated after it.
		resetManualAddTraffic(t, client.Id, 33)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", op2Token, &mixedKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("operator2 same-key replay status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 2 || u.BaseUp != 125 || u.TotalUp != 158 {
			t.Fatalf("operator2 same-key replay reset new traffic: %+v", u)
		}

		// The cookie-authenticated route uses only the login identity; a Token
		// header on that route is not trusted for idempotency ownership.
		loginKey := "login-cookie-token-key"
		resetManualAddTraffic(t, client.Id, 11)
		status, msg, raw = resetManualHTTP(t, panel, srv.URL, "/api/resetTraffic", op2Token, &loginKey, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("login-route mixed header reset status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 3 || u.BaseUp != 169 || u.TotalUp != 169 {
			t.Fatalf("login-route mixed header reset usage = %+v", u)
		}
		rows = nil
		if err := db.Where("idem_key = ?", loginKey).Find(&rows).Error; err != nil {
			t.Fatalf("load login-route idempotency rows: %v", err)
		}
		if len(rows) != 1 || rows[0].ActorId != adminID {
			t.Fatalf("login-route idempotency actor rows=%+v want admin=%d", rows, adminID)
		}
		resetManualAddTraffic(t, client.Id, 19)
		status, msg, raw = resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", op2Token, &loginKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("operator2 login-key reset status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		if u := resetManualUsage(t, client.Id); u.Cycle != 4 || u.BaseUp != 188 || u.TotalUp != 188 {
			t.Fatalf("operator2 login-key reset usage = %+v", u)
		}
	})
}

func TestResetTrafficManualMultipleIdempotencyHeadersRejected(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, adminToken, apiv2 := clientResourceServer(t)
		if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
			t.Fatalf("seed settings: %v", err)
		}
		db := database.GetDB()
		prevLast := service.LastUpdate
		t.Cleanup(func() { service.LastUpdate = prevLast })
		apiv2.ReloadTokens()
		client := &model.Client{Name: "reset-multi-header-client", Enable: true, Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(client).Error; err != nil {
			t.Fatalf("seed multi-header client: %v", err)
		}
		if err := db.Create(&model.ClientUsage{ClientId: client.Id, TotalUp: 100, TotalDown: 0, BaseUp: 0, BaseDown: 0, OnlineAt: 1700, Cycle: 0}).Error; err != nil {
			t.Fatalf("seed multi-header usage: %v", err)
		}
		panel := loginClientResource(t, srv)

		// A valid single-header reset gives us an existing key to reuse in the
		// duplicate/conflicting header checks.
		existingKey := "existing-reset-key"
		status, msg, raw := resetManualHTTP(t, srv.Client(), srv.URL, "/apiv2/resetTraffic", adminToken, &existingKey, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("single-key setup reset status=%d success=%v raw=%s", status, msg.Success, raw)
		}
		resetManualAddTraffic(t, client.Id, 25)

		cases := []struct {
			name   string
			path   string
			token  string
			panel  bool
			client *http.Client
			keys   []string
		}{
			{"token duplicate same values", "/apiv2/resetTraffic", adminToken, false, srv.Client(), []string{"dup-key", "dup-key"}},
			{"token conflicting values", "/apiv2/resetTraffic", adminToken, false, srv.Client(), []string{"first-key", "second-key"}},
			{"token duplicate existing key", "/apiv2/resetTraffic", adminToken, false, srv.Client(), []string{existingKey, existingKey}},
			{"panel duplicate values", "/api/resetTraffic", "", true, panel, []string{"panel-dup-key", "panel-dup-key"}},
			{"panel conflicting values", "/api/resetTraffic", "", true, panel, []string{"panel-first-key", "panel-second-key"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				status, msg, raw := resetManualHTTPKeys(t, tc.client, srv.URL, tc.path, tc.token, tc.keys, tc.panel)
				if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "Idempotency-Key") {
					t.Fatalf("multi-key response status=%d success=%v msg=%q raw=%s", status, msg.Success, msg.Msg, raw)
				}
				if u := resetManualUsage(t, client.Id); u.Cycle != 1 || u.BaseUp != 100 || u.TotalUp != 125 {
					t.Fatalf("multi-key rejection mutated traffic: %+v", u)
				}
				var count int64
				if err := db.Model(&model.ClientIdempotency{}).Where("idem_key IN ?", tc.keys).Count(&count).Error; err != nil {
					t.Fatalf("count multi-key idempotency rows: %v", err)
				}
				wantRows := int64(0)
				if tc.keys[0] == existingKey {
					wantRows = 1
				}
				if count != wantRows {
					t.Fatalf("multi-key rejection idempotency rows=%d, want %d", count, wantRows)
				}
			})
		}
	})
}
