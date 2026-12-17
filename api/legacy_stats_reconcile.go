package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/alireza0/s-ui/service"
	"github.com/alireza0/s-ui/util/common"

	"github.com/gin-gonic/gin"
)

// GetRejectedTraffic lists the rejected legacy-stat records of the current
// database target for the restricted reconciliation page. Only database
// administrators can read it; the payload is redacted.
func (a *ApiService) GetRejectedTraffic(c *gin.Context) {
	if _, ok := requireDatabaseAdmin(c); !ok {
		return
	}
	view, err := service.ListRejectedTraffic()
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	jsonObj(c, view, nil)
}

type reconcileRejectedTrafficRequest struct {
	RecordID     string `json:"recordId"`
	Confirmed    bool   `json:"confirmed"`
	Confirmation string `json:"confirmation"`
	Note         string `json:"note,omitempty"`
}

func parseReconcileRejectedTrafficRequest(c *gin.Context) (reconcileRejectedTrafficRequest, error) {
	var req reconcileRejectedTrafficRequest
	contentType := strings.ToLower(c.GetHeader("Content-Type"))
	if strings.Contains(contentType, "application/json") {
		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8192))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			return req, common.NewError("invalid reconciliation request")
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			return req, common.NewError("the body must contain exactly one JSON object")
		}
		return req, nil
	}
	if err := c.Request.ParseForm(); err != nil {
		return req, common.NewError("invalid reconciliation request")
	}
	req.RecordID = c.Request.PostForm.Get("recordId")
	req.Confirmation = c.Request.PostForm.Get("confirmation")
	req.Note = c.Request.PostForm.Get("note")
	req.Confirmed = c.Request.PostForm.Get("confirmed") == "true"
	return req, nil
}

// ReconcileRejectedTraffic acknowledges exactly one specific rejected record
// after an explicit second confirmation that it was verified manually. It
// does not replay or bill anything and keeps the original evidence file.
func (a *ApiService) ReconcileRejectedTraffic(c *gin.Context) {
	identity, ok := requireDatabaseAdmin(c)
	if !ok {
		return
	}
	req, err := parseReconcileRejectedTrafficRequest(c)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	if !req.Confirmed || req.Confirmation != "manually-verified" {
		jsonMsg(c, "", common.NewError("explicit manual verification confirmation is required"))
		return
	}
	result, err := service.ConfirmRejectedTraffic(req.RecordID, identity.Username, req.Confirmation, req.Note)
	if err != nil {
		jsonMsg(c, "", err)
		return
	}
	jsonObj(c, result, nil)
}
