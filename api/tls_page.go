package api

import (
	"strconv"

	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

func registerTlsPageRoutes(g *gin.RouterGroup) {
	g.GET("/tls/page", func(c *gin.Context) {
		page, pageErr := strconv.Atoi(c.DefaultQuery("page", "1"))
		limit, limitErr := strconv.Atoi(c.DefaultQuery("limit", "20"))
		if pageErr != nil || limitErr != nil {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_PAGINATION", Message: "page and limit must be integers"})
			return
		}
		result, err := (&service.TlsService{}).TlsPage(page, limit, c.Query("q"), c.Query("name"))
		if err != nil {
			writeClientResourceError(c, err)
			return
		}
		writeClientResourceObj(c, result)
	})
	g.GET("/tls/providerUsage", func(c *gin.Context) {
		result, err := (&service.TlsService{}).TlsProviderUsage(c.QueryArray("tag[]"))
		if err != nil {
			writeClientResourceError(c, err)
			return
		}
		writeClientResourceObj(c, result)
	})
}
