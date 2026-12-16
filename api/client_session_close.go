package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func parseCanonicalClientSessionPathID(c *gin.Context) (string, *service.ClientResourceError) {
	raw := c.Param("sessionId")
	invalid := func() (string, *service.ClientResourceError) {
		return "", &service.ClientResourceError{Code: "INVALID_ID", Message: "sessionId must be a canonical positive decimal integer"}
	}
	if raw == "" || len(raw) > 20 || raw[0] == '0' {
		return invalid()
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return invalid()
		}
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != raw {
		return invalid()
	}
	return raw, nil
}

func urlSafeSessionRef(raw string) bool {
	if len(raw) < 1 || len(raw) > 512 {
		return false
	}
	for _, r := range raw {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func decodeClientSessionCloseBody(c *gin.Context) (string, *service.ClientResourceError) {
	if c.Request.Body == nil {
		return "", &service.ClientResourceError{Code: "BAD_REQUEST", Message: "request body is required"}
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	dec.DisallowUnknownFields()
	var req struct {
		SessionRef json.RawMessage `json:"sessionRef"`
	}
	if err := dec.Decode(&req); err != nil {
		return "", &service.ClientResourceError{Code: "BAD_REQUEST", Message: "invalid JSON body"}
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return "", &service.ClientResourceError{Code: "BAD_REQUEST", Message: "the body must contain exactly one JSON object"}
	}
	if len(req.SessionRef) == 0 {
		return "", &service.ClientResourceError{Code: "INVALID_PARAMS", Field: "sessionRef", Message: "sessionRef is required"}
	}
	var refPtr *string
	if err := json.Unmarshal(req.SessionRef, &refPtr); err != nil || refPtr == nil {
		return "", &service.ClientResourceError{Code: "INVALID_PARAMS", Field: "sessionRef", Message: "sessionRef must be a string"}
	}
	ref := *refPtr
	if !urlSafeSessionRef(ref) {
		return "", &service.ClientResourceError{Code: "INVALID_PARAMS", Field: "sessionRef", Message: "sessionRef must be a URL-safe string between 1 and 512 characters"}
	}
	return ref, nil
}

func (h *clientResourceAPI) closeSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, ce := parseClientPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	sessionID, ce := parseCanonicalClientSessionPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	ref, ce := decodeClientSessionCloseBody(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	res, ce := (&service.ClientResourceService{}).CloseClientSession(id, sessionID, ref, h.actor(c))
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}
