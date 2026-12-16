package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alireza0/s-ui/core"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

const importHTTPSecretPassword = "import-http-secret-pass-7c2b"

type importHTTPCoreStatus struct {
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	Error        string `json:"error,omitempty"`
	At           int64  `json:"at,omitempty"`
	ApplyVersion uint64 `json:"applyVersion,omitempty"`
}

type importHTTPItemView struct {
	Index            int    `json:"index"`
	Line             int    `json:"line,omitempty"`
	ClientID         uint   `json:"clientId"`
	ClientName       string `json:"clientName"`
	OutboundTag      string `json:"outboundTag"`
	Protocol         string `json:"protocol"`
	Address          string `json:"address"`
	SubscriptionID   string `json:"subscriptionId,omitempty"`
	SubscriptionLink string `json:"subscriptionLink,omitempty"`
}

type importHTTPResultView struct {
	BatchID           string               `json:"batchId"`
	BatchStatus       string               `json:"batchStatus,omitempty"`
	Prefix            string               `json:"prefix"`
	Group             string               `json:"group"`
	Count             int                  `json:"count"`
	Items             []importHTTPItemView `json:"items"`
	GroupSubscription struct {
		SubscriptionID string `json:"subscriptionId,omitempty"`
		Name           string `json:"name,omitempty"`
		Link           string `json:"link,omitempty"`
	} `json:"groupSubscription,omitempty"`
	Core     importHTTPCoreStatus `json:"core"`
	Valid    bool                 `json:"valid"`
	Replayed bool                 `json:"replayed,omitempty"`
	DryRun   bool                 `json:"dryRun"`
}

type importHTTPBatchView struct {
	BatchID string                `json:"batchId"`
	Actor   string                `json:"actor"`
	Group   string                `json:"group"`
	Count   int                   `json:"count"`
	Status  string                `json:"status"`
	Core    importHTTPCoreStatus  `json:"core"`
	Result  *importHTTPResultView `json:"result,omitempty"`
}

type importHTTPEnv struct {
	srv        *httptest.Server
	db         *gorm.DB
	svc        *service.ConfigService
	diagCore   *core.Core
	inbound    model.Inbound
	adminToken string
	apiv2      *APIv2Handler
}

type importHTTPSnapshot struct {
	Clients        int64
	Outbounds      int64
	ClientInbounds int64
	ClientUsage    int64
	Bindings       int64
	Groups         int64
	Members        int64
	Batches        int64
	Changes        int64
	ImportAudits   int64
	CorePending    int
	CoreVersion    uint64
	CoreApplied    uint64
	LastUpdate     int64
}

func importHTTPFreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve random loopback port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("release random loopback port: %v", err)
	}
	return port
}

func importHTTPCount(t *testing.T, db *gorm.DB, value any) int64 {
	t.Helper()
	var n int64
	if err := db.Model(value).Count(&n).Error; err != nil {
		t.Fatalf("count fixture rows: %v", err)
	}
	return n
}

func importHTTPSnapshotNow(t *testing.T, db *gorm.DB) importHTTPSnapshot {
	t.Helper()
	var snap importHTTPSnapshot
	snap.Clients = importHTTPCount(t, db, &model.Client{})
	snap.Outbounds = importHTTPCount(t, db, &model.Outbound{})
	snap.ClientInbounds = importHTTPCount(t, db, &model.ClientInbound{})
	snap.ClientUsage = importHTTPCount(t, db, &model.ClientUsage{})
	snap.Bindings = importHTTPCount(t, db, &model.ClientEgressBinding{})
	snap.Groups = importHTTPCount(t, db, &model.SubscriptionGroup{})
	snap.Members = importHTTPCount(t, db, &model.SubscriptionMember{})
	snap.Batches = importHTTPCount(t, db, &model.ImportBatch{})
	snap.Changes = importHTTPCount(t, db, &model.Changes{})
	if err := db.Model(&model.Changes{}).Where("key = ? AND action = ?", "clients", "import").Count(&snap.ImportAudits).Error; err != nil {
		t.Fatalf("count import audits: %v", err)
	}
	pending, version, applied, err := service.CoreApplyPending()
	if err != nil {
		t.Fatalf("read core apply state: %v", err)
	}
	snap.CorePending, snap.CoreVersion, snap.CoreApplied = pending, version, applied
	snap.LastUpdate = atomic.LoadInt64(&service.LastUpdate)
	return snap
}

