package api

import (
	"bytes"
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/database/model"
	"github.com/alireza0/s-ui/service"

	"gorm.io/gorm"
)

type fenceAuth struct {
	name   string
	base   string
	panel  bool
	token  string
	client *http.Client
}

type fenceResult struct {
	status int
	msg    Msg
	raw    []byte
	err    error
}

func fenceReset(t *testing.T) {
	t.Helper()
	service.InvalidateClientSelections()
	resetDatabaseSwitchFenceForTest()
	clearPendingRestores()
	t.Cleanup(func() {
		service.InvalidateClientSelections()
		resetDatabaseSwitchFenceForTest()
		clearPendingRestores()
	})
}

func fenceSwapRestart(t *testing.T, fn func() error) {
	t.Helper()
	previous := triggerRestart
	triggerRestart = fn
	t.Cleanup(func() { triggerRestart = previous })
}

func fenceAuthPair(srv *httptest.Server, panel *http.Client, token string) (fenceAuth, fenceAuth) {
	cookie := fenceAuth{name: "cookie", base: "/api", panel: true, client: panel}
	apiToken := fenceAuth{name: "token", base: "/apiv2", token: token, client: srv.Client()}
	return cookie, apiToken
}

func fenceDo(client *http.Client, method, target, token, idem, body string, panel bool) fenceResult {
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		return fenceResult{err: err}
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Token", token)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	if panel {
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	resp, err := client.Do(req)
	if err != nil {
		return fenceResult{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fenceResult{status: resp.StatusCode, err: err}
	}
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return fenceResult{status: resp.StatusCode, msg: msg, raw: raw}
}

func fenceReq(t *testing.T, srv *httptest.Server, a fenceAuth, method, path, idem, body string) (int, Msg, []byte) {
	t.Helper()
	res := fenceDo(a.client, method, srv.URL+a.base+path, a.token, idem, body, a.panel)
	if res.err != nil {
		t.Fatalf("%s %s%s: %v", method, a.base, path, res.err)
	}
	return res.status, res.msg, res.raw
}

func fenceDoAuth(a fenceAuth, srv *httptest.Server, method, path, idem, body string) fenceResult {
	return fenceDo(a.client, method, srv.URL+a.base+path, a.token, idem, body, a.panel)
}

func fenceUpload(t *testing.T, srv *httptest.Server, a fenceAuth, path, field, filename string, data []byte) (int, Msg, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, srv.URL+a.base+path, &body)
	if err != nil {
		t.Fatal(err)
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
		t.Fatalf("multipart %s%s: %v", a.base, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var msg Msg
	if len(raw) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(raw, &msg)
	}
	return resp.StatusCode, msg, raw
}

type fencePreviewInfoResult struct {
	uploadID string
	path     string
	timer    *time.Timer
}

func fencePreview(t *testing.T, srv *httptest.Server, a fenceAuth, filename string, data []byte) fencePreviewInfoResult {
	t.Helper()
	status, msg, raw := fenceUpload(t, srv, a, "/restorePreview", "backup", filename, data)
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("restorePreview via %s status=%d body=%s", a.name, status, raw)
	}
	var preview struct {
		UploadID   string `json:"uploadId"`
		Compatible bool   `json:"compatible"`
	}
	iv5DecodeObj(t, msg, &preview)
	if preview.UploadID == "" || !preview.Compatible {
		t.Fatalf("restorePreview via %s = %+v raw=%s", a.name, preview, raw)
	}
	var info fencePreviewInfoResult
	info.uploadID = preview.UploadID
	pendingRestoreMu.Lock()
	pending, ok := pendingRestores[preview.UploadID]
	pendingRestoreMu.Unlock()
	if !ok {
		t.Fatalf("pending restore %s missing", preview.UploadID)
	}
	info.path = pending.path
	info.timer = pending.timer
	return info
}

func fenceConfirm(t *testing.T, srv *httptest.Server, a fenceAuth, uploadID string) (int, Msg, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"uploadId": uploadID})
	return fenceReq(t, srv, a, http.MethodPost, "/restoreConfirm", "", string(body))
}

func fenceCreateClient(t *testing.T, srv *httptest.Server, a fenceAuth, name, group string, inbounds []uint) uint {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"name": name, "enable": true, "group": group, "inbounds": inbounds,
	})
	status, msg, raw := fenceReq(t, srv, a, http.MethodPost, "/clients", "", string(body))
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("create client via %s status=%d body=%s", a.name, status, raw)
	}
	var obj struct {
		ID uint `json:"id"`
	}
	iv5DecodeObj(t, msg, &obj)
	if obj.ID == 0 {
		t.Fatalf("create client returned no id: %s", raw)
	}
	return obj.ID
}

func fenceFreezeSelection(t *testing.T, srv *httptest.Server, a fenceAuth, group string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"filter": map[string]any{"group": group}})
	status, msg, raw := fenceReq(t, srv, a, http.MethodPost, "/clients/selection", "", string(body))
	if status != http.StatusOK || !msg.Success {
		t.Fatalf("freeze selection via %s status=%d body=%s", a.name, status, raw)
	}
	var obj struct {
		SelectionID string `json:"selectionId"`
		Count       int    `json:"count"`
	}
	iv5DecodeObj(t, msg, &obj)
	if obj.SelectionID == "" || obj.Count == 0 {
		t.Fatalf("selection via %s = %+v", a.name, obj)
	}
	return obj.SelectionID
}

func fenceExport(t *testing.T, srv *httptest.Server, a fenceAuth, target map[string]any, limit int) (int, Msg, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"target": target, "limit": limit})
	return fenceReq(t, srv, a, http.MethodPost, "/clients/export", "", string(body))
}

func fenceExportWithCursor(t *testing.T, srv *httptest.Server, a fenceAuth, target map[string]any, cursor string, limit int) (int, Msg, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"target": target, "cursor": cursor, "limit": limit})
	return fenceReq(t, srv, a, http.MethodPost, "/clients/export", "", string(body))
}

func fenceWaitSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func fenceWaitResult(t *testing.T, ch <-chan fenceResult, label string) fenceResult {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s transport error: %v", label, res.err)
		}
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return fenceResult{}
	}
}

func fenceAssertBusy(t *testing.T, status int, msg Msg, raw []byte) {
	t.Helper()
	if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "another database operation is in progress") {
		t.Fatalf("expected non-blocking busy rejection, status=%d body=%s", status, raw)
	}
}

func fenceAssertQuarantined(t *testing.T, status int, msg Msg, raw []byte) {
	t.Helper()
	if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "manual verification") {
		t.Fatalf("expected manual-verification quarantine rejection, status=%d body=%s", status, raw)
	}
}

func fenceErrorCodeIn(t *testing.T, msg Msg, allowed ...string) string {
	t.Helper()
	code := iv6ErrorCode(t, msg)
	for _, want := range allowed {
		if code == want {
			return code
		}
	}
	t.Fatalf("unexpected error code %q, want one of %v", code, allowed)
	return ""
}

func fencePendingCount() int {
	pendingRestoreMu.Lock()
	defer pendingRestoreMu.Unlock()
	return len(pendingRestores)
}

func TestRestoreFenceBlocksSwitchWhileNormalWriteInFlight(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		db := database.GetDB()
		iv6SeedBase(t, db)

		scenarios := []struct {
			name string
			mode string
		}{
			{name: "patch-via-token-blocks-cookie-restore", mode: "patch"},
			{name: "batch-via-cookie-blocks-token-restore", mode: "batch"},
		}
		for _, sc := range scenarios {
			t.Run(sc.name, func(t *testing.T) {
				// Re-login for each scenario: a successful previous switch
				// invalidates old panel cookies by contract.
				panel := loginClientResource(t, srv)
				cookie, tokenAuth := fenceAuthPair(srv, panel, token)
				writer, switcher := tokenAuth, cookie
				if sc.mode == "batch" {
					writer, switcher = cookie, tokenAuth
				}
				id := fenceCreateClient(t, srv, cookie, "fence-inflight-"+sc.mode, "fenceinflight", []uint{})
				backup := buildCurrentBackupForConfirmTest(t)
				preview := fencePreview(t, srv, switcher, "inflight.suibak", backup)

				entered := make(chan struct{})
				release := make(chan struct{})
				var releaseOnce sync.Once
				releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
				t.Cleanup(releaseFn)

				var once sync.Once
				hook := func() {
					once.Do(func() {
						close(entered)
						<-release
					})
				}
				var restoreHook func()
				if sc.mode == "patch" {
					restoreHook = service.SetRestoreFenceClientSingleAfterLoadHookForTest(hook)
				} else {
					restoreHook = service.SetRestoreFenceClientBatchAfterVerifyHookForTest(hook)
				}
				t.Cleanup(func() { restoreHook() })

				writerCh := make(chan fenceResult, 1)
				go func() {
					if sc.mode == "patch" {
						writerCh <- fenceDoAuth(writer, srv, http.MethodPatch, fmt.Sprintf("/clients/%d", id), "", `{"remark":"in-flight-write"}`)
						return
					}
					body := fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"in-flight-batch"}}`, id)
					writerCh <- fenceDoAuth(writer, srv, http.MethodPost, "/clients/batch", "fence-inflight-batch", body)
				}()

				fenceWaitSignal(t, entered, sc.mode+" request to reach in-flight seam")

				// Normal reads still run in parallel while a normal write is in flight.
				status, msg, raw := fenceReq(t, srv, switcher, http.MethodGet, "/clients/page?limit=1", "", "")
				if status != http.StatusOK || !msg.Success {
					t.Fatalf("parallel normal read failed while write in flight: status=%d body=%s", status, raw)
				}

				// Switch must fail non-blocking and leave the preview unconsumed.
				status, busyMsg, busyRaw := fenceConfirm(t, srv, switcher, preview.uploadID)
				fenceAssertBusy(t, status, busyMsg, busyRaw)
				pendingRestoreMu.Lock()
				_, stillPending := pendingRestores[preview.uploadID]
				pendingRestoreMu.Unlock()
				if !stillPending {
					t.Fatal("busy restore consumed pending preview")
				}
				if _, err := os.Stat(preview.path); err != nil {
					t.Fatalf("busy restore removed preview file: %v", err)
				}

				releaseFn()
				writerRes := fenceWaitResult(t, writerCh, sc.mode+" in-flight request")
				if writerRes.status != http.StatusOK || !writerRes.msg.Success {
					t.Fatalf("in-flight %s failed: status=%d body=%s", sc.mode, writerRes.status, writerRes.raw)
				}
				restoreHook()

				status, confirmMsg, confirmRaw := fenceConfirm(t, srv, switcher, preview.uploadID)
				if status != http.StatusOK || !confirmMsg.Success {
					t.Fatalf("restore after writer finished failed: status=%d body=%s", status, confirmRaw)
				}
			})
		}
	})
}

func TestRestoreFenceExclusiveSectionRejectsOldAndNewAPI(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		iv6SeedBase(t, db)
		id := fenceCreateClient(t, srv, cookie, "fence-exclusive", "fenceexcl", []uint{})

		backup := buildCurrentBackupForConfirmTest(t)
		activePreview := fencePreview(t, srv, cookie, "active.suibak", backup)
		otherPreview := fencePreview(t, srv, tokenAuth, "other.suibak", backup)

		entered := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseFn)
		var once sync.Once
		afterRestorePreviewRevalidate = func(path string) {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		t.Cleanup(func() { afterRestorePreviewRevalidate = nil })
		t.Cleanup(func() { releaseFn() })

		restoreCh := make(chan fenceResult, 1)
		go func() {
			body, _ := json.Marshal(map[string]string{"uploadId": activePreview.uploadID})
			restoreCh <- fenceDoAuth(cookie, srv, http.MethodPost, "/restoreConfirm", "", string(body))
		}()
		fenceWaitSignal(t, entered, "restore to enter exclusive section")

		// Old/new normal API from both route groups must not pass the exclusive section.
		for _, a := range []fenceAuth{cookie, tokenAuth} {
			status, msg, raw := fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
			fenceAssertBusy(t, status, msg, raw)
			status, msg, raw = fenceReq(t, srv, a, http.MethodPost, "/clients/selection", "", `{"filter":{"group":"fenceexcl"}}`)
			fenceAssertBusy(t, status, msg, raw)
			_ = id
		}
		status, msg, raw := fenceReq(t, srv, tokenAuth, http.MethodPatch, fmt.Sprintf("/clients/%d", id), "", `{"remark":"must-not-pass"}`)
		fenceAssertBusy(t, status, msg, raw)
		status, msg, raw = fenceReq(t, srv, cookie, http.MethodPost, "/clients/batch", "fence-blocked-batch", fmt.Sprintf(`{"target":{"ids":[%d]},"action":"patch","params":{"remark":"must-not-pass"}}`, id))
		fenceAssertBusy(t, status, msg, raw)

		// Re-entrant restoreConfirm and importdb must also fail non-blocking busy.
		status, msg, raw = fenceConfirm(t, srv, tokenAuth, otherPreview.uploadID)
		fenceAssertBusy(t, status, msg, raw)
		status, msg, raw = fenceUpload(t, srv, tokenAuth, "/importdb", "db", "blocked.db", []byte("not reached"))
		fenceAssertBusy(t, status, msg, raw)

		pendingRestoreMu.Lock()
		_, otherStillPending := pendingRestores[otherPreview.uploadID]
		pendingRestoreMu.Unlock()
		if !otherStillPending {
			t.Fatal("busy re-entrant switch consumed other pending preview")
		}

		releaseFn()
		first := fenceWaitResult(t, restoreCh, "exclusive restore")
		if first.status != http.StatusOK || !first.msg.Success {
			t.Fatalf("exclusive restore failed: status=%d body=%s", first.status, first.raw)
		}

		// Successful switch cleared old previews even when not consumed as the active request.
		if fencePendingCount() != 0 {
			t.Fatalf("successful restore left %d pending previews", fencePendingCount())
		}
		if _, err := os.Stat(otherPreview.path); !os.IsNotExist(err) {
			t.Fatalf("successful restore left old preview file: %v", err)
		}
		status, oldPreviewMsg, oldPreviewRaw := fenceConfirm(t, srv, tokenAuth, otherPreview.uploadID)
		if status != http.StatusOK || oldPreviewMsg.Success {
			t.Fatalf("old preview confirm after switch status=%d body=%s", status, oldPreviewRaw)
		}

		// Old panel cookie is rejected immediately; re-login the same identity
		// before continuing normal API assertions.
		if status, _, raw := fenceReq(t, srv, cookie, http.MethodGet, "/clients/page?limit=1", "", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived exclusive restore: status=%d body=%s", status, raw)
		}
		cookie.client = loginClientResource(t, srv)

		// Normal API resumes after the exclusive section ends.
		for _, a := range []fenceAuth{cookie, tokenAuth} {
			status, msg, raw := fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("normal API after exclusive restore failed via %s: status=%d body=%s", a.name, status, raw)
			}
		}
	})
}

func TestRestoreInvalidatesSelectionsContinuationsBatchAndPreviews(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		inbounds, _ := iv6SeedBase(t, db)

		idA := fenceCreateClient(t, srv, cookie, "fence-selection-a", "fencesel", []uint{inbounds["v6-in-c"], inbounds["v6-in-a"]})
		idB := fenceCreateClient(t, srv, cookie, "fence-selection-b", "fencesel", []uint{inbounds["v6-in-a"]})
		idC := fenceCreateClient(t, srv, cookie, "fence-selection-c", "fencesel", []uint{})
		_ = idC

		// Backup contains the original names; then live data changes on the same id.
		backup := buildCurrentBackupForConfirmTest(t)
		if err := db.Model(&model.Client{}).Where("id = ?", idA).Update("name", "fence-selection-a-mutated").Error; err != nil {
			t.Fatal(err)
		}

		selectionID := fenceFreezeSelection(t, srv, cookie, "fencesel")
		status, msg, raw := fenceExport(t, srv, tokenAuth, map[string]any{"selectionId": selectionID}, 1)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("pre-restore selection export status=%d body=%s", status, raw)
		}
		pre := iv6DecodeExport(t, msg)
		if len(pre.Items) != 1 || pre.NextCursor == "" || pre.Total != 3 {
			t.Fatalf("pre-restore selection export = %+v", pre)
		}
		if pre.Items[0]["name"] != "fence-selection-a-mutated" {
			t.Fatalf("pre-restore same-id data = %+v, want mutated name", pre.Items[0])
		}
		selectionCursor := pre.NextCursor

		status, msg, raw = fenceExport(t, srv, cookie, map[string]any{"ids": []uint{idA, idB}}, 1)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("pre-restore explicit export status=%d body=%s", status, raw)
		}
		explicit := iv6DecodeExport(t, msg)
		if len(explicit.Items) != 1 || explicit.NextCursor == "" {
			t.Fatalf("pre-restore explicit export = %+v", explicit)
		}
		explicitCursor := explicit.NextCursor

		// A second pending preview must be cleaned up when the first preview is restored.
		stalePreview := fencePreview(t, srv, tokenAuth, "stale.suibak", backup)
		activePreview := fencePreview(t, srv, cookie, "active.suibak", backup)

		status, confirmMsg, confirmRaw := fenceConfirm(t, srv, cookie, activePreview.uploadID)
		if status != http.StatusOK || !confirmMsg.Success {
			t.Fatalf("restoreConfirm status=%d body=%s", status, confirmRaw)
		}
		var confirmed struct {
			SafetyBackup string                  `json:"safetyBackup"`
			Manifest     database.BackupManifest `json:"manifest"`
		}
		iv5DecodeObj(t, confirmMsg, &confirmed)
		if confirmed.SafetyBackup == "" || confirmed.Manifest.SchemaLayout != "s-ui-22" {
			t.Fatalf("success response contract changed: %+v", confirmed)
		}
		if _, err := os.Stat(confirmed.SafetyBackup); err != nil {
			t.Fatalf("safety backup missing: %v", err)
		}

		if fencePendingCount() != 0 {
			t.Fatalf("successful restore left %d pending previews", fencePendingCount())
		}
		if _, err := os.Stat(stalePreview.path); !os.IsNotExist(err) {
			t.Fatalf("stale preview file still exists: %v", err)
		}
		if stalePreview.timer != nil && stalePreview.timer.Stop() {
			t.Fatal("stale preview timer was still active after switch cleanup")
		}
		status, oldPreviewMsg, oldPreviewRaw := fenceConfirm(t, srv, tokenAuth, stalePreview.uploadID)
		if status != http.StatusOK || oldPreviewMsg.Success {
			t.Fatalf("stale preview remained usable after restore: status=%d body=%s", status, oldPreviewRaw)
		}

		// Old panel cookie is rejected by the switch; re-login same identity and
		// then assert the concrete selection/cursor/batch/preview rejections.
		if status, _, raw := fenceReq(t, srv, cookie, http.MethodGet, "/clients/page?limit=1", "", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived successful restore: status=%d body=%s", status, raw)
		}
		cookie.client = loginClientResource(t, srv)

		// Old selection and both kinds of continuation are invalid for both route groups.
		for _, a := range []fenceAuth{cookie, tokenAuth} {
			status, msg, raw = fenceExport(t, srv, a, map[string]any{"selectionId": selectionID}, 1)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("old selection remained usable via %s: status=%d body=%s", a.name, status, raw)
			}
			fenceErrorCodeIn(t, msg, "SELECTION_NOT_FOUND", "SELECTION_EXPIRED")
		}
		status, msg, raw = fenceExportWithCursor(t, srv, tokenAuth, map[string]any{"selectionId": selectionID}, selectionCursor, 1)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("old selection cursor remained usable: status=%d body=%s", status, raw)
		}
		fenceErrorCodeIn(t, msg, "INVALID_CURSOR", "SELECTION_EXPIRED")
		status, msg, raw = fenceExportWithCursor(t, srv, cookie, map[string]any{"ids": []uint{idA, idB}}, explicitCursor, 1)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("old explicit-id cursor remained usable: status=%d body=%s", status, raw)
		}
		fenceErrorCodeIn(t, msg, "INVALID_CURSOR", "SELECTION_EXPIRED")

		// A batch request prepared before restore against the old selection must be rejected.
		oldBatch := fmt.Sprintf(`{"target":{"selectionId":%q},"action":"patch","params":{"remark":"stale-batch"}}`, selectionID)
		status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodPost, "/clients/batch", "fence-old-selection-batch", oldBatch)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("old selection batch write was accepted: status=%d body=%s", status, raw)
		}
		fenceErrorCodeIn(t, msg, "SELECTION_NOT_FOUND", "SELECTION_EXPIRED", "TARGET_MISSING")

		// New selection works and sees the restored data for the same id (old name).
		newSelectionID := fenceFreezeSelection(t, srv, tokenAuth, "fencesel")
		status, msg, raw = fenceExport(t, srv, cookie, map[string]any{"selectionId": newSelectionID}, 10)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("new selection after restore failed: status=%d body=%s", status, raw)
		}
		fresh := iv6DecodeExport(t, msg)
		if fresh.Total != 3 || len(fresh.Items) != 3 {
			t.Fatalf("new selection after restore = %+v", fresh)
		}
		byID := map[uint]map[string]any{}
		for _, item := range fresh.Items {
			if id, ok := item["id"].(float64); ok {
				byID[uint(id)] = item
			}
		}
		row, ok := byID[idA]
		if !ok || row["name"] != "fence-selection-a" {
			t.Fatalf("same id after restore = %+v, want restored original data", row)
		}

		// No quarantine on a normal successful switch.
		status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodGet, "/clients/page?limit=1", "", "")
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("normal API quarantined after successful restore: status=%d body=%s", status, raw)
		}
	})
}

func fenceConfirmWithUncertainCommit(t *testing.T, srv *httptest.Server, a fenceAuth, uploadID string, sentinel error) (int, Msg, []byte) {
	t.Helper()
	previous := database.MigrationCommitFunc
	database.MigrationCommitFunc = func(tx *gorm.DB) error {
		if err := tx.Commit().Error; err != nil {
			return err
		}
		return sentinel
	}
	defer func() { database.MigrationCommitFunc = previous }()
	return fenceConfirm(t, srv, a, uploadID)
}

func TestRestoreUncertainCommitQuarantinesUntilManualVerification(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restartCalls int32
		fenceSwapRestart(t, func() error {
			atomic.AddInt32(&restartCalls, 1)
			return nil
		})
		srv, token, apiv2 := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)
		auths := []fenceAuth{cookie, tokenAuth}
		db := database.GetDB()
		iv6SeedBase(t, db)

		for i := range auths {
			restorer := auths[i]
			other := auths[1-i]
			service.InvalidateClientSelections()
			clearPendingRestores()
			resetDatabaseSwitchFenceForTest()

			markerID := fenceCreateClient(t, srv, restorer, fmt.Sprintf("fence-uncertain-%d", i), "fenceunc", []uint{})
			backup := buildCurrentBackupForConfirmTest(t)
			extraID := fenceCreateClient(t, srv, restorer, fmt.Sprintf("fence-uncertain-extra-%d", i), "fenceunc", []uint{})
			oldSelection := fenceFreezeSelection(t, srv, restorer, "fenceunc")
			preview := fencePreview(t, srv, restorer, "uncertain.suibak", backup)
			stale := fencePreview(t, srv, other, "stale.suibak", backup)

			sentinel := errors.New("injected commit response lost " + strconv.Itoa(i))
			status, msg, raw := fenceConfirmWithUncertainCommit(t, srv, restorer, preview.uploadID, sentinel)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("uncertain commit via %s unexpectedly succeeded: status=%d body=%s", restorer.name, status, raw)
			}
			if !strings.Contains(msg.Msg, "uncertain") || !strings.Contains(msg.Msg, "manual verification") || !strings.Contains(msg.Msg, "do not retry") {
				t.Fatalf("uncertain commit response is not explicit: %q", msg.Msg)
			}
			if strings.Contains(msg.Msg, "injected commit response lost") || strings.Contains(msg.Msg, preview.path) {
				t.Fatalf("uncertain commit leaked raw internal error/path: %q", msg.Msg)
			}
			if atomic.LoadInt32(&restartCalls) != 0 {
				t.Fatal("uncertain commit triggered restart")
			}

			// The transaction actually committed before its response was lost.
			dbNow := database.GetDB()
			var marker model.Client
			if err := dbNow.Where("id = ?", markerID).First(&marker).Error; err != nil || marker.Name != fmt.Sprintf("fence-uncertain-%d", i) {
				t.Fatalf("committed restore was not reflected in live data: %+v err=%v", marker, err)
			}
			var extraCount int64
			dbNow.Model(&model.Client{}).Where("id = ?", extraID).Count(&extraCount)
			if extraCount != 0 {
				t.Fatalf("post-backup client survived committed restore: %d", extraCount)
			}
			if fencePendingCount() != 0 {
				t.Fatalf("uncertain commit left %d pending previews", fencePendingCount())
			}
			if _, err := os.Stat(stale.path); !os.IsNotExist(err) {
				t.Fatalf("uncertain commit left stale preview file: %v", err)
			}

			// Fault isolation blocks all later normal and switch requests until verification.
			for _, a := range []fenceAuth{cookie, tokenAuth} {
				status, msg, raw = fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
				fenceAssertQuarantined(t, status, msg, raw)
				status, msg, raw = fenceReq(t, srv, a, http.MethodPatch, fmt.Sprintf("/clients/%d", markerID), "", `{"remark":"blocked-after-uncertain"}`)
				fenceAssertQuarantined(t, status, msg, raw)
			}
			status, msg, raw = fenceConfirm(t, srv, restorer, preview.uploadID)
			fenceAssertQuarantined(t, status, msg, raw)
			status, msg, raw = fenceUpload(t, srv, other, "/importdb", "db", "blocked.db", []byte("blocked"))
			fenceAssertQuarantined(t, status, msg, raw)
			// Still blocked on a second later read (no timer/lazy unlock).
			status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodGet, "/status", "", "")
			fenceAssertQuarantined(t, status, msg, raw)

			// Test-only reset simulates verified recovery/restart. Old credentials
			// from both route groups must already be rejected; then re-authenticate
			// (real cookie login / real LoadTokens reload) before business checks.
			resetDatabaseSwitchFenceForTest()
			for _, a := range auths {
				status, _, raw = fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
				if status != http.StatusUnauthorized {
					t.Fatalf("old %s credential survived uncertain switch after reset: status=%d body=%s", a.name, status, raw)
				}
			}
			auths[0].client = loginClientResource(t, srv)
			apiv2.ReloadTokens()
			restorer = auths[i]
			other = auths[1-i]
			status, msg, raw = fenceExport(t, srv, restorer, map[string]any{"selectionId": oldSelection}, 1)
			if status != http.StatusOK || msg.Success {
				t.Fatalf("old selection survived uncertain switch: status=%d body=%s", status, raw)
			}
			fenceErrorCodeIn(t, msg, "SELECTION_NOT_FOUND", "SELECTION_EXPIRED")
			newSelection := fenceFreezeSelection(t, srv, restorer, "fenceunc")
			status, msg, raw = fenceExport(t, srv, other, map[string]any{"selectionId": newSelection}, 10)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("new selection failed after verified reset: status=%d body=%s", status, raw)
			}
		}
	})
}

func TestRestoreDefiniteRollbackKeepsSelectionsAndDoesNotQuarantine(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restartCalls int32
		fenceSwapRestart(t, func() error {
			atomic.AddInt32(&restartCalls, 1)
			return nil
		})
		srv, token, _ := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		iv6SeedBase(t, db)
		markerID := fenceCreateClient(t, srv, cookie, "fence-rollback-marker", "fencerollback", []uint{})
		backup := buildCurrentBackupForConfirmTest(t)
		selectionID := fenceFreezeSelection(t, srv, cookie, "fencerollback")

		// Definite pre-write validation failure (preview file changed) must keep selections usable.
		badPreview := fencePreview(t, srv, tokenAuth, "bad.suibak", backup)
		if err := os.WriteFile(badPreview.path, []byte("not a valid backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		status, badMsg, badRaw := fenceConfirm(t, srv, tokenAuth, badPreview.uploadID)
		if status != http.StatusOK || badMsg.Success {
			t.Fatalf("changed preview confirm unexpectedly succeeded: status=%d body=%s", status, badRaw)
		}
		status, msg, raw := fenceExport(t, srv, cookie, map[string]any{"selectionId": selectionID}, 1)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("selection invalidated by pre-write validation failure: status=%d body=%s", status, raw)
		}

		// Explicit rollback during the restore transaction must not invalidate selection/previews.
		previewA := fencePreview(t, srv, cookie, "rollback-a.suibak", backup)
		previewB := fencePreview(t, srv, tokenAuth, "rollback-b.suibak", backup)
		status, rollbackMsg, rollbackRaw := func() (int, Msg, []byte) {
			previousHook := database.MigrationCommitHook
			database.MigrationCommitHook = func() error { return errors.New("injected definite rollback") }
			defer func() { database.MigrationCommitHook = previousHook }()
			return fenceConfirm(t, srv, cookie, previewA.uploadID)
		}()
		if status != http.StatusOK || rollbackMsg.Success {
			t.Fatalf("explicit rollback confirm unexpectedly succeeded: status=%d body=%s", status, rollbackRaw)
		}
		if atomic.LoadInt32(&restartCalls) != 0 {
			t.Fatal("definite rollback triggered restart")
		}
		var marker model.Client
		if err := db.Where("id = ?", markerID).First(&marker).Error; err != nil || marker.Name != "fence-rollback-marker" {
			t.Fatalf("explicit rollback changed live data: %+v err=%v", marker, err)
		}
		status, msg, raw = fenceExport(t, srv, tokenAuth, map[string]any{"selectionId": selectionID}, 1)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("selection invalidated by explicit rollback: status=%d body=%s", status, raw)
		}
		pendingRestoreMu.Lock()
		_, bPending := pendingRestores[previewB.uploadID]
		pendingRestoreMu.Unlock()
		if !bPending {
			t.Fatal("explicit rollback cleared unrelated pending preview")
		}
		status, msg, raw = fenceReq(t, srv, tokenAuth, http.MethodGet, "/status", "", "")
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("panel quarantined after definite rollback: status=%d body=%s", status, raw)
		}
		// Pending preview remains usable and succeeds normally.
		status, okMsg, okRaw := fenceConfirm(t, srv, tokenAuth, previewB.uploadID)
		if status != http.StatusOK || !okMsg.Success {
			t.Fatalf("unrelated preview after rollback failed: status=%d body=%s", status, okRaw)
		}
	})
}

func TestRestoreRestartScheduleFailureQuarantines(t *testing.T) {
	clientResourceForEachBackend(t, func(t *testing.T) {
		fenceReset(t)
		var restartCalls int32
		fenceSwapRestart(t, func() error {
			atomic.AddInt32(&restartCalls, 1)
			return errors.New("injected restart sentinel")
		})
		srv, token, apiv2 := clientResourceServer(t)
		panel := loginClientResource(t, srv)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		iv6SeedBase(t, db)
		markerID := fenceCreateClient(t, srv, cookie, "fence-restart-marker", "fencerestart", []uint{})
		backup := buildCurrentBackupForConfirmTest(t)
		extraID := fenceCreateClient(t, srv, cookie, "fence-restart-extra", "fencerestart", []uint{})
		oldSelection := fenceFreezeSelection(t, srv, cookie, "fencerestart")
		preview := fencePreview(t, srv, cookie, "restart.suibak", backup)
		stale := fencePreview(t, srv, tokenAuth, "stale.suibak", backup)

		status, msg, raw := fenceConfirm(t, srv, cookie, preview.uploadID)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("restart failure unexpectedly reported success: status=%d body=%s", status, raw)
		}
		if !strings.Contains(msg.Msg, "restored") || !strings.Contains(msg.Msg, "restart") || !strings.Contains(msg.Msg, "manual verification") || !strings.Contains(msg.Msg, "do not retry") {
			t.Fatalf("restart failure response is not explicit: %q", msg.Msg)
		}
		if strings.Contains(msg.Msg, "injected restart sentinel") {
			t.Fatalf("restart failure leaked raw internal error: %q", msg.Msg)
		}
		if atomic.LoadInt32(&restartCalls) != 1 {
			t.Fatalf("triggerRestart calls = %d, want 1", restartCalls)
		}
		// The restore committed before restart scheduling failed.
		var marker model.Client
		if err := db.Where("id = ?", markerID).First(&marker).Error; err != nil || marker.Name != "fence-restart-marker" {
			t.Fatalf("restored marker missing: %+v err=%v", marker, err)
		}
		var extraCount int64
		db.Model(&model.Client{}).Where("id = ?", extraID).Count(&extraCount)
		if extraCount != 0 {
			t.Fatalf("post-backup extra survived committed restore: %d", extraCount)
		}
		if fencePendingCount() != 0 {
			t.Fatalf("restart failure left %d pending previews", fencePendingCount())
		}
		if _, err := os.Stat(stale.path); !os.IsNotExist(err) {
			t.Fatalf("restart failure left stale preview file: %v", err)
		}
		for _, a := range []fenceAuth{cookie, tokenAuth} {
			status, msg, raw = fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
			fenceAssertQuarantined(t, status, msg, raw)
		}
		status, msg, raw = fenceConfirm(t, srv, cookie, preview.uploadID)
		fenceAssertQuarantined(t, status, msg, raw)

		resetDatabaseSwitchFenceForTest()
		if status, _, raw := fenceReq(t, srv, cookie, http.MethodGet, "/clients/page?limit=1", "", ""); status != http.StatusUnauthorized {
			t.Fatalf("old cookie survived committed restart failure: status=%d body=%s", status, raw)
		}
		if status, _, raw := fenceReq(t, srv, tokenAuth, http.MethodGet, "/clients/page?limit=1", "", ""); status != http.StatusUnauthorized {
			t.Fatalf("old token cache survived committed restart failure: status=%d body=%s", status, raw)
		}
		cookie.client = loginClientResource(t, srv)
		apiv2.ReloadTokens()
		status, msg, raw = fenceExport(t, srv, tokenAuth, map[string]any{"selectionId": oldSelection}, 1)
		if status != http.StatusOK || msg.Success {
			t.Fatalf("old selection survived committed restart failure: status=%d body=%s", status, raw)
		}
		fenceErrorCodeIn(t, msg, "SELECTION_NOT_FOUND", "SELECTION_EXPIRED")
		newSelection := fenceFreezeSelection(t, srv, tokenAuth, "fencerestart")
		status, msg, raw = fenceExport(t, srv, cookie, map[string]any{"selectionId": newSelection}, 10)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("new selection failed after restart-failure verification reset: status=%d body=%s", status, raw)
		}
	})
}

func fenceStartSQLiteServer(t *testing.T) (*httptest.Server, string, *APIv2Handler, *http.Client) {
	t.Helper()
	t.Setenv("SUI_DB_TYPE", "")
	t.Setenv("SUI_DB_DSN", "")
	t.Setenv("SUI_DB_ENV_FILE", filepath.Join(t.TempDir(), "absent.env"))
	t.Setenv("SUI_DB_FOLDER", t.TempDir())
	srv, token, apiv2 := clientResourceServer(t)
	panel := loginClientResource(t, srv)
	return srv, token, apiv2, panel
}

func fenceSQLiteSnapshot(t *testing.T) []byte {
	t.Helper()
	db := database.GetDB()
	if err := db.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error; err != nil {
		t.Fatalf("wal checkpoint: %v", err)
	}
	data, err := os.ReadFile(config.GetDBPath())
	if err != nil {
		t.Fatalf("read sqlite snapshot: %v", err)
	}
	valid, err := database.IsSQLiteDB(bytes.NewReader(data))
	if err != nil || !valid {
		t.Fatalf("snapshot is not a sqlite database: valid=%v err=%v", valid, err)
	}
	return data
}

func TestImportDBSwitchInvalidatesSelectionsAndPreviews(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	for _, entry := range []string{"cookie", "token"} {
		t.Run(entry, func(t *testing.T) {
			fenceReset(t)
			fenceSwapRestart(t, func() error { return nil })
			srv, token, _, panel := fenceStartSQLiteServer(t)
			cookie, tokenAuth := fenceAuthPair(srv, panel, token)
			importer, other := cookie, tokenAuth
			if entry == "token" {
				importer, other = tokenAuth, cookie
			}
			db := database.GetDB()
			source := &model.Client{Name: "import-original", Enable: true, Group: "importgrp", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(source).Error; err != nil {
				t.Fatal(err)
			}
			snapshot := fenceSQLiteSnapshot(t)

			if err := db.Model(&model.Client{}).Where("id = ?", source.Id).Update("name", "import-live-mutated").Error; err != nil {
				t.Fatal(err)
			}
			extra := &model.Client{Name: "import-extra-after-snapshot", Enable: true, Group: "importgrp", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(extra).Error; err != nil {
				t.Fatal(err)
			}
			oldSelection := fenceFreezeSelection(t, srv, importer, "importgrp")
			preview := fencePreview(t, srv, other, "stale.suibak", buildCurrentBackupForConfirmTest(t))

			status, msg, raw := fenceUpload(t, srv, importer, "/importdb", "db", "snapshot.db", snapshot)
			if status != http.StatusOK || !msg.Success {
				t.Fatalf("importdb via %s status=%d body=%s", entry, status, raw)
			}
			dbNow := database.GetDB()
			var restored model.Client
			if err := dbNow.Where("id = ?", source.Id).First(&restored).Error; err != nil || restored.Name != "import-original" {
				t.Fatalf("same-id imported data = %+v err=%v", restored, err)
			}
			var extraCount int64
			dbNow.Model(&model.Client{}).Where("id = ?", extra.Id).Count(&extraCount)
			if extraCount != 0 {
				t.Fatalf("post-snapshot client survived importdb: %d", extraCount)
			}
			if fencePendingCount() != 0 {
				t.Fatalf("importdb left %d pending previews", fencePendingCount())
			}
			if _, err := os.Stat(preview.path); !os.IsNotExist(err) {
				t.Fatalf("importdb left stale preview file: %v", err)
			}
			// Old panel cookie is rejected after importdb; re-login same identity
			// before asserting old preview/selection business rejections.
			if status, _, raw := fenceReq(t, srv, cookie, http.MethodGet, "/clients/page?limit=1", "", ""); status != http.StatusUnauthorized {
				t.Fatalf("old cookie survived importdb via %s: status=%d body=%s", entry, status, raw)
			}
			freshPanel := loginClientResource(t, srv)
			cookie.client = freshPanel
			if entry == "cookie" {
				importer.client = freshPanel
			} else {
				other.client = freshPanel
			}
			status, staleMsg, staleRaw := fenceConfirm(t, srv, other, preview.uploadID)
			if status != http.StatusOK || staleMsg.Success {
				t.Fatalf("old preview confirm after importdb status=%d body=%s", status, staleRaw)
			}
			status, oldMsg, oldRaw := fenceExport(t, srv, other, map[string]any{"selectionId": oldSelection}, 1)
			if status != http.StatusOK || oldMsg.Success {
				t.Fatalf("old selection survived importdb: status=%d body=%s", status, oldRaw)
			}
			fenceErrorCodeIn(t, oldMsg, "SELECTION_NOT_FOUND", "SELECTION_EXPIRED")
			newSelection := fenceFreezeSelection(t, srv, other, "importgrp")
			status, newMsg, newRaw := fenceExport(t, srv, importer, map[string]any{"selectionId": newSelection}, 10)
			if status != http.StatusOK || !newMsg.Success {
				t.Fatalf("new selection after importdb failed: status=%d body=%s", status, newRaw)
			}
			exported := iv6DecodeExport(t, newMsg)
			foundOriginal := false
			for _, item := range exported.Items {
				if id, ok := item["id"].(float64); ok && uint(id) == source.Id && item["name"] == "import-original" {
					foundOriginal = true
				}
			}
			if !foundOriginal {
				t.Fatalf("new selection did not read imported data: %+v", exported)
			}
			status, pageMsg, pageRaw := fenceReq(t, srv, other, http.MethodGet, "/clients/page?limit=1", "", "")
			if status != http.StatusOK || !pageMsg.Success {
				t.Fatalf("normal API quarantined after successful importdb: status=%d body=%s", status, pageRaw)
			}
		})
	}
}

func TestImportDBPostCommitEnsureFailureQuarantines(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	for _, entry := range []string{"cookie", "token"} {
		t.Run(entry, func(t *testing.T) {
			fenceReset(t)
			var restartCalls int32
			fenceSwapRestart(t, func() error {
				atomic.AddInt32(&restartCalls, 1)
				return nil
			})
			srv, token, apiv2, panel := fenceStartSQLiteServer(t)
			cookie, tokenAuth := fenceAuthPair(srv, panel, token)
			importer, other := cookie, tokenAuth
			if entry == "token" {
				importer, other = tokenAuth, cookie
			}
			db := database.GetDB()
			source := &model.Client{Name: "import-ensure-original", Enable: true, Group: "importensure", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
			if err := db.Create(source).Error; err != nil {
				t.Fatal(err)
			}
			snapshot := fenceSQLiteSnapshot(t)
			if err := db.Model(&model.Client{}).Where("id = ?", source.Id).Update("name", "import-ensure-mutated").Error; err != nil {
				t.Fatal(err)
			}
			oldSelection := fenceFreezeSelection(t, srv, importer, "importensure")
			preview := fencePreview(t, srv, other, "stale.suibak", buildCurrentBackupForConfirmTest(t))

			status, msg, raw := func() (int, Msg, []byte) {
				previousEnsure := ensureSubscriptionShortCodesAfterImport
				ensureSubscriptionShortCodesAfterImport = func() error { return errors.New("injected ensure sentinel") }
				defer func() { ensureSubscriptionShortCodesAfterImport = previousEnsure }()
				return fenceUpload(t, srv, importer, "/importdb", "db", "snapshot.db", snapshot)
			}()
			if status != http.StatusOK || msg.Success {
				t.Fatalf("post-commit ensure failure unexpectedly succeeded: status=%d body=%s", status, raw)
			}
			if !strings.Contains(msg.Msg, "imported") || !strings.Contains(msg.Msg, "manual verification") || !strings.Contains(msg.Msg, "do not retry") {
				t.Fatalf("post-commit ensure failure not explicit: %q", msg.Msg)
			}
			if strings.Contains(msg.Msg, "injected ensure sentinel") {
				t.Fatalf("post-commit ensure failure leaked raw internal error: %q", msg.Msg)
			}
			// The file was already replaced before EnsureSubscriptionShortCodes failed.
			dbNow := database.GetDB()
			var restored model.Client
			if err := dbNow.Where("id = ?", source.Id).First(&restored).Error; err != nil || restored.Name != "import-ensure-original" {
				t.Fatalf("imported data not live after post-import failure: %+v err=%v", restored, err)
			}
			if fencePendingCount() != 0 {
				t.Fatalf("post-import failure left %d pending previews", fencePendingCount())
			}
			if _, err := os.Stat(preview.path); !os.IsNotExist(err) {
				t.Fatalf("post-import failure left stale preview file: %v", err)
			}
			for _, a := range []fenceAuth{cookie, tokenAuth} {
				status, msg, raw = fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
				fenceAssertQuarantined(t, status, msg, raw)
			}
			status, msg, raw = fenceUpload(t, srv, other, "/importdb", "db", "retry.db", snapshot)
			fenceAssertQuarantined(t, status, msg, raw)

			resetDatabaseSwitchFenceForTest()
			for _, a := range []fenceAuth{cookie, tokenAuth} {
				status, _, raw = fenceReq(t, srv, a, http.MethodGet, "/clients/page?limit=1", "", "")
				if status != http.StatusUnauthorized {
					t.Fatalf("old %s credential survived post-import failure: status=%d body=%s", a.name, status, raw)
				}
			}
			freshPanel := loginClientResource(t, srv)
			cookie.client = freshPanel
			apiv2.ReloadTokens()
			if entry == "cookie" {
				importer.client = freshPanel
			} else {
				other.client = freshPanel
			}
			status, oldMsg, oldRaw := fenceExport(t, srv, other, map[string]any{"selectionId": oldSelection}, 1)
			if status != http.StatusOK || oldMsg.Success {
				t.Fatalf("old selection survived import post-failure: status=%d body=%s", status, oldRaw)
			}
			fenceErrorCodeIn(t, oldMsg, "SELECTION_NOT_FOUND", "SELECTION_EXPIRED")
			newSelection := fenceFreezeSelection(t, srv, other, "importensure")
			status, newMsg, newRaw := fenceExport(t, srv, importer, map[string]any{"selectionId": newSelection}, 10)
			if status != http.StatusOK || !newMsg.Success {
				t.Fatalf("new selection after verified reset failed: status=%d body=%s", status, newRaw)
			}
			if atomic.LoadInt32(&restartCalls) != 0 {
				t.Fatal("post-import ensure failure called restore triggerRestart")
			}
		})
	}
}

func TestImportDBDefinitePreWriteValidationKeepsSelectionsAndPreviews(t *testing.T) {
	signal.Ignore(syscall.SIGHUP)
	t.Run("sqlite", func(t *testing.T) {
		fenceReset(t)
		fenceSwapRestart(t, func() error { return nil })
		srv, token, _, panel := fenceStartSQLiteServer(t)
		cookie, tokenAuth := fenceAuthPair(srv, panel, token)
		db := database.GetDB()
		source := &model.Client{Name: "import-precheck", Enable: true, Group: "importprecheck", Config: json.RawMessage(`{}`), Inbounds: json.RawMessage(`[]`), Links: json.RawMessage(`[]`)}
		if err := db.Create(source).Error; err != nil {
			t.Fatal(err)
		}
		selectionID := fenceFreezeSelection(t, srv, cookie, "importprecheck")
		preview := fencePreview(t, srv, tokenAuth, "stale.suibak", buildCurrentBackupForConfirmTest(t))

		status, msg, raw := fenceUpload(t, srv, cookie, "/importdb", "db", "invalid.db", []byte("not a sqlite database"))
		if status != http.StatusOK || msg.Success || !strings.Contains(msg.Msg, "Invalid db file format") {
			t.Fatalf("invalid sqlite header import response: status=%d body=%s", status, raw)
		}
		status, msg, raw = fenceExport(t, srv, tokenAuth, map[string]any{"selectionId": selectionID}, 1)
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("pre-write import validation invalidated selection: status=%d body=%s", status, raw)
		}
		pendingRestoreMu.Lock()
		_, pending := pendingRestores[preview.uploadID]
		pendingRestoreMu.Unlock()
		if !pending {
			t.Fatal("pre-write import validation cleared unrelated preview")
		}
		if _, err := os.Stat(preview.path); err != nil {
			t.Fatalf("pre-write import validation removed preview file: %v", err)
		}
		status, msg, raw = fenceReq(t, srv, cookie, http.MethodGet, "/status", "", "")
		if status != http.StatusOK || !msg.Success {
			t.Fatalf("pre-write import validation quarantined panel: status=%d body=%s", status, raw)
		}
	})
}
