package api

import (
	"strings"

	"github.com/gin-gonic/gin"
)

// clientRuntimeSnapshotQuery extracts the optional opaque runtime snapshot
// token from the existing GET clients/page query string.
func clientRuntimeSnapshotQuery(c *gin.Context) string {
	raw, ok := c.GetQuery("runtimeSnapshot")
	if !ok {
		return ""
	}
	return strings.TrimSpace(raw)
}
