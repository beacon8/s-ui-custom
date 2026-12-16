package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func importHTTPErrorLine(n int) *int { return &n }

func TestImportHTTPErrorStatusMappingAndSerialization(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name       string
		ierr       *service.ImportError
		wantStatus int
	}{
		{"db busy", &service.ImportError{Code: "DB_BUSY", Message: "unable to start the import transaction"}, http.StatusServiceUnavailable},
		{"dependency unavailable running/busy core", &service.ImportError{Code: "DEPENDENCY_UNAVAILABLE", Message: "managed route change requires core maintenance: stop the core for maintenance before changing managed routing"}, http.StatusServiceUnavailable},
		{"commit uncertain unknown result", &service.ImportError{Code: "COMMIT_UNCERTAIN", Message: "the commit result could not be confirmed; inspect the stored data before retrying and do not repeat this import blindly", BatchID: "imp-unknown-commit"}, http.StatusInternalServerError},
		{"unauthorized", &service.ImportError{Code: "UNAUTHORIZED", Message: "a token or panel session is required"}, http.StatusUnauthorized},
		{"bad request", &service.ImportError{Code: "BAD_REQUEST", Message: "batchId is required"}, http.StatusBadRequest},
		{"idempotency conflict", &service.ImportError{Code: "IDEMPOTENCY_CONFLICT", Message: "this idempotency key was already used with a different request"}, http.StatusConflict},
		{"batch data missing", &service.ImportError{Code: "BATCH_DATA_MISSING", Message: "batch data is missing", BatchID: "imp-missing"}, http.StatusConflict},
		{"batch not found", &service.ImportError{Code: "BATCH_NOT_FOUND", Message: "no such import batch", BatchID: "imp-missing"}, http.StatusNotFound},
		{"batch forbidden", &service.ImportError{Code: "BATCH_FORBIDDEN", Message: "this batch belongs to another administrator", BatchID: "imp-other"}, http.StatusForbidden},
		{"core apply failed", &service.ImportError{Code: "CORE_APPLY_FAILED", Message: "the batch is committed but the core rejected it; use reapplyImportBatch, do not create it again", BatchID: "imp-failed"}, http.StatusInternalServerError},
		{"batch status unsaved", &service.ImportError{Code: "BATCH_STATUS_UNSAVED", Message: "the batch was committed but its core status could not be stored; retry reapplyImportBatch", BatchID: "imp-unsaved"}, http.StatusInternalServerError},
		{"batch corrupt", &service.ImportError{Code: "BATCH_CORRUPT", Message: "the stored result of this batch cannot be read", BatchID: "imp-corrupt"}, http.StatusInternalServerError},
		{"db error", &service.ImportError{Code: "DB_ERROR", Message: "database commit failed"}, http.StatusInternalServerError},
		{"internal", &service.ImportError{Code: "INTERNAL", Message: "unable to encode the import result"}, http.StatusInternalServerError},
		{"validation failed default 422", &service.ImportError{
			Code:    "VALIDATION_FAILED",
			Message: "the batch was not created; every listed issue must be fixed first",
			Errors: []service.ImportIssue{{
				Code: "NODE_INVALID", Index: importHTTPErrorLine(0), Line: importHTTPErrorLine(1),
				Field: "nodes", Message: "node is invalid",
			}},
		}, http.StatusUnprocessableEntity},
		{"unknown code default 422", &service.ImportError{Code: "SOME_FUTURE_CODE", Message: "future error"}, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.POST("/error", func(c *gin.Context) {
				writeImportError(c, tc.ierr)
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/error", nil)
			router.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d for code %s", rec.Code, tc.wantStatus, tc.ierr.Code)
			}
			var top map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
				t.Fatalf("response is not JSON: %v", err)
			}
			if len(top) != 3 {
				t.Fatalf("response keys = %v, want exactly success/msg/obj", top)
			}
			for _, key := range []string{"success", "msg", "obj"} {
				if _, ok := top[key]; !ok {
					t.Fatalf("response missing key %s", key)
				}
			}
			var success bool
			if err := json.Unmarshal(top["success"], &success); err != nil || success {
				t.Fatalf("response success = %v err=%v, want false", success, err)
			}
			var msg string
			if err := json.Unmarshal(top["msg"], &msg); err != nil || msg != tc.ierr.Message {
				t.Fatalf("response msg changed: equal=%v err=%v", msg == tc.ierr.Message, err)
			}
			var obj service.ImportError
			if err := json.Unmarshal(top["obj"], &obj); err != nil {
				t.Fatalf("decode obj: %v", err)
			}
			if obj.Code != tc.ierr.Code || obj.Message != tc.ierr.Message || obj.BatchID != tc.ierr.BatchID || obj.Retry != tc.ierr.Retry {
				t.Fatalf("obj contract changed for code %s", tc.ierr.Code)
			}
			if tc.ierr.Code == "COMMIT_UNCERTAIN" {
				raw := rec.Body.String()
				if obj.BatchID != "imp-unknown-commit" || obj.Retry != "" {
					t.Fatalf("COMMIT_UNCERTAIN lost batch id or invented retry hint")
				}
				if strings.Contains(raw, `"retry"`) {
					t.Fatalf("COMMIT_UNCERTAIN serialized an automatic retry field")
				}
				for _, forbidden := range []string{"no changes were committed", "rolled back", "rollback succeeded"} {
					if strings.Contains(strings.ToLower(raw), forbidden) {
						t.Fatalf("COMMIT_UNCERTAIN implied rollback via %q", forbidden)
					}
				}
				for _, required := range []string{"could not be confirmed", "inspect the stored data", "do not repeat this import blindly"} {
					if !strings.Contains(raw, required) {
						t.Fatalf("COMMIT_UNCERTAIN message missing required guidance %q", required)
					}
				}
			}
			if tc.ierr.Code == "VALIDATION_FAILED" {
				raw := rec.Body.String()
				for _, forbidden := range []string{`"cause"`, `"sql"`, `"stack"`, `"dsn"`, `"password"`, `"token"`} {
					if strings.Contains(strings.ToLower(raw), strings.ToLower(forbidden)) {
						t.Fatalf("serialized failure exposed internal/redacted key %s", forbidden)
					}
				}
				if !bytes.Contains(top["obj"], []byte(`"errors"`)) || !bytes.Contains(top["obj"], []byte(`"field":"nodes"`)) {
					t.Fatalf("validation failure lost structured issue fields")
				}
			}
		})
	}
}
