package api

import (
	"math"
	"strconv"
	"strings"

	"github.com/alireza0/s-ui/service"
	"github.com/gin-gonic/gin"
)

func registerInboundPageRoutes(g *gin.RouterGroup) {
	inbounds := &service.InboundService{}
	g.GET("/inbounds/page", func(c *gin.Context) {
		page, ce := parseInboundPagination(c)
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		result, ce := inbounds.InboundPage(c.Request.Context(), service.InboundPageRequest{
			InboundPagination: page,
			Q:                 c.Query("q"),
			Type:              c.Query("type"),
			State:             c.Query("state"),
			Sort:              c.Query("sort"),
			Order:             c.Query("order"),
		})
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		writeClientResourceObj(c, result)
	})
	g.GET("/inbounds/:id/clients", func(c *gin.Context) {
		id, ce := parseClientPathID(c)
		if ce != nil || uint64(id) > math.MaxInt64 {
			writeClientResourceError(c, &service.ClientResourceError{Code: "INVALID_ID", Message: "id must be a positive integer"})
			return
		}
		page, ce := parseInboundPagination(c)
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		result, ce := inbounds.InboundClients(c.Request.Context(), id, page)
		if ce != nil {
			writeClientResourceError(c, ce)
			return
		}
		writeClientResourceObj(c, result)
	})
}

func parseInboundPagination(c *gin.Context) (service.InboundPagination, *service.ClientResourceError) {
	page := service.InboundPagination{Cursor: c.Query("cursor")}
	for _, param := range []struct {
		name string
		dest *int
	}{{"page", &page.Page}, {"limit", &page.Limit}} {
		if raw := strings.TrimSpace(c.Query(param.name)); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				return page, &service.ClientResourceError{
					Code: "INVALID_PAGINATION", Field: param.name, Message: param.name + " must be a positive integer",
				}
			}
			*param.dest = n
		}
	}
	return page, nil
}
