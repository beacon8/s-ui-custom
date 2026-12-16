package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func idemHeaderRequest(t *testing.T, client *http.Client, method, target, token string, idemValues []string, body string, panel bool) (int, Msg) {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	for _, value := range idemValues {
		req.Header.Add("Idempotency-Key", value)
	}
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("header request failed: %s %s", method, req.URL.Path)
	}
	defer resp.Body.Close()
	var msg Msg
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatalf("decode header response: %v", err)
	}
	return resp.StatusCode, msg
}

func idemHeaderErrorShape(t *testing.T, msg Msg) (code, field string) {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatalf("marshal error obj: %v", err)
	}
	var shape struct {
		Code  string `json:"code"`
		Field string `json:"field"`
	}
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatalf("decode error obj: %v", err)
	}
	return shape.Code, shape.Field
}

type idemClientState struct {
	Client      model.Client
	Usage       model.ClientUsage
	Idempotency int64
	Changes     int64
}

func idemClientStateNow(t *testing.T, db *gorm.DB, clientID uint) idemClientState {
	t.Helper()
	var state idemClientState
	if err := db.First(&state.Client, clientID).Error; err != nil {
		t.Fatalf("load client state: %v", err)
	}
	if err := db.Where("client_id = ?", clientID).First(&state.Usage).Error; err != nil {
		t.Fatalf("load client usage state: %v", err)
	}
	if err := db.Model(&model.ClientIdempotency{}).Count(&state.Idempotency).Error; err != nil {
		t.Fatalf("count idempotency rows: %v", err)
	}
	if err := db.Model(&model.Changes{}).Count(&state.Changes).Error; err != nil {
		t.Fatalf("count change rows: %v", err)
	}
	return state
}

func idemIdempotencyCount(t *testing.T, db *gorm.DB, key string) int64 {
	t.Helper()
	var count int64
	if err := db.Model(&model.ClientIdempotency{}).Where("idem_key = ?", key).Count(&count).Error; err != nil {
		t.Fatalf("count idempotency key rows: %v", err)
	}
	return count
}

