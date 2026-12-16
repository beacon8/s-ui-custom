package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/alireza0/s-ui/database/model"
	"gorm.io/gorm"
)

func outboundBatchSocks(tag, secret string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"type": "socks", "tag": tag, "server": "198.51.100.10", "server_port": 1080,
		"version": "5", "username": "user-" + tag, "password": secret, "tcp_fast_open": true,
	})
	return raw
}

func outboundBatchGroup(tag string, refs []string, def string) json.RawMessage {
	opts := map[string]any{"type": "urltest", "tag": tag, "outbounds": refs, "interval": "30s", "interrupt_exist_connections": false}
	raw, _ := json.Marshal(opts)
	return raw
}

func outboundBatchSocksDetour(tag, detour, secret string) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"type": "socks", "tag": tag, "server": "198.51.100.11", "server_port": 1080,
		"version": "5", "username": "user-" + tag, "password": secret, "detour": detour,
	})
	return raw
}

func outboundBatchSelector(tag string, refs []string, def string) json.RawMessage {
	opts := map[string]any{"type": "selector", "tag": tag, "outbounds": refs}
	if def != "" {
		opts["default"] = def
	}
	raw, _ := json.Marshal(opts)
	return raw
}

func outboundBatchReq(items ...json.RawMessage) *OutboundBatchRequest {
	return &OutboundBatchRequest{Outbounds: items}
}

func outboundBatchSnapshot(t *testing.T, db *gorm.DB) map[string]int64 {
	t.Helper()
	var outbounds, endpoints, changes, batches int64
	for table, dst := range map[string]*int64{"outbounds": &outbounds, "endpoints": &endpoints, "changes": &changes, "import_batches": &batches} {
		if err := db.Table(table).Count(dst).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
	}
	state, err := loadCoreApplyStateTx(db, false)
	if err != nil {
		t.Fatalf("load apply state: %v", err)
	}
	return map[string]int64{"outbounds": outbounds, "endpoints": endpoints, "changes": changes, "batches": batches, "version": int64(state.Version)}
}

func requireOutboundBatchUnchanged(t *testing.T, before, after map[string]int64, label string) {
	t.Helper()
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("%s changed %s: %d -> %d", label, k, v, after[k])
		}
	}
}

func outboundBatchIssueAt(issues []OutboundBatchIssue, index int) bool {
	for _, issue := range issues {
		if issue.Index != nil && *issue.Index == index {
			return true
		}
	}
	return false
}

func outboundBatchIssueCodeAt(issues []OutboundBatchIssue, index int, code string) bool {
	for _, issue := range issues {
		if issue.Code != code {
			continue
		}
		if index < 0 {
			if issue.Index == nil {
				return true
			}
			continue
		}
		if issue.Index != nil && *issue.Index == index {
			return true
		}
	}
	return false
}

func TestOutboundBatchScaleSQLBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		prevApply := applyImportCore
		applyImportCore = nil
		defer func() { applyImportCore = prevApply }()
		rec := &clientPageSQLLogger{}
		prevLogger := db.Logger
		db.Logger = rec
		defer func() { db.Logger = prevLogger }()

		sqlCounts := map[int]int{}
		for _, n := range []int{1, 100, 101, 1000} {
			items := make([]json.RawMessage, 0, n)
			for i := 0; i < n; i++ {
				items = append(items, outboundBatchSocks(
					fmt.Sprintf("scale-%d-%04d", n, i),
					fmt.Sprintf("secret-%d-%04d", n, i),
				))
			}
			req := outboundBatchReq(items...)
			rec.reset()
			res, berr := (&OutboundBatchService{}).CreateBatch(req, "admin", fmt.Sprintf("scale-key-%d", n))
			if berr != nil || res == nil {
				t.Fatalf("batch %d failed: res=%+v err=%+v", n, res, berr)
			}
			sqlCounts[n] = rec.count()
			if !res.Saved || res.Count != n || res.Replayed || res.Applied || res.Status != "saved_pending_apply" || res.Core.Status != "skipped" || res.Core.ApplyVersion == 0 || res.BatchID == "" {
				t.Fatalf("batch %d result wrong: %+v", n, res)
			}
			raw, _ := json.Marshal(res)
			for _, forbidden := range []string{"secret", "password", "username", "scale-"} {
				if strings.Contains(string(raw), forbidden) {
					t.Fatalf("batch %d response leaked %q: %s", n, forbidden, raw)
				}
			}
			var row model.Outbound
			tag := fmt.Sprintf("scale-%d-%04d", n, n-1)
			if err := db.Where("tag = ?", tag).First(&row).Error; err != nil {
				t.Fatalf("batch %d row missing: %v", n, err)
			}
			var opts map[string]any
			if err := json.Unmarshal(row.Options, &opts); err != nil {
				t.Fatalf("batch %d options invalid: %v", n, err)
			}
			if opts["password"] != fmt.Sprintf("secret-%d-%04d", n, n-1) || opts["tcp_fast_open"] != true || opts["server"] != "198.51.100.10" {
				t.Fatalf("batch %d exact options not preserved: %+v", n, opts)
			}
		}
		t.Logf("OUTBOUND_BATCH_SQL backend=%s counts=%v", db.Dialector.Name(), sqlCounts)
		if sqlCounts[1000] >= 120 {
			t.Fatalf("batch SQL grew unexpectedly: %v", sqlCounts)
		}
		if sqlCounts[1000] > sqlCounts[101]+40 {
			t.Fatalf("1000-item SQL not chunk-bounded vs 101: %v", sqlCounts)
		}
		var total int64
		if err := db.Model(&model.Outbound{}).Where("tag LIKE ?", "scale-%").Count(&total).Error; err != nil {
			t.Fatal(err)
		}
		if total != 1202 {
			t.Fatalf("inserted rows = %d, want 1202", total)
		}
	})
}

