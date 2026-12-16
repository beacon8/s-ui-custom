package api

import (
	"net/http"
	"strings"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func outboundBatchActor(c *gin.Context) string {
	if value, ok := c.Get(tokenUserKey); ok {
		if username, _ := value.(string); username != "" {
			return username
		}
	}
	return GetLoginUser(c)
}

func writeOutboundBatchError(c *gin.Context, err *service.OutboundBatchError) {
	if err == nil {
		err = &service.OutboundBatchError{Code: "INTERNAL", Message: "request failed"}
	}
	status := http.StatusUnprocessableEntity
	switch err.Code {
	case "UNAUTHORIZED":
		status = http.StatusUnauthorized
	case "BAD_REQUEST":
		status = http.StatusBadRequest
	case "IDEMPOTENCY_CONFLICT", "OUTBOUND_TAG_CONFLICT", "ENDPOINT_TAG_CONFLICT":
		status = http.StatusConflict
	case "DB_BUSY", "DEPENDENCY_UNAVAILABLE":
		status = http.StatusServiceUnavailable
	case "COMMIT_UNCERTAIN", "CORE_APPLY_FAILED", "BATCH_STATUS_UNSAVED", "BATCH_CORRUPT", "DB_ERROR", "INTERNAL":
		status = http.StatusInternalServerError
	}
	c.JSON(status, Msg{Success: false, Msg: err.Message, Obj: err})
}

// batchCreate is the authenticated outbound batch-create front door. It is
// registered on both the panel session router and the token router through
// registerOutboundPageRoutes; the group middleware supplies auth and database
// switch fencing, while this handler takes the real actor from the session or
// verified token subject.
func (h *outboundPageAPI) batchCreate(c *gin.Context) {
	idemRaw, ok := singleIdempotencyKeyHeader(c)
	if !ok {
		writeOutboundBatchError(c, &service.OutboundBatchError{
			Code:    "BAD_REQUEST",
			Message: "Idempotency-Key header must have a single value",
		})
		return
	}
	var req service.OutboundBatchRequest
	if ce := decodeClientJSONBody(c, &req, 8<<20); ce != nil {
		writeOutboundBatchError(c, &service.OutboundBatchError{
			Code:    "BAD_REQUEST",
			Message: ce.Message,
		})
		return
	}
	res, berr := (&service.OutboundBatchService{}).CreateBatch(&req, outboundBatchActor(c), strings.TrimSpace(idemRaw))
	if berr != nil {
		writeOutboundBatchError(c, berr)
		return
	}
	c.JSON(http.StatusOK, Msg{Success: true, Obj: res})
}
