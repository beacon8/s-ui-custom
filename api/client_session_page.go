package api

import (
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/service"

	"github.com/gin-gonic/gin"
)

func (h *clientResourceAPI) sessions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, ce := parseClientPathID(c)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	limit := 0
	if raw, ok := c.GetQuery("limit"); ok && strings.TrimSpace(raw) != "" {
		trimmed := strings.TrimSpace(raw)
		for _, r := range trimmed {
			if r < '0' || r > '9' {
				writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be an integer"})
				return
			}
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be an integer"})
			return
		}
		if n < 1 || n > 100 {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be between 1 and 100"})
			return
		}
		limit = n
	}
	res, ce := (&service.ClientResourceService{}).ClientSessionPage(id, c.Query("cursor"), limit)
	if ce != nil {
		writeClientResourceError(c, ce)
		return
	}
	writeClientResourceObj(c, res)
}
