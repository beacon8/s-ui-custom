package api

import (
	"strconv"

	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

func registerTagSessionPageRoute(g *gin.RouterGroup) {
	stats := &service.StatsService{}
	g.GET("/sessions/page", func(c *gin.Context) {
		var limit int
		if raw, present := c.GetQuery("limit"); present {
			var err error
			limit, err = strconv.Atoi(raw)
			if err != nil || limit < 1 || limit > 100 {
				writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Field: "limit", Message: "limit must be between 1 and 100"})
				return
			}
		}
		if values, present := c.GetQueryArray("cursor"); present && len(values) != 1 {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_CURSOR", Field: "cursor", Message: "cursor is not valid; restart from the first page"})
			return
		}
		page, ce := stats.TagSessionsPage(c.Query("resource"), c.Query("tag"), c.Query("cursor"), limit)
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		writeClientResourceObj(c, page)
	})
}