func TestOutboundBatchConflictsPreflightRollbackBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		prevApply := applyImportCore
		applyImportCore = nil
		defer func() { applyImportCore = prevApply }()
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("1 = 1").Delete(&model.Endpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("key = ?", "config").Delete(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Outbound{Type: "socks", Tag: "existing-out", Options: json.RawMessage(`{"server":"198.51.100.1","server_port":1080}`)}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "existing-ep", Options: json.RawMessage(`{"private_key":"ep-secret"}`)}).Error; err != nil {
			t.Fatal(err)
		}
		before := outboundBatchSnapshot(t, db)

		makeBatch := func(conflictIndex int, conflictTag string) *OutboundBatchRequest {
			items := make([]json.RawMessage, 0, 102)
			for i := 0; i < 102; i++ {
				tag := fmt.Sprintf("conflict-%03d", i)
				if i == conflictIndex {
					tag = conflictTag
				}
				items = append(items, outboundBatchSocks(tag, fmt.Sprintf("conflict-secret-%03d", i)))
			}
			return outboundBatchReq(items...)
		}

		for _, tc := range []struct {
			name     string
			req      *OutboundBatchRequest
			wantIdx  int
			wantCode string
		}{
			{"existing-out", makeBatch(101, "existing-out"), 101, "OUTBOUND_TAG_CONFLICT"},
			{"existing-ep", makeBatch(101, "existing-ep"), 101, "ENDPOINT_TAG_CONFLICT"},
			{"batch-duplicate", makeBatch(101, "conflict-000"), 101, "OUTBOUND_TAG_DUPLICATE"},
		} {
			res, berr := (&OutboundBatchService{}).CreateBatch(tc.req, "admin", "conflict-"+tc.name)
			if res != nil || berr == nil || berr.Code != "VALIDATION_FAILED" || berr.Saved {
				t.Fatalf("%s conflict wrong: res=%+v err=%+v", tc.name, res, berr)
			}
			if !outboundBatchIssueAt(berr.Issues, tc.wantIdx) {
				t.Fatalf("%s missing issue at %d: %+v", tc.name, tc.wantIdx, berr.Issues)
			}
			foundCode := false
			for _, issue := range berr.Issues {
				if issue.Index != nil && *issue.Index == tc.wantIdx && issue.Code == tc.wantCode {
					foundCode = true
				}
			}
			if !foundCode {
				t.Fatalf("%s missing code %s at %d: %+v", tc.name, tc.wantCode, tc.wantIdx, berr.Issues)
			}
			raw, _ := json.Marshal(berr)
			for _, forbidden := range []string{"secret", "existing-out", "existing-ep", "conflict-"} {
				if strings.Contains(string(raw), forbidden) {
					t.Fatalf("%s error leaked %q: %s", tc.name, forbidden, raw)
				}
			}
			requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), tc.name)

			preflight, preErr := (&OutboundBatchService{}).CreateBatch(&OutboundBatchRequest{Outbounds: tc.req.Outbounds, DryRun: true}, "admin", "unused")
			if preErr != nil || preflight == nil || !preflight.DryRun || preflight.Valid || preflight.Saved || !outboundBatchIssueAt(preflight.Issues, tc.wantIdx) {
				t.Fatalf("%s preflight wrong: res=%+v err=%+v", tc.name, preflight, preErr)
			}
			requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), tc.name+" preflight")
		}

		// Bounded preflight issue list: >50 conflicts reports count/truncated.
		many := make([]json.RawMessage, 0, 60)
		for i := 0; i < 60; i++ {
			many = append(many, outboundBatchSocks("existing-out", "many-conflict-secret"))
		}
		preflight, berr := (&OutboundBatchService{}).CreateBatch(&OutboundBatchRequest{Outbounds: many, DryRun: true}, "admin", "")
		if berr != nil || preflight == nil || preflight.Valid || len(preflight.Issues) != outboundBatchMaxIssues || preflight.IssueCount <= outboundBatchMaxIssues || !preflight.IssuesTruncated {
			t.Fatalf("bounded preflight wrong: res=%+v err=%+v", preflight, berr)
		}
		raw, _ := json.Marshal(preflight)
		for _, forbidden := range []string{"secret", "existing-out", "many-"} {
			if strings.Contains(string(raw), forbidden) {
				t.Fatalf("bounded preflight leaked %q: %s", forbidden, raw)
			}
		}
		requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), "bounded preflight")

		// Over-limit rejection before write, no truncation.
		tooMany := make([]json.RawMessage, 0, outboundBatchMaxItems+1)
		for i := 0; i <= outboundBatchMaxItems; i++ {
			tooMany = append(tooMany, outboundBatchSocks(fmt.Sprintf("too-%04d", i), "too-secret"))
		}
		res, berr := (&OutboundBatchService{}).CreateBatch(outboundBatchReq(tooMany...), "admin", "too-many")
		if res != nil || berr == nil || berr.Code != "BATCH_TOO_LARGE" || berr.Saved {
			t.Fatalf("over-limit commit wrong: res=%+v err=%+v", res, berr)
		}
		preflightTooMany, preErr := (&OutboundBatchService{}).CreateBatch(&OutboundBatchRequest{Outbounds: tooMany, DryRun: true}, "admin", "")
		if preErr != nil || preflightTooMany == nil || preflightTooMany.Valid || len(preflightTooMany.Issues) == 0 || preflightTooMany.Issues[0].Code != "BATCH_TOO_LARGE" {
			t.Fatalf("over-limit preflight wrong: res=%+v err=%+v", preflightTooMany, preErr)
		}
		requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), "over-limit")

		// Commit-time hook failure rolls back every write and registers nothing.
		prevHook := coreApplyCommitHook
		coreApplyCommitHook = func(tx *gorm.DB) error { return errors.New("hook-secret-failure") }
		defer func() { coreApplyCommitHook = prevHook }()
		res, berr = (&OutboundBatchService{}).CreateBatch(outboundBatchReq(
			outboundBatchSocks("rollback-a", "rollback-secret-a"),
			outboundBatchSocks("rollback-b", "rollback-secret-b"),
		), "admin", "rollback-key")
		if res != nil || berr == nil || berr.Saved || berr.Code != "DB_ERROR" || strings.Contains(berr.Message, "secret") {
			t.Fatalf("hook rollback wrong: res=%+v err=%+v", res, berr)
		}
		requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), "hook rollback")
	})
}