func importHTTPAssertSnapshotEqual(t *testing.T, label string, want, got importHTTPSnapshot) {
	t.Helper()
	if want != got {
		t.Fatalf("%s changed persisted state: want counts/version %+v, got %+v", label, want, got)
	}
}

func importHTTPLogin(t *testing.T, srv *httptest.Server, user, pass string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	form := url.Values{"user": {user}, "pass": {pass}}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/login", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("login request failed for %s: %v", user, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status for %s = %d", user, resp.StatusCode)
	}
	var body Msg
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || !body.Success {
		t.Fatalf("real login failed for %s", user)
	}
	return client
}

func importHTTPDo(t *testing.T, client *http.Client, method, target, token, idemKey string, body []byte, panel bool) (int, Msg, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	_ = json.Unmarshal(raw, &msg)
	return resp.StatusCode, msg, raw
}

func importHTTPObjCode(t *testing.T, msg Msg) string {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal(err)
	}
	var obj struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("decode error object: %v", err)
	}
	return obj.Code
}

func importHTTPDecodeResult(t *testing.T, msg Msg) importHTTPResultView {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal(err)
	}
	var result importHTTPResultView
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decode import result: %v", err)
	}
	return result
}

func importHTTPDecodeView(t *testing.T, msg Msg) importHTTPBatchView {
	t.Helper()
	raw, err := json.Marshal(msg.Obj)
	if err != nil {
		t.Fatal(err)
	}
	var view importHTTPBatchView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode import batch view: %v", err)
	}
	return view
}

func importHTTPAssertNoSecret(t *testing.T, label string, raw []byte, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s exposed a redacted request credential", label)
		}
	}
}

func importHTTPImportBody(inboundID uint, prefix string, rawNodes ...string) []byte {
	nodes := make([]map[string]any, 0, len(rawNodes))
	for i, raw := range rawNodes {
		nodes = append(nodes, map[string]any{"raw": raw, "line": i + 1})
	}
	body, _ := json.Marshal(map[string]any{
		"prefix":     prefix,
		"startId":    1,
		"idWidth":    3,
		"inboundIds": []uint{inboundID},
		"clientDefaults": map[string]any{
			"enable": true, "volumeGiB": 1, "maxConns": 4, "downMbps": 10,
		},
		"nodes": nodes,
	})
	return body
}

