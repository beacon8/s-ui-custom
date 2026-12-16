package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"
)

func outboundBatchAPIBody(t *testing.T, items ...map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"outbounds": items})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func outboundBatchAPISocks(tag, secret string) map[string]any {
	return map[string]any{
		"type": "socks", "tag": tag, "server": "198.51.100.30", "server_port": 1080,
		"version": "5", "username": "api-" + tag, "password": secret, "tcp_fast_open": true,
	}
}

func TestOutboundBatchRouteBothAuthBothBackends(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		resetDatabaseSwitchFenceForTest()
		t.Cleanup(resetDatabaseSwitchFenceForTest)
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		panel := loginClientResource(t, srv)

		post := func(useCookie bool, base, tokenValue, idemKey string, body []byte) (int, Msg, []byte) {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, srv.URL+base+"/outbounds/batch", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			if idemKey != "" {
				req.Header.Set("Idempotency-Key", idemKey)
			}
			var resp *http.Response
			if useCookie {
				req.Header.Set("Origin", srv.URL)
				req.Header.Set("X-Requested-With", "XMLHttpRequest")
				resp, err = panel.Do(req)
			} else {
				req.Header.Set("Token", tokenValue)
				resp, err = srv.Client().Do(req)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			var msg Msg
			_ = json.Unmarshal(raw, &msg)
			return resp.StatusCode, msg, raw
		}

		// Anonymous cookie and invalid-token requests are rejected before write.
		anonBody := outboundBatchAPIBody(t, outboundBatchAPISocks("anon-blocked", "anon-secret"))
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/outbounds/batch", bytes.NewReader(anonBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Idempotency-Key", "anon-key")
		anonResp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		anonRaw, _ := io.ReadAll(anonResp.Body)
		anonResp.Body.Close()
		if anonResp.StatusCode != http.StatusUnauthorized || strings.Contains(string(anonRaw), `"saved":true`) {
			t.Fatalf("anonymous batch not rejected: status=%d raw=%s", anonResp.StatusCode, anonRaw)
		}
		status, msg, raw := post(false, "/apiv2", "invalid-token", "bad-token-key", anonBody)
		if status != http.StatusUnauthorized || msg.Success {
			t.Fatalf("invalid token batch not rejected: status=%d raw=%s", status, raw)
		}

		// Cookie panel creates one atomic batch with URLTest reference.
		body := outboundBatchAPIBody(t,
			outboundBatchAPISocks("api-a", "api-secret-a"),
			outboundBatchAPISocks("api-b", "api-secret-b"),
			map[string]any{"type": "urltest", "tag": "api-group", "outbounds": []string{"api-a", "api-b"}, "interval": "30s", "interrupt_exist_connections": false},
		)
		status, msg, raw = post(true, "/api", "", "api-batch-key", body)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel batch failed: status=%d raw=%s", status, raw)
		}
		var result service.OutboundBatchResult
		objRaw, _ := json.Marshal(msg.Obj)
		if err := json.Unmarshal(objRaw, &result); err != nil {
			t.Fatalf("decode result: %v raw=%s", err, objRaw)
		}
		if !result.Saved || result.Count != 3 || result.Replayed || result.Applied || result.Status != "saved_pending_apply" || result.Core.Status != "skipped" || result.Core.ApplyVersion == 0 || result.BatchID == "" {
			t.Fatalf("panel batch result wrong: %+v", result)
		}
		if len(transportlessResultKeys(t, raw)) != 3 {
			t.Fatalf("envelope keys not standard: %s", raw)
		}
		for _, forbidden := range []string{"api-secret", "password", "username", "api-a", "api-group", "tcp_fast_open"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("batch response leaked %q: %s", forbidden, raw)
			}
		}
		var storedA model.Outbound
		if err := db.Where("tag = ?", "api-a").First(&storedA).Error; err != nil || !strings.Contains(string(storedA.Options), "api-secret-a") || !strings.Contains(string(storedA.Options), `"tcp_fast_open": true`) {
			t.Fatalf("stored outbound A wrong: row=%+v err=%v", storedA, err)
		}
		var storedGroup model.Outbound
		if err := db.Where("tag = ?", "api-group").First(&storedGroup).Error; err != nil {
			t.Fatal(err)
		}
		var groupOpts map[string]json.RawMessage
		_ = json.Unmarshal(storedGroup.Options, &groupOpts)
		var refs []string
		_ = json.Unmarshal(groupOpts["outbounds"], &refs)
		if strings.Join(refs, ",") != "api-a,api-b" {
			t.Fatalf("URLTest refs changed: %v", refs)
		}

		// Same key + body replays through token front door (same real actor)
		// without another write; same key + different body is a conflict.
		var beforeRows int64
		db.Model(&model.Outbound{}).Count(&beforeRows)
		status, msg, raw = post(false, "/apiv2", token, "api-batch-key", body)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token replay failed: status=%d raw=%s", status, raw)
		}
		var replay service.OutboundBatchResult
		objRaw, _ = json.Marshal(msg.Obj)
		_ = json.Unmarshal(objRaw, &replay)
		if !replay.Replayed || replay.BatchID != result.BatchID || replay.Count != 3 || !replay.Saved {
			t.Fatalf("token replay result wrong: %+v", replay)
		}
		var afterRows int64
		db.Model(&model.Outbound{}).Count(&afterRows)
		if afterRows != beforeRows {
			t.Fatalf("replay wrote outbounds: %d -> %d", beforeRows, afterRows)
		}
		changedBody := outboundBatchAPIBody(t, outboundBatchAPISocks("api-c", "api-secret-c"))
		status, msg, raw = post(true, "/api", "", "api-batch-key", changedBody)
		if status != http.StatusConflict || msg.Success {
			t.Fatalf("same-key conflict wrong: status=%d raw=%s", status, raw)
		}
		if !strings.Contains(string(raw), "IDEMPOTENCY_CONFLICT") || strings.Contains(string(raw), "api-secret-c") {
			t.Fatalf("conflict envelope wrong/leaked: %s", raw)
		}

		// Token creates its own batch; preflight reports bounded safe issues and
		// commit fails before any write when conflict is after item 100.
		tokenBody := outboundBatchAPIBody(t, outboundBatchAPISocks("token-a", "token-secret-a"))
		status, msg, raw = post(false, "/apiv2", token, "token-batch-key", tokenBody)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("token create failed: status=%d raw=%s", status, raw)
		}
		if strings.Contains(string(raw), "token-secret") {
			t.Fatalf("token response leaked secret: %s", raw)
		}
		conflictItems := make([]map[string]any, 0, 102)
		for i := 0; i < 102; i++ {
			tag := fmt.Sprintf("api-conflict-%03d", i)
			if i == 101 {
				tag = "api-a"
			}
			conflictItems = append(conflictItems, outboundBatchAPISocks(tag, fmt.Sprintf("conflict-secret-%03d", i)))
		}
		conflictBody := outboundBatchAPIBody(t, conflictItems...)
		beforeRows = 0
		db.Model(&model.Outbound{}).Count(&beforeRows)
		var changesBefore, batchesBefore int64
		db.Model(&model.Changes{}).Count(&changesBefore)
		db.Model(&model.ImportBatch{}).Count(&batchesBefore)
		status, msg, raw = post(true, "/api", "", "api-preflight-key", conflictBody)
		// Commit attempt rejects with validation issues before write.
		if status != http.StatusUnprocessableEntity || msg.Success {
			t.Fatalf("conflict commit status=%d raw=%s", status, raw)
		}
		if !strings.Contains(string(raw), "VALIDATION_FAILED") || !strings.Contains(string(raw), "OUTBOUND_TAG_CONFLICT") || strings.Contains(string(raw), "conflict-secret") || strings.Contains(string(raw), "api-a") {
			t.Fatalf("conflict response wrong/leaked: %s", raw)
		}
		// Dry-run preflight uses success envelope with bounded safe result.
		preflightBody, _ := json.Marshal(map[string]any{"outbounds": conflictItems, "dryRun": true})
		status, msg, raw = post(true, "/api", "", "api-preflight-key", preflightBody)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("dry-run preflight failed: status=%d raw=%s", status, raw)
		}
		var preflight service.OutboundBatchResult
		objRaw, _ = json.Marshal(msg.Obj)
		_ = json.Unmarshal(objRaw, &preflight)
		if !preflight.DryRun || preflight.Valid || preflight.Saved || preflight.Count != 102 || !outboundBatchIssueAtIndex(preflight.Issues, 101) {
			t.Fatalf("dry-run result wrong: %+v", preflight)
		}
		for _, forbidden := range []string{"conflict-secret", "api-a"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("preflight leaked %q: %s", forbidden, raw)
			}
		}
		var afterRows2, afterChanges, afterBatches int64
		db.Model(&model.Outbound{}).Count(&afterRows2)
		db.Model(&model.Changes{}).Count(&afterChanges)
		db.Model(&model.ImportBatch{}).Count(&afterBatches)
		if afterRows2 != beforeRows || afterChanges != changesBefore || afterBatches != batchesBefore {
			t.Fatalf("rejected/preflight request wrote rows: outbounds %d->%d changes %d->%d batches %d->%d", beforeRows, afterRows2, changesBefore, afterChanges, batchesBefore, afterBatches)
		}

		// Invalid JSON/unknown field and over-limit requests reject before write.
		status, msg, raw = post(true, "/api", "", "bad-json-key", []byte(`{"outbounds":[],"extra":1}`))
		if status != http.StatusBadRequest || msg.Success {
			t.Fatalf("unknown field should reject: status=%d raw=%s", status, raw)
		}
		tooManyItems := make([]map[string]any, 0, 1001)
		for i := 0; i <= 1000; i++ {
			tooManyItems = append(tooManyItems, outboundBatchAPISocks(fmt.Sprintf("api-too-%04d", i), "too-secret"))
		}
		tooManyBody := outboundBatchAPIBody(t, tooManyItems...)
		status, msg, raw = post(true, "/api", "", "too-many-key", tooManyBody)
		if status != http.StatusUnprocessableEntity || msg.Success || !strings.Contains(string(raw), "BATCH_TOO_LARGE") {
			t.Fatalf("over-limit request wrong: status=%d raw=%s", status, raw)
		}

		// Database switch fence blocks the route before any handler work.
		if ok, reason := service.DatabaseSwitchFence.TryEnterSwitch(); !ok || reason != "" {
			t.Fatalf("enter switch fence: ok=%v reason=%q", ok, reason)
		}
		defer service.DatabaseSwitchFence.EndSwitch()
		status, msg, raw = post(true, "/api", "", "fence-key", tokenBody)
		if status != http.StatusOK || msg.Success || !strings.Contains(string(raw), service.DatabaseSwitchBusyMessage) {
			t.Fatalf("switch fence not enforced: status=%d raw=%s", status, raw)
		}
	})
}

func outboundBatchIssueAtIndex(issues []service.OutboundBatchIssue, index int) bool {
	for _, issue := range issues {
		if issue.Index != nil && *issue.Index == index {
			return true
		}
	}
	return false
}

func transportlessResultKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("decode top envelope: %v", err)
	}
	keys := make([]string, 0, len(top))
	for key := range top {
		keys = append(keys, key)
	}
	return keys
}