func TestOutboundBatchURLTestReferencesAndIdempotencyBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		prevApply := applyImportCore
		applyImportCore = nil
		defer func() { applyImportCore = prevApply }()
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("1 = 1").Delete(&model.Endpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "ref-ep", Options: json.RawMessage(`{"private_key":"ep-secret"}`)}).Error; err != nil {
			t.Fatal(err)
		}
		req := outboundBatchReq(
			outboundBatchSocks("ref-a", "ref-secret-a"),
			outboundBatchSocks("ref-b", "ref-secret-b"),
			outboundBatchGroup("group-1", []string{"ref-a", "ref-b"}, ""),
			outboundBatchGroup("group-2", []string{"ref-a", "ref-ep"}, ""),
		)
		res, berr := (&OutboundBatchService{}).CreateBatch(req, "admin", "idem-url-key")
		if berr != nil || res == nil || !res.Saved || res.Count != 4 || res.Replayed {
			t.Fatalf("url group batch failed: res=%+v err=%+v issues=%+v", res, berr, func() []OutboundBatchIssue {
				if berr == nil {
					return nil
				}
				return berr.Issues
			}())
		}
		var group model.Outbound
		if err := db.Where("tag = ?", "group-1").First(&group).Error; err != nil {
			t.Fatal(err)
		}
		var opts map[string]json.RawMessage
		if err := json.Unmarshal(group.Options, &opts); err != nil {
			t.Fatal(err)
		}
		var refs []string
		if err := json.Unmarshal(opts["outbounds"], &refs); err != nil {
			t.Fatal(err)
		}
		if strings.Join(refs, ",") != "ref-a,ref-b" {
			t.Fatalf("URLTest references changed: refs=%v", refs)
		}
		var opts2 map[string]json.RawMessage
		var group2 model.Outbound
		if err := db.Where("tag = ?", "group-2").First(&group2).Error; err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(group2.Options, &opts2)
		var refs2 []string
		_ = json.Unmarshal(opts2["outbounds"], &refs2)
		if strings.Join(refs2, ",") != "ref-a,ref-ep" {
			t.Fatalf("URLTest endpoint reference changed: refs=%v", refs2)
		}
		var socks model.Outbound
		if err := db.Where("tag = ?", "ref-a").First(&socks).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(socks.Options), "ref-secret-a") || !strings.Contains(string(socks.Options), `"tcp_fast_open": true`) {
			t.Fatalf("socks exact options lost: %s", socks.Options)
		}
		// The existing read-only batch view can read the stored outbound batch
		// summary without exposing stored options/credentials.
		view, viewErr := (&ImportService{}).GetBatch(res.BatchID, "admin", "panel.example")
		if viewErr != nil || view == nil || view.BatchID != res.BatchID || view.Count != 4 || view.Result == nil {
			t.Fatalf("legacy read-only batch view failed: view=%+v err=%+v", view, viewErr)
		}
		if viewRaw, _ := json.Marshal(view); strings.Contains(string(viewRaw), "secret") || strings.Contains(string(viewRaw), "password") {
			t.Fatalf("legacy batch view leaked credentials: %s", viewRaw)
		}
		beforeReplay := outboundBatchSnapshot(t, db)

		// Same key + same body replays without writes or extra apply.
		replay, replayErr := (&OutboundBatchService{}).CreateBatch(req, "admin", "idem-url-key")
		if replayErr != nil || replay == nil || !replay.Replayed || replay.BatchID != res.BatchID || !replay.Saved {
			t.Fatalf("same-key replay wrong: res=%+v err=%+v", replay, replayErr)
		}
		requireOutboundBatchUnchanged(t, beforeReplay, outboundBatchSnapshot(t, db), "replay")

		// Same key + different body is rejected before any write.
		changed := outboundBatchReq(outboundBatchSocks("ref-a", "changed-secret"))
		res, berr = (&OutboundBatchService{}).CreateBatch(changed, "admin", "idem-url-key")
		if res != nil || berr == nil || berr.Code != "IDEMPOTENCY_CONFLICT" || berr.Saved {
			t.Fatalf("same-key conflict wrong: res=%+v err=%+v", res, berr)
		}
		requireOutboundBatchUnchanged(t, beforeReplay, outboundBatchSnapshot(t, db), "idempotency conflict")

		// Missing reference and invalid default are rejected before write.
		missingReq := outboundBatchReq(
			outboundBatchSocks("missing-ok", "missing-secret"),
			outboundBatchGroup("missing-group", []string{"missing-ok", "no-such-tag"}, ""),
		)
		res, berr = (&OutboundBatchService{}).CreateBatch(missingReq, "admin", "missing-ref-key")
		if res != nil || berr == nil || berr.Code != "VALIDATION_FAILED" || !outboundBatchIssueAt(berr.Issues, 1) {
			t.Fatalf("missing reference wrong: res=%+v err=%+v", res, berr)
		}
		foundMissing := false
		for _, issue := range berr.Issues {
			if issue.Index != nil && *issue.Index == 1 && issue.Code == "OUTBOUND_REFERENCE_MISSING" {
				foundMissing = true
			}
		}
		if !foundMissing {
			t.Fatalf("missing reference issue code absent: %+v", berr.Issues)
		}
		requireOutboundBatchUnchanged(t, beforeReplay, outboundBatchSnapshot(t, db), "missing reference")

		badDefault := outboundBatchReq(
			outboundBatchSocks("def-a", "def-secret-a"),
			outboundBatchSocks("def-b", "def-secret-b"),
			outboundBatchSelector("def-group", []string{"def-a", "def-b"}, "def-b-other"),
		)
		res, berr = (&OutboundBatchService{}).CreateBatch(badDefault, "admin", "bad-default-key")
		if res != nil || berr == nil || berr.Code != "VALIDATION_FAILED" {
			t.Fatalf("bad default wrong: res=%+v err=%+v", res, berr)
		}
		foundDefault := false
		for _, issue := range berr.Issues {
			if issue.Index != nil && *issue.Index == 2 && issue.Code == "URLTEST_DEFAULT_NOT_IN_GROUP" {
				foundDefault = true
			}
		}
		if !foundDefault {
			t.Fatalf("bad default issue absent: %+v", berr.Issues)
		}
		requireOutboundBatchUnchanged(t, beforeReplay, outboundBatchSnapshot(t, db), "bad default")
	})
}