func importHTTPNewEnv(t *testing.T) *importHTTPEnv {
	t.Helper()
	srv, token, apiv2 := clientResourceServer(t)
	if _, err := (&service.SettingService{}).GetAllSetting(); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	db := database.GetDB()
	diagCore := core.NewCore()
	svc := service.NewConfigService(diagCore)
	t.Cleanup(func() {
		if diagCore.IsRunning() {
			_ = svc.StopCore()
		}
		service.NewConfigService(nil)
	})
	if err := svc.SetMaintenance(true); err != nil {
		t.Fatalf("enter maintenance for fixture: %v", err)
	}
	if err := db.Model(&model.Setting{}).Where("key = ?", "config").
		Update("value", `{"route":{"final":"direct","rules":[{"action":"sniff"}]}}`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("tag = ?", "direct").FirstOrCreate(&model.Outbound{Type: "direct", Tag: "direct", Options: json.RawMessage(`{}`)}).Error; err != nil {
		t.Fatal(err)
	}
	port := importHTTPFreeLoopbackPort(t)
	payload, err := json.Marshal(map[string]any{
		"type": "vless", "tag": "import-http-in", "enable": true,
		"addrs": []any{}, "out_json": map[string]any{"server": "panel.example"},
		"listen": "127.0.0.1", "listen_port": port,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Save("inbounds", "new", payload, "", "admin", "panel.example"); err != nil {
		t.Fatalf("save isolated loopback inbound: %v", err)
	}
	var inbound model.Inbound
	if err := db.Where("tag = ?", "import-http-in").First(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	// Start the owned real core once so the inbound baseline apply is settled;
	// every listener is loopback-only on the random port allocated above.
	if err := svc.SetMaintenance(false); err != nil {
		t.Fatalf("start isolated loopback core: %v", err)
	}
	if !diagCore.IsRunning() {
		t.Fatal("real owned core did not start")
	}
	pending, version, applied, err := service.CoreApplyPending()
	if err != nil {
		t.Fatalf("read baseline core apply state: %v", err)
	}
	if pending != 0 || applied < version {
		t.Fatalf("baseline core apply state not settled: pending=%d version=%d applied=%d", pending, version, applied)
	}
	return &importHTTPEnv{srv: srv, db: db, svc: svc, diagCore: diagCore, inbound: inbound, adminToken: token, apiv2: apiv2}
}

func TestImportHTTPOnlineHotApplyBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		env := importHTTPNewEnv(t)
		if !env.diagCore.IsRunning() {
			t.Fatal("fixture core not running")
		}
		panel := importHTTPLogin(t, env.srv, "admin", "admin")
		boxBefore := env.diagCore.GetInstance()
		before := importHTTPSnapshotNow(t, env.db)
		body := importHTTPImportBody(env.inbound.Id, "ONL", "192.0.2.10:1080:import-http-upstream-user:"+importHTTPSecretPassword)
		status, msg, raw := importHTTPDo(t, panel, http.MethodPost, env.srv.URL+"/api/importClientNodes", "", "import-http-online-panel-key", body, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel online import status=%d code=%s raw=%s", status, importHTTPObjCode(t, msg), raw)
		}
		importHTTPAssertNoSecret(t, "panel online import", raw, importHTTPSecretPassword)
		res := importHTTPDecodeResult(t, msg)
		if res.Core.Status != "applied" || res.Count != 1 {
			t.Fatalf("panel online import result = %+v", res)
		}
		if !env.diagCore.IsRunning() || env.diagCore.GetInstance() != boxBefore {
			t.Fatal("panel online import restarted or replaced the owned core")
		}
		afterPanel := importHTTPSnapshotNow(t, env.db)
		if afterPanel.Clients != before.Clients+1 || afterPanel.Outbounds != before.Outbounds+1 || afterPanel.Bindings != before.Bindings+1 {
			t.Fatalf("panel online import rows before=%+v after=%+v", before, afterPanel)
		}
		tokenBody := importHTTPImportBody(env.inbound.Id, "TKN", "192.0.2.11:1080:import-http-upstream-user:"+importHTTPSecretPassword)
		status, msg, raw = importHTTPDo(t, env.srv.Client(), http.MethodPost, env.srv.URL+"/apiv2/importClientNodes", env.adminToken, "import-http-online-token-key", tokenBody, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token online import status=%d code=%s raw=%s", status, importHTTPObjCode(t, msg), raw)
		}
		importHTTPAssertNoSecret(t, "token online import", raw, importHTTPSecretPassword)
		res2 := importHTTPDecodeResult(t, msg)
		if res2.Core.Status != "applied" || res2.Count != 1 {
			t.Fatalf("token online import result = %+v", res2)
		}
		if !env.diagCore.IsRunning() || env.diagCore.GetInstance() != boxBefore {
			t.Fatal("token online import restarted or replaced the owned core")
		}
	})
}

func TestImportHTTPStoppedAuthReplayGetReapplyDualBackend(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		env := importHTTPNewEnv(t)
		if err := env.svc.StopCore(); err != nil {
			t.Fatalf("stop owned core for pending import: %v", err)
		}
		if env.diagCore.IsRunning() {
			t.Fatal("owned core still running after StopCore")
		}
		body := importHTTPImportBody(env.inbound.Id, "HTTPA",
			"192.0.2.10:1080:import-http-upstream-user:"+importHTTPSecretPassword,
			"192.0.2.11:1080:import-http-upstream-user:"+importHTTPSecretPassword,
		)
		baseline := importHTTPSnapshotNow(t, env.db)

		// Each route family authenticates independently before business handling.
		anon := &http.Client{}
		for _, tc := range []struct {
			panel  bool
			method string
			path   string
			body   []byte
		}{
			{true, http.MethodPost, "/api/importClientNodes", body},
			{true, http.MethodPost, "/api/reapplyImportBatch", []byte(`{"batchId":"missing"}`)},
			{true, http.MethodGet, "/api/importBatch?batchId=missing", nil},
			{false, http.MethodPost, "/apiv2/importClientNodes", body},
			{false, http.MethodPost, "/apiv2/reapplyImportBatch", []byte(`{"batchId":"missing"}`)},
			{false, http.MethodGet, "/apiv2/importBatch?batchId=missing", nil},
		} {
			status, msg, _ := importHTTPDo(t, anon, tc.method, env.srv.URL+tc.path, "", "", tc.body, tc.panel)
			if status != http.StatusUnauthorized || msg.Success {
				t.Fatalf("anonymous %s %s status=%d, want 401", tc.method, tc.path, status)
			}
		}
		importHTTPAssertSnapshotEqual(t, "anonymous import calls", baseline, importHTTPSnapshotNow(t, env.db))

		panel := importHTTPLogin(t, env.srv, "admin", "admin")
		token := env.adminToken

		// Stopped core (maintenance off) commits a pending positive-version batch.
		status, msg, raw := importHTTPDo(t, panel, http.MethodPost, env.srv.URL+"/api/importClientNodes", "", "import-http-panel-key", body, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("stopped panel import status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertNoSecret(t, "panel import create", raw, importHTTPSecretPassword)
		result := importHTTPDecodeResult(t, msg)
		if result.BatchID == "" || result.Prefix != "HTTPA" || result.Count != 2 || len(result.Items) != 2 ||
			result.Core.Status != "pending" || result.Core.ApplyVersion == 0 || result.Core.ApplyVersion <= baseline.CoreVersion ||
			result.BatchStatus != "committed" || result.Replayed {
			t.Fatalf("stopped import result mismatch: batch=%v prefix=%q count=%d core=%+v batchStatus=%q",
				result.BatchID != "", result.Prefix, result.Count, result.Core, result.BatchStatus)
		}
		version := result.Core.ApplyVersion
		batchID := result.BatchID
		clientIDs := []uint{result.Items[0].ClientID, result.Items[1].ClientID}
		clientNames := []string{result.Items[0].ClientName, result.Items[1].ClientName}
		outTags := []string{result.Items[0].OutboundTag, result.Items[1].OutboundTag}
		subIDs := []string{result.Items[0].SubscriptionID, result.Items[1].SubscriptionID}
		groupSubID := result.GroupSubscription.SubscriptionID
		if clientIDs[0] == 0 || clientIDs[1] == 0 || clientIDs[0] == clientIDs[1] || subIDs[0] == "" || subIDs[1] == "" || groupSubID == "" {
			t.Fatal("import response missing stable client/binding/subscription identities")
		}
		if result.Items[0].SubscriptionLink == "" || result.Items[1].SubscriptionLink == "" || result.GroupSubscription.Link == "" {
			t.Fatal("authorized create response missing subscription links")
		}
		// Verify persisted batch actor/result and stable business rows.
		var batchRow model.ImportBatch
		if err := env.db.Where("batch_id = ?", batchID).First(&batchRow).Error; err != nil {
			t.Fatal(err)
		}
		if batchRow.Actor != "admin" || batchRow.IdemKey != "import-http-panel-key" || batchRow.Status != "committed" || batchRow.Count != 2 {
			t.Fatalf("stored batch contract mismatch: actor=%q status=%q count=%d", batchRow.Actor, batchRow.Status, batchRow.Count)
		}
		var storedRes importHTTPResultView
		if err := json.Unmarshal([]byte(batchRow.Result), &storedRes); err != nil || storedRes.Core.ApplyVersion != version {
			t.Fatal("stored batch result missing predicted apply version")
		}
		var clients []model.Client
		if err := env.db.Where("id IN ?", clientIDs).Order("id").Find(&clients).Error; err != nil || len(clients) != 2 {
			t.Fatalf("persisted imported clients count=%d", len(clients))
		}
		for i, c := range clients {
			if c.Name != clientNames[i] {
				t.Fatalf("persisted client name mismatch at %d", i)
			}
			var binding model.ClientEgressBinding
			if err := env.db.Where("client_id = ?", c.Id).First(&binding).Error; err != nil {
				t.Fatal(err)
			}
			var outbound model.Outbound
			if err := env.db.First(&outbound, binding.OutboundId).Error; err != nil || outbound.Tag != outTags[i] {
				t.Fatalf("persisted binding outbound mismatch at %d", i)
			}
		}
		afterImport := importHTTPSnapshotNow(t, env.db)
		if afterImport.Clients != baseline.Clients+2 || afterImport.Outbounds != baseline.Outbounds+2 ||
			afterImport.ClientInbounds != baseline.ClientInbounds+2 || afterImport.Bindings != baseline.Bindings+2 ||
			afterImport.Groups != baseline.Groups+1 || afterImport.Members != baseline.Members+2 ||
			afterImport.Batches != baseline.Batches+1 || afterImport.ImportAudits != baseline.ImportAudits+1 ||
			afterImport.CorePending != 1 || afterImport.CoreVersion != version || afterImport.CoreApplied >= version {
			t.Fatalf("stopped import persisted state mismatch: before=%+v after=%+v", baseline, afterImport)
		}

		// Same actor same-key replay through panel cookie returns the same
		// batch/identities without adding audit, version, or business rows.
		status, msg, raw = importHTTPDo(t, panel, http.MethodPost, env.srv.URL+"/api/importClientNodes", "", "import-http-panel-key", body, true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel replay status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertNoSecret(t, "panel import replay", raw, importHTTPSecretPassword)
		replay := importHTTPDecodeResult(t, msg)
		if !replay.Replayed || replay.BatchID != batchID || replay.Core.Status != "pending" || replay.Core.ApplyVersion != version ||
			len(replay.Items) != 2 || replay.Items[0].ClientID != clientIDs[0] || replay.Items[1].ClientID != clientIDs[1] ||
			replay.Items[0].SubscriptionID != subIDs[0] || replay.Items[1].SubscriptionID != subIDs[1] ||
			replay.GroupSubscription.SubscriptionID != groupSubID ||
			replay.Items[0].SubscriptionLink != result.Items[0].SubscriptionLink ||
			replay.Items[1].SubscriptionLink != result.Items[1].SubscriptionLink ||
			replay.GroupSubscription.Link != result.GroupSubscription.Link {
			t.Fatal("panel replay changed batch/client/binding/subscription identity or version")
		}
		importHTTPAssertSnapshotEqual(t, "panel same-key replay", afterImport, importHTTPSnapshotNow(t, env.db))

		// Same actor (admin username via real DB token + ReloadTokens) on the
		// token route replays the same batch read-only.
		status, msg, raw = importHTTPDo(t, env.srv.Client(), http.MethodPost, env.srv.URL+"/apiv2/importClientNodes", token, "import-http-panel-key", body, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token same-actor replay status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertNoSecret(t, "token import replay", raw, importHTTPSecretPassword)
		tokenReplay := importHTTPDecodeResult(t, msg)
		if !tokenReplay.Replayed || tokenReplay.BatchID != batchID || tokenReplay.Core.ApplyVersion != version ||
			tokenReplay.Items[0].ClientID != clientIDs[0] || tokenReplay.Items[1].ClientID != clientIDs[1] {
			t.Fatal("token same-actor replay changed batch identity")
		}
		importHTTPAssertSnapshotEqual(t, "token same-actor replay", afterImport, importHTTPSnapshotNow(t, env.db))

		// Same actor same key different payload is a conflict with no writes.
		conflictBody := importHTTPImportBody(env.inbound.Id, "HTTPA", "192.0.2.99:1080:u:"+importHTTPSecretPassword)
		status, msg, _ = importHTTPDo(t, env.srv.Client(), http.MethodPost, env.srv.URL+"/apiv2/importClientNodes", token, "import-http-panel-key", conflictBody, false)
		if status != http.StatusConflict || msg.Success || importHTTPObjCode(t, msg) != "IDEMPOTENCY_CONFLICT" {
			t.Fatalf("same-key conflict status=%d code=%s, want 409 IDEMPOTENCY_CONFLICT", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertSnapshotEqual(t, "same-key conflict", afterImport, importHTTPSnapshotNow(t, env.db))

		// GET importBatch works through both routes, is read-only, and does not
		// expose upstream credentials or subscription links.
		for _, tc := range []struct {
			panel bool
			base  string
			token string
		}{{true, "/api/importBatch?batchId=", ""}, {false, "/apiv2/importBatch?batchId=", token}} {
			status, msg, raw := importHTTPDo(t, panelOrClient(panel, env.srv.Client(), tc.panel), http.MethodGet, env.srv.URL+tc.base+url.QueryEscape(batchID), tc.token, "", nil, tc.panel)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("GET importBatch panel=%v status=%d code=%s", tc.panel, status, importHTTPObjCode(t, msg))
			}
			importHTTPAssertNoSecret(t, "importBatch view", raw, importHTTPSecretPassword, "subscriptionLink", "token=")
			view := importHTTPDecodeView(t, msg)
			if view.BatchID != batchID || view.Actor != "admin" || view.Status != "committed" || view.Count != 2 ||
				view.Core.Status != "pending" || view.Core.ApplyVersion != version || view.Result == nil ||
				len(view.Result.Items) != 2 || view.Result.Items[0].ClientID != clientIDs[0] {
				t.Fatalf("importBatch view mismatch panel=%v batch=%v actor=%q status=%q core=%+v",
					tc.panel, view.BatchID == batchID, view.Actor, view.Status, view.Core)
			}
		}
		importHTTPAssertSnapshotEqual(t, "GET importBatch views", afterImport, importHTTPSnapshotNow(t, env.db))

		// Wrong actor: second real user with both panel session and DB token.
		other := &model.User{Username: "import-http-other", Password: "otherpass"}
		if err := env.db.Create(other).Error; err != nil {
			t.Fatalf("create second admin: %v", err)
		}
		otherToken := "import-http-other-token-32-chars!!"
		if err := env.db.Create(&model.Tokens{Token: otherToken, Desc: "import-http-other", UserId: other.Id}).Error; err != nil {
			t.Fatal(err)
		}
		env.apiv2.ReloadTokens()
		otherPanel := importHTTPLogin(t, env.srv, "import-http-other", "otherpass")
		for _, tc := range []struct {
			name   string
			client *http.Client
			panel  bool
			method string
			path   string
			token  string
			body   []byte
		}{
			{"other token GET batch", env.srv.Client(), false, http.MethodGet, "/apiv2/importBatch?batchId=" + url.QueryEscape(batchID), otherToken, nil},
			{"other token reapply", env.srv.Client(), false, http.MethodPost, "/apiv2/reapplyImportBatch", otherToken, []byte(fmt.Sprintf(`{"batchId":%q}`, batchID))},
			{"other panel GET batch", otherPanel, true, http.MethodGet, "/api/importBatch?batchId=" + url.QueryEscape(batchID), "", nil},
			{"other panel reapply", otherPanel, true, http.MethodPost, "/api/reapplyImportBatch", "", []byte(fmt.Sprintf(`{"batchId":%q}`, batchID))},
		} {
			status, msg, _ := importHTTPDo(t, tc.client, tc.method, env.srv.URL+tc.path, tc.token, "", tc.body, tc.panel)
			if status != http.StatusForbidden || msg.Success || importHTTPObjCode(t, msg) != "BATCH_FORBIDDEN" {
				t.Fatalf("%s status=%d code=%s, want 403 BATCH_FORBIDDEN", tc.name, status, importHTTPObjCode(t, msg))
			}
		}
		importHTTPAssertSnapshotEqual(t, "wrong actor reads/reapply", afterImport, importHTTPSnapshotNow(t, env.db))

		bindingBefore := map[uint]uint{}
		for _, cid := range clientIDs {
			var binding model.ClientEgressBinding
			if err := env.db.Where("client_id = ?", cid).First(&binding).Error; err != nil {
				t.Fatal(err)
			}
			bindingBefore[cid] = binding.OutboundId
		}
		// Explicit Reapply by the owner cold-starts the owned loopback core and
		// reconciles the pending positive version without creating new rows.
		status, msg, raw = importHTTPDo(t, env.srv.Client(), http.MethodPost, env.srv.URL+"/apiv2/reapplyImportBatch", token, "", []byte(fmt.Sprintf(`{"batchId":%q}`, batchID)), false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("explicit reapply status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertNoSecret(t, "explicit reapply", raw, importHTTPSecretPassword)
		reapplied := importHTTPDecodeResult(t, msg)
		if !reapplied.Replayed || reapplied.BatchID != batchID || reapplied.Core.Status != "applied" ||
			reapplied.Core.ApplyVersion != version || reapplied.BatchStatus != "applied" ||
			reapplied.Items[0].ClientID != clientIDs[0] || reapplied.Items[1].ClientID != clientIDs[1] ||
			reapplied.Items[0].SubscriptionID != subIDs[0] || reapplied.GroupSubscription.SubscriptionID != groupSubID {
			t.Fatalf("explicit reapply result mismatch: replayed=%v batch=%v core=%+v batchStatus=%q",
				reapplied.Replayed, reapplied.BatchID == batchID, reapplied.Core, reapplied.BatchStatus)
		}
		if !env.diagCore.IsRunning() {
			t.Fatal("explicit reapply did not cold-start real owned core")
		}
		for _, cid := range clientIDs {
			var binding model.ClientEgressBinding
			if err := env.db.Where("client_id = ?", cid).First(&binding).Error; err != nil || binding.OutboundId != bindingBefore[cid] {
				t.Fatalf("explicit reapply changed stable binding for client %d", cid)
			}
		}
		afterReapply := importHTTPSnapshotNow(t, env.db)
		if afterReapply.Clients != afterImport.Clients || afterReapply.Outbounds != afterImport.Outbounds ||
			afterReapply.ClientInbounds != afterImport.ClientInbounds || afterReapply.Bindings != afterImport.Bindings ||
			afterReapply.Groups != afterImport.Groups || afterReapply.Members != afterImport.Members ||
			afterReapply.Batches != afterImport.Batches || afterReapply.Changes != afterImport.Changes ||
			afterReapply.ImportAudits != afterImport.ImportAudits ||
			afterReapply.CoreVersion != version || afterReapply.CorePending != 0 || afterReapply.CoreApplied < version {
			t.Fatalf("explicit reapply changed business/audit/version rows: before=%+v after=%+v", afterImport, afterReapply)
		}
		var appliedBatch model.ImportBatch
		if err := env.db.Where("batch_id = ?", batchID).First(&appliedBatch).Error; err != nil {
			t.Fatal(err)
		}
		if appliedBatch.Status != "applied" || appliedBatch.AppliedAt == 0 {
			t.Fatalf("persisted applied batch status=%q appliedAt=%d", appliedBatch.Status, appliedBatch.AppliedAt)
		}
		boxAfterApply := env.diagCore.GetInstance()
		status, msg, _ = importHTTPDo(t, env.srv.Client(), http.MethodGet, env.srv.URL+"/apiv2/importBatch?batchId="+url.QueryEscape(batchID), token, "", nil, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("GET applied batch status=%d", status)
		}
		appliedView := importHTTPDecodeView(t, msg)
		if appliedView.Status != "applied" || appliedView.Core.Status != "applied" || appliedView.Core.ApplyVersion != version {
			t.Fatalf("applied view mismatch status=%q core=%+v", appliedView.Status, appliedView.Core)
		}

		// Reapply again via panel cookie is read-only: no new audit/version,
		// no core restart, no row changes.
		status, msg, _ = importHTTPDo(t, panel, http.MethodPost, env.srv.URL+"/api/reapplyImportBatch", "", "", []byte(fmt.Sprintf(`{"batchId":%q}`, batchID)), true)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel reapply read-only status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		repeat := importHTTPDecodeResult(t, msg)
		if !repeat.Replayed || repeat.Core.Status != "applied" || repeat.Core.ApplyVersion != version {
			t.Fatalf("panel applied reapply mismatch core=%+v", repeat.Core)
		}
		if !env.diagCore.IsRunning() || env.diagCore.GetInstance() != boxAfterApply {
			t.Fatal("read-only reapply restarted or reloaded core")
		}
		importHTTPAssertSnapshotEqual(t, "read-only applied reapply", afterReapply, importHTTPSnapshotNow(t, env.db))

		// Second pending batch: explicit StartCore reconciles core state, then
		// explicit Reapply records the applied batch without new version/audit.
		if err := env.svc.StopCore(); err != nil {
			t.Fatalf("stop core for second pending batch: %v", err)
		}
		body2 := importHTTPImportBody(env.inbound.Id, "HTTPB", "192.0.2.12:1080:import-http-upstream-user:"+importHTTPSecretPassword)
		status, msg, raw = importHTTPDo(t, env.srv.Client(), http.MethodPost, env.srv.URL+"/apiv2/importClientNodes", token, "import-http-token-key-2", body2, false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("second stopped import status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertNoSecret(t, "second stopped import", raw, importHTTPSecretPassword)
		second := importHTTPDecodeResult(t, msg)
		if second.BatchID == "" || second.Core.Status != "pending" || second.Core.ApplyVersion <= version {
			t.Fatalf("second stopped import result mismatch: core=%+v", second.Core)
		}
		var secondStored model.ImportBatch
		if err := env.db.Where("batch_id = ?", second.BatchID).First(&secondStored).Error; err != nil || secondStored.Actor != "admin" || secondStored.IdemKey != "import-http-token-key-2" {
			t.Fatalf("token-created batch actor/key mismatch: actor=%q key=%q", secondStored.Actor, secondStored.IdemKey)
		}
		secondVersion := second.Core.ApplyVersion
		beforeStart := importHTTPSnapshotNow(t, env.db)
		if err := env.svc.StartCore(); err != nil {
			t.Fatalf("explicit StartCore after second pending import: %v", err)
		}
		if !env.diagCore.IsRunning() {
			t.Fatal("explicit StartCore did not start real owned core")
		}
		pending, coreVersion, appliedVersion, err := service.CoreApplyPending()
		if err != nil || pending != 0 || coreVersion < secondVersion || appliedVersion < secondVersion {
			t.Fatalf("core state after explicit start pending=%d version=%d applied=%d err=%v", pending, coreVersion, appliedVersion, err)
		}
		boxAfterStart := env.diagCore.GetInstance()
		afterStart := importHTTPSnapshotNow(t, env.db)
		if afterStart.Clients != beforeStart.Clients || afterStart.Changes != beforeStart.Changes ||
			afterStart.ImportAudits != beforeStart.ImportAudits || afterStart.Batches != beforeStart.Batches ||
			afterStart.CoreVersion != secondVersion {
			t.Fatalf("explicit start changed unexpected business/audit/version counts: before=%+v after=%+v", beforeStart, afterStart)
		}
		status, msg, raw = importHTTPDo(t, env.srv.Client(), http.MethodPost, env.srv.URL+"/apiv2/reapplyImportBatch", token, "", []byte(fmt.Sprintf(`{"batchId":%q}`, second.BatchID)), false)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("reapply after explicit start status=%d code=%s", status, importHTTPObjCode(t, msg))
		}
		importHTTPAssertNoSecret(t, "reapply after explicit start", raw, importHTTPSecretPassword)
		secondReapply := importHTTPDecodeResult(t, msg)
		if !secondReapply.Replayed || secondReapply.Core.Status != "applied" || secondReapply.Core.ApplyVersion != secondVersion {
			t.Fatalf("reapply after explicit start mismatch core=%+v", secondReapply.Core)
		}
		if !env.diagCore.IsRunning() || env.diagCore.GetInstance() != boxAfterStart {
			t.Fatal("reapply after explicit start restarted/reloaded core")
		}
		afterSecond := importHTTPSnapshotNow(t, env.db)
		if afterSecond.Clients != afterStart.Clients || afterSecond.Outbounds != afterStart.Outbounds ||
			afterSecond.ClientInbounds != afterStart.ClientInbounds || afterSecond.Bindings != afterStart.Bindings ||
			afterSecond.Groups != afterStart.Groups || afterSecond.Members != afterStart.Members ||
			afterSecond.Batches != afterStart.Batches || afterSecond.Changes != afterStart.Changes ||
			afterSecond.ImportAudits != afterStart.ImportAudits || afterSecond.CoreVersion != secondVersion ||
			afterSecond.CorePending != 0 || afterSecond.CoreApplied < secondVersion {
			t.Fatalf("reapply after explicit start created/unexpected rows: before=%+v after=%+v", afterStart, afterSecond)
		}
		var secondRow model.ImportBatch
		if err := env.db.Where("batch_id = ?", second.BatchID).First(&secondRow).Error; err != nil {
			t.Fatal(err)
		}
		if secondRow.Status != "applied" {
			t.Fatalf("second batch status=%q, want applied", secondRow.Status)
		}
	})
}

func panelOrClient(panel *http.Client, tokenClient *http.Client, usePanel bool) *http.Client {
	if usePanel {
		return panel
	}
	return tokenClient
}