func TestIdempotencyHeaderMultiValueRejectedDualAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		client := &model.Client{Name: "hdr-client", Enable: true, Config: json.RawMessage(`{}`), Up: 17, Down: 23}
		if err := db.Create(client).Error; err != nil {
			t.Fatal(err)
		}
		usage := &model.ClientUsage{ClientId: client.Id, TotalUp: 40, TotalDown: 60, BaseUp: 5, BaseDown: 7, Cycle: 1}
		if err := db.Create(usage).Error; err != nil {
			t.Fatal(err)
		}
		panel := loginClientResource(t, srv)
		auths := []struct {
			name   string
			client *http.Client
			base   string
			token  string
			panel  bool
		}{
			{"panel", panel, srv.URL + "/api", "", true},
			{"token", srv.Client(), srv.URL + "/apiv2", token, false},
		}
		duplicateCases := [][]string{
			{"hdr-same", "hdr-same"},
			{"hdr-first", "hdr-second"},
			{"", "hdr-empty-second"},
			{"hdr-empty-first", ""},
			{"", ""},
		}
		actionBody := `{"action":"resetUsage","params":{}}`
		batchBody := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"must-not-write"}}`, client.Id)

		for _, auth := range auths {
			before := idemClientStateNow(t, db, client.Id)
			for idx, values := range duplicateCases {
				status, msg := idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+fmt.Sprintf("/clients/%d/actions", client.Id), auth.token, values, actionBody, auth.panel)
				if status != http.StatusOK || msg.Success {
					t.Fatalf("%s action duplicate case %d was not rejected with client envelope status=%d success=%v", auth.name, idx, status, msg.Success)
				}
				if code, field := idemHeaderErrorShape(t, msg); code != "INVALID_IDEMPOTENCY_KEY" || field != "Idempotency-Key" {
					t.Fatalf("%s action duplicate case %d error code=%s field=%s", auth.name, idx, code, field)
				}
				status, msg = idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+"/clients/batch", auth.token, values, batchBody, auth.panel)
				if status != http.StatusOK || msg.Success {
					t.Fatalf("%s batch duplicate case %d was not rejected with client envelope status=%d success=%v", auth.name, idx, status, msg.Success)
				}
				if code, field := idemHeaderErrorShape(t, msg); code != "INVALID_IDEMPOTENCY_KEY" || field != "Idempotency-Key" {
					t.Fatalf("%s batch duplicate case %d error code=%s field=%s", auth.name, idx, code, field)
				}
			}
			if after := idemClientStateNow(t, db, client.Id); !reflect.DeepEqual(before, after) {
				t.Fatalf("%s duplicate headers changed persisted state", auth.name)
			}
			for label, body := range map[string]string{"action": actionBody, "batch": batchBody} {
				path := fmt.Sprintf("/clients/%d/actions", client.Id)
				if label == "batch" {
					path = "/clients/batch"
				}
				status, msg := idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+path, auth.token, nil, body, auth.panel)
				if status != http.StatusOK || msg.Success {
					t.Fatalf("%s %s missing key envelope changed status=%d success=%v", auth.name, label, status, msg.Success)
				}
				if code, _ := idemHeaderErrorShape(t, msg); code != "IDEMPOTENCY_KEY_REQUIRED" {
					t.Fatalf("%s %s missing key code=%s", auth.name, label, code)
				}
			}
			if after := idemClientStateNow(t, db, client.Id); !reflect.DeepEqual(before, after) {
				t.Fatalf("%s missing-key requests changed persisted state", auth.name)
			}

			// Single-key action and replay: existing semantics and one stored result.
			actionKey := "hdr-single:action," + auth.name
			status, msg := idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+fmt.Sprintf("/clients/%d/actions", client.Id), auth.token, []string{actionKey}, actionBody, auth.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s single-key action failed status=%d code=%s", auth.name, status, func() string { code, _ := idemHeaderErrorShape(t, msg); return code }())
			}
			afterAction := idemClientStateNow(t, db, client.Id)
			if afterAction.Usage.Cycle != before.Usage.Cycle+1 || idemIdempotencyCount(t, db, actionKey) != 1 {
				t.Fatalf("%s single-key action did not apply once cycle=%d idem=%d", auth.name, afterAction.Usage.Cycle, idemIdempotencyCount(t, db, actionKey))
			}
			status, msg = idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+fmt.Sprintf("/clients/%d/actions", client.Id), auth.token, []string{actionKey}, actionBody, auth.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s single-key action replay failed status=%d", auth.name, status)
			}
			if afterReplay := idemClientStateNow(t, db, client.Id); !reflect.DeepEqual(afterAction, afterReplay) {
				t.Fatalf("%s single-key action replay changed state", auth.name)
			}

			// Single-key batch, replay, and same-key different-payload conflict.
			batchKey := "hdr-single-batch-" + auth.name
			remark := "hdr-single-ok-" + auth.name
			batchOK := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":%q}}`, client.Id, remark)
			status, msg = idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+"/clients/batch", auth.token, []string{batchKey}, batchOK, auth.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s single-key batch failed status=%d", auth.name, status)
			}
			afterBatch := idemClientStateNow(t, db, client.Id)
			if afterBatch.Client.Remark != remark || idemIdempotencyCount(t, db, batchKey) != 1 {
				t.Fatalf("%s single-key batch state mismatch remark=%q idem=%d", auth.name, afterBatch.Client.Remark, idemIdempotencyCount(t, db, batchKey))
			}
			status, msg = idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+"/clients/batch", auth.token, []string{batchKey}, batchOK, auth.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("%s single-key batch replay failed status=%d", auth.name, status)
			}
			if afterReplay := idemClientStateNow(t, db, client.Id); !reflect.DeepEqual(afterBatch, afterReplay) {
				t.Fatalf("%s single-key batch replay changed state", auth.name)
			}
			conflictBody := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"hdr-conflict"}}`, client.Id)
			status, msg = idemHeaderRequest(t, auth.client, http.MethodPost, auth.base+"/clients/batch", auth.token, []string{batchKey}, conflictBody, auth.panel)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("%s single-key batch conflict was not rejected status=%d success=%v", auth.name, status, msg.Success)
			}
			if code, _ := idemHeaderErrorShape(t, msg); code != "IDEMPOTENCY_CONFLICT" {
				t.Fatalf("%s single-key batch conflict code=%s", auth.name, code)
			}
			if afterConflict := idemClientStateNow(t, db, client.Id); !reflect.DeepEqual(afterBatch, afterConflict) {
				t.Fatalf("%s single-key batch conflict changed state", auth.name)
			}
		}
	})
}

func importIdemHeaderRequest(t *testing.T, client *http.Client, base, token string, idemValues []string, body []byte, panel bool) (int, Msg) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/importClientNodes", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Token", token)
	}
	for _, value := range idemValues {
		req.Header.Add("Idempotency-Key", value)
	}
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("import header request failed")
	}
	defer resp.Body.Close()
	var msg Msg
	if err := json.NewDecoder(resp.Body).Decode(&msg); err != nil {
		t.Fatalf("decode import header response: %v", err)
	}
	return resp.StatusCode, msg
}

func TestImportIdempotencyHeaderMultiValueRejectedDualAuthDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		env := importHTTPNewEnv(t)
		if err := env.svc.StopCore(); err != nil {
			t.Fatalf("stop owned core for pending import fixture: %v", err)
		}
		panel := importHTTPLogin(t, env.srv, "admin", "admin")
		token := env.adminToken
		body := importHTTPImportBody(env.inbound.Id, "HDRDUP", "192.0.2.10:1080:header-user:header-pass")
		auths := []struct {
			name   string
			client *http.Client
			base   string
			token  string
			panel  bool
		}{
			{"panel", panel, env.srv.URL + "/api", "", true},
			{"token", env.srv.Client(), env.srv.URL + "/apiv2", token, false},
		}
		duplicateCases := [][]string{
			{"imp-same", "imp-same"},
			{"imp-first", "imp-second"},
			{"", "imp-empty-second"},
			{"imp-empty-first", ""},
			{"", ""},
		}
		before := importHTTPSnapshotNow(t, env.db)
		for _, auth := range auths {
			for idx, values := range duplicateCases {
				status, msg := importIdemHeaderRequest(t, auth.client, auth.base, auth.token, values, body, auth.panel)
				if status != http.StatusBadRequest || msg.Success {
					t.Fatalf("%s import duplicate case %d was not rejected with import envelope status=%d success=%v", auth.name, idx, status, msg.Success)
				}
				if code := importHTTPObjCode(t, msg); code != "BAD_REQUEST" {
					t.Fatalf("%s import duplicate case %d error code=%s", auth.name, idx, code)
				}
			}
		}
		importHTTPAssertSnapshotEqual(t, "duplicate import headers", before, importHTTPSnapshotNow(t, env.db))

		// Normal no-key import, single-key create/replay and conflict still behave as before.
		noKeyBody := importHTTPImportBody(env.inbound.Id, "HDRNOKEY", "192.0.2.11:1080:header-user:header-pass")
		status, msg, raw := importHTTPDo(t, panel, http.MethodPost, env.srv.URL+"/api/importClientNodes", "", "", noKeyBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel no-key import failed status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertNoSecret(t, "panel no-key import", raw, "header-pass")

		singleBody := importHTTPImportBody(env.inbound.Id, "HDRSINGLE", "192.0.2.12:1080:header-user:header-pass")
		singleKey := "import-hdr-single-panel"
		status, msg = importIdemHeaderRequest(t, panel, env.srv.URL+"/api", "", []string{singleKey}, singleBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel single-key import failed status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		created := importHTTPDecodeResult(t, msg)
		if created.BatchID == "" || created.Replayed {
			t.Fatal("panel single-key import missing fresh batch result")
		}
		status, msg = importIdemHeaderRequest(t, panel, env.srv.URL+"/api", "", []string{singleKey}, singleBody, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel single-key import replay failed status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		replayed := importHTTPDecodeResult(t, msg)
		if replayed.BatchID != created.BatchID || !replayed.Replayed {
			t.Fatal("panel single-key import replay did not return stored batch")
		}
		var batches int64
		env.db.Model(&model.ImportBatch{}).Where("idem_key = ?", singleKey).Count(&batches)
		if batches != 1 {
			t.Fatalf("panel single-key import stored batches=%d", batches)
		}
		conflictBody := importHTTPImportBody(env.inbound.Id, "HDRCONFLICT", "192.0.2.13:1080:header-user:header-pass")
		status, msg = importIdemHeaderRequest(t, panel, env.srv.URL+"/api", "", []string{singleKey}, conflictBody, true)
		if status != http.StatusConflict || msg.Success || importHTTPObjCode(t, msg) != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("panel single-key import conflict status=%d code=%s", status, importHTTPObjCode(t, msg))
		}

		tokenBody := importHTTPImportBody(env.inbound.Id, "HDRTOKEN", "192.0.2.14:1080:header-user:header-pass")
		tokenKey := "import-hdr-single-token"
		status, msg = importIdemHeaderRequest(t, env.srv.Client(), env.srv.URL+"/apiv2", token, []string{tokenKey}, tokenBody, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token single-key import failed status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		tokenCreated := importHTTPDecodeResult(t, msg)
		status, msg = importIdemHeaderRequest(t, env.srv.Client(), env.srv.URL+"/apiv2", token, []string{tokenKey}, tokenBody, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token single-key import replay failed status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		tokenReplayed := importHTTPDecodeResult(t, msg)
		if tokenReplayed.BatchID != tokenCreated.BatchID || !tokenReplayed.Replayed {
			t.Fatal("token single-key import replay did not return stored batch")
		}
	})
}