func TestOutboundBatchApplyStatesReplayAndConcurrencyBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		prevApply := applyImportCore
		applyImportCore = nil
		t.Cleanup(func() { applyImportCore = prevApply })

		appliedCalls := 0
		applyImportCore = func() error { appliedCalls++; return nil }
		reqApplied := outboundBatchReq(
			outboundBatchSocks("apply-a", "apply-secret-a"),
			outboundBatchSocks("apply-b", "apply-secret-b"),
		)
		res, berr := (&OutboundBatchService{}).CreateBatch(reqApplied, "admin", "apply-applied-key")
		if berr != nil || res == nil || !res.Saved || !res.Applied || res.Status != "applied" || res.Core.Status != "applied" || appliedCalls != 1 {
			t.Fatalf("applied state wrong: res=%+v err=%+v calls=%d", res, berr, appliedCalls)
		}
		beforeReplay := outboundBatchSnapshot(t, db)
		replay, replayErr := (&OutboundBatchService{}).CreateBatch(reqApplied, "admin", "apply-applied-key")
		if replayErr != nil || replay == nil || !replay.Replayed || !replay.Applied || replay.Status != "applied" || appliedCalls != 1 {
			t.Fatalf("applied replay wrong: res=%+v err=%+v calls=%d", replay, replayErr, appliedCalls)
		}
		requireOutboundBatchUnchanged(t, beforeReplay, outboundBatchSnapshot(t, db), "applied replay")

		failedCalls := 0
		applyImportCore = func() error {
			failedCalls++
			return errors.New("synthetic-core-secret-failure")
		}
		reqFailed := outboundBatchReq(
			outboundBatchSocks("fail-a", "fail-secret-a"),
			outboundBatchSocks("fail-b", "fail-secret-b"),
		)
		beforeFail := outboundBatchSnapshot(t, db)
		res, berr = (&OutboundBatchService{}).CreateBatch(reqFailed, "admin", "apply-failed-key")
		if res != nil || berr == nil || berr.Code != "CORE_APPLY_FAILED" || !berr.Saved || berr.BatchID == "" || berr.Core == nil || berr.Core.Status != "failed" || failedCalls != 1 {
			t.Fatalf("failed state wrong: res=%+v err=%+v calls=%d", res, berr, failedCalls)
		}
		if strings.Contains(berr.Message, "synthetic-core-secret-failure") || strings.Contains(berr.Message, "secret") {
			t.Fatalf("apply failure leaked raw error: %+v", berr)
		}
		afterFail := outboundBatchSnapshot(t, db)
		if afterFail["outbounds"] != beforeFail["outbounds"]+2 || afterFail["changes"] != beforeFail["changes"]+1 || afterFail["batches"] != beforeFail["batches"]+1 {
			t.Fatalf("failed apply did not leave saved rows once: before=%v after=%v", beforeFail, afterFail)
		}
		var failedBatch model.ImportBatch
		if err := db.Where("idem_key = ?", "apply-failed-key").First(&failedBatch).Error; err != nil || failedBatch.Status != "apply_failed" {
			t.Fatalf("failed batch row = %+v err=%v", failedBatch, err)
		}
		// Replaying a saved apply_failed batch must not re-run apply or write rows.
		res, berr = (&OutboundBatchService{}).CreateBatch(reqFailed, "admin", "apply-failed-key")
		if res != nil || berr == nil || berr.Code != "CORE_APPLY_FAILED" || !berr.Saved || berr.BatchID != failedBatch.BatchId || failedCalls != 1 {
			t.Fatalf("failed replay wrong: res=%+v err=%+v calls=%d", res, berr, failedCalls)
		}
		requireOutboundBatchUnchanged(t, afterFail, outboundBatchSnapshot(t, db), "failed replay")

		// Concurrent same-key create: one commit, other replays, no duplicate rows.
		applyImportCore = func() error { return nil }
		reqConcurrent := outboundBatchReq(
			outboundBatchSocks("conc-a", "conc-secret-a"),
			outboundBatchSocks("conc-b", "conc-secret-b"),
			outboundBatchSocks("conc-c", "conc-secret-c"),
		)
		beforeConcurrent := outboundBatchSnapshot(t, db)
		type outcome struct {
			res *OutboundBatchResult
			err *OutboundBatchError
		}
		results := make([]outcome, 2)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				results[i].res, results[i].err = (&OutboundBatchService{}).CreateBatch(reqConcurrent, "admin", "concurrent-key")
			}(i)
		}
		wg.Wait()
		success := 0
		replayed := 0
		for _, out := range results {
			if out.err != nil || out.res == nil || !out.res.Saved {
				t.Fatalf("concurrent same-key outcome failed: res=%+v err=%+v", out.res, out.err)
			}
			success++
			if out.res.Replayed {
				replayed++
			}
		}
		if success != 2 || replayed != 1 {
			t.Fatalf("concurrent same-key expected one create + one replay: success=%d replayed=%d", success, replayed)
		}
		afterConcurrent := outboundBatchSnapshot(t, db)
		if afterConcurrent["outbounds"] != beforeConcurrent["outbounds"]+3 || afterConcurrent["changes"] != beforeConcurrent["changes"]+1 || afterConcurrent["batches"] != beforeConcurrent["batches"]+1 {
			t.Fatalf("concurrent same-key wrote duplicate rows: before=%v after=%v", beforeConcurrent, afterConcurrent)
		}
	})
}

func TestOutboundBatchRejectsEmptyGroupsAndReferenceCyclesBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		db := clientPageSetup(t)
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		prevApply := applyImportCore
		applyImportCore = nil
		defer func() { applyImportCore = prevApply }()
		if err := db.Where("1 = 1").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("1 = 1").Delete(&model.Endpoint{}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.Endpoint{Type: "wireguard", Tag: "fw-ep", Options: json.RawMessage(`{"private_key":"ep-secret"}`)}).Error; err != nil {
			t.Fatal(err)
		}

		// Measured sing-box option validation is deserialize-only: every one of
		// these invalid single outbounds decodes without error, so the batch
		// preflight itself must reject the empty group and indirect cycles.
		probes := []struct {
			label string
			raw   json.RawMessage
		}{
			{"urltest-cycle-item", outboundBatchGroup("cyc-g1", []string{"cyc-g2"}, "")},
			{"selector-cycle-item", outboundBatchSelector("cyc-g2", []string{"cyc-g1"}, "")},
			{"detour-cycle-a", outboundBatchSocksDetour("det-a", "det-b", "cycle-secret-a")},
			{"detour-cycle-b", outboundBatchSocksDetour("det-b", "det-a", "cycle-secret-b")},
			{"empty-selector", outboundBatchSelector("empty-sel", []string{}, "")},
			{"empty-urltest-omitted", json.RawMessage(`{"type":"urltest","tag":"empty-ut"}`)},
		}
		for _, probe := range probes {
			err := validationCore().ValidateOutbound(probe.raw)
			t.Logf("PROBE ValidateOutbound %s err=%v", probe.label, err)
			if err != nil {
				t.Fatalf("ValidateOutbound unexpectedly rejected %s: %v", probe.label, err)
			}
		}

		cases := []struct {
			name      string
			req       *OutboundBatchRequest
			wantCodes map[int]string
		}{
			{"urltest-selector-cycle", outboundBatchReq(
				outboundBatchGroup("cyc-g1", []string{"cyc-g2"}, ""),
				outboundBatchSelector("cyc-g2", []string{"cyc-g1"}, ""),
			), map[int]string{0: "OUTBOUND_REFERENCE_CYCLE", 1: "OUTBOUND_REFERENCE_CYCLE"}},
			{"detour-cycle", outboundBatchReq(
				outboundBatchSocksDetour("det-a", "det-b", "cycle-secret-a"),
				outboundBatchSocksDetour("det-b", "det-a", "cycle-secret-b"),
			), map[int]string{0: "OUTBOUND_REFERENCE_CYCLE", 1: "OUTBOUND_REFERENCE_CYCLE"}},
			{"empty-selector", outboundBatchReq(
				outboundBatchSocks("empty-anchor", "empty-secret"),
				outboundBatchSelector("empty-sel", []string{}, ""),
			), map[int]string{1: "OUTBOUND_GROUP_EMPTY"}},
			{"empty-urltest", outboundBatchReq(
				outboundBatchSocks("empty-anchor2", "empty-secret2"),
				json.RawMessage(`{"type":"urltest","tag":"empty-ut"}`),
			), map[int]string{1: "OUTBOUND_GROUP_EMPTY"}},
			{"empty-urltest-null", outboundBatchReq(
				json.RawMessage(`{"type":"urltest","tag":"empty-ut2","outbounds":null,"interval":"30s"}`),
			), map[int]string{0: "OUTBOUND_GROUP_EMPTY"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before := outboundBatchSnapshot(t, db)
				dry, dryErr := (&OutboundBatchService{}).CreateBatch(&OutboundBatchRequest{Outbounds: tc.req.Outbounds, DryRun: true}, "admin", "unused")
				if dryErr != nil || dry == nil || !dry.DryRun || dry.Valid || dry.Saved {
					t.Fatalf("%s dryRun wrong: res=%+v err=%+v", tc.name, dry, dryErr)
				}
				for idx, code := range tc.wantCodes {
					if !outboundBatchIssueCodeAt(dry.Issues, idx, code) {
						t.Fatalf("%s dryRun missing %s at %d: %+v", tc.name, code, idx, dry.Issues)
					}
				}
				res, berr := (&OutboundBatchService{}).CreateBatch(tc.req, "admin", "key-"+tc.name)
				if res != nil || berr == nil || berr.Code != "VALIDATION_FAILED" || berr.Saved {
					t.Fatalf("%s commit wrong: res=%+v err=%+v", tc.name, res, berr)
				}
				for idx, code := range tc.wantCodes {
					if !outboundBatchIssueCodeAt(berr.Issues, idx, code) {
						t.Fatalf("%s commit missing %s at %d: %+v", tc.name, code, idx, berr.Issues)
					}
				}
				raw, _ := json.Marshal(berr)
				for _, forbidden := range []string{"secret", "cyc-", "det-", "empty-sel", "empty-ut"} {
					if strings.Contains(string(raw), forbidden) {
						t.Fatalf("%s error leaked %q: %s", tc.name, forbidden, raw)
					}
				}
				requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), tc.name)
			})
		}

		// Legal forward references (groups to later batch items, an existing
		// endpoint, and a detour to a later item) still pass preflight and save.
		fwd := outboundBatchReq(
			outboundBatchSelector("fw-def", []string{"fw-g2"}, "fw-g2"),
			outboundBatchGroup("fw-g2", []string{"fw-socks", "fw-ep"}, ""),
			outboundBatchSocksDetour("fw-det", "fw-socks", "fw-det-secret"),
			outboundBatchSocks("fw-socks", "fw-sock-secret"),
		)
		dry, dryErr := (&OutboundBatchService{}).CreateBatch(&OutboundBatchRequest{Outbounds: fwd.Outbounds, DryRun: true}, "admin", "unused")
		if dryErr != nil || dry == nil || !dry.Valid || dry.IssuesTruncated || len(dry.Issues) != 0 {
			t.Fatalf("forward references dryRun rejected: res=%+v err=%+v", dry, dryErr)
		}
		res, berr := (&OutboundBatchService{}).CreateBatch(fwd, "admin", "forward-ref-key")
		if berr != nil || res == nil || !res.Saved || res.Count != 4 {
			t.Fatalf("forward references batch failed: res=%+v err=%+v", res, berr)
		}
		var detRow model.Outbound
		if err := db.Where("tag = ?", "fw-det").First(&detRow).Error; err != nil {
			t.Fatal(err)
		}
		var detOpts map[string]json.RawMessage
		if err := json.Unmarshal(detRow.Options, &detOpts); err != nil {
			t.Fatal(err)
		}
		var detour string
		_ = json.Unmarshal(detOpts["detour"], &detour)
		if detour != "fw-socks" {
			t.Fatalf("forward detour changed: %q", detour)
		}
	})
}

func TestOutboundBatchImplicitDefaultGuardBothBackends(t *testing.T) {
	forEachBackend(t, func(t *testing.T) {
		prevCore := corePtr
		corePtr = nil
		defer func() { corePtr = prevCore }()
		inbound, db := setupBindingTest(t)
		applyImportCore = func() error { return nil }
		defer func() { applyImportCore = nil }()

		seed, seedErr := (&ImportService{}).Import(importTestRequest(inbound.Id, "203.0.2.90:1080:guard-user:guard-pw"), "admin", "guard-seed", "panel.example")
		if seedErr != nil || seed == nil {
			t.Fatalf("seed import failed: %+v %+v", seed, seedErr)
		}
		if err := db.Where("tag = ?", "direct").Delete(&model.Outbound{}).Error; err != nil {
			t.Fatal(err)
		}
		var first model.Outbound
		if err := db.Order("id ASC").First(&first).Error; err != nil {
			t.Fatal(err)
		}
		var bound int64
		if err := db.Model(&model.ClientEgressBinding{}).Where("outbound_id = ?", first.Id).Count(&bound).Error; err != nil || bound == 0 {
			t.Fatalf("expected first remaining outbound to be exclusively bound: %+v count=%d err=%v", first, bound, err)
		}

		// The single-item outbound path rejects adding an outbound in this state;
		// the batch preflight and write path must reach the same verdict.
		singleRaw, _ := json.Marshal(map[string]any{
			"type": "socks", "tag": "single-new", "server": "198.51.100.40", "server_port": 1080,
		})
		tx := db.Begin()
		singleErr := (&OutboundService{}).Save(tx, "new", singleRaw)
		_ = tx.Rollback().Error
		if singleErr == nil || !strings.Contains(singleErr.Error(), "route.final is unset") {
			t.Fatalf("single new outbound guard did not reject: %v", singleErr)
		}

		req := outboundBatchReq(outboundBatchSocks("guard-new", "guard-secret"))
		before := outboundBatchSnapshot(t, db)
		dry, dryErr := (&OutboundBatchService{}).CreateBatch(&OutboundBatchRequest{Outbounds: req.Outbounds, DryRun: true}, "admin", "unused")
		if dryErr != nil || dry == nil || dry.Valid || !outboundBatchIssueCodeAt(dry.Issues, -1, "IMPLICIT_DEFAULT_CONFLICT") {
			t.Fatalf("implicit default dryRun wrong: res=%+v err=%+v", dry, dryErr)
		}
		res, berr := (&OutboundBatchService{}).CreateBatch(req, "admin", "guard-key")
		if res != nil || berr == nil || berr.Code != "IMPLICIT_DEFAULT_CONFLICT" || berr.Saved || !strings.Contains(berr.Message, "route.final is unset") {
			t.Fatalf("implicit default batch wrong: res=%+v err=%+v", res, berr)
		}
		if strings.Contains(berr.Message, first.Tag) || strings.Contains(berr.Message, "guard-") {
			t.Fatalf("implicit default error leaked tags: %+v", berr)
		}
		requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), "implicit default batch")

		// An explicit route.final makes the guard pass; the appended batch rows
		// must leave the existing first outbound untouched.
		var setting model.Setting
		if err := db.Where("key = ?", "config").Limit(1).Find(&setting).Error; err != nil {
			t.Fatal(err)
		}
		base := setting.Value
		if strings.TrimSpace(base) == "" {
			base = defaultConfig
		}
		var cfg map[string]json.RawMessage
		if err := json.Unmarshal([]byte(base), &cfg); err != nil {
			t.Fatal(err)
		}
		routeMap := map[string]json.RawMessage{}
		if rawRoute, ok := cfg["route"]; ok {
			_ = json.Unmarshal(rawRoute, &routeMap)
		}
		finalJSON, _ := json.Marshal(first.Tag)
		routeMap["final"] = finalJSON
		cfg["route"], _ = json.Marshal(routeMap)
		encoded, _ := json.Marshal(cfg)
		if setting.Id == 0 {
			if err := db.Create(&model.Setting{Key: "config", Value: string(encoded)}).Error; err != nil {
				t.Fatal(err)
			}
		} else if err := db.Model(&model.Setting{}).Where("key = ?", "config").Update("value", string(encoded)).Error; err != nil {
			t.Fatal(err)
		}

		okRes, okErr := (&OutboundBatchService{}).CreateBatch(req, "admin", "guard-key-ok")
		if okErr != nil || okRes == nil || !okRes.Saved || okRes.Count != 1 {
			t.Fatalf("batch with explicit route.final failed: res=%+v err=%+v", okRes, okErr)
		}
		var firstAfter model.Outbound
		if err := db.Order("id ASC").First(&firstAfter).Error; err != nil {
			t.Fatal(err)
		}
		if firstAfter.Id != first.Id || firstAfter.Tag != first.Tag {
			t.Fatalf("first outbound changed after batch: before=%+v after=%+v", first, firstAfter)
		}
	})
}

func TestOutboundBatchCommitClassificationBothBackends(t *testing.T) {
	cases := []string{"rollback-proven", "ack-lost-proven", "unknown-no-proof", "commit-hook-failure"}
	for _, tc := range cases {
		tc := tc
		t.Run(tc, func(t *testing.T) {
			forEachBackend(t, func(t *testing.T) {
				db := clientPageSetup(t)
				prevCore := corePtr
				corePtr = nil
				defer func() { corePtr = prevCore }()
				prevApply := applyImportCore
				applyImportCore = nil
				defer func() { applyImportCore = prevApply }()
				prevCommit := importCommit
				defer func() { importCommit = prevCommit }()
				prevHook := coreApplyCommitHook
				defer func() { coreApplyCommitHook = prevHook }()
				require := outboundBatchReq(
					outboundBatchSocks("commit-a", "commit-secret-a"),
					outboundBatchSocks("commit-b", "commit-secret-b"),
				)
				before := outboundBatchSnapshot(t, db)

				switch tc {
				case "rollback-proven":
					importCommit = func(tx *gorm.DB) error { return errors.New("injected-commit-sentinel-secret") }
					res, berr := (&OutboundBatchService{}).CreateBatch(require, "admin", "commit-key")
					if res != nil || berr == nil || berr.Code != "DB_ERROR" || berr.Saved || strings.Contains(berr.Message, "secret") || strings.Contains(berr.Message, "sentinel") {
						t.Fatalf("rollback-proven = %+v / %+v", res, berr)
					}
					requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), tc)
				case "ack-lost-proven":
					importCommit = func(tx *gorm.DB) error {
						if err := tx.Commit().Error; err != nil {
							return err
						}
						return errors.New("ack-lost-sentinel")
					}
					res, berr := (&OutboundBatchService{}).CreateBatch(require, "admin", "commit-key")
					if berr != nil || res == nil || !res.Saved || res.Core.ApplyVersion == 0 || res.Status != "saved_pending_apply" {
						t.Fatalf("ack-lost-proven = %+v / %+v", res, berr)
					}
					after := outboundBatchSnapshot(t, db)
					if after["outbounds"] != before["outbounds"]+2 || after["batches"] != before["batches"]+1 || after["changes"] != before["changes"]+1 {
						t.Fatalf("ack-lost-proven did not commit exactly once: before=%v after=%v", before, after)
					}
					var batch model.ImportBatch
					if err := db.Where("batch_id = ?", res.BatchID).First(&batch).Error; err != nil || batch.Status != "committed" {
						t.Fatalf("ack-lost batch row = %+v err=%v", batch, err)
					}
				case "unknown-no-proof":
					importCommit = func(tx *gorm.DB) error {
						_ = tx.Rollback().Error
						return errors.New("unknown-commit-sentinel")
					}
					res, berr := (&OutboundBatchService{}).CreateBatch(require, "admin", "commit-key")
					if res != nil || berr == nil || berr.Code != "COMMIT_UNCERTAIN" || berr.Saved || !strings.Contains(berr.Message, "could not be confirmed") || strings.Contains(berr.Message, "sentinel") {
						t.Fatalf("unknown-no-proof = %+v / %+v", res, berr)
					}
					requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), tc)
				case "commit-hook-failure":
					coreApplyCommitHook = func(tx *gorm.DB) error { return errors.New("hook-sentinel password=secret") }
					res, berr := (&OutboundBatchService{}).CreateBatch(require, "admin", "commit-key")
					if res != nil || berr == nil || berr.Code != "DB_ERROR" || berr.Saved || strings.Contains(berr.Message, "secret") || strings.Contains(berr.Message, "sentinel") {
						t.Fatalf("commit-hook-failure = %+v / %+v", res, berr)
					}
					requireOutboundBatchUnchanged(t, before, outboundBatchSnapshot(t, db), tc)
				}
			})
		})
	}
}
